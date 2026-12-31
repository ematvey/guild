package channels_test

import (
	"context"
	"encoding/json"
	"guild.dev/server/pkg/channels"
	"strings"
	"testing"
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
	next, err := s.ContinueDelegation(ctx, org, task.ID, mid.ID, leaf.ID, "Recheck", nil)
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
