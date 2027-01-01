package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
)

const NotifyChannelMentions = "guild_channel_mentions"

func notifyChannelMentions(ctx context.Context, exec db.Querier, orgID string, userIDs []string) {
	if orgID == "" || len(userIDs) == 0 {
		return
	}
	raw, err := json.Marshal(map[string]any{
		"org_id":   orgID,
		"user_ids": userIDs,
	})
	if err != nil {
		return
	}
	_ = db.Notify(ctx, exec, NotifyChannelMentions, string(raw))
}

var reMIME = regexp.MustCompile(`^[a-zA-Z0-9!#$&^_.+-]+/[a-zA-Z0-9!#$&^_.+-]+$`)

// Caller identifies the authenticated Member making a channels request.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

// AgentTriggerEvent describes a newly posted human message that may mention an org Work Profile.
type AgentTriggerEvent struct {
	OrgID         string
	ChannelID     string
	CallerUserID  string
	CallerIsAdmin bool
	Message       ChannelMessage
}

// AgentTrigger is invoked asynchronously after a new human message is persisted.
type AgentTrigger func(ctx context.Context, ev AgentTriggerEvent)

// MentionNotifier delivers out-of-band notifications (e.g. Web Push) when users are @mentioned.
type MentionNotifier func(ctx context.Context, mentionedUserIDs []string, channelID, channelName string, msg ChannelMessage)

// Handler exposes /api/v1/channels HTTP endpoints.
type Handler struct {
	store              *Store
	objects            s3.Store
	requireUser        func(http.Handler) http.Handler
	caller             CallerLookup
	agentTrigger       AgentTrigger
	taskRunner         TaskRunner
	taskCommentTrigger TaskCommentTrigger
	swarmDispatcher    SwarmDispatcher
	mentionNotifier    MentionNotifier
}

// NewHandler creates a channels Handler.
func NewHandler(store *Store, requireUser func(http.Handler) http.Handler, caller CallerLookup) *Handler {
	return &Handler{
		store:       store,
		requireUser: requireUser,
		caller:      caller,
	}
}

// WithObjects attaches an S3-compatible object store for channel file attachments.
func (h *Handler) WithObjects(objects s3.Store) *Handler {
	h.objects = objects
	return h
}

// WithAgentTrigger registers a callback invoked asynchronously when new messages are posted.
func (h *Handler) WithAgentTrigger(fn AgentTrigger) *Handler {
	h.agentTrigger = fn
	return h
}

// WithTaskRunner registers a callback invoked asynchronously when a Channel task run is triggered.
func (h *Handler) WithTaskRunner(fn TaskRunner) *Handler {
	h.taskRunner = fn
	return h
}

// WithTaskCommentTrigger registers a callback invoked asynchronously when new task comments are posted.
func (h *Handler) WithTaskCommentTrigger(fn TaskCommentTrigger) *Handler {
	h.taskCommentTrigger = fn
	return h
}

// WithSwarmDispatcher registers the Design A Task Swarm async dispatcher.
func (h *Handler) WithSwarmDispatcher(d SwarmDispatcher) *Handler {
	h.swarmDispatcher = d
	return h
}

// WithMentionNotifier registers a callback invoked when channel members are @mentioned.
func (h *Handler) WithMentionNotifier(fn MentionNotifier) *Handler {
	h.mentionNotifier = fn
	return h
}

