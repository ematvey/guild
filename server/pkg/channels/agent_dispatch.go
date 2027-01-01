package channels

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"guild.dev/server/pkg/crypto"
)

const (
	// DefaultAgentRunTimeout is 0 (unbounded) so healthy channel and swarm turns
	// are never terminated by an arbitrary wall-clock deadline. An explicit
	// GUILD_AGENT_RUN_TIMEOUT env var may still override it if desired.
	DefaultAgentRunTimeout time.Duration = 0

	defaultChannelContextLimit = 15
	defaultThreadContextLimit  = 50

	// TaskReferenceFormattingRule instructs agents to cite tasks with inline
	// reference links rather than raw UUID prefixes.
	TaskReferenceFormattingRule = "When referencing any task in channel messages or comments, ALWAYS use an inline task reference link: [<task_key> <title>](/task/<task_id>) (for example, [RES-1 Run micro-benchmark](/task/...)) — never raw UUID prefixes."
)

// ProfileCandidate represents an active Work Profile eligible for @mention dispatch.
type ProfileCandidate struct {
	ID              string `json:"id"`
	Slug            string `json:"slug"`
	Label           string `json:"label"`
	SessionMode     string `json:"session_mode,omitempty"` // "per_task" (Model B) | "singleton" (Model A Unified Brain)
	SingletonChatID string `json:"singleton_chat_id,omitempty"`
}

// PassiveEchoNotifier delivers a wake:false FYI event to a parent singleton
// thread when a subscribed worker handles a Tier-2 follow-up directly.
type PassiveEchoNotifier func(ctx context.Context, parentChatID, content string)

// ProfileLister returns active Work Profiles in orgID that the caller is authorized to invoke.
type ProfileLister func(ctx context.Context, orgID, callerUserID string, callerIsAdmin bool) ([]ProfileCandidate, error)

// HeadlessRunResult is the terminal outcome of a hosted Profile turn.
type HeadlessRunResult struct {
	Status       string
	FinalText    string
	ErrorMessage string
	ChatID       string
}

// HeadlessRunner executes a real hosted Profile turn and waits for its terminal result.
type HeadlessRunner interface {
	RunProfile(ctx context.Context, orgID, callerUserID, profileSlug, prompt string, metadata map[string]string) (HeadlessRunResult, error)
}

// AgentDispatcher resolves @Profile mentions in channel messages, builds speaker-attributed
// channel/thread context, executes hosted Profile runs, and posts replies back in-thread.
type AgentDispatcher struct {
	store           *Store
	listProfiles    ProfileLister
	runner          HeadlessRunner
	mentionNotifier MentionNotifier
	passiveEcho     PassiveEchoNotifier
	logger          *slog.Logger
	timeout         time.Duration
}

// WithPassiveEcho configures a callback invoked to echo wake:false FYI events
// to a parent singleton thread when a subscribed worker receives direct follow-ups.
func (d *AgentDispatcher) WithPassiveEcho(fn PassiveEchoNotifier) *AgentDispatcher {
	d.passiveEcho = fn
	return d
}

// WithMentionNotifier configures a callback invoked when an agent reply in a channel @mentions human members.
func (d *AgentDispatcher) WithMentionNotifier(fn MentionNotifier) *AgentDispatcher {
	d.mentionNotifier = fn
	return d
}

func (d *AgentDispatcher) notifyAgentMessageMentions(ctx context.Context, orgID, channelID string, msg *ChannelMessage) {
	if msg == nil || !strings.Contains(msg.Body, "@") {
		return
	}
	mentionedIDs, err := d.store.RecordMentions(ctx, orgID, channelID, msg.ID, "", msg.Body)
	if err != nil {
		d.logger.Warn("channel agent record mentions failed", "channel_id", channelID, "message_id", msg.ID, "err", err)
		return
	}
	if len(mentionedIDs) > 0 && d.mentionNotifier != nil {
		chName, _, _ := d.store.GetChannelMeta(ctx, orgID, channelID)
		d.mentionNotifier(ctx, mentionedIDs, channelID, chName, *msg)
	}
}

// NewAgentDispatcher creates an AgentDispatcher for channel @Profile mentions.
func NewAgentDispatcher(store *Store, listProfiles ProfileLister, runner HeadlessRunner, logger *slog.Logger) *AgentDispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	timeout := DefaultAgentRunTimeout
	if raw := strings.TrimSpace(os.Getenv("GUILD_AGENT_RUN_TIMEOUT")); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			timeout = parsed
		}
	}
	return &AgentDispatcher{
		store:        store,
		listProfiles: listProfiles,
		runner:       runner,
		logger:       logger,
		timeout:      timeout,
	}
}

func (d *AgentDispatcher) runContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if d != nil && d.timeout > 0 {
		return context.WithTimeout(ctx, d.timeout)
	}
	return ctx, func() {}
}

// Trigger returns an AgentTrigger callback suitable for Handler.WithAgentTrigger.
func (d *AgentDispatcher) Trigger() AgentTrigger {
	return func(ctx context.Context, ev AgentTriggerEvent) {
		d.HandleMessage(ctx, ev)
	}
}

// TaskRunner returns a TaskRunner callback suitable for Handler.WithTaskRunner.
func (d *AgentDispatcher) TaskRunner() TaskRunner {
	return func(ctx context.Context, ev TaskRunEvent) {
		d.HandleTaskRun(ctx, ev)
	}
}

// TaskCommentTrigger returns a TaskCommentTrigger callback suitable for Handler.WithTaskCommentTrigger.
func (d *AgentDispatcher) TaskCommentTrigger() TaskCommentTrigger {
	return func(ctx context.Context, ev TaskCommentTriggerEvent) {
		d.HandleTaskCommentMention(ctx, ev)
	}
}

// AutoDispatcher returns a TaskAutoDispatcher callback for Store.SetTaskAutoDispatcher.
func (d *AgentDispatcher) AutoDispatcher() TaskAutoDispatcher {
	return func(ctx context.Context, ev TaskAutoDispatchEvent) {
		d.HandleTaskAutoDispatch(ctx, ev)
	}
}

// ColumnWorkflowEvent captures the task event context evaluated against a
// board column's WorkflowRules.
type ColumnWorkflowEvent struct {
	EventKind      string // "task_created" | "task_moved" | "comment_created"
	PreviousStatus string
	Task           ChannelTask
}

// MatchColumnWorkflowRule returns true if rule is enabled and all of its
// trigger and condition predicates match ev.
func MatchColumnWorkflowRule(rule ColumnWorkflowRule, ev ColumnWorkflowEvent) bool {
	if !rule.Enabled {
		return false
	}
	trigger := strings.TrimSpace(rule.Trigger)
	if trigger == "" {
		trigger = "on_enter_or_create"
	}
	switch trigger {
	case "on_create":
		if ev.EventKind != "task_created" {
			return false
		}
	case "on_enter":
		if ev.EventKind != "task_moved" {
			return false
		}
	case "on_enter_or_create":
		if ev.EventKind != "task_created" && ev.EventKind != "task_moved" {
			return false
		}
	case "on_comment":
		if ev.EventKind != "comment_created" {
			return false
		}
	default:
		return false
	}

	if rule.ConditionUnassignedOnly {
		if ev.Task.AssigneeID != nil && strings.TrimSpace(*ev.Task.AssigneeID) != "" {
			return false
		}
	}

	if needle := strings.TrimSpace(rule.ConditionTitleContains); needle != "" {
		if !strings.Contains(strings.ToLower(ev.Task.Title), strings.ToLower(needle)) {
			return false
		}
	}

	if wantSource := normalizeBoardStatusSlug(rule.ConditionSourceStatus); wantSource != "" {
		gotSource := normalizeBoardStatusSlug(ev.PreviousStatus)
		if gotSource == "" || gotSource != wantSource {
			return false
		}
	}

	return true
}

// EvaluateColumnWorkflowRules filters rules to those matching ev, preserving order.
func EvaluateColumnWorkflowRules(rules []ColumnWorkflowRule, ev ColumnWorkflowEvent) []ColumnWorkflowRule {
	var matched []ColumnWorkflowRule
	for _, r := range rules {
		if MatchColumnWorkflowRule(r, ev) {
			matched = append(matched, r)
		}
	}
	return matched
}

// FormatWorkflowRulePromptSection formats optional column workflow instructions
// and auto-move guidance to append to an agent's task prompt.
func FormatWorkflowRulePromptSection(rule *ColumnWorkflowRule) string {
	if rule == nil {
		return ""
	}
	instructions := strings.TrimSpace(rule.Instructions)
	autoMove := normalizeBoardStatusSlug(rule.AutoMoveToStatus)
	if instructions == "" && autoMove == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nColumn workflow instructions:\n")
	if instructions != "" {
		b.WriteString(instructions)
		b.WriteString("\n")
	}
	if autoMove != "" {
		fmt.Fprintf(&b, "When finished, move this task to status \"%s\" (unless blocked or failed).\n", autoMove)
	}
	return b.String()
}

