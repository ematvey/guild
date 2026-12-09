package kagent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
	"guild.dev/server/internal/threads"
)

type fakeK8s struct {
	mu               sync.Mutex
	compactionByAgent map[string]string
}

func (f *fakeK8s) GetAgent(context.Context, string, string) (*kagent.K8sAgentCRD, error) { return nil, nil }
func (f *fakeK8s) GetAgentTemplate(context.Context, string, string) (*kagent.K8sAgentTemplateCRD, error) {
	return nil, nil
}
func (f *fakeK8s) GetHarness(context.Context, string, string) (*kagent.K8sHarnessCRD, error) { return nil, nil }
func (f *fakeK8s) ListHarnesses(context.Context, string) ([]kagent.K8sHarnessCRD, error)     { return nil, nil }
func (f *fakeK8s) PatchAgentHarness(context.Context, string, string, string, string) error   { return nil }
func (f *fakeK8s) PatchAgentTemplatePrompt(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeK8s) CompactionCommand(_ context.Context, agentTarget string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.compactionByAgent[agentTarget], nil
}

type staticAssembler struct {
	text string
}

func (a staticAssembler) AssembleTurnInstructions(context.Context, kagent.TurnInstructionInput) (string, error) {
	return a.text, nil
}

type kagentEnv struct {
	orgID    string
	userID   string
	store    *threads.Store
	orgStore *org.Store
	objs     *s3.MemoryStore
	cfg      *config.Config
}

