package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/s3"
)

const (
	embedBatchSize             = 32
	contextEnrichMaxChunks     = 300
	contextEnrichConcurrency   = 4
	contextEnrichCallTimeout   = 15 * time.Second
	rerankLLMTimeout           = 20 * time.Second
	rerankCandidateMaxChars    = 1200
	rerankLLMCandidateMaxChars = 500
	autosaveCoalesceWindow     = 10 * time.Minute
)

var reSpaceDocLink = regexp.MustCompile(`(?:https?://[^\s)\]"'>]+)?/(?:spaces/[0-9a-fA-F-]{36}/doc|project/[0-9a-fA-F-]{36}/workspace/doc)/([0-9a-fA-F-]{36})`)

// ExtractWikiLinkDocIDs returns deduplicated SpaceDocument UUIDs referenced by Space or Project workspace document URLs in markdown.
func ExtractWikiLinkDocIDs(markdown string) []string {
	matches := reSpaceDocLink.FindAllStringSubmatch(markdown, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(m[1]))
		if !crypto.IsUUID(id) {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// AssetS3Key returns the canonical S3 object key for an inline image asset inside a Space.
func AssetS3Key(orgID, spaceID, assetID, safeFilename string) string {
	return fmt.Sprintf("spaces/%s/%s/assets/%s/%s", orgID, spaceID, assetID, safeFilename)
}

// Service orchestrates Spaces CRUD, folder hierarchies, S3 storage,
// document conversion/chunking/embedding, hybrid search, and org-wide reindexing.
type Service struct {
	store      *Store
	objects    s3.Store
	converter  *Converter
	embedder   Embedder
	reranker   Reranker
	completer  TextCompleter
	dispatcher IngestDispatcher
	jwtSecret  string
	logger     *slog.Logger
}

// NewService constructs a Spaces Service.
func NewService(store *Store, objects s3.Store, converter *Converter) *Service {
	if converter == nil {
		converter = NewConverter("", nil)
	}
	return &Service{
		store:     store,
		objects:   objects,
		converter: converter,
		logger:    slog.Default(),
	}
}

// WithEmbedder attaches the Gateway embedding client.
func (s *Service) WithEmbedder(e Embedder) *Service {
	s.embedder = e
	return s
}

// WithReranker attaches a cross-encoder reranking client.
func (s *Service) WithReranker(r Reranker) *Service {
	s.reranker = r
	return s
}

// WithTextCompleter attaches a text completion client for contextual enrichment and listwise reranking.
func (s *Service) WithTextCompleter(tc TextCompleter) *Service {
	s.completer = tc
	return s
}

// WithDispatcher attaches a durable ingestion/reindex dispatcher (e.g. Restate ingress).
func (s *Service) WithDispatcher(d IngestDispatcher) *Service {
	s.dispatcher = d
	return s
}

// WithJWTSecret attaches the signing secret for short-lived document preview tokens.
func (s *Service) WithJWTSecret(secret string) *Service {
	s.jwtSecret = secret
	return s
}

// WithLogger attaches a structured logger.
func (s *Service) WithLogger(logger *slog.Logger) *Service {
	if logger != nil {
		s.logger = logger
	}
	return s
}

// Store returns the underlying PostgreSQL Store.
func (s *Service) Store() *Store { return s.store }

// OriginalS3Key returns the canonical S3 object key for a document version's original file.
func OriginalS3Key(orgID, spaceID, docID, versionID, safeFilename string) string {
	return fmt.Sprintf("spaces/%s/%s/%s/%s/%s", orgID, spaceID, docID, versionID, safeFilename)
}

// MarkdownS3Key returns the canonical S3 object key for a document version's converted Markdown.
func MarkdownS3Key(orgID, spaceID, docID, versionID string) string {
	return fmt.Sprintf("spaces/%s/%s/%s/%s/converted.md", orgID, spaceID, docID, versionID)
}

// SpansS3Key returns the canonical S3 object key for a document version's Docling text-span bounding boxes.
func SpansS3Key(orgID, spaceID, docID, versionID string) string {
	return fmt.Sprintf("spaces/%s/%s/%s/%s/spans.json", orgID, spaceID, docID, versionID)
}

// SafeFilename sanitizes a filename for S3 object keys while preserving Unicode letters/digits.
func SafeFilename(name string) (string, bool) {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if base == "" || base == "." || base == "/" || base == ".." {
		return "", false
	}
	var b strings.Builder
	for _, r := range base {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' || r == ' ' || r == '(' || r == ')' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || strings.HasPrefix(cleaned, ".") {
		return "", false
	}
	if len([]rune(cleaned)) > 160 {
		ext := path.Ext(cleaned)
		stem := strings.TrimSuffix(cleaned, ext)
		maxStem := max(1, 160-len([]rune(ext)))
		runes := []rune(stem)
		if len(runes) > maxStem {
			runes = runes[:maxStem]
		}
		cleaned = string(runes) + ext
	}
	return cleaned, true
}

// SplitRelativePath parses a browser relative path (e.g. "docs/2026/rfc.pdf") into
// sanitized folder segments and a sanitized leaf filename. Rejects path traversal ("..").
func SplitRelativePath(relPath string) ([]string, string, error) {
	norm := strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/")
	norm = strings.Trim(norm, "/")
	if norm == "" {
		return nil, "", errBadRequest("empty relative_path")
	}
	rawParts := strings.Split(norm, "/")
	var cleanParts []string
	for _, p := range rawParts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return nil, "", errBadRequest("relative_path must not contain '..'")
		}
		cleanParts = append(cleanParts, p)
	}
	if len(cleanParts) == 0 {
		return nil, "", errBadRequest("empty relative_path")
	}
	filename, ok := SafeFilename(cleanParts[len(cleanParts)-1])
	if !ok {
		return nil, "", errBadRequest("invalid filename in relative_path")
	}
	folders := make([]string, 0, len(cleanParts)-1)
	for _, seg := range cleanParts[:len(cleanParts)-1] {
		if len([]rune(seg)) > MaxFolderName {
			return nil, "", errBadRequest("folder name in relative_path is too long")
		}
		folders = append(folders, seg)
	}
	return folders, filename, nil
}

// ResolveRenameConflict finds a non-colliding filename such as "report (2).pdf" when filename already exists.
func ResolveRenameConflict(filename string, exists func(candidate string) (bool, error)) (string, error) {
	taken, err := exists(filename)
	if err != nil {
		return "", err
	}
	if !taken {
		return filename, nil
	}
	ext := path.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	for n := 2; n <= 1000; n++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, n, ext)
		taken, err := exists(cand)
		if err != nil {
			return "", err
		}
		if !taken {
			return cand, nil
		}
	}
	return "", errConflict("filename_conflict", "too many files with the same name in this folder")
}

// --- Spaces CRUD ---

// ListSpaces returns all standalone Spaces visible to viewer.
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Service) ListSpaces(ctx context.Context, viewer Viewer, includeDeleted ...bool) ([]SpaceSummary, error) {
	return s.store.ListSpaces(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), includeDeleted...)
}

// ListVisible returns all standalone Spaces visible to viewer.
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Service) ListVisible(ctx context.Context, viewer Viewer, includeDeleted ...bool) ([]SpaceSummary, error) {
	return s.store.ListSpaces(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), includeDeleted...)
}

// ListVisibleJSON returns visible active standalone Spaces marshaled as JSON for hub snapshots.
func (s *Service) ListVisibleJSON(ctx context.Context, orgID, userID string, isAdmin bool) (json.RawMessage, error) {
	return s.store.ListVisibleJSON(ctx, orgID, userID, isAdmin)
}

// ListDeletedVisibleJSON returns a JSON array of soft-deleted standalone Spaces visible to userID.
func (s *Service) ListDeletedVisibleJSON(ctx context.Context, orgID, userID string, isAdmin bool) (json.RawMessage, error) {
	return s.store.ListDeletedVisibleJSON(ctx, orgID, userID, isAdmin)
}

// ListAllOrg returns all standalone Spaces in the organization (admin only).
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Service) ListAllOrg(ctx context.Context, viewer Viewer, includeDeleted ...bool) ([]SpaceSummary, error) {
	if !viewer.IsAdmin() {
		return nil, errForbidden("admin access required")
	}
	return s.store.ListAllOrg(ctx, viewer.OrgID, viewer.UserID, includeDeleted...)
}

// GetSummary returns one visible SpaceSummary for viewer.
func (s *Service) GetSummary(ctx context.Context, viewer Viewer, spaceID string, includeDeleted ...bool) (*SpaceSummary, error) {
	if !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid space id")
	}
	return s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), includeDeleted...)
}

// CanViewSpace reports whether the viewer may view spaceID (standalone or Project Space).
// Soft-deleted Spaces are excluded unless includeDeleted is true.
func (s *Service) CanViewSpace(ctx context.Context, orgID, userID string, isAdmin bool, spaceID string, includeDeleted ...bool) (bool, error) {
	if s == nil || s.store == nil {
		return false, nil
	}
	return s.store.CanViewSpace(ctx, orgID, userID, isAdmin, spaceID, includeDeleted...)
}

// maxLiveSnapshotMarkdownBytes caps the converted Markdown size embedded inline in a live space_event frame.
const maxLiveSnapshotMarkdownBytes = 512 * 1024

// SpaceEventSnapshot holds authoritative JSON payloads attached to a live space_event WebSocket frame.
type SpaceEventSnapshot struct {
	Space     json.RawMessage
	Document  json.RawMessage
	Version   json.RawMessage
	Folders   json.RawMessage
	Documents json.RawMessage
	Settings  json.RawMessage
	Markdown  *string
}

// BuildSpaceEventSnapshot builds authoritative JSON payloads for a live space_event WebSocket frame.
// Harmless not-found conditions return empty raw messages with a nil error so live delivery never fails fatally.
func (s *Service) BuildSpaceEventSnapshot(
	ctx context.Context,
	v Viewer,
	spaceID, documentID, kind string,
) (SpaceEventSnapshot, error) {
	var snap SpaceEventSnapshot
	if s == nil || s.store == nil {
		return snap, nil
	}
	if kind == "settings_updated" || kind == "reindex_progress" {
		if settings, serr := s.GetOrgSettings(ctx, v); serr == nil && settings != nil {
			if raw, merr := json.Marshal(settings); merr == nil {
				snap.Settings = json.RawMessage(raw)
			}
		}
	}
	if spaceID != "" && crypto.IsUUID(spaceID) {
		if kind == "space_deleted" {
			// Soft-deleted Spaces still exist in Trash; include the authorized trashed SpaceSummary
			// so open clients update Trash live. Permanently deleted (or invisible) Spaces leave snap.Space nil.
			if sp, gerr := s.store.GetVisible(ctx, v.OrgID, spaceID, v.UserID, v.IsAdmin(), true); gerr == nil && sp != nil {
				if raw, merr := json.Marshal(sp); merr == nil {
					snap.Space = json.RawMessage(raw)
				}
			}
			return snap, nil
		}

		incSpaceDel := kind == "document_deleted"
		sp, gerr := s.store.GetVisible(ctx, v.OrgID, spaceID, v.UserID, v.IsAdmin(), incSpaceDel)
		if gerr != nil || sp == nil {
			return snap, nil
		}
		if raw, merr := json.Marshal(sp); merr == nil {
			snap.Space = json.RawMessage(raw)
		}

		if kind == "document_deleted" && documentID != "" && crypto.IsUUID(documentID) {
			// Soft-deleted documents still exist in Trash; include the trashed SpaceDocument so
			// open clients update Trash live. Permanently deleted documents leave snap.Document nil.
			if doc, derr := s.store.GetDocument(ctx, v.OrgID, spaceID, documentID, true); derr == nil && doc != nil {
				if raw, merr := json.Marshal(doc); merr == nil {
					snap.Document = json.RawMessage(raw)
				}
			}
			return snap, nil
		}

		isDocEvent := kind == "document_updated" ||
			kind == "document_created" ||
			kind == "document_version_created" ||
			kind == "document_status" ||
			kind == "document_ready" ||
			kind == "document_restored"
		if isDocEvent && documentID != "" && crypto.IsUUID(documentID) {
			if doc, derr := s.store.GetDocument(ctx, v.OrgID, spaceID, documentID); derr == nil && doc != nil {
				if raw, merr := json.Marshal(doc); merr == nil {
					snap.Document = json.RawMessage(raw)
				}
				if doc.CurrentVersionID != nil {
					if ver, verr := s.store.GetVersion(ctx, doc.OrgID, doc.SpaceID, doc.ID, *doc.CurrentVersionID); verr == nil && ver != nil {
						if raw, merr := json.Marshal(ver); merr == nil {
							snap.Version = json.RawMessage(raw)
						}
						key := ver.MarkdownS3Key
						if key == "" && doc.IsMarkdown {
							key = ver.OriginalS3Key
						}
						if key != "" && s.objects != nil {
							if size, _, herr := s.objects.Head(ctx, key); herr == nil && size <= maxLiveSnapshotMarkdownBytes {
								if body, oerr := s.objects.Get(ctx, key); oerr == nil && len(body) <= maxLiveSnapshotMarkdownBytes {
									md := string(body)
									snap.Markdown = &md
								}
							}
						}
					}
				}
			}
		}

		isFolderEvent := kind == "folder_updated" ||
			kind == "folder_created" ||
			kind == "folder_deleted" ||
			kind == "tree_reordered"
		if isFolderEvent {
			if folders, ferr := s.store.ListFolders(ctx, v.OrgID, spaceID); ferr == nil {
				if raw, merr := json.Marshal(folders); merr == nil {
					snap.Folders = json.RawMessage(raw)
				}
			}
			if docs, derr := s.store.ListDocuments(ctx, v.OrgID, spaceID, nil, true, true); derr == nil {
				if raw, merr := json.Marshal(docs); merr == nil {
					snap.Documents = json.RawMessage(raw)
				}
			}
		}
	}
	return snap, nil
}