// FormatSwarmLeadPromptSection builds the Swarm Lead coordination prompt block
// injected when dispatching a task-specific Swarm Lead for an AgentSwarm.
func FormatSwarmLeadPromptSection(swarm *AgentSwarm, instanceSlug string, leadHandle ...string) string {
	if swarm == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\nSwarm Lead assignment:\n")
	fmt.Fprintf(&b, "- Swarm: %s\n", swarm.Label)
	if tag := strings.TrimSpace(instanceSlug); tag != "" {
		fmt.Fprintf(&b, "- Swarm Instance: %s (the collective swarm container for this task, not your personal thread handle)\n", tag)
	}
	if len(leadHandle) > 0 {
		if handle := normalizeSwarmHandle(leadHandle[0]); handle != "" {
			fmt.Fprintf(&b, "- Your Lead Handle: @%s\n", handle)
		}
	}
	if desc := strings.TrimSpace(swarm.Description); desc != "" {
		fmt.Fprintf(&b, "- Description: %s\n", desc)
	}
	if pool := strings.TrimSpace(swarm.MachinePool); pool != "" {
		fmt.Fprintf(&b, "- Target machine / pool: %s (all external-harness runs in this swarm are constrained to this machine/pool; use list_machines to inspect connected Team Machines and hardware)\n", pool)
	}
	if instr := strings.TrimSpace(swarm.Instructions); instr != "" {
		fmt.Fprintf(&b, "\nSwarm instructions:\n%s\n", instr)
	}
	if len(swarm.Participants) > 0 {
		b.WriteString("\nAuthorized Participant agent profiles (spawn via `task_swarm_spawn_worker`, coordinate via `task_swarm_post`, inspect via `task_swarm_read` and `task_swarm_roster`, and update status via `task_swarm_set_status`):\n")
		for _, p := range swarm.Participants {
			label := strings.TrimSpace(p.Label)
			if label == "" {
				label = p.Slug
			}
			if summary := strings.TrimSpace(p.RoleSummary); summary != "" {
				fmt.Fprintf(&b, "- %s (`%s`): %s\n", label, p.Slug, summary)
			} else {
				fmt.Fprintf(&b, "- %s (`%s`)\n", label, p.Slug)
			}
		}
	}
	b.WriteString("\nAs the task-specific Swarm Lead, keep your own thread focused on coordination, planning, and synthesis. Delegate any heavy work — implementation, coding, training, benchmarking, or independent verification — into specialist participant threads via `task_swarm_spawn_worker` rather than performing heavy execution directly in your own thread.\n")
	b.WriteString("Never use native harness subagent tools; all delegation must go through Guild's `task_swarm_spawn_worker` so every participant is tracked in the task's Swarm roster.\n")
	b.WriteString("\nAsynchronous turn discipline (CRITICAL):\n")
	b.WriteString("- `task_swarm_spawn_worker` starts workers asynchronously. After spawning worker(s), **end your turn immediately** with a brief status note — NEVER run `sleep` or poll `task_swarm_read`/`task_swarm_roster` in a loop waiting for workers. Guild wakes you on submitted results. Use task_swarm_assignment to list and acknowledge each child result before closing the task.\n")
	b.WriteString("- To transition the Task itself (`done`, `blocked`, `needs_review`), call `channel_task_update(task_id, status=...)` (`task_swarm_set_status` only updates an individual swarm member's status).\n")
	b.WriteString("\nSwarm sizing and judgement:\n")
	b.WriteString("- Match swarm size to the task's complexity and risk; do not spawn workers or verifiers unnecessarily.\n")
	b.WriteString("- For obvious missing-hardware or missing-resource refusals (for example, when `list_machines` already shows no compatible machine) or simple read-only checks, resolve the task or mark it `blocked` directly without spawning a Verifier.\n")
	b.WriteString("- Reserve independent Verifiers for code changes, training/benchmark results, or ambiguous/high-stakes claims.\n")
	return b.String()
}

// isCoordinatorFeedbackStatus reports whether a task status transition should
// wake the originating Coordinator profile for review or human reporting.
func isCoordinatorFeedbackStatus(status string) bool {
	switch normalizeBoardStatusSlug(status) {
	case "blocked", "needs_review", "done":
		return true
	default:
		return false
	}
}

// FormatCoordinatorFeedbackPrompt builds the status-transition prompt sent back
// to the Coordinator profile that originally created a task.
func FormatCoordinatorFeedbackPrompt(
	task ChannelTask,
	previousStatus string,
	latestSummary string,
	sourceChannelID string,
	sourceChannelName string,
	sourceMessageID string,
) string {
	var b strings.Builder
	taskKey := strings.TrimSpace(task.TaskKey)
	taskRef := fmt.Sprintf("[%s](/task/%s)", task.Title, task.ID)
	if taskKey != "" {
		taskRef = fmt.Sprintf("[%s %s](/task/%s)", taskKey, task.Title, task.ID)
	}

	transition := strings.TrimSpace(task.Status)
	if prev := strings.TrimSpace(previousStatus); prev != "" {
		transition = fmt.Sprintf("%s → %s", prev, transition)
	}

	fmt.Fprintf(&b, "Task status update: %s transitioned %s.\n\n", taskRef, transition)
	fmt.Fprintf(&b, "Task ID: %s\n", task.ID)
	if taskKey != "" {
		fmt.Fprintf(&b, "Task Key: %s\n", taskKey)
	}
	fmt.Fprintf(&b, "Status transition: %s\n", transition)
	if label := strings.TrimSpace(task.AssigneeLabel); label != "" {
		fmt.Fprintf(&b, "Assignee: %s\n", label)
	}
	if summary := strings.TrimSpace(latestSummary); summary != "" {
		fmt.Fprintf(&b, "\nLatest task comment / summary:\n%s\n", summary)
	}
	if sourceChannelID != "" {
		b.WriteString("\nOriginating conversation:\n")
		if chName := strings.TrimSpace(sourceChannelName); chName != "" {
			fmt.Fprintf(&b, "- Channel: #%s (`%s`)\n", chName, sourceChannelID)
		} else {
			fmt.Fprintf(&b, "- Channel ID: `%s`\n", sourceChannelID)
		}
		if sourceMessageID != "" {
			fmt.Fprintf(&b, "- Source Message ID: `%s`\n", sourceMessageID)
			fmt.Fprintf(&b, "\nIf humans are waiting on this task, post a concise status update back to the originating thread using `channel_post_message` with `channel_id: \"%s\"` and `parent_message_id: \"%s\"`.\n", sourceChannelID, sourceMessageID)
		} else {
			fmt.Fprintf(&b, "\nIf humans are waiting on this task, post a concise status update back to the originating channel using `channel_post_message` with `channel_id: \"%s\"`.\n", sourceChannelID)
		}
	}
	fmt.Fprintf(&b, "\n%s\n", TaskReferenceFormattingRule)
	return b.String()
}

func (d *AgentDispatcher) dispatchCoordinatorFeedback(ctx context.Context, ev TaskAutoDispatchEvent, coord ProfileCandidate) {
	runCtx, cancel := d.runContext(ctx)
	defer cancel()

	latestSummary := ""
	if comments, err := d.store.ListTaskComments(runCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.Task.ID); err == nil && len(comments) > 0 {
		for i := len(comments) - 1; i >= 0; i-- {
			body := strings.TrimSpace(comments[i].Body)
			if body == "" {
				continue
			}
			if comments[i].Kind == "comment" {
				speaker := strings.TrimSpace(comments[i].AuthorLabel)
				if speaker != "" {
					latestSummary = fmt.Sprintf("[%s]: %s", speaker, body)
				} else {
					latestSummary = body
				}
				break
			}
			if latestSummary == "" {
				latestSummary = body
			}
		}
	}

	sourceChannelID := ""
	if ev.Task.SourceChannelID != nil && strings.TrimSpace(*ev.Task.SourceChannelID) != "" {
		sourceChannelID = strings.TrimSpace(*ev.Task.SourceChannelID)
	} else if ev.Task.ChannelID != nil && strings.TrimSpace(*ev.Task.ChannelID) != "" {
		sourceChannelID = strings.TrimSpace(*ev.Task.ChannelID)
	}
	sourceChannelName := ""
	if sourceChannelID != "" {
		sourceChannelName, _, _ = d.store.GetChannelMeta(runCtx, ev.OrgID, sourceChannelID)
	}
	sourceMessageID := ""
	if ev.Task.SourceMessageID != nil {
		sourceMessageID = strings.TrimSpace(*ev.Task.SourceMessageID)
	}

	prompt := FormatCoordinatorFeedbackPrompt(
		ev.Task,
		ev.PreviousStatus,
		latestSummary,
		sourceChannelID,
		sourceChannelName,
		sourceMessageID,
	)

	sessionMode := coord.SessionMode
	targetChatID := ""
	if sessionMode == "singleton" {
		restricted := !d.store.IsTaskOrgVisible(runCtx, ev.OrgID, ev.Task.ID)
		if !restricted && crypto.IsUUID(sourceChannelID) {
			if !d.store.IsChannelOrgVisible(runCtx, ev.OrgID, sourceChannelID) {
				restricted = true
			}
		}
		if restricted {
			sessionMode = "per_task"
		} else if crypto.IsUUID(strings.TrimSpace(coord.SingletonChatID)) {
			targetChatID = strings.TrimSpace(coord.SingletonChatID)
		}
	}

	metadata := map[string]string{
		"source":       "task_coordinator_feedback",
		"internal":     "true",
		"task_id":      ev.Task.ID,
		"session_mode": sessionMode,
	}
	if targetChatID != "" {
		metadata["target_chat_id"] = targetChatID
	}
	if sourceChannelID != "" {
		metadata["source_channel_id"] = sourceChannelID
	}
	if sourceMessageID != "" {
		metadata["source_message_id"] = sourceMessageID
	}

	if _, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, coord.Slug, prompt, metadata); err != nil {
		d.logger.Warn("coordinator feedback dispatch failed",
			"task_id", ev.Task.ID,
			"coordinator_profile", coord.Slug,
			"status", ev.Task.Status,
			"err", err,
		)
	}
}

