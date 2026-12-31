package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/acp"
)

const (
	fsListMaxEntries         = 1000
	maxRunnerExecOutputBytes = 512 * 1024
	maxRunnerFileReadBytes   = 8 * 1024 * 1024
)

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit <= 0 {
		b.truncated += n
		return n, nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if n <= rem {
			_, _ = b.buf.Write(p)
			return n, nil
		}
		_, _ = b.buf.Write(p[:rem])
		b.truncated += n - rem
		return n, nil
	}
	b.truncated += n
	return n, nil
}

func (b *limitedBuffer) String() string {
	s := b.buf.String()
	if b.truncated > 0 {
		s += fmt.Sprintf("\n... [output truncated: %d bytes omitted] ...", b.truncated)
	}
	return s
}

type wsMachineFrame struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Op        string          `json:"op,omitempty"`
	Command   string          `json:"command,omitempty"`
	ChatID    string          `json:"chat_id,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	Workdir   string          `json:"workdir,omitempty"`
	TimeoutMs int             `json:"timeout_ms,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	OK        *bool           `json:"ok,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   *bool           `json:"is_error,omitempty"`
	Error     string          `json:"error,omitempty"`
}

func mintWSTicket(ctx context.Context, client *http.Client, serverURL, token string) (string, error) {
	endpoint := strings.TrimRight(serverURL, "/") + "/api/v1/ws/ticket"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", errAuthRequired
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("ws/ticket returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Ticket == "" {
		return "", fmt.Errorf("empty ws ticket")
	}
	return out.Ticket, nil
}

