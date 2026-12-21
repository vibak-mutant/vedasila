package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/vibak-mutant/vedasila/internal/atlas"
	"github.com/vibak-mutant/vedasila/internal/gitlab"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/migrations"
)

const (
	lastSuccessMetric   = "mcp_kb_source_last_success_timestamp_seconds"
	lastChangeMetric    = "mcp_kb_source_last_change_timestamp_seconds"
	corpusMetric        = "mcp_kb_source_corpus_documents"
	pollErrorsMetric    = "mcp_kb_source_poll_errors_total"
	pollDurationMetric  = "mcp_kb_source_poll_duration_seconds"
	headingErrorsMetric = "mcp_kb_source_heading_errors_total"
)

// Read the same samples exposed at /metrics, without creating missing series.
func sourceSample(t *testing.T, familyName, repo, label, value string) *dto.Metric {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != familyName {
			continue
		}
		for _, metric := range family.Metric {
			var repoMatch bool
			extraMatch := label == ""
			for _, pair := range metric.Label {
				repoMatch = repoMatch || pair.GetName() == "repo" && pair.GetValue() == repo
				extraMatch = extraMatch || pair.GetName() == label && pair.GetValue() == value
			}
			if repoMatch && extraMatch {
				return metric
			}
		}
	}
	return nil
}

func sourceGauge(t *testing.T, name, repo string) float64 {
	t.Helper()
	sample := sourceSample(t, name, repo, "", "")
	if sample.GetGauge() == nil {
		t.Fatalf("%s{repo=%q} missing", name, repo)
	}
	return sample.GetGauge().GetValue()
}

func cleanSourceMetrics(t *testing.T, repo string) {
	t.Helper()
	t.Cleanup(func() {
		metrics.SourceSnapshots.Delete(repo)
		metrics.SourcePollErrors.DeleteLabelValues(repo)
		metrics.SourcePollDuration.DeletePartialMatch(prometheus.Labels{"repo": repo})
		metrics.SourceHeadingErrors.DeletePartialMatch(prometheus.Labels{"repo": repo})
	})
}

func TestSourceMetricsGitLab(t *testing.T) {
	var mode atomic.Int32
	const (
		available = iota
		unavailable
		missing
		empty
		changedOrder
	)
	files := []gitlab.TreeEntry{
		{Path: "page.md", Name: "page.md", ID: GitBlobID([]byte("# Page\nbody"), 40), Type: "blob"},
		{Path: "empty.md", Name: "empty.md", ID: GitBlobID(nil, 40), Type: "blob"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/raw") {
			if strings.Contains(r.URL.Path, "page.md/") {
				fmt.Fprint(w, "# Page\nbody")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case unavailable:
			http.Error(w, "simulated upstream failure", http.StatusServiceUnavailable)
		case missing:
			http.NotFound(w, r)
		case empty:
			fmt.Fprint(w, "[]")
		case changedOrder:
			json.NewEncoder(w).Encode([]gitlab.TreeEntry{files[1], files[0]})
		case available:
			json.NewEncoder(w).Encode(files)
		}
	}))
	t.Cleanup(srv.Close)
	repo := RepoConfig{Name: t.Name(), Project: "g/project", Branch: "main", Extensions: []string{".md"}}
	cleanSourceMetrics(t, repo.Name)
	st := store.NewMemoryStore()
	idx := newTestIndexer(st, gitLabClient{gitlab.New(srv.URL, "")}, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	if sourceSample(t, lastSuccessMetric, repo.Name, "", "") != nil || sourceSample(t, lastChangeMetric, repo.Name, "", "") != nil {
		t.Fatal("unread history was exposed as zero")
	}
	idx.refreshSourceMetrics(t.Context())
	if sourceGauge(t, lastSuccessMetric, repo.Name) != 0 || sourceGauge(t, lastChangeMetric, repo.Name) != 0 || sourceSample(t, corpusMetric, repo.Name, "", "") != nil {
		t.Fatal("corpus confirmed before its first successful check")
	}
	run := func(force bool) float64 {
		t.Helper()
		if r := idx.IndexRepo(t.Context(), repo, force); r.Err != nil || r.Locked {
			t.Fatalf("poll failed: %+v", r)
		}
		return sourceGauge(t, lastSuccessMetric, repo.Name)
	}
	first := run(false)
	if first == 0 || sourceGauge(t, lastChangeMetric, repo.Name) != 0 || sourceGauge(t, corpusMetric, repo.Name) != 2 {
		t.Fatal("first poll did not establish a corpus baseline without change history")
	}
	mode.Store(changedOrder)
	second := run(false)
	last := run(true)
	if second <= first || last <= second || sourceGauge(t, lastChangeMetric, repo.Name) != 0 {
		t.Fatal("unchanged or forced poll failed to advance only the success time")
	}
	for _, failure := range []int32{unavailable, missing} {
		mode.Store(failure)
		if r := idx.IndexRepo(t.Context(), repo, false); r.Err == nil {
			t.Fatal("unavailable source reported a successful check")
		}
		if sourceGauge(t, lastSuccessMetric, repo.Name) != last || sourceGauge(t, corpusMetric, repo.Name) != 2 || sourceGauge(t, lastChangeMetric, repo.Name) != 0 {
			t.Fatal("failed poll changed the confirmed source state")
		}
	}
	mode.Store(empty)
	last = run(false)
	if sourceGauge(t, corpusMetric, repo.Name) != 0 || sourceGauge(t, lastChangeMetric, repo.Name) != last {
		t.Fatal("successful removal of all paths did not confirm an empty, changed corpus")
	}
	if sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue() != 2 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "error").GetHistogram().GetSampleCount() != 2 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "success").GetHistogram().GetSampleCount() != 4 {
		t.Fatal("attempts were counted incorrectly")
	}
}

