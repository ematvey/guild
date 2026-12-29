package channels

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"guild.dev/server/pkg/crypto"
)

const (
	// DefaultAgentRunTimeout bounds asynchronous @Profile execution in channels.
	DefaultAgentRunTimeout = 3 * time.Minute

	defaultChannelContextLimit = 15
	defaultThreadContextLimit  = 50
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
	return &AgentDispatcher{
		store:        store,
		listProfiles: listProfiles,
		runner:       runner,
		logger:       logger,
		timeout:      DefaultAgentRunTimeout,
	}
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

// HandleTaskAutoDispatch routes task creation/status transitions to any Agent
// Profile listening on the board column, and routes direct profile assignments
// straight into that agent's inbox — with self-trigger loop prevention.
func (d *AgentDispatcher) HandleTaskAutoDispatch(ctx context.Context, ev TaskAutoDispatchEvent) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}
	channelID := ""
	if ev.Task.ChannelID != nil {
		channelID = strings.TrimSpace(*ev.Task.ChannelID)
	}
	projectID := ""
	if ev.Task.ProjectID != nil {
		projectID = strings.TrimSpace(*ev.Task.ProjectID)
	}

	targets := make([]ProfileCandidate, 0, 2)
	seen := make(map[string]struct{})
	addTarget := func(p ProfileCandidate) {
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
		targets = append(targets, p)
	}

	if ev.StatusChanged && (channelID != "" || projectID != "") {
		if listeners, err := d.store.ListenersForStatus(ctx, ev.OrgID, channelID, projectID, ev.Task.Status); err == nil {
			for _, p := range listeners {
				addTarget(p)
			}
		}
	}
	if ev.NewlyAssignedProfileID != "" {
		if prof, err := d.store.LookupProfile(ctx, ev.OrgID, ev.NewlyAssignedProfileID, ""); err == nil && prof != nil {
			addTarget(*prof)
		}
	}

	for _, prof := range targets {
		taskToRun := ev.Task
		// Atomically claim queued tasks so multiple listeners on Queued never double-run.
		if taskToRun.Status == "queued" {
			v := taskToRun.ClaimVersion
			claimed, claimErr := d.store.ClaimTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, taskToRun.ID, ClaimTaskInput{
				ClaimedByType:        "profile",
				ClaimedByID:          prof.ID,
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
			Profile:       prof,
			Task:          taskToRun,
		}
		go d.HandleTaskRun(context.Background(), runEv)
		if ev.Task.Status == "queued" {
			break
		}
	}
}

// HandleTaskRun executes a claimed task using the assigned Work Profile,
// posts the summary to the linked channel when present, attaches the run's chat_id,
// and transitions the task from in_progress to needs_review (or blocked on failure)
// if the agent did not already update it.
func (d *AgentDispatcher) HandleTaskRun(ctx context.Context, ev TaskRunEvent) {
	if d == nil || d.store == nil || d.runner == nil {
		return
	}

	runTimeout := d.timeout
	if runTimeout <= 0 {
		runTimeout = DefaultAgentRunTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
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

	var b strings.Builder
	if channelID != "" {
		chName, chTopic, _ := d.store.GetChannelMeta(runCtx, ev.OrgID, channelID)
		fmt.Fprintf(&b, "You have been assigned a task on channel #%s.\n", chName)
		if topic := strings.TrimSpace(chTopic); topic != "" {
			fmt.Fprintf(&b, "Channel topic: %s\n", topic)
		}
		fmt.Fprintf(&b, "\nTask ID: %s\nChannel ID: %s\n", ev.Task.ID, channelID)
	} else {
		b.WriteString("You have been assigned a task.\n\n")
		fmt.Fprintf(&b, "Task ID: %s\n", ev.Task.ID)
	}
	if projectID != "" {
		fmt.Fprintf(&b, "Project ID: %s\n", projectID)
	}
	fmt.Fprintf(&b, "Title: %s\n", ev.Task.Title)
	if desc := strings.TrimSpace(ev.Task.Description); desc != "" {
		fmt.Fprintf(&b, "Description:\n%s\n", desc)
	}
	fmt.Fprintf(&b, "\nComplete this task as %s and provide a concise summary of your work.", profileName)

	metadata := map[string]string{
		"source":   "channel_task",
		"internal": "true",
		"task_id":  ev.Task.ID,
	}
	if channelID != "" {
		metadata["channel_id"] = channelID
	}
	if projectID != "" {
		metadata["project_id"] = projectID
	}

	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, ev.Profile.Slug, b.String(), metadata)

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
		if replyBody == "" {
			replyBody = fmt.Sprintf("Completed task \"%s\".", ev.Task.Title)
		}
	}

	postCtx, postCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer postCancel()

	if channelID != "" {
		parentMsgID := ""
		if ev.Task.SourceMessageID != nil {
			parentMsgID = *ev.Task.SourceMessageID
		}
		if posted, postErr := d.store.PostAgentMessage(postCtx, ev.OrgID, channelID, parentMsgID, ev.Profile.ID, profileName, replyBody); postErr != nil {
			d.logger.Warn("channel task post reply failed", "channel_id", channelID, "task_id", ev.Task.ID, "profile", ev.Profile.Slug, "err", postErr)
		} else {
			d.notifyAgentMessageMentions(postCtx, ev.OrgID, channelID, posted)
		}
	}

	if failed {
		d.store.RecordTaskEvent(postCtx, ev.OrgID, ev.Task.ID, nil, &ev.Profile.ID, profileName, replyBody)
	} else {
		if _, postErr := d.store.PostAgentTaskComment(postCtx, ev.OrgID, ev.Task.ID, ev.Profile.ID, profileName, replyBody); postErr != nil {
			d.logger.Warn("task post agent comment failed", "task_id", ev.Task.ID, "profile", ev.Profile.Slug, "err", postErr)
		}
	}

	if current, getErr := d.store.GetTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.Task.ID); getErr == nil && current != nil {
		patch := UpdateTaskPatch{
			ActorProfileID:    ev.Profile.ID,
			ActorProfileLabel: profileName,
		}
		shouldUpdate := false
		if cid := strings.TrimSpace(res.ChatID); cid != "" && crypto.IsUUID(cid) && (current.ChatID == nil || *current.ChatID != cid) {
			patch.ChatID = &cid
			shouldUpdate = true
		}
		if current.Status == "in_progress" {
			nextStatus := "needs_review"
			if failed {
				nextStatus = "blocked"
			}
			patch.Status = &nextStatus
			shouldUpdate = true
		}
		if shouldUpdate {
			if _, updErr := d.store.UpdateTaskByID(postCtx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.Task.ID, patch); updErr != nil {
				d.logger.Warn("task status update failed", "channel_id", channelID, "task_id", ev.Task.ID, "err", updErr)
			}
		}
	}
}

