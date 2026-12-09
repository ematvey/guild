package releases_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/internal/releases"
)

func buildFakeGitHubServer(t *testing.T, repo, version, commit string, delay time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	tag := "client-v" + version
	var apiHits atomic.Int64

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		dlBase := fmt.Sprintf("%s/%s/releases/download/%s", srv.URL, repo, tag)
		sha := strings.Repeat("a", 64)

		type artSpec struct {
			platform string
			filename string
		}
		specs := []artSpec{
			{"windows-x86_64", fmt.Sprintf("Guild_%s_x64-setup.exe", version)},
			{"linux-x86_64", fmt.Sprintf("Guild-%s-x86_64.AppImage", version)},
			{"darwin-aarch64", fmt.Sprintf("Guild-%s-macos-aarch64.dmg", version)},
			{"darwin-aarch64", fmt.Sprintf("Guild-%s-macos-aarch64.app.tar.gz", version)},
			{"darwin-x86_64", fmt.Sprintf("Guild-%s-macos-x86_64.dmg", version)},
			{"darwin-x86_64", fmt.Sprintf("Guild-%s-macos-x86_64.app.tar.gz", version)},
		}

		if r.URL.Path == fmt.Sprintf("/repos/%s/releases/tags/%s", repo, tag) {
			apiHits.Add(1)
			assets := []map[string]any{
				{
					"name":                 "release.json",
					"size":                 1024,
					"digest":               "sha256:" + sha,
					"browser_download_url": dlBase + "/release.json",
				},
			}
			for _, sp := range specs {
				assets = append(assets,
					map[string]any{
						"name":                 sp.filename,
						"size":                 4096,
						"digest":               "sha256:" + sha,
						"browser_download_url": dlBase + "/" + sp.filename,
					},
					map[string]any{
						"name":                 sp.filename + ".sig",
						"size":                 128,
						"digest":               "sha256:" + sha,
						"browser_download_url": dlBase + "/" + sp.filename + ".sig",
					},
				)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     tag,
				"draft":        false,
				"prerelease":   strings.Contains(version, "-"),
				"body":         "Release notes for " + version,
				"published_at": "2026-08-01T12:00:00Z",
				"assets":       assets,
			})
			return
		}
		if r.URL.Path == fmt.Sprintf("/%s/releases/download/%s/release.json", repo, tag) {
			arts := make([]map[string]any, 0, len(specs))
			for _, sp := range specs {
				arts = append(arts, map[string]any{
					"platform":          sp.platform,
					"filename":          sp.filename,
					"size_bytes":        4096,
					"sha256":            sha,
					"updater_signature": "sig-" + sp.platform,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":    version,
				"commit":     commit,
				"repository": repo,
				"tag":        tag,
				"artifacts":  arts,
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &apiHits
}

func TestReleasesManifestSingleFlightAndDownloads(t *testing.T) {
	const (
		repo    = "example/guild"
		version = "0.8.0"
		commit  = "0123456789abcdef0123456789abcdef01234567"
	)
	gh, apiHits := buildFakeGitHubServer(t, repo, version, commit, 25*time.Millisecond)

	svc := releases.NewService(releases.Config{
		Repository:      repo,
		ServerVersion:   version,
		ServerCommit:    commit,
		HTTPClient:      gh.Client(),
		APIBaseURL:      gh.URL,
		DownloadBaseURL: gh.URL,
	})
	mux := http.NewServeMux()
	h := releases.NewHandler(svc, func(next http.Handler) http.Handler { return next })
	h.RegisterRoutes(mux)

	// 1. Concurrent requests coalesce into ONE single GitHub fetch.
	const callers = 8
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/updates/latest.json", nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("latest.json HTTP %d: %s", rec.Code, rec.Body.String())
				return
			}
			var m releases.UpdaterManifest
			if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
				t.Errorf("decode manifest: %v", err)
				return
			}
			if m.Version != version || m.Channel != "stable" || len(m.Platforms) != 4 {
				t.Errorf("unexpected manifest: %+v", m)
			}
		}()
	}
	wg.Wait()
	if got := apiHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 upstream GitHub fetch across %d concurrent requests, got %d", callers, got)
	}

	// 2. GET /api/v1/releases returns all 6 verified artifacts; download-url & download redirect work.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/releases", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/releases: %d %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Releases []releases.Artifact `json:"releases"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Releases) != 6 {
		t.Fatalf("expected 6 artifacts, got %d", len(listResp.Releases))
	}

	firstID := listResp.Releases[0].ID
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/releases/"+firstID+"/download-url", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("download-url: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/releases/"+firstID+"/download", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != listResp.Releases[0].DownloadURL {
		t.Fatalf("expected 302 redirect to %s, got %d (%s)", listResp.Releases[0].DownloadURL, rec.Code, rec.Header().Get("Location"))
	}

	// 3. Mismatched commit returns 204 No Content and caches failure backoff.
	badSvc := releases.NewService(releases.Config{
		Repository:      repo,
		ServerVersion:   version,
		ServerCommit:    strings.Repeat("b", 40),
		HTTPClient:      gh.Client(),
		APIBaseURL:      gh.URL,
		DownloadBaseURL: gh.URL,
	})
	badMux := http.NewServeMux()
	releases.NewHandler(badSvc, func(next http.Handler) http.Handler { return next }).RegisterRoutes(badMux)
	rec = httptest.NewRecorder()
	badMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/updates/latest.json", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for mismatched commit, got %d", rec.Code)
	}
}
