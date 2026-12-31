package hub

import (
	"context"
	"encoding/json"
	"errors"
	"hash/maphash"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/crypto"
)

// MaxSocketsPerUser caps simultaneous open WebSockets per Member. Concurrent
// desktop restarts, reconnect storms, and multiple tabs can overlap sockets;
// 128 admits those bursts while still bounding per-user fanout and memory.
const MaxSocketsPerUser = 128

const (
	machinePresenceTTL             = 45 * time.Second
	machinePresenceRefreshInterval = 15 * time.Second
	machineBusFlushTimeout         = 250 * time.Millisecond
)

var (
	ErrMachineOffline  = errors.New("machine offline")
	ErrMachineTimeout  = errors.New("machine request timed out")
	ErrMachineRejected = errors.New("machine rejected request")
	ErrForeignOwner    = errors.New("machine belongs to another user")
	ErrSocketCap       = errors.New("socket cap exceeded")
)

// ToolResultPayload is delivered to the OnToolResult callback when a Machine replies to tool_dispatch.
type ToolResultPayload struct {
	MachineID string
	ConnID    string
	OrgID     string
	UserID    string
	ChatID    string
	CallID    string
	Content   string
	IsError   bool
	Meta      json.RawMessage
	Images    []string
}

// ToolDispatchRPCRequest is the Core NATS request-reply payload for cross-pod paired-Machine tool dispatch.
type ToolDispatchRPCRequest struct {
	OrgID     string `json:"org_id"`
	UserID    string `json:"user_id,omitempty"`
	ChatID    string `json:"chat_id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Workdir   string `json:"workdir,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// ToolDispatchRPCResponse is the Core NATS response payload for cross-pod paired-Machine tool dispatch.
type ToolDispatchRPCResponse struct {
	OK        bool            `json:"ok"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	Images    []string        `json:"images,omitempty"`
}

// ToolCancelRPCMessage is the Core NATS payload for cross-pod paired-Machine tool cancellation.
type ToolCancelRPCMessage struct {
	OrgID     string `json:"org_id"`
	CommandID string `json:"command_id"`
}

type machineRequestRPC struct {
	OrgID     string          `json:"org_id"`
	UserID    string          `json:"user_id,omitempty"`
	Op        string          `json:"op"`
	Payload   json.RawMessage `json:"payload"`
	TimeoutMs int             `json:"timeout_ms,omitempty"`
}

type machineResponseRPC struct {
	OK        bool            `json:"ok"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
}

type machinePresenceMsg struct {
	MachineID string `json:"machine_id"`
	OrgID     string `json:"org_id"`
	UserID    string `json:"user_id"`
	Label     string `json:"label,omitempty"`
	PodID     string `json:"pod_id"`
	Online    bool   `json:"online"`
}

type machineDisplaceMsg struct {
	ExcludePodID string `json:"exclude_pod_id"`
}

type remoteMachineEntry struct {
	PodID     string
	OrgID     string
	UserID    string
	Label     string
	ExpiresAt time.Time
}

// MachineConnectMeta carries paired-Machine metadata provided during WebSocket upgrade.
type MachineConnectMeta struct {
	BoundCredential     bool
	Label               string
	HardwareFingerprint string
	OS                  string
	OSVersion           string
	AppVersion          string
	LastIP              string
}

// MachineRegistry enforces durable paired-Machine ownership and connect-time persistence.
type MachineRegistry interface {
	WithRegistration(ctx context.Context, orgID, userID, machineID, sessionHash string, claim func(bool) error) error
	OwnerOf(ctx context.Context, orgID, machineID string) (ownerUserID string, exists bool, err error)
	UpsertConnected(ctx context.Context, orgID, userID, machineID string, meta MachineConnectMeta, sessionHash string) error
}

// MachineLink is the clean interface consumed by internal/machines to dispatch RPCs
// and tool executions over connected paired-Machine WebSockets.
type MachineLink interface {
	MachineOnline(machineID string) bool
	MachineLabel(machineID string) string
	SendToolDispatch(machineID, orgID, chatID, callID, name, arguments, workdir string) (connID string, ok bool)
	SendToolCancel(machineID, orgID, connID, callID string) bool
	MachineRequest(ctx context.Context, machineID, orgID, op string, payload any, timeout time.Duration) (json.RawMessage, error)
	DisplaceMachine(machineID string) bool
}

// LiveMember represents one connected browser or paired-Machine WebSocket.
type LiveMember struct {
	personalMachine atomic.Bool
	ConnID          string
	UserID          string
	OrgID           string
	Sink            *SocketSink
	Label           string
	Surface         string

	userMu          sync.RWMutex
	user            *auth.User
	hydrationMu     sync.Mutex
	workspaceSynced bool
	hydrationActive bool
	hydrated        map[string]bool
}

// beginWorkspaceHydration claims the next catalog hydration pass for this
// connection. It returns false when a pass is already running or when every
// previously attempted provider succeeded.
func (m *LiveMember) beginWorkspaceHydration() bool {
	if m == nil {
		return false
	}
	m.hydrationMu.Lock()
	defer m.hydrationMu.Unlock()
	if m.hydrationActive {
		return false
	}
	if m.workspaceSynced && !m.hasPendingHydrationLocked() {
		return false
	}
	m.workspaceSynced = true
	m.hydrationActive = true
	return true
}

func (m *LiveMember) endWorkspaceHydration() {
	if m == nil {
		return
	}
	m.hydrationMu.Lock()
	m.hydrationActive = false
	m.hydrationMu.Unlock()
}

func (m *LiveMember) hasPendingHydrationLocked() bool {
	for _, ok := range m.hydrated {
		if !ok {
			return true
		}
	}
	return false
}

func (m *LiveMember) hasPendingHydration() bool {
	if m == nil {
		return false
	}
	m.hydrationMu.Lock()
	defer m.hydrationMu.Unlock()
	return m.hasPendingHydrationLocked()
}

// providerHydrated reports whether name already hydrated successfully on this connection.
func (m *LiveMember) providerHydrated(name string) bool {
	if m == nil {
		return false
	}
	m.hydrationMu.Lock()
	defer m.hydrationMu.Unlock()
	return m.hydrated[name]
}

// markProviderHydrated records the outcome of one catalog provider attempt.
func (m *LiveMember) markProviderHydrated(name string, ok bool) {
	if m == nil {
		return
	}
	m.hydrationMu.Lock()
	if m.hydrated == nil {
		m.hydrated = make(map[string]bool)
	}
	m.hydrated[name] = ok
	m.hydrationMu.Unlock()
}

// SetUser updates the live authenticated user snapshot associated with this connection.
func (m *LiveMember) SetUser(u *auth.User) {
	if m == nil {
		return
	}
	m.userMu.Lock()
	if u == nil {
		m.user = nil
	} else {
		cp := *u
		m.user = &cp
	}
	m.userMu.Unlock()
}

// CurrentUser returns a copy of the connection's live authenticated user snapshot.
func (m *LiveMember) CurrentUser() *auth.User {
	if m == nil {
		return nil
	}
	m.userMu.RLock()
	u := m.user
	m.userMu.RUnlock()
	if u != nil {
		cp := *u
		return &cp
	}
	return &auth.User{
		ID:    m.UserID,
		OrgID: m.OrgID,
		Role:  "member",
	}
}

// CurrentRole returns the live role for this connection ("admin", "member", etc.).
func (m *LiveMember) CurrentRole() string {
	if m == nil {
		return ""
	}
	m.userMu.RLock()
	u := m.user
	m.userMu.RUnlock()
	if u == nil {
		return ""
	}
	return u.Role
}

type machineSlot struct {
	holder   *LiveMember
	instance string
}

type pendingMachineReq struct {
	connID string
	orgID  string
	ch     chan machineRespOutcome
}

type machineRespOutcome struct {
	ok      bool
	payload json.RawMessage
	errMsg  string
	dropped bool
}

type pendingToolDispatch struct {
	connID string
	orgID  string
	ch     chan toolDispatchOutcome
}

type toolDispatchOutcome struct {
	res     ToolResultPayload
	dropped bool
}

type pendingHarnessStream struct {
	connID        string
	orgID         string
	queue         *harnessEventQueue
	remoteSubject string
	closed        bool
}

type harnessStreamOpenRPC struct {
	OrgID        string `json:"org_id"`
	RequestID    string `json:"request_id"`
	EventSubject string `json:"event_subject"`
}

type harnessStreamCloseRPC struct {
	OrgID     string `json:"org_id"`
	RequestID string `json:"request_id"`
}

type harnessControlRPC struct {
	OrgID     string          `json:"org_id"`
	RequestID string          `json:"request_id"`
	Op        string          `json:"op"`
	Payload   json.RawMessage `json:"payload"`
}

type harnessEventRPC struct {
	Event  json.RawMessage `json:"event,omitempty"`
	Closed bool            `json:"closed,omitempty"`
}

type harnessAckRPC struct {
	OK        bool   `json:"ok"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// LiveHub tracks active Member sockets and singleton paired-Machine sockets.
type LiveHub struct {
	liveApplyMu           [32]sync.Mutex
	liveHash              maphash.Seed
	liveBuffers           map[string]liveBuffer
	clearedWatermarks     map[string]chatLiveWatermark
	clearedWatermarkSeq   uint64
	liveSubscribers       map[string]map[chan agentloop.LiveChunk]struct{}
	chatLiveSubs          map[string]*chatLiveSub
	memberViews           map[string]string
	mu                    sync.RWMutex
	members               map[string]map[string]*LiveMember // userID -> connID -> member
	machines              map[string]*machineSlot           // machineID -> slot
	remoteMachines        map[string]remoteMachineEntry     // machineID -> remote pod entry
	machineSubs           map[string][]*nats.Subscription   // machineID -> per-machine NATS RPC subs
	machineRequests       map[string]*pendingMachineReq     // requestID -> waiter
	pendingToolDispatches map[string]*pendingToolDispatch   // callID -> waiter (fallback when OnRemoteToolDispatch is nil)
	harnessStreams        map[string]*pendingHarnessStream  // requestID -> live ACP stream waiter

	bus             *bus.Bus
	presenceSub     *nats.Subscription
	presenceSyncSub *nats.Subscription
	unsubReconnect  func()
	busStop         chan struct{}
	busDone         chan struct{}

	OnMachineStatus       func(machineID, userID, orgID string, online bool)
	OnMachineDisconnected func(machineID, connID string)
	OnToolResult          func(res ToolResultPayload)
	OnRemoteToolDispatch  func(ctx context.Context, machineID string, req ToolDispatchRPCRequest) ToolDispatchRPCResponse
	OnLiveResetCallback   func(ctx context.Context, chatID string)
	CanViewChat           func(ctx context.Context, orgID, userID, role, chatID string) bool
	ChatOwnerLookup       func(ctx context.Context, chatID string) (orgID, ownerUserID string, ok bool)
}

// NewLiveHub creates a LiveHub.
func NewLiveHub() *LiveHub {
	return &LiveHub{
		liveHash:              maphash.MakeSeed(),
		liveBuffers:           make(map[string]liveBuffer),
		clearedWatermarks:     make(map[string]chatLiveWatermark),
		liveSubscribers:       make(map[string]map[chan agentloop.LiveChunk]struct{}),
		chatLiveSubs:          make(map[string]*chatLiveSub),
		memberViews:           make(map[string]string),
		members:               make(map[string]map[string]*LiveMember),
		machines:              make(map[string]*machineSlot),
		remoteMachines:        make(map[string]remoteMachineEntry),
		machineSubs:           make(map[string][]*nats.Subscription),
		machineRequests:       make(map[string]*pendingMachineReq),
		pendingToolDispatches: make(map[string]*pendingToolDispatch),
		harnessStreams:        make(map[string]*pendingHarnessStream),
	}
}

// Bus returns the attached Core NATS bus, or nil if running in single-process mode without NATS.
func (h *LiveHub) Bus() *bus.Bus {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.bus
}

// AttachBus wires Core NATS live streaming, cross-pod paired-Machine presence,
// displacement, and RPC subscriptions onto h.
func (h *LiveHub) AttachBus(b *bus.Bus) {
	if h == nil {
		return
	}
	h.detachBus()
	if b == nil {
		return
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})

	presSub, _ := b.Subscribe(bus.MachinePresenceSubject, func(msg *nats.Msg) {
		h.handleMachinePresence(b, msg)
	})
	syncSub, _ := b.Subscribe(bus.MachinePresenceSyncSubject, func(_ *nats.Msg) {
		h.publishLocalMachinePresence(b)
	})
	unsubReconn := b.OnReconnect(func() {
		h.publishLocalMachinePresence(b)
		_ = b.Publish(bus.MachinePresenceSyncSubject, nil)
		h.invalidateLiveBuffersOnReconnect()
	})

	h.mu.Lock()
	h.bus = b
	h.presenceSub = presSub
	h.presenceSyncSub = syncSub
	h.unsubReconnect = unsubReconn
	h.busStop = stopCh
	h.busDone = doneCh

	var watchedChats []string
	for chatID, entry := range h.chatLiveSubs {
		if entry.viewers > 0 && entry.sub == nil {
			watchedChats = append(watchedChats, chatID)
		}
	}
	var localMachines []string
	for machineID := range h.machines {
		localMachines = append(localMachines, machineID)
	}
	h.mu.Unlock()

	for _, chatID := range watchedChats {
		h.ensureChatLiveSub(chatID)
	}
	for _, machineID := range localMachines {
		h.ensureMachineRPCSubs(b, machineID)
	}
	h.publishLocalMachinePresence(b)
	_ = b.Publish(bus.MachinePresenceSyncSubject, nil)
	flushCtx, cancel := context.WithTimeout(context.Background(), machineBusFlushTimeout)
	_ = b.Flush(flushCtx)
	cancel()

	go h.presenceLoop(b, stopCh, doneCh)
}

// Close detaches any Core NATS subscriptions and stops background presence goroutines.
// Close is idempotent.
func (h *LiveHub) Close() {
	if h == nil {
		return
	}
	h.detachBus()
}

func (h *LiveHub) detachBus() {
	h.mu.Lock()
	stopCh := h.busStop
	doneCh := h.busDone
	presSub := h.presenceSub
	syncSub := h.presenceSyncSub
	unsubReconn := h.unsubReconnect
	h.bus = nil
	h.busStop = nil
	h.busDone = nil
	h.presenceSub = nil
	h.presenceSyncSub = nil
	h.unsubReconnect = nil

	var toUnsub []*nats.Subscription
	if presSub != nil {
		toUnsub = append(toUnsub, presSub)
	}
	if syncSub != nil {
		toUnsub = append(toUnsub, syncSub)
	}
	for id, subs := range h.machineSubs {
		toUnsub = append(toUnsub, subs...)
		delete(h.machineSubs, id)
	}
	for _, entry := range h.chatLiveSubs {
		if entry.sub != nil {
			toUnsub = append(toUnsub, entry.sub)
			entry.sub = nil
		}
	}
	h.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
	if unsubReconn != nil {
		unsubReconn()
	}
	unsubscribeAll(toUnsub)
}

func (h *LiveHub) presenceLoop(b *bus.Bus, stopCh, doneCh chan struct{}) {
	defer close(doneCh)
	ticker := time.NewTicker(machinePresenceRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			h.publishLocalMachinePresence(b)
			h.pruneExpiredRemoteMachines(time.Now())
		}
	}
}

func (h *LiveHub) publishLocalMachinePresence(b *bus.Bus) {
	if b == nil {
		return
	}
	h.mu.RLock()
	msgs := make([]machinePresenceMsg, 0, len(h.machines))
	for machineID, slot := range h.machines {
		msgs = append(msgs, machinePresenceMsg{
			MachineID: machineID,
			OrgID:     slot.holder.OrgID,
			UserID:    slot.holder.UserID,
			Label:     slot.holder.Label,
			PodID:     b.PodID(),
			Online:    true,
		})
	}
	h.mu.RUnlock()

	for _, msg := range msgs {
		if raw, err := json.Marshal(msg); err == nil {
			_ = b.Publish(bus.MachinePresenceSubject, raw)
		}
	}
}

func (h *LiveHub) pruneExpiredRemoteMachines(now time.Time) {
	type expiredMachine struct {
		machineID string
		userID    string
		orgID     string
	}
	var expired []expiredMachine

	h.mu.Lock()
	for machineID, entry := range h.remoteMachines {
		if !now.Before(entry.ExpiresAt) {
			delete(h.remoteMachines, machineID)
			if h.machines[machineID] == nil {
				expired = append(expired, expiredMachine{
					machineID: machineID,
					userID:    entry.UserID,
					orgID:     entry.OrgID,
				})
			}
		}
	}
	cb := h.OnMachineStatus
	h.mu.Unlock()

	if cb != nil {
		for _, item := range expired {
			cb(item.machineID, item.userID, item.orgID, false)
		}
	}
}

func (h *LiveHub) handleMachinePresence(b *bus.Bus, msg *nats.Msg) {
	var p machinePresenceMsg
	if json.Unmarshal(msg.Data, &p) != nil || p.MachineID == "" || p.PodID == "" || p.PodID == b.PodID() {
		return
	}
	now := time.Now()
	var (
		fireOnline  bool
		fireOffline bool
		offUserID   string
		offOrgID    string
	)

	h.mu.Lock()
	isLocal := h.machines[p.MachineID] != nil
	if p.Online {
		wasOnline := isLocal || h.isRemoteOnlineLocked(p.MachineID, now)
		h.remoteMachines[p.MachineID] = remoteMachineEntry{
			PodID:     p.PodID,
			OrgID:     p.OrgID,
			UserID:    p.UserID,
			Label:     p.Label,
			ExpiresAt: now.Add(machinePresenceTTL),
		}
		fireOnline = !wasOnline
	} else {
		if entry, ok := h.remoteMachines[p.MachineID]; ok && entry.PodID == p.PodID {
			delete(h.remoteMachines, p.MachineID)
			if !isLocal && now.Before(entry.ExpiresAt) {
				fireOffline = true
				offUserID = entry.UserID
				offOrgID = entry.OrgID
			}
		}
	}
	cb := h.OnMachineStatus
	h.mu.Unlock()

	if cb != nil {
		if fireOnline {
			cb(p.MachineID, p.UserID, p.OrgID, true)
		} else if fireOffline {
			cb(p.MachineID, offUserID, offOrgID, false)
		}
	}
}

func (h *LiveHub) isRemoteOnlineLocked(machineID string, now time.Time) bool {
	entry, ok := h.remoteMachines[machineID]
	return ok && now.Before(entry.ExpiresAt)
}

func (h *LiveHub) ensureMachineRPCSubs(b *bus.Bus, machineID string) {
	if b == nil || machineID == "" {
		return
	}
	h.mu.RLock()
	need := h.bus == b && h.machines[machineID] != nil && len(h.machineSubs[machineID]) == 0
	h.mu.RUnlock()
	if !need {
		return
	}

	var subs []*nats.Subscription
	cleanup := func() {
		unsubscribeAll(subs)
	}

	subDisplace, err := b.Subscribe(bus.MachineDisplaceSubject(machineID), func(msg *nats.Msg) {
		var d machineDisplaceMsg
		if len(msg.Data) > 0 && json.Unmarshal(msg.Data, &d) == nil && d.ExcludePodID == b.PodID() {
			return
		}
		h.displaceMachineLocal(machineID)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subDisplace)

	subDispatch, err := b.Subscribe(bus.MachineDispatchSubject(machineID), func(msg *nats.Msg) {
		go h.handleRemoteToolDispatchMsg(machineID, msg)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subDispatch)

	subCancel, err := b.Subscribe(bus.MachineCancelSubject(machineID), func(msg *nats.Msg) {
		var c ToolCancelRPCMessage
		if json.Unmarshal(msg.Data, &c) != nil || c.CommandID == "" {
			return
		}
		h.sendToolCancelAnyConn(machineID, c.OrgID, c.CommandID)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subCancel)

	subReq, err := b.Subscribe(bus.MachineRequestSubject(machineID), func(msg *nats.Msg) {
		go h.handleRemoteMachineRequestMsg(machineID, msg)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subReq)

	subHarnessOpen, err := b.Subscribe(bus.MachineHarnessOpenSubject(machineID), func(msg *nats.Msg) {
		h.handleRemoteHarnessOpenMsg(machineID, msg)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subHarnessOpen)

	subHarnessClose, err := b.Subscribe(bus.MachineHarnessCloseSubject(machineID), func(msg *nats.Msg) {
		h.handleRemoteHarnessCloseMsg(msg)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subHarnessClose)

	subHarnessControl, err := b.Subscribe(bus.MachineHarnessControlSubject(machineID), func(msg *nats.Msg) {
		h.handleRemoteHarnessControlMsg(machineID, msg)
	})
	if err != nil {
		cleanup()
		return
	}
	subs = append(subs, subHarnessControl)

	h.mu.Lock()
	if h.bus != b || h.machines[machineID] == nil || len(h.machineSubs[machineID]) > 0 {
		h.mu.Unlock()
		cleanup()
		return
	}
	h.machineSubs[machineID] = subs
	h.mu.Unlock()
}

func (h *LiveHub) handleRemoteToolDispatchMsg(machineID string, msg *nats.Msg) {
	if msg.Reply == "" {
		return
	}
	var req ToolDispatchRPCRequest
	if err := json.Unmarshal(msg.Data, &req); err != nil {
		raw, _ := json.Marshal(ToolDispatchRPCResponse{OK: false, IsError: true, Error: "invalid dispatch request"})
		_ = msg.Respond(raw)
		return
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Verify ownership on the local slot before dispatching.
	h.mu.RLock()
	slot := h.machines[machineID]
	handler := h.OnRemoteToolDispatch
	if slot == nil || slot.holder.OrgID != req.OrgID {
		h.mu.RUnlock()
		raw, _ := json.Marshal(ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrMachineOffline.Error(), ErrorCode: "offline"})
		_ = msg.Respond(raw)
		return
	}
	if req.UserID != "" && slot.holder.UserID != req.UserID {
		h.mu.RUnlock()
		raw, _ := json.Marshal(ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrForeignOwner.Error(), ErrorCode: "foreign_owner"})
		_ = msg.Respond(raw)
		return
	}
	h.mu.RUnlock()

	var resp ToolDispatchRPCResponse
	if handler != nil {
		resp = handler(ctx, machineID, req)
	} else {
		resp = h.dispatchToolLocalDirect(ctx, machineID, req, timeout)
	}
	raw, _ := json.Marshal(resp)
	_ = msg.Respond(raw)
}

func (h *LiveHub) dispatchToolLocalDirect(ctx context.Context, machineID string, req ToolDispatchRPCRequest, timeout time.Duration) ToolDispatchRPCResponse {
	callID := req.CallID
	if callID == "" {
		callID = crypto.UUIDv7()
	}
	chatID := req.ChatID
	if !crypto.IsUUID(chatID) {
		chatID = crypto.UUIDv7()
	}
	ch := make(chan toolDispatchOutcome, 1)

	h.mu.Lock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != req.OrgID {
		h.mu.Unlock()
		return ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrMachineOffline.Error(), ErrorCode: "offline"}
	}
	if req.UserID != "" && slot.holder.UserID != req.UserID {
		h.mu.Unlock()
		return ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrForeignOwner.Error(), ErrorCode: "foreign_owner"}
	}
	holder := slot.holder
	h.pendingToolDispatches[callID] = &pendingToolDispatch{
		connID: holder.ConnID,
		orgID:  req.OrgID,
		ch:     ch,
	}
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.pendingToolDispatches, callID)
		h.mu.Unlock()
	}()

	if !holder.Sink.Send(ServerFrame{
		Type:      "tool_dispatch",
		ChatID:    chatID,
		CallID:    callID,
		Name:      req.Name,
		Arguments: req.Arguments,
		Workdir:   req.Workdir,
	}) {
		return ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrMachineOffline.Error(), ErrorCode: "offline"}
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case out := <-ch:
		if out.dropped {
			return ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrMachineOffline.Error(), ErrorCode: "offline"}
		}
		return ToolDispatchRPCResponse{
			OK:      !out.res.IsError,
			Content: out.res.Content,
			IsError: out.res.IsError,
			Meta:    out.res.Meta,
			Images:  out.res.Images,
		}
	case <-timer.C:
		h.SendToolCancel(machineID, req.OrgID, holder.ConnID, callID)
		return ToolDispatchRPCResponse{OK: false, IsError: true, Error: ErrMachineTimeout.Error(), ErrorCode: "timeout"}
	case <-ctx.Done():
		h.SendToolCancel(machineID, req.OrgID, holder.ConnID, callID)
		return ToolDispatchRPCResponse{OK: false, IsError: true, Error: ctx.Err().Error(), ErrorCode: "timeout"}
	}
}

func (h *LiveHub) resolveLocalToolDispatch(res ToolResultPayload) bool {
	h.mu.Lock()
	pending := h.pendingToolDispatches[res.CallID]
	if pending == nil || pending.connID != res.ConnID || pending.orgID != res.OrgID {
		h.mu.Unlock()
		return false
	}
	delete(h.pendingToolDispatches, res.CallID)
	h.mu.Unlock()

	select {
	case pending.ch <- toolDispatchOutcome{res: res}:
	default:
	}
	return true
}

func (h *LiveHub) handleRemoteMachineRequestMsg(machineID string, msg *nats.Msg) {
	if msg.Reply == "" {
		return
	}
	var req machineRequestRPC
	if err := json.Unmarshal(msg.Data, &req); err != nil {
		raw, _ := json.Marshal(machineResponseRPC{OK: false, Error: "invalid machine request"})
		_ = msg.Respond(raw)
		return
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var payload any
	if len(req.Payload) > 0 && string(req.Payload) != "null" {
		payload = req.Payload
	}
	resPayload, err := h.machineRequestLocal(ctx, machineID, req.OrgID, req.UserID, req.Op, payload, timeout)
	var resp machineResponseRPC
	if err != nil {
		resp.OK = false
		resp.Error = err.Error()
		switch {
		case errors.Is(err, ErrMachineOffline):
			resp.ErrorCode = "offline"
		case errors.Is(err, ErrMachineTimeout):
			resp.ErrorCode = "timeout"
		case errors.Is(err, ErrForeignOwner):
			resp.ErrorCode = "foreign_owner"
		case errors.Is(err, ErrMachineRejected):
			resp.ErrorCode = "rejected"
		}
	} else {
		resp.OK = true
		resp.Payload = resPayload
	}
	raw, _ := json.Marshal(resp)
	_ = msg.Respond(raw)
}

// RegisterMember registers a browser/client Member WebSocket, enforcing MaxSocketsPerUser.
func (h *LiveHub) RegisterMember(m *LiveMember) bool {
	h.mu.Lock()
	perUser := h.members[m.UserID]
	if _, exists := perUser[m.ConnID]; !exists && h.socketCountLocked(m.UserID) >= MaxSocketsPerUser {
		h.mu.Unlock()
		return false
	}
	if perUser == nil {
		perUser = make(map[string]*LiveMember)
		h.members[m.UserID] = perUser
	}
	perUser[m.ConnID] = m

	var curView string
	if m.Sink != nil {
		if v, set := m.Sink.CurrentView(); set {
			curView = v
		}
		connID := m.ConnID
		sink := m.Sink
		sink.SetOnViewChange(func() {
			h.syncMemberView(connID, sink)
		})
	}
	prevView, existed := h.memberViews[m.ConnID]
	h.memberViews[m.ConnID] = curView
	var unsub *nats.Subscription
	var needSub bool
	if !existed {
		needSub = h.addChatViewerLocked(curView)
	} else if prevView != curView {
		unsub = h.removeChatViewerLocked(prevView)
		needSub = h.addChatViewerLocked(curView)
	}
	h.mu.Unlock()

	if unsub != nil {
		_ = unsub.Unsubscribe()
	}
	if needSub {
		h.ensureChatLiveSub(curView)
	}
	return true
}

// UnregisterMember removes a Member WebSocket.
func (h *LiveHub) UnregisterMember(userID, connID string) {
	h.mu.Lock()
	var m *LiveMember
	if perUser := h.members[userID]; perUser != nil {
		m = perUser[connID]
		delete(perUser, connID)
		if len(perUser) == 0 {
			delete(h.members, userID)
		}
	}
	if m != nil && m.Sink != nil {
		m.Sink.SetOnViewChange(nil)
	}
	var unsub *nats.Subscription
	if prevView, ok := h.memberViews[connID]; ok {
		delete(h.memberViews, connID)
		unsub = h.removeChatViewerLocked(prevView)
	}
	h.mu.Unlock()

	if unsub != nil {
		_ = unsub.Unsubscribe()
	}
}

func (h *LiveHub) drainPendingConnLocked(connID string) ([]*pendingMachineReq, []*pendingToolDispatch) {
	var dropped []*pendingMachineReq
	for reqID, pending := range h.machineRequests {
		if pending.connID == connID {
			delete(h.machineRequests, reqID)
			dropped = append(dropped, pending)
		}
	}
	var droppedTools []*pendingToolDispatch
	for callID, pending := range h.pendingToolDispatches {
		if pending.connID == connID {
			delete(h.pendingToolDispatches, callID)
			droppedTools = append(droppedTools, pending)
		}
	}
	for reqID, stream := range h.harnessStreams {
		if stream.connID == connID {
			delete(h.harnessStreams, reqID)
			if !stream.closed {
				stream.closed = true
				if stream.queue != nil {
					stream.queue.CloseGraceful()
				}
				if stream.remoteSubject != "" && h.bus != nil {
					b := h.bus
					subj := stream.remoteSubject
					go func() {
						raw, _ := json.Marshal(harnessEventRPC{Closed: true})
						_ = b.Publish(subj, raw)
					}()
				}
			}
		}
	}
	return dropped, droppedTools
}

func drainSubscriptions(subs []*nats.Subscription) {
	for _, sub := range subs {
		if sub != nil {
			if err := sub.Drain(); err != nil {
				_ = sub.Unsubscribe()
			}
		}
	}
}

func failDroppedPending(dropped []*pendingMachineReq, droppedTools []*pendingToolDispatch) {
	for _, p := range dropped {
		select {
		case p.ch <- machineRespOutcome{dropped: true}:
		default:
		}
	}
	for _, p := range droppedTools {
		select {
		case p.ch <- toolDispatchOutcome{dropped: true}:
		default:
		}
	}
}

// RegisterMachine claims the singleton WebSocket slot for machineID.
// A duplicate connection for the same machineID by the same user displaces the prior slot
// (sending a `displaced` frame and signaling shutdown on the old socket).
// A connection by a different user is rejected with ErrForeignOwner.
func (h *LiveHub) RegisterMachine(m *LiveMember, machineID, instance string) (displaced bool, err error) {
	displaced, notify, err := h.claimMachine(m, machineID, instance)
	if notify != nil {
		notify()
	}
	return displaced, err
}

// Run the status fan-out after releasing the registration transaction.
// The feed reads the database through its own connection.
func (h *LiveHub) claimMachine(m *LiveMember, machineID, instance string) (displaced bool, notify func(), err error) {
	var oldSlot *machineSlot
	var dropped []*pendingMachineReq
	var droppedTools []*pendingToolDispatch
	var notifyOnline bool
	var b *bus.Bus
	var cb func(machineID, userID, orgID string, online bool)

	h.mu.Lock()
	existing := h.machines[machineID]
	if existing != nil && existing.holder.UserID != m.UserID {
		h.mu.Unlock()
		return false, nil, ErrForeignOwner
	}
	replacing := existing != nil
	count := h.socketCountLocked(m.UserID)
	if replacing && count > 0 {
		count--
	}
	if count >= MaxSocketsPerUser {
		h.mu.Unlock()
		return false, nil, ErrSocketCap
	}
	wasRemoteOnline := h.isRemoteOnlineLocked(machineID, time.Now())
	delete(h.remoteMachines, machineID)
	oldSlot = existing
	if oldSlot != nil {
		dropped, droppedTools = h.drainPendingConnLocked(oldSlot.holder.ConnID)
	}
	h.machines[machineID] = &machineSlot{holder: m, instance: instance}
	notifyOnline = !replacing && !wasRemoteOnline
	b = h.bus
	cb = h.OnMachineStatus
	h.mu.Unlock()

	if oldSlot != nil {
		failDroppedPending(dropped, droppedTools)
		oldSlot.holder.Sink.Displace()
		displaced = true
	}
	if b != nil {
		h.ensureMachineRPCSubs(b, machineID)
		if raw, err := json.Marshal(machineDisplaceMsg{ExcludePodID: b.PodID()}); err == nil {
			_ = b.Publish(bus.MachineDisplaceSubject(machineID), raw)
		}
		if raw, err := json.Marshal(machinePresenceMsg{
			MachineID: machineID,
			OrgID:     m.OrgID,
			UserID:    m.UserID,
			Label:     m.Label,
			PodID:     b.PodID(),
			Online:    true,
		}); err == nil {
			_ = b.Publish(bus.MachinePresenceSubject, raw)
		}
		flushCtx, cancel := context.WithTimeout(context.Background(), machineBusFlushTimeout)
		_ = b.Flush(flushCtx)
		cancel()
	}
	if notifyOnline && cb != nil {
		notify = func() { cb(machineID, m.UserID, m.OrgID, true) }
	}
	return displaced, notify, nil
}

// UnregisterMachine releases a Machine connection, failing any in-flight machine requests
// and emitting offline status if it still held the slot.
func (h *LiveHub) UnregisterMachine(machineID, connID string) {
	var dropped []*pendingMachineReq
	var droppedTools []*pendingToolDispatch
	var wentOffline *LiveMember
	var subs []*nats.Subscription
	var stillRemote bool
	var b *bus.Bus
	var onStatus func(machineID, userID, orgID string, online bool)
	var onDisc func(machineID, connID string)

	h.mu.Lock()
	dropped, droppedTools = h.drainPendingConnLocked(connID)
	if slot := h.machines[machineID]; slot != nil && slot.holder.ConnID == connID {
		delete(h.machines, machineID)
		wentOffline = slot.holder
		subs = h.machineSubs[machineID]
		delete(h.machineSubs, machineID)
		stillRemote = h.isRemoteOnlineLocked(machineID, time.Now())
	}
	b = h.bus
	onStatus = h.OnMachineStatus
	onDisc = h.OnMachineDisconnected
	h.mu.Unlock()

	drainSubscriptions(subs)
	failDroppedPending(dropped, droppedTools)
	if wentOffline != nil {
		if b != nil {
			if raw, err := json.Marshal(machinePresenceMsg{
				MachineID: machineID,
				OrgID:     wentOffline.OrgID,
				UserID:    wentOffline.UserID,
				Label:     wentOffline.Label,
				PodID:     b.PodID(),
				Online:    false,
			}); err == nil {
				_ = b.Publish(bus.MachinePresenceSubject, raw)
			}
		}
		if !stillRemote && onStatus != nil {
			onStatus(machineID, wentOffline.UserID, wentOffline.OrgID, false)
		}
	}
	if onDisc != nil {
		onDisc(machineID, connID)
	}
}

func (h *LiveHub) displaceMachineLocal(machineID string) bool {
	h.mu.Lock()
	slot := h.machines[machineID]
	if slot == nil {
		h.mu.Unlock()
		return false
	}
	delete(h.machines, machineID)
	dropped, droppedTools := h.drainPendingConnLocked(slot.holder.ConnID)
	subs := h.machineSubs[machineID]
	delete(h.machineSubs, machineID)
	stillRemote := h.isRemoteOnlineLocked(machineID, time.Now())
	b := h.bus
	onStatus := h.OnMachineStatus
	h.mu.Unlock()

	drainSubscriptions(subs)
	failDroppedPending(dropped, droppedTools)
	slot.holder.Sink.Displace()
	if b != nil {
		if raw, err := json.Marshal(machinePresenceMsg{
			MachineID: machineID,
			OrgID:     slot.holder.OrgID,
			UserID:    slot.holder.UserID,
			Label:     slot.holder.Label,
			PodID:     b.PodID(),
			Online:    false,
		}); err == nil {
			_ = b.Publish(bus.MachinePresenceSubject, raw)
		}
	}
	if !stillRemote && onStatus != nil {
		onStatus(machineID, slot.holder.UserID, slot.holder.OrgID, false)
	}
	return true
}

// DisplaceMachine forcibly evicts a live Machine slot locally and across sibling replicas
// (e.g., on deauthorization or re-pair adoption).
func (h *LiveHub) DisplaceMachine(machineID string) bool {
	localDisplaced := h.displaceMachineLocal(machineID)

	h.mu.Lock()
	var remoteEntry *remoteMachineEntry
	if entry, ok := h.remoteMachines[machineID]; ok {
		delete(h.remoteMachines, machineID)
		if time.Now().Before(entry.ExpiresAt) {
			cp := entry
			remoteEntry = &cp
		}
	}
	b := h.bus
	onStatus := h.OnMachineStatus
	h.mu.Unlock()

	if remoteEntry != nil && !localDisplaced && onStatus != nil {
		onStatus(machineID, remoteEntry.UserID, remoteEntry.OrgID, false)
	}
	if b != nil {
		if raw, err := json.Marshal(machineDisplaceMsg{ExcludePodID: b.PodID()}); err == nil {
			_ = b.Publish(bus.MachineDisplaceSubject(machineID), raw)
		}
		flushCtx, cancel := context.WithTimeout(context.Background(), machineBusFlushTimeout)
		_ = b.Flush(flushCtx)
		cancel()
	}
	return localDisplaced || remoteEntry != nil
}

// IsMachineLocal reports whether machineID holds an active WebSocket slot on this pod.
func (h *LiveHub) IsMachineLocal(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.machines[machineID]
	return ok
}

// MachineOnline reports whether machineID holds an active WebSocket slot on this pod or a peer pod.
func (h *LiveHub) MachineOnline(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if _, ok := h.machines[machineID]; ok {
		return true
	}
	return h.isRemoteOnlineLocked(machineID, time.Now())
}

// IsMachineOnline is an alias for MachineOnline.
func (h *LiveHub) IsMachineOnline(machineID string) bool {
	return h.MachineOnline(machineID)
}

// MachineLabel returns the connected machine's label (falling back to machineID).
func (h *LiveHub) MachineLabel(machineID string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if slot := h.machines[machineID]; slot != nil {
		if slot.holder.Label != "" {
			return slot.holder.Label
		}
		return machineID
	}
	if entry, ok := h.remoteMachines[machineID]; ok && time.Now().Before(entry.ExpiresAt) {
		if entry.Label != "" {
			return entry.Label
		}
		return machineID
	}
	return ""
}

// SendToolDispatch sends a tool_dispatch frame to a live local Machine socket.
func (h *LiveHub) SendToolDispatch(machineID, orgID, chatID, callID, name, arguments, workdir string) (string, bool) {
	return h.SendToolDispatchForUser(machineID, orgID, "", chatID, callID, name, arguments, workdir)
}

// SendToolDispatchForUser sends a tool_dispatch frame to a live local Machine socket,
// verifying slot ownership matches userID when userID is non-empty.
func (h *LiveHub) SendToolDispatchForUser(machineID, orgID, userID, chatID, callID, name, arguments, workdir string) (string, bool) {
	h.mu.RLock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != orgID || (userID != "" && slot.holder.UserID != userID) {
		h.mu.RUnlock()
		return "", false
	}
	holder := slot.holder
	h.mu.RUnlock()

	ok := holder.Sink.Send(ServerFrame{
		Type:      "tool_dispatch",
		ChatID:    chatID,
		CallID:    callID,
		Name:      name,
		Arguments: arguments,
		Workdir:   workdir,
	})
	if !ok {
		return "", false
	}
	return holder.ConnID, true
}

// SendToolCancel sends a tool_cancel frame to the local Machine connection that accepted the call.
func (h *LiveHub) SendToolCancel(machineID, orgID, connID, callID string) bool {
	h.mu.RLock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != orgID || (connID != "" && slot.holder.ConnID != connID) {
		h.mu.RUnlock()
		return false
	}
	holder := slot.holder
	h.mu.RUnlock()

	return holder.Sink.Send(ServerFrame{
		Type:   "tool_cancel",
		CallID: callID,
	})
}

func (h *LiveHub) sendToolCancelAnyConn(machineID, orgID, callID string) bool {
	return h.SendToolCancel(machineID, orgID, "", callID)
}

// DispatchToolRemote dispatches a tool_dispatch request to a Machine connected on a peer replica over Core NATS.
func (h *LiveHub) DispatchToolRemote(ctx context.Context, machineID string, req ToolDispatchRPCRequest) (ToolDispatchRPCResponse, error) {
	h.mu.RLock()
	b := h.bus
	h.mu.RUnlock()
	if b == nil {
		return ToolDispatchRPCResponse{}, ErrMachineOffline
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		return ToolDispatchRPCResponse{}, err
	}
	msg, err := b.Request(ctx, bus.MachineDispatchSubject(machineID), rawReq)
	if err != nil {
		if errors.Is(err, nats.ErrNoResponders) {
			return ToolDispatchRPCResponse{}, ErrMachineOffline
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return ToolDispatchRPCResponse{}, ErrMachineTimeout
		}
		return ToolDispatchRPCResponse{}, err
	}
	var resp ToolDispatchRPCResponse
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return ToolDispatchRPCResponse{}, err
	}
	switch resp.ErrorCode {
	case "offline":
		return ToolDispatchRPCResponse{}, ErrMachineOffline
	case "timeout":
		return ToolDispatchRPCResponse{}, ErrMachineTimeout
	case "foreign_owner":
		return ToolDispatchRPCResponse{}, ErrForeignOwner
	}
	return resp, nil
}

// SendToolCancelRemote publishes a tool_cancel notification for machineID over Core NATS.
func (h *LiveHub) SendToolCancelRemote(machineID, orgID, callID string) bool {
	h.mu.RLock()
	b := h.bus
	h.mu.RUnlock()
	if b == nil || callID == "" {
		return false
	}
	raw, err := json.Marshal(ToolCancelRPCMessage{OrgID: orgID, CommandID: callID})
	if err != nil {
		return false
	}
	return b.Publish(bus.MachineCancelSubject(machineID), raw) == nil
}

// MachineRequest sends a control-plane machine_request frame and awaits its machine_response.
// If ctx carries an authenticated auth.User, the live machine slot must belong to that user.
func (h *LiveHub) MachineRequest(ctx context.Context, machineID, orgID, op string, payload any, timeout time.Duration) (json.RawMessage, error) {
	userID := ""
	if caller := auth.UserFromContext(ctx); caller != nil {
		userID = caller.ID
	}
	return h.MachineRequestForUser(ctx, machineID, orgID, userID, op, payload, timeout)
}

// MachineRequestForUser sends a control-plane machine_request frame and awaits its machine_response,
// routing over the local socket if connected here or via Core NATS request-reply to a peer replica.
func (h *LiveHub) MachineRequestForUser(ctx context.Context, machineID, orgID, userID, op string, payload any, timeout time.Duration) (json.RawMessage, error) {
	if userID == "" {
		if caller := auth.UserFromContext(ctx); caller != nil {
			userID = caller.ID
		}
	}
	h.mu.RLock()
	isLocal := h.machines[machineID] != nil
	b := h.bus
	h.mu.RUnlock()

	if isLocal {
		return h.machineRequestLocal(ctx, machineID, orgID, userID, op, payload, timeout)
	}
	if b == nil {
		return nil, ErrMachineOffline
	}
	return h.machineRequestRemote(ctx, b, machineID, orgID, userID, op, payload, timeout)
}

func (h *LiveHub) machineRequestRemote(ctx context.Context, b *bus.Bus, machineID, orgID, userID, op string, payload any, timeout time.Duration) (json.RawMessage, error) {
	var rawPayload json.RawMessage
	if payload == nil {
		rawPayload = json.RawMessage("null")
	} else {
		enc, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		rawPayload = enc
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	rawReq, err := json.Marshal(machineRequestRPC{
		OrgID:     orgID,
		UserID:    userID,
		Op:        op,
		Payload:   rawPayload,
		TimeoutMs: int(timeout.Milliseconds()),
	})
	if err != nil {
		return nil, err
	}
	msg, err := b.Request(reqCtx, bus.MachineRequestSubject(machineID), rawReq)
	if err != nil {
		if errors.Is(err, nats.ErrNoResponders) {
			return nil, ErrMachineOffline
		}
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, ErrMachineTimeout
		}
		return nil, err
	}
	var resp machineResponseRPC
	if err := json.Unmarshal(msg.Data, &resp); err != nil {
		return nil, err
	}
	if !resp.OK {
		switch resp.ErrorCode {
		case "offline":
			return nil, ErrMachineOffline
		case "timeout":
			return nil, ErrMachineTimeout
		case "foreign_owner":
			return nil, ErrForeignOwner
		case "rejected":
			return nil, ErrMachineRejected
		}
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		return nil, ErrMachineRejected
	}
	return resp.Payload, nil
}

func (h *LiveHub) machineRequestLocal(ctx context.Context, machineID, orgID, userID, op string, payload any, timeout time.Duration) (json.RawMessage, error) {
	var rawPayload json.RawMessage
	if payload == nil {
		rawPayload = json.RawMessage("null")
	} else {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		rawPayload = b
	}

	reqID := crypto.UUIDv7()
	ch := make(chan machineRespOutcome, 1)

	h.mu.Lock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != orgID {
		h.mu.Unlock()
		return nil, ErrMachineOffline
	}
	if userID != "" && slot.holder.UserID != userID {
		h.mu.Unlock()
		return nil, ErrForeignOwner
	}
	// Check the current destination under the same lock as slot selection.
	// The registration may have changed since the publisher listed Machines.
	if op == "skills.sync_v1" && !slot.holder.personalMachine.Load() {
		h.mu.Unlock()
		return nil, ErrForeignOwner
	}
	holder := slot.holder
	h.machineRequests[reqID] = &pendingMachineReq{
		connID: holder.ConnID,
		orgID:  orgID,
		ch:     ch,
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.machineRequests, reqID)
		h.mu.Unlock()
	}()

	frame := ServerFrame{
		Type:      "machine_request",
		RequestID: reqID,
		Op:        op,
		Payload:   rawPayload,
	}
	if string(rawPayload) == "null" {
		frame.hasNullPayload = true
	}
	if !holder.Sink.Send(frame) {
		return nil, ErrMachineOffline
	}

	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case out := <-ch:
		if out.dropped {
			return nil, ErrMachineOffline
		}
		if !out.ok {
			if out.errMsg != "" {
				return nil, errors.New(out.errMsg)
			}
			return nil, ErrMachineRejected
		}
		return out.payload, nil
	case <-timer.C:
		return nil, ErrMachineTimeout
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ResolveMachineResponse delivers a paired Machine's machine_response to its pending waiter.
func (h *LiveHub) ResolveMachineResponse(m *LiveMember, requestID string, ok bool, payload json.RawMessage, errMsg string) {
	h.mu.Lock()
	pending := h.machineRequests[requestID]
	if pending == nil || pending.connID != m.ConnID || pending.orgID != m.OrgID {
		h.mu.Unlock()
		return
	}
	delete(h.machineRequests, requestID)
	h.mu.Unlock()

	select {
	case pending.ch <- machineRespOutcome{ok: ok, payload: payload, errMsg: errMsg}:
	default:
	}
}

func (h *LiveHub) handleRemoteHarnessOpenMsg(machineID string, msg *nats.Msg) {
	if msg.Reply == "" {
		return
	}
	var req harnessStreamOpenRPC
	if err := json.Unmarshal(msg.Data, &req); err != nil || req.RequestID == "" || req.EventSubject == "" {
		raw, _ := json.Marshal(harnessAckRPC{OK: false, ErrorCode: "invalid", Error: "invalid harness open request"})
		_ = msg.Respond(raw)
		return
	}
	h.mu.Lock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder == nil || (req.OrgID != "" && slot.holder.OrgID != req.OrgID) {
		h.mu.Unlock()
		raw, _ := json.Marshal(harnessAckRPC{OK: false, ErrorCode: "offline", Error: ErrMachineOffline.Error()})
		_ = msg.Respond(raw)
		return
	}
	if h.harnessStreams == nil {
		h.harnessStreams = make(map[string]*pendingHarnessStream)
	}
	h.harnessStreams[req.RequestID] = &pendingHarnessStream{
		connID:        slot.holder.ConnID,
		orgID:         slot.holder.OrgID,
		remoteSubject: req.EventSubject,
	}
	h.mu.Unlock()

	raw, _ := json.Marshal(harnessAckRPC{OK: true})
	_ = msg.Respond(raw)
}

func (h *LiveHub) handleRemoteHarnessCloseMsg(msg *nats.Msg) {
	var req harnessStreamCloseRPC
	if err := json.Unmarshal(msg.Data, &req); err != nil || req.RequestID == "" {
		return
	}
	h.mu.Lock()
	if cur, ok := h.harnessStreams[req.RequestID]; ok && (req.OrgID == "" || cur.orgID == req.OrgID) {
		cur.closed = true
		delete(h.harnessStreams, req.RequestID)
	}
	h.mu.Unlock()
}

func (h *LiveHub) handleRemoteHarnessControlMsg(machineID string, msg *nats.Msg) {
	if msg.Reply == "" {
		return
	}
	var req harnessControlRPC
	if err := json.Unmarshal(msg.Data, &req); err != nil || req.RequestID == "" {
		raw, _ := json.Marshal(harnessAckRPC{OK: false, ErrorCode: "invalid", Error: "invalid harness control request"})
		_ = msg.Respond(raw)
		return
	}
	if err := h.sendHarnessControlLocal(machineID, req.OrgID, req.RequestID, req.Op, req.Payload); err != nil {
		raw, _ := json.Marshal(harnessAckRPC{OK: false, ErrorCode: "offline", Error: err.Error()})
		_ = msg.Respond(raw)
		return
	}
	raw, _ := json.Marshal(harnessAckRPC{OK: true})
	_ = msg.Respond(raw)
}

// OpenHarnessStream registers a streaming waiter for harness_event frames from
// machineID correlated by requestID. When machineID is connected on a peer
// replica, registration and events are routed transparently over Core NATS.
// The returned channel closes when closeFn is called or if the machine disconnects.
func (h *LiveHub) OpenHarnessStream(machineID, orgID, requestID string) (<-chan json.RawMessage, func(), error) {
	if h == nil || machineID == "" || requestID == "" {
		return nil, nil, ErrMachineOffline
	}
	h.mu.Lock()
	slot := h.machines[machineID]
	if slot != nil && slot.holder != nil && (orgID == "" || slot.holder.OrgID == orgID) {
		q := newHarnessEventQueue(128)
		stream := &pendingHarnessStream{
			connID: slot.holder.ConnID,
			orgID:  slot.holder.OrgID,
			queue:  q,
		}
		if h.harnessStreams == nil {
			h.harnessStreams = make(map[string]*pendingHarnessStream)
		}
		h.harnessStreams[requestID] = stream
		h.mu.Unlock()

		closeFn := func() {
			h.mu.Lock()
			if cur, ok := h.harnessStreams[requestID]; ok && cur == stream {
				delete(h.harnessStreams, requestID)
			}
			if !stream.closed {
				stream.closed = true
				if stream.queue != nil {
					stream.queue.CloseImmediate()
				}
			}
			h.mu.Unlock()
		}
		return q.out, closeFn, nil
	}
	b := h.bus
	h.mu.Unlock()

	if b == nil {
		return nil, nil, ErrMachineOffline
	}

	eventSubject := bus.MachineHarnessEventSubject(requestID)
	q := newHarnessEventQueue(256)

	sub, err := b.Subscribe(eventSubject, func(msg *nats.Msg) {
		var ev harnessEventRPC
		if err := json.Unmarshal(msg.Data, &ev); err != nil {
			return
		}
		if ev.Closed {
			q.CloseGraceful()
			return
		}
		cp := append(json.RawMessage(nil), ev.Event...)
		q.Push(cp)
	})
	if err != nil {
		q.CloseImmediate()
		return nil, nil, err
	}

	rawReq, err := json.Marshal(harnessStreamOpenRPC{
		OrgID:        orgID,
		RequestID:    requestID,
		EventSubject: eventSubject,
	})
	if err != nil {
		_ = sub.Unsubscribe()
		q.CloseImmediate()
		return nil, nil, err
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	respMsg, err := b.Request(reqCtx, bus.MachineHarnessOpenSubject(machineID), rawReq)
	if err != nil {
		_ = sub.Unsubscribe()
		q.CloseImmediate()
		if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, ErrMachineOffline
		}
		return nil, nil, err
	}
	var ack harnessAckRPC
	if err := json.Unmarshal(respMsg.Data, &ack); err != nil || !ack.OK {
		_ = sub.Unsubscribe()
		q.CloseImmediate()
		return nil, nil, ErrMachineOffline
	}

	closeFn := func() {
		_ = sub.Unsubscribe()
		q.CloseImmediate()
		rawClose, _ := json.Marshal(harnessStreamCloseRPC{
			OrgID:     orgID,
			RequestID: requestID,
		})
		_ = b.Publish(bus.MachineHarnessCloseSubject(machineID), rawClose)
	}
	return q.out, closeFn, nil
}

// DeliverHarnessEvent delivers an inbound harness_event frame from a paired
// Machine to the open harness stream waiter (local or remote over NATS) for requestID.
func (h *LiveHub) DeliverHarnessEvent(m *LiveMember, requestID string, payload json.RawMessage) {
	if h == nil || m == nil || requestID == "" {
		return
	}
	h.mu.Lock()
	stream := h.harnessStreams[requestID]
	if stream == nil || stream.connID != m.ConnID || stream.orgID != m.OrgID || stream.closed {
		h.mu.Unlock()
		return
	}
	cp := append(json.RawMessage(nil), payload...)
	remoteSubj := stream.remoteSubject
	q := stream.queue
	b := h.bus
	h.mu.Unlock()

	if remoteSubj == "" && q != nil {
		q.Push(cp)
		return
	}

	if remoteSubj != "" && b != nil {
		raw, _ := json.Marshal(harnessEventRPC{Event: cp})
		_ = b.Publish(remoteSubj, raw)
	}
}

func isCriticalHarnessEvent(raw json.RawMessage) bool {
	var header struct {
		Type  string `json:"type"`
		Event *struct {
			Kind      string          `json:"kind"`
			SessionID string          `json:"session_id"`
			Options   json.RawMessage `json:"options"`
		} `json:"event"`
	}
	if json.Unmarshal(raw, &header) != nil {
		return true
	}
	if header.Type != "acp_event" {
		return true
	}
	if header.Event == nil {
		return false
	}
	// Pure streaming text/thinking deltas without session or option metadata are
	// disposable under backpressure. Tool calls, tool updates, session/option
	// announcements, and unknown kinds must be preserved for persisted transcripts
	// and recovery context.
	if header.Event.SessionID != "" || (len(header.Event.Options) > 0 && string(header.Event.Options) != "null") {
		return true
	}
	return header.Event.Kind != "delta" && header.Event.Kind != "thinking_delta"
}

// harnessEventQueue buffers inbound harness_event frames for a stream consumer.
// Pure streaming text/thinking deltas are shed once the disposable watermark is
// reached, whereas critical frames (tool_call, tool_call_update, session/option
// updates, permission_request, completed, error) are never dropped or evicted.
type harnessEventQueue struct {
	mu                 sync.Mutex
	cond               *sync.Cond
	items              []json.RawMessage
	maxDisposableDepth int
	closed             bool
	stopCh             chan struct{}
	stopOnce           sync.Once
	out                chan json.RawMessage
}

func newHarnessEventQueue(maxDisposableDepth int) *harnessEventQueue {
	if maxDisposableDepth <= 0 {
		maxDisposableDepth = 256
	}
	q := &harnessEventQueue{
		maxDisposableDepth: maxDisposableDepth,
		stopCh:             make(chan struct{}),
		out:                make(chan json.RawMessage, maxDisposableDepth),
	}
	q.cond = sync.NewCond(&q.mu)
	go q.pump()
	return q
}

func (q *harnessEventQueue) Push(cp json.RawMessage) {
	critical := isCriticalHarnessEvent(cp)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if !critical && len(q.items) >= q.maxDisposableDepth {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, cp)
	q.cond.Signal()
	q.mu.Unlock()
}

// CloseGraceful marks the producer side closed so any already-queued items
// drain to the consumer before out is closed.
func (q *harnessEventQueue) CloseGraceful() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

// CloseImmediate stops the pump immediately (used when the consumer cancels).
func (q *harnessEventQueue) CloseImmediate() {
	q.stopOnce.Do(func() { close(q.stopCh) })
	q.CloseGraceful()
}

func (q *harnessEventQueue) pump() {
	defer close(q.out)
	for {
		select {
		case <-q.stopCh:
			return
		default:
		}
		q.mu.Lock()
		for len(q.items) == 0 && !q.closed {
			q.cond.Wait()
		}
		select {
		case <-q.stopCh:
			q.mu.Unlock()
			return
		default:
		}
		if len(q.items) == 0 && q.closed {
			q.mu.Unlock()
			return
		}
		item := q.items[0]
		q.items[0] = nil
		q.items = q.items[1:]
		if len(q.items) == 0 {
			q.items = nil
		}
		q.mu.Unlock()

		select {
		case q.out <- item:
		case <-q.stopCh:
			return
		}
	}
}

func (h *LiveHub) sendHarnessControlLocal(machineID, orgID, requestID, op string, raw json.RawMessage) error {
	h.mu.RLock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder == nil || (orgID != "" && slot.holder.OrgID != orgID) {
		h.mu.RUnlock()
		return ErrMachineOffline
	}
	holder := slot.holder
	h.mu.RUnlock()

	frame := ServerFrame{
		Type:      "harness_control",
		RequestID: requestID,
		Op:        op,
		Payload:   raw,
	}
	if !holder.Sink.Send(frame) {
		return ErrMachineOffline
	}
	return nil
}

// SendHarnessControl sends a harness_control frame (cancel, steer,
// permission_response, set_option) to the paired Machine socket, routing over
// Core NATS when the machine is connected to a peer replica.
func (h *LiveHub) SendHarnessControl(machineID, orgID, requestID, op string, payload any) error {
	if h == nil || machineID == "" || requestID == "" {
		return ErrMachineOffline
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := h.sendHarnessControlLocal(machineID, orgID, requestID, op, raw); err == nil {
		return nil
	}

	h.mu.RLock()
	b := h.bus
	h.mu.RUnlock()
	if b == nil {
		return ErrMachineOffline
	}
	rawReq, err := json.Marshal(harnessControlRPC{
		OrgID:     orgID,
		RequestID: requestID,
		Op:        op,
		Payload:   raw,
	})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	respMsg, err := b.Request(reqCtx, bus.MachineHarnessControlSubject(machineID), rawReq)
	if err != nil {
		if errors.Is(err, nats.ErrNoResponders) || errors.Is(err, context.DeadlineExceeded) {
			return ErrMachineOffline
		}
		return err
	}
	var ack harnessAckRPC
	if err := json.Unmarshal(respMsg.Data, &ack); err != nil || !ack.OK {
		return ErrMachineOffline
	}
	return nil
}

// MemberSinksOfUser returns all browser Member sockets for userID.
func (h *LiveHub) MemberSinksOfUser(userID string) []*SocketSink {
	h.mu.RLock()
	defer h.mu.RUnlock()
	perUser := h.members[userID]
	if len(perUser) == 0 {
		return nil
	}
	out := make([]*SocketSink, 0, len(perUser))
	for _, m := range perUser {
		out = append(out, m.Sink)
	}
	return out
}

// MembersOfUser returns all connected browser LiveMember handles for userID.
func (h *LiveHub) MembersOfUser(userID string) []*LiveMember {
	h.mu.RLock()
	defer h.mu.RUnlock()
	perUser := h.members[userID]
	if len(perUser) == 0 {
		return nil
	}
	out := make([]*LiveMember, 0, len(perUser))
	for _, m := range perUser {
		out = append(out, m)
	}
	return out
}

// MembersOfOrg returns all connected browser LiveMember handles in orgID (or all orgs if orgID == "").
func (h *LiveHub) MembersOfOrg(orgID string) []*LiveMember {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []*LiveMember
	for _, perUser := range h.members {
		for _, m := range perUser {
			if orgID == "" || m.OrgID == orgID {
				out = append(out, m)
			}
		}
	}
	return out
}

// MemberUsersOfOrg returns all distinct userIDs with open Member sockets in orgID.
func (h *LiveHub) MemberUsersOfOrg(orgID string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []string
	for userID, perUser := range h.members {
		for _, m := range perUser {
			if m.OrgID == orgID {
				out = append(out, userID)
				break
			}
		}
	}
	return out
}

// SinksOfOrg returns every Member and Machine socket in orgID.
func (h *LiveHub) SinksOfOrg(orgID string) []*SocketSink {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []*SocketSink
	for _, perUser := range h.members {
		for _, m := range perUser {
			if m.OrgID == orgID {
				out = append(out, m.Sink)
			}
		}
	}
	for _, slot := range h.machines {
		if slot.holder.OrgID == orgID {
			out = append(out, slot.holder.Sink)
		}
	}
	return out
}

// OnLiveDelta pushes a streaming live_frame (delta / thinking_delta) to authorized sockets viewing chatID.
func (h *LiveHub) OnLiveDelta(chatID, commandID, kind, content string) {
	evBytes, _ := json.Marshal(StreamEvent{Type: kind, Content: content})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Seq:            Int64Ptr(0),
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastStreamFrame(chatID, frame)
}

// OnLivePhase pushes a streaming live_frame phase update to authorized sockets viewing chatID.
func (h *LiveHub) OnLivePhase(chatID, commandID, phase string) {
	if phase == "" {
		return
	}
	evBytes, _ := json.Marshal(StreamEvent{Type: "phase", Phase: phase})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Seq:            Int64Ptr(0),
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastStreamFrame(chatID, frame)
}

type streamToolStartedEvent struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Executor  string `json:"executor"`
}

type streamToolCompletedEvent struct {
	Type    string `json:"type"`
	CallID  string `json:"call_id"`
	Name    string `json:"name"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

// OnLiveToolStarted pushes a live_frame tool_started event to authorized sockets viewing chatID.
func (h *LiveHub) OnLiveToolStarted(chatID, commandID, callID, name, arguments, executor string) {
	if executor != "client" {
		executor = "server"
	}
	evBytes, _ := json.Marshal(streamToolStartedEvent{
		Type:      "tool_started",
		CallID:    callID,
		Name:      name,
		Arguments: arguments,
		Executor:  executor,
	})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Seq:            Int64Ptr(0),
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastStreamFrame(chatID, frame)
}

// OnLiveToolCompleted pushes a live_frame tool_completed event to authorized sockets viewing chatID.
func (h *LiveHub) OnLiveToolCompleted(chatID, commandID, callID, name, content string, isError bool) {
	evBytes, _ := json.Marshal(streamToolCompletedEvent{
		Type:    "tool_completed",
		CallID:  callID,
		Name:    name,
		Content: content,
		IsError: isError,
	})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Seq:            Int64Ptr(0),
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastStreamFrame(chatID, frame)
}

// OnLiveReset pushes an authoritative thread_state snapshot when live buffers are replaced.
func (h *LiveHub) OnLiveReset(chatID, _ string) {
	h.mu.RLock()
	cb := h.OnLiveResetCallback
	h.mu.RUnlock()
	if cb != nil {
		cb(context.Background(), chatID)
	}
}

const nilStreamUUID = "00000000-0000-0000-0000-000000000000"

// OnLiveDone pushes a live_frame done event to authorized sockets viewing chatID.
func (h *LiveHub) OnLiveDone(chatID, commandID, messageID string) {
	if !crypto.IsUUID(messageID) {
		if crypto.IsUUID(commandID) {
			messageID = commandID
		} else {
			messageID = nilStreamUUID
		}
	}
	evBytes, _ := json.Marshal(StreamEvent{Type: "done", MessageID: messageID})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Seq:            Int64Ptr(0),
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastStreamFrame(chatID, frame)
}

// BroadcastLiveFrame pushes a live thread frame only to authenticated sockets in orgID
// that have synced chatID and are authorized to view it (matching ownerUserID, org admin,
// and CanViewChat when configured).
func (h *LiveHub) BroadcastLiveFrame(orgID, ownerUserID, chatID string, frame ServerFrame) {
	if orgID == "" || chatID == "" {
		return
	}
	type candidate struct {
		orgID  string
		userID string
		role   string
		sink   *SocketSink
	}
	h.mu.RLock()
	canView := h.CanViewChat
	var candidates []candidate
	for _, perUser := range h.members {
		for _, m := range perUser {
			if m.OrgID != orgID {
				continue
			}
			if !m.Sink.MatchesChat(chatID) {
				continue
			}
			role := m.CurrentRole()
			if canView == nil {
				if ownerUserID == "" || (m.UserID != ownerUserID && role != "admin") {
					continue
				}
			}
			candidates = append(candidates, candidate{
				orgID:  m.OrgID,
				userID: m.UserID,
				role:   role,
				sink:   m.Sink,
			})
		}
	}
	h.mu.RUnlock()

	for _, c := range candidates {
		if canView != nil && !canView(context.Background(), c.orgID, c.userID, c.role, chatID) {
			continue
		}
		c.sink.Send(frame)
	}
}

func (h *LiveHub) broadcastStreamFrame(chatID string, frame ServerFrame) {
	if chatID == "" {
		return
	}
	h.mu.RLock()
	lookup := h.ChatOwnerLookup
	canView := h.CanViewChat
	watched := false
	for _, perUser := range h.members {
		for _, m := range perUser {
			if m.Sink.MatchesChat(chatID) {
				watched = true
				break
			}
		}
		if watched {
			break
		}
	}
	h.mu.RUnlock()
	if !watched {
		return
	}

	if lookup != nil {
		orgID, ownerUserID, ok := lookup(context.Background(), chatID)
		if !ok || orgID == "" {
			return
		}
		h.BroadcastLiveFrame(orgID, ownerUserID, chatID, frame)
		return
	}
	if canView == nil {
		return
	}

	type candidate struct {
		orgID  string
		userID string
		role   string
		sink   *SocketSink
	}
	h.mu.RLock()
	var candidates []candidate
	for _, perUser := range h.members {
		for _, m := range perUser {
			if m.OrgID != "" && m.Sink.MatchesChat(chatID) {
				candidates = append(candidates, candidate{
					orgID:  m.OrgID,
					userID: m.UserID,
					role:   m.CurrentRole(),
					sink:   m.Sink,
				})
			}
		}
	}
	h.mu.RUnlock()

	for _, c := range candidates {
		if canView(context.Background(), c.orgID, c.userID, c.role, chatID) {
			c.sink.Send(frame)
		}
	}
}

func (h *LiveHub) socketCountLocked(userID string) int {
	n := len(h.members[userID])
	for _, slot := range h.machines {
		if slot.holder.UserID == userID {
			n++
		}
	}
	return n
}
