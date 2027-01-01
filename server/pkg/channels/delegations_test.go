package channels_test

import (
	"context"
	"encoding/json"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"strings"
	"testing"
	"time"
)

func TestRecursiveAssignmentSettlement(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Review", Status: "in_progress"})
	check(err)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	check(err)
	spawn := func(parent string) channels.TaskSwarmMember {
		m, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: parent, Brief: "Check", OutputSchema: json.RawMessage(`{"type":"string"}`)})
		check(err)
		if m.SupervisorID != parent || m.DelegationID == "" {
			t.Fatal(m)
		}
		return m
	}
	mid := spawn(lead.ID)
	leaf := spawn(mid.ID)
	status := func(v string) error {
		_, err := s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &v})
		return err
	}
	if status("done") == nil {
		t.Fatal("closed with descendants")
	}
	check(status("blocked"))
	check(status("in_progress"))
	list := func(id, want string) {
		rows, err := s.Delegations(ctx, org, task.ID, id)
		check(err)
		if !strings.Contains(string(rows), want) {
			t.Fatalf("missing %s in %s", want, rows)
		}
	}
	list(lead.ID, "waiting_for_children")
	submit := func(m channels.TaskSwarmMember, v any) error {
		p, err := s.SubmitDelegation(ctx, org, task.ID, m.ID, m.DelegationID, v)
		if err == nil && p != m.SupervisorID {
			t.Fatal("wrong supervisor")
		}
		return err
	}
	if submit(mid, "early") == nil || submit(leaf, false) == nil {
		t.Fatal("invalid submission accepted")
	}
	comment, err := s.AskDecision(ctx, org, task.ID, leaf.ID, leaf.DelegationID, "Which option?")
	check(err)
	list(mid.ID, "waiting_for_human")
	if submit(leaf, "early") == nil {
		t.Fatal("completed before decision")
	}
	_, err = s.PostTaskCommentThreaded(ctx, org, user, false, task.ID, "Option two", comment)
	check(err)
	list(leaf.ID, "Option two")
	check(submit(leaf, "ok"))
	if _, err := s.SetSwarmMemberStatus(ctx, org, user, false, task.ID, mid.ID, "done"); err == nil {
		t.Fatal("retirement discarded unread child result")
	}
	list(lead.ID, "result_available")
	ack := func(parent, id string) error { return s.AcknowledgeDelegation(ctx, org, task.ID, parent, id) }
	if ack(lead.ID, leaf.DelegationID) == nil || submit(mid, "early") == nil {
		t.Fatal("acknowledgement bypass")
	}
	fork, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: mid.ID, SourceAssignment: leaf.DelegationID, Brief: "Verify"})
	check(err)
	list(fork.ID, "source_result")
	if _, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, SourceAssignment: leaf.DelegationID}); err == nil {
		t.Fatal("unrelated supervisor copied result")
	}
	check(submit(fork, "verified"))
	check(ack(mid.ID, fork.DelegationID))
	check(ack(mid.ID, leaf.DelegationID))
	check(ack(mid.ID, leaf.DelegationID))
	next, err := s.ContinueDelegation(ctx, org, task.ID, mid.ID, leaf.ID, "Recheck", nil, user, false)
	check(err)
	if next == leaf.DelegationID {
		t.Fatal("reused assignment")
	}
	if submit(leaf, "stale") == nil {
		t.Fatal("stale submission")
	}
	leaf.DelegationID = next
	check(submit(leaf, "ok"))
	check(ack(mid.ID, next))
	check(submit(mid, "summary"))
	check(ack(lead.ID, mid.DelegationID))
	check(status("done"))
}

