package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
)

// RecordedTurnCall captures a StartTurn or CompactSession frame dispatched to MockHarness.
type RecordedTurnCall struct {
	TurnID           string
	TargetActor      string
	SessionID        string
	UserText         string
	TurnInstructions string
	Unattended       bool
	IsCompaction     bool
	Metadata         map[string]string
}

// MockHarness implements harnesspb.HarnessServiceServer for integration and E2E tests.
type MockHarness struct {
	harnesspb.UnimplementedHarnessServiceServer

	Mu             sync.Mutex
	Calls          []RecordedTurnCall
	CanceledTurns  map[string]bool
	UnattendedDeny bool
	HoldBlock      chan struct{}
	HoldStarted    chan struct{}
	sessionsByActor map[string]string

	// PauseUnattendedForApproval forces unattended turns to emit an ApprovalRequest
	// before completing so tests can assert automatic unattended denial.
	PauseUnattendedForApproval bool

	// OnTurn overrides default StartTurn handling when non-nil.
	OnTurn func(targetActor string, start *harnesspb.StartTurn, stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error
}

// NewMockHarness creates an initialized MockHarness.
func NewMockHarness() *MockHarness {
	return &MockHarness{
		CanceledTurns:   make(map[string]bool),
		sessionsByActor: make(map[string]string),
	}
}

func (h *MockHarness) GetCapabilities(_ context.Context, _ *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	return &harnesspb.CapabilitiesResponse{
		HarnessId:           "general",
		HarnessVersion:      "0.9.0-test",
		SupportsThinking:    true,
		SupportsCompaction:  true,
		CompactionCommand:   "/compact",
		SupportsSteering:    true,
		SupportsApprovals:   true,
		SupportsAskUser:     true,
		SupportsSubagents:   true,
		ContextWindowTokens: 200000,
		SupportedProtocols:  []string{"openai_chat", "openai_responses", "anthropic_messages"},
	}, nil
}

func (h *MockHarness) ConfigureSession(ctx context.Context, req *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	target := targetActorFromContext(ctx)
	if target != "" && req.GetSessionId() != "" {
		h.Mu.Lock()
		h.sessionsByActor[target] = req.GetSessionId()
		h.Mu.Unlock()
	}
	caps, err := h.GetCapabilities(ctx, &harnesspb.GetCapabilitiesRequest{})
	if err != nil {
		return nil, err
	}
	return &harnesspb.ConfigureSessionResponse{
		Ok:                   true,
		ResumedExistingState: true,
		Capabilities:         caps,
	}, nil
}

func (h *MockHarness) RunTurn(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}

	target := targetActorFromContext(stream.Context())
	h.Mu.Lock()
	sessID := h.sessionsByActor[target]
	h.Mu.Unlock()

	if comp := first.GetCompactSession(); comp != nil {
		h.Mu.Lock()
		h.Calls = append(h.Calls, RecordedTurnCall{
			TurnID:       comp.GetTurnId(),
			TargetActor:  target,
			SessionID:    sessID,
			IsCompaction: true,
		})
		h.Mu.Unlock()

		turnID := comp.GetTurnId()
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_ContextOccupancy{
				ContextOccupancy: &harnesspb.ContextOccupancy{
					SessionId:      sessID,
					OccupiedTokens: 120,
					ContextLimit:   200000,
					Model:          "claude-sonnet-4",
				},
			},
		}); err != nil {
			return err
		}
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_CompactionCompleted{
				CompactionCompleted: &harnesspb.CompactionCompleted{
					Compacted:    true,
					Summary:      "Compacted conversation cleanly",
					TokensBefore: 14500,
					TokensAfter:  120,
				},
			},
		}); err != nil {
			return err
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    3,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Compacted session history.",
				},
			},
		})
	}

	start := first.GetStartTurn()
	if start == nil {
		return status.Error(codes.InvalidArgument, "expected StartTurn or CompactSession as first ClientFrame")
	}

	metaCopy := make(map[string]string, len(start.GetMetadata()))
	for k, v := range start.GetMetadata() {
		metaCopy[k] = v
	}
	h.Mu.Lock()
	h.Calls = append(h.Calls, RecordedTurnCall{
		TurnID:           start.GetTurnId(),
		TargetActor:      target,
		SessionID:        sessID,
		UserText:         start.GetUserText(),
		TurnInstructions: start.GetTurnInstructions(),
		Unattended:       start.GetUnattended(),
		Metadata:         metaCopy,
	})
	onTurn := h.OnTurn
	pauseUnattended := h.PauseUnattendedForApproval
	h.Mu.Unlock()

	if onTurn != nil {
		return onTurn(target, start, stream)
	}

	turnID := start.GetTurnId()
	text := start.GetUserText()

	// Child subagent execution spawned by TRIGGER_BROWSER_SUBAGENT.
	if strings.Contains(text, "SUBAGENT_CHILD_TASK") {
		return finishTextTurn(stream, turnID, sessID, 1, "Subagent analysis complete: 42 items verified.", 40, 20)
	}

	// Interactive browser E2E native subagent delegation.
	if strings.Contains(text, "TRIGGER_BROWSER_SUBAGENT") {
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "browser-sub-" + turnID,
					Role:      "Codebase Researcher",
					Prompt:    "SUBAGENT_CHILD_TASK: Verify repository structure",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		finalOut := ""
		for {
			cf, rerr := stream.Recv()
			if rerr != nil {
				return rerr
			}
			if sp := cf.GetSubagentSpawned(); sp != nil && !sp.GetAccepted() {
				return finishTextTurn(stream, turnID, sessID, 2, "Subagent rejected: "+sp.GetErrorMessage(), 50, 25)
			}
			if upd := cf.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
				finalOut = upd.GetFinalOutput()
				break
			}
		}
		return finishTextTurn(stream, turnID, sessID, 2, "Delegation complete: "+finalOut, 80, 40)
	}

	// Interactive browser E2E HITL approval pause.
	if strings.Contains(text, "TRIGGER_BROWSER_APPROVAL") {
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "browser-approve-" + turnID,
					CallId:        "call-browser-approve-1",
					ToolName:      "update_ticket",
					ServerName:    "org-mcp",
					ArgumentsJson: `{"ticket_id":"ENG-42","status":"closed"}`,
					Reason:        "write_tool",
				},
			},
		}); err != nil {
			return err
		}
		dec, err := waitApprovalDecision(stream)
		if err != nil {
			return err
		}
		reply := "Browser approval denied."
		if dec.GetApproved() {
			reply = "Browser approval granted: ticket ENG-42 updated."
		}
		return finishTextTurn(stream, turnID, sessID, 2, reply, 50, 25)
	}

	// Interactive browser E2E HITL ask_user question pause.
	if strings.Contains(text, "TRIGGER_BROWSER_QUESTION") {
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_AskUserRequest{
				AskUserRequest: &harnesspb.AskUserRequest{
					QuestionId: "q-browser-1",
					Questions: []*harnesspb.QuestionItem{{
						Key:    "env",
						Header: "Environment",
						Prompt: "Which environment should I deploy?",
						Options: []*harnesspb.QuestionOption{
							{Label: "Staging"},
							{Label: "Sandbox"},
						},
					}},
				},
			},
		}); err != nil {
			return err
		}
		ans, err := waitAskUserResponse(stream)
		if err != nil {
			return err
		}
		chosen := "unknown"
		for _, v := range ans.GetAnswers() {
			if len(v.GetValues()) > 0 {
				chosen = v.GetValues()[0]
				break
			}
		}
		return finishTextTurn(stream, turnID, sessID, 2, "Browser question answered: "+chosen, 50, 25)
	}

	// Long-running turn that blocks until CancelTurn arrives (or HoldBlock closes).
	if strings.Contains(text, "HOLD_FOR_STOP_AND_SEND") || strings.Contains(text, "TRIGGER_BROWSER_HOLD") {
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TextDelta{
				TextDelta: &harnesspb.TextDelta{PartId: "hold-1", Delta: "Working on long task..."},
			},
		}); err != nil {
			return err
		}

		h.Mu.Lock()
		holdCh := h.HoldBlock
		startedCh := h.HoldStarted
		h.Mu.Unlock()

		if startedCh != nil {
			select {
			case <-startedCh:
			default:
				close(startedCh)
			}
		}

		cancelCh := make(chan bool, 1)
		go func() {
			for {
				cf, rerr := stream.Recv()
				if rerr != nil {
					cancelCh <- false
					return
				}
				if cf.GetCancelTurn() != nil {
					cancelCh <- true
					return
				}
			}
		}()

		canceled := false
		if holdCh != nil {
			select {
			case gotCancel := <-cancelCh:
				canceled = gotCancel
			case <-holdCh:
			case <-stream.Context().Done():
				canceled = true
			}
		} else {
			select {
			case gotCancel := <-cancelCh:
				canceled = gotCancel
			case <-stream.Context().Done():
				canceled = true
			case <-time.After(15 * time.Second):
			}
		}

		st := harnesspb.TurnStatus_TURN_STATUS_COMPLETED
		if canceled {
			st = harnesspb.TurnStatus_TURN_STATUS_CANCELLED
			h.Mu.Lock()
			h.CanceledTurns[turnID] = true
			h.Mu.Unlock()
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status: st,
				},
			},
		})
	}

	// Unattended Routine approval probe (verifies unattended auto-deny!).
	if start.GetUnattended() && (pauseUnattended || strings.Contains(text, "Clean staging tables")) {
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "routine-approve-" + turnID,
					CallId:        "call-approve-1",
					ToolName:      "delete_records",
					ServerName:    "org-mcp",
					ArgumentsJson: `{"table":"staging"}`,
					Reason:        "write_tool",
				},
			},
		}); err != nil {
			return err
		}
		dec, err := waitApprovalDecision(stream)
		if err != nil {
			return err
		}
		if !dec.GetApproved() {
			h.Mu.Lock()
			h.UnattendedDeny = true
			h.Mu.Unlock()
		}
		return finishTextTurn(stream, turnID, sessID, 2, "Routine completed after unattended denial.", 50, 25)
	}

	// Standard interactive turn: stream live deltas + usage + context occupancy + completion.
	if err := stream.Send(&harnesspb.ServerFrame{
		Seq:    1,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{Phase: harnesspb.TurnPhase_TURN_PHASE_WORKING},
		},
	}); err != nil {
		return err
	}
	if err := stream.Send(&harnesspb.ServerFrame{
		Seq:    2,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_TextDelta{
			TextDelta: &harnesspb.TextDelta{PartId: "stream-1", Delta: "Hello "},
		},
	}); err != nil {
		return err
	}
	if err := stream.Send(&harnesspb.ServerFrame{
		Seq:    3,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_TextDelta{
			TextDelta: &harnesspb.TextDelta{PartId: "stream-1", Delta: "from guild!"},
		},
	}); err != nil {
		return err
	}
	return finishTextTurn(stream, turnID, sessID, 4, "Hello from guild!", 320, 180)
}

