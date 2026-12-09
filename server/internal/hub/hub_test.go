package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/hub"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/testutil"
	"guild.dev/server/internal/threads"
)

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
	pool, connStr := testutil.NewTestDB(t)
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

	nh := db.NewNotifyHub(ctx, connStr, nil)
	t.Cleanup(nh.Close)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := nh.WaitReady(waitCtx); err != nil {
		t.Fatalf("NotifyHub ready: %v", err)
	}

	liveHub := hub.NewLiveHub()
	store := threads.NewStore(pool, liveHub)
	tickets := hub.NewTicketStore()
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
