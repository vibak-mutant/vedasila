package catalog

import (
	"testing"

	"github.com/vibak-mutant/vedasila/internal/indexer"
)

// An address of the form has one syntax, also when a configured source has it,
// and a configured source is served whatever the spelling of its address.
func TestConfiguredAddressHasNoSyntaxOfItsOwn(t *testing.T) {
	for _, address := range []string{
		"https://git.example.org/docs%20old/handbook.git",
		"https://git.example.org/docs/../handbook.git",
		"HTTPS://git.example.org/docs/handbook.git",
		"https://git.example.org:0443/docs/handbook.git",
	} {
		configured := gitSource("knowledge-base", "docs")
		configured.URL = address
		w := newWorld(t, implicitSources(configured))
		s := w.start()
		if got := s.Sources(); len(got) != 1 || got[0].URL != address {
			t.Errorf("%s: the configured source is not served: %v", address, got)
		}
		r := request("one", "Added", "added")
		r.URL = address
		_, err := s.Create(t.Context(), editor, r)
		refused(t, err, FieldURL, CodeAddress)
		if w.probed.Load() != 0 {
			t.Errorf("%s: the repository was asked", address)
		}
	}
	if _, ok := repository([]indexer.RepoConfig{gitSource("knowledge-base", "docs")}, sharedURL); !ok {
		t.Error("the plain address of a configured source is refused")
	}
}
