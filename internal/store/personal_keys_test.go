package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/testdb"
	"github.com/vibak-mutant/vedasila/migrations"
)

var keyOwner = personalkey.Owner{Issuer: "https://id.example.org/realms/docs", Subject: "reader-1"}

func keyRecord(n int, owner personalkey.Owner) personalkey.Record {
	id := fmt.Sprintf("%016x", n)
	return personalkey.Record{
		Key:   personalkey.Key{ID: id, Name: "key " + id, Scopes: personalkey.Scopes()},
		Owner: owner, Digest: sha256.Sum256([]byte(id)), RequestID: "form-" + id,
	}
}

func newPgKeys(t *testing.T) (*PersonalKeys, *pgxpool.Pool) {
	t.Helper()
	pool := testdb.NewPool(t)
	if err := MigratePersonalKeys(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return NewPersonalKeys(pool), pool
}

const repeatableName = "vedasila-repeatable"

// newRepeatablePool opens up to two connections to the database of pool which
// default to repeatable read.
func newRepeatablePool(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	cfg.ConnConfig.RuntimeParams["application_name"] = repeatableName
	cfg.MaxConns = 2
	repeatable, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(repeatable.Close)
	var isolation string
	if err := repeatable.QueryRow(t.Context(), "SHOW transaction_isolation").Scan(&isolation); err != nil || isolation != "repeatable read" {
		t.Fatalf("default isolation %q, %v", isolation, err)
	}
	return repeatable
}

// waitForBlocked returns once the server shows that number of connections of
// newRepeatablePool behind a lock.
func waitForBlocked(ctx context.Context, t *testing.T, pool *pgxpool.Pool, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND application_name = $1 AND cardinality(pg_blocking_pids(pid)) > 0`,
			repeatableName).Scan(&blocked); err != nil {
			t.Fatalf("count blocked connections: %v", err)
		}
		if blocked == want {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%d connections wait for the row, want %d", blocked, want)
		}
	}
}

func TestMemoryPersonalKeys(t *testing.T) { testPersonalKeys(t, NewMemoryPersonalKeys(time.Now)) }

func TestPgPersonalKeys(t *testing.T) {
	s, _ := newPgKeys(t)
	testPersonalKeys(t, s)
}

// testPersonalKeys holds for both implementations.
func testPersonalKeys(t *testing.T, s personalkey.Store) {
	ctx := t.Context()
	record := keyRecord(1, keyOwner)
	key, err := s.Create(ctx, record, 24*time.Hour)
	if err != nil || key.ID != record.ID || key.Name != record.Name || !slices.Equal(key.Scopes, record.Scopes) || key.LastUsed != nil || key.Revoked != nil ||
		key.Expires.Sub(key.Created) != 24*time.Hour || time.Since(key.Created).Abs() > time.Minute {
		t.Fatalf("create: %+v %v", key, err)
	}
	again := keyRecord(2, keyOwner)
	again.RequestID = record.RequestID
	if _, err := s.Create(ctx, again, time.Hour); !errors.Is(err, personalkey.ErrRepeated) {
		t.Errorf("the same form: %v", err)
	}
	for _, stranger := range []personalkey.Owner{{Issuer: keyOwner.Issuer, Subject: "reader-2"}, {Issuer: "https://id.example.net/realms/docs", Subject: keyOwner.Subject}} {
		if err := s.Revoke(ctx, stranger, key.ID); !errors.Is(err, personalkey.ErrNotFound) {
			t.Errorf("revoked by %v: %v", stranger, err)
		}
		if keys, err := s.List(ctx, stranger); err != nil || len(keys) != 0 {
			t.Errorf("%v sees %v %v", stranger, keys, err)
		}
	}
	found, active, err := s.Find(ctx, key.ID)
	if err != nil || !active || found.Digest != record.Digest || found.Owner != keyOwner {
		t.Errorf("find: %+v %v %v", found, active, err)
	}
	if _, _, err := s.Find(ctx, strings.Repeat("f", 16)); !errors.Is(err, personalkey.ErrNotFound) {
		t.Errorf("find nothing: %v", err)
	}
	for range 2 {
		if active, err := s.Use(ctx, key.ID); err != nil || !active {
			t.Errorf("use: %v %v", active, err)
		}
	}
	if found, _, _ := s.Find(ctx, key.ID); found.LastUsed == nil || !found.LastUsed.Equal(found.LastUsed.Truncate(time.Minute)) || time.Since(*found.LastUsed) > 2*time.Minute {
		t.Errorf("last used %v", found.LastUsed)
	}
	if err := s.Revoke(ctx, keyOwner, key.ID); err != nil {
		t.Fatal(err)
	}
	first, active, _ := s.Find(ctx, key.ID)
	if active || first.Revoked == nil {
		t.Error("active after the revocation")
	}
	if err := s.Revoke(ctx, keyOwner, key.ID); err != nil {
		t.Errorf("revoke again: %v", err)
	}
	if second, _, _ := s.Find(ctx, key.ID); second.Revoked == nil || !second.Revoked.Equal(*first.Revoked) {
		t.Error("the time of the revocation moved")
	}
	if active, err := s.Use(ctx, key.ID); err != nil || active {
		t.Errorf("use of a revoked key: %v %v", active, err)
	}
	if active, err := s.Use(ctx, strings.Repeat("f", 16)); err != nil || active {
		t.Errorf("use of nothing: %v %v", active, err)
	}

	// Parallel forms cannot pass the limit. Revoked keys do not count.
	const wantActive = 20 // the required limit, independent of the production constant
	var made, refused atomic.Int64
	var wg sync.WaitGroup
	for n := range 2 * wantActive {
		wg.Go(func() {
			switch _, err := s.Create(ctx, keyRecord(100+n, keyOwner), time.Hour); {
			case err == nil:
				made.Add(1)
			case errors.Is(err, personalkey.ErrLimit):
				refused.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if made.Load() != wantActive || refused.Load() != wantActive {
		t.Errorf("made %d, refused %d", made.Load(), refused.Load())
	}
	if _, err := s.Create(ctx, keyRecord(500, personalkey.Owner{Issuer: keyOwner.Issuer, Subject: "reader-2"}), time.Hour); err != nil {
		t.Errorf("the limit of one owner holds for another: %v", err)
	}
	keys, err := s.List(ctx, keyOwner)
	if err != nil || len(keys) != wantActive+1 || keys[len(keys)-1].ID != key.ID {
		t.Fatalf("list of %d keys, %v", len(keys), err)
	}
	if err := s.Revoke(ctx, keyOwner, keys[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, keyRecord(501, keyOwner), time.Hour); err != nil {
		t.Errorf("room after a revocation: %v", err)
	}
}

// One form sent many times at once makes one key.
func TestPgPersonalKeysRepeatedForm(t *testing.T) {
	s, _ := newPgKeys(t)
	var made atomic.Int64
	var wg sync.WaitGroup
	for n := range 10 {
		wg.Go(func() {
			record := keyRecord(n+1, keyOwner)
			record.RequestID = "one form"
			if _, err := s.Create(t.Context(), record, time.Hour); err == nil {
				made.Add(1)
			} else if !errors.Is(err, personalkey.ErrRepeated) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if made.Load() != 1 {
		t.Errorf("%d keys", made.Load())
	}
}

// Two forms which waited for the lock of their owner share the last free place,
// also when the connections default to repeatable read: there a transaction would
// keep the snapshot from before the wait and miss the key of the other form.
func TestPgPersonalKeysLimitAfterLockWait(t *testing.T) {
	// The required limit is 20, independent of the production constant.
	const activeBefore, wantActive = 19, 20
	s, pool := newPgKeys(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for n := range activeBefore {
		if _, err := s.Create(ctx, keyRecord(n+1, keyOwner), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	repeatable := newRepeatablePool(t, pool)

	lock := "personal-keys:" + keyOwner.Issuer + " " + keyOwner.Subject
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext($2))", advisoryLockNamespace, lock); err != nil {
		t.Fatal(err)
	}
	waiting := NewPersonalKeys(repeatable)
	results := make(chan error, 2)
	for n := range 2 {
		record := keyRecord(100+n, keyOwner)
		go func() {
			_, err := waiting.Create(ctx, record, time.Hour)
			results <- err
		}()
	}

	// Release the lock only after the server shows both transactions behind it.
	limit, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiters int
		if err := pool.QueryRow(limit, `SELECT count(DISTINCT pid) FROM pg_locks
			WHERE locktype = 'advisory' AND classid = $1::int4::oid AND objid = hashtext($2)::oid
			AND objsubid = 2 AND mode = 'ExclusiveLock' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, advisoryLockNamespace, lock).Scan(&waiters); err != nil {
			t.Fatalf("count waiting transactions: %v", err)
		}
		if waiters == 2 {
			break
		}
		select {
		case err := <-results:
			t.Fatalf("a form finished without the lock: %v", err)
		case <-ticker.C:
		case <-limit.Done():
			t.Fatalf("%d transactions wait for the lock, want 2", waiters)
		}
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	made, refused := 0, 0
	for range 2 {
		switch err := <-results; {
		case err == nil:
			made++
		case errors.Is(err, personalkey.ErrLimit):
			refused++
		default:
			t.Errorf("create after the wait: %v", err)
		}
	}
	if made != 1 || refused != 1 {
		t.Errorf("made %d, refused %d, want one of each", made, refused)
	}
	var active int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM personal_access_keys WHERE issuer = $1 AND subject = $2 AND "+personalKeyActive,
		keyOwner.Issuer, keyOwner.Subject).Scan(&active); err != nil || active != wantActive {
		t.Errorf("%d active keys, want %d, %v", active, wantActive, err)
	}
}