// HandleTaskAutoDispatch routes task creation/status transitions to any Agent
// Profile listening on the board column (evaluating WorkflowRules when present
// and falling back to legacy listener_profile_ids), routes Swarm assignments
// to a fresh task-specific Swarm Lead, notifies the originating Coordinator
// when a task reaches blocked/needs_review/done, and routes direct profile
// assignments straight into that agent's inbox — with self-trigger loop prevention.
func (d *AgentDispatcher) HandleTaskAutoDispatch(ctx context.Context, ev TaskAutoDispatchEvent) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}

	// Task -> Coordinator feedback loop on terminal/attention status transitions.
	if ev.StatusChanged && isCoordinatorFeedbackStatus(ev.Task.Status) &&
		ev.Task.CoordinatorProfileID != nil && strings.TrimSpace(*ev.Task.CoordinatorProfileID) != "" {
		coordProfileID := strings.TrimSpace(*ev.Task.CoordinatorProfileID)
		if coordProfileID != strings.TrimSpace(ev.ActorProfileID) {
			if coordProf, err := d.store.LookupProfile(ctx, ev.OrgID, coordProfileID, ""); err == nil && coordProf != nil {
				go d.dispatchCoordinatorFeedback(context.Background(), ev, *coordProf)
			} else {
				d.logger.Warn("coordinator feedback dispatch: failed to load coordinator profile",
					"task_id", ev.Task.ID,
					"coordinator_profile_id", coordProfileID,
					"err", err,
				)
			}
		}
	}

	boardID := strings.TrimSpace(derefStr(ev.Task.BoardID))
	channelID := ""
	if ev.Task.ChannelID != nil {
		channelID = strings.TrimSpace(*ev.Task.ChannelID)
	}
	projectID := ""
	if ev.Task.ProjectID != nil {
		projectID = strings.TrimSpace(*ev.Task.ProjectID)
	}

	// Swarm assignment: dispatch a fresh, task-specific (non-persistent) Swarm Lead
	// when needed, then continue evaluating column workflow rules so status-transition
	// actions (e.g. an independent reviewer on needs_review) still run.
	dispatchedSwarmLeadProfileID := ""
	if ev.Task.AssigneeType != nil && *ev.Task.AssigneeType == "swarm" && ev.Task.AssigneeID != nil && strings.TrimSpace(*ev.Task.AssigneeID) != "" {
		swarmID := strings.TrimSpace(*ev.Task.AssigneeID)
		swarm, err := d.store.GetAgentSwarm(ctx, ev.OrgID, swarmID)
		if err != nil || swarm == nil {
			d.logger.Warn("swarm auto-dispatch: failed to load agent swarm", "task_id", ev.Task.ID, "swarm_id", swarmID, "err", err)
		} else if swarm.LeadProfileID == nil || strings.TrimSpace(*swarm.LeadProfileID) == "" {
			d.logger.Info("swarm auto-dispatch: skipping swarm without lead_profile_id", "task_id", ev.Task.ID, "swarm_id", swarm.ID, "swarm_slug", swarm.Slug)
		} else {
			leadProfileID := strings.TrimSpace(*swarm.LeadProfileID)
			if ev.ActorProfileID == "" || ev.ActorProfileID != leadProfileID {
				leadProf, err := d.store.LookupProfile(ctx, ev.OrgID, leadProfileID, "")
				if err != nil || leadProf == nil {
					d.logger.Warn("swarm auto-dispatch: failed to load lead profile", "task_id", ev.Task.ID, "lead_profile_id", leadProfileID, "err", err)
				} else {
					// Force task-specific (non-persistent) execution — never route into a singleton chat.
					leadCandidate := *leadProf
					leadCandidate.SessionMode = "per_task"
					leadCandidate.SingletonChatID = ""

					alreadyDispatched := false
					if existingLead, lerr := d.store.LookupSwarmLead(ctx, ev.OrgID, ev.Task.ID); lerr == nil && existingLead != nil {
						if existingLead.ProfileID == leadCandidate.ID {
							alreadyDispatched = true
						}
					}
					if !alreadyDispatched {
						// Allocate the monotonic Lead instance handle ("<slug>-<N>") BEFORE
						// registering the member and formatting the prompt so prompt, DB handle,
						// and chats.title agree from the very start.
						leadHandle := d.store.AllocateProfileInstanceHandle(ctx, ev.OrgID, leadCandidate.ID, leadCandidate.Slug)
						leadMember, addErr := d.store.AddSwarmMember(ctx, ev.OrgID, ev.Task.ID, AddSwarmMemberInput{
							ProfileID: leadCandidate.ID,
							Handle:    leadHandle,
							Role:      SwarmRoleLead,
							Brief:     strings.TrimSpace(swarm.Description),
						})
						if addErr != nil {
							d.logger.Warn("swarm auto-dispatch: failed to register swarm lead member", "task_id", ev.Task.ID, "swarm_id", swarm.ID, "err", addErr)
						} else {
							originChatID, originSeq := d.store.LookupTaskOriginChat(ctx, ev.OrgID, ev.Task.ID)
							if originChatID == "" && ev.Task.ChatID != nil && crypto.IsUUID(strings.TrimSpace(*ev.Task.ChatID)) {
								originChatID = strings.TrimSpace(*ev.Task.ChatID)
								originSeq = d.store.LatestChatMessageSeq(ctx, originChatID)
							}

							taskToRun := ev.Task
							if taskToRun.Status == "queued" {
								v := taskToRun.ClaimVersion
								claimed, claimErr := d.store.ClaimTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, taskToRun.ID, ClaimTaskInput{
									ClaimedByType:        "profile",
									ClaimedByID:          leadCandidate.ID,
									ExpectedClaimVersion: &v,
								})
								if claimErr == nil && claimed != nil {
									taskToRun = *claimed
									if originChatID != "" {
										spawnMeta := map[string]any{"origin_chat_id": originChatID}
										if originSeq > 0 {
											spawnMeta["origin_message_seq"] = originSeq
										}
										d.store.EnrichRecentTaskEventsMetadata(ctx, ev.OrgID, taskToRun.ID, leadCandidate.ID, spawnMeta)
									}
								}
							}

							runEv := TaskRunEvent{
								OrgID:         ev.OrgID,
								ChannelID:     channelID,
								CallerUserID:  ev.CallerUserID,
								CallerIsAdmin: ev.CallerIsAdmin,
								Profile:       leadCandidate,
								Task:          taskToRun,
							}
							swarmCopy := *swarm
							memberCopy := leadMember
							dispatchedSwarmLeadProfileID = leadCandidate.ID
							go d.handleTaskRunWithContext(context.Background(), runEv, nil, &swarmCopy, &memberCopy)
						}
					}
				}
			}
		}
	}

	type dispatchTarget struct {
		profile ProfileCandidate
		rule    *ColumnWorkflowRule
	}
	targets := make([]dispatchTarget, 0, 2)
	seen := make(map[string]struct{})
	if dispatchedSwarmLeadProfileID != "" {
		seen[dispatchedSwarmLeadProfileID] = struct{}{}
	}
	addTarget := func(p ProfileCandidate, rule *ColumnWorkflowRule) {
		if p.ID == "" {
			return
		}
		// Prevent self-trigger loops when an agent updates a task itself.
		if ev.ActorProfileID != "" && p.ID == ev.ActorProfileID {
			return
		}
		if _, dup := seen[p.ID]; dup {
			return
		}
		seen[p.ID] = struct{}{}
		targets = append(targets, dispatchTarget{profile: p, rule: rule})
	}

	if ev.StatusChanged && (boardID != "" || channelID != "" || projectID != "") {
		rules, rulesErr := d.store.WorkflowRulesForStatus(ctx, ev.OrgID, boardID, channelID, projectID, ev.Task.Status)
		if rulesErr == nil && len(rules) > 0 {
			eventKind := "task_created"
			if strings.TrimSpace(ev.PreviousStatus) != "" {
				eventKind = "task_moved"
			}
			matched := EvaluateColumnWorkflowRules(rules, ColumnWorkflowEvent{
				EventKind:      eventKind,
				PreviousStatus: ev.PreviousStatus,
				Task:           ev.Task,
			})
			for i := range matched {
				r := matched[i]
				if prof, err := d.store.LookupProfile(ctx, ev.OrgID, r.ProfileID, ""); err == nil && prof != nil {
					ruleCopy := r
					addTarget(*prof, &ruleCopy)
				}
			}
		} else {
			// Legacy fallback: column has listener_profile_ids with no workflow_rules.
			if listeners, err := d.store.ListenersForStatus(ctx, ev.OrgID, boardID, channelID, projectID, ev.Task.Status); err == nil {
				for _, p := range listeners {
					addTarget(p, nil)
				}
			}
		}
	}
	if ev.NewlyAssignedProfileID != "" {
		if prof, err := d.store.LookupProfile(ctx, ev.OrgID, ev.NewlyAssignedProfileID, ""); err == nil && prof != nil {
			addTarget(*prof, nil)
		}
	}

	for _, target := range targets {
		taskToRun := ev.Task
		shouldClaim := taskToRun.Status == "queued"
		if target.rule != nil && (target.rule.ExecutionMode == "notify_only" || target.rule.ExecutionMode == "spawn_swarm_worker") {
			shouldClaim = false
		}
		// Atomically claim queued tasks so multiple listeners on Queued never double-run.
		if shouldClaim {
			v := taskToRun.ClaimVersion
			claimed, claimErr := d.store.ClaimTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, taskToRun.ID, ClaimTaskInput{
				ClaimedByType:        "profile",
				ClaimedByID:          target.profile.ID,
				ExpectedClaimVersion: &v,
			})
			if claimErr != nil || claimed == nil {
				// Another listener already claimed this task.
				continue
			}
			taskToRun = *claimed
		}
		runEv := TaskRunEvent{
			OrgID:         ev.OrgID,
			ChannelID:     channelID,
			CallerUserID:  ev.CallerUserID,
			CallerIsAdmin: ev.CallerIsAdmin,
			Profile:       target.profile,
			Task:          taskToRun,
		}
		if target.rule != nil && target.rule.ExecutionMode == "spawn_swarm_worker" {
			go d.dispatchColumnSwarmWorker(context.Background(), runEv, target.rule)
		} else {
			go d.handleTaskRunWithRule(context.Background(), runEv, target.rule)
		}
		if shouldClaim {
			break
		}
	}
}

// HandleTaskRun executes a claimed task using the assigned Work Profile,
// posts the summary to the linked channel when present, attaches the run's chat_id,
// and transitions the task from in_progress to needs_review (or blocked on failure)
// if the agent did not already update it.
func (d *AgentDispatcher) HandleTaskRun(ctx context.Context, ev TaskRunEvent) {
	if ev.Task.AssigneeType != nil && *ev.Task.AssigneeType == "swarm" && ev.Task.AssigneeID != nil && strings.TrimSpace(*ev.Task.AssigneeID) != "" {
		if swarm, err := d.store.GetAgentSwarm(ctx, ev.OrgID, strings.TrimSpace(*ev.Task.AssigneeID)); err == nil && swarm != nil {
			d.DispatchSwarmLead(ctx, ev, *swarm)
			return
		}
	}
	d.handleTaskRunWithRule(ctx, ev, nil)
}

