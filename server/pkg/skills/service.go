package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/s3"
)

// Actor identifies the Member publishing, managing, or reading Skills.
type Actor struct {
	OrgID  string
	UserID string
	Role   string
	Label  string
}

// SkillDetail is the wire payload returned by GET /api/v1/skills/{slug}.
type SkillDetail struct {
	Slug            string       `json:"slug"`
	Description     string       `json:"description"`
	LatestVersion   *string      `json:"latest_version"`
	Versions        []VersionRow `json:"versions"`
	ForkedFrom      *string      `json:"forked_from"`
	MaintainerGated bool         `json:"maintainer_gated"`
	Owner           *Owner       `json:"owner"`
	Installs        int          `json:"installs"`
	PinCounts       []PinCount   `json:"pin_counts"`
	MyInstall       *InstallRow  `json:"my_install"`
	ReadStats       *ReadStats   `json:"read_stats"`
	Tombstoned      bool         `json:"tombstoned"`
}

// SkillSource is the wire payload returned by GET /api/v1/skills/{slug}/source.
type SkillSource struct {
	Version string       `json:"version"`
	SkillMD string       `json:"skill_md"`
	Files   []SourceFile `json:"files"`
}

// ReadSkillInlineTotalLimit caps the combined byte size of inline supporting
// file contents returned by ReadSkill across all files in a bundle.
const ReadSkillInlineTotalLimit = 512 * 1024

// SkillReadResult is returned by ReadSkill (used by MCP skill_read).
type SkillReadResult struct {
	Slug        string       `json:"slug"`
	Version     string       `json:"version"`
	Description string       `json:"description"`
	SkillMD     string       `json:"skill_md"`
	Files       []SourceFile `json:"files"`
	OwnerLabel  *string      `json:"owner_label,omitempty"`
	Publisher   *string      `json:"publisher,omitempty"`
	PublishedAt *string      `json:"published_at,omitempty"`
	ForkedFrom  *string      `json:"forked_from,omitempty"`
}

// SyncSkillEntry is one desired install in GET /api/v1/skills/sync-payload.
type SyncSkillEntry struct {
	Slug         string `json:"slug"`
	Version      string `json:"version"`
	BundleURL    string `json:"bundle_url"`
	BundleSHA256 string `json:"bundle_sha256"`
}

// SyncPayload is returned by GET /api/v1/skills/sync-payload for paired-Machine convergence.
type SyncPayload struct {
	Skills []SyncSkillEntry `json:"skills"`
}

// InstalledSkillSummary summarizes one installed Skill for per-Turn discovery.
type InstalledSkillSummary struct {
	Slug        string `json:"slug"`
	Version     string `json:"version"`
	Description string `json:"description"`
}

// MatchedSkill carries a matched installed Skill's full SKILL.md body for per-Turn injection.
type MatchedSkill struct {
	Slug        string `json:"slug"`
	Version     string `json:"version"`
	Description string `json:"description"`
	SkillMD     string `json:"skill_md"`
	MatchReason string `json:"match_reason"`
}

// TurnSkills is the assembled per-Turn Skills discovery and instruction payload.
type TurnSkills struct {
	Catalog      []InstalledSkillSummary `json:"catalog"`
	Matched      []MatchedSkill          `json:"matched"`
	Instructions string                  `json:"instructions"`
}

// Service coordinates Skill publishing, S3 bundle storage, PG read analytics, and per-Turn discovery.
type Service struct {
	store           *Store
	objects         s3.Store
	selfBaseURL     string
	onInstallChange func(orgID, userID string)
}

// ServiceOption configures optional hooks on Service.
type ServiceOption func(*Service)

// WithOnInstallChange registers a callback invoked whenever a member's installed Skills change.
func WithOnInstallChange(fn func(orgID, userID string)) ServiceOption {
	return func(s *Service) {
		s.onInstallChange = fn
	}
}

// WithSelfBaseURL sets the server base URL used to construct bundle download URLs in SyncPayload.
func WithSelfBaseURL(baseURL string) ServiceOption {
	return func(s *Service) {
		s.selfBaseURL = strings.TrimRight(baseURL, "/")
	}
}

