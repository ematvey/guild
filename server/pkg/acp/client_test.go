package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestHelperFakeACPAgent is invoked as a subprocess by unit tests when
// GO_WANT_FAKE_ACP_AGENT=1 is set in the environment.
func TestHelperFakeACPAgent(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_ACP_AGENT") != "1" {
		return
	}
	runFakeACPAgent()
	os.Exit(0)
}

func fakeCommandFactory(t *testing.T) CommandFactory {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return func(harness string) (CommandSpec, error) {
		return CommandSpec{
			Binary: exe,
			Args:   []string{"-test.run=^TestHelperFakeACPAgent$"},
			Env:    []string{"GO_WANT_FAKE_ACP_AGENT=1", "FAKE_HARNESS=" + harness},
		}, nil
	}
}

func runFakeACPAgent() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)
	var writeMu sync.Mutex
	send := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(v)
	}

	var (
		mu             sync.Mutex
		sessionID      = "acp-sess-real-001"
		currentModel   = "default-model"
		currentMode    = "code"
		currentThought = "medium"
		loaded         = false
		cancelCh       chan struct{}
		permWaiters    = map[string]chan rpcMessage{}
	)

	buildConfigOptions := func() []ConfigOption {
		return []ConfigOption{
			{ID: "model", Category: "model", CurrentValue: currentModel, Options: []ConfigOptionValue{{Value: "default-model"}, {Value: "claude-sonnet-4-6"}}},
			{ID: "mode", Category: "mode", CurrentValue: currentMode, Options: []ConfigOptionValue{{Value: "code"}, {Value: "plan"}}},
			{ID: "thought_level", Category: "thought_level", CurrentValue: currentThought, Options: []ConfigOptionValue{{Value: "low"}, {Value: "medium"}, {Value: "high"}}},
		}
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		// Handle response to our server->client session/request_permission call.
		if msg.Method == "" && msg.ID != nil {
			idKey := strings.Trim(strings.TrimSpace(string(*msg.ID)), `"`)
			mu.Lock()
			ch := permWaiters[idKey]
			delete(permWaiters, idKey)
			mu.Unlock()
			if ch != nil {
				ch <- msg
			}
			continue
		}

		switch msg.Method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "fake-acp", "version": "1.0"},
					"agentCapabilities": map[string]any{
						"loadSession": true,
					},
				},
			})

		case "session/new":
			mu.Lock()
			opts := buildConfigOptions()
			sid := sessionID
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId":     sid,
					"configOptions": opts,
				},
			})

		case "session/load":
			var p SessionLoadParams
			_ = json.Unmarshal(msg.Params, &p)
			mu.Lock()
			sessionID = p.SessionID
			loaded = true
			opts := buildConfigOptions()
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId":     p.SessionID,
					"configOptions": opts,
				},
			})

		case "session/options":
			mu.Lock()
			opts := buildConfigOptions()
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"configOptions": opts,
				},
			})

		case "session/set_config_option":
			var p SetConfigOptionParams
			_ = json.Unmarshal(msg.Params, &p)
			mu.Lock()
			switch p.ConfigID {
			case "model":
				currentModel = p.Value
			case "mode":
				currentMode = p.Value
			case "thought_level":
				currentThought = p.Value
			}
			opts := buildConfigOptions()
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"configOptions": opts,
				},
			})

		case "session/cancel":
			mu.Lock()
			if cancelCh != nil {
				select {
				case <-cancelCh:
				default:
					close(cancelCh)
				}
			}
			mu.Unlock()

		case "session/prompt":
			var p PromptParams
			_ = json.Unmarshal(msg.Params, &p)
			text := ""
			if len(p.Prompt) > 0 {
				text = p.Prompt[0].Text
			}
			reqID := msg.ID
			ch := make(chan struct{})
			mu.Lock()
			cancelCh = ch
			mu.Unlock()

			go func(promptText string, id *json.RawMessage, stop <-chan struct{}) {
				mu.Lock()
				sid := sessionID
				mdl := currentModel
				md := currentMode
				th := currentThought
				wasLoaded := loaded
				mu.Unlock()

				emitUpdate := func(update map[string]any) {
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    update,
						},
					})
				}

				switch {
				case strings.Contains(promptText, "DO_SLOW"):
					emitUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "starting..."}})
					select {
					case <-stop:
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "cancelled"},
						})
						return
					case <-time.After(5 * time.Second):
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      id,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
						return
					}

				case strings.Contains(promptText, "NEED_PERM"), strings.Contains(promptText, "NEED_SUBAGENT_PERM"):
					callID := "tc-perm-1"
					toolTitle := "shell_exec"
					toolKind := "execute"
					toolInput := map[string]any{"command": "rm -rf /tmp/demo"}
					if strings.Contains(promptText, "NEED_SUBAGENT_PERM") {
						toolTitle = "invoke_subagent"
						toolKind = "other"
						toolInput = map[string]any{"role": "coder"}
					}
					emitUpdate(map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    callID,
						"title":         toolTitle,
						"kind":          toolKind,
						"status":        "pending",
						"rawInput":      toolInput,
					})
					permReqID := "perm-99"
					waitCh := make(chan rpcMessage, 1)
					mu.Lock()
					permWaiters[permReqID] = waitCh
					mu.Unlock()

					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      permReqID,
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sid,
							"toolCall": map[string]any{
								"toolCallId": callID,
								"title":      toolTitle,
								"kind":       toolKind,
								"rawInput":   toolInput,
							},
							"options": []map[string]any{
								{"optionId": "allow_once_id", "name": "Allow once", "kind": "allow_once"},
								{"optionId": "reject_once_id", "name": "Reject", "kind": "reject_once"},
							},
						},
					})

					var resp rpcMessage
					select {
					case resp = <-waitCh:
					case <-stop:
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "cancelled"}})
						return
					}
					var outcome struct {
						Outcome struct {
							Outcome  string `json:"outcome"`
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					}
					_ = json.Unmarshal(resp.Result, &outcome)
					if outcome.Outcome.OptionID == "allow_once_id" {
						emitUpdate(map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    callID,
							"status":        "completed",
							"rawOutput":     "command executed",
						})
						emitUpdate(map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "approved-and-ran"},
						})
					} else {
						emitUpdate(map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    callID,
							"status":        "failed",
							"rawOutput":     "permission denied by user",
						})
						emitUpdate(map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "permission-denied"},
						})
					}
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
					return

				default:
					emitUpdate(map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": "thinking about " + promptText},
					})
					emitUpdate(map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-1",
						"title":         "read_file",
						"kind":          "read",
						"status":        "in_progress",
						"rawInput":      map[string]any{"path": "README.md"},
					})
					emitUpdate(map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "tc-1",
						"status":        "completed",
						"rawOutput":     "hello readme",
					})
					emitUpdate(map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": fmt.Sprintf("reply(%s|model=%s|mode=%s|thought=%s|loaded=%v)", promptText, mdl, md, th, wasLoaded)},
					})
					emitUpdate(map[string]any{
						"sessionUpdate":    "usage_update",
						"inputTokens":      120,
						"outputTokens":     45,
						"cachedReadTokens": 30,
						"costUsd":          0.002,
					})
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
				}
			}(text, reqID, ch)
		}
	}
}