func TestSourceMetricsAtlas(t *testing.T) {
	f := &atlasFixture{}
	f.revision.Store("old")
	var unavailable atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			http.Error(w, "simulated upstream failure", http.StatusServiceUnavailable)
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	repo := RepoConfig{Name: t.Name(), SourceType: "atlas_api", APIURL: srv.URL}
	cleanSourceMetrics(t, repo.Name)
	idx := newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, repo)
	idx.atlasClients[repo.Name] = atlas.New(repo.APIURL, "")
	idx.initializeSourceMetrics()
	run := func() Result { return idx.IndexRepo(t.Context(), repo, false) }
	if r := run(); r.Err != nil || r.ProcessedFiles == 0 || sourceGauge(t, corpusMetric, repo.Name) != float64(r.ProcessedFiles) {
		t.Fatalf("Atlas baseline missing: %+v", r)
	}
	first := sourceGauge(t, lastSuccessMetric, repo.Name)
	if r := run(); r.Err != nil || r.ProcessedFiles != 0 || sourceGauge(t, lastSuccessMetric, repo.Name) <= first || sourceGauge(t, lastChangeMetric, repo.Name) != 0 {
		t.Fatalf("unchanged Atlas poll gave the wrong source state: %+v", r)
	}
	last := sourceGauge(t, lastSuccessMetric, repo.Name)
	corpus := sourceGauge(t, corpusMetric, repo.Name)
	unavailable.Store(true)
	if r := run(); r.Err == nil || sourceGauge(t, lastSuccessMetric, repo.Name) != last || sourceGauge(t, lastChangeMetric, repo.Name) != 0 || sourceGauge(t, corpusMetric, repo.Name) != corpus {
		t.Fatalf("Atlas outage changed the confirmed source state: %+v", r)
	}
	unavailable.Store(false)
	f.revision.Store("new")
	if r := run(); r.Err != nil || sourceGauge(t, lastChangeMetric, repo.Name) <= last || sourceGauge(t, corpusMetric, repo.Name) != corpus {
		t.Fatalf("changed Atlas content with the same size was not observed: %+v", r)
	}
}

