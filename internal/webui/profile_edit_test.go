package webui

import (
	"encoding/xml"
	"errors"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

const keysPath = profilePath + "/keys"

// pageForm is what a browser knows about a form: its hidden values and the
// kinds of access it offers.
type pageForm struct {
	hidden url.Values
	access map[personalkey.Scope]accessBox
}

type accessBox struct{ checked, disabled bool }

// forms returns the forms of a page by the address they are sent to.
func (b *reader) forms(body string) map[string]pageForm {
	b.t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(body))
	decoder.Strict, decoder.AutoClose, decoder.Entity = false, xml.HTMLAutoClose, xml.HTMLEntity
	forms := map[string]pageForm{}
	current := pageForm{url.Values{}, map[personalkey.Scope]accessBox{}}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return forms
		}
		if err != nil {
			b.t.Fatalf("the page cannot be parsed: %s", failure(err))
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		attrs := map[string]string{}
		for _, attr := range start.Attr {
			attrs[attr.Name.Local] = attr.Value
		}
		switch {
		case start.Name.Local == "form":
			current = pageForm{url.Values{}, map[personalkey.Scope]accessBox{}}
			forms[attrs["action"]] = current
		case start.Name.Local == "input" && attrs["type"] == "hidden":
			current.hidden.Add(attrs["name"], attrs["value"])
		case start.Name.Local == "input" && attrs["type"] == "checkbox" && attrs["name"] == "scope":
			_, checked := attrs["checked"]
			_, disabled := attrs["disabled"]
			current.access[personalkey.Scope(attrs["value"])] = accessBox{checked, disabled}
		}
	}
}

// offers checks the choice of access in the form for a new key: every kind is
// there, the given ones are chosen, and only an editor can choose editing.
func (b *reader) offers(body string, editor bool, chosen ...personalkey.Scope) {
	b.t.Helper()
	want := map[personalkey.Scope]accessBox{}
	for _, scope := range personalkey.Scopes() {
		if (scope == personalkey.ScopeCreateWorkspace || scope == personalkey.ScopeDeleteWorkspace) && b.site.handler.Load().manager == nil {
			continue
		}
		want[scope] = accessBox{
			checked:  slices.Contains(chosen, scope),
			disabled: personalkey.RequiresEditor([]personalkey.Scope{scope}) && !editor,
		}
	}
	if got := b.forms(body)[keysPath].access; !maps.Equal(got, want) {
		b.t.Errorf("access offered: %+v, want %+v", got, want)
	}
}

// shownRow is a personal key as the page shows it.
type shownRow struct {
	state           string // with its label for screen readers
	active          bool   // marked as active
	action          string // where the form of the key is sent
	summary, button string // what opens that form and what sends it
}

// accessTexts returns what the form for a new key says about access: the labels
// of its boxes and the text which describes the box for editing.
func (b *reader) accessTexts(body string) (labels map[personalkey.Scope]string, note string) {
	b.t.Helper()
	type element struct{ name, text string }
	decoder := xml.NewDecoder(strings.NewReader(body))
	decoder.Strict, decoder.AutoClose, decoder.Entity = false, xml.HTMLAutoClose, xml.HTMLEntity
	var open []*element
	boxes := map[personalkey.Scope]*element{} // the labels around the boxes
	described, inForm := "", false
	byID := map[string]*element{}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			b.t.Fatalf("the page cannot be parsed: %s", failure(err))
		}
		switch token := token.(type) {
		case xml.StartElement:
			attrs := map[string]string{}
			for _, attr := range token.Attr {
				attrs[attr.Name.Local] = attr.Value
			}
			if token.Name.Local == "form" {
				inForm = attrs["action"] == keysPath
			}
			if inForm && attrs["name"] == "scope" {
				scope := personalkey.Scope(attrs["value"])
				if scope == personalkey.ScopeEdit {
					described = attrs["aria-describedby"]
				}
				for _, parent := range open {
					if parent.name == "label" {
						boxes[scope] = parent
					}
				}
			}
			started := &element{name: token.Name.Local}
			open = append(open, started)
			if id := attrs["id"]; inForm && id != "" {
				byID[id] = started
			}
		case xml.CharData:
			for _, parent := range open {
				parent.text += string(token)
			}
		case xml.EndElement:
			if token.Name.Local == "form" {
				inForm = false
			}
			open = open[:len(open)-1]
		}
	}
	if text := byID[described]; text != nil {
		note = strings.TrimSpace(text.text)
	}
	labels = map[personalkey.Scope]string{}
	for scope, box := range boxes {
		labels[scope] = strings.TrimSpace(box.text)
	}
	return labels, note
}

