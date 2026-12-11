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
	"guild.dev/server/pkg/mcp"
)

// ============================================================================
// Test Fixtures: Real h2c gRPC Server, Mock Streaming OpenAI LLM, Mock MCP
// ============================================================================

type capturedLLMReq struct {
	Auth        string
	Traceparent string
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
	if dataDir == "" {
		dataDir = t.TempDir()
	}
	srv := NewHarnessServer(ServerConfig{
		HarnessID:            "general",
		Version:              "0.9.0-test",
		DataDir:              dataDir,
		DefaultContextWindow: ctxWindow,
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
		gotThinking     strings.Builder
		gotText         strings.Builder
		stepCommitSeq   uint64
		toolStartedSeq  uint64
		toolCompleted   *harnesspb.ToolCallCompleted
		usageReports    int
		occupancies     []*harnesspb.ContextOccupancy
		completed       *harnesspb.TurnCompleted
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
	if llmCalls[0].Auth != "placeholder" || llmCalls[0].Traceparent == "" {
		t.Fatalf("expected auth & traceparent on LLM call: %+v", llmCalls[0])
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
