package mcptools

import (
	"context"
	"strings"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

// ChannelTasksStore is the narrow Task Board boundary implemented by channels.Store.
type ChannelTasksStore interface {
	ListTasks(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) ([]channels.ChannelTask, error)
	ListVisibleTasks(ctx context.Context, orgID, userID string, isAdmin bool, filter channels.ListTasksFilter) ([]channels.ChannelTask, error)
	ResolveTaskID(ctx context.Context, orgID, idOrKey string) (string, error)
	CreateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, in channels.CreateTaskInput) (*channels.ChannelTask, error)
	ClaimTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, in channels.ClaimTaskInput) (*channels.ChannelTask, error)
	ClaimTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, in channels.ClaimTaskInput) (*channels.ChannelTask, error)
	UpdateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, patch channels.UpdateTaskPatch) (*channels.ChannelTask, error)
	UpdateTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, patch channels.UpdateTaskPatch) (*channels.ChannelTask, error)
	CanAccess(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) (bool, error)
	CheckPostPermission(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) error
	GetTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) (*channels.ChannelTask, error)
	CheckTaskWritePermission(ctx context.Context, orgID, userID string, isAdmin bool, task *channels.ChannelTask) error
	ListRecentTopLevelMessages(ctx context.Context, orgID, channelID string, limit int) ([]channels.ChannelMessage, error)
	ListAllThreadReplies(ctx context.Context, orgID, channelID, parentMessageID string, limit int) ([]channels.ChannelMessage, error)
	PostAgentMessage(ctx context.Context, orgID, channelID, parentMessageID, profileID, profileName, body string) (*channels.ChannelMessage, error)
	RecordMentions(ctx context.Context, orgID, channelID, messageID, authorUserID, body string) ([]string, error)
	PostAgentTaskComment(ctx context.Context, orgID, taskID, profileID, profileLabel, body string) (channels.TaskComment, error)
	VisibleSwarms(ctx context.Context, orgID, userID string) ([]channels.AgentSwarm, error)
	ListBoards(ctx context.Context, orgID, filterProfileID string) ([]channels.Board, error)
	GetBoard(ctx context.Context, orgID, idOrKey string) (*channels.Board, error)
}

// taskOriginMetadataStore is an optional extension of ChannelTasksStore
// implemented by channels.Store for attaching chat/message provenance metadata.
type taskOriginMetadataStore interface {
	LatestChatMessageSeq(ctx context.Context, chatID string) int64
	PostAgentTaskCommentWithMetadata(ctx context.Context, orgID, taskID, profileID, profileLabel, body string, metadata map[string]any) (channels.TaskComment, error)
	PostAgentTaskCommentWithSenderAndMetadata(ctx context.Context, orgID, taskID, profileID, profileLabel, senderMemberID, senderHandle, body string, metadata map[string]any) (channels.TaskComment, error)
	EnrichRecentTaskEventsMetadata(ctx context.Context, orgID, taskID, actorProfileID string, metadata map[string]any)
}

func buildActorChatOriginMetadata(ctx context.Context, store taskOriginMetadataStore, actorChatID string) map[string]any {
	cid := strings.TrimSpace(actorChatID)
	if !crypto.IsUUID(cid) {
		return nil
	}
	meta := map[string]any{
		"origin_chat_id": cid,
	}
	if seq := store.LatestChatMessageSeq(ctx, cid); seq > 0 {
		meta["origin_message_seq"] = seq
	}
	return meta
}

func channelTaskToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "channel_tasks_list",
			Description: "List visible tasks across the org, optionally filtered by board_id, channel_id, project_id, status, mine, or needs_review.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"board_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID or board_key (e.g. 'RES') of a Task Board to filter tasks by.",
					},
					"channel_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of a Channel to filter tasks by.",
					},
					"project_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of a Project to filter tasks by.",
					},
					"status": map[string]any{
						"type":        "string",
						"description": "Optional task status filter (built-in: 'queued', 'in_progress', 'blocked', 'needs_review', 'done', or any custom board column slug).",
					},
					"mine": map[string]any{
						"type":        "boolean",
						"description": "When true, return only tasks created by, assigned to, or claimed by the caller.",
					},
					"needs_review": map[string]any{
						"type":        "boolean",
						"description": "When true, return only tasks in needs_review status.",
					},
				},
			},
		},
		{
			Name:        "channel_task_create",
			Description: "Create a new task on a Task Board (or linked to a Channel / Project). Coordinators should first call list_boards to choose the right board, create the task with board_id + source_channel_id + source_message_id, and assign a Swarm (assignee_type='swarm') for multi-step workflows or an individual Agent Profile (assignee_type='profile') for small single-agent tasks rather than claiming tasks themselves.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"title"},
				"properties": map[string]any{
					"board_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID or board_key (e.g. 'RES') of the Task Board from list_boards.",
					},
					"channel_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Channel.",
					},
					"project_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Project.",
					},
					"source_channel_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the originating Channel where humans requested this task (used to report status updates back).",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Short task title (1-200 chars).",
					},
					"description": map[string]any{
						"type":        "string",
						"description": "Optional detailed task description.",
					},
					"status": map[string]any{
						"type":        "string",
						"description": "Initial status (defaults to 'queued'; accepts built-in statuses 'queued', 'in_progress', 'blocked', 'needs_review', 'done', or any custom board column slug).",
					},
					"assignee_type": map[string]any{
						"type":        "string",
						"enum":        []string{"member", "profile", "swarm"},
						"description": "Optional assignee kind: 'swarm' for multi-step workflows delegated to an Agent Swarm, 'profile' for small single-agent tasks, or 'member' for a human teammate.",
					},
					"assignee_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the assigned Member, Work Profile, or Agent Swarm (when assignee_type is 'swarm', a swarm slug from list_swarms is also accepted).",
					},
					"parent_task_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of a parent task.",
					},
					"blocked_by_task_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of a blocking task.",
					},
					"source_message_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the originating Channel message promoted into this task (requires source_channel_id or channel_id).",
					},
				},
			},
		},
		{
			Name:        "channel_task_claim",
			Description: "Atomically claim a queued task, transitioning it to in_progress. Fails if another member or agent already claimed it.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Channel.",
					},
					"project_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Project.",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID or task key (e.g. 'RES-1') of the queued task to claim.",
					},
					"claimed_by_type": map[string]any{
						"type":        "string",
						"enum":        []string{"member", "profile"},
						"description": "Optional claimer kind ('member' or 'profile'; defaults to 'member').",
					},
					"claimed_by_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the claiming Member or Work Profile (defaults to the active Member when claimed_by_type is 'member').",
					},
					"expected_claim_version": map[string]any{
						"type":        "integer",
						"description": "Optional optimistic concurrency check against claim_version.",
					},
				},
			},
		},
		{
			Name:        "channel_task_update",
			Description: "Update fields (title, description, status, assignee, project/channel link, subtask/blocker links, or position) on a task, with optional optimistic CAS on expected_claim_version. Assign multi-step workflows to an Agent Swarm (assignee_type='swarm') or small tasks to an individual Agent Profile (assignee_type='profile') rather than claiming tasks yourself.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Channel.",
					},
					"project_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Project (or '' to unlink).",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID or task key (e.g. 'RES-1') of the task to update.",
					},
					"title": map[string]any{
						"type":        "string",
						"description": "Updated task title.",
					},
					"description": map[string]any{
						"type":        "string",
						"description": "Updated task description.",
					},
					"status": map[string]any{
						"type":        "string",
						"description": "Updated task status (built-in: 'queued', 'in_progress', 'blocked', 'needs_review', 'done', or any custom board column slug).",
					},
					"assignee_type": map[string]any{
						"type":        "string",
						"enum":        []string{"member", "profile", "swarm", ""},
						"description": "Updated assignee kind ('swarm' for multi-step workflows, 'profile' for small single-agent tasks, 'member' for a human teammate, or '' to unassign).",
					},
					"assignee_id": map[string]any{
						"type":        "string",
						"description": "Updated assignee UUID, or a swarm slug when assignee_type is 'swarm' (or '' to unassign).",
					},
					"parent_task_id": map[string]any{
						"type":        "string",
						"description": "Updated parent task UUID (or '' to clear).",
					},
					"blocked_by_task_id": map[string]any{
						"type":        "string",
						"description": "Updated blocking task UUID (or '' to clear).",
					},
					"expected_claim_version": map[string]any{
						"type":        "integer",
						"description": "Optional optimistic concurrency check against claim_version.",
					},
				},
			},
		},
		{
			Name:        "channel_read_messages",
			Description: "Read recent messages from a Channel or a specific Channel reply thread.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"channel_id"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Channel.",
					},
					"parent_message_id": map[string]any{
						"type":        "string",
						"description": "Optional root message UUID to read replies in a specific thread.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum messages to return (default 30, max 100).",
					},
				},
			},
		},
		{
			Name:        "channel_post_message",
			Description: "Post a message or thread reply into a Channel. Required when delivering async subagent outcomes or proactive updates to a team channel.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"channel_id", "body"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "UUID of the target Channel.",
					},
					"parent_message_id": map[string]any{
						"type":        "string",
						"description": "Optional root message UUID to reply inside a specific thread.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Plain Markdown message body to post.",
					},
				},
			},
		},
		{
			Name:        "task_comment_post",
			Description: "Post a comment or progress update onto a Task Board card.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"task_id", "body"},
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "UUID or task key (e.g. 'RES-1') of the Task.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Plain Markdown comment body.",
					},
				},
			},
		},
		{
			Name:        "list_swarms",
			Description: "List visible Agent Swarm templates (both org/team swarms and your own personal swarms) with their active instances and clickable Guild URLs (`/agents/swarm:<id>`, `/agents/swarm:run:<instance_id>`). Personal swarms (`personal: true`) run on your connected personal machines and cannot be assigned to shared board tasks; team swarms (`personal: false`) can be assigned to tasks or started directly.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope": map[string]any{
						"type":        "string",
						"enum":        []string{"all", "personal", "team"},
						"description": "Optional filter: 'personal' for your personal swarms, 'team' for org/team swarms, or 'all' (default).",
					},
				},
			},
		},
		{
			Name:        "list_boards",
			Description: "List available Task Boards (id, board_key, name, description, task_count, member_profiles, member_swarms) so Coordinators can choose the right board before creating tasks with channel_task_create.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"all": map[string]any{
						"type":        "boolean",
						"description": "When true, return all organization boards. Defaults to false (first queries boards where the calling agent participates, falling back to all org boards if none explicitly list the profile).",
					},
				},
			},
		},
	}
}