// profileIn returns the profile in a language.
func (b *reader) profileIn(language string) string {
	b.t.Helper()
	r, err := http.NewRequest(http.MethodGet, b.server.URL+profilePath, nil)
	if err != nil {
		b.t.Fatalf("GET: no request: %s", failure(err))
	}
	r.Header.Set("Accept-Language", language)
	res, err := b.client.Do(r)
	if err != nil {
		b.t.Fatalf("GET: no answer: %s", failure(err))
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK {
		b.t.Fatalf("profile: %s", answered(res, string(body)))
	}
	return string(body)
}

// keyRows returns the keys which the profile shows in a language, by key ID.
func (b *reader) keyRows(language string) map[string]shownRow {
	b.t.Helper()
	decoder := xml.NewDecoder(strings.NewReader(b.profileIn(language)))
	decoder.Strict, decoder.AutoClose, decoder.Entity = false, xml.HTMLAutoClose, xml.HTMLEntity
	rows := map[string]shownRow{}
	var row shownRow
	var label string
	var into *string // the text being read
	depth, listed := 0, false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return rows
		}
		if err != nil {
			b.t.Fatalf("the page cannot be parsed: %s", failure(err))
		}
		switch token := token.(type) {
		case xml.StartElement:
			if into != nil {
				depth++
				continue
			}
			attrs := map[string]string{}
			for _, attr := range token.Attr {
				attrs[attr.Name.Local] = attr.Value
			}
			classes := strings.Fields(attrs["class"])
			if token.Name.Local == "ul" {
				listed = slices.Contains(classes, "keys")
			}
			if !listed {
				continue
			}
			switch token.Name.Local {
			case "li":
				row, label = shownRow{}, ""
			case "span":
				if slices.Contains(classes, "key-state") {
					row.active, into = slices.Contains(classes, "active"), &row.state
				}
			case "code":
				into = &label
			case "form":
				row.action = attrs["action"]
			case "summary":
				into = &row.summary
			case "button":
				into = &row.button
			}
		case xml.CharData:
			if into != nil {
				*into += string(token)
			}
		case xml.EndElement:
			switch {
			case depth > 0:
				depth--
			case into != nil:
				into = nil
			case listed && token.Name.Local == "li":
				rows[strings.TrimSuffix(strings.TrimPrefix(label, personalkey.Prefix), "…")] = row
			case token.Name.Local == "ul":
				listed = false
			}
		}
	}
}

// showsKeys checks in every language which keys the profile calls active and
// which blocked, and that it offers to revoke each of them.
func (b *reader) showsKeys(s *site, active, blocked []string) {
	b.t.Helper()
	for _, language := range interfaceLanguages {
		words := s.handler.Load().dictionaries[language]
		want := map[string]shownRow{}
		for state, ids := range map[string][]string{"key_active": active, "key_edit_blocked": blocked} {
			for _, id := range ids {
				want[id] = shownRow{
					state: words["key_state"] + ": " + words[state], active: state == "key_active",
					action: keysPath + "/" + id + "/revoke", summary: words["key_revoke"], button: words["key_revoke_confirm"],
				}
			}
		}
		if got := b.keyRows(language); !maps.Equal(got, want) {
			b.t.Errorf("%s: keys shown: %+v, want %+v", language, got, want)
		}
	}
}

// choose fills the form for a new key with the given access.
func (b *reader) choose(scopes ...personalkey.Scope) url.Values {
	b.t.Helper()
	form := b.form()
	form.Del("scope")
	for _, scope := range scopes {
		form.Add("scope", string(scope))
	}
	return form
}

// issue makes a key with the given access and returns the answer as well.
func (b *reader) issue(scopes ...personalkey.Scope) (token, id, body string) {
	b.t.Helper()
	res, body := b.create(b.choose(scopes...))
	shown := shownKey.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || shown == nil {
		b.t.Fatalf("issue: %s", answered(res, body))
	}
	return shown[1], shown[2], body
}

