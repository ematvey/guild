package channels_test

import (
	"context"
	"encoding/json"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

func TestTaskResponsibilityAndSignoff(t *testing.T) {
	s, org, creator, reader, editor, profile, ch, private := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	executor := "profile"
	task, err := s.CreateTask(ctx, org, creator, false, ch, channels.CreateTaskInput{
		Title: "Verify rollout", Status: "needs_review", OwnerUserID: &creator, ReviewerUserID: &editor,
		AssigneeType: &executor, AssigneeID: &profile,
	})
	check(err)
	if task.OwnerLabel != "Alice" || task.ReviewerLabel != "Carol" || *task.AssigneeID != profile {
		t.Fatal(task)
	}
	mine, err := s.ListVisibleTasks(ctx, org, editor, false, channels.ListTasksFilter{Mine: true})
	check(err)
	if len(mine) != 1 || mine[0].ID != task.ID {
		t.Fatalf("missing review from my tasks: %+v", mine)
	}
	update := func(user string, patch channels.UpdateTaskPatch) error {
		_, err := s.UpdateTaskByID(ctx, org, user, false, task.ID, patch)
		return err
	}
	done, active, unknown := "done", "in_progress", crypto.UUIDv7()
	for _, invalid := range []channels.UpdateTaskPatch{
		{OwnerUserID: &reader}, {ReviewerUserID: &unknown}, {ChannelID: &private},
		{Status: &done}, {Status: &active}, {Status: &done, SetReviewer: true},
		{Status: &active, ReviewAction: "request_changes", ReviewFeedback: "Wrong"},
	} {
		if update(creator, invalid) == nil {
			t.Fatalf("invalid responsibility change accepted: %+v", invalid)
		}
	}
	if update(editor, channels.UpdateTaskPatch{SetReviewer: true}) == nil {
		t.Fatal("reviewer changed their own authority")
	}
	if update(editor, channels.UpdateTaskPatch{Status: &done, ActorProfileID: profile}) == nil {
		t.Fatal("agent signed off under reviewer's identity")
	}
	check(update(creator, channels.UpdateTaskPatch{OwnerUserID: &editor}))
	updated, err := s.GetTaskByID(ctx, org, creator, false, task.ID)
	check(err)
	if *updated.AssigneeID != profile || *updated.OwnerUserID != editor || *updated.ReviewerUserID != editor {
		t.Fatal(updated)
	}
	check(update(editor, channels.UpdateTaskPatch{Status: &done}))
	var clear channels.UpdateTaskPatch
	check(json.Unmarshal([]byte(`{"owner_user_id":null,"reviewer_user_id":null}`), &clear))
	check(update(editor, clear))
	updated, err = s.GetTaskByID(ctx, org, creator, false, task.ID)
	check(err)
	if updated.OwnerUserID != nil || updated.ReviewerUserID != nil || *updated.AssigneeID != profile {
		t.Fatal(updated)
	}
}
