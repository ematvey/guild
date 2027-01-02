package channels

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"guild.dev/server/pkg/crypto"
)

// RegisterSwarmRoutes attaches top-level /api/v1/swarms and unified
// /api/v1/swarm-instances endpoints.
func (h *Handler) RegisterSwarmRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/swarm-instances", h.requireUser(http.HandlerFunc(h.handleListSwarmInstances)))
	mux.Handle("POST /api/v1/swarm-instances", h.requireUser(http.HandlerFunc(h.handleCreateAdHocSwarmInstance)))
	mux.Handle("GET /api/v1/swarm-instances/{instanceID}", h.requireUser(http.HandlerFunc(h.handleGetSwarmInstance)))
	mux.Handle("PATCH /api/v1/swarm-instances/{instanceID}", h.requireUser(http.HandlerFunc(h.handleUpdateSwarmInstance)))
	mux.Handle("GET /api/v1/swarm-instances/{instanceID}/file", h.requireUser(http.HandlerFunc(h.readSwarmFile)))
	mux.Handle("POST /api/v1/swarms/{swarmID}/start", h.requireUser(http.HandlerFunc(h.handleStartDirectSwarm)))
	mux.Handle("POST /api/v1/swarm-instances/{instanceID}/messages", h.requireUser(http.HandlerFunc(h.handlePostSwarmInstanceMessage)))
	mux.Handle("POST /api/v1/swarm-instances/{instanceID}/peers", h.requireUser(http.HandlerFunc(h.handleAddSwarmInstancePeer)))
	mux.Handle("PATCH /api/v1/swarm-instances/{instanceID}/peers/{peerID}", h.requireUser(http.HandlerFunc(h.handleUpdateSwarmInstancePeer)))
	mux.Handle("DELETE /api/v1/swarm-instances/{instanceID}/peers/{peerID}", h.requireUser(http.HandlerFunc(h.handleRetireSwarmInstancePeer)))
	mux.Handle("POST /api/v1/swarm-instances/{instanceID}/save-template", h.requireUser(http.HandlerFunc(h.handleSaveSwarmInstanceAsTemplate)))
	mux.Handle("POST /api/v1/swarm-instances/{instanceID}/pause", h.requireUser(http.HandlerFunc(h.handlePauseSwarmInstance)))
	mux.Handle("POST /api/v1/swarm-instances/{instanceID}/resume", h.requireUser(http.HandlerFunc(h.handleResumeSwarmInstance)))
	mux.Handle("POST /api/v1/swarm-instances/{instanceID}/end", h.requireUser(http.HandlerFunc(h.handleEndDirectSwarm)))

	mux.Handle("GET /api/v1/swarms", h.requireUser(http.HandlerFunc(h.handleListSwarms)))
	mux.Handle("POST /api/v1/swarms", h.requireUser(http.HandlerFunc(h.handleCreateSwarm)))
	mux.Handle("GET /api/v1/swarms/{swarmID}", h.requireUser(http.HandlerFunc(h.handleGetSwarm)))
	mux.Handle("PATCH /api/v1/swarms/{swarmID}", h.requireUser(http.HandlerFunc(h.handleUpdateSwarm)))
	mux.Handle("DELETE /api/v1/swarms/{swarmID}", h.requireUser(http.HandlerFunc(h.handleDeleteSwarm)))
}

