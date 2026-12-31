package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/restatedev/sdk-go"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/threads"
)

func (a *TurnRuntimeAdapter) SteerThread(ctx context.Context, chat, text string) error {
	return a.steerText(ctx, chat, "", text)
}

func (a *TurnRuntimeAdapter) steerText(ctx context.Context, chat, turn, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return runtime.ErrBadRequest("steer text is required")
	}
	return a.Steer(ctx, chat, SteerInput{ID: crypto.UUIDv7(), TurnID: turn, Text: text})
}

func (a *TurnRuntimeAdapter) SteerSubagent(ctx context.Context, id, text string) error {
	child, err := a.Store.Runtime.GetSubagentRun(ctx, id)
	if err != nil {
		return err
	}
	if child.ChildChatID == nil {
		return runtime.ErrConflict("subagent_not_active", "subagent is unavailable")
	}
	// Pass empty TurnID so ChatSession.EnqueueSteer targets the subagent's currently
	// active initial or continuation turn (and returns 409 when idle/stopping).
	if err := a.steerText(ctx, *child.ChildChatID, "", text); err != nil {
		return err
	}
	// Emit passive (wake: false) upward feedback into the parent thread so a
	// persistent singleton coordinator retains situational awareness without
	// triggering a competing turn.
	if child.ParentChatID != "" {
		_ = a.AppendPassiveEvent(ctx, child.ParentChatID, PassiveEventInput{
			ID:      crypto.UUIDv7(),
			Source:  "worker_intervention",
			Content: "[worker:" + id + "] human intervened: " + strings.TrimSpace(text),
		})
	}
	return nil
}

