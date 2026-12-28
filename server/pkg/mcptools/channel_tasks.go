package mcptools

import (
	"context"
	"strings"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

// ChannelTasksStore is the narrow Channel Task Board boundary implemented by channels.Store.
type ChannelTasksStore interface {
	ListTasks(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) ([]channels.ChannelTask, error)
	CreateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, in channels.CreateTaskInput) (*channels.ChannelTask, error)
	ClaimTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, in channels.ClaimTaskInput) (*channels.ChannelTask, error)
	UpdateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, patch channels.UpdateTaskPatch) (*channels.ChannelTask, error)
}

func channelTaskToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "channel_tasks_list",
			Description: "List tasks on a Channel's shared Task Board, ordered by status, position, and creation time.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"channel_id"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Channel.",
					},
				},
			},
		},
		{
			Name:        "channel_task_create",
			Description: "Create a new task on a Channel's shared Task Board.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"channel_id", "title"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Channel.",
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
						"description": "Optional UUID of a parent task in the same Channel.",
					},
					"blocked_by_task_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of a blocking task in the same Channel.",
					},
					"source_message_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of a Channel message promoted into this task.",
					},
				},
			},
		},
		{
			Name:        "channel_task_claim",
			Description: "Atomically claim a queued task on a Channel's Task Board, transitioning it to in_progress. Fails if another member or agent already claimed it.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"channel_id", "task_id"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Channel.",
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
			Description: "Update fields (title, description, status, assignee, links, or position) on a Channel task, with optional optimistic CAS on expected_claim_version.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"channel_id", "task_id"},
				"properties": map[string]any{
					"channel_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Channel.",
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
	}
}

func (h *Handler) callChannelTasksList(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.ChannelTasks == nil {
		return toolError("channel tasks store is not configured")
	}
	channelID := strings.TrimSpace(strArg(args, "channel_id"))
	if !crypto.IsUUID(channelID) {
		return toolError("valid channel_id UUID is required")
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	tasks, err := h.deps.ChannelTasks.ListTasks(ctx, actor.OrgID, actor.UserID, isAdmin, channelID)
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
	if !crypto.IsUUID(channelID) {
		return toolError("valid channel_id UUID is required")
	}
	in := channels.CreateTaskInput{
		Title:       strArg(args, "title"),
		Description: strArg(args, "description"),
		Status:      strArg(args, "status"),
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
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(taskID) {
		return toolError("valid channel_id and task_id UUIDs are required")
	}
	in := channels.ClaimTaskInput{
		ClaimedByType: strArg(args, "claimed_by_type"),
		ClaimedByID:   strArg(args, "claimed_by_id"),
	}
	if v, ok := int64Arg(args, "expected_claim_version"); ok {
		in.ExpectedClaimVersion = &v
	}
	if actor.ChatID != "" && crypto.IsUUID(actor.ChatID) {
		cid := actor.ChatID
		in.ChatID = &cid
	}
	isAdmin := strings.EqualFold(strings.TrimSpace(actor.Role), "admin")
	task, err := h.deps.ChannelTasks.ClaimTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, taskID, in)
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
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	if !crypto.IsUUID(channelID) || !crypto.IsUUID(taskID) {
		return toolError("valid channel_id and task_id UUIDs are required")
	}
	var patch channels.UpdateTaskPatch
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
	task, err := h.deps.ChannelTasks.UpdateTask(ctx, actor.OrgID, actor.UserID, isAdmin, channelID, taskID, patch)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(task)
}
