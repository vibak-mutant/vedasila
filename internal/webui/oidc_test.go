package webui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"

	"github.com/vibak-mutant/vedasila/internal/auth"
	"github.com/vibak-mutant/vedasila/internal/metrics"
	"github.com/vibak-mutant/vedasila/internal/oidctest"
)

const (
	testScope = "kb.read"
	oidcPage  = "/ui/r/handbook/guides/assembly.md"
)

// site is the interface on a real address with a provider beside it.
type site struct {
	t        *testing.T
	provider *oidctest.Provider
	server   *httptest.Server
	handler  atomic.Pointer[Handler]
	ahead    atomic.Int64 // the clock of the interface runs ahead by this
	options  Options
}

func newSite(t *testing.T) *site {
	t.Helper()
	s := &site{t: t, provider: oidctest.New(t)}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handler.Load().ServeHTTP(w, r) }))
	t.Cleanup(s.server.Close)
	s.provider.RedirectURL = s.server.URL + OIDCCallbackPath
	s.options = Options{
		Source: handbook(), APIKey: testKey, SessionKey: testSecret,
		now: func() time.Time { return time.Now().Add(time.Duration(s.ahead.Load())) },
		OIDC: &OIDCOptions{
			Issuer: s.provider.Issuer, ClientID: s.provider.ClientID, ClientSecret: s.provider.ClientSecret,
			RedirectURL: s.provider.RedirectURL, Audience: s.provider.Audience, Scopes: []string{testScope},
		},
	}
	authenticator, err := auth.New(t.Context(), auth.Config{
		Enabled: true, Issuer: s.provider.Issuer, JWKSURL: s.provider.Issuer + oidctest.JWKSPath,
		Audience: s.provider.Audience, RequiredScopes: []string{testScope},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.options.OIDC.Authorize = authenticator.Authorize
	s.restart(nil)
	return s
}

// restart replaces the process by one with changed options.
func (s *site) restart(change func(*Options)) {
	s.t.Helper()
	o := s.options
	if o.OIDC != nil {
		provider := *o.OIDC
		o.OIDC = &provider
	}
	if change != nil {
		change(&o)
	}
	h, err := New(o)
	if err != nil {
		s.t.Fatal(err)
	}
	s.handler.Store(h)
}

// reader is a browser which follows redirects only when told to.
type reader struct {
	*site
	t      failer // hides the one of the site, so that a test can read the diagnostics
	client *http.Client
}

// failer is the part of testing.T which the checks of a sign-in use.
type failer interface {
	reporter
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

func (s *site) reader() *reader {
	jar, err := cookiejar.New(nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return &reader{site: s, t: s.t, client: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *reader) get(address string) (*http.Response, string) {
	b.t.Helper()
	if strings.HasPrefix(address, "/") {
		address = b.server.URL + address
	}
	res, err := b.client.Get(address)
	if err != nil {
		b.t.Fatalf("%s: no answer: %s", target(address), failure(err))
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatalf("%s: status %d, cut short after %d bytes: %s", target(address), res.StatusCode, len(body), failure(err))
	}
	return res, string(body)
}

// target describes an address without the values of its query and fragment,
// which can hold the code or the state of a sign-in.
func target(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return fmt.Sprintf("an invalid address of %d bytes", len(address))
	}
	return fmt.Sprintf("%.120q (%d bytes, host %t, query %t, fragment %t)", u.Path, len(address), u.Host != "", u.RawQuery != "", u.Fragment != "")
}

// failure describes an error of the HTTP client by its type: the text repeats
// the whole address and can repeat the Location header.
func failure(err error) string {
	timeout := false
	var request *url.Error
	if errors.As(err, &request) {
		timeout, err = request.Timeout(), request.Err
	}
	return fmt.Sprintf("%T, timeout %t", err, timeout)
}

// attributes describes cookies without their values and names: the name of a
// flow cookie comes from the state.
func attributes(cookies ...*http.Cookie) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%d cookies", len(cookies))
	for _, c := range cookies {
		if c == nil {
			out.WriteString("; none")
			continue
		}
		fmt.Fprintf(&out, "; session %t, %d bytes, path %q, domain %t, max-age %d, http-only %t, secure %t, same-site %d",
			c.Name == cookieName, len(c.Value), c.Path, c.Domain != "", c.MaxAge, c.HttpOnly, c.Secure, c.SameSite)
	}
	return out.String()
}

// redirect returns where an address leads.
func (b *reader) redirect(address string) string {
	b.t.Helper()
	res, body := b.get(address)
	if res.StatusCode != http.StatusSeeOther && res.StatusCode != http.StatusFound {
		b.t.Fatalf("%s: no redirect: %s", target(address), answered(res, body))
	}
	return res.Header.Get("Location")
}

// callback starts a sign-in and returns the address at which the provider sends
// the browser back.
func (b *reader) callback(next string) string {
	b.t.Helper()
	return b.redirect(b.redirect(oidcPath + "?next=" + url.QueryEscape(next)))
}

func (b *reader) cookies(path string) []*http.Cookie {
	return b.client.Jar.Cookies(&url.URL{Scheme: "http", Host: strings.TrimPrefix(b.server.URL, "http://"), Path: path})
}

func (b *reader) signedIn() bool {
	b.t.Helper()
	res, _ := b.get(oidcPage)
	return res.StatusCode == http.StatusOK
}

func (b *reader) signIn() *reader {
	b.t.Helper()
	if at := b.redirect(b.callback(oidcPage)); at != oidcPage {
		b.t.Fatalf("sign-in led to %s", target(at))
	}
	return b
}

// refused opens the callback and expects the sign-in page with a reason, no
// session and one more in the metric.
func (b *reader) refused(name, callback, reason, notice string) {
	b.t.Helper()
	counter := metrics.UILoginFailures.WithLabelValues(reason)
	before := count(b.site.t, counter)
	res, _ := b.get(callback)
	at, err := url.Parse(res.Header.Get("Location"))
	if err != nil || res.StatusCode != http.StatusSeeOther || at.Path != loginPath || at.Host != "" || at.Query().Get(refusedParam) != reason {
		b.t.Errorf("%s: status %d, led to %s, want the sign-in page with %s", name, res.StatusCode, target(res.Header.Get("Location")), reason)
		return
	}
	for _, cookie := range res.Cookies() {
		if cookie.Name == cookieName {
			b.t.Errorf("%s: a session was started", name)
		}
	}
	if got := count(b.site.t, counter) - before; got != 1 {
		b.t.Errorf("%s: counted %v", name, got)
	}
	if b.signedIn() {
		b.t.Errorf("%s: signed in", name)
	}
	if res, body := b.get(at.String()); res.StatusCode != http.StatusOK || !strings.Contains(body, html.EscapeString(notice)) {
		b.t.Errorf("%s: no notice: %s", name, answered(res, body))
	}
}

const (
	noticeState     = "The sign-in was not completed."
	noticeFailed    = "The identity provider did not confirm the sign-in."
	noticeForbidden = "Your account has no access to these documents."
	noticeDown      = "The identity provider cannot be reached right now."
)

// failures keeps what a failed check reports and ends the check as testing.T does.
type failures struct{ recorder }

func (f *failures) Fatal(args ...any) {
	f.Errorf("%s", fmt.Sprint(args...))
	runtime.Goexit()
}

func (f *failures) Fatalf(format string, args ...any) {
	f.Errorf(format, args...)
	runtime.Goexit()
}

// The checks run against a server which answers wrongly, and what they report
// is read. A marker found there is named by its position only.
func TestOIDCDiagnosticsHoldNoSecrets(t *testing.T) {
	const query, location, page, cookie = "query-marker", "location-marker", "page-marker", "cookie-marker"
	const reason = refusedState
	callback := OIDCCallbackPath + "?code=" + query + "&state=" + query
	elsewhere := "/ui/elsewhere?code=" + location + "#" + location
	wrong := func(status int, to string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: cookie, Path: "/"})
			if to != "" {
				w.Header().Set("Location", to)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `<input name="form" value="`+page+`">`)
		}
	}
	redirect := func(b *reader) { b.redirect(callback) }
	refused := func(b *reader) { b.refused("denial", callback, reason, noticeState) }
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		check  func(*reader)
		wanted []string
	}{
		"no redirect":        {wrong(http.StatusBadRequest, elsewhere), redirect, []string{"400", OIDCCallbackPath}},
		"no answer":          {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, redirect, []string{OIDCCallbackPath}},
		"unreadable target":  {wrong(http.StatusSeeOther, "http://["+location), redirect, []string{OIDCCallbackPath}},
		"another page":       {wrong(http.StatusSeeOther, elsewhere), func(b *reader) { b.signIn() }, []string{"/ui/elsewhere"}},
		"no denial":          {wrong(http.StatusBadRequest, ""), refused, []string{"denial", "400", reason}},
		"denial elsewhere":   {wrong(http.StatusSeeOther, elsewhere), refused, []string{"denial", "303", "/ui/elsewhere", reason}},
		"unreadable address": {wrong(http.StatusOK, ""), func(b *reader) { mustParse(b.t, "http://["+query) }, []string{"address"}},
		"answer cut short": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, page)
		}, redirect, []string{OIDCCallbackPath}},
		"denial which signs in": {func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == OIDCCallbackPath {
				wrong(http.StatusSeeOther, loginPath+"?"+refusedParam+"="+reason+"&next="+location)(w, r)
				return
			}
			wrong(http.StatusOK, "")(w, r)
		}, refused, []string{"a session was started", "counted 0", "signed in", "200", "no notice"}},
	} {
		server := httptest.NewUnstartedServer(tc.answer)
		server.Config.ErrorLog = log.New(io.Discard, "", 0)
		server.Start()
		b := (&site{t: t, server: server}).reader()
		var out failures
		b.t = &out
		done := make(chan struct{})
		go func() {
			defer close(done)
			tc.check(b)
		}()
		<-done
		server.Close()
		got := out.text.String()
		for i, marker := range []string{query, location, page, cookie} {
			if strings.Contains(got, marker) {
				t.Errorf("%s: the diagnostics hold marker %d", name, i+1)
			}
		}
		for _, wanted := range tc.wanted {
			if !strings.Contains(got, wanted) {
				t.Errorf("%s: the diagnostics do not tell %q", name, wanted)
			}
		}
	}
}

