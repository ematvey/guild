package skills

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"guild.dev/server/internal/auth"
)

// Handler exposes the Skills catalog and Registry HTTP APIs.
type Handler struct {
	svc *Service
}

// NewHandler creates a Skills HTTP Handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes attaches all /api/v1/skills* and /api/v1/registry* routes onto mux.
func (h *Handler) RegisterRoutes(
	mux *http.ServeMux,
	requireUser func(http.Handler) http.Handler,
	requireAdmin func(http.Handler) http.Handler,
) {
	// Skills API
	mux.Handle("POST /api/v1/skills", requireUser(http.HandlerFunc(h.handleCreateSkill)))
	mux.Handle("PUT /api/v1/skills/{slug}", requireUser(http.HandlerFunc(h.handleUpdateSkill)))
	mux.Handle("GET /api/v1/skills/activity", requireUser(http.HandlerFunc(h.handleActivity)))
	mux.Handle("GET /api/v1/skills/teams", requireUser(http.HandlerFunc(h.handleTeams)))
	mux.Handle("GET /api/v1/skills/installs", requireUser(http.HandlerFunc(h.handleInstalls)))
	mux.Handle("GET /api/v1/skills/sync-payload", requireUser(http.HandlerFunc(h.handleSyncPayload)))
	mux.Handle("GET /api/v1/skills", requireUser(http.HandlerFunc(h.handleCatalog)))
	mux.Handle("GET /api/v1/skills/{slug}", requireUser(http.HandlerFunc(h.handleDetail)))
	mux.Handle("GET /api/v1/skills/{slug}/source", requireUser(http.HandlerFunc(h.handleSource)))
	mux.Handle("POST /api/v1/skills/{slug}/install", requireUser(http.HandlerFunc(h.handleInstall)))
	mux.Handle("DELETE /api/v1/skills/{slug}/install", requireUser(http.HandlerFunc(h.handleUninstall)))
	mux.Handle("POST /api/v1/skills/{slug}/pin", requireUser(http.HandlerFunc(h.handlePin)))
	mux.Handle("POST /api/v1/skills/{slug}/gate", requireUser(http.HandlerFunc(h.handleGate)))
	mux.Handle("POST /api/v1/skills/{slug}/unpublish", requireUser(http.HandlerFunc(h.handleUnpublish)))

	// Registry API
	mux.Handle("POST /api/v1/registry/{kind}", requireUser(http.HandlerFunc(h.handleRegistryPublish)))
	mux.Handle("GET /api/v1/registry/{kind}", requireUser(http.HandlerFunc(h.handleRegistryList)))
	mux.Handle("GET /api/v1/registry/{kind}/{slug}", requireUser(http.HandlerFunc(h.handleRegistryVersions)))
	mux.Handle("GET /api/v1/registry/{kind}/{slug}/{version}/bundle", requireUser(http.HandlerFunc(h.handleRegistryBundle)))
	mux.Handle("POST /api/v1/registry/{kind}/{slug}/review", requireAdmin(http.HandlerFunc(h.handleRegistryReview)))
}

func actorFromRequest(r *http.Request) (Actor, bool) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		return Actor{}, false
	}
	label := u.Email
	if u.DisplayName != nil && *u.DisplayName != "" {
		label = *u.DisplayName
	}
	return Actor{
		OrgID:  u.OrgID,
		UserID: u.ID,
		Role:   u.Role,
		Label:  label,
	}, true
}

func (h *Handler) handleCreateSkill(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeOptionalJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	slug, ok := body["slug"].(string)
	if !ok || slug == "" {
		writeError(w, errBadRequest("missing slug"))
		return
	}
	desc, _ := body["description"].(string)
	var ownerTeamID *string
	if tid, ok := body["owner_team_id"].(string); ok && tid != "" {
		ownerTeamID = &tid
	}

	if forkedFrom, ok := body["forked_from"].(string); ok && forkedFrom != "" {
		fromVer, _ := body["from_version"].(string)
		version, err := h.svc.ForkSkill(r.Context(), actor, slug, forkedFrom, fromVer, desc, ownerTeamID)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"slug": slug, "version": version})
		return
	}

	bodyText, ok := body["body"].(string)
	if !ok {
		writeError(w, errBadRequest("missing body"))
		return
	}
	extra, err := parseExtraFiles(body["files"])
	if err != nil {
		writeError(w, err)
		return
	}
	version, err := h.svc.PublishSkill(r.Context(), actor, slug, desc, bodyText, extra, ownerTeamID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"slug": slug, "version": version})
}

