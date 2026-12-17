package mcp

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

const (
	// ProtocolVersion is the MCP Streamable HTTP protocol revision spoken by Guild.
	ProtocolVersion = "2025-03-26"
	maxMCPBodyBytes = 8 * 1024 * 1024
)

// ServerInfo carries the upstream server identity returned during MCP initialize.
type ServerInfo struct {
	Name         string `json:"name,omitempty"`
	Version      string `json:"version,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// Tool is one tool declaration returned by MCP tools/list.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Annotations map[string]any  `json:"annotations,omitempty"`
}

// EmbeddedResource represents an MCP embedded resource payload inside a "resource" content block.
type EmbeddedResource struct {
	URI      string `json:"uri,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ContentBlock is one item in an MCP tools/call response content array.
// Raw retains the original upstream JSON object so all MCP 2025-03-26+ fields
// (resource, resource_link, annotations, audio, future extensions) proxy losslessly.
type ContentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	Data     string            `json:"data,omitempty"`
	Mime     string            `json:"mimeType,omitempty"`
	URI      string            `json:"uri,omitempty"`
	Name     string            `json:"name,omitempty"`
	Resource *EmbeddedResource `json:"resource,omitempty"`
	Raw      json.RawMessage   `json:"-"`
}

// UnmarshalJSON decodes known fields while preserving the exact upstream JSON payload in Raw.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	type alias ContentBlock
	var dec alias
	if err := json.Unmarshal(data, &dec); err != nil {
		return err
	}
	*b = ContentBlock(dec)
	b.Raw = append(json.RawMessage(nil), data...)
	return nil
}

// MarshalJSON re-emits Raw verbatim when present so upstream MCP fields are never stripped.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 && json.Valid(b.Raw) {
		return b.Raw, nil
	}
	type alias ContentBlock
	return json.Marshal(alias(b))
}

func formatEmbeddedResourceText(r *EmbeddedResource) string {
	if r == nil {
		return ""
	}
	header := "[resource]"
	switch {
	case r.URI != "" && r.MimeType != "":
		header = fmt.Sprintf("[resource: %s (%s)]", r.URI, r.MimeType)
	case r.URI != "":
		header = fmt.Sprintf("[resource: %s]", r.URI)
	case r.MimeType != "":
		header = fmt.Sprintf("[resource (%s)]", r.MimeType)
	}
	if r.Text != "" {
		return header + "\n" + r.Text
	}
	if r.Blob != "" {
		return fmt.Sprintf("%s [binary payload: %d base64 chars]", header, len(r.Blob))
	}
	return header
}

func formatResourceLinkText(blk ContentBlock) string {
	label := blk.Name
	if label == "" {
		label = blk.URI
	}
	switch {
	case label != "" && blk.URI != "" && label != blk.URI && blk.Mime != "":
		return fmt.Sprintf("[resource_link: %s (%s, %s)]", label, blk.URI, blk.Mime)
	case label != "" && blk.URI != "" && label != blk.URI:
		return fmt.Sprintf("[resource_link: %s (%s)]", label, blk.URI)
	case label != "" && blk.Mime != "":
		return fmt.Sprintf("[resource_link: %s (%s)]", label, blk.Mime)
	case label != "":
		return fmt.Sprintf("[resource_link: %s]", label)
	default:
		return "[resource_link]"
	}
}

// ToolCallResult is the normalized result of an MCP tools/call invocation.
type ToolCallResult struct {
	Content           string          `json:"content"`
	Blocks            []ContentBlock  `json:"blocks,omitempty"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError"`
}

// HTTPStatusError indicates an upstream MCP endpoint returned a non-2xx HTTP status.
type HTTPStatusError struct {
	StatusCode int
	WWWAuth    string
	Body       string
}

func (e *HTTPStatusError) Error() string {
	body := strings.Join(strings.Fields(e.Body), " ")
	if body != "" {
		if runes := []rune(body); len(runes) > 240 {
			body = string(runes[:240]) + "…"
		}
		return fmt.Sprintf("MCP endpoint returned HTTP %d: %s", e.StatusCode, body)
	}
	return fmt.Sprintf("MCP endpoint returned HTTP %d", e.StatusCode)
}

// Client speaks MCP JSON-RPC 2.0 over Streamable HTTP (application/json and text/event-stream).
type Client struct {
	HTTPClient *http.Client
	Policy     URLPolicy
	nextID     atomic.Int64
}

