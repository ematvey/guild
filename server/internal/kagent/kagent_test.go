package kagent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/internal/analytics"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/machines"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/telemetry"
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
	connStr  string
	store    *threads.Store
	orgStore *org.Store
	objs     *s3.MemoryStore
	cfg      *config.Config
}

func setupKagentEnv(t *testing.T) *kagentEnv {
	t.Helper()
	pool, connStr := testutil.NewTestDB(t)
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
		connStr:  connStr,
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

// TestStreamedArtifactsPreservedOnTerminalStatusUpdate verifies that when an SSE stream sends
// an initial working Task (making finalTask non-nil), followed by artifact replace/append deltas,
// followed by a terminal StatusUpdate without a full terminal Task, streamed text/reasoning/tool
// artifacts are merged (with GetTask fallback/enrichment) and never lost on settle.
func TestStreamedArtifactsPreservedOnTerminalStatusUpdate(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	var getTaskCalls atomic.Int32
	var mode atomic.Int32 // 1 = GetTask fails (must preserve streamed deltas), 2 = GetTask enriches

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

		switch req.Method {
		case "SendStreamingMessage":
			w.Header().Set("Content-Type", "text/event-stream")
			curMode := mode.Load()
			if curMode == 1 {
				// Initial working Task with empty artifacts -> makes finalTask non-nil!
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        "task-stream-1",
						ContextID: "sess-stream-1",
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
					},
				})
				// Artifact replace followed by append + reasoning summary + tool activity.
				writeSSE(w, kagent.A2AUpdate{
					ArtifactUpdate: &kagent.A2AArtifactUpdate{
						TaskID:    "task-stream-1",
						ContextID: "sess-stream-1",
						Append:    false,
						Artifact: kagent.A2AArtifact{
							ArtifactID: "art-main",
							Parts:      []kagent.A2APart{{Text: "stale draft"}},
						},
					},
				})
				writeSSE(w, kagent.A2AUpdate{
					ArtifactUpdate: &kagent.A2AArtifactUpdate{
						TaskID:    "task-stream-1",
						ContextID: "sess-stream-1",
						Append:    false,
						Artifact: kagent.A2AArtifact{
							ArtifactID: "art-main",
							Parts:      []kagent.A2APart{{Text: "Hello "}},
						},
					},
				})
				writeSSE(w, kagent.A2AUpdate{
					ArtifactUpdate: &kagent.A2AArtifactUpdate{
						TaskID:    "task-stream-1",
						ContextID: "sess-stream-1",
						Append:    true,
						Artifact: kagent.A2AArtifact{
							ArtifactID: "art-main",
							Parts:      []kagent.A2APart{{Text: "from streamed deltas!"}},
							Metadata:   map[string]any{"kagent.dev/a2a/reasoning-summary": "Verified repository layout."},
						},
					},
				})
				writeSSE(w, kagent.A2AUpdate{
					ArtifactUpdate: &kagent.A2AArtifactUpdate{
						TaskID:    "task-stream-1",
						ContextID: "sess-stream-1",
						Append:    false,
						Artifact: kagent.A2AArtifact{
							ArtifactID: "art-tool",
							Parts: []kagent.A2APart{{
								Data:     map[string]any{"id": "call-1", "name": "project_read"},
								Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
							}},
						},
					},
				})
				// Terminal StatusUpdate ONLY (no terminal Task frame).
				writeSSE(w, kagent.A2AUpdate{
					StatusUpdate: &kagent.A2AStatusUpdate{
						TaskID:    "task-stream-1",
						ContextID: "sess-stream-1",
						Final:     true,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Metadata: map[string]any{
							kagent.ExtUsage: map[string]any{"inputTokens": 320, "outputTokens": 80, "model": "gpt-5"},
						},
					},
				})
				return
			}

			// Mode 2: initial working Task already has partial artifact, then append delta, then terminal StatusUpdate.
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-stream-2",
					ContextID: "sess-stream-1",
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Part 1"}}}},
				},
			})
			writeSSE(w, kagent.A2AUpdate{
				ArtifactUpdate: &kagent.A2AArtifactUpdate{
					TaskID:    "task-stream-2",
					ContextID: "sess-stream-1",
					Append:    true,
					Artifact:  kagent.A2AArtifact{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: " + Part 2"}}},
				},
			})
			writeSSE(w, kagent.A2AUpdate{
				StatusUpdate: &kagent.A2AStatusUpdate{
					TaskID:    "task-stream-2",
					ContextID: "sess-stream-1",
					Final:     true,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				},
			})

		case "GetTask":
			getTaskCalls.Add(1)
			if mode.Load() == 1 {
				// Simulate GetTask unavailable: streamed artifacts must still be preserved!
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result": &kagent.A2ATask{
					ID:        "task-stream-2",
					ContextID: "sess-stream-1",
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{
						{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Part 1 + Part 2"}}},
						{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: " + Part 3"}}},
					},
				},
			})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	// Mode 1: GetTask fails -> streamed replace+append text & reasoning must be persisted.
	mode.Store(1)
	m1 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m1, Content: "stream deltas only",
	}); err != nil {
		t.Fatalf("Submit mode 1: %v", err)
	}
	waitUntil(t, 5*time.Second, "mode 1 settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat.ID)
		return c != nil && c.Status == "completed"
	})
	if getTaskCalls.Load() < 1 {
		t.Fatal("expected GetTask to be attempted when terminal StatusUpdate lacked full terminal Task")
	}
	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var m1Event map[string]any
	for _, ev := range events {
		if ev.ID == threads.KagentEventID("result:"+m1) {
			_ = json.Unmarshal(ev.Event, &m1Event)
		}
	}
	if m1Event == nil {
		t.Fatalf("expected persisted assistant_message for %s, got events=%+v", m1, events)
	}
	rawEv, _ := json.Marshal(m1Event)
	if !strings.Contains(string(rawEv), "Hello from streamed deltas!") || strings.Contains(string(rawEv), "stale draft") {
		t.Fatalf("expected replaced+appended streamed text without stale draft, got %s", rawEv)
	}
	if !strings.Contains(string(rawEv), "Verified repository layout.") {
		t.Fatalf("expected streamed reasoning summary preserved, got %s", rawEv)
	}

	// Mode 2: GetTask enriches terminal artifacts cleanly.
	mode.Store(2)
	m2 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m2, Content: "stream + gettask enrich",
	}); err != nil {
		t.Fatalf("Submit mode 2: %v", err)
	}
	waitUntil(t, 5*time.Second, "mode 2 settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m2, chat.ID)
		return c != nil && c.Status == "completed"
	})
	events, _ = env.store.ListEvents(ctx, env.orgID, chat.ID)
	var m2Raw string
	for _, ev := range events {
		if ev.ID == threads.KagentEventID("result:"+m2) {
			m2Raw = string(ev.Event)
		}
	}
	if !strings.Contains(m2Raw, "Part 1 + Part 2 + Part 3") {
		t.Fatalf("expected GetTask-enriched artifact content, got %s", m2Raw)
	}
}