// RegisterRoutes attaches all Channel CRUD, messaging, attachment, mention, and read-marker endpoints.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/channels", h.requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("POST /api/v1/channels", h.requireUser(http.HandlerFunc(h.handleCreate)))
	mux.Handle("GET /api/v1/channels/mentions", h.requireUser(http.HandlerFunc(h.handleListMentions)))
	mux.Handle("GET /api/v1/channels/{id}", h.requireUser(http.HandlerFunc(h.handleGet)))
	mux.Handle("PATCH /api/v1/channels/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("DELETE /api/v1/channels/{id}", h.requireUser(http.HandlerFunc(h.handleDelete)))
	mux.Handle("GET /api/v1/channels/{id}/members", h.requireUser(http.HandlerFunc(h.handleListMembers)))
	mux.Handle("GET /api/v1/channels/{id}/messages", h.requireUser(http.HandlerFunc(h.handleListMessages)))
	mux.Handle("POST /api/v1/channels/{id}/messages", h.requireUser(http.HandlerFunc(h.handlePostMessage)))
	mux.Handle("POST /api/v1/channels/{id}/attachments", h.requireUser(http.HandlerFunc(h.handleUploadAttachment)))
	mux.Handle("GET /api/v1/channels/{id}/attachments/{attachment_id}", h.requireUser(http.HandlerFunc(h.handleDownloadAttachment)))
	mux.Handle("POST /api/v1/channels/{id}/read", h.requireUser(http.HandlerFunc(h.handleMarkRead)))
	mux.Handle("GET /api/v1/channels/{id}/tasks", h.requireUser(http.HandlerFunc(h.handleListTasks)))
	mux.Handle("POST /api/v1/channels/{id}/tasks", h.requireUser(http.HandlerFunc(h.handleCreateTask)))
	mux.Handle("GET /api/v1/channels/{id}/board-statuses", h.requireUser(http.HandlerFunc(h.handleListBoardStatuses)))
	mux.Handle("PUT /api/v1/channels/{id}/board-statuses", h.requireUser(http.HandlerFunc(h.handleUpsertBoardStatus)))
	mux.Handle("DELETE /api/v1/channels/{id}/board-statuses/{slug}", h.requireUser(http.HandlerFunc(h.handleDeleteBoardStatus)))
	mux.Handle("PATCH /api/v1/channels/{id}/tasks/{task_id}", h.requireUser(http.HandlerFunc(h.handleUpdateTask)))
	mux.Handle("DELETE /api/v1/channels/{id}/tasks/{task_id}", h.requireUser(http.HandlerFunc(h.handleDeleteTask)))
	mux.Handle("POST /api/v1/channels/{id}/tasks/{task_id}/claim", h.requireUser(http.HandlerFunc(h.handleClaimTask)))
	mux.Handle("POST /api/v1/channels/{id}/tasks/{task_id}/run", h.requireUser(http.HandlerFunc(h.handleRunTask)))

	mux.Handle("GET /api/v1/tasks", h.requireUser(http.HandlerFunc(h.handleListAllTasks)))
	mux.Handle("POST /api/v1/tasks", h.requireUser(http.HandlerFunc(h.handleCreateTopLevelTask)))
	mux.Handle("GET /api/v1/tasks/{task_id}", h.requireUser(http.HandlerFunc(h.handleGetTaskByID)))
	mux.Handle("PATCH /api/v1/tasks/{task_id}", h.requireUser(http.HandlerFunc(h.handleUpdateTaskByID)))
	mux.Handle("DELETE /api/v1/tasks/{task_id}", h.requireUser(http.HandlerFunc(h.handleDeleteTaskByID)))
	mux.Handle("POST /api/v1/tasks/{task_id}/claim", h.requireUser(http.HandlerFunc(h.handleClaimTaskByID)))
	mux.Handle("POST /api/v1/tasks/{task_id}/run", h.requireUser(http.HandlerFunc(h.handleRunTaskByID)))
	mux.Handle("GET /api/v1/tasks/{task_id}/comments", h.requireUser(http.HandlerFunc(h.handleListTaskComments)))
	mux.Handle("POST /api/v1/tasks/{task_id}/comments/{comment_id}/read", h.requireUser(http.HandlerFunc(h.handleReadTaskMention)))
	mux.Handle("POST /api/v1/tasks/{task_id}/comments", h.requireUser(http.HandlerFunc(h.handlePostTaskComment)))
	mux.Handle("GET /api/v1/tasks/{task_id}/swarm", h.requireUser(http.HandlerFunc(h.handleGetTaskSwarm)))
	mux.Handle("POST /api/v1/tasks/{task_id}/swarm/steer", h.requireUser(http.HandlerFunc(h.handleSteerTaskSwarm)))
	mux.Handle("POST /api/v1/tasks/{task_id}/swarm/members", h.requireUser(http.HandlerFunc(h.handleAddTaskSwarmMember)))
	mux.Handle("PATCH /api/v1/tasks/{task_id}/swarm/members/{member_id}", h.requireUser(http.HandlerFunc(h.handleUpdateTaskSwarmMember)))
	mux.Handle("POST /api/v1/tasks/{task_id}/swarm/pause", h.requireUser(http.HandlerFunc(h.handlePauseTaskSwarm)))
	mux.Handle("POST /api/v1/tasks/{task_id}/swarm/resume", h.requireUser(http.HandlerFunc(h.handleResumeTaskSwarm)))
	mux.Handle("POST /api/v1/tasks/{task_id}/review", h.requireUser(http.HandlerFunc(h.handleReviewTask)))
}