// GetDetail returns one visible Space together with its folders and documents.
// Soft-deleted Spaces and documents are excluded unless includeDeleted is true.
func (s *Service) GetDetail(ctx context.Context, viewer Viewer, spaceID string, includeDeleted ...bool) (*SpaceDetail, error) {
	if !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid space id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	lib, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel)
	if err != nil {
		return nil, err
	}
	folders, err := s.store.ListFolders(ctx, viewer.OrgID, spaceID)
	if err != nil {
		return nil, err
	}
	docs, err := s.store.ListDocuments(ctx, viewer.OrgID, spaceID, nil, true, incDel)
	if err != nil {
		return nil, err
	}
	return &SpaceDetail{
		Space:     *lib,
		Folders:   folders,
		Documents: docs,
	}, nil
}

// CanCreateSpace reports whether a Member in orgID may create a new Space,
// together with the effective organization creation_policy ("admins" or "members").
func (s *Service) CanCreateSpace(ctx context.Context, orgID string, isAdmin bool) (bool, string, error) {
	settings, err := s.store.GetOrgSettings(ctx, orgID)
	if err != nil {
		return false, "", err
	}
	policy := settings.CreationPolicy
	if policy == "" {
		policy = CreationPolicyAdmins
	}
	if isAdmin {
		return true, policy, nil
	}
	return policy == CreationPolicyMembers, policy, nil
}

// CreateSpace creates a new Space owned by viewer.
func (s *Service) CreateSpace(ctx context.Context, viewer Viewer, name, description string, visibility Visibility, agentWritable ...bool) (*SpaceSummary, error) {
	canCreate, _, err := s.CanCreateSpace(ctx, viewer.OrgID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	if !canCreate {
		return nil, errForbidden("only organization admins can create spaces")
	}
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > MaxSpaceName {
		return nil, errBadRequest(fmt.Sprintf("name must be 1-%d characters", MaxSpaceName))
	}
	description = strings.TrimSpace(description)
	if len([]rune(description)) > MaxSpaceDesc {
		return nil, errBadRequest(fmt.Sprintf("description must be at most %d characters", MaxSpaceDesc))
	}
	if visibility == "" {
		visibility = VisibilityPrivate
	}
	if visibility != VisibilityPrivate && visibility != VisibilityOrg {
		return nil, errBadRequest("visibility must be private or org")
	}
	writable := len(agentWritable) > 0 && agentWritable[0]
	return s.store.Create(ctx, viewer.OrgID, viewer.UserID, name, description, visibility, viewer.IsAdmin(), writable)
}

// UpdateSpace updates a Space's metadata and governance fields.
// Auto-search requires owner or admin; ownership transfer requires an org admin.
func (s *Service) UpdateSpace(
	ctx context.Context,
	viewer Viewer,
	spaceID string,
	in UpdateSpaceInput,
) (*SpaceSummary, error) {
	if !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid space id")
	}
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" || len([]rune(trimmed)) > MaxSpaceName {
			return nil, errBadRequest(fmt.Sprintf("name must be 1-%d characters", MaxSpaceName))
		}
		in.Name = &trimmed
	}
	if in.Description != nil {
		trimmed := strings.TrimSpace(*in.Description)
		if len([]rune(trimmed)) > MaxSpaceDesc {
			return nil, errBadRequest(fmt.Sprintf("description must be at most %d characters", MaxSpaceDesc))
		}
		in.Description = &trimmed
	}
	if in.Visibility != nil && *in.Visibility != VisibilityPrivate && *in.Visibility != VisibilityOrg {
		return nil, errBadRequest("visibility must be private or org")
	}
	if in.OwnerUserID != nil {
		if !viewer.IsAdmin() {
			return nil, errForbidden("only an organization admin can transfer space ownership")
		}
		trimmed := strings.TrimSpace(*in.OwnerUserID)
		if !crypto.IsUUID(trimmed) {
			return nil, errBadRequest("invalid owner_user_id")
		}
		in.OwnerUserID = &trimmed
	}
	return s.store.Update(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), in)
}

// DeleteSpace moves a standalone Space to Trash (owner or org admin) when permanent is false,
// or permanently deletes the Space and purges its S3 objects (org admin only) when permanent is true.
func (s *Service) DeleteSpace(ctx context.Context, viewer Viewer, spaceID string, permanent bool) error {
	if !crypto.IsUUID(spaceID) {
		return errBadRequest("invalid space id")
	}
	if permanent {
		if !viewer.IsAdmin() {
			return errForbidden("only an organization admin can permanently delete a space")
		}
		keys, err := s.store.HardDeleteSpace(ctx, viewer.OrgID, spaceID, viewer.UserID)
		if err != nil {
			return err
		}
		s.purgeS3Keys(keys)
		return nil
	}
	return s.store.SoftDeleteSpace(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin())
}

// RestoreSpace restores a soft-deleted standalone Space from Trash (owner or org admin only)
// and resumes ingestion for any active documents left in pending/converting/embedding status.
func (s *Service) RestoreSpace(ctx context.Context, viewer Viewer, spaceID string) (*SpaceSummary, error) {
	if !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid space id")
	}
	sp, err := s.store.RestoreSpace(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	if jobs, jerr := s.store.ListInterruptedSpaceDocuments(ctx, viewer.OrgID, spaceID, viewer.UserID); jerr == nil {
		for _, job := range jobs {
			s.dispatchIngest(ctx, job)
		}
	} else {
		s.logger.Warn("failed to list interrupted documents after space restore", "space_id", sanitizeLogValue(spaceID), "err", sanitizeLogErr(jerr))
	}
	return sp, nil
}

// --- Folder CRUD ---

// CreateFolder creates a folder inside an editable Space.
func (s *Service) CreateFolder(ctx context.Context, viewer Viewer, spaceID string, parentID *string, name string) (*SpaceFolder, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > MaxFolderName || strings.ContainsAny(name, "/\\") {
		return nil, errBadRequest(fmt.Sprintf("folder name must be 1-%d characters without slashes", MaxFolderName))
	}
	if parentID != nil && *parentID != "" && !crypto.IsUUID(*parentID) {
		return nil, errBadRequest("invalid parent_id")
	}
	return s.store.CreateFolder(ctx, viewer.OrgID, spaceID, parentID, name, viewer.UserID)
}

// UpdateFolder renames or moves a folder inside an editable Space.
func (s *Service) UpdateFolder(
	ctx context.Context,
	viewer Viewer,
	spaceID, folderID string,
	name *string,
	parentID *string,
	setParent bool,
) (*SpaceFolder, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(folderID) {
		return nil, errBadRequest("invalid folder id")
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" || len([]rune(trimmed)) > MaxFolderName || strings.ContainsAny(trimmed, "/\\") {
			return nil, errBadRequest(fmt.Sprintf("folder name must be 1-%d characters without slashes", MaxFolderName))
		}
		name = &trimmed
	}
	if setParent && parentID != nil && *parentID != "" && !crypto.IsUUID(*parentID) {
		return nil, errBadRequest("invalid parent_id")
	}
	return s.store.UpdateFolder(ctx, viewer.OrgID, spaceID, folderID, name, parentID, setParent)
}

// DeleteFolder removes a folder and its subfolders, moving any active documents inside to Trash.
func (s *Service) DeleteFolder(ctx context.Context, viewer Viewer, spaceID, folderID string) error {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return err
	}
	if !crypto.IsUUID(folderID) {
		return errBadRequest("invalid folder id")
	}
	return s.store.DeleteFolder(ctx, viewer.OrgID, spaceID, folderID, viewer.UserID)
}

// EnsureFolderPath walks relative folder segments from baseFolderID, creating missing folders along the way.
func (s *Service) EnsureFolderPath(
	ctx context.Context,
	orgID, spaceID, userID string,
	baseFolderID *string,
	segments []string,
) (*string, error) {
	curParent := nullableUUID(baseFolderID)
	for _, seg := range segments {
		existing, err := s.store.FindFolderByParentAndName(ctx, orgID, spaceID, curParent, seg)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			id := existing.ID
			curParent = &id
			continue
		}
		created, err := s.store.CreateFolder(ctx, orgID, spaceID, curParent, seg, userID)
		if err != nil {
			// Handle concurrent creation race by re-fetching.
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Code == "folder_exists" {
				existing, ferr := s.store.FindFolderByParentAndName(ctx, orgID, spaceID, curParent, seg)
				if ferr != nil {
					return nil, ferr
				}
				if existing != nil {
					id := existing.ID
					curParent = &id
					continue
				}
			}
			return nil, err
		}
		id := created.ID
		curParent = &id
	}
	return curParent, nil
}

// --- Document Upload, Inline Markdown, Versioning, Metadata & Deletion ---

// UploadDocument validates quotas/limits, resolves relative folder paths and filename conflicts,
// persists the original file in S3, creates a DB document version, and triggers ingestion.
func (s *Service) UploadDocument(ctx context.Context, viewer Viewer, spaceID string, in UploadDocumentInput) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if s.objects == nil {
		return nil, errInternal("object store is not configured")
	}
	if in.FolderID != nil && *in.FolderID != "" {
		if !crypto.IsUUID(*in.FolderID) {
			return nil, errBadRequest("invalid folder_id")
		}
		if _, err := s.store.GetFolder(ctx, viewer.OrgID, spaceID, *in.FolderID); err != nil {
			return nil, err
		}
	}

	if err := s.checkUploadLimits(ctx, viewer.OrgID, int64(len(in.Data))); err != nil {
		return nil, err
	}

	targetFolderID := nullableUUID(in.FolderID)
	rawFilename := in.Filename
	if strings.TrimSpace(in.RelativePath) != "" {
		folderSegs, leafName, err := SplitRelativePath(in.RelativePath)
		if err != nil {
			return nil, err
		}
		rawFilename = leafName
		if len(folderSegs) > 0 {
			targetFolderID, err = s.EnsureFolderPath(ctx, viewer.OrgID, spaceID, viewer.UserID, targetFolderID, folderSegs)
			if err != nil {
				return nil, err
			}
		}
	}

	filename, ok := SafeFilename(rawFilename)
	if !ok {
		return nil, errBadRequest("bad filename")
	}

	onConflict := strings.ToLower(strings.TrimSpace(in.OnConflict))
	if onConflict == "" {
		onConflict = "version"
	}
	if onConflict != "version" && onConflict != "rename" {
		return nil, errBadRequest("on_conflict must be version or rename")
	}

	var docID string

	switch onConflict {
	case "version":
		existing, err := s.store.FindDocumentByFolderAndFilename(ctx, viewer.OrgID, spaceID, targetFolderID, filename)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			docID = existing.ID
		}
	case "rename":
		resolved, err := ResolveRenameConflict(filename, func(cand string) (bool, error) {
			existing, err := s.store.FindDocumentByFolderAndFilename(ctx, viewer.OrgID, spaceID, targetFolderID, cand)
			return existing != nil, err
		})
		if err != nil {
			return nil, err
		}
		filename = resolved
	}

	if docID == "" {
		docID = crypto.UUIDv7()
	}

	ext := FileExt(filename)
	ct := normalizeContentType(in.ContentType, ext)
	isMD := IsMarkdownFile(filename, ct)
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = defaultTitleFromFilename(filename)
	}
	if len([]rune(title)) > MaxDocumentTitle {
		title = string([]rune(title)[:MaxDocumentTitle])
	}

	versionID := crypto.UUIDv7()
	origKey := OriginalS3Key(viewer.OrgID, spaceID, docID, versionID, filename)
	if err := s.objects.Put(ctx, origKey, in.Data, ct); err != nil {
		return nil, errInternal("object store write failed: " + err.Error())
	}
	uploadedKeys := []string{origKey}

	mdKey := ""
	if isMD {
		mdKey = MarkdownS3Key(viewer.OrgID, spaceID, docID, versionID)
		cleaned := cleanUTF8(in.Data)
		if err := s.objects.Put(ctx, mdKey, []byte(cleaned), "text/markdown; charset=utf-8"); err != nil {
			s.purgeS3Keys(uploadedKeys)
			return nil, errInternal("object store write failed: " + err.Error())
		}
		uploadedKeys = append(uploadedKeys, mdKey)
	}

	doc, ver, err := s.store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		DocumentID:    docID,
		VersionID:     versionID,
		OrgID:         viewer.OrgID,
		SpaceID:       spaceID,
		FolderID:      targetFolderID,
		Title:         title,
		Filename:      filename,
		ContentType:   ct,
		FileExt:       ext,
		IsMarkdown:    isMD,
		SizeBytes:     int64(len(in.Data)),
		SHA256:        crypto.SHA256Hex(in.Data),
		OriginalS3Key: origKey,
		MarkdownS3Key: mdKey,
		Note:          strings.TrimSpace(in.Note),
		UserID:        viewer.UserID,
		InitialStatus: StatusPending,
	})
	if err != nil {
		s.purgeS3Keys(uploadedKeys)
		return nil, err
	}

	job := IngestJob{
		OrgID:       viewer.OrgID,
		SpaceID:   spaceID,
		DocumentID:  doc.ID,
		VersionID:   ver.ID,
		VersionNum:  ver.VersionNum,
		UserID:      viewer.UserID,
		SkipConvert: isMD && mdKey != "",
	}
	s.dispatchIngest(ctx, job)
	return doc, nil
}