func TestDelegationSubtreeControl(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Tree", Status: "in_progress"})
	check(err)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	check(err)
	spawn := func(parent string) channels.TaskSwarmMember {
		m, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: parent, Brief: "Verify"})
		check(err)
		return m
	}
	mid := spawn(lead.ID)
	leaf := spawn(mid.ID)
	peer := spawn(lead.ID)
	for _, status := range []string{"paused", "idle", "done"} {
		_, err := s.SetSwarmMemberStatus(ctx, org, user, false, task.ID, mid.ID, status)
		check(err)
		for id, want := range map[string]string{leaf.ID: status, peer.ID: "idle", lead.ID: "idle"} {
			m, err := s.LookupSwarmMemberByID(ctx, org, task.ID, id)
			check(err)
			if m.Status != want {
				t.Fatalf("member %s: got %s want %s", m.Handle, m.Status, want)
			}
		}
	}
	_, err = s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, OutputSchema: json.RawMessage(`{"$ref":"file:///unavailable"}`)})
	if err == nil {
		t.Fatal("accepted external schema")
	}
}

func TestRecoverDelegationAnswerAndInterruptedTurn(t *testing.T) {
	s, org, user, leadProfile, workerProfile, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ch, err := s.Create(ctx, org, user, "decisions", "", nil)
	check(err)
	task, err := s.CreateTask(ctx, org, user, false, ch.ID, channels.CreateTaskInput{Title: "Decision", Status: "in_progress"})
	check(err)
	chat := crypto.UUIDv7()
	execSQL(`INSERT INTO chats(id,org_id,user_id,title) VALUES($1,$2,$3,'Lead')`, chat, org, user)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, leadProfile, chat)
	check(err)
	w, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: workerProfile, SupervisorID: lead.ID, Brief: "Review", DestinationMachine: "team-a"})
	check(err)
	claim := func() *channels.TaskSwarmMember {
		m, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, w.ID)
		check(err)
		if !ok {
			t.Fatal("claim failed")
		}
		return m
	}
	first := claim()
	question, err := s.AskDecision(ctx, org, task.ID, w.ID, w.DelegationID, "Proceed?")
	check(err)
	_, _, _, err = s.CompleteSwarmMemberTurn(ctx, org, task.ID, w.ID, "idle", "", first.TurnCount)
	check(err)
	_, err = s.PostTaskCommentThreaded(ctx, org, user, false, task.ID, "Yes", question)
	check(err)
	dispatch := &recordingSwarmWakeDispatcher{}
	now := time.Now().Add(time.Hour)
	monitor := channels.NewSwarmMonitor(s, channels.RunProbeFunc(func(context.Context, channels.TaskSwarmMember) channels.RunProbeResult {
		return channels.RunProbeResult{State: channels.RunProbeStateAlive}
	}), dispatch, nil).WithClock(func() time.Time { return now })
	sweep := func(n int) {
		_, err := monitor.SweepOnce(ctx)
		check(err)
		for deadline := time.Now().Add(2 * time.Second); len(dispatch.snapshot()) < n && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		events := dispatch.snapshot()
		if len(events) != n || events[n-1].MemberID != w.ID {
			t.Fatalf("events %+v", events)
		}
	}
	sweep(1)
	interrupted := claim()
	if interrupted.DecisionAnswer != "Yes" {
		t.Fatalf("missing answer: %+v", interrupted)
	}
	_, err = s.SetTaskSwarmPaused(ctx, org, user, false, task.ID, true)
	check(err)
	_, err = s.SetTaskSwarmPaused(ctx, org, user, false, task.ID, false)
	check(err)
	if _, _, _, err := s.CompleteSwarmMemberTurn(ctx, org, task.ID, w.ID, "failed", "", interrupted.TurnCount); err == nil {
		t.Fatal("cancelled turn completed after resume")
	}
	sweep(2)
	replacement := claim()
	if replacement.DestinationMachine != "team-a" {
		t.Fatal("lost executor")
	}
	_, _, _, err = s.CompleteSwarmMemberTurn(ctx, org, task.ID, w.ID, "failed", "", replacement.TurnCount)
	check(err)
	if _, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, w.ID); err != nil || ok {
		t.Fatal("failed worker restarted without continuation")
	}
	check(s.AcknowledgeDelegation(ctx, org, task.ID, lead.ID, w.DelegationID))
	_, err = s.ContinueDelegation(ctx, org, task.ID, lead.ID, w.ID, "retry", nil, user, false)
	check(err)
	if claim().DestinationMachine != "team-a" {
		t.Fatal("continuation lost executor")
	}
}

