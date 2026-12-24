package threads

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/s3"
)

// Handler serves Thread CRUD, Turn submission/queue, compaction, attachments,
// hosted-files, tool artifacts, and signed preview link routes.
type Handler struct {
	store     *Store
	objects   s3.Store
	cfg       *config.Config
	runtime   TurnRuntime
	actorAuth ActorAuthenticator
}

// NewHandler creates a threads HTTP Handler.
func NewHandler(store *Store, objects s3.Store, cfg *config.Config, runtime TurnRuntime, actorAuth ActorAuthenticator) *Handler {
	return &Handler{
		store:     store,
		objects:   objects,
		cfg:       cfg,
		runtime:   runtime,
		actorAuth: actorAuth,
	}
}

// SetRuntime attaches or replaces the TurnRuntime (used during server wiring).
func (h *Handler) SetRuntime(runtime TurnRuntime) { h.runtime = runtime }

// SetActorAuthenticator attaches or replaces the Actor JWT authenticator.
func (h *Handler) SetActorAuthenticator(auth ActorAuthenticator) { h.actorAuth = auth }

// RegisterRoutes registers all Thread, Turn, Attachment, Hosted-File, Tool Artifact,
// and Preview Link HTTP routes on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	wrap := func(fn http.HandlerFunc) http.Handler {
		if requireUser == nil {
			return fn
		}
		return requireUser(fn)
	}

	// Threads CRUD
	mux.Handle("POST /api/v1/threads", wrap(h.handleCreateThread))
	mux.Handle("GET /api/v1/threads", wrap(h.handleListThreads))
	mux.Handle("GET /api/v1/threads/search", wrap(h.handleSearchThreads))
	mux.Handle("GET /api/v1/threads/{id}", wrap(h.handleGetThread))
	mux.Handle("GET /api/v1/threads/{id}/events", wrap(h.handleThreadEvents))
	mux.Handle("GET /api/v1/threads/{id}/context", wrap(h.handleThreadContext))
	mux.Handle("PATCH /api/v1/threads/{id}", wrap(h.handlePatchThread))
	mux.Handle("DELETE /api/v1/threads/{id}", wrap(h.handleDeleteThread))
	mux.Handle("POST /api/v1/threads/{id}/archive", wrap(h.handleArchiveThread))
	mux.Handle("POST /api/v1/threads/{id}/unarchive", wrap(h.handleUnarchiveThread))
	mux.Handle("POST /api/v1/threads/{id}/project", wrap(h.handleSetProject))
	mux.Handle("GET /api/v1/threads/{id}/approval", wrap(h.handleGetApproval))
	mux.Handle("POST /api/v1/threads/{id}/approval", wrap(h.handleSetApproval))
	mux.Handle("POST /api/v1/threads/{id}/read", wrap(h.handleMarkRead))
	mux.Handle("POST /api/v1/sidebar/pins/{id}/order", wrap(h.handleReorderPin))
	mux.Handle("GET /api/v1/threads/{id}/agent", wrap(h.handleGetThreadAgent))
	mux.Handle("POST /api/v1/threads/{id}/agent", wrap(h.handleSetThreadAgent))

	// Turn submission, stop, queue, approvals, questions, compaction
	mux.Handle("POST /api/v1/threads/{id}/turns", wrap(h.handleSubmitTurn))
	mux.Handle("POST /api/v1/threads/{id}/stop", wrap(h.handleStopTurn))
	mux.Handle("DELETE /api/v1/threads/{id}/pending/{messageId}", wrap(h.handleRemovePending))
	mux.Handle("POST /api/v1/threads/{id}/pending/{messageId}/stop-and-send", wrap(h.handleStopAndSend))
	mux.Handle("POST /api/v1/threads/{id}/approvals/{approvalId...}", wrap(h.handleResolveApproval))
	mux.Handle("POST /api/v1/threads/{id}/questions/{requestId}", wrap(h.handleAnswerQuestion))
	mux.Handle("POST /api/v1/threads/{id}/compact", wrap(h.handleCompact))
	mux.Handle("GET /api/v1/threads/{id}/compactions/{taskId}", wrap(h.handleCompactionStatus))

	// Attachments & Hosted Files
	mux.Handle("POST /api/v1/threads/{id}/attachments", wrap(h.handleUploadAttachment))
	mux.Handle("GET /api/v1/threads/{id}/attachments", wrap(h.handleListAttachments))
	// Download allows either signed ?preview= token or authenticated member
	mux.HandleFunc("GET /api/v1/attachments/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("preview") != "" {
			h.handleDownloadAttachmentPreview(w, r)
			return
		}
		wrap(h.handleDownloadAttachment).ServeHTTP(w, r)
	})
	mux.HandleFunc("GET "+HostedFilesPath, h.handleHostedFilesList)
	mux.HandleFunc("GET "+HostedFilesPath+"/{id}", h.handleHostedFilesDownload)
	mux.HandleFunc("POST "+HostedFilesPath+"/{commandId}", h.handleHostedFilesUpload)

	// Tool artifacts & preview links
	mux.Handle("GET /api/v1/threads/{id}/tool_artifacts", wrap(h.handleListToolArtifacts))
	downloadArtifact := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("preview") != "" {
			h.handleDownloadToolArtifactPreview(w, r)
			return
		}
		wrap(h.handleDownloadToolArtifact).ServeHTTP(w, r)
	}
	mux.HandleFunc("GET /api/v1/tool_artifacts/{id}", downloadArtifact)
	mux.Handle("GET /api/v1/preview_link", wrap(h.handlePreviewLink))
}

