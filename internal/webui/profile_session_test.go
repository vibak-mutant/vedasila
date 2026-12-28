package webui

import (
	"bytes"
	"context"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// Names of the notices in the dictionaries.
const (
	noticeEnded         = "key_session_ended"
	noticeAccount       = "key_account_changed"
	noticeRequest       = "key_not_confirmed"
	noticeEditingDenied = "key_edit_denied"
	noticeSignInFailed  = "login_oidc_failed"
	noticeSignInDenied  = "login_oidc_forbidden"
	noticeProviderDown  = "login_oidc_unavailable"
	noticeNoCookieRoom  = "login_oidc_cookies"
)

// text returns a string of the default language.
func (s *site) text(key string) string {
	s.t.Helper()
	text := s.handler.Load().dictionaries[defaultLanguage][key]
	if text == "" {
		s.t.Fatalf("no text %s", key)
	}
	return text
}

// tells expects a string of the dictionary as the only notice of a page.
func (s *site) tells(body, key string) {
	s.t.Helper()
	if noticeOf(s.t, body) != s.text(key) {
		s.t.Errorf("the notice is not %s", key)
	}
}

var continueLink = regexp.MustCompile(`id="continue" href="([^"]+)"`)

// confirm sends the form for a new key and returns where the browser goes on its
// own to confirm the session of the provider, or the answer which refused it.
// Like a browser it sends the form again to where a 307 leads.
func (b *reader) confirm(form url.Values, headers ...string) (authorize string, res *http.Response, body string) {
	b.t.Helper()
	res, body = b.post(keysPath, form, headers...)
	if res.StatusCode == http.StatusTemporaryRedirect {
		res, body = b.post(res.Header.Get("Location"), form, headers...)
	}
	_, authorize, _ = strings.Cut(res.Header.Get("Refresh"), "url=")
	return authorize, res, body
}

// create sends the form for a new key and follows the browser to the end.
func (b *reader) create(form url.Values, headers ...string) (*http.Response, string) {
	b.t.Helper()
	authorize, res, body := b.confirm(form, headers...)
	if authorize == "" {
		return res, body
	}
	return b.open(b.redirect(authorize), headers...)
}

// open gets an address with headers.
func (b *reader) open(address string, headers ...string) (*http.Response, string) {
	b.t.Helper()
	r, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		b.t.Fatalf("GET: no request: %s", failure(err))
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	res, err := b.client.Do(r)
	if err != nil {
		b.t.Fatalf("GET: no answer: %s", failure(err))
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatalf("GET: status %d, cut short after %d bytes: %s", res.StatusCode, len(body), failure(err))
	}
	return res, string(body)
}

// keys counts the keys of the reader.
func (s *site) keys(service *personalkey.Service) int {
	s.t.Helper()
	keys, err := service.List(s.t.Context(), personalkey.Owner{Issuer: s.provider.Issuer, Subject: oidctest.Subject})
	if err != nil {
		s.t.Fatal(err)
	}
	return len(keys)
}

// refusedKey opens a callback and expects the profile with a notice, no key and
// one more in the metric. The session goes on.
func (b *reader) refusedKey(service *personalkey.Service, callback, reason, notice string) (body string) {
	b.t.Helper()
	before, keys := b.session(), b.site.keys(service)
	counter := metrics.UILoginFailures.WithLabelValues(reason)
	counted := count(b.site.t, counter)
	at := b.redirect(callback)
	if u := mustParse(b.t, at); u.Path != loginPath || u.Query().Get(refusedParam) != reason {
		b.t.Errorf("led to %s, want the reason %s", target(at), reason)
	}
	at = b.redirect(at)
	if place(at) != profilePath {
		b.t.Fatalf("led to %s", target(at))
	}
	res, body := b.get(at)
	if res.StatusCode != http.StatusOK || shownKey.MatchString(body) {
		b.t.Errorf("refused key: %s", answered(res, body))
	}
	b.site.tells(body, notice)
	if got := count(b.site.t, counter) - counted; got != 1 {
		b.t.Errorf("%s: counted %v", reason, got)
	}
	if b.session() != before {
		b.t.Errorf("the session changed")
	}
	if got := b.site.keys(service); got != keys {
		b.t.Errorf("%d keys, want %d", got, keys)
	}
	return body
}

// A reader whose session is hours old sees the form and gets a key by sending it
// once: the browser confirms the session of the provider without questions.
func TestProfileIssuesInAnOldSession(t *testing.T) {
	s, service, _ := newKeySite(t)
	b := s.reader()
	if q := mustParse(t, b.redirect(oidcPath)).Query(); q.Has("max_age") || q.Has("prompt") {
		t.Errorf("ordinary sign-in: max_age %q, prompt %q", q.Get("max_age"), q.Get("prompt"))
	}
	b.signIn()
	before := b.session()
	const age = 11 * time.Hour
	s.age(age)
	// The provider lives in the same time.
	s.provider.EditIDToken = func(c jwt.MapClaims) {
		c["iat"], c["exp"] = time.Now().Add(age).Unix(), time.Now().Add(age+time.Minute).Unix()
	}
	res, page := b.get(profilePath)
	if againLink.MatchString(page) || !strings.Contains(page, `action="/ui/profile/keys"`) {
		t.Fatalf("an old session: %s", answered(res, page))
	}
	form := b.form()
	form.Set("name", "name-marker")
	authorize, res, page := b.confirm(form)
	if res.StatusCode != http.StatusOK || authorize == "" {
		t.Fatalf("the form: %s", answered(res, page))
	}
	// A browser which does not follow the header gets the same address as a link.
	if link := continueLink.FindStringSubmatch(page); link == nil || html.UnescapeString(link[1]) != authorize {
		t.Error("no link to go on")
	}
	q := mustParse(t, authorize).Query()
	if q.Get("prompt") != "none" || q.Has("max_age") || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("nonce") == "" {
		t.Errorf("confirmation: prompt %q, max_age %t, challenge %q", q.Get("prompt"), q.Has("max_age"), q.Get("code_challenge_method"))
	}
	for _, cookie := range res.Cookies() {
		if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != oidcPath {
			t.Errorf("cookie of the request: %s", attributes(cookie))
		}
	}
	if s.keys(service) != 0 {
		t.Error("a key was made before the confirmation")
	}
	callback := b.redirect(authorize)
	hides(t, authorize+page+callback, "name-marker", form.Get("form"))
	res, page = b.get(callback)
	if res.StatusCode != http.StatusOK || !shownKey.MatchString(page) || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("issue: %s", answered(res, page))
	}
	if b.session() != before || s.keys(service) != 1 {
		t.Error("not one key in the same session")
	}
	b.refusedKey(service, callback, refusedKeyRequest, noticeRequest) // loaded again
}