func (h *Handler) handleListSwarmInstances(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instances, err := h.store.ListVisibleSwarmInstances(r.Context(), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": instances})
}

func (h *Handler) handleCreateAdHocSwarmInstance(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body CreateAdHocSwarmInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	inst, shouldDispatch, err := h.store.CreateAdHocSwarmInstance(r.Context(), c.OrgID, c.UserID, c.IsAdmin, body)
	if err != nil {
		writeError(w, err)
		return
	}
	if shouldDispatch && h.swarmDispatcher != nil {
		go h.swarmDispatcher.RunPendingPeers(c.OrgID, inst.ID)
	}
	writeJSON(w, http.StatusCreated, inst)
}

func (h *Handler) handleUpdateSwarmInstance(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	var body UpdateSwarmInstanceInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.store.UpdateSwarmInstance(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func parseSwarmPeerQuery(r *http.Request) SwarmPeerQuery {
	q := r.URL.Query()
	var pq SwarmPeerQuery
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			pq.Limit = n
		}
	}
	pq.IncludeDormant = parseQueryBool(q.Get("include_dormant"))
	return pq
}

func (h *Handler) handleGetSwarmInstance(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	inst, err := h.store.GetSwarmInstance(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, parseSwarmPeerQuery(r))
	if err != nil {
		writeError(w, err)
		return
	}
	if r.URL.Query().Get("usage") == "1" {
		usage, uerr := h.store.GetSwarmInstanceUsage(r.Context(), c.OrgID, instanceID)
		if uerr != nil {
			writeError(w, uerr)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			*SwarmInstance
			Usage json.RawMessage `json:"usage"`
		}{inst, usage})
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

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
	inst, err := h.store.GetTaskSwarmInstance(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, parseSwarmPeerQuery(r))
	if err != nil {
		writeError(w, err)
		return
	}
	if inst == nil {
		writeJSON(w, http.StatusOK, map[string]any{"task_id": taskID, "peers": []SwarmPeer{}, "posts": []SwarmPost{}, "total_peers": 0, "dormant_count": 0})
		return
	}
	if r.URL.Query().Get("usage") == "1" {
		usage, uerr := h.store.GetSwarmInstanceUsage(r.Context(), c.OrgID, inst.ID)
		if uerr != nil {
			writeError(w, uerr)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			*SwarmInstance
			Usage json.RawMessage `json:"usage"`
		}{inst, usage})
		return
	}
	writeJSON(w, http.StatusOK, inst)
}

func (h *Handler) handleStartDirectSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		return
	}
	if h.swarmDispatcher == nil {
		writeError(w, errBadRequest("Swarm execution unavailable."))
		return
	}
	var in struct {
		Body         string  `json:"body"`
		TaskID       string  `json:"task_id"`
		Label        *string `json:"label,omitempty"`
		Instructions *string `json:"instructions,omitempty"`
		MachinePool  *string `json:"machine_pool,omitempty"`
	}
	if decodeJSON(r, &in) != nil || strings.TrimSpace(in.Body) == "" {
		writeError(w, errBadRequest("Enter a message."))
		return
	}
	id, err := h.store.StartDirectSwarmWithOptions(r.Context(), c.OrgID, c.UserID, c.IsAdmin, r.PathValue("swarmID"), in.Body, in.TaskID, DirectSwarmStartOptions{
		Label:        in.Label,
		Instructions: in.Instructions,
		MachinePool:  in.MachinePool,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	go h.swarmDispatcher.RunPendingPeers(c.OrgID, id)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
}

func (h *Handler) handlePostSwarmInstanceMessage(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		return
	}
	if h.swarmDispatcher == nil {
		writeError(w, errBadRequest("Swarm execution unavailable."))
		return
	}
	var in struct {
		Body      string `json:"body"`
		TaskID    string `json:"task_id"`
		ProfileID string `json:"add_profile_id"`
	}
	if decodeJSON(r, &in) != nil || strings.TrimSpace(in.Body) == "" {
		writeError(w, errBadRequest("Enter a message."))
		return
	}
	instanceID := r.PathValue("instanceID")
	post, err := h.store.PostHumanSwarmMessage(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, in.Body, in.TaskID, in.ProfileID)
	if err != nil {
		writeError(w, err)
		return
	}
	go func() {
		h.swarmDispatcher.DeliverLivePeerPost(context.Background(), c.OrgID, instanceID, post)
		h.swarmDispatcher.RunPendingPeers(c.OrgID, instanceID)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"id": instanceID, "post": post})
}

