package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebOnlyServesEmbeddedAssets(t *testing.T) {
	mux := http.NewServeMux()
	registerWeb(mux)
	for _, tc := range []struct {
		path   string
		code   int
		marker string
	}{
		{"/ui/", 200, "VedaSila"}, {"/ui/app.js", 200, "read_section"}, {"/ui/style.css", 200, "#results"},
		{"/ui/other", 404, ""}, {"/ui/index.html", 404, ""}, {"/ui/mcp", 404, ""}, {"/mcp", 404, ""}, {"/api/search", 404, ""},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.marker) {
			t.Errorf("%s: unexpected response %d", tc.path, w.Code)
		}
		if tc.code == 200 && (!strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || w.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s: missing security headers", tc.path)
		}
	}
}
