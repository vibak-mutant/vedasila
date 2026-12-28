package indexer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/store"
)

const sharedPage = "kubernetes/index.md"

func clientRepo(client string) RepoConfig {
	return RepoConfig{Name: client + "-kb", URL: "ssh://git@fixture.example/clients.git", Branch: "main", RemoteID: "clients",
		ClientRoot: "clients/" + client, Path: "clients/" + client + "/docs", Extensions: []string{".md"},
		WorkspaceID: client, WorkspaceName: client}
}

// newSharedFixture serves one repository which holds the clients beta and gamma
// with documents of the same names.
func newSharedFixture(t *testing.T) (*gitFixture, *Indexer, RepoConfig, RepoConfig) {
	t.Helper()
	g := newGitFixture(t)
	g.git("config", "receive.denyCurrentBranch", "ignore")
	g.write("mkdocs.yml", "site_name: shared\n")
	g.write("clients/gamma/mkdocs.yml", "site_name: gamma\n")
	for _, client := range []string{"beta", "gamma"} {
		g.write("clients/"+client+"/docs/"+sharedPage, "# Kubernetes\n\nCluster of "+client+".\n")
		g.write("clients/"+client+"/docs/logo.png", client)
		g.write("clients/"+client+"/README.md", "# "+client+"\n")
	}
	if err := os.Symlink("../../gamma/docs/"+sharedPage, filepath.Join(g.work, "clients/beta/docs/linked.md")); err != nil {
		t.Fatal(err)
	}
	g.git("add", "-A")
	g.git("commit", "-qm", "clients")
	beta, gamma := clientRepo("beta"), clientRepo("gamma")
	for _, r := range []RepoConfig{beta, gamma} {
		if err := r.ValidateGit(); err != nil {
			t.Fatal(err)
		}
	}
	return g, newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, beta, gamma), beta, gamma
}

func (g *gitFixture) file(name string) string { return g.git("show", "main:"+name) }

// changed lists the files which differ between a commit and the branch.
func (g *gitFixture) changed(since string) []string {
	return strings.Fields(g.git("diff", "--name-only", since, "main"))
}

func TestClientBoundary(t *testing.T) {
	_, idx, beta, gamma := newSharedFixture(t)
	const foreign = "clients/gamma/docs/" + sharedPage
	for _, name := range []string{foreign, "clients/gamma/README.md", "mkdocs.yml", "clients/beta-2/a.md", "clients/beta/../gamma/docs/" + sharedPage} {
		if full, err := beta.ResolvePath(name, true); err == nil {
			t.Errorf("root path %q resolved to %q", name, full)
		}
		if doc, err := idx.ReadDocument(t.Context(), beta.Name, name, ""); err == nil {
			t.Errorf("read %q: %q", name, doc.Content)
		}
	}
	for _, name := range []string{"../../gamma/docs/" + sharedPage, "x/../../../gamma/docs/" + sharedPage, "/" + foreign} {
		if full, err := beta.ResolvePath(name, false); err == nil {
			t.Errorf("relative path %q resolved to %q", name, full)
		}
	}
	if full, err := beta.ResolvePath("clients/beta/README.md", true); err != nil || full != "clients/beta/README.md" {
		t.Errorf("own file: %q %v", full, err)
	}
	if _, err := idx.ReadDocument(t.Context(), beta.Name, "clients/beta/docs/linked.md", ""); err == nil {
		t.Error("a symbolic link led to another client")
	}
	if _, _, err := idx.AssetSize(t.Context(), beta.Name, "clients/gamma/docs/logo.png"); !errors.Is(err, ErrDocumentNotFound) {
		t.Errorf("picture of another client: %v", err)
	}
	if _, size, err := idx.AssetSize(t.Context(), beta.Name, "clients/beta/docs/logo.png"); err != nil || size != 4 {
		t.Errorf("own picture: %d %v", size, err)
	}
	for _, r := range []RepoConfig{beta, gamma} {
		doc, err := idx.ReadDocument(t.Context(), r.Name, r.Path+"/"+sharedPage, "")
		if err != nil || !strings.Contains(string(doc.Content), "Cluster of "+r.WorkspaceID) {
			t.Errorf("%s: %q %v", r.Name, doc.Content, err)
		}
		files, err := idx.BrowseFiles(t.Context(), r.Name)
		if err != nil || len(files) != 1 || files[0].Path != r.Path+"/"+sharedPage {
			t.Errorf("%s: listed %+v %v", r.Name, files, err)
		}
	}
}

