package kagent_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/kagent"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/telemetry"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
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

	sink := &recordingStreamSink{}
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithStreamSink(sink),
	)
	defer rt.Close()

	// Mode 1: GetTask fails -> streamed replace+append text, reasoning & tool call must be persisted.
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
	wantToolCallID := threads.KagentEventID("tool:" + m1 + ":call-1")
	wantToolEventID := threads.KagentEventID("tool_call:" + wantToolCallID)
	wantStepEventID := threads.KagentEventID("step:" + m1 + ":art-main")
	var m1Event map[string]any
	var stepEvent map[string]any
	var stepSeq, toolSeq int64
	var toolEventRaw string
	for _, ev := range events {
		if ev.ID == threads.KagentEventID("result:"+m1) {
			_ = json.Unmarshal(ev.Event, &m1Event)
		}
		if ev.ID == wantStepEventID {
			_ = json.Unmarshal(ev.Event, &stepEvent)
			stepSeq = ev.Seq
		}
		if ev.ID == wantToolEventID {
			toolEventRaw = string(ev.Event)
			toolSeq = ev.Seq
		}
	}
	if m1Event == nil || stepEvent == nil {
		t.Fatalf("expected persisted step and result assistant_messages for %s, got events=%+v", m1, events)
	}
	if stepSeq >= toolSeq {
		t.Fatalf("expected pre-tool step event seq (%d) before tool_call seq (%d)", stepSeq, toolSeq)
	}
	rawEv, _ := json.Marshal(stepEvent)
	if !strings.Contains(string(rawEv), "Hello from streamed deltas!") || strings.Contains(string(rawEv), "stale draft") {
		t.Fatalf("expected replaced+appended streamed text without stale draft, got %s", rawEv)
	}
	if !strings.Contains(string(rawEv), "Verified repository layout.") {
		t.Fatalf("expected streamed reasoning summary preserved, got %s", rawEv)
	}
	var toolEv map[string]any
	if toolEventRaw != "" {
		_ = json.Unmarshal([]byte(toolEventRaw), &toolEv)
	}
	toolBlocks, _ := toolEv["blocks"].([]any)
	var firstToolBlock map[string]any
	if len(toolBlocks) == 1 {
		firstToolBlock, _ = toolBlocks[0].(map[string]any)
	}
	if toolEv == nil || toolEv["type"] != "assistant_message" || firstToolBlock == nil ||
		firstToolBlock["type"] != "tool_call" || firstToolBlock["id"] != wantToolCallID || firstToolBlock["name"] != "project_read" {
		t.Fatalf("expected art-tool projected into durable tool_call assistant_message, got %q", toolEventRaw)
	}
	startedCount := 0
	resetCount := 0
	for _, ev := range sink.snapshot() {
		if ev.kind == "tool_started" && ev.callID == wantToolCallID {
			startedCount++
		}
		if ev.kind == "reset" {
			resetCount++
		}
	}
	if startedCount != 1 {
		t.Fatalf("expected exactly 1 live tool_started for art-tool call-1, got %d", startedCount)
	}
	if resetCount != 2 {
		t.Fatalf("expected 2 live resets (stale draft replacement + pre-tool step commit), got %d", resetCount)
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
	if customRun.AgentID == nil || *customRun.AgentID != customAgentID || customRun.ThreadID == nil || *customRun.ThreadID != customThreadID {
		t.Fatalf("expected run linked to existing agent=%s thread=%s, got %+v", customAgentID, customThreadID, customRun)
	}
}

// TestHostedRunIdentityIsolatesDistinctTargets verifies that hosted Run projection
// records kagent_agent and chat_id directly on agent_runs without synthesizing
// shadow rows in agents or agent_threads, and never hijacks an unrelated org Agent.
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

	if gotA1.AgentID != nil {
		t.Fatalf("expected target-alpha run agent_id=nil (no shadow agent), got %q (unrelated=%s)", *gotA1.AgentID, unrelatedAgentID)
	}
	if gotB.AgentID != nil {
		t.Fatalf("expected target-beta run agent_id=nil (no shadow agent), got %q (unrelated=%s)", *gotB.AgentID, unrelatedAgentID)
	}
	if gotA2.AgentID != nil {
		t.Fatalf("expected second target-alpha run agent_id=nil, got %q", *gotA2.AgentID)
	}
	if gotA1.KagentAgent == nil || *gotA1.KagentAgent != "kagent/target-alpha" {
		t.Fatalf("expected target-alpha kagent_agent, got %v", gotA1.KagentAgent)
	}
	if gotA1.AgentName == nil || *gotA1.AgentName != "target-alpha" {
		t.Fatalf("expected target-alpha agent_name, got %v", gotA1.AgentName)
	}
	if gotB.KagentAgent == nil || *gotB.KagentAgent != "kagent/target-beta" {
		t.Fatalf("expected target-beta kagent_agent, got %v", gotB.KagentAgent)
	}
	if gotB.AgentName == nil || *gotB.AgentName != "target-beta" {
		t.Fatalf("expected target-beta agent_name, got %v", gotB.AgentName)
	}
	if gotA2.KagentAgent == nil || *gotA2.KagentAgent != "kagent/target-alpha" {
		t.Fatalf("expected second target-alpha kagent_agent, got %v", gotA2.KagentAgent)
	}
	var totalAgents, totalAgentThreads int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM agents WHERE org_id = $1::uuid`, env.orgID).Scan(&totalAgents); err != nil {
		t.Fatalf("count agents: %v", err)
	}
	if totalAgents != 1 {
		t.Fatalf("expected only the 1 seeded unrelated agent (zero shadow rows), got %d", totalAgents)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_threads`).Scan(&totalAgentThreads); err != nil {
		t.Fatalf("count agent_threads: %v", err)
	}
	if totalAgentThreads != 0 {
		t.Fatalf("expected zero shadow agent_threads rows, got %d", totalAgentThreads)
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

	rt.Close()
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

type recordedStreamEvent struct {
	kind      string // delta, thinking_delta, tool_started, tool_completed, reset, done
	chatID    string
	commandID string
	content   string
	callID    string
	name      string
	arguments string
	executor  string
	isError   bool
	messageID string
}

type recordingStreamSink struct {
	mu     sync.Mutex
	events []recordedStreamEvent
}

func (s *recordingStreamSink) OnLiveDelta(chatID, commandID, kind, content string) {
	s.mu.Lock()
	s.events = append(s.events, recordedStreamEvent{
		kind: kind, chatID: chatID, commandID: commandID, content: content,
	})
	s.mu.Unlock()
}

func (s *recordingStreamSink) OnLivePhase(chatID, commandID, phase string) {
	s.mu.Lock()
	s.events = append(s.events, recordedStreamEvent{
		kind: "phase", chatID: chatID, commandID: commandID, content: phase,
	})
	s.mu.Unlock()
}

func (s *recordingStreamSink) OnLiveToolStarted(chatID, commandID, callID, name, arguments, executor string) {
	s.mu.Lock()
	s.events = append(s.events, recordedStreamEvent{
		kind: "tool_started", chatID: chatID, commandID: commandID,
		callID: callID, name: name, arguments: arguments, executor: executor,
	})
	s.mu.Unlock()
}

func (s *recordingStreamSink) OnLiveToolCompleted(chatID, commandID, callID, name, content string, isError bool) {
	s.mu.Lock()
	s.events = append(s.events, recordedStreamEvent{
		kind: "tool_completed", chatID: chatID, commandID: commandID,
		callID: callID, name: name, content: content, isError: isError,
	})
	s.mu.Unlock()
}

func (s *recordingStreamSink) OnLiveReset(chatID, commandID string) {
	s.mu.Lock()
	s.events = append(s.events, recordedStreamEvent{
		kind: "reset", chatID: chatID, commandID: commandID,
	})
	s.mu.Unlock()
}

func (s *recordingStreamSink) OnLiveDone(chatID, commandID, messageID string) {
	s.mu.Lock()
	s.events = append(s.events, recordedStreamEvent{
		kind: "done", chatID: chatID, commandID: commandID, messageID: messageID,
	})
	s.mu.Unlock()
}

func (s *recordingStreamSink) snapshot() []recordedStreamEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedStreamEvent(nil), s.events...)
}

// TestStructuredToolActivityProjectionAndDeduplication verifies that structured A2A
// function_call and function_response parts (from ArtifactUpdate, StatusUpdate, and Task
// history/artifacts) are projected into durable thread_events and live StreamSink tool
// frames without duplicates, while skipping ask_user and ADK confirmation placeholders.
func TestStructuredToolActivityProjectionAndDeduplication(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	fc1Call := kagent.A2APart{
		Data:     map[string]any{"id": "fc-1", "name": "project_read", "args": map[string]any{"path": "README.md"}},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
	}
	fcAskCall := kagent.A2APart{
		Data:     map[string]any{"id": "fc-ask", "name": "ask_user", "args": map[string]any{"question": "env?"}},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
	}
	fc1ConfirmPlaceholder := kagent.A2APart{
		Data: map[string]any{
			"id":   "fc-1",
			"name": "project_read",
			"response": map[string]any{
				"error": `error tool "project_read" requires confirmation, please approve or reject`,
			},
		},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_response"},
	}
	fc2Call := kagent.A2APart{
		Data:     map[string]any{"id": "fc-2", "name": "read_file", "args": map[string]any{"path": "main.go"}},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
	}
	fc1Resp := kagent.A2APart{
		Data:     map[string]any{"id": "fc-1", "name": "project_read", "response": "file body ok"},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_response"},
	}
	fc2Resp := kagent.A2APart{
		Data:     map[string]any{"id": "fc-2", "name": "read_file", "response": map[string]any{"isError": true, "message": "not found"}},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_response"},
	}
	fc3Call := kagent.A2APart{
		Data:     map[string]any{"id": "fc-3", "name": "web_search", "args": map[string]any{"q": "guild"}},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
	}
	fc3Resp := kagent.A2APart{
		Data:     map[string]any{"id": "fc-3", "name": "web_search", "response": map[string]any{"error": "rate limited"}},
		Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_response"},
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
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        "task-tools-1",
				ContextID: "sess-tools-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		// Stream fc-1 call, ask_user (skipped), confirmation placeholder (skipped).
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    "task-tools-1",
				ContextID: "sess-tools-1",
				Artifact:  kagent.A2AArtifact{ArtifactID: "art-1", Parts: []kagent.A2APart{fc1Call, fcAskCall, fc1ConfirmPlaceholder}},
			},
		})
		// Stream fc-2 call via StatusUpdate agent message (no HITL metadata).
		writeSSE(w, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID:    "task-tools-1",
				ContextID: "sess-tools-1",
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_WORKING",
					Message: &kagent.A2AMessage{
						MessageID: "status-tool-2",
						Role:      "ROLE_AGENT",
						Parts:     []kagent.A2APart{fc2Call},
					},
				},
			},
		})
		// Stream responses for fc-1 and fc-2.
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    "task-tools-1",
				ContextID: "sess-tools-1",
				Artifact:  kagent.A2AArtifact{ArtifactID: "art-2", Parts: []kagent.A2APart{fc1Resp, fc2Resp}},
			},
		})
		// Terminal Task repeats fc-1 & fc-2 AND introduces unstreamed fc-3 + final text.
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        "task-tools-1",
				ContextID: "sess-tools-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				History: []kagent.A2AMessage{{
					MessageID: "hist-1",
					Role:      "ROLE_AGENT",
					Parts:     []kagent.A2APart{fc1Call, fc1Resp, fc2Call, fc2Resp},
				}},
				Artifacts: []kagent.A2AArtifact{
					{ArtifactID: "art-3", Parts: []kagent.A2APart{fc3Call, fc3Resp}},
					{ArtifactID: "art-final", Parts: []kagent.A2APart{{Text: "All done."}}},
				},
			},
		})
	}))
	defer srv.Close()

	sink := &recordingStreamSink{}
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithStreamSink(sink),
	)
	defer rt.Close()

	m1 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m1, Content: "inspect repo",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitUntil(t, 5*time.Second, "tool turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat.ID)
		return c != nil && c.Status == "completed"
	})

	id1 := threads.KagentEventID("tool:" + m1 + ":fc-1")
	id2 := threads.KagentEventID("tool:" + m1 + ":fc-2")
	id3 := threads.KagentEventID("tool:" + m1 + ":fc-3")

	// Verify live StreamSink emitted each tool_started and tool_completed exactly once.
	liveEvents := sink.snapshot()
	started := make(map[string]recordedStreamEvent)
	completed := make(map[string]recordedStreamEvent)
	startedCount := make(map[string]int)
	completedCount := make(map[string]int)
	for _, ev := range liveEvents {
		switch ev.kind {
		case "tool_started":
			started[ev.callID] = ev
			startedCount[ev.callID]++
		case "tool_completed":
			completed[ev.callID] = ev
			completedCount[ev.callID]++
		}
	}
	if len(started) != 3 || len(completed) != 3 {
		t.Fatalf("expected 3 unique tool_started and 3 tool_completed, got started=%+v completed=%+v", started, completed)
	}
	for _, id := range []string{id1, id2, id3} {
		if startedCount[id] != 1 || completedCount[id] != 1 {
			t.Fatalf("duplicate or missing live tool events for %s: started=%d completed=%d", id, startedCount[id], completedCount[id])
		}
	}
	if started[id1].executor != "server" || started[id2].executor != "client" || started[id3].executor != "server" {
		t.Fatalf("unexpected tool executors: fc1=%q fc2=%q fc3=%q", started[id1].executor, started[id2].executor, started[id3].executor)
	}
	if completed[id1].isError || completed[id1].content != "file body ok" {
		t.Fatalf("unexpected fc-1 completion: %+v", completed[id1])
	}
	if !completed[id2].isError || !strings.Contains(completed[id2].content, "not found") {
		t.Fatalf("unexpected fc-2 completion: %+v", completed[id2])
	}
	if !completed[id3].isError || !strings.Contains(completed[id3].content, "rate limited") {
		t.Fatalf("unexpected fc-3 completion: %+v", completed[id3])
	}

	// Verify durable thread_events on reload: 3 tool_call assistant_messages + 3 tool_results + 1 terminal answer,
	// all sharing the same turn, with terminal answer ordered after tool activity and zero skipped items.
	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	toolCalls := make(map[string]map[string]any)
	toolResults := make(map[string]map[string]any)
	var resultSeq int64
	var maxToolSeq int64
	var turnsSeen []float64
	for _, ev := range events {
		rawStr := string(ev.Event)
		if strings.Contains(rawStr, "ask_user") {
			t.Fatalf("ask_user should not be projected into thread_events: %s", rawStr)
		}
		if strings.Contains(rawStr, "requires confirmation, please approve or reject") {
			t.Fatalf("ADK confirmation placeholder should not be projected into thread_events: %s", rawStr)
		}
		var m map[string]any
		_ = json.Unmarshal(ev.Event, &m)
		switch m["type"] {
		case "assistant_message":
			if turnVal, ok := m["turn"].(float64); ok {
				turnsSeen = append(turnsSeen, turnVal)
			}
			if ev.ID == threads.KagentEventID("result:"+m1) {
				resultSeq = ev.Seq
				if !strings.Contains(rawStr, "All done.") {
					t.Fatalf("expected final answer text, got %s", rawStr)
				}
				continue
			}
			blocks, _ := m["blocks"].([]any)
			if len(blocks) != 1 {
				t.Fatalf("expected 1 tool_call block in %s, got %+v", ev.ID, blocks)
			}
			b, _ := blocks[0].(map[string]any)
			if b["type"] != "tool_call" {
				t.Fatalf("expected tool_call block, got %+v", b)
			}
			cid, _ := b["id"].(string)
			toolCalls[cid] = b
			if ev.Seq > maxToolSeq {
				maxToolSeq = ev.Seq
			}
		case "tool_result":
			if turnVal, ok := m["turn"].(float64); ok {
				turnsSeen = append(turnsSeen, turnVal)
			}
			cid, _ := m["call_id"].(string)
			toolResults[cid] = m
			if ev.Seq > maxToolSeq {
				maxToolSeq = ev.Seq
			}
		}
	}
	if len(toolCalls) != 3 || len(toolResults) != 3 {
		t.Fatalf("expected 3 durable tool_calls and 3 durable tool_results, got calls=%d results=%d", len(toolCalls), len(toolResults))
	}
	if resultSeq == 0 || resultSeq <= maxToolSeq {
		t.Fatalf("expected terminal result event seq (%d) after all tool activity seq (%d)", resultSeq, maxToolSeq)
	}
	for _, tv := range turnsSeen {
		if tv != 1 {
			t.Fatalf("expected consistent turn=1 across all command events, got %v", turnsSeen)
		}
	}
	if toolResults[id1]["is_error"] != false || toolResults[id2]["is_error"] != true || toolResults[id3]["is_error"] != true {
		t.Fatalf("unexpected durable is_error values: %+v", toolResults)
	}
}

