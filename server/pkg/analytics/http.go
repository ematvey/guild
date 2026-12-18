package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
)

// Caller identifies the authenticated Member making an analytics request.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

// ManagedAgentCreator provisions a managed kagent Agent when POST /api/v1/agents is enabled.
type ManagedAgentCreator interface {
	CreateManagedAgent(ctx context.Context, caller Caller, payload map[string]any) (any, error)
}

// Handler exposes PostgreSQL-only Usage, Activity Conversations, Run history,
// and read-only legacy Agent/Coordinator endpoints.
type Handler struct {
	store          *Store
	managedCreator ManagedAgentCreator
	chatCreator    AgentThreadChatCreator
	turnSubmitter  AgentTurnSubmitter
	requireUser    func(http.Handler) http.Handler
	caller         CallerLookup
	skipGetRun     bool
}

// WithSkipGetRunRoute omits GET /api/v1/runs/{id} during RegisterRoutes when
// the parent router multiplexes Control Center Activity Runs with the Headless Run API.
func (h *Handler) WithSkipGetRunRoute() *Handler {
	h.skipGetRun = true
	return h
}

// ServeGetRun serves GET /api/v1/runs/{id} for Activity / Control Center AgentRuns.
func (h *Handler) ServeGetRun(w http.ResponseWriter, r *http.Request) {
	h.handleGetRun(w, r)
}

// NewHandler creates an analytics Handler.
func NewHandler(
	store *Store,
	managedCreator ManagedAgentCreator,
	requireUser func(http.Handler) http.Handler,
	caller CallerLookup,
) *Handler {
	return &Handler{
		store:          store,
		managedCreator: managedCreator,
		requireUser:    requireUser,
		caller:         caller,
	}
}

// WithAgentThreads configures the chat creator and hosted Turn submitter backing
// POST /api/v1/agents/{id}/threads and POST /api/v1/agents/{id}/turns.
func (h *Handler) WithAgentThreads(chatCreator AgentThreadChatCreator, turnSubmitter AgentTurnSubmitter) *Handler {
	h.chatCreator = chatCreator
	h.turnSubmitter = turnSubmitter
	return h
}

// RegisterRoutes attaches all usage, activity, runs, agents, and retired coordinator routes.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Usage
	mux.Handle("GET /api/v1/usage", h.requireUser(http.HandlerFunc(h.handleUsageBreakdown)))
	mux.Handle("GET /api/v1/usage/summary", h.requireUser(http.HandlerFunc(h.handleUsageSummary)))
	mux.Handle("GET /api/v1/usage/series", h.requireUser(http.HandlerFunc(h.handleUsageSeries)))
	mux.Handle("GET /api/v1/me/usage", h.requireUser(http.HandlerFunc(h.handleMyUsageSummary)))

	// Activity Conversations & Runs
	mux.Handle("GET /api/v1/activity/conversations", h.requireUser(http.HandlerFunc(h.handleListConversations)))
	mux.Handle("GET /api/v1/activity/conversations/{id}", h.requireUser(http.HandlerFunc(h.handleGetConversation)))
	mux.Handle("GET /api/v1/activity/runs/{id}", h.requireUser(http.HandlerFunc(h.handleGetRun)))

	// Runs & Activity feed
	mux.Handle("GET /api/v1/runs", h.requireUser(http.HandlerFunc(h.handleListRuns)))
	if !h.skipGetRun {
		mux.Handle("GET /api/v1/runs/{id}", h.requireUser(http.HandlerFunc(h.handleGetRun)))
	}
	mux.Handle("GET /api/v1/runs/{id}/children", h.requireUser(http.HandlerFunc(h.handleGetRunChildren)))
	mux.Handle("GET /api/v1/activity", h.requireUser(http.HandlerFunc(h.handleActivityFeed)))

	// Legacy Agents, Agent Threads & Read-Only Coordinator history
	mux.Handle("GET /api/v1/agents", h.requireUser(http.HandlerFunc(h.handleListAgents)))
	mux.Handle("POST /api/v1/agents", h.requireUser(http.HandlerFunc(h.handleCreateAgent)))
	mux.Handle("GET /api/v1/agents/{id}", h.requireUser(http.HandlerFunc(h.handleGetAgent)))
	mux.Handle("GET /api/v1/agents/{id}/threads", h.requireUser(http.HandlerFunc(h.handleListAgentThreads)))
	mux.Handle("POST /api/v1/agents/{id}/threads", h.requireUser(http.HandlerFunc(h.handleCreateAgentThread)))
	mux.Handle("POST /api/v1/agents/{id}/turns", h.requireUser(http.HandlerFunc(h.handleSubmitAgentTurn)))
	mux.Handle("GET /api/v1/agents/{id}/coordination", h.requireUser(http.HandlerFunc(h.handleGetCoordination)))
	mux.Handle("GET /api/v1/agents/{id}/coordination/outcomes", h.requireUser(http.HandlerFunc(h.handleGetCoordination)))

	// Coordinator & background worker write/start routes (410 Gone)
	mux.Handle("POST /api/v1/agents/{id}/coordination/pause", h.requireUser(http.HandlerFunc(h.handleRetiredCoordinator)))
	mux.Handle("PUT /api/v1/agents/{id}/coordination/pause", h.requireUser(http.HandlerFunc(h.handleRetiredCoordinator)))
	mux.Handle("POST /api/v1/agents/{id}/coordination/start", h.requireUser(http.HandlerFunc(h.handleRetiredCoordinator)))
	mux.Handle("POST /api/v1/agents/{id}/coordination/{inputId}/reevaluate", h.requireUser(http.HandlerFunc(h.handleRetiredCoordinator)))
	mux.Handle("POST /api/v1/agents/{id}/sources/{source}/events", h.requireUser(http.HandlerFunc(h.handleRetiredCoordinator)))
	mux.Handle("POST /api/v1/agents/{id}/work/{inputId}/retry", h.requireUser(http.HandlerFunc(h.handleRetiredCoordinator)))
	mux.Handle("POST /api/v1/agents/specialists", h.requireUser(http.HandlerFunc(h.handleRetiredWorkers)))
}