// The first requests of a minute wait for one row. The one which comes second
// finds it changed, which repeatable read would report as a serialization failure.
func TestPgPersonalKeysParallelUse(t *testing.T) {
	s, pool := newPgKeys(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	record := keyRecord(1, keyOwner)
	if _, err := s.Create(ctx, record, time.Hour); err != nil {
		t.Fatal(err)
	}
	waiting := NewPersonalKeys(newRepeatablePool(t, pool))
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, "SELECT FROM personal_access_keys WHERE id = $1 FOR UPDATE", record.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		active bool
		err    error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			active, err := waiting.Use(ctx, record.ID)
			results <- result{active, err}
		}()
	}
	waitForBlocked(ctx, t, pool, 2)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := <-results; got.err != nil || !got.active {
			t.Errorf("use after the wait: %v %v", got.active, got.err)
		}
	}
	found, _, err := s.Find(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if found.LastUsed == nil || !found.LastUsed.Equal(found.LastUsed.Truncate(time.Minute)) || time.Since(*found.LastUsed).Abs() > 2*time.Minute {
		t.Errorf("last used %v", found.LastUsed)
	}
}

// A use and a revocation of one key wait for each other. Neither fails, and a
// use which waited for a revocation refuses the key.
func TestPgPersonalKeysUseAgainstRevoke(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		second      func(context.Context, *PersonalKeys, string) error
		used        bool
	}{
		{"revoke waits for use", "last_used_at = date_trunc('minute', now())", func(ctx context.Context, s *PersonalKeys, id string) error {
			return s.Revoke(ctx, keyOwner, id)
		}, true},
		{"use waits for revoke", "revoked_at = clock_timestamp()", func(ctx context.Context, s *PersonalKeys, id string) error {
			active, err := s.Use(ctx, id)
			if err == nil && active {
				return errors.New("used a revoked key")
			}
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, pool := newPgKeys(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			record := keyRecord(1, keyOwner)
			if _, err := s.Create(ctx, record, time.Hour); err != nil {
				t.Fatal(err)
			}
			waiting := NewPersonalKeys(newRepeatablePool(t, pool))
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(ctx)
			if _, err := blocker.Exec(ctx, "UPDATE personal_access_keys SET "+tc.first+" WHERE id = $1", record.ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tc.second(ctx, waiting, record.ID) }()
			waitForBlocked(ctx, t, pool, 1)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Errorf("after the wait: %v", err)
			}
			found, active, err := s.Find(ctx, record.ID)
			if err != nil {
				t.Fatal(err)
			}
			if active || found.Revoked == nil || (found.LastUsed != nil) != tc.used {
				t.Errorf("active %v, revoked %v, last used %v", active, found.Revoked, found.LastUsed)
			}
		})
	}
}

