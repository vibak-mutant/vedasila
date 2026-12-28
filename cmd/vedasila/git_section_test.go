package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/sourcetree"
)

const (
	sectionDoc = "docs/doc.md"
	logs       = "# Monitoring / ## Logs"
	alerts     = "## Alerts\n\nAlerts text."
)

// docWithAlerts is patchDoc after alerts was inserted before the Logs section.
var docWithAlerts = strings.Replace(patchDoc, "## Logs", alerts+"\n\n## Logs", 1)

func newSectionFixture(t *testing.T) *pushFixture {
	t.Helper()
	return newPushFixture(t, map[string]string{sectionDoc: patchDoc, "docs/other.md": "# Other\n"})
}

func patchArgs(op, content string) map[string]any {
	args := map[string]any{"repo": "docs", "filename": "doc.md", "heading_path": logs, "op": op, "commit_message": "Update logs"}
	if content != "" {
		args["content"] = content
	}
	return args
}

func insertArgs(position, heading, content string) map[string]any {
	return map[string]any{"repo": "docs", "filename": "doc.md", "heading_path": heading, "position": position,
		"content": content, "commit_message": "Add alerts"}
}

func (f *pushFixture) patch(args map[string]any) (bool, string) {
	f.t.Helper()
	return f.call(patchSectionHandler(f.idx, f.rx), args)
}

func (f *pushFixture) insert(args map[string]any) (bool, string) {
	f.t.Helper()
	return f.call(insertSectionHandler(f.idx, f.rx), args)
}

func (f *pushFixture) commits() string {
	return f.run(f.remote, "rev-list", "--count", "refs/heads/main")
}

// requireInsertedOnce checks the one thing no retry may get wrong.
func (f *pushFixture) requireInsertedOnce() {
	f.t.Helper()
	if body, _ := f.remoteFile(sectionDoc); strings.Count(body, "## Alerts") != 1 {
		f.t.Fatalf("section inserted %d times:\n%s", strings.Count(body, "## Alerts"), body)
	}
}

func requireSectionCommit(t *testing.T, f *pushFixture, out map[string]string, subject, want string) {
	t.Helper()
	f.requireFile(sectionDoc, want)
	if out["commit"] != f.head() || out["revision"] != blob(want) || out["path"] != "doc.md" || out["repo"] != "docs" {
		t.Fatalf("result = %v, branch at %s", out, f.head())
	}
	got := f.run(f.remote, "log", "-1", "--format=%an <%ae>|%s|%(trailers:key=mcp-actor,valueonly,separator=)", "refs/heads/main")
	if wantCommit := "Docs Bot <bot@example.org>|" + subject + "|" + auth.ActorFromContext(t.Context()); got != wantCommit {
		t.Fatalf("commit = %q, want %q", got, wantCommit)
	}
}

func TestGitPatchSectionOperations(t *testing.T) {
	for _, tc := range patchOperationCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSectionFixture(t)
			if tc.competing {
				f.raceCommits(1, `sed -i 's/Metrics text\./Concurrent metrics edit./' docs/doc.md`)
			}
			args := patchArgs(tc.op, tc.content)
			if tc.drop {
				args["drop_children"] = true
			}
			head := f.head()
			ok := writeCount(t, "patch", "ok")
			failed, text := f.patch(args)
			if tc.wantError != "" {
				f.refusedUnchanged(head, failed, text, tc.wantError)
				if f.pushes() != 0 {
					t.Fatalf("%d pushes for a refused edit", f.pushes())
				}
				return
			}
			out := requireWritten(t, failed, text, "patched")
			requireSectionCommit(t, f, out, "Update logs", tc.want)
			if out["op"] != tc.op || writeCount(t, "patch", "ok") != ok+1 {
				t.Fatalf("result = %v", out)
			}
			// The instance that wrote serves the edited file at once.
			if failed, text = f.get("doc.md"); failed || !strings.HasSuffix(text, tc.want) {
				t.Fatalf("get_document: %v %q", failed, text)
			}
		})
	}
}

