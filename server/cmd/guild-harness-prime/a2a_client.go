package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// primeA2AClient speaks JSON-RPC 2.0 + SSE over loopback HTTP to
// `prime-agent --mode a2a` with zero external A2A or kagent dependencies.
type primeA2AClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
	reqSeq     atomic.Uint64
}

func newPrimeA2AClient(baseURL, token string) *primeA2AClient {
	return &primeA2AClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		httpClient: &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:    4,
				IdleConnTimeout: 30 * time.Second,
			},
		},
	}
}

func (c *primeA2AClient) WaitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: time.Second}
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/.well-known/agent-card.json", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("timeout waiting for prime-agent at %s: %w", c.baseURL, err)
			}
			return fmt.Errorf("timeout waiting for prime-agent at %s", c.baseURL)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// primeA2AEvent is a normalized event decoded from a prime-agent SSE stream.
type primeA2AEvent struct {
	TaskID       string
	ContextID    string
	State        string
	StatusDetail string
	Terminal     bool

	ArtifactID string
	Append     bool
	LastChunk  bool
	Parts      []primeA2APart
	Metadata   map[string]any
}

type primeA2APart struct {
	Kind     string
	Text     string
	Data     map[string]any
	File     *primeA2AFile
	Metadata map[string]any
}

