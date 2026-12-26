package projects

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"guild.dev/server/pkg/crypto"
)

// Caller identifies the authenticated Member making a projects request.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

// Handler exposes /api/v1/projects CRUD routes.
type Handler struct {
	store       *Store
	requireUser func(http.Handler) http.Handler
	caller      CallerLookup
}

// NewHandler creates a projects Handler.
func NewHandler(store *Store, requireUser func(http.Handler) http.Handler, caller CallerLookup) *Handler {
	return &Handler{
		store:       store,
		requireUser: requireUser,
		caller:      caller,
	}
}

// RegisterRoutes attaches all project CRUD endpoints.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/projects", h.requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("POST /api/v1/projects", h.requireUser(http.HandlerFunc(h.handleCreate)))
	mux.Handle("GET /api/v1/projects/{id}", h.requireUser(http.HandlerFunc(h.handleGet)))
	mux.Handle("PATCH /api/v1/projects/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("PUT /api/v1/projects/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("DELETE /api/v1/projects/{id}", h.requireUser(http.HandlerFunc(h.handleDelete)))
	mux.Handle("GET /api/v1/projects/{id}/spaces", h.requireUser(http.HandlerFunc(h.handleListLinkedSpaces)))
	mux.Handle("POST /api/v1/projects/{id}/spaces", h.requireUser(http.HandlerFunc(h.handleLinkSpace)))
	mux.Handle("DELETE /api/v1/projects/{id}/spaces/{spaceId}", h.requireUser(http.HandlerFunc(h.handleUnlinkSpace)))
	mux.Handle("POST /api/v1/projects/{id}/spaces/{spaceId}/share-with-project", h.requireUser(http.HandlerFunc(h.handleShareSpaceWithProject)))
	mux.Handle("GET /api/v1/projects/{id}/local-folders", h.requireUser(http.HandlerFunc(h.handleListLocalFolders)))
	mux.Handle("POST /api/v1/projects/{id}/local-folders", h.requireUser(http.HandlerFunc(h.handleLinkLocalFolder)))
	mux.Handle("DELETE /api/v1/projects/{id}/local-folders/{rootId}", h.requireUser(http.HandlerFunc(h.handleUnlinkLocalFolder)))
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	qArchived := r.URL.Query().Get("archived")
	archived := qArchived == "1" || qArchived == "true"
	rows, err := h.store.ListForCaller(r.Context(), c.OrgID, c.UserID, c.IsAdmin, archived)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": rows})
}

func (h *Handler) handleCreate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body struct {
		Name               *string  `json:"name"`
		Description        *string  `json:"description"`
		Instructions       *string  `json:"instructions"`
		Folder             *string  `json:"folder"`
		MachineID          *string  `json:"machine_id"`
		SpaceIDs           []string `json:"space_ids"`
		LocalFolderRootIDs []string `json:"local_folder_root_ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	opts := CreateOptions{
		SpaceIDs:           body.SpaceIDs,
		LocalFolderRootIDs: body.LocalFolderRootIDs,
		IsAdmin:            c.IsAdmin,
	}
	if body.Folder != nil {
		opts.Folder = *body.Folder
	}
	if body.MachineID != nil {
		opts.MachineID = *body.MachineID
	}
	if body.Name != nil {
		opts.Name = *body.Name
	}
	if body.Description != nil {
		opts.Description = *body.Description
	}
	if body.Instructions != nil {
		opts.Instructions = *body.Instructions
	}
	created, err := h.store.CreateWithOptions(r.Context(), c.OrgID, c.UserID, opts)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, created)
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	proj, err := h.store.GetForCaller(r.Context(), c.OrgID, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, proj)
}

func (h *Handler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	var body struct {
		Name         *string `json:"name"`
		Description  *string `json:"description"`
		Instructions *string `json:"instructions"`
		Folder       *string `json:"folder"`
		MachineID    *string `json:"machine_id"`
		Archived     *bool   `json:"archived"`
		Pinned       *bool   `json:"pinned"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.store.Update(r.Context(), c.OrgID, id, c.UserID, UpdatePatch{
		Name:         body.Name,
		Description:  body.Description,
		Instructions: body.Instructions,
		Folder:       body.Folder,
		MachineID:    body.MachineID,
		Archived:     body.Archived,
		Pinned:       body.Pinned,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	if err := h.store.Delete(r.Context(), c.OrgID, id, c.UserID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleListLinkedSpaces(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	items, err := h.store.ListLinkedSpaces(r.Context(), c.OrgID, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": items})
}

func (h *Handler) handleLinkSpace(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	var body struct {
		SpaceID string `json:"space_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if !crypto.IsUUID(body.SpaceID) {
		writeError(w, errBadRequest("invalid space_id"))
		return
	}
	linked, err := h.store.LinkSpace(r.Context(), c.OrgID, id, body.SpaceID, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, linked)
}

func (h *Handler) handleUnlinkSpace(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	spaceID := r.PathValue("spaceId")
	if !crypto.IsUUID(id) || !crypto.IsUUID(spaceID) {
		writeError(w, errBadRequest("invalid project id or space id"))
		return
	}
	if err := h.store.UnlinkSpace(r.Context(), c.OrgID, id, spaceID, c.UserID, c.IsAdmin); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleShareSpaceWithProject(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	spaceID := r.PathValue("spaceId")
	if !crypto.IsUUID(id) || !crypto.IsUUID(spaceID) {
		writeError(w, errBadRequest("invalid project id or space id"))
		return
	}
	linked, err := h.store.ShareSpaceWithProject(r.Context(), c.OrgID, id, spaceID, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, linked)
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

func (h *Handler) handleListLocalFolders(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	items, err := h.store.ListLocalFolders(r.Context(), c.OrgID, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"local_folders": items})
}

func (h *Handler) handleLinkLocalFolder(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid project id"))
		return
	}
	var body struct {
		RootID string `json:"root_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	linked, err := h.store.LinkLocalFolder(r.Context(), c.OrgID, id, body.RootID, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, linked)
}

func (h *Handler) handleUnlinkLocalFolder(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	rootID := r.PathValue("rootId")
	if !crypto.IsUUID(id) || !crypto.IsUUID(rootID) {
		writeError(w, errBadRequest("invalid project id or root id"))
		return
	}
	if err := h.store.UnlinkLocalFolder(r.Context(), c.OrgID, id, rootID, c.UserID, c.IsAdmin); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
