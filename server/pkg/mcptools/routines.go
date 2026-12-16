package mcptools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/routines"
)

// RoutineService is the narrow Member-owned Routine boundary implemented by internal/routines.Store.
type RoutineService interface {
	List(ctx context.Context, orgID, userID string) ([]routines.Routine, error)
	Create(ctx context.Context, orgID, userID string, in routines.CreateInput) (*routines.Routine, error)
	Update(ctx context.Context, orgID, userID, routineID string, patch routines.UpdateInput) (*routines.Routine, error)
	Delete(ctx context.Context, orgID, userID, routineID string) error
}

type routineView struct {
	ID                  string  `json:"id"`
	Name                string  `json:"name"`
	Prompt              string  `json:"prompt"`
	Schedule            string  `json:"schedule"`
	HumanSchedule       string  `json:"human_schedule"`
	Timezone            string  `json:"timezone"`
	Delivery            string  `json:"delivery"`
	DeliveryChatID      *string `json:"delivery_chat_id,omitempty"`
	Enabled             bool    `json:"enabled"`
	Paused              bool    `json:"paused"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	LastFailureAt       *string `json:"last_failure_at,omitempty"`
	AutoPausedAt        *string `json:"auto_paused_at"`
	NextRunAt           *string `json:"next_run_at,omitempty"`
	CreatedAt           string  `json:"created_at"`
	UpdatedAt           string  `json:"updated_at"`
}

func toRoutineView(r routines.Routine) routineView {
	return routineView{
		ID:                  r.ID,
		Name:                r.Name,
		Prompt:              r.Prompt,
		Schedule:            r.Schedule,
		HumanSchedule:       humanSchedule(r.Schedule),
		Timezone:            r.Timezone,
		Delivery:            r.Delivery,
		DeliveryChatID:      r.DeliveryChatID,
		Enabled:             r.Enabled,
		Paused:              r.Paused,
		ConsecutiveFailures: r.ConsecutiveFailures,
		LastFailureAt:       r.LastFailureAt,
		AutoPausedAt:        r.AutoPausedAt,
		NextRunAt:           r.NextRunAt,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
	}
}

func routineToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "list_routines",
			Description: "List the authenticated Member's recurring Routines (names, IDs, cron and human-readable schedules, timezone, enabled/paused state, auto-pause timestamp, and delivery mode).",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "create_routine",
			Description: "Create a recurring Member-owned Routine with a 5-field cron schedule (or interval such as 'every 30m'). One-time reminders are not supported. Each run's final assistant response is automatically delivered to the Member's Guild Thread.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"name", "prompt", "schedule"},
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Short display name for the Routine.",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Plain-language task instructions the Agent executes on each run. Write only the task itself (what to check, produce, or when to stay silent) with no Guild delivery boilerplate, tool names, or protocol tokens; the runtime injects the current local time, automatic Guild Thread delivery, and silent-run handling automatically. Mention external messaging services (such as Slack or email) only when external delivery is explicitly wanted.",
					},
					"schedule": map[string]any{
						"type":        "string",
						"description": "Recurring 5-field cron expression (e.g. '0 9 * * 1-5') or interval ('every 30m', '2h', '1d').",
					},
					"timezone": map[string]any{
						"type":        "string",
						"description": "IANA timezone name (e.g. 'America/New_York', 'UTC'). Defaults to 'UTC'.",
					},
					"delivery": map[string]any{
						"type":        "string",
						"enum":        []string{"same_chat", "new_chat", "thread"},
						"description": "Where each run automatically delivers its final assistant response: 'same_chat' (default, stored as 'thread', reuses one recurring Thread) or 'new_chat' (creates a fresh Thread when output is posted).",
					},
					"delivery_chat_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of an existing active Thread owned by the Member.",
					},
					"enabled": map[string]any{
						"type":        "boolean",
						"description": "Whether the Routine starts active (default true).",
					},
				},
			},
		},
		{
			Name:        "update_routine",
			Description: "Update an existing recurring Routine owned by the authenticated Member (name, prompt, schedule, timezone, delivery, or enabled/paused state). Each run's final assistant response is automatically delivered to the Member's Guild Thread.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"routine_id"},
				"properties": map[string]any{
					"routine_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Member's Routine to update.",
					},
					"name": map[string]any{
						"type":        "string",
						"description": "Updated Routine display name.",
					},
					"prompt": map[string]any{
						"type":        "string",
						"description": "Updated plain-language task instructions executed on each run. Write only the task itself (what to check, produce, or when to stay silent) with no Guild delivery boilerplate, tool names, or protocol tokens; the runtime injects the current local time, automatic Guild Thread delivery, and silent-run handling automatically. Mention external messaging services (such as Slack or email) only when external delivery is explicitly wanted.",
					},
					"schedule": map[string]any{
						"type":        "string",
						"description": "Updated 5-field cron expression or interval.",
					},
					"timezone": map[string]any{
						"type":        "string",
						"description": "Updated IANA timezone name.",
					},
					"delivery": map[string]any{
						"type":        "string",
						"enum":        []string{"same_chat", "new_chat", "thread"},
						"description": "Updated delivery mode for automatic Guild Thread delivery: 'same_chat' / 'thread' (reuses one recurring Thread) or 'new_chat' (creates a fresh Thread when output is posted).",
					},
					"delivery_chat_id": map[string]any{
						"type":        "string",
						"description": "Optional UUID of an existing active Thread owned by the Member.",
					},
					"enabled": map[string]any{
						"type":        "boolean",
						"description": "Set true to enable/resume (clears auto-pause) or false to pause.",
					},
					"paused": map[string]any{
						"type":        "boolean",
						"description": "Alternative to enabled: set true to pause or false to resume.",
					},
				},
			},
		},
		{
			Name:        "delete_routine",
			Description: "Permanently delete a recurring Routine owned by the authenticated Member.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"routine_id"},
				"properties": map[string]any{
					"routine_id": map[string]any{
						"type":        "string",
						"description": "UUID of the Member's Routine to delete.",
					},
				},
			},
		},
	}
}

func (h *Handler) callListRoutines(ctx context.Context, actor *ActorIdentity) map[string]any {
	if h.deps.Routines == nil {
		return toolError("routines service is not configured")
	}
	rows, err := h.deps.Routines.List(ctx, actor.OrgID, actor.UserID)
	if err != nil {
		return toolError(err.Error())
	}
	views := make([]routineView, 0, len(rows))
	for _, r := range rows {
		views = append(views, toRoutineView(r))
	}
	return toolJSON(map[string]any{"routines": views})
}

func (h *Handler) callCreateRoutine(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Routines == nil {
		return toolError("routines service is not configured")
	}
	kind := strings.TrimSpace(strArg(args, "kind"))
	var runAt *string
	if raw, ok := args["run_at"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("one-time reminders are not supported; routines must use a recurring cron schedule")
		}
		if strings.TrimSpace(s) != "" {
			v := strings.TrimSpace(s)
			runAt = &v
		}
	}
	if kind == "once" || runAt != nil {
		return toolError("one-time reminders are not supported; routines must use a recurring cron schedule")
	}

	schedule := strings.TrimSpace(strArg(args, "schedule"))
	if looksLikeOneTimeSchedule(schedule) {
		return toolError("one-time reminders are not supported; schedule must be a recurring 5-field cron expression")
	}

	var delivery string
	if raw, exists := args["delivery"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("delivery must be a string")
		}
		var err error
		delivery, err = normalizeRoutineDelivery(s)
		if err != nil {
			return toolError(err.Error())
		}
	}

	var deliveryChatID *string
	if raw, exists := args["delivery_chat_id"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("delivery_chat_id must be a string")
		}
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			deliveryChatID = &trimmed
		}
	}

	var enabled *bool
	if raw, exists := args["enabled"]; exists && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return toolError("enabled must be a boolean")
		}
		enabled = &b
	}

	created, err := h.deps.Routines.Create(ctx, actor.OrgID, actor.UserID, routines.CreateInput{
		Name:           strArg(args, "name"),
		Kind:           kind,
		Schedule:       schedule,
		Timezone:       strArg(args, "timezone"),
		RunAt:          runAt,
		Prompt:         strArg(args, "prompt"),
		Delivery:       delivery,
		DeliveryChatID: deliveryChatID,
		Enabled:        enabled,
	})
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"routine": toRoutineView(*created)})
}

func (h *Handler) callUpdateRoutine(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Routines == nil {
		return toolError("routines service is not configured")
	}
	routineID := strings.TrimSpace(strArg(args, "routine_id"))
	if routineID == "" {
		return toolError("routine_id is required")
	}
	if !crypto.IsUUID(routineID) {
		return toolError("invalid routine_id")
	}

	var patch routines.UpdateInput
	if raw, exists := args["kind"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("kind must be a string")
		}
		v := strings.TrimSpace(s)
		if v == "once" {
			return toolError("one-time reminders are not supported; routines must use a recurring cron schedule")
		}
		patch.Kind = &v
	}
	if raw, exists := args["run_at"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok || strings.TrimSpace(s) != "" {
			return toolError("one-time reminders are not supported; routines must use a recurring cron schedule")
		}
	}
	if raw, exists := args["name"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("name must be a string")
		}
		patch.Name = &s
	}
	if raw, exists := args["prompt"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("prompt must be a string")
		}
		patch.Prompt = &s
	}
	if raw, exists := args["schedule"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("schedule must be a string")
		}
		if looksLikeOneTimeSchedule(s) {
			return toolError("one-time reminders are not supported; schedule must be a recurring 5-field cron expression")
		}
		patch.Schedule = &s
	}
	if raw, exists := args["timezone"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("timezone must be a string")
		}
		patch.Timezone = &s
	}
	if raw, exists := args["delivery"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("delivery must be a string")
		}
		normalized, err := normalizeRoutineDelivery(s)
		if err != nil {
			return toolError(err.Error())
		}
		patch.Delivery = &normalized
	}
	if raw, exists := args["delivery_chat_id"]; exists && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return toolError("delivery_chat_id must be a string")
		}
		trimmed := strings.TrimSpace(s)
		patch.DeliveryChatID = &trimmed
	}
	if raw, exists := args["enabled"]; exists && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return toolError("enabled must be a boolean")
		}
		patch.Enabled = &b
	}
	if raw, exists := args["paused"]; exists && raw != nil {
		b, ok := raw.(bool)
		if !ok {
			return toolError("paused must be a boolean")
		}
		patch.Paused = &b
	}
	if patch.Enabled != nil && patch.Paused != nil && *patch.Enabled == *patch.Paused {
		return toolError("enabled and paused cannot both be set to conflicting values")
	}

	updated, err := h.deps.Routines.Update(ctx, actor.OrgID, actor.UserID, routineID, patch)
	if err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{"routine": toRoutineView(*updated)})
}

func (h *Handler) callDeleteRoutine(ctx context.Context, actor *ActorIdentity, args map[string]any) map[string]any {
	if h.deps.Routines == nil {
		return toolError("routines service is not configured")
	}
	routineID := strings.TrimSpace(strArg(args, "routine_id"))
	if routineID == "" {
		return toolError("routine_id is required")
	}
	if !crypto.IsUUID(routineID) {
		return toolError("invalid routine_id")
	}
	if err := h.deps.Routines.Delete(ctx, actor.OrgID, actor.UserID, routineID); err != nil {
		return toolError(err.Error())
	}
	return toolJSON(map[string]any{
		"deleted":    true,
		"routine_id": routineID,
	})
}

func normalizeRoutineDelivery(raw string) (string, error) {
	switch strings.TrimSpace(raw) {
	case "":
		return "", nil
	case "same_chat", "thread":
		return "thread", nil
	case "new_chat":
		return "new_chat", nil
	default:
		return "", errors.New("delivery must be same_chat (thread) or new_chat")
	}
}

func looksLikeOneTimeSchedule(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	if low == "once" || strings.HasPrefix(low, "once ") || strings.HasPrefix(low, "at ") {
		return true
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return true
		}
	}
	return false
}

var routineWeekdays = [...]string{
	"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday",
}

func humanSchedule(schedule string) string {
	fields := strings.Fields(strings.TrimSpace(schedule))
	if len(fields) != 5 {
		return "Custom schedule"
	}
	minute, hour, day, month, weekday := fields[0], fields[1], fields[2], fields[3], fields[4]
	if month != "*" {
		return "Custom schedule"
	}
	if minute == "*" && hour == "*" && day == "*" && weekday == "*" {
		return "Every minute"
	}
	if minute == "0" && hour == "*" && day == "*" && weekday == "*" {
		return "Every hour"
	}
	if step, ok := parseCronStep(minute); ok && hour == "*" && day == "*" && weekday == "*" {
		return fmt.Sprintf("Every %d minutes", step)
	}
	if step, ok := parseCronStep(hour); ok && minute == "0" && day == "*" && weekday == "*" {
		return fmt.Sprintf("Every %d hours", step)
	}
	minNum, okMin := parseAllDigits(minute)
	hourNum, okHour := parseAllDigits(hour)
	if !okMin || !okHour || minNum > 59 || hourNum > 23 {
		return "Custom schedule"
	}
	at := fmt.Sprintf("%02d:%02d", hourNum, minNum)
	if day == "*" && weekday == "*" {
		return "Daily at " + at
	}
	if day == "*" && weekday == "1-5" {
		return "Weekdays at " + at
	}
	if day == "*" && len(weekday) == 1 && weekday[0] >= '0' && weekday[0] <= '6' {
		return fmt.Sprintf("Every %s at %s", routineWeekdays[weekday[0]-'0'], at)
	}
	if day == "*" && strings.Contains(weekday, ",") {
		parts := strings.Split(weekday, ",")
		names := make([]string, 0, len(parts))
		for _, p := range parts {
			if len(p) != 1 || p[0] < '0' || p[0] > '6' {
				return "Custom schedule"
			}
			names = append(names, routineWeekdays[p[0]-'0'])
		}
		if len(names) > 0 {
			return fmt.Sprintf("Every %s at %s", strings.Join(names, ", "), at)
		}
	}
	if dayNum, okDay := parseAllDigits(day); okDay && dayNum >= 1 && dayNum <= 31 && weekday == "*" {
		return fmt.Sprintf("Monthly on day %d at %s", dayNum, at)
	}
	return "Custom schedule"
}

func parseCronStep(field string) (int, bool) {
	if !strings.HasPrefix(field, "*/") {
		return 0, false
	}
	n, ok := parseAllDigits(strings.TrimPrefix(field, "*/"))
	if !ok || n < 1 {
		return 0, false
	}
	return n, true
}

func parseAllDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}
