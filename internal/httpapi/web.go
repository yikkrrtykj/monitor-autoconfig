package httpapi

import (
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

// V2.0-C C10: the embedded frontend (web/embed.go). Paths outside /api,
// /healthz and /readyz that are not an asset of the build get the SPA
// index (client routes). Assets under /assets/ are content hashed and
// immutable; the index is never cached. The page CSP allows only this
// origin: no CDN, no external font, no inline script.
const webCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// serveWeb answers r from the frontend build; false when it is not a
// frontend request (the caller answers 404 as before).
func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) bool {
	if s.deps.Web == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/") || p == "/api" {
		return false
	}
	name := strings.TrimPrefix(path.Clean(p), "/")
	if name == "" || name == "." {
		name = "index.html"
	}
	body, err := fs.ReadFile(s.deps.Web, name)
	if err != nil || strings.HasPrefix(name, ".") {
		if strings.HasPrefix(p, "/assets/") || path.Ext(name) != "" {
			return false // a missing asset is a 404, never the index
		}
		name = "index.html"
		if body, err = fs.ReadFile(s.deps.Web, name); err != nil {
			return false
		}
	}
	h := w.Header()
	h.Set("Content-Security-Policy", webCSP)
	if strings.HasPrefix(name, "assets/") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-store")
	}
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
	return true
}
