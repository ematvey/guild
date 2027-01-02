package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/migrations"
	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

type recordingSwarmRunner struct {
	mu      sync.Mutex
	calls   []swarmRunCall
	replyFn func(call swarmRunCall) channels.HeadlessRunResult
}

type swarmRunCall struct {
	ProfileSlug string
	Prompt      string
	Metadata    map[string]string
}

func (r *recordingSwarmRunner) RunProfile(_ context.Context, _, _, profileSlug, prompt string, metadata map[string]string) (channels.HeadlessRunResult, error) {
	cp := make(map[string]string, len(metadata))
	for k, v := range metadata {
		cp[k] = v
	}
	call := swarmRunCall{ProfileSlug: profileSlug, Prompt: prompt, Metadata: cp}
	r.mu.Lock()
	r.calls = append(r.calls, call)
	fn := r.replyFn
	r.mu.Unlock()
	if fn != nil {
		return fn(call), nil
	}
	return channels.HeadlessRunResult{Status: "completed", FinalText: "ack from " + metadata["swarm_handle"]}, nil
}

func (r *recordingSwarmRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *recordingSwarmRunner) snapshot() []swarmRunCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]swarmRunCall, len(r.calls))
	copy(out, r.calls)
	return out
}

func waitForCount(t *testing.T, r *recordingSwarmRunner, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if r.count() >= want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d runs; got %d", want, r.count())
}

func TestDesignATaskSwarmRosterSteeringDMsAndReview(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Optimize vLLM decoding",
		Description: "Explore attention and KV-cache speedups.",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// 1. Register Lead + 2 Workers (verifying auto-numbered handle uniqueness).
	lead, err := store.EnsureIndividual(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}
	if lead.Role != channels.SwarmRoleWorker {
		t.Fatalf("expected participant role, got %q", lead.Role)
	}

	w1, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Profile FlashAttention-3 kernel",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w1: %v", err)
	}
	w2, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker", // duplicate handle should auto-number to worker-2
		Role:      channels.SwarmRoleWorker,
		Brief:     "Test FP8 KV-cache layout",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w2: %v", err)
	}
	if w1.Handle != "worker" || w2.Handle != "worker-2" {
		t.Fatalf("unexpected handles: w1=%q w2=%q", w1.Handle, w2.Handle)
	}

	// 2. Threaded reply & peer-to-peer DM visibility filtering.
	rootComment, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:      profileID,
		SenderMemberID: w1.ID,
		SenderHandle:   w1.Handle,
		Body:           "Baseline replay: 142 tok/s.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage root: %v", err)
	}
	replyComment, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:       profileID,
		SenderMemberID:  w2.ID,
		SenderHandle:    w2.Handle,
		ParentCommentID: rootComment.ID,
		Body:            "Reproduced on gpu-2.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage reply: %v", err)
	}
	if replyComment.ParentCommentID == nil || *replyComment.ParentCommentID != rootComment.ID {
		t.Fatalf("expected parent_comment_id=%s, got %v", rootComment.ID, replyComment.ParentCommentID)
	}

	dm, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:         profileID,
		SenderMemberID:    w1.ID,
		SenderHandle:      w1.Handle,
		RecipientMemberID: w2.ID,
		RecipientHandle:   w2.Handle,
		Body:              "Skip MoE path — never executes in replay.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage dm: %v", err)
	}

	card, err := store.PostAgentTaskCommentWithSenderAndMetadata(ctx, orgID, task.ID, profileID, "Worker", w1.ID, w1.Handle, "Ready for review", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, includeDMs := range []bool{false, true} {
		items, err := store.ListTaskCommentsFiltered(ctx, orgID, aliceID, false, task.ID, includeDMs)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range items {
			if item.ID == card.ID {
				found = true
			}
			if item.ID == dm.ID || item.ID == rootComment.ID || item.ID == replyComment.ID || item.SwarmMessage {
				t.Fatalf("conversation leaked to card: %+v", item)
			}
		}
		if !found {
			t.Fatal("missing explicit card update")
		}
	}
	mux := http.NewServeMux()
	channels.NewHandler(store, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: orgID, UserID: aliceID}, true
	}).RegisterRoutes(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/comments", strings.NewReader(`{"body":"Check the baseline","swarm_message":true}`)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("%d: %s", rr.Code, rr.Body.String())
	}
	state, err := store.GetTaskSwarm(ctx, orgID, aliceID, false, task.ID)
	if err != nil || len(state.Messages) != 3 || state.Messages[0].ID != rootComment.ID || state.Messages[1].ID != replyComment.ID || state.Messages[2].Body != "Check the baseline" || !state.Messages[2].SwarmMessage {
		t.Fatalf("public conversation: %+v %v", state.Messages, err)
	}
	if _, err := store.PostTaskCommentThreaded(ctx, orgID, aliceID, false, task.ID, "wrong surface", rootComment.ID); err == nil {
		t.Fatal("card reply accepted a swarm parent")
	}

	// 3. Human steering: plain message wakes the team; @worker-2 wakes ONLY worker-2.
	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	plainHuman, err := store.PostTaskComment(ctx, orgID, aliceID, false, task.ID, "Keep p99 latency under 15ms.")
	if err != nil {
		t.Fatalf("PostTaskComment plain: %v", err)
	}
	dispatcher.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{
		OrgID:        orgID,
		TaskID:       task.ID,
		CallerUserID: aliceID,
		Comment:      plainHuman,
	})
	waitForCount(t, runner, 3)
	seen := map[string]bool{}
	for _, c := range runner.snapshot() {
		seen[c.Metadata["swarm_handle"]] = true
	}
	if !seen[lead.Handle] || !seen[w1.Handle] || !seen[w2.Handle] {
		t.Fatalf("missing participants %v", seen)
	}
	targetedHuman, err := store.PostTaskComment(ctx, orgID, aliceID, false, task.ID, "@worker-2 try FP8 on attention projection.")
	if err != nil {
		t.Fatalf("PostTaskComment targeted: %v", err)
	}
	dispatcher.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{
		OrgID:        orgID,
		TaskID:       task.ID,
		CallerUserID: aliceID,
		Comment:      targetedHuman,
	})
	waitForCount(t, runner, 4)
	if got := runner.snapshot()[3].Metadata["swarm_handle"]; got != "worker-2" {
		t.Fatalf("expected @worker-2 steering to wake worker-2, got %q", got)
	}

	// 4. Peer DM wake: DM from w1 -> w2 wakes ONLY w2.
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, dm)
	waitForCount(t, runner, 5)
	if got := runner.snapshot()[4].Metadata["swarm_handle"]; got != "worker-2" {
		t.Fatalf("expected peer DM to wake worker-2, got %q", got)
	}

	// 5. Pause swarm blocks dispatches; HTTP review endpoint handles request_changes & approve.
	if _, err := store.SetTaskSwarmPaused(ctx, orgID, aliceID, false, task.ID, true); err != nil {
		t.Fatalf("SetTaskSwarmPaused: %v", err)
	}
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, dm)
	time.Sleep(80 * time.Millisecond)
	if runner.count() != 5 {
		t.Fatalf("expected paused swarm to skip dispatch, got %d runs", runner.count())
	}
	if _, err := store.SetTaskSwarmPaused(ctx, orgID, aliceID, false, task.ID, false); err != nil {
		t.Fatalf("resume swarm: %v", err)
	}

	mux = http.NewServeMux()
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) {
			return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}, true
		},
	).WithSwarmDispatcher(dispatcher).WithTaskCommentTrigger(dispatcher.TaskCommentTrigger())
	h.RegisterRoutes(mux)

	// Move task to needs_review then request_changes -> moves to in_progress & wakes the team.
	needsReview := "needs_review"
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{Status: &needsReview}); err != nil {
		t.Fatalf("set needs_review: %v", err)
	}
	reqBody, _ := json.Marshal(map[string]any{"action": "request_changes", "feedback": "Add p99 latency table."})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/review", bytes.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("review request_changes status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitForCount(t, runner, 8)
	got := map[string]bool{}
	for _, call := range runner.snapshot()[5:] {
		got[call.Metadata["swarm_handle"]] = true
	}
	if !got[lead.Handle] || !got[w1.Handle] || !got[w2.Handle] {
		t.Fatalf("review did not reach peers: %v", got)
	}

	// Approve -> moves task to done without retiring the team.
	approveBody, _ := json.Marshal(map[string]any{"action": "approve"})
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/review", bytes.NewReader(approveBody)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("review approve status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	swarmState, err := store.GetTaskSwarm(ctx, orgID, aliceID, false, task.ID)
	if err != nil {
		t.Fatalf("GetTaskSwarm: %v", err)
	}
	for _, m := range swarmState.Members {
		if m.Status == channels.SwarmStatusDone {
			t.Fatalf("approval retired member %s, got %q", m.Handle, m.Status)
		}
	}
}

