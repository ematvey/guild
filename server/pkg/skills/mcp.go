package skills

import (
	"bytes"
	"context"
	"errors"
	"mime"
	"sort"
	"strings"

	yaml "go.yaml.in/yaml/v3"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/s3"
)

// PublishedSkill is one live Org Skill at its latest version as served over MCP.
type PublishedSkill struct {
	Slug        string               `json:"slug"`
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Frontmatter map[string]any       `json:"frontmatter"`
	Files       []PublishedSkillFile `json:"files"`
}

// PublishedSkillFile is one file in a published Skill bundle with its content digest.
type PublishedSkillFile struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

// ListPublishedSkills returns every live Org Skill the Member can see at its latest version.
func (s *Service) ListPublishedSkills(ctx context.Context, orgID, userID string) ([]PublishedSkill, error) {
	if s == nil || s.store == nil {
		return nil, errInternal("skills are not configured")
	}
	items, err := s.store.ListItems(ctx, orgID, "skill")
	if err != nil {
		return nil, err
	}
	out := make([]PublishedSkill, 0, len(items))
	for _, item := range items {
		if item.LatestVersion == nil || strings.TrimSpace(*item.LatestVersion) == "" {
			continue
		}
		meta, err := s.store.GetVersionMeta(ctx, orgID, "skill", item.Slug, *item.LatestVersion)
		if err != nil {
			return nil, err
		}
		if meta == nil {
			continue
		}
		md := ""
		if meta.SkillMDText != nil {
			md = *meta.SkillMDText
		}
		servedMD, frontmatter, name, description := normalizePublishedSkillMD(md, item.Slug, item.Description)
		files := make([]PublishedSkillFile, 0, len(meta.Files))
		for _, f := range meta.Files {
			if f.Path == "manifest.json" {
				continue
			}
			digest := f.SHA256
			size := f.Size
			if f.Path == "SKILL.md" {
				digest = crypto.SHA256Hex(servedMD)
				size = len(servedMD)
			}
			files = append(files, PublishedSkillFile{
				Path:   f.Path,
				Digest: "sha256:" + digest,
				Size:   size,
			})
		}
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		out = append(out, PublishedSkill{
			Slug:        item.Slug,
			Name:        name,
			Description: description,
			Frontmatter: frontmatter,
			Files:       files,
		})
	}
	return out, nil
}

// ReadPublishedSkillFile returns one file of a live Org Skill's latest version and records a read.
func (s *Service) ReadPublishedSkillFile(ctx context.Context, orgID, userID, slug, filePath string) ([]byte, string, error) {
	if s == nil || s.store == nil || s.objects == nil {
		return nil, "", errInternal("skills are not configured")
	}
	slug = strings.TrimSpace(slug)
	filePath = strings.TrimSpace(filePath)
	if slug == "" || filePath == "" || !ValidSkillSlug(slug) {
		return nil, "", errNotFound("no such skill file")
	}
	if !validBundleFilePath(filePath) || filePath == "manifest.json" {
		return nil, "", errNotFound("no such skill file")
	}
	ctrl, err := s.store.ItemControl(ctx, orgID, "skill", slug)
	if err != nil {
		return nil, "", err
	}
	if ctrl == nil || ctrl.Tombstoned || ctrl.LatestVersion == nil {
		return nil, "", errNotFound("no such skill")
	}
	meta, err := s.store.GetVersionMeta(ctx, orgID, "skill", slug, *ctrl.LatestVersion)
	if err != nil {
		return nil, "", err
	}
	if meta == nil {
		return nil, "", errNotFound("no such skill version")
	}
	raw, err := s.objects.Get(ctx, meta.ObjectKey)
	if err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			return nil, "", errNotFound("no such skill file")
		}
		return nil, "", errInternal("failed to read skill bundle")
	}
	parsed, err := ParseBundle(raw)
	if err != nil {
		return nil, "", errInternal("failed to read skill bundle")
	}
	for _, entry := range parsed.Entries {
		if !entry.IsFile || entry.Path != filePath {
			continue
		}
		content := entry.Content
		if filePath == "SKILL.md" {
			content, _, _, _ = normalizePublishedSkillMD(string(entry.Content), slug, ctrl.Description)
		}
		if err := s.store.RecordRead(ctx, orgID, ctrl.ID, userID); err != nil {
			return nil, "", err
		}
		return content, skillFileContentType(filePath), nil
	}
	return nil, "", errNotFound("no such skill file")
}

func validBundleFilePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || strings.Contains(p, "\\") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func skillFileContentType(p string) string {
	lower := strings.ToLower(p)
	if p == "SKILL.md" || strings.HasSuffix(lower, ".md") {
		return "text/markdown"
	}
	if idx := strings.LastIndex(lower, "."); idx >= 0 {
		if ct := mime.TypeByExtension(lower[idx:]); ct != "" {
			return ct
		}
	}
	if strings.HasSuffix(lower, ".txt") {
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

func isValidAgentSkillName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	prevHyphen := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '-' {
			if i == 0 || i == len(name)-1 || prevHyphen {
				return false
			}
			prevHyphen = true
			continue
		}
		prevHyphen = false
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func normalizeAgentSkillName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	lastHyphen := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastHyphen = false
		} else if b.Len() > 0 && !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-")
	}
	if out == "" {
		return "skill"
	}
	return out
}

func servedAgentSkillName(frontmatterName any, slug string) string {
	if name, ok := frontmatterName.(string); ok && isValidAgentSkillName(name) {
		return name
	}
	if isValidAgentSkillName(slug) {
		return slug
	}
	return normalizeAgentSkillName(slug)
}

func splitSkillMarkdown(skillMD string) (map[string]any, string, bool) {
	fm := map[string]any{}
	readLine := func(from int) (string, int, bool) {
		if from >= len(skillMD) {
			return "", from, false
		}
		idx := strings.IndexByte(skillMD[from:], '\n')
		if idx < 0 {
			return strings.TrimSuffix(skillMD[from:], "\r"), len(skillMD), true
		}
		end := from + idx
		return strings.TrimSuffix(skillMD[from:end], "\r"), end + 1, true
	}
	first, next, ok := readLine(0)
	if !ok || first != "---" {
		return fm, skillMD, false
	}
	contentStart := next
	closeStart := -1
	closeNext := -1
	for p := contentStart; p < len(skillMD); {
		line, n, ok := readLine(p)
		if !ok {
			break
		}
		if line == "---" {
			closeStart = p
			closeNext = n
			break
		}
		p = n
	}
	if closeStart < 0 {
		return fm, skillMD, false
	}
	rawFM := skillMD[contentStart:closeStart]
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(rawFM), &parsed); err == nil && parsed != nil {
		fm = parsed
	}
	return fm, skillMD[closeNext:], true
}

func normalizePublishedSkillMD(skillMD, slug, fallbackDescription string) ([]byte, map[string]any, string, string) {
	fm, body, _ := splitSkillMarkdown(skillMD)
	name := servedAgentSkillName(fm["name"], slug)
	fm["name"] = name
	description := ""
	if existing, ok := fm["description"].(string); ok && strings.TrimSpace(existing) != "" {
		description = existing
	} else {
		description = SingleLineDescription(fallbackDescription)
		fm["description"] = description
	}
	yamlBytes, err := yaml.Marshal(fm)
	if err != nil {
		yamlBytes = []byte("name: " + name + "\n")
		if description != "" {
			yamlBytes = append(yamlBytes, []byte("description: "+description+"\n")...)
		}
	}
	var out bytes.Buffer
	out.WriteString("---\n")
	out.Write(yamlBytes)
	if len(yamlBytes) == 0 || yamlBytes[len(yamlBytes)-1] != '\n' {
		out.WriteByte('\n')
	}
	out.WriteString("---\n")
	out.WriteString(body)
	return out.Bytes(), fm, name, description
}
