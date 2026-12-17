package runtime

import (
	"context"

	"guild.dev/server/pkg/threads"
)

// ExecutionController serves Thread and Headless Run operations.
type ExecutionController interface {
	SteerThread(context.Context, string, string) error
	ListSubagents(context.Context, string) ([]SubagentRunRow, error)
	SteerSubagent(context.Context, string, string) error
	CancelSubagent(context.Context, string, string) error
	CreateRun(context.Context, string, string, string, string, string, []string, bool, map[string]string, *PrincipalInfo) (*threads.TurnCommand, *ProfileRow, error)
	GetRun(context.Context, string, string) (*HeadlessRunView, string, error)
	StreamRunEvents(context.Context, string, string, string, uint64, bool) RunEventSubscription
	SteerRun(context.Context, string, string, string, string, string) error
	CancelRun(context.Context, string, string, string, string) error
}

type RunEventSubscription struct {
	Backlog       []RunStreamEvent
	Events        <-chan RunStreamEvent
	Close         func()
	Closed, Found bool
	Generation    string
	StaleCursor   bool
	Evicted       func() bool
}

// Handler serves Control Center Harness/Profile CRUD, Thread steering & subagent controls,
// and the Headless Run API (/api/v1/runs) with SSE streaming.