func TestRecoverDelegationPreservesInvokingMember(t *testing.T) {
	s, org, alice, leadProfile, workerProfile, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	bob := crypto.UUIDv7()
	execSQL(`INSERT INTO users(id, org_id, email, password_hash, role, display_name) VALUES($1, $2, 'bob-deleg@example.com', 'hash', 'admin', 'Bob')`, bob, org)

	ch, err := s.Create(ctx, org, alice, "shared-deleg", "", nil)
	check(err)
	task, err := s.CreateTask(ctx, org, alice, false, ch.ID, channels.CreateTaskInput{Title: "Shared", Status: "in_progress"})
	check(err)
	// Alice owns the shared singleton chat for the lead profile.
	sharedChat := crypto.UUIDv7()
	execSQL(`INSERT INTO chats(id, org_id, user_id, title) VALUES($1, $2, $3, 'Shared Lead')`, sharedChat, org, alice)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, leadProfile, sharedChat)
	check(err)

	// Bob invokes a delegation through that shared lead chat.
	w, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{
		ProfileID:     workerProfile,
		SupervisorID:  lead.ID,
		Brief:         "Run under Bob",
		CallerUserID:  bob,
		CallerIsAdmin: true,
	})
	check(err)

	dispatch := &recordingSwarmWakeDispatcher{}
	now := time.Now().Add(time.Hour)
	monitor := channels.NewSwarmMonitor(s, channels.RunProbeFunc(func(context.Context, channels.TaskSwarmMember) channels.RunProbeResult {
		return channels.RunProbeResult{State: channels.RunProbeStateAlive}
	}), dispatch, nil).WithClock(func() time.Time { return now })

	if _, err := monitor.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce initial: %v", err)
	}
	for deadline := time.Now().Add(2 * time.Second); len(dispatch.snapshot()) < 1 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	events := dispatch.snapshot()
	if len(events) != 1 || events[0].MemberID != w.ID {
		t.Fatalf("unexpected initial recovery events: %+v", events)
	}
	if events[0].CallerUserID != bob || !events[0].CallerIsAdmin {
		t.Fatalf("initial recovery lost invoking caller: got user=%s admin=%v, want user=%s admin=true", events[0].CallerUserID, events[0].CallerIsAdmin, bob)
	}

	// Settle the worker's assignment and verify supervisor-result recovery also preserves Bob.
	_, err = s.SubmitDelegation(ctx, org, task.ID, w.ID, w.DelegationID, "done")
	check(err)
	now = now.Add(time.Hour)
	if _, err := monitor.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce settled: %v", err)
	}
	for deadline := time.Now().Add(2 * time.Second); len(dispatch.snapshot()) < 2 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	events = dispatch.snapshot()
	if len(events) != 2 || events[1].MemberID != lead.ID {
		t.Fatalf("unexpected settled recovery events: %+v", events)
	}
	if events[1].CallerUserID != bob || !events[1].CallerIsAdmin {
		t.Fatalf("settled recovery lost invoking caller: got user=%s admin=%v, want user=%s admin=true", events[1].CallerUserID, events[1].CallerIsAdmin, bob)
	}

	// Continue the delegation under a third caller (Carol) and verify continuation updates caller identity.
	carol := crypto.UUIDv7()
	execSQL(`INSERT INTO users(id, org_id, email, password_hash, role, display_name) VALUES($1, $2, 'carol-deleg@example.com', 'hash', 'member', 'Carol')`, carol, org)
	check(s.AcknowledgeDelegation(ctx, org, task.ID, lead.ID, w.DelegationID))
	_, err = s.ContinueDelegation(ctx, org, task.ID, lead.ID, w.ID, "Follow-up under Carol", nil, carol, false)
	check(err)
	now = now.Add(time.Hour)
	if _, err := monitor.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce continued: %v", err)
	}
	for deadline := time.Now().Add(2 * time.Second); len(dispatch.snapshot()) < 3 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	events = dispatch.snapshot()
	if len(events) != 3 || events[2].MemberID != w.ID {
		t.Fatalf("unexpected continued recovery events: %+v", events)
	}
	if events[2].CallerUserID != carol || events[2].CallerIsAdmin {
		t.Fatalf("continued recovery lost invoking caller: got user=%s admin=%v, want user=%s admin=false", events[2].CallerUserID, events[2].CallerIsAdmin, carol)
	}
}

