package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

type Handler struct {
	runtime      ExecutionController
	store        *Store
	threadsStore *threads.Store
	dreamer      *Dreamer
	skipGetRun   bool
}

// WithSkipGetRunRoute omits GET /api/v1/runs/{id} during RegisterRoutes when
// the parent router multiplexes Headless Runs with Control Center Activity Runs.
func (h *Handler) WithSkipGetRunRoute() *Handler {
	h.skipGetRun = true
	return h
}

// ServeGetRun serves GET /api/v1/runs/{id} for Headless Runs.
func (h *Handler) ServeGetRun(w http.ResponseWriter, r *http.Request) {
	h.handleGetRun(w, r)
}

// NewHandler constructs a runtime HTTP Handler.
func NewHandler(rt ExecutionController, store *Store, threadsStore *threads.Store) *Handler {
	return &Handler{
		runtime:      rt,
		store:        store,
		threadsStore: threadsStore,
	}
}

// RegisterRoutes mounts Admin Control Center, Member Profile, Thread Subagent/Steer,
// and Headless Run API routes onto mux using the provided auth middleware wrappers.
// An optional 4th argument requireAutomation overrides auth for headless /api/v1/runs*
// routes so Guild API keys and direct OIDC/workload JWTs are accepted alongside sessions.
func (h *Handler) RegisterRoutes(
	mux *http.ServeMux,
	requireUser func(http.Handler) http.Handler,
	requireAdmin func(http.Handler) http.Handler,
	requireAutomation ...func(http.Handler) http.Handler,
) {
	wrapUser := func(fn http.HandlerFunc) http.Handler {
		if requireUser == nil {
			return fn
		}
		return requireUser(fn)
	}
	wrapAdmin := func(fn http.HandlerFunc) http.Handler {
		if requireAdmin == nil {
			return fn
		}
		return requireAdmin(fn)
	}
	autoMW := requireUser
	if len(requireAutomation) > 0 && requireAutomation[0] != nil {
		autoMW = requireAutomation[0]
	}
	wrapAutomation := func(fn http.HandlerFunc) http.Handler {
		if autoMW == nil {
			return fn
		}
		return autoMW(fn)
	}

	// Admin Control Center: Harnesses CRUD
	mux.Handle("GET /api/v1/org/harnesses", wrapAdmin(h.handleListHarnesses))
	mux.Handle("POST /api/v1/org/harnesses", wrapAdmin(h.handleCreateHarness))
	mux.Handle("GET /api/v1/org/harnesses/{id}", wrapAdmin(h.handleGetHarness))
	mux.Handle("PUT /api/v1/org/harnesses/{id}", wrapAdmin(h.handleUpdateHarness))
	mux.Handle("DELETE /api/v1/org/harnesses/{id}", wrapAdmin(h.handleDeleteHarness))

	// Admin Control Center: Profiles CRUD
	mux.Handle("GET /api/v1/org/profiles", wrapAdmin(h.handleListProfiles))
	mux.Handle("POST /api/v1/org/profiles", wrapAdmin(h.handleCreateProfile))
	mux.Handle("GET /api/v1/org/profiles/{id}", wrapAdmin(h.handleGetProfile))
	mux.Handle("PUT /api/v1/org/profiles/{id}", wrapAdmin(h.handleUpdateProfile))
	mux.Handle("DELETE /api/v1/org/profiles/{id}", wrapAdmin(h.handleDeleteProfile))

	// Member Work UI: Available Profiles picker & Per-Agent Memory / Dreaming
	mux.Handle("GET /api/v1/profiles", wrapUser(h.handleListWorkProfiles))
	mux.Handle("GET /api/v1/profiles/{id}/memory", wrapUser(h.handleGetProfileMemory))
	mux.Handle("GET /api/v1/profiles/{id}/responsibility-history", wrapUser(h.handleResponsibilityHistory))
	mux.Handle("GET /api/v1/profiles/{id}/memory/files/{file}/history", wrapAdmin(h.handlePreviousMemoryRevision))
	mux.Handle("PUT /api/v1/profiles/{id}/memory/files", wrapAdmin(h.handleUpsertProfileMemoryFile))
	mux.Handle("DELETE /api/v1/profiles/{id}/memory/files/{path}", wrapAdmin(h.handleDeleteProfileMemoryFile))
	mux.Handle("POST /api/v1/profiles/{id}/dream", wrapAdmin(h.handleTriggerProfileDream))

	// Thread Steering & Subagent Controls
	mux.Handle("POST /api/v1/threads/{id}/steer", wrapUser(h.handleSteerThread))
	mux.Handle("GET /api/v1/threads/{id}/subagents", wrapUser(h.handleListThreadSubagents))
	mux.Handle("POST /api/v1/subagents/{id}/steer", wrapUser(h.handleSteerSubagent))
	mux.Handle("POST /api/v1/subagents/{id}/cancel", wrapUser(h.handleCancelSubagent))

	// Headless Run API (human OIDC JWT, Guild API key, browser session, or Keycloak client_credentials workload JWT)
	mux.Handle("POST /api/v1/runs", wrapAutomation(h.handleCreateRun))
	if !h.skipGetRun {
		mux.Handle("GET /api/v1/runs/{id}", wrapAutomation(h.handleGetRun))
	}
	mux.Handle("GET /api/v1/runs/{id}/events", wrapAutomation(h.handleStreamRunEvents))
	mux.Handle("POST /api/v1/runs/{id}/steer", wrapAutomation(h.handleSteerRun))
	mux.Handle("POST /api/v1/runs/{id}/cancel", wrapAutomation(h.handleCancelRun))
}

