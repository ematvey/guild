package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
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

func (a *TurnRuntimeAdapter) CreateRun(ctx context.Context, org, user, chat, slug, text string, attachments []string, unattended bool, metadata map[string]string, principal *runtime.PrincipalInfo) (*threads.TurnCommand, *runtime.ProfileRow, error) {
	profile, err := a.Store.Runtime.GetProfileBySlug(ctx, org, slug)
	if err != nil {
		return nil, nil, err
	}
	if chat == "" && metadata != nil {
		if target := strings.TrimSpace(metadata["target_chat_id"]); crypto.IsUUID(target) {
			chat = target
		}
	}
	if chat == "" && profile.SessionMode == "singleton" {
		if profile.SingletonChatID != nil && *profile.SingletonChatID != "" {
			chat = *profile.SingletonChatID
		} else {
			row, err := a.Store.Threads.CreateChat(ctx, org, user, nil, nil)
			if err != nil {
				return nil, nil, err
			}
			// Singleton agent threads are internal operational logs — never pollute a human's personal Chats sidebar.
			title := strings.TrimSpace(profile.Label)
			if title == "" {
				title = profile.Slug
			}
			if _, err := a.Store.Pool.Exec(ctx, `UPDATE chats SET internal = TRUE, title = $2 WHERE id = $1`, row.ID, title); err != nil {
				return nil, nil, err
			}
			bound, err := a.Store.Runtime.SetProfileSingletonChatID(ctx, org, profile.ID, row.ID)
			if err != nil {
				return nil, nil, err
			}
			chat = bound
		}
	}
	if chat == "" {
		if len(attachments) != 0 {
			return nil, nil, runtime.ErrBadRequest("attachment_ids require an existing thread_id owning those attachments")
		}
		row, err := a.Store.Threads.CreateChat(ctx, org, user, nil, nil)
		if err != nil {
			return nil, nil, err
		}
		chat = row.ID
		title := nextAgentThreadTitle(ctx, a.Store.Pool, profile.ID, profile.Slug, chat)
		isInternal := metadata["source"] == "channel" || metadata["internal"] == "true"
		if isInternal {
			if _, err := a.Store.Pool.Exec(ctx, `UPDATE chats SET internal = TRUE, title = $2 WHERE id = $1`, chat, title); err != nil {
				return nil, nil, err
			}
		} else {
			if _, err := a.Store.Pool.Exec(ctx, `UPDATE chats SET title = $2 WHERE id = $1 AND COALESCE(title, '') = ''`, chat, title); err != nil {
				return nil, nil, err
			}
		}
	}
	command, err := a.Ingress.Submit(ctx, chat, SubmitRequest{
		MessageID: crypto.UUIDv7(), OrgID: org, UserID: user, ChatID: chat, Kind: "headless_run",
		Text: text, Principal: principal, ProfileID: &profile.ID, AttachmentIDs: attachments, Unattended: unattended, Metadata: metadata,
	})
	if err != nil {
		return nil, nil, apiError(err)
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
