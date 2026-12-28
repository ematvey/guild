package channels

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"guild.dev/server/pkg/crypto"
)

// TaskRunEvent describes a Channel task triggered to run with an org Work Profile.
type TaskRunEvent struct {
	OrgID         string
	ChannelID     string
	CallerUserID  string
	CallerIsAdmin bool
	Profile       ProfileCandidate
	Task          ChannelTask
}

// TaskRunner is invoked asynchronously to execute a claimed Channel task using a Work Profile.
type TaskRunner func(ctx context.Context, ev TaskRunEvent)

func (h *Handler) handleListTasks(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	if !crypto.IsUUID(channelID) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	tasks, err := h.store.ListTasks(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (h *Handler) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	if !crypto.IsUUID(channelID) {
		writeError(w, errBadRequest("invalid channel id"))
		return
	}
	var in CreateTaskInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	task, err := h.store.CreateTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

func (h *Handler) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	var patch UpdateTaskPatch
	if err := decodeJSON(r, &patch); err != nil {
		writeError(w, err)
		return
	}
	task, err := h.store.UpdateTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, taskID, patch)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (h *Handler) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	if err := h.store.DeleteTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, taskID); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleClaimTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	var in ClaimTaskInput
	if err := decodeOptionalJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	task, err := h.store.ClaimTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, taskID, in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (h *Handler) handleRunTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	if h.taskRunner == nil {
		writeError(w, &APIError{
			Status:  http.StatusServiceUnavailable,
			Code:    "unavailable",
			Message: "task runner is not configured",
		})
		return
	}
	var body struct {
		ProfileSlug          string `json:"profile_slug"`
		ExpectedClaimVersion *int64 `json:"expected_claim_version"`
	}
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}

	if err := h.store.CheckPostPermission(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID); err != nil {
		writeError(w, err)
		return
	}

	task, err := h.store.GetTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, taskID)
	if err != nil {
		writeError(w, err)
		return
	}

	var prof *ProfileCandidate
	if slug := strings.TrimSpace(body.ProfileSlug); slug != "" {
		prof, err = h.store.LookupProfile(r.Context(), c.OrgID, "", slug)
	} else if task.AssigneeType != nil && *task.AssigneeType == "profile" && task.AssigneeID != nil && *task.AssigneeID != "" {
		prof, err = h.store.LookupProfile(r.Context(), c.OrgID, *task.AssigneeID, "")
	} else {
		writeError(w, errBadRequest("task has no assigned profile and no profile_slug was provided"))
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}

	switch task.Status {
	case "queued":
		claimed, err := h.store.ClaimTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID, taskID, ClaimTaskInput{
			ClaimedByType:        "profile",
			ClaimedByID:          prof.ID,
			ExpectedClaimVersion: body.ExpectedClaimVersion,
		})
		if err != nil {
			writeError(w, err)
			return
		}
		task = claimed
	case "in_progress":
		if body.ExpectedClaimVersion != nil && task.ClaimVersion != *body.ExpectedClaimVersion {
			writeError(w, errConflict("claim_version_mismatch", "task was modified concurrently"))
			return
		}
	default:
		writeError(w, errConflict("task_not_runnable", "task must be queued or in_progress to run"))
		return
	}

	ev := TaskRunEvent{
		OrgID:         c.OrgID,
		ChannelID:     channelID,
		CallerUserID:  c.UserID,
		CallerIsAdmin: c.IsAdmin,
		Profile:       *prof,
		Task:          *task,
	}
	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), DefaultAgentRunTimeout)
		defer cancel()
		h.taskRunner(runCtx, ev)
	}()

	writeJSON(w, http.StatusAccepted, task)
}

func decodeOptionalJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(out)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return errBadRequest("invalid JSON body")
	}
	return nil
}
