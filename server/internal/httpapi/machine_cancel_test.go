package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/httpapi"
	"guild.dev/server/internal/machines"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
)

func TestMachineToolCancelOverWebSocket(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-cancel-test",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	cfg.AllowShellTools = true

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithNotifyHub(notifyHub),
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
	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /auth/me failed: %d %v", st, me)
	}
	orgID := me["org_id"].(string)

	machineID := "WORKSTATION-A"
	st, machineResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/machines", token, map[string]any{
		"machine_id": machineID,
		"label":      "Alice Workstation",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/machines failed: %d %v", st, machineResp)
	}

	st, mTicket := doJSON(t, http.MethodPost, srv.URL+"/api/v1/ws/ticket", token, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /ws/ticket failed: %d %v", st, mTicket)
	}
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	machineWS, _, err := websocket.DefaultDialer.Dial(
		wsBase+"/api/v1/ws?ticket="+mTicket["ticket"].(string)+"&machine_id="+machineID+"&machine_name=Alice+Workstation",
		nil,
	)
	if err != nil {
		t.Fatalf("dial machine ws: %v", err)
	}
	defer machineWS.Close()

	dispatchedCh := make(chan map[string]any, 4)
	cancelCh := make(chan map[string]any, 4)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			_, raw, err := machineWS.ReadMessage()
			if err != nil {
				return
			}
			var f map[string]any
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			switch f["type"] {
			case "tool_dispatch":
				// Hold the tool in-flight without sending tool_result.
				dispatchedCh <- f
			case "tool_cancel":
				cancelCh <- f
			case "machine_request":
				reqID, _ := f["request_id"].(string)
				respFrame, _ := json.Marshal(map[string]any{
					"type":       "machine_response",
					"request_id": reqID,
					"ok":         true,
					"payload":    map[string]any{"ok": true},
				})
				_ = machineWS.WriteMessage(websocket.TextMessage, respFrame)
			}
		}
	}()

	waitForCondition(t, 3*time.Second, "machine online", func() bool {
		return app.LiveHub.MachineOnline(machineID)
	})

	// (a) Cancel caller context -> Machine WebSocket receives correlated tool_cancel frame.
	t.Run("caller context cancellation sends tool_cancel frame", func(t *testing.T) {
		callCtx, callCancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := app.Dispatcher.Dispatch(callCtx, machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    crypto.UUIDv7(),
				Tool:      "execute",
				Args:      map[string]any{"command": "sleep 60"},
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			errCh <- err
		}()

		var dispatchFrame map[string]any
		select {
		case dispatchFrame = <-dispatchedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for tool_dispatch frame on Machine WebSocket")
		}
		callID, _ := dispatchFrame["call_id"].(string)
		if callID == "" {
			t.Fatalf("tool_dispatch frame missing call_id: %+v", dispatchFrame)
		}

		callCancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled from Dispatch, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Dispatch to return after cancel")
		}

		select {
		case cancelFrame := <-cancelCh:
			if cancelFrame["type"] != "tool_cancel" {
				t.Fatalf("expected type=tool_cancel, got %+v", cancelFrame)
			}
			if gotCallID, _ := cancelFrame["call_id"].(string); gotCallID != callID {
				t.Fatalf("tool_cancel call_id = %q, want %q (frame=%+v)", gotCallID, callID, cancelFrame)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for tool_cancel frame on Machine WebSocket")
		}
	})

	// (b) Short dispatch timeout -> Machine WebSocket receives correlated tool_cancel frame.
	t.Run("dispatch timeout sends tool_cancel frame", func(t *testing.T) {
		_, err := app.Dispatcher.Dispatch(context.Background(), machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     orgID,
			ChatID:    crypto.UUIDv7(),
			Tool:      "execute",
			Args:      map[string]any{"command": "sleep 60"},
			Workdir:   "/home/user/demo",
			Timeout:   80 * time.Millisecond,
		})
		if !errors.Is(err, machines.ErrMachineTimeout) {
			t.Fatalf("expected ErrMachineTimeout from Dispatch, got %v", err)
		}

		var dispatchFrame map[string]any
		select {
		case dispatchFrame = <-dispatchedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for tool_dispatch frame on Machine WebSocket")
		}
		callID, _ := dispatchFrame["call_id"].(string)
		if callID == "" {
			t.Fatalf("tool_dispatch frame missing call_id: %+v", dispatchFrame)
		}

		select {
		case cancelFrame := <-cancelCh:
			if cancelFrame["type"] != "tool_cancel" {
				t.Fatalf("expected type=tool_cancel, got %+v", cancelFrame)
			}
			if gotCallID, _ := cancelFrame["call_id"].(string); gotCallID != callID {
				t.Fatalf("tool_cancel call_id = %q, want %q (frame=%+v)", gotCallID, callID, cancelFrame)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for tool_cancel frame on Machine WebSocket after timeout")
		}
	})

	_ = machineWS.Close()
	<-readerDone
}