func setupKagentEnv(t *testing.T) *kagentEnv {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`, userID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	cfg := &config.Config{
		JWTSecret:    "test-secret",
		SelfBaseURL:  "http://127.0.0.1:8080",
		RemoteImages: config.RemoteImagesAuto,
		Kagent: config.KagentConfig{
			PersonalAgent:     "kagent/guild-assistant",
			HostedFilesOrigin: "http://127.0.0.1:8080",
		},
	}
	return &kagentEnv{
		orgID:    orgID,
		userID:   userID,
		store:    threads.NewStore(pool, nil),
		orgStore: org.NewStore(pool, cfg),
		objs:     s3.NewMemoryStore(),
		cfg:      cfg,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func writeSSE(w http.ResponseWriter, update kagent.A2AUpdate) {
	env := map[string]any{"jsonrpc": "2.0", "id": "1", "result": update}
	b, _ := json.Marshal(env)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

// TestStopAndSendCancellationAndRestartRecovery verifies G11 & G12:
// - Cancels active kagent Task, awaits terminal settlement, dispatches selected pending input once in the same Session
// - Survives server restart without double-dispatching.
func TestStopAndSendCancellationAndRestartRecovery(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)

	var mu sync.Mutex
	dispatchedOrder := make([]string, 0)
	dispatchedCount := make(map[string]int)
	task1Canceled := make(chan struct{})
	var cancelOnce sync.Once
	task1Started := make(chan struct{})
	var startOnce sync.Once
	tasks := make(map[string]*kagent.A2ATask)
	const sessionID = "sess-stop-and-send-1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		switch req.Method {
		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			text := ""
			if len(p.Message.Parts) > 0 {
				text = strings.Split(p.Message.Parts[0].Text, "\n")[0]
			}
			mu.Lock()
			dispatchedOrder = append(dispatchedOrder, text)
			dispatchedCount[p.Message.MessageID]++
			taskID := "task-" + p.Message.MessageID[:8]
			if text == "first-slow-turn" {
				tObj := &kagent.A2ATask{ID: taskID, ContextID: sessionID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}}
				tasks[taskID] = tObj
				mu.Unlock()

				w.Header().Set("Content-Type", "text/event-stream")
				writeSSE(w, kagent.A2AUpdate{Task: tObj})
				startOnce.Do(func() { close(task1Started) })

				// Block until CancelTask is called
				select {
				case <-task1Canceled:
				case <-r.Context().Done():
					return
				}
				mu.Lock()
				canceledTask := &kagent.A2ATask{ID: taskID, ContextID: sessionID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"}}
				tasks[taskID] = canceledTask
				mu.Unlock()
				writeSSE(w, kagent.A2AUpdate{Task: canceledTask})
				return
			}
			if p.Message.ContextID != sessionID {
				mu.Unlock()
				t.Errorf("expected follow-up %q in same session %q, got %q", text, sessionID, p.Message.ContextID)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			doneTask := &kagent.A2ATask{
				ID:        taskID,
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "reply:" + text}}}},
			}
			tasks[taskID] = doneTask
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, kagent.A2AUpdate{Task: doneTask})

		case "CancelTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			cancelOnce.Do(func() { close(task1Canceled) })
			mu.Lock()
			canceledTask := &kagent.A2ATask{ID: p.ID, ContextID: sessionID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"}}
			tasks[p.ID] = canceledTask
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "1", "result": canceledTask})

		case "GetTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mu.Lock()
			tObj := tasks[p.ID]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "1", "result": tObj})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()), kagent.WithOrgSettings(env.orgStore))
	defer rt.Close()

	msg1 := crypto.UUIDv7()
	msg2 := crypto.UUIDv7()
	msg3 := crypto.UUIDv7()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{MessageID: msg1, Content: "first-slow-turn"}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	<-task1Started

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{MessageID: msg2, Content: "second-fifo"}); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{MessageID: msg3, Content: "third-stop-and-send"}); err != nil {
		t.Fatalf("Submit 3: %v", err)
	}

	// Trigger StopAndSend on msg3 -> must cancel msg1, settle it, then run msg3 BEFORE msg2!
	if err := rt.StopAndSend(ctx, env.orgID, env.userID, chat.ID, msg3); err != nil {
		t.Fatalf("StopAndSend: %v", err)
	}

	waitUntil(t, 5*time.Second, "all 3 commands settled", func() bool {
		c1, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		c2, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		c3, _ := env.store.GetTurnCommand(ctx, msg3, chat.ID)
		return c1 != nil && c1.Status == "cancelled" &&
			c3 != nil && c3.Status == "completed" &&
			c2 != nil && c2.Status == "completed"
	})

	mu.Lock()
	order := append([]string(nil), dispatchedOrder...)
	counts := map[string]int{msg1: dispatchedCount[msg1], msg2: dispatchedCount[msg2], msg3: dispatchedCount[msg3]}
	mu.Unlock()

	if len(order) != 3 || order[0] != "first-slow-turn" || order[1] != "third-stop-and-send" || order[2] != "second-fifo" {
		t.Fatalf("unexpected dispatch order: %v", order)
	}
	for id, n := range counts {
		if n != 1 {
			t.Fatalf("message %s dispatched %d times (expected exactly 1)", id, n)
		}
	}

	// Simulate server restart with a pending stop_and_send command already persisted in PG.
	msg4 := crypto.UUIDv7()
	if _, err := env.store.AcceptTurnCommand(ctx, msg4, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg4, Content: "after-restart", SendMode: "stop_and_send",
	}, threads.TurnPayload{UserMessage: "after-restart", KagentTarget: "kagent/guild-assistant"}, true); err != nil {
		t.Fatalf("AcceptTurnCommand msg4: %v", err)
	}

	rt2 := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()), kagent.WithOrgSettings(env.orgStore))
	defer rt2.Close()
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitUntil(t, 5*time.Second, "msg4 completed after restart recovery", func() bool {
		c4, _ := env.store.GetTurnCommand(ctx, msg4, chat.ID)
		return c4 != nil && c4.Status == "completed"
	})
	mu.Lock()
	c4Count := dispatchedCount[msg4]
	mu.Unlock()
	if c4Count != 1 {
		t.Fatalf("expected msg4 dispatched once after Recover, got %d", c4Count)
	}
}

// TestManualCompactionAndContextOccupancy verifies G11 & G16:
// - Harness without guild.dev/compaction-command rejects compaction
// - Negative confirmation (compacted: false) persists NO compaction event and preserves occupancy
// - Positive confirmation (compacted: true) sends exact command unchanged without prompt enrichment,
//   persists one compaction event, and resets/updates context occupancy.
func TestManualCompactionAndContextOccupancy(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)

	const sessionID = "sess-compact-1"
	cmdID := crypto.UUIDv7()
	_, _ = env.store.AcceptTurnCommand(ctx, cmdID, env.orgID, env.userID, chat.ID, map[string]any{"content": "seed"}, threads.TurnPayload{
		UserMessage: "seed", KagentTarget: "kagent/guild-assistant",
	}, false)
	_ = env.store.LinkTask(ctx, chat.ID, env.orgID, cmdID, "kagent/guild-assistant", sessionID, "task-seed")
	_, _ = env.store.UpdateContextOccupancy(ctx, chat.ID, sessionID, 18420, 200000, "gpt-5")

	k8s := &fakeK8s{compactionByAgent: map[string]string{}}
	var confirmNext bool
	var lastCompactMsg kagent.A2AMessage

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		lastCompactMsg = p.Message

		meta := map[string]any{}
		if confirmNext {
			meta[kagent.ExtManualCompaction] = map[string]any{
				"compacted":     true,
				"before_tokens": 18420,
				"after_tokens":  1640,
				"summary":       "Compacted conversation summary",
			}
			meta[kagent.ExtContextOccupancy] = map[string]any{
				"session_id":      sessionID,
				"occupied_tokens": 1640,
				"context_limit":   200000,
				"model":           "gpt-5",
			}
		} else {
			meta[kagent.ExtManualCompaction] = map[string]any{
				"compacted": false,
				"reason":    "not enough history",
			}
		}
		task := &kagent.A2ATask{
			ID:        "task-compact-" + fmt.Sprint(confirmNext),
			ContextID: sessionID,
			Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			Metadata:  meta,
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{Task: task})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithK8sManager(k8s),
		kagent.WithInstructionAssembler(staticAssembler{text: "SHOULD NOT APPEAR ON COMPACT"}),
	)
	defer rt.Close()

	// Without annotation -> unavailable & rejected server-side.
	if rt.CompactionAvailable(ctx, chat.ID) {
		t.Fatal("expected CompactionAvailable=false without Harness annotation")
	}
	if _, err := rt.Compact(ctx, env.orgID, env.userID, chat.ID); err == nil {
		t.Fatal("expected Compact to fail when Harness does not advertise compaction-command")
	}

	// Advertise annotation -> available.
	k8s.compactionByAgent["kagent/guild-assistant"] = "/compact"
	if !rt.CompactionAvailable(ctx, chat.ID) {
		t.Fatal("expected CompactionAvailable=true with Harness annotation")
	}

	// Negative outcome (compacted: false) -> NO compaction event persisted, occupancy unchanged.
	confirmNext = false
	resFail, err := rt.Compact(ctx, env.orgID, env.userID, chat.ID)
	if err != nil || resFail.Compacted {
		t.Fatalf("expected unconfirmed compaction, got %+v err=%v", resFail, err)
	}
	events, _ := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if len(events) != 0 {
		t.Fatalf("expected 0 compaction events on compacted=false, got %d", len(events))
	}
	occ, _ := env.store.GetContextOccupancy(ctx, env.orgID, chat.ID)
	if occ.Tokens == nil || *occ.Tokens != 18420 {
		t.Fatalf("expected occupancy to stay 18420 after unconfirmed compaction, got %+v", occ)
	}

	// Positive outcome (compacted: true) -> exact "/compact" text (no enrichment!),
	// durable compaction event persisted, occupancy updated to 1640.
	confirmNext = true
	resOK, err := rt.Compact(ctx, env.orgID, env.userID, chat.ID)
	if err != nil || !resOK.Compacted || !resOK.OK {
		t.Fatalf("expected confirmed compaction, got %+v err=%v", resOK, err)
	}
	if len(lastCompactMsg.Parts) != 1 || lastCompactMsg.Parts[0].Text != "/compact" {
		t.Fatalf("expected exact unchanged /compact message without prompt enrichment, got %+v", lastCompactMsg.Parts)
	}
	if _, hasTurnInstr := lastCompactMsg.Metadata[kagent.ExtTurnInstructions]; hasTurnInstr {
		t.Fatal("manual compaction must not inject turn-instructions metadata")
	}
	events, _ = env.store.ListEvents(ctx, env.orgID, chat.ID)
	if len(events) != 1 || threads.ThreadEventText("compaction", events[0].Event) != "Compacted conversation summary" {
		t.Fatalf("expected 1 persisted compaction event, got %+v", events)
	}
	occ, _ = env.store.GetContextOccupancy(ctx, env.orgID, chat.ID)
	if occ.Tokens == nil || *occ.Tokens != 1640 {
		t.Fatalf("expected updated post-compaction occupancy 1640, got %+v", occ)
	}
}

// TestUnattendedAutoDenyHITL verifies G09: unattended Routine runs immediately send a
// denial back to kagent on HITL pause and NEVER create a pending Member approval_request.
func TestUnattendedAutoDenyHITL(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)

	var mu sync.Mutex
	var sawDenyResponse bool
	var deniedApprovedVal bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)

		w.Header().Set("Content-Type", "text/event-stream")
		if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
			mu.Lock()
			sawDenyResponse = true
			if arr, ok := hitl["approvals"].([]any); ok && len(arr) > 0 {
				if item, ok := arr[0].(map[string]any); ok {
					deniedApprovedVal, _ = item["approved"].(bool)
				}
			}
			mu.Unlock()
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-unattended-1",
					ContextID: "sess-unattended-1",
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Action skipped after denial."}}}},
				},
			})
			return
		}

		// Initial turn pauses for HITL tool approval.
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        "task-unattended-1",
				ContextID: "sess-unattended-1",
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_INPUT_REQUIRED",
					Message: &kagent.A2AMessage{
						MessageID:  "pause-1",
						Role:       "ROLE_AGENT",
						Extensions: []string{kagent.ExtHITL},
						Metadata: map[string]any{
							kagent.ExtHITL: map[string]any{
								"type": "tool_approval_request",
								"tools": []map[string]any{
									{"id": "call-rm", "name": "project_exec", "args": map[string]any{"command": "rm -rf /tmp/x"}},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	msgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID:  msgID,
		Content:    "run nightly routine",
		Unattended: true,
	}); err != nil {
		t.Fatalf("Submit unattended: %v", err)
	}

	waitUntil(t, 5*time.Second, "unattended command settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	mu.Lock()
	saw := sawDenyResponse
	approved := deniedApprovedVal
	mu.Unlock()
	if !saw || approved {
		t.Fatalf("expected unattended auto-deny (saw=%v approved=%v)", saw, approved)
	}
	// Verify NO approval_request event was ever persisted!
	events, _ := env.store.ListEvents(ctx, env.orgID, chat.ID)
	for _, ev := range events {
		var raw map[string]any
		_ = json.Unmarshal(ev.Event, &raw)
		if raw["type"] == "approval_request" {
			t.Fatalf("unattended routine created a Member approval_request event: %s", string(ev.Event))
		}
	}
}

// TestTurnInstructionsHostedFilesAudioAndUsage verifies G13, G14, G16, G17 end-to-end:
// - Per-Turn dynamic instructions sent via turn-instructions/v1 metadata
// - Audio attachment sent as raw A2A part + hosted-files guidance included on file-less turn too
// - Agent stages output file on file-less turn -> bound to completing assistant_message event
// - Usage recorded once in PostgreSQL usage_events.
func TestTurnInstructionsHostedFilesAudioAndUsage(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)

	// Upload an audio attachment for Turn 1.
	audioID := crypto.UUIDv7()
	audioKey := threads.AttachmentObjectKey(env.orgID, audioID, "memo.wav")
	_ = env.objs.Put(ctx, audioKey, []byte("RIFF-wav-bytes"), "audio/wav")
	_, err := env.store.CreateUserAttachment(ctx, audioID, env.orgID, chat.ID, env.userID, "memo.wav", "audio/wav", 14, audioKey)
	if err != nil {
		t.Fatalf("CreateUserAttachment: %v", err)
	}

	var mu sync.Mutex
	var receivedMsgs []kagent.A2AMessage
	turnNum := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)

		mu.Lock()
		turnNum++
		curTurn := turnNum
		receivedMsgs = append(receivedMsgs, p.Message)
		mu.Unlock()

		taskID := fmt.Sprintf("task-e2e-%d", curTurn)
		const sessID = "sess-e2e-1"

		w.Header().Set("Content-Type", "text/event-stream")
		// Emit initial working update so LinkTask binds session + task before staging output file.
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{ID: taskID, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
		})

		if curTurn == 2 {
			// On the FILE-LESS Turn 2, stage an Agent output file!
			_, serr := env.store.StageHostedAttachment(ctx, env.objs, threads.HostedFileScope{
				OrgID:     env.orgID,
				UserID:    env.userID,
				ChatID:    chat.ID,
				CommandID: p.Message.MessageID,
				AuthorID:  env.userID,
			}, "summary.pdf", "application/pdf", []byte("%PDF-1.4-example"))
			if serr != nil {
				t.Errorf("StageHostedAttachment on file-less turn: %v", serr)
			}
		}

		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        taskID,
				ContextID: sessID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "art-1",
					Parts:      []kagent.A2APart{{Text: fmt.Sprintf("Done turn %d", curTurn)}},
					Metadata: map[string]any{
						kagent.ExtContextOccupancy: map[string]any{
							"session_id":      sessID,
							"occupied_tokens": 2500 * curTurn,
							"context_limit":   200000,
							"model":           "gpt-5",
						},
					},
				}},
				Metadata: map[string]any{
					kagent.ExtUsage: map[string]any{
						"inputTokens":  1500,
						"outputTokens": 400,
						"model":        "gpt-5",
					},
				},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithInstructionAssembler(staticAssembler{text: "Use active Skill rules and Project AGENTS.md."}),
	)
	defer rt.Close()

	// Turn 1: with audio attachment.
	m1 := crypto.UUIDv7()
	_, err = rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID:     m1,
		Content:       "transcribe this",
		AttachmentIDs: []string{audioID},
	})
	if err != nil {
		t.Fatalf("Submit Turn 1: %v", err)
	}
	waitUntil(t, 5*time.Second, "turn 1 settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat.ID)
		return c != nil && c.Status == "completed"
	})

	// Turn 2: FILE-LESS turn that produces an agent output file.
	m2 := crypto.UUIDv7()
	_, err = rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m2,
		Content:   "write a pdf summary",
	})
	if err != nil {
		t.Fatalf("Submit Turn 2: %v", err)
	}
	waitUntil(t, 5*time.Second, "turn 2 settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m2, chat.ID)
		return c != nil && c.Status == "completed"
	})

	mu.Lock()
	msgs := append([]kagent.A2AMessage(nil), receivedMsgs...)
	mu.Unlock()
	if len(msgs) != 2 {
		t.Fatalf("expected 2 A2A messages, got %d", len(msgs))
	}

	// Verify dynamic per-Turn instructions in Turn 1 metadata.
	instrObj, ok := msgs[0].Metadata[kagent.ExtTurnInstructions].(map[string]any)
	if !ok || instrObj["instructions"] != "Use active Skill rules and Project AGENTS.md." {
		t.Fatalf("expected turn-instructions metadata, got %+v", msgs[0].Metadata)
	}
	// Verify raw audio part on Turn 1.
	foundAudioPart := false
	for _, part := range msgs[0].Parts {
		if part.MediaType == "audio/wav" && part.Filename == "memo.wav" && part.Raw != "" {
			foundAudioPart = true
		}
	}
	if !foundAudioPart {
		t.Fatalf("expected raw audio/wav A2A part on Turn 1, got %+v", msgs[0].Parts)
	}
	// Verify file-less Turn 2 STILL received hosted-files upload_url & earlier memo.wav!
	if !strings.Contains(msgs[1].Parts[0].Text, "upload_url") || !strings.Contains(msgs[1].Parts[0].Text, "memo.wav") {
		t.Fatalf("expected hosted-files guidance on file-less Turn 2, got: %s", msgs[1].Parts[0].Text)
	}

	// Verify Turn 2 completing assistant_message event bound summary.pdf!
	events, _ := env.store.ListEvents(ctx, env.orgID, chat.ID)
	foundOutputFile := false
	for _, ev := range events {
		if strings.Contains(string(ev.Event), "summary.pdf") {
			foundOutputFile = true
		}
	}
	if !foundOutputFile {
		t.Fatalf("expected staged output summary.pdf bound to assistant_message event, events=%+v", events)
	}

	// Verify occupancy persisted from Turn 2 (5000 / 200000).
	occ, _ := env.store.GetContextOccupancy(ctx, env.orgID, chat.ID)
	if occ.Tokens == nil || *occ.Tokens != 5000 || occ.ContextLimit == nil || *occ.ContextLimit != 200000 {
		t.Fatalf("unexpected context occupancy: %+v", occ)
	}

	// Verify PG usage_events recorded both turns once each.
	var usageCount int
	_ = env.store.Pool().QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE org_id = $1`, env.orgID).Scan(&usageCount)
	if usageCount != 2 {
		t.Fatalf("expected 2 usage_events rows, got %d", usageCount)
	}
}