func usageScopeOf(c Caller) UsageScope {
	if c.IsAdmin {
		return UsageScope{OrgID: c.OrgID}
	}
	return UsageScope{OrgID: c.OrgID, UserID: c.UserID}
}

func parseDateParam(raw, field string) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		u := t.UTC()
		return &u, nil
	}
	if len(s) == 10 {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	return nil, errBadRequest(field + " must be RFC 3339 or YYYY-MM-DD")
}

func (h *Handler) handleUsageBreakdown(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	groupBy := strings.TrimSpace(r.URL.Query().Get("group_by"))
	if groupBy == "" {
		groupBy = "user"
	}
	teamID := strings.TrimSpace(r.URL.Query().Get("team_id"))
	if teamID != "" && !crypto.IsUUID(teamID) {
		writeError(w, errBadRequest("invalid team_id"))
		return
	}
	from, err := parseDateParam(r.URL.Query().Get("from"), "from")
	if err != nil {
		writeError(w, err)
		return
	}
	to, err := parseDateParam(r.URL.Query().Get("to"), "to")
	if err != nil {
		writeError(w, err)
		return
	}
	rows, err := h.store.UsageBreakdown(r.Context(), usageScopeOf(c), groupBy, UsageFilters{
		TeamID: teamID,
		From:   from,
		To:     to,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
}

func (h *Handler) handleUsageSummary(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	summary, err := h.store.UsageSummary(r.Context(), usageScopeOf(c))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *Handler) handleMyUsageSummary(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	summary, err := h.store.UsageSummary(r.Context(), UsageScope{OrgID: c.OrgID, UserID: c.UserID})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *Handler) handleUsageSeries(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	bucket := strings.TrimSpace(r.URL.Query().Get("bucket"))
	if bucket == "" {
		bucket = "day"
	}
	groupBy := strings.TrimSpace(r.URL.Query().Get("group_by"))
	chatID := strings.TrimSpace(r.URL.Query().Get("chat_id"))
	if chatID != "" && !crypto.IsUUID(chatID) {
		writeError(w, errBadRequest("invalid chat_id"))
		return
	}
	teamID := strings.TrimSpace(r.URL.Query().Get("team_id"))
	if teamID != "" && !crypto.IsUUID(teamID) {
		writeError(w, errBadRequest("invalid team_id"))
		return
	}
	from, err := parseDateParam(r.URL.Query().Get("from"), "from")
	if err != nil {
		writeError(w, err)
		return
	}
	to, err := parseDateParam(r.URL.Query().Get("to"), "to")
	if err != nil {
		writeError(w, err)
		return
	}
	rows, err := h.store.UsageSeries(r.Context(), usageScopeOf(c), bucket, groupBy, UsageFilters{
		TeamID: teamID,
		ChatID: chatID,
		From:   from,
		To:     to,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows})
}

func (h *Handler) handleListConversations(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 500 {
			writeError(w, errBadRequest("limit must be an integer in [1, 500]"))
			return
		}
		limit = v
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeError(w, errBadRequest("offset must be a nonnegative integer"))
			return
		}
		offset = v
	}
	from, err := parseDateParam(q.Get("from"), "from")
	if err != nil {
		writeError(w, err)
		return
	}
	to, err := parseDateParam(q.Get("to"), "to")
	if err != nil {
		writeError(w, err)
		return
	}
	before, err := parseDateParam(q.Get("before"), "before")
	if err != nil {
		writeError(w, err)
		return
	}
	agentID := strings.TrimSpace(q.Get("agent"))
	if agentID != "" && !isValidAgentFilter(agentID) {
		writeError(w, errBadRequest("invalid agent"))
		return
	}
	ownerFilter := c.UserID
	if c.IsAdmin {
		ownerFilter = strings.TrimSpace(q.Get("user"))
		if ownerFilter != "" && !crypto.IsUUID(ownerFilter) {
			writeError(w, errBadRequest("invalid user"))
			return
		}
	}

	convs, total, nextBefore, err := h.store.ListConversations(r.Context(), ConversationFilters{
		OrgID:             c.OrgID,
		UserID:            ownerFilter,
		IncludeBackground: c.IsAdmin && q.Get("background") == "true",
		From:              from,
		To:                to,
		Before:            before,
		AgentID:           agentID,
		Query:             q.Get("q"),
		Limit:             limit,
		Offset:            offset,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"conversations": convs,
		"total":         total,
		"next_before":   nextBefore,
	})
}

