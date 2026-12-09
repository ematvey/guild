package apps_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/access"
	"guild.dev/server/internal/apps"
	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/mcp"
	"guild.dev/server/internal/testutil"
)

type seededUsers struct {
	orgID   string
	alice   *auth.User
	bob     *auth.User
	carol   *auth.User
	teamID  string
}

func seedOrgAndUsers(t *testing.T, pool *pgxpool.Pool) seededUsers {
	t.Helper()
	ctx := context.Background()
	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, $2)", orgID, "Example Org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	makeUser := func(email, display, role string) *auth.User {
		uid := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			"INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, $3, '', $4, $5)",
			uid, orgID, email, display, role,
		); err != nil {
			t.Fatalf("insert user %s: %v", email, err)
		}
		d := display
		return &auth.User{ID: uid, OrgID: orgID, Email: email, DisplayName: &d, Role: role}
	}
	alice := makeUser("alice@example.com", "Alice", "member")
	bob := makeUser("bob@example.com", "Bob", "member")
	carol := makeUser("carol@example.com", "Carol", "member")

	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO teams (id, org_id, name) VALUES ($1, $2, $3)", teamID, orgID, "Engineering"); err != nil {
		t.Fatalf("insert team: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)", teamID, bob.ID); err != nil {
		t.Fatalf("insert team_member: %v", err)
	}
	return seededUsers{orgID: orgID, alice: alice, bob: bob, carol: carol, teamID: teamID}
}

// startMockGatewayMCP launches a mock MCP Gateway server that enforces per-viewer reach
// based on the X-Viewer-Email header. Alice can reach both crm_list_deals (read) and
// crm_update_deal (write); Bob can reach only crm_list_deals (read).
func startMockGatewayMCP(t *testing.T) (*httptest.Server, *int, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	writeCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		viewerEmail := r.Header.Get("X-Viewer-Email")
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
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "mock-gateway", "version": "1.0.0"},
				},
			})
		case "tools/list":
			tools := []map[string]any{
				{
					"name":        "crm_list_deals",
					"description": "List CRM deals",
					"inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"readOnlyHint": true, "guildClass": "read"},
				},
			}
			// Only Alice has reach to the write tool crm_update_deal; Bob does not.
			if viewerEmail == "alice@example.com" {
				tools = append(tools, map[string]any{
					"name":        "crm_update_deal",
					"description": "Update a CRM deal stage",
					"inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"guildClass": "write"},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"tools": tools},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Name == "crm_update_deal" {
				if viewerEmail != "alice@example.com" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]string{{"type": "text", "text": "forbidden"}},
							"isError": true,
						},
					})
					return
				}
				mu.Lock()
				writeCalls++
				mu.Unlock()
			}
			payload, _ := json.Marshal(map[string]any{
				"tool":   p.Name,
				"viewer": viewerEmail,
				"args":   p.Arguments,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]string{{"type": "text", "text": string(payload)}},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &writeCalls, &mu
}