// TestRecoverReplaysPersistedQuestionAnswer verifies that startup Recover replays
// persisted question_answer events for a Task paused in input-required state instead
// of leaving the Thread wedged.
func TestRecoverReplaysPersistedQuestionAnswer(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		taskID     = "task-q-recover-1"
		sessionID  = "sess-q-recover-1"
		questionID = "ask-deploy-env"
	)
	cmdID := crypto.UUIDv7()
	if _, err := env.store.AcceptTurnCommand(ctx, cmdID, env.orgID, env.userID, chat.ID,
		threads.SubmitTurnRequest{MessageID: cmdID, Content: "deploy the release"},
		threads.TurnPayload{UserMessage: "deploy the release", KagentTarget: "kagent/guild-assistant"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand: %v", err)
	}
	if _, err := env.store.AdmitNextKagent(ctx, chat.ID); err != nil {
		t.Fatalf("AdmitNextKagent: %v", err)
	}
	if err := env.store.LinkTask(ctx, chat.ID, env.orgID, cmdID, "kagent/guild-assistant", sessionID, taskID); err != nil {
		t.Fatalf("LinkTask: %v", err)
	}

	// Persist both question_request and the Member's question_answer before "restart".
	reqID := threads.KagentEventID("question:" + taskID + ":" + questionID)
	if _, _, err := env.store.AppendEvent(ctx, chat.ID, reqID, "question_request", map[string]any{
		"type":       "question_request",
		"request_id": reqID,
		"questions": []map[string]any{
			{"question": "Target environment?", "choices": []string{"staging", "production"}, "multiple": false},
			{"question": "Release note?", "choices": []string{}, "multiple": false},
		},
	}); err != nil {
		t.Fatalf("append question_request: %v", err)
	}
	if _, _, err := env.store.AppendEvent(ctx, chat.ID, threads.KagentEventID("question-answer:"+reqID), "question_answer", map[string]any{
		"type":       "question_answer",
		"request_id": reqID,
		"answers":    [][]string{{"staging"}, {}},
	}); err != nil {
		t.Fatalf("append question_answer: %v", err)
	}

	var mu sync.Mutex
	var resumedMsg *kagent.A2AMessage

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

		switch req.Method {
		case "GetTask":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result": &kagent.A2ATask{
					ID:        taskID,
					ContextID: sessionID,
					Status: kagent.A2ATaskStatus{
						State: "TASK_STATE_INPUT_REQUIRED",
						Message: &kagent.A2AMessage{
							MessageID:  "pause-q-1",
							Role:       "ROLE_AGENT",
							Extensions: []string{kagent.ExtHITL},
							Metadata: map[string]any{
								kagent.ExtHITL: map[string]any{
									"type": "ask_user_request",
									"id":   questionID,
									"questions": []map[string]any{
										{"question": "Target environment?", "choices": []string{"staging", "production"}, "multiple": false},
										{"question": "Release note?", "choices": []string{}, "multiple": false},
									},
								},
							},
						},
					},
				},
			})

		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			msgCopy := p.Message
			mu.Lock()
			resumedMsg = &msgCopy
			mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        taskID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Deployed to staging."}}}},
				},
			})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	if err := rt.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	waitUntil(t, 5*time.Second, "command completed after replaying persisted question_answer", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, cmdID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	mu.Lock()
	got := resumedMsg
	mu.Unlock()
	if got == nil {
		t.Fatal("expected Recover to send ask_user_response to kagent")
	}
	wantMsgID := threads.KagentEventID("question-response:" + reqID)
	if got.MessageID != wantMsgID || got.TaskID != taskID || got.ContextID != sessionID {
		t.Fatalf("unexpected resumed message identity: %+v", got)
	}
	hitl := kagent.HITLPayload(got)
	if hitl == nil || hitl["type"] != "ask_user_response" || hitl["id"] != questionID {
		t.Fatalf("unexpected HITL payload: %+v", hitl)
	}
	answersJSON, _ := json.Marshal(hitl["answers"])
	if !strings.Contains(string(answersJSON), `"staging"`) || !strings.Contains(string(answersJSON), `"(Skipped by the user)"`) {
		t.Fatalf("unexpected replayed answers payload: %s", answersJSON)
	}
	events, _ := env.store.ListEvents(ctx, env.orgID, chat.ID)
	foundReply := false
	for _, ev := range events {
		if strings.Contains(string(ev.Event), "Deployed to staging.") {
			foundReply = true
		}
	}
	if !foundReply {
		t.Fatalf("expected resumed assistant reply persisted, events=%+v", events)
	}
}

