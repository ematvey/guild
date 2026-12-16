package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/threads"
)

const (
	// DefaultMaxConcurrency bounds concurrent Routine executions per Scheduler instance.
	DefaultMaxConcurrency = 8
	// DefaultRunTimeout is the per-occurrence execution deadline for scheduled and manual runs.
	DefaultRunTimeout = 15 * time.Minute
)

// ErrSchedulerShutdown marks a lifecycle cancellation caused by server shutdown.
// Task runners must stop watching without stopping the Turn so the next server
// can recover and resume it.
var ErrSchedulerShutdown = errors.New("routine scheduler shutting down")

// TaskRequest carries the complete execution parameters for one Routine run.
type TaskRequest struct {
	OrgID          string
	UserID         string
	RoutineID      string
	RoutineName    string
	OccurrenceID   string
	OccurrenceKey  string
	DeliveryChatID string
	RunChatID      string
	KagentAgent    string
	Prompt         string
	Unattended     bool // Always true for Routine runs: approval-requiring actions auto-deny.
	Scheduled      bool // True for scheduled cron occurrences; false for manual Run Now.
}

// TaskResult is the terminal outcome returned by TaskRunner.
type TaskResult struct {
	TaskID  string
	RunID   string
	Summary string
}

// TaskRunner drives a single unattended Routine execution against Runtime.
type TaskRunner interface {
	RunRoutineTask(ctx context.Context, req TaskRequest) (TaskResult, error)
}

// TaskWatcher is an optional interface implemented by TaskRunners that can
// reattach execution-deadline supervision to an already-dispatched Turn command
// after a server restart without submitting a duplicate Turn.
type TaskWatcher interface {
	WatchRoutineTask(ctx context.Context, req TaskRequest, commandID string) (TaskResult, error)
}

// SchedulerConfig configures the durable Guild Routine scheduler.
type SchedulerConfig struct {
	Pool               *pgxpool.Pool
	Store              *Store
	Runner             TaskRunner
	DefaultKagentAgent string
	WorkerID           string
	LeaseDuration      time.Duration
	PollInterval       time.Duration
	MaxConcurrency     int
	RunTimeout         time.Duration
	Logger             *slog.Logger
	Now                func() time.Time
	OnTurnEnded        func(ctx context.Context, orgID, userID, chatID, title string, failed bool)
}

// Scheduler durably claims due recurring Routine occurrences and executes them
// unattended with automatic failure notices and 3-failure auto-pause.
type Scheduler struct {
	pool               *pgxpool.Pool
	store              *Store
	runner             TaskRunner
	defaultKagentAgent string
	workerID           string
	leaseDuration      time.Duration
	pollInterval       time.Duration
	maxConcurrency     int
	runTimeout         time.Duration
	logger             *slog.Logger
	now                func() time.Time
	onTurnEnded        func(ctx context.Context, orgID, userID, chatID, title string, failed bool)

	sem chan struct{}
	wg  sync.WaitGroup

	watchMu  sync.Mutex
	watching map[string]struct{}

	lifeMu     sync.Mutex
	lifeCtx    context.Context
	lifeCancel context.CancelCauseFunc
	closed     bool
}

// NewScheduler creates a durable Routine Scheduler.
func NewScheduler(cfg SchedulerConfig) *Scheduler {
	store := cfg.Store
	if store == nil && cfg.Pool != nil {
		store = NewStore(cfg.Pool)
	}
	workerID := cfg.WorkerID
	if workerID == "" {
		workerID = "scheduler-" + crypto.UUIDv7()
	}
	lease := cfg.LeaseDuration
	if lease <= 0 {
		lease = 2 * time.Minute
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = 5 * time.Second
	}
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrency
	}
	runTimeout := cfg.RunTimeout
	if runTimeout <= 0 {
		runTimeout = DefaultRunTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	lifeCtx, lifeCancel := context.WithCancelCause(context.Background())
	return &Scheduler{
		pool:               cfg.Pool,
		store:              store,
		runner:             cfg.Runner,
		defaultKagentAgent: cfg.DefaultKagentAgent,
		workerID:           workerID,
		leaseDuration:      lease,
		pollInterval:       poll,
		maxConcurrency:     maxConc,
		runTimeout:         runTimeout,
		logger:             logger,
		now:                nowFn,
		onTurnEnded:        cfg.OnTurnEnded,
		sem:                make(chan struct{}, maxConc),
		watching:           make(map[string]struct{}),
		lifeCtx:            lifeCtx,
		lifeCancel:         lifeCancel,
	}
}

func (sc *Scheduler) lifecycleCtx() context.Context {
	sc.lifeMu.Lock()
	defer sc.lifeMu.Unlock()
	if sc.lifeCtx == nil {
		sc.lifeCtx, sc.lifeCancel = context.WithCancelCause(context.Background())
	}
	return sc.lifeCtx
}

func (sc *Scheduler) isClosed() bool {
	sc.lifeMu.Lock()
	defer sc.lifeMu.Unlock()
	return sc.closed
}

func (sc *Scheduler) cancelLifecycle() {
	sc.lifeMu.Lock()
	sc.closed = true
	cancel := sc.lifeCancel
	sc.lifeMu.Unlock()
	if cancel != nil {
		cancel(ErrSchedulerShutdown)
	}
}

func (sc *Scheduler) isShutdownCtx(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrSchedulerShutdown) || sc.isClosed()
}

// abandonOccurrence releases the worker lease and leaves the occurrence
// non-terminal so the next scheduler worker can recover it.
func (sc *Scheduler) abandonOccurrence(occ Occurrence) *Occurrence {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = sc.pool.Exec(ctx,
		`UPDATE routine_occurrences
		 SET lease_until = now()
		 WHERE id = $1::uuid AND status IN ('claimed', 'running') AND claimed_by = $2`,
		occ.ID, sc.workerID,
	)
	return &occ
}

