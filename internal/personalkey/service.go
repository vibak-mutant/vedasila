package personalkey

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/vibak-mutant/vedasila/internal/metrics"
)

// checkTimeout bounds everything that the check of one request waits for.
const checkTimeout = 6 * time.Second

// Store keeps the keys. Its clock decides about their lifetime.
type Store interface {
	// Create stores a key unless its owner has MaxActive active ones (ErrLimit)
	// or its form already made one (ErrRepeated), also under concurrent calls.
	Create(ctx context.Context, record Record, lifetime time.Duration) (Key, error)
	// List returns the keys of an owner, active ones first, then the newest.
	List(ctx context.Context, owner Owner) ([]Key, error)
	// Find returns a key and whether it is active, or ErrNotFound.
	Find(ctx context.Context, id string) (record Record, active bool, err error)
	// Use records the use of a key and reports whether it is still active.
	Use(ctx context.Context, id string) (active bool, err error)
	// Revoke ends a key of the owner for good, or returns ErrNotFound.
	Revoke(ctx context.Context, owner Owner, id string) error
}

// Directory knows the present state of an account.
type Directory interface {
	// Check returns nil for an account which may use keys now, ErrDenied for any
	// other and ErrUnavailable when it cannot tell.
	Check(ctx context.Context, subject string) error
}

// Service issues, checks and revokes keys of the accounts of one issuer.
type Service struct {
	store     Store
	directory Directory
	issuer    string
	editors   []string
}

// NewService builds the service. The editors are the subjects of the issuer
// whose keys may have ScopeEdit. Without any, nobody's may.
func NewService(store Store, directory Directory, issuer string, editors ...string) *Service {
	return &Service{store: store, directory: directory, issuer: issuer, editors: slices.Clone(editors)}
}

// CanEdit reports whether the keys of an account may have ScopeEdit. It does not
// ask the directory, which has to accept the account as well.
func (s *Service) CanEdit(owner Owner) bool {
	return owner.Issuer == s.issuer && ValidSubject(owner.Subject) && slices.Contains(s.editors, owner.Subject)
}

