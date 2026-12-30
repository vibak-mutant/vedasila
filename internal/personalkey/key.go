// Package personalkey issues and checks the personal access keys with which a
// reader connects MCP clients. A key belongs to one account of the identity
// provider, which is asked again on every use, and opens a fixed set of tools.
package personalkey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Prefix begins every key, so that people and secret scanners recognise one.
// The public identifier follows, then the secret.
const Prefix = "vedasila_pat_"

const (
	idLength     = 16 // hexadecimal digits of the public identifier
	secretLength = 64 // hexadecimal digits of the secret of 256 bits
)

// Bounds of a key.
const (
	DefaultDays  = 0
	MaxDays      = 365
	MaxActive    = 20 // keys of one owner which can be used at the same time
	MaxNameRunes = 64
)

// Scope names a set of tools.
type Scope string

const (
	ScopeSearch Scope = "search"
	ScopeRead   Scope = "read"
	// ScopeEdit changes documents and manages workspaces. It is for editors only.
	ScopeEdit Scope = "edit"
	// These grants are retained for keys issued by 1.3.0.
	ScopeCreateWorkspace Scope = "workspace_create"
	ScopeDeleteWorkspace Scope = "workspace_delete"
)

// Scopes lists the grants available when issuing a key.
func Scopes() []Scope {
	return []Scope{ScopeSearch, ScopeRead, ScopeEdit}
}

// RequiresEditor reports whether a key with these scopes is limited to editors.
func RequiresEditor(scopes []Scope) bool {
	return slices.Contains(scopes, ScopeEdit) || slices.Contains(scopes, ScopeCreateWorkspace) || slices.Contains(scopes, ScopeDeleteWorkspace)
}

// DefaultScopes lists the scopes of a key for which nobody chose others. They
// change nothing.
func DefaultScopes() []Scope { return []Scope{ScopeSearch, ScopeRead} }

// tools is the whole reach of personal keys. A tool which is not named here,
// such as a new one or one for maintenance, is refused.
var tools = map[string]Scope{
	"search_documents": ScopeSearch,
	"search_all":       ScopeSearch,
	"search_archive":   ScopeSearch,
	"search_research":  ScopeSearch,
	"search_headings":  ScopeSearch,
	"get_document":     ScopeRead,
	"get_toc":          ScopeRead,
	"read_section":     ScopeRead,
	"browse_documents": ScopeRead,
	"list_documents":   ScopeRead,
	"list_workspaces":  ScopeRead, // served only where workspaces are configured
	"regex_scan":       ScopeRead,
	"create_document":  ScopeEdit,
	"update_document":  ScopeEdit,
	"delete_document":  ScopeEdit,
	"patch_section":    ScopeEdit,
	"insert_section":   ScopeEdit,
	"create_workspace": ScopeCreateWorkspace,
	"delete_workspace": ScopeDeleteWorkspace,
}

var (
	// ErrInvalid refuses a key which is malformed, unknown, expired or revoked.
	ErrInvalid = errors.New("personal key is not valid")
	// ErrDenied refuses an account which is gone, disabled or outside the group,
	// and a key with ScopeEdit of an account which is not an editor.
	ErrDenied = errors.New("account may not use personal keys")
	// ErrUnavailable refuses because the account or the key cannot be checked.
	ErrUnavailable = errors.New("personal keys cannot be checked")
	// ErrRequest refuses a key with a name, lifetime or scopes out of bounds.
	ErrRequest = errors.New("invalid request for a personal key")
	// ErrLimit refuses one more key than MaxActive.
	ErrLimit = errors.New("too many active personal keys")
	// ErrRepeated refuses a form which has already made a key.
	ErrRepeated = errors.New("personal key was already issued for this form")
	// ErrNotFound reports a key which does not exist or belongs to somebody else.
	ErrNotFound = errors.New("personal key not found")
)

// Owner is an account: the subject is unique within its issuer only.
type Owner struct {
	Issuer  string
	Subject string
}

// ValidSubject accepts what OpenID Connect allows as a subject, at most 255
// ASCII characters, unless it could change the path of an address.
func ValidSubject(subject string) bool {
	return subject != "" && len(subject) <= 255 && subject != "." && subject != ".." &&
		strings.IndexFunc(subject, func(r rune) bool { return r <= ' ' || r > '~' }) == -1
}

// Key is what its owner may see of a key at any time.
type Key struct {
	ID       string
	Name     string
	Scopes   []Scope
	Created  time.Time
	Expires  time.Time
	LastUsed *time.Time // to the minute
	Revoked  *time.Time
}

// Active reports whether the key can still be used.
func (k Key) Active(now time.Time) bool {
	return k.Revoked == nil && (k.Expires.IsZero() || now.Before(k.Expires))
}

// Record is a stored key. It holds a digest and not the secret.
type Record struct {
	Key
	Owner  Owner
	Digest [sha256.Size]byte
	// RequestID names the form which asked for the key and makes one at most.
	RequestID string
}

// newToken makes a key. A plain digest is enough to store it: nobody can guess
// 256 random bits, so there is nothing for a slow hash to protect.
func newToken() (token, id string, digest [sha256.Size]byte) {
	random := make([]byte, (idLength+secretLength)/2)
	_, _ = rand.Read(random) // never fails, see crypto/rand
	text := hex.EncodeToString(random)
	id = text[:idLength]
	token = Prefix + id + "_" + text[idLength:]
	return token, id, sha256.Sum256([]byte(token))
}

// Claimed reports whether any credential in the values of a header or setting
// begins with Prefix, well-formed or not. Commas and white space separate
// credentials. A shared key may hold Prefix further in.
func Claimed(values ...string) bool {
	for _, value := range values {
		for _, credential := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			if strings.HasPrefix(credential, Prefix) {
				return true
			}
		}
	}
	return false
}

// parse returns the public identifier of a well-formed key.
func parse(token string) (id string, ok bool) {
	rest, ok := strings.CutPrefix(token, Prefix)
	if !ok || len(rest) != idLength+1+secretLength || rest[idLength] != '_' {
		return "", false
	}
	id = rest[:idLength]
	return id, isHex(id) && isHex(rest[idLength+1:])
}

func isHex(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') }) == -1
}

// validName accepts a name which can be shown in one line as it is.
func validName(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && utf8.ValidString(name) && utf8.RuneCountInString(name) <= MaxNameRunes &&
		strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) == -1
}

// Principal is the bearer of an accepted key during one request.
type Principal struct {
	KeyID  string
	Owner  Owner
	Scopes []Scope
}

// Allows reports whether the key opens a tool.
func (p *Principal) Allows(tool string) bool {
	scope, known := tools[tool]
	return known && grantsScope(p.Scopes, scope)
}

func grantsScope(scopes []Scope, scope Scope) bool {
	return slices.Contains(scopes, scope) ||
		((scope == ScopeCreateWorkspace || scope == ScopeDeleteWorkspace) && slices.Contains(scopes, ScopeEdit))
}

type contextKey struct{}

// NewContext marks a request as made with a personal key.
func NewContext(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// FromContext returns the key of a request which was made with one.
func FromContext(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(contextKey{}).(*Principal)
	return p, ok
}
