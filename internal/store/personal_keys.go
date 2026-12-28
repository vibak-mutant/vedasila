package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/migrations"
)

// maxListedKeys bounds the list of one owner, whose former keys stay.
const maxListedKeys = 100

// MigratePersonalKeys creates the table of the personal access keys under the
// lock of RunMigrations.
func MigratePersonalKeys(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext('migrations'))", advisoryLockNamespace); err != nil {
			return fmt.Errorf("acquire migrations advisory lock: %w", err)
		}
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '30s'"); err != nil {
			return fmt.Errorf("set lock timeout: %w", err)
		}
		if _, err := tx.Exec(ctx, migrations.PersonalKeysUp); err != nil {
			return fmt.Errorf("apply personal keys schema: %w", err)
		}
		return nil
	})
}

// PersonalKeys keeps the personal access keys in PostgreSQL.
type PersonalKeys struct{ pool *pgxpool.Pool }

var _ personalkey.Store = (*PersonalKeys)(nil)

// NewPersonalKeys returns the store. MigratePersonalKeys has to run before.
func NewPersonalKeys(pool *pgxpool.Pool) *PersonalKeys { return &PersonalKeys{pool: pool} }

const personalKeyColumns = "id, name, scopes, created_at, expires_at, last_used_at, revoked_at"

// personalKeyActive is decided by the clock of the database, which all replicas
// share.
// The zero timestamp represents a key without an expiration date.
const personalKeyNoExpiry = "TIMESTAMPTZ '0001-01-01 00:00:00+00'"

const personalKeyActive = "(revoked_at IS NULL AND (expires_at = " + personalKeyNoExpiry + " OR expires_at > clock_timestamp()))"

// keyFields are the targets of personalKeyColumns.
func keyFields(key *personalkey.Key) []any {
	return []any{&key.ID, &key.Name, &key.Scopes, &key.Created, &key.Expires, &key.LastUsed, &key.Revoked}
}

func (s *PersonalKeys) Create(ctx context.Context, record personalkey.Record, lifetime time.Duration) (personalkey.Key, error) {
	var key personalkey.Key
	owner := record.Owner
	// Read committed gives the count a snapshot from after the wait for the lock,
	// even if the connection defaults to repeatable read.
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// The keys of one owner are made one after another. The next statement
		// then sees what the former holder of the lock has committed.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext($2))", advisoryLockNamespace,
			"personal-keys:"+owner.Issuer+" "+owner.Subject); err != nil {
			return fmt.Errorf("lock personal keys: %w", err)
		}
		var active, repeated int
		if err := tx.QueryRow(ctx, "SELECT count(*) FILTER (WHERE "+personalKeyActive+`), count(*) FILTER (WHERE request_id = $3)
			FROM personal_access_keys WHERE issuer = $1 AND subject = $2`, owner.Issuer, owner.Subject, record.RequestID).Scan(&active, &repeated); err != nil {
			return fmt.Errorf("count personal keys: %w", err)
		}
		if repeated > 0 {
			return personalkey.ErrRepeated
		}
		if active >= personalkey.MaxActive {
			return personalkey.ErrLimit
		}
		if err := tx.QueryRow(ctx, `INSERT INTO personal_access_keys (id, issuer, subject, name, digest, scopes, request_id, created_at, expires_at)
			SELECT $1::text, $2::text, $3::text, $4::text, $5::bytea, $6::text[], $7::text, t.at, CASE WHEN $8::interval = interval '0' THEN `+personalKeyNoExpiry+` ELSE t.at + $8::interval END FROM (SELECT clock_timestamp() AS at) t
			RETURNING `+personalKeyColumns,
			record.ID, owner.Issuer, owner.Subject, record.Name, record.Digest[:], record.Scopes, record.RequestID, lifetime,
		).Scan(keyFields(&key)...); err != nil {
			return fmt.Errorf("insert personal key: %w", err)
		}
		return nil
	})
	if err != nil {
		return personalkey.Key{}, err
	}
	return key, nil
}

func (s *PersonalKeys) List(ctx context.Context, owner personalkey.Owner) ([]personalkey.Key, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+personalKeyColumns+` FROM personal_access_keys WHERE issuer = $1 AND subject = $2
		ORDER BY `+personalKeyActive+" DESC, created_at DESC, id LIMIT $3", owner.Issuer, owner.Subject, maxListedKeys)
	if err != nil {
		return nil, fmt.Errorf("list personal keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (key personalkey.Key, err error) {
		return key, row.Scan(keyFields(&key)...)
	})
	if err != nil {
		return nil, fmt.Errorf("list personal keys: %w", err)
	}
	return keys, nil
}