func TestExplicitSwarmDelivery(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Targeted delivery",
		Description: "Only explicit recipients receive tool posts.",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	lead, err := store.EnsureIndividual(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}
	w1, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker",
		Role:      channels.SwarmRoleWorker,
		Brief:     "First worker",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w1: %v", err)
	}
	w2, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker", // auto-numbered to worker-2
		Role:      channels.SwarmRoleWorker,
		Brief:     "Second worker",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w2: %v", err)
	}
	if w1.Handle != "worker" || w2.Handle != "worker-2" {
		t.Fatalf("unexpected handles: w1=%q w2=%q", w1.Handle, w2.Handle)
	}

	msg, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{SenderMemberID: lead.ID, SenderHandle: lead.Handle, ProfileID: profileID, Body: "Check with @worker-2 later", Targets: map[string]string{w1.ID: w1.Handle}})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []channels.TaskSwarmMember{lead, w1, w2} {
		want := m.ID != w2.ID
		check := func(items []channels.TaskComment, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if item.ID == msg.ID {
					if !want {
						t.Fatal("unaddressed member received post")
					}
					return
				}
			}
			if want {
				t.Fatal("missing targeted message")
			}
		}
		for _, dm := range []bool{false, true} {
			for _, parent := range []string{"", msg.ID} {
				check(store.ListSwarmMessagesInternal(ctx, orgID, task.ID, parent, m.ID, dm, 20))
			}
		}
		batch, _, e := store.ListSwarmMessagesAfterInternal(ctx, orgID, task.ID, m.ID, time.Unix(0, 0), 20)
		check(batch, e)
	}
	state, err := store.GetTaskSwarm(ctx, orgID, aliceID, false, task.ID)
	if err != nil || len(state.Messages) != 1 || strings.Join(state.Messages[0].AddressedHandles, ",") != w1.Handle {
		t.Fatalf("human snapshot: %v %v", state.Messages, err)
	}
	mux := http.NewServeMux()
	channels.NewHandler(store, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: orgID, UserID: aliceID}, true
	}).RegisterRoutes(mux)
	for _, body := range []string{"@worker-2 why is the task still open?", "worker-2 why is the task still open?"} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/comments", strings.NewReader(`{"body":"`+body+`","swarm_message":true}`)))
		if rr.Code != http.StatusCreated {
			t.Fatal(rr.Body.String())
		}
	}
	state, err = store.GetTaskSwarm(ctx, orgID, aliceID, false, task.ID)
	if err != nil || len(state.Messages) != 3 || strings.Join(state.Messages[1].AddressedHandles, ",") != w2.Handle || state.Messages[2].Metadata["swarm_broadcast"] != true {
		t.Fatalf("human routing: %v %v", state.Messages, err)
	}
	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, msg)
	waitForCount(t, runner, 1)
	if got := runner.snapshot()[0].Metadata["swarm_handle"]; got != w1.Handle {
		t.Fatalf("unexpected wake %s", got)
	}
}