// TestTranscriptPersistenceRequiredBeforeCompletingCommand verifies that settle retries
// transient DB persistence failures with bounded backoff, and on persistent failure refuses
// to mark turn_commands completed or clear live state so recovery can safely repair it.
func TestTranscriptPersistenceRequiredBeforeCompletingCommand(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	// Create a non-transactional PostgreSQL sequence (survives ROLLBACK!) and config table
	// to drive deterministic persistent & transient DB failure tests on thread_events.
	if _, err := pool.Exec(ctx, `
		CREATE SEQUENCE test_persist_attempt_seq START 1;
		CREATE TABLE test_persist_failures (
			fail_until bigint NOT NULL
		);
		INSERT INTO test_persist_failures (fail_until) VALUES (999);

		CREATE OR REPLACE FUNCTION test_fail_assistant_persist() RETURNS trigger AS $$
		DECLARE
			attempt_no bigint;
			limit_no bigint;
		BEGIN
			IF NEW.type = 'assistant_message' THEN
				attempt_no := nextval('test_persist_attempt_seq');
				SELECT fail_until INTO limit_no FROM test_persist_failures LIMIT 1;
				IF attempt_no <= limit_no THEN
					RAISE EXCEPTION 'simulated transient db failure on attempt %', attempt_no;
				END IF;
			END IF;
			RETURN NEW;
		END
		$$ LANGUAGE plpgsql;

		CREATE TRIGGER trg_test_fail_assistant_persist
			BEFORE INSERT ON thread_events
			FOR EACH ROW EXECUTE FUNCTION test_fail_assistant_persist();
	`); err != nil {
		t.Fatalf("install test trigger: %v", err)
	}
	readAttempts := func() int64 {
		var val int64
		var called bool
		_ = pool.QueryRow(ctx, `SELECT last_value, is_called FROM test_persist_attempt_seq`).Scan(&val, &called)
		if !called {
			return 0
		}
		return val
	}

	const replyText = "Critical answer that must never be dropped."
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

		switch req.Method {
		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			tid := "task-persist-" + p.Message.MessageID[:8]
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{ID: tid, ContextID: "sess-persist-1", Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
			})
			writeSSE(w, kagent.A2AUpdate{
				ArtifactUpdate: &kagent.A2AArtifactUpdate{
					TaskID: tid, ContextID: "sess-persist-1",
					Artifact: kagent.A2AArtifact{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: replyText}}},
				},
			})
			writeSSE(w, kagent.A2AUpdate{
				StatusUpdate: &kagent.A2AStatusUpdate{
					TaskID: tid, ContextID: "sess-persist-1", Final: true,
					Status: kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				},
			})
		case "GetTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result": &kagent.A2ATask{
					ID:        p.ID,
					ContextID: "sess-persist-1",
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: replyText}}}},
				},
			})
		}
	}))
	defer srv.Close()

	// Part A: Persistent failure exhausts 3 bounded retries and leaves command running + live buffer intact.
	chat1, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
	)
	m1 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat1.ID, threads.SubmitTurnRequest{
		MessageID: m1, Content: "do not lose reply",
	}); err != nil {
		t.Fatalf("Submit m1: %v", err)
	}
	waitUntil(t, 5*time.Second, "3 persist attempts exhausted", func() bool {
		return readAttempts() >= 3
	})
	// Wait briefly to ensure settle has fully exited after the 3rd failure.
	time.Sleep(80 * time.Millisecond)

	if attempts := readAttempts(); attempts != 3 {
		t.Fatalf("expected exactly 3 bounded persist attempts, got %d", attempts)
	}
	cmd1, err := env.store.GetTurnCommand(ctx, m1, chat1.ID)
	if err != nil || cmd1 == nil || cmd1.Status != "running" {
		t.Fatalf("command must remain running when transcript persistence fails, got %+v err=%v", cmd1, err)
	}
	var generating bool
	_ = pool.QueryRow(ctx, `SELECT generating FROM chats WHERE id = $1`, chat1.ID).Scan(&generating)
	if !generating {
		t.Fatal("chat.generating must remain true when transcript persistence fails")
	}
	if live := rt.LiveBuffers(chat1.ID); live.Text != replyText {
		t.Fatalf("expected live buffer preserved on failed persist, got %q", live.Text)
	}
	var runStatus string
	_ = pool.QueryRow(ctx, `SELECT status FROM agent_runs WHERE id = $1`, m1).Scan(&runStatus)
	if runStatus != "running" {
		t.Fatalf("expected agent_runs.status to remain 'running' after rolled-back settlement, got %q", runStatus)
	}
	rt.Close()

	// Clear DB failure -> startup Recover repairs and completes the command without losing the reply!
	if _, err := pool.Exec(ctx, `UPDATE test_persist_failures SET fail_until = 0; SELECT setval('test_persist_attempt_seq', 1, false);`); err != nil {
		t.Fatalf("clear failure trigger: %v", err)
	}
	rt2 := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
	)
	defer rt2.Close()
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover after DB recovery: %v", err)
	}
	waitUntil(t, 5*time.Second, "m1 repaired and completed after Recover", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat1.ID)
		return c != nil && c.Status == "completed"
	})
	events1, _ := env.store.ListEvents(ctx, env.orgID, chat1.ID)
	found1 := false
	for _, ev := range events1 {
		if strings.Contains(string(ev.Event), replyText) {
			found1 = true
		}
	}
	if !found1 {
		t.Fatalf("expected recovered reply persisted in thread_events, got %+v", events1)
	}

	// Part B: Transient failure on first 2 attempts succeeds on attempt 3 automatically.
	if _, err := pool.Exec(ctx, `UPDATE test_persist_failures SET fail_until = 2; SELECT setval('test_persist_attempt_seq', 1, false);`); err != nil {
		t.Fatalf("configure transient failure: %v", err)
	}
	chat2, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	m2 := crypto.UUIDv7()
	if _, err := rt2.Submit(ctx, env.orgID, env.userID, chat2.ID, threads.SubmitTurnRequest{
		MessageID: m2, Content: "transient db blip",
	}); err != nil {
		t.Fatalf("Submit m2: %v", err)
	}
	waitUntil(t, 5*time.Second, "m2 succeeded on retry attempt 3", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m2, chat2.ID)
		return c != nil && c.Status == "completed"
	})
	if attempts := readAttempts(); attempts != 3 {
		t.Fatalf("expected 3 attempts (2 failures + 1 success), got %d", attempts)
	}
}

