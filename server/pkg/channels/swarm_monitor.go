package channels

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/machines"
)

const (
	// RunProbeStateAlive indicates the underlying process/run is confirmed alive.
	// Guild NEVER kills or fails a member in this state, even if silent for hours.
	RunProbeStateAlive = "alive"
	// RunProbeStateDead indicates the underlying process/run is confirmed dead or
	// its host machine has been offline past the offline grace window.
	RunProbeStateDead = "dead"
	// RunProbeStateUnknown indicates transient uncertainty; Guild fails safe and
	// leaves the member untouched.
	RunProbeStateUnknown = "unknown"

	// TaskAuditEventTypeSwarmProbeFailed is the metadata.event_type recorded when
	// SwarmMonitor reaps a confirmed-dead working swarm member.
	TaskAuditEventTypeSwarmProbeFailed = "swarm_member_probe_failed"

	DefaultSwarmMonitorInterval      = 30 * time.Second
	DefaultSwarmStartupGraceWindow   = 90 * time.Second
	DefaultMachineOfflineGraceWindow = 3 * time.Minute
)

// RunProbeResult is the outcome of a Guild-controlled liveness probe for one
// working Task Swarm member.
type RunProbeResult struct {
	State    string // "alive" | "dead" | "unknown"
	Reason   string
	QuietFor time.Duration
}

// RunProbeSource checks whether a working Task Swarm member's underlying
// execution is still alive.
type RunProbeSource interface {
	ProbeRun(ctx context.Context, member TaskSwarmMember) RunProbeResult
}

// RunProbeFunc adapts a plain function to RunProbeSource.
type RunProbeFunc func(ctx context.Context, member TaskSwarmMember) RunProbeResult

// ProbeRun invokes f.
func (f RunProbeFunc) ProbeRun(ctx context.Context, member TaskSwarmMember) RunProbeResult {
	if f == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "no probe configured"}
	}
	return f(ctx, member)
}

// MachineTelemetryLookup is the minimal subset of machines.Store required by
// MachineTelemetryRunProber.
type MachineTelemetryLookup interface {
	GetMachineTelemetrySnapshot(ctx context.Context, orgID, machineID string) (*machines.MachineTelemetrySnapshot, error)
}

// MachineTelemetryRunProber checks Team Machine telemetry (ActiveRunDetails,
// live online presence, and offlineGraceWindow) to determine whether an
// external-harness swarm member's process is still alive.
type MachineTelemetryRunProber struct {
	lookup             MachineTelemetryLookup
	isOnline           func(machineID string) bool
	graceWindow        time.Duration
	offlineGraceWindow time.Duration
	now                func() time.Time
}

// NewMachineTelemetryRunProber builds the default runner-telemetry prober with
// a 90s startup grace window and a 3m machine-offline grace window.
func NewMachineTelemetryRunProber(lookup MachineTelemetryLookup, isOnline func(machineID string) bool) *MachineTelemetryRunProber {
	return &MachineTelemetryRunProber{
		lookup:             lookup,
		isOnline:           isOnline,
		graceWindow:        DefaultSwarmStartupGraceWindow,
		offlineGraceWindow: DefaultMachineOfflineGraceWindow,
		now:                time.Now,
	}
}

// WithGraceWindow overrides the startup grace window used when checking fresh telemetry.
func (p *MachineTelemetryRunProber) WithGraceWindow(d time.Duration) *MachineTelemetryRunProber {
	if d > 0 {
		p.graceWindow = d
	}
	return p
}

// WithOfflineGraceWindow overrides how long an assigned machine may remain offline
// before its working swarm member is considered dead.
func (p *MachineTelemetryRunProber) WithOfflineGraceWindow(d time.Duration) *MachineTelemetryRunProber {
	if d > 0 {
		p.offlineGraceWindow = d
	}
	return p
}

// WithClock overrides the time source (for deterministic unit tests).
func (p *MachineTelemetryRunProber) WithClock(fn func() time.Time) *MachineTelemetryRunProber {
	if fn != nil {
		p.now = fn
	}
	return p
}