// ============================================================================
// Admin Harnesses CRUD
// ============================================================================

func (h *Handler) handleListHarnesses(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	rows, err := h.store.ListHarnesses(r.Context(), user.OrgID, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"harnesses": rows})
}

func (h *Handler) handleGetHarness(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid harness id"))
		return
	}
	row, err := h.store.GetHarness(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleCreateHarness(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	var body HarnessRow
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	orgID := user.OrgID
	body.ID = ""
	body.OrgID = &orgID
	body.Builtin = false
	if !body.Enabled {
		body.Enabled = true
	}
	row, err := h.store.UpsertHarness(r.Context(), body)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, row)
}

func (h *Handler) handleUpdateHarness(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid harness id"))
		return
	}
	var body HarnessRow
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	existing, err := h.store.GetHarnessByID(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if existing.OrgID == nil {
		writeErr(w, ErrForbidden("global built-in harnesses cannot be modified"))
		return
	}
	if *existing.OrgID != user.OrgID {
		writeErr(w, ErrNotFound("no such harness"))
		return
	}
	orgID := user.OrgID
	body.ID = id
	body.OrgID = &orgID
	body.Builtin = existing.Builtin
	row, err := h.store.UpsertHarness(r.Context(), body)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleDeleteHarness(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid harness id"))
		return
	}
	if err := h.store.DeleteHarness(r.Context(), user.OrgID, id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// ============================================================================
// Admin & Member Profiles CRUD
// ============================================================================

func (h *Handler) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	rows, err := h.store.ListProfiles(r.Context(), user.OrgID, false)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": rows})
}

func (h *Handler) handleListWorkProfiles(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	rows, err := h.store.ListProfiles(r.Context(), user.OrgID, true)
	if err != nil {
		writeErr(w, err)
		return
	}
	var userTeams []string
	if resolved, rErr := h.store.ResolvePrincipal(r.Context(), user.OrgID, user.ID); rErr == nil && resolved != nil {
		userTeams = resolved.Teams
	}
	filtered := make([]MemberProfileView, 0, len(rows))
	for _, p := range rows {
		if userAllowedForProfile(user.Role, userTeams, p.AllowedTeams) {
			filtered = append(filtered, p.MemberView())
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": filtered})
}

func (h *Handler) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	row, err := h.store.GetProfile(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleCreateProfile(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	var body ProfileRow
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	body.ID = ""
	body.OrgID = user.OrgID
	body.SwarmID = nil
	body.SwarmInstanceID = nil
	row, err := h.store.UpsertProfile(r.Context(), body)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, row)
}

func (h *Handler) handleUpdateProfile(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	var body ProfileRow
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	existing, err := h.store.GetProfile(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if existing.SwarmInstanceID != nil {
		writeErr(w, ErrForbidden("swarm instance profiles must be edited through the swarm instance API"))
		return
	}
	body.ID = id
	body.OrgID = user.OrgID
	body.SwarmID = nil
	body.SwarmInstanceID = nil
	row, err := h.store.UpsertProfile(r.Context(), body)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid profile id"))
		return
	}
	if err := h.store.DeleteProfile(r.Context(), user.OrgID, id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// ============================================================================
// Thread Steering & Subagent Controls
// ============================================================================

func (h *Handler) handleSteerThread(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("id")
	if !crypto.IsUUID(chatID) {
		writeErr(w, ErrBadRequest("invalid thread id"))
		return
	}
	if _, err := h.threadsStore.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, mapThreadsErr(err))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if err := h.runtime.SteerThread(r.Context(), chatID, body.Text); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"steered": true})
}

func (h *Handler) handleListThreadSubagents(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("id")
	if !crypto.IsUUID(chatID) {
		writeErr(w, ErrBadRequest("invalid thread id"))
		return
	}
	if _, err := h.threadsStore.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, mapThreadsErr(err))
		return
	}
	q := r.URL.Query()
	limit := DefaultCompletedSubagentWindow
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			offset = n
		}
	}
	includeAll := false
	for _, key := range []string{"include_all", "include_completed"} {
		switch strings.ToLower(strings.TrimSpace(q.Get(key))) {
		case "1", "true", "yes":
			includeAll = true
		}
	}
	if h.store != nil && h.store.pool != nil {
		page, err := h.store.ListSubagentRunsByParentChatBounded(r.Context(), chatID, limit, offset, includeAll)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
		return
	}
	rows, err := h.runtime.ListSubagents(r.Context(), chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subagents":              rows,
		"active_count":           0,
		"completed_count":        len(rows),
		"total_count":            len(rows),
		"hidden_completed_count": 0,
		"has_more_completed":     false,
	})
}