func (h *Handler) handleListMentions(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	mentions, err := h.store.ListUnreadMentions(r.Context(), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mentions": mentions})
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	list, err := h.store.ListForUser(r.Context(), c.OrgID, c.UserID, c.IsAdmin)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": list})
}

func (h *Handler) handleCreate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body struct {
		Name          string         `json:"name"`
		Topic         string         `json:"topic"`
		Access        []access.Input `json:"access"`
		InitialAccess []access.Input `json:"initial_access"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	initialAccess := body.Access
	if initialAccess == nil {
		initialAccess = body.InitialAccess
	}
	created, err := h.store.Create(r.Context(), c.OrgID, c.UserID, body.Name, body.Topic, initialAccess)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	ch, err := h.store.GetForUser(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (h *Handler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	var patch UpdatePatch
	if err := decodeJSON(r, &patch); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.store.Update(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, patch)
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
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	if err := h.store.Delete(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleListMembers(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	members, err := h.store.ListMembers(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

func (h *Handler) handleListMessages(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}

	var beforeSeq int64
	if raw := r.URL.Query().Get("before_seq"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeError(w, errBadRequest("invalid before_seq"))
			return
		}
		beforeSeq = v
	}

	var limit int
	if raw := r.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, errBadRequest("invalid limit"))
			return
		}
		limit = v
	}

	parentMessageID := r.URL.Query().Get("parent_message_id")
	if parentMessageID != "" && !crypto.IsUUID(parentMessageID) {
		writeError(w, errBadRequest("invalid parent_message_id"))
		return
	}

	var (
		msgs    []ChannelMessage
		rootMsg *ChannelMessage
		hasMore bool
		lastSeq int64
		err     error
	)
	if parentMessageID != "" {
		msgs, hasMore, lastSeq, err = h.store.ListThreadReplies(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, parentMessageID, beforeSeq, limit)
		if err == nil {
			rootMsg, _ = h.store.GetChannelMessage(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, parentMessageID)
		}
	} else {
		msgs, hasMore, lastSeq, err = h.store.ListMessages(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, beforeSeq, limit)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	resp := map[string]any{
		"messages": msgs,
		"has_more": hasMore,
		"last_seq": lastSeq,
	}
	if rootMsg != nil {
		resp["root_message"] = rootMsg
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	var body struct {
		Body            string   `json:"body"`
		ClientMsgID     string   `json:"client_msg_id"`
		ParentMessageID string   `json:"parent_message_id"`
		AttachmentIDs   []string `json:"attachment_ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	msg, created, err := h.store.PostMessage(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, body.Body, body.ClientMsgID, body.ParentMessageID, body.AttachmentIDs)
	if err != nil {
		writeError(w, err)
		return
	}
	if created && msg != nil {
		mentionedIDs, mentionErr := h.store.RecordMentions(r.Context(), c.OrgID, id, msg.ID, c.UserID, msg.Body)
		if mentionErr != nil {
			slog.Warn("channel record mentions failed", "channel_id", id, "message_id", msg.ID, "err", mentionErr)
		} else if len(mentionedIDs) > 0 && h.mentionNotifier != nil {
			chName, _, _ := h.store.GetChannelMeta(r.Context(), c.OrgID, id)
			posted := *msg
			go func() {
				notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				h.mentionNotifier(notifyCtx, mentionedIDs, id, chName, posted)
			}()
		}
		// Invoke agentTrigger on explicit @mentions OR any reply message (so Tier-2
		// thread_subscriptions can route follow-ups without requiring @mention).
		if h.agentTrigger != nil && (strings.Contains(msg.Body, "@") || msg.ParentMessageID != nil) {
			ev := AgentTriggerEvent{
				OrgID:         c.OrgID,
				ChannelID:     id,
				CallerUserID:  c.UserID,
				CallerIsAdmin: c.IsAdmin,
				Message:       *msg,
			}
			go func() {
				h.agentTrigger(context.Background(), ev)
			}()
		}
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, msg)
}

func (h *Handler) handleUploadAttachment(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	if h.objects == nil {
		writeError(w, errInternal("object store is not configured"))
		return
	}
	if err := h.store.CheckPostPermission(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id); err != nil {
		writeError(w, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxAttachmentBytes+(1<<20))
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeError(w, errBadRequest("attachment exceeds 64 MiB limit"))
			return
		}
		writeError(w, errBadRequest("invalid multipart form"))
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, errBadRequest("file field is required"))
		return
	}
	defer file.Close()

	filename, ok := safeFilename(filepath.Base(header.Filename))
	if !ok {
		writeError(w, errBadRequest("bad filename"))
		return
	}
	contentType, err := safeContentType(header.Header.Get("Content-Type"))
	if err != nil {
		writeError(w, err)
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxAttachmentBytes+1))
	if err != nil {
		writeError(w, errBadRequest("failed to read attachment body"))
		return
	}
	if len(data) > MaxAttachmentBytes {
		writeError(w, errBadRequest("attachment exceeds 64 MiB limit"))
		return
	}

	objectID := crypto.UUIDv7()
	storageKey := channelAttachmentObjectKey(c.OrgID, id, objectID, filename)
	if err := h.objects.Put(r.Context(), storageKey, data, contentType); err != nil {
		writeError(w, errInternal("object store write failed"))
		return
	}

	att, err := h.store.CreateAttachment(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, filename, contentType, int64(len(data)), storageKey)
	if err != nil {
		_ = h.objects.Delete(r.Context(), storageKey)
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, att)
}