func TestProfileOffersEditingToEditorsOnly(t *testing.T) {
	texts := shownTexts{} // of all cases, whose explanations have to differ
	for name, tc := range map[string]struct {
		editors []string
		editor  bool
	}{
		"editor":       {[]string{"someone", oidctest.Subject}, true},
		"other editor": {[]string{"someone"}, false},
		"no editors":   {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := newKeySite(t, tc.editors...)
			b := s.reader().signIn()
			_, body := b.get(profilePath)
			b.offers(body, tc.editor, personalkey.ScopeSearch, personalkey.ScopeRead)

			// The box is named, and the reader learns what it opens or why it
			// cannot be chosen.
			explanation := "key_edit_unavailable"
			if tc.editor {
				explanation = "key_edit_warning"
			}
			for _, language := range interfaceLanguages {
				labels, note := b.accessTexts(b.profileIn(language))
				// Spelled out, so that a mistake in the profile cannot repeat here.
				texts.check(t, s, language, "key_scope_search", labels["search"])
				texts.check(t, s, language, "key_scope_read", labels["read"])
				texts.check(t, s, language, "key_scope_edit", labels["edit"])
				texts.check(t, s, language, explanation, note)
			}
		})
	}
}

func TestProfileIssuesEditingKey(t *testing.T) {
	s, service, _ := newKeySite(t, oidctest.Subject)
	owner := personalkey.Owner{Issuer: s.provider.Issuer, Subject: oidctest.Subject}
	b := s.reader().signIn()

	// A refused form keeps the choice of the reader and makes no key.
	form := b.choose(personalkey.ScopeEdit)
	form.Set("name", "")
	res, body := b.create(form)
	if res.StatusCode != http.StatusBadRequest || shownKey.MatchString(body) {
		t.Errorf("without a name: %s", answered(res, body))
	}
	b.offers(body, true, personalkey.ScopeEdit)
	if keys, err := service.List(t.Context(), owner); err != nil || len(keys) != 0 {
		t.Errorf("without a name: %d keys: %v", len(keys), err)
	}

	editing, _, body := b.issue(personalkey.ScopeEdit)
	// The form for the next key starts anew.
	b.offers(body, true, personalkey.ScopeSearch, personalkey.ScopeRead)
	every, _, _ := b.issue(personalkey.Scopes()...)

	for name, tc := range map[string]struct {
		token  string
		scopes []personalkey.Scope
	}{
		"editing only": {editing, []personalkey.Scope{personalkey.ScopeEdit}},
		"every access": {every, personalkey.Scopes()},
	} {
		principal, err := service.Authenticate(t.Context(), tc.token)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for tool, scope := range map[string]personalkey.Scope{
			"search_all": personalkey.ScopeSearch, "get_document": personalkey.ScopeRead, "update_document": personalkey.ScopeEdit,
		} {
			if got, want := principal.Allows(tool), slices.Contains(tc.scopes, scope); got != want {
				t.Errorf("%s: %s allowed %t, want %t", name, tool, got, want)
			}
		}
	}
}

// The disabled box is only a hint: the server refuses the value as well.
func TestProfileRefusesEditingToOthers(t *testing.T) {
	s, service, _ := newKeySite(t, "someone")
	b := s.reader().signIn()
	texts := shownTexts{}
	for _, tc := range []struct{ sent, kept []personalkey.Scope }{
		{[]personalkey.Scope{personalkey.ScopeEdit}, nil},
		{personalkey.Scopes(), personalkey.DefaultScopes()},
	} {
		for _, language := range interfaceLanguages {
			res, body := b.create(b.choose(tc.sent...), "Accept-Language", language)
			if res.StatusCode != http.StatusForbidden || shownKey.MatchString(body) {
				t.Errorf("%s, %v: %s", language, tc.sent, answered(res, body))
			}
			texts.check(t, s, language, "key_edit_denied", noticeOf(t, body))
			b.offers(body, false, tc.kept...)
		}
	}
	keys, err := service.List(t.Context(), personalkey.Owner{Issuer: s.provider.Issuer, Subject: oidctest.Subject})
	if err != nil || len(keys) != 0 {
		t.Errorf("%d keys: %v", len(keys), err)
	}
	s.restart(nil) // The five languages exercise all refusal attempts before this check.
	b.issue(personalkey.DefaultScopes()...)
}

