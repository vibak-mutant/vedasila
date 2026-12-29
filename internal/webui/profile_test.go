package webui

import (
	"bytes"
	"context"
	"errors"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
	"github.com/vibak-mutant/vedasila/internal/store"
)

// fakeDirectory answers for every account alike.
type fakeDirectory struct{ err error }

func (d *fakeDirectory) Check(context.Context, string) error { return d.err }

// failingKeys cannot reach its database.
type failingKeys struct{ KeyManager }

func (failingKeys) List(context.Context, personalkey.Owner) ([]personalkey.Key, error) {
	return nil, personalkey.ErrUnavailable
}

// newKeySite offers personal keys. The editors may make keys which edit.
func newKeySite(t *testing.T, editors ...string) (*site, *personalkey.Service, *fakeDirectory) {
	t.Helper()
	s := newSite(t)
	directory := &fakeDirectory{}
	service := personalkey.NewService(store.NewMemoryPersonalKeys(s.options.now), directory, s.provider.Issuer, editors...)
	s.options.Keys = service
	s.restart(nil)
	return s, service, directory
}

// post sends a form. What it reports holds neither the address nor the text of
// an error, which can repeat the address and the Location header.
func (b *reader) post(address string, form url.Values, headers ...string) (*http.Response, string) {
	b.t.Helper()
	r, err := http.NewRequest(http.MethodPost, b.server.URL+address, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatalf("POST: no request: %s", failure(err))
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	res, err := b.client.Do(r)
	if err != nil {
		b.t.Fatalf("POST: no answer: %s", failure(err))
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatalf("POST: status %d, cut short after %d bytes: %s", res.StatusCode, len(body), failure(err))
	}
	return res, string(body)
}

var (
	formField = regexp.MustCompile(`name="form" value="([^"]+)"`)
	shownKey  = regexp.MustCompile(`<code id="new-key">(vedasila_pat_([0-9a-f]{16})_[0-9a-f]{64})</code>`)
	againLink = regexp.MustCompile(`id="sign-in-again" href="([^"]+)"`)
)

// form fills the form of the profile as it is shown.
func (b *reader) form() url.Values {
	b.t.Helper()
	res, body := b.get(profilePath)
	token := formField.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || token == nil {
		b.t.Fatalf("profile: %s", answered(res, body))
	}
	return url.Values{"form": {token[1]}, "name": {"laptop"}, "days": {"30"}, "scope": {"search", "read"}}
}

// age makes the sign-in of the session older.
func (s *site) age(d time.Duration) { s.ahead.Add(int64(d)) }

func TestProfileIssuesAndRevokes(t *testing.T) {
	var log bytes.Buffer
	former := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(former)

	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	_, page := b.get(oidcPage)
	shows(t, page, `<a href="/ui/profile" title="ada.reader">Profile</a>`)
	form := b.form()
	form.Set("days", "0")
	_, page = b.get(profilePath)
	shows(t, page, "You have no keys yet.", `value="0"`, `max="365"`, `value="search" checked`, `value="read" checked`)

	res, page := b.create(form)
	shown := shownKey.FindStringSubmatch(page)
	if res.StatusCode != http.StatusOK || shown == nil || res.Header.Get("Cache-Control") != "no-store" || len(res.Cookies()) != 1 || res.Cookies()[0].Name != keyFlowCookie || res.Cookies()[0].MaxAge >= 0 {
		t.Fatalf("issue: %s", answered(res, page))
	}
	if strings.Count(page, shown[1]) != 1 {
		t.Error("the key is written more than once")
	}
	hides(t, page, `action="/ui/language"`)
	token, id := shown[1], shown[2]
	if principal, err := service.Authenticate(t.Context(), token); err != nil || !principal.Allows("search_all") || !principal.Allows("get_toc") {
		t.Fatalf("the key does not open its scopes: %v", err)
	}

	// Sent again, the form makes no other key and shows none.
	res, page = b.create(form)
	if res.StatusCode != http.StatusConflict || shownKey.MatchString(page) {
		t.Errorf("form sent again: %d", res.StatusCode)
	}
	shows(t, page, "This form has already created a key.")
	_, page = b.get(profilePath)
	hides(t, page, token, token[len(token)-64:], "new-key")
	shows(t, page, "laptop", "vedasila_pat_"+id+"…", "Search, Reading", "No expiration", `action="/ui/profile/keys/`+id+`/revoke"`)
	shows(t, page, `State: </span>active</span>`, `aria-label="Revoke: laptop"`)
	hides(t, page, "<table")
	if strings.Count(page, "<strong>laptop</strong>") != 1 {
		t.Error("not one key in the list")
	}

	res, _ = b.post("/ui/profile/keys/"+id+"/revoke", b.form())
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != profilePath {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	if _, err := service.Authenticate(t.Context(), token); !errors.Is(err, personalkey.ErrInvalid) {
		t.Errorf("after the revocation: %v", err)
	}
	_, page = b.get(profilePath)
	shows(t, page, "revoked 2")
	hides(t, page, "/revoke")
	for _, secret := range append(s.provider.Issued(), token, token[len(token)-64:], form.Get("form"), oidctest.Subject) {
		if strings.Contains(log.String(), secret) {
			t.Error("the log holds a secret or the account")
		}
	}
	shows(t, log.String(), "personal key issued", "personal key revoked", "key_id="+id)
}

func TestProfileFormRefusals(t *testing.T) {
	s, _, directory := newKeySite(t)
	b := s.reader().signIn()
	issue := "/ui/profile/keys"
	for name, tc := range map[string]struct {
		field, value string
		status       int
		notice       string
	}{
		"no name":       {"name", "  ", http.StatusBadRequest, "No key was created. Give a name"},
		"long lifetime": {"days", "366", http.StatusBadRequest, "No key was created. Give a name"},
		"no lifetime":   {"days", "x", http.StatusBadRequest, "No key was created. Give a name"},
		"unknown scope": {"scope", "write", http.StatusBadRequest, "No key was created. Give a name"},
		"no form token": {"form", "", http.StatusForbidden, "The form belongs to an earlier session."},
		"forged token":  {"form", "AAAA", http.StatusForbidden, "The form belongs to an earlier session."},
		"session token": {"form", b.cookies("/ui/")[0].Value, http.StatusForbidden, "The form belongs to an earlier session."},
	} {
		s.restart(nil) // each case has the limit of attempts to itself
		form := b.form()
		form.Set("days", "0")
		form.Set(tc.field, tc.value)
		res, body := b.create(form)
		if res.StatusCode != tc.status || shownKey.MatchString(body) {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
		shows(t, body, tc.notice)
	}
	form := b.form()
	form.Set("name", `<b>"x"`)
	form.Set("days", "invalid")
	_, body := b.create(form)
	shows(t, body, `value="`+html.EscapeString(`<b>"x"`)+`"`)
	hides(t, body, `<b>"x"`)

	form = b.form()
	for name, headers := range map[string][]string{
		"fetch metadata": {"Sec-Fetch-Site", "cross-site"}, "origin": {"Origin", "https://evil.example.org"},
	} {
		for _, address := range []string{issue, issue + "/0123456789abcdef/revoke"} {
			if res, _ := b.post(address, form, headers...); res.StatusCode != http.StatusForbidden {
				t.Errorf("%s, %s: %d", name, address, res.StatusCode)
			}
		}
	}
	// The token of one reader is worth nothing in the session of another.
	s.provider.EditIDToken = func(c jwt.MapClaims) { c["sub"] = "reader-2"; delete(c, "at_hash") }
	s.provider.EditAccessToken = func(c jwt.MapClaims) { c["sub"] = "reader-2" }
	other := s.reader().signIn()
	if res, _ := other.create(form); res.StatusCode != http.StatusForbidden {
		t.Errorf("the form of another reader: %d", res.StatusCode)
	}
	s.provider.EditIDToken, s.provider.EditAccessToken = nil, nil
	res, body := b.create(form)
	shown := shownKey.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || shown == nil {
		t.Fatalf("issue: %d", res.StatusCode)
	}
	_, body = other.get(profilePath)
	hides(t, body, shown[2], "laptop")
	if res, body := other.post(issue+"/"+shown[2]+"/revoke", other.form()); res.StatusCode != http.StatusNotFound || !strings.Contains(body, "There is no such key among yours.") {
		t.Errorf("revoked by another reader: %d", res.StatusCode)
	}

	s.restart(nil)
	for _, tc := range []struct {
		err    error
		status int
		notice string
	}{{personalkey.ErrDenied, http.StatusForbidden, "Your account may not use personal keys."}, {personalkey.ErrUnavailable, http.StatusServiceUnavailable, "Personal keys are not available right now."}} {
		directory.err = tc.err
		res, body := b.create(b.form())
		if res.StatusCode != tc.status || shownKey.MatchString(body) {
			t.Errorf("%v: %d", tc.err, res.StatusCode)
		}
		shows(t, body, tc.notice)
	}
	directory.err = nil
	form = b.form()
	form.Set("name", "")
	last := 0
	for range loginBurst {
		res, _ := b.create(form)
		last = res.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("many attempts: %d", last)
	}
}

// One key more than allowed is refused with the reason in the language of the
// reader, and the keys stay as they were.
func TestProfileRefusesKeyOverLimit(t *testing.T) {
	const wantActive = 20 // the required limit, independent of the production constant
	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	owner := personalkey.Owner{Issuer: s.provider.Issuer, Subject: oidctest.Subject}
	for n := range wantActive {
		if _, _, err := service.Issue(t.Context(), owner, personalkey.Request{
			Name: "existing", Days: 1, Scopes: personalkey.DefaultScopes(), RequestID: "existing-" + strconv.Itoa(n),
		}); err != nil {
			t.Fatalf("key %d: %v", n+1, err)
		}
	}
	texts := shownTexts{}
	for _, language := range interfaceLanguages {
		res, body := b.create(b.form(), "Accept-Language", language)
		if res.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want %d", language, res.StatusCode, http.StatusUnprocessableEntity)
		}
		if shownKey.MatchString(body) {
			t.Errorf("%s: a key is shown", language)
		}
		texts.check(t, s, language, "key_limit", noticeOf(t, body))
		keys, err := service.List(t.Context(), owner)
		if err != nil {
			t.Fatal(err)
		}
		active := 0
		for _, key := range keys {
			if key.Active(s.options.now()) {
				active++
			}
		}
		if len(keys) != wantActive || active != wantActive {
			t.Errorf("%s: %d keys, %d active, want %d", language, len(keys), active, wantActive)
		}
	}
}

// A new sign-in from the profile which fails says why there, and the session
// goes on.
func TestProfileTellsWhyTheNewSignInFailed(t *testing.T) {
	s, _, _ := newKeySite(t)
	fresh := oidcPath + "?fresh=1&next=" + url.QueryEscape(profilePath)
	cancelled := func(b *reader) string {
		callback := mustParse(t, b.redirect(b.redirect(fresh)))
		q := callback.Query()
		q.Del("code")
		q.Set("error", "access_denied")
		callback.RawQuery = q.Encode()
		return callback.String()
	}
	for name, tc := range map[string]struct {
		refuse func(b *reader) string // returns the address which refuses
		notice string
	}{
		"cancelled": {cancelled, noticeFailed},
		"too late": {func(b *reader) string {
			callback := b.redirect(b.redirect(fresh))
			s.age(flowTTL + time.Second)
			return callback
		}, noticeState},
		// The browser has dropped the cookie of the sign-in by itself.
		"cookie gone": {func(b *reader) string {
			callback := b.redirect(b.redirect(fresh))
			for _, cookie := range b.cookies(OIDCCallbackPath) {
				if strings.HasPrefix(cookie.Name, flowCookiePrefix) {
					b.client.Jar.SetCookies(mustParse(t, s.server.URL+OIDCCallbackPath), []*http.Cookie{{Name: cookie.Name, Path: oidcPath, MaxAge: -1}})
				}
			}
			return callback
		}, noticeState},
		"no room for the cookie": {func(b *reader) string {
			b.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: "other", Value: strings.Repeat("x", maxCookieLine), Path: "/"}})
			return fresh
		}, "too many cookies"},
	} {
		b := s.reader().signIn()
		before := b.cookies("/ui/")[0].Value
		at := b.redirect(b.redirect(tc.refuse(b)))
		if u := mustParse(t, at); u.Path != profilePath || u.Host != "" {
			t.Errorf("%s: led to %s", name, place(at))
			continue
		}
		res, body := b.get(at)
		if res.StatusCode != http.StatusOK || !strings.Contains(body, tc.notice) {
			t.Errorf("%s: no notice, %s", name, answered(res, body))
		}
		kept := false
		for _, cookie := range b.cookies("/ui/") {
			kept = kept || cookie.Name == cookieName && cookie.Value == before
		}
		if !kept {
			t.Errorf("%s: the session changed", name)
		}
		s.ahead.Store(0)
	}

	b := s.reader().signIn()
	_, body := b.get(profilePath + "?refused=" + url.QueryEscape("<b>unknown"))
	hides(t, body, `class="notice"`, "<b>unknown")
	// Other pages open as before, and without a session the sign-in page tells.
	if at := b.redirect(loginPath + "?next=" + url.QueryEscape(oidcPage) + "&refused=" + refusedProvider); at != oidcPage {
		t.Errorf("another page: %s", place(at))
	}
	b = s.reader()
	b.refused("without a session", cancelled(b), refusedProvider, noticeFailed)

	r, err := http.NewRequest(http.MethodGet, s.server.URL+profilePath+"?refused="+refusedProvider, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Accept-Language", "ru")
	res, err := s.reader().signIn().client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	russian, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	shows(t, string(russian), s.handler.Load().dictionaries["ru"]["login_oidc_failed"])
}

