package store

import (
	"context"
	"encoding/json"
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

// The catalog lists the workspaces and their sources: those of the
// configuration and those added in the web interface.
const (
	CatalogConfig = "config"
	CatalogUI     = "ui"
)

// CatalogWorkspace is a workspace of the catalog.
type CatalogWorkspace struct {
	ID      string
	Name    string
	Unnamed bool   // the built-in workspace before anybody named it
	Origin  string // CatalogConfig or CatalogUI
	// Position orders the workspaces of the configuration, Seq those of the web
	// interface. The store assigns Seq.
	Position int
	Seq      int64
	// Retired marks an entry which the configuration no longer has.
	Retired       bool
	AuthorIssuer  string
	AuthorSubject string
}

// CatalogSource is a source of the catalog. Definition holds its settings
// without any secret.
type CatalogSource struct {
	Name          string
	Workspace     string
	Origin        string
	Position      int
	Seq           int64
	Definition    json.RawMessage
	Retired       bool
	RequestID     string // of the submitted form, empty for the configuration
	AuthorIssuer  string
	AuthorSubject string
	// PollCode is the failure of the last pass, empty after a successful one.
	// PolledAt is zero before the first one.
	PollCode string
	PolledAt time.Time
}

// Catalog is the whole content of the catalog, each list in the order of Seq.
type Catalog struct {
	Workspaces []CatalogWorkspace
	Sources    []CatalogSource
}

// NameUsed reports whether the index holds anything under the name of a source.
type NameUsed func(ctx context.Context, name string) (bool, error)

// CatalogStore keeps the catalog.
type CatalogStore interface {
	LoadCatalog(ctx context.Context) (Catalog, error)
	// UpdateCatalog runs change while no other update runs anywhere and writes
	// the entries it returns, by workspace ID and source name, in one
	// transaction. It writes nothing when change fails. The poll fields are not
	// written.
	UpdateCatalog(ctx context.Context, change func(current Catalog, used NameUsed) (Catalog, error)) error
	// SetSourcePoll records how the last pass of a source went.
	SetSourcePoll(ctx context.Context, name, code string) error
	// ConfirmRebuilt records that the index was rebuilt after the given clear,
	// if covers accepts the catalog. No update runs between that look and the
	// record. The index is in the same database as the catalog: index is what
	// takes the record of a catalog which has none.
	ConfirmRebuilt(ctx context.Context, cleared int64, covers func(Catalog) bool, index ClearMarker) error
}

// MigrateCatalog adds the catalog tables outside the versioned schema, so that
// earlier releases still start on the database. With the tables in place no
// privilege to create one is needed. RunMigrations has to run before.
func MigrateCatalog(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::int4, hashtext('migrations'))", advisoryLockNamespace); err != nil {
			return fmt.Errorf("acquire migrations advisory lock: %w", err)
		}
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '30s'"); err != nil {
			return fmt.Errorf("set lock timeout: %w", err)
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT to_regclass('catalog_sources') IS NOT NULL").Scan(&exists); err != nil {
			return fmt.Errorf("check catalog schema: %w", err)
		}
		if exists {
			return nil
		}
		if _, err := tx.Exec(ctx, migrations.CatalogUp); err != nil {
			return fmt.Errorf("apply catalog schema: %w", err)
		}
		return nil
	})
}

// PgCatalog keeps the catalog in PostgreSQL.
type PgCatalog struct{ pool *pgxpool.Pool }

var _ CatalogStore = (*PgCatalog)(nil)

// NewPgCatalog returns the store. MigrateCatalog has to run before.
func NewPgCatalog(pool *pgxpool.Pool) *PgCatalog { return &PgCatalog{pool: pool} }

// LoadCatalog reads both lists from one snapshot.
func (s *PgCatalog) LoadCatalog(ctx context.Context) (Catalog, error) {
	var c Catalog
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		c, err = readCatalog(ctx, tx)
		return err
	})
	if err != nil {
		return Catalog{}, fmt.Errorf("load catalog: %w", err)
	}
	return c, nil
}

