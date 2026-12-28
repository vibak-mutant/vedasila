package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/vibak-mutant/vedasila/internal/config"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// initializeInstructions returns what the server tells a client which connects.
func initializeInstructions(t *testing.T, url string, caller editCaller) string {
	t.Helper()
	const body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(caller.header, caller.value)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var answer struct {
		Result struct{ Instructions string }
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("initialize: status %d", res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if strings.TrimSpace(answer.Result.Instructions) == "" {
		t.Fatal("initialize: no instructions")
	}
	return answer.Result.Instructions
}

// The instructions name no tool which tools/list keeps from the same caller.
// Those of the shared key and access tokens follow the global switch alone.
func TestMCPPersonalInstructions(t *testing.T) {
	all := sortedKeyTools(keySearchTools, keyReadTools, keyEditTools, keyMaintenanceTools)
	withoutEditors := map[string]string{}
	for _, writes := range []bool{false, true} {
		for _, editors := range [][]string{nil, {oidctest.Subject}} {
			t.Run(fmt.Sprintf("global writes %v, %d editors", writes, len(editors)), func(t *testing.T) {
				f := newPersonalEditFixture(t)
				// Issued before anybody could edit.
				earlier, _ := f.issue(f.service(), personalkey.DefaultScopes()...)
				url := f.serve(config.Config{EnableWrites: writes, EnableMaintenance: true, PersonalKeyEditors: editors})

				callers := map[string]editCaller{"earlier key": earlier}
				scopes := [][]personalkey.Scope{{personalkey.ScopeSearch}, {personalkey.ScopeRead}}
				if len(editors) > 0 {
					scopes = append(scopes, []personalkey.Scope{personalkey.ScopeEdit},
						[]personalkey.Scope{personalkey.ScopeSearch, personalkey.ScopeEdit},
						[]personalkey.Scope{personalkey.ScopeRead, personalkey.ScopeEdit}, personalkey.Scopes())
				}
				for _, set := range scopes {
					callers[fmt.Sprintf("key with %v", set)], _ = f.issue(f.service(editors...), set...)
				}
				for name, caller := range callers {
					instructions, listed := initializeInstructions(t, url, caller), f.list(url, caller)
					for _, tool := range all {
						if !slices.Contains(listed, tool) && strings.Contains(instructions, tool) {
							t.Errorf("%s: the instructions name %s, which is not listed", name, tool)
						}
					}
				}

				for name, caller := range map[string]editCaller{
					"shared key":   {header: "X-Api-Key", value: editSharedKey},
					"access token": {header: "Authorization", value: "Bearer " + f.provider.AccessToken("")},
				} {
					instructions := initializeInstructions(t, url, caller)
					explained := slices.ContainsFunc(keyEditTools, func(tool string) bool { return strings.Contains(instructions, tool) })
					if explained != writes {
						t.Errorf("%s: the instructions name write tools: %v, want %v", name, explained, writes)
					}
					// The first pass of each switch position has no editors.
					position := fmt.Sprintf("%s, writes %v", name, writes)
					if before, ok := withoutEditors[position]; !ok {
						withoutEditors[position] = instructions
					} else if instructions != before {
						t.Errorf("%s: the list of editors changes the instructions", name)
					}
				}
			})
		}
	}
}