func (h *Handler) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid conversation id"))
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 500 {
			writeError(w, errBadRequest("limit must be an integer in [1, 500]"))
			return
		}
		limit = v
	}
	var beforeSeq *int64
	if raw := strings.TrimSpace(r.URL.Query().Get("before")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeError(w, errBadRequest("before must be a nonnegative integer"))
			return
		}
		beforeSeq = &v
	}
	detail, err := h.store.GetConversationDetail(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, beforeSeq, limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Handler) handleListRuns(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	q := r.URL.Query()
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 200 {
			writeError(w, errBadRequest("limit must be an integer in [1, 200]"))
			return
		}
		limit = v
	}
	before, err := parseDateParam(q.Get("before"), "before")
	if err != nil {
		writeError(w, err)
		return
	}
	agentID := strings.TrimSpace(q.Get("agent"))
	if agentID != "" && !isValidAgentFilter(agentID) {
		writeError(w, errBadRequest("invalid agent"))
		return
	}
	routineID := strings.TrimSpace(q.Get("routine"))
	if routineID != "" && !crypto.IsUUID(routineID) {
		writeError(w, errBadRequest("invalid routine"))
		return
	}
	runs, err := h.store.ListRuns(r.Context(), RunFilters{
		OrgID:     c.OrgID,
		ViewerID:  c.UserID,
		IsAdmin:   c.IsAdmin,
		AgentID:   agentID,
		RoutineID: routineID,
		Status:    strings.TrimSpace(q.Get("status")),
		Trigger:   strings.TrimSpace(q.Get("trigger")),
		Before:    before,
		Limit:     limit,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (h *Handler) handleActivityFeed(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	runs, err := h.store.ListRuns(r.Context(), RunFilters{
		OrgID:    c.OrgID,
		ViewerID: c.UserID,
		IsAdmin:  c.IsAdmin,
		Limit:    50,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activity": runs})
}

func (h *Handler) handleGetRun(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid run id"))
		return
	}
	run, thread, err := h.store.GetRun(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"run":    run,
		"thread": thread,
	})
}

func (h *Handler) handleGetRunChildren(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid run id"))
		return
	}
	children, err := h.store.ListChildRuns(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"children": children})
}

func (h *Handler) handleListAgents(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	includeArchived := r.URL.Query().Get("include_archived") == "1"
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	agents, err := h.store.ListAgents(r.Context(), c.OrgID, c.UserID, c.IsAdmin, includeArchived, status)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (h *Handler) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	agent, err := h.store.GetAgent(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"agent": agent})
}