func TestHumanGroupReplyOrSilence(t *testing.T) {
	store, org, user, _, _, profile, channel, _ := setupTasksFixture(t)
	ctx := context.Background()
	task, err := store.CreateTask(ctx, org, user, false, channel, channels.CreateTaskInput{Title: "Review", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"team-lead-1", "team-builder-1"} {
		if _, err := store.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, Handle: name, Role: channels.SwarmRoleWorker}); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	channels.NewHandler(store, func(h http.Handler) http.Handler { return h }, func(context.Context) (channels.Caller, bool) { return channels.Caller{OrgID: org, UserID: user}, true }).RegisterRoutes(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/comments", strings.NewReader(`{"body":"lead why is this open?","swarm_message":true}`)))
	if rr.Code != http.StatusCreated {
		t.Fatal(rr.Body.String())
	}
	state, err := store.GetTaskSwarm(ctx, org, user, false, task.ID)
	if err != nil || len(state.Messages) != 1 {
		t.Fatal(err)
	}
	runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
		answer := "NO_REPLY"
		if call.Metadata["swarm_handle"] == "team-lead-1" {
			answer = "Waiting for verification."
		}
		return channels.HeadlessRunResult{Status: "completed", FinalText: answer}
	}}
	d := channels.NewAgentDispatcher(store, nil, runner, nil)
	d.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{OrgID: org, TaskID: task.ID, CallerUserID: user, Comment: state.Messages[0]})
	waitForCount(t, runner, 2)
	for _, call := range runner.snapshot() {
		if !strings.Contains(call.Prompt, "Audience: Everyone") || !strings.Contains(call.Prompt, "You: @"+call.Metadata["swarm_handle"]) || strings.Count(call.Prompt, "lead why is this open?") != 1 {
			t.Fatalf("wrong shared context: %s", call.Prompt)
		}
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		state, err = store.GetTaskSwarm(ctx, org, user, false, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Messages) == 2 && state.Messages[1].Body == "Waiting for verification." && state.Members[0].Status != "working" && state.Members[1].Status != "working" {
			return
		}
	}
	t.Fatalf("unexpected conversation: %+v", state.Messages)
}

func TestWakeSwarmPeersIgnoresCodeMentionsAndRespectsMessagesInAnyColumn(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Verify swarm peer wakeup guards",
		Description: "Only real mentions and DMs wake peers.",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	lead, err := store.EnsureIndividual(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}
	w1, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker",
		Role:      channels.SwarmRoleWorker,
		Brief:     "First worker",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w1: %v", err)
	}
	w2, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker", // auto-numbered to worker-2
		Role:      channels.SwarmRoleWorker,
		Brief:     "Second worker",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w2: %v", err)
	}
	if w1.Handle != "worker" || w2.Handle != "worker-2" {
		t.Fatalf("unexpected handles: w1=%q w2=%q", w1.Handle, w2.Handle)
	}

	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	// 1. Backtick-quoted `@worker-2` in a narrative board post must NOT wake worker-2.
	quotedInline, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:      profileID,
		SenderMemberID: lead.ID,
		SenderHandle:   lead.Handle,
		Body:           "Summary: `@worker-2` reported Branch B completed with 142 tok/s.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage quotedInline: %v", err)
	}
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, quotedInline)

	// Fenced code block containing @worker-2 must also NOT wake worker-2.
	quotedFence, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:      profileID,
		SenderMemberID: lead.ID,
		SenderHandle:   lead.Handle,
		Body:           "Logs:\n```\n@worker-2 finished run\n```\nNo further action needed.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage quotedFence: %v", err)
	}
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, quotedFence)

	time.Sleep(100 * time.Millisecond)
	if got := runner.count(); got != 0 {
		t.Fatalf("expected backtick/fenced @worker-2 mentions not to wake peers, got %d runs", got)
	}

	// 2. Unquoted @worker-2 DOES wake worker-2.
	directMention, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:      profileID,
		SenderMemberID: lead.ID,
		SenderHandle:   lead.Handle,
		Body:           "@worker-2 please check the FP8 kernel results.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage directMention: %v", err)
	}
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, directMention)
	waitForCount(t, runner, 1)
	if got := runner.snapshot()[0].Metadata["swarm_handle"]; got != "worker-2" {
		t.Fatalf("expected unquoted @worker-2 to wake worker-2, got %q", got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m, lerr := store.LookupSwarmMemberByID(ctx, orgID, task.ID, w2.ID)
		lm, lerr2 := store.LookupSwarmMemberByID(ctx, orgID, task.ID, lead.ID)
		if lerr == nil && m != nil && m.Status == channels.SwarmStatusIdle &&
			lerr2 == nil && lm != nil && lm.Status == channels.SwarmStatusIdle {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	expectWorker := func(msg channels.TaskComment) {
		t.Helper()
		before := runner.count()
		dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, msg)
		waitForCount(t, runner, before+1)
		if got := runner.snapshot()[before].Metadata["swarm_handle"]; got != w2.Handle {
			t.Fatalf("expected worker, got %s", got)
		}
	}

	// Public mentions and DMs still reach the worker without waking unrelated peers.
	for _, column := range []string{"blocked", "done"} {
		st := column
		if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{Status: &st}); err != nil {
			t.Fatalf("set status=%s: %v", column, err)
		}

		pubMsg, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
			ProfileID:      profileID,
			SenderMemberID: lead.ID,
			SenderHandle:   lead.Handle,
			Body:           "@worker-2 please double check after " + column,
		})
		if err != nil {
			t.Fatalf("PostSwarmMessage (%s): %v", column, err)
		}
		expectWorker(pubMsg)

		dmMsg, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
			ProfileID:         profileID,
			SenderMemberID:    lead.ID,
			SenderHandle:      lead.Handle,
			RecipientMemberID: w2.ID,
			RecipientHandle:   w2.Handle,
			Body:              "DM on " + column + " task",
		})
		if err != nil {
			t.Fatalf("PostSwarmMessage DM (%s): %v", column, err)
		}
		expectWorker(dmMsg)
	}
}