// CreateMarkdownDocument creates a new inline Markdown document and indexes it immediately
// so edits become searchable without waiting on a slow queue.
func (s *Service) CreateMarkdownDocument(ctx context.Context, viewer Viewer, spaceID string, in CreateMarkdownInput) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if s.objects == nil {
		return nil, errInternal("object store is not configured")
	}
	if in.FolderID != nil && *in.FolderID != "" {
		if !crypto.IsUUID(*in.FolderID) {
			return nil, errBadRequest("invalid folder_id")
		}
		if _, err := s.store.GetFolder(ctx, viewer.OrgID, spaceID, *in.FolderID); err != nil {
			return nil, err
		}
	}

	title := strings.TrimSpace(in.Title)
	rawName := strings.TrimSpace(in.Filename)
	if rawName == "" && title != "" {
		rawName = title + ".md"
	}
	if rawName == "" {
		return nil, errBadRequest("title or filename is required")
	}
	if !IsMarkdownFile(rawName, "") {
		rawName += ".md"
	}
	filename, ok := SafeFilename(rawName)
	if !ok {
		return nil, errBadRequest("bad filename")
	}
	if title == "" {
		title = defaultTitleFromFilename(filename)
	}
	if len([]rune(title)) > MaxDocumentTitle {
		return nil, errBadRequest(fmt.Sprintf("title must be at most %d characters", MaxDocumentTitle))
	}

	cleaned := normalizeNewlines(in.Content)
	data := []byte(cleaned)
	if err := s.checkUploadLimits(ctx, viewer.OrgID, int64(len(data))); err != nil {
		return nil, err
	}

	// Avoid silently overwriting an unrelated existing document when creating a brand-new markdown doc.
	resolvedFilename, err := ResolveRenameConflict(filename, func(cand string) (bool, error) {
		existing, err := s.store.FindDocumentByFolderAndFilename(ctx, viewer.OrgID, spaceID, in.FolderID, cand)
		return existing != nil, err
	})
	if err != nil {
		return nil, err
	}

	docID := crypto.UUIDv7()
	versionID := crypto.UUIDv7()
	origKey := OriginalS3Key(viewer.OrgID, spaceID, docID, versionID, resolvedFilename)
	if err := s.objects.Put(ctx, origKey, data, "text/markdown; charset=utf-8"); err != nil {
		return nil, errInternal("object store write failed: " + err.Error())
	}

	doc, ver, err := s.store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		DocumentID:    docID,
		VersionID:     versionID,
		OrgID:         viewer.OrgID,
		SpaceID:       spaceID,
		FolderID:      nullableUUID(in.FolderID),
		Title:         title,
		Filename:      resolvedFilename,
		ContentType:   "text/markdown; charset=utf-8",
		FileExt:       "md",
		IsMarkdown:    true,
		SizeBytes:     int64(len(data)),
		SHA256:        crypto.SHA256Hex(data),
		OriginalS3Key: origKey,
		MarkdownS3Key: origKey,
		Note:          strings.TrimSpace(in.Note),
		UserID:        viewer.UserID,
		InitialStatus: StatusEmbedding,
	})
	if err != nil {
		s.purgeS3Keys([]string{origKey})
		return nil, err
	}

	_ = s.store.DeleteDocumentDraft(ctx, viewer.OrgID, spaceID, doc.ID, viewer.UserID)
	s.syncDocumentWikiLinks(ctx, doc.OrgID, doc.SpaceID, doc.ID, cleaned)
	return s.indexInlineMarkdown(ctx, doc, ver, viewer.UserID)
}

// SaveMarkdownContent saves updated Markdown content for a Markdown document and indexes it immediately.
// When in.Coalesce is true and no version note is supplied, edits by the same author within 10 minutes
// update the latest version in-place instead of creating a new version row.
func (s *Service) SaveMarkdownContent(ctx context.Context, viewer Viewer, spaceID, docID string, in SaveMarkdownInput) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	if s.objects == nil {
		return nil, errInternal("object store is not configured")
	}
	existing, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID)
	if err != nil {
		return nil, err
	}
	if !existing.IsMarkdown {
		return nil, errBadRequest("inline content editing is only supported for Markdown documents")
	}
	if in.ExpectedVersionNum != nil && *in.ExpectedVersionNum > 0 && existing.CurrentVersionNum != *in.ExpectedVersionNum {
		return nil, errConflict("conflict", "document was modified by another session; reload to review latest changes")
	}
	if in.ExpectedUpdatedAt != nil {
		expected := strings.TrimSpace(*in.ExpectedUpdatedAt)
		if expected != "" && existing.UpdatedAt != expected {
			return nil, errConflict("conflict", "document was modified by another session; reload to review latest changes")
		}
	}

	cleaned := normalizeNewlines(in.Content)
	data := []byte(cleaned)
	if err := s.checkUploadLimits(ctx, viewer.OrgID, int64(len(data))); err != nil {
		return nil, err
	}

	note := strings.TrimSpace(in.Note)
	versionID := crypto.UUIDv7()
	origKey := OriginalS3Key(viewer.OrgID, spaceID, existing.ID, versionID, existing.Filename)
	if err := s.objects.Put(ctx, origKey, data, "text/markdown; charset=utf-8"); err != nil {
		return nil, errInternal("object store write failed: " + err.Error())
	}

	if in.Coalesce && note == "" && existing.IsMarkdown && existing.CurrentVersionID != nil {
		if latestVer, verr := s.store.GetVersion(ctx, viewer.OrgID, spaceID, existing.ID, *existing.CurrentVersionID); verr == nil &&
			latestVer != nil &&
			latestVer.CreatedBy == viewer.UserID &&
			latestVer.Note == "" &&
			latestVer.OriginalS3Key != "" {
			if createdAt, perr := time.Parse(time.RFC3339Nano, latestVer.CreatedAt); perr == nil && time.Since(createdAt) <= autosaveCoalesceWindow {
				doc, ver, oldKeys, err := s.store.CoalesceLatestMarkdownVersion(
					ctx, viewer.OrgID, spaceID, existing.ID, latestVer.ID,
					existing.Title, existing.Filename, "text/markdown; charset=utf-8",
					int64(len(data)), crypto.SHA256Hex(data), origKey, origKey, viewer.UserID,
					in.ExpectedVersionNum,
					in.ExpectedUpdatedAt,
				)
				if err == nil {
					s.purgeS3Keys(oldKeys)
					_ = s.store.DeleteDocumentDraft(ctx, viewer.OrgID, spaceID, doc.ID, viewer.UserID)
					s.syncDocumentWikiLinks(ctx, doc.OrgID, doc.SpaceID, doc.ID, cleaned)
					return s.indexInlineMarkdown(ctx, doc, ver, viewer.UserID)
				}
				if !errors.Is(err, ErrStaleVersion) {
					s.purgeS3Keys([]string{origKey})
					return nil, err
				}
				// Another version was committed concurrently; fall through to create a new version with origKey.
			}
		}
	}

	doc, ver, err := s.store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		DocumentID:    existing.ID,
		VersionID:     versionID,
		OrgID:         viewer.OrgID,
		SpaceID:       spaceID,
		FolderID:      existing.FolderID,
		Title:         existing.Title,
		Filename:      existing.Filename,
		ContentType:   "text/markdown; charset=utf-8",
		FileExt:       existing.FileExt,
		IsMarkdown:    true,
		SizeBytes:     int64(len(data)),
		SHA256:        crypto.SHA256Hex(data),
		OriginalS3Key: origKey,
		MarkdownS3Key: origKey,
		Note:               note,
		UserID:             viewer.UserID,
		InitialStatus:      StatusEmbedding,
		ExpectedVersionNum: in.ExpectedVersionNum,
		ExpectedUpdatedAt:  in.ExpectedUpdatedAt,
	})
	if err != nil {
		s.purgeS3Keys([]string{origKey})
		return nil, err
	}

	_ = s.store.DeleteDocumentDraft(ctx, viewer.OrgID, spaceID, doc.ID, viewer.UserID)
	s.syncDocumentWikiLinks(ctx, doc.OrgID, doc.SpaceID, doc.ID, cleaned)
	return s.indexInlineMarkdown(ctx, doc, ver, viewer.UserID)
}

func (s *Service) indexInlineMarkdown(ctx context.Context, doc *SpaceDocument, ver *SpaceDocumentVersion, userID string) (*SpaceDocument, error) {
	job := IngestJob{
		OrgID:       doc.OrgID,
		SpaceID:   doc.SpaceID,
		DocumentID:  doc.ID,
		VersionID:   ver.ID,
		VersionNum:  ver.VersionNum,
		UserID:      userID,
		SkipConvert: true,
	}
	if _, err := s.EmbedAndIndexVersion(ctx, job, ver.MarkdownS3Key, 0); err != nil {
		if s.dispatcher != nil {
			// Fall back to durable retry if embedding had a transient failure.
			s.dispatchIngest(ctx, job)
		}
		if refreshed, rerr := s.store.GetDocument(ctx, doc.OrgID, doc.SpaceID, doc.ID); rerr == nil {
			return refreshed, nil
		}
		return doc, nil
	}
	refreshed, err := s.store.GetDocument(ctx, doc.OrgID, doc.SpaceID, doc.ID)
	if err != nil {
		return doc, nil
	}
	return refreshed, nil
}

// ReplaceDocument uploads a new file as the next immutable version of an existing document, preserving document_id.
func (s *Service) ReplaceDocument(
	ctx context.Context,
	viewer Viewer,
	spaceID, docID, rawFilename, rawContentType string,
	data []byte,
	note string,
) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	if s.objects == nil {
		return nil, errInternal("object store is not configured")
	}
	existing, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID)
	if err != nil {
		return nil, err
	}
	if err := s.checkUploadLimits(ctx, viewer.OrgID, int64(len(data))); err != nil {
		return nil, err
	}

	filename := existing.Filename
	if strings.TrimSpace(rawFilename) != "" {
		safe, ok := SafeFilename(rawFilename)
		if !ok {
			return nil, errBadRequest("bad filename")
		}
		filename = safe
	}
	ext := FileExt(filename)
	ct := normalizeContentType(rawContentType, ext)
	isMD := IsMarkdownFile(filename, ct)

	versionID := crypto.UUIDv7()
	origKey := OriginalS3Key(viewer.OrgID, spaceID, existing.ID, versionID, filename)
	if err := s.objects.Put(ctx, origKey, data, ct); err != nil {
		return nil, errInternal("object store write failed: " + err.Error())
	}
	uploadedKeys := []string{origKey}

	mdKey := ""
	if isMD {
		mdKey = MarkdownS3Key(viewer.OrgID, spaceID, existing.ID, versionID)
		if err := s.objects.Put(ctx, mdKey, []byte(cleanUTF8(data)), "text/markdown; charset=utf-8"); err != nil {
			s.purgeS3Keys(uploadedKeys)
			return nil, errInternal("object store write failed: " + err.Error())
		}
		uploadedKeys = append(uploadedKeys, mdKey)
	}

	doc, ver, err := s.store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		DocumentID:    existing.ID,
		VersionID:     versionID,
		OrgID:         viewer.OrgID,
		SpaceID:       spaceID,
		FolderID:      existing.FolderID,
		Title:         existing.Title,
		Filename:      filename,
		ContentType:   ct,
		FileExt:       ext,
		IsMarkdown:    isMD,
		SizeBytes:     int64(len(data)),
		SHA256:        crypto.SHA256Hex(data),
		OriginalS3Key: origKey,
		MarkdownS3Key: mdKey,
		Note:          strings.TrimSpace(note),
		UserID:        viewer.UserID,
		InitialStatus: StatusPending,
	})
	if err != nil {
		s.purgeS3Keys(uploadedKeys)
		return nil, err
	}

	s.dispatchIngest(ctx, IngestJob{
		OrgID:       viewer.OrgID,
		SpaceID:   spaceID,
		DocumentID:  doc.ID,
		VersionID:   ver.ID,
		VersionNum:  ver.VersionNum,
		UserID:      viewer.UserID,
		SkipConvert: isMD && mdKey != "",
	})
	return doc, nil
}

