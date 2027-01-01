package channels_test

import (
	"context"
	"strings"
	"testing"

	"guild.dev/server/pkg/channels"
)

func strPtr(s string) *string { return &s }

func TestSwarmTaskAssignmentMonotonicInstanceSlugAndMaxTurns(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "delivery-swarm",
		Label:                 "Delivery Swarm",
		Description:           "Coordinates end-to-end feature delivery.",
		LeadProfileID:         &profileID,
		ParticipantProfileIDs: []string{taskParticipantID},
		Instructions:          "Split work into design, implementation, and verification.",
		MaxTurns:              55,
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	// 1. Create task assigned to swarm by slug -> allocates delivery-swarm-1 & max_turns=55.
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
	st1, err := store.GetTaskSwarmInternal(ctx, orgID, task1.ID)
	if err != nil {
		t.Fatalf("GetTaskSwarmInternal task1: %v", err)
	}
	if st1.MaxTurns != 55 {
		t.Fatalf("expected task1 swarm_max_turns=55, got %d", st1.MaxTurns)
	}

	// 2. Create unassigned task, then update with swarm UUID -> allocates delivery-swarm-2 & max_turns=55.
	task2, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title: "Harden OAuth PKCE flow",
	})
	if err != nil {
		t.Fatalf("CreateTask task2: %v", err)
	}
	if task2.SwarmInstanceSlug != "" {
		t.Fatalf("expected empty swarm_instance_slug on unassigned task, got %q", task2.SwarmInstanceSlug)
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
	st2, err := store.GetTaskSwarmInternal(ctx, orgID, task2.ID)
	if err != nil {
		t.Fatalf("GetTaskSwarmInternal task2: %v", err)
	}
	if st2.MaxTurns != 55 {
		t.Fatalf("expected task2 swarm_max_turns=55, got %d", st2.MaxTurns)
	}

	// 3. Updating non-assignee fields preserves existing swarm_instance_slug.
	task2, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task2.ID, channels.UpdateTaskPatch{
		Title: strPtr("Harden OAuth PKCE flow (v2)"),
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID title only: %v", err)
	}
	if task2.SwarmInstanceSlug != "delivery-swarm-2" {
		t.Fatalf("expected swarm_instance_slug preserved as delivery-swarm-2, got %q", task2.SwarmInstanceSlug)
	}

	// 4. Reassigning to a non-swarm ('member') clears swarm_instance_slug.
	task2, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task2.ID, channels.UpdateTaskPatch{
		AssigneeType: strPtr("member"),
		AssigneeID:   strPtr(aliceID),
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID reassign member: %v", err)
	}
	if task2.SwarmInstanceSlug != "" {
		t.Fatalf("expected swarm_instance_slug cleared on member reassignment, got %q", task2.SwarmInstanceSlug)
	}

	// 5. Clearing assignee clears swarm_instance_slug.
	task1, err = store.UpdateTaskByID(ctx, orgID, aliceID, false, task1.ID, channels.UpdateTaskPatch{
		ClearAssignee: true,
	})
	if err != nil {
		t.Fatalf("UpdateTaskByID clear assignee: %v", err)
	}
	if task1.SwarmInstanceSlug != "" {
		t.Fatalf("expected swarm_instance_slug cleared on unassign, got %q", task1.SwarmInstanceSlug)
	}
}

func TestFormatSwarmLeadPromptSection(t *testing.T) {
	if got := channels.FormatSwarmLeadPromptSection(nil, "delivery-swarm-1"); got != "" {
		t.Fatalf("expected empty string for nil swarm, got %q", got)
	}

	swarm := &channels.AgentSwarm{
		Slug:         "delivery-swarm",
		Label:        "Delivery Swarm",
		Description:  "Multi-agent engineering squad.",
		Instructions: "Always run reviewer before marking needs_review.",
		Participants: []channels.SwarmProfileSummary{
			{Slug: "coder", Label: "Coder Agent", RoleSummary: "Implements backend and frontend code."},
			{Slug: "reviewer", Label: "Code Reviewer", RoleSummary: "Audits diffs and runs tests."},
		},
	}

	got := channels.FormatSwarmLeadPromptSection(swarm, "delivery-swarm-7")
	for _, want := range []string{
		"Delivery Swarm",
		"delivery-swarm-7",
		"Multi-agent engineering squad.",
		"Always run reviewer before marking needs_review.",
		"Coder Agent",
		"`coder`",
		"Implements backend and frontend code.",
		"Code Reviewer",
		"`reviewer`",
		"Audits diffs and runs tests.",
		"task_swarm_spawn_worker",
		"task_swarm_roster",
		"task_swarm_post",
		"task_swarm_read",
		"task_swarm_set_status",
		"Your team starts together",
		"spawn_subagent",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatSwarmLeadPromptSection missing %q in:\n%s", want, got)
		}
	}
	for _, forbidden := range []string{
		"task_swarm_add",
		"task_swarm_steer",
		"task_swarm_wait",
	} {
		if strings.Contains(got, forbidden) {
			t.Errorf("FormatSwarmLeadPromptSection must not reference non-existent tool %q in:\n%s", forbidden, got)
		}
	}
}