func TestOIDCSignInReturnsToRequestedPage(t *testing.T) {
	s := newSite(t)
	b := s.reader()
	page := oidcPage + "?x=1&y=a%20b"
	login := b.redirect(page)
	res, body := b.get(login)
	link := regexp.MustCompile(`<a class="button" id="oidc" href="([^"]+)">Sign in with single sign-on</a>`).FindStringSubmatch(body)
	if res.StatusCode != http.StatusOK || link == nil {
		t.Fatalf("sign-in page: %s", answered(res, body))
	}
	shows(t, body, `name="key"`)

	// The script of the page adds the section, which no request carries.
	res, _ = b.get(html.UnescapeString(link[1]) + "&section=inspection")
	authorize, err := url.Parse(res.Header.Get("Location"))
	if err != nil || res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(authorize.String(), s.provider.Issuer+"/authorize?") {
		t.Fatalf("start: status %d, led to %s", res.StatusCode, target(res.Header.Get("Location")))
	}
	q := authorize.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("scope") != "openid "+testScope ||
		len(q.Get("state")) < 32 || len(q.Get("nonce")) < 32 || q.Get("state") == q.Get("nonce") || q.Has("code_verifier") || q.Has("client_secret") {
		t.Errorf("authorization request: code %t, S256 %t, scope %t, state of %d bytes, nonce of %d bytes, alike %t, verifier %t, secret %t",
			q.Get("response_type") == "code", q.Get("code_challenge_method") == "S256", q.Get("scope") == "openid "+testScope,
			len(q.Get("state")), len(q.Get("nonce")), q.Get("state") == q.Get("nonce"), q.Has("code_verifier"), q.Has("client_secret"))
	}
	flows := res.Cookies()
	if len(flows) != 1 || !flows[0].HttpOnly || flows[0].SameSite != http.SameSiteLaxMode || flows[0].Path != oidcPath ||
		flows[0].MaxAge != 600 || strings.Contains(flows[0].Value, q.Get("state")) {
		t.Fatalf("flow cookie: %s", attributes(flows...))
	}
	if b.signedIn() {
		t.Fatal("signed in before the provider answered")
	}

	callback := b.redirect(authorize.String())
	res, _ = b.get(callback)
	if at := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || at != page+"#inspection" {
		t.Fatalf("callback: status %d, led to %s", res.StatusCode, target(at))
	}
	var started *http.Cookie
	for _, cookie := range res.Cookies() {
		if cookie.Name == cookieName {
			started = cookie
		}
	}
	if started == nil || !started.HttpOnly || started.SameSite != http.SameSiteLaxMode || started.Path != "/ui/" || started.MaxAge != 12*60*60 {
		t.Fatalf("session cookie: %s", attributes(started))
	}
	if left := b.cookies(OIDCCallbackPath); len(left) != 1 || left[0].Name != cookieName {
		t.Errorf("after the sign-in: %s", attributes(left...))
	}
	if len(b.cookies("/mcp")) != 0 {
		t.Error("the session reaches /mcp")
	}
	res, body = b.get(page)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("page: %d", res.StatusCode)
	}
	shows(t, body, "Check the bracket.", `<button type="submit" title="ada.reader">`)
	hides(t, body, ">ada.reader<")

	// Who is signed in goes straight to the page.
	if at := b.redirect(oidcPath + "?next=" + url.QueryEscape(page)); at != page {
		t.Errorf("start with a session: led to %s", target(at))
	}
	// The key form still works beside it.
	form, err := s.reader().client.PostForm(s.server.URL+"/ui/login", url.Values{"key": {testKey}})
	if err != nil {
		t.Fatalf("sign-in with the key: %s", failure(err))
	}
	form.Body.Close()
	if form.StatusCode != http.StatusSeeOther || len(form.Cookies()) != 1 {
		t.Errorf("sign-in with the key: %d", form.StatusCode)
	}
}

