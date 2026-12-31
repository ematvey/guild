package restateexec

import (
	"github.com/restatedev/sdk-go"
)

const eventSinkService = "ChatEventSink"

// ChatEventSink is a per-chat Restate Virtual Object that persists projection
// events (messages, tool results, settled approvals, context blocks) to
// PostgreSQL asynchronously off the TurnWorkflow critical path while preserving
// strict per-chat FIFO ordering and durable retry.
type ChatEventSink struct {
	deps Deps
}

// Persist appends a batch of events for this chat to PostgreSQL.
func (s *ChatEventSink) Persist(ctx restate.ObjectContext, events []Event) error {
	if len(events) == 0 || s.deps.Store == nil {
		return nil
	}
	chat := restate.Key(ctx)
	return runDurableWrite(ctx, "sink-events", func(rc restate.RunContext) error {
		return pgTerminal(s.deps.Store.Events(rc, chat, events))
	})
}

// Flush acts as a FIFO barrier for this chat's queued Persist calls. Because
// Virtual Object exclusive handlers run strictly in queue order, Flush returns
// only after all prior Persist sends for this chat have committed.
func (s *ChatEventSink) Flush(_ restate.ObjectContext) error {
	return nil
}