func finishTextTurn(
	stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame],
	turnID, sessID string,
	startSeq uint64,
	finalText string,
	inTok, outTok int64,
) error {
	if err := stream.Send(&harnesspb.ServerFrame{
		Seq:    startSeq,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_UsageReport{
			UsageReport: &harnesspb.UsageReport{
				InputTokens:  inTok,
				OutputTokens: outTok,
				Model:        "claude-sonnet-4",
			},
		},
	}); err != nil {
		return err
	}
	if err := stream.Send(&harnesspb.ServerFrame{
		Seq:    startSeq + 1,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_ContextOccupancy{
			ContextOccupancy: &harnesspb.ContextOccupancy{
				SessionId:      sessID,
				OccupiedTokens: 14500,
				ContextLimit:   200000,
				Model:          "claude-sonnet-4",
			},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&harnesspb.ServerFrame{
		Seq:    startSeq + 2,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
				FinalText: finalText,
			},
		},
	})
}

func waitApprovalDecision(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) (*harnesspb.ApprovalDecision, error) {
	for {
		cf, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if dec := cf.GetApprovalDecision(); dec != nil {
			return dec, nil
		}
	}
}

func waitAskUserResponse(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) (*harnesspb.AskUserResponse, error) {
	for {
		cf, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if resp := cf.GetAskUserResponse(); resp != nil {
			return resp, nil
		}
	}
}

