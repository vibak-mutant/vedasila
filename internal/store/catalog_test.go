package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/testdb"
	"github.com/vibak-mutant/vedasila/migrations"
)

func newPgCatalog(t *testing.T) (*PgCatalog, *pgxpool.Pool) {
	t.Helper()
	pool := testdb.NewPool(t)
	if err := RunMigrations(t.Context(), pool, 2); err != nil {
		t.Fatal(err)
	}
	// Replicas start together.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := MigrateCatalog(t.Context(), pool); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	return NewPgCatalog(pool), pool
}

func TestMemoryCatalog(t *testing.T) { testCatalog(t, NewMemoryCatalog()) }

func TestPgCatalogRejectsKeyRevokedWhileWaiting(t *testing.T) {
	catalog, pool := newPgCatalog(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := MigratePersonalKeys(ctx, pool); err != nil {
		t.Fatal(err)
	}
	keys := NewPersonalKeys(pool)
	record := keyRecord(1, keyOwner)
	if _, err := keys.Create(ctx, record, time.Hour); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('vedasila:catalog', 0))"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		principal := &personalkey.Principal{KeyID: record.ID, Owner: record.Owner}
		done <- catalog.UpdateCatalogForKey(ctx, principal, personalkey.ScopeCreateWorkspace, func(context.Context, personalkey.Owner) error {
			return nil
		}, func(Catalog, NameUsed) (Catalog, error) {
			return Catalog{Workspaces: []CatalogWorkspace{{ID: "denied", Name: "Denied", Origin: CatalogUI}}}, nil
		})
	}()
	for {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted
			AND classid = ((hashtextextended('vedasila:catalog', 0) >> 32) & 4294967295)::oid
			AND objid = (hashtextextended('vedasila:catalog', 0) & 4294967295)::oid)`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := keys.Revoke(ctx, record.Owner, record.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, personalkey.ErrDenied) {
		t.Fatalf("the revoked key changed the catalog: %v", err)
	}
	content, err := catalog.LoadCatalog(ctx)
	if err != nil || len(content.Workspaces) != 0 {
		t.Fatalf("catalog changed: %v, %v", content.Workspaces, err)
	}
}

func TestMemoryCatalogConfirmsRebuild(t *testing.T) {
	catalog, index := NewMemoryCatalog(), NewMemoryStore()
	if err := index.Clear(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, accepted := range []bool{false, true} {
		if err := catalog.ConfirmRebuilt(t.Context(), 1, func(Catalog) bool { return accepted }, index); err != nil {
			t.Fatal(err)
		}
		if _, rebuilt, err := index.ClearState(t.Context()); err != nil || rebuilt == 1 != accepted {
			t.Fatalf("accepted %v: rebuilt %d %v", accepted, rebuilt, err)
		}
	}
}

func TestPgCatalog(t *testing.T) {
	catalog, pool := newPgCatalog(t)
	testCatalog(t, catalog)

	// An index which an earlier release built under a name keeps the name taken.
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO source_bindings (repo, workspace, kind, branch, client_root, remote_id, remote_url, selection, lease_until)
		VALUES ('old', '', 'git', 'main', '', '', '', '', now())`); err != nil {
		t.Fatal(err)
	}
	err := catalog.UpdateCatalog(t.Context(), func(_ Catalog, used NameUsed) (Catalog, error) {
		for name, want := range map[string]bool{"old": true, "fresh": false} {
			got, err := used(t.Context(), name)
			if err != nil || got != want {
				t.Errorf("used(%q) = %v, %v", name, got, err)
			}
		}
		return Catalog{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// A rollback leaves the tables, an upgrade after it finds the data again.
	before, err := catalog.LoadCatalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(t.Context(), pool, 2); err != nil {
		t.Fatalf("earlier startup on the database: %v", err)
	}
	if err := MigrateCatalog(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	after, err := catalog.LoadCatalog(t.Context())
	if err != nil || len(after.Sources) != len(before.Sources) {
		t.Fatalf("after another start: %+v %v", after, err)
	}
	if _, err := pool.Exec(t.Context(), migrations.CatalogDown); err != nil {
		t.Fatal(err)
	}
}

func testCatalog(t *testing.T, s CatalogStore) {
	t.Helper()
	ctx := t.Context()
	empty, err := s.LoadCatalog(ctx)
	if err != nil || len(empty.Workspaces) != 0 || len(empty.Sources) != 0 {
		t.Fatalf("new catalog: %+v %v", empty, err)
	}
	workspace := CatalogWorkspace{ID: "default", Name: "Default", Unnamed: true, Origin: CatalogConfig}
	source := func(name, request string) CatalogSource {
		return CatalogSource{Name: name, Workspace: "default", Origin: CatalogUI, Definition: json.RawMessage(`{"Name":"a"}`),
			RequestID: request, AuthorIssuer: "issuer", AuthorSubject: "author"}
	}
	write := func(delta Catalog) error {
		return s.UpdateCatalog(context.Background(), func(Catalog, NameUsed) (Catalog, error) { return delta, nil })
	}
	// The same start twice, as two replicas do.
	configured := Catalog{Workspaces: []CatalogWorkspace{workspace}, Sources: []CatalogSource{
		{Name: "static", Workspace: "default", Origin: CatalogConfig, Definition: json.RawMessage(`{}`)}}}
	for range 2 {
		if err := write(configured); err != nil {
			t.Fatal(err)
		}
	}
	workspace.Name, workspace.Unnamed = "Handbook", false
	workspace.AuthorIssuer, workspace.AuthorSubject = "issuer", "author"
	if err := write(Catalog{Workspaces: []CatalogWorkspace{workspace},
		Sources: []CatalogSource{source("b", "two"), source("a", "one")}}); err != nil {
		t.Fatal(err)
	}
	if err := write(Catalog{Sources: []CatalogSource{source("c", "one")}}); err == nil {
		t.Error("one form added two sources")
	}
	refused := errors.New("refused")
	if err := s.UpdateCatalog(ctx, func(Catalog, NameUsed) (Catalog, error) {
		return Catalog{Sources: []CatalogSource{source("d", "three")}}, refused
	}); !errors.Is(err, refused) {
		t.Errorf("refused change: %v", err)
	}
	// An update leaves the author and the request.
	changed := source("a", "other")
	changed.AuthorSubject, changed.Retired = "somebody", true
	if err := write(Catalog{Sources: []CatalogSource{changed}}); err != nil {
		t.Fatal(err)
	}

	// The author of a workspace is neither erased nor replaced.
	for _, author := range []string{"", "somebody"} {
		workspace.AuthorIssuer, workspace.AuthorSubject = author, author
		if err := write(Catalog{Workspaces: []CatalogWorkspace{workspace}}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.LoadCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if w := got.Workspaces[0]; w.AuthorIssuer != "issuer" || w.AuthorSubject != "author" {
		t.Errorf("author of the workspace: %q %q", w.AuthorIssuer, w.AuthorSubject)
	}
	var names []string
	for _, src := range got.Sources {
		names = append(names, src.Name)
	}
	if !slices.Equal(names, []string{"static", "b", "a"}) {
		t.Fatalf("sources in the order of creation: %v", names)
	}
	if a := got.Sources[2]; !a.Retired || a.RequestID != "one" || a.AuthorSubject != "author" || !a.PolledAt.IsZero() {
		t.Errorf("updated source: %+v", a)
	}
	if len(got.Workspaces) != 1 || got.Workspaces[0].Name != "Handbook" || got.Workspaces[0].Unnamed {
		t.Errorf("workspaces: %+v", got.Workspaces)
	}

	for _, code := range []string{"unreachable", "unreachable", ""} {
		if err := s.SetSourcePoll(ctx, "a", code); err != nil {
			t.Fatal(err)
		}
		got, err = s.LoadCatalog(ctx)
		if err != nil || got.Sources[2].PollCode != code || got.Sources[2].PolledAt.IsZero() {
			t.Fatalf("poll %q: %+v %v", code, got.Sources[2], err)
		}
	}
}