// TestHostedTurnPersistsAgentRunsProjectionAndNotifies verifies that hosted Turns create
// an agent_runs row on admission, update it atomically on terminal settlement (succeeded,
// failed, cancelled), emit guild_agent_runs & guild_activity_list PG NOTIFY, and are
// visible through analytics.Store queries.
func TestHostedTurnPersistsAgentRunsProjectionAndNotifies(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()
	anStore := analytics.NewStore(pool)

	// Listen for PG NOTIFY events on guild_agent_runs and guild_activity_list.
	notifyHub := db.NewNotifyHub(ctx, env.connStr, nil)
	defer notifyHub.Close()
	if err := notifyHub.WaitReady(ctx); err != nil {
		t.Fatalf("notifyHub WaitReady: %v", err)
	}
	var notifyMu sync.Mutex
	var agentRunNotifies []string
	var activityListNotifies []string
	unsubRuns := notifyHub.Subscribe("guild_agent_runs", func(_, payload string) {
		notifyMu.Lock()
		agentRunNotifies = append(agentRunNotifies, payload)
		notifyMu.Unlock()
	})
	defer unsubRuns()
	unsubAct := notifyHub.Subscribe("guild_activity_list", func(_, payload string) {
		notifyMu.Lock()
		activityListNotifies = append(activityListNotifies, payload)
		notifyMu.Unlock()
	})
	defer unsubAct()

	turn1Started := make(chan struct{})
	var startOnce sync.Once
	turn1Release := make(chan struct{})
	cancelRelease := make(chan struct{})
	var cancelOnce sync.Once
	cancelStarted := make(chan struct{})
	var cancelStartOnce sync.Once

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

		switch req.Method {
		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			firstLine := strings.Split(p.Message.Parts[0].Text, "\n")[0]
			tid := "task-run-" + p.Message.MessageID[:8]
			sid := "sess-run-" + p.Message.MessageID[:8]
			w.Header().Set("Content-Type", "text/event-stream")

			switch firstLine {
			case "interactive-success":
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sid, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
				})
				startOnce.Do(func() { close(turn1Started) })
				<-turn1Release
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        tid,
						ContextID: sid,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Analysis complete."}}}},
						Metadata: map[string]any{
							kagent.ExtUsage: map[string]any{"inputTokens": 1200, "outputTokens": 300, "model": "gpt-5"},
						},
					},
				})
			case "routine-failure":
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        tid,
						ContextID: sid,
						Status: kagent.A2ATaskStatus{
							State:   "TASK_STATE_FAILED",
							Message: &kagent.A2AMessage{MessageID: "err-1", Role: "ROLE_AGENT", Parts: []kagent.A2APart{{Text: "upstream timeout"}}},
						},
					},
				})
			case "cancel-me":
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sid, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
				})
				cancelStartOnce.Do(func() { close(cancelStarted) })
				select {
				case <-cancelRelease:
				case <-r.Context().Done():
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sid, Status: kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"}},
				})
			default:
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        tid,
						ContextID: sid,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Custom agent reply."}}}},
					},
				})
			}

		case "CancelTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			cancelOnce.Do(func() { close(cancelRelease) })
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result":  &kagent.A2ATask{ID: p.ID, ContextID: "sess-cancel", Status: kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"}},
			})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	// 1. Interactive turn: running on admission -> succeeded on completion.
	chat, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	m1 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m1, Content: "interactive-success",
	}); err != nil {
		t.Fatalf("Submit interactive: %v", err)
	}
	<-turn1Started

	// While running: agent_runs row exists with status='running', trigger='message', and notifications fired!
	runRow, threadLink, err := anStore.GetRun(ctx, env.orgID, env.userID, false, m1)
	if err != nil {
		t.Fatalf("GetRun while running: %v", err)
	}
	if runRow.Status != "running" || runRow.Trigger != "message" || runRow.FinishedAt != nil || threadLink == nil || threadLink.ChatID != chat.ID {
		t.Fatalf("unexpected running agent_run: row=%+v thread=%+v", runRow, threadLink)
	}
	convs, _, _, err := anStore.ListConversations(ctx, analytics.ConversationFilters{OrgID: env.orgID, UserID: env.userID})
	if err != nil || len(convs) != 1 || convs[0].OpenRuns != 1 {
		t.Fatalf("expected 1 open run in activity conversations while running, got %+v err=%v", convs, err)
	}
	waitUntil(t, 3*time.Second, "admission PG NOTIFY on guild_agent_runs & guild_activity_list", func() bool {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		return len(agentRunNotifies) >= 1 && len(activityListNotifies) >= 1
	})
	notifyMu.Lock()
	admissionRunNotifies := len(agentRunNotifies)
	admissionActNotifies := len(activityListNotifies)
	notifyMu.Unlock()

	// Complete turn 1.
	close(turn1Release)
	waitUntil(t, 5*time.Second, "m1 completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat.ID)
		return c != nil && c.Status == "completed"
	})

	runRow, _, err = anStore.GetRun(ctx, env.orgID, env.userID, false, m1)
	if err != nil {
		t.Fatalf("GetRun after completion: %v", err)
	}
	if runRow.Status != "succeeded" || runRow.FinishedAt == nil || runRow.Tokens != 1500 || runRow.Summary == nil || *runRow.Summary != "Analysis complete." {
		t.Fatalf("unexpected completed agent_run: %+v", runRow)
	}
	var linkedUsageRunID *string
	_ = pool.QueryRow(ctx, `SELECT run_id::text FROM usage_events WHERE chat_id = $1 LIMIT 1`, chat.ID).Scan(&linkedUsageRunID)
	if linkedUsageRunID == nil || *linkedUsageRunID != m1 {
		t.Fatalf("expected usage_events.run_id=%s, got %v", m1, linkedUsageRunID)
	}
	waitUntil(t, 3*time.Second, "settlement PG NOTIFY on guild_agent_runs & guild_activity_list", func() bool {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		return len(agentRunNotifies) > admissionRunNotifies && len(activityListNotifies) > admissionActNotifies
	})

	// 2. Unattended routine failure: trigger='routine', status='failed', error_message populated.
	m2 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m2, Content: "routine-failure", Unattended: true,
	}); err != nil {
		t.Fatalf("Submit routine failure: %v", err)
	}
	waitUntil(t, 5*time.Second, "m2 failed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m2, chat.ID)
		return c != nil && c.Status == "failed"
	})
	failRun, _, err := anStore.GetRun(ctx, env.orgID, env.userID, false, m2)
	if err != nil {
		t.Fatalf("GetRun failed routine: %v", err)
	}
	if failRun.Trigger != "routine" || failRun.Status != "failed" || failRun.FinishedAt == nil ||
		failRun.ErrorMessage == nil || *failRun.ErrorMessage != "upstream timeout" {
		t.Fatalf("unexpected failed routine agent_run: %+v", failRun)
	}

	// 3. Cancelled turn: status='cancelled', finished_at populated.
	m3 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m3, Content: "cancel-me",
	}); err != nil {
		t.Fatalf("Submit cancel-me: %v", err)
	}
	<-cancelStarted
	if err := rt.Stop(ctx, env.orgID, env.userID, chat.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitUntil(t, 5*time.Second, "m3 cancelled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m3, chat.ID)
		return c != nil && c.Status == "cancelled"
	})
	cancelRun, _, err := anStore.GetRun(ctx, env.orgID, env.userID, false, m3)
	if err != nil {
		t.Fatalf("GetRun cancelled: %v", err)
	}
	if cancelRun.Status != "cancelled" || cancelRun.FinishedAt == nil {
		t.Fatalf("unexpected cancelled agent_run: %+v", cancelRun)
	}

	// Verify analytics.ListConversations counts all 3 runs (0 open, 1 failed).
	convs, _, _, err = anStore.ListConversations(ctx, analytics.ConversationFilters{OrgID: env.orgID, UserID: env.userID})
	if err != nil || len(convs) != 1 || convs[0].Runs != 3 || convs[0].OpenRuns != 0 || convs[0].FailedRuns != 1 {
		t.Fatalf("unexpected activity conversation run totals: %+v err=%v", convs, err)
	}

	// 4. Pre-existing agent_threads row preserves its exact agent_id.
	customAgentID := crypto.UUIDv7()
	customThreadID := crypto.UUIDv7()
	chatCustom, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility) VALUES ($1, $2, $3, 'Finance Helper', 'gpt-5', 'org')`,
		customAgentID, env.orgID, env.userID,
	); err != nil {
		t.Fatalf("insert custom agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type) VALUES ($1, $2, $3, $4, 'Finance Chat', 'user')`,
		customThreadID, customAgentID, chatCustom.ID, env.userID,
	); err != nil {
		t.Fatalf("insert custom agent_thread: %v", err)
	}
	m4 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatCustom.ID, threads.SubmitTurnRequest{
		MessageID: m4, Content: "custom-agent-turn",
	}); err != nil {
		t.Fatalf("Submit custom agent turn: %v", err)
	}
	waitUntil(t, 5*time.Second, "m4 completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m4, chatCustom.ID)
		return c != nil && c.Status == "completed"
	})
	customRun, _, err := anStore.GetRun(ctx, env.orgID, env.userID, false, m4)
	if err != nil {
		t.Fatalf("GetRun custom agent: %v", err)
	}
	if customRun.AgentID != customAgentID || customRun.ThreadID == nil || *customRun.ThreadID != customThreadID {
		t.Fatalf("expected run linked to existing agent=%s thread=%s, got %+v", customAgentID, customThreadID, customRun)
	}
}