func TestAppsLifecycleGrantsReachAndNotifications(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	u := seedOrgAndUsers(t, pool)

	// Listen for guild_apps PG NOTIFY events.
	hub := db.NewNotifyHub(ctx, connStr, nil)
	t.Cleanup(hub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := hub.WaitReady(waitCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	notifiedCh := make(chan string, 16)
	unsub := hub.Subscribe("guild_apps", func(_, payload string) {
		select {
		case notifiedCh <- payload:
		default:
		}
	})
	defer unsub()

	gwSrv, writeCalls, mu := startMockGatewayMCP(t)
	mcpClient := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	invoker := &apps.GatewayToolInvoker{
		EndpointURL: gwSrv.URL,
		Client:      mcpClient,
		HeaderProvider: func(_ context.Context, v apps.Viewer) (map[string]string, error) {
			return map[string]string{"X-Viewer-Email": v.Email}, nil
		},
	}

	store := apps.NewStore(pool)
	accessStore := access.NewStore(pool)
	svc := apps.NewService(store, accessStore, invoker, "test-apps-jwt-secret")
	handler := apps.NewHandler(svc)

	usersByToken := map[string]*auth.User{
		"alice": u.alice,
		"bob":   u.bob,
		"carol": u.carol,
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			usr := usersByToken[tok]
			if usr == nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), usr)))
		})
	}

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, requireUser)
	apiSrv := httptest.NewServer(mux)
	t.Cleanup(apiSrv.Close)

	aliceViewer := apps.Viewer{OrgID: u.orgID, UserID: u.alice.ID, Email: u.alice.Email, Role: u.alice.Role}

	// 1. Publish App v1 with both a read function and a write function.
	pubFns := []apps.AppFunction{
		{
			Name:        "list_deals",
			Description: "List deals by stage",
			Integration: "crm",
			Tool:        "crm_list_deals",
			Args:        map[string]any{"stage": map[string]any{"$param": "stage"}, "limit": 50},
			Params: map[string]apps.AppParam{
				"stage": {Type: "string", Enum: []any{"open", "won", "lost"}, Default: "open"},
			},
		},
		{
			Name:        "move_deal",
			Description: "Move deal to a new stage",
			Integration: "crm",
			Tool:        "crm_update_deal",
			Args:        map[string]any{"deal_id": map[string]any{"$param": "deal_id"}, "stage": map[string]any{"$param": "stage"}},
			Params: map[string]apps.AppParam{
				"deal_id": {Type: "string", Required: true},
				"stage":   {Type: "string", Enum: []any{"open", "won", "lost"}, Required: true},
			},
		},
	}
	appRow, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Pipeline Board",
		Description: "Live CRM pipeline",
		HTML:        "<!doctype html><html><head><title>Pipeline</title></head><body><h1>Pipeline</h1></body></html>",
		Functions:   pubFns,
	})
	if err != nil {
		t.Fatalf("publish app v1: %v", err)
	}
	if appRow.Version != 1 {
		t.Fatalf("expected version 1, got %d", appRow.Version)
	}

	// Verify guild_apps PG NOTIFY fired on publish.
	select {
	case payload := <-notifiedCh:
		if !strings.Contains(payload, u.orgID) {
			t.Fatalf("unexpected guild_apps notify payload: %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for guild_apps PG NOTIFY on publish")
	}

	doReq := func(method, path, tok string, body any) (int, []byte, http.Header) {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, apiSrv.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw, resp.Header
	}

	// 2. GET /api/v1/apps/{id} as Alice returns real viewer functions metadata (NOT empty!).
	status, raw, _ := doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID, "alice", nil)
	if status != http.StatusOK {
		t.Fatalf("GET app detail as alice: %d %s", status, string(raw))
	}
	var aliceDetail apps.AppDetail
	if err := json.Unmarshal(raw, &aliceDetail); err != nil {
		t.Fatalf("unmarshal alice detail: %v", err)
	}
	if len(aliceDetail.Functions) != 2 {
		t.Fatalf("expected 2 functions, got %d", len(aliceDetail.Functions))
	}
	if !aliceDetail.Functions[0].Available || aliceDetail.Functions[0].Confirm {
		t.Fatalf("expected list_deals available=true confirm=false, got %+v", aliceDetail.Functions[0])
	}
	if !aliceDetail.Functions[1].Available || !aliceDetail.Functions[1].Confirm || aliceDetail.Functions[1].Granted {
		t.Fatalf("expected move_deal available=true confirm=true granted=false, got %+v", aliceDetail.Functions[1])
	}

	// 3. Unauthorized viewer Carol gets 404 on detail, page_link, and function call.
	if st, _, _ := doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID, "carol", nil); st != http.StatusNotFound {
		t.Fatalf("expected 404 for carol GET detail, got %d", st)
	}
	if st, _, _ := doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/list_deals", "carol", map[string]any{}); st != http.StatusNotFound {
		t.Fatalf("expected 404 for carol function call, got %d", st)
	}

	// 4. Share App with Engineering team (Bob is a member via Keycloak-synced team_members).
	teamID := u.teamID
	if _, err := svc.Share(ctx, aliceViewer, appRow.ID, []access.Input{
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("share app with team: %v", err)
	}

	// Bob now sees the App in GET /api/v1/apps and GET /api/v1/apps/{id}.
	status, raw, _ = doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID, "bob", nil)
	if status != http.StatusOK {
		t.Fatalf("GET app detail as bob after team share: %d %s", status, string(raw))
	}
	var bobDetail apps.AppDetail
	if err := json.Unmarshal(raw, &bobDetail); err != nil {
		t.Fatalf("unmarshal bob detail: %v", err)
	}
	// Viewer's OWN reach: Bob can reach list_deals, but NOT Alice's crm_update_deal!
	if !bobDetail.Functions[0].Available {
		t.Fatalf("expected bob to reach list_deals, got %+v", bobDetail.Functions[0])
	}
	if bobDetail.Functions[1].Available {
		t.Fatalf("expected bob NOT to inherit alice's reach on move_deal, got %+v", bobDetail.Functions[1])
	}
	// Calling move_deal as Bob is denied (403) because Bob lacks reach.
	if st, _, _ := doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "bob", map[string]any{
		"params":    map[string]any{"deal_id": "d-1", "stage": "won"},
		"confirmed": true,
	}); st != http.StatusForbidden {
		t.Fatalf("expected 403 for bob lacking tool reach, got %d", st)
	}

	// 5. Signed HS256 page link + sandboxed iframe HTML page.
	status, raw, _ = doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID+"/page_link", "bob", nil)
	if status != http.StatusOK {
		t.Fatalf("GET page_link as bob: %d %s", status, string(raw))
	}
	var link apps.PageLink
	_ = json.Unmarshal(raw, &link)
	if link.Version != 1 || !strings.HasPrefix(link.Path, "/api/v1/apps/"+appRow.ID+"/page?v=1&sig=") {
		t.Fatalf("unexpected page_link: %+v", link)
	}
	status, raw, hdrs := doReq(http.MethodGet, link.Path, "", nil)
	if status != http.StatusOK {
		t.Fatalf("GET signed page: %d %s", status, string(raw))
	}
	if !strings.Contains(hdrs.Get("Content-Security-Policy"), "sandbox allow-scripts") ||
		!strings.Contains(hdrs.Get("Content-Security-Policy"), "connect-src 'none'") {
		t.Fatalf("missing strict CSP header: %q", hdrs.Get("Content-Security-Policy"))
	}
	if !strings.Contains(string(raw), "window.guild = guild") {
		t.Fatalf("expected injected App bridge in HTML")
	}
	// Tampered signature must be rejected (401).
	if st, _, _ := doReq(http.MethodGet, link.Path+"tampered", "", nil); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered page sig, got %d", st)
	}

	// 6. Read function runs immediately without confirmation and binds params.
	status, raw, _ = doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/list_deals", "bob", map[string]any{
		"params": map[string]any{"stage": "won"},
	})
	if status != http.StatusOK {
		t.Fatalf("POST read function: %d %s", status, string(raw))
	}
	var readRes apps.ToolCallResult
	_ = json.Unmarshal(raw, &readRes)
	if !readRes.OK || !strings.Contains(readRes.Content, `"stage":"won"`) || !strings.Contains(readRes.Content, `"bob@example.com"`) {
		t.Fatalf("unexpected read function result: %+v", readRes)
	}

	// Invalid enum parameter is rejected with 400.
	if st, _, _ := doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/list_deals", "bob", map[string]any{
		"params": map[string]any{"stage": "invalid_stage"},
	}); st != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid enum param, got %d", st)
	}

	// 7. Write function confirmation + remembered grant + version bump invalidation + revocation.
	status, raw, _ = doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "alice", map[string]any{
		"params": map[string]any{"deal_id": "d-42", "stage": "won"},
	})
	if status != http.StatusConflict || !strings.Contains(string(raw), "confirmation_required") {
		t.Fatalf("expected 409 confirmation_required on unconfirmed write, got %d: %s", status, string(raw))
	}

	// Confirm + remember records grant for v1 and executes write tool.
	status, raw, _ = doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "alice", map[string]any{
		"params":    map[string]any{"deal_id": "d-42", "stage": "won"},
		"confirmed": true,
		"remember":  true,
	})
	if status != http.StatusOK {
		t.Fatalf("expected 200 on confirmed write, got %d: %s", status, string(raw))
	}

	// Subsequent call WITHOUT confirmed=true reuses remembered grant!
	status, raw, _ = doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "alice", map[string]any{
		"params": map[string]any{"deal_id": "d-43", "stage": "lost"},
	})
	if status != http.StatusOK {
		t.Fatalf("expected 200 via remembered grant, got %d: %s", status, string(raw))
	}
	mu.Lock()
	if *writeCalls != 2 {
		t.Fatalf("expected 2 write calls executed, got %d", *writeCalls)
	}
	mu.Unlock()

	// Verify audit events were persisted in PostgreSQL events table.
	var auditCount int
	if err := pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM events WHERE org_id = $1 AND kind = 'integration.tool_called' AND payload->>'via' = 'app'",
		u.orgID,
	).Scan(&auditCount); err != nil || auditCount < 3 {
		t.Fatalf("expected >=3 app audit events, got %d (err=%v)", auditCount, err)
	}

	// Bump App to v2 -> invalidates remembered v1 grant!
	v2Row, err := svc.Update(ctx, aliceViewer, appRow.ID, apps.PublishInput{
		Name:        "Pipeline Board v2",
		Description: "Updated",
		HTML:        "<!doctype html><html><body><h1>v2</h1></body></html>",
		Functions:   pubFns,
	})
	if err != nil || v2Row.Version != 2 {
		t.Fatalf("update app to v2: row=%+v err=%v", v2Row, err)
	}
	status, raw, _ = doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "alice", map[string]any{
		"params": map[string]any{"deal_id": "d-44", "stage": "won"},
	})
	if status != http.StatusConflict || !strings.Contains(string(raw), "confirmation_required") {
		t.Fatalf("expected v2 version bump to invalidate remembered grant (409), got %d: %s", status, string(raw))
	}

	// Re-grant on v2, verify reuse, then revoke via DELETE /api/v1/apps/{id}/grants.
	if st, r, _ := doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "alice", map[string]any{
		"params":    map[string]any{"deal_id": "d-44", "stage": "won"},
		"confirmed": true,
		"remember":  true,
	}); st != http.StatusOK {
		t.Fatalf("expected 200 confirming v2: %d %s", st, string(r))
	}
	if st, r, _ := doReq(http.MethodDelete, "/api/v1/apps/"+appRow.ID+"/grants", "alice", nil); st != http.StatusOK {
		t.Fatalf("expected 200 clearing grants: %d %s", st, string(r))
	}
	if st, r, _ := doReq(http.MethodPost, "/api/v1/apps/"+appRow.ID+"/functions/move_deal", "alice", map[string]any{
		"params": map[string]any{"deal_id": "d-45", "stage": "won"},
	}); st != http.StatusConflict || !strings.Contains(string(r), "confirmation_required") {
		t.Fatalf("expected 409 after grant revocation, got %d: %s", st, string(r))
	}

	// 8. Delete: Bob (read-only viewer) cannot delete; Alice (owner) deletes cleanly.
	if st, _, _ := doReq(http.MethodDelete, "/api/v1/apps/"+appRow.ID, "bob", nil); st != http.StatusNotFound {
		t.Fatalf("expected 404 when non-owner deletes app, got %d", st)
	}
	if st, _, _ := doReq(http.MethodDelete, "/api/v1/apps/"+appRow.ID, "alice", nil); st != http.StatusOK {
		t.Fatalf("expected 200 when owner deletes app, got %d", st)
	}
}

