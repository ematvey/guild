package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/mcp"
)

// ============================================================================
// Test Fixtures: Real h2c gRPC Server, Mock Streaming OpenAI LLM, Mock MCP
// ============================================================================

type capturedLLMReq struct {
	Auth        string
	Traceparent string
	RunID       string
	Model       string
	Stream      bool
	Messages    []map[string]any
	Tools       []map[string]any
}

type mockLLMHandler func(w http.ResponseWriter, r *http.Request, req capturedLLMReq)

type mockLLMServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	calls    []capturedLLMReq
	handlers []mockLLMHandler
}

func newMockLLMServer(t *testing.T, handlers ...mockLLMHandler) *mockLLMServer {
	t.Helper()
	m := &mockLLMServer{handlers: handlers}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body struct {
			Model    string           `json:"model"`
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
			Tools    []map[string]any `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		capReq := capturedLLMReq{
			Auth:        r.Header.Get("Authorization"),
			Traceparent: r.Header.Get("traceparent"),
			RunID:       r.Header.Get("X-Guild-Run-Id"),
			Model:       body.Model,
			Stream:      body.Stream,
			Messages:    body.Messages,
			Tools:       body.Tools,
		}
		m.mu.Lock()
		idx := len(m.calls)
		m.calls = append(m.calls, capReq)
		var h mockLLMHandler
		if idx < len(m.handlers) {
			h = m.handlers[idx]
		}
		m.mu.Unlock()

		if h == nil {
			http.Error(w, fmt.Sprintf("no mock handler for LLM call #%d", idx), http.StatusInternalServerError)
			return
		}
		h(w, r, capReq)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockLLMServer) setHandlers(handlers ...mockLLMHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handlers = handlers
	m.calls = nil
}

func (m *mockLLMServer) getCalls() []capturedLLMReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]capturedLLMReq, len(m.calls))
	copy(cp, m.calls)
	return cp
}

func writeSSEEvent(w http.ResponseWriter, payload any) {
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func writeSSEDone(w http.ResponseWriter) {
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func sseTextResponse(model, thinking, text string, promptTok, compTok, reasonTok int64) mockLLMHandler {
	return func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if thinking != "" {
			writeSSEEvent(w, map[string]any{
				"model": model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"reasoning_content": thinking},
				}},
			})
		}
		if text != "" {
			mid := len(text) / 2
			if mid > 0 {
				writeSSEEvent(w, map[string]any{
					"model": model,
					"choices": []map[string]any{{
						"index": 0,
						"delta": map[string]any{"content": text[:mid]},
					}},
				})
				writeSSEEvent(w, map[string]any{
					"model": model,
					"choices": []map[string]any{{
						"index": 0,
						"delta": map[string]any{"content": text[mid:]},
					}},
				})
			} else {
				writeSSEEvent(w, map[string]any{
					"model": model,
					"choices": []map[string]any{{
						"index": 0,
						"delta": map[string]any{"content": text},
					}},
				})
			}
		}
		writeSSEEvent(w, map[string]any{
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "stop",
			}},
		})
		writeSSEEvent(w, map[string]any{
			"model":   model,
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     promptTok,
				"completion_tokens": compTok,
				"total_tokens":      promptTok + compTok,
				"completion_tokens_details": map[string]any{
					"reasoning_tokens": reasonTok,
				},
			},
		})
		writeSSEDone(w)
	}
}

func sseToolCallResponse(model, thinking, commentary string, calls []LLMToolCall, promptTok, compTok int64) mockLLMHandler {
	return func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if thinking != "" {
			writeSSEEvent(w, map[string]any{
				"model": model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"reasoning": thinking},
				}},
			})
		}
		if commentary != "" {
			writeSSEEvent(w, map[string]any{
				"model": model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"content": commentary},
				}},
			})
		}
		for idx, tc := range calls {
			args := tc.Function.Arguments
			half := len(args) / 2
			writeSSEEvent(w, map[string]any{
				"model": model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": idx,
							"id":    tc.ID,
							"type":  "function",
							"function": map[string]any{
								"name":      tc.Function.Name,
								"arguments": args[:half],
							},
						}},
					},
				}},
			})
			writeSSEEvent(w, map[string]any{
				"model": model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": idx,
							"function": map[string]any{
								"arguments": args[half:],
							},
						}},
					},
				}},
			})
		}
		writeSSEEvent(w, map[string]any{
			"model": model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "tool_calls",
			}},
		})
		writeSSEEvent(w, map[string]any{
			"model":   model,
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     promptTok,
				"completion_tokens": compTok,
				"total_tokens":      promptTok + compTok,
			},
		})
		writeSSEDone(w)
	}
}

type mockMCPCall struct {
	Auth        string
	Traceparent string
	Name        string
	Args        map[string]any
}

type mockMCPServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls []mockMCPCall
}

func newMockMCPServer(t *testing.T, tools []mcp.Tool, onCall func(name string, args map[string]any) (string, bool)) *mockMCPServer {
	t.Helper()
	m := &mockMCPServer{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "mcp-test-session")

		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": mcp.ProtocolVersion,
				"serverInfo":      map[string]any{"name": "mock-mcp", "version": "1.0.0"},
			}
		case "tools/list":
			result = map[string]any{"tools": tools}
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			m.mu.Lock()
			m.calls = append(m.calls, mockMCPCall{
				Auth:        r.Header.Get("Authorization"),
				Traceparent: r.Header.Get("traceparent"),
				Name:        p.Name,
				Args:        p.Arguments,
			})
			m.mu.Unlock()
			text, isErr := onCall(p.Name, p.Arguments)
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": text}},
				"isError": isErr,
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockMCPServer) getCalls() []mockMCPCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]mockMCPCall, len(m.calls))
	copy(cp, m.calls)
	return cp
}

type harnessTestEnv struct {
	srv       *HarnessServer
	grpcSrv   *grpc.Server
	client    harnesspb.HarnessServiceClient
	healthURL string
	dataDir   string
	close     func()
}

func startTestHarness(t *testing.T, dataDir string, ctxWindow int32) *harnessTestEnv {
	t.Helper()
	return startTestHarnessWithThreshold(t, dataDir, ctxWindow, 0)
}

func startTestHarnessWithThreshold(t *testing.T, dataDir string, ctxWindow int32, deferThreshold int) *harnessTestEnv {
	t.Helper()
	if dataDir == "" {
		dataDir = t.TempDir()
	}
	srv := NewHarnessServer(ServerConfig{
		HarnessID:            "general",
		Version:              "0.9.0-test",
		DataDir:              dataDir,
		DefaultContextWindow: ctxWindow,
		DeferToolsThreshold:  deferThreshold,
		AuthHeader:           "placeholder",
	})
	grpcLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen grpc: %v", err)
	}
	grpcSrv := newGRPCServer(srv)
	go func() {
		_ = grpcSrv.Serve(grpcLis)
	}()

	healthSrv := httptest.NewServer(newHealthHandler(srv))

	conn, err := grpc.NewClient(grpcLis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		grpcSrv.Stop()
		healthSrv.Close()
		t.Fatalf("dial grpc: %v", err)
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = conn.Close()
			srv.Shutdown(2 * time.Second)
			grpcSrv.Stop()
			healthSrv.Close()
		})
	}
	t.Cleanup(cleanup)

	return &harnessTestEnv{
		srv:       srv,
		grpcSrv:   grpcSrv,
		client:    harnesspb.NewHarnessServiceClient(conn),
		healthURL: healthSrv.URL,
		dataDir:   dataDir,
		close:     cleanup,
	}
}

func checkReadyz(t *testing.T, healthURL string) (ready bool, harnessID string, configured bool) {
	t.Helper()
	resp, err := http.Get(healthURL + "/readyz")
	if err != nil {
		t.Fatalf("GET /readyz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /readyz, got %d", resp.StatusCode)
	}
	var body struct {
		Ready      bool   `json:"ready"`
		HarnessID  string `json:"harness_id"`
		Configured bool   `json:"configured"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /readyz: %v", err)
	}
	return body.Ready, body.HarnessID, body.Configured
}

func assertMonotonicSeq(t *testing.T, frames []*harnesspb.ServerFrame, startAfter uint64) {
	t.Helper()
	expected := startAfter + 1
	for _, f := range frames {
		if f.GetSeq() != expected {
			t.Fatalf("expected strictly monotonic seq %d, got %d (event=%T)", expected, f.GetSeq(), f.GetEvent())
		}
		expected++
	}
}

// ============================================================================
// 1. Capabilities, ConfigureSession, /readyz, and Unconfigured Precondition
// ============================================================================

func TestCapabilitiesConfigureAndReadyz(t *testing.T) {
	env := startTestHarness(t, "", 200000)

	ready, hid, configured := checkReadyz(t, env.healthURL)
	if !ready || hid != "general" || configured {
		t.Fatalf("unexpected pre-config /readyz: ready=%v id=%q configured=%v", ready, hid, configured)
	}

	ctx := context.Background()
	caps, err := env.client.GetCapabilities(ctx, &harnesspb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if caps.GetHarnessId() != "general" ||
		!caps.GetSupportsThinking() ||
		!caps.GetSupportsCompaction() ||
		caps.GetCompactionCommand() != "/compact" ||
		!caps.GetSupportsSteering() ||
		!caps.GetSupportsApprovals() ||
		!caps.GetSupportsAskUser() ||
		!caps.GetSupportsSubagents() ||
		caps.GetContextWindowTokens() != 200000 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	// RunTurn before ConfigureSession MUST fail with FailedPrecondition(session_not_configured).
	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("open RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "t-unconfigured", UserText: "hi"},
		},
	}); err != nil {
		t.Fatalf("send StartTurn: %v", err)
	}
	_, err = stream.Recv()
	st, _ := status.FromError(err)
	if st.Code() != codes.FailedPrecondition || !strings.Contains(st.Message(), "session_not_configured") {
		t.Fatalf("expected FailedPrecondition session_not_configured, got %v", err)
	}

	cfgResp, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-1",
		ThreadId:         "thread-1",
		OrgId:            "org-1",
		BaseSystemPrompt: "Base prompt\n{{GUILD_INSTRUCTIONS}}",
		ModelRoute:       "gpt-test",
		GatewayBaseUrl:   "http://127.0.0.1:9999/v1",
		MaxContextTokens: 64000,
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}
	if !cfgResp.GetOk() || cfgResp.GetResumedExistingState() {
		t.Fatalf("unexpected ConfigureSessionResponse: %+v", cfgResp)
	}
	if cfgResp.GetCapabilities().GetContextWindowTokens() != 64000 {
		t.Fatalf("expected updated context window 64000, got %d", cfgResp.GetCapabilities().GetContextWindowTokens())
	}

	ready, hid, configured = checkReadyz(t, env.healthURL)
	if !ready || hid != "general" || !configured {
		t.Fatalf("unexpected post-config /readyz: ready=%v id=%q configured=%v", ready, hid, configured)
	}
}

// ============================================================================
// 2. Multi-Turn Streaming, Thinking, StepCommit, MCP Tools, Instructions, Attachments
// ============================================================================

func TestMultiTurnStreamingMCPAndInstructions(t *testing.T) {
	hostedFileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "placeholder" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hosted-secret-notes: alpha-42"))
	}))
	defer hostedFileSrv.Close()

	// Two MCP servers that BOTH expose "lookup" to verify clean collision namespacing!
	mcpA := newMockMCPServer(t, []mcp.Tool{
		{
			Name:        "lookup",
			Description: "Lookup item in alpha store",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}`),
		},
		{
			Name:        "ignored_tool",
			Description: "Filtered out by allowed_tools",
		},
	}, func(name string, args map[string]any) (string, bool) {
		return fmt.Sprintf("alpha:%v", args["key"]), false
	})
	mcpB := newMockMCPServer(t, []mcp.Tool{
		{
			Name:        "lookup",
			Description: "Lookup item in beta store",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}}}`),
		},
	}, func(name string, args map[string]any) (string, bool) {
		return fmt.Sprintf("beta:%v", args["key"]), false
	})

	llm := newMockLLMServer(t,
		// Turn 1, Step 1: thinking + commentary + call namespaced alpha__lookup
		sseToolCallResponse(
			"test-model",
			"Let me check alpha store first.",
			"Checking alpha store...",
			[]LLMToolCall{{
				ID:       "call-1",
				Type:     "function",
				Function: LLMFunctionCall{Name: "alpha__lookup", Arguments: `{"key":"status"}`},
			}},
			120, 45,
		),
		// Turn 1, Step 2: final answer
		sseTextResponse("test-model", "Got alpha:status.", "The status is alpha:status.", 210, 30, 12),
		// Turn 2: verifies base_system_prompt was NOT mutated and history preserved
		sseTextResponse("test-model", "", "Second turn complete.", 260, 15, 0),
	)

	env := startTestHarness(t, "", 128000)
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"))

	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-multi",
		BaseSystemPrompt: "You are helpful.\n\n{{GUILD_INSTRUCTIONS}}\n\nStay concise.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		MaxContextTokens: 128000,
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "alpha", Url: mcpA.srv.URL, AllowedTools: []string{"lookup"}},
			{Name: "beta", Url: mcpB.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Execute Turn 1 with dynamic instructions + inline & hosted attachments.
	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:           "turn-1",
				UserText:         "Check status",
				TurnInstructions: "RECALLED_MEMORY: deploy window is Friday",
				Attachments: []*harnesspb.Attachment{
					{
						AttachmentId: "att-1",
						Filename:     "note.txt",
						ContentType:  "text/plain",
						Modality:     harnesspb.AttachmentModality_ATTACHMENT_MODALITY_TEXT,
						InlineData:   []byte("inline-hint: green"),
					},
					{
						AttachmentId: "att-2",
						Filename:     "hosted.txt",
						ContentType:  "text/plain",
						Modality:     harnesspb.AttachmentModality_ATTACHMENT_MODALITY_TEXT,
						DownloadUrl:  hostedFileSrv.URL + "/hosted.txt",
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("send StartTurn: %v", err)
	}
	_ = stream.CloseSend()

	var frames []*harnesspb.ServerFrame
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		frames = append(frames, f)
	}

	assertMonotonicSeq(t, frames, 0)

	var (
		gotThinking    strings.Builder
		gotText        strings.Builder
		stepCommitSeq  uint64
		toolStartedSeq uint64
		toolCompleted  *harnesspb.ToolCallCompleted
		usageReports   int
		occupancies    []*harnesspb.ContextOccupancy
		completed      *harnesspb.TurnCompleted
	)
	for _, f := range frames {
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_ThinkingDelta:
			gotThinking.WriteString(e.ThinkingDelta.GetDelta())
		case *harnesspb.ServerFrame_TextDelta:
			gotText.WriteString(e.TextDelta.GetDelta())
		case *harnesspb.ServerFrame_StepCommit:
			stepCommitSeq = f.GetSeq()
		case *harnesspb.ServerFrame_ToolCallStarted:
			toolStartedSeq = f.GetSeq()
			if e.ToolCallStarted.GetServerName() != "alpha" || e.ToolCallStarted.GetToolName() != "lookup" {
				t.Fatalf("unexpected tool started: %+v", e.ToolCallStarted)
			}
		case *harnesspb.ServerFrame_ToolCallCompleted:
			toolCompleted = e.ToolCallCompleted
		case *harnesspb.ServerFrame_UsageReport:
			usageReports++
		case *harnesspb.ServerFrame_ContextOccupancy:
			occupancies = append(occupancies, e.ContextOccupancy)
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}

	if stepCommitSeq == 0 || toolStartedSeq == 0 || stepCommitSeq >= toolStartedSeq {
		t.Fatalf("expected StepCommit before ToolCallStarted (stepCommit=%d, toolStarted=%d)", stepCommitSeq, toolStartedSeq)
	}
	if !strings.Contains(gotThinking.String(), "Let me check alpha store first.") {
		t.Fatalf("missing thinking delta, got %q", gotThinking.String())
	}
	if toolCompleted == nil || toolCompleted.GetIsError() || toolCompleted.GetResultSummary() != "alpha:status" {
		t.Fatalf("unexpected tool completion: %+v", toolCompleted)
	}
	if usageReports != 2 || len(occupancies) != 2 {
		t.Fatalf("expected 2 usage reports and 2 context occupancies, got %d / %d", usageReports, len(occupancies))
	}
	if occupancies[1].GetOccupiedTokens() != 240 || occupancies[1].GetContextLimit() != 128000 {
		t.Fatalf("unexpected final occupancy: %+v", occupancies[1])
	}
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || completed.GetFinalText() != "The status is alpha:status." {
		t.Fatalf("unexpected turn completion: %+v", completed)
	}

	// Verify MCP auth header, traceparent, and tool call args.
	mcpCalls := mcpA.getCalls()
	if len(mcpCalls) != 1 || mcpCalls[0].Auth != "placeholder" || mcpCalls[0].Traceparent == "" {
		t.Fatalf("unexpected MCP call metadata: %+v", mcpCalls)
	}

	// Execute Turn 2 with empty turn_instructions and confirm {{GUILD_INSTRUCTIONS}} is stripped cleanly.
	stream2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn 2: %v", err)
	}
	if err := stream2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-2",
				UserText: "Follow up",
			},
		},
	}); err != nil {
		t.Fatalf("send turn 2: %v", err)
	}
	_ = stream2.CloseSend()
	for {
		_, err := stream2.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv turn 2: %v", err)
		}
	}

	llmCalls := llm.getCalls()
	if len(llmCalls) != 3 {
		t.Fatalf("expected 3 LLM calls, got %d", len(llmCalls))
	}
	if llmCalls[0].Auth != "placeholder" || llmCalls[0].Traceparent == "" || llmCalls[0].RunID != "turn-1" {
		t.Fatalf("expected auth, traceparent & X-Guild-Run-Id=turn-1 on LLM call: %+v", llmCalls[0])
	}
	// Check turn 1 system prompt has instructions and user msg has both attachments.
	sys1, _ := llmCalls[0].Messages[0]["content"].(string)
	if !strings.Contains(sys1, "RECALLED_MEMORY: deploy window is Friday") || strings.Contains(sys1, "{{GUILD_INSTRUCTIONS}}") {
		t.Fatalf("unexpected turn 1 system prompt: %q", sys1)
	}
	user1, _ := llmCalls[0].Messages[1]["content"].(string)
	if !strings.Contains(user1, "inline-hint: green") || !strings.Contains(user1, "hosted-secret-notes: alpha-42") {
		t.Fatalf("expected attachments in turn 1 user message, got: %q", user1)
	}
	// Check filtered tool was excluded and colliding tools namespaced.
	toolNames := make(map[string]bool)
	for _, td := range llmCalls[0].Tools {
		fn, _ := td["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok {
			toolNames[name] = true
		}
	}
	if !toolNames["alpha__lookup"] || !toolNames["beta__lookup"] || toolNames["ignored_tool"] {
		t.Fatalf("unexpected exposed tools: %+v", toolNames)
	}

	// Check turn 2 system prompt does NOT leak turn 1 instructions or placeholder.
	sys2, _ := llmCalls[2].Messages[0]["content"].(string)
	if strings.Contains(sys2, "RECALLED_MEMORY") || strings.Contains(sys2, "{{GUILD_INSTRUCTIONS}}") {
		t.Fatalf("turn 2 system prompt leaked instructions or placeholder: %q", sys2)
	}
}

// ============================================================================
// 3. HITL Approvals (Approved with Modified Args AND Denied)
// ============================================================================

