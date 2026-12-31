package skills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

const (
	// MaxBundleBytes is the maximum compressed registry bundle upload size (50 MiB).
	MaxBundleBytes = 50 * 1024 * 1024
	// MaxBundleTotalBytes is the maximum decompressed bundle size (256 MiB).
	MaxBundleTotalBytes = 256 * 1024 * 1024
	// MaxBundleFileBytes is the maximum decompressed size of a single entry (16 MiB).
	MaxBundleFileBytes = 16 * 1024 * 1024
	// SourceFileInlineLimit caps text file bodies returned inline by /skills/{slug}/source.
	SourceFileInlineLimit = 256 * 1024
)

var (
	reSlug       = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
	reVersionNum = regexp.MustCompile(`^v(\d+)$`)
	reWhitespace = regexp.MustCompile(`\s+`)
)

// Manifest is the root manifest.json stored inside a registry bundle.
type Manifest struct {
	Kind        string `json:"kind"`
	Slug        string `json:"slug"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
}

// BundleEntry is one regular file or directory extracted from a tar.gz bundle.
type BundleEntry struct {
	Executable bool
	Path       string
	IsFile     bool
	Content    []byte
}

// ParsedBundle holds the validated entries and parsed root manifest of a tar.gz archive.
type ParsedBundle struct {
	Entries     []BundleEntry
	Manifest    Manifest
	RawManifest map[string]any
}

// ValidSkillSlug reports whether slug matches the registry slug syntax ([a-z0-9_-]{1,64}).
func ValidSkillSlug(slug string) bool {
	return reSlug.MatchString(slug)
}

// SingleLineDescription collapses whitespace runs into single spaces and trims outer whitespace.
func SingleLineDescription(s string) string {
	return strings.TrimSpace(reWhitespace.ReplaceAllString(s, " "))
}

// ValidateManifest validates the required fields of a registry bundle manifest.
func ValidateManifest(m Manifest) error {
	if m.Slug == "" {
		return errors.New("manifest slug is empty")
	}
	if len(m.Slug) > 64 {
		return errors.New("manifest slug is too long")
	}
	if !reSlug.MatchString(m.Slug) {
		return errors.New("manifest slug must be [a-z0-9_-]")
	}
	if m.Version == "" {
		return errors.New("manifest version is empty")
	}
	if m.Kind != "skill" && m.Kind != "mcp" && m.Kind != "integration" {
		return errors.New("manifest kind must be skill, mcp, or integration")
	}
	return nil
}

// ValidateExtraFilePath checks that a skill bundle extra file path is safe and non-reserved.
func ValidateExtraFilePath(p string) error {
	if p == "" {
		return errors.New("file path is required")
	}
	if p == "SKILL.md" || p == "manifest.json" {
		return fmt.Errorf("%s is written by the server", p)
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("file path must be relative")
	}
	if strings.Contains(p, "\\") {
		return errors.New("file path must use forward slashes")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid file path: %s", p)
		}
	}
	if len(p) > 200 {
		return fmt.Errorf("file path is too long: %s", p)
	}
	return nil
}

// NextVersion computes the next append-only vN version using max numeric suffix + 1.
func NextVersion(versions []VersionRow) string {
	maxNum := 0
	for _, v := range versions {
		if m := reVersionNum.FindStringSubmatch(v.Version); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	return fmt.Sprintf("v%d", maxNum+1)
}

// ValidateSkillFrontmatter checks that optional YAML frontmatter in SKILL.md
// is a valid mapping. Skills without frontmatter stay valid. When name or
// description is present, its value must be a string scalar.
func ValidateSkillFrontmatter(skillMD []byte) error {
	body := strings.ReplaceAll(string(skillMD), "\r\n", "\n")
	lines := strings.Split(body, "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return nil
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end == -1 {
		return errors.New("SKILL.md frontmatter is not closed")
	}
	front := strings.Join(lines[1:end], "\n")
	if strings.TrimSpace(front) == "" {
		return errors.New("SKILL.md frontmatter is empty")
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(front), &root); err != nil {
		return fmt.Errorf("SKILL.md frontmatter is not valid YAML: %v", err)
	}
	if root.Kind == 0 || len(root.Content) == 0 {
		return errors.New("SKILL.md frontmatter is empty")
	}
	mapping := root.Content[0]
	if mapping.Kind != yaml.MappingNode {
		return errors.New("SKILL.md frontmatter must be a YAML mapping")
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if key != "name" && key != "description" {
			continue
		}
		value := mapping.Content[i+1]
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return fmt.Errorf("SKILL.md frontmatter %s must be a string", key)
		}
	}
	return nil
}

// ExtractFrontmatterDescription extracts the description field from YAML frontmatter in SKILL.md,
// falling back to the first non-empty non-heading line if absent.
func ExtractFrontmatterDescription(skillMD string) string {
	trimmed := strings.TrimSpace(skillMD)
	if strings.HasPrefix(trimmed, "---\n") || strings.HasPrefix(trimmed, "---\r\n") {
		lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
		for i := 1; i < len(lines); i++ {
			line := lines[i]
			if strings.TrimSpace(line) == "---" {
				break
			}
			lower := strings.ToLower(strings.TrimSpace(line))
			if strings.HasPrefix(lower, "description:") {
				val := strings.TrimSpace(line[strings.IndexByte(line, ':')+1:])
				val = strings.Trim(val, `"'`)
				if val != "" {
					return SingleLineDescription(val)
				}
			}
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
		s := strings.TrimSpace(line)
		if s == "" || s == "---" || strings.HasPrefix(s, "#") {
			continue
		}
		d := SingleLineDescription(s)
		if len(d) > 200 {
			d = d[:200]
		}
		return d
	}
	return ""
}