// NewService creates a Skills Service.
func NewService(store *Store, objects s3.Store, opts ...ServiceOption) *Service {
	s := &Service{
		store:   store,
		objects: objects,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Store returns the underlying PostgreSQL Store.
func (s *Service) Store() *Store { return s.store }

// Objects returns the underlying S3 object Store.
func (s *Service) Objects() s3.Store { return s.objects }

// RecordRead records a Skill read event in PostgreSQL skill_read_events.
func (s *Service) RecordRead(ctx context.Context, orgID, skillID, userID string) error {
	return s.store.RecordRead(ctx, orgID, skillID, userID)
}

// ReadStats returns PostgreSQL skill_read_events analytics for skillID.
func (s *Service) ReadStats(ctx context.Context, orgID, skillID string) (*ReadStats, error) {
	return s.store.ReadStats(ctx, orgID, skillID)
}

// PublishSkill creates a new Skill (or republishes a tombstoned slug) and auto-installs for actor.
func (s *Service) PublishSkill(
	ctx context.Context,
	actor Actor,
	slug, description, bodyMD string,
	extraFiles map[string]string,
	ownerTeamID *string,
) (string, error) {
	slug = strings.TrimSpace(slug)
	if !ValidSkillSlug(slug) {
		return "", errBadRequest("manifest slug must be [a-z0-9_-] and 1-64 chars")
	}
	desc := SingleLineDescription(description)
	if desc == "" {
		desc = ExtractFrontmatterDescription(bodyMD)
	}
	for p := range extraFiles {
		if err := ValidateExtraFilePath(p); err != nil {
			return "", errBadRequest(err.Error())
		}
	}

	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return "", err
	}
	if ctrl != nil && !ctrl.Tombstoned {
		return "", errConflict("slug_taken", "a skill with this slug already exists")
	}
	if ownerTeamID != nil && *ownerTeamID != "" {
		ok, err := s.store.IsTeamMember(ctx, actor.OrgID, *ownerTeamID, actor.UserID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errForbidden("you are not a member of that team")
		}
	}
	versions, err := s.store.ItemVersions(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return "", err
	}
	version := NextVersion(versions)

	bundle, manifest, err := buildSkillBundle(slug, version, desc, bodyMD, extraFiles)
	if err != nil {
		return "", err
	}
	if err := ValidateSkillFrontmatter([]byte(bodyMD)); err != nil {
		return "", errBadRequest(err.Error())
	}
	if ctrl != nil && ctrl.Tombstoned {
		if err := s.store.ClearTombstone(ctx, actor.OrgID, "skill", slug); err != nil {
			return "", err
		}
	}
	if err := s.PublishRegistryBundle(ctx, actor, "skill", slug, version, desc, manifest, bundle); err != nil {
		return "", err
	}
	if ownerTeamID != nil && *ownerTeamID != "" {
		if err := s.store.SetOwnerTeam(ctx, actor.OrgID, "skill", slug, *ownerTeamID); err != nil {
			return "", err
		}
	}
	s.autoInstall(ctx, actor, slug, version)
	return version, nil
}

// UpdateSkill publishes the next version of an existing live Skill and auto-installs for actor.
func (s *Service) UpdateSkill(
	ctx context.Context,
	actor Actor,
	slug, description, bodyMD string,
	extraFiles map[string]string,
) (string, error) {
	slug = strings.TrimSpace(slug)
	if !ValidSkillSlug(slug) {
		return "", errBadRequest("invalid skill slug")
	}
	for p := range extraFiles {
		if err := ValidateExtraFilePath(p); err != nil {
			return "", errBadRequest(err.Error())
		}
	}
	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return "", err
	}
	if ctrl == nil || ctrl.Tombstoned {
		return "", errNotFound("no such skill")
	}
	desc := SingleLineDescription(description)
	if desc == "" {
		desc = ctrl.Description
	}
	versions, err := s.store.ItemVersions(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return "", err
	}
	version := NextVersion(versions)
	bundle, manifest, err := buildSkillBundle(slug, version, desc, bodyMD, extraFiles)
	if err != nil {
		return "", err
	}
	if err := s.PublishRegistryBundle(ctx, actor, "skill", slug, version, desc, manifest, bundle); err != nil {
		return "", err
	}
	s.autoInstall(ctx, actor, slug, version)
	return version, nil
}

// PublishOrUpdateSkill creates a new Skill when slug does not exist (or is tombstoned),
// or publishes the next version when slug already exists.
func (s *Service) PublishOrUpdateSkill(
	ctx context.Context,
	actor Actor,
	slug, description, bodyMD string,
	extraFiles map[string]string,
	ownerTeamID *string,
) (version string, created bool, err error) {
	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", strings.TrimSpace(slug))
	if err != nil {
		return "", false, err
	}
	if ctrl == nil || ctrl.Tombstoned {
		v, err := s.PublishSkill(ctx, actor, slug, description, bodyMD, extraFiles, ownerTeamID)
		return v, true, err
	}
	v, err := s.UpdateSkill(ctx, actor, slug, description, bodyMD, extraFiles)
	return v, false, err
}

