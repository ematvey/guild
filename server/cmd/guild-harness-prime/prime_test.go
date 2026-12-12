package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/harnesspb"
)

type testHarnessEnv struct {
	srv     *HarnessServer
	grpcSrv *grpc.Server
	client  harnesspb.HarnessServiceClient
	conn    *grpc.ClientConn
	health  *httptest.Server
	cfg     primeConfig
}

func startTestHarness(t *testing.T, externalA2AURL, token string) *testHarnessEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := primeConfig{
		DataDir:            dir,
		PrimeDir:           filepath.Join(dir, "prime"),
		AgentDir:           filepath.Join(dir, "prime", "agent"),
		WorkspaceDir:       filepath.Join(dir, "workspace"),
		TurnsDir:           filepath.Join(dir, "turns"),
		A2AToken:           token,
		ExternalBackendURL: externalA2AURL,
	}
	srv, err := NewHarnessServer(cfg, "0.10.7-v2-test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewHarnessServer: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	gs := newGRPCServer(srv)
	go func() { _ = gs.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial grpc: %v", err)
	}
	healthSrv := httptest.NewServer(srv.ReadyzHandler())

	t.Cleanup(func() {
		healthSrv.Close()
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
		srv.Close(context.Background())
	})

	return &testHarnessEnv{
		srv:     srv,
		grpcSrv: gs,
		client:  harnesspb.NewHarnessServiceClient(conn),
		conn:    conn,
		health:  healthSrv,
		cfg:     cfg,
	}
}

func writeA2ASSE(w http.ResponseWriter, flusher http.Flusher, id any, result any) {
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	flusher.Flush()
}

func TestGetCapabilitiesAndReadyz(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	env := startTestHarness(t, backend.URL, "loopback-secret")

	// /readyz MUST return 200 OK before ConfigureSession with configured=false.
	resp, err := http.Get(env.health.URL + "/readyz")
	if err != nil {
		t.Fatalf("GET /readyz: %v", err)
	}
	var readyBefore map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&readyBefore)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || readyBefore["ready"] != true || readyBefore["harness_id"] != "prime-v2" || readyBefore["configured"] != false {
		t.Fatalf("unexpected /readyz before configure: status=%d body=%+v", resp.StatusCode, readyBefore)
	}

	// GetCapabilities contract.
	caps, err := env.client.GetCapabilities(t.Context(), &harnesspb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if caps.GetHarnessId() != "prime-v2" {
		t.Fatalf("harness_id = %q, want prime-v2", caps.GetHarnessId())
	}
	if caps.GetSupportsThinking() {
		t.Fatal("supports_thinking must be false")
	}
	if !caps.GetSupportsCompaction() || caps.GetCompactionCommand() != "/compact" {
		t.Fatalf("compaction caps = (%v, %q), want (true, /compact)", caps.GetSupportsCompaction(), caps.GetCompactionCommand())
	}
	if caps.GetSupportsSteering() || caps.GetSupportsApprovals() || caps.GetSupportsAskUser() || caps.GetSupportsSubagents() {
		t.Fatalf("unexpected capability flags: %+v", caps)
	}

	// RunTurn before ConfigureSession returns FAILED_PRECONDITION (session_not_configured).
	stream, err := env.client.RunTurn(t.Context())
	if err != nil {
		t.Fatalf("RunTurn open: %v", err)
	}
	_, err = stream.Recv()
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "session_not_configured") {
		t.Fatalf("expected FailedPrecondition session_not_configured, got %v", err)
	}

	// After ConfigureSession, /readyz reports configured=true.
	cfgResp, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-1",
		ThreadId:         "thread-1",
		ModelRoute:       "gpt-5-fixture",
		GatewayBaseUrl:   "http://guild-gateway.example.test/v1",
		ModelProtocol:    harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_CHAT,
		MaxContextTokens: 200000,
	})
	if err != nil || !cfgResp.GetOk() {
		t.Fatalf("ConfigureSession: resp=%+v err=%v", cfgResp, err)
	}
	if cfgResp.GetCapabilities().GetContextWindowTokens() != 200000 {
		t.Fatalf("context_window_tokens = %d, want 200000", cfgResp.GetCapabilities().GetContextWindowTokens())
	}

	resp2, err := http.Get(env.health.URL + "/readyz")
	if err != nil {
		t.Fatalf("GET /readyz after configure: %v", err)
	}
	var readyAfter map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&readyAfter)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || readyAfter["configured"] != true {
		t.Fatalf("unexpected /readyz after configure: status=%d body=%+v", resp2.StatusCode, readyAfter)
	}
}

