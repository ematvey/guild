package routines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/org"
)

const (
	NotifyChannelRoutines        = "guild_routines"
	NotifyChannelThreadCommitted = "guild_thread_committed"
	NotifyChannelWorkspace       = "guild_workspace"

	// AutoPauseFailureThreshold is the number of consecutive scheduled failures
	// that automatically pauses a Routine before another scheduled run dispatches.
	AutoPauseFailureThreshold = 3
)

// APIError is a structured HTTP error for routine routes.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errForbidden(msg string) *APIError  { return &APIError{http.StatusForbidden, "forbidden", msg} }
func errNotFound(msg string) *APIError   { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError {
	return &APIError{http.StatusInternalServerError, "internal", msg}
}
func errUnavailable(msg string) *APIError {
	return &APIError{http.StatusServiceUnavailable, "unavailable", msg}
}

// Routine represents a Member-owned recurring Routine stored in agent_routines.
type Routine struct {
	ID                      string  `json:"id"`
	OrgID                   string  `json:"org_id"`
	OwnerUserID             string  `json:"owner_user_id"`
	AgentID                 *string `json:"agent_id,omitempty"`
	DeliveryChatID          *string `json:"delivery_chat_id"`
	ProfileID               *string `json:"profile_id,omitempty"`
	Name                    string  `json:"name"`
	Kind                    string  `json:"kind"`
	Schedule                string  `json:"schedule"`
	Timezone                string  `json:"timezone"`
	Prompt                  string  `json:"prompt"`
	Delivery                string  `json:"delivery"`
	Enabled                 bool    `json:"enabled"`
	Paused                  bool    `json:"paused"`
	ConsecutiveFailures     int     `json:"consecutive_failures"`
	LastFailureAt           *string `json:"last_failure_at"`
	AutoPausedAt            *string `json:"auto_paused_at"`
	NextRunAt               *string `json:"next_run_at"`
	KagentScheduleID        *string `json:"kagent_schedule_id,omitempty"`
	RetiredNativeScheduleID *string `json:"retired_native_schedule_id,omitempty"`
	CreatedAt               string  `json:"created_at"`
	UpdatedAt               string  `json:"updated_at"`
}

// Occurrence represents one durably claimed scheduled or manual Routine execution.
type Occurrence struct {
	ID                  string  `json:"id"`
	RoutineID           string  `json:"routine_id"`
	OccurrenceKey       string  `json:"occurrence_key"`
	ScheduledFor        string  `json:"scheduled_for"`
	Status              string  `json:"status"`
	KagentTaskID        *string `json:"kagent_task_id"`
	RunID               *string `json:"run_id"`
	RunChatID           *string `json:"run_chat_id,omitempty"`
	DeliveryChatID      *string `json:"delivery_chat_id,omitempty"`
	ClaimedBy           *string `json:"claimed_by,omitempty"`
	LeaseUntil          *string `json:"lease_until,omitempty"`
	ExecutionDeadlineAt *string `json:"execution_deadline_at,omitempty"`
	ErrorText           *string `json:"error_text"`
	CreatedAt           string  `json:"created_at"`
	SettledAt           *string `json:"settled_at"`
}

// RoutineRun is a navigable AgentRun-shaped history record joining routine_occurrences
// with its linked agent_runs row so Control Center and Work views can inspect runs directly.
type RoutineRun struct {
	ID              string  `json:"id"`
	AgentID         *string `json:"agent_id"`
	UserID          *string `json:"user_id"`
	ThreadID        *string `json:"thread_id"`
	ChatID          *string `json:"chat_id"`
	RoutineID       *string `json:"routine_id"`
	ParentRunID     *string `json:"parent_run_id"`
	DelegateAgentID *string `json:"delegate_agent_id"`
	Depth           int     `json:"depth"`
	Trigger         string  `json:"trigger"`
	Status          string  `json:"status"`
	Summary         *string `json:"summary"`
	ErrorCode       *string `json:"error_code"`
	ErrorMessage    *string `json:"error_message"`
	ErrorStep       *string `json:"error_step"`
	Tokens          int64   `json:"tokens"`
	StartedAt       *string `json:"started_at"`
	FinishedAt      *string `json:"finished_at"`
	CreatedAt       string  `json:"created_at"`
	AgentName       *string `json:"agent_name"`
	RoutineName     *string `json:"routine_name"`
	OccurrenceID    string  `json:"occurrence_id"`
	ScheduledFor    string  `json:"scheduled_for"`
}

// CreateInput holds fields for creating a recurring Member-owned Routine.
type CreateInput struct {
	Name            string
	Kind            string // must be "" or "cron"; "once" is rejected
	Schedule        string
	Timezone        string
	RunAt           *string // rejected with 400 (one-time reminders retired)
	Prompt          string
	Delivery        string  // "thread" (default) or "new_chat"
	DeliveryChatID  *string // optional existing owned Thread; auto-created if omitted
	ProfileID       *string // optional Execution Profile UUID
	Profile         *string // optional Execution Profile slug
	Enabled         *bool
	CallerIsAdmin   bool
	CallerTeams     []string
	CallerAuthKnown bool
}

// UpdateInput holds fields for updating a recurring Member-owned Routine.
type UpdateInput struct {
	Name            *string
	Kind            *string
	Schedule        *string
	Timezone        *string
	RunAt           *string
	Prompt          *string
	Delivery        *string
	DeliveryChatID  *string
	ProfileID       *string
	Profile         *string
	Enabled         *bool
	Paused          *bool
	CallerIsAdmin   bool
	CallerTeams     []string
	CallerAuthKnown bool
}

// NativeScheduleDisabler disables an upstream native schedule during cutover.
type NativeScheduleDisabler interface {
	DisableNativeSchedule(ctx context.Context, orgID, nativeScheduleID string) error
}

// Store manages Member-owned Routines and durable occurrence claims in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// NewStore creates a routines Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{
		pool: pool,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// SetClock overrides the clock used for scheduling calculations (intended for tests).
func (s *Store) SetClock(fn func() time.Time) {
	if fn != nil {
		s.now = fn
	}
}

const routineSelectColumns = `
	id::text, COALESCE(org_id::text, ''), COALESCE(owner_user_id::text, created_by_user_id::text, ''),
	agent_id::text, delivery_chat_id::text, profile_id::text,
	name, kind, COALESCE(schedule, ''), timezone, prompt, delivery,
	enabled, consecutive_failures, last_failure_at, auto_paused_at, next_run_at,
	kagent_schedule_id::text, retired_native_schedule_id::text,
	created_at, updated_at
`

func scanRoutine(row pgx.Row) (*Routine, error) {
	var r Routine
	var lastFailure, autoPaused, nextRun *time.Time
	var createdAt, updatedAt time.Time
	err := row.Scan(
		&r.ID, &r.OrgID, &r.OwnerUserID,
		&r.AgentID, &r.DeliveryChatID, &r.ProfileID,
		&r.Name, &r.Kind, &r.Schedule, &r.Timezone, &r.Prompt, &r.Delivery,
		&r.Enabled, &r.ConsecutiveFailures, &lastFailure, &autoPaused, &nextRun,
		&r.KagentScheduleID, &r.RetiredNativeScheduleID,
		&createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.Paused = !r.Enabled
	r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	r.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	if lastFailure != nil {
		s := lastFailure.UTC().Format(time.RFC3339Nano)
		r.LastFailureAt = &s
	}
	if autoPaused != nil {
		s := autoPaused.UTC().Format(time.RFC3339Nano)
		r.AutoPausedAt = &s
	}
	if nextRun != nil {
		s := nextRun.UTC().Format(time.RFC3339Nano)
		r.NextRunAt = &s
	}
	return &r, nil
}

const occurrenceSelectColumns = `
	id::text, routine_id::text, occurrence_key, scheduled_for, status,
	kagent_task_id, run_id::text, run_chat_id::text, claimed_by, lease_until, execution_deadline_at, error_text,
	created_at, settled_at
`

const occurrenceSelectColumnsPrefixed = `
	ro.id::text, ro.routine_id::text, ro.occurrence_key, ro.scheduled_for, ro.status,
	ro.kagent_task_id, ro.run_id::text, ro.run_chat_id::text, ro.claimed_by, ro.lease_until, ro.execution_deadline_at, ro.error_text,
	ro.created_at, ro.settled_at
`

func scanOccurrence(row pgx.Row) (*Occurrence, error) {
	var o Occurrence
	var schedFor, createdAt time.Time
	var leaseUntil, execDeadline, settledAt *time.Time
	err := row.Scan(
		&o.ID, &o.RoutineID, &o.OccurrenceKey, &schedFor, &o.Status,
		&o.KagentTaskID, &o.RunID, &o.RunChatID, &o.ClaimedBy, &leaseUntil, &execDeadline, &o.ErrorText,
		&createdAt, &settledAt,
	)
	if err != nil {
		return nil, err
	}
	o.ScheduledFor = schedFor.UTC().Format(time.RFC3339Nano)
	o.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if leaseUntil != nil {
		s := leaseUntil.UTC().Format(time.RFC3339Nano)
		o.LeaseUntil = &s
	}
	if execDeadline != nil {
		s := execDeadline.UTC().Format(time.RFC3339Nano)
		o.ExecutionDeadlineAt = &s
	}
	if settledAt != nil {
		s := settledAt.UTC().Format(time.RFC3339Nano)
		o.SettledAt = &s
	}
	return &o, nil
}

func notifyRoutinesTx(ctx context.Context, exec db.Querier, orgID, userID, routineID, action string) error {
	payload, _ := json.Marshal(map[string]string{
		"org_id":     orgID,
		"user_id":    userID,
		"routine_id": routineID,
		"action":     action,
	})
	return db.Notify(ctx, exec, NotifyChannelRoutines, string(payload))
}

func validateDelivery(raw, fallback string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback, nil
	}
	if v != "thread" && v != "new_chat" {
		return "", errBadRequest("delivery must be thread or new_chat")
	}
	return v, nil
}

func resolveRoutineProfileTx(
	ctx context.Context,
	tx pgx.Tx,
	orgID, userID string,
	callerAuthKnown, callerIsAdmin bool,
	callerTeams []string,
	profileIDPtr, profileSlugPtr *string,
	validateDefault bool,
) (*string, bool, error) {
	authorizeTeams := func(allowedTeams []string) error {
		if len(allowedTeams) == 0 {
			return nil
		}
		isAdmin := callerIsAdmin
		teams := callerTeams
		if !callerAuthKnown {
			var dbRole string
			uErr := tx.QueryRow(ctx,
				`SELECT COALESCE(role, '')
				 FROM users
				 WHERE id = $1::uuid AND org_id = $2::uuid`,
				userID, orgID,
			).Scan(&dbRole)
			if uErr == nil {
				isAdmin = isAdmin || dbRole == "admin"
			}
		}
		if isAdmin {
			return nil
		}
		if teams == nil {
			rows, tErr := tx.Query(ctx,
				`SELECT t.name
				 FROM team_members tm
				 JOIN teams t ON t.id = tm.team_id
				 WHERE t.org_id = $1::uuid AND tm.user_id = $2::uuid`,
				orgID, userID,
			)
			if tErr == nil {
				for rows.Next() {
					var name string
					if rows.Scan(&name) == nil {
						teams = append(teams, name)
					}
				}
				rows.Close()
			}
		}
		for _, req := range allowedTeams {
			reqClean := strings.TrimSpace(req)
			if reqClean == "" {
				continue
			}
			for _, t := range teams {
				if strings.EqualFold(strings.TrimSpace(t), reqClean) {
					return nil
				}
			}
		}
		return errForbidden("caller is not authorized for this profile")
	}

	authorizeDefaultRoutineProfile := func() error {
		var defaultAllowed []string
		dErr := tx.QueryRow(ctx,
			`SELECT COALESCE(allowed_teams, '{}')
			 FROM profiles
			 WHERE org_id = $1::uuid
			 ORDER BY is_default_routine DESC, is_default_thread DESC, created_at ASC
			 LIMIT 1`,
			orgID,
		).Scan(&defaultAllowed)
		if errors.Is(dErr, pgx.ErrNoRows) {
			return nil
		}
		if dErr != nil {
			return dErr
		}
		return authorizeTeams(defaultAllowed)
	}

	if profileIDPtr == nil && profileSlugPtr == nil {
		if validateDefault {
			if err := authorizeDefaultRoutineProfile(); err != nil {
				return nil, false, err
			}
		}
		return nil, false, nil
	}
	var pid, slug string
	if profileIDPtr != nil {
		pid = strings.TrimSpace(*profileIDPtr)
	}
	if profileSlugPtr != nil {
		slug = strings.TrimSpace(*profileSlugPtr)
	}
	if pid == "" && slug == "" {
		if err := authorizeDefaultRoutineProfile(); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	if pid != "" && !crypto.IsUUID(pid) {
		return nil, false, errBadRequest("invalid profile_id")
	}

	var (
		foundID      string
		foundSlug    string
		allowedTeams []string
		err          error
	)
	if pid != "" {
		err = tx.QueryRow(ctx,
			`SELECT id::text, slug, COALESCE(allowed_teams, '{}')
			 FROM profiles
			 WHERE org_id = $1::uuid AND id = $2::uuid`,
			orgID, pid,
		).Scan(&foundID, &foundSlug, &allowedTeams)
	} else {
		err = tx.QueryRow(ctx,
			`SELECT id::text, slug, COALESCE(allowed_teams, '{}')
			 FROM profiles
			 WHERE org_id = $1::uuid AND slug = $2`,
			orgID, slug,
		).Scan(&foundID, &foundSlug, &allowedTeams)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, errNotFound("no such profile")
	}
	if err != nil {
		return nil, false, err
	}
	if pid != "" && slug != "" && foundSlug != slug {
		return nil, false, errBadRequest("profile_id and profile do not match")
	}
	if err := authorizeTeams(allowedTeams); err != nil {
		return nil, false, err
	}
	return &foundID, true, nil
}

func ensureDeliveryChatTx(ctx context.Context, tx pgx.Tx, orgID, userID, title string, requestedChatID, profileID *string) (string, error) {
	if requestedChatID != nil && strings.TrimSpace(*requestedChatID) != "" {
		cid := strings.TrimSpace(*requestedChatID)
		if !crypto.IsUUID(cid) {
			return "", errBadRequest("invalid delivery_chat_id")
		}
		var exists bool
		err := tx.QueryRow(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM chats
			   WHERE id = $1::uuid AND org_id = $2::uuid AND user_id = $3::uuid
			     AND deleted_at IS NULL AND archived_at IS NULL
			 )`,
			cid, orgID, userID,
		).Scan(&exists)
		if err != nil {
			return "", err
		}
		if !exists {
			return "", errBadRequest("delivery_chat_id must reference an active Thread owned by the caller")
		}
		return cid, nil
	}
	chatID := crypto.UUIDv7()
	if _, err := tx.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, profile_id) VALUES ($1, $2, $3, $4, $5)`,
		chatID, orgID, userID, title, profileID,
	); err != nil {
		return "", err
	}
	return chatID, nil
}

// Create creates a Member-owned recurring Routine, auto-creating a delivery Thread if omitted.
// One-time reminders (kind="once" or run_at set) are rejected with 400 Bad Request.
func (s *Store) Create(ctx context.Context, orgID, userID string, in CreateInput) (*Routine, error) {
	kind := strings.TrimSpace(in.Kind)
	if kind == "once" || (in.RunAt != nil && strings.TrimSpace(*in.RunAt) != "") {
		return nil, errBadRequest("one-time reminders are retired; routines must use a recurring cron schedule")
	}
	if kind != "" && kind != "cron" {
		return nil, errBadRequest("kind must be cron")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errBadRequest("name must not be empty")
	}
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return nil, errBadRequest("prompt must not be empty")
	}
	schedule, err := NormalizeSchedule(in.Schedule)
	if err != nil {
		return nil, err
	}
	tz, _, err := ParseTimezone(in.Timezone)
	if err != nil {
		return nil, err
	}
	delivery, err := validateDelivery(in.Delivery, "thread")
	if err != nil {
		return nil, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	var nextRun *time.Time
	if enabled {
		nt, err := NextFireTime(schedule, tz, s.now())
		if err != nil {
			return nil, err
		}
		nextRun = &nt
	}

	id := crypto.UUIDv7()
	var created *Routine
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		profileID, _, err := resolveRoutineProfileTx(
			ctx, tx, orgID, userID,
			in.CallerAuthKnown, in.CallerIsAdmin, in.CallerTeams,
			in.ProfileID, in.Profile, true,
		)
		if err != nil {
			return err
		}
		deliveryChatID, err := ensureDeliveryChatTx(ctx, tx, orgID, userID, name, in.DeliveryChatID, profileID)
		if err != nil {
			return err
		}
		r, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`INSERT INTO agent_routines
			   (id, org_id, owner_user_id, created_by_user_id, agent_id, delivery_chat_id, profile_id,
			    name, kind, schedule, timezone, prompt, delivery, enabled, next_run_at)
			 VALUES ($1, $2, $3, $3, NULL, $4, $5, $6, 'cron', $7, $8, $9, $10, $11, $12)
			 RETURNING %s`, routineSelectColumns),
			id, orgID, userID, deliveryChatID, profileID, name, schedule, tz, prompt, delivery, enabled, nextRun,
		))
		if err != nil {
			return err
		}
		created = r
		return notifyRoutinesTx(ctx, tx, orgID, userID, id, "created")
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// List returns all Routines owned by (orgID, userID).
func (s *Store) List(ctx context.Context, orgID, userID string) ([]Routine, error) {
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s FROM agent_routines
		 WHERE org_id = $1::uuid AND owner_user_id = $2::uuid
		 ORDER BY created_at DESC`, routineSelectColumns),
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Routine, 0)
	for rows.Next() {
		r, err := scanRoutine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ListForAgent returns Routines owned by (orgID, userID) linked to agentID (read-only compatibility).
func (s *Store) ListForAgent(ctx context.Context, orgID, userID, agentID string) ([]Routine, error) {
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s FROM agent_routines
		 WHERE org_id = $1::uuid AND owner_user_id = $2::uuid AND agent_id = $3::uuid
		 ORDER BY created_at DESC`, routineSelectColumns),
		orgID, userID, agentID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Routine, 0)
	for rows.Next() {
		r, err := scanRoutine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// Get returns one Routine owned by (orgID, userID).
func (s *Store) Get(ctx context.Context, orgID, userID, routineID string) (*Routine, error) {
	r, err := scanRoutine(s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM agent_routines
		 WHERE id = $1::uuid AND org_id = $2::uuid AND owner_user_id = $3::uuid`, routineSelectColumns),
		routineID, orgID, userID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such routine")
	}
	return r, err
}

// GetByID loads a Routine by ID for internal scheduler operations.
func (s *Store) GetByID(ctx context.Context, routineID string) (*Routine, error) {
	r, err := scanRoutine(s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM agent_routines WHERE id = $1::uuid`, routineSelectColumns),
		routineID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such routine")
	}
	return r, err
}