func TestMemberHandleDistinctFromSwarmInstanceSlug(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	store.SetTaskAutoDispatcher(dispatcher.AutoDispatcher())

	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "research-swarm",
		Label:                 "Research Swarm",
		Description:           "Research coordination swarm.",
		ParticipantProfileIDs: []string{profileID, taskParticipantID},
		MaxTurns:              20,
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:        "Benchmark attention kernels",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   strPtr(swarm.Slug),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if task.SwarmInstanceSlug != "research-swarm-1" {
		t.Fatalf("expected task swarm_instance_slug=research-swarm-1, got %q", task.SwarmInstanceSlug)
	}

	waitForCount(t, runner, 2)
	var call swarmRunCall
	for _, c := range runner.snapshot() {
		if c.Metadata["swarm_handle"] == "research-agent-1" {
			call = c
		}
	}
	if call.Metadata["swarm_instance_slug"] != "research-swarm-1" {
		t.Fatalf("expected metadata swarm_instance_slug=research-swarm-1, got %q", call.Metadata["swarm_instance_slug"])
	}
	if call.Metadata["swarm_handle"] == "research-swarm-1" {
		t.Fatalf("lead swarm_handle must not be tagged as swarm_instance_slug %q", call.Metadata["swarm_handle"])
	}
	if !strings.Contains(call.Prompt, "Swarm Instance: research-swarm-1") {
		t.Errorf("prompt missing Swarm Instance line:\n%s", call.Prompt)
	}
	if !strings.Contains(call.Prompt, "You are @"+call.Metadata["swarm_handle"]) {
		t.Errorf("prompt missing Your Lead Handle line:\n%s", call.Prompt)
	}

	state, err := store.GetTaskSwarmInternal(ctx, orgID, task.ID)
	if err != nil {
		t.Fatalf("GetTaskSwarmInternal: %v", err)
	}
	if len(state.Members) != 2 || state.Members[0].Role != channels.SwarmRoleWorker {
		t.Fatalf("expected two participants, got %+v", state.Members)
	}
	if state.Members[0].Handle == "research-swarm-1" {
		t.Fatalf("task_swarm_members.handle must not equal swarm_instance_slug (%q)", state.Members[0].Handle)
	}
	wantHandle := state.Members[0].ProfileSlug + "-1"
	if state.Members[0].Handle != wantHandle {
		t.Fatalf("expected task-local lead handle=%q, got %q", wantHandle, state.Members[0].Handle)
	}
	if call.Metadata["swarm_handle"] != wantHandle {
		t.Fatalf("expected metadata swarm_handle=%q, got %q", wantHandle, call.Metadata["swarm_handle"])
	}
}

func TestSwarmConcurrencyCASAndPendingWakeup(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:  "Verify atomic CAS and pending_wakeup coalescing",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	lead, err := store.EnsureIndividual(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	active := 0
	maxConcurrent := 0
	turnCount := 0
	runner := &recordingSwarmRunner{
		replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
			mu.Lock()
			active++
			if active > maxConcurrent {
				maxConcurrent = active
			}
			turnCount++
			curTurn := turnCount
			mu.Unlock()

			if curTurn == 1 {
				close(firstStarted)
				<-releaseFirst
			}

			mu.Lock()
			active--
			mu.Unlock()
			return channels.HeadlessRunResult{Status: "completed", FinalText: "turn done"}
		},
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	// Launch first turn on Lead.
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
			OrgID:          orgID,
			TaskID:         task.ID,
			MemberID:       lead.ID,
			CallerUserID:   aliceID,
			TriggerSummary: "First wakeup",
			PostFinalText:  false,
		})
	}()
	<-firstStarted

	// While Lead is working, send two concurrent wakeups: neither may double-dispatch;
	// instead they coalesce into pending_wakeup = true.
	var wg sync.WaitGroup
	for _, note := range []string{"Second wakeup while busy", "Third wakeup while busy"} {
		wg.Add(1)
		go func(summary string) {
			defer wg.Done()
			dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
				OrgID:          orgID,
				TaskID:         task.ID,
				MemberID:       lead.ID,
				CallerUserID:   aliceID,
				TriggerSummary: summary,
				PostFinalText:  false,
			})
		}(note)
	}
	wg.Wait()

	mBusy, err := store.LookupSwarmMemberByID(ctx, orgID, task.ID, lead.ID)
	if err != nil || mBusy == nil {
		t.Fatalf("LookupSwarmMemberByID: %v", err)
	}
	if !mBusy.PendingWakeup {
		t.Fatalf("expected pending_wakeup=true while Lead is working")
	}
	if runner.count() != 1 {
		t.Fatalf("expected exactly 1 active run while busy, got %d", runner.count())
	}

	// Release the first turn -> Lead completes and immediately dispatches the coalesced queued wakeup!
	close(releaseFirst)
	<-done1
	waitForCount(t, runner, 2)

	mu.Lock()
	gotMaxConcurrent := maxConcurrent
	mu.Unlock()
	if gotMaxConcurrent != 1 {
		t.Fatalf("expected maxConcurrent=1 (atomic CAS), got %d", gotMaxConcurrent)
	}
	secondCall := runner.snapshot()[1]
	if !strings.Contains(secondCall.Prompt, "Second wakeup while busy") && !strings.Contains(secondCall.Prompt, "Third wakeup while busy") {
		t.Fatalf("expected coalesced trigger note in queued wakeup prompt, got:\n%s", secondCall.Prompt)
	}
}

func TestParallelPeersShareProfileWithoutImplicitWakeup(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:  "Parallel workers sharing profile",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	lead, err := store.EnsureIndividual(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}
	w1, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker-a",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Branch A",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w1: %v", err)
	}
	w2, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker-b",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Branch B",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w2: %v", err)
	}

	// Worker A explicitly calls PostSwarmMessage (simulating task_swarm_post without @lead).
	// Worker B relies on PostFinalText auto-post. Both share the same profileID!
	runner := &recordingSwarmRunner{
		replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
			switch call.Metadata["swarm_handle"] {
			case "worker-a":
				_, _ = store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
					ProfileID:      profileID,
					SenderMemberID: w1.ID,
					SenderHandle:   w1.Handle,
					Body:           "Branch A posted via task_swarm_post",
				})
				return channels.HeadlessRunResult{Status: "completed", FinalText: "Branch A final text"}
			case "worker-b":
				return channels.HeadlessRunResult{Status: "completed", FinalText: "Branch B final text"}
			default:
				return channels.HeadlessRunResult{Status: "completed", FinalText: "Lead reviewed"}
			}
		},
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	// Run Worker A first (posts via task_swarm_post without @lead)
	dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
		OrgID:          orgID,
		TaskID:         task.ID,
		MemberID:       w1.ID,
		CallerUserID:   aliceID,
		TriggerSummary: "Run branch A",
		PostFinalText:  true,
	})
	if len(runner.snapshot()) != 1 || runner.snapshot()[0].Metadata["swarm_member_id"] == lead.ID {
		t.Fatal("unexpected supervisor wakeup")
	}

	// Run Worker B (same profileID as Worker A) -> Worker A's comment MUST NOT silence Worker B's PostFinalText!
	dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
		OrgID:          orgID,
		TaskID:         task.ID,
		MemberID:       w2.ID,
		CallerUserID:   aliceID,
		TriggerSummary: "Run branch B",
		PostFinalText:  true,
	})
	waitForCount(t, runner, 2)

	commentsState, err := store.GetTaskSwarm(ctx, orgID, aliceID, false, task.ID)
	comments := commentsState.Messages
	if err != nil {
		t.Fatalf("ListTaskComments: %v", err)
	}
	foundB := false
	for _, c := range comments {
		if strings.Contains(c.Body, "Branch B final text") && c.SenderMemberID != nil && *c.SenderMemberID == w2.ID {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("expected Worker B final text to be auto-posted (not silenced by Worker A sharing profileID); comments=%+v", comments)
	}
}

