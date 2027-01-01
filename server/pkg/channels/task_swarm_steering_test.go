package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"guild.dev/server/pkg/channels"
)

func TestScopedSteeringAndReview(t *testing.T) {
	s, org, user, other, _, profile, ch, _ := setupTasksFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, e := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Weekly report", Status: "in_progress"})
	check(e)
	lead, e := s.EnsureIndividual(ctx, org, task.ID, profile, "")
	check(e)
	worker, e := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, Handle: "analyst", Role: "worker", SupervisorID: lead.ID, Brief: "Summarize activity"})
	check(e)
	mux := http.NewServeMux()
	caller := user
	channels.NewHandler(s, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: org, UserID: caller}, true
	}).RegisterRoutes(mux)
	post := func(path, body string, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/tasks/"+task.ID+"/"+path, bytes.NewBufferString(body)))
		if rec.Code != want {
			t.Fatalf("expected %d got %d %s", want, rec.Code, rec.Body.String())
		}
	}
	claim := func(id string) *channels.TaskSwarmMember {
		m, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, id)
		check(err)
		if !ok {
			t.Fatal("turn not claimed")
		}
		return m
	}
	finish := func(m *channels.TaskSwarmMember) {
		_, _, _, err := s.CompleteSwarmMemberTurn(ctx, org, task.ID, m.ID, "idle", "", m.TurnCount)
		check(err)
	}
	first := claim(worker.ID)
	req := `{"scope":"worker","member_id":"` + worker.ID + `","message":"Exclude trials","revision":1}`
	caller = other
	post("swarm/steer", req, 403)
	caller = user
	post("swarm/steer", req, 200)
	post("swarm/steer", req, 409)
	if _, err := s.SubmitDelegation(ctx, org, task.ID, worker.ID, first.DelegationID, "early"); err == nil {
		t.Fatal("accepted result before queued correction")
	}
	finish(first)
	_, e = s.SetTaskSwarmPaused(ctx, org, user, false, task.ID, true)
	check(e)
	_, wake, e := s.SetTaskSwarmPausedWithWakeups(ctx, org, user, false, task.ID, false)
	check(e)
	if len(wake) != 1 || wake[0].MemberID != worker.ID {
		t.Fatalf("expected only worker with queued steering to wake, got %+v", wake)
	}
	l := claim(lead.ID)
	if l.Steering != "" {
		t.Fatal("worker correction sent to lead")
	}
	finish(l)
	next := claim(worker.ID)
	if !strings.Contains(next.Steering, "Exclude trials") {
		t.Fatal(next.Steering)
	}
	_, e = s.UpdateSwarmMemberState(ctx, org, task.ID, worker.ID, "paused", "", false)
	check(e)
	_, e = s.UpdateSwarmMemberState(ctx, org, task.ID, worker.ID, "idle", "", false)
	check(e)
	next = claim(worker.ID)
	if !strings.Contains(next.Steering, "Exclude trials") {
		t.Fatal("interrupted instruction lost")
	}
	_, e = s.SubmitDelegation(ctx, org, task.ID, worker.ID, next.DelegationID, "4 paid renewals")
	check(e)
	check(s.AcknowledgeDelegation(ctx, org, task.ID, lead.ID, next.DelegationID))
	post("swarm/steer", strings.Replace(req, `"revision":1`, `"revision":4`, 1), 409)
	post("swarm/steer", `{"scope":"task","message":"Use last quarter","revision":4}`, 200)
	st, e := s.GetTaskSwarm(ctx, org, user, false, task.ID)
	check(e)
	if !json.Valid(st.Review) || !strings.Contains(string(st.Review), `"stale_since": 5`) || !strings.Contains(string(st.Review), "4 paid renewals") {
		t.Fatalf("unexpected review: %s", st.Review)
	}
	agent, e := s.GetTaskSwarmInternal(ctx, org, task.ID)
	check(e)
	if agent.Review != nil {
		t.Fatal("peer got human evidence")
	}
	status := "needs_review"
	_, e = s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &status})
	check(e)
	post("review", `{"action":"approve","revision":4}`, 409)
	post("review", `{"action":"approve","revision":5,"feedback":"Reviewed"}`, 409)
	l = claim(lead.ID)
	if !strings.Contains(l.Steering, "Use last quarter") {
		t.Fatal(l.Steering)
	}
	finish(l)
	post("review", `{"action":"approve","revision":5}`, 409)
	post("review", `{"action":"request_changes","revision":5,"assignment_id":"`+next.DelegationID+`","feedback":"Check cohort"}`, 200)
	l = claim(lead.ID)
	if !strings.Contains(l.Steering, next.DelegationID) {
		t.Fatal(l.Steering)
	}
	finish(l)
	_, e = s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: &status})
	check(e)
	post("review", `{"action":"approve","revision":6,"feedback":"Reviewed enrollment data and verified cohort."}`, 200)
}
