package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWebSPAServingAndFallback(t *testing.T) {
	workDir := t.TempDir()
	controlDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(workDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "index.html"), []byte("<html>work</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "assets", "app.1234.js"), []byte("console.log('ok')"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(controlDir, "index.html"), []byte("<html>control</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := NewHandler(workDir, controlDir)

	// Root serves Work index.html with no-cache and CSP.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "<html>work</html>" {
		t.Fatalf("unexpected root response: %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("expected no-cache on index.html, got %q", rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("expected CSP header")
	}

	// SPA deep route falls back to Work index.html.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/threads/1234", nil))
	if rec2.Code != http.StatusOK || rec2.Body.String() != "<html>work</html>" {
		t.Fatalf("unexpected SPA fallback: %d %q", rec2.Code, rec2.Body.String())
	}

	// Hashed asset is immutable.
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/assets/app.1234.js", nil))
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("unexpected asset response: %d cache=%q", rec3.Code, rec3.Header().Get("Cache-Control"))
	}

	// Missing asset returns 404 (not index.html).
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil))
	if rec4.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing asset, got %d", rec4.Code)
	}

	// Organization settings and legacy /control routes serve the unified SPA index.html.
	for _, p := range []string{"/org/profiles", "/control/settings"} {
		rec5 := httptest.NewRecorder()
		h.ServeHTTP(rec5, httptest.NewRequest(http.MethodGet, p, nil))
		if rec5.Code != http.StatusOK || rec5.Body.String() != "<html>work</html>" {
			t.Fatalf("unexpected SPA response for %s: %d %q", p, rec5.Code, rec5.Body.String())
		}
	}
}
