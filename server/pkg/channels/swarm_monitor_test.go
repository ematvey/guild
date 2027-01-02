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
	mu      sync.Mutex
	woken   []string
	posts   []channels.SwarmPost
}

func (d *recordingSwarmWakeDispatcher) RunPendingPeers(_, instanceID string) {
	d.mu.Lock()
	d.woken = append(d.woken, instanceID)
	d.mu.Unlock()
}

func (d *recordingSwarmWakeDispatcher) DeliverLivePeerPost(_ context.Context, _, _ string, post channels.SwarmPost) {
	d.mu.Lock()
	d.posts = append(d.posts, post)
	d.mu.Unlock()
}

func (d *recordingSwarmWakeDispatcher) wokenCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.woken)
}

func TestSwarmMonitorProbeOutcomes(t *testing.T) {
	store, orgID, aliceID, profileID, _, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	ch, err := store.Create(ctx, orgID, aliceID, "monitor-room", "", nil)
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}
	channelID := ch.ID

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Long-running kernel sweep",
		Description: "Verify Guild-controlled liveness probing.",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	instID, err := store.EnsureTaskSwarmInstance(ctx, orgID, task.ID, nil)
	if err != nil {
		t.Fatalf("EnsureTaskSwarmInstance: %v", err)
	}

	lead, err := store.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
		ProfileID: profileID,
		Handle:    "lead-1",
	})
	if err != nil {
		t.Fatalf("AddSwarmPeer lead: %v", err)
	}

	aliveWorker, err := store.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
		ProfileID: profileID,
		Handle:    "quiet-alive",
		Brief:     "Run 4-hour training job",
	})
	if err != nil {
		t.Fatalf("AddSwarmPeer aliveWorker: %v", err)
	}

	deadWorker, err := store.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
		ProfileID: profileID,
		Handle:    "crashed-worker",
		Brief:     "Compile kernel",
	})
	if err != nil {
		t.Fatalf("AddSwarmPeer deadWorker: %v", err)
	}

	unknownWorker, err := store.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
		ProfileID: profileID,
		Handle:    "uncertain-worker",
		Brief:     "Transient network blip",
	})
	if err != nil {
		t.Fatalf("AddSwarmPeer unknownWorker: %v", err)
	}

	// Transition all 3 workers into 'working' at current time.
	for _, id := range []string{aliveWorker.ID, deadWorker.ID, unknownWorker.ID} {
		execSQL(`
			UPDATE swarm_peers
			SET status = 'working', running = true, turn_started_at = now(), updated_at = now()
			WHERE id = $1`, id)
	}

	var probedHandles []string
	probe := channels.RunProbeFunc(func(_ context.Context, p channels.SwarmPeer, _ string) channels.RunProbeResult {
		probedHandles = append(probedHandles, p.Handle)
		switch p.Handle {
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

	lookupPeer := func(peerID string) *channels.SwarmPeer {
		t.Helper()
		inst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err != nil {
			t.Fatalf("GetSwarmInstance: %v", err)
		}
		for i := range inst.Peers {
			if inst.Peers[i].ID == peerID {
				return &inst.Peers[i]
			}
		}
		return nil
	}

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
	if gotDead := lookupPeer(deadWorker.ID); gotDead == nil || gotDead.Status != channels.SwarmStatusWorking {
		t.Fatalf("expected crashed-worker inside startup grace window to stay working, got %+v", gotDead)
	}

	// Phase 2: Past startup grace window (4 hours later) -> alive stays working,
	// unknown stays working, dead is marked failed + audited.
	mon := channels.NewSwarmMonitor(store, probe, wakeDisp, nil).
		WithGraceWindow(90 * time.Second).
		WithClock(func() time.Time { return baseNow.Add(4 * time.Hour) })

	reaped, err = mon.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce (past grace window): %v", err)
	}
	if reaped != 1 {
		t.Fatalf("expected 1 reaped peer, got %d (probed=%v)", reaped, probedHandles)
	}

	if gotAlive := lookupPeer(aliveWorker.ID); gotAlive == nil || gotAlive.Status != channels.SwarmStatusWorking {
		t.Fatalf("expected quiet-alive worker to stay working, got %+v", gotAlive)
	}
	if gotUnknown := lookupPeer(unknownWorker.ID); gotUnknown == nil || gotUnknown.Status != channels.SwarmStatusWorking {
		t.Fatalf("expected uncertain-worker to stay working, got %+v", gotUnknown)
	}
	if gotDead := lookupPeer(deadWorker.ID); gotDead == nil || gotDead.Status != channels.SwarmStatusFailed {
		t.Fatalf("expected crashed-worker to be marked failed, got %+v", gotDead)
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

	if wakeDisp.wokenCount() != 0 {
		t.Fatalf("unrelated participant %s received unexpected wakeup", lead.ID)
	}
}

func TestMachineTelemetryRunProber(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	chatID := "11111111-1111-4111-8111-111111111111"
	orgID := "33333333-3333-4333-8333-333333333333"
	peer := channels.SwarmPeer{
		ID:        "22222222-2222-4222-8222-222222222222",
		Handle:    "worker-1",
		Status:    channels.SwarmStatusWorking,
		ChatID:    &chatID,
		Harness:   "codex",
		MachineID: "mach-gpu-1",
		UpdatedAt: now.Add(-5 * time.Minute),
	}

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

		res := prober.ProbeRun(ctx, peer, orgID)
		if res.State != channels.RunProbeStateAlive {
			t.Fatalf("expected alive, got %+v", res)
		}
		if res.QuietFor != 45*time.Minute {
			t.Fatalf("expected QuietFor=45m, got %v", res.QuietFor)
		}
	})

	t.Run("online_and_missing_run", func(t *testing.T) {
		telUpdated := now.Add(-10 * time.Second)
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

		res := prober.ProbeRun(ctx, peer, orgID)
		if res.State != channels.RunProbeStateDead {
			t.Fatalf("expected dead, got %+v", res)
		}
		if res.Reason != "runner probe confirmed process exited" {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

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

		res := prober.ProbeRun(ctx, peer, orgID)
		if res.State != channels.RunProbeStateDead {
			t.Fatalf("expected dead, got %+v", res)
		}
		if res.Reason != "target machine offline past grace window" {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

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

		res := prober.ProbeRun(ctx, peer, orgID)
		if res.State != channels.RunProbeStateUnknown {
			t.Fatalf("expected unknown, got %+v", res)
		}
	})
}

func TestRecoverCompletedHostedTurnWithPendingWakeup(t *testing.T) {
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
	instID, err := s.EnsureTaskSwarmInstance(ctx, org, task.ID, nil)
	check(err)
	chat := crypto.UUIDv7()
	exec("INSERT INTO chats(id,org_id,user_id,title,internal) VALUES ($1,$2,$3,'Discussion',true)", chat, org, user)
	peer, err := s.AddSwarmPeer(ctx, org, instID, channels.AddSwarmPeerInput{ProfileID: profile, Handle: "lead-1"})
	check(err)
	exec(`
		UPDATE swarm_peers
		SET status = 'working',
		    running = true,
		    chat_id = $2,
		    turn_count = 1,
		    turn_started_at = now(),
		    pending_by = $3,
		    pending_note = 'peer update',
		    active_caller_user_id = $3,
		    updated_at = now()
		WHERE id = $1`, peer.ID, chat, user)

	disp := &recordingSwarmWakeDispatcher{}
	mon := channels.NewSwarmMonitor(s, channels.RunProbeFunc(nil), disp, nil).WithGraceWindow(0)
	run := crypto.UUIDv7()
	exec("INSERT INTO agent_runs(id,org_id,chat_id,user_id,profile_id,trigger,status) VALUES ($1,$2,$3,$4,$5,'manual','running')", run, org, chat, user, profile)
	exec(`INSERT INTO turn_commands(id,org_id,user_id,chat_id,request,payload,status)
 VALUES ($1,$2,$3,$4,jsonb_build_object('metadata',jsonb_build_object('swarm_instance_id',$5::text,'swarm_peer_id',$6::text,'swarm_turn_count',1)), '{}','running')`, run, org, user, chat, instID, peer.ID)

	_, err = mon.SweepOnce(ctx)
	check(err)
	inst, err := s.GetSwarmInstance(ctx, org, user, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	check(err)
	if len(inst.Peers) != 1 || inst.Peers[0].Status != channels.SwarmStatusWorking {
		t.Fatalf("active turn lost: %+v", inst.Peers)
	}

	exec("UPDATE agent_runs SET status='succeeded',finished_at=now() WHERE id=$1", run)
	exec("UPDATE turn_commands SET status='completed',finished_at=now() WHERE id=$1", run)
	mon.WithClock(func() time.Time { return time.Now().Add(time.Minute) })
	_, err = mon.SweepOnce(ctx)
	check(err)
	for i := 0; i < 100 && disp.wokenCount() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if disp.wokenCount() != 1 {
		t.Fatalf("expected 1 wakeup dispatch after terminal turn reconciliation, got %d", disp.wokenCount())
	}
}

func TestHostedTurnProbingAndPingPongAdvisory(t *testing.T) {
	s, org, user, profile, _, _, exec := setupSwarmsFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	board, err := s.CreateBoard(ctx, org, user, channels.CreateBoardInput{BoardKey: "HP", Name: "Hosted Probe", MemberProfileIDs: []string{profile}})
	check(err)
	task, err := s.CreateTask(ctx, org, user, true, "", channels.CreateTaskInput{BoardID: &board.ID, Title: "Hosted swarm", Status: "in_progress"})
	check(err)
	instID, err := s.EnsureTaskSwarmInstance(ctx, org, task.ID, nil)
	check(err)

	activeChat := crypto.UUIDv7()
	orphanChat := crypto.UUIDv7()
	exec("INSERT INTO chats(id,org_id,user_id,title,internal) VALUES ($1,$2,$3,'active',true),($4,$2,$3,'orphan',true)", activeChat, org, user, orphanChat)
	peerA, err := s.AddSwarmPeer(ctx, org, instID, channels.AddSwarmPeerInput{ProfileID: profile, Handle: "peer-a"})
	check(err)
	peerB, err := s.AddSwarmPeer(ctx, org, instID, channels.AddSwarmPeerInput{ProfileID: profile, Handle: "peer-b"})
	check(err)

	exec(`UPDATE swarm_peers SET status='working', running=true, chat_id=$2, turn_count=1, turn_started_at=now(), last_activity_at=now(), updated_at=now() WHERE id=$1`, peerA.ID, activeChat)
	exec(`UPDATE swarm_peers SET status='working', running=true, chat_id=$2, turn_count=1, turn_started_at=now(), last_activity_at=now(), updated_at=now() WHERE id=$1`, peerB.ID, orphanChat)

	// peer-a has a live hosted turn_commands row; peer-b has none (orphaned).
	runID := crypto.UUIDv7()
	exec(`INSERT INTO turn_commands(id,org_id,user_id,chat_id,request,payload,status)
		VALUES ($1,$2,$3,$4,jsonb_build_object('metadata',jsonb_build_object('swarm_instance_id',$5::text,'swarm_peer_id',$6::text,'swarm_turn_count','1')), '{}','running')`,
		runID, org, user, activeChat, instID, peerA.ID)

	// Insert 6 alternating room posts between peer-a and peer-b with no file updates.
	for i := 0; i < 6; i++ {
		sender := "peer-a"
		target := "peer-b"
		if i%2 == 1 {
			sender = "peer-b"
			target = "peer-a"
		}
		exec(`INSERT INTO swarm_posts(instance_id, author, sender_handle, addressed_handles, body)
			VALUES ($1, $2, $3, ARRAY[$4::text], $5)`,
			instID, "@"+sender, sender, target, "ping-pong message")
	}

	futureNow := time.Now().UTC().Add(5 * time.Minute)
	prober := channels.NewMachineTelemetryRunProber(nil, nil).
		WithHostedTurnLookup(s).
		WithGraceWindow(90 * time.Second).
		WithClock(func() time.Time { return futureNow })
	disp := &recordingSwarmWakeDispatcher{}
	mon := channels.NewSwarmMonitor(s, prober, disp, nil).
		WithGraceWindow(90 * time.Second).
		WithPingPongThreshold(6).
		WithClock(func() time.Time { return futureNow })

	reaped, err := mon.SweepOnce(ctx)
	check(err)
	if reaped != 1 {
		t.Fatalf("expected 1 orphaned hosted peer reaped, got %d", reaped)
	}

	inst, err := s.GetSwarmInstance(ctx, org, user, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	check(err)
	byHandle := map[string]channels.SwarmPeer{}
	for _, p := range inst.Peers {
		byHandle[p.Handle] = p
	}
	if byHandle["peer-a"].Status != channels.SwarmStatusWorking {
		t.Fatalf("expected active hosted peer-a to stay working, got %+v", byHandle["peer-a"])
	}
	if byHandle["peer-b"].Status != channels.SwarmStatusFailed || byHandle["peer-b"].StatusReason != "hosted turn missing from runtime" {
		t.Fatalf("expected orphaned hosted peer-b to fail with hosted turn reason, got %+v", byHandle["peer-b"])
	}

	// Verify exactly one non-destructive ping-pong advisory was posted.
	advisories := 0
	for _, post := range inst.Posts {
		if post.Author == "Swarm monitor" && strings.Contains(post.Body, "[Swarm advisory]") {
			advisories++
		}
	}
	if advisories != 1 {
		t.Fatalf("expected 1 ping-pong advisory post, got %d (posts=%+v)", advisories, inst.Posts)
	}

	// Second sweep must not duplicate the advisory because the advisory breaks the agent-only streak.
	_, err = mon.SweepOnce(ctx)
	check(err)
	inst2, err := s.GetSwarmInstance(ctx, org, user, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	check(err)
	advisories2 := 0
	for _, post := range inst2.Posts {
		if post.Author == "Swarm monitor" && strings.Contains(post.Body, "[Swarm advisory]") {
			advisories2++
		}
	}
	if advisories2 != 1 {
		t.Fatalf("expected advisory not to duplicate on second sweep, got %d", advisories2)
	}
}