func TestConfigureSessionWritesPrimeConfigAndSkipsApprovalMCPs(t *testing.T) {
	var (
		mu             sync.Mutex
		gotAuthHeader  string
		gotCustomHdr   string
		gotTraceparent string
	)
	mcpUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuthHeader = r.Header.Get("Authorization")
		gotCustomHdr = r.Header.Get("X-Guild-Source")
		gotTraceparent = r.Header.Get("traceparent")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer mcpUpstream.Close()

	env := startTestHarness(t, "http://127.0.0.1:19999", "local-tok")

	_, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-cfg",
		ModelRoute:       "claude-fixture",
		GatewayBaseUrl:   "http://guild-gateway.example.test/v1",
		ModelProtocol:    harnesspb.ModelProtocol_MODEL_PROTOCOL_ANTHROPIC_MESSAGES,
		MaxContextTokens: 128000,
		BaseSystemPrompt: "Base prompt.\n\n{{GUILD_INSTRUCTIONS}}",
		McpServers: []*harnesspb.McpServerConfig{
			{
				Name:    "guild-gateway",
				Url:     mcpUpstream.URL + "/mcp",
				Headers: map[string]string{"X-Guild-Source": "prime-v2"},
			},
			{
				Name:                  "approval-gated",
				Url:                   mcpUpstream.URL + "/gated",
				ApprovalRequiredTools: []string{"shell_exec"},
			},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Verify models.json points to loopback model proxy with anthropic-messages.
	modelsRaw, err := os.ReadFile(filepath.Join(env.cfg.AgentDir, "models.json"))
	if err != nil {
		t.Fatalf("read models.json: %v", err)
	}
	var modelsDoc map[string]any
	if err := json.Unmarshal(modelsRaw, &modelsDoc); err != nil {
		t.Fatalf("parse models.json: %v", err)
	}
	provider := modelsDoc["providers"].(map[string]any)["guild"].(map[string]any)
	if provider["baseUrl"] != env.srv.modelProxy.Address() {
		t.Fatalf("models.json baseUrl = %v, want %s", provider["baseUrl"], env.srv.modelProxy.Address())
	}
	if provider["api"] != "anthropic-messages" {
		t.Fatalf("models.json api = %v, want anthropic-messages", provider["api"])
	}

	// Verify settings.json sets rlmMaxDepth=0 and skips approval-gated MCP.
	settingsRaw, err := os.ReadFile(filepath.Join(env.cfg.AgentDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var settingsDoc map[string]any
	if err := json.Unmarshal(settingsRaw, &settingsDoc); err != nil {
		t.Fatalf("parse settings.json: %v", err)
	}
	if depth, ok := settingsDoc["rlmMaxDepth"].(float64); !ok || depth != 0 {
		t.Fatalf("rlmMaxDepth = %#v, want 0", settingsDoc["rlmMaxDepth"])
	}
	mcpMap := settingsDoc["mcpServers"].(map[string]any)
	if _, exists := mcpMap["approval-gated"]; exists {
		t.Fatalf("approval-gated MCP must be skipped, got %+v", mcpMap)
	}
	gwEntry, ok := mcpMap["guild-gateway"].(map[string]any)
	if !ok {
		t.Fatalf("guild-gateway MCP missing from settings.json: %+v", mcpMap)
	}

	// Verify proxied MCP call injects Authorization: placeholder, custom headers, and traceparent.
	th := &traceHeaders{Traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
	env.srv.mcpProxy.SetTrace(th)
	defer env.srv.mcpProxy.ClearTrace(th)

	mcpResp, err := http.Post(gwEntry["url"].(string), "application/json", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
	if err != nil {
		t.Fatalf("call proxied MCP: %v", err)
	}
	mcpResp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if gotAuthHeader != DefaultEgressAuthHeader {
		t.Fatalf("MCP Authorization = %q, want %q", gotAuthHeader, DefaultEgressAuthHeader)
	}
	if gotCustomHdr != "prime-v2" {
		t.Fatalf("MCP X-Guild-Source = %q, want prime-v2", gotCustomHdr)
	}
	if gotTraceparent != th.Traceparent {
		t.Fatalf("MCP traceparent = %q, want %q", gotTraceparent, th.Traceparent)
	}

	// Verify child process env enforces RLM containment and strips PRIME_A2A_TOKEN.
	t.Setenv("PRIME_A2A_TOKEN", "should-not-leak")
	childEnv := buildPrimeChildEnv(env.cfg)
	envMap := map[string]string{}
	for _, entry := range childEnv {
		k, v, _ := strings.Cut(entry, "=")
		envMap[k] = v
	}
	if envMap["RLM_GLOBAL_HARNESS_STATE_DIR"] != "/dev/null" {
		t.Fatalf("RLM_GLOBAL_HARNESS_STATE_DIR = %q, want /dev/null", envMap["RLM_GLOBAL_HARNESS_STATE_DIR"])
	}
	if envMap["RLM_MAX_DEPTH"] != "0" {
		t.Fatalf("RLM_MAX_DEPTH = %q, want 0", envMap["RLM_MAX_DEPTH"])
	}
	if _, leaked := envMap["PRIME_A2A_TOKEN"]; leaked {
		t.Fatal("PRIME_A2A_TOKEN leaked into child process environment")
	}
}

func TestRunTurnStreamingToolsModelProxyAndUsage(t *testing.T) {
	const loopbackToken = "prime-loopback-token"

	// Mock OpenAI LLM server behind guild-gateway.
	var (
		llmMu          sync.Mutex
		llmCallCount   int
		observedSystem []string
		observedUser   []string
		observedAuth   []string
		observedTrace  []string
	)
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)

		llmMu.Lock()
		llmCallCount++
		callNum := llmCallCount
		observedAuth = append(observedAuth, r.Header.Get("Authorization"))
		observedTrace = append(observedTrace, r.Header.Get("traceparent"))
		for _, m := range req.Messages {
			if m.Role == "system" {
				observedSystem = append(observedSystem, m.Content)
			}
			if m.Role == "user" {
				observedUser = append(observedUser, m.Content)
			}
		}
		llmMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		switch callNum {
		case 1:
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-fixture\",\"choices\":[{\"delta\":{\"content\":\"Checking files...\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200,\"prompt_tokens_details\":{\"cached_tokens\":300},\"completion_tokens_details\":{\"reasoning_tokens\":50}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case 2:
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-fixture\",\"choices\":[{\"delta\":{\"content\":\"All done!\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":2400,\"completion_tokens\":350}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-fixture\",\"choices\":[{\"delta\":{\"content\":\"Turn 2 reply\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5-fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":100}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
		flusher.Flush()
	}))
	defer llmServer.Close()

	var modelProxyURL atomic.Value
	var turnNum atomic.Int32

	// Mock prime-agent A2A backend that calls the shim's model proxy and streams
	// text + tool events over A2A JSON-RPC SSE.
	a2aBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+loopbackToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Message struct {
					ContextID string `json:"contextId"`
					Parts     []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"message"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpcReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if rpcReq.Method != "SendStreamingMessage" {
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}

		userPrompt := rpcReq.Params.Message.Parts[0].Text
		proxyBase := modelProxyURL.Load().(string)
		callLLM := func() {
			payload, _ := json.Marshal(map[string]any{
				"model": "gpt-5-fixture",
				"messages": []map[string]string{
					{"role": "system", "content": "Base system.\n\n{{GUILD_INSTRUCTIONS}}\n\nEnd base."},
					{"role": "user", "content": userPrompt},
				},
			})
			req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, proxyBase+"/chat/completions", strings.NewReader(string(payload)))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		n := turnNum.Add(1)
		taskID := fmt.Sprintf("prime-task-%d", n)
		ctxID := rpcReq.Params.Message.ContextID

		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"task": map[string]any{
				"id":        taskID,
				"contextId": ctxID,
				"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"statusUpdate": map[string]any{
				"taskId":    taskID,
				"contextId": ctxID,
				"status":    map[string]any{"state": "TASK_STATE_WORKING"},
			},
		})

		if n == 1 {
			callLLM()
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"artifactUpdate": map[string]any{
					"taskId":    taskID,
					"contextId": ctxID,
					"append":    true,
					"artifact": map[string]any{
						"artifactId": "art-1",
						"parts":      []map[string]any{{"text": "Checking files..."}},
					},
				},
			})
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"artifactUpdate": map[string]any{
					"taskId":    taskID,
					"contextId": ctxID,
					"artifact": map[string]any{
						"artifactId": "tool-1",
						"parts": []map[string]any{{
							"data": map[string]any{
								"type":        "tool_call",
								"call_id":     "call-1",
								"tool_name":   "read_file",
								"server_name": "guild-gateway",
								"arguments":   map[string]any{"path": "README.md"},
							},
						}},
					},
				},
			})
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"artifactUpdate": map[string]any{
					"taskId":    taskID,
					"contextId": ctxID,
					"artifact": map[string]any{
						"artifactId": "tool-1-res",
						"parts": []map[string]any{{
							"data": map[string]any{
								"type":           "tool_result",
								"call_id":        "call-1",
								"is_error":       false,
								"result_summary": "README contents",
								"duration_ms":    42,
							},
						}},
					},
				},
			})
			callLLM()
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"artifactUpdate": map[string]any{
					"taskId":    taskID,
					"contextId": ctxID,
					"append":    true,
					"artifact": map[string]any{
						"artifactId": "art-2",
						"parts":      []map[string]any{{"text": "All "}},
					},
				},
			})
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"artifactUpdate": map[string]any{
					"taskId":    taskID,
					"contextId": ctxID,
					"append":    true,
					"lastChunk": true,
					"artifact": map[string]any{
						"artifactId": "art-2",
						"parts":      []map[string]any{{"text": "done!"}},
					},
				},
			})
		} else {
			callLLM()
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"artifactUpdate": map[string]any{
					"taskId":    taskID,
					"contextId": ctxID,
					"lastChunk": true,
					"artifact": map[string]any{
						"artifactId": "art-t2",
						"parts":      []map[string]any{{"text": "Turn 2 reply"}},
					},
				},
			})
		}

		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"statusUpdate": map[string]any{
				"taskId":    taskID,
				"contextId": ctxID,
				"status":    map[string]any{"state": "TASK_STATE_COMPLETED"},
			},
		})
	}))
	defer a2aBackend.Close()

	env := startTestHarness(t, a2aBackend.URL, loopbackToken)
	modelProxyURL.Store(env.srv.modelProxy.Address())

	_, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-turn-1",
		ModelRoute:       "gpt-5-fixture",
		GatewayBaseUrl:   llmServer.URL + "/v1",
		ModelProtocol:    harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_CHAT,
		MaxContextTokens: 200000,
		BaseSystemPrompt: "Base system.\n\n{{GUILD_INSTRUCTIONS}}\n\nEnd base.",
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	const wantTrace = "00-11111111111111111111111111111111-2222222222222222-01"
	turnCtx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("traceparent", wantTrace))
	stream, err := env.client.RunTurn(turnCtx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:           "turn-1",
				MessageId:        "msg-1",
				UserText:         "Inspect README",
				TurnInstructions: "Use project coding conventions.",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}

	var frames []*harnesspb.ServerFrame
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		frames = append(frames, f)
	}

	// Verify strictly monotonic sequence numbers starting at 1.
	var (
		gotStepCommit    bool
		gotToolStart     *harnesspb.ToolCallStarted
		gotToolComplete  *harnesspb.ToolCallCompleted
		usages           []*harnesspb.UsageReport
		occupancies      []*harnesspb.ContextOccupancy
		textDeltas       []*harnesspb.TextDelta
		completed        *harnesspb.TurnCompleted
	)
	for i, f := range frames {
		if f.GetSeq() != uint64(i+1) {
			t.Fatalf("frame[%d].seq = %d, want %d", i, f.GetSeq(), i+1)
		}
		switch ev := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_StepCommit:
			gotStepCommit = true
		case *harnesspb.ServerFrame_ToolCallStarted:
			gotToolStart = ev.ToolCallStarted
		case *harnesspb.ServerFrame_ToolCallCompleted:
			gotToolComplete = ev.ToolCallCompleted
		case *harnesspb.ServerFrame_UsageReport:
			usages = append(usages, ev.UsageReport)
		case *harnesspb.ServerFrame_ContextOccupancy:
			occupancies = append(occupancies, ev.ContextOccupancy)
		case *harnesspb.ServerFrame_TextDelta:
			textDeltas = append(textDeltas, ev.TextDelta)
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = ev.TurnCompleted
		}
	}

	if !gotStepCommit {
		t.Fatal("expected StepCommit before tool call after pre-tool commentary")
	}
	if gotToolStart == nil || gotToolStart.GetCallId() != "call-1" || gotToolStart.GetToolName() != "read_file" {
		t.Fatalf("unexpected ToolCallStarted: %+v", gotToolStart)
	}
	if gotToolComplete == nil || gotToolComplete.GetCallId() != "call-1" || gotToolComplete.GetIsError() || gotToolComplete.GetDurationMs() != 42 {
		t.Fatalf("unexpected ToolCallCompleted: %+v", gotToolComplete)
	}
	if len(usages) != 2 {
		t.Fatalf("expected 2 UsageReport frames (one per LLM call), got %d", len(usages))
	}
	if usages[0].GetInputTokens() != 1000 || usages[0].GetOutputTokens() != 200 || usages[0].GetCachedTokens() != 300 || usages[0].GetReasoningTokens() != 50 {
		t.Fatalf("unexpected usages[0]: %+v", usages[0])
	}
	if usages[1].GetInputTokens() != 2400 || usages[1].GetOutputTokens() != 350 {
		t.Fatalf("unexpected usages[1]: %+v", usages[1])
	}
	if len(occupancies) != 2 {
		t.Fatalf("expected 2 ContextOccupancy frames, got %d", len(occupancies))
	}
	if occupancies[1].GetOccupiedTokens() != 2750 || occupancies[1].GetContextLimit() != 200000 || occupancies[1].GetSessionId() != "sess-turn-1" {
		t.Fatalf("unexpected last ContextOccupancy (must be last call, not cumulative): %+v", occupancies[1])
	}
	if len(textDeltas) != 3 || textDeltas[0].GetPartId() == textDeltas[1].GetPartId() {
		t.Fatalf("expected part_id to advance after StepCommit, got %+v", textDeltas)
	}
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || completed.GetFinalText() != "All done!" {
		t.Fatalf("unexpected TurnCompleted: %+v", completed)
	}

	// Verify model proxy substituted {{GUILD_INSTRUCTIONS}}, injected Authorization: placeholder,
	// propagated traceparent, and left user message untouched.
	llmMu.Lock()
	if len(observedSystem) != 2 || observedSystem[0] != "Base system.\n\nUse project coding conventions.\n\nEnd base." {
		t.Fatalf("unexpected substituted system prompt: %+v", observedSystem)
	}
	if observedUser[0] != "Inspect README" {
		t.Fatalf("user prompt mutated: %q", observedUser[0])
	}
	if observedAuth[0] != DefaultEgressAuthHeader || observedTrace[0] != wantTrace {
		t.Fatalf("auth/trace not injected: auth=%q trace=%q", observedAuth[0], observedTrace[0])
	}
	llmMu.Unlock()

	// Turn 2 with empty TurnInstructions must strip {{GUILD_INSTRUCTIONS}} and NOT leak Turn 1's instructions.
	stream2, err := env.client.RunTurn(t.Context())
	if err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	_ = stream2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-2",
				MessageId: "msg-2",
				UserText:  "Second turn",
			},
		},
	})
	for {
		if _, err := stream2.Recv(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("Recv turn 2: %v", err)
		}
	}
	llmMu.Lock()
	if len(observedSystem) != 3 || observedSystem[2] != "Base system.\n\nEnd base." {
		t.Fatalf("turn 2 system prompt leaked instructions or placeholder: %q", observedSystem[2])
	}
	llmMu.Unlock()
}