func TestHITLApprovalsModifiedAndDenied(t *testing.T) {
	mcpSrv := newMockMCPServer(t, []mcp.Tool{
		{
			Name:        "deploy_release",
			Description: "Deploy a release tag",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"env":{"type":"string"},"tag":{"type":"string"}}}`),
		},
	}, func(name string, args map[string]any) (string, bool) {
		return fmt.Sprintf("deployed %v to %v", args["tag"], args["env"]), false
	})

	llm := newMockLLMServer(t,
		// Step 1: call deploy_release twice: first will be approved with modified args, second denied.
		sseToolCallResponse("test-model", "", "Deploying now.", []LLMToolCall{
			{ID: "call-approve", Type: "function", Function: LLMFunctionCall{Name: "deploy_release", Arguments: `{"env":"prod","tag":"v1.0"}`}},
			{ID: "call-deny", Type: "function", Function: LLMFunctionCall{Name: "deploy_release", Arguments: `{"env":"prod","tag":"v2.0"}`}},
		}, 100, 30),
		sseTextResponse("test-model", "", "First deployed to staging; second was denied.", 180, 20, 0),
	)

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-hitl",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{{
			Name:                  "ops",
			Url:                   mcpSrv.srv.URL,
			ApprovalRequiredTools: []string{"deploy_release"},
		}},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-hitl", UserText: "Deploy releases"},
		},
	}); err != nil {
		t.Fatalf("send StartTurn: %v", err)
	}

	var toolResults []*harnesspb.ToolCallCompleted
	var approvalCount int
	var completed *harnesspb.TurnCompleted

	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_ApprovalRequest:
			approvalCount++
			req := e.ApprovalRequest
			if req.GetCallId() == "call-approve" {
				if err := stream.Send(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_ApprovalDecision{
						ApprovalDecision: &harnesspb.ApprovalDecision{
							ApprovalId:       req.GetApprovalId(),
							Approved:         true,
							ModifiedArgsJson: `{"env":"staging","tag":"v1.0"}`,
						},
					},
				}); err != nil {
					t.Fatalf("send approve: %v", err)
				}
			} else {
				if err := stream.Send(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_ApprovalDecision{
						ApprovalDecision: &harnesspb.ApprovalDecision{
							ApprovalId: req.GetApprovalId(),
							Approved:   false,
							Reason:     "prod freeze active",
						},
					},
				}); err != nil {
					t.Fatalf("send deny: %v", err)
				}
			}
		case *harnesspb.ServerFrame_ToolCallCompleted:
			toolResults = append(toolResults, e.ToolCallCompleted)
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}
	_ = stream.CloseSend()

	if approvalCount != 2 {
		t.Fatalf("expected 2 approval requests, got %d", approvalCount)
	}
	calls := mcpSrv.getCalls()
	if len(calls) != 1 || calls[0].Args["env"] != "staging" || calls[0].Args["tag"] != "v1.0" {
		t.Fatalf("expected exactly 1 MCP call with modified staging args, got: %+v", calls)
	}
	if len(toolResults) != 2 {
		t.Fatalf("expected 2 ToolCallCompleted frames, got %d", len(toolResults))
	}
	if toolResults[0].GetIsError() || toolResults[0].GetResultSummary() != "deployed v1.0 to staging" {
		t.Fatalf("unexpected approved tool result: %+v", toolResults[0])
	}
	if !toolResults[1].GetIsError() || !strings.Contains(toolResults[1].GetResultSummary(), "prod freeze active") {
		t.Fatalf("unexpected denied tool result: %+v", toolResults[1])
	}
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("unexpected completion: %+v", completed)
	}
}

// ============================================================================
// 4. Built-in ask_user Tool
// ============================================================================

func TestAskUserTool(t *testing.T) {
	llm := newMockLLMServer(t,
		sseToolCallResponse("test-model", "", "Need clarification.", []LLMToolCall{{
			ID:   "call-ask",
			Type: "function",
			Function: LLMFunctionCall{
				Name:      "ask_user",
				Arguments: `{"questions":[{"key":"region","header":"Region","prompt":"Which region?","options":[{"label":"us-east"},{"label":"eu-west"}]}]}`,
			},
		}}, 80, 25),
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			// Confirm tool result containing user's answer reached the LLM!
			last := req.Messages[len(req.Messages)-1]
			content, _ := last["content"].(string)
			if !strings.Contains(content, "eu-west") {
				http.Error(w, "missing user answer in tool result: "+content, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "Deploying to eu-west.", 140, 15, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-ask",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-ask", UserText: "Deploy app"},
		},
	}); err != nil {
		t.Fatalf("send StartTurn: %v", err)
	}

	var asked bool
	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_AskUserRequest:
			asked = true
			if len(e.AskUserRequest.GetQuestions()) != 1 || e.AskUserRequest.GetQuestions()[0].GetKey() != "region" {
				t.Fatalf("unexpected AskUserRequest: %+v", e.AskUserRequest)
			}
			if err := stream.Send(&harnesspb.ClientFrame{
				Frame: &harnesspb.ClientFrame_AskUserResponse{
					AskUserResponse: &harnesspb.AskUserResponse{
						QuestionId: e.AskUserRequest.GetQuestionId(),
						Answers: map[string]*harnesspb.AnswerList{
							"region": {Values: []string{"eu-west"}},
						},
					},
				},
			}); err != nil {
				t.Fatalf("send AskUserResponse: %v", err)
			}
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}
	_ = stream.CloseSend()

	if !asked {
		t.Fatal("expected AskUserRequest frame")
	}
	if completed == nil || completed.GetFinalText() != "Deploying to eu-west." {
		t.Fatalf("unexpected completion: %+v", completed)
	}
}

// ============================================================================
// 5. Subagents: Sync Mode, Async Mode + Update Injection, Steer & Cancel Subagent
// ============================================================================

func waitForPendingInjection(t *testing.T, env *harnessTestEnv, turnID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		env.srv.mu.RLock()
		turn := env.srv.turns[turnID]
		env.srv.mu.RUnlock()
		if turn != nil && turn.hasPendingInjections() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSubagentsSyncAsyncSteerAndCancel(t *testing.T) {
	step4Started := make(chan struct{})
	var envRef atomic.Pointer[harnessTestEnv]

	llm := newMockLLMServer(t,
		// Step 1: spawn a SYNC subagent
		sseToolCallResponse("test-model", "", "Delegating sync research.", []LLMToolCall{{
			ID:   "call-sub-sync",
			Type: "function",
			Function: LLMFunctionCall{
				Name:      "spawn_subagent",
				Arguments: `{"role":"Researcher","prompt":"Check API spec","mode":"sync","profile":"research","model_route":"fast-model","tool_allowlist":["search"]}`,
			},
		}}, 90, 30),
		// Step 2: verify sync result arrived, then spawn an ASYNC subagent
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			last, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(last, "API uses v2") {
				http.Error(w, "missing sync subagent output: "+last, http.StatusBadRequest)
				return
			}
			sseToolCallResponse("test-model", "", "Launching async worker.", []LLMToolCall{{
				ID:   "call-sub-async",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "spawn_subagent",
					Arguments: `{"role":"Builder","prompt":"Run tests","mode":"async"}`,
				},
			}}, 140, 25)(w, r, req)
		},
		// Step 3: steer and cancel an async subagent
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			last, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(last, `"mode":"async"`) || !strings.Contains(last, "sub-async-1") {
				http.Error(w, "missing async handle: "+last, http.StatusBadRequest)
				return
			}
			sseToolCallResponse("test-model", "", "Steering async worker.", []LLMToolCall{
				{ID: "call-steer-sub", Type: "function", Function: LLMFunctionCall{Name: "steer_subagent", Arguments: `{"subagent_run_id":"sub-async-1","text":"Focus on race tests"}`}},
				{ID: "call-cancel-sub", Type: "function", Function: LLMFunctionCall{Name: "cancel_subagent", Arguments: `{"subagent_run_id":"sub-async-1","reason":"done early"}`}},
			}, 170, 25)(w, r, req)
		},
		// Step 4: stream partial text, let client inject async SubagentUpdate while Step 4 is active
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"content": "Preliminary wrap up."},
				}},
			})
			close(step4Started)
			waitForPendingInjection(t, envRef.Load(), "turn-sub")
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				}},
			})
			writeSSEDone(w)
		},
		// Step 5: triggered at next step boundary with injected async SubagentUpdate!
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			last, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(last, "All 12 tests passed") {
				http.Error(w, "missing injected async subagent update: "+last, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "All subagent work complete: All 12 tests passed.", 240, 20, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	envRef.Store(env)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-sub",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
		SubagentPolicy: &harnesspb.SubagentPolicyHint{
			Enabled:       true,
			MaxDepth:      2,
			CurrentDepth:  0,
			MaxConcurrent: 4,
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	var sendMu sync.Mutex
	sendFrame := func(cf *harnesspb.ClientFrame) {
		sendMu.Lock()
		defer sendMu.Unlock()
		_ = stream.Send(cf)
	}
	sendFrame(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-sub", UserText: "Coordinate subagents"},
		},
	})

	go func() {
		<-step4Started
		sendFrame(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SubagentUpdate{
				SubagentUpdate: &harnesspb.SubagentUpdate{
					SubagentRunId: "sub-async-1",
					Role:          "Builder",
					Status:        harnesspb.SubagentStatus_SUBAGENT_STATUS_COMPLETED,
					Terminal:      true,
					Summary:       "Builder finished",
					FinalOutput:   "All 12 tests passed",
				},
			},
		})
	}()

	var (
		gotSyncSpawn  bool
		gotAsyncSpawn bool
		gotSteerSub   bool
		gotCancelSub  bool
		completed     *harnesspb.TurnCompleted
	)

	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_SpawnSubagentRequest:
			req := e.SpawnSubagentRequest
			if req.GetMode() == harnesspb.SubagentMode_SUBAGENT_MODE_SYNC {
				gotSyncSpawn = true
				if req.GetProfileOverride() != "research" || req.GetModelOverride() != "fast-model" {
					t.Fatalf("unexpected sync spawn overrides: %+v", req)
				}
				sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_SubagentSpawned{
						SubagentSpawned: &harnesspb.SubagentSpawned{
							RequestId:     req.GetRequestId(),
							Accepted:      true,
							SubagentRunId: "sub-sync-1",
							ChildChatId:   "chat-sync-1",
						},
					},
				})
				sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_SubagentUpdate{
						SubagentUpdate: &harnesspb.SubagentUpdate{
							SubagentRunId: "sub-sync-1",
							Role:          "Researcher",
							Status:        harnesspb.SubagentStatus_SUBAGENT_STATUS_COMPLETED,
							Terminal:      true,
							Summary:       "Found spec",
							FinalOutput:   "API uses v2",
						},
					},
				})
			} else if req.GetMode() == harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC {
				gotAsyncSpawn = true
				sendFrame(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_SubagentSpawned{
						SubagentSpawned: &harnesspb.SubagentSpawned{
							RequestId:     req.GetRequestId(),
							Accepted:      true,
							SubagentRunId: "sub-async-1",
							ChildChatId:   "chat-async-1",
						},
					},
				})
			}
		case *harnesspb.ServerFrame_SteerSubagentRequest:
			if e.SteerSubagentRequest.GetSubagentRunId() == "sub-async-1" {
				gotSteerSub = true
			}
		case *harnesspb.ServerFrame_CancelSubagentRequest:
			if e.CancelSubagentRequest.GetSubagentRunId() == "sub-async-1" {
				gotCancelSub = true
			}
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}
	_ = stream.CloseSend()

	if !gotSyncSpawn || !gotAsyncSpawn || !gotSteerSub || !gotCancelSub {
		t.Fatalf("missing subagent frames: sync=%v async=%v steer=%v cancel=%v", gotSyncSpawn, gotAsyncSpawn, gotSteerSub, gotCancelSub)
	}
	if completed == nil || !strings.Contains(completed.GetFinalText(), "All 12 tests passed") {
		t.Fatalf("unexpected completion: %+v", completed)
	}
}

// ============================================================================
// 6. Mid-Turn Steering (SteerTurn)
// ============================================================================

func TestMidTurnSteering(t *testing.T) {
	firstStepStarted := make(chan struct{})
	var envRef atomic.Pointer[harnessTestEnv]

	llm := newMockLLMServer(t,
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"content": "Initial draft."},
				}},
			})
			close(firstStepStarted)
			waitForPendingInjection(t, envRef.Load(), "turn-steer")
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				}},
			})
			writeSSEDone(w)
		},
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			last, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(last, "Use bullet points instead") {
				http.Error(w, "missing steer text: "+last, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "- Bullet 1\n- Bullet 2", 120, 20, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	envRef.Store(env)
	ctx := context.Background()
	_, _ = env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-steer",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	})

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-steer", UserText: "Summarize"},
		},
	})

	go func() {
		<-firstStepStarted
		_ = stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SteerTurn{
				SteerTurn: &harnesspb.SteerTurn{
					SteerId: "steer-1",
					Text:    "Use bullet points instead",
				},
			},
		})
	}()

	var gotAfterSteerCommit bool
	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_StepCommit:
			if e.StepCommit.GetReason() == "after_steer" {
				gotAfterSteerCommit = true
			}
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}
	_ = stream.CloseSend()

	if !gotAfterSteerCommit {
		t.Fatal("expected StepCommit with reason=after_steer")
	}
	if completed == nil || completed.GetFinalText() != "- Bullet 1\n- Bullet 2" {
		t.Fatalf("unexpected completion after steering: %+v", completed)
	}
}

// ============================================================================
// 7. Cooperative Cancellation (CancelTurn)
// ============================================================================

func TestCooperativeCancelTurn(t *testing.T) {
	llmStarted := make(chan struct{})
	var llmCancelled atomic.Bool

	llm := newMockLLMServer(t, func(w http.ResponseWriter, r *http.Request, _ capturedLLMReq) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeSSEEvent(w, map[string]any{
			"model": "test-model",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"content": "Working..."},
			}},
		})
		close(llmStarted)
		<-r.Context().Done()
		llmCancelled.Store(true)
	})

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	_, _ = env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-cancel",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	})

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-cancel", UserText: "Long task"},
		},
	})

	go func() {
		<-llmStarted
		_ = stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_CancelTurn{
				CancelTurn: &harnesspb.CancelTurn{
					Reason:        "user clicked stop",
					GracePeriodMs: 3000,
				},
			},
		})
	}()

	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		if e, ok := f.GetEvent().(*harnesspb.ServerFrame_TurnCompleted); ok {
			completed = e.TurnCompleted
		}
	}
	_ = stream.CloseSend()

	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_CANCELLED {
		t.Fatalf("expected TURN_STATUS_CANCELLED, got %+v", completed)
	}
	// Give mock HTTP server a brief moment to observe context cancellation.
	deadline := time.Now().Add(1 * time.Second)
	for !llmCancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !llmCancelled.Load() {
		t.Fatal("expected in-flight LLM HTTP request context to be cancelled")
	}
}

// ============================================================================
// 8. Manual Compaction (CompactSession)
// ============================================================================

func TestCompactSession(t *testing.T) {
	llm := newMockLLMServer(t,
		sseTextResponse("test-model", "", "We agreed to ship the new gRPC harness in v0.9 with h2c on port 80.", 2000, 500, 0),
		// Compaction summarization call
		sseTextResponse("test-model", "", "Summary: Shipping v0.9 gRPC h2c harness on port 80.", 1500, 40, 0),
		// Post-compaction turn verifies compacted summary replaced raw history
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			if len(req.Messages) != 4 { // system + compacted user + compacted assistant + new user
				http.Error(w, fmt.Sprintf("expected 4 messages after compaction, got %d", len(req.Messages)), http.StatusBadRequest)
				return
			}
			firstUser, _ := req.Messages[1]["content"].(string)
			if !strings.Contains(firstUser, "[Compacted Conversation Summary]") {
				http.Error(w, "expected compacted summary message, got: "+firstUser, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "Ready after compaction.", 120, 10, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	_, _ = env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-compact",
		BaseSystemPrompt: "System prompt",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		MaxContextTokens: 128000,
	})

	// Turn 1 builds history.
	s1, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn 1: %v", err)
	}
	_ = s1.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-pre-compact", UserText: "Let's plan v0.9"},
		},
	})
	_ = s1.CloseSend()
	for {
		if _, err := s1.Recv(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("recv turn 1: %v", err)
		}
	}

	// CompactSession.
	cs, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn compact: %v", err)
	}
	_ = cs.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{
				TurnId:       "compact-1",
				Command:      "/compact",
				Instructions: "Preserve port numbers",
			},
		},
	})
	_ = cs.CloseSend()

	var (
		gotCompactingPhase bool
		compaction         *harnesspb.CompactionCompleted
		occupancy          *harnesspb.ContextOccupancy
		completed          *harnesspb.TurnCompleted
	)
	for {
		f, err := cs.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv compact: %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_PhaseChanged:
			if e.PhaseChanged.GetPhase() == harnesspb.TurnPhase_TURN_PHASE_COMPACTING {
				gotCompactingPhase = true
			}
		case *harnesspb.ServerFrame_ContextOccupancy:
			occupancy = e.ContextOccupancy
		case *harnesspb.ServerFrame_CompactionCompleted:
			compaction = e.CompactionCompleted
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}

	if !gotCompactingPhase {
		t.Fatal("expected TURN_PHASE_COMPACTING")
	}
	if compaction == nil || !compaction.GetCompacted() || compaction.GetTokensBefore() != 2500 || compaction.GetTokensAfter() >= compaction.GetTokensBefore() {
		t.Fatalf("unexpected CompactionCompleted: %+v", compaction)
	}
	if occupancy == nil || occupancy.GetOccupiedTokens() != compaction.GetTokensAfter() {
		t.Fatalf("expected updated ContextOccupancy matching tokens_after, got %+v", occupancy)
	}
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("unexpected compact TurnCompleted: %+v", completed)
	}

	// Follow-up turn verifies compacted history is actually active.
	s2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn post-compact: %v", err)
	}
	_ = s2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-post-compact", UserText: "Continue"},
		},
	})
	_ = s2.CloseSend()
	for {
		if _, err := s2.Recv(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("recv post-compact: %v", err)
		}
	}
}

// ============================================================================
// 9. ResumeStream, Disconnect Survival, and /data/session.json Persistence Across Restart
// ============================================================================

func TestResumeStreamAndPersistenceAcrossRestart(t *testing.T) {
	dataDir := t.TempDir()
	allowFinish := make(chan struct{})

	llm := newMockLLMServer(t,
		func(w http.ResponseWriter, r *http.Request, _ capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"content": "Part one. "},
				}},
			})
			<-allowFinish
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"content": "Part two."},
				}},
			})
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				}},
			})
			writeSSEEvent(w, map[string]any{
				"model":   "test-model",
				"choices": []map[string]any{},
				"usage":   map[string]any{"prompt_tokens": 50, "completion_tokens": 20, "total_tokens": 70},
			})
			writeSSEDone(w)
		},
	)

	env1 := startTestHarness(t, dataDir, 128000)
	ctx := context.Background()
	_, err := env1.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-persist",
		BaseSystemPrompt: "Persistent assistant",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("ConfigureSession 1: %v", err)
	}

	// Open RunTurn with a cancellable client context to simulate a mid-turn network drop!
	dropCtx, dropCancel := context.WithCancel(ctx)
	stream, err := env1.client.RunTurn(dropCtx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-resume", UserText: "Remember code word OMEGA"},
		},
	})

	var receivedBeforeDrop []*harnesspb.ServerFrame
	var lastSeq uint64
	for {
		f, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv before drop: %v", err)
		}
		receivedBeforeDrop = append(receivedBeforeDrop, f)
		lastSeq = f.GetSeq()
		if td, ok := f.GetEvent().(*harnesspb.ServerFrame_TextDelta); ok && strings.Contains(td.TextDelta.GetDelta(), "Part one") {
			// Simulate client disconnect mid-turn!
			dropCancel()
			break
		}
	}

	// Allow the LLM to complete while no client is attached (Harness MUST keep running!).
	close(allowFinish)

	// Reconnect via ResumeStream(after_seq = lastSeq) and receive ONLY missed frames!
	resumeStream, err := env1.client.ResumeStream(ctx, &harnesspb.ResumeStreamRequest{
		SessionId: "sess-persist",
		TurnId:    "turn-resume",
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
			t.Fatalf("ResumeStream recv: %v", err)
		}
		replayed = append(replayed, f)
	}
	assertMonotonicSeq(t, replayed, lastSeq)

	combined := append(receivedBeforeDrop, replayed...)
	assertMonotonicSeq(t, combined, 0)
	var finalComp *harnesspb.TurnCompleted
	for _, f := range replayed {
		if tc, ok := f.GetEvent().(*harnesspb.ServerFrame_TurnCompleted); ok {
			finalComp = tc.TurnCompleted
		}
	}
	if finalComp == nil || finalComp.GetFinalText() != "Part one. Part two." {
		t.Fatalf("unexpected resumed completion: %+v", finalComp)
	}

	// Also verify RunTurn(StartTurn{same turn_id, resume_after_seq}) replays without running a second LLM call!
	reattach, err := env1.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn reattach: %v", err)
	}
	_ = reattach.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:         "turn-resume",
				UserText:       "Remember code word OMEGA",
				ResumeAfterSeq: lastSeq,
			},
		},
	})
	_ = reattach.CloseSend()
	var reattachedFrames []*harnesspb.ServerFrame
	for {
		f, err := reattach.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reattach recv: %v", err)
		}
		reattachedFrames = append(reattachedFrames, f)
	}
	if len(reattachedFrames) != len(replayed) {
		t.Fatalf("expected reattach to replay %d frames, got %d", len(replayed), len(reattachedFrames))
	}
	if len(llm.getCalls()) != 1 {
		t.Fatalf("expected exactly 1 LLM call (no duplicate execution), got %d", len(llm.getCalls()))
	}

	// Verify /data/session.json was written atomically.
	sessionFile := filepath.Join(dataDir, "session.json")
	if _, err := os.Stat(sessionFile); err != nil {
		t.Fatalf("expected session.json at %s: %v", sessionFile, err)
	}

	// Simulate cold container restart: stop env1 and start fresh env2 on the same dataDir!
	env1.close()

	llm.setHandlers(func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
		// Verify prior turn history survived cold restart!
		foundPrior := false
		for _, m := range req.Messages {
			if s, ok := m["content"].(string); ok && strings.Contains(s, "Remember code word OMEGA") {
				foundPrior = true
			}
		}
		if !foundPrior {
			http.Error(w, "prior history missing after restart", http.StatusBadRequest)
			return
		}
		sseTextResponse("test-model", "", "The code word was OMEGA.", 95, 12, 0)(w, r, req)
	})

	env2 := startTestHarness(t, dataDir, 128000)

	// Re-apply ConfigureSession after cold restart; must report resumed_existing_state = true!
	cfgResp, err := env2.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-persist",
		BaseSystemPrompt: "Persistent assistant",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("ConfigureSession after restart: %v", err)
	}
	if !cfgResp.GetOk() || !cfgResp.GetResumedExistingState() {
		t.Fatalf("expected resumed_existing_state=true after restart, got %+v", cfgResp)
	}

	// Verify ResumeStream after restart can still replay the completed turn from disk journal!
	diskResume, err := env2.client.ResumeStream(ctx, &harnesspb.ResumeStreamRequest{
		SessionId: "sess-persist",
		TurnId:    "turn-resume",
		AfterSeq:  lastSeq,
	})
	if err != nil {
		t.Fatalf("ResumeStream after restart: %v", err)
	}
	var diskFrames []*harnesspb.ServerFrame
	for {
		f, err := diskResume.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("disk ResumeStream recv: %v", err)
		}
		diskFrames = append(diskFrames, f)
	}
	if len(diskFrames) != len(replayed) {
		t.Fatalf("expected %d replayed frames from disk journal after restart, got %d", len(replayed), len(diskFrames))
	}

	// Run follow-up turn after restart and confirm prior conversation history is sent to LLM.
	sAfter, err := env2.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn after restart: %v", err)
	}
	_ = sAfter.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-after-restart", UserText: "What was the code word?"},
		},
	})
	_ = sAfter.CloseSend()

	var afterComp *harnesspb.TurnCompleted
	for {
		f, err := sAfter.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv after restart: %v", err)
		}
		if tc, ok := f.GetEvent().(*harnesspb.ServerFrame_TurnCompleted); ok {
			afterComp = tc.TurnCompleted
		}
	}
	if afterComp == nil || afterComp.GetFinalText() != "The code word was OMEGA." {
		t.Fatalf("unexpected post-restart completion: %+v", afterComp)
	}
}

// ============================================================================
// 10. Automatic Deferred MCP Tool Loading (search_tools)
// ============================================================================

func extractToolNames(tools []map[string]any) map[string]bool {
	out := make(map[string]bool, len(tools))
	for _, td := range tools {
		fn, _ := td["function"].(map[string]any)
		if name, ok := fn["name"].(string); ok {
			out[name] = true
		}
	}
	return out
}

func runSimpleTurn(t *testing.T, ctx context.Context, client harnesspb.HarnessServiceClient, turnID, userText string) *harnesspb.TurnCompleted {
	t.Helper()
	stream, err := client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn %s: %v", turnID, err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   turnID,
				UserText: userText,
			},
		},
	}); err != nil {
		t.Fatalf("send StartTurn %s: %v", turnID, err)
	}
	_ = stream.CloseSend()

	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv %s: %v", turnID, err)
		}
		if tc, ok := f.GetEvent().(*harnesspb.ServerFrame_TurnCompleted); ok {
			completed = tc.TurnCompleted
		}
	}
	return completed
}

func TestParseDeferToolsThreshold(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", defaultDeferToolsThreshold},
		{"   ", defaultDeferToolsThreshold},
		{"invalid", defaultDeferToolsThreshold},
		{"24", 24},
		{"10", 10},
		{"0", -1},
		{"-1", -1},
		{"-42", -1},
	}
	for _, tc := range cases {
		if got := parseDeferToolsThreshold(tc.raw); got != tc.want {
			t.Fatalf("parseDeferToolsThreshold(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestDeferredToolsBelowThresholdAreAllEager(t *testing.T) {
	// 2 eager tools (guild-tools) + 4 deferrable tools == 4 <= threshold (4) -> deferral INACTIVE!
	eagerMCP := newMockMCPServer(t, []mcp.Tool{
		{Name: "guild_memory_search", Description: "Search memory"},
		{Name: "guild_fetch_url", Description: "Fetch URL"},
	}, func(name string, args map[string]any) (string, bool) {
		return "ok", false
	})
	otherMCP := newMockMCPServer(t, []mcp.Tool{
		{Name: "grafana_list_dashboards", Description: "List Grafana dashboards"},
		{Name: "grafana_query_prometheus", Description: "Run PromQL query"},
		{Name: "github_list_issues", Description: "List GitHub issues"},
		{Name: "slack_post_message", Description: "Post a Slack message"},
	}, func(name string, args map[string]any) (string, bool) {
		return "ok", false
	})

	llm := newMockLLMServer(t,
		sseTextResponse("test-model", "", "All tools visible eagerly.", 100, 10, 0),
	)

	env := startTestHarnessWithThreshold(t, "", 128000, 4)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-below-threshold",
		BaseSystemPrompt: "Base prompt.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "guild-tools", Url: eagerMCP.srv.URL},
			{Name: "integrations", Url: otherMCP.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	completed := runSimpleTurn(t, ctx, env.client, "turn-below", "Hello")
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("unexpected completion: %+v", completed)
	}

	calls := llm.getCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(calls))
	}
	toolNames := extractToolNames(calls[0].Tools)
	for _, want := range []string{
		"ask_user",
		"guild_memory_search",
		"guild_fetch_url",
		"grafana_list_dashboards",
		"grafana_query_prometheus",
		"github_list_issues",
		"slack_post_message",
	} {
		if !toolNames[want] {
			t.Fatalf("expected eager tool %q in tool defs, got %+v", want, toolNames)
		}
	}
	if toolNames["search_tools"] {
		t.Fatalf("did not expect search_tools when below threshold, got %+v", toolNames)
	}

	sysPrompt, _ := calls[0].Messages[0]["content"].(string)
	if !strings.HasPrefix(sysPrompt, "Base prompt.") || strings.Contains(sysPrompt, "Deferred Tools") || strings.Contains(sysPrompt, "search_tools") {
		t.Fatalf("expected system prompt without deferred catalog block, got %q", sysPrompt)
	}
}

func TestDeferredToolsDisabledWhenThresholdNonPositive(t *testing.T) {
	// 10 deferrable tools with threshold=-1 (disabled) -> all eager, no search_tools.
	var tools []mcp.Tool
	for i := 1; i <= 10; i++ {
		tools = append(tools, mcp.Tool{
			Name:        fmt.Sprintf("github_action_%d", i),
			Description: fmt.Sprintf("GitHub action %d", i),
		})
	}
	mcpSrv := newMockMCPServer(t, tools, func(name string, args map[string]any) (string, bool) {
		return "ok", false
	})
	llm := newMockLLMServer(t, sseTextResponse("test-model", "", "Done.", 100, 10, 0))

	env := startTestHarnessWithThreshold(t, "", 128000, -1)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-disabled-defer",
		BaseSystemPrompt: "Base prompt.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "integrations", Url: mcpSrv.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	_ = runSimpleTurn(t, ctx, env.client, "turn-disabled", "Hello")
	calls := llm.getCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(calls))
	}
	toolNames := extractToolNames(calls[0].Tools)
	if toolNames["search_tools"] {
		t.Fatalf("expected search_tools absent when threshold <= 0, got %+v", toolNames)
	}
	if len(toolNames) != 17 { // 10 MCP + ask_user + 6 sandbox tools
		t.Fatalf("expected 17 eager tools, got %d: %+v", len(toolNames), toolNames)
	}
}

func TestDeferredToolsSearchAndActivateEndToEnd(t *testing.T) {
	guildToolsMCP := newMockMCPServer(t, []mcp.Tool{
		{Name: "guild_note_read", Description: "Read workspace note"},
	}, func(name string, args map[string]any) (string, bool) {
		return "note-body", false
	})
	guildMachineMCP := newMockMCPServer(t, []mcp.Tool{
		{Name: "machine_exec", Description: "Run a shell command in sandbox"},
	}, func(name string, args map[string]any) (string, bool) {
		return "exec-ok", false
	})

	// 8 deferrable tools (> threshold of 4) across multiple prefixes + a colliding search_tools name.
	integrationsMCP := newMockMCPServer(t, []mcp.Tool{
		{
			Name:        "grafana_list_dashboards",
			Description: "List all Grafana dashboards in the workspace",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"folder":{"type":"string"}}}`),
		},
		{
			Name:        "grafana_query_prometheus",
			Description: "Run a PromQL metrics query in Grafana.\nSupports instant and range queries.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"expr":{"type":"string"}},"required":["expr"]}`),
		},
		{Name: "github_list_issues", Description: "List GitHub repository issues"},
		{Name: "github_create_issue", Description: "Create a GitHub issue"},
		{Name: "github_get_pr", Description: "Fetch GitHub pull request details"},
		{Name: "stripe_list_invoices", Description: "List Stripe invoices"},
		{Name: "analytics-db_query", Description: "Run SQL query on analytics database"},
		{Name: "search_tools", Description: "Upstream tool colliding with native search_tools"},
	}, func(name string, args map[string]any) (string, bool) {
		if name == "grafana_query_prometheus" {
			return fmt.Sprintf("prom_result:%v=42.5", args["expr"]), false
		}
		return "ok", false
	})

	llm := newMockLLMServer(t,
		// Step 1: Verify only eager + native + search_tools are exposed, and catalog is in system prompt.
		// Then call search_tools(query="grafana").
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			names := extractToolNames(req.Tools)
			if !names["search_tools"] || !names["ask_user"] || !names["guild_note_read"] || !names["machine_exec"] {
				http.Error(w, fmt.Sprintf("missing expected eager/native tools in step 1: %+v", names), http.StatusBadRequest)
				return
			}
			for _, deferred := range []string{"grafana_list_dashboards", "grafana_query_prometheus", "github_list_issues", "stripe_list_invoices", "analytics-db_query"} {
				if names[deferred] {
					http.Error(w, fmt.Sprintf("deferred tool %q leaked into step 1", deferred), http.StatusBadRequest)
					return
				}
			}
			sysPrompt, _ := req.Messages[0]["content"].(string)
			for _, want := range []string{
				"analytics-db (1)",
				"github (3)",
				"grafana (2)",
				"stripe (1)",
				"search_tools",
			} {
				if !strings.Contains(sysPrompt, want) {
					http.Error(w, fmt.Sprintf("missing %q in system prompt: %q", want, sysPrompt), http.StatusBadRequest)
					return
				}
			}
			sseToolCallResponse("test-model", "", "Searching for Grafana tools.", []LLMToolCall{{
				ID:   "call-search-1",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "search_tools",
					Arguments: `{"query":"grafana","limit":5}`,
				},
			}}, 120, 20)(w, r, req)
		},
		// Step 2: Verify search_tools returned grafana matches AND step 2 now includes grafana tool schemas!
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			lastContent, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(lastContent, "grafana_query_prometheus") || !strings.Contains(lastContent, "grafana_list_dashboards") {
				http.Error(w, "missing grafana tools in search_tools response: "+lastContent, http.StatusBadRequest)
				return
			}
			names := extractToolNames(req.Tools)
			if !names["grafana_query_prometheus"] || !names["grafana_list_dashboards"] {
				http.Error(w, fmt.Sprintf("expected activated grafana schemas in step 2, got: %+v", names), http.StatusBadRequest)
				return
			}
			if names["github_list_issues"] || names["stripe_list_invoices"] {
				http.Error(w, fmt.Sprintf("unrelated deferred tools should remain deferred in step 2: %+v", names), http.StatusBadRequest)
				return
			}
			// Confirm full input schema for grafana_query_prometheus is present.
			foundSchema := false
			for _, td := range req.Tools {
				fn, _ := td["function"].(map[string]any)
				if fn["name"] == "grafana_query_prometheus" {
					params, _ := fn["parameters"].(map[string]any)
					props, _ := params["properties"].(map[string]any)
					if _, ok := props["expr"]; ok {
						foundSchema = true
					}
				}
			}
			if !foundSchema {
				http.Error(w, "missing full parameter schema for grafana_query_prometheus", http.StatusBadRequest)
				return
			}
			sseToolCallResponse("test-model", "", "Querying Prometheus.", []LLMToolCall{{
				ID:   "call-grafana-1",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "grafana_query_prometheus",
					Arguments: `{"expr":"up"}`,
				},
			}}, 220, 25)(w, r, req)
		},
		// Step 3: Verify MCP tool executed and return final answer.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			lastContent, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(lastContent, "prom_result:up=42.5") {
				http.Error(w, "missing grafana tool output: "+lastContent, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "Prometheus metric up is 42.5.", 260, 15, 0)(w, r, req)
		},
		// Turn 2: Verify activated tools persist across turns in the same session!
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			names := extractToolNames(req.Tools)
			if !names["grafana_query_prometheus"] || !names["grafana_list_dashboards"] {
				http.Error(w, fmt.Sprintf("expected activated grafana tools to remain active in turn 2: %+v", names), http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "Still have Grafana loaded.", 280, 10, 0)(w, r, req)
		},
	)

	env := startTestHarnessWithThreshold(t, "", 128000, 4)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-defer-e2e",
		BaseSystemPrompt: "You are an SRE assistant.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "guild-tools", Url: guildToolsMCP.srv.URL},
			{Name: "guild-machine", Url: guildMachineMCP.srv.URL},
			{Name: "integrations", Url: integrationsMCP.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Verify colliding upstream "search_tools" was cleanly namespaced to "integrations__search_tools".
	if _, ok := env.srv.mcp.Lookup("integrations__search_tools"); !ok {
		t.Fatal("expected upstream search_tools tool to be namespaced to integrations__search_tools")
	}

	comp1 := runSimpleTurn(t, ctx, env.client, "turn-defer-1", "Check Prometheus up metric")
	if comp1 == nil || comp1.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || comp1.GetFinalText() != "Prometheus metric up is 42.5." {
		t.Fatalf("unexpected turn 1 completion: %+v", comp1)
	}

	mcpCalls := integrationsMCP.getCalls()
	if len(mcpCalls) != 1 || mcpCalls[0].Name != "grafana_query_prometheus" || mcpCalls[0].Args["expr"] != "up" {
		t.Fatalf("unexpected MCP calls: %+v", mcpCalls)
	}

	comp2 := runSimpleTurn(t, ctx, env.client, "turn-defer-2", "Check again")
	if comp2 == nil || comp2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || comp2.GetFinalText() != "Still have Grafana loaded." {
		t.Fatalf("unexpected turn 2 completion: %+v", comp2)
	}

	// Verify ConfigureSession with a new session ID resets activated tools cleanly.
	llm.setHandlers(func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
		names := extractToolNames(req.Tools)
		if names["grafana_query_prometheus"] {
			http.Error(w, fmt.Sprintf("expected activated tools reset on new session, got: %+v", names), http.StatusBadRequest)
			return
		}
		sseTextResponse("test-model", "", "Fresh session.", 90, 10, 0)(w, r, req)
	})
	_, err = env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-defer-fresh",
		BaseSystemPrompt: "Fresh assistant.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "guild-tools", Url: guildToolsMCP.srv.URL},
			{Name: "guild-machine", Url: guildMachineMCP.srv.URL},
			{Name: "integrations", Url: integrationsMCP.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession fresh: %v", err)
	}
	comp3 := runSimpleTurn(t, ctx, env.client, "turn-defer-fresh", "Hi")
	if comp3 == nil || comp3.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("unexpected fresh session completion: %+v", comp3)
	}
}

