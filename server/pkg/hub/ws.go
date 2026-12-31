package hub

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

const (
	wsWriteWait          = 5 * time.Second
	wsPingPeriod         = 15 * time.Second
	wsPongWait           = 30 * time.Second
	wsMaxMessage         = 4 * 1024 * 1024
	wsMaxMachineMessage  = 8 * 1024 * 1024
	wsRevalidateInterval = 30 * time.Second
)

// ErrValidationTransient wraps transient session-validation errors (such as a
// momentary database timeout) so revalidateSession keeps a live socket open
// instead of falsely closing it with session_revoked.
var ErrValidationTransient = errors.New("transient session validation error")

// SessionValidator revalidates a WebSocket's backing session by sha256 token hash.
type SessionValidator interface {
	ValidateSession(ctx context.Context, sessionHash string) (*auth.User, time.Time, error)
}

// HandlerOption configures optional dependencies on Handler.
type HandlerOption func(*Handler)

// WithMachineRegistry wires durable machine ownership checks and connect-time registration.
func WithMachineRegistry(reg MachineRegistry) HandlerOption {
	return func(h *Handler) { h.machines = reg }
}

// WithSessionValidator wires periodic and per-action WebSocket session revalidation.
func WithSessionValidator(val SessionValidator) HandlerOption {
	return func(h *Handler) { h.sessions = val }
}

// WithRevalidateInterval overrides the periodic session revalidation cadence (default 30s).
func WithRevalidateInterval(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.revalidateInterval = d
		}
	}
}

// WithControlSurfaceCheck identifies HTTP requests routed through the Control Center surface.
func WithControlSurfaceCheck(fn func(*http.Request) bool) HandlerOption {
	return func(h *Handler) {
		h.isControl = fn
	}
}

// Handler serves POST /api/v1/ws/ticket and GET /api/v1/ws upgrades.
type Handler struct {
	hub                *LiveHub
	tickets            *TicketStore
	feed               *FeedForwarder
	store              *threads.Store
	machines           MachineRegistry
	sessions           SessionValidator
	isControl          func(*http.Request) bool
	verifyRunner       func(authHeader string) (orgID, machineID string, ok bool)
	revalidateInterval time.Duration
	logger             *slog.Logger
	upgrader           websocket.Upgrader
}

// NewHandler creates a WebSocket HTTP Handler.
func NewHandler(
	hub *LiveHub,
	tickets *TicketStore,
	feed *FeedForwarder,
	store *threads.Store,
	logger *slog.Logger,
	opts ...HandlerOption,
) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		hub:                hub,
		tickets:            tickets,
		feed:               feed,
		store:              store,
		revalidateInterval: wsRevalidateInterval,
		logger:             logger,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(*http.Request) bool { return true },
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// SetRunnerTokenVerifier enables machine-scoped runner credentials on
// POST /api/v1/ws/ticket and GET /api/v1/ws (restricted to the bound machine_id).
func (h *Handler) SetRunnerTokenVerifier(fn func(authHeader string) (orgID, machineID string, ok bool)) {
	h.verifyRunner = fn
}

