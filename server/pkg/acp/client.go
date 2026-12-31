package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// EventHandler receives normalized streaming events during an ACP prompt.
type EventHandler func(Event)

// PermissionHandler evaluates an ACP session/request_permission request and
// returns a decision tied to that exact call. Returning an error or nil handler
// results in a rejection (never auto-approved).
type PermissionHandler func(context.Context, PermissionRequest) (PermissionDecision, error)

// Client manages one running ACP agent subprocess communicating over JSON-RPC 2.0 stdio.
type Client struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr bytes.Buffer

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[string]chan rpcMessage

	handlerMu    sync.RWMutex
	onEvent      EventHandler
	onPermission PermissionHandler
	activeCtx    context.Context

	capsMu sync.RWMutex
	caps   AgentCapabilities

	done    chan struct{}
	waitErr error
	closed  atomic.Bool
}

// Start spawns an ACP subprocess using spec in cwd and begins reading JSON-RPC frames.
func Start(ctx context.Context, spec CommandSpec, cwd string) (*Client, error) {
	if spec.Binary == "" {
		return nil, errors.New("acp: command binary is required")
	}
	cmd := exec.Command(spec.Binary, spec.Args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = sanitizedSubprocessEnv(spec.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}
	c := &Client{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		pending: make(map[string]chan rpcMessage),
		done:    make(chan struct{}),
	}
	cmd.Stderr = &c.stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("acp start %s: %w", spec.Binary, err)
	}

	go c.readLoop()
	return c, nil
}

// sanitizedSubprocessEnv strips runner/server credentials from os.Environ before
// appending explicit spec.Env overrides so external agent harnesses never inherit
// host secrets such as GUILD_RUNNER_TOKEN.
func sanitizedSubprocessEnv(extra []string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		switch k {
		case "GUILD_RUNNER_TOKEN", "GUILD_INTERNAL_KEY", "GUILD_GATEWAY_INTERNAL_KEY":
			continue
		}
		out = append(out, entry)
	}
	return append(out, extra...)
}

// Capabilities returns the AgentCapabilities negotiated during Initialize.
func (c *Client) Capabilities() AgentCapabilities {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	return c.caps
}

// Alive reports whether the underlying ACP subprocess is still running.
func (c *Client) Alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return !c.closed.Load()
	}
}

// PID returns the OS process ID of the ACP subprocess, or 0 if not running.
func (c *Client) PID() int {
	if c == nil || c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// Stderr returns captured stderr output for diagnostics.
func (c *Client) Stderr() string {
	return strings.TrimSpace(c.stderr.String())
}

// Close terminates the ACP subprocess and its entire process group.
func (c *Client) Close() error {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		// Kill process group cleanly so child shells/tools don't leak.
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-c.done:
		case <-time.After(1500 * time.Millisecond):
			_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
			<-c.done
		}
	}
	return c.waitErr
}

// Initialize performs the ACP initialize handshake.
func (c *Client) Initialize(ctx context.Context) (InitializeResult, error) {
	var res InitializeResult
	params := InitializeParams{
		ProtocolVersion: 1,
		ClientInfo: ClientInfo{
			Name:    "guild-runner",
			Version: "0.2.0",
		},
		ClientCapabilities: ClientCapabilities{},
	}
	if err := c.call(ctx, "initialize", params, &res); err != nil {
		return InitializeResult{}, err
	}
	c.capsMu.Lock()
	c.caps = res.AgentCapabilities
	c.capsMu.Unlock()
	return res, nil
}

// NewSession creates a fresh ACP session and returns its real sessionId and options.
func (c *Client) NewSession(ctx context.Context, cwd string, mcpServers []MCPServerConfig) (string, SessionOptions, error) {
	if mcpServers == nil {
		mcpServers = []MCPServerConfig{}
	}
	var res SessionNewResult
	if err := c.call(ctx, "session/new", SessionNewParams{
		CWD:        cwd,
		MCPServers: mcpServers,
	}, &res); err != nil {
		return "", SessionOptions{}, err
	}
	if strings.TrimSpace(res.SessionID) == "" {
		return "", SessionOptions{}, errors.New("acp session/new returned empty sessionId")
	}
	return res.SessionID, SessionOptionsFromResult(res), nil
}

