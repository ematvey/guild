package releases

import (
	"encoding/json"
	"net/http"
	"strings"

	"guild.dev/server/internal/crypto"
)

// APIError is a structured HTTP error for releases routes.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errNotFound(msg string) *APIError   { return &APIError{http.StatusNotFound, "not_found", msg} }
func errInternal(msg string) *APIError   { return &APIError{http.StatusInternalServerError, "internal", msg} }

// Handler exposes desktop release listings, download redirects, and the Tauri updater manifest.
type Handler struct {
	svc         *Service
	requireUser func(http.Handler) http.Handler
}

// NewHandler creates a releases Handler.
func NewHandler(svc *Service, requireUser func(http.Handler) http.Handler) *Handler {
	return &Handler{
		svc:         svc,
		requireUser: requireUser,
	}
}

// RegisterRoutes attaches /api/v1/releases* and /api/v1/updates/latest.json routes.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/releases", h.requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("GET /api/v1/releases/{id}/download-url", h.requireUser(http.HandlerFunc(h.handleDownloadURL)))
	mux.Handle("GET /api/v1/releases/{id}/download", h.requireUser(http.HandlerFunc(h.handleDownloadRedirect)))
	mux.HandleFunc("GET /api/v1/updates/latest.json", h.handleUpdaterManifest)
}

func (h *Handler) channelFor(r *http.Request) (string, error) {
	ch := strings.TrimSpace(r.URL.Query().Get("channel"))
	if ch == "" {
		return h.svc.Channel(), nil
	}
	if ch != "stable" && ch != "develop" {
		return "", errBadRequest("invalid release channel")
	}
	return ch, nil
}

func (h *Handler) findArtifact(r *http.Request) (*Artifact, error) {
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		return nil, errBadRequest("invalid release id")
	}
	ch, err := h.channelFor(r)
	if err != nil {
		return nil, err
	}
	rows, err := h.svc.List(r.Context(), ch)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i], nil
		}
	}
	return nil, errNotFound("no such release for this deployment")
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	ch, err := h.channelFor(r)
	if err != nil {
		writeError(w, err)
		return
	}
	rows, err := h.svc.List(r.Context(), ch)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"releases": rows})
}

func (h *Handler) handleDownloadURL(w http.ResponseWriter, r *http.Request) {
	art, err := h.findArtifact(r)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": art.DownloadURL})
}

func (h *Handler) handleDownloadRedirect(w http.ResponseWriter, r *http.Request) {
	art, err := h.findArtifact(r)
	if err != nil {
		writeError(w, err)
		return
	}
	http.Redirect(w, r, art.DownloadURL, http.StatusFound)
}

func (h *Handler) handleUpdaterManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ch, err := h.channelFor(r)
	if err != nil {
		writeError(w, err)
		return
	}
	manifest, err := h.svc.Manifest(r.Context(), ch)
	if err != nil {
		writeError(w, err)
		return
	}
	if manifest == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, manifest)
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
