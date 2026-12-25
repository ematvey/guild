package spaces

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"guild.dev/server/pkg/auth"
)

const (
	maxJSONBodyBytes   = 4 << 20   // 4 MiB for JSON payloads (including inline Markdown saves)
	maxUploadReadLimit = 513 << 20 // Hard transport ceiling slightly above max configurable 512 MiB
)

// Handler exposes the Spaces REST, document streaming, search, and admin endpoints.
type Handler struct {
	svc          *Service
	requireUser  func(http.Handler) http.Handler
	requireAdmin func(http.Handler) http.Handler
}

// NewHandler creates a Spaces HTTP Handler.
// requireUser and requireAdmin may be nil in unit tests that inject auth.User directly into context.
func NewHandler(
	svc *Service,
	requireUser func(http.Handler) http.Handler,
	requireAdmin func(http.Handler) http.Handler,
) *Handler {
	return &Handler{
		svc:          svc,
		requireUser:  requireUser,
		requireAdmin: requireAdmin,
	}
}

func (h *Handler) wrapUser(fn http.HandlerFunc) http.Handler {
	if h.requireUser == nil {
		return fn
	}
	return h.requireUser(fn)
}

func (h *Handler) wrapAdmin(fn http.HandlerFunc) http.Handler {
	if h.requireAdmin != nil {
		return h.requireAdmin(fn)
	}
	return h.wrapUser(fn)
}

