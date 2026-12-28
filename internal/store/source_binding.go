package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// SourceBinding says whose data the index rows of a source are. The name of a
// source stays when an operator gives it to another client or repository, so
// rows alone cannot tell.
type SourceBinding struct {
	Repo       string `json:"repo"`
	Workspace  string `json:"workspace"` // empty without Workspaces
	Kind       string `json:"kind"`
	Branch     string `json:"branch"`
	ClientRoot string `json:"client_root"`
	RemoteID   string `json:"remote_id"`  // stable name of a repository or digest of an API access, may be empty
	RemoteURL  string `json:"remote_url"` // normalized address of a repository
	Selection  string `json:"selection"`  // fingerprint of the settings which select documents
}

// ErrSourceRebound refuses the work of an instance whose configuration gives a
// source to another client than the instance which holds the source now.
var ErrSourceRebound = errors.New("the source is bound to another workspace or repository by another instance")

// SourceBinder is implemented by stores whose index outlives the process. All
// calls but PinSources are made under the repo lock.
type SourceBinder interface {
	// PinSources hides every row which is not bound to one of the sources from
	// all searches and listings, and refuses to publish others.
	PinSources(sources []SourceBinding)
	// ClaimSource binds the source and removes the rows of any other data
	// first, in one transaction. It reports whether it removed an index which
	// was there. Without takeover it leaves alone a source which another
	// instance has claimed differently within its lease.
	ClaimSource(ctx context.Context, b SourceBinding, takeover bool, lease time.Duration) (reset bool, err error)
	// ForgetSource drops a binding to other data before a pass without
	// Workspaces changes the index.
	ForgetSource(ctx context.Context, b SourceBinding) error
	// ConfirmSource records, without Workspaces, what a complete pass has
	// indexed. A later claim of the same data then keeps the index.
	ConfirmSource(ctx context.Context, b SourceBinding) error
}

const (
	bindingRecords = "::jsonb) AS p(repo text, workspace text, kind text, branch text, client_root text, remote_id text, remote_url text, selection text)"
	// sameData compares the binding b with the expected one p, except for the
	// client. An address counts only where a side has no stable name.
	sameData = `(b.kind = p.kind AND b.branch = p.branch AND b.selection = p.selection AND
		CASE WHEN b.remote_id <> '' AND p.remote_id <> '' THEN b.remote_id = p.remote_id ELSE b.remote_url = p.remote_url END)`
	sameBinding = "(p.repo = b.repo AND p.workspace = b.workspace AND p.client_root = b.client_root AND " + sameData + ")"
)

// boundRepos restricts repo to the sources which are bound as configured. The
// list is evaluated once per statement, in the snapshot which reads the rows.
func boundRepos(arg string) string {
	return ` AND repo = ANY(ARRAY(SELECT b.repo FROM source_bindings b
		JOIN jsonb_to_recordset(` + arg + bindingRecords + " ON " + sameBinding + "))"
}

// PinSources is called before the store serves searches and again when sources
// are added. The list is replaced as a whole, so every query sees one of them;
// a later list only ever holds more sources than an earlier one.
func (s *PgvectorStore) PinSources(sources []SourceBinding) {
	pinned := append([]SourceBinding{}, sources...)
	s.sources.Store(&pinned)
}

func (s *PgvectorStore) pinnedSources() []SourceBinding {
	if pinned := s.sources.Load(); pinned != nil {
		return *pinned
	}
	return nil
}

func (s *PgvectorStore) bound(filter SearchFilter) SearchFilter {
	filter.bindings = s.pinnedSources()
	return filter
}

// boundCondition is appended to a query which reads one of the index tables.
func (s *PgvectorStore) boundCondition(args ...any) (string, []any) {
	pinned := s.pinnedSources()
	if pinned == nil {
		return "", args
	}
	return boundRepos(fmt.Sprintf("$%d", len(args)+1)), append(args, pinned)
}

// checkBinding holds the binding of a pinned source until tx ends. An instance
// can lose the session of its repo lock and still go on publishing.
func (s *PgvectorStore) checkBinding(ctx context.Context, tx pgx.Tx, repo string) error {
	pinned := s.pinnedSources()
	if pinned == nil {
		return nil
	}
	i := slices.IndexFunc(pinned, func(b SourceBinding) bool { return b.Repo == repo })
	if i < 0 {
		return ErrSourceRebound
	}
	// The condition is on the locked row itself: PostgreSQL then checks it
	// again on the new version after waiting for a claim.
	var one int
	err := tx.QueryRow(ctx, "SELECT 1 FROM source_bindings b JOIN jsonb_to_recordset($1"+bindingRecords+
		" ON "+sameBinding+" FOR SHARE OF b", pinned[i:i+1]).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceRebound
	}
	if err != nil {
		return fmt.Errorf("check source binding: %w", err)
	}
	return nil
}

// inSourceTx runs a write to the index rows of repo while its binding is held.
// checkBinding needs read committed: the statements after it must see what a
// claim has committed while it waited.
func (s *PgvectorStore) inSourceTx(ctx context.Context, what, repo string, fn func(tx pgx.Tx) error) error {
	return s.inTxWithOptions(ctx, what, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := s.checkBinding(ctx, tx, repo); err != nil {
			return err
		}
		return fn(tx)
	})
}

