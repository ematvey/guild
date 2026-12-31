package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
	"guild.dev/server/pkg/skills"
)

var skillSyncMu sync.Mutex

type syncEntry struct {
	skills.SyncSkillEntry
	Publisher   string `json:"publisher"`
	PublishedAt string `json:"published_at"`
}

func skillRoot() (string, error) {
	home := os.Getenv("GUILD_SKILLS_ROOT")
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(home, ".agents", "skills"), nil
}

// Serialize the initial pull with pushes. Only registry installs belonging to
// this Guild server can be replaced or removed.
func (link machineLink) syncSkills(ctx context.Context, payload []byte) (any, error) {
	skillSyncMu.Lock()
	defer skillSyncMu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if payload == nil {
		var err error
		payload, err = link.download(ctx, strings.TrimRight(link.cfg.ServerURL, "/")+"/api/v1/skills/sync-payload", skills.MaxBundleBytes)
		if err != nil {
			return nil, err
		}
	}
	var desired struct {
		Skills []syncEntry `json:"skills"`
	}
	if err := json.Unmarshal(payload, &desired); err != nil || desired.Skills == nil {
		return nil, fmt.Errorf("missing skills array")
	}
	root, err := skillRoot()
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	updated, removed, failed := []string{}, []string{}, []map[string]string{}
	for _, entry := range desired.Skills {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		wanted[entry.Slug] = true
		if err := link.installSkill(ctx, entry, root); err != nil {
			failed = append(failed, map[string]string{"slug": entry.Slug, "error": err.Error()})
		} else {
			updated = append(updated, entry.Slug)
		}
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slug := dir.Name()
		if !dir.IsDir() || wanted[slug] || !skills.ValidSkillSlug(slug) || !link.ownsSkill(root, slug) {
			continue
		}
		if err = os.RemoveAll(filepath.Join(root, slug)); err != nil {
			failed = append(failed, map[string]string{"slug": slug, "error": err.Error()})
		} else {
			removed = append(removed, slug)
		}
	}
	return map[string]any{"updated": updated, "removed": removed, "failed": failed}, nil
}

func (link machineLink) ownsSkill(root, slug string) bool {
	path := filepath.Join(root, slug)
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.OpenInRoot(path, "agents/guild.yaml")
	if err != nil {
		return false
	}
	defer f.Close()
	var sidecar struct{ Source, Slug, Server, Machine string }
	if err = yaml.NewDecoder(f).Decode(&sidecar); err != nil {
		return false
	}
	return sidecar.Source == "registry" && sidecar.Slug == slug && (sidecar.Server == "" || sidecar.Server == link.cfg.ServerURL) && (sidecar.Machine == "" || sidecar.Machine == link.cfg.MachineID)
}

func (link machineLink) installSkill(ctx context.Context, entry syncEntry, root string) error {
	if !skills.ValidSkillSlug(entry.Slug) || !filepath.IsLocal(entry.Slug) || entry.Version == "" || entry.Version == "." || entry.Version == ".." {
		return fmt.Errorf("invalid skill slug or version")
	}
	dest := filepath.Join(root, entry.Slug)
	_, err := os.Lstat(dest)
	existing := err == nil
	if existing && !link.ownsSkill(root, entry.Slug) {
		return fmt.Errorf("skill folder belongs to another installation or a local user")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Fetch only from the paired registry. A sync payload cannot select
	// another host or an unrelated endpoint on the Guild server.
	if strings.ContainsAny(entry.Version, "/\\") {
		return fmt.Errorf("invalid skill version")
	}
	endpoint := strings.TrimRight(link.cfg.ServerURL, "/") + "/api/v1/registry/skill/" + entry.Slug + "/" + url.PathEscape(entry.Version) + "/bundle"
	bundle, err := link.download(ctx, endpoint, skills.MaxBundleBytes)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(bundle))
	if !strings.EqualFold(entry.BundleSHA256, digest) {
		return fmt.Errorf("bundle SHA-256 mismatch")
	}
	parsed, err := skills.ParseBundle(bundle)
	if err != nil {
		return err
	}
	if parsed.Manifest.Slug != entry.Slug || parsed.Manifest.Kind != "skill" || parsed.Manifest.Version != entry.Version || parsed.ReadFile("SKILL.md") == nil {
		return fmt.Errorf("unexpected skill manifest")
	}
	staging, err := os.MkdirTemp(root, ".guild-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	for _, item := range parsed.Entries {
		if !item.IsFile || item.Path == "manifest.json" {
			continue
		}
		if !fs.ValidPath(item.Path) || !validRelative(item.Path) || strings.Contains(item.Path, "\\") {
			return fmt.Errorf("invalid bundle path")
		}
		path := filepath.Join(staging, item.Path)
		if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err = os.WriteFile(path, item.Content, 0600); err != nil {
			return err
		}
	}
	provenance, err := yaml.Marshal(map[string]string{"source": "registry", "server": link.cfg.ServerURL, "machine": link.cfg.MachineID, "slug": entry.Slug, "version": entry.Version, "publisher": entry.Publisher, "published_at": entry.PublishedAt, "installed_at": time.Now().UTC().Format(time.RFC3339), "bundle_hash": "sha256:" + digest})
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Join(staging, "agents"), 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(staging, "agents", "guild.yaml"), provenance, 0600); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !existing {
		return os.Rename(staging, dest)
	}
	backup := staging + ".old"
	if err = os.Rename(dest, backup); err != nil {
		return err
	}
	if err = os.Rename(staging, dest); err != nil {
		return errors.Join(err, os.Rename(backup, dest))
	}
	return os.RemoveAll(backup)
}
