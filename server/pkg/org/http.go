package org

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/s3"
)

const (
	logoMaxBytes              = 2 * 1024 * 1024
	approvalPolicyPromptKVKey = "assistant_approval_policy_prompt"
)

var logoTypes = []struct {
	contentType string
	ext         string
}{
	{"image/png", "png"},
	{"image/jpeg", "jpg"},
	{"image/webp", "webp"},
	{"image/gif", "gif"},
	{"image/svg+xml", "svg"},
}

// CallerIdentity extracts the authenticated caller's org ID from context.
type CallerIdentity func(ctx context.Context) (orgID string, ok bool)

// Handler wires organization branding, settings, logo, and event routes.
type Handler struct {
	store        *Store
	objects      s3.Store
	requireUser  func(http.Handler) http.Handler
	requireAdmin func(http.Handler) http.Handler
	callerOrgID  CallerIdentity
}

// NewHandler creates an org Handler.
func NewHandler(
	store *Store,
	objects s3.Store,
	requireUser func(http.Handler) http.Handler,
	requireAdmin func(http.Handler) http.Handler,
	callerOrgID CallerIdentity,
) *Handler {
	return &Handler{
		store:        store,
		objects:      objects,
		requireUser:  requireUser,
		requireAdmin: requireAdmin,
		callerOrgID:  callerOrgID,
	}
}

// RegisterRoutes attaches all organization and event endpoints.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/org", h.requireUser(http.HandlerFunc(h.handleGetOrg)))
	mux.Handle("PUT /api/v1/org", h.requireAdmin(http.HandlerFunc(h.handlePutOrg)))
	mux.Handle("PUT /api/v1/org/remote-images", h.requireAdmin(http.HandlerFunc(h.handlePutRemoteImages)))
	mux.Handle("GET /api/v1/org/settings", h.requireAdmin(http.HandlerFunc(h.handleGetSettings)))
	mux.Handle("PUT /api/v1/org/settings", h.requireAdmin(http.HandlerFunc(h.handlePutSettings)))
	mux.Handle("PUT /api/v1/org/logo", h.requireAdmin(http.HandlerFunc(h.handlePutLogo)))
	mux.Handle("DELETE /api/v1/org/logo", h.requireAdmin(http.HandlerFunc(h.handleDeleteLogo)))
	mux.Handle("GET /api/v1/org/logo", h.requireUser(http.HandlerFunc(h.handleGetOwnLogo)))
	mux.HandleFunc("GET /api/v1/orgs/{orgId}/logo", h.handleGetPublicLogo)
	mux.Handle("GET /api/v1/events", h.requireUser(http.HandlerFunc(h.handleListEvents)))
	mux.Handle("GET /api/v1/admin/approval-policy-prompt", h.requireAdmin(http.HandlerFunc(h.handleGetApprovalPolicyPrompt)))
	mux.Handle("PUT /api/v1/admin/approval-policy-prompt", h.requireAdmin(http.HandlerFunc(h.handlePutApprovalPolicyPrompt)))
}

func (h *Handler) handleGetOrg(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	id, err := h.store.GetIdentity(r.Context(), orgID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, id)
}

func (h *Handler) handlePutOrg(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	var body struct {
		Name               *string `json:"name"`
		WorkspaceName      *string `json:"workspace_name"`
		RemoteImages       *string `json:"remote_images"`
		ThreadKagentAgent  *string `json:"thread_kagent_agent"`
		RoutineKagentAgent *string `json:"routine_kagent_agent"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	name := body.Name
	if name == nil && body.WorkspaceName != nil {
		name = body.WorkspaceName
	}
	updated, err := h.store.Update(r.Context(), orgID, UpdatePatch{
		Name:               name,
		RemoteImages:       body.RemoteImages,
		ThreadKagentAgent:  body.ThreadKagentAgent,
		RoutineKagentAgent: body.RoutineKagentAgent,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"name":                 updated.Name,
		"logo_url":             updated.LogoURL,
		"telemetry":            true,
		"telemetry_enabled":    true,
		"remote_images":        updated.RemoteImages,
		"thread_kagent_agent":  updated.ThreadKagentAgent,
		"routine_kagent_agent": updated.RoutineKagentAgent,
	})
}

func (h *Handler) handlePutRemoteImages(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	var body struct {
		RemoteImages *string `json:"remote_images"`
		Policy       *string `json:"policy"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	val := body.RemoteImages
	if val == nil {
		val = body.Policy
	}
	if val == nil {
		writeError(w, errBadRequest("missing remote_images"))
		return
	}
	updated, err := h.store.Update(r.Context(), orgID, UpdatePatch{RemoteImages: val})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"remote_images": updated.RemoteImages,
	})
}

func (h *Handler) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	id, err := h.store.GetIdentity(r.Context(), orgID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workspace_name":       id.Name,
		"logo_url":             id.LogoURL,
		"workspace_logo_key":   id.WorkspaceLogoKey,
		"telemetry_enabled":    true,
		"remote_images":        id.RemoteImages,
		"thread_kagent_agent":  id.ThreadKagentAgent,
		"routine_kagent_agent": id.RoutineKagentAgent,
	})
}

func (h *Handler) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	h.handlePutOrg(w, r)
}