// HandleTaskCommentMention checks ev.Comment.Body for @Profile mentions, runs each matched Profile
// headless with the task and recent comment timeline as context, and posts the reply back as a task comment.
func (d *AgentDispatcher) HandleTaskCommentMention(ctx context.Context, ev TaskCommentTriggerEvent) {
	if d == nil || d.store == nil || d.listProfiles == nil || d.runner == nil {
		return
	}
	if !strings.Contains(ev.Comment.Body, "@") {
		return
	}

	profiles, err := d.listProfiles(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin)
	if err != nil {
		d.logger.Warn("task comment agent dispatch: list profiles failed", "task_id", ev.TaskID, "err", err)
		return
	}
	matched := MatchMentionedProfiles(ev.Comment.Body, profiles)
	if len(matched) == 0 {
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

	for _, prof := range matched {
		d.runOneTaskComment(ctx, ev, task, prof, comments)
	}
}

func (d *AgentDispatcher) runOneTaskComment(
	ctx context.Context,
	ev TaskCommentTriggerEvent,
	task *ChannelTask,
	prof ProfileCandidate,
	comments []TaskComment,
) {
	runTimeout := d.timeout
	if runTimeout <= 0 {
		runTimeout = DefaultAgentRunTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	profileName := strings.TrimSpace(prof.Label)
	if profileName == "" {
		profileName = prof.Slug
	}

	var b strings.Builder
	fmt.Fprintf(&b, "You were mentioned in a comment on task \"%s\".\n\n", task.Title)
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
	fmt.Fprintf(&b, "\nRespond concisely and helpfully as %s to the latest comment.", profileName)

	metadata := map[string]string{
		"source":     "task_comment",
		"internal":   "true",
		"task_id":    task.ID,
		"comment_id": ev.Comment.ID,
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
	if _, postErr := d.store.PostAgentTaskComment(postCtx, ev.OrgID, task.ID, prof.ID, profileName, replyBody); postErr != nil {
		d.logger.Warn("task comment agent post reply failed", "task_id", task.ID, "profile", prof.Slug, "err", postErr)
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
		replies, err := d.store.ListAllThreadReplies(ctx, ev.ChannelID, rootMessageID, defaultThreadContextLimit)
		if err == nil {
			contextMsgs = append(contextMsgs, replies...)
		}
	} else {
		recent, err := d.store.ListRecentTopLevelMessages(ctx, ev.ChannelID, defaultChannelContextLimit)
		if err == nil {
			contextMsgs = append(contextMsgs, recent...)
		}
	}
	if len(contextMsgs) == 0 {
		contextMsgs = []ChannelMessage{ev.Message}
	}

	// Tier 2 direct pass-through when reply thread has active subscriptions and no
	// explicit @mention overrides routing.
	if len(matched) == 0 && len(subs) > 0 {
		profByID := make(map[string]ProfileCandidate, len(profiles))
		for _, p := range profiles {
			profByID[p.ID] = p
		}
		for _, sub := range subs {
			prof, ok := profByID[sub.ProfileID]
			if !ok {
				continue
			}
			d.runSubscribed(ctx, ev, sub, prof, chName, chTopic, rootMessageID, contextMsgs)
		}
		return
	}

	// Tier 3: Cold start / explicit @mention routing.
	for _, prof := range matched {
		d.runOne(ctx, ev, prof, chName, chTopic, rootMessageID, contextMsgs)
	}
}

func (d *AgentDispatcher) runSubscribed(
	ctx context.Context,
	ev AgentTriggerEvent,
	sub ThreadSubscription,
	prof ProfileCandidate,
	chName, chTopic, rootMessageID string,
	contextMsgs []ChannelMessage,
) {
	runTimeout := d.timeout
	if runTimeout <= 0 {
		runTimeout = DefaultAgentRunTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	profileName := strings.TrimSpace(prof.Label)
	if profileName == "" {
		profileName = prof.Slug
	}
	var prompt string
	if prof.SessionMode == "singleton" {
		prompt = FormatConversationEnvelope(chName, chTopic, ev.ChannelID, rootMessageID, contextMsgs, profileName)
	} else {
		prompt = FormatTranscript(chName, chTopic, contextMsgs, profileName)
	}
	metadata := map[string]string{
		"source":          "channel_subscription",
		"internal":        "true",
		"channel_id":      ev.ChannelID,
		"message_id":      ev.Message.ID,
		"root_message_id": rootMessageID,
		"target_chat_id":  sub.ChatID,
	}

	if d.passiveEcho != nil && sub.ParentChatID != "" && !sub.WakeParent {
		speaker := strings.TrimSpace(ev.Message.AuthorLabel)
		if speaker == "" {
			speaker = "Member"
		}
		d.passiveEcho(ctx, sub.ParentChatID, fmt.Sprintf("[worker:%s · #%s] %s: %s", sub.ChatID, chName, speaker, strings.TrimSpace(ev.Message.Body)))
	}

	res, err := d.runner.RunProfile(runCtx, ev.OrgID, ev.CallerUserID, prof.Slug, prompt, metadata)
	d.postAgentReply(ev.OrgID, ev.ChannelID, rootMessageID, prof, profileName, res, err)
}

func (d *AgentDispatcher) runOne(
	ctx context.Context,
	ev AgentTriggerEvent,
	prof ProfileCandidate,
	chName, chTopic, rootMessageID string,
	contextMsgs []ChannelMessage,
) {
	runTimeout := d.timeout
	if runTimeout <= 0 {
		runTimeout = DefaultAgentRunTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	profileName := strings.TrimSpace(prof.Label)
	if profileName == "" {
		profileName = prof.Slug
	}

	var prompt string
	if prof.SessionMode == "singleton" {
		// Model A: Unified Brain with routing envelope + full thread context.
		prompt = FormatConversationEnvelope(chName, chTopic, ev.ChannelID, rootMessageID, contextMsgs, profileName)
	} else {
		// Model B: Isolated per-conversation / per-task thread.
		prompt = FormatTranscript(chName, chTopic, contextMsgs, profileName)
	}
	metadata := map[string]string{
		"source":          "channel_mention",
		"internal":        "true",
		"channel_id":      ev.ChannelID,
		"message_id":      ev.Message.ID,
		"root_message_id": rootMessageID,
		"session_mode":    prof.SessionMode,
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
// inline structured mention [@Label](/mention/agent/<id>) or plain @Label/@Slug in body.
func MatchMentionedProfiles(body string, profiles []ProfileCandidate) []ProfileCandidate {
	if !strings.Contains(body, "@") || len(profiles) == 0 {
		return nil
	}
	structuredIDs := extractStructuredMentionIDs(body, "agent")
	var out []ProfileCandidate
	seen := make(map[string]struct{})
	for _, p := range profiles {
		if _, dup := seen[p.ID]; dup {
			continue
		}
		_, matchedByID := structuredIDs[p.ID]
		if matchedByID || bodyMentionsToken(body, p.Label) || bodyMentionsToken(body, p.Slug) {
			seen[p.ID] = struct{}{}
			out = append(out, p)
		}
	}
	return out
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
	allowDashAfter := strings.ContainsRune(target, '-')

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
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				afterOK = false
			}
			if !allowDashAfter && r == '-' {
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

func conciseErr(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return s
}