func TestTaskUpdatedAtBumpsAndManualSwarmRunAndBoardIDFilter(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	board, err := store.CreateBoard(ctx, orgID, aliceID, channels.CreateBoardInput{
		BoardKey: "SWM",
		Name:     "Swarm Ops",
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "ops-swarm",
		Label:                 "Ops Swarm",
		Description:           "Ops execution swarm.",
		ParticipantProfileIDs: []string{profileID, taskParticipantID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		BoardID:      &board.ID,
		Title:        "Verify manual swarm run and updated_at bumps",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   strPtr(swarm.ID),
		Status:       "queued",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	otherTask, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title: "Unrelated task without board",
	})
	if err != nil {
		t.Fatalf("CreateTask otherTask: %v", err)
	}

	// Verify updated_at bumps on comment, swarm post, add member, fail working, retire, and record event.
	getUpdatedAt := func() time.Time {
		t.Helper()
		cur, err := store.GetTaskByID(ctx, orgID, aliceID, true, task.ID)
		if err != nil {
			t.Fatalf("GetTaskByID: %v", err)
		}
		return cur.UpdatedAt
	}
	prev := getUpdatedAt()
	time.Sleep(5 * time.Millisecond)
	if _, err := store.PostTaskCommentThreaded(ctx, orgID, aliceID, true, task.ID, "Human comment", ""); err != nil {
		t.Fatalf("PostTaskCommentThreaded: %v", err)
	}
	if cur := getUpdatedAt(); !cur.After(prev) {
		t.Fatalf("expected PostTaskCommentThreaded to bump updated_at: prev=%v cur=%v", prev, cur)
	} else {
		prev = cur
	}
	time.Sleep(5 * time.Millisecond)
	w, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "bump-worker",
		Role:      channels.SwarmRoleWorker,
	})
	if err != nil {
		t.Fatalf("AddSwarmMember: %v", err)
	}
	if cur := getUpdatedAt(); !cur.After(prev) {
		t.Fatalf("expected AddSwarmMember to bump updated_at: prev=%v cur=%v", prev, cur)
	} else {
		prev = cur
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:      profileID,
		SenderMemberID: w.ID,
		SenderHandle:   w.Handle,
		Body:           "Swarm update",
	}); err != nil {
		t.Fatalf("PostSwarmMessage: %v", err)
	}
	if cur := getUpdatedAt(); !cur.After(prev) {
		t.Fatalf("expected PostSwarmMessage to bump updated_at: prev=%v cur=%v", prev, cur)
	} else {
		prev = cur
	}
	time.Sleep(5 * time.Millisecond)
	store.RecordTaskEvent(ctx, orgID, task.ID, &aliceID, nil, "", "recorded custom event")
	if cur := getUpdatedAt(); !cur.After(prev) {
		t.Fatalf("expected RecordTaskEvent to bump updated_at: prev=%v cur=%v", prev, cur)
	}

	// Verify HTTP GET /api/v1/tasks?board_id=... and manual POST /run on assignee_type=swarm.
	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	mux := http.NewServeMux()
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) {
			return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: true}, true
		},
	).WithTaskRunner(dispatcher.TaskRunner()).WithSwarmDispatcher(dispatcher)
	h.RegisterRoutes(mux)

	// Valid board_id UUID returns only tasks on that board.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tasks?board_id="+board.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks?board_id=uuid status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Tasks []channels.ChannelTask `json:"tasks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode tasks: %v", err)
	}
	if len(listResp.Tasks) != 1 || listResp.Tasks[0].ID != task.ID || listResp.Tasks[0].ID == otherTask.ID {
		t.Fatalf("expected only board task %s, got %+v", task.ID, listResp.Tasks)
	}

	// Invalid board_id returns 400.
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/api/v1/tasks?board_id=NO_SUCH_BOARD", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid board_id, got %d body=%s", recBad.Code, recBad.Body.String())
	}

	// Manual run on swarm-assigned task dispatches via Swarm Lead flow.
	recRun := httptest.NewRecorder()
	mux.ServeHTTP(recRun, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/run", nil))
	if recRun.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/tasks/%s/run status=%d body=%s", task.ID, recRun.Code, recRun.Body.String())
	}
	waitForCount(t, runner, 1)
	if got := runner.snapshot()[0].Metadata["source"]; got != "task_swarm" {
		t.Fatalf("expected manual swarm run to use task_swarm flow, got source=%q", got)
	}
}

