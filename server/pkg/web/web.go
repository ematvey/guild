package web

import (
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var mimeTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".json":        "application/json",
	".map":         "application/json",
	".webmanifest": "application/manifest+json",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".webp":        "image/webp",
	".svg":         "image/svg+xml",
	".ico":         "image/x-icon",
	".txt":         "text/plain; charset=utf-8",
	".wasm":        "application/wasm",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".xml":         "text/xml",
}

const cspHeader = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob: http: https:; " +
	"media-src 'self' data: blob: http: https:; " +
	"font-src 'self' data:; " +
	"connect-src 'self' data: blob: http: https: ws: wss:; " +
	"frame-src 'self' data: blob: http: https:; " +
	"worker-src 'self' blob:; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// Handler serves the Work SPA at / and the Control Center SPA at /control.
type Handler struct {
	workDir    string
	controlDir string
}

// NewHandler creates a SPA static file handler for workDir (/) and controlDir (/control).
func NewHandler(workDir, controlDir string) *Handler {
	return &Handler{
		workDir:    workDir,
		controlDir: controlDir,
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"no such route"}}`))
		return
	}

	reqPath := path.Clean("/" + r.URL.Path)
	isControl := reqPath == "/control" || strings.HasPrefix(reqPath, "/control/")
	root := h.workDir
	asset := reqPath
	if isControl {
		root = h.controlDir
		asset = strings.TrimPrefix(reqPath, "/control")
		if asset == "" {
			asset = "/"
		}
	}

	applySecurityHeaders(w)

	if asset != "/" {
		rel := strings.TrimPrefix(asset, "/")
		if served := serveStaticFile(w, r, root, rel); served {
			return
		}
		if strings.HasPrefix(asset, "/assets/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}

	if serveStaticFile(w, r, root, "index.html") {
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodGet {
		if isControl {
			_, _ = w.Write([]byte("Control Center not built — run npm run build:control"))
		} else {
			_, _ = w.Write([]byte("Work app not built — run npm --workspace client run build"))
		}
	}
}

func serveStaticFile(w http.ResponseWriter, r *http.Request, rootDir, relPath string) bool {
	if rootDir == "" {
		return false
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return false
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Stat(cleaned)
	if err != nil || info.IsDir() {
		return false
	}
	f, err := root.Open(cleaned)
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return false
	}

	ext := strings.ToLower(filepath.Ext(cleaned))
	ct := mimeTypes[ext]
	if ct == "" {
		ct = "application/octet-stream"
	}
	slashPath := "/" + filepath.ToSlash(cleaned)
	cache := "no-cache"
	if strings.Contains(slashPath, "/assets/") && ext != "" && ext != ".html" {
		cache = "public, max-age=31536000, immutable"
	}

	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", cache)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func applySecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", cspHeader)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
}
