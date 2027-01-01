package channels

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"guild.dev/server/pkg/crypto"
)

func (h *Handler) handleGetTaskSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid task id"))
		return
	}
	state, err := h.store.GetTaskSwarm(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID)
	if err != nil {
		writeError(w, err)
		return
	}
	if r.URL.Query().Get("usage") == "1" {
		var usage json.RawMessage
		err = h.store.pool.QueryRow(r.Context(), `WITH peers AS (
 SELECT DISTINCT m.chat_id FROM task_swarm_members m JOIN chats c ON c.id=m.chat_id AND c.org_id=m.org_id
 WHERE m.org_id=$1 AND m.task_id=$2 AND c.internal
 ), u AS (
 SELECT count(*) calls, bool_and(token_known) known,sum(input_tokens) inputs,sum(output_tokens) outputs,sum(cached_tokens) cached,sum(cost_usd) cost
 FROM usage_events WHERE org_id=$1 AND chat_id IN (SELECT chat_id FROM peers)
 ) SELECT json_build_object('model_calls',calls,'input_tokens',CASE WHEN known THEN inputs END,
 'output_tokens',CASE WHEN known THEN outputs END,'cached_tokens',cached,'cost_usd',nullif(cost,0),
 'tool_calls',(SELECT count(*) FROM thread_events WHERE chat_id IN(SELECT chat_id FROM peers) AND type='tool_result')) FROM u`, c.OrgID, taskID).Scan(&usage)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			TaskSwarmState
			Usage json.RawMessage `json:"usage"`
		}{state, usage})
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (h *Handler) handleAddTaskSwarmMember(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid task id"))
		return
	}
	task, err := h.store.GetTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.CheckTaskWritePermission(r.Context(), c.OrgID, c.UserID, c.IsAdmin, task); err != nil {
		writeError(w, err)
		return
	}

	var body struct {
		AddSwarmMemberInput
		Start *bool `json:"start,omitempty"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	// Strip chat_id from public HTTP input so callers cannot attach arbitrary
	// chats or mutate chats.title on another user's thread.
	body.ChatID = ""
	body.Role = SwarmRoleWorker
	body.CallerUserID = c.UserID
	body.CallerIsAdmin = c.IsAdmin
	if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, body.ProfileID, body.ProfileSlug); err != nil {
		writeError(w, err)
		return
	}
	member, err := h.store.AddSwarmMember(r.Context(), c.OrgID, taskID, body.AddSwarmMemberInput)
	if err != nil {
		writeError(w, err)
		return
	}

	shouldStart := strings.TrimSpace(member.Brief) != ""
	if body.Start != nil {
		shouldStart = *body.Start
	}
	if shouldStart && h.swarmDispatcher != nil {
		go h.swarmDispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
			OrgID:          c.OrgID,
			TaskID:         taskID,
			MemberID:       member.ID,
			CallerUserID:   c.UserID,
			CallerIsAdmin:  c.IsAdmin,
			TriggerSummary: "Added to task swarm by a team member.",
			PostFinalText:  true,
		})
	}
	writeJSON(w, http.StatusCreated, member)
}

func (h *Handler) handleUpdateTaskSwarmMember(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	taskID := r.PathValue("task_id")
	memberID := r.PathValue("member_id")
	if !crypto.IsUUID(taskID) || !crypto.IsUUID(memberID) {
		writeError(w, errBadRequest("invalid task or member id"))
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	targetStatus := strings.TrimSpace(body.Status)
	updated, wakeups, err := h.store.SetSwarmMemberStatusWithWakeups(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, memberID, targetStatus)
	if err != nil {
		writeError(w, err)
		return
	}
	if targetStatus == SwarmStatusIdle && h.swarmDispatcher != nil {
		for _, w := range wakeups {
			note := strings.TrimSpace(w.Note)
			if note == "" {
				note = "Swarm member resumed after being paused. Continue your work on the task."
			}
			go h.swarmDispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
				OrgID:          c.OrgID,
				TaskID:         taskID,
				MemberID:       w.MemberID,
				CallerUserID:   c.UserID,
				CallerIsAdmin:  c.IsAdmin,
				TriggerSummary: note,
				PostFinalText:  true,
			})
		}
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) handlePauseTaskSwarm(w http.ResponseWriter, r *http.Request) {
	h.setTaskSwarmPaused(w, r, true)
}

func (h *Handler) handleResumeTaskSwarm(w http.ResponseWriter, r *http.Request) {
	h.setTaskSwarmPaused(w, r, false)
}

func (h *Handler) setTaskSwarmPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid task id"))
		return
	}
	state, wakeups, err := h.store.SetTaskSwarmPausedWithWakeups(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, paused)
	if err != nil {
		writeError(w, err)
		return
	}
	if !paused && h.swarmDispatcher != nil {
		for _, w := range wakeups {
			note := strings.TrimSpace(w.Note)
			if note == "" {
				note = "Swarm resumed after being paused. Continue your work on the task."
			}
			go h.swarmDispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
				OrgID:          c.OrgID,
				TaskID:         taskID,
				MemberID:       w.MemberID,
				CallerUserID:   c.UserID,
				CallerIsAdmin:  c.IsAdmin,
				TriggerSummary: note,
				PostFinalText:  true,
			})
		}
	}
	writeJSON(w, http.StatusOK, state)
}

// handleReviewTask provides explicit Approve & Complete / Request Changes sign-off on a Task.
func (h *Handler) handleReviewTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	taskID := r.PathValue("task_id")
	if !crypto.IsUUID(taskID) {
		writeError(w, errBadRequest("invalid task id"))
		return
	}
	var body struct {
		Action       string `json:"action"` // "approve" | "request_changes"
		Feedback     string `json:"feedback"`
		Revision     *int64 `json:"revision"`
		AssignmentID string `json:"assignment_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(body.Action))
	if body.AssignmentID != "" && (action != "request_changes" || !crypto.IsUUID(body.AssignmentID)) {
		writeError(w, errBadRequest("invalid assignment"))
		return
	}
	switch action {
	case "approve":
		doneStatus := "done"
		updated, err := h.store.UpdateTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, UpdateTaskPatch{
			Status: &doneStatus, ReviewAction: action, ReviewRevision: body.Revision, ReviewFeedback: strings.TrimSpace(body.Feedback),
		})
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)

	case "request_changes":
		feedback := strings.TrimSpace(body.Feedback)
		if feedback == "" {
			writeError(w, errBadRequest("feedback is required when requesting changes"))
			return
		}
		comment := TaskComment{TaskID: taskID, AuthorUserID: &c.UserID, Body: "Changes requested: " + feedback}
		inProgress := "in_progress"
		updated, err := h.store.UpdateTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, UpdateTaskPatch{
			Status: &inProgress, ReviewAction: action, ReviewRevision: body.Revision, ReviewFeedback: feedback, ReviewAssignmentID: body.AssignmentID,
		})
		if err != nil {
			writeError(w, err)
			return
		}
		if h.taskCommentTrigger != nil {
			go h.taskCommentTrigger(context.Background(), TaskCommentTriggerEvent{
				OrgID:         c.OrgID,
				TaskID:        taskID,
				CallerUserID:  c.UserID,
				CallerIsAdmin: c.IsAdmin,
				Comment:       comment,
			})
		}
		writeJSON(w, http.StatusOK, updated)

	default:
		writeError(w, errBadRequest("action must be 'approve' or 'request_changes'"))
	}
}