// TestHostedRunIdentityIsolatesDistinctTargets verifies that hosted Run projection
// never reuses an arbitrary active org Agent or cross-attributes distinct kagent targets
// onto the same agent_id.
func TestHostedRunIdentityIsolatesDistinctTargets(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	// Seed an unrelated active org-visible Guild Agent that must NOT be hijacked by hosted targets.
	unrelatedAgentID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		 VALUES ($1, $2, $3, 'Unrelated Org Agent', 'gpt-5', 'org', false, 'active')`,
		unrelatedAgentID, env.orgID, env.userID,
	); err != nil {
		t.Fatalf("insert unrelated agent: %v", err)
	}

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
		if req.Method != "SendStreamingMessage" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{}}`))
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        "task-" + p.Message.MessageID[:8],
				ContextID: "sess-" + p.Message.MessageID[:8],
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "ok"}}}},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()), kagent.WithOrgSettings(env.orgStore))
	defer rt.Close()

	runTarget := func(target string) (chatID, cmdID string) {
		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat(%s): %v", target, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE chats SET kagent_agent = $2 WHERE id = $1::uuid`, chat.ID, target); err != nil {
			t.Fatalf("bind target %s: %v", target, err)
		}
		msgID := crypto.UUIDv7()
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msgID, Content: "hello " + target,
		}); err != nil {
			t.Fatalf("Submit(%s): %v", target, err)
		}
		waitUntil(t, 5*time.Second, "turn settled for "+target, func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
			return c != nil && c.Status == "completed"
		})
		return chat.ID, msgID
	}

	_, runA1 := runTarget("kagent/target-alpha")
	_, runB := runTarget("kagent/target-beta")
	_, runA2 := runTarget("kagent/target-alpha")

	anStore := analytics.NewStore(pool)
	gotA1, _, err := anStore.GetRun(ctx, env.orgID, env.userID, true, runA1)
	if err != nil {
		t.Fatalf("GetRun A1: %v", err)
	}
	gotB, _, err := anStore.GetRun(ctx, env.orgID, env.userID, true, runB)
	if err != nil {
		t.Fatalf("GetRun B: %v", err)
	}
	gotA2, _, err := anStore.GetRun(ctx, env.orgID, env.userID, true, runA2)
	if err != nil {
		t.Fatalf("GetRun A2: %v", err)
	}

	wantAlpha := threads.KagentEventID("hosted-agent:" + env.orgID + ":kagent/target-alpha")
	wantBeta := threads.KagentEventID("hosted-agent:" + env.orgID + ":kagent/target-beta")

	if gotA1.AgentID != wantAlpha {
		t.Fatalf("expected target-alpha run agent_id=%s, got %s (unrelated=%s)", wantAlpha, gotA1.AgentID, unrelatedAgentID)
	}
	if gotB.AgentID != wantBeta {
		t.Fatalf("expected target-beta run agent_id=%s, got %s (alpha=%s unrelated=%s)", wantBeta, gotB.AgentID, wantAlpha, unrelatedAgentID)
	}
	if gotA1.AgentID == gotB.AgentID {
		t.Fatalf("distinct targets must never share an agent_id: both got %s", gotA1.AgentID)
	}
	if gotA2.AgentID != wantAlpha {
		t.Fatalf("expected second target-alpha run to reuse %s, got %s", wantAlpha, gotA2.AgentID)
	}
}

// TestEmptyAssistantBlocksSerializedAsArray verifies that cancelled Turns before
// any text/reasoning and attachment-only Turns always persist "blocks": [] in
// thread_events and never serialize "blocks": null.
func TestEmptyAssistantBlocksSerializedAsArray(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	cancelStarted := make(chan struct{})
	var cancelStartOnce sync.Once
	cancelRelease := make(chan struct{})
	var cancelReleaseOnce sync.Once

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

		switch req.Method {
		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			firstLine := strings.Split(p.Message.Parts[0].Text, "\n")[0]
			tid := "task-empty-" + p.Message.MessageID[:8]
			const sessID = "sess-empty-blocks"
			w.Header().Set("Content-Type", "text/event-stream")

			switch firstLine {
			case "cancel-before-text":
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
				})
				cancelStartOnce.Do(func() { close(cancelStarted) })
				select {
				case <-cancelRelease:
				case <-r.Context().Done():
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"}},
				})

			case "attachment-only":
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
				})
				_, serr := env.store.StageHostedAttachment(ctx, env.objs, threads.HostedFileScope{
					OrgID:     env.orgID,
					UserID:    env.userID,
					ChatID:    chat.ID,
					CommandID: p.Message.MessageID,
					AuthorID:  env.userID,
				}, "report.csv", "text/csv", []byte("a,b\n1,2\n"))
				if serr != nil {
					t.Errorf("StageHostedAttachment: %v", serr)
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{ID: tid, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"}},
				})
			}

		case "CancelTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			cancelReleaseOnce.Do(func() { close(cancelRelease) })
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result":  &kagent.A2ATask{ID: p.ID, ContextID: "sess-empty-blocks", Status: kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"}},
			})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	// 1. Cancelled Turn before any text or reasoning.
	mCancel := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: mCancel, Content: "cancel-before-text",
	}); err != nil {
		t.Fatalf("Submit cancel-before-text: %v", err)
	}
	<-cancelStarted
	if err := rt.Stop(ctx, env.orgID, env.userID, chat.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitUntil(t, 5*time.Second, "cancelled turn settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mCancel, chat.ID)
		return c != nil && c.Status == "cancelled"
	})

	// 2. Attachment-only Turn with no text or reasoning.
	mAttach := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: mAttach, Content: "attachment-only",
	}); err != nil {
		t.Fatalf("Submit attachment-only: %v", err)
	}
	waitUntil(t, 5*time.Second, "attachment-only turn settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mAttach, chat.ID)
		return c != nil && c.Status == "completed"
	})

	assertEmptyBlocksArray := func(cmdID string, expectInterrupted, expectAttachment bool) {
		t.Helper()
		var rawPayload []byte
		evID := threads.KagentEventID("result:" + cmdID)
		if err := env.store.Pool().QueryRow(ctx,
			`SELECT payload FROM thread_events WHERE id = $1::uuid AND chat_id = $2::uuid`,
			evID, chat.ID,
		).Scan(&rawPayload); err != nil {
			t.Fatalf("load thread_event %s: %v", evID, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawPayload, &fields); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		blocksRaw := strings.TrimSpace(string(fields["blocks"]))
		if blocksRaw != "[]" {
			t.Fatalf("command %s: expected blocks to serialize as [], got %s (full payload: %s)", cmdID, blocksRaw, rawPayload)
		}
		if expectInterrupted && strings.TrimSpace(string(fields["interrupted"])) != "true" {
			t.Fatalf("command %s: expected interrupted=true, got %s", cmdID, rawPayload)
		}
		if expectAttachment && !strings.Contains(string(fields["attachments"]), "report.csv") {
			t.Fatalf("command %s: expected report.csv attachment chip, got %s", cmdID, rawPayload)
		}
	}

	assertEmptyBlocksArray(mCancel, true, false)
	assertEmptyBlocksArray(mAttach, false, true)
}