// RegisterRoutes mounts the WebSocket ticket and upgrade routes on mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	wrap := func(fn http.HandlerFunc) http.Handler {
		if requireUser == nil {
			return fn
		}
		userProtected := requireUser(fn)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h.verifyRunner != nil {
				if orgID, machineID, ok := h.verifyRunner(r.Header.Get("Authorization")); ok {
					ticket := h.tickets.Mint(TicketIdentity{
						User: &auth.User{
							ID:     "runner:" + machineID,
							OrgID:  orgID,
							Role:   "member",
							Active: true,
						},
						Surface:     "work",
						ExpiresAt:   time.Now().Add(24 * time.Hour),
						MachineOnly: true,
						MachineID:   machineID,
					})
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]string{"ticket": ticket})
					return
				}
			}
			userProtected.ServeHTTP(w, r)
		})
	}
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
	if h.isControl != nil && h.isControl(r) {
		surface = "control"
	} else if hdr := strings.TrimSpace(r.Header.Get("X-Guild-Client-Surface")); strings.EqualFold(hdr, "guild") || strings.EqualFold(hdr, "work") {
		surface = "work"
	} else if strings.EqualFold(hdr, "control") {
		surface = "control"
	} else if qSurf := strings.TrimSpace(r.URL.Query().Get("surface")); strings.EqualFold(qSurf, "control") {
		surface = "control"
	} else if strings.EqualFold(qSurf, "work") || strings.EqualFold(qSurf, "guild") {
		surface = "work"
	}
	var sessionHash string
	if hdr := r.Header.Get("Authorization"); strings.HasPrefix(hdr, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
		if tok != "" {
			sessionHash = crypto.SHA256HexString(tok)
		}
	}
	expiresAt := time.Now().Add(24 * time.Hour)
	if h.sessions != nil && sessionHash != "" {
		if liveUser, exp, err := h.sessions.ValidateSession(r.Context(), sessionHash); err == nil && liveUser != nil {
			user = liveUser
			if !exp.IsZero() {
				expiresAt = exp
			}
		}
	}
	if surface == "control" && user.Role != "admin" {
		writeWSErr(w, http.StatusForbidden, "forbidden", "admin access required for Control Center")
		return
	}
	ticket := h.tickets.Mint(TicketIdentity{
		User:        user,
		Surface:     surface,
		SessionHash: sessionHash,
		ExpiresAt:   expiresAt,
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

	// Revalidate backing session before upgrading so revoked or expired sessions are rejected immediately.
	if !identity.ExpiresAt.IsZero() && !time.Now().Before(identity.ExpiresAt) {
		writeWSErr(w, http.StatusUnauthorized, "unauthorized", "session expired")
		return
	}
	if h.sessions != nil && !identity.MachineOnly {
		if identity.SessionHash == "" {
			writeWSErr(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session")
			return
		}
		liveUser, exp, err := h.sessions.ValidateSession(r.Context(), identity.SessionHash)
		if err != nil || liveUser == nil || (!exp.IsZero() && !time.Now().Before(exp)) {
			writeWSErr(w, http.StatusUnauthorized, "unauthorized", "invalid or expired session")
			return
		}
		identity.User = liveUser
		if !exp.IsZero() {
			identity.ExpiresAt = exp
		}
	}

	surface := identity.Surface
	if h.isControl != nil && h.isControl(r) {
		surface = "control"
	} else if qSurf := strings.TrimSpace(q.Get("surface")); surface == "" && qSurf != "" {
		if strings.EqualFold(qSurf, "control") {
			surface = "control"
		} else if strings.EqualFold(qSurf, "work") || strings.EqualFold(qSurf, "guild") {
			surface = "work"
		}
	}
	if surface == "control" && identity.User.Role != "admin" {
		writeWSErr(w, http.StatusForbidden, "forbidden", "admin access required for Control Center")
		return
	}
	identity.Surface = surface

	machineID := strings.TrimSpace(q.Get("machine_id"))
	if identity.MachineOnly {
		if machineID == "" || machineID != identity.MachineID {
			writeWSErr(w, http.StatusForbidden, "forbidden", "runner credential is restricted to its enrolled machine")
			return
		}
	}
	instanceID := strings.TrimSpace(q.Get("instance_id"))
	rawLabel := firstNonEmpty(q.Get("machine_name"), q.Get("label"), q.Get("name"), q.Get("hostname"))
	label := rawLabel
	if label == "" {
		label = machineID
	}
	meta := MachineConnectMeta{
		Label:               rawLabel,
		HardwareFingerprint: firstNonEmpty(q.Get("machine_fingerprint"), q.Get("fingerprint")),
		OS:                  firstNonEmpty(q.Get("machine_os"), q.Get("os")),
		OSVersion:           firstNonEmpty(q.Get("machine_os_version"), q.Get("os_version")),
		AppVersion:          firstNonEmpty(q.Get("machine_app_version"), q.Get("app_version"), q.Get("version")),
		LastIP:              clientPeerIP(r),
	}

	// Enforce durable paired-Machine ownership and persist registration before claiming the socket slot.
	if machineID != "" && h.machines != nil {
		ownerUserID, exists, err := h.machines.OwnerOf(r.Context(), identity.User.OrgID, machineID)
		if err != nil {
			h.logger.Warn("machine ownership lookup failed", "machine_id", machineID, "err", err)
			writeWSErr(w, http.StatusInternalServerError, "internal", "failed to verify machine ownership")
			return
		}
		if identity.MachineOnly {
			if !exists {
				writeWSErr(w, http.StatusUnauthorized, "unauthorized", "enrolled machine no longer exists")
				return
			}
		} else if exists && ownerUserID != identity.User.ID {
			writeWSErr(w, http.StatusForbidden, "forbidden", ErrForeignOwner.Error())
			return
		}
		upsertUserID := identity.User.ID
		if identity.MachineOnly && ownerUserID != "" {
			upsertUserID = ownerUserID
		}
		if err := h.machines.UpsertConnected(r.Context(), identity.User.OrgID, upsertUserID, machineID, meta, identity.SessionHash); err != nil {
			if errors.Is(err, ErrForeignOwner) {
				writeWSErr(w, http.StatusForbidden, "forbidden", ErrForeignOwner.Error())
				return
			}
			h.logger.Warn("machine connect registration failed", "machine_id", machineID, "err", err)
			writeWSErr(w, http.StatusInternalServerError, "internal", "failed to register machine")
			return
		}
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
	member.SetUser(identity.User)

	if machineID != "" {
		if _, err := h.hub.RegisterMachine(member, machineID, instanceID); err != nil {
			if errors.Is(err, ErrSocketCap) {
				h.logger.Warn("machine websocket rejected: socket limit reached",
					"user_id", sanitizeLogField(member.UserID),
					"org_id", sanitizeLogField(member.OrgID),
					"surface", sanitizeLogField(identity.Surface),
					"machine_id", sanitizeLogField(machineID),
					"limit", MaxSocketsPerUser,
				)
			}
			_ = writeFrameNow(conn, ServerFrame{Type: "error", Message: err.Error()})
			_ = conn.Close()
			return
		}
		defer h.hub.UnregisterMachine(machineID, member.ConnID)
	} else {
		if !h.hub.RegisterMember(member) {
			h.logger.Warn("member websocket rejected: socket limit reached",
				"user_id", sanitizeLogField(member.UserID),
				"org_id", sanitizeLogField(member.OrgID),
				"surface", sanitizeLogField(identity.Surface),
				"limit", MaxSocketsPerUser,
			)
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

	var authMu sync.Mutex
	expiresAt := identity.ExpiresAt

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.writerLoop(ctx, conn, member, sink)
		cancel()
		// Closing conn after writerLoop exits unblocks readerLoop immediately.
		_ = conn.Close()
	}()

	// Periodically revalidate the socket's session and role throughout its lifetime.
	revalDone := make(chan struct{})
	go func() {
		defer close(revalDone)
		interval := h.revalidateInterval
		if interval <= 0 {
			interval = wsRevalidateInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, ok := h.revalidateSession(ctx, member, identity.SessionHash, identity.MachineOnly, machineID, &expiresAt, &authMu); !ok {
					h.logger.Info("websocket closing: session invalid on periodic revalidation",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
						"machine_id", sanitizeLogField(machineID),
					)
					member.Sink.Send(ServerFrame{Type: "auth_required", Reason: "session_revoked"})
					return
				}
			}
		}
	}()

	// Decouple sync and read DB/gateway work from readerLoop so conn.ReadMessage()
	// always runs promptly to process WebSocket Pong frames (avoiding wsPongWait
	// timeouts) and newer sync requests supersede stale ones without head-of-line
	// blocking behind catalog hydration.
	var (
		syncMu      sync.Mutex
		pendingSync *SyncRequest
		syncWake    = make(chan struct{}, 1)
		bgWG        sync.WaitGroup
	)
	enqueueSync := func(req SyncRequest) {
		syncMu.Lock()
		cp := req
		pendingSync = &cp
		syncMu.Unlock()
		select {
		case syncWake <- struct{}{}:
		default:
		}
	}
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-syncWake:
				syncMu.Lock()
				reqPtr := pendingSync
				pendingSync = nil
				syncMu.Unlock()
				if reqPtr == nil {
					continue
				}
				req := *reqPtr
				liveUser, ok := h.revalidateSession(ctx, member, identity.SessionHash, identity.MachineOnly, machineID, &expiresAt, &authMu)
				if !ok {
					h.logger.Info("websocket closing: session invalid on sync",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
					)
					member.Sink.Send(ServerFrame{Type: "auth_required", Reason: "session_revoked"})
					return
				}
				if h.feed != nil {
					// Hydrate workspace catalogs asynchronously on the first sync, and
					// retry providers that failed or timed out on a later sync, so slow
					// external gateway/MCP providers never delay thread_state.
					if member.beginWorkspaceHydration() {
						bgWG.Add(1)
						snapshotUser := liveUser
						go func() {
							defer bgWG.Done()
							defer member.endWorkspaceHydration()
							h.feed.PushWorkspaceSnapshot(ctx, member, snapshotUser)
						}()
					}
					if err := h.feed.syncMember(ctx, member, liveUser, req, false); err != nil {
						h.logger.Debug("ws sync error", "conn_id", member.ConnID, "chat_id", req.ChatID, "err", err)
					}
				}
			}
		}
	}()

	readCh := make(chan string, 64)
	enqueueRead := func(chatID string) {
		select {
		case readCh <- chatID:
		default:
			h.logger.Warn("websocket dropping read mark: read worker queue full",
				"conn_id", member.ConnID,
				"user_id", sanitizeLogField(member.UserID),
				"chat_id", sanitizeLogField(chatID),
			)
		}
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			select {
			case <-ctx.Done():
				return
			case chatID := <-readCh:
				liveUser, ok := h.revalidateSession(ctx, member, identity.SessionHash, identity.MachineOnly, machineID, &expiresAt, &authMu)
				if !ok {
					h.logger.Info("websocket closing: session invalid on read",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
					)
					member.Sink.Send(ServerFrame{Type: "auth_required", Reason: "session_revoked"})
					return
				}
				if h.store != nil {
					_ = h.store.MarkRead(ctx, member.OrgID, chatID, liveUser)
				}
			}
		}
	}()

	h.readerLoop(ctx, conn, member, machineID, enqueueSync, enqueueRead)
	sink.SignalShutdown()
	cancel()
	<-done
	<-revalDone
	<-syncDone
	<-readDone
	bgWG.Wait()
	_ = conn.Close()
}