func (h *Handler) handleListAgentThreads(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("id")
	if !crypto.IsUUID(agentID) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	rows, err := h.store.ListAgentThreads(r.Context(), c.OrgID, c.UserID, c.IsAdmin, agentID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": rows})
}

func (h *Handler) handleCreateAgentThread(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("id")
	if !crypto.IsUUID(agentID) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	var body struct {
		Title string `json:"title"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, errBadRequest("invalid JSON body"))
			return
		}
	}
	created, err := h.store.CreateAgentThread(r.Context(), c.OrgID, c.UserID, c.IsAdmin, agentID, body.Title, h.chatCreator)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"thread": created})
}

func (h *Handler) handleSubmitAgentTurn(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	agentID := r.PathValue("id")
	if !crypto.IsUUID(agentID) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	if h.turnSubmitter == nil {
		writeError(w, errInternal("turn runtime is not configured"))
		return
	}
	agent, err := h.store.GetAgent(r.Context(), c.OrgID, c.UserID, c.IsAdmin, agentID)
	if err != nil {
		writeError(w, err)
		return
	}
	if agent.Status == "deleting" || agent.Status == "deleted" {
		writeError(w, errConflict("agent_deleting", "agent is being deleted"))
		return
	}

	var body struct {
		ThreadID      string   `json:"thread_id"`
		ChatID        string   `json:"chat_id"`
		Message       string   `json:"message"`
		AttachmentIDs []string `json:"attachment_ids"`
		UserMessageID string   `json:"user_message_id"`
		SendMode      string   `json:"send_mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	if strings.TrimSpace(body.Message) == "" && len(body.AttachmentIDs) == 0 {
		writeError(w, errBadRequest("missing message"))
		return
	}
	threadID := strings.TrimSpace(body.ThreadID)
	chatID := strings.TrimSpace(body.ChatID)
	if threadID != "" && !crypto.IsUUID(threadID) {
		writeError(w, errBadRequest("invalid thread_id"))
		return
	}
	if chatID != "" && !crypto.IsUUID(chatID) {
		writeError(w, errBadRequest("invalid chat_id"))
		return
	}
	messageID := strings.TrimSpace(body.UserMessageID)
	if messageID == "" {
		messageID = crypto.UUIDv7()
	} else if !crypto.IsUUID(messageID) {
		writeError(w, errBadRequest("invalid user_message_id"))
		return
	}
	sendMode := strings.TrimSpace(body.SendMode)
	if sendMode != "" && sendMode != "queue" && sendMode != "stop_and_send" && sendMode != "steer" {
		writeError(w, errBadRequest("send_mode must be queue or stop_and_send"))
		return
	}

	var thread *AgentThreadRow
	if threadID != "" || chatID != "" {
		thread, err = h.store.GetOwnedAgentThread(r.Context(), c.OrgID, c.UserID, agentID, threadID, chatID)
		if err != nil {
			writeError(w, err)
			return
		}
	} else {
		thread, err = h.store.CreateAgentThread(r.Context(), c.OrgID, c.UserID, c.IsAdmin, agentID, "", h.chatCreator)
		if err != nil {
			writeError(w, err)
			return
		}
	}

	receipt, err := h.turnSubmitter.SubmitAgentTurn(r.Context(), AgentTurnRequest{
		OrgID:         c.OrgID,
		UserID:        c.UserID,
		AgentID:       agentID,
		ThreadID:      thread.ID,
		ChatID:        thread.ChatID,
		MessageID:     messageID,
		Content:       body.Message,
		AttachmentIDs: body.AttachmentIDs,
		SendMode:      sendMode,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	_ = h.store.TouchAgentThread(r.Context(), agentID, thread.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"accepted":      true,
		"generation_id": receipt.CommandID,
		"message_id":    receipt.CommandID,
		"chat_id":       receipt.ChatID,
		"thread_id":     thread.ID,
		"agent_id":      agentID,
		"status":        receipt.Status,
		"queued":        receipt.Status == "pending",
		"send_mode":     sendMode,
	})
}

func (h *Handler) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	if h.managedCreator == nil {
		writeError(w, errMethodNotAllowed("managed kagent Agent provisioning is configured through Control Center"))
		return
	}
	if !c.IsAdmin {
		writeError(w, errForbidden("only admins may provision managed kagent Agents"))
		return
	}
	var payload map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	created, err := h.managedCreator.CreateManagedAgent(r.Context(), c, payload)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, created)
}

func (h *Handler) handleGetCoordination(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	snap, err := h.store.GetCoordinationSnapshot(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (h *Handler) handleRetiredCoordinator(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid agent id"))
		return
	}
	if _, err := h.store.GetAgent(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id); err != nil {
		writeError(w, err)
		return
	}
	writeError(w, errGone("coordinator_retired", "Guild coordinator is retired; historical records are read-only"))
}

func (h *Handler) handleRetiredWorkers(w http.ResponseWriter, _ *http.Request) {
	writeError(w, errGone("workers_retired", "Guild-managed background specialist workers are retired"))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type statusCoder interface {
	error
	HTTPStatus() int
	ErrorCode() string
}

func isValidAgentFilter(s string) bool {
	if crypto.IsUUID(s) {
		return true
	}
	ns, name, ok := strings.Cut(s, "/")
	if !ok || ns == "" || name == "" || strings.Contains(name, "/") {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return len(s) <= 256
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
	var sc statusCoder
	if errors.As(err, &sc) {
		writeJSON(w, sc.HTTPStatus(), map[string]any{
			"error": map[string]string{
				"code":    sc.ErrorCode(),
				"message": sc.Error(),
			},
		})
		return
	}
	apiErr = errInternal("internal server error")
	writeJSON(w, apiErr.Status, map[string]any{
		"error": map[string]string{
			"code":    apiErr.Code,
			"message": apiErr.Message,
		},
	})
}
