package webui

import (
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/vibak-mutant/vedasila/internal/personalkey"
)

// line is what the browser sends as cookies to the callback, and how many
// sign-ins are among them.
func (b *reader) line() (size, flows int) {
	for _, cookie := range b.cookies(OIDCCallbackPath) {
		size += cookieSize(cookie.Name, cookie.Value)
		if strings.HasPrefix(cookie.Name, flowCookiePrefix) {
			flows++
		}
	}
	return size, flows
}

// longestForm fills the form so that its request takes the largest cookie.
func (b *reader) longestForm() url.Values {
	b.t.Helper()
	form := b.form()
	form.Set("name", strings.Repeat("<", personalkey.MaxNameRunes)) // six bytes each in JSON
	form.Set("days", "365")
	return form
}

// Sign-ins which wait in other tabs and cookies of other applications count for
// a new key as for a sign-in: the way back fits one header line.
func TestProfileCookiesFitOneHeader(t *testing.T) {
	random := rand.New(rand.NewPCG(5, 6))
	for _, other := range []int{0, 500, 3000, 5000, 6500} {
		s, service, _ := newKeySite(t)
		b := s.reader().signIn()
		if other > 0 {
			b.client.Jar.SetCookies(mustParse(t, s.server.URL), []*http.Cookie{{Name: "other", Value: strings.Repeat("x", other), Path: "/"}})
		}
		for range maxFlows {
			next := "/ui/search?q=" + letters(random, 1300, 'A', 'Z')
			b.redirect(oidcPath + "?" + url.Values{freshParam: {"1"}, "next": {next}}.Encode())
		}
		_, before := b.line()
		authorize, res, body := b.confirm(b.longestForm())
		size, flows := b.line()
		if size > maxCookieLine || flows > maxFlows {
			t.Errorf("%d bytes of other cookies: a line of %d with %d sign-ins", other, size, flows)
		}
		if other == 6500 { // no room for the request
			if authorize != "" || res.StatusCode != http.StatusBadRequest || flows != before || s.keys(service) != 0 {
				t.Errorf("%d bytes of other cookies: %s", other, answered(res, body))
			}
			s.tells(body, noticeNoCookieRoom)
			continue
		}
		if authorize == "" {
			t.Errorf("%d bytes of other cookies: %s", other, answered(res, body))
			continue
		}
		if res, body := b.get(b.redirect(authorize)); !shownKey.MatchString(body) {
			t.Errorf("%d bytes of other cookies: %s", other, answered(res, body))
		}
	}
}

// The last byte decides, and a request which does not fit leaves the open
// sign-ins alone.
func TestProfileRequestNeedsRoomForItsCookie(t *testing.T) {
	s, service, _ := newKeySite(t)
	sealed, err := s.handler.Load().sealFlow(oidcFlow{
		State: keyState + oauth2.GenerateVerifier(), Nonce: oauth2.GenerateVerifier(), Verifier: oauth2.GenerateVerifier(),
		Expires: time.Now().Add(flowTTL).Unix(),
		Key: &keyRequest{
			Session: strings.Repeat("0", 64), ID: strings.Repeat("A", 26), Days: 365,
			Name: strings.Repeat("<", personalkey.MaxNameRunes), Scopes: personalkey.DefaultScopes(),
		},
	}, maxFlowCookie)
	if err != nil {
		t.Fatal("the cookie of a request could not be sealed")
	}
	room := cookieSize(keyFlowCookie, sealed)

	b := s.reader().signIn()
	b.leave(room)
	if res, body := b.create(b.longestForm()); !shownKey.MatchString(body) {
		t.Errorf("exactly full: %s", answered(res, body))
	}

	b = s.reader().signIn()
	open := b.redirect(b.redirect(signInAddress))
	b.leave(room - 1)
	keys := s.keys(service)
	authorize, res, body := b.confirm(b.longestForm())
	if authorize != "" || res.StatusCode != http.StatusBadRequest || len(res.Cookies()) != 0 || s.keys(service) != keys {
		t.Errorf("one byte is missing: %s", answered(res, body))
	}
	s.tells(body, noticeNoCookieRoom)
	if at := b.redirect(open); at != profilePath {
		t.Errorf("the open sign-in led to %s", place(at))
	}
}

// A request sent again takes the place of the former one, not of a sign-in in
// another tab.
func TestProfileRequestReplacesOnlyItself(t *testing.T) {
	s, _, _ := newKeySite(t)
	b := s.reader().signIn()
	var tabs []string
	for range maxFlows - 1 {
		tabs = append(tabs, b.redirect(b.redirect(signInAddress)))
	}
	b.confirm(b.form())
	authorize, res, body := b.confirm(b.form())
	if authorize == "" {
		t.Fatalf("the second request: %s", answered(res, body))
	}
	if set := res.Cookies(); len(set) != 1 || set[0].Name != keyFlowCookie || set[0].MaxAge <= 0 {
		t.Errorf("the second request: %s", attributes(set...))
	}
	if res, body := b.get(b.redirect(authorize)); !shownKey.MatchString(body) {
		t.Errorf("the second request: %s", answered(res, body))
	}
	for i, callback := range tabs {
		if at := b.redirect(callback); at != profilePath {
			t.Errorf("tab %d led to %s", i+1, place(at))
		}
	}
}

// The form keeps the address it has in earlier releases, which only leads to
// where the open sign-ins are seen. Both addresses check the form alike.
func TestProfileFormKeepsItsAddress(t *testing.T) {
	s, service, _ := newKeySite(t)
	b := s.reader().signIn()
	form := b.form()
	res, body := b.post(keysPath, form)
	if res.StatusCode != http.StatusTemporaryRedirect || res.Header.Get("Location") != keyFlowPath || len(res.Cookies()) != 0 {
		t.Fatalf("the address of the form: %s", answered(res, body))
	}
	for _, address := range []string{keysPath, keyFlowPath} {
		for name, headers := range map[string][]string{
			"fetch metadata": {"Sec-Fetch-Site", "cross-site"}, "origin": {"Origin", "https://evil.example.org"},
		} {
			if res, _ := b.post(address, form, headers...); res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
				t.Errorf("%s, %s: %d", address, name, res.StatusCode)
			}
		}
		res, body := b.post(address, url.Values{"name": {"laptop"}, "days": {"30"}, "scope": {"read"}})
		if res.StatusCode != http.StatusForbidden || len(res.Cookies()) != 0 {
			t.Errorf("%s without a token: %s", address, answered(res, body))
		}
		s.tells(body, "key_form_expired")
		if res, _ := s.reader().post(address, form); res.StatusCode != http.StatusSeeOther || place(res.Header.Get("Location")) != loginPath {
			t.Errorf("%s without a session: %d", address, res.StatusCode)
		}
	}
	if s.keys(service) != 0 {
		t.Error("a refused form made a key")
	}
	if res, body := b.create(form); !shownKey.MatchString(body) {
		t.Errorf("the form: %s", answered(res, body))
	}
}