func TestOpenUIPromptDirectives(t *testing.T) {
	p1 := apps.OpenUIPrompt()
	p2 := apps.OpenUIPrompt()
	if p1 == "" || p1 != p2 {
		t.Fatal("OpenUIPrompt must be non-empty and deterministic")
	}
	requiredSnippets := []string{
		"```openui",
		"root = Stack(",
		"@ToAssistant(",
		"@Set(",
		"@Reset(",
		"@OpenUrl(",
		"Metric(",
		"Grid(",
		"Table(",
		"BarChart(",
		"LineChart(",
		"PieChart(",
		"Form(",
		"Field(",
		"Input(",
		"Buttons(",
		"Steps(",
		"Accordion(",
		"Modal(",
		"EditableTable(",
	}
	for _, needle := range requiredSnippets {
		if !strings.Contains(p1, needle) {
			t.Errorf("OpenUIPrompt missing expected directive %q", needle)
		}
	}
}

func TestActorCallFunctionApprovalIsolation(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	u := seedOrgAndUsers(t, pool)

	gwSrv, writeCalls, mu := startMockGatewayMCP(t)
	mcpClient := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	invoker := &apps.GatewayToolInvoker{
		EndpointURL: gwSrv.URL,
		Client:      mcpClient,
		HeaderProvider: func(_ context.Context, v apps.Viewer) (map[string]string, error) {
			return map[string]string{"X-Viewer-Email": v.Email}, nil
		},
	}

	store := apps.NewStore(pool)
	accessStore := access.NewStore(pool)
	svc := apps.NewService(store, accessStore, invoker, "test-apps-actor-jwt-secret")

	aliceViewer := apps.Viewer{OrgID: u.orgID, UserID: u.alice.ID, Email: u.alice.Email, Role: u.alice.Role}
	bobViewer := apps.Viewer{OrgID: u.orgID, UserID: u.bob.ID, Email: u.bob.Email, Role: u.bob.Role}
	carolViewer := apps.Viewer{OrgID: u.orgID, UserID: u.carol.ID, Email: u.carol.Email, Role: u.carol.Role}

	appRow, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Actor Guarded Pipeline",
		Description: "App testing Actor approval isolation",
		HTML:        "<!doctype html><html><body>Pipeline</body></html>",
		Functions: []apps.AppFunction{
			{
				Name:        "list_deals",
				Description: "List deals",
				Integration: "crm",
				Tool:        "crm_list_deals",
				Args:        map[string]any{"stage": map[string]any{"$param": "stage"}},
				Params: map[string]apps.AppParam{
					"stage": {Type: "string", Enum: []any{"open", "won", "lost"}, Default: "open"},
				},
			},
			{
				Name:        "move_deal",
				Description: "Move deal stage",
				Integration: "crm",
				Tool:        "crm_update_deal",
				Args:        map[string]any{"deal_id": map[string]any{"$param": "deal_id"}, "stage": map[string]any{"$param": "stage"}},
				Params: map[string]apps.AppParam{
					"deal_id": {Type: "string", Required: true},
					"stage":   {Type: "string", Enum: []any{"open", "won", "lost"}, Required: true},
				},
			},
			{
				Name:        "archive_deal",
				Description: "Admin archive deal",
				Integration: "crm",
				Tool:        "crm_update_deal",
				Class:       apps.ClassAdmin,
				Args:        map[string]any{"deal_id": map[string]any{"$param": "deal_id"}, "stage": "lost"},
				Params: map[string]apps.AppParam{
					"deal_id": {Type: "string", Required: true},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("publish app: %v", err)
	}

	// Share App with Engineering team so Bob can view it; Carol has no visibility.
	teamID := u.teamID
	if _, err := svc.Share(ctx, aliceViewer, appRow.ID, []access.Input{
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("share app: %v", err)
	}

	// 1. Carol (no visibility) is denied with 404.
	if _, err := svc.ActorCallFunction(ctx, carolViewer, appRow.ID, "list_deals", nil, false); err == nil {
		t.Fatal("expected invisible viewer Carol to be rejected")
	} else {
		var apiErr *apps.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			t.Fatalf("expected 404 for Carol, got %v", err)
		}
	}

	// 2. Bob (shared viewer) can call read function without approval, enforcing own reach.
	readRes, err := svc.ActorCallFunction(ctx, bobViewer, appRow.ID, "list_deals", map[string]any{"stage": "won"}, false)
	if err != nil || !readRes.OK || !strings.Contains(readRes.Content, `"bob@example.com"`) || !strings.Contains(readRes.Content, `"stage":"won"`) {
		t.Fatalf("expected Bob Actor read call to succeed, got res=%+v err=%v", readRes, err)
	}

	// Bob lacks reach to crm_update_deal; even approvalVerified=true must fail with 403.
	if _, err := svc.ActorCallFunction(ctx, bobViewer, appRow.ID, "move_deal", map[string]any{"deal_id": "d-1", "stage": "won"}, true); err == nil {
		t.Fatal("expected Bob lacking reach to be denied")
	} else {
		var apiErr *apps.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 for Bob lacking reach, got %v", err)
		}
	}

	// 3. Alice creates a remembered browser/page grant for move_deal via CallFunction.
	browserRes, err := svc.CallFunction(ctx, aliceViewer, appRow.ID, "move_deal", map[string]any{"deal_id": "d-1", "stage": "won"}, true, true)
	if err != nil || !browserRes.OK {
		t.Fatalf("browser confirmed write failed: res=%+v err=%v", browserRes, err)
	}
	var grantCount int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1 AND user_id = $2", appRow.ID, u.alice.ID).Scan(&grantCount); err != nil || grantCount != 1 {
		t.Fatalf("expected 1 browser app_grants row, got %d (err=%v)", grantCount, err)
	}

	// 4. Even WITH Alice's remembered browser grant, unapproved Actor write MUST fail closed with ErrApprovalRequired!
	if _, err := svc.ActorCallFunction(ctx, aliceViewer, appRow.ID, "move_deal", map[string]any{"deal_id": "d-2", "stage": "lost"}, false); err == nil {
		t.Fatal("expected unapproved Actor write to fail closed despite browser app_grant")
	} else {
		if !errors.Is(err, apps.ErrApprovalRequired) {
			t.Fatalf("expected ErrApprovalRequired, got %v", err)
		}
		var apiErr *apps.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "approval_required" || apiErr.Status != http.StatusConflict {
			t.Fatalf("expected 409 approval_required APIError, got %+v", apiErr)
		}
	}

	// Admin-class function without verified approval also fails closed with ErrApprovalRequired.
	if _, err := svc.ActorCallFunction(ctx, aliceViewer, appRow.ID, "archive_deal", map[string]any{"deal_id": "d-2"}, false); !errors.Is(err, apps.ErrApprovalRequired) {
		t.Fatalf("expected ErrApprovalRequired on admin function, got %v", err)
	}

	mu.Lock()
	if *writeCalls != 1 {
		t.Fatalf("expected only the single browser write call to have executed, got %d", *writeCalls)
	}
	mu.Unlock()

	// 5. With verified Thread approval (approvalVerified=true), Actor write and admin calls succeed
	// and NEVER write any app_grants rows.
	actorWriteRes, err := svc.ActorCallFunction(ctx, aliceViewer, appRow.ID, "move_deal", map[string]any{"deal_id": "d-3", "stage": "won"}, true)
	if err != nil || !actorWriteRes.OK || !strings.Contains(actorWriteRes.Content, `"deal_id":"d-3"`) {
		t.Fatalf("expected approved Actor write to succeed, got res=%+v err=%v", actorWriteRes, err)
	}
	actorAdminRes, err := svc.ActorCallFunction(ctx, aliceViewer, appRow.ID, "archive_deal", map[string]any{"deal_id": "d-4"}, true)
	if err != nil || !actorAdminRes.OK || !strings.Contains(actorAdminRes.Content, `"deal_id":"d-4"`) {
		t.Fatalf("expected approved Actor admin call to succeed, got res=%+v err=%v", actorAdminRes, err)
	}

	mu.Lock()
	if *writeCalls != 3 {
		t.Fatalf("expected 3 total write calls (1 browser + 2 approved actor), got %d", *writeCalls)
	}
	mu.Unlock()

	// Still only the original 1 browser grant (archive_deal got 0 grants from ActorCallFunction).
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1 AND user_id = $2", appRow.ID, u.alice.ID).Scan(&grantCount); err != nil || grantCount != 1 {
		t.Fatalf("expected ActorCallFunction to create 0 app_grants rows (total still 1), got %d (err=%v)", grantCount, err)
	}

	// Verify audit events attribute Actor calls via "app_actor" with approval_verified.
	var actorAuditCount int
	if err := pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM events WHERE org_id = $1 AND kind = 'integration.tool_called' AND payload->>'via' = 'app_actor'",
		u.orgID,
	).Scan(&actorAuditCount); err != nil || actorAuditCount != 3 {
		t.Fatalf("expected 3 app_actor audit events (1 read + 1 write + 1 admin), got %d (err=%v)", actorAuditCount, err)
	}
	var verifiedWriteAudits int
	if err := pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM events WHERE org_id = $1 AND kind = 'integration.tool_called' AND payload->>'via' = 'app_actor' AND payload->>'approval_verified' = 'true' AND payload->>'user_id' = $2",
		u.orgID, u.alice.ID,
	).Scan(&verifiedWriteAudits); err != nil || verifiedWriteAudits != 2 {
		t.Fatalf("expected 2 verified Actor write/admin audit events for Alice, got %d (err=%v)", verifiedWriteAudits, err)
	}
}