// RestoreVersion creates a new immutable version copying the content of versionID and triggers re-indexing.
func (s *Service) RestoreVersion(ctx context.Context, viewer Viewer, spaceID, docID, versionID string) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(docID) || !crypto.IsUUID(versionID) {
		return nil, errBadRequest("invalid document or version id")
	}
	if s.objects == nil {
		return nil, errInternal("object store is not configured")
	}
	existing, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID)
	if err != nil {
		return nil, err
	}
	target, err := s.store.GetVersion(ctx, viewer.OrgID, spaceID, docID, versionID)
	if err != nil {
		return nil, err
	}

	origBytes, err := s.objects.Get(ctx, target.OriginalS3Key)
	if err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			return nil, errNotFound("original version object missing in storage")
		}
		return nil, errInternal("object store read failed: " + err.Error())
	}
	if err := s.checkStorageQuota(ctx, viewer.OrgID, int64(len(origBytes))); err != nil {
		return nil, err
	}

	newVersionID := crypto.UUIDv7()
	origKey := OriginalS3Key(viewer.OrgID, spaceID, existing.ID, newVersionID, target.Filename)
	if err := s.objects.Put(ctx, origKey, origBytes, target.ContentType); err != nil {
		return nil, errInternal("object store write failed: " + err.Error())
	}
	uploadedKeys := []string{origKey}

	mdKey := ""
	if target.MarkdownS3Key != "" {
		if mdBytes, merr := s.objects.Get(ctx, target.MarkdownS3Key); merr == nil {
			candMDKey := MarkdownS3Key(viewer.OrgID, spaceID, existing.ID, newVersionID)
			if perr := s.objects.Put(ctx, candMDKey, mdBytes, "text/markdown; charset=utf-8"); perr == nil {
				mdKey = candMDKey
				uploadedKeys = append(uploadedKeys, mdKey)
			}
		}
		if strings.HasSuffix(target.MarkdownS3Key, "/converted.md") {
			oldSpansKey := strings.TrimSuffix(target.MarkdownS3Key, "/converted.md") + "/spans.json"
			if spBytes, serr := s.objects.Get(ctx, oldSpansKey); serr == nil {
				newSpansKey := SpansS3Key(viewer.OrgID, spaceID, existing.ID, newVersionID)
				if perr := s.objects.Put(ctx, newSpansKey, spBytes, "application/json"); perr == nil {
					uploadedKeys = append(uploadedKeys, newSpansKey)
				}
			}
		}
	}

	ext := FileExt(target.Filename)
	isMD := IsMarkdownFile(target.Filename, target.ContentType)
	note := fmt.Sprintf("Restored from v%d", target.VersionNum)

	doc, ver, err := s.store.CreateDocumentVersion(ctx, CreateDocumentVersionInput{
		DocumentID:    existing.ID,
		VersionID:     newVersionID,
		OrgID:         viewer.OrgID,
		SpaceID:       spaceID,
		FolderID:      existing.FolderID,
		Title:         existing.Title,
		Filename:      target.Filename,
		ContentType:   target.ContentType,
		FileExt:       ext,
		IsMarkdown:    isMD,
		SizeBytes:     int64(len(origBytes)),
		SHA256:        target.SHA256,
		OriginalS3Key: origKey,
		MarkdownS3Key: mdKey,
		Note:          note,
		UserID:        viewer.UserID,
		InitialStatus: StatusPending,
	})
	if err != nil {
		s.purgeS3Keys(uploadedKeys)
		return nil, err
	}

	s.dispatchIngest(ctx, IngestJob{
		OrgID:       viewer.OrgID,
		SpaceID:   spaceID,
		DocumentID:  doc.ID,
		VersionID:   ver.ID,
		VersionNum:  ver.VersionNum,
		UserID:      viewer.UserID,
		SkipConvert: mdKey != "",
	})
	return doc, nil
}

// UpdateDocumentMeta renames or moves a document inside an editable Space.
func (s *Service) UpdateDocumentMeta(ctx context.Context, viewer Viewer, spaceID, docID string, in UpdateDocumentMetaInput) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	if in.Title != nil {
		trimmed := strings.TrimSpace(*in.Title)
		if trimmed == "" || len([]rune(trimmed)) > MaxDocumentTitle {
			return nil, errBadRequest(fmt.Sprintf("title must be 1-%d characters", MaxDocumentTitle))
		}
		in.Title = &trimmed
	}
	if in.SetFolder && in.FolderID != nil && *in.FolderID != "" && !crypto.IsUUID(*in.FolderID) {
		return nil, errBadRequest("invalid folder_id")
	}
	doc, err := s.store.UpdateDocumentMeta(ctx, viewer.OrgID, spaceID, docID, viewer.UserID, in.Title, in.FolderID, in.SetFolder)
	if err != nil {
		return nil, err
	}
	if in.Title != nil {
		_ = s.store.DeleteDocumentDraft(ctx, viewer.OrgID, spaceID, docID, viewer.UserID)
	}
	return doc, nil
}

// SaveDocumentDraft upserts the viewer's unpublished draft for docID without mutating the published
// document version or triggering RAG re-indexing.
func (s *Service) SaveDocumentDraft(ctx context.Context, viewer Viewer, spaceID, docID string, in SaveDraftInput) (*DocumentDraft, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	existing, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(in.Title)
	if len([]rune(title)) > MaxDocumentTitle {
		return nil, errBadRequest(fmt.Sprintf("title must be at most %d characters", MaxDocumentTitle))
	}
	cleaned := normalizeNewlines(in.Content)
	if err := s.checkUploadLimits(ctx, viewer.OrgID, int64(len(cleaned))); err != nil {
		return nil, err
	}
	baseVer := in.BaseVersionNum
	if baseVer < 1 {
		baseVer = existing.CurrentVersionNum
	}
	baseUpdatedAt := strings.TrimSpace(in.BaseUpdatedAt)
	if baseUpdatedAt == "" {
		baseUpdatedAt = existing.UpdatedAt
	}
	return s.store.UpsertDocumentDraft(ctx, viewer.OrgID, spaceID, docID, viewer.UserID, title, cleaned, baseVer, baseUpdatedAt)
}

// DiscardDocumentDraft removes the viewer's unpublished draft for docID.
func (s *Service) DiscardDocumentDraft(ctx context.Context, viewer Viewer, spaceID, docID string) error {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return err
	}
	if !crypto.IsUUID(docID) {
		return errBadRequest("invalid document id")
	}
	if _, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID); err != nil {
		return err
	}
	return s.store.DeleteDocumentDraft(ctx, viewer.OrgID, spaceID, docID, viewer.UserID)
}

// ReorderTreeItem moves a folder or document to target_parent_id and persists manual sibling order.
func (s *Service) ReorderTreeItem(ctx context.Context, viewer Viewer, spaceID string, in ReorderTreeItemInput) error {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return err
	}
	kind := strings.TrimSpace(in.Kind)
	if kind != "folder" && kind != "document" {
		return errBadRequest("kind must be 'folder' or 'document'")
	}
	if !crypto.IsUUID(in.ID) {
		return errBadRequest("invalid item id")
	}
	if in.TargetParentID != nil && strings.TrimSpace(*in.TargetParentID) != "" && !crypto.IsUUID(*in.TargetParentID) {
		return errBadRequest("invalid target_parent_id")
	}
	ordered := make([]string, 0, len(in.OrderedIDs)+1)
	seen := make(map[string]bool, len(in.OrderedIDs)+1)
	for _, id := range in.OrderedIDs {
		if crypto.IsUUID(id) && !seen[id] {
			seen[id] = true
			ordered = append(ordered, id)
		}
	}
	if !seen[in.ID] {
		ordered = append(ordered, in.ID)
	}
	return s.store.ReorderTreeItem(ctx, viewer.OrgID, spaceID, viewer.UserID, kind, in.ID, in.TargetParentID, ordered)
}

// DeleteDocument moves a document to Trash when permanent is false (requiring an editable active Space),
// or permanently deletes the document (active or trashed) and purges its S3 objects when permanent is true (org admin only).
func (s *Service) DeleteDocument(ctx context.Context, viewer Viewer, spaceID, docID string, permanent bool) error {
	if !crypto.IsUUID(spaceID) {
		return errBadRequest("invalid space id")
	}
	if !crypto.IsUUID(docID) {
		return errBadRequest("invalid document id")
	}
	if permanent {
		if !viewer.IsAdmin() {
			return errForbidden("only an organization admin can permanently delete a document")
		}
		lib, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), true)
		if err != nil {
			return err
		}
		if !lib.CanEdit {
			return errForbidden("you do not have permission to edit this space")
		}
		keys, err := s.store.HardDeleteDocument(ctx, viewer.OrgID, spaceID, docID)
		if err != nil {
			return err
		}
		s.purgeS3Keys(keys)
		return nil
	}
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return err
	}
	return s.store.SoftDeleteDocument(ctx, viewer.OrgID, spaceID, docID, viewer.UserID)
}

// RestoreDocument restores a soft-deleted document from Trash inside an editable active Space
// and resumes ingestion if the document was trashed while still pending, converting, or embedding.
func (s *Service) RestoreDocument(ctx context.Context, viewer Viewer, spaceID, docID string) (*SpaceDocument, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	doc, err := s.store.RestoreDocument(ctx, viewer.OrgID, spaceID, docID)
	if err != nil {
		return nil, err
	}
	s.resumeInterruptedDocumentIngest(ctx, doc, viewer.UserID)
	return doc, nil
}

func (s *Service) resumeInterruptedDocumentIngest(ctx context.Context, doc *SpaceDocument, userID string) {
	if doc == nil || doc.CurrentVersionID == nil || *doc.CurrentVersionID == "" {
		return
	}
	if doc.Status != StatusPending && doc.Status != StatusConverting && doc.Status != StatusEmbedding {
		return
	}
	ver, err := s.store.GetVersion(ctx, doc.OrgID, doc.SpaceID, doc.ID, *doc.CurrentVersionID)
	if err != nil || ver == nil {
		if err != nil {
			s.logger.Warn("failed to load version to resume interrupted document ingestion", "doc_id", sanitizeLogValue(doc.ID), "err", sanitizeLogErr(err))
		}
		return
	}
	s.dispatchIngest(ctx, IngestJob{
		OrgID:       doc.OrgID,
		SpaceID:     doc.SpaceID,
		DocumentID:  doc.ID,
		VersionID:   ver.ID,
		VersionNum:  ver.VersionNum,
		UserID:      userID,
		SkipConvert: ver.MarkdownS3Key != "",
	})
}

// --- Document Inspection, Download, Preview Token & Agent Read ---

// GetDocumentDetail returns full detail for a document inside spaceID.
// Soft-deleted Spaces and documents are excluded unless includeDeleted is true.
func (s *Service) GetDocumentDetail(ctx context.Context, viewer Viewer, spaceID, docID string, includeDeleted ...bool) (*DocumentDetail, error) {
	if !crypto.IsUUID(spaceID) || !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid space or document id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	lib, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel)
	if err != nil {
		return nil, err
	}
	doc, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID, incDel)
	if err != nil {
		return nil, err
	}
	return s.buildDocumentDetail(ctx, doc, lib, viewer.UserID)
}

// ListDocumentVersions returns all immutable versions of a document after enforcing Space read access.
// Soft-deleted Spaces and documents are excluded unless includeDeleted is true.
func (s *Service) ListDocumentVersions(ctx context.Context, viewer Viewer, spaceID, docID string, includeDeleted ...bool) ([]SpaceDocumentVersion, error) {
	if !crypto.IsUUID(spaceID) || !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid space or document id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	if _, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
		return nil, err
	}
	if _, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID, incDel); err != nil {
		return nil, err
	}
	return s.store.ListVersions(ctx, viewer.OrgID, spaceID, docID)
}

// GetDocumentDetailByID returns full detail for a document resolved by ID alone (checking space visibility).
// Soft-deleted Spaces and documents are excluded unless includeDeleted is true.
func (s *Service) GetDocumentDetailByID(ctx context.Context, viewer Viewer, docID string, includeDeleted ...bool) (*DocumentDetail, error) {
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	doc, lib, err := s.store.GetDocumentByID(ctx, viewer.OrgID, docID, viewer.UserID, viewer.IsAdmin(), incDel)
	if err != nil {
		return nil, err
	}
	return s.buildDocumentDetail(ctx, doc, lib, viewer.UserID)
}

