package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
)

// TaskRequest carries the complete execution parameters forwarded to kagent for one Routine run.
type TaskRequest struct {
	OrgID          string
	UserID         string
	RoutineID      string
	RoutineName    string
	OccurrenceID   string
	OccurrenceKey  string
	DeliveryChatID string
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

// TaskRunner drives a single unattended Routine execution against kagent.
type TaskRunner interface {
	RunRoutineTask(ctx context.Context, req TaskRequest) (TaskResult, error)
}

// SchedulerConfig configures the durable Guild Routine scheduler.
type SchedulerConfig struct {
	Pool                *pgxpool.Pool
	Store               *Store
	Runner              TaskRunner
	DefaultKagentAgent  string
	WorkerID            string
	LeaseDuration       time.Duration
	PollInterval        time.Duration
	Logger              *slog.Logger
	Now                 func() time.Time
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
	logger             *slog.Logger
	now                func() time.Time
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Scheduler{
		pool:               cfg.Pool,
		store:              store,
		runner:             cfg.Runner,
		defaultKagentAgent: cfg.DefaultKagentAgent,
		workerID:           workerID,
		leaseDuration:      lease,
		pollInterval:       poll,
		logger:             logger,
		now:                nowFn,
	}
}

// Start runs the periodic scheduler loop until ctx is cancelled.
func (sc *Scheduler) Start(ctx context.Context) {
	ticker := time.NewTicker(sc.pollInterval)
	defer ticker.Stop()
	for {
		if _, err := sc.Tick(ctx, sc.now()); err != nil && ctx.Err() == nil {
			sc.logger.Warn("routine scheduler tick failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type claimedJob struct {
	routine    Routine
	occurrence Occurrence
	scheduled  bool
}

// Tick finds all due enabled Routines as of now, durably claims each occurrence once,
// and executes claimed occurrences. Concurrent replicas calling Tick at the same instant
// will never dispatch the same occurrence twice.
func (sc *Scheduler) Tick(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC()
	jobs, err := sc.claimDueOccurrences(ctx, now)
	if err != nil {
		return 0, err
	}
	for _, job := range jobs {
		sc.executeJob(ctx, job)
	}
	return len(jobs), nil
}

// ClaimDueForRoutine attempts to durably claim one specific scheduled fire instant for routineID.
// Returns (occ, true, nil) if this caller won the claim, or (nil, false, nil) if another worker
// already claimed it or the routine is paused/inactive/native-managed.
func (sc *Scheduler) ClaimDueForRoutine(ctx context.Context, routineID string, scheduledFor time.Time) (*Occurrence, bool, error) {
	scheduledFor = scheduledFor.UTC().Truncate(time.Second)
	occKey := ScheduledOccurrenceKey(routineID, scheduledFor)
	occID := crypto.UUIDv7()
	leaseUntil := sc.now().Add(sc.leaseDuration)

	var claimed *Occurrence
	err := db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		r, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM agent_routines WHERE id = $1::uuid FOR UPDATE`, routineSelectColumns),
			routineID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !r.Enabled || r.KagentScheduleID != nil || r.ConsecutiveFailures >= AutoPauseFailureThreshold {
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

		nextRun, err := NextFireTime(r.Schedule, r.Timezone, scheduledFor)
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
		occ, won, err := sc.ClaimDueForRoutine(ctx, cand.id, cand.due)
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

// RunNow creates a manual occurrence (occurrence_key="manual:<uuid>") for a Member-owned
// Routine and executes it immediately through TaskRunner with Unattended=true.
func (sc *Scheduler) RunNow(ctx context.Context, orgID, userID, routineID string) (*Occurrence, error) {
	r, err := sc.store.Get(ctx, orgID, userID, routineID)
	if err != nil {
		return nil, err
	}
	now := sc.now()
	occID := crypto.UUIDv7()
	occKey := ManualOccurrenceKey(occID)
	leaseUntil := now.Add(sc.leaseDuration)

	occ, err := scanOccurrence(sc.pool.QueryRow(ctx,
		fmt.Sprintf(`INSERT INTO routine_occurrences
		   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until)
		 VALUES ($1, $2, $3, $4, 'claimed', $5, $6)
		 RETURNING %s`, occurrenceSelectColumns),
		occID, r.ID, occKey, now, sc.workerID, leaseUntil,
	))
	if err != nil {
		return nil, err
	}
	return sc.executeJob(ctx, claimedJob{
		routine:    *r,
		occurrence: *occ,
		scheduled:  false,
	}), nil
}

func (sc *Scheduler) executeJob(ctx context.Context, job claimedJob) *Occurrence {
	r := job.routine
	occ := job.occurrence

	// Ensure a delivery Thread exists (preserving history and creating one if missing).
	deliveryChatID := ""
	if r.DeliveryChatID != nil {
		deliveryChatID = *r.DeliveryChatID
	}
	if deliveryChatID == "" {
		cid := crypto.UUIDv7()
		if _, err := sc.pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, $4)`,
			cid, r.OrgID, r.OwnerUserID, r.Name,
		); err == nil {
			_, _ = sc.pool.Exec(ctx, `UPDATE agent_routines SET delivery_chat_id = $2 WHERE id = $1::uuid`, r.ID, cid)
			deliveryChatID = cid
		}
	}

	// Resolve target kagent Agent from Control Center org_kv (fallback GUILD_KAGENT_PERSONAL_AGENT).
	targetAgent, err := sc.store.ResolveRoutineKagentAgent(ctx, r.OrgID, sc.defaultKagentAgent)
	if err != nil {
		return sc.settleFailure(ctx, r, occ, deliveryChatID, job.scheduled, err.Error())
	}

	// Transition occurrence to running BEFORE invoking external TaskRunner so crashes
	// after dispatch can never re-dispatch the same occurrence.
	if _, err := sc.pool.Exec(ctx,
		`UPDATE routine_occurrences SET status = 'running', lease_until = NULL WHERE id = $1::uuid`,
		occ.ID,
	); err != nil {
		sc.logger.Warn("failed to mark routine occurrence running", "occurrence_id", occ.ID, "err", err)
	}

	if sc.runner == nil {
		return sc.settleFailure(ctx, r, occ, deliveryChatID, job.scheduled, "routine task runner is not configured")
	}

	res, runErr := sc.runner.RunRoutineTask(ctx, TaskRequest{
		OrgID:          r.OrgID,
		UserID:         r.OwnerUserID,
		RoutineID:      r.ID,
		RoutineName:    r.Name,
		OccurrenceID:   occ.ID,
		OccurrenceKey:  occ.OccurrenceKey,
		DeliveryChatID: deliveryChatID,
		KagentAgent:    targetAgent,
		Prompt:         r.Prompt,
		Unattended:     true,
		Scheduled:      job.scheduled,
	})
	if runErr != nil {
		return sc.settleFailure(ctx, r, occ, deliveryChatID, job.scheduled, runErr.Error())
	}
	return sc.settleSuccess(ctx, r, occ, res)
}

func (sc *Scheduler) settleSuccess(ctx context.Context, r Routine, occ Occurrence, res TaskResult) *Occurrence {
	var taskID *string
	if res.TaskID != "" {
		taskID = &res.TaskID
	}
	var runID *string
	if crypto.IsUUID(res.RunID) {
		runID = &res.RunID
	}
	var settled *Occurrence
	_ = db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		o, err := scanOccurrence(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE routine_occurrences SET
			   status = 'succeeded',
			   kagent_task_id = COALESCE($2, kagent_task_id),
			   run_id = COALESCE($3::uuid, run_id),
			   error_text = NULL,
			   settled_at = now()
			 WHERE id = $1::uuid
			 RETURNING %s`, occurrenceSelectColumns),
			occ.ID, taskID, runID,
		))
		if err != nil {
			return err
		}
		settled = o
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
	if settled != nil {
		return settled
	}
	occ.Status = "succeeded"
	return &occ
}

func (sc *Scheduler) settleFailure(ctx context.Context, r Routine, occ Occurrence, deliveryChatID string, scheduled bool, errMsg string) *Occurrence {
	var settled *Occurrence
	_ = db.WithTx(ctx, sc.pool, func(tx pgx.Tx) error {
		o, err := scanOccurrence(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE routine_occurrences SET
			   status = 'failed',
			   error_text = $2,
			   settled_at = now()
			 WHERE id = $1::uuid
			 RETURNING %s`, occurrenceSelectColumns),
			occ.ID, errMsg,
		))
		if err != nil {
			return err
		}
		settled = o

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
			payload, _ := json.Marshal(map[string]any{
				"type":                 "system_message",
				"content":              noticeText,
				"routine_id":           r.ID,
				"occurrence_id":        occ.ID,
				"consecutive_failures": newFailures,
				"auto_paused":          autoPaused,
			})
			if _, err := tx.Exec(ctx,
				`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2::uuid, 'system_message', $3::jsonb)`,
				crypto.UUIDv7(), deliveryChatID, string(payload),
			); err != nil {
				return err
			}
			_ = db.Notify(ctx, tx, NotifyChannelThreadCommitted, deliveryChatID)
		}

		action := "failed"
		if autoPaused {
			action = "auto_paused"
		}
		return notifyRoutinesTx(ctx, tx, r.OrgID, r.OwnerUserID, r.ID, action)
	})
	if settled != nil {
		return settled
	}
	occ.Status = "failed"
	occ.ErrorText = &errMsg
	return &occ
}