func TestOIDCCodeWorksOnce(t *testing.T) {
	s := newSite(t)
	b := s.reader()
	callback := b.callback(oidcPage)
	flow := b.cookies(OIDCCallbackPath)
	if at := b.redirect(callback); at != oidcPage {
		t.Fatalf("sign-in led to %s", target(at))
	}
	// A copy of the cookie does not revive the code.
	other := s.reader()
	other.refused("replay without the flow", callback, refusedState, noticeState)
	other.client.Jar.SetCookies(mustParse(t, s.server.URL+OIDCCallbackPath), []*http.Cookie{{Name: flow[0].Name, Value: flow[0].Value, Path: oidcPath}})
	other.refused("replay of code and flow", callback, refusedExchange, noticeFailed)
}

func mustParse(t failer, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(target(raw))
	}
	return u
}

func TestOIDCTokenRules(t *testing.T) {
	s := newSite(t)
	s.options.OIDC.Group = "readers"
	set := func(name string, value any) func(jwt.MapClaims) {
		return func(c jwt.MapClaims) {
			if value == nil {
				delete(c, name)
			} else {
				c[name] = value
			}
		}
	}
	past := time.Now().Add(-time.Hour).Unix()
	client := s.provider.ClientID
	for name, tc := range map[string]struct {
		id, access func(jwt.MapClaims)
		foreignID  bool
		foreign    bool
		reason     string // empty admits
	}{
		"a member":                          {},
		"ID token for several clients":      {id: set("aud", []string{client, "other"})},
		"ID token without at_hash":          {id: set("at_hash", nil)},
		"ID token without azp":              {id: set("azp", nil)},
		"ID token for another client":       {id: set("aud", "other"), reason: refusedIDToken},
		"ID token of another issuer":        {id: set("iss", "https://id.example.net"), reason: refusedIDToken},
		"ID token authorized for another":   {id: set("azp", "other"), reason: refusedIDToken},
		"several clients without azp":       {id: func(c jwt.MapClaims) { c["aud"] = []string{client, "other"}; delete(c, "azp") }, reason: refusedIDToken},
		"ID token of another sign-in":       {id: set("nonce", "other"), reason: refusedIDToken},
		"ID token without nonce":            {id: set("nonce", nil), reason: refusedIDToken},
		"expired ID token":                  {id: set("exp", past), reason: refusedIDToken},
		"ID token of another access token":  {id: set("at_hash", "b3RoZXI"), reason: refusedIDToken},
		"ID token with a foreign signature": {foreignID: true, reason: refusedIDToken},
		"access token for another audience": {access: set("aud", "https://other.example.org"), reason: refusedAccessToken},
		"access token for the client only":  {access: set("aud", client), reason: refusedAccessToken},
		"access token without audience":     {access: set("aud", nil), reason: refusedAccessToken},
		"access token of another issuer":    {access: set("iss", "https://id.example.net"), reason: refusedAccessToken},
		"expired access token":              {access: set("exp", past), reason: refusedAccessToken},
		"foreign access token":              {foreign: true, reason: refusedAccessToken},
		"access token without scopes":       {access: set("scope", nil), reason: refusedScope},
		"access token with other scopes":    {access: set("scope", "openid kb.reader"), reason: refusedScope},
		"no groups":                         {access: set("groups", nil), reason: refusedGroup},
		"other groups":                      {access: set("groups", []string{"writers", "Readers", "readers-old"}), reason: refusedGroup},
		"group in the ID token only":        {id: set("groups", []string{"readers"}), access: set("groups", nil), reason: refusedGroup},
	} {
		s.restart(nil) // each case has the limit of failures to itself
		s.provider.EditIDToken = tc.id
		s.provider.EditAccessToken = func(c jwt.MapClaims) {
			c["groups"] = []string{"staff", "readers"}
			if tc.access != nil {
				tc.access(c)
			}
		}
		s.provider.ForeignIDToken, s.provider.ForeignAccessToken = tc.foreignID, tc.foreign
		b := s.reader()
		callback := b.callback(oidcPage)
		if tc.reason == "" {
			if at := b.redirect(callback); at != oidcPage || !b.signedIn() {
				t.Errorf("%s: the sign-in led to %s", name, target(at))
			}
			continue
		}
		notice := noticeForbidden
		if tc.reason == refusedIDToken {
			notice = noticeFailed
		}
		b.refused(name, callback, tc.reason, notice)
	}
}