func (h *Handler) callChannelTasksList(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	boardID := strings.TrimSpace(strArg(args, "board_id"))
	if boardID != "" && !crypto.IsUUID(boardID) {
		board, err := h.deps.ChannelTasks.GetBoard(ctx, actor.OrgID, boardID)
		if err != nil {
			return toolError("invalid board_id: " + err.Error())
		}
		boardID = board.ID
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if channelID != "" && !crypto.IsUUID(channelID) {
		return toolError("invalid channel_id UUID")
	}
	projectID := strings.TrimSpace(strArg(args, "project_id"))
	if projectID != "" && !crypto.IsUUID(projectID) {
		return toolError("invalid project_id UUID")
	}
	filter := channels.ListTasksFilter{
		BoardID:     boardID,
		ChannelID:   channelID,
		ProjectID:   projectID,
		Status:      strings.TrimSpace(strArg(args, "status")),
		Mine:        boolArgVal(args, "mine"),
		NeedsReview: boolArgVal(args, "needs_review"),
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	tasks, err := h.deps.ChannelTasks.ListVisibleTasks(ctx, actor.OrgID, actor.UserID, isAdmin, filter)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"tasks": tasks})
}

func (h *Handler) callChannelTaskCreate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if channelID != "" && !crypto.IsUUID(channelID) {
		return toolError("invalid channel_id UUID")
	}
	projectID := strings.TrimSpace(strArg(args, "project_id"))
	if projectID != "" && !crypto.IsUUID(projectID) {
		return toolError("invalid project_id UUID")
	}
	sourceChannelID := strings.TrimSpace(strArg(args, "source_channel_id"))
	if sourceChannelID != "" && !crypto.IsUUID(sourceChannelID) {
		return toolError("invalid source_channel_id UUID")
	}
	in := channels.CreateTaskInput{
		Title:             strArg(args, "title"),
		Description:       strArg(args, "description"),
		Status:            strArg(args, "status"),
		ActorProfileID:    actor.ProfileID,
		ActorProfileLabel: actor.ProfileLabel,
	}
	if rawBoardID := strings.TrimSpace(strArg(args, "board_id")); rawBoardID != "" {
		board, err := h.deps.ChannelTasks.GetBoard(ctx, actor.OrgID, rawBoardID)
		if err != nil {
			return toolError(err.Error())
		}
		bid := board.ID
		in.BoardID = &bid
	}
	if channelID != "" {
		in.ChannelID = &channelID
	}
	if projectID != "" {
		in.ProjectID = &projectID
	}
	if sourceChannelID != "" {
		in.SourceChannelID = &sourceChannelID
	}
	if pid := strings.TrimSpace(actor.ProfileID); pid != "" {
		in.CoordinatorProfileID = &pid
	}
	if v := strings.TrimSpace(strArg(args, "assignee_type")); v != "" {
		in.AssigneeType = &v
	}
	if v := strings.TrimSpace(strArg(args, "assignee_id")); v != "" {
		in.AssigneeID = &v
	} else if v := strings.TrimSpace(strArg(args, "assignee_swarm_id")); v != "" {
		in.AssigneeID = &v
	}
	if v := strings.TrimSpace(strArg(args, "parent_task_id")); v != "" {
		in.ParentTaskID = &v
	}
	if v := strings.TrimSpace(strArg(args, "blocked_by_task_id")); v != "" {
		in.BlockedByTaskID = &v
	}
	if v := strings.TrimSpace(strArg(args, "source_message_id")); v != "" {
		in.SourceMessageID = &v
	}
	// Only bind task.chat_id to the creator's chat when the creator is executing the task itself.
	// When a Coordinator creates a task for a Swarm or another agent, task.chat_id stays empty
	// until the assigned member creates its own execution thread (origin_chat_id on
	// the created-task event still preserves the link back to the Coordinator's message).
	isSelfAssigned := in.AssigneeType != nil && *in.AssigneeType == "profile" &&
		in.AssigneeID != nil && *in.AssigneeID == actor.ProfileID
	if isSelfAssigned && actor.ChatID != "" && crypto.IsUUID(actor.ChatID) {
		cid := actor.ChatID
		in.ChatID = &cid
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	task, err := h.deps.ChannelTasks.CreateTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, in)
	if err != nil {
		return toolError(err.Error())
	}
	if originStore, ok := h.deps.ChannelTasks.(taskOriginMetadataStore); ok && actor.ChatID != "" {
		if meta := buildActorChatOriginMetadata(ctx, originStore, actor.ChatID); len(meta) > 0 {
			originStore.EnrichRecentTaskEventsMetadata(ctx, actor.OrgID, task.ID, actor.ProfileID, meta)
		}
	}
	return toolJSON(task)
}