func TestModelProxySystemInstructionsAndUsageAllProtocols(t *testing.T) {
	t.Run("system instructions across protocols", func(t *testing.T) {
		tests := []struct {
			name string
			api  string
			body string
			inst string
			want string
		}{
			{
				name: "openai-responses replace",
				api:  "openai-responses",
				body: `{"instructions":"Intro\n\n{{GUILD_INSTRUCTIONS}}","input":"User prompt"}`,
				inst: "Skill guidance",
				want: "Intro\n\nSkill guidance",
			},
			{
				name: "openai-responses strip empty",
				api:  "openai-responses",
				body: `{"instructions":"Intro\n\n{{GUILD_INSTRUCTIONS}}","input":"User prompt"}`,
				inst: "",
				want: "Intro",
			},
			{
				name: "anthropic-messages replace block",
				api:  "anthropic-messages",
				body: `{"system":[{"type":"text","text":"Base\n\n{{GUILD_INSTRUCTIONS}}"}],"messages":[{"role":"user","content":"Ask"}]}`,
				inst: "Memory recall",
				want: "Base\n\nMemory recall",
			},
			{
				name: "openai-completions append without placeholder",
				api:  "openai-completions",
				body: `{"messages":[{"role":"system","content":"Base"},{"role":"user","content":"Hello"}]}`,
				inst: "Extra rule",
				want: "Base\n\nExtra rule",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				out, ok := applyModelSystemInstructions([]byte(tc.body), tc.api, tc.inst)
				if !ok {
					t.Fatal("expected body to be rewritten")
				}
				if strings.Contains(string(out), GuildInstructionsPlaceholder) {
					t.Fatalf("placeholder leaked: %s", string(out))
				}
				if !strings.Contains(string(out), tc.want) && tc.want != "" {
					// Check decoded JSON for newline escaping.
					var doc map[string]any
					_ = json.Unmarshal(out, &doc)
					rawJSON, _ := json.Marshal(doc)
					wantEsc, _ := json.Marshal(tc.want)
					if !strings.Contains(string(rawJSON), string(wantEsc)) {
						t.Fatalf("rewritten body %s missing %q", string(out), tc.want)
					}
				}
			})
		}
	})

	t.Run("usage extraction across protocols", func(t *testing.T) {
		respSSE := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"o4-fixture\",\"usage\":{\"input_tokens\":2100,\"output_tokens\":400,\"input_tokens_details\":{\"cached_tokens\":100},\"output_tokens_details\":{\"reasoning_tokens\":80}}}}\n\n"
		u, ok := extractProviderUsage("openai-responses", []byte(respSSE))
		if !ok || u.InputTokens != 2100 || u.OutputTokens != 400 || u.CachedTokens != 100 || u.ReasoningTokens != 80 || u.OccupiedTokens != 2500 || u.Model != "o4-fixture" {
			t.Fatalf("openai-responses usage = (%+v, %v)", u, ok)
		}

		anthSSE := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-fixture\",\"usage\":{\"input_tokens\":800,\"cache_read_input_tokens\":200,\"output_tokens\":10}}}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":150}}\n\n"
		u2, ok := extractProviderUsage("anthropic-messages", []byte(anthSSE))
		if !ok || u2.InputTokens != 1000 || u2.OutputTokens != 150 || u2.CachedTokens != 200 || u2.OccupiedTokens != 1150 || u2.Model != "claude-fixture" {
			t.Fatalf("anthropic-messages usage = (%+v, %v)", u2, ok)
		}
	})
}