// tellAuthTime makes the ID token state value as auth_time, or leave it out if
// value is nil.
func (s *site) tellAuthTime(value any) {
	s.provider.EditIDToken = func(c jwt.MapClaims) {
		if value == nil {
			delete(c, "auth_time")
			return
		}
		c["auth_time"] = value
	}
}

// Nobody asked for auth_time, so nothing in it matters.
func TestOIDCSignInIgnoresAuthTimeWithoutKeys(t *testing.T) {
	s := newSite(t)
	now := time.Now().Unix()
	for name, value := range map[string]any{
		"absent": nil, "whole": now, "fraction": float64(now) + 0.5, "text": "yesterday", "object": map[string]any{"at": now},
		"future": now + 3600, "negative": -1, "beyond int64": json.Number("1e30"), "beyond float64": json.Number("1e999"),
	} {
		s.tellAuthTime(value)
		b := s.reader()
		if at := b.redirect(b.callback(oidcPage)); at != oidcPage || !b.signedIn() {
			t.Errorf("%s: the sign-in led to %s", name, target(at))
		}
	}
}

func TestOIDCStateBelongsToTheBrowser(t *testing.T) {
	s := newSite(t)
	edit := func(raw string, change func(url.Values)) string {
		u := mustParse(t, raw)
		q := u.Query()
		change(q)
		u.RawQuery = q.Encode()
		return u.String()
	}
	b := s.reader()
	b.refused("another state", edit(b.callback(oidcPage), func(q url.Values) { q.Set("state", "other") }), refusedState, noticeState)
	b.refused("no state", edit(b.callback(oidcPage), func(q url.Values) { q.Del("state") }), refusedState, noticeState)
	b = s.reader()
	victim := s.reader()
	victim.callback(oidcPage)
	victim.refused("a link made by somebody else", b.callback(oidcPage), refusedState, noticeState)
	if n := s.provider.Calls("/token"); n != 0 {
		t.Errorf("%d codes were exchanged", n)
	}

	b = s.reader()
	late := b.callback(oidcPage)
	s.ahead.Store(int64(flowTTL + time.Second))
	b.refused("too late", late, refusedState, noticeState)
	s.ahead.Store(0)

	b.refused("no code", edit(b.callback(oidcPage), func(q url.Values) { q.Del("code") }), refusedProvider, noticeFailed)
	b.refused("another issuer", edit(b.callback(oidcPage), func(q url.Values) { q.Set("iss", "https://id.example.net") }), refusedProvider, noticeFailed)
	denied := edit(b.callback(oidcPage), func(q url.Values) {
		q.Del("code")
		q.Set("error", "access_denied")
		q.Set("error_description", "description-marker")
	})
	// The requested page survives a refusal, the answer of the provider does not.
	if at := b.redirect(denied); at != loginPath+"?next="+url.QueryEscape(oidcPage)+"&refused="+refusedProvider {
		t.Errorf("after a refusal: led to %s", target(at))
	}
	b.refused("a second answer to one state", denied, refusedState, noticeState)
	// RFC 9207 is optional for a provider.
	if at := b.redirect(edit(b.callback(oidcPage), func(q url.Values) { q.Del("iss") })); at != oidcPage {
		t.Errorf("without iss: led to %s", target(at))
	}
}

// A flow cookie is no session and a session no flow, though one key seals both.
func TestOIDCCookiesAreNotInterchangeable(t *testing.T) {
	s := newSite(t)
	b := s.reader()
	callback := b.callback(oidcPage)
	flow := b.cookies(OIDCCallbackPath)[0]
	b.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: cookieName, Value: flow.Value, Path: "/ui/"}})
	if b.signedIn() {
		t.Error("a flow cookie opened a page")
	}
	signed := s.reader().signIn()
	other := s.reader()
	other.client.Jar.SetCookies(mustParse(t, s.server.URL+OIDCCallbackPath), []*http.Cookie{{Name: flow.Name, Value: signed.cookies("/ui/")[0].Value, Path: oidcPath}})
	other.refused("a session as flow", callback, refusedState, noticeState)
}

func TestOIDCSeveralTabs(t *testing.T) {
	s := newSite(t)
	b := s.reader()
	pages := []string{oidcPage, "/ui/r/handbook/packing.md"}
	first, second := b.callback(pages[0]), b.callback(pages[1])
	if at := b.redirect(second); at != pages[1] {
		t.Errorf("second tab: led to %s", target(at))
	}
	if at := b.redirect(first); at != pages[0] {
		t.Errorf("first tab: led to %s", target(at))
	}
	b = s.reader()
	for range 3 * maxFlows {
		b.callback(oidcPage)
		if n := len(b.cookies(OIDCCallbackPath)); n > maxFlows {
			t.Fatalf("%d open sign-ins", n)
		}
	}
	b.signIn()
}

func TestOIDCReturnStaysLocal(t *testing.T) {
	s := newSite(t)
	for i, next := range []string{"https://evil.example/ui/", "//evil.example/ui/", `/ui/\evil.example`, "/ui/../mcp", "/mcp",
		"javascript:alert(1)", "/ui/login", oidcPath, OIDCCallbackPath + "?code=x", ""} {
		b := s.reader()
		if at := b.redirect(b.callback(next)); at != "/ui/" {
			t.Errorf("address %d, %s, led to %s", i+1, target(next), target(at))
		}
	}
	// The section cannot leave the fragment.
	b := s.reader()
	at := b.redirect(b.redirect(b.redirect(oidcPath + "?next=" + url.QueryEscape(oidcPage) + "&section=" + url.QueryEscape("a%0d%0aSet-Cookie: x\"<b>"))))
	if u := mustParse(t, at); u.Path != oidcPage || u.Host != "" || strings.ContainsAny(at, "\r\n\"<> ") {
		t.Errorf("section: led to %s, unsafe characters %t", target(at), strings.ContainsAny(at, "\r\n\"<> "))
	}
}

