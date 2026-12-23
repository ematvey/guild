package machines

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"guild.dev/server/pkg/crypto"
)

// ErrMachineOffline indicates the paired Machine has no live socket connection.
var ErrMachineOffline = errors.New("machine_offline")

// ErrMachineTimeout indicates the paired Machine did not reply before the deadline.
var ErrMachineTimeout = errors.New("machine_timeout")

// IsMachineOnline reports whether the paired Machine currently has a live hub socket.
func (d *Dispatcher) IsMachineOnline(machineID string) bool {
	return d != nil && d.sender != nil && d.sender.IsMachineOnline(machineID)
}

// MachineOutboundFrame is a server-to-Machine request dispatched over the hub socket.
type MachineOutboundFrame struct {
	Type      string         `json:"type"` // "tool_dispatch" or "machine_request"
	RequestID string         `json:"request_id"`
	OrgID     string         `json:"org_id"`
	ChatID    string         `json:"chat_id,omitempty"`
	Op        string         `json:"op,omitempty"`
	Tool      string         `json:"tool,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	Payload   any            `json:"payload,omitempty"`
	Workdir   string         `json:"workdir,omitempty"`
	TimeoutMs int            `json:"timeout_ms,omitempty"`
}

// MachineInboundResult is the Machine's reply to a correlated outbound frame.
type MachineInboundResult struct {
	RequestID string          `json:"request_id"`
	OK        bool            `json:"ok"`
	IsError   bool            `json:"is_error"`
	Content   string          `json:"content,omitempty"`
	Value     json.RawMessage `json:"value,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// MachineSocketSender is the injectable hub transport used by Dispatcher.
type MachineSocketSender interface {
	IsMachineOnline(machineID string) bool
	SendToMachine(ctx context.Context, machineID string, frame MachineOutboundFrame) (connID string, err error)
	CancelTool(machineID, orgID, connID, callID string)
}

// RemoteMachineSender is optionally implemented by MachineSocketSender to route
// tool dispatches and cancellations to paired Machines connected on peer replicas.
type RemoteMachineSender interface {
	IsMachineLocal(machineID string) bool
	DispatchToolRemote(ctx context.Context, req ToolDispatchRequest, callID string) (*ToolDispatchOutcome, error)
	CancelToolRemote(machineID, orgID, callID string)
}

// ToolDispatchRequest describes one tool dispatch to a paired Machine.
type ToolDispatchRequest struct {
	MachineID string
	OrgID     string
	ChatID    string
	CallID    string
	Tool      string
	Args      map[string]any
	Workdir   string
	Timeout   time.Duration
}

// ToolDispatchOutcome is the result of a tool dispatch to a paired Machine.
type ToolDispatchOutcome struct {
	Content string
	IsError bool
	Error   string
}

const maxDepartedConns = 128

type departedConnKey struct {
	machineID string
	connID    string
}

// Dispatcher correlates outbound tool dispatches and control-plane fs requests
// over an injectable MachineSocketSender, enforcing timeouts, cancellation,
// and clean machine_offline errors.
type Dispatcher struct {
	sender         MachineSocketSender
	defaultTimeout time.Duration

	mu            sync.Mutex
	pending       map[string]pendingEntry
	departed      map[departedConnKey]struct{}
	departedOrder []departedConnKey
	departedHead  int
}

type pendingEntry struct {
	machineID string
	connID    string
	ch        chan MachineInboundResult
}

// NewDispatcher creates a Dispatcher over sender with the given default timeout.
func NewDispatcher(sender MachineSocketSender, defaultTimeout time.Duration) *Dispatcher {
	if defaultTimeout <= 0 {
		defaultTimeout = 30 * time.Second
	}
	return &Dispatcher{
		sender:         sender,
		defaultTimeout: defaultTimeout,
		pending:        make(map[string]pendingEntry),
		departed:       make(map[departedConnKey]struct{}, maxDepartedConns),
		departedOrder:  make([]departedConnKey, 0, maxDepartedConns),
	}
}

// Resolve completes an in-flight request when the hub receives a reply from a Machine.
// Returns true if a waiter was found.
func (d *Dispatcher) Resolve(res MachineInboundResult) bool {
	d.mu.Lock()
	entry, ok := d.pending[res.RequestID]
	if ok {
		delete(d.pending, res.RequestID)
	}
	d.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case entry.ch <- res:
	default:
	}
	return true
}