func (h *Handler) revalidateSession(
	ctx context.Context,
	member *LiveMember,
	sessionHash string,
	machineOnly bool,
	machineID string,
	expiresAt *time.Time,
	authMu *sync.Mutex,
) (*auth.User, bool) {
	authMu.Lock()
	defer authMu.Unlock()

	if machineOnly {
		if h.machines != nil && machineID != "" {
			_, exists, err := h.machines.OwnerOf(ctx, member.OrgID, machineID)
			if err != nil {
				// Keep live runner sockets open across transient DB errors.
				return member.CurrentUser(), true
			}
			if !exists {
				return nil, false
			}
		}
		return member.CurrentUser(), true
	}

	if !expiresAt.IsZero() && !time.Now().Before(*expiresAt) {
		return nil, false
	}
	if h.sessions == nil {
		return member.CurrentUser(), true
	}
	if sessionHash == "" {
		return nil, false
	}
	prevUser := member.CurrentUser()
	liveUser, newExp, err := h.sessions.ValidateSession(ctx, sessionHash)
	if err != nil {
		if errors.Is(err, ErrValidationTransient) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() == nil {
				h.logger.Warn("websocket session revalidation transient error; keeping socket open",
					"conn_id", member.ConnID,
					"user_id", sanitizeLogField(member.UserID),
					"err", err,
				)
			}
			return prevUser, true
		}
		return nil, false
	}
	if liveUser == nil {
		return nil, false
	}
	if !newExp.IsZero() {
		*expiresAt = newExp
		if !time.Now().Before(newExp) {
			return nil, false
		}
	}
	member.SetUser(liveUser)
	if h.feed != nil && prevUser != nil && prevUser.Role != liveUser.Role {
		h.feed.HandleRoleChange(ctx, member, prevUser, liveUser)
	}
	if member.Surface == "control" && liveUser.Role != "admin" {
		h.logger.Info("websocket closing: control surface admin role revoked",
			"conn_id", member.ConnID,
			"user_id", sanitizeLogField(member.UserID),
		)
		member.Sink.SignalShutdown()
		return liveUser, true
	}
	return liveUser, true
}

