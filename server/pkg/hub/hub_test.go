package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWebSocketLimitRejectsAndLogsSafely(t *testing.T) {
	user := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: crypto.UUIDv7(),
		Email: "alice@example.com",
		Role:  "member",
	}
	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	for i := 0; i < hub.MaxSocketsPerUser; i++ {
		m := &hub.LiveMember{
			ConnID: crypto.UUIDv7(),
			UserID: user.ID,
			OrgID:  user.OrgID,
			Sink:   hub.NewSocketSink("work", nil),
		}
		m.SetUser(user)
		require.True(t, liveHub.RegisterMember(m))
	}

	var logs syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	tickets := hub.NewTicketStore("test-secret", nil)
	t.Cleanup(tickets.Close)

	handler := hub.NewHandler(liveHub, tickets, nil, nil, logger)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws?ticket="

	dial := func(ticket, extraQuery string) (*websocket.Conn, hub.ServerFrame) {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial(wsURL+url.QueryEscape(ticket)+extraQuery, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
		_, raw, err := conn.ReadMessage()
		require.NoError(t, err)
		var frame hub.ServerFrame
		require.NoError(t, json.Unmarshal(raw, &frame))
		return conn, frame
	}

	memberTicket := tickets.Mint(hub.TicketIdentity{
		User:      user,
		Surface:   "work",
		ExpiresAt: time.Now().Add(time.Hour).UTC(),
	})
	_, memberFrame := dial(memberTicket, "")
	require.Equal(t, "error", memberFrame.Type)
	require.Equal(t, "too many connections", memberFrame.Message)

	logText := logs.String()
	require.Contains(t, logText, "member websocket rejected: socket limit reached")
	require.Contains(t, logText, "user_id="+user.ID)
	require.Contains(t, logText, "org_id="+user.OrgID)
	require.Contains(t, logText, "surface=work")
	require.Contains(t, logText, "limit="+fmt.Sprint(hub.MaxSocketsPerUser))
	require.NotContains(t, logText, user.Email)
	require.NotContains(t, logText, memberTicket)
	require.NotContains(t, logText, "gst_")
	require.NotContains(t, logText, srv.URL)

	machineTicket := tickets.Mint(hub.TicketIdentity{
		User:      user,
		Surface:   "work",
		ExpiresAt: time.Now().Add(time.Hour).UTC(),
	})
	_, machineFrame := dial(machineTicket, "&machine_id=machine-1&instance_id="+crypto.UUIDv7())
	require.Equal(t, "error", machineFrame.Type)
	require.Equal(t, "socket cap exceeded", machineFrame.Message)

	logText = logs.String()
	require.Contains(t, logText, "machine websocket rejected: socket limit reached")
	require.Contains(t, logText, "machine_id=machine-1")
	require.Contains(t, logText, "surface=work")
	require.NotContains(t, logText, user.Email)
	require.NotContains(t, logText, machineTicket)
	require.NotContains(t, logText, "gst_")
	require.NotContains(t, logText, srv.URL)
}

func fixturePath(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "protocol", "fixtures", name)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture %s not found at %s: %v", name, p, err)
	}
	return p
}

// TestProtocolFixturesRoundTrip verifies our Go ServerFrame, ClientFrame, StreamEvent,
// and ThreadEvent types deserialize and re-serialize every fixture in protocol/fixtures/.
func TestProtocolFixturesRoundTrip(t *testing.T) {
	// 1. socket.ServerFrame.json
	rawServer, err := os.ReadFile(fixturePath(t, "socket.ServerFrame.json"))
	if err != nil {
		t.Fatalf("read ServerFrame fixture: %v", err)
	}
	var rawServerItems []json.RawMessage
	if err := json.Unmarshal(rawServer, &rawServerItems); err != nil {
		t.Fatalf("unmarshal ServerFrame array: %v", err)
	}
	for i, item := range rawServerItems {
		var frame hub.ServerFrame
		if err := json.Unmarshal(item, &frame); err != nil {
			t.Fatalf("ServerFrame[%d] unmarshal failed: %v\nraw=%s", i, err, string(item))
		}
		if frame.Type == "" {
			t.Fatalf("ServerFrame[%d] missing type", i)
		}
		if _, classified := hub.DeferredUntilSync[frame.Type]; !classified {
			t.Fatalf("ServerFrame type %q missing from DeferredUntilSync map", frame.Type)
		}
		reEncoded, err := hub.SerializeServerFrame(frame)
		if err != nil {
			t.Fatalf("ServerFrame[%d] (%s) marshal failed: %v", i, frame.Type, err)
		}
		var origMap, gotMap map[string]any
		_ = json.Unmarshal(item, &origMap)
		_ = json.Unmarshal(reEncoded, &gotMap)
		if gotMap["type"] != origMap["type"] {
			t.Fatalf("ServerFrame[%d] type mismatch: got %v want %v", i, gotMap["type"], origMap["type"])
		}
		for k := range origMap {
			if _, ok := gotMap[k]; !ok {
				t.Fatalf("ServerFrame[%d] (%s) dropped key %q after round-trip:\norig=%s\ngot=%s",
					i, frame.Type, k, string(item), string(reEncoded))
			}
		}
	}

	// 2. socket.ClientFrame.json
	rawClient, err := os.ReadFile(fixturePath(t, "socket.ClientFrame.json"))
	if err != nil {
		t.Fatalf("read ClientFrame fixture: %v", err)
	}
	var rawClientItems []json.RawMessage
	if err := json.Unmarshal(rawClient, &rawClientItems); err != nil {
		t.Fatalf("unmarshal ClientFrame array: %v", err)
	}
	for i, item := range rawClientItems {
		cf, err := hub.ParseClientFrame(item)
		if err != nil {
			t.Fatalf("ClientFrame[%d] ParseClientFrame failed: %v\nraw=%s", i, err, string(item))
		}
		reEncoded, err := json.Marshal(cf)
		if err != nil {
			t.Fatalf("ClientFrame[%d] marshal failed: %v", i, err)
		}
		var origMap, gotMap map[string]any
		_ = json.Unmarshal(item, &origMap)
		_ = json.Unmarshal(reEncoded, &gotMap)
		if gotMap["type"] != origMap["type"] {
			t.Fatalf("ClientFrame[%d] type mismatch: %v vs %v", i, gotMap["type"], origMap["type"])
		}
	}

	// 3. socket.StreamEvent.json
	rawStream, err := os.ReadFile(fixturePath(t, "socket.StreamEvent.json"))
	if err != nil {
		t.Fatalf("read StreamEvent fixture: %v", err)
	}
	var rawStreamItems []json.RawMessage
	if err := json.Unmarshal(rawStream, &rawStreamItems); err != nil {
		t.Fatalf("unmarshal StreamEvent array: %v", err)
	}
	for i, item := range rawStreamItems {
		var ev hub.StreamEvent
		if err := json.Unmarshal(item, &ev); err != nil {
			t.Fatalf("StreamEvent[%d] unmarshal failed: %v", i, err)
		}
		reEncoded, err := json.Marshal(ev)
		if err != nil {
			t.Fatalf("StreamEvent[%d] marshal failed: %v", i, err)
		}
		var origMap, gotMap map[string]any
		_ = json.Unmarshal(item, &origMap)
		_ = json.Unmarshal(reEncoded, &gotMap)
		if !reflect.DeepEqual(origMap, gotMap) {
			t.Fatalf("StreamEvent[%d] round-trip mismatch:\norig=%s\ngot=%s", i, string(item), string(reEncoded))
		}
	}

	// 4. rest.ThreadEvent.json
	rawThreadEv, err := os.ReadFile(fixturePath(t, "rest.ThreadEvent.json"))
	if err != nil {
		t.Fatalf("read ThreadEvent fixture: %v", err)
	}
	var evItems []json.RawMessage
	if err := json.Unmarshal(rawThreadEv, &evItems); err != nil {
		t.Fatalf("unmarshal ThreadEvent array: %v", err)
	}
	for i, item := range evItems {
		row := threads.ThreadEventRow{
			ID:        crypto.UUIDv7(),
			ChatID:    crypto.UUIDv7(),
			Seq:       int64(i + 1),
			Event:     item,
			CreatedAt: "2026-10-28T09:01:00Z",
		}
		b, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("ThreadEventRow[%d] marshal failed: %v", i, err)
		}
		var decoded threads.ThreadEventRow
		if err := json.Unmarshal(b, &decoded); err != nil {
			t.Fatalf("ThreadEventRow[%d] unmarshal failed: %v", i, err)
		}
		if decoded.Seq != row.Seq || len(decoded.Event) == 0 {
			t.Fatalf("ThreadEventRow[%d] round-trip corrupted", i)
		}
	}
}

// TestSocketGateDeferredUntilSync verifies that live frames marked DEFERRED_UNTIL_SYNC
// are held during sync_begin..sync_done and flushed in order immediately after sync_done.
func TestSocketGateDeferredUntilSync(t *testing.T) {
	var gate hub.SocketGate
	chatID := crypto.UUIDv7()

	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputSyncStart}); len(out) != 0 {
		t.Fatalf("sync_start should emit nothing, got %d", len(out))
	}
	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputSyncMessage, Frame: hub.ServerFrame{Type: "sync_begin", ChatID: chatID}}); len(out) != 1 || out[0].Type != "sync_begin" {
		t.Fatalf("expected sync_begin immediately, got %+v", out)
	}

	// Live frames marked DEFERRED_UNTIL_SYNC must be held while bracket is open.
	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputMessage, Frame: hub.ServerFrame{Type: "live_frame", ChatID: chatID}}); len(out) != 0 {
		t.Fatalf("expected live_frame deferred during sync, got %+v", out)
	}
	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputMessage, Frame: hub.ServerFrame{Type: "chat_status", ChatID: chatID, Generating: hub.BoolPtr(true)}}); len(out) != 0 {
		t.Fatalf("expected chat_status deferred during sync, got %+v", out)
	}
	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputMessage, Frame: hub.ContextUsageFrame(chatID, nil, nil, nil, nil)}); len(out) != 0 {
		t.Fatalf("expected context_usage deferred during sync, got %+v", out)
	}

	// Non-deferred frame passes through immediately.
	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputMessage, Frame: hub.ServerFrame{Type: "pong"}}); len(out) != 1 || out[0].Type != "pong" {
		t.Fatalf("expected pong immediately, got %+v", out)
	}

	// Bracket's thread_state passes through immediately.
	if out := gate.Push(hub.SocketOutput{Kind: hub.OutputSyncMessage, Frame: hub.ServerFrame{Type: "thread_state", ChatID: chatID}}); len(out) != 1 || out[0].Type != "thread_state" {
		t.Fatalf("expected thread_state immediately, got %+v", out)
	}

	// sync_done closes bracket and flushes deferred frames in exact FIFO order!
	flushed := gate.Push(hub.SocketOutput{Kind: hub.OutputSyncMessage, Frame: hub.ServerFrame{Type: "sync_done", ChatID: chatID}})
	want := []string{"sync_done", "live_frame", "chat_status", "context_usage"}
	if len(flushed) != len(want) {
		t.Fatalf("expected %d frames after sync_done, got %d: %+v", len(want), len(flushed), flushed)
	}
	for i, w := range want {
		if flushed[i].Type != w {
			t.Fatalf("flushed[%d].Type = %q, want %q", i, flushed[i].Type, w)
		}
	}
}

