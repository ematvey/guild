package channels_test

import (
	"context"
	"testing"

	"guild.dev/server/pkg/channels"
)

func TestCoordinationPlans(t *testing.T) {
	ctx := context.Background()
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sw, err := s.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{Label: "Analysis", LeadProfileID: &profile, ParticipantProfileIDs: []string{profile}})
	check(err)
	if sw.Coordination != "adaptive" {
		t.Fatal(sw.Coordination)
	}
	create := func() (*channels.ChannelTask, channels.TaskSwarmMember) {
		task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Compare reports", Status: "in_progress", AssigneeType: strPtr("swarm"), AssigneeID: &sw.ID})
		check(err)
		lead, err := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
		check(err)
		_, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, lead.ID)
		check(err)
		if !ok {
			t.Fatal("lead not running")
		}
		return task, lead
	}
	task, lead := create()
	review := func() error {
		_, err := s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: strPtr("needs_review")})
		return err
	}
	spawn := func(src string) (channels.TaskSwarmMember, error) {
		return s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, Brief: "Check sources", SourceAssignment: src})
	}
	if review() == nil {
		t.Fatal("unplanned task accepted")
	}
	if _, err := spawn(""); err == nil {
		t.Fatal("delegated before planning")
	}
	_, err = s.UpdateAgentSwarm(ctx, org, sw.ID, channels.UpdateAgentSwarmInput{Coordination: strPtr("verified")})
	check(err)
	check(s.PlanCoordination(ctx, org, task.ID, lead.ID, "solo", "Each step uses the preceding result."))
	if s.PlanCoordination(ctx, org, task.ID, lead.ID, "parallel", "change") == nil {
		t.Fatal("replaced plan")
	}
	if _, err := spawn(""); err == nil {
		t.Fatal("solo spawned")
	}
	check(review())
	state, err := s.GetTaskSwarmInternal(ctx, org, task.ID)
	check(err)
	if state.CoordinationPolicy != "adaptive" || state.CoordinationPlan != "solo" || state.CoordinationReason == "" {
		t.Fatal(state)
	}
	task, lead = create()
	if s.PlanCoordination(ctx, org, task.ID, lead.ID, "solo", "shortcut") == nil {
		t.Fatal("changed fixed policy")
	}
	prod, err := spawn("")
	check(err)
	submit := func(w channels.TaskSwarmMember, result any) error {
		_, err := s.SubmitDelegation(ctx, org, task.ID, w.ID, w.DelegationID, result)
		if err != nil {
			return err
		}
		return s.AcknowledgeDelegation(ctx, org, task.ID, lead.ID, w.DelegationID)
	}
	check(submit(prod, "total 45"))
	if review() == nil {
		t.Fatal("no verification")
	}
	verifier, err := spawn(prod.DelegationID)
	check(err)
	if submit(verifier, "looks good") == nil {
		t.Fatal("missing evidence")
	}
	check(submit(verifier, map[string]any{"verdict": "revise", "evidence": "count mismatched"}))
	if review() == nil {
		t.Fatal("negative verdict accepted")
	}
	verifier, err = spawn(prod.DelegationID)
	check(err)
	check(submit(verifier, map[string]any{"verdict": "pass", "evidence": "15 + 30 = 45"}))
	check(review())
}
