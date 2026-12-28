package webui

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// reporter is the part of testing.T which the checks of the profile use.
type reporter interface {
	Helper()
	Errorf(format string, args ...any)
}

// shows reports each missing text without the page: a page of the profile holds
// the token of its form and, once, a new key.
func shows(t reporter, page string, wanted ...string) {
	t.Helper()
	for _, s := range wanted {
		if !strings.Contains(page, s) {
			t.Errorf("missing %q in %d bytes", s, len(page))
		}
	}
}

// hides reports only the position of a text which should be absent: the text
// may be a secret itself.
func hides(t reporter, page string, unwanted ...string) {
	t.Helper()
	for i, s := range unwanted {
		if strings.Contains(page, s) {
			t.Errorf("unwanted text %d of %d is in %d bytes", i+1, len(unwanted), len(page))
		}
	}
}

// answered describes an answer of the profile without its headers and text.
func answered(res *http.Response, page string) string {
	return fmt.Sprintf("status %d, no-store %t, %d cookies, form %t, sign-in %t, new key %t, %d bytes",
		res.StatusCode, res.Header.Get("Cache-Control") == "no-store", len(res.Cookies()),
		formField.MatchString(page), againLink.MatchString(page), shownKey.MatchString(page), len(page))
}

// place is an address without its query, which can hold the code or the state of
// a sign-in.
func place(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return "an invalid address"
	}
	return u.Path
}

type recorder struct{ text strings.Builder }

func (*recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) { fmt.Fprintf(&r.text, format+"\n", args...) }

func TestProfileDiagnosticsHoldNoSecrets(t *testing.T) {
	const form, cookie, code = "synthetic-form-token", "synthetic-session", "synthetic-code"
	key := "vedasila_pat_" + strings.Repeat("a", 16) + "_" + strings.Repeat("b", 64)
	page := `<input name="form" value="` + form + `"><code id="new-key">` + key + `</code>`
	res := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Set-Cookie": {cookieName + "=" + cookie}}}

	var out recorder
	shows(&out, page, "absent text")
	hides(&out, page, "absent text", key, form)
	out.Errorf("%s", answered(res, page))
	out.Errorf("%s", place("/ui/login/oidc/callback?code="+code))
	got := out.text.String()
	for i, secret := range []string{key, key[len(key)-64:], form, cookie, code} {
		if strings.Contains(got, secret) {
			t.Errorf("the diagnostics hold secret %d", i+1)
		}
	}
	for _, wanted := range []string{`missing "absent text"`, "unwanted text 2 of 3", "unwanted text 3 of 3", "1 cookies", "new key true", "/ui/login/oidc/callback"} {
		if !strings.Contains(got, wanted) {
			t.Errorf("the diagnostics do not tell %q", wanted)
		}
	}
}

// A form is sent to a server which answers wrongly, and what the helper reports
// is read. A marker found there is named by its position only.
func TestProfilePostDiagnosticsHoldNoSecrets(t *testing.T) {
	const address, location, page, cookie, sent, field, header = "address-marker", "location-marker", "page-marker", "cookie-marker", "sent-marker", "field-marker", "header-marker"
	const path = "/ui/profile/keys/" + address + "/revoke"
	const noAnswer = "POST: no answer: "
	answer := func(status int, name, value string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: cookie, Path: "/"})
			w.Header().Set(name, value)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, page)
		}
	}
	leadsTo := func(to string) http.HandlerFunc { return answer(http.StatusSeeOther, "Location", to) }
	for name, tc := range map[string]struct {
		answer                  http.HandlerFunc
		address, header, wanted string
	}{
		"location with an open bracket": {leadsTo("http://[" + location), path, header, noAnswer},
		"location with a bad port":      {leadsTo("http://kb.example.org:" + location), path, header, noAnswer},
		"location with a bad escape":    {leadsTo("/ui/%zz" + location), path, header, noAnswer},
		"no answer":                     {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, path, header, noAnswer},
		"unreadable header":             {leadsTo("/ui/"), path, header + "\n", noAnswer},
		"unreadable address":            {leadsTo("/ui/"), "/ui/%zz" + address, header, "POST: no request: "},
		"answer cut short":              {answer(http.StatusOK, "Content-Length", "1000"), path, header, "POST: status 200, cut short after 11 bytes: "},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(tc.answer)
			server.Config.ErrorLog = log.New(io.Discard, "", 0)
			server.Start()
			defer server.Close()
			b := (&site{t: t, server: server}).reader()
			b.client.Jar.SetCookies(mustParse(t, server.URL), []*http.Cookie{{Name: "other", Value: sent, Path: "/"}})
			var out failures
			b.t = &out
			returned := false
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.post(tc.address, url.Values{"form": {field}}, "X-Test", tc.header)
				returned = true
			}()
			<-done
			if returned {
				t.Error("the helper accepted the answer")
			}
			got := out.text.String()
			for i, marker := range []string{address, location, page, cookie, sent, field, header, server.URL} {
				if strings.Contains(got, marker) {
					t.Errorf("the diagnostics hold marker %d", i+1)
				}
			}
			if !strings.Contains(got, tc.wanted) {
				t.Errorf("the diagnostics do not tell %q", tc.wanted)
			}
		})
	}
}