// ForkSkill creates a new Skill at v1 seeded from an existing Skill version's bundle.
func (s *Service) ForkSkill(
	ctx context.Context,
	actor Actor,
	slug, forkedFrom, fromVersion, description string,
	ownerTeamID *string,
) (string, error) {
	if !ValidSkillSlug(slug) {
		return "", errBadRequest("manifest slug must be [a-z0-9_-] and 1-64 chars")
	}
	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return "", err
	}
	if ctrl != nil && !ctrl.Tombstoned {
		return "", errConflict("slug_taken", "a skill with this slug already exists")
	}
	if ownerTeamID != nil && *ownerTeamID != "" {
		ok, err := s.store.IsTeamMember(ctx, actor.OrgID, *ownerTeamID, actor.UserID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errForbidden("you are not a member of that team")
		}
	}

	sourceSlug := forkedFrom
	sourceVer := fromVersion
	if at := strings.LastIndex(forkedFrom, "@"); at > 0 {
		sourceSlug = forkedFrom[:at]
		if sourceVer == "" {
			sourceVer = forkedFrom[at+1:]
		}
	}
	if sourceVer == "" {
		srcCtrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", sourceSlug)
		if err != nil {
			return "", err
		}
		if srcCtrl == nil || srcCtrl.LatestVersion == nil {
			return "", errNotFound("no such source skill")
		}
		sourceVer = *srcCtrl.LatestVersion
	}

	meta, err := s.store.GetVersionMeta(ctx, actor.OrgID, "skill", sourceSlug, sourceVer)
	if err != nil {
		return "", err
	}
	if meta == nil {
		return "", errNotFound("no such source skill version")
	}
	rawBytes, err := s.objects.Get(ctx, meta.ObjectKey)
	if err != nil {
		return "", errInternal(fmt.Sprintf("object store read failed: %v", err))
	}
	parsed, err := ParseBundle(rawBytes)
	if err != nil {
		return "", err
	}

	forkDesc := SingleLineDescription(description)
	if forkDesc == "" {
		forkDesc = SingleLineDescription(parsed.Manifest.Description)
	}
	manifest := Manifest{Kind: "skill", Slug: slug, Version: "v1", Description: forkDesc}
	if err := ValidateManifest(manifest); err != nil {
		return "", errBadRequest(err.Error())
	}
	manifestBytes, _ := json.Marshal(manifest)
	files := map[string][]byte{"manifest.json": manifestBytes}
	for _, entry := range parsed.Entries {
		if entry.IsFile && entry.Path != "manifest.json" {
			files[entry.Path] = entry.Content
		}
	}
	bundle, err := PackBundle(files)
	if err != nil {
		return "", errInternal(err.Error())
	}
	skillMD := parsed.ReadFile("SKILL.md")
	if skillMD == nil {
		return "", errBadRequest("skill bundles must contain SKILL.md at the root")
	}
	if err := ValidateSkillFrontmatter(skillMD); err != nil {
		return "", errBadRequest(err.Error())
	}
	if ctrl != nil && ctrl.Tombstoned {
		if err := s.store.ClearTombstone(ctx, actor.OrgID, "skill", slug); err != nil {
			return "", err
		}
	}
	if err := s.PublishRegistryBundle(ctx, actor, "skill", slug, "v1", forkDesc, manifest, bundle); err != nil {
		return "", err
	}
	provenance := sourceSlug + "@" + sourceVer
	_ = s.store.SetForkedFrom(ctx, actor.OrgID, "skill", slug, provenance)
	if ownerTeamID != nil && *ownerTeamID != "" {
		_ = s.store.SetOwnerTeam(ctx, actor.OrgID, "skill", slug, *ownerTeamID)
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, "registry.forked", map[string]any{
		"slug":        slug,
		"version":     "v1",
		"forked_from": provenance,
		"user_id":     actor.UserID,
		"actor":       actor.Label,
	})
	s.autoInstall(ctx, actor, slug, "v1")
	return "v1", nil
}