// TestWebSocketSyncReconnectAndMachineDisplacement runs end-to-end WebSockets over httptest
// backed by real PostgreSQL + db.NotifyHub.
func TestWebSocketSyncReconnectAndMachineDisplacement(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member'), ($3, $2, 'bob@example.com', '', 'member')`,
		aliceID, orgID, bobID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)
	tickets := hub.NewTicketStore("test-ws-secret", b)
	t.Cleanup(tickets.Close)
	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{
		OrgIdentity: func(_ context.Context, _ string) (*org.Identity, error) {
			return &org.Identity{Name: "Example Org", Telemetry: true, RemoteImages: "auto"}, nil
		},
		ServerVersion: "0.8.0-test",
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	wsHandler := hub.NewHandler(liveHub, tickets, feed, store, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	}
	wsHandler.RegisterRoutes(mux, requireUser)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mintTicket := func() string {
		resp, err := http.Post(srv.URL+"/api/v1/ws/ticket", "application/json", nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("mint ticket failed: err=%v resp=%v", err, resp)
		}
		defer resp.Body.Close()
		var body struct {
			Ticket string `json:"ticket"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if !strings.HasPrefix(body.Ticket, "gst_") {
			t.Fatalf("unexpected ticket format: %q", body.Ticket)
		}
		return body.Ticket
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"
	readFrame := func(conn *websocket.Conn) hub.ServerFrame {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws frame: %v", err)
		}
		var f hub.ServerFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("decode ws frame: %v raw=%s", err, string(raw))
		}
		return f
	}

	chat, _ := store.CreateChat(ctx, orgID, alice.ID, nil, nil)
	_, _, _ = store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": "hello ws", "attachments": []any{},
	})

	// 1. Mint ticket, connect, verify ticket cannot be replayed.
	t1 := mintTicket()
	conn1, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+t1, nil)
	if err != nil {
		t.Fatalf("dial ws #1: %v", err)
	}
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+t1, nil); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected replayed ticket to fail 401, got err=%v resp=%v", err, resp)
	}

	if f := readFrame(conn1); f.Type != "hello" {
		t.Fatalf("expected hello, got %+v", f)
	}

	// Send sync for chat -> verify sync_begin .. thread_state .. sync_done bracket.
	if err := conn1.WriteJSON(map[string]any{"type": "sync", "chat_id": chat.ID}); err != nil {
		t.Fatalf("write sync: %v", err)
	}
	var sawBegin, sawState, sawDone bool
	for !sawDone {
		f := readFrame(conn1)
		switch f.Type {
		case "sync_begin":
			sawBegin = true
		case "thread_state":
			if !sawBegin {
				t.Fatal("thread_state arrived before sync_begin")
			}
			sawState = true
			if len(f.Events) != 1 {
				t.Fatalf("expected 1 event in thread_state, got %d", len(f.Events))
			}
		case "sync_done":
			sawDone = true
		}
	}
	if !sawBegin || !sawState || !sawDone {
		t.Fatalf("incomplete sync bracket: begin=%v state=%v done=%v", sawBegin, sawState, sawDone)
	}

	// Trigger live PG NOTIFY via AppendEvent -> client receives live thread_state update.
	_, _, _ = store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "assistant_message", map[string]any{
		"type": "assistant_message", "turn": 1, "step": 0,
		"blocks": []map[string]any{{"type": "text", "text": "live push reply"}},
		"usage":  map[string]any{}, "model": "gpt-5",
	})
	gotLive := false
	for i := 0; i < 6 && !gotLive; i++ {
		f := readFrame(conn1)
		if f.Type == "thread_state" && len(f.Events) == 2 {
			gotLive = true
		}
	}
	if !gotLive {
		t.Fatal("did not receive live thread_state update after PG NOTIFY")
	}

	// Disconnect and reconnect with a new ticket -> fresh sync works cleanly.
	_ = conn1.Close()
	t2 := mintTicket()
	conn2, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+t2, nil)
	if err != nil {
		t.Fatalf("dial ws reconnect: %v", err)
	}
	defer conn2.Close()
	if f := readFrame(conn2); f.Type != "hello" {
		t.Fatalf("reconnect expected hello, got %+v", f)
	}

	// 2. Machine socket registration, MachineLink RPC round-trip, and duplicate displacement.
	mTicket1 := mintTicket()
	mConn1, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+mTicket1+"&machine_id=mach-1&machine_name=WORKSTATION-A&instance_id="+crypto.UUIDv7(), nil)
	if err != nil {
		t.Fatalf("dial machine #1: %v", err)
	}
	defer mConn1.Close()
	if f := readFrame(mConn1); f.Type != "hello" {
		t.Fatalf("machine expected hello, got %+v", f)
	}
	if !liveHub.MachineOnline("mach-1") {
		t.Fatal("expected mach-1 to be online")
	}

	// Dispatch MachineRequest from server and answer from machine socket.
	rpcDone := make(chan json.RawMessage, 1)
	go func() {
		res, err := liveHub.MachineRequest(ctx, "mach-1", orgID, "fs_home", nil, 3*time.Second)
		if err != nil {
			t.Errorf("MachineRequest failed: %v", err)
			return
		}
		rpcDone <- res
	}()
	reqFrame := readFrame(mConn1)
	if reqFrame.Type != "machine_request" || reqFrame.Op != "fs_home" {
		t.Fatalf("expected machine_request fs_home, got %+v", reqFrame)
	}
	_ = mConn1.WriteJSON(map[string]any{
		"type":       "machine_response",
		"request_id": reqFrame.RequestID,
		"ok":         true,
		"payload":    map[string]string{"home": "/home/user"},
	})
	select {
	case res := <-rpcDone:
		if !strings.Contains(string(res), "/home/user") {
			t.Fatalf("unexpected MachineRequest response: %s", string(res))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MachineRequest response")
	}

	// Connect duplicate Machine for mach-1 -> old mConn1 receives displaced frame!
	mTicket2 := mintTicket()
	mConn2, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+mTicket2+"&machine_id=mach-1&machine_name=WORKSTATION-A&instance_id="+crypto.UUIDv7(), nil)
	if err != nil {
		t.Fatalf("dial machine #2: %v", err)
	}
	defer mConn2.Close()
	if f := readFrame(mConn2); f.Type != "hello" {
		t.Fatalf("machine #2 expected hello, got %+v", f)
	}
	if f := readFrame(mConn1); f.Type != "displaced" {
		t.Fatalf("expected old machine socket to receive displaced, got %+v", f)
	}
}

// TestFinding1_LiveBroadcastAuthorization verifies MatchesChat fails closed before sync,
// SyncMember authorizes CaptureThreadState before installing openChatID, and LiveHub
// never broadcasts live_frame deltas to unauthorized or unsynced recipients.
func TestFinding1_LiveBroadcastAuthorization(t *testing.T) {
	// 1. SocketSink.MatchesChat must return false before first sync and after SetView("").
	sink := hub.NewSocketSink("work", nil)
	chatA := crypto.UUIDv7()
	if sink.MatchesChat(chatA) {
		t.Fatal("MatchesChat must return false before first sync")
	}
	sink.SetView("")
	if sink.MatchesChat(chatA) {
		t.Fatal("MatchesChat must return false when viewChatID is empty")
	}
	sink.SetView(chatA)
	if !sink.MatchesChat(chatA) {
		t.Fatal("MatchesChat must return true after syncing chatA")
	}
	if sink.MatchesChat(crypto.UUIDv7()) {
		t.Fatal("MatchesChat must return false for a different chat")
	}

	// 2. End-to-end DB authorization check: Bob trying to sync Alice's chat must be rejected
	// and never receive Alice's live deltas.
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	otherOrgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Org One'), ($2, 'Org Two')`, orgID, otherOrgID); err != nil {
		t.Fatalf("insert orgs: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES
		 ($1, $2, 'alice@example.com', '', 'member'),
		 ($3, $2, 'bob@example.com', '', 'member'),
		 ($4, $2, 'admin@example.com', '', 'admin')`,
		aliceID, orgID, bobID, adminID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bob := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	admin := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)
	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{}, nil)

	aliceChat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat alice: %v", err)
	}
	bobChat, err := store.CreateChat(ctx, orgID, bobID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat bob: %v", err)
	}

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Sink: aliceSink}
	aliceMember.SetUser(alice)
	liveHub.RegisterMember(aliceMember)

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: bobID, OrgID: orgID, Sink: bobSink}
	bobMember.SetUser(bob)
	liveHub.RegisterMember(bobMember)

	adminSink := hub.NewSocketSink("work", nil)
	adminMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: adminID, OrgID: orgID, Sink: adminSink}
	adminMember.SetUser(admin)
	liveHub.RegisterMember(adminMember)

	// Unsynced Alice does NOT receive OnLiveDelta before syncing.
	liveHub.OnLiveDelta(aliceChat.ID, crypto.UUIDv7(), "delta", "before-sync")
	if items, _, _, _, _, _ := aliceSink.Drain(); len(items) != 0 {
		t.Fatalf("unsynced Alice received frames before sync: %+v", items)
	}

	// Bob syncs his own chat, then attempts to sync Alice's foreign chat -> rejected & view cleared to "".
	if err := feed.SyncMember(ctx, bobMember, bob, hub.SyncRequest{ChatID: bobChat.ID}); err != nil {
		t.Fatalf("Bob sync own chat failed: %v", err)
	}
	if !bobSink.MatchesChat(bobChat.ID) {
		t.Fatal("expected Bob to match his own chat after sync")
	}
	if err := feed.SyncMember(ctx, bobMember, bob, hub.SyncRequest{ChatID: aliceChat.ID}); err == nil {
		t.Fatal("expected Bob sync of Alice's foreign chat to fail")
	}
	if view, _ := bobSink.CurrentView(); view != "" {
		t.Fatalf("expected Bob view cleared to empty after rejected foreign sync, got %q", view)
	}
	if bobSink.MatchesChat(aliceChat.ID) {
		t.Fatal("Bob sink must never match Alice's chat after rejected sync")
	}
	// Drain any workspace frames from Bob's syncs.
	bobSink.Drain()

	// Even if a malicious/buggy path manually set Bob's view to Alice's chat, BroadcastLiveFrame must block Bob!
	bobSink.SetView(aliceChat.ID)

	// Alice and Admin sync Alice's chat.
	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: aliceChat.ID}); err != nil {
		t.Fatalf("Alice sync failed: %v", err)
	}
	if err := feed.SyncMember(ctx, adminMember, admin, hub.SyncRequest{ChatID: aliceChat.ID}); err != nil {
		t.Fatalf("Admin sync failed: %v", err)
	}
	aliceSink.Drain()
	adminSink.Drain()

	// Stream a live delta on Alice's chat.
	liveHub.OnLiveDelta(aliceChat.ID, crypto.UUIDv7(), "delta", "secret-delta")

	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	adminItems, _, _, _, _, _ := adminSink.Drain()
	bobItems, _, _, _, _, _ := bobSink.Drain()

	if len(aliceItems) != 1 || aliceItems[0].Frame.Type != "live_frame" {
		t.Fatalf("expected Alice to receive live_frame, got %+v", aliceItems)
	}
	if len(adminItems) != 1 || adminItems[0].Frame.Type != "live_frame" {
		t.Fatalf("expected org admin to receive live_frame, got %+v", adminItems)
	}
	if len(bobItems) != 0 {
		t.Fatalf("unauthorized Bob received Alice's live_frame: %+v", bobItems)
	}

	// Cross-org member with matching view must also never receive Alice's live_frame.
	crossOrgSink := hub.NewSocketSink("work", nil)
	crossOrgSink.SetView(aliceChat.ID)
	crossOrgMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: otherOrgID, Sink: crossOrgSink}
	crossOrgMember.SetUser(&auth.User{ID: aliceID, OrgID: otherOrgID, Role: "admin"})
	liveHub.RegisterMember(crossOrgMember)

	liveHub.BroadcastLiveFrame(orgID, aliceID, aliceChat.ID, hub.ServerFrame{Type: "live_frame", ChatID: aliceChat.ID})
	if items, _, _, _, _, _ := crossOrgSink.Drain(); len(items) != 0 {
		t.Fatalf("cross-org socket received live_frame: %+v", items)
	}
}

type mockMachineRegistry struct {
	mu       sync.Mutex
	owners   map[string]string // machineID -> ownerUserID
	upserted map[string]struct {
		orgID, userID, sessionHash string
		meta                       hub.MachineConnectMeta
	}
}

func (m *mockMachineRegistry) OwnerOf(_ context.Context, _, machineID string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, ok := m.owners[machineID]
	return owner, ok, nil
}

func (m *mockMachineRegistry) WithRegistration(_ context.Context, _, _, _, _ string, claim func(bool) error) error {
	return claim(true)
}

func (m *mockMachineRegistry) UpsertConnected(_ context.Context, orgID, userID, machineID string, meta hub.MachineConnectMeta, sessionHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.owners[machineID]; ok && existing != userID {
		return hub.ErrForeignOwner
	}
	m.owners[machineID] = userID
	m.upserted[machineID] = struct {
		orgID, userID, sessionHash string
		meta                       hub.MachineConnectMeta
	}{orgID: orgID, userID: userID, sessionHash: sessionHash, meta: meta}
	return nil
}

// TestFinding2And3_MachineOwnershipPersistenceAndRPCIsolation verifies durable ownership checks,
// connect-time persistence with engine query params, and per-user machine RPC isolation.
func TestFinding2And3_MachineOwnershipPersistenceAndRPCIsolation(t *testing.T) {
	orgID := crypto.UUIDv7()
	alice := &auth.User{ID: crypto.UUIDv7(), OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bob := &auth.User{ID: crypto.UUIDv7(), OrgID: orgID, Email: "bob@example.com", Role: "member"}

	reg := &mockMachineRegistry{
		owners: map[string]string{
			"offline-alice-box": alice.ID,
		},
		upserted: make(map[string]struct {
			orgID, userID, sessionHash string
			meta                       hub.MachineConnectMeta
		}),
	}

	liveHub := hub.NewLiveHub()
	tickets := hub.NewTicketStore("", nil)
	wsHandler := hub.NewHandler(liveHub, tickets, nil, nil, nil, hub.WithMachineRegistry(reg))

	mux := http.NewServeMux()
	wsHandler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := alice
			if r.Header.Get("X-Test-User") == "bob" {
				u = bob
			}
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mintFor := func(who, bearer string) string {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
		req.Header.Set("X-Test-User", who)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("mint ticket for %s failed: err=%v resp=%v", who, err, resp)
		}
		defer resp.Body.Close()
		var out struct {
			Ticket string `json:"ticket"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Ticket
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"

	// 1. Bob tries to claim Alice's durable OFFLINE machine -> rejected with 403!
	bobTicket1 := mintFor("bob", "bob-tok-1")
	_, resp, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+bobTicket1+"&machine_id=offline-alice-box", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 claiming foreign durable machine, got err=%v resp=%v", err, resp)
	}

	// 2. Alice connects a brand-new machine with full machine_link.rs metadata -> UpsertConnected persisted!
	aliceTok := "alice-tok-1"
	aliceTicket := mintFor("alice", aliceTok)
	q := "?ticket=" + aliceTicket +
		"&machine_id=WORKSTATION-A" +
		"&machine_name=Alice+Workstation" +
		"&machine_fingerprint=fp-12345" +
		"&machine_os=linux" +
		"&machine_os_version=6.8" +
		"&machine_app_version=0.8.0" +
		"&instance_id=" + crypto.UUIDv7()
	aliceConn, _, err := websocket.DefaultDialer.Dial(wsURL+q, nil)
	if err != nil {
		t.Fatalf("Alice machine connect failed: %v", err)
	}
	defer aliceConn.Close()

	// Read hello to confirm registration completed.
	_ = aliceConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := aliceConn.ReadMessage()
	if err != nil || !strings.Contains(string(raw), `"hello"`) {
		t.Fatalf("expected hello, got err=%v raw=%s", err, string(raw))
	}

	reg.mu.Lock()
	rec, ok := reg.upserted["WORKSTATION-A"]
	reg.mu.Unlock()
	if !ok {
		t.Fatal("expected UpsertConnected to be called on machine WS connect")
	}
	if rec.userID != alice.ID || rec.orgID != orgID {
		t.Fatalf("unexpected upsert owner: %+v", rec)
	}
	if rec.meta.Label != "Alice Workstation" || rec.meta.HardwareFingerprint != "fp-12345" ||
		rec.meta.OS != "linux" || rec.meta.OSVersion != "6.8" || rec.meta.AppVersion != "0.8.0" {
		t.Fatalf("unexpected persisted machine metadata: %+v", rec.meta)
	}
	if rec.sessionHash != crypto.SHA256HexString(aliceTok) {
		t.Fatalf("expected sessionHash %q, got %q", crypto.SHA256HexString(aliceTok), rec.sessionHash)
	}

	// 3. Bob tries to claim Alice's now-online machine -> rejected 403!
	bobTicket2 := mintFor("bob", "bob-tok-2")
	_, resp2, err2 := websocket.DefaultDialer.Dial(wsURL+"?ticket="+bobTicket2+"&machine_id=WORKSTATION-A", nil)
	if err2 == nil || resp2 == nil || resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 claiming foreign online machine, got err=%v resp=%v", err2, resp2)
	}

	// 4. Bob dispatching MachineRequest or SendToolDispatchForUser to Alice's machine must be rejected!
	bobCtx := auth.WithUser(context.Background(), bob)
	if _, err := liveHub.MachineRequest(bobCtx, "WORKSTATION-A", orgID, "fs_home", nil, time.Second); !errors.Is(err, hub.ErrForeignOwner) {
		t.Fatalf("expected ErrForeignOwner for Bob MachineRequest, got %v", err)
	}
	if _, err := liveHub.MachineRequestForUser(context.Background(), "WORKSTATION-A", orgID, bob.ID, "fs_home", nil, time.Second); !errors.Is(err, hub.ErrForeignOwner) {
		t.Fatalf("expected ErrForeignOwner for Bob MachineRequestForUser, got %v", err)
	}
	if _, ok := liveHub.SendToolDispatchForUser("WORKSTATION-A", orgID, bob.ID, crypto.UUIDv7(), "call-1", "project_read", "{}", "/tmp"); ok {
		t.Fatal("expected SendToolDispatchForUser to reject foreign user")
	}

	// Alice dispatching tool_dispatch to her own machine succeeds!
	if _, ok := liveHub.SendToolDispatchForUser("WORKSTATION-A", orgID, alice.ID, crypto.UUIDv7(), "call-2", "project_read", "{}", "/tmp"); !ok {
		t.Fatal("expected SendToolDispatchForUser to succeed for owner Alice")
	}
}

type mockSessionValidator struct {
	mu       sync.Mutex
	sessions map[string]struct {
		user      *auth.User
		expiresAt time.Time
		revoked   bool
	}
}

func (v *mockSessionValidator) ValidateSession(_ context.Context, sessionHash string) (*auth.User, time.Time, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, ok := v.sessions[sessionHash]
	if !ok || s.revoked || (!s.expiresAt.IsZero() && !time.Now().Before(s.expiresAt)) {
		return nil, time.Time{}, errors.New("session revoked")
	}
	cp := *s.user
	return &cp, s.expiresAt, nil
}

// TestFinding4_SessionRevalidationRevocationAndDemotion verifies periodic revocation,
// per-frame sync/read revocation, and immediate admin demotion clearing Activity subscriptions.
func TestFinding4_SessionRevalidationRevocationAndDemotion(t *testing.T) {
	orgID := crypto.UUIDv7()
	adminUser := &auth.User{ID: crypto.UUIDv7(), OrgID: orgID, Email: "alice@example.com", Role: "admin"}
	runID := crypto.UUIDv7()
	foreignChatID := crypto.UUIDv7()

	tokPeriodic := "tok-periodic"
	tokSync := "tok-sync"
	tokDemote := "tok-demote"

	validator := &mockSessionValidator{
		sessions: map[string]struct {
			user      *auth.User
			expiresAt time.Time
			revoked   bool
		}{
			crypto.SHA256HexString(tokPeriodic): {user: adminUser, expiresAt: time.Now().Add(time.Hour)},
			crypto.SHA256HexString(tokSync):     {user: adminUser, expiresAt: time.Now().Add(time.Hour)},
			crypto.SHA256HexString(tokDemote):   {user: adminUser, expiresAt: time.Now().Add(time.Hour)},
		},
	}

	liveHub := hub.NewLiveHub()
	tickets := hub.NewTicketStore("", nil)
	feed := hub.NewFeedForwarder(liveHub, nil, nil, hub.SnapshotProviders{
		ActivityList: func(_ context.Context, _ *auth.User, _ hub.ActivityListQuery) (json.RawMessage, int, error) {
			return json.RawMessage("[]"), 0, nil
		},
		ActivityConversation: func(_ context.Context, u *auth.User, _ string) (json.RawMessage, error) {
			if u.Role != "admin" {
				return nil, nil
			}
			return json.RawMessage(`{"conversation":{"id":"` + foreignChatID + `"},"related_threads":[],"items":[],"events":[],"has_more":false}`), nil
		},
		ActivityRun: func(_ context.Context, u *auth.User, id string) (json.RawMessage, json.RawMessage, json.RawMessage, string, bool, error) {
			if u.Role != "admin" {
				return nil, nil, nil, "", false, nil
			}
			return json.RawMessage(`{"id":"` + id + `"}`), json.RawMessage("[]"), json.RawMessage("null"), foreignChatID, true, nil
		},
	}, nil)

	buildServer := func(interval time.Duration) *httptest.Server {
		h := hub.NewHandler(
			liveHub, tickets, feed, nil, nil,
			hub.WithSessionValidator(validator),
			hub.WithRevalidateInterval(interval),
		)
		mux := http.NewServeMux()
		h.RegisterRoutes(mux, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), adminUser)))
			})
		})
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)
		return s
	}

	mint := func(srvURL, tok string) string {
		req, _ := http.NewRequest(http.MethodPost, srvURL+"/api/v1/ws/ticket", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Guild-Client-Surface", "control")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("mint failed: err=%v resp=%v", err, resp)
		}
		defer resp.Body.Close()
		var out struct {
			Ticket string `json:"ticket"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Ticket
	}

	readFrame := func(conn *websocket.Conn) (hub.ServerFrame, error) {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return hub.ServerFrame{}, err
		}
		var f hub.ServerFrame
		_ = json.Unmarshal(raw, &f)
		return f, nil
	}

	// Subtest A: Periodic revalidation closes revoked socket with auth_required + session_revoked.
	srvFast := buildServer(30 * time.Millisecond)
	wsFast := "ws" + strings.TrimPrefix(srvFast.URL, "http") + "/api/v1/ws"
	connA, _, err := websocket.DefaultDialer.Dial(wsFast+"?ticket="+mint(srvFast.URL, tokPeriodic), nil)
	if err != nil {
		t.Fatalf("dial periodic: %v", err)
	}
	defer connA.Close()
	if f, err := readFrame(connA); err != nil || f.Type != "hello" {
		t.Fatalf("expected hello, got %+v err=%v", f, err)
	}
	validator.mu.Lock()
	entry := validator.sessions[crypto.SHA256HexString(tokPeriodic)]
	entry.revoked = true
	validator.sessions[crypto.SHA256HexString(tokPeriodic)] = entry
	validator.mu.Unlock()

	f, err := readFrame(connA)
	if err != nil || f.Type != "auth_required" || f.Reason != "session_revoked" {
		t.Fatalf("expected auth_required session_revoked on periodic check, got %+v err=%v", f, err)
	}
	// Next read must fail because socket closed immediately.
	if _, err := readFrame(connA); err == nil {
		t.Fatal("expected socket to close immediately after auth_required")
	}

	// Subtest B: Both frame handlers flush revocation before closing the socket.
	srvSlow := buildServer(10 * time.Second)
	wsSlow := "ws" + strings.TrimPrefix(srvSlow.URL, "http") + "/api/v1/ws"
	for _, frameType := range []string{"sync", "read"} {
		t.Run(frameType, func(t *testing.T) {
			session := crypto.SHA256HexString(tokSync)
			validator.mu.Lock()
			entry := validator.sessions[session]
			entry.revoked = false
			validator.sessions[session] = entry
			validator.mu.Unlock()

			conn, _, err := websocket.DefaultDialer.Dial(wsSlow+"?ticket="+mint(srvSlow.URL, tokSync), nil)
			if err != nil {
				t.Fatalf("dial %s check: %v", frameType, err)
			}
			defer conn.Close()
			if f, err := readFrame(conn); err != nil || f.Type != "hello" {
				t.Fatalf("expected hello, got %+v err=%v", f, err)
			}
			validator.mu.Lock()
			entry.revoked = true
			validator.sessions[session] = entry
			validator.mu.Unlock()

			if err := conn.WriteJSON(map[string]any{"type": frameType, "chat_id": foreignChatID}); err != nil {
				t.Fatalf("send %s: %v", frameType, err)
			}
			if f, err := readFrame(conn); err != nil || f.Type != "auth_required" || f.Reason != "session_revoked" {
				t.Fatalf("expected auth_required session_revoked on %s, got %+v err=%v", frameType, f, err)
			}
		})
	}

	// Subtest C: Admin demotion clears Activity subscriptions and emits unavailable frames.
	connC, _, err := websocket.DefaultDialer.Dial(wsFast+"?ticket="+mint(srvFast.URL, tokDemote), nil)
	if err != nil {
		t.Fatalf("dial demote check: %v", err)
	}
	defer connC.Close()
	if f, err := readFrame(connC); err != nil || f.Type != "hello" {
		t.Fatalf("expected hello, got %+v err=%v", f, err)
	}
	_ = connC.WriteJSON(map[string]any{
		"type":             "sync",
		"activity_list":    map[string]any{"period": "7d", "query": "", "background": true, "limit": 50},
		"activity_chat_id": foreignChatID,
		"run_id":           runID,
	})
	var sawList, sawConv, sawRun bool
	for !(sawList && sawConv && sawRun) {
		fr, err := readFrame(connC)
		if err != nil {
			t.Fatalf("waiting for initial activity frames: %v", err)
		}
		switch fr.Type {
		case "activity_list":
			sawList = true
		case "activity_conversation":
			sawConv = true
		case "activity_run":
			sawRun = true
		}
	}

	// Demote admin -> member in validator; next tick must emit unavailable frames!
	demoted := *adminUser
	demoted.Role = "member"
	validator.mu.Lock()
	entryC := validator.sessions[crypto.SHA256HexString(tokDemote)]
	entryC.user = &demoted
	validator.sessions[crypto.SHA256HexString(tokDemote)] = entryC
	validator.mu.Unlock()

	var sawListUnavail, sawRunUnavail, sawConvNull bool
	for !(sawListUnavail && sawRunUnavail && sawConvNull) {
		fr, err := readFrame(connC)
		if err != nil {
			t.Fatalf("waiting for demotion unavailable frames (list=%v run=%v conv=%v): %v", sawListUnavail, sawRunUnavail, sawConvNull, err)
		}
		switch fr.Type {
		case "activity_list_unavailable":
			sawListUnavail = true
		case "activity_run_unavailable":
			if fr.RunID == runID {
				sawRunUnavail = true
			}
		case "activity_conversation":
			if fr.ChatID == foreignChatID && (len(fr.Detail) == 0 || string(fr.Detail) == "null") {
				sawConvNull = true
			}
		}
	}
}

// TestFinding5_6_12_13_24_SyncAndNotifyChannels verifies Activity sync + NOTIFY, routine_list,
// archived_thread_list, agent_list in initial SyncMember, workspace NOTIFY without parts, and
// dedicated guild_projects/guild_machines/guild_machine_status channels.
func TestFinding5_6_12_13_24_SyncAndNotifyChannels(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'admin')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "admin"}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)

	activeChat, _ := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	archChat, _ := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	archivedTrue := true
	if _, err := store.UpdateChat(ctx, orgID, archChat.ID, alice, false, nil, &archivedTrue, nil); err != nil {
		t.Fatalf("archive chat: %v", err)
	}
	runID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{
		OrgIdentity: func(_ context.Context, _ string) (*org.Identity, error) {
			return &org.Identity{Name: "Example Org", Telemetry: true, RemoteImages: "auto"}, nil
		},
		Projects: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			return json.RawMessage(`[{"id":"p1"}]`), json.RawMessage(`[]`), nil
		},
		Machines: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"machine_id":"m-1","name":"workstation","connected":true}]`), nil
		},
		Agents: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"` + agentID + `","name":"researcher"}]`), nil
		},
		Apps: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"app-1","owner_avatar_url":null}]`), nil
		},
		MemberRoutines: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"r-1","name":"Daily Digest","enabled":true,"paused":false}]`), nil
		},
		Routines: func(_ context.Context, _, _, aid string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"r-agent","agent_id":"` + aid + `","name":"Agent Routine"}]`), nil
		},
		ActivityList: func(_ context.Context, _ *auth.User, _ hub.ActivityListQuery) (json.RawMessage, int, error) {
			return json.RawMessage(`[{"id":"` + activeChat.ID + `"}]`), 1, nil
		},
		ActivityConversation: func(_ context.Context, _ *auth.User, cid string) (json.RawMessage, error) {
			return json.RawMessage(`{"conversation":{"id":"` + cid + `"},"related_threads":[],"items":[],"events":[],"has_more":false}`), nil
		},
		ActivityRun: func(_ context.Context, _ *auth.User, rid string) (json.RawMessage, json.RawMessage, json.RawMessage, string, bool, error) {
			if rid != runID {
				return nil, nil, nil, "", false, nil
			}
			return json.RawMessage(`{"id":"` + rid + `","status":"running"}`), json.RawMessage(`[]`), json.RawMessage(`{"runs":1,"open_runs":1,"failed_runs":0}`), activeChat.ID, true, nil
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	sink := hub.NewSocketSink("", nil)
	member := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Sink: sink}
	member.SetUser(alice)
	liveHub.RegisterMember(member)

	// 1. Initial SyncMember must emit archived_thread_list (#12), agent_list (#24), routine_list (#6),
	//    AND activity_list + activity_conversation + activity_run (#5).
	if err := feed.SyncMember(ctx, member, alice, hub.SyncRequest{
		ActivityList:   &hub.ActivityListQuery{Period: "7d", Query: "", Background: false, Limit: 50},
		ActivityChatID: activeChat.ID,
		RunID:          runID,
	}); err != nil {
		t.Fatalf("SyncMember failed: %v", err)
	}
	items, _, _, _, _, _ := sink.Drain()
	seen := make(map[string]hub.ServerFrame)
	for _, it := range items {
		seen[it.Frame.Type] = it.Frame
	}
	for _, reqType := range []string{
		"thread_list", "archived_thread_list", "agent_list", "routine_list",
		"activity_list", "activity_conversation", "activity_run",
	} {
		if _, ok := seen[reqType]; !ok {
			t.Fatalf("initial SyncMember missing %q; saw=%v", reqType, seen)
		}
	}
	if len(seen["archived_thread_list"].Chats) != 1 || seen["archived_thread_list"].Chats[0].ID != archChat.ID {
		t.Fatalf("unexpected archived_thread_list: %+v", seen["archived_thread_list"].Chats)
	}

	// 2. guild_workspace without parts refreshes ALL 4 parts (#13).
	_ = db.Notify(ctx, pool, "guild_workspace", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`"}`)
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier workspace: %v", err)
	}
	items, _, _, _, _, _ = sink.Drain()
	wsSeen := make(map[string]bool)
	for _, it := range items {
		wsSeen[it.Frame.Type] = true
	}
	for _, want := range []string{"thread_list", "archived_thread_list", "project_list", "machine_list"} {
		if !wsSeen[want] {
			t.Fatalf("guild_workspace without parts missed %q; saw=%v", want, wsSeen)
		}
	}

	// A member profile change refreshes App rows for every member of the org
	// so owner name and avatar stay current.
	_ = db.Notify(ctx, pool, "guild_workspace", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","parts":["member"]}`)
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier member workspace: %v", err)
	}
	sawAppList := false
	deadline := time.Now().Add(3 * time.Second)
	for !sawAppList && time.Now().Before(deadline) {
		items, _, _, _, _, _ = sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "app_list" {
				sawAppList = true
			}
		}
		if !sawAppList {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !sawAppList {
		t.Fatalf("guild_workspace member part did not push app_list")
	}

	// Live UpdateChat rename and pin/unpin must push updated thread_list frames over WS.
	renamedTitle := "Renamed live chat"
	pinnedTrue := true
	if _, err := store.UpdateChat(ctx, orgID, activeChat.ID, alice, true, &renamedTitle, nil, &pinnedTrue); err != nil {
		t.Fatalf("UpdateChat rename+pin: %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier rename+pin: %v", err)
	}
	items, _, _, _, _, _ = sink.Drain()
	var renamedRow *threads.ChatRow
	for _, it := range items {
		if it.Frame.Type != "thread_list" {
			continue
		}
		for i := range it.Frame.Chats {
			if it.Frame.Chats[i].ID == activeChat.ID {
				row := it.Frame.Chats[i]
				renamedRow = &row
			}
		}
	}
	if renamedRow == nil {
		t.Fatalf("UpdateChat rename+pin did not push thread_list for chat %s", activeChat.ID)
	}
	if renamedRow.Title == nil || *renamedRow.Title != renamedTitle {
		t.Fatalf("expected pushed title %q, got %v", renamedTitle, renamedRow.Title)
	}
	if renamedRow.PinnedAt == nil || *renamedRow.PinnedAt == "" {
		t.Fatalf("expected pushed pinned_at to be set after pin")
	}
	pinnedFalse := false
	if _, err := store.UpdateChat(ctx, orgID, activeChat.ID, alice, false, nil, nil, &pinnedFalse); err != nil {
		t.Fatalf("UpdateChat unpin: %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier unpin: %v", err)
	}
	items, _, _, _, _, _ = sink.Drain()
	var unpinnedRow *threads.ChatRow
	for _, it := range items {
		if it.Frame.Type != "thread_list" {
			continue
		}
		for i := range it.Frame.Chats {
			if it.Frame.Chats[i].ID == activeChat.ID {
				row := it.Frame.Chats[i]
				unpinnedRow = &row
			}
		}
	}
	if unpinnedRow == nil || unpinnedRow.PinnedAt != nil {
		t.Fatalf("expected pushed pinned_at to clear after unpin, got %+v", unpinnedRow)
	}

	// 3. Dedicated channels guild_projects, guild_machines, guild_machine_status (#13).
	_ = db.Notify(ctx, pool, "guild_projects", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","project_id":"p1","action":"created"}`)
	_ = db.Notify(ctx, pool, "guild_machines", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","machine_id":"m-1","action":"created"}`)
	_ = db.Notify(ctx, pool, "guild_machine_status", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","machine_id":"m-1","online":true}`)
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier dedicated channels: %v", err)
	}
	items, _, _, _, _, _ = sink.Drain()
	dedSeen := make(map[string]bool)
	for _, it := range items {
		dedSeen[it.Frame.Type] = true
	}
	for _, want := range []string{"project_list", "machine_list", "machine_status"} {
		if !dedSeen[want] {
			t.Fatalf("dedicated channels missed %q; saw=%v", want, dedSeen)
		}
	}

	// 4. guild_routines + guild_agent_routines push routine_list (and agent_routines when agent_id set) (#6).
	_ = db.Notify(ctx, pool, "guild_routines", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","routine_id":"r-1","action":"created"}`)
	_ = db.Notify(ctx, pool, "guild_agent_routines", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","agent_id":"`+agentID+`"}`)
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier routines: %v", err)
	}
	items, _, _, _, _, _ = sink.Drain()
	var routineListCount, agentRoutinesCount int
	for _, it := range items {
		switch it.Frame.Type {
		case "routine_list":
			routineListCount++
		case "agent_routines":
			if it.Frame.AgentID == agentID {
				agentRoutinesCount++
			}
		}
	}
	if routineListCount < 2 || agentRoutinesCount != 1 {
		t.Fatalf("expected routine_list>=2 and agent_routines=1, got routine_list=%d agent_routines=%d", routineListCount, agentRoutinesCount)
	}

	// 5. Activity live NOTIFY channels: guild_activity_list, guild_activity_conversation, guild_agent_runs, guild_thread_events (#5).
	_ = db.Notify(ctx, pool, "guild_activity_list", `{"org_id":"`+orgID+`"}`)
	_ = db.Notify(ctx, pool, "guild_activity_conversation", activeChat.ID)
	_ = db.Notify(ctx, pool, "guild_agent_runs", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","run_id":"`+runID+`"}`)
	_ = db.Notify(ctx, pool, "guild_thread_events", activeChat.ID)
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier activity channels: %v", err)
	}
	items, _, _, _, _, _ = sink.Drain()
	actSeen := make(map[string]int)
	for _, it := range items {
		actSeen[it.Frame.Type]++
	}
	if actSeen["activity_list"] < 3 || actSeen["activity_conversation"] < 2 || actSeen["activity_run"] < 2 {
		t.Fatalf("expected live activity pushes on NOTIFY, got counts=%v", actSeen)
	}
}

// TestFeedForwarderTreeProjectionsAndReconnectResync verifies:
//   - SyncMember emits BOTH chat_tree and subagent_tree inside the sync_begin..sync_done bracket
//     with accurate per-viewer ownership (`own`).
//   - Live tree NOTIFY events on guild_subagent_tree, guild_agent_threads, and guild_chats push
//     chat_tree and subagent_tree to both the changed child chat and every ancestor chat.
//   - PostgreSQL LISTEN reconnect republishes workspace identity, sidebar lists, domain catalogs,
//     Activity subscriptions, and open Thread views (thread_state, chat_tree, subagent_tree,
//     context_usage) while enforcing per-member authorization and Work vs Control surface allowlists.
func TestFeedForwarderTreeProjectionsAndReconnectResync(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()
	runID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES
		 ($1, $4, 'alice@example.com', '', 'member'),
		 ($2, $4, 'bob@example.com', '', 'member'),
		 ($3, $4, 'admin@example.com', '', 'admin')`,
		aliceID, bobID, adminID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}

	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bob := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	admin := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}

	natsSrv, b, _ := bustest.StartWithServer(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)

	rootTitle := "Root Thread"
	childTitle := "Child Thread"
	grandTitle := "Grandchild Thread"
	archTitle := "Archived Thread"
	rootChat, err := store.CreateChat(ctx, orgID, aliceID, &rootTitle, nil)
	if err != nil {
		t.Fatalf("create root chat: %v", err)
	}
	childChat, err := store.CreateChat(ctx, orgID, aliceID, &childTitle, nil)
	if err != nil {
		t.Fatalf("create child chat: %v", err)
	}
	grandChat, err := store.CreateChat(ctx, orgID, aliceID, &grandTitle, nil)
	if err != nil {
		t.Fatalf("create grandchild chat: %v", err)
	}
	archChat, err := store.CreateChat(ctx, orgID, aliceID, &archTitle, nil)
	if err != nil {
		t.Fatalf("create archived chat: %v", err)
	}
	archFlag := true
	if _, err := store.UpdateChat(ctx, orgID, archChat.ID, alice, false, nil, &archFlag, nil); err != nil {
		t.Fatalf("archive chat: %v", err)
	}

	if _, err := store.UpdateContextOccupancy(ctx, rootChat.ID, "sess-root-1", 4096, 200000, "claude-sonnet"); err != nil {
		t.Fatalf("set context occupancy: %v", err)
	}

	ancestorsByChat := map[string][]string{
		grandChat.ID: {grandChat.ID, childChat.ID, rootChat.ID},
		childChat.ID: {childChat.ID, rootChat.ID, grandChat.ID},
		rootChat.ID:  {rootChat.ID, childChat.ID},
	}

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{
		OrgIdentity: func(_ context.Context, _ string) (*org.Identity, error) {
			return &org.Identity{Name: "Example Org", Telemetry: true, RemoteImages: "auto"}, nil
		},
		MemberProfile: func(_ context.Context, uid string) (json.RawMessage, error) {
			return json.RawMessage(`{"id":"` + uid + `","email":"user@example.com","org_id":"` + orgID + `","role":"member","display_name":null,"avatar_url":null,"onboarded":true}`), nil
		},
		Projects: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			return json.RawMessage(`[{"id":"p-1","name":"Web"}]`), json.RawMessage(`[]`), nil
		},
		Machines: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"machine_id":"m-1","name":"WORKSTATION-A","connected":true}]`), nil
		},
		Apps: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"app-1","name":"Pipeline"}]`), nil
		},
		Agents: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"` + agentID + `","name":"researcher"}]`), nil
		},
		MemberRoutines: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[{"id":"r-1","name":"Daily Digest"}]`), nil
		},
		Skills: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			return json.RawMessage(`[{"slug":"pdf-tools"}]`), json.RawMessage(`[]`), nil
		},
		SubagentTree: func(_ context.Context, _, cid string) (json.RawMessage, error) {
			return json.RawMessage(`[{"thread_id":"` + cid + `","chat_id":"` + cid + `","parent_thread_id":null,"agent_name":"researcher","title":"Node","depth":0,"status":"running"}]`), nil
		},
		ChatTree: func(_ context.Context, _, cid, viewerUserID string) (json.RawMessage, error) {
			own := "false"
			if viewerUserID == aliceID {
				own = "true"
			}
			return json.RawMessage(`{"chat_id":"` + cid + `","type":"subagent","title":"Node","agent_id":"` + agentID + `","agent_name":"researcher","status":"running","depth":1,"parent":{"chat_id":"` + rootChat.ID + `","title":"Root Thread"},"origin":null,"archived":false,"deleted":false,"own":` + own + `}`), nil
		},
		TreeAffectedChats: func(_ context.Context, _, cid string) ([]string, error) {
			return ancestorsByChat[cid], nil
		},
		ActivityList: func(_ context.Context, u *auth.User, _ hub.ActivityListQuery) (json.RawMessage, int, error) {
			return json.RawMessage(`[{"id":"` + rootChat.ID + `","viewer":"` + u.ID + `"}]`), 1, nil
		},
		ActivityConversation: func(_ context.Context, _ *auth.User, cid string) (json.RawMessage, error) {
			return json.RawMessage(`{"conversation":{"id":"` + cid + `"},"related_threads":[],"items":[],"events":[],"has_more":false}`), nil
		},
		ActivityRun: func(_ context.Context, _ *auth.User, rid string) (json.RawMessage, json.RawMessage, json.RawMessage, string, bool, error) {
			return json.RawMessage(`{"id":"` + rid + `","status":"running"}`), json.RawMessage(`[]`), json.RawMessage(`{"runs":1,"open_runs":1,"failed_runs":0}`), rootChat.ID, true, nil
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	aliceWorkSink := hub.NewSocketSink("work", nil)
	aliceWork := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "work", Sink: aliceWorkSink}
	aliceWork.SetUser(alice)
	liveHub.RegisterMember(aliceWork)

	aliceControlSink := hub.NewSocketSink("control", nil)
	aliceControl := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "control", Sink: aliceControlSink}
	aliceControl.SetUser(alice)
	liveHub.RegisterMember(aliceControl)

	adminWorkSink := hub.NewSocketSink("work", nil)
	adminWork := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: adminID, OrgID: orgID, Surface: "work", Sink: adminWorkSink}
	adminWork.SetUser(admin)
	liveHub.RegisterMember(adminWork)

	bobWorkSink := hub.NewSocketSink("work", nil)
	bobWork := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: bobID, OrgID: orgID, Surface: "work", Sink: bobWorkSink}
	bobWork.SetUser(bob)
	liveHub.RegisterMember(bobWork)

	// 1. SyncMember on childChat sends BOTH subagent_tree and chat_tree inside sync_begin..sync_done.
	if err := feed.SyncMember(ctx, aliceWork, alice, hub.SyncRequest{ChatID: childChat.ID}); err != nil {
		t.Fatalf("alice SyncMember failed: %v", err)
	}
	items, _, _, _, _, _ := aliceWorkSink.Drain()
	var inBracket, sawSubTree, sawChatTree, sawState bool
	for _, it := range items {
		switch it.Frame.Type {
		case "sync_begin":
			inBracket = true
		case "sync_done":
			inBracket = false
		case "subagent_tree":
			if inBracket && it.Frame.ChatID == childChat.ID {
				sawSubTree = true
			}
		case "chat_tree":
			if inBracket && it.Frame.ChatID == childChat.ID {
				var tr map[string]any
				_ = json.Unmarshal(it.Frame.Tree, &tr)
				if tr["own"] != true {
					t.Fatalf("expected own=true for owner chat_tree, got %+v", tr)
				}
				sawChatTree = true
			}
		case "thread_state":
			if inBracket && it.Frame.ChatID == childChat.ID {
				sawState = true
			}
		}
	}
	if !sawSubTree || !sawChatTree || !sawState {
		t.Fatalf("expected subagent_tree, chat_tree, and thread_state inside sync bracket: sub=%v tree=%v state=%v", sawSubTree, sawChatTree, sawState)
	}

	// Admin syncing Alice's childChat receives chat_tree with own=false.
	if err := feed.SyncMember(ctx, adminWork, admin, hub.SyncRequest{ChatID: childChat.ID}); err != nil {
		t.Fatalf("admin SyncMember failed: %v", err)
	}
	adminItems, _, _, _, _, _ := adminWorkSink.Drain()
	var adminSawOwnFalse bool
	for _, it := range adminItems {
		if it.Frame.Type == "chat_tree" && it.Frame.ChatID == childChat.ID {
			var tr map[string]any
			_ = json.Unmarshal(it.Frame.Tree, &tr)
			if tr["own"] == false {
				adminSawOwnFalse = true
			}
		}
	}
	if !adminSawOwnFalse {
		t.Fatalf("expected admin sync chat_tree to have own=false")
	}

	// Switch Alice work to rootChat and subscribe Alice control to Activity.
	if err := feed.SyncMember(ctx, aliceWork, alice, hub.SyncRequest{ChatID: rootChat.ID}); err != nil {
		t.Fatalf("alice sync rootChat: %v", err)
	}
	aliceWorkSink.Drain()
	if err := feed.SyncMember(ctx, aliceControl, alice, hub.SyncRequest{
		ActivityList:   &hub.ActivityListQuery{Period: "7d", Query: "", Background: false, Limit: 50},
		ActivityChatID: rootChat.ID,
		RunID:          runID,
	}); err != nil {
		t.Fatalf("alice control sync: %v", err)
	}
	aliceControlSink.Drain()
	bobWorkSink.Drain()

	// 2. Live updates on guild_subagent_tree, guild_agent_threads, and guild_chats push
	//    BOTH chat_tree and subagent_tree for grandchild AND ancestors (child, root) — never to Bob.
	for _, tc := range []struct {
		name    string
		channel string
		payload string
	}{
		{"guild_subagent_tree", "guild_subagent_tree", grandChat.ID},
		{"guild_agent_threads", "guild_agent_threads", `{"org_id":"` + orgID + `","user_id":"` + aliceID + `","agent_id":"` + agentID + `","chat_id":"` + grandChat.ID + `"}`},
		{"guild_chats", "guild_chats", `{"org_id":"` + orgID + `","user_id":"` + aliceID + `","chat_id":"` + grandChat.ID + `"}`},
	} {
		if err := db.Notify(ctx, pool, tc.channel, tc.payload); err != nil {
			t.Fatalf("notify %s: %v", tc.name, err)
		}
		if err := nh.Barrier(ctx); err != nil {
			t.Fatalf("barrier %s: %v", tc.name, err)
		}
		gotSub := make(map[string]bool)
		gotTree := make(map[string]bool)
		drained, _, _, _, _, _ := aliceWorkSink.Drain()
		for _, it := range drained {
			if it.Frame.Type == "subagent_tree" {
				gotSub[it.Frame.ChatID] = true
			}
			if it.Frame.Type == "chat_tree" {
				gotTree[it.Frame.ChatID] = true
			}
		}
		for _, wantCID := range []string{grandChat.ID, childChat.ID, rootChat.ID} {
			if !gotSub[wantCID] || !gotTree[wantCID] {
				t.Fatalf("%s: expected subagent_tree and chat_tree for %s; sub=%v tree=%v", tc.name, wantCID, gotSub, gotTree)
			}
		}
		if bobDrained, _, _, _, _, _ := bobWorkSink.Drain(); len(bobDrained) != 0 {
			t.Fatalf("%s: unauthorized Bob received frames for Alice's tree: %+v", tc.name, bobDrained)
		}
		if ctrlDrained, _, _, _, _, _ := aliceControlSink.Drain(); len(ctrlDrained) != 0 {
			t.Fatalf("%s: control surface should not receive work tree frames: %+v", tc.name, ctrlDrained)
		}
	}

	// 3. Reconnect resync: simulate Bob having a stale unauthorized view on Alice's rootChat,
	//    then restart the embedded NATS server so NotifyHub fires OnReconnect -> handleReconnect.
	bobWorkSink.SetView(rootChat.ID)
	reconnected := make(chan struct{}, 1)
	unsubRecon := nh.OnReconnect(func() {
		select {
		case reconnected <- struct{}{}:
		default:
		}
	})
	defer unsubRecon()

	_, _ = bustest.Restart(t, natsSrv)
	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for NotifyHub OnReconnect after NATS restart")
	}
	// Allow FeedForwarder's OnReconnect callback to complete if our test callback ran first.
	deadline := time.Now().Add(3 * time.Second)
	workSeen := make(map[string]bool)
	ctrlSeen := make(map[string]bool)
	bobSeen := make(map[string]bool)
	wantWork := []string{
		"workspace_identity",
		"thread_list", "archived_thread_list", "project_list", "machine_list",
		"agent_list", "app_list", "skill_catalog", "routine_list",
		"thread_state", "chat_tree", "subagent_tree", "context_usage",
	}
	wantCtrl := []string{
		"workspace_identity",
		"agent_list", "app_list", "skill_catalog", "routine_list",
		"activity_list", "activity_conversation", "activity_run",
	}
	allPresent := func(have map[string]bool, want []string) bool {
		for _, w := range want {
			if !have[w] {
				return false
			}
		}
		return true
	}
	for time.Now().Before(deadline) {
		for _, it := range func() []hub.SocketOutput { x, _, _, _, _, _ := aliceWorkSink.Drain(); return x }() {
			workSeen[it.Frame.Type] = true
		}
		for _, it := range func() []hub.SocketOutput { x, _, _, _, _, _ := aliceControlSink.Drain(); return x }() {
			ctrlSeen[it.Frame.Type] = true
		}
		for _, it := range func() []hub.SocketOutput { x, _, _, _, _, _ := bobWorkSink.Drain(); return x }() {
			bobSeen[it.Frame.Type] = true
		}
		bobView, _ := bobWorkSink.CurrentView()
		if allPresent(workSeen, wantWork) && allPresent(ctrlSeen, wantCtrl) && bobView == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !allPresent(workSeen, wantWork) {
		t.Fatalf("work socket missing frames after LISTEN reconnect: got=%v want=%v", workSeen, wantWork)
	}
	for _, forbidden := range []string{"activity_list", "activity_conversation", "activity_run"} {
		if workSeen[forbidden] {
			t.Fatalf("work socket received control-only frame %q on reconnect", forbidden)
		}
	}
	if !allPresent(ctrlSeen, wantCtrl) {
		t.Fatalf("control socket missing frames after LISTEN reconnect: got=%v want=%v", ctrlSeen, wantCtrl)
	}
	for _, forbidden := range []string{
		"thread_list", "archived_thread_list", "project_list", "machine_list",
		"thread_state", "chat_tree", "subagent_tree", "context_usage",
	} {
		if ctrlSeen[forbidden] {
			t.Fatalf("control socket received work-only frame %q on reconnect", forbidden)
		}
	}
	for _, forbidden := range []string{"thread_state", "chat_tree", "subagent_tree", "context_usage"} {
		if bobSeen[forbidden] {
			t.Fatalf("unauthorized Bob received Alice's %q on reconnect", forbidden)
		}
	}
	if view, _ := bobWorkSink.CurrentView(); view != "" {
		t.Fatalf("expected Bob's unauthorized view to be cleared on reconnect, got %q", view)
	}
}

// TestLiveToolFramesAndResetSnapshot verifies schema-complete serialization of
// tool_started and tool_completed live_frame payloads (including empty strings and
// is_error=false), authorization filtering, and synchronous advancing thread_state
// snapshots triggered by OnLiveReset.
func TestLiveToolFramesAndResetSnapshot(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES
		 ($1, $2, 'alice@example.com', '', 'member'),
		 ($3, $2, 'bob@example.com', '', 'member'),
		 ($4, $2, 'admin@example.com', '', 'admin')`,
		aliceID, orgID, bobID, adminID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bob := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	admin := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)

	var bufMu sync.Mutex
	curBuf := threads.LiveBuffers{Text: "stale draft", Thinking: "initial thought"}
	feed := hub.NewFeedForwarder(liveHub, store, nil, hub.SnapshotProviders{
		LiveBuffers: func(string) threads.LiveBuffers {
			bufMu.Lock()
			defer bufMu.Unlock()
			return curBuf
		},
	}, nil)

	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	if err := store.SetGenerating(ctx, orgID, aliceID, chat.ID, true); err != nil {
		t.Fatalf("SetGenerating: %v", err)
	}

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Sink: aliceSink}
	aliceMember.SetUser(alice)
	liveHub.RegisterMember(aliceMember)

	adminSink := hub.NewSocketSink("work", nil)
	adminMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: adminID, OrgID: orgID, Sink: adminSink}
	adminMember.SetUser(admin)
	liveHub.RegisterMember(adminMember)

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: bobID, OrgID: orgID, Sink: bobSink}
	bobMember.SetUser(bob)
	liveHub.RegisterMember(bobMember)
	// Even if a buggy path set Bob's view to Alice's chat, broadcasts must exclude Bob.
	bobSink.SetView(chat.ID)

	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember alice: %v", err)
	}
	if err := feed.SyncMember(ctx, adminMember, admin, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember admin: %v", err)
	}

	var initialSeq int64
	aliceSyncItems, _, _, _, _, _ := aliceSink.Drain()
	for _, it := range aliceSyncItems {
		if it.Frame.Type == "thread_state" && it.Frame.Seq != nil {
			initialSeq = *it.Frame.Seq
		}
	}
	adminSink.Drain()
	bobSink.Drain()

	cmdID := crypto.UUIDv7()
	call1 := crypto.UUIDv7()
	call2 := crypto.UUIDv7()

	// 1. Emit tool_started with empty arguments (must still include "arguments": "") and client executor,
	//    plus tool_completed with empty content and is_error: false (must include both required keys).
	liveHub.OnLiveToolStarted(chat.ID, cmdID, call1, "read_file", "", "client")
	liveHub.OnLiveToolCompleted(chat.ID, cmdID, call1, "read_file", "", false)
	liveHub.OnLiveToolStarted(chat.ID, cmdID, call2, "project_read", `{"path":"README.md"}`, "server")
	liveHub.OnLiveToolCompleted(chat.ID, cmdID, call2, "project_read", "boom", true)

	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	adminItems, _, _, _, _, _ := adminSink.Drain()
	bobItems, _, _, _, _, _ := bobSink.Drain()

	if len(aliceItems) != 4 {
		t.Fatalf("expected 4 live tool frames for Alice, got %d: %+v", len(aliceItems), aliceItems)
	}
	if len(adminItems) != 4 {
		t.Fatalf("expected 4 live tool frames for Admin, got %d: %+v", len(adminItems), adminItems)
	}
	if len(bobItems) != 0 {
		t.Fatalf("unauthorized Bob received live tool frames: %+v", bobItems)
	}

	var startEv map[string]any
	if err := json.Unmarshal(aliceItems[0].Frame.Event, &startEv); err != nil {
		t.Fatalf("unmarshal tool_started: %v", err)
	}
	for _, key := range []string{"type", "call_id", "name", "arguments", "executor"} {
		if _, ok := startEv[key]; !ok {
			t.Fatalf("tool_started missing required key %q: %s", key, string(aliceItems[0].Frame.Event))
		}
	}
	if len(startEv) != 5 || startEv["type"] != "tool_started" || startEv["call_id"] != call1 ||
		startEv["name"] != "read_file" || startEv["arguments"] != "" || startEv["executor"] != "client" {
		t.Fatalf("unexpected tool_started payload: %+v", startEv)
	}

	var doneEv map[string]any
	if err := json.Unmarshal(aliceItems[1].Frame.Event, &doneEv); err != nil {
		t.Fatalf("unmarshal tool_completed: %v", err)
	}
	for _, key := range []string{"type", "call_id", "name", "content", "is_error"} {
		if _, ok := doneEv[key]; !ok {
			t.Fatalf("tool_completed missing required key %q: %s", key, string(aliceItems[1].Frame.Event))
		}
	}
	if len(doneEv) != 5 || doneEv["type"] != "tool_completed" || doneEv["call_id"] != call1 ||
		doneEv["name"] != "read_file" || doneEv["content"] != "" || doneEv["is_error"] != false {
		t.Fatalf("unexpected tool_completed payload: %+v", doneEv)
	}

	var errDoneEv map[string]any
	_ = json.Unmarshal(aliceItems[3].Frame.Event, &errDoneEv)
	if errDoneEv["is_error"] != true || errDoneEv["content"] != "boom" {
		t.Fatalf("unexpected error tool_completed payload: %+v", errDoneEv)
	}

	// 2. Replace live buffers and trigger OnLiveReset (WITHOUT manually calling AdvanceStateSeq) ->
	//    FeedForwarder must advance chats.state_seq itself so connected clients do not drop the recovery snapshot.
	bufMu.Lock()
	curBuf = threads.LiveBuffers{Text: "Hello ", Thinking: "Revised thought"}
	bufMu.Unlock()
	liveHub.OnLiveReset(chat.ID, cmdID)

	aliceReset, _, _, _, _, _ := aliceSink.Drain()
	adminReset, _, _, _, _, _ := adminSink.Drain()
	bobReset, _, _, _, _, _ := bobSink.Drain()

	if len(aliceReset) != 1 || aliceReset[0].Frame.Type != "thread_state" {
		t.Fatalf("expected 1 thread_state frame for Alice on OnLiveReset, got %+v", aliceReset)
	}
	if len(adminReset) != 1 || adminReset[0].Frame.Type != "thread_state" {
		t.Fatalf("expected 1 thread_state frame for Admin on OnLiveReset, got %+v", adminReset)
	}
	if len(bobReset) != 0 {
		t.Fatalf("unauthorized Bob received thread_state on OnLiveReset: %+v", bobReset)
	}
	rf := aliceReset[0].Frame
	if rf.Seq == nil || *rf.Seq <= initialSeq {
		t.Fatalf("expected advancing thread_state seq > %d, got %v", initialSeq, rf.Seq)
	}
	if rf.Text == nil || *rf.Text != "Hello " || rf.Thinking == nil || *rf.Thinking != "Revised thought" {
		t.Fatalf("unexpected reset buffers in thread_state: text=%v thinking=%v", rf.Text, rf.Thinking)
	}
}

