package channels_test

import (
	"context"
	"strings"
	"testing"

	"guild.dev/server/pkg/channels"
)

func strPtr(s string) *string { return &s }

func TestSwarmTaskAssignmentMonotonicInstanceSlugIgnoresTurnLimit(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "delivery-swarm",
		Label:                 "Delivery Swarm",
		Description:           "Coordinates end-to-end feature delivery.",
		ParticipantProfileIDs: []string{profileID, taskParticipantID},
		Instructions:          "Split work into design, implementation, and verification.",
		MaxTurns:              55,
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	if swarm.MaxTurns != 0 {
		t.Fatalf("legacy turn limit survived creation: %d", swarm.MaxTurns)
	}

	// 1. Create task assigned to swarm by slug -> allocates delivery-swarm-1 and a swarm_instance_id.
	task1, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:        "Ship billing webhook retry",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   strPtr(swarm.Slug),
	})
	if err != nil {
		t.Fatalf("CreateTask with swarm slug: %v", err)
	}
	if task1.AssigneeType == nil || *task1.AssigneeType != "swarm" {
		t.Fatalf("expected assignee_type=swarm, got %v", task1.AssigneeType)
	}
	if task1.AssigneeID == nil || *task1.AssigneeID != swarm.ID {
		t.Fatalf("expected resolved assignee_id=%s, got %v", swarm.ID, task1.AssigneeID)
	}
	if task1.AssigneeLabel != swarm.Label {
		t.Fatalf("expected assignee_label=%q, got %q", swarm.Label, task1.AssigneeLabel)
	}
	if task1.SwarmInstanceSlug != "delivery-swarm-1" {
		t.Fatalf("expected swarm_instance_slug=delivery-swarm-1, got %q", task1.SwarmInstanceSlug)
	}
	if task1.SwarmInstanceID == nil || *task1.SwarmInstanceID == "" {
		t.Fatalf("expected swarm_instance_id on task1, got %v", task1.SwarmInstanceID)
	}

	// 2. Create unassigned task, then update with swarm UUID -> allocates delivery-swarm-2.
	task2, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title: "Harden OAuth PKCE flow",
	})
	if err != nil {
		t.Fatalf("CreateTask task2: %v", err)
	}
	if task2.SwarmInstanceSlug != "" || task2.SwarmInstanceID != nil {
		t.Fatalf("expected empty swarm instance on unassigned task, got slug=%q id=%v", task2.SwarmInstanceSlug, task2.SwarmInstanceID)
	}

	task2, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task2.ID, channels.UpdateTaskPatch{
		AssigneeType: strPtr("swarm"),
		AssigneeID:   strPtr(swarm.ID),
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID assign swarm: %v", err)
	}
	if task2.SwarmInstanceSlug != "delivery-swarm-2" {
		t.Fatalf("expected swarm_instance_slug=delivery-swarm-2, got %q", task2.SwarmInstanceSlug)
	}
	if task2.AssigneeLabel != swarm.Label {
		t.Fatalf("expected assignee_label=%q, got %q", swarm.Label, task2.AssigneeLabel)
	}
	if task2.SwarmInstanceID == nil || *task2.SwarmInstanceID == "" {
		t.Fatalf("expected swarm_instance_id on task2, got %v", task2.SwarmInstanceID)
	}

	// 3. Updating non-assignee fields preserves existing swarm_instance_slug and swarm_instance_id.
	origInstID := *task2.SwarmInstanceID
	task2, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task2.ID, channels.UpdateTaskPatch{
		Title: strPtr("Harden OAuth PKCE flow (v2)"),
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID title only: %v", err)
	}
	if task2.SwarmInstanceSlug != "delivery-swarm-2" || task2.SwarmInstanceID == nil || *task2.SwarmInstanceID != origInstID {
		t.Fatalf("expected swarm instance preserved, got slug=%q id=%v", task2.SwarmInstanceSlug, task2.SwarmInstanceID)
	}

	// 4. Reassigning to a non-swarm ('member') clears swarm_instance_slug and swarm_instance_id.
	task2, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task2.ID, channels.UpdateTaskPatch{
		AssigneeType: strPtr("member"),
		AssigneeID:   strPtr(aliceID),
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID reassign member: %v", err)
	}
	if task2.SwarmInstanceSlug != "" || task2.SwarmInstanceID != nil {
		t.Fatalf("expected swarm instance cleared on member reassignment, got slug=%q id=%v", task2.SwarmInstanceSlug, task2.SwarmInstanceID)
	}

	// 5. Clearing assignee clears swarm_instance_slug and swarm_instance_id.
	task1, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task1.ID, channels.UpdateTaskPatch{
		ClearAssignee: true,
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID clear assignee: %v", err)
	}
	if task1.SwarmInstanceSlug != "" || task1.SwarmInstanceID != nil {
		t.Fatalf("expected swarm instance cleared on unassign, got slug=%q id=%v", task1.SwarmInstanceSlug, task1.SwarmInstanceID)
	}
}