// letters is text which does not repeat, so that it compresses badly.
func letters(random *rand.Rand, n int, first, last rune) string {
	out := make([]rune, n)
	for i := range out {
		out[i] = first + rune(random.IntN(int(last-first)))
	}
	return string(out)
}

// Every address which the interface itself makes comes back whole.
func TestOIDCReturnsToLongAddresses(t *testing.T) {
	s := newSite(t)
	random := rand.New(rand.NewPCG(1, 2))
	chinese, emoji := letters(random, maxQueryRunes, 0x4e00, 0x9fa5), letters(random, maxQueryRunes, 0x1f300, 0x1f5ff)
	for name, tc := range map[string]struct{ page, section string }{
		"the same letter":  {"/ui/search?q=" + url.QueryEscape(strings.Repeat("文", maxQueryRunes)), ""},
		"Chinese search":   {"/ui/search?q=" + url.QueryEscape(chinese) + "&scope=research&repo=knowledge-base", ""},
		"emoji search":     {"/ui/search?q=" + url.QueryEscape(emoji) + "&scope=all", ""},
		"with a section":   {"/ui/search?q=" + url.QueryEscape(chinese), url.PathEscape(letters(random, 60, 0x4e00, 0x9fa5))},
		"Russian page":     {"/ui/r/handbook/" + url.PathEscape(letters(random, 100, 'а', 'я')) + "/" + url.PathEscape(letters(random, 100, 'а', 'я')) + ".md", url.PathEscape(letters(random, 150, 'а', 'я'))},
		"ASCII up to 1400": {"/ui/search?q=" + letters(random, 1380, 'A', 'Z'), ""},
	} {
		b := s.reader()
		res, _ := b.get(oidcPath + "?next=" + url.QueryEscape(tc.page) + "&section=" + url.QueryEscape(tc.section))
		headers := 0
		for key, values := range res.Header {
			for _, value := range values {
				headers += len(key) + len(value) + 4
			}
		}
		if flow := res.Cookies(); len(flow) != 1 || len(flow[0].Name)+len(flow[0].Value) > maxFlowCookie || headers > 4096-256 {
			t.Errorf("%s: %d cookies, %d bytes of headers", name, len(flow), headers)
		}
		if at := b.redirect(b.redirect(res.Header.Get("Location"))); at != withSection(tc.page, tc.section) {
			t.Errorf("%s: returned to %s", name, target(at))
		}
	}
	// Beyond the limits the page stays, then the start page is left.
	for name, tc := range map[string][2]string{
		"long query":         {oidcPage + "?x=" + strings.Repeat("a", maxReturn), oidcPage},
		"incompressible":     {oidcPage + "?x=" + letters(random, 3000, 'A', 'Z'), oidcPage},
		"long path":          {"/ui/r/handbook/" + strings.Repeat("a", maxReturn), "/ui/"},
		"just within limits": {oidcPage + "?x=" + strings.Repeat("a", maxReturn-len(oidcPage)-3), oidcPage + "?x=" + strings.Repeat("a", maxReturn-len(oidcPage)-3)},
	} {
		b := s.reader()
		if at := b.redirect(b.callback(tc[0])); at != tc[1] {
			t.Errorf("%s: returned to %s", name, target(at))
		}
	}
}

// The browser returns all cookies of the host in one line.
func TestOIDCCookiesFitOneHeader(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	for _, other := range []int{0, 3000, 5000, 6500} {
		s := newSite(t)
		b := s.reader()
		if other > 0 {
			b.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: "other", Value: strings.Repeat("x", other), Path: "/"}})
		}
		var callback, page string
		for range 2 * maxFlows {
			page = "/ui/search?q=" + letters(random, 1300, 'A', 'Z')
			callback = b.callback(page)
			line := 0
			for _, cookie := range b.cookies(OIDCCallbackPath) {
				line += cookieSize(cookie.Name, cookie.Value)
			}
			if line > maxCookieLine-sessionRoom {
				t.Fatalf("%d bytes of other cookies: a line of %d", other, line)
			}
		}
		want := page
		if other == 6500 {
			want = "/ui/search" // no room for the query, but the sign-in works
		}
		if at := b.redirect(callback); at != want {
			t.Errorf("%d bytes of other cookies: returned to %s", other, target(at))
		}
	}
	// The room left for a session holds the longest name.
	s := newSite(t)
	s.provider.Name = strings.Repeat("<", maxUserName)
	for _, cookie := range s.reader().signIn().cookies("/ui/") {
		if size := cookieSize(cookie.Name, cookie.Value); size > sessionRoom {
			t.Errorf("a session takes %d bytes", size)
		}
	}
}