func (h *Handler) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	var body struct {
		Title     *string `json:"title"`
		ProjectID *string `json:"project_id"`
		ProfileID *string `json:"profile_id"`
		Profile   *string `json:"profile"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, ErrBadRequest("invalid json body"))
			return
		}
	}
	if body.ProjectID != nil && *body.ProjectID != "" && !crypto.IsUUID(*body.ProjectID) {
		writeErr(w, ErrBadRequest("invalid project_id"))
		return
	}
	profileID, err := h.resolveThreadProfile(r.Context(), user, body.ProfileID, body.Profile)
	if err != nil {
		writeErr(w, err)
		return
	}
	row, err := h.store.CreateChat(r.Context(), user.OrgID, user.ID, body.Title, body.ProjectID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if profileID != "" {
		if _, err := h.store.Pool().Exec(r.Context(),
			`UPDATE chats SET profile_id = $2::uuid WHERE id = $1::uuid AND org_id = $3::uuid`,
			row.ID, profileID, user.OrgID,
		); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			*ChatRow
			ProfileID string `json:"profile_id,omitempty"`
		}{
			ChatRow:   row,
			ProfileID: profileID,
		})
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) resolveThreadProfile(ctx context.Context, user *auth.User, profileIDPtr, profileSlugPtr *string) (string, error) {
	var pid, slug string
	if profileIDPtr != nil {
		pid = strings.TrimSpace(*profileIDPtr)
	}
	if profileSlugPtr != nil {
		slug = strings.TrimSpace(*profileSlugPtr)
	}
	if pid == "" && slug == "" {
		if h.store == nil || h.store.Pool() == nil {
			return "", nil
		}
		var (
			allowedTeams    []string
			availableInWork bool
		)
		err := h.store.Pool().QueryRow(ctx,
			`SELECT COALESCE(allowed_teams, '{}'), available_in_work
			 FROM profiles
			 WHERE org_id = $1::uuid
			 ORDER BY is_default_thread DESC, available_in_work DESC, created_at ASC
			 LIMIT 1`,
			user.OrgID,
		).Scan(&allowedTeams, &availableInWork)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !availableInWork {
			return "", ErrForbidden("default profile is not available in Work")
		}
		if !h.userAllowedForProfile(ctx, user, allowedTeams) {
			return "", ErrForbidden("caller is not authorized for the default profile")
		}
		return "", nil
	}
	if pid != "" && !crypto.IsUUID(pid) {
		return "", ErrBadRequest("invalid profile_id")
	}
	if h.store == nil || h.store.Pool() == nil {
		return "", ErrInternal("profile store is not configured")
	}

	var (
		foundID         string
		foundSlug       string
		allowedTeams    []string
		availableInWork bool
		err             error
	)
	if pid != "" {
		err = h.store.Pool().QueryRow(ctx,
			`SELECT id::text, slug, COALESCE(allowed_teams, '{}'), available_in_work
			 FROM profiles
			 WHERE org_id = $1::uuid AND id = $2::uuid`,
			user.OrgID, pid,
		).Scan(&foundID, &foundSlug, &allowedTeams, &availableInWork)
	} else {
		err = h.store.Pool().QueryRow(ctx,
			`SELECT id::text, slug, COALESCE(allowed_teams, '{}'), available_in_work
			 FROM profiles
			 WHERE org_id = $1::uuid AND slug = $2`,
			user.OrgID, slug,
		).Scan(&foundID, &foundSlug, &allowedTeams, &availableInWork)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound("no such profile")
	}
	if err != nil {
		return "", err
	}
	if pid != "" && slug != "" && foundSlug != slug {
		return "", ErrBadRequest("profile_id and profile do not match")
	}
	if !availableInWork {
		return "", ErrForbidden("profile is not available in Work")
	}
	if !h.userAllowedForProfile(ctx, user, allowedTeams) {
		return "", ErrForbidden("caller is not authorized for this profile")
	}
	return foundID, nil
}

func (h *Handler) userAllowedForProfile(ctx context.Context, u *auth.User, allowedTeams []string) bool {
	if len(allowedTeams) == 0 || u.Role == "admin" {
		return true
	}
	if h.store == nil || h.store.Pool() == nil || u.ID == "" {
		return false
	}
	rows, err := h.store.Pool().Query(ctx,
		`SELECT t.name
		 FROM team_members tm
		 JOIN teams t ON t.id = tm.team_id
		 WHERE t.org_id = $1::uuid AND tm.user_id = $2::uuid`,
		u.OrgID, u.ID,
	)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var teamName string
		if rows.Scan(&teamName) != nil {
			continue
		}
		for _, req := range allowedTeams {
			if strings.EqualFold(strings.TrimSpace(teamName), strings.TrimSpace(req)) {
				return true
			}
		}
	}
	return false
}

func (h *Handler) handleListThreads(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	q := r.URL.Query()
	archivedQ := q.Get("archived")
	archived := archivedQ == "1" || archivedQ == "true"

	limitRaw := strings.TrimSpace(q.Get("limit"))
	projectRaw := strings.TrimSpace(q.Get("project_id"))
	beforeActRaw := strings.TrimSpace(q.Get("before_activity"))
	beforeIDRaw := strings.TrimSpace(q.Get("before_id"))

	if limitRaw == "" && projectRaw == "" && beforeActRaw == "" && beforeIDRaw == "" {
		rows, err := h.store.ListChats(r.Context(), user.OrgID, user.ID, archived)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"chats": rows, "has_more": false})
		return
	}

	opts := ListChatsOptions{Archived: archived}
	if limitRaw != "" {
		v, err := strconv.Atoi(limitRaw)
		if err != nil || v <= 0 {
			writeErr(w, ErrBadRequest("invalid limit"))
			return
		}
		opts.Limit = v
	}
	if projectRaw != "" {
		if projectRaw == "none" {
			opts.UngroupedOnly = true
		} else if !crypto.IsUUID(projectRaw) {
			writeErr(w, ErrBadRequest("invalid project_id"))
			return
		} else {
			opts.ProjectID = projectRaw
		}
	}
	if beforeActRaw != "" {
		t, err := parseRFC3339(beforeActRaw)
		if err != nil {
			writeErr(w, ErrBadRequest("invalid before_activity timestamp; expected RFC3339"))
			return
		}
		opts.BeforeActivity = &t
	}
	if beforeIDRaw != "" {
		if opts.BeforeActivity == nil {
			writeErr(w, ErrBadRequest("before_id requires before_activity"))
			return
		}
		if !crypto.IsUUID(beforeIDRaw) {
			writeErr(w, ErrBadRequest("invalid before_id"))
			return
		}
		opts.BeforeID = beforeIDRaw
	}

	page, err := h.store.ListChatsPage(r.Context(), user.OrgID, user.ID, opts)
	if err != nil {
		writeErr(w, err)
		return
	}
	resp := map[string]any{
		"chats":    page.Chats,
		"has_more": page.HasMore,
	}
	if page.NextCursor != nil {
		resp["next_cursor"] = page.NextCursor
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleSearchThreads(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var opts SearchOptions
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeErr(w, ErrBadRequest("invalid limit"))
			return
		}
		opts.Limit = v
	}
	if pid := strings.TrimSpace(r.URL.Query().Get("project_id")); pid != "" {
		if !crypto.IsUUID(pid) {
			writeErr(w, ErrBadRequest("invalid project_id"))
			return
		}
		opts.ProjectID = pid
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
		t, err := parseRFC3339(raw)
		if err != nil {
			writeErr(w, ErrBadRequest("invalid after timestamp; expected RFC3339"))
			return
		}
		opts.After = &t
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("before")); raw != "" {
		t, err := parseRFC3339(raw)
		if err != nil {
			writeErr(w, ErrBadRequest("invalid before timestamp; expected RFC3339"))
			return
		}
		opts.Before = &t
	}
	res, err := h.store.ThreadSearch(r.Context(), user.OrgID, user.ID, "", q, opts)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func parseRFC3339(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func (h *Handler) handleGetThread(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	events, err := h.store.ListEvents(r.Context(), user.OrgID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	occ, err := h.store.GetContextOccupancy(r.Context(), user.OrgID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	compactionAvail := h.runtime != nil && h.runtime.CompactionAvailable(r.Context(), chatID)
	writeJSON(w, http.StatusOK, map[string]any{
		"context":              occ,
		"events":               events,
		"compaction_available": compactionAvail,
	})
}

func (h *Handler) handleThreadEvents(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	var beforeSeq *int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeErr(w, ErrBadRequest("invalid before"))
			return
		}
		beforeSeq = &v
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 500 {
			writeErr(w, ErrBadRequest("invalid limit"))
			return
		}
		limit = v
	}
	events, hasMore, err := h.store.ListEventPage(r.Context(), user.OrgID, chatID, beforeSeq, limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "has_more": hasMore})
}

func (h *Handler) handleThreadContext(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	occ, err := h.store.GetContextOccupancy(r.Context(), user.OrgID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tokens":               occ.Tokens,
		"context_limit":        occ.ContextLimit,
		"session_id":           occ.SessionID,
		"compaction_available": h.runtime != nil && h.runtime.CompactionAvailable(r.Context(), chatID),
	})
}

func (h *Handler) handlePatchThread(w http.ResponseWriter, r *http.Request) {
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
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	var titleSet bool
	var title *string
	if tRaw, ok := raw["title"]; ok {
		titleSet = true
		if string(tRaw) != "null" {
			var s string
			if err := json.Unmarshal(tRaw, &s); err != nil {
				writeErr(w, ErrBadRequest("title must be a string"))
				return
			}
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				title = &trimmed
			}
		}
	}
	var archived *bool
	if aRaw, ok := raw["archived"]; ok {
		var b bool
		if err := json.Unmarshal(aRaw, &b); err != nil {
			writeErr(w, ErrBadRequest("archived must be a boolean"))
			return
		}
		archived = &b
	}
	var pinned *bool
	if pRaw, ok := raw["pinned"]; ok {
		var b bool
		if err := json.Unmarshal(pRaw, &b); err != nil {
			writeErr(w, ErrBadRequest("pinned must be a boolean"))
			return
		}
		pinned = &b
	}
	row, err := h.store.UpdateChat(r.Context(), user.OrgID, chatID, user, titleSet, title, archived, pinned)
	if err != nil {
		writeErr(w, err)
		return
	}
	if titleSet && h.runtime != nil {
		h.runtime.SyncTitle(chatID)
	}
	if archived != nil && *archived {
		if h.runtime != nil {
			_ = h.runtime.Stop(r.Context(), user.OrgID, user.ID, chatID)
		}
		_ = h.store.CancelAllPending(r.Context(), chatID)
		notifySessionEnd(r.Context(), h.runtime, user.OrgID, user.ID, chatID, "thread_archived")
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleArchiveThread(w http.ResponseWriter, r *http.Request) {
	h.setArchived(w, r, true)
}

func (h *Handler) handleUnarchiveThread(w http.ResponseWriter, r *http.Request) {
	h.setArchived(w, r, false)
}

func (h *Handler) setArchived(w http.ResponseWriter, r *http.Request, archived bool) {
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
	row, err := h.store.UpdateChat(r.Context(), user.OrgID, chatID, user, false, nil, &archived, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	if archived {
		if h.runtime != nil {
			_ = h.runtime.Stop(r.Context(), user.OrgID, user.ID, chatID)
		}
		_ = h.store.CancelAllPending(r.Context(), chatID)
		notifySessionEnd(r.Context(), h.runtime, user.OrgID, user.ID, chatID, "thread_archived")
	}
	writeJSON(w, http.StatusOK, row)
}

type sessionEndNotifier interface {
	EndSession(ctx context.Context, orgID, userID, chatID, reason string)
}

func notifySessionEnd(ctx context.Context, rt TurnRuntime, orgID, userID, chatID, reason string) {
	if rt == nil {
		return
	}
	if n, ok := rt.(sessionEndNotifier); ok {
		n.EndSession(ctx, orgID, userID, chatID, reason)
	}
}

func (h *Handler) handleDeleteThread(w http.ResponseWriter, r *http.Request) {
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
	row, descendants, err := h.store.DeleteChat(r.Context(), user.OrgID, chatID, user)
	if err != nil {
		writeErr(w, err)
		return
	}
	if h.runtime != nil {
		_ = h.runtime.Stop(r.Context(), user.OrgID, user.ID, chatID)
		notifySessionEnd(r.Context(), h.runtime, user.OrgID, user.ID, chatID, "thread_deleted")
		for _, childChatID := range descendants {
			_ = h.runtime.Stop(r.Context(), user.OrgID, user.ID, childChatID)
			notifySessionEnd(r.Context(), h.runtime, user.OrgID, user.ID, childChatID, "thread_deleted")
		}
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleSetProject(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		ProjectID *string `json:"project_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if body.ProjectID != nil && *body.ProjectID != "" && !crypto.IsUUID(*body.ProjectID) {
		writeErr(w, ErrBadRequest("invalid project_id"))
		return
	}
	row, err := h.store.SetProject(r.Context(), user.OrgID, chatID, user, body.ProjectID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleGetApproval(w http.ResponseWriter, r *http.Request) {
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
	mode, err := h.store.GetApprovalPolicy(r.Context(), user.OrgID, chatID, user)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"default": mode})
}