// TestSyncViewInstalledBeforeCapture verifies that SyncMember authorizes the Thread
// first, then installs the view under the sync bracket before capturing the snapshot
// so concurrent commits and live frames are never lost in the capture-to-SetView gap.
func TestSyncViewInstalledBeforeCapture(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES
		 ($1, $2, 'alice@example.com', '', 'member'),
		 ($3, $2, 'bob@example.com', '', 'member')`,
		aliceID, orgID, bobID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bob := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)

	aliceChat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat alice: %v", err)
	}
	if _, _, err := store.AppendEvent(ctx, aliceChat.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": "initial prompt", "attachments": []any{},
	}); err != nil {
		t.Fatalf("append initial event: %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("barrier initial event: %v", err)
	}

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "work", Sink: aliceSink}
	aliceMember.SetUser(alice)
	liveHub.RegisterMember(aliceMember)

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: bobID, OrgID: orgID, Surface: "work", Sink: bobSink}
	bobMember.SetUser(bob)
	liveHub.RegisterMember(bobMember)

	var (
		compHookCalls            atomic.Int32
		viewMatchedBeforeCapture atomic.Bool
		concurrentCommitInjected atomic.Bool
		cancelOnCapture          atomic.Bool
		cancelSyncFn             context.CancelFunc
		cancelSyncMu             sync.Mutex
	)
	cmdID := crypto.UUIDv7()

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{
		CompactionOpen: func(_ context.Context, cid string) bool {
			compHookCalls.Add(1)
			if cid == aliceChat.ID && aliceSink.MatchesChat(aliceChat.ID) {
				if viewMatchedBeforeCapture.CompareAndSwap(false, true) {
					// Emit a concurrent live delta while the sync bracket is open and before capture finishes.
					liveHub.OnLiveDelta(aliceChat.ID, cmdID, "delta", "delta-during-capture")
				}
			}
			if cancelOnCapture.Load() {
				cancelSyncMu.Lock()
				fn := cancelSyncFn
				cancelSyncMu.Unlock()
				if fn != nil {
					fn()
				}
			}
			return false
		},
		SubagentTree: func(_ context.Context, _, cid string) (json.RawMessage, error) {
			if cid == aliceChat.ID && concurrentCommitInjected.CompareAndSwap(false, true) {
				// Simulate a Turn's final response committing AFTER CaptureThreadState read its snapshot
				// while SyncMember is still inside the sync bracket.
				if _, _, err := store.AppendEvent(ctx, aliceChat.ID, crypto.UUIDv7(), "assistant_message", map[string]any{
					"type": "assistant_message", "turn": 1, "step": 0,
					"blocks": []map[string]any{{"type": "text", "text": "final response during sync"}},
					"usage":  map[string]any{}, "model": "gpt-5",
				}); err != nil {
					t.Errorf("concurrent AppendEvent: %v", err)
				}
				if err := nh.Barrier(ctx); err != nil {
					t.Errorf("concurrent notify barrier: %v", err)
				}
			}
			return json.RawMessage("[]"), nil
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	// 1. Unauthorized foreign chat_id fails at GetChat before installing view or opening sync_begin.
	if err := feed.SyncMember(ctx, bobMember, bob, hub.SyncRequest{ChatID: aliceChat.ID}); err == nil {
		t.Fatal("expected Bob sync of Alice's chat to fail")
	}
	if compHookCalls.Load() != 0 {
		t.Fatalf("expected capture hooks not to run for unauthorized foreign chat, got %d calls", compHookCalls.Load())
	}
	if view, _ := bobSink.CurrentView(); view != "" {
		t.Fatalf("expected Bob view cleared to empty, got %q", view)
	}
	bobOutputs, _, _, _, _, _ := bobSink.Drain()
	for _, out := range bobOutputs {
		if out.Kind == hub.OutputSyncStart || out.Frame.Type == "sync_begin" || out.Frame.Type == "sync_done" || out.Frame.Type == "thread_state" {
			t.Fatalf("unauthorized foreign sync emitted unexpected sync output: %+v", out)
		}
	}

	// 2. Authorized sync installs view before CaptureThreadState and delivers concurrent delta + commit.
	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: aliceChat.ID}); err != nil {
		t.Fatalf("Alice SyncMember failed: %v", err)
	}
	if !viewMatchedBeforeCapture.Load() {
		t.Fatal("expected member.Sink.MatchesChat(chatID) to be true before CaptureThreadState completed")
	}
	if !concurrentCommitInjected.Load() {
		t.Fatal("expected concurrent commit hook to run")
	}

	rawOutputs, _, _, _, _, _ := aliceSink.Drain()
	var gate hub.SocketGate
	var delivered []hub.ServerFrame
	for _, out := range rawOutputs {
		delivered = append(delivered, gate.Push(out)...)
	}

	syncBeginIdx := -1
	syncDoneIdx := -1
	liveFrameIdx := -1
	sawFinalCommit := false
	for i, f := range delivered {
		switch f.Type {
		case "sync_begin":
			if f.ChatID == aliceChat.ID && syncBeginIdx == -1 {
				syncBeginIdx = i
			}
		case "sync_done":
			if f.ChatID == aliceChat.ID {
				syncDoneIdx = i
			}
		case "live_frame":
			if f.ChatID == aliceChat.ID && strings.Contains(string(f.Event), "delta-during-capture") {
				liveFrameIdx = i
			}
		case "thread_state":
			if f.ChatID == aliceChat.ID && len(f.Events) == 2 {
				for _, ev := range f.Events {
					if strings.Contains(string(ev.Event), "final response during sync") {
						sawFinalCommit = true
					}
				}
			}
		}
	}
	if syncBeginIdx < 0 || syncDoneIdx < 0 || syncDoneIdx <= syncBeginIdx {
		t.Fatalf("expected valid sync_begin..sync_done bracket, begin=%d done=%d frames=%+v", syncBeginIdx, syncDoneIdx, delivered)
	}
	if !sawFinalCommit {
		t.Fatalf("expected concurrent commit thread_state to reach syncing socket, frames=%+v", delivered)
	}
	if liveFrameIdx < 0 {
		t.Fatalf("expected concurrent live_frame to be delivered, frames=%+v", delivered)
	}
	if liveFrameIdx <= syncDoneIdx {
		t.Fatalf("expected concurrent live_frame to flush after sync_done (live=%d, done=%d)", liveFrameIdx, syncDoneIdx)
	}
	// Verify SocketGate is back to syncDepth == 0.
	if immediate := gate.Push(hub.SocketOutput{Kind: hub.OutputMessage, Frame: hub.ServerFrame{Type: "live_frame", ChatID: aliceChat.ID}}); len(immediate) != 1 {
		t.Fatalf("expected SocketGate syncDepth == 0 after sync_done, got %+v", immediate)
	}

	// 3. Failure during CaptureThreadState still closes the sync bracket with sync_done and resets view.
	cancelCtx, cancelFn := context.WithCancel(ctx)
	cancelSyncMu.Lock()
	cancelSyncFn = cancelFn
	cancelSyncMu.Unlock()
	cancelOnCapture.Store(true)
	defer cancelOnCapture.Store(false)

	if err := feed.SyncMember(cancelCtx, aliceMember, alice, hub.SyncRequest{ChatID: aliceChat.ID}); err == nil {
		t.Fatal("expected SyncMember to return error when CaptureThreadState context is canceled")
	}
	if view, _ := aliceSink.CurrentView(); view != "" {
		t.Fatalf("expected view reset to empty on mid-sync capture error, got %q", view)
	}
	errOutputs, _, _, _, _, _ := aliceSink.Drain()
	var errFrames []hub.ServerFrame
	for _, out := range errOutputs {
		errFrames = append(errFrames, gate.Push(out)...)
	}
	var sawErrBegin, sawErrFrame, sawErrDone bool
	for _, f := range errFrames {
		switch f.Type {
		case "sync_begin":
			sawErrBegin = true
		case "error":
			sawErrFrame = true
		case "sync_done":
			sawErrDone = true
		}
	}
	if !sawErrBegin || !sawErrFrame || !sawErrDone {
		t.Fatalf("expected sync_begin, error, and sync_done on mid-sync failure; begin=%v err=%v done=%v frames=%+v",
			sawErrBegin, sawErrFrame, sawErrDone, errFrames)
	}
	if immediate := gate.Push(hub.SocketOutput{Kind: hub.OutputMessage, Frame: hub.ServerFrame{Type: "live_frame", ChatID: aliceChat.ID}}); len(immediate) != 1 {
		t.Fatalf("expected SocketGate syncDepth == 0 after failed sync_done, got %+v", immediate)
	}
}

// TestThreadStateCompactionAvailableSerialization verifies that thread_state always
// serializes compaction_available for both true and false so a Thread can revoke a
// previously advertised compaction capability on subsequent syncs or state pushes.
func TestThreadStateCompactionAvailableSerialization(t *testing.T) {
	chatID := crypto.UUIDv7()
	for _, want := range []bool{true, false} {
		frame := hub.ThreadStateFrame(&threads.ThreadStateCapture{
			ChatID:              chatID,
			Seq:                 1,
			CompactionAvailable: want,
		})
		if frame.CompactionAvailable == nil || *frame.CompactionAvailable != want {
			t.Fatalf("ThreadStateFrame CompactionAvailable=%v, want %v", frame.CompactionAvailable, want)
		}
		raw, err := hub.SerializeServerFrame(frame)
		if err != nil {
			t.Fatalf("SerializeServerFrame(compaction_available=%v): %v", want, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal serialized frame: %v", err)
		}
		got, present := decoded["compaction_available"]
		if !present {
			t.Fatalf("compaction_available omitted when %v: raw=%s", want, string(raw))
		}
		if got != want {
			t.Fatalf("compaction_available=%v, want %v (raw=%s)", got, want, string(raw))
		}
	}

	// End-to-end SyncMember + PushThreadState test when CompactionOpen flips true -> false.
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)
	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	var compOpen atomic.Bool
	compOpen.Store(true)
	feed := hub.NewFeedForwarder(liveHub, store, nil, hub.SnapshotProviders{
		CompactionOpen: func(_ context.Context, _ string) bool {
			return compOpen.Load()
		},
	}, nil)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "work", Sink: aliceSink}
	aliceMember.SetUser(alice)
	liveHub.RegisterMember(aliceMember)

	assertWireCompactionAvailable := func(step string, want bool) {
		t.Helper()
		outputs, _, _, _, _, _ := aliceSink.Drain()
		var found bool
		for _, out := range outputs {
			if out.Frame.Type != "thread_state" || out.Frame.ChatID != chat.ID {
				continue
			}
			raw, err := hub.SerializeServerFrame(out.Frame)
			if err != nil {
				t.Fatalf("%s: SerializeServerFrame: %v", step, err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("%s: unmarshal: %v", step, err)
			}
			v, ok := m["compaction_available"]
			if !ok {
				t.Fatalf("%s: thread_state omitted compaction_available: raw=%s", step, string(raw))
			}
			if v != want {
				t.Fatalf("%s: compaction_available=%v, want %v (raw=%s)", step, v, want, string(raw))
			}
			found = true
		}
		if !found {
			t.Fatalf("%s: no thread_state frame found in drained outputs", step)
		}
	}

	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember #1 (true): %v", err)
	}
	assertWireCompactionAvailable("sync #1 (true)", true)

	compOpen.Store(false)
	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember #2 (false): %v", err)
	}
	assertWireCompactionAvailable("sync #2 (false)", false)

	feed.PushThreadState(ctx, chat.ID)
	assertWireCompactionAvailable("PushThreadState (false)", false)
}

// TestMachineSocketAcceptsMaxProjectReadPayload verifies that paired Machine sockets
// accept large tool_result frames up to the 8 MiB machine read limit (covering both
// deduplicated 2 MiB project_read responses and legacy ~5.6 MB payloads) while
// Member sockets continue enforcing the 4 MiB wsMaxMessage limit.
func TestMachineSocketAcceptsMaxProjectReadPayload(t *testing.T) {
	orgID := crypto.UUIDv7()
	alice := &auth.User{ID: crypto.UUIDv7(), OrgID: orgID, Email: "alice@example.com", Role: "member"}

	liveHub := hub.NewLiveHub()
	gotToolResult := make(chan hub.ToolResultPayload, 1)
	liveHub.OnToolResult = func(p hub.ToolResultPayload) {
		gotToolResult <- p
	}

	tickets := hub.NewTicketStore("", nil)
	wsHandler := hub.NewHandler(liveHub, tickets, nil, nil, nil)
	mux := http.NewServeMux()
	wsHandler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mintTicket := func() string {
		t.Helper()
		resp, err := http.Post(srv.URL+"/api/v1/ws/ticket", "application/json", nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("mint ticket failed: err=%v resp=%v", err, resp)
		}
		defer resp.Body.Close()
		var body struct {
			Ticket string `json:"ticket"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode ticket: %v", err)
		}
		return body.Ticket
	}

	readFrame := func(conn *websocket.Conn) hub.ServerFrame {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws frame: %v", err)
		}
		var f hub.ServerFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("decode ws frame: %v", err)
		}
		return f
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"

	// 1. Machine socket accepts a ~5.6 MB tool_result payload and stays alive.
	mTicket := mintTicket()
	mConn, _, err := websocket.DefaultDialer.Dial(
		wsURL+"?ticket="+mTicket+"&machine_id=WORKSTATION-A&machine_name=WORKSTATION-A&instance_id="+crypto.UUIDv7(),
		nil,
	)
	if err != nil {
		t.Fatalf("dial machine ws: %v", err)
	}
	defer mConn.Close()
	if f := readFrame(mConn); f.Type != "hello" {
		t.Fatalf("expected machine hello, got %+v", f)
	}

	chatID := crypto.UUIDv7()
	callID := "call-large-read-1"
	const legacyPayloadBytes = 5_600_000
	largeContent := strings.Repeat("A", legacyPayloadBytes)
	if err := mConn.WriteJSON(map[string]any{
		"type":     "tool_result",
		"chat_id":  chatID,
		"call_id":  callID,
		"content":  largeContent,
		"is_error": false,
	}); err != nil {
		t.Fatalf("write large tool_result: %v", err)
	}

	select {
	case got := <-gotToolResult:
		if got.MachineID != "WORKSTATION-A" {
			t.Fatalf("MachineID = %q, want WORKSTATION-A", got.MachineID)
		}
		if got.ChatID != chatID || got.CallID != callID || got.IsError {
			t.Fatalf("unexpected tool_result metadata: chat=%q call=%q is_error=%v", got.ChatID, got.CallID, got.IsError)
		}
		if len(got.Content) != len(largeContent) || got.Content != largeContent {
			t.Fatalf("tool_result content mismatch: got len %d, want %d", len(got.Content), len(largeContent))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for large tool_result callback")
	}

	// Verify the Machine socket stayed open and responsive after the large frame.
	if err := mConn.WriteJSON(map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("write ping after large tool_result: %v", err)
	}
	if f := readFrame(mConn); f.Type != "pong" {
		t.Fatalf("expected pong on live machine socket, got %+v", f)
	}

	// 2. Member socket (machineID == "") still enforces the 4 MiB wsMaxMessage limit.
	uTicket := mintTicket()
	uConn, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+uTicket, nil)
	if err != nil {
		t.Fatalf("dial member ws: %v", err)
	}
	defer uConn.Close()
	if f := readFrame(uConn); f.Type != "hello" {
		t.Fatalf("expected member hello, got %+v", f)
	}

	const overMemberLimit = 4*1024*1024 + 64*1024
	if err := uConn.WriteJSON(map[string]any{
		"type":    "ping",
		"content": strings.Repeat("B", overMemberLimit),
	}); err != nil {
		t.Fatalf("write oversized member frame: %v", err)
	}

	_ = uConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, readErr := uConn.ReadMessage()
	if readErr == nil {
		t.Fatal("expected member socket to close on message exceeding 4 MiB limit")
	}
	if !websocket.IsCloseError(readErr, websocket.CloseMessageTooBig) {
		t.Fatalf("expected CloseMessageTooBig (1009) on oversized member message, got: %v", readErr)
	}
}

