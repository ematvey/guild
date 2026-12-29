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
	CreateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, in channels.CreateTaskInput) (*channels.ChannelTask, error)
	ClaimTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, in channels.ClaimTaskInput) (*channels.ChannelTask, error)
	ClaimTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, in channels.ClaimTaskInput) (*channels.ChannelTask, error)
	UpdateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, patch channels.UpdateTaskPatch) (*channels.ChannelTask, error)
	UpdateTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, patch channels.UpdateTaskPatch) (*channels.ChannelTask, error)
	ListRecentTopLevelMessages(ctx context.Context, channelID string, limit int) ([]channels.ChannelMessage, error)
	ListAllThreadReplies(ctx context.Context, channelID, parentMessageID string, limit int) ([]channels.ChannelMessage, error)
	PostAgentMessage(ctx context.Context, orgID, channelID, parentMessageID, profileID, profileName, body string) (*channels.ChannelMessage, error)
	PostAgentTaskComment(ctx context.Context, orgID, taskID, profileID, profileLabel, body string) (channels.TaskComment, error)
}

func channelTaskToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "channel_tasks_list",
			Description: "List visible tasks across the org, optionally filtered by channel_id, project_id, status, mine, or needs_review.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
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
						"enum":        []string{"queued", "in_progress", "blocked", "needs_review", "done"},
						"description": "Optional task status filter.",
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
			Description: "Create a new task, optionally linked to a Channel, a Project, both, or standalone.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"title"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Channel.",
					},
					"project_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the Project.",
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
						"enum":        []string{"queued", "in_progress", "blocked", "needs_review", "done"},
						"description": "Initial status (defaults to 'queued').",
					},
					"assignee_type": map[string]any{
						"type":        "string",
						"enum":        []string{"member", "profile"},
						"description": "Optional assignee kind ('member' or 'profile').",
					},
					"assignee_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of the assigned Member or Work Profile.",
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
						"description": "Optional UUID of a Channel message promoted into this task (requires channel_id).",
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
						"description": "UUID of the queued task to claim.",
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
			Description: "Update fields (title, description, status, assignee, project/channel link, subtask/blocker links, or position) on a task, with optional optimistic CAS on expected_claim_version.",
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
						"description": "UUID of the task to update.",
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
						"enum":        []string{"queued", "in_progress", "blocked", "needs_review", "done"},
						"description": "Updated task status.",
					},
					"assignee_type": map[string]any{
						"type":        "string",
						"enum":        []string{"member", "profile", ""},
						"description": "Updated assignee kind ('member', 'profile', or '' to unassign).",
					},
					"assignee_id": map[string]any{
						"type":        "string",
						"description": "Updated assignee UUID (or '' to unassign).",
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
						"description": "UUID of the Task.",
					},
					"body": map[string]any{
						"type":        "string",
						"description": "Plain Markdown comment body.",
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
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if channelID != "" && !crypto.IsUUID(channelID) {
		return toolError("invalid channel_id UUID")
	}
	projectID := strings.TrimSpace(strArg(args, "project_id"))
	if projectID != "" && !crypto.IsUUID(projectID) {
		return toolError("invalid project_id UUID")
	}
	filter := channels.ListTasksFilter{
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
	in := channels.CreateTaskInput{
		Title:             strArg(args, "title"),
		Description:       strArg(args, "description"),
		Status:            strArg(args, "status"),
		ActorProfileID:    actor.ProfileID,
		ActorProfileLabel: actor.ProfileLabel,
	}
	if channelID != "" {
		in.ChannelID = &channelID
	}
	if projectID != "" {
		in.ProjectID = &projectID
	}
	if v := strings.TrimSpace(strArg(args, "assignee_type")); v != "" {
		in.AssigneeType = &v
	}
	if v := strings.TrimSpace(strArg(args, "assignee_id")); v != "" {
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
	if actor.ChatID != "" && crypto.IsUUID(actor.ChatID) {
		cid := actor.ChatID
		in.ChatID = &cid
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	task, err := h.deps.ChannelTasks.CreateTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, in)
	if err != nil {
		return toolError(err.Error())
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
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	if !crypto.IsUUID(taskID) {
		return toolError("valid task_id UUID is required")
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
	var (
		task *channels.ChannelTask
		err  error
	)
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
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	if !crypto.IsUUID(taskID) {
		return toolError("valid task_id UUID is required")
	}
	patch := channels.UpdateTaskPatch{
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
	var (
		task *channels.ChannelTask
		err  error
	)
	if channelID != "" {
		task, err = h.deps.ChannelTasks.UpdateTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, taskID, patch)
	} else {
		task, err = h.deps.ChannelTasks.UpdateTaskByID(ctx, actor.OrgID, actor.UserID, isAdmin, taskID, patch)
	}
	if err != nil {
		return toolError(err.Error())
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
	limit := 30
	if v, ok := int64Arg(args, "limit"); ok && v > 0 {
		limit = int(min(v, 100))
	}
	var (
		msgs []channels.ChannelMessage
		err  error
	)
	if parentID != "" {
		msgs, err = h.deps.ChannelTasks.ListAllThreadReplies(ctx, channelID, parentID, limit)
	} else {
		msgs, err = h.deps.ChannelTasks.ListRecentTopLevelMessages(ctx, channelID, limit)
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
	return toolJSON(msg)
}

func (h *Handler) callTaskCommentPost(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	if !crypto.IsUUID(taskID) {
		return toolError("valid task_id UUID is required")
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
	comment, err := h.deps.ChannelTasks.PostAgentTaskComment(ctx, actor.OrgID, taskID, actor.ProfileID, label, body)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(comment)
}