func (h *Handler) handleSetApproval(w http.ResponseWriter, r *http.Request) {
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
	var body struct {
		Default *string `json:"default"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	var effective *string
	if body.Default != nil && *body.Default != "default" && *body.Default != "" {
		switch *body.Default {
		case "ask", "approve_for_me", "full_access":
			effective = body.Default
		default:
			writeErr(w, ErrBadRequest("unknown approval mode — expected ask, approve_for_me, full_access, or default"))
			return
		}
	}
	if err := h.store.SetApprovalPolicy(r.Context(), user.OrgID, chatID, user, effective); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"default": effective})
}

func (h *Handler) handleMarkRead(w http.ResponseWriter, r *http.Request) {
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
	if err := h.store.MarkRead(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleReorderPin(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	pinID := r.PathValue("id")
	if !crypto.IsUUID(pinID) {
		writeErr(w, ErrBadRequest("invalid pin id"))
		return
	}
	var body struct {
		AnchorID string `json:"anchor_id"`
		After    *bool  `json:"after"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if !crypto.IsUUID(body.AnchorID) || body.AnchorID == pinID || body.After == nil {
		writeErr(w, ErrBadRequest("an anchor pin and a boolean after field are required"))
		return
	}
	if err := h.store.ReorderPin(r.Context(), user.OrgID, user.ID, pinID, body.AnchorID, *body.After); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleGetThreadAgent(w http.ResponseWriter, r *http.Request) {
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
	row, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":       row.KagentAgent,
		"session_id":  row.KagentSessionID,
		"switcheable": false,
	})
}