func (h *Handler) handleAddSwarmInstancePeer(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	if _, err := h.store.CheckSwarmInstanceAccess(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, true); err != nil {
		writeError(w, err)
		return
	}
	var raw json.RawMessage
	if err := decodeJSON(r, &raw); err != nil {
		writeError(w, err)
		return
	}
	var in AddSwarmPeerInput
	if err := json.Unmarshal(raw, &in); err != nil {
		writeError(w, errBadRequest("invalid json body"))
		return
	}
	var opts struct {
		Start *bool `json:"start,omitempty"`
	}
	if err := json.Unmarshal(raw, &opts); err != nil {
		writeError(w, errBadRequest("invalid json body"))
		return
	}
	if in.hasProfileRef() {
		if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, in.ProfileID, in.ProfileSlug); err != nil {
			writeError(w, err)
			return
		}
	}
	shouldStart := strings.TrimSpace(in.Brief) != ""
	if opts.Start != nil {
		shouldStart = *opts.Start
	}
	in.CallerUserID = c.UserID
	in.CallerIsAdmin = c.IsAdmin
	in.Start = shouldStart

	peer, err := h.store.AddSwarmPeer(r.Context(), c.OrgID, instanceID, in)
	if err != nil {
		writeError(w, err)
		return
	}
	if shouldStart && h.swarmDispatcher != nil {
		go h.swarmDispatcher.RunPendingPeers(c.OrgID, instanceID)
	}
	writeJSON(w, http.StatusCreated, peer)
}

func (h *Handler) handleUpdateSwarmInstancePeer(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	peerID := r.PathValue("peerID")
	var body UpdateSwarmPeerInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	updated, shouldDispatch, err := h.store.UpdateSwarmPeer(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, peerID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	if shouldDispatch && h.swarmDispatcher != nil {
		go h.swarmDispatcher.RunPendingPeers(c.OrgID, instanceID)
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) handleRetireSwarmInstancePeer(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	peerID := r.PathValue("peerID")
	retired, err := h.store.RetireSwarmPeer(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, peerID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, retired)
}

func (h *Handler) handleSaveSwarmInstanceAsTemplate(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	var body SaveSwarmInstanceAsTemplateInput
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeError(w, errBadRequest("invalid JSON body"))
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeError(w, errBadRequest("invalid JSON body"))
				return
			}
		}
	}
	created, err := h.store.SaveSwarmInstanceAsTemplate(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"swarm": created})
}

func (h *Handler) handlePauseSwarmInstance(w http.ResponseWriter, r *http.Request) {
	h.setSwarmInstancePaused(w, r, true)
}

func (h *Handler) handleResumeSwarmInstance(w http.ResponseWriter, r *http.Request) {
	h.setSwarmInstancePaused(w, r, false)
}

func (h *Handler) setSwarmInstancePaused(w http.ResponseWriter, r *http.Request, paused bool) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	instanceID := r.PathValue("instanceID")
	inst, shouldDispatch, err := h.store.SetSwarmInstancePaused(r.Context(), c.OrgID, c.UserID, c.IsAdmin, instanceID, paused)
	if err != nil {
		writeError(w, err)
		return
	}
	if !paused && shouldDispatch && h.swarmDispatcher != nil {
		go h.swarmDispatcher.RunPendingPeers(c.OrgID, instanceID)
	}
	writeJSON(w, http.StatusOK, inst)
}