func TestMkDocsFileStaysWithinTheClient(t *testing.T) {
	g, idx, beta, gamma := newSharedFixture(t)
	if file, err := idx.MkDocsFile(t.Context(), beta.Name); !errors.Is(err, ErrDocumentNotFound) {
		t.Errorf("beta has no menu of its own, got %+v %v", file, err)
	}
	if file, err := idx.MkDocsFile(t.Context(), gamma.Name); err != nil || file.Path != "clients/gamma/mkdocs.yml" {
		t.Errorf("gamma: %+v %v", file, err)
	}
	g.commit("clients/beta/mkdocs.yaml", "site_name: beta\n")
	mustIndex(t, idx, beta)
	if file, err := idx.MkDocsFile(t.Context(), beta.Name); err != nil || file.Path != "clients/beta/mkdocs.yaml" {
		t.Errorf("beta: %+v %v", file, err)
	}
}

// A commit of one client neither makes a document of the other stale nor
// touches its files.
func TestWritesToTwoClientsOfOneRepository(t *testing.T) {
	g, idx, beta, gamma := newSharedFixture(t)
	start := g.git("rev-parse", "main")
	betaPage, gammaPage := beta.Path+"/"+sharedPage, gamma.Path+"/"+sharedPage
	seen, err := idx.ReadDocument(t.Context(), beta.Name, betaPage, "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := idx.ReadDocument(t.Context(), gamma.Name, gammaPage, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.WriteGit(t.Context(), gamma, GitChange{Op: GitUpdate, Path: gammaPage, Content: "# Gamma\n", Revision: other.Revision, Message: "gamma"}); err != nil {
		t.Fatal(err)
	}
	if got := g.changed(start); !slices.Equal(got, []string{gammaPage}) {
		t.Fatalf("gamma changed %v", got)
	}
	middle := g.git("rev-parse", "main")
	if _, err := idx.WriteGit(t.Context(), beta, GitChange{Op: GitUpdate, Path: betaPage, Content: "# Beta\n", Revision: seen.Revision, Message: "beta"}); err != nil {
		t.Fatalf("the commit of gamma made the document of beta stale: %v", err)
	}
	if got := g.changed(middle); !slices.Equal(got, []string{betaPage}) {
		t.Fatalf("beta changed %v", got)
	}
	// Neither client writes into the directory of the other or beside its documents.
	tip := g.git("rev-parse", "main")
	for _, name := range []string{gamma.Path + "/new.md", "clients/beta/new.md", "new.md", beta.Path + "/../../gamma/docs/new.md"} {
		if _, err := idx.WriteGit(t.Context(), beta, GitChange{Op: GitCreate, Path: name, Content: "# New\n", Message: "new"}); WriteOutcome(err) != outcomeRefused {
			t.Errorf("create %s: %v", name, err)
		}
	}
	if g.git("rev-parse", "main") != tip {
		t.Fatal("a refused write reached the branch")
	}
	mustIndex(t, idx, beta)
	mustIndex(t, idx, gamma)
	for repo, want := range map[string]map[string]string{beta.Name: {betaPage: blobOf("# Beta\n")}, gamma.Name: {gammaPage: blobOf("# Gamma\n")}} {
		tracking, err := idx.store.GetTracking(t.Context(), repo)
		if err != nil || len(tracking) != 1 {
			t.Fatalf("%s: %v %v", repo, tracking, err)
		}
		for name, id := range want {
			if tracking[name] != id {
				t.Errorf("%s: %s is %s, want %s", repo, name, tracking[name], id)
			}
		}
	}
}