func (h *Handler) handleSetThreadAgent(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	// Default 0.8.0 mode binds new Threads via Control Center settings.
	writeErr(w, ErrConflict("thread_agent_locked", "Thread target Agent is configured in Control Center"))
}

// publicSubmitTurnBody is the public JSON body accepted by POST /api/v1/threads/{id}/turns.
// Trusted execution overrides (KagentAgent, Unattended) are never copied from public requests.
type publicSubmitTurnBody struct {
	MessageID         string              `json:"message_id"`
	UserMessageID     string              `json:"user_message_id"`
	Content           string              `json:"content"`
	Text              string              `json:"text"`
	Messages          []SubmitTurnMessage `json:"messages"`
	AttachmentIDs     []string            `json:"attachment_ids"`
	SpaceRefs         []SpaceRef          `json:"space_refs,omitempty"`
	ProjectID         *string             `json:"project_id"`
	SendMode          string              `json:"send_mode"`
	KagentAgent       *string             `json:"kagent_agent"`
	ForceKagentTarget *bool               `json:"force_kagent_target"`
}

func (h *Handler) handleSubmitTurn(w http.ResponseWriter, r *http.Request) {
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
	var body publicSubmitTurnBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if (body.KagentAgent != nil && strings.TrimSpace(*body.KagentAgent) != "") ||
		(body.ForceKagentTarget != nil && *body.ForceKagentTarget) {
		writeErr(w, ErrConflict("thread_agent_locked", "Thread Agent target is managed by the workspace and cannot be overridden per Turn"))
		return
	}
	req := SubmitTurnRequest{
		MessageID:     body.MessageID,
		UserMessageID: body.UserMessageID,
		Content:       body.Content,
		Text:          body.Text,
		Messages:      body.Messages,
		AttachmentIDs: body.AttachmentIDs,
		SpaceRefs:     body.SpaceRefs,
		ProjectID:     body.ProjectID,
		SendMode:      body.SendMode,
	}
	h.submitTurn(w, r, user, chatID, req)
}