// Without room for even the smallest cookie no sign-in starts: a proxy could
// refuse the way back.
func TestOIDCWithoutRoomForItsCookie(t *testing.T) {
	const reason, notice = "oidc_cookies", "too many cookies"
	others := func(b *reader, size int) {
		const name = "other"
		b.client.Jar.SetCookies(mustParse(b.t, b.server.URL), []*http.Cookie{{Name: name, Value: strings.Repeat("x", size-cookieSize(name, "")), Path: "/"}})
	}
	start := oidcPath + "?next=" + url.QueryEscape(oidcPage)
	s := newSite(t)
	flow := oidcFlow{Next: "/ui/", State: oauth2.GenerateVerifier(), Nonce: oauth2.GenerateVerifier(), Verifier: oauth2.GenerateVerifier(),
		Expires: time.Now().Add(flowTTL).Unix()}
	smallest, err := s.handler.Load().sealFlow(flow, maxFlowCookie)
	if err != nil {
		t.Fatal(err)
	}
	room := maxCookieLine - sessionRoom - cookieSize(flowCookieName(flow.State), smallest)

	// Exactly full: the sign-in works and arrives at the start page. A second
	// tab takes the place of the first.
	b := s.reader()
	others(b, room)
	first, second := b.callback(oidcPage), b.callback(oidcPage)
	line := sessionRoom
	for _, cookie := range b.cookies(OIDCCallbackPath) {
		line += cookieSize(cookie.Name, cookie.Value)
	}
	if line != maxCookieLine {
		t.Errorf("a line of %d bytes", line)
	}
	b.refused("replaced tab", first, refusedState, noticeState)
	if at := b.redirect(second); at != "/ui/" || !b.signedIn() {
		t.Errorf("full line: returned to %s", target(at))
	}

	// One byte more: back to the form. Open sign-ins and foreign cookies are
	// left alone.
	b = s.reader()
	open := b.callback(oidcPage)
	others(b, room+1)
	before := len(b.cookies(OIDCCallbackPath))
	res, _ := b.get(start + "&section=inspection")
	if set := res.Cookies(); len(set) != 0 {
		t.Errorf("refused sign-in changed cookies: %s", attributes(set...))
	}
	form := res.Header.Get("Location")
	if at := mustParse(t, form); at.Path != loginPath || at.Query().Get("next") != oidcPage || at.Fragment != "inspection" {
		t.Fatalf("refused sign-in led to %s", target(form))
	}
	b.refused("no room", start, reason, notice)
	if n := len(b.cookies(OIDCCallbackPath)); n != before {
		t.Errorf("%d cookies, had %d", n, before)
	}
	if at := b.redirect(open); at != oidcPage {
		t.Errorf("open sign-in returned to %s", target(at))
	}

	// The form still takes the key.
	b = s.reader()
	others(b, maxCookieLine)
	b.refused("far too many", start, reason, notice)
	_, body := b.get(form)
	shows(t, body, `id="oidc"`, `id="key"`, "private window")
	posted, err := b.client.PostForm(mustParse(t, s.server.URL).ResolveReference(mustParse(t, form)).String(), url.Values{"key": {testKey}})
	if err != nil {
		t.Fatalf("sign-in by key: %s", failure(err))
	}
	posted.Body.Close()
	if posted.StatusCode != http.StatusSeeOther || !b.signedIn() {
		t.Errorf("sign-in by key: %d", posted.StatusCode)
	}

	// The line counts as it is sent, also a cookie which net/http cannot parse.
	r := httptest.NewRequest(http.MethodGet, start, nil)
	r.Header.Set("Cookie", `prefs={"a":"`+strings.Repeat("x", maxCookieLine)+`"}`)
	w := httptest.NewRecorder()
	s.handler.Load().ServeHTTP(w, r)
	if at := w.Header().Get("Location"); !strings.HasPrefix(at, loginPath+"?") || len(w.Result().Cookies()) != 0 {
		t.Errorf("unparsed cookie: led to %s, %s", target(at), attributes(w.Result().Cookies()...))
	}

	r = httptest.NewRequest(http.MethodGet, loginPath+"?"+refusedParam+"="+reason, nil)
	r.Header.Set("Accept-Language", "ru")
	w = httptest.NewRecorder()
	s.handler.Load().ServeHTTP(w, r)
	shows(t, w.Body.String(), "приватное окно", "cookie этого сайта")
}

func TestOIDCProviderFailures(t *testing.T) {
	s := newSite(t)
	down := func(path string, status int) {
		s.provider.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != path {
				return false
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "answer-marker")
			return true
		}
	}
	b := s.reader()
	start := oidcPath + "?next=" + url.QueryEscape(oidcPage)
	down(oidctest.DiscoveryPath, http.StatusBadGateway)
	b.refused("no discovery", start, refusedUnavailable, noticeDown)
	calls := s.provider.Calls(oidctest.DiscoveryPath)
	s.provider.Intercept = nil
	// The provider gets a pause and is then found without a restart.
	b.refused("in the pause", start, refusedUnavailable, noticeDown)
	if n := s.provider.Calls(oidctest.DiscoveryPath); n != calls {
		t.Errorf("%d requests in the pause", n-calls)
	}
	s.ahead.Store(int64(providerRetry + time.Second))
	callback := b.callback(oidcPage)
	down("/token", http.StatusInternalServerError)
	b.refused("no token endpoint", callback, refusedUnavailable, noticeDown)
	s.provider.Intercept = nil

	// The client secret does not follow a redirect.
	callback = b.callback(oidcPage)
	followed := false
	s.provider.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		followed = followed || r.URL.Path == "/elsewhere"
		if r.URL.Path == "/token" {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}
		return r.URL.Path == "/token" || r.URL.Path == "/elsewhere"
	}
	b.refused("a redirecting token endpoint", callback, refusedExchange, noticeFailed)
	if followed {
		t.Error("the redirect was followed")
	}
	s.provider.Intercept = nil
	b.signIn()
	if n := s.provider.Calls(oidctest.DiscoveryPath); n != calls+1 {
		t.Errorf("the provider was discovered %d times", n-calls)
	}

	// Discovery which speaks for another issuer is not believed.
	s.restart(func(o *Options) { o.OIDC.Issuer = strings.Replace(s.provider.Issuer, "127.0.0.1", "localhost", 1) })
	s.reader().refused("another issuer", start, refusedUnavailable, noticeDown)
}

func TestOIDCClientAuthentication(t *testing.T) {
	for _, methods := range [][]string{{"client_secret_basic"}, {"client_secret_post"}, {"private_key_jwt", "client_secret_post"}} {
		s := newSite(t)
		s.provider.AuthMethods = methods
		s.reader().signIn()
		if n := s.provider.Calls("/token"); n != 1 {
			t.Errorf("%v: %d token requests", methods, n)
		}
	}
	s := newSite(t)
	s.provider.ClientSecret = "rotated"
	b := s.reader()
	b.refused("a wrong client secret", b.callback(oidcPage), refusedExchange, noticeFailed)
}