func TestSourceMetricsOnlyConfiguredSources(t *testing.T) {
	st := store.NewMemoryStore()
	var repos []RepoConfig
	for i, source := range []string{"handbook", "catalog", "workshop", "parts", "models"} {
		repo := RepoConfig{Name: t.Name() + "/" + source}
		cleanSourceMetrics(t, repo.Name)
		repos = append(repos, repo)
		if _, err := st.RecordSourcePoll(t.Context(), repo.Name, "snapshot", i); err != nil {
			t.Fatal(err)
		}
	}
	removed := t.Name() + "/removed"
	if _, err := st.RecordSourcePoll(t.Context(), removed, "old snapshot", 1); err != nil {
		t.Fatal(err)
	}
	idx := newTestIndexer(st, nil, nil, repos...)
	idx.initializeSourceMetrics()
	idx.refreshSourceMetrics(t.Context())
	for i, repo := range repos {
		if sourceGauge(t, corpusMetric, repo.Name) != float64(i) {
			t.Fatalf("wrong corpus size for %s", repo.Name)
		}
	}
	if sourceSample(t, lastSuccessMetric, removed, "", "") != nil || sourceSample(t, corpusMetric, removed, "", "") != nil {
		t.Fatal("configuration removal still exposes source state from storage")
	}
}

func TestPgSourceMetricsRollingRestartAndRollback(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	tree := newFakeTree(map[string]fakeFile{"one.md": gitTestFile("# One\nbody")})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	run := func() {
		t.Helper()
		if r := idx.IndexRepo(ctx, repo, false); r.Err != nil || r.Locked {
			t.Fatalf("poll failed: %+v", r)
		}
	}
	run()
	old := sourceGauge(t, lastSuccessMetric, repo.Name)
	change := gitTestFile("# Changed\nbody")
	tree.set("one.md", change.sha, change.content)
	run()
	last := sourceGauge(t, lastSuccessMetric, repo.Name)
	if last <= old || sourceGauge(t, lastChangeMetric, repo.Name) != last {
		t.Fatal("PostgreSQL did not record the source change")
	}
	// Drop just the process-local samples. A replacement instance must load
	// them from the existing schema without a new successful upstream request.
	metrics.SourceSnapshots.Delete(repo.Name)
	idx = newTestIndexer(pg, tree, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	if sourceSample(t, lastSuccessMetric, repo.Name, "", "") != nil || sourceSample(t, lastChangeMetric, repo.Name, "", "") != nil {
		t.Fatal("replacement instance published timestamps before reading shared history")
	}
	idx.refreshSourceMetrics(ctx)
	if sourceGauge(t, lastSuccessMetric, repo.Name) != last || sourceGauge(t, lastChangeMetric, repo.Name) != last || sourceGauge(t, corpusMetric, repo.Name) != 1 {
		t.Fatal("replacement instance did not recover the confirmed snapshot")
	}
	release, locked, err := pg.TryLockRepo(ctx, repo.Name)
	if err != nil || !locked {
		t.Fatalf("contending instance could not take repo lock: %v", err)
	}
	result := idx.IndexRepo(ctx, repo, false)
	release()
	if !result.Locked || sourceGauge(t, lastSuccessMetric, repo.Name) != last ||
		sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue() != 0 {
		t.Fatalf("lock contention counted as a completed attempt: %+v", result)
	}

	// Failed structural publication from an unchanged heading refresh leaves
	// the previously successful corpus and source timestamps in place.
	exec(`DELETE FROM heading_file_versions;
		CREATE FUNCTION fail_heading_marker() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'test heading marker failure'; END $$;
		CREATE TRIGGER fail_heading_marker BEFORE INSERT ON heading_file_versions
		FOR EACH ROW EXECUTE FUNCTION fail_heading_marker();`)
	if r := idx.IndexRepo(ctx, repo, false); r.Err == nil || sourceGauge(t, lastSuccessMetric, repo.Name) != last ||
		sourceSample(t, headingErrorsMetric, repo.Name, "stage", "publish").GetCounter().GetValue() != 1 {
		t.Fatalf("heading publication failure was not observed: %+v", r)
	}
	exec(`DROP TRIGGER fail_heading_marker ON heading_file_versions`)
	run()
	if sourceGauge(t, lastSuccessMetric, repo.Name) <= last || sourceGauge(t, lastChangeMetric, repo.Name) != last {
		t.Fatal("successful heading-only repair was recorded as a content change")
	}

	// Check adoption of an unversioned database against existing searchable data.
	resetSourcePollHistory(t, exec, func(migration string) {
		if count("SELECT count(*) FROM chunks WHERE path='one.md' AND position('body' in text) > 0") != 1 ||
			count("SELECT count(*) FROM document_headings WHERE path='one.md' AND title='Changed'") != 1 {
			t.Fatalf("%s migration changed the existing searchable corpus", migration)
		}
	})
	if state, err := pg.ReadSourcePoll(ctx, repo.Name); err != nil || !state.LastSuccess.IsZero() {
		t.Fatalf("migration should recreate empty status history: %+v, %v", state, err)
	}
	idx.gitlab = failedSourceTree{tree}
	if r := idx.IndexRepo(ctx, repo, false); r.Err == nil {
		t.Fatal("source outage should not confirm the new history")
	}
	idx.refreshSourceMetrics(ctx)
	if sourceGauge(t, lastSuccessMetric, repo.Name) != 0 || sourceGauge(t, lastChangeMetric, repo.Name) != 0 ||
		sourceSample(t, corpusMetric, repo.Name, "", "") != nil {
		t.Fatal("empty history after down/up did not clear the old snapshot")
	}
	idx.gitlab = tree
	run()
	if sourceGauge(t, lastSuccessMetric, repo.Name) <= last || sourceGauge(t, lastChangeMetric, repo.Name) != 0 || sourceGauge(t, corpusMetric, repo.Name) != 1 {
		t.Fatal("new baseline after down/up kept stale change history")
	}
}

type failedSourceTree struct{ treeSource }

func (failedSourceTree) ListTree(context.Context, string, string, string, []string, []string) ([]gitlab.TreeEntry, error) {
	return nil, errors.New("test source unavailable")
}

type cancelAfterSourceRead struct {
	treeSource
	cancel context.CancelFunc
}

func (f cancelAfterSourceRead) ListTree(ctx context.Context, project, ref, path string, extensions, excludes []string) ([]gitlab.TreeEntry, error) {
	entries, err := f.treeSource.ListTree(ctx, project, ref, path, extensions, excludes)
	f.cancel()
	return entries, err
}

func TestSourceMetricsCanceledBeforeConfirmation(t *testing.T) {
	st := store.NewMemoryStore()
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	idx := newTestIndexer(st, cancelAfterSourceRead{newFakeTree(nil), cancel}, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	idx.refreshSourceMetrics(t.Context())
	if result := idx.IndexRepo(ctx, repo, false); !errors.Is(result.Err, context.Canceled) {
		t.Fatalf("cancelled source check returned %+v", result)
	}
	if sourceGauge(t, lastSuccessMetric, repo.Name) != 0 ||
		sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue() != 0 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "success").GetHistogram().GetSampleCount() != 0 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "error").GetHistogram().GetSampleCount() != 0 {
		t.Fatal("canceled poll was counted as a completed check")
	}
}

