package releases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"guild.dev/server/internal/crypto"
)

var (
	reRepository = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	reClientTag  = regexp.MustCompile(`^client-v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-dev\.[1-9]\d*)?$`)
	reSHA256Hex  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	reCommitSHA  = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

// Artifact represents one verified desktop release artifact hosted on GitHub Releases.
type Artifact struct {
	ID               string `json:"id"`
	Version          string `json:"version"`
	Kind             string `json:"kind"`
	Platform         string `json:"platform"`
	Filename         string `json:"filename"`
	SizeBytes        int64  `json:"size_bytes"`
	SHA256           string `json:"sha256"`
	UpdaterSignature string `json:"updater_signature"`
	CreatedAt        string `json:"created_at"`
	DownloadURL      string `json:"download_url"`
	Notes            string `json:"notes"`
}

// PlatformEntry is one platform entry in the Tauri updater latest.json manifest.
type PlatformEntry struct {
	Signature string `json:"signature"`
	URL       string `json:"url"`
}

// UpdaterManifest is the JSON payload served by GET /api/v1/updates/latest.json.
type UpdaterManifest struct {
	Version       string                   `json:"version"`
	ServerVersion string                   `json:"server_version"`
	Channel       string                   `json:"channel"`
	Notes         string                   `json:"notes"`
	PubDate       string                   `json:"pub_date"`
	Platforms     map[string]PlatformEntry `json:"platforms"`
}

// Config configures the GitHub-backed desktop releases service.
type Config struct {
	Repository      string
	ServerVersion   string
	ServerCommit    string
	HTTPClient      *http.Client
	APIBaseURL      string // defaults to https://api.github.com
	DownloadBaseURL string // defaults to https://github.com
	RetryBackoff    time.Duration
	Logger          *slog.Logger
	Now             func() time.Time
}

type cacheState struct {
	key      string
	ready    bool
	retryAt  time.Time
	rows     []Artifact
	inFlight chan struct{}
}

// Service resolves and verifies desktop release artifacts with single-flight coalesced caching.
type Service struct {
	repository      string
	serverVersion   string
	serverCommit    string
	httpClient      *http.Client
	apiBaseURL      string
	downloadBaseURL string
	retryBackoff    time.Duration
	logger          *slog.Logger
	now             func() time.Time

	mu    sync.Mutex
	cache *cacheState
}

// NewService creates a desktop releases Service.
func NewService(cfg Config) *Service {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	apiBase := strings.TrimRight(cfg.APIBaseURL, "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	dlBase := strings.TrimRight(cfg.DownloadBaseURL, "/")
	if dlBase == "" {
		dlBase = "https://github.com"
	}
	retry := cfg.RetryBackoff
	if retry <= 0 {
		retry = 60 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		repository:      strings.TrimSpace(cfg.Repository),
		serverVersion:   strings.TrimSpace(cfg.ServerVersion),
		serverCommit:    strings.TrimSpace(cfg.ServerCommit),
		httpClient:      client,
		apiBaseURL:      apiBase,
		downloadBaseURL: dlBase,
		retryBackoff:    retry,
		logger:          logger,
		now:             nowFn,
	}
}

// Channel returns "develop" for prerelease -dev. builds and "stable" otherwise.
func (s *Service) Channel() string {
	if strings.Contains(s.serverVersion, "-dev.") {
		return "develop"
	}
	return "stable"
}

// ServerVersion returns the running server build version.
func (s *Service) ServerVersion() string {
	return s.serverVersion
}

// List returns the verified GitHub desktop release artifacts for channel using a
// single-flight coalesced cache. Concurrent requests share one upstream fetch.
func (s *Service) List(ctx context.Context, channel string) ([]Artifact, error) {
	if channel != "stable" && channel != "develop" {
		return nil, errBadRequest("invalid release channel")
	}
	if channel != s.Channel() || s.repository == "" || !reCommitSHA.MatchString(s.serverCommit) {
		return []Artifact{}, nil
	}

	key := s.repository + "|" + s.serverVersion + "|" + s.serverCommit
	for {
		s.mu.Lock()
		c := s.cache
		if c != nil && c.key == key {
			if c.inFlight != nil {
				waitCh := c.inFlight
				s.mu.Unlock()
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if c.ready && (c.retryAt.IsZero() || s.now().Before(c.retryAt)) {
				rows := append([]Artifact(nil), c.rows...)
				s.mu.Unlock()
				return rows, nil
			}
		}

		// Claim the single-flight slot.
		inFlight := make(chan struct{})
		entry := &cacheState{key: key, inFlight: inFlight}
		s.cache = entry
		s.mu.Unlock()

		tag := "client-v" + s.serverVersion
		rows, err := s.fetchVerifiedArtifacts(ctx, tag)

		s.mu.Lock()
		entry.inFlight = nil
		entry.ready = true
		if err != nil {
			s.logger.Warn("desktop release unavailable", "version", s.serverVersion, "err", err)
			entry.rows = []Artifact{}
			entry.retryAt = s.now().Add(s.retryBackoff)
		} else {
			entry.rows = rows
			entry.retryAt = time.Time{} // published tags are immutable
		}
		out := append([]Artifact(nil), entry.rows...)
		close(inFlight)
		s.mu.Unlock()
		return out, nil
	}
}

// Manifest builds the Tauri updater manifest for channel, returning nil when no release is available.
func (s *Service) Manifest(ctx context.Context, channel string) (*UpdaterManifest, error) {
	rows, err := s.List(ctx, channel)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	platforms := make(map[string]PlatformEntry, 4)
	for _, row := range rows {
		if isUpdaterArtifact(row.Platform, row.Filename) {
			platforms[row.Platform] = PlatformEntry{
				Signature: row.UpdaterSignature,
				URL:       row.DownloadURL,
			}
		}
	}
	pubDate, err := formatRFC3339Offset(rows[0].CreatedAt)
	if err != nil {
		pubDate = rows[0].CreatedAt
	}
	return &UpdaterManifest{
		Version:       rows[0].Version,
		ServerVersion: s.serverVersion,
		Channel:       channel,
		Notes:         rows[0].Notes,
		PubDate:       pubDate,
		Platforms:     platforms,
	}, nil
}

func (s *Service) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub release request failed (%d)", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func (s *Service) fetchVerifiedArtifacts(ctx context.Context, tag string) ([]Artifact, error) {
	if !reRepository.MatchString(s.repository) {
		return nil, errors.New("configure GUILD_RELEASE_REPOSITORY as owner/repository")
	}
	if !reClientTag.MatchString(tag) {
		return nil, errors.New("invalid client release tag")
	}
	version := strings.TrimPrefix(tag, "client-v")

	var release struct {
		TagName     string `json:"tag_name"`
		Draft       *bool  `json:"draft"`
		Prerelease  *bool  `json:"prerelease"`
		Body        string `json:"body"`
		PublishedAt string `json:"published_at"`
		Assets      []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			Digest             string `json:"digest"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	apiURL := fmt.Sprintf("%s/repos/%s/releases/tags/%s", s.apiBaseURL, s.repository, tag)
	if err := s.getJSON(ctx, apiURL, &release); err != nil {
		return nil, err
	}

	wantPrerelease := strings.Contains(version, "-")
	if release.TagName != tag ||
		release.Draft == nil || *release.Draft ||
		release.Prerelease == nil || *release.Prerelease != wantPrerelease ||
		release.PublishedAt == "" {
		return nil, errors.New("GitHub release is unpublished or its channel does not match the version")
	}
	if _, err := time.Parse(time.RFC3339Nano, release.PublishedAt); err != nil {
		return nil, errors.New("invalid release published_at timestamp")
	}

	dlBase := fmt.Sprintf("%s/%s/releases/download/%s", s.downloadBaseURL, s.repository, tag)
	assetsByName := make(map[string]struct {
		size   int64
		digest string
		url    string
	}, len(release.Assets))
	for _, a := range release.Assets {
		assetsByName[a.Name] = struct {
			size   int64
			digest string
			url    string
		}{size: a.Size, digest: a.Digest, url: a.BrowserDownloadURL}
	}

	relMetaAsset, ok := assetsByName["release.json"]
	if !ok || relMetaAsset.url != dlBase+"/release.json" {
		return nil, errors.New("GitHub release is missing release.json")
	}

	var metadata struct {
		Version    string `json:"version"`
		Commit     string `json:"commit"`
		Repository string `json:"repository"`
		Tag        string `json:"tag"`
		Artifacts  []struct {
			Platform         string `json:"platform"`
			Filename         string `json:"filename"`
			SizeBytes        int64  `json:"size_bytes"`
			SHA256           string `json:"sha256"`
			UpdaterSignature string `json:"updater_signature"`
		} `json:"artifacts"`
	}
	if err := s.getJSON(ctx, dlBase+"/release.json", &metadata); err != nil {
		return nil, err
	}
	if metadata.Version != version ||
		metadata.Repository != s.repository ||
		metadata.Tag != tag ||
		len(metadata.Artifacts) != 6 {
		return nil, errors.New("invalid GitHub release metadata")
	}
	if metadata.Commit != s.serverCommit {
		return nil, errors.New("client release source commit does not match this server")
	}

	type metaArt struct {
		sizeBytes int64
		sha256    string
		sig       string
	}
	metaByKey := make(map[string]metaArt, len(metadata.Artifacts))
	for _, a := range metadata.Artifacts {
		metaByKey[a.Platform+"|"+a.Filename] = metaArt{
			sizeBytes: a.SizeBytes,
			sha256:    a.SHA256,
			sig:       a.UpdaterSignature,
		}
	}

	platforms := []string{"windows-x86_64", "linux-x86_64", "darwin-aarch64", "darwin-x86_64"}
	result := make([]Artifact, 0, 6)
	for _, platform := range platforms {
		var filenames []string
		switch platform {
		case "windows-x86_64":
			filenames = []string{fmt.Sprintf("Guild_%s_x64-setup.exe", version)}
		case "linux-x86_64":
			filenames = []string{fmt.Sprintf("Guild-%s-x86_64.AppImage", version)}
		default:
			arch := strings.TrimPrefix(platform, "darwin-")
			filenames = []string{
				fmt.Sprintf("Guild-%s-macos-%s.dmg", version, arch),
				fmt.Sprintf("Guild-%s-macos-%s.app.tar.gz", version, arch),
			}
		}
		for _, filename := range filenames {
			art, hasArt := metaByKey[platform+"|"+filename]
			asset, hasAsset := assetsByName[filename]
			sigAsset, hasSig := assetsByName[filename+".sig"]
			expectedURL := dlBase + "/" + filename
			expectedSigURL := expectedURL + ".sig"
			if !hasArt || !hasAsset || !hasSig ||
				asset.url != expectedURL ||
				sigAsset.url != expectedSigURL ||
				art.sizeBytes <= 0 ||
				asset.size != art.sizeBytes ||
				!reSHA256Hex.MatchString(art.sha256) ||
				asset.digest != "sha256:"+art.sha256 ||
				strings.TrimSpace(art.sig) == "" {
				return nil, fmt.Errorf("missing or unverified GitHub artifact: %s", filename)
			}
			result = append(result, Artifact{
				ID:               crypto.UUIDv5(uuid.NameSpaceURL, expectedURL),
				Version:          version,
				Kind:             "desktop",
				Platform:         platform,
				Filename:         filename,
				SizeBytes:        art.sizeBytes,
				SHA256:           art.sha256,
				UpdaterSignature: art.sig,
				CreatedAt:        release.PublishedAt,
				DownloadURL:      expectedURL,
				Notes:            release.Body,
			})
		}
	}
	return result, nil
}

func isUpdaterArtifact(platform, filename string) bool {
	switch platform {
	case "linux-x86_64":
		return strings.HasSuffix(filename, ".AppImage")
	case "windows-x86_64":
		return strings.HasSuffix(filename, "-setup.exe")
	case "darwin-x86_64", "darwin-aarch64":
		return strings.HasSuffix(filename, ".app.tar.gz")
	default:
		return false
	}
}

func formatRFC3339Offset(ts string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return "", err
	}
	t = t.UTC()
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05+00:00"), nil
	}
	return strings.TrimSuffix(t.Format(time.RFC3339Nano), "Z") + "+00:00", nil
}