func TestOIDCFailuresAreLimited(t *testing.T) {
	s := newSite(t)
	for range 2 * loginBurst {
		s.reader().signIn()
	}
	s.provider.EditAccessToken = func(c jwt.MapClaims) { c["aud"] = "other" }
	b := s.reader()
	for range loginBurst {
		b.refused("failure", b.callback(oidcPage), refusedAccessToken, noticeForbidden)
	}
	calls := s.provider.Calls("/token")
	b.refused("after the burst", b.callback(oidcPage), refusedLimit, "Too many failed attempts.")
	if s.provider.Calls("/token") != calls {
		t.Error("the provider was asked beyond the limit")
	}
}

func TestOIDCSecureCookies(t *testing.T) {
	s := newSite(t)
	s.provider.RedirectURL = "https://kb.example.org" + OIDCCallbackPath
	s.restart(func(o *Options) { o.OIDC.RedirectURL = s.provider.RedirectURL })
	// The proxy ends TLS, names no scheme and calls the server on loopback.
	serve := func(target string, cookies ...*http.Cookie) *http.Response {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Host = "127.0.0.1:8000"
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		s.handler.Load().ServeHTTP(w, r)
		return w.Result()
	}
	start := serve(oidcPath)
	flow := start.Cookies()
	callback := mustParse(t, s.reader().redirect(start.Header.Get("Location")))
	done := serve(callback.RequestURI(), flow...)
	if at := done.Header.Get("Location"); callback.Host != "kb.example.org" || at != "/ui/" {
		t.Fatalf("callback %s, public host %t, led to %s", target(callback.String()), callback.Host == "kb.example.org", target(at))
	}
	all := append(flow, done.Cookies()...)
	if len(all) != 3 {
		t.Fatal(attributes(all...))
	}
	for _, c := range all {
		if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Domain != "" {
			t.Error(attributes(c))
		}
	}
}

func TestOIDCNotConfigured(t *testing.T) {
	b := visit(t, Options{})
	body := b.get("/ui/login?refused=" + refusedGroup).Body.String()
	shows(t, body, `name="key"`)
	hides(t, body, "oidc", "single sign-on", noticeForbidden)
	for _, path := range []string{oidcPath, OIDCCallbackPath + "?code=x&state=y"} {
		w := b.get(path)
		if at := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.HasPrefix(at, loginPath+"?next=") || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: status %d, led to %s, %s", target(path), w.Code, target(at), attributes(w.Result().Cookies()...))
		}
	}
	b.signIn()
	hides(t, b.get(oidcPage).Body.String(), `class="user"`, `class="account"`)
	if w := b.get(oidcPath); w.Code != http.StatusNotFound {
		t.Errorf("route without the setting: %d", w.Code)
	}
	open := visit(t, Options{Open: true})
	if w := open.get(oidcPage); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `class="user"`) {
		t.Errorf("open interface: %d", w.Code)
	}
}

func TestOIDCWithoutAPIKey(t *testing.T) {
	s := newSite(t)
	s.restart(func(o *Options) { o.APIKey = "" })
	b := s.reader()
	_, body := b.get("/ui/login")
	shows(t, body, `id="oidc"`)
	hides(t, body, `name="key"`, "No sign-in method")
	res, err := b.client.PostForm(s.server.URL+"/ui/login", url.Values{"key": {""}})
	if err != nil {
		t.Fatalf("empty key: %s", failure(err))
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || len(res.Cookies()) != 0 {
		t.Errorf("empty key: %d", res.StatusCode)
	}
	b.signIn()
}

func TestOIDCOptionsAreChecked(t *testing.T) {
	for name, change := range map[string]func(*OIDCOptions){
		"issuer":   func(o *OIDCOptions) { o.Issuer = "" },
		"client":   func(o *OIDCOptions) { o.ClientID = "" },
		"secret":   func(o *OIDCOptions) { o.ClientSecret = "" },
		"rules":    func(o *OIDCOptions) { o.Authorize = nil },
		"redirect": func(o *OIDCOptions) { o.RedirectURL = "https://kb.example.org/" },
	} {
		o := OIDCOptions{Issuer: "https://id.example.org", ClientID: "ui", ClientSecret: "secret-marker",
			RedirectURL: "https://kb.example.org" + OIDCCallbackPath, Authorize: func(string) (*auth.Claims, error) { return nil, nil }}
		change(&o)
		if _, err := New(Options{Source: handbook(), OIDC: &o}); err == nil || strings.Contains(err.Error(), "secret-marker") {
			t.Errorf("%s: refused %t, or the error holds the client secret", name, err != nil)
		}
	}
}

// A session lasts while the rules which admitted its reader are the same.
func TestOIDCSessionsFollowTheSettings(t *testing.T) {
	s := newSite(t)
	s.provider.EditAccessToken = func(c jwt.MapClaims) { c["groups"] = []string{"readers"} }
	b := s.reader().signIn()
	for name, tc := range map[string]struct {
		change func(*Options)
		keeps  bool
	}{
		"restart":       {nil, true},
		"client secret": {func(o *Options) { o.OIDC.ClientSecret = "rotated" }, true},
		"API key":       {func(o *Options) { o.APIKey = "another-synthetic-key" }, true},
		"group":         {func(o *Options) { o.OIDC.Group = "readers" }, false},
		"client":        {func(o *Options) { o.OIDC.ClientID = "other" }, false},
		"issuer":        {func(o *Options) { o.OIDC.Issuer = "https://id.example.net" }, false},
		"audience":      {func(o *Options) { o.OIDC.Audience = "other" }, false},
		"scopes":        {func(o *Options) { o.OIDC.Scopes = []string{testScope, "more"} }, false},
		"switched off":  {func(o *Options) { o.OIDC = nil }, false},
		"session key":   {func(o *Options) { o.SessionKey = strings.Repeat("k", MinSessionKeyLength) }, false},
	} {
		s.restart(tc.change)
		if b.signedIn() != tc.keeps {
			t.Errorf("%s: session kept %v", name, !tc.keeps)
		}
	}
	s.restart(nil)
	s.ahead.Store(int64(DefaultSessionTTL + time.Second))
	if b.signedIn() {
		t.Error("the session outlived its time")
	}
	s.ahead.Store(0)

	// Sessions of the key survive the arrival of the other method.
	old := visit(t, Options{}).signIn()
	r := httptest.NewRequest(http.MethodGet, oidcPage, nil)
	r.AddCookie(old.cookie)
	w := httptest.NewRecorder()
	s.handler.Load().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("session of the key: %d", w.Code)
	}
}