// Simulate cancellation immediately after the first Err check, before the
// observer calls its recorder.
type cancelAfterContextCheck struct {
	context.Context
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelAfterContextCheck) Err() error {
	err := c.Context.Err()
	c.once.Do(c.cancel)
	return err
}

func TestSourceMetricsCancellationAroundConfirmation(t *testing.T) {
	for _, beforeWrite := range []bool{true, false} {
		name := "after_commit"
		if beforeWrite {
			name = "before_recording"
		}
		t.Run(name, func(t *testing.T) {
			st := store.NewMemoryStore()
			repo := RepoConfig{Name: t.Name()}
			cleanSourceMetrics(t, repo.Name)
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			var ctx context.Context = parent
			if beforeWrite {
				ctx = &cancelAfterContextCheck{Context: parent, cancel: cancel}
			}
			idx := newTestIndexer(st, nil, nil, repo)
			idx.initializeSourceMetrics()
			idx.refreshSourceMetrics(t.Context())
			result := Result{source: sourceSnapshot{fingerprint: "test snapshot", documents: 2}}
			idx.observeSourcePoll(ctx, repo.Name, time.Now(), &result, func(ctx context.Context, fingerprint string, documents int) (store.SourcePollState, error) {
				state, err := st.RecordSourcePoll(ctx, repo.Name, fingerprint, documents)
				cancel()
				return state, err
			})
			success := sourceSample(t, pollDurationMetric, repo.Name, "status", "success").GetHistogram().GetSampleCount()
			if beforeWrite {
				if !errors.Is(result.Err, context.Canceled) || sourceGauge(t, lastSuccessMetric, repo.Name) != 0 || success != 0 {
					t.Fatalf("pre-commit cancellation reported a completed check: %+v", result)
				}
			} else if result.Err != nil || sourceGauge(t, lastSuccessMetric, repo.Name) == 0 || success != 1 {
				t.Fatalf("post-commit cancellation discarded a confirmed success: %+v", result)
			}
			if sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue() != 0 {
				t.Fatal("caller cancellation counted as a source fault")
			}
		})
	}
}

