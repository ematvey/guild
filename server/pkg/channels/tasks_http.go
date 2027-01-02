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

// TaskRunEvent describes a task triggered to run with an org Work Profile.
type TaskRunEvent struct {
	OrgID         string
	ChannelID     string
	CallerUserID  string
	CallerIsAdmin bool
	Profile       ProfileCandidate
	Task          ChannelTask
}

// TaskRunner is invoked asynchronously to execute a claimed task using a Work Profile.
type TaskRunner func(ctx context.Context, ev TaskRunEvent)

// TaskCommentTriggerEvent describes a newly posted human comment on a Task that may mention an org Work Profile.
type TaskCommentTriggerEvent struct {
	OrgID         string
	TaskID        string
	CallerUserID  string
	CallerIsAdmin bool
	Comment       TaskComment
}

// TaskCommentTrigger is invoked asynchronously after a new human task comment is persisted.
type TaskCommentTrigger func(ctx context.Context, ev TaskCommentTriggerEvent)

func parseQueryBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func (h *Handler) handleListAllTasks(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	q := r.URL.Query()
	boardID := strings.TrimSpace(q.Get("board_id"))
	if boardID != "" && !crypto.IsUUID(boardID) {
		board, err := h.store.GetBoard(r.Context(), c.OrgID, boardID)
		if err != nil {
			writeError(w, errBadRequest("invalid board_id"))
			return
		}
		boardID = board.ID
	}
	filter := ListTasksFilter{
		BoardID:     boardID,
		ChannelID:   strings.TrimSpace(q.Get("channel_id")),
		ProjectID:   strings.TrimSpace(q.Get("project_id")),
		Status:      strings.TrimSpace(q.Get("status")),
		AssigneeID:  strings.TrimSpace(q.Get("assignee_id")),
		Mine:        parseQueryBool(q.Get("mine")),
		NeedsReview: parseQueryBool(q.Get("needs_review")),
	}
	tasks, err := h.store.ListVisibleTasks(r.Context(), c.OrgID, c.UserID, c.IsAdmin, filter)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (h *Handler) handleCreateTopLevelTask(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var in CreateTaskInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	in.ChatID = nil
	task, err := h.store.CreateTask(r.Context(), c.OrgID, c.UserID, c.IsAdmin, "", in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, task)
}

func (h *Handler) handleGetTaskByID(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, http.StatusOK, task)
}

func (h *Handler) handleUpdateTaskByID(w http.ResponseWriter, r *http.Request) {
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
	var patch UpdateTaskPatch
	if err := decodeJSON(r, &patch); err != nil {
		writeError(w, err)
		return
	}
	patch.ChatID = nil
	patch.ClearChat = false
	task, err := h.store.UpdateTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, patch)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (h *Handler) handleDeleteTaskByID(w http.ResponseWriter, r *http.Request) {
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
	if err := h.store.DeleteTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleClaimTaskByID(w http.ResponseWriter, r *http.Request) {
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
	var in ClaimTaskInput
	if err := decodeOptionalJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	in.ChatID = nil
	task, err := h.store.ClaimTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, in)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

type rosterDispatcher interface {
	DispatchRoster(ctx context.Context, ev TaskRunEvent, swarm AgentSwarm)
}

type assignedInstanceDispatcher interface {
	DispatchAssignedInstance(ctx context.Context, ev TaskRunEvent)
}

func (h *Handler) dispatchManualSwarmTask(w http.ResponseWriter, r *http.Request, c Caller, task *ChannelTask, expectedClaimVersion *int64) {
	if task.SwarmInstanceID != nil && crypto.IsUUID(*task.SwarmInstanceID) {
		instanceID := strings.TrimSpace(*task.SwarmInstanceID)
		meta, mErr := h.store.CheckSwarmInstanceAccess(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, true)
		if mErr == nil && meta != nil && meta.EndedAt == nil {
			inst, iErr := h.store.GetSwarmInstanceInternal(r.Context(), c.OrgID, instanceID, SwarmPeerQuery{IncludeDormant: true})
			if iErr == nil && inst != nil && len(inst.Peers) > 0 {
				if !c.IsAdmin && meta.TeamID != "" && !h.store.inTeam(r.Context(), c.OrgID, c.UserID, meta.TeamID) {
					writeError(w, errForbidden("Swarm team membership required."))
					return
				}
				for _, peer := range inst.Peers {
					if peer.Status == SwarmStatusDone {
						continue
					}
					if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, peer.ProfileID, ""); err != nil {
						writeError(w, err)
						return
					}
				}
				if expectedClaimVersion != nil && task.ClaimVersion != *expectedClaimVersion {
					writeError(w, errConflict("claim_version_mismatch", "task was modified concurrently"))
					return
				}
				ev := TaskRunEvent{OrgID: c.OrgID, ChannelID: derefStr(task.ChannelID), CallerUserID: c.UserID, CallerIsAdmin: c.IsAdmin, Task: *task}
				if aid, ok := h.swarmDispatcher.(assignedInstanceDispatcher); ok {
					go func() {
						aid.DispatchAssignedInstance(context.Background(), ev)
					}()
				}
				writeJSON(w, http.StatusAccepted, task)
				return
			}
		}
	}

	if task.AssigneeID == nil || strings.TrimSpace(*task.AssigneeID) == "" {
		writeError(w, errNotFound("swarm not found"))
		return
	}
	assignedSwarm, err := h.store.GetAgentSwarm(r.Context(), c.OrgID, strings.TrimSpace(*task.AssigneeID))
	if err != nil {
		writeError(w, err)
		return
	}
	if !c.IsAdmin && !h.store.inTeam(r.Context(), c.OrgID, c.UserID, assignedSwarm.TeamID) {
		writeError(w, errForbidden("Swarm team membership required."))
		return
	}
	if len(assignedSwarm.ParticipantProfileIDs) < 2 {
		writeError(w, errBadRequest("A swarm needs two participants."))
		return
	}
	for _, pid := range assignedSwarm.ParticipantProfileIDs {
		if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
			writeError(w, err)
			return
		}
	}
	if expectedClaimVersion != nil && task.ClaimVersion != *expectedClaimVersion {
		writeError(w, errConflict("claim_version_mismatch", "task was modified concurrently"))
		return
	}
	h.dispatchManualTaskRun(TaskRunEvent{OrgID: c.OrgID, ChannelID: derefStr(task.ChannelID), CallerUserID: c.UserID, CallerIsAdmin: c.IsAdmin, Task: *task}, assignedSwarm)
	writeJSON(w, http.StatusAccepted, task)
}

