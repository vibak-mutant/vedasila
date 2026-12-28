package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// outcomeWrite is one write tool on the fixture of the section tests.
type outcomeWrite struct {
	write  func(*pushFixture) (bool, string)
	status string
	file   string // repository path the write changes
	want   string // its content afterwards, empty if it is deleted
}

const (
	freshDoc = "# Fresh\n\nOur file.\n"
	oursDoc  = "# Doc\n\nOur version.\n"
)

var (
	fileWrites = map[string]outcomeWrite{
		"create": {func(f *pushFixture) (bool, string) { return f.create("fresh.md", freshDoc) }, "created", "docs/fresh.md", freshDoc},
		"update": {func(f *pushFixture) (bool, string) { return f.update("doc.md", oursDoc, blob(patchDoc)) }, "updated", sectionDoc, oursDoc},
		"delete": {func(f *pushFixture) (bool, string) { return f.delete("doc.md", blob(patchDoc)) }, "deleted", sectionDoc, ""},
	}
	sectionWrites = map[string]outcomeWrite{
		"patch": {func(f *pushFixture) (bool, string) { return f.patch(patchArgs("replace_body", "New table.")) }, "patched",
			sectionDoc, strings.Replace(patchDoc, "Old table.", "New table.", 1)},
		"insert": {func(f *pushFixture) (bool, string) { return f.insert(insertArgs("before", logs, alerts)) }, "inserted",
			sectionDoc, docWithAlerts},
	}
)

func (w outcomeWrite) requireApplied(f *pushFixture, commit string) {
	f.t.Helper()
	got := f.run(f.remote, "ls-tree", "--object-only", commit, "--", w.file)
	want := ""
	if w.want != "" {
		want = blob(w.want)
	}
	if got != want {
		f.t.Fatalf("%s at %s is %q, want %q", w.file, commit, got, want)
	}
}

// reportRejected makes the server apply the first push, run the script and
// answer that it rejected the push.
func (f *pushFixture) reportRejected(then string) {
	f.t.Helper()
	f.hook("update", `
[ ! -e "$PUSH_FIXTURE/applied" ] || exit 0
touch "$PUSH_FIXTURE/applied"
env -u GIT_QUARANTINE_PATH git update-ref "$1" "$3" || exit 0
`+then+`
exit 1
`)
}

// The server applies the push and answers that it rejected it. The branch
// holds the commit, so the write succeeded, whatever was committed on top.
func TestGitFileWriteRejectedButApplied(t *testing.T) {
	// A foreign commit on top of ours, made before the server answers.
	on := func(change string) string {
		return `(
	unset $(git rev-parse --local-env-vars) GIT_QUARANTINE_PATH
	cd "$PUSH_FIXTURE/author" && git fetch -q origin && git reset -q --hard origin/main &&
	` + change + ` && git add -A && git commit -qm later && git push -q origin HEAD:main &&
	git rev-parse HEAD >>"$PUSH_FIXTURE/foreign"
) || exit 1`
	}
	for op, w := range fileWrites {
		for name, then := range map[string]string{
			"at the tip":                  "",
			"below another file's commit": on(`echo note >>docs/other.md`),
			"below a change of the file":  on(`echo later >` + w.file),
		} {
			t.Run(op+" "+name, func(t *testing.T) {
				f := newSectionFixture(t)
				f.reportRejected(then)
				ok := writeCount(t, op, "ok")
				failed, text := w.write(f)
				out := requireWritten(t, failed, text, w.status)
				ours := "refs/heads/main"
				if then != "" {
					ours = "refs/heads/main~1"
					f.requireForeignReachable()
				}
				commit := f.run(f.remote, "rev-parse", ours)
				revision := ""
				if w.want != "" {
					revision = blob(w.want)
				}
				if out["commit"] != commit || out["revision"] != revision {
					t.Fatalf("result = %v, our commit %s", out, commit)
				}
				w.requireApplied(f, commit)
				if n := f.pushes(); n != 1 {
					t.Fatalf("%d pushes, want 1", n)
				}
				if got := writeCount(t, op, "ok"); got != ok+1 {
					t.Errorf("ok counted %v times", got-ok)
				}
			})
		}
	}
}

