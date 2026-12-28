package access

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"guild.dev/server/pkg/crypto"
)

// Caller extracts the authenticated user identity from context.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

// Handler exposes /api/v1/access/* routes for sharing Apps, Agents, and Spaces.
type Handler struct {
	store       *Store
	requireUser func(http.Handler) http.Handler
	caller      CallerLookup
}

// NewHandler creates an access Handler.
func NewHandler(store *Store, requireUser func(http.Handler) http.Handler, caller CallerLookup) *Handler {
	return &Handler{
		store:       store,
		requireUser: requireUser,
		caller:      caller,
	}
}

// RegisterRoutes attaches access sharing and subject directory endpoints.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/access/subjects", h.requireUser(http.HandlerFunc(h.handleSubjects)))
	mux.Handle("GET /api/v1/access/people", h.requireUser(http.HandlerFunc(h.handlePeople)))
	mux.Handle("GET /api/v1/access/teams", h.requireUser(http.HandlerFunc(h.handleTeams)))
	mux.Handle("GET /api/v1/access/{kind}/{id}", h.requireUser(http.HandlerFunc(h.handleGetAccess)))
	mux.Handle("PUT /api/v1/access/{kind}/{id}", h.requireUser(http.HandlerFunc(h.handlePutAccess)))
}

func (h *Handler) handleGetAccess(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	kind, err := ParseKind(r.PathValue("kind"))
	if err != nil {
		writeError(w, err)
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	lv, err := h.store.Level(r.Context(), c.OrgID, kind, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	if lv == "" {
		writeError(w, errNotFound(fmt.Sprintf("no such %s", kind)))
		return
	}
	entries, err := h.store.Entries(r.Context(), c.OrgID, kind, id)
	if err != nil {
		writeError(w, err)
		return
	}
	canManage, err := h.store.CanManage(r.Context(), c.OrgID, kind, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":  entries,
		"can_edit": canManage,
	})
}

func (h *Handler) handlePutAccess(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	kind, err := ParseKind(r.PathValue("kind"))
	if err != nil {
		writeError(w, err)
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	lv, err := h.store.Level(r.Context(), c.OrgID, kind, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	if lv == "" {
		writeError(w, errNotFound(fmt.Sprintf("no such %s", kind)))
		return
	}
	canManage, err := h.store.CanManage(r.Context(), c.OrgID, kind, id, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	if !canManage {
		if kind == KindSpace {
			writeError(w, errForbidden("only the owner or an organization admin can change space sharing"))
		} else if kind == KindProject {
			writeError(w, errForbidden("only the owner or an organization admin can change project sharing"))
		} else if kind == KindChannel {
			writeError(w, errForbidden("only the owner or an organization admin can change channel sharing"))
		} else {
			writeError(w, errForbidden("you do not have permission to edit access"))
		}
		return
	}

	var body struct {
		Entries []Input `json:"entries"`
	}
	if r.Body == nil {
		writeError(w, errBadRequest("expected JSON body"))
		return
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	if body.Entries == nil {
		writeError(w, errBadRequest("entries must be an array"))
		return
	}
	if err := h.store.Replace(r.Context(), c.OrgID, kind, id, body.Entries); err != nil {
		writeError(w, err)
		return
	}
	entries, err := h.store.Entries(r.Context(), c.OrgID, kind, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":  entries,
		"can_edit": true,
	})
}

func (h *Handler) handleSubjects(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	people, err := h.store.People(r.Context(), c.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list people"))
		return
	}
	teams, err := h.store.Teams(r.Context(), c.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list teams"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"people": people,
		"teams":  teams,
	})
}

func (h *Handler) handlePeople(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	people, err := h.store.People(r.Context(), c.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list people"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"people": people})
}

func (h *Handler) handleTeams(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	teams, err := h.store.Teams(r.Context(), c.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list teams"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": teams})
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