// LoadSession resumes an existing ACP session by its real sessionId.
func (c *Client) LoadSession(ctx context.Context, sessionID, cwd string, mcpServers []MCPServerConfig) (SessionOptions, error) {
	if mcpServers == nil {
		mcpServers = []MCPServerConfig{}
	}
	var res SessionNewResult
	if err := c.call(ctx, "session/load", SessionLoadParams{
		SessionID:  sessionID,
		CWD:        cwd,
		MCPServers: mcpServers,
	}, &res); err != nil {
		return SessionOptions{}, err
	}
	return SessionOptionsFromResult(res), nil
}

// SetConfigOption applies a session config option (e.g. model, mode, thought_level).
func (c *Client) SetConfigOption(ctx context.Context, sessionID, configID, value string) ([]ConfigOption, error) {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(configID) == "" || strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var res SetConfigOptionResult
	if err := c.call(ctx, "session/set_config_option", SetConfigOptionParams{
		SessionID: sessionID,
		ConfigID:  configID,
		Value:     value,
	}, &res); err != nil {
		return nil, err
	}
	return res.ConfigOptions, nil
}

// GetSessionOptions queries advertised session options via session/options.
func (c *Client) GetSessionOptions(ctx context.Context, sessionID string) (SessionOptions, error) {
	var res SessionNewResult
	if err := c.call(ctx, "session/options", map[string]string{"sessionId": sessionID}, &res); err != nil {
		return SessionOptions{}, err
	}
	return SessionOptionsFromResult(res), nil
}

// Cancel sends a session/cancel notification to abort an in-flight prompt.
func (c *Client) Cancel(sessionID string) error {
	return c.notify("session/cancel", map[string]string{"sessionId": sessionID})
}

// Prompt sends a user prompt to sessionID, streaming session/update notifications
// to onEvent and routing session/request_permission requests to onPermission.
func (c *Client) Prompt(ctx context.Context, sessionID, text string, onEvent EventHandler, onPermission PermissionHandler) (PromptResult, error) {
	return c.PromptBlocks(ctx, sessionID, []ContentBlock{{Type: "text", Text: text}}, onEvent, onPermission)
}

func (c *Client) PromptBlocks(ctx context.Context, sessionID string, blocks []ContentBlock, onEvent EventHandler, onPermission PermissionHandler) (PromptResult, error) {
	c.handlerMu.Lock()
	c.onEvent = onEvent
	c.onPermission = onPermission
	c.activeCtx = ctx
	c.handlerMu.Unlock()
	defer func() {
		c.handlerMu.Lock()
		c.onEvent = nil
		c.onPermission = nil
		c.activeCtx = nil
		c.handlerMu.Unlock()
	}()

	var res PromptResult
	err := c.call(ctx, "session/prompt", PromptParams{
		SessionID: sessionID,
		Prompt:    blocks,
	}, &res)
	if err != nil {
		if ctx.Err() != nil {
			_ = c.Cancel(sessionID)
		}
		return res, err
	}
	return res, nil
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	idNum := c.nextID.Add(1)
	idKey := strconv.FormatInt(idNum, 10)
	rawID := json.RawMessage(idKey)

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}

	ch := make(chan rpcMessage, 1)
	c.pendingMu.Lock()
	c.pending[idKey] = ch
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
	}()

	if err := c.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		ID:      &rawID,
		Method:  method,
		Params:  rawParams,
	}); err != nil {
		return err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			if c.Stderr() != "" {
				return fmt.Errorf("acp process closed during %s: %s", method, c.Stderr())
			}
			return fmt.Errorf("acp process closed during %s", method)
		}
		if resp.Error != nil {
			return fmt.Errorf("acp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		if out != nil && len(resp.Result) > 0 && string(resp.Result) != "null" {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("acp %s decode result: %w", method, err)
			}
		}
		return nil
	case <-c.done:
		if c.Stderr() != "" {
			return fmt.Errorf("acp process exited during %s: %s", method, c.Stderr())
		}
		return fmt.Errorf("acp process exited during %s", method)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) notify(method string, params any) error {
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	return c.writeMessage(rpcMessage{
		JSONRPC: "2.0",
		Method:  method,
		Params:  rawParams,
	})
}

