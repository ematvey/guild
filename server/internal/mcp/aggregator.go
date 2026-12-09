package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"guild.dev/server/internal/auth"
)

// ToolNamespaceSep separates the connection slug from the upstream tool name.
const ToolNamespaceSep = "__"

// NamespaceTool builds the unambiguous aggregated tool name "<conn_slug>__<tool_name>".
func NamespaceTool(serverSlug, toolName string) string {
	return serverSlug + ToolNamespaceSep + toolName
}

// SplitNamespacedTool splits "<conn_slug>__<tool_name>" into its connection slug and upstream tool name.
func SplitNamespacedTool(namespaced string) (serverSlug, toolName string, ok bool) {
	idx := strings.Index(namespaced, ToolNamespaceSep)
	if idx <= 0 || idx+len(ToolNamespaceSep) >= len(namespaced) {
		return "", "", false
	}
	return namespaced[:idx], namespaced[idx+len(ToolNamespaceSep):], true
}

// ActorIdentity identifies the authenticated Member on whose behalf an MCP request runs.
type ActorIdentity struct {
	OrgID  string
	UserID string
	ChatID string
	Role   string
}

// ActorResolver authenticates an inbound personal-MCP request and returns its Member identity.
type ActorResolver interface {
	ResolveActor(r *http.Request) (*ActorIdentity, error)
}

// ActorResolverFunc adapts a function into an ActorResolver.
type ActorResolverFunc func(r *http.Request) (*ActorIdentity, error)

func (f ActorResolverFunc) ResolveActor(r *http.Request) (*ActorIdentity, error) {
	return f(r)
}

// ContextActorResolver resolves an ActorIdentity from an authenticated Member session in context.
func ContextActorResolver() ActorResolver {
	return ActorResolverFunc(func(r *http.Request) (*ActorIdentity, error) {
		u := auth.UserFromContext(r.Context())
		if u == nil {
			return nil, errors.New("missing authenticated user")
		}
		return &ActorIdentity{
			OrgID:  u.OrgID,
			UserID: u.ID,
			Role:   u.Role,
		}, nil
	})
}

// Aggregator exposes one member-filtered MCP JSON-RPC 2.0 endpoint
// (POST /api/v1/internal/personal-mcp) aggregating only the authenticated Member's
// enabled personal MCP connections with connection-slug namespacing.
type Aggregator struct {
	store    *Store
	client   *Client
	policy   URLPolicy
	resolver ActorResolver
}

// NewAggregator creates a personal MCP Aggregator.
func NewAggregator(store *Store, client *Client, policy URLPolicy, resolver ActorResolver) *Aggregator {
	if client == nil {
		client = NewClient(policy)
	}
	if resolver == nil {
		resolver = ContextActorResolver()
	}
	return &Aggregator{
		store:    store,
		client:   client,
		policy:   policy,
		resolver: resolver,
	}
}

// RegisterRoutes mounts the internal personal MCP aggregation endpoint onto mux.
func (a *Aggregator) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/v1/internal/personal-mcp", a)
}

// ServeHTTP handles MCP JSON-RPC 2.0 requests for the authenticated Member.
func (a *Aggregator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, &APIError{http.StatusMethodNotAllowed, "method_not_allowed", "POST required"})
		return
	}
	actor, err := a.resolver.ResolveActor(r)
	if err != nil || actor == nil || actor.OrgID == "" || actor.UserID == "" {
		writeError(w, errUnauthorized("invalid actor credentials"))
		return
	}

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	if r.Body == nil {
		writeRPCError(w, nil, -32700, "empty request body")
		return
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return
	}
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		writeRPCError(w, req.ID, -32600, "jsonrpc must be 2.0")
		return
	}

	switch req.Method {
	case "initialize":
		writeRPCResult(w, req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]string{
				"name":    "guild-personal-mcp",
				"version": "0.8.0",
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		tools, err := a.listMemberTools(r.Context(), actor)
		if err != nil {
			writeRPCError(w, req.ID, -32603, err.Error())
			return
		}
		writeRPCResult(w, req.ID, map[string]any{"tools": tools})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				writeRPCError(w, req.ID, -32602, "invalid tools/call params")
				return
			}
		}
		if params.Name == "" {
			writeRPCError(w, req.ID, -32602, "missing tool name")
			return
		}
		res, rpcErr := a.callMemberTool(r.Context(), actor, params.Name, params.Arguments)
		if rpcErr != nil {
			writeRPCError(w, req.ID, rpcErr.Code, rpcErr.Message)
			return
		}
		writeRPCResult(w, req.ID, res)
	default:
		writeRPCError(w, req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func (a *Aggregator) listMemberTools(ctx context.Context, actor *ActorIdentity) ([]Tool, error) {
	rows, err := a.store.ListEnabled(ctx, actor.OrgID, actor.UserID)
	if err != nil {
		return nil, fmt.Errorf("load personal MCP servers: %w", err)
	}
	if len(rows) == 0 {
		return []Tool{}, nil
	}

	type serverTools struct {
		index int
		tools []Tool
	}
	results := make([]serverTools, len(rows))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)

	for i, row := range rows {
		wg.Add(1)
		go func(idx int, srv ServerRow) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()

			tools, err := a.listOneServer(callCtx, &srv)
			if err != nil {
				return
			}
			namespaced := make([]Tool, 0, len(tools))
			for _, t := range tools {
				schema := t.InputSchema
				if len(schema) == 0 {
					schema = json.RawMessage(`{"type":"object","properties":{}}`)
				}
				desc := t.Description
				if desc == "" {
					desc = fmt.Sprintf("Personal MCP tool %s on %s", t.Name, srv.Name)
				} else {
					desc = fmt.Sprintf("[%s] %s", srv.Name, desc)
				}
				namespaced = append(namespaced, Tool{
					Name:        NamespaceTool(srv.Name, t.Name),
					Description: desc,
					InputSchema: schema,
					Annotations: t.Annotations,
				})
			}
			results[idx] = serverTools{index: idx, tools: namespaced}
		}(i, row)
	}
	wg.Wait()

	out := make([]Tool, 0)
	for _, r := range results {
		out = append(out, r.tools...)
	}
	return out, nil
}