type sourcePollRecordHooks struct {
	*store.PgvectorStore
	beforeRecord func()
	afterRecord  func()
}

func (s *sourcePollRecordHooks) TryLockSourcePoll(ctx context.Context, repo string) (func(), store.SourcePollRecorder, bool, error) {
	release, record, acquired, err := s.PgvectorStore.TryLockSourcePoll(ctx, repo)
	if !acquired {
		return release, record, acquired, err
	}
	return release, func(ctx context.Context, fingerprint string, documents int) (store.SourcePollState, error) {
		if s.beforeRecord != nil {
			s.beforeRecord()
		}
		state, err := record(ctx, fingerprint, documents)
		if err == nil && s.afterRecord != nil {
			s.afterRecord()
		}
		return state, err
	}, true, nil
}

func TestPgSourceMetricsConfirmationAcrossReset(t *testing.T) {
	pg, _, exec := newPgIndexerFixture(t)
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	tree := newFakeTree(map[string]fakeFile{"one.md": gitTestFile("# One\nbody")})
	st := &sourcePollRecordHooks{PgvectorStore: pg}
	idx := newTestIndexer(st, tree, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	if result := idx.IndexRepo(t.Context(), repo, false); result.Err != nil {
		t.Fatal(result.Err)
	}
	old := sourceGauge(t, lastSuccessMetric, repo.Name)
	exec(`TRUNCATE source_poll_state`)
	st.beforeRecord = func() {
		idx.refreshSourceMetrics(t.Context())
		if sourceGauge(t, lastSuccessMetric, repo.Name) != 0 || sourceSample(t, corpusMetric, repo.Name, "", "") != nil {
			t.Fatal("test did not observe the empty history before the commit")
		}
	}
	if result := idx.IndexRepo(t.Context(), repo, false); result.Err != nil ||
		sourceGauge(t, lastSuccessMetric, repo.Name) <= old || sourceGauge(t, corpusMetric, repo.Name) != 1 {
		t.Fatalf("completed poll was not restored after the concurrent history reset: %+v", result)
	}
}

func resetSourcePollHistory(t *testing.T, exec func(string), check func(string)) {
	t.Helper()
	sql, err := migrations.InitialUp(pgTestDim)
	if err != nil {
		t.Fatal(err)
	}
	exec("DROP TABLE source_poll_receipts, source_poll_state, vedasila_schema_migrations")
	if check != nil {
		check("unversioned")
	}
	exec(sql)
	if check != nil {
		check("initial")
	}
}

func TestPgSourceMetricsLateFirstConfirmationAfterReset(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	tree := newFakeTree(map[string]fakeFile{"one.md": gitTestFile("# One\nbody")})
	st := &sourcePollRecordHooks{PgvectorStore: pg}
	idx := newTestIndexer(st, tree, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	idx.refreshSourceMetrics(ctx) // the registry already knows that history is empty
	checkEmpty := func() {
		t.Helper()
		if sourceGauge(t, lastSuccessMetric, repo.Name) != 0 || sourceGauge(t, lastChangeMetric, repo.Name) != 0 ||
			sourceSample(t, corpusMetric, repo.Name, "", "") != nil {
			t.Fatal("dropped history was exposed in the metrics")
		}
	}
	checkEmpty()
	st.afterRecord = func() {
		if state, err := pg.ReadSourcePoll(ctx, repo.Name); err != nil || state.LastSuccess.IsZero() || state.Documents != 1 ||
			count("SELECT count(*) FROM source_poll_receipts") != 1 {
			t.Fatalf("first confirmation was not committed: %+v, %v", state, err)
		}
		resetSourcePollHistory(t, exec, nil)
		idx.refreshSourceMetrics(ctx)
		checkEmpty()
	}
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	checkEmpty() // the delayed receipt cannot republish the discarded snapshot
	st.afterRecord = nil
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil || r.ProcessedFiles != 0 ||
		sourceGauge(t, lastSuccessMetric, repo.Name) == 0 || sourceGauge(t, corpusMetric, repo.Name) != 1 {
		t.Fatalf("new confirmation did not publish the corpus: %+v", r)
	}
}

func TestPgSourceMetricsHistorySurvivesIndexClear(t *testing.T) {
	pg, count, _ := newPgIndexerFixture(t)
	ctx := t.Context()
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	tree := newFakeTree(map[string]fakeFile{"one.md": gitTestFile("# One\nbody")})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	change := gitTestFile("# Changed\nbody")
	tree.set("one.md", change.sha, change.content)
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	lastChange := sourceGauge(t, lastChangeMetric, repo.Name)
	lastSuccess := sourceGauge(t, lastSuccessMetric, repo.Name)
	if lastChange == 0 || lastSuccess == 0 {
		t.Fatal("test did not establish source history")
	}
	if err := pg.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	idx.refreshSourceMetrics(ctx)
	if count("SELECT count(*) FROM chunks") != 0 || count("SELECT count(*) FROM document_headings") != 0 || count("SELECT count(*) FROM source_poll_receipts") != 2 ||
		sourceGauge(t, lastChangeMetric, repo.Name) != lastChange || sourceGauge(t, lastSuccessMetric, repo.Name) != lastSuccess || sourceGauge(t, corpusMetric, repo.Name) != 1 {
		t.Fatal("clearing the local index changed the confirmed source history")
	}
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil || r.ProcessedFiles != 1 ||
		sourceGauge(t, lastChangeMetric, repo.Name) != lastChange || sourceGauge(t, lastSuccessMetric, repo.Name) <= lastSuccess {
		t.Fatalf("rebuilding the index falsely recorded a source change: %+v", r)
	}
}

func TestSourceMetricsUnknownCommit(t *testing.T) {
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	idx := newTestIndexer(store.NewMemoryStore(), nil, nil, repo)
	idx.initializeSourceMetrics()
	idx.refreshSourceMetrics(t.Context())
	result := Result{ProcessedFiles: 2, source: sourceSnapshot{fingerprint: "snapshot", documents: 2}}
	idx.observeSourcePoll(t.Context(), repo.Name, time.Now(), &result, func(context.Context, string, int) (store.SourcePollState, error) {
		return store.SourcePollState{}, store.ErrSourcePollOutcomeUnknown
	})
	if !errors.Is(result.Err, store.ErrSourcePollOutcomeUnknown) || result.ProcessedFiles != 2 ||
		sourceGauge(t, lastSuccessMetric, repo.Name) != 0 ||
		sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue() != 0 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "success").GetHistogram().GetSampleCount() != 0 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "error").GetHistogram().GetSampleCount() != 0 {
		t.Fatalf("unknown commit was reported as a known result: %+v", result)
	}
}