// DispatchSwarmLead starts or resumes a Swarm-assigned task through the
// dedicated Swarm Lead flow (allocating a monotonic Lead handle when needed).
func (d *AgentDispatcher) DispatchSwarmLead(ctx context.Context, ev TaskRunEvent, swarm AgentSwarm) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}
	ev.Profile.SessionMode = "per_task"
	ev.Profile.SingletonChatID = ""

	if existingLead, err := d.store.LookupSwarmLead(ctx, ev.OrgID, ev.Task.ID); err == nil && existingLead != nil {
		d.DispatchSwarmMember(ctx, SwarmDispatchEvent{
			OrgID:          ev.OrgID,
			TaskID:         ev.Task.ID,
			MemberID:       existingLead.ID,
			CallerUserID:   ev.CallerUserID,
			CallerIsAdmin:  ev.CallerIsAdmin,
			TriggerSummary: "Task run triggered manually by a team member.",
			PostFinalText:  true,
		})
		return
	}

	leadHandle := d.store.AllocateProfileInstanceHandle(ctx, ev.OrgID, ev.Profile.ID, ev.Profile.Slug)
	leadMember, err := d.store.AddSwarmMember(ctx, ev.OrgID, ev.Task.ID, AddSwarmMemberInput{
		ProfileID: ev.Profile.ID,
		Handle:    leadHandle,
		Role:      SwarmRoleLead,
		Brief:     strings.TrimSpace(swarm.Description),
	})
	if err != nil {
		d.logger.Warn("swarm lead manual dispatch: failed to register lead", "task_id", ev.Task.ID, "swarm_id", swarm.ID, "err", err)
		return
	}
	swarmCopy := swarm
	memberCopy := leadMember
	d.handleTaskRunWithContext(ctx, ev, nil, &swarmCopy, &memberCopy)
}

func (d *AgentDispatcher) handleTaskRunWithRule(ctx context.Context, ev TaskRunEvent, rule *ColumnWorkflowRule) {
	d.handleTaskRunWithContext(ctx, ev, rule, nil, nil)
}

// dispatchColumnSwarmWorker handles a column workflow rule configured with
// execution_mode = "spawn_swarm_worker" by creating a dedicated worker member
// for ev.Profile (never reusing an existing Lead) and dispatching that worker.
func (d *AgentDispatcher) dispatchColumnSwarmWorker(ctx context.Context, ev TaskRunEvent, rule *ColumnWorkflowRule) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}
	brief := ""
	if rule != nil {
		brief = strings.TrimSpace(rule.Instructions)
	}
	var worker *TaskSwarmMember
	if state, err := d.store.GetTaskSwarmInternal(ctx, ev.OrgID, ev.Task.ID); err == nil {
		for i := range state.Members {
			m := &state.Members[i]
			if m.Role == SwarmRoleWorker && m.ProfileID == ev.Profile.ID && m.Status != SwarmStatusDone {
				worker = m
				break
			}
		}
	}
	if worker == nil {
		added, err := d.store.AddSwarmMember(ctx, ev.OrgID, ev.Task.ID, AddSwarmMemberInput{
			ProfileID:   ev.Profile.ID,
			ProfileSlug: ev.Profile.Slug,
			Role:        SwarmRoleWorker,
			Brief:       brief,
		})
		if err != nil {
			d.logger.Warn("column workflow spawn_swarm_worker: add worker failed", "task_id", ev.Task.ID, "profile_id", ev.Profile.ID, "err", err)
			return
		}
		worker = &added
	}
	triggerSummary := fmt.Sprintf("Column workflow rule triggered on %s.", taskStatusDisplayLabel(ev.Task.Status))
	if brief != "" {
		triggerSummary += "\n\nWorkflow instructions:\n" + brief
	}
	d.DispatchSwarmMember(ctx, SwarmDispatchEvent{
		OrgID:          ev.OrgID,
		TaskID:         ev.Task.ID,
		MemberID:       worker.ID,
		CallerUserID:   ev.CallerUserID,
		CallerIsAdmin:  ev.CallerIsAdmin,
		TriggerSummary: triggerSummary,
		PostFinalText:  true,
	})
}

// FormatTaskRunPrompt builds the prompt sent to an assigned agent for a task run.
func FormatTaskRunPrompt(chName, chTopic, channelID, projectID, profileName string, task ChannelTask, rule *ColumnWorkflowRule, swarm *AgentSwarm, leadHandle ...string) string {
	var b strings.Builder
	taskKey := strings.TrimSpace(task.TaskKey)
	if channelID != "" {
		if taskKey != "" {
			fmt.Fprintf(&b, "You have been assigned task %s on channel #%s.\n", taskKey, chName)
		} else {
			fmt.Fprintf(&b, "You have been assigned a task on channel #%s.\n", chName)
		}
		if topic := strings.TrimSpace(chTopic); topic != "" {
			fmt.Fprintf(&b, "Channel topic: %s\n", topic)
		}
		b.WriteString("\n")
		if taskKey != "" {
			fmt.Fprintf(&b, "Task Key: %s\n", taskKey)
		}
		fmt.Fprintf(&b, "Task ID: %s\nChannel ID: %s\n", task.ID, channelID)
	} else {
		if taskKey != "" {
			fmt.Fprintf(&b, "You have been assigned task %s.\n\n", taskKey)
			fmt.Fprintf(&b, "Task Key: %s\n", taskKey)
		} else {
			b.WriteString("You have been assigned a task.\n\n")
		}
		fmt.Fprintf(&b, "Task ID: %s\n", task.ID)
	}
	if projectID != "" {
		fmt.Fprintf(&b, "Project ID: %s\n", projectID)
	}
	fmt.Fprintf(&b, "Title: %s\n", task.Title)
	if desc := strings.TrimSpace(task.Description); desc != "" {
		fmt.Fprintf(&b, "Description:\n%s\n", desc)
	}
	if section := FormatWorkflowRulePromptSection(rule); section != "" {
		b.WriteString(section)
	}
	if swarm != nil {
		if section := FormatSwarmLeadPromptSection(swarm, task.SwarmInstanceSlug, leadHandle...); section != "" {
			b.WriteString(section)
		}
	}
	fmt.Fprintf(&b, "\n%s\n", TaskReferenceFormattingRule)
	fmt.Fprintf(&b, "\nComplete this task as %s and provide a concise summary of your work.", profileName)
	return b.String()
}

