package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

const testMasterKeyHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func seedMCPUsers(t *testing.T, pool *pgxpool.Pool) (orgID string, alice, bob *auth.User) {
	t.Helper()
	ctx := context.Background()
	orgID = crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, $2)", orgID, "Example Org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	mk := func(email, name string) *auth.User {
		id := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			"INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, $3, '', $4, 'member')",
			id, orgID, email, name,
		); err != nil {
			t.Fatalf("insert user: %v", err)
		}
		n := name
		return &auth.User{ID: id, OrgID: orgID, Email: email, DisplayName: &n, Role: "member"}
	}
	return orgID, mk("alice@example.com", "Alice"), mk("bob@example.com", "Bob")
}

// startMockUpstreamMCP spins up a mock Streamable HTTP MCP server exposing colliding
// tool names and requiring a specific Authorization header.
func startMockUpstreamMCP(t *testing.T, serverTag, requiredAuth string, useSSE bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiredAuth != "" && r.Header.Get("Authorization") != requiredAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized"))
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		writeReply := func(result any) {
			env := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
			b, _ := json.Marshal(env)
			if useSSE {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", string(b))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		}

		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-"+serverTag)
			writeReply(map[string]any{
				"protocolVersion": mcp.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": serverTag, "version": "1.0.0"},
			})
		case "tools/list":
			writeReply(map[string]any{
				"tools": []map[string]any{
					{
						"name":        "search",
						"description": "Search items in " + serverTag,
						"inputSchema": map[string]any{
							"type":       "object",
							"properties": map[string]any{"q": map[string]any{"type": "string"}},
						},
					},
					{
						"name":        "ping_" + serverTag,
						"description": "Ping " + serverTag,
						"inputSchema": map[string]any{"type": "object"},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			writeReply(map[string]any{
				"content": []map[string]string{{
					"type": "text",
					"text": fmt.Sprintf("upstream=%s tool=%s q=%v", serverTag, p.Name, p.Arguments["q"]),
				}},
				"isError": false,
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSSRFGuard(t *testing.T) {
	ctx := context.Background()
	strictPolicy := mcp.URLPolicy{
		AllowedHosts: []string{"host.docker.internal"},
		AllowPrivate: false,
		LookupHost: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "rebind.evil.org":
				return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
			case "public.mcp.org":
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			default:
				return nil, fmt.Errorf("nxdomain")
			}
		},
	}

	blocked := []string{
		"http://127.0.0.1:8080/mcp",
		"http://[::1]:8080/mcp",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/mcp",
		"http://172.16.0.10/mcp",
		"http://192.168.1.50/mcp",
		"http://100.64.0.5/mcp",
		"https://rebind.evil.org/mcp",
		"ftp://public.mcp.org/mcp",
	}
	for _, raw := range blocked {
		if _, err := mcp.ValidateURL(ctx, raw, strictPolicy); err == nil {
			t.Errorf("expected SSRF guard to block %q, but it was allowed", raw)
		}
	}

	allowed := []string{
		"https://public.mcp.org/mcp",
		"http://host.docker.internal:9001/mcp",
		"https://api.example/mcp",
	}
	for _, raw := range allowed {
		if _, err := mcp.ValidateURL(ctx, raw, strictPolicy); err != nil {
			t.Errorf("expected SSRF guard to allow %q, got error: %v", raw, err)
		}
	}

	privateOK := mcp.URLPolicy{AllowPrivate: true}
	if _, err := mcp.ValidateURL(ctx, "http://127.0.0.1:8080/mcp", privateOK); err != nil {
		t.Errorf("expected AllowPrivate=true to permit loopback, got %v", err)
	}
}

func TestPersonalMCPAggregationCollisionIsolationAndRevocation(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	_, alice, bob := seedMCPUsers(t, pool)
	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)

	// Two upstreams for Alice with colliding tool name "search" (one JSON, one SSE!),
	// plus one upstream for Bob.
	githubSrv := startMockUpstreamMCP(t, "github", "Bearer alice-gh-secret", false)
	linearSrv := startMockUpstreamMCP(t, "linear", "Bearer alice-lin-secret", true)
	jiraSrv := startMockUpstreamMCP(t, "jira", "Bearer bob-jira-secret", false)

	policy := mcp.URLPolicy{AllowPrivate: true}
	client := mcp.NewClient(policy)
	store := mcp.NewStore(pool, masterKey)

	usersByToken := map[string]*auth.User{"alice": alice, "bob": bob}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := usersByToken[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			if u == nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	actorResolver := mcp.ActorResolverFunc(func(r *http.Request) (*mcp.ActorIdentity, error) {
		u := usersByToken[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if u == nil {
			return nil, fmt.Errorf("unauthorized")
		}
		return &mcp.ActorIdentity{OrgID: u.OrgID, UserID: u.ID, Role: u.Role}, nil
	})

	agg := mcp.NewAggregator(store, client, policy, actorResolver)
	mux := http.NewServeMux()
	apiSrv := httptest.NewServer(mux)
	t.Cleanup(apiSrv.Close)

	handler := mcp.NewHandler(store, client, policy, apiSrv.URL).WithAggregator(agg)
	handler.RegisterRoutes(mux, requireUser)

	doJSON := func(method, path, tok string, body any) (int, []byte) {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, apiSrv.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Alice creates github and linear; Bob creates jira.
	st, raw := doJSON(http.MethodPost, "/api/v1/mcp/servers", "alice", map[string]any{
		"name":    "github",
		"url":     githubSrv.URL,
		"headers": map[string]string{"Authorization": "Bearer alice-gh-secret"},
	})
	if st != http.StatusOK {
		t.Fatalf("create github: %d %s", st, string(raw))
	}
	var createdGH struct {
		Server mcp.ServerView `json:"server"`
	}
	_ = json.Unmarshal(raw, &createdGH)
	if len(createdGH.Server.Headers) != 1 || strings.Contains(createdGH.Server.Headers[0].Masked, "alice-gh-secret") {
		t.Fatalf("expected masked header preview without plaintext secret, got %+v", createdGH.Server.Headers)
	}
	// Verify DB headers_enc does not contain plaintext secret.
	var encBytes []byte
	if err := pool.QueryRow(ctx, "SELECT headers_enc FROM user_mcp_servers WHERE id = $1", createdGH.Server.ID).Scan(&encBytes); err != nil {
		t.Fatalf("query headers_enc: %v", err)
	}
	if strings.Contains(string(encBytes), "alice-gh-secret") {
		t.Fatal("headers_enc stored plaintext secret!")
	}

	st, raw = doJSON(http.MethodPost, "/api/v1/mcp/servers", "alice", map[string]any{
		"name":    "linear",
		"url":     linearSrv.URL,
		"headers": map[string]string{"Authorization": "Bearer alice-lin-secret"},
	})
	if st != http.StatusOK {
		t.Fatalf("create linear: %d %s", st, string(raw))
	}
	var createdLin struct {
		Server mcp.ServerView `json:"server"`
	}
	_ = json.Unmarshal(raw, &createdLin)

	st, raw = doJSON(http.MethodPost, "/api/v1/mcp/servers", "bob", map[string]any{
		"name":    "jira",
		"url":     jiraSrv.URL,
		"headers": map[string]string{"Authorization": "Bearer bob-jira-secret"},
	})
	if st != http.StatusOK {
		t.Fatalf("create jira: %d %s", st, string(raw))
	}

	// Verify GET /api/v1/mcp/servers/{id}/tools works for Work Settings UI.
	st, raw = doJSON(http.MethodGet, "/api/v1/mcp/servers/"+createdGH.Server.ID+"/tools", "alice", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"github__search"`) {
		t.Fatalf("GET tools for github: %d %s", st, string(raw))
	}

	// 2. Aggregated endpoint as Alice: disambiguates colliding "search" tools and isolates Bob's jira!
	aggURL := apiSrv.URL + "/api/v1/internal/personal-mcp"
	_, aliceTools, err := client.ListTools(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"})
	if err != nil {
		t.Fatalf("aggregator tools/list as alice: %v", err)
	}
	names := make(map[string]bool)
	for _, tool := range aliceTools {
		names[tool.Name] = true
	}
	if !names["github__search"] || !names["linear__search"] {
		t.Fatalf("expected colliding tools disambiguated as github__search and linear__search, got %v", names)
	}
	if names["jira__search"] {
		t.Fatalf("cross-member leak: alice saw bob's jira__search: %v", names)
	}

	// Invoke both colliding search tools as Alice and verify each routes to its exact upstream!
	ghRes, err := client.CallTool(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"}, "github__search", map[string]any{"q": "pr-1"})
	if err != nil || ghRes.IsError || !strings.Contains(ghRes.Content, "upstream=github tool=search q=pr-1") {
		t.Fatalf("unexpected github__search result: res=%+v err=%v", ghRes, err)
	}
	linRes, err := client.CallTool(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"}, "linear__search", map[string]any{"q": "eng-2"})
	if err != nil || linRes.IsError || !strings.Contains(linRes.Content, "upstream=linear tool=search q=eng-2") {
		t.Fatalf("unexpected linear__search result: res=%+v err=%v", linRes, err)
	}

	// 3. Strict cross-member isolation on tools/call: Alice cannot call Bob's jira__search, and Bob cannot call github__search.
	if _, err := client.CallTool(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"}, "jira__search", map[string]any{"q": "secret"}); err == nil {
		t.Fatal("expected alice calling bob's jira__search to fail closed")
	}
	_, bobTools, err := client.ListTools(ctx, aggURL, map[string]string{"Authorization": "Bearer bob"})
	if err != nil {
		t.Fatalf("aggregator tools/list as bob: %v", err)
	}
	for _, tool := range bobTools {
		if strings.HasPrefix(tool.Name, "github__") || strings.HasPrefix(tool.Name, "linear__") {
			t.Fatalf("cross-member leak: bob saw alice's tool %q", tool.Name)
		}
	}
	if _, err := client.CallTool(ctx, aggURL, map[string]string{"Authorization": "Bearer bob"}, "github__search", map[string]any{"q": "x"}); err == nil {
		t.Fatal("expected bob calling alice's github__search to fail closed")
	}

	// 4. Disabling linear immediately removes its tools and fails closed on call.
	if st, raw := doJSON(http.MethodPatch, "/api/v1/mcp/servers/"+createdLin.Server.ID, "alice", map[string]any{"enabled": false}); st != http.StatusOK {
		t.Fatalf("disable linear: %d %s", st, string(raw))
	}
	_, aliceToolsAfterDisable, err := client.ListTools(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"})
	if err != nil {
		t.Fatalf("tools/list after disable: %v", err)
	}
	for _, tool := range aliceToolsAfterDisable {
		if strings.HasPrefix(tool.Name, "linear__") {
			t.Fatalf("disabled server tool still exposed: %q", tool.Name)
		}
	}
	if _, err := client.CallTool(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"}, "linear__search", map[string]any{}); err == nil {
		t.Fatal("expected disabled linear__search call to fail closed")
	}

	// 5. Deleting (revoking) github immediately removes it and fails closed.
	if st, raw := doJSON(http.MethodDelete, "/api/v1/mcp/servers/"+createdGH.Server.ID, "alice", nil); st != http.StatusOK {
		t.Fatalf("delete github: %d %s", st, string(raw))
	}
	if _, err := client.CallTool(ctx, aggURL, map[string]string{"Authorization": "Bearer alice"}, "github__search", map[string]any{}); err == nil {
		t.Fatal("expected revoked github__search call to fail closed")
	}
}

func TestPersonalMCPOAuthFlowAndTokenRefresh(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	_, alice, _ := seedMCPUsers(t, pool)
	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)

	var mu sync.Mutex
	currentToken := "tok-v1"
	refreshCount := 0

	var oauthMCP *httptest.Server
	oauthMCP = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              oauthMCP.URL + "/mcp",
				"authorization_servers": []string{oauthMCP.URL},
				"scopes_supported":      []string{"tools:read"},
			})
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                            oauthMCP.URL,
				"authorization_endpoint":            oauthMCP.URL + "/authorize",
				"token_endpoint":                    oauthMCP.URL + "/token",
				"registration_endpoint":             oauthMCP.URL + "/register",
				"code_challenge_methods_supported":  []string{"S256"},
			})
		case "/register":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":                  "dyn-client-123",
				"token_endpoint_auth_method": "none",
			})
		case "/token":
			_ = r.ParseForm()
			gt := r.FormValue("grant_type")
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			defer mu.Unlock()
			if gt == "authorization_code" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-v1",
					"refresh_token": "ref-v1",
					"token_type":    "Bearer",
					"expires_in":    1, // triggers refresh on next use
				})
				return
			}
			if gt == "refresh_token" && r.FormValue("refresh_token") == "ref-v1" {
				refreshCount++
				currentToken = "tok-v2"
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok-v2",
					"refresh_token": "ref-v2",
					"token_type":    "Bearer",
					"expires_in":    3600,
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/mcp":
			mu.Lock()
			want := "Bearer " + currentToken
			mu.Unlock()
			if r.Header.Get("Authorization") != want {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, oauthMCP.URL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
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
					"result": map[string]any{"serverInfo": map[string]string{"name": "oauth-srv"}},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{"name": "whoami", "description": "Who am I"}},
					},
				})
			case "tools/call":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"content": []map[string]string{{"type": "text", "text": "authed-ok"}},
						"isError": false,
					},
				})
			}
		}
	}))
	t.Cleanup(oauthMCP.Close)

	policy := mcp.URLPolicy{AllowPrivate: true}
	client := mcp.NewClient(policy)
	store := mcp.NewStore(pool, masterKey)

	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	}
	agg := mcp.NewAggregator(store, client, policy, mcp.ActorResolverFunc(func(_ *http.Request) (*mcp.ActorIdentity, error) {
		return &mcp.ActorIdentity{OrgID: alice.OrgID, UserID: alice.ID, Role: alice.Role}, nil
	}))
	mux := http.NewServeMux()
	apiSrv := httptest.NewServer(mux)
	t.Cleanup(apiSrv.Close)

	handler := mcp.NewHandler(store, client, policy, apiSrv.URL).WithAggregator(agg)
	handler.RegisterRoutes(mux, requireUser)

	// 1. POST /api/v1/mcp/oauth/start
	startBody, _ := json.Marshal(map[string]string{"url": oauthMCP.URL + "/mcp"})
	resp, err := http.Post(apiSrv.URL+"/api/v1/mcp/oauth/start", "application/json", bytes.NewReader(startBody))
	if err != nil {
		t.Fatalf("oauth/start: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauth/start status %d: %s", resp.StatusCode, string(raw))
	}
	var startRes struct {
		AuthorizationURL string `json:"authorizationUrl"`
	}
	_ = json.Unmarshal(raw, &startRes)
	parsedAuth, err := url.Parse(startRes.AuthorizationURL)
	if err != nil || parsedAuth.Query().Get("state") == "" {
		t.Fatalf("unexpected authorizationUrl: %q", startRes.AuthorizationURL)
	}
	state := parsedAuth.Query().Get("state")

	// 2. GET /api/v1/mcp/oauth/callback?state=...&code=auth-code-1
	cbResp, err := http.Get(apiSrv.URL + "/api/v1/mcp/oauth/callback?state=" + url.QueryEscape(state) + "&code=auth-code-1")
	if err != nil {
		t.Fatalf("oauth/callback: %v", err)
	}
	cbRaw, _ := io.ReadAll(cbResp.Body)
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("oauth/callback status %d: %s", cbResp.StatusCode, string(cbRaw))
	}
	lines := strings.Split(strings.TrimSpace(string(cbRaw)), "\n")
	completion := strings.TrimSpace(lines[len(lines)-1])

	// 3. POST /api/v1/mcp/oauth/complete
	compBody, _ := json.Marshal(map[string]string{"completion": completion})
	compResp, err := http.Post(apiSrv.URL+"/api/v1/mcp/oauth/complete", "application/json", bytes.NewReader(compBody))
	if err != nil {
		t.Fatalf("oauth/complete: %v", err)
	}
	compRaw, _ := io.ReadAll(compResp.Body)
	compResp.Body.Close()
	if compResp.StatusCode != http.StatusOK || !strings.Contains(string(compRaw), `"oauth":true`) {
		t.Fatalf("oauth/complete status %d: %s", compResp.StatusCode, string(compRaw))
	}

	// 4. Call tool via aggregator -> token expires_in=1 triggers automatic OAuth refresh!
	callRes, err := client.CallTool(ctx, apiSrv.URL+"/api/v1/internal/personal-mcp", nil, "oauth-srv__whoami", map[string]any{})
	if err != nil || callRes.IsError || callRes.Content != "authed-ok" {
		t.Fatalf("expected OAuth tool call with auto-refresh to succeed, got res=%+v err=%v", callRes, err)
	}
	mu.Lock()
	if refreshCount < 1 {
		t.Fatalf("expected OAuth refresh_token grant to be invoked, got refreshCount=%d", refreshCount)
	}
	mu.Unlock()
}

func startCustomUpstreamMCP(t *testing.T, serverTag string, toolNames []string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeReply := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  result,
			})
		}
		switch req.Method {
		case "initialize":
			writeReply(map[string]any{
				"protocolVersion": mcp.ProtocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": serverTag, "version": "1.0.0"},
			})
		case "tools/list":
			tools := make([]map[string]any, 0, len(toolNames))
			for _, name := range toolNames {
				tools = append(tools, map[string]any{
					"name":        name,
					"description": fmt.Sprintf("%s on %s", name, serverTag),
					"inputSchema": map[string]any{
						"type":       "object",
						"properties": map[string]any{"q": map[string]any{"type": "string"}},
					},
				})
			}
			writeReply(map[string]any{"tools": tools})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			writeReply(map[string]any{
				"content": []map[string]string{{
					"type": "text",
					"text": fmt.Sprintf("upstream=%s tool=%s q=%v", serverTag, p.Name, p.Arguments["q"]),
				}},
				"isError": false,
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPersonalMCPDoubleUnderscoreSlugsAndCollisions(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	_, alice, _ := seedMCPUsers(t, pool)
	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)

	policy := mcp.URLPolicy{AllowPrivate: true}
	client := mcp.NewClient(policy)
	store := mcp.NewStore(pool, masterKey)

	actorResolver := mcp.ActorResolverFunc(func(_ *http.Request) (*mcp.ActorIdentity, error) {
		return &mcp.ActorIdentity{OrgID: alice.OrgID, UserID: alice.ID, Role: alice.Role}, nil
	})
	newAggEndpoint := func() string {
		agg := mcp.NewAggregator(store, client, policy, actorResolver)
		mux := http.NewServeMux()
		agg.RegisterRoutes(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return srv.URL + "/api/v1/internal/personal-mcp"
	}

	// Case 1: Single connection with "__" in slug ("team__github", tool "search").
	teamGithubSrv := startCustomUpstreamMCP(t, "team-github-upstream", []string{"search"})
	teamGithubRow, err := store.Create(ctx, alice.OrgID, alice.ID, "team__github", teamGithubSrv.URL, nil, true, nil)
	if err != nil {
		t.Fatalf("create team__github: %v", err)
	}

	warmURL := newAggEndpoint()
	_, tools, err := client.ListTools(ctx, warmURL, nil)
	if err != nil {
		t.Fatalf("case 1 warm tools/list: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "team__github__search" {
		t.Fatalf("case 1 expected advertised tool [team__github__search], got %+v", tools)
	}
	res, err := client.CallTool(ctx, warmURL, nil, "team__github__search", map[string]any{"q": "warm-1"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=warm-1" {
		t.Fatalf("case 1 warm tools/call mismatch: res=%+v err=%v", res, err)
	}

	// Cold aggregator (fresh instance without prior tools/list).
	coldURL1 := newAggEndpoint()
	res, err = client.CallTool(ctx, coldURL1, nil, "team__github__search", map[string]any{"q": "cold-1"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=cold-1" {
		t.Fatalf("case 1 cold tools/call mismatch: res=%+v err=%v", res, err)
	}

	// Route resolution & allowlist policy for connection slugs containing "__".
	scopedActor := &mcp.ActorIdentity{
		OrgID:         alice.OrgID,
		UserID:        alice.ID,
		Role:          alice.Role,
		ToolAllowlist: []string{"team__github:*"},
	}
	scopedAgg := mcp.NewAggregator(store, client, policy, mcp.ActorResolverFunc(func(_ *http.Request) (*mcp.ActorIdentity, error) {
		return scopedActor, nil
	}))
	srvSlug, rawTool, ok, err := scopedAgg.ResolveMemberToolRoute(ctx, scopedActor, "team__github__search")
	if err != nil || !ok || srvSlug != "team__github" || rawTool != "search" {
		t.Fatalf("ResolveMemberToolRoute mismatch: srv=%q raw=%q ok=%v err=%v", srvSlug, rawTool, ok, err)
	}
	scopedMux := http.NewServeMux()
	scopedAgg.RegisterRoutes(scopedMux)
	scopedSrv := httptest.NewServer(scopedMux)
	t.Cleanup(scopedSrv.Close)
	res, err = client.CallTool(ctx, scopedSrv.URL+"/api/v1/internal/personal-mcp", nil, "team__github__search", map[string]any{"q": "scoped-1"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=scoped-1" {
		t.Fatalf("scoped tools/call for double-underscore slug mismatch: res=%+v err=%v", res, err)
	}

	// Case 2: Both "team" (tool "ping") AND "team__github" (tool "search") enabled.
	teamPingSrv := startCustomUpstreamMCP(t, "team-ping-upstream", []string{"ping"})
	teamRow, err := store.Create(ctx, alice.OrgID, alice.ID, "team", teamPingSrv.URL, nil, true, nil)
	if err != nil {
		t.Fatalf("create team: %v", err)
	}

	warmURL2 := newAggEndpoint()
	_, tools, err = client.ListTools(ctx, warmURL2, nil)
	if err != nil {
		t.Fatalf("case 2 warm tools/list: %v", err)
	}
	gotNames := make(map[string]bool, len(tools))
	for _, tool := range tools {
		gotNames[tool.Name] = true
	}
	if !gotNames["team__ping"] || !gotNames["team__github__search"] || len(gotNames) != 2 {
		t.Fatalf("case 2 expected team__ping and team__github__search, got %v", gotNames)
	}
	res, err = client.CallTool(ctx, warmURL2, nil, "team__github__search", map[string]any{"q": "warm-2"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=warm-2" {
		t.Fatalf("case 2 warm team__github__search routed wrong: res=%+v err=%v", res, err)
	}
	res, err = client.CallTool(ctx, warmURL2, nil, "team__ping", map[string]any{"q": "warm-ping"})
	if err != nil || res.IsError || res.Content != "upstream=team-ping-upstream tool=ping q=warm-ping" {
		t.Fatalf("case 2 warm team__ping routed wrong: res=%+v err=%v", res, err)
	}

	// Cold aggregator with both "team" and "team__github" enabled: must route to team__github, NOT team!
	coldURL2 := newAggEndpoint()
	res, err = client.CallTool(ctx, coldURL2, nil, "team__github__search", map[string]any{"q": "cold-2"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=cold-2" {
		t.Fatalf("case 2 cold team__github__search routed wrong: res=%+v err=%v", res, err)
	}
	coldURL2b := newAggEndpoint()
	res, err = client.CallTool(ctx, coldURL2b, nil, "team__ping", map[string]any{"q": "cold-ping"})
	if err != nil || res.IsError || res.Content != "upstream=team-ping-upstream tool=ping q=cold-ping" {
		t.Fatalf("case 2 cold team__ping routed wrong: res=%+v err=%v", res, err)
	}

	// Case 4a: Disabling team__github after tools/list on warmURL2 must fail closed
	// immediately and MUST NOT fall through to "team".
	disabled := false
	if _, err := store.Update(ctx, alice.OrgID, alice.ID, teamGithubRow.ID, mcp.UpdatePatch{Enabled: &disabled}); err != nil {
		t.Fatalf("disable team__github: %v", err)
	}
	if _, err := client.CallTool(ctx, warmURL2, nil, "team__github__search", map[string]any{"q": "after-disable"}); err == nil {
		t.Fatal("expected team__github__search to fail closed after disabling team__github")
	}

	// Re-enable team__github and verify deletion also fails closed after tools/list.
	enabled := true
	if _, err := store.Update(ctx, alice.OrgID, alice.ID, teamGithubRow.ID, mcp.UpdatePatch{Enabled: &enabled}); err != nil {
		t.Fatalf("re-enable team__github: %v", err)
	}
	if _, _, err := client.ListTools(ctx, warmURL2, nil); err != nil {
		t.Fatalf("re-list tools: %v", err)
	}
	if gone, err := store.Delete(ctx, alice.OrgID, alice.ID, teamGithubRow.ID); err != nil || !gone {
		t.Fatalf("delete team__github: gone=%v err=%v", gone, err)
	}
	if _, err := client.CallTool(ctx, warmURL2, nil, "team__github__search", map[string]any{"q": "after-delete"}); err == nil {
		t.Fatal("expected team__github__search to fail closed after deleting team__github")
	}

	// Case 3: Colliding tool names — "team" (tool "github__search") AND "team__github" (tool "search").
	// Both produce the same naive concatenation "team__github__search".
	teamCollidingSrv := startCustomUpstreamMCP(t, "team-colliding-upstream", []string{"github__search"})
	if _, err := store.Update(ctx, alice.OrgID, alice.ID, teamRow.ID, mcp.UpdatePatch{URL: &teamCollidingSrv.URL}); err != nil {
		t.Fatalf("update team url: %v", err)
	}
	teamGithubRow2, err := store.Create(ctx, alice.OrgID, alice.ID, "team__github", teamGithubSrv.URL, nil, true, nil)
	if err != nil {
		t.Fatalf("re-create team__github: %v", err)
	}

	warmURL3 := newAggEndpoint()
	_, collidingTools, err := client.ListTools(ctx, warmURL3, nil)
	if err != nil {
		t.Fatalf("case 3 warm tools/list: %v", err)
	}
	if len(collidingTools) != 2 {
		t.Fatalf("case 3 expected 2 distinct tools, got %d: %+v", len(collidingTools), collidingTools)
	}
	if collidingTools[0].Name == collidingTools[1].Name {
		t.Fatalf("case 3 advertised duplicate tool name %q", collidingTools[0].Name)
	}

	var teamAdvName, teamGithubAdvName string
	for _, tool := range collidingTools {
		if strings.HasPrefix(tool.Name, "team__github__") {
			teamGithubAdvName = tool.Name
		} else if strings.HasPrefix(tool.Name, "team__") {
			teamAdvName = tool.Name
		}
	}
	if teamAdvName == "" || teamGithubAdvName == "" {
		t.Fatalf("case 3 expected disambiguated names for both team and team__github, got %+v", collidingTools)
	}

	// Warm dispatch for both colliding tools.
	res, err = client.CallTool(ctx, warmURL3, nil, teamAdvName, map[string]any{"q": "warm-team"})
	if err != nil || res.IsError || res.Content != "upstream=team-colliding-upstream tool=github__search q=warm-team" {
		t.Fatalf("case 3 warm call %q mismatch: res=%+v err=%v", teamAdvName, res, err)
	}
	res, err = client.CallTool(ctx, warmURL3, nil, teamGithubAdvName, map[string]any{"q": "warm-gh"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=warm-gh" {
		t.Fatalf("case 3 warm call %q mismatch: res=%+v err=%v", teamGithubAdvName, res, err)
	}
	// Ambiguous raw "team__github__search" must fail closed.
	if _, err := client.CallTool(ctx, warmURL3, nil, "team__github__search", map[string]any{"q": "ambig-warm"}); err == nil {
		t.Fatal("case 3 warm expected ambiguous team__github__search to fail closed")
	}

	// Cold dispatch for both colliding tools (fresh Aggregator instances without prior tools/list).
	coldURL3a := newAggEndpoint()
	res, err = client.CallTool(ctx, coldURL3a, nil, teamAdvName, map[string]any{"q": "cold-team"})
	if err != nil || res.IsError || res.Content != "upstream=team-colliding-upstream tool=github__search q=cold-team" {
		t.Fatalf("case 3 cold call %q mismatch: res=%+v err=%v", teamAdvName, res, err)
	}
	coldURL3b := newAggEndpoint()
	res, err = client.CallTool(ctx, coldURL3b, nil, teamGithubAdvName, map[string]any{"q": "cold-gh"})
	if err != nil || res.IsError || res.Content != "upstream=team-github-upstream tool=search q=cold-gh" {
		t.Fatalf("case 3 cold call %q mismatch: res=%+v err=%v", teamGithubAdvName, res, err)
	}
	coldURL3c := newAggEndpoint()
	if _, err := client.CallTool(ctx, coldURL3c, nil, "team__github__search", map[string]any{"q": "ambig-cold"}); err == nil {
		t.Fatal("case 3 cold expected ambiguous team__github__search to fail closed")
	}

	// Disabling team__github after warm colliding list also fails closed for its disambiguated name.
	if _, err := store.Update(ctx, alice.OrgID, alice.ID, teamGithubRow2.ID, mcp.UpdatePatch{Enabled: &disabled}); err != nil {
		t.Fatalf("disable team__github2: %v", err)
	}
	if _, err := client.CallTool(ctx, warmURL3, nil, teamGithubAdvName, map[string]any{"q": "disabled"}); err == nil {
		t.Fatalf("case 3 expected disabled %q to fail closed", teamGithubAdvName)
	}
}

func TestCallToolPreservesEmbeddedResourcesAndUnknownBlockFields(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{
							"type": "resource",
							"resource": map[string]any{
								"uri":      "file:///reports/q4.txt",
								"mimeType": "text/plain",
								"text":     "Revenue grew 42%",
							},
							"annotations": map[string]any{"priority": 0.9},
						},
						{
							"type": "resource",
							"resource": map[string]any{
								"uri":      "file:///reports/chart.bin",
								"mimeType": "application/octet-stream",
								"blob":     "AQIDBA==",
							},
						},
						{
							"type":     "resource_link",
							"uri":      "https://docs.example.com/spec",
							"name":     "Spec Doc",
							"mimeType": "text/markdown",
						},
					},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(srv.Close)

	client := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	res, err := client.CallTool(ctx, srv.URL, nil, "fetch_report", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Blocks) != 3 {
		t.Fatalf("expected 3 content blocks, got %d", len(res.Blocks))
	}
	if res.Blocks[0].Resource == nil || res.Blocks[0].Resource.URI != "file:///reports/q4.txt" || res.Blocks[0].Resource.Text != "Revenue grew 42%" {
		t.Fatalf("expected text embedded resource preserved, got %+v", res.Blocks[0])
	}
	if res.Blocks[1].Resource == nil || res.Blocks[1].Resource.Blob != "AQIDBA==" {
		t.Fatalf("expected blob embedded resource preserved, got %+v", res.Blocks[1])
	}
	// Verify lossless re-marshaling preserves resource + annotations + resource_link verbatim.
	reencoded, err := json.Marshal(res.Blocks)
	if err != nil {
		t.Fatalf("marshal blocks: %v", err)
	}
	for _, want := range []string{
		`"uri":"file:///reports/q4.txt"`,
		`"text":"Revenue grew 42%"`,
		`"priority":0.9`,
		`"blob":"AQIDBA=="`,
		`"type":"resource_link"`,
		`"name":"Spec Doc"`,
	} {
		if !strings.Contains(string(reencoded), want) {
			t.Fatalf("expected marshaled blocks to preserve %s, got %s", want, string(reencoded))
		}
	}
	// Verify flattened text Content is non-empty and informative for all block types.
	for _, want := range []string{
		"file:///reports/q4.txt",
		"Revenue grew 42%",
		"file:///reports/chart.bin",
		"binary payload",
		"Spec Doc",
	} {
		if !strings.Contains(res.Content, want) {
			t.Fatalf("expected flattened res.Content to contain %q, got %q", want, res.Content)
		}
	}
}

func TestToolPolicyHonorsSlashQualifiedPatterns(t *testing.T) {
	// 1. Slash-qualified allowlist permits matching internal tool and rejects others.
	allowExact := []string{"guild-tools/thread_history"}
	if !mcp.ToolPermitted(allowExact, nil, "guild-tools", "thread_history") {
		t.Fatal("expected guild-tools/thread_history allowlist to permit (guild-tools, thread_history)")
	}
	if mcp.ToolPermitted(allowExact, nil, "guild-tools", "thread_search") {
		t.Fatal("guild-tools/thread_history allowlist must NOT permit (guild-tools, thread_search)")
	}
	if mcp.ToolPermitted(allowExact, nil, "guild-machine", "thread_history") {
		t.Fatal("guild-tools/thread_history allowlist must NOT cross-match guild-machine")
	}

	// 2. Slash wildcard allowlist permits all tools on that server only.
	allowWild := []string{"guild-tools/*"}
	if !mcp.ToolPermitted(allowWild, nil, "guild-tools", "thread_history") ||
		!mcp.ToolPermitted(allowWild, nil, "guild-tools", "app_call_function") {
		t.Fatal("expected guild-tools/* allowlist to permit guild-tools tools")
	}
	if mcp.ToolPermitted(allowWild, nil, "guild-machine", "exec_command") {
		t.Fatal("guild-tools/* allowlist must NOT permit guild-machine tools")
	}

	// 3. Slash-qualified and slash-wildcard denylist block matching tools even with wildcard allowlist.
	if mcp.ToolPermitted([]string{"*"}, []string{"guild-tools/thread_history"}, "guild-tools", "thread_history") {
		t.Fatal("expected guild-tools/thread_history denylist to block (guild-tools, thread_history)")
	}
	if !mcp.ToolPermitted([]string{"*"}, []string{"guild-tools/thread_history"}, "guild-tools", "thread_search") {
		t.Fatal("guild-tools/thread_history denylist must NOT block (guild-tools, thread_search)")
	}
	if !mcp.ToolPermitted([]string{"*"}, []string{"guild-tools/thread_history"}, "guild-machine", "thread_history") {
		t.Fatal("guild-tools/thread_history denylist must NOT cross-match guild-machine")
	}
	if mcp.ToolPermitted([]string{"*"}, []string{"guild-machine/*"}, "guild-machine", "exec_command") {
		t.Fatal("expected guild-machine/* denylist to block guild-machine tools")
	}
	if !mcp.ToolPermitted([]string{"*"}, []string{"guild-machine/*"}, "guild-tools", "thread_history") {
		t.Fatal("guild-machine/* denylist must NOT block guild-tools")
	}
}

func TestHTTPStatusErrorTruncatesLongBody(t *testing.T) {
	longBody := strings.Repeat("x", 400)
	err := (&mcp.HTTPStatusError{StatusCode: http.StatusUnauthorized, Body: "  " + longBody + "\n"}).Error()
	if !strings.HasPrefix(err, "MCP endpoint returned HTTP 401: ") {
		t.Fatalf("unexpected prefix: %q", err)
	}
	if !strings.HasSuffix(err, "…") {
		t.Fatalf("expected ellipsis truncation, got %q", err)
	}
	if len(err) > 300 {
		t.Fatalf("expected truncated error string, got len=%d", len(err))
	}
}