// Two sessions of one account, started in the same second, share no form.
func TestProfileFormBelongsToOneSession(t *testing.T) {
	s, _, _ := newKeySite(t)
	first, second := s.reader().signIn(), s.reader()
	sessions := s.handler.Load().sessions
	value := first.cookies("/ui/")[0].Value
	same, ok := sessions.open(value)
	if !ok {
		t.Fatal("no session")
	}
	twin, err := sessions.seal(same, sessionAAD)
	if err != nil {
		t.Fatal(err)
	}
	second.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: cookieName, Value: twin, Path: cookiePath}})

	form := first.form()
	if res, body := second.create(form); res.StatusCode != http.StatusForbidden || shownKey.MatchString(body) {
		t.Errorf("the form of the other session: %d", res.StatusCode)
	}
	res, body := first.create(form)
	shown := shownKey.FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || shown == nil {
		t.Fatalf("its own form: %d", res.StatusCode)
	}
	revoke := "/ui/profile/keys/" + shown[2] + "/revoke"
	if res, _ := second.post(revoke, first.form()); res.StatusCode != http.StatusForbidden {
		t.Errorf("revoked with the form of the other session: %d", res.StatusCode)
	}
	// The account is the same, so its own form revokes.
	if res, _ := second.post(revoke, second.form()); res.StatusCode != http.StatusSeeOther {
		t.Errorf("revoke: %d", res.StatusCode)
	}
	_, page := first.get(profilePath)
	hides(t, page, value, same.id)
}