func (h *Handler) callChannelTaskClaim(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if channelID != "" && !crypto.IsUUID(channelID) {
		return toolError("invalid channel_id UUID")
	}
	rawTaskID := strings.TrimSpace(strArg(args, "task_id"))
	taskID, err := h.deps.ChannelTasks.ResolveTaskID(ctx, actor.OrgID, rawTaskID)
	if err != nil {
		return toolError(err.Error())
	}
	claimedByType := strings.TrimSpace(strArg(args, "claimed_by_type"))
	claimedByID := strings.TrimSpace(strArg(args, "claimed_by_id"))
	if claimedByType == "" && actor.ProfileID != "" {
		claimedByType = "profile"
		claimedByID = actor.ProfileID
	}
	in := channels.ClaimTaskInput{
		ClaimedByType: claimedByType,
		ClaimedByID:   claimedByID,
	}
	if v, ok := int64Arg(args, "expected_claim_version"); ok {
		in.ExpectedClaimVersion = &v
	}
	if actor.ChatID != "" && crypto.IsUUID(actor.ChatID) {
		cid := actor.ChatID
		in.ChatID = &cid
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	var task *channels.ChannelTask
	if channelID != "" {
		task, err = h.deps.ChannelTasks.ClaimTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, taskID, in)
	} else {
		task, err = h.deps.ChannelTasks.ClaimTaskByID(ctx, actor.OrgID, actor.UserID, isAdmin, taskID, in)
	}
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(task)
}

