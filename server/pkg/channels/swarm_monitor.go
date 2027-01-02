package channels

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
)

const (
	// RunProbeStateAlive indicates the underlying process/run is confirmed alive.
	// Guild NEVER kills or fails a peer in this state, even if silent for hours.
	RunProbeStateAlive = "alive"
	// RunProbeStateDead indicates the underlying process/run is confirmed dead or
	// its host machine has been offline past the offline grace window.
	RunProbeStateDead = "dead"
	// RunProbeStateUnknown indicates transient uncertainty; Guild fails safe and
	// leaves the peer untouched.
	RunProbeStateUnknown = "unknown"

	TaskAuditEventTypeSwarmProbeFailed = "swarm_member_probe_failed"

	DefaultSwarmMonitorInterval      = 30 * time.Second
	DefaultSwarmStartupGraceWindow   = 90 * time.Second
	DefaultMachineOfflineGraceWindow = 3 * time.Minute
	DefaultPingPongAdvisoryThreshold = 8
)

// RunProbeResult is the outcome of a Guild-controlled liveness probe for one
// working SwarmPeer.
type RunProbeResult struct {
	State    string // "alive" | "dead" | "unknown"
	Reason   string
	QuietFor time.Duration
}

// RunProbeSource checks whether a working SwarmPeer's underlying execution is
// still alive.
type RunProbeSource interface {
	ProbeRun(ctx context.Context, peer SwarmPeer, orgID string) RunProbeResult
}

// RunProbeFunc adapts a plain function to RunProbeSource.
type RunProbeFunc func(ctx context.Context, peer SwarmPeer, orgID string) RunProbeResult

func (f RunProbeFunc) ProbeRun(ctx context.Context, peer SwarmPeer, orgID string) RunProbeResult {
	if f == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "no probe configured"}
	}
	return f(ctx, peer, orgID)
}

// MachineTelemetryLookup is the minimal subset of machines.Store required by
// MachineTelemetryRunProber.
type MachineTelemetryLookup interface {
	GetMachineTelemetrySnapshot(ctx context.Context, orgID, machineID string) (*machines.MachineTelemetrySnapshot, error)
}

// HostedTurnLookup checks live turn_commands state for hosted swarm peers
// (where peer.Harness == "").
type HostedTurnLookup interface {
	ProbeHostedTurn(ctx context.Context, orgID string, peer SwarmPeer, now time.Time, graceWindow time.Duration) RunProbeResult
}