// AppendPassiveEvent appends a wake:false FYI event to chatID without triggering a Turn.
func (a *TurnRuntimeAdapter) AppendPassiveEvent(ctx context.Context, chatID string, ev PassiveEventInput) error {
	if a == nil || a.Ingress == nil || strings.TrimSpace(chatID) == "" {
		return nil
	}
	return apiError(objectCommand(ctx, a.Ingress, chatService, chatID, "AppendPassiveEvent", ev))
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// nextAgentThreadTitle atomically allocates the next monotonic thread number
// for profileID and formats it as "<slug>-<n>" (e.g. "fm-implementer-1").
func nextAgentThreadTitle(ctx context.Context, q queryRower, profileID, slug, fallbackChatID string) string {
	base := strings.TrimSpace(strings.ToLower(slug))
	if base == "" {
		base = "agent"
	}
	if q != nil && crypto.IsUUID(profileID) {
		var seq int64
		if err := q.QueryRow(ctx,
			`UPDATE profiles SET next_thread_seq = next_thread_seq + 1 WHERE id = $1::uuid RETURNING next_thread_seq - 1`,
			profileID,
		).Scan(&seq); err == nil && seq > 0 {
			return fmt.Sprintf("%s-%d", base, seq)
		}
	}
	return deterministicAgentThreadTitle(base, fallbackChatID)
}

// deterministicAgentThreadTitle is a fallback when no profile sequence is available.
func deterministicAgentThreadTitle(slug, chatID string) string {
	base := strings.TrimSpace(strings.ToLower(slug))
	if base == "" {
		base = "agent"
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(chatID))
	return fmt.Sprintf("%s-%04d", base, h.Sum32()%10000)
}

func isInternalRunSource(src string) bool {
	switch strings.TrimSpace(src) {
	case "channel", "channel_mention", "channel_subscription", "channel_task",
		"task_comment", "task_swarm", "task_swarm_lead", "swarm_worker",
		"coordinator_feedback", "task_coordinator_feedback", "routine", "headless_run":
		return true
	default:
		return false
	}
}

func (a *TurnRuntimeAdapter) CreateRun(ctx context.Context, org, user, chat, slug, text string, attachments []string, unattended bool, metadata map[string]string, principal *runtime.PrincipalInfo) (*threads.TurnCommand, *runtime.ProfileRow, error) {
	profile, err := a.Store.Runtime.GetProfileBySlug(ctx, org, slug)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(user) != "" && len(profile.AllowedTeams) > 0 {
		caller, err := a.Store.GatewayCaller(ctx, SubmitRequest{
			OrgID:     org,
			UserID:    user,
			Principal: principal,
		})
		if err != nil {
			if term := restate.AsTerminalError(err); term != nil && term.Code() == 403 {
				return nil, nil, runtime.ErrForbidden(term.Message())
			}
			return nil, nil, err
		}
		if !teamAllowed(profile.AllowedTeams, caller) {
			return nil, nil, runtime.ErrForbidden("profile access denied")
		}
	}
	forceNewSession := false
	perTaskSession := false
	if metadata != nil {
		forceNewSession = strings.EqualFold(strings.TrimSpace(metadata["force_new_session"]), "true")
		perTaskSession = strings.EqualFold(strings.TrimSpace(metadata["session_mode"]), "per_task")
	}
	if forceNewSession {
		chat = ""
	}
	if chat == "" && !forceNewSession && metadata != nil {
		if target := strings.TrimSpace(metadata["target_chat_id"]); crypto.IsUUID(target) {
			chat = target
		}
	}
	if chat == "" && !forceNewSession && !perTaskSession && profile.SessionMode == "singleton" {
		if profile.SingletonChatID != nil && *profile.SingletonChatID != "" {
			chat = *profile.SingletonChatID
		} else {
			// Singleton agent threads are internal operational logs — never pollute a human's personal Chats sidebar.
			title := strings.TrimSpace(profile.Label)
			if title == "" {
				title = profile.Slug
			}
			row, err := a.Store.Threads.CreateInternalChat(ctx, org, user, title, &profile.ID)
			if err != nil {
				return nil, nil, err
			}
			bound, err := a.Store.Runtime.SetProfileSingletonChatID(ctx, org, profile.ID, row.ID)
			if err != nil {
				return nil, nil, err
			}
			chat = bound
		}
	}
	src := ""
	if metadata != nil {
		src = strings.TrimSpace(metadata["source"])
	}
	isInternalRun := unattended || (metadata != nil && (strings.EqualFold(strings.TrimSpace(metadata["internal"]), "true") || isInternalRunSource(src)))
	createdInternalChat := false
	generatedTitle := ""
	if chat == "" {
		if len(attachments) != 0 {
			return nil, nil, runtime.ErrBadRequest("attachment_ids require an existing thread_id owning those attachments")
		}
		if isInternalRun {
			title := ""
			if metadata != nil && (src == "task_swarm_lead" || src == "channel_task") {
				if preHandle := strings.TrimSpace(metadata["swarm_handle"]); preHandle != "" && !strings.EqualFold(preHandle, strings.TrimSpace(profile.Slug)) {
					title = preHandle
				}
			}
			if title == "" {
				title = nextAgentThreadTitle(ctx, a.Store.Pool, profile.ID, profile.Slug, crypto.UUIDv7())
			}
			row, err := a.Store.Threads.CreateInternalChat(ctx, org, user, title, &profile.ID)
			if err != nil {
				return nil, nil, err
			}
			chat = row.ID
			createdInternalChat = true
			generatedTitle = title
		} else {
			row, err := a.Store.Threads.CreateChat(ctx, org, user, nil, nil)
			if err != nil {
				return nil, nil, err
			}
			chat = row.ID
			title := nextAgentThreadTitle(ctx, a.Store.Pool, profile.ID, profile.Slug, chat)
			if _, err := a.Store.Pool.Exec(ctx, `UPDATE chats SET title = $2 WHERE id = $1 AND COALESCE(title, '') = ''`, chat, title); err != nil {
				return nil, nil, err
			}
		}
	}
	// Bind the execution thread immediately before admission — for both newly
	// created per-task chats and reused singleton/target chats — so live UI
	// clicks and first-turn MCP tools (e.g. task_swarm_spawn_worker) resolve the
	// member-to-chat binding from second 0.
	if isInternalRun && metadata != nil && crypto.IsUUID(chat) {
		boundTask := false
		if memberID := strings.TrimSpace(metadata["swarm_member_id"]); crypto.IsUUID(memberID) {
			if createdInternalChat && src == "task_swarm_lead" && generatedTitle != "" {
				// Sync the Lead's handle with its generated monotonic instance title
				// (e.g. "research-lead-1") when initially registered as the bare profile slug.
				_, _ = a.Store.Pool.Exec(ctx,
					`UPDATE task_swarm_members m
					 SET chat_id = $2::uuid,
					     handle = CASE
					       WHEN lower(m.handle) = lower($3)
					        AND NOT EXISTS (
					          SELECT 1 FROM task_swarm_members o
					          WHERE o.org_id = m.org_id AND o.task_id = m.task_id AND o.id <> m.id AND lower(o.handle) = lower($4)
					        )
					       THEN $4
					       ELSE m.handle
					     END,
					     updated_at = now()
					 WHERE m.id = $1::uuid AND m.org_id = $5::uuid`,
					memberID, chat, strings.TrimSpace(profile.Slug), generatedTitle, org)
				boundTask = true
			} else {
				tag, execErr := a.Store.Pool.Exec(ctx,
					`UPDATE task_swarm_members
					 SET chat_id = $2::uuid, updated_at = now()
					 WHERE id = $1::uuid AND org_id = $3::uuid AND (chat_id IS NULL OR chat_id <> $2::uuid)`,
					memberID, chat, org)
				if execErr == nil && tag.RowsAffected() > 0 {
					boundTask = true
				}
			}
		}
		if src == "task_swarm_lead" {
			if createdInternalChat && generatedTitle != "" && strings.EqualFold(strings.TrimSpace(metadata["swarm_handle"]), strings.TrimSpace(profile.Slug)) {
				cp := make(map[string]string, len(metadata))
				for k, v := range metadata {
					cp[k] = v
				}
				cp["swarm_handle"] = generatedTitle
				metadata = cp
			}
			if taskID := strings.TrimSpace(metadata["task_id"]); crypto.IsUUID(taskID) {
				tag, execErr := a.Store.Pool.Exec(ctx,
					`UPDATE channel_tasks
					 SET chat_id = $2::uuid, updated_at = now()
					 WHERE id = $1::uuid AND org_id = $3::uuid AND (chat_id IS NULL OR $4)`,
					taskID, chat, org, createdInternalChat)
				if execErr == nil && tag.RowsAffected() > 0 {
					boundTask = true
				}
			}
		}
		if taskID := strings.TrimSpace(metadata["task_id"]); crypto.IsUUID(taskID) {
			_, _ = a.Store.Pool.Exec(ctx,
				`INSERT INTO task_execution_chats (org_id, task_id, chat_id)
				 VALUES ($1::uuid, $2::uuid, $3::uuid)
				 ON CONFLICT (task_id, chat_id) DO NOTHING`,
				org, taskID, chat,
			)
			if createdInternalChat || boundTask {
				var chID, projID *string
				_ = a.Store.Pool.QueryRow(ctx,
					`SELECT channel_id::text, project_id::text FROM channel_tasks WHERE id = $1::uuid AND org_id = $2::uuid`,
					taskID, org,
				).Scan(&chID, &projID)
				payload := map[string]any{
					"org_id":  org,
					"task_id": taskID,
				}
				if chID != nil && *chID != "" {
					payload["channel_id"] = *chID
				}
				if projID != nil && *projID != "" {
					payload["project_id"] = *projID
				}
				if raw, mErr := json.Marshal(payload); mErr == nil {
					_ = db.Notify(ctx, a.Store.Pool, "guild_channel_tasks", string(raw))
				}
			}
		}
	}
	if metadata != nil && a.Store != nil && a.Store.Pool != nil && a.Store.Objects != nil {
		if chID := strings.TrimSpace(metadata["channel_id"]); crypto.IsUUID(chID) {
			if rawIDs := strings.TrimSpace(metadata["channel_attachment_ids"]); rawIDs != "" {
				isAdmin := principal != nil && strings.EqualFold(strings.TrimSpace(principal.Role), "admin")
				var canAccessChannel bool
				if isAdmin {
					_ = a.Store.Pool.QueryRow(ctx,
						`SELECT EXISTS (SELECT 1 FROM channels WHERE id = $1::uuid AND org_id = $2::uuid AND deleted_at IS NULL)`,
						chID, org,
					).Scan(&canAccessChannel)
				} else if crypto.IsUUID(user) {
					_ = a.Store.Pool.QueryRow(ctx, `
						SELECT EXISTS (
							SELECT 1 FROM channels ch
							WHERE ch.id = $1::uuid AND ch.org_id = $2::uuid AND ch.deleted_at IS NULL
							  AND (
								ch.owner_user_id = $3::uuid
								OR ch.visibility = 'org'
								OR EXISTS (
									SELECT 1 FROM channel_access ca
									WHERE ca.channel_id = ch.id AND (
										ca.user_id = $3::uuid
										OR (ca.team_id IS NOT NULL AND EXISTS (
											SELECT 1 FROM team_members tm WHERE tm.team_id = ca.team_id AND tm.user_id = $3::uuid
										))
									)
								)
							  )
						)`,
						chID, org, user,
					).Scan(&canAccessChannel)
				}
				if canAccessChannel {
					for _, part := range strings.Split(rawIDs, ",") {
						attID := strings.TrimSpace(part)
						if !crypto.IsUUID(attID) {
							continue
						}
						var filename, contentType, storageKey string
						var sizeBytes int64
						if qErr := a.Store.Pool.QueryRow(ctx,
							`SELECT filename, content_type, size_bytes, storage_key
							 FROM channel_attachments
							 WHERE id = $1::uuid AND org_id = $2::uuid AND channel_id = $3::uuid`,
							attID, org, chID,
						).Scan(&filename, &contentType, &sizeBytes, &storageKey); qErr != nil {
							continue
						}
						rawBytes, gErr := a.Store.Objects.Get(ctx, storageKey)
						if gErr != nil || len(rawBytes) == 0 {
							continue
						}
						newAttID := crypto.UUIDv7()
						newObjKey := fmt.Sprintf("threads/%s/%s/%s", org, chat, newAttID)
						if pErr := a.Store.Objects.Put(ctx, newObjKey, rawBytes, contentType); pErr != nil {
							continue
						}
						if _, iErr := a.Store.Pool.Exec(ctx,
							`INSERT INTO attachments (id, org_id, chat_id, filename, content_type, size_bytes, object_key)
							 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7)`,
							newAttID, org, chat, filename, contentType, int64(len(rawBytes)), newObjKey,
						); iErr == nil {
							attachments = append(attachments, newAttID)
						}
					}
				}
			}
		}
	}
	if metadata != nil && a.Store != nil && a.Store.Pool != nil && strings.TrimSpace(metadata["source"]) == "channel_mention" {
		chID := strings.TrimSpace(metadata["channel_id"])
		rootID := strings.TrimSpace(metadata["root_message_id"])
		if crypto.IsUUID(chID) && crypto.IsUUID(rootID) && crypto.IsUUID(chat) && profile != nil && crypto.IsUUID(profile.ID) {
			_, _ = a.Store.Pool.Exec(ctx,
				`INSERT INTO thread_subscriptions (id, org_id, source, external_id, chat_id, profile_id, parent_chat_id, wake_parent)
				 VALUES ($1::uuid, $2::uuid, 'channel_thread', $3, $4::uuid, $5::uuid, NULL, FALSE)
				 ON CONFLICT (org_id, source, external_id, chat_id) DO NOTHING`,
				crypto.UUIDv7(), org, chID+":"+rootID, chat, profile.ID,
			)
		}
	}
	modelOverride := ""
	var projectID *string
	if metadata != nil {
		modelOverride = strings.TrimSpace(metadata["model"])
		if pid := strings.TrimSpace(metadata["project_id"]); crypto.IsUUID(pid) {
			projectID = &pid
		}
	}
	command, err := a.Ingress.Submit(ctx, chat, SubmitRequest{
		MessageID: crypto.UUIDv7(), OrgID: org, UserID: user, ChatID: chat, Kind: "headless_run",
		Text: text, Principal: principal, ProfileID: &profile.ID, ProjectID: projectID, ModelOverride: modelOverride, AttachmentIDs: attachments, Unattended: unattended, Metadata: metadata,
	})
	if err != nil {
		return nil, nil, apiError(err)
	}
	if metadata != nil && a.Store != nil && a.Store.Pool != nil {
		if memberID := strings.TrimSpace(metadata["swarm_member_id"]); crypto.IsUUID(memberID) {
			var consumedAt *time.Time
			if raw := strings.TrimSpace(metadata["swarm_consumed_at"]); raw != "" {
				if ts, pErr := time.Parse(time.RFC3339Nano, raw); pErr == nil {
					consumedAt = &ts
				}
			}
			hasMoreUnread := strings.EqualFold(strings.TrimSpace(metadata["swarm_has_more_unread"]), "true")
			_, _ = a.Store.Pool.Exec(ctx,
				`UPDATE task_swarm_members
				 SET admission_pending = FALSE,
				     last_consumed_message_at = CASE
				       WHEN $3::timestamptz IS NOT NULL THEN GREATEST(COALESCE(last_consumed_message_at, to_timestamp(0)), $3::timestamptz)
				       ELSE last_consumed_message_at
				     END,
				     pending_wakeup = CASE WHEN $4 THEN TRUE ELSE pending_wakeup END,
				     pending_wakeup_note = CASE
				       WHEN $4 AND pending_wakeup_note = '' THEN 'Remaining unread board messages & DMs'
				       ELSE pending_wakeup_note
				     END
				 WHERE id = $1::uuid AND org_id = $2::uuid`,
				memberID, org, consumedAt, hasMoreUnread,
			)
		}
	}
	return &command, profile, nil
}

func (a *TurnRuntimeAdapter) GetRun(ctx context.Context, org, run string) (*runtime.HeadlessRunView, string, error) {
	headless, err := a.Store.Runtime.IsHeadlessRun(ctx, org, run)
	if err != nil {
		return nil, "", err
	}
	if !headless {
		return nil, "", runtime.ErrNotFound("no such run")
	}
	return a.Store.Runtime.GetRunSummary(ctx, org, run)
}

func (a *TurnRuntimeAdapter) SteerRun(ctx context.Context, org, user, chat, run, text string) error {
	view, owner, err := a.GetRun(ctx, org, run)
	if err != nil {
		return err
	}
	if owner != user || view.ThreadID != chat {
		return runtime.ErrForbidden("only the run owner may steer this run")
	}
	return a.steerText(ctx, chat, run, text)
}

func (a *TurnRuntimeAdapter) CancelRun(ctx context.Context, org, user, chat, run string) error {
	view, owner, err := a.GetRun(ctx, org, run)
	if err != nil {
		return err
	}
	if owner != user || view.ThreadID != chat {
		return runtime.ErrForbidden("only the run owner may cancel this run")
	}
	return apiError(objectCommand(ctx, a.Ingress, chatService, chat, "CancelRun", run))
}

func (a *TurnRuntimeAdapter) runEvents(ctx context.Context, chat, run string, after uint64) ([]runtime.RunStreamEvent, error) {
	var startSeq, endSeq int64 = -1, -1
	_ = a.Store.Pool.QueryRow(ctx, `SELECT
	 COALESCE((payload->>'restate_start_seq')::bigint, -1),
	 COALESCE((payload->>'restate_end_seq')::bigint, -1)
	 FROM turn_commands WHERE id=$1 AND chat_id=$2`, run, chat).Scan(&startSeq, &endSeq)
	rows, err := a.Store.Pool.Query(ctx, `SELECT seq,type,payload FROM thread_events
	 WHERE chat_id=$1 AND seq>$3 AND (
	   id=$2::uuid
	   OR payload->>'run_id'=$2::text
	   OR ($4::bigint >= 0 AND seq > $4::bigint AND ($5::bigint < 0 OR seq <= $5::bigint))
	 ) ORDER BY seq`, chat, run, after, startSeq, endSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []runtime.RunStreamEvent
	for rows.Next() {
		var event runtime.RunStreamEvent
		var raw []byte
		if err := rows.Scan(&event.Seq, &event.Event, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &event.Data); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

func terminalRunEvent(view *runtime.HeadlessRunView) (runtime.RunStreamEvent, bool) {
	status := view.Status
	switch status {
	case "succeeded":
		status = "completed"
	case "completed", "failed", "cancelled":
	default:
		return runtime.RunStreamEvent{}, false
	}
	return runtime.RunStreamEvent{Event: "completed", Data: map[string]any{
		"status": status, "final_text": view.FinalText, "error_message": view.ErrorMessage,
	}}, true
}

func (a *TurnRuntimeAdapter) StreamRunEvents(ctx context.Context, org, run, generation string, after uint64, invalid bool) runtime.RunEventSubscription {
	sub := runtime.RunEventSubscription{Close: func() {}, Evicted: func() bool { return false }, Generation: run}
	view, _, err := a.GetRun(ctx, org, run)
	if err != nil || a.SubscribeLive == nil {
		return sub
	}
	snapshot, live, unsubscribe := a.SubscribeLive(view.ThreadID)
	ctx, cancel := context.WithCancel(ctx)
	sub.Close = func() { cancel(); unsubscribe() }
	if invalid || (generation != "" && generation != run) {
		after = 0
		sub.StaleCursor = true
		sub.Backlog = append(sub.Backlog, runtime.RunStreamEvent{Event: "resync", Data: map[string]any{"reason": "replay_cursor_stale"}})
	}
	out := make(chan runtime.RunStreamEvent)
	sub.Found, sub.Events = true, out
	go func() {
		defer close(out)
		defer sub.Close()
		send := func(event runtime.RunStreamEvent) bool {
			select {
			case out <- event:
				return true
			case <-ctx.Done():
				return false
			}
		}
		replay := func() bool {
			current, _, err := a.GetRun(ctx, org, run)
			if err != nil {
				send(runtime.RunStreamEvent{Event: "resync", Data: map[string]any{"reason": "replay_unavailable"}})
				return false
			}
			events, err := a.runEvents(ctx, view.ThreadID, run, after)
			if err != nil {
				send(runtime.RunStreamEvent{Event: "resync", Data: map[string]any{"reason": "replay_unavailable"}})
				return false
			}
			for _, event := range events {
				if !send(event) {
					return false
				}
				after = event.Seq
			}
			if event, terminal := terminalRunEvent(current); terminal {
				send(event)
				return false
			}
			return true
		}
		if !replay() {
			return
		}
		if snapshot.TurnID == run && !send(liveRunEvent(snapshot)) {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-live:
				if !ok {
					send(runtime.RunStreamEvent{Event: "resync", Data: map[string]any{"reason": "subscriber_lag"}})
					return
				}
				if chunk.Kind == "" {
					if !replay() {
						return
					}
				} else if chunk.TurnID == run && !send(liveRunEvent(chunk)) {
					return
				}
			}
		}
	}()
	return sub
}

func liveRunEvent(chunk agentloop.LiveChunk) runtime.RunStreamEvent {
	part := strconv.Itoa(chunk.Step)
	switch chunk.Kind {
	case agentloop.LiveDelta:
		return runtime.RunStreamEvent{Event: "text_delta", Data: map[string]any{"part_id": part, "delta": chunk.Content}}
	case agentloop.LiveThinkingDelta:
		return runtime.RunStreamEvent{Event: "thinking_delta", Data: map[string]any{"part_id": part, "delta": chunk.DeltaText()}}
	case agentloop.LivePhase:
		return runtime.RunStreamEvent{Event: "phase", Data: map[string]any{"phase": chunk.Phase}}
	case agentloop.LiveReset, agentloop.LiveSnapshot:
		return runtime.RunStreamEvent{Event: string(chunk.Kind), Data: map[string]any{
			"part_id": part, "content": chunk.Content, "thinking": chunk.Thinking, "phase": chunk.Phase,
		}}
	default:
		return runtime.RunStreamEvent{Event: string(chunk.Kind), Data: map[string]any{
			"call_id": chunk.ToolCallID, "name": chunk.ToolName, "arguments": chunk.ToolArgs, "content": chunk.Content, "is_error": chunk.IsError,
		}}
	}
}

var _ runtime.ExecutionController = (*TurnRuntimeAdapter)(nil)
