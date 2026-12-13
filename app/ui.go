package main

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

// The dashboard is compiled into the binary, so the container image stays a
// single static file on distroless with no web server, no volume and no CDN.
//
//go:embed static
var staticFS embed.FS

func mountUI(mux *http.ServeMux) {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	files := http.FileServer(http.FS(sub))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Everything that is not a known asset renders the board, so the ALB
		// health check path and deep links both work.
		if r.URL.Path != "/" && !strings.HasPrefix(r.URL.Path, "/assets/") {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/assets")
			// Assets are immutable per image tag; the HTML is never cached so a
			// rolling update is visible on the next refresh.
			w.Header().Set("Cache-Control", "public, max-age=300")
			files.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		b, err := fs.ReadFile(sub, "index.html")
		if err != nil {
			http.Error(w, "dashboard missing", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(b)
	})
}
