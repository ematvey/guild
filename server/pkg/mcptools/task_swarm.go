package mcptools

import (
	"context"
	"encoding/json"
	"strings"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

// TaskSwarmStore is the narrow Design A Swarm Roster + swarm conversation boundary
// implemented by channels.Store.
type TaskSwarmStore interface {
	AskDecision(context.Context, string, string, string, string, string) (string, error)
	Delegations(context.Context, string, string, string) (json.RawMessage, error)
	AcknowledgeDelegation(context.Context, string, string, string, string) error
	SubmitDelegation(context.Context, string, string, string, string, any) (string, error)
	ContinueDelegation(context.Context, string, string, string, string, string, json.RawMessage, string, bool) (string, error)
	GetTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) (*channels.ChannelTask, error)
	CheckTaskWritePermission(ctx context.Context, orgID, userID string, isAdmin bool, task *channels.ChannelTask) error
	CanUserAccessProfile(ctx context.Context, orgID, userID string, isAdmin bool, profileID, profileSlug string) error
	CanProfileInvoke(ctx context.Context, orgID, callerProfileID, targetProfileID, targetProfileSlug string) error
	GetTaskSwarmInternal(ctx context.Context, orgID, taskID string) (channels.TaskSwarmState, error)
	AddSwarmMember(ctx context.Context, orgID, taskID string, in channels.AddSwarmMemberInput) (channels.TaskSwarmMember, error)
	UpdateSwarmMemberState(ctx context.Context, orgID, taskID, memberID, status, chatID string, incrementTurn bool) (channels.TaskSwarmMember, error)
	LookupSwarmMemberByHandle(ctx context.Context, orgID, taskID, handle string) (*channels.TaskSwarmMember, error)
	LookupSwarmMemberByTaskAndChatID(ctx context.Context, orgID, taskID, chatID string) (*channels.TaskSwarmMember, error)
	PostSwarmMessage(ctx context.Context, orgID, taskID string, in channels.PostSwarmMessageInput) (channels.TaskComment, error)
	ListSwarmMessagesInternal(ctx context.Context, orgID, taskID, parentCommentID, memberID string, includeDMs bool, limit int) ([]channels.TaskComment, error)
	LookupProfile(ctx context.Context, orgID, profileID, slug string) (*channels.ProfileCandidate, error)
}

func taskSwarmToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{Name: "task_swarm_assignment", Description: "Ask a human by posting a public task question with action ask, assignment_id and brief. List your open assignments and child results. Submit result by assignment_id, acknowledge a child result by assignment_id after reading, or continue an acknowledged worker by handle with a new brief. Only use this for an explicit assignment ID.",
			InputSchema: map[string]any{"type": "object", "required": []string{"task_id", "action"}, "properties": map[string]any{
				"task_id": map[string]any{"type": "string"}, "action": map[string]any{"type": "string", "enum": []string{"list", "submit", "acknowledge", "continue", "ask"}},
				"assignment_id": map[string]any{"type": "string"}, "result": map[string]any{}, "handle": map[string]any{"type": "string"}, "brief": map[string]any{"type": "string"}, "output_schema": map[string]any{"type": "object"},
			}}},
		{
			Name:        "task_swarm_roster",
			Description: "List all agents in a Task's Swarm Roster, including their @handles, roles, live status, model/harness, and turn counts.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id"},
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Task.",
					},
				},
			},
		},
		{
			Name:        "task_swarm_spawn_worker",
			Description: "Add another persistent teammate to the task. Existing teammates are already working independently.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id", "brief"},
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Task.",
					},
					"profile_slug": map[string]any{
						"type":        "string",
						"description": "Slug of the Work Profile to run (e.g. 'pi-worker', 'coder'). Optional if profile_id is given.",
					},
					"profile_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Work Profile to run.",
					},
					"handle": map[string]any{
						"type":        "string",
						"description": "Optional short handle for this worker in the swarm (e.g. 'worker-1', 'perf-gemini'). Auto-numbered if omitted or taken.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Optional human-readable title for the spawned worker's thread (e.g. 'Audit NCCL bandwidth on Ventura').",
					},
					"brief": map[string]any{
						"type":        "string",
						"description": "Clear assignment describing what this worker owns and what done looks like.",
					},
					"output_schema":       map[string]any{"type": "object", "description": "Optional JSON Schema for the worker result."},
					"source_assignment":   map[string]any{"type": "string", "description": "Copy the completed result of your child assignment into this new worker brief."},
					"destination_machine": map[string]any{"type": "string", "description": "Exact authorized team executor for a fresh worker or handoff. The commit must already exist there. Uncommitted files do not transfer."},
					"worktree_base":       map[string]any{"type": "string", "pattern": "^[0-9a-f]{40}$", "description": "Full commit for an isolated Git worktree on an external executor. Omit for shared checkout."},
					"model_override": map[string]any{
						"type":        "string",
						"description": "Optional model override for heterogeneous multi-model swarms.",
					},
				},
			},
		},
		{
			Name:        "task_swarm_post",
			Description: "Choose exactly one audience: recipients (one or more peer handles), broadcast=true (all peers), or to_handle (private DM). Targeted posts stay visible to humans. Body mentions do not route delivery.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id", "body"},
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Task.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Concise Markdown message body.",
					},
					"parent_comment_id": map[string]any{
						"type":        "string",
						"description": "Optional comment UUID to reply in the swarm conversation.",
					},
					"recipients": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"}, "description": "Peer handles to wake and include in context."},
					"broadcast":  map[string]any{"type": "boolean", "description": "Set true only when all peers need this message."},
					"to_handle": map[string]any{
						"type":        "string",
						"description": "Optional peer @handle for a direct agent-to-agent DM (quiet on the public board; wakes that peer).",
					},
				},
			},
		},
		{
			Name:        "task_swarm_read",
			Description: "Read recent messages from the task card and swarm conversation, a specific reply thread, or peer DMs involving you.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id"},
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Task.",
					},
					"parent_comment_id": map[string]any{
						"type":        "string",
						"description": "Optional root comment UUID to read a specific reply thread.",
					},
					"include_dms": map[string]any{
						"type":        "boolean",
						"description": "When true (default), include direct messages sent to or from you.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum messages to return (default 30, max 100).",
					},
				},
			},
		},
		{
			Name:        "task_swarm_set_status",
			Description: "Update your own status (e.g. 'done' or 'idle') or pause/retire a worker in the Task's Swarm Roster.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id", "status"},
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Task.",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        []string{"idle", "paused", "done"},
						"description": "Target swarm member status.",
					},
					"handle": map[string]any{
						"type":        "string",
						"description": "Optional target @handle (defaults to the calling swarm member).",
					},
				},
			},
		},
	}
}