// The time of the sign-in decides nothing, whatever the provider says about it.
func TestProfileIgnoresAuthTime(t *testing.T) {
	s, _, _ := newKeySite(t)
	for name, value := range map[string]any{
		"absent": nil, "old": 1, "future": time.Now().Add(time.Hour).Unix(), "text": "yesterday", "object": map[string]any{"at": 1},
	} {
		s.provider.EditIDToken = func(c jwt.MapClaims) {
			if delete(c, "auth_time"); value != nil {
				c["auth_time"] = value
			}
		}
		b := s.reader().signIn()
		if res, body := b.create(b.form()); !shownKey.MatchString(body) {
			t.Errorf("%s: %s", name, answered(res, body))
		}
	}
}

// Cookies of releases which kept the time of the sign-in go on, and those
// releases read the new ones.
func TestProfileAcceptsFormerSessions(t *testing.T) {
	s, _, _ := newKeySite(t)
	sessions := s.handler.Load().sessions
	now := time.Now()
	for name, extra := range map[string]map[string]any{
		"with a time": {"a": now.Add(-3 * time.Hour).Unix(), "f": 750_000_000}, "without a time": {},
	} {
		former := map[string]any{
			"m": methodOIDC, "b": sessions.bindings[methodOIDC], "u": "ada", "s": oidctest.Subject,
			"iat": now.Add(-3 * time.Hour).Unix(), "exp": now.Add(time.Hour).Unix(),
		}
		for field, value := range extra {
			former[field] = value
		}
		sealed, err := sessions.seal(former, sessionAAD)
		if err != nil {
			t.Fatal(err)
		}
		b := s.reader()
		b.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: cookieName, Value: sealed, Path: cookiePath}})
		if res, body := b.create(b.form()); !shownKey.MatchString(body) {
			t.Errorf("%s: %s", name, answered(res, body))
		}
	}
}

