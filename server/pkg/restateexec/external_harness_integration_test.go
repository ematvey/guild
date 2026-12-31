package restateexec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/require"

	"guild.dev/server/pkg/acp"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/threads"
)

// TestHelperExternalHarnessFakeACPAgent runs a real JSON-RPC 2.0 ACP agent over
// stdio when GO_WANT_EXTERNAL_HARNESS_FAKE_ACP=1 is set.
func TestHelperExternalHarnessFakeACPAgent(t *testing.T) {
	if os.Getenv("GO_WANT_EXTERNAL_HARNESS_FAKE_ACP") != "1" {
		return
	}
	runExternalHarnessFakeACP()
	os.Exit(0)
}

func runExternalHarnessFakeACP() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)
	var writeMu sync.Mutex
	send := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(v)
	}

	type rpcMsg struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      *json.RawMessage `json:"id,omitempty"`
		Method  string           `json:"method,omitempty"`
		Params  json.RawMessage  `json:"params,omitempty"`
		Result  json.RawMessage  `json:"result,omitempty"`
	}

	var (
		mu             sync.Mutex
		sessionID      = "acp-real-sess-777"
		currentModel   = "default-model"
		currentMode    = "code"
		currentThought = "medium"
		loaded         = false
		cancelCh       chan struct{}
		permWaiters    = map[string]chan rpcMsg{}
	)

	buildOptions := func() []acp.ConfigOption {
		return []acp.ConfigOption{
			{ID: "model", Category: "model", CurrentValue: currentModel, Options: []acp.ConfigOptionValue{{Value: "default-model"}, {Value: "claude-sonnet-4-6"}}},
			{ID: "mode", Category: "mode", CurrentValue: currentMode, Options: []acp.ConfigOptionValue{{Value: "code"}, {Value: "plan"}}},
			{ID: "thought_level", Category: "thought_level", CurrentValue: currentThought, Options: []acp.ConfigOptionValue{{Value: "low"}, {Value: "medium"}, {Value: "high"}}},
		}
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcMsg
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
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
					"agentInfo":       map[string]any{"name": "fake-acp-integration", "version": "1.0"},
					"agentCapabilities": map[string]any{
						"loadSession": true,
					},
				},
			})

		case "session/new":
			mu.Lock()
			sid := sessionID
			opts := buildOptions()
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
			var p acp.SessionLoadParams
			_ = json.Unmarshal(msg.Params, &p)
			mu.Lock()
			sessionID = p.SessionID
			loaded = true
			opts := buildOptions()
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId":     p.SessionID,
					"configOptions": opts,
				},
			})

		case "session/set_config_option":
			var p acp.SetConfigOptionParams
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
			opts := buildOptions()
			mu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{"configOptions": opts},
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
			var p acp.PromptParams
			_ = json.Unmarshal(msg.Params, &p)
			promptText := ""
			if len(p.Prompt) > 0 {
				promptText = p.Prompt[0].Text
			}
			reqID := msg.ID
			stop := make(chan struct{})
			mu.Lock()
			cancelCh = stop
			mu.Unlock()

			go func(text string, id *json.RawMessage, stopCh <-chan struct{}) {
				mu.Lock()
				sid := sessionID
				mdl := currentModel
				md := currentMode
				th := currentThought
				wasLoaded := loaded
				mu.Unlock()

				emit := func(update map[string]any) {
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    update,
						},
					})
				}

				userText := strings.TrimSpace(strings.TrimSuffix(text, externalHarnessNoSubagentsGuardrail))
				// The fake harness echoes and parses commands from the user message.
				// A fresh session also receives an Agent Memory preamble.
				if strings.HasPrefix(userText, "<system_instructions>\n") {
					if instructions, message, ok := strings.Cut(userText, "\n</system_instructions>\n\n"); ok && strings.Contains(instructions, "## Agent Memory") {
						userText = message
					}
				}
				switch {
				case strings.Contains(userText, "DO_SLOW"):
					emit(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "working..."}})
					select {
					case <-stopCh:
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "cancelled"}})
						return
					case <-time.After(10 * time.Second):
						send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
						return
					}

				case strings.Contains(userText, "PERM_CMD:"):
					cmdStr := strings.TrimSpace(strings.TrimPrefix(userText, "PERM_CMD:"))
					callID := "tc-perm-" + crypto.SHA256HexString(cmdStr)[:8]
					emit(map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    callID,
						"title":         "shell_exec",
						"kind":          "execute",
						"status":        "pending",
						"rawInput":      map[string]any{"command": cmdStr},
					})
					permReqID := "perm-" + callID
					waitCh := make(chan rpcMsg, 1)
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
								"title":      "shell_exec",
								"kind":       "execute",
								"rawInput":   map[string]any{"command": cmdStr},
							},
							"options": []map[string]any{
								{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
								{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
							},
						},
					})

					var resp rpcMsg
					select {
					case resp = <-waitCh:
					case <-stopCh:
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
					if outcome.Outcome.OptionID == "allow_once" {
						emit(map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    callID,
							"status":        "completed",
							"rawOutput":     "executed:" + cmdStr,
						})
						emit(map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "PERM_APPROVED:" + cmdStr},
						})
					} else {
						emit(map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    callID,
							"status":        "failed",
							"rawOutput":     "permission denied",
						})
						emit(map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "PERM_DENIED:" + cmdStr},
						})
					}
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
					return

				default:
					emit(map[string]any{
						"sessionUpdate": "agent_thought_chunk",
						"content":       map[string]any{"type": "text", "text": "plan for " + userText},
					})
					emit(map[string]any{
						"sessionUpdate": "tool_call",
						"toolCallId":    "tc-read-1",
						"title":         "read_file",
						"kind":          "read",
						"status":        "in_progress",
						"rawInput":      map[string]any{"path": "README.md"},
					})
					emit(map[string]any{
						"sessionUpdate": "tool_call_update",
						"toolCallId":    "tc-read-1",
						"status":        "completed",
						"rawOutput":     "README contents",
					})
					emit(map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": fmt.Sprintf("reply(%s|model=%s|mode=%s|thought=%s|loaded=%v)", userText, mdl, md, th, wasLoaded)},
					})
					emit(map[string]any{
						"sessionUpdate":    "usage_update",
						"inputTokens":      150,
						"outputTokens":     60,
						"cachedReadTokens": 40,
						"costUsd":          0.003,
					})
					send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
				}
			}(promptText, reqID, stop)
		}
	}
}

