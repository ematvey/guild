package apps

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"guild.dev/server/pkg/auth"
)

// Handler exposes the Apps REST and sandboxed iframe page endpoints.
type Handler struct {
	svc *Service
}

// NewHandler creates an Apps HTTP Handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterRoutes attaches Apps CRUD, page serving, data-function call, and grant routes to mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /api/v1/apps", requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("GET /api/v1/apps/{id}", requireUser(http.HandlerFunc(h.handleGet)))
	mux.Handle("GET /api/v1/apps/{id}/team-access", requireUser(http.HandlerFunc(h.handleTeamAccess)))
	mux.Handle("GET /api/v1/apps/{id}/page_link", requireUser(http.HandlerFunc(h.handlePageLink)))
	mux.HandleFunc("GET /api/v1/apps/{id}/page", h.handlePage)
	mux.Handle("POST /api/v1/apps/{id}/functions/{name}", requireUser(http.HandlerFunc(h.handleCallFunction)))
	mux.Handle("DELETE /api/v1/apps/{id}/grants", requireUser(http.HandlerFunc(h.handleClearGrants)))
	mux.Handle("DELETE /api/v1/apps/{id}", requireUser(http.HandlerFunc(h.handleDelete)))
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

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, http.StatusOK, map[string]any{"apps": rows})
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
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

func (h *Handler) handleTeamAccess(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	sims, err := h.svc.SimulateTeamAccess(r.Context(), v, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": sims})
}

func (h *Handler) handlePageLink(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	link, err := h.svc.PageLink(r.Context(), v, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, link)
}

func (h *Handler) handlePage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	vStr := r.URL.Query().Get("v")
	sig := r.URL.Query().Get("sig")
	version, err := strconv.Atoi(vStr)
	if err != nil || version < 1 || sig == "" {
		writeError(w, errBadRequest("bad app link"))
		return
	}
	html, err := h.svc.VerifyAndLoadPage(r.Context(), id, version, sig)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, max-age=600")
	w.Header().Set("Content-Security-Policy", AppCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

func (h *Handler) handleCallFunction(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	var body struct {
		Params    map[string]any `json:"params"`
		Confirmed bool           `json:"confirmed"`
		Remember  bool           `json:"remember"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeError(w, errBadRequest("failed to read request body"))
			return
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeError(w, errBadRequest("invalid JSON body"))
				return
			}
		}
	}
	res, err := h.svc.CallFunction(
		r.Context(),
		v,
		r.PathValue("id"),
		r.PathValue("name"),
		body.Params,
		body.Confirmed,
		body.Remember,
	)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleClearGrants(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	if err := h.svc.ClearGrants(r.Context(), v, r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": true})
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	v, ok := viewerFromRequest(r)
	if !ok {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	isWork := r.Header.Get("X-Guild-Client-Surface") == "guild"
	if err := h.svc.Delete(r.Context(), v, r.PathValue("id"), isWork); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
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
