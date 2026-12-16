package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

func TestRoutineTaskRunnerRetriesTransientStatusReadErrorsUntilSuccess(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	const cmdID = "01960000-0000-7000-8000-000000000001"
	taskID := "task-routine-retry-1"

	var readCalls atomic.Int32
	var stopCalls atomic.Int32
	var withdrawCalls atomic.Int32

	runner := &routineTaskRunner{
		logger:          logger,
		pollInterval:    5 * time.Millisecond,
		maxErrorBackoff: 20 * time.Millisecond,
		submitFn: func(_ context.Context, _, _, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
			if chatID != "run-chat-1" {
				t.Errorf("submit chatID=%q, want run-chat-1", chatID)
			}
			return &threads.TurnCommand{
				ID:     cmdID,
				ChatID: chatID,
				Status: "pending",
			}, nil
		},
		getCommandFn: func(_ context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
			if chatID != "run-chat-1" {
				t.Errorf("get command chatID=%q, want run-chat-1", chatID)
			}
			n := readCalls.Add(1)
			switch n {
			case 1:
				return &threads.TurnCommand{
					ID:           commandID,
					ChatID:       chatID,
					Status:       "running",
					KagentTaskID: &taskID,
				}, nil
			case 2:
				return nil, errors.New("pg: connection reset by peer")
			case 3:
				return nil, errors.New("pg: temporary pool acquire timeout")
			case 4:
				return &threads.TurnCommand{
					ID:           commandID,
					ChatID:       chatID,
					Status:       "running",
					KagentTaskID: &taskID,
				}, nil
			case 5:
				return nil, errors.New("pg: i/o timeout")
			default:
				return &threads.TurnCommand{
					ID:           commandID,
					ChatID:       chatID,
					Status:       "completed",
					KagentTaskID: &taskID,
				}, nil
			}
		},
		withdrawFn: func(_ context.Context, _, _ string) error {
			withdrawCalls.Add(1)
			return nil
		},
		stopFn: func(_ context.Context, _, _, _ string) error {
			stopCalls.Add(1)
			return nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := runner.RunRoutineTask(ctx, routines.TaskRequest{
		OrgID:          "org-1",
		UserID:         "user-1",
		RoutineID:      "routine-1",
		OccurrenceID:   cmdID,
		DeliveryChatID: "chat-1",
		RunChatID:      "run-chat-1",
		Prompt:         "Check daily status",
	})
	if err != nil {
		t.Fatalf("RunRoutineTask returned unexpected error after transient status-read errors: %v", err)
	}
	if res.RunID != cmdID {
		t.Fatalf("expected RunID=%q, got %q", cmdID, res.RunID)
	}
	if res.TaskID != taskID {
		t.Fatalf("expected TaskID=%q, got %q", taskID, res.TaskID)
	}
	if got := readCalls.Load(); got != 6 {
		t.Fatalf("expected 6 status reads across retries until completion, got %d", got)
	}
	if stopCalls.Load() != 0 || withdrawCalls.Load() != 0 {
		t.Fatalf("expected no stop/withdraw calls on successful retry, got stop=%d withdraw=%d", stopCalls.Load(), withdrawCalls.Load())
	}
	if !strings.Contains(logBuf.String(), "routine turn status read failed; retrying") {
		t.Fatalf("expected warning log on transient status read failure, got logs: %q", logBuf.String())
	}
}

func TestRoutineTaskRunnerFailsFastOnPermanentNotFoundErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		cur       *threads.TurnCommand
		err       error
		wantErrIs error
	}{
		{
			name:      "pgx.ErrNoRows",
			err:       pgx.ErrNoRows,
			wantErrIs: pgx.ErrNoRows,
		},
		{
			name: "threads.ErrNotFound",
			err:  threads.ErrNotFound("no such turn command"),
		},
		{
			name: "nil_command",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const cmdID = "01960000-0000-7000-8000-000000000002"
			var readCalls atomic.Int32

			runner := &routineTaskRunner{
				pollInterval:    5 * time.Millisecond,
				maxErrorBackoff: 20 * time.Millisecond,
				submitFn: func(_ context.Context, _, _, chatID string, _ threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
					if chatID != "chat-1" {
						t.Errorf("fallback submit chatID=%q, want chat-1", chatID)
					}
					return &threads.TurnCommand{ID: cmdID, ChatID: chatID, Status: "pending"}, nil
				},
				getCommandFn: func(_ context.Context, _, chatID string) (*threads.TurnCommand, error) {
					if chatID != "chat-1" {
						t.Errorf("fallback get command chatID=%q, want chat-1", chatID)
					}
					readCalls.Add(1)
					return tc.cur, tc.err
				},
				withdrawFn: func(_ context.Context, _, _ string) error { return nil },
				stopFn:     func(_ context.Context, _, _, _ string) error { return nil },
			}

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			res, err := runner.RunRoutineTask(ctx, routines.TaskRequest{
				OrgID:          "org-1",
				UserID:         "user-1",
				RoutineID:      "routine-1",
				OccurrenceID:   cmdID,
				DeliveryChatID: "chat-1",
				Prompt:         "Check status",
			})
			if err == nil {
				t.Fatal("expected permanent not-found error, got nil")
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Fatalf("expected error matching %v, got %v", tc.wantErrIs, err)
			}
			if res.RunID != cmdID {
				t.Fatalf("expected RunID=%q, got %q", cmdID, res.RunID)
			}
			if got := readCalls.Load(); got != 1 {
				t.Fatalf("expected fail-fast with 1 read call on permanent not-found, got %d", got)
			}
		})
	}
}