func (s *Service) buildDocumentDetail(ctx context.Context, doc *SpaceDocument, lib *SpaceSummary, viewerUserID string) (*DocumentDetail, error) {
	versions, err := s.store.ListVersions(ctx, doc.OrgID, doc.SpaceID, doc.ID)
	if err != nil {
		return nil, err
	}
	chunks, err := s.store.ListChunks(ctx, doc.OrgID, doc.ID, nil, nil, 50)
	if err != nil {
		return nil, err
	}
	backlinks, err := s.store.ListBacklinks(ctx, doc.OrgID, doc.SpaceID, doc.ID)
	if err != nil {
		return nil, err
	}
	var draft *DocumentDraft
	if lib.CanEdit && lib.DeletedAt == nil && doc.DeletedAt == nil && viewerUserID != "" {
		if d, derr := s.store.GetDocumentDraft(ctx, doc.OrgID, doc.SpaceID, doc.ID, viewerUserID); derr == nil {
			draft = d
		}
	}
	mdContent := ""
	if s.objects != nil {
		for _, v := range versions {
			if doc.CurrentVersionID != nil && v.ID == *doc.CurrentVersionID && v.MarkdownS3Key != "" {
				if raw, merr := s.objects.Get(ctx, v.MarkdownS3Key); merr == nil {
					mdContent = string(raw)
				}
				break
			}
		}
	}
	return &DocumentDetail{
		Document:             *doc,
		SpaceName:            lib.Name,
		CanEdit:              lib.CanEdit,
		CanDelete:            lib.CanDelete,
		CanPermanentlyDelete: lib.CanPermanentlyDelete,
		Versions:             versions,
		MarkdownContent:      mdContent,
		ChunksPreview:        chunks,
		Backlinks:            backlinks,
		Draft:                draft,
	}, nil
}

// --- Inline Image Assets ---

var allowedAssetMIMEs = map[string]string{
	"image/png":     ".png",
	"image/jpeg":    ".jpg",
	"image/webp":    ".webp",
	"image/gif":     ".gif",
	"image/svg+xml": ".svg",
}

func resolveAssetContentType(rawCT, filename string, data []byte) string {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(rawCT, ";")[0]))
	if _, ok := allowedAssetMIMEs[ct]; ok {
		return ct
	}
	switch FileExt(filename) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "svg":
		return "image/svg+xml"
	}
	if len(data) > 0 {
		detected := strings.ToLower(strings.TrimSpace(strings.Split(http.DetectContentType(data), ";")[0]))
		if _, ok := allowedAssetMIMEs[detected]; ok {
			return detected
		}
	}
	return ct
}

// UploadAsset stores an inline image asset in S3 and records it in space_assets.
func (s *Service) UploadAsset(
	ctx context.Context,
	viewer Viewer,
	spaceID, docID, filename, contentType string,
	data []byte,
) (*SpaceAsset, error) {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return nil, err
	}
	if s.objects == nil {
		return nil, errInternal("object store is not configured")
	}
	if len(data) == 0 {
		return nil, errBadRequest("empty asset upload")
	}
	if int64(len(data)) > MaxAssetSizeBytes {
		return nil, errPayloadTooLarge(fmt.Sprintf("asset exceeds maximum allowed size of %d bytes", MaxAssetSizeBytes))
	}
	if err := s.checkStorageQuota(ctx, viewer.OrgID, int64(len(data))); err != nil {
		return nil, err
	}

	var docIDPtr *string
	if trimmedDoc := strings.TrimSpace(docID); trimmedDoc != "" {
		if !crypto.IsUUID(trimmedDoc) {
			return nil, errBadRequest("invalid document_id")
		}
		if _, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, trimmedDoc); err != nil {
			return nil, err
		}
		docIDPtr = &trimmedDoc
	}

	ct := resolveAssetContentType(contentType, filename, data)
	defaultExt, allowed := allowedAssetMIMEs[ct]
	if !allowed {
		return nil, errBadRequest("unsupported asset content type; allowed types are image/png, image/jpeg, image/webp, image/gif, and image/svg+xml")
	}

	safeName, ok := SafeFilename(filename)
	if !ok {
		safeName = "image" + defaultExt
	}

	assetID := crypto.UUIDv7()
	s3Key := AssetS3Key(viewer.OrgID, spaceID, assetID, safeName)
	if err := s.objects.Put(ctx, s3Key, data, ct); err != nil {
		return nil, errInternal("object store write failed: " + err.Error())
	}

	asset, err := s.store.CreateAsset(
		ctx,
		assetID,
		viewer.OrgID,
		spaceID,
		docIDPtr,
		safeName,
		ct,
		int64(len(data)),
		crypto.SHA256Hex(data),
		s3Key,
		viewer.UserID,
	)
	if err != nil {
		s.purgeS3Keys([]string{s3Key})
		return nil, err
	}
	return asset, nil
}

// OpenAsset verifies Space read access and streams an inline image asset from S3.
func (s *Service) OpenAsset(
	ctx context.Context,
	viewer Viewer,
	spaceID, assetID string,
	includeDeleted ...bool,
) (io.ReadCloser, string, string, int64, error) {
	if !crypto.IsUUID(spaceID) || !crypto.IsUUID(assetID) {
		return nil, "", "", 0, errBadRequest("invalid space or asset id")
	}
	if s.objects == nil {
		return nil, "", "", 0, errInternal("object store is not configured")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	if _, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
		return nil, "", "", 0, err
	}
	asset, err := s.store.GetAsset(ctx, viewer.OrgID, spaceID, assetID)
	if err != nil {
		return nil, "", "", 0, err
	}
	rc, ct, size, err := s.objects.GetStream(ctx, asset.S3Key)
	if err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			return nil, "", "", 0, errNotFound("asset object not found")
		}
		return nil, "", "", 0, errInternal("object store read failed")
	}
	if asset.ContentType != "" {
		ct = asset.ContentType
	}
	return rc, ct, asset.Filename, size, nil
}

// ListDocumentChunks returns a paginated slice of indexed chunks for a document after enforcing Space read access.
func (s *Service) ListDocumentChunks(
	ctx context.Context,
	viewer Viewer,
	spaceID, docID string,
	offset, limit int,
	includeDeleted ...bool,
) (*ChunksPageResponse, error) {
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	if spaceID != "" {
		if !crypto.IsUUID(spaceID) {
			return nil, errBadRequest("invalid space id")
		}
		if _, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
			return nil, err
		}
		if _, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID, incDel); err != nil {
			return nil, err
		}
	} else {
		if _, _, err := s.store.GetDocumentByID(ctx, viewer.OrgID, docID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
			return nil, err
		}
	}
	return s.store.ListChunksPaged(ctx, viewer.OrgID, docID, offset, limit)
}

// OpenOriginal opens a streaming reader for a document's original file (latest or specified versionNum).
func (s *Service) OpenOriginal(
	ctx context.Context,
	viewer Viewer,
	spaceID, docID string,
	versionNum int,
	includeDeleted ...bool,
) (io.ReadCloser, string, string, int64, error) {
	if !crypto.IsUUID(docID) {
		return nil, "", "", 0, errBadRequest("invalid document id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	var doc *SpaceDocument
	var err error
	if spaceID != "" {
		if !crypto.IsUUID(spaceID) {
			return nil, "", "", 0, errBadRequest("invalid space id")
		}
		if _, err = s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
			return nil, "", "", 0, err
		}
		doc, err = s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID, incDel)
	} else {
		doc, _, err = s.store.GetDocumentByID(ctx, viewer.OrgID, docID, viewer.UserID, viewer.IsAdmin(), incDel)
	}
	if err != nil {
		return nil, "", "", 0, err
	}
	return s.openVersionOriginal(ctx, doc, versionNum)
}

// OpenOriginalByPreviewToken validates a signed preview token and streams the document's original file.
func (s *Service) OpenOriginalByPreviewToken(ctx context.Context, docID, token string, versionNum int) (io.ReadCloser, string, string, int64, error) {
	claims, err := s.verifyPreviewTokenClaims(token, docID)
	if err != nil {
		return nil, "", "", 0, err
	}
	doc, err := s.store.GetDocumentByIDUnchecked(ctx, docID, claims.IncludeDeleted)
	if err != nil {
		return nil, "", "", 0, err
	}
	return s.openVersionOriginal(ctx, doc, versionNum)
}

func (s *Service) openVersionOriginal(ctx context.Context, doc *SpaceDocument, versionNum int) (io.ReadCloser, string, string, int64, error) {
	if s.objects == nil {
		return nil, "", "", 0, errInternal("object store is not configured")
	}
	if versionNum <= 0 {
		versionNum = doc.CurrentVersionNum
	}
	ver, err := s.store.GetVersionByNum(ctx, doc.OrgID, doc.SpaceID, doc.ID, versionNum)
	if err != nil {
		return nil, "", "", 0, err
	}
	rc, ct, size, err := s.objects.GetStream(ctx, ver.OriginalS3Key)
	if err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			return nil, "", "", 0, errNotFound("document object not found")
		}
		return nil, "", "", 0, errInternal("object store read failed")
	}
	if ver.ContentType != "" {
		ct = ver.ContentType
	}
	return rc, ver.Filename, ct, size, nil
}

type previewTokenClaims struct {
	Sub            string `json:"sub"`
	DocID          string `json:"doc_id"`
	IncludeDeleted bool   `json:"include_deleted,omitempty"`
	Exp            int64  `json:"exp"`
}

// PreviewToken mints a short-lived signed HS256 JWT token for inline document preview.
func (s *Service) PreviewToken(ctx context.Context, viewer Viewer, spaceID, docID string, includeDeleted ...bool) (string, error) {
	if s.jwtSecret == "" {
		return "", errInternal("preview token signing is not configured")
	}
	if !crypto.IsUUID(docID) {
		return "", errBadRequest("invalid document id")
	}
	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	if spaceID != "" {
		if !crypto.IsUUID(spaceID) {
			return "", errBadRequest("invalid space id")
		}
		if _, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
			return "", err
		}
		if _, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID, incDel); err != nil {
			return "", err
		}
	} else {
		if _, _, err := s.store.GetDocumentByID(ctx, viewer.OrgID, docID, viewer.UserID, viewer.IsAdmin(), incDel); err != nil {
			return "", err
		}
	}
	token, err := crypto.SignHS256JWT(s.jwtSecret, previewTokenClaims{
		Sub:            "space-doc-preview",
		DocID:          docID,
		IncludeDeleted: incDel,
		Exp:            time.Now().Unix() + PreviewTokenTTLSeconds,
	})
	if err != nil {
		return "", errInternal("failed to sign preview token")
	}
	return token, nil
}

// VerifyPreviewToken validates a short-lived preview token for docID.
func (s *Service) VerifyPreviewToken(token, docID string) error {
	_, err := s.verifyPreviewTokenClaims(token, docID)
	return err
}

func (s *Service) verifyPreviewTokenClaims(token, docID string) (*previewTokenClaims, error) {
	if s.jwtSecret == "" || token == "" || !crypto.IsUUID(docID) {
		return nil, errUnauthorized("invalid preview token")
	}
	var claims previewTokenClaims
	if err := crypto.VerifyHS256JWT(s.jwtSecret, token, 5*time.Second, &claims); err != nil {
		if strings.Contains(err.Error(), "expired") {
			return nil, errUnauthorized("preview token expired")
		}
		return nil, errUnauthorized("invalid preview token")
	}
	if claims.Sub != "space-doc-preview" || claims.DocID != docID {
		return nil, errUnauthorized("invalid preview token")
	}
	return &claims, nil
}

// ReadDocumentMarkdown returns converted Markdown (or a specific chunk slice) for an active visible document.
// Designed for both the Agent space_read_document tool and the UI document viewer.
func (s *Service) ReadDocumentMarkdown(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	docID string,
	startChunk, endChunk *int,
	maxChars int,
) (*DocumentReadResult, error) {
	return s.ReadDocumentMarkdownVersion(ctx, orgID, userID, isAdmin, docID, 0, startChunk, endChunk, maxChars, false)
}