// Start runs the periodic scheduler loop until ctx is cancelled or Close is called.
// Shutdown cancels the scheduler lifecycle with ErrSchedulerShutdown; in-flight
// occurrences stay running with their leases released for the next server to recover.
func (sc *Scheduler) Start(ctx context.Context) {
	if ctx.Err() != nil {
		sc.Close()
		return
	}
	lifeCtx := sc.lifecycleCtx()
	if sc.isClosed() {
		sc.wg.Wait()
		return
	}
	stopForward := context.AfterFunc(ctx, sc.cancelLifecycle)
	defer func() {
		stopForward()
		sc.cancelLifecycle()
		sc.wg.Wait()
	}()

	ticker := time.NewTicker(sc.pollInterval)
	defer ticker.Stop()
	for {
		if _, err := sc.Tick(lifeCtx, sc.now()); err != nil && lifeCtx.Err() == nil {
			sc.logger.Warn("routine scheduler tick failed", "err", err)
		}
		select {
		case <-lifeCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Close cancels the scheduler's lifecycle context and blocks until all in-flight
// Routine workers exit. Occurrences stay running for recovery by the next server.
func (sc *Scheduler) Close() {
	sc.cancelLifecycle()
	sc.wg.Wait()
}

// Wait blocks until all dispatched background Routine workers have finished.
func (sc *Scheduler) Wait() {
	sc.wg.Wait()
}

type claimedJob struct {
	routine        Routine
	occurrence     Occurrence
	scheduled      bool
	alreadyRunning bool
	deliveryChatID string
	targetAgent    string
}

// Tick reconciles stranded running occurrences, recovers expired pre-dispatch occurrence
// claims, and durably claims due enabled Routines as of now, dispatching each claimed
// occurrence asynchronously through the bounded worker pool so slow runs never block
// subsequent ticks or other Members.
func (sc *Scheduler) Tick(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC()
	reconciled, err := sc.reconcileRunningOccurrences(ctx, now)
	if err != nil {
		return 0, err
	}
	recovered, err := sc.recoverExpiredClaims(ctx, now)
	if err != nil {
		return 0, err
	}
	due, dueErr := sc.claimDueOccurrences(ctx, now)
	jobs := make([]claimedJob, 0, len(reconciled)+len(recovered)+len(due))
	jobs = append(jobs, reconciled...)
	jobs = append(jobs, recovered...)
	jobs = append(jobs, due...)
	for _, job := range jobs {
		sc.dispatchJob(ctx, job)
	}
	return len(jobs), dueErr
}

func (sc *Scheduler) dispatchJob(ctx context.Context, job claimedJob) bool {
	sc.lifeMu.Lock()
	if sc.closed {
		sc.lifeMu.Unlock()
		return false
	}
	sc.wg.Add(1)
	sc.lifeMu.Unlock()

	go func() {
		defer sc.wg.Done()
		select {
		case <-ctx.Done():
			sc.abandonOccurrence(job.occurrence)
			return
		default:
		}
		select {
		case sc.sem <- struct{}{}:
		case <-ctx.Done():
			sc.abandonOccurrence(job.occurrence)
			return
		}
		defer func() { <-sc.sem }()

		runCtx, cancel := context.WithTimeout(ctx, sc.runTimeout)
		defer cancel()
		sc.executeJob(runCtx, job)
	}()
	return true
}

// reconcileRunningOccurrences claims expired or unleased running occurrences and
// either settles them from their durable turn_commands/agent_runs outcome, extends
// their lease while runtime execution is still active, or reclaims them for dispatch
// when the previous worker crashed before submitting a Turn command.
func (sc *Scheduler) reconcileRunningOccurrences(ctx context.Context, now time.Time) ([]claimedJob, error) {
	newLease := now.Add(sc.leaseDuration)
	var stale []Occurrence
	err := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			fmt.Sprintf(`WITH stale AS (
				SELECT ro.id
				FROM routine_occurrences ro
				WHERE ro.status = 'running'
				  AND (ro.lease_until IS NULL OR ro.lease_until < $1)
				ORDER BY ro.lease_until ASC NULLS FIRST, ro.created_at ASC
				LIMIT 100
				FOR UPDATE OF ro SKIP LOCKED
			)
			UPDATE routine_occurrences ro
			SET claimed_by = $2,
			    lease_until = $3
			FROM stale
			WHERE ro.id = stale.id
			RETURNING %s`, occurrenceSelectColumnsPrefixed),
			now, sc.workerID, newLease,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			o, err := scanOccurrence(rows)
			if err != nil {
				return err
			}
			stale = append(stale, *o)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(stale) == 0 {
		return nil, nil
	}

	type turnCommandState struct {
		id           string
		chatID       string
		status       string
		kagentTaskID string
	}
	lookupTurnCommand := func(occ Occurrence) (*turnCommandState, error) {
		var tc turnCommandState
		err := sc.pool.QueryRow(ctx,
			`SELECT id::text, chat_id::text, status, COALESCE(runtime_run_id, kagent_task_id, '')
			 FROM turn_commands
			 WHERE id = $1::uuid`,
			occ.ID,
		).Scan(&tc.id, &tc.chatID, &tc.status, &tc.kagentTaskID)
		if err == nil {
			return &tc, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if occ.KagentTaskID != nil && strings.TrimSpace(*occ.KagentTaskID) != "" {
			err = sc.pool.QueryRow(ctx,
				`SELECT id::text, chat_id::text, status, COALESCE(runtime_run_id, kagent_task_id, '')
				 FROM turn_commands
				 WHERE runtime_run_id = $1 OR kagent_task_id = $1
				 LIMIT 1`,
				strings.TrimSpace(*occ.KagentTaskID),
			).Scan(&tc.id, &tc.chatID, &tc.status, &tc.kagentTaskID)
			if err == nil {
				return &tc, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		return nil, nil
	}

	var jobs []claimedJob
	for _, occ := range stale {
		r, err := sc.store.GetByID(ctx, occ.RoutineID)
		if err != nil {
			sc.logger.Warn("failed to load routine for stranded running occurrence",
				"routine_id", occ.RoutineID, "occurrence_id", occ.ID, "err", err)
			continue
		}
		scheduled := !strings.HasPrefix(occ.OccurrenceKey, "manual:")
		defaultChatID := ""
		if r.DeliveryChatID != nil {
			defaultChatID = strings.TrimSpace(*r.DeliveryChatID)
		}

		// Case 1: Durable turn_commands row exists (id == occ.ID or matching kagent_task_id).
		tc, err := lookupTurnCommand(occ)
		if err != nil {
			sc.logger.Warn("failed to inspect turn_commands for running occurrence",
				"occurrence_id", occ.ID, "err", err)
			continue
		}
		if tc != nil {
			runChatID := tc.chatID
			if runChatID == "" {
				runChatID = defaultChatID
			}
			deliveryChatID := sc.deliveryChatForRun(ctx, r, runChatID)
			if deliveryChatID == "" {
				deliveryChatID = defaultChatID
			}
			if runChatID != "" {
				chatCopy := runChatID
				occ.RunChatID = &chatCopy
			}
			res := TaskResult{TaskID: tc.kagentTaskID, RunID: tc.id}
			switch tc.status {
			case "completed":
				sc.settleSuccess(ctx, *r, occ, deliveryChatID, scheduled, res)
			case "failed", "cancelled", "removed":
				sc.settleFailure(ctx, *r, occ, deliveryChatID, scheduled, res, "routine turn ended with status "+tc.status)
			default:
				// Turn is still pending/submitted/running in Runtime: refresh lease, ensure
				// persisted execution_deadline_at, and restore deadline supervision without re-submitting.
				var taskID *string
				if tc.kagentTaskID != "" {
					taskID = &tc.kagentTaskID
				}
				var runID *string
				if crypto.IsUUID(tc.id) {
					runID = &tc.id
				}
				deadline := sc.effectiveExecutionDeadline(occ, now)
				var runChatIDPtr *string
				if runChatID != "" {
					runChatIDPtr = &runChatID
				}
				if _, err := sc.pool.Exec(ctx,
					`UPDATE routine_occurrences
					 SET runtime_run_id = COALESCE($2, runtime_run_id),
					     kagent_task_id = COALESCE($2, kagent_task_id),
					     run_id = COALESCE((SELECT id FROM agent_runs WHERE id = $3::uuid), run_id),
					     lease_until = $4,
					     execution_deadline_at = COALESCE(execution_deadline_at, $6),
					     run_chat_id = COALESCE(run_chat_id, $7)
					 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $5`,
					occ.ID, taskID, runID, newLease, sc.workerID, deadline, runChatIDPtr,
				); err != nil {
					sc.logger.Warn("failed to refresh active running occurrence lease",
						"occurrence_id", occ.ID, "err", err)
				}
				sc.superviseRecoveredOccurrence(*r, occ, deliveryChatID, runChatID, tc.id, scheduled, deadline)
			}
			continue
		}

		// Case 2: No turn_commands row, check agent_runs by COALESCE(occ.run_id, occ.id).
		lookupRunID := occ.ID
		if occ.RunID != nil && crypto.IsUUID(*occ.RunID) {
			lookupRunID = *occ.RunID
		}
		var runID, runStatus, runErrMsg, runChatID string
		runErr := sc.pool.QueryRow(ctx,
			`SELECT ar.id::text, ar.status, COALESCE(ar.error_message, ''), COALESCE(ar.chat_id::text, at.chat_id::text, '')
			 FROM agent_runs ar
			 LEFT JOIN agent_threads at ON at.id = ar.thread_id
			 WHERE ar.id = $1::uuid`,
			lookupRunID,
		).Scan(&runID, &runStatus, &runErrMsg, &runChatID)
		if runErr == nil {
			if runChatID == "" {
				runChatID = defaultChatID
			}
			deliveryChatID := sc.deliveryChatForRun(ctx, r, runChatID)
			if deliveryChatID == "" {
				deliveryChatID = defaultChatID
			}
			if runChatID != "" {
				chatCopy := runChatID
				occ.RunChatID = &chatCopy
			}
			taskID := ""
			if occ.KagentTaskID != nil {
				taskID = strings.TrimSpace(*occ.KagentTaskID)
			}
			res := TaskResult{TaskID: taskID, RunID: runID}
			switch runStatus {
			case "succeeded", "silent":
				sc.settleSuccess(ctx, *r, occ, deliveryChatID, scheduled, res)
			case "failed", "cancelled":
				errMsg := strings.TrimSpace(runErrMsg)
				if errMsg == "" {
					errMsg = "routine run ended with status " + runStatus
				}
				sc.settleFailure(ctx, *r, occ, deliveryChatID, scheduled, res, errMsg)
			case "skipped":
				var runChatIDPtr *string
				if runChatID != "" {
					runChatIDPtr = &runChatID
				}
				_, _ = sc.pool.Exec(ctx,
					`UPDATE routine_occurrences
					 SET status = 'skipped',
					     run_id = COALESCE((SELECT id FROM agent_runs WHERE id = $2::uuid), run_id),
					     lease_until = NULL,
					     run_chat_id = COALESCE(run_chat_id, $4),
					     settled_at = now()
					 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $3`,
					occ.ID, runID, sc.workerID, runChatIDPtr,
				)
			default:
				deadline := sc.effectiveExecutionDeadline(occ, now)
				var runChatIDPtr *string
				if runChatID != "" {
					runChatIDPtr = &runChatID
				}
				_, _ = sc.pool.Exec(ctx,
					`UPDATE routine_occurrences
					 SET run_id = COALESCE((SELECT id FROM agent_runs WHERE id = $2::uuid), run_id),
					     lease_until = $3,
					     execution_deadline_at = COALESCE(execution_deadline_at, $5),
					     run_chat_id = COALESCE(run_chat_id, $6)
					 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $4`,
					occ.ID, runID, newLease, sc.workerID, deadline, runChatIDPtr,
				)
				sc.superviseRecoveredOccurrence(*r, occ, deliveryChatID, runChatID, runID, scheduled, deadline)
			}
			continue
		}
		if !errors.Is(runErr, pgx.ErrNoRows) {
			sc.logger.Warn("failed to inspect agent_runs for running occurrence",
				"occurrence_id", occ.ID, "err", runErr)
			continue
		}

		// Case 3: Neither turn_commands nor agent_runs exists and no kagent_task_id was recorded:
		// the previous worker crashed before submitting the Turn command.
		if occ.KagentTaskID != nil && strings.TrimSpace(*occ.KagentTaskID) != "" {
			continue
		}
		if !scheduled || (r.Enabled && r.KagentScheduleID == nil) {
			reclaimed, err := scanOccurrence(sc.pool.QueryRow(ctx,
				fmt.Sprintf(`UPDATE routine_occurrences
				 SET status = 'claimed', claimed_by = $2, lease_until = $3
				 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $2
				 RETURNING %s`, occurrenceSelectColumns),
				occ.ID, sc.workerID, newLease,
			))
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) {
					sc.logger.Warn("failed to reclaim pre-dispatch running occurrence",
						"occurrence_id", occ.ID, "err", err)
				}
				continue
			}
			jobs = append(jobs, claimedJob{
				routine:    *r,
				occurrence: *reclaimed,
				scheduled:  scheduled,
			})
		} else {
			_, _ = sc.pool.Exec(ctx,
				`UPDATE routine_occurrences
				 SET status = 'skipped', lease_until = NULL, settled_at = now()
				 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $2`,
				occ.ID, sc.workerID,
			)
		}
	}
	return jobs, nil
}

// recoverExpiredClaims atomically reclaims pre-dispatch occurrences whose worker
// crashed after advancing next_run_at and before dispatching the occurrence.
func (sc *Scheduler) recoverExpiredClaims(ctx context.Context, now time.Time) ([]claimedJob, error) {
	newLease := now.Add(sc.leaseDuration)
	var recovered []Occurrence
	err := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			fmt.Sprintf(`WITH expired AS (
				SELECT ro.id
				FROM routine_occurrences ro
				JOIN agent_routines r ON r.id = ro.routine_id
				WHERE ro.status = 'claimed'
				  AND ro.kagent_task_id IS NULL
				  AND ro.lease_until IS NOT NULL
				  AND ro.lease_until < $1
				  AND (
				    starts_with(ro.occurrence_key, 'manual:')
				    OR (r.enabled = true AND r.kagent_schedule_id IS NULL)
				  )
				ORDER BY ro.lease_until ASC
				LIMIT 100
				FOR UPDATE OF ro SKIP LOCKED
			)
			UPDATE routine_occurrences ro
			SET claimed_by = $2,
			    lease_until = $3
			FROM expired
			WHERE ro.id = expired.id
			RETURNING %s`, occurrenceSelectColumnsPrefixed),
			now, sc.workerID, newLease,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			o, err := scanOccurrence(rows)
			if err != nil {
				return err
			}
			recovered = append(recovered, *o)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	jobs := make([]claimedJob, 0, len(recovered))
	for _, occ := range recovered {
		r, err := sc.store.GetByID(ctx, occ.RoutineID)
		if err != nil {
			sc.logger.Warn("failed to load routine for recovered occurrence",
				"routine_id", occ.RoutineID, "occurrence_id", occ.ID, "err", err)
			continue
		}
		jobs = append(jobs, claimedJob{
			routine:    *r,
			occurrence: occ,
			scheduled:  !strings.HasPrefix(occ.OccurrenceKey, "manual:"),
		})
	}
	return jobs, nil
}

// ClaimDueForRoutine attempts to durably claim one specific scheduled fire instant for routineID.
// Returns (occ, true, nil) if this caller won the claim, or (nil, false, nil) if another worker
// already claimed it, the schedule changed, the instant is not due yet, or the routine is
// paused/inactive/native-managed.
func (sc *Scheduler) ClaimDueForRoutine(ctx context.Context, routineID string, scheduledFor time.Time) (*Occurrence, bool, error) {
	return sc.claimDueForRoutineAt(ctx, routineID, scheduledFor, sc.now())
}

func (sc *Scheduler) claimDueForRoutineAt(ctx context.Context, routineID string, scheduledFor, now time.Time) (*Occurrence, bool, error) {
	scheduledFor = scheduledFor.UTC().Truncate(time.Second)
	now = now.UTC()
	occKey := ScheduledOccurrenceKey(routineID, scheduledFor)
	occID := crypto.UUIDv7()
	leaseUntil := now.Add(sc.leaseDuration)

	var claimed *Occurrence
	err := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		var (
			enabled             bool
			kind                string
			kagentScheduleID    *string
			consecutiveFailures int
			lockedNextRun       *time.Time
			schedule            string
			timezone            string
		)
		err := tx.QueryRow(ctx,
			`SELECT enabled, kind, kagent_schedule_id::text, consecutive_failures,
			        next_run_at, COALESCE(schedule, ''), timezone
			 FROM agent_routines
			 WHERE id = $1::uuid
			 FOR UPDATE`,
			routineID,
		).Scan(&enabled, &kind, &kagentScheduleID, &consecutiveFailures, &lockedNextRun, &schedule, &timezone)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !enabled || kind != "cron" || kagentScheduleID != nil || consecutiveFailures >= AutoPauseFailureThreshold {
			return nil
		}
		if lockedNextRun == nil {
			return nil
		}
		lockedDue := lockedNextRun.UTC()
		if !lockedDue.Truncate(time.Second).Equal(scheduledFor) || lockedDue.After(now) {
			return nil
		}

		occ, err := scanOccurrence(tx.QueryRow(ctx,
			fmt.Sprintf(`INSERT INTO routine_occurrences
			   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until)
			 VALUES ($1, $2, $3, $4, 'claimed', $5, $6)
			 ON CONFLICT (occurrence_key) DO NOTHING
			 RETURNING %s`, occurrenceSelectColumns),
			occID, routineID, occKey, scheduledFor, sc.workerID, leaseUntil,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		nextRun, err := NextFireTime(schedule, timezone, scheduledFor)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = $2, updated_at = now() WHERE id = $1::uuid`,
			routineID, nextRun,
		); err != nil {
			return err
		}
		claimed = occ
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if claimed == nil {
		return nil, false, nil
	}
	return claimed, true, nil
}

func (sc *Scheduler) claimDueOccurrences(ctx context.Context, now time.Time) ([]claimedJob, error) {
	rows, err := sc.pool.Query(ctx,
		`SELECT id::text, next_run_at
		 FROM agent_routines
		 WHERE enabled = true
		   AND kind = 'cron'
		   AND kagent_schedule_id IS NULL
		   AND next_run_at IS NOT NULL
		   AND next_run_at <= $1
		 ORDER BY next_run_at ASC
		 LIMIT 100`,
		now,
	)
	if err != nil {
		return nil, err
	}
	type dueRow struct {
		id  string
		due time.Time
	}
	var candidates []dueRow
	for rows.Next() {
		var d dueRow
		if err := rows.Scan(&d.id, &d.due); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var jobs []claimedJob
	for _, cand := range candidates {
		occ, won, err := sc.claimDueForRoutineAt(ctx, cand.id, cand.due, now)
		if err != nil {
			sc.logger.Warn("failed to claim routine occurrence", "routine_id", cand.id, "err", err)
			continue
		}
		if !won || occ == nil {
			continue
		}
		r, err := sc.store.GetByID(ctx, cand.id)
		if err != nil {
			continue
		}
		jobs = append(jobs, claimedJob{
			routine:    *r,
			occurrence: *occ,
			scheduled:  true,
		})
	}
	return jobs, nil
}

// RunNow validates a Member-owned Routine, ensures its delivery Thread, persists a
// running manual occurrence (occurrence_key="manual:<uuid>") under ctx, and dispatches
// unattended execution asynchronously under the scheduler's lifecycle context so client
// disconnects or page reloads do not cancel the accepted run.
func (sc *Scheduler) RunNow(ctx context.Context, orgID, userID, routineID string) (*Occurrence, error) {
	if sc.isClosed() {
		return nil, errUnavailable("routine scheduler is shutting down")
	}
	r, err := sc.store.Get(ctx, orgID, userID, routineID)
	if err != nil {
		return nil, err
	}
	deliveryChatID, err := sc.ensureDeliveryChat(ctx, r)
	if err != nil {
		return nil, err
	}

	now := sc.now()
	occID := crypto.UUIDv7()
	occKey := ManualOccurrenceKey(occID)
	leaseUntil := now.Add(sc.leaseDuration)
	execDeadline := now.Add(sc.runTimeout)

	occ, err := scanOccurrence(sc.pool.QueryRow(ctx,
		fmt.Sprintf(`INSERT INTO routine_occurrences
		   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until, execution_deadline_at)
		 VALUES ($1, $2, $3, $4, 'running', $5, $6, $7)
		 RETURNING %s`, occurrenceSelectColumns),
		occID, r.ID, occKey, now, sc.workerID, leaseUntil, execDeadline,
	))
	if err != nil {
		return nil, err
	}
	chatIDCopy := deliveryChatID
	occ.DeliveryChatID = &chatIDCopy

	targetAgent, err := sc.store.ResolveRoutineExecutionTarget(ctx, *r, sc.defaultKagentAgent)
	if err != nil {
		sCtx, sCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer sCancel()
		return sc.settleFailure(sCtx, *r, *occ, deliveryChatID, false, TaskResult{}, err.Error()), nil
	}
	if sc.runner == nil {
		sCtx, sCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer sCancel()
		return sc.settleFailure(sCtx, *r, *occ, deliveryChatID, false, TaskResult{}, "routine task runner is not configured"), nil
	}

	job := claimedJob{
		routine:        *r,
		occurrence:     *occ,
		scheduled:      false,
		alreadyRunning: true,
		deliveryChatID: deliveryChatID,
		targetAgent:    targetAgent,
	}
	if !sc.dispatchJob(sc.lifecycleCtx(), job) {
		return sc.abandonOccurrence(*occ), nil
	}
	return occ, nil
}

func (sc *Scheduler) notifyWorkspaceChats(ctx context.Context, orgID, userID string) {
	wsPayload, _ := json.Marshal(map[string]any{
		"org_id":  orgID,
		"user_id": userID,
		"parts":   []string{"chats"},
	})
	_ = db.Notify(ctx, sc.pool, NotifyChannelWorkspace, string(wsPayload))
}

// ensureDeliveryChat resolves or creates the active delivery Thread for one Routine execution.
// For delivery="new_chat" it creates a fresh Member-owned Thread per occurrence;
// for delivery="thread" it reuses r.DeliveryChatID when active or atomically creates and
// persists a replacement Thread on agent_routines if missing, archived, or deleted.
func (sc *Scheduler) ensureDeliveryChat(ctx context.Context, r *Routine) (string, error) {
	if r.Delivery == "new_chat" {
		cid := crypto.UUIDv7()
		if _, err := sc.pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, $4)`,
			cid, r.OrgID, r.OwnerUserID, r.Name,
		); err != nil {
			return "", fmt.Errorf("create delivery thread: %w", err)
		}
		sc.notifyWorkspaceChats(ctx, r.OrgID, r.OwnerUserID)
		return cid, nil
	}

	deliveryChatID := ""
	if r.DeliveryChatID != nil {
		deliveryChatID = strings.TrimSpace(*r.DeliveryChatID)
	}
	needsReplacement := deliveryChatID == "" || !crypto.IsUUID(deliveryChatID)
	if !needsReplacement {
		var active bool
		if err := sc.pool.QueryRow(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM chats
			   WHERE id = $1::uuid AND org_id = $2::uuid AND user_id = $3::uuid
			     AND deleted_at IS NULL AND archived_at IS NULL
			 )`,
			deliveryChatID, r.OrgID, r.OwnerUserID,
		).Scan(&active); err != nil {
			return "", fmt.Errorf("check delivery thread: %w", err)
		}
		needsReplacement = !active
	}
	if needsReplacement {
		var replacedChatID string
		var createdNewChat bool
		if err := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
			var currentChatID *string
			if err := tx.QueryRow(ctx,
				`SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1::uuid FOR UPDATE`,
				r.ID,
			).Scan(&currentChatID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if currentChatID != nil {
				curID := strings.TrimSpace(*currentChatID)
				if crypto.IsUUID(curID) {
					var curActive bool
					if err := tx.QueryRow(ctx,
						`SELECT EXISTS (
						   SELECT 1 FROM chats
						   WHERE id = $1::uuid AND org_id = $2::uuid AND user_id = $3::uuid
						     AND deleted_at IS NULL AND archived_at IS NULL
						 )`,
						curID, r.OrgID, r.OwnerUserID,
					).Scan(&curActive); err != nil {
						return err
					}
					if curActive {
						replacedChatID = curID
						return nil
					}
				}
			}
			cid := crypto.UUIDv7()
			if _, err := tx.Exec(ctx,
				`INSERT INTO chats (id, org_id, user_id, title, profile_id) VALUES ($1, $2, $3, $4, $5)`,
				cid, r.OrgID, r.OwnerUserID, r.Name, r.ProfileID,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`UPDATE agent_routines SET delivery_chat_id = $2, updated_at = now() WHERE id = $1::uuid`,
				r.ID, cid,
			); err != nil {
				return err
			}
			replacedChatID = cid
			createdNewChat = true
			return notifyRoutinesTx(ctx, tx, r.OrgID, r.OwnerUserID, r.ID, "updated")
		}); err != nil {
			return "", fmt.Errorf("create delivery thread: %w", err)
		}
		deliveryChatID = replacedChatID
		chatCopy := deliveryChatID
		r.DeliveryChatID = &chatCopy
		if createdNewChat {
			sc.notifyWorkspaceChats(ctx, r.OrgID, r.OwnerUserID)
		}
	}
	return deliveryChatID, nil
}

func (sc *Scheduler) deliveryChatForRun(ctx context.Context, r *Routine, runChatID string) string {
	if strings.TrimSpace(runChatID) != "" {
		var parentChatID *string
		err := sc.pool.QueryRow(ctx,
			`SELECT parent_chat_id::text FROM chats WHERE id = $1::uuid`,
			runChatID,
		).Scan(&parentChatID)
		if err == nil && parentChatID != nil && strings.TrimSpace(*parentChatID) != "" {
			return strings.TrimSpace(*parentChatID)
		}
	}
	if r.DeliveryChatID != nil {
		return strings.TrimSpace(*r.DeliveryChatID)
	}
	return ""
}

// ensureRunChat creates the internal run Thread for one Routine occurrence and
// records it on the occurrence so crash recovery reuses the same Thread.
func (sc *Scheduler) ensureRunChat(ctx context.Context, r Routine, occ Occurrence, deliveryChatID string) (string, error) {
	if occ.RunChatID != nil && crypto.IsUUID(strings.TrimSpace(*occ.RunChatID)) {
		return strings.TrimSpace(*occ.RunChatID), nil
	}
	if !crypto.IsUUID(deliveryChatID) {
		return "", errors.New("routine delivery thread is missing")
	}
	now := sc.now().UTC()
	title := fmt.Sprintf("%s — %s", r.Name, now.Format("2006-01-02T15:04:05.000000Z"))
	newID := crypto.UUIDv7()
	var runChatID string
	err := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		var existing *string
		if err := tx.QueryRow(ctx,
			`SELECT run_chat_id::text FROM routine_occurrences WHERE id = $1::uuid FOR UPDATE`,
			occ.ID,
		).Scan(&existing); err != nil {
			return err
		}
		if existing != nil && crypto.IsUUID(strings.TrimSpace(*existing)) {
			runChatID = strings.TrimSpace(*existing)
			return nil
		}
		tag, err := tx.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title, internal, type, parent_chat_id, profile_id, project_id, machine_id, machine_label, approval)
			 SELECT $1::uuid, $2::uuid, $3::uuid, $4, true, 'routine', dc.id,
			        COALESCE($6::uuid, dc.profile_id), dc.project_id, dc.machine_id, dc.machine_label, dc.approval
			   FROM chats dc
			  WHERE dc.id = $5::uuid AND dc.org_id = $2::uuid AND dc.user_id = $3::uuid`,
			newID, r.OrgID, r.OwnerUserID, title, deliveryChatID, r.ProfileID,
		)
		if err != nil {
			return fmt.Errorf("create routine run thread: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return errors.New("routine delivery thread is missing")
		}
		if _, err := tx.Exec(ctx,
			`UPDATE routine_occurrences SET run_chat_id = $2 WHERE id = $1::uuid`,
			occ.ID, newID,
		); err != nil {
			return err
		}
		runChatID = newID
		return nil
	})
	if err != nil {
		return "", err
	}
	return runChatID, nil
}

func (sc *Scheduler) executeJob(ctx context.Context, job claimedJob) *Occurrence {
	r := job.routine
	occ := job.occurrence

	if sc.isShutdownCtx(ctx) {
		return sc.abandonOccurrence(occ)
	}

	// Atomically verify ownership and transition claimed -> running (or refresh an
	// already-running manual occurrence) with a live lease BEFORE creating a delivery
	// thread or invoking TaskRunner so a lease stolen by another worker can never
	// double-dispatch the same occurrence while still allowing crash recovery.
	expectedStatus := "claimed"
	if job.alreadyRunning {
		expectedStatus = "running"
	}
	now := sc.now()
	execDeadline := now.Add(sc.runTimeout)
	tag, err := sc.pool.Exec(ctx,
		`UPDATE routine_occurrences
		 SET status = 'running',
		     lease_until = $3,
		     execution_deadline_at = COALESCE(execution_deadline_at, $5)
		 WHERE id = $1::uuid AND status = $4 AND claimed_by = $2`,
		occ.ID, sc.workerID, now.Add(sc.leaseDuration), expectedStatus, execDeadline,
	)
	if err != nil {
		if sc.isShutdownCtx(ctx) {
			return sc.abandonOccurrence(occ)
		}
		sc.logger.Warn("failed to mark routine occurrence running", "occurrence_id", occ.ID, "err", err)
		return &occ
	}
	if tag.RowsAffected() == 0 {
		return &occ
	}

	hbCtx, hbCancel := context.WithCancel(context.WithoutCancel(ctx))
	hbDone := make(chan struct{})
	hbInterval := sc.leaseDuration / 3
	if hbInterval < 25*time.Millisecond {
		hbInterval = 25 * time.Millisecond
	}
	go func() {
		defer close(hbDone)
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				extCtx, extCancel := context.WithTimeout(hbCtx, 5*time.Second)
				_, _ = sc.pool.Exec(extCtx,
					`UPDATE routine_occurrences
					 SET lease_until = $3
					 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $2`,
					occ.ID, sc.workerID, sc.now().Add(sc.leaseDuration),
				)
				extCancel()
			}
		}
	}()
	var stopHBOnce sync.Once
	stopHeartbeat := func() {
		stopHBOnce.Do(func() {
			hbCancel()
			<-hbDone
		})
	}
	defer stopHeartbeat()

	settleCtx := func() (context.Context, context.CancelFunc) {
		stopHeartbeat()
		return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	}

	deliveryChatID := job.deliveryChatID
	if deliveryChatID == "" {
		var err error
		deliveryChatID, err = sc.ensureDeliveryChat(ctx, &r)
		if err != nil {
			sCtx, sCancel := settleCtx()
			defer sCancel()
			if sc.isShutdownCtx(ctx) {
				return sc.abandonOccurrence(occ)
			}
			return sc.settleFailure(sCtx, r, occ, "", job.scheduled, TaskResult{}, err.Error())
		}
	}

	// Resolve routine-specific Profile first, falling back to Control Center org_kv / org default.
	targetAgent := job.targetAgent
	if targetAgent == "" {
		var err error
		targetAgent, err = sc.store.ResolveRoutineExecutionTarget(ctx, r, sc.defaultKagentAgent)
		if err != nil {
			sCtx, sCancel := settleCtx()
			defer sCancel()
			if sc.isShutdownCtx(ctx) {
				return sc.abandonOccurrence(occ)
			}
			return sc.settleFailure(sCtx, r, occ, deliveryChatID, job.scheduled, TaskResult{}, err.Error())
		}
	}

	if sc.runner == nil {
		sCtx, sCancel := settleCtx()
		defer sCancel()
		if sc.isShutdownCtx(ctx) {
			return sc.abandonOccurrence(occ)
		}
		return sc.settleFailure(sCtx, r, occ, deliveryChatID, job.scheduled, TaskResult{}, "routine task runner is not configured")
	}

	runChatID, err := sc.ensureRunChat(ctx, r, occ, deliveryChatID)
	if err != nil {
		sCtx, sCancel := settleCtx()
		defer sCancel()
		if sc.isShutdownCtx(ctx) {
			return sc.abandonOccurrence(occ)
		}
		return sc.settleFailure(sCtx, r, occ, deliveryChatID, job.scheduled, TaskResult{}, err.Error())
	}
	chatCopy := runChatID
	occ.RunChatID = &chatCopy

	res, runErr := sc.runner.RunRoutineTask(ctx, TaskRequest{
		OrgID:          r.OrgID,
		UserID:         r.OwnerUserID,
		RoutineID:      r.ID,
		RoutineName:    r.Name,
		OccurrenceID:   occ.ID,
		OccurrenceKey:  occ.OccurrenceKey,
		DeliveryChatID: deliveryChatID,
		RunChatID:      runChatID,
		KagentAgent:    targetAgent,
		Prompt:         r.Prompt,
		Unattended:     true,
		Scheduled:      job.scheduled,
	})
	sCtx, sCancel := settleCtx()
	defer sCancel()
	if runErr != nil {
		if sc.isShutdownCtx(ctx) {
			return sc.abandonOccurrence(occ)
		}
		return sc.settleFailure(sCtx, r, occ, deliveryChatID, job.scheduled, res, runErr.Error())
	}
	return sc.settleSuccess(sCtx, r, occ, deliveryChatID, job.scheduled, res)
}