// TestApprovalModesStaticExecPolicyAndJudge verifies Thread/account approval mode resolution,
// static ExecPolicy enforcement (including denying forbidden commands even under full_access),
// exact-call ApprovalStore.Claim receipts on auto-approved Machine tools, real HTTP approval
// judge invocation with org_kv policy prompt, and fail-safe member waits.
func TestApprovalModesStaticExecPolicyAndJudge(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	const (
		machineID = "machine-approval-1"
		folderA   = "/home/user/project-a"
	)
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2::uuid, $3::uuid, 'WORKSTATION-A')`,
		machineID, env.orgID, env.userID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	projA := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, user_id, org_id, name, folder, machine_id) VALUES ($1::uuid, $2::uuid, $3::uuid, 'Project A', $4, $5)`,
		projA, env.userID, env.orgID, folderA, machineID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	rulesSrc := `
prefix_rule(pattern=["git", "status"], decision="allow")
prefix_rule(pattern=["shutdown"], decision="forbidden", justification="shutdown is forbidden")
`
	specs, _, err := machines.ParseRulesFile(rulesSrc)
	if err != nil {
		t.Fatalf("ParseRulesFile: %v", err)
	}
	execPol := machines.NewExecPolicyFromSpecs(specs)

	// Custom org approval prompt in org_kv.
	const customPolicyPrompt = "Approve only safe workspace operations; deny destructive ones."
	if err := env.orgStore.SetKV(ctx, env.orgID, "assistant_approval_policy_prompt", customPolicyPrompt); err != nil {
		t.Fatalf("SetKV: %v", err)
	}

	// Mock LLM judge gateway (used by default judgeToolApproval via cfg.Kagent.TitleModel).
	var judgeMu sync.Mutex
	var judgeCalls int
	var lastJudgeSystem string
	var lastJudgeTraceparent string
	var lastJudgeMaxTokens float64
	judgeMode := "approve" // "approve", "reject", "error"

	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model     string  `json:"model"`
			MaxTokens float64 `json:"max_tokens"`
			Messages  []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Title generation shares TitleModel; handle it separately so judgeCalls counts only approval judge calls.
		if len(body.Messages) > 0 && strings.Contains(body.Messages[0].Content, "You name conversations") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"Test Thread Title"}}]}`))
			return
		}
		judgeMu.Lock()
		judgeCalls++
		if len(body.Messages) > 0 {
			lastJudgeSystem = body.Messages[0].Content
		}
		lastJudgeTraceparent = r.Header.Get("traceparent")
		lastJudgeMaxTokens = body.MaxTokens
		mode := judgeMode
		judgeMu.Unlock()

		switch mode {
		case "error":
			w.WriteHeader(http.StatusInternalServerError)
			return
		case "reject":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"approve\":false,\"reason\":\"Needs member confirmation\"}"}}]}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"approve\":true,\"reason\":\"Safe scoped write\"}"}}]}`))
		}
	}))
	defer judgeSrv.Close()

	env.cfg.Kagent.TitleModel = &config.TitleModelConfig{URL: judgeSrv.URL, Model: "judge-mini"}

	type approvalRespRecord struct {
		approved bool
		reason   string
		claimed1 bool
		claimed2 bool
	}
	var respMu sync.Mutex
	resumedByTask := make(map[string]approvalRespRecord)
	pausedTasks := make(map[string]*kagent.A2ATask)
	approvalStore := machines.NewApprovalStore(pool)

	writeArgs := map[string]any{"path": "hello.txt", "content": "world"}
	writeCanon, writeHash, err := machines.ArgsHash(writeArgs)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}

	makePauseTask := func(taskID, sessID, callID, toolName string, args map[string]any) *kagent.A2ATask {
		return &kagent.A2ATask{
			ID:        taskID,
			ContextID: sessID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-" + taskID,
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "tool_approval_request",
							"tools": []map[string]any{
								{"id": callID, "name": toolName, "args": args},
							},
						},
					},
				},
			},
		}
	}

	kagentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		if req.Method == "GetTask" {
			var p struct{ ID string `json:"id"` }
			_ = json.Unmarshal(req.Params, &p)
			respMu.Lock()
			tObj := pausedTasks[p.ID]
			respMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "1", "result": tObj})
			return
		}

		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")

		if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
			var rec approvalRespRecord
			if arr, ok := hitl["approvals"].([]any); ok && len(arr) > 0 {
				if item, ok := arr[0].(map[string]any); ok {
					rec.approved, _ = item["approved"].(bool)
					rec.reason, _ = item["rejection_reason"].(string)
				}
			}
			// For full-access project_write, verify exact-call receipt can be claimed once (and not twice).
			if p.Message.TaskID == "task-full-write" && rec.approved {
				var chatID string
				_ = pool.QueryRow(ctx, `SELECT chat_id::text FROM turn_commands WHERE kagent_task_id = $1`, p.Message.TaskID).Scan(&chatID)
				c1, cerr1 := approvalStore.Claim(ctx, machines.ApprovalClaim{
					OrgID: env.orgID, UserID: env.userID, ChatID: chatID,
					ProjectID: projA, MachineID: machineID, FolderPath: folderA,
					TaskID: p.Message.TaskID, Tool: "project_write", Args: writeCanon, ArgsHash: writeHash,
				})
				if cerr1 != nil {
					t.Errorf("Claim 1 error: %v", cerr1)
				}
				c2, _ := approvalStore.Claim(ctx, machines.ApprovalClaim{
					OrgID: env.orgID, UserID: env.userID, ChatID: chatID,
					ProjectID: projA, MachineID: machineID, FolderPath: folderA,
					TaskID: p.Message.TaskID, Tool: "project_write", Args: writeCanon, ArgsHash: writeHash,
				})
				rec.claimed1 = c1
				rec.claimed2 = c2
			}
			respMu.Lock()
			resumedByTask[p.Message.TaskID] = rec
			respMu.Unlock()

			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        p.Message.TaskID,
					ContextID: p.Message.ContextID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Resumed ok."}}}},
				},
			})
			return
		}

		firstLine := strings.Split(p.Message.Parts[0].Text, "\n")[0]
		var pause *kagent.A2ATask
		switch firstLine {
		case "full-write":
			pause = makePauseTask("task-full-write", "sess-full-1", "c-write", "project_write", writeArgs)
		case "full-forbidden":
			pause = makePauseTask("task-full-forbidden", "sess-full-2", "c-shut", "project_exec", map[string]any{"command": "shutdown -h now"})
		case "judge-approve":
			pause = makePauseTask("task-judge-ok", "sess-judge-1", "c-jok", "project_write", writeArgs)
		case "judge-reject":
			pause = makePauseTask("task-judge-no", "sess-judge-2", "c-jno", "project_write", writeArgs)
		case "judge-error":
			pause = makePauseTask("task-judge-err", "sess-judge-3", "c-jerr", "project_write", writeArgs)
		case "ask-write":
			pause = makePauseTask("task-ask-1", "sess-ask-1", "c-ask", "project_write", writeArgs)
		case "acct-allow":
			pause = makePauseTask("task-acct-allow", "sess-acct-1", "c-a1", "project_write", writeArgs)
		case "acct-never":
			pause = makePauseTask("task-acct-never", "sess-acct-2", "c-a2", "project_exec", map[string]any{"command": "npm publish"})
		case "acct-ask":
			pause = makePauseTask("task-acct-ask", "sess-acct-3", "c-a3", "custom_ask", map[string]any{"x": 1})
		case "chat-overrides-acct":
			pause = makePauseTask("task-chat-ov", "sess-acct-4", "c-a4", "project_exec", map[string]any{"command": "npm publish"})
		default:
			t.Errorf("unexpected prompt %q", firstLine)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		respMu.Lock()
		pausedTasks[pause.ID] = pause
		respMu.Unlock()
		writeSSE(w, kagent.A2AUpdate{Task: pause})
	}))
	defer kagentSrv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(kagentSrv.URL, kagentSrv.Client()),
		kagent.WithOrgSettings(env.orgStore),
		kagent.WithExecPolicy(execPol),
	)
	defer rt.Close()

	alice := &auth.User{ID: env.userID, OrgID: env.orgID, Email: "alice@example.com", Role: "member"}

	// A. full_access auto-approves project_write, writes claimable receipt, and resumes automatically.
	chatFull, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	fullMode := "full_access"
	if err := env.store.SetApprovalPolicy(ctx, env.orgID, chatFull.ID, alice, &fullMode); err != nil {
		t.Fatalf("SetApprovalPolicy full_access: %v", err)
	}
	mFullWrite := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatFull.ID, threads.SubmitTurnRequest{
		MessageID: mFullWrite, Content: "full-write",
	}); err != nil {
		t.Fatalf("Submit full-write: %v", err)
	}
	waitUntil(t, 5*time.Second, "full_access write completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mFullWrite, chatFull.ID)
		return c != nil && c.Status == "completed"
	})
	respMu.Lock()
	fwRec := resumedByTask["task-full-write"]
	respMu.Unlock()
	if !fwRec.approved || !fwRec.claimed1 || fwRec.claimed2 {
		t.Fatalf("expected full_access write approved & single-use claimable receipt, got %+v", fwRec)
	}

	// B. full_access STILL denies statically forbidden project_exec command via ExecPolicy!
	mFullDeny := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatFull.ID, threads.SubmitTurnRequest{
		MessageID: mFullDeny, Content: "full-forbidden",
	}); err != nil {
		t.Fatalf("Submit full-forbidden: %v", err)
	}
	waitUntil(t, 5*time.Second, "full_access forbidden exec settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mFullDeny, chatFull.ID)
		return c != nil && c.Status == "completed"
	})
	respMu.Lock()
	fdRec := resumedByTask["task-full-forbidden"]
	respMu.Unlock()
	if fdRec.approved || !strings.Contains(fdRec.reason, "shutdown is forbidden") {
		t.Fatalf("expected static ExecPolicy deny under full_access, got %+v", fdRec)
	}

	// C1. approve_for_me + judge approves -> auto-approves with org_kv policy prompt and resumes.
	chatJudgeOK, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	afmMode := "approve_for_me"
	_ = env.store.SetApprovalPolicy(ctx, env.orgID, chatJudgeOK.ID, alice, &afmMode)
	mJudgeOK := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatJudgeOK.ID, threads.SubmitTurnRequest{
		MessageID: mJudgeOK, Content: "judge-approve",
	}); err != nil {
		t.Fatalf("Submit judge-approve: %v", err)
	}
	waitUntil(t, 5*time.Second, "judge-approved turn settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mJudgeOK, chatJudgeOK.ID)
		return c != nil && c.Status == "completed"
	})
	judgeMu.Lock()
	gotSys := lastJudgeSystem
	gotTP := lastJudgeTraceparent
	gotMaxTok := lastJudgeMaxTokens
	judgeMu.Unlock()
	if gotSys != customPolicyPrompt || gotTP == "" || gotMaxTok != 384 {
		t.Fatalf("unexpected judge HTTP call: sys=%q tp=%q max_tokens=%v", gotSys, gotTP, gotMaxTok)
	}
	respMu.Lock()
	jokRec := resumedByTask["task-judge-ok"]
	respMu.Unlock()
	if !jokRec.approved {
		t.Fatalf("expected judge approval to resume with approved=true, got %+v", jokRec)
	}

	// C2. approve_for_me + judge rejects -> persists judge verdict & waits for Member; Recover does NOT re-run judge!
	judgeMu.Lock()
	judgeMode = "reject"
	callsBeforeReject := judgeCalls
	judgeMu.Unlock()

	chatJudgeNo, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	_ = env.store.SetApprovalPolicy(ctx, env.orgID, chatJudgeNo.ID, alice, &afmMode)
	mJudgeNo := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatJudgeNo.ID, threads.SubmitTurnRequest{
		MessageID: mJudgeNo, Content: "judge-reject",
	}); err != nil {
		t.Fatalf("Submit judge-reject: %v", err)
	}
	rejCallID := "kagent:task-judge-no:c-jno"
	waitUntil(t, 5*time.Second, "rejected approval_request persisted", func() bool {
		ok, _ := env.store.HasApprovalRequest(ctx, chatJudgeNo.ID, rejCallID)
		return ok
	})
	// Confirm command is still running (waiting for Member) and judge verdict is stored.
	if dec, _ := env.store.LatestApprovalDecision(ctx, chatJudgeNo.ID, rejCallID); dec != nil {
		t.Fatalf("expected no approval_decision when judge rejects, got %+v", dec)
	}
	var rejPayload map[string]any
	var rejRaw []byte
	_ = pool.QueryRow(ctx, `SELECT payload FROM thread_events WHERE id = $1::uuid`, threads.KagentEventID("approval:"+rejCallID)).Scan(&rejRaw)
	_ = json.Unmarshal(rejRaw, &rejPayload)
	judgeObj, ok := rejPayload["judge"].(map[string]any)
	if !ok || judgeObj["approve"] != false || judgeObj["reason"] != "Needs member confirmation" {
		t.Fatalf("expected persisted judge rejection verdict, got %s", string(rejRaw))
	}
	// Simulate restart recovery on paused command: judge MUST NOT be called a second time!
	if err := rt.Recover(ctx); err != nil {
		t.Fatalf("Recover on rejected judge pause: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	judgeMu.Lock()
	callsAfterRecover := judgeCalls
	judgeMu.Unlock()
	if callsAfterRecover != callsBeforeReject+1 {
		t.Fatalf("expected judge invoked once (not re-run on Recover), before=%d after=%d", callsBeforeReject, callsAfterRecover)
	}

	// C3. approve_for_me + judge HTTP error -> fails safe to waiting for Member.
	judgeMu.Lock()
	judgeMode = "error"
	judgeMu.Unlock()
	chatJudgeErr, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	_ = env.store.SetApprovalPolicy(ctx, env.orgID, chatJudgeErr.ID, alice, &afmMode)
	mJudgeErr := crypto.UUIDv7()
	_, _ = rt.Submit(ctx, env.orgID, env.userID, chatJudgeErr.ID, threads.SubmitTurnRequest{
		MessageID: mJudgeErr, Content: "judge-error",
	})
	errCallID := "kagent:task-judge-err:c-jerr"
	waitUntil(t, 5*time.Second, "error-fallback approval_request persisted", func() bool {
		ok, _ := env.store.HasApprovalRequest(ctx, chatJudgeErr.ID, errCallID)
		return ok
	})
	if dec, _ := env.store.LatestApprovalDecision(ctx, chatJudgeErr.ID, errCallID); dec != nil {
		t.Fatalf("expected fail-safe wait on judge error, got decision %+v", dec)
	}

	// D. ask mode waits for Member WITHOUT calling the judge!
	judgeMu.Lock()
	judgeMode = "approve"
	callsBeforeAsk := judgeCalls
	judgeMu.Unlock()
	chatAsk, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	askMode := "ask"
	_ = env.store.SetApprovalPolicy(ctx, env.orgID, chatAsk.ID, alice, &askMode)
	mAsk := crypto.UUIDv7()
	_, _ = rt.Submit(ctx, env.orgID, env.userID, chatAsk.ID, threads.SubmitTurnRequest{
		MessageID: mAsk, Content: "ask-write",
	})
	askCallID := "kagent:task-ask-1:c-ask"
	waitUntil(t, 5*time.Second, "ask approval_request persisted", func() bool {
		ok, _ := env.store.HasApprovalRequest(ctx, chatAsk.ID, askCallID)
		return ok
	})
	if dec, _ := env.store.LatestApprovalDecision(ctx, chatAsk.ID, askCallID); dec != nil {
		t.Fatalf("expected ask mode to wait for member, got decision %+v", dec)
	}
	judgeMu.Lock()
	callsAfterAsk := judgeCalls
	judgeMu.Unlock()
	if callsAfterAsk != callsBeforeAsk {
		t.Fatalf("ask mode must not call approval judge (before=%d after=%d)", callsBeforeAsk, callsAfterAsk)
	}

	// E. Account policy (users.approval) with per-tool overrides applies when chats.approval is NULL,
	//    and is overridden when chats.approval is explicitly set.
	if _, err := pool.Exec(ctx,
		`UPDATE users SET approval = '{"default":"never","overrides":{"project_write":"allow","custom_ask":"ask"}}'::jsonb WHERE id = $1::uuid`,
		env.userID,
	); err != nil {
		t.Fatalf("set users.approval: %v", err)
	}

	// E1: override project_write=allow -> auto-approves & resumes.
	chatAcct1, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	mAcct1 := crypto.UUIDv7()
	_, _ = rt.Submit(ctx, env.orgID, env.userID, chatAcct1.ID, threads.SubmitTurnRequest{
		MessageID: mAcct1, Content: "acct-allow",
	})
	waitUntil(t, 5*time.Second, "account override allow completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mAcct1, chatAcct1.ID)
		return c != nil && c.Status == "completed"
	})
	respMu.Lock()
	if !resumedByTask["task-acct-allow"].approved {
		respMu.Unlock()
		t.Fatalf("expected account override project_write=allow to approve")
	}
	respMu.Unlock()

	// E2: default=never on project_exec -> auto-denies & resumes with approved=false.
	chatAcct2, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	mAcct2 := crypto.UUIDv7()
	_, _ = rt.Submit(ctx, env.orgID, env.userID, chatAcct2.ID, threads.SubmitTurnRequest{
		MessageID: mAcct2, Content: "acct-never",
	})
	waitUntil(t, 5*time.Second, "account default never completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mAcct2, chatAcct2.ID)
		return c != nil && c.Status == "completed"
	})
	respMu.Lock()
	anRec := resumedByTask["task-acct-never"]
	respMu.Unlock()
	if anRec.approved || anRec.reason == "" {
		t.Fatalf("expected account default never to deny with reason, got %+v", anRec)
	}

	// E3: override custom_ask=ask -> waits for Member.
	chatAcct3, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	mAcct3 := crypto.UUIDv7()
	_, _ = rt.Submit(ctx, env.orgID, env.userID, chatAcct3.ID, threads.SubmitTurnRequest{
		MessageID: mAcct3, Content: "acct-ask",
	})
	acctAskCID := "kagent:task-acct-ask:c-a3"
	waitUntil(t, 5*time.Second, "account override ask persisted", func() bool {
		ok, _ := env.store.HasApprovalRequest(ctx, chatAcct3.ID, acctAskCID)
		return ok
	})
	if dec, _ := env.store.LatestApprovalDecision(ctx, chatAcct3.ID, acctAskCID); dec != nil {
		t.Fatalf("expected account override ask to wait, got decision %+v", dec)
	}

	// E4: Thread chats.approval = full_access overrides account default=never!
	chatOv, _ := env.store.CreateChat(ctx, env.orgID, env.userID, nil, &projA)
	_ = env.store.SetApprovalPolicy(ctx, env.orgID, chatOv.ID, alice, &fullMode)
	mOv := crypto.UUIDv7()
	_, _ = rt.Submit(ctx, env.orgID, env.userID, chatOv.ID, threads.SubmitTurnRequest{
		MessageID: mOv, Content: "chat-overrides-acct",
	})
	waitUntil(t, 5*time.Second, "chat override full_access completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mOv, chatOv.ID)
		return c != nil && c.Status == "completed"
	})
	respMu.Lock()
	if !resumedByTask["task-chat-ov"].approved {
		respMu.Unlock()
		t.Fatalf("expected Thread full_access to override account default=never")
	}
	respMu.Unlock()
}

// TestAuthoritativeLiveReplacementPushesAdvancingThreadState verifies that when a live
// artifact replacement changes previously streamed text or thinking rather than extending it,
// Runtime advances chats.state_seq and synchronously pushes an authoritative thread_state
// snapshot through LiveHub + FeedForwarder BEFORE any subsequent delta frame arrives.
func TestAuthoritativeLiveReplacementPushesAdvancingThreadState(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "GetTask" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        "task-replace-1",
				ContextID: "sess-replace-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		// 1. Initial draft text -> delta("stale draft")
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    "task-replace-1",
				ContextID: "sess-replace-1",
				Append:    false,
				Artifact:  kagent.A2AArtifact{ArtifactID: "art-main", Parts: []kagent.A2APart{{Text: "stale draft"}}},
			},
		})
		// 2. Non-prefix replacement -> MUST push advancing thread_state(text="Hello ")
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    "task-replace-1",
				ContextID: "sess-replace-1",
				Append:    false,
				Artifact:  kagent.A2AArtifact{ArtifactID: "art-main", Parts: []kagent.A2APart{{Text: "Hello "}}},
			},
		})
		// 3. Append delta -> delta("from streamed deltas!") + thinking_delta("First thought")
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    "task-replace-1",
				ContextID: "sess-replace-1",
				Append:    true,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-main",
					Parts:      []kagent.A2APart{{Text: "from streamed deltas!"}},
					Metadata:   map[string]any{"kagent.dev/a2a/reasoning-summary": "First thought"},
				},
			},
		})
		// 4. Non-prefix thinking replacement -> MUST push advancing thread_state(thinking="Revised thought")
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID:    "task-replace-1",
				ContextID: "sess-replace-1",
				Append:    false,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-main",
					Parts:      []kagent.A2APart{{Text: "Hello from streamed deltas!"}},
					Metadata:   map[string]any{"kagent.dev/a2a/reasoning-summary": "Revised thought"},
				},
			},
		})
		// 5. Terminal status
		writeSSE(w, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID:    "task-replace-1",
				ContextID: "sess-replace-1",
				Final:     true,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			},
		})
	}))
	defer srv.Close()

	liveHub := hub.NewLiveHub()
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithStreamSink(liveHub),
	)
	defer rt.Close()

	feed := hub.NewFeedForwarder(liveHub, env.store, nil, hub.SnapshotProviders{
		LiveBuffers: rt.LiveBuffers,
	}, nil)

	alice := &auth.User{ID: env.userID, OrgID: env.orgID, Email: "alice@example.com", Role: "member"}
	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: env.userID, OrgID: env.orgID, Sink: aliceSink}
	aliceMember.SetUser(alice)
	liveHub.RegisterMember(aliceMember)

	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember: %v", err)
	}
	var initialSeq int64
	syncItems, _, _, _, _, _ := aliceSink.Drain()
	for _, it := range syncItems {
		if it.Frame.Type == "thread_state" && it.Frame.Seq != nil {
			initialSeq = *it.Frame.Seq
		}
	}

	msgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "replace draft live",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitUntil(t, 5*time.Second, "live replacement turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	type step struct {
		kind     string
		text     string
		thinking string
		seq      int64
	}
	var trace []step
	waitUntil(t, 5*time.Second, "live replacement frames including done", func() bool {
		items, _, _, _, _, _ := aliceSink.Drain()
		for _, it := range items {
			switch it.Frame.Type {
			case "live_frame":
				var ev hub.StreamEvent
				_ = json.Unmarshal(it.Frame.Event, &ev)
				content := ev.Content
				if ev.Type == "phase" {
					content = ev.Phase
				}
				trace = append(trace, step{kind: ev.Type, text: content})
			case "thread_state":
				var seq int64
				if it.Frame.Seq != nil {
					seq = *it.Frame.Seq
				}
				txt := ""
				if it.Frame.Text != nil {
					txt = *it.Frame.Text
				}
				thk := ""
				if it.Frame.Thinking != nil {
					thk = *it.Frame.Thinking
				}
				trace = append(trace, step{kind: "thread_state", text: txt, thinking: thk, seq: seq})
			}
		}
		return len(trace) > 0 && trace[len(trace)-1].kind == "done"
	})

	// Verify exact ordered sequence:
	// 0: phase("starting")
	// 1: phase("working")
	// 2: delta("stale draft")
	// 3: thread_state(seq > initialSeq, text == "Hello ")
	// 4: delta("from streamed deltas!")
	// 5: thinking_delta("First thought")
	// 6: thread_state(seq > step3.seq, text == "Hello from streamed deltas!", thinking == "Revised thought")
	// 7: done
	if len(trace) != 8 {
		t.Fatalf("expected 8 ordered frames (phase, phase, delta, reset, delta, thinking_delta, reset, done), got %d: %+v", len(trace), trace)
	}
	if trace[0].kind != "phase" || trace[0].text != kagent.PhaseStarting {
		t.Fatalf("step 0 mismatch: %+v", trace[0])
	}
	if trace[1].kind != "phase" || trace[1].text != kagent.PhaseWorking {
		t.Fatalf("step 1 mismatch: %+v", trace[1])
	}
	if trace[2].kind != "delta" || trace[2].text != "stale draft" {
		t.Fatalf("step 2 mismatch: %+v", trace[2])
	}
	if trace[3].kind != "thread_state" || trace[3].seq <= initialSeq || trace[3].text != "Hello " {
		t.Fatalf("step 3 (text reset) mismatch (initialSeq=%d): %+v", initialSeq, trace[3])
	}
	if trace[4].kind != "delta" || trace[4].text != "from streamed deltas!" {
		t.Fatalf("step 4 mismatch: %+v", trace[4])
	}
	if trace[5].kind != "thinking_delta" || trace[5].text != "First thought" {
		t.Fatalf("step 5 mismatch: %+v", trace[5])
	}
	if trace[6].kind != "thread_state" || trace[6].seq <= trace[3].seq ||
		trace[6].text != "Hello from streamed deltas!" || trace[6].thinking != "Revised thought" {
		t.Fatalf("step 6 (thinking reset) mismatch: %+v", trace[6])
	}
	if trace[7].kind != "done" {
		t.Fatalf("step 7 mismatch: %+v", trace[7])
	}
}

