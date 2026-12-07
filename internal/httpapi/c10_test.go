package httpapi_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
)

// TestC10EmbeddedFrontend: the SPA index answers the root and client
// routes with a self-only CSP and no caching; hashed assets are immutable;
// a missing asset, a dotfile or any /api path never falls back to the index;
// without a build the server stays API-only.
func TestC10EmbeddedFrontend(t *testing.T) {
	web := fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html><div id=root></div>")},
		"assets/index-abc.js":  {Data: []byte("console.log(1)")},
		"assets/index-abc.css": {Data: []byte("body{}")},
		".gitkeep":             {Data: []byte("")},
	}
	srv := httptest.NewServer(httpapi.New(httpapi.Deps{Web: web, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler())
	defer srv.Close()
	get := func(path string) (*http.Response, string) {
		t.Helper()
		r, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return r, string(b)
	}
	for _, p := range []string{"/", "/config", "/workspaces/demo/identity"} {
		r, body := get(p)
		csp := r.Header.Get("Content-Security-Policy")
		if r.StatusCode != 200 || !strings.Contains(body, "id=root") || r.Header.Get("Cache-Control") != "no-store" ||
			!strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
			t.Fatalf("%s: %d %q %q", p, r.StatusCode, r.Header.Get("Cache-Control"), csp)
		}
	}
	r, body := get("/assets/index-abc.js")
	if r.StatusCode != 200 || body != "console.log(1)" || !strings.Contains(r.Header.Get("Cache-Control"), "immutable") || !strings.Contains(r.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("asset: %d %v", r.StatusCode, r.Header)
	}
	for _, p := range []string{"/assets/missing.js", "/favicon.ico", "/.gitkeep", "/api/v2/nope", "/api"} {
		if r, body := get(p); r.StatusCode != 404 || !strings.Contains(body, `"not_found"`) {
			t.Fatalf("%s must be a JSON 404: %d %s", p, r.StatusCode, body)
		}
	}
	// API-only without a build.
	api := httptest.NewServer(httpapi.New(httpapi.Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler())
	defer api.Close()
	if r, err := api.Client().Get(api.URL + "/"); err != nil || r.StatusCode != 404 {
		t.Fatalf("no build: %v %v", r, err)
	}
}

// TestC11LanguageIsolation: an operator's language preference is stored
// server-side and never changes the big screen, which keeps its own
// configured language (zh-CN by default); error codes stay language neutral.
func TestC11LanguageIsolation(t *testing.T) {
	e := setup(t)
	op := e.login("oper")
	csrf := []string{"X-CSRF-Token", op.csrf}
	got := data(op.do("PUT", "/api/v2/me/preferences", map[string]any{"language": "en-US"}, 200, csrf...))
	if got["language"] != "en-US" {
		t.Fatalf("preference: %v", got)
	}
	if again := data(e.login("oper").do("GET", "/api/v2/me/preferences", nil, 200)); again["language"] != "en-US" {
		t.Fatalf("preference after a new sign-in: %v", again)
	}
	bad := op.do("PUT", "/api/v2/me/preferences", map[string]any{"language": "fr-FR"}, 400, csrf...)
	if eb := bad["error"].(map[string]any); eb["code"] != "bad_request" || eb["reason"] != "unsupported_language" {
		t.Fatalf("unsupported language: %v", eb)
	}
	screen := data(op.do("GET", "/api/v2/workspaces/demo/projections/bigscreen", nil, 200))
	if screen["language"] != "zh-CN" {
		t.Fatalf("big screen follows an operator preference: %v", screen["language"])
	}
}
