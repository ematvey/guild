package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	natsserver "github.com/nats-io/nats-server/v2/server"
	restatetest "github.com/restatedev/sdk-go/testing"
	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
)

// MockSubstrateEnv bundles an in-process subtest.MockManager, subtest.FakeIDP,
// ActorJWT verifier, and an embedded Core NATS server + connected bus.
type MockSubstrateEnv struct {
	Manager         *subtest.MockManager
	IDP             *subtest.FakeIDP
	Verifier        *substrate.ActorJWTVerifier
	ControlAudience string
	NATSServer      *natsserver.Server
	Bus             *bus.Bus
	NATSURL         string
}

// NewMockSubstrateEnv starts an in-process Substrate MockManager, FakeIDP, and embedded Core NATS server.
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
	natsSrv, natsBus, natsURL := bustest.StartWithServer(t)
	return &MockSubstrateEnv{
		Manager:         mgr,
		IDP:             idp,
		Verifier:        verifier,
		ControlAudience: aud,
		NATSServer:      natsSrv,
		Bus:             natsBus,
		NATSURL:         natsURL,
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
	opts := []httpapi.AppOption{
		httpapi.WithSubstrateManager(e.Manager),
		httpapi.WithActorJWTVerifier(e.Verifier),
	}
	if e.Bus != nil {
		opts = append(opts, httpapi.WithBus(e.Bus))
	}
	return opts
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

// StartRestate runs the worker against the test database and routes sandbox
// calls through the in-process Substrate router.
func (e *MockSubstrateEnv) StartRestate(t *testing.T, cfg *config.Config, pool *pgxpool.Pool, listener net.Listener, model http.Handler, settings restateexec.Config) {
	t.Helper()
	if model == nil {
		model = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			WriteModelReply(w, "Hello from guild!")
		})
	}
	gateway := httptest.NewServer(model)
	t.Cleanup(gateway.Close)
	daemon, err := sandboxd.New(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if e.Bus == nil {
		e.NATSServer, e.Bus, e.NATSURL = bustest.StartWithServer(t)
	}
	t.Cleanup(db.BindBus(pool, e.Bus))
	cfg.NATSURL = e.NATSURL
	cfg.InternalKey = "test-worker-key"
	callbacks := restateexec.WorkerCallbacks{URL: "http://" + listener.Addr().String(), InternalKey: cfg.InternalKey}
	store := restateexec.NewPGStore(pool)
	stops := restateexec.NewStopRegistry()
	stopSub, err := restateexec.SubscribeTurnStops(e.Bus, stops)
	if err != nil {
		t.Fatalf("SubscribeTurnStops: %v", err)
	}
	t.Cleanup(func() { _ = stopSub.Unsubscribe() })
	worker := restateexec.NewRestateServer(restateexec.Deps{
		Store: store, Routines: store, Subagents: store, Stops: stops,
		StopPublisher: restateexec.NewNATSStopPublisher(e.Bus),
		LLM:           agentloop.NewLLMClient(gateway.URL),
		GuildTools:    callbacks, Machine: restateexec.MachineCallbacks{WorkerCallbacks: callbacks}, Push: callbacks,
		Live: restateexec.NewNATSLivePublisher(e.Bus),
		Sandbox: &restateexec.SubstrateSandboxManager{
			Manager: sandboxManager{e.Manager, daemon}, Stops: stops,
			Template: substrate.TemplateSpec{Atespace: cfg.Substrate.Atespace, HarnessName: "sandbox", ContainerName: "sandbox", Image: cfg.SandboxImage, CPUMillicores: 500, MemoryBytes: 512 << 20, DisableGoldenSnapshot: true},
		},
	}, settings)
	env := restatetest.StartWithOptions(t, worker, restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"), restatetest.DisableRestateLogs)
	cfg.RestateIngressURL = fmt.Sprintf("http://127.0.0.1:%d", env.IngressPort())
}

type sandboxManager struct {
	*subtest.MockManager
	daemon *sandboxd.Server
}

func (m sandboxManager) ProvisionActor(ctx context.Context, spec substrate.ActorSpec) (*substrate.ActorHandle, error) {
	previous := spec.OnCreated
	spec.OnCreated = func(ctx context.Context, actor *substrate.ActorHandle) error {
		m.RegisterSandboxServer(actor.Atespace, actor.Name, m.daemon)
		if previous != nil {
			return previous(ctx, actor)
		}
		return nil
	}
	return m.MockManager.ProvisionActor(ctx, spec)
}

func writeModelEvent(w http.ResponseWriter, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	fmt.Fprintf(w, "data: %s\n\n", raw)
}

func WriteModelReply(w http.ResponseWriter, reply string) {
	w.Header().Set("Content-Type", "text/event-stream")
	writeModelEvent(w, map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": reply}, "finish_reason": "stop"}},
		"usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// WriteModelToolCall emits a single OpenAI tool call in a streamed response.
func WriteModelToolCall(w http.ResponseWriter, id, name string, args json.RawMessage) {
	w.Header().Set("Content-Type", "text/event-stream")
	writeModelEvent(w, map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"tool_calls": []any{map[string]any{
			"index": 0, "id": id, "type": "function",
			"function": map[string]string{"name": name, "arguments": string(args)},
		}}}, "finish_reason": "tool_calls",
	}}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}