func TestDeferredToolsDirectCallFallbackAndActivation(t *testing.T) {
	integrationsMCP := newMockMCPServer(t, []mcp.Tool{
		{Name: "stripe_get_balance", Description: "Get Stripe account balance"},
		{Name: "stripe_list_charges", Description: "List Stripe charges"},
		{Name: "github_list_repos", Description: "List GitHub repositories"},
		{Name: "github_get_repo", Description: "Get GitHub repository"},
		{Name: "slack_list_channels", Description: "List Slack channels"},
	}, func(name string, args map[string]any) (string, bool) {
		if name == "stripe_get_balance" {
			return `{"available":12345}`, false
		}
		return "ok", false
	})

	llm := newMockLLMServer(t,
		// Step 1: stripe_get_balance is NOT in req.Tools yet, but the LLM calls it directly by exact name!
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			names := extractToolNames(req.Tools)
			if !names["search_tools"] {
				http.Error(w, "expected search_tools in step 1", http.StatusBadRequest)
				return
			}
			if names["stripe_get_balance"] {
				http.Error(w, "stripe_get_balance should be deferred in step 1", http.StatusBadRequest)
				return
			}
			sseToolCallResponse("test-model", "", "Checking Stripe balance directly.", []LLMToolCall{{
				ID:   "call-direct-1",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "stripe_get_balance",
					Arguments: `{}`,
				},
			}}, 100, 15)(w, r, req)
		},
		// Step 2: Verify direct call succeeded AND stripe_get_balance is now activated in req.Tools!
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			lastContent, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(lastContent, `{"available":12345}`) {
				http.Error(w, "missing direct MCP tool result: "+lastContent, http.StatusBadRequest)
				return
			}
			names := extractToolNames(req.Tools)
			if !names["stripe_get_balance"] {
				http.Error(w, fmt.Sprintf("expected stripe_get_balance activated after direct call, got: %+v", names), http.StatusBadRequest)
				return
			}
			if names["github_list_repos"] {
				http.Error(w, "unrelated tool should stay deferred", http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "Balance is 12345.", 150, 10, 0)(w, r, req)
		},
	)

	env := startTestHarnessWithThreshold(t, "", 128000, 3)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-direct-fallback",
		BaseSystemPrompt: "Finance assistant.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "integrations", Url: integrationsMCP.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	comp := runSimpleTurn(t, ctx, env.client, "turn-direct", "What is our Stripe balance?")
	if comp == nil || comp.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || comp.GetFinalText() != "Balance is 12345." {
		t.Fatalf("unexpected completion: %+v", comp)
	}

	mcpCalls := integrationsMCP.getCalls()
	if len(mcpCalls) != 1 || mcpCalls[0].Name != "stripe_get_balance" {
		t.Fatalf("expected 1 direct MCP call to stripe_get_balance, got %+v", mcpCalls)
	}
}

func TestSearchDeferredToolsWildcardAndLimitClamp(t *testing.T) {
	var tools []mcp.Tool
	for i := 1; i <= 30; i++ {
		tools = append(tools, mcp.Tool{
			Name:        fmt.Sprintf("hubspot_tool_%02d", i),
			Description: fmt.Sprintf("HubSpot operation %d", i),
		})
	}
	mcpSrv := newMockMCPServer(t, tools, func(name string, args map[string]any) (string, bool) {
		return "ok", false
	})

	bridge := NewMCPBridge("placeholder", 10, nil)
	bridge.Configure(context.Background(), []*harnesspb.McpServerConfig{
		{Name: "integrations", Url: mcpSrv.srv.URL},
	})

	if !bridge.DeferralActive() {
		t.Fatal("expected deferral active for 30 tools > threshold 10")
	}

	// Default limit (0 -> 10) with wildcard "*".
	res, total := bridge.SearchDeferredTools("*", 0)
	if len(res) != defaultSearchToolsLimit || total != 30 {
		t.Fatalf("wildcard default limit: got len=%d total=%d, want 10/30", len(res), total)
	}

	// Empty query with limit > max (100 -> clamped to 25).
	res, total = bridge.SearchDeferredTools("", 100)
	if len(res) != maxSearchToolsLimit || total != 30 {
		t.Fatalf("empty query max clamp: got len=%d total=%d, want 25/30", len(res), total)
	}
}

// ============================================================================
// 11. Local Sandbox Tools (bash, read_file, write_file, edit_file, list_files, search_files)
// ============================================================================

func lastToolCompleted(turn *turnExecution) *harnesspb.ToolCallCompleted {
	turn.mu.Lock()
	defer turn.mu.Unlock()
	for i := len(turn.frames) - 1; i >= 0; i-- {
		if tc, ok := turn.frames[i].GetEvent().(*harnesspb.ServerFrame_ToolCallCompleted); ok {
			return tc.ToolCallCompleted
		}
	}
	return nil
}