func (h *Handler) submitTurn(w http.ResponseWriter, r *http.Request, user *auth.User, chatID string, req SubmitTurnRequest) {
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	if req.Content == "" && req.Text != "" {
		req.Content = req.Text
	}
	if req.Content == "" && len(req.Messages) > 0 {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == "user" && strings.TrimSpace(req.Messages[i].Content) != "" {
				req.Content = req.Messages[i].Content
				break
			}
		}
		if req.Content == "" {
			req.Content = req.Messages[len(req.Messages)-1].Content
		}
	}
	if strings.TrimSpace(req.Content) == "" && len(req.AttachmentIDs) == 0 {
		writeErr(w, ErrBadRequest("message content or attachments required"))
		return
	}
	if req.MessageID == "" && req.UserMessageID != "" {
		req.MessageID = req.UserMessageID
	}
	if req.MessageID == "" {
		req.MessageID = crypto.UUIDv7()
	} else if !crypto.IsUUID(req.MessageID) {
		writeErr(w, ErrBadRequest("invalid message_id"))
		return
	}
	if req.SendMode != "" && req.SendMode != "queue" && req.SendMode != "stop_and_send" {
		writeErr(w, ErrBadRequest("send_mode must be queue or stop_and_send"))
		return
	}
	if req.ProjectID != nil {
		trimmed := strings.TrimSpace(*req.ProjectID)
		if trimmed == "" {
			req.ProjectID = nil
		} else if !crypto.IsUUID(trimmed) {
			writeErr(w, ErrBadRequest("invalid project_id"))
			return
		} else {
			req.ProjectID = &trimmed
		}
	}
	if len(req.SpaceRefs) > 0 {
		if len(req.SpaceRefs) > 20 {
			writeErr(w, ErrBadRequest("too many space_refs (max 20)"))
			return
		}
		clean := make([]SpaceRef, 0, len(req.SpaceRefs))
		seen := make(map[string]struct{}, len(req.SpaceRefs))
		for _, ref := range req.SpaceRefs {
			kind := strings.ToLower(strings.TrimSpace(ref.Kind))
			if kind != "space" && kind != "document" {
				writeErr(w, ErrBadRequest("space_refs.kind must be space or document"))
				return
			}
			id := strings.TrimSpace(ref.ID)
			if !crypto.IsUUID(id) {
				writeErr(w, ErrBadRequest("space_refs.id must be a valid UUID"))
				return
			}
			key := kind + ":" + id
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			label := strings.TrimSpace(ref.Label)
			if len([]rune(label)) > 240 {
				label = string([]rune(label)[:240])
			}
			clean = append(clean, SpaceRef{Kind: kind, ID: id, Label: label})
		}
		req.SpaceRefs = clean
	}
	if err := h.store.ValidateThreadAttachments(r.Context(), user.OrgID, chatID, req.AttachmentIDs); err != nil {
		writeErr(w, err)
		return
	}
	if h.runtime == nil {
		writeErr(w, ErrInternal("turn runtime is not configured"))
		return
	}
	req.KagentAgent = ""
	req.Unattended = false
	cmd, err := h.runtime.Submit(r.Context(), user.OrgID, user.ID, chatID, req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accepted":      true,
		"generation_id": cmd.ID,
		"message_id":    cmd.ID,
		"chat_id":       cmd.ChatID,
		"status":        cmd.Status,
		"queued":        cmd.Status == "pending",
		"send_mode":     req.SendMode,
	})
}

