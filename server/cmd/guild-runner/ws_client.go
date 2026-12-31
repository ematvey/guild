package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/acp"
)

const (
	fsListMaxEntries         = 1000
	maxRunnerExecOutputBytes = 512 * 1024
	maxRunnerFileReadBytes   = 2 * 1024 * 1024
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

func buildWSURL(serverURL, ticket, machineID, machineLabel string) (string, error) {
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
	q.Set("machine_os", "linux")
	q.Set("app_version", "guild-runner-0.1")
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

// runMachineWSLoop maintains an outbound WebSocket connection to guild-server
// (/api/v1/ws) so the Team Machine shows Online and serves live machine RPCs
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
		slog.Warn("machine websocket disconnected, reconnecting", "machine_id", cfg.MachineID, "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func runMachineWSSession(ctx context.Context, client *http.Client, cfg runnerConfig, sup *HarnessSupervisor, hub *wsConnHub) error {
	ticket, err := mintWSTicket(ctx, client, cfg.ServerURL, cfg.Token)
	if err != nil {
		return err
	}
	wsURL, err := buildWSURL(cfg.ServerURL, ticket, cfg.MachineID, cfg.MachineLabel)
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
	hub.setConn(conn)
	slog.Info("machine websocket connected", "machine_id", cfg.MachineID)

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
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var frame wsMachineFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			slog.Warn("machine ws unmarshal failed", "err", err, "raw", string(data[:min(200, len(data))]))
			continue
		}
		if frame.Type != "pong" {
			slog.Info("machine ws recv", "type", frame.Type, "op", frame.Op, "req_id", frame.RequestID)
		}
		switch frame.Type {
		case "displaced":
			return fmt.Errorf("displaced by newer connection")
		case "auth_required":
			return fmt.Errorf("auth required")
		case "machine_request":
			isolated := frame.Op == "harness_acp_start_worktree" || (frame.Op == "" && frame.Command == "harness_acp_start_worktree")
			op := frame.Op
			if isolated {
				op = "harness_acp_start"
			}
			if op == "" {
				op = frame.Command
			}
			if op == "harness_acp_start" {
				var req RunRequest
				if err := json.Unmarshal(frame.Payload, &req); err != nil || strings.TrimSpace(req.ChatID) == "" || strings.TrimSpace(req.Harness) == "" {
					ok := false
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
				runCtx, cancelRun := context.WithCancel(ctx)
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
				payload, rpcErr := handleMachineRPC(ctx, rpcOp, f.Payload, sup)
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
			callCtx, callCancel := context.WithCancel(ctx)
			if frame.CallID != "" {
				hub.registerToolCall(frame.CallID, callCancel)
			}
			go func(f wsMachineFrame, c context.Context, cancel context.CancelFunc) {
				defer func() {
					if f.CallID != "" {
						hub.unregisterToolCall(f.CallID)
					}
					cancel()
				}()
				content, isErr := handleToolDispatch(c, f, sup)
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
				_ = writeJSON(resp)
			}(frame, callCtx, callCancel)
		}
	}
}

func handleToolDispatch(ctx context.Context, f wsMachineFrame, sup *HarnessSupervisor) (string, bool) {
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
	// Inject workdir into payload if absent, provisioning an isolated per-chat
	// worktree when the approved root is configured with isolation_mode=worktree.
	var argMap map[string]any
	if err := json.Unmarshal(payload, &argMap); err == nil && argMap != nil {
		effectiveDir := f.Workdir
		if iso, _ := argMap["isolation_mode"].(string); strings.EqualFold(strings.TrimSpace(iso), "worktree") {
			rootDir := effectiveDir
			if rf, _ := argMap["root_folder"].(string); strings.TrimSpace(rf) != "" {
				rootDir = strings.TrimSpace(rf)
			}
			if rootDir != "" {
				wtDir, wtErr := ensureChatWorktree(ctx, rootDir, f.ChatID)
				if wtErr != nil {
					return wtErr.Error(), true
				}
				argMap["folder"] = wtDir
				effectiveCwd := wtDir
				if relCwd, _ := argMap["rel_cwd"].(string); strings.TrimSpace(relCwd) != "" && strings.TrimSpace(relCwd) != "." {
					joined, jErr := safeJoinUnder(wtDir, strings.TrimSpace(relCwd))
					if jErr != nil {
						return jErr.Error(), true
					}
					effectiveCwd = joined
				}
				argMap["cwd"] = effectiveCwd
			}
		} else if effectiveDir != "" {
			if _, ok := argMap["folder"]; !ok {
				argMap["folder"] = effectiveDir
			}
			if _, ok := argMap["cwd"]; !ok {
				argMap["cwd"] = effectiveDir
			}
		}
		if patched, err := json.Marshal(argMap); err == nil {
			payload = patched
		}
	}
	res, err := handleMachineRPC(ctx, toolName, payload, sup)
	if err != nil {
		return err.Error(), true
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
			return out, exitCode != 0
		}
	}
	raw, _ := json.Marshal(res)
	return string(raw), false
}

func handleMachineRPC(ctx context.Context, op string, rawPayload json.RawMessage, sup *HarnessSupervisor) (any, error) {
	switch op {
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
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("path must be absolute")
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		type fsEntry struct {
			Name  string `json:"name"`
			IsDir bool   `json:"is_dir"`
		}
		var dirs, files []fsEntry
		truncated := false
		for _, e := range entries {
			if len(dirs)+len(files) >= fsListMaxEntries {
				truncated = true
				break
			}
			item := fsEntry{Name: e.Name(), IsDir: e.IsDir()}
			if item.IsDir {
				dirs = append(dirs, item)
			} else {
				files = append(files, item)
			}
		}
		sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
		sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
		all := append(dirs, files...)
		if all == nil {
			all = []fsEntry{}
		}
		res := map[string]any{"entries": all}
		if truncated {
			res["truncated"] = true
		}
		return res, nil

	case "harness_run":
		var req RunRequest
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, fmt.Errorf("invalid harness_run payload: %w", err)
		}
		return sup.Run(ctx, req)

	case "project_read":
		var req struct {
			Folder   string `json:"folder"`
			Path     string `json:"path"`
			Encoding string `json:"encoding"`
		}
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, err
		}
		full, err := safeJoinUnder(req.Folder, req.Path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(full)
		if err != nil {
			return nil, err
		}
		if info.Size() > maxRunnerFileReadBytes {
			return nil, fmt.Errorf("file %q exceeds maximum readable size (%d bytes > %d bytes); read a smaller range or use machine_exec", req.Path, info.Size(), maxRunnerFileReadBytes)
		}
		f, err := os.Open(full)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxRunnerFileReadBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxRunnerFileReadBytes {
			return nil, fmt.Errorf("file %q exceeds maximum readable size (%d bytes); read a smaller range or use machine_exec", req.Path, maxRunnerFileReadBytes)
		}
		if strings.EqualFold(req.Encoding, "base64") || !utf8.Valid(data) {
			return map[string]any{"data_b64": base64.StdEncoding.EncodeToString(data), "size": len(data)}, nil
		}
		return map[string]any{"content": string(data), "size": len(data)}, nil

	case "project_write":
		var req struct {
			Folder   string `json:"folder"`
			Path     string `json:"path"`
			Content  string `json:"content"`
			DataB64  string `json:"data_b64"`
			Encoding string `json:"encoding"`
		}
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, err
		}
		full, err := safeJoinUnder(req.Folder, req.Path)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, err
		}
		var data []byte
		if strings.EqualFold(req.Encoding, "base64") || req.DataB64 != "" {
			var err error
			data, err = base64.StdEncoding.DecodeString(req.DataB64)
			if err != nil {
				return nil, err
			}
		} else {
			data = []byte(req.Content)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "bytes": len(data)}, nil

	case "execute", "project_exec":
		var req struct {
			Folder      string `json:"folder"`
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
		workdir := strings.TrimSpace(req.Cwd)
		if workdir == "" {
			workdir = strings.TrimSpace(req.Folder)
		}
		listTarget := strings.TrimSpace(req.ListDir)
		if listTarget == "" {
			listTarget = strings.TrimSpace(req.DiscoverDir)
		}
		if listTarget != "" {
			targetDir, err := safeJoinUnder(workdir, listTarget)
			if err != nil {
				return nil, err
			}
			entries, err := os.ReadDir(targetDir)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", targetDir, err)
			}
			type dirEntry struct {
				Name  string `json:"name"`
				IsDir bool   `json:"is_dir"`
			}
			var dirs, files []dirEntry
			truncated := false
			for _, e := range entries {
				if len(dirs)+len(files) >= fsListMaxEntries {
					truncated = true
					break
				}
				item := dirEntry{Name: e.Name(), IsDir: e.IsDir()}
				if item.IsDir {
					dirs = append(dirs, item)
				} else {
					files = append(files, item)
				}
			}
			sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
			sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
			all := append(dirs, files...)
			if all == nil {
				all = []dirEntry{}
			}
			res := map[string]any{"entries": all}
			if truncated {
				res["truncated"] = true
			}
			return res, nil
		}
		timeout := 60 * time.Second
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		} else if req.Timeout > 0 {
			timeout = time.Duration(req.Timeout) * time.Second
		}
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(runCtx, "bash", "-lc", req.Command)
		if workdir != "" {
			cmd.Dir = workdir
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process != nil {
				return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			return nil
		}
		stdout := &limitedBuffer{limit: maxRunnerExecOutputBytes}
		stderr := &limitedBuffer{limit: maxRunnerExecOutputBytes}
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		err := cmd.Run()
		exitCode := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				exitCode = ee.ExitCode()
			} else {
				exitCode = 1
			}
		}
		return map[string]any{
			"exit_code": exitCode,
			"stdout":    stdout.String(),
			"stderr":    stderr.String(),
		}, nil

	default:
		return nil, fmt.Errorf("unsupported machine op %q", op)
	}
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
	if rootDir == "" {
		return "", fmt.Errorf("missing root directory for worktree isolation")
	}
	safeID := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.TrimSpace(chatID))
	if safeID == "" {
		safeID = "default"
	}
	wtBase := filepath.Join(rootDir, ".guild-worktrees")
	wtDir := filepath.Join(wtBase, safeID)

	worktreeProvisionMu.Lock()
	defer worktreeProvisionMu.Unlock()

	if info, err := os.Stat(wtDir); err == nil && info.IsDir() {
		return wtDir, nil
	}
	if err := os.MkdirAll(wtBase, 0o755); err != nil {
		return "", fmt.Errorf("create worktree parent: %w", err)
	}
	if _, gitErr := os.Stat(filepath.Join(rootDir, ".git")); gitErr == nil {
		cmd := exec.CommandContext(ctx, "git", "-C", rootDir, "worktree", "add", "--detach", wtDir, "HEAD")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git worktree add failed: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return wtDir, nil
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		return "", fmt.Errorf("create isolated workspace dir: %w", err)
	}
	return wtDir, nil
}
