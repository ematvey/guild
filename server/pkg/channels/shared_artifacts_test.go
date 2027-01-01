package channels_test

import (
	"context"
	"encoding/json"
	"guild.dev/server/pkg/channels"
	"testing"
)

func TestSharedArtifacts(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, e := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Report", Status: "in_progress"})
	check(e)
	lead, e := s.EnsureSwarmLead(ctx, org, task.ID, profile, "")
	check(e)
	worker, e := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, Handle: "analyst", Role: "worker", SupervisorID: lead.ID, Brief: "Summarize"})
	check(e)
	type input = channels.CollaborationInput
	type artifact struct {
		ID, Kind, Body, Evidence, Author string
		Revision                         int64
		Versions                         []struct {
			Body, Evidence string
			Revision       int64
		}
		Disputes []struct {
			ID, Resolution, Evidence string
			Revision                 int64
			ResolvedRevision         int64  `json:"resolved_revision"`
			ResolvedBy               string `json:"resolved_by"`
		}
	}
	act := func(actor string, in input, out any) {
		t.Helper()
		data, err := s.CollaborateArtifacts(ctx, org, task.ID, actor, in)
		if out == nil {
			if err == nil {
				t.Fatalf("unexpected success: %+v", in)
			}
			return
		}
		check(err)
		raw, err := json.Marshal(data)
		check(err)
		check(json.Unmarshal(raw, out))
	}
	list := input{Action: "list_artifacts"}
	act(lead.ID, list, nil)
	for _, id := range []string{lead.ID, worker.ID} {
		_, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, id)
		check(err)
		if !ok {
			t.Fatal("not claimed")
		}
	}
	var all []artifact
	act(lead.ID, list, &all)
	if all == nil || len(all) != 0 {
		t.Fatal(all)
	}
	publish := input{Action: "publish_artifact", Kind: "fact", Title: "New accounts", Body: "Four", Evidence: "https://example.test/accounts"}
	var first artifact
	act(worker.ID, publish, &first)
	if first.ID == "" || first.Revision != 1 || first.Author != "analyst" {
		t.Fatal(first)
	}
	dispute := input{Action: "dispute_artifact", ArtifactID: first.ID, Revision: 1, Body: "Trials included", Evidence: "Rows 2 and 4"}
	var pending artifact
	act(worker.ID, dispute, &pending)
	if len(pending.Disputes) != 1 || pending.Disputes[0].Evidence != dispute.Evidence {
		t.Fatal(pending)
	}
	publish.ArtifactID = first.ID
	publish.Revision = 1
	publish.Body = "Two"
	var next artifact
	act(lead.ID, publish, &next)
	act(worker.ID, publish, nil)
	act(worker.ID, dispute, nil)
	review := func() error {
		status := "needs_review"
		_, err := s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &status})
		return err
	}
	if err := review(); err != nil {
		t.Fatal(err)
	}
	active := "in_progress"
	if _, err := s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &active}); err != nil {
		t.Fatal(err)
	}
	resolve := input{Action: "resolve_dispute", ID: pending.Disputes[0].ID, Revision: 1, Body: "Excluded trials", Evidence: "Paid ledger"}
	act(lead.ID, resolve, nil)
	resolve.Revision = 2
	act(worker.ID, resolve, nil)
	var resolved artifact
	act(lead.ID, resolve, &resolved)
	act(lead.ID, resolve, nil)
	act(worker.ID, list, &all)
	if len(all) != 1 || len(all[0].Versions) != 1 || len(all[0].Disputes) != 1 {
		t.Fatal(all)
	}
	a := all[0]
	d := a.Disputes[0]
	if a.Body != "Two" || a.Revision != 2 || a.Versions[0].Body != "Four" || a.Versions[0].Evidence != first.Evidence || d.Resolution != resolve.Body || d.ResolvedRevision != 2 || d.Revision != 1 || d.ResolvedBy != lead.Handle {
		t.Fatal(a)
	}

	check(review())
	state, err := s.GetTaskSwarm(ctx, org, user, true, task.ID)
	check(err)
	var seen struct {
		Revision int64 `json:"revision"`
	}
	check(json.Unmarshal(state.Review, &seen))
	act(lead.ID, input{Action: "publish_artifact", Kind: "fact", Title: "Late change", Body: "Text"}, &next)
	if _, err = s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: strPtr("done"), ReviewAction: "approve", ReviewRevision: &seen.Revision}); err == nil {
		t.Fatal("approved a superseded snapshot")
	}
}