// PublishRegistryBundle validates bundle bytes, uploads to S3, upserts PostgreSQL rows, and emits events.
func (s *Service) PublishRegistryBundle(
	ctx context.Context,
	actor Actor,
	kind, slug, version, description string,
	manifest any,
	bundleBytes []byte,
) error {
	parsed, err := ParseBundle(bundleBytes)
	if err != nil {
		return err
	}
	var proj *SkillProjection
	if kind == "skill" {
		skillMD := parsed.ReadFile("SKILL.md")
		if skillMD == nil {
			return errBadRequest("skill bundles must contain SKILL.md at the root")
		}
		if err := ValidateSkillFrontmatter(skillMD); err != nil {
			return errBadRequest(err.Error())
		}
		files := make([]FileMeta, 0, len(parsed.Entries))
		for _, e := range parsed.Entries {
			if !e.IsFile {
				continue
			}
			files = append(files, FileMeta{
				Path:   e.Path,
				Size:   len(e.Content),
				SHA256: crypto.SHA256Hex(e.Content),
			})
		}
		proj = &SkillProjection{
			MDText: string(skillMD),
			Files:  files,
		}
	}

	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, kind, slug)
	if err != nil {
		return err
	}
	isTeamMember := false
	if ctrl != nil && ctrl.OwnerTeamID != nil {
		isTeamMember, _ = s.store.IsTeamMember(ctx, actor.OrgID, *ctrl.OwnerTeamID, actor.UserID)
	}

	bundleSHA := crypto.SHA256Hex(bundleBytes)
	objectKey := fmt.Sprintf("org/%s/registry/%s/%s/%s/%s.tar.gz", actor.OrgID, kind, slug, version, bundleSHA)
	if err := s.objects.Put(ctx, objectKey, bundleBytes, "application/gzip"); err != nil {
		return errInternal(fmt.Sprintf("object store write failed: %v", err))
	}

	created, err := s.store.UpsertVersion(
		ctx,
		actor.OrgID, kind, slug, version, description,
		manifest, objectKey, bundleSHA, actor.UserID,
		proj,
		&PublishGateCheck{
			UserID:       actor.UserID,
			Role:         actor.Role,
			IsTeamMember: isTeamMember,
		},
	)
	if err != nil {
		return err
	}

	eventKind := "registry.updated"
	if created {
		eventKind = "registry.published"
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, eventKind, map[string]any{
		"kind":    kind,
		"slug":    slug,
		"version": version,
		"user_id": actor.UserID,
		"actor":   actor.Label,
	})
	return nil
}