// CheckEditor confirms that an account may change now what keys with ScopeEdit
// may change: it is listed as an editor and the directory accepts it. The errors
// are ErrDenied and ErrUnavailable.
func (s *Service) CheckEditor(ctx context.Context, owner Owner) error {
	if !s.CanEdit(owner) {
		return ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := s.directory.Check(ctx, owner.Subject); errors.Is(err, ErrDenied) {
		return ErrDenied
	} else if err != nil {
		return ErrUnavailable
	}
	return nil
}

// permits reports whether an account may hold a key with these scopes.
func (s *Service) permits(owner Owner, scopes []Scope) bool {
	return !RequiresEditor(scopes) || s.CanEdit(owner)
}

// Authenticate checks a key and its owner. Nothing of an earlier answer is
// reused, so that a revoked key and a blocked owner are refused at once. The
// errors are ErrInvalid, ErrDenied and ErrUnavailable.
func (s *Service) Authenticate(ctx context.Context, token string) (*Principal, error) {
	principal, outcome, err := s.authenticate(ctx, token)
	if err != nil && ctx.Err() != nil {
		outcome = "cancelled"
	}
	metrics.PersonalKeyChecks.WithLabelValues(outcome).Inc()
	return principal, err
}

func (s *Service) authenticate(parent context.Context, token string) (*Principal, string, error) {
	id, ok := parse(token)
	if !ok {
		return nil, "malformed", ErrInvalid
	}
	ctx, cancel := context.WithTimeout(parent, checkTimeout)
	defer cancel()
	record, active, err := s.store.Find(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, "unknown", ErrInvalid
	}
	if err != nil {
		slog.WarnContext(ctx, "personal key store unavailable")
		return nil, "unavailable", ErrUnavailable
	}
	digest := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(digest[:], record.Digest[:]) != 1 || record.Owner.Issuer != s.issuer {
		return nil, "unknown", ErrInvalid
	}
	refuse := func(outcome string, err error) (*Principal, string, error) {
		slog.WarnContext(ctx, "personal key refused", "key_id", id, "reason", outcome)
		return nil, outcome, err
	}
	if !active {
		if record.Revoked != nil {
			return refuse("revoked", ErrInvalid)
		}
		return refuse("expired", ErrInvalid)
	}
	// The whole key is refused: its owner has to choose what a new one opens.
	if !s.permits(record.Owner, record.Scopes) {
		slog.WarnContext(ctx, "personal key refused", "key_id", id, "reason", "not_editor")
		return nil, "denied", ErrDenied
	}
	if err := s.directory.Check(ctx, record.Owner.Subject); errors.Is(err, ErrDenied) {
		return refuse("denied", ErrDenied)
	} else if err != nil {
		return refuse("unavailable", ErrUnavailable)
	}
	// The key may have been revoked while the directory was asked.
	if active, err = s.store.Use(ctx, id); err != nil {
		return refuse("unavailable", ErrUnavailable)
	} else if !active {
		return refuse("revoked", ErrInvalid)
	}
	return &Principal{KeyID: id, Owner: record.Owner, Scopes: record.Scopes}, "ok", nil
}

// CheckWorkspaceAccess checks the key and its owner before a catalog change.
func (s *Service) CheckWorkspaceAccess(ctx context.Context, principal *Principal, scope Scope) error {
	if principal == nil || !slices.Contains(principal.Scopes, scope) {
		return ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	record, active, err := s.store.Find(ctx, principal.KeyID)
	switch {
	case errors.Is(err, ErrNotFound):
		return ErrDenied
	case err != nil:
		return ErrUnavailable
	case !active || record.Owner != principal.Owner || !slices.Contains(record.Scopes, scope):
		return ErrDenied
	}
	if err := s.CheckEditor(ctx, record.Owner); err != nil {
		return err
	}
	active, err = s.store.Use(ctx, principal.KeyID)
	if err != nil {
		return ErrUnavailable
	}
	if !active {
		return ErrDenied
	}
	return nil
}

// Request describes a new key.
type Request struct {
	Name      string
	Days      int
	Scopes    []Scope
	RequestID string // of the form, see Record
}

// Valid reports whether the name, the lifetime and the scopes are within bounds.
func (r Request) Valid() bool {
	if !validName(r.Name) || r.Days < 0 || r.Days > MaxDays || len(r.Scopes) == 0 || r.RequestID == "" {
		return false
	}
	for i, scope := range r.Scopes {
		if !slices.Contains(Scopes(), scope) || slices.Contains(r.Scopes[:i], scope) {
			return false
		}
	}
	return true
}

// Issue makes a key for an account which may use one now. The returned token is
// the only copy of the secret.
func (s *Service) Issue(ctx context.Context, owner Owner, request Request) (token string, key Key, err error) {
	if owner.Issuer != s.issuer || !ValidSubject(owner.Subject) {
		return "", Key{}, ErrDenied
	}
	if !request.Valid() {
		return "", Key{}, ErrRequest
	}
	if !s.permits(owner, request.Scopes) {
		slog.WarnContext(ctx, "personal key not issued", "reason", "not_editor")
		return "", Key{}, ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := s.directory.Check(ctx, owner.Subject); errors.Is(err, ErrDenied) {
		slog.WarnContext(ctx, "personal key not issued", "reason", "denied")
		return "", Key{}, ErrDenied
	} else if err != nil {
		slog.WarnContext(ctx, "personal key not issued", "reason", "unavailable")
		return "", Key{}, ErrUnavailable
	}
	token, id, digest := newToken()
	key, err = s.store.Create(ctx, Record{
		Key: Key{ID: id, Name: request.Name, Scopes: request.Scopes}, Owner: owner, Digest: digest, RequestID: request.RequestID,
	}, time.Duration(request.Days)*24*time.Hour)
	if errors.Is(err, ErrLimit) || errors.Is(err, ErrRepeated) {
		return "", Key{}, err
	}
	if err != nil {
		slog.ErrorContext(ctx, "personal key not issued", "reason", "store")
		return "", Key{}, ErrUnavailable
	}
	slog.InfoContext(ctx, "personal key issued", "key_id", id, "scopes", key.Scopes, "expires", key.Expires.UTC().Format(time.RFC3339))
	return token, key, nil
}

// List returns the keys of an account.
func (s *Service) List(ctx context.Context, owner Owner) ([]Key, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	keys, err := s.store.List(ctx, owner)
	if err != nil {
		slog.WarnContext(ctx, "personal key store unavailable")
		return nil, ErrUnavailable
	}
	return keys, nil
}

// Revoke ends a key of the account. It does not ask the directory: giving up
// access must always work.
func (s *Service) Revoke(ctx context.Context, owner Owner, id string) error {
	if len(id) != idLength || !isHex(id) {
		return ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	err := s.store.Revoke(ctx, owner, id)
	if errors.Is(err, ErrNotFound) {
		return err
	}
	if err != nil {
		slog.ErrorContext(ctx, "personal key not revoked", "key_id", id)
		return ErrUnavailable
	}
	slog.InfoContext(ctx, "personal key revoked", "key_id", id)
	return nil
}