func TestGitInsertSection(t *testing.T) {
	for _, tc := range []struct{ position, heading, want string }{
		{"before", logs, docWithAlerts},
		{"after", logs, strings.Replace(patchDoc, "## Metrics", alerts+"\n\n## Metrics", 1)},
		{"after", "# Monitoring / ## Metrics", patchDoc + "\n" + alerts + "\n"},
	} {
		t.Run(tc.position+" "+tc.heading, func(t *testing.T) {
			f := newSectionFixture(t)
			ok := writeCount(t, "insert", "ok")
			failed, text := f.insert(insertArgs(tc.position, tc.heading, alerts))
			out := requireWritten(t, failed, text, "inserted")
			requireSectionCommit(t, f, out, "Add alerts", tc.want)
			if out["position"] != tc.position || writeCount(t, "insert", "ok") != ok+1 || f.pushes() != 1 {
				t.Fatalf("result = %v after %d pushes", out, f.pushes())
			}
			f.rx.wg.Wait()
			tracking, err := f.st.GetTracking(t.Context(), "docs")
			if err != nil || tracking[sectionDoc] != blob(tc.want) {
				t.Fatalf("index after insert: %v %v", tracking, err)
			}
		})
	}
}

// Another writer changes a different section of the same file between the read
// and the push: the edit is made again on the new content and both survive.
func TestGitSectionEditKeepsForeignSection(t *testing.T) {
	const line = "Foreign line 0.\n"
	const addLine = `echo "Foreign line $count." >>docs/doc.md`
	edits := map[string]struct {
		write func(*pushFixture) (bool, string)
		want  string
	}{
		"patch": {func(f *pushFixture) (bool, string) { return f.patch(patchArgs("replace_body", "New table.")) },
			strings.Replace(patchDoc, "Old table.", "New table.", 1) + line},
		"insert": {func(f *pushFixture) (bool, string) { return f.insert(insertArgs("before", logs, alerts)) }, docWithAlerts + line},
	}
	for name, edit := range edits {
		// The client sees that the branch has moved and sends nothing.
		t.Run(name+" moved before the push", func(t *testing.T) {
			f := newSectionFixture(t)
			f.raceCommits(1, addLine)
			if failed, text := edit.write(f); failed {
				t.Fatalf("%s %s", text, f.log())
			}
			f.requireFile(sectionDoc, edit.want)
			f.requireForeignReachable()
			if f.pushes() != 2 {
				t.Fatalf("%d pushes, want 2", f.pushes())
			}
		})
		// The branch moves after the remote advertised it: the server rejects.
		t.Run(name+" moved during the push", func(t *testing.T) {
			f := newSectionFixture(t)
			f.sync()
			f.write(sectionDoc, patchDoc+line)
			f.run(f.author, "commit", "-qam", "foreign")
			f.run(f.author, "push", "-q", "origin", "HEAD:refs/heads/waiting")
			foreign := f.run(f.author, "rev-parse", "HEAD")
			f.hook("pre-receive", `
[ ! -e "$PUSH_FIXTURE/moved" ] || exit 0
touch "$PUSH_FIXTURE/moved"
env -u GIT_QUARANTINE_PATH git update-ref refs/heads/main refs/heads/waiting
`)
			if failed, text := edit.write(f); failed {
				t.Fatal(text)
			}
			f.requireFile(sectionDoc, edit.want)
			f.run(f.remote, "merge-base", "--is-ancestor", foreign, "refs/heads/main")
			if f.pushes() != 2 {
				t.Fatalf("%d pushes, want 2", f.pushes())
			}
		})
	}
	// A server without partial clone support sends whole files.
	t.Run("without partial clone", func(t *testing.T) {
		f := newSectionFixture(t)
		f.run(f.remote, "config", "uploadpack.allowFilter", "false")
		f.raceCommits(1, addLine)
		if failed, text := edits["insert"].write(f); failed {
			t.Fatal(text)
		}
		f.requireFile(sectionDoc, edits["insert"].want)
	})
	// Two edits of one section: the later one wins, the earlier stays in history.
	t.Run("same section", func(t *testing.T) {
		f := newSectionFixture(t)
		f.raceCommits(1, `sed -i 's/Old table\./Their table./' docs/doc.md`)
		if failed, text := edits["patch"].write(f); failed {
			t.Fatal(text)
		}
		f.requireFile(sectionDoc, strings.Replace(patchDoc, "Old table.", "New table.", 1))
		f.requireForeignReachable()
	})
	t.Run("two edits of this instance", func(t *testing.T) {
		f := newSectionFixture(t)
		metrics := patchArgs("replace_body", "New numbers.")
		metrics["heading_path"] = "# Monitoring / ## Metrics"
		var wg sync.WaitGroup
		for _, args := range []map[string]any{patchArgs("replace_body", "New table."), metrics} {
			wg.Go(func() {
				result, err := patchSectionHandler(f.idx, f.rx)(t.Context(), mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: args}})
				if err != nil || result.IsError {
					t.Errorf("concurrent edit: %v %v", result, err)
				}
			})
		}
		wg.Wait()
		f.requireFile(sectionDoc, strings.NewReplacer("Old table.", "New table.", "Metrics text.", "New numbers.").Replace(patchDoc))
	})
}