func TestSwarmAutoDispatchSpawnsTaskSpecificLead(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	store.SetTaskAutoDispatcher(dispatcher.AutoDispatcher())

	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "qa-swarm",
		Label:                 "QA Swarm",
		Description:           "Automated verification squad.",
		LeadProfileID:         &profileID,
		ParticipantProfileIDs: []string{taskParticipantID, taskParticipantID},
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
		if c.Metadata["source"] == "task_swarm_lead" {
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
	if call.Metadata["source"] != "task_swarm_lead" {
		t.Fatalf("expected metadata source=task_swarm_lead, got %q", call.Metadata["source"])
	}
	if call.Metadata["session_mode"] != "per_task" || call.Metadata["force_new_session"] != "true" {
		t.Fatalf("expected forced task-specific session metadata, got %+v", call.Metadata)
	}
	if call.Metadata["swarm_instance_slug"] != "qa-swarm-1" {
		t.Fatalf("expected swarm_instance_slug=qa-swarm-1, got %q", call.Metadata["swarm_instance_slug"])
	}
	if call.Metadata["chat_id"] != "" {
		t.Fatalf("expected no pre-bound singleton chat_id, got %q", call.Metadata["chat_id"])
	}
	for _, want := range []string{"QA Swarm", "qa-swarm-1", "Coordinate test execution across workers."} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("dispatch prompt missing %q:\n%s", want, call.Prompt)
		}
	}

	// Verify Swarm Lead was registered in task_swarm_members.
	state, err := store.GetTaskSwarmInternal(ctx, orgID, task.ID)
	if err != nil {
		t.Fatalf("GetTaskSwarmInternal: %v", err)
	}
	if len(state.Members) != 3 {
		t.Fatalf("expected lead and two participants, got %d", len(state.Members))
	}
	for _, m := range state.Members {
		if m.SupervisorID != "" || !handles[m.Handle] {
			t.Fatalf("unexpected peer %+v", m)
		}
	}
	if !handles["participant-1"] || !handles["participant-2"] {
		t.Fatalf("instance handles %v", handles)
	}
	if state.Members[0].Role != channels.SwarmRoleLead {
		t.Fatalf("expected lead role, got %q", state.Members[0].Role)
	}
	if state.Members[0].Handle != "research-agent-1" {
		t.Fatalf("expected task-local lead handle research-agent-1 (distinct from swarm instance slug qa-swarm-1), got %q", state.Members[0].Handle)
	}
	if call.Metadata["swarm_handle"] != "research-agent-1" {
		t.Fatalf("expected metadata swarm_handle=research-agent-1, got %q", call.Metadata["swarm_handle"])
	}
	if !strings.Contains(call.Prompt, "Your Lead Handle: @research-agent-1") {
		t.Fatalf("expected Lead prompt to include task-local handle @research-agent-1:\n%s", call.Prompt)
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

func TestPersistentPeersNumberedPerTask(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Review"})
		if err != nil {
			t.Fatal(err)
		}
		lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
		if err != nil || lead.Handle != "research-agent-1" {
			t.Fatalf("lead %+v: %v", lead, err)
		}
		for _, want := range []string{"participant-1", "participant-2"} {
			m, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: taskParticipantID, SupervisorID: lead.ID, Persistent: true})
			if err != nil || m.Handle != want || m.SupervisorID != "" || m.DelegationID != "" {
				t.Fatalf("peer %+v: %v", m, err)
			}
		}
	}
}