// authorizeTaskSwarmAccess authorizes actor to read (or write when requireWrite is true)
// taskID's swarm. An active swarm member whose ChatID belongs to taskID in actor.OrgID
// is authorized directly and returned; all other callers must pass GetTaskByID (and
// CheckTaskWritePermission when requireWrite is true).
func (h *Handler) authorizeTaskSwarmAccess(ctx context.Context, actor *ActorIdentity, taskID string, requireWrite bool) (*channels.TaskSwarmMember, error) {
	if cid := strings.TrimSpace(actor.ChatID); crypto.IsUUID(cid) {
		if m, err := h.deps.TaskSwarm.LookupSwarmMemberByTaskAndChatID(ctx, actor.OrgID, taskID, cid); err == nil && m != nil {
			return m, nil
		}
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	task, err := h.deps.TaskSwarm.GetTaskByID(ctx, actor.OrgID, actor.UserID, isAdmin, taskID)
	if err != nil {
		return nil, err
	}
	if requireWrite {
		if err := h.deps.TaskSwarm.CheckTaskWritePermission(ctx, actor.OrgID, actor.UserID, isAdmin, task); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (h *Handler) callTaskSwarmRoster(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.TaskSwarm == nil {
		return toolError("task swarm is not enabled on this server")
	}
	taskID := strArg(args, "task_id")
	if !crypto.IsUUID(taskID) {
		return toolError("task_id must be a valid UUID")
	}
	if _, err := h.authorizeTaskSwarmAccess(ctx, actor, taskID, false); err != nil {
		return toolError(err.Error())
	}
	state, err := h.deps.TaskSwarm.GetTaskSwarmInternal(ctx, actor.OrgID, taskID)
	if err != nil {
		return toolError("failed to load task swarm: " + err.Error())
	}
	return toolJSON(map[string]any{"swarm": state})
}

func (h *Handler) callTaskSwarmSpawnWorker(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.TaskSwarm == nil {
		return toolError("task swarm is not enabled on this server")
	}
	taskID := strArg(args, "task_id")
	if !crypto.IsUUID(taskID) {
		return toolError("task_id must be a valid UUID")
	}
	brief := strings.TrimSpace(strArg(args, "brief"))
	if brief == "" {
		return toolError("brief is required")
	}
	callerMember, err := h.authorizeTaskSwarmAccess(ctx, actor, taskID, true)
	if err != nil {
		return toolError(err.Error())
	}
	profileID := strings.TrimSpace(strArg(args, "profile_id"))
	profileSlug := strings.TrimSpace(strArg(args, "profile_slug"))
	if profileID == "" && profileSlug == "" {
		profileID = actor.ProfileID
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	if !isAdmin && (callerMember == nil || strings.TrimSpace(actor.UserID) != "") {
		if err := h.deps.TaskSwarm.CanUserAccessProfile(ctx, actor.OrgID, actor.UserID, isAdmin, profileID, profileSlug); err != nil {
			return toolError(err.Error())
		}
	}
	if strings.TrimSpace(actor.ProfileID) != "" {
		if err := h.deps.TaskSwarm.CanProfileInvoke(ctx, actor.OrgID, actor.ProfileID, profileID, profileSlug); err != nil {
			return toolError(err.Error())
		}
	}

	var supervisor string
	if callerMember != nil {
		supervisor = callerMember.ID
	} else if actor.ProfileID != "" {
		return toolError("agent must be bound to this task")
	}

	if supervisor == "" && (strArg(args, "source_assignment") != "" || strArg(args, "destination_machine") != "" || args["output_schema"] != nil) {
		return toolError("assignment options require a supervisor")
	}
	var schema json.RawMessage
	if v, ok := args["output_schema"]; ok {
		schema, err = json.Marshal(v)
		if err != nil {
			return toolError(err.Error())
		}
	}
	title := strings.TrimSpace(strArg(args, "title"))
	member, err := h.deps.TaskSwarm.AddSwarmMember(ctx, actor.OrgID, taskID, channels.AddSwarmMemberInput{
		Persistent: schema == nil && strArg(args, "source_assignment") == "", SourceAssignment: strArg(args, "source_assignment"), DestinationMachine: strArg(args, "destination_machine"), WorktreeBase: strArg(args, "worktree_base"),
		SupervisorID:  supervisor,
		OutputSchema:  schema,
		CallerUserID:  actor.UserID,
		CallerIsAdmin: isAdmin,
		ProfileID:     profileID,
		ProfileSlug:   profileSlug,
		Handle:        strArg(args, "handle"),
		Title:         title,
		Role:          channels.SwarmRoleWorker,
		Brief:         brief,
		ModelOverride: strArg(args, "model_override"),
	})
	if err != nil {
		return toolError("failed to spawn swarm worker: " + err.Error())
	}

	if h.deps.SwarmDispatch != nil {
		go h.deps.SwarmDispatch.DispatchSwarmMember(context.Background(), channels.SwarmDispatchEvent{
			OrgID:          actor.OrgID,
			TaskID:         taskID,
			MemberID:       member.ID,
			CallerUserID:   actor.UserID,
			CallerIsAdmin:  isAdmin,
			ThreadTitle:    title,
			TriggerSummary: "Spawned onto task swarm with brief.",
			PostFinalText:  true,
		})
	}
	return toolJSON(map[string]any{
		"member":     member,
		"started":    h.deps.SwarmDispatch != nil,
		"async_hint": "Teammate started. Coordinate directly using task_swarm_post.",
	})
}

func (h *Handler) callTaskSwarmPost(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.TaskSwarm == nil {
		return toolError("task swarm is not enabled on this server")
	}
	taskID := strArg(args, "task_id")
	if !crypto.IsUUID(taskID) {
		return toolError("task_id must be a valid UUID")
	}
	body := strings.TrimSpace(strArg(args, "body"))
	if body == "" {
		return toolError("body is required")
	}
	callerMember, err := h.authorizeTaskSwarmAccess(ctx, actor, taskID, true)
	if err != nil {
		return toolError(err.Error())
	}

	var senderMemberID, senderHandle string
	if callerMember != nil {
		senderMemberID = callerMember.ID
		senderHandle = callerMember.Handle
	}

	var targets map[string]string
	broadcast, _ := args["broadcast"].(bool)
	_, hasTargets := args["recipients"]
	dm := strings.TrimSpace(strArg(args, "to_handle")) != ""
	if !broadcast && !hasTargets && !dm || broadcast && (hasTargets || dm) || hasTargets && dm {
		return toolError("Choose exactly one of recipients (nonempty list of peer handles), broadcast=true, or to_handle for a private DM.")
	}
	if hasTargets {
		names, err := strSliceArg(args, "recipients")
		if err != nil || len(names) == 0 {
			return toolError("recipients must be a nonempty array of peer handles")
		}
		state, err := h.deps.TaskSwarm.GetTaskSwarmInternal(ctx, actor.OrgID, taskID)
		if err != nil {
			return toolError(err.Error())
		}
		byName := make(map[string]channels.TaskSwarmMember)
		for _, m := range state.Members {
			byName[strings.ToLower(m.Handle)] = m
		}
		targets = make(map[string]string)
		for _, name := range names {
			m, ok := byName[strings.ToLower(strings.TrimPrefix(name, "@"))]
			if !ok || m.ID == senderMemberID {
				return toolError("Expected a peer handle from task_swarm_roster: " + name)
			}
			targets[m.ID] = m.Handle
		}
	}
	var recipMemberID, recipHandle string
	if toHandle := strings.TrimSpace(strArg(args, "to_handle")); toHandle != "" {
		target, err := h.deps.TaskSwarm.LookupSwarmMemberByHandle(ctx, actor.OrgID, taskID, toHandle)
		if err != nil {
			return toolError("failed to look up recipient handle: " + err.Error())
		}
		if target == nil {
			return toolError("unknown swarm handle: " + toHandle)
		}
		recipMemberID = target.ID
		recipHandle = target.Handle
	}

	msg, err := h.deps.TaskSwarm.PostSwarmMessage(ctx, actor.OrgID, taskID, channels.PostSwarmMessageInput{Targets: targets, Broadcast: broadcast,
		ProfileID:         actor.ProfileID,
		ProfileLabel:      actor.ProfileLabel,
		SenderMemberID:    senderMemberID,
		SenderHandle:      senderHandle,
		ParentCommentID:   strArg(args, "parent_comment_id"),
		RecipientMemberID: recipMemberID,
		RecipientHandle:   recipHandle,
		Body:              body,
	})
	if err != nil {
		return toolError("failed to post swarm message: " + err.Error())
	}

	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	if h.deps.SwarmDispatch != nil {
		h.deps.SwarmDispatch.WakeSwarmPeersForMessage(context.Background(), actor.OrgID, taskID, actor.UserID, isAdmin, msg)
	}
	return toolJSON(map[string]any{"message": msg})
}

func (h *Handler) callTaskSwarmRead(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.TaskSwarm == nil {
		return toolError("task swarm is not enabled on this server")
	}
	taskID := strArg(args, "task_id")
	if !crypto.IsUUID(taskID) {
		return toolError("task_id must be a valid UUID")
	}
	callerMember, err := h.authorizeTaskSwarmAccess(ctx, actor, taskID, false)
	if err != nil {
		return toolError(err.Error())
	}
	includeDMs := true
	if raw, ok := args["include_dms"].(bool); ok {
		includeDMs = raw
	}
	limit := 30
	if raw, ok := args["limit"].(float64); ok && int(raw) > 0 {
		limit = int(raw)
	}

	memberID := ""
	if callerMember != nil {
		memberID = callerMember.ID
	}

	msgs, err := h.deps.TaskSwarm.ListSwarmMessagesInternal(ctx, actor.OrgID, taskID, strArg(args, "parent_comment_id"), memberID, includeDMs, limit)
	if err != nil {
		return toolError("failed to read task swarm messages: " + err.Error())
	}
	return toolJSON(map[string]any{"messages": msgs})
}

func (h *Handler) callTaskSwarmSetStatus(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.TaskSwarm == nil {
		return toolError("task swarm is not enabled on this server")
	}
	taskID := strArg(args, "task_id")
	if !crypto.IsUUID(taskID) {
		return toolError("task_id must be a valid UUID")
	}
	status := strings.TrimSpace(strArg(args, "status"))
	if status != channels.SwarmStatusIdle && status != channels.SwarmStatusPaused && status != channels.SwarmStatusDone {
		return toolError("status must be 'idle', 'paused', or 'done'")
	}
	callerMember, err := h.authorizeTaskSwarmAccess(ctx, actor, taskID, true)
	if err != nil {
		return toolError(err.Error())
	}

	var target *channels.TaskSwarmMember
	if handle := strings.TrimSpace(strArg(args, "handle")); handle != "" {
		m, err := h.deps.TaskSwarm.LookupSwarmMemberByHandle(ctx, actor.OrgID, taskID, handle)
		if err != nil {
			return toolError("failed to look up handle: " + err.Error())
		}
		target = m
	} else if callerMember != nil {
		target = callerMember
	}
	if target == nil {
		return toolError("could not resolve swarm member; pass handle explicitly")
	}

	if (callerMember == nil && actor.ProfileID != "") || (callerMember != nil && target.ID != callerMember.ID && target.SupervisorID != callerMember.ID) {
		return toolError("only self or directly supervised workers may be controlled")
	}
	if callerMember != nil && target.ID == callerMember.ID && target.DelegationID != "" && status == "done" {
		return toolError("submit your result using task_swarm_assignment")
	}
	if status == "idle" && target.Status != "paused" && target.Status != "idle" {
		return toolError("only paused workers can resume")
	}
	type swarmStateWithWakeups interface {
		UpdateSwarmMemberStateWithWakeups(ctx context.Context, orgID, taskID, memberID, status, chatID string, incrementTurn bool) (channels.TaskSwarmMember, []channels.SwarmResumeWakeup, error)
	}
	var updated channels.TaskSwarmMember
	var wakeups []channels.SwarmResumeWakeup
	if sww, ok := h.deps.TaskSwarm.(swarmStateWithWakeups); ok {
		updated, wakeups, err = sww.UpdateSwarmMemberStateWithWakeups(ctx, actor.OrgID, taskID, target.ID, status, "", false)
	} else {
		updated, err = h.deps.TaskSwarm.UpdateSwarmMemberState(ctx, actor.OrgID, taskID, target.ID, status, "", false)
	}
	if err != nil {
		return toolError("failed to update swarm member status: " + err.Error())
	}
	if status == channels.SwarmStatusIdle && h.deps.SwarmDispatch != nil {
		isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
		for _, w := range wakeups {
			note := strings.TrimSpace(w.Note)
			if note == "" {
				note = "Swarm member resumed after being paused. Continue your work on the task."
			}
			go h.deps.SwarmDispatch.DispatchSwarmMember(context.Background(), channels.SwarmDispatchEvent{
				OrgID:          actor.OrgID,
				TaskID:         taskID,
				MemberID:       w.MemberID,
				CallerUserID:   actor.UserID,
				CallerIsAdmin:  isAdmin,
				TriggerSummary: note,
				PostFinalText:  true,
			})
		}
	}
	return toolJSON(map[string]any{"member": updated})
}

func (h *Handler) callSwarmAssignment(ctx context.Context, a *ActorIdentity, args map[string]any) map[string]any {
	s := h.deps.TaskSwarm
	task, id, action := strArg(args, "task_id"), strArg(args, "assignment_id"), strArg(args, "action")
	if s == nil || !crypto.IsUUID(task) {
		return toolError("valid swarm task required")
	}
	m, err := h.authorizeTaskSwarmAccess(ctx, a, task, true)
	if err != nil || m == nil {
		return toolError("a bound swarm member is required")
	}
	wake := func(member, summary string) {
		go h.deps.SwarmDispatch.DispatchSwarmMember(context.Background(), channels.SwarmDispatchEvent{OrgID: a.OrgID, TaskID: task, MemberID: member, CallerUserID: a.UserID, CallerIsAdmin: strings.EqualFold(a.Role, "admin"), TriggerSummary: summary})
	}
	switch action {
	case "list":
		rows, err := s.Delegations(ctx, a.OrgID, task, m.ID)
		if err != nil {
			return toolError(err.Error())
		}
		return toolJSON(map[string]any{"assignments": rows})
	case "ask":
		if !crypto.IsUUID(id) || id != m.DelegationID || h.deps.SwarmDispatch == nil {
			return toolError("active assignment required")
		}
		comment, err := s.AskDecision(ctx, a.OrgID, task, m.ID, id, strArg(args, "brief"))
		if err != nil {
			return toolError(err.Error())
		}
		wake(m.SupervisorID, "Human decision requested on the task board for "+id+".")
		return toolJSON(map[string]any{"comment_id": comment, "state": "waiting_for_human"})
	case "submit":
		value, ok := args["result"]
		if !crypto.IsUUID(id) || !ok || h.deps.SwarmDispatch == nil {
			return toolError("assignment_id, result and dispatcher required")
		}
		parent, err := s.SubmitDelegation(ctx, a.OrgID, task, m.ID, id, value)
		if err != nil {
			return toolError(err.Error())
		}
		wake(parent, "Result available for "+id+". Read and acknowledge it with task_swarm_assignment.")
	case "acknowledge":
		if !crypto.IsUUID(id) {
			return toolError("assignment_id required")
		}
		if err := s.AcknowledgeDelegation(ctx, a.OrgID, task, m.ID, id); err != nil {
			return toolError(err.Error())
		}
	case "continue":
		child, err := s.LookupSwarmMemberByHandle(ctx, a.OrgID, task, strArg(args, "handle"))
		if err != nil || child == nil || child.SupervisorID != m.ID || h.deps.SwarmDispatch == nil {
			return toolError("direct worker and dispatcher required")
		}
		if err := s.CanProfileInvoke(ctx, a.OrgID, m.ProfileID, child.ProfileID, ""); err != nil {
			return toolError(err.Error())
		}
		if a.UserID != "" {
			if err := s.CanUserAccessProfile(ctx, a.OrgID, a.UserID, strings.EqualFold(a.Role, "admin"), child.ProfileID, ""); err != nil {
				return toolError(err.Error())
			}
		}
		var schema json.RawMessage
		if v, ok := args["output_schema"]; ok {
			schema, err = json.Marshal(v)
			if err != nil {
				return toolError(err.Error())
			}
		}
		id, err = s.ContinueDelegation(ctx, a.OrgID, task, m.ID, child.ID, strArg(args, "brief"), schema, a.UserID, strings.EqualFold(a.Role, "admin"))
		if err != nil {
			return toolError(err.Error())
		}
		wake(child.ID, "New assignment "+id)
	default:
		return toolError("unknown assignment action")
	}
	return toolJSON(map[string]any{"assignment_id": id, "action": action})
}