// Two replicas with caches of their own write to both clients at the same time,
// and then to one document. Nothing is lost and nothing is written twice.
func TestReplicasWriteToSharedBranch(t *testing.T) {
	g, _, beta, gamma := newSharedFixture(t)
	type replica struct {
		idx         *Indexer
		beta, gamma RepoConfig
	}
	replicas := make([]replica, 2)
	for i := range replicas {
		b, c := beta, gamma
		// Other spellings give each replica its own clones and write queue.
		b.URL += strings.Repeat("/", i)
		c.URL = b.URL
		b.RemoteID = fmt.Sprintf("replica-%d", i)
		c.RemoteID = b.RemoteID
		replicas[i] = replica{newTestIndexer(store.NewMemoryStore(), nil, &fakeEmbedder{}, b, c), b, c}
	}
	before := g.git("rev-list", "--count", "main")
	start := g.git("rev-parse", "main")
	const each = 3
	var wg sync.WaitGroup
	var expected []string
	for i, replica := range replicas {
		for _, r := range []RepoConfig{replica.beta, replica.gamma} {
			for n := range each {
				expected = append(expected, fmt.Sprintf("%s/new-%d-%d.md", r.Path, i, n))
			}
			wg.Go(func() {
				for n := range each {
					name := fmt.Sprintf("%s/new-%d-%d.md", r.Path, i, n)
					if _, err := replica.idx.WriteGit(t.Context(), r, GitChange{Op: GitCreate, Path: name, Content: "# " + name + "\n", Message: name}); err != nil {
						t.Errorf("%s: %v", name, err)
					}
				}
			})
		}
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	slices.Sort(expected)
	if got := g.changed(start); !slices.Equal(got, expected) {
		t.Fatalf("changed %v, want %v", got, expected)
	}
	if got := g.git("rev-list", "--count", start+"..main"); got != fmt.Sprint(len(expected)) {
		t.Fatalf("%s commits after %s, want %d", got, before, len(expected))
	}

	page := beta.Path + "/" + sharedPage
	for i, replica := range replicas {
		wg.Go(func() {
			for n := range each {
				line := fmt.Sprintf("Line %d-%d.\n", i, n)
				change := GitChange{Op: GitInsert, Path: page, Message: line, Edit: func(current string) (string, error) { return current + line, nil }}
				_, err := replica.idx.WriteGit(t.Context(), replica.beta, change)
				// A refusal for contention promises that nothing was written.
				for WriteOutcome(err) == outcomeConflict {
					_, err = replica.idx.WriteGit(t.Context(), replica.beta, change)
				}
				if err != nil {
					t.Errorf("%s: %v", line, err)
				}
			}
		})
	}
	wg.Wait()
	content := g.file(page)
	for i := range replicas {
		for n := range each {
			if line := fmt.Sprintf("Line %d-%d.", i, n); strings.Count(content, line) != 1 {
				t.Errorf("%q occurs %d times", line, strings.Count(content, line))
			}
		}
	}
	// Two replacements of one revision: exactly one wins.
	revision := g.git("rev-parse", "main:"+page)
	results := make([]error, len(replicas))
	for i, replica := range replicas {
		wg.Go(func() {
			_, results[i] = replica.idx.WriteGit(t.Context(), replica.beta,
				GitChange{Op: GitUpdate, Path: page, Content: fmt.Sprintf("# Replica %d\n", i), Revision: revision, Message: "replace"})
		})
	}
	wg.Wait()
	outcomes := []string{WriteOutcome(results[0]), WriteOutcome(results[1])}
	slices.Sort(outcomes)
	if !slices.Equal(outcomes, []string{outcomeConflict, outcomeOK}) {
		t.Fatalf("replacing one revision twice: %v", results)
	}
}

// Changes of other files do not use up the attempts of a write.
func TestWriteOutlastsOtherClients(t *testing.T) {
	g, idx, beta, _ := newSharedFixture(t)
	count := filepath.Join(t.TempDir(), "count")
	// Move the branch by a file of gamma while the server handles each of the
	// first pushes, as another replica would.
	g.hook("pre-receive", `unset GIT_QUARANTINE_PATH GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
n=$(cat "`+count+`" 2>/dev/null || echo 0)
[ "$n" -lt 5 ] || exit 0
echo $((n+1)) >"`+count+`"
blob=$(echo "race $n" | git hash-object -w --stdin)
export GIT_INDEX_FILE="`+count+`.index"
git read-tree main && git update-index --add --cacheinfo "100644,$blob,clients/gamma/docs/race-$n.md" &&
commit=$(git commit-tree "$(git write-tree)" -p main -m "race $n") && git update-ref refs/heads/main "$commit"
`)
	name := beta.Path + "/new.md"
	if _, err := idx.WriteGit(t.Context(), beta, GitChange{Op: GitCreate, Path: name, Content: "# New\n", Message: "new"}); err != nil {
		t.Fatal(err)
	}
	if g.file(name) != "# New" {
		t.Fatal("not written")
	}
	for n := range 5 {
		if got := g.file(fmt.Sprintf("clients/gamma/docs/race-%d.md", n)); got != fmt.Sprintf("race %d", n) {
			t.Fatalf("lost commit %d: %q", n, got)
		}
	}
}

func TestSameGit(t *testing.T) {
	git := func(url, id string) RepoConfig { return RepoConfig{URL: url, RemoteID: id} }
	base := git("https://git.example.org/team/kb.git", "")
	for _, same := range []RepoConfig{git("https://GIT.example.org:443/team/kb", ""), git("ssh://git@git.example.org:22/team/kb.git/", ""),
		git("ssh://git@git.example.org:2222/Team/KB.git", ""), git("https://git.example.org/team/kb.git", "kb")} {
		if !base.SameGit(same) || !same.SameGit(base) {
			t.Errorf("not recognized: %+v", same)
		}
	}
	for _, other := range []RepoConfig{git("https://git.example.org/team/kb2.git", ""), git("https://other.example.org/team/kb.git", ""),
		{SourceType: "atlas_api", URL: base.URL}} {
		if base.SameGit(other) {
			t.Errorf("mistaken for the same: %+v", other)
		}
	}
	if !git("https://a.example.org/x", "kb").SameGit(git("https://b.example.org/y", "kb")) || git(base.URL, "one").SameGit(git(base.URL, "two")) {
		t.Error("stable IDs do not decide")
	}
}