func (h *Handler) callChannelTaskUpdate(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if channelID != "" && !crypto.IsUUID(channelID) {
		return toolError("invalid channel_id UUID")
	}
	rawTaskID := strings.TrimSpace(strArg(args, "task_id"))
	taskID, err := h.deps.ChannelTasks.ResolveTaskID(ctx, actor.OrgID, rawTaskID)
	if err != nil {
		return toolError(err.Error())
	}
	patch := channels.UpdateTaskPatch{
		AgentInitiated:    true,
		ActorProfileID:    actor.ProfileID,
		ActorProfileLabel: actor.ProfileLabel,
	}
	if raw, ok := args["project_id"]; ok {
		patch.SetProjectID = true
		if raw != nil {
			s := strings.TrimSpace(strArg(args, "project_id"))
			if s != "" {
				patch.ProjectID = &s
			}
		}
	}
	if raw, ok := args["title"]; ok && raw != nil {
		s := strArg(args, "title")
		patch.Title = &s
	}
	if raw, ok := args["description"]; ok && raw != nil {
		s := strArg(args, "description")
		patch.Description = &s
	}
	if raw, ok := args["status"]; ok && raw != nil {
		s := strArg(args, "status")
		patch.Status = &s
	}
	if raw, ok := args["assignee_type"]; ok {
		if raw == nil {
			patch.ClearAssignee = true
		} else {
			s := strArg(args, "assignee_type")
			patch.AssigneeType = &s
		}
	}
	if raw, ok := args["assignee_id"]; ok {
		if raw == nil {
			patch.ClearAssignee = true
		} else {
			s := strArg(args, "assignee_id")
			patch.AssigneeID = &s
		}
	}
	if raw, ok := args["parent_task_id"]; ok {
		if raw == nil {
			patch.ClearParentTask = true
		} else {
			s := strArg(args, "parent_task_id")
			patch.ParentTaskID = &s
		}
	}
	if raw, ok := args["blocked_by_task_id"]; ok {
		if raw == nil {
			patch.ClearBlockedByTask = true
		} else {
			s := strArg(args, "blocked_by_task_id")
			patch.BlockedByTaskID = &s
		}
	}
	if v, ok := int64Arg(args, "expected_claim_version"); ok {
		patch.ExpectedClaimVersion = &v
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	var task *channels.ChannelTask
	if channelID != "" {
		task, err = h.deps.ChannelTasks.UpdateTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, taskID, patch)
	} else {
		task, err = h.deps.ChannelTasks.UpdateTaskByID(ctx, actor.OrgID, actor.UserID, isAdmin, taskID, patch)
	}
	if err != nil {
		return toolError(err.Error())
	}
	if originStore, ok := h.deps.ChannelTasks.(taskOriginMetadataStore); ok && actor.ChatID != "" {
		if meta := buildActorChatOriginMetadata(ctx, originStore, actor.ChatID); len(meta) > 0 {
			originStore.EnrichRecentTaskEventsMetadata(ctx, actor.OrgID, task.ID, actor.ProfileID, meta)
		}
	}
	return toolJSON(task)
}

