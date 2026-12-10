package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"guild.dev/server/pkg/mcp"
)

// MCPRouter serves curated Org & Personal MCP tools for Direct OIDC clients (`/mcp`, `/mcp/{slug}`),
// Substrate Actors (`/internal/actor-mcp`), and safe read-only App functions.
type MCPRouter struct {
	store     *Store
	oauth     *OAuthManager
	mcpClient *mcp.Client
	policy    mcp.URLPolicy
}

// NewMCPRouter constructs the unified Tool Gateway MCP router.
func NewMCPRouter(store *Store, oauth *OAuthManager, mcpClient *mcp.Client, policy mcp.URLPolicy) *MCPRouter {
	if mcpClient == nil {
		mcpClient = mcp.NewClient(policy)
	}
	return &MCPRouter{
		store:     store,
		oauth:     oauth,
		mcpClient: mcpClient,
		policy:    policy,
	}
}

func classifyDefaultTool(name string, annotations map[string]any) string {
	if annotations != nil {
		if c, ok := annotations["guildClass"].(string); ok && (c == "read" || c == "write" || c == "admin") {
			return c
		}
		if ro, ok := annotations["readOnlyHint"].(bool); ok && ro {
			return "read"
		}
		if dest, ok := annotations["destructiveHint"].(bool); ok && dest {
			return "admin"
		}
	}
	low := strings.ToLower(name)
	for _, prefix := range []string{"get", "list", "search", "read", "fetch", "find", "query", "describe", "lookup", "show", "view", "count", "check", "retrieve", "browse"} {
		if low == prefix || strings.HasPrefix(low, prefix+"_") || strings.HasPrefix(low, prefix+"-") || strings.HasPrefix(low, prefix+".") {
			return "read"
		}
	}
	return "write"
}

// buildUpstreamHeaders constructs outbound auth headers for either a shared or per-user OAuth Integration.
func (r *MCPRouter) buildUpstreamHeaders(
	ctx context.Context,
	it *IntegrationRow,
	caller *CallerIdentity,
	forceRefresh bool,
) (map[string]string, error) {
	if it.Mode == "per_user_oauth" {
		if caller == nil || caller.IsBot || caller.UserID == "" {
			return nil, fmt.Errorf("integration %q requires a verified human Member connection", it.Name)
		}
		return r.oauth.ResolveMemberHeaders(ctx, it.OrgID, caller.UserID, it.Name, forceRefresh)
	}
	secrets, err := r.store.LoadIntegrationSecrets(ctx, it.OrgID, it.Name)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	// Allow explicit header_map in config (e.g. {"Authorization": "Bearer {{token}}"}),
	// or direct well-known keys Authorization / X-Api-Key / Private-Token.
	if rawMap, ok := it.Config["header_map"].(map[string]any); ok {
		for hdr, rawTmpl := range rawMap {
			tmpl, _ := rawTmpl.(string)
			val := tmpl
			for k, sv := range secrets {
				val = strings.ReplaceAll(val, "{{"+k+"}}", sv)
			}
			if val != "" {
				headers[hdr] = val
			}
		}
	} else {
		for k, v := range secrets {
			if k == "oauth_client_secret" {
				continue
			}
			switch strings.ToLower(k) {
			case "authorization":
				headers["Authorization"] = v
			case "bearer_token", "token", "api_key":
				if _, exists := headers["Authorization"]; !exists {
					headers["Authorization"] = "Bearer " + v
				}
			default:
				headers[k] = v
			}
		}
	}
	// Pass verified human workspace identity header if configured for impersonating gateways.
	if caller != nil && !caller.IsBot && caller.Email != "" {
		if imp, _ := it.Config["impersonate_header"].(string); imp != "" {
			headers[imp] = caller.Email
		}
	}
	return headers, nil
}