// NewClient constructs an MCP Client with SSRF-guarded HTTP transport.
func NewClient(policy URLPolicy) *Client {
	return &Client{
		HTTPClient: SafeHTTPClient(policy, 20*time.Second),
		Policy:     policy,
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return SafeHTTPClient(c.Policy, 20*time.Second)
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Initialize performs an MCP initialize handshake and returns server metadata and optional session ID.
func (c *Client) Initialize(ctx context.Context, endpointURL string, headers map[string]string) (ServerInfo, string, error) {
	if _, err := ValidateURL(ctx, endpointURL, c.Policy); err != nil {
		return ServerInfo{}, "", err
	}
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "guild",
			"version": "0.8.0",
		},
	}
	raw, sessionID, err := c.postRPC(ctx, endpointURL, headers, "", "initialize", params, true)
	if err != nil {
		return ServerInfo{}, "", err
	}
	var initResult struct {
		ServerInfo   ServerInfo `json:"serverInfo"`
		Instructions string     `json:"instructions"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &initResult)
	}
	info := initResult.ServerInfo
	if info.Instructions == "" {
		info.Instructions = initResult.Instructions
	}
	// Best-effort notifications/initialized per MCP specification.
	_, _, _ = c.postRPC(ctx, endpointURL, headers, sessionID, "notifications/initialized", map[string]any{}, false)
	return info, sessionID, nil
}

// ListTools initializes a session with endpointURL and fetches every tool via tools/list.
func (c *Client) ListTools(ctx context.Context, endpointURL string, headers map[string]string) (ServerInfo, []Tool, error) {
	info, sessionID, err := c.Initialize(ctx, endpointURL, headers)
	if err != nil {
		return ServerInfo{}, nil, err
	}
	var all []Tool
	var cursor string
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, newSID, err := c.postRPC(ctx, endpointURL, headers, sessionID, "tools/list", params, true)
		if err != nil {
			return info, nil, err
		}
		if newSID != "" {
			sessionID = newSID
		}
		var listRes struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &listRes); err != nil {
			return info, nil, fmt.Errorf("decode tools/list response: %w", err)
		}
		all = append(all, listRes.Tools...)
		if listRes.NextCursor == "" {
			break
		}
		cursor = listRes.NextCursor
	}
	if all == nil {
		all = []Tool{}
	}
	return info, all, nil
}

// CallTool invokes a single tool on endpointURL via MCP tools/call.
func (c *Client) CallTool(
	ctx context.Context,
	endpointURL string,
	headers map[string]string,
	toolName string,
	args map[string]any,
) (*ToolCallResult, error) {
	_, sessionID, err := c.Initialize(ctx, endpointURL, headers)
	if err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	raw, _, err := c.postRPC(ctx, endpointURL, headers, sessionID, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, true)
	if err != nil {
		return nil, err
	}
	var callRes struct {
		Content           []ContentBlock  `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &callRes); err != nil {
		return nil, fmt.Errorf("decode tools/call response: %w", err)
	}
	var parts []string
	for _, blk := range callRes.Content {
		switch {
		case blk.Type == "text" || (blk.Type == "" && blk.Text != ""):
			parts = append(parts, blk.Text)
		case blk.Type == "resource" && blk.Resource != nil:
			parts = append(parts, formatEmbeddedResourceText(blk.Resource))
		case blk.Type == "resource_link":
			parts = append(parts, formatResourceLinkText(blk))
		case blk.Text != "":
			parts = append(parts, blk.Text)
		case blk.Data != "":
			parts = append(parts, fmt.Sprintf("[%s:%s]", blk.Type, blk.Mime))
		case len(blk.Raw) > 0:
			parts = append(parts, string(blk.Raw))
		}
	}
	content := strings.Join(parts, "\n")
	if content == "" && len(callRes.StructuredContent) > 0 && string(callRes.StructuredContent) != "null" {
		content = string(callRes.StructuredContent)
	}
	return &ToolCallResult{
		Content:           content,
		Blocks:            callRes.Content,
		StructuredContent: callRes.StructuredContent,
		IsError:           callRes.IsError,
	}, nil
}

func (c *Client) postRPC(
	ctx context.Context,
	endpointURL string,
	headers map[string]string,
	sessionID string,
	method string,
	params any,
	expectReply bool,
) (json.RawMessage, string, error) {
	payload := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	if expectReply {
		payload.ID = c.nextID.Add(1)
	}
	validatedURL, err := ValidateURL(ctx, endpointURL, c.Policy)
	if err != nil {
		return nil, "", err
	}
	targetURL, err := cleanValidatedURL(validatedURL)
	if err != nil {
		return nil, "", err
	}
	if !safeHTTPURLPattern.MatchString(targetURL) {
		return nil, "", errBadRequest("invalid MCP endpoint URL")
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, "", err
	}
	// #nosec G704 -- targetURL is validated by ValidateURL + cleanValidatedURL and dialed with SafeDialContext.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// #nosec G704 -- c.httpClient() enforces SafeDialContext and redirect validation against c.policy.
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	respSession := resp.Header.Get("Mcp-Session-Id")
	if respSession == "" {
		respSession = sessionID
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, respSession, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			WWWAuth:    resp.Header.Get("WWW-Authenticate"),
			Body:       strings.TrimSpace(string(errBody)),
		}
	}

	if !expectReply || resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, respSession, nil
	}

	rpcResp, err := decodeRPCResponse(resp)
	if err != nil {
		return nil, respSession, err
	}
	if rpcResp.Error != nil {
		return nil, respSession, fmt.Errorf("MCP error %d: %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, respSession, nil
}

func decodeRPCResponse(resp *http.Response) (*rpcResponse, error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	limited := io.LimitReader(resp.Body, maxMCPBodyBytes)
	if strings.Contains(ct, "text/event-stream") {
		scanner := bufio.NewScanner(limited)
		scanner.Buffer(make([]byte, 0, 64*1024), maxMCPBodyBytes)
		var dataLines []string
		var last *rpcResponse
		flush := func() {
			if len(dataLines) == 0 {
				return
			}
			joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
			dataLines = dataLines[:0]
			if joined == "" || joined == "[DONE]" {
				return
			}
			var msg rpcResponse
			if err := json.Unmarshal([]byte(joined), &msg); err == nil && (len(msg.Result) > 0 || msg.Error != nil) {
				last = &msg
			}
		}
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				flush()
				continue
			}
			if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		flush()
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("read MCP SSE stream: %w", err)
		}
		if last == nil {
			return nil, errors.New("MCP SSE response contained no JSON-RPC result")
		}
		return last, nil
	}
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read MCP response: %w", err)
	}
	var msg rpcResponse
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, fmt.Errorf("decode MCP JSON response: %w", err)
	}
	return &msg, nil
}