// The search for the commit fails, whether while its history is fetched or
// while it is read: that is no proof of absence, so nothing is made again.
func TestGitWriteRejectedAndSearchFails(t *testing.T) {
	writes := map[string]outcomeWrite{}
	for _, group := range []map[string]outcomeWrite{fileWrites, sectionWrites} {
		for op, w := range group {
			writes[op] = w
		}
	}
	for op, w := range writes {
		for name, failing := range map[string]string{
			"fetch fails":   "fetch",
			"reading fails": "rev-list",
		} {
			t.Run(op+" "+name, func(t *testing.T) {
				f := newSectionFixture(t)
				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				f.script(filepath.Join(f.root, "git"), `
case " $* " in
*" --git-dir "*/.write-*" `+failing+` "*)
	echo search >>"$PUSH_FIXTURE/searches"
	exit 128
	;;
esac
exec '`+git+`' "$@"
`)
				f.reportRejected("")
				unknown := writeCount(t, op, "unknown")
				failed, text := w.write(f)
				if _, err := os.Stat(filepath.Join(f.root, "searches")); err != nil {
					t.Fatalf("the search did not fail: %v; answer %q", err, text)
				}
				if !failed || !strings.Contains(text, "outcome unknown") || strings.Contains(text, "nothing was committed") {
					t.Fatalf("want unknown outcome, got %v %q", failed, text)
				}
				if section := sectionWrites[op].write != nil; strings.Contains(text, "twice") != section {
					t.Fatalf("warning about a second insert: %q", text)
				}
				w.requireApplied(f, "refs/heads/main")
				if f.pushes() != 1 || f.commits() != "2" {
					t.Fatalf("%s commits after %d pushes", f.commits(), f.pushes())
				}
				if got := writeCount(t, op, "unknown"); got != unknown+1 {
					t.Errorf("unknown counted %v times", got-unknown)
				}
			})
		}
	}
}

// The push is reported as rejected and the server cannot be reached again.
func TestGitSectionEditRejectedAndBranchUnreadable(t *testing.T) {
	for op, w := range sectionWrites {
		t.Run(op, func(t *testing.T) {
			f := newSectionFixture(t)
			f.reportRejected(`touch "$PUSH_FIXTURE/offline"`)
			unknown := writeCount(t, op, "unknown")
			failed, text := w.write(f)
			if !failed || !strings.Contains(text, "outcome unknown") || !strings.Contains(text, "twice") ||
				strings.Contains(text, "nothing was committed") {
				t.Fatalf("want unknown outcome, got %v %q", failed, text)
			}
			w.requireApplied(f, "refs/heads/main")
			if f.pushes() != 1 || f.commits() != "2" || writeCount(t, op, "unknown") != unknown+1 {
				t.Fatalf("%s commits after %d pushes", f.commits(), f.pushes())
			}
		})
	}
}

// A write of a whole file cannot add text twice. It has failed, but whether
// the branch holds it was not checked: the answer does not claim that nothing
// was committed, and the outcome is counted neither as ok nor as unknown.
func TestGitFileWriteRejectedAndBranchUnreadable(t *testing.T) {
	requireFailed := func(t *testing.T, f *pushFixture, op string, w outcomeWrite) {
		t.Helper()
		before := map[string]float64{}
		for _, outcome := range []string{"ok", "unknown", "error"} {
			before[outcome] = writeCount(t, op, outcome)
		}
		failed, text := w.write(f)
		if !failed || !strings.Contains(text, "cannot be read") || !strings.Contains(text, "check the document before retrying") {
			t.Fatalf("want a failed write to be checked, got %v %q", failed, text)
		}
		if strings.Contains(text, "nothing was committed") || strings.Contains(text, "unknown") {
			t.Fatalf("answer claims what was not checked: %q", text)
		}
		for outcome, count := range before {
			want := count
			if outcome == "error" {
				want++
			}
			if got := writeCount(t, op, outcome); got != want {
				t.Errorf("%s counted %v times", outcome, got-count)
			}
		}
		if n := f.pushes(); n != 1 {
			t.Fatalf("%d pushes, want 1", n)
		}
	}
	for op, w := range fileWrites {
		t.Run(op+" refused", func(t *testing.T) {
			f := newSectionFixture(t)
			f.hook("pre-receive", `touch "$PUSH_FIXTURE/offline"; exit 1`)
			head := f.head()
			requireFailed(t, f, op, w)
			if f.head() != head {
				t.Fatal("the refused push changed the branch")
			}
		})
		// The server applied the push, so the local commit is in the branch.
		t.Run(op+" applied", func(t *testing.T) {
			f := newSectionFixture(t)
			f.reportRejected(`touch "$PUSH_FIXTURE/offline"`)
			requireFailed(t, f, op, w)
			w.requireApplied(f, "refs/heads/main")
			if f.commits() != "2" {
				t.Fatalf("%s commits", f.commits())
			}
		})
	}
}

// The branch position cannot be asked for, but the server is back for the next
// transfer: the check that the answer asks for must see the present document.
func TestGitFileWriteUnverifiedRefreshesReads(t *testing.T) {
	f := newSectionFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f.sync()
	if failed, text := f.get("doc.md"); failed || !strings.Contains(text, "Old table.") {
		t.Fatalf("read before the write: %v %q", failed, text)
	}
	f.script(filepath.Join(f.root, "git"), `
case " $* " in
*" --git-dir "*/.write-*" ls-remote "*) exit 128 ;;
esac
exec '`+git+`' "$@"
`)
	f.reportRejected("")
	if failed, text := f.update("doc.md", oursDoc, blob(patchDoc)); !failed || !strings.Contains(text, "cannot be read") {
		t.Fatalf("want a failed write, got %v %q", failed, text)
	}
	if failed, text := f.get("doc.md"); failed || !strings.Contains(text, "Our version.") {
		t.Fatalf("read after the write: %v %q", failed, text)
	}
}
