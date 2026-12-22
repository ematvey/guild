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
	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

type seededUsers struct {
	orgID  string
	alice  *auth.User
	bob    *auth.User
	carol  *auth.User
	teamID string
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
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	u := seedOrgAndUsers(t, pool)

	// Listen for guild_apps notifications over Core NATS.
	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	hub := db.NewNotifyHub(ctx, b, nil)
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
	// 1. Publishing a write tool into an App MUST be rejected (safe-tools-only invariant).
	if _, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Unsafe Pipeline",
		Description: "Attempts write tool",
		HTML:        "<!doctype html><html><body>Unsafe</body></html>",
		Functions: []apps.AppFunction{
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
		},
	}); err == nil || !strings.Contains(err.Error(), "safe read-only tools") {
		t.Fatalf("expected publish with write tool to fail safe-tools-only check, got err=%v", err)
	}

	// Publish a safe read-only App v1.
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

	// 2. GET /api/v1/apps/{id} as Alice returns safe viewer functions + access_status="ready".
	status, raw, _ := doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID, "alice", nil)
	if status != http.StatusOK {
		t.Fatalf("GET app detail as alice: %d %s", status, string(raw))
	}
	var aliceDetail apps.AppDetail
	if err := json.Unmarshal(raw, &aliceDetail); err != nil {
		t.Fatalf("unmarshal alice detail: %v", err)
	}
	if len(aliceDetail.Functions) != 1 {
		t.Fatalf("expected 1 safe function, got %d", len(aliceDetail.Functions))
	}
	if !aliceDetail.Functions[0].Available || aliceDetail.Functions[0].Confirm || aliceDetail.AccessStatus != "ready" {
		t.Fatalf("expected list_deals available=true confirm=false access_status=ready, got fn=%+v status=%q", aliceDetail.Functions[0], aliceDetail.AccessStatus)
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

	// Bob now sees the App in GET /api/v1/apps (with access_status="ready") and GET /api/v1/apps/{id}.
	status, raw, _ = doReq(http.MethodGet, "/api/v1/apps", "bob", nil)
	if status != http.StatusOK {
		t.Fatalf("GET apps list as bob: %d %s", status, string(raw))
	}
	var bobList struct {
		Apps []apps.AppRow `json:"apps"`
	}
	if err := json.Unmarshal(raw, &bobList); err != nil || len(bobList.Apps) != 1 || bobList.Apps[0].AccessStatus != "ready" {
		t.Fatalf("expected bob list with access_status=ready, got %+v err=%v", bobList, err)
	}
	status, raw, _ = doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID, "bob", nil)
	if status != http.StatusOK {
		t.Fatalf("GET app detail as bob after team share: %d %s", status, string(raw))
	}
	var bobDetail apps.AppDetail
	if err := json.Unmarshal(raw, &bobDetail); err != nil {
		t.Fatalf("unmarshal bob detail: %v", err)
	}
	if !bobDetail.Functions[0].Available {
		t.Fatalf("expected bob to reach list_deals, got %+v", bobDetail.Functions[0])
	}
	// Non-owner viewer Bob cannot call GET /api/v1/apps/{id}/team-access (403).
	if st, _, _ := doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID+"/team-access", "bob", nil); st != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner team-access simulation, got %d", st)
	}
	// Owner Alice can call GET /api/v1/apps/{id}/team-access (200).
	if st, _, _ := doReq(http.MethodGet, "/api/v1/apps/"+appRow.ID+"/team-access", "alice", nil); st != http.StatusOK {
		t.Fatalf("expected 200 for owner team-access simulation, got %d", st)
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

	// Verify audit event was persisted in PostgreSQL events table and ZERO write calls occurred.
	var auditCount int
	if err := pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM events WHERE org_id = $1 AND kind = 'integration.tool_called' AND payload->>'via' = 'app'",
		u.orgID,
	).Scan(&auditCount); err != nil || auditCount < 1 {
		t.Fatalf("expected >=1 app audit event, got %d (err=%v)", auditCount, err)
	}
	mu.Lock()
	if *writeCalls != 0 {
		t.Fatalf("expected 0 write calls, got %d", *writeCalls)
	}
	mu.Unlock()

	// Bump App to v2 cleanly.
	v2Row, err := svc.Update(ctx, aliceViewer, appRow.ID, apps.PublishInput{
		Name:        "Pipeline Board v2",
		Description: "Updated",
		HTML:        "<!doctype html><html><body><h1>v2</h1></body></html>",
		Functions:   pubFns,
	})
	if err != nil || v2Row.Version != 2 {
		t.Fatalf("update app to v2: row=%+v err=%v", v2Row, err)
	}

	// 7. Delete: Bob (read-only viewer) cannot delete; Alice (owner) deletes cleanly.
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

	// Write & admin tools MUST be rejected at publish time (safe-tools-only invariant).
	if _, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Unsafe Pipeline",
		Description: "Includes write tool",
		HTML:        "<!doctype html><html><body>Pipeline</body></html>",
		Functions: []apps.AppFunction{
			{
				Name:        "move_deal",
				Description: "Move deal stage",
				Integration: "crm",
				Tool:        "crm_update_deal",
				Args:        map[string]any{"deal_id": "d-1", "stage": "won"},
			},
		},
	}); err == nil || !strings.Contains(err.Error(), "safe read-only tools") {
		t.Fatalf("expected publish of write tool to be rejected, got %v", err)
	}

	appRow, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Actor Guarded Pipeline",
		Description: "App testing safe read-only Actor invocation",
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

	// 2. Bob (shared viewer) can call safe read function without confirmation, enforcing own reach.
	readRes, err := svc.ActorCallFunction(ctx, bobViewer, appRow.ID, "list_deals", map[string]any{"stage": "won"}, false)
	if err != nil || !readRes.OK || !strings.Contains(readRes.Content, `"bob@example.com"`) || !strings.Contains(readRes.Content, `"stage":"won"`) {
		t.Fatalf("expected Bob Actor read call to succeed, got res=%+v err=%v", readRes, err)
	}

	// 3. Even if a legacy DB row still contained a write function, BOTH CallFunction and ActorCallFunction refuse it with 403!
	legacyWriteRow, err := store.Publish(ctx, apps.PublishInput{
		OrgID:       u.orgID,
		OwnerUserID: u.alice.ID,
		Role:        u.alice.Role,
		Name:        "Legacy Reclassified App",
		Description: "Simulates a tool later reclassified from read to write",
		HTML:        "<!doctype html><html><body>Legacy</body></html>",
		Functions: []apps.AppFunction{
			{
				Name:        "move_deal",
				Description: "Reclassified write tool",
				Integration: "crm",
				Tool:        "crm_update_deal",
				Args:        map[string]any{"deal_id": "d-1", "stage": "won"},
			},
		},
	})
	if err != nil {
		t.Fatalf("seed legacy reclassified app: %v", err)
	}
	if _, err := svc.CallFunction(ctx, aliceViewer, legacyWriteRow.ID, "move_deal", nil, true, true); err == nil {
		t.Fatal("expected CallFunction on reclassified write tool to be refused")
	} else {
		var apiErr *apps.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 forbidden on reclassified write tool, got %v", err)
		}
	}
	if _, err := svc.ActorCallFunction(ctx, aliceViewer, legacyWriteRow.ID, "move_deal", nil, true); err == nil {
		t.Fatal("expected ActorCallFunction on reclassified write tool to be refused")
	} else {
		var apiErr *apps.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
			t.Fatalf("expected 403 forbidden on reclassified write tool, got %v", err)
		}
	}
	mu.Lock()
	if *writeCalls != 0 {
		t.Fatalf("expected 0 write calls executed, got %d", *writeCalls)
	}
	mu.Unlock()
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
			name:        "destructiveHint overrides read verb as write",
			toolName:    "get_balance",
			annotations: map[string]any{"destructiveHint": true},
			want:        apps.ClassWrite,
		},
		{
			name:        "guildClass admin overrides destructiveHint",
			toolName:    "get_balance",
			annotations: map[string]any{"guildClass": "admin", "destructiveHint": true},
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
	// Unannotated mutation tools (delete_read_receipt, update_watchlist_item) classify as write and MUST be rejected at publish!
	if err == nil || !strings.Contains(err.Error(), "safe read-only tools") {
		t.Fatalf("expected unannotated mutation tools to be rejected at publish, got row=%+v err=%v", appRow, err)
	}

	// Publishing only the safe read tool (get_issue) succeeds and runs immediately without confirmation.
	safeRow, err := svc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Safe Issue Viewer",
		Description: "Uses only safe unannotated read tool",
		HTML:        "<!doctype html><html><body>Issues</body></html>",
		Functions: []apps.AppFunction{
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
		t.Fatalf("publish safe app: %v", err)
	}
	readRes, err := svc.CallFunction(ctx, aliceViewer, safeRow.ID, "get_issue", map[string]any{"id": "7"}, false, false)
	if err != nil || !readRes.OK {
		t.Fatalf("expected get_issue to succeed, got res=%+v err=%v", readRes, err)
	}
	mu.Lock()
	if callsByTool["github__delete_read_receipt"] != 0 || callsByTool["github__update_watchlist_item"] != 0 {
		t.Fatalf("mutation tools must never execute from apps: %+v", callsByTool)
	}
	if callsByTool["github__get_issue"] != 1 {
		t.Fatalf("expected 1 github__get_issue call, got %d", callsByTool["github__get_issue"])
	}
	mu.Unlock()
}

