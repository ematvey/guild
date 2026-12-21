package libraries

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

// Handler exposes the Libraries REST, document streaming, search, and admin endpoints.
type Handler struct {
	svc          *Service
	requireUser  func(http.Handler) http.Handler
	requireAdmin func(http.Handler) http.Handler
}

// NewHandler creates a Libraries HTTP Handler.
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

// RegisterRoutes attaches all Libraries, Folders, Documents, Search, and Admin routes onto mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Libraries CRUD & Search
	mux.Handle("GET /api/v1/libraries", h.wrapUser(h.handleListLibraries))
	mux.Handle("POST /api/v1/libraries", h.wrapUser(h.handleCreateLibrary))
	mux.Handle("GET /api/v1/libraries/policy", h.wrapUser(h.handleGetPolicy))
	mux.Handle("POST /api/v1/libraries/search", h.wrapUser(h.handleSearch))
	mux.Handle("GET /api/v1/libraries/{id}", h.wrapUser(h.handleGetLibrary))
	mux.Handle("PATCH /api/v1/libraries/{id}", h.wrapUser(h.handleUpdateLibrary))
	mux.Handle("DELETE /api/v1/libraries/{id}", h.wrapUser(h.handleDeleteLibrary))

	// Folders CRUD & Tree Reorder
	mux.Handle("POST /api/v1/libraries/{id}/folders", h.wrapUser(h.handleCreateFolder))
	mux.Handle("PATCH /api/v1/libraries/{id}/folders/{folderId}", h.wrapUser(h.handleUpdateFolder))
	mux.Handle("DELETE /api/v1/libraries/{id}/folders/{folderId}", h.wrapUser(h.handleDeleteFolder))
	mux.Handle("POST /api/v1/libraries/{id}/reorder", h.wrapUser(h.handleReorderTreeItem))

	// Documents CRUD, Versioning & Content
	mux.Handle("POST /api/v1/libraries/{id}/documents", h.wrapUser(h.handleUploadDocument))
	mux.Handle("POST /api/v1/libraries/{id}/documents/markdown", h.wrapUser(h.handleCreateMarkdown))
	mux.Handle("POST /api/v1/libraries/{id}/assets", h.wrapUser(h.handleUploadAsset))
	mux.Handle("GET /api/v1/libraries/{id}/assets/{assetId}", h.wrapUser(h.handleGetAsset))
	mux.Handle("GET /api/v1/libraries/{id}/documents/{docId}", h.wrapUser(h.handleGetDocument))
	mux.Handle("PATCH /api/v1/libraries/{id}/documents/{docId}", h.wrapUser(h.handleUpdateDocument))
	mux.Handle("PUT /api/v1/libraries/{id}/documents/{docId}/content", h.wrapUser(h.handleSaveMarkdownContent))
	mux.Handle("PUT /api/v1/libraries/{id}/documents/{docId}/draft", h.wrapUser(h.handleSaveDocumentDraft))
	mux.Handle("DELETE /api/v1/libraries/{id}/documents/{docId}/draft", h.wrapUser(h.handleDiscardDocumentDraft))
	mux.Handle("POST /api/v1/libraries/{id}/documents/{docId}/replace", h.wrapUser(h.handleReplaceDocument))
	mux.Handle("POST /api/v1/libraries/{id}/documents/{docId}/versions/{versionId}/restore", h.wrapUser(h.handleRestoreVersion))
	mux.Handle("POST /api/v1/libraries/{id}/documents/{docId}/reindex", h.wrapUser(h.handleReindexDocument))
	mux.Handle("DELETE /api/v1/libraries/{id}/documents/{docId}", h.wrapUser(h.handleDeleteDocument))
	mux.Handle("GET /api/v1/libraries/{id}/documents/{docId}/markdown", h.wrapUser(h.handleGetDocumentMarkdown))
	mux.Handle("GET /api/v1/libraries/{id}/documents/{docId}/chunks", h.wrapUser(h.handleListDocumentChunks))
	mux.Handle("GET /api/v1/libraries/{id}/documents/{docId}/preview-token", h.wrapUser(h.handlePreviewToken))
	mux.HandleFunc("GET /api/v1/libraries/{id}/documents/{docId}/original", h.handleOriginalAuthOrToken)

	// Convenience direct-by-docId routes
	mux.Handle("GET /api/v1/library_documents/{docId}", h.wrapUser(h.handleGetDocumentByID))
	mux.Handle("GET /api/v1/library_documents/{docId}/markdown", h.wrapUser(h.handleGetDocumentMarkdownByID))
	mux.Handle("GET /api/v1/library_documents/{docId}/chunks", h.wrapUser(h.handleListDocumentChunksByID))
	mux.Handle("GET /api/v1/library_documents/{docId}/preview-token", h.wrapUser(h.handlePreviewTokenByID))
	mux.HandleFunc("GET /api/v1/library_documents/{docId}/original", h.handleOriginalByIDAuthOrToken)

	// Organization Admin endpoints
	mux.Handle("GET /api/v1/org/libraries", h.wrapAdmin(h.handleAdminListLibraries))
	mux.Handle("GET /api/v1/org/libraries/settings", h.wrapAdmin(h.handleAdminGetSettings))
	mux.Handle("PUT /api/v1/org/libraries/settings", h.wrapAdmin(h.handleAdminPutSettings))
	mux.Handle("POST /api/v1/org/libraries/reindex", h.wrapAdmin(h.handleAdminReindex))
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