func TestFeedForwarderPushesExecutionProfilesOnSyncNotifyAndRoleChange(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	var currentProfiles atomic.Value
	currentProfiles.Store(json.RawMessage(`[{"id":"p1","slug":"assistant","label":"Assistant"}]`))

	providers := hub.SnapshotProviders{
		WorkProfiles: func(_ context.Context, gotOrg, gotUser string) (json.RawMessage, error) {
			if gotOrg != orgID || gotUser != userID {
				return json.RawMessage("[]"), nil
			}
			return currentProfiles.Load().(json.RawMessage), nil
		},
	}

	feed := hub.NewFeedForwarder(liveHub, nil, nh, providers, nil)
	feed.Start()
	defer feed.Close()

	user := &auth.User{ID: userID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	sink := hub.NewSocketSink("work", nil)
	connID := crypto.UUIDv7()
	member := &hub.LiveMember{
		ConnID: connID,
		OrgID:  orgID,
		UserID: userID,
		Sink:   sink,
	}
	member.SetUser(user)
	liveHub.RegisterMember(member)
	defer liveHub.UnregisterMember(userID, connID)

	drainProfilesFrames := func() []string {
		var out []string
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "profiles" {
				out = append(out, string(it.Frame.Profiles))
			}
		}
		return out
	}

	// 1. Initial SyncMember pushes profiles snapshot.
	if err := feed.SyncMember(ctx, member, user, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember: %v", err)
	}
	got := drainProfilesFrames()
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"assistant"`) {
		t.Fatalf("expected initial profiles frame on SyncMember, got %v", got)
	}

	// 2. Real PostgreSQL NOTIFY guild_execution_profiles pushes updated profiles immediately.
	currentProfiles.Store(json.RawMessage(`[{"id":"p1","slug":"assistant","label":"Assistant v2"},{"id":"p2","slug":"coder","label":"Coder"}]`))
	if err := db.Notify(ctx, pool, "guild_execution_profiles", `{"org_id":"`+orgID+`"}`); err != nil {
		t.Fatalf("db.Notify: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var notified []string
	for time.Now().Before(deadline) {
		notified = append(notified, drainProfilesFrames()...)
		if len(notified) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(notified[len(notified)-1], `"slug":"coder"`) {
		t.Fatalf("expected updated profiles frame on guild_execution_profiles NOTIFY, got %v", notified)
	}

	// 3. HandleRoleChange pushes updated profiles when roles change.
	currentProfiles.Store(json.RawMessage(`[{"id":"p1","slug":"assistant","label":"Assistant v2"}]`))
	demoted := &auth.User{ID: userID, OrgID: orgID, Email: "alice@example.com", Role: "member", OIDCRoles: []string{}}
	feed.HandleRoleChange(ctx, member, user, demoted)
	got = drainProfilesFrames()
	if len(got) != 1 || strings.Contains(got[0], `"slug":"coder"`) {
		t.Fatalf("expected refreshed profiles frame on HandleRoleChange, got %v", got)
	}

	// 4. HandleReconnect republishes profiles snapshot.
	feed.HandleReconnect()
	got = drainProfilesFrames()
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"assistant"`) {
		t.Fatalf("expected profiles frame on HandleReconnect, got %v", got)
	}
}