func TestCompactSessionConfirmedAndUnconfirmed(t *testing.T) {
	var (
		mu           sync.Mutex
		receivedText string
		replyText    = "Session compacted: 12,400 -> 1,800 tokens."
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any `json:"id"`
			Params struct {
				Message struct {
					ContextID string `json:"contextId"`
					Parts     []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"message"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		mu.Lock()
		receivedText = rpcReq.Params.Message.Parts[0].Text
		reply := replyText
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"artifactUpdate": map[string]any{
				"taskId":    "prime-compact-1",
				"contextId": rpcReq.Params.Message.ContextID,
				"lastChunk": true,
				"artifact": map[string]any{
					"artifactId": "compact-art",
					"parts":      []map[string]any{{"text": reply}},
				},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"statusUpdate": map[string]any{
				"taskId":    "prime-compact-1",
				"contextId": rpcReq.Params.Message.ContextID,
				"status":    map[string]any{"state": "TASK_STATE_COMPLETED"},
			},
		})
	}))
	defer backend.Close()

	env := startTestHarness(t, backend.URL, "tok")
	_, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-compact",
		ModelRoute:       "gpt-5-fixture",
		GatewayBaseUrl:   "http://guild-gateway.example.test/v1",
		MaxContextTokens: 200000,
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// 1. Confirmed compaction.
	stream, err := env.client.RunTurn(t.Context())
	if err != nil {
		t.Fatalf("RunTurn compact: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{
				TurnId:  "compact-1",
				Command: "/compact",
			},
		},
	})
	var (
		gotCompactingPhase bool
		gotOccupancy       *harnesspb.ContextOccupancy
		gotCompaction      *harnesspb.CompactionCompleted
		gotDone            *harnesspb.TurnCompleted
	)
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv compact: %v", err)
		}
		switch ev := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_PhaseChanged:
			if ev.PhaseChanged.GetPhase() == harnesspb.TurnPhase_TURN_PHASE_COMPACTING {
				gotCompactingPhase = true
			}
		case *harnesspb.ServerFrame_ContextOccupancy:
			gotOccupancy = ev.ContextOccupancy
		case *harnesspb.ServerFrame_CompactionCompleted:
			gotCompaction = ev.CompactionCompleted
		case *harnesspb.ServerFrame_TurnCompleted:
			gotDone = ev.TurnCompleted
		}
	}

	mu.Lock()
	gotCmd := receivedText
	mu.Unlock()
	if gotCmd != "/compact" {
		t.Fatalf("backend received %q, want literal /compact", gotCmd)
	}
	if !gotCompactingPhase {
		t.Fatal("expected TURN_PHASE_COMPACTING")
	}
	if gotCompaction == nil || !gotCompaction.GetCompacted() || gotCompaction.GetTokensBefore() != 12400 || gotCompaction.GetTokensAfter() != 1800 {
		t.Fatalf("unexpected CompactionCompleted: %+v", gotCompaction)
	}
	if gotOccupancy == nil || gotOccupancy.GetOccupiedTokens() != 1800 || gotOccupancy.GetContextLimit() != 200000 {
		t.Fatalf("unexpected post-compaction ContextOccupancy: %+v", gotOccupancy)
	}
	if gotDone == nil || gotDone.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("unexpected TurnCompleted: %+v", gotDone)
	}

	// 2. Unconfirmed ("Nothing to compact") must emit compacted=false.
	mu.Lock()
	replyText = "Nothing to compact yet."
	mu.Unlock()

	stream2, err := env.client.RunTurn(t.Context())
	if err != nil {
		t.Fatalf("RunTurn compact 2: %v", err)
	}
	_ = stream2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{
				TurnId: "compact-2",
			},
		},
	})
	var gotCompaction2 *harnesspb.CompactionCompleted
	for {
		f, err := stream2.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv compact 2: %v", err)
		}
		if c := f.GetCompactionCompleted(); c != nil {
			gotCompaction2 = c
		}
	}
	if gotCompaction2 == nil || gotCompaction2.GetCompacted() || gotCompaction2.GetReason() == "" {
		t.Fatalf("expected compacted=false with reason, got %+v", gotCompaction2)
	}
}