func TestUserMessagePersistedBeforeDispatchTransientRetry(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	var appendAttempts atomic.Int32
	var sendCalls atomic.Int32
	var userPersistedBeforeDispatch atomic.Bool

	const promptText = "Please remember this prompt"
	const replyText = "Persisted prompt acknowledged."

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
			_, _ = w.Write([]byte(`{}`))
			return
		}
		sendCalls.Add(1)
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)

		var exists bool
		if qerr := env.store.Pool().QueryRow(
			r.Context(),
			`SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid AND chat_id = $2::uuid AND type = 'user_message')`,
			p.Message.MessageID,
			chat.ID,
		).Scan(&exists); qerr == nil && exists {
			userPersistedBeforeDispatch.Store(true)
		}

		tid := "task-user-retry-" + p.Message.MessageID[:8]
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        tid,
				ContextID: "sess-user-retry-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        tid,
				ContextID: "sess-user-retry-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: replyText}}}},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithUserMessageAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
			attempt := appendAttempts.Add(1)
			if attempt <= 2 {
				return nil, false, errors.New("simulated transient user_message append failure")
			}
			return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
		}),
	)
	defer rt.Close()

	msgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: promptText,
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "turn completes after user_message retry succeeds", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := appendAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 user_message append attempts, got %d", got)
	}
	if got := sendCalls.Load(); got != 1 {
		t.Fatalf("expected 1 upstream SendStreamingMessage call, got %d", got)
	}
	if !userPersistedBeforeDispatch.Load() {
		t.Fatal("expected user_message event to be persisted in thread_events before SendStreamingMessage was invoked")
	}

	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	userIdx, assistantIdx := -1, -1
	for i, ev := range events {
		var hdr struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(ev.Event, &hdr)
		raw := string(ev.Event)
		if hdr.Type == "user_message" && strings.Contains(raw, promptText) {
			userIdx = i
		}
		if hdr.Type == "assistant_message" && strings.Contains(raw, replyText) {
			assistantIdx = i
		}
	}
	if userIdx < 0 {
		t.Fatalf("expected user_message in transcript, got %+v", events)
	}
	if assistantIdx < 0 {
		t.Fatalf("expected assistant_message in transcript, got %+v", events)
	}
	if userIdx >= assistantIdx {
		t.Fatalf("expected user_message (idx=%d) before assistant_message (idx=%d)", userIdx, assistantIdx)
	}
}

func TestUserMessagePersistFailureAbortsBeforeDispatch(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	var appendAttempts atomic.Int32
	var failAppends atomic.Bool
	failAppends.Store(true)
	var sendCalls atomic.Int32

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
		if req.Method == "SendStreamingMessage" {
			sendCalls.Add(1)
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-after-abort-" + p.Message.MessageID[:8],
					ContextID: "sess-after-abort-1",
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "follow-up ok"}}}},
				},
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithUserMessageAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
			appendAttempts.Add(1)
			if failAppends.Load() {
				return nil, false, errors.New("simulated persistent user_message append failure")
			}
			return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
		}),
	)
	defer rt.Close()

	msgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "do not dispatch without persistence",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "command settles as failed after user_message persist exhaustion", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "failed"
	})

	if got := appendAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 bounded user_message append attempts, got %d", got)
	}
	if got := sendCalls.Load(); got != 0 {
		t.Fatalf("expected 0 SendStreamingMessage calls when user_message persistence fails, got %d", got)
	}

	var generating bool
	if err := pool.QueryRow(ctx, `SELECT generating FROM chats WHERE id = $1`, chat.ID).Scan(&generating); err != nil {
		t.Fatalf("query chats.generating: %v", err)
	}
	if generating {
		t.Fatal("expected chats.generating to be false after failed settlement")
	}

	var runStatus, runErr string
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(error_message, '') FROM agent_runs WHERE id = $1`, msgID).Scan(&runStatus, &runErr); err != nil {
		t.Fatalf("query agent_runs: %v", err)
	}
	if runStatus != "failed" || runErr != "failed to persist user message before dispatch" {
		t.Fatalf("unexpected agent_runs row: status=%q error_message=%q", runStatus, runErr)
	}

	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var sawTurnError bool
	for _, ev := range events {
		var hdr struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(ev.Event, &hdr)
		if hdr.Type == "user_message" || hdr.Type == "assistant_message" {
			t.Fatalf("did not expect %s event when user_message persistence aborted before dispatch: %s", hdr.Type, string(ev.Event))
		}
		if hdr.Type == "turn_error" && strings.Contains(string(ev.Event), "failed to persist user message before dispatch") {
			sawTurnError = true
		}
	}
	if !sawTurnError {
		t.Fatalf("expected turn_error event explaining persistence failure, got %+v", events)
	}

	// Verify the Thread is not wedged: once persistence recovers, a subsequent Turn completes cleanly.
	failAppends.Store(false)
	msg2 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2, Content: "subsequent turn succeeds",
	}); err != nil {
		t.Fatalf("Submit follow-up: %v", err)
	}
	waitUntil(t, 5*time.Second, "follow-up turn completes cleanly", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		return c != nil && c.Status == "completed"
	})
	if got := sendCalls.Load(); got != 1 {
		t.Fatalf("expected 1 SendStreamingMessage call for follow-up turn, got %d", got)
	}
}

func TestForcedKagentTargetPreservesExistingThreadBindingAndSession(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Pre-bind the Thread to a personal assistant Agent and Session.
	const personalAgent = "kagent/personal-assistant"
	const personalSession = "sess-personal-1"
	const routineAgent = "kagent/routine-runner"
	const routineSession = "sess-routine-99"

	if _, err := env.store.Pool().Exec(ctx,
		`UPDATE chats SET kagent_agent = $2, kagent_session_id = $3 WHERE id = $1::uuid`,
		chat.ID, personalAgent, personalSession,
	); err != nil {
		t.Fatalf("bind personal session: %v", err)
	}
	personalAgentID := threads.KagentEventID("hosted-agent:" + env.orgID + ":" + personalAgent)
	routineAgentID := threads.KagentEventID("hosted-agent:" + env.orgID + ":" + routineAgent)
	deliveryThreadID := threads.KagentEventID("agent-thread:" + chat.ID)
	if _, err := env.store.Pool().Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'personal-assistant', '', 'org', false, 'active')
		 ON CONFLICT (id) DO NOTHING`,
		personalAgentID, env.orgID, env.userID,
	); err != nil {
		t.Fatalf("seed personal hosted agent: %v", err)
	}
	if _, err := env.store.Pool().Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'Personal Thread', 'user')
		 ON CONFLICT (chat_id) DO NOTHING`,
		deliveryThreadID, personalAgentID, chat.ID, env.userID,
	); err != nil {
		t.Fatalf("seed personal agent_thread: %v", err)
	}

	type capturedCall struct {
		Target    string
		ContextID string
		MessageID string
	}
	var mu sync.Mutex
	var calls []capturedCall

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		target := strings.TrimPrefix(r.URL.Path, "/api/a2a/")
		target = strings.TrimPrefix(target, "/agents/")
		target = strings.Trim(target, "/")

		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method != "SendStreamingMessage" {
			http.Error(w, "unexpected method "+req.Method, http.StatusBadRequest)
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)

		mu.Lock()
		calls = append(calls, capturedCall{
			Target:    target,
			ContextID: p.Message.ContextID,
			MessageID: p.Message.MessageID,
		})
		mu.Unlock()

		respCtxID := routineSession
		replyText := "Routine report complete."
		if target == personalAgent {
			respCtxID = personalSession
			replyText = "Personal assistant reply."
		}
		doneTask := &kagent.A2ATask{
			ID:        "task-" + p.Message.MessageID[:8],
			ContextID: respCtxID,
			Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			Artifacts: []kagent.A2AArtifact{{
				ArtifactID: "a1",
				Parts:      []kagent.A2APart{{Text: replyText}},
			}},
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{Task: doneTask})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()), kagent.WithOrgSettings(env.orgStore))
	defer rt.Close()

	// 1. Submit an unattended Routine Turn explicitly targeting kagent/routine-runner.
	routineMsgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID:   routineMsgID,
		Content:     "Run daily audit",
		Unattended:  true,
		KagentAgent: routineAgent,
	}); err != nil {
		t.Fatalf("Submit routine turn: %v", err)
	}

	waitUntil(t, 5*time.Second, "routine turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, routineMsgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	mu.Lock()
	if len(calls) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 kagent call, got %d", len(calls))
	}
	c0 := calls[0]
	mu.Unlock()

	if c0.Target != routineAgent {
		t.Fatalf("expected SendStreamingMessage target %q, got %q", routineAgent, c0.Target)
	}
	if c0.ContextID != "" {
		t.Fatalf("expected empty ContextID so personal session is not leaked to routine agent, got %q", c0.ContextID)
	}

	// Verify chats.kagent_agent and chats.kagent_session_id were NOT overwritten.
	sess, err := env.store.GetSession(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Agent == nil || *sess.Agent != personalAgent {
		t.Fatalf("expected chats.kagent_agent to remain %q, got %v", personalAgent, sess.Agent)
	}
	if sess.SessionID == nil || *sess.SessionID != personalSession {
		t.Fatalf("expected chats.kagent_session_id to remain %q, got %v", personalSession, sess.SessionID)
	}

	// Verify turn_commands recorded the Routine Task ID.
	cmdRow, err := env.store.GetTurnCommand(ctx, routineMsgID, chat.ID)
	if err != nil || cmdRow == nil || cmdRow.KagentTaskID == nil || *cmdRow.KagentTaskID == "" {
		t.Fatalf("expected kagent_task_id linked on turn_command, got %+v err=%v", cmdRow, err)
	}

	// Verify agent_runs attributes the Routine Run to kagent/routine-runner via kagent_agent
	// without synthesizing a shadow agents row, while keeping the delivery Thread's
	// agent_threads binding on personal-assistant.
	var routineRunAgentID *string
	var routineRunThreadID, routineRunChatID, routineRunKagent string
	if err := env.store.Pool().QueryRow(ctx,
		`SELECT agent_id::text, thread_id::text, chat_id::text, COALESCE(kagent_agent, '') FROM agent_runs WHERE id = $1::uuid`,
		routineMsgID,
	).Scan(&routineRunAgentID, &routineRunThreadID, &routineRunChatID, &routineRunKagent); err != nil {
		t.Fatalf("query routine agent_runs row: %v", err)
	}
	if routineRunAgentID != nil {
		t.Fatalf("expected routine agent_runs.agent_id=nil (no shadow agent), got %q", *routineRunAgentID)
	}
	if routineRunKagent != routineAgent {
		t.Fatalf("expected routine agent_runs.kagent_agent=%q, got %q", routineAgent, routineRunKagent)
	}
	if routineRunChatID != chat.ID {
		t.Fatalf("expected routine agent_runs.chat_id=%q, got %q", chat.ID, routineRunChatID)
	}
	if routineRunThreadID != deliveryThreadID {
		t.Fatalf("expected routine agent_runs.thread_id=%q, got %q", deliveryThreadID, routineRunThreadID)
	}
	var shadowCount int
	if err := env.store.Pool().QueryRow(ctx,
		`SELECT COUNT(*) FROM agents WHERE id = $1::uuid`,
		routineAgentID,
	).Scan(&shadowCount); err != nil {
		t.Fatalf("count shadow routine agent: %v", err)
	}
	if shadowCount != 0 {
		t.Fatalf("expected zero shadow agents row for %q, got %d", routineAgent, shadowCount)
	}
	var threadBoundAgentID string
	if err := env.store.Pool().QueryRow(ctx,
		`SELECT agent_id::text FROM agent_threads WHERE chat_id = $1::uuid`,
		chat.ID,
	).Scan(&threadBoundAgentID); err != nil {
		t.Fatalf("query delivery agent_threads row: %v", err)
	}
	if threadBoundAgentID != personalAgentID {
		t.Fatalf("expected delivery agent_threads.agent_id to remain %q, got %q", personalAgentID, threadBoundAgentID)
	}

	// Verify the Routine transcript was persisted into the Thread without any spurious session-restored event.
	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var sawAssistant bool
	for _, ev := range events {
		if strings.Contains(string(ev.Event), "Session was restored") {
			t.Fatalf("unexpected session-restored event on forced target run: %s", string(ev.Event))
		}
		if strings.Contains(string(ev.Event), "Routine report complete.") {
			sawAssistant = true
		}
	}
	if !sawAssistant {
		t.Fatalf("expected Routine assistant reply persisted in Thread, got %+v", events)
	}

	// 2. Subsequent normal interactive Turn on the same Thread still targets personal-assistant with sess-personal-1.
	interactiveMsgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: interactiveMsgID,
		Content:   "Continue my personal thread",
	}); err != nil {
		t.Fatalf("Submit interactive turn: %v", err)
	}
	waitUntil(t, 5*time.Second, "interactive turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, interactiveMsgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	mu.Lock()
	if len(calls) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 kagent calls, got %d", len(calls))
	}
	c1 := calls[1]
	mu.Unlock()
	if c1.Target != personalAgent || c1.ContextID != personalSession {
		t.Fatalf("expected interactive turn to target %q with %q, got target=%q context_id=%q",
			personalAgent, personalSession, c1.Target, c1.ContextID)
	}
	var interactiveRunAgentID, interactiveRunThreadID string
	if err := env.store.Pool().QueryRow(ctx,
		`SELECT agent_id::text, thread_id::text FROM agent_runs WHERE id = $1::uuid`,
		interactiveMsgID,
	).Scan(&interactiveRunAgentID, &interactiveRunThreadID); err != nil {
		t.Fatalf("query interactive agent_runs row: %v", err)
	}
	if interactiveRunAgentID != personalAgentID {
		t.Fatalf("expected interactive agent_runs.agent_id=%q, got %q", personalAgentID, interactiveRunAgentID)
	}
	if interactiveRunThreadID != deliveryThreadID {
		t.Fatalf("expected interactive agent_runs.thread_id=%q, got %q", deliveryThreadID, interactiveRunThreadID)
	}
}

func TestUsagePersistenceTransientFailureRetriesAtomically(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const replyText = "Usage retry succeeded."
	msgID := crypto.UUIDv7()
	taskID := "task-usage-retry-" + msgID[:8]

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
		if req.Method != "SendStreamingMessage" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        taskID,
				ContextID: "sess-usage-retry-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        taskID,
				ContextID: "sess-usage-retry-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "a1",
					Parts:      []kagent.A2APart{{Text: replyText}},
				}},
				Metadata: map[string]any{
					kagent.ExtUsage: map[string]any{
						"inputTokens":  1234,
						"outputTokens": 567,
						"model":        "gpt-5",
					},
				},
			},
		})
	}))
	defer srv.Close()

	var usageAttempts atomic.Int32
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithUsageRecorderTx(func(ctx context.Context, tx pgx.Tx, in threads.UsageEventInput) (bool, error) {
			if usageAttempts.Add(1) == 1 {
				return false, errors.New("simulated transient usage_events failure")
			}
			return threads.RecordUsageEventTx(ctx, tx, in)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "record usage on retry",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "turn completes after transient usage retry", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := usageAttempts.Load(); got != 2 {
		t.Fatalf("expected 2 usage persistence attempts, got %d", got)
	}

	var usageCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE org_id = $1`, env.orgID).Scan(&usageCount); err != nil {
		t.Fatalf("count usage_events: %v", err)
	}
	if usageCount != 1 {
		t.Fatalf("expected 1 usage_events row, got %d", usageCount)
	}

	var execKey, model string
	var inputTokens, outputTokens int
	var tokenKnown bool
	if err := pool.QueryRow(ctx,
		`SELECT execution_key, COALESCE(model, ''), COALESCE(input_tokens, 0), COALESCE(output_tokens, 0), token_known
		 FROM usage_events WHERE org_id = $1`,
		env.orgID,
	).Scan(&execKey, &model, &inputTokens, &outputTokens, &tokenKnown); err != nil {
		t.Fatalf("query usage_events row: %v", err)
	}
	wantKey := "kagent:" + taskID
	if execKey != wantKey || model != "gpt-5" || inputTokens != 1234 || outputTokens != 567 || !tokenKnown {
		t.Fatalf("unexpected usage_events row: key=%q model=%q in=%d out=%d known=%v",
			execKey, model, inputTokens, outputTokens, tokenKnown)
	}

	var assistantCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message'`,
		chat.ID,
	).Scan(&assistantCount); err != nil {
		t.Fatalf("count assistant_message events: %v", err)
	}
	if assistantCount != 1 {
		t.Fatalf("expected exactly 1 assistant_message event, got %d", assistantCount)
	}

	var runCount int
	var runStatus string
	var runTokens int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*), MAX(status), COALESCE(MAX(tokens), 0) FROM agent_runs WHERE id = $1::uuid`,
		msgID,
	).Scan(&runCount, &runStatus, &runTokens); err != nil {
		t.Fatalf("query agent_runs: %v", err)
	}
	if runCount != 1 || runStatus != "succeeded" || runTokens != 1801 {
		t.Fatalf("unexpected agent_runs state: count=%d status=%q tokens=%d", runCount, runStatus, runTokens)
	}
}

func TestUsagePersistenceFailureBlocksCompletionUntilRecovered(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const replyText = "Usage must commit before completion."
	msgID := crypto.UUIDv7()
	taskID := "task-usage-fail-" + msgID[:8]

	completedTask := &kagent.A2ATask{
		ID:        taskID,
		ContextID: "sess-usage-fail-1",
		Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
		Artifacts: []kagent.A2AArtifact{{
			ArtifactID: "a1",
			Parts:      []kagent.A2APart{{Text: replyText}},
		}},
		Metadata: map[string]any{
			kagent.ExtUsage: map[string]any{
				"inputTokens":  2100,
				"outputTokens": 350,
				"model":        "gpt-5",
			},
		},
	}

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
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        taskID,
					ContextID: "sess-usage-fail-1",
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
				},
			})
			writeSSE(w, kagent.A2AUpdate{Task: completedTask})
		case "GetTask":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result":  completedTask,
			})
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	var usageAttempts atomic.Int32
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithUsageRecorderTx(func(ctx context.Context, tx pgx.Tx, in threads.UsageEventInput) (bool, error) {
			usageAttempts.Add(1)
			return false, errors.New("simulated persistent usage_events failure")
		}),
	)

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "do not complete without usage",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "3 usage persistence attempts exhausted", func() bool {
		return usageAttempts.Load() >= 3
	})
	time.Sleep(80 * time.Millisecond)

	if got := usageAttempts.Load(); got != 3 {
		t.Fatalf("expected exactly 3 bounded usage persistence attempts, got %d", got)
	}

	cmd, err := env.store.GetTurnCommand(ctx, msgID, chat.ID)
	if err != nil || cmd == nil || cmd.Status != "running" {
		t.Fatalf("turn_commands must remain running when usage persistence fails, got %+v err=%v", cmd, err)
	}
	var generating bool
	if err := pool.QueryRow(ctx, `SELECT generating FROM chats WHERE id = $1`, chat.ID).Scan(&generating); err != nil {
		t.Fatalf("query chats.generating: %v", err)
	}
	if !generating {
		t.Fatal("expected chats.generating to remain true while command is running")
	}

	var usageCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE org_id = $1`, env.orgID).Scan(&usageCount); err != nil {
		t.Fatalf("count usage_events: %v", err)
	}
	if usageCount != 0 {
		t.Fatalf("expected 0 usage_events rows after persistent failure, got %d", usageCount)
	}

	var assistantCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message'`,
		chat.ID,
	).Scan(&assistantCount); err != nil {
		t.Fatalf("count assistant_message events: %v", err)
	}
	if assistantCount != 0 {
		t.Fatalf("expected assistant_message to be rolled back atomically, got %d rows", assistantCount)
	}

	var runStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM agent_runs WHERE id = $1::uuid`, msgID).Scan(&runStatus); err != nil {
		t.Fatalf("query agent_runs.status: %v", err)
	}
	if runStatus != "running" {
		t.Fatalf("expected agent_runs.status to remain 'running' after rolled-back settlement, got %q", runStatus)
	}
	rt.Close()

	// DB recovers -> restart Recover settles usage_events, assistant_message, and turn_commands atomically.
	rt2 := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
	)
	defer rt2.Close()
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	waitUntil(t, 5*time.Second, "command completes after recovery", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	var execKey, model string
	var inputTokens, outputTokens int
	var tokenKnown bool
	if err := pool.QueryRow(ctx,
		`SELECT execution_key, COALESCE(model, ''), COALESCE(input_tokens, 0), COALESCE(output_tokens, 0), token_known
		 FROM usage_events WHERE org_id = $1`,
		env.orgID,
	).Scan(&execKey, &model, &inputTokens, &outputTokens, &tokenKnown); err != nil {
		t.Fatalf("query recovered usage_events row: %v", err)
	}
	wantKey := "kagent:" + taskID
	if execKey != wantKey || model != "gpt-5" || inputTokens != 2100 || outputTokens != 350 || !tokenKnown {
		t.Fatalf("unexpected recovered usage_events row: key=%q model=%q in=%d out=%d known=%v",
			execKey, model, inputTokens, outputTokens, tokenKnown)
	}

	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	assistantMatches := 0
	for _, ev := range events {
		if strings.Contains(string(ev.Event), replyText) {
			assistantMatches++
		}
	}
	if assistantMatches != 1 {
		t.Fatalf("expected 1 recovered assistant_message with %q, got %d (events=%+v)", replyText, assistantMatches, events)
	}

	var recoveredRunTokens int
	if err := pool.QueryRow(ctx,
		`SELECT status, COALESCE(tokens, 0) FROM agent_runs WHERE id = $1::uuid`,
		msgID,
	).Scan(&runStatus, &recoveredRunTokens); err != nil {
		t.Fatalf("query recovered agent_runs: %v", err)
	}
	if runStatus != "succeeded" || recoveredRunTokens != 2450 {
		t.Fatalf("unexpected recovered agent_runs: status=%q tokens=%d", runStatus, recoveredRunTokens)
	}
}

func TestUsagePersistenceTurnErrorBranchRetriesAtomically(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	msgID := crypto.UUIDv7()
	taskID := "task-usage-err-" + msgID[:8]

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
		if req.Method != "SendStreamingMessage" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        taskID,
				ContextID: "sess-usage-err-1",
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        taskID,
				ContextID: "sess-usage-err-1",
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_FAILED",
				},
				Metadata: map[string]any{
					kagent.ExtUsage: map[string]any{
						"inputTokens":  410,
						"outputTokens": 25,
						"model":        "gpt-5",
					},
				},
			},
		})
	}))
	defer srv.Close()

	var usageAttempts atomic.Int32
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithUsageRecorderTx(func(ctx context.Context, tx pgx.Tx, in threads.UsageEventInput) (bool, error) {
			if usageAttempts.Add(1) == 1 {
				return false, errors.New("simulated transient turn_error usage failure")
			}
			return threads.RecordUsageEventTx(ctx, tx, in)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "trigger failed task",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "failed turn settles after transient usage retry", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "failed"
	})

	if got := usageAttempts.Load(); got != 2 {
		t.Fatalf("expected 2 usage persistence attempts, got %d", got)
	}

	var turnErrCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'turn_error'`,
		chat.ID,
	).Scan(&turnErrCount); err != nil {
		t.Fatalf("count turn_error events: %v", err)
	}
	if turnErrCount != 1 {
		t.Fatalf("expected 1 turn_error event, got %d", turnErrCount)
	}

	var execKey, model string
	var inputTokens, outputTokens int
	var tokenKnown bool
	if err := pool.QueryRow(ctx,
		`SELECT execution_key, COALESCE(model, ''), COALESCE(input_tokens, 0), COALESCE(output_tokens, 0), token_known
		 FROM usage_events WHERE org_id = $1`,
		env.orgID,
	).Scan(&execKey, &model, &inputTokens, &outputTokens, &tokenKnown); err != nil {
		t.Fatalf("query usage_events row: %v", err)
	}
	if execKey != "kagent:"+taskID || model != "gpt-5" || inputTokens != 410 || outputTokens != 25 || !tokenKnown {
		t.Fatalf("unexpected usage_events row on turn_error branch: key=%q model=%q in=%d out=%d known=%v",
			execKey, model, inputTokens, outputTokens, tokenKnown)
	}
}