func TestSwarmAutoDispatchStartsAllPeers(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	store.SetTaskAutoDispatcher(dispatcher.AutoDispatcher())

	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "qa-swarm",
		Label:                 "QA Swarm",
		Description:           "Automated verification squad.",
		ParticipantProfileIDs: []string{profileID, taskParticipantID, taskParticipantID},
		Instructions:          "Coordinate test execution across workers.",
		MaxTurns:              25,
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:        "Verify release candidate",
		Description:  "Run full regression matrix.",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   strPtr(swarm.Slug),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	waitForCount(t, runner, 3)
	var call swarmRunCall
	handles := map[string]bool{}
	for _, c := range runner.snapshot() {
		if c.Metadata["source"] != "task_swarm" || c.Metadata["session_mode"] != "per_task" || c.Metadata["swarm_peer_id"] == "" {
			t.Fatalf("non-peer dispatch: %v", c.Metadata)
		}
		if c.Metadata["swarm_handle"] == "research-agent-1" {
			call = c
		}
		handles[c.Metadata["swarm_handle"]] = true
		if !strings.Contains(c.Prompt, "Run full regression matrix.") {
			t.Fatalf("missing original task: %s", c.Prompt)
		}
	}
	if len(handles) != 3 {
		t.Fatalf("expected three distinct sessions: %v", handles)
	}
	if call.Metadata["session_mode"] != "per_task" || call.Metadata["force_new_session"] != "true" {
		t.Fatalf("expected forced task-specific session metadata, got %+v", call.Metadata)
	}
	if call.Metadata["swarm_instance_slug"] != "qa-swarm-1" {
		t.Fatalf("expected swarm_instance_slug=qa-swarm-1, got %q", call.Metadata["swarm_instance_slug"])
	}
	if call.Metadata["swarm_instance_id"] == "" {
		t.Fatalf("expected swarm_instance_id metadata, got %+v", call.Metadata)
	}
	if call.Metadata["chat_id"] != "" {
		t.Fatalf("expected no pre-bound singleton chat_id, got %q", call.Metadata["chat_id"])
	}
	for _, want := range []string{"Coordinate test execution across workers.", "You are @research-agent-1", "Linked Task:"} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("dispatch prompt missing %q:\n%s", want, call.Prompt)
		}
	}

	// Verify that all configured instances are unified swarm peers.
	inst, err := store.GetTaskSwarmInstance(ctx, orgID, aliceID, false, task.ID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil || inst == nil {
		t.Fatalf("GetTaskSwarmInstance: %+v %v", inst, err)
	}
	if len(inst.Peers) != 3 {
		t.Fatalf("expected three participants, got %d", len(inst.Peers))
	}
	for _, p := range inst.Peers {
		if !handles[p.Handle] {
			t.Fatalf("unexpected peer %+v", p)
		}
	}
	if !handles["participant-1"] || !handles["participant-2"] || !handles["research-agent-1"] {
		t.Fatalf("instance handles %v", handles)
	}
}

type statusTransitionRunner struct {
	store  *channels.Store
	orgID  string
	userID string
	taskID string
	target string
}

func (r *statusTransitionRunner) RunProfile(ctx context.Context, _, _, _, _ string, _ map[string]string) (channels.HeadlessRunResult, error) {
	status := r.target
	if _, err := r.store.UpdateTaskByID(ctx, r.orgID, r.userID, true, r.taskID, channels.UpdateTaskPatch{
		Status: &status,
	}); err != nil {
		return channels.HeadlessRunResult{}, err
	}
	return channels.HeadlessRunResult{Status: "completed", FinalText: "Moved task to " + r.target}, nil
}

func TestSwarmLeadSelfDirectedTransitionNotOverwritten(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:        "Investigate blocked dependency",
		Status:       "in_progress",
		AssigneeType: strPtr("profile"),
		AssigneeID:   strPtr(profileID),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	runner := &statusTransitionRunner{
		store:  store,
		orgID:  orgID,
		userID: aliceID,
		taskID: task.ID,
		target: "blocked",
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	dispatcher.HandleTaskRun(ctx, channels.TaskRunEvent{
		OrgID:         orgID,
		ChannelID:     channelID,
		CallerUserID:  aliceID,
		CallerIsAdmin: true,
		Profile:       channels.ProfileCandidate{ID: profileID, Slug: "research-lead", Label: "Research Lead"},
		Task:          *task,
	})

	after, err := store.GetTaskByID(ctx, orgID, aliceID, true, task.ID)
	if err != nil {
		t.Fatalf("GetTaskByID: %v", err)
	}
	if after.Status != "blocked" {
		t.Fatalf("expected self-directed status 'blocked' to be preserved, got %q", after.Status)
	}
}

func TestPersistentPeersNumberedPerInstance(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Review"})
		if err != nil {
			t.Fatal(err)
		}
		instID, err := s.EnsureTaskSwarmInstance(ctx, org, task.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		first, err := s.AddSwarmPeer(ctx, org, instID, channels.AddSwarmPeerInput{ProfileID: profile})
		if err != nil || first.Handle != "research-agent-1" {
			t.Fatalf("first %+v: %v", first, err)
		}
		for _, want := range []string{"participant-1", "participant-2"} {
			p, err := s.AddSwarmPeer(ctx, org, instID, channels.AddSwarmPeerInput{ProfileID: taskParticipantID})
			if err != nil || p.Handle != want {
				t.Fatalf("peer %+v: %v", p, err)
			}
		}
	}
}