func (h *Handler) writerLoop(ctx context.Context, conn *websocket.Conn, member *LiveMember, sink *SocketSink) {
	var gate SocketGate
	pingTicker := time.NewTicker(wsPingPeriod)
	defer pingTicker.Stop()

	flush := func() bool {
		items, authReq, authReason, overloaded, shutdown, dead := sink.Drain()
		if authReq {
			h.logger.Info("websocket closing: sending auth_required",
				"conn_id", member.ConnID,
				"user_id", sanitizeLogField(member.UserID),
				"surface", sanitizeLogField(member.Surface),
				"reason", sanitizeLogField(authReason),
			)
			_ = writeFrameNow(conn, ServerFrame{Type: "auth_required", Reason: authReason})
			return false
		}
		for _, item := range items {
			frames := gate.Push(item)
			for _, frame := range frames {
				if err := writeFrameNow(conn, frame); err != nil {
					h.logger.Warn("websocket closing: frame write failed",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
						"frame_type", frame.Type,
						"err", err,
					)
					return false
				}
			}
		}
		if overloaded {
			h.logger.Warn("websocket closing: socket overloaded",
				"conn_id", member.ConnID,
				"user_id", sanitizeLogField(member.UserID),
				"surface", sanitizeLogField(member.Surface),
			)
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
				h.logger.Warn("websocket closing: ping write failed",
					"conn_id", member.ConnID,
					"user_id", sanitizeLogField(member.UserID),
					"surface", sanitizeLogField(member.Surface),
					"err", err,
				)
				return
			}
		case <-ctx.Done():
			flush()
			return
		}
	}
}

