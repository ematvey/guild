package kagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

const (
	// Guild A2A extension URIs (docs/harnesses.md).
	// TODO: replace the guild.dev namespace (not an owned domain) across A2A
	// extension URIs, Kubernetes annotations, and Go module paths.
	ExtTurnInstructions = "https://guild.dev/extensions/turn-instructions/v1"
	ExtManualCompaction = "https://guild.dev/extensions/manual-compaction/v1"
	ExtContextOccupancy = "https://guild.dev/extensions/context-occupancy/v1"
	ExtThinking         = "https://guild.dev/extensions/thinking/v1"

	// kagent A2A extension URIs.
	ExtHITL  = "https://kagent.dev/extensions/hitl/v1"
	ExtUsage = "https://kagent.dev/extensions/usage/v1"

	// Harness annotation advertising verified headless compaction syntax (G11).
	AnnotationCompactionCommand = "guild.dev/compaction-command"
	// Harness label/annotation advertising streamed thinking emission.
	LabelThinking = "guild.dev/thinking"
	// Status update metadata key carrying fine-grained runtime turn phase.
	MetadataTurnPhase = "guild.dev/phase"

	// Runtime turn execution phases pushed to Work clients.
	PhaseStarting        = "starting"
	PhaseRecallingMemory = "recalling_memory"
	PhaseWorking         = "working"
)

