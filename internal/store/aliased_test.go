package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// A method which names a source and is not repeated by Aliased would reach the
// rows of another source of the same name.
func TestAliasedRepeatsEveryMethodOfASource(t *testing.T) {
	// These name no source.
	free := []string{"PinEmbeddingModel", "GetCachedEmbeddings", "PutCachedEmbeddings", "GCCacheExpired",
		"CacheStats", "Clear", "ClearState", "MarkRebuilt", "Len", "HasSearchableRows", "TruncateHeadings"}
	methods := map[string][]string{}
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".go") || strings.HasSuffix(file.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range parsed.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok || f.Recv == nil || !f.Name.IsExported() {
				continue
			}
			if star, ok := f.Recv.List[0].Type.(*ast.StarExpr); ok {
				receiver := star.X.(*ast.Ident).Name
				methods[receiver] = append(methods[receiver], f.Name.Name)
			}
		}
	}
	if len(methods["PgvectorStore"]) < 40 {
		t.Fatalf("found %v", methods["PgvectorStore"])
	}
	for _, name := range methods["PgvectorStore"] {
		if !slices.Contains(free, name) && !slices.Contains(methods["Aliased"], name) {
			t.Errorf("Aliased does not repeat %s", name)
		}
	}
}

func TestAliasExchangesNameAndKey(t *testing.T) {
	a := NewAliased(nil)
	if a.swap("handbook") != "handbook" {
		t.Error("changed without aliases")
	}
	a.SetAliases([]string{"handbook"})
	key := a.swap("handbook")
	if key == "handbook" || a.swap(key) != "handbook" || a.swap("other") != "other" || a.swap("") != "" {
		t.Errorf("key %q", key)
	}
	// No two names share a key, as no source may have the name of a key.
	seen := map[string]bool{}
	for _, name := range []string{"handbook", "other", "configured:handbook", "\x1fhandbook", ""} {
		if strings.HasPrefix(name, ReservedNamePrefix) || seen[a.swap(name)] || a.swap(a.swap(name)) != name {
			t.Errorf("name %q has key %q", name, a.swap(name))
		}
		seen[a.swap(name)] = true
	}
	f := a.filter(SearchFilter{Repos: []string{"handbook", "other"}, Prefixes: map[string]string{"handbook": "docs"},
		Versions: SearchVersions{"handbook": {"a.md": "1"}}})
	if !slices.Equal(f.Repos, []string{key, "other"}) || f.Prefixes[key] != "docs" || !f.Versions.Allows(key, "a.md", "1") ||
		f.Roots != nil || f.Exclude != nil {
		t.Errorf("filter %+v", f)
	}
}