// ProbeRun evaluates machine online state and ActiveRunDetails for member.
func (p *MachineTelemetryRunProber) ProbeRun(ctx context.Context, member TaskSwarmMember) RunProbeResult {
	if p == nil || p.lookup == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "telemetry lookup unavailable"}
	}
	if strings.TrimSpace(member.Harness) == "" {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "hosted runtime"}
	}
	machineID := strings.TrimSpace(member.MachineID)
	if machineID == "" {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "no assigned machine"}
	}
	snap, err := p.lookup.GetMachineTelemetrySnapshot(ctx, member.OrgID, machineID)
	if err != nil || snap == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "machine telemetry unavailable"}
	}

	now := p.now().UTC()
	online := p.isOnline != nil && p.isOnline(machineID)

	if online {
		if probe, ok := findMatchingRunProbe(snap.Telemetry.ActiveRunDetails, member); ok {
			if probe.Alive {
				var quietFor time.Duration
				if !probe.LastEventAt.IsZero() && now.After(probe.LastEventAt) {
					quietFor = now.Sub(probe.LastEventAt)
				}
				return RunProbeResult{
					State:    RunProbeStateAlive,
					Reason:   "runner probe confirmed active process",
					QuietFor: quietFor,
				}
			}
			return RunProbeResult{
				State:  RunProbeStateDead,
				Reason: "runner probe confirmed process exited",
			}
		}

		telemetryAt := snapshotTelemetryTime(snap)
		if !telemetryAt.IsZero() && telemetryAt.After(member.UpdatedAt.Add(p.graceWindow)) {
			return RunProbeResult{
				State:  RunProbeStateDead,
				Reason: "runner probe confirmed process exited",
			}
		}
		return RunProbeResult{
			State:  RunProbeStateUnknown,
			Reason: "awaiting fresh runner telemetry",
		}
	}

	lastSeen := snap.LastSeenAt
	if snap.TelemetryUpdatedAt != nil && snap.TelemetryUpdatedAt.After(lastSeen) {
		lastSeen = *snap.TelemetryUpdatedAt
	}
	if !lastSeen.IsZero() && now.Sub(lastSeen) > p.offlineGraceWindow {
		return RunProbeResult{
			State:  RunProbeStateDead,
			Reason: "target machine offline past grace window",
		}
	}
	return RunProbeResult{
		State:  RunProbeStateUnknown,
		Reason: "target machine offline within grace window",
	}
}

func findMatchingRunProbe(probes []machines.ActiveRunProbe, member TaskSwarmMember) (machines.ActiveRunProbe, bool) {
	chatID := ""
	if member.ChatID != nil {
		chatID = strings.TrimSpace(*member.ChatID)
	}
	for _, pr := range probes {
		if chatID != "" && (pr.ChatID == chatID || pr.RunID == chatID) {
			return pr, true
		}
		if pr.RunID != "" && pr.RunID == member.ID {
			return pr, true
		}
	}
	return machines.ActiveRunProbe{}, false
}