func TestPgPersonalKeysExpireAndRefuseBadRows(t *testing.T) {
	s, pool := newPgKeys(t)
	ctx := t.Context()
	if _, err := s.Create(ctx, keyRecord(1, keyOwner), personalkey.MaxDays*24*time.Hour); err != nil {
		t.Fatalf("the longest lifetime: %v", err)
	}
	if _, err := s.Create(ctx, keyRecord(2, keyOwner), personalkey.MaxDays*24*time.Hour+time.Second); err == nil {
		t.Error("a longer lifetime was stored")
	}
	if _, err := pool.Exec(ctx, "UPDATE personal_access_keys SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 hour'"); err != nil {
		t.Fatal(err)
	}
	id := keyRecord(1, keyOwner).ID
	if _, active, err := s.Find(ctx, id); err != nil || active {
		t.Errorf("expired key: %v %v", active, err)
	}
	if active, err := s.Use(ctx, id); err != nil || active {
		t.Errorf("use of an expired key: %v %v", active, err)
	}
	for _, change := range []string{"scopes = ARRAY['write']", "scopes = '{}'", "digest = 'short'", "id = 'x'", "name = ''"} {
		if _, err := pool.Exec(ctx, "UPDATE personal_access_keys SET "+change); err == nil {
			t.Errorf("stored %s", change)
		}
	}
}

