package webui

import (
	"bytes"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/vibak-mutant/vedasila/internal/metrics"
)

func count(t *testing.T, counter prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := counter.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestSessionCookie(t *testing.T) {
	form := url.Values{"key": {testKey}}
	for _, tc := range []struct {
		name    string
		headers []string
		tls     bool
		secure  bool
	}{
		{name: "loopback over HTTP", headers: []string{"Origin", "http://127.0.0.1:8000"}},
		{name: "localhost over HTTP", headers: []string{"Host", "localhost:8000", "Origin", "http://localhost:8000"}},
		{name: "IPv6 loopback", headers: []string{"Host", "[::1]:8000"}},
		{name: "TLS", headers: []string{"Host", "kb.example.org"}, tls: true, secure: true},
		{name: "TLS proxy", headers: []string{"Host", "kb.example.org", "X-Forwarded-Proto", "https"}, secure: true},
		{name: "TLS proxy which rewrites the host", headers: []string{"Origin", "https://kb.example.org", "Sec-Fetch-Site", "same-origin"}, secure: true},
		{name: "another host without a scheme", headers: []string{"Host", "kb.example.org"}, secure: true},
	} {
		b := visit(t, Options{})
		r := httptest.NewRequest(http.MethodPost, "/ui/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Host = "127.0.0.1:8000"
		for i := 0; i+1 < len(tc.headers); i += 2 {
			if tc.headers[i] == "Host" {
				r.Host = tc.headers[i+1]
			} else {
				r.Header.Set(tc.headers[i], tc.headers[i+1])
			}
		}
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, r)
		cookies := w.Result().Cookies()
		if w.Code != http.StatusSeeOther || len(cookies) != 1 {
			t.Errorf("%s: %d", tc.name, w.Code)
			continue
		}
		c := cookies[0]
		if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/ui/" || c.Domain != "" || c.MaxAge != 12*60*60 || c.Secure != tc.secure {
			t.Errorf("%s: cookie %+v", tc.name, c)
		}
		if strings.Contains(c.Value, testKey) || strings.Contains(c.Value, "api_key") {
			t.Errorf("%s: readable cookie", tc.name)
		}
	}
}

func TestSignInRefusals(t *testing.T) {
	refused := func(b *browser, key string, status int, reason string, headers ...string) {
		t.Helper()
		before := count(t, metrics.UILoginFailures.WithLabelValues(reason))
		w := b.do(http.MethodPost, "/ui/login", url.Values{"key": {key}}, headers...)
		if w.Code != status || len(w.Result().Cookies()) != 0 || count(t, metrics.UILoginFailures.WithLabelValues(reason)) != before+1 {
			t.Errorf("%s: %d, counted %v", reason, w.Code, count(t, metrics.UILoginFailures.WithLabelValues(reason))-before)
		}
		if strings.Contains(w.Body.String(), key) && key != "" {
			t.Errorf("%s: the page repeats the key", reason)
		}
	}
	b := visit(t, Options{})
	refused(b, "wrong-key", 401, "invalid_key")
	refused(b, "", 401, "invalid_key")
	refused(b, testKey[:len(testKey)-1], 401, "invalid_key")
	refused(b, testKey, 403, "cross_origin", "Sec-Fetch-Site", "cross-site")
	refused(b, testKey, 403, "cross_origin", "Sec-Fetch-Site", "same-site")
	refused(b, testKey, 403, "cross_origin", "Origin", "https://evil.example")
	refused(b, testKey, 403, "cross_origin", "Origin", "null")
	refused(b, testKey, 403, "insecure", "Host", "kb.example.org", "Origin", "http://kb.example.org")
	// The key is accepted from the form only.
	if w := b.do(http.MethodPost, "/ui/login?key="+testKey, url.Values{}); w.Code != 401 {
		t.Errorf("key in the address: %d", w.Code)
	}
	if w := b.do(http.MethodGet, "/ui/login?key="+testKey, nil); len(w.Result().Cookies()) != 0 {
		t.Error("a GET request signed in")
	}
}