// RegisterRoutes attaches all Spaces, Folders, Documents, Search, and Admin routes onto mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Spaces CRUD & Search
	mux.Handle("GET /api/v1/spaces", h.wrapUser(h.handleListSpaces))
	mux.Handle("POST /api/v1/spaces", h.wrapUser(h.handleCreateSpace))
	mux.Handle("GET /api/v1/spaces/policy", h.wrapUser(h.handleGetPolicy))
	mux.Handle("POST /api/v1/spaces/search", h.wrapUser(h.handleSearch))
	mux.Handle("GET /api/v1/spaces/{id}", h.wrapUser(h.handleGetSpace))
	mux.Handle("PATCH /api/v1/spaces/{id}", h.wrapUser(h.handleUpdateSpace))
	mux.Handle("DELETE /api/v1/spaces/{id}", h.wrapUser(h.handleDeleteSpace))
	mux.Handle("POST /api/v1/spaces/{id}/restore", h.wrapUser(h.handleRestoreSpace))

	// Folders CRUD & Tree Reorder
	mux.Handle("POST /api/v1/spaces/{id}/folders", h.wrapUser(h.handleCreateFolder))
	mux.Handle("PATCH /api/v1/spaces/{id}/folders/{folderId}", h.wrapUser(h.handleUpdateFolder))
	mux.Handle("DELETE /api/v1/spaces/{id}/folders/{folderId}", h.wrapUser(h.handleDeleteFolder))
	mux.Handle("POST /api/v1/spaces/{id}/reorder", h.wrapUser(h.handleReorderTreeItem))

	// Documents CRUD, Versioning & Content
	mux.Handle("POST /api/v1/spaces/{id}/documents", h.wrapUser(h.handleUploadDocument))
	mux.Handle("POST /api/v1/spaces/{id}/documents/markdown", h.wrapUser(h.handleCreateMarkdown))
	mux.Handle("POST /api/v1/spaces/{id}/assets", h.wrapUser(h.handleUploadAsset))
	mux.Handle("GET /api/v1/spaces/documents/{docId}", h.wrapUser(h.handleGetDocumentByID))
	// Six-segment GET dispatcher avoids Go ServeMux pattern conflicts between
	// /api/v1/spaces/documents/{docId}/{action} and /api/v1/spaces/{id}/{documents|assets}/{itemId}.
	mux.HandleFunc("GET /api/v1/spaces/{seg1}/{seg2}/{seg3}", h.handleSpacesSixSegGET)
	mux.Handle("PATCH /api/v1/spaces/{id}/documents/{docId}", h.wrapUser(h.handleUpdateDocument))
	mux.Handle("PUT /api/v1/spaces/{id}/documents/{docId}/content", h.wrapUser(h.handleSaveMarkdownContent))
	mux.Handle("PUT /api/v1/spaces/{id}/documents/{docId}/markdown", h.wrapUser(h.handleSaveMarkdownContent))
	mux.Handle("PUT /api/v1/spaces/{id}/documents/{docId}/draft", h.wrapUser(h.handleSaveDocumentDraft))
	mux.Handle("DELETE /api/v1/spaces/{id}/documents/{docId}/draft", h.wrapUser(h.handleDiscardDocumentDraft))
	mux.Handle("POST /api/v1/spaces/{id}/documents/{docId}/replace", h.wrapUser(h.handleReplaceDocument))
	mux.Handle("GET /api/v1/spaces/{id}/documents/{docId}/versions", h.wrapUser(h.handleListDocumentVersions))
	mux.Handle("POST /api/v1/spaces/{id}/documents/{docId}/versions/{versionId}/restore", h.wrapUser(h.handleRestoreVersion))
	mux.Handle("POST /api/v1/spaces/{id}/documents/{docId}/reindex", h.wrapUser(h.handleReindexDocument))
	mux.Handle("DELETE /api/v1/spaces/{id}/documents/{docId}", h.wrapUser(h.handleDeleteDocument))
	mux.Handle("POST /api/v1/spaces/{id}/documents/{docId}/restore", h.wrapUser(h.handleRestoreDocument))
	mux.Handle("GET /api/v1/spaces/{id}/documents/{docId}/markdown", h.wrapUser(h.handleGetDocumentMarkdown))
	mux.Handle("GET /api/v1/spaces/{id}/documents/{docId}/chunks", h.wrapUser(h.handleListDocumentChunks))
	mux.Handle("GET /api/v1/spaces/{id}/documents/{docId}/preview-token", h.wrapUser(h.handlePreviewToken))
	mux.HandleFunc("GET /api/v1/spaces/{id}/documents/{docId}/original", h.handleOriginalAuthOrToken)

	// Convenience direct-by-docId routes
	mux.Handle("GET /api/v1/space_documents/{docId}", h.wrapUser(h.handleGetDocumentByID))
	mux.Handle("GET /api/v1/space_documents/{docId}/markdown", h.wrapUser(h.handleGetDocumentMarkdownByID))
	mux.Handle("GET /api/v1/space_documents/{docId}/chunks", h.wrapUser(h.handleListDocumentChunksByID))
	mux.Handle("GET /api/v1/space_documents/{docId}/preview-token", h.wrapUser(h.handlePreviewTokenByID))
	mux.HandleFunc("GET /api/v1/space_documents/{docId}/original", h.handleOriginalByIDAuthOrToken)

	// Organization Admin endpoints
	mux.Handle("GET /api/v1/org/spaces", h.wrapAdmin(h.handleAdminListSpaces))
	mux.Handle("GET /api/v1/org/spaces/settings", h.wrapAdmin(h.handleAdminGetSettings))
	mux.Handle("PUT /api/v1/org/spaces/settings", h.wrapAdmin(h.handleAdminPutSettings))
	mux.Handle("POST /api/v1/org/spaces/reindex", h.wrapAdmin(h.handleAdminReindex))
}