// ProbeIntegration tests connectivity to an Integration's MCP endpoint and updates discovered_tools.
func (r *MCPRouter) ProbeIntegration(ctx context.Context, orgID, slug string, caller *CallerIdentity) ([]DiscoveredTool, error) {
	it, err := r.store.GetIntegration(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, errors.New("integration not found")
	}
	if it.URL == "" {
		return nil, errors.New("integration URL is empty")
	}
	if _, err := mcp.ValidateURL(ctx, it.URL, r.policy); err != nil {
		_ = r.store.UpdateProbeResult(ctx, orgID, slug, "error", err.Error(), nil)
		return nil, err
	}
	headers, err := r.buildUpstreamHeaders(ctx, it, caller, false)
	if err != nil {
		// For per-user OAuth integrations with no admin connection yet, fall back to catalog tool preview.
		if it.Mode == "per_user_oauth" {
			if cat, ok := LookupCatalog(it.Kind); ok && len(cat.ToolPreview) > 0 {
				discovered := make([]DiscoveredTool, 0, len(cat.ToolPreview))
				for _, tp := range cat.ToolPreview {
					discovered = append(discovered, DiscoveredTool{
						Name:        tp.Name,
						Description: tp.Description,
						Class:       classifyDefaultTool(tp.Name, nil),
					})
				}
				_ = r.store.UpdateProbeResult(ctx, orgID, slug, "ok", "", discovered)
				return discovered, nil
			}
		}
		_ = r.store.UpdateProbeResult(ctx, orgID, slug, "error", err.Error(), nil)
		return nil, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, tools, err := r.mcpClient.ListTools(probeCtx, it.URL, headers)
	if err != nil {
		_ = r.store.UpdateProbeResult(ctx, orgID, slug, "error", err.Error(), nil)
		return nil, err
	}
	discovered := make([]DiscoveredTool, 0, len(tools))
	for _, t := range tools {
		discovered = append(discovered, DiscoveredTool{
			Name:        t.Name,
			Description: t.Description,
			Class:       classifyDefaultTool(t.Name, t.Annotations),
			InputSchema: t.InputSchema,
		})
	}
	_ = r.store.UpdateProbeResult(ctx, orgID, slug, "ok", "", discovered)
	return discovered, nil
}

// ServeMCP handles MCP JSON-RPC 2.0 requests (initialize, notifications/initialized, ping,
// tools/list, tools/call) scoped strictly to caller's Keycloak Teams, roles, and personal connections.
// If onlySlug is non-empty, only that single Integration is served.
func (r *MCPRouter) ServeMCP(w http.ResponseWriter, req *http.Request, caller *CallerIdentity, onlySlug, via string) {
	if req.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	var rpcReq struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 2<<20)).Decode(&rpcReq); err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return
	}

	switch rpcReq.Method {
	case "initialize":
		writeRPCResult(w, rpcReq.ID, map[string]any{
			"protocolVersion": mcp.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "guild-gateway", "version": "0.8.0"},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeRPCResult(w, rpcReq.ID, map[string]any{})
	case "tools/list":
		tools, err := r.listToolsForCaller(req.Context(), caller, onlySlug)
		if err != nil {
			writeRPCError(w, rpcReq.ID, -32603, err.Error())
			return
		}
		writeRPCResult(w, rpcReq.ID, map[string]any{"tools": tools})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(rpcReq.Params) > 0 {
			if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
				writeRPCError(w, rpcReq.ID, -32602, "invalid tools/call params")
				return
			}
		}
		if params.Name == "" {
			writeRPCError(w, rpcReq.ID, -32602, "missing tool name")
			return
		}
		res, code, msg := r.callToolForCaller(req.Context(), caller, onlySlug, params.Name, params.Arguments, via)
		if code != 0 {
			writeRPCError(w, rpcReq.ID, code, msg)
			return
		}
		writeRPCResult(w, rpcReq.ID, res)
	default:
		writeRPCError(w, rpcReq.ID, -32601, fmt.Sprintf("method not found: %s", rpcReq.Method))
	}
}

func (r *MCPRouter) listToolsForCaller(ctx context.Context, caller *CallerIdentity, onlySlug string) ([]mcp.Tool, error) {
	integrations, err := r.store.ListIntegrations(ctx, caller.OrgID)
	if err != nil {
		return nil, err
	}
	var conns map[string]MemberConnectionRow
	if !caller.IsBot && caller.UserID != "" {
		conns, _ = r.store.ListMemberConnections(ctx, caller.OrgID, caller.UserID)
	}

	out := []mcp.Tool{}
	for i := range integrations {
		it := &integrations[i]
		if !it.Enabled {
			continue
		}
		if onlySlug != "" && it.Name != onlySlug {
			continue
		}
		// Bots never receive per-user OAuth integrations.
		if caller.IsBot && it.Mode == "per_user_oauth" {
			continue
		}
		allowed, ceiling, _, _ := AudienceCeilingFor(it, caller.Role, caller.Teams)
		if !allowed {
			continue
		}
		if it.Mode == "per_user_oauth" {
			mc, ok := conns[it.Name]
			if !ok || mc.Status != "connected" {
				continue
			}
		}
		for _, dt := range it.DiscoveredTools {
			en, cls, _ := EffectiveToolPolicy(it, dt)
			if !en || !ClassAllowed(cls, ceiling, caller.Role == "admin") {
				continue
			}
			schema := dt.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			toolName := dt.Name
			if onlySlug == "" {
				toolName = it.Name + "_" + dt.Name
			}
			out = append(out, mcp.Tool{
				Name:        toolName,
				Description: fmt.Sprintf("[%s] %s", it.Label, dt.Description),
				InputSchema: schema,
				Annotations: map[string]any{"guildClass": cls},
			})
		}
	}
	return out, nil
}