func TestGuessingIsLimited(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	b := visit(t, Options{now: func() time.Time { return now }})
	try := func(key, remote string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/ui/login", strings.NewReader(url.Values{"key": {key}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Host, r.RemoteAddr = "127.0.0.1:8000", remote
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, r)
		return w
	}
	// Correct keys cost nothing.
	for range 3 * loginBurst {
		if w := try(testKey, "192.0.2.1:1"); w.Code != 303 {
			t.Fatalf("correct key: %d", w.Code)
		}
	}
	for i := range loginBurst {
		if w := try("guess"+strconv.Itoa(i), "192.0.2.1:"+strconv.Itoa(i+1)); w.Code != 401 {
			t.Fatalf("guess %d: %d", i, w.Code)
		}
	}
	before := count(t, metrics.UILoginFailures.WithLabelValues("rate_limited"))
	w := try(testKey, "192.0.2.1:99")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || count(t, metrics.UILoginFailures.WithLabelValues("rate_limited")) != before+1 {
		t.Fatalf("after the burst even the right key waits: %d", w.Code)
	}
	if w := try(testKey, "192.0.2.2:1"); w.Code != 303 {
		t.Errorf("another client: %d", w.Code)
	}
	now = now.Add(loginRefill)
	if w := try(testKey, "192.0.2.1:100"); w.Code != 303 {
		t.Errorf("after the wait: %d", w.Code)
	}
	// Addresses of one IPv6 /64 share the limit.
	for range loginBurst {
		try("guess", "[2001:db8::1]:1")
	}
	if w := try("guess", "[2001:db8::2]:1"); w.Code != http.StatusTooManyRequests {
		t.Errorf("IPv6 neighbor: %d", w.Code)
	}
}

func TestLimiterIsBounded(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLoginLimiter(func() time.Time { return now })
	for i := range 2 * maxLoginClients {
		l.take("client-" + strconv.Itoa(i))
	}
	if len(l.clients) > maxLoginClients+1 {
		t.Fatalf("%d clients kept", len(l.clients))
	}
	now = now.Add(time.Hour)
	l.take("later")
	if len(l.clients) > maxLoginClients {
		t.Errorf("recovered clients kept: %d", len(l.clients))
	}
}

func TestReturnAfterSignIn(t *testing.T) {
	for next, want := range map[string]string{
		"":                                 "/ui/",
		"/ui/":                             "/ui/",
		"/ui/r/handbook/guides/a%20b.md":   "/ui/r/handbook/guides/a%20b.md",
		"/ui/r/handbook/guides/":           "/ui/r/handbook/guides/",
		"/ui/r/handbook/index.md?x=1":      "/ui/r/handbook/index.md?x=1",
		"/ui/r/a%2Fb/x.md":                 "/ui/r/a%2Fb/x.md",
		"/mcp":                             "/ui/",
		"/":                                "/ui/",
		"/uix":                             "/ui/",
		"/ui/../mcp":                       "/ui/",
		"/ui/%2e%2e/mcp":                   "/ui/",
		"/ui/r/%2E%2E/%2E%2E/metrics":      "/ui/",
		"/ui/./r":                          "/ui/",
		"//evil.example/ui/":               "/ui/",
		"https://evil.example/ui/":         "/ui/",
		"/ui/\\evil.example":               "/ui/",
		"/ui/%5C%5Cevil.example":           "/ui/",
		"javascript:alert(1)":              "/ui/",
		"ui/r/handbook/":                   "/ui/",
		"/ui/login":                        "/ui/",
		"/ui/login/oidc?next=/ui/":         "/ui/",
		"/ui/login/oidc/callback?code=x":   "/ui/",
		"/ui/r/x\r\nSet-Cookie: a=b":       "/ui/",
		"http:/ui/":                        "/ui/",
		"/ui/r/handbook/index.md#fragment": "/ui/r/handbook/index.md",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("%q: %q, want %q", next, got, want)
		}
	}
	b := visit(t, Options{})
	w := b.do(http.MethodPost, "/ui/login?next="+url.QueryEscape("https://evil.example/"), url.Values{"key": {testKey}})
	if w.Header().Get("Location") != "/ui/" {
		t.Errorf("open redirect: %q", w.Header().Get("Location"))
	}
	// The form posts to its own address, which keeps the section of the link.
	contains(t, b.get("/ui/login").Body.String(), "<form method=\"post\">\n<label for=\"key\">")
}