func (d *AgentDispatcher) handleTaskRunWithContext(ctx context.Context, ev TaskRunEvent, rule *ColumnWorkflowRule, swarm *AgentSwarm, preRegisteredLead *TaskSwarmMember) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}

	runCtx, cancel := d.runContext(ctx)
	defer cancel()

	channelID := strings.TrimSpace(ev.ChannelID)
	if channelID == "" && ev.Task.ChannelID != nil {
		channelID = strings.TrimSpace(*ev.Task.ChannelID)
	}
	projectID := ""
	if ev.Task.ProjectID != nil {
		projectID = strings.TrimSpace(*ev.Task.ProjectID)
	}

	profileName := strings.TrimSpace(ev.Profile.Label)
	if profileName == "" {
		profileName = ev.Profile.Slug
	}

	var chName, chTopic string
	if channelID != "" {
		chName, chTopic, _ = d.store.GetChannelMeta(runCtx, ev.OrgID, channelID)
	}

	// Ensure the assigned profile is registered as the Task's Swarm Lead and atomically claimed for this turn.
	// Independent column workflow listeners (rule != nil) must NOT claim or overwrite a different existing Swarm Lead.
	var leadMember *TaskSwarmMember
	if preRegisteredLead != nil {
		if claimed, ok, cerr := d.store.ClaimSwarmMemberForTurnWithCaller(runCtx, ev.OrgID, ev.Task.ID, preRegisteredLead.ID, ev.CallerUserID, ev.CallerIsAdmin); cerr == nil && ok && claimed != nil {
			leadMember = claimed
		} else if cerr == nil && !ok {
			_, _ = d.store.MarkSwarmMemberPendingWakeupWithCaller(runCtx, ev.OrgID, ev.Task.ID, preRegisteredLead.ID, "New lead task run requested while already working.", ev.CallerUserID, ev.CallerIsAdmin)
			return
		} else {
			d.logger.Warn("swarm lead claim failed", "task_id", ev.Task.ID, "err", cerr)
			return
		}
	} else {
		independentListener := false
		if rule != nil {
			if existingLead, lerr := d.store.LookupSwarmLead(runCtx, ev.OrgID, ev.Task.ID); lerr == nil && existingLead != nil && existingLead.ProfileID != ev.Profile.ID {
				independentListener = true
			}
		}
		if !independentListener {
			if m, lerr := d.store.EnsureSwarmLead(runCtx, ev.OrgID, ev.Task.ID, ev.Profile.ID, ""); lerr == nil {
				if claimed, ok, cerr := d.store.ClaimSwarmMemberForTurnWithCaller(runCtx, ev.OrgID, ev.Task.ID, m.ID, ev.CallerUserID, ev.CallerIsAdmin); cerr == nil && ok && claimed != nil {
					leadMember = claimed
				} else if cerr == nil && !ok {
					_, _ = d.store.MarkSwarmMemberPendingWakeupWithCaller(runCtx, ev.OrgID, ev.Task.ID, m.ID, "New lead task run requested while already working.", ev.CallerUserID, ev.CallerIsAdmin)
					return
				} else {
					d.logger.Warn("swarm lead claim failed", "task_id", ev.Task.ID, "err", cerr)
					return
				}
			}
		}
	}

	leadHandle := normalizeSwarmHandle(ev.Profile.Slug)
	if leadMember != nil && strings.TrimSpace(leadMember.Handle) != "" {
		leadHandle = strings.TrimSpace(leadMember.Handle)
	}
	prompt := FormatTaskRunPrompt(chName, chTopic, channelID, projectID, profileName, ev.Task, rule, swarm, leadHandle)

	metadata := map[string]string{
		"source":   "channel_task",
		"internal": "true",
		"task_id":  ev.Task.ID,
	}
	if swarm != nil {
		metadata["source"] = "task_swarm_lead"
		metadata["swarm_id"] = swarm.ID
		if slug := strings.TrimSpace(ev.Task.SwarmInstanceSlug); slug != "" {
			metadata["swarm_instance_slug"] = slug
		}
		if pool := strings.TrimSpace(swarm.MachinePool); pool != "" {
			metadata["machine_pool"] = pool
		}
		// Force fresh task-specific execution (never reuse a persistent singleton chat).
		metadata["session_mode"] = "per_task"
		metadata["force_new_session"] = "true"
	} else if ev.Profile.SessionMode == "singleton" && !d.store.IsTaskOrgVisible(runCtx, ev.OrgID, ev.Task.ID) {
		metadata["session_mode"] = "per_task"
	}
	if leadMember != nil {
		metadata["swarm_member_id"] = leadMember.ID
		metadata["swarm_handle"] = leadMember.Handle
		metadata["swarm_turn_count"] = fmt.Sprintf("%d", leadMember.TurnCount)
		if swarm == nil && leadMember.ChatID != nil && strings.TrimSpace(*leadMember.ChatID) != "" {
			leadChat := strings.TrimSpace(*leadMember.ChatID)
			if d.store.IsTaskOrgVisible(runCtx, ev.OrgID, ev.Task.ID) || !d.store.IsProfileSingletonChat(runCtx, ev.OrgID, leadMember.ProfileID, leadChat) {
				metadata["chat_id"] = leadChat
			} else {
				metadata["force_new_session"] = "true"
			}
		}
	}
	if channelID != "" {
		metadata["channel_id"] = channelID
	}
	if projectID != "" {
		metadata["project_id"] = projectID
	}

	runStartedAt := time.Now().UTC()
	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, ev.Profile.Slug, prompt, metadata)

	failed := false
	var replyBody string
	if err != nil {
		failed = true
		d.logger.Warn("task run failed", "channel_id", channelID, "task_id", ev.Task.ID, "profile", ev.Profile.Slug, "err", err)
		replyBody = fmt.Sprintf("Task \"%s\" could not be completed: %s", ev.Task.Title, conciseErr(err.Error()))
	} else if res.Status == "failed" || res.Status == "cancelled" {
		failed = true
		msg := strings.TrimSpace(res.ErrorMessage)
		if msg == "" {
			msg = "the run " + res.Status
		}
		replyBody = fmt.Sprintf("Task \"%s\" could not be completed: %s", ev.Task.Title, conciseErr(msg))
	} else {
		replyBody = strings.TrimSpace(res.FinalText)
		if replyBody == "" && leadMember == nil {
			replyBody = fmt.Sprintf("Completed task \"%s\".", ev.Task.Title)
		}
	}

	postCtx, postCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer postCancel()

	actorLabel := profileName
	if inst := d.store.GetChatTitle(postCtx, res.ChatID); inst != "" {
		actorLabel = inst
	}

	var (
		leadHadPendingWakeup       bool
		leadPendingNote            string
		leadPendingCallerUserID    string
		leadPendingCallerIsAdmin   bool
		leadFinalStatus            string
		leadMemberID               string
	)
	if leadMember != nil {
		leadMemberID = leadMember.ID
		nextLeadStatus := SwarmStatusIdle
		if failed {
			nextLeadStatus = SwarmStatusFailed
		}
		if updatedLead, hadPending, note, callerID, callerAdmin, cerr := d.store.CompleteSwarmMemberTurnWithCaller(postCtx, ev.OrgID, ev.Task.ID, leadMember.ID, nextLeadStatus, strings.TrimSpace(res.ChatID), leadMember.TurnCount); cerr == nil {
			leadHadPendingWakeup = hadPending
			leadPendingNote = note
			leadPendingCallerUserID = callerID
			leadPendingCallerIsAdmin = callerAdmin
			leadFinalStatus = updatedLead.Status
		} else {
			d.logger.Warn("swarm lead completion rejected", "task_id", ev.Task.ID, "err", cerr)
			return
		}
	}

	if channelID != "" {
		parentMsgID := ""
		if ev.Task.SourceMessageID != nil {
			parentMsgID = *ev.Task.SourceMessageID
		}
		if posted, postErr := d.store.PostAgentMessage(postCtx, ev.OrgID, channelID, parentMsgID, ev.Profile.ID, actorLabel, replyBody); postErr != nil {
			d.logger.Warn("channel task post reply failed", "channel_id", channelID, "task_id", ev.Task.ID, "profile", ev.Profile.Slug, "err", postErr)
		} else {
			d.notifyAgentMessageMentions(postCtx, ev.OrgID, channelID, posted)
		}
	}

	chatID := strings.TrimSpace(res.ChatID)
	commentMeta := map[string]any{}
	if crypto.IsUUID(chatID) {
		commentMeta["chat_id"] = chatID
		if seq := d.store.LatestChatMessageSeq(postCtx, chatID); seq > 0 {
			commentMeta["message_seq"] = seq
		}
	}
	if originChatID, originSeq := d.store.LookupTaskOriginChat(postCtx, ev.OrgID, ev.Task.ID); originChatID != "" && originChatID != chatID {
		commentMeta["origin_chat_id"] = originChatID
		if originSeq > 0 {
			commentMeta["origin_message_seq"] = originSeq
		}
	}

	leadSenderHandle := ""
	if leadMemberID != "" {
		leadSenderHandle = leadHandle
	}
	if failed {
		d.store.RecordTaskEventWithMetadata(postCtx, ev.OrgID, ev.Task.ID, nil, &ev.Profile.ID, actorLabel, replyBody, commentMeta)
	} else if !d.store.HasAgentCommentSince(postCtx, ev.OrgID, ev.Task.ID, ev.Profile.ID, leadMemberID, runStartedAt) {
		if _, postErr := d.store.PostAgentTaskCommentWithSenderAndMetadata(postCtx, ev.OrgID, ev.Task.ID, ev.Profile.ID, actorLabel, leadMemberID, leadSenderHandle, replyBody, commentMeta); postErr != nil {
			d.logger.Warn("task post agent comment failed", "task_id", ev.Task.ID, "profile", ev.Profile.Slug, "err", postErr)
		}
	}

	taskClosed := false
	if current, getErr := d.store.GetTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.Task.ID); getErr == nil && current != nil {
		taskClosed = isClosedTaskStatus(current.Status)
		patch := UpdateTaskPatch{
			ActorProfileID:    ev.Profile.ID,
			ActorProfileLabel: actorLabel,
		}
		shouldUpdate := false
		isNotifyOnly := rule != nil && rule.ExecutionMode == "notify_only"
		ownsTaskRun := !isNotifyOnly && (leadMember != nil || rule == nil)
		if ownsTaskRun {
			if cid := strings.TrimSpace(res.ChatID); cid != "" && crypto.IsUUID(cid) && (current.ChatID == nil || *current.ChatID != cid) {
				patch.ChatID = &cid
				shouldUpdate = true
			}
		}
		if current.Status == "in_progress" {
			// Swarm tasks and profile-assigned tasks with active/unacknowledged delegated
			// workers are orchestrated across multiple turns; never force in_progress ->
			// needs_review while delegated work is still in flight.
			// Notify-only rules and independent column listeners never override task status
			// unless an explicit AutoMoveToStatus is configured on the rule.
			hasActiveDelegations := false
			if !failed && d.store.pool != nil {
				_ = d.store.pool.QueryRow(postCtx, `
					SELECT EXISTS(
						SELECT 1 FROM swarm_delegations
						WHERE task_id = $1::uuid AND org_id = $2::uuid
						  AND acknowledged_at IS NULL
						  AND outcome IS DISTINCT FROM 'cancelled'
					) OR EXISTS(
						SELECT 1 FROM task_swarm_members
						WHERE task_id = $1::uuid AND org_id = $2::uuid
						  AND role <> 'lead'
						  AND status IN ('working', 'idle')
					)`,
					ev.Task.ID, ev.OrgID,
				).Scan(&hasActiveDelegations)
			}
			pausedCancellation := leadFinalStatus == SwarmStatusPaused || current.SwarmPaused != 0
			if ownsTaskRun && !pausedCancellation && ((swarm == nil && !hasActiveDelegations) || failed) {
				nextStatus := "needs_review"
				if failed {
					nextStatus = "blocked"
				} else if rule != nil {
					if target := normalizeBoardStatusSlug(rule.AutoMoveToStatus); target != "" {
						nextStatus = target
					}
				}
				patch.Status = &nextStatus
				shouldUpdate = true
			} else if !failed && rule != nil {
				if target := normalizeBoardStatusSlug(rule.AutoMoveToStatus); target != "" && current.Status != target {
					patch.Status = &target
					shouldUpdate = true
				}
			}
		} else if !failed && rule != nil && current.Status == ev.Task.Status {
			if target := normalizeBoardStatusSlug(rule.AutoMoveToStatus); target != "" && current.Status != target {
				patch.Status = &target
				shouldUpdate = true
			}
		}
		if shouldUpdate {
			if updatedTask, updErr := d.store.UpdateTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.Task.ID, patch); updErr != nil {
				d.logger.Warn("task status update failed", "channel_id", channelID, "task_id", ev.Task.ID, "err", updErr)
			} else {
				if updatedTask != nil {
					taskClosed = isClosedTaskStatus(updatedTask.Status)
				}
				if len(commentMeta) > 0 {
					d.store.EnrichRecentTaskEventsMetadata(postCtx, ev.OrgID, ev.Task.ID, ev.Profile.ID, commentMeta)
				}
			}
		}
	}

	if leadMember != nil && leadHadPendingWakeup && !failed && leadFinalStatus == SwarmStatusIdle && !taskClosed {
		if latestSwarm, serr := d.store.GetTaskSwarmInternal(postCtx, ev.OrgID, ev.Task.ID); serr == nil && !latestSwarm.Paused {
			if latestSwarm.MaxTurns <= 0 || latestSwarm.TotalTurns < latestSwarm.MaxTurns {
				summary := strings.TrimSpace(leadPendingNote)
				if summary == "" {
					summary = "Worker or team updates arrived while your initial Lead turn was running. Review the latest Task Message Board messages and continue."
				}
				wakeupCallerUserID := ev.CallerUserID
				wakeupCallerIsAdmin := ev.CallerIsAdmin
				if crypto.IsUUID(leadPendingCallerUserID) {
					wakeupCallerUserID = leadPendingCallerUserID
					wakeupCallerIsAdmin = leadPendingCallerIsAdmin
				}
				go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
					OrgID:          ev.OrgID,
					TaskID:         ev.Task.ID,
					MemberID:       leadMember.ID,
					CallerUserID:   wakeupCallerUserID,
					CallerIsAdmin:  wakeupCallerIsAdmin,
					TriggerSummary: summary,
					PostFinalText:  false,
				})
			}
		}
	}
}

