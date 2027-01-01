package channels_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/machines"
)

type fakeTelemetryLookup struct {
	snaps map[string]*machines.MachineTelemetrySnapshot
}

func (f *fakeTelemetryLookup) GetMachineTelemetrySnapshot(_ context.Context, _, machineID string) (*machines.MachineTelemetrySnapshot, error) {
	if f == nil {
		return nil, nil
	}
	return f.snaps[machineID], nil
}

type recordingSwarmWakeDispatcher struct {
	mu     sync.Mutex
	events []channels.SwarmDispatchEvent
}

func (d *recordingSwarmWakeDispatcher) DispatchSwarmMember(_ context.Context, ev channels.SwarmDispatchEvent) {
	d.mu.Lock()
	d.events = append(d.events, ev)
	d.mu.Unlock()
}

func (d *recordingSwarmWakeDispatcher) WakeSwarmPeersForMessage(_ context.Context, _, _, _ string, _ bool, _ channels.TaskComment) {
}

func (d *recordingSwarmWakeDispatcher) snapshot() []channels.SwarmDispatchEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]channels.SwarmDispatchEvent, len(d.events))
	copy(out, d.events)
	return out
}

func TestSwarmMonitorProbeOutcomes(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Long-running kernel sweep",
		Description: "Verify Guild-controlled liveness probing.",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	lead, err := store.EnsureSwarmLead(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureSwarmLead: %v", err)
	}

	aliveWorker, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "quiet-alive",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Run 4-hour training job",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember aliveWorker: %v", err)
	}

	deadWorker, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "crashed-worker",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Compile kernel",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember deadWorker: %v", err)
	}

	unknownWorker, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "uncertain-worker",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Transient network blip",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember unknownWorker: %v", err)
	}

	// Transition all 3 workers into 'working' at current time.
	for _, id := range []string{aliveWorker.ID, deadWorker.ID, unknownWorker.ID} {
		if _, err := store.UpdateSwarmMemberState(ctx, orgID, task.ID, id, channels.SwarmStatusWorking, "", false); err != nil {
			t.Fatalf("UpdateSwarmMemberState(%s): %v", id, err)
		}
	}

	var probedHandles []string
	probe := channels.RunProbeFunc(func(_ context.Context, m channels.TaskSwarmMember) channels.RunProbeResult {
		probedHandles = append(probedHandles, m.Handle)
		switch m.Handle {
		case "quiet-alive":
			return channels.RunProbeResult{
				State:    channels.RunProbeStateAlive,
				Reason:   "runner probe confirmed active process",
				QuietFor: 4 * time.Hour,
			}
		case "crashed-worker":
			return channels.RunProbeResult{
				State:  channels.RunProbeStateDead,
				Reason: "runner probe confirmed process exited",
			}
		default:
			return channels.RunProbeResult{
				State:  channels.RunProbeStateUnknown,
				Reason: "transient telemetry unavailable",
			}
		}
	})

	wakeDisp := &recordingSwarmWakeDispatcher{}
	baseNow := time.Now().UTC()

	// Phase 1: Inside startup grace window (30s < 90s) -> NO worker is probed or prematurely failed.
	graceMon := channels.NewSwarmMonitor(store, probe, wakeDisp, nil).
		WithGraceWindow(90 * time.Second).
		WithClock(func() time.Time { return baseNow.Add(30 * time.Second) })

	reaped, err := graceMon.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce (grace window): %v", err)
	}
	if reaped != 0 || len(probedHandles) != 0 {
		t.Fatalf("expected 0 reaped and 0 probed inside grace window, got reaped=%d probed=%v", reaped, probedHandles)
	}
	if gotDead, _ := store.LookupSwarmMemberByID(ctx, orgID, task.ID, deadWorker.ID); gotDead == nil || gotDead.Status != channels.SwarmStatusWorking {
		t.Fatalf("expected crashed-worker inside startup grace window to stay working, got %+v", gotDead)
	}

	// Phase 2: Past startup grace window (4 hours later) -> alive stays working,
	// unknown stays working, dead is marked failed + audited + Swarm Lead woken.
	mon := channels.NewSwarmMonitor(store, probe, wakeDisp, nil).
		WithGraceWindow(90 * time.Second).
		WithClock(func() time.Time { return baseNow.Add(4 * time.Hour) })

	reaped, err = mon.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce (past grace window): %v", err)
	}
	if reaped != 1 {
		t.Fatalf("expected 1 reaped member, got %d (probed=%v)", reaped, probedHandles)
	}

	// 1. Long-running quiet worker with State: "alive" stays working (NEVER failed).
	gotAlive, err := store.LookupSwarmMemberByID(ctx, orgID, task.ID, aliveWorker.ID)
	if err != nil || gotAlive == nil {
		t.Fatalf("LookupSwarmMemberByID aliveWorker: %v", err)
	}
	if gotAlive.Status != channels.SwarmStatusWorking {
		t.Fatalf("expected quiet-alive worker to stay working, got %q", gotAlive.Status)
	}

	// 2. Unknown probe worker stays working (fail-safe).
	gotUnknown, err := store.LookupSwarmMemberByID(ctx, orgID, task.ID, unknownWorker.ID)
	if err != nil || gotUnknown == nil {
		t.Fatalf("LookupSwarmMemberByID unknownWorker: %v", err)
	}
	if gotUnknown.Status != channels.SwarmStatusWorking {
		t.Fatalf("expected uncertain-worker to stay working, got %q", gotUnknown.Status)
	}

	// 3. Crashed worker past grace window is marked failed + audit event recorded + Lead woken.
	gotDead, err := store.LookupSwarmMemberByID(ctx, orgID, task.ID, deadWorker.ID)
	if err != nil || gotDead == nil {
		t.Fatalf("LookupSwarmMemberByID deadWorker: %v", err)
	}
	if gotDead.Status != channels.SwarmStatusFailed {
		t.Fatalf("expected crashed-worker to be marked failed, got %q", gotDead.Status)
	}

	comments, err := store.ListTaskComments(ctx, orgID, aliceID, false, task.ID)
	if err != nil {
		t.Fatalf("ListTaskComments: %v", err)
	}
	var foundAudit bool
	for _, c := range comments {
		if c.Kind != "event" || c.Metadata == nil {
			continue
		}
		if c.Metadata["event_type"] == channels.TaskAuditEventTypeSwarmProbeFailed &&
			c.Metadata["handle"] == "crashed-worker" &&
			c.Metadata["reason"] == "runner probe confirmed process exited" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected swarm_member_probe_failed audit event in channel_task_comments, got %+v", comments)
	}

	// Wait briefly for the async Swarm Lead wakeup goroutine.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(wakeDisp.snapshot()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	wakes := wakeDisp.snapshot()
	if len(wakes) != 1 {
		t.Fatalf("expected 1 Swarm Lead wakeup, got %d", len(wakes))
	}
	if wakes[0].MemberID != lead.ID || !strings.Contains(wakes[0].TriggerSummary, "@crashed-worker") {
		t.Fatalf("unexpected Lead wakeup event: %+v", wakes[0])
	}
}