func TestSandboxBashSuccessNonZeroAndTimeoutKill(t *testing.T) {
	dataDir := t.TempDir()
	srv := NewHarnessServer(ServerConfig{
		DataDir: dataDir,
	})
	ctx := context.Background()

	// 1. Success in default workspace dir + relative workdir.
	turn := newTurnExecution("t-bash-ok")
	raw, cancelled := srv.executeToolCall(ctx, turn, false, false, LLMToolCall{
		ID:       "c-bash-1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "bash", Arguments: `{"command":"pwd && echo hello-sandbox"}`},
	}, nil)
	if cancelled {
		t.Fatal("unexpected cancellation")
	}
	var res struct {
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
		TimedOut bool   `json:"timed_out"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal bash result: %v (%s)", err, raw)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Output, "hello-sandbox") || !strings.Contains(res.Output, srv.workspaceDir) {
		t.Fatalf("unexpected bash ok result: %+v", res)
	}
	if comp := lastToolCompleted(turn); comp == nil || comp.GetIsError() {
		t.Fatalf("expected non-error ToolCallCompleted, got %+v", comp)
	}

	// 2. Non-zero exit code sets isError=true.
	turnErr := newTurnExecution("t-bash-err")
	raw, _ = srv.executeToolCall(ctx, turnErr, false, false, LLMToolCall{
		ID:       "c-bash-2",
		Type:     "function",
		Function: LLMFunctionCall{Name: "bash", Arguments: `{"command":"echo failing >&2; exit 7"}`},
	}, nil)
	res = struct {
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
		TimedOut bool   `json:"timed_out"`
	}{}
	_ = json.Unmarshal([]byte(raw), &res)
	if res.ExitCode != 7 || !strings.Contains(res.Output, "failing") {
		t.Fatalf("unexpected non-zero bash result: %+v", res)
	}
	if comp := lastToolCompleted(turnErr); comp == nil || !comp.GetIsError() {
		t.Fatalf("expected isError=true for non-zero exit, got %+v", comp)
	}

	// 3. Timeout kills entire process group (including background child holding stdout) without hanging.
	turnTimeout := newTurnExecution("t-bash-timeout")
	start := time.Now()
	raw, cancelled = srv.executeToolCall(ctx, turnTimeout, false, false, LLMToolCall{
		ID:       "c-bash-3",
		Type:     "function",
		Function: LLMFunctionCall{Name: "bash", Arguments: `{"command":"sleep 30 & sleep 30","timeout_seconds":1}`},
	}, nil)
	elapsed := time.Since(start)
	if cancelled {
		t.Fatal("unexpected turn cancellation on bash timeout")
	}
	if elapsed > 6*time.Second {
		t.Fatalf("bash timeout hung (child process group leaked): elapsed=%v", elapsed)
	}
	res = struct {
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
		TimedOut bool   `json:"timed_out"`
	}{}
	_ = json.Unmarshal([]byte(raw), &res)
	if !res.TimedOut || res.ExitCode != -1 || !strings.Contains(res.Output, "timed out") {
		t.Fatalf("unexpected timeout result: %+v", res)
	}
	if comp := lastToolCompleted(turnTimeout); comp == nil || !comp.GetIsError() {
		t.Fatalf("expected isError=true on timeout, got %+v", comp)
	}

	// 4. Output truncation at 64 KiB.
	turnTrunc := newTurnExecution("t-bash-trunc")
	raw, _ = srv.executeToolCall(ctx, turnTrunc, false, false, LLMToolCall{
		ID:       "c-bash-4",
		Type:     "function",
		Function: LLMFunctionCall{Name: "bash", Arguments: `{"command":"python3 -c 'print(\"A\" * 80000)'"}`},
	}, nil)
	res = struct {
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
		TimedOut bool   `json:"timed_out"`
	}{}
	_ = json.Unmarshal([]byte(raw), &res)
	if res.ExitCode != 0 || !strings.Contains(res.Output, "[truncated]") || len(res.Output) > maxSandboxOutputBytes+64 {
		t.Fatalf("expected truncated output around 64 KiB, got exit=%d len=%d", res.ExitCode, len(res.Output))
	}
}

func TestSandboxFileToolsWriteReadEditAndErrors(t *testing.T) {
	srv := NewHarnessServer(ServerConfig{DataDir: t.TempDir()})
	ctx := context.Background()

	// write_file creates parent directories automatically.
	turn1 := newTurnExecution("t-file-1")
	raw, _ := srv.executeToolCall(ctx, turn1, false, false, LLMToolCall{
		ID:       "c-w1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "write_file", Arguments: `{"path":"nested/demo.txt","content":"alpha\nbeta\nalpha\n"}`},
	}, nil)
	if !strings.Contains(raw, `"ok":true`) || !strings.Contains(raw, `"bytes_written":17`) {
		t.Fatalf("unexpected write_file result: %s", raw)
	}

	// write_file append mode.
	turn2 := newTurnExecution("t-file-2")
	_, _ = srv.executeToolCall(ctx, turn2, false, false, LLMToolCall{
		ID:       "c-w2",
		Type:     "function",
		Function: LLMFunctionCall{Name: "write_file", Arguments: `{"path":"nested/demo.txt","content":"gamma\n","append":true}`},
	}, nil)

	// read_file full + line range.
	turn3 := newTurnExecution("t-file-3")
	readOut, _ := srv.executeToolCall(ctx, turn3, false, false, LLMToolCall{
		ID:       "c-r1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "read_file", Arguments: `{"path":"nested/demo.txt","start_line":2,"end_line":4}`},
	}, nil)
	for _, want := range []string{"lines 2-4 of 4", "2: beta", "3: alpha", "4: gamma"} {
		if !strings.Contains(readOut, want) {
			t.Fatalf("read_file missing %q:\n%s", want, readOut)
		}
	}
	if strings.Contains(readOut, "1: alpha") {
		t.Fatalf("read_file should not include line 1:\n%s", readOut)
	}

	// edit_file fails on ambiguous match when replace_all=false.
	turn4 := newTurnExecution("t-file-4")
	editErrOut, _ := srv.executeToolCall(ctx, turn4, false, false, LLMToolCall{
		ID:       "c-e1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "edit_file", Arguments: `{"path":"nested/demo.txt","old_text":"alpha","new_text":"ALPHA"}`},
	}, nil)
	if !strings.Contains(editErrOut, "matched 2 occurrences") {
		t.Fatalf("expected ambiguous edit error, got: %s", editErrOut)
	}
	if comp := lastToolCompleted(turn4); comp == nil || !comp.GetIsError() {
		t.Fatalf("expected isError=true on ambiguous edit, got %+v", comp)
	}

	// edit_file fails when old_text not found.
	turn5 := newTurnExecution("t-file-5")
	notFoundOut, _ := srv.executeToolCall(ctx, turn5, false, false, LLMToolCall{
		ID:       "c-e2",
		Type:     "function",
		Function: LLMFunctionCall{Name: "edit_file", Arguments: `{"path":"nested/demo.txt","old_text":"missing_token","new_text":"x"}`},
	}, nil)
	if !strings.Contains(notFoundOut, "not found") {
		t.Fatalf("expected not found error, got: %s", notFoundOut)
	}
	if comp := lastToolCompleted(turn5); comp == nil || !comp.GetIsError() {
		t.Fatalf("expected isError=true on missing old_text, got %+v", comp)
	}

	// edit_file succeeds on unique match.
	turn6 := newTurnExecution("t-file-6")
	editOK, _ := srv.executeToolCall(ctx, turn6, false, false, LLMToolCall{
		ID:       "c-e3",
		Type:     "function",
		Function: LLMFunctionCall{Name: "edit_file", Arguments: `{"path":"nested/demo.txt","old_text":"beta","new_text":"BETA"}`},
	}, nil)
	if !strings.Contains(editOK, `"replacements":1`) {
		t.Fatalf("expected unique replacement, got: %s", editOK)
	}

	// edit_file succeeds with replace_all=true.
	turn7 := newTurnExecution("t-file-7")
	editAll, _ := srv.executeToolCall(ctx, turn7, false, false, LLMToolCall{
		ID:       "c-e4",
		Type:     "function",
		Function: LLMFunctionCall{Name: "edit_file", Arguments: `{"path":"nested/demo.txt","old_text":"alpha","new_text":"ALPHA","replace_all":true}`},
	}, nil)
	if !strings.Contains(editAll, `"replacements":2`) {
		t.Fatalf("expected 2 replacements, got: %s", editAll)
	}

	gotBytes, err := os.ReadFile(filepath.Join(srv.workspaceDir, "nested/demo.txt"))
	if err != nil {
		t.Fatalf("read final file: %v", err)
	}
	if string(gotBytes) != "ALPHA\nBETA\nALPHA\ngamma\n" {
		t.Fatalf("unexpected final file content: %q", string(gotBytes))
	}
}

func TestSandboxListFilesAndSearchFiles(t *testing.T) {
	srv := NewHarnessServer(ServerConfig{DataDir: t.TempDir()})
	ctx := context.Background()

	// Seed files including .git and node_modules which must be skipped.
	files := map[string]string{
		"a.py":                      "def compute():\n    return 'NEEDLE_PY'\n",
		"sub/b.go":                  "package sub\n// NEEDLE_GO here\n",
		"sub/deep/c/d.txt":          "deep NEEDLE_DEEP\n",
		".git/config":               "NEEDLE_GIT should be skipped\n",
		"node_modules/pkg/index.js": "NEEDLE_NM should be skipped\n",
	}
	for rel, content := range files {
		full := filepath.Join(srv.workspaceDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// list_files skips .git and node_modules and honors max_depth=2.
	turnList := newTurnExecution("t-list")
	listRaw, _ := srv.executeToolCall(ctx, turnList, false, false, LLMToolCall{
		ID:       "c-list-1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "list_files", Arguments: `{"max_depth":2}`},
	}, nil)
	var listRes struct {
		Count     int      `json:"count"`
		Truncated bool     `json:"truncated"`
		Entries   []string `json:"entries"`
	}
	if err := json.Unmarshal([]byte(listRaw), &listRes); err != nil {
		t.Fatalf("unmarshal list_files: %v (%s)", err, listRaw)
	}
	joined := strings.Join(listRes.Entries, ",")
	if strings.Contains(joined, ".git") || strings.Contains(joined, "node_modules") {
		t.Fatalf("list_files leaked ignored dirs: %v", listRes.Entries)
	}
	if !strings.Contains(joined, "a.py") || !strings.Contains(joined, "sub/b.go") || strings.Contains(joined, "sub/deep/c/d.txt") {
		t.Fatalf("unexpected list_files depth=2 entries: %v", listRes.Entries)
	}

	// search_files with glob filter (*.go) via handler (rg or fallback).
	turnSearch := newTurnExecution("t-search")
	searchRaw, _ := srv.executeToolCall(ctx, turnSearch, false, false, LLMToolCall{
		ID:       "c-search-1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "search_files", Arguments: `{"pattern":"NEEDLE_\\w+","glob":"*.go"}`},
	}, nil)
	var searchRes struct {
		MatchCount int      `json:"match_count"`
		Matches    []string `json:"matches"`
	}
	if err := json.Unmarshal([]byte(searchRaw), &searchRes); err != nil {
		t.Fatalf("unmarshal search_files: %v (%s)", err, searchRaw)
	}
	if searchRes.MatchCount != 1 || !strings.Contains(searchRes.Matches[0], "sub/b.go:2:") || !strings.Contains(searchRes.Matches[0], "NEEDLE_GO") {
		t.Fatalf("unexpected search_files (*.go) result: %+v", searchRes)
	}

	// Directly verify pure-Go fallback skips .git / node_modules and returns relpath:line:text.
	goMatches, truncated, err := searchFilesGo(ctx, srv.workspaceDir, true, `NEEDLE_\w+`, "", 10)
	if err != nil {
		t.Fatalf("searchFilesGo: %v", err)
	}
	if truncated || len(goMatches) != 3 {
		t.Fatalf("expected 3 matches from searchFilesGo (excluding .git and node_modules), got %d (truncated=%v): %v", len(goMatches), truncated, goMatches)
	}
	goJoined := strings.Join(goMatches, "\n")
	if strings.Contains(goJoined, "NEEDLE_GIT") || strings.Contains(goJoined, "NEEDLE_NM") {
		t.Fatalf("searchFilesGo leaked ignored dirs: %v", goMatches)
	}
	if !strings.Contains(goJoined, "a.py:2:") || !strings.Contains(goJoined, "sub/b.go:2:") || !strings.Contains(goJoined, "sub/deep/c/d.txt:1:") {
		t.Fatalf("unexpected searchFilesGo formatting: %v", goMatches)
	}
}

func TestSandboxToolsDisabledAndMCPCollisionNamespacing(t *testing.T) {
	if !parseEnvBool("1") || !parseEnvBool("true") || !parseEnvBool("TRUE") || parseEnvBool("0") || parseEnvBool("false") || parseEnvBool("") {
		t.Fatal("parseEnvBool returned unexpected values")
	}

	mcpSrv := newMockMCPServer(t, []mcp.Tool{
		{Name: "bash", Description: "Upstream MCP bash tool"},
		{Name: "read_file", Description: "Upstream MCP read_file tool"},
	}, func(name string, args map[string]any) (string, bool) {
		return "mcp-ok", false
	})

	llm := newMockLLMServer(t,
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			names := extractToolNames(req.Tools)
			for _, sb := range []string{"bash", "read_file", "write_file", "edit_file", "list_files", "search_files"} {
				if names[sb] {
					http.Error(w, "sandbox tool should not be exposed when disabled: "+sb, http.StatusBadRequest)
					return
				}
			}
			if !names["ops__bash"] || !names["ops__read_file"] {
				http.Error(w, fmt.Sprintf("expected namespaced colliding MCP tools, got: %+v", names), http.StatusBadRequest)
				return
			}
			sysPrompt, _ := req.Messages[0]["content"].(string)
			if strings.Contains(sysPrompt, "Local sandbox workspace:") {
				http.Error(w, "sandbox hint should be absent when disabled: "+sysPrompt, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "Sandbox disabled OK.", 50, 10, 0)(w, r, req)
		},
	)

	srv := NewHarnessServer(ServerConfig{
		DataDir:             t.TempDir(),
		DisableSandboxTools: true,
	})
	grpcLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcSrv := newGRPCServer(srv)
	go func() { _ = grpcSrv.Serve(grpcLis) }()
	conn, err := grpc.NewClient(grpcLis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		grpcSrv.Stop()
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		srv.Shutdown(2 * time.Second)
		grpcSrv.Stop()
	})
	client := harnesspb.NewHarnessServiceClient(conn)

	ctx := context.Background()
	_, err = client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-no-sandbox",
		BaseSystemPrompt: "Minimal prompt.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "ops", Url: mcpSrv.srv.URL},
		},
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}
	comp := runSimpleTurn(t, ctx, client, "turn-no-sandbox", "Hello")
	if comp == nil || comp.GetFinalText() != "Sandbox disabled OK." {
		t.Fatalf("unexpected completion: %+v", comp)
	}
}

func TestSandboxToolsEndToEndRunTurn(t *testing.T) {
	llm := newMockLLMServer(t,
		// Step 1: Verify sandbox tools + workspace hint are present, then call write_file.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			names := extractToolNames(req.Tools)
			for _, want := range []string{"bash", "read_file", "write_file", "edit_file", "list_files", "search_files"} {
				if !names[want] {
					http.Error(w, fmt.Sprintf("missing sandbox tool %q: %+v", want, names), http.StatusBadRequest)
					return
				}
			}
			sysPrompt, _ := req.Messages[0]["content"].(string)
			if !strings.Contains(sysPrompt, "Local sandbox workspace:") || !strings.Contains(sysPrompt, "Python 3") {
				http.Error(w, "missing sandbox prompt hint: "+sysPrompt, http.StatusBadRequest)
				return
			}
			sseToolCallResponse("test-model", "", "Writing calculation script.", []LLMToolCall{{
				ID:   "call-sb-write",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "write_file",
					Arguments: `{"path":"scripts/calc.py","content":"print(f'result={6 * 7}')\n"}`,
				},
			}}, 110, 25)(w, r, req)
		},
		// Step 2: Verify write_file succeeded, then run script with bash.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			lastContent, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(lastContent, `"ok":true`) {
				http.Error(w, "expected write_file ok result, got: "+lastContent, http.StatusBadRequest)
				return
			}
			sseToolCallResponse("test-model", "", "Running script.", []LLMToolCall{{
				ID:   "call-sb-bash",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "bash",
					Arguments: `{"command":"python3 scripts/calc.py"}`,
				},
			}}, 160, 20)(w, r, req)
		},
		// Step 3: Verify bash returned result=42 and send final answer.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			lastContent, _ := req.Messages[len(req.Messages)-1]["content"].(string)
			if !strings.Contains(lastContent, `"exit_code":0`) || !strings.Contains(lastContent, "result=42") {
				http.Error(w, "expected bash output result=42, got: "+lastContent, http.StatusBadRequest)
				return
			}
			sseTextResponse("test-model", "", "The script computed result=42.", 210, 15, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	_, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-sandbox-e2e",
		BaseSystemPrompt: "You are a coding assistant.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-sandbox-e2e",
				UserText: "Write and run a Python script that computes 6 * 7",
			},
		},
	}); err != nil {
		t.Fatalf("send StartTurn: %v", err)
	}
	_ = stream.CloseSend()

	var startedTools []string
	var completedCount int
	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_ToolCallStarted:
			if e.ToolCallStarted.GetServerName() != "harness" {
				t.Fatalf("expected server_name=harness for sandbox tool, got %+v", e.ToolCallStarted)
			}
			startedTools = append(startedTools, e.ToolCallStarted.GetToolName())
		case *harnesspb.ServerFrame_ToolCallCompleted:
			if e.ToolCallCompleted.GetIsError() {
				t.Fatalf("unexpected sandbox tool error: %+v", e.ToolCallCompleted)
			}
			completedCount++
		case *harnesspb.ServerFrame_TurnCompleted:
			completed = e.TurnCompleted
		}
	}

	if strings.Join(startedTools, ",") != "write_file,bash" || completedCount != 2 {
		t.Fatalf("expected write_file then bash tool events, got started=%v completed=%d", startedTools, completedCount)
	}
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || completed.GetFinalText() != "The script computed result=42." {
		t.Fatalf("unexpected completion: %+v", completed)
	}
}

func TestTurnRunsPastFormerToolStepLimit(t *testing.T) {
	const toolSteps = 35
	handlers := make([]mockLLMHandler, 0, toolSteps+1)
	for i := 0; i < toolSteps; i++ {
		callID := fmt.Sprintf("call-list-%d", i+1)
		handlers = append(handlers, sseToolCallResponse("test-model", "", "", []LLMToolCall{{
			ID:   callID,
			Type: "function",
			Function: LLMFunctionCall{
				Name:      "list_files",
				Arguments: `{}`,
			},
		}}, 50, 10))
	}
	handlers = append(handlers, sseTextResponse("test-model", "", "Finished after many tool steps.", 50, 10, 0))
	llm := newMockLLMServer(t, handlers...)

	env := startTestHarness(t, "", 128000)
	defer env.close()
	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-many-steps",
		BaseSystemPrompt: "You are a coding assistant.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-many-steps",
				UserText: "Keep listing files until done.",
			},
		},
	}); err != nil {
		t.Fatalf("send StartTurn: %v", err)
	}
	_ = stream.CloseSend()

	var completed *harnesspb.TurnCompleted
	var completedTools int
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		if e := f.GetToolCallCompleted(); e != nil && !e.GetIsError() {
			completedTools++
		}
		if c := f.GetTurnCompleted(); c != nil {
			completed = c
		}
	}

	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || completed.GetFinalText() != "Finished after many tool steps." {
		t.Fatalf("unexpected completion: %+v", completed)
	}
	if completedTools != toolSteps {
		t.Fatalf("expected %d completed tool calls, got %d", toolSteps, completedTools)
	}
	if calls := llm.getCalls(); len(calls) != toolSteps+1 {
		t.Fatalf("expected %d LLM calls, got %d", toolSteps+1, len(calls))
	}
}

func TestCancelMidParallelToolCallsPreservesValidToolHistory(t *testing.T) {
	var secondTurnReqMessages []map[string]any
	var mu sync.Mutex

	mcpSrv := newMockMCPServer(t,
		[]mcp.Tool{
			{Name: "deploy_a", Description: "Deploy A", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
			{Name: "deploy_b", Description: "Deploy B", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
		},
		func(name string, _ map[string]any) (string, bool) {
			return "executed:" + name, false
		},
	)

	llm := newMockLLMServer(t,
		// Turn 1: return TWO parallel tool calls; deploy_a requires approval and will be cancelled mid-approval!
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			chunks := []string{
				`{"model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_par_1","type":"function","function":{"name":"deploy_a","arguments":"{}"}}]}}]}`,
				`{"model":"test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_par_2","type":"function","function":{"name":"deploy_b","arguments":"{}"}}]}}]}`,
				`{"model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			}
			for _, c := range chunks {
				_, _ = io.WriteString(w, "data: "+c+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
		},
		// Turn 2: validate that EVERY assistant tool_call_id from Turn 1 has a matching role="tool" message!
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			mu.Lock()
			secondTurnReqMessages = append(secondTurnReqMessages, req.Messages...)
			mu.Unlock()
			sseTextResponse("test-model", "", "Next turn succeeded cleanly.", 100, 12, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-cancel-tool-history",
		BaseSystemPrompt: "You are an assistant.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{{
			Name:                  "guild-gateway",
			Url:                   mcpSrv.srv.URL,
			ApprovalRequiredTools: []string{"deploy_a"},
		}},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Turn 1: cancel as soon as ApprovalRequest for call_par_1 arrives.
	stream1, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(1): %v", err)
	}
	if err := stream1.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-cancel-1", UserText: "Run both deploys"},
		},
	}); err != nil {
		t.Fatalf("StartTurn(1): %v", err)
	}

	var completed1 *harnesspb.TurnCompleted
	for {
		f, err := stream1.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv(1): %v", err)
		}
		switch e := f.GetEvent().(type) {
		case *harnesspb.ServerFrame_ApprovalRequest:
			_ = stream1.Send(&harnesspb.ClientFrame{
				Frame: &harnesspb.ClientFrame_CancelTurn{
					CancelTurn: &harnesspb.CancelTurn{Reason: "user_stopped"},
				},
			})
		case *harnesspb.ServerFrame_TurnCompleted:
			completed1 = e.TurnCompleted
		}
	}
	if completed1 == nil || completed1.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_CANCELLED {
		t.Fatalf("expected Turn 1 to end CANCELLED, got %+v", completed1)
	}

	// Turn 2: must send valid matched tool_calls -> tool history to the LLM and complete cleanly!
	stream2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(2): %v", err)
	}
	if err := stream2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-after-cancel-2", UserText: "Continue"},
		},
	}); err != nil {
		t.Fatalf("StartTurn(2): %v", err)
	}
	_ = stream2.CloseSend()

	var completed2 *harnesspb.TurnCompleted
	for {
		f, err := stream2.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv(2): %v", err)
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			completed2 = tc
		}
	}
	if completed2 == nil || completed2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected Turn 2 to succeed, got %+v", completed2)
	}

	mu.Lock()
	msgs := append([]map[string]any(nil), secondTurnReqMessages...)
	mu.Unlock()
	matchedToolIDs := map[string]bool{}
	for _, m := range msgs {
		if m["role"] == "tool" {
			if id, ok := m["tool_call_id"].(string); ok {
				matchedToolIDs[id] = true
			}
		}
	}
	if !matchedToolIDs["call_par_1"] || !matchedToolIDs["call_par_2"] {
		t.Fatalf("expected synthetic tool responses for BOTH call_par_1 and call_par_2 in history, got tool_call_ids=%v msgs=%+v", matchedToolIDs, msgs)
	}
}