func TestSwarmLeadTurnEndCommentStampsSenderMemberIDAndDoesNotSuppressSameProfileWorker(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:  "Lead and same-profile worker overlap",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	lead, err := store.EnsureIndividual(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}
	worker, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "same-prof-worker",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Run deep benchmark",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember: %v", err)
	}

	workerStarted := make(chan struct{})
	allowWorkerFinish := make(chan struct{})
	var leadCalls int

	runner := &recordingSwarmRunner{
		replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
			switch call.Metadata["swarm_handle"] {
			case lead.Handle:
				leadCalls++
				if leadCalls == 1 {
					// Wait until the same-profile worker has started so Lead finishes AFTER worker.runStartedAt.
					<-workerStarted
					return channels.HeadlessRunResult{Status: "completed", FinalText: "Lead initial kickoff summary."}
				}
				return channels.HeadlessRunResult{Status: "completed", FinalText: "Lead follow-up acknowledgment."}
			case worker.Handle:
				close(workerStarted)
				<-allowWorkerFinish
				return channels.HeadlessRunResult{Status: "completed", FinalText: "Worker final benchmark findings."}
			default:
				return channels.HeadlessRunResult{Status: "completed", FinalText: "ok"}
			}
		},
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	leadDone := make(chan struct{})
	go func() {
		defer close(leadDone)
		dispatcher.HandleTaskRun(ctx, channels.TaskRunEvent{
			OrgID:         orgID,
			CallerUserID:  aliceID,
			CallerIsAdmin: true,
			Task:          *task,
			Profile: channels.ProfileCandidate{
				ID:    profileID,
				Slug:  "worker",
				Label: "Worker",
			},
		})
	}()

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
			OrgID:          orgID,
			TaskID:         task.ID,
			MemberID:       worker.ID,
			CallerUserID:   aliceID,
			CallerIsAdmin:  true,
			TriggerSummary: "Run deep benchmark",
			PostFinalText:  true,
		})
	}()

	// Wait for Lead's initial turn to complete and post its turn-end comment while worker is still running.
	select {
	case <-leadDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Lead HandleTaskRun to finish")
	}

	// Verify Lead's turn-end comment carries sender_member_id=lead.ID and sender_handle=lead.Handle.
	commentsAfterLeadState, err := store.GetTaskSwarm(ctx, orgID, aliceID, true, task.ID)
	commentsAfterLead := commentsAfterLeadState.Messages
	if err != nil {
		t.Fatalf("ListTaskComments after lead: %v", err)
	}
	foundLeadComment := false
	for _, c := range commentsAfterLead {
		if strings.Contains(c.Body, "Lead initial kickoff summary.") {
			if c.SenderMemberID == nil || *c.SenderMemberID != lead.ID {
				t.Fatalf("expected Lead turn-end comment to carry sender_member_id=%s, got %+v", lead.ID, c)
			}
			if c.SenderHandle != lead.Handle {
				t.Fatalf("expected Lead turn-end comment to carry sender_handle=%q, got %q", lead.Handle, c.SenderHandle)
			}
			foundLeadComment = true
		}
	}
	if !foundLeadComment {
		t.Fatalf("expected Lead turn-end comment to be posted; comments=%+v", commentsAfterLead)
	}

	// Now let the same-profile worker finish; its PostFinalText MUST NOT be suppressed by Lead's comment!
	close(allowWorkerFinish)
	select {
	case <-workerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for same-profile worker to finish")
	}

	commentsFinalState, err := store.GetTaskSwarm(ctx, orgID, aliceID, true, task.ID)
	commentsFinal := commentsFinalState.Messages
	if err != nil {
		t.Fatalf("ListTaskComments final: %v", err)
	}
	foundWorkerComment := false
	for _, c := range commentsFinal {
		if strings.Contains(c.Body, "Worker final benchmark findings.") && c.SenderMemberID != nil && *c.SenderMemberID == worker.ID {
			foundWorkerComment = true
		}
	}
	if !foundWorkerComment {
		t.Fatalf("expected same-profile worker PostFinalText to be posted (not suppressed by Lead's turn-end comment); comments=%+v", commentsFinal)
	}
}