// The table can appear beside a running and before an older release: the
// version of the schema stays the one which that release accepts.
func TestPgPersonalKeysMigration(t *testing.T) {
	pool := testdb.NewPool(t)
	ctx := t.Context()
	if err := RunMigrations(ctx, pool, 8); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := MigratePersonalKeys(ctx, pool); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	s := NewPersonalKeys(pool)
	record := keyRecord(1, keyOwner)
	if _, err := s.Create(ctx, record, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(RunMigrations(ctx, pool, 8), MigratePersonalKeys(ctx, pool)); err != nil {
		t.Fatalf("a further start: %v", err)
	}
	var version int
	if err := pool.QueryRow(ctx, "SELECT max(version) FROM vedasila_schema_migrations").Scan(&version); err != nil || version != 1 {
		t.Errorf("schema version %d, %v", version, err)
	}
	if _, active, err := s.Find(ctx, record.ID); err != nil || !active {
		t.Errorf("the key after a further start: %v %v", active, err)
	}

	if _, err := pool.Exec(ctx, migrations.PersonalKeysDown); err == nil {
		t.Fatal("removed active keys")
	}
	if err := s.Revoke(ctx, keyOwner, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, migrations.PersonalKeysDown); err != nil {
		t.Fatal(err)
	}
	if err := MigratePersonalKeys(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

// personalKeysBeforeEdit is the schema of the releases without the edit scope.
// It stays as it was released.
const personalKeysBeforeEdit = `
CREATE TABLE IF NOT EXISTS personal_access_keys (
    id           TEXT PRIMARY KEY CHECK (id ~ '^[0-9a-f]{16}$'),
    issuer       TEXT NOT NULL CHECK (issuer <> ''),
    subject      TEXT NOT NULL CHECK (subject <> ''),
    name         TEXT NOT NULL CHECK (name <> ''),
    digest       BYTEA NOT NULL CHECK (octet_length(digest) = 32),
    scopes       TEXT[] NOT NULL CHECK (cardinality(scopes) > 0 AND scopes <@ ARRAY['search', 'read']),
    request_id   TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL,
    expires_at   TIMESTAMPTZ NOT NULL,
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,
    UNIQUE (issuer, subject, request_id),
    CHECK (expires_at > created_at AND expires_at <= created_at + interval '8760 hours')
);`

// An installed table learns the edit scope once. The keys in it stay as they
// are, and a further start neither replaces nor checks the constraint again.
func TestPgPersonalKeysEditScopeUpgrade(t *testing.T) {
	pool := testdb.NewPool(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, personalKeysBeforeEdit); err != nil {
		t.Fatal(err)
	}
	s := NewPersonalKeys(pool)
	issued := [][]personalkey.Scope{{"search"}, {"read"}, {"search", "read"}}
	for n, scopes := range issued {
		record := keyRecord(n+1, keyOwner)
		record.Scopes = scopes
		if _, err := s.Create(ctx, record, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	refused := keyRecord(10, keyOwner)
	refused.Scopes = []personalkey.Scope{"edit"}
	if _, err := s.Create(ctx, refused, time.Hour); err == nil {
		t.Fatal("the former schema accepts edit")
	}

	// xmin changes when a row is written, even with the same values.
	rows := func() (state string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT string_agg(k.xmin::text || ' ' || to_jsonb(k)::text, E'\n' ORDER BY k.id)
			FROM personal_access_keys k`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	// A constraint which was replaced has another OID.
	constraint := func() (oid uint32) {
		t.Helper()
		var validated bool
		if err := pool.QueryRow(ctx, `SELECT oid, convalidated FROM pg_constraint
			WHERE conrelid = 'personal_access_keys'::regclass AND conname = 'personal_access_keys_scopes_check'`).Scan(&oid, &validated); err != nil {
			t.Fatal(err)
		}
		if !validated {
			t.Error("the constraint is not validated")
		}
		return oid
	}
	before, former := rows(), constraint()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := MigratePersonalKeys(ctx, pool); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	upgraded := constraint()
	if upgraded == former {
		t.Error("the former constraint is still there")
	}
	if err := MigratePersonalKeys(ctx, pool); err != nil {
		t.Fatalf("a further start: %v", err)
	}
	if again := constraint(); again != upgraded {
		t.Errorf("a further start replaced constraint %d by %d", upgraded, again)
	}
	if after := rows(); after != before {
		t.Errorf("the issued keys changed from\n%s\nto\n%s", before, after)
	}
	for n, scopes := range issued {
		found, active, err := s.Find(ctx, keyRecord(n+1, keyOwner).ID)
		if err != nil || !active || !slices.Equal(found.Scopes, scopes) {
			t.Errorf("issued key with %q: %q %v %v", scopes, found.Scopes, active, err)
		}
	}
	testScopeConstraint(t, pool)

	record := keyRecord(11, keyOwner)
	key, err := s.Create(ctx, record, 0)
	if err != nil || !key.Expires.IsZero() {
		t.Fatalf("create a key without expiration after upgrade: %v", err)
	}
	if _, active, err := s.Find(ctx, record.ID); err != nil || !active {
		t.Fatalf("find a key without expiration: %v %v", active, err)
	}
	if err := s.Revoke(ctx, keyOwner, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, active, err := s.Find(ctx, record.ID); err != nil || active {
		t.Fatalf("find a revoked key without expiration: %v %v", active, err)
	}
}

func TestPgPersonalKeysEditScopeNewTable(t *testing.T) {
	_, pool := newPgKeys(t)
	testScopeConstraint(t, pool)
}

// testScopeConstraint checks which scopes the table accepts.
func testScopeConstraint(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	s := NewPersonalKeys(pool)
	owner := personalkey.Owner{Issuer: keyOwner.Issuer, Subject: "scopes"}
	for n, tc := range []struct {
		scopes []personalkey.Scope
		stored bool
	}{
		{[]personalkey.Scope{"search"}, true},
		{[]personalkey.Scope{"read"}, true},
		{[]personalkey.Scope{"edit"}, true},
		{[]personalkey.Scope{"workspace_create"}, true},
		{[]personalkey.Scope{"workspace_delete"}, true},
		{[]personalkey.Scope{"search", "read"}, true},
		{[]personalkey.Scope{"search", "edit"}, true},
		{[]personalkey.Scope{"read", "edit"}, true},
		{[]personalkey.Scope{"search", "read", "edit"}, true},
		{nil, false},
		{[]personalkey.Scope{}, false},
		{[]personalkey.Scope{""}, false},
		{[]personalkey.Scope{"write"}, false},
		{[]personalkey.Scope{"Edit"}, false},
		{[]personalkey.Scope{"edit", "maintenance"}, false},
		{[]personalkey.Scope{"search", "read", "edit", "reindex"}, false},
	} {
		record := keyRecord(1000+n, owner)
		record.Scopes = tc.scopes
		key, err := s.Create(t.Context(), record, time.Hour)
		if tc.stored && (err != nil || !slices.Equal(key.Scopes, tc.scopes)) {
			t.Errorf("%q: stored %q, %v", tc.scopes, key.Scopes, err)
		}
		if !tc.stored && err == nil {
			t.Errorf("stored %q", tc.scopes)
		}
	}
	if _, err := pool.Exec(t.Context(), "UPDATE personal_access_keys SET scopes = ARRAY['edit', NULL]"); err == nil {
		t.Error("stored a scope without a value")
	}
}

func TestPgPersonalKeysUnavailable(t *testing.T) {
	s, _ := newPgKeys(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := s.Find(ctx, keyRecord(1, keyOwner).ID); err == nil || errors.Is(err, personalkey.ErrNotFound) {
		t.Errorf("find: %v", err)
	}
	if active, err := s.Use(ctx, keyRecord(1, keyOwner).ID); err == nil || active {
		t.Errorf("use: %v %v", active, err)
	}
}