// PackBundle creates a deterministic portable tar.gz archive from files (relative path -> bytes).
func PackBundle(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		data := files[name]
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(data)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, fmt.Errorf("write tar header %q: %w", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, fmt.Errorf("write tar entry %q: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close gzip: %w", err)
	}
	return buf.Bytes(), nil
}

// ParseBundle validates and extracts a tar.gz registry bundle fully in memory.
func ParseBundle(bundle []byte) (*ParsedBundle, error) {
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return nil, errBadRequest(fmt.Sprintf("invalid bundle: gzip decode failed: %v", err))
	}
	defer gz.Close()

	limitedStream := io.LimitReader(gz, MaxBundleTotalBytes+1)
	tr := tar.NewReader(limitedStream)

	var entries []BundleEntry
	seen := make(map[string]struct{})
	var totalBytes int64
	var manifestBytes []byte

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errBadRequest(fmt.Sprintf("invalid bundle: tar parse failed: %v", err))
		}
		if strings.HasPrefix(hdr.Name, "/") {
			return nil, errBadRequest(fmt.Sprintf("invalid bundle: bundle entry is absolute: %s", hdr.Name))
		}
		norm := normalizeTarPath(hdr.Name)
		if norm == "" || containsDotDot(norm) {
			return nil, errBadRequest(fmt.Sprintf("invalid bundle: bundle entry escapes the destination: %s", hdr.Name))
		}
		if _, dup := seen[norm]; dup {
			return nil, errBadRequest(fmt.Sprintf("invalid bundle: duplicate bundle entry: %s", norm))
		}
		seen[norm] = struct{}{}

		switch hdr.Typeflag {
		case tar.TypeDir:
			entries = append(entries, BundleEntry{Path: norm, IsFile: false})
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size > MaxBundleFileBytes {
				return nil, errBadRequest(fmt.Sprintf("invalid bundle: bundle entry %q exceeds the %d-byte read cap", norm, MaxBundleFileBytes))
			}
			data, err := io.ReadAll(io.LimitReader(tr, MaxBundleFileBytes+1))
			if err != nil {
				return nil, errBadRequest(fmt.Sprintf("invalid bundle: read entry %q: %v", norm, err))
			}
			if int64(len(data)) > MaxBundleFileBytes {
				return nil, errBadRequest(fmt.Sprintf("invalid bundle: bundle entry %q exceeds the %d-byte read cap", norm, MaxBundleFileBytes))
			}
			totalBytes += int64(len(data))
			if totalBytes > MaxBundleTotalBytes {
				return nil, errBadRequest(fmt.Sprintf("invalid bundle: bundle decompressed size exceeds the cap (%d bytes)", MaxBundleTotalBytes))
			}
			if norm == "manifest.json" {
				manifestBytes = data
			}
			entries = append(entries, BundleEntry{Path: norm, IsFile: true, Executable: hdr.Mode&0111 != 0, Content: data})
		default:
			return nil, errBadRequest(fmt.Sprintf("invalid bundle: bundle entry is a special file: %s", hdr.Name))
		}
	}

	if manifestBytes == nil {
		return nil, errBadRequest("invalid bundle: bundle has no manifest.json")
	}
	var rawManifest map[string]any
	if err := json.Unmarshal(manifestBytes, &rawManifest); err != nil || rawManifest == nil {
		return nil, errBadRequest("invalid bundle: bad manifest.json")
	}
	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, errBadRequest("invalid bundle: bad manifest.json")
	}
	return &ParsedBundle{
		Entries:     entries,
		Manifest:    manifest,
		RawManifest: rawManifest,
	}, nil
}

// ReadFile returns the bytes of path inside parsed, or nil if absent.
func (p *ParsedBundle) ReadFile(path string) []byte {
	for _, e := range p.Entries {
		if e.IsFile && e.Path == path {
			return e.Content
		}
	}
	return nil
}

func normalizeTarPath(raw string) string {
	parts := strings.Split(strings.ReplaceAll(raw, "\\", "/"), "/")
	var kept []string
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		kept = append(kept, seg)
	}
	return strings.Join(kept, "/")
}

func containsDotDot(norm string) bool {
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}