func TestResolveApprovalRetriesOnTransientGetTaskFailure(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	alice := &auth.User{ID: env.userID, OrgID: env.orgID, Email: "alice@example.com", Role: "member"}
	askMode := "ask"
	if err := env.store.SetApprovalPolicy(ctx, env.orgID, chat.ID, alice, &askMode); err != nil {
		t.Fatalf("SetApprovalPolicy: %v", err)
	}

	const (
		taskID     = "task-retry-approval-1"
		rawCallID  = "call-retry-1"
		fullCallID = "kagent:" + taskID + ":" + rawCallID
	)

	pauseTask := &kagent.A2ATask{
		ID:        taskID,
		ContextID: "sess-retry-approval-1",
		Status: kagent.A2ATaskStatus{
			State: "TASK_STATE_INPUT_REQUIRED",
			Message: &kagent.A2AMessage{
				MessageID:  "pause-retry-1",
				Role:       "ROLE_AGENT",
				Extensions: []string{kagent.ExtHITL},
				Metadata: map[string]any{
					kagent.ExtHITL: map[string]any{
						"type": "tool_approval_request",
						"tools": []map[string]any{
							{"id": rawCallID, "name": "github_create_issue", "args": map[string]any{"title": "retry test"}},
						},
					},
				},
			},
		},
	}

	var getTaskCalls atomic.Int32
	var resumeMu sync.Mutex
	var approvalResponses []map[string]any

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
			n := getTaskCalls.Add(1)
			if n <= 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("transient upstream error"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": "1", "result": pauseTask})

		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "text/event-stream")

			if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
				resumeMu.Lock()
				approvalResponses = append(approvalResponses, hitl)
				resumeMu.Unlock()
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        taskID,
						ContextID: "sess-retry-approval-1",
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{
							ArtifactID: "a1",
							Parts:      []kagent.A2APart{{Text: "Approved after transient outage."}},
						}},
					},
				})
				return
			}

			writeSSE(w, kagent.A2AUpdate{Task: pauseTask})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	msgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "please create issue",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "approval_request persisted", func() bool {
		ok, _ := env.store.HasApprovalRequest(ctx, chat.ID, fullCallID)
		return ok
	})

	if _, _, err := env.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "approval_decision", map[string]any{
		"type":     "approval_decision",
		"call_id":  fullCallID,
		"approved": true,
		"expired":  false,
	}); err != nil {
		t.Fatalf("append approval_decision: %v", err)
	}

	// Call ResolveApproval ONCE while GetTask fails on the first 2 attempts.
	if err := rt.ResolveApproval(ctx, chat.ID, fullCallID); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}

	waitUntil(t, 5*time.Second, "turn settles completed after background approval retry", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := getTaskCalls.Load(); got < 3 {
		t.Fatalf("expected at least 3 GetTask calls (2 failures + 1 success), got %d", got)
	}

	resumeMu.Lock()
	gotResps := append([]map[string]any(nil), approvalResponses...)
	resumeMu.Unlock()
	if len(gotResps) != 1 {
		t.Fatalf("expected exactly 1 tool_approval_response dispatch, got %d (%+v)", len(gotResps), gotResps)
	}
	rawApprovals, _ := gotResps[0]["approvals"].([]any)
	if len(rawApprovals) != 1 {
		t.Fatalf("expected 1 approval item in response, got %+v", gotResps[0])
	}
	item, _ := rawApprovals[0].(map[string]any)
	if item["id"] != rawCallID || item["approved"] != true {
		t.Fatalf("unexpected approval item forwarded to kagent: %+v", item)
	}

	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	foundAssistant := false
	for _, ev := range events {
		var body struct {
			Type   string `json:"type"`
			Blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"blocks"`
		}
		if json.Unmarshal(ev.Event, &body) == nil && body.Type == "assistant_message" {
			for _, b := range body.Blocks {
				if b.Type == "text" && b.Text == "Approved after transient outage." {
					foundAssistant = true
				}
			}
		}
	}
	if !foundAssistant {
		t.Fatalf("expected final assistant_message with approved response, got %d events", len(events))
	}
}

func TestHostedTurnSettlementPopulatesUsageTeamAttribution(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'bob@example.com', '', 'member')`,
		bobID, env.orgID,
	); err != nil {
		t.Fatalf("insert bob: %v", err)
	}

	teamBetaID := crypto.UUIDv7()
	teamAlphaID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name, created_at) VALUES
		   ($1, $3, 'Team Beta',  '2026-02-01T00:00:00Z'),
		   ($2, $3, 'Team Alpha', '2026-01-01T00:00:00Z')`,
		teamBetaID, teamAlphaID, env.orgID,
	); err != nil {
		t.Fatalf("insert teams: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id) VALUES ($1, $3), ($2, $3)`,
		teamBetaID, teamAlphaID, env.userID,
	); err != nil {
		t.Fatalf("insert team_members: %v", err)
	}

	aliceChat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat alice: %v", err)
	}
	bobChat, err := env.store.CreateChat(ctx, env.orgID, bobID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat bob: %v", err)
	}

	var seq atomic.Int32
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
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		n := seq.Add(1)
		taskID := fmt.Sprintf("task-team-attr-%d", n)
		if len(p.Message.Parts) > 0 && strings.Contains(p.Message.Parts[0].Text, "alice-turn") {
			taskID = "task-team-alice"
		} else if len(p.Message.Parts) > 0 && strings.Contains(p.Message.Parts[0].Text, "bob-turn") {
			taskID = "task-team-bob"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        taskID,
				ContextID: "sess-" + taskID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "a1",
					Parts:      []kagent.A2APart{{Text: "Done."}},
				}},
				Metadata: map[string]any{
					kagent.ExtUsage: map[string]any{
						"inputTokens":  320,
						"outputTokens": 80,
						"model":        "gpt-5",
					},
				},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	aliceMsg := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, aliceChat.ID, threads.SubmitTurnRequest{
		MessageID: aliceMsg, Content: "alice-turn",
	}); err != nil {
		t.Fatalf("Submit alice: %v", err)
	}
	bobMsg := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, bobID, bobChat.ID, threads.SubmitTurnRequest{
		MessageID: bobMsg, Content: "bob-turn",
	}); err != nil {
		t.Fatalf("Submit bob: %v", err)
	}

	waitUntil(t, 5*time.Second, "alice turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, aliceMsg, aliceChat.ID)
		return c != nil && c.Status == "completed"
	})
	waitUntil(t, 5*time.Second, "bob turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, bobMsg, bobChat.ID)
		return c != nil && c.Status == "completed"
	})

	var aliceTeamID *string
	if err := pool.QueryRow(ctx,
		`SELECT team_id::text FROM usage_events WHERE execution_key = 'kagent:task-team-alice'`,
	).Scan(&aliceTeamID); err != nil {
		t.Fatalf("query alice usage_events: %v", err)
	}
	if aliceTeamID == nil || *aliceTeamID != teamAlphaID {
		t.Fatalf("expected alice usage_events.team_id = %q (Team Alpha), got %v", teamAlphaID, aliceTeamID)
	}

	var bobTeamID *string
	if err := pool.QueryRow(ctx,
		`SELECT team_id::text FROM usage_events WHERE execution_key = 'kagent:task-team-bob'`,
	).Scan(&bobTeamID); err != nil {
		t.Fatalf("query bob usage_events: %v", err)
	}
	if bobTeamID != nil {
		t.Fatalf("expected bob usage_events.team_id = NULL, got %q", *bobTeamID)
	}
}

func TestAnswerQuestionUsesDurablyPersistedAnswerAndDeduplicatesResume(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		taskID     = "task-question-race-1"
		sessionID  = "sess-question-race-1"
		questionID = "ask-race-1"
	)
	reqID := threads.KagentEventID("question:" + taskID + ":" + questionID)

	var (
		mu               sync.Mutex
		resumedResponses []kagent.A2AMessage
		completed        atomic.Bool
		resumeOnce       sync.Once
	)
	resumeStarted := make(chan struct{})
	releaseResume := make(chan struct{})

	pauseTask := &kagent.A2ATask{
		ID:        taskID,
		ContextID: sessionID,
		Status: kagent.A2ATaskStatus{
			State: "TASK_STATE_INPUT_REQUIRED",
			Message: &kagent.A2AMessage{
				MessageID:  "pause-q-race-1",
				Role:       "ROLE_AGENT",
				Extensions: []string{kagent.ExtHITL},
				Metadata: map[string]any{
					kagent.ExtHITL: map[string]any{
						"type": "ask_user_request",
						"id":   questionID,
						"questions": []map[string]any{
							{"question": "Which choice?", "choices": []string{"Choice A", "Choice B"}, "multiple": false},
						},
					},
				},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		switch req.Method {
		case "GetTask":
			w.Header().Set("Content-Type", "application/json")
			if completed.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result": &kagent.A2ATask{
						ID:        taskID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Choice applied."}}}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  pauseTask,
			})

		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "text/event-stream")

			hitl := kagent.HITLPayload(&p.Message)
			if hitl != nil && hitl["type"] == "ask_user_response" {
				msgCopy := p.Message
				mu.Lock()
				resumedResponses = append(resumedResponses, msgCopy)
				mu.Unlock()

				resumeOnce.Do(func() { close(resumeStarted) })
				select {
				case <-releaseResume:
				case <-r.Context().Done():
					return
				}

				completed.Store(true)
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        taskID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Choice applied."}}}},
					},
				})
				return
			}

			writeSSE(w, kagent.A2AUpdate{Task: pauseTask})
		}
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()))
	defer rt.Close()

	msgID := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "ask me a question",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "question_request persisted", func() bool {
		events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
		if err != nil {
			return false
		}
		for _, ev := range events {
			if ev.ID == reqID {
				return true
			}
		}
		return false
	})

	start := make(chan struct{})
	errCh := make(chan error, 2)
	go func() {
		<-start
		errCh <- rt.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"Choice A"}})
	}()
	go func() {
		<-start
		errCh <- rt.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"Choice B"}})
	}()
	close(start)

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent AnswerQuestion %d: %v", i, err)
		}
	}

	select {
	case <-resumeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ask_user_response to reach kagent")
	}

	// Third sequential AnswerQuestion while resumption is still in-flight must deduplicate cleanly.
	if err := rt.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"Choice B"}}); err != nil {
		t.Fatalf("third AnswerQuestion while in-flight: %v", err)
	}

	close(releaseResume)

	waitUntil(t, 5*time.Second, "turn settles completed after question answer", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	// Verify exactly ONE question_answer row exists in thread_events and capture its authoritative payload.
	rows, err := env.store.Pool().Query(ctx,
		`SELECT payload FROM thread_events WHERE chat_id = $1 AND type = 'question_answer'`,
		chat.ID,
	)
	if err != nil {
		t.Fatalf("query question_answer rows: %v", err)
	}
	defer rows.Close()

	var persistedPayloads [][]byte
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan question_answer row: %v", err)
		}
		persistedPayloads = append(persistedPayloads, raw)
	}
	if len(persistedPayloads) != 1 {
		t.Fatalf("expected exactly 1 question_answer row in thread_events, got %d", len(persistedPayloads))
	}

	var persisted struct {
		RequestID string     `json:"request_id"`
		Answers   [][]string `json:"answers"`
	}
	if err := json.Unmarshal(persistedPayloads[0], &persisted); err != nil {
		t.Fatalf("unmarshal persisted question_answer: %v", err)
	}
	if persisted.RequestID != reqID || len(persisted.Answers) != 1 || len(persisted.Answers[0]) != 1 {
		t.Fatalf("unexpected persisted question_answer payload: %s", string(persistedPayloads[0]))
	}
	persistedChoice := persisted.Answers[0][0]
	if persistedChoice != "Choice A" && persistedChoice != "Choice B" {
		t.Fatalf("unexpected persisted choice: %q", persistedChoice)
	}

	mu.Lock()
	gotResps := append([]kagent.A2AMessage(nil), resumedResponses...)
	mu.Unlock()
	if len(gotResps) != 1 {
		t.Fatalf("expected mock kagent to receive ask_user_response exactly once, got %d", len(gotResps))
	}
	wantMsgID := threads.KagentEventID("question-response:" + reqID)
	if gotResps[0].MessageID != wantMsgID {
		t.Fatalf("unexpected ask_user_response message_id: got %q want %q", gotResps[0].MessageID, wantMsgID)
	}

	hitl := kagent.HITLPayload(&gotResps[0])
	if hitl == nil {
		t.Fatalf("missing HITL payload in resumed message: %+v", gotResps[0])
	}
	rawAnswers, _ := json.Marshal(hitl["answers"])
	var forwarded []struct {
		Answer []string `json:"answer"`
	}
	if err := json.Unmarshal(rawAnswers, &forwarded); err != nil {
		t.Fatalf("unmarshal forwarded answers %s: %v", rawAnswers, err)
	}
	if len(forwarded) != 1 || len(forwarded[0].Answer) != 1 || forwarded[0].Answer[0] != persistedChoice {
		t.Fatalf("forwarded answer %+v does not match durably persisted choice %q", forwarded, persistedChoice)
	}
}