func (h *Handler) dispatchManualTaskRun(ev TaskRunEvent, swarm *AgentSwarm) {
	if swarm != nil {
		if sld, ok := h.swarmDispatcher.(rosterDispatcher); ok {
			swarmCopy := *swarm
			go func() {
				sld.DispatchRoster(context.Background(), ev, swarmCopy)
			}()
			return
		}
		return
	}
	if h.taskRunner != nil {
		go func() {
			h.taskRunner(context.Background(), ev)
		}()
	}
}

func (h *Handler) handleRunTaskByID(w http.ResponseWriter, r *http.Request) {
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
	if h.taskRunner == nil && h.swarmDispatcher == nil {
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

	task, err := h.store.GetTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.CheckTaskWritePermission(r.Context(), c.OrgID, c.UserID, c.IsAdmin, task); err != nil {
		writeError(w, err)
		return
	}

	var prof *ProfileCandidate
	var assignedSwarm *AgentSwarm
	if slug := strings.TrimSpace(body.ProfileSlug); slug != "" {
		if h.taskRunner == nil {
			writeError(w, &APIError{
				Status:  http.StatusServiceUnavailable,
				Code:    "unavailable",
				Message: "task runner is not configured",
			})
			return
		}
		prof, err = h.store.LookupProfile(r.Context(), c.OrgID, "", slug)
	} else if task.AssigneeType != nil && *task.AssigneeType == "profile" && task.AssigneeID != nil && *task.AssigneeID != "" {
		if h.taskRunner == nil {
			writeError(w, &APIError{
				Status:  http.StatusServiceUnavailable,
				Code:    "unavailable",
				Message: "task runner is not configured",
			})
			return
		}
		prof, err = h.store.LookupProfile(r.Context(), c.OrgID, *task.AssigneeID, "")
	} else if task.AssigneeType != nil && *task.AssigneeType == "swarm" && ((task.AssigneeID != nil && strings.TrimSpace(*task.AssigneeID) != "") || (task.SwarmInstanceID != nil && crypto.IsUUID(*task.SwarmInstanceID))) {
		h.dispatchManualSwarmTask(w, r, c, task, body.ExpectedClaimVersion)
		return
	} else {
		writeError(w, errBadRequest("task has no assigned profile or swarm and no profile_slug was provided"))
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, prof.ID, ""); err != nil {
		writeError(w, err)
		return
	}

	switch task.Status {
	case "queued":
		claimed, err := h.store.ClaimTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, ClaimTaskInput{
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
		ChannelID:     derefStr(task.ChannelID),
		CallerUserID:  c.UserID,
		CallerIsAdmin: c.IsAdmin,
		Profile:       *prof,
		Task:          *task,
	}
	h.dispatchManualTaskRun(ev, assignedSwarm)

	writeJSON(w, http.StatusAccepted, task)
}

func (h *Handler) handleListBoardStatuses(w http.ResponseWriter, r *http.Request) {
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
	if ok, err := h.store.CanAccess(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID); err != nil {
		writeError(w, err)
		return
	} else if !ok {
		writeError(w, errNotFound("channel not found"))
		return
	}
	statuses, err := h.store.ListBoardStatuses(r.Context(), c.OrgID, channelID, "")
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"statuses": statuses})
}

