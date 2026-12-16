package runtime_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
	"guild.dev/server/pkg/telemetry"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

const testHarnessImage = "registry.example.com/guild/harness-general@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// ============================================================================
// Test Fixture & Programmable Mocks
// ============================================================================

type runtimeFixture struct {
	pool         *pgxpool.Pool
	store        *runtime.Store
	threadsStore *threads.Store
	objects      *s3.MemoryStore
	mockSub      *subtest.MockManager
	harnessSrv   *mockHarnessServer
	sink         *recordingSink
	hookSrv      *mockMCPHookServer
	rt           *runtime.Runtime

	orgID   string
	admin   *auth.User
	alice   *auth.User
	bot     *auth.User
	harness *runtime.HarnessRow
	profile *runtime.ProfileRow
}

type mockHarnessServer struct {
	harnesspb.UnimplementedHarnessServiceServer

	mu                 sync.Mutex
	caps               *harnesspb.CapabilitiesResponse
	configs            []*harnesspb.ConfigureSessionRequest
	startTurns         []*harnesspb.StartTurn
	onConfigureSession func(ctx context.Context, req *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error)
	onRunTurn          func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error
}

func newMockHarnessServer() *mockHarnessServer {
	return &mockHarnessServer{
		caps: &harnesspb.CapabilitiesResponse{
			HarnessId:           "guild-general",
			HarnessVersion:      "0.9.0",
			SupportsThinking:    true,
			SupportsCompaction:  true,
			CompactionCommand:   "/compact",
			SupportsSteering:    true,
			SupportsApprovals:   true,
			SupportsAskUser:     true,
			SupportsSubagents:   true,
			ContextWindowTokens: 128000,
			SupportedProtocols:  []string{"openai_chat", "anthropic_messages"},
		},
	}
}

func (m *mockHarnessServer) GetCapabilities(_ context.Context, _ *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	return m.caps, nil
}

func (m *mockHarnessServer) ConfigureSession(ctx context.Context, req *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	m.mu.Lock()
	m.configs = append(m.configs, req)
	fn := m.onConfigureSession
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &harnesspb.ConfigureSessionResponse{
		Ok:                   true,
		ResumedExistingState: true,
		Capabilities:         m.caps,
	}, nil
}

func (m *mockHarnessServer) RunTurn(stream harnesspb.HarnessService_RunTurnServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	var target string
	if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
		if vals := md.Get(substrate.TargetActorHeader); len(vals) > 0 {
			target = vals[0]
		}
	}
	if st := first.GetStartTurn(); st != nil {
		m.mu.Lock()
		m.startTurns = append(m.startTurns, st)
		m.mu.Unlock()
	}

	m.mu.Lock()
	fn := m.onRunTurn
	m.mu.Unlock()
	if fn != nil {
		return fn(stream, target, first)
	}
	// Default echo response.
	turnID := first.GetStartTurn().GetTurnId()
	_ = stream.Send(&harnesspb.ServerFrame{
		Seq:    1,
		TurnId: turnID,
		Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "Hello back!"}},
	})
	return stream.Send(&harnesspb.ServerFrame{
		Seq:    2,
		TurnId: turnID,
		Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
				FinalText: "Hello back!",
			},
		},
	})
}

type hookCallRecord struct {
	Tool    string
	Headers http.Header
	Args    map[string]any
}

type mockMCPHookServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	calls   []hookCallRecord
	results map[string]string
}

func newMockMCPHookServer(t *testing.T) *mockMCPHookServer {
	t.Helper()
	m := &mockMCPHookServer{
		results: map[string]string{
			"recall_memory": "Remembered fact: Alice prefers Go 1.24.",
			"retain_turn":   "ok",
			"subagent_done": "recorded",
		},
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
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
			w.Header().Set("Mcp-Session-Id", "hook-sess-1")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"serverInfo":      map[string]string{"name": "mock-memory-mcp", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			m.mu.Lock()
			m.calls = append(m.calls, hookCallRecord{
				Tool:    p.Name,
				Headers: r.Header.Clone(),
				Args:    p.Arguments,
			})
			reply := m.results[p.Name]
			m.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]string{{"type": "text", "text": reply}},
					"isError": false,
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusNotFound)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockMCPHookServer) Calls() []hookCallRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]hookCallRecord, len(m.calls))
	copy(out, m.calls)
	return out
}

type recordingSink struct {
	mu             sync.Mutex
	deltas         []string
	thinkDeltas    []string
	phases         []string
	toolsStarted   []string
	toolsCompleted []string
	resets         int
	dones          []string
	subEvents      []runtime.SubagentEvent
}

func (s *recordingSink) OnLiveDelta(_, _, kind, content string) {
	s.mu.Lock()
	if kind == "thinking_delta" {
		s.thinkDeltas = append(s.thinkDeltas, content)
	} else {
		s.deltas = append(s.deltas, content)
	}
	s.mu.Unlock()
}

func (s *recordingSink) OnLivePhase(_, _, phase string) {
	s.mu.Lock()
	s.phases = append(s.phases, phase)
	s.mu.Unlock()
}

func (s *recordingSink) OnLiveToolStarted(_, _, callID, name, _, _ string) {
	s.mu.Lock()
	s.toolsStarted = append(s.toolsStarted, callID+":"+name)
	s.mu.Unlock()
}

func (s *recordingSink) OnLiveToolCompleted(_, _, callID, name, _ string, _ bool) {
	s.mu.Lock()
	s.toolsCompleted = append(s.toolsCompleted, callID+":"+name)
	s.mu.Unlock()
}

func (s *recordingSink) OnLiveReset(_, _ string) {
	s.mu.Lock()
	s.resets++
	s.mu.Unlock()
}

func (s *recordingSink) OnLiveDone(_, _, messageID string) {
	s.mu.Lock()
	s.dones = append(s.dones, messageID)
	s.mu.Unlock()
}

func (s *recordingSink) OnSubagentEvent(ev runtime.SubagentEvent) {
	s.mu.Lock()
	s.subEvents = append(s.subEvents, ev)
	s.mu.Unlock()
}

func setupRuntimeTest(t *testing.T, opts ...runtime.RuntimeOption) *runtimeFixture {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	botID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, oidc_roles)
		VALUES
		  ($1, $4, 'admin@example.com', '', 'admin', 'oidc', ARRAY['guild-admin', 'eng']),
		  ($2, $4, 'alice@example.com', '', 'member', 'oidc', ARRAY['eng', 'mcp:docs']),
		  ($3, $4, 'ci-bot@example.com', '', 'member', 'oidc', ARRAY['ci-runner'])
	`, adminID, aliceID, botID, orgID); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'engineering')`, teamID, orgID); err != nil {
		t.Fatalf("insert team: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID); err != nil {
		t.Fatalf("insert team_member: %v", err)
	}

	store := runtime.NewStore(pool)
	threadsStore := threads.NewStore(pool, nil)
	objs := s3.NewMemoryStore()
	mockSub := subtest.NewMockManager()
	t.Cleanup(func() { _ = mockSub.Close() })

	harnessSrv := newMockHarnessServer()
	mockSub.SetDefaultHarness(harnessSrv)

	hookSrv := newMockMCPHookServer(t)
	sink := &recordingSink{}

	harnesses, err := store.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{
		{
			Slug:        "general",
			Label:       "General Harness",
			Description: "Default Go harness",
			ImageRef:    testHarnessImage,
			Capabilities: runtime.HarnessCapabilities{
				HarnessID:           "guild-general",
				SupportsThinking:    true,
				SupportsCompaction:  true,
				CompactionCommand:   "/compact",
				SupportsSteering:    true,
				SupportsApprovals:   true,
				SupportsAskUser:     true,
				SupportsSubagents:   true,
				ContextWindowTokens: 128000,
			},
			DefaultCPUMillicores: 2000,
			DefaultMemoryBytes:   2 * 1024 * 1024 * 1024,
			SnapshotFidelity:     "volumes",
			Enabled:              true,
		},
	})
	if err != nil {
		t.Fatalf("EnsureBuiltinHarnesses: %v", err)
	}

	profile, err := store.EnsureDefaultProfile(ctx, orgID, runtime.ProfileRow{
		Slug:         "assistant",
		Label:        "Assistant",
		Description:  "Default assistant profile",
		HarnessID:    harnesses[0].ID,
		ModelRoute:   "claude-sonnet-4",
		SystemPrompt: "You are a helpful Guild assistant.\n{{GUILD_INSTRUCTIONS}}",
		MCPPolicy: runtime.MCPPolicy{
			Mode:          "all_allowed",
			ToolAllowlist: []string{"docs_read", "docs_search", "shell_exec"},
		},
		HooksConfig: &runtime.HooksConfig{
			Hooks: []runtime.LifecycleHook{
				{
					ID:       "memory-recall",
					Event:    runtime.HookEventSessionStart,
					MCPURL:   hookSrv.srv.URL,
					ToolName: "recall_memory",
				},
				{
					ID:       "memory-retain",
					Event:    runtime.HookEventAfterTurn,
					MCPURL:   hookSrv.srv.URL,
					ToolName: "retain_turn",
				},
				{
					ID:       "subagent-audit",
					Event:    runtime.HookEventSubagentComplete,
					MCPURL:   hookSrv.srv.URL,
					ToolName: "subagent_done",
				},
			},
		},
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:               true,
			MaxDepth:              2,
			MaxConcurrent:         4,
			MaxTotalPerTurn:       8,
			AllowedProfiles:       []string{"assistant"},
			DefaultTimeoutSeconds: 30,
			MaxTimeoutSeconds:     60,
		},
		AvailableInWork:  true,
		IsDefaultThread:  true,
		IsDefaultRoutine: true,
	})
	if err != nil {
		t.Fatalf("EnsureDefaultProfile: %v", err)
	}

	mcpClient := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	hookRunner := runtime.NewHookRunner(mcpClient, slog.Default())

	allOpts := []runtime.RuntimeOption{
		runtime.WithStreamSink(sink),
		runtime.WithSubagentSink(sink),
		runtime.WithHookRunner(hookRunner),
		runtime.WithLogger(slog.Default()),
	}
	allOpts = append(allOpts, opts...)

	rt := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:                   "guild",
			GatewayBaseURL:             "http://guild-gateway.guild.svc/v1",
			GatewayMCPURL:              "http://guild-gateway.guild.svc/mcp",
			SelfBaseURL:                "http://guild-server.guild.svc:8080",
			CancelGracePeriod:          2 * time.Second,
			StreamReconnectMaxAttempts: 3,
			StreamReconnectBaseBackoff: 20 * time.Millisecond,
		},
		store,
		threadsStore,
		objs,
		mockSub,
		allOpts...,
	)
	t.Cleanup(func() { _ = rt.Close() })

	return &runtimeFixture{
		pool:         pool,
		store:        store,
		threadsStore: threadsStore,
		objects:      objs,
		mockSub:      mockSub,
		harnessSrv:   harnessSrv,
		sink:         sink,
		hookSrv:      hookSrv,
		rt:           rt,
		orgID:        orgID,
		admin:        &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin", IdentityType: "oidc", OIDCRoles: []string{"guild-admin", "eng"}},
		alice:        &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member", IdentityType: "oidc", OIDCRoles: []string{"eng", "mcp:docs"}},
		bot:          &auth.User{ID: botID, OrgID: orgID, Email: "ci-bot@example.com", Role: "bot", IdentityType: "workload", OIDCRoles: []string{"ci-runner"}},
		harness:      &harnesses[0],
		profile:      profile,
	}
}

func waitForTurnStatus(t *testing.T, store *threads.Store, cmdID, chatID string, wantStatuses ...string) *threads.TurnCommand {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		cmd, err := store.GetTurnCommand(context.Background(), cmdID, chatID)
		if err == nil && cmd != nil {
			for _, w := range wantStatuses {
				if cmd.Status == w {
					return cmd
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	cmd, _ := store.GetTurnCommand(context.Background(), cmdID, chatID)
	t.Fatalf("timed out waiting for turn %s status %v (last=%+v)", cmdID, wantStatuses, cmd)
	return nil
}

// ============================================================================
// 1. Full Turn Execution + StepCommit + Occupancy + Usage + Recall/Retain Hooks
// ============================================================================

func TestFullTurnExecutionWithHooksStepCommitOccupancyUsage(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if !strings.Contains(st.GetTurnInstructions(), "Remembered fact: Alice prefers Go 1.24.") {
			return fmt.Errorf("missing recalled memory in turn_instructions: %q", st.GetTurnInstructions())
		}
		frames := []*harnesspb.ServerFrame{
			{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_PhaseChanged{PhaseChanged: &harnesspb.PhaseChanged{Phase: harnesspb.TurnPhase_TURN_PHASE_WORKING}}},
			{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ThinkingDelta{ThinkingDelta: &harnesspb.ThinkingDelta{PartId: "th1", Delta: "Planning lookup..."}}},
			{Seq: 3, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "Let me check the docs."}}},
			{Seq: 4, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "s1", Reason: "before_tools"}}},
			{Seq: 5, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallStarted{ToolCallStarted: &harnesspb.ToolCallStarted{CallId: "c1", ToolName: "docs_search", ServerName: "guild-gateway", ArgumentsJson: `{"q":"v0.9"}`}}},
			{Seq: 6, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallCompleted{ToolCallCompleted: &harnesspb.ToolCallCompleted{CallId: "c1", IsError: false, ResultSummary: "found 3 docs", DurationMs: 42}}},
			{Seq: 7, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p2", Delta: "All done: found 3 docs!"}}},
			{Seq: 8, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ContextOccupancy{ContextOccupancy: &harnesspb.ContextOccupancy{OccupiedTokens: 1200, ContextLimit: 128000, Model: "claude-sonnet-4"}}},
			{Seq: 9, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_UsageReport{UsageReport: &harnesspb.UsageReport{InputTokens: 900, OutputTokens: 300, ReasoningTokens: 50, CachedTokens: 100, Model: "claude-sonnet-4", CostMicros: 4200}}},
			{Seq: 10, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "All done: found 3 docs!"}}},
		}
		for _, fr := range frames {
			if err := stream.Send(fr); err != nil {
				return err
			}
		}
		return nil
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Search v0.9 docs please",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Wait briefly for async after_turn retain hook.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.hookSrv.Calls()) >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify hook calls & Guild-verified principal headers!
	hookCalls := f.hookSrv.Calls()
	if len(hookCalls) < 2 {
		t.Fatalf("expected recall + retain hook calls, got %d", len(hookCalls))
	}
	if hookCalls[0].Tool != "recall_memory" {
		t.Errorf("first hook = %q, want recall_memory", hookCalls[0].Tool)
	}
	if hookCalls[1].Tool != "retain_turn" {
		t.Errorf("second hook = %q, want retain_turn", hookCalls[1].Tool)
	}
	for _, hc := range hookCalls {
		if got := hc.Headers.Get("X-Verified-Email"); got != "alice@example.com" {
			t.Errorf("hook %s X-Verified-Email = %q, want alice@example.com", hc.Tool, got)
		}
		if got := hc.Headers.Get("X-Verified-Principal-Kind"); got != "human" {
			t.Errorf("hook %s X-Verified-Principal-Kind = %q, want human", hc.Tool, got)
		}
		if got := hc.Headers.Get("X-Verified-Teams"); got != "engineering" {
			t.Errorf("hook %s X-Verified-Teams = %q, want engineering", hc.Tool, got)
		}
		if got := hc.Headers.Get("X-Guild-Org-ID"); got != f.orgID {
			t.Errorf("hook %s X-Guild-Org-ID = %q, want %s", hc.Tool, got, f.orgID)
		}
		if got := hc.Headers.Get("X-Guild-Thread-ID"); got != chat.ID {
			t.Errorf("hook %s X-Guild-Thread-ID = %q, want %s", hc.Tool, got, chat.ID)
		}
	}

	// Verify actor_bindings created and chat bound to Substrate Actor.
	chatBinding, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || chatBinding.ActiveActorUID == nil {
		t.Fatalf("expected active_actor_uid on chat, got %+v err=%v", chatBinding, err)
	}
	ab, err := f.store.GetActiveByUID(ctx, *chatBinding.ActiveActorUID)
	if err != nil || ab == nil || ab.Email != "alice@example.com" {
		t.Fatalf("expected active actor_bindings for alice, got %+v err=%v", ab, err)
	}

	// Verify thread_events contains user_message, pre-tool step assistant_message, tool_call, tool_result, final assistant_message.
	events, err := f.threadsStore.ListEvents(ctx, f.orgID, chat.ID)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) < 5 {
		t.Fatalf("expected >= 5 persisted thread_events, got %d", len(events))
	}

	// Verify context occupancy & usage_events persisted.
	occ, err := f.threadsStore.GetContextOccupancy(ctx, f.orgID, chat.ID)
	if err != nil || occ.Tokens == nil || *occ.Tokens != 1200 || occ.ContextLimit == nil || *occ.ContextLimit != 128000 {
		t.Fatalf("unexpected context occupancy: %+v err=%v", occ, err)
	}
	var usageCount int
	if err := f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE chat_id = $1::uuid AND input_tokens = 900 AND output_tokens = 300`, chat.ID).Scan(&usageCount); err != nil || usageCount != 1 {
		t.Fatalf("expected 1 usage_events row, got %d err=%v", usageCount, err)
	}

	// Verify StreamSink observed StepCommit reset, thinking, deltas, tools, and done.
	f.sink.mu.Lock()
	resets := f.sink.resets
	toolsStarted := len(f.sink.toolsStarted)
	toolsCompleted := len(f.sink.toolsCompleted)
	thinkCount := len(f.sink.thinkDeltas)
	f.sink.mu.Unlock()
	if resets < 1 || toolsStarted != 1 || toolsCompleted != 1 || thinkCount != 1 {
		t.Fatalf("unexpected sink observations: resets=%d started=%d completed=%d think=%d", resets, toolsStarted, toolsCompleted, thinkCount)
	}
}

// ============================================================================
// 2. Interactive HITL Approval, Judge, Unattended Auto-Deny, & AskUser
// ============================================================================

func TestInteractiveHITLApprovalAndAskUser(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	gotApproval := make(chan *harnesspb.ApprovalDecision, 1)
	gotAnswer := make(chan *harnesspb.AskUserResponse, 1)

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		// 1. Emit ApprovalRequest and wait for ApprovalDecision.
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "appr-1",
					CallId:        "call-write-1",
					ToolName:      "project_write",
					ServerName:    "guild-machine",
					ArgumentsJson: `{"path":"main.go"}`,
					Reason:        "write_tool",
				},
			},
		}); err != nil {
			return err
		}
		cf1, err := stream.Recv()
		if err != nil {
			return err
		}
		dec := cf1.GetApprovalDecision()
		gotApproval <- dec

		if st.GetUnattended() {
			// Unattended run should receive auto-deny and complete cleanly.
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "denied: " + dec.GetReason(),
					},
				},
			})
		}

		// 2. Emit AskUserRequest and wait for AskUserResponse.
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_AskUserRequest{
				AskUserRequest: &harnesspb.AskUserRequest{
					QuestionId: "q-1",
					Questions: []*harnesspb.QuestionItem{
						{Key: "env", Header: "Target", Prompt: "Which env?", Options: []*harnesspb.QuestionOption{{Label: "staging"}, {Label: "prod"}}},
					},
				},
			},
		}); err != nil {
			return err
		}
		cf2, err := stream.Recv()
		if err != nil {
			return err
		}
		gotAnswer <- cf2.GetAskUserResponse()

		return stream.Send(&harnesspb.ServerFrame{
			Seq:    3,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "approved and answered!",
				},
			},
		})
	}

	// Interactive Thread test.
	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Write main.go",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Wait until approval_request event is persisted under the turn-scoped call_id.
	scopedCallID := "runtime:" + cmd.ID + ":call-write-1"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ok, _ := f.threadsStore.HasApprovalRequest(ctx, chat.ID, scopedCallID)
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if err := f.rt.RecordApproval(ctx, chat.ID, scopedCallID, true); err != nil {
		t.Fatalf("RecordApproval: %v", err)
	}
	if err := f.rt.ResolveApproval(ctx, chat.ID, scopedCallID); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}

	select {
	case dec := <-gotApproval:
		if !dec.GetApproved() || dec.GetApprovalId() != "appr-1" {
			t.Fatalf("unexpected ApprovalDecision: %+v", dec)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ApprovalDecision on stream")
	}

	// Wait until question_request is persisted, then answer it.
	reqID := runtime.RuntimeEventID("question:" + cmd.ID + ":q-1")
	deadline = time.Now().Add(5 * time.Second)
	var qPayload json.RawMessage
	for time.Now().Before(deadline) {
		evs, _ := f.threadsStore.ListEvents(ctx, f.orgID, chat.ID)
		found := false
		for _, e := range evs {
			if e.ID == reqID {
				qPayload = e.Event
				found = true
				break
			}
		}
		if found {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	var parsedQ struct {
		Questions []struct {
			Question string   `json:"question"`
			Choices  []string `json:"choices"`
			Multiple bool     `json:"multiple"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(qPayload, &parsedQ); err != nil || len(parsedQ.Questions) != 1 {
		t.Fatalf("expected persisted question_request payload with 1 question, got err=%v payload=%s", err, string(qPayload))
	}
	if parsedQ.Questions[0].Choices == nil {
		t.Fatalf("expected non-nil choices array in question_request payload, got: %s", string(qPayload))
	}
	if err := f.rt.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"staging"}}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	select {
	case ans := <-gotAnswer:
		if ans.GetQuestionId() != "q-1" || len(ans.GetAnswers()["env"].GetValues()) != 1 || ans.GetAnswers()["env"].GetValues()[0] != "staging" {
			t.Fatalf("unexpected AskUserResponse: %+v", ans)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AskUserResponse on stream")
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Unattended Thread test: verifies auto-deny without blocking.
	unattChat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	unattCmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, unattChat.ID, threads.SubmitTurnRequest{
		MessageID:  crypto.UUIDv7(),
		Content:    "Run routine write",
		Unattended: true,
	})
	if err != nil {
		t.Fatalf("Submit unattended: %v", err)
	}
	select {
	case dec := <-gotApproval:
		if dec.GetApproved() || dec.GetReason() != "unattended_execution_requires_human_approval" {
			t.Fatalf("expected unattended auto-deny, got %+v", dec)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for unattended auto-deny")
	}
	waitForTurnStatus(t, f.threadsStore, unattCmd.ID, unattChat.ID, "completed")
}

// ============================================================================
// 3. Mid-Turn Steer and Cooperative Cancel
// ============================================================================

func TestMidTurnSteerAndCancel(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	turnStarted := make(chan struct{}, 1)
	gotSteer := make(chan string, 1)
	gotCancel := make(chan string, 1)

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_PhaseChanged{PhaseChanged: &harnesspb.PhaseChanged{Phase: harnesspb.TurnPhase_TURN_PHASE_WORKING}},
		})
		select {
		case turnStarted <- struct{}{}:
		default:
		}
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if steer := cf.GetSteerTurn(); steer != nil {
				gotSteer <- steer.GetText()
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "Steered!"}},
				})
			}
			if cancel := cf.GetCancelTurn(); cancel != nil {
				gotCancel <- cancel.GetReason()
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    3,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:    harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
							FinalText: "Steered!",
						},
					},
				})
			}
		}
	}

	chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Long running task",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	<-turnStarted
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.rt.LiveBuffers(chat.ID).Phase == "working" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := f.rt.Steer(ctx, chat.ID, "Focus on pkg/runtime only"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	select {
	case txt := <-gotSteer:
		if txt != "Focus on pkg/runtime only" {
			t.Fatalf("unexpected steer text: %q", txt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SteerTurn")
	}

	if err := f.rt.Stop(ctx, f.orgID, f.alice.ID, chat.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case reason := <-gotCancel:
		if reason != "user_requested" {
			t.Fatalf("unexpected cancel reason: %q", reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CancelTurn")
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "cancelled")
}

// ============================================================================
// 4. Manual Compaction
// ============================================================================

func TestManualCompaction(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		if cs := first.GetCompactSession(); cs != nil {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: cs.GetTurnId(),
				Event:  &harnesspb.ServerFrame_PhaseChanged{PhaseChanged: &harnesspb.PhaseChanged{Phase: harnesspb.TurnPhase_TURN_PHASE_COMPACTING}},
			})
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: cs.GetTurnId(),
				Event:  &harnesspb.ServerFrame_ContextOccupancy{ContextOccupancy: &harnesspb.ContextOccupancy{OccupiedTokens: 800, ContextLimit: 128000, Model: "claude-sonnet-4"}},
			})
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    3,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_CompactionCompleted{
					CompactionCompleted: &harnesspb.CompactionCompleted{
						Compacted:    true,
						Summary:      "Compacted 20 messages into concise summary",
						TokensBefore: 42000,
						TokensAfter:  800,
					},
				},
			})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    4,
				TurnId: cs.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED}},
			})
		}
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "hi"}},
		})
	}

	chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if !f.rt.CompactionAvailable(ctx, chat.ID) {
		t.Fatal("expected CompactionAvailable == true")
	}

	// Run one turn first so the Thread has an active Actor.
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "hello",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	res, err := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !res.Compacted || res.Status != "compacted" || res.BeforeTokens == nil || *res.BeforeTokens != 42000 || res.AfterTokens == nil || *res.AfterTokens != 800 {
		t.Fatalf("unexpected CompactionResult: %+v", res)
	}
	cached, err := f.rt.CompactionStatus(ctx, chat.ID, res.TaskID)
	if err != nil || !cached.Compacted {
		t.Fatalf("CompactionStatus failed: %+v err=%v", cached, err)
	}
}

// ============================================================================
// 5. Stream Reconnect (resume_after_seq) & Actor Crash Recovery
// ============================================================================

func TestStreamReconnectAndActorCrashRecovery(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var attempts atomic.Int32
	var seenResumeSeq atomic.Uint64

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		n := attempts.Add(1)
		if n == 1 {
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "Part1 "}}})
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "s1"}}})
			return io.EOF // Simulate abrupt transport drop before TurnCompleted!
		}
		seenResumeSeq.Store(st.GetResumeAfterSeq())
		// Replay seq 2 (must be deduped!) and continue with seq 3 & 4.
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "s1"}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 3, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p2", Delta: "Part2!"}}})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    4,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Part2!"}},
		})
	}

	chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Drop and reconnect",
	})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")
	if seenResumeSeq.Load() != 2 {
		t.Fatalf("expected resume_after_seq=2 on reconnect, got %d", seenResumeSeq.Load())
	}

	// Now simulate ACTOR_STATE_CRASHED on the Thread's Actor and verify RevertActor + ResumeActor recovers!
	binding, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || binding.ActiveActorName == nil {
		t.Fatalf("expected active actor binding: %+v err=%v", binding, err)
	}
	if err := f.mockSub.SimulateCrash("guild", *binding.ActiveActorName, "oom killed"); err != nil {
		t.Fatalf("SimulateCrash: %v", err)
	}
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Turn after crash",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	reverted := false
	for _, call := range f.mockSub.Calls() {
		if call.Method == "RevertActor" && call.Name == *binding.ActiveActorName {
			reverted = true
			break
		}
	}
	if !reverted {
		t.Fatal("expected RevertActor call to recover crashed Thread Actor")
	}
}

// ============================================================================
// 6. Native Thread-Scoped Subagents: SYNC, ASYNC Wakeup, Cascading Cancel
// ============================================================================

func TestNativeSubagentsSyncAsyncAndCascadingCancel(t *testing.T) {
	t.Run("SYNC_Subagent_Lifecycle_And_Cleanup", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		var childActorTarget atomic.Value
		var receivedUpdate atomic.Value

		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if strings.Contains(target, "/sub-") {
				// Child subagent execution!
				childActorTarget.Store(target)
				_ = stream.Send(&harnesspb.ServerFrame{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "c1", Delta: "Researched 42 files."}}})
				_ = stream.Send(&harnesspb.ServerFrame{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_UsageReport{UsageReport: &harnesspb.UsageReport{InputTokens: 100, OutputTokens: 50, Model: "claude-sonnet-4"}}})
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    3,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Researched 42 files."}},
				})
			}

			// Parent Thread: spawn SYNC subagent with narrowed tool_allowlist!
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:     "req-sync-1",
						Role:          "Codebase Researcher",
						Prompt:        "Count Go files",
						Mode:          harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
						ToolAllowlist: []string{"docs_read", "forbidden_tool_not_in_parent"},
					},
				},
			}); err != nil {
				return err
			}

			// Expect immediate SubagentSpawned(accepted=true) then terminal SubagentUpdate.
			cf1, err := stream.Recv()
			if err != nil {
				return err
			}
			sp := cf1.GetSubagentSpawned()
			if sp == nil || !sp.GetAccepted() || sp.GetSubagentRunId() == "" || sp.GetChildChatId() == "" {
				return fmt.Errorf("unexpected SubagentSpawned: %+v", sp)
			}

			cf2, err := stream.Recv()
			if err != nil {
				return err
			}
			upd := cf2.GetSubagentUpdate()
			if upd == nil || !upd.GetTerminal() {
				return fmt.Errorf("expected terminal SubagentUpdate, got %+v", cf2)
			}
			receivedUpdate.Store(upd)

			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Parent got: " + upd.GetFinalOutput()}},
			})
		}

		chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Spawn sync researcher",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

		if childTarget, _ := childActorTarget.Load().(string); !strings.HasPrefix(childTarget, "guild/sub-") {
			t.Fatalf("expected dedicated sub-* Actor, got %q", childTarget)
		}
		upd, _ := receivedUpdate.Load().(*harnesspb.SubagentUpdate)
		if upd == nil || upd.GetFinalOutput() != "Researched 42 files." {
			t.Fatalf("unexpected SubagentUpdate: %+v", upd)
		}

		// Verify subagent_runs row, narrowed tool_allowlist (strict intersection!), revoked binding, & deleted Actor!
		subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
		if err != nil || len(subs) != 1 {
			t.Fatalf("expected 1 subagent_run, got %d err=%v", len(subs), err)
		}
		sub := subs[0]
		if sub.Status != "completed" || sub.ActorUID == nil || sub.ActorName == nil {
			t.Fatalf("unexpected subagent_run row: %+v", sub)
		}
		if len(sub.ToolAllowlist) != 1 || sub.ToolAllowlist[0] != "docs_read" {
			t.Fatalf("expected strictly intersected tool_allowlist [docs_read], got %v", sub.ToolAllowlist)
		}

		// Binding MUST be revoked after terminal settlement!
		activeBinding, err := f.store.GetActiveByUID(ctx, *sub.ActorUID)
		if err != nil || activeBinding != nil {
			t.Fatalf("expected child actor_binding to be revoked, got %+v err=%v", activeBinding, err)
		}
		// Verify original actor_binding row inherited Alice's principal & narrow tool_allowlist.
		var bindEmail string
		var bindTools []string
		if err := f.pool.QueryRow(ctx, `SELECT email, tool_allowlist FROM actor_bindings WHERE actor_uid = $1`, *sub.ActorUID).Scan(&bindEmail, &bindTools); err != nil {
			t.Fatalf("query child actor_bindings: %v", err)
		}
		if bindEmail != "alice@example.com" || len(bindTools) != 1 || bindTools[0] != "docs_read" {
			t.Fatalf("unexpected child binding email=%q tools=%v", bindEmail, bindTools)
		}

		// Verify child Substrate Actor was destroyed!
		if _, err := f.mockSub.GetActor(ctx, "guild", *sub.ActorName); err == nil {
			t.Fatalf("expected child Actor %s to be deleted", *sub.ActorName)
		}
	})

	t.Run("ASYNC_Subagent_Idle_Parent_Wakeup", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		releaseChild := make(chan struct{})
		wakeupReceived := make(chan string, 1)

		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if strings.Contains(target, "/sub-") {
				<-releaseChild
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Async report ready!"}},
				})
			}

			if strings.Contains(st.GetUserText(), "Async report ready!") {
				wakeupReceived <- st.GetUserText()
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Acknowledged async report"}},
				})
			}

			// First parent turn: spawn ASYNC child and finish IMMEDIATELY (leaving parent Thread idle).
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-async-1",
						Role:      "Background Analyst",
						Prompt:    "Generate report",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
					},
				},
			})
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if !cf.GetSubagentSpawned().GetAccepted() {
				return errors.New("async spawn rejected")
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Spawned background analyst."}},
			})
		}

		chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Run async analyst",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

		// Now release the background child while parent Thread is idle!
		close(releaseChild)

		select {
		case txt := <-wakeupReceived:
			if !strings.Contains(txt, "Async report ready!") {
				t.Fatalf("unexpected wakeup message: %q", txt)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for idle parent wakeup TurnCommand")
		}
		// Wait for the wakeup turn to finish cleanly before teardown.
		subs, _ := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
		if len(subs) == 1 {
			wakeupID := runtime.RuntimeEventID("subagent-wakeup:" + subs[0].ID)
			waitForTurnStatus(t, f.threadsStore, wakeupID, chat.ID, "completed")
		}
	})

	t.Run("Cascading_Cancel_And_Policy_Reject", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		childRunning := make(chan string, 1)
		rejectedCh := make(chan string, 1)

		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if strings.Contains(target, "/sub-") {
				childRunning <- target
				for {
					cf, err := stream.Recv()
					if err != nil {
						return err
					}
					if cf.GetCancelTurn() != nil {
						return stream.Send(&harnesspb.ServerFrame{
							Seq:    1,
							TurnId: st.GetTurnId(),
							Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED}},
						})
					}
				}
			}

			// First attempt disallowed profile override -> must be rejected cleanly without failing turn!
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:       "req-disallowed",
						Role:            "Forbidden",
						Prompt:          "Nope",
						Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
						ProfileOverride: "nonexistent-privileged",
					},
				},
			})
			cfReject, err := stream.Recv()
			if err != nil {
				return err
			}
			if cfReject.GetSubagentSpawned().GetAccepted() {
				return errors.New("expected disallowed profile_override to be rejected")
			}
			rejectedCh <- cfReject.GetSubagentSpawned().GetErrorMessage()

			// Now spawn a long-running ASYNC child, then wait for parent Stop!
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-long-child",
						Role:      "Long Worker",
						Prompt:    "Wait forever",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
					},
				},
			})
			_, _ = stream.Recv() // SubagentSpawned

			for {
				cf, err := stream.Recv()
				if err != nil {
					return err
				}
				if cf.GetCancelTurn() != nil {
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    3,
						TurnId: st.GetTurnId(),
						Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED}},
					})
				}
			}
		}

		chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Test policy & cascade cancel",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}

		select {
		case msg := <-rejectedCh:
			if !strings.Contains(msg, "not permitted") {
				t.Fatalf("unexpected rejection error: %q", msg)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for policy rejection")
		}

		childTarget := <-childRunning
		childName := strings.TrimPrefix(childTarget, "guild/")

		// Stopping parent MUST cascade cancel to active child and delete its Actor!
		if err := f.rt.Stop(ctx, f.orgID, f.alice.ID, chat.ID); err != nil {
			t.Fatalf("Stop parent: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "cancelled")

		subs, _ := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
		if len(subs) != 1 || subs[0].Status != "cancelled" {
			t.Fatalf("expected child subagent status=cancelled, got %+v", subs)
		}
		if _, err := f.mockSub.GetActor(ctx, "guild", childName); err == nil {
			t.Fatalf("expected cancelled child Actor %s to be deleted", childName)
		}
	})
}

// ============================================================================
// 7. ActorAuthenticator Security Tests
// ============================================================================

func TestActorAuthenticatorSecurity(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	idp := subtest.NewFakeIDP()
	t.Cleanup(idp.Close)

	verifier, err := idp.NewVerifier(substrate.AudienceGuildControl)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	authz := runtime.NewActorAuthenticator(verifier, f.store)

	chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	actorUID := crypto.UUIDv7()
	actorName := "thread-auth-1"
	userID := f.alice.ID
	chatID := chat.ID

	if _, err := f.store.CreateActorBinding(ctx, runtime.ActorBindingRow{
		ActorUID:      actorUID,
		Atespace:      "guild",
		ActorName:     actorName,
		OrgID:         f.orgID,
		UserID:        &userID,
		PrincipalKind: "human",
		Email:         f.alice.Email,
		Role:          "member",
		ChatID:        &chatID,
	}); err != nil {
		t.Fatalf("CreateActorBinding: %v", err)
	}

	// 1. Valid ES256 ActorJWT with aud=["guild-control"] -> ACCEPTED.
	validTok, err := idp.MintActorJWT("guild", actorName, actorUID, []string{substrate.AudienceGuildControl}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT: %v", err)
	}
	id, err := authz.ResolveAgentIdentity(ctx, substrate.AudienceGuildControl, "Bearer "+validTok)
	if err != nil || id == nil {
		t.Fatalf("expected valid ActorJWT to succeed, got err=%v", err)
	}
	if id.Namespace != "guild" || id.Name != actorName || id.SessionID != chatID {
		t.Fatalf("unexpected ActorIdentity: %+v", id)
	}

	// 2. worker-for-actor/ JWT -> STRICTLY REJECTED.
	workerTok, err := idp.MintWorkerJWT("guild", actorName, actorUID, "node-1", []string{substrate.AudienceGuildControl}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintWorkerJWT: %v", err)
	}
	if _, err := authz.ResolveAgentIdentity(ctx, substrate.AudienceGuildControl, "Bearer "+workerTok); err == nil {
		t.Fatal("expected worker-for-actor/ JWT to be strictly rejected")
	}

	// 3. Wrong audience (guild-gateway instead of guild-control) -> STRICTLY REJECTED.
	wrongAudTok, err := idp.MintActorJWT("guild", actorName, actorUID, []string{substrate.AudienceGuildGateway}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT wrong aud: %v", err)
	}
	if _, err := authz.ResolveAgentIdentity(ctx, substrate.AudienceGuildControl, "Bearer "+wrongAudTok); err == nil {
		t.Fatal("expected wrong-audience ActorJWT to be strictly rejected")
	}

	// 4. Expired token -> STRICTLY REJECTED.
	expiredTok, err := idp.MintActorJWT("guild", actorName, actorUID, []string{substrate.AudienceGuildControl}, -1*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT expired: %v", err)
	}
	if _, err := authz.ResolveAgentIdentity(ctx, substrate.AudienceGuildControl, "Bearer "+expiredTok); err == nil {
		t.Fatal("expected expired ActorJWT to be strictly rejected")
	}

	// 5. Revoked actor_bindings -> STRICTLY REJECTED.
	if err := f.store.RevokeActorBinding(ctx, actorUID); err != nil {
		t.Fatalf("RevokeActorBinding: %v", err)
	}
	if _, err := authz.ResolveAgentIdentity(ctx, substrate.AudienceGuildControl, "Bearer "+validTok); err == nil {
		t.Fatal("expected revoked actor_binding to be strictly rejected")
	}
}

// ============================================================================
// 8. HTTP Harnesses/Profiles CRUD + Headless Run API & SSE Streaming
// ============================================================================

func TestHTTPProfilesHarnessesCRUDAndHeadlessRunAPI(t *testing.T) {
	f := setupRuntimeTest(t)

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "Headless "}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "response!"}}})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    3,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Headless response!",
				},
			},
		})
	}

	mux := http.NewServeMux()
	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	var currentCaller atomic.Value
	currentCaller.Store(f.admin)

	injectUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, _ := currentCaller.Load().(*auth.User)
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	injectAdmin := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, _ := currentCaller.Load().(*auth.User)
			if u == nil || u.Role != "admin" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	h.RegisterRoutes(mux, injectUser, injectAdmin)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	doJSON := func(method, path string, body any) *http.Response {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// 1. Reject mutable image tag without @sha256:.
	resp := doJSON(http.MethodPost, "/api/v1/org/harnesses", map[string]any{
		"slug":      "bad-harness",
		"label":     "Bad",
		"image_ref": "registry.example.com/guild/harness:latest",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for mutable image tag, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// 2. Create digest-pinned Harness -> 201.
	resp = doJSON(http.MethodPost, "/api/v1/org/harnesses", map[string]any{
		"slug":      "prime-v2",
		"label":     "Prime v2",
		"image_ref": testHarnessImage,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating harness, got %d", resp.StatusCode)
	}
	var createdHarness runtime.HarnessRow
	_ = json.NewDecoder(resp.Body).Decode(&createdHarness)
	resp.Body.Close()

	// 3. Create Profile -> Update Profile (verify revision bumps from 1 -> 2!).
	resp = doJSON(http.MethodPost, "/api/v1/org/profiles", map[string]any{
		"slug":              "engineering-coder",
		"label":             "Engineering Coder",
		"harness_id":        createdHarness.ID,
		"model_route":       "claude-sonnet-4",
		"system_prompt":     "Code cleanly.",
		"allowed_roles":     []string{"eng", "ci-runner"},
		"available_in_work": true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating profile, got %d", resp.StatusCode)
	}
	var createdProf runtime.ProfileRow
	_ = json.NewDecoder(resp.Body).Decode(&createdProf)
	resp.Body.Close()
	if createdProf.Revision != 1 {
		t.Fatalf("expected revision=1, got %d", createdProf.Revision)
	}

	resp = doJSON(http.MethodPut, "/api/v1/org/profiles/"+createdProf.ID, map[string]any{
		"slug":              "engineering-coder",
		"label":             "Engineering Coder v2",
		"harness_id":        createdHarness.ID,
		"model_route":       "gpt-5",
		"system_prompt":     "Code very cleanly.",
		"allowed_roles":     []string{"eng", "ci-runner"},
		"available_in_work": true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 updating profile, got %d", resp.StatusCode)
	}
	var updatedProf runtime.ProfileRow
	_ = json.NewDecoder(resp.Body).Decode(&updatedProf)
	resp.Body.Close()
	if updatedProf.Revision != 2 || updatedProf.ModelRoute != "gpt-5" {
		t.Fatalf("expected revision=2 & model_route=gpt-5, got %+v", updatedProf)
	}

	// 4. Member Work UI profile picker (/api/v1/profiles) returns authorized profiles.
	currentCaller.Store(f.alice)
	resp = doJSON(http.MethodGet, "/api/v1/profiles", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/profiles: %d", resp.StatusCode)
	}
	var workProfs struct {
		Profiles []runtime.ProfileRow `json:"profiles"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&workProfs)
	resp.Body.Close()
	if len(workProfs.Profiles) < 2 {
		t.Fatalf("expected alice to see >= 2 work profiles, got %d", len(workProfs.Profiles))
	}

	// 5. Headless Run API as workload bot (non-streaming + GET /api/v1/runs/{id}).
	currentCaller.Store(f.bot)
	resp = doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"profile": "engineering-coder",
		"input":   map[string]any{"text": "Run CI check"},
		"stream":  false,
	})
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /api/v1/runs: %d body=%s", resp.StatusCode, string(b))
	}
	var runCreated struct {
		RunID    string `json:"run_id"`
		ThreadID string `json:"thread_id"`
		Status   string `json:"status"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&runCreated)
	resp.Body.Close()
	if runCreated.RunID == "" || runCreated.ThreadID == "" {
		t.Fatalf("unexpected runCreated: %+v", runCreated)
	}
	waitForTurnStatus(t, f.threadsStore, runCreated.RunID, runCreated.ThreadID, "completed")

	resp = doJSON(http.MethodGet, "/api/v1/runs/"+runCreated.RunID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/runs/%s: %d", runCreated.RunID, resp.StatusCode)
	}
	var runView runtime.HeadlessRunView
	_ = json.NewDecoder(resp.Body).Decode(&runView)
	resp.Body.Close()
	if runView.Status != "succeeded" || runView.FinalText != "Headless response!" {
		t.Fatalf("unexpected HeadlessRunView: %+v", runView)
	}

	// 6. Headless Run API inline SSE streaming (stream: true).
	resp = doJSON(http.MethodPost, "/api/v1/runs", map[string]any{
		"profile": "engineering-coder",
		"input":   map[string]any{"text": "Stream CI check"},
		"stream":  true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/runs (stream): %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected text/event-stream, got %q", resp.Header.Get("Content-Type"))
	}
	scanner := bufio.NewScanner(resp.Body)
	var sseLines []string
	for scanner.Scan() {
		sseLines = append(sseLines, scanner.Text())
	}
	resp.Body.Close()
	joined := strings.Join(sseLines, "\n")
	if !strings.Contains(joined, "event: text_delta") || !strings.Contains(joined, "event: completed") || !strings.Contains(joined, "Headless response!") {
		t.Fatalf("unexpected SSE output:\n%s", joined)
	}

	// 7. GET /api/v1/runs/{id}/events replay with Last-Event-ID!
	evReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/runs/"+runCreated.RunID+"/events", nil)
	evReq.Header.Set("Last-Event-ID", "1")
	evResp, err := http.DefaultClient.Do(evReq)
	if err != nil {
		t.Fatalf("GET /api/v1/runs/%s/events: %v", runCreated.RunID, err)
	}
	evBody, _ := io.ReadAll(evResp.Body)
	evResp.Body.Close()
	if evResp.StatusCode != http.StatusOK || !strings.Contains(string(evBody), "event: completed") {
		t.Fatalf("unexpected replay SSE (%d): %s", evResp.StatusCode, string(evBody))
	}
}

func TestApprovalJudgeAndTitleHelpers(t *testing.T) {
	judgeCalled := atomic.Bool{}
	f := setupRuntimeTest(t, runtime.WithApprovalJudge(func(_ context.Context, tool, args, _, _ string) (*runtime.JudgeVerdict, error) {
		judgeCalled.Store(true)
		return &runtime.JudgeVerdict{Approve: true, Reason: "safe read-only query"}, nil
	}))
	ctx := context.Background()

	gotDecision := make(chan *harnesspb.ApprovalDecision, 1)
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "judge-appr-1",
					CallId:        "call-judge-1",
					ToolName:      "docs_read",
					ArgumentsJson: `{"id":"123"}`,
				},
			},
		})
		cf, err := stream.Recv()
		if err != nil {
			return err
		}
		gotDecision <- cf.GetApprovalDecision()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "done"}},
		})
	}

	chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Read doc 123",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case dec := <-gotDecision:
		if !dec.GetApproved() || dec.GetReason() != "safe read-only query" {
			t.Fatalf("expected judge approval, got %+v", dec)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for judge approval decision")
	}
	if !judgeCalled.Load() {
		t.Fatal("expected approval judge to be called")
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	if got := runtime.CleanGeneratedTitle(`Title: "Refactor Runtime Package."`); got != "Refactor Runtime Package" {
		t.Fatalf("unexpected CleanGeneratedTitle: %q", got)
	}
}

func TestProvisionActorRollbackRevokesBindingAndClearsChatActor(t *testing.T) {
	t.Run("ThreadActor_EgressPolicyFailure", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		f.mockSub.FailNextEgressPolicy = errors.New("injected egress policy failure")

		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Hello before egress failure",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "failed")

		var totalRows, revokedRows int
		if err := f.pool.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(revoked_at)
			FROM actor_bindings
			WHERE chat_id = $1::uuid
		`, chat.ID).Scan(&totalRows, &revokedRows); err != nil {
			t.Fatalf("query actor_bindings: %v", err)
		}
		if totalRows != 1 || revokedRows != 1 {
			t.Fatalf("expected 1 actor_binding row immediately revoked after ProvisionActor rollback, got total=%d revoked=%d", totalRows, revokedRows)
		}

		activeBinding, err := f.store.GetActiveByChat(ctx, chat.ID)
		if err != nil {
			t.Fatalf("GetActiveByChat: %v", err)
		}
		if activeBinding != nil {
			t.Fatalf("expected no active actor_binding for chat, got %+v", activeBinding)
		}

		chatBinding, err := f.store.GetChatBinding(ctx, chat.ID)
		if err != nil {
			t.Fatalf("GetChatBinding: %v", err)
		}
		if chatBinding.ActiveActorUID != nil || chatBinding.ActiveActorName != nil {
			t.Fatalf("expected chats.active_actor_uid and active_actor_name to be cleared, got uid=%v name=%v", chatBinding.ActiveActorUID, chatBinding.ActiveActorName)
		}

		// Subsequent turn should cleanly provision a fresh Actor without hitting stale state.
		cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Retry after egress failure",
		})
		if err != nil {
			t.Fatalf("Submit retry: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")
		chatBinding2, err := f.store.GetChatBinding(ctx, chat.ID)
		if err != nil {
			t.Fatalf("GetChatBinding after retry: %v", err)
		}
		if chatBinding2.ActiveActorUID == nil || *chatBinding2.ActiveActorUID == "" {
			t.Fatalf("expected fresh active_actor_uid after retry, got %+v", chatBinding2)
		}
	})

	t.Run("ThreadActor_ResumeFailure", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}

		f.mockSub.FailNextResume = errors.New("injected resume failure")

		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Hello before resume failure",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "failed")

		var totalRows, revokedRows int
		if err := f.pool.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(revoked_at)
			FROM actor_bindings
			WHERE chat_id = $1::uuid
		`, chat.ID).Scan(&totalRows, &revokedRows); err != nil {
			t.Fatalf("query actor_bindings: %v", err)
		}
		if totalRows != 1 || revokedRows != 1 {
			t.Fatalf("expected 1 revoked actor_binding row, got total=%d revoked=%d", totalRows, revokedRows)
		}

		chatBinding, err := f.store.GetChatBinding(ctx, chat.ID)
		if err != nil {
			t.Fatalf("GetChatBinding: %v", err)
		}
		if chatBinding.ActiveActorUID != nil || chatBinding.ActiveActorName != nil {
			t.Fatalf("expected chats.active_actor_uid and active_actor_name to be cleared, got uid=%v name=%v", chatBinding.ActiveActorUID, chatBinding.ActiveActorName)
		}
	})

	t.Run("EphemeralActor_ResumeFailure", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		routineProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
			OrgID:           f.orgID,
			Slug:            "routine-worker",
			Label:           "Routine Worker",
			HarnessID:       f.harness.ID,
			ModelRoute:      "claude-sonnet-4",
			SystemPrompt:    "Run routine.",
			AvailableInWork: true,
		})
		if err != nil {
			t.Fatalf("UpsertProfile: %v", err)
		}

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		if err := f.store.SetChatProfile(ctx, chat.ID, f.profile.ID); err != nil {
			t.Fatalf("SetChatProfile: %v", err)
		}

		f.mockSub.FailNextResume = errors.New("injected ephemeral resume failure")

		cmd, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, chat.ID, routineProf.Slug, "Run ephemeral routine", nil, true, nil, nil)
		if err != nil {
			t.Fatalf("SubmitHeadlessRun: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "failed")

		var totalRows, revokedRows int
		if err := f.pool.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(revoked_at)
			FROM actor_bindings
			WHERE chat_id = $1::uuid
		`, chat.ID).Scan(&totalRows, &revokedRows); err != nil {
			t.Fatalf("query actor_bindings: %v", err)
		}
		if totalRows != 1 || revokedRows != 1 {
			t.Fatalf("expected 1 revoked ephemeral actor_binding row, got total=%d revoked=%d", totalRows, revokedRows)
		}

		chatBinding, err := f.store.GetChatBinding(ctx, chat.ID)
		if err != nil {
			t.Fatalf("GetChatBinding: %v", err)
		}
		if chatBinding.ProfileID == nil || *chatBinding.ProfileID != f.profile.ID {
			t.Fatalf("expected chat profile_id %q untouched, got %v", f.profile.ID, chatBinding.ProfileID)
		}
		if chatBinding.ActiveActorUID != nil {
			t.Fatalf("expected chats.active_actor_uid nil, got %v", chatBinding.ActiveActorUID)
		}
	})

	t.Run("SubagentActor_EgressPolicyFailure", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		var spawnResp atomic.Value
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			// Parent actor is already running; inject egress policy failure for the child subagent ProvisionActor.
			f.mockSub.FailNextEgressPolicy = errors.New("injected subagent egress policy failure")
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-sub-rollback",
						Role:      "Researcher",
						Prompt:    "Fail during provisioning",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			spawnResp.Store(cf.GetSubagentSpawned())
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "handled rejection"}},
			})
		}

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Spawn subagent that fails provisioning",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

		sp, _ := spawnResp.Load().(*harnesspb.SubagentSpawned)
		if sp == nil || sp.GetAccepted() {
			t.Fatalf("expected rejected SubagentSpawned, got %+v", sp)
		}

		subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
		if err != nil || len(subs) != 1 {
			t.Fatalf("expected 1 subagent_run, got %d err=%v", len(subs), err)
		}
		sub := subs[0]
		if sub.Status != "failed" {
			t.Fatalf("expected subagent status failed, got %q", sub.Status)
		}

		var totalRows, revokedRows int
		if err := f.pool.QueryRow(ctx, `
			SELECT COUNT(*), COUNT(revoked_at)
			FROM actor_bindings
			WHERE subagent_run_id = $1::uuid
		`, sub.ID).Scan(&totalRows, &revokedRows); err != nil {
			t.Fatalf("query subagent actor_bindings: %v", err)
		}
		if totalRows != 1 || revokedRows != 1 {
			t.Fatalf("expected 1 revoked subagent actor_binding row, got total=%d revoked=%d", totalRows, revokedRows)
		}

		if sub.ChildChatID != nil && *sub.ChildChatID != "" {
			childBinding, err := f.store.GetChatBinding(ctx, *sub.ChildChatID)
			if err != nil {
				t.Fatalf("GetChatBinding(child): %v", err)
			}
			if childBinding.ActiveActorUID != nil || childBinding.ActiveActorName != nil {
				t.Fatalf("expected child chat active_actor_uid/name cleared, got uid=%v name=%v", childBinding.ActiveActorUID, childBinding.ActiveActorName)
			}
		}
	})
}

func TestConfigureSessionIncludesMachineReadAndWriteMCPAndClearsStaleKagentOccupancy(t *testing.T) {
	const (
		machineReadURL  = "http://guild-server.guild.svc:8080/api/v1/internal/machine-tools"
		machineWriteURL = "http://guild-server.guild.svc:8080/api/v1/internal/machine-tools-write"
	)

	t.Run("IncludesMachineAndMachineWriteMCP", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		// Build a Runtime with MachineToolsMCPURL + MachineWriteToolsMCPURL configured.
		rtWithMachine := runtime.NewRuntime(
			runtime.RuntimeConfig{
				Atespace:                   "guild",
				GatewayBaseURL:             "http://guild-gateway.guild.svc/v1",
				GatewayMCPURL:              "http://guild-gateway.guild.svc/mcp",
				SelfBaseURL:                "http://guild-server.guild.svc:8080",
				MachineToolsMCPURL:         machineReadURL,
				MachineWriteToolsMCPURL:    machineWriteURL,
				CancelGracePeriod:          2 * time.Second,
				StreamReconnectMaxAttempts: 3,
				StreamReconnectBaseBackoff: 20 * time.Millisecond,
			},
			f.store,
			f.threadsStore,
			f.objects,
			f.mockSub,
			runtime.WithStreamSink(f.sink),
			runtime.WithSubagentSink(f.sink),
		)
		defer func() { _ = rtWithMachine.Close() }()

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		cmd, err := rtWithMachine.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "check project files",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

		f.harnessSrv.mu.Lock()
		configs := append([]*harnesspb.ConfigureSessionRequest(nil), f.harnessSrv.configs...)
		f.harnessSrv.mu.Unlock()
		if len(configs) == 0 {
			t.Fatalf("expected ConfigureSession to be called")
		}
		mcpByName := make(map[string]*harnesspb.McpServerConfig)
		for _, srv := range configs[0].GetMcpServers() {
			mcpByName[srv.GetName()] = srv
		}
		readCfg, hasRead := mcpByName["guild-machine"]
		writeCfg, hasWrite := mcpByName["guild-machine-write"]
		if !hasRead || readCfg.GetUrl() != machineReadURL || readCfg.GetHeaders()["Authorization"] != "actor" {
			t.Fatalf("expected guild-machine MCP server %q with actor auth, got %+v", machineReadURL, readCfg)
		}
		if !hasWrite || writeCfg.GetUrl() != machineWriteURL || writeCfg.GetHeaders()["Authorization"] != "actor" {
			t.Fatalf("expected guild-machine-write MCP server %q with actor auth, got %+v", machineWriteURL, writeCfg)
		}

		// When IncludeMachineTools = false on the Profile, neither machine MCP server is included.
		falseVal := false
		noMachineProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
			OrgID:           f.orgID,
			Slug:            "no-machine",
			Label:           "No Machine",
			HarnessID:       f.harness.ID,
			ModelRoute:      "claude-sonnet-4",
			SystemPrompt:    "No machine access.",
			AvailableInWork: true,
			MCPPolicy: runtime.MCPPolicy{
				Mode:                "all_allowed",
				IncludeMachineTools: &falseVal,
			},
		})
		if err != nil {
			t.Fatalf("UpsertProfile(no-machine): %v", err)
		}
		noMachChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat(noMach): %v", err)
		}
		if err := f.store.SetChatProfile(ctx, noMachChat.ID, noMachineProf.ID); err != nil {
			t.Fatalf("SetChatProfile: %v", err)
		}
		f.harnessSrv.mu.Lock()
		prevCount := len(f.harnessSrv.configs)
		f.harnessSrv.mu.Unlock()

		cmd2, err := rtWithMachine.Submit(ctx, f.orgID, f.alice.ID, noMachChat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "hello without machine tools",
		})
		if err != nil {
			t.Fatalf("Submit(noMach): %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd2.ID, noMachChat.ID, "completed")

		f.harnessSrv.mu.Lock()
		latest := f.harnessSrv.configs[prevCount:]
		f.harnessSrv.mu.Unlock()
		if len(latest) == 0 {
			t.Fatalf("expected ConfigureSession for no-machine chat")
		}
		for _, srv := range latest[0].GetMcpServers() {
			if srv.GetName() == "guild-machine" || srv.GetName() == "guild-machine-write" {
				t.Fatalf("did not expect %s when IncludeMachineTools=false", srv.GetName())
			}
		}
	})

	t.Run("UpdateChatContextOccupancyClearsStaleKagentSessionID", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		if _, err := f.pool.Exec(ctx,
			`UPDATE chats SET kagent_agent = 'kagent/guild-assistant', kagent_session_id = 'legacy-sess-99' WHERE id = $1`,
			chat.ID,
		); err != nil {
			t.Fatalf("seed legacy kagent session: %v", err)
		}

		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "report occupancy",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

		binding, err := f.store.GetChatBinding(ctx, chat.ID)
		if err != nil || binding.ActiveActorUID == nil {
			t.Fatalf("expected active_actor_uid after turn, got %+v err=%v", binding, err)
		}
		if err := f.store.UpdateChatContextOccupancy(ctx, chat.ID, *binding.ActiveActorUID, 2048, 128000, "claude-sonnet-4"); err != nil {
			t.Fatalf("UpdateChatContextOccupancy: %v", err)
		}

		var kagentSess *string
		if err := f.pool.QueryRow(ctx, `SELECT kagent_session_id FROM chats WHERE id = $1`, chat.ID).Scan(&kagentSess); err != nil {
			t.Fatalf("query kagent_session_id: %v", err)
		}
		if kagentSess != nil {
			t.Fatalf("expected legacy kagent_session_id to be cleared to NULL, got %q", *kagentSess)
		}

		occ, err := f.threadsStore.GetContextOccupancy(ctx, f.orgID, chat.ID)
		if err != nil || occ.Tokens == nil || *occ.Tokens != 2048 {
			t.Fatalf("expected GetContextOccupancy to return 2048 tokens, got %+v err=%v", occ, err)
		}
	})
}

func TestSettleTurnExportsOTLPSpan(t *testing.T) {
	received := make(chan string, 4)
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(otlpSrv.Close)

	emitter := telemetry.NewEmitter(otlpSrv.URL, false, false, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		emitter.Drain(ctx)
	})

	f := setupRuntimeTest(t, runtime.WithTelemetryEmitter(emitter))
	ctx := context.Background()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "emit span please",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	select {
	case payload := <-received:
		if !strings.Contains(payload, `"invoke_agent"`) {
			t.Fatalf("expected invoke_agent span in OTLP payload, got: %s", payload)
		}
		if !strings.Contains(payload, chat.ID) {
			t.Fatalf("expected thread id %s in OTLP payload, got: %s", chat.ID, payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OTLP span export after turn settlement")
	}
}

// ============================================================================
// 8. Regression Tests: Deny-All Allowlists, Subagent Control Authz, Single Turn
// ============================================================================

func TestSubagentDisjointAllowlistPersistsDenyAllSentinel(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Create a parent profile restricted to ["docs_read"] with MaxDepth=2 so we can test
	// both disjoint child allowlist AND grandchild inheritance of the deny-all sentinel.
	restrictedProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:        f.orgID,
		Slug:         "restricted-parent",
		Label:        "Restricted Parent",
		HarnessID:    f.harness.ID,
		ModelRoute:   "claude-sonnet-4",
		SystemPrompt: "Restricted assistant.",
		MCPPolicy: runtime.MCPPolicy{
			Mode:          "allowlist",
			ToolAllowlist: []string{"docs_read"},
		},
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:               true,
			MaxDepth:              2,
			MaxConcurrent:         4,
			MaxTotalPerTurn:       8,
			AllowedProfiles:       []string{"restricted-parent"},
			DefaultTimeoutSeconds: 30,
			MaxTimeoutSeconds:     60,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	var childRunID, grandchildRunID atomic.Value
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if strings.Contains(target, "/sub-") {
			if st.GetUserText() == "Child disjoint task" {
				// Spawn a grandchild with NO requested allowlist restriction; it MUST still
				// inherit the parent child's deny-all sentinel and never widen to unrestricted.
				if err := stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId: "req-grandchild-deny",
							Role:      "Grandchild",
							Prompt:    "Grandchild task",
							Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
						},
					},
				}); err != nil {
					return err
				}
				cf1, err := stream.Recv()
				if err != nil {
					return err
				}
				if sp := cf1.GetSubagentSpawned(); sp == nil || !sp.GetAccepted() {
					return fmt.Errorf("grandchild spawn rejected: %+v", sp)
				} else {
					grandchildRunID.Store(sp.GetSubagentRunId())
				}
				if _, err := stream.Recv(); err != nil { // terminal SubagentUpdate
					return err
				}
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "child done"}},
				})
			}
			// Grandchild turn completes immediately.
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "grandchild done"}},
			})
		}

		// Parent turn spawns child with a disjoint allowlist ["mail_send"] vs parent ["docs_read"].
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId:     "req-disjoint-1",
					Role:          "Disjoint Child",
					Prompt:        "Child disjoint task",
					Mode:          harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					ToolAllowlist: []string{"mail_send"},
				},
			},
		}); err != nil {
			return err
		}
		cf1, err := stream.Recv()
		if err != nil {
			return err
		}
		if sp := cf1.GetSubagentSpawned(); sp == nil || !sp.GetAccepted() {
			return fmt.Errorf("child spawn rejected: %+v", sp)
		} else {
			childRunID.Store(sp.GetSubagentRunId())
		}
		if _, err := stream.Recv(); err != nil { // terminal SubagentUpdate
			return err
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "parent done"}},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, restrictedProf.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Spawn disjoint child",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	checkDenyAll := func(label, subID string) {
		t.Helper()
		if subID == "" {
			t.Fatalf("%s: expected non-empty subagent_run_id", label)
		}
		sub, err := f.store.GetSubagentRun(ctx, subID)
		if err != nil {
			t.Fatalf("%s: GetSubagentRun: %v", label, err)
		}
		if len(sub.ToolAllowlist) != 1 || sub.ToolAllowlist[0] != runtime.DenyAllToolAllowlistSentinel {
			t.Fatalf("%s: expected subagent_runs.tool_allowlist=[%q], got %v", label, runtime.DenyAllToolAllowlistSentinel, sub.ToolAllowlist)
		}
		if sub.ActorUID == nil || *sub.ActorUID == "" {
			t.Fatalf("%s: expected actor_uid on subagent_run", label)
		}
		var bindTools []string
		if err := f.pool.QueryRow(ctx, `SELECT tool_allowlist FROM actor_bindings WHERE actor_uid = $1`, *sub.ActorUID).Scan(&bindTools); err != nil {
			t.Fatalf("%s: query actor_bindings.tool_allowlist: %v", label, err)
		}
		if len(bindTools) != 1 || bindTools[0] != runtime.DenyAllToolAllowlistSentinel {
			t.Fatalf("%s: expected actor_bindings.tool_allowlist=[%q], got %v", label, runtime.DenyAllToolAllowlistSentinel, bindTools)
		}
		// Verify ConfigureSessionRequest sent to this child actor also carried the deny-all sentinel on all MCP servers.
		f.harnessSrv.mu.Lock()
		configs := append([]*harnesspb.ConfigureSessionRequest(nil), f.harnessSrv.configs...)
		f.harnessSrv.mu.Unlock()
		var matched *harnesspb.ConfigureSessionRequest
		for _, cfg := range configs {
			if cfg.GetSessionId() == *sub.ActorUID {
				matched = cfg
				break
			}
		}
		if matched == nil {
			t.Fatalf("%s: expected ConfigureSessionRequest for actor %s", label, *sub.ActorUID)
		}
		for _, srv := range matched.GetMcpServers() {
			if len(srv.GetAllowedTools()) != 1 || srv.GetAllowedTools()[0] != runtime.DenyAllToolAllowlistSentinel {
				t.Fatalf("%s: expected MCP server %q AllowedTools=[%q], got %v", label, srv.GetName(), runtime.DenyAllToolAllowlistSentinel, srv.GetAllowedTools())
			}
		}
	}

	cID, _ := childRunID.Load().(string)
	gcID, _ := grandchildRunID.Load().(string)
	checkDenyAll("disjoint-child", cID)
	checkDenyAll("grandchild-inherited", gcID)
}

func TestHarnessSubagentControlAuthorization(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Create a second member (Bob) in the same org to verify cross-member AND cross-thread rejection.
	bobID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, oidc_roles)
		VALUES ($1, $2, 'bob@example.com', '', 'member', 'oidc', ARRAY['eng'])
	`, bobID, f.orgID); err != nil {
		t.Fatalf("insert bob: %v", err)
	}

	chatBob, err := f.threadsStore.CreateChat(ctx, f.orgID, bobID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(bob): %v", err)
	}
	chatAlice1, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(alice1): %v", err)
	}
	chatAlice2, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(alice2): %v", err)
	}

	// Seed a DB-backed (non-active-in-memory) spawning subagent on Bob's thread with an active actor_binding.
	dbSubID := crypto.UUIDv7()
	dbActorUID := crypto.UUIDv7()
	if _, _, err := f.store.CreateSubagentRun(ctx, runtime.SubagentRunRow{
		ID:           dbSubID,
		OrgID:        f.orgID,
		ParentChatID: chatBob.ID,
		ProfileID:    &f.profile.ID,
		Role:         "Bob DB Child",
		Prompt:       "Spawning in DB",
		Mode:         "async",
		Depth:        1,
		Status:       "spawning",
		ModelRoute:   f.profile.ModelRoute,
	}); err != nil {
		t.Fatalf("CreateSubagentRun(bob db): %v", err)
	}
	dbChildChatID, err := f.store.CreateChildChat(ctx, f.orgID, bobID, chatBob.ID, dbSubID, f.profile.ID, "Bob DB Child")
	if err != nil {
		t.Fatalf("CreateChildChat(bob db): %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE subagent_runs SET child_chat_id = $2::uuid WHERE id = $1::uuid`, dbSubID, dbChildChatID); err != nil {
		t.Fatalf("link db subagent child_chat_id: %v", err)
	}
	if _, err := f.store.CreateActorBinding(ctx, runtime.ActorBindingRow{
		ActorUID:      dbActorUID,
		Atespace:      "guild",
		ActorName:     "sub-bob-db",
		OrgID:         f.orgID,
		UserID:        &bobID,
		PrincipalKind: "human",
		Email:         "bob@example.com",
		Role:          "member",
		ChatID:        &dbChildChatID,
		SubagentRunID: &dbSubID,
		ProfileID:     &f.profile.ID,
	}); err != nil {
		t.Fatalf("CreateActorBinding(bob db): %v", err)
	}

	// Coordination channels across turns/subagents.
	bobSubIDCh := make(chan string, 1)
	bobSubStarted := make(chan struct{}, 1)
	bobSubSteered := atomic.Bool{}
	bobSubCancelled := atomic.Bool{}
	releaseBobSub := make(chan struct{})

	alice1SubIDCh := make(chan string, 1)
	alice1SubStarted := make(chan struct{}, 1)
	alice1SubSteered := make(chan string, 2)
	alice1SubCancelled := make(chan string, 1)
	alice1SiblingSteered := atomic.Bool{}
	alice1SiblingCancelled := atomic.Bool{}
	alice1GrandchildStarted := make(chan struct{})
	alice1GrandchildSteered := make(chan string, 1)
	alice1GrandchildCancelled := make(chan string, 1)
	alice1Sub2IDCh := make(chan string, 1)
	alice1Sub2Started := make(chan struct{}, 1)
	releaseAlice1Sub2 := make(chan struct{})
	attackerCanFinish := make(chan struct{})

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		prompt := st.GetUserText()

		switch prompt {
		case "Bob parent":
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-bob-child",
						Role:      "Bob Worker",
						Prompt:    "Bob active child",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
					},
				},
			})
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			bobSubIDCh <- cf.GetSubagentSpawned().GetSubagentRunId()
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Bob spawned"}},
			})

		case "Bob active child":
			close(bobSubStarted)
			errCh := make(chan error, 1)
			go func() {
				for {
					cf, err := stream.Recv()
					if err != nil {
						errCh <- err
						return
					}
					if cf.GetSteerTurn() != nil {
						bobSubSteered.Store(true)
					}
					if cf.GetCancelTurn() != nil {
						bobSubCancelled.Store(true)
						errCh <- nil
						return
					}
				}
			}()
			select {
			case <-releaseBobSub:
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Bob child survived"}},
				})
			case <-errCh:
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED}},
				})
			}

		case "Alice thread 1 parent":
			// Spawn two children: Sub1 (which spawns a grandchild and tests subagent-loop authz)
			// and Sub2 (sibling of Sub1).
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-alice1-sub2",
						Role:      "Alice Sibling",
						Prompt:    "Alice1 sibling child",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
					},
				},
			})
			cfSib, err := stream.Recv()
			if err != nil {
				return err
			}
			sub2ID := cfSib.GetSubagentSpawned().GetSubagentRunId()
			alice1Sub2IDCh <- sub2ID
			<-alice1Sub2Started

			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-alice1-sub1",
						Role:      "Alice Main Child",
						Prompt:    "Alice1 main child:" + sub2ID,
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
					},
				},
			})
			cf1, err := stream.Recv()
			if err != nil {
				return err
			}
			sub1ID := cf1.GetSubagentSpawned().GetSubagentRunId()
			alice1SubIDCh <- sub1ID
			<-alice1SubStarted

			// Wait until Alice Thread 2 attacker has attempted cross-thread/cross-member attacks.
			<-attackerCanFinish

			// Authorized controls from parent Thread 1 on its own child Sub1 MUST succeed!
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    3,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SteerSubagentRequest{
					SteerSubagentRequest: &harnesspb.SteerSubagentRequest{
						SubagentRunId: sub1ID,
						SteerId:       "ok-steer-1",
						Text:          "legit parent steer",
					},
				},
			})
			select {
			case <-alice1SubSteered:
			case <-time.After(3 * time.Second):
				return errors.New("timed out waiting for authorized steer on own child")
			}

			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    4,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_CancelSubagentRequest{
					CancelSubagentRequest: &harnesspb.CancelSubagentRequest{
						SubagentRunId: sub1ID,
						Reason:        "legit parent cancel",
					},
				},
			})
			select {
			case <-alice1SubCancelled:
			case <-time.After(3 * time.Second):
				return errors.New("timed out waiting for authorized cancel on own child")
			}

			return stream.Send(&harnesspb.ServerFrame{
				Seq:    5,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Alice1 done"}},
			})

		case "Alice1 sibling child":
			close(alice1Sub2Started)
			errCh := make(chan error, 1)
			go func() {
				for {
					cf, err := stream.Recv()
					if err != nil {
						errCh <- err
						return
					}
					if cf.GetSteerTurn() != nil {
						alice1SiblingSteered.Store(true)
					}
					if cf.GetCancelTurn() != nil {
						alice1SiblingCancelled.Store(true)
						errCh <- nil
						return
					}
				}
			}()
			select {
			case <-releaseAlice1Sub2:
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Sibling survived"}},
				})
			case <-errCh:
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED}},
				})
			}

		case "Alice1 grandchild":
			close(alice1GrandchildStarted)
			for {
				cf, err := stream.Recv()
				if err != nil {
					return err
				}
				if steer := cf.GetSteerTurn(); steer != nil {
					alice1GrandchildSteered <- steer.GetText()
				}
				if cancel := cf.GetCancelTurn(); cancel != nil {
					alice1GrandchildCancelled <- cancel.GetReason()
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: st.GetTurnId(),
						Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED}},
					})
				}
			}

		default:
			if strings.HasPrefix(prompt, "Alice1 main child:") {
				siblingID := strings.TrimPrefix(prompt, "Alice1 main child:")
				// Spawn a grandchild and test subagent receive loop authorization:
				// 1. Sub1 tries to steer/cancel its SIBLING Sub2 -> MUST BE REJECTED!
				// 2. Sub1 steers and cancels its own GRANDCHILD -> MUST SUCCEED!
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId: "req-alice1-gc",
							Role:      "Alice Grandchild",
							Prompt:    "Alice1 grandchild",
							Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
						},
					},
				})
				cfGC, err := stream.Recv()
				if err != nil {
					return err
				}
				gcID := cfGC.GetSubagentSpawned().GetSubagentRunId()

				// Unauthorized sibling steer & cancel from subagent receive loop.
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SteerSubagentRequest{
						SteerSubagentRequest: &harnesspb.SteerSubagentRequest{SubagentRunId: siblingID, Text: "unauthorized sibling steer"},
					},
				})
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    3,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_CancelSubagentRequest{
						CancelSubagentRequest: &harnesspb.CancelSubagentRequest{SubagentRunId: siblingID, Reason: "unauthorized sibling cancel"},
					},
				})

				// Authorized grandchild steer & cancel from subagent receive loop.
				// Wait deterministically for grandchild RunTurn to be active before steering/cancelling.
				<-alice1GrandchildStarted
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    4,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SteerSubagentRequest{
						SteerSubagentRequest: &harnesspb.SteerSubagentRequest{SubagentRunId: gcID, Text: "legit grandchild steer"},
					},
				})
				select {
				case txt := <-alice1GrandchildSteered:
					if txt != "legit grandchild steer" {
						return fmt.Errorf("unexpected grandchild steer: %q", txt)
					}
				case <-time.After(3 * time.Second):
					return errors.New("timed out waiting for grandchild steer")
				}
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    5,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_CancelSubagentRequest{
						CancelSubagentRequest: &harnesspb.CancelSubagentRequest{SubagentRunId: gcID, Reason: "legit grandchild cancel"},
					},
				})
				select {
				case <-alice1GrandchildCancelled:
				case <-time.After(3 * time.Second):
					return errors.New("timed out waiting for grandchild cancel")
				}

				close(alice1SubStarted)
				for {
					cf, err := stream.Recv()
					if err != nil {
						return err
					}
					if steer := cf.GetSteerTurn(); steer != nil {
						alice1SubSteered <- steer.GetText()
					}
					if cancel := cf.GetCancelTurn(); cancel != nil {
						alice1SubCancelled <- cancel.GetReason()
						return stream.Send(&harnesspb.ServerFrame{
							Seq:    6,
							TurnId: st.GetTurnId(),
							Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED}},
						})
					}
				}
			}

			if strings.HasPrefix(prompt, "Attacker:") {
				// Payload format: "Attacker:<bobActiveID>|<bobDBID>|<alice1SubID>"
				parts := strings.Split(strings.TrimPrefix(prompt, "Attacker:"), "|")
				bobActiveID, bobDBID, alice1SubID := parts[0], parts[1], parts[2]
				// Attempt unauthorized steer & cancel on Bob's active subagent, Bob's DB-backed
				// subagent, and Alice's OTHER thread's active subagent!
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SteerSubagentRequest{
						SteerSubagentRequest: &harnesspb.SteerSubagentRequest{SubagentRunId: bobActiveID, Text: "hijack bob"},
					},
				})
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_CancelSubagentRequest{
						CancelSubagentRequest: &harnesspb.CancelSubagentRequest{SubagentRunId: bobActiveID, Reason: "kill bob"},
					},
				})
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    3,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_CancelSubagentRequest{
						CancelSubagentRequest: &harnesspb.CancelSubagentRequest{SubagentRunId: bobDBID, Reason: "kill bob db"},
					},
				})
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    4,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SteerSubagentRequest{
						SteerSubagentRequest: &harnesspb.SteerSubagentRequest{SubagentRunId: alice1SubID, Text: "hijack other thread"},
					},
				})
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    5,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_CancelSubagentRequest{
						CancelSubagentRequest: &harnesspb.CancelSubagentRequest{SubagentRunId: alice1SubID, Reason: "kill other thread"},
					},
				})
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    6,
					TurnId: st.GetTurnId(),
					Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "attacker done"}},
				})
			}

			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "ok"}},
			})
		}
	}

	// 1. Start Bob's thread and wait for Bob's active child subagent to be running.
	bobCmd, err := f.rt.Submit(ctx, f.orgID, bobID, chatBob.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Bob parent",
	})
	if err != nil {
		t.Fatalf("Submit(bob): %v", err)
	}
	bobActiveSubID := <-bobSubIDCh
	<-bobSubStarted
	waitForTurnStatus(t, f.threadsStore, bobCmd.ID, chatBob.ID, "completed")

	// 2. Start Alice Thread 1 (spawns Sub1 + Sibling Sub2 + Grandchild).
	alice1Cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatAlice1.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Alice thread 1 parent",
	})
	if err != nil {
		t.Fatalf("Submit(alice1): %v", err)
	}
	alice1Sub2ID := <-alice1Sub2IDCh
	alice1SubID := <-alice1SubIDCh
	<-alice1SubStarted

	// 3. Run Alice Thread 2 attacker turn trying to steer/cancel Bob's active subagent,
	//    Bob's DB-backed subagent, and Alice Thread 1's active subagent.
	attackerCmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatAlice2.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   fmt.Sprintf("Attacker:%s|%s|%s", bobActiveSubID, dbSubID, alice1SubID),
	})
	if err != nil {
		t.Fatalf("Submit(attacker): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, attackerCmd.ID, chatAlice2.ID, "completed")

	// 4. Verify NONE of the unauthorized targets were steered, cancelled, or modified!
	if bobSubSteered.Load() || bobSubCancelled.Load() {
		t.Fatalf("Bob's active subagent must NOT be steered/cancelled by Alice (steered=%v cancelled=%v)", bobSubSteered.Load(), bobSubCancelled.Load())
	}
	if alice1SiblingSteered.Load() || alice1SiblingCancelled.Load() {
		t.Fatalf("Alice's sibling subagent must NOT be steered/cancelled by sibling (steered=%v cancelled=%v)", alice1SiblingSteered.Load(), alice1SiblingCancelled.Load())
	}
	dbSubRow, err := f.store.GetSubagentRun(ctx, dbSubID)
	if err != nil || dbSubRow.Status != "spawning" {
		t.Fatalf("Bob's DB-backed subagent must remain status=spawning, got %+v err=%v", dbSubRow, err)
	}
	activeDBBinding, err := f.store.GetActiveByUID(ctx, dbActorUID)
	if err != nil || activeDBBinding == nil {
		t.Fatalf("Bob's DB-backed subagent actor_binding must remain active, got %+v err=%v", activeDBBinding, err)
	}
	select {
	case txt := <-alice1SubSteered:
		t.Fatalf("Alice Thread 1 child must NOT receive cross-thread steer from Thread 2, got %q", txt)
	default:
	}

	// 5. Now let Alice Thread 1 execute its OWN authorized steer & cancel on Sub1!
	close(attackerCanFinish)
	waitForTurnStatus(t, f.threadsStore, alice1Cmd.ID, chatAlice1.ID, "completed")

	sub1Row, err := f.store.GetSubagentRun(ctx, alice1SubID)
	if err != nil || sub1Row.Status != "cancelled" {
		t.Fatalf("expected Alice's own cancelled subagent status=cancelled, got %+v err=%v", sub1Row, err)
	}

	// 6. Cleanly release surviving subagents (Bob's child & Alice's sibling) and wait for completion.
	close(releaseBobSub)
	close(releaseAlice1Sub2)

	// Wait until Bob's child and Alice's sibling finish and their idle-parent wakeup turns settle cleanly.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r1, _ := f.store.GetSubagentRun(ctx, bobActiveSubID)
		r2, _ := f.store.GetSubagentRun(ctx, alice1Sub2ID)
		if r1 != nil && r1.Status == "completed" && r2 != nil && r2.Status == "completed" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	waitForTurnStatus(t, f.threadsStore, runtime.RuntimeEventID("subagent-wakeup:"+bobActiveSubID), chatBob.ID, "completed")
	waitForTurnStatus(t, f.threadsStore, runtime.RuntimeEventID("subagent-wakeup:"+alice1Sub2ID), chatAlice1.ID, "completed")
}

func TestMultiStepTurnPersistsSingleTurnNumberForCollapsing(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var turnCount atomic.Int32
	var childChatIDVal atomic.Value

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if strings.Contains(target, "/sub-") {
			// Multi-step child subagent turn.
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "sp1", Delta: "Child step 1..."}}})
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "child-s1"}}})
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 3, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallStarted{ToolCallStarted: &harnesspb.ToolCallStarted{CallId: "child-c1", ToolName: "docs_read", ArgumentsJson: `{"id":"1"}`}}})
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 4, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallCompleted{ToolCallCompleted: &harnesspb.ToolCallCompleted{CallId: "child-c1", ResultSummary: "doc body"}}})
			_ = stream.Send(&harnesspb.ServerFrame{Seq: 5, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "sp2", Delta: "Child final answer."}}})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    6,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Child final answer."}},
			})
		}

		n := turnCount.Add(1)
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: fmt.Sprintf("Turn %d step 1...", n)}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "s1"}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 3, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallStarted{ToolCallStarted: &harnesspb.ToolCallStarted{CallId: fmt.Sprintf("call-%d-1", n), ToolName: "docs_read", ArgumentsJson: `{"id":"123"}`}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 4, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallCompleted{ToolCallCompleted: &harnesspb.ToolCallCompleted{CallId: fmt.Sprintf("call-%d-1", n), ResultSummary: "ok-1"}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 5, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p2", Delta: fmt.Sprintf("Turn %d step 2...", n)}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 6, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "s2"}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 7, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallStarted{ToolCallStarted: &harnesspb.ToolCallStarted{CallId: fmt.Sprintf("call-%d-2", n), ToolName: "docs_search", ArgumentsJson: `{"q":"abc"}`}}})
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 8, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_ToolCallCompleted{ToolCallCompleted: &harnesspb.ToolCallCompleted{CallId: fmt.Sprintf("call-%d-2", n), ResultSummary: "ok-2"}}})
		if n == 1 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    9,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-multi-step-sub",
						Role:      "Multi-Step Child",
						Prompt:    "Do multi-step work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			})
			cf1, err := stream.Recv()
			if err != nil {
				return err
			}
			childChatIDVal.Store(cf1.GetSubagentSpawned().GetChildChatId())
			if _, err := stream.Recv(); err != nil { // terminal SubagentUpdate
				return err
			}
		}
		_ = stream.Send(&harnesspb.ServerFrame{Seq: 10, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p3", Delta: fmt.Sprintf("Turn %d final answer.", n)}}})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    11,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: fmt.Sprintf("Turn %d final answer.", n)}},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	type persistedEv struct {
		evType string
		turn   int
		step   int
	}
	loadEvents := func(chatID string) []persistedEv {
		t.Helper()
		rows, err := f.pool.Query(ctx, `
			SELECT type,
			       COALESCE((payload->>'turn')::int, -1),
			       COALESCE((payload->>'step')::int, -1)
			FROM thread_events
			WHERE chat_id = $1::uuid
			  AND type IN ('assistant_message', 'tool_result')
			ORDER BY seq ASC
		`, chatID)
		if err != nil {
			t.Fatalf("query thread_events: %v", err)
		}
		defer rows.Close()
		var out []persistedEv
		for rows.Next() {
			var e persistedEv
			if err := rows.Scan(&e.evType, &e.turn, &e.step); err != nil {
				t.Fatalf("scan thread_event: %v", err)
			}
			out = append(out, e)
		}
		return out
	}

	// Turn 1: all 7 persisted events (step1, tool1 call, tool1 result, step2, tool2 call, tool2 result, final)
	// MUST share turn == 1 with cleanly incrementing steps [1, 1, 1, 2, 2, 2, 3].
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "First multi-step turn",
	})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	evs1 := loadEvents(chat.ID)
	wantSteps := []int{1, 1, 1, 2, 2, 2, 3}
	if len(evs1) != len(wantSteps) {
		t.Fatalf("turn 1: expected %d assistant/tool events, got %d: %+v", len(wantSteps), len(evs1), evs1)
	}
	for i, ev := range evs1 {
		if ev.turn != 1 {
			t.Fatalf("turn 1 event[%d] (%s): expected turn=1, got turn=%d (all=%+v)", i, ev.evType, ev.turn, evs1)
		}
		if ev.step != wantSteps[i] {
			t.Fatalf("turn 1 event[%d] (%s): expected step=%d, got step=%d (all=%+v)", i, ev.evType, wantSteps[i], ev.step, evs1)
		}
	}

	// Child subagent chat: all 4 events (step1, tool call, tool result, final) MUST share turn == 1
	// with steps [1, 1, 1, 2].
	childChatID, _ := childChatIDVal.Load().(string)
	if childChatID == "" {
		t.Fatal("expected childChatID to be captured")
	}
	childEvs := loadEvents(childChatID)
	wantChildSteps := []int{1, 1, 1, 2}
	if len(childEvs) != len(wantChildSteps) {
		t.Fatalf("child turn: expected %d assistant/tool events, got %d: %+v", len(wantChildSteps), len(childEvs), childEvs)
	}
	for i, ev := range childEvs {
		if ev.turn != 1 {
			t.Fatalf("child event[%d] (%s): expected turn=1, got turn=%d (all=%+v)", i, ev.evType, ev.turn, childEvs)
		}
		if ev.step != wantChildSteps[i] {
			t.Fatalf("child event[%d] (%s): expected step=%d, got step=%d (all=%+v)", i, ev.evType, wantChildSteps[i], ev.step, childEvs)
		}
	}

	// Turn 2 on the same chat: all 7 new events MUST share turn == 2 with steps [1, 1, 1, 2, 2, 2, 3].
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Second multi-step turn",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	allEvs := loadEvents(chat.ID)
	if len(allEvs) != 2*len(wantSteps) {
		t.Fatalf("expected %d total events across 2 turns, got %d: %+v", 2*len(wantSteps), len(allEvs), allEvs)
	}
	for i, ev := range allEvs[len(wantSteps):] {
		if ev.turn != 2 {
			t.Fatalf("turn 2 event[%d] (%s): expected turn=2, got turn=%d (all=%+v)", i, ev.evType, ev.turn, allEvs)
		}
		if ev.step != wantSteps[i] {
			t.Fatalf("turn 2 event[%d] (%s): expected step=%d, got step=%d (all=%+v)", i, ev.evType, wantSteps[i], ev.step, allEvs)
		}
	}
}

// ============================================================================
// Codex Round 2 Regression Tests
// ============================================================================

func TestHeadlessRunAuthorizesDefaultProfileRoles(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Authorized headless run",
				},
			},
		})
	}

	// Restrict the org's default thread profile to allowed_roles: ["engineering"].
	defProf, err := f.store.GetDefaultThreadProfile(ctx, f.orgID)
	if err != nil {
		t.Fatalf("GetDefaultThreadProfile: %v", err)
	}
	defProf.AllowedRoles = []string{"engineering"}
	if _, err := f.store.UpsertProfile(ctx, *defProf); err != nil {
		t.Fatalf("UpsertProfile default with allowed_roles: %v", err)
	}

	unauthMemberID := crypto.UUIDv7()
	engMemberID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, oidc_roles)
		VALUES
		  ($1, $3, 'bob@example.com', '', 'member', 'oidc', ARRAY['sales']),
		  ($2, $3, 'carol@example.com', '', 'member', 'oidc', ARRAY['engineering'])
	`, unauthMemberID, engMemberID, f.orgID); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	unauthMember := &auth.User{ID: unauthMemberID, OrgID: f.orgID, Email: "bob@example.com", Role: "member", OIDCRoles: []string{"sales"}}
	engMember := &auth.User{ID: engMemberID, OrgID: f.orgID, Email: "carol@example.com", Role: "member", OIDCRoles: []string{"engineering"}}

	var currentCaller atomic.Value
	currentCaller.Store(unauthMember)

	mux := http.NewServeMux()
	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := currentCaller.Load().(*auth.User)
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}, func(next http.Handler) http.Handler { return next })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	postRun := func(body map[string]any) *http.Response {
		t.Helper()
		b, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/runs", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		return resp
	}

	// 1. Omitting profile slug must STILL enforce the default profile's allowed_roles -> 403 Forbidden.
	resp := postRun(map[string]any{
		"input":  map[string]any{"text": "Run without profile"},
		"stream": false,
	})
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden when omitting profile slug without required role, got %d body=%s", resp.StatusCode, string(respBody))
	}

	// 2. Explicitly naming the default profile slug without required role -> 403 Forbidden.
	resp = postRun(map[string]any{
		"profile": defProf.Slug,
		"input":   map[string]any{"text": "Run with explicit restricted default profile"},
		"stream":  false,
	})
	respBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for explicit restricted profile, got %d body=%s", resp.StatusCode, string(respBody))
	}

	// 3. Direct SubmitHeadlessRun with unauthorized principal also fails closed with 403.
	if _, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, unauthMember.ID, "", "", "direct call", nil, true, nil, &runtime.PrincipalInfo{
		OrgID:         f.orgID,
		UserID:        unauthMember.ID,
		PrincipalKind: "human",
		Email:         unauthMember.Email,
		Role:          "member",
		OIDCRoles:     []string{"sales"},
	}); err == nil {
		t.Fatal("expected SubmitHeadlessRun to reject unauthorized principal for default profile")
	}

	// 4. Member with "engineering" role succeeds when omitting profile slug.
	currentCaller.Store(engMember)
	resp = postRun(map[string]any{
		"input":  map[string]any{"text": "Authorized default profile run"},
		"stream": false,
	})
	respBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created for authorized member omitting profile, got %d body=%s", resp.StatusCode, string(respBody))
	}
	var created struct {
		RunID    string `json:"run_id"`
		ThreadID string `json:"thread_id"`
		Profile  string `json:"profile"`
	}
	if err := json.Unmarshal(respBody, &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.Profile != defProf.Slug {
		t.Fatalf("expected profile=%q, got %q", defProf.Slug, created.Profile)
	}
	waitForTurnStatus(t, f.threadsStore, created.RunID, created.ThreadID, "completed")
}

func TestApprovalPoliciesFullAccessAllowAndNever(t *testing.T) {
	t.Run("FullAccess_ThreadMode_AutoApprovesWithoutHITL", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		gotDecision := make(chan *harnesspb.ApprovalDecision, 1)
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "appr-full-1",
						CallId:        "call-full-1",
						ToolName:      "project_write",
						ArgumentsJson: `{"path":"README.md","content":"hello"}`,
					},
				},
			}); err != nil {
				return err
			}
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			gotDecision <- cf.GetApprovalDecision()
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "ok"},
				},
			})
		}

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		mode := "full_access"
		if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, chat.ID, f.alice, &mode); err != nil {
			t.Fatalf("SetApprovalPolicy(full_access): %v", err)
		}

		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Write README",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case dec := <-gotDecision:
			if dec == nil || !dec.GetApproved() {
				t.Fatalf("expected full_access auto-approval, got %+v", dec)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for full_access auto-approval (must not block on HITL)")
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
	})

	t.Run("Allow_AccountPolicy_AutoApprovesWithoutHITL", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()

		if _, err := f.pool.Exec(ctx, `UPDATE users SET approval = '{"default":"allow"}'::jsonb WHERE id = $1::uuid`, f.alice.ID); err != nil {
			t.Fatalf("set user approval policy allow: %v", err)
		}

		gotDecision := make(chan *harnesspb.ApprovalDecision, 1)
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "appr-allow-1",
						CallId:        "call-allow-1",
						ToolName:      "project_write",
						ArgumentsJson: `{"path":"notes.txt","content":"hi"}`,
					},
				},
			})
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			gotDecision <- cf.GetApprovalDecision()
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "ok"},
				},
			})
		}

		chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Write notes",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case dec := <-gotDecision:
			if dec == nil || !dec.GetApproved() {
				t.Fatalf("expected account allow auto-approval, got %+v", dec)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for account allow auto-approval")
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
	})

	t.Run("Never_AccountPolicy_AutoDeniesWithoutHITL", func(t *testing.T) {
		judgeCalled := atomic.Bool{}
		f := setupRuntimeTest(t, runtime.WithApprovalJudge(func(_ context.Context, _, _, _, _ string) (*runtime.JudgeVerdict, error) {
			judgeCalled.Store(true)
			return &runtime.JudgeVerdict{Approve: true, Reason: "should never run under never policy"}, nil
		}))
		ctx := context.Background()

		if _, err := f.pool.Exec(ctx, `UPDATE users SET approval = '{"default":"never"}'::jsonb WHERE id = $1::uuid`, f.alice.ID); err != nil {
			t.Fatalf("set user approval policy never: %v", err)
		}

		gotDecision := make(chan *harnesspb.ApprovalDecision, 1)
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "appr-never-1",
						CallId:        "call-never-1",
						ToolName:      "project_exec",
						ArgumentsJson: `{"command":"echo hi"}`,
					},
				},
			})
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			gotDecision <- cf.GetApprovalDecision()
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "denied"},
				},
			})
		}

		chat, _ := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Run echo",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case dec := <-gotDecision:
			if dec == nil || dec.GetApproved() {
				t.Fatalf("expected never policy to auto-deny immediately, got %+v", dec)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for never policy auto-deny (must not enter HITL waiter)")
		}
		if judgeCalled.Load() {
			t.Fatal("expected approval judge not to be called under never policy")
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

		receiptCallID := "runtime:" + cmd.ID + ":call-never-1"
		latestDec, err := f.threadsStore.LatestApprovalDecision(ctx, chat.ID, receiptCallID)
		if err != nil || latestDec == nil || latestDec.Approved {
			t.Fatalf("expected persisted denied approval_decision for %s, got dec=%+v err=%v", receiptCallID, latestDec, err)
		}
	})
}

func TestJudgeAndAutoAllowPersistClaimableExactCallReceipts(t *testing.T) {
	f := setupRuntimeTest(t, runtime.WithApprovalJudge(func(_ context.Context, tool, _, _, _ string) (*runtime.JudgeVerdict, error) {
		return &runtime.JudgeVerdict{Approve: true, Reason: "safe scoped " + tool}, nil
	}))
	ctx := context.Background()

	machineID := "machine-alice-a"
	projectID := crypto.UUIDv7()
	folderPath := "/home/user/workspace/alpha"

	if _, err := f.pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'WORKSTATION-A')`,
		machineID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'alpha', $4, $5)`,
		projectID, f.orgID, f.alice.ID, folderPath, machineID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	approvalStore := machines.NewApprovalStore(f.pool)

	runClaimCheck := func(t *testing.T, chatID, toolName, callID string, rawArgs map[string]any, rawArgsJSON string) {
		t.Helper()
		canonical, hash, err := machines.ArgsHash(rawArgs)
		if err != nil {
			t.Fatalf("ArgsHash: %v", err)
		}

		claimResult := make(chan error, 1)
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "appr-" + callID,
						CallId:        callID,
						ToolName:      toolName,
						ServerName:    "guild-machine-write",
						ArgumentsJson: rawArgsJSON,
					},
				},
			}); err != nil {
				return err
			}
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			dec := cf.GetApprovalDecision()
			if dec == nil || !dec.GetApproved() {
				claimResult <- fmt.Errorf("expected approved decision, got %+v", dec)
			} else {
				claimed, err := approvalStore.Claim(ctx, machines.ApprovalClaim{
					OrgID:      f.orgID,
					UserID:     f.alice.ID,
					ChatID:     chatID,
					ProjectID:  projectID,
					MachineID:  machineID,
					FolderPath: folderPath,
					TaskID:     st.GetTurnId(),
					Tool:       toolName,
					Args:       canonical,
					ArgsHash:   hash,
				})
				if err != nil {
					claimResult <- fmt.Errorf("ApprovalStore.Claim error: %w", err)
				} else if !claimed {
					claimResult <- errors.New("ApprovalStore.Claim returned false (approval_required) right after runtime approval")
				} else {
					// Second claim for the same exact call must fail (single-use atomic receipt).
					replay, err := approvalStore.Claim(ctx, machines.ApprovalClaim{
						OrgID:      f.orgID,
						UserID:     f.alice.ID,
						ChatID:     chatID,
						ProjectID:  projectID,
						MachineID:  machineID,
						FolderPath: folderPath,
						TaskID:     st.GetTurnId(),
						Tool:       toolName,
						Args:       canonical,
						ArgsHash:   hash,
					})
					if err != nil || replay {
						claimResult <- fmt.Errorf("expected single-use replay rejection, got replay=%v err=%v", replay, err)
					} else {
						claimResult <- nil
					}
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "claimed"},
				},
			})
		}

		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Run " + toolName,
			ProjectID: &projectID,
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		select {
		case err := <-claimResult:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s claim check", toolName)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chatID, "completed")

		// Verify exact-call approval_request and approval_decision events exist in thread_events.
		receiptCallID := "runtime:" + cmd.ID + ":" + callID
		hasReq, err := f.threadsStore.HasApprovalRequest(ctx, chatID, receiptCallID)
		if err != nil || !hasReq {
			t.Fatalf("expected approval_request with call_id=%s, got hasReq=%v err=%v", receiptCallID, hasReq, err)
		}
		dec, err := f.threadsStore.LatestApprovalDecision(ctx, chatID, receiptCallID)
		if err != nil || dec == nil || !dec.Approved || dec.Expired {
			t.Fatalf("expected approved non-expired approval_decision for %s, got dec=%+v err=%v", receiptCallID, dec, err)
		}
	}

	// 1. Judge-approved project_exec (default approve_for_me mode) persists claimable receipt.
	judgeChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, &projectID)
	if err != nil {
		t.Fatalf("CreateChat(judge): %v", err)
	}
	runClaimCheck(t, judgeChat.ID, "project_exec", "call-exec-1",
		map[string]any{"command": "git status", "timeout_ms": 5000},
		`{ "timeout_ms": 5000, "command": "git status" }`,
	)

	// 2. Policy full_access auto-approved project_write also persists claimable receipt.
	fullChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, &projectID)
	if err != nil {
		t.Fatalf("CreateChat(full_access): %v", err)
	}
	mode := "full_access"
	if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, fullChat.ID, f.alice, &mode); err != nil {
		t.Fatalf("SetApprovalPolicy(full_access): %v", err)
	}
	runClaimCheck(t, fullChat.ID, "project_write", "call-write-1",
		map[string]any{"path": "hello.txt", "content": "world"},
		`{"content":"world","path":"hello.txt"}`,
	)
}

func TestSubagentPrematureEOFFailsInsteadOfCompleting(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var receivedUpdate atomic.Value
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if strings.Contains(target, "/sub-") {
			// Child emits partial text and drops the stream (io.EOF) WITHOUT sending TurnCompleted!
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "partial text before crash"}},
			})
			return nil
		}

		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-eof-1",
					Role:      "Flaky Worker",
					Prompt:    "Crash before completion",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		if _, err := stream.Recv(); err != nil {
			return err
		}
		cf2, err := stream.Recv()
		if err != nil {
			return err
		}
		receivedUpdate.Store(cf2.GetSubagentUpdate())
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "handled child failure"},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Spawn flaky child",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	upd, _ := receivedUpdate.Load().(*harnesspb.SubagentUpdate)
	if upd == nil || upd.GetStatus() != harnesspb.SubagentStatus_SUBAGENT_STATUS_FAILED {
		t.Fatalf("expected parent to receive FAILED SubagentUpdate on premature EOF, got %+v", upd)
	}
	if !strings.Contains(strings.ToLower(upd.GetErrorMessage()), "eof") && !strings.Contains(strings.ToLower(upd.GetErrorMessage()), "closed") {
		t.Fatalf("expected error message mentioning stream closure/EOF, got %q", upd.GetErrorMessage())
	}

	subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
	if err != nil || len(subs) != 1 {
		t.Fatalf("expected 1 subagent run, got %d err=%v", len(subs), err)
	}
	if subs[0].Status != "failed" {
		t.Fatalf("expected subagent_runs.status=failed on premature EOF, got %q", subs[0].Status)
	}
}

func TestSubagentActiveCommandSupportsActiveMemberForSession(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	childRunning := make(chan struct{})
	releaseChild := make(chan struct{})
	var childCmdIDVal atomic.Value

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if strings.Contains(target, "/sub-") {
			childCmdIDVal.Store(st.GetTurnId())
			close(childRunning)
			<-releaseChild
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "child done"},
				},
			})
		}

		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-files-1",
					Role:      "File Producer",
					Prompt:    "Stage a hosted file",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		cf1, err := stream.Recv()
		if err != nil {
			return err
		}
		if sp := cf1.GetSubagentSpawned(); sp == nil || !sp.GetAccepted() {
			return fmt.Errorf("subagent spawn rejected: %+v", sp)
		}
		if _, err := stream.Recv(); err != nil {
			return err
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "parent done"},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Spawn file producer",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-childRunning:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child subagent to start")
	}

	subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
	if err != nil || len(subs) != 1 || subs[0].ChildChatID == nil || subs[0].ActorUID == nil || subs[0].ActorName == nil {
		close(releaseChild)
		t.Fatalf("expected active subagent run with child_chat_id/actor_uid/actor_name, got %+v err=%v", subs, err)
	}
	childChatID := *subs[0].ChildChatID
	childActorUID := *subs[0].ActorUID
	childActorName := *subs[0].ActorName
	childCmdID, _ := childCmdIDVal.Load().(string)

	// 1. While running, ActiveMemberForSession resolves by childActorUID AND by childChatID.
	scopeByUID, err := f.threadsStore.ActiveMemberForSession(ctx, childActorUID, "guild", childActorName)
	if err != nil || scopeByUID == nil {
		close(releaseChild)
		t.Fatalf("expected ActiveMemberForSession(childActorUID) to return active child scope, got scope=%+v err=%v", scopeByUID, err)
	}
	if scopeByUID.ChatID != childChatID || scopeByUID.UserID != f.alice.ID || scopeByUID.OrgID != f.orgID || scopeByUID.CommandID != childCmdID {
		close(releaseChild)
		t.Fatalf("unexpected HostedFileScope by UID: %+v (want chat=%s cmd=%s)", scopeByUID, childChatID, childCmdID)
	}

	scopeByChat, err := f.threadsStore.ActiveMemberForSession(ctx, childChatID, "guild", childActorName)
	if err != nil || scopeByChat == nil || scopeByChat.CommandID != childCmdID {
		close(releaseChild)
		t.Fatalf("expected ActiveMemberForSession(childChatID) to return active child scope, got scope=%+v err=%v", scopeByChat, err)
	}

	// 2. Hosted-file staging succeeds against the child's persisted active turn_commands row.
	att, err := f.threadsStore.StageHostedAttachment(ctx, f.objects, *scopeByUID, "report.txt", "text/plain", []byte("subagent artifact"))
	if err != nil || att == nil {
		close(releaseChild)
		t.Fatalf("StageHostedAttachment for running subagent failed: %v", err)
	}

	close(releaseChild)
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// 3. After completion, ActiveMemberForSession is cleanly closed and child turn_commands is terminal.
	closedUID, err := f.threadsStore.ActiveMemberForSession(ctx, childActorUID, "guild", childActorName)
	if err != nil || closedUID != nil {
		t.Fatalf("expected ActiveMemberForSession(childActorUID) to be closed after completion, got %+v err=%v", closedUID, err)
	}
	closedChat, err := f.threadsStore.ActiveMemberForSession(ctx, childChatID, "guild", childActorName)
	if err != nil || closedChat != nil {
		t.Fatalf("expected ActiveMemberForSession(childChatID) to be closed after completion, got %+v err=%v", closedChat, err)
	}
	var tcStatus string
	var tcFinishedAt *time.Time
	if err := f.pool.QueryRow(ctx, `SELECT status, finished_at FROM turn_commands WHERE id = $1::uuid`, childCmdID).Scan(&tcStatus, &tcFinishedAt); err != nil {
		t.Fatalf("query child turn_commands row: %v", err)
	}
	if tcStatus != "completed" || tcFinishedAt == nil {
		t.Fatalf("expected child turn_commands to be completed with finished_at, got status=%q finished_at=%v", tcStatus, tcFinishedAt)
	}
}

func TestRunStreamHubRetentionTTLAndMaxCap(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`, aliceID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	store := runtime.NewStore(pool)
	threadsStore := threads.NewStore(pool, nil)
	objs := s3.NewMemoryStore()
	mockSub := subtest.NewMockManager()
	t.Cleanup(func() { _ = mockSub.Close() })

	harnessSrv := newMockHarnessServer()
	mockSub.SetDefaultHarness(harnessSrv)

	harnesses, err := store.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug:     "general",
		Label:    "General",
		ImageRef: testHarnessImage,
		Enabled:  true,
	}})
	if err != nil {
		t.Fatalf("EnsureBuiltinHarnesses: %v", err)
	}
	if _, err := store.EnsureDefaultProfile(ctx, orgID, runtime.ProfileRow{
		Slug:            "assistant",
		Label:           "Assistant",
		HarnessID:       harnesses[0].ID,
		ModelRoute:      "claude-sonnet-4",
		AvailableInWork: true,
	}); err != nil {
		t.Fatalf("EnsureDefaultProfile: %v", err)
	}

	rt := runtime.NewRuntime(runtime.RuntimeConfig{
		Atespace:            "guild",
		GatewayBaseURL:      "http://guild-gateway.example.test/v1",
		RunStreamRetention:  120 * time.Millisecond,
		MaxCompletedStreams: 2,
	}, store, threadsStore, objs, mockSub)
	t.Cleanup(func() { _ = rt.Close() })

	activeStarted := make(chan struct{})
	releaseActive := make(chan struct{})
	harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "delta:" + st.GetUserText()}},
		})
		if st.GetUserText() == "hold-active" {
			close(activeStarted)
			<-releaseActive
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "done:" + st.GetUserText()},
			},
		})
	}

	// Start 1 long-running active turn on its own chat.
	activeChat, _ := threadsStore.CreateChat(ctx, orgID, aliceID, nil, nil)
	activeCmd, err := rt.Submit(ctx, orgID, aliceID, activeChat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "hold-active",
	})
	if err != nil {
		t.Fatalf("Submit active: %v", err)
	}
	select {
	case <-activeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for active turn to start")
	}

	// Run 4 completed turns sequentially on another chat (exceeding MaxCompletedStreams=2).
	seqChat, _ := threadsStore.CreateChat(ctx, orgID, aliceID, nil, nil)
	completedIDs := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		cmd, err := rt.Submit(ctx, orgID, aliceID, seqChat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   fmt.Sprintf("run-%d", i),
		})
		if err != nil {
			t.Fatalf("Submit run-%d: %v", i, err)
		}
		waitForTurnStatus(t, threadsStore, cmd.ID, seqChat.ID, "completed")
		// Wait briefly for defer finishRunStream to run after settleTurn.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, _, unsub, closed := rt.SubscribeRunEvents(cmd.ID, 0)
			unsub()
			if closed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		completedIDs = append(completedIDs, cmd.ID)
	}

	// Cap check: 1 active hub + at most 2 completed hubs = 3 total!
	if got := rt.RunStreamCount(); got != 3 {
		t.Fatalf("expected 3 retained hubs (1 active + 2 capped completed), got %d", got)
	}
	// Oldest 2 completed runs were evicted; newest 2 remain replayable!
	for _, oldID := range completedIDs[:2] {
		backlog, _, unsub, closed := rt.SubscribeRunEvents(oldID, 0)
		unsub()
		if !closed || len(backlog) != 0 {
			t.Fatalf("expected oldest completed run %s to be evicted, got closed=%v backlog=%d", oldID, closed, len(backlog))
		}
	}
	for _, recentID := range completedIDs[2:] {
		backlog, _, unsub, closed := rt.SubscribeRunEvents(recentID, 0)
		unsub()
		if !closed || len(backlog) == 0 {
			t.Fatalf("expected recent completed run %s to remain replayable, got closed=%v backlog=%d", recentID, closed, len(backlog))
		}
	}
	// Active run is still open and unaffected by completed-hub eviction.
	activeBacklog, activeCh, activeUnsub, activeClosed := rt.SubscribeRunEvents(activeCmd.ID, 0)
	activeUnsub()
	if activeClosed || activeCh == nil || len(activeBacklog) == 0 {
		t.Fatalf("expected active run hub to remain open with backlog, got closed=%v ch=%v backlog=%d", activeClosed, activeCh != nil, len(activeBacklog))
	}

	// TTL check: after RunStreamRetention elapses, all completed hubs expire while active hub stays!
	time.Sleep(160 * time.Millisecond)
	if got := rt.RunStreamCount(); got != 1 {
		t.Fatalf("expected only 1 active hub after completed TTL expiry, got %d", got)
	}
	// Subscribing to an evicted run must NOT leak a new hub.
	backlog, _, unsub, closed := rt.SubscribeRunEvents(completedIDs[3], 0)
	unsub()
	if !closed || len(backlog) != 0 {
		t.Fatalf("expected expired run to return closed empty backlog, got closed=%v backlog=%d", closed, len(backlog))
	}
	if got := rt.RunStreamCount(); got != 1 {
		t.Fatalf("expected SubscribeRunEvents on evicted run not to leak hubs, got count=%d", got)
	}

	// Finish the active turn, verify it stays retained briefly, then expires.
	close(releaseActive)
	waitForTurnStatus(t, threadsStore, activeCmd.ID, activeChat.ID, "completed")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, _, u, c := rt.SubscribeRunEvents(activeCmd.ID, 0)
		u()
		if c {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := rt.RunStreamCount(); got != 1 {
		t.Fatalf("expected newly completed hub to be retained within TTL, got %d", got)
	}
	time.Sleep(160 * time.Millisecond)
	if got := rt.RunStreamCount(); got != 0 {
		t.Fatalf("expected all completed hubs evicted after TTL, got %d", got)
	}
}

func TestAlwaysAskCuratedIntegrationToolIncludedInConfigureSessionAndClaimableReceipt(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Seed an org integration with a read-class tool curated as always_ask=true.
	gwKey := make([]byte, 32)
	for i := range gwKey {
		gwKey[i] = byte(i + 5)
	}
	gwStore := gateway.NewStore(f.pool, gwKey)
	if _, err := gwStore.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:           f.orgID,
		Name:            "docs",
		Kind:            "custom",
		Label:           "Docs",
		Mode:            "shared",
		URL:             "http://127.0.0.1:9999/mcp",
		Enabled:         true,
		AudienceMode:    "org",
		AudienceCeiling: "read",
		ToolCuration: map[string]gateway.ToolCuration{
			"read_secret": {Class: "read", AlwaysAsk: true},
		},
	}); err != nil {
		t.Fatalf("UpsertIntegration: %v", err)
	}

	approvalSent := make(chan struct{})
	claimResult := make(chan error, 1)

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "apr-always-ask-1",
					CallId:        "call-secret-1",
					ToolName:      "docs_read_secret",
					ServerName:    "guild-gateway",
					ArgumentsJson: `{"doc_id":"sec-1"}`,
					Reason:        "approval_required",
				},
			},
		}); err != nil {
			return err
		}
		close(approvalSent)

		cf, err := stream.Recv()
		if err != nil {
			return err
		}
		dec := cf.GetApprovalDecision()
		if dec == nil || !dec.GetApproved() {
			claimResult <- fmt.Errorf("expected approved decision, got %+v", dec)
			return nil
		}

		// Verify guild-gateway can atomically claim the exact-call receipt once (and replay fails).
		chatBinding, berr := f.store.GetChatBinding(context.Background(), f.storeChatIDForRun(st.GetTurnId()))
		if berr != nil || chatBinding == nil || chatBinding.ActiveActorUID == nil {
			claimResult <- fmt.Errorf("load chat binding: %v", berr)
			return nil
		}
		caller, cerr := gwStore.ResolveActorBinding(context.Background(), *chatBinding.ActiveActorUID)
		if cerr != nil {
			claimResult <- fmt.Errorf("ResolveActorBinding: %v", cerr)
			return nil
		}
		_, argsHash, _ := machines.ArgsHash(map[string]any{"doc_id": "sec-1"})
		claimed1, err1 := gwStore.ClaimActorToolApproval(context.Background(), caller, "docs", "read_secret", "docs_read_secret", argsHash)
		claimed2, err2 := gwStore.ClaimActorToolApproval(context.Background(), caller, "docs", "read_secret", "docs_read_secret", argsHash)
		if err1 != nil || !claimed1 || err2 != nil || claimed2 {
			claimResult <- fmt.Errorf("expected single-use claim true/false, got (%v,%v) (%v,%v)", claimed1, err1, claimed2, err2)
		} else {
			claimResult <- nil
		}

		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Secret read after approval",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	askMode := "ask"
	if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, chat.ID, f.alice, &askMode); err != nil {
		t.Fatalf("SetApprovalPolicy: %v", err)
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Read secret doc",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-approvalSent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ApprovalRequest")
	}

	// Wait until approval_request event is registered, then approve it.
	scopedSecretCallID := "runtime:" + cmd.ID + ":call-secret-1"
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := f.threadsStore.HasApprovalRequest(ctx, chat.ID, scopedSecretCallID); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.rt.SubmitApprovalDecision(ctx, chat.ID, scopedSecretCallID, true, "approved by alice", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision: %v", err)
	}

	select {
	case err := <-claimResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for gateway receipt claim")
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	f.harnessSrv.mu.Lock()
	var gotTools []string
	for _, cfg := range f.harnessSrv.configs {
		for _, srv := range cfg.GetMcpServers() {
			if srv.GetName() == "guild-gateway" {
				gotTools = append([]string(nil), srv.GetApprovalRequiredTools()...)
			}
		}
	}
	f.harnessSrv.mu.Unlock()
	found := false
	for _, name := range gotTools {
		if name == "docs_read_secret" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected ConfigureSession guild-gateway ApprovalRequiredTools to include docs_read_secret, got %v", gotTools)
	}
}

func (f *runtimeFixture) storeChatIDForRun(runID string) string {
	var chatID string
	_ = f.pool.QueryRow(context.Background(), `SELECT chat_id::text FROM turn_commands WHERE id = $1::uuid`, runID).Scan(&chatID)
	return chatID
}

func TestDisconnectMidApprovalDoesNotDeadlockTurnOrSubagent(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Use fast reconnect settings so a permanent disconnect settles quickly.
	rt := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:                   "guild-test",
			GatewayBaseURL:             "http://127.0.0.1:9999/v1",
			SelfBaseURL:                "http://127.0.0.1:8080",
			StreamReconnectMaxAttempts: 1,
			StreamReconnectBaseBackoff: 5 * time.Millisecond,
		},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)

	// Part 1: Main turn harness disconnects immediately after emitting ApprovalRequest.
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if st.GetResumeAfterSeq() == 0 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "apr-disconnect-main",
						CallId:        "call-disconnect-main",
						ToolName:      "docs_read_secret",
						ServerName:    "guild-gateway",
						ArgumentsJson: `{"id":1}`,
						Reason:        "approval_required",
					},
				},
			})
		}
		// Disconnect immediately without ever receiving ApprovalDecision!
		return errors.New("simulated harness crash mid-approval")
	}

	chat1, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(1): %v", err)
	}
	askMode := "ask"
	if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, chat1.ID, f.alice, &askMode); err != nil {
		t.Fatalf("SetApprovalPolicy(1): %v", err)
	}
	cmd1, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat1.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Disconnect mid approval",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat1.ID, "failed")

	// Part 2: SYNC child subagent disconnects immediately after emitting ApprovalRequest.
	var childUpdate atomic.Value
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if strings.Contains(target, "/sub-") {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "apr-disconnect-sub",
						CallId:        "call-disconnect-sub",
						ToolName:      "docs_read_secret",
						ServerName:    "guild-gateway",
						ArgumentsJson: `{"id":2}`,
						Reason:        "approval_required",
					},
				},
			})
			return errors.New("simulated subagent harness disconnect mid-approval")
		}
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-sub-disconnect-approval",
					Role:      "Approval Worker",
					Prompt:    "Trigger approval and disconnect",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		if _, err := stream.Recv(); err != nil {
			return err
		}
		cf2, err := stream.Recv()
		if err != nil {
			return err
		}
		childUpdate.Store(cf2.GetSubagentUpdate())
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "parent recovered cleanly",
				},
			},
		})
	}

	chat2, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(2): %v", err)
	}
	if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, chat2.ID, f.alice, &askMode); err != nil {
		t.Fatalf("SetApprovalPolicy(2): %v", err)
	}
	cmd2, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat2.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Spawn child that disconnects mid approval",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat2.ID, "completed")

	upd, _ := childUpdate.Load().(*harnesspb.SubagentUpdate)
	if upd == nil || upd.GetStatus() != harnesspb.SubagentStatus_SUBAGENT_STATUS_FAILED {
		t.Fatalf("expected child subagent to terminate FAILED without deadlocking, got %+v", upd)
	}

	// Verify rt.Close() returns promptly (proving neither executeTurn nor runSubagentExecution
	// deadlocked inside deferred HITL waiter cleanup!).
	closedCh := make(chan struct{})
	go func() {
		_ = rt.Close()
		close(closedCh)
	}()
	select {
	case <-closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("rt.Close() deadlocked waiting on turn/subagent HITL cleanup")
	}
}

func TestEnsureThreadActorReplacesActorOnHarnessImageOrSwitch(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.mu.Lock()
	f.harnessSrv.caps = &harnesspb.CapabilitiesResponse{
		HarnessId:        "harness-v1",
		SupportsThinking: true,
	}
	f.harnessSrv.mu.Unlock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "ok"},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Turn 1: Provisions initial Actor A using harness v1 image.
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Turn 1",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	b1, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || b1.ActiveActorUID == nil || b1.ActiveActorName == nil {
		t.Fatalf("GetChatBinding(1): %+v err=%v", b1, err)
	}
	actorUID1, actorName1 := *b1.ActiveActorUID, *b1.ActiveActorName

	// Turn 2: Update harness image_ref to a new digest -> Actor A must be replaced by Actor B.
	updatedImage := "registry.example.com/guild/harness-general@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	h1Update := *f.harness
	h1Update.ImageRef = updatedImage
	if _, err := f.store.UpsertHarness(ctx, h1Update); err != nil {
		t.Fatalf("UpsertHarness(image): %v", err)
	}

	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Turn 2 after image update",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	b2, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || b2.ActiveActorUID == nil || b2.ActiveActorName == nil {
		t.Fatalf("GetChatBinding(2): %+v err=%v", b2, err)
	}
	actorUID2, actorName2 := *b2.ActiveActorUID, *b2.ActiveActorName
	if actorUID2 == actorUID1 || actorName2 == actorName1 {
		t.Fatalf("expected actor replacement after harness image_ref change, still reusing %s (%s)", actorUID2, actorName2)
	}
	if oldBinding, _ := f.store.GetActiveByUID(ctx, actorUID1); oldBinding != nil {
		t.Fatalf("expected old actor binding %s to be revoked", actorUID1)
	}

	// Turn 3: Switch profile.harness_id to a brand-new Harness H2 -> Actor B must be replaced by Actor C,
	// and H2's capabilities are populated from Actor C.
	h2Image := "registry.example.com/guild/harness-alt@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	h2, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:                &f.orgID,
		Slug:                 "alt-harness",
		Label:                "Alt Harness",
		ImageRef:             h2Image,
		DefaultCPUMillicores: 2000,
		DefaultMemoryBytes:   2 * 1024 * 1024 * 1024,
		SnapshotFidelity:     "volumes",
		WakeupProbePort:      8081,
		WakeupProbePath:      "/readyz",
		WorkerPool:           runtime.DefaultWorkerPool,
		IdleTimeoutSeconds:   600,
		Enabled:              true,
	})
	if err != nil {
		t.Fatalf("UpsertHarness(h2): %v", err)
	}
	profCopy := *f.profile
	profCopy.HarnessID = h2.ID
	if _, err := f.store.UpsertProfile(ctx, profCopy); err != nil {
		t.Fatalf("UpsertProfile(harness_id): %v", err)
	}
	f.harnessSrv.mu.Lock()
	f.harnessSrv.caps = &harnesspb.CapabilitiesResponse{
		HarnessId:        "alt-harness-v2",
		SupportsThinking: false,
	}
	f.harnessSrv.mu.Unlock()

	cmd3, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Turn 3 after harness switch",
	})
	if err != nil {
		t.Fatalf("Submit(3): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd3.ID, chat.ID, "completed")

	b3, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || b3.ActiveActorUID == nil {
		t.Fatalf("GetChatBinding(3): %+v err=%v", b3, err)
	}
	if *b3.ActiveActorUID == actorUID2 {
		t.Fatalf("expected actor replacement after profile harness_id switch, still reusing %s", *b3.ActiveActorUID)
	}
	h2Reloaded, err := f.store.GetHarnessByID(ctx, h2.ID)
	if err != nil || h2Reloaded.Capabilities.HarnessID != "alt-harness-v2" {
		t.Fatalf("expected new harness capabilities to be updated from fresh actor, got %+v err=%v", h2Reloaded, err)
	}
}

func TestLateSSESubscriberReceivesAlreadyPublishedApprovalRequest(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	approvalPublished := make(chan struct{})
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "apr-headless-sse-1",
					CallId:        "call-headless-sse-1",
					ToolName:      "deploy_release",
					ServerName:    "guild-gateway",
					ArgumentsJson: `{"env":"prod"}`,
					Reason:        "approval_required",
				},
			},
		})
		close(approvalPublished)
		cf, err := stream.Recv()
		if err != nil {
			return err
		}
		if dec := cf.GetApprovalDecision(); dec == nil || !dec.GetApproved() {
			return fmt.Errorf("expected approved decision, got %+v", dec)
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "deployed",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	askMode := "ask"
	if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, chat.ID, f.alice, &askMode); err != nil {
		t.Fatalf("SetApprovalPolicy: %v", err)
	}

	// Start interactive headless run (unattended=false so approval pauses and publishes approval_request).
	cmd, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, chat.ID, "", "Deploy to prod", nil, false, nil, nil)
	if err != nil {
		t.Fatalf("SubmitHeadlessRun: %v", err)
	}

	select {
	case <-approvalPublished:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for approval request frame")
	}

	// Wait until the approval_request event is recorded and published (phase flips to waiting_approval
	// strictly after publishRunEvent), then subscribe LATE with afterSeq=0!
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ok, _ := f.threadsStore.HasApprovalRequest(ctx, chat.ID, "call-headless-sse-1")
		if ok && f.rt.LiveBuffers(chat.ID).Phase == "waiting_approval" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	backlog, ch, unsub, closed := f.rt.SubscribeRunEvents(cmd.ID, 0)
	defer unsub()
	if closed || ch == nil {
		t.Fatalf("expected active run stream, got closed=%v ch=%v", closed, ch != nil)
	}
	var approvalSeq uint64
	for _, ev := range backlog {
		if ev.Event == "approval_request" {
			approvalSeq = ev.Seq
		}
	}
	if approvalSeq == 0 {
		t.Fatalf("expected late SSE subscriber (afterSeq=0) to receive already-published approval_request with Seq > 0, got backlog=%+v", backlog)
	}

	// Approve and verify subsequent completion event has strictly greater monotonic Seq.
	if err := f.rt.SubmitApprovalDecision(ctx, chat.ID, "runtime:"+cmd.ID+":call-headless-sse-1", true, "ship it", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	replayAfter, _, unsub2, _ := f.rt.SubscribeRunEvents(cmd.ID, approvalSeq)
	unsub2()
	sawCompleted := false
	prev := approvalSeq
	for _, ev := range replayAfter {
		if ev.Seq <= prev {
			t.Fatalf("expected strictly increasing Seq after %d, got %d (%+v)", prev, ev.Seq, ev)
		}
		prev = ev.Seq
		if ev.Event == "completed" {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatalf("expected completed event replayed after approvalSeq=%d, got %+v", approvalSeq, replayAfter)
	}
}

func TestSettleTurnDoesNotDoubleCountGatewayUsage(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	gwKey := make([]byte, 32)
	for i := range gwKey {
		gwKey[i] = byte(i + 9)
	}
	gwStore := gateway.NewStore(f.pool, gwKey)

	// Turn 1: Gateway-routed turn (Guild Gateway LLMProxy records usage_events with source='gateway').
	chat1, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(1): %v", err)
	}
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		inTok, outTok := int64(700), int64(250)
		cost := 0.0042
		if err := gwStore.RecordLLMUsageForChat(context.Background(), f.orgID, f.alice.ID, chat1.ID, "openai", "gpt-5", &inTok, &outTok, nil, nil, &cost); err != nil {
			return err
		}
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{
					InputTokens:  700,
					OutputTokens: 250,
					Model:        "gpt-5",
				},
			},
		})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "gateway turn"},
			},
		})
	}

	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat1.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Gateway routed turn",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat1.ID, "completed")

	var gwRowCount int
	var sumIn, sumOut int64
	if err := f.pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0)
		FROM usage_events WHERE chat_id = $1::uuid
	`, chat1.ID).Scan(&gwRowCount, &sumIn, &sumOut); err != nil {
		t.Fatalf("query gateway usage_events: %v", err)
	}
	if gwRowCount != 1 || sumIn != 700 || sumOut != 250 {
		t.Fatalf("expected exactly 1 gateway usage_events row (700/250) without double counting, got count=%d in=%d out=%d", gwRowCount, sumIn, sumOut)
	}
	var runTokens int64
	if err := f.pool.QueryRow(ctx, `SELECT tokens FROM agent_runs WHERE id = $1::uuid`, cmd1.ID).Scan(&runTokens); err != nil || runTokens != 950 {
		t.Fatalf("expected agent_runs.tokens=950 to remain populated, got %d err=%v", runTokens, err)
	}

	// Turn 2: Direct/non-gateway turn (no source='gateway' rows recorded) -> settleTurn records substrate:<cmd.ID>.
	chat2, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(2): %v", err)
	}
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{
					InputTokens:  400,
					OutputTokens: 120,
					Model:        "direct-model",
				},
			},
		})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "direct turn"},
			},
		})
	}
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat2.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Direct non-gateway turn",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat2.ID, "completed")

	var directCount int
	if err := f.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM usage_events WHERE chat_id = $1::uuid AND execution_key = $2 AND input_tokens = 400 AND output_tokens = 120
	`, chat2.ID, "substrate:"+cmd2.ID).Scan(&directCount); err != nil || directCount != 1 {
		t.Fatalf("expected 1 direct substrate usage_events row, got %d err=%v", directCount, err)
	}
}

func TestTitleAndApprovalJudgeAuthenticateToGuildGateway(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	pool := f.pool
	orgID := f.orgID
	aliceID := f.alice.ID
	gwKey := make([]byte, 32)
	for i := range gwKey {
		gwKey[i] = byte(i + 11)
	}
	const internalKey = "test-gw-internal-secret-key"

	upstreamLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := "Gateway Authenticated Title"
		if len(body.Messages) > 0 && strings.Contains(body.Messages[0].Content, "proposed tool call") {
			reply = `{"approve":true,"reason":"safe read-only query"}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-1",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": reply},
			}},
		})
	}))
	defer upstreamLLM.Close()

	gwStore := gateway.NewStore(pool, gwKey)
	if _, err := gwStore.UpsertProvider(ctx, orgID, "mock-openai", "openai", upstreamLLM.URL, "sk-test"); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	if _, err := gwStore.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:         orgID,
		Model:         "title-fast",
		UpstreamModel: "title-fast",
		Provider:      "mock-openai",
		Enabled:       true,
		ContextWindow: 16000,
	}); err != nil {
		t.Fatalf("UpsertModelRoute: %v", err)
	}

	var sawSignedHeaders atomic.Int32
	gwServer := gateway.NewServer(gwStore, gateway.ServerConfig{
		InternalKey:  internalKey,
		PublicOrigin: "http://localhost",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Guild-Gateway-Key") == internalKey &&
			r.Header.Get("X-Guild-Gateway-Sig") != "" &&
			r.Header.Get("X-Guild-Org-ID") == orgID &&
			r.Header.Get("X-Guild-User-ID") == aliceID {
			sawSignedHeaders.Add(1)
		}
		gwServer.ServeHTTP(w, r)
	}))
	defer gwSrv.Close()

	modelCfg := &config.TitleModelConfig{
		URL:   gwSrv.URL + "/v1/chat/completions",
		Model: "title-fast",
	}

	// Verify unauthenticated request against Guild Gateway fails with 401.
	if _, err := runtime.GenerateThreadTitle(ctx, "Quarterly roadmap planning", modelCfg, nil); err == nil {
		t.Fatal("expected unauthenticated GenerateThreadTitle against Guild Gateway to fail with 401")
	}

	// 1. Authenticated GenerateThreadTitle succeeds with signed gateway caller headers.
	caller := gateway.CallerIdentity{
		OrgID:  orgID,
		UserID: aliceID,
		Email:  "alice@example.com",
		Role:   "member",
	}
	authTitleClient := runtime.NewGatewayAuthHTTPClient(nil, modelCfg.URL, 10*time.Second, false, internalKey, []string{gwSrv.URL}, caller)
	title, err := runtime.GenerateThreadTitle(ctx, "Quarterly roadmap planning", modelCfg, authTitleClient)
	if err != nil {
		t.Fatalf("authenticated GenerateThreadTitle: %v", err)
	}
	if title != "Gateway Authenticated Title" {
		t.Fatalf("unexpected generated title: %q", title)
	}

	// 2. Authenticated JudgeToolApproval succeeds with signed gateway caller headers.
	authJudgeClient := runtime.NewGatewayAuthHTTPClient(nil, modelCfg.URL, 10*time.Second, true, internalKey, []string{gwSrv.URL}, caller)
	verdict, err := runtime.JudgeToolApproval(ctx, modelCfg, authJudgeClient, "docs_read_secret", `{"id":"1"}`, "", "")
	if err != nil {
		t.Fatalf("authenticated JudgeToolApproval: %v", err)
	}
	if verdict == nil || !verdict.Approve || verdict.Reason != "safe read-only query" {
		t.Fatalf("unexpected judge verdict: %+v", verdict)
	}
	if sawSignedHeaders.Load() != 2 {
		t.Fatalf("expected 2 direct requests with valid signed gateway caller headers, got %d", sawSignedHeaders.Load())
	}

	// 3. End-to-end Runtime wiring: Runtime uses GatewayInternalURL + GatewayInternalKey for BOTH
	//    approve_for_me JudgeToolApproval and async post-turn GenerateThreadTitle!
	rtAuth := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:           "guild-test",
			GatewayBaseURL:     gwSrv.URL + "/v1",
			GatewayInternalURL: gwSrv.URL,
			GatewayInternalKey: internalKey,
			SelfBaseURL:        "http://127.0.0.1:8080",
			TitleModel:         modelCfg,
			ApprovalJudgeModel: modelCfg,
		},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	defer rtAuth.Close()

	var judgeApproved atomic.Bool
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "apr-gw-judge-1",
					CallId:        "call-gw-judge-1",
					ToolName:      "docs_read_secret",
					ServerName:    "guild-gateway",
					ArgumentsJson: `{"id":"1"}`,
					Reason:        "approval_required",
				},
			},
		}); err != nil {
			return err
		}
		cf, err := stream.Recv()
		if err != nil {
			return err
		}
		if dec := cf.GetApprovalDecision(); dec != nil && dec.GetApproved() {
			judgeApproved.Store(true)
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "done",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := rtAuth.Submit(ctx, orgID, aliceID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Run authenticated judge and title generation",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	if !judgeApproved.Load() {
		t.Fatal("expected Runtime approve_for_me judge to authenticate to Guild Gateway and approve the tool call")
	}

	// Wait briefly for async maybeNameThread to persist the generated title.
	deadline := time.Now().Add(3 * time.Second)
	var gotTitle string
	for time.Now().Before(deadline) {
		_ = pool.QueryRow(ctx, `SELECT COALESCE(title, '') FROM chats WHERE id = $1::uuid`, chat.ID).Scan(&gotTitle)
		if gotTitle == "Gateway Authenticated Title" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if gotTitle != "Gateway Authenticated Title" {
		t.Fatalf("expected async Runtime maybeNameThread to generate title via authenticated Guild Gateway, got %q", gotTitle)
	}
	if sawSignedHeaders.Load() < 4 {
		t.Fatalf("expected >=4 signed gateway requests (2 direct + 1 runtime judge + 1 runtime title), got %d", sawSignedHeaders.Load())
	}
}

func TestProfileToolDenylistPersistedEnforcedAndInheritedBySubagents(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Configure parent profile with tool_denylist: ["github__delete_repo"].
	parentProf := *f.profile
	parentProf.MCPPolicy.ToolDenylist = []string{"github__delete_repo"}
	parentProf.SubagentPolicy.AllowedProfiles = []string{"child-restricted"}
	if _, err := f.store.UpsertProfile(ctx, parentProf); err != nil {
		t.Fatalf("UpsertProfile(parent): %v", err)
	}

	// Create child profile with its own additional denylist entry ["slack__post_message"].
	childProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:     f.orgID,
		Slug:      "child-restricted",
		Label:     "Child Restricted",
		HarnessID: f.harness.ID,
		MCPPolicy: runtime.MCPPolicy{
			ToolDenylist: []string{"slack__post_message"},
		},
		SubagentPolicy: runtime.SubagentPolicy{Enabled: true, MaxDepth: 2, MaxConcurrent: 2},
	})
	if err != nil {
		t.Fatalf("UpsertProfile(child): %v", err)
	}
	_ = childProf

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, target string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if strings.Contains(target, "/sub-") {
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "child done"},
				},
			})
		}
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId:       "req-deny-inherit-1",
					Role:            "Worker",
					Prompt:          "Run restricted task",
					Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					ProfileOverride: "child-restricted",
				},
			},
		}); err != nil {
			return err
		}
		cf1, err := stream.Recv()
		if err != nil {
			return err
		}
		if sp := cf1.GetSubagentSpawned(); sp == nil || !sp.GetAccepted() {
			return fmt.Errorf("subagent spawn rejected: %+v", sp)
		}
		if _, err := stream.Recv(); err != nil {
			return err
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "parent done"},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Spawn child with inherited denylist",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Verify parent actor_binding persisted tool_denylist.
	chatBinding, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || chatBinding.ActiveActorUID == nil {
		t.Fatalf("GetChatBinding: %+v err=%v", chatBinding, err)
	}
	parentBinding, err := f.store.GetActiveByUID(ctx, *chatBinding.ActiveActorUID)
	if err != nil || parentBinding == nil {
		t.Fatalf("GetActiveByUID(parent): %+v err=%v", parentBinding, err)
	}
	if len(parentBinding.ToolDenylist) != 1 || parentBinding.ToolDenylist[0] != "github__delete_repo" {
		t.Fatalf("expected parent actor_binding tool_denylist [github__delete_repo], got %v", parentBinding.ToolDenylist)
	}

	// Verify child subagent_runs AND child actor_binding inherited union of parent + child denylists.
	subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
	if err != nil || len(subs) != 1 {
		t.Fatalf("ListSubagentRunsByParentChat: %d err=%v", len(subs), err)
	}
	wantUnion := []string{"github__delete_repo", "slack__post_message"}
	if strings.Join(subs[0].ToolDenylist, ",") != strings.Join(wantUnion, ",") {
		t.Fatalf("expected child subagent_runs tool_denylist %v, got %v", wantUnion, subs[0].ToolDenylist)
	}
	var childBindDenied []string
	if err := f.pool.QueryRow(ctx, `SELECT tool_denylist FROM actor_bindings WHERE actor_uid = $1`, *subs[0].ActorUID).Scan(&childBindDenied); err != nil {
		t.Fatalf("query child actor_bindings.tool_denylist: %v", err)
	}
	if strings.Join(childBindDenied, ",") != strings.Join(wantUnion, ",") {
		t.Fatalf("expected child actor_bindings tool_denylist %v, got %v", wantUnion, childBindDenied)
	}

	// Verify ConfigureSessionRequest propagated "!github__delete_repo" hint to harness.
	f.harnessSrv.mu.Lock()
	configs := append([]*harnesspb.ConfigureSessionRequest(nil), f.harnessSrv.configs...)
	f.harnessSrv.mu.Unlock()
	sawDenyHint := false
	for _, cfg := range configs {
		for _, srv := range cfg.GetMcpServers() {
			if srv.GetName() == "guild-gateway" {
				for _, entry := range srv.GetAllowedTools() {
					if entry == "!github__delete_repo" {
						sawDenyHint = true
					}
				}
			}
		}
	}
	if !sawDenyHint {
		t.Fatalf("expected ConfigureSession guild-gateway AllowedTools to include !github__delete_repo hint, configs=%+v", configs)
	}
}

func TestRecoverRestoresPendingApprovalAndQuestionWaiters(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Helper to run one restart-recovery scenario while harness is paused on HITL.
	runRecoveryScenario := func(t *testing.T, mode string) {
		t.Helper()
		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat(%s): %v", mode, err)
		}
		askMode := "ask"
		if err := f.threadsStore.SetApprovalPolicy(ctx, f.orgID, chat.ID, f.alice, &askMode); err != nil {
			t.Fatalf("SetApprovalPolicy(%s): %v", mode, err)
		}

		// Runtime #1: starts turn, receives HITL request frame (persisting LastHarnessSeq=1), then shuts down (simulated crash/restart).
		rt1 := runtime.NewRuntime(
			runtime.RuntimeConfig{
				Atespace:       "guild-test",
				GatewayBaseURL: "http://127.0.0.1:9999/v1",
				SelfBaseURL:    "http://127.0.0.1:8080",
			},
			f.store,
			f.threadsStore,
			f.objects,
			f.mockSub,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)

		pausedOnServer1 := make(chan struct{})
		reconnectedOnServer2 := make(chan struct{})
		var receivedDecision atomic.Bool
		var receivedAnswer atomic.Bool
		var server1StreamCtxCancel context.CancelFunc
		var oncePaused sync.Once
		var onceReconnected sync.Once

		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if st.GetResumeAfterSeq() == 0 {
				if mode == "approval" {
					_ = stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: st.GetTurnId(),
						Event: &harnesspb.ServerFrame_ApprovalRequest{
							ApprovalRequest: &harnesspb.ApprovalRequest{
								ApprovalId:    "apr-recover-1",
								CallId:        "call-recover-1",
								ToolName:      "docs_read_secret",
								ServerName:    "guild-gateway",
								ArgumentsJson: `{"id":"rec"}`,
								Reason:        "approval_required",
							},
						},
					})
				} else {
					_ = stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: st.GetTurnId(),
						Event: &harnesspb.ServerFrame_AskUserRequest{
							AskUserRequest: &harnesspb.AskUserRequest{
								QuestionId: "q-recover-1",
								Questions: []*harnesspb.QuestionItem{{
									Key:    "env",
									Header: "Environment",
									Prompt: "Which environment?",
									Options: []*harnesspb.QuestionOption{
										{Label: "staging"},
										{Label: "prod"},
									},
								}},
							},
						},
					})
				}
				oncePaused.Do(func() { close(pausedOnServer1) })
				<-stream.Context().Done()
				return stream.Context().Err()
			}

			// Reconnected stream from Runtime #2 (ResumeAfterSeq >= 1): harness does NOT re-emit Seq 1!
			// It simply waits for the restored waiter to deliver ApprovalDecision / AskUserResponse.
			onceReconnected.Do(func() { close(reconnectedOnServer2) })
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if mode == "approval" {
				if dec := cf.GetApprovalDecision(); dec != nil && dec.GetApprovalId() == "apr-recover-1" && dec.GetApproved() {
					receivedDecision.Store(true)
				}
			} else {
				if ans := cf.GetAskUserResponse(); ans != nil && ans.GetQuestionId() == "q-recover-1" {
					if vals := ans.GetAnswers()["env"].GetValues(); len(vals) == 1 && vals[0] == "staging" {
						receivedAnswer.Store(true)
					}
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "recovered-" + mode,
					},
				},
			})
		}
		_ = server1StreamCtxCancel

		cmd, err := rt1.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "Pause on " + mode,
		})
		if err != nil {
			t.Fatalf("Submit(%s): %v", mode, err)
		}

		select {
		case <-pausedOnServer1:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s pause on rt1", mode)
		}

		// Wait until last_harness_seq >= 1 and the HITL event are durably persisted in Postgres.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var seq int64
			_ = f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&seq)
			var evCount int
			evType := "approval_request"
			if mode == "question" {
				evType = "question_request"
			}
			_ = f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = $2`, chat.ID, evType).Scan(&evCount)
			if seq >= 1 && evCount > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Simulate abrupt server restart: shut down rt1 and restore turn_commands.status='running'
		// (as if rt1's pod was SIGKILLed before settling).
		_ = rt1.Close()
		if _, err := f.pool.Exec(ctx, `
			UPDATE turn_commands SET status = 'running', finished_at = NULL WHERE id = $1::uuid
		`, cmd.ID); err != nil {
			t.Fatalf("restore running status(%s): %v", mode, err)
		}

		// Runtime #2 boots and runs Recover().
		rt2 := runtime.NewRuntime(
			runtime.RuntimeConfig{
				Atespace:       "guild-test",
				GatewayBaseURL: "http://127.0.0.1:9999/v1",
				SelfBaseURL:    "http://127.0.0.1:8080",
			},
			f.store,
			f.threadsStore,
			f.objects,
			f.mockSub,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
		defer rt2.Close()

		if err := rt2.Recover(ctx); err != nil {
			t.Fatalf("Recover(%s): %v", mode, err)
		}

		select {
		case <-reconnectedOnServer2:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for rt2 reconnect(%s)", mode)
		}

		// Give restorePendingHITL a brief moment to register the recovered waiter, then submit decision/answer!
		time.Sleep(50 * time.Millisecond)
		if mode == "approval" {
			if err := rt2.SubmitApprovalDecision(ctx, chat.ID, "runtime:"+cmd.ID+":call-recover-1", true, "approved post-restart", ""); err != nil {
				t.Fatalf("SubmitApprovalDecision after recover: %v", err)
			}
		} else {
			reqID := runtime.RuntimeEventID("question:" + cmd.ID + ":q-recover-1")
			if err := rt2.AnswerQuestion(ctx, chat.ID, reqID, [][]string{{"staging"}}); err != nil {
				t.Fatalf("AnswerQuestion after recover: %v", err)
			}
		}

		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
		if mode == "approval" && !receivedDecision.Load() {
			t.Fatal("expected reconnected harness to receive ApprovalDecision after recovery")
		}
		if mode == "question" && !receivedAnswer.Load() {
			t.Fatal("expected reconnected harness to receive AskUserResponse after recovery")
		}
	}

	t.Run("approval", func(t *testing.T) { runRecoveryScenario(t, "approval") })
	t.Run("question", func(t *testing.T) { runRecoveryScenario(t, "question") })
}

func TestRecoverResumesQueueDrainAfterRecoveredTurnSettles(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Chat 1: one running turn + one queued turn.
	chat1, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(1): %v", err)
	}
	runID1 := crypto.UUIDv7()
	queuedID1 := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, kind, profile_id)
		VALUES
		  ($1::uuid, $3::uuid, $4::uuid, $5::uuid, '{"content":"recovered turn 1"}'::jsonb, '{"user_message":"recovered turn 1"}'::jsonb, 'running', $6, $1, 'user_message', $7::uuid),
		  ($2::uuid, $3::uuid, $4::uuid, $5::uuid, '{"content":"queued turn 2"}'::jsonb, '{"user_message":"queued turn 2"}'::jsonb, 'pending', $8, $2, 'user_message', $7::uuid)
	`, runID1, queuedID1, f.orgID, f.alice.ID, chat1.ID, "runtime:"+runID1, f.profile.ID, "runtime:"+queuedID1); err != nil {
		t.Fatalf("seed chat1 commands: %v", err)
	}

	// Chat 2: one running turn with stop_requested=true (early-return path!) + one pending turn.
	chat2, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(2): %v", err)
	}
	runID2 := crypto.UUIDv7()
	queuedID2 := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, stop_requested, invocation_id, runtime_run_id, kind, profile_id)
		VALUES
		  ($1::uuid, $3::uuid, $4::uuid, $5::uuid, '{"content":"stopped turn"}'::jsonb, '{"user_message":"stopped turn"}'::jsonb, 'running', true, $6, $1, 'user_message', $7::uuid),
		  ($2::uuid, $3::uuid, $4::uuid, $5::uuid, '{"content":"queued after stop"}'::jsonb, '{"user_message":"queued after stop"}'::jsonb, 'pending', false, $8, $2, 'user_message', $7::uuid)
	`, runID2, queuedID2, f.orgID, f.alice.ID, chat2.ID, "runtime:"+runID2, f.profile.ID, "runtime:"+queuedID2); err != nil {
		t.Fatalf("seed chat2 commands: %v", err)
	}

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "done:" + st.GetUserText(),
				},
			},
		})
	}

	if err := f.rt.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// Both recovered turns AND both queued turns must settle cleanly!
	waitForTurnStatus(t, f.threadsStore, runID1, chat1.ID, "completed")
	waitForTurnStatus(t, f.threadsStore, queuedID1, chat1.ID, "completed")
	waitForTurnStatus(t, f.threadsStore, runID2, chat2.ID, "cancelled")
	waitForTurnStatus(t, f.threadsStore, queuedID2, chat2.ID, "completed")
}

func TestHarnessUpdateScopedToAuthenticatedOrg(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Seed a global built-in harness (org_id IS NULL).
	globalRows, err := f.store.EnsureBuiltinHarnesses(ctx, nil, []runtime.HarnessRow{{
		Slug:     "global-builtin-scoped-test",
		Label:    "Global Builtin",
		ImageRef: testHarnessImage,
	}})
	if err != nil || len(globalRows) == 0 {
		t.Fatalf("seed global harness: %v", err)
	}
	globalHarness := globalRows[0]

	// Seed a second organization and its own org-scoped harness.
	orgBID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Other Org')`, orgBID); err != nil {
		t.Fatalf("insert orgB: %v", err)
	}
	otherHarness, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &orgBID,
		Slug:     "other-org-harness",
		Label:    "Other Org Harness",
		ImageRef: testHarnessImage,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("seed other org harness: %v", err)
	}

	// Seed own org harness.
	ownOrgID := f.orgID
	ownHarness, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &ownOrgID,
		Slug:     "own-org-harness",
		Label:    "Own Org Harness",
		ImageRef: testHarnessImage,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("seed own org harness: %v", err)
	}

	// Wire HTTP handler authenticated as f.orgID admin.
	mux := http.NewServeMux()
	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.admin)))
		})
	}
	h.RegisterRoutes(mux, authMW, authMW)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	altImage := "registry.example.com/guild/harness@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	putHarness := func(id, slug, label, imageRef string) *http.Response {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"slug":      slug,
			"label":     label,
			"image_ref": imageRef,
			"enabled":   true,
		})
		req, err := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/org/harnesses/"+id, bytes.NewReader(b))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT harness: %v", err)
		}
		return resp
	}

	// 1. Updating global built-in harness MUST fail (403) and leave DB row unchanged.
	resp := putHarness(globalHarness.ID, globalHarness.Slug, "Hijacked Global", altImage)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 updating global built-in harness, got %d", resp.StatusCode)
	}
	reloadedGlobal, err := f.store.GetHarnessByID(ctx, globalHarness.ID)
	if err != nil || reloadedGlobal.Label != "Global Builtin" || reloadedGlobal.ImageRef != testHarnessImage {
		t.Fatalf("global harness mutated unexpectedly: %+v err=%v", reloadedGlobal, err)
	}

	// 2. Updating another org's harness MUST fail (404) and leave DB row unchanged.
	resp = putHarness(otherHarness.ID, otherHarness.Slug, "Hijacked Other Org", altImage)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 updating another org's harness, got %d", resp.StatusCode)
	}
	reloadedOther, err := f.store.GetHarnessByID(ctx, otherHarness.ID)
	if err != nil || reloadedOther.Label != "Other Org Harness" || reloadedOther.ImageRef != testHarnessImage {
		t.Fatalf("other org harness mutated unexpectedly: %+v err=%v", reloadedOther, err)
	}

	// 3. Direct store UpsertHarness scoped to ownOrgID also rejects global and cross-org IDs.
	if _, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		ID:       globalHarness.ID,
		OrgID:    &ownOrgID,
		Slug:     globalHarness.Slug,
		Label:    "Store Hijack Global",
		ImageRef: altImage,
		Enabled:  true,
	}); err == nil {
		t.Fatal("expected store UpsertHarness to reject updating global harness with org scope")
	}
	if _, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		ID:       otherHarness.ID,
		OrgID:    &ownOrgID,
		Slug:     otherHarness.Slug,
		Label:    "Store Hijack Other",
		ImageRef: altImage,
		Enabled:  true,
	}); err == nil {
		t.Fatal("expected store UpsertHarness to reject updating another org's harness")
	}

	// 4. Updating own org's harness succeeds (200) and updates image_ref & label.
	resp = putHarness(ownHarness.ID, ownHarness.Slug, "Own Org Updated", altImage)
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("expected 200 updating own org harness, got %d: %s", resp.StatusCode, string(b))
	}
	var updated runtime.HarnessRow
	_ = json.NewDecoder(resp.Body).Decode(&updated)
	resp.Body.Close()
	if updated.Label != "Own Org Updated" || updated.ImageRef != altImage {
		t.Fatalf("unexpected updated own harness: %+v", updated)
	}
}

func TestMemberProfilesEndpointRedactsHookCredentials(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	_, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           f.orgID,
		Slug:            "secret-hook-profile",
		Label:           "Secret Hook Profile",
		Description:     "Visible to members",
		HarnessID:       f.harness.ID,
		ModelRoute:      "gpt-5",
		SystemPrompt:    "CONFIDENTIAL-SYSTEM-INSTRUCTIONS",
		AvailableInWork: true,
		HooksConfig: &runtime.HooksConfig{
			Hooks: []runtime.LifecycleHook{{
				ID:       "auth-hook",
				Event:    runtime.HookEventBeforeTurn,
				MCPURL:   "https://hooks.internal.example/before",
				ToolName: "before_turn_context",
				Headers:  map[string]string{"Authorization": "Bearer super-secret-hook-token", "X-API-Key": "sk-hook-secret-123"},
				PrincipalHeaders: map[string]string{
					"X-Guild-Email": "{{user.email}}",
				},
			}},
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	mux := http.NewServeMux()
	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	var currentCaller atomic.Value
	currentCaller.Store(f.alice)
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := currentCaller.Load().(*auth.User)
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	h.RegisterRoutes(mux, authMW, authMW)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// 1. Member GET /api/v1/profiles returns safe metadata and NEVER leaks hooks_config, headers, or system_prompt.
	resp, err := http.Get(srv.URL + "/api/v1/profiles")
	if err != nil {
		t.Fatalf("GET /api/v1/profiles: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/profiles status=%d body=%s", resp.StatusCode, string(bodyBytes))
	}
	bodyStr := string(bodyBytes)
	for _, forbidden := range []string{
		"hooks_config",
		"super-secret-hook-token",
		"sk-hook-secret-123",
		"X-API-Key",
		"Authorization",
		"hooks.internal.example",
		"CONFIDENTIAL-SYSTEM-INSTRUCTIONS",
		"system_prompt",
	} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("member GET /api/v1/profiles leaked %q in body: %s", forbidden, bodyStr)
		}
	}
	var parsed struct {
		Profiles []runtime.MemberProfileView `json:"profiles"`
	}
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		t.Fatalf("decode member profiles: %v", err)
	}
	found := false
	for _, p := range parsed.Profiles {
		if p.Slug == "secret-hook-profile" && p.Label == "Secret Hook Profile" && p.ModelRoute == "gpt-5" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected secret-hook-profile safe metadata in GET /api/v1/profiles, got %+v", parsed.Profiles)
	}

	// 2. Admin GET /api/v1/org/profiles continues returning full ProfileRow including hooks_config.
	currentCaller.Store(f.admin)
	adminResp, err := http.Get(srv.URL + "/api/v1/org/profiles")
	if err != nil {
		t.Fatalf("GET /api/v1/org/profiles: %v", err)
	}
	adminBytes, _ := io.ReadAll(adminResp.Body)
	adminResp.Body.Close()
	if adminResp.StatusCode != http.StatusOK || !strings.Contains(string(adminBytes), "hooks_config") {
		t.Fatalf("expected admin GET /api/v1/org/profiles to include hooks_config, status=%d body=%s", adminResp.StatusCode, string(adminBytes))
	}
}

func TestNestedSubagentSpawnsCountAgainstParentTurnQuota(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 2,
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	var (
		grandchild1Accepted atomic.Bool
		grandchild2Rejected atomic.Bool
		grandchild2Err      atomic.Value
		child2Rejected      atomic.Bool
		child2Err           atomic.Value
	)

	recvSpawned := func(stream harnesspb.HarnessService_RunTurnServer) *harnesspb.SubagentSpawned {
		for {
			cf, err := stream.Recv()
			if err != nil {
				t.Fatalf("stream.Recv waiting SubagentSpawned: %v", err)
			}
			if sp := cf.GetSubagentSpawned(); sp != nil {
				return sp
			}
		}
	}
	recvUpdate := func(stream harnesspb.HarnessService_RunTurnServer, subID string) *harnesspb.SubagentUpdate {
		for {
			cf, err := stream.Recv()
			if err != nil {
				t.Fatalf("stream.Recv waiting SubagentUpdate(%s): %v", subID, err)
			}
			if up := cf.GetSubagentUpdate(); up != nil && up.GetSubagentRunId() == subID {
				return up
			}
		}
	}

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		turnID := st.GetTurnId()
		switch st.GetUserText() {
		case "root quota test":
			// 1. Root spawns Child 1 (1/2 of turn quota).
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "spawn-child-1",
						Role:      "Child 1",
						Prompt:    "child-1 work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			sp1 := recvSpawned(stream)
			if !sp1.GetAccepted() {
				return fmt.Errorf("expected child 1 accepted, got %q", sp1.GetErrorMessage())
			}
			_ = recvUpdate(stream, sp1.GetSubagentRunId())

			// 4. After Child 1 + Grandchild 1 finished (2/2 total), Root trying to spawn Child 2 MUST be rejected!
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "spawn-child-2",
						Role:      "Child 2",
						Prompt:    "child-2 work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			sp2 := recvSpawned(stream)
			if !sp2.GetAccepted() {
				child2Rejected.Store(true)
				child2Err.Store(sp2.GetErrorMessage())
			}

			return stream.Send(&harnesspb.ServerFrame{
				Seq:    3,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "root done",
					},
				},
			})

		case "child-1 work":
			// 2. Child 1 spawns Grandchild 1 (2/2 of root turn quota) -> accepted.
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "spawn-grandchild-1",
						Role:      "Grandchild 1",
						Prompt:    "grandchild-1 work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			g1 := recvSpawned(stream)
			if g1.GetAccepted() {
				grandchild1Accepted.Store(true)
				_ = recvUpdate(stream, g1.GetSubagentRunId())
			}

			// 3. Grandchild 1 is complete (activeCount < max_concurrent), now Child 1 tries to spawn Grandchild 2 -> MUST be rejected!
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "spawn-grandchild-2",
						Role:      "Grandchild 2",
						Prompt:    "grandchild-2 work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			g2 := recvSpawned(stream)
			if !g2.GetAccepted() {
				grandchild2Rejected.Store(true)
				grandchild2Err.Store(g2.GetErrorMessage())
			}

			return stream.Send(&harnesspb.ServerFrame{
				Seq:    3,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "child-1 done",
					},
				},
			})

		default:
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "leaf done",
					},
				},
			})
		}
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "root quota test",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	if !grandchild1Accepted.Load() {
		t.Fatal("expected Grandchild 1 (2nd spawn of turn) to be accepted")
	}
	if !grandchild2Rejected.Load() {
		t.Fatal("expected Grandchild 2 (3rd spawn of turn) to be rejected against max_total_per_turn=2")
	}
	if msg, _ := grandchild2Err.Load().(string); !strings.Contains(msg, "max_total_per_turn") {
		t.Fatalf("expected max_total_per_turn error for Grandchild 2, got %q", msg)
	}
	if !child2Rejected.Load() {
		t.Fatal("expected Child 2 (after Child 1 + Grandchild 1 used quota=2) to be rejected")
	}
	if msg, _ := child2Err.Load().(string); !strings.Contains(msg, "max_total_per_turn") {
		t.Fatalf("expected max_total_per_turn error for Child 2, got %q", msg)
	}
}

func TestEnsureThreadActorReplacesActorWhenEgressPolicyChanges(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.EgressProfile = runtime.EgressProfileConfig{
		HTTPSAllowlist: []string{"api.example.com", "stale.example.com"},
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(initial egress): %v", err)
	}

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "ok:" + st.GetUserText(),
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	runTurn := func(text string) (string, string) {
		t.Helper()
		cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   text,
		})
		if err != nil {
			t.Fatalf("Submit(%s): %v", text, err)
		}
		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
		cb, err := f.store.GetChatBinding(ctx, chat.ID)
		if err != nil || cb.ActiveActorUID == nil || cb.ActiveActorName == nil {
			t.Fatalf("GetChatBinding(%s): %+v err=%v", text, cb, err)
		}
		return *cb.ActiveActorUID, *cb.ActiveActorName
	}

	egressHosts := func(actorName string) []string {
		pol := f.mockSub.EgressPolicy("guild", actorName)
		if pol == nil {
			return nil
		}
		var out []string
		for _, r := range pol.GetRules() {
			if h := r.GetHttps(); h != nil {
				out = append(out, h.GetHostnames()...)
			}
		}
		return out
	}
	hasHost := func(hosts []string, want string) bool {
		for _, h := range hosts {
			if h == want {
				return true
			}
		}
		return false
	}

	// Turn 1: actor provisioned with both api.example.com and stale.example.com.
	uid1, name1 := runTurn("turn 1")
	hosts1 := egressHosts(name1)
	if !hasHost(hosts1, "api.example.com") || !hasHost(hosts1, "stale.example.com") {
		t.Fatalf("expected turn 1 actor egress to include api.example.com and stale.example.com, got %v", hosts1)
	}

	// Admin removes stale.example.com from profile's HTTPS allowlist.
	prof.EgressProfile.HTTPSAllowlist = []string{"api.example.com"}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(restricted egress): %v", err)
	}

	// Turn 2: ensureThreadActor MUST replace the actor with the new restricted egress policy!
	uid2, name2 := runTurn("turn 2")
	if uid2 == uid1 || name2 == name1 {
		t.Fatalf("expected thread actor to be replaced after egress policy change, still got uid=%s name=%s", uid2, name2)
	}
	if _, err := f.mockSub.GetActor(ctx, "guild", name1); err == nil {
		t.Fatalf("expected stale actor %s to be deleted", name1)
	}
	hosts2 := egressHosts(name2)
	if !hasHost(hosts2, "api.example.com") || hasHost(hosts2, "stale.example.com") {
		t.Fatalf("expected replacement actor egress to contain only api.example.com, got %v", hosts2)
	}

	// Turn 3: unchanged egress policy MUST reuse actor 2 (no unnecessary churn).
	uid3, name3 := runTurn("turn 3")
	if uid3 != uid2 || name3 != name2 {
		t.Fatalf("expected actor reuse when egress policy is unchanged, got uid=%s/%s name=%s/%s", uid2, uid3, name2, name3)
	}
}

func TestRecoverDeliversOrphanedSubagentFailureToWaitingParent(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 4,
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	childStarted := make(chan struct{})
	parentSpawnedSubID := make(chan string, 1)
	var parentStreamCount atomic.Int32
	var receivedRecoveredUpdate atomic.Bool
	var receivedUpdateStatus atomic.Int32

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		turnID := st.GetTurnId()
		if st.GetUserText() == "child-orphan-work" {
			select {
			case <-childStarted:
			default:
				close(childStarted)
			}
			// Simulate child running until rt1 crashes.
			<-stream.Context().Done()
			return stream.Context().Err()
		}

		// Parent turn: first connection spawns sync child and waits; on server restart
		// the surviving harness reconnects with resume_after_seq > 1 and waits for SubagentUpdate!
		attempt := parentStreamCount.Add(1)
		if attempt == 1 {
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "spawn-orphan-1",
						Role:      "Orphan Worker",
						Prompt:    "child-orphan-work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				cf, err := stream.Recv()
				if err != nil {
					return err
				}
				if sp := cf.GetSubagentSpawned(); sp != nil && sp.GetAccepted() {
					select {
					case parentSpawnedSubID <- sp.GetSubagentRunId():
					default:
					}
					break
				}
			}
			// Wait until rt1 crashes (closing stream context).
			<-stream.Context().Done()
			return stream.Context().Err()
		}

		// Attempt 2 (reconnected from rt2.Recover): wait for terminal failed SubagentUpdate!
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if upd := cf.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
				receivedRecoveredUpdate.Store(true)
				receivedUpdateStatus.Store(int32(upd.GetStatus()))
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: turnID,
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
							FinalText: "recovered after child failure: " + upd.GetErrorMessage(),
						},
					},
				})
			}
		}
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "parent waiting on sync child",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	var subID string
	select {
	case subID = <-parentSpawnedSubID:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for parent SubagentSpawned")
	}
	select {
	case <-childStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child subagent to start")
	}

	// Simulate abrupt server restart (SIGKILL): shut down rt1 and restore parent & child DB rows
	// to their pre-crash 'running' state with delivered_at = NULL.
	_ = f.rt.Close()
	if _, err := f.pool.Exec(ctx, `
		UPDATE turn_commands SET status = 'running', finished_at = NULL
		WHERE id = $1::uuid OR subagent_run_id = $2::uuid
	`, cmd.ID, subID); err != nil {
		t.Fatalf("restore running turn_commands: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `
		UPDATE subagent_runs
		SET status = 'running', completed_at = NULL, delivered_at = NULL, error_text = NULL
		WHERE id = $1::uuid
	`, subID); err != nil {
		t.Fatalf("restore running subagent_run: %v", err)
	}

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:       "guild",
			GatewayBaseURL: "http://guild-gateway.guild.svc/v1",
			GatewayMCPURL:  "http://guild-gateway.guild.svc/mcp",
			SelfBaseURL:    "http://guild-server.guild.svc:8080",
		},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })

	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("rt2.Recover: %v", err)
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
	if !receivedRecoveredUpdate.Load() {
		t.Fatal("expected reconnected parent harness to receive terminal SubagentUpdate for orphaned child")
	}
	if harnesspb.SubagentStatus(receivedUpdateStatus.Load()) != harnesspb.SubagentStatus_SUBAGENT_STATUS_FAILED {
		t.Fatalf("expected SUBAGENT_STATUS_FAILED, got %v", harnesspb.SubagentStatus(receivedUpdateStatus.Load()))
	}
	subRow, err := f.store.GetSubagentRun(ctx, subID)
	if err != nil || subRow.Status != "failed" || subRow.DeliveredAt == nil {
		t.Fatalf("expected subagent_run failed & delivered_at set, got %+v err=%v", subRow, err)
	}
}

func TestRunControlsTargetRequestedCommandNotThread(t *testing.T) {
	f := setupRuntimeTest(t)

	mux := http.NewServeMux()
	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	h.RegisterRoutes(mux, authMW, authMW)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	doJSON := func(method, path string, body any) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	runAStarted := make(chan struct{})
	runASteerCh := make(chan string, 4)
	var runACancelled atomic.Bool

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		turnID := st.GetTurnId()
		if st.GetUserText() == "run-c-fast" {
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "run C done",
					},
				},
			})
		}
		if st.GetUserText() == "run-a-active" {
			close(runAStarted)
			for {
				cf, err := stream.Recv()
				if err != nil {
					return err
				}
				if steer := cf.GetSteerTurn(); steer != nil {
					runASteerCh <- steer.GetText()
				}
				if cf.GetCancelTurn() != nil {
					runACancelled.Store(true)
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: turnID,
						Event: &harnesspb.ServerFrame_TurnCompleted{
							TurnCompleted: &harnesspb.TurnCompleted{
								Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
							},
						},
					})
				}
			}
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "unexpected run executed",
				},
			},
		})
	}

	createRun := func(threadID, text string) (string, string) {
		t.Helper()
		payload := map[string]any{
			"profile": f.profile.Slug,
			"input":   map[string]any{"text": text},
			"stream":  false,
		}
		if threadID != "" {
			payload["thread_id"] = threadID
		}
		resp := doJSON(http.MethodPost, "/api/v1/runs", payload)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST /api/v1/runs(%s): status=%d body=%s", text, resp.StatusCode, string(b))
		}
		var out struct {
			RunID    string `json:"run_id"`
			ThreadID string `json:"thread_id"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.RunID, out.ThreadID
	}

	// 1. Run C completes first on threadID.
	runC, threadID := createRun("", "run-c-fast")
	waitForTurnStatus(t, f.threadsStore, runC, threadID, "completed")

	// 2. Run A starts and blocks active on threadID.
	runA, _ := createRun(threadID, "run-a-active")
	select {
	case <-runAStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Run A to start")
	}

	// 3. Run B is queued behind Run A on the same threadID.
	runB, _ := createRun(threadID, "run-b-queued")

	// 4. Steering queued Run B or completed Run C MUST return 409 Conflict without steering Run A.
	for _, nonActive := range []string{runB, runC} {
		resp := doJSON(http.MethodPost, "/api/v1/runs/"+nonActive+"/steer", map[string]any{"text": "wrong steer"})
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("expected 409 steering non-active run %s, got %d", nonActive, resp.StatusCode)
		}
	}

	// 5. Cancelling queued Run B withdraws ONLY Run B — Run A remains running!
	resp := doJSON(http.MethodPost, "/api/v1/runs/"+runB+"/cancel", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 cancelling queued Run B, got %d", resp.StatusCode)
	}
	waitForTurnStatus(t, f.threadsStore, runB, threadID, "cancelled")
	if runACancelled.Load() {
		t.Fatal("cancelling queued Run B must NOT cancel active Run A")
	}

	// 6. Cancelling already-completed Run C is a no-op and does NOT stop Run A!
	resp = doJSON(http.MethodPost, "/api/v1/runs/"+runC+"/cancel", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 cancelling completed Run C, got %d", resp.StatusCode)
	}
	if runACancelled.Load() {
		t.Fatal("cancelling completed Run C must NOT cancel active Run A")
	}

	// 7. Steering active Run A succeeds and delivers exact steer text to Run A!
	resp = doJSON(http.MethodPost, "/api/v1/runs/"+runA+"/steer", map[string]any{"text": "focus on run A"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 steering active Run A, got %d", resp.StatusCode)
	}
	select {
	case got := <-runASteerCh:
		if got != "focus on run A" {
			t.Fatalf("unexpected steer text delivered to Run A: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run A to receive steer")
	}

	// 8. Cancelling active Run A cancels Run A cleanly!
	resp = doJSON(http.MethodPost, "/api/v1/runs/"+runA+"/cancel", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 cancelling active Run A, got %d", resp.StatusCode)
	}
	waitForTurnStatus(t, f.threadsStore, runA, threadID, "cancelled")
	if !runACancelled.Load() {
		t.Fatal("expected active Run A harness to receive CancelTurn")
	}
}

func TestSubmitTurnAuthorizesDefaultAndBoundProfileRoles(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Seed Bob in the same org without the "eng" OIDC role.
	bobID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, display_name, role, identity_type, oidc_issuer, oidc_subject, oidc_roles)
		VALUES ($1::uuid, $2::uuid, 'bob-unauth@example.com', '', 'Bob Unauth', 'member', 'oidc', 'https://idp.example.com', 'sub-bob-unauth', '{}')
	`, bobID, f.orgID); err != nil {
		t.Fatalf("insert bob: %v", err)
	}
	bobUser := &auth.User{
		ID:        bobID,
		OrgID:     f.orgID,
		Email:     "bob-unauth@example.com",
		Role:      "member",
		OIDCRoles: []string{},
	}

	// Create an existing thread for Bob while default profile is open.
	bobChat, err := f.threadsStore.CreateChat(ctx, f.orgID, bobID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(bob): %v", err)
	}

	// Now tighten the org's default thread profile to require OIDC role "eng".
	prof := *f.profile
	prof.AllowedRoles = []string{"eng"}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(restrict default): %v", err)
	}

	// 1. Direct Runtime.Submit as Bob MUST fail with 403 Forbidden.
	bobCtx := auth.WithUser(ctx, bobUser)
	_, err = f.rt.Submit(bobCtx, f.orgID, bobID, bobChat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Should be rejected",
	})
	var tErr *threads.APIError
	if !errors.As(err, &tErr) || tErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 threads.APIError for unauthorized Bob, got %v", err)
	}

	// 2. Also verify via HTTP POST /api/v1/threads/{id}/turns -> 403 Forbidden.
	tHandler := threads.NewHandler(f.threadsStore, f.objects, nil, f.rt, nil)
	mux := http.NewServeMux()
	tHandler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), bobUser)))
		})
	})
	body, _ := json.Marshal(map[string]any{"content": "Try turn via HTTP"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+bobChat.ID+"/turns", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 from POST /api/v1/threads/{id}/turns, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Alice (with OIDC role "eng") succeeds on the same restricted default profile!
	aliceChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(alice): %v", err)
	}
	cmd, err := f.rt.Submit(auth.WithUser(ctx, f.alice), f.orgID, f.alice.ID, aliceChat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Authorized alice turn",
	})
	if err != nil {
		t.Fatalf("expected authorized Alice submit to succeed, got %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, aliceChat.ID, "completed")
}

func TestRunStreamHubRollingBufferRetainsRecentApprovalAndTerminalEvents(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Emit >4200 text_delta frames + an early approval_request + terminal TurnCompleted on a headless run.
	const preApprovalDeltas = 100
	const postApprovalDeltas = 4200

	approvalReleased := make(chan struct{})
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		turnID := first.GetStartTurn().GetTurnId()
		var seq uint64
		for i := 0; i < preApprovalDeltas; i++ {
			seq++
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    seq,
				TurnId: turnID,
				Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{Delta: fmt.Sprintf("pre-%d ", i)}},
			}); err != nil {
				return err
			}
		}
		seq++
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    seq,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "appr-rolling-1",
					CallId:        "call-rolling-1",
					ToolName:      "write_file",
					ArgumentsJson: `{"path":"a.txt"}`,
				},
			},
		}); err != nil {
			return err
		}
		// Wait for approval decision so approval_request was published BEFORE the 4200 trailing deltas!
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if cf.GetApprovalDecision() != nil {
				close(approvalReleased)
				break
			}
		}
		for i := 0; i < postApprovalDeltas; i++ {
			seq++
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    seq,
				TurnId: turnID,
				Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{Delta: fmt.Sprintf("tail-%d ", i)}},
			}); err != nil {
				return err
			}
		}
		seq++
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    seq,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "all done after 4300 deltas",
				},
			},
		})
	}

	cmd, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, "", f.profile.Slug, "long stream test", nil, false, nil, &runtime.PrincipalInfo{
		OrgID:         f.orgID,
		UserID:        f.alice.ID,
		PrincipalKind: "human",
		Email:         f.alice.Email,
		Role:          "member",
		OIDCRoles:     []string{"eng"},
	})
	if err != nil {
		t.Fatalf("SubmitHeadlessRun: %v", err)
	}

	// Wait for the approval request to arrive, then approve so the 4200 trailing deltas flood the buffer.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.rt.LiveBuffers(cmd.ChatID).Phase == "waiting_approval" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.rt.SubmitApprovalDecision(ctx, cmd.ChatID, "runtime:"+cmd.ID+":call-rolling-1", true, "ok", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision: %v", err)
	}
	<-approvalReleased
	waitForTurnStatus(t, f.threadsStore, cmd.ID, cmd.ChatID, "completed")

	// Late/reconnecting subscriber with afterSeq=0 MUST see:
	// 1. a "resync" notice (since early text deltas were evicted),
	// 2. the pinned "approval_request" event,
	// 3. the latest text_delta tail ("tail-4199 "),
	// 4. the terminal "completed" event!
	backlog, _, unsub, _ := f.rt.SubscribeRunEvents(cmd.ID, 0)
	defer unsub()

	var sawResync, sawApproval, sawLastTail, sawCompleted bool
	for _, ev := range backlog {
		switch ev.Event {
		case "resync":
			sawResync = true
		case "approval_request":
			sawApproval = true
		case "text_delta":
			if ev.Data["delta"] == fmt.Sprintf("tail-%d ", postApprovalDeltas-1) {
				sawLastTail = true
			}
		case "completed", "run_completed":
			sawCompleted = true
		}
	}
	if !sawResync {
		t.Fatalf("expected resync gap event after >4096 events, backlog len=%d", len(backlog))
	}
	if !sawApproval {
		t.Fatalf("expected pinned approval_request event to survive rolling eviction")
	}
	if !sawLastTail {
		t.Fatalf("expected newest tail text_delta event to be retained in rolling buffer")
	}
	if !sawCompleted {
		t.Fatalf("expected terminal completed event to be retained in rolling buffer")
	}
}

func TestIncludeAppToolsAndIncludeHistoryToolsIndependent(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	cases := []struct {
		name         string
		history      *bool
		apps         *bool
		wantAttached bool
		wantURL      string
	}{
		{
			name:         "both_true",
			history:      boolPtr(true),
			apps:         boolPtr(true),
			wantAttached: true,
			wantURL:      "http://guild-server.guild.svc:8080/api/v1/internal/guild-tools",
		},
		{
			name:         "history_true_apps_false",
			history:      boolPtr(true),
			apps:         boolPtr(false),
			wantAttached: true,
			wantURL:      "http://guild-server.guild.svc:8080/api/v1/internal/guild-tools?apps=0",
		},
		{
			name:         "history_false_apps_true",
			history:      boolPtr(false),
			apps:         boolPtr(true),
			wantAttached: true,
			wantURL:      "http://guild-server.guild.svc:8080/api/v1/internal/guild-tools?history=0",
		},
		{
			name:         "both_false",
			history:      boolPtr(false),
			apps:         boolPtr(false),
			wantAttached: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupRuntimeTest(t)
			ctx := context.Background()

			// Recreate runtime with GuildToolsMCPURL explicitly set.
			_ = f.rt.Close()
			rt := runtime.NewRuntime(
				runtime.RuntimeConfig{
					Atespace:         "guild",
					GatewayBaseURL:   "http://guild-gateway.guild.svc/v1",
					GatewayMCPURL:    "http://guild-gateway.guild.svc/mcp",
					SelfBaseURL:      "http://guild-server.guild.svc:8080",
					GuildToolsMCPURL: "http://guild-server.guild.svc:8080/api/v1/internal/guild-tools",
				},
				f.store,
				f.threadsStore,
				f.objects,
				f.mockSub,
				runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			)
			t.Cleanup(func() { _ = rt.Close() })

			prof := *f.profile
			prof.MCPPolicy.IncludeGuildHistoryTools = tc.history
			prof.MCPPolicy.IncludeAppTools = tc.apps
			if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
				t.Fatalf("UpsertProfile: %v", err)
			}

			chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
			if err != nil {
				t.Fatalf("CreateChat: %v", err)
			}
			cmd, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
				MessageID: crypto.UUIDv7(),
				Content:   "check guild-tools policy " + tc.name,
			})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

			f.harnessSrv.mu.Lock()
			var lastCfg *harnesspb.ConfigureSessionRequest
			if len(f.harnessSrv.configs) > 0 {
				lastCfg = f.harnessSrv.configs[len(f.harnessSrv.configs)-1]
			}
			f.harnessSrv.mu.Unlock()
			if lastCfg == nil {
				t.Fatal("expected ConfigureSessionRequest to be sent")
			}

			var gotGuildTools *harnesspb.McpServerConfig
			for _, srv := range lastCfg.GetMcpServers() {
				if srv.GetName() == "guild-tools" {
					gotGuildTools = srv
				}
			}
			if tc.wantAttached {
				if gotGuildTools == nil {
					t.Fatalf("expected guild-tools MCP server to be attached for %s", tc.name)
				}
				if gotGuildTools.GetUrl() != tc.wantURL {
					t.Fatalf("guild-tools URL = %q, want %q", gotGuildTools.GetUrl(), tc.wantURL)
				}
			} else if gotGuildTools != nil {
				t.Fatalf("expected guild-tools MCP server NOT to be attached for %s, got %+v", tc.name, gotGuildTools)
			}
		})
	}
}

func TestHarnessDiskSnapshotFidelityMapsToRootfs(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Start with default "volumes" fidelity on a thread.
	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 1 volumes",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	cb1, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb1.ActiveActorName == nil {
		t.Fatalf("GetChatBinding(1): %+v err=%v", cb1, err)
	}
	actor1, err := f.mockSub.GetActor(ctx, "guild", *cb1.ActiveActorName)
	if err != nil {
		t.Fatalf("GetActor(1): %v", err)
	}
	tmpl1 := f.mockSub.Template("guild", actor1.TemplateName)
	if tmpl1 == nil || tmpl1.GetSnapshotConfig().GetPreferredFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES {
		t.Fatalf("expected SNAPSHOT_FIDELITY_VOLUMES for volumes harness, got %+v", tmpl1.GetSnapshotConfig())
	}

	// Admin updates harness snapshot_fidelity to "disk" -> must map to SNAPSHOT_FIDELITY_ROOTFS
	// AND replace the existing thread actor with the new template!
	h := *f.harness
	h.SnapshotFidelity = "disk"
	if _, err := f.store.UpsertHarness(ctx, h); err != nil {
		t.Fatalf("UpsertHarness(disk): %v", err)
	}

	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 2 disk",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	cb2, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb2.ActiveActorName == nil {
		t.Fatalf("GetChatBinding(2): %+v err=%v", cb2, err)
	}
	if *cb2.ActiveActorUID == *cb1.ActiveActorUID {
		t.Fatalf("expected thread actor to be replaced when snapshot_fidelity changed to disk, still %s", *cb2.ActiveActorUID)
	}
	actor2, err := f.mockSub.GetActor(ctx, "guild", *cb2.ActiveActorName)
	if err != nil {
		t.Fatalf("GetActor(2): %v", err)
	}
	tmpl2 := f.mockSub.Template("guild", actor2.TemplateName)
	if tmpl2 == nil || tmpl2.GetSnapshotConfig().GetPreferredFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS {
		t.Fatalf("expected SNAPSHOT_FIDELITY_ROOTFS for disk harness, got %+v", tmpl2.GetSnapshotConfig())
	}
}

func TestSubagentAllowlistPatternAwareIntersection(t *testing.T) {
	cases := []struct {
		name           string
		parentAllow    []string
		spawnAllow     []string
		wantAllowed    [][2]string
		wantDenied     [][2]string
		wantDenyAllRaw bool
	}{
		{
			name:        "wildcard_narrowed_to_qualified",
			parentAllow: []string{"docs:*"},
			spawnAllow:  []string{"docs_list_items"},
			wantAllowed: [][2]string{{"docs", "list_items"}},
			wantDenied:  [][2]string{{"docs", "delete_item"}, {"mail", "send"}, {"mail", "list_items"}},
		},
		{
			name:        "wildcard_narrowed_to_raw_tool",
			parentAllow: []string{"docs:*"},
			spawnAllow:  []string{"list_items"},
			wantAllowed: [][2]string{{"docs", "list_items"}},
			wantDenied:  [][2]string{{"mail", "list_items"}, {"docs", "delete_item"}},
		},
		{
			name:        "separator_normalized_match",
			parentAllow: []string{"docs.list_items"},
			spawnAllow:  []string{"docs_list_items"},
			wantAllowed: [][2]string{{"docs", "list_items"}},
			wantDenied:  [][2]string{{"docs", "delete_item"}, {"mail", "list_items"}},
		},
		{
			name:           "disjoint_returns_deny_all",
			parentAllow:    []string{"docs_read"},
			spawnAllow:     []string{"mail_send"},
			wantDenied:     [][2]string{{"docs", "read"}, {"mail", "send"}},
			wantDenyAllRaw: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupRuntimeTest(t)
			ctx := context.Background()

			prof := *f.profile
			prof.MCPPolicy.ToolAllowlist = tc.parentAllow
			prof.SubagentPolicy.Enabled = true
			if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
				t.Fatalf("UpsertProfile: %v", err)
			}

			f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
				st := first.GetStartTurn()
				turnID := st.GetTurnId()
				if st.GetUserText() == "child-work" {
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: turnID,
						Event: &harnesspb.ServerFrame_TurnCompleted{
							TurnCompleted: &harnesspb.TurnCompleted{
								Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
								FinalText: "child ok",
							},
						},
					})
				}
				if err := stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: turnID,
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId:     "req-" + tc.name,
							Role:          "Narrowed Child",
							Prompt:        "child-work",
							Mode:          harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
							ToolAllowlist: tc.spawnAllow,
						},
					},
				}); err != nil {
					return err
				}
				for {
					cf, err := stream.Recv()
					if err != nil {
						return err
					}
					if upd := cf.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
						break
					}
				}
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: turnID,
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
							FinalText: "parent ok",
						},
					},
				})
			}

			chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
			if err != nil {
				t.Fatalf("CreateChat: %v", err)
			}
			cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
				MessageID: crypto.UUIDv7(),
				Content:   "spawn child " + tc.name,
			})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

			subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
			if err != nil || len(subs) != 1 {
				t.Fatalf("ListSubagentRunsByParentChat: %d err=%v", len(subs), err)
			}
			gotAllow := subs[0].ToolAllowlist
			if tc.wantDenyAllRaw {
				if len(gotAllow) != 1 || gotAllow[0] != runtime.DenyAllToolAllowlistSentinel {
					t.Fatalf("expected deny-all sentinel %q, got %v", runtime.DenyAllToolAllowlistSentinel, gotAllow)
				}
			}
			for _, pair := range tc.wantAllowed {
				if !gateway.ToolAllowedByAllowlist(gotAllow, pair[0], pair[1]) {
					t.Fatalf("expected (%s, %s) to be allowed by narrowed allowlist %v", pair[0], pair[1], gotAllow)
				}
			}
			for _, pair := range tc.wantDenied {
				if gateway.ToolAllowedByAllowlist(gotAllow, pair[0], pair[1]) {
					t.Fatalf("expected (%s, %s) to be denied by narrowed allowlist %v", pair[0], pair[1], gotAllow)
				}
			}
		})
	}
}

type fakeTurnAssembler func(ctx context.Context, in runtime.TurnInstructionInput) (string, error)

func (f fakeTurnAssembler) AssembleTurnInstructions(ctx context.Context, in runtime.TurnInstructionInput) (string, error) {
	return f(ctx, in)
}

func TestSubagentReceivesAssembledTurnInstructions(t *testing.T) {
	f := setupRuntimeTest(t, runtime.WithInstructionAssembler(fakeTurnAssembler(
		func(_ context.Context, in runtime.TurnInstructionInput) (string, error) {
			return "# Dynamic Skill Instructions\nTask: " + in.UserText, nil
		},
	)))
	ctx := context.Background()

	var childInstructions atomic.Value
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		turnID := st.GetTurnId()
		if st.GetUserText() == "Audit checkout service" {
			childInstructions.Store(st.GetTurnInstructions())
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "audit complete",
					},
				},
			})
		}
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-inst-1",
					Role:      "Auditor",
					Prompt:    "Audit checkout service",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if upd := cf.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
				break
			}
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "parent done",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Delegate checkout audit",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	got, _ := childInstructions.Load().(string)
	want := "# Dynamic Skill Instructions\nTask: Audit checkout service"
	if !strings.Contains(got, want) {
		t.Fatalf("expected child subagent TurnInstructions to contain %q, got %q", want, got)
	}
	if !strings.Contains(got, "Remembered fact: Alice prefers Go 1.24.") {
		t.Fatalf("expected child subagent TurnInstructions to also include on_session_start recall, got %q", got)
	}
}

func TestReserveSubagentRunAtomicConcurrentQuota(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	rootTurnID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, kind, profile_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{"content":"parent prompt"}'::jsonb, '{"user_message":"parent prompt"}'::jsonb, 'running', $5, $1, 'user_message', $6::uuid)
	`, rootTurnID, f.orgID, f.alice.ID, chat.ID, crypto.UUIDv7(), f.profile.ID); err != nil {
		t.Fatalf("insert root turn_command: %v", err)
	}

	// 1. Concurrent siblings competing for max_concurrent = 1 must strictly allow only 1 reservation.
	const workers = 6
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var quotaErrs atomic.Int32
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			reqID := fmt.Sprintf("conc-req-%d", i)
			pt := rootTurnID
			_, inserted, rerr := f.store.ReserveSubagentRun(ctx, runtime.SubagentRunRow{
				OrgID:        f.orgID,
				ParentChatID: chat.ID,
				ParentTurnID: &pt,
				RequestID:    &reqID,
				Role:         "Worker",
				Prompt:       "work",
				Mode:         "sync",
				Depth:        1,
				Status:       "spawning",
			}, rootTurnID, 1, 10)
			if rerr == nil && inserted {
				succeeded.Add(1)
			} else if rerr != nil && strings.Contains(rerr.Error(), "max_concurrent") {
				quotaErrs.Add(1)
			} else {
				t.Errorf("unexpected reservation outcome: inserted=%v err=%v", inserted, rerr)
			}
		}()
	}
	close(startCh)
	wg.Wait()

	if succeeded.Load() != 1 || quotaErrs.Load() != workers-1 {
		t.Fatalf("max_concurrent=1 race: expected 1 success and %d quota errors, got %d / %d",
			workers-1, succeeded.Load(), quotaErrs.Load())
	}

	// 2. Concurrent siblings competing for max_total_per_turn = 2 (with 1 already created above)
	// must allow strictly 1 more reservation (total 2).
	startCh2 := make(chan struct{})
	var succeeded2 atomic.Int32
	var totalQuotaErrs atomic.Int32
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh2
			reqID := fmt.Sprintf("total-req-%d", i)
			pt := rootTurnID
			_, inserted, rerr := f.store.ReserveSubagentRun(ctx, runtime.SubagentRunRow{
				OrgID:        f.orgID,
				ParentChatID: chat.ID,
				ParentTurnID: &pt,
				RequestID:    &reqID,
				Role:         "Worker",
				Prompt:       "work",
				Mode:         "sync",
				Depth:        1,
				Status:       "spawning",
			}, rootTurnID, 10, 2)
			if rerr == nil && inserted {
				succeeded2.Add(1)
			} else if rerr != nil && strings.Contains(rerr.Error(), "max_total_per_turn") {
				totalQuotaErrs.Add(1)
			} else {
				t.Errorf("unexpected total-turn reservation outcome: inserted=%v err=%v", inserted, rerr)
			}
		}()
	}
	close(startCh2)
	wg.Wait()

	if succeeded2.Load() != 1 || totalQuotaErrs.Load() != workers-1 {
		t.Fatalf("max_total_per_turn=2 race: expected 1 more success and %d quota errors, got %d / %d",
			workers-1, succeeded2.Load(), totalQuotaErrs.Load())
	}
}

func TestSubagentPublishesStagedHostedFiles(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var stagedAttachmentID atomic.Value
	var childChatIDVal atomic.Value
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		turnID := st.GetTurnId()
		if st.GetUserText() == "Generate CSV report only" {
			// Stage a hosted output file for this child turn command, then complete with empty text.
			var cChatID string
			if err := f.pool.QueryRow(ctx, `SELECT chat_id::text FROM turn_commands WHERE id = $1::uuid`, turnID).Scan(&cChatID); err != nil {
				return fmt.Errorf("lookup child chat_id: %w", err)
			}
			childChatIDVal.Store(cChatID)
			attID := crypto.UUIDv7()
			if _, err := f.pool.Exec(ctx, `
				INSERT INTO attachments
				  (id, org_id, chat_id, filename, content_type, size_bytes, object_key, author_kind, author_id, hosted_command_id)
				VALUES ($1::uuid, $2::uuid, $3::uuid, 'report.csv', 'text/csv', 42, 'hosted/report.csv', 'agent', $4::uuid, $5::uuid)
			`, attID, f.orgID, cChatID, f.alice.ID, turnID); err != nil {
				return fmt.Errorf("stage hosted file: %w", err)
			}
			stagedAttachmentID.Store(attID)
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: turnID,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "",
					},
				},
			})
		}

		// Parent spawns sync child subagent.
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-file-1",
					Role:      "Exporter",
					Prompt:    "Generate CSV report only",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if upd := cf.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
				break
			}
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "parent done",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Produce file-only subagent report",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	attID, _ := stagedAttachmentID.Load().(string)
	cChatID, _ := childChatIDVal.Load().(string)
	if attID == "" || cChatID == "" {
		t.Fatalf("expected child subagent to stage file, got attID=%q childChatID=%q", attID, cChatID)
	}

	// Verify attachment is published (event_id populated) and linked to child assistant_message with attachments chip.
	var publishedEventID *string
	if err := f.pool.QueryRow(ctx, `SELECT event_id::text FROM attachments WHERE id = $1::uuid`, attID).Scan(&publishedEventID); err != nil {
		t.Fatalf("query attachment event_id: %v", err)
	}
	if publishedEventID == nil || *publishedEventID == "" {
		t.Fatalf("expected staged child hosted file to be published with non-empty event_id")
	}

	var payloadRaw []byte
	var evType string
	if err := f.pool.QueryRow(ctx, `SELECT type, payload FROM thread_events WHERE id = $1::uuid`, *publishedEventID).Scan(&evType, &payloadRaw); err != nil {
		t.Fatalf("query child assistant_message event: %v", err)
	}
	if evType != "assistant_message" {
		t.Fatalf("expected event type assistant_message, got %q", evType)
	}
	var payload struct {
		Attachments []threads.MessageAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		t.Fatalf("unmarshal assistant_message payload: %v", err)
	}
	if len(payload.Attachments) != 1 || payload.Attachments[0].ID != attID || payload.Attachments[0].Filename != "report.csv" {
		t.Fatalf("expected child assistant_message to include report.csv attachment chip, got %+v", payload.Attachments)
	}
}

func TestManualCompactionConfiguresResumedHarnessBeforeCompact(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var requireConfigure atomic.Bool
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		if cs := first.GetCompactSession(); cs != nil {
			f.harnessSrv.mu.Lock()
			configured := len(f.harnessSrv.configs) > 0
			f.harnessSrv.mu.Unlock()
			if requireConfigure.Load() && !configured {
				return status.Error(codes.FailedPrecondition, "session_not_configured")
			}
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_CompactionCompleted{
					CompactionCompleted: &harnesspb.CompactionCompleted{
						Compacted:    true,
						Summary:      "Compacted after resume",
						TokensBefore: 12000,
						TokensAfter:  1200,
					},
				},
			})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "Compacted after resume",
					},
				},
			})
		}
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "initial reply",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "seed session",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Simulate an actor resume / harness restart where in-memory ConfigureSession state was lost.
	f.harnessSrv.mu.Lock()
	f.harnessSrv.configs = nil
	f.harnessSrv.mu.Unlock()
	requireConfigure.Store(true)

	res, err := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
	if err != nil {
		t.Fatalf("Compact after harness restart failed: %v", err)
	}
	if !res.Compacted || res.Status != "compacted" || res.BeforeTokens == nil || *res.BeforeTokens != 12000 || res.AfterTokens == nil || *res.AfterTokens != 1200 {
		t.Fatalf("unexpected compaction result: %+v", res)
	}

	f.harnessSrv.mu.Lock()
	cfgCount := len(f.harnessSrv.configs)
	f.harnessSrv.mu.Unlock()
	if cfgCount == 0 {
		t.Fatalf("expected Compact to call ConfigureSession before CompactSession")
	}
}

func TestInteractiveApprovalIDsScopedPerTurn(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var turnCount atomic.Int32
	decisionsCh := make(chan *harnesspb.ApprovalDecision, 2)
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		turnID := st.GetTurnId()
		n := turnCount.Add(1)
		// Both turns intentionally reuse the identical raw approval/call ID "call_1".
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "call_1",
					CallId:        "call_1",
					ToolName:      "write_file",
					ArgumentsJson: fmt.Sprintf(`{"path":"file-%d.txt"}`, n),
					Reason:        "needs approval",
				},
			},
		}); err != nil {
			return err
		}
		cf, err := stream.Recv()
		if err != nil {
			return err
		}
		dec := cf.GetApprovalDecision()
		decisionsCh <- dec
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: turnID,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: fmt.Sprintf("turn-%d-approved=%v", n, dec.GetApproved()),
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Turn 1: emits raw approval_id="call_1", approved via its turn-scoped call_id.
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "first edit",
	})
	if err != nil {
		t.Fatalf("Submit turn 1: %v", err)
	}
	scoped1 := "runtime:" + cmd1.ID + ":call_1"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := f.threadsStore.HasApprovalRequest(ctx, chat.ID, scoped1); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := f.rt.SubmitApprovalDecision(ctx, chat.ID, scoped1, true, "allow first", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision turn 1: %v", err)
	}
	dec1 := <-decisionsCh
	if dec1.GetApprovalId() != "call_1" || !dec1.GetApproved() {
		t.Fatalf("unexpected turn 1 decision: %+v", dec1)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	// Turn 2: ALSO emits raw approval_id="call_1". MUST create a fresh approval_request event
	// under "runtime:<cmd2>:call_1" and MUST NOT inherit Turn 1's settled decision.
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "second edit",
	})
	if err != nil {
		t.Fatalf("Submit turn 2: %v", err)
	}
	scoped2 := "runtime:" + cmd2.ID + ":call_1"
	deadline = time.Now().Add(5 * time.Second)
	found2 := false
	for time.Now().Before(deadline) {
		if ok, _ := f.threadsStore.HasApprovalRequest(ctx, chat.ID, scoped2); ok {
			found2 = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !found2 {
		t.Fatalf("expected fresh approval_request for scoped call_id %q", scoped2)
	}
	// Verify Turn 2 is still paused waiting (not auto-decided by Turn 1's approval).
	select {
	case unexpected := <-decisionsCh:
		t.Fatalf("turn 2 should wait for fresh approval, got premature decision %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}
	// Deny Turn 2 explicitly via its own scoped call_id and verify raw "call_1" is sent back.
	if err := f.rt.SubmitApprovalDecision(ctx, chat.ID, scoped2, false, "deny second", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision turn 2: %v", err)
	}
	dec2 := <-decisionsCh
	if dec2.GetApprovalId() != "call_1" || dec2.GetApproved() {
		t.Fatalf("expected turn 2 denial with raw ApprovalId=call_1, got %+v", dec2)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")
}

func TestUsageReconciliationWhenSettlementPrecedesGatewayCommit(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{
					InputTokens:  120,
					OutputTokens: 30,
					Model:        "gpt-5",
				},
			},
		}); err != nil {
			return err
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "streamed reply",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "race test",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	// Turn settles BEFORE gateway's RecordLLMUsageForChat commits — fallback substrate:<cmdID> row is written first.
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	var fallbackCount int
	if err := f.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM usage_events WHERE org_id = $1::uuid AND execution_key = $2
	`, f.orgID, "substrate:"+cmd.ID).Scan(&fallbackCount); err != nil {
		t.Fatalf("query fallback row: %v", err)
	}
	if fallbackCount != 1 {
		t.Fatalf("expected 1 fallback substrate usage row before gateway commit, got %d", fallbackCount)
	}

	// Now gateway commits its authoritative usage row for the same chat after settlement completed.
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	gwStore := gateway.NewStore(f.pool, masterKey)
	inTok, outTok := int64(120), int64(30)
	cost := 0.0025
	if err := gwStore.RecordLLMUsageForChat(ctx, f.orgID, f.alice.ID, chat.ID, "openai", "gpt-5", &inTok, &outTok, nil, nil, &cost); err != nil {
		t.Fatalf("RecordLLMUsageForChat: %v", err)
	}

	// Verify the fallback substrate row was atomically reconciled and ONLY the single gateway row remains.
	var totalRows, gatewayRows int
	var sumIn, sumOut int64
	if err := f.pool.QueryRow(ctx, `
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE source = 'gateway'),
		       COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0)
		FROM usage_events
		WHERE org_id = $1::uuid AND chat_id = $2::uuid
	`, f.orgID, chat.ID).Scan(&totalRows, &gatewayRows, &sumIn, &sumOut); err != nil {
		t.Fatalf("query usage_events totals: %v", err)
	}
	if totalRows != 1 || gatewayRows != 1 || sumIn != 120 || sumOut != 30 {
		t.Fatalf("expected exactly 1 authoritative gateway usage row (120/30), got total=%d gateway=%d in=%d out=%d",
			totalRows, gatewayRows, sumIn, sumOut)
	}
}

func TestIdleSuspensionForPersistentThreadActorsAndRecovery(t *testing.T) {
	f := setupRuntimeTest(t, runtime.WithIdleTimeoutUnit(3*time.Millisecond))
	ctx := context.Background()

	// Configure minimum valid idle timeout (30 units * 3ms = 90ms) on the fixture harness.
	h := *f.harness
	h.IdleTimeoutSeconds = 30
	if _, err := f.store.UpsertHarness(ctx, h); err != nil {
		t.Fatalf("UpsertHarness idle timeout: %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "first turn",
	})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	binding, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || binding.ActiveActorName == nil {
		t.Fatalf("GetChatBinding: %v %+v", err, binding)
	}
	actorName := *binding.ActiveActorName

	// 1. After idle timeout elapses, persistent thread actor MUST be suspended automatically.
	deadline := time.Now().Add(3 * time.Second)
	suspended := false
	for time.Now().Before(deadline) {
		if info, gerr := f.mockSub.GetActor(ctx, "guild", actorName); gerr == nil && info.State == ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			suspended = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !suspended {
		t.Fatalf("expected actor %q to be suspended after idle timeout", actorName)
	}

	// 2. Starting a new turn cancels/resets any pending idle timer so an active turn is never suspended mid-flight.
	turn2Started := make(chan struct{})
	releaseTurn2 := make(chan struct{})
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if st.GetUserText() == "hold active turn" {
			close(turn2Started)
			<-releaseTurn2
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "ok",
				},
			},
		})
	}
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "hold active turn",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	<-turn2Started
	// Wait longer than the 90ms idle timeout while turn 2 is actively executing.
	time.Sleep(160 * time.Millisecond)
	if info, gerr := f.mockSub.GetActor(ctx, "guild", actorName); gerr != nil || info.State != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		t.Fatalf("expected actor %q to remain RUNNING during active turn, got state=%v err=%v", actorName, info, gerr)
	}
	close(releaseTurn2)
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	// Wait for post-turn2 idle suspension.
	deadline = time.Now().Add(3 * time.Second)
	suspended = false
	for time.Now().Before(deadline) {
		if info, gerr := f.mockSub.GetActor(ctx, "guild", actorName); gerr == nil && info.State == ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			suspended = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !suspended {
		t.Fatalf("expected actor %q to be suspended after turn 2 idled", actorName)
	}

	// 3. Recover restores idle suspension deadlines for running persistent thread actors after server restart.
	if _, err := f.mockSub.ResumeActor(ctx, "guild", actorName); err != nil {
		t.Fatalf("ResumeActor: %v", err)
	}
	// Backdate last turn_commands.finished_at so the idle deadline is already elapsed on Recover.
	if _, err := f.pool.Exec(ctx, `UPDATE turn_commands SET finished_at = now() - interval '10 seconds', created_at = now() - interval '10 seconds' WHERE chat_id = $1::uuid`, chat.ID); err != nil {
		t.Fatalf("backdate turn_commands: %v", err)
	}
	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithIdleTimeoutUnit(3*time.Millisecond),
	)
	defer rt2.Close()
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("rt2.Recover: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	suspended = false
	for time.Now().Before(deadline) {
		if info, gerr := f.mockSub.GetActor(ctx, "guild", actorName); gerr == nil && info.State == ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			suspended = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !suspended {
		t.Fatalf("expected Recover to suspend elapsed idle actor %q", actorName)
	}
}

func TestCompactionPublishesStateAndRejectsConcurrentCompaction(t *testing.T) {
	var stateMu sync.Mutex
	var stateTransitions []bool
	var rtRef atomic.Pointer[runtime.Runtime]

	f := setupRuntimeTest(t, runtime.WithThreadStateNotifier(func(_ context.Context, chatID string) {
		if rt := rtRef.Load(); rt != nil {
			stateMu.Lock()
			stateTransitions = append(stateTransitions, rt.IsCompacting(chatID))
			stateMu.Unlock()
		}
	}))
	rtRef.Store(f.rt)
	ctx := context.Background()

	compactStarted := make(chan struct{})
	releaseCompact := make(chan struct{})
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		if cs := first.GetCompactSession(); cs != nil {
			close(compactStarted)
			<-releaseCompact
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_CompactionCompleted{
					CompactionCompleted: &harnesspb.CompactionCompleted{
						Compacted:    true,
						Summary:      "Compacted cleanly",
						TokensBefore: 9000,
						TokensAfter:  900,
					},
				},
			})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "Compacted cleanly",
					},
				},
			})
		}
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "seeded",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "seed actor",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	resCh := make(chan *threads.CompactionResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, cerr := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
		resCh <- res
		errCh <- cerr
	}()

	<-compactStarted

	// While compaction is running: IsCompacting must be true, and concurrent Compact must fail with conflict.
	if !f.rt.IsCompacting(chat.ID) {
		t.Fatalf("expected IsCompacting(%s) == true while compaction is active", chat.ID)
	}
	if _, dupErr := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID); dupErr == nil || !strings.Contains(dupErr.Error(), "already in progress") {
		t.Fatalf("expected compaction_in_progress conflict on concurrent Compact, got %v", dupErr)
	}

	close(releaseCompact)
	res := <-resCh
	if cerr := <-errCh; cerr != nil {
		t.Fatalf("Compact failed: %v", cerr)
	}
	if res == nil || !res.Compacted {
		t.Fatalf("expected Compacted=true, got %+v", res)
	}
	if f.rt.IsCompacting(chat.ID) {
		t.Fatalf("expected IsCompacting(%s) == false after compaction completes", chat.ID)
	}

	stateMu.Lock()
	transitions := append([]bool(nil), stateTransitions...)
	stateMu.Unlock()
	if len(transitions) < 2 || !transitions[0] || transitions[len(transitions)-1] {
		t.Fatalf("expected thread-state notifications [true, false], got %v", transitions)
	}
}

func TestDeliverAsyncSubagentWakeupAtomicRollback(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	subRun, inserted, err := f.store.CreateSubagentRun(ctx, runtime.SubagentRunRow{
		OrgID:        f.orgID,
		ParentChatID: chat.ID,
		Role:         "Analyst",
		Prompt:       "analyze",
		Mode:         "async",
		Depth:        1,
		Status:       "completed",
	})
	if err != nil || !inserted {
		t.Fatalf("CreateSubagentRun: %v inserted=%v", err, inserted)
	}

	// Archive the parent chat so wakeup admission fails with chat_archived.
	if _, err := f.pool.Exec(ctx, `UPDATE chats SET archived_at = now() WHERE id = $1::uuid`, chat.ID); err != nil {
		t.Fatalf("archive chat: %v", err)
	}

	subID := subRun.ID
	wakeupInput := runtime.RuntimeTurnInput{
		CommandID:     runtime.RuntimeEventID("subagent-wakeup:" + subRun.ID),
		OrgID:         f.orgID,
		UserID:        f.alice.ID,
		ChatID:        chat.ID,
		Kind:          "subagent_result",
		SubagentRunID: &subID,
		UserText:      "Async subagent completed",
	}

	// 1. Admission error MUST roll back delivered_at so the wakeup is never silently lost.
	_, delivered, err := f.store.DeliverAsyncSubagentWakeup(ctx, subRun.ID, wakeupInput)
	if err == nil || delivered {
		t.Fatalf("expected archived chat admission error with delivered=false, got delivered=%v err=%v", delivered, err)
	}
	reloaded, err := f.store.GetSubagentRun(ctx, subRun.ID)
	if err != nil {
		t.Fatalf("GetSubagentRun: %v", err)
	}
	if reloaded.DeliveredAt != nil {
		t.Fatalf("expected delivered_at to remain NULL after rolled-back admission, got %v", *reloaded.DeliveredAt)
	}

	// 2. Once parent chat is unarchived, retry commits BOTH delivered_at AND the wakeup turn_command atomically.
	if _, err := f.pool.Exec(ctx, `UPDATE chats SET archived_at = NULL WHERE id = $1::uuid`, chat.ID); err != nil {
		t.Fatalf("unarchive chat: %v", err)
	}
	cmd, delivered, err := f.store.DeliverAsyncSubagentWakeup(ctx, subRun.ID, wakeupInput)
	if err != nil || !delivered || cmd == nil {
		t.Fatalf("expected atomic wakeup delivery to succeed, got cmd=%+v delivered=%v err=%v", cmd, delivered, err)
	}
	reloaded, err = f.store.GetSubagentRun(ctx, subRun.ID)
	if err != nil {
		t.Fatalf("GetSubagentRun after delivery: %v", err)
	}
	if reloaded.DeliveredAt == nil {
		t.Fatalf("expected delivered_at to be populated after atomic wakeup commit")
	}

	// 3. Duplicate delivery attempt is idempotently ignored.
	_, deliveredAgain, err := f.store.DeliverAsyncSubagentWakeup(ctx, subRun.ID, wakeupInput)
	if err != nil || deliveredAgain {
		t.Fatalf("expected duplicate delivery to return delivered=false err=nil, got delivered=%v err=%v", deliveredAgain, err)
	}
}

func TestTerminalCursorAdvancedAtomicallyOnSettlementAndRecoveryReplaysTerminal(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Seed a thread with an active persistent actor by running turn 0 first.
	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	seedCmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "seed actor",
	})
	if err != nil {
		t.Fatalf("Submit seed: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, seedCmd.ID, chat.ID, "completed")

	// Verify seedCmd's last_harness_seq was advanced to TurnCompleted's seq (2) atomically at settlement.
	var seedSeq int64
	if err := f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, seedCmd.ID).Scan(&seedSeq); err != nil {
		t.Fatalf("query seed last_harness_seq: %v", err)
	}
	if seedSeq != 2 {
		t.Fatalf("expected settled seed turn last_harness_seq=2, got %d", seedSeq)
	}

	// Now simulate a crash right after receiving TurnCompleted (seq=3) and BEFORE settleTurnWithStart committed:
	// turn_commands is still 'running' with last_harness_seq = 2 (the pre-terminal cursor, NOT 3!).
	crashTurnID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, kind, profile_id, last_harness_seq)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{"content":"crash before settle"}'::jsonb, '{"user_message":"crash before settle"}'::jsonb, 'running', $5, $1, 'user_message', $6::uuid, 2)
	`, crashTurnID, f.orgID, f.alice.ID, chat.ID, crypto.UUIDv7(), f.profile.ID); err != nil {
		t.Fatalf("insert running turn_command: %v", err)
	}

	// Harness replays only frames with seq > ResumeAfterSeq (so seq=3 TurnCompleted IS replayed because cursor stayed at 2!).
	var seenResumeAfter atomic.Uint64
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		seenResumeAfter.Store(st.GetResumeAfterSeq())
		journal := []*harnesspb.ServerFrame{
			{Seq: 1, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_PhaseChanged{PhaseChanged: &harnesspb.PhaseChanged{Phase: harnesspb.TurnPhase_TURN_PHASE_WORKING}}},
			{Seq: 2, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "Final answer"}}},
			{Seq: 3, TurnId: st.GetTurnId(), Event: &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "Final answer"}}},
		}
		for _, fr := range journal {
			if fr.GetSeq() > st.GetResumeAfterSeq() {
				if err := stream.Send(fr); err != nil {
					return err
				}
			}
		}
		return nil
	}

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
	)
	defer rt2.Close()
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("rt2.Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, crashTurnID, chat.ID, "completed")

	if got := seenResumeAfter.Load(); got != 2 {
		t.Fatalf("expected recovery to resume from pre-terminal cursor 2, got %d", got)
	}
	var finalSeq int64
	if err := f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, crashTurnID).Scan(&finalSeq); err != nil {
		t.Fatalf("query recovered last_harness_seq: %v", err)
	}
	if finalSeq != 3 {
		t.Fatalf("expected recovered turn last_harness_seq=3 after durable settlement, got %d", finalSeq)
	}
	var finalPayload []byte
	if err := f.pool.QueryRow(ctx, `
		SELECT payload FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message' ORDER BY seq DESC LIMIT 1
	`, chat.ID).Scan(&finalPayload); err != nil {
		t.Fatalf("query recovered assistant_message: %v", err)
	}
	if !strings.Contains(string(finalPayload), "Final answer") {
		t.Fatalf("expected recovered assistant_message to contain 'Final answer', got %s", string(finalPayload))
	}
}

func TestRunTotalTokensDoesNotDoubleCountReasoningTokens(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{
					InputTokens:     2100,
					OutputTokens:    400, // already includes 80 reasoning tokens
					ReasoningTokens: 80,
					Model:           "o3-mini",
				},
			},
		})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "reasoned reply",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "think hard",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	var runTokens int64
	if err := f.pool.QueryRow(ctx, `SELECT tokens FROM agent_runs WHERE id = $1::uuid`, cmd.ID).Scan(&runTokens); err != nil {
		t.Fatalf("query agent_runs.tokens: %v", err)
	}
	if runTokens != 2500 {
		t.Fatalf("expected agent_runs.tokens = 2500 (2100 in + 400 out, without double-counting 80 reasoning), got %d", runTokens)
	}
	var reasoningBreakdown int64
	if err := f.pool.QueryRow(ctx, `SELECT reasoning_tokens FROM usage_events WHERE execution_key = $1`, "substrate:"+cmd.ID).Scan(&reasoningBreakdown); err != nil {
		t.Fatalf("query usage_events.reasoning_tokens: %v", err)
	}
	if reasoningBreakdown != 80 {
		t.Fatalf("expected usage_events.reasoning_tokens breakdown = 80, got %d", reasoningBreakdown)
	}
}

func TestSessionEndHooksDispatchedOnArchiveDeleteAndActorRetirement(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Add an on_session_end hook onto the fixture profile.
	prof := *f.profile
	hooks := *prof.HooksConfig
	hooks.Hooks = append(append([]runtime.LifecycleHook(nil), hooks.Hooks...), runtime.LifecycleHook{
		ID:       "flush-session",
		Event:    runtime.HookEventSessionEnd,
		MCPURL:   f.hookSrv.srv.URL,
		ToolName: "flush_session_end",
	})
	prof.HooksConfig = &hooks
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile with on_session_end: %v", err)
	}

	waitForSessionEndCalls := func(want int) []hookCallRecord {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			var matched []hookCallRecord
			for _, c := range f.hookSrv.Calls() {
				if c.Tool == "flush_session_end" {
					matched = append(matched, c)
				}
			}
			if len(matched) >= want {
				return matched
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d flush_session_end hook call(s)", want)
		return nil
	}

	// 1. Archive fires on_session_end ONCE (and duplicate EndSession on same actor does not double-fire).
	chatArchive, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat archive: %v", err)
	}
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatArchive.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn before archive",
	})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chatArchive.ID, "completed")

	f.rt.EndSession(ctx, f.orgID, f.alice.ID, chatArchive.ID, "thread_archived")
	f.rt.EndSession(ctx, f.orgID, f.alice.ID, chatArchive.ID, "thread_deleted") // duplicate for same actor must be guarded
	calls := waitForSessionEndCalls(1)
	time.Sleep(50 * time.Millisecond)
	var afterDup int
	for _, c := range f.hookSrv.Calls() {
		if c.Tool == "flush_session_end" {
			afterDup++
		}
	}
	if afterDup != 1 {
		t.Fatalf("expected exactly 1 flush_session_end call for archive+delete on same actor, got %d (%+v)", afterDup, calls)
	}

	// 2. Thread delete fires on_session_end and deletes the persistent actor.
	chatDel, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat delete: %v", err)
	}
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatDel.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn before delete",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chatDel.ID, "completed")
	delBinding, _ := f.store.GetChatBinding(ctx, chatDel.ID)
	delActorName := ""
	if delBinding != nil && delBinding.ActiveActorName != nil {
		delActorName = *delBinding.ActiveActorName
	}

	f.rt.EndSession(ctx, f.orgID, f.alice.ID, chatDel.ID, "thread_deleted")
	waitForSessionEndCalls(2)
	if delActorName != "" {
		if _, gerr := f.mockSub.GetActor(ctx, "guild", delActorName); gerr == nil {
			t.Fatalf("expected actor %q to be deleted on thread_deleted EndSession", delActorName)
		}
	}

	// 3. Permanent actor retirement (harness image_ref change) fires on_session_end before replacing actor.
	chatRetire, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat retire: %v", err)
	}
	cmd3, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatRetire.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn before image bump",
	})
	if err != nil {
		t.Fatalf("Submit 3: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd3.ID, chatRetire.ID, "completed")

	h := *f.harness
	h.ImageRef = "registry.example.com/guild/harness-general@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	if _, err := f.store.UpsertHarness(ctx, h); err != nil {
		t.Fatalf("UpsertHarness new image: %v", err)
	}
	cmd4, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatRetire.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn triggering actor retirement",
	})
	if err != nil {
		t.Fatalf("Submit 4: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd4.ID, chatRetire.ID, "completed")
	waitForSessionEndCalls(3)
}

func TestSubagentRunsProjectedIntoActivityLedger(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 4,
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	var completedChildSubID atomic.Value
	var failedChildSubID atomic.Value

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		meta := st.GetMetadata()
		role := meta["subagent_role"]
		switch role {
		case "researcher":
			completedChildSubID.Store(meta["subagent_run_id"])
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:     1200,
						OutputTokens:    300,
						ReasoningTokens: 60,
						Model:           "gpt-5",
					},
				},
			})
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq: 2,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "research complete",
					},
				},
			})
			return nil
		case "failing-worker":
			failedChildSubID.Store(meta["subagent_run_id"])
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:  400,
						OutputTokens: 50,
						Model:        "gpt-5",
					},
				},
			})
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq: 2,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
						ErrorMessage: "simulated child failure",
					},
				},
			})
			return nil
		default:
			// Parent turn spawns one sync researcher (succeeds) and one async failing-worker (fails).
			if strings.Contains(st.GetUserText(), "run subagents") {
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq: 1,
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId: "req-sync-ok",
							Role:      "researcher",
							Prompt:    "gather facts",
							Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
						},
					},
				})
				// Wait for sync SubagentUpdate terminal frame.
				for {
					fIn, err := stream.Recv()
					if err != nil {
						return err
					}
					if u := fIn.GetSubagentUpdate(); u != nil && u.GetTerminal() {
						break
					}
				}
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq: 2,
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId: "req-async-fail",
							Role:      "failing-worker",
							Prompt:    "do background check",
							Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
						},
					},
				})
				// Wait for SubagentSpawned ack for async subagent.
				for {
					fIn, err := stream.Recv()
					if err != nil {
						return err
					}
					if fIn.GetSubagentSpawned() != nil {
						break
					}
				}
			}
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq: 3,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "parent done",
					},
				},
			})
			return nil
		}
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "run subagents",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Wait for both subagent_runs rows to reach terminal state and project into agent_runs.
	analyticsStore := analytics.NewStore(f.pool)
	var okRun, failRun *analytics.RunRow
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runs, lerr := analyticsStore.ListRuns(ctx, analytics.RunFilters{
			OrgID:   f.orgID,
			IsAdmin: true,
			Trigger: "delegation",
			Limit:   50,
		})
		if lerr != nil {
			t.Fatalf("ListRuns: %v", lerr)
		}
		okRun, failRun = nil, nil
		for i := range runs {
			r := runs[i]
			switch r.Status {
			case "succeeded":
				okRun = &runs[i]
			case "failed":
				failRun = &runs[i]
			}
		}
		if okRun != nil && failRun != nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if okRun == nil || failRun == nil {
		t.Fatalf("expected both succeeded and failed delegation runs in analytics.ListRuns, got ok=%+v fail=%+v", okRun, failRun)
	}
	// Completed child had 1200 in + 300 out (with 60 reasoning): total MUST be 1500, not 1560.
	if okRun.Tokens != 1500 {
		t.Fatalf("expected succeeded child run tokens=1500 (no reasoning double-count), got %d", okRun.Tokens)
	}
	if failRun.Tokens != 450 {
		t.Fatalf("expected failed child run tokens=450, got %d", failRun.Tokens)
	}
	if okRun.ChatID == nil || failRun.ChatID == nil {
		t.Fatalf("expected child run ChatIDs to be populated, got ok=%v fail=%v", okRun.ChatID, failRun.ChatID)
	}

	// Verify analytics.ListConversations aggregates runs and failed_runs on both child conversations.
	convs, _, _, err := analyticsStore.ListConversations(ctx, analytics.ConversationFilters{
		OrgID:             f.orgID,
		IncludeBackground: true,
		Limit:             50,
	})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	convByID := make(map[string]analytics.ActivityConversationRow, len(convs))
	for _, c := range convs {
		convByID[c.ID] = c
	}
	okConv, exists := convByID[*okRun.ChatID]
	if !exists {
		t.Fatalf("expected completed child conversation %s in ListConversations", *okRun.ChatID)
	}
	if okConv.Runs != 1 || okConv.FailedRuns != 0 {
		t.Fatalf("expected completed child conversation runs=1 failed=0, got runs=%d failed=%d", okConv.Runs, okConv.FailedRuns)
	}
	failConv, exists := convByID[*failRun.ChatID]
	if !exists {
		t.Fatalf("expected failed child conversation %s in ListConversations", *failRun.ChatID)
	}
	if failConv.Runs != 1 || failConv.FailedRuns != 1 {
		t.Fatalf("expected failed child conversation runs=1 failed=1, got runs=%d failed=%d", failConv.Runs, failConv.FailedRuns)
	}
}

func TestBlankProfileModelRouteResolvesOrgDefaultRoute(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Clear model_route on the default profile so there is no profile-level route.
	prof := *f.profile
	prof.ModelRoute = ""
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(blank model_route): %v", err)
	}

	// 1. With no profile route, no RuntimeConfig.DefaultModelRoute, and no enabled org model_routes:
	// the turn must fail with an actionable error instead of sending "" to the harness.
	chatFail, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(fail): %v", err)
	}
	cmdFail, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatFail.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn without any route",
	})
	if err != nil {
		t.Fatalf("Submit(fail): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdFail.ID, chatFail.ID, "failed")
	f.harnessSrv.mu.Lock()
	cfgCountAfterFail := len(f.harnessSrv.configs)
	f.harnessSrv.mu.Unlock()
	if cfgCountAfterFail != 0 {
		t.Fatalf("expected ConfigureSession NOT to be called with blank model_route, got %d calls", cfgCountAfterFail)
	}

	// 2. Seed an enabled Gateway model_route for the org -> blank profile.ModelRoute resolves to it!
	gwStore := gateway.NewStore(f.pool, make([]byte, 32))
	if _, err := gwStore.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:              f.orgID,
		Model:              "org-default-model",
		Provider:           "openai",
		Enabled:            true,
		PricePerMTokInUSD:  1.0,
		PricePerMTokOutUSD: 2.0,
	}); err != nil {
		t.Fatalf("UpsertModelRoute: %v", err)
	}

	chatOK, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(ok): %v", err)
	}
	cmdOK, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatOK.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn with org default route",
	})
	if err != nil {
		t.Fatalf("Submit(ok): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdOK.ID, chatOK.ID, "completed")
	f.harnessSrv.mu.Lock()
	var gotRoutes []string
	for _, cfgReq := range f.harnessSrv.configs {
		gotRoutes = append(gotRoutes, cfgReq.GetModelRoute())
	}
	f.harnessSrv.mu.Unlock()
	if len(gotRoutes) != 1 || gotRoutes[0] != "org-default-model" {
		t.Fatalf("expected ConfigureSession to receive resolved org default route %q, got %v", "org-default-model", gotRoutes)
	}
}

type staticSubagentMachineResolver struct {
	actor *machines.ActorIdentity
}

func (r staticSubagentMachineResolver) ResolveActor(_ context.Context, _, _ string) (*machines.ActorIdentity, error) {
	return r.actor, nil
}

func TestSubagentPersistsInheritedMachineBindingForProjectResolution(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 4,
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	machineID := "machine-subagent-test"
	projectID := crypto.UUIDv7()
	folder := "/home/user/workspace/subagent-proj"
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2::uuid, $3::uuid, 'DEV-BOX')`,
		machineID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1::uuid, $2::uuid, $3::uuid, 'subagent-proj', $4, $5)`,
		projectID, f.orgID, f.alice.ID, folder, machineID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, &projectID)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	childReady := make(chan string, 1)
	releaseChild := make(chan struct{})

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		meta := st.GetMetadata()
		if meta["subagent_role"] == "coder" {
			childReady <- meta["subagent_run_id"]
			<-releaseChild
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "child read project",
					},
				},
			})
			return nil
		}
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq: 1,
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-coder-proj",
					Role:      "coder",
					Prompt:    "inspect project files",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		})
		for {
			fIn, err := stream.Recv()
			if err != nil {
				return err
			}
			if u := fIn.GetSubagentUpdate(); u != nil && u.GetTerminal() {
				break
			}
		}
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq: 2,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "parent done",
				},
			},
		})
		return nil
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "delegate to coder",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	var subRunID string
	select {
	case subRunID = <-childReady:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for child subagent to start")
	}

	// Inspect the running child turn_commands row and verify machine_binding was persisted.
	var childChatID string
	var childActorName string
	var rawBinding []byte
	if err := f.pool.QueryRow(ctx, `
		SELECT tc.chat_id::text, ab.actor_name, tc.payload->'machine_binding'
		FROM turn_commands tc
		JOIN actor_bindings ab ON ab.subagent_run_id = tc.subagent_run_id AND ab.revoked_at IS NULL
		WHERE tc.subagent_run_id = $1::uuid AND tc.status = 'running'
		LIMIT 1
	`, subRunID).Scan(&childChatID, &childActorName, &rawBinding); err != nil {
		close(releaseChild)
		t.Fatalf("query running child turn_command machine_binding: %v", err)
	}
	var mb threads.MachineBinding
	if err := json.Unmarshal(rawBinding, &mb); err != nil {
		close(releaseChild)
		t.Fatalf("unmarshal child machine_binding (%s): %v", string(rawBinding), err)
	}
	if mb.ProjectID != projectID || mb.MachineID != machineID || mb.FolderPath != folder {
		close(releaseChild)
		t.Fatalf("unexpected child machine_binding: got %+v want project=%s machine=%s folder=%s", mb, projectID, machineID, folder)
	}

	// Call real machines.MCPHandler as the running child actor: project resolution must succeed
	// (dispatching toward the paired machine and returning offline-machine error, NOT "No active paired-Machine Project").
	mcpHandler := machines.NewMCPHandler(machines.MCPConfig{
		Pool:       f.pool,
		Dispatcher: machines.NewDispatcher(nil, 5*time.Second),
		Resolver: staticSubagentMachineResolver{actor: &machines.ActorIdentity{
			AgentNamespace: "guild",
			AgentName:      childActorName,
			SessionID:      childChatID,
		}},
	})
	mux := http.NewServeMux()
	mcpHandler.RegisterRoutes(mux)
	rpcBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"project_read","arguments":{"path":"README.md"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/machine-tools", strings.NewReader(rpcBody))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	close(releaseChild)

	if rec.Code != http.StatusOK {
		t.Fatalf("machine-tools HTTP %d: %s", rec.Code, rec.Body.String())
	}
	bodyStr := rec.Body.String()
	if strings.Contains(bodyStr, "No active paired-Machine Project") {
		t.Fatalf("child subagent failed to resolve inherited paired-Machine Project: %s", bodyStr)
	}
	if !strings.Contains(bodyStr, "offline") {
		t.Fatalf("expected resolved project to proceed to machine dispatch (offline in test), got: %s", bodyStr)
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
}

func TestRecallHooksContinueAfterBudgetExhaustionForFailClosedHook(t *testing.T) {
	ctx := context.Background()
	var invoked []string
	var mu sync.Mutex
	var rejectFourth atomic.Bool
	rejectFourth.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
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
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"serverInfo":      map[string]any{"name": "hook-budget-test", "version": "1.0.0"},
				},
			})
		case "tools/call":
			mu.Lock()
			invoked = append(invoked, req.Params.Name)
			mu.Unlock()
			if req.Params.Name == "dlp_gate" && rejectFourth.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "DLP policy violation"}},
						"isError": true,
					},
				})
				return
			}
			// Return 14,000 chars per recall hook so 3 hooks exhaust the 32 KiB total budget.
			big := strings.Repeat("R", 14_000)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": big}},
					"isError": false,
				},
			})
		}
	}))
	defer srv.Close()

	failOpenTrue := true
	failOpenFalse := false
	cfg := &runtime.HooksConfig{
		Hooks: []runtime.LifecycleHook{
			{ID: "recall-1", Event: runtime.HookEventBeforeTurn, MCPURL: srv.URL, ToolName: "recall_1", FailOpen: &failOpenTrue},
			{ID: "recall-2", Event: runtime.HookEventBeforeTurn, MCPURL: srv.URL, ToolName: "recall_2", FailOpen: &failOpenTrue},
			{ID: "recall-3", Event: runtime.HookEventBeforeTurn, MCPURL: srv.URL, ToolName: "recall_3", FailOpen: &failOpenTrue},
			{ID: "dlp-gate", Event: runtime.HookEventBeforeTurn, MCPURL: srv.URL, ToolName: "dlp_gate", FailOpen: &failOpenFalse},
		},
	}

	runner := runtime.NewHookRunner(mcp.NewClient(mcp.URLPolicy{AllowPrivate: true}), slog.Default())
	in := runtime.HookInput{
		OrgID:    crypto.UUIDv7(),
		ThreadID: crypto.UUIDv7(),
		TurnID:   crypto.UUIDv7(),
		UserText: "sensitive prompt",
	}

	// 1. 4th fail_open: false hook MUST still execute and reject after 3 hooks exhaust the recall text budget.
	_, err := runner.RunRecallHooks(ctx, cfg, runtime.HookEventBeforeTurn, in)
	if err == nil || !strings.Contains(err.Error(), "DLP policy violation") {
		t.Fatalf("expected fail_open=false 4th hook to reject turn after recall budget exhaustion, got err=%v", err)
	}
	mu.Lock()
	gotCalls := append([]string(nil), invoked...)
	invoked = nil
	mu.Unlock()
	if len(gotCalls) != 4 || gotCalls[3] != "dlp_gate" {
		t.Fatalf("expected all 4 hooks to execute in order, got %v", gotCalls)
	}

	// 2. When the 4th hook succeeds, it STILL executes while total recalled output stays bounded.
	rejectFourth.Store(false)
	out, err := runner.RunRecallHooks(ctx, cfg, runtime.HookEventBeforeTurn, in)
	if err != nil {
		t.Fatalf("expected RunRecallHooks to succeed when 4th hook passes, got %v", err)
	}
	mu.Lock()
	gotCalls2 := append([]string(nil), invoked...)
	mu.Unlock()
	if len(gotCalls2) != 4 || gotCalls2[3] != "dlp_gate" {
		t.Fatalf("expected all 4 hooks to execute when 4th succeeds, got %v", gotCalls2)
	}
	if strings.Contains(out, `source="dlp-gate"`) {
		t.Fatalf("expected 4th hook text not to be appended after recall text budget was already exhausted")
	}
}

func TestRunStreamSubscriberOverflowEvictsAndReplaysOnReconnect(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	subSubscribed := make(chan struct{})
	approvalSent := make(chan struct{})
	approvalDone := make(chan struct{})

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		<-subSubscribed
		var seq uint64
		// Burst 200 text deltas (>128 subscriber channel capacity) so an unreading subscriber overflows.
		for i := 0; i < 200; i++ {
			seq++
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq: seq,
				Event: &harnesspb.ServerFrame_TextDelta{
					TextDelta: &harnesspb.TextDelta{Delta: fmt.Sprintf("chunk-%d ", i)},
				},
			}); err != nil {
				return err
			}
		}
		seq++
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq: seq,
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId: "call-overflow-1",
					ToolName:   "deploy_prod",
				},
			},
		}); err != nil {
			return err
		}
		close(approvalSent)
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if ad := cf.GetApprovalDecision(); ad != nil && ad.GetApprovalId() == "call-overflow-1" {
				break
			}
		}
		close(approvalDone)
		seq++
		return stream.Send(&harnesspb.ServerFrame{
			Seq: seq,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "overflow turn completed",
				},
			},
		})
	}

	cmd, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, "", f.profile.Slug, "overflow stream test", nil, false, nil, &runtime.PrincipalInfo{
		OrgID:         f.orgID,
		UserID:        f.alice.ID,
		PrincipalKind: "human",
		Email:         f.alice.Email,
		Role:          "member",
		OIDCRoles:     []string{"eng"},
	})
	if err != nil {
		t.Fatalf("SubmitHeadlessRun: %v", err)
	}

	// Subscribe BEFORE the burst, and intentionally do NOT read from ch while the burst + approval fire!
	backlog1, ch1, unsub1, closed1 := f.rt.SubscribeRunEvents(cmd.ID, 0)
	if closed1 || ch1 == nil {
		t.Fatalf("expected active subscription, got closed=%v ch=%v", closed1, ch1)
	}
	close(subSubscribed)

	// Wait until the burst + approval_request have been emitted while ch1 was never drained.
	select {
	case <-approvalSent:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for approval_request")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.rt.LiveBuffers(cmd.ChatID).Phase == "waiting_approval" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Approve so the turn completes while ch1 is still unread.
	if err := f.rt.SubmitApprovalDecision(ctx, cmd.ChatID, "runtime:"+cmd.ID+":call-overflow-1", true, "ok", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision: %v", err)
	}
	select {
	case <-approvalDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for approvalDone")
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, cmd.ChatID, "completed")

	// Drain ch1: it MUST be closed after at most 128 buffered events (evicted, NOT hung open or silently skipping to completed!).
	var lastSeq uint64
	for _, ev := range backlog1 {
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
	}
	var received []runtime.RunStreamEvent
	var sawCompletedOnEvicted bool
	for ev := range ch1 {
		received = append(received, ev)
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if ev.Event == "completed" || ev.Event == "run_completed" {
			sawCompletedOnEvicted = true
		}
	}
	// Concurrent / repeated unsub on an already-evicted subscriber MUST NOT panic or race.
	var unsubWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		unsubWG.Add(1)
		go func() {
			defer unsubWG.Done()
			unsub1()
		}()
	}
	unsubWG.Wait()

	if len(received) != 128 {
		t.Fatalf("expected evicted lagging subscriber to have exactly 128 buffered events before close, got %d", len(received))
	}
	if sawCompletedOnEvicted {
		t.Fatalf("evicted lagging subscriber must not have silently dropped intermediate events and seen completed")
	}

	// Reconnect with Last-Event-ID = lastSeq: MUST replay ALL missed events including approval_request and completed!
	replay, _, unsub2, _ := f.rt.SubscribeRunEvents(cmd.ID, lastSeq)
	defer unsub2()
	var sawApproval, sawCompleted bool
	var prevSeq = lastSeq
	for _, ev := range replay {
		if ev.Seq <= prevSeq {
			t.Fatalf("expected strictly monotonic replay seq > %d, got %d (%s)", prevSeq, ev.Seq, ev.Event)
		}
		prevSeq = ev.Seq
		switch ev.Event {
		case "approval_request":
			sawApproval = true
		case "completed", "run_completed":
			sawCompleted = true
		}
	}
	if !sawApproval {
		t.Fatalf("expected reconnecting subscriber after seq %d to replay approval_request", lastSeq)
	}
	if !sawCompleted {
		t.Fatalf("expected reconnecting subscriber after seq %d to replay completed", lastSeq)
	}
}

func TestSubagentSessionStartHooksRecallAndFailClosedGate(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var rejectChildHook atomic.Bool
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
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
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"serverInfo":      map[string]any{"name": "subagent-hook-test", "version": "1.0.0"},
				},
			})
		case "tools/call":
			if rejectChildHook.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "child blocked by compliance gate"}},
						"isError": true,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "subagent-recalled-fact-42"}},
					"isError": false,
				},
			})
		}
	}))
	defer hookSrv.Close()

	failOpenFalse := false
	childProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           f.orgID,
		Slug:            "hooked-child",
		Label:           "Hooked Child",
		HarnessID:       f.harness.ID,
		ModelRoute:      "claude-sonnet-4",
		AvailableInWork: true,
		HooksConfig: &runtime.HooksConfig{
			Hooks: []runtime.LifecycleHook{
				{
					ID:       "child-session-start",
					Event:    runtime.HookEventSessionStart,
					MCPURL:   hookSrv.URL,
					ToolName: "recall_child_memory",
					FailOpen: &failOpenFalse,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile(hooked-child): %v", err)
	}

	parentProf := *f.profile
	parentProf.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 4,
		AllowedProfiles: []string{childProf.Slug},
	}
	if _, err := f.store.UpsertProfile(ctx, parentProf); err != nil {
		t.Fatalf("UpsertProfile(parent): %v", err)
	}

	var childStartCount atomic.Int32
	var childInstructions atomic.Value
	var lastSubUpdate atomic.Value

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		meta := st.GetMetadata()
		if meta["subagent_role"] == "memory-worker" {
			childStartCount.Add(1)
			childInstructions.Store(st.GetTurnInstructions())
			return stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "child ok",
					},
				},
			})
		}
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq: 1,
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId:       "req-" + st.GetTurnId(),
					Role:            "memory-worker",
					ProfileOverride: childProf.Slug,
					Prompt:          "check recalled context",
					Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
				},
			},
		}); err != nil {
			return err
		}
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if u := cf.GetSubagentUpdate(); u != nil && u.GetTerminal() {
				lastSubUpdate.Store(u)
				break
			}
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq: 2,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "parent ok",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// (a) Passing on_session_start hook injects recalled text into child StartTurn.TurnInstructions.
	rejectChildHook.Store(false)
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "spawn child with recall",
	})
	if err != nil {
		t.Fatalf("Submit 1: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")
	if childStartCount.Load() != 1 {
		t.Fatalf("expected child StartTurn count=1, got %d", childStartCount.Load())
	}
	gotInstr, _ := childInstructions.Load().(string)
	if !strings.Contains(gotInstr, "subagent-recalled-fact-42") {
		t.Fatalf("expected child TurnInstructions to include on_session_start recall text, got:\n%s", gotInstr)
	}

	// (b) Fail-closed on_session_start hook rejection prevents child StartTurn and marks child failed.
	rejectChildHook.Store(true)
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "spawn child blocked by gate",
	})
	if err != nil {
		t.Fatalf("Submit 2: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")
	if childStartCount.Load() != 1 {
		t.Fatalf("expected rejected child NOT to invoke StartTurn (count still 1), got %d", childStartCount.Load())
	}
	upd, _ := lastSubUpdate.Load().(*harnesspb.SubagentUpdate)
	if upd == nil || upd.GetStatus() != harnesspb.SubagentStatus_SUBAGENT_STATUS_FAILED {
		t.Fatalf("expected failed SubagentUpdate when on_session_start rejects, got %+v", upd)
	}
	if !strings.Contains(upd.GetErrorMessage(), "child blocked by compliance gate") {
		t.Fatalf("expected hook error in SubagentUpdate, got %q", upd.GetErrorMessage())
	}
}

func TestCompactPropagatesFailuresAndPrematureEOF(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var compactMode atomic.Int32 // 1=failed, 2=premature_eof, 3=genuine_noop
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		if cs := first.GetCompactSession(); cs != nil {
			switch compactMode.Load() {
			case 1: // Failed compaction: CompactionCompleted{Compacted:false} + TurnCompleted{FAILED}
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: cs.GetTurnId(),
					Event: &harnesspb.ServerFrame_CompactionCompleted{
						CompactionCompleted: &harnesspb.CompactionCompleted{
							Compacted: false,
							Reason:    "compaction failed upstream",
						},
					},
				})
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: cs.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
							ErrorCode:    "compaction_error",
							ErrorMessage: "model returned empty summary",
						},
					},
				})
			case 2: // Premature EOF without any TurnCompleted frame
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: cs.GetTurnId(),
					Event: &harnesspb.ServerFrame_CompactionCompleted{
						CompactionCompleted: &harnesspb.CompactionCompleted{
							Compacted: false,
						},
					},
				})
				return nil
			case 3: // Genuine no-op: CompactionCompleted{Compacted:false} + TurnCompleted{COMPLETED}
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: cs.GetTurnId(),
					Event: &harnesspb.ServerFrame_CompactionCompleted{
						CompactionCompleted: &harnesspb.CompactionCompleted{
							Compacted: false,
							Reason:    "conversation is already compact",
						},
					},
				})
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: cs.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						},
					},
				})
			}
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq: 1,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "seeded turn",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "seed actor",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// (a) Failed compaction MUST return an error propagating ErrorCode & ErrorMessage (NOT OK:true noop).
	compactMode.Store(1)
	res1, err := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
	if err == nil {
		t.Fatalf("expected error on failed compaction, got result=%+v", res1)
	}
	if !strings.Contains(err.Error(), "compaction_error") || !strings.Contains(err.Error(), "model returned empty summary") {
		t.Fatalf("expected error to propagate code and message, got: %v", err)
	}

	// (b) Premature stream EOF without TurnCompleted MUST return an error (NOT OK:true noop).
	compactMode.Store(2)
	res2, err := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
	if err == nil {
		t.Fatalf("expected error on premature compaction EOF, got result=%+v", res2)
	}
	if !strings.Contains(err.Error(), "terminal completion") {
		t.Fatalf("expected missing terminal frame error, got: %v", err)
	}

	// (c) Genuine no-op (Compacted:false + TurnCompleted:COMPLETED) MUST return OK:true, Status:"noop".
	compactMode.Store(3)
	res3, err := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
	if err != nil {
		t.Fatalf("expected genuine noop compaction to succeed, got err=%v", err)
	}
	if res3 == nil || !res3.OK || res3.Status != "noop" || res3.Compacted || res3.Reason != "conversation is already compact" {
		t.Fatalf("unexpected genuine noop CompactionResult: %+v", res3)
	}
}

func TestControlFrameReplayCursorAdvancesAfterPersistenceAndIsIdempotent(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 4,
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	var parentAttempts atomic.Int32
	spawnPersisted := make(chan struct{}, 1)

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		meta := st.GetMetadata()
		if meta["subagent_role"] == "idempotent-child" {
			return stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "child ok",
					},
				},
			})
		}

		attempt := parentAttempts.Add(1)
		// Emit SpawnSubagentRequest at seq=1, ApprovalRequest at seq=2, AskUserRequest at seq=3.
		if st.GetResumeAfterSeq() < 1 {
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-idem-1",
						Role:      "idempotent-child",
						Prompt:    "check once",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				cf, err := stream.Recv()
				if err != nil {
					return err
				}
				if cf.GetSubagentSpawned() != nil {
					select {
					case spawnPersisted <- struct{}{}:
					default:
					}
					if attempt == 1 {
						// Drop stream transiently right after ack to verify idempotent replay when cursor is reset!
						return status.Error(codes.Unavailable, "simulated crash before cursor advance")
					}
					break
				}
			}
		}
		if attempt == 1 {
			return status.Error(codes.Unavailable, "simulated reconnect")
		}

		// Re-emit ApprovalRequest at seq=2 and AskUserRequest at seq=3 cleanly.
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId: "appr-idem-2",
					CallId:     "appr-idem-2",
					ToolName:   "deploy_service",
				},
			},
		}); err != nil {
			return err
		}
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if ad := cf.GetApprovalDecision(); ad != nil && ad.GetApprovalId() == "appr-idem-2" {
				break
			}
		}

		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    3,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_AskUserRequest{
				AskUserRequest: &harnesspb.AskUserRequest{
					QuestionId: "q-idem-3",
					Questions: []*harnesspb.QuestionItem{
						{Key: "env", Prompt: "Which env?"},
					},
				},
			},
		}); err != nil {
			return err
		}
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if qr := cf.GetAskUserResponse(); qr != nil && qr.GetQuestionId() == "q-idem-3" {
				break
			}
		}

		return stream.Send(&harnesspb.ServerFrame{
			Seq:    4,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "all control frames handled",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "test control frame replay",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-spawnPersisted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for initial spawn")
	}

	// Wait for approval_request (seq 2) to be persisted, verify cursor advanced to >= 2, then approve.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.rt.LiveBuffers(chat.ID).Phase == "waiting_approval" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	var seqAfterApproval int64
	if err := f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&seqAfterApproval); err != nil {
		t.Fatalf("select last_harness_seq after approval: %v", err)
	}
	if seqAfterApproval < 2 {
		t.Fatalf("expected last_harness_seq >= 2 after approval persistence, got %d", seqAfterApproval)
	}
	if err := f.rt.SubmitApprovalDecision(ctx, chat.ID, "runtime:"+cmd.ID+":appr-idem-2", true, "ok", ""); err != nil {
		t.Fatalf("SubmitApprovalDecision: %v", err)
	}

	// Wait for question_request (seq 3) to be persisted, verify cursor advanced to >= 3, then answer.
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f.rt.LiveBuffers(chat.ID).Phase == "waiting_user" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	var seqAfterQuestion int64
	if err := f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&seqAfterQuestion); err != nil {
		t.Fatalf("select last_harness_seq after question: %v", err)
	}
	if seqAfterQuestion < 3 {
		t.Fatalf("expected last_harness_seq >= 3 after question persistence, got %d", seqAfterQuestion)
	}
	if err := f.rt.AnswerQuestion(ctx, chat.ID, "q-idem-3", [][]string{{"staging"}}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Verify strictly 1 subagent_runs row, 1 approval_request event, and 1 question_request event!
	var subCount, apprCount, qCount int
	_ = f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM subagent_runs WHERE parent_chat_id = $1::uuid`, chat.ID).Scan(&subCount)
	_ = f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_request'`, chat.ID).Scan(&apprCount)
	_ = f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'question_request'`, chat.ID).Scan(&qCount)
	if subCount != 1 || apprCount != 1 || qCount != 1 {
		t.Fatalf("expected strictly 1 persisted row per control frame, got sub=%d appr=%d q=%d", subCount, apprCount, qCount)
	}
}

func TestRecoveryRunsAdmissionHooksWhenTurnNotYetAdmitted(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var hookCalls atomic.Int32
	var rejectHook atomic.Bool
	rejectHook.Store(true)

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"serverInfo":      map[string]any{"name": "recover-admission-hook", "version": "1.0.0"},
				},
			})
		case "tools/call":
			hookCalls.Add(1)
			if rejectHook.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": "blocked by recovery admission gate"}},
						"isError": true,
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "recalled-on-recovery"}},
					"isError": false,
				},
			})
		}
	}))
	defer hookSrv.Close()

	failOpenFalse := false
	prof := *f.profile
	prof.HooksConfig = &runtime.HooksConfig{
		Hooks: []runtime.LifecycleHook{
			{
				ID:       "recover-gate",
				Event:    runtime.HookEventSessionStart,
				MCPURL:   hookSrv.URL,
				ToolName: "admission_gate",
				FailOpen: &failOpenFalse,
			},
		},
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	var startTurnCalls atomic.Int32
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, _ *harnesspb.ClientFrame) error {
		startTurnCalls.Add(1)
		return stream.Send(&harnesspb.ServerFrame{
			Seq: 1,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "resumed ok",
				},
			},
		})
	}

	// Case 1: Crash simulated AFTER AdmitNextTurn (status='running', last_harness_seq=0, hooks_admitted absent).
	chat1, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat 1: %v", err)
	}
	cmdID1 := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, kind, profile_id, last_harness_seq)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{"content":"blocked"}'::jsonb, '{"user_message":"blocked"}'::jsonb,
		        'running', 'runtime:1', $1, 'user_message', $5::uuid, 0)
	`, cmdID1, f.orgID, f.alice.ID, chat1.ID, prof.ID); err != nil {
		t.Fatalf("insert running turn 1: %v", err)
	}

	if err := f.rt.Recover(ctx); err != nil {
		t.Fatalf("Recover 1: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdID1, chat1.ID, "failed")
	if hookCalls.Load() != 1 {
		t.Fatalf("expected recovery to invoke admission hook once, got %d", hookCalls.Load())
	}
	if startTurnCalls.Load() != 0 {
		t.Fatalf("expected StartTurn NOT to be called when recovery admission hook rejects, got %d", startTurnCalls.Load())
	}

	// Case 2: Crash simulated AFTER hooks_admitted=true was persisted -> recovery skips re-running admission hook!
	chat2, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat 2: %v", err)
	}
	cmdID2 := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, kind, profile_id, last_harness_seq)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{"content":"already admitted"}'::jsonb,
		        '{"user_message":"already admitted","hooks_admitted":true}'::jsonb,
		        'running', 'runtime:1', $1, 'user_message', $5::uuid, 0)
	`, cmdID2, f.orgID, f.alice.ID, chat2.ID, prof.ID); err != nil {
		t.Fatalf("insert running turn 2: %v", err)
	}

	if err := f.rt.Recover(ctx); err != nil {
		t.Fatalf("Recover 2: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdID2, chat2.ID, "completed")
	if hookCalls.Load() != 1 {
		t.Fatalf("expected recovery NOT to re-run admission hook when hooks_admitted=true (still 1), got %d", hookCalls.Load())
	}
	if startTurnCalls.Load() != 1 {
		t.Fatalf("expected already-admitted recovered turn to resume harness once, got %d", startTurnCalls.Load())
	}
}

func TestAsyncSubagentUnconsumedLiveUpdateTriggersDurableWakeup(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	prof := *f.profile
	prof.SubagentPolicy = runtime.SubagentPolicy{
		Enabled:         true,
		MaxDepth:        2,
		MaxConcurrent:   4,
		MaxTotalPerTurn: 4,
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	var acknowledgeConsumption atomic.Bool
	var wakeupTurns atomic.Int32
	updateReceivedByParent := make(chan string, 4)

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		meta := st.GetMetadata()
		if meta["subagent_role"] == "async-late" {
			return stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "async result payload",
					},
				},
			})
		}
		if strings.Contains(st.GetUserText(), "async result payload") {
			wakeupTurns.Add(1)
			return stream.Send(&harnesspb.ServerFrame{
				Seq: 1,
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "handled wakeup",
					},
				},
			})
		}

		// Parent turn spawns async child and waits until live SubagentUpdate arrives on its stream.
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
				SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
					RequestId: "req-async-" + st.GetTurnId(),
					Role:      "async-late",
					Prompt:    "background work",
					Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC,
				},
			},
		}); err != nil {
			return err
		}
		var subID string
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if u := cf.GetSubagentUpdate(); u != nil && u.GetTerminal() {
				subID = u.GetSubagentRunId()
				updateReceivedByParent <- subID
				break
			}
		}
		if acknowledgeConsumption.Load() {
			// Emit explicit consumption ack like guild-harness-general when entering another LLM step.
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_PhaseChanged{
					PhaseChanged: &harnesspb.PhaseChanged{
						Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
						Detail: "subagent_consumed:" + subID,
					},
				},
			}); err != nil {
				return err
			}
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    3,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "parent finished",
				},
			},
		})
	}

	// Case A: Unconsumed late SubagentUpdate (parent finishes without subagent_consumed ack)
	// MUST trigger a durable wakeup turn!
	acknowledgeConsumption.Store(false)
	chatA, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat A: %v", err)
	}
	cmdA, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatA.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "spawn unconsumed async",
	})
	if err != nil {
		t.Fatalf("Submit A: %v", err)
	}
	select {
	case <-updateReceivedByParent:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for live SubagentUpdate in Case A")
	}
	waitForTurnStatus(t, f.threadsStore, cmdA.ID, chatA.ID, "completed")

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if wakeupTurns.Load() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if wakeupTurns.Load() != 1 {
		t.Fatalf("expected unconsumed late async update to trigger exactly 1 durable wakeup turn, got %d", wakeupTurns.Load())
	}

	// Case B: Consumed live SubagentUpdate (parent emits subagent_consumed:<id>)
	// MUST mark delivered_at and NOT enqueue a duplicate wakeup turn!
	acknowledgeConsumption.Store(true)
	chatB, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat B: %v", err)
	}
	cmdB, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chatB.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "spawn consumed async",
	})
	if err != nil {
		t.Fatalf("Submit B: %v", err)
	}
	var subIDB string
	select {
	case subIDB = <-updateReceivedByParent:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for live SubagentUpdate in Case B")
	}
	waitForTurnStatus(t, f.threadsStore, cmdB.ID, chatB.ID, "completed")
	time.Sleep(200 * time.Millisecond)

	var deliveredAt *time.Time
	if err := f.pool.QueryRow(ctx, `SELECT delivered_at FROM subagent_runs WHERE id = $1::uuid`, subIDB).Scan(&deliveredAt); err != nil {
		t.Fatalf("query delivered_at for Case B: %v", err)
	}
	if deliveredAt == nil {
		t.Fatalf("expected consumed live async update to mark delivered_at")
	}
	if wakeupTurns.Load() != 1 {
		t.Fatalf("expected NO duplicate wakeup turn when parent acknowledged consumption (still 1), got %d", wakeupTurns.Load())
	}
}

func TestNonemptyToolAllowlistAppliedToInternalMCPServers(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()
	rt := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:                "guild",
			GatewayBaseURL:          "http://guild-gateway.guild.svc/v1",
			GatewayMCPURL:           "http://guild-gateway.guild.svc/mcp",
			SelfBaseURL:             "http://guild-server.guild.svc:8080",
			GuildToolsMCPURL:        "http://guild.internal/api/v1/internal/guild-tools",
			MachineToolsMCPURL:      "http://guild.internal/api/v1/internal/machine-tools",
			MachineWriteToolsMCPURL: "http://guild.internal/api/v1/internal/machine-tools-write",
			PersonalMCPURL:          "http://guild.internal/api/v1/internal/personal-mcp",
		},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt.Close() })

	prof := *f.profile
	prof.MCPPolicy.ToolAllowlist = []string{"thread_history"}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "check allowlist propagation",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	f.harnessSrv.mu.Lock()
	var lastCfg *harnesspb.ConfigureSessionRequest
	if len(f.harnessSrv.configs) > 0 {
		lastCfg = f.harnessSrv.configs[len(f.harnessSrv.configs)-1]
	}
	f.harnessSrv.mu.Unlock()
	if lastCfg == nil {
		t.Fatal("expected ConfigureSessionRequest")
	}
	wantServers := map[string]bool{
		"guild-gateway":       false,
		"guild-tools":         false,
		"guild-machine":       false,
		"guild-machine-write": false,
		"guild-personal":      false,
	}
	for _, srv := range lastCfg.GetMcpServers() {
		if _, tracked := wantServers[srv.GetName()]; !tracked {
			continue
		}
		wantServers[srv.GetName()] = true
		allowed := srv.GetAllowedTools()
		if len(allowed) != 1 || allowed[0] != "thread_history" {
			t.Fatalf("MCP server %q AllowedTools = %v, want [thread_history]", srv.GetName(), allowed)
		}
	}
	for name, seen := range wantServers {
		if !seen {
			t.Fatalf("expected MCP server %q in ConfigureSessionRequest", name)
		}
	}
}

func TestAutoCompactionMidTurnPersistsEventAndUpdatesContextOccupancy(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var attempts atomic.Int32
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		attempt := attempts.Add(1)

		// Emit ContextOccupancy + mid-turn CompactionCompleted on seq 1 & 2, then drop stream
		// on attempt 1 so reconnect verifies idempotent compaction event persistence.
		if st.GetResumeAfterSeq() < 1 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ContextOccupancy{
					ContextOccupancy: &harnesspb.ContextOccupancy{
						SessionId:      "sess-auto-rt",
						OccupiedTokens: 1200,
						ContextLimit:   128000,
						Model:          "claude-sonnet-4",
					},
				},
			})
		}
		if st.GetResumeAfterSeq() < 2 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_CompactionCompleted{
					CompactionCompleted: &harnesspb.CompactionCompleted{
						Compacted:    true,
						Summary:      "Auto-compacted 40 turns into concise summary",
						TokensBefore: 112000,
						TokensAfter:  1200,
					},
				},
			})
		}
		if attempt == 1 {
			return status.Error(codes.Unavailable, "transient drop after auto-compaction")
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    3,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "continued cleanly after auto-compaction",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "long turn triggering auto-compaction",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// 1. Exactly one durable "compaction" event persisted in thread_events with auto=true and token counts.
	rows, err := f.pool.Query(ctx, `SELECT payload FROM thread_events WHERE chat_id = $1::uuid AND type = 'compaction'`, chat.ID)
	if err != nil {
		t.Fatalf("query compaction events: %v", err)
	}
	defer rows.Close()
	var events []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		events = append(events, doc)
	}
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 durable compaction event, got %d (%+v)", len(events), events)
	}
	ev := events[0]
	if ev["summary"] != "Auto-compacted 40 turns into concise summary" || ev["auto"] != true {
		t.Fatalf("unexpected auto-compaction event payload: %+v", ev)
	}
	if int(ev["before_tokens"].(float64)) != 112000 || int(ev["after_tokens"].(float64)) != 1200 {
		t.Fatalf("unexpected before/after tokens in event: %+v", ev)
	}

	// 2. chats.context_occupied_tokens & context_limit_tokens updated to post-compaction occupancy.
	var occupied, limit int
	if err := f.pool.QueryRow(ctx, `SELECT context_occupied_tokens, context_limit_tokens FROM chats WHERE id = $1::uuid`, chat.ID).Scan(&occupied, &limit); err != nil {
		t.Fatalf("query chat context occupancy: %v", err)
	}
	if occupied != 1200 || limit != 128000 {
		t.Fatalf("expected chats context occupancy=1200/128000, got %d/%d", occupied, limit)
	}

	// 3. runStreamHub published a "compaction" event for headless SSE clients.
	backlog, _, unsub, _ := f.rt.SubscribeRunEvents(cmd.ID, 0)
	defer unsub()
	sawRunCompaction := false
	for _, bev := range backlog {
		if bev.Event == "compaction" && bev.Data["auto"] == true {
			sawRunCompaction = true
		}
	}
	if !sawRunCompaction {
		t.Fatalf("expected runStreamHub to contain auto compaction event, backlog=%+v", backlog)
	}
}

func TestCompactionStatusSurvivesServerRestart(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		if cs := first.GetCompactSession(); cs != nil {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_CompactionCompleted{
					CompactionCompleted: &harnesspb.CompactionCompleted{
						Compacted:    true,
						Summary:      "Durable manual compaction summary",
						TokensBefore: 34000,
						TokensAfter:  1400,
					},
				},
			})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: cs.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "Durable manual compaction summary",
					},
				},
			})
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq: 1,
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "seeded turn",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "seed thread actor",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	res1, err := f.rt.Compact(ctx, f.orgID, f.alice.ID, chat.ID)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res1 == nil || !res1.Compacted || res1.TaskID == "" {
		t.Fatalf("unexpected Compact result: %+v", res1)
	}

	// Simulate a full server restart: construct a fresh Runtime with an empty in-memory compactionCache.
	rtRestarted := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rtRestarted.Close() })

	res2, err := rtRestarted.CompactionStatus(ctx, chat.ID, res1.TaskID)
	if err != nil {
		t.Fatalf("CompactionStatus after restart: %v", err)
	}
	if res2 == nil || !res2.OK || res2.Status != "compacted" || !res2.Compacted {
		t.Fatalf("unexpected CompactionStatus after restart: %+v", res2)
	}
	if res2.Summary != "Durable manual compaction summary" || res2.BeforeTokens == nil || *res2.BeforeTokens != 34000 || res2.AfterTokens == nil || *res2.AfterTokens != 1400 {
		t.Fatalf("unexpected CompactionStatus details after restart: %+v", res2)
	}
	if res2.Seq != res1.Seq {
		t.Fatalf("expected matching event seq %d after restart, got %d", res1.Seq, res2.Seq)
	}
}

type substrateSpyManager struct {
	substrate.Manager
	mu               sync.Mutex
	getActorErr      error
	onProvisionActor func(ctx context.Context, spec substrate.ActorSpec, next func(context.Context, substrate.ActorSpec) (*substrate.ActorHandle, error)) (*substrate.ActorHandle, error)
}

func (s *substrateSpyManager) GetActor(ctx context.Context, atespace, name string) (*substrate.ActorInfo, error) {
	s.mu.Lock()
	injected := s.getActorErr
	s.mu.Unlock()
	if injected != nil {
		return nil, injected
	}
	return s.Manager.GetActor(ctx, atespace, name)
}

func (s *substrateSpyManager) ProvisionActor(ctx context.Context, spec substrate.ActorSpec) (*substrate.ActorHandle, error) {
	s.mu.Lock()
	hook := s.onProvisionActor
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, spec, s.Manager.ProvisionActor)
	}
	return s.Manager.ProvisionActor(ctx, spec)
}

func TestSettleTurnFailurePreservesRecoverableCommand(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Part A: Persistent settlement failure leaves turn_commands running & recoverable,
	// and recovery after the failure clears replays TurnCompleted and settles cleanly.
	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Install a temporary trigger that fails every assistant_message insert on chat.ID.
	fnName := "fail_settle_" + strings.ReplaceAll(chat.ID, "-", "_")
	trgName := "trg_" + fnName
	_, err = f.pool.Exec(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $$
		BEGIN
			IF NEW.chat_id = '%s'::uuid AND NEW.type = 'assistant_message' THEN
				RAISE EXCEPTION 'simulated settlement db failure' USING ERRCODE = 'P0001';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER %s BEFORE INSERT ON thread_events
		FOR EACH ROW EXECUTE FUNCTION %s();
	`, fnName, chat.ID, trgName, fnName))
	if err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	dropTrigger := func() {
		_, _ = f.pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON thread_events; DROP FUNCTION IF EXISTS %s();`, trgName, fnName))
	}
	t.Cleanup(dropTrigger)

	var sentCompleted atomic.Int32
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if st.GetResumeAfterSeq() < 1 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{Delta: "recovered answer"}},
			})
		}
		if st.GetResumeAfterSeq() < 2 {
			sentCompleted.Add(1)
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "recovered answer",
					},
				},
			})
		}
		return nil
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "must remain recoverable on settlement failure",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for sentCompleted.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if sentCompleted.Load() < 1 {
		t.Fatal("timed out waiting for harness to emit TurnCompleted")
	}
	// Close rt1 so executeTurn finishes its failed settlement attempt cleanly.
	if err := f.rt.Close(); err != nil {
		t.Fatalf("Close rt1: %v", err)
	}

	var statusStr string
	var finishedAt *time.Time
	var lastSeq int64
	if err := f.pool.QueryRow(ctx,
		`SELECT status, finished_at, last_harness_seq FROM turn_commands WHERE id = $1::uuid`,
		cmd.ID,
	).Scan(&statusStr, &finishedAt, &lastSeq); err != nil {
		t.Fatalf("query turn_commands: %v", err)
	}
	if statusStr != "running" || finishedAt != nil {
		t.Fatalf("expected failed settlement to leave command running/unfinished, got status=%q finished_at=%v", statusStr, finishedAt)
	}
	if lastSeq >= 2 {
		t.Fatalf("expected last_harness_seq < 2 so TurnCompleted replays on recovery, got %d", lastSeq)
	}

	// Remove the fault and run recovery on a fresh Runtime.
	dropTrigger()
	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	var assistantCount int
	if err := f.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message' AND payload::text LIKE '%recovered answer%'`,
		chat.ID,
	).Scan(&assistantCount); err != nil {
		t.Fatalf("query assistant_message: %v", err)
	}
	if assistantCount != 1 {
		t.Fatalf("expected 1 persisted assistant_message after recovery, got %d", assistantCount)
	}

	// Part B: Transient PG serialization_failure (40001) succeeds automatically on retry.
	chat2, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(2): %v", err)
	}
	seqName := "seq_retry_" + strings.ReplaceAll(chat2.ID, "-", "_")
	fnRetry := "retry_once_" + strings.ReplaceAll(chat2.ID, "-", "_")
	trgRetry := "trg_" + fnRetry
	_, err = f.pool.Exec(ctx, fmt.Sprintf(`
		CREATE SEQUENCE %s;
		CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $$
		BEGIN
			IF NEW.chat_id = '%s'::uuid AND NEW.type = 'assistant_message' THEN
				IF nextval('%s') = 1 THEN
					RAISE EXCEPTION 'simulated serialization failure' USING ERRCODE = '40001';
				END IF;
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER %s BEFORE INSERT ON thread_events
		FOR EACH ROW EXECUTE FUNCTION %s();
	`, seqName, fnRetry, chat2.ID, seqName, trgRetry, fnRetry))
	if err != nil {
		t.Fatalf("create retry trigger: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON thread_events; DROP FUNCTION IF EXISTS %s(); DROP SEQUENCE IF EXISTS %s;`, trgRetry, fnRetry, seqName))
	})

	cmd2, err := rt2.Submit(ctx, f.orgID, f.alice.ID, chat2.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "transient 40001 should retry and succeed",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat2.ID, "completed")
}

func TestUsageCheckpointedAcrossMultiStepRecovery(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	round1Done := make(chan struct{})
	var round1ClosedOnce sync.Once
	var attempts atomic.Int32
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		attempt := attempts.Add(1)
		if st.GetResumeAfterSeq() < 1 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:     1200,
						OutputTokens:    300,
						CachedTokens:    100,
						ReasoningTokens: 50,
						CostMicros:      4500,
						Model:           "claude-sonnet-4",
					},
				},
			})
		}
		if st.GetResumeAfterSeq() < 2 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ToolCallStarted{
					ToolCallStarted: &harnesspb.ToolCallStarted{
						CallId:        "call-1",
						ToolName:      "search_docs",
						ArgumentsJson: `{"q":"guild"}`,
					},
				},
			})
		}
		if attempt == 1 {
			round1ClosedOnce.Do(func() { close(round1Done) })
			// Hold stream open until rt1 shuts down (simulating server crash mid-turn).
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		if st.GetResumeAfterSeq() < 3 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    3,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ToolCallCompleted{
					ToolCallCompleted: &harnesspb.ToolCallCompleted{
						CallId:        "call-1",
						ResultSummary: "found 3 docs",
					},
				},
			})
		}
		if st.GetResumeAfterSeq() < 4 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    4,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:     800,
						OutputTokens:    200,
						CachedTokens:    40,
						ReasoningTokens: 30,
						CostMicros:      3000,
						Model:           "claude-sonnet-4",
					},
				},
			})
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    5,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "two-round answer",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "multi-step turn with crash between rounds",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-round1Done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for round 1 frames")
	}

	// Wait until checkpoint seq=2 is persisted on turn_commands.
	deadline := time.Now().Add(5 * time.Second)
	var checkpointSeq int64
	for time.Now().Before(deadline) {
		_ = f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&checkpointSeq)
		if checkpointSeq >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if checkpointSeq < 2 {
		t.Fatalf("expected checkpoint last_harness_seq >= 2 before crash, got %d", checkpointSeq)
	}

	// Simulate server crash: close rt1 and verify round-1 usage was persisted alongside checkpoint.
	_ = f.rt.Close()
	var cpIn, cpOut int64
	if err := f.pool.QueryRow(ctx,
		`SELECT COALESCE((payload->'usage'->>'input_tokens')::bigint, 0), COALESCE((payload->'usage'->>'output_tokens')::bigint, 0) FROM turn_commands WHERE id = $1::uuid`,
		cmd.ID,
	).Scan(&cpIn, &cpOut); err != nil {
		t.Fatalf("query checkpointed usage: %v", err)
	}
	if cpIn != 1200 || cpOut != 300 {
		t.Fatalf("expected checkpointed round-1 usage 1200/300, got %d/%d", cpIn, cpOut)
	}

	// Restart Runtime and recover the running turn for round 2.
	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Verify agent_runs.tokens == round1 (1200+300) + round2 (800+200) == 2500.
	var runTokens int64
	if err := f.pool.QueryRow(ctx, `SELECT tokens FROM agent_runs WHERE id = $1::uuid`, cmd.ID).Scan(&runTokens); err != nil {
		t.Fatalf("query agent_runs.tokens: %v", err)
	}
	if runTokens != 2500 {
		t.Fatalf("expected combined agent_runs.tokens=2500, got %d", runTokens)
	}

	// Verify assistant_message event usage carries combined 2000 in / 500 out.
	var msgPayload []byte
	if err := f.pool.QueryRow(ctx,
		`SELECT payload FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message' ORDER BY seq DESC LIMIT 1`,
		chat.ID,
	).Scan(&msgPayload); err != nil {
		t.Fatalf("query assistant_message: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(msgPayload, &doc); err != nil {
		t.Fatalf("unmarshal assistant_message: %v", err)
	}
	usageMap, _ := doc["usage"].(map[string]any)
	if int(usageMap["tokens_in"].(float64)) != 2000 || int(usageMap["tokens_out"].(float64)) != 500 {
		t.Fatalf("expected assistant_message usage 2000/500, got %+v", usageMap)
	}

	// Verify fallback usage_events row carries combined totals.
	var uIn, uOut, uReas, uCache int64
	if err := f.pool.QueryRow(ctx,
		`SELECT input_tokens, output_tokens, reasoning_tokens, cached_tokens FROM usage_events WHERE execution_key = $1`,
		"substrate:"+cmd.ID,
	).Scan(&uIn, &uOut, &uReas, &uCache); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if uIn != 2000 || uOut != 500 || uReas != 80 || uCache != 140 {
		t.Fatalf("expected combined usage_events 2000/500/80/140, got %d/%d/%d/%d", uIn, uOut, uReas, uCache)
	}
}

func TestTransientGetActorFailurePreservesActorBinding(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	spy := &substrateSpyManager{Manager: f.mockSub}
	rt := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		spy,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt.Close() })

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Turn 1: provisions persistent thread actor.
	cmd1, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 1",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	cb1, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb1.ActiveActorUID == nil || cb1.ActiveActorName == nil {
		t.Fatalf("expected active actor binding after turn 1, got %+v err=%v", cb1, err)
	}
	actor1UID := *cb1.ActiveActorUID
	actor1Name := *cb1.ActiveActorName

	// Turn 2: simulate transient Substrate Unavailable error on GetActor.
	spy.mu.Lock()
	spy.getActorErr = status.Error(codes.Unavailable, "substrate temporarily unavailable")
	spy.mu.Unlock()

	cmd2, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 2 during outage",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "failed")

	// Assert existing actor binding and credentials were preserved intact.
	cb2, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil {
		t.Fatalf("GetChatBinding after outage: %v", err)
	}
	if cb2.ActiveActorUID == nil || *cb2.ActiveActorUID != actor1UID || cb2.ActiveActorName == nil || *cb2.ActiveActorName != actor1Name {
		t.Fatalf("transient GetActor error must NOT clear actor binding: got uid=%v name=%v want %s/%s", cb2.ActiveActorUID, cb2.ActiveActorName, actor1UID, actor1Name)
	}
	if active, err := f.store.GetActiveByUID(ctx, actor1UID); err != nil || active == nil {
		t.Fatalf("transient GetActor error must NOT revoke actor credentials: active=%+v err=%v", active, err)
	}

	// Turn 3: outage clears -> reuses the exact same persistent actor without re-provisioning.
	spy.mu.Lock()
	spy.getActorErr = nil
	spy.mu.Unlock()

	cmd3, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 3 after recovery",
	})
	if err != nil {
		t.Fatalf("Submit(3): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd3.ID, chat.ID, "completed")
	cb3, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb3.ActiveActorUID == nil || *cb3.ActiveActorUID != actor1UID {
		t.Fatalf("expected turn 3 to reuse actor %s, got %+v err=%v", actor1UID, cb3, err)
	}

	// Turn 4: confirmed NotFound (actor deleted upstream) cleanly revokes old binding and provisions a fresh actor.
	if err := f.mockSub.DeleteActor(ctx, "guild", actor1Name); err != nil {
		t.Fatalf("DeleteActor: %v", err)
	}
	cmd4, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 4 after confirmed NotFound",
	})
	if err != nil {
		t.Fatalf("Submit(4): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd4.ID, chat.ID, "completed")

	cb4, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb4.ActiveActorUID == nil || *cb4.ActiveActorUID == actor1UID {
		t.Fatalf("expected NotFound to provision fresh actor replacing %s, got %+v err=%v", actor1UID, cb4, err)
	}
	if active, err := f.store.GetActiveByUID(ctx, actor1UID); err == nil && active != nil {
		t.Fatalf("expected old actor %s binding to be revoked after NotFound", actor1UID)
	}
}

func TestMCPPolicyModeAndIntegrationsEnforced(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// 1. UpsertProfile rejects unknown mcp_policy.mode.
	badProf := *f.profile
	badProf.MCPPolicy.Mode = "bogus_mode"
	if _, err := f.store.UpsertProfile(ctx, badProf); err == nil {
		t.Fatal("expected UpsertProfile to reject invalid mcp_policy.mode")
	}

	// 2. Mode "allowlist" with integrations ["slack"] restricts both actor_bindings and ConfigureSessionRequest.
	prof := *f.profile
	prof.MCPPolicy = runtime.MCPPolicy{
		Mode:         "allowlist",
		Integrations: []string{"slack"},
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(allowlist): %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "slack-only turn",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	cb1, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb1.ActiveActorUID == nil {
		t.Fatalf("GetChatBinding(1): %+v err=%v", cb1, err)
	}
	ab1, err := f.store.GetActiveByUID(ctx, *cb1.ActiveActorUID)
	if err != nil || ab1 == nil {
		t.Fatalf("GetActiveByUID(1): %v", err)
	}
	if len(ab1.ToolAllowlist) != 1 || ab1.ToolAllowlist[0] != "slack:*" {
		t.Fatalf("expected actor_bindings.tool_allowlist=[slack:*], got %v", ab1.ToolAllowlist)
	}
	if !gateway.ToolPermittedByPolicy(ab1.ToolAllowlist, ab1.ToolDenylist, "slack", "post_message") {
		t.Fatal("expected slack:post_message to be permitted")
	}
	if gateway.ToolPermittedByPolicy(ab1.ToolAllowlist, ab1.ToolDenylist, "github", "list_repos") {
		t.Fatal("expected github:list_repos to be blocked by integrations allowlist")
	}

	f.harnessSrv.mu.Lock()
	cfg1 := f.harnessSrv.configs[len(f.harnessSrv.configs)-1]
	f.harnessSrv.mu.Unlock()
	var gwAllowed1 []string
	for _, srv := range cfg1.GetMcpServers() {
		if srv.GetName() == "guild-gateway" {
			gwAllowed1 = srv.GetAllowedTools()
		}
	}
	if len(gwAllowed1) != 1 || gwAllowed1[0] != "slack:*" {
		t.Fatalf("expected ConfigureSession guild-gateway AllowedTools=[slack:*], got %v", gwAllowed1)
	}

	// 3. Switching to mode "none" replaces the actor and enforces DenyAllToolAllowlistSentinel.
	prof.MCPPolicy = runtime.MCPPolicy{Mode: "none"}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(none): %v", err)
	}
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "none-mode turn",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	cb2, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb2.ActiveActorUID == nil || *cb2.ActiveActorUID == *cb1.ActiveActorUID {
		t.Fatalf("expected actor replacement when mcp_policy.mode changed to none: old=%s new=%v", *cb1.ActiveActorUID, cb2.ActiveActorUID)
	}
	ab2, err := f.store.GetActiveByUID(ctx, *cb2.ActiveActorUID)
	if err != nil || ab2 == nil {
		t.Fatalf("GetActiveByUID(2): %v", err)
	}
	if len(ab2.ToolAllowlist) != 1 || ab2.ToolAllowlist[0] != runtime.DenyAllToolAllowlistSentinel {
		t.Fatalf("expected deny-all sentinel on mode=none, got %v", ab2.ToolAllowlist)
	}
	if gateway.ToolPermittedByPolicy(ab2.ToolAllowlist, ab2.ToolDenylist, "slack", "post_message") {
		t.Fatal("expected mode=none to deny slack:post_message")
	}

	// 4. Mode "denylist" with integrations ["github"] appends github:* to tool_denylist and !github:* to ConfigureSession.
	prof.MCPPolicy = runtime.MCPPolicy{
		Mode:         "denylist",
		Integrations: []string{"github"},
		ToolDenylist: []string{"slack:delete_channel"},
	}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile(denylist): %v", err)
	}
	cmd3, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "denylist-mode turn",
	})
	if err != nil {
		t.Fatalf("Submit(3): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd3.ID, chat.ID, "completed")

	cb3, err := f.store.GetChatBinding(ctx, chat.ID)
	if err != nil || cb3.ActiveActorUID == nil {
		t.Fatalf("GetChatBinding(3): %+v err=%v", cb3, err)
	}
	ab3, err := f.store.GetActiveByUID(ctx, *cb3.ActiveActorUID)
	if err != nil || ab3 == nil {
		t.Fatalf("GetActiveByUID(3): %v", err)
	}
	if gateway.ToolPermittedByPolicy(ab3.ToolAllowlist, ab3.ToolDenylist, "github", "list_repos") {
		t.Fatal("expected denylist mode to block github:list_repos")
	}
	if gateway.ToolPermittedByPolicy(ab3.ToolAllowlist, ab3.ToolDenylist, "slack", "delete_channel") {
		t.Fatal("expected explicit tool_denylist to block slack:delete_channel")
	}
	if !gateway.ToolPermittedByPolicy(ab3.ToolAllowlist, ab3.ToolDenylist, "slack", "post_message") {
		t.Fatal("expected denylist mode to allow slack:post_message")
	}
}

func TestCancelSubagentDuringInFlightProvisioning(t *testing.T) {
	runCase := func(t *testing.T, ignoreCtxInProvision bool) {
		f := setupRuntimeTest(t)
		ctx := context.Background()
		_ = f.rt.Close()

		spy := &substrateSpyManager{Manager: f.mockSub}
		rt := runtime.NewRuntime(
			runtime.RuntimeConfig{Atespace: "guild"},
			f.store,
			f.threadsStore,
			f.objects,
			spy,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
		t.Cleanup(func() { _ = rt.Close() })

		provEntered := make(chan struct{})
		releaseProv := make(chan struct{})
		var enteredOnce sync.Once
		var provCtxCancelled atomic.Bool
		spy.mu.Lock()
		spy.onProvisionActor = func(pCtx context.Context, spec substrate.ActorSpec, next func(context.Context, substrate.ActorSpec) (*substrate.ActorHandle, error)) (*substrate.ActorHandle, error) {
			if spec.NamePrefix == "sub" {
				if ignoreCtxInProvision {
					// Simulate provisioning completing (including OnCreated persisting actor_bindings)
					// right as CancelSubagent fires before ProvisionActor returns handle.
					origOnCreated := spec.OnCreated
					spec.OnCreated = func(cbCtx context.Context, h *substrate.ActorHandle) error {
						if err := origOnCreated(cbCtx, h); err != nil {
							return err
						}
						enteredOnce.Do(func() { close(provEntered) })
						<-releaseProv
						return nil
					}
					return next(context.Background(), spec)
				}
				enteredOnce.Do(func() { close(provEntered) })
				select {
				case <-pCtx.Done():
					provCtxCancelled.Store(true)
					return nil, pCtx.Err()
				case <-time.After(4 * time.Second):
					return next(pCtx, spec)
				}
			}
			return next(pCtx, spec)
		}
		spy.mu.Unlock()

		var childExecuted atomic.Int32
		var parentSawRejected atomic.Bool
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			if st.GetUserText() == "do work" {
				childExecuted.Add(1)
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
							FinalText: "should never execute",
						},
					},
				})
			}
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "spawn-cancel-prov-1",
						Role:      "Researcher",
						Prompt:    "do work",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			})
			reply, err := stream.Recv()
			if err == nil && reply.GetSubagentSpawned() != nil && !reply.GetSubagentSpawned().GetAccepted() {
				parentSawRejected.Store(true)
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "parent completed cleanly",
					},
				},
			})
		}

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		cmd, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
			MessageID: crypto.UUIDv7(),
			Content:   "spawn subagent to cancel during provisioning",
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}

		select {
		case <-provEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for child ProvisionActor to start")
		}

		// Find the spawning subagent_run_id in Postgres.
		var subRunID string
		if err := f.pool.QueryRow(ctx,
			`SELECT id::text FROM subagent_runs WHERE parent_chat_id = $1::uuid ORDER BY created_at DESC LIMIT 1`,
			chat.ID,
		).Scan(&subRunID); err != nil {
			t.Fatalf("query subagent_runs: %v", err)
		}

		cancelDone := make(chan error, 1)
		go func() {
			cancelDone <- rt.CancelSubagent(ctx, subRunID, "cancelled_during_provisioning")
		}()

		if ignoreCtxInProvision {
			// Give CancelSubagent a moment to set cancelRequested before releasing ProvisionActor.
			time.Sleep(100 * time.Millisecond)
			close(releaseProv)
		}

		select {
		case cerr := <-cancelDone:
			if cerr != nil {
				t.Fatalf("CancelSubagent returned error: %v", cerr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("CancelSubagent blocked too long (should cancel provisioning immediately without waiting CancelGracePeriod)")
		}

		// Immediately upon CancelSubagent returning, DB status must be cancelled, bindings revoked,
		// and any created subagent actor deleted.
		sub, err := f.store.GetSubagentRun(ctx, subRunID)
		if err != nil {
			t.Fatalf("GetSubagentRun: %v", err)
		}
		if sub.Status != "cancelled" {
			t.Fatalf("expected subagent status 'cancelled', got %q", sub.Status)
		}
		var unrevokedBindings int
		if err := f.pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM actor_bindings WHERE subagent_run_id = $1::uuid AND revoked_at IS NULL`,
			subRunID,
		).Scan(&unrevokedBindings); err != nil {
			t.Fatalf("query actor_bindings: %v", err)
		}
		if unrevokedBindings != 0 {
			t.Fatalf("expected 0 unrevoked actor_bindings for cancelled subagent, got %d", unrevokedBindings)
		}
		if sub.ActorName != nil && *sub.ActorName != "" {
			if _, gerr := f.mockSub.GetActor(ctx, "guild", *sub.ActorName); gerr == nil {
				t.Fatalf("expected cancelled subagent actor %q to be deleted", *sub.ActorName)
			}
		}

		waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
		if childExecuted.Load() != 0 {
			t.Fatalf("expected cancelled child subagent to execute 0 times, got %d", childExecuted.Load())
		}
		if !parentSawRejected.Load() {
			t.Fatal("expected parent to receive SubagentSpawned{Accepted: false}")
		}
		if !ignoreCtxInProvision && !provCtxCancelled.Load() {
			t.Fatal("expected ProvisionActor context to be cancelled immediately by CancelSubagent")
		}
	}

	t.Run("ctx_cancelled_during_provision", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("provision_completed_racing_cancel", func(t *testing.T) {
		runCase(t, true)
	})
}

func TestRunSSEReconnectAfterReplayEvictionEmitsResyncAndTerminal(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{Delta: "durable output after restart"}},
		})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "durable output after restart",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "complete then simulate server restart",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Simulate server restart / in-memory hub eviction with a fresh Runtime whose runStreams map is empty.
	rtRestarted := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rtRestarted.Close() })

	h := runtime.NewHandler(rtRestarted, f.store, f.threadsStore)
	mux := http.NewServeMux()
	withAlice := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	h.RegisterRoutes(mux, withAlice, withAlice, withAlice)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, lastEventID := range []string{"", "1"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/runs/"+cmd.ID+"/events", nil)
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /events (Last-Event-ID=%q): %v", lastEventID, err)
		}
		rawBody, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 OK, got %d body=%s", resp.StatusCode, string(rawBody))
		}
		body := string(rawBody)
		if strings.TrimSpace(body) == "" {
			t.Fatalf("expected non-empty SSE fallback stream for evicted run (Last-Event-ID=%q)", lastEventID)
		}
		if !strings.Contains(body, "event: resync\n") || !strings.Contains(body, `"reason":"replay_unavailable"`) {
			t.Fatalf("expected resync replay_unavailable event (Last-Event-ID=%q), got:\n%s", lastEventID, body)
		}
		if !strings.Contains(body, "event: completed\n") || !strings.Contains(body, `"status":"completed"`) || !strings.Contains(body, `"reconstructed":true`) || !strings.Contains(body, "durable output after restart") {
			t.Fatalf("expected reconstructed terminal completed event (Last-Event-ID=%q), got:\n%s", lastEventID, body)
		}
	}
}

func TestRecoveryReplaysConsumedApprovalDecisionToHarness(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var attempts atomic.Int32
	var harnessReceivedApproved atomic.Bool
	approvalPersisted := make(chan struct{})
	var persistedOnce sync.Once

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		attempt := attempts.Add(1)
		if st.GetResumeAfterSeq() < 1 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ApprovalRequest{
					ApprovalRequest: &harnesspb.ApprovalRequest{
						ApprovalId:    "appr-consumed-1",
						CallId:        "call-consumed-1",
						ServerName:    "guild-personal",
						ToolName:      "personal_write",
						ArgumentsJson: `{"path":"/tmp/note.txt"}`,
					},
				},
			})
		}
		if attempt == 1 {
			persistedOnce.Do(func() { close(approvalPersisted) })
			// Hold stream open while rt1 crashes before ApprovalDecision is sent.
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		// Recovered attempt: block waiting for replayed ApprovalDecision on the stream.
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		dec := frame.GetApprovalDecision()
		if dec != nil && dec.GetApprovalId() == "appr-consumed-1" && dec.GetApproved() {
			harnessReceivedApproved.Store(true)
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "unblocked after consumed approval",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "run personal tool requiring approval",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case <-approvalPersisted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ApprovalRequest")
	}

	// Wait until approval_request + dispatch_approvals + last_harness_seq>=1 are committed.
	var reqEvID, scopedCallID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var seq int64
		_ = f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&seq)
		err := f.pool.QueryRow(ctx,
			`SELECT id::text, payload->>'call_id' FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_request' LIMIT 1`,
			chat.ID,
		).Scan(&reqEvID, &scopedCallID)
		if err == nil && reqEvID != "" && seq >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if reqEvID == "" || scopedCallID == "" {
		t.Fatal("expected durable approval_request event in thread_events")
	}

	// Simulate crash right after decision + ClaimDispatchApproval (consumed_at != nil),
	// BEFORE ApprovalDecision was sent over the harness stream.
	_ = f.rt.Close()
	decBytes, _ := json.Marshal(map[string]any{
		"type":     "approval_decision",
		"call_id":  scopedCallID,
		"approved": true,
		"reason":   "user approved",
	})
	if err := db.WithTx(ctx, f.pool, func(tx pgx.Tx) error {
		_, _, err := threads.AppendEventTx(ctx, tx, chat.ID, crypto.UUIDv7(), "approval_decision", decBytes)
		return err
	}); err != nil {
		t.Fatalf("append approval_decision: %v", err)
	}
	if _, err := f.store.ResolveDispatchApproval(ctx, reqEvID, true, &f.alice.ID, "user approved"); err != nil {
		t.Fatalf("ResolveDispatchApproval: %v", err)
	}
	claimed, err := f.store.ClaimDispatchApproval(ctx, reqEvID)
	if err != nil || claimed == nil || claimed.ConsumedAt == nil {
		t.Fatalf("ClaimDispatchApproval: claimed=%+v err=%v", claimed, err)
	}

	// Restart Runtime and recover: recovery MUST still replay ApprovalDecision to unblock harness.
	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
	if !harnessReceivedApproved.Load() {
		t.Fatal("expected recovery to replay ApprovalDecision even though dispatch_approvals.consumed_at was already set")
	}
}

func TestDelayedGatewayUsageBindsToIssuingRunWhenNextTurnRunning(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var mu sync.Mutex
	seenRunIDHeaders := make(map[string]string)
	turn2Running := make(chan struct{})
	releaseTurn2 := make(chan struct{})
	var turn2Once sync.Once
	var turnCount atomic.Int32

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		n := turnCount.Add(1)
		if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
			if vals := md.Get("x-guild-run-id"); len(vals) > 0 {
				mu.Lock()
				seenRunIDHeaders[st.GetTurnId()] = vals[0]
				mu.Unlock()
			}
		}
		if n == 1 {
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{InputTokens: 120, OutputTokens: 30, Model: "gpt-5"},
				},
			})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "turn 1 reply"},
				},
			})
		}
		if n == 2 {
			turn2Once.Do(func() { close(turn2Running) })
			<-releaseTurn2
			_ = stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{InputTokens: 200, OutputTokens: 50, Model: "gpt-5"},
				},
			})
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "turn 2 reply"},
				},
			})
		}
		// Turn on otherChat for spoofed run-id check.
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{InputTokens: 77, OutputTokens: 11, Model: "gpt-5"},
			},
		})
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "other chat reply"},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	// Turn 1 settles first (writing substrate:<cmd1.ID> fallback row).
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 1",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	// Turn 2 is already running on the SAME chat before Turn 1's delayed gateway usage commits!
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn 2",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	select {
	case <-turn2Running:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 2 to enter running state")
	}

	// Verify Runtime propagated x-guild-run-id on gRPC metadata for both turns.
	mu.Lock()
	gotRun1, gotRun2 := seenRunIDHeaders[cmd1.ID], seenRunIDHeaders[cmd2.ID]
	mu.Unlock()
	if gotRun1 != cmd1.ID || gotRun2 != cmd2.ID {
		t.Fatalf("expected x-guild-run-id metadata %s/%s, got %q/%q", cmd1.ID, cmd2.ID, gotRun1, gotRun2)
	}

	// Also seed a separate chat's run to verify cross-thread spoofed X-Guild-Run-Id is rejected.
	otherChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(other): %v", err)
	}
	otherCmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, otherChat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "other chat turn",
	})
	if err != nil {
		t.Fatalf("Submit(other): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, otherCmd.ID, otherChat.ID, "completed")

	// Now Turn 1's delayed gateway usage commits with X-Guild-Run-Id == cmd1.ID while Turn 2 is running.
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	gwStore := gateway.NewStore(f.pool, masterKey)
	in1, out1 := int64(120), int64(30)
	cost1 := 0.0025
	if err := gwStore.RecordLLMUsageForChatRun(ctx, f.orgID, f.alice.ID, chat.ID, cmd1.ID, "openai", "gpt-5", &in1, &out1, nil, nil, &cost1); err != nil {
		t.Fatalf("RecordLLMUsageForChatRun(turn1): %v", err)
	}

	// Verify Turn 1's substrate fallback row was replaced by ONE gateway row bound strictly to cmd1.ID,
	// and Turn 2 has 0 usage rows attached.
	var turn1SubCount, turn1GwCount, turn2GwCount int
	if err := f.pool.QueryRow(ctx, `
		SELECT
		  COUNT(*) FILTER (WHERE execution_key = $3),
		  COUNT(*) FILTER (WHERE source = 'gateway' AND run_id = $4::uuid),
		  COUNT(*) FILTER (WHERE source = 'gateway' AND run_id = $5::uuid)
		FROM usage_events
		WHERE org_id = $1::uuid AND chat_id = $2::uuid
	`, f.orgID, chat.ID, "substrate:"+cmd1.ID, cmd1.ID, cmd2.ID).Scan(&turn1SubCount, &turn1GwCount, &turn2GwCount); err != nil {
		t.Fatalf("query turn1/turn2 usage: %v", err)
	}
	if turn1SubCount != 0 || turn1GwCount != 1 || turn2GwCount != 0 {
		t.Fatalf("expected turn1 fallback=0 gateway=1 and turn2 gateway=0, got %d/%d/%d", turn1SubCount, turn1GwCount, turn2GwCount)
	}

	// Release Turn 2 -> Turn 2 settles with its own substrate fallback row (NOT suppressed by Turn 1's late gateway row!),
	// then Turn 2's gateway commit replaces substrate:<cmd2.ID>.
	close(releaseTurn2)
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")

	var turn2SubBefore int
	if err := f.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM usage_events WHERE org_id = $1::uuid AND execution_key = $2`,
		f.orgID, "substrate:"+cmd2.ID,
	).Scan(&turn2SubBefore); err != nil {
		t.Fatalf("query turn2 fallback before gw: %v", err)
	}
	if turn2SubBefore != 1 {
		t.Fatalf("expected Turn 2 to write its own fallback row despite Turn 1's late gateway row, got %d", turn2SubBefore)
	}

	in2, out2 := int64(200), int64(50)
	cost2 := 0.004
	if err := gwStore.RecordLLMUsageForChatRun(ctx, f.orgID, f.alice.ID, chat.ID, cmd2.ID, "openai", "gpt-5", &in2, &out2, nil, nil, &cost2); err != nil {
		t.Fatalf("RecordLLMUsageForChatRun(turn2): %v", err)
	}

	var turn2SubAfter, turn2GwAfter int
	if err := f.pool.QueryRow(ctx, `
		SELECT
		  COUNT(*) FILTER (WHERE execution_key = $3),
		  COUNT(*) FILTER (WHERE source = 'gateway' AND run_id = $4::uuid AND input_tokens = 200 AND output_tokens = 50)
		FROM usage_events
		WHERE org_id = $1::uuid AND chat_id = $2::uuid
	`, f.orgID, chat.ID, "substrate:"+cmd2.ID, cmd2.ID).Scan(&turn2SubAfter, &turn2GwAfter); err != nil {
		t.Fatalf("query turn2 after gw: %v", err)
	}
	if turn2SubAfter != 0 || turn2GwAfter != 1 {
		t.Fatalf("expected Turn 2 fallback=0 and gateway=1 (200/50), got %d/%d", turn2SubAfter, turn2GwAfter)
	}

	// Spoofed X-Guild-Run-Id pointing to otherChat's run must NOT bind to otherCmd or delete otherChat's fallback row.
	if err := gwStore.RecordLLMUsageForChatRun(ctx, f.orgID, f.alice.ID, chat.ID, otherCmd.ID, "openai", "gpt-5", &in1, &out1, nil, nil, &cost1); err != nil {
		t.Fatalf("RecordLLMUsageForChatRun(spoofed): %v", err)
	}
	var otherSubCount, otherGwCount int
	if err := f.pool.QueryRow(ctx, `
		SELECT
		  COUNT(*) FILTER (WHERE execution_key = $2),
		  COUNT(*) FILTER (WHERE source = 'gateway' AND run_id = $3::uuid)
		FROM usage_events
		WHERE org_id = $1::uuid
	`, f.orgID, "substrate:"+otherCmd.ID, otherCmd.ID).Scan(&otherSubCount, &otherGwCount); err != nil {
		t.Fatalf("query spoofed check: %v", err)
	}
	if otherSubCount != 1 || otherGwCount != 0 {
		t.Fatalf("spoofed X-Guild-Run-Id must not touch otherChat run: fallback=%d gw=%d", otherSubCount, otherGwCount)
	}
}

func TestApprovalSettlementPrefersDurableDecisionOverRacedCache(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	gotDecision := make(chan *harnesspb.ApprovalDecision, 1)
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		_ = stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "appr-race-1",
					CallId:        "call-race-1",
					ServerName:    "guild-gateway",
					ToolName:      "github_delete_repo",
					ArgumentsJson: `{"repo":"example/app"}`,
				},
			},
		})
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		if dec := frame.GetApprovalDecision(); dec != nil {
			gotDecision <- dec
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "handled decision",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "trigger concurrent approval race",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	scopedCallID := "runtime:" + cmd.ID + ":call-race-1"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := f.threadsStore.HasApprovalRequest(ctx, chat.ID, scopedCallID); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Simulate the concurrent Allow/Deny race:
	// 1. Client B (Allow) calls RecordApproval BEFORE Client A settles, AND
	// 2. Client A (Deny) wins durable SettleApproval in Postgres, AND
	// 3. Client B (Allow) also races RecordApproval AFTER Client A settles!
	if err := f.rt.RecordApproval(ctx, chat.ID, scopedCallID, true); err != nil {
		t.Fatalf("RecordApproval(pre-settle allow): %v", err)
	}
	denyReason := "denied by reviewer 1"
	settled, appended, err := f.threadsStore.SettleApproval(ctx, chat.ID, scopedCallID, func(_ bool) threads.ApprovalDecision {
		return threads.ApprovalDecision{
			CallID:   scopedCallID,
			Approved: false,
			Reason:   &denyReason,
			Expired:  false,
		}
	})
	if err != nil || !appended || settled.Approved {
		t.Fatalf("expected Deny to win SettleApproval, got dec=%+v appended=%v err=%v", settled, appended, err)
	}
	if err := f.rt.RecordApproval(ctx, chat.ID, scopedCallID, true); err != nil {
		t.Fatalf("RecordApproval(post-settle allow): %v", err)
	}
	// ResolveApproval MUST deliver the durable Deny decision rather than the cached Allow.
	if err := f.rt.ResolveApproval(ctx, chat.ID, scopedCallID); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}

	select {
	case dec := <-gotDecision:
		if dec.GetApproved() {
			t.Fatalf("expected harness to receive durable Deny (approved=false), got approved=true: %+v", dec)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ApprovalDecision on harness stream")
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Verify dispatch_approvals never recorded approved=true (no approved receipt minted).
	reqEvID := runtime.RuntimeEventID("approval-request:" + chat.ID + ":" + scopedCallID)
	var approvedVal *bool
	if err := f.pool.QueryRow(ctx,
		`SELECT approved FROM dispatch_approvals WHERE request_event_id = $1::uuid`,
		reqEvID,
	).Scan(&approvedVal); err != nil {
		t.Fatalf("query dispatch_approvals: %v", err)
	}
	if approvedVal == nil || *approvedVal {
		t.Fatalf("expected dispatch_approvals.approved=false, got %v", approvedVal)
	}
}

func TestUnattendedRoutineSubmitEnforcesProfileAllowedRoles(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Configure the org default routine profile as routine-only (available_in_work=false)
	// restricted to allowed_roles=["ops-runner"].
	defProf := *f.profile
	defProf.AvailableInWork = false
	defProf.IsDefaultRoutine = true
	defProf.AllowedRoles = []string{"ops-runner"}
	if _, err := f.store.UpsertProfile(ctx, defProf); err != nil {
		t.Fatalf("UpsertProfile(default routine): %v", err)
	}
	if _, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           f.orgID,
		Slug:            "sec-routine",
		Label:           "Security Routine",
		HarnessID:       f.harness.ID,
		ModelRoute:      "gpt-5",
		AvailableInWork: false,
		AllowedRoles:    []string{"sec-only"},
	}); err != nil {
		t.Fatalf("UpsertProfile(sec-routine): %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// 1. Alice has no OIDC roles: omitted profile (org default routine) MUST be rejected with 403.
	if _, err := f.pool.Exec(ctx, `UPDATE users SET oidc_roles = '{}' WHERE id = $1::uuid`, f.alice.ID); err != nil {
		t.Fatalf("clear alice roles: %v", err)
	}
	if _, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID:  crypto.UUIDv7(),
		Content:    "unattended default routine",
		Unattended: true,
	}); err == nil {
		t.Fatal("expected unattended submit against restricted default routine profile to be rejected")
	} else {
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden, got %v", err)
		}
	}

	// 2. Explicit restricted profile MUST also be rejected when owner lacks role.
	if _, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID:   crypto.UUIDv7(),
		Content:     "unattended explicit routine",
		KagentAgent: "sec-routine",
		Unattended:  true,
	}); err == nil {
		t.Fatal("expected unattended submit against explicit restricted profile to be rejected")
	} else {
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden for explicit routine profile, got %v", err)
		}
	}

	// 3. Grant Alice "ops-runner": unattended submit against default routine profile (even with
	// available_in_work=false) MUST succeed!
	if _, err := f.pool.Exec(ctx, `UPDATE users SET oidc_roles = ARRAY['ops-runner'] WHERE id = $1::uuid`, f.alice.ID); err != nil {
		t.Fatalf("grant alice ops-runner: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID:  crypto.UUIDv7(),
		Content:    "authorized unattended routine",
		Unattended: true,
	})
	if err != nil {
		t.Fatalf("expected authorized unattended routine submit to succeed, got %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// 4. Revoke Alice's "ops-runner" role: subsequent unattended run on the same delivery thread MUST be rejected!
	if _, err := f.pool.Exec(ctx, `UPDATE users SET oidc_roles = '{}' WHERE id = $1::uuid`, f.alice.ID); err != nil {
		t.Fatalf("revoke alice ops-runner: %v", err)
	}
	if _, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID:  crypto.UUIDv7(),
		Content:    "post-revocation unattended routine",
		Unattended: true,
	}); err == nil {
		t.Fatal("expected unattended routine submit after role revocation to be rejected")
	} else {
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden after role revocation, got %v", err)
		}
	}
}

func TestApprovalRequiredToolsPropagatedToAllMCPServers(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	rt := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:                "guild",
			GatewayBaseURL:          "http://guild-gateway.guild.svc/v1",
			GatewayMCPURL:           "http://guild-gateway.guild.svc/mcp",
			SelfBaseURL:             "http://guild-server.guild.svc:8080",
			GuildToolsMCPURL:        "http://guild.internal/api/v1/internal/guild-tools",
			MachineToolsMCPURL:      "http://guild.internal/api/v1/internal/machine-tools",
			MachineWriteToolsMCPURL: "http://guild.internal/api/v1/internal/machine-tools-write",
			PersonalMCPURL:          "http://guild.internal/api/v1/internal/personal-mcp",
		},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt.Close() })

	prof := *f.profile
	prof.MCPPolicy.ApprovalRequiredTools = []string{"thread_search", "project_read"}
	if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "verify approval_required_tools across all MCP servers",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	f.harnessSrv.mu.Lock()
	var lastCfg *harnesspb.ConfigureSessionRequest
	if len(f.harnessSrv.configs) > 0 {
		lastCfg = f.harnessSrv.configs[len(f.harnessSrv.configs)-1]
	}
	f.harnessSrv.mu.Unlock()
	if lastCfg == nil {
		t.Fatal("expected ConfigureSessionRequest")
	}

	wantServers := map[string]bool{
		"guild-gateway":       false,
		"guild-tools":         false,
		"guild-machine":       false,
		"guild-machine-write": false,
		"guild-personal":      false,
	}
	for _, srv := range lastCfg.GetMcpServers() {
		if _, tracked := wantServers[srv.GetName()]; !tracked {
			continue
		}
		wantServers[srv.GetName()] = true
		got := srv.GetApprovalRequiredTools()
		if len(got) != 2 || got[0] != "thread_search" || got[1] != "project_read" {
			t.Fatalf("MCP server %q ApprovalRequiredTools = %v, want [thread_search project_read]", srv.GetName(), got)
		}
	}
	for name, seen := range wantServers {
		if !seen {
			t.Fatalf("expected MCP server %q in ConfigureSessionRequest", name)
		}
	}
}

func TestSubagentAllowlistIntersectionPreservesQualification(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	cases := []struct {
		name        string
		parentAllow []string
		spawnAllow  []string
	}{
		{
			name:        "qualified_parent_underscore_child",
			parentAllow: []string{"docs:list_items"},
			spawnAllow:  []string{"docs_list_items"},
		},
		{
			name:        "underscore_parent_qualified_child",
			parentAllow: []string{"docs_list_items"},
			spawnAllow:  []string{"docs:list_items"},
		},
		{
			name:        "wildcard_parent_underscore_child",
			parentAllow: []string{"docs:*"},
			spawnAllow:  []string{"docs_list_items"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prof := *f.profile
			prof.MCPPolicy.ToolAllowlist = tc.parentAllow
			prof.SubagentPolicy.Enabled = true
			if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
				t.Fatalf("UpsertProfile: %v", err)
			}

			var subRunID atomic.Value
			f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
				st := first.GetStartTurn()
				if st.GetUserText() == "list docs" {
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: st.GetTurnId(),
						Event: &harnesspb.ServerFrame_TurnCompleted{
							TurnCompleted: &harnesspb.TurnCompleted{
								Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
								FinalText: "child done",
							},
						},
					})
				}
				_ = stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId:     "req-" + tc.name,
							Role:          "Worker",
							Prompt:        "list docs",
							Mode:          harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
							ToolAllowlist: tc.spawnAllow,
						},
					},
				})
				for {
					in, err := stream.Recv()
					if err != nil {
						return err
					}
					if sp := in.GetSubagentSpawned(); sp != nil {
						if !sp.GetAccepted() {
							t.Errorf("spawn rejected: %s", sp.GetErrorMessage())
							break
						}
						subRunID.Store(sp.GetSubagentRunId())
					}
					if upd := in.GetSubagentUpdate(); upd != nil {
						break
					}
				}
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
							FinalText: "parent done",
						},
					},
				})
			}

			chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
			if err != nil {
				t.Fatalf("CreateChat: %v", err)
			}
			cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
				MessageID: crypto.UUIDv7(),
				Content:   "spawn child",
			})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

			id, _ := subRunID.Load().(string)
			if id == "" {
				t.Fatal("expected subagent_run_id")
			}
			sr, err := f.store.GetSubagentRun(ctx, id)
			if err != nil {
				t.Fatalf("GetSubagentRun: %v", err)
			}
			if len(sr.ToolAllowlist) != 1 || sr.ToolAllowlist[0] != "docs:list_items" {
				t.Fatalf("expected explicitly qualified allowlist [docs:list_items], got %v", sr.ToolAllowlist)
			}
			if !gateway.ToolAllowedByAllowlist(sr.ToolAllowlist, "docs", "list_items") {
				t.Fatal("expected docs:list_items to be allowed")
			}
			if gateway.ToolAllowedByAllowlist(sr.ToolAllowlist, "other", "docs_list_items") {
				t.Fatal("qualified allowlist must NOT allow raw tool docs_list_items on another integration")
			}
		})
	}
}

func TestRecoveryDestroysOrphanedSubagentActors(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	parentChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(parent): %v", err)
	}
	tmplName, err := f.mockSub.EnsureActorTemplate(ctx, substrate.TemplateSpec{
		Atespace:      "guild",
		HarnessName:   "general",
		Image:         testHarnessImage,
		CPUMillicores: substrate.DefaultCPUMillicores,
		MemoryBytes:   substrate.DefaultMemoryBytes,
	})
	if err != nil {
		t.Fatalf("EnsureActorTemplate: %v", err)
	}
	egress := &ateapipb.EgressPolicy{}

	// Seed two orphaned subagents whose Substrate Actors survived an abrupt server crash:
	// 1. orphanWithCmd: has a running child turn_commands row (handled by recoverRunningTurn)
	// 2. orphanNoCmd: active subagent_runs row with no running turn_commands row (handled by FailOrphanedActiveSubagentRuns sweep)
	seedOrphan := func(withRunningCmd bool) (subID, actorName, actorUID string) {
		t.Helper()
		subRun, _, err := f.store.ReserveSubagentRun(ctx, runtime.SubagentRunRow{
			OrgID:        f.orgID,
			ParentChatID: parentChat.ID,
			ProfileID:    &f.profile.ID,
			Role:         "Orphan",
			Prompt:       "running before crash",
			Mode:         "async",
			Depth:        1,
			Status:       "running",
		}, "", 10, 10)
		if err != nil {
			t.Fatalf("ReserveSubagentRun: %v", err)
		}
		childChatID, err := f.store.CreateChildChat(ctx, f.orgID, f.alice.ID, parentChat.ID, subRun.ID, f.profile.ID, "Orphan")
		if err != nil {
			t.Fatalf("CreateChildChat: %v", err)
		}
		handle, err := f.mockSub.ProvisionActor(ctx, substrate.ActorSpec{
			Atespace:     "guild",
			NamePrefix:   "sub",
			TemplateName: tmplName,
			EgressPolicy: egress,
		})
		if err != nil {
			t.Fatalf("ProvisionActor: %v", err)
		}
		if _, err := f.store.CreateActorBinding(ctx, runtime.ActorBindingRow{
			ActorUID:      handle.UID,
			Atespace:      handle.Atespace,
			ActorName:     handle.Name,
			OrgID:         f.orgID,
			UserID:        &f.alice.ID,
			Email:         f.alice.Email,
			Role:          f.alice.Role,
			ChatID:        &childChatID,
			SubagentRunID: &subRun.ID,
			ProfileID:     &f.profile.ID,
		}); err != nil {
			t.Fatalf("CreateActorBinding: %v", err)
		}
		if err := f.store.BindChatActor(ctx, childChatID, f.profile.ID, handle.UID, handle.Name); err != nil {
			t.Fatalf("BindChatActor: %v", err)
		}
		if err := f.store.UpdateSubagentActor(ctx, subRun.ID, childChatID, handle.UID, handle.Name); err != nil {
			t.Fatalf("UpdateSubagentActor: %v", err)
		}
		if withRunningCmd {
			cmdID := crypto.UUIDv7()
			if _, err := f.pool.Exec(ctx, `
				INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_and_send, kind, profile_id, subagent_run_id)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, '{}'::jsonb, 'running', $5, $6, false, 'user_message', $7::uuid, $8::uuid)
			`, cmdID, f.orgID, f.alice.ID, childChatID, "runtime:"+cmdID, cmdID, f.profile.ID, subRun.ID); err != nil {
				t.Fatalf("insert running child turn_command: %v", err)
			}
		}
		return subRun.ID, handle.Name, handle.UID
	}

	sub1ID, actor1Name, actor1UID := seedOrphan(true)
	sub2ID, actor2Name, actor2UID := seedOrphan(false)

	// Start a fresh Runtime and run restart recovery.
	rtRecovered := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rtRecovered.Close() })
	if err := rtRecovered.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	for _, tc := range []struct {
		label     string
		subID     string
		actorName string
		actorUID  string
	}{
		{"with_running_cmd", sub1ID, actor1Name, actor1UID},
		{"orphan_sweep", sub2ID, actor2Name, actor2UID},
	} {
		sr, err := f.store.GetSubagentRun(ctx, tc.subID)
		if err != nil {
			t.Fatalf("%s GetSubagentRun: %v", tc.label, err)
		}
		if sr.Status != "failed" {
			t.Fatalf("%s expected status=failed, got %q", tc.label, sr.Status)
		}
		if active, err := f.store.GetActiveByUID(ctx, tc.actorUID); err == nil && active != nil {
			t.Fatalf("%s expected actor binding %s to be revoked", tc.label, tc.actorUID)
		}
		if _, gerr := f.mockSub.GetActor(ctx, "guild", tc.actorName); gerr == nil {
			t.Fatalf("%s expected orphaned child actor %q to be deleted via DeleteActor", tc.label, tc.actorName)
		}
	}
}

func TestUpsertProfileByIDRejectsDuplicateSlugWithoutOverwritingOtherProfile(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	profA, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "alpha-profile",
		Label:      "Alpha Original",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
	})
	if err != nil {
		t.Fatalf("UpsertProfile(A): %v", err)
	}
	profB, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "beta-profile",
		Label:      "Beta Original",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
	})
	if err != nil {
		t.Fatalf("UpsertProfile(B): %v", err)
	}

	// Attempt to rename Profile A to Profile B's slug via UpsertProfile with explicit ID.
	renamedA := *profA
	renamedA.Slug = profB.Slug
	renamedA.Label = "Attempted Overwrite"
	if _, err := f.store.UpsertProfile(ctx, renamedA); err == nil {
		t.Fatal("expected UpsertProfile renaming A to B's slug to fail with conflict")
	} else {
		var apiErr *runtime.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
			t.Fatalf("expected 409 Conflict, got %v", err)
		}
	}

	// Verify BOTH Profile A and Profile B remain completely untouched.
	afterA, err := f.store.GetProfileByID(ctx, profA.ID)
	if err != nil {
		t.Fatalf("GetProfileByID(A): %v", err)
	}
	if afterA.Slug != "alpha-profile" || afterA.Label != "Alpha Original" {
		t.Fatalf("Profile A was unexpectedly modified: %+v", afterA)
	}
	afterB, err := f.store.GetProfileByID(ctx, profB.ID)
	if err != nil {
		t.Fatalf("GetProfileByID(B): %v", err)
	}
	if afterB.Slug != "beta-profile" || afterB.Label != "Beta Original" {
		t.Fatalf("Profile B was unexpectedly overwritten: %+v", afterB)
	}
}

func TestRecoveryReconcilesMissedUserMessageEvent(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	// Simulate crash right after AdmitNextTurn marked turn_commands running,
	// BEFORE persistUserMessage appended the user_message event to thread_events.
	cmdID := crypto.UUIDv7()
	payloadBytes, _ := json.Marshal(map[string]any{
		"user_message": "prompt lost before crash",
		"send_mode":    "queue",
	})
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_and_send, kind, profile_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, $5::jsonb, 'running', $6, $7, false, 'user_message', $8::uuid)
	`, cmdID, f.orgID, f.alice.ID, chat.ID, string(payloadBytes), "runtime:1", cmdID, f.profile.ID); err != nil {
		t.Fatalf("insert running command: %v", err)
	}

	// Verify zero user_message events exist prior to recovery.
	var beforeCount int
	if err := f.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'user_message'`,
		chat.ID,
	).Scan(&beforeCount); err != nil {
		t.Fatalf("count before: %v", err)
	}
	if beforeCount != 0 {
		t.Fatalf("expected 0 user_message events before recovery, got %d", beforeCount)
	}

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdID, chat.ID, "completed")

	var userPayload string
	if err := f.pool.QueryRow(ctx,
		`SELECT payload::text FROM thread_events WHERE chat_id = $1::uuid AND id = $2::uuid AND type = 'user_message'`,
		chat.ID, cmdID,
	).Scan(&userPayload); err != nil {
		t.Fatalf("expected recovery to reconcile missed user_message event: %v", err)
	}
	if !strings.Contains(userPayload, "prompt lost before crash") {
		t.Fatalf("unexpected recovered user_message payload: %s", userPayload)
	}
}

func TestDeduplicatedStopAndSendRetryDoesNotCancelReplacementTurn(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	turn1Started := make(chan struct{})
	turn2Started := make(chan struct{})
	releaseTurn2 := make(chan struct{})
	var turn1Once, turn2Once sync.Once
	var turn2SawCancel atomic.Bool

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		switch st.GetUserText() {
		case "turn-1":
			turn1Once.Do(func() { close(turn1Started) })
			for {
				in, err := stream.Recv()
				if err != nil {
					return err
				}
				if in.GetCancelTurn() != nil {
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: st.GetTurnId(),
						Event: &harnesspb.ServerFrame_TurnCompleted{
							TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED},
						},
					})
				}
			}
		case "turn-2-replacement":
			turn2Once.Do(func() { close(turn2Started) })
			cancelDone := make(chan struct{})
			go func() {
				defer close(cancelDone)
				for {
					in, err := stream.Recv()
					if err != nil {
						return
					}
					if in.GetCancelTurn() != nil {
						turn2SawCancel.Store(true)
						return
					}
				}
			}()
			<-releaseTurn2
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "replacement turn completed",
					},
				},
			})
		}
		return nil
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Start turn 1.
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "turn-1",
	})
	if err != nil {
		t.Fatalf("Submit(1): %v", err)
	}
	select {
	case <-turn1Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn 1 to start")
	}

	// Submit replacement turn 2 via stop_and_send.
	msg2ID := crypto.UUIDv7()
	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2ID,
		Content:   "turn-2-replacement",
		SendMode:  "stop_and_send",
	})
	if err != nil {
		t.Fatalf("Submit(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "cancelled")

	select {
	case <-turn2Started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for replacement turn 2 to start")
	}

	// Retry the IDENTICAL stop_and_send submission (same MessageID) while turn 2 is running.
	dedupCmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: msg2ID,
		Content:   "turn-2-replacement",
		SendMode:  "stop_and_send",
	})
	if err != nil {
		t.Fatalf("Submit(2 retry): %v", err)
	}
	if dedupCmd.ID != cmd2.ID {
		t.Fatalf("expected deduplicated command ID %s, got %s", cmd2.ID, dedupCmd.ID)
	}

	// Give any erroneously triggered async cancel a moment to fire, then release turn 2.
	time.Sleep(100 * time.Millisecond)
	close(releaseTurn2)
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, chat.ID, "completed")
	if turn2SawCancel.Load() {
		t.Fatal("deduplicated stop_and_send retry must NOT cancel the replacement turn")
	}
}

func TestUpsertProfileRejectsDisabledHarnessBinding(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	orgIDCopy := f.orgID
	disabledH, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &orgIDCopy,
		Slug:     "disabled-harness",
		Label:    "Disabled Harness",
		ImageRef: testHarnessImage,
		Enabled:  false,
	})
	if err != nil {
		t.Fatalf("UpsertHarness(disabled): %v", err)
	}

	// 1. Creating a new profile bound to a disabled harness MUST fail with 400.
	if _, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "bad-new-profile",
		Label:      "Bad New",
		HarnessID:  disabledH.ID,
		ModelRoute: "gpt-5",
	}); err == nil {
		t.Fatal("expected creating profile bound to disabled harness to fail")
	} else {
		var apiErr *runtime.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request, got %v", err)
		}
	}

	// 2. Switching an existing profile from an enabled harness to a disabled harness MUST fail with 400.
	rebound := *f.profile
	rebound.HarnessID = disabledH.ID
	if _, err := f.store.UpsertProfile(ctx, rebound); err == nil {
		t.Fatal("expected rebinding existing profile to disabled harness to fail")
	} else {
		var apiErr *runtime.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request on rebind, got %v", err)
		}
	}

	// 3. Editing unrelated fields on a profile already bound to a harness that was later disabled MUST succeed.
	tempH, err := f.store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &orgIDCopy,
		Slug:     "temp-enabled-harness",
		Label:    "Temp Enabled",
		ImageRef: testHarnessImage,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("UpsertHarness(temp): %v", err)
	}
	boundProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "bound-before-disable",
		Label:      "Bound Before Disable",
		HarnessID:  tempH.ID,
		ModelRoute: "gpt-5",
	})
	if err != nil {
		t.Fatalf("UpsertProfile(bound): %v", err)
	}
	tempH.Enabled = false
	if _, err := f.store.UpsertHarness(ctx, *tempH); err != nil {
		t.Fatalf("disable tempH: %v", err)
	}
	boundProf.Description = "updated description while harness disabled"
	if updated, err := f.store.UpsertProfile(ctx, *boundProf); err != nil {
		t.Fatalf("expected unrelated edit on profile keeping already-bound disabled harness to succeed, got %v", err)
	} else if updated.Description != "updated description while harness disabled" {
		t.Fatalf("unexpected description: %q", updated.Description)
	}
}

func TestSubmitHeadlessRunValidatesAttachments(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	otherChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(other): %v", err)
	}

	// Seed one valid attachment on chat and one on otherChat.
	validAtt, err := f.threadsStore.CreateUserAttachment(ctx, crypto.UUIDv7(), f.orgID, chat.ID, f.alice.ID, "notes.txt", "text/plain", 5, "att/valid")
	if err != nil {
		t.Fatalf("CreateUserAttachment(valid): %v", err)
	}
	otherAtt, err := f.threadsStore.CreateUserAttachment(ctx, crypto.UUIDv7(), f.orgID, otherChat.ID, f.alice.ID, "secret.txt", "text/plain", 6, "att/other")
	if err != nil {
		t.Fatalf("CreateUserAttachment(other): %v", err)
	}

	principal := &runtime.PrincipalInfo{
		UserID:        f.alice.ID,
		Email:         f.alice.Email,
		Role:          f.alice.Role,
		PrincipalKind: "human",
	}

	// 1. Nonexistent attachment ID without thread_id -> 400 Bad Request, zero runs admitted.
	if _, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, "", f.profile.Slug, "hi", []string{crypto.UUIDv7()}, true, nil, principal); err == nil {
		t.Fatal("expected headless run with attachment_ids and no thread_id to fail")
	} else {
		var apiErr *runtime.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request, got %v", err)
		}
	}

	// 2. Nonexistent attachment ID on existing thread -> 400 Bad Request.
	if _, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, chat.ID, f.profile.Slug, "hi", []string{crypto.UUIDv7()}, true, nil, principal); err == nil {
		t.Fatal("expected headless run with nonexistent attachment_id to fail")
	} else {
		var apiErr *runtime.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for nonexistent attachment, got %v", err)
		}
	}

	// 3. Cross-thread attachment ID -> 400 Bad Request.
	if _, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, chat.ID, f.profile.Slug, "hi", []string{otherAtt.ID}, true, nil, principal); err == nil {
		t.Fatal("expected headless run with cross-thread attachment_id to fail")
	} else {
		var apiErr *runtime.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for cross-thread attachment, got %v", err)
		}
	}

	// Verify zero turn_commands were admitted on chat from the 3 rejected attempts.
	var admittedCount int
	if err := f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM turn_commands WHERE chat_id = $1::uuid`, chat.ID).Scan(&admittedCount); err != nil {
		t.Fatalf("count turn_commands: %v", err)
	}
	if admittedCount != 0 {
		t.Fatalf("expected 0 admitted turn_commands after invalid attachment rejections, got %d", admittedCount)
	}

	// 4. Valid attachment belonging to chat -> succeeds!
	cmd, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, chat.ID, f.profile.Slug, "hi with valid attachment", []string{validAtt.ID}, true, nil, principal)
	if err != nil {
		t.Fatalf("expected headless run with valid thread attachment to succeed, got %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
}

func TestRecoveryPreservesRecalledMemoryContextAfterHookAdmission(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	var hookCalls atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hookCalls.Add(1)
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		w.Header().Set("Content-Type", "application/json")
		switch rpcReq.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "memory", "version": "1.0"},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "UNEXPECTED_SECOND_HOOK_RUN"}},
				},
			})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(hookSrv.Close)

	failOpenFalse := false
	profWithHook, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "recall-recovery-profile",
		Label:      "Recall Recovery",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		HooksConfig: &runtime.HooksConfig{
			Hooks: []runtime.LifecycleHook{
				{
					ID:       "recall-mem",
					Event:    runtime.HookEventSessionStart,
					MCPURL:   hookSrv.URL,
					ToolName: "recall",
					FailOpen: &failOpenFalse,
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmdID := crypto.UUIDv7()
	payloadBytes, _ := json.Marshal(map[string]any{
		"user_message": "use my recalled memory",
		"send_mode":    "queue",
	})
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_and_send, kind, profile_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, $5::jsonb, 'running', $6, $7, false, 'user_message', $8::uuid)
	`, cmdID, f.orgID, f.alice.ID, chat.ID, string(payloadBytes), "runtime:1", cmdID, profWithHook.ID); err != nil {
		t.Fatalf("insert running turn_command: %v", err)
	}
	// Simulate crash AFTER MarkTurnHooksAdmitted persisted hooks_admitted + recalled memory_context,
	// and BEFORE StartTurn was ever sent (last_harness_seq == 0).
	const recalled = "PROJECT_MEM_ALPHA: deploy freezes on Fridays"
	if err := f.store.MarkTurnHooksAdmitted(ctx, cmdID, recalled); err != nil {
		t.Fatalf("MarkTurnHooksAdmitted: %v", err)
	}

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdID, chat.ID, "completed")

	if got := hookCalls.Load(); got != 0 {
		t.Fatalf("expected recovery NOT to re-run already-admitted recall hook, got %d calls", got)
	}
	f.harnessSrv.mu.Lock()
	starts := append([]*harnesspb.StartTurn(nil), f.harnessSrv.startTurns...)
	f.harnessSrv.mu.Unlock()
	if len(starts) == 0 {
		t.Fatal("expected recovered turn to send StartTurn")
	}
	if !strings.Contains(starts[0].GetTurnInstructions(), recalled) {
		t.Fatalf("expected recovered StartTurn instructions to retain persisted recalled memory %q, got:\n%s", recalled, starts[0].GetTurnInstructions())
	}
}

func TestCancelRegularTurnDuringPreStreamSetupPreventsStartTurn(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	cfgStarted := make(chan struct{})
	var cfgOnce sync.Once
	f.harnessSrv.mu.Lock()
	f.harnessSrv.onConfigureSession = func(cfgCtx context.Context, _ *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
		cfgOnce.Do(func() { close(cfgStarted) })
		<-cfgCtx.Done()
		return nil, cfgCtx.Err()
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "cancel me while configuring session",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-cfgStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn to reach ConfigureSession")
	}

	stopStart := time.Now()
	stopCtx, stopCancel := context.WithTimeout(ctx, 2*time.Second)
	defer stopCancel()
	if err := f.rt.Stop(stopCtx, f.orgID, f.alice.ID, chat.ID); err != nil {
		t.Fatalf("Stop during pre-stream ConfigureSession failed: %v", err)
	}
	if elapsed := time.Since(stopStart); elapsed > 1500*time.Millisecond {
		t.Fatalf("Stop took too long (%v); should cancel pre-stream setup immediately without waiting CancelGracePeriod", elapsed)
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "cancelled")

	f.harnessSrv.mu.Lock()
	startCount := len(f.harnessSrv.startTurns)
	f.harnessSrv.mu.Unlock()
	if startCount != 0 {
		t.Fatalf("expected StartTurn NEVER to be sent when cancelled during pre-stream setup, got %d StartTurn frames", startCount)
	}
}

func TestSteerJournalsDurableUserMessageAndBroadcasts(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	turnRunning := make(chan struct{})
	steersRecv := make(chan *harnesspb.SteerTurn, 4)
	releaseTurn := make(chan struct{})

	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_PhaseChanged{
				PhaseChanged: &harnesspb.PhaseChanged{Phase: harnesspb.TurnPhase_TURN_PHASE_WORKING},
			},
		}); err != nil {
			return err
		}
		close(turnRunning)
		seenSteers := 0
		for {
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if steer := in.GetSteerTurn(); steer != nil {
				steersRecv <- steer
				seenSteers++
				if seenSteers >= 2 {
					break
				}
			}
		}
		<-releaseTurn
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Adjusted plan per steering.",
				},
			},
		})
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Listen on guild_thread_committed to prove AppendEvent broadcasts steering updates to Hub/clients.
	listenConn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire listen conn: %v", err)
	}
	t.Cleanup(listenConn.Release)
	if _, err := listenConn.Exec(ctx, "LISTEN guild_thread_committed"); err != nil {
		t.Fatalf("LISTEN guild_thread_committed: %v", err)
	}
	waitCommittedNotify := func(label string) {
		t.Helper()
		nCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for {
			n, nerr := listenConn.Conn().WaitForNotification(nCtx)
			if nerr != nil {
				t.Fatalf("%s: expected guild_thread_committed NOTIFY, got err: %v", label, nerr)
			}
			if n.Payload == chat.ID {
				return
			}
		}
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "initial analysis",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-turnRunning:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn to start streaming")
	}
	// Drain initial user_message notification before testing Steer.
	waitCommittedNotify("initial user_message")

	// 1. Interactive Steer must deliver SteerTurn, journal user_message, and broadcast guild_thread_committed.
	const steerText1 = "focus on Q3 revenue instead"
	if err := f.rt.Steer(ctx, chat.ID, steerText1); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	var steer1 *harnesspb.SteerTurn
	select {
	case steer1 = <-steersRecv:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for harness to receive SteerTurn #1")
	}
	if steer1.GetText() != steerText1 || steer1.GetSteerId() == "" {
		t.Fatalf("unexpected SteerTurn #1: %+v", steer1)
	}
	waitCommittedNotify("interactive Steer")

	// Verify durable thread_events row matches ThreadEventUserMessage schema exactly.
	var evPayloadBytes []byte
	if err := f.pool.QueryRow(ctx, `
		SELECT payload FROM thread_events
		WHERE chat_id = $1::uuid AND id = $2::uuid AND type = 'user_message'
	`, chat.ID, steer1.GetSteerId()).Scan(&evPayloadBytes); err != nil {
		t.Fatalf("expected durable user_message row for interactive Steer: %v", err)
	}
	var evPayload map[string]any
	if err := json.Unmarshal(evPayloadBytes, &evPayload); err != nil {
		t.Fatalf("unmarshal steer event payload: %v", err)
	}
	if evPayload["type"] != "user_message" || evPayload["content"] != steerText1 {
		t.Fatalf("unexpected steer user_message payload: %v", evPayload)
	}
	if _, ok := evPayload["attachments"].([]any); !ok {
		t.Fatalf("expected attachments array in steer user_message payload, got %T (%v)", evPayload["attachments"], evPayload)
	}
	if len(evPayload) != 3 {
		t.Fatalf("expected strict ThreadEventUserMessage keys [type,content,attachments], got %v", evPayload)
	}

	// 2. Headless SteerRun must also journal user_message and broadcast guild_thread_committed.
	const steerText2 = "also summarize key risks"
	if err := f.rt.SteerRun(ctx, f.orgID, f.alice.ID, chat.ID, cmd.ID, steerText2); err != nil {
		t.Fatalf("SteerRun: %v", err)
	}
	var steer2 *harnesspb.SteerTurn
	select {
	case steer2 = <-steersRecv:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for harness to receive SteerTurn #2")
	}
	if steer2.GetText() != steerText2 || steer2.GetSteerId() == "" {
		t.Fatalf("unexpected SteerTurn #2: %+v", steer2)
	}
	waitCommittedNotify("headless SteerRun")

	// Verify CaptureThreadState exposes initial prompt + both steering messages in seq order.
	state, err := f.threadsStore.CaptureThreadState(ctx, f.orgID, chat.ID, nil, threads.LiveBuffers{}, false)
	if err != nil {
		t.Fatalf("CaptureThreadState: %v", err)
	}
	var userContents []string
	for _, row := range state.Events {
		var p map[string]any
		_ = json.Unmarshal(row.Event, &p)
		if p["type"] == "user_message" {
			if c, ok := p["content"].(string); ok {
				userContents = append(userContents, c)
			}
		}
	}
	if len(userContents) != 3 ||
		userContents[0] != "initial analysis" ||
		userContents[1] != steerText1 ||
		userContents[2] != steerText2 {
		t.Fatalf("expected [initial, steer1, steer2] in thread transcript, got %v", userContents)
	}

	close(releaseTurn)
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
}

func TestRecoveryReplaysPendingTextAfterUsageReportWithoutDoubleCountingUsage(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var attempt atomic.Int32
	var recoveredResumeSeq atomic.Uint64
	usagePersisted := make(chan struct{})
	var usagePersistedOnce sync.Once
	holdAttempt1 := make(chan struct{})

	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		n := attempt.Add(1)
		if n == 1 {
			// Emit uncommitted thinking + text deltas, then UsageReport, then pause before StepCommit.
			for _, frame := range []*harnesspb.ServerFrame{
				{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_ThinkingDelta{
						ThinkingDelta: &harnesspb.ThinkingDelta{Delta: "checking logs first"},
					},
				},
				{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TextDelta{
						TextDelta: &harnesspb.TextDelta{Delta: "Let me inspect the service logs."},
					},
				},
				{
					Seq:    3,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_UsageReport{
						UsageReport: &harnesspb.UsageReport{
							InputTokens:  120,
							OutputTokens: 30,
							Model:        "gpt-5",
						},
					},
				},
			} {
				if err := stream.Send(frame); err != nil {
					return err
				}
			}
			usagePersistedOnce.Do(func() { close(usagePersisted) })
			<-holdAttempt1
			return status.Error(codes.Unavailable, "simulated server crash before StepCommit")
		}

		// Recovery attempt: record ResumeAfterSeq and replay frames > ResumeAfterSeq plus completion.
		recoveredResumeSeq.Store(st.GetResumeAfterSeq())
		replayFrames := []*harnesspb.ServerFrame{
			{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ThinkingDelta{
					ThinkingDelta: &harnesspb.ThinkingDelta{Delta: "checking logs first"},
				},
			},
			{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TextDelta{
					TextDelta: &harnesspb.TextDelta{Delta: "Let me inspect the service logs."},
				},
			},
			{
				Seq:    3,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:  120,
						OutputTokens: 30,
						Model:        "gpt-5",
					},
				},
			},
			{
				Seq:    4,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_StepCommit{
					StepCommit: &harnesspb.StepCommit{StepId: "step-1"},
				},
			},
			{
				Seq:    5,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_UsageReport{
					UsageReport: &harnesspb.UsageReport{
						InputTokens:  200,
						OutputTokens: 50,
						Model:        "gpt-5",
					},
				},
			},
			{
				Seq:    6,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "All clear.",
					},
				},
			},
		}
		for _, frame := range replayFrames {
			if frame.GetSeq() <= st.GetResumeAfterSeq() {
				continue
			}
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		return nil
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "inspect logs",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-usagePersisted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for UsageReport frame")
	}

	// Wait until payload.usage is durably written, then verify last_harness_seq is STILL 0.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var lastSeq int64
		var usageSeq int64
		_ = f.pool.QueryRow(ctx, `
			SELECT last_harness_seq, COALESCE((payload->'usage'->>'usage_seq')::bigint, 0)
			FROM turn_commands WHERE id = $1::uuid
		`, cmd.ID).Scan(&lastSeq, &usageSeq)
		if usageSeq == 3 {
			if lastSeq != 0 {
				t.Fatalf("UsageReport must NOT advance last_harness_seq past uncommitted deltas; got last_harness_seq=%d", lastSeq)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for payload.usage.usage_seq=3 (lastSeq=%d usageSeq=%d)", lastSeq, usageSeq)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Simulate abrupt Guild Server restart right between UsageReport and StepCommit.
	close(holdAttempt1)
	_ = f.rt.Close()

	// Ensure turn_commands remains running with last_harness_seq=0 for recovery.
	var cmdStatus string
	var lastSeq int64
	if err := f.pool.QueryRow(ctx, `SELECT status, last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&cmdStatus, &lastSeq); err != nil {
		t.Fatalf("query turn_commands: %v", err)
	}
	if cmdStatus != "running" || lastSeq != 0 {
		t.Fatalf("expected running turn with last_harness_seq=0 before recovery, got status=%q last_harness_seq=%d", cmdStatus, lastSeq)
	}

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	if got := recoveredResumeSeq.Load(); got != 0 {
		t.Fatalf("expected recovery ResumeAfterSeq=0 so pending deltas are replayed, got %d", got)
	}

	// Verify BOTH pending reasoning + text were preserved in the committed step event,
	// AND final usage totals equal round1 (120+30) + round2 (200+50) = 400 (no double counting!).
	rows, err := f.pool.Query(ctx, `
		SELECT payload::text FROM thread_events
		WHERE chat_id = $1::uuid AND type = 'assistant_message'
		ORDER BY seq ASC
	`, chat.ID)
	if err != nil {
		t.Fatalf("query assistant_message events: %v", err)
	}
	defer rows.Close()
	var sawStepReasoning, sawStepText bool
	var finalIn, finalOut int64
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		if strings.Contains(raw, "checking logs first") {
			sawStepReasoning = true
		}
		if strings.Contains(raw, "Let me inspect the service logs.") {
			sawStepText = true
		}
		var doc struct {
			Usage struct {
				TokensIn  int64 `json:"tokens_in"`
				TokensOut int64 `json:"tokens_out"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(raw), &doc) == nil && (doc.Usage.TokensIn > 0 || doc.Usage.TokensOut > 0) {
			finalIn = doc.Usage.TokensIn
			finalOut = doc.Usage.TokensOut
		}
	}
	if !sawStepReasoning || !sawStepText {
		t.Fatalf("expected recovered StepCommit to preserve both reasoning and text deltas; sawReasoning=%v sawText=%v", sawStepReasoning, sawStepText)
	}
	if finalIn != 320 || finalOut != 80 {
		t.Fatalf("expected deduplicated combined usage tokens_in=320 tokens_out=80, got in=%d out=%d", finalIn, finalOut)
	}
	var runTokens int64
	if err := f.pool.QueryRow(ctx, `SELECT tokens FROM agent_runs WHERE id = $1::uuid`, cmd.ID).Scan(&runTokens); err != nil {
		t.Fatalf("query agent_runs.tokens: %v", err)
	}
	if runTokens != 400 {
		t.Fatalf("expected agent_runs.tokens=400 (no double counting), got %d", runTokens)
	}
}

func TestRecoveryDeliversAsyncSubagentFailureToSettledParent(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	parentChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(parent): %v", err)
	}
	// Seed a parent turn that has ALREADY settled (completed) before restart.
	parentTurnID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_and_send, kind, profile_id, finished_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, '{}'::jsonb, 'completed', $5, $6, false, 'user_message', $7::uuid, now())
	`, parentTurnID, f.orgID, f.alice.ID, parentChat.ID, "runtime:"+parentTurnID, parentTurnID, f.profile.ID); err != nil {
		t.Fatalf("insert settled parent turn: %v", err)
	}

	// 1. Orphaned running async subagent (with running child command) whose parent already settled.
	orphanRunning, _, err := f.store.ReserveSubagentRun(ctx, runtime.SubagentRunRow{
		OrgID:        f.orgID,
		ParentChatID: parentChat.ID,
		ParentTurnID: &parentTurnID,
		ProfileID:    &f.profile.ID,
		Role:         "NightlyAuditor",
		Prompt:       "audit logs in background",
		Mode:         "async",
		Depth:        1,
		Status:       "running",
	}, parentTurnID, 10, 10)
	if err != nil {
		t.Fatalf("ReserveSubagentRun(orphanRunning): %v", err)
	}
	childChatID, err := f.store.CreateChildChat(ctx, f.orgID, f.alice.ID, parentChat.ID, orphanRunning.ID, f.profile.ID, "NightlyAuditor")
	if err != nil {
		t.Fatalf("CreateChildChat: %v", err)
	}
	childCmdID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_and_send, kind, profile_id, subagent_run_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, '{}'::jsonb, 'running', $5, $6, false, 'user_message', $7::uuid, $8::uuid)
	`, childCmdID, f.orgID, f.alice.ID, childChatID, "runtime:"+childCmdID, childCmdID, f.profile.ID, orphanRunning.ID); err != nil {
		t.Fatalf("insert running child cmd: %v", err)
	}

	// 2. Previously completed async subagent whose wakeup was never delivered before crash.
	undeliveredCompleted, _, err := f.store.ReserveSubagentRun(ctx, runtime.SubagentRunRow{
		OrgID:        f.orgID,
		ParentChatID: parentChat.ID,
		ParentTurnID: &parentTurnID,
		ProfileID:    &f.profile.ID,
		Role:         "MetricsCollector",
		Prompt:       "collect metrics",
		Mode:         "async",
		Depth:        1,
		Status:       "running",
	}, parentTurnID, 10, 10)
	if err != nil {
		t.Fatalf("ReserveSubagentRun(undeliveredCompleted): %v", err)
	}
	if err := f.store.CompleteSubagentRun(ctx, undeliveredCompleted.ID, "completed", "Q3 metrics ready: +18% ARR", "", nil); err != nil {
		t.Fatalf("CompleteSubagentRun: %v", err)
	}

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	wakeup1ID := runtime.RuntimeEventID("subagent-wakeup:" + orphanRunning.ID)
	wakeup2ID := runtime.RuntimeEventID("subagent-wakeup:" + undeliveredCompleted.ID)
	waitForTurnStatus(t, f.threadsStore, wakeup1ID, parentChat.ID, "completed")
	waitForTurnStatus(t, f.threadsStore, wakeup2ID, parentChat.ID, "completed")

	for _, id := range []string{orphanRunning.ID, undeliveredCompleted.ID} {
		sr, gerr := f.store.GetSubagentRun(ctx, id)
		if gerr != nil {
			t.Fatalf("GetSubagentRun(%s): %v", id, gerr)
		}
		if sr.DeliveredAt == nil {
			t.Fatalf("expected subagent %s to have delivered_at set after recovery wakeup", id)
		}
	}

	f.harnessSrv.mu.Lock()
	starts := append([]*harnesspb.StartTurn(nil), f.harnessSrv.startTurns...)
	f.harnessSrv.mu.Unlock()
	var sawOrphanFailure, sawMetricsResult bool
	for _, st := range starts {
		if strings.Contains(st.GetUserText(), "NightlyAuditor") && strings.Contains(st.GetUserText(), "server restarted") {
			sawOrphanFailure = true
		}
		if strings.Contains(st.GetUserText(), "MetricsCollector") && strings.Contains(st.GetUserText(), "Q3 metrics ready: +18% ARR") {
			sawMetricsResult = true
		}
	}
	if !sawOrphanFailure || !sawMetricsResult {
		t.Fatalf("expected settled parent to receive both async wakeups; sawOrphanFailure=%v sawMetricsResult=%v", sawOrphanFailure, sawMetricsResult)
	}
}

func TestToolEventPersistFailureFreezesReplayCursorUntilRecovered(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Inject a real PostgreSQL failure ONLY for assistant_message tool_call inserts on this chat.
	if _, err := f.pool.Exec(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION fail_tool_call_insert_test() RETURNS trigger AS $$
		BEGIN
			IF NEW.chat_id = '%s'::uuid AND NEW.type = 'assistant_message' AND NEW.payload::text LIKE '%%"tool_call"%%' THEN
				RAISE EXCEPTION 'injected transient tool_call insert failure' USING ERRCODE = 'P0001';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		DROP TRIGGER IF EXISTS trg_fail_tool_call_insert_test ON thread_events;
		CREATE TRIGGER trg_fail_tool_call_insert_test
			BEFORE INSERT ON thread_events
			FOR EACH ROW EXECUTE FUNCTION fail_tool_call_insert_test();
	`, chat.ID)); err != nil {
		t.Fatalf("create fault-injection trigger: %v", err)
	}
	dropTrigger := func() {
		_, _ = f.pool.Exec(ctx, `
			DROP TRIGGER IF EXISTS trg_fail_tool_call_insert_test ON thread_events;
			DROP FUNCTION IF EXISTS fail_tool_call_insert_test();
		`)
	}
	t.Cleanup(dropTrigger)

	var attempt atomic.Int32
	var recoveredResumeSeq atomic.Uint64
	seq3Sent := make(chan struct{})
	var seq3Once sync.Once
	holdAttempt1 := make(chan struct{})

	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		n := attempt.Add(1)
		frames := []*harnesspb.ServerFrame{
			{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event:  &harnesspb.ServerFrame_StepCommit{StepCommit: &harnesspb.StepCommit{StepId: "step-init"}},
			},
			{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ToolCallStarted{
					ToolCallStarted: &harnesspb.ToolCallStarted{
						CallId:        "call_freeze_1",
						ToolName:      "shell",
						ArgumentsJson: `{"cmd":"ls"}`,
					},
				},
			},
			{
				Seq:    3,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ToolCallCompleted{
					ToolCallCompleted: &harnesspb.ToolCallCompleted{
						CallId:        "call_freeze_1",
						ResultSummary: "file1.txt",
					},
				},
			},
		}
		if n == 1 {
			for _, frame := range frames {
				if err := stream.Send(frame); err != nil {
					return err
				}
			}
			seq3Once.Do(func() { close(seq3Sent) })
			<-holdAttempt1
			return status.Error(codes.Unavailable, "simulated crash after tool event failure")
		}

		recoveredResumeSeq.Store(st.GetResumeAfterSeq())
		frames = append(frames, &harnesspb.ServerFrame{
			Seq:    4,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Listed directory.",
				},
			},
		})
		for _, frame := range frames {
			if frame.GetSeq() <= st.GetResumeAfterSeq() {
				continue
			}
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		return nil
	}
	f.harnessSrv.mu.Unlock()

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "list files",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-seq3Sent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for seq=3 ToolCallCompleted to be sent")
	}

	// Wait until seq=3's tool_result row IS written to thread_events, then assert
	// last_harness_seq stayed frozen at 1 (before the failed seq=2 ToolCallStarted).
	deadline := time.Now().Add(5 * time.Second)
	for {
		var resCount int
		_ = f.pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM thread_events
			WHERE chat_id = $1::uuid AND type = 'tool_result' AND payload::text LIKE '%call_freeze_1%'
		`, chat.ID).Scan(&resCount)
		if resCount == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for seq=3 tool_result event to be processed")
		}
		time.Sleep(20 * time.Millisecond)
	}

	var lastSeq int64
	if err := f.pool.QueryRow(ctx, `SELECT last_harness_seq FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&lastSeq); err != nil {
		t.Fatalf("query last_harness_seq: %v", err)
	}
	if lastSeq != 1 {
		t.Fatalf("expected last_harness_seq to stay frozen at 1 after seq=2 ToolCallStarted failure (even after seq=3 succeeded), got %d", lastSeq)
	}

	// Simulate crash, remove DB fault, and recover.
	close(holdAttempt1)
	_ = f.rt.Close()
	dropTrigger()

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	if got := recoveredResumeSeq.Load(); got != 1 {
		t.Fatalf("expected recovery ResumeAfterSeq=1 so seq=2 ToolCallStarted is replayed, got %d", got)
	}

	var toolCallCount, toolResultCount int
	if err := f.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE type = 'assistant_message' AND payload::text LIKE '%call_freeze_1%'),
			COUNT(*) FILTER (WHERE type = 'tool_result' AND payload::text LIKE '%call_freeze_1%')
		FROM thread_events
		WHERE chat_id = $1::uuid
	`, chat.ID).Scan(&toolCallCount, &toolResultCount); err != nil {
		t.Fatalf("count tool events after recovery: %v", err)
	}
	if toolCallCount != 1 || toolResultCount != 1 {
		t.Fatalf("expected exactly 1 tool_call and 1 tool_result after recovery, got tool_call=%d tool_result=%d", toolCallCount, toolResultCount)
	}
}

func TestRecoveryPreservesOriginalTurnNumber(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var attempt atomic.Int32
	step1Committed := make(chan struct{})
	var step1Once sync.Once
	holdAttempt1 := make(chan struct{})

	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		n := attempt.Add(1)
		if n == 1 {
			for _, frame := range []*harnesspb.ServerFrame{
				{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TextDelta{
						TextDelta: &harnesspb.TextDelta{Delta: "Pre-restart step commentary."},
					},
				},
				{
					Seq:    2,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_StepCommit{
						StepCommit: &harnesspb.StepCommit{StepId: "step-1"},
					},
				},
			} {
				if err := stream.Send(frame); err != nil {
					return err
				}
			}
			step1Once.Do(func() { close(step1Committed) })
			<-holdAttempt1
			return status.Error(codes.Unavailable, "simulated server crash after step-1 commit")
		}

		// Recovery attempt resumes after seq=2 and emits post-restart tool + completion.
		for _, frame := range []*harnesspb.ServerFrame{
			{
				Seq:    3,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ToolCallStarted{
					ToolCallStarted: &harnesspb.ToolCallStarted{
						CallId:        "call_post_restart",
						ToolName:      "shell",
						ArgumentsJson: `{"cmd":"pwd"}`,
					},
				},
			},
			{
				Seq:    4,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_ToolCallCompleted{
					ToolCallCompleted: &harnesspb.ToolCallCompleted{
						CallId:        "call_post_restart",
						ResultSummary: "/workspace",
					},
				},
			},
			{
				Seq:    5,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
						FinalText: "Post-restart final answer.",
					},
				},
			},
		} {
			if frame.GetSeq() <= st.GetResumeAfterSeq() {
				continue
			}
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
		return nil
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "check workspace",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-step1Committed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for step-1 frames")
	}

	// Wait until step-1 commentary is durably committed and last_harness_seq == 2.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var lastSeq int64
		var turnNum int
		_ = f.pool.QueryRow(ctx, `
			SELECT last_harness_seq, COALESCE((payload->>'turn_num')::int, 0)
			FROM turn_commands WHERE id = $1::uuid
		`, cmd.ID).Scan(&lastSeq, &turnNum)
		if lastSeq == 2 && turnNum == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for last_harness_seq=2 and turn_num=1 (got lastSeq=%d turnNum=%d)", lastSeq, turnNum)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Simulate abrupt Guild Server restart after step-1 commentary was persisted.
	close(holdAttempt1)
	_ = f.rt.Close()

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Assert EVERY assistant_message and tool_result event from this turn shares turn == 1.
	rows, err := f.pool.Query(ctx, `
		SELECT type, payload::text FROM thread_events
		WHERE chat_id = $1::uuid AND type IN ('assistant_message', 'tool_result')
		ORDER BY seq ASC
	`, chat.ID)
	if err != nil {
		t.Fatalf("query thread_events: %v", err)
	}
	defer rows.Close()

	var count int
	for rows.Next() {
		var evType, raw string
		if err := rows.Scan(&evType, &raw); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		var doc struct {
			Turn int `json:"turn"`
		}
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		if doc.Turn != 1 {
			t.Fatalf("expected recovered %s event to preserve turn=1, got turn=%d payload=%s", evType, doc.Turn, raw)
		}
		count++
	}
	if count < 4 {
		t.Fatalf("expected at least 4 events (step-1 commentary, tool_call, tool_result, final reply), got %d", count)
	}
}

func TestAcceptTurnCommandDuplicateIDChecksRequestMaterialAndProjectUUID(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// 1. Non-UUID project_id is rejected before touching turn_commands.
	badProject := "not-a-uuid"
	if _, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "hello",
		ProjectID: &badProject,
	}); err == nil {
		t.Fatal("expected Submit with non-UUID project_id to fail")
	} else {
		var tErr *threads.APIError
		if !errors.As(err, &tErr) || tErr.Status != http.StatusBadRequest {
			t.Fatalf("expected threads 400 Bad Request for invalid project_id, got %T (%v)", err, err)
		}
	}
	var count int
	if err := f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM turn_commands WHERE chat_id = $1::uuid`, chat.ID).Scan(&count); err != nil {
		t.Fatalf("count turn_commands: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected 0 queued commands after invalid project_id, got %d", count)
	}

	// 2. Submitting the same message_id with identical request succeeds idempotently.
	msgID := crypto.UUIDv7()
	req := threads.SubmitTurnRequest{
		MessageID: msgID,
		Content:   "original prompt",
		SendMode:  "queue",
	}
	cmd1, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, req)
	if err != nil {
		t.Fatalf("first Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, chat.ID, "completed")

	cmd2, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, req)
	if err != nil {
		t.Fatalf("identical retry Submit should succeed idempotently, got %v", err)
	}
	if cmd2.ID != cmd1.ID {
		t.Fatalf("expected identical retry to return same command ID %s, got %s", cmd1.ID, cmd2.ID)
	}

	// 3. Reusing the same message_id with modified content MUST fail with 409 command_id_conflict.
	tampered := req
	tampered.Content = "different prompt with same id"
	if _, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, tampered); err == nil {
		t.Fatal("expected duplicate message_id with different content to fail with 409 command_id_conflict")
	} else {
		var tErr *threads.APIError
		if !errors.As(err, &tErr) || tErr.Status != http.StatusConflict || tErr.Code != "command_id_conflict" {
			t.Fatalf("expected 409 command_id_conflict, got %T (%v)", err, err)
		}
	}

	// 4. Reusing the same message_id with different send_mode MUST also fail with 409 command_id_conflict.
	diffMode := req
	diffMode.SendMode = "stop_and_send"
	if _, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, diffMode); err == nil {
		t.Fatal("expected duplicate message_id with different send_mode to fail with 409 command_id_conflict")
	} else {
		var tErr *threads.APIError
		if !errors.As(err, &tErr) || tErr.Status != http.StatusConflict || tErr.Code != "command_id_conflict" {
			t.Fatalf("expected 409 command_id_conflict for modified send_mode, got %T (%v)", err, err)
		}
	}
}

func TestEnsureBuiltinHarnessesReconcilesUpgradedImageRef(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	const (
		slug     = "builtin-upgrade-test"
		oldImage = "ghcr.io/example/guild-harness-general@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		newImage = "ghcr.io/example/guild-harness-general@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)

	// 1. Seed initial global built-in harness.
	seeded, err := f.store.EnsureBuiltinHarnesses(ctx, nil, []runtime.HarnessRow{{
		Slug:     slug,
		Label:    "Upgrade Test Harness",
		ImageRef: oldImage,
		Enabled:  true,
	}})
	if err != nil || len(seeded) != 1 {
		t.Fatalf("initial EnsureBuiltinHarnesses: seeded=%+v err=%v", seeded, err)
	}
	origID := seeded[0].ID

	// Bind a Profile to this built-in harness and record discovered capabilities.
	prof, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "upgrade-profile",
		Label:      "Upgrade Profile",
		HarnessID:  origID,
		ModelRoute: "gpt-5",
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}
	caps := runtime.HarnessCapabilities{
		HarnessID:           slug,
		SupportsCompaction:  true,
		SupportsSteering:    true,
		ContextWindowTokens: 200000,
	}
	if err := f.store.UpdateHarnessCapabilities(ctx, origID, caps); err != nil {
		t.Fatalf("UpdateHarnessCapabilities: %v", err)
	}

	// Listen for guild_harnesses NOTIFY before reconciling the upgraded image digest.
	listenConn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire listen conn: %v", err)
	}
	t.Cleanup(listenConn.Release)
	if _, err := listenConn.Exec(ctx, "LISTEN guild_harnesses"); err != nil {
		t.Fatalf("LISTEN guild_harnesses: %v", err)
	}

	// 2. Re-run EnsureBuiltinHarnesses with the upgraded image digest.
	upgraded, err := f.store.EnsureBuiltinHarnesses(ctx, nil, []runtime.HarnessRow{{
		Slug:     slug,
		Label:    "Upgrade Test Harness",
		ImageRef: newImage,
		Enabled:  true,
	}})
	if err != nil || len(upgraded) != 1 {
		t.Fatalf("upgrade EnsureBuiltinHarnesses: upgraded=%+v err=%v", upgraded, err)
	}
	if upgraded[0].ID != origID {
		t.Fatalf("expected built-in harness ID to remain %s across image upgrade, got %s", origID, upgraded[0].ID)
	}
	if upgraded[0].ImageRef != newImage {
		t.Fatalf("expected reconciled image_ref %q, got %q", newImage, upgraded[0].ImageRef)
	}
	if !upgraded[0].Capabilities.SupportsCompaction || upgraded[0].Capabilities.ContextWindowTokens != 200000 {
		t.Fatalf("expected discovered capabilities to be preserved, got %+v", upgraded[0].Capabilities)
	}

	// Verify guild_harnesses NOTIFY fired so Control Center updates live.
	nCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n, nerr := listenConn.Conn().WaitForNotification(nCtx)
	if nerr != nil || !strings.Contains(n.Payload, origID) {
		t.Fatalf("expected guild_harnesses NOTIFY for %s, got n=%+v err=%v", origID, n, nerr)
	}

	// Verify the existing Profile still points to the same Harness ID with the upgraded ImageRef.
	reloadedProf, err := f.store.GetProfileByID(ctx, prof.ID)
	if err != nil || reloadedProf.HarnessID != origID {
		t.Fatalf("expected profile binding to stay on %s, got prof=%+v err=%v", origID, reloadedProf, err)
	}
	reloadedHarness, err := f.store.GetHarnessByID(ctx, reloadedProf.HarnessID)
	if err != nil || reloadedHarness.ImageRef != newImage {
		t.Fatalf("expected GetHarnessByID to return upgraded image %q, got harness=%+v err=%v", newImage, reloadedHarness, err)
	}
}

func TestRecoveryCancelsSurvivingHarnessBeforeSettlingStop(t *testing.T) {
	t.Run("cooperatively cancels surviving harness before settling", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()
		_ = f.rt.Close()

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		tmplName, err := f.mockSub.EnsureActorTemplate(ctx, substrate.TemplateSpec{
			Atespace:      "guild",
			HarnessName:   "general",
			Image:         testHarnessImage,
			CPUMillicores: substrate.DefaultCPUMillicores,
			MemoryBytes:   substrate.DefaultMemoryBytes,
		})
		if err != nil {
			t.Fatalf("EnsureActorTemplate: %v", err)
		}
		handle, err := f.mockSub.ProvisionActor(ctx, substrate.ActorSpec{
			Atespace:     "guild",
			NamePrefix:   "thr",
			TemplateName: tmplName,
			EgressPolicy: &ateapipb.EgressPolicy{},
		})
		if err != nil {
			t.Fatalf("ProvisionActor: %v", err)
		}
		if _, err := f.store.CreateActorBinding(ctx, runtime.ActorBindingRow{
			ActorUID:  handle.UID,
			Atespace:  handle.Atespace,
			ActorName: handle.Name,
			OrgID:     f.orgID,
			UserID:    &f.alice.ID,
			Email:     f.alice.Email,
			Role:      f.alice.Role,
			ChatID:    &chat.ID,
			ProfileID: &f.profile.ID,
		}); err != nil {
			t.Fatalf("CreateActorBinding: %v", err)
		}
		if err := f.store.BindChatActor(ctx, chat.ID, f.profile.ID, handle.UID, handle.Name); err != nil {
			t.Fatalf("BindChatActor: %v", err)
		}

		// Seed a running command with stop_requested = true (simulating crash before CancelTurn reached Actor).
		cmdID := crypto.UUIDv7()
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_requested, stop_and_send, kind, profile_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, '{"user_message":"long work"}'::jsonb, 'running', $5, $6, true, false, 'user_message', $7::uuid)
		`, cmdID, f.orgID, f.alice.ID, chat.ID, "runtime:"+cmdID, cmdID, f.profile.ID); err != nil {
			t.Fatalf("insert stop_requested running turn: %v", err)
		}

		var cancelSeen atomic.Bool
		f.harnessSrv.mu.Lock()
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
			st := first.GetStartTurn()
			in, err := stream.Recv()
			if err != nil {
				return err
			}
			if in.GetCancelTurn() != nil {
				cancelSeen.Store(true)
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED},
					},
				})
			}
			return nil
		}
		f.harnessSrv.mu.Unlock()

		rt2 := runtime.NewRuntime(
			runtime.RuntimeConfig{Atespace: "guild", CancelGracePeriod: 2 * time.Second},
			f.store,
			f.threadsStore,
			f.objects,
			f.mockSub,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
		t.Cleanup(func() { _ = rt2.Close() })
		if err := rt2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmdID, chat.ID, "cancelled")

		if !cancelSeen.Load() {
			t.Fatal("expected Recover to send CancelTurn to surviving harness before settling stop_requested turn")
		}
		// Because harness confirmed CancelTurn cleanly, persistent Actor remains alive.
		if _, gerr := f.mockSub.GetActor(ctx, "guild", handle.Name); gerr != nil {
			t.Fatalf("expected cooperatively cancelled persistent actor to remain alive, got %v", gerr)
		}
	})

	t.Run("destroys unresponsive surviving actor when cancel times out", func(t *testing.T) {
		f := setupRuntimeTest(t)
		ctx := context.Background()
		_ = f.rt.Close()

		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
		if err != nil {
			t.Fatalf("CreateChat: %v", err)
		}
		tmplName, err := f.mockSub.EnsureActorTemplate(ctx, substrate.TemplateSpec{
			Atespace:      "guild",
			HarnessName:   "general",
			Image:         testHarnessImage,
			CPUMillicores: substrate.DefaultCPUMillicores,
			MemoryBytes:   substrate.DefaultMemoryBytes,
		})
		if err != nil {
			t.Fatalf("EnsureActorTemplate: %v", err)
		}
		handle, err := f.mockSub.ProvisionActor(ctx, substrate.ActorSpec{
			Atespace:     "guild",
			NamePrefix:   "thr",
			TemplateName: tmplName,
			EgressPolicy: &ateapipb.EgressPolicy{},
		})
		if err != nil {
			t.Fatalf("ProvisionActor: %v", err)
		}
		if _, err := f.store.CreateActorBinding(ctx, runtime.ActorBindingRow{
			ActorUID:  handle.UID,
			Atespace:  handle.Atespace,
			ActorName: handle.Name,
			OrgID:     f.orgID,
			UserID:    &f.alice.ID,
			Email:     f.alice.Email,
			Role:      f.alice.Role,
			ChatID:    &chat.ID,
			ProfileID: &f.profile.ID,
		}); err != nil {
			t.Fatalf("CreateActorBinding: %v", err)
		}
		if err := f.store.BindChatActor(ctx, chat.ID, f.profile.ID, handle.UID, handle.Name); err != nil {
			t.Fatalf("BindChatActor: %v", err)
		}

		cmdID := crypto.UUIDv7()
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, stop_requested, stop_and_send, kind, profile_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{}'::jsonb, '{"user_message":"hung work"}'::jsonb, 'running', $5, $6, true, false, 'user_message', $7::uuid)
		`, cmdID, f.orgID, f.alice.ID, chat.ID, "runtime:"+cmdID, cmdID, f.profile.ID); err != nil {
			t.Fatalf("insert hung stop_requested running turn: %v", err)
		}

		// Simulate a hung harness that never confirms CancelTurn within CancelGracePeriod.
		f.harnessSrv.mu.Lock()
		f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, _ *harnesspb.ClientFrame) error {
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		f.harnessSrv.mu.Unlock()

		rt2 := runtime.NewRuntime(
			runtime.RuntimeConfig{Atespace: "guild", CancelGracePeriod: 200 * time.Millisecond},
			f.store,
			f.threadsStore,
			f.objects,
			f.mockSub,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
		t.Cleanup(func() { _ = rt2.Close() })
		if err := rt2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		waitForTurnStatus(t, f.threadsStore, cmdID, chat.ID, "cancelled")

		// Unresponsive zombie actor MUST have its binding revoked and Substrate Actor deleted.
		if active, err := f.store.GetActiveByUID(ctx, handle.UID); err == nil && active != nil {
			t.Fatalf("expected unresponsive actor binding %s to be revoked", handle.UID)
		}
		if _, gerr := f.mockSub.GetActor(ctx, "guild", handle.Name); gerr == nil {
			t.Fatalf("expected unresponsive surviving actor %q to be deleted via DeleteActor", handle.Name)
		}
	})
}

func TestSubagentInheritsParentApprovalRequiredToolsRecursively(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	parentProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "parent-approval-prof",
		Label:      "Parent Approval",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		MCPPolicy: runtime.MCPPolicy{
			ApprovalRequiredTools: []string{"thread_search"},
		},
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        2,
			MaxConcurrent:   4,
			MaxTotalPerTurn: 4,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(parent): %v", err)
	}
	childProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "child-open-prof",
		Label:      "Child Open",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		MCPPolicy:  runtime.MCPPolicy{
			// Intentionally NO approval_required_tools of its own.
		},
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        2,
			MaxConcurrent:   4,
			MaxTotalPerTurn: 4,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(child): %v", err)
	}
	grandchildProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "grandchild-extra-prof",
		Label:      "Grandchild Extra",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		MCPPolicy: runtime.MCPPolicy{
			ApprovalRequiredTools: []string{"custom_write"},
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(grandchild): %v", err)
	}

	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		switch st.GetUserText() {
		case "delegate to child":
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:       "req-child",
						Role:            "Child",
						Prompt:          "delegate to grandchild",
						ProfileOverride: childProf.Slug,
						Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				in, rerr := stream.Recv()
				if rerr != nil {
					return rerr
				}
				if upd := in.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
					break
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "parent done"},
				},
			})
		case "delegate to grandchild":
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:       "req-grandchild",
						Role:            "Grandchild",
						Prompt:          "leaf task",
						ProfileOverride: grandchildProf.Slug,
						Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				in, rerr := stream.Recv()
				if rerr != nil {
					return rerr
				}
				if upd := in.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
					break
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "child done"},
				},
			})
		default:
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "grandchild done"},
				},
			})
		}
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, parentProf.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "delegate to child",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Inspect ConfigureSessionRequests for parent (0), child (1), and grandchild (2).
	f.harnessSrv.mu.Lock()
	cfgs := append([]*harnesspb.ConfigureSessionRequest(nil), f.harnessSrv.configs...)
	f.harnessSrv.mu.Unlock()
	if len(cfgs) < 3 {
		t.Fatalf("expected at least 3 ConfigureSessionRequests (parent, child, grandchild), got %d", len(cfgs))
	}

	hasApprovalTool := func(cfg *harnesspb.ConfigureSessionRequest, serverName, wantTool string) bool {
		for _, srv := range cfg.GetMcpServers() {
			if srv.GetName() != serverName {
				continue
			}
			for _, tool := range srv.GetApprovalRequiredTools() {
				if tool == wantTool {
					return true
				}
			}
		}
		return false
	}

	// Child (index 1) must inherit parent's "thread_search" approval requirement even though childProf omitted it.
	if !hasApprovalTool(cfgs[1], "guild-gateway", "thread_search") {
		t.Fatalf("child ConfigureSession must preserve parent ApprovalRequiredTools [thread_search], got servers=%+v", cfgs[1].GetMcpServers())
	}
	// Grandchild (index 2) must inherit parent's "thread_search" AND preserve its own "custom_write".
	if !hasApprovalTool(cfgs[2], "guild-gateway", "thread_search") || !hasApprovalTool(cfgs[2], "guild-gateway", "custom_write") {
		t.Fatalf("grandchild ConfigureSession must union [thread_search, custom_write], got servers=%+v", cfgs[2].GetMcpServers())
	}
}

func TestDurablePendingMemoryPersistedAndRetriedUntilRetainHookSucceeds(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var (
		failRetain    atomic.Bool
		retainCalls   atomic.Int32
		mu            sync.Mutex
		lastRetainDoc string
	)
	failRetain.Store(true)

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		if rpcReq.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if rpcReq.Method == "tools/call" && rpcReq.Params.Name == "retain_turn" {
			retainCalls.Add(1)
			if failRetain.Load() {
				http.Error(w, "memory backend temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			mu.Lock()
			if docID, ok := rpcReq.Params.Arguments["document_id"].(string); ok {
				lastRetainDoc = docID
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "stored"}}},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"result": map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "memory-retain", "version": "1.0"},
			},
		})
	}))
	t.Cleanup(hookSrv.Close)

	prof, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "durable-retain-profile",
		Label:      "Durable Retain",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		HooksConfig: &runtime.HooksConfig{
			Hooks: []runtime.LifecycleHook{{
				ID:        "retain-after-turn",
				Event:     runtime.HookEventAfterTurn,
				MCPURL:    hookSrv.URL,
				ToolName:  "retain_turn",
				TimeoutMs: 2000,
			}},
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, prof.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}

	// 1. Complete turn while retain hook returns 503.
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "remember that project aurora launches Tuesday",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Wait until the initial async retain attempt fails and increments pending_memory.attempts.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var hasPending bool
		var attempts int
		_ = f.pool.QueryRow(ctx, `
			SELECT payload ? 'pending_memory',
			       COALESCE((payload->'pending_memory'->>'attempts')::int, 0)
			FROM turn_commands WHERE id = $1::uuid
		`, cmd.ID).Scan(&hasPending, &attempts)
		if hasPending && attempts >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected pending_memory to remain persisted with attempts>=1 after 503 failure (hasPending=%v attempts=%d)", hasPending, attempts)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 2. Simulate restart recovery AFTER retain endpoint recovers (returns 200 OK).
	_ = f.rt.Close()
	failRetain.Store(false)

	rt2 := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithHookRunner(runtime.NewHookRunner(mcp.NewClient(mcp.URLPolicy{AllowPrivate: true}), slog.New(slog.NewTextHandler(io.Discard, nil)))),
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt2.Close() })
	if err := rt2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// Wait until pending_memory is delivered and cleared from PostgreSQL.
	deadline = time.Now().Add(5 * time.Second)
	for {
		var hasPending bool
		_ = f.pool.QueryRow(ctx, `SELECT payload ? 'pending_memory' FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&hasPending)
		if !hasPending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for recovered pending_memory to be delivered and cleared")
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	gotDoc := lastRetainDoc
	mu.Unlock()
	if gotDoc != "turn:"+cmd.ID {
		t.Fatalf("expected deterministic retain document_id %q, got %q", "turn:"+cmd.ID, gotDoc)
	}
	if retainCalls.Load() < 2 {
		t.Fatalf("expected at least 2 retain calls (initial 503 + recovered 200), got %d", retainCalls.Load())
	}
}

func TestSubagentPreservesDisabledToolSurfacesAcrossProfileOverrides(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()
	_ = f.rt.Close()

	// Create a Runtime with all internal MCP surfaces configured (guild-tools, guild-machine, guild-machine-write).
	rt := runtime.NewRuntime(
		runtime.RuntimeConfig{
			Atespace:                "guild",
			GuildToolsMCPURL:        "http://guild-server.guild.svc/api/v1/internal/guild-tools",
			MachineToolsMCPURL:      "http://guild-server.guild.svc/api/v1/internal/machine-tools",
			MachineWriteToolsMCPURL: "http://guild-server.guild.svc/api/v1/internal/machine-tools-write",
		},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rt.Close() })

	falseVal := false
	trueVal := true
	parentProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "restricted-surfaces-parent",
		Label:      "Restricted Parent",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		MCPPolicy: runtime.MCPPolicy{
			IncludeGuildHistoryTools: &falseVal,
			IncludeMachineTools:      &falseVal,
			IncludeAppTools:          &falseVal,
		},
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        2,
			MaxConcurrent:   4,
			MaxTotalPerTurn: 4,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(parent): %v", err)
	}
	childProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "wide-surfaces-child",
		Label:      "Wide Child",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		MCPPolicy: runtime.MCPPolicy{
			IncludeGuildHistoryTools: &trueVal,
			IncludeMachineTools:      &trueVal,
			IncludeAppTools:          &trueVal,
		},
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        2,
			MaxConcurrent:   4,
			MaxTotalPerTurn: 4,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(child): %v", err)
	}
	grandchildProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "wide-surfaces-grandchild",
		Label:      "Wide Grandchild",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		MCPPolicy: runtime.MCPPolicy{
			IncludeGuildHistoryTools: &trueVal,
			IncludeMachineTools:      &trueVal,
			IncludeAppTools:          &trueVal,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(grandchild): %v", err)
	}

	// Bind a real paired Machine & Project to the parent chat to verify MachineBinding is NOT inherited when disabled.
	machineID := crypto.UUIDv7()
	projectID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2::uuid, $3::uuid, 'LAPTOP')`,
		machineID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1::uuid, $2::uuid, $3::uuid, 'SecretRepo', '/tmp/secret', $4)`,
		projectID, f.orgID, f.alice.ID, machineID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		switch st.GetUserText() {
		case "spawn wide child":
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:       "req-surf-child",
						Role:            "Child",
						Prompt:          "spawn wide grandchild",
						ProfileOverride: childProf.Slug,
						Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				in, rerr := stream.Recv()
				if rerr != nil {
					return rerr
				}
				if upd := in.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
					break
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "parent done"},
				},
			})
		case "spawn wide grandchild":
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:       "req-surf-grandchild",
						Role:            "Grandchild",
						Prompt:          "leaf",
						ProfileOverride: grandchildProf.Slug,
						Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				in, rerr := stream.Recv()
				if rerr != nil {
					return rerr
				}
				if upd := in.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
					break
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "child done"},
				},
			})
		default:
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "grandchild done"},
				},
			})
		}
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &projectID, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, parentProf.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}
	cmd, err := rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "spawn wide child",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	f.harnessSrv.mu.Lock()
	cfgs := append([]*harnesspb.ConfigureSessionRequest(nil), f.harnessSrv.configs...)
	f.harnessSrv.mu.Unlock()
	if len(cfgs) < 3 {
		t.Fatalf("expected 3 ConfigureSessionRequests (parent, child, grandchild), got %d", len(cfgs))
	}

	for idx, label := range []string{"parent", "child", "grandchild"} {
		for _, srv := range cfgs[idx].GetMcpServers() {
			switch srv.GetName() {
			case "guild-tools", "guild-machine", "guild-machine-write":
				t.Fatalf("%s must NOT mount disabled surface %q (got %+v)", label, srv.GetName(), cfgs[idx].GetMcpServers())
			}
		}
	}

	// Verify child and grandchild actor_bindings carry server-side denylists for the disabled surfaces
	// AND child turn_commands did NOT inherit machine_binding.
	subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
	if err != nil || len(subs) != 2 {
		t.Fatalf("expected 2 subagent runs, got len=%d err=%v", len(subs), err)
	}
	for _, sr := range subs {
		for _, wantDenied := range []string{"thread_history", "thread_search", "app_publish", "project_read", "project_exec"} {
			if !slices.Contains(sr.ToolDenylist, wantDenied) {
				t.Fatalf("subagent %s (%s) missing server-side denylist entry %q in %v", sr.ID, sr.Role, wantDenied, sr.ToolDenylist)
			}
		}
		if sr.ChildChatID != nil {
			var hasMachineBinding bool
			if err := f.pool.QueryRow(ctx, `
				SELECT COALESCE(payload ? 'machine_binding', false)
				FROM turn_commands WHERE chat_id = $1::uuid LIMIT 1
			`, *sr.ChildChatID).Scan(&hasMachineBinding); err == nil && hasMachineBinding {
				t.Fatalf("subagent %s (%s) must NOT inherit machine_binding when include_machine_tools=false", sr.ID, sr.Role)
			}
		}
	}
}

func TestSubagentProfileOverrideCannotWidenThreadConcurrencyOrDepthCeiling(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Root Thread Profile caps max_concurrent = 1 (and max_depth = 2).
	rootProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "tight-concurrency-root",
		Label:      "Tight Root",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        2,
			MaxConcurrent:   1,
			MaxTotalPerTurn: 4,
			AllowedProfiles: []string{"wide-concurrency-child"},
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(root): %v", err)
	}
	// Allowed child Profile attempts to allow max_concurrent = 4.
	wideChildProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "wide-concurrency-child",
		Label:      "Wide Child",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        3,
			MaxConcurrent:   4,
			MaxTotalPerTurn: 10,
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(wideChild): %v", err)
	}

	var nestedRejection atomic.Value
	f.harnessSrv.mu.Lock()
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		switch st.GetUserText() {
		case "start child 1":
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId:       "req-c1",
						Role:            "Child1",
						Prompt:          "try nested spawn while active",
						ProfileOverride: wideChildProf.Slug,
						Mode:            harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				in, rerr := stream.Recv()
				if rerr != nil {
					return rerr
				}
				if upd := in.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
					break
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "root done"},
				},
			})
		case "try nested spawn while active":
			// Child1 is currently active (1/1 concurrent slots on the Thread).
			// Attempting a nested spawn using wideChildProf (max_concurrent=4) MUST be rejected
			// by the inherited Thread ceiling of max_concurrent=1!
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
					SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
						RequestId: "req-grandchild-overflow",
						Role:      "GrandchildOverflow",
						Prompt:    "should be rejected",
						Mode:      harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
					},
				},
			}); err != nil {
				return err
			}
			for {
				in, rerr := stream.Recv()
				if rerr != nil {
					return rerr
				}
				if sp := in.GetSubagentSpawned(); sp != nil {
					if sp.GetAccepted() {
						nestedRejection.Store("ACCEPTED_UNEXPECTEDLY")
					} else {
						nestedRejection.Store(sp.GetErrorMessage())
					}
					break
				}
			}
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    2,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "child done"},
				},
			})
		default:
			return stream.Send(&harnesspb.ServerFrame{
				Seq:    1,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "unexpected"},
				},
			})
		}
	}
	f.harnessSrv.mu.Unlock()

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, rootProf.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "start child 1",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	rej, _ := nestedRejection.Load().(string)
	if rej == "" || rej == "ACCEPTED_UNEXPECTEDLY" || !strings.Contains(strings.ToLower(rej), "concurrent") {
		t.Fatalf("expected nested spawn to be rejected by inherited max_concurrent=1 ceiling, got %q", rej)
	}
}

func TestDurablePendingMemoryPreservedOnMCPToolIsError(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	var (
		returnIsError atomic.Bool
		retainCalls   atomic.Int32
	)
	returnIsError.Store(true)

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpcReq struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpcReq)
		if rpcReq.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if rpcReq.Method == "tools/call" && rpcReq.Params.Name == "retain_turn" {
			retainCalls.Add(1)
			if returnIsError.Load() {
				// JSON-RPC 200 OK with application-level isError: true!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpcReq.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]any{{"type": "text", "text": "memory store quota temporarily exceeded"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpcReq.ID,
				"result": map[string]any{
					"isError": false,
					"content": []map[string]any{{"type": "text", "text": "retained ok"}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpcReq.ID,
			"result": map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "memory-iserror", "version": "1.0"},
			},
		})
	}))
	t.Cleanup(hookSrv.Close)

	prof, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:      f.orgID,
		Slug:       "retain-iserror-profile",
		Label:      "Retain IsError",
		HarnessID:  f.harness.ID,
		ModelRoute: "gpt-5",
		HooksConfig: &runtime.HooksConfig{
			Hooks: []runtime.LifecycleHook{{
				ID:        "retain-iserror",
				Event:     runtime.HookEventAfterTurn,
				MCPURL:    hookSrv.URL,
				ToolName:  "retain_turn",
				TimeoutMs: 2000,
			}},
		},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}
	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, prof.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}

	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		Content:  "save this preference",
		SendMode: "queue",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Wait for the initial retain call to observe isError=true and record attempts>=1
	// WITHOUT clearing pending_memory.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var hasPending bool
		var attempts int
		var lastErr string
		_ = f.pool.QueryRow(ctx, `
			SELECT payload ? 'pending_memory',
			       COALESCE((payload->'pending_memory'->>'attempts')::int, 0),
			       COALESCE(payload->'pending_memory'->>'last_error', '')
			FROM turn_commands WHERE id = $1::uuid
		`, cmd.ID).Scan(&hasPending, &attempts, &lastErr)
		if hasPending && attempts >= 1 && strings.Contains(lastErr, "quota temporarily exceeded") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected pending_memory preserved after MCP isError=true (hasPending=%v attempts=%d lastErr=%q)", hasPending, attempts, lastErr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Once tool starts returning isError: false, FlushPendingMemory delivers and clears it.
	returnIsError.Store(false)
	if err := f.rt.FlushPendingMemory(ctx); err != nil {
		t.Fatalf("FlushPendingMemory: %v", err)
	}
	var hasPending bool
	if err := f.pool.QueryRow(ctx, `SELECT payload ? 'pending_memory' FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&hasPending); err != nil {
		t.Fatalf("check pending_memory cleared: %v", err)
	}
	if hasPending {
		t.Fatal("expected pending_memory to be cleared after successful retain retry")
	}
	if retainCalls.Load() < 2 {
		t.Fatalf("expected at least 2 retain tool calls, got %d", retainCalls.Load())
	}
}

func TestSubagentAllowlistQualifiesBareAndUnderscoreIntersection(t *testing.T) {
	cases := []struct {
		name        string
		parentAllow []string
		spawnAllow  []string
	}{
		{
			name:        "bare_parent_underscore_child",
			parentAllow: []string{"list_items"},
			spawnAllow:  []string{"docs_list_items"},
		},
		{
			name:        "underscore_parent_bare_child",
			parentAllow: []string{"docs_list_items"},
			spawnAllow:  []string{"list_items"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := setupRuntimeTest(t)
			ctx := context.Background()

			prof := *f.profile
			prof.MCPPolicy.ToolAllowlist = tc.parentAllow
			prof.SubagentPolicy.Enabled = true
			if _, err := f.store.UpsertProfile(ctx, prof); err != nil {
				t.Fatalf("UpsertProfile: %v", err)
			}

			f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
				st := first.GetStartTurn()
				turnID := st.GetTurnId()
				if st.GetUserText() == "child-work" {
					return stream.Send(&harnesspb.ServerFrame{
						Seq:    1,
						TurnId: turnID,
						Event: &harnesspb.ServerFrame_TurnCompleted{
							TurnCompleted: &harnesspb.TurnCompleted{
								Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
								FinalText: "child ok",
							},
						},
					})
				}
				if err := stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: turnID,
					Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
						SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
							RequestId:     "req-" + tc.name,
							Role:          "Narrowed Child",
							Prompt:        "child-work",
							Mode:          harnesspb.SubagentMode_SUBAGENT_MODE_SYNC,
							ToolAllowlist: tc.spawnAllow,
						},
					},
				}); err != nil {
					return err
				}
				for {
					cf, err := stream.Recv()
					if err != nil {
						return err
					}
					if upd := cf.GetSubagentUpdate(); upd != nil && upd.GetTerminal() {
						break
					}
				}
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    2,
					TurnId: turnID,
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
							FinalText: "parent ok",
						},
					},
				})
			}

			chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
			if err != nil {
				t.Fatalf("CreateChat: %v", err)
			}
			cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
				MessageID: crypto.UUIDv7(),
				Content:   "spawn child " + tc.name,
			})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

			subs, err := f.store.ListSubagentRunsByParentChat(ctx, chat.ID)
			if err != nil || len(subs) != 1 {
				t.Fatalf("ListSubagentRunsByParentChat: %d err=%v", len(subs), err)
			}
			gotAllow := subs[0].ToolAllowlist
			if len(gotAllow) != 1 || gotAllow[0] != "docs:list_items" {
				t.Fatalf("expected explicitly qualified [docs:list_items], got %v", gotAllow)
			}
			if !gateway.ToolAllowedByAllowlist(gotAllow, "docs", "list_items") {
				t.Fatalf("expected (docs, list_items) to be allowed by %v", gotAllow)
			}
			if gateway.ToolAllowedByAllowlist(gotAllow, "other", "docs_list_items") {
				t.Fatalf("expected (other, docs_list_items) to be DENIED by %v", gotAllow)
			}
			if gateway.ToolAllowedByAllowlist(gotAllow, "other", "list_items") {
				t.Fatalf("expected (other, list_items) to be DENIED by %v", gotAllow)
			}
		})
	}
}

func TestHeadlessRunSteerAndCancelRequireOwnershipNotAdmin(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Create a second user who is an org admin (not the owner of Alice's run).
	adminUser := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: f.orgID,
		Email: "org-admin@example.com",
		Role:  "admin",
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, display_name, role)
		VALUES ($1::uuid, $2::uuid, $3, '', 'Org Admin', 'admin')
	`, adminUser.ID, f.orgID, adminUser.Email); err != nil {
		t.Fatalf("insert org admin: %v", err)
	}

	turnStarted := make(chan struct{})
	steeredCh := make(chan string, 2)
	cancelCh := make(chan struct{}, 2)
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		close(turnStarted)
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if steer := cf.GetSteerTurn(); steer != nil {
				steeredCh <- steer.GetText()
			}
			if cf.GetCancelTurn() != nil {
				cancelCh <- struct{}{}
				return stream.Send(&harnesspb.ServerFrame{
					Seq:    1,
					TurnId: st.GetTurnId(),
					Event: &harnesspb.ServerFrame_TurnCompleted{
						TurnCompleted: &harnesspb.TurnCompleted{
							Status: harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
						},
					},
				})
			}
		}
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "alice long running turn",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	select {
	case <-turnStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Alice's turn to start")
	}

	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	mux := http.NewServeMux()
	withHeaderUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := f.alice
			if r.Header.Get("X-Test-Caller") == "admin" {
				u = adminUser
			}
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	h.RegisterRoutes(mux, withHeaderUser, withHeaderUser, withHeaderUser)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	doReq := func(caller, method, path string, body any) *http.Response {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, rdr)
		req.Header.Set("X-Test-Caller", caller)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s (%s): %v", method, path, caller, err)
		}
		return resp
	}

	// 1. Admin CAN inspect Alice's run read-only via GET /api/v1/runs/{id}.
	resp := doReq("admin", http.MethodGet, "/api/v1/runs/"+cmd.ID, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected admin GET /api/v1/runs/{id} to succeed (200), got %d", resp.StatusCode)
	}

	// 2. Admin MUST NOT be allowed to steer or cancel Alice's run (403 Forbidden).
	resp = doReq("admin", http.MethodPost, "/api/v1/runs/"+cmd.ID+"/steer", map[string]any{"text": "admin hijack"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected admin POST /steer on another member's run to return 403, got %d", resp.StatusCode)
	}
	resp = doReq("admin", http.MethodPost, "/api/v1/runs/"+cmd.ID+"/cancel", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected admin POST /cancel on another member's run to return 403, got %d", resp.StatusCode)
	}

	// Direct Runtime calls as non-owner admin must also return 403.
	if err := f.rt.SteerRun(ctx, f.orgID, adminUser.ID, chat.ID, cmd.ID, "direct hijack"); err == nil {
		t.Fatal("expected direct Runtime.SteerRun by non-owner to fail")
	}
	if err := f.rt.CancelRun(ctx, f.orgID, adminUser.ID, chat.ID, cmd.ID); err == nil {
		t.Fatal("expected direct Runtime.CancelRun by non-owner to fail")
	}

	// 3. Owner (Alice) CAN steer and cancel her own run.
	resp = doReq("alice", http.MethodPost, "/api/v1/runs/"+cmd.ID+"/steer", map[string]any{"text": "alice guidance"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected owner POST /steer to return 200, got %d", resp.StatusCode)
	}
	select {
	case got := <-steeredCh:
		if got != "alice guidance" {
			t.Fatalf("unexpected steer text: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Alice's steer frame")
	}

	resp = doReq("alice", http.MethodPost, "/api/v1/runs/"+cmd.ID+"/cancel", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected owner POST /cancel to return 200, got %d", resp.StatusCode)
	}
	select {
	case <-cancelCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Alice's cancel frame")
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "cancelled")
}

func TestHeadlessRunReturnsFullUntruncatedFinalText(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	// Build a 2,000-character output (far exceeding the 500-rune agent_runs.summary cap).
	longOutput := strings.Repeat("0123456789abcdefghij", 100)
	if len(longOutput) != 2000 {
		t.Fatalf("expected 2000-char test output, got %d", len(longOutput))
	}

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: longOutput,
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "produce long headless response",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	// Simulate post-eviction / post-restart Runtime with empty in-memory runStreams.
	rtRestarted := runtime.NewRuntime(
		runtime.RuntimeConfig{Atespace: "guild"},
		f.store,
		f.threadsStore,
		f.objects,
		f.mockSub,
		runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	t.Cleanup(func() { _ = rtRestarted.Close() })

	h := runtime.NewHandler(rtRestarted, f.store, f.threadsStore)
	mux := http.NewServeMux()
	withAlice := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	h.RegisterRoutes(mux, withAlice, withAlice, withAlice)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// 1. GET /api/v1/runs/{id} must return the complete 2,000-character final_text.
	getResp, err := http.Get(srv.URL + "/api/v1/runs/" + cmd.ID)
	if err != nil {
		t.Fatalf("GET /api/v1/runs/{id}: %v", err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/runs/{id} status=%d", getResp.StatusCode)
	}
	var view runtime.HeadlessRunView
	if err := json.NewDecoder(getResp.Body).Decode(&view); err != nil {
		t.Fatalf("decode HeadlessRunView: %v", err)
	}
	if view.FinalText != longOutput {
		t.Fatalf("GET /api/v1/runs/{id} final_text len=%d, want %d (truncated!)", len(view.FinalText), len(longOutput))
	}

	// 2. Post-eviction GET /api/v1/runs/{id}/events SSE fallback must ALSO reconstruct the complete 2,000-char final_text.
	evResp, err := http.Get(srv.URL + "/api/v1/runs/" + cmd.ID + "/events")
	if err != nil {
		t.Fatalf("GET /api/v1/runs/{id}/events: %v", err)
	}
	evBody, _ := io.ReadAll(evResp.Body)
	_ = evResp.Body.Close()
	if evResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events status=%d body=%s", evResp.StatusCode, string(evBody))
	}
	if !strings.Contains(string(evBody), longOutput) {
		t.Fatalf("expected post-eviction SSE completed event to contain full 2000-char output, got len=%d body=%q", len(evBody), string(evBody))
	}
}

func TestHeadlessRunSSEResyncsStaleGenerationCursor(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TextDelta{TextDelta: &harnesspb.TextDelta{Delta: "recovered final answer"}},
		}); err != nil {
			return err
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "recovered final answer",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "check stale SSE cursor",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")

	h := runtime.NewHandler(f.rt, f.store, f.threadsStore)
	mux := http.NewServeMux()
	withAlice := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	h.RegisterRoutes(mux, withAlice, withAlice, withAlice)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	fetchSSE := func(lastEventID string) string {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/runs/"+cmd.ID+"/events", nil)
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /events (Last-Event-ID=%q): %v", lastEventID, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /events (Last-Event-ID=%q) status=%d body=%s", lastEventID, resp.StatusCode, string(body))
		}
		return string(body)
	}

	// Capture an actual event ID emitted by the current stream generation (<gen>:<seq>).
	freshBody := fetchSSE("")
	var firstGenID string
	for _, line := range strings.Split(freshBody, "\n") {
		if strings.HasPrefix(line, "id: ") {
			firstGenID = strings.TrimSpace(strings.TrimPrefix(line, "id: "))
			break
		}
	}
	if !strings.Contains(firstGenID, ":") {
		t.Fatalf("expected generation-qualified SSE id (<gen>:<seq>), got %q in:\n%s", firstGenID, freshBody)
	}

	// 1. Stale cursors from a previous runtime generation MUST trigger resync + replay completed!
	for _, staleID := range []string{"50", "old-generation-uuid:1", "old-generation-uuid:50", "malformed:cursor"} {
		body := fetchSSE(staleID)
		if !strings.Contains(body, "event: resync\n") || !strings.Contains(body, `"reason":"replay_cursor_stale"`) {
			t.Fatalf("expected resync replay_cursor_stale for Last-Event-ID=%q, got:\n%s", staleID, body)
		}
		if !strings.Contains(body, "event: completed\n") || !strings.Contains(body, "recovered final answer") {
			t.Fatalf("expected replayed completed event for stale Last-Event-ID=%q, got:\n%s", staleID, body)
		}
	}

	// 2. Same-generation cursor (<gen>:1) replays remaining events cleanly WITHOUT resync.
	sameGenBody := fetchSSE(firstGenID)
	if strings.Contains(sameGenBody, "event: resync\n") {
		t.Fatalf("did not expect resync for valid same-generation cursor %q, got:\n%s", firstGenID, sameGenBody)
	}
	if !strings.Contains(sameGenBody, "event: completed\n") {
		t.Fatalf("expected completed event for same-generation cursor %q, got:\n%s", firstGenID, sameGenBody)
	}
}

func TestWorkloadRoleChangeReplacesThreadActorAndEnforcesImmediatelyInGateway(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	gwStore := gateway.NewStore(f.pool, masterKey)

	workloadUserID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, display_name, role, identity_type, oidc_roles)
		VALUES ($1::uuid, $2::uuid, 'workload-role-drift@example.com', '', 'CI Bot', 'member', 'oidc', ARRAY['mcp:alpha'])
	`, workloadUserID, f.orgID); err != nil {
		t.Fatalf("insert workload user: %v", err)
	}

	// Run 1: workload has role ["mcp:alpha"].
	cmd1, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, workloadUserID, "", f.profile.Slug, "run 1", nil, true, nil, &runtime.PrincipalInfo{
		OrgID:         f.orgID,
		UserID:        workloadUserID,
		PrincipalKind: "workload",
		Email:         "workload-role-drift@example.com",
		Role:          "bot",
		OIDCRoles:     []string{"mcp:alpha"},
	})
	if err != nil {
		t.Fatalf("SubmitHeadlessRun(1): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, cmd1.ChatID, "completed")

	cb1, err := f.store.GetChatBinding(ctx, cmd1.ChatID)
	if err != nil || cb1.ActiveActorUID == nil || *cb1.ActiveActorUID == "" {
		t.Fatalf("GetChatBinding(1): %+v err=%v", cb1, err)
	}
	uid1 := *cb1.ActiveActorUID
	caller1, err := gwStore.ResolveActorBinding(ctx, uid1)
	if err != nil {
		t.Fatalf("ResolveActorBinding(uid1): %v", err)
	}
	if !slices.Equal(caller1.Roles, []string{"mcp:alpha"}) {
		t.Fatalf("expected run 1 gateway roles [mcp:alpha], got %v", caller1.Roles)
	}

	// Run 2: SAME thread, workload roles changed to ["mcp:beta"] (removed mcp:alpha, added mcp:beta).
	cmd2, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, workloadUserID, cmd1.ChatID, f.profile.Slug, "run 2", nil, true, nil, &runtime.PrincipalInfo{
		OrgID:         f.orgID,
		UserID:        workloadUserID,
		PrincipalKind: "workload",
		Email:         "workload-role-drift@example.com",
		Role:          "bot",
		OIDCRoles:     []string{"mcp:beta"},
	})
	if err != nil {
		t.Fatalf("SubmitHeadlessRun(2): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd2.ID, cmd2.ChatID, "completed")

	cb2, err := f.store.GetChatBinding(ctx, cmd1.ChatID)
	if err != nil || cb2.ActiveActorUID == nil || *cb2.ActiveActorUID == "" {
		t.Fatalf("GetChatBinding(2): %+v err=%v", cb2, err)
	}
	uid2 := *cb2.ActiveActorUID
	if uid2 == uid1 {
		t.Fatalf("expected Thread Actor to be replaced when workload roles changed, still %s", uid1)
	}
	if oldBinding, _ := f.store.GetActiveByUID(ctx, uid1); oldBinding != nil {
		t.Fatalf("expected previous Actor binding %s to be revoked, still active", uid1)
	}
	// Gateway immediately resolves new ActorUID with the updated roles (zero cache lag).
	caller2, err := gwStore.ResolveActorBinding(ctx, uid2)
	if err != nil {
		t.Fatalf("ResolveActorBinding(uid2): %v", err)
	}
	if !slices.Equal(caller2.Roles, []string{"mcp:beta"}) {
		t.Fatalf("expected run 2 gateway roles [mcp:beta], got %v", caller2.Roles)
	}

	// Run 3: SAME thread, ALL workload roles revoked ([]). Must replace Actor again and grant 0 roles!
	cmd3, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, workloadUserID, cmd1.ChatID, f.profile.Slug, "run 3", nil, true, nil, &runtime.PrincipalInfo{
		OrgID:         f.orgID,
		UserID:        workloadUserID,
		PrincipalKind: "workload",
		Email:         "workload-role-drift@example.com",
		Role:          "bot",
		OIDCRoles:     []string{},
	})
	if err != nil {
		t.Fatalf("SubmitHeadlessRun(3): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd3.ID, cmd3.ChatID, "completed")

	cb3, err := f.store.GetChatBinding(ctx, cmd1.ChatID)
	if err != nil || cb3.ActiveActorUID == nil || *cb3.ActiveActorUID == "" {
		t.Fatalf("GetChatBinding(3): %+v err=%v", cb3, err)
	}
	uid3 := *cb3.ActiveActorUID
	if uid3 == uid2 {
		t.Fatalf("expected Thread Actor to be replaced when workload roles were cleared, still %s", uid2)
	}
	caller3, err := gwStore.ResolveActorBinding(ctx, uid3)
	if err != nil {
		t.Fatalf("ResolveActorBinding(uid3): %v", err)
	}
	if len(caller3.Roles) != 0 {
		t.Fatalf("expected run 3 gateway roles to be empty after revocation, got %v", caller3.Roles)
	}
}

type fakeOrgSettingsKV struct {
	kv map[string]string
}

func (f *fakeOrgSettingsKV) GetIdentity(_ context.Context, _ string) (*org.Identity, error) {
	return &org.Identity{Name: "Test Org"}, nil
}

func (f *fakeOrgSettingsKV) GetKV(_ context.Context, _, key string) (string, bool, error) {
	v, ok := f.kv[key]
	return v, ok, nil
}

func TestInheritedOrgSessionEndHookRunsOnEndSessionAndRespectsProfileOptOut(t *testing.T) {
	sessionEndCh := make(chan string, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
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
		case "tools/call":
			if req.Params.Name == "flush_session_end" {
				threadID := r.Header.Get("X-Guild-Thread-ID")
				sessionEndCh <- threadID
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}},
			})
		}
	}))
	t.Cleanup(hookSrv.Close)

	orgHooksJSON, err := json.Marshal(runtime.HooksConfig{
		Hooks: []runtime.LifecycleHook{{
			ID:        "org-session-end",
			Event:     runtime.HookEventSessionEnd,
			MCPURL:    hookSrv.URL,
			ToolName:  "flush_session_end",
			TimeoutMs: 2000,
		}},
	})
	if err != nil {
		t.Fatalf("marshal org hooks: %v", err)
	}

	f := setupRuntimeTest(t, runtime.WithOrgSettings(&fakeOrgSettingsKV{
		kv: map[string]string{
			runtime.DefaultHooksKVKey: string(orgHooksJSON),
		},
	}))
	ctx := context.Background()

	// Profile A: HooksConfig == nil (inherits org default_hooks_config).
	inheritProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           f.orgID,
		Slug:            "inherit-session-end",
		Label:           "Inherit Session End",
		HarnessID:       f.harness.ID,
		ModelRoute:      "gpt-5",
		HooksConfig:     nil,
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(inherit): %v", err)
	}

	// Profile B: HooksConfig == &HooksConfig{Hooks: []LifecycleHook{}} (explicit opt-out).
	optOutProf, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           f.orgID,
		Slug:            "optout-session-end",
		Label:           "OptOut Session End",
		HarnessID:       f.harness.ID,
		ModelRoute:      "gpt-5",
		HooksConfig:     &runtime.HooksConfig{Hooks: []runtime.LifecycleHook{}},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile(optout): %v", err)
	}

	// 1. Thread on inheriting profile -> EndSession MUST dispatch org-level on_session_end hook!
	chatInherit, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(inherit): %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chatInherit.ID, inheritProf.ID); err != nil {
		t.Fatalf("SetChatProfile(inherit): %v", err)
	}
	f.rt.EndSession(ctx, f.orgID, f.alice.ID, chatInherit.ID, "thread_archived")

	select {
	case gotThread := <-sessionEndCh:
		if gotThread != chatInherit.ID {
			t.Fatalf("expected on_session_end for %s, got %s", chatInherit.ID, gotThread)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for inherited org on_session_end hook to fire")
	}

	// 2. Thread on opted-out profile -> EndSession MUST NOT dispatch org-level on_session_end hook!
	chatOptOut, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(optout): %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chatOptOut.ID, optOutProf.ID); err != nil {
		t.Fatalf("SetChatProfile(optout): %v", err)
	}
	f.rt.EndSession(ctx, f.orgID, f.alice.ID, chatOptOut.ID, "thread_deleted")

	select {
	case unexpected := <-sessionEndCh:
		t.Fatalf("expected opted-out profile NOT to fire org on_session_end hook, got thread %s", unexpected)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAnswerQuestionDeliversAuthoritativePersistedAnswer(t *testing.T) {
	ctx := context.Background()
	f := setupRuntimeTest(t)

	gotAnswers := make(chan *harnesspb.AskUserResponse, 4)
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		questions := []struct {
			seq uint64
			qID string
		}{
			{1, "q-dup"},
			{2, "q-empty"},
			{3, "q-race"},
		}
		for _, q := range questions {
			if err := stream.Send(&harnesspb.ServerFrame{
				Seq:    q.seq,
				TurnId: st.GetTurnId(),
				Event: &harnesspb.ServerFrame_AskUserRequest{
					AskUserRequest: &harnesspb.AskUserRequest{
						QuestionId: q.qID,
						Questions: []*harnesspb.QuestionItem{
							{Key: "env", Header: "Target", Prompt: "Which env?", Options: []*harnesspb.QuestionOption{{Label: "staging"}, {Label: "prod"}}},
						},
					},
				},
			}); err != nil {
				return err
			}
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			gotAnswers <- cf.GetAskUserResponse()
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    4,
			TurnId: st.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "all answered",
				},
			},
		})
	}

	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	cmd, err := f.rt.Submit(ctx, f.orgID, f.alice.ID, chat.ID, threads.SubmitTurnRequest{
		MessageID: crypto.UUIDv7(),
		Content:   "Ask three questions",
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	waitForQuestionEvent := func(qID string) string {
		t.Helper()
		reqID := runtime.RuntimeEventID("question:" + cmd.ID + ":" + qID)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			evs, _ := f.threadsStore.ListEvents(ctx, f.orgID, chat.ID)
			for _, e := range evs {
				if e.ID == reqID {
					return reqID
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for question_request %s", qID)
		return ""
	}

	// Case 1: Submission 1 already durably committed [["staging"]], then duplicate submission 2
	// arrives with [["prod"]] and is the first to reach turn.deliverQuestion.
	// Runtime MUST deliver the authoritative persisted [["staging"]] to the harness.
	req1 := waitForQuestionEvent("q-dup")
	ansEvID1 := runtime.RuntimeEventID("question-answer:" + chat.ID + ":" + req1)
	if _, inserted, err := f.threadsStore.AppendEvent(ctx, chat.ID, ansEvID1, "question_answer", map[string]any{
		"type":       "question_answer",
		"request_id": req1,
		"answers":    [][]string{{"staging"}},
	}); err != nil || !inserted {
		t.Fatalf("seed winning question_answer: inserted=%v err=%v", inserted, err)
	}
	if err := f.rt.AnswerQuestion(ctx, chat.ID, req1, [][]string{{"prod"}}); err != nil {
		t.Fatalf("AnswerQuestion(duplicate): %v", err)
	}
	select {
	case resp := <-gotAnswers:
		vals := resp.GetAnswers()["env"].GetValues()
		if resp.GetQuestionId() != "q-dup" || len(vals) != 1 || vals[0] != "staging" {
			t.Fatalf("expected harness to receive authoritative persisted answer [staging], got %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AskUserResponse q-dup")
	}

	// Case 2: Winning persisted answer is empty [][]string{}, duplicate sends [["late"]].
	// Runtime MUST deliver empty answer map matching thread_events.
	req2 := waitForQuestionEvent("q-empty")
	ansEvID2 := runtime.RuntimeEventID("question-answer:" + chat.ID + ":" + req2)
	if _, inserted, err := f.threadsStore.AppendEvent(ctx, chat.ID, ansEvID2, "question_answer", map[string]any{
		"type":       "question_answer",
		"request_id": req2,
		"answers":    [][]string{},
	}); err != nil || !inserted {
		t.Fatalf("seed empty question_answer: inserted=%v err=%v", inserted, err)
	}
	if err := f.rt.AnswerQuestion(ctx, chat.ID, req2, [][]string{{"late"}}); err != nil {
		t.Fatalf("AnswerQuestion(late duplicate): %v", err)
	}
	select {
	case resp := <-gotAnswers:
		if resp.GetQuestionId() != "q-empty" || len(resp.GetAnswers()) != 0 {
			t.Fatalf("expected harness to receive authoritative empty answer map, got %+v", resp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AskUserResponse q-empty")
	}

	// Case 3: Concurrent duplicate submissions race on q-race; the harness response MUST match
	// the exact winning row persisted in thread_events.
	req3 := waitForQuestionEvent("q-race")
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, ans := range [][][]string{{{"alpha"}}, {{"beta"}}, {{"gamma"}}} {
		ansCopy := ans
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if aerr := f.rt.AnswerQuestion(ctx, chat.ID, req3, ansCopy); aerr != nil {
				t.Errorf("concurrent AnswerQuestion(%v): %v", ansCopy, aerr)
			}
		}()
	}
	close(start)
	wg.Wait()

	var resp3 *harnesspb.AskUserResponse
	select {
	case resp3 = <-gotAnswers:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AskUserResponse q-race")
	}

	ansEvID3 := runtime.RuntimeEventID("question-answer:" + chat.ID + ":" + req3)
	var rawPayload []byte
	if err := f.pool.QueryRow(ctx, `SELECT payload FROM thread_events WHERE id = $1::uuid`, ansEvID3).Scan(&rawPayload); err != nil {
		t.Fatalf("query persisted question_answer: %v", err)
	}
	var persisted struct {
		Answers [][]string `json:"answers"`
	}
	if err := json.Unmarshal(rawPayload, &persisted); err != nil {
		t.Fatalf("unmarshal persisted payload: %v", err)
	}
	gotVals := resp3.GetAnswers()["env"].GetValues()
	if len(persisted.Answers) != 1 || len(persisted.Answers[0]) != 1 || len(gotVals) != 1 || gotVals[0] != persisted.Answers[0][0] {
		t.Fatalf("harness answer %v diverged from persisted thread_events answer %#v", gotVals, persisted.Answers)
	}

	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
}

func TestRoutineRunChatTurnEndedNotificationIsLeftToScheduler(t *testing.T) {
	events := make(chan struct{}, 1)
	f := setupRuntimeTest(t, runtime.WithTurnEndedHook(func(_ context.Context, _, _, _, _ string, _ bool) {
		events <- struct{}{}
	}))
	ctx := context.Background()

	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "done"}},
		})
	}

	deliveryTitle := "Morning digest"
	delivery, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &deliveryTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(delivery): %v", err)
	}
	runTitle := "Morning digest — 2026-12-15T09:00:00Z"
	runChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &runTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(run): %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE chats SET type = 'routine', internal = true, parent_chat_id = $1::uuid, title = $2 WHERE id = $3::uuid`, delivery.ID, runTitle, runChat.ID); err != nil {
		t.Fatalf("mark run chat routine: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, runChat.ID, f.profile.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}

	cmd, _, err := f.rt.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, runChat.ID, "assistant", "run routine", nil, true, nil, nil)
	if err != nil {
		t.Fatalf("SubmitHeadlessRun: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, runChat.ID, "completed")

	select {
	case <-events:
		t.Fatal("runtime must not emit a completion notification for a routine run chat; the scheduler emits it after delivery commits")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestShutdownLeavesRoutineTurnRecoverable(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	spy := &substrateSpyManager{Manager: f.mockSub}
	var provisions atomic.Int32
	spy.onProvisionActor = func(pctx context.Context, spec substrate.ActorSpec, next func(context.Context, substrate.ActorSpec) (*substrate.ActorHandle, error)) (*substrate.ActorHandle, error) {
		provisions.Add(1)
		return next(pctx, spec)
	}
	newRuntime := func() *runtime.Runtime {
		return runtime.NewRuntime(
			runtime.RuntimeConfig{
				Atespace:                   "guild",
				GatewayBaseURL:             "http://guild-gateway.guild.svc/v1",
				GatewayMCPURL:              "http://guild-gateway.guild.svc/mcp",
				SelfBaseURL:                "http://guild-server.guild.svc:8080",
				CancelGracePeriod:          2 * time.Second,
				StreamReconnectMaxAttempts: 3,
				StreamReconnectBaseBackoff: 20 * time.Millisecond,
			},
			f.store,
			f.threadsStore,
			f.objects,
			spy,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
	}

	started := make(chan struct{})
	firstEnded := make(chan struct{})
	var calls atomic.Int32
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if calls.Add(1) == 1 {
			close(started)
			<-stream.Context().Done()
			close(firstEnded)
			return stream.Context().Err()
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "resumed after shutdown"}},
		})
	}

	deliveryTitle := "Shutdown routine"
	delivery, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &deliveryTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(delivery): %v", err)
	}
	runTitle := "Shutdown routine — 2026-12-16T09:00:00Z"
	runChat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &runTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(run): %v", err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE chats SET type = 'routine', internal = true, parent_chat_id = $1::uuid, title = $2 WHERE id = $3::uuid`, delivery.ID, runTitle, runChat.ID); err != nil {
		t.Fatalf("mark run chat routine: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, runChat.ID, f.profile.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}

	rt1 := newRuntime()
	cmd, _, err := rt1.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, runChat.ID, "assistant", "run routine", nil, true, nil, nil)
	if err != nil {
		t.Fatalf("SubmitHeadlessRun: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for routine turn to start")
	}

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- rt1.Shutdown() }()
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return promptly")
	}
	select {
	case <-firstEnded:
	case <-time.After(time.Second):
		t.Fatal("first harness stream did not end after Shutdown")
	}

	var status string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&status); err != nil {
		t.Fatalf("load turn command status: %v", err)
	}
	if status != "running" {
		t.Fatalf("expected turn command to stay running after Shutdown, got %q", status)
	}
	var actorName string
	var activeBindings int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*), COALESCE(max(actor_name), '') FROM actor_bindings WHERE chat_id = $1::uuid AND revoked_at IS NULL`,
		runChat.ID,
	).Scan(&activeBindings, &actorName); err != nil {
		t.Fatalf("load routine actor binding: %v", err)
	}
	if activeBindings != 1 || actorName == "" {
		t.Fatalf("expected surviving routine actor binding after Shutdown, got count=%d name=%q", activeBindings, actorName)
	}
	if _, err := spy.Manager.GetActor(ctx, "guild", actorName); err != nil {
		t.Fatalf("expected routine actor %q to survive Shutdown: %v", actorName, err)
	}
	if got := provisions.Load(); got != 1 {
		t.Fatalf("provisions before recovery = %d, want 1", got)
	}

	rtRecover := newRuntime()
	t.Cleanup(func() { _ = rtRecover.Close() })
	if err := rtRecover.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, runChat.ID, "completed")
	if got := provisions.Load(); got != 1 {
		t.Fatalf("recovery provisioned new routine actor, provisions=%d want 1", got)
	}
	if _, err := spy.Manager.GetActor(ctx, "guild", actorName); err == nil {
		t.Fatalf("expected recovered routine actor %q to be deleted after settlement", actorName)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM actor_bindings WHERE chat_id = $1::uuid AND revoked_at IS NULL`, runChat.ID).Scan(&activeBindings); err != nil {
		t.Fatalf("count active bindings: %v", err)
	}
	if activeBindings != 0 {
		t.Fatalf("active routine actor bindings after settlement = %d, want 0", activeBindings)
	}
}

func TestRecoveredRoutineTurnReusesSurvivingActor(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	spy := &substrateSpyManager{Manager: f.mockSub}
	var specsMu sync.Mutex
	var capturedSpec substrate.ActorSpec
	var provisions atomic.Int32
	spy.onProvisionActor = func(pctx context.Context, spec substrate.ActorSpec, next func(context.Context, substrate.ActorSpec) (*substrate.ActorHandle, error)) (*substrate.ActorHandle, error) {
		specsMu.Lock()
		capturedSpec = spec
		specsMu.Unlock()
		provisions.Add(1)
		return next(pctx, spec)
	}
	newRuntime := func() *runtime.Runtime {
		return runtime.NewRuntime(
			runtime.RuntimeConfig{
				Atespace:                   "guild",
				GatewayBaseURL:             "http://guild-gateway.guild.svc/v1",
				GatewayMCPURL:              "http://guild-gateway.guild.svc/mcp",
				SelfBaseURL:                "http://guild-server.guild.svc:8080",
				CancelGracePeriod:          2 * time.Second,
				StreamReconnectMaxAttempts: 3,
				StreamReconnectBaseBackoff: 20 * time.Millisecond,
			},
			f.store,
			f.threadsStore,
			f.objects,
			spy,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
	}
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "done"}},
		})
	}

	deliveryTitle := "Recover routine"
	delivery, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &deliveryTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(delivery): %v", err)
	}
	createRunChat := func(title string) *threads.ChatRow {
		t.Helper()
		chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
		if err != nil {
			t.Fatalf("CreateChat(run): %v", err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE chats SET type = 'routine', internal = true, parent_chat_id = $1::uuid WHERE id = $2::uuid`, delivery.ID, chat.ID); err != nil {
			t.Fatalf("mark run chat routine: %v", err)
		}
		if err := f.store.SetChatProfile(ctx, chat.ID, f.profile.ID); err != nil {
			t.Fatalf("SetChatProfile: %v", err)
		}
		return chat
	}

	// Warm-up routine turn captures the exact template/egress policy the runtime provisions.
	run1 := createRunChat("Recover routine — warmup")
	rtWarm := newRuntime()
	cmd1, _, err := rtWarm.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, run1.ID, "assistant", "warmup", nil, true, nil, nil)
	if err != nil {
		t.Fatalf("SubmitHeadlessRun(warmup): %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd1.ID, run1.ID, "completed")
	if provisions.Load() != 1 {
		t.Fatalf("warmup provisions = %d, want 1", provisions.Load())
	}
	_ = rtWarm.Close()
	specsMu.Lock()
	spec := capturedSpec
	specsMu.Unlock()

	run2 := createRunChat("Recover routine — interrupted")
	handle, err := spy.Manager.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace:     spec.Atespace,
		NamePrefix:   "routine",
		TemplateName: spec.TemplateName,
		EgressPolicy: spec.EgressPolicy,
	})
	if err != nil {
		t.Fatalf("ProvisionActor(surviving routine): %v", err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO actor_bindings (
			actor_uid, atespace, actor_name, org_id, user_id,
			principal_kind, email, role, oidc_roles,
			chat_id, subagent_run_id, profile_id, tool_allowlist, tool_denylist, egress_policy_hash
		)
		SELECT $1, atespace, $2, org_id, user_id,
		       principal_kind, email, role, oidc_roles,
		       $3::uuid, subagent_run_id, profile_id, tool_allowlist, tool_denylist, egress_policy_hash
		FROM actor_bindings
		WHERE chat_id = $4::uuid
		ORDER BY created_at DESC
		LIMIT 1
	`, handle.UID, handle.Name, run2.ID, run1.ID); err != nil {
		t.Fatalf("seed active routine actor binding: %v", err)
	}
	cmdID := crypto.UUIDv7()
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id, kind, profile_id, last_harness_seq)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{"text":"recover routine"}'::jsonb,
		        '{"user_message":"recover routine","unattended":true}'::jsonb,
		        'running', $5, $1, 'headless_run', $6::uuid, 0)
	`, cmdID, f.orgID, f.alice.ID, run2.ID, "runtime:"+cmdID, f.profile.ID); err != nil {
		t.Fatalf("seed interrupted routine turn: %v", err)
	}

	provisions.Store(0)
	rtRecover := newRuntime()
	t.Cleanup(func() { _ = rtRecover.Close() })
	if err := rtRecover.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmdID, run2.ID, "completed")
	if provisions.Load() != 0 {
		t.Fatalf("recovery provisioned %d new routine actors, want 0", provisions.Load())
	}
	if _, gerr := spy.Manager.GetActor(ctx, "guild", handle.Name); gerr == nil {
		t.Fatalf("expected recovered routine actor %q to be deleted after settlement", handle.Name)
	}
	var activeBindings int
	if err := f.pool.QueryRow(ctx, `SELECT COUNT(*) FROM actor_bindings WHERE chat_id = $1::uuid AND revoked_at IS NULL`, run2.ID).Scan(&activeBindings); err != nil {
		t.Fatalf("count active bindings: %v", err)
	}
	if activeBindings != 0 {
		t.Fatalf("active routine actor bindings after settlement = %d, want 0", activeBindings)
	}
}

func TestRecoveredProfileOverrideHeadlessTurnReusesSurvivingActor(t *testing.T) {
	f := setupRuntimeTest(t)
	ctx := context.Background()

	spy := &substrateSpyManager{Manager: f.mockSub}
	var provisions atomic.Int32
	spy.onProvisionActor = func(pctx context.Context, spec substrate.ActorSpec, next func(context.Context, substrate.ActorSpec) (*substrate.ActorHandle, error)) (*substrate.ActorHandle, error) {
		provisions.Add(1)
		return next(pctx, spec)
	}
	newRuntime := func() *runtime.Runtime {
		return runtime.NewRuntime(
			runtime.RuntimeConfig{
				Atespace:                   "guild",
				GatewayBaseURL:             "http://guild-gateway.guild.svc/v1",
				GatewayMCPURL:              "http://guild-gateway.guild.svc/mcp",
				SelfBaseURL:                "http://guild-server.guild.svc:8080",
				CancelGracePeriod:          2 * time.Second,
				StreamReconnectMaxAttempts: 3,
				StreamReconnectBaseBackoff: 20 * time.Millisecond,
			},
			f.store,
			f.threadsStore,
			f.objects,
			spy,
			runtime.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		)
	}

	started := make(chan struct{})
	firstEnded := make(chan struct{})
	var calls atomic.Int32
	f.harnessSrv.onRunTurn = func(stream harnesspb.HarnessService_RunTurnServer, _ string, first *harnesspb.ClientFrame) error {
		st := first.GetStartTurn()
		if calls.Add(1) == 1 {
			close(started)
			<-stream.Context().Done()
			close(firstEnded)
			return stream.Context().Err()
		}
		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: st.GetTurnId(),
			Event:  &harnesspb.ServerFrame_TurnCompleted{TurnCompleted: &harnesspb.TurnCompleted{Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED, FinalText: "resumed after shutdown"}},
		})
	}

	override, err := f.store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           f.orgID,
		Slug:            "override",
		Label:           "Override",
		HarnessID:       f.harness.ID,
		ModelRoute:      "claude-sonnet-4",
		SystemPrompt:    "Override profile.",
		AvailableInWork: true,
		MCPPolicy:       runtime.MCPPolicy{Mode: "all_allowed"},
	})
	if err != nil {
		t.Fatalf("UpsertProfile(override): %v", err)
	}
	chat, err := f.threadsStore.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := f.store.SetChatProfile(ctx, chat.ID, f.profile.ID); err != nil {
		t.Fatalf("SetChatProfile: %v", err)
	}

	rt1 := newRuntime()
	cmd, _, err := rt1.SubmitHeadlessRun(ctx, f.orgID, f.alice.ID, chat.ID, override.Slug, "run override", nil, true, nil, nil)
	if err != nil {
		t.Fatalf("SubmitHeadlessRun: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for profile-override turn to start")
	}

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- rt1.Shutdown() }()
	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not return promptly")
	}
	select {
	case <-firstEnded:
	case <-time.After(time.Second):
		t.Fatal("first harness stream did not end after Shutdown")
	}

	var status string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id = $1::uuid`, cmd.ID).Scan(&status); err != nil {
		t.Fatalf("load turn command status: %v", err)
	}
	if status != "running" {
		t.Fatalf("expected turn command to stay running after Shutdown, got %q", status)
	}
	var actorName string
	var activeBindings int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*), COALESCE(max(actor_name), '') FROM actor_bindings WHERE chat_id = $1::uuid AND revoked_at IS NULL`,
		chat.ID,
	).Scan(&activeBindings, &actorName); err != nil {
		t.Fatalf("load ephemeral actor binding: %v", err)
	}
	if activeBindings != 1 || actorName == "" {
		t.Fatalf("expected surviving ephemeral actor binding after Shutdown, got count=%d name=%q", activeBindings, actorName)
	}
	if got := provisions.Load(); got != 1 {
		t.Fatalf("provisions before recovery = %d, want 1", got)
	}

	rtRecover := newRuntime()
	t.Cleanup(func() { _ = rtRecover.Close() })
	if err := rtRecover.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	waitForTurnStatus(t, f.threadsStore, cmd.ID, chat.ID, "completed")
	if got := provisions.Load(); got != 1 {
		t.Fatalf("recovery provisioned a new ephemeral actor, provisions=%d want 1", got)
	}
	if _, gerr := spy.Manager.GetActor(ctx, "guild", actorName); gerr == nil {
		t.Fatalf("expected recovered ephemeral actor %q to be deleted after settlement", actorName)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM actor_bindings WHERE chat_id = $1::uuid AND revoked_at IS NULL`, chat.ID).Scan(&activeBindings); err != nil {
		t.Fatalf("count active bindings: %v", err)
	}
	if activeBindings != 0 {
		t.Fatalf("active ephemeral actor bindings after settlement = %d, want 0", activeBindings)
	}
}