// newEditorSite returns a site and what starts it again with other editors and
// the same keys.
func newEditorSite(t *testing.T) (*site, func(editors ...string) *personalkey.Service) {
	t.Helper()
	s := newSite(t)
	keys := store.NewMemoryPersonalKeys(s.options.now)
	return s, func(editors ...string) *personalkey.Service {
		service := personalkey.NewService(keys, &fakeDirectory{}, s.provider.Issuer, editors...)
		s.options.Keys = service
		s.restart(nil)
		return service
	}
}

// shownTexts holds the texts which pages have shown, with their names.
type shownTexts map[string]string

// check compares a text of a page with the string it has to show. The text must
// also say something and differ from every other one, or the page tells a reader
// nothing. A text which is the same in two languages was not translated, and one
// in the wrong alphabet belongs to another language.
func (seen shownTexts) check(t *testing.T, s *site, language, key, shown string) {
	t.Helper()
	name := language + " " + key
	if want := s.handler.Load().dictionaries[language][key]; shown != want {
		t.Errorf("%s: the page shows %q, want %q", name, shown, want)
	}
	if strings.TrimSpace(shown) == "" {
		t.Errorf("%s: the page shows no text", name)
		return
	}
	if other, taken := seen[shown]; taken && other != name {
		t.Errorf("%s reads like %s", name, other)
	}
	seen[shown] = name
	if !inAlphabet(language, shown) {
		t.Errorf("%s is in another language: %q", name, shown)
	}
}

var noticeText = regexp.MustCompile(`<p class="notice">([^<]*)</p>`)

// noticeOf returns the only notice of a page.
func noticeOf(t *testing.T, body string) string {
	t.Helper()
	notices := noticeText.FindAllStringSubmatch(body, -1)
	if len(notices) != 1 {
		t.Errorf("%d notices, want 1", len(notices))
		return ""
	}
	return html.UnescapeString(notices[0][1])
}

// inAlphabet reports whether a text can be in a language by its letters. It
// assumes nothing about languages it does not know.
func inAlphabet(language, text string) bool {
	has := func(alphabet *unicode.RangeTable) bool {
		return strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(alphabet, r) })
	}
	switch language {
	case "ru":
		return has(unicode.Cyrillic)
	case "en":
		return has(unicode.Latin) && !has(unicode.Cyrillic)
	}
	return true
}

var revokedAt = regexp.MustCompile(` \d{4}-\d\d-\d\d \d\d:\d\d UTC$`)