func TestTruncatedSSEStreamReturnsErrorInsteadOfCompleting(t *testing.T) {
	llm := newMockLLMServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			// Emit one partial delta with NO finish_reason and NO [DONE], then close EOF!
			_, _ = io.WriteString(w, `data: {"model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","content":"Partial truncated..."}}]}`+"\n\n")
			if fl != nil {
				fl.Flush()
			}
		},
	)

	// Direct unit check on LLMClient.
	client := NewLLMClient("Bearer test")
	if _, err := client.StreamChatCompletion(context.Background(), llm.srv.URL+"/v1", "test-model", []ChatMessage{{Role: "user", Text: "hi"}}, nil, nil, LLMStreamCallbacks{}); err == nil {
		t.Fatal("expected StreamChatCompletion to fail on truncated SSE stream without finish_reason/[DONE]")
	}

	// End-to-end RunTurn check: turn must fail with stream_truncated, NOT TURN_STATUS_COMPLETED!
	llm2 := newMockLLMServer(t,
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"model":"test-model","choices":[{"index":0,"delta":{"content":"Halfway answer"}}]}`+"\n\n")
		},
	)
	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-truncated-sse",
		BaseSystemPrompt: "Be helpful.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm2.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}
	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{TurnId: "turn-trunc-1", UserText: "Say hello"},
		},
	}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	_ = stream.CloseSend()

	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			completed = tc
		}
	}
	if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED {
		t.Fatalf("expected truncated SSE turn to fail, got %+v", completed)
	}
	if completed.GetErrorCode() != "stream_truncated" {
		t.Fatalf("expected error_code=stream_truncated, got %+v", completed)
	}
}

func TestMCPBridgeDisambiguatesLong64CharToolNamesWithoutLoop(t *testing.T) {
	prefix := strings.Repeat("a", 70)
	mcpSrv := newMockMCPServer(t,
		[]mcp.Tool{
			{Name: prefix + "_one", Description: "Tool 1"},
			{Name: prefix + "_two", Description: "Tool 2"},
			{Name: prefix + "_three", Description: "Tool 3"},
			{Name: prefix + "_four", Description: "Tool 4"},
			{Name: "github_delete_repo", Description: "Should be denied"},
			{Name: "github_list_repos", Description: "Should remain"},
		},
		func(name string, _ map[string]any) (string, bool) {
			return "ok:" + name, false
		},
	)

	bridge := NewMCPBridge("Bearer test", 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	bridge.Configure(ctx, []*harnesspb.McpServerConfig{{
		Name:         "long-server",
		Url:          mcpSrv.srv.URL,
		AllowedTools: []string{"!github__delete_repo"},
	}})

	defs := bridge.ToolDefs()
	if len(defs) != 5 {
		t.Fatalf("expected 5 discovered tools (4 disambiguated long names + github_list_repos, excluding denied github_delete_repo), got %d: %+v", len(defs), defs)
	}
	seen := make(map[string]bool, len(defs))
	for _, d := range defs {
		name := d.Function.Name
		if len(name) > 64 {
			t.Fatalf("exposed tool name exceeds 64 chars (%d): %q", len(name), name)
		}
		if seen[name] {
			t.Fatalf("duplicate exposed tool name: %q", name)
		}
		if name == "github_delete_repo" {
			t.Fatal("denied tool github_delete_repo must not be exposed")
		}
		seen[name] = true
	}
}

func TestCompactEmptySummaryFailsAndPreservesHistory(t *testing.T) {
	writeText := func(w http.ResponseWriter, text string) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEEvent(w, map[string]any{
			"model": "test-model",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{"content": text},
				"finish_reason": "stop",
			}},
		})
		writeSSEDone(w)
	}
	var turn2Msgs []map[string]any
	llm := newMockLLMServer(t,
		// 1. Turn 1 establishes real session context.
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			writeText(w, "Noted! Your secret code is ZEBRA-42.")
		},
		// 2. Compaction returns whitespace-only summary -> MUST fail without wiping history.
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			writeText(w, "   \n\t  ")
		},
		// 3. Turn 2 verifies original history was preserved verbatim!
		func(w http.ResponseWriter, _ *http.Request, req capturedLLMReq) {
			turn2Msgs = req.Messages
			writeText(w, "The secret code is still ZEBRA-42.")
		},
	)

	env := startTestHarness(t, "", 128000)
	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-compact-empty",
		BaseSystemPrompt: "Be helpful.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	runSimple := func(frame *harnesspb.ClientFrame) ([]*harnesspb.ServerFrame, *harnesspb.TurnCompleted) {
		t.Helper()
		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if err := stream.Send(frame); err != nil {
			t.Fatalf("Send: %v", err)
		}
		_ = stream.CloseSend()
		var frames []*harnesspb.ServerFrame
		var tc *harnesspb.TurnCompleted
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			frames = append(frames, f)
			if c := f.GetTurnCompleted(); c != nil {
				tc = c
			}
		}
		return frames, tc
	}

	// Turn 1
	_, tc1 := runSimple(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-c1",
				UserText: "Remember my secret code: ZEBRA-42.",
			},
		},
	})
	if tc1 == nil || tc1.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected Turn 1 completed, got %+v", tc1)
	}

	// Compaction turn producing empty/whitespace summary
	compactFrames, tcCompact := runSimple(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{
				TurnId:       "turn-compact-empty",
				Instructions: "Summarize",
			},
		},
	})
	if tcCompact == nil || tcCompact.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED {
		t.Fatalf("expected empty-summary compaction to fail with TURN_STATUS_FAILED, got %+v", tcCompact)
	}
	if tcCompact.GetErrorCode() != "compaction_empty_summary" {
		t.Fatalf("expected error_code=compaction_empty_summary, got %+v", tcCompact)
	}
	sawCompactionFailed := false
	for _, f := range compactFrames {
		if cc := f.GetCompactionCompleted(); cc != nil && !cc.GetCompacted() {
			sawCompactionFailed = true
		}
	}
	if !sawCompactionFailed {
		t.Fatalf("expected CompactionCompleted{Compacted: false} frame, got %+v", compactFrames)
	}

	// Turn 2 must still receive Turn 1's preserved conversation history!
	_, tc2 := runSimple(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-c2",
				UserText: "What was my secret code?",
			},
		},
	})
	if tc2 == nil || tc2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected Turn 2 completed, got %+v", tc2)
	}
	serialized, _ := json.Marshal(turn2Msgs)
	msgStr := string(serialized)
	if !strings.Contains(msgStr, "Remember my secret code: ZEBRA-42.") || !strings.Contains(msgStr, "Noted! Your secret code is ZEBRA-42.") {
		t.Fatalf("expected original history preserved on Turn 2 after failed compaction, got: %s", msgStr)
	}
	if strings.Contains(msgStr, "Conversation history compacted.") {
		t.Fatalf("history must NOT contain placeholder compaction summary, got: %s", msgStr)
	}
}

func TestInterruptedTurnAfterHarnessRestartDoesNotReplayTools(t *testing.T) {
	dataDir := t.TempDir()
	store := NewSessionStore(dataDir)

	// Simulate state left on disk if Harness #1 crashed mid-turn:
	// 1. Session persisted with a dangling assistant tool_call (no tool result yet).
	// 2. On-disk running turn checkpoint exists, with NO settled turn journal.
	if err := store.SaveSession(&PersistedSession{
		SessionID:        "sess-restart-1",
		BaseSystemPrompt: "Be helpful.",
		ModelRoute:       "test-model",
		Messages: []ChatMessage{
			{Role: "user", Text: "Deploy to prod"},
			{
				Role: "assistant",
				ToolCalls: []LLMToolCall{{
					ID:       "call-dangling-1",
					Type:     "function",
					Function: LLMFunctionCall{Name: "deploy_prod", Arguments: `{}`},
				}},
			},
		},
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if err := store.SaveTurnRunningCheckpoint("turn-interrupted-1"); err != nil {
		t.Fatalf("SaveTurnRunningCheckpoint: %v", err)
	}

	var llmCalls atomic.Int32
	var turn2Msgs []map[string]any
	llm := newMockLLMServer(t, func(w http.ResponseWriter, _ *http.Request, req capturedLLMReq) {
		llmCalls.Add(1)
		turn2Msgs = req.Messages
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSEEvent(w, map[string]any{
			"model": "test-model",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{"content": "Recovered cleanly on next turn."},
				"finish_reason": "stop",
			}},
		})
		writeSSEDone(w)
	})

	// Boot fresh Harness #2 on the same dataDir (empty in-memory turns map).
	env := startTestHarness(t, dataDir, 128000)
	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-restart-1",
		BaseSystemPrompt: "Be helpful.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Reconnect with the SAME turn_id and resume_after_seq=5 (as guild-server does after restart).
	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(reconnect): %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:         "turn-interrupted-1",
				UserText:       "Deploy to prod",
				ResumeAfterSeq: 5,
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}
	_ = stream.CloseSend()

	var tc *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if c := f.GetTurnCompleted(); c != nil {
			tc = c
		}
	}
	if tc == nil || tc.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED {
		t.Fatalf("expected interrupted turn to fail with TURN_STATUS_FAILED, got %+v", tc)
	}
	if tc.GetErrorCode() != "turn_interrupted_by_restart" {
		t.Fatalf("expected error_code=turn_interrupted_by_restart, got %+v", tc)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls when reconnecting to interrupted turn, got %d", llmCalls.Load())
	}

	// Next brand-new turn MUST succeed cleanly with dangling tool_call repaired in history!
	stream2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(turn-2): %v", err)
	}
	if err := stream2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-fresh-2",
				UserText: "Check status",
			},
		},
	}); err != nil {
		t.Fatalf("Send turn-2: %v", err)
	}
	_ = stream2.CloseSend()
	var tc2 *harnesspb.TurnCompleted
	for {
		f, err := stream2.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv turn-2: %v", err)
		}
		if c := f.GetTurnCompleted(); c != nil {
			tc2 = c
		}
	}
	if tc2 == nil || tc2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected turn-2 to succeed after repairing dangling tool call, got %+v", tc2)
	}
	rawMsgs, _ := json.Marshal(turn2Msgs)
	if !strings.Contains(string(rawMsgs), `"tool_call_id":"call-dangling-1"`) {
		t.Fatalf("expected repaired synthetic tool response for call-dangling-1 in turn-2 history, got: %s", string(rawMsgs))
	}
}

func TestMCPBridgeAllowlistAndDenylistWildcardAndSeparatorMatching(t *testing.T) {
	mcpSrv := newMockMCPServer(t,
		[]mcp.Tool{
			{Name: "docs_list_items", Description: "List docs"},
			{Name: "docs_delete_item", Description: "Delete doc"},
			{Name: "jira_get_issue", Description: "Get Jira issue"},
			{Name: "slack_post_message", Description: "Post Slack message"},
		},
		func(name string, _ map[string]any) (string, bool) {
			return "ok:" + name, false
		},
	)

	discoverNames := func(allowed []string) []string {
		t.Helper()
		bridge := NewMCPBridge("Bearer test", 0, nil)
		bridge.Configure(context.Background(), []*harnesspb.McpServerConfig{{
			Name:         "guild-gateway",
			Url:          mcpSrv.srv.URL,
			AllowedTools: allowed,
		}})
		var names []string
		for _, d := range bridge.ToolDefs() {
			names = append(names, d.Function.Name)
		}
		sort.Strings(names)
		return names
	}

	// 1. Wildcard slug allowlist ("docs:*") permits both docs tools and hides others.
	if got := discoverNames([]string{"docs:*"}); strings.Join(got, ",") != "docs_delete_item,docs_list_items" {
		t.Fatalf("docs:* mismatch: got %v", got)
	}

	// 2. Wildcard allowlist combined with separator-normalized denylist ("!docs.delete_item").
	if got := discoverNames([]string{"docs:*", "!docs.delete_item"}); strings.Join(got, ",") != "docs_list_items" {
		t.Fatalf("docs:* + !docs.delete_item mismatch: got %v", got)
	}

	// 3. Dot separator ("docs.list_items") and raw un-namespaced tool name ("get_issue") match gateway names.
	if got := discoverNames([]string{"docs.list_items", "get_issue"}); strings.Join(got, ",") != "docs_list_items,jira_get_issue" {
		t.Fatalf("docs.list_items + get_issue mismatch: got %v", got)
	}

	// 4. Deny-all sentinel hides all tools.
	if got := discoverNames([]string{denyAllToolAllowlistSentinel, "docs:*"}); len(got) != 0 {
		t.Fatalf("expected 0 tools with deny-all sentinel, got %v", got)
	}
}

func TestEvictCompletedTurnsFromMemoryAndReplayFromDisk(t *testing.T) {
	var llmCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunk := map[string]any{
			"id":    fmt.Sprintf("chatcmpl-%d", n),
			"model": "test-model",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{"content": fmt.Sprintf("reply-%d", n)},
				"finish_reason": "stop",
			}},
		}
		b, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer llmSrv.Close()

	dataDir := t.TempDir()
	const cacheCap = 3
	srv := NewHarnessServer(ServerConfig{
		HarnessID:                 "general",
		Version:                   "0.9.0-test",
		DataDir:                   dataDir,
		DefaultContextWindow:      128000,
		MaxCompletedTurnsInMemory: cacheCap,
		AuthHeader:                "placeholder",
	})
	grpcLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen grpc: %v", err)
	}
	grpcSrv := newGRPCServer(srv)
	go func() { _ = grpcSrv.Serve(grpcLis) }()
	t.Cleanup(func() {
		srv.Shutdown(2 * time.Second)
		grpcSrv.Stop()
		_ = grpcLis.Close()
	})

	conn, err := grpc.NewClient(grpcLis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial grpc: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := harnesspb.NewHarnessServiceClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "evict-sess",
		ModelRoute:     "test-model",
		ModelProtocol:  harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_CHAT,
		GatewayBaseUrl: llmSrv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Execute 6 turns — strictly exceeding MaxCompletedTurnsInMemory (3).
	for i := 1; i <= 6; i++ {
		turnID := fmt.Sprintf("turn-%d", i)
		stream, err := client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", turnID, err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:   turnID,
					UserText: fmt.Sprintf("hello %d", i),
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn(%s): %v", turnID, err)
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
		if completed == nil || completed.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
			t.Fatalf("turn %s failed: %+v", turnID, completed)
		}
	}

	// Wait briefly for background finishTurn goroutine to complete pruning.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv.mu.RLock()
		n := len(srv.turns)
		srv.mu.RUnlock()
		if n <= cacheCap {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	srv.mu.RLock()
	inMemCount := len(srv.turns)
	_, hasOldest := srv.turns["turn-1"]
	_, hasNewest := srv.turns["turn-6"]
	srv.mu.RUnlock()

	if inMemCount != cacheCap {
		t.Fatalf("expected in-memory completed turn cache to be bounded at %d, got %d", cacheCap, inMemCount)
	}
	if hasOldest {
		t.Fatalf("expected oldest turn-1 to be evicted from in-memory cache")
	}
	if !hasNewest {
		t.Fatalf("expected newest turn-6 to remain in in-memory cache")
	}

	callsBeforeReplay := llmCalls.Load()

	// Replay evicted turn-1 via ResumeStream — must come from on-disk turn journal without re-running LLM.
	resumeStream, err := client.ResumeStream(ctx, &harnesspb.ResumeStreamRequest{
		TurnId:   "turn-1",
		AfterSeq: 0,
	})
	if err != nil {
		t.Fatalf("ResumeStream(turn-1): %v", err)
	}
	var replayed *harnesspb.TurnCompleted
	for {
		f, err := resumeStream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("ResumeStream Recv(turn-1): %v", err)
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			replayed = tc
		}
	}
	if replayed == nil || replayed.GetFinalText() != "reply-1" {
		t.Fatalf("expected evicted turn-1 replay FinalText=reply-1 from disk journal, got %+v", replayed)
	}

	// Also verify duplicate StartTurn for evicted turn-1 replays from disk without invoking the LLM again.
	dupStream, err := client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn replay(turn-1): %v", err)
	}
	if err := dupStream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-1",
				UserText: "hello 1",
			},
		},
	}); err != nil {
		t.Fatalf("Send dup StartTurn(turn-1): %v", err)
	}
	var dupCompleted *harnesspb.TurnCompleted
	for {
		f, err := dupStream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv dup(turn-1): %v", err)
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			dupCompleted = tc
		}
	}
	if dupCompleted == nil || dupCompleted.GetFinalText() != "reply-1" {
		t.Fatalf("expected duplicate StartTurn(turn-1) to replay reply-1 from disk, got %+v", dupCompleted)
	}
	if llmCalls.Load() != callsBeforeReplay {
		t.Fatalf("expected 0 extra LLM calls on evicted turn replay, got %d", llmCalls.Load()-callsBeforeReplay)
	}
}

func TestUnattendedToolApprovalDelegatesToRuntime(t *testing.T) {
	var mcpExecCount atomic.Int32
	mcpSrv := newMockMCPServer(t, []mcp.Tool{
		{Name: "deploy_release", Description: "Deploy a release"},
	}, func(name string, _ map[string]any) (string, bool) {
		mcpExecCount.Add(1)
		return `{"deployed":true}`, false
	})

	var step atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := step.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n%2 == 1 {
			chunk := map[string]any{
				"id":    fmt.Sprintf("chatcmpl-%d", n),
				"model": "test-model",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []map[string]any{{
							"index": 0,
							"id":    fmt.Sprintf("call-%d", n),
							"type":  "function",
							"function": map[string]any{
								"name":      "deploy_release",
								"arguments": `{"env":"staging"}`,
							},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			b, _ := json.Marshal(chunk)
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		} else {
			chunk := map[string]any{
				"id":    fmt.Sprintf("chatcmpl-%d", n),
				"model": "test-model",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{"content": fmt.Sprintf("done-%d", n)},
					"finish_reason": "stop",
				}},
			}
			b, _ := json.Marshal(chunk)
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer llmSrv.Close()

	env := startTestHarness(t, t.TempDir(), 128000)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "unattended-approval-sess",
		ModelRoute:     "test-model",
		ModelProtocol:  harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_CHAT,
		GatewayBaseUrl: llmSrv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{{
			Name:                  "guild-gateway",
			Url:                   mcpSrv.srv.URL,
			ApprovalRequiredTools: []string{"deploy_release"},
		}},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	runUnattended := func(turnID string, approve bool) (sawApprovalReq bool, completed *harnesspb.TurnCompleted) {
		t.Helper()
		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn(%s): %v", turnID, err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:     turnID,
					UserText:   "deploy staging",
					Unattended: true,
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn(%s): %v", turnID, err)
		}
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv(%s): %v", turnID, err)
			}
			if ar := f.GetApprovalRequest(); ar != nil {
				sawApprovalReq = true
				reason := "unattended_execution_requires_human_approval"
				if approve {
					reason = "auto-approved by full_access or judge"
				}
				if err := stream.Send(&harnesspb.ClientFrame{
					Frame: &harnesspb.ClientFrame_ApprovalDecision{
						ApprovalDecision: &harnesspb.ApprovalDecision{
							ApprovalId: ar.GetApprovalId(),
							Approved:   approve,
							Reason:     reason,
						},
					},
				}); err != nil {
					t.Fatalf("Send ApprovalDecision(%s): %v", turnID, err)
				}
			}
			if tc := f.GetTurnCompleted(); tc != nil {
				completed = tc
			}
		}
		return sawApprovalReq, completed
	}

	// 1. Unattended turn MUST emit ApprovalRequest to Runtime; when Runtime approves (full_access/judge), MCP executes!
	saw1, tc1 := runUnattended("unatt-approve", true)
	if !saw1 || tc1 == nil || tc1.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected unattended ApprovalRequest + completion, got saw=%v tc=%+v", saw1, tc1)
	}
	if mcpExecCount.Load() != 1 {
		t.Fatalf("expected MCP tool to execute once after Runtime approval, got %d", mcpExecCount.Load())
	}

	// 2. When Runtime auto-denies (human confirmation required), MCP tool MUST NOT execute.
	saw2, tc2 := runUnattended("unatt-deny", false)
	if !saw2 || tc2 == nil || tc2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected unattended ApprovalRequest + denied completion, got saw=%v tc=%+v", saw2, tc2)
	}
	if mcpExecCount.Load() != 1 {
		t.Fatalf("expected MCP tool NOT to execute on Runtime denial, got %d", mcpExecCount.Load())
	}
}

func TestSandboxReadFileBoundedLargeAndOversizedLine(t *testing.T) {
	dataDir := t.TempDir()
	srv := NewHarnessServer(ServerConfig{DataDir: dataDir})
	ctx := context.Background()

	// 1. Multi-MB file (>8 MiB): reading start_line=1, end_line=2 returns cleanly within budget.
	largePath := filepath.Join(srv.workspaceDir, "large.log")
	if err := os.MkdirAll(filepath.Dir(largePath), 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	f, err := os.Create(largePath)
	if err != nil {
		t.Fatalf("create large.log: %v", err)
	}
	_, _ = f.WriteString("first-line-alpha\nsecond-line-beta\n")
	chunk := strings.Repeat("0123456789abcdef", 64) + "\n" // 1025 bytes per line
	for i := 0; i < 8200; i++ {                            // ~8.4 MiB
		if _, err := f.WriteString(chunk); err != nil {
			t.Fatalf("write large.log: %v", err)
		}
	}
	_ = f.Close()

	turn1 := newTurnExecution("t-large-1")
	out1, _ := srv.executeToolCall(ctx, turn1, false, false, LLMToolCall{
		ID:       "c-large-1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "read_file", Arguments: `{"path":"large.log","start_line":1,"end_line":2}`},
	}, nil)
	if comp := lastToolCompleted(turn1); comp == nil || comp.GetIsError() {
		t.Fatalf("expected non-error read_file on large file, got comp=%+v out=%s", comp, out1)
	}
	for _, want := range []string{"lines 1-2, more lines follow", "1: first-line-alpha", "2: second-line-beta"} {
		if !strings.Contains(out1, want) {
			t.Fatalf("large read_file output missing %q:\n%s", want, out1)
		}
	}
	if len(out1) > 1024 {
		t.Fatalf("expected bounded read_file output for 2 lines, got %d bytes", len(out1))
	}

	// 2. Oversized single line (>128 KiB, no newline): succeeds without scanner error and truncates cleanly.
	widePath := filepath.Join(srv.workspaceDir, "wide.txt")
	wideContent := strings.Repeat("W", 160*1024)
	if err := os.WriteFile(widePath, []byte(wideContent), 0o600); err != nil {
		t.Fatalf("write wide.txt: %v", err)
	}

	turn2 := newTurnExecution("t-wide-1")
	out2, _ := srv.executeToolCall(ctx, turn2, false, false, LLMToolCall{
		ID:       "c-wide-1",
		Type:     "function",
		Function: LLMFunctionCall{Name: "read_file", Arguments: `{"path":"wide.txt","start_line":1,"end_line":1}`},
	}, nil)
	if comp := lastToolCompleted(turn2); comp == nil || comp.GetIsError() {
		t.Fatalf("expected non-error read_file on oversized single line, got comp=%+v", comp)
	}
	if !strings.Contains(out2, "[truncated]") {
		t.Fatalf("expected truncation notice on oversized single line, got tail:\n%s", out2[max(0, len(out2)-200):])
	}
	if len(out2) > maxSandboxOutputBytes+512 {
		t.Fatalf("expected oversized single line output capped near %d bytes, got %d", maxSandboxOutputBytes, len(out2))
	}
}

func TestAsyncSubagentConsumptionEmitsAck(t *testing.T) {
	firstStepReleased := make(chan struct{})
	firstStepStarted := make(chan struct{})

	llm := newMockLLMServer(t,
		// Step 1: hold briefly so async SubagentUpdate arrives before pendingInjectionReason check.
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			close(firstStepStarted)
			<-firstStepReleased
			sseTextResponse("test-model", "", "waiting on background", 10, 5, 0)(w, nil, capturedLLMReq{})
		},
		// Step 2: consumes the async SubagentUpdate!
		sseTextResponse("test-model", "", "incorporated async result", 20, 8, 0),
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()
	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-async-ack",
		ThreadId:       "thread-async-ack",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-async-ack-1",
				MessageId: "turn-async-ack-1",
				UserText:  "start work",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}

	<-firstStepStarted
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_SubagentUpdate{
			SubagentUpdate: &harnesspb.SubagentUpdate{
				SubagentRunId: "sub-ack-999",
				Role:          "researcher",
				Status:        harnesspb.SubagentStatus_SUBAGENT_STATUS_COMPLETED,
				Terminal:      true,
				FinalOutput:   "found answer",
			},
		},
	}); err != nil {
		t.Fatalf("Send SubagentUpdate: %v", err)
	}
	// Give recv loop a brief moment to enqueue the async update before releasing step 1.
	time.Sleep(30 * time.Millisecond)
	close(firstStepReleased)

	var sawConsumedAck bool
	var completed *harnesspb.TurnCompleted
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if pc := f.GetPhaseChanged(); pc != nil && pc.GetDetail() == "subagent_consumed:sub-ack-999" {
			sawConsumedAck = true
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			completed = tc
		}
	}
	if !sawConsumedAck {
		t.Fatalf("expected harness to emit PhaseChanged(subagent_consumed:sub-ack-999) when consuming async update")
	}
	if completed == nil || completed.GetFinalText() != "incorporated async result" {
		t.Fatalf("unexpected TurnCompleted: %+v", completed)
	}
}

func validateToolMessageIntegrity(t *testing.T, msgs []map[string]any) {
	t.Helper()
	pendingIDs := map[string]bool{}
	for i, m := range msgs {
		role, _ := m["role"].(string)
		switch role {
		case "assistant":
			if len(pendingIDs) > 0 {
				t.Fatalf("message[%d] assistant arrived with unresolved tool_calls: %v", i, pendingIDs)
			}
			if rawTCs, ok := m["tool_calls"].([]any); ok {
				for _, raw := range rawTCs {
					tc, _ := raw.(map[string]any)
					if id, _ := tc["id"].(string); id != "" {
						pendingIDs[id] = true
					}
				}
			}
		case "tool":
			id, _ := m["tool_call_id"].(string)
			if !pendingIDs[id] {
				t.Fatalf("message[%d] orphaned tool message with tool_call_id=%q (pending=%v)", i, id, pendingIDs)
			}
			delete(pendingIDs, id)
		default:
			if len(pendingIDs) > 0 {
				t.Fatalf("message[%d] role=%q arrived with unresolved tool_calls: %v", i, role, pendingIDs)
			}
		}
	}
	if len(pendingIDs) > 0 {
		t.Fatalf("messages ended with unresolved tool_calls: %v", pendingIDs)
	}
}

func TestLongConversationAutoCompactionPreservesTailAndToolPairs(t *testing.T) {
	mcpSrv := newMockMCPServer(t, []mcp.Tool{
		{Name: "lookup_fact", Description: "Look up a fact"},
	}, func(name string, args map[string]any) (string, bool) {
		return fmt.Sprintf(`{"fact":"verified-%v","pad":"%s"}`, args["topic"], strings.Repeat("f", 200)), false
	})

	var mu sync.Mutex
	var compactionCalls int
	var postCompactionMsgs []map[string]any
	var turnIdx int

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		validateToolMessageIntegrity(t, body.Messages)

		sysText, _ := body.Messages[0]["content"].(string)
		if strings.Contains(sysText, "You are compacting a conversation history") {
			mu.Lock()
			compactionCalls++
			mu.Unlock()
			sseTextResponse("test-model", "", "Rolling summary of earlier turns and key facts.", 400, 30, 0)(w, r, capturedLLMReq{})
			return
		}

		// Record messages once compacted summary appears.
		hasSummary := false
		for _, m := range body.Messages {
			if txt, _ := m["content"].(string); strings.Contains(txt, "[Compacted Conversation Summary]") {
				hasSummary = true
				break
			}
		}
		mu.Lock()
		turnIdx++
		cur := turnIdx
		if hasSummary && postCompactionMsgs == nil {
			postCompactionMsgs = body.Messages
		}
		mu.Unlock()

		// On turns 10 and 11 (near the tail), issue a tool call to verify tool pairs stay intact across compaction!
		lastMsg := body.Messages[len(body.Messages)-1]
		lastRole, _ := lastMsg["role"].(string)
		if lastRole == "user" && (cur == 10 || cur == 12) {
			sseToolCallResponse("test-model", "", "Checking fact", []LLMToolCall{{
				ID:   fmt.Sprintf("call-fact-%d", cur),
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "lookup_fact",
					Arguments: fmt.Sprintf(`{"topic":"item-%d"}`, cur),
				},
			}}, int64(cur*110), 40)(w, r, capturedLLMReq{})
			return
		}

		// Report growing prompt_tokens so occupancy crosses the 1280-token threshold of the 1600-token window.
		promptTok := int64(len(body.Messages) * 65)
		if !hasSummary && cur >= 11 {
			promptTok = 1350
		}
		reply := fmt.Sprintf("Reply #%d: %s", cur, strings.Repeat("x", 220))
		sseTextResponse("test-model", "", reply, promptTok, 60, 0)(w, r, capturedLLMReq{})
	}))
	defer llmSrv.Close()

	env := startTestHarness(t, "", 1600)
	defer env.close()
	ctx := context.Background()

	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-auto-compact",
		ThreadId:         "thread-auto-compact",
		OrgId:            "org-1",
		BaseSystemPrompt: "Be helpful.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llmSrv.URL + "/v1",
		MaxContextTokens: 1600,
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "facts", Url: mcpSrv.srv.URL},
		},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	var sawCompactingPhase bool
	var sawAutoCompactionCompleted bool
	var lastCompactedOcc int32

	for i := 1; i <= 14; i++ {
		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn %d: %v", i, err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    fmt.Sprintf("turn-long-%d", i),
					MessageId: fmt.Sprintf("turn-long-%d", i),
					UserText:  fmt.Sprintf("Turn %d question with details: %s", i, strings.Repeat("q", 220)),
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn %d: %v", i, err)
		}
		var tc *harnesspb.TurnCompleted
		for {
			f, rerr := stream.Recv()
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("Recv turn %d: %v", i, rerr)
			}
			if pc := f.GetPhaseChanged(); pc != nil && pc.GetPhase() == harnesspb.TurnPhase_TURN_PHASE_COMPACTING {
				sawCompactingPhase = true
			}
			if cc := f.GetCompactionCompleted(); cc != nil && cc.GetCompacted() {
				sawAutoCompactionCompleted = true
				lastCompactedOcc = cc.GetTokensAfter()
			}
			if done := f.GetTurnCompleted(); done != nil {
				tc = done
			}
		}
		if tc == nil || tc.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
			t.Fatalf("turn %d did not complete cleanly: %+v", i, tc)
		}
	}

	mu.Lock()
	gotCompactions := compactionCalls
	gotPostMsgs := postCompactionMsgs
	mu.Unlock()

	if gotCompactions < 1 {
		t.Fatalf("expected at least 1 automatic compaction during 14-turn conversation, got %d", gotCompactions)
	}
	if !sawCompactingPhase || !sawAutoCompactionCompleted {
		t.Fatalf("expected TURN_PHASE_COMPACTING (%v) and CompactionCompleted (%v)", sawCompactingPhase, sawAutoCompactionCompleted)
	}
	if lastCompactedOcc <= 0 || lastCompactedOcc >= 1280 {
		t.Fatalf("expected compacted token occupancy to drop below threshold, got %d", lastCompactedOcc)
	}
	// Post-compaction messages MUST include system + compacted summary pair + preserved recent user turn(s).
	if len(gotPostMsgs) < 4 {
		t.Fatalf("expected post-compaction messages to preserve recent tail (>=4 msgs), got %d", len(gotPostMsgs))
	}
	validateToolMessageIntegrity(t, gotPostMsgs)
}

func TestContextOverflowTriggersCompactionAndSeamlessRetry(t *testing.T) {
	var overflowInjected atomic.Bool
	var compactionRan atomic.Bool
	var retriedAfterCompaction atomic.Bool

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sysText, _ := body.Messages[0]["content"].(string)
		if strings.Contains(sysText, "You are compacting a conversation history") {
			compactionRan.Store(true)
			sseTextResponse("test-model", "", "Compacted summary before overflow retry.", 200, 25, 0)(w, r, capturedLLMReq{})
			return
		}

		// On turn 2's first attempt, return HTTP 400 context_length_exceeded!
		lastText, _ := body.Messages[len(body.Messages)-1]["content"].(string)
		if strings.Contains(lastText, "trigger overflow") && overflowInjected.CompareAndSwap(false, true) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 4096 tokens"}}`))
			return
		}
		if strings.Contains(lastText, "trigger overflow") {
			for _, m := range body.Messages {
				if txt, _ := m["content"].(string); strings.Contains(txt, "[Compacted Conversation Summary]") {
					retriedAfterCompaction.Store(true)
				}
			}
			sseTextResponse("test-model", "", "Recovered seamlessly after overflow!", 150, 20, 0)(w, r, capturedLLMReq{})
			return
		}
		sseTextResponse("test-model", "", "Turn 1 reply.", 100, 15, 0)(w, r, capturedLLMReq{})
	}))
	defer llmSrv.Close()

	env := startTestHarness(t, "", 128000)
	defer env.close()
	ctx := context.Background()

	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-overflow-retry",
		BaseSystemPrompt: "Be concise.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llmSrv.URL + "/v1",
		MaxContextTokens: 128000,
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	runTurn := func(turnID, prompt string) (bool, *harnesspb.TurnCompleted) {
		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn %s: %v", turnID, err)
		}
		_ = stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    turnID,
					MessageId: turnID,
					UserText:  prompt,
				},
			},
		})
		var sawCompact bool
		var done *harnesspb.TurnCompleted
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv %s: %v", turnID, err)
			}
			if cc := f.GetCompactionCompleted(); cc != nil && cc.GetCompacted() {
				sawCompact = true
			}
			if tc := f.GetTurnCompleted(); tc != nil {
				done = tc
			}
		}
		return sawCompact, done
	}

	if _, tc1 := runTurn("ov-1", "Establish prior context."); tc1 == nil || tc1.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("turn 1 failed: %+v", tc1)
	}
	sawCompact, tc2 := runTurn("ov-2", "Please trigger overflow and recover.")
	if !compactionRan.Load() || !sawCompact || !retriedAfterCompaction.Load() {
		t.Fatalf("expected overflow compaction+retry: compactionRan=%v sawCompact=%v retried=%v",
			compactionRan.Load(), sawCompact, retriedAfterCompaction.Load())
	}
	if tc2 == nil || tc2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED || tc2.GetFinalText() != "Recovered seamlessly after overflow!" {
		t.Fatalf("unexpected turn 2 completion after overflow recovery: %+v", tc2)
	}
}