func (c *Client) writeMessage(msg rpcMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(b)
	return err
}

func (c *Client) readLoop() {
	defer func() {
		c.waitErr = c.cmd.Wait()
		c.pendingMu.Lock()
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
		close(c.done)
	}()

	reader := bufio.NewReaderSize(c.stdout, 256*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var msg rpcMessage
				if uErr := json.Unmarshal(trimmed, &msg); uErr == nil {
					c.dispatchInbound(msg)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) dispatchInbound(msg rpcMessage) {
	// Response to one of our outbound JSON-RPC calls.
	if msg.Method == "" && msg.ID != nil {
		idKey := strings.Trim(strings.TrimSpace(string(*msg.ID)), `"`)
		c.pendingMu.Lock()
		ch, ok := c.pending[idKey]
		if ok {
			delete(c.pending, idKey)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- msg
		}
		return
	}

	// Notification from ACP agent.
	if msg.Method == "session/update" && msg.ID == nil {
		c.handleSessionUpdate(msg.Params)
		return
	}

	// Server->client request from ACP agent.
	if msg.Method != "" && msg.ID != nil {
		go c.handleAgentRequest(msg)
	}
}

// IsNativeSubagentTool reports whether an ACP tool title or name refers to a
// harness-native subagent or workflow delegation tool that must be blocked so
// all delegation goes through Guild's task_swarm_spawn_worker.
func IsNativeSubagentTool(titleOrName string) bool {
	s := strings.TrimSpace(titleOrName)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	// Never block Guild's own MCP tools.
	if strings.HasPrefix(lower, "guild-tools:") ||
		strings.HasPrefix(lower, "channel_task_") ||
		strings.HasPrefix(lower, "task_swarm_") {
		return false
	}

	candidates := []string{lower}
	if idx := strings.IndexAny(lower, " \t\n("); idx > 0 {
		candidates = append(candidates, strings.TrimSpace(lower[:idx]))
	}
	for _, c := range append([]string(nil), candidates...) {
		if colon := strings.LastIndex(c, ":"); colon >= 0 && colon+1 < len(c) {
			candidates = append(candidates, strings.TrimSpace(c[colon+1:]))
		}
		if colon := strings.Index(c, ":"); colon > 0 {
			candidates = append(candidates, strings.TrimSpace(c[:colon]))
		}
	}

	for _, c := range candidates {
		switch c {
		case "invoke_subagent",
			"define_subagent",
			"spawn_agent",
			"run_workflow",
			"swarm",
			"agent",
			"task":
			return true
		}
	}
	return false
}

func (c *Client) handleAgentRequest(msg rpcMessage) {
	switch msg.Method {
	case "session/request_permission":
		var req PermissionRequest
		if err := json.Unmarshal(msg.Params, &req); err != nil {
			_ = c.writeMessage(rpcMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid permission request"},
			})
			return
		}
		// Automatically deny harness-native subagent tools regardless of handler.
		if IsNativeSubagentTool(req.ToolCall.Title) || IsNativeSubagentTool(req.ToolCall.Kind) {
			outcome := buildPermissionOutcome(req.Options, PermissionDecision{
				Approved: false,
				Reason:   "native harness subagent tools are disabled; use Guild's task_swarm_spawn_worker",
			})
			rawResult, _ := json.Marshal(map[string]any{"outcome": outcome})
			_ = c.writeMessage(rpcMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result:  rawResult,
			})
			return
		}
		c.handlerMu.RLock()
		handler := c.onPermission
		ctx := c.activeCtx
		c.handlerMu.RUnlock()
		if ctx == nil {
			ctx = context.Background()
		}

		// Never auto-approve: if no handler is attached or it errors, reject.
		var decision PermissionDecision
		if handler != nil {
			d, err := handler(ctx, req)
			if err == nil {
				decision = d
			}
		}
		outcome := buildPermissionOutcome(req.Options, decision)
		rawResult, _ := json.Marshal(map[string]any{"outcome": outcome})
		_ = c.writeMessage(rpcMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  rawResult,
		})

	default:
		// Per constraint: do not advertise or execute client fs/terminal tools.
		_ = c.writeMessage(rpcMessage{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("client method %q not supported", msg.Method)},
		})
	}
}