// testACPBridge wires acp.SessionManager + Postgres exact-call permissions +
// MachineExecPolicy directly into Restate's ExternalHarnessStreamBridge.
type testACPBridge struct {
	mu         sync.Mutex
	mgr        *acp.SessionManager
	pool       *pgxpool.Pool
	execPolicy *machines.ExecPolicy
	machineID  string
	factory    acp.CommandFactory
}

func newTestACPBridge(t *testing.T, pool *pgxpool.Pool, execPolicy *machines.ExecPolicy) *testACPBridge {
	exe, err := os.Executable()
	require.NoError(t, err)
	factory := func(harness string) (acp.CommandSpec, error) {
		return acp.CommandSpec{
			Binary: exe,
			Args:   []string{"-test.run=^TestHelperExternalHarnessFakeACPAgent$"},
			Env:    []string{"GO_WANT_EXTERNAL_HARNESS_FAKE_ACP=1", "FAKE_HARNESS=" + harness},
		}, nil
	}
	b := &testACPBridge{
		mgr:        acp.NewSessionManager(factory),
		pool:       pool,
		execPolicy: execPolicy,
		machineID:  "team-gpu-1",
		factory:    factory,
	}
	t.Cleanup(func() {
		b.mu.Lock()
		m := b.mgr
		b.mu.Unlock()
		if m != nil {
			m.CloseAll()
		}
	})
	return b
}

func (b *testACPBridge) RestartRunner() {
	b.mu.Lock()
	old := b.mgr
	b.mgr = acp.NewSessionManager(b.factory)
	b.mu.Unlock()
	if old != nil {
		old.CloseAll()
	}
}

func (b *testACPBridge) Manager() *acp.SessionManager {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mgr
}

func (b *testACPBridge) RunExternalHarness(ctx context.Context, req ExternalHarnessRequest) (ExternalHarnessResult, error) {
	return b.RunExternalHarnessStream(ctx, req, nil)
}