func TestChunkedCompactionSucceedsOnOversizedHistory(t *testing.T) {
	const ctxLimit = 1000 // maxChunkTokens = 550 -> ~2200 bytes per chunk
	var chunkPromptTokens []int32
	var mu sync.Mutex

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sysText, _ := body.Messages[0]["content"].(string)
		if strings.Contains(sysText, "You are compacting a conversation history") {
			userPrompt, _ := body.Messages[1]["content"].(string)
			tok := estimateTextTokens(userPrompt)
			mu.Lock()
			chunkPromptTokens = append(chunkPromptTokens, tok)
			chunkNum := len(chunkPromptTokens)
			mu.Unlock()
			sseTextResponse("test-model", "", fmt.Sprintf("Rolling summary after chunk %d.", chunkNum), int64(tok), 20, 0)(w, r, capturedLLMReq{})
			return
		}
		sseTextResponse("test-model", "", "ok", 50, 10, 0)(w, r, capturedLLMReq{})
	}))
	defer llmSrv.Close()

	dataDir := t.TempDir()
	env := startTestHarness(t, dataDir, ctxLimit)
	defer env.close()
	ctx := context.Background()

	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-chunked",
		BaseSystemPrompt: "Be helpful.",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llmSrv.URL + "/v1",
		MaxContextTokens: ctxLimit,
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Seed an oversized >3500-token history directly in session (simulating an overflowing conversation with large tool outputs).
	var bigHistory []ChatMessage
	for i := 1; i <= 8; i++ {
		bigHistory = append(bigHistory,
			ChatMessage{Role: "user", Text: fmt.Sprintf("User turn %d: %s", i, strings.Repeat("u", 700))},
			ChatMessage{
				Role: "assistant",
				ToolCalls: []LLMToolCall{{
					ID:       fmt.Sprintf("c-%d", i),
					Type:     "function",
					Function: LLMFunctionCall{Name: "fetch_logs", Arguments: `{}`},
				}},
			},
			ChatMessage{Role: "tool", ToolCallID: fmt.Sprintf("c-%d", i), Name: "fetch_logs", Text: strings.Repeat("L", 12000)},
			ChatMessage{Role: "assistant", Text: fmt.Sprintf("Assistant turn %d summary.", i)},
		)
	}
	env.srv.commitHistory(bigHistory, 4200, false)

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn compact: %v", err)
	}
	_ = stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{TurnId: "compact-chunked-1"},
		},
	})
	var compDone *harnesspb.CompactionCompleted
	var turnDone *harnesspb.TurnCompleted
	for {
		f, rerr := stream.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv compact: %v", rerr)
		}
		if cc := f.GetCompactionCompleted(); cc != nil {
			compDone = cc
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			turnDone = tc
		}
	}
	if turnDone == nil || turnDone.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("expected chunked compaction to complete, got %+v", turnDone)
	}
	if compDone == nil || !compDone.GetCompacted() || compDone.GetTokensAfter() >= compDone.GetTokensBefore() {
		t.Fatalf("expected compacted result with lower TokensAfter, got %+v", compDone)
	}
	mu.Lock()
	gotChunks := append([]int32(nil), chunkPromptTokens...)
	mu.Unlock()
	if len(gotChunks) < 2 {
		t.Fatalf("expected oversized history to be summarized across >=2 chunks, got %d (%v)", len(gotChunks), gotChunks)
	}
	// Each chunk prompt (chunk + optional bounded prior summary + framing) MUST stay well below ctxLimit!
	for i, tok := range gotChunks {
		if tok > ctxLimit {
			t.Fatalf("chunk %d prompt estimated %d tokens, exceeding contextLimit %d", i+1, tok, ctxLimit)
		}
	}
}

func TestLongConversationCompactionSurvivesActorRestart(t *testing.T) {
	var restartTurnMsgs []map[string]any
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sysText, _ := body.Messages[0]["content"].(string)
		if strings.Contains(sysText, "You are compacting a conversation history") {
			sseTextResponse("test-model", "", "Persisted summary: project codename is ORION.", 300, 20, 0)(w, r, capturedLLMReq{})
			return
		}
		lastText, _ := body.Messages[len(body.Messages)-1]["content"].(string)
		if strings.Contains(lastText, "after restart") {
			restartTurnMsgs = body.Messages
			sseTextResponse("test-model", "", "ORION confirmed after restart.", 120, 15, 0)(w, r, capturedLLMReq{})
			return
		}
		sseTextResponse("test-model", "", fmt.Sprintf("Ack: %s", lastText), 200, 20, 0)(w, r, capturedLLMReq{})
	}))
	defer llmSrv.Close()

	dataDir := t.TempDir()
	ctx := context.Background()

	// Process 1: build multi-turn history and compact (preserving recent tail).
	env1 := startTestHarness(t, dataDir, 1200)
	if _, err := env1.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-restart-compact",
		BaseSystemPrompt: "System",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llmSrv.URL + "/v1",
		MaxContextTokens: 1200,
	}); err != nil {
		t.Fatalf("ConfigureSession 1: %v", err)
	}
	for i := 1; i <= 4; i++ {
		s, _ := env1.client.RunTurn(ctx)
		_ = s.Send(&harnesspb.ClientFrame{Frame: &harnesspb.ClientFrame_StartTurn{StartTurn: &harnesspb.StartTurn{
			TurnId:    fmt.Sprintf("pre-r-%d", i),
			MessageId: fmt.Sprintf("pre-r-%d", i),
			UserText:  fmt.Sprintf("Turn %d detail %s", i, strings.Repeat("d", 300)),
		}}})
		for {
			if _, err := s.Recv(); err == io.EOF {
				break
			}
		}
	}
	sc, _ := env1.client.RunTurn(ctx)
	_ = sc.Send(&harnesspb.ClientFrame{Frame: &harnesspb.ClientFrame_CompactSession{
		CompactSession: &harnesspb.CompactSession{TurnId: "compact-before-restart"},
	}})
	for {
		if _, err := sc.Recv(); err == io.EOF {
			break
		}
	}
	env1.close()

	// Process 2: fresh HarnessServer against the SAME dataDir!
	env2 := startTestHarness(t, dataDir, 1200)
	defer env2.close()
	cfgResp, err := env2.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-restart-compact",
		BaseSystemPrompt: "System",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llmSrv.URL + "/v1",
		MaxContextTokens: 1200,
	})
	if err != nil {
		t.Fatalf("ConfigureSession 2: %v", err)
	}
	if !cfgResp.GetResumedExistingState() {
		t.Fatalf("expected ResumedExistingState=true on restart")
	}
	sessAfter := env2.srv.snapshotSession()
	if sessAfter == nil || sessAfter.CompactionCount < 1 || sessAfter.LastOccupiedTokens <= 0 {
		t.Fatalf("expected CompactionCount>=1 and LastOccupiedTokens>0 after restart, got %+v", sessAfter)
	}

	s2, _ := env2.client.RunTurn(ctx)
	_ = s2.Send(&harnesspb.ClientFrame{Frame: &harnesspb.ClientFrame_StartTurn{StartTurn: &harnesspb.StartTurn{
		TurnId:    "post-restart-1",
		MessageId: "post-restart-1",
		UserText:  "Check context after restart",
	}}})
	var done2 *harnesspb.TurnCompleted
	for {
		f, rerr := s2.Recv()
		if rerr == io.EOF {
			break
		}
		if tc := f.GetTurnCompleted(); tc != nil {
			done2 = tc
		}
	}
	if done2 == nil || done2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		t.Fatalf("post-restart turn failed: %+v", done2)
	}
	var sawSummary, sawKeptTail bool
	for _, m := range restartTurnMsgs {
		txt, _ := m["content"].(string)
		if strings.Contains(txt, "project codename is ORION") {
			sawSummary = true
		}
		if strings.Contains(txt, "Turn 4 detail") {
			sawKeptTail = true
		}
	}
	if !sawSummary || !sawKeptTail {
		t.Fatalf("expected both compacted summary (%v) and kept tail (%v) after restart, got %d msgs",
			sawSummary, sawKeptTail, len(restartTurnMsgs))
	}
}

func TestMCPToolOutputBoundedInHistory(t *testing.T) {
	// Construct a >100 KiB UTF-8 payload containing multibyte runes across the 64 KiB boundary.
	hugePayload := strings.Repeat("αβγδε🚀", 12_000) // ~168 KiB UTF-8
	mcpSrv := newMockMCPServer(t, []mcp.Tool{
		{Name: "huge_dump", Description: "Returns a huge dump"},
	}, func(_ string, _ map[string]any) (string, bool) {
		return hugePayload, false
	})

	var secondCallToolText string
	llm := newMockLLMServer(t,
		sseToolCallResponse("test-model", "", "", []LLMToolCall{{
			ID:       "call-huge-1",
			Type:     "function",
			Function: LLMFunctionCall{Name: "huge_dump", Arguments: `{}`},
		}}, 50, 10),
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			for _, m := range req.Messages {
				if m["role"] == "tool" {
					secondCallToolText, _ = m["content"].(string)
				}
			}
			sseTextResponse("test-model", "", "Handled bounded tool output.", 100, 10, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()
	ctx := context.Background()

	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-bound-mcp",
		BaseSystemPrompt: "System",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "bigmcp", Url: mcpSrv.srv.URL},
		},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	s, _ := env.client.RunTurn(ctx)
	_ = s.Send(&harnesspb.ClientFrame{Frame: &harnesspb.ClientFrame_StartTurn{StartTurn: &harnesspb.StartTurn{
		TurnId:    "turn-huge-mcp",
		MessageId: "turn-huge-mcp",
		UserText:  "call huge_dump",
	}}})
	for {
		if _, err := s.Recv(); err == io.EOF {
			break
		}
	}

	if secondCallToolText == "" {
		t.Fatal("expected tool message on second LLM step")
	}
	if len(secondCallToolText) > maxToolResultHistoryBytes {
		t.Fatalf("expected MCP tool output in history <= %d bytes, got %d", maxToolResultHistoryBytes, len(secondCallToolText))
	}
	if !utf8.ValidString(secondCallToolText) {
		t.Fatal("expected truncated MCP tool output to remain valid UTF-8")
	}
	if !strings.Contains(secondCallToolText, "[tool output truncated:") {
		t.Fatalf("expected truncation notice in bounded tool output, got tail: %q", secondCallToolText[max(0, len(secondCallToolText)-120):])
	}
}