func buildWSURL(cfg runnerConfig, ticket string) (string, error) {
	serverURL, machineID, machineLabel := cfg.ServerURL, cfg.MachineID, cfg.MachineLabel
	u, err := url.Parse(strings.TrimRight(serverURL, "/") + "/api/v1/ws")
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	q := u.Query()
	q.Set("ticket", ticket)
	q.Set("machine_id", machineID)
	if machineLabel != "" {
		q.Set("machine_name", machineLabel)
	}
	q.Set("machine_os", runtime.GOOS)
	q.Set("machine_fingerprint", cfg.HardwareFingerprint)
	q.Set("machine_os_version", cfg.OSVersion)
	q.Set("machine_app_version", connectorVersion)
	q.Set("instance_id", cfg.InstanceID)
	q.Set("resume", "false")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type activeACPStream struct {
	mu          sync.Mutex
	chatID      string
	cancel      context.CancelFunc
	permWaiters map[string]chan acp.PermissionDecision
}

// wsConnHub holds the currently active WebSocket connection across reconnects
// so long-running ACP streams survive transient proxy/network drops and deliver
// their completion events once reconnected.
type wsConnHub struct {
	mu          sync.Mutex
	conn        *websocket.Conn
	writeMu     sync.Mutex
	reconnCh    chan struct{}
	streamsMu   sync.Mutex
	streams     map[string]*activeACPStream
	toolCallsMu sync.Mutex
	toolCalls   map[string]context.CancelFunc
}

func newWSConnHub() *wsConnHub {
	return &wsConnHub{
		reconnCh:  make(chan struct{}),
		streams:   make(map[string]*activeACPStream),
		toolCalls: make(map[string]context.CancelFunc),
	}
}

func (h *wsConnHub) registerToolCall(callID string, cancel context.CancelFunc) {
	if callID == "" {
		return
	}
	h.toolCallsMu.Lock()
	h.toolCalls[callID] = cancel
	h.toolCallsMu.Unlock()
}

func (h *wsConnHub) unregisterToolCall(callID string) {
	if callID == "" {
		return
	}
	h.toolCallsMu.Lock()
	delete(h.toolCalls, callID)
	h.toolCallsMu.Unlock()
}

func (h *wsConnHub) cancelToolCall(callID string) {
	if callID == "" {
		return
	}
	h.toolCallsMu.Lock()
	cancel := h.toolCalls[callID]
	delete(h.toolCalls, callID)
	h.toolCallsMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *wsConnHub) setConn(c *websocket.Conn) {
	h.mu.Lock()
	h.conn = c
	if c != nil {
		close(h.reconnCh)
		h.reconnCh = make(chan struct{})
	}
	h.mu.Unlock()
}

func (h *wsConnHub) clearConn(c *websocket.Conn) {
	h.mu.Lock()
	if h.conn == c {
		h.conn = nil
	}
	h.mu.Unlock()
}

func (h *wsConnHub) writeJSON(v any) error {
	h.mu.Lock()
	c := h.conn
	h.mu.Unlock()
	if c == nil {
		return fmt.Errorf("machine websocket disconnected")
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_ = c.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return c.WriteJSON(v)
}

func (h *wsConnHub) writePing() error {
	h.mu.Lock()
	c := h.conn
	h.mu.Unlock()
	if c == nil {
		return fmt.Errorf("machine websocket disconnected")
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := c.WriteMessage(websocket.PingMessage, nil); err != nil {
		return err
	}
	return c.WriteJSON(map[string]string{"type": "ping"})
}

// writeJSONWithReconnect retries delivery across a brief WebSocket reconnect
// window (used for terminal completed/error harness events).
func (h *wsConnHub) writeJSONWithReconnect(ctx context.Context, v any, maxWait time.Duration) error {
	if err := h.writeJSON(v); err == nil {
		return nil
	}
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		c := h.conn
		ch := h.reconnCh
		h.mu.Unlock()
		if c != nil {
			if err := h.writeJSON(v); err == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("machine websocket reconnect wait timed out")
		case <-ch:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (h *wsConnHub) cancelAllStreams() {
	h.streamsMu.Lock()
	for id, st := range h.streams {
		if st.cancel != nil {
			st.cancel()
		}
		delete(h.streams, id)
	}
	h.streamsMu.Unlock()
	h.toolCallsMu.Lock()
	for id, cancel := range h.toolCalls {
		if cancel != nil {
			cancel()
		}
		delete(h.toolCalls, id)
	}
	h.toolCallsMu.Unlock()
}

var (
	errDisplaced    = errors.New("displaced by newer connection")
	errAuthRequired = errors.New("auth required")
)

func reconnectDelay(err error, backoff time.Duration) time.Duration {
	switch {
	case errors.Is(err, errDisplaced):
		return 5 * time.Minute
	case errors.Is(err, errAuthRequired):
		return time.Minute
	default:
		return rand.N(backoff)
	}
}

// runMachineWSLoop maintains an outbound WebSocket connection to guild-server
// (/api/v1/ws) so the Machine shows Online and serves live machine RPCs
// (fs_home, fs_list, project_read, project_write, project_exec, execute, harness_run).
func runMachineWSLoop(ctx context.Context, client *http.Client, cfg runnerConfig, sup *HarnessSupervisor) {
	if cfg.ServerURL == "" || cfg.MachineID == "" {
		return
	}
	hub := newWSConnHub()
	defer hub.cancelAllStreams()
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := runMachineWSSession(ctx, client, cfg, sup, hub)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Second {
			backoff = 2 * time.Second
		}
		delay := reconnectDelay(err, backoff)
		slog.Warn("machine websocket disconnected, reconnecting", "machine_id", cfg.MachineID, "err", err, "backoff", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

func runMachineWSSession(ctx context.Context, client *http.Client, cfg runnerConfig, sup *HarnessSupervisor, hub *wsConnHub) error {
	ticket, err := mintWSTicket(ctx, client, cfg.ServerURL, cfg.Token)
	if err != nil {
		return err
	}
	wsURL, err := buildWSURL(cfg, ticket)
	if err != nil {
		return err
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer func() {
		hub.clearConn(conn)
		_ = conn.Close()
	}()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()
	link := machineLink{cfg: cfg, client: client}
	hub.setConn(conn)
	// Protocol ping/pong frames count toward inbound liveness even on quiet machines.
	renew := func() error { return conn.SetReadDeadline(time.Now().Add(45 * time.Second)) }
	ping := conn.PingHandler()
	conn.SetPingHandler(func(data string) error {
		if err := renew(); err != nil {
			return err
		}
		return ping(data)
	})
	conn.SetPongHandler(func(string) error { return renew() })
	writeJSON := hub.writeJSON

	emitHarnessEvent := func(requestID string, payload any, reliable bool) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		frame := wsMachineFrame{
			Type:      "harness_event",
			RequestID: requestID,
			Payload:   raw,
		}
		var wErr error
		if reliable {
			wErr = hub.writeJSONWithReconnect(ctx, frame, 20*time.Second)
		} else {
			wErr = hub.writeJSON(frame)
		}
		if wErr != nil {
			slog.Warn("machine ws send harness_event failed", "req_id", requestID, "err", wErr)
		}
	}

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingDone:
				return
			case <-ticker.C:
				if err := hub.writePing(); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	for {
		if err := renew(); err != nil {
			return err
		}
		_, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var frame wsMachineFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			slog.Warn("machine ws unmarshal failed", "err", err)
			continue
		}
		if frame.Type != "pong" {
			slog.Info("machine ws recv", "type", frame.Type, "op", frame.Op, "req_id", frame.RequestID)
		}
		switch frame.Type {
		case "hello":
			connectorHealthy()
			if cfg.Personal && updateWork.begin() {
				go func() {
					defer updateWork.end()
					if _, e := link.syncSkills(sessionCtx, nil); e != nil && sessionCtx.Err() == nil {
						slog.Warn("machine skill pull failed", "err", e)
					}
				}()
			}
			slog.Info("machine websocket connected", "machine_id", cfg.MachineID)

		case "displaced":
			return errDisplaced
		case "auth_required":
			return errAuthRequired
		case "machine_request":
			isolated := frame.Op == "harness_acp_start_worktree" || (frame.Op == "" && frame.Command == "harness_acp_start_worktree")
			op := frame.Op
			if isolated {
				op = "harness_acp_start"
			}
			if op == "" {
				op = frame.Command
			}
			if cfg.Personal && strings.HasPrefix(op, "harness_") {
				ok := false
				_ = writeJSON(wsMachineFrame{Type: "machine_response", RequestID: frame.RequestID, OK: &ok, Error: "harness execution requires a Team Machine"})
				continue
			}
			if op == "connector.update" || op == "connector.status" {
				_ = writeJSON(updateResponse(frame, op))
				continue
			}
			if !updateWork.begin() {
				ok := false
				_ = writeJSON(wsMachineFrame{Type: "machine_response", RequestID: frame.RequestID, OK: &ok, Error: "connector updating"})
				continue
			}
			if op == "harness_acp_steer" {
				var p struct {
					StreamID string `json:"stream_id"`
					ChatID   string `json:"chat_id"`
					Text     string `json:"text"`
				}
				if err := json.Unmarshal(frame.Payload, &p); err != nil || strings.TrimSpace(p.Text) == "" {
					ok := false
					updateWork.end()
					_ = writeJSON(wsMachineFrame{
						Type:      "machine_response",
						RequestID: frame.RequestID,
						OK:        &ok,
						Error:     "invalid harness_acp_steer payload",
					})
					continue
				}
				chatID := strings.TrimSpace(p.ChatID)
				if chatID == "" && strings.TrimSpace(p.StreamID) != "" {
					hub.streamsMu.Lock()
					if st := hub.streams[strings.TrimSpace(p.StreamID)]; st != nil {
						chatID = st.chatID
					}
					hub.streamsMu.Unlock()
				}
				var steerErr error
				if chatID == "" {
					steerErr = acp.ErrNoActiveRun
				} else {
					steerErr = sup.Steer(chatID, p.Text)
				}
				updateWork.end()
				if steerErr != nil {
					ok := false
					_ = writeJSON(wsMachineFrame{
						Type:      "machine_response",
						RequestID: frame.RequestID,
						OK:        &ok,
						Error:     steerErr.Error(),
					})
					continue
				}
				ok := true
				ackPayload, _ := json.Marshal(map[string]any{"accepted": true})
				_ = writeJSON(wsMachineFrame{
					Type:      "machine_response",
					RequestID: frame.RequestID,
					OK:        &ok,
					Payload:   ackPayload,
				})
				continue
			}
			if op == "harness_acp_start" {
				var req RunRequest
				if err := json.Unmarshal(frame.Payload, &req); err != nil || strings.TrimSpace(req.ChatID) == "" || strings.TrimSpace(req.Harness) == "" {
					ok := false
					updateWork.end()
					errMsg := "invalid harness_acp_start payload"
					if err != nil {
						errMsg = err.Error()
					}
					_ = writeJSON(wsMachineFrame{
						Type:      "machine_response",
						RequestID: frame.RequestID,
						OK:        &ok,
						Error:     errMsg,
					})
					continue
				}
				req.Isolated = isolated
				streamID := strings.TrimSpace(req.StreamID)
				if streamID == "" {
					streamID = frame.RequestID
				}
				runCtx, cancelRun := context.WithCancel(sessionCtx)
				st := &activeACPStream{
					chatID:      req.ChatID,
					cancel:      cancelRun,
					permWaiters: make(map[string]chan acp.PermissionDecision),
				}
				hub.streamsMu.Lock()
				hub.streams[streamID] = st
				hub.streamsMu.Unlock()

				ok := true
				ackPayload, _ := json.Marshal(map[string]any{"started": true, "stream_id": streamID})
				_ = writeJSON(wsMachineFrame{
					Type:      "machine_response",
					RequestID: frame.RequestID,
					OK:        &ok,
					Payload:   ackPayload,
				})

				go func(requestID string, runReq RunRequest, stream *activeACPStream) {
					defer updateWork.end()
					slog.Info("harness acp stream starting", "stream_id", requestID, "chat_id", runReq.ChatID, "harness", runReq.Harness, "model", runReq.Model)
					defer func() {
						stream.cancel()
						hub.streamsMu.Lock()
						if cur, exists := hub.streams[requestID]; exists && cur == stream {
							delete(hub.streams, requestID)
						}
						hub.streamsMu.Unlock()
					}()

					onEvent := func(ev acp.Event) {
						emitHarnessEvent(requestID, map[string]any{
							"type":  "acp_event",
							"event": ev,
						}, false)
					}
					onPerm := func(permCtx context.Context, permReq acp.PermissionRequest) (acp.PermissionDecision, error) {
						permID := strings.TrimSpace(permReq.ToolCall.ToolCallID)
						if permID == "" {
							permID = fmt.Sprintf("perm-%d", time.Now().UnixNano())
						}
						waitCh := make(chan acp.PermissionDecision, 1)
						stream.mu.Lock()
						stream.permWaiters[permID] = waitCh
						stream.mu.Unlock()
						defer func() {
							stream.mu.Lock()
							delete(stream.permWaiters, permID)
							stream.mu.Unlock()
						}()

						emitHarnessEvent(requestID, map[string]any{
							"type":          "permission_request",
							"permission_id": permID,
							"request":       permReq,
						}, true)

						select {
						case dec := <-waitCh:
							return dec, nil
						case <-permCtx.Done():
							return acp.PermissionDecision{Approved: false, Reason: "cancelled"}, permCtx.Err()
						case <-runCtx.Done():
							return acp.PermissionDecision{Approved: false, Reason: "cancelled"}, runCtx.Err()
						}
					}

					if !runReq.Isolated {
						workDir := strings.TrimSpace(runReq.WorkingDir)
						if workDir == "" {
							workDir = cfg.DefaultWorkdir
						}
						for _, wtRoot := range cfg.WorktreeRoots {
							cleanWD := filepath.Clean(workDir)
							if workDir != "" && (cleanWD == wtRoot || strings.HasPrefix(cleanWD, wtRoot+string(filepath.Separator))) {
								wtDir, wtErr := ensureChatWorktree(runCtx, wtRoot, runReq.ChatID)
								if wtErr != nil {
									emitHarnessEvent(requestID, map[string]any{"type": "error", "error": wtErr.Error()}, true)
									return
								}
								if rel, relErr := filepath.Rel(wtRoot, cleanWD); relErr == nil && rel != "." && rel != "" {
									joined, jErr := safeJoinUnder(wtDir, rel)
									if jErr != nil {
										emitHarnessEvent(requestID, map[string]any{"type": "error", "error": jErr.Error()}, true)
										return
									}
									runReq.WorkingDir = joined
								} else {
									runReq.WorkingDir = wtDir
								}
								break
							}
						}
					}
					res, runErr := sup.RunStream(runCtx, runReq, onEvent, onPerm)
					if runErr != nil {
						slog.Warn("harness acp stream failed", "stream_id", requestID, "chat_id", runReq.ChatID, "err", runErr)
						emitHarnessEvent(requestID, map[string]any{
							"type":   "error",
							"error":  runErr.Error(),
							"result": res,
						}, true)
						return
					}
					slog.Info("harness acp stream completed", "stream_id", requestID, "chat_id", runReq.ChatID, "session_id", res.SessionID, "text_len", len(res.Text))
					emitHarnessEvent(requestID, map[string]any{
						"type":   "completed",
						"result": res,
					}, true)
				}(streamID, req, st)
				continue
			}
			go func(f wsMachineFrame, rpcOp string) {
				defer updateWork.end()
				payload, rpcErr := link.rpc(sessionCtx, rpcOp, f.Payload, sup)
				ok := rpcErr == nil
				resp := wsMachineFrame{
					Type:      "machine_response",
					RequestID: f.RequestID,
					OK:        &ok,
				}
				if rpcErr != nil {
					resp.Error = rpcErr.Error()
				} else if payload != nil {
					raw, _ := json.Marshal(payload)
					resp.Payload = raw
				}
				if wErr := writeJSON(resp); wErr != nil {
					slog.Warn("machine ws send response failed", "req_id", f.RequestID, "err", wErr)
				}
			}(frame, op)
		case "harness_control":
			if cfg.Personal {
				continue
			}
			go func(f wsMachineFrame) {
				hub.streamsMu.Lock()
				st := hub.streams[f.RequestID]
				hub.streamsMu.Unlock()

				switch f.Op {
				case "cancel":
					var p struct {
						ChatID string `json:"chat_id"`
					}
					_ = json.Unmarshal(f.Payload, &p)
					chatID := strings.TrimSpace(p.ChatID)
					if chatID == "" && st != nil {
						chatID = st.chatID
					}
					if chatID != "" {
						_ = sup.Cancel(chatID)
					}
					if st != nil && st.cancel != nil {
						st.cancel()
					}

				case "steer":
					var p struct {
						ChatID string `json:"chat_id"`
						Text   string `json:"text"`
					}
					if err := json.Unmarshal(f.Payload, &p); err != nil {
						return
					}
					chatID := strings.TrimSpace(p.ChatID)
					if chatID == "" && st != nil {
						chatID = st.chatID
					}
					if chatID != "" && strings.TrimSpace(p.Text) != "" {
						if err := sup.Steer(chatID, p.Text); err != nil {
							slog.Warn("harness steer failed", "chat_id", chatID, "err", err)
						}
					}

				case "permission_response":
					var p struct {
						PermissionID string `json:"permission_id"`
						ToolCallID   string `json:"tool_call_id"`
						Approved     bool   `json:"approved"`
						OptionID     string `json:"option_id"`
						Reason       string `json:"reason"`
					}
					if err := json.Unmarshal(f.Payload, &p); err != nil || st == nil {
						return
					}
					key := strings.TrimSpace(p.PermissionID)
					if key == "" {
						key = strings.TrimSpace(p.ToolCallID)
					}
					st.mu.Lock()
					ch := st.permWaiters[key]
					if ch == nil && p.ToolCallID != "" {
						ch = st.permWaiters[p.ToolCallID]
					}
					st.mu.Unlock()
					if ch != nil {
						select {
						case ch <- acp.PermissionDecision{
							Approved: p.Approved,
							OptionID: p.OptionID,
							Reason:   p.Reason,
						}:
						default:
						}
					}

				case "set_option":
					var p struct {
						ChatID   string `json:"chat_id"`
						ConfigID string `json:"config_id"`
						Value    string `json:"value"`
					}
					if err := json.Unmarshal(f.Payload, &p); err != nil {
						return
					}
					chatID := strings.TrimSpace(p.ChatID)
					if chatID == "" && st != nil {
						chatID = st.chatID
					}
					if chatID == "" || p.ConfigID == "" {
						return
					}
					opts, err := sup.SetOption(ctx, chatID, p.ConfigID, p.Value)
					if err != nil {
						slog.Warn("harness set_option failed", "chat_id", chatID, "config_id", p.ConfigID, "err", err)
						return
					}
					if f.RequestID != "" {
						emitHarnessEvent(f.RequestID, map[string]any{
							"type": "acp_event",
							"event": acp.Event{
								Kind:    acp.EventOptionsUpdate,
								Options: &opts,
							},
						}, false)
					}
				}
			}(frame)
		case "tool_cancel":
			if frame.CallID != "" {
				hub.cancelToolCall(frame.CallID)
			}
		case "tool_dispatch":
			if !updateWork.begin() {
				isErr := true
				_ = writeJSON(wsMachineFrame{Type: "tool_result", ChatID: frame.ChatID, CallID: frame.CallID, Content: "connector updating", IsError: &isErr})
				continue
			}
			callCtx, callCancel := context.WithCancel(sessionCtx)
			if frame.CallID != "" {
				hub.registerToolCall(frame.CallID, callCancel)
			}
			go func(f wsMachineFrame, c context.Context, cancel context.CancelFunc) {
				defer updateWork.end()
				defer func() {
					if f.CallID != "" {
						hub.unregisterToolCall(f.CallID)
					}
					cancel()
				}()
				content, isErr := link.dispatch(c, f)
				if c.Err() != nil {
					return
				}
				resp := wsMachineFrame{
					Type:    "tool_result",
					ChatID:  f.ChatID,
					CallID:  f.CallID,
					Content: content,
					IsError: &isErr,
				}
				// Account for JSON escaping and base64 expansion before the hub read limit.
				if encoded, _ := json.Marshal(resp); len(encoded) >= 8<<20 {
					isErr = true
					resp.Content, _ = toolError(fileFailure{"too_large", "tool result exceeds the machine socket frame limit"})
				}
				_ = writeJSON(resp)
			}(frame, callCtx, callCancel)
		}
	}
}

type machineLink struct {
	cfg    runnerConfig
	client *http.Client
}

func (link machineLink) dispatch(ctx context.Context, f wsMachineFrame) (string, bool) {
	toolName := f.Name
	if toolName == "" {
		toolName = f.Tool
	}
	payload := f.Args
	if len(payload) == 0 && f.Arguments != "" {
		payload = json.RawMessage(f.Arguments)
	}
	if len(payload) == 0 {
		payload = f.Payload
	}
	// The server binds the approved root on the envelope. Arguments cannot replace it.
	if !validMachineRoot(f.Workdir) {
		return toolError(fmt.Errorf("expected an absolute workspace folder"))
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(payload, &args); err != nil || args == nil {
		return toolError(fmt.Errorf("invalid tool arguments"))
	}
	for key := range args {
		if strings.EqualFold(key, "folder") {
			delete(args, key)
		}
	}
	if mode, ok := args["isolation_mode"]; ok {
		var isolation string
		if json.Unmarshal(mode, &isolation) != nil || isolation != "worktree" || link.cfg.Personal {
			return toolError(fmt.Errorf("invalid Team isolation mode"))
		}
		var approved string
		for _, root := range link.cfg.WorktreeRoots {
			if root == filepath.Clean(f.Workdir) {
				approved = root
				break
			}
		}
		if approved == "" {
			return toolError(fmt.Errorf("worktree root is not configured on this Machine"))
		}
		dir, err := ensureChatWorktree(ctx, approved, f.ChatID)
		if err != nil {
			return toolError(err)
		}
		f.Workdir = dir
	}
	args["folder"], _ = json.Marshal(f.Workdir)
	payload, _ = json.Marshal(args)
	var res any
	var err error
	switch toolName {
	case "execute", "project_exec", "machine_exec":
		res, err = runShellWithLog(ctx, payload, link.cfg.Personal)
	default:
		res, err = link.fileOperation(ctx, toolName, payload)
	}
	if err != nil {
		return toolError(err)
	}
	if text, ok := res.(string); ok {
		return text, false
	}
	if m, ok := res.(map[string]any); ok {
		if out, ok := m["stdout"].(string); ok {
			stderr, _ := m["stderr"].(string)
			exitCode, _ := m["exit_code"].(int)
			if stderr != "" {
				if out != "" {
					out += "\n"
				}
				out += stderr
			}
			if out != "" && !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			notice, _ := m["log_notice"].(string)
			return out + fmt.Sprintf("exit code: %d", exitCode) + notice, exitCode != 0
		}
	}
	raw, _ := json.Marshal(res)
	return string(raw), false
}

func (link machineLink) rpc(ctx context.Context, op string, rawPayload json.RawMessage, sup *HarnessSupervisor) (any, error) {
	switch op {
	case "capabilities":
		ops := []string{"fs_home", "fs_list", "fs.read_raw_v1", "fs.read_project_v1", "fs.write_project_v1", "fs.stat_v1", "machine_read", "machine_write", "machine_edit", "machine_exec", "project_read", "project_write", "project_edit", "project_exec", "execute", "connector.status", "connector.update"}
		if link.cfg.Personal {
			ops = append(ops, "skills.sync_v1", "fs.fetch_v1")
		} else {
			ops = append(ops, "harness_run", "harness_acp_start")
		}
		return map[string]any{"operations": ops}, nil
	case "skills.sync_v1":
		if !link.cfg.Personal {
			return nil, fmt.Errorf("skill sync requires a personal machine")
		}
		return link.syncSkills(ctx, rawPayload)
	case "fs_home":
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			home = "/"
		}
		return map[string]any{"home": home}, nil

	case "fs_list":
		var req struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, err
		}
		p := strings.TrimSpace(req.Path)
		if p == "" {
			return nil, fmt.Errorf("missing path")
		}
		if !validMachineRoot(p) {
			return nil, fmt.Errorf("path must be absolute")
		}
		// The owner can browse absolute directories to select a root. Reject
		// traversal before opening a directory-only handle for this listing.
		for _, part := range strings.Split(filepath.ToSlash(p), "/") {
			if part == ".." {
				return nil, fmt.Errorf("invalid directory path")
			}
		}
		root, err := os.OpenRoot(filepath.Clean(p))
		if err != nil {
			return nil, err
		}
		defer root.Close()
		dir, err := root.Open(".")
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		return listMachineDirectory(dir, "")

	case "harness_run":
		if link.cfg.Personal {
			return nil, fmt.Errorf("harness execution requires a Team Machine")
		}
		var req RunRequest
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, fmt.Errorf("invalid harness_run payload: %w", err)
		}
		return sup.Run(ctx, req)

	default:
		// Personal files are reached only through server-scoped tool dispatch.
		if link.cfg.Personal {
			return nil, fmt.Errorf("unsupported machine RPC %q", op)
		}
		if op == "execute" || op == "project_exec" || op == "machine_exec" {
			return runShell(ctx, rawPayload)
		}
		return link.fileOperation(ctx, op, rawPayload)
	}
}

func listMachineDirectory(dir *os.File, path string) (map[string]any, error) {
	entries, err := dir.ReadDir(fsListMaxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	type entry struct {
		Name  string `json:"name"`
		IsDir bool   `json:"is_dir"`
	}
	items := make([]entry, 0, len(entries))
	for _, e := range entries[:min(len(entries), fsListMaxEntries)] {
		items = append(items, entry{e.Name(), e.IsDir()})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		return items[i].Name < items[j].Name
	})
	result := map[string]any{"entries": items}
	if len(entries) > fsListMaxEntries {
		result["truncated"] = true
	}
	if path != "" {
		result["path"] = path
	}
	return result, nil
}

func runShell(ctx context.Context, rawPayload json.RawMessage) (any, error) {
	return runShellWithLog(ctx, rawPayload, false)
}

func runShellWithLog(ctx context.Context, rawPayload json.RawMessage, saveLog bool) (any, error) {
	var req struct {
		Folder      string `json:"folder"`
		Subdir      string `json:"subdir"`
		Cwd         string `json:"cwd"`
		Command     string `json:"command"`
		ListDir     string `json:"list_dir"`
		DiscoverDir string `json:"discover_dir"`
		Timeout     int    `json:"timeout_seconds"`
		TimeoutMs   int    `json:"timeout_ms"`
	}
	if err := json.Unmarshal(rawPayload, &req); err != nil {
		return nil, err
	}
	workdir := req.Folder
	if !validMachineRoot(workdir) {
		return nil, fmt.Errorf("invalid workspace")
	}
	if req.Cwd == "" {
		req.Cwd = req.Subdir
	}
	if req.Cwd != "" && req.Cwd != "." {
		if !validRelative(req.Cwd) {
			return nil, fmt.Errorf("invalid relative cwd")
		}
		var err error
		workdir, err = safeJoinUnder(workdir, req.Cwd)
		if err != nil {
			return nil, err
		}
	}
	listTarget := strings.TrimSpace(req.ListDir)
	if listTarget == "" {
		listTarget = strings.TrimSpace(req.DiscoverDir)
	}
	if listTarget != "" && req.Command == "" {
		if !validRelative(listTarget) {
			return nil, fmt.Errorf("invalid directory")
		}
		dir, err := os.OpenInRoot(workdir, listTarget)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		return listMachineDirectory(dir, listTarget)
	}
	if req.Command == "" {
		return nil, fmt.Errorf("missing command")
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = time.Duration(req.Timeout) * time.Second
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd, closeScript, err := shellCommand(ctx, workdir, req.Command)
	if err != nil {
		return nil, err
	}
	defer closeScript()
	stdout := &limitedBuffer{limit: maxRunnerExecOutputBytes}
	stderr := &limitedBuffer{limit: maxRunnerExecOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	log := commandLog{folder: req.Folder}
	if saveLog {
		cmd.Stdout = io.MultiWriter(stdout, &log)
		cmd.Stderr = io.MultiWriter(stderr, &log)
	}
	err = runShellCommand(cmd)
	notice := log.finish()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w%s", ctx.Err(), notice)
	}
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			return nil, err
		}
	}
	result := map[string]any{
		"exit_code": exitCode,
		"stdout":    stdout.String(),
		"stderr":    stderr.String(),
	}
	if notice != "" {
		result["log_notice"] = notice
	}
	return result, nil

}

func safeJoinUnder(baseDir, relPath string) (string, error) {
	baseAbs, err := filepath.Abs(strings.TrimSpace(baseDir))
	if err != nil || baseAbs == "" {
		return "", fmt.Errorf("invalid base folder")
	}
	baseReal, err := filepath.EvalSymlinks(baseAbs)
	if err != nil {
		return "", fmt.Errorf("invalid base folder: %w", err)
	}
	if strings.TrimSpace(relPath) == "" || strings.TrimSpace(relPath) == "." {
		return baseReal, nil
	}
	joined := filepath.Join(baseReal, relPath)
	targetAbs, err := filepath.Abs(joined)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(baseReal, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes base folder")
	}
	// Resolve symlinks on the target or its deepest existing ancestor so symlinks
	// inside the approved root cannot escape the boundary on read or write.
	probe := targetAbs
	var suffix []string
	for {
		resolved, evalErr := filepath.EvalSymlinks(probe)
		if evalErr == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			resolvedRel, relErr := filepath.Rel(baseReal, resolved)
			if relErr != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
				return "", fmt.Errorf("path escapes base folder")
			}
			return resolved, nil
		}
		if !os.IsNotExist(evalErr) {
			return "", evalErr
		}
		// Distinguish genuinely missing path components from dangling symlinks:
		// EvalSymlinks returns ENOENT for a dangling symlink, which would
		// otherwise allow project_write to create a file outside the approved root.
		if fi, lerr := os.Lstat(probe); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("path contains a dangling symlink")
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return "", fmt.Errorf("path escapes base folder")
		}
		suffix = append(suffix, filepath.Base(probe))
		probe = parent
	}
}