func (r *MCPRouter) resolveIntegrationTool(ctx context.Context, orgID, onlySlug, toolName string) (*IntegrationRow, string, error) {
	if onlySlug != "" {
		it, err := r.store.GetIntegration(ctx, orgID, onlySlug)
		return it, toolName, err
	}
	integrations, err := r.store.ListIntegrations(ctx, orgID)
	if err != nil {
		return nil, "", err
	}
	// Match longest "<slug>_" or "<slug>__" prefix first.
	var best *IntegrationRow
	var rawTool string
	for i := range integrations {
		it := &integrations[i]
		for _, sep := range []string{"__", "_"} {
			prefix := it.Name + sep
			if strings.HasPrefix(toolName, prefix) && len(toolName) > len(prefix) {
				if best == nil || len(it.Name) > len(best.Name) {
					cp := *it
					best = &cp
					rawTool = toolName[len(prefix):]
				}
			}
		}
	}
	return best, rawTool, nil
}

func (r *MCPRouter) callToolForCaller(
	ctx context.Context,
	caller *CallerIdentity,
	onlySlug, namespacedName string,
	args map[string]any,
	via string,
) (map[string]any, int, string) {
	start := time.Now()
	it, rawTool, err := r.resolveIntegrationTool(ctx, caller.OrgID, onlySlug, namespacedName)
	if err != nil {
		return nil, -32603, "failed to resolve integration"
	}
	if it == nil || !it.Enabled {
		return nil, -32602, fmt.Sprintf("unknown or disabled tool %q", namespacedName)
	}
	if caller.IsBot && it.Mode == "per_user_oauth" {
		return nil, -32602, fmt.Sprintf("integration %q is restricted to verified human members", it.Name)
	}
	allowed, ceiling, _, _ := AudienceCeilingFor(it, caller.Role, caller.Teams)
	if !allowed {
		return nil, -32602, fmt.Sprintf("caller does not have access to integration %q", it.Name)
	}

	var matched *DiscoveredTool
	for j := range it.DiscoveredTools {
		if it.DiscoveredTools[j].Name == rawTool {
			matched = &it.DiscoveredTools[j]
			break
		}
	}
	toolMeta := DiscoveredTool{Name: rawTool, Class: classifyDefaultTool(rawTool, nil)}
	if matched != nil {
		toolMeta = *matched
	}
	en, cls, _ := EffectiveToolPolicy(it, toolMeta)
	if !en {
		return nil, -32602, fmt.Sprintf("tool %q is disabled", rawTool)
	}
	if !ClassAllowed(cls, ceiling, caller.Role == "admin") {
		return nil, -32602, fmt.Sprintf("caller ceiling (%s) does not allow %s-class tool %q", ceiling, cls, rawTool)
	}
	if _, err := mcp.ValidateURL(ctx, it.URL, r.policy); err != nil {
		return nil, -32602, err.Error()
	}

	headers, err := r.buildUpstreamHeaders(ctx, it, caller, false)
	if err != nil {
		return map[string]any{
			"content": []mcp.ContentBlock{{Type: "text", Text: err.Error()}},
			"isError": true,
		}, 0, ""
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := r.mcpClient.CallTool(callCtx, it.URL, headers, rawTool, args)
	if err != nil && it.Mode == "per_user_oauth" {
		var statusErr *mcp.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
			if refreshed, rerr := r.buildUpstreamHeaders(callCtx, it, caller, true); rerr == nil {
				res, err = r.mcpClient.CallTool(callCtx, it.URL, refreshed, rawTool, args)
			}
		}
	}

	var uidPtr *string
	if caller.UserID != "" {
		uid := caller.UserID
		uidPtr = &uid
	}
	latency := int(time.Since(start).Milliseconds())
	if err != nil {
		r.store.RecordAudit(ctx, AuditEventRow{
			OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name, ToolName: rawTool,
			Via: via, Outcome: "error", LatencyMs: latency, ErrorText: err.Error(),
		})
		return map[string]any{
			"content": []mcp.ContentBlock{{Type: "text", Text: fmt.Sprintf("tool call failed: %v", err)}},
			"isError": true,
		}, 0, ""
	}
	outcome := "ok"
	if res.IsError {
		outcome = "tool_error"
	}
	r.store.RecordAudit(ctx, AuditEventRow{
		OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name, ToolName: rawTool,
		Via: via, Outcome: outcome, LatencyMs: latency,
	})
	blocks := res.Blocks
	if len(blocks) == 0 {
		blocks = []mcp.ContentBlock{{Type: "text", Text: res.Content}}
	}
	out := map[string]any{"content": blocks, "isError": res.IsError}
	if len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		out["structuredContent"] = json.RawMessage(res.StructuredContent)
	}
	return out, 0, ""
}