func TestHTTPK8sClientCompactionAndTitleGeneration(t *testing.T) {
	// Mock Kubernetes API server for Agent + Harness CRD lookup.
	k8sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents/guild-assistant":
			_, _ = w.Write([]byte(`{"metadata":{"name":"guild-assistant","resourceVersion":"1"},"spec":{"harnessRef":{"name":"adk-overlay"}}}`))
		case "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/harnesses/adk-overlay":
			_, _ = w.Write([]byte(`{"metadata":{"name":"adk-overlay","annotations":{"guild.dev/compaction-command":"/compact"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer k8sSrv.Close()

	client, err := kagent.NewK8sClientFromDir(k8sSrv.URL, "")
	if err != nil {
		t.Fatalf("NewK8sClientFromDir: %v", err)
	}
	cmd, err := client.CompactionCommand(context.Background(), "kagent/guild-assistant")
	if err != nil || cmd != "/compact" {
		t.Fatalf("expected /compact from K8s Harness annotation, got %q err=%v", cmd, err)
	}

	// Title generation with mock gateway + fallback when unset.
	titleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Title: \"Quarterly Budget Analysis.\""}}]}`))
	}))
	defer titleSrv.Close()

	gotTitle, err := kagent.GenerateThreadTitle(context.Background(), "Analyze Q3 budget", &config.TitleModelConfig{
		URL: titleSrv.URL, Model: "gpt-mini",
	}, titleSrv.Client())
	if err != nil || gotTitle != "Quarterly Budget Analysis" {
		t.Fatalf("unexpected generated title: %q err=%v", gotTitle, err)
	}
	fallback, err := kagent.GenerateThreadTitle(context.Background(), "\n   First nonblank line here   \nsecond", nil, nil)
	if err != nil || fallback != "First nonblank line here" {
		t.Fatalf("unexpected fallback title: %q err=%v", fallback, err)
	}
}