func TestCancelTurnPropagatesCancelTask(t *testing.T) {
	const primeTaskID = "prime-cancel-task-1"
	streamStarted := make(chan struct{})
	cancelReceived := make(chan string, 1)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		switch rpcReq.Method {
		case "SendStreamingMessage":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"task": map[string]any{
					"id":        primeTaskID,
					"contextId": "sess-cancel",
					"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
				},
			})
			writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
				"statusUpdate": map[string]any{
					"taskId":    primeTaskID,
					"contextId": "sess-cancel",
					"status":    map[string]any{"state": "TASK_STATE_WORKING"},
				},
			})
			close(streamStarted)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "CancelTask":
			id, _ := rpcReq.Params["id"].(string)
			select {
			case cancelReceived <- id:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result": map[string]any{
					"id":     id,
					"status": map[string]any{"state": "TASK_STATE_CANCELED"},
				},
			})
		}
	}))
	defer backend.Close()

	env := startTestHarness(t, backend.URL, "tok")
	_, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-cancel",
		ModelRoute:     "gpt-5-fixture",
		GatewayBaseUrl: "http://guild-gateway.example.test/v1",
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(t.Context())
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-cancel-1",
				UserText: "long task",
			},
		},
	})

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for backend stream to start")
	}

	// Drain until WORKING is observed so primeTaskID is guaranteed recorded.
	for {
		f, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv before cancel: %v", err)
		}
		if ph := f.GetPhaseChanged(); ph != nil && ph.GetPhase() == harnesspb.TurnPhase_TURN_PHASE_WORKING {
			break
		}
	}

	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CancelTurn{
			CancelTurn: &harnesspb.CancelTurn{
				Reason:        "member stopped turn",
				GracePeriodMs: 5000,
			},
		},
	}); err != nil {
		t.Fatalf("Send CancelTurn: %v", err)
	}

	select {
	case gotID := <-cancelReceived:
		if gotID != primeTaskID {
			t.Fatalf("CancelTask id = %q, want %q", gotID, primeTaskID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for CancelTask propagation to prime-agent")
	}

	var terminal *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv after cancel: %v", err)
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			terminal = tc
		}
	}
	if terminal == nil || terminal.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_CANCELLED {
		t.Fatalf("expected TURN_STATUS_CANCELLED, got %+v", terminal)
	}
}