func TestHTTPK8sClientReloadsRotatedToken(t *testing.T) {
	ctx := context.Background()

	var (
		mu            sync.Mutex
		expectedToken = "token-v1"
		seenAuth      []string
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHdr := r.Header.Get("Authorization")
		mu.Lock()
		seenAuth = append(seenAuth, authHdr)
		want := "Bearer " + expectedToken
		mu.Unlock()

		if authHdr != want {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(kagent.K8sAgentCRD{
			APIVersion: kagent.KagentAPIVersion,
			Kind:       "Agent",
			Metadata:   kagent.K8sObjectMeta{Name: "agent-alpha", Namespace: "guild"},
		})
	}))
	defer srv.Close()

	saDir := t.TempDir()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(saDir, "ca.crt"), caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	tokenPath := filepath.Join(saDir, "token")
	if err := os.WriteFile(tokenPath, []byte("token-v1\n"), 0o600); err != nil {
		t.Fatalf("write initial token: %v", err)
	}

	client, err := kagent.NewK8sClientFromDir(srv.URL, saDir)
	if err != nil {
		t.Fatalf("NewK8sClientFromDir: %v", err)
	}

	// 1. Initial call uses token-v1.
	agent, err := client.GetAgent(ctx, "guild", "agent-alpha")
	if err != nil || agent == nil || agent.Metadata.Name != "agent-alpha" {
		t.Fatalf("initial GetAgent failed: agent=%+v err=%v", agent, err)
	}
	mu.Lock()
	if len(seenAuth) != 1 || seenAuth[0] != "Bearer token-v1" {
		t.Fatalf("expected [Bearer token-v1], got %v", seenAuth)
	}
	seenAuth = nil
	expectedToken = "token-v2"
	mu.Unlock()

	// 2. Atomic symlink/rename replacement (projected ServiceAccount mount rotation).
	dataV2 := filepath.Join(saDir, "..data_v2")
	if err := os.Mkdir(dataV2, 0o700); err != nil {
		t.Fatalf("mkdir ..data_v2: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataV2, "token"), []byte("token-v2\n"), 0o600); err != nil {
		t.Fatalf("write ..data_v2/token: %v", err)
	}
	if err := os.Symlink("..data_v2", filepath.Join(saDir, "..data")); err != nil {
		t.Fatalf("symlink ..data: %v", err)
	}
	tmpLink := filepath.Join(saDir, "token.tmp")
	if err := os.Symlink("..data/token", tmpLink); err != nil {
		t.Fatalf("symlink token.tmp: %v", err)
	}
	if err := os.Rename(tmpLink, tokenPath); err != nil {
		t.Fatalf("rename token.tmp -> token: %v", err)
	}

	agent, err = client.GetAgent(ctx, "guild", "agent-alpha")
	if err != nil || agent == nil || agent.Metadata.Name != "agent-alpha" {
		t.Fatalf("GetAgent after symlink rotation failed: agent=%+v err=%v", agent, err)
	}
	mu.Lock()
	if len(seenAuth) == 0 || seenAuth[len(seenAuth)-1] != "Bearer token-v2" {
		t.Fatalf("expected last auth Bearer token-v2 after symlink rotation, got %v", seenAuth)
	}
	seenAuth = nil
	expectedToken = "token-v2-extended"
	mu.Unlock()

	// 3. Same-second in-place overwrite with different size (preserving mtime) reloads without 401.
	beforeInfo, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat token before in-place overwrite: %v", err)
	}
	if err := os.WriteFile(tokenPath, []byte("token-v2-extended\n"), 0o600); err != nil {
		t.Fatalf("in-place write token: %v", err)
	}
	if err := os.Chtimes(tokenPath, beforeInfo.ModTime(), beforeInfo.ModTime()); err != nil {
		t.Fatalf("chtimes token: %v", err)
	}

	if _, err := client.GetAgent(ctx, "guild", "agent-alpha"); err != nil {
		t.Fatalf("GetAgent after same-mtime size-changing overwrite failed: %v", err)
	}
	mu.Lock()
	if len(seenAuth) != 1 || seenAuth[0] != "Bearer token-v2-extended" {
		t.Fatalf("expected immediate reload without 401 ([Bearer token-v2-extended]), got %v", seenAuth)
	}
	seenAuth = nil
	expectedToken = "token-v2"
	mu.Unlock()

	// Reset to fixed-length "token-v2" and prime the cache.
	if err := os.WriteFile(tokenPath, []byte("token-v2"), 0o600); err != nil {
		t.Fatalf("write token-v2: %v", err)
	}
	if _, err := client.GetAgent(ctx, "guild", "agent-alpha"); err != nil {
		t.Fatalf("GetAgent prime token-v2 failed: %v", err)
	}
	v2Info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat token-v2: %v", err)
	}

	// 4. Overwrite with identical length AND identical mtime so fast-path stat matches;
	// 401 Unauthorized must trigger bearerToken(true) and retry once with token-v3.
	mu.Lock()
	seenAuth = nil
	expectedToken = "token-v3"
	mu.Unlock()
	if err := os.WriteFile(tokenPath, []byte("token-v3"), 0o600); err != nil {
		t.Fatalf("write token-v3: %v", err)
	}
	if err := os.Chtimes(tokenPath, v2Info.ModTime(), v2Info.ModTime()); err != nil {
		t.Fatalf("chtimes token-v3 to v2 mtime: %v", err)
	}

	if _, err := client.GetAgent(ctx, "guild", "agent-alpha"); err != nil {
		t.Fatalf("GetAgent with identical mtime+size rotation failed: %v", err)
	}
	mu.Lock()
	if len(seenAuth) != 2 || seenAuth[0] != "Bearer token-v2" || seenAuth[1] != "Bearer token-v3" {
		t.Fatalf("expected 401 retry sequence [Bearer token-v2, Bearer token-v3], got %v", seenAuth)
	}
	seenAuth = nil
	mu.Unlock()

	// Subsequent call uses the freshly cached token-v3 directly with no 401.
	if _, err := client.GetAgent(ctx, "guild", "agent-alpha"); err != nil {
		t.Fatalf("GetAgent after 401 reload failed: %v", err)
	}
	mu.Lock()
	if len(seenAuth) != 1 || seenAuth[0] != "Bearer token-v3" {
		t.Fatalf("expected cached [Bearer token-v3], got %v", seenAuth)
	}
	mu.Unlock()
}

func TestFollowTaskRetriesTransientCommandLookupFailure(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		sessionID  = "sess-follow-lookup-retry-1"
		reply1Text = "First turn recovered after lookup failure."
		reply2Text = "Second queued turn completed."
	)
	msg1 := crypto.UUIDv7()
	msg2 := crypto.UUIDv7()
	task1ID := "task-follow-1-" + msg1[:8]
	task2ID := "task-follow-2-" + msg2[:8]

	var (
		completeTurn1 atomic.Bool
		getTaskCalls  atomic.Int32
		turn2Sent     atomic.Int32
	)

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
			w.Header().Set("Content-Type", "text/event-stream")
			if p.Message.MessageID == msg1 {
				// Emit working status and drop the stream so followTaskOwned takes over.
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
					},
				})
				return
			}
			turn2Sent.Add(1)
			if p.Message.ContextID != sessionID {
				t.Errorf("expected queued follow-up in session %q, got %q", sessionID, p.Message.ContextID)
			}
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task2ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{
						ArtifactID: "a2",
						Parts:      []kagent.A2APart{{Text: reply2Text}},
					}},
				},
			})

		case "GetTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(req.Params, &p)
			getTaskCalls.Add(1)
			taskObj := &kagent.A2ATask{
				ID:        p.ID,
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			}
			if p.ID == task1ID && completeTurn1.Load() {
				taskObj = &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{
						ArtifactID: "a1",
						Parts:      []kagent.A2APart{{Text: reply1Text}},
					}},
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "1",
				"result":  taskObj,
			})

		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	var lookupAttempts atomic.Int32
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithOrgSettings(env.orgStore),
		kagent.WithTurnCommandLookup(func(ctx context.Context, commandID, chatID string) (*threads.TurnCommand, error) {
			if commandID == msg1 && lookupAttempts.Add(1) <= 2 {
				return nil, errors.New("simulated transient postgres lookup failure")
			}
			return env.store.GetTurnCommand(ctx, commandID, chatID)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg1,
		Content:   "first turn whose stream drops",
	}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}

	// Wait until followTaskOwned has hit both injected transient DB lookup failures.
	waitUntil(t, 5*time.Second, "2 transient command lookup failures in followTaskOwned", func() bool {
		return lookupAttempts.Load() >= 2
	})

	// Queue a follow-up Turn on the same Thread while Turn 1 is still running.
	cmd2, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2,
		Content:   "queued follow-up turn",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	if cmd2.Status != "pending" {
		t.Fatalf("expected follow-up command to queue as pending while turn 1 runs, got %q", cmd2.Status)
	}

	// Allow upstream Task 1 to report TASK_STATE_COMPLETED on subsequent GetTask polls.
	completeTurn1.Store(true)

	waitUntil(t, 5*time.Second, "turn 1 completes after transient command lookup retries", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		return c != nil && c.Status == "completed"
	})

	waitUntil(t, 5*time.Second, "queued turn 2 is admitted and completes", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := lookupAttempts.Load(); got < 3 {
		t.Fatalf("expected at least 3 command lookup attempts (2 failures + recovery), got %d", got)
	}
	if got := getTaskCalls.Load(); got < 1 {
		t.Fatalf("expected followTaskOwned to poll GetTask after lookup recovery, got %d", got)
	}
	if got := turn2Sent.Load(); got != 1 {
		t.Fatalf("expected queued turn 2 to be dispatched once, got %d", got)
	}

	rows, err := pool.Query(ctx,
		`SELECT payload::text FROM thread_events
		 WHERE chat_id = $1::uuid AND type = 'assistant_message'
		 ORDER BY seq ASC`,
		chat.ID,
	)
	if err != nil {
		t.Fatalf("query assistant_message events: %v", err)
	}
	defer rows.Close()

	var payloads []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatalf("scan payload: %v", err)
		}
		payloads = append(payloads, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate assistant_message events: %v", err)
	}
	if len(payloads) != 2 {
		t.Fatalf("expected 2 assistant_message events, got %d: %v", len(payloads), payloads)
	}
	if !strings.Contains(payloads[0], reply1Text) {
		t.Fatalf("expected first assistant_message to contain %q, got %s", reply1Text, payloads[0])
	}
	if !strings.Contains(payloads[1], reply2Text) {
		t.Fatalf("expected second assistant_message to contain %q, got %s", reply2Text, payloads[1])
	}

	var generating bool
	if err := pool.QueryRow(ctx, `SELECT generating FROM chats WHERE id = $1::uuid`, chat.ID).Scan(&generating); err != nil {
		t.Fatalf("query chats.generating: %v", err)
	}
	if generating {
		t.Fatal("expected chats.generating to be false after both turns complete")
	}
}

// TestDrainRetriesTransientAdmissionFailuresAndDeduplicatesPerChat verifies Finding #70:
// transient AdmitNextKagent errors during both initial drain and post-settlement drain
// are retried with bounded exponential backoff without spawning duplicate per-chat drain
// goroutines, and Close cancels active retry loops cleanly.
func TestDrainRetriesTransientAdmissionFailuresAndDeduplicatesPerChat(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const sessionID = "sess-drain-retry-1"
	msg1 := crypto.UUIDv7()
	msg2 := crypto.UUIDv7()

	var (
		admitActive        atomic.Int32
		maxConcurrentAdmit atomic.Int32
		initialFailsLeft   atomic.Int32
		postSettleFails    atomic.Int32
		turn1Admitted      atomic.Bool
		admitCalls         atomic.Int32
		turn1Started       = make(chan struct{})
		releaseTurn1       = make(chan struct{})
		turn1Once          sync.Once
	)
	initialFailsLeft.Store(2)
	postSettleFails.Store(2)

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
		if req.Method != "SendStreamingMessage" {
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")

		if p.Message.MessageID == msg1 {
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-drain-1",
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
				},
			})
			turn1Once.Do(func() { close(turn1Started) })
			select {
			case <-releaseTurn1:
			case <-r.Context().Done():
				return
			}
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        "task-drain-1",
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Turn 1 done."}}}},
				},
			})
			return
		}

		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        "task-drain-2",
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Turn 2 done."}}}},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithNextKagentAdmitter(func(ctx context.Context, chatID string) (*threads.KagentCommand, error) {
			cur := admitActive.Add(1)
			defer admitActive.Add(-1)
			for {
				prev := maxConcurrentAdmit.Load()
				if cur <= prev || maxConcurrentAdmit.CompareAndSwap(prev, cur) {
					break
				}
			}
			admitCalls.Add(1)
			// Hold briefly while failing to detect any duplicate concurrent drain goroutines.
			if initialFailsLeft.Add(-1) >= 0 {
				time.Sleep(15 * time.Millisecond)
				return nil, errors.New("simulated transient postgres failure on initial drain")
			}
			if turn1Admitted.Load() {
				// Fail twice during post-settlement drain of msg2.
				c1, _ := env.store.GetTurnCommand(ctx, msg1, chatID)
				if c1 != nil && c1.Status == "completed" {
					if postSettleFails.Add(-1) >= 0 {
						return nil, errors.New("simulated transient postgres failure on post-settlement drain")
					}
				}
			}
			cmd, err := env.store.AdmitNextKagent(ctx, chatID)
			if err == nil && cmd != nil && cmd.ID == msg1 {
				turn1Admitted.Store(true)
			}
			return cmd, err
		}),
	)
	defer rt.Close()

	// Submit msg1 and msg2 back-to-back while initial admission is transiently failing.
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg1, Content: "first turn after transient admit failure",
	}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2, Content: "second queued turn after post-settle admit failure",
	}); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}

	select {
	case <-turn1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start after initial admission retries")
	}

	// Allow turn 1 to complete, triggering post-settlement drain (which also fails twice).
	close(releaseTurn1)

	waitUntil(t, 5*time.Second, "turn 1 completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		return c != nil && c.Status == "completed"
	})
	waitUntil(t, 5*time.Second, "turn 2 admitted and completed after post-settlement retry", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := maxConcurrentAdmit.Load(); got != 1 {
		t.Fatalf("expected at most 1 concurrent drain per chat, observed max %d", got)
	}
	if got := admitCalls.Load(); got < 6 {
		t.Fatalf("expected >= 6 AdmitNextKagent calls (initial retries + post-settlement retries), got %d", got)
	}

	// Verify Close cancels an actively retrying drain loop cleanly without hanging.
	chat2, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat 2: %v", err)
	}
	var closeTestCalls atomic.Int32
	rt2 := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(15*time.Millisecond),
		kagent.WithNextKagentAdmitter(func(ctx context.Context, chatID string) (*threads.KagentCommand, error) {
			closeTestCalls.Add(1)
			return nil, errors.New("persistent admission failure for shutdown test")
		}),
	)
	if _, err := rt2.Submit(ctx, env.orgID, env.userID, chat2.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(), Content: "shutdown during retry",
	}); err != nil {
		t.Fatalf("Submit shutdown test: %v", err)
	}
	waitUntil(t, 5*time.Second, "retry loop attempted multiple times", func() bool {
		return closeTestCalls.Load() >= 2
	})
	closed := make(chan struct{})
	go func() {
		rt2.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Runtime.Close hung while drain retry loop was active")
	}
}

// TestLinkTaskRetriesOnSubsequentUpdateAndPostStream verifies Finding #72 for LinkTask:
// transient LinkTask failures do not mark linkage complete in memory; linkage retries on
// subsequent stream updates and before terminal settlement so Session/Task bindings persist.
func TestLinkTaskRetriesOnSubsequentUpdateAndPostStream(t *testing.T) {
	t.Run("SubsequentStreamUpdate", func(t *testing.T) {
		env := setupKagentEnv(t)
		ctx := context.Background()

		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		const (
			sessionID = "sess-link-retry-subseq-1"
			task1ID   = "task-link-subseq-1"
			task2ID   = "task-link-subseq-2"
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()

		var (
			linkAttempts atomic.Int32
			turn2CtxID   atomic.Value
		)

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
			if req.Method != "SendStreamingMessage" {
				return
			}
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(req.Params, &p)
			w.Header().Set("Content-Type", "text/event-stream")

			if p.Message.MessageID == msg1 {
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
					},
				})
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Linked on update 2."}}}},
					},
				})
				return
			}

			turn2CtxID.Store(p.Message.ContextID)
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task2ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Turn 2 reused session."}}}},
				},
			})
		}))
		defer srv.Close()

		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(10*time.Millisecond),
			kagent.WithTaskLinker(func(ctx context.Context, chatID, orgID, commandID, agent, sessID, taskID string) error {
				if commandID == msg1 && linkAttempts.Add(1) == 1 {
					return errors.New("simulated transient LinkTask failure on update 1")
				}
				return env.store.LinkTask(ctx, chatID, orgID, commandID, agent, sessID, taskID)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "first turn",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn 1 completed", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})

		if got := linkAttempts.Load(); got < 2 {
			t.Fatalf("expected LinkTask retried at least twice for msg1, got %d", got)
		}
		sess, err := env.store.GetSession(ctx, env.orgID, chat.ID)
		if err != nil || sess.SessionID == nil || *sess.SessionID != sessionID {
			t.Fatalf("expected chats.kagent_session_id = %q, got %+v err=%v", sessionID, sess, err)
		}
		cmd1, err := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		if err != nil || cmd1 == nil || cmd1.KagentTaskID == nil || *cmd1.KagentTaskID != task1ID {
			t.Fatalf("expected turn_commands.kagent_task_id = %q, got %+v err=%v", task1ID, cmd1, err)
		}

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "second turn reuses session",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn 2 completed", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})
		if got, _ := turn2CtxID.Load().(string); got != sessionID {
			t.Fatalf("expected turn 2 ContextID = %q, got %q", sessionID, got)
		}
	})

	t.Run("PostStreamBeforeSettlement", func(t *testing.T) {
		env := setupKagentEnv(t)
		ctx := context.Background()

		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		const (
			sessionID = "sess-link-retry-post-1"
			task1ID   = "task-link-post-1"
		)
		msg1 := crypto.UUIDv7()
		var linkAttempts atomic.Int32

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
			if req.Method != "SendStreamingMessage" {
				return
			}
			// Emit a SINGLE terminal event so there are no subsequent stream updates.
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Linked post-stream."}}}},
				},
			})
		}))
		defer srv.Close()

		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(10*time.Millisecond),
			kagent.WithTaskLinker(func(ctx context.Context, chatID, orgID, commandID, agent, sessID, taskID string) error {
				if commandID == msg1 && linkAttempts.Add(1) <= 3 {
					return errors.New("simulated transient LinkTask failure outlasting stream")
				}
				return env.store.LinkTask(ctx, chatID, orgID, commandID, agent, sessID, taskID)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "single event stream",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn 1 completed after post-stream LinkTask retry", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})

		if got := linkAttempts.Load(); got != 4 {
			t.Fatalf("expected 4 LinkTask attempts (3 failures + 1 success), got %d", got)
		}
		sess, err := env.store.GetSession(ctx, env.orgID, chat.ID)
		if err != nil || sess.SessionID == nil || *sess.SessionID != sessionID {
			t.Fatalf("expected chats.kagent_session_id = %q persisted before settlement, got %+v err=%v", sessionID, sess, err)
		}
		cmd1, err := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		if err != nil || cmd1 == nil || cmd1.KagentTaskID == nil || *cmd1.KagentTaskID != task1ID {
			t.Fatalf("expected turn_commands.kagent_task_id = %q persisted before settlement, got %+v err=%v", task1ID, cmd1, err)
		}
	})
}

// TestLinkCommandTaskOnlyRetriesTransientFailure verifies Finding #72 for LinkCommandTaskOnly
// when preserveChatBinding is true (forced kagent target on an already-bound Thread).
func TestLinkCommandTaskOnlyRetriesTransientFailure(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		boundAgent   = "kagent/guild-assistant"
		boundSession = "sess-preserved-binding-1"
		forcedAgent  = "kagent/other-specialist"
		forcedSess   = "sess-forced-cmd-1"
		forcedTask   = "task-forced-cmd-1"
	)
	seedCmdID := crypto.UUIDv7()
	if _, err := env.store.AcceptTurnCommand(ctx, seedCmdID, env.orgID, env.userID, chat.ID,
		threads.SubmitTurnRequest{MessageID: seedCmdID, Content: "seed"},
		threads.TurnPayload{UserMessage: "seed", KagentTarget: boundAgent}, false,
	); err != nil {
		t.Fatalf("seed command: %v", err)
	}
	if err := env.store.LinkTask(ctx, chat.ID, env.orgID, seedCmdID, boundAgent, boundSession, "task-seed-binding-1"); err != nil {
		t.Fatalf("seed LinkTask: %v", err)
	}
	if _, err := env.store.Pool().Exec(ctx, `UPDATE turn_commands SET status = 'completed', finished_at = now() WHERE id = $1`, seedCmdID); err != nil {
		t.Fatalf("complete seed command: %v", err)
	}

	var linkOnlyAttempts atomic.Int32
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
		if req.Method != "SendStreamingMessage" {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        forcedTask,
				ContextID: forcedSess,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        forcedTask,
				ContextID: forcedSess,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Forced agent completed."}}}},
			},
		})
	}))
	defer srv.Close()

	msgID := crypto.UUIDv7()
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithCommandTaskOnlyLinker(func(ctx context.Context, chatID, commandID, sessID, taskID string) error {
			if commandID == msgID && linkOnlyAttempts.Add(1) <= 2 {
				return errors.New("simulated transient LinkCommandTaskOnly failure")
			}
			return env.store.LinkCommandTaskOnly(ctx, chatID, commandID, sessID, taskID)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID:   msgID,
		Content:     "run forced agent without clobbering chat binding",
		KagentAgent: forcedAgent,
	}); err != nil {
		t.Fatalf("Submit forced: %v", err)
	}

	waitUntil(t, 5*time.Second, "forced turn completed after LinkCommandTaskOnly retries", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := linkOnlyAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 LinkCommandTaskOnly attempts (2 failures + 1 success), got %d", got)
	}
	cmd, err := env.store.GetTurnCommand(ctx, msgID, chat.ID)
	if err != nil || cmd == nil || cmd.KagentTaskID == nil || *cmd.KagentTaskID != forcedTask {
		t.Fatalf("expected turn_commands.kagent_task_id = %q, got %+v err=%v", forcedTask, cmd, err)
	}
	var payload map[string]any
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["kagent_session_id"] != forcedSess {
		t.Fatalf("expected payload.kagent_session_id = %q, got %v", forcedSess, payload["kagent_session_id"])
	}
	sess, err := env.store.GetSession(ctx, env.orgID, chat.ID)
	if err != nil || sess.Agent == nil || *sess.Agent != boundAgent || sess.SessionID == nil || *sess.SessionID != boundSession {
		t.Fatalf("expected chat binding preserved (%q, %q), got %+v err=%v", boundAgent, boundSession, sess, err)
	}
}