// GetDetail assembles the full detail view for slug including PostgreSQL read_stats.
func (s *Service) GetDetail(ctx context.Context, orgID, userID, slug string) (*SkillDetail, error) {
	ctrl, err := s.store.ItemControl(ctx, orgID, "skill", slug)
	if err != nil {
		return nil, err
	}
	if ctrl == nil {
		return nil, errNotFound("no such skill")
	}
	versions, err := s.store.ItemVersions(ctx, orgID, "skill", slug)
	if err != nil {
		return nil, err
	}
	installs, err := s.store.InstallCount(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	pinCounts, err := s.store.PinCounts(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	myInstall, err := s.store.ByUserAndSlug(ctx, orgID, userID, slug)
	if err != nil {
		return nil, err
	}
	owner, err := s.store.OwnerEntry(ctx, orgID, ctrl.OwnerUserID, ctrl.OwnerTeamID)
	if err != nil {
		return nil, err
	}
	readStats, err := s.store.ReadStats(ctx, orgID, ctrl.ID)
	if err != nil {
		return nil, err
	}
	return &SkillDetail{
		Slug:            slug,
		Description:     ctrl.Description,
		LatestVersion:   ctrl.LatestVersion,
		Versions:        versions,
		ForkedFrom:      ctrl.ForkedFrom,
		MaintainerGated: ctrl.MaintainerGated,
		Owner:           owner,
		Installs:        installs,
		PinCounts:       pinCounts,
		MyInstall:       myInstall,
		ReadStats:       readStats,
		Tombstoned:      ctrl.Tombstoned,
	}, nil
}

// GetSource returns SKILL.md and extra bundle files (with inline UTF-8 content up to 256 KiB).
func (s *Service) GetSource(ctx context.Context, orgID, userID, slug, requestedVersion string) (*SkillSource, error) {
	ctrl, err := s.store.ItemControl(ctx, orgID, "skill", slug)
	if err != nil {
		return nil, err
	}
	if ctrl == nil {
		return nil, errNotFound("no such skill")
	}
	version := requestedVersion
	if version == "" {
		if inst, _ := s.store.ByUserAndSlug(ctx, orgID, userID, slug); inst != nil && inst.PinnedVersion != nil {
			version = *inst.PinnedVersion
		}
	}
	if version == "" && ctrl.LatestVersion != nil {
		version = *ctrl.LatestVersion
	}
	if version == "" {
		return nil, errNotFound("no such skill version")
	}
	meta, err := s.store.GetVersionMeta(ctx, orgID, "skill", slug, version)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, errNotFound("no such skill version")
	}

	inlineContents := s.loadInlineFileContents(ctx, meta.ObjectKey, meta.Files, false, 0)
	outFiles := make([]SourceFile, 0, len(meta.Files))
	for _, f := range meta.Files {
		if f.Path == "manifest.json" {
			continue
		}
		var contentPtr *string
		if txt, ok := inlineContents[f.Path]; ok {
			v := txt
			contentPtr = &v
		}
		outFiles = append(outFiles, SourceFile{
			Path:    f.Path,
			Size:    f.Size,
			SHA256:  f.SHA256,
			Content: contentPtr,
		})
	}
	md := ""
	if meta.SkillMDText != nil {
		md = *meta.SkillMDText
	}
	return &SkillSource{
		Version: version,
		SkillMD: md,
		Files:   outFiles,
	}, nil
}

// ReadSkill resolves a Skill version, records the read in PostgreSQL skill_read_events,
// auto-installs unpinned on first use, and returns SKILL.md plus supporting bundle files
// with bounded inline UTF-8 text contents.
func (s *Service) ReadSkill(ctx context.Context, orgID, userID, slug, requestedVersion string) (*SkillReadResult, error) {
	ctrl, err := s.store.ItemControl(ctx, orgID, "skill", slug)
	if err != nil {
		return nil, err
	}
	if ctrl == nil {
		return nil, errNotFound("no such skill")
	}
	inst, _ := s.store.ByUserAndSlug(ctx, orgID, userID, slug)
	version := requestedVersion
	if version == "" && inst != nil && inst.PinnedVersion != nil {
		version = *inst.PinnedVersion
	}
	if version == "" && ctrl.LatestVersion != nil {
		version = *ctrl.LatestVersion
	}
	if version == "" {
		return nil, errNotFound("no such skill version")
	}
	meta, err := s.store.GetVersionMeta(ctx, orgID, "skill", slug, version)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, errNotFound("no such skill version")
	}

	// Record read analytics into PostgreSQL skill_read_events.
	if err := s.store.RecordRead(ctx, orgID, ctrl.ID, userID); err != nil {
		return nil, err
	}

	// Install-on-use (unpinned) when live and not yet installed.
	if !ctrl.Tombstoned && inst == nil && userID != "" {
		if _, ierr := s.store.Install(ctx, orgID, userID, slug, nil); ierr == nil {
			s.notifyInstallChange(orgID, userID)
		}
	}

	md := ""
	if meta.SkillMDText != nil {
		md = *meta.SkillMDText
	}
	inlineContents := s.loadInlineFileContents(ctx, meta.ObjectKey, meta.Files, true, ReadSkillInlineTotalLimit)
	files := make([]SourceFile, 0, len(meta.Files))
	for _, f := range meta.Files {
		if f.Path == "manifest.json" || f.Path == "SKILL.md" {
			continue
		}
		var contentPtr *string
		if txt, ok := inlineContents[f.Path]; ok {
			v := txt
			contentPtr = &v
		}
		files = append(files, SourceFile{
			Path:    f.Path,
			Size:    f.Size,
			SHA256:  f.SHA256,
			Content: contentPtr,
		})
	}
	return &SkillReadResult{
		Slug:        slug,
		Version:     version,
		Description: ctrl.Description,
		SkillMD:     md,
		Files:       files,
		OwnerLabel:  ctrl.OwnerLabel,
		Publisher:   meta.PublisherLabel,
		PublishedAt: meta.PublishedAt,
		ForkedFrom:  ctrl.ForkedFrom,
	}, nil
}

// SearchSkills searches the org's live Skill catalog.
func (s *Service) SearchSkills(ctx context.Context, orgID, query string, limit int) ([]SearchRow, error) {
	return s.store.SearchSkills(ctx, orgID, query, limit)
}