func (s *Service) ReadDocumentMarkdownVersion(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	docID string,
	versionNum int,
	startChunk, endChunk *int,
	maxChars int,
	includeDeleted ...bool,
) (*DocumentReadResult, error) {
	if !crypto.IsUUID(docID) {
		return nil, errBadRequest("invalid document id")
	}
	if versionNum < 0 {
		return nil, errBadRequest("invalid version")
	}
	if maxChars <= 0 {
		maxChars = DefaultReadMaxChars
	}
	if maxChars > 200000 {
		maxChars = 200000
	}

	incDel := len(includeDeleted) > 0 && includeDeleted[0]
	doc, lib, err := s.store.GetDocumentByID(ctx, orgID, docID, userID, isAdmin, incDel)
	if err != nil {
		return nil, err
	}

	res := &DocumentReadResult{
		DocumentID: doc.ID,
		SpaceID:    doc.SpaceID,
		SpaceName:  lib.Name,
		Title:      doc.Title,
		Filename:   doc.Filename,
		VersionNum: doc.CurrentVersionNum,
		ChunkCount: doc.ChunkCount,
		PageCount:  doc.PageCount,
	}

	// Historical version mode: serve the requested version's stored Markdown directly
	// (never falling back to current-version chunks).
	if versionNum > 0 && versionNum != doc.CurrentVersionNum {
		ver, verr := s.store.GetVersionByNum(ctx, doc.OrgID, doc.SpaceID, doc.ID, versionNum)
		if verr != nil {
			return nil, verr
		}
		res.VersionNum = ver.VersionNum
		res.Filename = ver.Filename
		var fullMD string
		if s.objects != nil {
			key := ver.MarkdownS3Key
			if key == "" && IsMarkdownFile(ver.Filename, ver.ContentType) {
				key = ver.OriginalS3Key
			}
			if key != "" {
				raw, merr := s.objects.Get(ctx, key)
				if merr != nil {
					if errors.Is(merr, s3.ErrNotFound) {
						return nil, errNotFound("document markdown not found")
					}
					return nil, errInternal("object store read failed")
				}
				fullMD = string(raw)
			}
		}
		content, truncated := truncateChars(fullMD, maxChars)
		res.Content = content
		res.Truncated = truncated
		return res, nil
	}

	// Chunk-range mode when caller requests a specific slice of chunks (including chunk 0).
	if startChunk != nil || endChunk != nil {
		reqStart := 0
		if startChunk != nil {
			if *startChunk < 0 {
				return nil, errBadRequest("start_chunk must be >= 0")
			}
			reqStart = *startChunk
		}
		var reqEnd *int
		if endChunk != nil {
			if *endChunk < 0 {
				return nil, errBadRequest("end_chunk must be >= 0")
			}
			if *endChunk < reqStart {
				return nil, errBadRequest("end_chunk must be >= start_chunk")
			}
			v := *endChunk
			reqEnd = &v
		}
		chunks, err := s.store.ListChunks(ctx, orgID, docID, &reqStart, reqEnd, 200)
		if err != nil {
			return nil, err
		}
		var b strings.Builder
		actualStart := reqStart
		actualEnd := reqStart
		for i, c := range chunks {
			if i == 0 {
				actualStart = c.ChunkIndex
			}
			actualEnd = c.ChunkIndex
			if b.Len() > 0 {
				b.WriteString("\n\n---\n\n")
			}
			if c.HeadingPath != "" || (c.PageNumber != nil && *c.PageNumber > 0) {
				var meta []string
				if c.HeadingPath != "" {
					meta = append(meta, c.HeadingPath)
				}
				if c.PageNumber != nil && *c.PageNumber > 0 {
					meta = append(meta, fmt.Sprintf("Page %d", *c.PageNumber))
				}
				fmt.Fprintf(&b, "[Chunk %d | %s]\n", c.ChunkIndex, strings.Join(meta, " · "))
			}
			b.WriteString(c.Content)
		}
		content, truncated := truncateChars(b.String(), maxChars)
		res.StartChunk = actualStart
		res.EndChunk = actualEnd
		res.Content = content
		res.Truncated = truncated
		return res, nil
	}

	// Full document mode: read converted Markdown from S3, falling back to joining chunks.
	var fullMD string
	if s.objects != nil && doc.CurrentVersionID != nil {
		if ver, verr := s.store.GetVersion(ctx, doc.OrgID, doc.SpaceID, doc.ID, *doc.CurrentVersionID); verr == nil && ver.MarkdownS3Key != "" {
			if raw, merr := s.objects.Get(ctx, ver.MarkdownS3Key); merr == nil {
				fullMD = string(raw)
			}
		}
	}
	if fullMD == "" {
		chunks, cerr := s.store.ListChunks(ctx, orgID, docID, nil, nil, 500)
		if cerr == nil && len(chunks) > 0 {
			parts := make([]string, len(chunks))
			for i, c := range chunks {
				parts[i] = c.Content
			}
			fullMD = strings.Join(parts, "\n\n")
		}
	}

	content, truncated := truncateChars(fullMD, maxChars)
	res.StartChunk = 0
	if doc.ChunkCount > 0 {
		res.EndChunk = doc.ChunkCount - 1
	}
	res.Content = content
	res.Truncated = truncated
	return res, nil
}

// --- Durable Ingestion Pipeline Steps ---

// ConvertVersion runs step 1 of document ingestion: downloads the original file from S3,
// converts it to clean Markdown via Converter, uploads converted.md to S3, and updates status/page_count.
func (s *Service) ConvertVersion(ctx context.Context, job IngestJob) (*ConvertStepResult, error) {
	if s.objects == nil {
		return nil, errors.New("object store is not configured")
	}
	if err := s.store.SetDocumentStatus(ctx, job.OrgID, job.SpaceID, job.DocumentID, StatusConverting, "", nil, nil, job.VersionID); err != nil {
		if errors.Is(err, ErrStaleVersion) {
			s.logger.Info("skipping conversion for superseded document version", "doc_id", job.DocumentID, "version_id", job.VersionID)
			return &ConvertStepResult{}, nil
		}
		return nil, err
	}

	ver, err := s.store.GetVersion(ctx, job.OrgID, job.SpaceID, job.DocumentID, job.VersionID)
	if err != nil {
		s.markFailed(ctx, job, err)
		return nil, err
	}
	origBytes, err := s.objects.Get(ctx, ver.OriginalS3Key)
	if err != nil {
		s.markFailed(ctx, job, fmt.Errorf("download original: %w", err))
		return nil, err
	}
	settings, err := s.store.GetOrgSettings(ctx, job.OrgID)
	if err != nil {
		s.markFailed(ctx, job, err)
		return nil, err
	}

	conv := s.converter
	if conv == nil {
		conv = NewConverter("", nil)
	}
	res, err := conv.ConvertWithOptions(ctx, job.OrgID, job.UserID, ver.Filename, ver.ContentType, origBytes, ConvertOptions{
		VisionRoute:           settings.VisionModelRoute,
		OCRMode:               settings.OCRMode,
		CaptionEmbeddedImages: settings.CaptionEmbeddedImages,
	})
	if err != nil {
		s.markFailed(ctx, job, err)
		return nil, err
	}

	mdKey := MarkdownS3Key(job.OrgID, job.SpaceID, job.DocumentID, ver.ID)
	if err := s.objects.Put(ctx, mdKey, []byte(res.Markdown), "text/markdown; charset=utf-8"); err != nil {
		s.markFailed(ctx, job, fmt.Errorf("upload markdown: %w", err))
		return nil, err
	}
	uploadedKeys := []string{mdKey}

	// Best-effort persist Docling text-span bounding boxes as a small sibling JSON object in S3
	// so ConvertStepResult stays compact for durable workflow journals.
	if len(res.TextSpans) > 0 {
		if rawSpans, merr := json.Marshal(res.TextSpans); merr == nil {
			spansKey := SpansS3Key(job.OrgID, job.SpaceID, job.DocumentID, ver.ID)
			if perr := s.objects.Put(ctx, spansKey, rawSpans, "application/json"); perr != nil {
				s.logger.Warn("failed to upload docling spans.json", "key", sanitizeLogValue(spansKey), "err", sanitizeLogErr(perr))
			} else {
				uploadedKeys = append(uploadedKeys, spansKey)
			}
		}
	}

	pageCount := res.PageCount
	if err := s.store.SetDocumentStatus(ctx, job.OrgID, job.SpaceID, job.DocumentID, StatusEmbedding, "", &pageCount, &mdKey, job.VersionID); err != nil {
		if errors.Is(err, ErrStaleVersion) {
			s.purgeS3Keys(uploadedKeys)
			s.logger.Info("discarded conversion output for superseded document version", "doc_id", job.DocumentID, "version_id", job.VersionID)
			return &ConvertStepResult{}, nil
		}
		return nil, err
	}

	return &ConvertStepResult{
		MarkdownS3Key: mdKey,
		PageCount:     pageCount,
		Engine:        res.Engine,
	}, nil
}

// EmbedAndIndexVersion runs step 2 of document ingestion: reads converted Markdown (and optional spans.json)
// from S3, builds hierarchical parent-child chunks with bounding boxes and contextual prefixes,
// computes embeddings in batches when an embedding route is configured, and atomically replaces space_chunks.
func (s *Service) EmbedAndIndexVersion(ctx context.Context, job IngestJob, markdownS3Key string, pageCount int) (*IndexStepResult, error) {
	if s.objects == nil {
		return nil, errors.New("object store is not configured")
	}
	if err := s.store.SetDocumentStatus(ctx, job.OrgID, job.SpaceID, job.DocumentID, StatusEmbedding, "", nil, nil, job.VersionID); err != nil {
		if errors.Is(err, ErrStaleVersion) {
			s.logger.Info("skipping indexing for superseded document version", "doc_id", job.DocumentID, "version_id", job.VersionID)
			return &IndexStepResult{}, nil
		}
		return nil, err
	}

	doc, err := s.store.GetDocument(ctx, job.OrgID, job.SpaceID, job.DocumentID)
	if err != nil {
		s.markFailed(ctx, job, err)
		return nil, err
	}
	if doc.CurrentVersionID == nil || *doc.CurrentVersionID != job.VersionID {
		s.logger.Info("skipping indexing for superseded document version", "doc_id", job.DocumentID, "version_id", job.VersionID)
		return &IndexStepResult{}, nil
	}
	expectedSHA256 := doc.SHA256
	if ver, verr := s.store.GetVersion(ctx, job.OrgID, job.SpaceID, job.DocumentID, job.VersionID); verr == nil && ver != nil {
		if ver.SHA256 != "" {
			expectedSHA256 = ver.SHA256
		}
		if markdownS3Key == "" {
			markdownS3Key = ver.MarkdownS3Key
		}
	} else if markdownS3Key == "" {
		s.markFailed(ctx, job, verr)
		return nil, verr
	}
	if markdownS3Key == "" {
		// Fall back to running conversion if markdown was never generated.
		convRes, cerr := s.ConvertVersion(ctx, job)
		if cerr != nil {
			return nil, cerr
		}
		if convRes == nil || convRes.MarkdownS3Key == "" {
			return &IndexStepResult{}, nil
		}
		markdownS3Key = convRes.MarkdownS3Key
		pageCount = convRes.PageCount
	}

	mdBytes, err := s.objects.Get(ctx, markdownS3Key)
	if err != nil {
		s.markFailed(ctx, job, fmt.Errorf("read converted markdown: %w", err))
		return nil, err
	}

	// Best-effort load Docling text-span bounding boxes from sibling spans.json.
	var spans []TextSpanBBox
	spansKey := ""
	if strings.HasSuffix(markdownS3Key, "/converted.md") {
		spansKey = strings.TrimSuffix(markdownS3Key, "/converted.md") + "/spans.json"
	} else if job.VersionID != "" {
		spansKey = SpansS3Key(job.OrgID, job.SpaceID, job.DocumentID, job.VersionID)
	}
	if spansKey != "" {
		if rawSpans, serr := s.objects.Get(ctx, spansKey); serr == nil && len(rawSpans) > 0 {
			_ = json.Unmarshal(rawSpans, &spans)
		}
	}

	mdText := string(mdBytes)
	s.syncDocumentWikiLinks(ctx, job.OrgID, job.SpaceID, job.DocumentID, mdText)
	chunks, detectedPages := ChunkMarkdownHierarchical(mdText, doc.Title, spans)
	if detectedPages > pageCount {
		pageCount = detectedPages
	}

	settings, err := s.store.GetOrgSettings(ctx, job.OrgID)
	if err != nil {
		s.markFailed(ctx, job, err)
		return nil, err
	}

	// Build structural contextual prefixes for every chunk (and optionally enrich with an LLM situating note).
	folderPath := ""
	if doc.FolderID != nil && *doc.FolderID != "" {
		if fp, ferr := s.store.GetFolderPath(ctx, job.OrgID, job.SpaceID, *doc.FolderID); ferr == nil {
			folderPath = fp
		}
	}
	for i := range chunks {
		chunks[i].ContextPrefix = buildStructuralContextPrefix(doc.Title, folderPath, chunks[i].HeadingPath, chunks[i].PageNumber)
	}
	if settings.ContextModelRoute != "" && s.completer != nil && len(chunks) > 0 && len(chunks) <= contextEnrichMaxChunks {
		s.enrichChunksWithContextLLM(ctx, job.OrgID, job.UserID, settings.ContextModelRoute, doc.Title, mdText, chunks)
	}

	embeddingModel := ""
	embeddingDims := 0

	if s.embedder != nil && settings.EmbeddingModelRoute != "" && len(chunks) > 0 && s.store.HasVectorExtension(ctx) {
		embeddingModel = settings.EmbeddingModelRoute
		for start := 0; start < len(chunks); start += embedBatchSize {
			end := min(len(chunks), start+embedBatchSize)
			inputs := make([]string, end-start)
			for i := start; i < end; i++ {
				if chunks[i].ContextPrefix != "" {
					inputs[i-start] = chunks[i].ContextPrefix + "\n\n" + chunks[i].Content
				} else if chunks[i].HeadingPath != "" {
					inputs[i-start] = chunks[i].HeadingPath + "\n\n" + chunks[i].Content
				} else {
					inputs[i-start] = chunks[i].Content
				}
			}
			vecs, eerr := s.embedder.Embed(ctx, job.OrgID, job.UserID, settings.EmbeddingModelRoute, inputs, settings.EmbeddingDimensions)
			if eerr != nil {
				s.markFailed(ctx, job, fmt.Errorf("embed chunks: %w", eerr))
				return nil, eerr
			}
			if len(vecs) != len(inputs) {
				err := fmt.Errorf("embedder returned %d vectors for %d chunks", len(vecs), len(inputs))
				s.markFailed(ctx, job, err)
				return nil, err
			}
			for i := range vecs {
				chunks[start+i].Embedding = vecs[i]
				if embeddingDims == 0 && len(vecs[i]) > 0 {
					embeddingDims = len(vecs[i])
				}
			}
		}
	}

	if err := s.store.ReplaceDocumentChunks(
		ctx, job.OrgID, job.SpaceID, job.DocumentID, job.VersionID, expectedSHA256,
		chunks, pageCount, embeddingModel, embeddingDims,
	); err != nil {
		if errors.Is(err, ErrStaleVersion) {
			s.logger.Info("discarded chunks for superseded document version", "doc_id", job.DocumentID, "version_id", job.VersionID)
			return &IndexStepResult{}, nil
		}
		s.markFailed(ctx, job, err)
		return nil, err
	}

	return &IndexStepResult{
		ChunkCount:     len(chunks),
		PageCount:      pageCount,
		EmbeddingModel: embeddingModel,
		EmbeddingDims:  embeddingDims,
	}, nil
}

