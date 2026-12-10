package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/internal/routines"
	"guild.dev/server/internal/threads"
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
			return &threads.TurnCommand{
				ID:     cmdID,
				ChatID: chatID,
				Status: "pending",
			}, nil
		},
		getCommandFn: func(_ context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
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
					return &threads.TurnCommand{ID: cmdID, ChatID: chatID, Status: "pending"}, nil
				},
				getCommandFn: func(_ context.Context, _, _ string) (*threads.TurnCommand, error) {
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