// HandleTaskCommentMention routes human messages on a Task Message Board:
//   - If the task has a Swarm Roster and the comment @mentions specific worker handle(s),
//     wake ONLY those workers (Design A targeted steering).
//   - Else if the task has a Swarm Lead and no other org profile is @mentioned,
//     wake ONLY the Lead (plain human message steers the swarm without waking all workers).
//   - Otherwise fall back to @Profile mention matching.
func (d *AgentDispatcher) HandleTaskCommentMention(ctx context.Context, ev TaskCommentTriggerEvent) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}

	if ev.Comment.ParentCommentID != nil && ev.Comment.AuthorUserID != nil {
		var worker string
		if err := d.store.pool.QueryRow(ctx, `SELECT worker_id::text FROM swarm_delegations WHERE org_id=$1 AND task_id=$2 AND answer_id=$3 AND outcome IS NULL`, ev.OrgID, ev.TaskID, ev.Comment.ID).Scan(&worker); err == nil {
			d.DispatchSwarmMember(ctx, SwarmDispatchEvent{OrgID: ev.OrgID, TaskID: ev.TaskID, MemberID: worker, CallerUserID: ev.CallerUserID, CallerIsAdmin: ev.CallerIsAdmin, TriggerMessage: &ev.Comment, TriggerSummary: "A human answered your decision request. Read the answer with task_swarm_assignment."})
			return
		}
	}
	// Explicit mentions take precedence over general steering.
	if swarm, err := d.store.GetTaskSwarmInternal(ctx, ev.OrgID, ev.TaskID); err == nil && len(swarm.Members) > 0 && !swarm.Paused {
		if mentionedWorkers := matchSwarmMembersInBody(ev.Comment.Body, swarm.Members); len(mentionedWorkers) > 0 {
			dispatched := make(map[string]struct{}, len(mentionedWorkers))
			for _, m := range mentionedWorkers {
				if m.ProfileID != "" {
					dispatched[m.ProfileID] = struct{}{}
				}
				msgCopy := ev.Comment
				targetID := m.ID
				go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
					OrgID:          ev.OrgID,
					TaskID:         ev.TaskID,
					MemberID:       targetID,
					CallerUserID:   ev.CallerUserID,
					CallerIsAdmin:  ev.CallerIsAdmin,
					TriggerMessage: &msgCopy,
					PostFinalText:  true,
				})
			}
			d.dispatchCommentWorkflowRules(ctx, ev, dispatched)
			return
		}
		// No explicit swarm handle mentioned: if there is no external @Profile mention,
		// route plain human steering to the Swarm Lead.
		externalMatch := false
		if strings.Contains(ev.Comment.Body, "@") && d.listProfiles != nil {
			if profiles, perr := d.listProfiles(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin); perr == nil {
				externalMatch = len(MatchMentionedProfiles(ev.Comment.Body, profiles)) > 0
			}
		}
		if !externalMatch {
			for _, m := range swarm.Members {
				if m.Role == SwarmRoleLead && m.Status != SwarmStatusPaused && m.Status != SwarmStatusDone {
					dispatched := map[string]struct{}{}
					if m.ProfileID != "" {
						dispatched[m.ProfileID] = struct{}{}
					}
					msgCopy := ev.Comment
					targetID := m.ID
					go d.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
						OrgID:          ev.OrgID,
						TaskID:         ev.TaskID,
						MemberID:       targetID,
						CallerUserID:   ev.CallerUserID,
						CallerIsAdmin:  ev.CallerIsAdmin,
						TriggerMessage: &msgCopy,
						PostFinalText:  true,
					})
					d.dispatchCommentWorkflowRules(ctx, ev, dispatched)
					return
				}
			}
		}
	}

	if d.listProfiles == nil || !strings.Contains(ev.Comment.Body, "@") {
		d.dispatchCommentWorkflowRules(ctx, ev, nil)
		return
	}

	profiles, err := d.listProfiles(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin)
	if err != nil {
		d.logger.Warn("task comment agent dispatch: list profiles failed", "task_id", ev.TaskID, "err", err)
		return
	}
	matched := MatchMentionedProfiles(ev.Comment.Body, profiles)
	if len(matched) == 0 {
		d.dispatchCommentWorkflowRules(ctx, ev, nil)
		return
	}

	task, err := d.store.GetTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.TaskID)
	if err != nil || task == nil {
		d.logger.Warn("task comment agent dispatch: get task failed", "task_id", ev.TaskID, "err", err)
		return
	}

	comments, err := d.store.ListTaskComments(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.TaskID)
	if err != nil {
		comments = []TaskComment{ev.Comment}
	} else if len(comments) > defaultThreadContextLimit {
		comments = comments[len(comments)-defaultThreadContextLimit:]
	}

	dispatched := make(map[string]struct{}, len(matched))
	for _, prof := range matched {
		dispatched[prof.ID] = struct{}{}
		d.runOneTaskComment(ctx, ev, task, prof, comments, nil)
	}
	d.dispatchCommentWorkflowRules(ctx, ev, dispatched)
}

func (d *AgentDispatcher) dispatchCommentWorkflowRules(ctx context.Context, ev TaskCommentTriggerEvent, alreadyDispatched map[string]struct{}) {
	task, err := d.store.GetTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.TaskID)
	if err != nil || task == nil {
		return
	}
	boardID := strings.TrimSpace(derefStr(task.BoardID))
	channelID := ""
	if task.ChannelID != nil {
		channelID = strings.TrimSpace(*task.ChannelID)
	}
	projectID := ""
	if task.ProjectID != nil {
		projectID = strings.TrimSpace(*task.ProjectID)
	}
	if boardID == "" && channelID == "" && projectID == "" {
		return
	}
	rules, err := d.store.WorkflowRulesForStatus(ctx, ev.OrgID, boardID, channelID, projectID, task.Status)
	if err != nil || len(rules) == 0 {
		return
	}
	matched := EvaluateColumnWorkflowRules(rules, ColumnWorkflowEvent{
		EventKind: "comment_created",
		Task:      *task,
	})
	if len(matched) == 0 {
		return
	}
	comments, err := d.store.ListTaskComments(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.TaskID)
	if err != nil {
		comments = []TaskComment{ev.Comment}
	} else if len(comments) > defaultThreadContextLimit {
		comments = comments[len(comments)-defaultThreadContextLimit:]
	}
	seen := make(map[string]struct{}, len(alreadyDispatched)+len(matched))
	for id := range alreadyDispatched {
		seen[id] = struct{}{}
	}
	for i := range matched {
		r := matched[i]
		if _, dup := seen[r.ProfileID]; dup {
			continue
		}
		if ev.Comment.AuthorProfileID != nil && *ev.Comment.AuthorProfileID == r.ProfileID {
			continue
		}
		prof, perr := d.store.LookupProfile(ctx, ev.OrgID, r.ProfileID, "")
		if perr != nil || prof == nil {
			continue
		}
		seen[r.ProfileID] = struct{}{}
		ruleCopy := r
		if ruleCopy.ExecutionMode == "spawn_swarm_worker" {
			runEv := TaskRunEvent{
				OrgID:         ev.OrgID,
				ChannelID:     derefStr(task.ChannelID),
				CallerUserID:  ev.CallerUserID,
				CallerIsAdmin: ev.CallerIsAdmin,
				Profile:       *prof,
				Task:          *task,
			}
			d.dispatchColumnSwarmWorker(ctx, runEv, &ruleCopy)
			continue
		}
		d.runOneTaskComment(ctx, ev, task, *prof, comments, &ruleCopy)
	}
}

func (d *AgentDispatcher) runOneTaskComment(
	ctx context.Context,
	ev TaskCommentTriggerEvent,
	task *ChannelTask,
	prof ProfileCandidate,
	comments []TaskComment,
	rule *ColumnWorkflowRule,
) {
	runCtx, cancel := d.runContext(ctx)
	defer cancel()

	profileName := strings.TrimSpace(prof.Label)
	if profileName == "" {
		profileName = prof.Slug
	}

	var b strings.Builder
	if tk := strings.TrimSpace(task.TaskKey); tk != "" {
		fmt.Fprintf(&b, "You were mentioned in a comment on task %s \"%s\".\n\n", tk, task.Title)
		fmt.Fprintf(&b, "Task Key: %s\n", tk)
	} else {
		fmt.Fprintf(&b, "You were mentioned in a comment on task \"%s\".\n\n", task.Title)
	}
	fmt.Fprintf(&b, "Task ID: %s\n", task.ID)
	fmt.Fprintf(&b, "Status: %s\n", taskStatusDisplayLabel(task.Status))
	if desc := strings.TrimSpace(task.Description); desc != "" {
		fmt.Fprintf(&b, "Description:\n%s\n", desc)
	}
	if len(comments) > 0 {
		b.WriteString("\nRecent task activity and comments:\n")
		for _, c := range comments {
			speaker := strings.TrimSpace(c.AuthorLabel)
			if speaker == "" {
				speaker = "Member"
			}
			if c.Kind == "event" {
				fmt.Fprintf(&b, "* %s %s\n", speaker, strings.TrimSpace(c.Body))
			} else {
				fmt.Fprintf(&b, "[%s]: %s\n", speaker, strings.TrimSpace(c.Body))
			}
		}
	}
	latestSpeaker := strings.TrimSpace(ev.Comment.AuthorLabel)
	if latestSpeaker == "" {
		latestSpeaker = "Member"
	}
	fmt.Fprintf(&b, "\nLatest comment from %s:\n%s\n", latestSpeaker, strings.TrimSpace(ev.Comment.Body))
	if section := FormatWorkflowRulePromptSection(rule); section != "" {
		b.WriteString(section)
	}
	fmt.Fprintf(&b, "\n%s\n", TaskReferenceFormattingRule)
	fmt.Fprintf(&b, "\nRespond concisely and helpfully as %s to the latest comment.", profileName)

	sessionMode := prof.SessionMode
	if sessionMode == "singleton" && !d.store.IsTaskOrgVisible(runCtx, ev.OrgID, task.ID) {
		sessionMode = "per_task"
	}

	metadata := map[string]string{
		"source":       "task_comment",
		"internal":     "true",
		"task_id":      task.ID,
		"comment_id":   ev.Comment.ID,
		"session_mode": sessionMode,
	}
	if task.ChannelID != nil && *task.ChannelID != "" {
		metadata["channel_id"] = *task.ChannelID
	}
	if task.ProjectID != nil && *task.ProjectID != "" {
		metadata["project_id"] = *task.ProjectID
	}

	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, prof.Slug, b.String(), metadata)

	var replyBody string
	if err != nil {
		d.logger.Warn("task comment agent run failed", "task_id", task.ID, "profile", prof.Slug, "err", err)
		replyBody = fmt.Sprintf("I couldn't complete this request: %s", conciseErr(err.Error()))
	} else if res.Status == "failed" || res.Status == "cancelled" {
		msg := strings.TrimSpace(res.ErrorMessage)
		if msg == "" {
			msg = "the run " + res.Status
		}
		replyBody = fmt.Sprintf("I couldn't complete this request: %s", conciseErr(msg))
	} else {
		replyBody = strings.TrimSpace(res.FinalText)
		if replyBody == "" {
			replyBody = "Done."
		}
	}

	postCtx, postCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer postCancel()
	actorLabel := profileName
	if inst := d.store.GetChatTitle(postCtx, res.ChatID); inst != "" {
		actorLabel = inst
	}
	commentMeta := map[string]any{}
	if cid := strings.TrimSpace(res.ChatID); crypto.IsUUID(cid) {
		commentMeta["chat_id"] = cid
		if seq := d.store.LatestChatMessageSeq(postCtx, cid); seq > 0 {
			commentMeta["message_seq"] = seq
		}
	}
	failed := err != nil || res.Status == "failed" || res.Status == "cancelled"
	if _, postErr := d.store.PostAgentTaskCommentWithMetadata(postCtx, ev.OrgID, task.ID, prof.ID, actorLabel, replyBody, commentMeta); postErr != nil {
		d.logger.Warn("task comment agent post reply failed", "task_id", task.ID, "profile", prof.Slug, "err", postErr)
	}
	if !failed && rule != nil {
		if target := normalizeBoardStatusSlug(rule.AutoMoveToStatus); target != "" {
			if current, getErr := d.store.GetTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, task.ID); getErr == nil && current != nil && current.Status == task.Status && current.Status != target {
				patch := UpdateTaskPatch{
					Status:            &target,
					ActorProfileID:    prof.ID,
					ActorProfileLabel: actorLabel,
				}
				if _, updErr := d.store.UpdateTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, task.ID, patch); updErr != nil {
					d.logger.Warn("task comment workflow status update failed", "task_id", task.ID, "err", updErr)
				} else if len(commentMeta) > 0 {
					d.store.EnrichRecentTaskEventsMetadata(postCtx, ev.OrgID, task.ID, prof.ID, commentMeta)
				}
			}
		}
	}
}