func (h *Handler) readerLoop(
	ctx context.Context,
	conn *websocket.Conn,
	member *LiveMember,
	machineID string,
	enqueueSync func(SyncRequest),
	enqueueRead func(string),
) {
	if machineID != "" {
		conn.SetReadLimit(wsMaxMachineMessage)
	} else {
		conn.SetReadLimit(wsMaxMessage)
	}
	_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() == nil {
				var netErr net.Error
				switch {
				case websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived):
					h.logger.Debug("websocket closed by peer",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
						"machine_id", sanitizeLogField(machineID),
						"err", err,
					)
				case errors.As(err, &netErr) && netErr.Timeout():
					h.logger.Warn("websocket closing: read/pong timeout",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
						"machine_id", sanitizeLogField(machineID),
						"err", err,
					)
				default:
					h.logger.Info("websocket closing: read error",
						"conn_id", member.ConnID,
						"user_id", sanitizeLogField(member.UserID),
						"surface", sanitizeLogField(member.Surface),
						"machine_id", sanitizeLogField(machineID),
						"err", err,
					)
				}
			}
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
			var req SyncRequest
			if frame.ChatID != nil {
				req.ChatID = *frame.ChatID
			}
			if frame.ChannelID != nil {
				req.ChannelID = *frame.ChannelID
			}
			if frame.ActivityChatID != nil {
				req.ActivityChatID = *frame.ActivityChatID
			}
			if frame.RunID != nil {
				req.RunID = *frame.RunID
			}
			if q, err := ParseActivityListQuery(frame.ActivityList); err == nil {
				req.ActivityList = q
			}
			enqueueSync(req)
		case "read":
			if frame.ChatID != nil {
				enqueueRead(*frame.ChatID)
			}
		case "machine_response":
			if machineID != "" && frame.OK != nil {
				h.hub.ResolveMachineResponse(member, frame.RequestID, *frame.OK, frame.Payload, frame.Error)
			}
		case "harness_event":
			if machineID != "" && frame.RequestID != "" {
				h.hub.DeliverHarnessEvent(member, frame.RequestID, frame.Payload)
			}
		case "tool_result":
			if machineID != "" && frame.ChatID != nil && frame.IsError != nil {
				payload := ToolResultPayload{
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
				}
				if !h.hub.resolveLocalToolDispatch(payload) && h.hub.OnToolResult != nil {
					h.hub.OnToolResult(payload)
				}
			}
		}
	}
}

func sanitizeLogField(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\n", "")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func clientPeerIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			xff = first
		}
		if s := strings.TrimSpace(xff); s != "" {
			return s
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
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