func (h *Handler) handleStopTurn(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	if h.runtime != nil {
		if err := h.runtime.Stop(r.Context(), user.OrgID, user.ID, chatID); err != nil {
			writeErr(w, err)
			return
		}
	}
	_, _ = h.store.ReconcileGenerating(r.Context(), user.OrgID, chatID)
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
}

func (h *Handler) handleRemovePending(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("id")
	messageID := r.PathValue("messageId")
	if !crypto.IsUUID(chatID) || !crypto.IsUUID(messageID) {
		writeErr(w, ErrBadRequest("invalid id"))
		return
	}
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	withdraw := h.store.WithdrawPending
	if scheduler, ok := h.runtime.(interface {
		WithdrawQueued(context.Context, string, string) error
	}); ok {
		withdraw = scheduler.WithdrawQueued
	}
	if err := withdraw(r.Context(), chatID, messageID); err != nil {
		writeErr(w, err)
		return
	}
	_, _ = h.store.ReconcileGenerating(r.Context(), user.OrgID, chatID)
	writeJSON(w, http.StatusOK, map[string]any{"withdrawn": true})
}

func (h *Handler) handleStopAndSend(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("id")
	messageID := r.PathValue("messageId")
	if !crypto.IsUUID(chatID) || !crypto.IsUUID(messageID) {
		writeErr(w, ErrBadRequest("invalid id"))
		return
	}
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	if h.runtime == nil {
		writeErr(w, ErrInternal("turn runtime is not configured"))
		return
	}
	if err := h.runtime.StopAndSend(r.Context(), user.OrgID, user.ID, chatID, messageID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "stop_and_send"})
}

