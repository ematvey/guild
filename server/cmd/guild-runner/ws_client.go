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

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/acp"
)

const fsListMaxEntries = 1000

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

// runMachineWSLoop maintains an outbound WebSocket connection to guild-server
// (/api/v1/ws) so the Team Machine shows Online and serves live machine RPCs
// (fs_home, fs_list, project_read, project_write, project_exec, execute, harness_run).
func runMachineWSLoop(ctx context.Context, client *http.Client, cfg runnerConfig, sup *HarnessSupervisor) {
	if cfg.ServerURL == "" || cfg.MachineID == "" {
		return
	}
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := runMachineWSSession(ctx, client, cfg, sup)
		if ctx.Err() != nil {
			return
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

func runMachineWSSession(ctx context.Context, client *http.Client, cfg runnerConfig, sup *HarnessSupervisor) error {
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
	defer conn.Close()
	slog.Info("machine websocket connected", "machine_id", cfg.MachineID)

	var writeMu sync.Mutex
	writeJSON := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return conn.WriteJSON(v)
	}

	type activeACPStream struct {
		mu          sync.Mutex
		chatID      string
		cancel      context.CancelFunc
		permWaiters map[string]chan acp.PermissionDecision
	}
	var streamsMu sync.Mutex
	activeStreams := make(map[string]*activeACPStream)
	defer func() {
		streamsMu.Lock()
		for id, st := range activeStreams {
			if st.cancel != nil {
				st.cancel()
			}
			delete(activeStreams, id)
		}
		streamsMu.Unlock()
	}()

	emitHarnessEvent := func(requestID string, payload any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		if wErr := writeJSON(wsMachineFrame{
			Type:      "harness_event",
			RequestID: requestID,
			Payload:   raw,
		}); wErr != nil {
			slog.Warn("machine ws send harness_event failed", "req_id", requestID, "err", wErr)
		}
	}

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingDone:
				return
			case <-ticker.C:
				if err := writeJSON(map[string]string{"type": "ping"}); err != nil {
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
			op := frame.Op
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
				streamsMu.Lock()
				activeStreams[streamID] = st
				streamsMu.Unlock()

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
						streamsMu.Lock()
						if cur, exists := activeStreams[requestID]; exists && cur == stream {
							delete(activeStreams, requestID)
						}
						streamsMu.Unlock()
					}()

					onEvent := func(ev acp.Event) {
						emitHarnessEvent(requestID, map[string]any{
							"type":  "acp_event",
							"event": ev,
						})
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
						})

						select {
						case dec := <-waitCh:
							return dec, nil
						case <-permCtx.Done():
							return acp.PermissionDecision{Approved: false, Reason: "cancelled"}, permCtx.Err()
						case <-runCtx.Done():
							return acp.PermissionDecision{Approved: false, Reason: "cancelled"}, runCtx.Err()
						}
					}

					res, runErr := sup.RunStream(runCtx, runReq, onEvent, onPerm)
					if runErr != nil {
						slog.Warn("harness acp stream failed", "stream_id", requestID, "chat_id", runReq.ChatID, "err", runErr)
						emitHarnessEvent(requestID, map[string]any{
							"type":   "error",
							"error":  runErr.Error(),
							"result": res,
						})
						return
					}
					slog.Info("harness acp stream completed", "stream_id", requestID, "chat_id", runReq.ChatID, "session_id", res.SessionID, "text_len", len(res.Text))
					emitHarnessEvent(requestID, map[string]any{
						"type":   "completed",
						"result": res,
					})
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
				streamsMu.Lock()
				st := activeStreams[f.RequestID]
				streamsMu.Unlock()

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
						})
					}
				}
			}(frame)
		case "tool_dispatch":
			go func(f wsMachineFrame) {
				content, isErr := handleToolDispatch(ctx, f, sup)
				resp := wsMachineFrame{
					Type:    "tool_result",
					ChatID:  f.ChatID,
					CallID:  f.CallID,
					Content: content,
					IsError: &isErr,
				}
				_ = writeJSON(resp)
			}(frame)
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
	// Inject workdir into payload if absent.
	var argMap map[string]any
	if err := json.Unmarshal(payload, &argMap); err == nil && argMap != nil {
		if f.Workdir != "" {
			if _, ok := argMap["folder"]; !ok {
				argMap["folder"] = f.Workdir
			}
			if _, ok := argMap["cwd"]; !ok {
				argMap["cwd"] = f.Workdir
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
		if s, ok := m["content"].(string); ok {
			return s, false
		}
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
		data, err := os.ReadFile(full)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(req.Encoding, "base64") {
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
			Folder    string `json:"folder"`
			Cwd       string `json:"cwd"`
			Command   string `json:"command"`
			Timeout   int    `json:"timeout_seconds"`
			TimeoutMs int    `json:"timeout_ms"`
		}
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, err
		}
		workdir := strings.TrimSpace(req.Cwd)
		if workdir == "" {
			workdir = strings.TrimSpace(req.Folder)
		}
		timeout := 60 * time.Second
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		} else if req.Timeout > 0 {
			timeout = time.Duration(req.Timeout) * time.Second
		}
		if timeout > 10*time.Minute {
			timeout = 10 * time.Minute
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
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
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
	if strings.TrimSpace(relPath) == "" {
		return baseAbs, nil
	}
	joined := filepath.Join(baseAbs, relPath)
	targetAbs, err := filepath.Abs(joined)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(baseAbs, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes base folder")
	}
	return targetAbs, nil
}