// HandleMessage implements DeepSeek Super-Agent 3-tier routing for channel messages:
//   - Tier 1 (Fast Path, 0 LLM tokens): drops noise with no @mention and no active subscription.
//   - Tier 2 (Thread Subscription Table, 0 Router tokens): routes follow-up replies in a
//     subscribed channel thread straight to the subscribed worker thread(s), with optional
//     passive (wake: false) echo to a parent singleton thread.
//   - Tier 3 (Slow Path): resolves @Profile mentions (Model A singleton Unified Brain with
//     conversation envelopes vs Model B per-task isolated thread with auto-subscription).
func (d *AgentDispatcher) HandleMessage(ctx context.Context, ev AgentTriggerEvent) {
	if d == nil || d.store == nil || d.listProfiles == nil || d.runner == nil {
		return
	}

	rootMessageID := ev.Message.ID
	isReply := ev.Message.ParentMessageID != nil && *ev.Message.ParentMessageID != ""
	if isReply {
		rootMessageID = *ev.Message.ParentMessageID
	}

	hasMention := strings.Contains(ev.Message.Body, "@")

	// Tier 2: Check thread_subscriptions for reply threads so follow-up messages
	// route directly to subscribed workers without waking a persistent router.
	var subs []ThreadSubscription
	if isReply {
		if found, err := d.store.ListThreadSubscriptions(ctx, ev.OrgID, "channel_thread", ev.ChannelID+":"+rootMessageID); err == nil {
			subs = found
		}
	}

	// Tier 1: Fast path — no @mention and no subscribed worker => 0 LLM tokens.
	if !hasMention && len(subs) == 0 {
		return
	}

	profiles, err := d.listProfiles(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin)
	if err != nil {
		d.logger.Warn("channel agent dispatch: list profiles failed", "channel_id", ev.ChannelID, "err", err)
		return
	}
	var matched []ProfileCandidate
	if hasMention {
		matched = MatchMentionedProfiles(ev.Message.Body, profiles)
	}

	chName, chTopic, err := d.store.GetChannelMeta(ctx, ev.OrgID, ev.ChannelID)
	if err != nil {
		d.logger.Warn("channel agent dispatch: get channel meta failed", "channel_id", ev.ChannelID, "err", err)
		return
	}

	var contextMsgs []ChannelMessage
	if isReply {
		if rootMsg, err := d.store.GetMessageByID(ctx, ev.ChannelID, rootMessageID); err == nil && rootMsg != nil {
			contextMsgs = append(contextMsgs, *rootMsg)
		}
		replies, err := d.store.ListAllThreadReplies(ctx, ev.OrgID, ev.ChannelID, rootMessageID, defaultThreadContextLimit)
		if err == nil {
			contextMsgs = append(contextMsgs, replies...)
		}
	} else {
		recent, err := d.store.ListRecentTopLevelMessages(ctx, ev.OrgID, ev.ChannelID, defaultChannelContextLimit)
		if err == nil {
			contextMsgs = append(contextMsgs, recent...)
		}
	}
	if len(contextMsgs) == 0 {
		contextMsgs = []ChannelMessage{ev.Message}
	}

	// Tier 2 direct pass-through when reply thread has active subscriptions and no
	// explicit @mention overrides routing. Dispatch independent participants
	// concurrently so a long-running first participant never blocks admission of others.
	if len(matched) == 0 && len(subs) > 0 {
		profByID := make(map[string]ProfileCandidate, len(profiles))
		for _, p := range profiles {
			profByID[p.ID] = p
		}
		var wg sync.WaitGroup
		for _, sub := range subs {
			prof, ok := profByID[sub.ProfileID]
			if !ok {
				continue
			}
			subCopy := sub
			profCopy := prof
			wg.Add(1)
			go func() {
				defer wg.Done()
				d.runSubscribed(ctx, ev, subCopy, profCopy, chName, chTopic, rootMessageID, contextMsgs)
			}()
		}
		wg.Wait()
		return
	}

	// Tier 3: Explicit @mention routing. Reuse existing thread subscriptions for
	// already-participating profiles so repeated mentions do not spawn duplicate
	// execution chats or duplicate subscriptions on the same reply thread.
	subByProfileID := make(map[string]ThreadSubscription, len(subs))
	for _, sub := range subs {
		if _, exists := subByProfileID[sub.ProfileID]; !exists {
			subByProfileID[sub.ProfileID] = sub
		}
	}
	var wg sync.WaitGroup
	for _, prof := range matched {
		profCopy := prof
		sub, hasSub := subByProfileID[profCopy.ID]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if hasSub {
				d.runSubscribed(ctx, ev, sub, profCopy, chName, chTopic, rootMessageID, contextMsgs)
				return
			}
			d.runOne(ctx, ev, profCopy, chName, chTopic, rootMessageID, contextMsgs)
		}()
	}
	wg.Wait()
}

func (d *AgentDispatcher) runSubscribed(
	ctx context.Context,
	ev AgentTriggerEvent,
	sub ThreadSubscription,
	prof ProfileCandidate,
	chName, chTopic, rootMessageID string,
	contextMsgs []ChannelMessage,
) {
	runCtx, cancel := d.runContext(ctx)
	defer cancel()

	profileName := strings.TrimSpace(prof.Label)
	if profileName == "" {
		profileName = prof.Slug
	}
	isOrgChannel := d.store.IsChannelOrgVisible(runCtx, ev.OrgID, ev.ChannelID)
	useSingleton := prof.SessionMode == "singleton" && isOrgChannel
	targetChatID := sub.ChatID
	rebindSub := false
	if !isOrgChannel && prof.SingletonChatID != "" && strings.EqualFold(strings.TrimSpace(sub.ChatID), strings.TrimSpace(prof.SingletonChatID)) {
		targetChatID = ""
		rebindSub = true
	}

	prompt := formatChannelTriggerPrompt(chName, chTopic, ev.ChannelID, rootMessageID, &ev.Message, contextMsgs, profileName, useSingleton)
	metadata := map[string]string{
		"source":          "channel_subscription",
		"internal":        "true",
		"channel_id":      ev.ChannelID,
		"message_id":      ev.Message.ID,
		"root_message_id": rootMessageID,
	}
	if targetChatID != "" {
		metadata["target_chat_id"] = targetChatID
	} else {
		metadata["session_mode"] = "per_task"
	}
	if attCSV := formatChannelAttachmentIDs(ev.Message.Attachments); attCSV != "" {
		metadata["channel_attachment_ids"] = attCSV
	}

	if d.passiveEcho != nil && sub.ParentChatID != "" && !sub.WakeParent {
		speaker := strings.TrimSpace(ev.Message.AuthorLabel)
		if speaker == "" {
			speaker = "Member"
		}
		d.passiveEcho(ctx, sub.ParentChatID, fmt.Sprintf("[worker:%s · #%s] %s: %s", sub.ChatID, chName, speaker, strings.TrimSpace(ev.Message.Body)))
	}

	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, prof.Slug, prompt, metadata)
	if rebindSub && err == nil && crypto.IsUUID(res.ChatID) {
		_ = d.store.UnsubscribeThread(context.Background(), ev.OrgID, "channel_thread", ev.ChannelID+":"+rootMessageID, sub.ChatID)
		_, _ = d.store.SubscribeThread(context.Background(), ev.OrgID, "channel_thread", ev.ChannelID+":"+rootMessageID, res.ChatID, prof.ID, sub.ParentChatID, sub.WakeParent)
	}
	d.postAgentReply(ev.OrgID, ev.ChannelID, rootMessageID, prof, profileName, res, err)
}