func (h *Handler) handleSteerSubagent(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	subID := r.PathValue("id")
	if !crypto.IsUUID(subID) {
		writeErr(w, ErrBadRequest("invalid subagent id"))
		return
	}
	sub, err := h.store.GetSubagentRun(r.Context(), subID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if sub.OrgID != user.OrgID {
		writeErr(w, ErrNotFound("no such subagent run"))
		return
	}
	if _, err := h.threadsStore.GetOwnChat(r.Context(), user.OrgID, sub.ParentChatID, user); err != nil {
		writeErr(w, mapThreadsErr(err))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if err := h.runtime.SteerSubagent(r.Context(), subID, body.Text); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"steered": true})
}

func (h *Handler) handleCancelSubagent(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	subID := r.PathValue("id")
	if !crypto.IsUUID(subID) {
		writeErr(w, ErrBadRequest("invalid subagent id"))
		return
	}
	sub, err := h.store.GetSubagentRun(r.Context(), subID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if sub.OrgID != user.OrgID {
		writeErr(w, ErrNotFound("no such subagent run"))
		return
	}
	if _, err := h.threadsStore.GetOwnChat(r.Context(), user.OrgID, sub.ParentChatID, user); err != nil {
		writeErr(w, mapThreadsErr(err))
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if err := h.runtime.CancelSubagent(r.Context(), subID, body.Reason); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

// ============================================================================
// Headless Run API (/api/v1/runs)
// ============================================================================

type createRunBody struct {
	Profile  string `json:"profile"`
	ThreadID string `json:"thread_id,omitempty"`
	Text     string `json:"text,omitempty"`
	Input    *struct {
		Text          string   `json:"text"`
		AttachmentIDs []string `json:"attachment_ids,omitempty"`
	} `json:"input,omitempty"`
	Stream     bool              `json:"stream,omitempty"`
	Unattended *bool             `json:"unattended,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// reservedRunMetadataKeys lists internal execution-control metadata keys that
// external callers on POST /api/v1/runs must never be allowed to inject.
var reservedRunMetadataKeys = map[string]struct{}{
	"internal":               {},
	"source":                 {},
	"swarm_member_id":        {},
	"swarm_peer_id":          {},
	"swarm_handle":           {},
	"swarm_id":               {},
	"swarm_instance_slug":    {},
	"swarm_instance_id":      {},
	"swarm_turn_count":       {},
	"swarm_consumed_seq":     {},
	"task_id":                {},
	"channel_id":             {},
	"channel_attachment_ids": {},
	"project_id":             {},
	"message_id":             {},
	"root_message_id":        {},
	"chat_id":                {},
	"target_chat_id":         {},
	"force_new_session":      {},
	"session_mode":           {},
	"machine_pool":           {},
	"working_dir":            {},
	"worktree_base":          {},
	"destination_machine":    {},
}

func sanitizePublicRunMetadata(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	clean := make(map[string]string, len(raw))
	for k, v := range raw {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			continue
		}
		if _, reserved := reservedRunMetadataKeys[strings.ToLower(trimmed)]; reserved {
			continue
		}
		clean[trimmed] = v
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

func (h *Handler) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	var body createRunBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	text := strings.TrimSpace(body.Text)
	var attachmentIDs []string
	if body.Input != nil {
		if strings.TrimSpace(body.Input.Text) != "" {
			text = strings.TrimSpace(body.Input.Text)
		}
		attachmentIDs = body.Input.AttachmentIDs
	}
	if text == "" && len(attachmentIDs) == 0 {
		writeErr(w, ErrBadRequest("input.text or text is required"))
		return
	}

	if body.ThreadID != "" {
		if !crypto.IsUUID(body.ThreadID) {
			writeErr(w, ErrBadRequest("invalid thread_id"))
			return
		}
		if _, err := h.threadsStore.GetOwnChat(r.Context(), user.OrgID, body.ThreadID, user); err != nil {
			writeErr(w, mapThreadsErr(err))
			return
		}
	}

	// Resolve the effective Profile (explicit slug or org default) and enforce
	// allowed_teams unconditionally before creating Thread/Run.
	var prof *ProfileRow
	var err error
	if slug := strings.TrimSpace(body.Profile); slug != "" {
		prof, err = h.store.GetProfileBySlug(r.Context(), user.OrgID, slug)
	} else {
		prof, err = h.store.GetDefaultThreadProfile(r.Context(), user.OrgID)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	resolved, err := h.store.ResolvePrincipal(r.Context(), user.OrgID, user.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !userAllowedForProfile(user.Role, resolved.Teams, prof.AllowedTeams) {
		writeErr(w, ErrForbidden("caller is not authorized for this profile"))
		return
	}

	isBot := user.Role == "bot" || user.IdentityType == "workload" || user.IdentityType == "client_credentials"
	unattended := true
	if body.Unattended != nil && !isBot {
		unattended = *body.Unattended
	}
	principalKind := "human"
	if isBot {
		principalKind = "workload"
	}
	canonicalID := fmt.Sprintf("%s|%s|%s", principalKind, user.OrgID, user.ID)
	if user.OIDCIssuer != nil && *user.OIDCIssuer != "" && user.OIDCSubject != nil && *user.OIDCSubject != "" {
		canonicalID = fmt.Sprintf("%s|%s|%s", principalKind, *user.OIDCIssuer, *user.OIDCSubject)
	}
	principal := &PrincipalInfo{
		IsBot: isBot, Teams: resolved.Teams, CanonicalID: canonicalID,
		OrgID:         user.OrgID,
		UserID:        user.ID,
		PrincipalKind: principalKind,
		Email:         user.Email,
		Role:          user.Role,
		OIDCRoles:     append([]string(nil), user.OIDCRoles...),
	}

	cmd, profile, err := h.runtime.CreateRun(
		r.Context(),
		user.OrgID,
		user.ID,
		body.ThreadID,
		prof.Slug,
		text,
		attachmentIDs,
		unattended,
		sanitizePublicRunMetadata(body.Metadata),
		principal,
	)
	if err != nil {
		writeErr(w, err)
		return
	}

	wantsSSE := body.Stream || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
	if wantsSSE {
		h.serveRunSSE(w, r, cmd.ID, "", 0, false, nil)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"run_id":    cmd.ID,
		"thread_id": cmd.ChatID,
		"turn_id":   cmd.ID,
		"profile":   profile.Slug,
		"status":    cmd.Status,
	})
}

func (h *Handler) canAccessRun(ctx context.Context, user *auth.User, ownerUserID string, view *HeadlessRunView) bool {
	if user == nil {
		return false
	}
	if user.Role == "admin" {
		return true
	}
	if ownerUserID != user.ID {
		return false
	}
	if h.threadsStore != nil && view != nil && crypto.IsUUID(view.ThreadID) {
		if _, err := h.threadsStore.GetChat(ctx, user.OrgID, view.ThreadID, user); err != nil {
			return false
		}
	}
	return true
}

func (h *Handler) handleGetRun(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	runID := r.PathValue("id")
	if !crypto.IsUUID(runID) {
		writeErr(w, ErrBadRequest("invalid run id"))
		return
	}
	view, ownerUserID, err := h.runtime.GetRun(r.Context(), user.OrgID, runID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !h.canAccessRun(r.Context(), user, ownerUserID, view) {
		writeErr(w, ErrNotFound("no such run"))
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *Handler) handleStreamRunEvents(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	runID := r.PathValue("id")
	if !crypto.IsUUID(runID) {
		writeErr(w, ErrBadRequest("invalid run id"))
		return
	}
	view, ownerUserID, err := h.runtime.GetRun(r.Context(), user.OrgID, runID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !h.canAccessRun(r.Context(), user, ownerUserID, view) {
		writeErr(w, ErrNotFound("no such run"))
		return
	}

	cursorGen, afterSeq, invalidCursor := parseRunSSECursor(r.Header.Get("Last-Event-ID"))
	h.serveRunSSE(w, r, runID, cursorGen, afterSeq, invalidCursor, view)
}

func parseRunSSECursor(raw string) (gen string, seq uint64, invalid bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, false
	}
	if g, seqStr, hasSep := strings.Cut(raw, ":"); hasSep {
		n, err := strconv.ParseUint(seqStr, 10, 64)
		if g == "" || err != nil {
			return "", 0, true
		}
		return g, n, false
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return "", 0, true
	}
	return "", n, false
}

func hasTerminalRunStreamEvent(events []RunStreamEvent) bool {
	for _, ev := range events {
		switch ev.Event {
		case "completed", "failed", "cancelled", "run_completed", "run_failed", "run_cancelled":
			return true
		}
	}
	return false
}

func normalizeRunStreamStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "succeeded", "completed":
		return "completed"
	case "failed":
		return "failed"
	case "cancelled", "canceled":
		return "cancelled"
	default:
		return strings.TrimSpace(status)
	}
}

func isTerminalRunStreamStatus(status string) bool {
	switch normalizeRunStreamStatus(status) {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func (h *Handler) serveRunSSE(
	w http.ResponseWriter,
	r *http.Request,
	runID string,
	cursorGen string,
	afterSeq uint64,
	invalidCursor bool,
	summary *HeadlessRunView,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, ErrInternal("streaming unsupported"))
		return
	}

	user := auth.UserFromContext(r.Context())
	orgID := ""
	if user != nil {
		orgID = user.OrgID
	}
	sub := h.runtime.StreamRunEvents(r.Context(), orgID, runID, cursorGen, afterSeq, invalidCursor)
	defer sub.Close()
	backlog, ch, closed, found := sub.Backlog, sub.Events, sub.Closed, sub.Found
	generation, staleCursor, evicted := sub.Generation, sub.StaleCursor, sub.Evicted

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	lastSentSeq := afterSeq
	if staleCursor {
		lastSentSeq = 0
	}
	writeEvent := func(ev RunStreamEvent) {
		data, _ := json.Marshal(ev.Data)
		if ev.Seq > 0 {
			lastSentSeq = ev.Seq
			if generation != "" {
				_, _ = fmt.Fprintf(w, "id: %s:%d\n", generation, ev.Seq)
			} else {
				_, _ = fmt.Fprintf(w, "id: %d\n", ev.Seq)
			}
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Event, string(data))
		flusher.Flush()
	}

	if !found {
		if summary == nil {
			if user := auth.UserFromContext(r.Context()); user != nil && h.store != nil {
				if fetched, _, err := h.runtime.GetRun(r.Context(), user.OrgID, runID); err == nil {
					summary = fetched
				}
			}
		}
		resyncData := map[string]any{
			"reason": "replay_unavailable",
			"run_id": runID,
		}
		if summary != nil {
			resyncData["status"] = normalizeRunStreamStatus(summary.Status)
			if summary.ThreadID != "" {
				resyncData["thread_id"] = summary.ThreadID
			}
		}
		writeEvent(RunStreamEvent{
			Event: "resync",
			Data:  resyncData,
		})
		if summary != nil && isTerminalRunStreamStatus(summary.Status) {
			writeEvent(RunStreamEvent{
				Event: "completed",
				Data: map[string]any{
					"status":        normalizeRunStreamStatus(summary.Status),
					"final_text":    summary.FinalText,
					"error_message": summary.ErrorMessage,
					"reconstructed": true,
				},
			})
		}
		return
	}

	for _, ev := range backlog {
		writeEvent(ev)
	}
	if closed || ch == nil {
		if staleCursor && !hasTerminalRunStreamEvent(backlog) {
			if summary == nil {
				if user := auth.UserFromContext(r.Context()); user != nil && h.store != nil {
					if fetched, _, err := h.runtime.GetRun(r.Context(), user.OrgID, runID); err == nil {
						summary = fetched
					}
				}
			}
			if summary != nil && isTerminalRunStreamStatus(summary.Status) {
				writeEvent(RunStreamEvent{
					Event: "completed",
					Data: map[string]any{
						"status":        normalizeRunStreamStatus(summary.Status),
						"final_text":    summary.FinalText,
						"error_message": summary.ErrorMessage,
						"reconstructed": true,
					},
				})
			}
		}
		return
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				if evicted() {
					resyncData := map[string]any{
						"reason":              "subscriber_lag",
						"reconnect_after_seq": lastSentSeq,
					}
					if generation != "" && lastSentSeq > 0 {
						resyncData["reconnect_after_id"] = fmt.Sprintf("%s:%d", generation, lastSentSeq)
					}
					writeEvent(RunStreamEvent{
						Event: "resync",
						Data:  resyncData,
					})
				}
				return
			}
			writeEvent(ev)
		}
	}
}

func (h *Handler) handleSteerRun(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	runID := r.PathValue("id")
	if !crypto.IsUUID(runID) {
		writeErr(w, ErrBadRequest("invalid run id"))
		return
	}
	view, ownerUserID, err := h.runtime.GetRun(r.Context(), user.OrgID, runID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if ownerUserID != user.ID {
		if user.Role == "admin" {
			writeErr(w, ErrForbidden("only the run owner may steer this run"))
			return
		}
		writeErr(w, ErrNotFound("no such run"))
		return
	}
	if !h.canAccessRun(r.Context(), user, ownerUserID, view) {
		writeErr(w, ErrNotFound("no such run"))
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if err := h.runtime.SteerRun(r.Context(), user.OrgID, user.ID, view.ThreadID, runID, body.Text); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"steered": true})
}

func (h *Handler) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	if h.runtime == nil {
		writeErr(w, &APIError{Status: http.StatusServiceUnavailable, Code: "execution_unavailable", Message: "execution is unavailable"})
		return
	}

	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	runID := r.PathValue("id")
	if !crypto.IsUUID(runID) {
		writeErr(w, ErrBadRequest("invalid run id"))
		return
	}
	view, ownerUserID, err := h.runtime.GetRun(r.Context(), user.OrgID, runID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if ownerUserID != user.ID {
		if user.Role == "admin" {
			writeErr(w, ErrForbidden("only the run owner may cancel this run"))
			return
		}
		writeErr(w, ErrNotFound("no such run"))
		return
	}
	if !h.canAccessRun(r.Context(), user, ownerUserID, view) {
		writeErr(w, ErrNotFound("no such run"))
		return
	}
	if err := h.runtime.CancelRun(r.Context(), user.OrgID, user.ID, view.ThreadID, runID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

func userAllowedForProfile(role string, userTeams, allowedTeams []string) bool {
	if len(allowedTeams) == 0 || role == "admin" {
		return true
	}
	for _, req := range allowedTeams {
		reqClean := strings.TrimSpace(req)
		if reqClean == "" {
			continue
		}
		for _, ut := range userTeams {
			if strings.EqualFold(strings.TrimSpace(ut), reqClean) {
				return true
			}
		}
	}
	return false
}

func mapThreadsErr(err error) error {
	var tErr *threads.APIError
	if errors.As(err, &tErr) {
		return &APIError{Status: tErr.Status, Code: tErr.Code, Message: tErr.Message}
	}
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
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
