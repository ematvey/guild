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

	"guild.dev/server/pkg/auth"
)

// ToolNamespaceSep separates the connection slug from the upstream tool name.
const ToolNamespaceSep = "__"

// NamespaceTool builds the default aggregated tool name "<conn_slug>__<tool_name>".
func NamespaceTool(serverSlug, toolName string) string {
	return serverSlug + ToolNamespaceSep + toolName
}

// SplitNamespacedTool splits "<conn_slug>__<tool_name>" on the first separator.
// Connection slugs may themselves contain "__"; Aggregator resolves tools using
// its per-member route table and enabled connection prefixes rather than this helper.
func SplitNamespacedTool(namespaced string) (serverSlug, toolName string, ok bool) {
	idx := strings.Index(namespaced, ToolNamespaceSep)
	if idx <= 0 || idx+len(ToolNamespaceSep) >= len(namespaced) {
		return "", "", false
	}
	return namespaced[:idx], namespaced[idx+len(ToolNamespaceSep):], true
}

func serverIDTag(serverID string) string {
	clean := strings.ToLower(strings.ReplaceAll(serverID, "-", ""))
	if len(clean) >= 8 {
		// Use the trailing hex characters so UUIDv7 IDs created in the same
		// timestamp window still get distinct disambiguation tags.
		return clean[len(clean)-8:]
	}
	return clean
}

func serverIDTags(serverID string) []string {
	clean := strings.ToLower(strings.ReplaceAll(serverID, "-", ""))
	if clean == "" {
		return nil
	}
	if len(clean) <= 8 {
		return []string{clean}
	}
	return []string{clean[len(clean)-8:], clean}
}

func disambiguateToolName(serverSlug, tag, toolName string) string {
	return serverSlug + ToolNamespaceSep + tag + ToolNamespaceSep + toolName
}

type toolRoute struct {
	serverID     string
	serverName   string
	upstreamTool string
}

// ActorIdentity identifies the authenticated Member on whose behalf an MCP request runs.
type ActorIdentity struct {
	OrgID         string
	UserID        string
	ChatID        string
	Role          string
	ToolAllowlist []string
	ToolDenylist  []string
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

	routesMu sync.RWMutex
	routes   map[string]map[string]toolRoute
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
		routes:   make(map[string]map[string]toolRoute),
	}
}

func memberRouteKey(actor *ActorIdentity) string {
	return actor.OrgID + ":" + actor.UserID
}

func (a *Aggregator) lookupMemberRoute(actor *ActorIdentity, advertisedName string) (toolRoute, bool) {
	a.routesMu.RLock()
	defer a.routesMu.RUnlock()
	m := a.routes[memberRouteKey(actor)]
	if m == nil {
		return toolRoute{}, false
	}
	r, ok := m[advertisedName]
	return r, ok
}

func (a *Aggregator) setMemberRoutes(actor *ActorIdentity, routes map[string]toolRoute) {
	key := memberRouteKey(actor)
	a.routesMu.Lock()
	defer a.routesMu.Unlock()
	if len(routes) == 0 {
		delete(a.routes, key)
		return
	}
	if a.routes == nil {
		a.routes = make(map[string]map[string]toolRoute)
	}
	a.routes[key] = routes
}