// TestTelemetryEmitterAndW3CTraceparentPropagation verifies that hosted Turns send a valid
// W3C traceparent header on kagent A2A requests (reusing the same trace context across HITL
// resumes) and export matching OTLP Run spans on both succeeded and failed Turns.
func TestTelemetryEmitterAndW3CTraceparentPropagation(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	type otlpKV struct {
		Key   string `json:"key"`
		Value struct {
			StringValue *string `json:"stringValue"`
			IntValue    *string `json:"intValue"`
		} `json:"value"`
	}
	type otlpSpan struct {
		TraceID    string   `json:"traceId"`
		SpanID     string   `json:"spanId"`
		Name       string   `json:"name"`
		Attributes []otlpKV `json:"attributes"`
		Status     struct {
			Code int `json:"code"`
		} `json:"status"`
	}
	type otlpReq struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Scope struct {
					Name string `json:"name"`
				} `json:"scope"`
				Spans []otlpSpan `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}

	var otlpMu sync.Mutex
	var exportedSpans []otlpSpan
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req otlpReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		otlpMu.Lock()
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				exportedSpans = append(exportedSpans, ss.Spans...)
			}
		}
		otlpMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	emitter := telemetry.NewEmitter(otlpSrv.URL, true, true, nil)

	type recordedRPC struct {
		method      string
		traceparent string
	}
	var rpcMu sync.Mutex
	var rpcs []recordedRPC

	pauseTask := &kagent.A2ATask{
		ID:        "task-trace-ok",
		ContextID: "sess-trace-1",
		Status: kagent.A2ATaskStatus{
			State: "TASK_STATE_INPUT_REQUIRED",
			Message: &kagent.A2AMessage{
				MessageID:  "pause-trace-1",
				Role:       "ROLE_AGENT",
				Extensions: []string{kagent.ExtHITL},
				Metadata: map[string]any{
					kagent.ExtHITL: map[string]any{
						"type": "tool_approval_request",
						"tools": []map[string]any{
							{"id": "call-ok", "name": "github_create_issue", "args": map[string]any{"title": "hello"}},
						},
					},
				},
			},
		},
	}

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

		rpcMu.Lock()
		rpcs = append(rpcs, recordedRPC{method: req.Method, traceparent: r.Header.Get("traceparent")})
		rpcMu.Unlock()

		switch req.Method {
		case "GetTask":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "1", "result": pauseTask})

		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "text/event-stream")

			if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        "task-trace-ok",
						ContextID: "sess-trace-1",
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Issue created."}}}},
					},
				})
				return
			}

			firstLine := strings.Split(p.Message.Parts[0].Text, "\n")[0]
			if firstLine == "trace-succeed" {
				writeSSE(w, kagent.A2AUpdate{Task: pauseTask})
				return
			}
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-trace-fail",
					ContextID: "sess-trace-1",
					Status: kagent.A2ATaskStatus{
						State:   "TASK_STATE_FAILED",
						Message: &kagent.A2AMessage{MessageID: "err-trace", Role: "ROLE_AGENT", Parts: []kagent.A2APart{{Text: "upstream quota exceeded"}}},
					},
				},
			})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithTelemetryEmitter(emitter),
	)
	defer rt.Close()

	// 1. Succeeded Turn with HITL approval pause + resume.
	m1 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m1, Content: "trace-succeed",
	}); err != nil {
		t.Fatalf("Submit m1: %v", err)
	}
	callID := "kagent:task-trace-ok:call-ok"
	waitUntil(t, 5*time.Second, "approval_request persisted", func() bool {
		events, _ := env.store.ListEvents(ctx, env.orgID, chat.ID)
		for _, ev := range events {
			if strings.Contains(string(ev.Event), callID) {
				return true
			}
		}
		return false
	})
	if _, _, err := env.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "approval_decision", map[string]any{
		"type":     "approval_decision",
		"call_id":  callID,
		"approved": true,
		"expired":  false,
	}); err != nil {
		t.Fatalf("append approval_decision: %v", err)
	}
	if err := rt.ResolveApproval(ctx, chat.ID, callID); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	waitUntil(t, 5*time.Second, "m1 completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat.ID)
		return c != nil && c.Status == "completed"
	})

	// 2. Failed Turn.
	m2 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m2, Content: "trace-fail",
	}); err != nil {
		t.Fatalf("Submit m2: %v", err)
	}
	waitUntil(t, 5*time.Second, "m2 failed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m2, chat.ID)
		return c != nil && c.Status == "failed"
	})

	emitter.Drain(ctx)

	w3cRe := regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-01$`)
	rpcMu.Lock()
	gotRPCs := append([]recordedRPC(nil), rpcs...)
	rpcMu.Unlock()
	if len(gotRPCs) < 4 {
		t.Fatalf("expected at least 4 A2A RPCs (send, getTask, resume, fail-send), got %+v", gotRPCs)
	}
	for i, rpc := range gotRPCs {
		if !w3cRe.MatchString(rpc.traceparent) {
			t.Fatalf("rpc[%d] (%s) invalid traceparent %q", i, rpc.method, rpc.traceparent)
		}
	}
	tp1 := gotRPCs[0].traceparent
	if gotRPCs[1].traceparent != tp1 || gotRPCs[2].traceparent != tp1 {
		t.Fatalf("expected HITL GetTask & resume to reuse turn 1 traceparent %q, got %+v", tp1, gotRPCs[:3])
	}
	tp2 := gotRPCs[len(gotRPCs)-1].traceparent
	if tp2 == tp1 {
		t.Fatalf("expected distinct traceparent for turn 2, got identical %q", tp2)
	}

	otlpMu.Lock()
	spans := append([]otlpSpan(nil), exportedSpans...)
	otlpMu.Unlock()
	if len(spans) != 2 {
		t.Fatalf("expected 2 exported OTLP spans, got %d", len(spans))
	}

	attrMap := func(s otlpSpan) map[string]string {
		out := make(map[string]string, len(s.Attributes))
		for _, kv := range s.Attributes {
			if kv.Value.StringValue != nil {
				out[kv.Key] = *kv.Value.StringValue
			} else if kv.Value.IntValue != nil {
				out[kv.Key] = *kv.Value.IntValue
			}
		}
		return out
	}

	byRun := make(map[string]otlpSpan, 2)
	for _, sp := range spans {
		attrs := attrMap(sp)
		byRun[attrs["guild.run.id"]] = sp
	}

	sp1, ok := byRun[m1]
	if !ok {
		t.Fatalf("missing exported span for succeeded turn %s (spans=%+v)", m1, spans)
	}
	tp1Parts := strings.Split(tp1, "-")
	if sp1.TraceID != tp1Parts[1] || sp1.SpanID != tp1Parts[2] {
		t.Fatalf("span 1 trace/span (%s/%s) does not match traceparent %q", sp1.TraceID, sp1.SpanID, tp1)
	}
	if sp1.Status.Code != 0 {
		t.Fatalf("expected succeeded span status code 0, got %d", sp1.Status.Code)
	}
	a1 := attrMap(sp1)
	if a1["guild.org.id"] != env.orgID || a1["user.id"] != env.userID || a1["user.email"] != "alice@example.com" ||
		a1["a2a.task.id"] != "task-trace-ok" || a1["guild.run.status"] != "succeeded" || a1["guild.approvals.approved"] != "1" {
		t.Fatalf("unexpected succeeded span attributes: %+v", a1)
	}

	sp2, ok := byRun[m2]
	if !ok {
		t.Fatalf("missing exported span for failed turn %s (spans=%+v)", m2, spans)
	}
	tp2Parts := strings.Split(tp2, "-")
	if sp2.TraceID != tp2Parts[1] || sp2.SpanID != tp2Parts[2] {
		t.Fatalf("span 2 trace/span (%s/%s) does not match traceparent %q", sp2.TraceID, sp2.SpanID, tp2)
	}
	if sp2.Status.Code != 2 {
		t.Fatalf("expected failed span status code 2, got %d", sp2.Status.Code)
	}
	a2 := attrMap(sp2)
	if a2["a2a.task.id"] != "task-trace-fail" || a2["guild.run.status"] != "failed" ||
		a2["error.type"] != "operation_failed" || a2["gen_ai.output.messages"] != "upstream quota exceeded" {
		t.Fatalf("unexpected failed span attributes: %+v", a2)
	}
}