func readCatalog(ctx context.Context, tx pgx.Tx) (Catalog, error) {
	var c Catalog
	rows, err := tx.Query(ctx, `SELECT id, name, unnamed, origin, position, seq, retired, author_issuer, author_subject
		FROM catalog_workspaces ORDER BY seq`)
	if err != nil {
		return c, err
	}
	c.Workspaces, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (w CatalogWorkspace, err error) {
		err = row.Scan(&w.ID, &w.Name, &w.Unnamed, &w.Origin, &w.Position, &w.Seq, &w.Retired, &w.AuthorIssuer, &w.AuthorSubject)
		return w, err
	})
	if err != nil {
		return c, err
	}
	rows, err = tx.Query(ctx, `SELECT name, workspace_id, origin, position, seq, definition, retired,
		COALESCE(request_id, ''), author_issuer, author_subject, poll_code, polled_at FROM catalog_sources ORDER BY seq`)
	if err != nil {
		return c, err
	}
	c.Sources, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (src CatalogSource, err error) {
		var polled *time.Time
		var definition []byte
		err = row.Scan(&src.Name, &src.Workspace, &src.Origin, &src.Position, &src.Seq, &definition, &src.Retired,
			&src.RequestID, &src.AuthorIssuer, &src.AuthorSubject, &src.PollCode, &polled)
		src.Definition = definition
		if polled != nil {
			src.PolledAt = *polled
		}
		return src, err
	})
	return c, err
}

// locked runs fn on the current catalog in a transaction which holds the one
// lock of all replicas. fn must not take another connection of the pool, which
// may have none left.
func (s *PgCatalog) locked(ctx context.Context, fn func(pgx.Tx, Catalog) error) error {
	return pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('vedasila:catalog', 0))"); err != nil {
			return fmt.Errorf("lock catalog: %w", err)
		}
		current, err := readCatalog(ctx, tx)
		if err != nil {
			return fmt.Errorf("read catalog: %w", err)
		}
		return fn(tx, current)
	})
}

// ConfirmRebuilt writes the record in the transaction which holds the lock.
func (s *PgCatalog) ConfirmRebuilt(ctx context.Context, cleared int64, covers func(Catalog) bool, _ ClearMarker) error {
	return s.locked(ctx, func(tx pgx.Tx, current Catalog) error {
		if !covers(current) {
			return nil
		}
		if _, err := tx.Exec(ctx, markRebuilt, cleared); err != nil {
			return fmt.Errorf("mark index rebuilt: %w", err)
		}
		return nil
	})
}

// UpdateCatalog serialises the updates of all replicas with one lock.
func (s *PgCatalog) UpdateCatalog(ctx context.Context, change func(Catalog, NameUsed) (Catalog, error)) error {
	return s.updateCatalog(ctx, change, nil)
}

// UpdateCatalogForKey checks the credential under the same transaction as the
// catalog change. Revocation must either precede this check or wait until the
// write commits.
func (s *PgCatalog) UpdateCatalogForKey(ctx context.Context, principal *personalkey.Principal, scope personalkey.Scope, checkOwner func(context.Context, personalkey.Owner) error, change func(Catalog, NameUsed) (Catalog, error)) error {
	return s.updateCatalog(ctx, change, func(tx pgx.Tx) error {
		// The directory check needs no database connection. Check it after
		// waiting for the catalog but before locking the key row.
		if err := checkOwner(ctx, principal.Owner); err != nil {
			return err
		}
		var live string
		err := tx.QueryRow(ctx, `SELECT id FROM personal_access_keys
			WHERE id = $1 AND issuer = $2 AND subject = $3 AND ($4 = ANY(scopes) OR $5 = ANY(scopes))
			AND `+personalKeyActive+` FOR SHARE`,
			principal.KeyID, principal.Owner.Issuer, principal.Owner.Subject, string(scope), string(personalkey.ScopeEdit)).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) {
			return personalkey.ErrDenied
		}
		return err
	})
}