func (d *AgentDispatcher) runOne(
	ctx context.Context,
	ev AgentTriggerEvent,
	prof ProfileCandidate,
	chName, chTopic, rootMessageID string,
	contextMsgs []ChannelMessage,
) {
	runCtx, cancel := d.runContext(ctx)
	defer cancel()

	profileName := strings.TrimSpace(prof.Label)
	if profileName == "" {
		profileName = prof.Slug
	}

	sessionMode := prof.SessionMode
	if sessionMode == "singleton" && !d.store.IsChannelOrgVisible(runCtx, ev.OrgID, ev.ChannelID) {
		sessionMode = "per_task"
	}

	prompt := formatChannelTriggerPrompt(chName, chTopic, ev.ChannelID, rootMessageID, &ev.Message, contextMsgs, profileName, sessionMode == "singleton")
	metadata := map[string]string{
		"source":          "channel_mention",
		"internal":        "true",
		"channel_id":      ev.ChannelID,
		"message_id":      ev.Message.ID,
		"root_message_id": rootMessageID,
		"session_mode":    sessionMode,
	}
	if attCSV := formatChannelAttachmentIDs(ev.Message.Attachments); attCSV != "" {
		metadata["channel_attachment_ids"] = attCSV
	}

	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, prof.Slug, prompt, metadata)

	// Auto-register Tier-2 subscription so follow-up replies in this channel thread
	// route straight to the participating agent without needing an explicit @mention.
	if err == nil && crypto.IsUUID(res.ChatID) {
		_, _ = d.store.SubscribeThread(context.Background(), ev.OrgID, "channel_thread", ev.ChannelID+":"+rootMessageID, res.ChatID, prof.ID, "", false)
	}

	d.postAgentReply(ev.OrgID, ev.ChannelID, rootMessageID, prof, profileName, res, err)
}

func (d *AgentDispatcher) postAgentReply(
	orgID, channelID, rootMessageID string,
	prof ProfileCandidate,
	profileName string,
	res HeadlessRunResult,
	err error,
) {
	var replyBody string
	if err != nil {
		d.logger.Warn("channel agent run failed", "channel_id", channelID, "profile", prof.Slug, "err", err)
		replyBody = fmt.Sprintf("I couldn't complete this request: %s", conciseErr(err.Error()))
	} else if res.Status == "failed" || res.Status == "cancelled" {
		msg := strings.TrimSpace(res.ErrorMessage)
		if msg == "" {
			msg = "the run " + res.Status
		}
		replyBody = fmt.Sprintf("I couldn't complete this request: %s", conciseErr(msg))
	} else {
		replyBody = strings.TrimSpace(res.FinalText)
		if replyBody == "" {
			replyBody = "Done."
		}
	}

	postCtx, postCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer postCancel()
	if posted, postErr := d.store.PostAgentMessage(postCtx, orgID, channelID, rootMessageID, prof.ID, profileName, replyBody); postErr != nil {
		d.logger.Warn("channel agent post reply failed", "channel_id", channelID, "profile", prof.Slug, "err", postErr)
	} else {
		d.notifyAgentMessageMentions(postCtx, orgID, channelID, posted)
	}
}

var structuredMentionRe = regexp.MustCompile(`\[@([^\]]+)\]\(/mention/(agent|person)/([^)\s]+)\)`)

// extractStructuredMentionIDs extracts exact IDs from inline structured mention
// objects: [@Display Name](/mention/agent/<id>) or [@Display Name](/mention/person/<id>).
func extractStructuredMentionIDs(body, kind string) map[string]struct{} {
	matches := structuredMentionRe.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if len(m) >= 4 && strings.EqualFold(m[2], kind) {
			id := strings.TrimSpace(m[3])
			if id != "" {
				out[id] = struct{}{}
			}
		}
	}
	return out
}

// formatStructuredMentionsPlain converts inline mention objects [@Label](/mention/...)
// into readable "@Label" text for LLM transcripts.
func formatStructuredMentionsPlain(body string) string {
	return structuredMentionRe.ReplaceAllString(body, "@$1")
}

// MatchMentionedProfiles returns every unique ProfileCandidate mentioned by
// inline structured mention [@Label](/mention/agent/<id>) or plain @Label/@Slug
// outside structured mention tokens in body.
func MatchMentionedProfiles(body string, profiles []ProfileCandidate) []ProfileCandidate {
	if !strings.Contains(body, "@") || len(profiles) == 0 {
		return nil
	}
	structuredIDs := extractStructuredMentionIDs(body, "agent")
	plainBody := structuredMentionRe.ReplaceAllString(body, " ")
	var out []ProfileCandidate
	seen := make(map[string]struct{})
	for _, p := range profiles {
		if _, dup := seen[p.ID]; dup {
			continue
		}
		_, matchedByID := structuredIDs[p.ID]
		if matchedByID || bodyMentionsToken(plainBody, p.Label) || bodyMentionsToken(plainBody, p.Slug) {
			seen[p.ID] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func formatChannelCoordinationContext(channelID, rootMessageID string) string {
	var b strings.Builder
	b.WriteString("Channel coordination context:\n")
	if cid := strings.TrimSpace(channelID); cid != "" {
		fmt.Fprintf(&b, "- source_channel_id: %s\n", cid)
	}
	if mid := strings.TrimSpace(rootMessageID); mid != "" {
		fmt.Fprintf(&b, "- source_message_id: %s\n", mid)
	}
	b.WriteString("- Available Guild MCP tools: `list_boards`, `list_swarms`, `list_machines`, `channel_task_create`, `channel_tasks_list`, `channel_post_message`.\n")
	b.WriteString("- When asked to investigate or execute work, call `list_boards` and `list_swarms`, create a task on the right board using `channel_task_create` with `board_id`, `source_channel_id`, `source_message_id`, `assignee_type: \"swarm\"`, and `assignee_id`, and reply concisely in the channel thread (or post follow-ups via `channel_post_message` using `source_channel_id` and `parent_message_id: source_message_id`).\n")
	return b.String()
}

func formatChannelTriggerPrompt(channelName, channelTopic, channelID, rootMessageID string, triggerMsg *ChannelMessage, messages []ChannelMessage, profileName string, singleton bool) string {
	var b strings.Builder
	if singleton {
		fmt.Fprintf(&b, "[conv: channel:%s:thread:%s · #%s]\n", channelID, rootMessageID, channelName)
	} else {
		fmt.Fprintf(&b, "You were mentioned in channel #%s.\n", channelName)
	}
	if topic := strings.TrimSpace(channelTopic); topic != "" {
		fmt.Fprintf(&b, "Channel topic: %s\n", topic)
	}
	b.WriteString("\n")
	b.WriteString(formatChannelCoordinationContext(channelID, rootMessageID))

	triggerMessageID := ""
	if triggerMsg != nil {
		triggerMessageID = triggerMsg.ID
	}
	var prior []ChannelMessage
	var trigger *ChannelMessage
	for i := range messages {
		if triggerMessageID != "" && messages[i].ID == triggerMessageID {
			m := messages[i]
			trigger = &m
		} else {
			prior = append(prior, messages[i])
		}
	}
	if trigger == nil {
		if triggerMsg != nil {
			m := *triggerMsg
			trigger = &m
		} else if len(messages) > 0 {
			m := messages[len(messages)-1]
			trigger = &m
			prior = messages[:len(messages)-1]
		}
	}

	if len(prior) > 0 {
		b.WriteString("\nEarlier channel messages (background context ONLY — already handled; do NOT re-act on or create duplicate tasks for these):\n")
		for _, m := range prior {
			speaker := strings.TrimSpace(m.AuthorLabel)
			if speaker == "" {
				speaker = "Member"
			}
			body := strings.TrimSpace(formatStructuredMentionsPlain(m.Body))
			if runes := []rune(body); len(runes) > 300 {
				body = string(runes[:300]) + "..."
			}
			fmt.Fprintf(&b, "[%s]: %s\n", speaker, body)
		}
	}
	if trigger != nil {
		speaker := strings.TrimSpace(trigger.AuthorLabel)
		if speaker == "" {
			speaker = "Member"
		}
		b.WriteString("\nCurrent message that tagged you (ACT ONLY ON THIS MESSAGE):\n")
		fmt.Fprintf(&b, "[%s]: %s\n", speaker, strings.TrimSpace(formatStructuredMentionsPlain(trigger.Body)))
	}
	fmt.Fprintf(&b, "\n%s\n", TaskReferenceFormattingRule)
	if singleton {
		fmt.Fprintf(&b, "\nRespond concisely and helpfully as %s to the triggering message above.", profileName)
	} else {
		fmt.Fprintf(&b, "\nRespond concisely and helpfully as %s to the triggering message above (do NOT re-act on earlier messages).", profileName)
	}
	return b.String()
}

// FormatTranscript builds a speaker-attributed channel/thread prompt for an @mentioned Profile.
func FormatTranscript(channelName, channelTopic string, messages []ChannelMessage, profileName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You were mentioned in channel #%s.\n", channelName)
	if topic := strings.TrimSpace(channelTopic); topic != "" {
		fmt.Fprintf(&b, "Channel topic: %s\n", topic)
	}
	b.WriteString("\nConversation context:\n")
	for _, m := range messages {
		speaker := strings.TrimSpace(m.AuthorLabel)
		if speaker == "" {
			speaker = "Member"
		}
		fmt.Fprintf(&b, "[%s]: %s\n", speaker, strings.TrimSpace(formatStructuredMentionsPlain(m.Body)))
	}
	fmt.Fprintf(&b, "\nRespond concisely and helpfully as %s to the latest message.", profileName)
	return b.String()
}

// bodyMentionsToken checks whether body contains @target at valid word boundaries
// (case-insensitive) without false-matching email addresses or longer identifier prefixes.
func bodyMentionsToken(body, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	lowerBody := strings.ToLower(body)
	needle := "@" + strings.ToLower(target)

	offset := 0
	for offset < len(lowerBody) {
		idx := strings.Index(lowerBody[offset:], needle)
		if idx < 0 {
			return false
		}
		absIdx := offset + idx
		endIdx := absIdx + len(needle)

		beforeOK := true
		if absIdx > 0 {
			r, _ := utf8.DecodeLastRuneInString(lowerBody[:absIdx])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '.' || r == '-' {
				beforeOK = false
			}
		}

		afterOK := true
		if endIdx < len(lowerBody) {
			r, _ := utf8.DecodeRuneInString(lowerBody[endIdx:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
				afterOK = false
			}
		}

		if beforeOK && afterOK {
			return true
		}
		offset = absIdx + 1
	}
	return false
}

func formatChannelAttachmentIDs(atts []ChannelAttachment) string {
	if len(atts) == 0 {
		return ""
	}
	ids := make([]string, 0, len(atts))
	for _, att := range atts {
		id := strings.TrimSpace(att.ID)
		if crypto.IsUUID(id) {
			ids = append(ids, id)
		}
	}
	return strings.Join(ids, ",")
}

func conciseErr(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return s
}