func TestPgSourcePollReportsConfirmationFailure(t *testing.T) {
	pg, count, exec := newPgIndexerFixture(t)
	ctx := t.Context()
	repo := RepoConfig{Name: t.Name()}
	cleanSourceMetrics(t, repo.Name)
	tree := newFakeTree(map[string]fakeFile{"one.md": gitTestFile("# One\nbody")})
	idx := newTestIndexer(pg, tree, &fakeEmbedder{}, repo)
	idx.initializeSourceMetrics()
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil {
		t.Fatal(r.Err)
	}
	first := sourceGauge(t, lastSuccessMetric, repo.Name)
	second := gitTestFile("# Two\nbody")
	tree.set("two.md", second.sha, second.content)
	exec(`CREATE FUNCTION reject_source_poll_status() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'sensitive CANARY'; END $$;
		CREATE TRIGGER reject_source_poll_status BEFORE UPDATE ON source_poll_state
		FOR EACH ROW EXECUTE FUNCTION reject_source_poll_status();`)
	res := idx.IndexRepo(ctx, repo, false)
	if res.Err == nil || !strings.Contains(res.Message, "status write failed: SQLSTATE P0001") ||
		strings.Contains(res.Err.Error()+res.Message, "CANARY") || res.ProcessedFiles != 1 ||
		count("SELECT count(*) FROM chunks WHERE path = 'two.md'") != 1 {
		t.Fatalf("confirmation failure did not return sanitized error and processing results: %+v", res)
	}
	if sourceGauge(t, lastSuccessMetric, repo.Name) != first || sourceGauge(t, corpusMetric, repo.Name) != 1 ||
		sourceSample(t, pollErrorsMetric, repo.Name, "", "").GetCounter().GetValue() != 1 ||
		sourceSample(t, pollDurationMetric, repo.Name, "status", "error").GetHistogram().GetSampleCount() != 1 {
		t.Fatal("denied status write did not leave metrics on the last confirmed snapshot")
	}
	exec(`DROP TRIGGER reject_source_poll_status ON source_poll_state`)
	if r := idx.IndexRepo(ctx, repo, false); r.Err != nil || r.ProcessedFiles != 0 ||
		sourceGauge(t, lastChangeMetric, repo.Name) <= first || sourceGauge(t, corpusMetric, repo.Name) != 2 {
		t.Fatalf("retry did not confirm the already indexed content: %+v", r)
	}
}