// AppToolCheckResult describes whether a safe App tool is reachable and connected for a viewer.
type AppToolCheckResult struct {
	Integration      string `json:"integration"`
	Tool             string `json:"tool"`
	RawName          string `json:"raw_name"`
	Class            string `json:"class"`
	AlwaysAsk        bool   `json:"always_ask"`
	Available        bool   `json:"available"`
	NeedsConnection  bool   `json:"needs_connection"`
	IntegrationLabel string `json:"integration_label,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// CheckAppTool validates whether (integration, tool) is accessible AND safe (`read`-class && !always_ask) for caller.
func (r *MCPRouter) CheckAppTool(ctx context.Context, caller *CallerIdentity, integration, tool string) (*AppToolCheckResult, error) {
	it, err := r.store.GetIntegration(ctx, caller.OrgID, integration)
	if err != nil {
		return nil, err
	}
	if it == nil || !it.Enabled {
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool,
			Available: false, Reason: fmt.Sprintf("integration %q is not enabled", integration),
		}, nil
	}
	allowed, ceiling, _, _ := AudienceCeilingFor(it, caller.Role, caller.Teams)
	if !allowed {
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
			Available: false, Reason: fmt.Sprintf("your teams do not have access to %s", it.Label),
		}, nil
	}
	var found *DiscoveredTool
	for j := range it.DiscoveredTools {
		if it.DiscoveredTools[j].Name == tool {
			found = &it.DiscoveredTools[j]
			break
		}
	}
	if found == nil {
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
			Available: false, Reason: fmt.Sprintf("tool %q not found on %s", tool, it.Label),
		}, nil
	}
	en, cls, ask := EffectiveToolPolicy(it, *found)
	res := &AppToolCheckResult{
		Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
		Class: cls, AlwaysAsk: ask,
	}
	if !en {
		res.Reason = fmt.Sprintf("tool %q is disabled", tool)
		return res, nil
	}
	if cls != "read" || ask {
		res.Reason = "apps may only use safe read-only tools without confirmations"
		return res, nil
	}
	if !ClassAllowed(cls, ceiling, caller.Role == "admin") {
		res.Reason = fmt.Sprintf("access ceiling (%s) does not permit %s", ceiling, tool)
		return res, nil
	}
	if it.Mode == "per_user_oauth" {
		mc, _ := r.store.GetMemberConnection(ctx, caller.OrgID, caller.UserID, it.Name)
		if mc == nil || mc.Status != "connected" {
			res.NeedsConnection = true
			res.Reason = fmt.Sprintf("connect your %s account in Connections to use this app", it.Label)
			return res, nil
		}
	}
	res.Available = true
	return res, nil
}

// InvokeAppTool executes a safe read-only tool on behalf of an App viewer and records via="app" audit.
func (r *MCPRouter) InvokeAppTool(ctx context.Context, caller *CallerIdentity, integration, tool string, args map[string]any) (ok bool, content string, errMsg string) {
	check, err := r.CheckAppTool(ctx, caller, integration, tool)
	if err != nil {
		return false, "", err.Error()
	}
	if !check.Available {
		return false, "", check.Reason
	}
	res, code, msg := r.callToolForCaller(ctx, caller, integration, tool, args, "app")
	if code != 0 {
		return false, "", msg
	}
	isErr, _ := res["isError"].(bool)
	var parts []string
	if blocks, ok := res["content"].([]mcp.ContentBlock); ok {
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	text := strings.Join(parts, "\n")
	if isErr {
		return false, "", text
	}
	return true, text, ""
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	resp := map[string]any{"jsonrpc": "2.0", "result": result}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	resp := map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": code, "message": msg}}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeJSON(w, http.StatusOK, resp)
}