func TestACPStreamingToolsUsageAndOptions(t *testing.T) {
	mgr := NewSessionManager(fakeCommandFactory(t))
	defer mgr.CloseAll()

	var events []Event
	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:       "chat-1",
		Harness:      "claude",
		Model:        "claude-sonnet-4-6",
		Mode:         "plan",
		ThoughtLevel: "high",
		Prompt:       "hello",
	}, func(ev Event) {
		events = append(events, ev)
	}, nil)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.SessionID != "acp-sess-real-001" {
		t.Fatalf("expected real ACP session id, got %q", res.SessionID)
	}
	if !strings.Contains(res.Text, "model=claude-sonnet-4-6|mode=plan|thought=high|loaded=false") {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if res.Thinking != "thinking about hello" {
		t.Fatalf("unexpected thinking: %q", res.Thinking)
	}
	if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 45 || res.Usage.CachedReadTokens != 30 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}

	var sawThought, sawDelta, sawToolStart, sawToolDone, sawUsage bool
	for _, ev := range events {
		switch ev.Kind {
		case EventThinkingDelta:
			sawThought = true
		case EventDelta:
			sawDelta = true
		case EventToolCall:
			sawToolStart = ev.ToolCallID == "tc-1"
		case EventToolCallUpdate:
			sawToolDone = ev.ToolCallID == "tc-1" && ev.Status == "completed" && ev.Content == "hello readme"
		case EventUsage:
			sawUsage = true
		}
	}
	if !sawThought || !sawDelta || !sawToolStart || !sawToolDone || !sawUsage {
		t.Fatalf("missing streamed events: thought=%v delta=%v toolStart=%v toolDone=%v usage=%v",
			sawThought, sawDelta, sawToolStart, sawToolDone, sawUsage)
	}
}

