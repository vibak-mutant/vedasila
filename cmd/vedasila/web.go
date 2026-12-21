package main

import (
	"embed"
	"net/http"
)

// Only the application shell is public. All document traffic goes through
// the existing authenticated MCP endpoint, including revision checks.
//
//go:embed web/index.html web/app.js web/style.css
var webFiles embed.FS

func registerWeb(mux *http.ServeMux) {
	for file, typ := range map[string]string{
		"index.html": "text/html", "app.js": "text/javascript", "style.css": "text/css",
	} {
		body, err := webFiles.ReadFile("web/" + file)
		if err != nil {
			panic(err)
		}
		route := file
		if file == "index.html" {
			route = "{$}"
		}
		mux.HandleFunc("GET /ui/"+route, func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Content-Type", typ+"; charset=utf-8")
			h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Cache-Control", "no-store")
			w.Write(body)
		})
	}
}
