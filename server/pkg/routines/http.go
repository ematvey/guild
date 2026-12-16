package routines

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
)

// Caller identifies the authenticated Member making a routines request.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

type RoutineOrchestrator interface {
	SyncRoutine(context.Context, Routine) error
	RunRoutineNow(context.Context, string, string) (string, error)
	DeleteRoutine(context.Context, string) error
}

// Handler exposes /api/v1/routines* endpoints and read-only /api/v1/agents/{agentId}/routines aliases.
type Handler struct {
	store        *Store
	scheduler    *Scheduler
	orchestrator RoutineOrchestrator
	requireUser  func(http.Handler) http.Handler
	caller       CallerLookup
}

// NewHandler creates a routines Handler.
func NewHandler(
	store *Store,
	scheduler *Scheduler,
	requireUser func(http.Handler) http.Handler,
	caller CallerLookup,
) *Handler {
	return &Handler{
		store:       store,
		scheduler:   scheduler,
		requireUser: requireUser,
		caller:      caller,
	}
}

func (h *Handler) WithOrchestrator(orchestrator RoutineOrchestrator) *Handler {
	h.orchestrator = orchestrator
	return h
}

func (h *Handler) syncRoutine(w http.ResponseWriter, r *http.Request, routine *Routine) {
	if h.orchestrator != nil {
		if err := h.orchestrator.SyncRoutine(r.Context(), *routine); err != nil {
			writeError(w, errUnavailable("routine was saved but scheduling failed"))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"routine": routine})
}