func TestRecoverUnadmittedClaimPreservesInvokingMember(t *testing.T) {
	s, org, alice, leadProfile, _, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	bob := crypto.UUIDv7()
	execSQL(`INSERT INTO users(id, org_id, email, password_hash, role, display_name) VALUES($1, $2, 'bob-claim@example.com', 'hash', 'member', 'Bob')`, bob, org)

	ch, err := s.Create(ctx, org, alice, "claim-recovery", "", nil)
	check(err)
	// Alice creates the task.
	task, err := s.CreateTask(ctx, org, alice, false, ch.ID, channels.CreateTaskInput{Title: "Claim Recovery", Status: "in_progress"})
	check(err)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, leadProfile, "")
	check(err)

	// Bob claims a turn, and the server restarts before RunProfile admits a turn_commands row.
	claimed, ok, err := s.ClaimSwarmMemberForTurnWithCaller(ctx, org, task.ID, lead.ID, bob, false)
	check(err)
	if !ok || claimed == nil {
		t.Fatal("expected Bob's claim to succeed")
	}

	dispatch := &recordingSwarmWakeDispatcher{}
	now := time.Now().Add(time.Hour)
	monitor := channels.NewSwarmMonitor(s, channels.RunProbeFunc(func(context.Context, channels.TaskSwarmMember) channels.RunProbeResult {
		return channels.RunProbeResult{State: channels.RunProbeStateAlive}
	}), dispatch, nil).WithClock(func() time.Time { return now })

	reaped, err := monitor.SweepOnce(ctx)
	check(err)
	if reaped != 1 {
		t.Fatalf("expected 1 recovered unadmitted claim, got %d", reaped)
	}
	for deadline := time.Now().Add(2 * time.Second); len(dispatch.snapshot()) < 1 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	events := dispatch.snapshot()
	if len(events) != 1 || events[0].MemberID != lead.ID {
		t.Fatalf("unexpected recovery events: %+v", events)
	}
	if events[0].CallerUserID != bob || events[0].CallerIsAdmin {
		t.Fatalf("unadmitted claim recovery lost invoking caller: got user=%s admin=%v, want user=%s admin=false", events[0].CallerUserID, events[0].CallerIsAdmin, bob)
	}
}

func TestExplicitFinalReplySettlesAssignment(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Review", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, Brief: "Verify", OutputSchema: json.RawMessage(`{"type":"boolean"}`)})
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
		if call.Metadata["swarm_member_id"] == w.ID {
			return channels.HeadlessRunResult{Status: "completed", FinalText: `{"assignment_id":"` + w.DelegationID + `","result":true}`}
		}
		return channels.HeadlessRunResult{Status: "completed"}
	}}
	channels.NewAgentDispatcher(s, nil, runner, nil).DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{OrgID: org, TaskID: task.ID, MemberID: w.ID, CallerUserID: user})
	if err := s.AcknowledgeDelegation(ctx, org, task.ID, lead.ID, w.DelegationID); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); runner.count() < 2 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if runner.count() != 2 {
		t.Fatal("supervisor did not receive result")
	}
}