func (h *Handler) handleResolveApproval(w http.ResponseWriter, r *http.Request) {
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
	rawID := r.PathValue("approvalId")
	callID, err := url.PathUnescape(rawID)
	if err != nil || callID == "" {
		writeErr(w, ErrBadRequest("invalid approval id"))
		return
	}
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	var body struct {
		Approved *bool   `json:"approved"`
		Reason   *string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Approved == nil {
		writeErr(w, ErrBadRequest("missing approved"))
		return
	}
	exists, err := h.store.HasApprovalRequest(r.Context(), chatID, callID)
	if err != nil {
		writeErr(w, err)
		return
	}
	hosted := exists || strings.HasPrefix(callID, "kagent:")
	if hosted && !exists {
		writeErr(w, ErrNotFound("no such approval"))
		return
	}

	expiredReason := "expired — no turn was waiting for this approval"
	dec, appended, err := h.store.SettleApproval(r.Context(), chatID, callID, func(generating bool) ApprovalDecision {
		if generating {
			return ApprovalDecision{CallID: callID, Approved: *body.Approved, Reason: body.Reason, Expired: false}
		}
		return ApprovalDecision{CallID: callID, Approved: false, Reason: &expiredReason, Expired: true}
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	if !dec.Expired && hosted && h.runtime != nil {
		if err := h.runtime.RecordApproval(r.Context(), chatID, callID, dec.Approved); err != nil {
			writeErr(w, err)
			return
		}
		if err := h.runtime.ResolveApproval(r.Context(), chatID, callID); err != nil {
			writeErr(w, err)
			return
		}
	}
	if appended && !dec.Expired {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settled": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"settled":  true,
		"approved": dec.Approved,
		"reason":   dec.Reason,
		"expired":  dec.Expired,
	})
}

func (h *Handler) handleAnswerQuestion(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("id")
	requestID := r.PathValue("requestId")
	if !crypto.IsUUID(chatID) || !crypto.IsUUID(requestID) {
		writeErr(w, ErrBadRequest("invalid id"))
		return
	}
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	var body struct {
		Answers [][]string `json:"answers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, ErrBadRequest("invalid json body"))
		return
	}
	if h.runtime == nil {
		writeErr(w, ErrInternal("turn runtime is not configured"))
		return
	}
	if err := h.runtime.AnswerQuestion(r.Context(), chatID, requestID, body.Answers); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func normalizeCompactionResult(in *CompactionResult) *CompactionResult {
	var out CompactionResult
	if in != nil {
		out = *in
	}
	out.TaskID = strings.TrimSpace(out.TaskID)
	switch strings.TrimSpace(out.Status) {
	case "compacted":
		out.Status = "compacted"
		out.Compacted = true
		out.OK = true
	case "running":
		out.Status = "running"
		out.Compacted = false
		out.OK = true
	case "noop", "no_op", "not_needed":
		out.Status = "noop"
		out.Compacted = false
		out.TaskID = ""
	default:
		if out.Compacted {
			out.Status = "compacted"
			out.OK = true
		} else if out.OK && out.TaskID != "" {
			out.Status = "running"
		} else {
			out.Status = "noop"
			out.Compacted = false
			out.TaskID = ""
		}
	}
	return &out
}

func (h *Handler) handleCompact(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	if h.runtime == nil {
		writeErr(w, ErrConflict("compaction_unavailable", "manual compaction is not supported for this Thread"))
		return
	}
	res, err := h.runtime.Compact(r.Context(), user.OrgID, user.ID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeCompactionResult(res))
}

func (h *Handler) handleCompactionStatus(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	chatID := r.PathValue("id")
	taskID := strings.TrimSpace(r.PathValue("taskId"))
	if !crypto.IsUUID(chatID) || taskID == "" {
		writeErr(w, ErrBadRequest("invalid compaction lookup"))
		return
	}
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	if h.runtime == nil {
		writeErr(w, ErrNotFound("no such compaction"))
		return
	}
	res, err := h.runtime.CompactionStatus(r.Context(), chatID, taskID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeCompactionResult(res))
}

func (h *Handler) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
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
	filename, ok := SafeFilename(r.URL.Query().Get("filename"))
	if !ok {
		writeErr(w, ErrBadRequest("bad filename"))
		return
	}
	contentType, err := SafeContentType(r.URL.Query().Get("content_type"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, err := h.store.GetOwnChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxAttachmentBytes+1))
	if err != nil {
		writeErr(w, ErrBadRequest("failed to read attachment body"))
		return
	}
	if len(data) > MaxAttachmentBytes {
		writeErr(w, ErrBadRequest("attachment exceeds 64 MiB limit"))
		return
	}
	id := crypto.UUIDv7()
	key := AttachmentObjectKey(user.OrgID, id, filename)
	if err := h.objects.Put(r.Context(), key, data, contentType); err != nil {
		writeErr(w, ErrInternal("object store write failed"))
		return
	}
	row, err := h.store.CreateUserAttachment(r.Context(), id, user.OrgID, chatID, user.ID, filename, contentType, int64(len(data)), key)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (h *Handler) handleListAttachments(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	rows, err := h.store.ListAttachments(r.Context(), user.OrgID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attachments": rows})
}

func (h *Handler) handleDownloadAttachmentPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid attachment id"))
		return
	}
	if err := VerifyPreviewLink(h.cfg.JWTSecret, "attachment", id, r.URL.Query().Get("preview"), time.Now()); err != nil {
		writeErr(w, err)
		return
	}
	row, err := h.store.GetAttachmentByID(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.streamObject(w, r, AttachmentObjectKey(row.OrgID, row.ID, row.Filename), row.Filename, row.ContentType, true, true)
}

func (h *Handler) handleDownloadAttachment(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid attachment id"))
		return
	}
	row, err := h.store.GetAttachment(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, err := h.store.GetChat(r.Context(), user.OrgID, row.ChatID, user); err != nil {
		writeErr(w, err)
		return
	}
	inline := r.URL.Query().Get("inline") == "1"
	h.streamObject(w, r, AttachmentObjectKey(row.OrgID, row.ID, row.Filename), row.Filename, row.ContentType, inline, false)
}

func (h *Handler) resolveHostedScope(r *http.Request) (*HostedFileScope, string, error) {
	if h.actorAuth == nil {
		return nil, "", ErrUnauthorized("Actor identity required")
	}
	audience := "guild-control"
	if h.cfg != nil && strings.TrimSpace(h.cfg.Substrate.ActorJWTAudience) != "" {
		audience = strings.TrimSpace(h.cfg.Substrate.ActorJWTAudience)
	}
	actor, err := h.actorAuth.ResolveAgentIdentity(r.Context(), audience, r.Header.Get("Authorization"))
	if err != nil || actor == nil {
		return nil, "", ErrUnauthorized("Actor identity required")
	}
	scope, err := h.store.ActiveMemberForSession(r.Context(), actor.SessionID, actor.Namespace, actor.Name)
	if err != nil {
		return nil, "", err
	}
	if scope == nil {
		return nil, "", ErrNotFound("no active Thread")
	}
	origin := ""
	if h.cfg != nil {
		origin = h.cfg.HostedFilesOrigin
		if origin == "" {
			origin = h.cfg.SelfBaseURL
		}
	}
	return scope, origin, nil
}

func (h *Handler) handleHostedFilesList(w http.ResponseWriter, r *http.Request) {
	scope, origin, err := h.resolveHostedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	rows, err := h.store.ListAttachments(r.Context(), scope.OrgID, scope.ChatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	currentSet := make(map[string]struct{}, len(scope.AttachmentIDs))
	for _, id := range scope.AttachmentIDs {
		currentSet[id] = struct{}{}
	}
	files := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		_, isCurrent := currentSet[row.ID]
		files = append(files, map[string]any{
			"id":           row.ID,
			"filename":     row.Filename,
			"content_type": row.ContentType,
			"size_bytes":   row.SizeBytes,
			"modality":     ModalityOf(row.ContentType),
			"current":      isCurrent,
			"download_url": HostedFileURL(origin, row.ID),
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"command_id": scope.CommandID,
		"headers":    HostedFileHeaders,
		"upload_url": HostedFileURL(origin, scope.CommandID),
		"files":      files,
	})
}

func (h *Handler) handleHostedFilesDownload(w http.ResponseWriter, r *http.Request) {
	scope, _, err := h.resolveHostedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid attachment id"))
		return
	}
	row, err := h.store.GetAttachment(r.Context(), scope.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if row.ChatID != scope.ChatID {
		writeErr(w, ErrNotFound("no such attachment"))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.streamObject(w, r, AttachmentObjectKey(row.OrgID, row.ID, row.Filename), row.Filename, "application/octet-stream", false, false)
}

func (h *Handler) handleHostedFilesUpload(w http.ResponseWriter, r *http.Request) {
	scope, origin, err := h.resolveHostedScope(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	commandID := r.PathValue("commandId")
	if !crypto.IsUUID(commandID) || commandID != scope.CommandID {
		writeErr(w, ErrNotFound("no active Turn"))
		return
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if ct != "application/octet-stream" {
		writeErr(w, ErrBadRequest("an application/octet-stream body is required"))
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxAttachmentBytes+1))
	if err != nil {
		writeErr(w, ErrBadRequest("failed to read upload body"))
		return
	}
	row, err := h.store.StageHostedAttachment(
		r.Context(), h.objects, *scope,
		r.URL.Query().Get("filename"),
		r.URL.Query().Get("content_type"),
		data,
	)
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           row.ID,
		"org_id":       row.OrgID,
		"chat_id":      row.ChatID,
		"filename":     row.Filename,
		"content_type": row.ContentType,
		"size_bytes":   row.SizeBytes,
		"created_at":   row.CreatedAt,
		"headers":      HostedFileHeaders,
		"download_url": HostedFileURL(origin, row.ID),
	})
}

func (h *Handler) handleListToolArtifacts(w http.ResponseWriter, r *http.Request) {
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
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	rows, err := h.store.ListToolArtifacts(r.Context(), user.OrgID, chatID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

func (h *Handler) handleDownloadToolArtifactPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid artifact id"))
		return
	}
	if err := VerifyPreviewLink(h.cfg.JWTSecret, "artifact", id, r.URL.Query().Get("preview"), time.Now()); err != nil {
		writeErr(w, err)
		return
	}
	row, err := h.store.GetToolArtifactByID(r.Context(), id)
	if err != nil {
		writeErr(w, err)
		return
	}
	h.streamObject(w, r, ToolArtifactObjectKey(row.OrgID, row.ID, row.Filename), row.Filename, row.ContentType, true, true)
}

func (h *Handler) handleDownloadToolArtifact(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("invalid artifact id"))
		return
	}
	row, err := h.store.GetToolArtifact(r.Context(), user.OrgID, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, err := h.store.GetChat(r.Context(), user.OrgID, row.ChatID, user); err != nil {
		writeErr(w, err)
		return
	}
	inline := r.URL.Query().Get("inline") == "1"
	h.streamObject(w, r, ToolArtifactObjectKey(row.OrgID, row.ID, row.Filename), row.Filename, row.ContentType, inline, false)
}

func (h *Handler) handlePreviewLink(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeErr(w, ErrUnauthorized("authentication required"))
		return
	}
	kind := r.URL.Query().Get("kind")
	id := r.URL.Query().Get("id")
	if (kind == "" || id == "") && r.Method == http.MethodPost && r.Body != nil {
		var body struct {
			Kind string `json:"kind"`
			ID   string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			kind = body.Kind
			id = body.ID
		}
	}
	if kind == "tool_artifact" {
		kind = "artifact"
	}
	if (kind != "attachment" && kind != "artifact") || !crypto.IsUUID(id) {
		writeErr(w, ErrBadRequest("bad preview link request"))
		return
	}
	var chatID string
	if kind == "attachment" {
		row, err := h.store.GetAttachment(r.Context(), user.OrgID, id)
		if err != nil {
			writeErr(w, err)
			return
		}
		chatID = row.ChatID
	} else {
		row, err := h.store.GetToolArtifact(r.Context(), user.OrgID, id)
		if err != nil {
			writeErr(w, err)
			return
		}
		chatID = row.ChatID
	}
	if _, err := h.store.GetChat(r.Context(), user.OrgID, chatID, user); err != nil {
		writeErr(w, err)
		return
	}
	path := PreviewLinkPath(h.cfg.JWTSecret, kind, id, time.Now())
	writeJSON(w, http.StatusOK, map[string]string{"path": path})
}

func (h *Handler) streamObject(w http.ResponseWriter, r *http.Request, key, filename, contentType string, inline, sandbox bool) {
	rc, _, _, err := h.objects.GetStream(r.Context(), key)
	if err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			writeErr(w, ErrNotFound("object not found"))
			return
		}
		writeErr(w, ErrInternal("object store read failed"))
		return
	}
	defer rc.Close()

	mode := "attachment"
	if inline {
		mode = "inline"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", ContentDisposition(filename, mode))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if sandbox {
		w.Header().Set("Content-Security-Policy", PreviewCSP)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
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
			"error": map[string]string{"code": apiErr.Code, "message": apiErr.Message},
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": map[string]string{"code": "internal", "message": "internal server error"},
	})
}