func (h *Handler) handleUpsertBoardStatus(w http.ResponseWriter, r *http.Request) {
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
	ch, err := h.store.GetForUser(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID)
	if err != nil {
		writeError(w, err)
		return
	}
	if ch.Archived {
		writeError(w, errBadRequest("channel is archived"))
		return
	}
	if !c.IsAdmin && ch.OwnerUserID != c.UserID {
		writeError(w, errForbidden("only the channel owner or an organization admin can manage board statuses"))
		return
	}
	var in UpsertBoardStatusInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	if len(in.WorkflowRules) > 0 && !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can configure workflow rules"))
		return
	}
	if err := h.store.ValidateBoardStatusProfiles(r.Context(), c.OrgID, c.UserID, c.IsAdmin, in); err != nil {
		writeError(w, err)
		return
	}
	st, err := h.store.UpsertBoardStatus(r.Context(), c.OrgID, channelID, "", in)
	if err != nil {
		writeError(w, err)
		return
	}
	statuses, _ := h.store.ListBoardStatuses(r.Context(), c.OrgID, channelID, "")
	writeJSON(w, http.StatusOK, map[string]any{"status": st, "statuses": statuses})
}

func (h *Handler) handleDeleteBoardStatus(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	channelID := r.PathValue("id")
	slug := strings.TrimSpace(r.PathValue("slug"))
	if !crypto.IsUUID(channelID) || slug == "" {
		writeError(w, errBadRequest("invalid channel id or status slug"))
		return
	}
	ch, err := h.store.GetForUser(r.Context(), c.OrgID, c.UserID, c.IsAdmin, channelID)
	if err != nil {
		writeError(w, err)
		return
	}
	if ch.Archived {
		writeError(w, errBadRequest("channel is archived"))
		return
	}
	if !c.IsAdmin && ch.OwnerUserID != c.UserID {
		writeError(w, errForbidden("only the channel owner or an organization admin can manage board statuses"))
		return
	}
	if err := h.store.DeleteBoardStatus(r.Context(), c.OrgID, channelID, "", slug); err != nil {
		writeError(w, err)
		return
	}
	statuses, _ := h.store.ListBoardStatuses(r.Context(), c.OrgID, channelID, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "statuses": statuses})
}

func (h *Handler) handleListTaskComments(w http.ResponseWriter, r *http.Request) {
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
	includeDMs := parseQueryBool(r.URL.Query().Get("include_dms"))
	comments, err := h.store.ListTaskCommentsFiltered(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, includeDMs)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": comments})
}

func (h *Handler) handlePostTaskComment(w http.ResponseWriter, r *http.Request) {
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
		Body            string `json:"body"`
		ParentCommentID string `json:"parent_comment_id,omitempty"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	comment, err := h.store.PostTaskCommentThreaded(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, body.Body, body.ParentCommentID)
	if err != nil {
		writeError(w, err)
		return
	}
	if h.taskCommentTrigger != nil {
		ev := TaskCommentTriggerEvent{
			OrgID:         c.OrgID,
			TaskID:        taskID,
			CallerUserID:  c.UserID,
			CallerIsAdmin: c.IsAdmin,
			Comment:       comment,
		}
		go func() {
			h.taskCommentTrigger(context.Background(), ev)
		}()
	}
	writeJSON(w, http.StatusCreated, comment)
}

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
	in.ChatID = nil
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
	patch.ChatID = nil
	patch.ClearChat = false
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
	in.ChatID = nil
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
	if h.taskRunner == nil && h.swarmDispatcher == nil {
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
	var assignedSwarm *AgentSwarm
	if slug := strings.TrimSpace(body.ProfileSlug); slug != "" {
		if h.taskRunner == nil {
			writeError(w, &APIError{
				Status:  http.StatusServiceUnavailable,
				Code:    "unavailable",
				Message: "task runner is not configured",
			})
			return
		}
		prof, err = h.store.LookupProfile(r.Context(), c.OrgID, "", slug)
	} else if task.AssigneeType != nil && *task.AssigneeType == "profile" && task.AssigneeID != nil && *task.AssigneeID != "" {
		if h.taskRunner == nil {
			writeError(w, &APIError{
				Status:  http.StatusServiceUnavailable,
				Code:    "unavailable",
				Message: "task runner is not configured",
			})
			return
		}
		prof, err = h.store.LookupProfile(r.Context(), c.OrgID, *task.AssigneeID, "")
	} else if task.AssigneeType != nil && *task.AssigneeType == "swarm" && ((task.AssigneeID != nil && strings.TrimSpace(*task.AssigneeID) != "") || (task.SwarmInstanceID != nil && crypto.IsUUID(*task.SwarmInstanceID))) {
		h.dispatchManualSwarmTask(w, r, c, task, body.ExpectedClaimVersion)
		return
	} else {
		writeError(w, errBadRequest("task has no assigned profile or swarm and no profile_slug was provided"))
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, prof.ID, ""); err != nil {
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
	h.dispatchManualTaskRun(ev, assignedSwarm)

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