// The cookie of this site does not outlive the session of the provider for a new
// key. The list and the revocation do not ask the provider.
func TestProfileNeedsTheSessionOfTheProvider(t *testing.T) {
	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	_, body := b.create(b.form())
	shown := shownKey.FindStringSubmatch(body)
	if shown == nil {
		t.Fatal("no key")
	}
	for _, code := range []string{"login_required", "interaction_required", "consent_required", "account_selection_required"} {
		s.provider.SignedOut = code
		calls := s.provider.Calls("/authorize")
		if _, body := b.get(profilePath); againLink.MatchString(body) || !strings.Contains(body, "laptop") {
			t.Error("the profile does not open as usual")
		}
		if got := s.provider.Calls("/authorize"); got != calls {
			t.Error("the profile asked the provider")
		}
		authorize, _, _ := b.confirm(b.form())
		body := b.refusedKey(service, b.redirect(authorize), refusedLoginRequired, noticeEnded)
		link := againLink.FindStringSubmatch(body)
		if link == nil {
			t.Fatal("no way to sign in")
		}
		authorize = b.redirect(html.UnescapeString(link[1]))
		if q := mustParse(t, authorize).Query(); q.Has("prompt") || q.Has("max_age") {
			t.Errorf("sign-in: prompt %q, max_age %q", q.Get("prompt"), q.Get("max_age"))
		}
		keys := s.keys(service)
		if at := b.redirect(b.redirect(authorize)); at != profilePath {
			t.Errorf("the sign-in led to %s", place(at))
		}
		if s.keys(service) != keys {
			t.Error("the sign-in made a key by itself")
		}
		if res, body := b.create(b.form()); !shownKey.MatchString(body) {
			t.Errorf("after the sign-in: %s", answered(res, body))
		}
	}
	s.provider.SignedOut = "login_required"
	if res, _ := b.post(keysPath+"/"+shown[2]+"/revoke", b.form()); res.StatusCode != http.StatusSeeOther {
		t.Errorf("revoke: %d", res.StatusCode)
	}
}

// Only the account and the session which sent the form get the key.
func TestProfileKeyStaysWithItsSession(t *testing.T) {
	s, service, _ := newKeySite(t)
	second := func(c jwt.MapClaims) { c["sub"] = "reader-2"; delete(c, "at_hash") }

	b := s.reader().signIn()
	authorize, _, _ := b.confirm(b.form())
	callback := b.redirect(authorize)
	s.provider.EditIDToken, s.provider.EditAccessToken = second, second
	b.refusedKey(service, callback, refusedAccount, noticeAccount)

	// The same with a new web session of the other account, and of the same one.
	for name, edit := range map[string]func(jwt.MapClaims){"other account": second, "same account": nil} {
		s.provider.EditIDToken, s.provider.EditAccessToken = nil, nil
		b = s.reader().signIn()
		authorize, _, _ = b.confirm(b.form())
		callback = b.redirect(authorize)
		s.provider.EditIDToken, s.provider.EditAccessToken = edit, edit
		start := oidcPath + "?fresh=1&next=" + url.QueryEscape(profilePath)
		if at := b.redirect(b.redirect(b.redirect(start))); at != profilePath {
			t.Fatalf("%s: the sign-in led to %s", name, place(at))
		}
		calls := s.provider.Calls("/token")
		b.refusedKey(service, callback, refusedAccount, noticeAccount)
		if s.provider.Calls("/token") != calls {
			t.Errorf("%s: the code was used", name)
		}
	}
	s.provider.EditIDToken, s.provider.EditAccessToken = nil, nil

	// Signed out of this site, and in another browser.
	b = s.reader().signIn()
	authorize, _, _ = b.confirm(b.form())
	callback = b.redirect(authorize)
	b.post("/ui/logout", nil)
	b.refused("signed out", callback, refusedAccount, s.text(noticeAccount))
	b = s.reader().signIn()
	authorize, _, _ = b.confirm(b.form())
	s.reader().signIn().refusedKey(service, b.redirect(authorize), refusedKeyRequest, noticeRequest)
	if got := s.keys(service); got != 0 {
		t.Errorf("%d keys", got)
	}
}

// lifetimes are sessions which end at their own time, or earlier because the
// configured lifetime was shortened after the sign-in.
var lifetimes = map[string]time.Duration{"own": DefaultSessionTTL, "shortened": time.Hour}