func TestAddTaskSwarmMemberEnforcesProfileAllowedTeams(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	restrictedProfileID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'admin@example.com', 'hash', 'admin', 'Admin')`, []any{adminID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'Bob')`, []any{bobID, orgID}},
		{`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, []any{teamID, orgID}},
		{`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, []any{teamID, aliceID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams) VALUES ($1, $2, 'eng-only', 'Engineering Only', $3, ARRAY['Engineering'])`, []any{restrictedProfileID, orgID, harnessID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.sql, err)
		}
	}

	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "shared-swarm", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}
	task, err := store.CreateTask(ctx, orgID, aliceID, false, ch.ID, channels.CreateTaskInput{
		Title: "Team-restricted profile test",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	var activeCaller channels.Caller
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return activeCaller, true },
	)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	postMember := func(caller channels.Caller, payload map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		activeCaller = caller
		raw, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/swarm/members", bytes.NewReader(raw)))
		return rec
	}

	bobCaller := channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	aliceCaller := channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	adminCaller := channels.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}

	// Non-admin Bob (not in Engineering) gets 403 Forbidden by profile_id and by profile_slug.
	if rec := postMember(bobCaller, map[string]any{"profile_id": restrictedProfileID, "start": false}); rec.Code != http.StatusForbidden {
		t.Fatalf("Bob add restricted profile by ID: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postMember(bobCaller, map[string]any{"profile_slug": "eng-only", "start": false}); rec.Code != http.StatusForbidden {
		t.Fatalf("Bob add restricted profile by slug: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Authorized Engineering team member Alice succeeds.
	if rec := postMember(aliceCaller, map[string]any{"profile_id": restrictedProfileID, "handle": "alice-eng", "start": false}); rec.Code != http.StatusCreated {
		t.Fatalf("Alice add restricted profile: expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Org Admin succeeds.
	if rec := postMember(adminCaller, map[string]any{"profile_slug": "eng-only", "handle": "admin-eng", "start": false}); rec.Code != http.StatusCreated {
		t.Fatalf("Admin add restricted profile: expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSwarmCancellationAfterRetirement(t *testing.T) {
	for _, status := range []string{"paused", "done", "working"} {
		t.Run(status, func(t *testing.T) {
			s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
			ctx := context.Background()
			task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Report", Status: "in_progress"})
			if err != nil {
				t.Fatal(err)
			}
			lead, err := s.EnsureIndividual(ctx, org, task.ID, profile, "")
			if err != nil {
				t.Fatal(err)
			}
			runner := &recordingSwarmRunner{replyFn: func(swarmRunCall) channels.HeadlessRunResult {
				if status != "working" {
					if _, err := s.UpdateSwarmMemberState(ctx, org, task.ID, lead.ID, status, "", false); err != nil {
						t.Fatal(err)
					}
				}
				return channels.HeadlessRunResult{Status: "cancelled", ErrorMessage: "run interrupted"}
			}}
			channels.NewAgentDispatcher(s, nil, runner, nil).DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{OrgID: org, TaskID: task.ID, MemberID: lead.ID, CallerUserID: user})
			timeline, err := s.ListTaskComments(ctx, org, user, false, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			failed := false
			for _, item := range timeline {
				if strings.Contains(item.Body, "failed:") {
					failed = true
				}
			}
			if runner.count() != 1 || failed != (status == "working") {
				t.Fatalf("runs=%d failure event=%v", runner.count(), failed)
			}
		})
	}
}

func TestInitialPeerCancellationAfterRetirement(t *testing.T) {
	for _, status := range []string{"paused", "done", "working"} {
		t.Run(status, func(t *testing.T) {
			s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
			ctx := context.Background()
			swarm, err := s.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{Slug: "review-team", Label: "Review team", ParticipantProfileIDs: []string{profile, taskParticipantID}})
			if err != nil {
				t.Fatal(err)
			}
			task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Report", Status: "in_progress", AssigneeType: strPtr("swarm"), AssigneeID: &swarm.ID})
			if err != nil {
				t.Fatal(err)
			}
			runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
				if call.Metadata["swarm_handle"] == "participant-1" {
					if _, err := s.UpdateSwarmMemberState(ctx, org, task.ID, call.Metadata["swarm_member_id"], "paused", "", false); err != nil {
						t.Error(err)
					}
					return channels.HeadlessRunResult{Status: "cancelled"}
				}
				if status != "working" {
					if _, err := s.UpdateSwarmMemberState(ctx, org, task.ID, call.Metadata["swarm_member_id"], status, "", false); err != nil {
						t.Fatal(err)
					}
				}
				return channels.HeadlessRunResult{Status: "cancelled", ErrorMessage: "run interrupted"}
			}}
			channels.NewAgentDispatcher(s, nil, runner, nil).DispatchRoster(ctx, channels.TaskRunEvent{OrgID: org, CallerUserID: user, ChannelID: ch, Task: *task, Profile: channels.ProfileCandidate{ID: profile, Slug: "lead"}}, *swarm)
			waitForCount(t, runner, 2)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				st, _ := s.GetTaskSwarmInternal(ctx, org, task.ID)
				if len(st.Members) == 2 && st.Members[0].Status != "working" && st.Members[1].Status != "working" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			comments, err := s.ListTaskComments(ctx, org, user, false, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			failed := false
			for _, comment := range comments {
				if strings.Contains(comment.Body, "run interrupted") {
					failed = true
				}
			}
			if runner.count() != 2 || failed != (status == "working") {
				t.Fatalf("runs=%d failure event=%v", runner.count(), failed)
			}
		})
	}
}

func TestTaskCommentWakesFinishedParticipantInAnyColumn(t *testing.T) {
	for _, column := range []string{"blocked", "done", "cancelled", "in_progress"} {
		for _, route := range []string{"direct", "recovery"} {
			t.Run(column+"/"+route, func(t *testing.T) { testTaskComment(t, route, column) })
		}
	}
}
func testTaskComment(t *testing.T, route, column string) {
	ctx := context.Background()
	s, org, user, _, _, profile, ch, _ := setupTasksFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.CreateTask(ctx, org, user, false, ch, channels.CreateTaskInput{Title: "Inspect resources", Status: "in_progress"})
	check(err)
	lead, err := s.EnsureIndividual(ctx, org, task.ID, profile, "")
	check(err)
	_, err = s.UpdateTaskByID(ctx, org, user, false, task.ID, channels.UpdateTaskPatch{Status: strPtr(column)})
	check(err)
	_, err = s.UpdateSwarmMemberState(ctx, org, task.ID, lead.ID, "done", "", false)
	check(err)
	if _, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, lead.ID); err != nil || ok {
		t.Fatalf("automatic claim: %v %v", ok, err)
	}
	comment, err := s.PostTaskComment(ctx, org, user, false, task.ID, "What did you find?")
	check(err)
	runner := &recordingSwarmRunner{}
	d := channels.NewAgentDispatcher(s, nil, runner, nil)
	if route == "direct" {
		d.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{OrgID: org, TaskID: task.ID, CallerUserID: user, Comment: comment})
	} else {
		monitor := channels.NewSwarmMonitor(s, channels.RunProbeFunc(nil), d, nil).WithGraceWindow(0)
		_, err = monitor.SweepOnce(ctx)
		check(err)
	}
	waitForCount(t, runner, 1)
	call := runner.snapshot()[0]
	if call.Metadata["swarm_handle"] != lead.Handle || !strings.Contains(call.Prompt, comment.Body) {
		t.Fatal("lead did not receive request")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		items, err := s.ListTaskComments(ctx, org, user, false, task.ID)
		check(err)
		if len(items) > 0 && items[len(items)-1].AuthorProfileID != nil && strings.Contains(items[len(items)-1].Body, "ack from") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no reply on individual task card")
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{OrgID: org, TaskID: task.ID, MemberID: lead.ID, CallerUserID: user, TriggerMessage: &comment})
	if runner.count() != 1 {
		t.Fatal("duplicate delivery")
	}
	current, err := s.GetTaskByID(ctx, org, user, false, task.ID)
	check(err)
	if current.Status != column {
		t.Fatal("comment reopened task")
	}
}

func TestLivePeerMessagesReachActiveSession(t *testing.T) {
	store, org, user, profile, _, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	ch, err := store.Create(ctx, org, user, "peer-test", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, org, user, true, ch.ID, channels.CreateTaskInput{Title: "Peer delivery", Status: "in_progress"})
	if err != nil {
		t.Fatal(err)
	}
	chat := crypto.UUIDv7()
	execSQL(`INSERT INTO chats(id,org_id,user_id,title,internal) VALUES($1,$2,$3,'Tester',TRUE)`, chat, org, user)
	peer, err := store.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: profile, Handle: "tester", ChatID: chat})
	if err != nil {
		t.Fatal(err)
	}
	_, ok, err := store.ClaimSwarmMemberForTurn(ctx, org, task.ID, peer.ID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	runner := &recordingSwarmRunner{}
	messages := make(chan string, 4)
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil).WithPeerDelivery(func(_ context.Context, id, body string) error {
		if id != chat {
			t.Errorf("unexpected recipient %s", id)
		}
		messages <- body
		return nil
	})
	send := func(body string, to *string) {
		dispatcher.WakeSwarmPeersForMessage(ctx, org, task.ID, user, true, channels.TaskComment{ID: crypto.UUIDv7(), TaskID: task.ID, Kind: "comment", SenderHandle: "builder", Body: body, RecipientMemberID: to})
	}
	other := crypto.UUIDv7()
	send("private to someone else", &other)
	for _, direct := range []bool{false, true} {
		var target *string
		if direct {
			target = &peer.ID
		}
		send("check the build", target)
		select {
		case body := <-messages:
			if !strings.Contains(body, "check the build") || strings.Contains(body, "Direct message") != direct {
				t.Fatal(body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no live delivery")
		}
	}
	m, err := store.LookupSwarmMemberByID(ctx, org, task.ID, peer.ID)
	if err != nil || m.PendingWakeup || runner.count() != 0 {
		t.Fatalf("unexpected second turn: %+v %v", m, err)
	}
}

func TestTaskPersonMentions(t *testing.T) {
	store, org, user, profile, _, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	execSQL("UPDATE users SET display_name='Review Owner' WHERE id=$1", user)
	ch, err := store.Create(ctx, org, user, "task-mentions", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.CreateTask(ctx, org, user, true, ch.ID, channels.CreateTaskInput{Title: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string, to string) channels.TaskComment {
		c, err := store.PostSwarmMessage(ctx, org, task.ID, channels.PostSwarmMessageInput{ProfileID: profile, Body: body, RecipientHandle: to})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	post("example `@Review Owner`", "")
	post("@Review Owner", "tester")
	post("@Review Owner-2", "")
	comment := post("STATUS @Review Owner — ready", "")
	if !strings.Contains(comment.Body, "[@Review Owner](/mention/person/"+user+")") {
		t.Fatal(comment.Body)
	}
	tasks, err := store.ListVisibleTasks(ctx, org, user, true, channels.ListTasksFilter{})
	if err != nil || len(tasks) != 1 || len(tasks[0].UnreadMentions) != 1 || tasks[0].UnreadMentions[0].CommentID != comment.ID || !tasks[0].UnreadMentions[0].SwarmMessage {
		t.Fatalf("%+v %v", tasks, err)
	}
}

func TestSwarmConversationMigration(t *testing.T) {
	ctx := context.Background()
	s, org, user, profile, peer, _, execSQL := setupSwarmsFixture(t)
	ch, err := s.Create(ctx, org, user, "migration", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	makeTask := func(team bool) string {
		task, err := s.CreateTask(ctx, org, user, true, ch.ID, channels.CreateTaskInput{Title: "Investigate"})
		if err != nil {
			t.Fatal(err)
		}
		m, err := s.EnsureIndividual(ctx, org, task.ID, profile, "")
		if err != nil {
			t.Fatal(err)
		}
		if team {
			if _, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{ProfileID: peer, Role: channels.SwarmRoleWorker, Handle: "peer"}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.PostAgentTaskCommentWithSenderAndMetadata(ctx, org, task.ID, profile, "Agent", m.ID, m.Handle, "Status", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PostTaskComment(ctx, org, user, true, task.ID, "Human"); err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	solo, team := makeTask(false), makeTask(true)
	migration, err := migrations.FS.ReadFile("0231_swarm_conversation.sql")
	if err != nil {
		t.Fatal(err)
	}
	execSQL("ALTER TABLE channel_task_comments DROP COLUMN swarm_message")
	execSQL(string(migration))
	for _, id := range []string{solo, team} {
		card, err := s.ListTaskComments(ctx, org, user, true, id)
		if err != nil {
			t.Fatal(err)
		}
		var human, agent bool
		for _, c := range card {
			human = human || c.Body == "Human"
			agent = agent || c.Body == "Status"
		}
		if !human || agent != (id == solo) {
			t.Fatalf("unexpected card posts %+v", card)
		}
		st, err := s.GetTaskSwarm(ctx, org, user, true, id)
		if err != nil {
			t.Fatal(err)
		}
		if id == solo && len(st.Messages) != 0 || id == team && (len(st.Messages) != 1 || st.Messages[0].Body != "Status") {
			t.Fatalf("unexpected conversation %+v", st.Messages)
		}
	}
}

func TestTaskSwarmMemberLiveStateFields(t *testing.T) {
	ctx := context.Background()
	s, org, user, profile, _, _, execSQL := setupSwarmsFixture(t)
	ch, err := s.Create(ctx, org, user, "live-state", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.CreateTask(ctx, org, user, true, ch.ID, channels.CreateTaskInput{Title: "Cut over search"})
	if err != nil {
		t.Fatal(err)
	}
	member, err := s.AddSwarmMember(ctx, org, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profile,
		Role:      channels.SwarmRoleWorker,
		Handle:    "lead-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	execSQL("INSERT INTO swarm_work(task_id, title, creator, owner_id, owner_handle) VALUES($1, 'Verify parity report', 'lead-1', $2, 'lead-1')", task.ID, member.ID)

	claimed, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, member.ID)
	if err != nil || !ok {
		t.Fatalf("claim failed: ok=%v err=%v", ok, err)
	}
	if claimed.TurnStartedAt == nil || claimed.StatusReason != "" || claimed.CurrentFocus != "Verify parity report" {
		t.Fatalf("unexpected claimed live fields: %+v", claimed)
	}

	paused, _, err := s.SetSwarmMemberStatusWithWakeups(ctx, org, user, true, task.ID, member.ID, channels.SwarmStatusPaused)
	if err != nil {
		t.Fatal(err)
	}
	if paused.TurnStartedAt != nil || paused.StatusReason != "Paused with queued work" {
		t.Fatalf("unexpected paused live fields: %+v", paused)
	}

	resumed, _, err := s.SetSwarmMemberStatusWithWakeups(ctx, org, user, true, task.ID, member.ID, channels.SwarmStatusIdle)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.StatusReason != "" || resumed.TurnStartedAt != nil {
		t.Fatalf("unexpected resumed live fields: %+v", resumed)
	}

	claimed2, ok, err := s.ClaimSwarmMemberForTurn(ctx, org, task.ID, member.ID)
	if err != nil || !ok {
		t.Fatalf("second claim failed: ok=%v err=%v", ok, err)
	}
	marked, err := s.MarkSwarmMemberFailedIfWorking(ctx, org, task.ID, member.ID, claimed2.TurnCount)
	if err != nil || !marked {
		t.Fatalf("mark failed: marked=%v err=%v", marked, err)
	}
	st, err := s.GetTaskSwarm(ctx, org, user, true, task.ID)
	if err != nil || len(st.Members) != 1 {
		t.Fatalf("get swarm: %+v %v", st, err)
	}
	if st.Members[0].Status != channels.SwarmStatusFailed || st.Members[0].StatusReason != "Turn failed" || st.Members[0].TurnStartedAt != nil {
		t.Fatalf("unexpected failed live fields: %+v", st.Members[0])
	}
}