func TestStreamDisconnectDoesNotCancelAndResumeStreamReplays(t *testing.T) {
	var (
		backendCalls  atomic.Int32
		cancelCalls   atomic.Int32
		releaseSecond = make(chan struct{})
	)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		if rpcReq.Method == "CancelTask" {
			cancelCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		backendCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"task": map[string]any{
				"id":        "prime-resume-1",
				"contextId": "sess-resume",
				"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"statusUpdate": map[string]any{
				"taskId":    "prime-resume-1",
				"contextId": "sess-resume",
				"status":    map[string]any{"state": "TASK_STATE_WORKING"},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"artifactUpdate": map[string]any{
				"taskId":    "prime-resume-1",
				"contextId": "sess-resume",
				"append":    true,
				"artifact": map[string]any{
					"artifactId": "art-resume",
					"parts":      []map[string]any{{"text": "Part 1. "}},
				},
			},
		})

		<-releaseSecond

		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"artifactUpdate": map[string]any{
				"taskId":    "prime-resume-1",
				"contextId": "sess-resume",
				"append":    true,
				"lastChunk": true,
				"artifact": map[string]any{
					"artifactId": "art-resume",
					"parts":      []map[string]any{{"text": "Part 2."}},
				},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"statusUpdate": map[string]any{
				"taskId":    "prime-resume-1",
				"contextId": "sess-resume",
				"status":    map[string]any{"state": "TASK_STATE_COMPLETED"},
			},
		})
	}))
	defer backend.Close()

	env := startTestHarness(t, backend.URL, "tok")
	_, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-resume",
		ModelRoute:     "gpt-5-fixture",
		GatewayBaseUrl: "http://guild-gateway.example.test/v1",
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Open RunTurn and read through the first TextDelta, then drop the stream!
	streamCtx, cancelStream := context.WithCancel(t.Context())
	stream, err := env.client.RunTurn(streamCtx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-resume-1",
				UserText: "hello",
			},
		},
	})

	var lastSeq uint64
	for {
		f, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv initial: %v", err)
		}
		lastSeq = f.GetSeq()
		if td := f.GetTextDelta(); td != nil && td.GetDelta() == "Part 1. " {
			break
		}
	}

	// Simulate abrupt transport disconnect: MUST NOT cancel the turn!
	cancelStream()
	close(releaseSecond)

	// Reconnect via ResumeStream(after_seq = lastSeq) and verify exact tail replay.
	resumeStream, err := env.client.ResumeStream(t.Context(), &harnesspb.ResumeStreamRequest{
		SessionId: "sess-resume",
		TurnId:    "turn-resume-1",
		AfterSeq:  lastSeq,
	})
	if err != nil {
		t.Fatalf("ResumeStream: %v", err)
	}

	var replayed []*harnesspb.ServerFrame
	for {
		f, err := resumeStream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("ResumeStream Recv: %v", err)
		}
		if f.GetSeq() <= lastSeq {
			t.Fatalf("replayed duplicate seq %d <= %d", f.GetSeq(), lastSeq)
		}
		replayed = append(replayed, f)
	}

	if cancelCalls.Load() != 0 {
		t.Fatalf("stream disconnect must NOT cancel prime-agent task, got %d CancelTask calls", cancelCalls.Load())
	}
	var gotPart2 bool
	var gotCompleted *harnesspb.TurnCompleted
	for _, f := range replayed {
		if td := f.GetTextDelta(); td != nil && td.GetDelta() == "Part 2." {
			gotPart2 = true
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			gotCompleted = tc
		}
	}
	if !gotPart2 {
		t.Fatalf("expected replayed 'Part 2.' TextDelta, got %+v", replayed)
	}
	if gotCompleted == nil || gotCompleted.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || gotCompleted.GetFinalText() != "Part 1. Part 2." {
		t.Fatalf("unexpected TurnCompleted on ResumeStream: %+v", gotCompleted)
	}

	// Reconnecting via RunTurn with the same turn_id and resume_after_seq must NOT re-execute!
	reattach, err := env.client.RunTurn(t.Context())
	if err != nil {
		t.Fatalf("RunTurn reattach: %v", err)
	}
	_ = reattach.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:         "turn-resume-1",
				UserText:       "hello",
				ResumeAfterSeq: lastSeq,
			},
		},
	})
	var reattachCount int
	for {
		f, err := reattach.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reattach Recv: %v", err)
		}
		if f.GetSeq() <= lastSeq {
			t.Fatalf("reattach replayed seq %d <= %d", f.GetSeq(), lastSeq)
		}
		reattachCount++
	}
	if reattachCount != len(replayed) {
		t.Fatalf("reattach replayed %d frames, want %d", reattachCount, len(replayed))
	}
	if backendCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 backend execution for idempotent turn_id, got %d", backendCalls.Load())
	}
}