// Update modifies a Member-owned recurring Routine. Rejects one-time reminder edits.
func (s *Store) Update(ctx context.Context, orgID, userID, routineID string, patch UpdateInput) (*Routine, error) {
	if (patch.Kind != nil && strings.TrimSpace(*patch.Kind) == "once") ||
		(patch.RunAt != nil && strings.TrimSpace(*patch.RunAt) != "") {
		return nil, errBadRequest("one-time reminders are retired; routines must use a recurring cron schedule")
	}
	if patch.Kind != nil && strings.TrimSpace(*patch.Kind) != "" && strings.TrimSpace(*patch.Kind) != "cron" {
		return nil, errBadRequest("kind must be cron")
	}

	var updated *Routine
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM agent_routines
			 WHERE id = $1::uuid AND org_id = $2::uuid AND owner_user_id = $3::uuid FOR UPDATE`, routineSelectColumns),
			routineID, orgID, userID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such routine")
		}
		if err != nil {
			return err
		}

		name := cur.Name
		if patch.Name != nil {
			name = strings.TrimSpace(*patch.Name)
			if name == "" {
				return errBadRequest("name must not be empty")
			}
		}
		prompt := cur.Prompt
		if patch.Prompt != nil {
			prompt = strings.TrimSpace(*patch.Prompt)
			if prompt == "" {
				return errBadRequest("prompt must not be empty")
			}
		}
		schedule := cur.Schedule
		if patch.Schedule != nil {
			schedule, err = NormalizeSchedule(*patch.Schedule)
			if err != nil {
				return err
			}
		}
		tz := cur.Timezone
		if patch.Timezone != nil {
			tz, _, err = ParseTimezone(*patch.Timezone)
			if err != nil {
				return err
			}
		}
		delivery := cur.Delivery
		if patch.Delivery != nil {
			delivery, err = validateDelivery(*patch.Delivery, cur.Delivery)
			if err != nil {
				return err
			}
		}
		profileID := cur.ProfileID
		resolvedProfileID, setProfile, err := resolveRoutineProfileTx(
			ctx, tx, orgID, userID,
			patch.CallerAuthKnown, patch.CallerIsAdmin, patch.CallerTeams,
			patch.ProfileID, patch.Profile, false,
		)
		if err != nil {
			return err
		}
		if setProfile {
			profileID = resolvedProfileID
		}

		deliveryChatID := cur.DeliveryChatID
		if patch.DeliveryChatID != nil {
			cid, err := ensureDeliveryChatTx(ctx, tx, orgID, userID, name, patch.DeliveryChatID, profileID)
			if err != nil {
				return err
			}
			deliveryChatID = &cid
		}

		enabled := cur.Enabled
		if patch.Enabled != nil {
			enabled = *patch.Enabled
		} else if patch.Paused != nil {
			enabled = !*patch.Paused
		}

		resetFailures := !cur.Enabled && enabled
		timingChanged := schedule != cur.Schedule || tz != cur.Timezone
		var nextRun *time.Time
		if enabled && cur.KagentScheduleID == nil {
			if !resetFailures && !timingChanged && cur.NextRunAt != nil {
				if parsed, err := time.Parse(time.RFC3339Nano, *cur.NextRunAt); err == nil {
					nextRun = &parsed
				}
			}
			if nextRun == nil {
				nt, err := NextFireTime(schedule, tz, s.now())
				if err != nil {
					return err
				}
				nextRun = &nt
			}
		}

		r, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE agent_routines SET
			   name = $2,
			   prompt = $3,
			   schedule = $4,
			   timezone = $5,
			   delivery = $6,
			   delivery_chat_id = $7,
			   enabled = $8,
			   next_run_at = $9,
			   consecutive_failures = CASE WHEN $10 THEN 0 ELSE consecutive_failures END,
			   auto_paused_at = CASE WHEN $10 THEN NULL ELSE auto_paused_at END,
			   profile_id = $11,
			   updated_at = now()
			 WHERE id = $1::uuid
			 RETURNING %s`, routineSelectColumns),
			routineID, name, prompt, schedule, tz, delivery, deliveryChatID, enabled, nextRun, resetFailures, profileID,
		))
		if err != nil {
			return err
		}
		updated = r
		return notifyRoutinesTx(ctx, tx, orgID, userID, routineID, "updated")
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// Pause disables scheduled execution for a Member-owned Routine.
func (s *Store) Pause(ctx context.Context, orgID, userID, routineID string) (*Routine, error) {
	var out *Routine
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		r, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE agent_routines SET
			   enabled = false, next_run_at = NULL, updated_at = now()
			 WHERE id = $1::uuid AND org_id = $2::uuid AND owner_user_id = $3::uuid
			 RETURNING %s`, routineSelectColumns),
			routineID, orgID, userID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such routine")
		}
		if err != nil {
			return err
		}
		out = r
		return notifyRoutinesTx(ctx, tx, orgID, userID, routineID, "paused")
	})
	return out, err
}

// Resume re-enables a Member-owned Routine, resetting consecutive_failures and clearing auto_paused_at.
func (s *Store) Resume(ctx context.Context, orgID, userID, routineID string) (*Routine, error) {
	var out *Routine
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		cur, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM agent_routines
			 WHERE id = $1::uuid AND org_id = $2::uuid AND owner_user_id = $3::uuid FOR UPDATE`, routineSelectColumns),
			routineID, orgID, userID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such routine")
		}
		if err != nil {
			return err
		}
		var nextRun *time.Time
		if cur.KagentScheduleID == nil {
			nt, err := NextFireTime(cur.Schedule, cur.Timezone, s.now())
			if err != nil {
				return err
			}
			nextRun = &nt
		}
		r, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE agent_routines SET
			   enabled = true,
			   consecutive_failures = 0,
			   auto_paused_at = NULL,
			   next_run_at = $2,
			   updated_at = now()
			 WHERE id = $1::uuid
			 RETURNING %s`, routineSelectColumns),
			routineID, nextRun,
		))
		if err != nil {
			return err
		}
		out = r
		return notifyRoutinesTx(ctx, tx, orgID, userID, routineID, "resumed")
	})
	return out, err
}

// Delete removes a Member-owned Routine.
func (s *Store) Delete(ctx context.Context, orgID, userID, routineID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`DELETE FROM agent_routines WHERE id = $1::uuid AND org_id = $2::uuid AND owner_user_id = $3::uuid`,
			routineID, orgID, userID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such routine")
		}
		return notifyRoutinesTx(ctx, tx, orgID, userID, routineID, "deleted")
	})
}

// ListOccurrences returns durable Routine occurrences ordered newest first.
func (s *Store) ListOccurrences(ctx context.Context, routineID string, limit int, before *time.Time) ([]Occurrence, error) {
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s FROM routine_occurrences
		 WHERE routine_id = $1::uuid
		   AND ($2::timestamptz IS NULL OR scheduled_for < $2::timestamptz)
		 ORDER BY scheduled_for DESC, created_at DESC
		 LIMIT $3`, occurrenceSelectColumns),
		routineID, before, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Occurrence, 0)
	for rows.Next() {
		o, err := scanOccurrence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

const routineRunSelectFrom = `
	SELECT COALESCE(ar.id, ro.id)::text,
	       COALESCE(ar.agent_id, r.agent_id)::text,
	       COALESCE(ar.user_id, r.owner_user_id)::text,
	       ar.thread_id::text,
	       COALESCE(ar.chat_id, ro.run_chat_id, at.chat_id, r.delivery_chat_id)::text,
	       ro.routine_id::text,
	       ar.parent_run_id::text,
	       ar.delegate_agent_id::text,
	       COALESCE(ar.depth, 0),
	       CASE
	         WHEN starts_with(ro.occurrence_key, 'manual:') THEN 'manual'
	         ELSE COALESCE(NULLIF(ar.trigger, 'message'), 'routine')
	       END,
	       CASE
	         WHEN ar.status IN ('succeeded', 'failed', 'cancelled', 'silent', 'skipped') THEN ar.status
	         WHEN ro.status IN ('succeeded', 'failed', 'skipped') THEN ro.status
	         WHEN ar.status IN ('queued', 'running') THEN ar.status
	         WHEN ro.status = 'running' THEN 'running'
	         WHEN ro.status IN ('pending', 'claimed') THEN 'queued'
	         ELSE ro.status
	       END,
	       ar.summary,
	       ar.error_code,
	       COALESCE(ar.error_message, ro.error_text),
	       ar.error_step,
	       COALESCE(ar.tokens, 0)::bigint,
	       COALESCE(ar.started_at, ro.created_at),
	       COALESCE(ar.finished_at, ro.settled_at),
	       COALESCE(ar.created_at, ro.created_at),
	       COALESCE(
	         NULLIF(a.name, ''),
	         NULLIF(split_part(COALESCE(ar.kagent_agent, ''), '/', 2), ''),
	         NULLIF(ar.kagent_agent, '')
	       ),
	       r.name,
	       ro.id::text,
	       ro.scheduled_for
	FROM routine_occurrences ro
	JOIN agent_routines r ON r.id = ro.routine_id
	LEFT JOIN agent_runs ar ON ar.id = ro.run_id
	LEFT JOIN agent_threads at ON at.id = ar.thread_id
	LEFT JOIN agents a ON a.id = COALESCE(ar.agent_id, r.agent_id)
`

func scanRoutineRun(row pgx.Row) (*RoutineRun, error) {
	var rr RoutineRun
	var startedAt, finishedAt *time.Time
	var createdAt, scheduledFor time.Time
	err := row.Scan(
		&rr.ID, &rr.AgentID, &rr.UserID, &rr.ThreadID, &rr.ChatID,
		&rr.RoutineID, &rr.ParentRunID, &rr.DelegateAgentID, &rr.Depth,
		&rr.Trigger, &rr.Status, &rr.Summary, &rr.ErrorCode, &rr.ErrorMessage,
		&rr.ErrorStep, &rr.Tokens, &startedAt, &finishedAt, &createdAt,
		&rr.AgentName, &rr.RoutineName, &rr.OccurrenceID, &scheduledFor,
	)
	if err != nil {
		return nil, err
	}
	rr.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	rr.ScheduledFor = scheduledFor.UTC().Format(time.RFC3339Nano)
	if startedAt != nil {
		s := startedAt.UTC().Format(time.RFC3339Nano)
		rr.StartedAt = &s
	}
	if finishedAt != nil {
		s := finishedAt.UTC().Format(time.RFC3339Nano)
		rr.FinishedAt = &s
	}
	return &rr, nil
}

// ListRuns returns navigable AgentRun-shaped history records for routineID, newest first.
func (s *Store) ListRuns(ctx context.Context, routineID string, limit int, before *time.Time) ([]RoutineRun, error) {
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx,
		routineRunSelectFrom+`
		WHERE ro.routine_id = $1::uuid
		  AND ($2::timestamptz IS NULL OR ro.scheduled_for < $2::timestamptz)
		ORDER BY ro.scheduled_for DESC, ro.created_at DESC
		LIMIT $3`,
		routineID, before, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RoutineRun, 0)
	for rows.Next() {
		rr, err := scanRoutineRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rr)
	}
	return out, rows.Err()
}

