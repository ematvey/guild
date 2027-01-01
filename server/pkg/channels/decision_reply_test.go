package channels_test

import (
	"context"
	"errors"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

func TestDecisionReplyAcceptsOneAnswer(t *testing.T) {
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Renewals", Status: "in_progress"})
	check(err)
	lead, err := s.EnsureIndividual(ctx, org, task.ID, profile, "")
	check(err)
	worker, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, SupervisorID: lead.ID, Brief: "Check cohort"})
	check(err)
	q, err := s.AskDecision(ctx, org, task.ID, worker.ID, worker.DelegationID, "Include trials?")
	check(err)
	answer := func(id string) error {
		_, err := s.PostTaskReply(ctx, org, user, false, task.ID, "Exclude trials", q, id)
		return err
	}
	conflict := func(err error) {
		t.Helper()
		var api *channels.APIError
		if !errors.As(err, &api) || api.Status != 409 || api.Code != "decision_closed" {
			t.Fatalf("expected decision conflict, got %v", err)
		}
	}
	conflict(answer(crypto.UUIDv7()))
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- answer(worker.DelegationID) }()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	check(a)
	conflict(b)
	comments, err := s.ListTaskComments(ctx, org, user, false, task.ID)
	check(err)
	count := 0
	for _, c := range comments {
		if c.Body == "Exclude trials" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d persisted replies", count)
	}
}
