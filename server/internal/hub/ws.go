package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/threads"
)

const (
	wsWriteWait  = 5 * time.Second
	wsPingPeriod = 15 * time.Second
	wsPongWait   = 30 * time.Second
	wsMaxMessage = 4 * 1024 * 1024
)

// Handler serves POST /api/v1/ws-ticket (and /api/v1/ws/ticket) and GET /api/v1/ws upgrades.
type Handler struct {
	hub      *LiveHub
	tickets  *TicketStore
	feed     *FeedForwarder
	store    *threads.Store
	logger   *slog.Logger
	upgrader websocket.Upgrader
}

// NewHandler creates a WebSocket HTTP Handler.
func NewHandler(hub *LiveHub, tickets *TicketStore, feed *FeedForwarder, store *threads.Store, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		hub:     hub,
		tickets: tickets,
		feed:    feed,
		store:   store,
		logger:  logger,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(*http.Request) bool { return true },
		},
	}
}

// RegisterRoutes mounts the WebSocket ticket and upgrade routes on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	wrap := func(fn http.HandlerFunc) http.Handler {
		if requireUser == nil {
			return fn
		}
		return requireUser(fn)
	}
	mux.Handle("POST /api/v1/ws-ticket", wrap(h.handleMintTicket))
	mux.Handle("POST /api/v1/ws/ticket", wrap(h.handleMintTicket))
	mux.HandleFunc("GET /api/v1/ws", h.handleUpgrade)
}

func (h *Handler) handleMintTicket(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		writeWSErr(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	surface := ""
	if strings.EqualFold(r.Header.Get("X-Guild-Client-Surface"), "guild") {
		surface = "work"
	} else if strings.EqualFold(r.Header.Get("X-Guild-Client-Surface"), "control") {
		surface = "control"
	}
	var sessionHash string
	if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
		sessionHash = crypto.SHA256HexString(strings.TrimPrefix(hdr, "Bearer "))
	}
	ticket := h.tickets.Mint(TicketIdentity{
		User:        user,
		Surface:     surface,
		SessionHash: sessionHash,
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"ticket": ticket})
}

func (h *Handler) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ticket := q.Get("ticket")
	if ticket == "" {
		writeWSErr(w, http.StatusBadRequest, "bad_request", "missing query parameter: ticket")
		return
	}
	identity := h.tickets.Consume(ticket)
	if identity == nil || identity.User == nil {
		writeWSErr(w, http.StatusUnauthorized, "unauthorized", "invalid or expired ticket")
		return
	}

	machineID := strings.TrimSpace(q.Get("machine_id"))
	instanceID := strings.TrimSpace(q.Get("instance_id"))
	label := strings.TrimSpace(q.Get("machine_name"))
	if label == "" {
		label = machineID
	}
	var features []string
	if rawFeat := q.Get("features"); rawFeat != "" {
		features = strings.Split(rawFeat, ",")
	}

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.logger.Warn("websocket upgrade failed", "err", err)
		return
	}

	sink := NewSocketSink(identity.Surface, features)
	member := &LiveMember{
		ConnID:  crypto.UUIDv7(),
		UserID:  identity.User.ID,
		OrgID:   identity.User.OrgID,
		Sink:    sink,
		Label:   label,
		Surface: identity.Surface,
	}

	if machineID != "" {
		if _, err := h.hub.RegisterMachine(member, machineID, instanceID); err != nil {
			_ = writeFrameNow(conn, ServerFrame{Type: "error", Message: err.Error()})
			_ = conn.Close()
			return
		}
		defer h.hub.UnregisterMachine(machineID, member.ConnID)
	} else {
		if !h.hub.RegisterMember(member) {
			_ = writeFrameNow(conn, ServerFrame{Type: "error", Message: "too many connections"})
			_ = conn.Close()
			return
		}
		defer h.hub.UnregisterMember(member.UserID, member.ConnID)
	}
	defer sink.Close()

	// Send initial hello greeting.
	sink.Send(ServerFrame{Type: "hello"})

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.writerLoop(ctx, conn, sink)
		cancel()
	}()

	h.readerLoop(ctx, conn, member, identity.User, machineID)
	sink.SignalShutdown()
	<-done
	_ = conn.Close()
}

func (h *Handler) writerLoop(ctx context.Context, conn *websocket.Conn, sink *SocketSink) {
	var gate SocketGate
	pingTicker := time.NewTicker(wsPingPeriod)
	defer pingTicker.Stop()

	flush := func() bool {
		items, authReq, overloaded, shutdown, dead := sink.Drain()
		for _, item := range items {
			frames := gate.Push(item)
			for _, frame := range frames {
				if err := writeFrameNow(conn, frame); err != nil {
					return false
				}
			}
		}
		if authReq {
			_ = writeFrameNow(conn, ServerFrame{Type: "auth_required"})
			return false
		}
		if overloaded {
			_ = writeFrameNow(conn, ServerFrame{Type: "error", Message: "socket overloaded"})
			return false
		}
		if shutdown || dead {
			return false
		}
		return true
	}

	for {
		if !flush() {
			return
		}
		select {
		case <-sink.Wake():
		case <-pingTicker.C:
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (h *Handler) readerLoop(ctx context.Context, conn *websocket.Conn, member *LiveMember, user *auth.User, machineID string) {
	conn.SetReadLimit(wsMaxMessage)
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
		if msgType != websocket.TextMessage {
			continue
		}
		frame, err := ParseClientFrame(data)
		if err != nil {
			continue
		}
		switch frame.Type {
		case "ping":
			member.Sink.Send(ServerFrame{Type: "pong"})
		case "sync":
			chatID := ""
			if frame.ChatID != nil {
				chatID = *frame.ChatID
			}
			if h.feed != nil {
				if err := h.feed.SyncMember(ctx, member, user, chatID); err != nil {
					h.logger.Debug("ws sync error", "chat_id", chatID, "err", err)
				}
			}
		case "read":
			if frame.ChatID != nil && h.store != nil {
				_ = h.store.MarkRead(ctx, member.OrgID, *frame.ChatID, user)
			}
		case "machine_response":
			if machineID != "" && frame.OK != nil {
				h.hub.ResolveMachineResponse(member, frame.RequestID, *frame.OK, frame.Payload, frame.Error)
			}
		case "tool_result":
			if machineID != "" && frame.ChatID != nil && frame.IsError != nil && h.hub.OnToolResult != nil {
				h.hub.OnToolResult(ToolResultPayload{
					MachineID: machineID,
					ConnID:    member.ConnID,
					OrgID:     member.OrgID,
					UserID:    member.UserID,
					ChatID:    *frame.ChatID,
					CallID:    frame.CallID,
					Content:   frame.Content,
					IsError:   *frame.IsError,
					Meta:      frame.Meta,
					Images:    frame.Images,
				})
			}
		}
	}
}

func writeFrameNow(conn *websocket.Conn, frame ServerFrame) error {
	raw, err := SerializeServerFrame(frame)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return conn.WriteMessage(websocket.TextMessage, raw)
}

func writeWSErr(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}