func TestFeedForwarderPushesHarnessesOnSyncNotifyRoleAndReconnect(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	memberID := crypto.UUIDv7()
	var currentHarnesses atomic.Value
	currentHarnesses.Store(json.RawMessage(`[{"id":"h1","slug":"guild-general","label":"Guild General"}]`))

	liveHub := hub.NewLiveHub()
	providers := hub.SnapshotProviders{
		Harnesses: func(_ context.Context, _, uid string) (json.RawMessage, error) {
			if uid != adminID {
				return json.RawMessage("[]"), nil
			}
			return currentHarnesses.Load().(json.RawMessage), nil
		},
	}
	feed := hub.NewFeedForwarder(liveHub, nil, notifyHub, providers, nil)
	feed.Start()
	defer feed.Close()

	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}
	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID: "conn-control-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   controlSink,
	}
	controlMember.SetUser(adminUser)
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(adminID, "conn-control-1")

	// Register an admin Work socket (receives harnesses) and a non-admin Work socket (receives empty []).
	adminWorkSink := hub.NewSocketSink("work", nil)
	adminWorkMember := &hub.LiveMember{
		ConnID: "conn-work-admin-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   adminWorkSink,
	}
	adminWorkMember.SetUser(adminUser)
	liveHub.RegisterMember(adminWorkMember)
	defer liveHub.UnregisterMember(adminID, "conn-work-admin-1")

	workUser := &auth.User{ID: memberID, OrgID: orgID, Email: "member@example.com", Role: "member"}
	workSink := hub.NewSocketSink("work", nil)
	workMember := &hub.LiveMember{
		ConnID: "conn-work-1",
		UserID: memberID,
		OrgID:  orgID,
		Sink:   workSink,
	}
	workMember.SetUser(workUser)
	liveHub.RegisterMember(workMember)
	defer liveHub.UnregisterMember(memberID, "conn-work-1")

	drainHarnesses := func(s *hub.SocketSink) []string {
		var out []string
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == "harnesses" {
				out = append(out, string(it.Frame.Harnesses))
			}
		}
		return out
	}

	// 1. Initial SyncMember pushes harnesses snapshot to admin Control and Work sockets,
	//    while non-admin Work sockets receive only an empty list.
	if err := feed.SyncMember(ctx, controlMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(control): %v", err)
	}
	if err := feed.SyncMember(ctx, adminWorkMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work-admin): %v", err)
	}
	if err := feed.SyncMember(ctx, workMember, workUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work): %v", err)
	}
	got := drainHarnesses(controlSink)
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"guild-general"`) {
		t.Fatalf("expected initial harnesses frame on Control SyncMember, got %v", got)
	}
	gotAdminWork := drainHarnesses(adminWorkSink)
	if len(gotAdminWork) != 1 || !strings.Contains(gotAdminWork[0], `"slug":"guild-general"`) {
		t.Fatalf("expected initial harnesses frame on admin Work SyncMember, got %v", gotAdminWork)
	}
	for _, h := range drainHarnesses(workSink) {
		if h != "[]" {
			t.Fatalf("expected non-admin Work socket to receive empty harnesses, got %q", h)
		}
	}

	// 2. Real PostgreSQL NOTIFY guild_harnesses pushes updated harnesses to admin Control and Work sockets.
	currentHarnesses.Store(json.RawMessage(`[{"id":"h1","slug":"guild-general","label":"Guild General"},{"id":"h2","slug":"custom-py","label":"Custom Python"}]`))
	if err := db.Notify(ctx, pool, "guild_harnesses", `{"org_id":"`+orgID+`","harness_id":"h2"}`); err != nil {
		t.Fatalf("db.Notify: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var notified, notifiedAdminWork []string
	for time.Now().Before(deadline) {
		notified = append(notified, drainHarnesses(controlSink)...)
		notifiedAdminWork = append(notifiedAdminWork, drainHarnesses(adminWorkSink)...)
		if len(notified) > 0 && len(notifiedAdminWork) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(notified[len(notified)-1], `"slug":"custom-py"`) {
		t.Fatalf("expected updated harnesses frame on guild_harnesses NOTIFY, got %v", notified)
	}
	if len(notifiedAdminWork) == 0 || !strings.Contains(notifiedAdminWork[len(notifiedAdminWork)-1], `"slug":"custom-py"`) {
		t.Fatalf("expected updated harnesses frame on admin Work socket on guild_harnesses NOTIFY, got %v", notifiedAdminWork)
	}
	for _, h := range drainHarnesses(workSink) {
		if h != "[]" {
			t.Fatalf("expected non-admin Work socket not to receive harness records on NOTIFY, got %q", h)
		}
	}

	// 3. HandleRoleChange demotion clears harnesses on Control socket; promotion restores them.
	demoted := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "member"}
	feed.HandleRoleChange(ctx, controlMember, adminUser, demoted)
	got = drainHarnesses(controlSink)
	if len(got) != 1 || got[0] != "[]" {
		t.Fatalf("expected empty harnesses frame on admin demotion, got %v", got)
	}
	feed.HandleRoleChange(ctx, controlMember, demoted, adminUser)
	got = drainHarnesses(controlSink)
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"custom-py"`) {
		t.Fatalf("expected restored harnesses frame on admin promotion, got %v", got)
	}

	// 4. HandleReconnect republishes harnesses snapshot.
	feed.HandleReconnect()
	got = drainHarnesses(controlSink)
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"custom-py"`) {
		t.Fatalf("expected harnesses frame on HandleReconnect, got %v", got)
	}
}

func TestFeedForwarderPushesAdminProfilesToControlOnlyOnSyncNotifyRoleAndReconnect(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	memberID := crypto.UUIDv7()
	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}
	memberUser := &auth.User{ID: memberID, OrgID: orgID, Email: "member@example.com", Role: "member"}

	var currentAdminProfiles atomic.Value
	currentAdminProfiles.Store(json.RawMessage(`[{"id":"p1","slug":"default","label":"Default","system_prompt":"Be concise."}]`))
	var currentWorkProfiles atomic.Value
	currentWorkProfiles.Store(json.RawMessage(`[{"id":"p1","slug":"default","label":"Default"}]`))

	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, nil, notifyHub, hub.SnapshotProviders{
		WorkProfiles: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return currentWorkProfiles.Load().(json.RawMessage), nil
		},
		AdminProfiles: func(_ context.Context, _, uid string) (json.RawMessage, error) {
			if uid != adminID {
				return json.RawMessage("[]"), nil
			}
			return currentAdminProfiles.Load().(json.RawMessage), nil
		},
	}, nil)
	feed.Start()
	defer feed.Close()

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID: "conn-control-profiles-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   controlSink,
	}
	controlMember.SetUser(adminUser)
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(adminID, "conn-control-profiles-1")

	workSink := hub.NewSocketSink("work", nil)
	workMember := &hub.LiveMember{
		ConnID: "conn-work-profiles-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   workSink,
	}
	workMember.SetUser(adminUser)
	liveHub.RegisterMember(workMember)
	defer liveHub.UnregisterMember(adminID, "conn-work-profiles-1")

	memberWorkSink := hub.NewSocketSink("work", nil)
	memberWorkMember := &hub.LiveMember{
		ConnID: "conn-work-member-profiles-1",
		UserID: memberID,
		OrgID:  orgID,
		Sink:   memberWorkSink,
	}
	memberWorkMember.SetUser(memberUser)
	liveHub.RegisterMember(memberWorkMember)
	defer liveHub.UnregisterMember(memberID, "conn-work-member-profiles-1")

	drainAdminProfiles := func(s *hub.SocketSink) []string {
		var out []string
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == "admin_profiles" {
				out = append(out, string(it.Frame.Profiles))
			}
		}
		return out
	}

	// 1. SyncMember pushes admin_profiles to admin Control and Work sockets,
	//    while non-admin Work sockets never receive admin profile details.
	if err := feed.SyncMember(ctx, controlMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(control): %v", err)
	}
	if err := feed.SyncMember(ctx, workMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work): %v", err)
	}
	if err := feed.SyncMember(ctx, memberWorkMember, memberUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(member-work): %v", err)
	}
	got := drainAdminProfiles(controlSink)
	if len(got) != 1 || !strings.Contains(got[0], `"system_prompt"`) {
		t.Fatalf("expected initial admin_profiles frame on Control socket, got %v", got)
	}
	gotWork := drainAdminProfiles(workSink)
	if len(gotWork) != 1 || !strings.Contains(gotWork[0], `"system_prompt"`) {
		t.Fatalf("expected initial admin_profiles frame on admin Work socket, got %v", gotWork)
	}
	for _, p := range drainAdminProfiles(memberWorkSink) {
		if p != "[]" {
			t.Fatalf("expected non-admin Work socket not to receive admin_profiles records, got %q", p)
		}
	}

	// 2. Real PostgreSQL NOTIFY guild_execution_profiles pushes updated admin_profiles to admin Control and Work sockets.
	currentAdminProfiles.Store(json.RawMessage(`[{"id":"p1","slug":"default","label":"Default"},{"id":"p2","slug":"researcher","label":"Researcher"}]`))
	if err := db.Notify(ctx, pool, "guild_execution_profiles", `{"org_id":"`+orgID+`"}`); err != nil {
		t.Fatalf("db.Notify: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var notified, notifiedWork []string
	for time.Now().Before(deadline) {
		notified = append(notified, drainAdminProfiles(controlSink)...)
		notifiedWork = append(notifiedWork, drainAdminProfiles(workSink)...)
		if len(notified) > 0 && strings.Contains(notified[len(notified)-1], `"slug":"researcher"`) &&
			len(notifiedWork) > 0 && strings.Contains(notifiedWork[len(notifiedWork)-1], `"slug":"researcher"`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(notified[len(notified)-1], `"slug":"researcher"`) {
		t.Fatalf("expected updated admin_profiles frame on guild_execution_profiles NOTIFY, got %v", notified)
	}
	if len(notifiedWork) == 0 || !strings.Contains(notifiedWork[len(notifiedWork)-1], `"slug":"researcher"`) {
		t.Fatalf("expected updated admin_profiles frame on admin Work socket on guild_execution_profiles NOTIFY, got %v", notifiedWork)
	}
	for _, p := range drainAdminProfiles(memberWorkSink) {
		if p != "[]" {
			t.Fatalf("expected non-admin Work socket not to receive admin_profiles records on NOTIFY, got %q", p)
		}
	}

	// 3. HandleRoleChange demotion clears admin_profiles on Control socket; promotion restores them.
	demoted := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "member"}
	feed.HandleRoleChange(ctx, controlMember, adminUser, demoted)
	got = drainAdminProfiles(controlSink)
	if len(got) != 1 || got[0] != "[]" {
		t.Fatalf("expected empty admin_profiles frame on admin demotion, got %v", got)
	}
	feed.HandleRoleChange(ctx, controlMember, demoted, adminUser)
	got = drainAdminProfiles(controlSink)
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"researcher"`) {
		t.Fatalf("expected restored admin_profiles frame on admin promotion, got %v", got)
	}

	// 4. HandleReconnect republishes admin_profiles snapshot.
	feed.HandleReconnect()
	got = drainAdminProfiles(controlSink)
	if len(got) != 1 || !strings.Contains(got[0], `"slug":"researcher"`) {
		t.Fatalf("expected admin_profiles frame on HandleReconnect, got %v", got)
	}
}

