package main

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// The catalog of workspaces opens with the scope read and with no other one.
func TestPersonalKeyWorkspaceCatalog(t *testing.T) {
	f := newPersonalEditFixture(t)
	cfg := config.Config{PersonalKeyEditors: []string{oidctest.Subject}}
	keys := f.service(cfg.PersonalKeyEditors...)
	cases := []struct {
		name   string
		scopes []personalkey.Scope
		legacy []string // the tools without workspaces
		opens  bool
	}{
		{"read", []personalkey.Scope{personalkey.ScopeRead}, keyReadTools, true},
		{"default", personalkey.DefaultScopes(), sortedKeyTools(keySearchTools, keyReadTools), true},
		{"search only", []personalkey.Scope{personalkey.ScopeSearch}, keySearchTools, false},
		{"edit only", []personalkey.Scope{personalkey.ScopeEdit}, keyEditTools, false},
		{"search and edit", []personalkey.Scope{personalkey.ScopeSearch, personalkey.ScopeEdit}, sortedKeyTools(keySearchTools, keyEditTools), false},
	}
	legacy := f.serve(cfg)
	f.useSources(workspaceRepos())
	explicit := f.serve(cfg)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caller, _ := f.issue(keys, tc.scopes...)

			if got := f.list(legacy, caller); !slices.Equal(got, tc.legacy) {
				t.Errorf("tools without workspaces: %v, want %v", got, tc.legacy)
			}
			if !f.call(legacy, caller, listWorkspacesTool, nil).refused() {
				t.Error("the catalog is served without workspaces")
			}

			want := tc.legacy
			if tc.opens {
				want = sortedKeyTools(tc.legacy, []string{listWorkspacesTool})
			}
			if got := f.list(explicit, caller); !slices.Equal(got, want) {
				t.Errorf("tools with workspaces: %v, want %v", got, want)
			}
			answer := f.call(explicit, caller, listWorkspacesTool, nil)
			if !tc.opens {
				if !answer.refused() || answer.text() != "this personal key does not permit the tool" {
					t.Errorf("the catalog is not refused: status %d, %q", answer.status, answer.text())
				}
				return
			}
			var listed struct {
				Workspaces []workspaceRef `json:"workspaces"`
			}
			if !answer.served() || json.Unmarshal([]byte(answer.text()), &listed) != nil {
				t.Fatalf("the catalog is not served: status %d, %q", answer.status, answer.text())
			}
			if want := []workspaceRef{{"beta", "Beta"}, {"gamma", "Gamma"}, {"delta", "Delta"}}; !slices.Equal(listed.Workspaces, want) {
				t.Errorf("workspaces %v, want %v", listed.Workspaces, want)
			}
		})
	}
}
