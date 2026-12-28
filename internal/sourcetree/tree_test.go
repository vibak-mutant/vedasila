package sourcetree

import (
	"slices"
	"testing"
)

// An exclusion hides private files, so every accepted form must hide the whole
// directory and nothing beside it, and an unsupported one must not pass.
func TestNormalizeExclusions(t *testing.T) {
	for _, suffix := range []string{"", "/", "/*", "/**"} {
		dirs := []string{"docs/private" + suffix}
		got, err := NormalizeExclusions(dirs)
		if err != nil || !slices.Equal(got, []string{"docs/private"}) {
			t.Errorf("suffix %q: %q, %v", suffix, got, err)
			continue
		}
		if dirs[0] != "docs/private"+suffix {
			t.Errorf("suffix %q: input changed to %q", suffix, dirs[0])
		}
		for path, excluded := range map[string]bool{
			"docs/private":          true,
			"docs/private/a.md":     true,
			"docs/private/sub/a.md": true,
			"docs/private-b/a.md":   false,
			"docs/private.md":       false,
			"other/docs/private/a":  false,
		} {
			if IsExcluded(path, got) != excluded {
				t.Errorf("suffix %q: IsExcluded(%q) = %v", suffix, path, !excluded)
			}
		}
	}
	for _, bad := range []string{"", "/", ".", "../foo", "/docs", "docs//x", "./docs", "docs/*.md", "docs/private?", "**/secrets", " docs", `docs\private`} {
		if got, err := NormalizeExclusions([]string{bad}); err == nil {
			t.Errorf("accepted invalid exclude %q as %q", bad, got)
		}
	}
}