func snapshotTelemetryTime(snap *machines.MachineTelemetrySnapshot) time.Time {
	if snap == nil {
		return time.Time{}
	}
	if snap.TelemetryUpdatedAt != nil && !snap.TelemetryUpdatedAt.IsZero() {
		return snap.TelemetryUpdatedAt.UTC()
	}
	if raw := strings.TrimSpace(snap.Telemetry.UpdatedAt); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// SwarmMonitor periodically probes working Task Swarm members using Guild-controlled
// liveness probes instead of brittle TTL leases. Confirmed-alive runs are never
// interrupted regardless of how long they stay quiet; confirmed-dead runs are
// marked failed, audited on the task, and reported to the Swarm Lead.
type SwarmMonitor struct {
	store       *Store
	probe       RunProbeSource
	dispatcher  SwarmDispatcher
	logger      *slog.Logger
	interval    time.Duration
	graceWindow time.Duration
	now         func() time.Time
}

// NewSwarmMonitor creates a SwarmMonitor with default 30s sweep interval and
// 90s startup grace window.
func NewSwarmMonitor(store *Store, probe RunProbeSource, dispatcher SwarmDispatcher, logger *slog.Logger) *SwarmMonitor {
	if logger == nil {
		logger = slog.Default()
	}
	return &SwarmMonitor{
		store:       store,
		probe:       probe,
		dispatcher:  dispatcher,
		logger:      logger,
		interval:    DefaultSwarmMonitorInterval,
		graceWindow: DefaultSwarmStartupGraceWindow,
		now:         time.Now,
	}
}

// WithInterval overrides the periodic sweep interval.
func (m *SwarmMonitor) WithInterval(d time.Duration) *SwarmMonitor {
	if d > 0 {
		m.interval = d
	}
	return m
}

// WithGraceWindow overrides the startup grace window before a working member is probed.
func (m *SwarmMonitor) WithGraceWindow(d time.Duration) *SwarmMonitor {
	if d >= 0 {
		m.graceWindow = d
	}
	return m
}

// WithClock overrides the time source (for deterministic tests).
func (m *SwarmMonitor) WithClock(fn func() time.Time) *SwarmMonitor {
	if fn != nil {
		m.now = fn
	}
	return m
}

type workingSwarmCandidate struct {
	member           TaskSwarmMember
	callerUserID     string
	callerIsAdmin    bool
	admissionPending bool
}

// SweepOnce probes all task_swarm_members in status = 'working' whose stable
// turn-claim boundary (last_activity_at) is older than the startup grace window.
func (m *SwarmMonitor) SweepOnce(ctx context.Context) (reaped int, err error) {
	if m == nil || m.store == nil || m.store.pool == nil || m.probe == nil {
		return 0, nil
	}

	if err := m.recoverResults(ctx); err != nil {
		return 0, err
	}
	cutoff := m.now().UTC().Add(-m.graceWindow)
	rows, err := m.store.pool.Query(ctx,
		`SELECT `+taskSwarmMemberSelect+`,
		        COALESCE(m.active_caller_user_id::text, ct.created_by_user_id::text, ''),
		        CASE WHEN m.active_caller_user_id IS NOT NULL THEN m.active_caller_is_admin ELSE FALSE END,
		        COALESCE(m.admission_pending, FALSE)
		 FROM task_swarm_members m
		 JOIN channel_tasks ct ON ct.id = m.task_id
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.status = 'working'
		   AND COALESCE(m.last_activity_at, m.updated_at) < $1
		   AND ct.deleted_at IS NULL
		   AND ct.swarm_paused = false
		 ORDER BY COALESCE(m.last_activity_at, m.updated_at) ASC`,
		cutoff,
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var candidates []workingSwarmCandidate
	for rows.Next() {
		var c workingSwarmCandidate
		if err := rows.Scan(
			&c.member.ID,
			&c.member.OrgID,
			&c.member.TaskID,
			&c.member.ProfileID,
			&c.member.ProfileSlug,
			&c.member.ProfileLabel,
			&c.member.Handle,
			&c.member.Role,
			&c.member.Status,
			&c.member.ChatID,
			&c.member.Brief,
			&c.member.ModelOverride,
			&c.member.ModelRoute,
			&c.member.RuntimeKind,
			&c.member.Harness,
			&c.member.MachineID,
			&c.member.TurnCount,
			&c.member.PendingWakeup,
			&c.member.PendingWakeupNote,
			&c.member.LastConsumedMessageAt,
			&c.member.LastActivityAt,
			&c.member.CreatedAt,
			&c.member.UpdatedAt,
			&c.member.DestinationMachine, &c.member.WorktreeBase, &c.member.SupervisorID, &c.member.DelegationID,
			&c.callerUserID,
			&c.callerIsAdmin,
			&c.admissionPending,
		); err != nil {
			return 0, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, c := range candidates {
		// Recover claims where guild-server restarted after ClaimSwarmMemberForTurn
		// committed but before RunProfile durably admitted a turn_commands row.
		if c.admissionPending && m.reconcileUnadmittedClaim(ctx, c) {
			reaped++
			continue
		}

		// Reconcile any working member whose Restate turn already reached a terminal
		// state in PostgreSQL (e.g. if guild-server restarted while the turn was in
		// flight and lost the in-memory goroutine awaiting CompleteSwarmMemberTurn).
		if m.reconcileTerminalTurn(ctx, c) {
			reaped++
			continue
		}

		res := m.probe.ProbeRun(ctx, c.member)
		switch res.State {
		case RunProbeStateAlive:
			// Confirmed alive: NEVER kill, NEVER fail — even if silent for hours.
			continue

		case RunProbeStateDead:
			updated, uerr := m.store.MarkSwarmMemberFailedIfWorking(ctx, c.member.OrgID, c.member.TaskID, c.member.ID, c.member.TurnCount)
			if uerr != nil {
				m.logger.Warn("swarm monitor: mark member failed error", "task_id", c.member.TaskID, "handle", c.member.Handle, "err", uerr)
				continue
			}
			if !updated {
				continue
			}
			reaped++

			reason := strings.TrimSpace(res.Reason)
			if reason == "" {
				reason = "liveness probe reported dead"
			}
			body := fmt.Sprintf("marked @%s as failed (%s)", c.member.Handle, reason)
			m.store.RecordTaskEventWithMetadata(ctx, c.member.OrgID, c.member.TaskID, nil, &c.member.ProfileID, c.member.Handle, body, map[string]any{
				"event_type": TaskAuditEventTypeSwarmProbeFailed,
				"handle":     c.member.Handle,
				"member_id":  c.member.ID,
				"reason":     reason,
			})

			m.logger.Info("swarm monitor: reaped dead swarm member",
				"task_id", c.member.TaskID,
				"member_id", c.member.ID,
				"handle", c.member.Handle,
				"role", c.member.Role,
				"reason", reason,
			)

			// If the dead member was a worker (not lead), wake the Swarm Lead so it
			// can retry, reassign, or handle the failure.
			if c.member.Role != SwarmRoleLead && m.dispatcher != nil {
				var lead *TaskSwarmMember
				var lerr error
				if c.member.SupervisorID != "" {
					lead, lerr = m.store.LookupSwarmMemberByID(ctx, c.member.OrgID, c.member.TaskID, c.member.SupervisorID)
				} else {
					lead, lerr = m.store.LookupSwarmLead(ctx, c.member.OrgID, c.member.TaskID)
				}
				if lerr == nil && lead != nil && lead.ID != c.member.ID &&
					lead.Status != SwarmStatusPaused && lead.Status != SwarmStatusDone {
					trigger := fmt.Sprintf("Worker @%s failed liveness probe (%s). Decide whether to retry, reassign, or continue without it.", c.member.Handle, reason)
					ev := SwarmDispatchEvent{
						OrgID:          c.member.OrgID,
						TaskID:         c.member.TaskID,
						MemberID:       lead.ID,
						CallerUserID:   c.callerUserID,
						CallerIsAdmin:  c.callerIsAdmin,
						TriggerSummary: trigger,
						PostFinalText:  false,
					}
					go m.dispatcher.DispatchSwarmMember(context.Background(), ev)
				}
			}

		default:
			// RunProbeStateUnknown or unrecognized state: fail-safe, leave untouched.
			continue
		}
	}
	return reaped, nil
}

// reconcileUnadmittedClaim recovers a working swarm member whose claim
// committed before a server restart prevented RunProfile from durably admitting
// a turn_commands row. If a matching turn_commands row actually exists (crash
// between Submit and clearing admission_pending), it clears admission_pending
// and lets normal terminal-turn reconciliation / probing handle it.
func (m *SwarmMonitor) reconcileUnadmittedClaim(ctx context.Context, c workingSwarmCandidate) bool {
	if m == nil || m.store == nil || m.store.pool == nil || !c.admissionPending {
		return false
	}
	// Check whether a turn was durably admitted specifically for this claim
	// (matching exact task_id + swarm_member_id + swarm_turn_count) rather than
	// relying on timestamp proximity, which could mistake a recently completed
	// previous turn for the current claim.
	var admitted bool
	_ = m.store.pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM turn_commands
			WHERE org_id = $1::uuid
			  AND request->'metadata'->>'task_id' = $2::text
			  AND request->'metadata'->>'swarm_member_id' = $3::text
			  AND request->'metadata'->>'swarm_turn_count' = $4::text
		)`,
		c.member.OrgID, c.member.TaskID, c.member.ID, fmt.Sprintf("%d", c.member.TurnCount),
	).Scan(&admitted)
	if admitted {
		_, _ = m.store.pool.Exec(ctx,
			`UPDATE task_swarm_members SET admission_pending = FALSE WHERE id = $1::uuid AND org_id = $2::uuid`,
			c.member.ID, c.member.OrgID,
		)
		return false
	}

	chatID := ""
	if c.member.ChatID != nil {
		chatID = strings.TrimSpace(*c.member.ChatID)
	}
	updatedMember, hadPendingWakeup, pendingNote, pendingCallerUserID, pendingCallerIsAdmin, cerr := m.store.CompleteSwarmMemberTurnWithCaller(
		ctx, c.member.OrgID, c.member.TaskID, c.member.ID, SwarmStatusIdle, chatID, c.member.TurnCount,
	)
	if cerr != nil {
		return false
	}
	m.logger.Info("swarm monitor: recovered unadmitted swarm claim after restart",
		"task_id", c.member.TaskID,
		"member_id", c.member.ID,
		"handle", c.member.Handle,
		"member_status", updatedMember.Status,
	)
	if updatedMember.Status == SwarmStatusIdle && m.dispatcher != nil {
		note := strings.TrimSpace(pendingNote)
		if note == "" {
			if hadPendingWakeup {
				note = "New swarm updates arrived while your previous turn was restarting. Review the latest Task Message Board messages and continue."
			} else {
				note = "Retrying swarm turn after server restart before turn admission."
			}
		}
		wakeupCallerUserID := c.callerUserID
		wakeupCallerIsAdmin := c.callerIsAdmin
		if crypto.IsUUID(pendingCallerUserID) {
			wakeupCallerUserID = pendingCallerUserID
			wakeupCallerIsAdmin = pendingCallerIsAdmin
		}
		go m.dispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
			OrgID:          c.member.OrgID,
			TaskID:         c.member.TaskID,
			MemberID:       c.member.ID,
			CallerUserID:   wakeupCallerUserID,
			CallerIsAdmin:  wakeupCallerIsAdmin,
			TriggerSummary: note,
			PostFinalText:  false,
		})
	}
	return true
}

// reconcileTerminalTurn checks whether a working swarm member's bound chat
// already settled its latest turn_commands row in PostgreSQL (e.g. after a
// guild-server restart dropped the in-memory goroutine awaiting RunProfile)
// and completes the roster turn durably, dispatching any pending wakeup.
func (m *SwarmMonitor) reconcileTerminalTurn(ctx context.Context, c workingSwarmCandidate) bool {
	if m == nil || m.store == nil || m.store.pool == nil || c.member.ChatID == nil {
		return false
	}
	chatID := strings.TrimSpace(*c.member.ChatID)
	if !crypto.IsUUID(chatID) {
		return false
	}
	var turnID, status string
	var finishedAt *time.Time
	err := m.store.pool.QueryRow(ctx,
		`SELECT id::text, COALESCE(status, ''), finished_at
		 FROM turn_commands
		 WHERE org_id = $1::uuid AND chat_id = $2::uuid
		   AND (
		     (request->'metadata'->>'task_id' = $3 AND (
		       COALESCE(request->'metadata'->>'swarm_member_id', '') = ''
		       OR request->'metadata'->>'swarm_member_id' = $4
		     ))
		     OR COALESCE(request->'metadata'->>'task_id', '') = ''
		   )
		 ORDER BY position DESC
		 LIMIT 1`,
		c.member.OrgID, chatID, c.member.TaskID, c.member.ID,
	).Scan(&turnID, &status, &finishedAt)
	if err != nil || finishedAt == nil {
		return false
	}
	// Require the turn to have finished at or after the member's stable
	// turn-claim boundary (last_activity_at, which is untouched by pending_wakeup
	// or chat_id updates) and allow a short 10s settle grace so an active
	// in-process goroutine wins first.
	claimBoundary := c.member.LastActivityAt
	if claimBoundary.IsZero() {
		claimBoundary = c.member.CreatedAt
	}
	now := m.now().UTC()
	if finishedAt.Before(claimBoundary) || now.Sub(*finishedAt) < 10*time.Second {
		return false
	}
	normalizedStatus := strings.ToLower(strings.TrimSpace(status))
	switch normalizedStatus {
	case "completed", "failed", "cancelled":
	default:
		return false
	}

	// Match task_swarm_dispatch.go: any non-completed terminal turn (failed or
	// cancelled) settles as SwarmStatusFailed (while CompleteSwarmMemberTurn
	// still preserves paused/done) so the settle_worker_assignment trigger
	// settles open delegations instead of leaving them stranded on an idle worker.
	targetStatus := SwarmStatusIdle
	if normalizedStatus != "completed" {
		targetStatus = SwarmStatusFailed
	}

	// Recover final-reply JSON assignment submissions for tool-less workers whose
	// turn finished durably before guild-server restarted.
	var resultParent string
	var rejection error
	if targetStatus == SwarmStatusIdle && c.member.DelegationID != "" && crypto.IsUUID(turnID) {
		if finalReply := m.loadTurnFinalAssistantText(ctx, chatID, turnID); finalReply != "" {
			var envelope struct {
				ID     string          `json:"assignment_id"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal([]byte(finalReply), &envelope) == nil && envelope.ID == c.member.DelegationID && envelope.Result != nil {
				var value any
				if rejection = json.Unmarshal(envelope.Result, &value); rejection == nil {
					resultParent, rejection = m.store.submitDelegation(ctx, c.member.OrgID, c.member.TaskID, c.member.ID, c.member.DelegationID, value, &c.member.TurnCount)
				}
			}
		}
	}

	updatedMember, hadPendingWakeup, pendingNote, pendingCallerUserID, pendingCallerIsAdmin, cerr := m.store.CompleteSwarmMemberTurnWithCaller(
		ctx, c.member.OrgID, c.member.TaskID, c.member.ID, targetStatus, chatID, c.member.TurnCount,
	)
	if cerr != nil {
		return false
	}

	m.logger.Info("swarm monitor: reconciled settled turn after restart",
		"task_id", c.member.TaskID,
		"member_id", c.member.ID,
		"handle", c.member.Handle,
		"turn_status", status,
		"member_status", updatedMember.Status,
		"pending_wakeup", hadPendingWakeup,
	)

	if resultParent != "" && rejection == nil && m.dispatcher != nil {
		go m.dispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
			OrgID:          c.member.OrgID,
			TaskID:         c.member.TaskID,
			MemberID:       resultParent,
			CallerUserID:   c.callerUserID,
			CallerIsAdmin:  true,
			TriggerSummary: "Read and acknowledge the submitted result for " + c.member.DelegationID + " using task_swarm_assignment.",
		})
		return true
	}
	if rejection != nil && updatedMember.Status == SwarmStatusIdle {
		hadPendingWakeup = true
		pendingNote = strings.TrimSpace(pendingNote + "\nAssignment submission rejected: " + rejection.Error())
	}

	if hadPendingWakeup && updatedMember.Status == SwarmStatusIdle && m.dispatcher != nil {
		note := strings.TrimSpace(pendingNote)
		if note == "" {
			note = "New swarm updates arrived while your previous turn was running. Review the latest Task Message Board messages and continue."
		}
		wakeupCallerUserID := c.callerUserID
		wakeupCallerIsAdmin := c.callerIsAdmin
		if crypto.IsUUID(pendingCallerUserID) {
			wakeupCallerUserID = pendingCallerUserID
			wakeupCallerIsAdmin = pendingCallerIsAdmin
		}
		go m.dispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
			OrgID:          c.member.OrgID,
			TaskID:         c.member.TaskID,
			MemberID:       c.member.ID,
			CallerUserID:   wakeupCallerUserID,
			CallerIsAdmin:  wakeupCallerIsAdmin,
			TriggerSummary: note,
			PostFinalText:  false,
		})
	} else if c.member.Role != SwarmRoleLead && c.member.DelegationID == "" && m.dispatcher != nil {
		var lead *TaskSwarmMember
		var lerr error
		if c.member.SupervisorID != "" {
			lead, lerr = m.store.LookupSwarmMemberByID(ctx, c.member.OrgID, c.member.TaskID, c.member.SupervisorID)
		} else {
			lead, lerr = m.store.LookupSwarmLead(ctx, c.member.OrgID, c.member.TaskID)
		}
		if lerr == nil && lead != nil && lead.ID != c.member.ID &&
			lead.Status != SwarmStatusPaused && lead.Status != SwarmStatusDone {
			trigger := fmt.Sprintf("Worker @%s completed its turn (%s). Review its findings on the Task Message Board and continue.", c.member.Handle, status)
			go m.dispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{
				OrgID:          c.member.OrgID,
				TaskID:         c.member.TaskID,
				MemberID:       lead.ID,
				CallerUserID:   c.callerUserID,
				CallerIsAdmin:  c.callerIsAdmin,
				TriggerSummary: trigger,
				PostFinalText:  false,
			})
		}
	}
	return true
}

