package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"guild.dev/server/pkg/skills"
)

const maxRunnerWriteBytes = 64 << 20

type fileFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f fileFailure) Error() string { return f.Message }

func toolError(err error) (string, bool) {
	f := fileFailure{"invalid", err.Error()}
	if errors.Is(err, os.ErrNotExist) {
		f.Code = "not_found"
	} else if errors.Is(err, os.ErrPermission) {
		f.Code = "permission_denied"
	} else if typed, ok := err.(fileFailure); ok {
		f = typed
	}
	data, _ := json.Marshal(f)
	return string(data), true
}

func validRelative(path string) bool {
	if !filepath.IsLocal(path) || strings.Contains(path, ":") {
		return false
	}
	for _, p := range strings.Split(strings.ReplaceAll(path, "\\", "/"), "/") {
		if p == ".." || p == "" {
			return false
		}
	}
	return true
}

func wslPath(path string) (string, string, bool) {
	p := strings.ReplaceAll(path, "\\", "/")
	for _, prefix := range []string{"//wsl.localhost/", "//wsl$/", "//?/UNC/wsl.localhost/", "//?/UNC/wsl$/"} {
		if len(p) <= len(prefix) || !strings.EqualFold(p[:len(prefix)], prefix) {
			continue
		}
		distro, inner, _ := strings.Cut(p[len(prefix):], "/")
		if distro == "" || distro == "." || distro == ".." || strings.HasPrefix(distro, "-") || strings.Contains(distro, ":") {
			break
		}
		return distro, "/" + inner, true
	}
	return "", "", false
}

func validMachineRoot(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if strings.HasPrefix(strings.ReplaceAll(path, "\\", "/"), "//") {
		_, _, ok := wslPath(path)
		return ok
	}
	return true
}

// Build the request from local configuration. Remote identifiers can only
// supply path components, never an authority, query or fragment.
func connectorGET(ctx context.Context, base, rel string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil || req.URL.Host == "" || req.URL.User != nil || (req.URL.Scheme != "https" && req.URL.Scheme != "http") || req.URL.RawQuery != "" || req.URL.Fragment != "" {
		return nil, fmt.Errorf("invalid connector server")
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `\:`) {
			return nil, fmt.Errorf("invalid connector download path")
		}
	}
	req.URL.Path = strings.TrimRight(req.URL.Path, "/") + "/" + rel
	req.URL.RawPath = ""
	return req, nil
}

func (link machineLink) download(ctx context.Context, endpoint string, limit int64) ([]byte, error) {
	if link.client == nil || !strings.HasPrefix(endpoint, "api/v1/") {
		return nil, fmt.Errorf("invalid machine download endpoint")
	}
	req, err := connectorGET(ctx, link.cfg.ServerURL, endpoint)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+link.cfg.Token)
	client := *link.client
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		// Only the registry can delegate a bundle download to object storage.
		// The storage URL is pre-signed and never needs a connector credential.
		if len(via) != 1 || !strings.HasPrefix(endpoint, "api/v1/registry/skill/") || !strings.HasSuffix(endpoint, "/bundle") || next.URL.User != nil || (next.URL.Scheme != "https" && !(req.URL.Scheme == "http" && next.URL.Scheme == "http")) {
			return http.ErrUseLastResponse
		}
		next.Header.Del("Authorization")
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("machine download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	return readBounded(resp.Body, limit)
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(b)) > limit {
		return nil, fileFailure{"too_large", fmt.Sprintf("exceeds the %d-byte transfer limit", limit)}
	}
	return b, err
}

type fileArgs struct {
	Folder, Path, Encoding string
	Offset, Limit          int
	Content                *string
	Data                   *string `json:"data_b64"`
	Base64                 *string `json:"content_base64"`
	Old                    *string `json:"old_text"`
	New                    *string `json:"new_text"`
	OldString              *string `json:"old_string"`
	NewString              *string `json:"new_string"`
	All                    bool    `json:"replace_all"`
	Artifact               string  `json:"artifact_id"`
}

func (a fileArgs) bytes() ([]byte, error) {
	if a.Base64 == nil {
		a.Base64 = a.Data
	}
	if a.Base64 == nil && a.Encoding == "base64" {
		a.Base64 = a.Content
	}
	if a.Base64 != nil {
		return base64.StdEncoding.DecodeString(*a.Base64)
	}
	if a.Content == nil {
		return nil, fmt.Errorf("missing content")
	}
	return []byte(*a.Content), nil
}

func (a fileArgs) edit(b []byte) ([]byte, int, error) {
	if a.Old == nil {
		a.Old = a.OldString
	}
	if a.New == nil {
		a.New = a.NewString
	}
	if a.Old == nil || *a.Old == "" || a.New == nil {
		return nil, 0, fmt.Errorf("expected nonempty old_text and new_text")
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, 0, fmt.Errorf("cannot edit binary file")
	}
	n := bytes.Count(b, []byte(*a.Old))
	if n == 0 {
		return nil, 0, fileFailure{"not_found", "old_text not found"}
	}
	if n > 1 && !a.All {
		return nil, 0, fileFailure{"ambiguous", "multiple matches, use more context or replace_all"}
	}
	if int64(len(b))+int64(n)*int64(len(*a.New)-len(*a.Old)) > maxRunnerWriteBytes {
		return nil, 0, fileFailure{"too_large", "edited file exceeds transfer limit"}
	}
	return bytes.ReplaceAll(b, []byte(*a.Old), []byte(*a.New)), n, nil
}