func TestStripToolNamespace(t *testing.T) {
	tests := []struct {
		toolName    string
		integration string
		want        string
	}{
		{"github__get_issue", "github", "get_issue"},
		{"github__delete_read_receipt", "github", "delete_read_receipt"},
		{"github_list_issues", "github", "list_issues"},
		{"github_listIssues", "github", "listIssues"},
		{"crm_update_watchlist_item", "crm", "update_watchlist_item"},
		{"read_svc__delete_item", "read_svc", "delete_item"},
		{"github.get_issue", "github", "get_issue"},
		{"github:get_issue", "github", "get_issue"},
		{"github/get_issue", "github", "get_issue"},
		{"GitHub__getIssue", "github", "getIssue"},
		{"github__api", "github", "api"},
		{"github__", "github", "github__"},
		{"delete_read_receipt", "github", "delete_read_receipt"},
		{"delete_read_receipt", "", "delete_read_receipt"},
		{"github__github__get_issue", "github", "github__get_issue"},
	}
	for _, tc := range tests {
		got := apps.StripToolNamespace(tc.toolName, tc.integration)
		if got != tc.want {
			t.Errorf("StripToolNamespace(%q, %q) = %q, want %q", tc.toolName, tc.integration, got, tc.want)
		}
	}
}

func TestClassifyMCPTool(t *testing.T) {
	tests := []struct {
		name        string
		integration string
		toolName    string
		annotations map[string]any
		want        apps.ToolClass
	}{
		// Write defaults: substring read verbs must NOT classify as read.
		{name: "delete_read_receipt", toolName: "delete_read_receipt", want: apps.ClassWrite},
		{name: "namespaced delete_read_receipt", integration: "github", toolName: "github__delete_read_receipt", want: apps.ClassWrite},
		{name: "update_watchlist_item", toolName: "update_watchlist_item", want: apps.ClassWrite},
		{name: "namespaced update_watchlist_item", integration: "crm", toolName: "crm_update_watchlist_item", want: apps.ClassWrite},
		{name: "read-prefixed integration delete tool", integration: "read_svc", toolName: "read_svc__delete_item", want: apps.ClassWrite},
		{name: "create_getaway", toolName: "create_getaway", want: apps.ClassWrite},
		{name: "getaway lowercase continuation", toolName: "getaway", want: apps.ClassWrite},
		{name: "GETAWAY uppercase continuation", toolName: "GETAWAY", want: apps.ClassWrite},
		{name: "readable_write lowercase continuation", toolName: "readable_write", want: apps.ClassWrite},
		{name: "CHECKOUT uppercase continuation", toolName: "CHECKOUT", want: apps.ClassWrite},
		{name: "checkout_order lowercase continuation", toolName: "checkout_order", want: apps.ClassWrite},
		{name: "post_message", toolName: "post_message", want: apps.ClassWrite},
		{name: "write_file", toolName: "write_file", want: apps.ClassWrite},
		{name: "leading underscore not anchored read", toolName: "_get_issue", want: apps.ClassWrite},
		{name: "empty name defaults write", toolName: "", want: apps.ClassWrite},

		// Anchored leading read verbs.
		{name: "get_issue", toolName: "get_issue", want: apps.ClassRead},
		{name: "github__get_issue", integration: "github", toolName: "github__get_issue", want: apps.ClassRead},
		{name: "github_list_issues", integration: "github", toolName: "github_list_issues", want: apps.ClassRead},
		{name: "github_listIssues camelCase", integration: "github", toolName: "github_listIssues", want: apps.ClassRead},
		{name: "listIssues camelCase", toolName: "listIssues", want: apps.ClassRead},
		{name: "ListIssues PascalCase", toolName: "ListIssues", want: apps.ClassRead},
		{name: "GetUser PascalCase", toolName: "GetUser", want: apps.ClassRead},
		{name: "search_docs", toolName: "search_docs", want: apps.ClassRead},
		{name: "read_config", toolName: "read_config", want: apps.ClassRead},
		{name: "fetchMetrics", toolName: "fetchMetrics", want: apps.ClassRead},
		{name: "find_records", toolName: "find_records", want: apps.ClassRead},
		{name: "describe.schema", toolName: "describe.schema", want: apps.ClassRead},
		{name: "query-rows", toolName: "query-rows", want: apps.ClassRead},
		{name: "lookup_user", toolName: "lookup_user", want: apps.ClassRead},
		{name: "show_status", toolName: "show_status", want: apps.ClassRead},
		{name: "view_logs", toolName: "view_logs", want: apps.ClassRead},
		{name: "count_rows", toolName: "count_rows", want: apps.ClassRead},
		{name: "check_health", toolName: "check_health", want: apps.ClassRead},
		{name: "retrieve_doc", toolName: "retrieve_doc", want: apps.ClassRead},
		{name: "browse_catalog", toolName: "browse_catalog", want: apps.ClassRead},
		{name: "bare get", toolName: "get", want: apps.ClassRead},
		{name: "bare GET", toolName: "GET", want: apps.ClassRead},
		{name: "GET_ISSUE uppercase separator", toolName: "GET_ISSUE", want: apps.ClassRead},

		// Explicit annotations take precedence.
		{
			name:        "readOnlyHint overrides write verb",
			toolName:    "delete_item",
			annotations: map[string]any{"readOnlyHint": true},
			want:        apps.ClassRead,
		},
		{
			name:        "destructiveHint overrides read verb",
			toolName:    "get_balance",
			annotations: map[string]any{"destructiveHint": true},
			want:        apps.ClassAdmin,
		},
		{
			name:        "guildClass overrides readOnlyHint",
			toolName:    "get_issue",
			annotations: map[string]any{"guildClass": "admin", "readOnlyHint": true},
			want:        apps.ClassAdmin,
		},
		{
			name:        "guildClass write overrides read verb",
			toolName:    "get_issue",
			annotations: map[string]any{"guildClass": "write"},
			want:        apps.ClassWrite,
		},
		{
			name:        "guildClass read overrides write verb",
			toolName:    "delete_read_receipt",
			annotations: map[string]any{"guildClass": "read"},
			want:        apps.ClassRead,
		},
		{
			name:        "invalid guildClass falls back to readOnlyHint",
			toolName:    "delete_item",
			annotations: map[string]any{"guildClass": "invalid", "readOnlyHint": true},
			want:        apps.ClassRead,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawName := apps.StripToolNamespace(tc.toolName, tc.integration)
			got := apps.ClassifyMCPTool(rawName, tc.annotations)
			if got != tc.want {
				t.Errorf("ClassifyMCPTool(%q [from %q / %q], %v) = %q, want %q",
					rawName, tc.toolName, tc.integration, tc.annotations, got, tc.want)
			}
		})
	}
}