func (a *Aggregator) deleteMemberRoute(actor *ActorIdentity, advertisedName string, expected toolRoute) {
	key := memberRouteKey(actor)
	a.routesMu.Lock()
	defer a.routesMu.Unlock()
	m := a.routes[key]
	if m == nil {
		return
	}
	if cur, ok := m[advertisedName]; ok && cur == expected {
		delete(m, advertisedName)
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

	a.ServeMemberHTTP(w, r, actor)
}

// ServeMemberHTTP dispatches MCP for a Member authenticated by the caller.
func (a *Aggregator) ServeMemberHTTP(w http.ResponseWriter, r *http.Request, actor *ActorIdentity) {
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
		a.setMemberRoutes(actor, nil)
		return []Tool{}, nil
	}

	type serverTools struct {
		srv   ServerRow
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
			results[idx] = serverTools{srv: srv, tools: tools}
		}(i, row)
	}
	wg.Wait()

	type advertisedEntry struct {
		srv      ServerRow
		upstream Tool
		name     string
		disambig bool
	}
	entries := make([]advertisedEntry, 0)
	for _, r := range results {
		for _, t := range r.tools {
			entries = append(entries, advertisedEntry{
				srv:      r.srv,
				upstream: t,
				name:     NamespaceTool(r.srv.Name, t.Name),
			})
		}
	}

	// Disambiguate any advertised-name collisions across the Member's enabled connections
	// using a deterministic per-connection ID tag.
	for pass := 0; pass < 2; pass++ {
		counts := make(map[string]int, len(entries))
		for _, e := range entries {
			counts[e.name]++
		}
		changed := false
		for i := range entries {
			if counts[entries[i].name] > 1 && !entries[i].disambig {
				tag := serverIDTag(entries[i].srv.ID)
				if tag != "" {
					entries[i].name = disambiguateToolName(entries[i].srv.Name, tag, entries[i].upstream.Name)
					entries[i].disambig = true
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}
	// If two distinct connections share the short ID tag, fall back to the full ID.
	counts := make(map[string]int, len(entries))
	for _, e := range entries {
		counts[e.name]++
	}
	for i := range entries {
		if counts[entries[i].name] > 1 {
			fullID := strings.ToLower(strings.ReplaceAll(entries[i].srv.ID, "-", ""))
			if fullID != "" {
				entries[i].name = disambiguateToolName(entries[i].srv.Name, fullID, entries[i].upstream.Name)
			}
		}
	}

	out := make([]Tool, 0, len(entries))
	routes := make(map[string]toolRoute, len(entries))
	for _, e := range entries {
		if _, dup := routes[e.name]; dup {
			continue
		}
		if !personalToolPermitted(actor.ToolAllowlist, actor.ToolDenylist, e.srv.Name, e.upstream.Name, e.name) {
			continue
		}
		schema := e.upstream.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		desc := e.upstream.Description
		if desc == "" {
			desc = fmt.Sprintf("Personal MCP tool %s on %s", e.upstream.Name, e.srv.Name)
		} else {
			desc = fmt.Sprintf("[%s] %s", e.srv.Name, desc)
		}
		annotations := make(map[string]any, len(e.upstream.Annotations)+2)
		for key, value := range e.upstream.Annotations {
			annotations[key] = value
		}
		annotations["guildIntegration"], annotations["guildTool"] = e.srv.Name, e.upstream.Name
		out = append(out, Tool{
			Name:        e.name,
			Description: desc,
			InputSchema: schema,
			Annotations: annotations,
		})
		routes[e.name] = toolRoute{
			serverID:     e.srv.ID,
			serverName:   e.srv.Name,
			upstreamTool: e.upstream.Name,
		}
	}
	a.setMemberRoutes(actor, routes)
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

// ResolveMemberToolRoute resolves an advertised personal MCP tool name for actor
// to its registered (connectionName, upstreamToolName) pair without invoking it.
func (a *Aggregator) ResolveMemberToolRoute(
	ctx context.Context,
	actor *ActorIdentity,
	namespacedName string,
) (serverName, upstreamTool string, ok bool, err error) {
	srv, tool, rpcErr := a.resolveMemberTool(ctx, actor, namespacedName)
	if rpcErr != nil {
		if rpcErr.Code == -32603 {
			return "", "", false, errors.New(rpcErr.Message)
		}
		return "", "", false, nil
	}
	return srv.Name, tool, true, nil
}

func (a *Aggregator) resolveMemberTool(
	ctx context.Context,
	actor *ActorIdentity,
	namespacedName string,
) (*ServerRow, string, *rpcError) {
	// Step 1: Resolve through the Member's cached route table when available.
	if route, ok := a.lookupMemberRoute(actor, namespacedName); ok {
		// Re-fetch strictly scoped to (actor.OrgID, actor.UserID); revoked or disabled
		// connections immediately fail closed.
		srv, err := a.store.Get(ctx, actor.OrgID, actor.UserID, route.serverID)
		if err != nil {
			return nil, "", &rpcError{Code: -32603, Message: "failed to look up personal MCP connection"}
		}
		if srv == nil || !srv.Enabled {
			a.deleteMemberRoute(actor, namespacedName, route)
			return nil, "", &rpcError{Code: -32602, Message: fmt.Sprintf("personal MCP connection %q is unavailable or disabled", route.serverName)}
		}
		if srv.Name == route.serverName {
			return srv, route.upstreamTool, nil
		}
		// The connection was renamed; discard the stale entry and re-resolve below.
		a.deleteMemberRoute(actor, namespacedName, route)
	}

	// Step 2: Cache miss (cold Aggregator or direct tools/call without prior tools/list).
	rows, err := a.store.ListEnabled(ctx, actor.OrgID, actor.UserID)
	if err != nil {
		return nil, "", &rpcError{Code: -32603, Message: "failed to look up personal MCP connections"}
	}

	type candidate struct {
		srv          *ServerRow
		upstreamTool string
	}

	// First check disambiguated "<srv.Name>__<idTag>__<tool>" names.
	disambigMatches := make([]candidate, 0, 1)
	for i := range rows {
		srv := &rows[i]
		for _, tag := range serverIDTags(srv.ID) {
			prefix := srv.Name + ToolNamespaceSep + tag + ToolNamespaceSep
			if strings.HasPrefix(namespacedName, prefix) && len(namespacedName) > len(prefix) {
				disambigMatches = append(disambigMatches, candidate{
					srv:          srv,
					upstreamTool: namespacedName[len(prefix):],
				})
				break
			}
		}
	}
	if len(disambigMatches) == 1 {
		dm := disambigMatches[0]
		ambiguousWithServerSlug := false
		for i := range rows {
			if rows[i].ID != dm.srv.ID && strings.HasPrefix(namespacedName, rows[i].Name+ToolNamespaceSep) && len(rows[i].Name) > len(dm.srv.Name) {
				ambiguousWithServerSlug = true
				break
			}
		}
		if !ambiguousWithServerSlug {
			return dm.srv, dm.upstreamTool, nil
		}
	}

	// Next check plain "<srv.Name>__<tool>" prefixes across all enabled connections.
	matches := make([]candidate, 0, 2)
	for i := range rows {
		srv := &rows[i]
		prefix := srv.Name + ToolNamespaceSep
		if strings.HasPrefix(namespacedName, prefix) && len(namespacedName) > len(prefix) {
			matches = append(matches, candidate{
				srv:          srv,
				upstreamTool: namespacedName[len(prefix):],
			})
		}
	}
	if len(matches) == 0 && len(disambigMatches) == 0 {
		return nil, "", &rpcError{Code: -32602, Message: fmt.Sprintf("unknown personal MCP tool %q", namespacedName)}
	}
	if len(matches) == 1 && len(disambigMatches) == 0 {
		return matches[0].srv, matches[0].upstreamTool, nil
	}

	// Multiple enabled connections match as prefixes (e.g. both "team" and "team__github").
	// Populate the exact route table from live upstream tool lists and re-lookup.
	if _, err := a.listMemberTools(ctx, actor); err != nil {
		return nil, "", &rpcError{Code: -32603, Message: "failed to resolve personal MCP tools"}
	}
	route, ok := a.lookupMemberRoute(actor, namespacedName)
	if !ok {
		return nil, "", &rpcError{Code: -32602, Message: fmt.Sprintf("unknown personal MCP tool %q", namespacedName)}
	}
	srv, err := a.store.Get(ctx, actor.OrgID, actor.UserID, route.serverID)
	if err != nil {
		return nil, "", &rpcError{Code: -32603, Message: "failed to look up personal MCP connection"}
	}
	if srv == nil || !srv.Enabled || srv.Name != route.serverName {
		a.deleteMemberRoute(actor, namespacedName, route)
		return nil, "", &rpcError{Code: -32602, Message: fmt.Sprintf("personal MCP connection %q is unavailable or disabled", route.serverName)}
	}
	return srv, route.upstreamTool, nil
}

func (a *Aggregator) callMemberTool(
	ctx context.Context,
	actor *ActorIdentity,
	namespacedName string,
	args map[string]any,
) (map[string]any, *rpcError) {
	srv, upstreamTool, rpcErr := a.resolveMemberTool(ctx, actor, namespacedName)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if !personalToolPermitted(actor.ToolAllowlist, actor.ToolDenylist, srv.Name, upstreamTool, namespacedName) {
		return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("tool %q is not permitted by actor tool policy", namespacedName)}
	}
	return a.dispatchToolCall(ctx, srv, upstreamTool, args)
}

func (a *Aggregator) dispatchToolCall(
	ctx context.Context,
	srv *ServerRow,
	toolName string,
	args map[string]any,
) (map[string]any, *rpcError) {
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