func (b *testACPBridge) RunExternalHarnessStream(ctx context.Context, req ExternalHarnessRequest, onChunk func(agentloop.LiveChunk)) (ExternalHarnessResult, error) {
	mgr := b.Manager()
	var (
		toolOrder []string
		toolByID  = map[string]*ExternalHarnessToolRecord{}
	)

	onEvent := func(ev acp.Event) {
		switch ev.Kind {
		case acp.EventDelta:
			if onChunk != nil {
				onChunk(agentloop.LiveChunk{ChatID: req.ChatID, TurnID: req.TurnID, Kind: agentloop.LiveDelta, Content: ev.Text})
			}
		case acp.EventThinkingDelta:
			if onChunk != nil {
				onChunk(agentloop.LiveChunk{ChatID: req.ChatID, TurnID: req.TurnID, Kind: agentloop.LiveThinkingDelta, Thinking: ev.Thinking})
			}
		case acp.EventToolCall:
			if _, ok := toolByID[ev.ToolCallID]; !ok {
				toolOrder = append(toolOrder, ev.ToolCallID)
				toolByID[ev.ToolCallID] = &ExternalHarnessToolRecord{
					CallID:    ev.ToolCallID,
					Name:      ev.ToolName,
					Kind:      ev.ToolKind,
					Arguments: ev.ToolArgs,
				}
			}
			if onChunk != nil {
				onChunk(agentloop.LiveChunk{ChatID: req.ChatID, TurnID: req.TurnID, Kind: agentloop.LiveToolStarted, ToolCallID: ev.ToolCallID, ToolName: ev.ToolName, ToolArgs: ev.ToolArgs, Executor: "client"})
			}
		case acp.EventToolCallUpdate:
			if rec := toolByID[ev.ToolCallID]; rec != nil {
				rec.Content = ev.Content
				if ev.IsError || ev.Status == "failed" {
					rec.IsError = true
				}
			}
			if onChunk != nil && (ev.Status == "completed" || ev.Status == "failed") {
				onChunk(agentloop.LiveChunk{ChatID: req.ChatID, TurnID: req.TurnID, Kind: agentloop.LiveToolCompleted, ToolCallID: ev.ToolCallID, ToolName: ev.ToolName, Content: ev.Content, IsError: ev.IsError || ev.Status == "failed"})
			}
		}
	}

	onPerm := func(permCtx context.Context, permReq acp.PermissionRequest) (acp.PermissionDecision, error) {
		callID := permReq.ToolCall.ToolCallID
		toolName := permReq.ToolCall.Title
		if toolName == "" {
			toolName = permReq.ToolCall.Kind
		}
		var parsed any = map[string]any{}
		if len(permReq.ToolCall.RawInput) > 0 {
			_ = json.Unmarshal(permReq.ToolCall.RawInput, &parsed)
		}
		canonicalArgs, argsHash, _ := machines.ArgsHash(parsed)

		// 1. Check MachineExecPolicy — deny immediately if policy denies.
		if b.execPolicy != nil {
			if m, ok := parsed.(map[string]any); ok {
				if cmd, ok := m["command"].(string); ok && cmd != "" {
					if dec := b.execPolicy.EvaluateCommand(cmd); dec.Kind == machines.DecisionDeny {
						return acp.PermissionDecision{Approved: false, Reason: "denied by policy: " + dec.Reason}, nil
					}
				}
			}
		}

		// 2. Persist exact-call approval_request + dispatch_approvals and wait for user decision.
		reqEventID := crypto.UUIDv7()
		reqPayload, _ := json.Marshal(map[string]any{
			"type":      "approval_request",
			"call_id":   callID,
			"name":      toolName,
			"arguments": canonicalArgs,
			"args_hash": argsHash,
		})
		err := db.WithTx(permCtx, b.pool, func(tx pgx.Tx) error {
			if _, _, err := threads.AppendEventWithTurnTx(permCtx, tx, req.ChatID, reqEventID, "approval_request", req.TurnID, reqPayload); err != nil {
				return err
			}
			_, err := tx.Exec(permCtx, `
				INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)
				ON CONFLICT (request_event_id) DO NOTHING`,
				reqEventID, req.OrgID, req.ChatID, req.TurnID, toolName, argsHash)
			return err
		})
		if err != nil {
			return acp.PermissionDecision{Approved: false, Reason: err.Error()}, nil
		}

		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for {
			var approved, expired bool
			qErr := b.pool.QueryRow(permCtx, `
				SELECT COALESCE((payload->>'approved')::boolean, false),
				       COALESCE((payload->>'expired')::boolean, false)
				FROM thread_events
				WHERE chat_id = $1::uuid AND type = 'approval_decision' AND payload->>'call_id' = $2
				ORDER BY seq DESC LIMIT 1`,
				req.ChatID, callID,
			).Scan(&approved, &expired)
			if qErr == nil {
				finalApproved := approved && !expired
				if finalApproved {
					tag, claimErr := b.pool.Exec(permCtx, `
						UPDATE dispatch_approvals
						SET approved = true, consumed_at = now()
						WHERE request_event_id = $1::uuid AND tool_name = $2 AND arguments_hash = $3 AND consumed_at IS NULL`,
						reqEventID, toolName, argsHash)
					if claimErr != nil || tag.RowsAffected() != 1 {
						finalApproved = false
					}
				}
				return acp.PermissionDecision{Approved: finalApproved}, nil
			}
			if !errors.Is(qErr, pgx.ErrNoRows) {
				return acp.PermissionDecision{Approved: false, Reason: qErr.Error()}, nil
			}
			select {
			case <-permCtx.Done():
				return acp.PermissionDecision{Approved: false, Reason: "cancelled"}, permCtx.Err()
			case <-ticker.C:
			}
		}
	}

	res, err := mgr.Run(ctx, acp.RunOptions{
		ChatID:          req.ChatID,
		Harness:         req.Harness,
		WorkingDir:      req.WorkingDir,
		ResumeSessionID: req.ResumeSessionID,
		Model:           req.Model,
		Mode:            req.Mode,
		ThoughtLevel:    req.ThoughtLevel,
		Prompt:          req.Prompt,
	}, onEvent, onPerm)
	if err != nil {
		return ExternalHarnessResult{}, err
	}

	var tools []ExternalHarnessToolRecord
	for _, id := range toolOrder {
		if rec := toolByID[id]; rec != nil {
			tools = append(tools, *rec)
		}
	}
	optsRaw, _ := json.Marshal(res.Options)
	return ExternalHarnessResult{
		MachineID:    b.machineID,
		SessionID:    res.SessionID,
		Model:        res.Model,
		Mode:         res.Options.Mode,
		ThoughtLevel: res.Options.ThoughtLevel,
		OptionsJSON:  optsRaw,
		Text:         res.Text,
		Thinking:     res.Thinking,
		StopReason:   res.StopReason,
		Interrupted:  res.Interrupted,
		Usage: agentloop.Usage{
			Model:        res.Model,
			InputTokens:  res.Usage.InputTokens,
			OutputTokens: res.Usage.OutputTokens,
			CachedTokens: res.Usage.CachedReadTokens,
		},
		ToolCalls: tools,
	}, nil
}