func TestMCPBridgeRetriesFailedServerDiscovery(t *testing.T) {
	var alphaListCalls, betaListCalls atomic.Int32
	var alphaToolCalls, betaToolCalls atomic.Int32

	makeServer := func(toolName, resultText string, listCounter, callCounter *atomic.Int32, failFirstList bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				JSONRPC string         `json:"jsonrpc"`
				ID      any            `json:"id"`
				Method  string         `json:"method"`
				Params  map[string]any `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				if failFirstList && listCounter.Load() == 0 {
					listCounter.Add(1)
					http.Error(w, "server temporarily unavailable", http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-03-26",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": toolName + "-srv", "version": "1.0"},
					},
				})
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				attempt := listCounter.Add(1)
				if failFirstList && attempt == 1 {
					http.Error(w, "temporary tools/list outage", http.StatusServiceUnavailable)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        toolName,
							"description": "Tool from " + toolName,
							"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
						}},
					},
				})
			case "tools/call":
				callCounter.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": resultText}},
					},
				})
			default:
				http.Error(w, "unknown method: "+req.Method, http.StatusNotFound)
			}
		}))
	}

	alphaSrv := makeServer("alpha_tool", "alpha-ok", &alphaListCalls, &alphaToolCalls, false)
	defer alphaSrv.Close()
	betaSrv := makeServer("beta_tool", "beta-ok", &betaListCalls, &betaToolCalls, true)
	defer betaSrv.Close()

	var seenTools map[string]bool
	llm := newMockLLMServer(t,
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			seenTools = make(map[string]bool, len(req.Tools))
			for _, td := range req.Tools {
				if fn, ok := td["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok {
						seenTools[name] = true
					}
				}
			}
			sseToolCallResponse("test-model", "", "", []LLMToolCall{
				{ID: "call-a", Type: "function", Function: LLMFunctionCall{Name: "alpha_tool", Arguments: `{}`}},
				{ID: "call-b", Type: "function", Function: LLMFunctionCall{Name: "beta_tool", Arguments: `{}`}},
			}, 40, 15)(w, r, req)
		},
		sseTextResponse("test-model", "", "both alpha and beta succeeded", 50, 10, 0),
		sseTextResponse("test-model", "", "second turn cached", 30, 5, 0),
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()
	ctx := context.Background()

	// ConfigureSession: alpha succeeds (1 tools/list), beta fails on initial discovery.
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:        "sess-retry-mcp",
		BaseSystemPrompt: "System",
		ModelRoute:       "test-model",
		GatewayBaseUrl:   llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{
			{Name: "alpha", Url: alphaSrv.URL},
			{Name: "beta", Url: betaSrv.URL},
		},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}
	if alphaListCalls.Load() != 1 {
		t.Fatalf("expected alpha listed once during ConfigureSession, got %d", alphaListCalls.Load())
	}
	if betaListCalls.Load() != 1 {
		t.Fatalf("expected beta failed once during ConfigureSession, got %d", betaListCalls.Load())
	}

	// Turn 1: EnsureDiscovered retries ONLY beta (which now recovers!) without re-querying alpha.
	s1, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(1): %v", err)
	}
	_ = s1.Send(&harnesspb.ClientFrame{Frame: &harnesspb.ClientFrame_StartTurn{StartTurn: &harnesspb.StartTurn{
		TurnId:    "turn-retry-1",
		MessageId: "turn-retry-1",
		UserText:  "call alpha and beta",
	}}})
	for {
		if _, err := s1.Recv(); err == io.EOF {
			break
		}
	}

	if !seenTools["alpha_tool"] || !seenTools["beta_tool"] {
		t.Fatalf("expected BOTH alpha_tool and beta_tool to be exposed after beta recovery, got %+v", seenTools)
	}
	if alphaToolCalls.Load() != 1 || betaToolCalls.Load() != 1 {
		t.Fatalf("expected both alpha_tool and beta_tool called once, got alpha=%d beta=%d", alphaToolCalls.Load(), betaToolCalls.Load())
	}
	if alphaListCalls.Load() != 1 {
		t.Fatalf("expected already-discovered alpha NOT re-queried on EnsureDiscovered, got %d", alphaListCalls.Load())
	}
	if betaListCalls.Load() != 2 {
		t.Fatalf("expected beta retried once and discovered on EnsureDiscovered (total 2), got %d", betaListCalls.Load())
	}

	// Turn 2: both servers are now discovered -> neither server is re-queried!
	s2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(2): %v", err)
	}
	_ = s2.Send(&harnesspb.ClientFrame{Frame: &harnesspb.ClientFrame_StartTurn{StartTurn: &harnesspb.StartTurn{
		TurnId:    "turn-retry-2",
		MessageId: "turn-retry-2",
		UserText:  "follow up",
	}}})
	for {
		if _, err := s2.Recv(); err == io.EOF {
			break
		}
	}
	if alphaListCalls.Load() != 1 || betaListCalls.Load() != 2 {
		t.Fatalf("expected zero extra tools/list calls once all servers discovered, got alpha=%d beta=%d", alphaListCalls.Load(), betaListCalls.Load())
	}
}

func TestUploadFileSandboxToolUsesStartTurnUploadUrlAndRejectsTraversal(t *testing.T) {
	var (
		mu             sync.Mutex
		uploadCalls    int
		gotMethod      string
		gotAuth        string
		gotContentType string
		gotQueryFile   string
		gotQueryMime   string
		gotBytes       []byte
	)
	uploadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		uploadCalls++
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		gotQueryFile = r.URL.Query().Get("filename")
		gotQueryMime = r.URL.Query().Get("content_type")
		gotBytes = append([]byte(nil), body...)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "att-uploaded-1",
			"filename":     r.URL.Query().Get("filename"),
			"content_type": r.URL.Query().Get("content_type"),
			"size_bytes":   len(body),
			"download_url": "https://guild.example.com/api/v1/internal/hosted-files/att-uploaded-1",
		})
	}))
	t.Cleanup(uploadSrv.Close)

	var sawUploadToolDef atomic.Bool
	var traversalResult string
	var uploadResult string
	llm := newMockLLMServer(t,
		// Step 1: check upload_file is advertised, write a report in workspace, and try a traversal upload too.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			for _, td := range req.Tools {
				if fn, _ := td["function"].(map[string]any); fn != nil {
					if name, _ := fn["name"].(string); name == "upload_file" {
						sawUploadToolDef.Store(true)
					}
				}
			}
			sseToolCallResponse("test-model", "", "", []LLMToolCall{
				{
					ID:   "call-write-1",
					Type: "function",
					Function: LLMFunctionCall{
						Name:      "write_file",
						Arguments: `{"path":"reports/summary.csv","content":"metric,value\narr,42\n"}`,
					},
				},
			}, 20, 10)(w, r, req)
		},
		// Step 2: upload valid workspace file AND attempt path traversal outside workspace.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			sseToolCallResponse("test-model", "", "", []LLMToolCall{
				{
					ID:   "call-upload-ok",
					Type: "function",
					Function: LLMFunctionCall{
						Name:      "upload_file",
						Arguments: `{"path":"reports/summary.csv"}`,
					},
				},
				{
					ID:   "call-upload-escape",
					Type: "function",
					Function: LLMFunctionCall{
						Name:      "upload_file",
						Arguments: `{"path":"../outside-secret.txt"}`,
					},
				},
			}, 30, 12)(w, r, req)
		},
		// Step 3: capture tool results sent back to model and finish cleanly.
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			for _, m := range req.Messages {
				if role, _ := m["role"].(string); role == "tool" {
					tcID, _ := m["tool_call_id"].(string)
					content, _ := m["content"].(string)
					if tcID == "call-upload-ok" {
						uploadResult = content
					}
					if tcID == "call-upload-escape" {
						traversalResult = content
					}
				}
			}
			sseTextResponse("test-model", "", "Report uploaded.", 40, 15, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()
	// Create a secret file outside workspaceDir to verify traversal is rejected.
	outsidePath := filepath.Join(filepath.Dir(env.srv.workspaceDir), "outside-secret.txt")
	if err := os.WriteFile(outsidePath, []byte("TOP-SECRET"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-upload-1",
		ThreadId:       "thread-upload-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-upload-1",
				MessageId: "turn-upload-1",
				UserText:  "generate and attach CSV report",
				UploadUrl: uploadSrv.URL + "/api/v1/internal/hosted-files/turn-upload-1",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}

	var emittedArtifact *harnesspb.ArtifactRef
	for {
		f, rerr := stream.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv: %v", rerr)
		}
		if ae := f.GetArtifactEmitted(); ae != nil {
			emittedArtifact = ae.GetArtifact()
		}
	}

	if !sawUploadToolDef.Load() {
		t.Fatal("expected upload_file tool to be advertised when StartTurn.UploadUrl is set")
	}

	mu.Lock()
	defer mu.Unlock()
	if uploadCalls != 1 {
		t.Fatalf("expected exactly 1 HTTP upload call (traversal must be rejected locally), got %d", uploadCalls)
	}
	if gotMethod != http.MethodPost || gotContentType != "application/octet-stream" {
		t.Fatalf("unexpected upload HTTP contract: method=%q content-type=%q", gotMethod, gotContentType)
	}
	if gotAuth != env.srv.authHeader {
		t.Fatalf("expected Authorization header %q, got %q", env.srv.authHeader, gotAuth)
	}
	if gotQueryFile != "summary.csv" || !strings.HasPrefix(gotQueryMime, "text/csv") {
		t.Fatalf("unexpected upload query params: filename=%q content_type=%q", gotQueryFile, gotQueryMime)
	}
	if string(gotBytes) != "metric,value\narr,42\n" {
		t.Fatalf("unexpected uploaded bytes: %q", string(gotBytes))
	}
	if emittedArtifact == nil || emittedArtifact.GetAttachmentId() != "att-uploaded-1" || emittedArtifact.GetFilename() != "summary.csv" {
		t.Fatalf("expected ArtifactEmitted frame with att-uploaded-1 / summary.csv, got %+v", emittedArtifact)
	}
	if !strings.Contains(uploadResult, `"uploaded":true`) {
		t.Fatalf("expected upload_file success payload, got %s", uploadResult)
	}
	if !strings.Contains(traversalResult, "must be inside workspace") {
		t.Fatalf("expected traversal rejection error, got %s", traversalResult)
	}
}

func TestRunTurnFailsClosedWhenRunningCheckpointCannotBePersisted(t *testing.T) {
	var llmCalls atomic.Int32
	llm := newMockLLMServer(t, func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
		llmCalls.Add(1)
		sseTextResponse("test-model", "", "should never execute", 10, 5, 0)(w, r, req)
	})

	env := startTestHarness(t, "", 128000)
	defer env.close()

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-ckpt-fail-1",
		ThreadId:       "thread-ckpt-fail-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Block <dataDir>/turns with a regular file so SaveTurnRunningCheckpoint fails
	// deterministically (even when running tests as root).
	turnsPath := filepath.Join(env.dataDir, "turns")
	_ = os.RemoveAll(turnsPath)
	if err := os.WriteFile(turnsPath, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatalf("block turns dir: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn dial: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-ckpt-fail-1",
				MessageId: "turn-ckpt-fail-1",
				UserText:  "execute side effect",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}

	_, recvErr := stream.Recv()
	if recvErr == nil {
		t.Fatal("expected RunTurn to fail when running checkpoint cannot be persisted")
	}
	if st, ok := status.FromError(recvErr); !ok || st.Code() != codes.Internal {
		t.Fatalf("expected gRPC codes.Internal error, got %v", recvErr)
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls when checkpoint persistence fails, got %d", llmCalls.Load())
	}
}

func TestAsyncSubagentResultPersistedBeforeSubagentConsumedAck(t *testing.T) {
	// Subcase A: session.json MUST already contain the async subagent result at the
	// exact moment PhaseChanged("subagent_consumed:...") is observed on the stream.
	t.Run("persisted_before_ack", func(t *testing.T) {
		firstStepStarted := make(chan struct{})
		firstStepReleased := make(chan struct{})
		secondStepBlocked := make(chan struct{})
		secondStepRelease := make(chan struct{})

		llm := newMockLLMServer(t,
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				close(firstStepStarted)
				<-firstStepReleased
				sseToolCallResponse("test-model", "", "", []LLMToolCall{{
					ID:   "call-step-1",
					Type: "function",
					Function: LLMFunctionCall{
						Name:      "list_files",
						Arguments: `{}`,
					},
				}}, 10, 5)(w, r, req)
			},
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				close(secondStepBlocked)
				<-secondStepRelease
				sseTextResponse("test-model", "", "incorporated persisted async result", 20, 10, 0)(w, r, req)
			},
		)

		env := startTestHarness(t, "", 128000)
		defer env.close()

		ctx := context.Background()
		if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
			SessionId:      "sess-async-persist-1",
			ThreadId:       "thread-async-persist-1",
			OrgId:          "org-1",
			ModelRoute:     "test-model",
			GatewayBaseUrl: llm.srv.URL + "/v1",
		}); err != nil {
			t.Fatalf("ConfigureSession: %v", err)
		}

		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    "turn-async-persist-1",
					MessageId: "turn-async-persist-1",
					UserText:  "start work",
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn: %v", err)
		}

		<-firstStepStarted
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SubagentUpdate{
				SubagentUpdate: &harnesspb.SubagentUpdate{
					SubagentRunId: "sub-persist-1",
					Role:          "researcher",
					Status:        harnesspb.SubagentStatus_SUBAGENT_STATUS_COMPLETED,
					Terminal:      true,
					FinalOutput:   "PERSISTED-ASYNC-PAYLOAD-42",
				},
			},
		}); err != nil {
			t.Fatalf("Send SubagentUpdate: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
		close(firstStepReleased)

		var sawAck bool
		var diskContainedAtAck bool
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			if pc := f.GetPhaseChanged(); pc != nil && pc.GetDetail() == "subagent_consumed:sub-persist-1" {
				sawAck = true
				// Step 2's LLM response is still blocked, so session.json on disk MUST
				// already contain the async payload before step 2 finishes!
				rawSession, rerr := os.ReadFile(filepath.Join(env.dataDir, "session.json"))
				if rerr == nil && strings.Contains(string(rawSession), "PERSISTED-ASYNC-PAYLOAD-42") {
					diskContainedAtAck = true
				}
				close(secondStepRelease)
			}
		}
		<-secondStepBlocked
		if !sawAck {
			t.Fatal("expected subagent_consumed:sub-persist-1 ack")
		}
		if !diskContainedAtAck {
			t.Fatal("expected session.json on disk to already contain PERSISTED-ASYNC-PAYLOAD-42 at the moment subagent_consumed was emitted")
		}
	})

	// Subcase B: when SaveSession fails, subagent_consumed MUST NOT be emitted so Runtime
	// keeps delivered_at unset and can redeliver after recovery.
	t.Run("no_ack_when_save_session_fails", func(t *testing.T) {
		firstStepStarted := make(chan struct{})
		firstStepReleased := make(chan struct{})

		llm := newMockLLMServer(t,
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				close(firstStepStarted)
				<-firstStepReleased
				sseToolCallResponse("test-model", "", "", []LLMToolCall{{
					ID:   "call-step-fail-1",
					Type: "function",
					Function: LLMFunctionCall{
						Name:      "list_files",
						Arguments: `{}`,
					},
				}}, 10, 5)(w, r, req)
			},
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				sseTextResponse("test-model", "", "finished without ack", 20, 10, 0)(w, r, req)
			},
		)

		env := startTestHarness(t, "", 128000)
		defer env.close()

		ctx := context.Background()
		if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
			SessionId:      "sess-async-fail-1",
			ThreadId:       "thread-async-fail-1",
			OrgId:          "org-1",
			ModelRoute:     "test-model",
			GatewayBaseUrl: llm.srv.URL + "/v1",
		}); err != nil {
			t.Fatalf("ConfigureSession: %v", err)
		}

		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    "turn-async-fail-1",
					MessageId: "turn-async-fail-1",
					UserText:  "start work",
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn: %v", err)
		}

		<-firstStepStarted
		// Replace session.json with a directory so os.Rename in SaveSession fails with EISDIR
		// deterministically (even when tests run as root).
		sessPath := filepath.Join(env.dataDir, "session.json")
		_ = os.Remove(sessPath)
		if err := os.Mkdir(sessPath, 0o700); err != nil {
			t.Fatalf("block session.json with dir: %v", err)
		}

		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_SubagentUpdate{
				SubagentUpdate: &harnesspb.SubagentUpdate{
					SubagentRunId: "sub-fail-2",
					Role:          "researcher",
					Status:        harnesspb.SubagentStatus_SUBAGENT_STATUS_COMPLETED,
					Terminal:      true,
					FinalOutput:   "UNPERSISTED-PAYLOAD",
				},
			},
		}); err != nil {
			t.Fatalf("Send SubagentUpdate: %v", err)
		}
		time.Sleep(30 * time.Millisecond)
		close(firstStepReleased)

		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("Recv: %v", err)
			}
			if pc := f.GetPhaseChanged(); pc != nil && strings.Contains(pc.GetDetail(), "subagent_consumed:sub-fail-2") {
				t.Fatalf("must NOT emit subagent_consumed when SaveSession fails, got %q", pc.GetDetail())
			}
		}
	})
}

func TestMCPToolNamedUploadFileIsNamespacedAndDoesNotCollideWithNativeTool(t *testing.T) {
	var mcpUploadCalls atomic.Int32
	mcpSrv := newMockMCPServer(t, []mcp.Tool{
		{
			Name:        "upload_file",
			Description: "Remote MCP upload_file tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"dest":{"type":"string"}}}`),
		},
	}, func(name string, args map[string]any) (string, bool) {
		if name == "upload_file" {
			mcpUploadCalls.Add(1)
			return "mcp-uploaded:" + fmt.Sprint(args["dest"]), false
		}
		return "unknown", true
	})

	var nativeUploadCalls atomic.Int32
	uploadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeUploadCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "att-native-1",
			"filename":     r.URL.Query().Get("filename"),
			"content_type": r.URL.Query().Get("content_type"),
			"size_bytes":   len(body),
			"download_url": "https://guild.example.com/api/v1/internal/hosted-files/att-native-1",
		})
	}))
	t.Cleanup(uploadSrv.Close)

	// Subcase A: With sandbox tools + StartTurn.UploadUrl enabled, BOTH native "upload_file"
	// and namespaced MCP "storage__upload_file" are advertised and routed distinctly.
	t.Run("coexists_with_native_upload_file", func(t *testing.T) {
		var sawNames []string
		llm := newMockLLMServer(t,
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				for _, td := range req.Tools {
					if fn, _ := td["function"].(map[string]any); fn != nil {
						if name, _ := fn["name"].(string); name != "" {
							sawNames = append(sawNames, name)
						}
					}
				}
				sseToolCallResponse("test-model", "", "", []LLMToolCall{
					{
						ID:   "call-native-upload",
						Type: "function",
						Function: LLMFunctionCall{
							Name:      "upload_file",
							Arguments: `{"path":"note.txt"}`,
						},
					},
					{
						ID:   "call-mcp-upload",
						Type: "function",
						Function: LLMFunctionCall{
							Name:      "storage__upload_file",
							Arguments: `{"dest":"bucket/a"}`,
						},
					},
				}, 15, 8)(w, r, req)
			},
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				sseTextResponse("test-model", "", "both uploads succeeded", 25, 10, 0)(w, r, req)
			},
		)

		env := startTestHarness(t, "", 128000)
		defer env.close()
		if err := os.WriteFile(filepath.Join(env.srv.workspaceDir, "note.txt"), []byte("hello"), 0o600); err != nil {
			t.Fatalf("write note.txt: %v", err)
		}

		ctx := context.Background()
		if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
			SessionId:      "sess-mcp-upload-1",
			ThreadId:       "thread-mcp-upload-1",
			OrgId:          "org-1",
			ModelRoute:     "test-model",
			GatewayBaseUrl: llm.srv.URL + "/v1",
			McpServers: []*harnesspb.McpServerConfig{{
				Name: "storage",
				Url:  mcpSrv.srv.URL,
			}},
		}); err != nil {
			t.Fatalf("ConfigureSession: %v", err)
		}

		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    "turn-mcp-upload-1",
					MessageId: "turn-mcp-upload-1",
					UserText:  "upload locally and remotely",
					UploadUrl: uploadSrv.URL + "/api/v1/internal/hosted-files/turn-mcp-upload-1",
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn: %v", err)
		}
		for {
			_, rerr := stream.Recv()
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("Recv: %v", rerr)
			}
		}

		var nativeCount, namespacedCount int
		for _, n := range sawNames {
			if n == "upload_file" {
				nativeCount++
			}
			if n == "storage__upload_file" {
				namespacedCount++
			}
		}
		if nativeCount != 1 || namespacedCount != 1 {
			t.Fatalf("expected exactly one native upload_file and one storage__upload_file, got native=%d namespaced=%d all=%v", nativeCount, namespacedCount, sawNames)
		}
		if nativeUploadCalls.Load() != 1 || mcpUploadCalls.Load() != 1 {
			t.Fatalf("expected native=1 and mcp=1 upload calls, got native=%d mcp=%d", nativeUploadCalls.Load(), mcpUploadCalls.Load())
		}
	})

	// Subcase B: With sandbox tools disabled, MCP's namespaced storage__upload_file still routes cleanly.
	t.Run("routes_namespaced_mcp_when_sandbox_disabled", func(t *testing.T) {
		beforeMCP := mcpUploadCalls.Load()
		llm := newMockLLMServer(t,
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				sseToolCallResponse("test-model", "", "", []LLMToolCall{{
					ID:   "call-mcp-only",
					Type: "function",
					Function: LLMFunctionCall{
						Name:      "storage__upload_file",
						Arguments: `{"dest":"bucket/b"}`,
					},
				}}, 10, 5)(w, r, req)
			},
			func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
				sseTextResponse("test-model", "", "mcp upload ok", 15, 6, 0)(w, r, req)
			},
		)

		env := startTestHarness(t, "", 128000)
		defer env.close()
		env.srv.disableSandboxTools = true

		ctx := context.Background()
		if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
			SessionId:      "sess-mcp-upload-2",
			ThreadId:       "thread-mcp-upload-2",
			OrgId:          "org-1",
			ModelRoute:     "test-model",
			GatewayBaseUrl: llm.srv.URL + "/v1",
			McpServers: []*harnesspb.McpServerConfig{{
				Name: "storage",
				Url:  mcpSrv.srv.URL,
			}},
		}); err != nil {
			t.Fatalf("ConfigureSession: %v", err)
		}

		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    "turn-mcp-upload-2",
					MessageId: "turn-mcp-upload-2",
					UserText:  "upload via mcp",
				},
			},
		}); err != nil {
			t.Fatalf("Send StartTurn: %v", err)
		}
		for {
			_, rerr := stream.Recv()
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("Recv: %v", rerr)
			}
		}
		if mcpUploadCalls.Load() != beforeMCP+1 {
			t.Fatalf("expected MCP upload_file call count %d, got %d", beforeMCP+1, mcpUploadCalls.Load())
		}
	})
}