func TestMachineTelemetryRunProber(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	chatID := "11111111-1111-4111-8111-111111111111"
	member := channels.TaskSwarmMember{
		ID:        "22222222-2222-4222-8222-222222222222",
		OrgID:     "33333333-3333-4333-8333-333333333333",
		Handle:    "worker-1",
		Role:      channels.SwarmRoleWorker,
		Status:    channels.SwarmStatusWorking,
		ChatID:    &chatID,
		Harness:   "codex",
		MachineID: "mach-gpu-1",
		UpdatedAt: now.Add(-5 * time.Minute),
	}

	// Case 1: Online + ActiveRunDetails contains the run with Alive == true -> "alive".
	t.Run("online_and_alive", func(t *testing.T) {
		telUpdated := now.Add(-5 * time.Second)
		lookup := &fakeTelemetryLookup{
			snaps: map[string]*machines.MachineTelemetrySnapshot{
				"mach-gpu-1": {
					MachineID:          "mach-gpu-1",
					TelemetryUpdatedAt: &telUpdated,
					LastSeenAt:         telUpdated,
					Telemetry: machines.MachineTelemetry{
						ActiveRuns: 1,
						ActiveRunDetails: []machines.ActiveRunProbe{
							{
								RunID:       "stream-1",
								ChatID:      chatID,
								Harness:     "codex",
								PID:         4242,
								Alive:       true,
								StartedAt:   now.Add(-2 * time.Hour),
								LastEventAt: now.Add(-45 * time.Minute),
							},
						},
					},
				},
			},
		}
		prober := channels.NewMachineTelemetryRunProber(lookup, func(string) bool { return true }).
			WithClock(func() time.Time { return now })

		res := prober.ProbeRun(ctx, member)
		if res.State != channels.RunProbeStateAlive {
			t.Fatalf("expected alive, got %+v", res)
		}
		if res.QuietFor != 45*time.Minute {
			t.Fatalf("expected QuietFor=45m, got %v", res.QuietFor)
		}
	})

	// Case 2: Online + fresh telemetry reported after member.UpdatedAt + graceWindow,
	// and ActiveRunDetails does NOT contain the run -> "dead".
	t.Run("online_and_missing_run", func(t *testing.T) {
		telUpdated := now.Add(-10 * time.Second) // well after UpdatedAt (-5m) + 90s grace
		lookup := &fakeTelemetryLookup{
			snaps: map[string]*machines.MachineTelemetrySnapshot{
				"mach-gpu-1": {
					MachineID:          "mach-gpu-1",
					TelemetryUpdatedAt: &telUpdated,
					LastSeenAt:         telUpdated,
					Telemetry: machines.MachineTelemetry{
						ActiveRuns:       0,
						ActiveRunDetails: nil,
					},
				},
			},
		}
		prober := channels.NewMachineTelemetryRunProber(lookup, func(string) bool { return true }).
			WithGraceWindow(90 * time.Second).
			WithClock(func() time.Time { return now })

		res := prober.ProbeRun(ctx, member)
		if res.State != channels.RunProbeStateDead {
			t.Fatalf("expected dead, got %+v", res)
		}
		if res.Reason != "runner probe confirmed process exited" {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

	// Case 3: Offline for longer than offlineGraceWindow (3m) -> "dead".
	t.Run("offline_past_grace", func(t *testing.T) {
		lastSeen := now.Add(-5 * time.Minute)
		lookup := &fakeTelemetryLookup{
			snaps: map[string]*machines.MachineTelemetrySnapshot{
				"mach-gpu-1": {
					MachineID:          "mach-gpu-1",
					TelemetryUpdatedAt: &lastSeen,
					LastSeenAt:         lastSeen,
				},
			},
		}
		prober := channels.NewMachineTelemetryRunProber(lookup, func(string) bool { return false }).
			WithOfflineGraceWindow(3 * time.Minute).
			WithClock(func() time.Time { return now })

		res := prober.ProbeRun(ctx, member)
		if res.State != channels.RunProbeStateDead {
			t.Fatalf("expected dead, got %+v", res)
		}
		if res.Reason != "target machine offline past grace window" {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

	// Case 4: Offline within offlineGraceWindow (3m) -> "unknown" (fail-safe).
	t.Run("offline_within_grace", func(t *testing.T) {
		lastSeen := now.Add(-1 * time.Minute)
		lookup := &fakeTelemetryLookup{
			snaps: map[string]*machines.MachineTelemetrySnapshot{
				"mach-gpu-1": {
					MachineID:          "mach-gpu-1",
					TelemetryUpdatedAt: &lastSeen,
					LastSeenAt:         lastSeen,
				},
			},
		}
		prober := channels.NewMachineTelemetryRunProber(lookup, func(string) bool { return false }).
			WithOfflineGraceWindow(3 * time.Minute).
			WithClock(func() time.Time { return now })

		res := prober.ProbeRun(ctx, member)
		if res.State != channels.RunProbeStateUnknown {
			t.Fatalf("expected unknown, got %+v", res)
		}
	})
}

func TestRecoverCompletedHostedTurnWithPendingDM(t *testing.T) {
	s, org, user, profile, _, _, exec := setupSwarmsFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	board, err := s.CreateBoard(ctx, org, user, channels.CreateBoardInput{BoardKey: "DM", Name: "Discussion", MemberProfileIDs: []string{profile}})
	check(err)
	task, err := s.CreateTask(ctx, org, user, true, "", channels.CreateTaskInput{BoardID: &board.ID, Title: "Review", Status: "in_progress"})
	check(err)
	chat := crypto.UUIDv7()
	exec("INSERT INTO chats(id,org_id,user_id,title,internal) VALUES ($1,$2,$3,'Discussion',true)", chat, org, user)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, chat)
	check(err)
	claimed, ok, err := s.ClaimSwarmMemberForTurnWithCaller(ctx, org, task.ID, lead.ID, user, false)
	check(err)
	if !ok {
		t.Fatal("lead claim failed")
	}
	_, err = s.MarkSwarmMemberPendingWakeup(ctx, org, task.ID, lead.ID, "peer update")
	check(err)
	disp := &recordingSwarmWakeDispatcher{}
	mon := channels.NewSwarmMonitor(s, channels.RunProbeFunc(nil), disp, nil).WithGraceWindow(0)
	run := crypto.UUIDv7()
	exec("INSERT INTO agent_runs(id,org_id,chat_id,user_id,profile_id,trigger,status) VALUES ($1,$2,$3,$4,$5,'manual','running')", run, org, chat, user, profile)
	exec(`INSERT INTO turn_commands(id,org_id,user_id,chat_id,request,payload,status)
 VALUES ($1,$2,$3,$4,jsonb_build_object('metadata',jsonb_build_object('task_id',$5::text,'swarm_member_id',$6::text,'swarm_turn_count',$7::int)), '{}','running')`, run, org, user, chat, task.ID, lead.ID, claimed.TurnCount)
	_, err = mon.SweepOnce(ctx)
	check(err)
	state, err := s.GetTaskSwarmInternal(ctx, org, task.ID)
	check(err)
	if len(state.Members) != 1 || state.Members[0].Status != "working" || !state.Members[0].PendingWakeup {
		t.Fatal("active turn or pending message lost")
	}
	exec("UPDATE agent_runs SET status='succeeded',finished_at=now() WHERE id=$1", run)
	exec("UPDATE turn_commands SET status='completed',finished_at=now() WHERE id=$1", run)
	mon.WithClock(func() time.Time { return time.Now().Add(time.Minute) })
	_, err = mon.SweepOnce(ctx)
	check(err)
	_, err = mon.SweepOnce(ctx)
	check(err)
	for i := 0; i < 100 && len(disp.snapshot()) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if got := disp.snapshot(); len(got) != 1 || got[0].CallerUserID != user || got[0].MemberID != lead.ID || got[0].TriggerSummary != "peer update" || got[0].PostFinalText {
		t.Fatalf("wakeups: %+v", got)
	}
}
