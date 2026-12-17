package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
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

	natsBus, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, natsBus))
	notifyHub := db.NewNotifyHub(ctx, natsBus, nil)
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
		httpapi.WithBus(natsBus),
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

func TestMachineDisconnectReplacementSurvivesOldSocketClose(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-disconnect-scope-test",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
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
	cfg.AllowShellTools = true

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithBus(natsBus),
		httpapi.WithNotifyHub(notifyHub),
	)
	if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	defer app.Close(context.Background())

	machineID := "WORKSTATION-A"

	// Gate the first OnMachineDisconnected callback (from the displaced old socket) so we
	// deterministically execute it AFTER a tool has already been dispatched on the replacement socket.
	origOnDisconnect := app.LiveHub.OnMachineDisconnected
	var firstDisconnectOnce sync.Once
	var releaseOldOnce sync.Once
	oldDisconnectingCh := make(chan string, 1)
	releaseOldDisconnect := make(chan struct{})
	oldDisconnectedCh := make(chan string, 1)
	defer releaseOldOnce.Do(func() { close(releaseOldDisconnect) })

	app.LiveHub.OnMachineDisconnected = func(mID, connID string) {
		if mID == machineID {
			isFirst := false
			firstDisconnectOnce.Do(func() { isFirst = true })
			if isFirst {
				oldDisconnectingCh <- connID
				<-releaseOldDisconnect
				if origOnDisconnect != nil {
					origOnDisconnect(mID, connID)
				}
				oldDisconnectedCh <- connID
				return
			}
		}
		if origOnDisconnect != nil {
			origOnDisconnect(mID, connID)
		}
	}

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

	st, machineResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/machines", token, map[string]any{
		"machine_id": machineID,
		"label":      "Alice Workstation",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/machines failed: %d %v", st, machineResp)
	}

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	dialMachine := func() *websocket.Conn {
		t.Helper()
		st, ticket := doJSON(t, http.MethodPost, srv.URL+"/api/v1/ws/ticket", token, nil)
		if st != http.StatusOK {
			t.Fatalf("POST /ws/ticket failed: %d %v", st, ticket)
		}
		conn, _, err := websocket.DefaultDialer.Dial(
			wsBase+"/api/v1/ws?ticket="+ticket["ticket"].(string)+"&machine_id="+machineID+"&machine_name=Alice+Workstation",
			nil,
		)
		if err != nil {
			t.Fatalf("dial machine ws: %v", err)
		}
		return conn
	}

	startReader := func(conn *websocket.Conn) (helloCh chan struct{}, dispatchCh chan map[string]any, displacedCh chan struct{}, doneCh chan struct{}) {
		helloCh = make(chan struct{}, 1)
		dispatchCh = make(chan map[string]any, 4)
		displacedCh = make(chan struct{}, 1)
		doneCh = make(chan struct{})
		go func() {
			defer close(doneCh)
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var f map[string]any
				if json.Unmarshal(raw, &f) != nil {
					continue
				}
				switch f["type"] {
				case "hello":
					select {
					case helloCh <- struct{}{}:
					default:
					}
				case "tool_dispatch":
					dispatchCh <- f
				case "displaced":
					select {
					case displacedCh <- struct{}{}:
					default:
					}
				}
			}
		}()
		return helloCh, dispatchCh, displacedCh, doneCh
	}

	// 1. Connect Machine socket #1 and dispatch an in-flight tool on it.
	ws1 := dialMachine()
	defer ws1.Close()
	ws1Hello, ws1Dispatch, ws1Displaced, ws1Done := startReader(ws1)

	select {
	case <-ws1Hello:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hello on machine socket #1")
	}
	waitForCondition(t, 3*time.Second, "machine online", func() bool {
		return app.LiveHub.MachineOnline(machineID)
	})

	type dispatchResult struct {
		out *machines.ToolDispatchOutcome
		err error
	}
	oldResultCh := make(chan dispatchResult, 1)
	go func() {
		out, err := app.Dispatcher.Dispatch(context.Background(), machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     orgID,
			ChatID:    crypto.UUIDv7(),
			Tool:      "execute",
			Args:      map[string]any{"command": "echo old"},
			Workdir:   "/home/user/demo",
			Timeout:   5 * time.Second,
		})
		oldResultCh <- dispatchResult{out: out, err: err}
	}()

	select {
	case <-ws1Dispatch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool_dispatch on machine socket #1")
	}

	// 2. Connect replacement Machine socket #2 for the same machine_id.
	// RegisterMachine installs socket #2 and displaces socket #1.
	ws2 := dialMachine()
	defer ws2.Close()
	ws2Hello, ws2Dispatch, _, ws2Done := startReader(ws2)

	select {
	case <-ws2Hello:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hello on replacement machine socket #2")
	}
	select {
	case <-ws1Displaced:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for displaced frame on machine socket #1")
	}
	_ = ws1.Close()

	// Wait until socket #1's UnregisterMachine has entered OnMachineDisconnected (paused before FailConnection).
	select {
	case conn1ID := <-oldDisconnectingCh:
		if conn1ID == "" {
			t.Fatal("expected non-empty connID for displaced machine socket #1")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for machine socket #1 to enter OnMachineDisconnected")
	}

	// 3. Dispatch a tool call on replacement socket #2 while socket #1's disconnect callback is pending.
	chat2ID := crypto.UUIDv7()
	newResultCh := make(chan dispatchResult, 1)
	go func() {
		out, err := app.Dispatcher.Dispatch(context.Background(), machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     orgID,
			ChatID:    chat2ID,
			Tool:      "execute",
			Args:      map[string]any{"command": "echo replacement"},
			Workdir:   "/home/user/demo",
			Timeout:   5 * time.Second,
		})
		newResultCh <- dispatchResult{out: out, err: err}
	}()

	var dispatch2 map[string]any
	select {
	case dispatch2 = <-ws2Dispatch:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool_dispatch on replacement machine socket #2")
	}
	call2ID, _ := dispatch2["call_id"].(string)
	if call2ID == "" {
		t.Fatalf("replacement tool_dispatch missing call_id: %+v", dispatch2)
	}

	// 4. Release socket #1's UnregisterMachine / OnMachineDisconnected callback.
	releaseOldOnce.Do(func() { close(releaseOldDisconnect) })
	select {
	case <-oldDisconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for socket #1 OnMachineDisconnected to finish")
	}

	// Socket #1's in-flight request must fail with ErrMachineOffline.
	select {
	case res := <-oldResultCh:
		if !errors.Is(res.err, machines.ErrMachineOffline) {
			t.Fatalf("socket #1 dispatch err = %v, want ErrMachineOffline", res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for socket #1 dispatch to fail")
	}

	// Socket #2's in-flight request must NOT have failed; reply from socket #2 and verify success.
	select {
	case res := <-newResultCh:
		t.Fatalf("replacement socket #2 dispatch failed prematurely after old socket closed: out=%+v err=%v", res.out, res.err)
	default:
	}

	replyFrame, err := json.Marshal(map[string]any{
		"type":     "tool_result",
		"chat_id":  chat2ID,
		"call_id":  call2ID,
		"content":  "replacement-ok",
		"is_error": false,
	})
	if err != nil {
		t.Fatalf("marshal tool_result: %v", err)
	}
	if err := ws2.WriteMessage(websocket.TextMessage, replyFrame); err != nil {
		t.Fatalf("write tool_result on replacement socket #2: %v", err)
	}

	select {
	case res := <-newResultCh:
		if res.err != nil {
			t.Fatalf("replacement socket #2 dispatch err = %v, want nil", res.err)
		}
		if res.out == nil || res.out.IsError || res.out.Content != "replacement-ok" {
			t.Fatalf("replacement socket #2 dispatch outcome = %+v, want content=replacement-ok", res.out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replacement socket #2 dispatch to succeed")
	}

	_ = ws2.Close()
	<-ws1Done
	<-ws2Done
}