// TestReplacementSessionCallbackRetriesTransientFailures verifies Finding #72 for the
// replacement-Session callback (after ErrSessionNotFound): transient failures in
// ReplaceKagentSession, RecordSessionRestored, and LinkTask are all retried until persisted.
func TestReplacementSessionCallbackRetriesTransientFailures(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		agentTarget = "kagent/guild-assistant"
		oldSession  = "sess-stale-replace-1"
		newSession  = "sess-fresh-replace-2"
		newTaskID   = "task-fresh-replace-2"
	)
	seedCmdID := crypto.UUIDv7()
	if _, err := env.store.AcceptTurnCommand(ctx, seedCmdID, env.orgID, env.userID, chat.ID,
		threads.SubmitTurnRequest{MessageID: seedCmdID, Content: "prior turn"},
		threads.TurnPayload{UserMessage: "prior turn", KagentTarget: agentTarget}, false,
	); err != nil {
		t.Fatalf("seed command: %v", err)
	}
	if err := env.store.LinkTask(ctx, chat.ID, env.orgID, seedCmdID, agentTarget, oldSession, "task-stale-1"); err != nil {
		t.Fatalf("seed LinkTask: %v", err)
	}
	if _, _, err := env.store.AppendEvent(ctx, chat.ID, seedCmdID, "user_message", map[string]any{
		"type": "user_message", "content": "prior turn",
	}); err != nil {
		t.Fatalf("seed user_message: %v", err)
	}
	if _, err := env.store.Pool().Exec(ctx, `UPDATE turn_commands SET status = 'completed', finished_at = now() WHERE id = $1`, seedCmdID); err != nil {
		t.Fatalf("complete seed command: %v", err)
	}

	var (
		replaceAttempts  atomic.Int32
		restoredAttempts atomic.Int32
		linkAttempts     atomic.Int32
		streamCalls      atomic.Int32
	)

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
		if req.Method != "SendStreamingMessage" {
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)

		call := streamCalls.Add(1)
		if call == 1 {
			if p.Message.ContextID != oldSession {
				t.Errorf("expected first attempt to use stale session %q, got %q", oldSession, p.Message.ContextID)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("session not found"))
			return
		}
		if p.Message.ContextID != "" {
			t.Errorf("expected replacement-session retry to send empty ContextID, got %q", p.Message.ContextID)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        newTaskID,
				ContextID: newSession,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Restored on fresh session."}}}},
			},
		})
	}))
	defer srv.Close()

	msgID := crypto.UUIDv7()
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithSessionReplacer(func(ctx context.Context, chatID, agent, newSessID string) error {
			if replaceAttempts.Add(1) <= 2 {
				return errors.New("simulated transient ReplaceKagentSession failure")
			}
			return env.store.ReplaceKagentSession(ctx, chatID, agent, newSessID)
		}),
		kagent.WithSessionRestoredRecorder(func(ctx context.Context, chatID, newSessID string) (*threads.ThreadEventRow, bool, error) {
			if restoredAttempts.Add(1) <= 2 {
				return nil, false, errors.New("simulated transient RecordSessionRestored failure")
			}
			return env.store.RecordSessionRestored(ctx, chatID, newSessID)
		}),
		kagent.WithTaskLinker(func(ctx context.Context, chatID, orgID, commandID, agent, sessID, taskID string) error {
			if commandID == msgID && linkAttempts.Add(1) <= 2 {
				return errors.New("simulated transient replacement LinkTask failure")
			}
			return env.store.LinkTask(ctx, chatID, orgID, commandID, agent, sessID, taskID)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msgID, Content: "continue after upstream session loss",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitUntil(t, 5*time.Second, "replacement-session turn completed after retries", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msgID, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := replaceAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 ReplaceKagentSession attempts, got %d", got)
	}
	if got := restoredAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 RecordSessionRestored attempts, got %d", got)
	}
	if got := linkAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 LinkTask attempts, got %d", got)
	}

	sess, err := env.store.GetSession(ctx, env.orgID, chat.ID)
	if err != nil || sess.SessionID == nil || *sess.SessionID != newSession {
		t.Fatalf("expected chats.kagent_session_id = %q, got %+v err=%v", newSession, sess, err)
	}
	cmd, err := env.store.GetTurnCommand(ctx, msgID, chat.ID)
	if err != nil || cmd == nil || cmd.KagentTaskID == nil || *cmd.KagentTaskID != newTaskID {
		t.Fatalf("expected turn_commands.kagent_task_id = %q, got %+v err=%v", newTaskID, cmd, err)
	}

	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	foundRestored := false
	for _, ev := range events {
		if strings.Contains(string(ev.Event), threads.SessionRestoredSummary) && strings.Contains(string(ev.Event), newSession) {
			foundRestored = true
		}
	}
	if !foundRestored {
		t.Fatalf("expected durable session-restored compaction event for %q, got %d events", newSession, len(events))
	}
}