// ProbeHostedTurn inspects turn_commands for a working hosted swarm peer to
// determine whether its turn is actively running, settled, or missing.
func (s *Store) ProbeHostedTurn(ctx context.Context, orgID string, peer SwarmPeer, now time.Time, graceWindow time.Duration) RunProbeResult {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(peer.InstanceID) {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "hosted turn lookup unavailable"}
	}
	var chatID string
	if peer.ChatID != nil && crypto.IsUUID(*peer.ChatID) {
		chatID = *peer.ChatID
	}
	var status string
	var finishedAt *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(status, ''), finished_at
		FROM turn_commands
		WHERE org_id = $1::uuid
		  AND (
		    (
		      request->'metadata'->>'swarm_instance_id' = $2::text
		      AND request->'metadata'->>'swarm_peer_id' = $3::text
		      AND request->'metadata'->>'swarm_turn_count' = $4::text
		    )
		    OR ($5 <> '' AND chat_id = $5::uuid AND (
		      request->'metadata'->>'swarm_instance_id' = $2::text
		      OR COALESCE(request->'metadata'->>'swarm_instance_id', '') = ''
		    ))
		  )
		ORDER BY position DESC
		LIMIT 1`,
		orgID, peer.InstanceID, peer.ID, fmt.Sprintf("%d", peer.TurnCount), chatID,
	).Scan(&status, &finishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		if now.Sub(peerRecencyTime(peer)) >= graceWindow {
			return RunProbeResult{State: RunProbeStateDead, Reason: "hosted turn missing from runtime"}
		}
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "awaiting hosted turn admission"}
	}
	if err != nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "hosted turn query unavailable"}
	}
	if finishedAt == nil {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "pending", "submitted", "running":
			return RunProbeResult{State: RunProbeStateAlive, Reason: "hosted turn active in runtime"}
		}
	}
	return RunProbeResult{State: RunProbeStateUnknown, Reason: "hosted turn settled; awaiting reconciliation"}
}

// MachineTelemetryRunProber checks Team Machine telemetry (for external-harness
// peers) and hosted turn_commands state (for hosted peers) to determine whether
// a working swarm peer's execution is still alive.
type MachineTelemetryRunProber struct {
	lookup             MachineTelemetryLookup
	hosted             HostedTurnLookup
	isOnline           func(machineID string) bool
	graceWindow        time.Duration
	offlineGraceWindow time.Duration
	now                func() time.Time
}

func NewMachineTelemetryRunProber(lookup MachineTelemetryLookup, isOnline func(machineID string) bool) *MachineTelemetryRunProber {
	return &MachineTelemetryRunProber{
		lookup:             lookup,
		isOnline:           isOnline,
		graceWindow:        DefaultSwarmStartupGraceWindow,
		offlineGraceWindow: DefaultMachineOfflineGraceWindow,
		now:                time.Now,
	}
}

func (p *MachineTelemetryRunProber) WithHostedTurnLookup(h HostedTurnLookup) *MachineTelemetryRunProber {
	p.hosted = h
	return p
}

func (p *MachineTelemetryRunProber) WithGraceWindow(d time.Duration) *MachineTelemetryRunProber {
	if d > 0 {
		p.graceWindow = d
	}
	return p
}

func (p *MachineTelemetryRunProber) WithOfflineGraceWindow(d time.Duration) *MachineTelemetryRunProber {
	if d > 0 {
		p.offlineGraceWindow = d
	}
	return p
}

func (p *MachineTelemetryRunProber) WithClock(fn func() time.Time) *MachineTelemetryRunProber {
	if fn != nil {
		p.now = fn
	}
	return p
}

func (p *MachineTelemetryRunProber) ProbeRun(ctx context.Context, peer SwarmPeer, orgID string) RunProbeResult {
	if p == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "telemetry lookup unavailable"}
	}
	if strings.TrimSpace(peer.Harness) == "" {
		if p.hosted != nil {
			return p.hosted.ProbeHostedTurn(ctx, orgID, peer, p.now().UTC(), p.graceWindow)
		}
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "hosted runtime"}
	}
	if p.lookup == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "telemetry lookup unavailable"}
	}
	machineID := strings.TrimSpace(peer.MachineID)
	if machineID == "" {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "no assigned machine"}
	}
	snap, err := p.lookup.GetMachineTelemetrySnapshot(ctx, orgID, machineID)
	if err != nil || snap == nil {
		return RunProbeResult{State: RunProbeStateUnknown, Reason: "machine telemetry unavailable"}
	}

	now := p.now().UTC()
	online := p.isOnline != nil && p.isOnline(machineID)

	if online {
		if probe, ok := findMatchingRunProbe(snap.Telemetry.ActiveRunDetails, peer); ok {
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
		if !telemetryAt.IsZero() && telemetryAt.After(peer.UpdatedAt.Add(p.graceWindow)) {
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

func findMatchingRunProbe(probes []machines.ActiveRunProbe, peer SwarmPeer) (machines.ActiveRunProbe, bool) {
	chatID := ""
	if peer.ChatID != nil {
		chatID = strings.TrimSpace(*peer.ChatID)
	}
	for _, pr := range probes {
		if chatID != "" && (pr.ChatID == chatID || pr.RunID == chatID) {
			return pr, true
		}
		if pr.RunID != "" && pr.RunID == peer.ID {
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

// SwarmMonitor periodically reconciles working SwarmPeers across both direct
// and task-assigned SwarmInstances after restarts and probes external-harness
// liveness without imposing wall-clock deadlines.
type SwarmMonitor struct {
	store             *Store
	probe             RunProbeSource
	dispatcher        SwarmDispatcher
	logger            *slog.Logger
	interval          time.Duration
	graceWindow       time.Duration
	pingPongThreshold int
	now               func() time.Time
}

func NewSwarmMonitor(store *Store, probe RunProbeSource, dispatcher SwarmDispatcher, logger *slog.Logger) *SwarmMonitor {
	if logger == nil {
		logger = slog.Default()
	}
	return &SwarmMonitor{
		store:             store,
		probe:             probe,
		dispatcher:        dispatcher,
		logger:            logger,
		interval:          DefaultSwarmMonitorInterval,
		graceWindow:       DefaultSwarmStartupGraceWindow,
		pingPongThreshold: DefaultPingPongAdvisoryThreshold,
		now:               time.Now,
	}
}

func (m *SwarmMonitor) WithPingPongThreshold(n int) *SwarmMonitor {
	if n >= 4 {
		m.pingPongThreshold = n
	}
	return m
}

func (m *SwarmMonitor) WithInterval(d time.Duration) *SwarmMonitor {
	if d > 0 {
		m.interval = d
	}
	return m
}

func (m *SwarmMonitor) WithGraceWindow(d time.Duration) *SwarmMonitor {
	if d >= 0 {
		m.graceWindow = d
	}
	return m
}

func (m *SwarmMonitor) WithClock(fn func() time.Time) *SwarmMonitor {
	if fn != nil {
		m.now = fn
	}
	return m
}

type workingPeerCandidate struct {
	peer             SwarmPeer
	orgID            string
	taskID           string
	assigned         bool
	callerUserID     string
	callerIsAdmin    bool
	admissionPending bool
}

// SweepOnce probes all working swarm_peers older than the startup grace window.
func (m *SwarmMonitor) SweepOnce(ctx context.Context) (reaped int, err error) {
	if m == nil || m.store == nil || m.store.pool == nil || m.probe == nil {
		return 0, nil
	}

	cutoff := m.now().UTC().Add(-m.graceWindow)
	rows, err := m.store.pool.Query(ctx, `
		SELECT `+swarmPeerSelectCols+`,
		       i.org_id::text,
		       COALESCE(i.task_id::text, ''),
		       i.assigned,
		       COALESCE(p.active_caller_user_id::text, ''),
		       COALESCE(p.active_caller_is_admin, false),
		       COALESCE(p.admission_pending, false)
		FROM swarm_peers p
		JOIN swarm_instances i ON i.id = p.instance_id
		LEFT JOIN profiles pr ON pr.id = p.profile_id
		WHERE p.status = 'working'
		  AND NOT i.paused AND i.ended_at IS NULL
		  AND COALESCE(p.last_activity_at, p.updated_at) < $1
		ORDER BY COALESCE(p.last_activity_at, p.updated_at) ASC`,
		cutoff,
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var candidates []workingPeerCandidate
	for rows.Next() {
		var c workingPeerCandidate
		var mcpRaw []byte
		if err := rows.Scan(
			&c.peer.ID, &c.peer.InstanceID, &c.peer.Handle, &c.peer.ProfileID,
			&c.peer.ProfileSlug, &c.peer.ProfileLabel,
			&c.peer.RoleSummary, &c.peer.SystemPrompt, &c.peer.MachinePool, &c.peer.HarnessID, &mcpRaw,
			&c.peer.Working, &c.peer.Status,
			&c.peer.ChatID, &c.peer.Brief, &c.peer.ModelOverride, &c.peer.ModelRoute,
			&c.peer.RuntimeKind, &c.peer.Harness, &c.peer.MachineID, &c.peer.TurnCount,
			&c.peer.TurnStartedAt, &c.peer.LastActivityAt, &c.peer.StatusReason,
			&c.peer.CurrentFocus, &c.peer.CreatedAt, &c.peer.UpdatedAt,
			&c.orgID, &c.taskID, &c.assigned, &c.callerUserID, &c.callerIsAdmin, &c.admissionPending,
		); err != nil {
			return 0, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, c := range candidates {
		if c.admissionPending && m.reconcileUnadmittedClaim(ctx, c) {
			reaped++
			continue
		}
		if m.reconcileTerminalTurn(ctx, c) {
			reaped++
			continue
		}

		res := m.probe.ProbeRun(ctx, c.peer, c.orgID)
		switch res.State {
		case RunProbeStateAlive:
			continue

		case RunProbeStateDead:
			reason := strings.TrimSpace(res.Reason)
			if reason == "" {
				reason = "liveness probe reported dead"
			}
			updated, uerr := m.store.MarkSwarmPeerFailedIfWorking(ctx, c.orgID, c.peer.InstanceID, c.peer.ID, c.peer.TurnCount, reason)
			if uerr != nil {
				m.logger.Warn("swarm monitor: mark peer failed error", "instance_id", c.peer.InstanceID, "handle", c.peer.Handle, "err", uerr)
				continue
			}
			if !updated {
				continue
			}
			reaped++
			if c.assigned && crypto.IsUUID(c.taskID) {
				body := fmt.Sprintf("marked @%s as failed (%s)", c.peer.Handle, reason)
				m.store.RecordTaskEventWithMetadata(ctx, c.orgID, c.taskID, nil, &c.peer.ProfileID, c.peer.Handle, body, map[string]any{
					"event_type": TaskAuditEventTypeSwarmProbeFailed,
					"handle":     c.peer.Handle,
					"peer_id":    c.peer.ID,
					"reason":     reason,
				})
			}
			m.logger.Info("swarm monitor: reaped dead swarm peer",
				"instance_id", c.peer.InstanceID,
				"peer_id", c.peer.ID,
				"handle", c.peer.Handle,
				"reason", reason,
			)

		default:
			continue
		}
	}
	m.checkPingPongAdvisories(ctx)
	return reaped, nil
}

// checkPingPongAdvisories inspects active swarms for unproductive two-peer
// ping-pong loops (N consecutive alternating agent posts with no human input
// and no shared memory commit) and posts a single non-destructive advisory
// message without ever killing or capping runs.
func (m *SwarmMonitor) checkPingPongAdvisories(ctx context.Context) {
	threshold := m.pingPongThreshold
	if threshold < 4 || m.store == nil || m.store.pool == nil {
		return
	}
	rows, err := m.store.pool.Query(ctx, `
		SELECT id::text, org_id::text
		FROM swarm_instances
		WHERE ended_at IS NULL AND NOT paused`)
	if err != nil {
		return
	}
	type activeInst struct{ id, orgID string }
	var active []activeInst
	for rows.Next() {
		var a activeInst
		if sErr := rows.Scan(&a.id, &a.orgID); sErr == nil {
			active = append(active, a)
		}
	}
	rows.Close()

	for _, inst := range active {
		var posted *SwarmPost
		err := db.WithTx(ctx, m.store.pool, func(tx pgx.Tx) error {
			// Serialize streak detection and advisory insertion across server replicas.
			if _, lErr := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('swarm_ping_pong:' || $1))`, inst.id); lErr != nil {
				return lErr
			}
			var stillActive bool
			if aErr := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM swarm_instances WHERE id = $1 AND ended_at IS NULL AND NOT paused)`, inst.id).Scan(&stillActive); aErr != nil || !stillActive {
				return aErr
			}
			postRows, qErr := tx.Query(ctx, `
				SELECT sender_handle, created_at
				FROM swarm_posts
				WHERE instance_id = $1 AND topic = '' AND recipient_handle = ''
				ORDER BY id DESC
				LIMIT $2`,
				inst.id, threshold,
			)
			if qErr != nil {
				return qErr
			}
			type streakPost struct {
				sender    string
				createdAt time.Time
			}
			var recent []streakPost
			for postRows.Next() {
				var sp streakPost
				if sErr := postRows.Scan(&sp.sender, &sp.createdAt); sErr == nil {
					recent = append(recent, sp)
				}
			}
			postRows.Close()
			if len(recent) < threshold {
				return nil
			}
			h0, h1 := strings.TrimSpace(recent[0].sender), strings.TrimSpace(recent[1].sender)
			if h0 == "" || h1 == "" || strings.EqualFold(h0, h1) {
				return nil
			}
			for i, sp := range recent {
				want := h0
				if i%2 == 1 {
					want = h1
				}
				if !strings.EqualFold(strings.TrimSpace(sp.sender), want) {
					return nil
				}
			}
			streakStart := recent[len(recent)-1].createdAt
			var hasFileProgress bool
			if fErr := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM swarm_files
					WHERE instance_id = $1 AND updated_at > $2
				)`,
				inst.id, streakStart,
			).Scan(&hasFileProgress); fErr != nil || hasFileProgress {
				return fErr
			}

			handles := []string{h0, h1}
			sort.Strings(handles)
			body := fmt.Sprintf("[Swarm advisory] @%s and @%s have exchanged %d consecutive messages without a shared memory update or human input. Converge on a decision, publish concrete results to swarm_memory, or ask the human if blocked.", handles[0], handles[1], threshold)
			var p SwarmPost
			if insErr := tx.QueryRow(ctx, `
				INSERT INTO swarm_posts(instance_id, author, sender_handle, addressed_handles, human_reply, body)
				VALUES($1, 'Swarm monitor', '', $2, false, $3)
				RETURNING id, author, sender_handle, addressed_handles, human_reply, body, created_at`,
				inst.id, handles, body,
			).Scan(&p.ID, &p.Author, &p.SenderHandle, &p.AddressedHandles, &p.HumanReply, &p.Body, &p.CreatedAt); insErr != nil {
				return insErr
			}
			posted = &p
			return notifySwarmInstanceChanged(ctx, tx, inst.orgID, inst.id)
		})
		if err == nil && posted != nil && m.dispatcher != nil {
			m.dispatcher.DeliverLivePeerPost(ctx, inst.orgID, inst.id, *posted)
		}
	}
}