func targetActorFromContext(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(substrate.TargetActorHeader)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// MockSubstrateEnv bundles an in-process subtest.MockManager, subtest.FakeIDP,
// ES256 ActorJWTVerifier, and MockHarness for Direct-Substrate tests.
type MockSubstrateEnv struct {
	Manager         *subtest.MockManager
	IDP             *subtest.FakeIDP
	Verifier        *substrate.ActorJWTVerifier
	Harness         *MockHarness
	ControlAudience string
}

// NewMockSubstrateEnv starts an in-process Substrate MockManager + FakeIDP + MockHarness.
func NewMockSubstrateEnv(t testing.TB) *MockSubstrateEnv {
	t.Helper()
	mgr := subtest.NewMockManager()
	idp := subtest.NewFakeIDP()
	const aud = "guild-control"
	verifier, err := idp.NewVerifier(aud)
	if err != nil {
		mgr.Close()
		idp.Close()
		t.Fatalf("FakeIDP.NewVerifier: %v", err)
	}
	h := NewMockHarness()
	mgr.SetDefaultHarness(h)
	return &MockSubstrateEnv{
		Manager:         mgr,
		IDP:             idp,
		Verifier:        verifier,
		Harness:         h,
		ControlAudience: aud,
	}
}

// Close releases the mock router and fake IDP servers.
func (e *MockSubstrateEnv) Close() {
	if e == nil {
		return
	}
	if e.Manager != nil {
		_ = e.Manager.Close()
	}
	if e.IDP != nil {
		e.IDP.Close()
	}
}

// AppOptions returns the httpapi.AppOption slice wiring this MockSubstrateEnv into httpapi.NewApp.
func (e *MockSubstrateEnv) AppOptions() []httpapi.AppOption {
	return []httpapi.AppOption{
		httpapi.WithSubstrateManager(e.Manager),
		httpapi.WithActorJWTVerifier(e.Verifier),
	}
}

// MintActorJWT signs a valid ES256 Substrate ActorJWT using FakeIDP.
func (e *MockSubstrateEnv) MintActorJWT(t testing.TB, atespace, actorName, actorUID string, audiences ...string) string {
	t.Helper()
	if len(audiences) == 0 {
		audiences = []string{e.ControlAudience}
	}
	tok, err := e.IDP.MintActorJWT(atespace, actorName, actorUID, audiences, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT(%s/%s): %v", atespace, actorName, err)
	}
	return tok
}

// NewMockMCPServer serves an upstream MCP JSON-RPC 2.0 endpoint used both as
// the Gateway MCP (for Apps data functions) and as a Personal MCP upstream.
func NewMockMCPServer() (*httptest.Server, *int) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "mock-mcp", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "crm_list_deals",
							"description": "List CRM deals by stage",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"stage": map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"guildClass":   "read",
								"readOnlyHint": true,
							},
						},
						{
							"name":        "crm_update_deal",
							"description": "Update a CRM deal status",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"deal_id": map[string]any{"type": "string"},
									"stage":   map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"guildClass": "write",
							},
						},
						{
							"name":        "echo_note",
							"description": "Echo a note from personal MCP",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"note": map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"readOnlyHint": true,
							},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			out, _ := json.Marshal(map[string]any{
				"tool":       p.Name,
				"arguments":  p.Arguments,
				"call_count": c,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": string(out)},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	}))
	return srv, &calls
}

// CallMCPJSONRPC sends a JSON-RPC 2.0 request to an MCP endpoint and asserts HTTP 200.
func CallMCPJSONRPC(t *testing.T, url, bearer, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s (%s): %v", url, method, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s (%s): status=%d body=%s", url, method, resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode MCP response (%s): %v raw=%s", method, err, string(raw))
	}
	return out
}

// WaitForCondition polls cond until it returns true or timeout elapses.
func WaitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

// Unused helper guard for fmt.
var _ = fmt.Sprintf