func TestPgSourceHeadingDeletionMetrics(t *testing.T) {
	for _, scenario := range []struct {
		op       string
		deferred bool
	}{
		{op: "deleted"}, {op: "empty"}, {op: "orphan"},
		{op: "deleted", deferred: true}, {op: "empty", deferred: true}, {op: "orphan", deferred: true},
	} {
		name := scenario.op
		if scenario.deferred {
			name += "_commit"
		}
		t.Run(name, func(t *testing.T) {
			pg, count, exec := newPgIndexerFixture(t)
			ctx := t.Context()
			repo := RepoConfig{Name: "source-heading-" + name}
			cleanSourceMetrics(t, repo.Name)
			tree := newFakeTree(map[string]fakeFile{"one.md": gitTestFile("# One\nbody")})
			idx := newTestIndexer(pg, tree, &fakeEmbedder{}, repo)
			idx.initializeSourceMetrics()
			if r := idx.IndexRepo(ctx, repo, false); r.Err != nil {
				t.Fatal(r.Err)
			}
			first := sourceGauge(t, lastSuccessMetric, repo.Name)
			switch scenario.op {
			case "deleted":
				delete(tree.files, "one.md")
			case "empty":
				file := gitTestFile("")
				tree.set("one.md", file.sha, file.content)
			case "orphan":
				exec(`UPDATE document_headings SET path = 'orphan.md' WHERE path = 'one.md'`)
			}
			exec(`CREATE FUNCTION reject_heading_delete() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'test heading deletion failure'; END $$;`)
			if scenario.deferred {
				exec(`CREATE CONSTRAINT TRIGGER reject_heading_delete AFTER DELETE ON document_headings
					DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_heading_delete()`)
			} else {
				exec(`CREATE TRIGGER reject_heading_delete BEFORE DELETE ON document_headings
					FOR EACH ROW EXECUTE FUNCTION reject_heading_delete()`)
			}
			if r := idx.IndexRepo(ctx, repo, false); r.Err == nil ||
				count("SELECT count(*) FROM document_headings") != 1 || count("SELECT count(*) FROM chunks") != 1 ||
				sourceGauge(t, lastSuccessMetric, repo.Name) != first ||
				sourceSample(t, headingErrorsMetric, repo.Name, "stage", "publish").GetCounter().GetValue() != 1 {
				t.Fatalf("failed structural deletion did not roll back and increment once: %+v", r)
			}
		})
	}
}