// What another writer did in between decides the retry: the edit is judged
// against the content it is now applied to.
func TestGitSectionEditRetryJudgesFreshContent(t *testing.T) {
	for _, tc := range []struct {
		name, change, op, content, refusal string
	}{
		{"section renamed", `sed -i 's/^## Logs$/## Journals/' docs/doc.md`, "replace_body", "New table.", "heading not found"},
		{"subsection added", `sed -i 's/^## Metrics$/### Traces\n\nTrace text.\n\n## Metrics/' docs/doc.md`, "replace",
			"## Logs\n\nChanged.\n\n### Loki\n\nLoki text.\n\n### Retention\n\nRetention text.", "### Traces"},
		{"same change made", `sed -i 's/Old table\./New table./' docs/doc.md`, "replace_body", "New table.", "no changes made"},
		{"file deleted", `rm docs/doc.md`, "delete", "", "file not found"},
		{"file grown too large", `head -c 2097153 /dev/zero | tr '\0' a >>docs/doc.md`, "replace_body", "New table.", "size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSectionFixture(t)
			f.raceCommits(1, tc.change)
			failed, text := f.patch(patchArgs(tc.op, tc.content))
			if !failed || !strings.Contains(text, tc.refusal) {
				t.Fatalf("want refusal %q, got %v %q; %s", tc.refusal, failed, text, f.log())
			}
			f.requireForeignReachable()
			// Only the refused attempt was sent: the branch ends at the foreign commit.
			if f.pushes() != 1 || f.commits() != "2" {
				t.Fatalf("%d pushes, %s commits", f.pushes(), f.commits())
			}
		})
	}
}

func TestGitSectionEditThreeAttempts(t *testing.T) {
	for op, write := range map[string]func(*pushFixture) (bool, string){
		"patch":  func(f *pushFixture) (bool, string) { return f.patch(patchArgs("append", "After.")) },
		"insert": func(f *pushFixture) (bool, string) { return f.insert(insertArgs("before", logs, alerts)) },
	} {
		t.Run(op, func(t *testing.T) {
			f := newSectionFixture(t)
			f.raceCommits(5, `echo "Foreign line $count." >>docs/doc.md`)
			conflicts := writeCount(t, op, "conflict")
			failed, text := write(f)
			if !failed || !strings.Contains(text, "gave up after 3 attempts") || !strings.Contains(text, "nothing was committed") {
				t.Fatalf("got %v %q; %s", failed, text, f.log())
			}
			f.requireFile(sectionDoc, patchDoc+"Foreign line 0.\nForeign line 1.\nForeign line 2.\n")
			f.requireForeignReachable()
			if f.pushes() != 3 || writeCount(t, op, "conflict") != conflicts+1 {
				t.Fatalf("%d pushes, want 3", f.pushes())
			}
		})
	}
}

// The server applies the push and answers that it rejected it. The branch
// holds the commit, so the edit must not be made a second time.
func TestGitSectionEditRejectedButApplied(t *testing.T) {
	for name, then := range map[string]string{
		"at the tip": "",
		"below another commit": `(
	unset $(git rev-parse --local-env-vars) GIT_QUARANTINE_PATH
	cd "$PUSH_FIXTURE/author" && git fetch -q origin && git reset -q --hard origin/main &&
	echo "Foreign line." >>docs/doc.md && git commit -qam later && git push -q origin HEAD:main
) || exit 1`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSectionFixture(t)
			f.hook("update", `
[ ! -e "$PUSH_FIXTURE/applied" ] || exit 0
touch "$PUSH_FIXTURE/applied"
env -u GIT_QUARANTINE_PATH git update-ref "$1" "$3" || exit 0
`+then+`
exit 1
`)
			failed, text := f.insert(insertArgs("before", logs, alerts))
			out := requireWritten(t, failed, text, "inserted")
			f.requireInsertedOnce()
			if f.pushes() != 1 {
				t.Fatalf("%d pushes, want 1", f.pushes())
			}
			ours := "refs/heads/main"
			if then != "" {
				ours = "refs/heads/main~1"
				f.requireFile(sectionDoc, docWithAlerts+"Foreign line.\n")
			}
			if out["commit"] != f.run(f.remote, "rev-parse", ours) || out["revision"] != blob(docWithAlerts) {
				t.Fatalf("result = %v", out)
			}
		})
	}
}