func (sc *Scheduler) effectiveExecutionDeadline(occ Occurrence, now time.Time) time.Time {
	if occ.ExecutionDeadlineAt != nil && strings.TrimSpace(*occ.ExecutionDeadlineAt) != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*occ.ExecutionDeadlineAt)); err == nil {
			return parsed.UTC()
		}
	}
	if strings.TrimSpace(occ.CreatedAt) != "" {
		if created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(occ.CreatedAt)); err == nil {
			return created.UTC().Add(sc.runTimeout)
		}
	}
	return now.UTC().Add(sc.runTimeout)
}

// superviseRecoveredOccurrence attaches a deduplicated timeout/cancellation watcher to an
// already-dispatched Turn command after crash recovery without submitting a duplicate Turn.
func (sc *Scheduler) superviseRecoveredOccurrence(
	r Routine,
	occ Occurrence,
	deliveryChatID string,
	runChatID string,
	commandID string,
	scheduled bool,
	deadline time.Time,
) {
	watcher, ok := sc.runner.(TaskWatcher)
	if !ok || watcher == nil || strings.TrimSpace(commandID) == "" || strings.TrimSpace(deliveryChatID) == "" {
		return
	}

	sc.lifeMu.Lock()
	if sc.closed {
		sc.lifeMu.Unlock()
		return
	}
	sc.watchMu.Lock()
	if _, active := sc.watching[occ.ID]; active {
		sc.watchMu.Unlock()
		sc.lifeMu.Unlock()
		return
	}
	sc.watching[occ.ID] = struct{}{}
	sc.watchMu.Unlock()
	sc.wg.Add(1)
	lifeCtx := sc.lifeCtx
	sc.lifeMu.Unlock()

	go func() {
		defer sc.wg.Done()
		defer func() {
			sc.watchMu.Lock()
			delete(sc.watching, occ.ID)
			sc.watchMu.Unlock()
		}()

		hbCtx, hbCancel := context.WithCancel(context.WithoutCancel(lifeCtx))
		hbDone := make(chan struct{})
		hbInterval := sc.leaseDuration / 3
		if hbInterval < 25*time.Millisecond {
			hbInterval = 25 * time.Millisecond
		}
		go func() {
			defer close(hbDone)
			ticker := time.NewTicker(hbInterval)
			defer ticker.Stop()
			for {
				select {
				case <-hbCtx.Done():
					return
				case <-ticker.C:
					extCtx, extCancel := context.WithTimeout(hbCtx, 5*time.Second)
					_, _ = sc.pool.Exec(extCtx,
						`UPDATE routine_occurrences
						 SET lease_until = $3
						 WHERE id = $1::uuid AND status = 'running' AND claimed_by = $2`,
						occ.ID, sc.workerID, sc.now().Add(sc.leaseDuration),
					)
					extCancel()
				}
			}
		}()
		var stopHBOnce sync.Once
		stopHeartbeat := func() {
			stopHBOnce.Do(func() {
				hbCancel()
				<-hbDone
			})
		}
		defer stopHeartbeat()

		remaining := deadline.Sub(sc.now())
		if remaining < 0 {
			remaining = 0
		}
		watchCtx, cancel := context.WithTimeout(lifeCtx, remaining)
		defer cancel()

		res, err := watcher.WatchRoutineTask(watchCtx, TaskRequest{
			OrgID:          r.OrgID,
			UserID:         r.OwnerUserID,
			RoutineID:      r.ID,
			RoutineName:    r.Name,
			OccurrenceID:   occ.ID,
			OccurrenceKey:  occ.OccurrenceKey,
			DeliveryChatID: deliveryChatID,
			RunChatID:      runChatID,
			Prompt:         r.Prompt,
			Unattended:     true,
			Scheduled:      scheduled,
		}, commandID)

		stopHeartbeat()
		if lifeCtx.Err() != nil {
			// Scheduler is shutting down; leave the running occurrence and its persisted
			// execution_deadline_at intact for the next worker to recover.
			sc.abandonOccurrence(occ)
			return
		}
		settleCtx, settleCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer settleCancel()
		if err != nil {
			sc.settleFailure(settleCtx, r, occ, deliveryChatID, scheduled, res, err.Error())
			return
		}
		sc.settleSuccess(settleCtx, r, occ, deliveryChatID, scheduled, res)
	}()
}