func (h *Handler) handlePutLogo(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	ct := strings.TrimSpace(r.URL.Query().Get("content_type"))
	if ct == "" {
		hdr := r.Header.Get("Content-Type")
		if semi := strings.IndexByte(hdr, ';'); semi >= 0 {
			hdr = hdr[:semi]
		}
		ct = strings.TrimSpace(hdr)
	}
	if ct == "" || ct == "application/octet-stream" {
		ct = "image/png"
	}
	ext := logoExtForContentType(ct)
	if ext == "" {
		writeError(w, errBadRequest("unsupported image type (png, jpeg, webp, gif, svg)"))
		return
	}
	limited := io.LimitReader(r.Body, logoMaxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		writeError(w, errBadRequest("failed to read logo upload"))
		return
	}
	if len(data) == 0 {
		writeError(w, errBadRequest("empty upload"))
		return
	}
	if len(data) > logoMaxBytes {
		writeError(w, errBadRequest("logo too large (max 2 MiB)"))
		return
	}
	key := fmt.Sprintf("orgs/%s/logo.%s", orgID, ext)
	if err := h.objects.Put(r.Context(), key, data, ct); err != nil {
		writeError(w, errInternal("object store write failed"))
		return
	}
	logoURL := fmt.Sprintf("/api/v1/orgs/%s/logo", orgID)
	if err := h.store.SetLogo(r.Context(), orgID, key, logoURL); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"logo_url": logoURL,
	})
}

func (h *Handler) handleDeleteLogo(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	prevKey, err := h.store.ClearLogo(r.Context(), orgID)
	if err != nil {
		writeError(w, err)
		return
	}
	if prevKey != "" {
		_ = h.objects.Delete(r.Context(), prevKey)
	}
	for _, lt := range logoTypes {
		_ = h.objects.Delete(r.Context(), fmt.Sprintf("orgs/%s/logo.%s", orgID, lt.ext))
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleGetOwnLogo(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	h.serveLogoBytes(w, r, orgID)
}

func (h *Handler) handleGetPublicLogo(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("orgId")
	if !crypto.IsUUID(orgID) {
		writeError(w, errBadRequest("invalid orgId"))
		return
	}
	h.serveLogoBytes(w, r, orgID)
}

func (h *Handler) serveLogoBytes(w http.ResponseWriter, r *http.Request, orgID string) {
	id, err := h.store.GetIdentity(r.Context(), orgID)
	if err != nil {
		writeError(w, err)
		return
	}
	if id.LogoURL == nil {
		writeError(w, errNotFound("no logo set"))
		return
	}

	if id.WorkspaceLogoKey != nil && *id.WorkspaceLogoKey != "" {
		if data, err := h.objects.Get(r.Context(), *id.WorkspaceLogoKey); err == nil {
			ct := contentTypeForLogoKey(*id.WorkspaceLogoKey)
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
	}

	for _, lt := range logoTypes {
		key := fmt.Sprintf("orgs/%s/logo.%s", orgID, lt.ext)
		data, err := h.objects.Get(r.Context(), key)
		if err != nil {
			if errors.Is(err, s3.ErrNotFound) {
				continue
			}
			continue
		}
		w.Header().Set("Content-Type", lt.contentType)
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	writeError(w, errNotFound("no logo set"))
}

func (h *Handler) handleListEvents(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	events, err := h.store.ListEvents(r.Context(), orgID, 200)
	if err != nil {
		writeError(w, errInternal("failed to list org events"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (h *Handler) handleGetApprovalPolicyPrompt(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	val, _, err := h.store.GetKV(r.Context(), orgID, approvalPolicyPromptKVKey)
	if err != nil {
		writeError(w, errInternal("failed to load approval policy prompt"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"prompt": strings.TrimSpace(val),
	})
}

func (h *Handler) handlePutApprovalPolicyPrompt(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.callerOrgID(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller org"))
		return
	}
	var body struct {
		Prompt *string `json:"prompt"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if body.Prompt == nil {
		writeError(w, errBadRequest("missing prompt"))
		return
	}
	prompt := strings.TrimSpace(*body.Prompt)
	if len([]byte(prompt)) > 16000 {
		writeError(w, errBadRequest("prompt too long (max 16000 bytes)"))
		return
	}
	if prompt == "" {
		if err := h.store.DeleteKV(r.Context(), orgID, approvalPolicyPromptKVKey); err != nil {
			writeError(w, errInternal("failed to clear approval policy prompt"))
			return
		}
	} else {
		if err := h.store.SetKV(r.Context(), orgID, approvalPolicyPromptKVKey, prompt); err != nil {
			writeError(w, errInternal("failed to save approval policy prompt"))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"prompt": prompt,
	})
}

func logoExtForContentType(ct string) string {
	for _, lt := range logoTypes {
		if lt.contentType == ct {
			return lt.ext
		}
	}
	return ""
}

func contentTypeForLogoKey(key string) string {
	for _, lt := range logoTypes {
		if strings.HasSuffix(key, "."+lt.ext) {
			return lt.contentType
		}
	}
	return "application/octet-stream"
}

func decodeJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return errBadRequest("expected JSON body")
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(out); err != nil {
		return errBadRequest("invalid JSON body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if e, ok := err.(*APIError); ok {
		apiErr = e
	} else {
		apiErr = errInternal("internal server error")
	}
	writeJSON(w, apiErr.Status, map[string]any{
		"error": map[string]string{
			"code":    apiErr.Code,
			"message": apiErr.Message,
		},
	})
}