// GetRunByOccurrence returns the navigable AgentRun-shaped record for one routine occurrence.
func (s *Store) GetRunByOccurrence(ctx context.Context, occurrenceID string) (*RoutineRun, error) {
	rr, err := scanRoutineRun(s.pool.QueryRow(ctx,
		routineRunSelectFrom+`WHERE ro.id = $1::uuid`,
		occurrenceID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return rr, err
}

// ResolveRoutineExecutionTarget resolves the execution target slug for a specific
// Routine: if r.ProfileID is set, it resolves that Profile within r.OrgID FIRST,
// falling back to the org-wide routine target only when r.ProfileID is nil/empty.
func (s *Store) ResolveRoutineExecutionTarget(ctx context.Context, r Routine, fallbackAgent string) (string, error) {
	if r.ProfileID != nil && strings.TrimSpace(*r.ProfileID) != "" {
		pid := strings.TrimSpace(*r.ProfileID)
		if !crypto.IsUUID(pid) {
			return "", fmt.Errorf("routine execution profile %q is invalid", pid)
		}
		var profileSlug string
		err := s.pool.QueryRow(ctx,
			`SELECT slug FROM profiles WHERE id = $1::uuid AND org_id = $2::uuid`,
			pid, r.OrgID,
		).Scan(&profileSlug)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("routine execution profile %s not found in organization", pid)
		}
		if err != nil {
			return "", err
		}
		profileSlug = strings.TrimSpace(profileSlug)
		if profileSlug == "" {
			return "", fmt.Errorf("routine execution profile %s has empty slug", pid)
		}
		return profileSlug, nil
	}
	return s.ResolveRoutineKagentAgent(ctx, r.OrgID, fallbackAgent)
}

// ResolveRoutineKagentAgent resolves the Routine execution target for orgID from
// org_kv['routine_kagent_agent'], the org's default routine Profile slug (v0.9),
// or fallbackAgent.
func (s *Store) ResolveRoutineKagentAgent(ctx context.Context, orgID, fallbackAgent string) (string, error) {
	var saved string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM org_kv WHERE org_id = $1::uuid AND key = $2`,
		orgID, org.KVRoutineKagentAgent,
	).Scan(&saved)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	target := strings.TrimSpace(saved)
	if target == "" {
		var profileSlug string
		pErr := s.pool.QueryRow(ctx,
			`SELECT slug FROM profiles
			 WHERE org_id = $1::uuid
			 ORDER BY is_default_routine DESC, is_default_thread DESC, created_at ASC
			 LIMIT 1`,
			orgID,
		).Scan(&profileSlug)
		if pErr == nil && strings.TrimSpace(profileSlug) != "" {
			target = strings.TrimSpace(profileSlug)
		}
	}
	if target == "" {
		target = strings.TrimSpace(fallbackAgent)
	}
	if target == "" {
		return "", errors.New("routine execution profile is not configured: configure a default Profile or routine_kagent_agent in Control Center")
	}
	return target, nil
}

// CutoverNativeSchedule disables the upstream native schedule first, records it in
// retired_native_schedule_id, clears kagent_schedule_id, and activates Guild
// scheduling while preserving all historical runs and Threads.
func (s *Store) CutoverNativeSchedule(ctx context.Context, routineID string, nativeDisabler NativeScheduleDisabler) (*Routine, error) {
	cur, err := s.GetByID(ctx, routineID)
	if err != nil {
		return nil, err
	}
	if cur.KagentScheduleID == nil || strings.TrimSpace(*cur.KagentScheduleID) == "" {
		return cur, nil
	}
	nativeID := strings.TrimSpace(*cur.KagentScheduleID)
	if nativeDisabler == nil {
		return nil, errors.New("native schedule disabler is required before activating Guild scheduling")
	}
	// Step 1: disable upstream kagent schedule FIRST so two schedulers can never overlap.
	if err := nativeDisabler.DisableNativeSchedule(ctx, cur.OrgID, nativeID); err != nil {
		return nil, fmt.Errorf("disable upstream kagent schedule %s before cutover: %w", nativeID, err)
	}

	// Step 2: atomically retire the native schedule reference and activate Guild next_run_at.
	var updated *Routine
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		locked, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s FROM agent_routines WHERE id = $1::uuid FOR UPDATE`, routineSelectColumns),
			routineID,
		))
		if err != nil {
			return err
		}
		var nextRun *time.Time
		if locked.Enabled && locked.Schedule != "" {
			nt, err := NextFireTime(locked.Schedule, locked.Timezone, s.now())
			if err != nil {
				return err
			}
			nextRun = &nt
		}
		r, err := scanRoutine(tx.QueryRow(ctx,
			fmt.Sprintf(`UPDATE agent_routines SET
			   retired_native_schedule_id = COALESCE(kagent_schedule_id, retired_native_schedule_id),
			   kagent_schedule_id = NULL,
			   kagent_schedule_paused = NULL,
			   kagent_next_execution_at = NULL,
			   next_run_at = COALESCE($2, next_run_at),
			   updated_at = now()
			 WHERE id = $1::uuid
			 RETURNING %s`, routineSelectColumns),
			routineID, nextRun,
		))
		if err != nil {
			return err
		}
		updated = r
		return notifyRoutinesTx(ctx, tx, locked.OrgID, locked.OwnerUserID, routineID, "cutover")
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// HasActiveDeliveryChat reports whether chatID references an active, non-archived,
// non-deleted Thread owned by (orgID, userID).
func (s *Store) HasActiveDeliveryChat(ctx context.Context, orgID, userID, chatID string) (bool, error) {
	if !crypto.IsUUID(chatID) {
		return false, nil
	}
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM chats
		   WHERE id = $1::uuid AND org_id = $2::uuid AND user_id = $3::uuid
		     AND archived_at IS NULL AND deleted_at IS NULL
		 )`,
		chatID, orgID, userID,
	).Scan(&exists)
	return exists, err
}