// TestExternalHarnessACPIntegration exercises the full external ACP harness
// bridge through real Postgres + Restate + stdio fake ACP agent:
//  1. Live streaming deltas, thoughts, tool_started/tool_completed, and settled
//     assistant_message + tool_result events with real model & usage.
//  2. Session resume after runner restart preserving real ACP session ID & model.
//  3. Exact-call permissions: policy deny, user deny, and user approve.
//  4. Mid-flight cancel and live steer.
func TestExternalHarnessACPIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	pool := startTestPostgres(t)
	pgStore := NewPGStore(pool)
	pgStore.Objects = s3.NewMemoryStore()

	orgID, userID := crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id, name) VALUES($1, 'ACP Integration Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id, org_id, email, password_hash, role) VALUES($1, $2, 'acp@example.com', 'fixture', 'admin')`, userID, orgID)
	require.NoError(t, err)

	harnesses, err := pgStore.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)

	prof, err := pgStore.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgID,
		Slug:            "claude-acp",
		Label:           "Claude ACP",
		HarnessID:       harnesses[0].ID,
		RuntimeKind:     "external_harness",
		ExternalHarness: "claude",
		MachinePool:     "gpu-pool",
		AvailableInWork: true,
	})
	require.NoError(t, err)

	// Exec policy that explicitly denies `rm -rf /`.
	execPolicy := machines.NewExecPolicyFromSpecs([]machines.PrefixRuleSpec{{
		First:         "rm",
		Rest:          []machines.PatternToken{{Single: "-rf"}},
		Decision:      machines.DecisionDeny,
		Justification: "destructive rm -rf is forbidden",
	}})

	bridge := newTestACPBridge(t, pool, execPolicy)
	stops := NewStopRegistry()

	var (
		liveMu     sync.Mutex
		liveChunks []agentloop.LiveChunk
	)
	livePub := DirectLivePublisher(func(_ context.Context, c agentloop.LiveChunk) error {
		liveMu.Lock()
		liveChunks = append(liveChunks, c)
		liveMu.Unlock()
		return nil
	})

	env := restatetest.StartWithOptions(t,
		NewRestateServer(Deps{
			Store:           pgStore,
			Stops:           stops,
			Live:            livePub,
			ExternalHarness: bridge,
		}, Config{MaxSteps: 4, InteractionTimeout: 10 * time.Second}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs,
	)
	client := &IngressClient{client: env.Ingress()}

	newChat := func() string {
		cid := crypto.UUIDv7()
		_, err := pool.Exec(ctx, `INSERT INTO chats(id, org_id, user_id, profile_id) VALUES($1, $2, $3, $4)`, cid, orgID, userID, prof.ID)
		require.NoError(t, err)
		return cid
	}

	// --- 1. Streaming deltas/thoughts, tool calls + thread tool events, real model & usage ---
	chat1 := newChat()
	msg1 := crypto.UUIDv7()
	_, err = client.Submit(ctx, chat1, SubmitRequest{
		MessageID:     msg1,
		OrgID:         orgID,
		UserID:        userID,
		ChatID:        chat1,
		ProfileID:     &prof.ID,
		ModelOverride: "claude-sonnet-4-6",
		Mode:          "plan",
		Metadata:      map[string]string{"thought_level": "high"},
		Kind:          "user_message",
		Text:          "inspect README",
	})
	require.NoError(t, err)
	res1 := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msg1, 20*time.Second)
	require.Equal(t, "completed", res1.Status, "turn 1 error: %s", res1.Error)
	require.Contains(t, res1.Text, "reply(inspect README|model=claude-sonnet-4-6|mode=plan|thought=high|loaded=false)")
	require.Equal(t, int64(150), res1.Usage.InputTokens)
	require.Equal(t, int64(60), res1.Usage.OutputTokens)

	// Verify live chunks streamed deltas, thoughts, tool_started, and tool_completed.
	liveMu.Lock()
	var sawDelta, sawThought, sawToolStart, sawToolDone bool
	for _, c := range liveChunks {
		if c.ChatID != chat1 {
			continue
		}
		switch c.Kind {
		case agentloop.LiveDelta:
			if strings.Contains(c.Content, "reply(inspect README") {
				sawDelta = true
			}
		case agentloop.LiveThinkingDelta:
			if strings.Contains(c.Thinking, "plan for inspect README") {
				sawThought = true
			}
		case agentloop.LiveToolStarted:
			if c.ToolCallID == "tc-read-1" && c.ToolName == "read_file" {
				sawToolStart = true
			}
		case agentloop.LiveToolCompleted:
			if c.ToolCallID == "tc-read-1" && c.Content == "README contents" && !c.IsError {
				sawToolDone = true
			}
		}
	}
	liveMu.Unlock()
	require.True(t, sawDelta, "expected LiveDelta streamed")
	require.True(t, sawThought, "expected LiveThinkingDelta streamed")
	require.True(t, sawToolStart, "expected LiveToolStarted streamed")
	require.True(t, sawToolDone, "expected LiveToolCompleted streamed")

	// Verify Postgres thread_events has one assistant_message with real model & usage AND tool_result event.
	var assistantCount, toolResultCount int
	var assistantModel string
	rows, err := pool.Query(ctx, `SELECT type, payload FROM thread_events WHERE chat_id=$1::uuid ORDER BY seq ASC`, chat1)
	require.NoError(t, err)
	for rows.Next() {
		var evType string
		var raw []byte
		require.NoError(t, rows.Scan(&evType, &raw))
		switch evType {
		case "assistant_message":
			assistantCount++
			var p map[string]any
			require.NoError(t, json.Unmarshal(raw, &p))
			assistantModel, _ = p["model"].(string)
		case "tool_result":
			toolResultCount++
			var p map[string]any
			require.NoError(t, json.Unmarshal(raw, &p))
			require.Equal(t, "tc-read-1", p["call_id"])
			require.Equal(t, "README contents", p["content"])
		}
	}
	rows.Close()
	require.Equal(t, 1, assistantCount, "expected exactly one assistant_message at settle")
	require.Equal(t, "claude-sonnet-4-6", assistantModel, "expected real model stored in assistant_message")
	require.Equal(t, 1, toolResultCount, "expected tool_result persisted in thread_events")

	// Verify chat_external_sessions persisted real ACP session ID and options.
	savedSess, err := pgStore.LoadExternalSession(ctx, chat1)
	require.NoError(t, err)
	require.NotNil(t, savedSess)
	require.Equal(t, "acp-real-sess-777", savedSess.ExternalSessionID)
	require.Equal(t, "claude-sonnet-4-6", savedSess.Model)
	require.Equal(t, "plan", savedSess.Mode)
	require.Equal(t, "high", savedSess.ThoughtLevel)

	// --- 2. Session resume after runner restart preserves real session ID & model ---
	bridge.RestartRunner()
	msg2 := crypto.UUIDv7()
	_, err = client.Submit(ctx, chat1, SubmitRequest{
		MessageID: msg2,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chat1,
		ProfileID: &prof.ID,
		Kind:      "user_message",
		Text:      "follow up after restart",
	})
	require.NoError(t, err)
	res2 := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msg2, 20*time.Second)
	require.Equal(t, "completed", res2.Status, "turn 2 error: %s", res2.Error)
	require.Contains(t, res2.Text, "model=claude-sonnet-4-6|mode=plan|thought=high|loaded=true")

	// --- 3A. Permission denied immediately by MachineExecPolicy ---
	chatPerm := newChat()
	msgPolicyDeny := crypto.UUIDv7()
	_, err = client.Submit(ctx, chatPerm, SubmitRequest{
		MessageID: msgPolicyDeny,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chatPerm,
		ProfileID: &prof.ID,
		Kind:      "user_message",
		Text:      "PERM_CMD:rm -rf /tmp/demo",
	})
	require.NoError(t, err)
	resPolicyDeny := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msgPolicyDeny, 20*time.Second)
	require.Equal(t, "completed", resPolicyDeny.Status)
	require.Equal(t, "PERM_DENIED:rm -rf /tmp/demo", resPolicyDeny.Text)

	// --- 3B. Exact-call permission denied by user ---
	msgUserDeny := crypto.UUIDv7()
	_, err = client.Submit(ctx, chatPerm, SubmitRequest{
		MessageID: msgUserDeny,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chatPerm,
		ProfileID: &prof.ID,
		Kind:      "user_message",
		Text:      "PERM_CMD:echo deny-me",
	})
	require.NoError(t, err)

	// Wait for exact-call approval_request in Postgres and deny it.
	var denyCallID string
	require.Eventually(t, func() bool {
		err := pool.QueryRow(ctx, `
			SELECT payload->>'call_id'
			FROM thread_events
			WHERE chat_id=$1::uuid AND type='approval_request' AND payload->>'arguments' LIKE '%deny-me%'
			ORDER BY seq DESC LIMIT 1`, chatPerm).Scan(&denyCallID)
		return err == nil && denyCallID != ""
	}, 10*time.Second, 50*time.Millisecond)

	_, _, err = pgStore.Threads.SettleApproval(ctx, chatPerm, denyCallID, func(_ bool) threads.ApprovalDecision {
		return threads.ApprovalDecision{CallID: denyCallID, Approved: false}
	})
	require.NoError(t, err)
	resUserDeny := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msgUserDeny, 20*time.Second)
	require.Equal(t, "completed", resUserDeny.Status)
	require.Equal(t, "PERM_DENIED:echo deny-me", resUserDeny.Text)

	// --- 3C. Exact-call permission approved by user (with dispatch_approvals consumption) ---
	msgUserAllow := crypto.UUIDv7()
	_, err = client.Submit(ctx, chatPerm, SubmitRequest{
		MessageID: msgUserAllow,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chatPerm,
		ProfileID: &prof.ID,
		Kind:      "user_message",
		Text:      "PERM_CMD:echo allow-me",
	})
	require.NoError(t, err)

	var allowCallID string
	require.Eventually(t, func() bool {
		err := pool.QueryRow(ctx, `
			SELECT payload->>'call_id'
			FROM thread_events
			WHERE chat_id=$1::uuid AND type='approval_request' AND payload->>'arguments' LIKE '%allow-me%'
			ORDER BY seq DESC LIMIT 1`, chatPerm).Scan(&allowCallID)
		return err == nil && allowCallID != ""
	}, 10*time.Second, 50*time.Millisecond)

	_, _, err = pgStore.Threads.SettleApproval(ctx, chatPerm, allowCallID, func(_ bool) threads.ApprovalDecision {
		return threads.ApprovalDecision{CallID: allowCallID, Approved: true}
	})
	require.NoError(t, err)
	resUserAllow := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msgUserAllow, 20*time.Second)
	require.Equal(t, "completed", resUserAllow.Status)
	require.Equal(t, "PERM_APPROVED:echo allow-me", resUserAllow.Text)

	// --- 4. Cancel mid-flight ---
	chatCancel := newChat()
	msgCancel := crypto.UUIDv7()
	_, err = client.Submit(ctx, chatCancel, SubmitRequest{
		MessageID: msgCancel,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chatCancel,
		ProfileID: &prof.ID,
		Kind:      "user_message",
		Text:      "DO_SLOW",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		liveMu.Lock()
		defer liveMu.Unlock()
		for _, c := range liveChunks {
			if c.ChatID == chatCancel && c.Kind == agentloop.LiveDelta && strings.Contains(c.Content, "working...") {
				return true
			}
		}
		return false
	}, 10*time.Second, 30*time.Millisecond)

	require.NoError(t, bridge.Manager().Cancel(chatCancel))
	require.NoError(t, stops.Stop(ctx, msgCancel))
	resCancel := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msgCancel, 20*time.Second)
	require.Equal(t, "cancelled", resCancel.Status)

	// --- 5. Steer mid-flight ---
	chatSteer := newChat()
	msgSteer := crypto.UUIDv7()
	_, err = client.Submit(ctx, chatSteer, SubmitRequest{
		MessageID: msgSteer,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chatSteer,
		ProfileID: &prof.ID,
		Kind:      "user_message",
		Text:      "DO_SLOW",
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		liveMu.Lock()
		defer liveMu.Unlock()
		for _, c := range liveChunks {
			if c.ChatID == chatSteer && c.Kind == agentloop.LiveDelta && strings.Contains(c.Content, "working...") {
				return true
			}
		}
		return false
	}, 10*time.Second, 30*time.Millisecond)

	require.NoError(t, bridge.Manager().Steer(chatSteer, "STEERED_NOW"))
	resSteer := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msgSteer, 20*time.Second)
	require.Equal(t, "completed", resSteer.Status, "steer turn error: %s", resSteer.Error)
	require.Contains(t, resSteer.Text, "reply(STEERED_NOW|")
}

func TestInjectExternalHarnessGuardrail(t *testing.T) {
	got := injectExternalHarnessGuardrail("Run benchmarks")
	require.Contains(t, got, "Run benchmarks")
	require.Contains(t, got, "Native harness subagents are disabled")
	require.Contains(t, got, "task_swarm_spawn_worker")

	// Idempotent if already present.
	require.Equal(t, got, injectExternalHarnessGuardrail(got))

	// Empty prompt still returns the guardrail.
	require.Equal(t, externalHarnessNoSubagentsGuardrail, injectExternalHarnessGuardrail("   "))
}