func TestProfileNeedsAnAccount(t *testing.T) {
	s, _, _ := newKeySite(t)
	s.restart(func(o *Options) { o.Keys = nil })
	former := s.reader().signIn() // before personal keys were switched on
	if res, _ := former.get(profilePath); res.StatusCode != http.StatusNotFound {
		t.Errorf("switched off: %d", res.StatusCode)
	}
	_, body := former.get(oidcPage)
	hides(t, body, profilePath)
	if q := mustParse(t, s.reader().redirect(oidcPath+"?fresh=1")).Query(); q.Has("max_age") || q.Has("prompt") {
		t.Errorf("switched off: the sign-in asks for max_age %q, prompt %q", q.Get("max_age"), q.Get("prompt"))
	}
	if at := former.redirect(oidcPath + "?fresh=1&next=" + url.QueryEscape(oidcPage)); at != oidcPage {
		t.Errorf("switched off: a new sign-in leads to %s", place(at))
	}
	// Differing subjects matter only for the owner of a key.
	differ := func(c jwt.MapClaims) { c["sub"] = "reader-2" }
	s.provider.EditAccessToken = differ
	s.reader().signIn()
	s.provider.EditAccessToken = nil
	s.restart(nil)

	apiKey := s.reader()
	if res, _ := apiKey.post(loginPath, url.Values{"key": {testKey}}); res.StatusCode != http.StatusSeeOther {
		t.Fatal(res.StatusCode)
	}
	for name, b := range map[string]*reader{"former session": former, "API key": apiKey} {
		res, body := b.get(profilePath)
		if res.StatusCode != http.StatusOK || againLink.FindString(body) == "" || formField.MatchString(body) {
			t.Errorf("%s: %s", name, answered(res, body))
		}
		shows(t, body, "Personal keys belong to an account of single sign-on.")
		for _, address := range []string{"/ui/profile/keys", "/ui/profile/keys/0123456789abcdef/revoke"} {
			if res, _ := b.post(address, url.Values{"name": {"x"}}); res.StatusCode != http.StatusForbidden {
				t.Errorf("%s: %s answers %d", name, address, res.StatusCode)
			}
		}
	}
	if res, _ := s.reader().create(url.Values{}); res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/ui/login?next=%2Fui%2Fprofile" {
		t.Errorf("without a session: %d %s", res.StatusCode, place(res.Header.Get("Location")))
	}

	s.provider.EditAccessToken = differ
	b := s.reader()
	b.refused("tokens of two accounts", b.callback(oidcPage), refusedIDToken, noticeFailed)
	s.provider.EditAccessToken = func(c jwt.MapClaims) { delete(c, "sub") }
	_, body = s.reader().signIn().get(profilePath)
	shows(t, body, "Personal keys belong to an account of single sign-on.")
}