func boolArgVal(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	v, ok := args[key]
	if !ok || v == nil {
		return false
	}
	b, _ := v.(bool)
	return b
}

func (h *Handler) callChannelReadMessages(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channels store is not configured")
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if !crypto.IsUUID(channelID) {
		return toolError("valid channel_id UUID is required")
	}
	parentID := strings.TrimSpace(strArg(args, "parent_message_id"))
	if parentID != "" && !crypto.IsUUID(parentID) {
		return toolError("invalid parent_message_id UUID")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	allowed, err := h.deps.ChannelTasks.CanAccess(ctx, actor.OrgID, actor.UserID, isAdmin, channelID)
	if err != nil {
		return toolError(err.Error())
	}
	if !allowed {
		return toolError("no such channel")
	}
	limit := 30
	if v, ok := int64Arg(args, "limit"); ok && v > 0 {
		limit = int(min(v, 100))
	}
	var msgs []channels.ChannelMessage
	if parentID != "" {
		msgs, err = h.deps.ChannelTasks.ListAllThreadReplies(ctx, actor.OrgID, channelID, parentID, limit)
	} else {
		msgs, err = h.deps.ChannelTasks.ListRecentTopLevelMessages(ctx, actor.OrgID, channelID, limit)
	}
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"messages": msgs})
}