func buildPermissionOutcome(options []PermissionOption, decision PermissionDecision) map[string]any {
	if decision.Approved {
		optionID := strings.TrimSpace(decision.OptionID)
		if optionID == "" {
			for _, opt := range options {
				if opt.Kind == "allow_once" {
					optionID = opt.OptionID
					break
				}
			}
		}
		if optionID == "" {
			for _, opt := range options {
				if opt.Kind == "allow_always" || strings.Contains(strings.ToLower(opt.Kind), "allow") {
					optionID = opt.OptionID
					break
				}
			}
		}
		if optionID != "" {
			return map[string]any{"outcome": "selected", "optionId": optionID}
		}
		return map[string]any{"outcome": "cancelled"}
	}

	// Denied: pick explicit reject_once option when offered, else cancelled.
	optionID := strings.TrimSpace(decision.OptionID)
	if optionID == "" {
		for _, opt := range options {
			if opt.Kind == "reject_once" {
				optionID = opt.OptionID
				break
			}
		}
	}
	if optionID == "" {
		for _, opt := range options {
			if opt.Kind == "reject_always" || strings.Contains(strings.ToLower(opt.Kind), "reject") || strings.Contains(strings.ToLower(opt.Kind), "deny") {
				optionID = opt.OptionID
				break
			}
		}
	}
	if optionID != "" {
		return map[string]any{"outcome": "selected", "optionId": optionID}
	}
	return map[string]any{"outcome": "cancelled"}
}