// A push without a reply is never repeated, so an insert cannot run twice.
func TestGitSectionEditWithoutReply(t *testing.T) {
	lostReply := func(f *pushFixture, then string) {
		f.hook("reference-transaction", `
[ "$1" = committed ] || exit 0
grep -q ' refs/heads/main$' || exit 0
`+then+`
kill -9 $PPID
`)
	}
	insert := func(f *pushFixture) (bool, string) { return f.insert(insertArgs("before", logs, alerts)) }
	t.Run("applied", func(t *testing.T) {
		f := newSectionFixture(t)
		lostReply(f, "")
		failed, text := insert(f)
		requireWritten(t, failed, text, "inserted")
		f.requireFile(sectionDoc, docWithAlerts)
		if f.pushes() != 1 || f.commits() != "2" {
			t.Fatalf("%s commits after %d pushes", f.commits(), f.pushes())
		}
	})
	t.Run("applied, then the file changes", func(t *testing.T) {
		f := newSectionFixture(t)
		lostReply(f, `
[ ! -e "$PUSH_FIXTURE/replaced" ] || exit 0
touch "$PUSH_FIXTURE/replaced"
(
	unset $(git rev-parse --local-env-vars) GIT_QUARANTINE_PATH
	cd "$PUSH_FIXTURE/author" && git fetch -q origin && git reset -q --hard origin/main &&
	echo "Foreign line." >>docs/doc.md && git commit -qam later && git push -q origin HEAD:main
)`)
		unknown := writeCount(t, "insert", "unknown")
		failed, text := insert(f)
		if !failed || !strings.Contains(text, "outcome unknown") || !strings.Contains(text, "twice") {
			t.Fatalf("want unknown outcome, got %v %q", failed, text)
		}
		f.requireInsertedOnce()
		if f.pushes() != 1 || writeCount(t, "insert", "unknown") != unknown+1 {
			t.Fatalf("%d pushes", f.pushes())
		}
	})
	t.Run("applied, then unreachable", func(t *testing.T) {
		f := newSectionFixture(t)
		lostReply(f, `touch "$PUSH_FIXTURE/offline"`)
		failed, text := insert(f)
		if !failed || !strings.Contains(text, "outcome unknown") || !strings.Contains(text, "twice") {
			t.Fatalf("want unknown outcome, got %v %q", failed, text)
		}
		f.requireInsertedOnce()
		if f.pushes() != 1 {
			t.Fatalf("%d pushes", f.pushes())
		}
	})
	for name, deny := range map[string]func(*pushFixture){
		"declined by a hook": func(f *pushFixture) { f.hook("pre-receive", "echo secret-diagnostic >&2\nexit 1\n") },
		"read-only key": func(f *pushFixture) {
			f.beforePush("echo 'ERROR: secret-diagnostic key is read only' >&2\nexit 1\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSectionFixture(t)
			deny(f)
			head := f.head()
			failed, text := insert(f)
			f.refusedUnchanged(head, failed, text, "write access")
			if strings.Contains(text, "secret-diagnostic") || f.pushes() != 1 {
				t.Fatalf("%d pushes: %q", f.pushes(), text)
			}
		})
	}
}

