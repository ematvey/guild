package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestMultiReplicaAppTicketAndMachineDispatcherRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pool, _ := testutil.NewTestDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, logger))

	busA, natsURL := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, busA))

	busB, err := bus.Connect(ctx, natsURL, logger)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	nhA := db.NewNotifyHub(ctx, busA, logger)
	t.Cleanup(nhA.Close)
	nhB := db.NewNotifyHub(ctx, busB, logger)
	t.Cleanup(nhB.Close)

	masterKey := make([]byte, 32)
	cfg := &config.Config{
		DevMode:   true,
		OrgName:   "Example Org",
		JWTSecret: "multi-replica-shared-jwt-secret",
	}

	appA := httpapi.NewApp(cfg, httpapi.BuildInfo{}, pool, s3.NewMemoryStore(), masterKey, logger,
		httpapi.WithBus(busA), httpapi.WithNotifyHub(nhA))
	t.Cleanup(func() { appA.Close(context.Background()) })
	require.NoError(t, appA.Start(ctx))

	appB := httpapi.NewApp(cfg, httpapi.BuildInfo{}, pool, s3.NewMemoryStore(), masterKey, logger,
		httpapi.WithBus(busB), httpapi.WithNotifyHub(nhB))
	t.Cleanup(func() { appB.Close(context.Background()) })
	require.NoError(t, appB.Start(ctx))

	srvA := httptest.NewServer(appA)
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(appB)
	t.Cleanup(srvB.Close)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO orgs(id, name) VALUES($1, 'Example Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id, org_id, email, password_hash, role) VALUES($1, $2, 'alice@example.com', 'fixture', 'member')`, aliceID, orgID)
	require.NoError(t, err)

	sessionToken, err := appA.Auth.Store().CreateSessionForCredential(ctx, aliceID, 0)
	require.NoError(t, err)

	// Mint WS ticket on Pod A via HTTP API.
	mintReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srvA.URL+"/api/v1/ws/ticket", nil)
	require.NoError(t, err)
	mintReq.Header.Set("Authorization", "Bearer "+sessionToken)
	mintRes, err := srvA.Client().Do(mintReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, mintRes.StatusCode)
	var ticketResp struct {
		Ticket string `json:"ticket"`
	}
	require.NoError(t, json.NewDecoder(mintRes.Body).Decode(&ticketResp))
	require.NoError(t, mintRes.Body.Close())
	require.True(t, strings.HasPrefix(ticketResp.Ticket, "gst_"))

	// Upgrade paired Machine WebSocket on Pod B using the ticket minted on Pod A!
	wsURLB := "ws" + strings.TrimPrefix(srvB.URL, "http") + "/api/v1/ws?ticket=" + ticketResp.Ticket + "&machine_id=mach-app-1&label=WORKSTATION-B"
	conn, _, err := websocket.DefaultDialer.Dial(wsURLB, nil)
	require.NoError(t, err)
	defer conn.Close()

	_, rawHello, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(rawHello), `"type":"hello"`)

	// Replay the same ticket on Pod A -> must be rejected with 401!
	require.NoError(t, busB.Flush(ctx))
	require.NoError(t, busA.Flush(ctx))
	wsURLA := "ws" + strings.TrimPrefix(srvA.URL, "http") + "/api/v1/ws?ticket=" + ticketResp.Ticket
	_, replayResp, dialErr := websocket.DefaultDialer.Dial(wsURLA, nil)
	require.Error(t, dialErr)
	require.NotNil(t, replayResp)
	require.Equal(t, http.StatusUnauthorized, replayResp.StatusCode)

	// Pod A sees the machine connected on Pod B as online!
	require.Eventually(t, func() bool {
		return appA.LiveHub.MachineOnline("mach-app-1") && appA.LiveHub.MachineLabel("mach-app-1") == "WORKSTATION-B"
	}, 3*time.Second, 10*time.Millisecond)

	var displaced atomic.Bool
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
				Op        string `json:"op"`
				ChatID    string `json:"chat_id"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}
			if json.Unmarshal(data, &frame) != nil {
				continue
			}
			switch frame.Type {
			case "tool_dispatch":
				reply, _ := json.Marshal(map[string]any{
					"type":     "tool_result",
					"chat_id":  frame.ChatID,
					"call_id":  frame.CallID,
					"content":  "ok:" + frame.Name + ":" + frame.Arguments,
					"is_error": false,
				})
				_ = conn.WriteMessage(websocket.TextMessage, reply)
			case "machine_request":
				reply, _ := json.Marshal(map[string]any{
					"type":       "machine_response",
					"request_id": frame.RequestID,
					"ok":         true,
					"payload":    map[string]any{"home": "/home/user"},
				})
				_ = conn.WriteMessage(websocket.TextMessage, reply)
			case "displaced":
				displaced.Store(true)
				return
			}
		}
	}()

	// Pod A dispatches tool_dispatch via machines.Dispatcher -> routes over NATS to Pod B's Dispatcher.DispatchLocal -> WS -> back!
	aliceCtx := auth.WithUser(ctx, &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"})
	out, err := appA.Dispatcher.Dispatch(aliceCtx, machines.ToolDispatchRequest{
		MachineID: "mach-app-1",
		OrgID:     orgID,
		ChatID:    crypto.UUIDv7(),
		Tool:      "project_read",
		Args:      map[string]any{"path": "README.md"},
		Workdir:   "/home/user/repo",
		Timeout:   5 * time.Second,
	})
	require.NoError(t, err)
	require.False(t, out.IsError)
	require.Equal(t, `ok:project_read:{"path":"README.md"}`, out.Content)

	// Pod A sends MachineRequest via machines.Dispatcher -> routes over NATS to Pod B -> WS -> back!
	homeRaw, err := appA.Dispatcher.MachineRequest(aliceCtx, "mach-app-1", orgID, "fs_home", nil, 5*time.Second)
	require.NoError(t, err)
	require.Contains(t, string(homeRaw), `"/home/user"`)

	// DELETE /api/v1/machines/mach-app-1 on Pod A displaces the WS on Pod B!
	delReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, srvA.URL+"/api/v1/machines/mach-app-1", nil)
	require.NoError(t, err)
	delReq.Header.Set("Authorization", "Bearer "+sessionToken)
	delRes, err := srvA.Client().Do(delReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, delRes.StatusCode)
	require.NoError(t, delRes.Body.Close())

	select {
	case <-loopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("expected machine WS on Pod B to be displaced by DELETE on Pod A")
	}
	require.True(t, displaced.Load())

	require.Eventually(t, func() bool {
		return !appA.LiveHub.MachineOnline("mach-app-1") && !appB.LiveHub.MachineOnline("mach-app-1")
	}, 3*time.Second, 10*time.Millisecond)
}