// Install installs slug for actor (optional pinnedVersion) and invokes OnInstallChange.
func (s *Service) Install(ctx context.Context, actor Actor, slug string, pinnedVersion *string) (*InstallRow, error) {
	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return nil, err
	}
	if ctrl == nil || ctrl.Tombstoned {
		return nil, errNotFound("no such skill")
	}
	if pinnedVersion != nil && *pinnedVersion != "" {
		if _, err := s.store.GetVersion(ctx, actor.OrgID, "skill", slug, *pinnedVersion); err != nil {
			return nil, err
		}
	} else {
		pinnedVersion = nil
	}
	inst, err := s.store.Install(ctx, actor.OrgID, actor.UserID, slug, pinnedVersion)
	if err != nil {
		return nil, err
	}
	ver := ctrl.LatestVersion
	if inst.PinnedVersion != nil {
		ver = inst.PinnedVersion
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, "skill.installed", map[string]any{
		"slug":    slug,
		"version": ver,
		"user_id": actor.UserID,
		"actor":   actor.Label,
	})
	s.notifyInstallChange(actor.OrgID, actor.UserID)
	return inst, nil
}

// Uninstall removes slug from actor's installed Skills and invokes OnInstallChange.
func (s *Service) Uninstall(ctx context.Context, actor Actor, slug string) error {
	if err := s.store.Uninstall(ctx, actor.OrgID, actor.UserID, slug); err != nil {
		return err
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, "skill.uninstalled", map[string]any{
		"slug":    slug,
		"user_id": actor.UserID,
		"actor":   actor.Label,
	})
	s.notifyInstallChange(actor.OrgID, actor.UserID)
	return nil
}

// SetPin pins or unpins (when version == nil) an installed Skill and invokes OnInstallChange.
func (s *Service) SetPin(ctx context.Context, actor Actor, slug string, version *string) (*InstallRow, error) {
	if version != nil && *version != "" {
		if _, err := s.store.GetVersion(ctx, actor.OrgID, "skill", slug, *version); err != nil {
			return nil, err
		}
	} else {
		version = nil
	}
	inst, err := s.store.SetPin(ctx, actor.OrgID, actor.UserID, slug, version)
	if err != nil {
		return nil, err
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, "skill.pinned", map[string]any{
		"slug":    slug,
		"version": version,
		"user_id": actor.UserID,
		"actor":   actor.Label,
	})
	s.notifyInstallChange(actor.OrgID, actor.UserID)
	return inst, nil
}

// SetGate toggles maintainer_gated on slug (owner, owner-team member, or admin only).
func (s *Service) SetGate(ctx context.Context, actor Actor, slug string, enabled bool) error {
	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return err
	}
	if ctrl == nil {
		return errNotFound("no such skill")
	}
	if err := s.assertCanManage(ctx, actor, ctrl); err != nil {
		return err
	}
	return s.store.SetGate(ctx, actor.OrgID, "skill", slug, enabled)
}

// Unpublish tombstones slug (owner, owner-team member, or admin only).
func (s *Service) Unpublish(ctx context.Context, actor Actor, slug string) error {
	ctrl, err := s.store.ItemControl(ctx, actor.OrgID, "skill", slug)
	if err != nil {
		return err
	}
	if ctrl == nil {
		return errNotFound("no such skill")
	}
	if err := s.assertCanManage(ctx, actor, ctrl); err != nil {
		return err
	}
	if err := s.store.MarkUnpublished(ctx, actor.OrgID, "skill", slug); err != nil {
		return err
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, "registry.unpublished", map[string]any{
		"slug":    slug,
		"user_id": actor.UserID,
		"actor":   actor.Label,
	})
	return nil
}

// SyncPayload builds the desired Skill install list for paired-Machine convergence.
func (s *Service) SyncPayload(ctx context.Context, orgID, userID string) (*SyncPayload, error) {
	installs, err := s.store.ListInstallsForUser(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	entries := make([]SyncSkillEntry, 0, len(installs))
	for _, inst := range installs {
		ctrl, err := s.store.ItemControl(ctx, orgID, "skill", inst.Slug)
		if err != nil || ctrl == nil || ctrl.Tombstoned {
			continue
		}
		ver := ""
		if inst.PinnedVersion != nil {
			ver = *inst.PinnedVersion
		} else if ctrl.LatestVersion != nil {
			ver = *ctrl.LatestVersion
		}
		if ver == "" {
			continue
		}
		sv, err := s.store.GetVersion(ctx, orgID, "skill", inst.Slug, ver)
		if err != nil || sv == nil {
			continue
		}
		sha := ""
		if sv.BundleSHA256 != nil {
			sha = *sv.BundleSHA256
		}
		path := fmt.Sprintf("/api/v1/registry/skill/%s/%s/bundle", url.PathEscape(inst.Slug), url.PathEscape(ver))
		if s.selfBaseURL != "" {
			path = s.selfBaseURL + path
		}
		entries = append(entries, SyncSkillEntry{
			Slug:         inst.Slug,
			Version:      ver,
			BundleURL:    path,
			BundleSHA256: sha,
		})
	}
	return &SyncPayload{Skills: entries}, nil
}

var (
	reExplicitMention = regexp.MustCompile(`(?:^|[\s(])[/\$@]([a-z0-9][a-z0-9_-]{0,63})\b`)
	reTokenWord       = regexp.MustCompile(`[a-z0-9]{3,}`)
)

var stopWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "that": {}, "this": {},
	"into": {}, "your": {}, "you": {}, "are": {}, "use": {}, "can": {}, "how": {},
	"all": {}, "any": {}, "not": {}, "our": {}, "please": {}, "help": {}, "skill": {},
}