func TestRoutineTaskRunnerContextCancellationExitsPromptly(t *testing.T) {
	t.Parallel()

	t.Run("cancels_promptly_during_retry_backoff_and_stops_turn", func(t *testing.T) {
		t.Parallel()

		const cmdID = "01960000-0000-7000-8000-000000000003"
		taskID := "task-routine-cancel-1"

		firstErrSeen := make(chan struct{})
		var stopped atomic.Bool
		var stopCalls atomic.Int32
		var firstCall atomic.Bool

		runner := &routineTaskRunner{
			pollInterval:    2 * time.Second,
			maxErrorBackoff: 5 * time.Second,
			stopGrace:       2 * time.Second,
			submitFn: func(_ context.Context, _, _, chatID string, _ threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
				return &threads.TurnCommand{
					ID:           cmdID,
					ChatID:       chatID,
					Status:       "running",
					KagentTaskID: &taskID,
				}, nil
			},
			getCommandFn: func(_ context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
				if firstCall.CompareAndSwap(false, true) {
					close(firstErrSeen)
					return nil, errors.New("pg: transient outage")
				}
				status := "running"
				if stopped.Load() {
					status = "cancelled"
				}
				return &threads.TurnCommand{
					ID:           commandID,
					ChatID:       chatID,
					Status:       status,
					KagentTaskID: &taskID,
				}, nil
			},
			withdrawFn: func(_ context.Context, _, _ string) error { return nil },
			stopFn: func(_ context.Context, _, _, _ string) error {
				stopCalls.Add(1)
				stopped.Store(true)
				return nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type outcome struct {
			res routines.TaskResult
			err error
		}
		done := make(chan outcome, 1)
		start := time.Now()
		go func() {
			res, err := runner.RunRoutineTask(ctx, routines.TaskRequest{
				OrgID:          "org-1",
				UserID:         "user-1",
				RoutineID:      "routine-1",
				OccurrenceID:   cmdID,
				DeliveryChatID: "chat-1",
				Prompt:         "Long running routine",
			})
			done <- outcome{res: res, err: err}
		}()

		select {
		case <-firstErrSeen:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for first status read")
		}

		// Cancel while RunRoutineTask is sleeping on the 2s error backoff.
		cancel()

		select {
		case out := <-done:
			elapsed := time.Since(start)
			if elapsed >= 500*time.Millisecond {
				t.Fatalf("expected cancellation to exit promptly without waiting out retry backoff, took %v", elapsed)
			}
			if !errors.Is(out.err, context.Canceled) {
				t.Fatalf("expected error wrapping context.Canceled, got %v", out.err)
			}
			if out.res.RunID != cmdID || out.res.TaskID != taskID {
				t.Fatalf("unexpected task result: %+v", out.res)
			}
			if stopCalls.Load() == 0 {
				t.Fatal("expected stopFn to be invoked on context cancellation")
			}
		case <-time.After(time.Second):
			t.Fatal("RunRoutineTask did not exit promptly after context cancellation")
		}
	})

	t.Run("precanceled_context_returns_immediately", func(t *testing.T) {
		t.Parallel()

		var submitCalls atomic.Int32
		runner := &routineTaskRunner{
			submitFn: func(_ context.Context, _, _, _ string, _ threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
				submitCalls.Add(1)
				return &threads.TurnCommand{ID: "cmd-never"}, nil
			},
			getCommandFn: func(_ context.Context, _, _ string) (*threads.TurnCommand, error) { return nil, nil },
			withdrawFn:   func(_ context.Context, _, _ string) error { return nil },
			stopFn:       func(_ context.Context, _, _, _ string) error { return nil },
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := runner.RunRoutineTask(ctx, routines.TaskRequest{
			OrgID:          "org-1",
			UserID:         "user-1",
			RoutineID:      "routine-1",
			DeliveryChatID: "chat-1",
			Prompt:         "Should not submit",
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if submitCalls.Load() != 0 {
			t.Fatalf("expected submitFn not to be called on pre-canceled context, got %d calls", submitCalls.Load())
		}
	})

	t.Run("cancels_within_stop_grace_when_status_reads_keep_failing", func(t *testing.T) {
		t.Parallel()

		const cmdID = "01960000-0000-7000-8000-000000000004"
		firstErrSeen := make(chan struct{})
		var firstCall atomic.Bool

		runner := &routineTaskRunner{
			pollInterval:    10 * time.Millisecond,
			maxErrorBackoff: 30 * time.Millisecond,
			stopGrace:       60 * time.Millisecond,
			submitFn: func(_ context.Context, _, _, chatID string, _ threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
				return &threads.TurnCommand{ID: cmdID, ChatID: chatID, Status: "running"}, nil
			},
			getCommandFn: func(_ context.Context, _, _ string) (*threads.TurnCommand, error) {
				if firstCall.CompareAndSwap(false, true) {
					close(firstErrSeen)
				}
				return nil, errors.New("pg: database unreachable")
			},
			withdrawFn: func(_ context.Context, _, _ string) error { return nil },
			stopFn:     func(_ context.Context, _, _, _ string) error { return nil },
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		start := time.Now()
		go func() {
			_, err := runner.RunRoutineTask(ctx, routines.TaskRequest{
				OrgID:          "org-1",
				UserID:         "user-1",
				RoutineID:      "routine-1",
				OccurrenceID:   cmdID,
				DeliveryChatID: "chat-1",
				Prompt:         "DB outage during cancel",
			})
			errCh <- err
		}()

		select {
		case <-firstErrSeen:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for first status read")
		}
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected error wrapping context.Canceled, got %v", err)
			}
			if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
				t.Fatalf("expected exit bounded by stopGrace, took %v", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("RunRoutineTask hung when status reads kept failing during stop settlement")
		}
	})
}

func TestAppApprovalReceiptBoundToActiveTask(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	appID := crypto.UUIDv7()
	const fnName = "move_deal"

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, kagent_agent, kagent_session_id)
		 VALUES ($1, $2, $3, 'App Approval Task Scope', 'kagent/guild-assistant', $4)`,
		chatID, orgID, userID, crypto.UUIDv7(),
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	rawArgs := map[string]any{
		"app_id":   appID,
		"function": fnName,
		"params": map[string]any{
			"deal_id": "deal-101",
			"stage":   "closed_won",
		},
	}
	canonicalArgs, argsHash, err := machines.ArgsHash(rawArgs)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}

	insertApproval := func(callID string, approved, expired bool) {
		t.Helper()
		reqJSON, err := json.Marshal(map[string]any{
			"call_id":   callID,
			"name":      "app_call_function",
			"arguments": canonicalArgs,
			"args_hash": argsHash,
		})
		if err != nil {
			t.Fatalf("marshal approval_request: %v", err)
		}
		decJSON, err := json.Marshal(map[string]any{
			"call_id":  callID,
			"approved": approved,
			"expired":  expired,
		})
		if err != nil {
			t.Fatalf("marshal approval_decision: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', $3::jsonb)`,
			crypto.UUIDv7(), chatID, string(reqJSON),
		); err != nil {
			t.Fatalf("insert approval_request: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_decision', $3::jsonb)`,
			crypto.UUIDv7(), chatID, string(decJSON),
		); err != nil {
			t.Fatalf("insert approval_decision: %v", err)
		}
	}

	insertTurnCommand := func(status string, taskID *string) string {
		t.Helper()
		cmdID := crypto.UUIDv7()
		var invID *string
		if taskID != nil && *taskID != "" {
			v := "kagent:" + *taskID
			invID = &v
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
			 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, $5, $6, $7)`,
			cmdID, orgID, userID, chatID, status, invID, taskID,
		); err != nil {
			t.Fatalf("insert turn_command (%s): %v", status, err)
		}
		return cmdID
	}

	adapter := &appApprovalAdapter{pool: pool}

	// Seed an earlier cancelled Task whose approved receipt was never consumed before cancellation.
	oldTaskID := "task-old"
	insertTurnCommand("cancelled", &oldTaskID)
	insertApproval("kagent:task-old:call-1", true, false)

	// 1. With no active command on the Thread, claiming MUST fail closed.
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to fail closed when no active turn command exists")
	}

	// 2. With an active command that has no linked kagent_task_id (NULL or empty), claiming MUST fail closed.
	unlinkedCmdID := insertTurnCommand("running", nil)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to fail closed when active command has NULL kagent_task_id")
	}
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET kagent_task_id = '' WHERE id = $1::uuid`, unlinkedCmdID); err != nil {
		t.Fatalf("set empty kagent_task_id: %v", err)
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to fail closed when active command has empty kagent_task_id")
	}
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'cancelled', kagent_task_id = NULL WHERE id = $1::uuid`, unlinkedCmdID); err != nil {
		t.Fatalf("cancel unlinked command: %v", err)
	}

	// 3. Start a newer active Task (task-new). The unused approved receipt from task-old MUST NOT authorize it,
	// nor may a prefix-colliding task (task-new-2) or an expired decision for task-new authorize it.
	newTaskID := "task-new"
	newCmdID := insertTurnCommand("running", &newTaskID)
	insertApproval("kagent:task-new-2:call-prefix", true, false)
	insertApproval("kagent:task-new:call-expired", true, true)
	insertApproval("kagent:task-new:", true, false)

	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to reject unused receipts from task-old, prefix-colliding tasks, expired decisions, and empty call IDs")
	}

	// 4. An unused approved receipt matching the active Task (kagent:task-new:call-2) MUST succeed once,
	// and a second claim for the same receipt MUST fail closed (single-use).
	insertApproval("kagent:task-new:call-2", true, false)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err != nil {
		t.Fatalf("expected ClaimAppCallApproval to claim matching active-task receipt, got err=%v", err)
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected second ClaimAppCallApproval for already-claimed receipt to fail closed")
	}

	// 5. Wildcard characters in kagent_task_id must be matched literally, never as LIKE patterns.
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'completed' WHERE id = $1::uuid`, newCmdID); err != nil {
		t.Fatalf("complete newCmdID: %v", err)
	}
	wildTaskID := "task%_wild"
	insertTurnCommand("running", &wildTaskID)
	insertApproval("kagent:taskXXwild:call-spoof", true, false)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected literal prefix match to reject LIKE-wildcard spoofed call_id")
	}
	insertApproval("kagent:task%_wild:call-exact", true, false)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err != nil {
		t.Fatalf("expected literal prefix match to accept exact wildcard-containing task ID, got err=%v", err)
	}
}

func TestRoutineTaskRunnerSchedulerShutdownLeavesTurnRunning(t *testing.T) {
	t.Parallel()

	const cmdID = "01960000-0000-7000-8000-000000000099"
	taskID := "task-routine-shutdown-1"

	firstErrSeen := make(chan struct{})
	var stopCalls atomic.Int32
	var withdrawCalls atomic.Int32
	var firstCall atomic.Bool

	runner := &routineTaskRunner{
		pollInterval:    2 * time.Second,
		maxErrorBackoff: 5 * time.Second,
		stopGrace:       2 * time.Second,
		submitFn: func(_ context.Context, _, _, chatID string, _ threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
			return &threads.TurnCommand{
				ID:           cmdID,
				ChatID:       chatID,
				Status:       "running",
				KagentTaskID: &taskID,
			}, nil
		},
		getCommandFn: func(_ context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
			if firstCall.CompareAndSwap(false, true) {
				close(firstErrSeen)
				return nil, errors.New("pg: transient outage")
			}
			return &threads.TurnCommand{
				ID:           commandID,
				ChatID:       chatID,
				Status:       "running",
				KagentTaskID: &taskID,
			}, nil
		},
		withdrawFn: func(_ context.Context, _, _ string) error {
			withdrawCalls.Add(1)
			return nil
		},
		stopFn: func(_ context.Context, _, _, _ string) error {
			stopCalls.Add(1)
			return nil
		},
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	type outcome struct {
		res routines.TaskResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := runner.RunRoutineTask(ctx, routines.TaskRequest{
			OrgID:          "org-1",
			UserID:         "user-1",
			RoutineID:      "routine-1",
			OccurrenceID:   cmdID,
			DeliveryChatID: "chat-1",
			Prompt:         "Long running routine",
		})
		done <- outcome{res: res, err: err}
	}()

	select {
	case <-firstErrSeen:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first status read")
	}

	cancel(routines.ErrSchedulerShutdown)

	select {
	case out := <-done:
		if !errors.Is(out.err, routines.ErrSchedulerShutdown) {
			t.Fatalf("expected scheduler shutdown error, got %v", out.err)
		}
		if out.res.RunID != cmdID || out.res.TaskID != taskID {
			t.Fatalf("unexpected task result: %+v", out.res)
		}
		if stopCalls.Load() != 0 || withdrawCalls.Load() != 0 {
			t.Fatalf("expected no stop/withdraw on scheduler shutdown, got stop=%d withdraw=%d", stopCalls.Load(), withdrawCalls.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("RunRoutineTask did not exit promptly on scheduler shutdown")
	}
}

func TestRoutineTaskRunnerWatchRoutineTaskNeverResubmitsAndStopsOnDeadline(t *testing.T) {
	t.Parallel()

	var submitCalls atomic.Int32
	var stopCalls atomic.Int32
	var stopped atomic.Bool

	cmdID := crypto.UUIDv7()
	runner := &routineTaskRunner{
		pollInterval:    5 * time.Millisecond,
		maxErrorBackoff: 20 * time.Millisecond,
		stopGrace:       500 * time.Millisecond,
		submitFn: func(_ context.Context, _, _, _ string, _ threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
			submitCalls.Add(1)
			return nil, errors.New("submit must never be called during WatchRoutineTask")
		},
		getCommandFn: func(_ context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
			if chatID != "run-chat-1" {
				return nil, fmt.Errorf("unexpected command chat %q", chatID)
			}
			st := "running"
			if stopped.Load() {
				st = "cancelled"
			}
			return &threads.TurnCommand{ID: commandID, ChatID: chatID, Status: st}, nil
		},
		withdrawFn: func(_ context.Context, _, _ string) error { return nil },
		stopFn: func(_ context.Context, _, _, _ string) error {
			stopCalls.Add(1)
			stopped.Store(true)
			return nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	res, err := runner.WatchRoutineTask(ctx, routines.TaskRequest{
		OrgID:          "org-1",
		UserID:         "user-1",
		RoutineID:      "routine-1",
		OccurrenceID:   cmdID,
		DeliveryChatID: "chat-1",
		RunChatID:      "run-chat-1",
	}, cmdID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded error, got err=%v res=%+v", err, res)
	}
	if submitCalls.Load() != 0 {
		t.Fatalf("expected 0 submit calls during WatchRoutineTask, got %d", submitCalls.Load())
	}
	if stopCalls.Load() == 0 {
		t.Fatal("expected stopFn to be called when recovered WatchRoutineTask deadline expired")
	}
}

func TestChatTreeUsesTypedRelationsAndLatestRoutineRunOrigin(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	deliveryID := crypto.UUIDv7()
	oldRunID := crypto.UUIDv7()
	latestRunID := crypto.UUIDv7()
	subagentID := crypto.UUIDv7()
	plainID := crypto.UUIDv7()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Chat Tree Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'member')`, userID, orgID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, type, internal, created_at) VALUES
		($1, $3, $4, 'Morning digest', 'user', false, now() - interval '2 hours'),
		($2, $3, $4, 'Morning digest — 2026-11-01T08:00:00.000000Z', 'routine', true, now() - interval '1 hour'),
		($5, $3, $4, 'Morning digest — 2026-11-01T09:00:00.000000Z', 'routine', true, now()),
		($6, $3, $4, 'Subagent child', 'subagent', false, now()),
		($7, $3, $4, 'Plain chat', 'user', false, now())`,
		deliveryID, oldRunID, orgID, userID, latestRunID, subagentID, plainID)
	mustExec(`UPDATE chats SET parent_chat_id = $2 WHERE id IN ($1, $3, $4)`, oldRunID, deliveryID, latestRunID, subagentID)

	providers := buildSnapshotProviders(pool, nil, BuildInfo{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	if providers.ChatTree == nil {
		t.Fatal("ChatTree provider is nil")
	}
	type link struct {
		ChatID string `json:"chat_id"`
		Title  string `json:"title"`
	}
	type tree struct {
		ChatID string `json:"chat_id"`
		Type   string `json:"type"`
		Title  string `json:"title"`
		Depth  int    `json:"depth"`
		Parent *link  `json:"parent"`
		Origin *link  `json:"origin"`
	}
	readTree := func(chatID string) tree {
		t.Helper()
		raw, err := providers.ChatTree(ctx, orgID, chatID, userID)
		if err != nil {
			t.Fatalf("ChatTree(%s): %v", chatID, err)
		}
		var got tree
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal ChatTree(%s): %v", chatID, err)
		}
		return got
	}

	delivery := readTree(deliveryID)
	if delivery.Type != "user" || delivery.Parent != nil || delivery.Depth != 0 {
		t.Fatalf("delivery tree = %+v", delivery)
	}
	if delivery.Origin == nil || delivery.Origin.ChatID != latestRunID {
		t.Fatalf("delivery origin = %+v, want latest run %s", delivery.Origin, latestRunID)
	}
	run := readTree(latestRunID)
	if run.Type != "routine" || run.Depth != 1 || run.Parent == nil || run.Parent.ChatID != deliveryID || run.Origin != nil {
		t.Fatalf("run tree = %+v", run)
	}
	oldRun := readTree(oldRunID)
	if oldRun.Type != "routine" || oldRun.Depth != 1 || oldRun.Parent == nil || oldRun.Parent.ChatID != deliveryID || oldRun.Origin != nil {
		t.Fatalf("old run tree = %+v", oldRun)
	}
	sub := readTree(subagentID)
	if sub.Type != "subagent" || sub.Depth != 1 || sub.Parent == nil || sub.Parent.ChatID != deliveryID || sub.Origin != nil {
		t.Fatalf("subagent tree = %+v", sub)
	}
	plain := readTree(plainID)
	if plain.Type != "user" || plain.Depth != 0 || plain.Parent != nil || plain.Origin != nil {
		t.Fatalf("plain tree = %+v", plain)
	}
}
