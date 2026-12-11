package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/mcp"
)

// reservedToolNames are native control tools exposed by the harness itself.
// Any MCP tool colliding with one of these names is automatically namespaced.
var reservedToolNames = map[string]bool{
	"ask_user":        true,
	"spawn_subagent":  true,
	"steer_subagent":  true,
	"cancel_subagent": true,
}

// MCPToolRoute maps an exposed OpenAI tool name back to its upstream MCP server and metadata.
type MCPToolRoute struct {
	ExposedName      string
	RawToolName      string
	ServerName       string
	ServerURL        string
	Headers          map[string]string
	RequiresApproval bool
	Def              OpenAIToolDef
}

// MCPBridge discovers and dispatches tools across all configured Streamable HTTP MCP servers.
type MCPBridge struct {
	client     *mcp.Client
	authHeader string
	logger     *slog.Logger

	mu         sync.RWMutex
	configs    []*harnesspb.McpServerConfig
	routes     map[string]MCPToolRoute
	order      []string
	discovered bool
}

// NewMCPBridge constructs an MCPBridge backed by guild's reusable server/pkg/mcp.Client.
func NewMCPBridge(authHeader string, logger *slog.Logger) *MCPBridge {
	if strings.TrimSpace(authHeader) == "" {
		authHeader = "placeholder"
	}
	if logger == nil {
		logger = slog.Default()
	}
	policy := mcp.URLPolicy{AllowPrivate: true}
	client := mcp.NewClient(policy)
	client.HTTPClient = mcp.SafeHTTPClient(policy, 120*time.Second)
	return &MCPBridge{
		client:     client,
		authHeader: authHeader,
		logger:     logger,
		routes:     make(map[string]MCPToolRoute),
	}
}

// Configure updates the list of MCP servers and performs best-effort initial discovery.
func (b *MCPBridge) Configure(ctx context.Context, servers []*harnesspb.McpServerConfig) {
	cloned := make([]*harnesspb.McpServerConfig, 0, len(servers))
	for _, s := range servers {
		if s == nil || strings.TrimSpace(s.GetUrl()) == "" {
			continue
		}
		cloned = append(cloned, s)
	}
	b.mu.Lock()
	b.configs = cloned
	b.routes = make(map[string]MCPToolRoute)
	b.order = nil
	b.discovered = false
	b.mu.Unlock()

	if len(cloned) > 0 {
		_ = b.Refresh(ctx, nil)
	}
}

// EnsureDiscovered discovers tools if they have not yet been discovered for the active config.
func (b *MCPBridge) EnsureDiscovered(ctx context.Context, traceHeaders map[string]string) {
	b.mu.RLock()
	need := len(b.configs) > 0 && !b.discovered
	b.mu.RUnlock()
	if need {
		_ = b.Refresh(ctx, traceHeaders)
	}
}

// Refresh queries tools/list on every configured MCP server and rebuilds the routing table.
func (b *MCPBridge) Refresh(ctx context.Context, traceHeaders map[string]string) error {
	b.mu.RLock()
	configs := append([]*harnesspb.McpServerConfig(nil), b.configs...)
	b.mu.RUnlock()

	type discoveredTool struct {
		cfg  *harnesspb.McpServerConfig
		name string
		tool mcp.Tool
	}
	var collected []discoveredTool
	rawCounts := make(map[string]int)
	anySucceeded := len(configs) == 0

	for idx, cfg := range configs {
		serverName := strings.TrimSpace(cfg.GetName())
		if serverName == "" {
			serverName = fmt.Sprintf("mcp_%d", idx+1)
		}
		headers := b.buildHeaders(cfg.GetHeaders(), traceHeaders)
		_, tools, err := b.client.ListTools(ctx, cfg.GetUrl(), headers)
		if err != nil {
			b.logger.Warn("failed to list tools from MCP server", "server", serverName, "url", cfg.GetUrl(), "err", err)
			continue
		}
		anySucceeded = true
		allowSet := makeSet(cfg.GetAllowedTools())
		for _, t := range tools {
			rawName := strings.TrimSpace(t.Name)
			if rawName == "" {
				continue
			}
			if len(allowSet) > 0 && !allowSet[rawName] && !allowSet[serverName+"."+rawName] && !allowSet[serverName+"__"+rawName] {
				continue
			}
			collected = append(collected, discoveredTool{
				cfg:  cfg,
				name: serverName,
				tool: t,
			})
			rawCounts[rawName]++
		}
	}

	routes := make(map[string]MCPToolRoute, len(collected))
	order := make([]string, 0, len(collected))
	usedNames := make(map[string]bool, len(collected))

	for _, item := range collected {
		rawName := item.tool.Name
		exposed := sanitizeToolName(rawName)
		if rawCounts[rawName] > 1 || reservedToolNames[exposed] || usedNames[exposed] {
			exposed = sanitizeToolName(item.name + "__" + rawName)
		}
		baseExposed := exposed
		for suffix := 2; usedNames[exposed] || reservedToolNames[exposed]; suffix++ {
			exposed = sanitizeToolName(fmt.Sprintf("%s_%d", baseExposed, suffix))
		}
		usedNames[exposed] = true

		params := normalizeJSONSchema(item.tool.InputSchema)
		route := MCPToolRoute{
			ExposedName:      exposed,
			RawToolName:      rawName,
			ServerName:       item.name,
			ServerURL:        item.cfg.GetUrl(),
			Headers:          b.buildHeaders(item.cfg.GetHeaders(), nil),
			RequiresApproval: isApprovalRequired(item.cfg, item.name, rawName, exposed, item.tool.Annotations),
			Def: OpenAIToolDef{
				Type: "function",
				Function: OpenAIFunctionDef{
					Name:        exposed,
					Description: item.tool.Description,
					Parameters:  params,
				},
			},
		}
		routes[exposed] = route
		order = append(order, exposed)
	}

	b.mu.Lock()
	b.routes = routes
	b.order = order
	if anySucceeded {
		b.discovered = true
	}
	b.mu.Unlock()
	return nil
}