func (h *Handler) handleEndDirectSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		return
	}
	if err := h.store.EndDirectSwarm(r.Context(), c.OrgID, c.UserID, r.PathValue("instanceID")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ended": true})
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
		Action   string `json:"action"` // "approve" | "request_changes"
		Feedback string `json:"feedback"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	action := strings.ToLower(strings.TrimSpace(body.Action))
	switch action {
	case "approve":
		doneStatus := "done"
		updated, err := h.store.UpdateTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, UpdateTaskPatch{
			Status: &doneStatus, ReviewAction: action, ReviewFeedback: strings.TrimSpace(body.Feedback),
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
		comment := TaskComment{TaskID: taskID, Kind: "comment", AuthorUserID: &c.UserID, Body: "Changes requested: " + feedback}
		inProgress := "in_progress"
		updated, err := h.store.UpdateTaskByID(r.Context(), c.OrgID, c.UserID, c.IsAdmin, taskID, UpdateTaskPatch{
			Status: &inProgress, ReviewAction: action, ReviewFeedback: feedback,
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

func (h *Handler) handleListSwarms(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	swarms, err := h.store.VisibleSwarms(r.Context(), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	instances, err := h.store.ListVisibleSwarmInstances(r.Context(), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"swarms": swarms, "instances": instances})
}

func (h *Handler) handleCreateSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	var body CreateAgentSwarmInput
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if body.Personal {
		if strings.TrimSpace(body.TeamID) != "" {
			writeError(w, errBadRequest("Personal swarms cannot belong to a team."))
			return
		}
	} else {
		if !c.IsAdmin {
			writeError(w, errForbidden("only organization admins can manage team agent swarms"))
			return
		}
		if strings.TrimSpace(body.TeamID) == "" {
			writeError(w, errBadRequest("Select a team."))
			return
		}
	}
	for _, raw := range body.ParticipantProfileIDs {
		if pid := strings.TrimSpace(raw); pid != "" {
			if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
				writeError(w, err)
				return
			}
		}
	}
	created, err := h.store.CreateAgentSwarm(r.Context(), c.OrgID, c.UserID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"swarm": created})
}

func (h *Handler) handleGetSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	swarmID := r.PathValue("swarmID")
	var (
		sw  *AgentSwarm
		err error
	)
	if crypto.IsUUID(swarmID) {
		sw, err = h.store.GetAgentSwarm(r.Context(), c.OrgID, swarmID)
	} else {
		sw, err = h.store.GetAgentSwarmBySlugForUser(r.Context(), c.OrgID, c.UserID, swarmID)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if sw.Personal {
		if sw.OwnerUserID != c.UserID {
			writeError(w, errNotFound("swarm not found"))
			return
		}
	} else if !c.IsAdmin && !h.store.inTeam(r.Context(), c.OrgID, c.UserID, sw.TeamID) {
		writeError(w, errNotFound("swarm not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"swarm": sw})
}

func (h *Handler) handleUpdateSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	swarmID := r.PathValue("swarmID")
	if !crypto.IsUUID(swarmID) {
		writeError(w, errBadRequest("invalid swarm id"))
		return
	}
	existing, err := h.store.GetAgentSwarm(r.Context(), c.OrgID, swarmID)
	if err != nil {
		writeError(w, err)
		return
	}
	if existing.Personal {
		if existing.OwnerUserID != c.UserID {
			writeError(w, errNotFound("swarm not found"))
			return
		}
	} else if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage team agent swarms"))
		return
	}
	if r.Body == nil {
		writeError(w, errBadRequest("expected JSON body"))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	var body UpdateAgentSwarmInput
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, errBadRequest("invalid JSON body"))
		return
	}
	if body.ParticipantProfileIDs != nil {
		for _, raw := range *body.ParticipantProfileIDs {
			if pid := strings.TrimSpace(raw); pid != "" {
				if err := h.store.CanUserAccessProfile(r.Context(), c.OrgID, c.UserID, c.IsAdmin, pid, ""); err != nil {
					writeError(w, err)
					return
				}
			}
		}
	}

	updated, err := h.store.UpdateAgentSwarm(r.Context(), c.OrgID, swarmID, body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"swarm": updated})
}

func (h *Handler) handleDeleteSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	swarmID := r.PathValue("swarmID")
	if !crypto.IsUUID(swarmID) {
		writeError(w, errBadRequest("invalid swarm id"))
		return
	}
	existing, err := h.store.GetAgentSwarm(r.Context(), c.OrgID, swarmID)
	if err != nil {
		writeError(w, err)
		return
	}
	if existing.Personal {
		if existing.OwnerUserID != c.UserID {
			writeError(w, errNotFound("swarm not found"))
			return
		}
	} else if !c.IsAdmin {
		writeError(w, errForbidden("only organization admins can manage team agent swarms"))
		return
	}
	if err := h.store.DeleteAgentSwarm(r.Context(), c.OrgID, swarmID); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