// FailMachine aborts every pending request for a Machine that disconnected.
func (d *Dispatcher) FailMachine(machineID string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	var doomed []pendingEntry
	for id, entry := range d.pending {
		if entry.machineID == machineID {
			doomed = append(doomed, entry)
			delete(d.pending, id)
		}
	}
	d.mu.Unlock()
	for _, entry := range doomed {
		select {
		case entry.ch <- MachineInboundResult{OK: false, IsError: true, Error: ErrMachineOffline.Error()}:
		default:
		}
	}
}

// FailConnection aborts pending requests for machineID that were accepted by connID.
// When connID is empty, it falls back to FailMachine(machineID).
func (d *Dispatcher) FailConnection(machineID, connID string) {
	if d == nil {
		return
	}
	if connID == "" {
		d.FailMachine(machineID)
		return
	}
	d.mu.Lock()
	d.recordDepartedLocked(machineID, connID)
	var doomed []pendingEntry
	for id, entry := range d.pending {
		if entry.machineID == machineID && entry.connID == connID {
			doomed = append(doomed, entry)
			delete(d.pending, id)
		}
	}
	d.mu.Unlock()
	for _, entry := range doomed {
		select {
		case entry.ch <- MachineInboundResult{OK: false, IsError: true, Error: ErrMachineOffline.Error()}:
		default:
		}
	}
}

func (d *Dispatcher) recordDepartedLocked(machineID, connID string) {
	key := departedConnKey{machineID: machineID, connID: connID}
	if d.departed == nil {
		d.departed = make(map[departedConnKey]struct{}, maxDepartedConns)
	}
	if _, exists := d.departed[key]; exists {
		return
	}
	if len(d.departedOrder) < maxDepartedConns {
		d.departedOrder = append(d.departedOrder, key)
	} else {
		oldest := d.departedOrder[d.departedHead]
		delete(d.departed, oldest)
		d.departedOrder[d.departedHead] = key
		d.departedHead = (d.departedHead + 1) % maxDepartedConns
	}
	d.departed[key] = struct{}{}
}

// Dispatch sends a tool_dispatch frame to machineID (locally if connected on this pod,
// or via peer replica RPC if connected remotely) and waits for its correlated reply.
func (d *Dispatcher) Dispatch(ctx context.Context, req ToolDispatchRequest) (*ToolDispatchOutcome, error) {
	if d == nil || d.sender == nil {
		return nil, ErrMachineOffline
	}
	if rs, ok := d.sender.(RemoteMachineSender); ok && !rs.IsMachineLocal(req.MachineID) {
		timeout := req.Timeout
		if timeout <= 0 {
			timeout = d.defaultTimeout
		}
		req.Timeout = timeout
		callID := req.CallID
		if callID == "" {
			callID = crypto.UUIDv7()
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		out, err := rs.DispatchToolRemote(reqCtx, req, callID)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, ErrMachineTimeout) || errors.Is(err, context.DeadlineExceeded) {
				rs.CancelToolRemote(req.MachineID, req.OrgID, callID)
			}
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return nil, ErrMachineTimeout
			}
			return nil, err
		}
		return out, nil
	}
	return d.DispatchLocal(ctx, req)
}

// DispatchLocal sends a tool_dispatch frame directly over a local Machine WebSocket on this pod
// and waits for its correlated tool_result or disconnect/timeout.
func (d *Dispatcher) DispatchLocal(ctx context.Context, req ToolDispatchRequest) (*ToolDispatchOutcome, error) {
	if d == nil || d.sender == nil || !d.sender.IsMachineOnline(req.MachineID) {
		return nil, ErrMachineOffline
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = d.defaultTimeout
	}
	reqID := req.CallID
	if reqID == "" {
		reqID = crypto.UUIDv7()
	}
	frame := MachineOutboundFrame{
		Type:      "tool_dispatch",
		RequestID: reqID,
		OrgID:     req.OrgID,
		ChatID:    req.ChatID,
		Tool:      req.Tool,
		Args:      req.Args,
		Workdir:   req.Workdir,
		TimeoutMs: int(timeout.Milliseconds()),
	}
	res, err := d.roundTrip(ctx, req.MachineID, frame, timeout)
	if err != nil {
		return nil, err
	}
	if res.Error == ErrMachineOffline.Error() {
		return nil, ErrMachineOffline
	}
	return &ToolDispatchOutcome{
		Content: res.Content,
		IsError: res.IsError || (!res.OK && res.Error != ""),
		Error:   res.Error,
	}, nil
}