// AssembleTurnSkills builds the per-Turn Skills catalog summary and matched Skill bodies
// for automatic discovery and system instruction injection.
func (s *Service) AssembleTurnSkills(ctx context.Context, orgID, userID, promptText string) (*TurnSkills, error) {
	installs, err := s.store.ListInstallsForUser(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}

	result := &TurnSkills{
		Catalog: []InstalledSkillSummary{},
		Matched: []MatchedSkill{},
	}

	lowerPrompt := strings.ToLower(promptText)
	explicitSlugs := make(map[string]bool)
	for _, m := range reExplicitMention.FindAllStringSubmatch(lowerPrompt, -1) {
		if len(m) == 2 {
			explicitSlugs[m[1]] = true
		}
	}
	promptTokens := extractKeywords(lowerPrompt)

	const maxInjectedChars = 32 * 1024
	injectedChars := 0

	for _, inst := range installs {
		ctrl, err := s.store.ItemControl(ctx, orgID, "skill", inst.Slug)
		if err != nil || ctrl == nil || ctrl.Tombstoned {
			continue
		}
		ver := ""
		if inst.PinnedVersion != nil {
			ver = *inst.PinnedVersion
		} else if ctrl.LatestVersion != nil {
			ver = *ctrl.LatestVersion
		}
		if ver == "" {
			continue
		}

		result.Catalog = append(result.Catalog, InstalledSkillSummary{
			Slug:        inst.Slug,
			Version:     ver,
			Description: ctrl.Description,
		})

		reason := matchSkillReason(inst.Slug, ctrl.Description, lowerPrompt, explicitSlugs, promptTokens)
		if reason == "" {
			continue
		}
		meta, err := s.store.GetVersionMeta(ctx, orgID, "skill", inst.Slug, ver)
		if err != nil || meta == nil || meta.SkillMDText == nil {
			continue
		}
		body := strings.TrimSpace(*meta.SkillMDText)
		if body == "" {
			continue
		}
		if injectedChars+len(body) > maxInjectedChars && len(result.Matched) > 0 {
			continue
		}
		injectedChars += len(body)
		result.Matched = append(result.Matched, MatchedSkill{
			Slug:        inst.Slug,
			Version:     ver,
			Description: ctrl.Description,
			SkillMD:     body,
			MatchReason: reason,
		})
	}

	result.Instructions = renderTurnSkillsInstructions(result.Catalog, result.Matched)
	return result, nil
}

func matchSkillReason(slug, description, lowerPrompt string, explicit map[string]bool, promptTokens map[string]struct{}) string {
	if strings.TrimSpace(lowerPrompt) == "" {
		return ""
	}
	lowerSlug := strings.ToLower(slug)
	if explicit[lowerSlug] {
		return "explicit_mention"
	}
	// Exact slug phrase (with hyphens/underscores or spaces) in prompt text.
	spacedSlug := strings.NewReplacer("-", " ", "_", " ").Replace(lowerSlug)
	if strings.Contains(lowerPrompt, lowerSlug) || (len(spacedSlug) >= 4 && strings.Contains(lowerPrompt, spacedSlug)) {
		return "slug_match"
	}
	if len(promptTokens) == 0 {
		return ""
	}
	skillTokens := extractKeywords(lowerSlug + " " + strings.ToLower(description))
	overlap := 0
	for tok := range skillTokens {
		if _, ok := promptTokens[tok]; ok {
			overlap++
		}
	}
	if overlap >= 2 || (overlap == 1 && len(skillTokens) <= 2) {
		return "keyword_match"
	}
	return ""
}

func extractKeywords(s string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, w := range reTokenWord.FindAllString(s, -1) {
		if _, stop := stopWords[w]; stop {
			continue
		}
		out[w] = struct{}{}
	}
	return out
}