// RegisterRoutes attaches Member-owned Routine CRUD, lifecycle, run-now, history,
// and read-only legacy compatibility endpoints.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/routines", h.requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("POST /api/v1/routines", h.requireUser(http.HandlerFunc(h.handleCreate)))
	mux.Handle("GET /api/v1/routines/{id}", h.requireUser(http.HandlerFunc(h.handleGet)))
	mux.Handle("PATCH /api/v1/routines/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("PUT /api/v1/routines/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("DELETE /api/v1/routines/{id}", h.requireUser(http.HandlerFunc(h.handleDelete)))
	mux.Handle("POST /api/v1/routines/{id}/pause", h.requireUser(http.HandlerFunc(h.handlePause)))
	mux.Handle("POST /api/v1/routines/{id}/resume", h.requireUser(http.HandlerFunc(h.handleResume)))
	mux.Handle("POST /api/v1/routines/{id}/run", h.requireUser(http.HandlerFunc(h.handleRunNow)))
	mux.Handle("GET /api/v1/routines/{id}/runs", h.requireUser(http.HandlerFunc(h.handleListRuns)))
	mux.Handle("GET /api/v1/routines/{id}/delivery-chat", h.requireUser(http.HandlerFunc(h.handleDeliveryChat)))

	// Read-only compatibility aliases scoped to historical agent_id.
	mux.Handle("GET /api/v1/agents/{agentId}/routines", h.requireUser(http.HandlerFunc(h.handleListByAgent)))
	mux.Handle("GET /api/v1/agents/{agentId}/routines/{rid}", h.requireUser(http.HandlerFunc(h.handleGetByAgent)))
	mux.Handle("GET /api/v1/agents/{agentId}/routines/{rid}/runs", h.requireUser(http.HandlerFunc(h.handleListRunsByAgent)))
	mux.Handle("GET /api/v1/agents/{agentId}/routines/{rid}/delivery-chat", h.requireUser(http.HandlerFunc(h.handleDeliveryChatByAgent)))
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	list, err := h.store.List(r.Context(), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routines": list})
}

func (h *Handler) handleCreate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body struct {
		Name           string  `json:"name"`
		Kind           string  `json:"kind"`
		Schedule       string  `json:"schedule"`
		Timezone       string  `json:"timezone"`
		RunAt          *string `json:"run_at"`
		Prompt         string  `json:"prompt"`
		Delivery       string  `json:"delivery"`
		DeliveryChatID *string `json:"delivery_chat_id"`
		ProfileID      *string `json:"profile_id"`
		Profile        *string `json:"profile"`
		Enabled        *bool   `json:"enabled"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	isAdmin, oidcRoles, authKnown := callerAuthContext(r.Context(), c)
	created, err := h.store.Create(r.Context(), c.OrgID, c.UserID, CreateInput{
		Name:            body.Name,
		Kind:            body.Kind,
		Schedule:        body.Schedule,
		Timezone:        body.Timezone,
		RunAt:           body.RunAt,
		Prompt:          body.Prompt,
		Delivery:        body.Delivery,
		DeliveryChatID:  body.DeliveryChatID,
		ProfileID:       body.ProfileID,
		Profile:         body.Profile,
		Enabled:         body.Enabled,
		CallerIsAdmin:   isAdmin,
		CallerOIDCRoles: oidcRoles,
		CallerAuthKnown: authKnown,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	h.syncRoutine(w, r, created)
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	routine, err := h.store.Get(r.Context(), c.OrgID, c.UserID, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routine": routine})
}

func (h *Handler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	var body struct {
		Name           *string `json:"name"`
		Kind           *string `json:"kind"`
		Schedule       *string `json:"schedule"`
		Timezone       *string `json:"timezone"`
		RunAt          *string `json:"run_at"`
		Prompt         *string `json:"prompt"`
		Delivery       *string `json:"delivery"`
		DeliveryChatID *string `json:"delivery_chat_id"`
		ProfileID      *string `json:"profile_id"`
		Profile        *string `json:"profile"`
		Enabled        *bool   `json:"enabled"`
		Paused         *bool   `json:"paused"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	isAdmin, oidcRoles, authKnown := callerAuthContext(r.Context(), c)
	updated, err := h.store.Update(r.Context(), c.OrgID, c.UserID, id, UpdateInput{
		Name:            body.Name,
		Kind:            body.Kind,
		Schedule:        body.Schedule,
		Timezone:        body.Timezone,
		RunAt:           body.RunAt,
		Prompt:          body.Prompt,
		Delivery:        body.Delivery,
		DeliveryChatID:  body.DeliveryChatID,
		ProfileID:       body.ProfileID,
		Profile:         body.Profile,
		Enabled:         body.Enabled,
		Paused:          body.Paused,
		CallerIsAdmin:   isAdmin,
		CallerOIDCRoles: oidcRoles,
		CallerAuthKnown: authKnown,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	h.syncRoutine(w, r, updated)
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	if err := h.store.Delete(r.Context(), c.OrgID, c.UserID, id); err != nil {
		writeError(w, err)
		return
	}
	if h.orchestrator != nil {
		if err := h.orchestrator.DeleteRoutine(r.Context(), id); err != nil {
			writeError(w, errUnavailable("routine was deleted but schedule cleanup failed"))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (h *Handler) handlePause(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	routine, err := h.store.Pause(r.Context(), c.OrgID, c.UserID, id)
	if err != nil {
		writeError(w, err)
		return
	}
	h.syncRoutine(w, r, routine)
}

func (h *Handler) handleResume(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	routine, err := h.store.Resume(r.Context(), c.OrgID, c.UserID, id)
	if err != nil {
		writeError(w, err)
		return
	}
	h.syncRoutine(w, r, routine)
}

func (h *Handler) handleRunNow(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	if h.orchestrator != nil {
		routine, err := h.store.Get(r.Context(), c.OrgID, c.UserID, id)
		if err != nil {
			writeError(w, err)
			return
		}
		occurrenceID, err := h.orchestrator.RunRoutineNow(r.Context(), id, crypto.UUIDv7())
		if err != nil {
			writeError(w, errUnavailable("routine execution could not be scheduled"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"run":     &RoutineRun{ID: occurrenceID, RoutineID: &id, OccurrenceID: occurrenceID, Status: "queued", ChatID: routine.DeliveryChatID},
			"chat_id": routine.DeliveryChatID,
		})
		return
	}
	if h.scheduler == nil {
		writeError(w, errInternal("routine scheduler is not configured"))
		return
	}
	occ, err := h.scheduler.RunNow(r.Context(), c.OrgID, c.UserID, id)
	if err != nil {
		writeError(w, err)
		return
	}
	var chatID *string
	if occ != nil && occ.DeliveryChatID != nil && *occ.DeliveryChatID != "" {
		chatID = occ.DeliveryChatID
	} else if routine, _ := h.store.Get(r.Context(), c.OrgID, c.UserID, id); routine != nil {
		chatID = routine.DeliveryChatID
	}
	var runResp any = occ
	if occ != nil {
		if rr, err := h.store.GetRunByOccurrence(r.Context(), occ.ID); err == nil && rr != nil {
			if chatID != nil && *chatID != "" {
				rr.ChatID = chatID
			}
			runResp = rr
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"run":     runResp,
		"chat_id": chatID,
	})
}

func (h *Handler) handleListRuns(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	if _, err := h.store.Get(r.Context(), c.OrgID, c.UserID, id); err != nil {
		writeError(w, err)
		return
	}
	limit, before, err := parseRunsQuery(r)
	if err != nil {
		writeError(w, err)
		return
	}
	runs, err := h.store.ListRuns(r.Context(), id, limit, before)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (h *Handler) handleDeliveryChat(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid routine id"))
		return
	}
	routine, err := h.store.Get(r.Context(), c.OrgID, c.UserID, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id": routine.DeliveryChatID})
}

func (h *Handler) handleListByAgent(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("agentId")
	if !crypto.IsUUID(agentID) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	list, err := h.store.ListForAgent(r.Context(), c.OrgID, c.UserID, agentID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routines": list})
}

func (h *Handler) handleGetByAgent(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("agentId")
	rid := r.PathValue("rid")
	if !crypto.IsUUID(agentID) || !crypto.IsUUID(rid) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	routine, err := h.store.Get(r.Context(), c.OrgID, c.UserID, rid)
	if err != nil {
		writeError(w, err)
		return
	}
	if routine.AgentID == nil || *routine.AgentID != agentID {
		writeError(w, errNotFound("no such routine"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routine": routine})
}

func (h *Handler) handleListRunsByAgent(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("agentId")
	rid := r.PathValue("rid")
	if !crypto.IsUUID(agentID) || !crypto.IsUUID(rid) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	routine, err := h.store.Get(r.Context(), c.OrgID, c.UserID, rid)
	if err != nil {
		writeError(w, err)
		return
	}
	if routine.AgentID == nil || *routine.AgentID != agentID {
		writeError(w, errNotFound("no such routine"))
		return
	}
	limit, before, err := parseRunsQuery(r)
	if err != nil {
		writeError(w, err)
		return
	}
	runs, err := h.store.ListRuns(r.Context(), rid, limit, before)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (h *Handler) handleDeliveryChatByAgent(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("agentId")
	rid := r.PathValue("rid")
	if !crypto.IsUUID(agentID) || !crypto.IsUUID(rid) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	routine, err := h.store.Get(r.Context(), c.OrgID, c.UserID, rid)
	if err != nil {
		writeError(w, err)
		return
	}
	if routine.AgentID == nil || *routine.AgentID != agentID {
		writeError(w, errNotFound("no such routine"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chat_id": routine.DeliveryChatID})
}

func callerAuthContext(ctx context.Context, c Caller) (bool, []string, bool) {
	if u := auth.UserFromContext(ctx); u != nil {
		return c.IsAdmin || u.Role == "admin", u.OIDCRoles, true
	}
	return c.IsAdmin, nil, false
}

func parseRunsQuery(r *http.Request) (int, *time.Time, error) {
	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 200 {
			return 0, nil, errBadRequest("limit must be an integer in [1, 200]")
		}
		limit = v
	}
	var before *time.Time
	if raw := strings.TrimSpace(r.URL.Query().Get("before")); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return 0, nil, errBadRequest("before must be an RFC3339 timestamp")
		}
		utc := t.UTC()
		before = &utc
	}
	return limit, before, nil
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