type stubAvailabilityInvoker struct{}

func (s *stubAvailabilityInvoker) CheckReach(_ context.Context, viewer apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	if viewer.Email == "alice@example.com" {
		return &apps.ToolMetadata{Integration: integration, Tool: tool, RawName: tool, Class: apps.ClassRead, Available: true}, nil
	}
	if viewer.Email == "bob@example.com" {
		return &apps.ToolMetadata{Integration: integration, Tool: tool, RawName: tool, Class: apps.ClassRead, Available: false, NeedsConnection: true, Reason: "connect personal oauth"}, nil
	}
	return &apps.ToolMetadata{Integration: integration, Tool: tool, RawName: tool, Class: apps.ClassRead, Available: false, Reason: "team lacks audience"}, nil
}

func (s *stubAvailabilityInvoker) Invoke(_ context.Context, _ apps.Viewer, _, _ string, _ map[string]any) (*apps.ToolCallResult, error) {
	return &apps.ToolCallResult{OK: true, Content: "{}"}, nil
}

type stubTeamSimulator struct{}

func (s *stubTeamSimulator) SimulateAppTeams(_ context.Context, _ string, _ []apps.AppFunction) ([]apps.TeamAppSimulation, error) {
	return []apps.TeamAppSimulation{
		{TeamID: "t1", TeamName: "engineering", MemberCount: 5, Status: "requires_user_connection", RequiredConnections: []string{"tracker"}},
		{TeamID: "t2", TeamName: "sales", MemberCount: 3, Status: "blocked", BlockingTools: []apps.ToolCheckFailure{{Integration: "tracker", Tool: "list_tickets", Reason: "team has no audience"}}},
	}, nil
}