func TestGitSectionEditRefusals(t *testing.T) {
	large := "# Large\n\n" + strings.Repeat("a", sourcetree.MaxFileSize) + "\n"
	f := newPushFixture(t, map[string]string{sectionDoc: patchDoc, "outside.md": "# Outside\n", "docs/private/secret.md": "# Secret\n",
		"docs/note.txt": "# Note\n", "docs/large.md": large})
	if err := os.Symlink("doc.md", filepath.Join(f.author, "docs", "link.md")); err != nil {
		t.Fatal(err)
	}
	f.run(f.author, "add", "-A")
	f.run(f.author, "commit", "-qm", "link")
	f.run(f.author, "update-index", "--add", "--cacheinfo", "160000,"+f.run(f.author, "rev-parse", "HEAD")+",docs/module.md")
	f.run(f.author, "commit", "-qm", "submodule")
	f.run(f.author, "push", "-q", "origin", "main")
	head := f.head()

	// Both tools refuse with the given text and send nothing.
	check := func(name, filename, heading, message string, want ...string) {
		t.Helper()
		patch := map[string]any{"repo": "docs", "filename": filename, "heading_path": heading, "op": "append", "content": "x", "commit_message": message}
		insert := map[string]any{"repo": "docs", "filename": filename, "heading_path": heading, "position": "after", "content": "## X", "commit_message": message}
		for tool, call := range map[string]func() (bool, string){
			"patch":  func() (bool, string) { return f.patch(patch) },
			"insert": func() (bool, string) { return f.insert(insert) },
		} {
			t.Run(tool+" "+name, func(t *testing.T) {
				f.t = t
				failed, text := call()
				f.refusedUnchanged(head, failed, text, want...)
			})
		}
		f.t = t
	}
	check("excluded", "private/secret.md", "# Secret", "m", "excluded")
	check("escape", "../../outside.md", "# Outside", "m", "path traversal")
	check("extension", "note.txt", "# Note", "m", "outside the files")
	check("symlink", "link.md", "# Monitoring", "m", "not a regular file")
	check("submodule", "module.md", "# Monitoring", "m", "not a regular file")
	check("missing file", "missing.md", "# Monitoring", "m", "file not found")
	check("large file", "large.md", "# Large", "m", "size limit")
	check("missing heading", "doc.md", "# Nothing", "m", "heading not found")
	check("empty commit message", "doc.md", logs, " \n", "commit_message")

	grow := strings.Repeat("a", sourcetree.MaxFileSize-len(patchDoc))
	failed, text := f.patch(patchArgs("append", grow))
	f.refusedUnchanged(head, failed, text, "size limit")
	failed, text = f.insert(insertArgs("sideways", logs, alerts))
	f.refusedUnchanged(head, failed, text, "invalid position")
	failed, text = f.insert(insertArgs("after", logs, "no heading"))
	f.refusedUnchanged(head, failed, text, "heading line")
	failed, text = f.patch(patchArgs("replace_body", "Old table."))
	f.refusedUnchanged(head, failed, text, "no changes made")
	if f.pushes() != 0 {
		t.Fatalf("%d pushes for refused edits", f.pushes())
	}
}

// Refusals quote headings for the agent; the log must not.
func TestGitSectionEditRefusalKeepsDocumentOutOfLog(t *testing.T) {
	f := newSectionFixture(t)
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	failed, text := f.patch(patchArgs("replace", "## Logs\n\nChanged."))
	if !failed || !strings.Contains(text, "Loki") {
		t.Fatalf("refusal: %v %q", failed, text)
	}
	missing := patchArgs("delete", "")
	missing["heading_path"] = "# Nothing"
	if failed, text = f.patch(missing); !failed || !strings.Contains(text, "Retention") {
		t.Fatalf("refusal: %v %q", failed, text)
	}
	if got := log.String(); strings.Count(got, "Git write failed") != 2 || strings.Contains(got, "Loki") || strings.Contains(got, "Retention") {
		t.Fatalf("log:\n%s", got)
	}
}

// A refusal judged on content this instance had not read yet brings its clone
// up to date: the section the agent is told to read is the one that refused.
func TestGitSectionEditRefusalRefreshesReads(t *testing.T) {
	f := newSectionFixture(t)
	if failed, text := f.get("doc.md"); failed {
		t.Fatal(text)
	}
	theirs := strings.Replace(patchDoc, "## Metrics", "### Traces\n\nTrace text.\n\n## Metrics", 1)
	f.foreignCommit(sectionDoc, theirs)
	head := f.head()
	failed, text := f.patch(patchArgs("replace", "## Logs\n\nChanged.\n\n### Loki\n\nText.\n\n### Retention\n\nText."))
	f.refusedUnchanged(head, failed, text, "### Traces")
	if failed, text = f.get("doc.md"); failed || !strings.HasSuffix(text, theirs) {
		t.Fatalf("get_document after a refusal: %v %q", failed, text)
	}
}

// A branch rewound between the read and the push stays rewound: the edit is
// made again on the branch as it is.
func TestGitSectionEditRewoundBranch(t *testing.T) {
	f := newSectionFixture(t)
	f.foreignCommit("docs/dropped.md", "# Dropped\n")
	f.beforePush(`[ -e "$PUSH_FIXTURE/rewound" ] || { touch "$PUSH_FIXTURE/rewound"; git --git-dir="$PUSH_FIXTURE/remote.git" update-ref refs/heads/main main~1; }`)
	failed, text := f.insert(insertArgs("before", logs, alerts))
	requireWritten(t, failed, text, "inserted")
	f.requireFile(sectionDoc, docWithAlerts)
	if _, ok := f.remoteFile("docs/dropped.md"); ok || f.commits() != "2" {
		t.Fatal("a removed commit came back")
	}
}