// --- Libraries Handlers ---

func (h *Handler) handleListLibraries(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	rows, err := h.svc.ListVisible(r.Context(), v)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": rows})
}

func (h *Handler) handleGetPolicy(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	canCreate, policy, err := h.svc.CanCreateLibrary(r.Context(), v.OrgID, v.IsAdmin())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, LibraryPolicy{
		CanCreate:      canCreate,
		CreationPolicy: policy,
	})
}

func (h *Handler) handleCreateLibrary(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body struct {
		Name        string     `json:"name"`
		Description string     `json:"description"`
		Visibility  Visibility `json:"visibility"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	lib, err := h.svc.CreateLibrary(r.Context(), v, body.Name, body.Description, body.Visibility)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, lib)
}

func (h *Handler) handleGetLibrary(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	detail, err := h.svc.GetDetail(r.Context(), v, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleUpdateLibrary(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body UpdateLibraryInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	lib, err := h.svc.UpdateLibrary(r.Context(), v, r.PathValue("id"), body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lib)
}

func (h *Handler) handleDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.DeleteLibrary(r.Context(), v, r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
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
	detail, err := h.svc.GetDocumentDetail(r.Context(), v, r.PathValue("id"), r.PathValue("docId"))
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
	detail, err := h.svc.GetDocumentDetailByID(r.Context(), v, r.PathValue("docId"))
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
	rc, contentType, filename, size, err := h.svc.OpenAsset(r.Context(), v, r.PathValue("id"), r.PathValue("assetId"))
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
	if err := h.svc.DeleteDocument(r.Context(), v, r.PathValue("id"), r.PathValue("docId")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (h *Handler) handlePreviewToken(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	tok, err := h.svc.PreviewToken(r.Context(), v, r.PathValue("id"), r.PathValue("docId"))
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
	tok, err := h.svc.PreviewToken(r.Context(), v, "", r.PathValue("docId"))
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

func (h *Handler) serveOriginalAuthenticated(w http.ResponseWriter, r *http.Request, libraryID string) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	docID := r.PathValue("docId")
	verNum, _ := strconv.Atoi(r.URL.Query().Get("version"))
	rc, filename, ct, size, err := h.svc.OpenOriginal(r.Context(), v, libraryID, docID, verNum)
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

func (h *Handler) serveDocumentMarkdown(w http.ResponseWriter, r *http.Request, libraryID, docID string) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if libraryID != "" {
		if _, err := h.svc.GetDocumentDetail(r.Context(), v, libraryID, docID); err != nil {
			writeError(w, err)
			return
		}
	}
	startChunk, _ := strconv.Atoi(r.URL.Query().Get("start_chunk"))
	endChunk, _ := strconv.Atoi(r.URL.Query().Get("end_chunk"))
	maxChars, _ := strconv.Atoi(r.URL.Query().Get("max_chars"))
	if maxChars <= 0 {
		maxChars = 200000
	}
	res, err := h.svc.ReadDocumentMarkdown(r.Context(), v.OrgID, v.UserID, v.IsAdmin(), docID, startChunk, endChunk, maxChars)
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

func (h *Handler) serveDocumentChunks(w http.ResponseWriter, r *http.Request, libraryID, docID string) {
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
	page, err := h.svc.ListDocumentChunks(r.Context(), v, libraryID, docID, offset, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// --- Admin Handlers ---

func (h *Handler) handleAdminListLibraries(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	rows, err := h.svc.ListAllOrg(r.Context(), v)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": rows})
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
