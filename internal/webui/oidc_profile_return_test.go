package webui

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// flowSize is what the cookie of a sign-in takes which returns to next.
func (s *site) flowSize(state, next string) int {
	s.t.Helper()
	sealed, err := s.handler.Load().sealFlow(oidcFlow{
		State: state, Nonce: oauth2.GenerateVerifier(), Verifier: oauth2.GenerateVerifier(),
		Expires: time.Now().Add(flowTTL).Unix(), Next: next,
	}, maxFlowCookie)
	if err != nil {
		s.t.Fatal("the cookie of a sign-in could not be sealed")
	}
	return cookieSize(flowCookieName(state), sealed)
}

// leave fills the cookie line until only room bytes are left for a sign-in.
func (b *reader) leave(room int) {
	b.t.Helper()
	const name = "other"
	size := maxCookieLine - sessionRoom - room - cookieSize(name, "")
	b.client.Jar.SetCookies(mustParse(b.t, b.server.URL), []*http.Cookie{{Name: name, Value: strings.Repeat("x", size), Path: "/"}})
}

// session returns the value of the session cookie. It must not be printed.
func (b *reader) session() string {
	for _, cookie := range b.cookies("/ui/") {
		if cookie.Name == cookieName {
			return cookie.Value
		}
	}
	return ""
}

// cancel turns the answer of the provider into a refusal by the reader.
func cancel(t *testing.T, callback string) string {
	t.Helper()
	u := mustParse(t, callback)
	q := u.Query()
	q.Del("code")
	q.Set("error", "access_denied")
	u.RawQuery = q.Encode()
	return u.String()
}

// A new sign-in from the profile comes back there, also when other cookies leave
// room only for a cookie without the address.
func TestProfileReturnsWithAShortenedCookie(t *testing.T) {
	s, _, _ := newKeySite(t)
	state := freshState + oauth2.GenerateVerifier()
	short, whole := s.flowSize(state, "/ui/"), s.flowSize(state, profilePath)
	if short >= whole {
		t.Fatalf("no budget in between: %d and %d bytes", short, whole)
	}
	start := oidcPath + "?" + url.Values{freshParam: {"1"}, "next": {profilePath}}.Encode()
	for name, room := range map[string]int{
		"only the shortest fits": short,
		"one byte is missing":    whole - 1,
		"the address fits":       whole,
	} {
		begin := func() (b *reader, before, callback string) {
			b = s.reader().signIn()
			before = b.session()
			b.leave(room)
			callback = b.redirect(b.redirect(start))
			line := 0
			for _, cookie := range b.cookies(OIDCCallbackPath) {
				if cookie.Name != cookieName {
					line += cookieSize(cookie.Name, cookie.Value)
				}
			}
			if line > maxCookieLine-sessionRoom {
				t.Errorf("%s: a line of %d bytes", name, line)
			}
			return b, before, callback
		}

		b, before, callback := begin()
		if at := b.redirect(callback); at != profilePath {
			t.Errorf("%s: success led to %s", name, place(at))
		}
		if after := b.session(); after == "" || after == before {
			t.Errorf("%s: success started no new session", name)
		}

		b, before, callback = begin()
		at := b.redirect(b.redirect(cancel(t, callback)))
		if u := mustParse(t, at); u.Path != profilePath || u.Host != "" {
			t.Errorf("%s: cancelling led to %s", name, place(at))
		} else if res, body := b.get(at); res.StatusCode != http.StatusOK || !strings.Contains(body, noticeFailed) {
			t.Errorf("%s: cancelling shows no notice, status %d", name, res.StatusCode)
		}
		if before == "" || b.session() != before {
			t.Errorf("%s: cancelling changed the session", name)
		}
	}
}

// Only a new sign-in from the profile is led there. Any other loses its address
// as before, and without any room none starts.
func TestShortenedCookieOfOtherSignIns(t *testing.T) {
	s, _, _ := newKeySite(t)
	ordinary, fresh := oauth2.GenerateVerifier(), freshState+oauth2.GenerateVerifier()

	b := s.reader()
	b.leave(s.flowSize(ordinary, "/ui/"))
	if at := b.redirect(b.callback(profilePath)); at != "/ui/" {
		t.Errorf("ordinary sign-in led to %s", place(at))
	}

	b = s.reader().signIn()
	b.leave(s.flowSize(fresh, "/ui/"))
	again := oidcPath + "?" + url.Values{freshParam: {"1"}, "next": {oidcPage}}.Encode()
	if at := b.redirect(b.redirect(b.redirect(again))); at != "/ui/" {
		t.Errorf("new sign-in from another page led to %s", place(at))
	}

	b = s.reader().signIn()
	before := b.session()
	b.leave(s.flowSize(fresh, "") - 1)
	res, _ := b.get(oidcPath + "?" + url.Values{freshParam: {"1"}, "next": {profilePath}}.Encode())
	at := mustParse(t, res.Header.Get("Location"))
	if at.Path != loginPath || at.Query().Get("next") != profilePath || at.Query().Get(refusedParam) != refusedCookies {
		t.Error("a sign-in without room for its cookie was not refused")
	}
	if len(res.Cookies()) != 0 || b.session() != before {
		t.Error("a refused sign-in changed cookies")
	}
}