// A session which ends while the provider answers gets no key.
func TestProfileSessionEndsDuringTheConfirmation(t *testing.T) {
	for name, ttl := range lifetimes {
		s, service, _ := newKeySite(t)
		b := s.reader().signIn()
		s.restart(func(o *Options) { o.SessionTTL = ttl })
		authorize, _, _ := b.confirm(b.form())
		callback := b.redirect(authorize)
		calls := s.provider.Calls("/token")
		s.provider.EditIDToken = func(c jwt.MapClaims) {
			s.age(ttl)
			c["exp"] = time.Now().Add(ttl + time.Minute).Unix()
		}
		b.refused(name, callback, refusedAccount, s.text(noticeAccount))
		if got := s.provider.Calls("/token") - calls; got != 1 {
			t.Errorf("%s: %d exchanges, want 1", name, got)
		}
		if got := s.keys(service); got != 0 {
			t.Errorf("%s: %d keys", name, got)
		}
	}
}

// deadlineKeys keeps the deadline of the last request for a key.
type deadlineKeys struct {
	KeyManager
	deadline time.Time
}

func (d *deadlineKeys) Issue(ctx context.Context, owner personalkey.Owner, request personalkey.Request) (string, personalkey.Key, error) {
	d.deadline, _ = ctx.Deadline()
	return d.KeyManager.Issue(ctx, owner, request)
}

// The checks of the account and the store have no longer than the session.
func TestProfileIssueEndsWithTheSession(t *testing.T) {
	const left = 5 * time.Minute
	for name, ttl := range lifetimes {
		s, service, _ := newKeySite(t)
		keys := &deadlineKeys{KeyManager: service}
		b := s.reader().signIn()
		s.restart(func(o *Options) { o.SessionTTL, o.Keys = ttl, keys })
		s.age(ttl - left)
		s.provider.EditIDToken = func(c jwt.MapClaims) { c["exp"] = time.Now().Add(ttl).Unix() }
		if res, body := b.create(b.form()); !shownKey.MatchString(body) {
			t.Errorf("%s: %s", name, answered(res, body))
		}
		if keys.deadline.IsZero() || keys.deadline.After(time.Now().Add(left)) {
			t.Errorf("%s: the request may outlive the session", name)
		}
	}
}

// Everything which decides about a key is checked when it is made, not only when
// the form is sent.
func TestProfileChecksAgainAfterTheConfirmation(t *testing.T) {
	s, serve := newEditorSite(t)
	service := serve(oidctest.Subject)
	b := s.reader().signIn()
	start := func(scopes ...personalkey.Scope) string {
		t.Helper()
		authorize, res, body := b.confirm(b.choose(scopes...))
		if authorize == "" {
			t.Fatalf("the form: %s", answered(res, body))
		}
		return b.redirect(authorize)
	}

	callback := start(personalkey.ScopeEdit)
	service = serve()
	if res, body := b.get(callback); res.StatusCode != http.StatusForbidden || shownKey.MatchString(body) {
		t.Errorf("no editor any more: %s", answered(res, body))
	} else {
		s.tells(body, noticeEditingDenied)
		shows(t, body, `value="laptop"`)
	}

	callback = start(personalkey.ScopeRead)
	s.options.Keys = personalkey.NewService(nil, &fakeDirectory{err: personalkey.ErrDenied}, s.provider.Issuer)
	denied := s.options.Keys
	s.options.Keys = service
	s.restart(func(o *Options) { o.Keys = listing{denied, service} })
	if res, body := b.get(callback); res.StatusCode != http.StatusForbidden || shownKey.MatchString(body) {
		t.Errorf("denied account: %s", answered(res, body))
	}

	s.restart(nil)
	callback = start(personalkey.ScopeRead)
	s.age(flowTTL + time.Second)
	b.refusedKey(service, callback, refusedKeyRequest, noticeRequest)
	s.ahead.Store(0)

	callback = start(personalkey.ScopeRead)
	s.provider.EditIDToken = func(c jwt.MapClaims) { c["nonce"] = "other" }
	b.refusedKey(service, callback, refusedIDToken, noticeSignInFailed)
	s.provider.EditIDToken = nil

	callback = start(personalkey.ScopeRead)
	s.provider.EditAccessToken = func(c jwt.MapClaims) { c["scope"] = "openid" }
	b.refusedKey(service, callback, refusedScope, noticeSignInDenied)
	s.provider.EditAccessToken = nil

	b.refusedKey(service, cancel(t, start(personalkey.ScopeRead)), refusedProvider, noticeSignInFailed)
}

