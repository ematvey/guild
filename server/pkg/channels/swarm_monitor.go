package channels

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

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
	member       TaskSwarmMember
	callerUserID string
	completedBy  string
}

// SweepOnce probes all task_swarm_members in status = 'working' whose updated_at
// is older than the startup grace window.
func (m *SwarmMonitor) SweepOnce(ctx context.Context) (reaped int, err error) {
	if m == nil || m.store == nil || m.store.pool == nil || m.probe == nil {
		return 0, nil
	}

	if err := m.recoverResults(ctx); err != nil {
		return 0, err
	}
	cutoff := m.now().UTC().Add(-m.graceWindow)
	rows, err := m.store.pool.Query(ctx,
		`SELECT `+taskSwarmMemberSelect+`, COALESCE(ct.created_by_user_id::text, ''),
         COALESCE((SELECT CASE WHEN r.status='succeeded' AND r.finished_at < $1 AND r.profile_id=m.profile_id
           AND r.user_id=c.user_id AND NOT c.generating THEN c.user_id::text END
           FROM agent_runs r JOIN chats c ON c.id=r.chat_id AND c.org_id=r.org_id AND c.deleted_at IS NULL
           WHERE r.chat_id=m.chat_id AND r.org_id=m.org_id AND r.created_at>=m.last_activity_at
             AND p.runtime_kind='guild' ORDER BY r.created_at DESC,r.id DESC LIMIT 1),'')
		 FROM task_swarm_members m
		 JOIN channel_tasks ct ON ct.id = m.task_id
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.status = 'working'
		   AND m.updated_at < $1
		   AND ct.deleted_at IS NULL
		   AND ct.swarm_paused = false
		 ORDER BY m.updated_at ASC`,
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
			&c.callerUserID, &c.completedBy,
		); err != nil {
			return 0, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, c := range candidates {
		// A server restart can lose the dispatcher waiting for a durable hosted
		// Turn. Only a successful run started after this claim can settle it.
		// CompleteSwarmMemberTurn checks the turn number under the Task lock.
		if c.completedBy != "" && m.dispatcher != nil {
			w := c.member
			updated, pending, note, err := m.store.CompleteSwarmMemberTurn(ctx, w.OrgID, w.TaskID, w.ID, SwarmStatusIdle, "", w.TurnCount)
			if err != nil {
				m.logger.Warn("hosted swarm completion recovery skipped", "member_id", w.ID, "err", err)
				continue
			}
			if pending && updated.Status == SwarmStatusIdle {
				go m.dispatcher.DispatchSwarmMember(ctx, SwarmDispatchEvent{OrgID: w.OrgID, TaskID: w.TaskID, MemberID: w.ID, CallerUserID: c.completedBy, TriggerSummary: note})
			}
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
						CallerIsAdmin:  true,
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