// loadTurnFinalAssistantText reads the persisted final assistant reply text for
// turnID in chatID from thread_events (scoped via turn_commands's persisted
// restate_start_seq / restate_end_seq bounds) so restart reconciliation can
// recover JSON assignment submissions from tool-less workers.
func (m *SwarmMonitor) loadTurnFinalAssistantText(ctx context.Context, chatID, turnID string) string {
	if m == nil || m.store == nil || m.store.pool == nil || !crypto.IsUUID(chatID) || !crypto.IsUUID(turnID) {
		return ""
	}
	var startSeq, endSeq int64 = -1, -1
	_ = m.store.pool.QueryRow(ctx,
		`SELECT COALESCE((payload->>'restate_start_seq')::bigint, -1),
		        COALESCE((payload->>'restate_end_seq')::bigint, -1)
		 FROM turn_commands
		 WHERE id = $1::uuid AND chat_id = $2::uuid`,
		turnID, chatID,
	).Scan(&startSeq, &endSeq)

	var raw []byte
	err := m.store.pool.QueryRow(ctx,
		`SELECT payload
		 FROM thread_events
		 WHERE chat_id = $1::uuid
		   AND type = 'assistant_message'
		   AND (
		     payload->>'run_id' = $2::text
		     OR ($3::bigint >= 0 AND seq > $3::bigint AND ($4::bigint < 0 OR seq <= $4::bigint))
		   )
		 ORDER BY seq DESC
		 LIMIT 1`,
		chatID, turnID, startSeq, endSeq,
	).Scan(&raw)
	if err != nil || len(raw) == 0 {
		return ""
	}
	var payload struct {
		Text    string `json:"text"`
		Content string `json:"content"`
		Blocks  []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"blocks"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	if len(payload.Blocks) > 0 {
		var parts []string
		for _, b := range payload.Blocks {
			if (b.Type == "" || b.Type == "text") && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.TrimSpace(strings.Join(parts, "\n"))
		}
	}
	if s := strings.TrimSpace(payload.Text); s != "" {
		return s
	}
	return strings.TrimSpace(payload.Content)
}

// Run executes SweepOnce on a ticker until ctx is cancelled.
func (m *SwarmMonitor) Run(ctx context.Context) {
	if m == nil {
		return
	}
	interval := m.interval
	if interval <= 0 {
		interval = DefaultSwarmMonitorInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if reaped, err := m.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				m.logger.Warn("swarm monitor sweep failed", "err", err)
			} else if reaped > 0 {
				m.logger.Info("swarm monitor sweep reaped dead members", "reaped", reaped)
			}
		}
	}
}
