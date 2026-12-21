package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/embedder"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const atlasCard = "elements/org.tasks.md"

// One valid, changing card plus two independent failure sites.
type atlasFixture struct{ revision atomic.Value }

func (f *atlasFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rev := f.revision.Load().(string)
	switch req.URL.Path {
	case "/api/v1/overview":
		if rev == "missing-edge" {
			fmt.Fprint(w, `{"totalElements":3,"totalRelationships":1}`)
			return
		}
		if rev == "zero" || rev == "vacant" {
			fmt.Fprint(w, `{"totalElements":0}`)
			return
		}
		fmt.Fprint(w, `{"totalElements":3}`)
	case "/api/v1/elements":
		switch rev {
		case "missing-child":
			fmt.Fprint(w, `[{"id":"org.services","kind":"category"},{"id":"org.services.tasks"},{"id":"org.services.tasks.api"}]`)
			return
		case "wrong-child":
			fmt.Fprint(w, `[{"id":"org.services","kind":"category"},{"id":"org.services.tasks"},
				{"id":"org.services.tasks.api","metadata":{"aliases":["CANARY"]}}]`)
			return
		case "wrong-owner":
			fmt.Fprint(w, `[{"id":"org.tasks","metadata":{"owner":"CANARY"}},{"id":"org.api"},{"id":"org.db"}]`)
			return
		case "empty", "vacant":
			fmt.Fprint(w, "[]")
			return
		case "short", "zero":
			fmt.Fprint(w, `[{"id":"org.tasks"},{"id":"org.api"}]`)
			return
		case "duplicate":
			fmt.Fprint(w, `[{"id":"org.tasks"},{"id":"org.api"},{"id":"org.api"}]`)
			return
		case "list":
			fmt.Fprint(w, `[{"id":"org.tasks"},{"metadata":{"k":123},"id":"org.api"},
				{"id":"org.db","metadata":{"k":["CANARY",false]}}]`)
			return
		case "root":
			fmt.Fprint(w, `[{"id":"org"},{"id":"org.a","kind":"category"},{"id":"org.b","kind":"category"}]`)
			return
		}
		fmt.Fprint(w, `[{"id":"org.tasks"},{"id":"org.api"},{"id":"org.db"}]`)
	case "/api/v1/elements/org.services.tasks":
		if rev == "wrong-child" {
			fmt.Fprint(w, `{"element":{"id":"org.services.tasks"},"children":[{"id":"org.services.tasks.api"}]}`)
			return
		}
		fmt.Fprint(w, `{"element":{"id":"org.services.tasks"}}`)
	case "/api/v1/elements/org.tasks":
		fmt.Fprintf(w, `{"element":{"id":"org.tasks","kind":"service","title":"Tasks-%[1]s",
			"metadata":{"owner":"team-%[1]s","aliases":["task-web","task-worker"],"api_token":"CANARY",
			"dsn":"CANARY","pwd":"CANARY","db/pwd":["CANARY"],"options":["host=example password=CANARY","Uses basic routing"]}},
			"deployments":[{"id":"site","metadata":{"namespace":"prod",
				"ingress":["https://a.example","https://b.example"],
				"vault_path":["test/path-a","test/path-b","test/path-c","test/path-d","test/path-e","test/path-f"],
				"k8s_statefulset":["pg-one","pg-two"],
				"password":["CANARY"]}}]}`, rev)
	case "/api/v1/elements/org.api":
		switch rev {
		case "bad":
			fmt.Fprint(w, `{"element":{"id":"org.api","metadata":{"aliases":["CANARY",null]}}}`)
		case "corrupt":
			fmt.Fprint(w, `{"element":{"id":"org.api"}}CANARY`)
		default:
			fmt.Fprint(w, `{"element":{"id":"org.api","title":"API"}}`)
		}
	case "/api/v1/elements/org.db":
		if rev == "bad" {
			http.Error(w, "CANARY ?token=CANARY", http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"element":{"id":"org.db","title":"DB"}}`)
	default:
		http.NotFound(w, req)
	}
}

// synctest uses a virtual clock. Keep network I/O inside its bubble too.
func (f *atlasFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f.ServeHTTP(w, req)
	return w.Result(), nil
}

func atlasSnapshot(t *testing.T, st store.VectorStore, revision string) map[string]string {
	t.Helper()
	tracking := trackingOf(t, st, "atlas")
	want := []string{"deployments-summary.md", "elements/org.api.md", "elements/org.db.md",
		atlasCard, "overview.md", "services-summary.md"}
	if !slices.Equal(slices.Sorted(maps.Keys(tracking)), want) || tracking[atlasCard] == "" {
		t.Fatalf("incomplete model: %v", tracking)
	}
	for _, h := range tracking {
		if h != tracking[atlasCard] {
			t.Fatalf("mixed generations: %v", tracking)
		}
	}
	rows, err := st.Search(t.Context(), []float32{1, 0, 0, 0}, 50, store.SearchFilter{Repos: []string{"atlas"}}, "task-worker")
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, row := range rows {
		if strings.Contains(row.Text, "CANARY") {
			t.Fatal("credential leaked into search")
		}
		if row.Path == atlasCard {
			texts = append(texts, row.Text)
		}
	}
	checkAtlasCard(t, strings.Join(texts, "\n"), revision)
	return tracking
}

func checkAtlasCard(t *testing.T, card, revision string) {
	t.Helper()
	if strings.Contains(card, "CANARY") {
		t.Fatal("credential leaked into card")
	}
	for _, s := range []string{"team-" + revision, "task-web", "task-worker", "namespace: prod",
		"https://a.example", "https://b.example", "test/path-a", "test/path-b", "test/path-c",
		"test/path-d", "test/path-e", "test/path-f", "pg-one", "pg-two", "Uses basic routing"} {
		if !strings.Contains(card, s) {
			t.Errorf("missing %q in card", s)
		}
	}
}

func checkAtlasRead(t *testing.T, idx *Indexer, revision string) {
	t.Helper()
	doc, err := idx.ReadDocument(t.Context(), "atlas", atlasCard, "")
	text, hash := string(doc.Content), doc.Revision
	if err != nil {
		t.Fatal(err)
	}
	if want := trackingOf(t, idx.store, "atlas")[atlasCard]; hash == "" || (want != "" && hash != want) {
		t.Fatalf("rendered revision %q, indexed %q", hash, want)
	}
	checkAtlasCard(t, text, revision)
}

func TestAtlasFailedPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &atlasFixture{}
		f.revision.Store("old")
		logs := &bytes.Buffer{}
		oldLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
		defer func() {
			slog.SetDefault(oldLogger)
		}()
		repo := RepoConfig{Name: "atlas", SourceType: "atlas_api", Interval: "300s", APIURL: "https://atlas.example"}
		mem := store.NewMemoryStore()
		idx := newTestIndexer(mem, nil, &fakeEmbedder{}, repo)
		idx.atlasClients[repo.Name] = atlas.NewWithTransport(repo.APIURL, "CANARY", f)
		if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil {
			t.Fatal(res.Err)
		}
		previous := atlasSnapshot(t, mem, "old")

		checkFailure := func(want map[string]string) {
			t.Helper()
			synctest.Wait()
			// Detach this cycle's buffer before advancing virtual time again.
			cycle := logs
			logs = &bytes.Buffer{}
			slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
			if strings.Contains(cycle.String(), "CANARY") || strings.Contains(cycle.String(), "?token") {
				t.Fatal("unsafe Atlas diagnostic")
			}
			decoder := json.NewDecoder(cycle)
			for decoder.More() {
				var entry struct {
					ID    string `json:"element_id"`
					Stage string `json:"stage"`
					Error string `json:"error"`
					Level string `json:"level"`
				}
				if err := decoder.Decode(&entry); err != nil {
					t.Fatal(err)
				}
				if entry.Stage == "elements" || entry.Stage == "relationships" {
					entry.ID = entry.Stage
				}
				if entry.Level == "ERROR" && entry.ID != "" {
					if reason, ok := want[entry.ID]; !ok || !strings.Contains(entry.Error, reason) {
						t.Fatalf("unexpected detail failure for %s: %s", entry.ID, entry.Error)
					}
					delete(want, entry.ID)
				}
			}
			if len(want) > 0 {
				t.Fatalf("missing failure diagnostics: %v", want)
			}
			if !maps.Equal(previous, atlasSnapshot(t, mem, "old")) {
				t.Fatal("failed poll replaced model hash")
			}
		}

		f.revision.Store("bad")
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := idx.StartPolling(ctx, &ready)
		defer func() { cancel(); wait() }()
		checkFailure(map[string]string{"org.api": "metadata", "org.db": "HTTP 403"})
		checkAtlasRead(t, idx, "old")
		time.Sleep(300 * time.Second) // virtual time, first periodic poll
		checkFailure(map[string]string{"org.api": "metadata", "org.db": "HTTP 403"})
		// A failed refresh must not evict the last published card after TTL.
		checkAtlasRead(t, idx, "old")
		f.revision.Store("list")
		time.Sleep(300 * time.Second)
		checkFailure(map[string]string{"org.api": "number", "org.db": "boolean"})
		f.revision.Store("corrupt")
		time.Sleep(300 * time.Second)
		checkFailure(map[string]string{"org.api": "JSON"})
		f.revision.Store("missing-child")
		time.Sleep(300 * time.Second)
		checkFailure(map[string]string{"org.services.tasks": "child"})
		checkAtlasRead(t, idx, "old")
		f.revision.Store("wrong-child")
		time.Sleep(300 * time.Second)
		checkFailure(map[string]string{"org.services.tasks": "metadata"})
		checkAtlasRead(t, idx, "old")
		f.revision.Store("wrong-owner")
		time.Sleep(300 * time.Second)
		checkFailure(map[string]string{"org.tasks": "metadata"})
		checkAtlasRead(t, idx, "old")
		f.revision.Store("missing-edge")
		time.Sleep(300 * time.Second)
		checkFailure(map[string]string{"relationships": "relationship count"})
		checkAtlasRead(t, idx, "old")
		for _, rev := range []string{"empty", "short", "duplicate", "zero", "vacant", "root"} {
			f.revision.Store(rev)
			time.Sleep(300 * time.Second)
			checkFailure(map[string]string{"elements": "element"})
		}
		f.revision.Store("new")
		time.Sleep(300 * time.Second)
		synctest.Wait()
		current := atlasSnapshot(t, mem, "new")
		if maps.Equal(previous, current) {
			t.Fatal("recovery did not update the model hash")
		}
		checkAtlasRead(t, idx, "new")
		time.Sleep(300 * time.Second)
		synctest.Wait()
		cancel()
		wait()
		decoder := json.NewDecoder(logs)
		var unchanged int
		for decoder.More() {
			var event struct {
				Message   string `json:"msg"`
				Repo      string `json:"repo"`
				Hash      string `json:"content_hash"`
				Documents int    `json:"documents"`
			}
			if err := decoder.Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event.Message == "atlas index unchanged" && event.Repo == repo.Name &&
				event.Hash == current[atlasCard] && event.Documents == len(current) {
				unchanged++
			}
		}
		if unchanged != 1 {
			t.Fatalf("want one confirmed unchanged poll, got %d", unchanged)
		}
	})
}

func TestAtlasPublication(t *testing.T) {
	testAtlasPublication(t, store.NewMemoryStore())
}

func TestAtlasStartupRetriesPeerLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &atlasFixture{}
		f.revision.Store("initial")
		repo := RepoConfig{Name: "atlas", SourceType: "atlas_api", Interval: "300s", APIURL: "https://atlas.example"}
		st := &fakeLocker{MemoryStore: store.NewMemoryStore()}
		idx := newTestIndexer(st, nil, &fakeEmbedder{}, repo)
		idx.atlasClients[repo.Name] = atlas.NewWithTransport(repo.APIURL, "", f)
		st.held.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		var ready atomic.Bool
		wait := idx.StartPolling(ctx, &ready)
		defer wait()
		defer cancel()
		synctest.Wait()
		if st.attempts.Load() != 1 || ready.Load() {
			t.Fatal("initial poll did not wait on the other Atlas publisher")
		}
		st.held.Store(false)
		time.Sleep(peerLockRetryInterval)
		synctest.Wait()
		if !ready.Load() || len(trackingOf(t, st, repo.Name)) == 0 {
			t.Fatal("Atlas waited for the normal poll interval after the peer released its lock")
		}
	})
}

func TestAtlasExpiredReadAfterPublicationFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &atlasFixture{}
		f.revision.Store("old")
		repo := RepoConfig{Name: "atlas", SourceType: "atlas_api", Interval: "300s", APIURL: "https://atlas.example"}
		emb := &fakeEmbedder{}
		st := store.NewMemoryStore()
		newReader := func() *Indexer {
			idx := newTestIndexer(st, nil, emb, repo)
			idx.atlasClients[repo.Name] = atlas.NewWithTransport(repo.APIURL, "", f)
			return idx
		}
		idx := newReader()
		checkAtlasRead(t, idx, "old") // no cache, no stored index
		if r := idx.IndexRepo(t.Context(), repo, false); r.Err != nil {
			t.Fatal(r.Err)
		}
		f.revision.Store("new")
		emb.fail.Store(true)
		if r := idx.IndexRepo(t.Context(), repo, false); r.Err == nil {
			t.Fatal("expected embedding failure")
		}
		time.Sleep(301 * time.Second) // virtual TTL
		checkAtlasRead(t, idx, "old")
		// A restarted replica reads the published A while B is unusable.
		checkAtlasRead(t, newReader(), "old")
		emb.fail.Store(false)
		if r := idx.IndexRepo(t.Context(), repo, false); r.Err != nil {
			t.Fatal(r.Err)
		}
		checkAtlasRead(t, idx, "new")
		checkAtlasRead(t, newReader(), "new")
	})
}

func TestAtlasConcurrentColdRead(t *testing.T) {
	f := &atlasFixture{}
	f.revision.Store("old")
	started, resume := make(chan struct{}), make(chan struct{})
	var hold atomic.Bool
	hold.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/elements/org.tasks" && hold.Swap(false) {
			f.ServeHTTP(w, r)
			close(started)
			<-resume // old card in flight as a new publication completes
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api", APIURL: srv.URL}
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	idx.atlasClients[repo.Name] = atlas.New(repo.APIURL, "")
	type readResult struct {
		text string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		doc, err := idx.ReadDocument(t.Context(), repo.Name, atlasCard, "")
		done <- readResult{string(doc.Content), err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("cold read did not begin")
	}
	f.revision.Store("new")
	r := idx.IndexRepo(t.Context(), repo, false)
	close(resume)
	read := <-done
	if r.Err != nil || read.err != nil {
		t.Fatalf("publication or cold read failed: %v, %v", r.Err, read.err)
	}
	checkAtlasCard(t, read.text, "new")
	checkAtlasRead(t, idx, "new")
}

type timeoutEmbedder struct{}

func (timeoutEmbedder) EmbedDocs(context.Context, []string) ([][]float32, error) {
	return nil, fmt.Errorf("CANARY: %w", context.DeadlineExceeded)
}

func TestAtlasEmbeddingDiagnostics(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "CANARY", http.StatusForbidden)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		cause string
		emb   docEmbedder
	}{
		{"HTTP 403", embedder.New(embedder.Options{BaseURL: srv.URL})},
		{"timeout", timeoutEmbedder{}},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prev)
			repo := RepoConfig{Name: "atlas", SourceType: "atlas_api"}
			idx := newTestIndexer(store.NewMemoryStore(), nil, tc.emb, repo)
			res := idx.indexAtlasDocuments(t.Context(), repo, "H1", []atlas.Document{{Path: "overview.md", Text: "# Example"}}, false)
			if res.Err == nil || !strings.Contains(logs.String(), tc.cause) || strings.Contains(logs.String(), "CANARY") {
				t.Fatal("unsafe or indistinguishable embedding diagnostic")
			}
		})
	}
}

type failingAtlasCache struct{ *store.MemoryStore }

func (*failingAtlasCache) GetCachedEmbeddings(context.Context, []store.ContentHash) (map[store.ContentHash][]float32, error) {
	return nil, fmt.Errorf("CANARY: %w", &pgconn.PgError{Code: "08006", Message: "CANARY"})
}

func (*failingAtlasCache) PutCachedEmbeddings(context.Context, []store.CachedEmbedding) error {
	return fmt.Errorf("CANARY: %w", &pgconn.PgError{Code: "23505", Detail: "CANARY"})
}

func TestAtlasCacheDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api"}
	st := &failingAtlasCache{store.NewMemoryStore()}
	idx := newTestIndexer(st, nil, &fakeEmbedder{}, repo)
	res := idx.indexAtlasDocuments(t.Context(), repo, "H1", []atlas.Document{{Path: "overview.md", Text: "# Example"}}, false)
	if res.Err != nil || res.TotalChunks == 0 || trackingOf(t, st, repo.Name)["overview.md"] != "H1" {
		t.Fatal("best-effort cache failure blocked publication")
	}
	if strings.Contains(logs.String(), "CANARY") || !strings.Contains(logs.String(), "SQLSTATE 08006") ||
		!strings.Contains(logs.String(), "SQLSTATE 23505") {
		t.Fatal("unsafe or indistinguishable cache diagnostics")
	}
}

func TestPgAtlasPublication(t *testing.T) {
	pg, _ := newPgIndexerStore(t)
	testAtlasPublication(t, pg)
}

func testAtlasPublication(t *testing.T, st store.VectorStore) {
	f := &atlasFixture{}
	f.revision.Store("old")
	srv := httptest.NewServer(f)
	defer srv.Close()
	emb := &fakeEmbedder{}
	fs := &faultyStore{VectorStore: st}
	repo := RepoConfig{Name: "atlas", SourceType: "atlas_api", APIURL: srv.URL}
	idx := newTestIndexer(fs, nil, emb, repo)
	idx.atlasClients[repo.Name] = atlas.New(repo.APIURL, "")
	if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil {
		t.Fatal(res.Err)
	}
	previous := atlasSnapshot(t, st, "old")
	f.revision.Store("new")
	emb.fail.Store(true)
	for _, failure := range []string{"embedding", "insert"} {
		if failure == "insert" {
			emb.fail.Store(false)
			fs.failPublish = true
		}
		if res := idx.IndexRepo(t.Context(), repo, false); res.Err == nil {
			t.Fatalf("missed %s failure", failure)
		}
		if !maps.Equal(previous, atlasSnapshot(t, st, "old")) {
			t.Fatalf("%s failure changed index", failure)
		}
		checkAtlasRead(t, idx, "old")
	}
	fs.failPublish = false
	if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil || res.TotalChunks == 0 {
		t.Fatalf("retry failed: %+v", res)
	}
	if maps.Equal(previous, atlasSnapshot(t, st, "new")) {
		t.Fatal("retry did not refresh hash")
	}
	if res := idx.IndexRepo(t.Context(), repo, false); res.Err != nil || res.Locked || res.TotalChunks != 0 || res.ProcessedFiles != 0 {
		t.Fatalf("unchanged poll: %+v", res)
	}
	f.revision.Store("bad")
	checkAtlasRead(t, idx, "new")
}
