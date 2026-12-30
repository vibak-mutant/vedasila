package personalkey

import (
	"crypto/sha256"
	"slices"
	"strings"
	"testing"
)

func TestTokenFormat(t *testing.T) {
	token, id, digest := newToken()
	other, otherID, _ := newToken()
	if got, ok := parse(token); !ok || got != id || digest != sha256.Sum256([]byte(token)) || token == other || id == otherID {
		t.Fatalf("id %q %v", got, ok)
	}
	if len(token) != len(Prefix)+16+1+64 {
		t.Errorf("length %d", len(token))
	}
	secret := token[len(token)-secretLength:]
	for name, bad := range map[string]string{
		"empty": "", "prefix": Prefix, "no secret": Prefix + id, "short": token[:len(token)-1], "long": token + "0",
		"upper case": Prefix + strings.ToUpper("abcdefabcdefabcd") + "_" + secret, "separator": Prefix + id + "-" + secret,
		"another prefix": "other_pat_" + id + "_" + secret, "space": " " + token, "list": token + ", " + token,
		"not hexadecimal": Prefix + id + "_" + strings.Repeat("g", 64),
	} {
		if _, ok := parse(bad); ok {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestClaimed(t *testing.T) {
	const key, inside = Prefix + "fixture", "synthetic-" + Prefix + "fixture"
	for name, tc := range map[string]struct {
		values []string
		want   bool
	}{
		"nothing": {nil, false}, "empty": {[]string{""}, false}, "another key": {[]string{"synthetic"}, false},
		"inside": {[]string{inside}, false}, "inside each": {[]string{inside + ", " + inside, inside}, false},
		"at the start": {[]string{key}, true}, "prefix alone": {[]string{Prefix}, true}, "padded": {[]string{" \t" + key}, true},
		"second value": {[]string{inside, key}, true}, "after a comma": {[]string{inside + "," + key}, true},
		"after a comma and a space": {[]string{inside + ", " + key}, true}, "after a space": {[]string{inside + " " + key}, true},
	} {
		if Claimed(tc.values...) != tc.want {
			t.Errorf("%s: want %v", name, tc.want)
		}
	}
}

func TestScopesOpenNamedToolsOnly(t *testing.T) {
	search := []string{"search_documents", "search_all", "search_archive", "search_research", "search_headings"}
	read := []string{"get_document", "get_toc", "read_section", "browse_documents", "list_documents", "list_workspaces", "regex_scan"}
	documents := []string{"create_document", "update_document", "delete_document", "patch_section", "insert_section"}
	catalog := []string{"create_workspace", "delete_workspace"}
	edit := slices.Concat(documents, catalog)
	never := []string{"index_documents", "clear_index", "a_new_tool", "Create_document", "create_document ", ""}
	for name, tc := range map[string]struct {
		scopes []Scope
		want   []string
	}{
		"none": {nil, nil}, "search": {[]Scope{ScopeSearch}, search}, "read": {[]Scope{ScopeRead}, read}, "edit": {[]Scope{ScopeEdit}, edit},
		"search and read":  {[]Scope{ScopeSearch, ScopeRead}, slices.Concat(search, read)},
		"search and edit":  {[]Scope{ScopeSearch, ScopeEdit}, slices.Concat(search, edit)},
		"read and edit":    {[]Scope{ScopeRead, ScopeEdit}, slices.Concat(read, edit)},
		"default":          {DefaultScopes(), slices.Concat(search, read)},
		"all":              {Scopes(), slices.Concat(search, read, edit)},
		"workspace create": {[]Scope{ScopeCreateWorkspace}, catalog[:1]},
		"workspace delete": {[]Scope{ScopeDeleteWorkspace}, catalog[1:]},
		"unknown":          {[]Scope{"write", "Edit", "maintenance", ""}, nil},
	} {
		p := &Principal{Scopes: tc.scopes}
		for _, tool := range slices.Concat(search, read, edit, never) {
			if got, want := p.Allows(tool), slices.Contains(tc.want, tool); got != want {
				t.Errorf("%s: %q allowed %v", name, tool, got)
			}
		}
	}
	if len(tools) != len(search)+len(read)+len(edit) {
		t.Errorf("%d tools", len(tools))
	}
}

func TestScopeLists(t *testing.T) {
	if got := Scopes(); !slices.Equal(got, []Scope{"search", "read", "edit"}) {
		t.Errorf("all: %v", got)
	}
	if got := DefaultScopes(); !slices.Equal(got, []Scope{"search", "read"}) {
		t.Errorf("default: %v", got)
	}
	// A caller which changes its list does not change the next one.
	Scopes()[0], DefaultScopes()[0] = ScopeEdit, ScopeEdit
	if Scopes()[0] != ScopeSearch || DefaultScopes()[0] != ScopeSearch {
		t.Error("the lists are shared")
	}
}

func TestRequestBounds(t *testing.T) {
	good := Request{Name: "Ноутбук", Days: 30, Scopes: Scopes(), RequestID: "form"}
	if !good.Valid() {
		t.Fatal("refused")
	}
	for name, change := range map[string]func(*Request){
		"no name": func(r *Request) { r.Name = "" }, "padded": func(r *Request) { r.Name = " a" },
		"two lines": func(r *Request) { r.Name = "a\nb" }, "invisible": func(r *Request) { r.Name = "a\u202eb" },
		"long name": func(r *Request) { r.Name = strings.Repeat("я", MaxNameRunes+1) }, "not UTF-8": func(r *Request) { r.Name = "\xff" },
		"past": func(r *Request) { r.Days = -1 }, "too long": func(r *Request) { r.Days = MaxDays + 1 },
		"no scope": func(r *Request) { r.Scopes = nil }, "unknown scope": func(r *Request) { r.Scopes = []Scope{"write"} },
		"retired scope": func(r *Request) { r.Scopes = []Scope{ScopeCreateWorkspace} },
		"twice":         func(r *Request) { r.Scopes = []Scope{ScopeRead, ScopeRead} }, "no form": func(r *Request) { r.RequestID = "" },
	} {
		r := good
		change(&r)
		if r.Valid() {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, edge := range []Request{{Name: strings.Repeat("я", MaxNameRunes), Days: 1, Scopes: []Scope{ScopeRead}, RequestID: "f"}, {Name: "a", Days: MaxDays, Scopes: Scopes(), RequestID: "f"}} {
		if !edge.Valid() {
			t.Errorf("refused %v", edge)
		}
	}
}

func TestValidSubject(t *testing.T) {
	for subject, want := range map[string]bool{
		"0b3c9b7e-4f0e-4a55-9a53-3b2f7c1d2e00": true, "f:0b3c:ada": true, "a/b": true, strings.Repeat("a", 255): true,
		"": false, ".": false, "..": false, "a b": false, "a\n": false, "я": false, strings.Repeat("a", 256): false,
	} {
		if ValidSubject(subject) != want {
			t.Errorf("%q: want %v", subject, want)
		}
	}
}