func (h *Handler) handleSpacesSixSegGET(w http.ResponseWriter, r *http.Request) {
	seg1 := r.PathValue("seg1")
	seg2 := r.PathValue("seg2")
	seg3 := r.PathValue("seg3")

	if seg1 == "documents" {
		r.SetPathValue("docId", seg2)
		switch seg3 {
		case "markdown":
			h.wrapUser(h.handleGetDocumentMarkdownByID).ServeHTTP(w, r)
		case "chunks":
			h.wrapUser(h.handleListDocumentChunksByID).ServeHTTP(w, r)
		case "preview-token":
			h.wrapUser(h.handlePreviewTokenByID).ServeHTTP(w, r)
		case "original":
			h.handleOriginalByIDAuthOrToken(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}

	switch seg2 {
	case "documents":
		r.SetPathValue("id", seg1)
		r.SetPathValue("docId", seg3)
		h.wrapUser(h.handleGetDocument).ServeHTTP(w, r)
	case "assets":
		r.SetPathValue("id", seg1)
		r.SetPathValue("assetId", seg3)
		h.wrapUser(h.handleGetAsset).ServeHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func viewerFromRequest(r *http.Request) (Viewer, bool) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		return Viewer{}, false
	}
	return Viewer{
		OrgID:  u.OrgID,
		UserID: u.ID,
		Email:  u.Email,
		Role:   u.Role,
	}, true
}

func parseBoolQuery(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return v == "true" || v == "1"
}

// --- Spaces Handlers ---

func (h *Handler) handleListSpaces(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	rows, err := h.svc.ListSpaces(r.Context(), v, parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": rows})
}

func (h *Handler) handleGetPolicy(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	canCreate, policy, err := h.svc.CanCreateSpace(r.Context(), v.OrgID, v.IsAdmin())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, SpacePolicy{
		CanCreate:      canCreate,
		CreationPolicy: policy,
	})
}

func (h *Handler) handleCreateSpace(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body struct {
		Name          string     `json:"name"`
		Description   string     `json:"description"`
		Visibility    Visibility `json:"visibility"`
		AgentWritable bool       `json:"agent_writable"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	space, err := h.svc.CreateSpace(r.Context(), v, body.Name, body.Description, body.Visibility, body.AgentWritable)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, space)
}

func (h *Handler) handleGetSpace(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	detail, err := h.svc.GetDetail(r.Context(), v, r.PathValue("id"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleUpdateSpace(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body UpdateSpaceInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	space, err := h.svc.UpdateSpace(r.Context(), v, r.PathValue("id"), body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, space)
}

func (h *Handler) handleDeleteSpace(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	permanent := parseBoolQuery(r, "permanent")
	if err := h.svc.DeleteSpace(r.Context(), v, r.PathValue("id"), permanent); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "permanent": permanent})
}

func (h *Handler) handleRestoreSpace(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	space, err := h.svc.RestoreSpace(r.Context(), v, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, space)
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var req SearchRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	res, err := h.svc.Search(r.Context(), v, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Folder Handlers ---

func (h *Handler) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body struct {
		Name     string  `json:"name"`
		ParentID *string `json:"parent_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	folder, err := h.svc.CreateFolder(r.Context(), v, r.PathValue("id"), body.ParentID, body.Name)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, folder)
}

func (h *Handler) handleUpdateFolder(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body struct {
		Name     *string        `json:"name"`
		ParentID nullableString `json:"parent_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	folder, err := h.svc.UpdateFolder(
		r.Context(), v,
		r.PathValue("id"), r.PathValue("folderId"),
		body.Name, body.ParentID.Value, body.ParentID.Set,
	)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, folder)
}

func (h *Handler) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.DeleteFolder(r.Context(), v, r.PathValue("id"), r.PathValue("folderId")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// --- Document Handlers ---

func (h *Handler) handleUploadDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	in, err := parseUploadRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	doc, err := h.svc.UploadDocument(r.Context(), v, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, doc)
}

func (h *Handler) handleCreateMarkdown(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var in CreateMarkdownInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	doc, err := h.svc.CreateMarkdownDocument(r.Context(), v, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, doc)
}

func (h *Handler) handleGetDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	detail, err := h.svc.GetDocumentDetail(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleGetDocumentByID(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	detail, err := h.svc.GetDocumentDetailByID(r.Context(), v, r.PathValue("docId"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleUpdateDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body struct {
		Title    *string        `json:"title"`
		FolderID nullableString `json:"folder_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	doc, err := h.svc.UpdateDocumentMeta(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), UpdateDocumentMetaInput{
		Title:     body.Title,
		FolderID:  body.FolderID.Value,
		SetFolder: body.FolderID.Set,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleSaveMarkdownContent(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body SaveMarkdownInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	doc, err := h.svc.SaveMarkdownContent(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleUploadAsset(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	docID, filename, contentType, data, err := parseAssetUploadRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	asset, err := h.svc.UploadAsset(r.Context(), v, r.PathValue("id"), docID, filename, contentType, data)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, asset)
}

func (h *Handler) handleGetAsset(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	rc, contentType, filename, size, err := h.svc.OpenAsset(r.Context(), v, r.PathValue("id"), r.PathValue("assetId"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	defer rc.Close()

	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", ContentDisposition(filename, "inline"))
	if strings.EqualFold(strings.TrimSpace(strings.Split(contentType, ";")[0]), "image/svg+xml") {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (h *Handler) handleSaveDocumentDraft(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var in SaveDraftInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	draft, err := h.svc.SaveDocumentDraft(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, draft)
}

func (h *Handler) handleDiscardDocumentDraft(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.DiscardDocumentDraft(r.Context(), v, r.PathValue("id"), r.PathValue("docId")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"discarded": true})
}

func (h *Handler) handleReorderTreeItem(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var in ReorderTreeItemInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	if err := h.svc.ReorderTreeItem(r.Context(), v, r.PathValue("id"), in); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reordered": true})
}

func (h *Handler) handleReplaceDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	in, err := parseUploadRequest(r)
	if err != nil {
		writeError(w, err)
		return
	}
	doc, err := h.svc.ReplaceDocument(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), in.Filename, in.ContentType, in.Data, in.Note)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleListDocumentVersions(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	versions, err := h.svc.ListDocumentVersions(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": versions})
}

func (h *Handler) handleRestoreVersion(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	doc, err := h.svc.RestoreVersion(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), r.PathValue("versionId"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleReindexDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.ReindexDocument(r.Context(), v, r.PathValue("id"), r.PathValue("docId")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": true})
}

func (h *Handler) handleDeleteDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	permanent := parseBoolQuery(r, "permanent")
	if err := h.svc.DeleteDocument(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), permanent); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "permanent": permanent})
}

func (h *Handler) handleRestoreDocument(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	doc, err := h.svc.RestoreDocument(r.Context(), v, r.PathValue("id"), r.PathValue("docId"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handlePreviewToken(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	tok, err := h.svc.PreviewToken(r.Context(), v, r.PathValue("id"), r.PathValue("docId"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

func (h *Handler) handlePreviewTokenByID(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	tok, err := h.svc.PreviewToken(r.Context(), v, "", r.PathValue("docId"), parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

func (h *Handler) handleOriginalAuthOrToken(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("token") != "" {
		h.serveOriginalWithToken(w, r)
		return
	}
	h.wrapUser(func(w http.ResponseWriter, r *http.Request) {
		h.serveOriginalAuthenticated(w, r, r.PathValue("id"))
	}).ServeHTTP(w, r)
}

func (h *Handler) handleOriginalByIDAuthOrToken(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("token") != "" {
		h.serveOriginalWithToken(w, r)
		return
	}
	h.wrapUser(func(w http.ResponseWriter, r *http.Request) {
		h.serveOriginalAuthenticated(w, r, "")
	}).ServeHTTP(w, r)
}

func (h *Handler) serveOriginalWithToken(w http.ResponseWriter, r *http.Request) {
	docID := r.PathValue("docId")
	token := r.URL.Query().Get("token")
	verNum, _ := strconv.Atoi(r.URL.Query().Get("version"))
	rc, filename, ct, size, err := h.svc.OpenOriginalByPreviewToken(r.Context(), docID, token, verNum)
	if err != nil {
		writeError(w, err)
		return
	}
	defer rc.Close()
	streamOriginalResponse(w, rc, filename, ct, size, r.URL.Query().Get("inline") == "1")
}

func (h *Handler) serveOriginalAuthenticated(w http.ResponseWriter, r *http.Request, spaceID string) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	docID := r.PathValue("docId")
	verNum, _ := strconv.Atoi(r.URL.Query().Get("version"))
	rc, filename, ct, size, err := h.svc.OpenOriginal(r.Context(), v, spaceID, docID, verNum, parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	defer rc.Close()
	streamOriginalResponse(w, rc, filename, ct, size, r.URL.Query().Get("inline") == "1")
}

func streamOriginalResponse(w http.ResponseWriter, rc io.Reader, filename, contentType string, size int64, wantInline bool) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	mode := "attachment"
	if wantInline && IsSafeInlineContentType(contentType) {
		mode = "inline"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", ContentDisposition(filename, mode))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (h *Handler) handleGetDocumentMarkdown(w http.ResponseWriter, r *http.Request) {
	h.serveDocumentMarkdown(w, r, r.PathValue("id"), r.PathValue("docId"))
}

func (h *Handler) handleGetDocumentMarkdownByID(w http.ResponseWriter, r *http.Request) {
	h.serveDocumentMarkdown(w, r, "", r.PathValue("docId"))
}

func (h *Handler) serveDocumentMarkdown(w http.ResponseWriter, r *http.Request, spaceID, docID string) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	incDel := parseBoolQuery(r, "include_deleted")
	if spaceID != "" {
		if _, err := h.svc.GetDocumentDetail(r.Context(), v, spaceID, docID, incDel); err != nil {
			writeError(w, err)
			return
		}
	}
	var startChunk, endChunk *int
	if raw := strings.TrimSpace(r.URL.Query().Get("start_chunk")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeError(w, errBadRequest("invalid start_chunk"))
			return
		}
		startChunk = &v
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("end_chunk")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeError(w, errBadRequest("invalid end_chunk"))
			return
		}
		endChunk = &v
	}
	maxChars, _ := strconv.Atoi(r.URL.Query().Get("max_chars"))
	if maxChars <= 0 {
		maxChars = 200000
	}
	versionNum := 0
	if rawVer := strings.TrimSpace(r.URL.Query().Get("version")); rawVer != "" {
		vNum, err := strconv.Atoi(rawVer)
		if err != nil || vNum <= 0 {
			writeError(w, errBadRequest("invalid version"))
			return
		}
		versionNum = vNum
	}
	res, err := h.svc.ReadDocumentMarkdownVersion(r.Context(), v.OrgID, v.UserID, v.IsAdmin(), docID, versionNum, startChunk, endChunk, maxChars, incDel)
	if err != nil {
		writeError(w, err)
		return
	}
	if r.URL.Query().Get("format") == "json" || strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, res)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(res.Content))
}

func (h *Handler) handleListDocumentChunks(w http.ResponseWriter, r *http.Request) {
	h.serveDocumentChunks(w, r, r.PathValue("id"), r.PathValue("docId"))
}

func (h *Handler) handleListDocumentChunksByID(w http.ResponseWriter, r *http.Request) {
	h.serveDocumentChunks(w, r, "", r.PathValue("docId"))
}

func (h *Handler) serveDocumentChunks(w http.ResponseWriter, r *http.Request, spaceID, docID string) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	q := r.URL.Query()
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeError(w, errBadRequest("offset must be a non-negative integer"))
			return
		}
		offset = parsed
	}
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, errBadRequest("limit must be a positive integer"))
			return
		}
		if parsed > 100 {
			parsed = 100
		}
		limit = parsed
	}
	page, err := h.svc.ListDocumentChunks(r.Context(), v, spaceID, docID, offset, limit, parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// --- Admin Handlers ---

func (h *Handler) handleAdminListSpaces(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	rows, err := h.svc.ListAllOrg(r.Context(), v, parseBoolQuery(r, "include_deleted"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spaces": rows})
}

func (h *Handler) handleAdminGetSettings(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if !v.IsAdmin() {
		writeError(w, errForbidden("admin access required"))
		return
	}
	st, err := h.svc.GetOrgSettings(r.Context(), v)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleAdminPutSettings(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var in UpdateOrgSettingsInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	st, err := h.svc.UpdateOrgSettings(r.Context(), v, in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleAdminReindex(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	queued, err := h.svc.ReindexOrg(r.Context(), v)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": queued})
}

// --- Request & Response Helpers ---

type nullableString struct {
	Set   bool
	Value *string
}

func (n *nullableString) UnmarshalJSON(data []byte) error {
	n.Set = true
	if string(data) == "null" {
		n.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if strings.TrimSpace(s) == "" {
		n.Value = nil
		return nil
	}
	n.Value = &s
	return nil
}

func parseUploadRequest(r *http.Request) (UploadDocumentInput, error) {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			return UploadDocumentInput{}, errBadRequest("invalid multipart upload: " + err.Error())
		}
		var in UploadDocumentInput
		var gotFile bool
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return UploadDocumentInput{}, errBadRequest("failed to read multipart upload: " + err.Error())
			}
			name := part.FormName()
			if name == "file" {
				data, err := io.ReadAll(io.LimitReader(part, maxUploadReadLimit))
				_ = part.Close()
				if err != nil {
					return UploadDocumentInput{}, errBadRequest("failed to read uploaded file")
				}
				in.Data = data
				if in.Filename == "" {
					in.Filename = part.FileName()
				}
				if in.ContentType == "" {
					in.ContentType = part.Header.Get("Content-Type")
				}
				gotFile = true
				continue
			}
			valBytes, err := io.ReadAll(io.LimitReader(part, 64<<10))
			_ = part.Close()
			if err != nil {
				return UploadDocumentInput{}, errBadRequest("failed to read form field")
			}
			val := strings.TrimSpace(string(valBytes))
			switch name {
			case "folder_id":
				if val != "" {
					in.FolderID = &val
				}
			case "relative_path":
				in.RelativePath = val
			case "filename":
				if val != "" {
					in.Filename = val
				}
			case "title":
				in.Title = val
			case "content_type":
				if val != "" {
					in.ContentType = val
				}
			case "on_conflict":
				in.OnConflict = val
			case "note":
				in.Note = val
			}
		}
		if !gotFile {
			return UploadDocumentInput{}, errBadRequest("missing 'file' part in multipart upload")
		}
		return in, nil
	}

	// Raw binary upload with query parameters (matching Guild attachment upload ergonomics).
	q := r.URL.Query()
	data, err := io.ReadAll(io.LimitReader(r.Body, maxUploadReadLimit))
	if err != nil {
		return UploadDocumentInput{}, errBadRequest("failed to read upload body")
	}
	var folderID *string
	if f := strings.TrimSpace(q.Get("folder_id")); f != "" {
		folderID = &f
	}
	contentType := q.Get("content_type")
	if contentType == "" {
		contentType = r.Header.Get("Content-Type")
	}
	return UploadDocumentInput{
		FolderID:     folderID,
		RelativePath: q.Get("relative_path"),
		Filename:     q.Get("filename"),
		Title:        q.Get("title"),
		ContentType:  contentType,
		Data:         data,
		OnConflict:   q.Get("on_conflict"),
		Note:         q.Get("note"),
	}, nil
}

func parseAssetUploadRequest(r *http.Request) (docID, filename, contentType string, data []byte, err error) {
	maxRead := MaxAssetSizeBytes + 1
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		mr, merr := r.MultipartReader()
		if merr != nil {
			return "", "", "", nil, errBadRequest("invalid multipart upload: " + merr.Error())
		}
		var gotFile bool
		for {
			part, perr := mr.NextPart()
			if errors.Is(perr, io.EOF) {
				break
			}
			if perr != nil {
				return "", "", "", nil, errBadRequest("failed to read multipart upload: " + perr.Error())
			}
			name := part.FormName()
			if name == "file" {
				b, rerr := io.ReadAll(io.LimitReader(part, maxRead))
				_ = part.Close()
				if rerr != nil {
					return "", "", "", nil, errBadRequest("failed to read uploaded asset")
				}
				data = b
				if filename == "" {
					filename = part.FileName()
				}
				if contentType == "" {
					contentType = part.Header.Get("Content-Type")
				}
				gotFile = true
				continue
			}
			valBytes, rerr := io.ReadAll(io.LimitReader(part, 64<<10))
			_ = part.Close()
			if rerr != nil {
				return "", "", "", nil, errBadRequest("failed to read form field")
			}
			val := strings.TrimSpace(string(valBytes))
			switch name {
			case "document_id":
				docID = val
			case "filename":
				if val != "" {
					filename = val
				}
			case "content_type":
				if val != "" {
					contentType = val
				}
			}
		}
		if !gotFile {
			return "", "", "", nil, errBadRequest("missing 'file' part in multipart upload")
		}
		return docID, filename, contentType, data, nil
	}

	q := r.URL.Query()
	b, rerr := io.ReadAll(io.LimitReader(r.Body, maxRead))
	if rerr != nil {
		return "", "", "", nil, errBadRequest("failed to read asset upload body")
	}
	contentType = q.Get("content_type")
	if contentType == "" {
		contentType = r.Header.Get("Content-Type")
	}
	return strings.TrimSpace(q.Get("document_id")), q.Get("filename"), contentType, b, nil
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errBadRequest("request body required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes+1))
	if err != nil {
		return errBadRequest("failed to read request body")
	}
	if len(raw) > maxJSONBodyBytes {
		return errPayloadTooLarge("request body too large")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errBadRequest("empty JSON body")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errBadRequest("invalid JSON body: " + err.Error())
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		errObj := map[string]any{
			"code":    apiErr.Code,
			"message": apiErr.Message,
		}
		for k, v := range apiErr.Details {
			errObj[k] = v
		}
		writeJSON(w, apiErr.Status, map[string]any{"error": errObj})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": map[string]string{
			"code":    "internal",
			"message": "internal server error",
		},
	})
}