func TestACPResumeKeepsSessionIDAndModel(t *testing.T) {
	mgr := NewSessionManager(fakeCommandFactory(t))
	defer mgr.CloseAll()

	// Simulate fresh manager resuming a persisted session ID with a specific model.
	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:          "chat-resume",
		Harness:         "codex",
		ResumeSessionID: "acp-persisted-xyz",
		Model:           "claude-sonnet-4-6",
		Prompt:          "continue",
	}, nil, nil)
	if err != nil {
		t.Fatalf("resume Run failed: %v", err)
	}
	if res.SessionID != "acp-persisted-xyz" {
		t.Fatalf("expected resumed session id acp-persisted-xyz, got %q", res.SessionID)
	}
	if !strings.Contains(res.Text, "model=claude-sonnet-4-6") || !strings.Contains(res.Text, "loaded=true") {
		t.Fatalf("expected model preserved on resume and session/load used, got %q", res.Text)
	}
}

func TestACPPermissionDenyAndApprove(t *testing.T) {
	mgr := NewSessionManager(fakeCommandFactory(t))
	defer mgr.CloseAll()

	// 1. Nil permission handler MUST deny (never auto-approve).
	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-perm-nil",
		Harness: "claude",
		Prompt:  "NEED_PERM",
	}, nil, nil)
	if err != nil {
		t.Fatalf("nil handler run failed: %v", err)
	}
	if res.Text != "permission-denied" {
		t.Fatalf("expected nil handler to deny permission, got %q", res.Text)
	}

	// 2. Explicit denial from handler.
	var seenReq PermissionRequest
	res, err = mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-perm-deny",
		Harness: "claude",
		Prompt:  "NEED_PERM",
	}, nil, func(_ context.Context, req PermissionRequest) (PermissionDecision, error) {
		seenReq = req
		return PermissionDecision{Approved: false, Reason: "blocked"}, nil
	})
	if err != nil {
		t.Fatalf("deny run failed: %v", err)
	}
	if seenReq.ToolCall.ToolCallID != "tc-perm-1" {
		t.Fatalf("expected exact toolCallId tc-perm-1, got %q", seenReq.ToolCall.ToolCallID)
	}
	if res.Text != "permission-denied" {
		t.Fatalf("expected permission-denied, got %q", res.Text)
	}

	// 3. Explicit approval from handler.
	res, err = mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-perm-allow",
		Harness: "claude",
		Prompt:  "NEED_PERM",
	}, nil, func(_ context.Context, req PermissionRequest) (PermissionDecision, error) {
		return PermissionDecision{Approved: true}, nil
	})
	if err != nil {
		t.Fatalf("allow run failed: %v", err)
	}
	if res.Text != "approved-and-ran" {
		t.Fatalf("expected approved-and-ran, got %q", res.Text)
	}
}

func TestACPCancelAndSteer(t *testing.T) {
	mgr := NewSessionManager(fakeCommandFactory(t))
	defer mgr.CloseAll()

	// 1. Cancel mid-flight.
	started := make(chan struct{}, 1)
	go func() {
		<-started
		_ = mgr.Cancel("chat-cancel")
	}()
	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-cancel",
		Harness: "agy",
		Prompt:  "DO_SLOW",
	}, func(ev Event) {
		if ev.Kind == EventDelta {
			select {
			case started <- struct{}{}:
			default:
			}
		}
	}, nil)
	if err != nil {
		t.Fatalf("cancel run returned unexpected err: %v", err)
	}
	if !res.Interrupted || res.StopReason != "cancelled" {
		t.Fatalf("expected cancelled/interrupted, got %+v", res)
	}

	// 2. Steer mid-flight: cancels slow prompt and immediately runs steer prompt on same live session.
	steerStarted := make(chan struct{}, 1)
	go func() {
		<-steerStarted
		_ = mgr.Steer("chat-steer", "STEERED_PROMPT")
	}()
	res, err = mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-steer",
		Harness: "agy",
		Prompt:  "DO_SLOW",
	}, func(ev Event) {
		if ev.Kind == EventDelta && strings.Contains(ev.Text, "starting...") {
			select {
			case steerStarted <- struct{}{}:
			default:
			}
		}
	}, nil)
	if err != nil {
		t.Fatalf("steer run failed: %v", err)
	}
	if !strings.Contains(res.Text, "reply(STEERED_PROMPT|") {
		t.Fatalf("expected steered reply in output, got %q", res.Text)
	}
}