var worktreeProvisionMu sync.Mutex

// ensureChatWorktree provisions (or reuses) a per-chat isolated git worktree
// (or isolated workspace directory for non-git roots) under <root>/.guild-worktrees/<chatID>.
func ensureChatWorktree(ctx context.Context, rootDir, chatID string) (string, error) {
	rootDir = filepath.Clean(strings.TrimSpace(rootDir))
	if !validMachineRoot(rootDir) {
		return "", fmt.Errorf("missing root directory for worktree isolation")
	}
	if !filepath.IsLocal(chatID) || strings.Trim(chatID, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return "", fmt.Errorf("invalid chat ID for worktree")
	}
	worktreeProvisionMu.Lock()
	defer worktreeProvisionMu.Unlock()
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	const parent = ".guild-worktrees"
	if err := root.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := root.Lstat(parent)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("unsafe worktree parent")
	}
	trees, err := root.OpenRoot(parent)
	if err != nil {
		return "", err
	}
	defer trees.Close()
	wtDir := filepath.Join(rootDir, parent, chatID)
	if info, err := trees.Lstat(chatID); err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("unsafe worktree directory")
		}
		return wtDir, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, gitErr := root.Stat(".git"); gitErr == nil {
		cmd := exec.CommandContext(ctx, "git", "-C", rootDir, "worktree", "add", "--detach", wtDir, "HEAD")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git worktree add failed: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return wtDir, nil
	}
	if err := trees.Mkdir(chatID, 0700); err != nil {
		return "", fmt.Errorf("create isolated workspace dir: %w", err)
	}
	return wtDir, nil
}