func TestFeedForwarderPublishesCompactingStateOnSyncAndPush(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	store := threads.NewStore(pool, nil)
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1::uuid, $2::uuid, 'alice@example.com', '', 'Alice', 'member')`, aliceID, orgID); err != nil {
		t.Fatalf("insert alice: %v", err)
	}
	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	var compacting atomic.Bool
	compacting.Store(true)
	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, store, nil, hub.SnapshotProviders{
		CompactionOpen: func(context.Context, string) bool { return true },
		Compacting:     func(_ context.Context, cid string) bool { return cid == chat.ID && compacting.Load() },
	}, nil)

	user := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{ConnID: "conn-c1", OrgID: orgID, UserID: aliceID, Sink: sink}
	member.SetUser(user)
	liveHub.RegisterMember(member)
	defer liveHub.UnregisterMember(aliceID, "conn-c1")

	extractCompacting := func() []bool {
		items, _, _, _, _, _ := sink.Drain()
		var out []bool
		for _, it := range items {
			if it.Frame.Type == "thread_state" {
				if it.Frame.Compacting == nil {
					t.Fatalf("expected explicit compacting boolean on thread_state frame, got nil")
				}
				raw, err := hub.SerializeServerFrame(it.Frame)
				if err != nil {
					t.Fatalf("SerializeServerFrame: %v", err)
				}
				var decoded map[string]any
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("unmarshal thread_state: %v", err)
				}
				if _, present := decoded["compacting"]; !present {
					t.Fatalf("thread_state omitted compacting key when %v: %s", *it.Frame.Compacting, string(raw))
				}
				out = append(out, *it.Frame.Compacting)
			}
		}
		return out
	}

	// 1. SyncMember while compaction is active MUST report compacting=true.
	if err := feed.SyncMember(ctx, member, user, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember: %v", err)
	}
	if vals := extractCompacting(); len(vals) != 1 || !vals[0] {
		t.Fatalf("expected SyncMember thread_state compacting=true, got %v", vals)
	}

	// 2. When compaction finishes, PushThreadState broadcasts compacting=false to viewers.
	compacting.Store(false)
	feed.PushThreadState(ctx, chat.ID)
	if vals := extractCompacting(); len(vals) != 1 || vals[0] {
		t.Fatalf("expected PushThreadState thread_state compacting=false, got %v", vals)
	}
}

func TestFeedForwarderPushesAdminIntegrationsToControlOnlyOnSyncNotifyRoleAndReconnect(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}

	var currentAdminIntegrations atomic.Value
	currentAdminIntegrations.Store(json.RawMessage(`[{"name":"docs","label":"Docs","enabled":true,"shared_connections":[{"name":"primary","priority":200,"enabled":true}],"last_probe_status":"ok"}]`))

	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, nil, notifyHub, hub.SnapshotProviders{
		AdminIntegrations: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			return currentAdminIntegrations.Load().(json.RawMessage), nil
		},
	}, nil)
	feed.Start()
	defer feed.Close()

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID: "conn-control-integrations-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   controlSink,
	}
	controlMember.SetUser(adminUser)
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(adminID, "conn-control-integrations-1")

	workSink := hub.NewSocketSink("work", nil)
	workMember := &hub.LiveMember{
		ConnID: "conn-work-integrations-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   workSink,
	}
	workMember.SetUser(adminUser)
	liveHub.RegisterMember(workMember)
	defer liveHub.UnregisterMember(adminID, "conn-work-integrations-1")

	drainAdminIntegrations := func(s *hub.SocketSink) []hub.ServerFrame {
		var out []hub.ServerFrame
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == "admin_integrations" {
				out = append(out, it.Frame)
			}
		}
		return out
	}

	// 1. SyncMember pushes admin_integrations strictly to Control socket, never Work socket.
	if err := feed.SyncMember(ctx, controlMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(control): %v", err)
	}
	if err := feed.SyncMember(ctx, workMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work): %v", err)
	}
	got := drainAdminIntegrations(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Integrations), `"priority":200`) {
		t.Fatalf("expected initial admin_integrations frame on Control socket, got %+v", got)
	}
	if gotWork := drainAdminIntegrations(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive admin_integrations, got %+v", gotWork)
	}

	// 2. Real PostgreSQL NOTIFY guild_admin_integrations pushes updated shared-connection & probe state to Control socket.
	currentAdminIntegrations.Store(json.RawMessage(`[{"name":"docs","label":"Docs","enabled":true,"shared_connections":[{"name":"secondary","priority":200,"enabled":true},{"name":"primary","priority":100,"enabled":false}],"last_probe_status":"error"}]`))
	if err := db.Notify(ctx, pool, "guild_admin_integrations", `{"org_id":"`+orgID+`","slug":"docs","action":"reorder_shared_connections"}`); err != nil {
		t.Fatalf("db.Notify: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var notified []hub.ServerFrame
	for time.Now().Before(deadline) {
		notified = append(notified, drainAdminIntegrations(controlSink)...)
		if len(notified) > 0 && strings.Contains(string(notified[len(notified)-1].Integrations), `"last_probe_status":"error"`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(string(notified[len(notified)-1].Integrations), `"last_probe_status":"error"`) {
		t.Fatalf("expected updated admin_integrations frame on guild_admin_integrations NOTIFY, got %+v", notified)
	}
	if gotWork := drainAdminIntegrations(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive admin_integrations NOTIFY, got %+v", gotWork)
	}

	// 3. HandleRoleChange demotion clears admin_integrations on Control socket; promotion restores them.
	demoted := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "member"}
	feed.HandleRoleChange(ctx, controlMember, adminUser, demoted)
	got = drainAdminIntegrations(controlSink)
	if len(got) != 1 || string(got[0].Integrations) != "[]" {
		t.Fatalf("expected empty admin_integrations frame on admin demotion, got %+v", got)
	}
	feed.HandleRoleChange(ctx, controlMember, demoted, adminUser)
	got = drainAdminIntegrations(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Integrations), `"secondary"`) {
		t.Fatalf("expected restored admin_integrations frame on admin promotion, got %+v", got)
	}

	// 4. HandleReconnect republishes admin_integrations snapshot.
	feed.HandleReconnect()
	got = drainAdminIntegrations(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Integrations), `"secondary"`) {
		t.Fatalf("expected admin_integrations frame on HandleReconnect, got %+v", got)
	}
}

func TestFeedForwarderPushesAdminComplianceToControlOnlyOnSyncNotifyRoleAndReconnect(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	memberID := crypto.UUIDv7()
	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}
	regularUser := &auth.User{ID: memberID, OrgID: orgID, Email: "member@example.com", Role: "member"}

	var currentCompliance atomic.Value
	currentCompliance.Store(json.RawMessage(`{"active_days":14,"total_required_active":2,"connected_required_active":1,"integrations":[{"slug":"hubspot-personal","required_active_total":2,"required_active_connected":1}],"members":[],"adoptions":{}}`))

	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, nil, notifyHub, hub.SnapshotProviders{
		AdminCompliance: func(_ context.Context, _, userID string) (json.RawMessage, error) {
			if userID == memberID {
				return json.RawMessage(`{}`), nil
			}
			return currentCompliance.Load().(json.RawMessage), nil
		},
	}, nil)
	feed.Start()
	defer feed.Close()

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID: "conn-control-compliance-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   controlSink,
	}
	controlMember.SetUser(adminUser)
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(adminID, "conn-control-compliance-1")

	workSink := hub.NewSocketSink("work", nil)
	workMember := &hub.LiveMember{
		ConnID: "conn-work-compliance-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   workSink,
	}
	workMember.SetUser(adminUser)
	liveHub.RegisterMember(workMember)
	defer liveHub.UnregisterMember(adminID, "conn-work-compliance-1")

	nonAdminSink := hub.NewSocketSink("control", nil)
	nonAdminMember := &hub.LiveMember{
		ConnID: "conn-member-compliance-1",
		UserID: memberID,
		OrgID:  orgID,
		Sink:   nonAdminSink,
	}
	nonAdminMember.SetUser(regularUser)
	liveHub.RegisterMember(nonAdminMember)
	defer liveHub.UnregisterMember(memberID, "conn-member-compliance-1")

	drainAdminCompliance := func(s *hub.SocketSink) []hub.ServerFrame {
		var out []hub.ServerFrame
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == "admin_compliance" {
				out = append(out, it.Frame)
			}
		}
		return out
	}

	// 1. SyncMember pushes admin_compliance strictly to Control admin socket, never Work socket.
	if err := feed.SyncMember(ctx, controlMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(control): %v", err)
	}
	if err := feed.SyncMember(ctx, workMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work): %v", err)
	}
	got := drainAdminCompliance(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Compliance), `"connected_required_active":1`) {
		t.Fatalf("expected initial admin_compliance frame on Control socket, got %+v", got)
	}
	if gotWork := drainAdminCompliance(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive admin_compliance, got %+v", gotWork)
	}

	// 2. Real PostgreSQL NOTIFY guild_member_connections pushes updated compliance live to Control admin only.
	currentCompliance.Store(json.RawMessage(`{"active_days":14,"total_required_active":2,"connected_required_active":2,"integrations":[{"slug":"hubspot-personal","required_active_total":2,"required_active_connected":2}],"members":[],"adoptions":{}}`))
	if err := db.Notify(ctx, pool, "guild_member_connections", `{"org_id":"`+orgID+`","user_id":"`+memberID+`"}`); err != nil {
		t.Fatalf("db.Notify guild_member_connections: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var notified []hub.ServerFrame
	for time.Now().Before(deadline) {
		notified = append(notified, drainAdminCompliance(controlSink)...)
		if len(notified) > 0 && strings.Contains(string(notified[len(notified)-1].Compliance), `"connected_required_active":2`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(string(notified[len(notified)-1].Compliance), `"connected_required_active":2`) {
		t.Fatalf("expected updated admin_compliance frame on guild_member_connections NOTIFY, got %+v", notified)
	}
	if gotWork := drainAdminCompliance(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive admin_compliance NOTIFY, got %+v", gotWork)
	}
	if gotNonAdmin := drainAdminCompliance(nonAdminSink); len(gotNonAdmin) != 0 {
		t.Fatalf("expected non-admin socket never to receive admin_compliance NOTIFY, got %+v", gotNonAdmin)
	}

	// 3. guild_admin_integrations NOTIFY also refreshes compliance (e.g. required_teams changed).
	currentCompliance.Store(json.RawMessage(`{"active_days":14,"total_required_active":3,"connected_required_active":2,"integrations":[{"slug":"hubspot-personal","required_active_total":3,"required_active_connected":2}],"members":[],"adoptions":{}}`))
	if err := db.Notify(ctx, pool, "guild_admin_integrations", `{"org_id":"`+orgID+`","slug":"hubspot-personal","action":"upsert"}`); err != nil {
		t.Fatalf("db.Notify guild_admin_integrations: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	notified = nil
	for time.Now().Before(deadline) {
		notified = append(notified, drainAdminCompliance(controlSink)...)
		if len(notified) > 0 && strings.Contains(string(notified[len(notified)-1].Compliance), `"total_required_active":3`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(string(notified[len(notified)-1].Compliance), `"total_required_active":3`) {
		t.Fatalf("expected updated admin_compliance frame on guild_admin_integrations NOTIFY, got %+v", notified)
	}

	// 3b. guild_admin_compliance NOTIFY (emitted on member tool/LLM activity) refreshes compliance live.
	currentCompliance.Store(json.RawMessage(`{"active_days":14,"total_required_active":4,"connected_required_active":2,"integrations":[{"slug":"hubspot-personal","required_active_total":4,"required_active_connected":2}],"members":[],"adoptions":{}}`))
	if err := db.Notify(ctx, pool, "guild_admin_compliance", `{"org_id":"`+orgID+`"}`); err != nil {
		t.Fatalf("db.Notify guild_admin_compliance: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	notified = nil
	for time.Now().Before(deadline) {
		notified = append(notified, drainAdminCompliance(controlSink)...)
		if len(notified) > 0 && strings.Contains(string(notified[len(notified)-1].Compliance), `"total_required_active":4`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(string(notified[len(notified)-1].Compliance), `"total_required_active":4`) {
		t.Fatalf("expected updated admin_compliance frame on guild_admin_compliance NOTIFY, got %+v", notified)
	}
	if gotWork := drainAdminCompliance(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive guild_admin_compliance NOTIFY, got %+v", gotWork)
	}
	if gotNonAdmin := drainAdminCompliance(nonAdminSink); len(gotNonAdmin) != 0 {
		t.Fatalf("expected non-admin socket never to receive guild_admin_compliance NOTIFY, got %+v", gotNonAdmin)
	}

	// 4. HandleRoleChange demotion clears admin_compliance on Control socket; promotion restores it.
	demoted := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "member"}
	feed.HandleRoleChange(ctx, controlMember, adminUser, demoted)
	got = drainAdminCompliance(controlSink)
	if len(got) != 1 || string(got[0].Compliance) != "{}" {
		t.Fatalf("expected empty admin_compliance frame on admin demotion, got %+v", got)
	}
	feed.HandleRoleChange(ctx, controlMember, demoted, adminUser)
	got = drainAdminCompliance(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Compliance), `"total_required_active":4`) {
		t.Fatalf("expected restored admin_compliance frame on admin promotion, got %+v", got)
	}

	// 5. HandleReconnect republishes admin_compliance snapshot.
	feed.HandleReconnect()
	got = drainAdminCompliance(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Compliance), `"total_required_active":4`) {
		t.Fatalf("expected admin_compliance frame on HandleReconnect, got %+v", got)
	}
}

func TestFeedForwarderPushesAdminLLMConfigToControlOnlyOnSyncNotifyRoleAndReconnect(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	memberID := crypto.UUIDv7()
	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}
	memberUser := &auth.User{ID: memberID, OrgID: orgID, Email: "member@example.com", Role: "member"}

	type llmSnap struct {
		providers json.RawMessage
		routes    json.RawMessage
	}
	var current atomic.Value
	current.Store(llmSnap{
		providers: json.RawMessage(`[{"id":"p1","provider":"openai","protocol":"openai","base_url":"https://api.example.com/v1","has_key":true}]`),
		routes:    json.RawMessage(`[{"model":"gpt-5","provider":"openai","enabled":true,"monthly_spend_limit_usd":100}]`),
	})

	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, nil, notifyHub, hub.SnapshotProviders{
		AdminLLMConfig: func(_ context.Context, _, uid string) (json.RawMessage, json.RawMessage, error) {
			if uid != adminID {
				return json.RawMessage("[]"), json.RawMessage("[]"), nil
			}
			s := current.Load().(llmSnap)
			return s.providers, s.routes, nil
		},
	}, nil)
	feed.Start()
	defer feed.Close()

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID: "conn-control-llm-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   controlSink,
	}
	controlMember.SetUser(adminUser)
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(adminID, "conn-control-llm-1")

	workSink := hub.NewSocketSink("work", nil)
	workMember := &hub.LiveMember{
		ConnID: "conn-work-llm-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   workSink,
	}
	workMember.SetUser(adminUser)
	liveHub.RegisterMember(workMember)
	defer liveHub.UnregisterMember(adminID, "conn-work-llm-1")

	memberWorkSink := hub.NewSocketSink("work", nil)
	memberWorkMember := &hub.LiveMember{
		ConnID: "conn-work-member-llm-1",
		UserID: memberID,
		OrgID:  orgID,
		Sink:   memberWorkSink,
	}
	memberWorkMember.SetUser(memberUser)
	liveHub.RegisterMember(memberWorkMember)
	defer liveHub.UnregisterMember(memberID, "conn-work-member-llm-1")

	drainAdminLLMConfig := func(s *hub.SocketSink) []hub.ServerFrame {
		var out []hub.ServerFrame
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == "admin_llm_config" {
				out = append(out, it.Frame)
			}
		}
		return out
	}

	// 1. SyncMember pushes admin_llm_config to admin Control and Work sockets,
	//    while non-admin Work sockets never receive provider or route records.
	if err := feed.SyncMember(ctx, controlMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(control): %v", err)
	}
	if err := feed.SyncMember(ctx, workMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work): %v", err)
	}
	if err := feed.SyncMember(ctx, memberWorkMember, memberUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(member-work): %v", err)
	}
	got := drainAdminLLMConfig(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Providers), `"openai"`) || !strings.Contains(string(got[0].Routes), `"monthly_spend_limit_usd":100`) {
		t.Fatalf("expected initial admin_llm_config frame on Control socket, got %+v", got)
	}
	gotWork := drainAdminLLMConfig(workSink)
	if len(gotWork) != 1 || !strings.Contains(string(gotWork[0].Providers), `"openai"`) || !strings.Contains(string(gotWork[0].Routes), `"monthly_spend_limit_usd":100`) {
		t.Fatalf("expected initial admin_llm_config frame on admin Work socket, got %+v", gotWork)
	}
	for _, f := range drainAdminLLMConfig(memberWorkSink) {
		if string(f.Providers) != "[]" || string(f.Routes) != "[]" {
			t.Fatalf("expected non-admin Work socket not to receive admin_llm_config records, got %+v", f)
		}
	}

	// 2. Real PostgreSQL NOTIFY guild_admin_llm_config pushes updated config to admin Control and Work sockets, never non-admin sockets.
	current.Store(llmSnap{
		providers: json.RawMessage(`[{"id":"p1","provider":"anthropic","protocol":"anthropic","base_url":"https://anthropic.example.com/v1","has_key":true}]`),
		routes:    json.RawMessage(`[{"model":"gpt-5","provider":"anthropic","enabled":true,"monthly_spend_limit_usd":500,"max_output_tokens":16384}]`),
	})
	if err := db.Notify(ctx, pool, "guild_admin_llm_config", `{"org_id":"`+orgID+`","target":"gpt-5","action":"upsert_route"}`); err != nil {
		t.Fatalf("db.Notify: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var notified, notifiedWork []hub.ServerFrame
	for time.Now().Before(deadline) {
		notified = append(notified, drainAdminLLMConfig(controlSink)...)
		notifiedWork = append(notifiedWork, drainAdminLLMConfig(workSink)...)
		if len(notified) > 0 && strings.Contains(string(notified[len(notified)-1].Routes), `"monthly_spend_limit_usd":500`) &&
			len(notifiedWork) > 0 && strings.Contains(string(notifiedWork[len(notifiedWork)-1].Routes), `"monthly_spend_limit_usd":500`) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(notified) == 0 || !strings.Contains(string(notified[len(notified)-1].Routes), `"monthly_spend_limit_usd":500`) {
		t.Fatalf("expected updated admin_llm_config frame on guild_admin_llm_config NOTIFY, got %+v", notified)
	}
	if len(notifiedWork) == 0 || !strings.Contains(string(notifiedWork[len(notifiedWork)-1].Routes), `"monthly_spend_limit_usd":500`) {
		t.Fatalf("expected updated admin_llm_config frame on admin Work socket on guild_admin_llm_config NOTIFY, got %+v", notifiedWork)
	}
	if gotMember := drainAdminLLMConfig(memberWorkSink); len(gotMember) != 0 {
		t.Fatalf("expected non-admin Work socket never to receive admin_llm_config NOTIFY, got %+v", gotMember)
	}

	// 3. HandleRoleChange demotion clears admin_llm_config; promotion restores it.
	demoted := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "member"}
	feed.HandleRoleChange(ctx, controlMember, adminUser, demoted)
	got = drainAdminLLMConfig(controlSink)
	if len(got) != 1 || string(got[0].Providers) != "[]" || string(got[0].Routes) != "[]" {
		t.Fatalf("expected empty admin_llm_config frame on demotion, got %+v", got)
	}
	feed.HandleRoleChange(ctx, controlMember, demoted, adminUser)
	got = drainAdminLLMConfig(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Routes), `"max_output_tokens":16384`) {
		t.Fatalf("expected restored admin_llm_config frame on promotion, got %+v", got)
	}

	// 4. HandleReconnect republishes admin_llm_config snapshot.
	feed.HandleReconnect()
	got = drainAdminLLMConfig(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Routes), `"max_output_tokens":16384`) {
		t.Fatalf("expected admin_llm_config frame on HandleReconnect, got %+v", got)
	}
}

func TestAdminIdentityPushControlOnlyAndNotify(t *testing.T) {
	ctx := context.Background()
	orgID := "018f0b7c-0000-7000-8000-000000000001"
	adminID := "018f0b7c-0000-7000-8000-000000000011"
	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}

	type identitySnap struct {
		providers json.RawMessage
		tokens    json.RawMessage
		baseURL   string
	}
	var current atomic.Value
	current.Store(identitySnap{
		providers: json.RawMessage(`[{"id":"p1","slug":"okta","name":"Okta","protocol":"oidc","enabled":true,"is_default":true,"source":"db","config":{},"has_secret":true,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}]`),
		tokens:    json.RawMessage(`[{"id":"018f0b7c-0000-7000-8000-000000000098","org_id":"018f0b7c-0000-7000-8000-000000000001","name":"Okta SCIM","token_prefix":"gscim_abcd1234…","created_at":"2026-01-01T00:00:00Z"}]`),
		baseURL:   "https://guild.example.com/scim/v2",
	})

	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, nil, nil, hub.SnapshotProviders{
		AdminIdentity: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, string, error) {
			s := current.Load().(identitySnap)
			return s.providers, s.tokens, s.baseURL, nil
		},
	}, nil)

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID: "conn-control-id-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   controlSink,
	}
	controlMember.SetUser(adminUser)
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(adminID, "conn-control-id-1")

	workSink := hub.NewSocketSink("work", nil)
	workMember := &hub.LiveMember{
		ConnID: "conn-work-id-1",
		UserID: adminID,
		OrgID:  orgID,
		Sink:   workSink,
	}
	workMember.SetUser(adminUser)
	liveHub.RegisterMember(workMember)
	defer liveHub.UnregisterMember(adminID, "conn-work-id-1")

	drainAdminIdentity := func(s *hub.SocketSink) []hub.ServerFrame {
		var out []hub.ServerFrame
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == "admin_identity" {
				out = append(out, it.Frame)
			}
		}
		return out
	}

	// 1. SyncMember pushes admin_identity strictly to Control socket, never Work socket.
	if err := feed.SyncMember(ctx, controlMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(control): %v", err)
	}
	if err := feed.SyncMember(ctx, workMember, adminUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(work): %v", err)
	}
	got := drainAdminIdentity(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Providers), `"okta"`) || !strings.Contains(string(got[0].SCIMTokens), `"Okta SCIM"`) || got[0].SCIMBaseURL != "https://guild.example.com/scim/v2" {
		t.Fatalf("expected initial admin_identity frame on Control socket, got %+v", got)
	}
	if gotWork := drainAdminIdentity(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive admin_identity, got %+v", gotWork)
	}

	// 2. PushAdminIdentity pushes updated providers & SCIM tokens to Control socket only.
	current.Store(identitySnap{
		providers: json.RawMessage(`[{"id":"p2","slug":"entra-saml","name":"Microsoft Entra ID","protocol":"saml","enabled":true,"is_default":true,"source":"db","config":{},"has_secret":false,"created_at":"2026-01-02T00:00:00Z","updated_at":"2026-01-02T00:00:00Z"}]`),
		tokens:    json.RawMessage(`[]`),
		baseURL:   "https://guild.example.com/scim/v2",
	})
	feed.PushAdminIdentity(ctx, orgID)
	got = drainAdminIdentity(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Providers), `"entra-saml"`) || string(got[0].SCIMTokens) != "[]" {
		t.Fatalf("expected updated admin_identity frame on PushAdminIdentity, got %+v", got)
	}
	if gotWork := drainAdminIdentity(workSink); len(gotWork) != 0 {
		t.Fatalf("expected Work socket never to receive PushAdminIdentity, got %+v", gotWork)
	}

	// 3. HandleRoleChange demotion clears admin_identity; promotion restores it.
	demoted := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "member"}
	feed.HandleRoleChange(ctx, controlMember, adminUser, demoted)
	got = drainAdminIdentity(controlSink)
	if len(got) != 1 || string(got[0].Providers) != "[]" || string(got[0].SCIMTokens) != "[]" || got[0].SCIMBaseURL != "" {
		t.Fatalf("expected empty admin_identity frame on demotion, got %+v", got)
	}
	feed.HandleRoleChange(ctx, controlMember, demoted, adminUser)
	got = drainAdminIdentity(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Providers), `"entra-saml"`) {
		t.Fatalf("expected restored admin_identity frame on promotion, got %+v", got)
	}

	// 4. HandleReconnect republishes admin_identity snapshot.
	feed.HandleReconnect()
	got = drainAdminIdentity(controlSink)
	if len(got) != 1 || !strings.Contains(string(got[0].Providers), `"entra-saml"`) {
		t.Fatalf("expected admin_identity frame on HandleReconnect, got %+v", got)
	}
}

func TestSpaceFramesLiveNotifyAndVisibility(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	resetBus := db.SetDefaultBus(b)
	t.Cleanup(resetBus)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	privateSpaceID := crypto.UUIDv7()
	docID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceUser := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bobUser := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{
		ConnID: "conn-space-alice",
		UserID: aliceID,
		OrgID:  orgID,
		Sink:   aliceSink,
	}
	aliceMember.SetUser(aliceUser)
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-space-alice")

	bobSink := hub.NewSocketSink("control", nil)
	bobMember := &hub.LiveMember{
		ConnID: "conn-space-bob",
		UserID: bobID,
		OrgID:  orgID,
		Sink:   bobSink,
	}
	bobMember.SetUser(bobUser)
	liveHub.RegisterMember(bobMember)
	defer liveHub.UnregisterMember(bobID, "conn-space-bob")

	// Alice sees privateSpaceID; Bob sees an empty list.
	// Track live can_create state per user so tests cover initial sync, settings updates, and role changes.
	var canCreateMu sync.RWMutex
	membersCanCreate := false
	bobIsAdmin := false
	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		Spaces: func(_ context.Context, _ string, userID string) (json.RawMessage, error) {
			if userID == aliceID {
				return json.RawMessage(`[{"id":"` + privateSpaceID + `","name":"Private Notes"}]`), nil
			}
			return json.RawMessage(`[]`), nil
		},
		CanCreateSpace: func(_ context.Context, _ string, userID string) (bool, error) {
			canCreateMu.RLock()
			defer canCreateMu.RUnlock()
			if userID == bobID && bobIsAdmin {
				return true, nil
			}
			return membersCanCreate, nil
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	drainTypes := func(s *hub.SocketSink) []hub.ServerFrame {
		items, _, _, _, _, _ := s.Drain()
		out := make([]hub.ServerFrame, 0, len(items))
		for _, it := range items {
			out = append(out, it.Frame)
		}
		return out
	}

	// 1. Initial sync pushes space_list with can_create=false to both Work and Control surfaces.
	if err := feed.SyncMember(ctx, aliceMember, aliceUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(alice): %v", err)
	}
	if err := feed.SyncMember(ctx, bobMember, bobUser, hub.SyncRequest{}); err != nil {
		t.Fatalf("SyncMember(bob): %v", err)
	}
	aliceInit := drainTypes(aliceSink)
	bobInit := drainTypes(bobSink)
	foundAliceList := false
	for _, f := range aliceInit {
		if f.Type == "space_list" && strings.Contains(string(f.Spaces), privateSpaceID) {
			if f.CanCreate == nil || *f.CanCreate {
				t.Fatalf("expected alice initial space_list can_create=false, got %v", f.CanCreate)
			}
			raw, err := hub.SerializeServerFrame(f)
			if err != nil {
				t.Fatalf("SerializeServerFrame(space_list): %v", err)
			}
			if !strings.Contains(string(raw), `"can_create":false`) {
				t.Fatalf("expected serialized space_list to contain can_create:false, got %s", string(raw))
			}
			foundAliceList = true
		}
	}
	if !foundAliceList {
		t.Fatalf("alice did not receive initial space_list: %+v", aliceInit)
	}
	foundBobList := false
	for _, f := range bobInit {
		if f.Type == "space_list" && string(f.Spaces) == "[]" {
			if f.CanCreate == nil || *f.CanCreate {
				t.Fatalf("expected bob initial space_list can_create=false, got %v", f.CanCreate)
			}
			foundBobList = true
		}
	}
	if !foundBobList {
		t.Fatalf("bob did not receive initial empty space_list: %+v", bobInit)
	}

	// 2. guild_spaces document_status event: Alice receives space_list + space_event(document_updated);
	// Bob receives space_list but NOT space_event for Alice's private space.
	payload := `{"org_id":"` + orgID + `","space_id":"` + privateSpaceID + `","document_id":"` + docID + `","action":"document_status","status":"ready"}`
	if err := db.Notify(ctx, nil, "guild_spaces", payload); err != nil {
		t.Fatalf("db.Notify(guild_spaces): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	var aliceEvent *hub.ServerFrame
	for _, f := range drainTypes(aliceSink) {
		if f.Type == "space_event" {
			cp := f
			aliceEvent = &cp
		}
	}
	if aliceEvent == nil || aliceEvent.Kind != "document_updated" || aliceEvent.SpaceID != privateSpaceID || aliceEvent.DocumentID != docID || aliceEvent.Status != "ready" {
		t.Fatalf("expected document_updated space_event for alice, got %+v", aliceEvent)
	}
	for _, f := range drainTypes(bobSink) {
		if f.Type == "space_event" {
			t.Fatalf("bob should not receive space_event for private space, got %+v", f)
		}
	}

	// 3. settings_updated pushes updated can_create=true on space_list and space_event with space_id="".
	canCreateMu.Lock()
	membersCanCreate = true
	canCreateMu.Unlock()
	if err := db.Notify(ctx, nil, "guild_spaces", `{"org_id":"`+orgID+`","action":"settings_updated","status":"idle"}`); err != nil {
		t.Fatalf("db.Notify(settings_updated): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(settings): %v", err)
	}
	sawSettings := false
	sawCanCreateTrue := false
	for _, f := range drainTypes(bobSink) {
		if f.Type == "space_list" && f.CanCreate != nil && *f.CanCreate {
			raw, err := hub.SerializeServerFrame(f)
			if err != nil {
				t.Fatalf("SerializeServerFrame(space_list true): %v", err)
			}
			if !strings.Contains(string(raw), `"can_create":true`) {
				t.Fatalf("expected serialized space_list to contain can_create:true, got %s", string(raw))
			}
			sawCanCreateTrue = true
		}
		if f.Type == "space_event" && f.Kind == "settings_updated" {
			raw, err := hub.SerializeServerFrame(f)
			if err != nil {
				t.Fatalf("SerializeServerFrame(settings_updated): %v", err)
			}
			if !strings.Contains(string(raw), `"space_id":""`) {
				t.Fatalf("expected space_id field on settings_updated frame, got %s", string(raw))
			}
			sawSettings = true
		}
	}
	if !sawSettings {
		t.Fatalf("expected settings_updated space_event on control socket")
	}
	if !sawCanCreateTrue {
		t.Fatalf("expected space_list with can_create=true after settings_updated")
	}

	// 4. guild_workspace member part refreshes space_list with can_create.
	_ = drainTypes(aliceSink)
	if err := db.Notify(ctx, nil, "guild_workspace", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","parts":["member"]}`); err != nil {
		t.Fatalf("db.Notify(guild_workspace): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(member): %v", err)
	}
	sawMemberRefresh := false
	for _, f := range drainTypes(aliceSink) {
		if f.Type == "space_list" && f.CanCreate != nil && *f.CanCreate {
			sawMemberRefresh = true
		}
	}
	if !sawMemberRefresh {
		t.Fatalf("expected guild_workspace member part to refresh space_list with can_create=true")
	}

	// 5. HandleRoleChange refreshes space_list with updated can_create (admin promotion under admins-only policy).
	canCreateMu.Lock()
	membersCanCreate = false
	bobIsAdmin = true
	canCreateMu.Unlock()
	adminBob := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "admin"}
	feed.HandleRoleChange(ctx, bobMember, bobUser, adminBob)
	sawRoleRefresh := false
	for _, f := range drainTypes(bobSink) {
		if f.Type == "space_list" && f.CanCreate != nil && *f.CanCreate {
			sawRoleRefresh = true
		}
	}
	if !sawRoleRefresh {
		t.Fatalf("expected HandleRoleChange to refresh space_list with can_create=true")
	}
}