func TestUnannotatedMCPToolClassificationEnforcesApproval(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	u := seedOrgAndUsers(t, pool)

	var mu sync.Mutex
	callsByTool := map[string]int{}

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "mock-unannotated-gateway", "version": "1.0.0"},
				},
			})
		case "tools/list":
			tools := []map[string]any{
				{
					"name":        "github__delete_read_receipt",
					"description": "Delete a read receipt",
					"inputSchema": map[string]any{"type": "object"},
				},
				{
					"name":        "github__update_watchlist_item",
					"description": "Update a watchlist item",
					"inputSchema": map[string]any{"type": "object"},
				},
				{
					"name":        "github__get_issue",
					"description": "Fetch an issue",
					"inputSchema": map[string]any{"type": "object"},
				},
				{
					"name":        "read_svc__delete_item",
					"description": "Delete item in read_svc",
					"inputSchema": map[string]any{"type": "object"},
				},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"tools": tools},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mu.Lock()
			callsByTool[p.Name]++
			mu.Unlock()
			payload, _ := json.Marshal(map[string]any{"tool": p.Name, "args": p.Arguments})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]string{{"type": "text", "text": string(payload)}},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(gwSrv.Close)

	mcpClient := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	invoker := &apps.GatewayToolInvoker{
		EndpointURL: gwSrv.URL,
		Client:      mcpClient,
	}

	aliceViewer := apps.Viewer{OrgID: u.orgID, UserID: u.alice.ID, Email: u.alice.Email, Role: u.alice.Role}

	// Verify CheckReach strips namespace longest-first and anchors read verbs properly.
	checkCases := []struct {
		integration string
		tool        string
		wantRaw     string
		wantClass   apps.ToolClass
	}{
		{"github", "delete_read_receipt", "delete_read_receipt", apps.ClassWrite},
		{"github", "update_watchlist_item", "update_watchlist_item", apps.ClassWrite},
		{"github", "get_issue", "get_issue", apps.ClassRead},
		{"read_svc", "delete_item", "delete_item", apps.ClassWrite},
	}
	for _, tc := range checkCases {
		meta, err := invoker.CheckReach(ctx, aliceViewer, tc.integration, tc.tool)
		if err != nil {
			t.Fatalf("CheckReach(%s, %s): %v", tc.integration, tc.tool, err)
		}
		if !meta.Available {
			t.Fatalf("CheckReach(%s, %s) unavailable: %s", tc.integration, tc.tool, meta.Reason)
		}
		if meta.RawName != tc.wantRaw {
			t.Errorf("CheckReach(%s, %s).RawName = %q, want %q", tc.integration, tc.tool, meta.RawName, tc.wantRaw)
		}
		if meta.Class != tc.wantClass {
			t.Errorf("CheckReach(%s, %s).Class = %q, want %q", tc.integration, tc.tool, meta.Class, tc.wantClass)
		}
	}

	store := apps.NewStore(pool)
	accessStore := access.NewStore(pool)
	svc := apps.NewService(store, accessStore, invoker, "test-anchored-class-secret")

	// Publishing a weaker "read" class for delete_read_receipt must be rejected.
	if _, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name: "Weak Class Attempt",
		HTML: "<!doctype html><html><body>Test</body></html>",
		Functions: []apps.AppFunction{
			{
				Name:        "delete_receipt",
				Integration: "github",
				Tool:        "delete_read_receipt",
				Class:       apps.ClassRead,
			},
		},
	}); err == nil {
		t.Fatal("expected Publish to reject weaker read declaration on delete_read_receipt")
	}

	// Publish App with unannotated write tools and an unannotated read tool.
	appRow, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Anchored Tool Classification App",
		Description: "Verifies unannotated mutation tools require confirmation",
		HTML:        "<!doctype html><html><body>App</body></html>",
		Functions: []apps.AppFunction{
			{
				Name:        "delete_receipt",
				Description: "Delete a read receipt",
				Integration: "github",
				Tool:        "delete_read_receipt",
				Args:        map[string]any{"id": map[string]any{"$param": "id"}},
				Params: map[string]apps.AppParam{
					"id": {Type: "string", Required: true},
				},
			},
			{
				Name:        "update_watchlist",
				Description: "Update a watchlist item",
				Integration: "github",
				Tool:        "update_watchlist_item",
				Args:        map[string]any{"id": map[string]any{"$param": "id"}},
				Params: map[string]apps.AppParam{
					"id": {Type: "string", Required: true},
				},
			},
			{
				Name:        "get_issue",
				Description: "Fetch an issue",
				Integration: "github",
				Tool:        "get_issue",
				Args:        map[string]any{"id": map[string]any{"$param": "id"}},
				Params: map[string]apps.AppParam{
					"id": {Type: "string", Required: true},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("publish app: %v", err)
	}

	// GetDetail must report class="write" and confirm=true for both mutation tools,
	// and class="read" and confirm=false for get_issue.
	detail, err := svc.GetDetail(ctx, aliceViewer, appRow.ID)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	byName := make(map[string]apps.ViewerFunction, len(detail.Functions))
	for _, fn := range detail.Functions {
		byName[fn.Name] = fn
	}
	for _, mutFn := range []string{"delete_receipt", "update_watchlist"} {
		vf, ok := byName[mutFn]
		if !ok {
			t.Fatalf("missing function %s in GetDetail", mutFn)
		}
		if !vf.Available {
			t.Fatalf("expected %s available=true", mutFn)
		}
		if vf.Class == nil || *vf.Class != string(apps.ClassWrite) {
			t.Fatalf("expected %s class=%q, got %v", mutFn, apps.ClassWrite, vf.Class)
		}
		if !vf.Confirm {
			t.Fatalf("expected %s confirm=true, got false", mutFn)
		}
	}
	if vf := byName["get_issue"]; !vf.Available || vf.Class == nil || *vf.Class != string(apps.ClassRead) || vf.Confirm {
		t.Fatalf("expected get_issue available=true class=read confirm=false, got %+v", vf)
	}

	// CallFunction without confirmation must return 409 confirmation_required and NEVER execute mutations.
	for _, mutFn := range []string{"delete_receipt", "update_watchlist"} {
		res, err := svc.CallFunction(ctx, aliceViewer, appRow.ID, mutFn, map[string]any{"id": "42"}, false, false)
		if err == nil || res != nil {
			t.Fatalf("expected confirmation_required error for unconfirmed %s, got res=%+v err=%v", mutFn, res, err)
		}
		var apiErr *apps.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code != "confirmation_required" {
			t.Fatalf("expected 409 confirmation_required for %s, got %+v", mutFn, err)
		}
	}

	// ActorCallFunction without verified approval must fail closed with ErrApprovalRequired.
	for _, mutFn := range []string{"delete_receipt", "update_watchlist"} {
		res, err := svc.ActorCallFunction(ctx, aliceViewer, appRow.ID, mutFn, map[string]any{"id": "42"}, false)
		if err == nil || res != nil {
			t.Fatalf("expected ErrApprovalRequired for unapproved actor call %s, got res=%+v err=%v", mutFn, res, err)
		}
		if !errors.Is(err, apps.ErrApprovalRequired) {
			t.Fatalf("expected ErrApprovalRequired for %s, got %v", mutFn, err)
		}
	}

	// Unconfirmed read tool executes immediately.
	readRes, err := svc.CallFunction(ctx, aliceViewer, appRow.ID, "get_issue", map[string]any{"id": "7"}, false, false)
	if err != nil || !readRes.OK {
		t.Fatalf("expected unconfirmed get_issue to succeed, got res=%+v err=%v", readRes, err)
	}

	mu.Lock()
	if callsByTool["github__delete_read_receipt"] != 0 || callsByTool["github__update_watchlist_item"] != 0 {
		t.Fatalf("mutation tools executed without confirmation/approval: %+v", callsByTool)
	}
	if callsByTool["github__get_issue"] != 1 {
		t.Fatalf("expected 1 github__get_issue call, got %d", callsByTool["github__get_issue"])
	}
	mu.Unlock()

	// Confirmed CallFunction and verified ActorCallFunction execute mutations.
	if res, err := svc.CallFunction(ctx, aliceViewer, appRow.ID, "delete_receipt", map[string]any{"id": "42"}, true, false); err != nil || !res.OK {
		t.Fatalf("expected confirmed delete_receipt to succeed, got res=%+v err=%v", res, err)
	}
	if res, err := svc.ActorCallFunction(ctx, aliceViewer, appRow.ID, "update_watchlist", map[string]any{"id": "99"}, true); err != nil || !res.OK {
		t.Fatalf("expected approved actor update_watchlist to succeed, got res=%+v err=%v", res, err)
	}

	mu.Lock()
	if callsByTool["github__delete_read_receipt"] != 1 || callsByTool["github__update_watchlist_item"] != 1 {
		t.Fatalf("expected 1 confirmed call per mutation tool, got %+v", callsByTool)
	}
	mu.Unlock()
}