func (s *PgCatalog) updateCatalog(ctx context.Context, change func(Catalog, NameUsed) (Catalog, error), check func(pgx.Tx) error) error {
	return s.locked(ctx, func(tx pgx.Tx, current Catalog) error {
		delta, err := change(current, func(ctx context.Context, name string) (used bool, err error) {
			err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM source_bindings WHERE repo = $1)
				OR EXISTS (SELECT FROM source_poll_state WHERE repo = $1)
				OR EXISTS (SELECT FROM chunks WHERE repo = $1)
				OR EXISTS (SELECT FROM indexed_empty_files WHERE repo = $1)`, name).Scan(&used)
			return used, err
		})
		if err != nil {
			return err
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		for _, w := range delta.Workspaces {
			if _, err := tx.Exec(ctx, `INSERT INTO catalog_workspaces
				(id, name, unnamed, origin, position, retired, author_issuer, author_subject)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
				ON CONFLICT (id) DO UPDATE SET name = excluded.name, unnamed = excluded.unnamed, origin = excluded.origin,
					position = excluded.position, retired = excluded.retired,
					author_issuer = CASE WHEN catalog_workspaces.author_subject = '' THEN excluded.author_issuer
						ELSE catalog_workspaces.author_issuer END,
					author_subject = CASE WHEN catalog_workspaces.author_subject = '' THEN excluded.author_subject
						ELSE catalog_workspaces.author_subject END`,
				w.ID, w.Name, w.Unnamed, w.Origin, w.Position, w.Retired, w.AuthorIssuer, w.AuthorSubject); err != nil {
				return fmt.Errorf("write catalog workspace: %w", err)
			}
		}
		for _, src := range delta.Sources {
			if _, err := tx.Exec(ctx, `INSERT INTO catalog_sources
				(name, workspace_id, origin, position, definition, retired, request_id, author_issuer, author_subject)
				VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $9)
				ON CONFLICT (name) DO UPDATE SET workspace_id = excluded.workspace_id, origin = excluded.origin,
					position = excluded.position, definition = excluded.definition, retired = excluded.retired`,
				src.Name, src.Workspace, src.Origin, src.Position, []byte(src.Definition), src.Retired, src.RequestID,
				src.AuthorIssuer, src.AuthorSubject); err != nil {
				return fmt.Errorf("write catalog source: %w", err)
			}
		}
		return nil
	})
}

// SetSourcePoll writes only a change, so that regular polling does not rewrite
// the row every time.
func (s *PgCatalog) SetSourcePoll(ctx context.Context, name, code string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE catalog_sources SET poll_code = $2, polled_at = clock_timestamp()
		WHERE name = $1 AND (polled_at IS NULL OR poll_code <> $2)`, name, code); err != nil {
		return fmt.Errorf("record source poll: %w", err)
	}
	return nil
}

// MemoryCatalog keeps the catalog of an installation without a database.
type MemoryCatalog struct {
	mu      sync.Mutex
	content Catalog
	seq     int64
}

var _ CatalogStore = (*MemoryCatalog)(nil)

// NewMemoryCatalog returns an empty catalog.
func NewMemoryCatalog() *MemoryCatalog { return &MemoryCatalog{} }

func (c Catalog) clone() Catalog {
	out := Catalog{Workspaces: slices.Clone(c.Workspaces), Sources: slices.Clone(c.Sources)}
	for i := range out.Sources {
		out.Sources[i].Definition = slices.Clone(out.Sources[i].Definition)
	}
	return out
}

// LoadCatalog returns a copy.
func (m *MemoryCatalog) LoadCatalog(context.Context) (Catalog, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.content.clone(), nil
}

// UpdateCatalog applies the change as PostgreSQL does.
func (m *MemoryCatalog) UpdateCatalog(_ context.Context, change func(Catalog, NameUsed) (Catalog, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delta, err := change(m.content.clone(), func(context.Context, string) (bool, error) { return false, nil })
	if err != nil {
		return err
	}
	next := m.content.clone()
	for _, w := range delta.clone().Workspaces {
		if i := slices.IndexFunc(next.Workspaces, func(have CatalogWorkspace) bool { return have.ID == w.ID }); i >= 0 {
			old := next.Workspaces[i]
			w.Seq = old.Seq
			// An author is recorded once, also for an entry which had none.
			if old.AuthorSubject != "" {
				w.AuthorIssuer, w.AuthorSubject = old.AuthorIssuer, old.AuthorSubject
			}
			next.Workspaces[i] = w
			continue
		}
		m.seq++
		w.Seq = m.seq
		next.Workspaces = append(next.Workspaces, w)
	}
	for _, src := range delta.clone().Sources {
		if i := slices.IndexFunc(next.Sources, func(have CatalogSource) bool { return have.Name == src.Name }); i >= 0 {
			old := next.Sources[i]
			src.Seq, src.RequestID, src.AuthorIssuer, src.AuthorSubject = old.Seq, old.RequestID, old.AuthorIssuer, old.AuthorSubject
			src.PollCode, src.PolledAt = old.PollCode, old.PolledAt
			next.Sources[i] = src
			continue
		}
		if src.RequestID != "" && slices.ContainsFunc(next.Sources, func(have CatalogSource) bool { return have.RequestID == src.RequestID }) {
			return errors.New("write catalog source: the request is already recorded")
		}
		m.seq++
		src.Seq = m.seq
		next.Sources = append(next.Sources, src)
	}
	m.content = next
	return nil
}

// ConfirmRebuilt holds off every update while index takes the record.
func (m *MemoryCatalog) ConfirmRebuilt(ctx context.Context, cleared int64, covers func(Catalog) bool, index ClearMarker) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !covers(m.content.clone()) {
		return nil
	}
	return index.MarkRebuilt(ctx, cleared)
}

// SetSourcePoll records the pass.
func (m *MemoryCatalog) SetSourcePoll(_ context.Context, name, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.content.Sources {
		if s := &m.content.Sources[i]; s.Name == name && (s.PolledAt.IsZero() || s.PollCode != code) {
			s.PollCode, s.PolledAt = code, time.Now()
		}
	}
	return nil
}