// postRoutineOutputTx posts the run Thread's final text blocks into the delivery
// Thread as one posted assistant message, without the routine prompt or tool steps.
func postRoutineOutputTx(ctx context.Context, tx pgx.Tx, runChatID, deliveryChatID string) error {
	if runChatID == "" || deliveryChatID == "" || runChatID == deliveryChatID {
		return nil
	}
	var raw []byte
	err := tx.QueryRow(ctx,
		`SELECT payload FROM thread_events
		 WHERE chat_id = $1::uuid AND type = 'assistant_message'
		 ORDER BY seq DESC LIMIT 1`,
		runChatID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var source struct {
		Blocks      []map[string]any `json:"blocks"`
		Attachments json.RawMessage  `json:"attachments"`
	}
	if err := json.Unmarshal(raw, &source); err != nil {
		return nil
	}
	var attachmentChips []struct {
		ID string `json:"id"`
	}
	if len(source.Attachments) > 0 {
		_ = json.Unmarshal(source.Attachments, &attachmentChips)
	}
	blocks := make([]map[string]any, 0, len(source.Blocks))
	for _, block := range source.Blocks {
		if kind, _ := block["type"].(string); kind != "text" {
			continue
		}
		text, _ := block["text"].(string)
		if strings.TrimSpace(text) == "" {
			continue
		}
		blocks = append(blocks, block)
	}
	if len(blocks) == 0 && len(source.Attachments) == 0 {
		return nil
	}
	payload := map[string]any{
		"type":   "assistant_message",
		"posted": true,
		"blocks": blocks,
	}
	if len(attachmentChips) > 0 {
		payload["attachments"] = source.Attachments
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	deliveryEvent, _, err := threads.AppendEventTx(ctx, tx, deliveryChatID, crypto.UUIDv7(), "assistant_message", body)
	if err != nil {
		return err
	}
	attachmentIDs := make([]string, 0, len(attachmentChips))
	for _, chip := range attachmentChips {
		if id := strings.ToLower(strings.TrimSpace(chip.ID)); crypto.IsUUID(id) {
			attachmentIDs = append(attachmentIDs, id)
		}
	}
	if len(attachmentIDs) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE attachments
			 SET chat_id = $1::uuid, event_id = $2::uuid
			 WHERE chat_id = $3::uuid AND id = ANY($4::uuid[])`,
			deliveryChatID, deliveryEvent.ID, runChatID, attachmentIDs,
		); err != nil {
			return err
		}
	}
	return nil
}

// notifyRoutineTurnEnded emits the completion notification after the occurrence
// settlement transaction (including delivery output) commits.
func (sc *Scheduler) notifyRoutineTurnEnded(ctx context.Context, r Routine, deliveryChatID string, failed bool) {
	if sc.onTurnEnded == nil || strings.TrimSpace(deliveryChatID) == "" {
		return
	}
	title := r.Name
	var storedTitle *string
	if err := sc.pool.QueryRow(ctx, `SELECT title FROM chats WHERE id = $1::uuid`, deliveryChatID).Scan(&storedTitle); err == nil && storedTitle != nil && strings.TrimSpace(*storedTitle) != "" {
		title = *storedTitle
	}
	cb := sc.onTurnEnded
	orgID, userID := r.OrgID, r.OwnerUserID
	go func() {
		cbCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cb(cbCtx, orgID, userID, deliveryChatID, title, failed)
	}()
}

func (sc *Scheduler) settleSuccess(ctx context.Context, r Routine, occ Occurrence, deliveryChatID string, scheduled bool, res TaskResult) *Occurrence {
	var taskID *string
	if res.TaskID != "" {
		taskID = &res.TaskID
	}
	var runID *string
	if crypto.IsUUID(res.RunID) {
		runID = &res.RunID
	}
	var settled *Occurrence
	var alreadySettled bool
	var occRunChatID *string
	if occ.RunChatID != nil && strings.TrimSpace(*occ.RunChatID) != "" {
		v := strings.TrimSpace(*occ.RunChatID)
		occRunChatID = &v
	}
	txErr := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		o, err := scanOccurrence(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE routine_occurrences SET
			   status = 'succeeded',
			   runtime_run_id = COALESCE($2, runtime_run_id),
			   kagent_task_id = COALESCE($2, kagent_task_id),
			   run_id = COALESCE((SELECT id FROM agent_runs WHERE id = $3::uuid), run_id),
			   run_chat_id = COALESCE(run_chat_id, $4),
			   lease_until = NULL,
			   error_text = NULL,
			   settled_at = now()
			 WHERE id = $1::uuid AND status NOT IN ('succeeded', 'failed', 'skipped')
			 RETURNING %s`, occurrenceSelectColumns),
			occ.ID, taskID, runID, occRunChatID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			alreadySettled = true
			return nil
		}
		if err != nil {
			return err
		}
		settled = o
		if o.RunID != nil && *o.RunID != "" {
			trigger := "manual"
			if scheduled {
				trigger = "routine"
			}
			if _, err := tx.Exec(ctx,
				`UPDATE agent_runs
				 SET routine_id = COALESCE(routine_id, $2::uuid),
				     trigger = $3
				 WHERE id = $1::uuid`,
				*o.RunID, r.ID, trigger,
			); err != nil {
				return err
			}
		}
		runChatID := ""
		if o.RunChatID != nil {
			runChatID = strings.TrimSpace(*o.RunChatID)
		}
		if runChatID == "" && occ.RunChatID != nil {
			runChatID = strings.TrimSpace(*occ.RunChatID)
		}
		if err := postRoutineOutputTx(ctx, tx, runChatID, deliveryChatID); err != nil {
			return err
		}
		// Any successful run resets consecutive_failures to 0.
		if _, err := tx.Exec(ctx,
			`UPDATE agent_routines SET consecutive_failures = 0, updated_at = now()
			 WHERE id = $1::uuid AND consecutive_failures <> 0`,
			r.ID,
		); err != nil {
			return err
		}
		return notifyRoutinesTx(ctx, tx, r.OrgID, r.OwnerUserID, r.ID, "succeeded")
	})
	if alreadySettled {
		if existing, err := scanOccurrence(sc.pool.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM routine_occurrences WHERE id = $1::uuid`, occurrenceSelectColumns),
			occ.ID,
		)); err == nil && existing != nil {
			settled = existing
		}
	}
	if !alreadySettled && txErr == nil {
		sc.notifyRoutineTurnEnded(ctx, r, deliveryChatID, false)
	}
	if settled != nil {
		if deliveryChatID != "" {
			settled.DeliveryChatID = &deliveryChatID
		}
		return settled
	}
	occ.Status = "succeeded"
	if deliveryChatID != "" {
		occ.DeliveryChatID = &deliveryChatID
	}
	return &occ
}

func (sc *Scheduler) settleFailure(ctx context.Context, r Routine, occ Occurrence, deliveryChatID string, scheduled bool, res TaskResult, errMsg string) *Occurrence {
	var taskID *string
	if res.TaskID != "" {
		taskID = &res.TaskID
	}
	var runID *string
	if crypto.IsUUID(res.RunID) {
		runID = &res.RunID
	}
	var settled *Occurrence
	var alreadySettled bool
	var occRunChatID *string
	if occ.RunChatID != nil && strings.TrimSpace(*occ.RunChatID) != "" {
		v := strings.TrimSpace(*occ.RunChatID)
		occRunChatID = &v
	}
	txErr := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		o, err := scanOccurrence(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE routine_occurrences SET
			   status = 'failed',
			   runtime_run_id = COALESCE($2, runtime_run_id),
			   kagent_task_id = COALESCE($2, kagent_task_id),
			   run_id = COALESCE((SELECT id FROM agent_runs WHERE id = $3::uuid), run_id),
			   run_chat_id = COALESCE(run_chat_id, $5),
			   lease_until = NULL,
			   error_text = $4,
			   settled_at = now()
			 WHERE id = $1::uuid AND status NOT IN ('succeeded', 'failed', 'skipped')
			 RETURNING %s`, occurrenceSelectColumns),
			occ.ID, taskID, runID, errMsg, occRunChatID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			alreadySettled = true
			return nil
		}
		if err != nil {
			return err
		}
		settled = o
		if o.RunID != nil && *o.RunID != "" {
			trigger := "manual"
			if scheduled {
				trigger = "routine"
			}
			if _, err := tx.Exec(ctx,
				`UPDATE agent_runs
				 SET routine_id = COALESCE(routine_id, $2::uuid),
				     trigger = $3
				 WHERE id = $1::uuid`,
				*o.RunID, r.ID, trigger,
			); err != nil {
				return err
			}
		}

		if !scheduled {
			return notifyRoutinesTx(ctx, tx, r.OrgID, r.OwnerUserID, r.ID, "failed")
		}

		// Scheduled run terminal failure: increment consecutive_failures and auto-pause at >= 3.
		var newFailures int
		var autoPaused bool
		err = tx.QueryRow(ctx,
			`UPDATE agent_routines SET
			   consecutive_failures = consecutive_failures + 1,
			   last_failure_at = now(),
			   enabled = CASE WHEN consecutive_failures + 1 >= $2 THEN false ELSE enabled END,
			   auto_paused_at = CASE WHEN consecutive_failures + 1 >= $2 THEN COALESCE(auto_paused_at, now()) ELSE auto_paused_at END,
			   next_run_at = CASE WHEN consecutive_failures + 1 >= $2 THEN NULL ELSE next_run_at END,
			   updated_at = now()
			 WHERE id = $1::uuid
			 RETURNING consecutive_failures, (consecutive_failures >= $2)`,
			r.ID, AutoPauseFailureThreshold,
		).Scan(&newFailures, &autoPaused)
		if err != nil {
			return err
		}

		// Post exactly ONE notice into the delivery Thread for this failed occurrence.
		if deliveryChatID != "" {
			noticeText := fmt.Sprintf("Scheduled routine %q failed: %s", r.Name, errMsg)
			if autoPaused {
				noticeText = fmt.Sprintf(
					"Scheduled routine %q failed (%d consecutive failures) and was automatically paused: %s",
					r.Name, newFailures, errMsg,
				)
			}
			payload, err := json.Marshal(map[string]any{
				"type":                 "system_message",
				"content":              noticeText,
				"routine_id":           r.ID,
				"occurrence_id":        occ.ID,
				"consecutive_failures": newFailures,
				"auto_paused":          autoPaused,
			})
			if err != nil {
				return err
			}
			if _, _, err := threads.AppendEventTx(ctx, tx, deliveryChatID, crypto.UUIDv7(), "system_message", payload); err != nil {
				return err
			}
		}

		action := "failed"
		if autoPaused {
			action = "auto_paused"
		}
		return notifyRoutinesTx(ctx, tx, r.OrgID, r.OwnerUserID, r.ID, action)
	})
	if alreadySettled {
		if existing, err := scanOccurrence(sc.pool.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM routine_occurrences WHERE id = $1::uuid`, occurrenceSelectColumns),
			occ.ID,
		)); err == nil && existing != nil {
			settled = existing
		}
	}
	if !alreadySettled && txErr == nil {
		sc.notifyRoutineTurnEnded(ctx, r, deliveryChatID, true)
	}
	if settled != nil {
		if deliveryChatID != "" {
			settled.DeliveryChatID = &deliveryChatID
		}
		return settled
	}
	occ.Status = "failed"
	occ.ErrorText = &errMsg
	if deliveryChatID != "" {
		occ.DeliveryChatID = &deliveryChatID
	}
	return &occ
}