func TestOIDCSpeaksRussian(t *testing.T) {
	s := newSite(t)
	r := httptest.NewRequest(http.MethodGet, "/ui/login?refused="+refusedGroup, nil)
	r.Header.Set("Accept-Language", "ru")
	w := httptest.NewRecorder()
	s.handler.Load().ServeHTTP(w, r)
	dictionaries, err := loadDictionaries()
	if err != nil {
		t.Fatal(err)
	}
	shows(t, w.Body.String(), dictionaries["ru"]["login_oidc"], dictionaries["ru"]["login_oidc_forbidden"])
	// Every reason has a text, an unknown one is not repeated.
	for reason, notice := range oidcNotices {
		if dictionaries["en"][notice] == "" {
			t.Errorf("%s has no text", reason)
		}
	}
	_, body := s.reader().get("/ui/login?refused=reason-marker")
	hides(t, body, "reason-marker", `role="alert"`)
}

// Without personal keys there is no Profile link, so the button to sign out
// tells who is signed in.
func TestOIDCReaderNameWithoutProfile(t *testing.T) {
	s := newSite(t)
	s.provider.EditIDToken = func(c jwt.MapClaims) { c["name"] = "Ada Lovelace" }
	_, body := s.reader().signIn().get(oidcPage)
	shows(t, body, `<button type="submit" title="Ada Lovelace">`)
	hides(t, body, `class="account"`, ">Ada Lovelace<")
}

func TestOIDCReaderName(t *testing.T) {
	s, _, _ := newKeySite(t)
	s.provider.EditIDToken = func(c jwt.MapClaims) { c["name"] = "Ada Lovelace" }
	_, body := s.reader().signIn().get(oidcPage)
	shows(t, body, `class="account" href="/ui/profile" title="Ada Lovelace" aria-label="Profile"`)
	hides(t, body, "ada.reader", ">Ada Lovelace<", `class="user"`)

	s.provider.EditIDToken = func(c jwt.MapClaims) { c["name"] = `<script>alert("x")</script>` }
	_, body = s.reader().signIn().get(oidcPage)
	shows(t, body, `title="&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;"`)
	hides(t, body, "<script>alert")

	for _, claim := range []any{"  ", []string{"Ada Lovelace"}} {
		s.provider.EditIDToken = func(c jwt.MapClaims) { c["name"] = claim }
		_, body = s.reader().signIn().get(oidcPage)
		shows(t, body, `class="account" href="/ui/profile" title="ada.reader" aria-label="Profile"`)
		hides(t, body, ">ada.reader<")
	}

	s.provider.EditIDToken = nil
	s.provider.Name = ""
	_, body = s.reader().signIn().get(oidcPage)
	shows(t, body, `class="account" href="/ui/profile" title="Single sign-on" aria-label="Profile"`)
	for in, want := range map[string]string{
		" ada ":                     "ada",
		"a\u202eb\x00\nc":           "abc",
		strings.Repeat("ю", 64):     strings.Repeat("ю", 64),
		strings.Repeat("ю", 65):     strings.Repeat("ю", 63) + "…",
		"\t\n":                      "",
		"ada.reader@example.org":    "ada.reader@example.org",
		"Ada  Lovelace\u2066\u2069": "Ada  Lovelace",
	} {
		if got := displayName(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestOIDCLogsHoldNoSecrets(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	s := newSite(t)
	s.provider.Name = "name-marker"
	b := s.reader()
	var private []string
	keep := func(callback string) string {
		q := mustParse(t, callback).Query()
		private = append(private, q.Get("state"), q.Get("code"))
		for _, cookie := range b.cookies(OIDCCallbackPath) {
			private = append(private, cookie.Value)
		}
		return callback
	}
	// Every kind of failure, then a success.
	callback := keep(b.callback(oidcPage))
	b.redirect(strings.Replace(callback, "code=", "error=error-marker&code=", 1))
	b.redirect(callback)
	for _, edit := range []func(){
		func() { s.provider.EditIDToken = func(c jwt.MapClaims) { c["nonce"] = "nonce-marker" } },
		func() { s.provider.EditAccessToken = func(c jwt.MapClaims) { c["aud"] = "audience-marker" } },
		func() { s.provider.EditAccessToken = func(c jwt.MapClaims) { c["scope"] = "scope-marker" } },
		func() { s.provider.ClientSecret = "rotated" },
	} {
		edit()
		b.redirect(keep(b.callback(oidcPage)))
		s.provider.EditIDToken, s.provider.EditAccessToken = nil, nil
	}
	s.provider.ClientSecret = s.options.OIDC.ClientSecret
	callback = keep(b.callback(oidcPage))
	s.provider.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "answer-marker", http.StatusBadGateway)
		return true
	}
	b.redirect(callback)
	s.provider.Intercept = nil
	b.redirect(keep(b.callback(oidcPage)))
	if !b.signedIn() {
		t.Fatal("not signed in")
	}
	for _, cookie := range b.cookies("/ui/") {
		private = append(private, cookie.Value)
	}
	private = append(private, s.provider.Issued()...)
	private = append(private, s.options.OIDC.ClientSecret, testSecret, testKey, "-marker")
	if len(private) < 25 || slices.Contains(private, "") {
		t.Fatalf("%d private values", len(private))
	}
	out := logs.String()
	shows(t, out, `msg="web sign-in" method=oidc`)
	for _, reason := range []string{refusedState, refusedProvider, refusedIDToken, refusedAccessToken, refusedScope, refusedExchange, refusedUnavailable} {
		shows(t, out, "reason="+reason)
	}
	hides(t, out, private...)
}