func buildStructuralContextPrefix(title, folderPath, headingPath string, pageNumber *int) string {
	var parts []string
	if t := strings.TrimSpace(title); t != "" {
		parts = append(parts, "Document: "+t)
	}
	if fp := strings.TrimSpace(folderPath); fp != "" {
		parts = append(parts, "Folder: "+fp)
	}
	if hp := strings.TrimSpace(headingPath); hp != "" {
		parts = append(parts, "Section: "+hp)
	}
	if pageNumber != nil && *pageNumber > 0 {
		parts = append(parts, fmt.Sprintf("Page %d", *pageNumber))
	}
	return strings.Join(parts, " | ")
}

func buildDocumentOutline(title, md string, chunks []ChunkDraft) string {
	var b strings.Builder
	if title != "" {
		b.WriteString("Title: ")
		b.WriteString(title)
		b.WriteByte('\n')
	}
	seen := make(map[string]struct{})
	var headings []string
	for _, c := range chunks {
		hp := strings.TrimSpace(c.HeadingPath)
		if hp == "" {
			continue
		}
		if _, ok := seen[hp]; !ok {
			seen[hp] = struct{}{}
			headings = append(headings, hp)
			if len(headings) >= 30 {
				break
			}
		}
	}
	if len(headings) > 0 {
		b.WriteString("Sections:\n")
		for _, h := range headings {
			b.WriteString("- ")
			b.WriteString(h)
			b.WriteByte('\n')
		}
	} else {
		excerpt, _ := truncateChars(strings.TrimSpace(md), 600)
		if excerpt != "" {
			b.WriteString("Opening excerpt:\n")
			b.WriteString(excerpt)
			b.WriteByte('\n')
		}
	}
	out, _ := truncateChars(b.String(), 1500)
	return out
}

func (s *Service) enrichChunksWithContextLLM(
	ctx context.Context,
	orgID, userID, model, title, mdText string,
	chunks []ChunkDraft,
) {
	outline := buildDocumentOutline(title, mdText, chunks)
	const sysPrompt = "You situate document chunks for search retrieval. Given a document outline and one chunk, reply with a single concise sentence (at most 35 words) stating what this chunk covers within the document. Output only that sentence."

	jobs := make(chan int, len(chunks))
	for i := range chunks {
		jobs <- i
	}
	close(jobs)

	workers := min(contextEnrichConcurrency, len(chunks))
	var wg sync.WaitGroup
	var errOnce sync.Once

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				chunkExcerpt, _ := truncateChars(chunks[idx].Content, 1500)
				userPrompt := fmt.Sprintf("<document>\n%s</document>\n<chunk_header>%s</chunk_header>\n<chunk>\n%s\n</chunk>",
					outline, chunks[idx].ContextPrefix, chunkExcerpt)

				callCtx, cancel := context.WithTimeout(ctx, contextEnrichCallTimeout)
				note, err := s.completer.CompleteText(callCtx, orgID, userID, model, sysPrompt, userPrompt, 512)
				cancel()
				if err != nil {
					errOnce.Do(func() {
						s.logger.Warn("contextual chunk enrichment call failed; keeping structural prefix", "model", model, "err", err)
					})
					continue
				}
				clean := collapseSpaces(strings.TrimSpace(note))
				if clean != "" {
					if chunks[idx].ContextPrefix != "" {
						chunks[idx].ContextPrefix = chunks[idx].ContextPrefix + "\n" + clean
					} else {
						chunks[idx].ContextPrefix = clean
					}
				}
			}
		}()
	}
	wg.Wait()
}

// IngestVersion runs the full conversion + chunking + embedding + indexing pipeline for one document version.
func (s *Service) IngestVersion(ctx context.Context, job IngestJob) error {
	var mdKey string
	var pageCount int
	if !job.SkipConvert {
		convRes, err := s.ConvertVersion(ctx, job)
		if err != nil {
			return err
		}
		if convRes == nil || convRes.MarkdownS3Key == "" {
			return nil
		}
		mdKey = convRes.MarkdownS3Key
		pageCount = convRes.PageCount
	}
	_, err := s.EmbedAndIndexVersion(ctx, job, mdKey, pageCount)
	return err
}

// --- Search ---

// Search runs authorized hybrid search (FTS + optional vector + RRF + optional second-stage reranking)
// across all Spaces visible to viewer.
func (s *Service) Search(ctx context.Context, viewer Viewer, req SearchRequest) (*SearchResponse, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return &SearchResponse{Query: "", Mode: "fts", Hits: []SearchHit{}, Total: 0}, nil
	}

	limit := req.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}

	settings, settingsErr := s.store.GetOrgSettings(ctx, viewer.OrgID)
	if settingsErr != nil {
		settings = nil
	}

	var queryVec []float32
	var queryEmbeddingModel string
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode != "fts" && s.embedder != nil && settings != nil && settings.EmbeddingModelRoute != "" && s.store.HasVectorExtension(ctx) {
		vecs, eerr := s.embedder.Embed(ctx, viewer.OrgID, viewer.UserID, settings.EmbeddingModelRoute, []string{query}, settings.EmbeddingDimensions)
		if eerr != nil {
			s.logger.Warn("query embedding failed; falling back to FTS", "org_id", viewer.OrgID, "err", eerr)
		} else if len(vecs) > 0 && len(vecs[0]) > 0 {
			queryVec = vecs[0]
			queryEmbeddingModel = settings.EmbeddingModelRoute
		}
	}

	wantRerank := settings != nil && settings.RerankModelRoute != "" && (s.reranker != nil || s.completer != nil)
	if !wantRerank {
		return s.store.Search(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), req, queryVec, queryEmbeddingModel)
	}

	fuseLimit := min(max(limit*3, 25), searchCandidateCap)
	res, err := s.store.SearchCandidates(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), req, queryVec, queryEmbeddingModel, fuseLimit)
	if err != nil {
		return nil, err
	}

	if len(res.Hits) > 1 || (len(res.Hits) == 1 && settings.MinRelevanceScore > 0) {
		s.applySecondStageRerank(ctx, viewer.OrgID, viewer.UserID, settings, query, res)
	}

	if len(res.Hits) > limit {
		res.Hits = res.Hits[:limit]
	}
	res.Total = len(res.Hits)
	return res, nil
}

// SearchFast runs pure PostgreSQL FTS + title/filename prefix search across Spaces visible to viewer,
// bypassing LLM query embedding and second-stage reranking so interactive global search stays low-latency.
func (s *Service) SearchFast(ctx context.Context, viewer Viewer, query string, includeSpaceIDs []string, limit int) ([]SearchHit, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}

	// Fetch chunk-level FTS hits and title/filename prefix hits, then deduplicate per document
	// keeping the highest-scoring hit (preferring chunk hits with snippets on ties).
	chunkLimit := min(limit*2, MaxSearchLimit)
	ftsRes, ftsErr := s.store.Search(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), SearchRequest{
		Query:           q,
		IncludeSpaceIDs: includeSpaceIDs,
		Limit:           chunkLimit,
		Mode:            "fts",
	}, nil, "")
	titleHits, titleErr := s.store.SearchDocumentTitles(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin(), q, includeSpaceIDs, limit)
	if ftsErr != nil && titleErr != nil {
		return nil, ftsErr
	}

	byDoc := make(map[string]SearchHit, limit)
	order := make([]string, 0, limit)
	addHit := func(h SearchHit) {
		if existing, ok := byDoc[h.DocumentID]; ok {
			// Keep chunk hit snippet/anchors when a title hit also matched, boosting score slightly.
			if existing.ChunkIndex >= 0 && h.ChunkIndex < 0 {
				if h.Score > existing.Score {
					existing.Score = h.Score
				}
				byDoc[h.DocumentID] = existing
				return
			}
			if h.Score > existing.Score {
				byDoc[h.DocumentID] = h
			}
			return
		}
		byDoc[h.DocumentID] = h
		order = append(order, h.DocumentID)
	}
	if ftsRes != nil {
		for _, h := range ftsRes.Hits {
			addHit(h)
		}
	}
	for _, h := range titleHits {
		addHit(h)
	}

	out := make([]SearchHit, 0, len(order))
	for _, id := range order {
		out = append(out, byDoc[id])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Title < out[j].Title
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Service) applySecondStageRerank(
	ctx context.Context,
	orgID, userID string,
	settings *OrgSpaceSettings,
	query string,
	res *SearchResponse,
) {
	if len(res.Hits) == 0 || settings == nil || settings.RerankModelRoute == "" {
		return
	}
	if len(res.Hits) == 1 && settings.MinRelevanceScore <= 0 {
		return
	}

	docs := make([]string, len(res.Hits))
	for i, h := range res.Hits {
		text := h.Content
		if h.ContextPrefix != "" {
			text = h.ContextPrefix + "\n\n" + text
		}
		docs[i], _ = truncateChars(text, rerankCandidateMaxChars)
	}

	var scores []RerankResult
	var err error
	if s.reranker != nil {
		scores, err = s.reranker.Rerank(ctx, orgID, userID, settings.RerankModelRoute, query, docs, len(docs))
		if err != nil {
			s.logger.Debug("dedicated rerank endpoint failed; attempting LLM listwise fallback", "model", settings.RerankModelRoute, "err", err)
		}
	}
	if (s.reranker == nil || err != nil || len(scores) == 0) && s.completer != nil {
		llmScores, lerr := s.rerankListwiseLLM(ctx, orgID, userID, settings.RerankModelRoute, query, res.Hits)
		if lerr != nil {
			s.logger.Warn("rerank failed; preserving RRF order", "model", settings.RerankModelRoute, "err", lerr)
			return
		}
		scores = llmScores
	}
	if len(scores) == 0 {
		return
	}

	scoreByIdx := make(map[int]float64, len(scores))
	for _, sc := range scores {
		if sc.Index >= 0 && sc.Index < len(res.Hits) {
			scoreByIdx[sc.Index] = sc.RelevanceScore
		}
	}
	if len(scoreByIdx) == 0 {
		return
	}

	type rankedHit struct {
		hit      SearchHit
		origRank int
		score    float64
	}
	ranked := make([]rankedHit, len(res.Hits))
	for i, h := range res.Hits {
		sc, ok := scoreByIdx[i]
		if !ok {
			sc = 0
		}
		scoreCopy := sc
		h.RerankScore = &scoreCopy
		h.Score = sc
		ranked[i] = rankedHit{hit: h, origRank: i, score: sc}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].origRank < ranked[j].origRank
	})

	filtered := make([]SearchHit, 0, len(ranked))
	for _, r := range ranked {
		if settings.MinRelevanceScore > 0 && r.score < settings.MinRelevanceScore {
			continue
		}
		filtered = append(filtered, r.hit)
	}
	res.Hits = filtered
	res.Mode = res.Mode + "+rerank"
	res.Total = len(filtered)
}