func (m *SwarmMonitor) reconcileUnadmittedClaim(ctx context.Context, c workingPeerCandidate) bool {
	if !c.admissionPending {
		return false
	}
	var admitted bool
	_ = m.store.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM turn_commands
			WHERE org_id = $1::uuid
			  AND request->'metadata'->>'swarm_instance_id' = $2::text
			  AND request->'metadata'->>'swarm_peer_id' = $3::text
			  AND request->'metadata'->>'swarm_turn_count' = $4::text
		)`,
		c.orgID, c.peer.InstanceID, c.peer.ID, fmt.Sprintf("%d", c.peer.TurnCount),
	).Scan(&admitted)
	if admitted {
		_, _ = m.store.pool.Exec(ctx, `UPDATE swarm_peers SET admission_pending = FALSE WHERE id = $1::uuid`, c.peer.ID)
		return false
	}

	tag, err := m.store.pool.Exec(ctx, `
		UPDATE swarm_peers
		SET status = 'idle',
		    running = false,
		    turn_started_at = NULL,
		    admission_pending = false,
		    pending_by = COALESCE(pending_by, NULLIF($3,'')::uuid),
		    pending_is_admin = CASE WHEN pending_by IS NULL THEN $4 ELSE pending_is_admin END,
		    updated_at = now()
		WHERE id = $1::uuid AND status = 'working' AND turn_count = $2`,
		c.peer.ID, c.peer.TurnCount, c.callerUserID, c.callerIsAdmin,
	)
	if err != nil || tag.RowsAffected() != 1 {
		return false
	}
	_ = notifySwarmInstanceChanged(ctx, m.store.pool, c.orgID, c.peer.InstanceID)
	if m.dispatcher != nil {
		go m.dispatcher.RunPendingPeers(c.orgID, c.peer.InstanceID)
	}
	return true
}

func (m *SwarmMonitor) reconcileTerminalTurn(ctx context.Context, c workingPeerCandidate) bool {
	if c.peer.ChatID == nil || !crypto.IsUUID(*c.peer.ChatID) {
		return false
	}
	chatID := strings.TrimSpace(*c.peer.ChatID)
	var status string
	var finishedAt *time.Time
	err := m.store.pool.QueryRow(ctx, `
		SELECT COALESCE(status, ''), finished_at
		FROM turn_commands
		WHERE org_id = $1::uuid AND chat_id = $2::uuid
		  AND (
		    request->'metadata'->>'swarm_instance_id' = $3::text
		    OR COALESCE(request->'metadata'->>'swarm_instance_id', '') = ''
		  )
		ORDER BY position DESC
		LIMIT 1`,
		c.orgID, chatID, c.peer.InstanceID,
	).Scan(&status, &finishedAt)
	if err != nil || finishedAt == nil {
		return false
	}
	claimBoundary := peerRecencyTime(c.peer)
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

	nextStatus := SwarmStatusIdle
	lastFailed := false
	statusReason := ""
	if normalizedStatus != "completed" {
		nextStatus = SwarmStatusFailed
		lastFailed = true
		statusReason = "Turn did not complete"
	}

	tag, uerr := m.store.pool.Exec(ctx, `
		UPDATE swarm_peers
		SET status = $3,
		    running = false,
		    last_failed = $4,
		    status_reason = $5,
		    turn_started_at = NULL,
		    admission_pending = false,
		    last_activity_at = now(),
		    updated_at = now()
		WHERE id = $1::uuid AND status = 'working' AND turn_count = $2`,
		c.peer.ID, c.peer.TurnCount, nextStatus, lastFailed, statusReason,
	)
	if uerr != nil || tag.RowsAffected() != 1 {
		return false
	}
	_ = notifySwarmInstanceChanged(ctx, m.store.pool, c.orgID, c.peer.InstanceID)
	if nextStatus == SwarmStatusIdle && m.dispatcher != nil {
		go m.dispatcher.RunPendingPeers(c.orgID, c.peer.InstanceID)
	}
	return true
}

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
				m.logger.Info("swarm monitor sweep reconciled peers", "reaped", reaped)
			}
		}
	}
}