func (h *Handler) handleDownloadAttachment(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	attachmentID := r.PathValue("attachment_id")
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(attachmentID) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	if h.objects == nil {
		writeError(w, errInternal("object store is not configured"))
		return
	}
	att, storageKey, err := h.store.GetAttachment(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, attachmentID)
	if err != nil {
		writeError(w, err)
		return
	}

	rc, _, _, err := h.objects.GetStream(r.Context(), storageKey)
	if err != nil {
		if errors.Is(err, s3.ErrNotFound) {
			writeError(w, errNotFound("attachment not found"))
			return
		}
		writeError(w, errInternal("object store read failed"))
		return
	}
	defer rc.Close()

	ct, err := safeContentType(att.ContentType)
	if err != nil {
		ct = "application/octet-stream"
	}
	mode := "attachment"
	if isSafeInlineImage(ct) {
		mode = "inline"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", contentDisposition(att.Filename, mode))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func safeFilename(name string) (string, bool) {
	var b strings.Builder
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	cleaned := b.String()
	if cleaned == "" || len(cleaned) > 128 || strings.HasPrefix(cleaned, ".") {
		return "", false
	}
	return cleaned, true
}

func safeContentType(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "application/octet-stream", nil
	}
	if idx := strings.IndexByte(v, ';'); idx >= 0 {
		v = strings.TrimSpace(v[:idx])
	}
	if len(v) > 128 || !reMIME.MatchString(v) {
		return "", errBadRequest("bad content type")
	}
	return strings.ToLower(v), nil
}

func isSafeInlineImage(ct string) bool {
	switch ct {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	default:
		return false
	}
}

func contentDisposition(filename, mode string) string {
	if mode != "inline" {
		mode = "attachment"
	}
	var ascii strings.Builder
	for _, r := range filename {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, mode, ascii.String(), url.PathEscape(filename))
}

func channelAttachmentObjectKey(orgID, channelID, objectID, filename string) string {
	return fmt.Sprintf("channel_attachments/%s/%s/%s/%s", orgID, channelID, objectID, filename)
}

func (h *Handler) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	var body struct {
		Seq int64 `json:"seq"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.MarkRead(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, body.Seq); err != nil {
		writeError(w, err)
		return
	}
	notifyChannelMentions(r.Context(), h.store.pool, c.OrgID, []string{c.UserID})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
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
	if !errors.As(err, &apiErr) {
		slog.Error("channels api internal error", "err", err)
		apiErr = errInternal("internal server error")
	}
	writeJSON(w, apiErr.Status, map[string]any{
		"error": map[string]string{
			"code":    apiErr.Code,
			"message": apiErr.Message,
		},
	})
}