// TestStreamedTerminalSettlementRetriesBeyondBoundedAttemptsAndDrainsQueue verifies Finding #73:
// when a DB outage outlasts settle's 3 bounded attempts on a streamed terminal task, the runtime
// retains a retrying settlement observer so settlement completes without Recover() and drains
// subsequent queued turns.
func TestStreamedTerminalSettlementRetriesBeyondBoundedAttemptsAndDrainsQueue(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		sessionID  = "sess-settle-outage-1"
		reply1Text = "Turn 1 settled after prolonged outage."
		reply2Text = "Turn 2 drained automatically."
	)
	msg1 := crypto.UUIDv7()
	msg2 := crypto.UUIDv7()
	task1ID := "task-settle-outage-1"
	task2ID := "task-settle-outage-2"

	turn1Streamed := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var turn1Once sync.Once
	var usageAttempts atomic.Int32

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
		if req.Method != "SendStreamingMessage" {
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")

		if p.Message.MessageID == msg1 {
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
				},
			})
			turn1Once.Do(func() { close(turn1Streamed) })
			select {
			case <-releaseTurn1:
			case <-r.Context().Done():
				return
			}
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: reply1Text}}}},
					Metadata: map[string]any{
						kagent.ExtUsage: map[string]any{
							"inputTokens":  500,
							"outputTokens": 120,
							"model":        "gpt-5",
						},
					},
				},
			})
			return
		}

		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        task2ID,
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: reply2Text}}}},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithSettlementRetryBackoff(25*time.Millisecond),
		kagent.WithUsageRecorderTx(func(ctx context.Context, tx pgx.Tx, in threads.UsageEventInput) (bool, error) {
			if in.ExecutionKey == "kagent:"+task1ID && usageAttempts.Add(1) <= 5 {
				return false, errors.New("simulated outage outlasting 3 bounded attempts")
			}
			return threads.RecordUsageEventTx(ctx, tx, in)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg1, Content: "turn 1 hits settlement outage",
	}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	select {
	case <-turn1Streamed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}

	// Queue turn 2 while turn 1 is still running.
	cmd2, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2, Content: "queued turn 2",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	if cmd2.Status != "pending" {
		t.Fatalf("expected turn 2 pending while turn 1 runs, got %q", cmd2.Status)
	}

	close(releaseTurn1)

	waitUntil(t, 5*time.Second, "turn 1 settled after background settlement retry", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		return c != nil && c.Status == "completed"
	})
	waitUntil(t, 5*time.Second, "queued turn 2 drained and completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := usageAttempts.Load(); got != 6 {
		t.Fatalf("expected 6 usage attempts (5 failures across 2 settle rounds + 1 success), got %d", got)
	}

	var usageCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE execution_key = $1`, "kagent:"+task1ID).Scan(&usageCount); err != nil {
		t.Fatalf("count usage_events: %v", err)
	}
	if usageCount != 1 {
		t.Fatalf("expected 1 usage_events row for turn 1, got %d", usageCount)
	}
}

// TestStreamedTerminalSettlementRetriesTransientFinishCommandFailure verifies Finding #73:
// a transient FinishCommand failure after persistTerminalSettlement commits is retried cleanly
// (without duplicating transcript/usage rows) and then drains the next queued Turn.
func TestStreamedTerminalSettlementRetriesTransientFinishCommandFailure(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		sessionID  = "sess-finish-retry-1"
		reply1Text = "Turn 1 settled after FinishCommand retry."
		reply2Text = "Turn 2 drained after FinishCommand recovery."
	)
	msg1 := crypto.UUIDv7()
	msg2 := crypto.UUIDv7()
	task1ID := "task-finish-retry-1"
	task2ID := "task-finish-retry-2"

	turn1Started := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var turn1Once sync.Once
	var finishAttempts atomic.Int32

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
		if req.Method != "SendStreamingMessage" {
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")

		if p.Message.MessageID == msg1 {
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
				},
			})
			turn1Once.Do(func() { close(turn1Started) })
			select {
			case <-releaseTurn1:
			case <-r.Context().Done():
				return
			}
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: reply1Text}}}},
					Metadata: map[string]any{
						kagent.ExtUsage: map[string]any{
							"inputTokens":  300,
							"outputTokens": 75,
							"model":        "gpt-5",
						},
					},
				},
			})
			return
		}

		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        task2ID,
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: reply2Text}}}},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithSettlementRetryBackoff(25*time.Millisecond),
		kagent.WithCommandFinisher(func(ctx context.Context, chatID, orgID, userID, commandID, invocationID, terminalStatus string) (bool, error) {
			if commandID == msg1 && finishAttempts.Add(1) <= 2 {
				return false, errors.New("simulated transient FinishCommand failure")
			}
			return env.store.FinishCommand(ctx, chatID, orgID, userID, commandID, invocationID, terminalStatus)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg1, Content: "turn 1 hits FinishCommand failure",
	}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	select {
	case <-turn1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2, Content: "queued turn 2",
	}); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}

	close(releaseTurn1)

	waitUntil(t, 5*time.Second, "turn 1 completed after FinishCommand retry", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		return c != nil && c.Status == "completed"
	})
	waitUntil(t, 5*time.Second, "queued turn 2 completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		return c != nil && c.Status == "completed"
	})

	if got := finishAttempts.Load(); got != 3 {
		t.Fatalf("expected 3 FinishCommand attempts for msg1 (2 failures + 1 success), got %d", got)
	}

	var assistantCount, usageCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message'`,
		chat.ID,
	).Scan(&assistantCount); err != nil {
		t.Fatalf("count assistant_message: %v", err)
	}
	if assistantCount != 2 {
		t.Fatalf("expected exactly 2 assistant_message events (no duplicates), got %d", assistantCount)
	}
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM usage_events WHERE execution_key = $1`,
		"kagent:"+task1ID,
	).Scan(&usageCount); err != nil {
		t.Fatalf("count usage_events: %v", err)
	}
	if usageCount != 1 {
		t.Fatalf("expected exactly 1 usage_events row for turn 1, got %d", usageCount)
	}
}

// TestStopRetriesTransientCancelTaskFailureInLoopAndBackground verifies Finding #74:
// CancelTask failures do not mark cancelSent; cancellation retries within the bounded wait
// loop and, if the wait expires before cancellation succeeds, a deduplicated background retry
// goroutine continues retrying until the Task cancels and settles (draining queued turns).
func TestStopRetriesTransientCancelTaskFailureInLoopAndBackground(t *testing.T) {
	t.Run("RetryWithinWaitLoop", func(t *testing.T) {
		env := setupKagentEnv(t)
		ctx := context.Background()

		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		const (
			sessionID = "sess-cancel-loop-1"
			task1ID   = "task-cancel-loop-1"
			task2ID   = "task-cancel-loop-2"
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()

		var (
			cancelAttempts atomic.Int32
			canceled       atomic.Bool
			turn1Started   = make(chan struct{})
			cancelDone     = make(chan struct{})
			startOnce      sync.Once
			cancelOnce     sync.Once
		)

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
				w.Header().Set("Content-Type", "text/event-stream")
				if p.Message.MessageID == msg1 {
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
						},
					})
					startOnce.Do(func() { close(turn1Started) })
					// Keep SSE open until CancelTask actually succeeds.
					select {
					case <-cancelDone:
					case <-r.Context().Done():
						return
					}
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"},
						},
					})
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task2ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Queued turn 2 ran after cancel."}}}},
					},
				})

			case "CancelTask":
				n := cancelAttempts.Add(1)
				if n <= 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte("transient cancel outage"))
					return
				}
				canceled.Store(true)
				cancelOnce.Do(func() { close(cancelDone) })
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result": &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"},
					},
				})

			case "GetTask":
				state := "TASK_STATE_WORKING"
				if canceled.Load() {
					state = "TASK_STATE_CANCELED"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result": &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: state},
					},
				})
			}
		}))
		defer srv.Close()

		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "long running turn",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		select {
		case <-turn1Started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn 1 stream")
		}
		waitUntil(t, 5*time.Second, "turn 1 task linked", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.KagentTaskID != nil && *c.KagentTaskID == task1ID
		})

		// Queue a follow-up turn while turn 1 is open.
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "queued behind canceled turn",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}

		// Stop must retry CancelTask across the 2 transient failures and settle turn 1.
		if err := rt.Stop(ctx, env.orgID, env.userID, chat.ID); err != nil {
			t.Fatalf("Stop: %v", err)
		}

		if got := cancelAttempts.Load(); got < 3 {
			t.Fatalf("expected >= 3 CancelTask attempts (2 failures + 1 success), got %d", got)
		}
		waitUntil(t, 5*time.Second, "turn 1 settled cancelled", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "cancelled"
		})
		waitUntil(t, 5*time.Second, "queued turn 2 admitted and completed", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})
	})

	t.Run("BackgroundRetryAfterBoundedWaitExpires", func(t *testing.T) {
		env := setupKagentEnv(t)
		ctx := context.Background()

		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		const (
			sessionID = "sess-cancel-bg-1"
			task1ID   = "task-cancel-bg-1"
			task2ID   = "task-cancel-bg-2"
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()

		var (
			cancelAttempts atomic.Int32
			allowCancel    atomic.Bool
			canceled       atomic.Bool
			turn1Started   = make(chan struct{})
			cancelDone     = make(chan struct{})
			startOnce      sync.Once
			cancelOnce     sync.Once
		)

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
				w.Header().Set("Content-Type", "text/event-stream")
				if p.Message.MessageID == msg1 {
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
						},
					})
					startOnce.Do(func() { close(turn1Started) })
					select {
					case <-cancelDone:
					case <-r.Context().Done():
						return
					}
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"},
						},
					})
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task2ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Stop-and-send ran after bg cancel."}}}},
					},
				})

			case "CancelTask":
				cancelAttempts.Add(1)
				if !allowCancel.Load() {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = w.Write([]byte("cancel endpoint down"))
					return
				}
				canceled.Store(true)
				cancelOnce.Do(func() { close(cancelDone) })
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result": &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_CANCELED"},
					},
				})

			case "GetTask":
				state := "TASK_STATE_WORKING"
				if canceled.Load() {
					state = "TASK_STATE_CANCELED"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result": &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: state},
					},
				})
			}
		}))
		defer srv.Close()

		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
			kagent.WithCancelWaitTimeout(80*time.Millisecond),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "long running turn with slow cancel recovery",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		select {
		case <-turn1Started:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn 1 stream")
		}
		waitUntil(t, 5*time.Second, "turn 1 task linked", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.KagentTaskID != nil && *c.KagentTaskID == task1ID
		})
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "stop_and_send queued turn",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}

		// StopAndSend returns once the 80ms wait expires, while CancelTask is STILL failing.
		if err := rt.StopAndSend(ctx, env.orgID, env.userID, chat.ID, msg2); err != nil {
			t.Fatalf("StopAndSend: %v", err)
		}
		attemptsAtReturn := cancelAttempts.Load()
		if attemptsAtReturn < 1 {
			t.Fatalf("expected at least 1 CancelTask attempt before wait expired, got %d", attemptsAtReturn)
		}

		// Wait for the background cancel retry goroutine to keep retrying AFTER StopAndSend returned.
		waitUntil(t, 5*time.Second, "background cancel retry attempts after StopAndSend returned", func() bool {
			return cancelAttempts.Load() > attemptsAtReturn
		})

		// A duplicate Stop call while background cancel retry is active must remain safe/deduplicated.
		if err := rt.Stop(ctx, env.orgID, env.userID, chat.ID); err != nil {
			t.Fatalf("second Stop while background retry active: %v", err)
		}

		// Now let CancelTask recover; background retry must cancel & settle turn 1 and drain turn 2!
		allowCancel.Store(true)

		waitUntil(t, 5*time.Second, "turn 1 settled cancelled via background retry", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "cancelled"
		})
		waitUntil(t, 5*time.Second, "queued turn 2 drained and completed after background cancel", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})
	})
}

// TestHandlePauseRetriesTransientPersistenceFailures verifies Finding #80:
// transient PostgreSQL failures while persisting interactive question_request /
// approval_request / auto approval_decision events (or reading approval policy /
// decision / request state) during handlePause do NOT drop the observer. Both
// the streamed execution paths (executeCommand, resumeAfterHITL) and
// followTaskOwned retain a retrying observer until the pause event is durably
// committed and pushed via guild_thread_committed, without duplicating events.
func TestHandlePauseRetriesTransientPersistenceFailures(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	startThreadNotifyCounter := func(t *testing.T, chatID string) (*atomic.Int32, func()) {
		t.Helper()
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire listen conn: %v", err)
		}
		if _, err := conn.Exec(ctx, "LISTEN guild_thread_committed"); err != nil {
			conn.Release()
			t.Fatalf("LISTEN guild_thread_committed: %v", err)
		}
		var count atomic.Int32
		listenCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				n, err := conn.Conn().WaitForNotification(listenCtx)
				if err != nil {
					return
				}
				if n.Channel == "guild_thread_committed" && n.Payload == chatID {
					count.Add(1)
				}
			}
		}()
		stop := func() {
			cancel()
			<-done
			_, _ = conn.Exec(context.Background(), "UNLISTEN guild_thread_committed")
			conn.Release()
		}
		return &count, stop
	}

	t.Run("streamed_question_request_retries_until_committed", func(t *testing.T) {
		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		notifyCount, stopListen := startThreadNotifyCounter(t, chat.ID)
		defer stopListen()

		const (
			sessionID  = "sess-pause-q-stream-1"
			task1ID    = "task-pause-q-stream-1"
			task2ID    = "task-pause-q-stream-2"
			questionID = "q-stream-1"
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()
		reqID := threads.KagentEventID("question:" + task1ID + ":" + questionID)

		pauseTask := &kagent.A2ATask{
			ID:        task1ID,
			ContextID: sessionID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-q-stream-1",
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "ask_user_request",
							"id":   questionID,
							"questions": []map[string]any{
								{"question": "Proceed with deploy?", "choices": []string{"Yes", "No"}, "multiple": false},
							},
						},
					},
				},
			},
		}

		var (
			answered     atomic.Bool
			getTaskCalls atomic.Int32
		)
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
				w.Header().Set("Content-Type", "text/event-stream")
				if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "ask_user_response" {
					answered.Store(true)
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Question answered and completed."}}}},
						},
					})
					return
				}
				if p.Message.MessageID == msg1 {
					writeSSE(w, kagent.A2AUpdate{Task: pauseTask})
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task2ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Queued turn 2 completed."}}}},
					},
				})

			case "GetTask":
				getTaskCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if answered.Load() {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      "1",
						"result": &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Question answered and completed."}}}},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result":  pauseTask,
				})
			}
		}))
		defer srv.Close()

		var (
			appendAttempts atomic.Int32
			allowCommit    atomic.Bool
		)
		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
			kagent.WithPauseEventAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
				if eventType == "question_request" {
					n := appendAttempts.Add(1)
					if n <= 2 || !allowCommit.Load() {
						return nil, false, errors.New("simulated transient postgres rejection on question_request")
					}
				}
				return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "ask me a question",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "queued follow-up turn",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}

		// Wait until both the streamed handlePause call and at least one followTaskOwned retry failed.
		waitUntil(t, 5*time.Second, "at least 2 transient question_request insert failures", func() bool {
			return appendAttempts.Load() >= 2 && getTaskCalls.Load() >= 1
		})
		// Ensure the user_message notification has arrived and question_request is still absent.
		waitUntil(t, 5*time.Second, "user_message notification received", func() bool {
			return notifyCount.Load() >= 1
		})
		var beforeCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'question_request'`, chat.ID).Scan(&beforeCount); err != nil {
			t.Fatalf("count question_request before recovery: %v", err)
		}
		if beforeCount != 0 {
			t.Fatalf("expected 0 question_request rows before recovery, got %d", beforeCount)
		}

		notifiesBeforeCommit := notifyCount.Load()
		allowCommit.Store(true)

		waitUntil(t, 5*time.Second, "question_request durably committed and notified", func() bool {
			var exists bool
			_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid AND type = 'question_request')`, reqID).Scan(&exists)
			return exists && notifyCount.Load() > notifiesBeforeCommit
		})

		var qCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'question_request'`, chat.ID).Scan(&qCount); err != nil {
			t.Fatalf("count question_request after recovery: %v", err)
		}
		if qCount != 1 {
			t.Fatalf("expected exactly 1 question_request event, got %d", qCount)
		}

		// Member answers the recovered question; Turn 1 must finish and queued Turn 2 must drain.
		if err := rt.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"Yes"}}); err != nil {
			t.Fatalf("AnswerQuestion: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn 1 completed after answering recovered question", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})
		waitUntil(t, 5*time.Second, "queued turn 2 completed after turn 1", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})
	})

	t.Run("streamed_approval_request_retries_until_committed", func(t *testing.T) {
		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE chats SET approval = '{"default":"ask"}'::jsonb WHERE id = $1::uuid`, chat.ID); err != nil {
			t.Fatalf("set ask policy: %v", err)
		}
		notifyCount, stopListen := startThreadNotifyCounter(t, chat.ID)
		defer stopListen()

		const (
			sessionID  = "sess-pause-a-stream-1"
			task1ID    = "task-pause-a-stream-1"
			task2ID    = "task-pause-a-stream-2"
			rawCallID  = "call-stream-1"
			fullCallID = "kagent:" + task1ID + ":" + rawCallID
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()
		approvalEvID := threads.KagentEventID("approval:" + fullCallID)

		pauseTask := &kagent.A2ATask{
			ID:        task1ID,
			ContextID: sessionID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-a-stream-1",
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "tool_approval_request",
							"tools": []map[string]any{
								{"id": rawCallID, "name": "github_create_issue", "args": map[string]any{"title": "Retry approval"}},
							},
						},
					},
				},
			},
		}

		var approvedResumed atomic.Bool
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
				w.Header().Set("Content-Type", "text/event-stream")
				if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
					approvedResumed.Store(true)
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Issue created."}}}},
						},
					})
					return
				}
				if p.Message.MessageID == msg1 {
					writeSSE(w, kagent.A2AUpdate{Task: pauseTask})
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task2ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Queued turn 2 completed."}}}},
					},
				})

			case "GetTask":
				w.Header().Set("Content-Type", "application/json")
				if approvedResumed.Load() {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      "1",
						"result": &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Issue created."}}}},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result":  pauseTask,
				})
			}
		}))
		defer srv.Close()

		var (
			policyFails  atomic.Int32
			hasReqFails  atomic.Int32
			appendFails  atomic.Int32
			allowCommit  atomic.Bool
		)
		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
			kagent.WithApprovalPolicyLookup(func(ctx context.Context, chatID string) (*threads.EffectiveApprovalPolicy, error) {
				if policyFails.Add(1) == 1 {
					return nil, errors.New("simulated transient ApprovalPolicyOf failure")
				}
				return env.store.ApprovalPolicyOf(ctx, chatID)
			}),
			kagent.WithApprovalRequestChecker(func(ctx context.Context, chatID, callID string) (bool, error) {
				if hasReqFails.Add(1) == 1 {
					return false, errors.New("simulated transient HasApprovalRequest failure")
				}
				return env.store.HasApprovalRequest(ctx, chatID, callID)
			}),
			kagent.WithPauseEventAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
				if eventType == "approval_request" {
					if appendFails.Add(1) == 1 || !allowCommit.Load() {
						return nil, false, errors.New("simulated transient approval_request insert failure")
					}
				}
				return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "create an issue",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "queued turn after approval",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}

		waitUntil(t, 5*time.Second, "policy, hasApprovalRequest, and append failures observed", func() bool {
			return policyFails.Load() >= 1 && hasReqFails.Load() >= 1 && appendFails.Load() >= 1
		})
		waitUntil(t, 5*time.Second, "user_message notification received", func() bool {
			return notifyCount.Load() >= 1
		})

		notifiesBeforeCommit := notifyCount.Load()
		allowCommit.Store(true)

		waitUntil(t, 5*time.Second, "approval_request durably committed and notified", func() bool {
			var exists bool
			_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid AND type = 'approval_request')`, approvalEvID).Scan(&exists)
			return exists && notifyCount.Load() > notifiesBeforeCommit
		})

		var aCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_request'`, chat.ID).Scan(&aCount); err != nil {
			t.Fatalf("count approval_request: %v", err)
		}
		if aCount != 1 {
			t.Fatalf("expected exactly 1 approval_request event, got %d", aCount)
		}

		// Approve the recovered request and verify Turn 1 + queued Turn 2 both complete.
		if _, _, err := env.store.SettleApproval(ctx, chat.ID, fullCallID, func(generating bool) threads.ApprovalDecision {
			return threads.ApprovalDecision{CallID: fullCallID, Approved: true}
		}); err != nil {
			t.Fatalf("SettleApproval: %v", err)
		}
		if err := rt.ResolveApproval(ctx, chat.ID, fullCallID); err != nil {
			t.Fatalf("ResolveApproval: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn 1 completed after approving recovered request", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})
		waitUntil(t, 5*time.Second, "queued turn 2 completed after turn 1", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})
	})

	t.Run("follow_task_question_request_retries_until_committed", func(t *testing.T) {
		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		notifyCount, stopListen := startThreadNotifyCounter(t, chat.ID)
		defer stopListen()

		const (
			sessionID  = "sess-pause-q-follow-1"
			task1ID    = "task-pause-q-follow-1"
			task2ID    = "task-pause-q-follow-2"
			questionID = "q-follow-1"
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()
		reqID := threads.KagentEventID("question:" + task1ID + ":" + questionID)

		pauseTask := &kagent.A2ATask{
			ID:        task1ID,
			ContextID: sessionID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-q-follow-1",
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "ask_user_request",
							"id":   questionID,
							"questions": []map[string]any{
								{"question": "Pick region?", "choices": []string{"us", "eu"}, "multiple": false},
							},
						},
					},
				},
			},
		}

		var (
			answered     atomic.Bool
			getTaskCalls atomic.Int32
		)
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
				w.Header().Set("Content-Type", "text/event-stream")
				if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "ask_user_response" {
					answered.Store(true)
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Region selected."}}}},
						},
					})
					return
				}
				if p.Message.MessageID == msg1 {
					// Emit working and drop stream so followTaskOwned observes the INPUT_REQUIRED pause.
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
						},
					})
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task2ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Queued turn 2 done."}}}},
					},
				})

			case "GetTask":
				getTaskCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if answered.Load() {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      "1",
						"result": &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Region selected."}}}},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result":  pauseTask,
				})
			}
		}))
		defer srv.Close()

		var (
			appendAttempts atomic.Int32
			allowCommit    atomic.Bool
		)
		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
			kagent.WithPauseEventAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
				if eventType == "question_request" {
					if appendAttempts.Add(1) <= 2 || !allowCommit.Load() {
						return nil, false, errors.New("simulated transient followTaskOwned question_request failure")
					}
				}
				return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "stream drops before question",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "queued turn after follow question",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}

		waitUntil(t, 5*time.Second, "followTaskOwned hit 2 transient question_request failures", func() bool {
			return appendAttempts.Load() >= 2 && getTaskCalls.Load() >= 2
		})
		waitUntil(t, 5*time.Second, "user_message notification received", func() bool {
			return notifyCount.Load() >= 1
		})

		notifiesBeforeCommit := notifyCount.Load()
		allowCommit.Store(true)

		waitUntil(t, 5*time.Second, "followTaskOwned committed and notified question_request", func() bool {
			var exists bool
			_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid AND type = 'question_request')`, reqID).Scan(&exists)
			return exists && notifyCount.Load() > notifiesBeforeCommit
		})

		if err := rt.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"eu"}}); err != nil {
			t.Fatalf("AnswerQuestion: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn 1 completed", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})
		waitUntil(t, 5*time.Second, "queued turn 2 completed", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})
	})

	t.Run("follow_task_approval_request_and_partial_auto_decision_retries_idempotently", func(t *testing.T) {
		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE chats SET approval = '{"default":"full_access"}'::jsonb WHERE id = $1::uuid`, chat.ID); err != nil {
			t.Fatalf("set full_access policy: %v", err)
		}

		const (
			sessionID  = "sess-pause-a-follow-1"
			task1ID    = "task-pause-a-follow-1"
			task2ID    = "task-pause-a-follow-2"
			rawCallID  = "call-follow-1"
			fullCallID = "kagent:" + task1ID + ":" + rawCallID
		)
		msg1 := crypto.UUIDv7()
		msg2 := crypto.UUIDv7()

		pauseTask := &kagent.A2ATask{
			ID:        task1ID,
			ContextID: sessionID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-a-follow-1",
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "tool_approval_request",
							"tools": []map[string]any{
								{"id": rawCallID, "name": "github_create_issue", "args": map[string]any{"title": "Auto-approve retry"}},
							},
						},
					},
				},
			},
		}

		var autoResumed atomic.Bool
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
				w.Header().Set("Content-Type", "text/event-stream")
				if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "tool_approval_response" {
					autoResumed.Store(true)
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Auto-approved after retry."}}}},
						},
					})
					return
				}
				if p.Message.MessageID == msg1 {
					// Emit working and drop stream so followTaskOwned observes the pause.
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
						},
					})
					return
				}
				writeSSE(w, kagent.A2AUpdate{
					Task: &kagent.A2ATask{
						ID:        task2ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a2", Parts: []kagent.A2APart{{Text: "Turn 2 completed."}}}},
					},
				})

			case "GetTask":
				w.Header().Set("Content-Type", "application/json")
				if autoResumed.Load() {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      "1",
						"result": &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Auto-approved after retry."}}}},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result":  pauseTask,
				})
			}
		}))
		defer srv.Close()

		var (
			decisionLookupFails atomic.Int32
			autoDecisionFails   atomic.Int32
			approvalReqCalls    atomic.Int32
		)
		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
			kagent.WithApprovalDecisionLookup(func(ctx context.Context, chatID, callID string) (*threads.ApprovalDecision, error) {
				if callID == fullCallID && decisionLookupFails.Add(1) == 1 {
					return nil, errors.New("simulated transient LatestApprovalDecision failure")
				}
				return env.store.LatestApprovalDecision(ctx, chatID, callID)
			}),
			kagent.WithPauseEventAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
				if eventType == "approval_request" {
					approvalReqCalls.Add(1)
				}
				if eventType == "approval_decision" && autoDecisionFails.Add(1) == 1 {
					// Simulate partial persistence: approval_request succeeded, auto decision failed once.
					return nil, false, errors.New("simulated transient auto approval_decision failure")
				}
				return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "auto approve via followTaskOwned",
		}); err != nil {
			t.Fatalf("Submit 1: %v", err)
		}
		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg2, Content: "queued turn after auto approval",
		}); err != nil {
			t.Fatalf("Submit 2: %v", err)
		}

		waitUntil(t, 5*time.Second, "turn 1 auto-resumed and completed after partial persistence retry", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})
		waitUntil(t, 5*time.Second, "queued turn 2 drained and completed", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
			return c != nil && c.Status == "completed"
		})

		if decisionLookupFails.Load() < 1 || autoDecisionFails.Load() < 1 || approvalReqCalls.Load() < 2 {
			t.Fatalf("expected retries across decision lookup (%d), auto decision (%d), and idempotent approval_request (%d)",
				decisionLookupFails.Load(), autoDecisionFails.Load(), approvalReqCalls.Load())
		}

		var reqCount, decCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_request'`, chat.ID).Scan(&reqCount); err != nil {
			t.Fatalf("count approval_request: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_decision'`, chat.ID).Scan(&decCount); err != nil {
			t.Fatalf("count approval_decision: %v", err)
		}
		if reqCount != 1 || decCount != 1 {
			t.Fatalf("expected idempotent retry with exactly 1 approval_request and 1 approval_decision, got req=%d dec=%d", reqCount, decCount)
		}
	})

	t.Run("resume_after_hitl_second_pause_retries_until_committed", func(t *testing.T) {
		chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		const (
			sessionID = "sess-pause-resume-2nd-1"
			task1ID   = "task-pause-resume-2nd-1"
			q1ID      = "q-first"
			q2ID      = "q-second"
		)
		msg1 := crypto.UUIDv7()
		req1ID := threads.KagentEventID("question:" + task1ID + ":" + q1ID)
		req2ID := threads.KagentEventID("question:" + task1ID + ":" + q2ID)

		pauseTask1 := &kagent.A2ATask{
			ID:        task1ID,
			ContextID: sessionID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-q1",
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "ask_user_request",
							"id":   q1ID,
							"questions": []map[string]any{
								{"question": "First question?", "choices": []string{"A", "B"}, "multiple": false},
							},
						},
					},
				},
			},
		}
		pauseTask2 := &kagent.A2ATask{
			ID:        task1ID,
			ContextID: sessionID,
			Status: kagent.A2ATaskStatus{
				State: "TASK_STATE_INPUT_REQUIRED",
				Message: &kagent.A2AMessage{
					MessageID:  "pause-q2",
					Role:       "ROLE_AGENT",
					Extensions: []string{kagent.ExtHITL},
					Metadata: map[string]any{
						kagent.ExtHITL: map[string]any{
							"type": "ask_user_request",
							"id":   q2ID,
							"questions": []map[string]any{
								{"question": "Second question?", "choices": []string{"C", "D"}, "multiple": false},
							},
						},
					},
				},
			},
		}

		var stage atomic.Int32 // 0=q1, 1=q2, 2=completed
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
				w.Header().Set("Content-Type", "text/event-stream")
				if hitl := kagent.HITLPayload(&p.Message); hitl != nil && hitl["type"] == "ask_user_response" {
					if hitl["id"] == q1ID {
						stage.Store(1)
						writeSSE(w, kagent.A2AUpdate{Task: pauseTask2})
						return
					}
					stage.Store(2)
					writeSSE(w, kagent.A2AUpdate{
						Task: &kagent.A2ATask{
							ID:        task1ID,
							ContextID: sessionID,
							Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
							Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Both questions answered."}}}},
						},
					})
					return
				}
				writeSSE(w, kagent.A2AUpdate{Task: pauseTask1})

			case "GetTask":
				w.Header().Set("Content-Type", "application/json")
				var taskObj *kagent.A2ATask
				switch stage.Load() {
				case 0:
					taskObj = pauseTask1
				case 1:
					taskObj = pauseTask2
				default:
					taskObj = &kagent.A2ATask{
						ID:        task1ID,
						ContextID: sessionID,
						Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
						Artifacts: []kagent.A2AArtifact{{ArtifactID: "a1", Parts: []kagent.A2APart{{Text: "Both questions answered."}}}},
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "1",
					"result":  taskObj,
				})
			}
		}))
		defer srv.Close()

		var q2Attempts atomic.Int32
		rt := kagent.NewRuntime(
			env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
			kagent.WithPersistRetryBackoff(15*time.Millisecond),
			kagent.WithPauseEventAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
				if eventID == req2ID && q2Attempts.Add(1) <= 2 {
					return nil, false, errors.New("simulated transient failure persisting second pause question_request")
				}
				return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
			}),
		)
		defer rt.Close()

		if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
			MessageID: msg1, Content: "two-step question turn",
		}); err != nil {
			t.Fatalf("Submit: %v", err)
		}

		waitUntil(t, 5*time.Second, "first question_request persisted", func() bool {
			var exists bool
			_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid)`, req1ID).Scan(&exists)
			return exists
		})
		if err := rt.AnswerQuestion(ctx, chat.ID, req1ID, [][]string{{"A"}}); err != nil {
			t.Fatalf("AnswerQuestion 1: %v", err)
		}

		waitUntil(t, 5*time.Second, "second question_request persisted after retries", func() bool {
			var exists bool
			_ = pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid)`, req2ID).Scan(&exists)
			return exists && q2Attempts.Load() >= 3
		})
		if err := rt.AnswerQuestion(ctx, chat.ID, req2ID, [][]string{{"C"}}); err != nil {
			t.Fatalf("AnswerQuestion 2: %v", err)
		}
		waitUntil(t, 5*time.Second, "turn completed after both questions", func() bool {
			c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
			return c != nil && c.Status == "completed"
		})
	})
}