func TestAppsMemberAvailabilityAndTeamSimulation(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	u := seedOrgAndUsers(t, pool)
	svc := apps.NewService(apps.NewStore(pool), access.NewStore(pool), &stubAvailabilityInvoker{}, "test-secret").
		WithTeamSimulator(&stubTeamSimulator{})

	alice := apps.Viewer{OrgID: u.orgID, UserID: u.alice.ID, Email: u.alice.Email, Role: "member"}
	bob := apps.Viewer{OrgID: u.orgID, UserID: u.bob.ID, Email: u.bob.Email, Role: "member"}
	carol := apps.Viewer{OrgID: u.orgID, UserID: u.carol.ID, Email: u.carol.Email, Role: "member"}

	row, err := svc.Publish(ctx, alice, apps.PublishInput{
		Name:        "Ticket Board",
		Description: "Personal OAuth tracker board",
		HTML:        "<!doctype html><html><body>Tickets</body></html>",
		Functions: []apps.AppFunction{
			{Name: "list_tickets", Integration: "tracker", Tool: "list_tickets"},
		},
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, err := svc.Share(ctx, alice, row.ID, []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("share org: %v", err)
	}

	// Alice -> ready + sees team_access simulation.
	ad, err := svc.GetDetail(ctx, alice, row.ID)
	if err != nil || ad.AccessStatus != "ready" || len(ad.TeamAccess) != 2 {
		t.Fatalf("expected alice ready + 2 team sims, got status=%q sims=%+v err=%v", ad.AccessStatus, ad.TeamAccess, err)
	}
	// Bob -> needs_connection + missing_connections=["tracker"], NO team_access (non-owner).
	bd, err := svc.GetDetail(ctx, bob, row.ID)
	if err != nil || bd.AccessStatus != "needs_connection" || len(bd.MissingConnections) != 1 || bd.MissingConnections[0] != "tracker" || len(bd.TeamAccess) != 0 {
		t.Fatalf("expected bob needs_connection=[tracker] & no team_access, got %+v err=%v", bd, err)
	}
	// Carol -> unavailable + missing_tools=["tracker/list_tickets"].
	cd, err := svc.GetDetail(ctx, carol, row.ID)
	if err != nil || cd.AccessStatus != "unavailable" || len(cd.MissingTools) != 1 || cd.MissingTools[0] != "tracker/list_tickets" {
		t.Fatalf("expected carol unavailable=[tracker/list_tickets], got %+v err=%v", cd, err)
	}
}

type failingReachInvoker struct {
	mu    sync.Mutex
	fail  bool
	calls int
}

func (f *failingReachInvoker) CheckReach(_ context.Context, _ apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fail {
		return &apps.ToolMetadata{
			Integration: integration,
			Tool:        tool,
			RawName:     tool,
			Class:       apps.ClassRead,
			Available:   true,
		}, nil
	}
	f.calls++
	return nil, errors.New("gateway timeout")
}

func (f *failingReachInvoker) Invoke(_ context.Context, _ apps.Viewer, _, _ string, _ map[string]any) (*apps.ToolCallResult, error) {
	return nil, errors.New("not implemented")
}

func TestListVisibleShortCircuitsFailingIntegration(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	u := seedOrgAndUsers(t, pool)
	inv := &failingReachInvoker{}
	svc := apps.NewService(apps.NewStore(pool), access.NewStore(pool), inv, "test-secret")
	alice := apps.Viewer{OrgID: u.orgID, UserID: u.alice.ID, Email: u.alice.Email, Role: "member"}

	_, err := svc.Publish(ctx, alice, apps.PublishInput{
		Name:        "Multi-Tool App",
		Description: "Calls three tools on one unreachable integration",
		HTML:        "<!doctype html><html><body>Board</body></html>",
		Functions: []apps.AppFunction{
			{Name: "f1", Integration: "broken", Tool: "tool_a"},
			{Name: "f2", Integration: "broken", Tool: "tool_b"},
			{Name: "f3", Integration: "broken", Tool: "tool_c"},
		},
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	inv.mu.Lock()
	inv.fail = true
	inv.mu.Unlock()

	rows, err := svc.ListVisible(ctx, alice)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListVisible: rows=%d err=%v", len(rows), err)
	}
	if rows[0].AccessStatus != "unavailable" || len(rows[0].MissingTools) != 3 {
		t.Fatalf("expected unavailable with 3 missing tools, got status=%q missing=%v", rows[0].AccessStatus, rows[0].MissingTools)
	}
	if inv.calls != 1 {
		t.Fatalf("expected integration error short-circuit after 1 CheckReach call, got %d", inv.calls)
	}
}
