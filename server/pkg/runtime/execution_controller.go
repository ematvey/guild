package runtime

import (
	"context"

	"guild.dev/server/pkg/threads"
)

func (r *Runtime) SteerThread(ctx context.Context, chat, text string) error {
	return r.Steer(ctx, chat, text)
}

func (r *Runtime) ListSubagents(ctx context.Context, chat string) ([]SubagentRunRow, error) {
	return r.store.ListSubagentRunsByParentChat(ctx, chat)
}

func (r *Runtime) CreateRun(ctx context.Context, org, user, chat, profile, text string, attachments []string, unattended bool, metadata map[string]string, principal *PrincipalInfo) (*threads.TurnCommand, *ProfileRow, error) {
	return r.SubmitHeadlessRun(ctx, org, user, chat, profile, text, attachments, unattended, metadata, principal)
}

func (r *Runtime) GetRun(ctx context.Context, org, run string) (*HeadlessRunView, string, error) {
	return r.store.GetRunSummary(ctx, org, run)
}

func (r *Runtime) StreamRunEvents(_ context.Context, _, run, generation string, after uint64, invalid bool) RunEventSubscription {
	backlog, events, closeSub, closed, found, gen, stale, evicted := r.subscribeRunEventsWithStatus(run, generation, after, invalid)
	return RunEventSubscription{Backlog: backlog, Events: events, Close: closeSub, Closed: closed, Found: found, Generation: gen, StaleCursor: stale, Evicted: evicted}
}

var _ ExecutionController = (*Runtime)(nil)