func TestPauseRacesSwarmCompletion(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Pause", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		m, claimed, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, lead.ID)
		if err != nil || !claimed {
			t.Fatalf("claim: %v", err)
		}
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			<-start
			_, _, _, err := s.CompleteSwarmMemberTurn(ctx, org, task.ID, lead.ID, "idle", "", m.TurnCount)
			done <- err
		}()
		go func() {
			<-start
			_, err := s.UpdateSwarmMemberState(ctx, org, task.ID, lead.ID, "paused", "", false)
			done <- err
		}()
		close(start)
		for range 2 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		current, err := s.LookupSwarmMemberByID(ctx, org, task.ID, lead.ID)
		if err != nil || current.Status != "paused" {
			t.Fatalf("pause lost: %v %v", current, err)
		}
		if _, err := s.UpdateSwarmMemberState(ctx, org, task.ID, lead.ID, "idle", "", false); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSupersededFinalReplyLeavesNewTurnWorking(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Review", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, Brief: "Verify", OutputSchema: json.RawMessage(`{"type":"boolean"}`)})
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
		// Resume and claim a new turn before the old response reaches the dispatcher.
		for _, status := range []string{"paused", "idle"} {
			if _, err := s.UpdateSwarmMemberState(ctx, org, task.ID, w.ID, status, "", false); err != nil {
				t.Fatal(err)
			}
		}
		if _, claimed, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, w.ID); err != nil || !claimed {
			t.Fatalf("claim replacement turn: claimed=%t err=%v", claimed, err)
		}
		return channels.HeadlessRunResult{Status: "completed", FinalText: `{"assignment_id":"` + w.DelegationID + `","result":true}`}
	}}
	channels.NewAgentDispatcher(s, nil, runner, nil).DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{OrgID: org, TaskID: task.ID, MemberID: w.ID, CallerUserID: user})
	state, err := s.GetTaskSwarmInternal(ctx, org, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range state.Members {
		if m.ID != w.ID {
			continue
		}
		if m.Status != channels.SwarmStatusWorking || m.TurnCount != 2 {
			t.Fatalf("replacement turn: status=%s turn=%d", m.Status, m.TurnCount)
		}
		if _, err := s.SubmitDelegation(ctx, org, task.ID, w.ID, w.DelegationID, false); err != nil {
			t.Fatalf("replacement could not settle assignment: %v", err)
		}
		return
	}
	t.Fatal("worker missing")
}

func TestOpenDecisionSnapshots(t *testing.T) {
	s, org, user, reader, editor, profile, ch, private := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Check", Status: "in_progress"})
	check(err)
	lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	check(err)
	ask := func() (channels.TaskSwarmMember, string) {
		t.Helper()
		w, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, Brief: "Review"})
		check(err)
		comment, err := s.AskDecision(ctx, org, task.ID, w.ID, w.DelegationID, "Include trials?")
		check(err)
		return w, comment
	}
	snapshot := func(viewer, channel string, want int) []channels.TaskDecision {
		t.Helper()
		rows, err := s.ListVisibleTasks(ctx, org, viewer, false, channels.ListTasksFilter{ChannelID: channel})
		check(err)
		if len(rows) != 1 || rows[0].ID != task.ID || rows[0].Status != "in_progress" || len(rows[0].OpenDecisions) != want {
			t.Fatalf("expected %d questions on in-progress task, got %+v", want, rows)
		}
		return rows[0].OpenDecisions
	}
	w, comment := ask()
	snapshot(reader, "", 0)
	q := snapshot(editor, "", 1)[0]
	if q.AssignmentID != w.DelegationID || q.CommentID != comment || q.WorkerHandle != w.Handle || q.CreatedAt.IsZero() || q.Body != "Include trials?" {
		t.Fatalf("bad projection: %+v", q)
	}
	if _, err := s.PostTaskCommentThreaded(ctx, org, reader, false, task.ID, "Yes", comment); err == nil {
		t.Fatal("reader resolved decision")
	}
	other, second := ask()
	snapshot(editor, ch, 2)
	_, err = s.PostTaskCommentThreaded(ctx, org, editor, false, task.ID, "No", comment)
	check(err)
	if q := snapshot(user, "", 1)[0]; q.CommentID != second {
		t.Fatalf("wrong question remaining: %+v", q)
	}
	_, err = s.SetSwarmMemberStatus(ctx, org, user, false, task.ID, other.ID, "done")
	check(err)
	snapshot(user, ch, 0)
	task, err = s.CreateTask(ctx, org, user, false, private, channels.CreateTaskInput{Title: "Private", Status: "in_progress"})
	check(err)
	lead, err = s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	check(err)
	ask()
	rows, err := s.ListVisibleTasks(ctx, org, reader, false, channels.ListTasksFilter{})
	check(err)
	if len(rows) != 1 || rows[0].ID == task.ID || len(rows[0].OpenDecisions) != 0 {
		t.Fatalf("private decision visible: %+v", rows)
	}
}
