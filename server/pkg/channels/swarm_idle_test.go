package channels_test

import (
	"context"
	"encoding/json"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIdleControllerHandoff(t *testing.T) {
	ctx := context.Background()
	store, org, user, p1, p2, controller, exec := setupSwarmsFixture(t)
	ch, err := store.Create(ctx, org, user, "work", "Work", nil)
	if err != nil {
		t.Fatal(err)
	}
	sw, err := store.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{Label: "Analysts", Slug: "analysts", ParticipantProfileIDs: []string{p1, p2}})
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, org, user, false, ch.ID, channels.CreateTaskInput{Title: "Research", Status: "in_progress", CoordinatorProfileID: &controller, AssigneeType: strPtr("swarm"), AssigneeID: &sw.ID})
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingSwarmRunner{}
	sweep := func(want int) {
		t.Helper()
		for i := 0; i < 3; i++ {
			d := channels.NewAgentDispatcher(store, nil, runner, nil)
			if err := d.SweepSwarmIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if runner.count() != want {
			t.Fatalf("want %d wakeups, got %#v", want, runner.snapshot())
		}
	}
	member := func(id string) string {
		m, err := store.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: id})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	a, b := member(sw.ParticipantProfileIDs[0]), member(sw.ParticipantProfileIDs[1])
	claim := func(id string) int {
		m, ok, err := store.ClaimSwarmMemberForTurnWithCaller(ctx, org, task.ID, id, user, false)
		if err != nil || !ok {
			t.Fatalf("claim: %v", err)
		}
		return m.TurnCount
	}
	finish := func(id string, n int) {
		if _, _, _, err := store.CompleteSwarmMemberTurn(ctx, org, task.ID, id, "idle", "", n); err != nil {
			t.Fatal(err)
		}
	}
	sweep(0)
	x, y := claim(a), claim(b)
	finish(a, x)
	sweep(0)
	for _, post := range []channels.PostSwarmMessageInput{
		{Body: "shared result", Broadcast: true},
		{Body: "peer-only result", Targets: map[string]string{b: "peer"}},
		{Body: "private result", RecipientMemberID: b, RecipientHandle: "peer"},
	} {
		post.ProfileID = sw.ParticipantProfileIDs[0]
		post.SenderMemberID = a
		post.SenderHandle = "author"
		if _, err := store.PostSwarmMessage(ctx, org, task.ID, post); err != nil {
			t.Fatal(err)
		}
	}
	finish(b, y)
	exec("UPDATE task_swarm_members SET pending_wakeup=true WHERE id=$1", b)
	sweep(0)
	exec("UPDATE task_swarm_members SET pending_wakeup=false WHERE id=$1", b)
	exec("UPDATE channel_tasks SET swarm_paused=true WHERE id=$1", task.ID)
	sweep(0)
	exec("UPDATE channel_tasks SET swarm_paused=false WHERE id=$1", task.ID)
	sweep(1)
	first := runner.snapshot()[0]
	if !strings.Contains(first.Prompt, "shared result") || strings.Contains(first.Prompt, "private result") || strings.Contains(first.Prompt, "peer-only result") {
		t.Fatal("incorrect controller audience", first.Prompt)
	}
	if first.ProfileSlug != "code-reviewer" || first.Metadata["swarm_event"] != "swarm.idle" || first.Metadata["task_id"] != task.ID || first.Metadata["swarm_event_id"] == "" {
		t.Fatal(first)
	}
	chat := crypto.UUIDv7()
	exec("INSERT INTO chats(id,org_id,user_id,title,internal) VALUES($1,$2,$3,'Controller',true)", chat, org, user)
	exec(`INSERT INTO turn_commands(id,org_id,user_id,chat_id,profile_id,status,payload,request)
 VALUES($1,$2,$3,$4,$5,'running','{}',jsonb_build_object('metadata',jsonb_build_object('swarm_event','swarm.idle','task_id',$6::text)))`, first.Metadata["swarm_event_id"], org, user, chat, controller, task.ID)
	patch := channels.UpdateTaskPatch{ActorChatID: chat, ActorProfileID: controller, AgentInitiated: true, Status: strPtr("needs_review")}
	if _, err := store.UpdateTaskByID(ctx, org, user, false, task.ID, patch); err != nil {
		t.Fatal(err)
	}
	comments, err := store.ListTaskComments(ctx, org, user, false, task.ID)
	if err != nil || len(comments) == 0 || comments[len(comments)-1].Metadata["swarm_event_id"] != first.Metadata["swarm_event_id"] {
		t.Fatalf("missing controller decision: %v %v", err, comments)
	}
	exec("UPDATE swarm_activity SET retry_at=now(),delivered_at=NULL")
	sweep(1)
	exec("UPDATE channel_tasks SET status='done' WHERE id=$1", task.ID)
	sweep(1)
	finish(a, claim(a))
	sweep(2)
	if first.Metadata["swarm_event_id"] == runner.snapshot()[1].Metadata["swarm_event_id"] {
		t.Fatal("reused idle edge")
	}
	if _, err := store.UpdateTaskByID(ctx, org, user, false, task.ID, patch); err == nil {
		t.Fatal("accepted stale controller decision")
	}
	current, err := store.GetTaskByID(ctx, org, user, false, task.ID)
	if err != nil || current.Status != "done" {
		t.Fatal("idle changed task status", err)
	}
}

func TestStandaloneIdleEvent(t *testing.T) {
	store, org, user, p, _, _, exec := setupSwarmsFixture(t)
	ctx := context.Background()
	team, id := crypto.UUIDv7(), crypto.UUIDv7()
	exec("INSERT INTO teams(id,org_id,name) VALUES($1,$2,'Example')", team, org)
	exec("INSERT INTO team_members(team_id,user_id) VALUES($1,$2)", team, user)
	sw, err := store.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{TeamID: team, Label: "Pair", ParticipantProfileIDs: []string{p, p}})
	if err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO swarm_instances(id,swarm_id,team_id,slug,instructions,machine_pool) VALUES($1,$2,$3,'pair-1','','')", id, sw.ID, team)
	exec("INSERT INTO swarm_peers(instance_id,handle,profile_id) VALUES($1,'peer',$2)", id, p)
	mux := http.NewServeMux()
	channels.NewHandler(store, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) { return channels.Caller{OrgID: org, UserID: user}, true }).RegisterSwarmRoutes(mux)
	runner := &recordingSwarmRunner{}
	d := channels.NewAgentDispatcher(store, nil, runner, nil)
	check := func(want int) string {
		t.Helper()
		for i := 0; i < 2; i++ {
			if err := d.SweepSwarmIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, httptest.NewRequest("GET", "/api/v1/swarm-instances/"+id+"/idle", nil))
		if r.Code != want {
			t.Fatal(r.Code, r.Body.String())
		}
		var event struct{ ID string }
		if err := json.Unmarshal(r.Body.Bytes(), &event); err != nil {
			t.Fatal(err)
		}
		return event.ID
	}
	exec("UPDATE swarm_peers SET pending_by=$1", user)
	if check(200) != "" {
		t.Fatal("queued work signalled idle")
	}
	exec("UPDATE swarm_peers SET running=true,pending_by=NULL")
	if check(200) != "" {
		t.Fatal("running peer signalled idle")
	}
	exec("UPDATE swarm_peers SET running=false")
	if e := check(200); e == "" || e != check(200) || runner.count() != 0 {
		t.Fatal("expected stable standalone idle event")
	}
	exec("DELETE FROM team_members WHERE team_id=$1", team)
	check(403)
}