// HasSearchableRows reads the same rows as an unfiltered search: with pinned
// sources those of a removed or rebound source do not count.
func (s *PgvectorStore) HasSearchableRows(ctx context.Context) (bool, error) {
	condition, args := s.boundCondition()
	var found bool
	if err := s.pool.QueryRow(ctx, "SELECT EXISTS (SELECT FROM chunks WHERE true"+condition+")", args...).Scan(&found); err != nil {
		return false, fmt.Errorf("check searchable rows: %w", err)
	}
	return found, nil
}

// inBindingTx serializes every change of the binding of repo. A source without a
// binding has no row to lock, and the repo lock does not outlive its session
// while a transaction of the pool goes on. The key has one part, unlike those
// of advisoryLockNamespace: PostgreSQL keeps the two kinds apart, so that this
// lock never waits for a repo lock. Read committed gives the statements after
// the lock what its former holder has committed.
func (s *PgvectorStore) inBindingTx(ctx context.Context, what, repo string, fn func(tx pgx.Tx) error) error {
	return s.inTxWithOptions(ctx, what, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('vedasila:binding:' || $1::text, 0))", repo); err != nil {
			return fmt.Errorf("lock source binding: %w", err)
		}
		return fn(tx)
	})
}

func (s *PgvectorStore) ClaimSource(ctx context.Context, b SourceBinding, takeover bool, lease time.Duration) (reset bool, err error) {
	err = s.inBindingTx(ctx, "claim source", b.Repo, func(tx pgx.Tx) error {
		var workspace, root string
		var same, leased bool
		err := tx.QueryRow(ctx, "SELECT b.workspace, b.client_root, "+sameData+`, b.lease_until > clock_timestamp()
			FROM source_bindings b JOIN jsonb_to_recordset($1`+bindingRecords+" ON p.repo = b.repo FOR UPDATE OF b",
			[]SourceBinding{b}).Scan(&workspace, &root, &same, &leased)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read source binding: %w", err)
		}
		if leased && !takeover && (!same || workspace != b.Workspace || root != b.ClientRoot) {
			return ErrSourceRebound
		}
		// Data indexed without Workspaces belongs to whoever configures it now.
		same = same && (workspace == b.Workspace || workspace == "")
		switch {
		case !same:
			// Also an index of unknown origin. The embedding cache stays and
			// spares the next pass most of the work.
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM chunks WHERE repo = $1)
				OR EXISTS (SELECT FROM indexed_empty_files WHERE repo = $1)`, b.Repo).Scan(&reset); err != nil {
				return fmt.Errorf("check former index: %w", err)
			}
			if err := deleteRepoRows(ctx, tx, b.Repo); err != nil {
				return err
			}
		case root != b.ClientRoot && b.ClientRoot != "":
			if err := deleteRowsOutside(ctx, tx, b.Repo, b.ClientRoot); err != nil {
				return err
			}
		}
		// The last poll confirmed the documents of the former area.
		if !same || root != b.ClientRoot {
			if _, err := tx.Exec(ctx, "DELETE FROM source_poll_state WHERE repo = $1", b.Repo); err != nil {
				return fmt.Errorf("delete former poll state: %w", err)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO source_bindings
			(repo, workspace, kind, branch, client_root, remote_id, remote_url, selection, lease_until)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, clock_timestamp() + make_interval(secs => $9))
			ON CONFLICT (repo) DO UPDATE SET workspace = excluded.workspace, kind = excluded.kind, branch = excluded.branch,
				client_root = excluded.client_root, remote_id = excluded.remote_id, remote_url = excluded.remote_url,
				selection = excluded.selection, lease_until = excluded.lease_until`,
			b.Repo, b.Workspace, b.Kind, b.Branch, b.ClientRoot, b.RemoteID, b.RemoteURL, b.Selection, lease.Seconds()); err != nil {
			return fmt.Errorf("write source binding: %w", err)
		}
		return nil
	})
	return reset && err == nil, err
}

// deleteRowsOutside removes what the index holds beside the directory.
func deleteRowsOutside(ctx context.Context, tx pgx.Tx, repo, root string) error {
	const outside = "repo = $1 AND path <> $2 AND NOT starts_with(path, $2 || '/')"
	if err := decRefForCondition(ctx, tx, outside, repo, root); err != nil {
		return fmt.Errorf("delete chunks outside the client: %w", err)
	}
	for _, table := range []string{"document_headings", "heading_file_versions", "indexed_empty_files", "git_chunk_stage"} {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE "+outside, repo, root); err != nil {
			return fmt.Errorf("delete rows outside the client from %s: %w", table, err)
		}
	}
	return nil
}

func (s *PgvectorStore) ForgetSource(ctx context.Context, b SourceBinding) error {
	return s.inBindingTx(ctx, "forget source", b.Repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM source_bindings b USING jsonb_to_recordset($1"+bindingRecords+`
			WHERE b.repo = p.repo AND NOT (b.client_root = p.client_root AND `+sameData+")", []SourceBinding{b}); err != nil {
			return fmt.Errorf("forget source binding: %w", err)
		}
		return nil
	})
}

func (s *PgvectorStore) ConfirmSource(ctx context.Context, b SourceBinding) error {
	return s.inBindingTx(ctx, "confirm source", b.Repo, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO source_bindings
			(repo, workspace, kind, branch, client_root, remote_id, remote_url, selection, lease_until)
			VALUES ($1, '', $2, $3, $4, $5, $6, $7, clock_timestamp()) ON CONFLICT (repo) DO NOTHING`,
			b.Repo, b.Kind, b.Branch, b.ClientRoot, b.RemoteID, b.RemoteURL, b.Selection); err != nil {
			return fmt.Errorf("confirm source binding: %w", err)
		}
		return nil
	})
}
