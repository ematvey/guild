package hub

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"guild.dev/server/internal/crypto"
)

// MaxSocketsPerUser caps simultaneous open WebSockets per Member.
const MaxSocketsPerUser = 32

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
	ConnID  string
	UserID  string
	OrgID   string
	Sink    *SocketSink
	Label   string
	Surface string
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

// LiveHub tracks active Member sockets and singleton paired-Machine sockets.
type LiveHub struct {
	mu              sync.RWMutex
	members         map[string]map[string]*LiveMember // userID -> connID -> member
	machines        map[string]*machineSlot           // machineID -> slot
	machineRequests map[string]*pendingMachineReq     // requestID -> waiter

	OnMachineStatus       func(machineID, userID, orgID string, online bool)
	OnMachineDisconnected func(machineID, connID string)
	OnToolResult          func(res ToolResultPayload)
}

// NewLiveHub creates a LiveHub.
func NewLiveHub() *LiveHub {
	return &LiveHub{
		members:         make(map[string]map[string]*LiveMember),
		machines:        make(map[string]*machineSlot),
		machineRequests: make(map[string]*pendingMachineReq),
	}
}

// RegisterMember registers a browser/client Member WebSocket, enforcing MaxSocketsPerUser.
func (h *LiveHub) RegisterMember(m *LiveMember) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	perUser := h.members[m.UserID]
	if _, exists := perUser[m.ConnID]; !exists && h.socketCountLocked(m.UserID) >= MaxSocketsPerUser {
		return false
	}
	if perUser == nil {
		perUser = make(map[string]*LiveMember)
		h.members[m.UserID] = perUser
	}
	perUser[m.ConnID] = m
	return true
}

// UnregisterMember removes a Member WebSocket.
func (h *LiveHub) UnregisterMember(userID, connID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if perUser := h.members[userID]; perUser != nil {
		delete(perUser, connID)
		if len(perUser) == 0 {
			delete(h.members, userID)
		}
	}
}

// RegisterMachine claims the singleton WebSocket slot for machineID.
// A duplicate connection for the same machineID by the same user displaces the prior slot
// (sending a `displaced` frame and signaling shutdown on the old socket).
// A connection by a different user is rejected with ErrForeignOwner.
func (h *LiveHub) RegisterMachine(m *LiveMember, machineID, instance string) (displaced bool, err error) {
	var oldSlot *machineSlot
	var notifyOnline bool

	h.mu.Lock()
	existing := h.machines[machineID]
	if existing != nil && existing.holder.UserID != m.UserID {
		h.mu.Unlock()
		return false, ErrForeignOwner
	}
	replacing := existing != nil
	count := h.socketCountLocked(m.UserID)
	if replacing && count > 0 {
		count--
	}
	if count >= MaxSocketsPerUser {
		h.mu.Unlock()
		return false, ErrSocketCap
	}
	oldSlot = existing
	h.machines[machineID] = &machineSlot{holder: m, instance: instance}
	notifyOnline = !replacing
	h.mu.Unlock()

	if oldSlot != nil {
		oldSlot.holder.Sink.Displace()
		displaced = true
	}
	if notifyOnline && h.OnMachineStatus != nil {
		h.OnMachineStatus(machineID, m.UserID, m.OrgID, true)
	}
	return displaced, nil
}

// UnregisterMachine releases a Machine connection, failing any in-flight machine requests
// and emitting offline status if it still held the slot.
func (h *LiveHub) UnregisterMachine(machineID, connID string) {
	var dropped []*pendingMachineReq
	var wentOffline *LiveMember

	h.mu.Lock()
	for reqID, pending := range h.machineRequests {
		if pending.connID == connID {
			delete(h.machineRequests, reqID)
			dropped = append(dropped, pending)
		}
	}
	if slot := h.machines[machineID]; slot != nil && slot.holder.ConnID == connID {
		delete(h.machines, machineID)
		wentOffline = slot.holder
	}
	h.mu.Unlock()

	for _, p := range dropped {
		select {
		case p.ch <- machineRespOutcome{dropped: true}:
		default:
		}
	}
	if wentOffline != nil && h.OnMachineStatus != nil {
		h.OnMachineStatus(machineID, wentOffline.UserID, wentOffline.OrgID, false)
	}
	if h.OnMachineDisconnected != nil {
		h.OnMachineDisconnected(machineID, connID)
	}
}

// DisplaceMachine forcibly evicts a live Machine slot (e.g., on deauthorization or re-pair adoption).
func (h *LiveHub) DisplaceMachine(machineID string) bool {
	h.mu.Lock()
	slot := h.machines[machineID]
	if slot == nil {
		h.mu.Unlock()
		return false
	}
	delete(h.machines, machineID)
	h.mu.Unlock()

	slot.holder.Sink.Displace()
	if h.OnMachineStatus != nil {
		h.OnMachineStatus(machineID, slot.holder.UserID, slot.holder.OrgID, false)
	}
	return true
}

// MachineOnline reports whether machineID holds an active WebSocket slot.
func (h *LiveHub) MachineOnline(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.machines[machineID]
	return ok
}

// MachineLabel returns the connected machine's label (falling back to machineID).
func (h *LiveHub) MachineLabel(machineID string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	slot := h.machines[machineID]
	if slot == nil {
		return ""
	}
	if slot.holder.Label != "" {
		return slot.holder.Label
	}
	return machineID
}

// SendToolDispatch sends a tool_dispatch frame to a live Machine socket.
func (h *LiveHub) SendToolDispatch(machineID, orgID, chatID, callID, name, arguments, workdir string) (string, bool) {
	h.mu.RLock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != orgID {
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

// SendToolCancel sends a tool_cancel frame to the Machine connection that accepted the call.
func (h *LiveHub) SendToolCancel(machineID, orgID, connID, callID string) bool {
	h.mu.RLock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != orgID || slot.holder.ConnID != connID {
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

// MachineRequest sends a control-plane machine_request frame and awaits its machine_response.
func (h *LiveHub) MachineRequest(ctx context.Context, machineID, orgID, op string, payload any, timeout time.Duration) (json.RawMessage, error) {
	h.mu.RLock()
	slot := h.machines[machineID]
	if slot == nil || slot.holder.OrgID != orgID {
		h.mu.RUnlock()
		return nil, ErrMachineOffline
	}
	holder := slot.holder
	h.mu.RUnlock()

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

// OnLiveDelta pushes a streaming live_frame (delta / thinking_delta) to sockets viewing chatID.
// Implements kagent.StreamSink.
func (h *LiveHub) OnLiveDelta(chatID, commandID, kind, content string) {
	evBytes, _ := json.Marshal(StreamEvent{Type: kind, Content: content})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastToChatViewers(chatID, frame)
}

// OnLiveDone pushes a live_frame done event to sockets viewing chatID.
func (h *LiveHub) OnLiveDone(chatID, commandID, messageID string) {
	evBytes, _ := json.Marshal(StreamEvent{Type: "done", MessageID: messageID})
	frame := ServerFrame{
		Type:           "live_frame",
		ChatID:         chatID,
		GenerationID:   commandID,
		Event:          evBytes,
		hasNullMachine: true,
	}
	h.broadcastToChatViewers(chatID, frame)
}

func (h *LiveHub) broadcastToChatViewers(chatID string, frame ServerFrame) {
	h.mu.RLock()
	var targets []*SocketSink
	for _, perUser := range h.members {
		for _, m := range perUser {
			if m.Sink.MatchesChat(chatID) {
				targets = append(targets, m.Sink)
			}
		}
	}
	h.mu.RUnlock()
	for _, s := range targets {
		s.Send(frame)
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