func TestSignOut(t *testing.T) {
	b := visit(t, Options{}).signIn()
	if w := b.do(http.MethodPost, "/ui/logout", url.Values{}, "Sec-Fetch-Site", "cross-site"); w.Code != 403 || len(w.Result().Cookies()) != 0 {
		t.Errorf("cross-site sign-out: %d", w.Code)
	}
	if w := b.get("/ui/logout"); w.Code != http.StatusNotFound || len(w.Result().Cookies()) != 0 {
		t.Errorf("GET sign-out: %d", w.Code)
	}
	w := b.do(http.MethodPost, "/ui/logout", url.Values{}, "Sec-Fetch-Site", "same-origin")
	cookies := w.Result().Cookies()
	if w.Code != 303 || w.Header().Get("Location") != "/ui/login" || len(cookies) != 1 {
		t.Fatalf("sign-out: %d", w.Code)
	}
	if c := cookies[0]; c.MaxAge >= 0 || c.Value != "" || c.Path != "/ui/" || c.Name != cookieName {
		t.Errorf("cookie not removed: %+v", c)
	}
}

func TestMetricsAndLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	source := handbook()
	source.files["handbook"]["docs/secret.md"] = "# Quartz\n\ncontent-marker\n"
	b := visit(t, Options{Source: source})
	// No record names the client, whatever says where it is.
	b.remote = "203.0.113.77:41234"
	b.header.Set("X-Forwarded-For", "198.51.100.88")
	requests := func(route string, code int) float64 {
		return count(t, metrics.UIRequests.WithLabelValues(route, strconv.Itoa(code)))
	}
	counted := map[string][2]any{"page": {200, "/ui/r/handbook/secret.md"}, "tree": {200, "/ui/tree/handbook/guides"}, "static": {200, "/ui/static/ui.css"}, "other": {404, "/ui/nothing"}}
	b.do(http.MethodPost, "/ui/login", url.Values{"key": {"wrong-key-marker"}})
	b.signIn()
	for route, tc := range counted {
		before := requests(route, tc[0].(int))
		b.get(tc[1].(string))
		if requests(route, tc[0].(int)) != before+1 {
			t.Errorf("route %s not counted", route)
		}
	}
	source.readErr = errors.New("remote-marker")
	before := requests("page", 503)
	b.get("/ui/r/handbook/secret.md")
	if requests("page", 503) != before+1 {
		t.Error("failed read not counted")
	}
	out := logs.String()
	contains(t, out, "web sign-in refused", "web sign-in", "web document unavailable")
	lacks(t, out, testKey, testSecret, "wrong-key-marker", b.cookie.Value, "content-marker", "Quartz", "remote-marker",
		"203.0.113.77", "198.51.100.88")
}

// An explicit http Origin is the browser's own word: a scheme header from an
// unverified peer does not turn the refusal into a cookie it would drop.
func TestPlainOriginIsNotOverriddenByForwardedProto(t *testing.T) {
	headers := []string{"Host", "kb.example.org", "Origin", "http://kb.example.org", "X-Forwarded-Proto", "https"}
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for name, tc := range map[string]struct {
		peer   string
		status int
	}{
		"unverified peer": {"192.0.2.7:4000", http.StatusForbidden},
		"trusted proxy":   {"10.0.0.2:4000", http.StatusSeeOther},
	} {
		b := visit(t, Options{TrustedProxies: proxies})
		b.remote = tc.peer
		w := b.do(http.MethodPost, "/ui/login", url.Values{"key": {testKey}}, headers...)
		if w.Code != tc.status || (tc.status == http.StatusForbidden) != (len(w.Result().Cookies()) == 0) {
			t.Errorf("%s: %d with %d cookies", name, w.Code, len(w.Result().Cookies()))
		}
	}
}
