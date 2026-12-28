package store

import (
	"testing"
)

func confirmPoll(t *testing.T, s *PgvectorStore, repo string) {
	t.Helper()
	release, record, acquired, err := s.TryLockSourcePoll(t.Context(), repo)
	if err != nil || !acquired {
		t.Fatalf("lock %s: %v %v", repo, acquired, err)
	}
	defer release()
	if _, err := record(t.Context(), "fingerprint", 7); err != nil {
		t.Fatal(err)
	}
}

func requirePoll(t *testing.T, s *PgvectorStore, repo string, documents int) {
	t.Helper()
	state, err := s.ReadSourcePoll(t.Context(), repo)
	if err != nil || state.Documents != documents || state.LastSuccess.IsZero() != (documents == 0) {
		t.Fatalf("%s: poll state %+v, want %d documents, %v", repo, state, documents, err)
	}
}

// Other selection settings hide the former rows and their status at once, and
// the claim removes them without touching another source.
func TestPgSelectionChangeRemovesTheFormerIndex(t *testing.T) {
	first, ctx := newSchemaTestStore(t)
	kb, other := clientBinding("beta", "clients/beta"), clientBinding("beta", "clients/beta")
	kb.Selection, other.Selection, other.Repo = "md+txt", "md+txt", "other"
	first.PinSources([]SourceBinding{kb, other})
	for _, b := range []SourceBinding{kb, other} {
		mustClaim(t, first, b, true, false)
		seedBound(t, first, b.Repo, "clients/beta/a.txt")
		confirmPoll(t, first, b.Repo)
		requirePoll(t, first, b.Repo, 7)
	}

	next := NewPgvectorStore(first.pool)
	kb.Selection = "md"
	next.PinSources([]SourceBinding{kb, other})
	for _, step := range []func(){func() {}, func() { mustClaim(t, next, kb, true, true) }} {
		step()
		requirePoll(t, next, "kb", 0)
		requirePoll(t, next, "other", 7)
		if paths, err := next.ListPaths(ctx, "kb"); err != nil || len(paths) != 0 {
			t.Fatalf("former documents are listed: %v %v", paths, err)
		}
		if rows, err := next.RegexScan(ctx, "quartz", SearchFilter{}, 10); err != nil || len(rows) != 1 || rows[0].Repo != "other" {
			t.Fatalf("regex: %+v %v", rows, err)
		}
		if rows, err := next.SearchFullText(ctx, "quartz", 10, SearchFilter{}); err != nil || len(rows) != 1 || rows[0].Repo != "other" {
			t.Fatalf("full text: %+v %v", rows, err)
		}
	}
	if countRows(t, next, "chunks") != 1 || countRows(t, next, "source_poll_state") != 1 {
		t.Error("the claim did not remove exactly the rows of its source")
	}
	requirePoll(t, first, "kb", 0)
	mustClaim(t, next, kb, false, false)
}

// The status of the former directory does not describe the new one.
func TestPgClientRootChangeDropsPollState(t *testing.T) {
	first, _ := newSchemaTestStore(t)
	a, b := clientBinding("beta", "clients/a"), clientBinding("beta", "clients/b")
	first.PinSources([]SourceBinding{a})
	mustClaim(t, first, a, true, false)
	seedBound(t, first, "kb", "clients/a/a.md")
	confirmPoll(t, first, "kb")
	requirePoll(t, first, "kb", 7)

	next := NewPgvectorStore(first.pool)
	next.PinSources([]SourceBinding{b})
	requirePoll(t, next, "kb", 0)
	mustClaim(t, next, b, true, false)
	requirePoll(t, next, "kb", 0)
	if countRows(t, next, "chunks") != 0 || countRows(t, next, "source_poll_state") != 0 {
		t.Error("data of the former directory stayed")
	}
	confirmPoll(t, next, "kb")
	requirePoll(t, next, "kb", 7)
	requirePoll(t, first, "kb", 0)
	mustClaim(t, next, b, false, false)
	requirePoll(t, next, "kb", 7)
}

// A pass without Workspaces over another selection takes the proof away too.
func TestPgForgetSourceComparesTheSelection(t *testing.T) {
	s, ctx := newSchemaTestStore(t)
	legacy := clientBinding("", "")
	legacy.Selection = "md+txt"
	if err := s.ConfirmSource(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	legacy.Selection = "md"
	if err := s.ForgetSource(ctx, legacy); err != nil || countRows(t, s, "source_bindings") != 0 {
		t.Fatalf("the binding of another selection stayed: %v", err)
	}
}
