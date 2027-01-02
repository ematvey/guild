package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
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
	return channels.HeadlessRunResult{Status: "completed", FinalText: "NO_REPLY"}, nil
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
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if r.count() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d swarm runner calls, got %d", want, r.count())
}

func TestUnifiedSwarmLiveControlsDirectAndTask(t *testing.T) {
	store, orgID, aliceID, profileID, workerProfileID, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	ch, err := store.Create(ctx, orgID, aliceID, "unified-room", "", nil)
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}
	channelID := ch.ID

	teamID := crypto.UUIDv7()
	execSQL(`INSERT INTO teams(id, org_id, name) VALUES($1, $2, 'Core')`, teamID, orgID)
	execSQL(`INSERT INTO team_members(team_id, user_id) VALUES($1, $2)`, teamID, aliceID)

	swarm, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		TeamID:                teamID,
		Slug:                  "unified-squad",
		Label:                 "Unified Squad",
		ParticipantProfileIDs: []string{profileID, workerProfileID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	runner := &recordingSwarmRunner{}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	store.SetTaskAutoDispatcher(dispatcher.AutoDispatcher())

	mux := http.NewServeMux()
	h := channels.NewHandler(store, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: true}, true
	}).WithSwarmDispatcher(dispatcher)
	h.RegisterRoutes(mux)
	h.RegisterSwarmRoutes(mux)

	reqJSON := func(method, path string, body any, wantCode int) []byte {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, &buf))
		if rec.Code != wantCode {
			t.Fatalf("%s %s: got %d want %d body=%s", method, path, rec.Code, wantCode, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	// 1. Direct swarm instance: start, pause whole swarm, resume, per-peer pause/resume, add peer.
	startRaw := reqJSON("POST", "/api/v1/swarms/"+swarm.ID+"/start", map[string]any{"body": "Kick off direct review"}, http.StatusAccepted)
	var started struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(startRaw, &started); err != nil || started.ID == "" {
		t.Fatalf("decode start: %v %s", err, string(startRaw))
	}
	waitForCount(t, runner, 2)

	// Wait for peers to finish their turns.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		inst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, started.ID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err == nil && len(inst.Peers) == 2 && inst.Peers[0].Status == channels.SwarmStatusIdle && inst.Peers[1].Status == channels.SwarmStatusIdle {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Whole-swarm pause & resume.
	reqJSON("POST", "/api/v1/swarm-instances/"+started.ID+"/pause", nil, http.StatusOK)
	pausedInst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, started.ID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil || !pausedInst.Paused {
		t.Fatalf("expected paused direct instance, got %+v err=%v", pausedInst, err)
	}
	for _, p := range pausedInst.Peers {
		if p.Status != channels.SwarmStatusPaused {
			t.Fatalf("expected all peers paused, got %+v", p)
		}
	}

	reqJSON("POST", "/api/v1/swarm-instances/"+started.ID+"/resume", nil, http.StatusOK)
	resumedInst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, started.ID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil || resumedInst.Paused {
		t.Fatalf("expected resumed direct instance, got %+v err=%v", resumedInst, err)
	}

	// Per-peer pause & resume.
	targetPeer := resumedInst.Peers[0]
	reqJSON("PATCH", "/api/v1/swarm-instances/"+started.ID+"/peers/"+targetPeer.ID, map[string]any{"status": "paused"}, http.StatusOK)
	afterPeerPause, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, started.ID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil {
		t.Fatal(err)
	}
	var foundPaused bool
	for _, p := range afterPeerPause.Peers {
		if p.ID == targetPeer.ID && p.Status == channels.SwarmStatusPaused {
			foundPaused = true
		}
	}
	if !foundPaused {
		t.Fatalf("expected peer %s paused, got %+v", targetPeer.ID, afterPeerPause.Peers)
	}
	reqJSON("PATCH", "/api/v1/swarm-instances/"+started.ID+"/peers/"+targetPeer.ID, map[string]any{"status": "idle"}, http.StatusOK)

	// Add peer live via unified endpoint.
	addRaw := reqJSON("POST", "/api/v1/swarm-instances/"+started.ID+"/peers", map[string]any{
		"profile_id": swarm.ParticipantProfileIDs[0],
		"handle":     "extra-reviewer",
		"brief":      "Double-check findings",
		"start":      true,
	}, http.StatusCreated)
	var addedPeer channels.SwarmPeer
	if err := json.Unmarshal(addRaw, &addedPeer); err != nil || addedPeer.Handle != "extra-reviewer" {
		t.Fatalf("decode added peer: %v %s", err, string(addRaw))
	}
	waitForCount(t, runner, 3)

	// 2. Task-assigned swarm: shares the exact same unified endpoints + thin task comment wakeup hook.
	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:        "Verify payment webhooks",
		Description:  "Audit signature check.",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   strPtr(swarm.ID),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if task.SwarmInstanceID == nil || *task.SwarmInstanceID == "" {
		t.Fatalf("expected task.SwarmInstanceID, got %+v", task)
	}
	waitForCount(t, runner, 5)

	// Wait for task swarm peers to go idle.
	taskInstID := *task.SwarmInstanceID
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		inst, err := store.GetTaskSwarmInstance(ctx, orgID, aliceID, true, task.ID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err == nil && inst != nil && len(inst.Peers) == 2 && inst.Peers[0].Status == channels.SwarmStatusIdle && inst.Peers[1].Status == channels.SwarmStatusIdle {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Whole-swarm pause on task-assigned swarm uses the exact same /api/v1/swarm-instances/{id}/pause endpoint.
	reqJSON("POST", "/api/v1/swarm-instances/"+taskInstID+"/pause", nil, http.StatusOK)
	reqJSON("POST", "/api/v1/swarm-instances/"+taskInstID+"/resume", nil, http.StatusOK)

	// Human comment on the Task mentioning one peer wakes only that peer via thin task bridge.
	beforeWake := runner.count()
	comment, err := store.PostTaskComment(ctx, orgID, aliceID, false, task.ID, "@pi-worker-1 please re-check HMAC")
	if err != nil {
		t.Fatalf("PostTaskComment: %v", err)
	}
	dispatcher.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{
		OrgID:         orgID,
		TaskID:        task.ID,
		CallerUserID:  aliceID,
		CallerIsAdmin: false,
		Comment:       comment,
	})
	waitForCount(t, runner, beforeWake+1)
	lastCall := runner.snapshot()[runner.count()-1]
	if lastCall.Metadata["swarm_handle"] != "pi-worker-1" {
		t.Fatalf("expected thin task comment hook to wake @pi-worker-1, got %+v", lastCall.Metadata)
	}
	if !strings.Contains(lastCall.Prompt, "please re-check HMAC") {
		t.Fatalf("expected comment body in prompt, got:\n%s", lastCall.Prompt)
	}
}

func TestSwarmPeerBoundedObsolescenceListing(t *testing.T) {
	store, orgID, aliceID, profileID, _, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()
	ch, err := store.Create(ctx, orgID, aliceID, "obsolescence-room", "", nil)
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}
	channelID := ch.ID

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title: "Large swarm obsolescence test",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	instID, err := store.EnsureTaskSwarmInstance(ctx, orgID, task.ID, nil)
	if err != nil {
		t.Fatalf("EnsureTaskSwarmInstance: %v", err)
	}

	// Create 15 idle peers with staggered last_activity_at, plus 1 working, 1 paused, 1 failed.
	base := time.Now().UTC().Add(-2 * time.Hour)
	for i := 1; i <= 15; i++ {
		p, err := store.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
			ProfileID: profileID,
			Handle:    fmt.Sprintf("idle-%02d", i),
		})
		if err != nil {
			t.Fatalf("add idle-%02d: %v", i, err)
		}
		execSQL(`UPDATE swarm_peers SET status='idle', last_activity_at=$2, updated_at=$2 WHERE id=$1`,
			p.ID, base.Add(time.Duration(i)*time.Minute))
	}
	for _, spec := range []struct {
		handle string
		status string
	}{
		{"active-working", channels.SwarmStatusWorking},
		{"active-paused", channels.SwarmStatusPaused},
		{"active-failed", channels.SwarmStatusFailed},
	} {
		p, err := store.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
			ProfileID: profileID,
			Handle:    spec.handle,
		})
		if err != nil {
			t.Fatalf("add %s: %v", spec.handle, err)
		}
		execSQL(`UPDATE swarm_peers SET status=$2, running=($2='working'), last_activity_at=$3, updated_at=$3 WHERE id=$1`,
			p.ID, spec.status, base.Add(-time.Hour))
	}

	// 1. Default query: 3 active/attention + 12 most recent idle = 15 visible, 3 dormant (idle-01..idle-03).
	defInst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, instID, channels.SwarmPeerQuery{})
	if err != nil {
		t.Fatalf("GetSwarmInstance default: %v", err)
	}
	if defInst.TotalPeers != 18 || defInst.DormantCount != 3 || len(defInst.Peers) != 15 {
		t.Fatalf("default bounded listing: total=%d dormant=%d visible=%d", defInst.TotalPeers, defInst.DormantCount, len(defInst.Peers))
	}
	seen := map[string]bool{}
	for _, p := range defInst.Peers {
		seen[p.Handle] = true
	}
	for _, mustKeep := range []string{"active-working", "active-paused", "active-failed", "idle-15", "idle-04"} {
		if !seen[mustKeep] {
			t.Fatalf("expected %q in default visible peers", mustKeep)
		}
	}
	for _, mustHide := range []string{"idle-01", "idle-02", "idle-03"} {
		if seen[mustHide] {
			t.Fatalf("expected dormant peer %q hidden from default listing", mustHide)
		}
	}

	// 2. Custom limit=5 -> 3 active + 5 idle = 8 visible, 10 dormant.
	limInst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, instID, channels.SwarmPeerQuery{Limit: 5})
	if err != nil {
		t.Fatalf("GetSwarmInstance limit=5: %v", err)
	}
	if limInst.TotalPeers != 18 || limInst.DormantCount != 10 || len(limInst.Peers) != 8 {
		t.Fatalf("limit=5 listing: total=%d dormant=%d visible=%d", limInst.TotalPeers, limInst.DormantCount, len(limInst.Peers))
	}

	// 3. include_dormant=true -> all 18 returned, 3 marked Dormant=true.
	allInst, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil {
		t.Fatalf("GetSwarmInstance include_dormant: %v", err)
	}
	if allInst.TotalPeers != 18 || allInst.DormantCount != 3 || len(allInst.Peers) != 18 {
		t.Fatalf("include_dormant listing: total=%d dormant=%d visible=%d", allInst.TotalPeers, allInst.DormantCount, len(allInst.Peers))
	}
	dormantFlags := map[string]bool{}
	for _, p := range allInst.Peers {
		if p.Dormant {
			dormantFlags[p.Handle] = true
		}
	}
	if len(dormantFlags) != 3 || !dormantFlags["idle-01"] || !dormantFlags["idle-02"] || !dormantFlags["idle-03"] {
		t.Fatalf("expected idle-01..idle-03 flagged dormant, got %v", dormantFlags)
	}

	// 4. Explicitly addressing a dormant peer (@idle-01) wakes it cleanly without permanent deletion.
	if _, err := store.PostHumanSwarmMessage(ctx, orgID, aliceID, true, instID, "@idle-01 please re-verify", "", ""); err != nil {
		t.Fatalf("PostHumanSwarmMessage to dormant peer: %v", err)
	}
	// Verify post was recorded and addressed idle-01.
	afterWake, err := store.GetSwarmInstance(ctx, orgID, aliceID, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil || len(afterWake.Posts) != 1 || len(afterWake.Posts[0].AddressedHandles) != 1 || afterWake.Posts[0].AddressedHandles[0] != "idle-01" {
		t.Fatalf("expected post addressing dormant peer idle-01, got %+v err=%v", afterWake, err)
	}
}