// TestSettleRetriesToolActivityPersistenceBeforeCompleting verifies Finding #81:
// transient AppendEvent failures for tool_call/tool_result events prevent premature
// terminal settlement and are retried by settleWithRetry until tool history is durably
// committed before the final answer and command completion (and next queued turn drain).
func TestSettleRetriesToolActivityPersistenceBeforeCompleting(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const (
		sessionID  = "sess-tool-settle-retry-1"
		reply1Text = "Completed after persisting tool history."
		reply2Text = "Turn 2 drained after tool history settlement."
	)
	msg1 := crypto.UUIDv7()
	msg2 := crypto.UUIDv7()
	task1ID := "task-tool-settle-1"
	task2ID := "task-tool-settle-2"

	turn1Started := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var turn1Once sync.Once
	var toolAttempts atomic.Int32
	var toolResultAttempts atomic.Int32
	toolOutage := atomic.Bool{}
	toolOutage.Store(true)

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
		if req.Method != "SendStreamingMessage" {
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(req.Params, &p)
		w.Header().Set("Content-Type", "text/event-stream")

		if p.Message.MessageID == msg1 {
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
				},
			})
			turn1Once.Do(func() { close(turn1Started) })
			select {
			case <-releaseTurn1:
			case <-r.Context().Done():
				return
			}
			// Emit terminal Task containing both function_call + function_response + final answer.
			writeSSE(w, kagent.A2AUpdate{
				Task: &kagent.A2ATask{
					ID:        task1ID,
					ContextID: sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					History: []kagent.A2AMessage{
						{
							Role: "ROLE_AGENT",
							Parts: []kagent.A2APart{
								{
									Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
									Data: map[string]any{
										"id":   "fc-1",
										"name": "search_docs",
										"args": map[string]any{"q": "billing"},
									},
								},
								{
									Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_response"},
									Data: map[string]any{
										"id":       "fc-1",
										"name":     "search_docs",
										"response": map[string]any{"hits": 3},
									},
								},
							},
						},
					},
					Artifacts: []kagent.A2AArtifact{{
						ArtifactID: "a1",
						Parts:      []kagent.A2APart{{Text: reply1Text}},
					}},
				},
			})
			return
		}

		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        task2ID,
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "a2",
					Parts:      []kagent.A2APart{{Text: reply2Text}},
				}},
			},
		})
	}))
	defer srv.Close()

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithSettlementRetryBackoff(25*time.Millisecond),
		kagent.WithToolActivityEventAppender(func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
			toolAttempts.Add(1)
			if eventType == "tool_result" {
				toolResultAttempts.Add(1)
			}
			if toolOutage.Load() {
				return nil, false, errors.New("simulated transient DB outage persisting tool history")
			}
			return env.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
		}),
	)
	defer rt.Close()

	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg1, Content: "turn 1 with tool call and result",
	}); err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	select {
	case <-turn1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2, Content: "queued turn 2",
	}); err != nil {
		t.Fatalf("Submit 2: %v", err)
	}

	close(releaseTurn1)

	// Wait until more than settle's 3 bounded attempts have failed during the simulated outage,
	// confirming settlement stays pending (neither final answer nor command completion committed).
	waitUntil(t, 5*time.Second, "tool activity attempts exceed initial settle retries", func() bool {
		return toolResultAttempts.Load() >= 5
	})
	cmd1, err := env.store.GetTurnCommand(ctx, msg1, chat.ID)
	if err != nil {
		t.Fatalf("GetTurnCommand 1: %v", err)
	}
	if cmd1 == nil || cmd1.Status != "running" {
		t.Fatalf("expected msg1 to remain running while tool history fails to persist, got %+v", cmd1)
	}
	var prematureAnswer bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM thread_events WHERE id = $1::uuid)`,
		threads.KagentEventID("result:"+msg1),
	).Scan(&prematureAnswer); err != nil {
		t.Fatalf("check premature answer: %v", err)
	}
	if prematureAnswer {
		t.Fatal("final assistant answer must not commit while tool history persistence is failing")
	}

	// End simulated outage: background settlement retry must commit tool_call, tool_result,
	// final answer, complete msg1, and drain queued msg2.
	toolOutage.Store(false)

	waitUntil(t, 5*time.Second, "turn 1 completed after tool history recovery", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg1, chat.ID)
		return c != nil && c.Status == "completed"
	})
	waitUntil(t, 5*time.Second, "queued turn 2 completed after recovery", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, msg2, chat.ID)
		return c != nil && c.Status == "completed"
	})

	toolCallID := threads.KagentEventID("tool:" + msg1 + ":fc-1")
	toolCallEventID := threads.KagentEventID("tool_call:" + toolCallID)
	toolResultEventID := threads.KagentEventID("tool_result:" + toolCallID)
	resultEventID := threads.KagentEventID("result:" + msg1)

	for name, id := range map[string]string{
		"tool_call":   toolCallEventID,
		"tool_result": toolResultEventID,
		"result":      resultEventID,
	} {
		var count int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE id = $1::uuid`, id).Scan(&count); err != nil {
			t.Fatalf("count %s event: %v", name, err)
		}
		if count != 1 {
			t.Fatalf("expected exactly 1 %s event (%s), got %d", name, id, count)
		}
	}
}

// TestCompactThreadPersistsConfirmedCompactionWithRetryAndNoResend verifies Finding #82:
// when DB persistence fails after the Harness confirms compaction, Compact does not return
// compacted:true or cache premature success; subsequent Compact calls do not resend the
// compaction command; and background retry commits the compaction event + occupancy clear
// once PostgreSQL recovers.
func TestCompactThreadPersistsConfirmedCompactionWithRetryAndNoResend(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	pool := env.store.Pool()

	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	const (
		sessionID     = "sess-compact-retry-1"
		compactTaskID = "task-compact-retry-1"
	)
	if _, err := pool.Exec(ctx,
		`UPDATE chats
		 SET kagent_agent = 'kagent/default',
		     kagent_session_id = $2,
		     context_occupied_tokens = 95000,
		     context_limit_tokens = 100000,
		     context_session_id = $2,
		     context_updated_at = now()
		 WHERE id = $1::uuid`,
		chat.ID, sessionID,
	); err != nil {
		t.Fatalf("seed chat session + occupancy: %v", err)
	}

	var harnessCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method != "SendStreamingMessage" {
			return
		}
		harnessCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        compactTaskID,
				ContextID: sessionID,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Metadata: map[string]any{
					kagent.ExtManualCompaction: map[string]any{
						"compacted":     true,
						"before_tokens": 95000,
						"after_tokens":  12000,
						"summary":       "Compacted earlier history cleanly.",
					},
					kagent.ExtContextOccupancy: map[string]any{
						"occupied_tokens": 12000,
						"context_limit":   100000,
						"session_id":      sessionID,
						"model":           "gpt-5",
					},
				},
			},
		})
	}))
	defer srv.Close()

	var persistAttempts atomic.Int32
	var outage atomic.Bool
	outage.Store(true)

	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithK8sManager(&fakeK8s{compactionByAgent: map[string]string{"kagent/default": "/compact"}}),
		kagent.WithPersistRetryBackoff(10*time.Millisecond),
		kagent.WithSettlementRetryBackoff(20*time.Millisecond),
		kagent.WithCompactionPersister(func(ctx context.Context, chatID, evID string, ev map[string]any, occ *kagent.ContextOccupancyReport) error {
			persistAttempts.Add(1)
			if outage.Load() {
				return errors.New("simulated transient DB outage persisting compaction")
			}
			if _, _, err := env.store.AppendEvent(ctx, chatID, evID, "compaction", ev); err != nil {
				return err
			}
			if err := env.store.ClearContextOccupancy(ctx, chatID); err != nil {
				return err
			}
			if occ != nil {
				if _, err := env.store.UpdateContextOccupancy(ctx, chatID, occ.SessionID, occ.OccupiedTokens, occ.ContextLimit, occ.Model); err != nil {
					return err
				}
			}
			return nil
		}),
	)
	defer rt.Close()

	// 1. Initial Compact during DB outage must fail (not acknowledge compacted:true) and must not cache success.
	res, err := rt.Compact(ctx, env.orgID, env.userID, chat.ID)
	if err == nil || res != nil {
		t.Fatalf("expected Compact to fail during DB outage, got res=%+v err=%v", res, err)
	}
	if _, statusErr := rt.CompactionStatus(ctx, chat.ID, compactTaskID); statusErr == nil {
		t.Fatal("CompactionStatus must not cache unpersisted compaction")
	}

	// 2. Retrying Compact while outage persists must NOT resend the compaction command to the Harness.
	if res2, err2 := rt.Compact(ctx, env.orgID, env.userID, chat.ID); err2 == nil || res2 != nil {
		t.Fatalf("expected second Compact during outage to still fail, got res=%+v err=%v", res2, err2)
	}
	if got := harnessCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 Harness compaction call (no resend while pending), got %d", got)
	}

	// 3. End DB outage: background retry must commit the compaction event, update occupancy, and cache status.
	outage.Store(false)

	evID := threads.KagentEventID("compaction:" + chat.ID + ":" + compactTaskID)
	waitUntil(t, 5*time.Second, "compaction event and status persisted by background retry", func() bool {
		st, err := rt.CompactionStatus(ctx, chat.ID, compactTaskID)
		return err == nil && st != nil && st.Compacted
	})

	var evCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE id = $1::uuid AND type = 'compaction'`, evID).Scan(&evCount); err != nil {
		t.Fatalf("count compaction event: %v", err)
	}
	if evCount != 1 {
		t.Fatalf("expected exactly 1 compaction event, got %d", evCount)
	}
	var occupied int
	if err := pool.QueryRow(ctx, `SELECT COALESCE(context_occupied_tokens, -1) FROM chats WHERE id = $1::uuid`, chat.ID).Scan(&occupied); err != nil {
		t.Fatalf("read updated occupancy: %v", err)
	}
	if occupied != 12000 {
		t.Fatalf("expected post-compaction occupancy 12000, got %d", occupied)
	}
	if got := harnessCalls.Load(); got != 1 {
		t.Fatalf("expected still only 1 Harness compaction call after recovery, got %d", got)
	}
}

type thinkingFakeK8s struct {
	fakeK8s
	harnesses map[string]*kagent.K8sHarnessCRD
}

func (f *thinkingFakeK8s) GetAgent(_ context.Context, ns, name string) (*kagent.K8sAgentCRD, error) {
	ag := &kagent.K8sAgentCRD{
		Metadata: kagent.K8sObjectMeta{Name: name, Namespace: ns},
	}
	ag.Spec.HarnessRef = &struct {
		Name string `json:"name"`
	}{Name: name + "-harness"}
	return ag, nil
}

func (f *thinkingFakeK8s) GetHarness(_ context.Context, _, name string) (*kagent.K8sHarnessCRD, error) {
	return f.harnesses[name], nil
}

// TestThinkingExtensionGatingAndStreamingDeltas verifies that:
// 1. Harnesses labeled guild.dev/thinking="true" stream ExtThinking parts as
//    thinking_delta live frames and persist reasoning blocks without leaking
//    into visible AnswerText.
// 2. Harnesses labeled guild.dev/thinking="false" (or unlabeled) suppress
//    thinking deltas and durable reasoning blocks while keeping AnswerText intact.
func TestThinkingExtensionGatingAndStreamingDeltas(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()

	var sawExtHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.Contains(r.Header.Get("A2A-Extensions"), kagent.ExtThinking) {
			sawExtHeader.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		taskID := "task-think-" + crypto.UUIDv7()
		sessID := "sess-think-" + crypto.UUIDv7()
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{ID: taskID, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"}},
		})
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID, Append: false,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-think",
					Parts: []kagent.A2APart{{
						Text:     "Step one. ",
						Metadata: map[string]any{kagent.ExtThinking: map[string]any{"kind": "thinking"}},
					}},
				},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID, Append: true,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-think",
					Parts: []kagent.A2APart{{
						Text:     "Step two.",
						Metadata: map[string]any{kagent.ExtThinking: map[string]any{"kind": "thinking"}},
					}},
				},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID, Append: true, LastChunk: true,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-think",
					Parts:      []kagent.A2APart{{Text: "Final answer."}},
				},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID: taskID, ContextID: sessID, Final: true,
				Status: kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			},
		})
	}))
	defer srv.Close()

	fk8s := &thinkingFakeK8s{
		harnesses: map[string]*kagent.K8sHarnessCRD{
			"enabled-agent-harness": {
				Metadata: kagent.K8sObjectMeta{
					Name:   "enabled-agent-harness",
					Labels: map[string]string{kagent.LabelThinking: "true"},
				},
			},
			"disabled-agent-harness": {
				Metadata: kagent.K8sObjectMeta{
					Name:   "disabled-agent-harness",
					Labels: map[string]string{kagent.LabelThinking: "false"},
				},
			},
		},
	}

	sink := &recordingStreamSink{}
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithK8sManager(fk8s),
		kagent.WithStreamSink(sink),
	)
	defer rt.Close()

	// 1. Enabled Harness: thinking deltas stream and reasoning block persists.
	chatOn, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat on: %v", err)
	}
	mOn := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatOn.ID, threads.SubmitTurnRequest{
		MessageID: mOn, Content: "think please", KagentAgent: "kagent/enabled-agent",
	}); err != nil {
		t.Fatalf("Submit enabled: %v", err)
	}
	waitUntil(t, 5*time.Second, "enabled settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mOn, chatOn.ID)
		return c != nil && c.Status == "completed"
	})
	if !sawExtHeader.Load() {
		t.Fatal("expected A2A-Extensions header to include ExtThinking")
	}
	var thinkDeltas []string
	var textDeltas []string
	for _, ev := range sink.snapshot() {
		if ev.chatID != chatOn.ID {
			continue
		}
		if ev.kind == "thinking_delta" {
			thinkDeltas = append(thinkDeltas, ev.content)
		}
		if ev.kind == "delta" {
			textDeltas = append(textDeltas, ev.content)
		}
	}
	if strings.Join(thinkDeltas, "") != "Step one. Step two." || len(thinkDeltas) != 2 {
		t.Fatalf("expected 2 streamed thinking_deltas totaling 'Step one. Step two.', got %#v", thinkDeltas)
	}
	if strings.Join(textDeltas, "") != "Final answer." {
		t.Fatalf("expected only visible answer in text deltas, got %#v", textDeltas)
	}
	eventsOn, _ := env.store.ListEvents(ctx, env.orgID, chatOn.ID)
	var foundReasoning, foundFinal bool
	for _, ev := range eventsOn {
		if ev.ID == threads.KagentEventID("result:"+mOn) {
			var decoded struct {
				Blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"blocks"`
			}
			_ = json.Unmarshal(ev.Event, &decoded)
			for _, b := range decoded.Blocks {
				if b.Type == "reasoning" && b.Text == "Step one. Step two." {
					foundReasoning = true
				}
				if b.Type == "text" && b.Text == "Final answer." {
					foundFinal = true
				}
			}
		}
	}
	if !foundReasoning || !foundFinal {
		t.Fatalf("expected durable reasoning + answer blocks on enabled harness, got events=%+v", eventsOn)
	}

	// 2. Disabled Harness (guild.dev/thinking="false"): no thinking_delta and no reasoning block, answer intact.
	chatOff, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat off: %v", err)
	}
	mOff := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chatOff.ID, threads.SubmitTurnRequest{
		MessageID: mOff, Content: "no think", KagentAgent: "kagent/disabled-agent",
	}); err != nil {
		t.Fatalf("Submit disabled: %v", err)
	}
	waitUntil(t, 5*time.Second, "disabled settled", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, mOff, chatOff.ID)
		return c != nil && c.Status == "completed"
	})
	for _, ev := range sink.snapshot() {
		if ev.chatID == chatOff.ID && ev.kind == "thinking_delta" {
			t.Fatalf("did not expect thinking_delta for disabled harness, got %+v", ev)
		}
	}
	eventsOff, _ := env.store.ListEvents(ctx, env.orgID, chatOff.ID)
	for _, ev := range eventsOff {
		if ev.ID == threads.KagentEventID("result:"+mOff) {
			var decoded struct {
				Blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"blocks"`
			}
			_ = json.Unmarshal(ev.Event, &decoded)
			hasAnswer := false
			for _, b := range decoded.Blocks {
				if b.Type == "reasoning" || strings.Contains(b.Text, "Step one.") {
					t.Fatalf("expected thinking suppressed on disabled harness, got %s", string(ev.Event))
				}
				if b.Type == "text" && b.Text == "Final answer." {
					hasAnswer = true
				}
			}
			if !hasAnswer {
				t.Fatalf("expected answer preserved on disabled harness, got %s", string(ev.Event))
			}
		}
	}
}

// TestPreToolCommentaryPersistsSeparatelyFromFinalAnswerAndPhases verifies:
// 1. Runtime phases transition starting -> recalling_memory -> working -> cleared.
// 2. Pre-tool thinking + commentary text persists as its own durable assistant_message
//    event BEFORE tool_call/tool_result (same turn), and the terminal result event
//    contains ONLY the final post-tool answer (so the client folds intermediate text).
func TestPreToolCommentaryPersistsSeparatelyFromFinalAnswerAndPhases(t *testing.T) {
	env := setupKagentEnv(t)
	ctx := context.Background()
	chat, err := env.store.CreateChat(ctx, env.orgID, env.userID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		taskID := "task-steps-1"
		sessID := "sess-steps-1"
		writeSSE(w, kagent.A2AUpdate{
			Task: &kagent.A2ATask{ID: taskID, ContextID: sessID, Status: kagent.A2ATaskStatus{State: "TASK_STATE_SUBMITTED"}},
		})
		writeSSE(w, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID: taskID, ContextID: sessID,
				Status:   kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
				Metadata: map[string]any{kagent.MetadataTurnPhase: kagent.PhaseRecallingMemory},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID: taskID, ContextID: sessID,
				Status: kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})
		// Step 1: thinking + commentary text before tool call.
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-step-1",
					Parts: []kagent.A2APart{
						{Text: "Need to inspect config.", Metadata: map[string]any{kagent.ExtThinking: true}},
						{Text: "Let me check the config file."},
					},
				},
			},
		})
		// Step 1 tool call + result.
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-tool-1",
					Parts: []kagent.A2APart{{
						Data:     map[string]any{"id": "c-1", "name": "project_read", "args": map[string]any{"path": "app.yaml"}},
						Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_call"},
					}},
				},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-res-1",
					Parts: []kagent.A2APart{{
						Data:     map[string]any{"id": "c-1", "name": "project_read", "response": "port: 8080"},
						Metadata: map[string]any{"kagent.dev/a2a/part-type": "function_response"},
					}},
				},
			},
		})
		// Step 2: post-tool thinking + final answer.
		writeSSE(w, kagent.A2AUpdate{
			ArtifactUpdate: &kagent.A2AArtifactUpdate{
				TaskID: taskID, ContextID: sessID, LastChunk: true,
				Artifact: kagent.A2AArtifact{
					ArtifactID: "art-final",
					Parts: []kagent.A2APart{
						{Text: "Port is 8080.", Metadata: map[string]any{kagent.ExtThinking: true}},
						{Text: "The server listens on port 8080."},
					},
				},
			},
		})
		writeSSE(w, kagent.A2AUpdate{
			StatusUpdate: &kagent.A2AStatusUpdate{
				TaskID: taskID, ContextID: sessID, Final: true,
				Status: kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			},
		})
	}))
	defer srv.Close()

	sink := &recordingStreamSink{}
	rt := kagent.NewRuntime(
		env.cfg, env.store, env.objs, kagent.NewClient(srv.URL, srv.Client()),
		kagent.WithStreamSink(sink),
	)
	defer rt.Close()

	m1 := crypto.UUIDv7()
	if _, err := rt.Submit(ctx, env.orgID, env.userID, chat.ID, threads.SubmitTurnRequest{
		MessageID: m1, Content: "what port?",
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitUntil(t, 5*time.Second, "steps turn completed", func() bool {
		c, _ := env.store.GetTurnCommand(ctx, m1, chat.ID)
		return c != nil && c.Status == "completed"
	})

	// 1. Verify phase sequence: starting -> recalling_memory -> working, and cleared after completion.
	var phases []string
	for _, ev := range sink.snapshot() {
		if ev.kind == "phase" {
			phases = append(phases, ev.content)
		}
	}
	wantPhases := []string{kagent.PhaseStarting, kagent.PhaseRecallingMemory, kagent.PhaseWorking}
	if strings.Join(phases, ",") != strings.Join(wantPhases, ",") {
		t.Fatalf("phases = %v, want %v", phases, wantPhases)
	}
	if buf := rt.LiveBuffers(chat.ID); buf.Phase != "" || buf.Text != "" || buf.Thinking != "" {
		t.Fatalf("expected live buffers cleared after completion, got %+v", buf)
	}

	// 2. Verify durable event order & separation:
	//    user_message < step(art-step-1 commentary+thinking) < tool_call < tool_result < result(final answer ONLY)
	events, err := env.store.ListEvents(ctx, env.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	wantStepID := threads.KagentEventID("step:" + m1 + ":art-step-1")
	wantCallID := threads.KagentEventID("tool_call:" + threads.KagentEventID("tool:"+m1+":c-1"))
	wantResID := threads.KagentEventID("tool_result:" + threads.KagentEventID("tool:"+m1+":c-1"))
	wantFinalID := threads.KagentEventID("result:" + m1)

	seqByID := make(map[string]int64)
	rawByID := make(map[string]string)
	for _, ev := range events {
		seqByID[ev.ID] = ev.Seq
		rawByID[ev.ID] = string(ev.Event)
	}
	for _, id := range []string{m1, wantStepID, wantCallID, wantResID, wantFinalID} {
		if seqByID[id] == 0 {
			t.Fatalf("missing expected durable event %s in %+v", id, events)
		}
	}
	if !(seqByID[m1] < seqByID[wantStepID] && seqByID[wantStepID] < seqByID[wantCallID] &&
		seqByID[wantCallID] < seqByID[wantResID] && seqByID[wantResID] < seqByID[wantFinalID]) {
		t.Fatalf("unexpected durable event order: user=%d step=%d call=%d result=%d final=%d",
			seqByID[m1], seqByID[wantStepID], seqByID[wantCallID], seqByID[wantResID], seqByID[wantFinalID])
	}
	if !strings.Contains(rawByID[wantStepID], "Let me check the config file.") ||
		!strings.Contains(rawByID[wantStepID], "Need to inspect config.") {
		t.Fatalf("unexpected pre-tool step event: %s", rawByID[wantStepID])
	}
	if !strings.Contains(rawByID[wantFinalID], "The server listens on port 8080.") ||
		strings.Contains(rawByID[wantFinalID], "Let me check the config file.") {
		t.Fatalf("terminal event must contain only final post-tool answer, got: %s", rawByID[wantFinalID])
	}
}