// A reader can tell the states of the keys apart by what the page says.
func TestProfileTellsKeyStatesApart(t *testing.T) {
	s, serve := newEditorSite(t)
	service := serve(oidctest.Subject)
	owner := personalkey.Owner{Issuer: s.provider.Issuer, Subject: oidctest.Subject}
	issue := func(name string, scope personalkey.Scope) string {
		t.Helper()
		_, key, err := service.Issue(t.Context(), owner, personalkey.Request{Name: name, Days: 1, Scopes: []personalkey.Scope{scope}, RequestID: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return key.ID
	}
	s.age(-25 * time.Hour)
	expired := issue("expired", personalkey.ScopeRead)
	s.ahead.Store(0)
	revoked := issue("revoked", personalkey.ScopeRead)
	if err := service.Revoke(t.Context(), owner, revoked); err != nil {
		t.Fatal(err)
	}
	states := map[string]string{
		expired:                                 "key_expired",
		revoked:                                 "key_revoked",
		issue("active", personalkey.ScopeRead):  "key_active",
		issue("blocked", personalkey.ScopeEdit): "key_edit_blocked",
	}
	serve() // nobody may edit any more

	b := s.reader().signIn()
	texts := shownTexts{}
	for _, language := range interfaceLanguages {
		rows := b.keyRows(language)
		if len(rows) != len(states) {
			t.Errorf("%s: %d keys shown, want %d", language, len(rows), len(states))
		}
		for id, state := range states {
			label, shown, _ := strings.Cut(rows[id].state, ": ")
			texts.check(t, s, language, "key_state", label)
			if state == "key_revoked" {
				if !revokedAt.MatchString(shown) {
					t.Errorf("%s: no time of the revocation in %q", language, shown)
				}
				shown = revokedAt.ReplaceAllString(shown, "")
			}
			texts.check(t, s, language, state, shown)
		}
	}
}

// A key which edits is refused as a whole once its owner is no editor. The
// profile does not call it active, but it can still be revoked. Other keys of
// the owner go on.
func TestProfileShowsKeysOfFormerEditor(t *testing.T) {
	s, serve := newEditorSite(t)
	service := serve(oidctest.Subject)
	b := s.reader().signIn()
	editing, editingID, _ := b.issue(personalkey.ScopeRead, personalkey.ScopeEdit)
	reading, readingID, _ := b.issue(personalkey.ScopeRead)
	if _, err := service.Authenticate(t.Context(), editing); err != nil {
		t.Fatalf("the key of an editor: %v", err)
	}
	b.showsKeys(s, []string{editingID, readingID}, nil)

	service = serve()
	if _, err := service.Authenticate(t.Context(), editing); !errors.Is(err, personalkey.ErrDenied) {
		t.Errorf("the editing key of a former editor: %v", err)
	}
	if _, err := service.Authenticate(t.Context(), reading); err != nil {
		t.Errorf("the other key of a former editor: %v", err)
	}
	b.showsKeys(s, []string{readingID}, []string{editingID})

	// The page offers to revoke the blocked key, and its own form does so.
	revoke := keysPath + "/" + editingID + "/revoke"
	_, body := b.get(profilePath)
	form, offered := b.forms(body)[revoke]
	if !offered {
		t.Fatal("the blocked key cannot be revoked")
	}
	if res, _ := b.post(revoke, form.hidden); res.StatusCode != http.StatusSeeOther {
		t.Errorf("revoke: %d", res.StatusCode)
	}
	for _, language := range interfaceLanguages {
		words := s.handler.Load().dictionaries[language]
		row, listed := b.keyRows(language)[editingID]
		if !listed || row.active || row.action != "" || !strings.HasPrefix(row.state, words["key_state"]+": "+words["key_revoked"]+" ") {
			t.Errorf("%s: the revoked key is shown as %+v", language, row)
		}
	}

	// The right given back revives no revoked key.
	service = serve(oidctest.Subject)
	if _, err := service.Authenticate(t.Context(), editing); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("after the revocation: %v", err)
	}
	if _, err := service.Authenticate(t.Context(), reading); err != nil {
		t.Errorf("the other key after the revocation: %v", err)
	}
}

// Blocked keys of a former editor take up the places of the limit until they
// are revoked or expire, and the page says so when it refuses one more.
func TestProfileCountsBlockedKeys(t *testing.T) {
	const limit = 20 // the required limit, independent of the production constant
	s, serve := newEditorSite(t)
	owner := personalkey.Owner{Issuer: s.provider.Issuer, Subject: oidctest.Subject}
	service := serve(oidctest.Subject)
	var blocked []string
	for n := range limit {
		request := personalkey.Request{Name: "editing", Days: 30, Scopes: []personalkey.Scope{personalkey.ScopeEdit}, RequestID: "editing-" + strconv.Itoa(n)}
		if n == 0 {
			request.Days = 1
		}
		_, key, err := service.Issue(t.Context(), owner, request)
		if err != nil {
			t.Fatalf("key %d: %v", n+1, err)
		}
		blocked = append(blocked, key.ID)
	}

	service = serve()
	b := s.reader().signIn()
	b.showsKeys(s, nil, blocked)
	texts := shownTexts{}
	for _, language := range interfaceLanguages {
		res, body := b.create(b.form(), "Accept-Language", language)
		if res.StatusCode != http.StatusUnprocessableEntity || shownKey.MatchString(body) {
			t.Errorf("%s: one key more: %s", language, answered(res, body))
		}
		texts.check(t, s, language, "key_limit", noticeOf(t, body))
	}

	// Revoking one makes room for one.
	if res, _ := b.post(keysPath+"/"+blocked[limit-1]+"/revoke", b.form()); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	b.issue(personalkey.ScopeRead)
	next := personalkey.Request{Name: "reading", Days: 30, Scopes: []personalkey.Scope{personalkey.ScopeRead}, RequestID: "next"}
	if _, _, err := service.Issue(t.Context(), owner, next); !errors.Is(err, personalkey.ErrLimit) {
		t.Errorf("after the room was used: %v", err)
	}
	// So does the end of the key which lives for a day.
	s.age(25 * time.Hour)
	if _, _, err := service.Issue(t.Context(), owner, next); err != nil {
		t.Errorf("after one has expired: %v", err)
	}
}
