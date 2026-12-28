package indexer

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// allocated returns the bytes which work allocates.
func allocated(work func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	work()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func numbered(format string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, format, i)
	}
	return b.String()
}

// aliasBomb stands for ten million values.
func aliasBomb() string {
	var b strings.Builder
	b.WriteString("l0: &l0 [a, a, a, a, a, a, a, a, a, a]\n")
	for i := 1; i < 7; i++ {
		alias := fmt.Sprintf("*l%d", i-1)
		fmt.Fprintf(&b, "l%d: &l%d [%s%s]\n", i, i, strings.Repeat(alias+", ", 9), alias)
	}
	return b.String()
}

// A manifest built to multiply itself takes little more memory than its size:
// it is indexed as it is, at most with a short description.
func TestHostileYAMLTakesNoMemory(t *testing.T) {
	const release = "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: a}\n"
	const config = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n"
	directive := "%TAG !a! " + strings.Repeat("t", 16<<10) + "\n---\n" + config + "x:\n" + strings.Repeat("- !a!b\n", 2000)
	nestedName := strings.Repeat("{name: ", 200) + strings.Repeat("a", 200_000) + strings.Repeat("}", 200)
	// A key in the form "? key" has no limit of length.
	longKey := release + "spec:\n  values:\n    ? " + strings.Repeat("k", 16<<10) + "\n    :"
	// The description is at most this long: a value of the document once, or the
	// bounded paths of a few values.
	const short = 16 << 10
	for name, c := range map[string]struct {
		content     string
		description int // zero: none
	}{
		// Line breaks which the split into documents does not see.
		"tag directive":             {strings.ReplaceAll(directive, "\n", "\r"), 0},
		"alias bomb":                {config + aliasBomb(), 0},
		"anchor holds itself":       {config + "x: &x [*x]\n", 0},
		"anchor holds itself twice": {config + "x: &x {a: *x, b: *x}\n", 0},
		"long key of values":        {longKey + "\n" + numbered("      a%d: 1\n", 5000), short},
		"long key of nothing":       {longKey + "\n      z: 1\n" + numbered("      a%d: {}\n", 5000), short},
		"long key of a list":        {longKey + " [" + strings.Repeat("1,", 5000) + "1]\n", short},
		"nested names":              {release + "spec:\n  values: " + nestedName + "\n", 256 << 10},
		"too large":                 {config + "x: [" + strings.Repeat("a,", 1<<19) + "a]\n", 0},
	} {
		var result string
		used := allocated(func() { result = preprocessYAML("a.yaml", c.content) })
		if used > 16<<20 {
			t.Errorf("%s: %d MiB allocated for %d KiB", name, used>>20, len(c.content)>>10)
		}
		description := strings.TrimSuffix(result, c.content)
		if (description != "") != (c.description > 0) || !strings.HasSuffix(result, c.content) || len(description) > c.description {
			t.Errorf("%s: description of %d bytes", name, len(description))
		}
	}
}

// Anchors as manifests use them are still followed.
func TestYAMLAliasesAreDescribed(t *testing.T) {
	const content = `apiVersion: apps/v1
kind: Deployment
metadata: {name: catalog, namespace: shop}
x-resources: &resources
  requests: {cpu: 100m, memory: 64Mi}
spec:
  replicas: 2
  template:
    spec:
      containers:
        - {name: api, image: example.org/api, resources: *resources}
        - {name: worker, image: example.org/worker, resources: *resources}
`
	result := preprocessYAML("a.yaml", content)
	if n := strings.Count(result, "requests cpu=100m memory=64Mi."); n != 2 {
		t.Errorf("%d resources in:\n%s", n, result)
	}
}

// The path of a value is bounded, and a name which is no text hides its value.
func TestFlattenMapBounds(t *testing.T) {
	var out []string
	flattenMap("", map[string]interface{}{
		strings.Repeat("ы", maxFlatKey): "1",
		"a":                             map[string]interface{}{"name": []interface{}{"x"}, "value": "hidden"},
	}, &out)
	want := []string{"a.name[0]=x", "a.value=***", strings.Repeat("ы", maxFlatKey/2) + "…=1"}
	if !slices.Equal(out, want) {
		t.Errorf("%q", out)
	}
	out = nil
	flattenMap("", map[string]interface{}{"a": make([]interface{}, 1000)}, &out)
	if len(out) != maxFlatValues+1 {
		t.Errorf("%d values", len(out))
	}
}