func TestProfileUnavailable(t *testing.T) {
	s, _, _ := newKeySite(t)
	b := s.reader().signIn()
	s.restart(func(o *Options) { o.Keys = failingKeys{o.Keys} })
	res, body := b.get(profilePath)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d", res.StatusCode)
	}
	shows(t, body, "Personal keys are not available right now.")
	hides(t, body, "You have no keys yet.")
}

func TestSessionWithAccountFitsItsRoom(t *testing.T) {
	s, _, _ := newKeySite(t)
	for name, tc := range map[string]struct {
		user, subject string
		keepsUser     bool
	}{
		"usual":        {strings.Repeat("Ж", 64), "0b3c9b7e-4f0e-4a55-9a53-3b2f7c1d2e00", true},
		"wide name":    {strings.Repeat("🙂", 64), "0b3c9b7e-4f0e-4a55-9a53-3b2f7c1d2e00", true},
		"long subject": {strings.Repeat("🙂", 64), strings.Repeat("s", 255), false},
		"escapes":      {"ada", strings.Repeat("<", 255), false},
	} {
		s.provider.Name = tc.user
		s.provider.EditIDToken = func(c jwt.MapClaims) { c["sub"] = tc.subject }
		s.provider.EditAccessToken = func(c jwt.MapClaims) { c["sub"] = tc.subject }
		cookie := s.reader().signIn().cookies("/ui/")[0]
		if size := cookieSize(cookie.Name, cookie.Value); size > sessionRoom {
			t.Errorf("%s: %d bytes", name, size)
		}
		got, ok := s.handler.Load().sessions.open(cookie.Value)
		if !ok || (got.User == tc.user) != tc.keepsUser || got.Subject != tc.subject {
			t.Errorf("%s: opened %t, name kept %t, subject kept %t", name, ok, got.User == tc.user, got.Subject == tc.subject)
		}
	}
}

func TestProfileInRussian(t *testing.T) {
	s, _, _ := newKeySite(t)
	b := s.reader().signIn()
	r, err := http.NewRequest(http.MethodGet, s.server.URL+profilePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Accept-Language", "ru")
	res, err := b.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	shows(t, string(body), "Персональные ключи доступа", "Создать ключ", "Ключей пока нет.", ">Профиль</a>")
}