// TestMachineApprovalPauseBindingAndFailClosed verifies that handlePause records the
// immutable Project target tuple (project_id, machine_id, folder_path) and canonical
// args_hash on paired-Machine write/exec approval_request events, and fails closed with
// an immediate denial when no Project is bound to the Thread.
func TestMachineApprovalPauseBindingAndFailClosed(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	const machineID = "machine-alpha"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2::uuid, $3::uuid, 'WORKSTATION-A')`,
		machineID, env.orgID, env.userID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}

	projA := crypto.UUIDv7()
	projB := crypto.UUIDv7()
	const folderA = "/home/user/repo-a"
	const folderB = "/home/user/repo-b"
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, user_id, org_id, name, folder, machine_id) VALUES
		 ($1::uuid, $3::uuid, $4::uuid, 'Repo A', $5, $6),
		 ($2::uuid, $3::uuid, $4::uuid, 'Repo B', $7, $6)`,
		projA, projB, env.userID, env.orgID, folderA, machineID, folderB,
	); err != nil {
		t.Fatalf("insert projects: %v", err)
	}

	var mu sync.Mutex
	var unboundDenySaw bool
	var unboundDenyApproved bool
	var unboundDenyReason string

	execArgs := map[string]any{"timeout_ms": 5000, "command": "git status"}
	writeArgs := map[string]any{"path": "notes.txt", "content": "hello"}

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
		if req.Method != "SendStreamingMessage" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{}}`))
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")

		if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
			mu.Lock()
			unboundDenySaw = true
			if arr, ok := hitl["approvals"].([]any); ok && len(arr) > 0 {
				if item, ok := arr[0].(map[string]any); ok {
					unboundDenyApproved, _ = item["approved"].(bool)
					unboundDenyReason, _ = item["rejection_reason"].(string)
				}
			}
			mu.Unlock()
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        p.Message.TaskID,
					ContextID: p.Message.ContextID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Denied without project."}}}},
				},
			})
			return
		}

		firstLine := strings.Split(p.Message.Parts[0].Text, "\n")[0]
		switch firstLine {
		case "pause-immutable":
			// Simulate thread retarget & project folder mutation BEFORE pause arrives:
			// handlePause must honor the immutable machine_binding captured on turn_commands!
			_, _ = pool.Exec(ctx, `UPDATE chats SET project_id = $2::uuid WHERE id = (SELECT chat_id FROM turn_commands WHERE id = $1::uuid)`, p.Message.MessageID, projB)
			_, _ = pool.Exec(ctx, `UPDATE projects SET folder = '/home/user/mutated-a' WHERE id = $1::uuid`, projA)
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-imm-1",
					ContextID: "sess-imm-1",
					Status: kagent.A2ATaskStatus{
						State: "TASK_STATE_INPUT_REQUIRED",
						Message: &kagent.A2AMessage{
							MessageID:  "pause-imm-1",
							Role:       "ROLE_AGENT",
							Extensions: []string{kagent.ExtHITL},
							Metadata: map[string]any{
								kagent.ExtHITL: map[string]any{
									"type": "tool_approval_request",
									"tools": []map[string]any{
										{"id": "call-exec-1", "name": "project_exec", "args": execArgs},
									},
								},
							},
						},
					},
				},
			})

		case "pause-fallback":
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-fb-1",
					ContextID: "sess-fb-1",
					Status: kagent.A2ATaskStatus{
						State: "TASK_STATE_INPUT_REQUIRED",
						Message: &kagent.A2AMessage{
							MessageID:  "pause-fb-1",
							Role:       "ROLE_AGENT",
							Extensions: []string{kagent.ExtHITL},
							Metadata: map[string]any{
								kagent.ExtHITL: map[string]any{
									"type": "tool_approval_request",
									"tools": []map[string]any{
										{"id": "call-write-1", "name": "project_write", "args": writeArgs},
									},
								},
							},
						},
					},
				},
			})

		case "pause-unbound":
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-unbound-1",
					ContextID: "sess-unbound-1",
					Status: kagent.A2ATaskStatus{
						State: "TASK_STATE_INPUT_REQUIRED",
						Message: &kagent.A2AMessage{
							MessageID:  "pause-unbound-1",
							Role:       "ROLE_AGENT",
							Extensions: []string{kagent.ExtHITL},
							Metadata: map[string]any{
								kagent.ExtHITL: map[string]any{
									"type": "tool_approval_request",
									"tools": []map[string]any{
										{"id": "call-edit-unbound", "name": "project_edit", "args": map[string]any{"path": "a.txt", "old_text": "x", "new_text": "y"}},
									},
								},
							},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	// Case A: Immutable machine_binding persisted on turn_commands is preserved even after
	// chats.project_id and projects.folder are mutated mid-turn.
	chatImm, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	if err != nil {
		t.Fatalf("CreateChat imm: %v", err)
	}
	mImm := crypto.UUIDv7()
	if _, err := env.store.AcceptTurnCommand(ctx, mImm, env.orgID, env.userID, chatImm.ID,
		threads.SubmitTurnRequest{MessageID: mImm, Content: "pause-immutable"},
		threads.TurnPayload{UserMessage: "pause-immutable", KagentTarget: "kagent/guild-assistant", ProjectID: &projA},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand immutable: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE turn_commands
		 SET payload = payload || jsonb_build_object('machine_binding', jsonb_build_array($2::text, $3::text, $4::text))
		 WHERE id = $1::uuid`,
		mImm, projA, machineID, folderA,
	); err != nil {
		t.Fatalf("seed machine_binding: %v", err)
	}
	if err := rt.Recover(ctx); err != nil {
		t.Fatalf("Recover to dispatch mImm: %v", err)
	}

	immCallID := "kagent:task-imm-1:call-exec-1"
	immEvID := threads.KagentEventID("approval:" + immCallID)
	waitUntil(t, 5*time.Second, "immutable approval_request persisted", func() bool {
		var exists bool
		_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid)`, immEvID).Scan(&exists)
		return exists
	})
	var immPayload map[string]any
	var immRaw []byte
	if err := pool.QueryRow(ctx, `SELECT payload FROM thread_events WHERE id = $1::uuid`, immEvID).Scan(&immRaw); err != nil {
		t.Fatalf("read imm approval_request: %v", err)
	}
	_ = json.Unmarshal(immRaw, &immPayload)
	wantExecCanon, wantExecHash, err := machines.ArgsHash(execArgs)
	if err != nil {
		t.Fatalf("ArgsHash(execArgs): %v", err)
	}
	if immPayload["project_id"] != projA || immPayload["machine_id"] != machineID || immPayload["folder_path"] != folderA {
		t.Fatalf("expected immutable Project A binding (%s, %s, %s), got %+v", projA, machineID, folderA, immPayload)
	}
	if immPayload["arguments"] != wantExecCanon || immPayload["args_hash"] != wantExecHash {
		t.Fatalf("expected canonical args %q and hash %q, got %+v", wantExecCanon, wantExecHash, immPayload)
	}

	// Case B: Fallback to chats JOIN projects when machine_binding is not yet on turn_commands.
	chatFB, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projB)
	if err != nil {
		t.Fatalf("CreateChat fb: %v", err)
	}
	mFB := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatFB.ID, threads.SubmitTurnRequest{
		MessageID: mFB, Content: "pause-fallback",
	}); err != nil {
		t.Fatalf("Submit fallback: %v", err)
	}
	fbCallID := "kagent:task-fb-1:call-write-1"
	fbEvID := threads.KagentEventID("approval:" + fbCallID)
	waitUntil(t, 5*time.Second, "fallback approval_request persisted", func() bool {
		var exists bool
		_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid)`, fbEvID).Scan(&exists)
		return exists
	})
	var fbPayload map[string]any
	var fbRaw []byte
	if err := pool.QueryRow(ctx, `SELECT payload FROM thread_events WHERE id = $1::uuid`, fbEvID).Scan(&fbRaw); err != nil {
		t.Fatalf("read fb approval_request: %v", err)
	}
	_ = json.Unmarshal(fbRaw, &fbPayload)
	wantWriteCanon, wantWriteHash, err := machines.ArgsHash(writeArgs)
	if err != nil {
		t.Fatalf("ArgsHash(writeArgs): %v", err)
	}
	if fbPayload["project_id"] != projB || fbPayload["machine_id"] != machineID || fbPayload["folder_path"] != folderB {
		t.Fatalf("expected fallback Project B binding (%s, %s, %s), got %+v", projB, machineID, folderB, fbPayload)
	}
	if fbPayload["arguments"] != wantWriteCanon || fbPayload["args_hash"] != wantWriteHash {
		t.Fatalf("expected canonical args %q and hash %q, got %+v", wantWriteCanon, wantWriteHash, fbPayload)
	}
	var lockedBinding threads.MachineBinding
	var lockedRaw []byte
	_ = pool.QueryRow(ctx, `SELECT payload->'machine_binding' FROM turn_commands WHERE id = $1::uuid`, mFB).Scan(&lockedRaw)
	if err := json.Unmarshal(lockedRaw, &lockedBinding); err != nil {
		t.Fatalf("unmarshal locked machine_binding %s: %v", string(lockedRaw), err)
	}
	if lockedBinding.ProjectID != projB || lockedBinding.MachineID != machineID || lockedBinding.FolderPath != folderB {
		t.Fatalf("expected turn_commands.payload.machine_binding locked to (%s, %s, %s), got %+v", projB, machineID, folderB, lockedBinding)
	}

	// Verify machines.ApprovalStore.Claim accepts the approval recorded by handlePause once approved!
	if _, _, err := env.store.AppendEvent(ctx, chatFB.ID, crypto.UUIDv7(), "approval_decision", map[string]any{
		"type":     "approval_decision",
		"call_id":  fbCallID,
		"approved": true,
		"expired":  false,
	}); err != nil {
		t.Fatalf("append approval_decision for fb: %v", err)
	}
	approvalStore := machines.NewApprovalStore(pool)
	claimed, err := approvalStore.Claim(ctx, machines.ApprovalClaim{
		OrgID:      env.orgID,
		UserID:     env.userID,
		ChatID:     chatFB.ID,
		ProjectID:  projB,
		MachineID:  machineID,
		FolderPath: folderB,
		TaskID:     "task-fb-1",
		Tool:       "project_write",
		Args:       wantWriteCanon,
		ArgsHash:   wantWriteHash,
	})
	if err != nil || !claimed {
		t.Fatalf("expected ApprovalStore.Claim to succeed for handlePause approval_request, got claimed=%v err=%v", claimed, err)
	}

	// Case C: Unbound Thread (no Project) fails closed — denies immediately and persists NO approval_request.
	chatUnbound, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	mUnbound := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatUnbound.ID, threads.SubmitTurnRequest{
		MessageID: mUnbound, Content: "pause-unbound",
	}); err != nil {
		t.Fatalf("Submit unbound: %v", err)
	}
	waitUntil(t, 5*time.Second, "unbound turn settled after immediate denial", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mUnbound, chatUnbound.ID)
		return c != nil && c.Status == "completed"
	})

	mu.Lock()
	sawDeny := unboundDenySaw
	approved := unboundDenyApproved
	reason := unboundDenyReason
	mu.Unlock()
	if !sawDeny || approved || reason == "" {
		t.Fatalf("expected immediate denial for unbound machine tool pause (saw=%v approved=%v reason=%q)", sawDeny, approved, reason)
	}
	events, _ := env.store.ListEvents(ctx, env.orgID, chatUnbound.ID)
	for _, ev := range events {
		var raw map[string]any
		_ = json.Unmarshal(ev.Event, &raw)
		if raw["type"] == "approval_request" {
			t.Fatalf("unbound machine tool pause must NOT persist approval_request, got: %s", string(ev.Event))
		}
	}
}
