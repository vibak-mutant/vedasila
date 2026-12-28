package catalog

import (
	"context"
	"errors"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// However many names are taken, the next free one is found, and it stays the
// same while nothing changes.
func TestSourceNameHasNoCeiling(t *testing.T) {
	// The first 99 names are taken in turn by recorded sources, by configured
	// ones and by what the index still holds.
	var content store.Catalog
	var static []indexer.RepoConfig
	historical := map[string]bool{}
	for n := 1; n < 100; n++ {
		switch name := numbered("ui-handbook", n); n % 3 {
		case 0:
			content.Sources = append(content.Sources, store.CatalogSource{Name: name})
		case 1:
			static = append(static, indexer.RepoConfig{Name: name})
		default:
			historical[name] = true
		}
	}
	used := func(_ context.Context, name string) (bool, error) { return historical[name], nil }
	for range 2 {
		name, err := freeSourceName(t.Context(), content, static, "handbook", used)
		if err != nil || name != "ui-handbook-100" {
			t.Fatalf("got %q %v", name, err)
		}
	}
}

func TestSourceNameSearchEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	asked := 0
	name, err := freeSourceName(ctx, store.Catalog{}, nil, "handbook", func(context.Context, string) (bool, error) {
		if asked++; asked == 250 {
			cancel()
		}
		return true, nil
	})
	if name != "" || !errors.Is(err, context.Canceled) || asked != 250 {
		t.Errorf("got %q %v after %d names", name, err, asked)
	}
}
