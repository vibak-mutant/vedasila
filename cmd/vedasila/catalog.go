package main

import (
	"context"
	"log/slog"

	"github.com/vibak-mutant/vedasila/internal/catalog"
	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/indexer"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
	"github.com/vibak-mutant/vedasila/internal/webui"
)

// newCatalog builds the catalog of the installation. Without personal keys
// nobody can be told to be an editor, so nobody adds a workspace.
func newCatalog(cfg config.Config, content store.CatalogStore, keys *personalkey.Service) *catalog.Service {
	options := catalog.Options{
		Store: content, Static: cfg.Repos,
		ReservedNames: webui.DefaultWorkspaceNames(),
	}
	if keys != nil {
		options.Editors = keys
	}
	return catalog.New(options)
}

// connectCatalog lets the indexer and the catalog tell each other what is new.
// It runs before the polling starts.
func connectCatalog(service *catalog.Service, idx *indexer.Indexer) {
	idx.PollObserver = service.Observe
	idx.ConfirmCatalog = service.Confirm
	idx.RefreshSources = func(ctx context.Context) {
		if err := service.Refresh(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("catalog not read, the known workspaces stay")
		}
	}
	service.Bind(idx.SyncCatalogSources)
}
