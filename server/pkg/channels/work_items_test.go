package channels_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

func TestSharedWorkDiscoveryAndHandoff(t *testing.T) {
	s, org, user, _, _, profile, channel, _ := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.CreateTask(ctx, org, user, false, channel, channels.CreateTaskInput{Title: "Prepare audit", Status: "in_progress"})
	check(err)
	add := func(handle string) string {
		t.Helper()
		m, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, Handle: handle, Role: "worker"})
		check(err)
		_, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, m.ID)
		check(err)
		if !ok {
			t.Fatal("worker failed to start")
		}
		return m.ID
	}
	first, second := add("billing"), add("reporting")
	type item struct {
		ID, Title, Creator, Owner, State, Result string
		Revision                                 int64
		DependsOn                                []string `json:"depends_on"`
	}
	type input = channels.CollaborationInput
	call := func(member string, in input) item {
		t.Helper()
		raw, err := s.CollaborateWork(ctx, org, task.ID, member, in)
		check(err)
		body, err := json.Marshal(raw)
		check(err)
		var row item
		check(json.Unmarshal(body, &row))
		return row
	}
	reject := func(member string, in input) {
		t.Helper()
		if _, err := s.CollaborateWork(ctx, org, task.ID, member, in); err == nil {
			t.Fatalf("unexpected success: %+v", in)
		}
	}
	other, err := s.CreateTask(ctx, org, user, false, channel, channels.CreateTaskInput{Title: "Other audit", Status: "in_progress"})
	check(err)
	peer, err := s.AddSwarmMember(ctx, org, other.ID, channels.AddSwarmMemberInput{ProfileID: profile, Role: "worker"})
	check(err)
	_, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, other.ID, peer.ID)
	check(err)
	if !ok {
		t.Fatal("other worker failed to start")
	}
	reject(peer.ID, input{Action: "work_list"})
	root := call(first, input{Action: "work_create", Title: "Reconcile accounts"})
	if root.Creator != "billing" || root.State != "open" || root.Revision != 1 || root.DependsOn == nil {
		t.Fatal(root)
	}
	if _, err := s.CollaborateWork(ctx, org, other.ID, peer.ID, input{
		Action: "work_create", Title: "Wrong dependency", DependsOn: []string{root.ID},
	}); err == nil {
		t.Fatal("accepted a dependency from another Task")
	}
	child := call(second, input{Action: "work_create", Title: "Check missing accounts", DependsOn: []string{root.ID}})
	if child.State != "blocked" || len(child.DependsOn) != 1 || child.DependsOn[0] != root.ID {
		t.Fatal(child)
	}
	for _, status := range []string{"needs_review", "done"} {
		_, err = s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &status})
		var api *channels.APIError
		if !errors.As(err, &api) || api.Code != "work_pending" {
			t.Fatalf("expected uncompleted work to block %s, got %v", status, err)
		}
	}
	reject(second, input{Action: "work_claim", ID: child.ID})
	reject(first, input{Action: "work_create", Title: "Bad input", DependsOn: []string{root.ID, root.ID}})
	reject(first, input{Action: "work_create", Title: "Bad input", DependsOn: []string{crypto.UUIDv7()}})
	reject(crypto.UUIDv7(), input{Action: "work_list"})
	type attempt struct {
		member string
		err    error
	}
	results := make(chan attempt, 2)
	for _, member := range []string{first, second} {
		go func() {
			_, err := s.CollaborateWork(ctx, org, task.ID, member, input{Action: "work_claim", ID: root.ID})
			results <- attempt{member, err}
		}()
	}
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	check(a.err)
	if b.err == nil {
		t.Fatal("double claim")
	}
	reject(b.member, input{Action: "work_complete", ID: root.ID, Body: "Wrong owner"})
	reject(a.member, input{Action: "work_transfer", ID: root.ID, Target: b.member, Revision: 1})
	reject(a.member, input{Action: "work_transfer", ID: root.ID, Target: peer.ID})
	transfer := call(a.member, input{Action: "work_transfer", ID: root.ID, Target: b.member, Revision: 2})
	if transfer.State != "claimed" || transfer.Revision != 3 || transfer.Owner == "" {
		t.Fatal(transfer)
	}
	reject(a.member, input{Action: "work_complete", ID: root.ID, Body: "Stale claim"})
	reject(b.member, input{Action: "work_complete", ID: root.ID})
	done := call(b.member, input{Action: "work_complete", ID: root.ID, Body: "Reconciled"})
	if done.State != "done" || done.Result != "Reconciled" {
		t.Fatal(done)
	}
	call(first, input{Action: "work_claim", ID: child.ID})
	_, err = s.UpdateSwarmMemberState(ctx, org, task.ID, first, "failed", "", false)
	check(err)
	reject(first, input{Action: "work_list"})
	raw, err := s.CollaborateWork(ctx, org, task.ID, second, input{Action: "work_list"})
	check(err)
	body, err := json.Marshal(raw)
	check(err)
	var snapshot []item
	check(json.Unmarshal(body, &snapshot))
	if len(snapshot) != 2 || snapshot[1].State != "open" || snapshot[1].Owner != "" || snapshot[0].State != "done" {
		t.Fatal(snapshot)
	}
	call(second, input{Action: "work_claim", ID: child.ID})
	call(second, input{Action: "work_complete", ID: child.ID, Body: "No missing accounts"})
	follow := call(second, input{Action: "work_create", Title: "Follow up", DependsOn: []string{root.ID, child.ID}})
	if follow.State != "open" {
		t.Fatal("completed dependencies blocked newly discovered work")
	}
	call(second, input{Action: "work_claim", ID: follow.ID})
	call(second, input{Action: "work_complete", ID: follow.ID, Body: "Addressed"})
	review := "needs_review"
	_, err = s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &review})
	check(err)
	reject(second, input{Action: "work_create", Title: "Changed after review started"})
}