func renderTurnSkillsInstructions(catalog []InstalledSkillSummary, matched []MatchedSkill) string {
	if len(catalog) == 0 && len(matched) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Skills\n\n")
	if len(catalog) > 0 {
		b.WriteString("Installed Skills available for this member (call `skill_read` to load full instructions and supporting bundle files, `skill_search` to discover org Skills, or `skill_publish` to share a reusable Skill):\n")
		for _, item := range catalog {
			if item.Description != "" {
				fmt.Fprintf(&b, "- `%s` (%s): %s\n", item.Slug, item.Version, item.Description)
			} else {
				fmt.Fprintf(&b, "- `%s` (%s)\n", item.Slug, item.Version)
			}
		}
	}
	if len(matched) > 0 {
		b.WriteString("\n### Active Skills for this Turn\n")
		for _, m := range matched {
			fmt.Fprintf(&b, "\n#### Skill: `%s` (%s)\n\n%s\n", m.Slug, m.Version, m.SkillMD)
		}
	}
	return strings.TrimSpace(b.String())
}

func (s *Service) assertCanManage(ctx context.Context, actor Actor, ctrl *ItemControl) error {
	if actor.Role == "admin" {
		return nil
	}
	if ctrl.OwnerUserID != nil && *ctrl.OwnerUserID == actor.UserID {
		return nil
	}
	if ctrl.OwnerTeamID != nil {
		ok, err := s.store.IsTeamMember(ctx, actor.OrgID, *ctrl.OwnerTeamID, actor.UserID)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return errForbidden("only the skill's owner or its team can change it")
}

func (s *Service) autoInstall(ctx context.Context, actor Actor, slug, version string) {
	if _, err := s.store.Install(ctx, actor.OrgID, actor.UserID, slug, nil); err != nil {
		return
	}
	_ = s.store.EmitEvent(ctx, actor.OrgID, "skill.installed", map[string]any{
		"slug":    slug,
		"version": version,
		"user_id": actor.UserID,
		"actor":   actor.Label,
	})
	s.notifyInstallChange(actor.OrgID, actor.UserID)
}

func (s *Service) notifyInstallChange(orgID, userID string) {
	if s.onInstallChange != nil {
		s.onInstallChange(orgID, userID)
	}
}

func isInlineUTF8Text(data []byte) bool {
	return bytes.IndexByte(data, 0) < 0 && utf8.Valid(data)
}

func (s *Service) loadInlineFileContents(
	ctx context.Context,
	objectKey string,
	files []FileMeta,
	skipSkillMD bool,
	maxTotalBytes int,
) map[string]string {
	wanted := make(map[string]struct{})
	for _, f := range files {
		if f.Path == "manifest.json" || (skipSkillMD && f.Path == "SKILL.md") {
			continue
		}
		if f.Size <= SourceFileInlineLimit {
			wanted[f.Path] = struct{}{}
		}
	}
	out := make(map[string]string)
	if len(wanted) == 0 || s.objects == nil {
		return out
	}
	raw, err := s.objects.Get(ctx, objectKey)
	if err != nil {
		return out
	}
	parsed, err := ParseBundle(raw)
	if err != nil {
		return out
	}
	totalBytes := 0
	for _, entry := range parsed.Entries {
		if !entry.IsFile {
			continue
		}
		if _, need := wanted[entry.Path]; !need {
			continue
		}
		if len(entry.Content) > SourceFileInlineLimit {
			continue
		}
		if !isInlineUTF8Text(entry.Content) {
			continue
		}
		if maxTotalBytes > 0 && totalBytes+len(entry.Content) > maxTotalBytes {
			continue
		}
		totalBytes += len(entry.Content)
		out[entry.Path] = string(entry.Content)
	}
	return out
}

func buildSkillBundle(slug, version, description, bodyMD string, extra map[string]string) ([]byte, Manifest, error) {
	m := Manifest{
		Kind:        "skill",
		Slug:        slug,
		Version:     version,
		Description: description,
	}
	if err := ValidateManifest(m); err != nil {
		return nil, Manifest{}, errBadRequest(err.Error())
	}
	manifestBytes, err := json.Marshal(m)
	if err != nil {
		return nil, Manifest{}, errInternal("failed to marshal manifest")
	}
	entries := map[string][]byte{
		"manifest.json": manifestBytes,
		"SKILL.md":      []byte(bodyMD),
	}
	for p, content := range extra {
		entries[p] = []byte(content)
	}
	packed, err := PackBundle(entries)
	if err != nil {
		return nil, Manifest{}, errInternal(err.Error())
	}
	return packed, m, nil
}
