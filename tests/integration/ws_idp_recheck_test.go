package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestWSIDPRecheckSocketOnlyActivity(t *testing.T) {
	mintWSTicket := func(t *testing.T, srvURL, token, surface string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srvURL+"/api/v1/ws/ticket", nil)
		if err != nil {
			t.Fatalf("new ws/ticket req: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if surface != "" {
			req.Header.Set("X-Guild-Client-Surface", surface)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /ws/ticket: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /ws/ticket status=%d", resp.StatusCode)
		}
		var out struct {
			Ticket string `json:"ticket"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode ws/ticket: %v", err)
		}
		if out.Ticket == "" {
			t.Fatal("empty ws ticket")
		}
		return out.Ticket
	}

	readFrame := func(conn *websocket.Conn, timeout time.Duration) (hub.ServerFrame, error) {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return hub.ServerFrame{}, err
		}
		var f hub.ServerFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			return hub.ServerFrame{}, err
		}
		return f, nil
	}

	t.Run("admin demotion discovered via socket-only activity", func(t *testing.T) {
		pool, connStr := testutil.NewTestDB(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
			t.Fatalf("ApplyAllMigrations: %v", err)
		}

		profile := testutil.MockOIDCProfile{
			Subject:       "kc-ws-demote-alice",
			Email:         "alice@example.com",
			EmailVerified: true,
			Name:          "Alice Example",
			Roles:         []string{"guild-admin"},
			Groups:        []string{"/admins"},
		}
		oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", profile)
		defer oidcSrv.Close()

		natsBus, _ := bustest.Start(t)
		t.Cleanup(db.BindBus(pool, natsBus))
		notifyHub := db.NewNotifyHub(ctx, natsBus, nil)
		defer notifyHub.Close()

		masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
		if err != nil {
			t.Fatalf("MasterKeyBytes: %v", err)
		}
		cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
		cfg.IDPRecheckSeconds = 1

		app := httpapi.NewApp(
			cfg,
			httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
			pool,
			s3.NewMemoryStore(),
			masterKey,
			nil,
			httpapi.WithBus(natsBus),
			httpapi.WithNotifyHub(notifyHub),
			httpapi.WithWSRevalidateInterval(100*time.Millisecond),
		)
		if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
			t.Fatalf("EnsureDefaultOrg: %v", err)
		}
		if err := app.Start(ctx); err != nil {
			t.Fatalf("app.Start: %v", err)
		}
		defer app.Close(context.Background())

		srv := httptest.NewServer(app)
		defer srv.Close()
		cfg.APIURL = srv.URL
		cfg.SelfBaseURL = srv.URL

		token, resp, body := performOIDCLogin(t, srv.URL, "")
		if resp.StatusCode != http.StatusFound || token == "" {
			t.Fatalf("OIDC login failed: status=%d body=%s", resp.StatusCode, body)
		}

		// Mint WS ticket on control surface, then make no further HTTP requests.
		ticket := mintWSTicket(t, srv.URL, token, "control")
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws?ticket=" + ticket
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial control ws: %v", err)
		}
		defer conn.Close()

		if f, err := readFrame(conn, 2*time.Second); err != nil || f.Type != "hello" {
			t.Fatalf("expected hello frame, got %+v err=%v", f, err)
		}

		// Subscribe to org-wide activity_list over the socket.
		if err := conn.WriteJSON(map[string]any{
			"type":          "sync",
			"activity_list": map[string]any{"period": "7d", "query": "", "background": true, "limit": 50},
		}); err != nil {
			t.Fatalf("send sync: %v", err)
		}

		sawInitialList := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			f, err := readFrame(conn, time.Until(deadline))
			if err != nil {
				t.Fatalf("waiting for initial activity_list: %v", err)
			}
			if f.Type == "activity_list" {
				sawInitialList = true
				break
			}
		}
		if !sawInitialList {
			t.Fatal("did not receive initial activity_list frame")
		}

		// Demote Alice in the IdP without issuing any HTTP requests to Guild.
		demoted := profile
		demoted.Roles = []string{}
		oidcSrv.SetProfile(demoted)

		// Periodic WS revalidation must trigger IdP recheck -> DB role update -> activity_list_unavailable.
		sawUnavailable := false
		waitUntil := time.Now().Add(6 * time.Second)
		for time.Now().Before(waitUntil) {
			f, err := readFrame(conn, time.Until(waitUntil))
			if err != nil {
				t.Fatalf("waiting for activity_list_unavailable after IdP demotion: %v", err)
			}
			if f.Type == "activity_list_unavailable" {
				sawUnavailable = true
				break
			}
		}
		if !sawUnavailable {
			t.Fatal("expected activity_list_unavailable after IdP admin demotion")
		}

		var role string
		if err := pool.QueryRow(ctx, `SELECT role FROM users WHERE email = 'alice@example.com'`).Scan(&role); err != nil {
			t.Fatalf("query alice role: %v", err)
		}
		if role != "member" {
			t.Fatalf("expected users.role=member after IdP recheck, got %q", role)
		}
	})

	t.Run("oidc revocation discovered via socket-only activity", func(t *testing.T) {
		pool, connStr := testutil.NewTestDB(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
			t.Fatalf("ApplyAllMigrations: %v", err)
		}

		oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
			Subject:       "kc-ws-revoke-bob",
			Email:         "bob@example.com",
			EmailVerified: true,
			Name:          "Bob Example",
			Roles:         []string{},
			Groups:        []string{"/engineering"},
		})
		defer oidcSrv.Close()

		natsBus, _ := bustest.Start(t)
		t.Cleanup(db.BindBus(pool, natsBus))
		notifyHub := db.NewNotifyHub(ctx, natsBus, nil)
		defer notifyHub.Close()

		masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
		if err != nil {
			t.Fatalf("MasterKeyBytes: %v", err)
		}
		cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
		cfg.IDPRecheckSeconds = 1

		app := httpapi.NewApp(
			cfg,
			httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
			pool,
			s3.NewMemoryStore(),
			masterKey,
			nil,
			httpapi.WithBus(natsBus),
			httpapi.WithNotifyHub(notifyHub),
			httpapi.WithWSRevalidateInterval(100*time.Millisecond),
		)
		if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
			t.Fatalf("EnsureDefaultOrg: %v", err)
		}
		if err := app.Start(ctx); err != nil {
			t.Fatalf("app.Start: %v", err)
		}
		defer app.Close(context.Background())

		srv := httptest.NewServer(app)
		defer srv.Close()
		cfg.APIURL = srv.URL
		cfg.SelfBaseURL = srv.URL

		token, resp, body := performOIDCLogin(t, srv.URL, "")
		if resp.StatusCode != http.StatusFound || token == "" {
			t.Fatalf("OIDC login failed: status=%d body=%s", resp.StatusCode, body)
		}

		ticket := mintWSTicket(t, srv.URL, token, "guild")
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws?ticket=" + ticket
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial member ws: %v", err)
		}
		defer conn.Close()

		if f, err := readFrame(conn, 2*time.Second); err != nil || f.Type != "hello" {
			t.Fatalf("expected hello frame, got %+v err=%v", f, err)
		}

		// Revoke Bob's refresh token at the IdP without issuing any HTTP requests to Guild.
		oidcSrv.SetRefuseRefreshGrant(true)

		// Periodic WS revalidation must trigger IdP recheck -> invalid_grant -> revoke session -> auth_required + close.
		sawAuthRequired := false
		waitUntil := time.Now().Add(6 * time.Second)
		for time.Now().Before(waitUntil) {
			f, err := readFrame(conn, time.Until(waitUntil))
			if err != nil {
				t.Fatalf("waiting for auth_required after IdP revocation: %v", err)
			}
			if f.Type == "auth_required" {
				if f.Reason != "session_revoked" {
					t.Fatalf("expected auth_required reason=session_revoked, got %q", f.Reason)
				}
				sawAuthRequired = true
				break
			}
		}
		if !sawAuthRequired {
			t.Fatal("expected auth_required frame after IdP revocation")
		}

		// Socket must close immediately after auth_required.
		if _, err := readFrame(conn, 2*time.Second); err == nil {
			t.Fatal("expected websocket to close immediately after auth_required")
		}

		var activeSessions int
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM sessions s
			 JOIN users u ON u.id = s.user_id
			 WHERE u.email = 'bob@example.com' AND s.revoked_at IS NULL AND s.auth_generation = u.auth_generation`,
		).Scan(&activeSessions); err != nil {
			t.Fatalf("query active sessions: %v", err)
		}
		if activeSessions != 0 {
			t.Fatalf("expected 0 active sessions for revoked user, got %d", activeSessions)
		}
	})
}