func TestSpaceEventProjectSpaceAuthAndSnapshots(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	resetBus := db.SetDefaultBus(b)
	t.Cleanup(resetBus)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	projectSpaceID := crypto.UUIDv7()
	docID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceUser := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	aliceMember := &hub.LiveMember{
		ConnID: "conn-proj-space-alice",
		UserID: aliceID,
		OrgID:  orgID,
		Sink:   aliceSink,
	}
	aliceMember.SetUser(aliceUser)
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-proj-space-alice")

	bobSink := hub.NewSocketSink("work", nil)
	bobUser := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	bobMember := &hub.LiveMember{
		ConnID: "conn-proj-space-bob",
		UserID: bobID,
		OrgID:  orgID,
		Sink:   bobSink,
	}
	bobMember.SetUser(bobUser)
	liveHub.RegisterMember(bobMember)
	defer liveHub.UnregisterMember(bobID, "conn-proj-space-bob")

	spaceJSON := json.RawMessage(`{"id":"` + projectSpaceID + `","name":"Project Workspace","kind":"project"}`)
	docJSON := json.RawMessage(`{"id":"` + docID + `","space_id":"` + projectSpaceID + `","title":"Spec","status":"ready"}`)
	versionJSON := json.RawMessage(`{"id":"018f0b7c-0000-7000-8000-000000000202","document_id":"` + docID + `","version_num":2}`)
	foldersJSON := json.RawMessage(`[{"id":"018f0b7c-0000-7000-8000-000000000201","name":"Docs"}]`)
	docsJSON := json.RawMessage(`[{"id":"` + docID + `","space_id":"` + projectSpaceID + `","title":"Spec","status":"ready"}]`)
	settingsJSON := json.RawMessage(`{"creation_policy":"members","reindex_status":"idle"}`)

	// Standalone space_list is empty for both Alice and Bob, while CanViewSpace authorizes Alice for projectSpaceID.
	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		Spaces: func(_ context.Context, _ string, _ string) (json.RawMessage, error) {
			return json.RawMessage(`[]`), nil
		},
		CanViewSpace: func(_ context.Context, _, userID, spaceID string) (bool, error) {
			return userID == aliceID && spaceID == projectSpaceID, nil
		},
		SpaceEventSnapshot: func(_ context.Context, _, userID, spaceID, documentID, kind string) (hub.SpaceEventSnapshotPayload, error) {
			switch kind {
			case "document_updated":
				if userID == aliceID && spaceID == projectSpaceID && documentID == docID {
					return hub.SpaceEventSnapshotPayload{
						Space:    spaceJSON,
						Document: docJSON,
						Version:  versionJSON,
						Folders:  foldersJSON,
						Markdown: hub.StrPtr("# Spec\n\nUpdated body"),
					}, nil
				}
			case "folder_updated":
				if userID == aliceID && spaceID == projectSpaceID {
					return hub.SpaceEventSnapshotPayload{
						Space:     spaceJSON,
						Folders:   foldersJSON,
						Documents: docsJSON,
					}, nil
				}
			case "space_updated":
				if userID == aliceID && spaceID == projectSpaceID {
					return hub.SpaceEventSnapshotPayload{
						Space: spaceJSON,
					}, nil
				}
			case "settings_updated":
				return hub.SpaceEventSnapshotPayload{
					Settings: settingsJSON,
				}, nil
			}
			return hub.SpaceEventSnapshotPayload{}, nil
		},
	}, nil)
	feed.Start()
	defer feed.Close()

	drainTypes := func(s *hub.SocketSink) []hub.ServerFrame {
		items, _, _, _, _, _ := s.Drain()
		out := make([]hub.ServerFrame, 0, len(items))
		for _, it := range items {
			out = append(out, it.Frame)
		}
		return out
	}

	// 1. Project Space document_updated reaches Alice (via CanViewSpace) with authoritative snapshot fields;
	// Bob does not receive space_event, and both keep an empty standalone space_list.
	docPayload := `{"org_id":"` + orgID + `","space_id":"` + projectSpaceID + `","document_id":"` + docID + `","action":"document_updated","status":"ready"}`
	if err := db.Notify(ctx, nil, "guild_spaces", docPayload); err != nil {
		t.Fatalf("db.Notify(document_updated): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(document_updated): %v", err)
	}

	var aliceDocEvent *hub.ServerFrame
	var sawAliceEmptyList bool
	for _, f := range drainTypes(aliceSink) {
		if f.Type == "space_list" && string(f.Spaces) == "[]" {
			sawAliceEmptyList = true
		}
		if f.Type == "space_event" {
			cp := f
			aliceDocEvent = &cp
		}
	}
	if !sawAliceEmptyList {
		t.Fatalf("expected alice standalone space_list to remain []")
	}
	if aliceDocEvent == nil {
		t.Fatalf("expected authorized project space viewer alice to receive space_event")
	}
	if aliceDocEvent.Kind != "document_updated" || aliceDocEvent.SpaceID != projectSpaceID || aliceDocEvent.DocumentID != docID {
		t.Fatalf("unexpected space_event metadata: %+v", aliceDocEvent)
	}
	if string(aliceDocEvent.Space) != string(spaceJSON) || string(aliceDocEvent.Document) != string(docJSON) ||
		string(aliceDocEvent.Version) != string(versionJSON) ||
		string(aliceDocEvent.Folders) != string(foldersJSON) ||
		aliceDocEvent.Markdown == nil || *aliceDocEvent.Markdown != "# Spec\n\nUpdated body" {
		t.Fatalf("expected snapshot fields on space_event, got space=%s doc=%s version=%s folders=%s markdown=%v",
			string(aliceDocEvent.Space), string(aliceDocEvent.Document), string(aliceDocEvent.Version), string(aliceDocEvent.Folders), aliceDocEvent.Markdown)
	}
	for _, f := range drainTypes(bobSink) {
		if f.Type == "space_event" {
			t.Fatalf("unauthorized user bob should not receive project space_event, got %+v", f)
		}
	}

	// 1b. folder_updated forwards both folders and documents snapshots to Alice only.
	folderPayload := `{"org_id":"` + orgID + `","space_id":"` + projectSpaceID + `","action":"tree_reordered"}`
	if err := db.Notify(ctx, nil, "guild_spaces", folderPayload); err != nil {
		t.Fatalf("db.Notify(tree_reordered): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(tree_reordered): %v", err)
	}
	var aliceFolderEvent *hub.ServerFrame
	for _, f := range drainTypes(aliceSink) {
		if f.Type == "space_event" {
			cp := f
			aliceFolderEvent = &cp
		}
	}
	if aliceFolderEvent == nil || aliceFolderEvent.Kind != "folder_updated" ||
		string(aliceFolderEvent.Folders) != string(foldersJSON) ||
		string(aliceFolderEvent.Documents) != string(docsJSON) {
		t.Fatalf("expected folder_updated event with folders and documents for alice, got %+v", aliceFolderEvent)
	}
	for _, f := range drainTypes(bobSink) {
		if f.Type == "space_event" {
			t.Fatalf("unauthorized user bob should not receive folder_updated event, got %+v", f)
		}
	}

	// 2. access_updated normalizes to space_updated and carries the updated space snapshot to Alice only.
	accessPayload := `{"org_id":"` + orgID + `","space_id":"` + projectSpaceID + `","action":"access_updated"}`
	if err := db.Notify(ctx, nil, "guild_spaces", accessPayload); err != nil {
		t.Fatalf("db.Notify(access_updated): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(access_updated): %v", err)
	}
	var aliceSpaceUpdated *hub.ServerFrame
	for _, f := range drainTypes(aliceSink) {
		if f.Type == "space_event" {
			cp := f
			aliceSpaceUpdated = &cp
		}
	}
	if aliceSpaceUpdated == nil || aliceSpaceUpdated.Kind != "space_updated" || string(aliceSpaceUpdated.Space) != string(spaceJSON) {
		t.Fatalf("expected space_updated event with space snapshot for alice, got %+v", aliceSpaceUpdated)
	}
	for _, f := range drainTypes(bobSink) {
		if f.Type == "space_event" {
			t.Fatalf("unauthorized user bob should not receive space_updated event, got %+v", f)
		}
	}

	// 3. settings_updated carries settings snapshot payload.
	if err := db.Notify(ctx, nil, "guild_spaces", `{"org_id":"`+orgID+`","action":"settings_updated"}`); err != nil {
		t.Fatalf("db.Notify(settings_updated): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(settings_updated): %v", err)
	}
	var settingsEv *hub.ServerFrame
	for _, f := range drainTypes(aliceSink) {
		if f.Type == "space_event" && f.Kind == "settings_updated" {
			cp := f
			settingsEv = &cp
		}
	}
	if settingsEv == nil || string(settingsEv.Settings) != string(settingsJSON) {
		t.Fatalf("expected settings_updated event with settings snapshot, got %+v", settingsEv)
	}
}

func TestFeedForwarder_SpaceEventEmptyMarkdownExplicit(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	resetBus := db.SetDefaultBus(b)
	t.Cleanup(resetBus)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	spaceID := crypto.UUIDv7()
	docID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{
		ConnID: "conn-empty-md-alice",
		UserID: aliceID,
		OrgID:  orgID,
		Sink:   aliceSink,
	}
	aliceMember.SetUser(&auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"})
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-empty-md-alice")

	var snapshotMu sync.Mutex
	var snapshotMD *string
	setSnapshotMD := func(v *string) {
		snapshotMu.Lock()
		snapshotMD = v
		snapshotMu.Unlock()
	}
	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		CanViewSpace: func(_ context.Context, _, userID, sid string) (bool, error) {
			return userID == aliceID && sid == spaceID, nil
		},
		SpaceEventSnapshot: func(_ context.Context, _, _, _, _, _ string) (hub.SpaceEventSnapshotPayload, error) {
			snapshotMu.Lock()
			md := snapshotMD
			snapshotMu.Unlock()
			return hub.SpaceEventSnapshotPayload{
				Markdown: md,
			}, nil
		},
	}, nil)
	feed.Start()
	defer feed.Close()

	// 1. Cleared/empty markdown ("") is delivered as non-nil *"" and serializes `"markdown":""`.
	setSnapshotMD(hub.StrPtr(""))
	payload := `{"org_id":"` + orgID + `","space_id":"` + spaceID + `","document_id":"` + docID + `","action":"document_updated","status":"ready"}`
	if err := db.Notify(ctx, nil, "guild_spaces", payload); err != nil {
		t.Fatalf("db.Notify(empty md): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(empty md): %v", err)
	}
	items, _, _, _, _, _ := aliceSink.Drain()
	var emptyEv *hub.ServerFrame
	for _, it := range items {
		if it.Frame.Type == "space_event" {
			cp := it.Frame
			emptyEv = &cp
		}
	}
	if emptyEv == nil {
		t.Fatalf("expected space_event for cleared markdown")
	}
	if emptyEv.Markdown == nil || *emptyEv.Markdown != "" {
		t.Fatalf("expected non-nil empty markdown pointer, got %v", emptyEv.Markdown)
	}
	raw, err := hub.SerializeServerFrame(*emptyEv)
	if err != nil {
		t.Fatalf("SerializeServerFrame(empty md): %v", err)
	}
	if !strings.Contains(string(raw), `"markdown":""`) {
		t.Fatalf("expected serialized JSON to contain \"markdown\":\"\", got %s", string(raw))
	}

	// 2. Nil markdown omits `"markdown"` from JSON.
	setSnapshotMD(nil)
	if err := db.Notify(ctx, nil, "guild_spaces", payload); err != nil {
		t.Fatalf("db.Notify(nil md): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(nil md): %v", err)
	}
	items, _, _, _, _, _ = aliceSink.Drain()
	var nilEv *hub.ServerFrame
	for _, it := range items {
		if it.Frame.Type == "space_event" {
			cp := it.Frame
			nilEv = &cp
		}
	}
	if nilEv == nil {
		t.Fatalf("expected space_event for nil markdown")
	}
	if nilEv.Markdown != nil {
		t.Fatalf("expected nil markdown pointer when unavailable, got %q", *nilEv.Markdown)
	}
	rawNil, err := hub.SerializeServerFrame(*nilEv)
	if err != nil {
		t.Fatalf("SerializeServerFrame(nil md): %v", err)
	}
	if strings.Contains(string(rawNil), `"markdown"`) {
		t.Fatalf("expected serialized JSON to omit \"markdown\" when nil, got %s", string(rawNil))
	}
}