func (c *Client) handleSessionUpdate(raw json.RawMessage) {
	c.handlerMu.RLock()
	handler := c.onEvent
	c.handlerMu.RUnlock()
	if handler == nil {
		return
	}

	var env struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Update) == 0 {
		return
	}
	var base struct {
		SessionUpdate string `json:"sessionUpdate"`
		Type          string `json:"type"`
	}
	if err := json.Unmarshal(env.Update, &base); err != nil {
		return
	}
	kind := base.SessionUpdate
	if kind == "" {
		kind = base.Type
	}

	switch kind {
	case "agent_message_chunk":
		text := extractUpdateText(env.Update)
		if text != "" {
			handler(Event{Kind: EventDelta, SessionID: env.SessionID, Text: text})
		}

	case "agent_thought_chunk":
		text := extractUpdateText(env.Update)
		if text != "" {
			handler(Event{Kind: EventThinkingDelta, SessionID: env.SessionID, Thinking: text})
		}

	case "tool_call":
		var tc struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Kind       string          `json:"kind"`
			Status     string          `json:"status"`
			RawInput   json.RawMessage `json:"rawInput"`
		}
		if err := json.Unmarshal(env.Update, &tc); err == nil && tc.ToolCallID != "" {
			args := "{}"
			if len(tc.RawInput) > 0 && string(tc.RawInput) != "null" {
				args = string(tc.RawInput)
			}
			name := tc.Title
			if name == "" {
				name = tc.Kind
			}
			handler(Event{
				Kind:       EventToolCall,
				SessionID:  env.SessionID,
				ToolCallID: tc.ToolCallID,
				ToolName:   name,
				ToolKind:   tc.Kind,
				ToolArgs:   args,
				Status:     tc.Status,
			})
		}

	case "tool_call_update":
		var tu struct {
			ToolCallID string          `json:"toolCallId"`
			Title      string          `json:"title"`
			Status     string          `json:"status"`
			RawOutput  json.RawMessage `json:"rawOutput"`
			Content    json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(env.Update, &tu); err == nil && tu.ToolCallID != "" {
			content := extractToolOutput(tu.Content, tu.RawOutput)
			isErr := strings.EqualFold(tu.Status, "failed") || strings.EqualFold(tu.Status, "error")
			handler(Event{
				Kind:       EventToolCallUpdate,
				SessionID:  env.SessionID,
				ToolCallID: tu.ToolCallID,
				ToolName:   tu.Title,
				Status:     tu.Status,
				Content:    content,
				IsError:    isErr,
			})
		}

	case "usage_update", "token_usage":
		var u struct {
			InputTokens      int64   `json:"inputTokens"`
			OutputTokens     int64   `json:"outputTokens"`
			CachedReadTokens int64   `json:"cachedReadTokens"`
			CostUSD          float64 `json:"costUsd"`
			Usage            *struct {
				InputTokens      int64   `json:"inputTokens"`
				OutputTokens     int64   `json:"outputTokens"`
				CachedReadTokens int64   `json:"cachedReadTokens"`
				CostUSD          float64 `json:"costUsd"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(env.Update, &u); err == nil {
			usage := Usage{
				InputTokens:      u.InputTokens,
				OutputTokens:     u.OutputTokens,
				CachedReadTokens: u.CachedReadTokens,
				CostUSD:          u.CostUSD,
			}
			if u.Usage != nil {
				if usage.InputTokens == 0 {
					usage.InputTokens = u.Usage.InputTokens
				}
				if usage.OutputTokens == 0 {
					usage.OutputTokens = u.Usage.OutputTokens
				}
				if usage.CachedReadTokens == 0 {
					usage.CachedReadTokens = u.Usage.CachedReadTokens
				}
				if usage.CostUSD == 0 {
					usage.CostUSD = u.Usage.CostUSD
				}
			}
			handler(Event{Kind: EventUsage, SessionID: env.SessionID, Usage: &usage})
		}

	case "config_option_update", "current_mode_update":
		var cu struct {
			ConfigOptions []ConfigOption `json:"configOptions"`
			CurrentModeID string         `json:"currentModeId"`
		}
		if err := json.Unmarshal(env.Update, &cu); err == nil {
			opts := SessionOptionsFromResult(SessionNewResult{ConfigOptions: cu.ConfigOptions})
			if cu.CurrentModeID != "" {
				opts.Mode = cu.CurrentModeID
			}
			handler(Event{Kind: EventOptionsUpdate, SessionID: env.SessionID, Options: &opts})
		}
	}
}

func extractUpdateText(raw json.RawMessage) string {
	var single struct {
		Text    string `json:"text"`
		Content *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &single); err == nil {
		if single.Content != nil && single.Content.Text != "" {
			return single.Content.Text
		}
		if single.Text != "" {
			return single.Text
		}
	}
	var multi struct {
		Content []ContentBlock `json:"content"`
	}
	if err := json.Unmarshal(raw, &multi); err == nil && len(multi.Content) > 0 {
		var b strings.Builder
		for _, blk := range multi.Content {
			if blk.Text != "" {
				b.WriteString(blk.Text)
			}
		}
		return b.String()
	}
	return ""
}

func extractToolOutput(contentRaw, rawOutput json.RawMessage) string {
	if len(contentRaw) > 0 && string(contentRaw) != "null" {
		var blocks []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Content *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(contentRaw, &blocks); err == nil && len(blocks) > 0 {
			var parts []string
			for _, blk := range blocks {
				if blk.Content != nil && blk.Content.Text != "" {
					parts = append(parts, blk.Content.Text)
				} else if blk.Text != "" {
					parts = append(parts, blk.Text)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n")
			}
		}
		var str string
		if err := json.Unmarshal(contentRaw, &str); err == nil && str != "" {
			return str
		}
	}
	if len(rawOutput) > 0 && string(rawOutput) != "null" {
		var str string
		if err := json.Unmarshal(rawOutput, &str); err == nil {
			return str
		}
		return string(rawOutput)
	}
	return ""
}