// MachineRequest sends a control-plane machine_request frame (such as fs_list or fs_home).
func (d *Dispatcher) MachineRequest(ctx context.Context, machineID, orgID, op string, payload any, timeout time.Duration) (json.RawMessage, error) {
	if d == nil || d.sender == nil || !d.sender.IsMachineOnline(machineID) {
		return nil, ErrMachineOffline
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	reqID := crypto.UUIDv7()
	frame := MachineOutboundFrame{
		Type:      "machine_request",
		RequestID: reqID,
		OrgID:     orgID,
		Op:        op,
		Payload:   payload,
		TimeoutMs: int(timeout.Milliseconds()),
	}
	res, err := d.roundTrip(ctx, machineID, frame, timeout)
	if err != nil {
		return nil, err
	}
	if res.Error == ErrMachineOffline.Error() {
		return nil, ErrMachineOffline
	}
	if !res.OK || res.IsError {
		msg := res.Error
		if msg == "" {
			msg = res.Content
		}
		if msg == "" {
			msg = "machine request rejected"
		}
		return nil, errors.New(msg)
	}
	if len(res.Value) > 0 {
		return res.Value, nil
	}
	if res.Content != "" {
		return json.RawMessage(res.Content), nil
	}
	return json.RawMessage("null"), nil
}

// ReadProjectFile implements projects.MachineFileReader so Dispatcher can read
// AGENTS.md or other relative Project files directly from a paired Machine.
func (d *Dispatcher) ReadProjectFile(ctx context.Context, machineID, orgID, workdir, relPath string) ([]byte, error) {
	if err := ValidateProjectRelPath(relPath); err != nil {
		return nil, err
	}
	out, err := d.Dispatch(ctx, ToolDispatchRequest{
		MachineID: machineID,
		OrgID:     orgID,
		Tool:      "fs.read_project_v1",
		Args:      map[string]any{"path": relPath},
		Workdir:   workdir,
		Timeout:   8 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	if out.IsError {
		if out.Error != "" {
			return nil, errors.New(out.Error)
		}
		return nil, errors.New("read project file failed")
	}
	var parsed struct {
		DataB64 string `json:"data_b64"`
	}
	if err := json.Unmarshal([]byte(out.Content), &parsed); err != nil {
		return nil, fmt.Errorf("invalid machine read response: %w", err)
	}
	return base64.StdEncoding.DecodeString(parsed.DataB64)
}

func (d *Dispatcher) roundTrip(ctx context.Context, machineID string, frame MachineOutboundFrame, timeout time.Duration) (MachineInboundResult, error) {
	if err := ctx.Err(); err != nil {
		return MachineInboundResult{}, err
	}
	ch := make(chan MachineInboundResult, 1)
	d.mu.Lock()
	d.pending[frame.RequestID] = pendingEntry{machineID: machineID, ch: ch}
	d.mu.Unlock()
	cleanup := func() (pendingEntry, bool) {
		d.mu.Lock()
		entry, wasPending := d.pending[frame.RequestID]
		if wasPending {
			delete(d.pending, frame.RequestID)
		}
		d.mu.Unlock()
		return entry, wasPending
	}

	connID, err := d.sender.SendToMachine(ctx, machineID, frame)
	if err != nil {
		cleanup()
		if errors.Is(err, ErrMachineOffline) {
			return MachineInboundResult{}, ErrMachineOffline
		}
		return MachineInboundResult{}, fmt.Errorf("send to machine: %w", err)
	}

	if connID != "" {
		d.mu.Lock()
		if entry, ok := d.pending[frame.RequestID]; ok {
			if _, departed := d.departed[departedConnKey{machineID: machineID, connID: connID}]; departed {
				delete(d.pending, frame.RequestID)
				d.mu.Unlock()
				return MachineInboundResult{}, ErrMachineOffline
			}
			entry.connID = connID
			d.pending[frame.RequestID] = entry
		}
		d.mu.Unlock()
	}

	if err := ctx.Err(); err != nil {
		if entry, wasPending := cleanup(); wasPending && frame.Type == "tool_dispatch" {
			d.sender.CancelTool(machineID, frame.OrgID, entry.connID, frame.RequestID)
		}
		return MachineInboundResult{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		return res, nil
	case <-ctx.Done():
		if entry, wasPending := cleanup(); wasPending && frame.Type == "tool_dispatch" {
			d.sender.CancelTool(machineID, frame.OrgID, entry.connID, frame.RequestID)
		}
		return MachineInboundResult{}, ctx.Err()
	case <-timer.C:
		if entry, wasPending := cleanup(); wasPending && frame.Type == "tool_dispatch" {
			d.sender.CancelTool(machineID, frame.OrgID, entry.connID, frame.RequestID)
		}
		return MachineInboundResult{}, ErrMachineTimeout
	}
}