// TestWebSocketSyncDecoupledFromReaderAndCatalogs verifies that:
// 1. A slow workspace catalog provider does not block ping/pong or thread_state delivery.
// 2. Subsequent chat_id=="" syncs on an already-synced socket do not re-fetch catalogs.
// 3. Transient session validation errors keep the socket open instead of sending session_revoked.
func TestWebSocketSyncDecoupledFromReaderAndCatalogs(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)
	chat, err := store.CreateChat(ctx, orgID, alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("create chat: %v", err)
	}

	blockApps := make(chan struct{})
	appsStarted := make(chan struct{}, 4)
	var appsCalls atomic.Int32

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{
		Apps: func(pctx context.Context, _, _ string) (json.RawMessage, error) {
			appsCalls.Add(1)
			select {
			case appsStarted <- struct{}{}:
			default:
			}
			select {
			case <-blockApps:
				return json.RawMessage(`[]`), nil
			case <-pctx.Done():
				return nil, pctx.Err()
			}
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	tok := "tok-transient"
	sessHash := crypto.SHA256HexString(tok)
	var transientFail atomic.Bool
	validator := &transientMockValidator{
		sessionHash:   sessHash,
		user:          alice,
		expiresAt:     time.Now().Add(time.Hour),
		transientFail: &transientFail,
	}

	tickets := hub.NewTicketStore("test-secret", b)
	t.Cleanup(tickets.Close)
	wsHandler := hub.NewHandler(liveHub, tickets, feed, store, nil,
		hub.WithSessionValidator(validator),
		hub.WithRevalidateInterval(10*time.Second),
	)
	mux := http.NewServeMux()
	wsHandler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("mint ticket: err=%v resp=%v", err, resp)
	}
	var minted struct {
		Ticket string `json:"ticket"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&minted)
	_ = resp.Body.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws?ticket=" + minted.Ticket
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()

	readFrame := func() hub.ServerFrame {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws frame: %v", err)
		}
		var f hub.ServerFrame
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatalf("unmarshal frame: %v", err)
		}
		return f
	}

	if f := readFrame(); f.Type != "hello" {
		t.Fatalf("expected hello, got %+v", f)
	}

	// Send initial sync + ping while Apps catalog provider is still blocked.
	if err := conn.WriteJSON(map[string]any{"type": "sync", "chat_id": chat.ID}); err != nil {
		t.Fatalf("send sync: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("send ping: %v", err)
	}

	// Both pong and thread_state must arrive BEFORE blockApps is released!
	var sawPong, sawState, sawDone bool
	for !(sawPong && sawState && sawDone) {
		f := readFrame()
		switch f.Type {
		case "pong":
			sawPong = true
		case "thread_state":
			if f.ChatID == chat.ID {
				sawState = true
			}
		case "sync_done":
			if f.ChatID == chat.ID {
				sawDone = true
			}
		}
	}

	// Wait for Apps provider to have started, then unblock it and observe app_list.
	select {
	case <-appsStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected async Apps catalog provider to start")
	}
	close(blockApps)
	for {
		f := readFrame()
		if f.Type == "app_list" {
			break
		}
	}

	// Subsequent chat_id=="" sync must NOT re-run workspace catalogs, and a transient
	// DB error during session revalidation must keep the socket open.
	transientFail.Store(true)
	if err := conn.WriteJSON(map[string]any{"type": "sync", "chat_id": ""}); err != nil {
		t.Fatalf("send empty sync: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "ping"}); err != nil {
		t.Fatalf("send second ping: %v", err)
	}
	for {
		f := readFrame()
		if f.Type == "auth_required" {
			t.Fatalf("transient validation error must not trigger auth_required")
		}
		if f.Type == "pong" {
			break
		}
	}
	if got := appsCalls.Load(); got != 1 {
		t.Fatalf("expected Apps catalog provider to run once per connection, ran %d times", got)
	}
}

func TestWorkspaceCatalogHydrationRetriesFailedProvider(t *testing.T) {
	ctx := context.Background()
	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	var appsCalls, projectCalls atomic.Int32
	var failApps atomic.Bool
	failApps.Store(true)

	feed := hub.NewFeedForwarder(liveHub, nil, nil, hub.SnapshotProviders{
		Apps: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			appsCalls.Add(1)
			if failApps.Load() {
				return nil, errors.New("transient apps outage")
			}
			return json.RawMessage(`[{"id":"app-1"}]`), nil
		},
		Projects: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			projectCalls.Add(1)
			return json.RawMessage(`[{"id":"project-1"}]`), json.RawMessage(`[]`), nil
		},
	}, nil)

	user := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: crypto.UUIDv7(),
		Email: "alice@example.com",
		Role:  "member",
	}
	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  user.ID,
		OrgID:   user.OrgID,
		Surface: "work",
		Sink:    sink,
	}
	member.SetUser(user)

	drainFrameTypes := func() map[string]int {
		items, _, _, _, _, _ := sink.Drain()
		counts := make(map[string]int)
		for _, it := range items {
			counts[it.Frame.Type]++
		}
		return counts
	}

	// First sync: Apps fails, Projects succeeds.
	if err := feed.SyncMember(ctx, member, user, hub.SyncRequest{}); err != nil {
		t.Fatalf("first SyncMember: %v", err)
	}
	got := drainFrameTypes()
	if got["app_list"] != 0 {
		t.Fatalf("failed Apps provider must not send app_list, got %v", got)
	}
	if got["project_list"] != 1 {
		t.Fatalf("expected one project_list frame, got %v", got)
	}
	if appsCalls.Load() != 1 || projectCalls.Load() != 1 {
		t.Fatalf("after first sync expected apps=1 projects=1, got apps=%d projects=%d", appsCalls.Load(), projectCalls.Load())
	}

	// Second sync: only the failed Apps provider retries and succeeds.
	failApps.Store(false)
	if err := feed.SyncMember(ctx, member, user, hub.SyncRequest{}); err != nil {
		t.Fatalf("second SyncMember: %v", err)
	}
	got = drainFrameTypes()
	if got["app_list"] != 1 {
		t.Fatalf("expected retried app_list frame, got %v", got)
	}
	if got["project_list"] != 0 {
		t.Fatalf("successful project_list provider must not be resent, got %v", got)
	}
	if appsCalls.Load() != 2 || projectCalls.Load() != 1 {
		t.Fatalf("after retry expected apps=2 projects=1, got apps=%d projects=%d", appsCalls.Load(), projectCalls.Load())
	}

	// Third sync: all providers hydrated, so no provider runs again.
	if err := feed.SyncMember(ctx, member, user, hub.SyncRequest{}); err != nil {
		t.Fatalf("third SyncMember: %v", err)
	}
	if got = drainFrameTypes(); len(got) != 0 {
		t.Fatalf("expected no catalog frames after full hydration, got %v", got)
	}
	if appsCalls.Load() != 2 || projectCalls.Load() != 1 {
		t.Fatalf("after full hydration expected apps=2 projects=1, got apps=%d projects=%d", appsCalls.Load(), projectCalls.Load())
	}
}

func TestWorkspaceCatalogHydrationAutomaticallyRetriesFailedProvider(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	var appsCalls, projectCalls atomic.Int32

	feed := hub.NewFeedForwarder(liveHub, nil, nil, hub.SnapshotProviders{
		Apps: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			if appsCalls.Add(1) == 1 {
				return nil, errors.New("transient apps outage")
			}
			return json.RawMessage(`[{"id":"app-1"}]`), nil
		},
		Projects: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			projectCalls.Add(1)
			return json.RawMessage(`[{"id":"project-1"}]`), json.RawMessage(`[]`), nil
		},
	}, nil)

	user := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: crypto.UUIDv7(),
		Email: "alice@example.com",
		Role:  "member",
	}
	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  user.ID,
		OrgID:   user.OrgID,
		Surface: "work",
		Sink:    sink,
	}
	member.SetUser(user)

	done := make(chan struct{})
	go func() {
		defer close(done)
		feed.PushWorkspaceSnapshot(ctx, member, user)
	}()

	var sawApp bool
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "app_list" {
				sawApp = true
			}
		}
		if sawApp {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawApp {
		t.Fatal("expected automatic retry to send app_list without another sync")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PushWorkspaceSnapshot did not return after hydration completed")
	}
	if appsCalls.Load() != 2 {
		t.Fatalf("expected Apps provider to run twice, ran %d times", appsCalls.Load())
	}
	if projectCalls.Load() != 1 {
		t.Fatalf("expected successful Projects provider to run once, ran %d times", projectCalls.Load())
	}
}

func TestWorkspaceCatalogHydrationRetryStopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	var appsCalls atomic.Int32
	feed := hub.NewFeedForwarder(liveHub, nil, nil, hub.SnapshotProviders{
		Apps: func(_ context.Context, _, _ string) (json.RawMessage, error) {
			appsCalls.Add(1)
			return nil, errors.New("apps outage")
		},
	}, nil)

	user := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: crypto.UUIDv7(),
		Email: "alice@example.com",
		Role:  "member",
	}
	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  user.ID,
		OrgID:   user.OrgID,
		Surface: "work",
		Sink:    sink,
	}
	member.SetUser(user)

	done := make(chan struct{})
	go func() {
		defer close(done)
		feed.PushWorkspaceSnapshot(ctx, member, user)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for appsCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if appsCalls.Load() == 0 {
		t.Fatal("expected Apps provider initial attempt")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PushWorkspaceSnapshot did not stop after context cancellation")
	}
	after := appsCalls.Load()
	time.Sleep(350 * time.Millisecond)
	if got := appsCalls.Load(); got != after {
		t.Fatalf("retry continued after context ended: calls went from %d to %d", after, got)
	}
}

type transientMockValidator struct {
	sessionHash   string
	user          *auth.User
	expiresAt     time.Time
	transientFail *atomic.Bool
}

func (v *transientMockValidator) ValidateSession(_ context.Context, sessionHash string) (*auth.User, time.Time, error) {
	if sessionHash != v.sessionHash {
		return nil, time.Time{}, errors.New("invalid session")
	}
	if v.transientFail.Load() {
		return nil, time.Time{}, fmt.Errorf("%w: db timeout", hub.ErrValidationTransient)
	}
	cp := *v.user
	return &cp, v.expiresAt, nil
}

func TestFeedForwarderAdminIntegrationsRefreshSkipsMembersFetchesOnceRetriesAndDoesNotQueueBehindConnections(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	t.Cleanup(db.SetDefaultBus(b))

	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	memberID := crypto.UUIDv7()
	adminUser := &auth.User{ID: adminID, OrgID: orgID, Email: "admin@example.com", Role: "admin"}
	memberUser := &auth.User{ID: memberID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	blockConnRefresh := make(chan struct{})
	connRefreshStarted := make(chan struct{}, 4)
	var adminCalls atomic.Int32
	var memberCalledForAdmin atomic.Bool

	liveHub := hub.NewLiveHub()
	feed := hub.NewFeedForwarder(liveHub, nil, notifyHub, hub.SnapshotProviders{
		MemberConnections: func(pctx context.Context, _, _ string) (int, json.RawMessage, error) {
			select {
			case connRefreshStarted <- struct{}{}:
			default:
			}
			select {
			case <-blockConnRefresh:
			case <-pctx.Done():
				return 0, nil, pctx.Err()
			}
			return 0, json.RawMessage(`[]`), nil
		},
		AdminIntegrations: func(_ context.Context, _, userID string) (json.RawMessage, error) {
			if userID == memberID {
				memberCalledForAdmin.Store(true)
			}
			n := adminCalls.Add(1)
			if n == 1 {
				return nil, errors.New("transient gateway error")
			}
			return json.RawMessage(`[{"name":"crm","discovered_tools":[{"name":"t1"},{"name":"t2"}]}]`), nil
		},
	}, nil)
	feed.Start()
	defer func() {
		close(blockConnRefresh)
		feed.Close()
	}()

	// Register two unified admin sockets (e.g., desktop + browser tab) and one unified non-admin socket.
	adminSink1 := hub.NewSocketSink("", nil)
	adminMember1 := &hub.LiveMember{ConnID: "conn-admin-1", UserID: adminID, OrgID: orgID, Sink: adminSink1}
	adminMember1.SetUser(adminUser)
	liveHub.RegisterMember(adminMember1)
	defer liveHub.UnregisterMember(adminID, "conn-admin-1")

	adminSink2 := hub.NewSocketSink("control", nil)
	adminMember2 := &hub.LiveMember{ConnID: "conn-admin-2", UserID: adminID, OrgID: orgID, Sink: adminSink2}
	adminMember2.SetUser(adminUser)
	liveHub.RegisterMember(adminMember2)
	defer liveHub.UnregisterMember(adminID, "conn-admin-2")

	memberSink := hub.NewSocketSink("", nil)
	normalMember := &hub.LiveMember{ConnID: "conn-member-1", UserID: memberID, OrgID: orgID, Sink: memberSink}
	normalMember.SetUser(memberUser)
	liveHub.RegisterMember(normalMember)
	defer liveHub.UnregisterMember(memberID, "conn-member-1")

	// Start a blocked org-wide member_connections refresh first, then emit guild_admin_integrations.
	if err := db.Notify(ctx, nil, "guild_member_connections", `{"org_id":"`+orgID+`"}`); err != nil {
		t.Fatalf("publish guild_member_connections: %v", err)
	}
	select {
	case <-connRefreshStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("expected blocked member_connections refresh to start")
	}

	if err := db.Notify(ctx, nil, "guild_admin_integrations", `{"org_id":"`+orgID+`","slug":"crm","action":"probe_integration"}`); err != nil {
		t.Fatalf("publish guild_admin_integrations: %v", err)
	}

	drainType := func(s *hub.SocketSink, frameType string) []hub.ServerFrame {
		var out []hub.ServerFrame
		items, _, _, _, _, _ := s.Drain()
		for _, it := range items {
			if it.Frame.Type == frameType {
				out = append(out, it.Frame)
			}
		}
		return out
	}

	var got1, got2 []hub.ServerFrame
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got1 = append(got1, drainType(adminSink1, "admin_integrations")...)
		got2 = append(got2, drainType(adminSink2, "admin_integrations")...)
		if len(got1) > 0 && len(got2) > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(got1) != 1 || len(got2) != 1 {
		t.Fatalf("expected admin_integrations pushed to both admin sockets while member_connections is blocked; got1=%d got2=%d", len(got1), len(got2))
	}
	if !strings.Contains(string(got1[0].Integrations), `"t2"`) || !strings.Contains(string(got2[0].Integrations), `"t2"`) {
		t.Fatalf("expected retried discovered_tools payload on both admin sockets, got1=%s got2=%s", string(got1[0].Integrations), string(got2[0].Integrations))
	}
	if memberCalledForAdmin.Load() {
		t.Fatal("AdminIntegrations must never be called for non-admin member sockets")
	}
	if gotMember := drainType(memberSink, "admin_integrations"); len(gotMember) != 0 {
		t.Fatalf("non-admin unified socket must never receive admin_integrations frames, got %+v", gotMember)
	}
	// Exactly 2 calls total: 1 transient failure + 1 retry fetched once and fanned out to both admin sockets.
	if calls := adminCalls.Load(); calls != 2 {
		t.Fatalf("expected exactly 2 AdminIntegrations calls (1 failed + 1 single-org retry), got %d", calls)
	}
}

func TestThreadStateApprovalModeSyncAndLivePush(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	resetBus := db.SetDefaultBus(b)
	t.Cleanup(resetBus)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)
	store := threads.NewStore(pool, liveHub)
	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "work", Sink: aliceSink}
	aliceMember.SetUser(alice)
	liveHub.RegisterMember(aliceMember)
	t.Cleanup(func() { liveHub.UnregisterMember(aliceID, aliceMember.ConnID) })

	drainThreadState := func() *hub.ServerFrame {
		items, _, _, _, _, _ := aliceSink.Drain()
		var latest *hub.ServerFrame
		for _, it := range items {
			if it.Frame.Type == "thread_state" && it.Frame.ChatID == chat.ID {
				f := it.Frame
				latest = &f
			}
		}
		return latest
	}

	waitThreadState := func(wantMode string, minSeq int64) hub.ServerFrame {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if f := drainThreadState(); f != nil && f.ApprovalMode == wantMode && f.Seq != nil && *f.Seq > minSeq {
				return *f
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for thread_state with approval_mode=%q and seq>%d", wantMode, minSeq)
		return hub.ServerFrame{}
	}

	if err := feed.SyncMember(ctx, aliceMember, alice, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember: %v", err)
	}
	initFrame := drainThreadState()
	if initFrame == nil {
		t.Fatal("expected initial thread_state on SyncMember")
	}
	if initFrame.ApprovalMode != "default" {
		t.Fatalf("initial thread_state approval_mode=%q, want default", initFrame.ApprovalMode)
	}
	initSeq := int64(0)
	if initFrame.Seq != nil {
		initSeq = *initFrame.Seq
	}

	ask := "ask"
	if err := store.SetApprovalPolicy(ctx, orgID, chat.ID, alice, &ask); err != nil {
		t.Fatalf("SetApprovalPolicy(ask): %v", err)
	}
	askFrame := waitThreadState("ask", initSeq)

	if err := store.SetApprovalPolicy(ctx, orgID, chat.ID, alice, nil); err != nil {
		t.Fatalf("SetApprovalPolicy(nil): %v", err)
	}
	waitThreadState("default", *askFrame.Seq)
}

func TestHubGuildSpacesRefreshesProjectList(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	t.Cleanup(db.SetDefaultBus(b))

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	var spaceName atomic.Value
	spaceName.Store("Initial Space")

	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		Projects: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			name := spaceName.Load().(string)
			active, _ := json.Marshal([]map[string]any{{
				"id":                 "p-1",
				"name":               "Demo",
				"linked_space_count": 1,
				"linked_spaces": []map[string]any{{
					"space_id":       "s-1",
					"name":           name,
					"document_count": 3,
				}},
			}})
			return active, json.RawMessage(`[]`), nil
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  aliceID,
		OrgID:   orgID,
		Surface: "work",
		Sink:    sink,
	}
	liveHub.RegisterMember(member)
	t.Cleanup(func() { liveHub.UnregisterMember(aliceID, member.ConnID) })

	spaceName.Store("Renamed Space")
	payload := `{"org_id":"` + orgID + `","space_id":"s-1","action":"space_updated"}`
	if err := db.Notify(ctx, nil, "guild_spaces", payload); err != nil {
		t.Fatalf("db.Notify(guild_spaces): %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "project_list" && strings.Contains(string(it.Frame.Projects), "Renamed Space") {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("expected guild_spaces notification to push updated project_list with renamed linked space")
}

func TestHubDeleteChatPushesChatDeletedFrame(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	t.Cleanup(db.BindBus(pool, b))
	t.Cleanup(db.SetDefaultBus(b))

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)
	store := threads.NewStore(pool, liveHub)
	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  aliceID,
		OrgID:   orgID,
		Surface: "work",
		Sink:    sink,
	}
	member.SetUser(alice)
	liveHub.RegisterMember(member)
	t.Cleanup(func() { liveHub.UnregisterMember(aliceID, member.ConnID) })

	if _, _, err := store.DeleteChat(ctx, orgID, chat.ID, alice); err != nil {
		t.Fatalf("DeleteChat: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "chat_deleted" && it.Frame.ChatID == chat.ID {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected DeleteChat to push chat_deleted frame for %s", chat.ID)
}

func TestHubWorkspaceChatsChangeRefreshesProjectList(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	t.Cleanup(db.SetDefaultBus(b))

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	var chatCount atomic.Int32
	chatCount.Store(7)

	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		Projects: func(_ context.Context, _, _ string) (json.RawMessage, json.RawMessage, error) {
			active, _ := json.Marshal([]map[string]any{{
				"id":         "p-1",
				"name":       "Roadmap",
				"chat_count": chatCount.Load(),
			}})
			return active, json.RawMessage(`[]`), nil
		},
	}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	sink := hub.NewSocketSink("work", nil)
	member := &hub.LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  aliceID,
		OrgID:   orgID,
		Surface: "work",
		Sink:    sink,
	}
	liveHub.RegisterMember(member)
	t.Cleanup(func() { liveHub.UnregisterMember(aliceID, member.ConnID) })

	chatCount.Store(6)
	payload := `{"org_id":"` + orgID + `","user_id":"` + aliceID + `","parts":["chats","archived"]}`
	if err := db.Notify(ctx, nil, "guild_workspace", payload); err != nil {
		t.Fatalf("db.Notify(guild_workspace): %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "project_list" && strings.Contains(string(it.Frame.Projects), `"chat_count":6`) {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("expected guild_workspace chats/archived notification to push refreshed project_list with updated chat_count")
}

func TestHubSyncMemberPushesChatRowForAddressedChat(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	t.Cleanup(db.BindBus(pool, b))
	t.Cleanup(db.SetDefaultBus(b))

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)
	store := threads.NewStore(pool, liveHub)
	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{}, nil)
	sink := hub.NewSocketSink("work", []string{"chat_row"})
	member := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "work", Sink: sink}
	member.SetUser(alice)

	if err := feed.SyncMember(ctx, member, alice, hub.SyncRequest{ChatID: chat.ID}); err != nil {
		t.Fatalf("SyncMember: %v", err)
	}

	items, _, _, _, _, _ := sink.Drain()
	var sawChatRow bool
	for _, it := range items {
		if it.Frame.Type == "chat_row" && it.Frame.Chat != nil && it.Frame.Chat.ID == chat.ID {
			sawChatRow = true
		}
	}
	if !sawChatRow {
		t.Fatalf("expected SyncMember to push chat_row for addressed chat %s", chat.ID)
	}
}

func TestHubUpdateChatPushesChatRow(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("NotifyHub WaitReady: %v", err)
	}
	t.Cleanup(db.BindBus(pool, b))
	t.Cleanup(db.SetDefaultBus(b))

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)
	store := threads.NewStore(pool, liveHub)
	chat, err := store.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	feed := hub.NewFeedForwarder(liveHub, store, nh, hub.SnapshotProviders{}, nil)
	feed.Start()
	t.Cleanup(feed.Close)

	sink := hub.NewSocketSink("work", []string{"chat_row"})
	member := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Surface: "work", Sink: sink}
	member.SetUser(alice)
	liveHub.RegisterMember(member)
	t.Cleanup(func() { liveHub.UnregisterMember(aliceID, member.ConnID) })

	renamed := "Renamed Older Thread"
	if _, err := store.UpdateChat(ctx, orgID, chat.ID, alice, true, &renamed, nil, nil); err != nil {
		t.Fatalf("UpdateChat: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "chat_row" && it.Frame.Chat != nil && it.Frame.Chat.ID == chat.ID &&
				it.Frame.Chat.Title != nil && *it.Frame.Chat.Title == renamed {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("expected UpdateChat rename to push chat_row with title %q for %s", renamed, chat.ID)
}
