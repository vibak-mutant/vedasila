package main

import (
	"net/http"
	"slices"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// A key with edit covers a client which is added after the key was issued and
// used. A key without it changes no client, and neither does a revoked one.
func TestWorkspacePersonalKeyLifecycle(t *testing.T) {
	f := newPersonalEditFixture(t)
	cfg := config.Config{PersonalKeyEditors: []string{oidctest.Subject}}
	keys := f.service(cfg.PersonalKeyEditors...)
	editor, editorID := f.issue(keys, personalkey.ScopeEdit)
	reader, _ := f.issue(keys, personalkey.DefaultScopes()...)

	// start serves the named sources, as a restart with this configuration would.
	start := func(names ...string) string {
		t.Helper()
		repos := slices.DeleteFunc(workspaceRepos(), func(repo indexer.RepoConfig) bool { return !slices.Contains(names, repo.Name) })
		if len(repos) != len(names) {
			t.Fatalf("%d sources for %v", len(repos), names)
		}
		f.useSources(repos)
		return f.serve(cfg)
	}
	addClient := func(name string) {
		t.Helper()
		for _, repo := range workspaceRepos() {
			if repo.Name == name {
				f.foreignCommit(repo.Path+"/"+clusterFile, clusterDoc(name))
			}
		}
	}
	// edit makes the same call with both keys: only the scope can decide.
	edit := func(url, name string) {
		t.Helper()
		args := merged(writeCalls(name)["update_document"], map[string]any{"repo": name})
		before := f.head()
		if answer := f.call(url, reader, "update_document", args); !answer.refused() || f.head() != before {
			t.Fatalf("%s: a key without edit is not refused: status %d", name, answer.status)
		}
		if answer := f.call(url, editor, "update_document", args); !answer.served() {
			t.Fatalf("%s: status %d: %s", name, answer.status, answer.text())
		}
		f.rx.wg.Wait() // let the reindex of this write finish
		source, _ := f.idx.FindRepo(name)
		file := source.Path + "/" + clusterFile
		if changed := f.run(f.remote, "diff", "--name-only", before, "refs/heads/main"); changed != file {
			t.Fatalf("%s changed %q, want %q", name, changed, file)
		}
		f.requireFile(file, "# Changed\n")
	}

	addClient("beta-kb")
	addClient("gamma-kb")
	url := start("beta-kb", "gamma-kb")
	edit(url, "beta-kb")
	edit(url, "gamma-kb")

	clients := []string{"beta-kb", "gamma-kb", "delta-infra"}
	addClient("delta-infra")
	url = start(clients...)
	edit(url, "delta-infra")

	// The new path is free in every client: only the revocation can refuse it.
	if err := keys.Revoke(t.Context(), f.owner, editorID); err != nil {
		t.Fatal(err)
	}
	head, pushes := f.head(), f.pushes()
	for _, name := range clients {
		args := merged(writeCalls(name)["create_document"], map[string]any{"repo": name})
		if answer := f.call(url, editor, "create_document", args); answer.status != http.StatusUnauthorized {
			t.Errorf("%s: a revoked key gets status %d", name, answer.status)
		}
		if answer := f.call(url, reader, "create_document", args); !answer.refused() {
			t.Errorf("%s: a key without edit is not refused: status %d", name, answer.status)
		}
	}
	if f.head() != head || f.pushes() != pushes {
		t.Error("refused calls changed the branch")
	}
}