// A2APart is one part of an A2A Message or Artifact.
type A2APart struct {
	Text      string         `json:"text,omitempty"`
	Raw       string         `json:"raw,omitempty"`
	Filename  string         `json:"filename,omitempty"`
	MediaType string         `json:"mediaType,omitempty"`
	Data      any            `json:"data,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// A2AMessage is an A2A v1 Message payload.
type A2AMessage struct {
	MessageID  string         `json:"messageId"`
	Role       string         `json:"role"`
	Parts      []A2APart      `json:"parts"`
	ContextID  string         `json:"contextId,omitempty"`
	TaskID     string         `json:"taskId,omitempty"`
	Extensions []string       `json:"extensions,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// A2ATaskStatus is the status block of an A2A Task.
type A2ATaskStatus struct {
	State   string      `json:"state"`
	Message *A2AMessage `json:"message,omitempty"`
}

// A2AArtifact is an output Artifact emitted on an A2A Task.
type A2AArtifact struct {
	ArtifactID string         `json:"artifactId"`
	Parts      []A2APart      `json:"parts"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// A2ATask is a full A2A Task resource.
type A2ATask struct {
	ID        string         `json:"id"`
	ContextID string         `json:"contextId"`
	Status    A2ATaskStatus  `json:"status"`
	History   []A2AMessage   `json:"history,omitempty"`
	Artifacts []A2AArtifact  `json:"artifacts,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// A2AStatusUpdate is a streaming TaskStatusUpdateEvent.
type A2AStatusUpdate struct {
	TaskID    string         `json:"taskId"`
	ContextID string         `json:"contextId"`
	Status    A2ATaskStatus  `json:"status"`
	Final     bool           `json:"final,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// A2AArtifactUpdate is a streaming TaskArtifactUpdateEvent.
type A2AArtifactUpdate struct {
	TaskID    string      `json:"taskId"`
	ContextID string      `json:"contextId"`
	Artifact  A2AArtifact `json:"artifact"`
	Append    bool        `json:"append,omitempty"`
	LastChunk bool        `json:"lastChunk,omitempty"`
}

// A2AUpdate is one event frame emitted by SendStreamingMessage or SubscribeToTask.
type A2AUpdate struct {
	Task           *A2ATask           `json:"task,omitempty"`
	StatusUpdate   *A2AStatusUpdate   `json:"statusUpdate,omitempty"`
	ArtifactUpdate *A2AArtifactUpdate `json:"artifactUpdate,omitempty"`
}

// IsTerminalState reports whether an A2A Task state is terminal.
func IsTerminalState(state string) bool {
	switch state {
	case "TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED",
		"completed", "failed", "canceled", "rejected":
		return true
	default:
		return false
	}
}

// IsInputRequiredState reports whether a Task is paused awaiting human input.
func IsInputRequiredState(state string) bool {
	return state == "TASK_STATE_INPUT_REQUIRED" || state == "input-required" || state == "input_required"
}

// IsThinkingPart reports whether an A2A Part carries model thinking / reasoning
// rather than visible assistant answer text.
func IsThinkingPart(p A2APart) bool {
	if p.Metadata == nil {
		return false
	}
	if raw, ok := p.Metadata[ExtThinking]; ok && raw != nil {
		if b, isBool := raw.(bool); isBool {
			return b
		}
		return true
	}
	if thought, ok := p.Metadata["kagent.dev/a2a/thought"].(bool); ok && thought {
		return true
	}
	return false
}

// AnswerText concatenates non-thought text parts.
func AnswerText(parts []A2APart) string {
	var b strings.Builder
	for _, p := range parts {
		if IsThinkingPart(p) {
			continue
		}
		b.WriteString(p.Text)
	}
	return b.String()
}

// ThinkingText extracts streamed or finalized thinking text from an Artifact.
// It prefers explicit thinking parts (tagged with ExtThinking or
// kagent.dev/a2a/thought), falling back to artifact-level ExtThinking metadata
// and kagent.dev/a2a/reasoning-summary.
func ThinkingText(artifact A2AArtifact) string {
	var b strings.Builder
	for _, p := range artifact.Parts {
		if IsThinkingPart(p) && p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	if artifact.Metadata != nil {
		if raw, ok := artifact.Metadata[ExtThinking]; ok && raw != nil {
			switch v := raw.(type) {
			case string:
				if s := strings.TrimSpace(v); s != "" {
					return s
				}
			case map[string]any:
				if s, ok := v["text"].(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
	}
	return ReasoningSummary(artifact)
}

// ParseTurnPhase resolves the Member-facing runtime turn phase from an A2A
// Task state and optional status/task metadata.
func ParseTurnPhase(state string, metadata map[string]any) string {
	if IsTerminalState(state) || IsInputRequiredState(state) {
		return ""
	}
	if metadata != nil {
		if raw, ok := metadata[MetadataTurnPhase].(string); ok {
			switch strings.TrimSpace(raw) {
			case PhaseStarting, PhaseRecallingMemory, PhaseWorking:
				return strings.TrimSpace(raw)
			}
		}
	}
	switch state {
	case "TASK_STATE_SUBMITTED", "submitted":
		return PhaseStarting
	case "TASK_STATE_WORKING", "working":
		return PhaseWorking
	default:
		return ""
	}
}

// ReasoningSummary extracts an explicitly published public reasoning summary from artifact metadata.
func ReasoningSummary(artifact A2AArtifact) string {
	if artifact.Metadata == nil {
		return ""
	}
	s, ok := artifact.Metadata["kagent.dev/a2a/reasoning-summary"].(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	if len(s) > 4000 {
		s = s[:4000]
	}
	return s
}

// ContextOccupancyReport is the parsed payload of https://guild.dev/extensions/context-occupancy/v1.
type ContextOccupancyReport struct {
	SessionID      string `json:"session_id"`
	OccupiedTokens int    `json:"occupied_tokens"`
	ContextLimit   int    `json:"context_limit"`
	Model          string `json:"model"`
}

// ParseContextOccupancy extracts context occupancy metadata if present and valid.
func ParseContextOccupancy(metadata map[string]any) (*ContextOccupancyReport, bool) {
	if metadata == nil {
		return nil, false
	}
	raw, ok := metadata[ExtContextOccupancy]
	if !ok || raw == nil {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	sid, _ := m["session_id"].(string)
	occ, hasOcc := jsonInt(m["occupied_tokens"])
	lim, hasLim := jsonInt(m["context_limit"])
	model, _ := m["model"].(string)
	if sid == "" || !hasOcc || !hasLim {
		return nil, false
	}
	return &ContextOccupancyReport{
		SessionID:      sid,
		OccupiedTokens: occ,
		ContextLimit:   lim,
		Model:          model,
	}, true
}

// CompactionOutcome is the parsed payload of https://guild.dev/extensions/manual-compaction/v1.
type CompactionOutcome struct {
	Compacted    bool   `json:"compacted"`
	BeforeTokens *int   `json:"before_tokens,omitempty"`
	AfterTokens  *int   `json:"after_tokens,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// ParseCompactionOutcome extracts manual compaction confirmation metadata if present.
func ParseCompactionOutcome(metadata map[string]any) (*CompactionOutcome, bool) {
	if metadata == nil {
		return nil, false
	}
	raw, ok := metadata[ExtManualCompaction]
	if !ok || raw == nil {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	compacted, hasBool := m["compacted"].(bool)
	if !hasBool {
		return nil, false
	}
	out := &CompactionOutcome{Compacted: compacted}
	if v, ok := jsonInt(m["before_tokens"]); ok && v >= 0 {
		out.BeforeTokens = &v
	}
	if v, ok := jsonInt(m["after_tokens"]); ok && v >= 0 {
		out.AfterTokens = &v
	}
	if s, ok := m["summary"].(string); ok {
		out.Summary = strings.TrimSpace(s)
	}
	if s, ok := m["reason"].(string); ok {
		out.Reason = strings.TrimSpace(s)
	}
	return out, true
}

// TaskUsage holds parsed Task-lifetime token totals from https://kagent.dev/extensions/usage/v1.
type TaskUsage struct {
	InputTokens     *int64
	OutputTokens    *int64
	ReasoningTokens *int64
	CachedTokens    *int64
	TotalTokens     *int64
	Model           string
	Known           bool
}

// ParseTaskUsage extracts kagent usage extension counts if reported.
func ParseTaskUsage(metadata map[string]any) TaskUsage {
	if metadata == nil {
		return TaskUsage{}
	}
	raw, ok := metadata[ExtUsage]
	if !ok || raw == nil {
		return TaskUsage{}
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return TaskUsage{}
	}
	var out TaskUsage
	if v, ok := jsonInt64(m["inputTokens"]); ok && v >= 0 {
		out.InputTokens = &v
		out.Known = true
	}
	if v, ok := jsonInt64(m["outputTokens"]); ok && v >= 0 {
		out.OutputTokens = &v
		out.Known = true
	}
	if v, ok := jsonInt64(m["reasoningTokens"]); ok && v >= 0 {
		out.ReasoningTokens = &v
		out.Known = true
	}
	if v, ok := jsonInt64(m["cachedTokens"]); ok && v >= 0 {
		out.CachedTokens = &v
		out.Known = true
	}
	if v, ok := jsonInt64(m["totalTokens"]); ok && v >= 0 {
		out.TotalTokens = &v
		out.Known = true
	}
	if mdl, ok := m["model"].(string); ok {
		out.Model = strings.TrimSpace(mdl)
	}
	return out
}

// HITLApprovalCall describes one pending tool approval in an A2A HITL pause.
type HITLApprovalCall struct {
	ID      string
	CallID  string
	Name    string
	Args    any
	AskedBy string
}

// HITLQuestion describes one question in an A2A ask_user_request HITL pause.
type HITLQuestion struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
	Multiple bool     `json:"multiple"`
}

// HITLAskUser describes a pending interactive question pause.
type HITLAskUser struct {
	ID        string
	Questions []HITLQuestion
	AskedBy   string
}

// HITLPayload extracts the HITL extension map from an A2A message.
func HITLPayload(msg *A2AMessage) map[string]any {
	if msg == nil || msg.Metadata == nil {
		return nil
	}
	raw, ok := msg.Metadata[ExtHITL]
	if !ok || raw == nil {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

// ParseHITLApprovalCalls extracts tool_approval_request items from a paused Task.
func ParseHITLApprovalCalls(task *A2ATask) []HITLApprovalCall {
	if task == nil || !IsInputRequiredState(task.Status.State) {
		return nil
	}
	pause := HITLPayload(task.Status.Message)
	if pause == nil || pause["type"] != "tool_approval_request" {
		return nil
	}
	var askedBy string
	toolsRaw := pause["tools"]
	if nested, ok := pause["nested"].(map[string]any); ok {
		if nt, exists := nested["tools"]; exists {
			toolsRaw = nt
		}
		if sub, ok := nested["subagent_name"].(string); ok {
			askedBy = sub
		}
	}
	arr, ok := toolsRaw.([]any)
	if !ok {
		return nil
	}
	var out []HITLApprovalCall
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		name, _ := m["name"].(string)
		if id == "" || name == "" {
			continue
		}
		callID, _ := m["call_id"].(string)
		args := m["args"]
		if args == nil {
			args = map[string]any{}
		}
		out = append(out, HITLApprovalCall{
			ID:      id,
			CallID:  callID,
			Name:    name,
			Args:    args,
			AskedBy: askedBy,
		})
	}
	return out
}

// ParseHITLAskUser extracts an ask_user_request payload from a paused Task.
func ParseHITLAskUser(task *A2ATask) *HITLAskUser {
	if task == nil || !IsInputRequiredState(task.Status.State) {
		return nil
	}
	pause := HITLPayload(task.Status.Message)
	if pause == nil || pause["type"] != "ask_user_request" {
		return nil
	}
	id, _ := pause["id"].(string)
	rawQs, ok := pause["questions"].([]any)
	if id == "" || !ok || len(rawQs) == 0 {
		return nil
	}
	var qs []HITLQuestion
	for _, rawQ := range rawQs {
		m, ok := rawQ.(map[string]any)
		if !ok {
			return nil
		}
		qText, _ := m["question"].(string)
		if strings.TrimSpace(qText) == "" {
			return nil
		}
		choices := make([]string, 0)
		if rawC, exists := m["choices"]; exists && rawC != nil {
			arr, ok := rawC.([]any)
			if !ok {
				return nil
			}
			for _, c := range arr {
				cs, ok := c.(string)
				if !ok {
					return nil
				}
				choices = append(choices, cs)
			}
		}
		mult, _ := m["multiple"].(bool)
		qs = append(qs, HITLQuestion{Question: qText, Choices: choices, Multiple: mult})
	}
	var askedBy string
	if nested, ok := pause["nested"].(map[string]any); ok {
		askedBy, _ = nested["subagent_name"].(string)
	}
	return &HITLAskUser{ID: id, Questions: qs, AskedBy: askedBy}
}

// ErrSessionNotFound indicates the upstream kagent Session no longer exists (G05).
var ErrSessionNotFound = errors.New("kagent session not found")

// RPCError wraps a JSON-RPC error returned by kagent.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("kagent A2A error (%d): %s", e.Code, e.Message)
}

// SessionRecord is the upstream kagent Session metadata returned by Session CRUD endpoints.
type SessionRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	AgentRef  string `json:"agent_ref,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// Client is an HTTP/JSON-RPC 2.0 + SSE A2A, Session, and Actor Identity client for kagent.
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	// ActorResolveURL optionally overrides the HTTP endpoint for ResolveAgentIdentity.
	ActorResolveURL string
}

// NewClient constructs a kagent Client pointing at baseURL.
func NewClient(baseURL string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 0} // streaming requests use context deadlines
	}
	return &Client{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		HTTPClient: httpClient,
	}
}

func (c *Client) agentURL(target string) (string, error) {
	ns, name := splitTarget(target)
	if ns == "" || name == "" {
		return "", fmt.Errorf("invalid kagent target %q", target)
	}
	return fmt.Sprintf("%s/agents/%s/%s", c.BaseURL, url.PathEscape(ns), url.PathEscape(name)), nil
}

func splitTarget(target string) (string, string) {
	if strings.Contains(target, "/") {
		parts := strings.SplitN(target, "/", 2)
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	}
	return "kagent", strings.TrimSpace(target)
}

func (c *Client) rpcRequest(
	ctx context.Context,
	target, method string,
	params any,
	bearer, traceparent string,
	stream bool,
) (*http.Response, error) {
	endpoint, err := c.agentURL(target)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      crypto.UUIDv7(),
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("A2A-Extensions", strings.Join([]string{
		ExtHITL, ExtUsage, ExtTurnInstructions, ExtManualCompaction, ExtContextOccupancy, ExtThinking,
	}, ", "))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if traceparent != "" {
		req.Header.Set("traceparent", traceparent)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound && strings.Contains(strings.ToLower(string(raw)), "session") {
			return nil, fmt.Errorf("%w: HTTP 404: %s", ErrSessionNotFound, strings.TrimSpace(string(raw)))
		}
		return nil, fmt.Errorf("kagent %s returned HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return resp, nil
}

func unwrapJSONRPC[T any](raw []byte) (T, error) {
	var zero T
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return zero, fmt.Errorf("decode kagent jsonrpc envelope: %w", err)
	}
	if env.Error != nil {
		if strings.Contains(strings.ToLower(env.Error.Message), "session not found") || env.Error.Code == -32004 {
			return zero, fmt.Errorf("%w: %s", ErrSessionNotFound, env.Error.Message)
		}
		return zero, env.Error
	}
	if len(env.Result) == 0 || string(env.Result) == "null" {
		return zero, errors.New("kagent jsonrpc response missing result")
	}
	var out T
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return zero, fmt.Errorf("decode kagent jsonrpc result: %w", err)
	}
	return out, nil
}

// SendMessage sends a non-streaming A2A SendMessage / message/send request and returns the Task.
func (c *Client) SendMessage(ctx context.Context, target string, msg A2AMessage, bearer, traceparent string) (*A2ATask, error) {
	resp, err := c.rpcRequest(ctx, target, "message/send", map[string]any{"message": msg}, bearer, traceparent, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	task, err := unwrapJSONRPC[A2ATask](raw)
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// SendStreamingMessage sends an A2A streaming message request and invokes onUpdate for every SSE event.
// If the server responds with application/json instead of text/event-stream, it parses the single JSON-RPC result.
func (c *Client) SendStreamingMessage(
	ctx context.Context,
	target string,
	msg A2AMessage,
	bearer, traceparent string,
	onUpdate func(A2AUpdate) error,
) error {
	return c.streamRPC(ctx, target, "SendStreamingMessage", map[string]any{"message": msg}, bearer, traceparent, onUpdate)
}

// SubscribeToTask attaches to an active A2A Task's SSE stream.
func (c *Client) SubscribeToTask(
	ctx context.Context,
	target, taskID, bearer, traceparent string,
	onUpdate func(A2AUpdate) error,
) error {
	return c.streamRPC(ctx, target, "SubscribeToTask", map[string]any{"id": taskID}, bearer, traceparent, onUpdate)
}

func (c *Client) streamRPC(
	ctx context.Context,
	target, method string,
	params any,
	bearer, traceparent string,
	onUpdate func(A2AUpdate) error,
) error {
	resp, err := c.rpcRequest(ctx, target, method, params, bearer, traceparent, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "text/event-stream") {
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		update, err := unwrapJSONRPC[A2AUpdate](raw)
		if err != nil {
			return err
		}
		if update.Task == nil && update.StatusUpdate == nil && update.ArtifactUpdate == nil {
			// Might be a bare Task inside result.
			if task, terr := unwrapJSONRPC[A2ATask](raw); terr == nil && task.ID != "" {
				update.Task = &task
			}
		}
		return onUpdate(update)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var dataLines []string
	flush := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		frame := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if frame == "" || frame == "[DONE]" {
			return nil
		}
		update, err := unwrapJSONRPC[A2AUpdate]([]byte(frame))
		if err != nil {
			return err
		}
		return onUpdate(update)
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flush()
}

// GetTask fetches the current A2A Task state from kagent.
func (c *Client) GetTask(ctx context.Context, target, taskID, bearer, traceparent string) (*A2ATask, error) {
	resp, err := c.rpcRequest(ctx, target, "GetTask", map[string]any{"id": taskID}, bearer, traceparent, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	task, err := unwrapJSONRPC[A2ATask](raw)
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// CancelTask cancels an active A2A Task in kagent and returns its updated state.
func (c *Client) CancelTask(ctx context.Context, target, taskID, bearer, traceparent string) (*A2ATask, error) {
	resp, err := c.rpcRequest(ctx, target, "CancelTask", map[string]any{"id": taskID}, bearer, traceparent, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	task, err := unwrapJSONRPC[A2ATask](raw)
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// FindTask searches upstream kagent Tasks for one admitted with messageID (for admission recovery).
func (c *Client) FindTask(
	ctx context.Context,
	target, contextID, messageID string,
	since time.Time,
	bearer, traceparent string,
) (*A2ATask, error) {
	var pageToken string
	for {
		params := map[string]any{
			"statusTimestampAfter": since.UTC().Format(time.RFC3339Nano),
		}
		if contextID != "" {
			params["contextId"] = contextID
		}
		if pageToken != "" {
			params["pageToken"] = pageToken
		}
		resp, err := c.rpcRequest(ctx, target, "ListTasks", params, bearer, traceparent, false)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		page, err := unwrapJSONRPC[struct {
			Tasks         []A2ATask `json:"tasks"`
			NextPageToken string    `json:"nextPageToken"`
		}](raw)
		if err != nil {
			return nil, err
		}
		for i := range page.Tasks {
			t := &page.Tasks[i]
			for _, m := range t.History {
				if (m.Role == "ROLE_USER" || m.Role == "user") && m.MessageID == messageID {
					return t, nil
				}
			}
		}
		if page.NextPageToken == "" {
			return nil, nil
		}
		pageToken = page.NextPageToken
	}
}

// CreateSession creates a new kagent Session via the controller HTTP API.
func (c *Client) CreateSession(ctx context.Context, agentRef, userID, name, bearer string) (*SessionRecord, error) {
	body, _ := json.Marshal(map[string]any{
		"agent_ref": agentRef,
		"user_id":   userID,
		"name":      name,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/sessions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("create kagent session: HTTP %d", resp.StatusCode)
	}
	var rec SessionRecord
	if err := json.NewDecoder(resp.Body).Decode(&rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// GetSession retrieves a kagent Session by ID; returns ErrSessionNotFound on 404.
func (c *Client) GetSession(ctx context.Context, sessionID, bearer string) (*SessionRecord, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/sessions/"+url.PathEscape(sessionID), nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrSessionNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("get kagent session: HTTP %d", resp.StatusCode)
	}
	var rec SessionRecord
	if err := json.NewDecoder(resp.Body).Decode(&rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// UpdateSessionName syncs a Guild Thread title to its kagent Session.
func (c *Client) UpdateSessionName(ctx context.Context, sessionID, name, bearer string) error {
	body, _ := json.Marshal(map[string]string{
		"session_id": sessionID,
		"name":       name,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.BaseURL+"/api/sessions/"+url.PathEscape(sessionID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("update kagent session name: HTTP %d", resp.StatusCode)
	}
	return nil
}

// DeleteSession deletes an upstream kagent Session.
func (c *Client) DeleteSession(ctx context.Context, sessionID, bearer string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/sessions/"+url.PathEscape(sessionID), nil)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("delete kagent session: HTTP %d", resp.StatusCode)
}

// ResolveAgentIdentity verifies an Actor JWT's audience and resolves its live Agent + Session
// through the kagent/Gateway identity endpoint (implements threads.ActorAuthenticator).
func (c *Client) ResolveAgentIdentity(ctx context.Context, audience, authHeader string) (*threads.ActorIdentity, error) {
	if !strings.HasPrefix(authHeader, "Bearer ") || len(authHeader) > 8192 {
		return nil, errors.New("missing or oversized actor bearer")
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")
	if !jwtHasAudience(token, audience) {
		return nil, errors.New("actor jwt missing expected audience")
	}

	endpoint := c.ActorResolveURL
	if endpoint == "" {
		endpoint = c.BaseURL + "/api/v1/agent-identity/resolve"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := c.HTTPClient.Do(req.WithContext(reqCtx))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("resolve actor identity: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Agent struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"agent"`
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	if body.Agent.Namespace == "" || body.Agent.Name == "" || body.SessionID == "" {
		return nil, errors.New("incomplete actor identity")
	}
	return &threads.ActorIdentity{
		Namespace: body.Agent.Namespace,
		Name:      body.Agent.Name,
		SessionID: body.SessionID,
	}, nil
}

func jwtHasAudience(token, audience string) bool {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return false
	}
	var claims struct {
		Aud any `json:"aud"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return false
	}
	switch v := claims.Aud.(type) {
	case string:
		return v == audience
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == audience {
				return true
			}
		}
	}
	return false
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