func (h *Handler) handleUpdateSkill(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	slug := r.PathValue("slug")
	body, err := decodeOptionalJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	desc, ok := body["description"].(string)
	if !ok {
		writeError(w, errBadRequest("missing description"))
		return
	}
	bodyText, ok := body["body"].(string)
	if !ok {
		writeError(w, errBadRequest("missing body"))
		return
	}
	extra, err := parseExtraFiles(body["files"])
	if err != nil {
		writeError(w, err)
		return
	}
	version, err := h.svc.UpdateSkill(r.Context(), actor, slug, desc, bodyText, extra)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"slug": slug, "version": version})
}

func (h *Handler) handleActivity(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	filter := r.URL.Query().Get("filter")
	if filter == "" {
		filter = "all"
	}
	if filter != "all" && filter != "changes" {
		writeError(w, errBadRequest("filter must be all or changes"))
		return
	}
	events, err := h.svc.store.ListActivity(r.Context(), actor.OrgID, filter, 200)
	if err != nil {
		writeError(w, errInternal("failed to list activity"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (h *Handler) handleTeams(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	teams, err := h.svc.store.ListTeamsForUser(r.Context(), actor.OrgID, actor.UserID)
	if err != nil {
		writeError(w, errInternal("failed to list teams"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": teams})
}

func (h *Handler) handleInstalls(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	installs, err := h.svc.store.ListInstallsForUser(r.Context(), actor.OrgID, actor.UserID)
	if err != nil {
		writeError(w, errInternal("failed to list installs"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"installs": installs})
}

func (h *Handler) handleSyncPayload(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	payload, err := h.svc.SyncPayload(r.Context(), actor.OrgID, actor.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (h *Handler) handleCatalog(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var q *string
	if raw := r.URL.Query().Get("q"); raw != "" {
		q = &raw
	}
	items, err := h.svc.store.Catalog(r.Context(), actor.OrgID, q, 200)
	if err != nil {
		writeError(w, errInternal("failed to list skill catalog"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleDetail(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	detail, err := h.svc.GetDetail(r.Context(), actor.OrgID, actor.UserID, r.PathValue("slug"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleSource(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	src, err := h.svc.GetSource(r.Context(), actor.OrgID, actor.UserID, r.PathValue("slug"), r.URL.Query().Get("version"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, src)
}

func (h *Handler) handleInstall(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeOptionalJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var pinned *string
	if v, ok := body["version"].(string); ok && v != "" {
		pinned = &v
	}
	inst, err := h.svc.Install(r.Context(), actor, r.PathValue("slug"), pinned)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"install": inst})
}

func (h *Handler) handleUninstall(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.Uninstall(r.Context(), actor, r.PathValue("slug")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) handlePin(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeOptionalJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var ver *string
	if raw, exists := body["version"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok || s == "" {
			writeError(w, errBadRequest("version must be a non-empty string or null"))
			return
		}
		ver = &s
	}
	inst, err := h.svc.SetPin(r.Context(), actor, r.PathValue("slug"), ver)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"install": inst})
}

func (h *Handler) handleGate(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeOptionalJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	enabled, ok := body["enabled"].(bool)
	if !ok {
		writeError(w, errBadRequest("enabled must be a boolean"))
		return
	}
	if err := h.svc.SetGate(r.Context(), actor, r.PathValue("slug"), enabled); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) handleUnpublish(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.Unpublish(r.Context(), actor, r.PathValue("slug")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// --- Registry HTTP handlers ---

func validRegistryKind(kind string) error {
	if kind != "skill" {
		return errNotFound("integration registry lives at the gateway")
	}
	return nil
}

func (h *Handler) handleRegistryPublish(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	kind := r.PathValue("kind")
	if err := validRegistryKind(kind); err != nil {
		writeError(w, err)
		return
	}
	slug := r.URL.Query().Get("slug")
	if slug == "" {
		writeError(w, errBadRequest("missing slug query param"))
		return
	}
	version := r.URL.Query().Get("version")
	if version == "" {
		writeError(w, errBadRequest("missing version query param"))
		return
	}
	if r.Body == nil {
		writeError(w, errBadRequest("missing bundle body"))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBundleBytes+1))
	if err != nil {
		writeError(w, errBadRequest("failed to read bundle"))
		return
	}
	if len(body) > MaxBundleBytes {
		writeError(w, errBadRequest("bundle exceeds 50 MiB"))
		return
	}

	parsed, err := ParseBundle(body)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := ValidateManifest(parsed.Manifest); err != nil {
		writeError(w, errBadRequest(err.Error()))
		return
	}
	if parsed.Manifest.Kind != kind {
		writeError(w, errBadRequest(fmt.Sprintf("manifest kind %s does not match path kind %s", parsed.Manifest.Kind, kind)))
		return
	}
	if parsed.Manifest.Slug != slug {
		writeError(w, errBadRequest(fmt.Sprintf("manifest slug %s does not match query slug %s", parsed.Manifest.Slug, slug)))
		return
	}
	if parsed.Manifest.Version != version {
		writeError(w, errBadRequest(fmt.Sprintf("manifest version %s does not match query version %s", parsed.Manifest.Version, version)))
		return
	}
	if kind == "skill" && parsed.ReadFile("SKILL.md") == nil {
		writeError(w, errBadRequest("skill bundles must contain SKILL.md at the root"))
		return
	}

	desc := SingleLineDescription(parsed.Manifest.Description)
	if err := h.svc.PublishRegistryBundle(r.Context(), actor, kind, slug, version, desc, parsed.RawManifest, body); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"slug": slug, "version": version})
}

func (h *Handler) handleRegistryList(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	kind := r.PathValue("kind")
	if err := validRegistryKind(kind); err != nil {
		writeError(w, err)
		return
	}
	items, err := h.svc.store.ListItems(r.Context(), actor.OrgID, kind)
	if err != nil {
		writeError(w, errInternal("failed to list registry items"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleRegistryVersions(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	kind := r.PathValue("kind")
	if err := validRegistryKind(kind); err != nil {
		writeError(w, err)
		return
	}
	versions, err := h.svc.store.ItemVersions(r.Context(), actor.OrgID, kind, r.PathValue("slug"))
	if err != nil {
		writeError(w, errInternal("failed to list registry versions"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": versions})
}

func (h *Handler) handleRegistryBundle(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	kind := r.PathValue("kind")
	if err := validRegistryKind(kind); err != nil {
		writeError(w, err)
		return
	}
	slug := r.PathValue("slug")
	version := r.PathValue("version")

	stored, err := h.svc.store.GetVersion(r.Context(), actor.OrgID, kind, slug, version)
	if err != nil {
		writeError(w, err)
		return
	}
	if kind != "skill" && actor.Role != "admin" {
		appVer, appSHA, ok, err := h.svc.store.ApprovedBundle(r.Context(), actor.OrgID, kind, slug)
		if err != nil {
			writeError(w, errInternal("failed to check approval"))
			return
		}
		if !ok || appVer != version || stored.BundleSHA256 == nil || *stored.BundleSHA256 != appSHA {
			writeError(w, errForbidden("only the approved version can be installed"))
			return
		}
	}

	rc, _, _, err := h.svc.objects.GetStream(r.Context(), stored.ObjectKey)
	if err != nil {
		writeError(w, errInternal(fmt.Sprintf("object store read failed: %v", err)))
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (h *Handler) handleRegistryReview(w http.ResponseWriter, r *http.Request) {
	actor, ok := actorFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	kind := r.PathValue("kind")
	if err := validRegistryKind(kind); err != nil {
		writeError(w, err)
		return
	}
	slug := r.PathValue("slug")
	body, err := decodeOptionalJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	status, ok := body["status"].(string)
	if !ok || status == "" {
		writeError(w, errBadRequest("missing status"))
		return
	}
	if status != "draft" && status != "approved" {
		writeError(w, errBadRequest("status must be draft or approved"))
		return
	}
	var revVer, revSHA *string
	if s, ok := body["reviewed_version"].(string); ok && s != "" {
		revVer = &s
	}
	if s, ok := body["reviewed_bundle_sha256"].(string); ok && s != "" {
		revSHA = &s
	}
	if status == "approved" && (revVer == nil || revSHA == nil) {
		writeError(w, errBadRequest("approval requires reviewed_version and reviewed_bundle_sha256"))
		return
	}
	if err := h.svc.store.SetReview(r.Context(), actor.OrgID, kind, slug, status, revVer, revSHA); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func parseExtraFiles(raw any) (map[string]string, error) {
	if raw == nil {
		return map[string]string{}, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, errBadRequest("files must be an array")
	}
	out := make(map[string]string, len(list))
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, errBadRequest("each file entry must be an object")
		}
		p, _ := m["path"].(string)
		content, ok := m["content"].(string)
		if !ok {
			return nil, errBadRequest(fmt.Sprintf("missing content for %s", p))
		}
		if err := ValidateExtraFilePath(p); err != nil {
			return nil, errBadRequest(err.Error())
		}
		if _, dup := out[p]; dup {
			return nil, errBadRequest(fmt.Sprintf("duplicate file path: %s", p))
		}
		out[p] = content
	}
	return out, nil
}

func decodeOptionalJSONMap(r *http.Request) (map[string]any, error) {
	if r.Body == nil {
		return map[string]any{}, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil, errBadRequest("failed to read request body")
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return nil, errBadRequest("invalid JSON body")
	}
	return out, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, apiErr.Status, map[string]any{
			"error": map[string]string{
				"code":    apiErr.Code,
				"message": apiErr.Message,
			},
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": map[string]string{
			"code":    "internal",
			"message": "internal server error",
		},
	})
}
