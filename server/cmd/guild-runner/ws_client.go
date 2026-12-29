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
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type wsMachineFrame struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Command   string          `json:"command,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	OK        *bool           `json:"ok,omitempty"`
	Error     string          `json:"error,omitempty"`
}

func mintWSTicket(ctx context.Context, client *http.Client, serverURL, token string) (string, error) {
	endpoint := strings.TrimRight(serverURL, "/") + "/api/v1/ws/ticket?surface=work"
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
// (project_read, project_write, project_exec, execute, harness_run).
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
			continue
		}
		switch frame.Type {
		case "displaced":
			return fmt.Errorf("displaced by newer connection")
		case "auth_required":
			return fmt.Errorf("auth required")
		case "machine_request":
			go func(f wsMachineFrame) {
				payload, rpcErr := handleMachineRPC(ctx, f.Command, f.Payload, sup)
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
				_ = writeJSON(resp)
			}(frame)
		}
	}
}

func handleMachineRPC(ctx context.Context, command string, rawPayload json.RawMessage, sup *HarnessSupervisor) (any, error) {
	switch command {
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
		full := req.Folder
		if req.Path != "" {
			full = filepath.Join(req.Folder, req.Path)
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
		full := filepath.Join(req.Folder, req.Path)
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
			Folder  string `json:"folder"`
			Cwd     string `json:"cwd"`
			Command string `json:"command"`
			Timeout int    `json:"timeout_seconds"`
		}
		if err := json.Unmarshal(rawPayload, &req); err != nil {
			return nil, err
		}
		workdir := strings.TrimSpace(req.Cwd)
		if workdir == "" {
			workdir = strings.TrimSpace(req.Folder)
		}
		timeout := 60 * time.Second
		if req.Timeout > 0 && req.Timeout <= 600 {
			timeout = time.Duration(req.Timeout) * time.Second
		}
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(runCtx, "bash", "-lc", req.Command)
		if workdir != "" {
			cmd.Dir = workdir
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
		return nil, fmt.Errorf("unsupported machine command %q", command)
	}
}