func TestPrimeTruncatedWorkingStreamRequiresTerminalState(t *testing.T) {
	var getTaskState atomic.Value
	getTaskState.Store("TASK_STATE_WORKING")
	var getTaskCalls atomic.Int32

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/agent-card.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"prime-agent"}`))
			return
		}
		var rpcReq struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		if rpcReq.Method == "GetTask" {
			getTaskCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result": map[string]any{
					"id":        "prime-trunc-1",
					"contextId": "sess-trunc",
					"status": map[string]any{
						"state": getTaskState.Load().(string),
					},
				},
			})
			return
		}

		// SendStreamingMessage: emit WORKING + partial artifact text, then EOF cleanly with NO terminal status frame.
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"task": map[string]any{
				"id":        "prime-trunc-1",
				"contextId": "sess-trunc",
				"status":    map[string]any{"state": "TASK_STATE_SUBMITTED"},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"statusUpdate": map[string]any{
				"taskId":    "prime-trunc-1",
				"contextId": "sess-trunc",
				"status":    map[string]any{"state": "TASK_STATE_WORKING"},
			},
		})
		writeA2ASSE(w, flusher, rpcReq.ID, map[string]any{
			"artifactUpdate": map[string]any{
				"taskId":    "prime-trunc-1",
				"contextId": "sess-trunc",
				"append":    true,
				"artifact": map[string]any{
					"artifactId": "art-trunc",
					"parts":      []map[string]any{{"text": "partial answer"}},
				},
			},
		})
	}))
	defer backend.Close()

	env := startTestHarness(t, backend.URL, "tok")
	if _, err := env.client.ConfigureSession(t.Context(), &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-trunc",
		ModelRoute:     "gpt-5-fixture",
		GatewayBaseUrl: "http://guild-gateway.example.test/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	runOne := func(turnID string) *harnesspb.TurnCompleted {
		t.Helper()
		stream, err := env.client.RunTurn(t.Context())
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", turnID, err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:   turnID,
					UserText: "do work",
				},
			},
		}); err != nil {
			t.Fatalf("Send(%s): %v", turnID, err)
		}
		var completed *harnesspb.TurnCompleted
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv(%s): %v", turnID, err)
			}
			if tc := f.GetTurnCompleted(); tc != nil {
				completed = tc
			}
		}
		return completed
	}

	// 1. Stream ends after TASK_STATE_WORKING and GetTask also reports WORKING -> MUST fail closed!
	tc1 := runOne("turn-trunc-fail")
	if tc1 == nil || tc1.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED || tc1.GetErrorCode() != "stream_closed_before_completion" {
		t.Fatalf("expected TURN_STATUS_FAILED (stream_closed_before_completion) when stream ends non-terminal, got %+v", tc1)
	}
	if getTaskCalls.Load() != 1 {
		t.Fatalf("expected 1 GetTask reconciliation call, got %d", getTaskCalls.Load())
	}

	// 2. Stream ends after TASK_STATE_WORKING, but GetTask confirms TASK_STATE_COMPLETED -> succeeds!
	getTaskState.Store("TASK_STATE_COMPLETED")
	tc2 := runOne("turn-trunc-reconciled")
	if tc2 == nil || tc2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || tc2.GetFinalText() != "partial answer" {
		t.Fatalf("expected TURN_STATUS_COMPLETED when GetTask confirms terminal completion, got %+v", tc2)
	}
	if getTaskCalls.Load() != 2 {
		t.Fatalf("expected 2 GetTask reconciliation calls, got %d", getTaskCalls.Load())
	}
}

func TestModelProxyParsesUsageBeyond512KiBSSEStream(t *testing.T) {
	// Build >640 KiB of SSE delta padding followed by a terminal usage chunk so any
	// fixed 512 KiB prefix buffer would truncate and miss the usage event.
	chunkText := strings.Repeat("x", 1024)
	buildLargeOpenAISSE := func() string {
		var sb strings.Builder
		for i := 0; i < 640; i++ {
			sb.WriteString(`data: {"id":"cmpl-1","model":"gpt-5","choices":[{"index":0,"delta":{"content":"`)
			sb.WriteString(chunkText)
			sb.WriteString(`"}}]}` + "\n\n")
		}
		sb.WriteString(`data: {"id":"cmpl-1","model":"gpt-5","choices":[],"usage":{"prompt_tokens":4321,"completion_tokens":987,"prompt_tokens_details":{"cached_tokens":200},"completion_tokens_details":{"reasoning_tokens":150}}}` + "\n\n")
		sb.WriteString("data: [DONE]\n\n")
		return sb.String()
	}
	buildLargeAnthropicSSE := func() string {
		var sb strings.Builder
		sb.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-fixture\",\"usage\":{\"input_tokens\":3000,\"cache_read_input_tokens\":400,\"output_tokens\":10}}}\n\n")
		for i := 0; i < 640; i++ {
			sb.WriteString(`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"`)
			sb.WriteString(chunkText)
			sb.WriteString(`"}}` + "\n\n")
		}
		sb.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":777}}\n\n")
		sb.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		return sb.String()
	}

	largeOpenAI := buildLargeOpenAISSE()
	largeAnthropic := buildLargeAnthropicSSE()
	if len(largeOpenAI) <= maxUsageCaptureBytes || len(largeAnthropic) <= maxUsageCaptureBytes {
		t.Fatalf("test fixtures must exceed maxUsageCaptureBytes (%d): openai=%d anthropic=%d", maxUsageCaptureBytes, len(largeOpenAI), len(largeAnthropic))
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, largeOpenAI)
		case "/v1/chat/completions-gzip":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = io.WriteString(gz, largeOpenAI)
			_ = gz.Close()
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, largeAnthropic)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	proxy, err := newModelContextProxy(upstream.URL, "openai-completions")
	if err != nil {
		t.Fatalf("newModelContextProxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close(context.Background()) })

	t.Run("openai-completions >640KiB uncompressed SSE", func(t *testing.T) {
		var got modelUsage
		var calls atomic.Int32
		turn := &modelTurn{
			onUsage: func(u modelUsage) {
				got = u
				calls.Add(1)
			},
		}
		proxy.SetTurn(turn)
		defer proxy.ClearTurn(turn)

		req, _ := http.NewRequest(http.MethodPost, proxy.Address()+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/chat/completions: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		turn.waitInFlight()
		if len(body) != len(largeOpenAI) {
			t.Fatalf("proxied body length = %d, want %d", len(body), len(largeOpenAI))
		}
		if calls.Load() != 1 {
			t.Fatalf("expected onUsage to be called once, got %d", calls.Load())
		}
		if got.InputTokens != 4321 || got.OutputTokens != 987 || got.CachedTokens != 200 || got.ReasoningTokens != 150 || got.Model != "gpt-5" {
			t.Fatalf("unexpected usage parsed past 512KiB: %+v", got)
		}
	})

	t.Run("openai-completions >640KiB gzip SSE", func(t *testing.T) {
		var got modelUsage
		var calls atomic.Int32
		turn := &modelTurn{
			onUsage: func(u modelUsage) {
				got = u
				calls.Add(1)
			},
		}
		proxy.SetTurn(turn)
		defer proxy.ClearTurn(turn)

		req, _ := http.NewRequest(http.MethodPost, proxy.Address()+"/v1/chat/completions-gzip", strings.NewReader(`{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/chat/completions-gzip: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		turn.waitInFlight()
		if calls.Load() != 1 {
			t.Fatalf("expected onUsage to be called once for gzipped >640KiB stream, got %d", calls.Load())
		}
		if got.InputTokens != 4321 || got.OutputTokens != 987 {
			t.Fatalf("unexpected gzip usage parsed past 512KiB: %+v", got)
		}
	})

	t.Run("anthropic-messages >640KiB SSE preserves message_start input + terminal output", func(t *testing.T) {
		if err := proxy.UpdateTarget(upstream.URL, "anthropic-messages"); err != nil {
			t.Fatalf("UpdateTarget: %v", err)
		}
		var got modelUsage
		var calls atomic.Int32
		turn := &modelTurn{
			onUsage: func(u modelUsage) {
				got = u
				calls.Add(1)
			},
		}
		proxy.SetTurn(turn)
		defer proxy.ClearTurn(turn)

		req, _ := http.NewRequest(http.MethodPost, proxy.Address()+"/v1/messages", strings.NewReader(`{"model":"claude-fixture","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/messages: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		turn.waitInFlight()
		if calls.Load() != 1 {
			t.Fatalf("expected onUsage to be called once for anthropic >640KiB stream, got %d", calls.Load())
		}
		if got.InputTokens != 3400 || got.OutputTokens != 777 || got.CachedTokens != 400 || got.Model != "claude-fixture" {
			t.Fatalf("unexpected anthropic usage parsed past 512KiB: %+v", got)
		}
	})
}