// The group of the reader is required for a key as for a sign-in.
func TestProfileKeyNeedsTheGroup(t *testing.T) {
	s, _, _ := newKeySite(t)
	s.options.OIDC.Group = "kb-readers"
	s.restart(nil)
	s.provider.EditAccessToken = func(c jwt.MapClaims) { c["groups"] = []string{"kb-readers"} }
	b := s.reader().signIn()
	authorize, _, _ := b.confirm(b.form())
	callback := b.redirect(authorize)
	s.provider.EditAccessToken = nil
	b.refusedKey(s.options.Keys.(*personalkey.Service), callback, refusedGroup, noticeSignInDenied)
}

// listing issues through one service and lists the keys of another.
type listing struct {
	KeyManager
	keys *personalkey.Service
}

func (l listing) List(ctx context.Context, owner personalkey.Owner) ([]personalkey.Key, error) {
	return l.keys.List(ctx, owner)
}

// One form makes one key, also when it is confirmed twice, and only the last
// request of a browser is open.
func TestProfileFormConfirmedTwice(t *testing.T) {
	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	form := b.form()
	former, _, _ := b.confirm(form)
	last, _, _ := b.confirm(form)
	b.refusedKey(service, b.redirect(former), refusedKeyRequest, noticeRequest)
	if res, body := b.get(b.redirect(last)); !shownKey.MatchString(body) {
		t.Errorf("the last request: %s", answered(res, body))
	}
	res, body := b.create(form)
	if res.StatusCode != http.StatusConflict || shownKey.MatchString(body) || s.keys(service) != 1 {
		t.Errorf("the form sent again: %s", answered(res, body))
	}
}

// A request which cannot start says so and keeps what the reader has entered. The
// browser stays here, and the metric counts only what fails on its return.
func TestProfileCannotAskTheProvider(t *testing.T) {
	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	form := b.form()
	refused := func(name string, status int, reason, notice string) {
		t.Helper()
		counter := metrics.UILoginFailures.WithLabelValues(reason)
		before := count(t, counter)
		authorize, res, body := b.confirm(form)
		if authorize != "" || res.StatusCode != status || len(res.Cookies()) != 0 || s.keys(service) != 0 {
			t.Errorf("%s: %s", name, answered(res, body))
		}
		s.tells(body, notice)
		shows(t, body, `value="laptop"`)
		if got := count(t, counter) - before; got != 0 {
			t.Errorf("%s: counted %v", name, got)
		}
	}
	s.restart(nil) // the provider is discovered anew
	s.provider.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	refused("provider down", http.StatusServiceUnavailable, refusedUnavailable, noticeProviderDown)

	s.provider.Intercept = nil
	s.restart(nil)
	b.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: "other", Value: strings.Repeat("x", maxCookieLine), Path: "/"}})
	refused("no room for the cookie", http.StatusBadRequest, refusedCookies, noticeNoCookieRoom)
}

// Every check of the return counts under its own reason, also when the provider
// fails only then.
func TestProfileCountsAProviderWhichFailsLater(t *testing.T) {
	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	authorize, _, _ := b.confirm(b.form())
	callback := b.redirect(authorize)
	s.restart(nil) // the provider is discovered anew
	s.provider.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	b.refusedKey(service, callback, refusedUnavailable, noticeProviderDown)
}

// The longest name fits the cookie of the request, and nothing is logged.
func TestProfileRequestFitsItsCookie(t *testing.T) {
	var log bytes.Buffer
	former := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(former)
	s, _, _ := newKeySite(t)
	b := s.reader().signIn()
	for _, letter := range []string{"<", "🙂"} {
		form := b.form()
		form.Set("name", strings.Repeat(letter, personalkey.MaxNameRunes))
		if res, body := b.create(form); !shownKey.MatchString(body) {
			t.Errorf("%s: %s", letter, answered(res, body))
		} else {
			hides(t, log.String(), form.Get("form"), form.Get("name"), shownKey.FindStringSubmatch(body)[1])
		}
	}
	hides(t, log.String(), append(s.provider.Issued(), oidctest.Subject)...)
}