func (link machineLink) fileOperation(ctx context.Context, op string, payload json.RawMessage) (any, error) {
	var a fileArgs
	if err := json.Unmarshal(payload, &a); err != nil {
		return nil, err
	}
	if !validMachineRoot(a.Folder) {
		return nil, fmt.Errorf("invalid workspace")
	}
	if filepath.IsAbs(a.Path) && (op == "fs.stat_v1" || op == "fs.read_raw_v1" || op == "fs.fetch_v1" || op == "read_file") {
		if link.cfg.Personal && op != "fs.fetch_v1" {
			if root, e := skillRoot(); e == nil {
				if rel, e := filepath.Rel(root, a.Path); e == nil && validRelative(rel) {
					slug, _, ok := strings.Cut(rel, string(filepath.Separator))
					if ok && skills.ValidSkillSlug(slug) && link.ownsSkill(root, slug) {
						a.Folder = filepath.Join(root, slug)
					}
				}
			}
		}

		rel, err := filepath.Rel(a.Folder, a.Path)
		if err != nil {
			return nil, err
		}
		a.Path = rel
	}
	if !validRelative(a.Path) {
		return nil, fmt.Errorf("expected a relative file path")
	}
	root, err := os.OpenRoot(a.Folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var data []byte
	replacements := 0
	switch op {
	case "fs.fetch_v1":
		if !link.cfg.Personal {
			return nil, fmt.Errorf("artifact fetch requires a personal machine")
		}
		id, e := uuid.Parse(a.Artifact)
		if e != nil {
			return nil, fmt.Errorf("invalid artifact_id")
		}
		data, err = link.download(ctx, "api/v1/tool_artifacts/"+id.String(), maxRunnerWriteBytes)
	case "fs.write_project_v1":
		if a.Content == nil || len(*a.Content) > 64<<10 || strings.ContainsRune(*a.Content, 0) {
			return nil, fmt.Errorf("expected at most 64 KiB of text")
		}
		data = []byte(*a.Content)
	case "machine_write", "project_write", "write_file":
		data, err = a.bytes()
	case "machine_read", "project_read", "machine_edit", "project_edit", "fs.read_raw_v1", "fs.read_project_v1", "fs.stat_v1", "read_file", "edit_file":
		info, e := root.Stat(a.Path)
		if errors.Is(e, os.ErrNotExist) && op == "fs.stat_v1" {
			return map[string]any{"exists": false}, nil
		}
		if e != nil {
			return nil, e
		}
		kind := "other"
		if info.IsDir() {
			kind = "directory"
		} else if info.Mode().IsRegular() {
			kind = "file"
		}
		result := map[string]any{"size": info.Size(), "mtime_ms": info.ModTime().UnixMilli()}
		if op == "fs.stat_v1" {
			result["kind"] = kind
			result["exists"] = true
			return result, nil
		}
		if info.IsDir() {
			return nil, fileFailure{"is_directory", "is a directory"}
		}
		if kind != "file" {
			return nil, fmt.Errorf("not a regular file")
		}
		file, e := root.Open(a.Path)
		if e != nil {
			return nil, e
		}
		defer file.Close()
		limit := int64(maxRunnerFileReadBytes)
		if op == "fs.read_project_v1" {
			limit = 64 << 10
		}
		b, e := readBounded(file, limit)
		if e != nil {
			return nil, e
		}
		result["size"] = len(b)
		switch op {
		case "read_file":
			if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
				return nil, fmt.Errorf("read_file expects text")
			}
			lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n")
			offset := min(len(lines), max(a.Offset, 1)-1)
			if a.Limit < 1 {
				a.Limit = 2000
			}
			return strings.Join(lines[offset:offset+min(len(lines)-offset, a.Limit)], "\n"), nil
		case "machine_edit", "project_edit", "edit_file":
			data, replacements, err = a.edit(b)
		case "fs.read_project_v1", "fs.read_raw_v1":
			result["data_b64"] = base64.StdEncoding.EncodeToString(b)
			return result, nil
		default:
			result["path"] = a.Path
			if a.Encoding == "base64" || !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
				result["encoding"] = "base64"
				encoded := base64.StdEncoding.EncodeToString(b)
				if op == "machine_read" {
					result["content_base64"] = encoded
				} else {
					result["data_b64"] = encoded
				}
			} else {
				result["encoding"] = "utf-8"
				result["content"] = string(b)
			}
			return result, nil
		}
	default:
		return nil, fmt.Errorf("unsupported machine operation %q", op)
	}
	if err != nil {
		return nil, err
	}
	if len(data) > maxRunnerWriteBytes {
		return nil, fileFailure{"too_large", "file exceeds transfer limit"}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = root.MkdirAll(filepath.Dir(a.Path), 0755); err != nil {
		return nil, err
	}
	if info, e := root.Stat(a.Path); e == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if err = root.WriteFile(a.Path, data, 0644); err != nil {
		return nil, err
	}
	result := map[string]any{"path": a.Path, "size": len(data), "ok": true, "bytes": len(data)}
	if replacements != 0 {
		result["replacements"] = replacements
	}
	return result, nil
}