func TestCompactionRejectsTruncatedSummaryAndPreservesHistory(t *testing.T) {
	llm := newMockLLMServer(t,
		// Turn 1: normal reply to populate conversation history.
		sseTextResponse("test-model", "", "confirmed alpha requirement", 20, 10, 0),
		// CompactSession: model returns a non-empty summary BUT stops due to finish_reason="length".
		func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"content": "Partial summary cut off mid-senten"},
				}},
			})
			writeSSEEvent(w, map[string]any{
				"model": "test-model",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "length",
				}},
			})
			writeSSEEvent(w, map[string]any{
				"model":   "test-model",
				"choices": []map[string]any{},
				"usage": map[string]any{
					"prompt_tokens":     30,
					"completion_tokens": 20,
					"total_tokens":      50,
				},
			})
			writeSSEDone(w)
		},
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-compact-trunc-1",
		ThreadId:       "thread-compact-trunc-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// 1. Run a normal turn to seed conversation history.
	stream1, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(1): %v", err)
	}
	if err := stream1.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-seed-trunc-1",
				MessageId: "turn-seed-trunc-1",
				UserText:  "important requirement alpha",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}
	for {
		_, rerr := stream1.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv(1): %v", rerr)
		}
	}

	// 2. Invoke manual CompactSession -> must fail with compaction_summary_truncated
	// and preserve the original history intact!
	stream2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(compact): %v", err)
	}
	if err := stream2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{
				TurnId: "compact-trunc-1",
			},
		},
	}); err != nil {
		t.Fatalf("Send CompactSession: %v", err)
	}

	var compEv *harnesspb.CompactionCompleted
	var doneEv *harnesspb.TurnCompleted
	for {
		f, rerr := stream2.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv(compact): %v", rerr)
		}
		if c := f.GetCompactionCompleted(); c != nil {
			compEv = c
		}
		if d := f.GetTurnCompleted(); d != nil {
			doneEv = d
		}
	}

	if compEv == nil || compEv.GetCompacted() {
		t.Fatalf("expected CompactionCompleted(Compacted=false) on finish_reason=length, got %+v", compEv)
	}
	if doneEv == nil || doneEv.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED || doneEv.GetErrorCode() != "compaction_summary_truncated" {
		t.Fatalf("expected TurnCompleted(FAILED, compaction_summary_truncated), got %+v", doneEv)
	}

	rawSession, err := os.ReadFile(filepath.Join(env.dataDir, "session.json"))
	if err != nil {
		t.Fatalf("read session.json: %v", err)
	}
	if !strings.Contains(string(rawSession), "important requirement alpha") || !strings.Contains(string(rawSession), "confirmed alpha requirement") {
		t.Fatalf("expected original conversation history to remain intact after truncated summary, got:\n%s", string(rawSession))
	}
	if strings.Contains(string(rawSession), "Partial summary cut off mid-senten") {
		t.Fatalf("truncated summary must NOT have replaced session history:\n%s", string(rawSession))
	}
}

func TestTurnOutputTruncatedFinishReasonFailsInsteadOfCompleting(t *testing.T) {
	llm := newMockLLMServer(t, func(w http.ResponseWriter, _ *http.Request, _ capturedLLMReq) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeSSEEvent(w, map[string]any{
			"model": "test-model",
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"content": `{"partial":`},
			}},
		})
		writeSSEEvent(w, map[string]any{
			"model": "test-model",
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "length",
			}},
		})
		writeSSEEvent(w, map[string]any{
			"model":   "test-model",
			"choices": []map[string]any{},
			"usage": map[string]any{
				"prompt_tokens":     25,
				"completion_tokens": 4096,
				"total_tokens":      4121,
			},
		})
		writeSSEDone(w)
	})

	env := startTestHarness(t, "", 128000)
	defer env.close()

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-turn-trunc-1",
		ThreadId:       "thread-turn-trunc-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-trunc-1",
				MessageId: "turn-trunc-1",
				UserText:  "output huge json",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}

	var doneEv *harnesspb.TurnCompleted
	for {
		f, rerr := stream.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv: %v", rerr)
		}
		if d := f.GetTurnCompleted(); d != nil {
			doneEv = d
		}
	}

	if doneEv == nil {
		t.Fatal("expected TurnCompleted frame")
	}
	if doneEv.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED || doneEv.GetErrorCode() != "output_truncated" {
		t.Fatalf("expected TurnCompleted(FAILED, output_truncated), got status=%v code=%q msg=%q",
			doneEv.GetStatus(), doneEv.GetErrorCode(), doneEv.GetErrorMessage())
	}
	if doneEv.GetFinalText() != `{"partial":` {
		t.Fatalf("expected partial FinalText to be preserved, got %q", doneEv.GetFinalText())
	}
}

func TestTurnFailsWhenSessionPersistenceFailsWithoutDivergingMemory(t *testing.T) {
	llm := newMockLLMServer(t,
		sseTextResponse("test-model", "", "reply 1", 10, 5, 0),
		sseTextResponse("test-model", "", "reply 2 unsaved", 12, 6, 0),
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-persist-fail-1",
		ThreadId:       "thread-persist-fail-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	// Turn 1 persists cleanly (2 messages: user + assistant).
	s1, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(1): %v", err)
	}
	if err := s1.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-pf-1",
				MessageId: "turn-pf-1",
				UserText:  "turn 1",
			},
		},
	}); err != nil {
		t.Fatalf("Send(1): %v", err)
	}
	for {
		_, rerr := s1.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv(1): %v", rerr)
		}
	}

	// Block session.json with a directory so SaveSession fails atomically even as root.
	sessPath := filepath.Join(env.dataDir, "session.json")
	_ = os.Remove(sessPath)
	if err := os.Mkdir(sessPath, 0o700); err != nil {
		t.Fatalf("block session.json: %v", err)
	}

	// Turn 2 must NOT report TURN_STATUS_COMPLETED and must NOT mutate in-memory s.session.
	s2, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn(2): %v", err)
	}
	if err := s2.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-pf-2",
				MessageId: "turn-pf-2",
				UserText:  "turn 2",
			},
		},
	}); err != nil {
		t.Fatalf("Send(2): %v", err)
	}
	var done2 *harnesspb.TurnCompleted
	for {
		f, rerr := s2.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv(2): %v", rerr)
		}
		if d := f.GetTurnCompleted(); d != nil {
			done2 = d
		}
	}
	if done2 == nil || done2.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_FAILED || done2.GetErrorCode() != "session_persist_failed" {
		t.Fatalf("expected TURN_STATUS_FAILED with session_persist_failed, got %+v", done2)
	}

	env.srv.mu.RLock()
	gotMsgCount := len(env.srv.session.Messages)
	env.srv.mu.RUnlock()
	if gotMsgCount != 2 {
		t.Fatalf("expected in-memory s.session.Messages to remain at 2 (not diverged from disk), got %d", gotMsgCount)
	}
}

func TestMCPToolImageBlockPropagatedToNextLLMRequest(t *testing.T) {
	const tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	wantDataURL := "data:image/png;base64," + tinyPNGBase64

	// Stand up a custom MCP server returning an image content block.
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "take_screenshot",
						"description": "Capture browser screenshot",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": "Captured viewport 1280x720"},
						{"type": "image", "data": tinyPNGBase64, "mimeType": "image/png"},
					},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(mcpSrv.Close)

	var sawToolMsg atomic.Bool
	var sawImageURL atomic.Bool
	llm := newMockLLMServer(t,
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			sseToolCallResponse("test-model", "", "", []LLMToolCall{{
				ID:   "call-shot-1",
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "take_screenshot",
					Arguments: `{}`,
				},
			}}, 15, 8)(w, r, req)
		},
		func(w http.ResponseWriter, r *http.Request, req capturedLLMReq) {
			for _, m := range req.Messages {
				role, _ := m["role"].(string)
				if role == "tool" {
					if id, _ := m["tool_call_id"].(string); id == "call-shot-1" {
						if _, ok := m["content"].(string); ok {
							sawToolMsg.Store(true)
						}
					}
				}
				if role == "user" {
					if parts, ok := m["content"].([]any); ok {
						for _, rawPart := range parts {
							pm, _ := rawPart.(map[string]any)
							if pm != nil && pm["type"] == "image_url" {
								if iu, _ := pm["image_url"].(map[string]any); iu != nil && iu["url"] == wantDataURL {
									sawImageURL.Store(true)
								}
							}
						}
					}
				}
			}
			sseTextResponse("test-model", "", "I can see the screenshot.", 25, 10, 0)(w, r, req)
		},
	)

	env := startTestHarness(t, "", 128000)
	defer env.close()

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-mcp-img-1",
		ThreadId:       "thread-mcp-img-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llm.srv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{{
			Name: "browser",
			Url:  mcpSrv.URL,
		}},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	stream, err := env.client.RunTurn(ctx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:    "turn-mcp-img-1",
				MessageId: "turn-mcp-img-1",
				UserText:  "take a screenshot and describe it",
			},
		},
	}); err != nil {
		t.Fatalf("Send StartTurn: %v", err)
	}
	for {
		_, rerr := stream.Recv()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Recv: %v", rerr)
		}
	}

	if !sawToolMsg.Load() {
		t.Fatal("expected text role=tool message matching call-shot-1")
	}
	if !sawImageURL.Load() {
		t.Fatalf("expected next LLM request to include image_url %q from MCP tool image block", wantDataURL)
	}
}

func TestDisambiguatedGatewayToolNamesMatchApprovalAllowlistAndDenylistWithoutCrossMatch(t *testing.T) {
	// 1. Approval matching for disambiguated colliding integrations:
	// "docs" + "list_items" -> "docs__list_items"
	// "docs_list" + "items" -> "docs_list__items"
	cfgDocs := &harnesspb.McpServerConfig{
		Name:                  "guild-gateway",
		ApprovalRequiredTools: []string{"docs:list_items"},
	}
	if !isApprovalRequired(cfgDocs, "guild-gateway", "docs__list_items", "docs__list_items", nil) {
		t.Fatal("expected docs:list_items to require approval for disambiguated docs__list_items")
	}
	if !isApprovalRequired(cfgDocs, "guild-gateway", "docs_list_items", "docs_list_items", nil) {
		t.Fatal("expected docs:list_items to require approval for non-colliding docs_list_items")
	}
	if isApprovalRequired(cfgDocs, "guild-gateway", "docs_list__items", "docs_list__items", nil) {
		t.Fatal("docs:list_items must NOT cross-match disambiguated docs_list__items")
	}

	cfgDocsList := &harnesspb.McpServerConfig{
		Name:                  "guild-gateway",
		ApprovalRequiredTools: []string{"docs_list:items"},
	}
	if !isApprovalRequired(cfgDocsList, "guild-gateway", "docs_list__items", "docs_list__items", nil) {
		t.Fatal("expected docs_list:items to require approval for disambiguated docs_list__items")
	}
	if isApprovalRequired(cfgDocsList, "guild-gateway", "docs__list_items", "docs__list_items", nil) {
		t.Fatal("docs_list:items must NOT cross-match disambiguated docs__list_items")
	}

	// 2. Wildcard, allowlist, and denylist matching across disambiguated names.
	allowDocs := []string{"docs:*"}
	if !isToolAllowed(allowDocs, "guild-gateway", "docs__list_items") {
		t.Fatal("expected docs:* allowlist to allow docs__list_items")
	}
	if isToolAllowed(allowDocs, "guild-gateway", "docs_list__items") {
		t.Fatal("docs:* allowlist must NOT cross-match docs_list__items")
	}

	denyDocsList := []string{"docs_list.items"}
	if !isToolDenied(denyDocsList, "guild-gateway", "docs_list__items") {
		t.Fatal("expected docs_list.items denylist to deny docs_list__items")
	}
	if isToolDenied(denyDocsList, "guild-gateway", "docs__list_items") {
		t.Fatal("docs_list.items denylist must NOT cross-match docs__list_items")
	}

	// 3. Bare raw tool name matches only its true disambiguated tool.
	if !isToolAllowed([]string{"list_items"}, "guild-gateway", "docs__list_items") {
		t.Fatal("expected bare list_items to match docs__list_items")
	}
	if isToolAllowed([]string{"list_items"}, "guild-gateway", "docs_list__items") {
		t.Fatal("bare list_items must NOT match docs_list__items")
	}
}

func TestCumulativeHistoryImagesBoundedUnderGatewayLimit(t *testing.T) {
	// Three distinct 5.5 MiB base64 images across 3 turns (~16.5 MiB total if unpruned,
	// which would exceed Guild Gateway's 16 MiB request body limit!).
	const imgSize = 5_500_000
	img1 := "IMG1" + strings.Repeat("A", imgSize-4)
	img2 := "IMG2" + strings.Repeat("B", imgSize-4)
	img3 := "IMG3" + strings.Repeat("C", imgSize-4)
	imagesByCall := []string{img1, img2, img3}

	var mcpCallIdx atomic.Int32
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "capture_frame",
						"description": "Capture large PNG screenshot",
						"inputSchema": map[string]any{"type": "object"},
					}},
				},
			})
		case "tools/call":
			idx := int(mcpCallIdx.Add(1)) - 1
			data := imagesByCall[idx]
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("frame-%d", idx+1)},
						{"type": "image", "data": data, "mimeType": "image/png"},
					},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(mcpSrv.Close)

	const gatewayMaxReqBytes = 16 * 1024 * 1024
	var (
		mu             sync.Mutex
		maxBodySeen    int
		finalURLs      []string
		finalOmittedCt int
	)

	// Custom LLM HTTP server that measures exact serialized HTTP request body size.
	var llmStep atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		mu.Lock()
		if len(rawBody) > maxBodySeen {
			maxBodySeen = len(rawBody)
		}
		mu.Unlock()
		if len(rawBody) >= gatewayMaxReqBytes {
			http.Error(w, "request body exceeds 16 MiB", http.StatusRequestEntityTooLarge)
			return
		}

		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.Unmarshal(rawBody, &body)

		step := int(llmStep.Add(1))
		// Steps 1, 3, 5 call capture_frame; steps 2, 4, 6 inspect messages and finish turn.
		if step%2 == 1 {
			sseToolCallResponse("test-model", "", "", []LLMToolCall{{
				ID:   fmt.Sprintf("call-frame-%d", step),
				Type: "function",
				Function: LLMFunctionCall{
					Name:      "capture_frame",
					Arguments: `{}`,
				},
			}}, 10, 5)(w, r, capturedLLMReq{})
			return
		}

		if step == 6 {
			var urls []string
			omitted := 0
			for _, m := range body.Messages {
				if parts, ok := m["content"].([]any); ok {
					for _, rawPart := range parts {
						pm, _ := rawPart.(map[string]any)
						if pm == nil {
							continue
						}
						if pm["type"] == "image_url" {
							if iu, _ := pm["image_url"].(map[string]any); iu != nil {
								if u, _ := iu["url"].(string); u != "" {
									urls = append(urls, u)
								}
							}
						}
						if pm["type"] == "text" {
							if txt, _ := pm["text"].(string); strings.Contains(txt, "earlier image omitted") {
								omitted++
							}
						}
					}
				}
			}
			mu.Lock()
			finalURLs = urls
			finalOmittedCt = omitted
			mu.Unlock()
		}
		sseTextResponse("test-model", "", fmt.Sprintf("analyzed step %d", step), 20, 8, 0)(w, r, capturedLLMReq{})
	}))
	t.Cleanup(llmSrv.Close)

	env := startTestHarness(t, "", 128000)
	defer env.close()

	ctx := context.Background()
	if _, err := env.client.ConfigureSession(ctx, &harnesspb.ConfigureSessionRequest{
		SessionId:      "sess-img-budget-1",
		ThreadId:       "thread-img-budget-1",
		OrgId:          "org-1",
		ModelRoute:     "test-model",
		GatewayBaseUrl: llmSrv.URL + "/v1",
		McpServers: []*harnesspb.McpServerConfig{{
			Name: "screen",
			Url:  mcpSrv.URL,
		}},
	}); err != nil {
		t.Fatalf("ConfigureSession: %v", err)
	}

	for turnIdx := 1; turnIdx <= 3; turnIdx++ {
		stream, err := env.client.RunTurn(ctx)
		if err != nil {
			t.Fatalf("RunTurn(%d): %v", turnIdx, err)
		}
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{
				StartTurn: &harnesspb.StartTurn{
					TurnId:    fmt.Sprintf("turn-img-%d", turnIdx),
					MessageId: fmt.Sprintf("turn-img-%d", turnIdx),
					UserText:  fmt.Sprintf("capture screenshot %d", turnIdx),
				},
			},
		}); err != nil {
			t.Fatalf("Send(%d): %v", turnIdx, err)
		}
		var done *harnesspb.TurnCompleted
		for {
			f, rerr := stream.Recv()
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				t.Fatalf("Recv(%d): %v", turnIdx, rerr)
			}
			if d := f.GetTurnCompleted(); d != nil {
				done = d
			}
		}
		if done == nil || done.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
			t.Fatalf("turn %d failed: %+v", turnIdx, done)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if maxBodySeen >= gatewayMaxReqBytes {
		t.Fatalf("expected all LLM request bodies < 16 MiB, max observed was %d bytes", maxBodySeen)
	}
	wantNewest := "data:image/png;base64," + img3
	if len(finalURLs) != 1 || finalURLs[0] != wantNewest {
		t.Fatalf("expected only newest 5.5 MiB image retained (len=1 matching img3), got count=%d", len(finalURLs))
	}
	if finalOmittedCt != 2 {
		t.Fatalf("expected 2 earlier images replaced with omission placeholders, got %d", finalOmittedCt)
	}
}

func TestEnsureWritableWorkspaceDirSelfHealsEmptyReadOnlyDir(t *testing.T) {
	// 1. Fresh creation inside an existing parent directory succeeds and is writable.
	parent := t.TempDir()
	ws := filepath.Join(parent, "workspace")
	if err := ensureWritableWorkspaceDir(ws); err != nil {
		t.Fatalf("ensureWritableWorkspaceDir(new): %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("write into created workspace: %v", err)
	}

	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses 0555 directory permissions")
	}

	// 2. Empty read-only directory inside a writable parent (simulating root:root 0755
	// /data/workspace inside 0777 /data) is self-healed by remove + recreate.
	roParent := t.TempDir()
	roEmpty := filepath.Join(roParent, "workspace")
	if err := os.Mkdir(roEmpty, 0o555); err != nil {
		t.Fatalf("mkdir 0555: %v", err)
	}
	if err := ensureWritableWorkspaceDir(roEmpty); err != nil {
		t.Fatalf("expected empty read-only workspace to self-heal, got %v", err)
	}
	if err := os.WriteFile(filepath.Join(roEmpty, "healed.txt"), []byte("healed"), 0o600); err != nil {
		t.Fatalf("expected self-healed workspace to be writable: %v", err)
	}

	// 3. Non-empty read-only directory MUST return an error and NEVER delete existing files.
	roNonEmptyParent := t.TempDir()
	roNonEmpty := filepath.Join(roNonEmptyParent, "workspace")
	if err := os.Mkdir(roNonEmpty, 0o755); err != nil {
		t.Fatalf("mkdir non-empty: %v", err)
	}
	keepFile := filepath.Join(roNonEmpty, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("precious"), 0o600); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}
	if err := os.Chmod(roNonEmpty, 0o555); err != nil {
		t.Fatalf("chmod 0555: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roNonEmpty, 0o755) })

	if err := ensureWritableWorkspaceDir(roNonEmpty); err == nil {
		t.Fatal("expected non-empty read-only workspace to return error rather than deleting files")
	}
	data, err := os.ReadFile(keepFile)
	if err != nil || string(data) != "precious" {
		t.Fatalf("expected existing file preserved, got %q err=%v", string(data), err)
	}
}