func (h *Handler) callChannelPostMessage(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channels store is not configured")
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if !crypto.IsUUID(channelID) {
		return toolError("valid channel_id UUID is required")
	}
	parentID := strings.TrimSpace(strArg(args, "parent_message_id"))
	if parentID != "" && !crypto.IsUUID(parentID) {
		return toolError("invalid parent_message_id UUID")
	}
	body := strings.TrimSpace(strArg(args, "body"))
	if body == "" {
		return toolError("body is required")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	if err := h.deps.ChannelTasks.CheckPostPermission(ctx, actor.OrgID, actor.UserID, isAdmin, channelID); err != nil {
		return toolError(err.Error())
	}
	label := strings.TrimSpace(actor.ProfileLabel)
	if label == "" {
		label = strings.TrimSpace(actor.Email)
	}
	if label == "" {
		label = "Agent"
	}
	msg, err := h.deps.ChannelTasks.PostAgentMessage(ctx, actor.OrgID, channelID, parentID, actor.ProfileID, label, body)
	if err != nil {
		return toolError(err.Error())
	}
	if msg != nil && strings.Contains(msg.Body, "@") {
		_, _ = h.deps.ChannelTasks.RecordMentions(ctx, actor.OrgID, channelID, msg.ID, "", msg.Body)
	}
	return toolJSON(msg)
}

func (h *Handler) callTaskCommentPost(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	rawTaskID := strings.TrimSpace(strArg(args, "task_id"))
	taskID, err := h.deps.ChannelTasks.ResolveTaskID(ctx, actor.OrgID, rawTaskID)
	if err != nil {
		return toolError(err.Error())
	}
	body := strings.TrimSpace(strArg(args, "body"))
	if body == "" {
		return toolError("body is required")
	}
	label := strings.TrimSpace(actor.ProfileLabel)
	if label == "" {
		label = strings.TrimSpace(actor.Email)
	}
	if label == "" {
		label = "Agent"
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	if task, gerr := h.deps.ChannelTasks.GetTaskByID(ctx, actor.OrgID, actor.UserID, isAdmin, taskID); gerr == nil {
		if werr := h.deps.ChannelTasks.CheckTaskWritePermission(ctx, actor.OrgID, actor.UserID, isAdmin, task); werr != nil && !h.isActiveAssignedTaskSwarmPeer(ctx, actor, taskID) {
			return toolError(werr.Error())
		}
	} else if !h.isActiveAssignedTaskSwarmPeer(ctx, actor, taskID) {
		return toolError(gerr.Error())
	}
	var comment channels.TaskComment
	if originStore, ok := h.deps.ChannelTasks.(taskOriginMetadataStore); ok {
		var meta map[string]any
		if actor.ChatID != "" {
			meta = buildActorChatOriginMetadata(ctx, originStore, actor.ChatID)
		}
		comment, err = originStore.PostAgentTaskCommentWithSenderAndMetadata(
			ctx, actor.OrgID, taskID, actor.ProfileID, label, "", "", body, meta,
		)
	} else {
		comment, err = h.deps.ChannelTasks.PostAgentTaskComment(ctx, actor.OrgID, taskID, actor.ProfileID, label, body)
	}
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(comment)
}

func (h *Handler) callListSwarms(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	swarms, err := h.deps.ChannelTasks.VisibleSwarms(ctx, actor.OrgID, actor.UserID)
	if err != nil {
		return toolError(err.Error())
	}
	scope := strings.ToLower(strings.TrimSpace(strArg(args, "scope")))
	type instanceSummary struct {
		ID         string `json:"id"`
		Slug       string `json:"slug"`
		URL        string `json:"url"`
		Paused     bool   `json:"paused"`
		Working    int    `json:"working"`
		TotalPeers int    `json:"total_peers"`
	}
	type swarmSummary struct {
		ID           string                         `json:"id"`
		Slug         string                         `json:"slug"`
		Label        string                         `json:"label"`
		Description  string                         `json:"description"`
		Personal     bool                           `json:"personal"`
		TeamName     string                         `json:"team_name,omitempty"`
		CanStart     bool                           `json:"can_start"`
		MachinePool  string                         `json:"machine_pool,omitempty"`
		URL          string                         `json:"url"`
		Participants []channels.SwarmProfileSummary `json:"participants"`
		Instances    []instanceSummary              `json:"instances,omitempty"`
		MaxTurns     int                            `json:"max_turns"`
	}
	out := make([]swarmSummary, 0, len(swarms))
	for _, sw := range swarms {
		if scope == "personal" && !sw.Personal {
			continue
		}
		if scope == "team" && sw.Personal {
			continue
		}
		insts := make([]instanceSummary, 0, len(sw.Instances))
		for _, inst := range sw.Instances {
			working := 0
			for _, p := range inst.Peers {
				if p.Working || p.Status == channels.SwarmStatusWorking {
					working++
				}
			}
			insts = append(insts, instanceSummary{
				ID:         inst.ID,
				Slug:       inst.Slug,
				URL:        swarmInstanceURL(inst.ID),
				Paused:     inst.Paused,
				Working:    working,
				TotalPeers: inst.TotalPeers,
			})
		}
		out = append(out, swarmSummary{
			ID:           sw.ID,
			Slug:         sw.Slug,
			Label:        sw.Label,
			Description:  sw.Description,
			Personal:     sw.Personal,
			TeamName:     sw.TeamName,
			CanStart:     sw.CanStart,
			MachinePool:  sw.MachinePool,
			URL:          swarmTemplateURL(sw.ID),
			Participants: sw.Participants,
			Instances:    insts,
			MaxTurns:     sw.MaxTurns,
		})
	}
	resp := map[string]any{"swarms": out}
	if mgr := h.swarmManager(); mgr != nil {
		if allInsts, iErr := mgr.ListVisibleSwarmInstances(ctx, actor.OrgID, actor.UserID); iErr == nil && len(allInsts) > 0 {
			type activeInstanceSummary struct {
				ID         string `json:"id"`
				Slug       string `json:"slug"`
				Label      string `json:"label,omitempty"`
				SwarmID    string `json:"swarm_id,omitempty"`
				Personal   bool   `json:"personal"`
				URL        string `json:"url"`
				Paused     bool   `json:"paused"`
				Working    int    `json:"working"`
				TotalPeers int    `json:"total_peers"`
			}
			active := make([]activeInstanceSummary, 0, len(allInsts))
			for _, inst := range allInsts {
				if scope == "personal" && !inst.Personal {
					continue
				}
				if scope == "team" && inst.Personal {
					continue
				}
				working := 0
				for _, p := range inst.Peers {
					if p.Working || p.Status == channels.SwarmStatusWorking {
						working++
					}
				}
				active = append(active, activeInstanceSummary{
					ID:         inst.ID,
					Slug:       inst.Slug,
					Label:      inst.Label,
					SwarmID:    inst.SwarmID,
					Personal:   inst.Personal,
					URL:        swarmInstanceURL(inst.ID),
					Paused:     inst.Paused,
					Working:    working,
					TotalPeers: inst.TotalPeers,
				})
			}
			resp["active_instances"] = active
		}
	}
	return toolJSON(resp)
}

func (h *Handler) callListBoards(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	showAll := boolArgVal(args, "all")
	var (
		boards []channels.Board
		err    error
	)
	profileID := strings.TrimSpace(actor.ProfileID)
	if !showAll && profileID != "" {
		boards, err = h.deps.ChannelTasks.ListBoards(ctx, actor.OrgID, profileID)
		if err == nil && len(boards) == 0 {
			boards, err = h.deps.ChannelTasks.ListBoards(ctx, actor.OrgID, "")
		}
	} else {
		boards, err = h.deps.ChannelTasks.ListBoards(ctx, actor.OrgID, "")
	}
	if err != nil {
		return toolError(err.Error())
	}

	type boardProfileItem struct {
		ID    string `json:"id"`
		Slug  string `json:"slug"`
		Label string `json:"label"`
	}
	type boardSwarmItem struct {
		ID               string `json:"id"`
		Slug             string `json:"slug"`
		Label            string `json:"label"`
		ParticipantCount int    `json:"participant_count"`
	}
	type boardSummary struct {
		ID             string             `json:"id"`
		BoardKey       string             `json:"board_key"`
		Name           string             `json:"name"`
		Description    string             `json:"description"`
		TaskCount      int                `json:"task_count"`
		MemberProfiles []boardProfileItem `json:"member_profiles"`
		MemberSwarms   []boardSwarmItem   `json:"member_swarms"`
	}

	out := make([]boardSummary, 0, len(boards))
	for _, b := range boards {
		profs := make([]boardProfileItem, 0, len(b.MemberProfiles))
		for _, p := range b.MemberProfiles {
			profs = append(profs, boardProfileItem{
				ID:    p.ID,
				Slug:  p.Slug,
				Label: p.Label,
			})
		}
		swarms := make([]boardSwarmItem, 0, len(b.MemberSwarms))
		for _, sw := range b.MemberSwarms {
			swarms = append(swarms, boardSwarmItem{
				ID:               sw.ID,
				Slug:             sw.Slug,
				Label:            sw.Label,
				ParticipantCount: sw.ParticipantCount,
			})
		}
		out = append(out, boardSummary{
			ID:             b.ID,
			BoardKey:       b.BoardKey,
			Name:           b.Name,
			Description:    b.Description,
			TaskCount:      b.TaskCount,
			MemberProfiles: profs,
			MemberSwarms:   swarms,
		})
	}
	return toolJSON(map[string]any{"boards": out})
}
