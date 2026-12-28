package sourcetree

import "testing"

func TestNormalizeRoot(t *testing.T) {
	for in, want := range map[string]string{"": "", ".": "", "clients/beta": "clients/beta", "clients/beta/": "clients/beta"} {
		if got, err := NormalizeRoot(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"/", "./", "..", "../beta", "/clients", "clients//beta", "clients/../beta", "clients//", " beta",
		`clients\beta`, "beta\x00", "beta\n", ".git", "beta/.Git/hooks"} {
		if got, err := NormalizeRoot(bad); err == nil {
			t.Errorf("accepted %q as %q", bad, got)
		}
	}
}

func TestWithinComparesSegments(t *testing.T) {
	for _, tc := range []struct {
		path, root string
		want       bool
	}{
		{"anything", "", true}, {"clients/beta", "clients/beta", true}, {"clients/beta/docs/a.md", "clients/beta", true},
		{"clients/beta-2/a.md", "clients/beta", false}, {"clients", "clients/beta", false}, {"other/clients/beta/a.md", "clients/beta", false},
	} {
		if got := Within(tc.path, tc.root); got != tc.want {
			t.Errorf("Within(%q, %q) = %v", tc.path, tc.root, got)
		}
	}
}