func (s *PersonalKeys) Find(ctx context.Context, id string) (personalkey.Record, bool, error) {
	var record personalkey.Record
	var digest []byte
	var active bool
	err := s.pool.QueryRow(ctx, "SELECT "+personalKeyColumns+", issuer, subject, digest, "+personalKeyActive+" FROM personal_access_keys WHERE id = $1", id).
		Scan(append(keyFields(&record.Key), &record.Owner.Issuer, &record.Owner.Subject, &digest, &active)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return personalkey.Record{}, false, personalkey.ErrNotFound
	}
	if err != nil {
		return personalkey.Record{}, false, fmt.Errorf("find personal key: %w", err)
	}
	if copy(record.Digest[:], digest) != len(record.Digest) {
		return personalkey.Record{}, false, errors.New("find personal key: malformed digest")
	}
	return record, active, nil
}

// Use writes at most once a minute for each key.
func (s *PersonalKeys) Use(ctx context.Context, id string) (bool, error) {
	var active bool
	// Parallel requests may wait for the row. Read committed then checks its new
	// version, where repeatable read would fail to serialize.
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE personal_access_keys SET last_used_at = date_trunc('minute', now())
			WHERE id = $1 AND `+personalKeyActive+` AND (last_used_at IS NULL OR last_used_at < date_trunc('minute', now()))`, id); err != nil {
			return fmt.Errorf("update last use: %w", err)
		}
		// A statement of its own sees a revocation which the update waited for.
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM personal_access_keys WHERE id = $1 AND "+personalKeyActive+")", id).Scan(&active); err != nil {
			return fmt.Errorf("check activity: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("use personal key: %w", err)
	}
	return active, nil
}

// Revoke keeps the time of the first call.
func (s *PersonalKeys) Revoke(ctx context.Context, owner personalkey.Owner, id string) error {
	var found bool
	// Read committed lets a revocation succeed after a wait for a parallel use.
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE personal_access_keys SET revoked_at = COALESCE(revoked_at, clock_timestamp())
			WHERE id = $1 AND issuer = $2 AND subject = $3`, id, owner.Issuer, owner.Subject)
		found = tag.RowsAffected() > 0
		return err
	})
	if err != nil {
		return fmt.Errorf("revoke personal key: %w", err)
	}
	if !found {
		return personalkey.ErrNotFound
	}
	return nil
}

// MemoryPersonalKeys keeps personal access keys in memory, for tests.
type MemoryPersonalKeys struct {
	mu      sync.Mutex
	records []personalkey.Record
	now     func() time.Time
}

var _ personalkey.Store = (*MemoryPersonalKeys)(nil)

// NewMemoryPersonalKeys returns an empty store with the given clock.
func NewMemoryPersonalKeys(now func() time.Time) *MemoryPersonalKeys {
	return &MemoryPersonalKeys{now: now}
}

func (s *MemoryPersonalKeys) Create(_ context.Context, record personalkey.Record, lifetime time.Duration) (personalkey.Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := 0
	for _, other := range s.records {
		if other.Owner != record.Owner {
			continue
		}
		if other.RequestID == record.RequestID {
			return personalkey.Key{}, personalkey.ErrRepeated
		}
		if other.Active(s.now()) {
			active++
		}
	}
	if active >= personalkey.MaxActive {
		return personalkey.Key{}, personalkey.ErrLimit
	}
	record.Created = s.now()
	if lifetime != 0 {
		record.Expires = record.Created.Add(lifetime)
	}
	s.records = append(s.records, record)
	return record.Key, nil
}

func (s *MemoryPersonalKeys) List(_ context.Context, owner personalkey.Owner) ([]personalkey.Key, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active, former []personalkey.Key
	for _, record := range slices.Backward(s.records) {
		if record.Owner != owner {
			continue
		}
		if record.Active(s.now()) {
			active = append(active, record.Key)
		} else {
			former = append(former, record.Key)
		}
	}
	keys := append(active, former...)
	return keys[:min(len(keys), maxListedKeys)], nil
}

// find returns the stored record. The caller holds the lock.
func (s *MemoryPersonalKeys) find(id string) *personalkey.Record {
	if i := slices.IndexFunc(s.records, func(r personalkey.Record) bool { return r.ID == id }); i >= 0 {
		return &s.records[i]
	}
	return nil
}

func (s *MemoryPersonalKeys) Find(_ context.Context, id string) (personalkey.Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.find(id)
	if record == nil {
		return personalkey.Record{}, false, personalkey.ErrNotFound
	}
	return *record, record.Active(s.now()), nil
}

func (s *MemoryPersonalKeys) Use(_ context.Context, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.find(id)
	if record == nil || !record.Active(s.now()) {
		return false, nil
	}
	used := s.now().Truncate(time.Minute)
	record.LastUsed = &used
	return true, nil
}

func (s *MemoryPersonalKeys) Revoke(_ context.Context, owner personalkey.Owner, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.find(id)
	if record == nil || record.Owner != owner {
		return personalkey.ErrNotFound
	}
	if record.Revoked == nil {
		now := s.now()
		record.Revoked = &now
	}
	return nil
}