func (a *Aggregator) listOneServer(ctx context.Context, srv *ServerRow) ([]Tool, error) {
	if _, err := ValidateURL(ctx, srv.URL, a.policy); err != nil {
		return nil, err
	}
	headers, err := a.store.ResolveAuthHeaders(ctx, srv, a.client.httpClient(), a.policy, "")
	if err != nil {
		return nil, err
	}
	_, tools, err := a.client.ListTools(ctx, srv.URL, headers)
	if err != nil && len(srv.OAuthEnc) > 0 {
		var statusErr *HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
			headers, rerr := a.store.ResolveAuthHeaders(ctx, srv, a.client.httpClient(), a.policy, headers["Authorization"])
			if rerr != nil {
				return nil, rerr
			}
			_, tools, err = a.client.ListTools(ctx, srv.URL, headers)
		}
	}
	return tools, err
}

func (a *Aggregator) callMemberTool(
	ctx context.Context,
	actor *ActorIdentity,
	namespacedName string,
	args map[string]any,
) (map[string]any, *rpcError) {
	serverSlug, toolName, ok := SplitNamespacedTool(namespacedName)
	if !ok {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown personal MCP tool %q", namespacedName)}
	}
	// Re-fetch strictly scoped to (actor.OrgID, actor.UserID); revoked or disabled
	// connections immediately fail closed.
	srv, err := a.store.GetByName(ctx, actor.OrgID, actor.UserID, serverSlug)
	if err != nil {
		return nil, &rpcError{Code: -32603, Message: "failed to look up personal MCP connection"}
	}
	if srv == nil || !srv.Enabled {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("personal MCP connection %q is unavailable or disabled", serverSlug)}
	}
	if _, err := ValidateURL(ctx, srv.URL, a.policy); err != nil {
		return nil, &rpcError{Code: -32602, Message: err.Error()}
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	headers, err := a.store.ResolveAuthHeaders(callCtx, srv, a.client.httpClient(), a.policy, "")
	if err != nil {
		return map[string]any{
			"content": []ContentBlock{{Type: "text", Text: err.Error()}},
			"isError": true,
		}, nil
	}
	res, err := a.client.CallTool(callCtx, srv.URL, headers, toolName, args)
	if err != nil && len(srv.OAuthEnc) > 0 {
		var statusErr *HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
			refreshed, rerr := a.store.ResolveAuthHeaders(callCtx, srv, a.client.httpClient(), a.policy, headers["Authorization"])
			if rerr == nil {
				res, err = a.client.CallTool(callCtx, srv.URL, refreshed, toolName, args)
			}
		}
	}
	if err != nil {
		return map[string]any{
			"content": []ContentBlock{{Type: "text", Text: fmt.Sprintf("personal MCP tool call failed: %v", err)}},
			"isError": true,
		}, nil
	}
	blocks := res.Blocks
	if len(blocks) == 0 {
		blocks = []ContentBlock{{Type: "text", Text: res.Content}}
	}
	out := map[string]any{
		"content": blocks,
		"isError": res.IsError,
	}
	if len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		out["structuredContent"] = json.RawMessage(res.StructuredContent)
	}
	return out, nil
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"result":  result,
	}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeJSON(w, http.StatusOK, resp)
}
