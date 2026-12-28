package channels

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/crypto"
)

// Caller identifies the authenticated Member making a channels request.
type Caller struct {
	OrgID   string
	UserID  string
	IsAdmin bool
}

// CallerLookup resolves the authenticated caller from a request context.
type CallerLookup func(ctx context.Context) (Caller, bool)

// Handler exposes /api/v1/channels HTTP endpoints.
type Handler struct {
	store       *Store
	requireUser func(http.Handler) http.Handler
	caller      CallerLookup
}

// NewHandler creates a channels Handler.
func NewHandler(store *Store, requireUser func(http.Handler) http.Handler, caller CallerLookup) *Handler {
	return &Handler{
		store:       store,
		requireUser: requireUser,
		caller:      caller,
	}
}

// RegisterRoutes attaches all Channel CRUD, messaging, and read-marker endpoints.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/channels", h.requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("POST /api/v1/channels", h.requireUser(http.HandlerFunc(h.handleCreate)))
	mux.Handle("GET /api/v1/channels/{id}", h.requireUser(http.HandlerFunc(h.handleGet)))
	mux.Handle("PATCH /api/v1/channels/{id}", h.requireUser(http.HandlerFunc(h.handleUpdate)))
	mux.Handle("DELETE /api/v1/channels/{id}", h.requireUser(http.HandlerFunc(h.handleDelete)))
	mux.Handle("GET /api/v1/channels/{id}/messages", h.requireUser(http.HandlerFunc(h.handleListMessages)))
	mux.Handle("POST /api/v1/channels/{id}/messages", h.requireUser(http.HandlerFunc(h.handlePostMessage)))
	mux.Handle("POST /api/v1/channels/{id}/read", h.requireUser(http.HandlerFunc(h.handleMarkRead)))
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
		hasMore bool
		lastSeq int64
		err     error
	)
	if parentMessageID != "" {
		msgs, hasMore, lastSeq, err = h.store.ListThreadReplies(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, parentMessageID, beforeSeq, limit)
	} else {
		msgs, hasMore, lastSeq, err = h.store.ListMessages(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, beforeSeq, limit)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"has_more": hasMore,
		"last_seq": lastSeq,
	})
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
		Body            string `json:"body"`
		ClientMsgID     string `json:"client_msg_id"`
		ParentMessageID string `json:"parent_message_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	msg, created, err := h.store.PostMessage(r.Context(), c.OrgID, c.UserID, c.IsAdmin, id, body.Body, body.ClientMsgID, body.ParentMessageID)
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, msg)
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
