package gateway_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

func TestSignedWorkerCallerBindsUsageAndProtectsIdentity(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatal(err)
	}
	keyHex, err := crypto.RandomToken()
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.MasterKeyBytes(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	store := gateway.NewStore(pool, key)
	org := seedGatewayTestOrg(t, store)
	chat, otherChat := crypto.UUIDv7(), crypto.UUIDv7()
	run, laterRun, otherRun := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO chats (id, org_id, user_id, title)
		VALUES ($1, $3, $4, 'Signed run'), ($2, $3, $4, 'Other chat')
	`, chat, otherChat, org.orgID, org.aliceID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_runs (id, org_id, user_id, chat_id, trigger, status)
		VALUES ($1, $4, $5, $6, 'message', 'succeeded'),
		       ($2, $4, $5, $6, 'message', 'running'),
		       ($3, $4, $5, $7, 'message', 'running')
	`, run, laterRun, otherRun, org.orgID, org.aliceID, chat, otherChat); err != nil {
		t.Fatal(err)
	}

	const traceparent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Traceparent") != traceparent || r.Header.Get("X-Guild-Gateway-Key") != "" {
			t.Error("unexpected upstream tracing or credential headers")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat/completions":
			fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":3}}`)
		case "/responses":
			fmt.Fprint(w, `{"object":"response","status":"completed","usage":{"input_tokens":11,"output_tokens":3}}`)
		case "/messages":
			fmt.Fprint(w, `{"type":"message","stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":3}}`)
		default:
			t.Errorf("unexpected upstream endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	for _, provider := range []string{"openai", "anthropic"} {
		if _, err := store.UpsertProvider(ctx, org.orgID, provider, provider, upstream.URL, "test-upstream-key"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
			OrgID: org.orgID, Model: provider + "-test", Provider: provider, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const internalKey = "test-internal-signing-key"
	server := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey: internalKey, URLPolicy: mcp.URLPolicy{AllowPrivate: true},
	})
	caller := gateway.CallerIdentity{
		OrgID: org.orgID, UserID: org.aliceID, Email: "alice@example.com",
		Role: "member", Teams: []string{"engineering"}, Roles: []string{"mcp:docs"},
		IsBot: true, ChatID: chat,
	}
	send := func(path, body, runID string, change func(http.Header)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		gateway.StampCallerHeaders(req.Header, internalKey, caller, runID)
		req.Header.Set("Traceparent", traceparent)
		if change != nil {
			change(req.Header)
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		return w
	}
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"openai-test"}`},
		{"/v1/responses", `{"model":"openai-test"}`},
		{"/v1/messages", `{"model":"anthropic-test"}`},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := send(tc.path, tc.body, run, nil)
			if w.Code != http.StatusOK || (tc.path == "/mcp" && !strings.Contains(w.Body.String(), "serverInfo")) {
				t.Fatalf("signed request: %d %s", w.Code, w.Body)
			}
			for _, header := range []string{"X-Guild-Gateway-Sig", "X-Guild-Is-Bot", "X-Guild-Run-Id", "X-Guild-Chat-Id", "X-Guild-User-Role"} {
				w = send(tc.path, tc.body, run, func(h http.Header) { h.Del(header) })
				if w.Code != http.StatusUnauthorized {
					t.Errorf("request with missing %s: %d %s", header, w.Code, w.Body)
				}
			}
		})
	}

	// A correctly signed request still cannot bind another chat's run.
	w := send("/v1/responses", `{"model":"openai-test"}`, otherRun, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cross-chat usage check: %d %s", w.Code, w.Body)
	}
	var exact, wrong, unbound int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE chat_id = $2::uuid AND run_id = $3::uuid AND input_tokens = 11),
		       COUNT(*) FILTER (WHERE run_id IN ($4::uuid, $5::uuid)),
		       COUNT(*) FILTER (WHERE chat_id = $2::uuid AND run_id IS NULL)
		FROM usage_events WHERE org_id = $1::uuid AND source = 'gateway'
	`, org.orgID, chat, run, laterRun, otherRun).Scan(&exact, &wrong, &unbound); err != nil {
		t.Fatal(err)
	}
	if exact != 3 || wrong != 0 || unbound != 1 {
		t.Fatalf("usage attribution: bound=%d wrong=%d unbound=%d", exact, wrong, unbound)
	}

	mcpUpstream, calls := startMockUpstreamMCP(t, "", "")
	for _, slug := range []string{"docs", "private-docs"} {
		if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
			OrgID: org.orgID, Name: slug, Kind: "custom", Mode: "shared",
			URL: mcpUpstream.URL, Enabled: true, AudienceMode: "org", AudienceCeiling: "read",
			ToolCuration: map[string]gateway.ToolCuration{"list_items": {Class: "read", AlwaysAsk: true}},
			SharedConnections: []gateway.UpsertSharedConnectionInput{{
				Name: "default", AudienceMode: "org", Ceiling: "read", AllowAutonomous: slug == "docs",
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, slug, "default", "ok", "", []gateway.DiscoveredTool{
			{Name: "list_items", Class: "read"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	list := send("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, run, nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"docs_list_items"`) ||
		strings.Contains(list.Body.String(), `"private-docs_list_items"`) {
		t.Fatalf("signed workload did not get autonomous tool scope: %d %s", list.Code, list.Body)
	}

	const call = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_items","arguments":{"query":"one"}}}`
	checkDenied := func(runID string) {
		t.Helper()
		result := send("/mcp/docs", call, runID, nil)
		if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), "approval_required") {
			t.Fatalf("expected receipt requirement: %d %s", result.Code, result.Body)
		}
	}
	checkDenied(run)
	approval := crypto.UUIDv7()
	_, argsHash, err := machines.ArgsHash(map[string]any{"query": "one"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO thread_events (id, chat_id, type, payload)
		VALUES ($1, $2, 'approval_request', '{}'::jsonb)
	`, approval, chat); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved)
		VALUES ($1, $2, $3, $4, 'docs__list_items', $5, true)
	`, approval, org.orgID, chat, run, argsHash); err != nil {
		t.Fatal(err)
	}
	checkDenied(laterRun)
	allowed := send("/mcp/docs", call, run, nil)
	if allowed.Code != http.StatusOK || !strings.Contains(allowed.Body.String(), `"isError":false`) {
		t.Fatalf("signed MCP dispatch did not consume its approval: %d %s", allowed.Code, allowed.Body)
	}
	checkDenied(run)
	if calls.Load() != 1 {
		t.Fatalf("expected one upstream dispatch, got %d", calls.Load())
	}

}