// ToolDefs returns the OpenAI tool definitions for all currently discovered MCP tools.
func (b *MCPBridge) ToolDefs() []OpenAIToolDef {
	b.mu.RLock()
	defer b.mu.RUnlock()
	defs := make([]OpenAIToolDef, 0, len(b.order))
	for _, name := range b.order {
		if r, ok := b.routes[name]; ok {
			defs = append(defs, r.Def)
		}
	}
	return defs
}

// Lookup finds the MCPToolRoute for an exposed OpenAI tool name.
func (b *MCPBridge) Lookup(exposedName string) (MCPToolRoute, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	r, ok := b.routes[exposedName]
	return r, ok
}

// CallTool executes an MCP tool via tools/call with JSON arguments and returns (content, isError, err).
func (b *MCPBridge) CallTool(ctx context.Context, route MCPToolRoute, argsJSON string, traceHeaders map[string]string) (string, bool, error) {
	args := map[string]any{}
	if trimmed := strings.TrimSpace(argsJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return fmt.Sprintf("invalid JSON arguments for tool %s: %v", route.RawToolName, err), true, nil
		}
	}
	headers := make(map[string]string, len(route.Headers)+len(traceHeaders))
	for k, v := range route.Headers {
		headers[k] = v
	}
	for k, v := range traceHeaders {
		if v != "" {
			headers[k] = v
		}
	}
	res, err := b.client.CallTool(ctx, route.ServerURL, headers, route.RawToolName, args)
	if err != nil {
		return fmt.Sprintf("MCP tool %s failed: %v", route.RawToolName, err), true, err
	}
	content := res.Content
	if content == "" && len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		content = string(res.StructuredContent)
	}
	return content, res.IsError, nil
}

func (b *MCPBridge) buildHeaders(configured map[string]string, traceHeaders map[string]string) map[string]string {
	out := make(map[string]string, len(configured)+len(traceHeaders)+1)
	hasAuth := false
	for k, v := range configured {
		out[k] = v
		if strings.EqualFold(k, "Authorization") && strings.TrimSpace(v) != "" {
			hasAuth = true
		}
	}
	if !hasAuth && b.authHeader != "" {
		out["Authorization"] = b.authHeader
	}
	for k, v := range traceHeaders {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func isApprovalRequired(cfg *harnesspb.McpServerConfig, serverName, rawName, exposedName string, annotations map[string]any) bool {
	for _, pattern := range cfg.GetApprovalRequiredTools() {
		p := strings.TrimSpace(pattern)
		if p == "" {
			continue
		}
		if p == "*" || p == rawName || p == exposedName ||
			p == serverName+"."+rawName || p == serverName+"/"+rawName || p == serverName+"__"+rawName {
			return true
		}
	}
	if annotations != nil {
		for _, key := range []string{"requireApproval", "requires_approval", "require_approval"} {
			if v, ok := annotations[key].(bool); ok && v {
				return true
			}
		}
	}
	return false
}

func makeSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]bool, len(items))
	for _, it := range items {
		if s := strings.TrimSpace(it); s != "" {
			out[s] = true
		}
	}
	return out
}

func sanitizeToolName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	res := b.String()
	if res == "" {
		return "tool"
	}
	if len(res) > 64 {
		res = res[:64]
	}
	return res
}

func normalizeJSONSchema(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	if _, ok := obj["type"]; !ok {
		obj["type"] = "object"
	}
	if _, ok := obj["properties"]; !ok && obj["type"] == "object" {
		obj["properties"] = map[string]any{}
	}
	reencoded, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return reencoded
}