type primeA2AFile struct {
	Name     string
	MimeType string
	URI      string
	Size     int64
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// SendStreamingMessage sends a user message to prime-agent over A2A JSON-RPC
// SSE and invokes onEvent for every decoded stream event.
func (c *primeA2AClient) SendStreamingMessage(
	ctx context.Context,
	contextID string,
	messageID string,
	text string,
	onEvent func(primeA2AEvent) error,
) error {
	if messageID == "" {
		messageID = fmt.Sprintf("msg-%d", time.Now().UnixNano())
	}
	payload := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.reqSeq.Add(1),
		Method:  "SendStreamingMessage",
		Params: map[string]any{
			"message": map[string]any{
				"messageId": messageID,
				"role":      "ROLE_USER",
				"contextId": contextID,
				"parts": []map[string]any{
					{"text": text},
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal SendStreamingMessage: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("prime-agent SendStreamingMessage: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("prime-agent returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return err
		}
		return handleJSONRPCPayload(raw, onEvent)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	var dataBuf bytes.Buffer
	flush := func() error {
		if dataBuf.Len() == 0 {
			return nil
		}
		raw := bytes.TrimSpace(dataBuf.Bytes())
		dataBuf.Reset()
		if len(raw) == 0 || bytes.Equal(raw, []byte("[DONE]")) {
			return nil
		}
		return handleJSONRPCPayload(raw, onEvent)
	}

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if payloadBytes, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.Write(bytes.TrimSpace(payloadBytes))
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read prime-agent SSE stream: %w", err)
	}
	return flush()
}

// GetTask fetches the current A2A task status for primeTaskID to reconcile
// streams that closed cleanly before emitting a terminal status frame.
func (c *primeA2AClient) GetTask(ctx context.Context, primeTaskID string) (*primeA2AEvent, error) {
	if primeTaskID == "" {
		return nil, errors.New("primeTaskID is required")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	payload := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.reqSeq.Add(1),
		Method:  "GetTask",
		Params: map[string]any{
			"id": primeTaskID,
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("prime-agent GetTask: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prime-agent GetTask HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, fmt.Errorf("decode prime-agent GetTask response: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("prime-agent GetTask RPC error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if len(rpcResp.Result) == 0 {
		return nil, errors.New("prime-agent GetTask returned empty result")
	}
	ev, ok, err := decodePrimeA2AResult(rpcResp.Result)
	if err != nil {
		return nil, err
	}
	if !ok {
		ev, ok, err = decodeA2ATask(rpcResp.Result)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("prime-agent GetTask returned unrecognized payload")
		}
	}
	return &ev, nil
}

// CancelTask sends an A2A CancelTask JSON-RPC request for primeTaskID.
func (c *primeA2AClient) CancelTask(ctx context.Context, primeTaskID string) error {
	if primeTaskID == "" {
		return nil
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	payload := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.reqSeq.Add(1),
		Method:  "CancelTask",
		Params: map[string]any{
			"id": primeTaskID,
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(cancelCtx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("prime-agent CancelTask: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("prime-agent CancelTask HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(raw, &rpcResp); err == nil && rpcResp.Error != nil {
		return fmt.Errorf("prime-agent CancelTask RPC error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return nil
}

func handleJSONRPCPayload(raw []byte, onEvent func(primeA2AEvent) error) error {
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return fmt.Errorf("decode prime-agent JSON-RPC frame: %w", err)
	}
	if rpcResp.Error != nil {
		return fmt.Errorf("prime-agent RPC error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if len(rpcResp.Result) == 0 {
		return nil
	}
	ev, ok, err := decodePrimeA2AResult(rpcResp.Result)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return onEvent(ev)
}

func decodePrimeA2AResult(raw json.RawMessage) (primeA2AEvent, bool, error) {
	var envelope struct {
		Task           json.RawMessage `json:"task"`
		StatusUpdate   json.RawMessage `json:"statusUpdate"`
		ArtifactUpdate json.RawMessage `json:"artifactUpdate"`
		Message        json.RawMessage `json:"message"`
		Kind           string          `json:"kind"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return primeA2AEvent{}, false, fmt.Errorf("decode prime-agent result: %w", err)
	}

	switch {
	case len(envelope.Task) > 0:
		return decodeA2ATask(envelope.Task)
	case len(envelope.StatusUpdate) > 0:
		return decodeA2AStatusUpdate(envelope.StatusUpdate)
	case len(envelope.ArtifactUpdate) > 0:
		return decodeA2AArtifactUpdate(envelope.ArtifactUpdate)
	case len(envelope.Message) > 0:
		return decodeA2AMessage(envelope.Message)
	case envelope.Kind == "task":
		return decodeA2ATask(raw)
	case envelope.Kind == "status-update":
		return decodeA2AStatusUpdate(raw)
	case envelope.Kind == "artifact-update":
		return decodeA2AArtifactUpdate(raw)
	case envelope.Kind == "message":
		return decodeA2AMessage(raw)
	default:
		return primeA2AEvent{}, false, nil
	}
}

type wireA2AStatus struct {
	State   string          `json:"state"`
	Message json.RawMessage `json:"message,omitempty"`
}

func decodeA2ATask(raw json.RawMessage) (primeA2AEvent, bool, error) {
	var task struct {
		ID        string         `json:"id"`
		ContextID string         `json:"contextId"`
		Status    wireA2AStatus  `json:"status"`
		Metadata  map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &task); err != nil {
		return primeA2AEvent{}, false, err
	}
	state := normalizeA2AState(task.Status.State)
	detail, parts := extractStatusMessage(task.Status.Message)
	return primeA2AEvent{
		TaskID:       task.ID,
		ContextID:    task.ContextID,
		State:        state,
		StatusDetail: detail,
		Terminal:     isTerminalA2AState(state),
		Parts:        parts,
		Metadata:     task.Metadata,
	}, true, nil
}

func decodeA2AStatusUpdate(raw json.RawMessage) (primeA2AEvent, bool, error) {
	var upd struct {
		TaskID    string         `json:"taskId"`
		ContextID string         `json:"contextId"`
		Status    wireA2AStatus  `json:"status"`
		Final     bool           `json:"final"`
		Metadata  map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &upd); err != nil {
		return primeA2AEvent{}, false, err
	}
	state := normalizeA2AState(upd.Status.State)
	detail, parts := extractStatusMessage(upd.Status.Message)
	return primeA2AEvent{
		TaskID:       upd.TaskID,
		ContextID:    upd.ContextID,
		State:        state,
		StatusDetail: detail,
		Terminal:     isTerminalA2AState(state) || upd.Final,
		Parts:        parts,
		Metadata:     upd.Metadata,
	}, true, nil
}

func decodeA2AArtifactUpdate(raw json.RawMessage) (primeA2AEvent, bool, error) {
	var upd struct {
		TaskID    string `json:"taskId"`
		ContextID string `json:"contextId"`
		Append    bool   `json:"append"`
		LastChunk bool   `json:"lastChunk"`
		Artifact  *struct {
			ArtifactID string            `json:"artifactId"`
			Parts      []json.RawMessage `json:"parts"`
			Metadata   map[string]any    `json:"metadata"`
		} `json:"artifact"`
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &upd); err != nil {
		return primeA2AEvent{}, false, err
	}
	ev := primeA2AEvent{
		TaskID:    upd.TaskID,
		ContextID: upd.ContextID,
		Append:    upd.Append,
		LastChunk: upd.LastChunk,
		Metadata:  upd.Metadata,
	}
	if upd.Artifact != nil {
		ev.ArtifactID = upd.Artifact.ArtifactID
		ev.Parts = decodeA2AParts(upd.Artifact.Parts)
		if len(upd.Artifact.Metadata) > 0 {
			if ev.Metadata == nil {
				ev.Metadata = map[string]any{}
			}
			for k, v := range upd.Artifact.Metadata {
				ev.Metadata[k] = v
			}
		}
	}
	return ev, true, nil
}

func decodeA2AMessage(raw json.RawMessage) (primeA2AEvent, bool, error) {
	var msg struct {
		TaskID    string            `json:"taskId"`
		ContextID string            `json:"contextId"`
		Parts     []json.RawMessage `json:"parts"`
		Metadata  map[string]any    `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return primeA2AEvent{}, false, err
	}
	return primeA2AEvent{
		TaskID:    msg.TaskID,
		ContextID: msg.ContextID,
		Parts:     decodeA2AParts(msg.Parts),
		Metadata:  msg.Metadata,
	}, true, nil
}

func extractStatusMessage(raw json.RawMessage) (string, []primeA2APart) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", nil
	}
	var msg struct {
		Parts []json.RawMessage `json:"parts"`
	}
	if json.Unmarshal(raw, &msg) != nil {
		return "", nil
	}
	parts := decodeA2AParts(msg.Parts)
	var texts []string
	for _, p := range parts {
		if p.Kind == "text" && strings.TrimSpace(p.Text) != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.TrimSpace(strings.Join(texts, "\n")), parts
}

func decodeA2AParts(rawParts []json.RawMessage) []primeA2APart {
	if len(rawParts) == 0 {
		return nil
	}
	out := make([]primeA2APart, 0, len(rawParts))
	for _, raw := range rawParts {
		var wire struct {
			Kind     string         `json:"kind"`
			Type     string         `json:"type"`
			Text     *string        `json:"text"`
			Data     map[string]any `json:"data"`
			Metadata map[string]any `json:"metadata"`
			File     *struct {
				Name     string `json:"name"`
				MimeType string `json:"mimeType"`
				URI      string `json:"uri"`
				Size     int64  `json:"size"`
			} `json:"file"`
		}
		if json.Unmarshal(raw, &wire) != nil {
			continue
		}
		switch {
		case wire.Data != nil:
			out = append(out, primeA2APart{Kind: "data", Data: wire.Data, Metadata: wire.Metadata})
		case wire.File != nil:
			out = append(out, primeA2APart{
				Kind: "file",
				File: &primeA2AFile{
					Name:     wire.File.Name,
					MimeType: wire.File.MimeType,
					URI:      wire.File.URI,
					Size:     wire.File.Size,
				},
				Metadata: wire.Metadata,
			})
		case wire.Text != nil:
			out = append(out, primeA2APart{Kind: "text", Text: *wire.Text, Metadata: wire.Metadata})
		}
	}
	return out
}

func normalizeA2AState(state string) string {
	s := strings.ToUpper(strings.TrimSpace(state))
	switch s {
	case "SUBMITTED", "TASK_STATE_SUBMITTED":
		return "TASK_STATE_SUBMITTED"
	case "WORKING", "TASK_STATE_WORKING":
		return "TASK_STATE_WORKING"
	case "COMPLETED", "TASK_STATE_COMPLETED":
		return "TASK_STATE_COMPLETED"
	case "FAILED", "TASK_STATE_FAILED":
		return "TASK_STATE_FAILED"
	case "CANCELED", "CANCELLED", "TASK_STATE_CANCELED", "TASK_STATE_CANCELLED":
		return "TASK_STATE_CANCELED"
	case "REJECTED", "TASK_STATE_REJECTED":
		return "TASK_STATE_REJECTED"
	default:
		return s
	}
}

func isTerminalA2AState(state string) bool {
	switch state {
	case "TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED":
		return true
	default:
		return false
	}
}

var errStreamStopped = errors.New("stream stopped")