func (s *Service) rerankListwiseLLM(
	ctx context.Context,
	orgID, userID, model, query string,
	hits []SearchHit,
) ([]RerankResult, error) {
	if s.completer == nil || len(hits) == 0 {
		return nil, errors.New("text completer unavailable")
	}

	// Cap listwise LLM reranking to the top 15 RRF candidates so both latency
	// and reasoning+JSON output fit comfortably within the token budget.
	if len(hits) > 15 {
		hits = hits[:15]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Query: %s\n\nPassages:\n", query)
	for i, h := range hits {
		excerpt := h.Content
		if h.Title != "" || h.HeadingPath != "" {
			header := strings.TrimSpace(h.Title)
			if h.HeadingPath != "" {
				if header != "" {
					header += " — " + h.HeadingPath
				} else {
					header = h.HeadingPath
				}
			}
			excerpt = header + ": " + excerpt
		}
		excerpt = collapseSpaces(excerpt)
		excerpt, _ = truncateChars(excerpt, rerankLLMCandidateMaxChars)
		fmt.Fprintf(&b, "[%d] %s\n", i, excerpt)
	}

	const sysPrompt = `You are a search relevance judge. Score every numbered passage from 0.0 (irrelevant) to 1.0 (directly answers the query). Respond ONLY with valid JSON matching {"scores":[{"index":0,"score":0.95}]}.`

	callCtx, cancel := context.WithTimeout(ctx, rerankLLMTimeout)
	defer cancel()

	raw, err := s.completer.CompleteText(callCtx, orgID, userID, model, sysPrompt, b.String(), 2560)
	if err != nil {
		return nil, err
	}

	jsonStr := extractJSONObject(raw)
	if jsonStr == "" {
		return nil, errors.New("listwise reranker returned non-JSON output")
	}
	var parsed struct {
		Scores []struct {
			Index int     `json:"index"`
			Score float64 `json:"score"`
		} `json:"scores"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		return nil, fmt.Errorf("parse listwise reranker JSON: %w", err)
	}
	if len(parsed.Scores) == 0 {
		return nil, errors.New("listwise reranker returned empty scores")
	}

	out := make([]RerankResult, 0, len(parsed.Scores))
	for _, item := range parsed.Scores {
		if item.Index < 0 || item.Index >= len(hits) {
			continue
		}
		out = append(out, RerankResult{
			Index:          item.Index,
			RelevanceScore: clamp01(item.Score),
		})
	}
	if len(out) == 0 {
		return nil, errors.New("listwise reranker returned no valid indices")
	}
	return out, nil
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end < start {
		return ""
	}
	return s[start : end+1]
}

// --- Reindex & Org Settings ---

// ReindexDocument triggers re-indexing for a single document inside an editable Space.
func (s *Service) ReindexDocument(ctx context.Context, viewer Viewer, spaceID, docID string) error {
	if _, err := s.requireEditableSpace(ctx, viewer, spaceID); err != nil {
		return err
	}
	if !crypto.IsUUID(docID) {
		return errBadRequest("invalid document id")
	}
	doc, err := s.store.GetDocument(ctx, viewer.OrgID, spaceID, docID)
	if err != nil {
		return err
	}
	if doc.CurrentVersionID == nil {
		return errBadRequest("document has no version to index")
	}
	ver, err := s.store.GetVersion(ctx, viewer.OrgID, spaceID, docID, *doc.CurrentVersionID)
	if err != nil {
		return err
	}
	_ = s.store.SetDocumentStatus(ctx, viewer.OrgID, spaceID, docID, StatusPending, "", nil, nil, ver.ID)
	s.dispatchIngest(ctx, IngestJob{
		OrgID:       viewer.OrgID,
		SpaceID:   spaceID,
		DocumentID:  doc.ID,
		VersionID:   ver.ID,
		VersionNum:  ver.VersionNum,
		UserID:      viewer.UserID,
		SkipConvert: false,
	})
	return nil
}

// ReindexOrg starts an organization-wide reindex (admin only) and returns the number of queued documents.
func (s *Service) ReindexOrg(ctx context.Context, viewer Viewer) (int, error) {
	if !viewer.IsAdmin() {
		return 0, errForbidden("admin access required")
	}
	jobs, err := s.store.ListOrgDocumentsForReindex(ctx, viewer.OrgID, "", "", viewer.UserID)
	if err != nil {
		return 0, err
	}
	if len(jobs) == 0 {
		_ = s.store.UpdateReindexProgress(ctx, viewer.OrgID, ReindexIdle, 0, 0, "")
		return 0, nil
	}
	if err := s.store.UpdateReindexProgress(ctx, viewer.OrgID, ReindexRunning, len(jobs), 0, ""); err != nil {
		return 0, err
	}

	reindexJob := ReindexJob{OrgID: viewer.OrgID, UserID: viewer.UserID}
	if s.dispatcher != nil {
		if err := s.dispatcher.DispatchReindex(ctx, reindexJob); err != nil {
			_ = s.store.UpdateReindexProgress(ctx, viewer.OrgID, ReindexFailed, len(jobs), 0, err.Error())
			return 0, errInternal("failed to dispatch reindex: " + err.Error())
		}
		return len(jobs), nil
	}

	go func() {
		if err := s.RunOrgReindex(context.Background(), reindexJob); err != nil {
			s.logger.Warn("in-process org reindex failed", "org_id", sanitizeLogValue(viewer.OrgID), "err", sanitizeLogErr(err))
		}
	}()
	return len(jobs), nil
}

// RunOrgReindex executes a ReindexJob sequentially, updating org_space_settings progress counters.
func (s *Service) RunOrgReindex(ctx context.Context, job ReindexJob) error {
	jobs, err := s.store.ListOrgDocumentsForReindex(ctx, job.OrgID, job.SpaceID, job.DocumentID, job.UserID)
	if err != nil {
		_ = s.store.UpdateReindexProgress(ctx, job.OrgID, ReindexFailed, 0, 0, err.Error())
		return err
	}
	total := len(jobs)
	if err := s.store.UpdateReindexProgress(ctx, job.OrgID, ReindexRunning, total, 0, ""); err != nil {
		return err
	}

	completed := 0
	var failedDocs int
	var lastErr string
	for _, docJob := range jobs {
		if ctx.Err() != nil {
			_ = s.store.UpdateReindexProgress(ctx, job.OrgID, ReindexFailed, total, completed, ctx.Err().Error())
			return ctx.Err()
		}
		if err := s.IngestVersion(ctx, docJob); err != nil {
			failedDocs++
			lastErr = err.Error()
			s.logger.Warn("reindex document failed", "doc_id", sanitizeLogValue(docJob.DocumentID), "err", sanitizeLogErr(err))
		}
		completed++
		_ = s.store.UpdateReindexProgress(ctx, job.OrgID, ReindexRunning, total, completed, "")
	}

	if failedDocs > 0 {
		msg := fmt.Sprintf("%d of %d documents failed to reindex (last error: %s)", failedDocs, total, lastErr)
		_ = s.store.UpdateReindexProgress(ctx, job.OrgID, ReindexFailed, total, completed, msg)
		return errors.New(msg)
	}
	return s.store.UpdateReindexProgress(ctx, job.OrgID, ReindexIdle, total, completed, "")
}

// GetOrgSettings returns the organization's Space settings.
func (s *Service) GetOrgSettings(ctx context.Context, viewer Viewer) (*OrgSpaceSettings, error) {
	return s.store.GetOrgSettings(ctx, viewer.OrgID)
}

// UpdateOrgSettings updates the organization's Space settings (admin only).
func (s *Service) UpdateOrgSettings(ctx context.Context, viewer Viewer, in UpdateOrgSettingsInput) (*OrgSpaceSettings, error) {
	if !viewer.IsAdmin() {
		return nil, errForbidden("admin access required")
	}
	return s.store.UpsertOrgSettings(ctx, viewer.OrgID, in)
}

// --- Internal Helpers ---

func (s *Service) syncDocumentWikiLinks(ctx context.Context, orgID, spaceID, sourceDocID, markdown string) {
	targetIDs := ExtractWikiLinkDocIDs(markdown)
	if err := s.store.ReplaceDocumentLinks(ctx, orgID, spaceID, sourceDocID, targetIDs); err != nil {
		s.logger.Warn("failed to sync document wiki links", "doc_id", sanitizeLogValue(sourceDocID), "err", sanitizeLogErr(err))
	}
}

func (s *Service) requireEditableSpace(ctx context.Context, viewer Viewer, spaceID string) (*SpaceSummary, error) {
	if !crypto.IsUUID(spaceID) {
		return nil, errBadRequest("invalid space id")
	}
	lib, err := s.store.GetVisible(ctx, viewer.OrgID, spaceID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	if !lib.CanEdit {
		return nil, errForbidden("you do not have permission to edit this space")
	}
	return lib, nil
}

func (s *Service) checkStorageQuota(ctx context.Context, orgID string, sizeBytes int64) error {
	settings, err := s.store.GetOrgSettings(ctx, orgID)
	if err != nil {
		return err
	}
	return s.checkStorageQuotaWithSettings(ctx, orgID, settings, sizeBytes)
}

func (s *Service) checkStorageQuotaWithSettings(ctx context.Context, orgID string, settings *OrgSpaceSettings, sizeBytes int64) error {
	if settings != nil && settings.StorageQuotaBytes > 0 {
		used, err := s.store.OrgStorageUsageBytes(ctx, orgID)
		if err != nil {
			return err
		}
		if used+sizeBytes > settings.StorageQuotaBytes {
			return errPayloadTooLarge("organization space storage quota exceeded")
		}
	}
	return nil
}

func (s *Service) checkUploadLimits(ctx context.Context, orgID string, sizeBytes int64) error {
	settings, err := s.store.GetOrgSettings(ctx, orgID)
	if err != nil {
		return err
	}
	maxFile := settings.MaxFileSizeBytes
	if maxFile <= 0 {
		maxFile = DefaultMaxFileSizeBytes
	}
	if sizeBytes > maxFile {
		return errPayloadTooLarge(fmt.Sprintf("file exceeds maximum allowed size of %d bytes", maxFile))
	}
	return s.checkStorageQuotaWithSettings(ctx, orgID, settings, sizeBytes)
}

func (s *Service) dispatchIngest(ctx context.Context, job IngestJob) {
	if s.dispatcher != nil {
		if err := s.dispatcher.DispatchIngest(ctx, job); err == nil {
			return
		} else {
			s.logger.Warn("ingest dispatcher failed; running in-process fallback", "doc_id", sanitizeLogValue(job.DocumentID), "err", sanitizeLogErr(err))
		}
	}
	go func() {
		if err := s.IngestVersion(context.Background(), job); err != nil {
			s.logger.Warn("in-process document ingestion failed", "doc_id", sanitizeLogValue(job.DocumentID), "err", sanitizeLogErr(err))
		}
	}()
}

func (s *Service) markFailed(ctx context.Context, job IngestJob, err error) {
	msg := err.Error()
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	_ = s.store.SetDocumentStatus(ctx, job.OrgID, job.SpaceID, job.DocumentID, StatusFailed, msg, nil, nil, job.VersionID)
}

// PurgeObjectKeys best-effort deletes the specified S3 object keys asynchronously.
func (s *Service) PurgeObjectKeys(_ context.Context, keys []string) {
	s.purgeS3Keys(keys)
}

func (s *Service) purgeS3Keys(keys []string) {
	if s.objects == nil || len(keys) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, k := range keys {
			if err := s.objects.Delete(ctx, k); err != nil {
				s.logger.Warn("failed to purge space s3 object", "key", sanitizeLogValue(k), "err", sanitizeLogErr(err))
			}
		}
	}()
}

func sanitizeLogValue(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

func sanitizeLogErr(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeLogValue(err.Error())
}

func normalizeContentType(raw, ext string) string {
	v := strings.TrimSpace(raw)
	if idx := strings.IndexByte(v, ';'); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	v = strings.ToLower(v)
	if v == "" || v == "application/octet-stream" {
		if guessed := contentTypeForExt(ext); guessed != "application/octet-stream" {
			return guessed
		}
	}
	if v == "" {
		return "application/octet-stream"
	}
	return v
}

func defaultTitleFromFilename(filename string) string {
	ext := path.Ext(filename)
	stem := strings.TrimSpace(strings.TrimSuffix(filename, ext))
	if stem == "" {
		return filename
	}
	return stem
}

func truncateChars(s string, maxChars int) (string, bool) {
	if len(s) <= maxChars {
		return s, false
	}
	end := snapUTF8Boundary(s, 0, maxChars)
	return s[:end], true
}

// ContentDisposition builds an RFC 5987 Content-Disposition header value.
func ContentDisposition(filename, mode string) string {
	if mode != "inline" {
		mode = "attachment"
	}
	var ascii strings.Builder
	for _, r := range filename {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, mode, ascii.String(), url.PathEscape(filename))
}

// IsSafeInlineContentType reports whether a MIME type is safe to render inline (PDF, image, text).
// HTML/SVG are intentionally excluded to avoid serving active scripts inline on the API origin.
func IsSafeInlineContentType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if ct == "application/pdf" {
		return true
	}
	if strings.HasPrefix(ct, "image/") && ct != "image/svg+xml" {
		return true
	}
	if ct == "text/plain" || ct == "text/markdown" || ct == "text/csv" || ct == "application/json" {
		return true
	}
	return false
}
