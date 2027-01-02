package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode"

	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
)

const (
	DefaultDeferToolsThreshold = 24
	defaultSearchToolsLimit    = 10
	maxSearchToolsLimit        = 25
	maxToolNameLen             = 64
)

type ToolPolicy struct {
	Inherited             []ToolPolicy `json:"inherited,omitempty"`
	Mode                  string       `json:"mode,omitempty"`
	Integrations          []string     `json:"integrations,omitempty"`
	ToolAllowlist         []string     `json:"tool_allowlist,omitempty"`
	ToolDenylist          []string     `json:"tool_denylist,omitempty"`
	ApprovalRequiredTools []string     `json:"approval_required_tools,omitempty"`
	DisableMachineTools   bool         `json:"disable_machine_tools,omitempty"`
	DisableAppTools       bool         `json:"disable_app_tools,omitempty"`
	DisableHistoryTools   bool         `json:"disable_history_tools,omitempty"`
	DisableSpaceTools     bool         `json:"disable_space_tools,omitempty"`
}

func (p ToolPolicy) MachineToolsDisabled() bool {
	if p.DisableMachineTools {
		return true
	}
	for _, constraint := range p.Inherited {
		if constraint.MachineToolsDisabled() {
			return true
		}
	}
	return false
}

func (p ToolPolicy) AppToolsDisabled() bool {
	if p.DisableAppTools {
		return true
	}
	for _, constraint := range p.Inherited {
		if constraint.AppToolsDisabled() {
			return true
		}
	}
	return false
}

func (p ToolPolicy) HistoryToolsDisabled() bool {
	if p.DisableHistoryTools {
		return true
	}
	for _, constraint := range p.Inherited {
		if constraint.HistoryToolsDisabled() {
			return true
		}
	}
	return false
}

func (p ToolPolicy) SpaceToolsDisabled() bool {
	if p.DisableSpaceTools {
		return true
	}
	for _, constraint := range p.Inherited {
		if constraint.SpaceToolsDisabled() {
			return true
		}
	}
	return false
}

// IsBuiltinOrchestrationTool reports whether (server, tool) is a built-in Guild
// orchestration tool (tasks, swarms, boards, channels, machine discovery) that
// remains available under third-party MCP integration selection modes
// ("selected" / "allowlist") unless explicitly denied in ToolDenylist or
// restricted by ToolAllowlist.
func IsBuiltinOrchestrationTool(server, tool string) bool {
	if server != "" && server != "guild-tools" {
		return false
	}
	switch tool {
	case "list_machines", "list_swarms", "list_boards", "channel_read_messages", "channel_post_message", "task_comment_post":
		return true
	}
	return strings.HasPrefix(tool, "channel_task_") ||
		strings.HasPrefix(tool, "channel_tasks_") ||
		strings.HasPrefix(tool, "swarm_") ||
		strings.HasPrefix(tool, "task_swarm_") ||
		strings.HasPrefix(tool, "channel_board_")
}

func (p ToolPolicy) Allows(server, tool string) bool {
	for _, constraint := range p.Inherited {
		if !constraint.Allows(server, tool) {
			return false
		}
	}
	if p.DisableMachineTools && strings.HasPrefix(server, "guild-machine") {
		return false
	}
	if p.DisableAppTools && server == "guild-tools" && strings.HasPrefix(tool, "app_") {
		return false
	}
	if p.DisableHistoryTools && server == "guild-tools" && (tool == "thread_history" || tool == "thread_search" || tool == "recent_threads") {
		return false
	}
	if p.DisableSpaceTools && server == "guild-tools" && (tool == "spaces_list" || tool == "spaces_search" || tool == "space_list_documents" || tool == "space_read_document" || tool == "space_create_document" || tool == "space_update_document") {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "none" || gateway.ToolDeniedByDenylist(p.ToolDenylist, server, tool) {
		return false
	}
	var allow []string
	for _, pattern := range p.ToolAllowlist {
		pattern = strings.TrimSpace(pattern)
		if deny, ok := strings.CutPrefix(pattern, "!"); ok {
			if matchesPolicy(deny, server, tool) {
				return false
			}
		} else if pattern != "" {
			allow = append(allow, pattern)
		}
	}
	if !gateway.ToolAllowedByAllowlist(allow, server, tool) {
		return false
	}
	var listed, configured bool
	for _, item := range p.Integrations {
		item = strings.TrimSpace(item)
		if item != "" {
			configured = true
			listed = listed || item == server || item == "*" ||
				(strings.HasSuffix(item, "*") && matchesPolicy(item, server, tool))
		}
	}
	switch mode {
	case "denylist":
		return !listed
	case "allowlist", "selected":
		if IsBuiltinOrchestrationTool(server, tool) {
			return true
		}
		return listed
	case "", "all", "all_allowed":
		return !configured || listed || IsBuiltinOrchestrationTool(server, tool)
	default:
		return false
	}
}

func (p ToolPolicy) RequiresApproval(server, tool string) bool {
	for _, constraint := range p.Inherited {
		if constraint.RequiresApproval(server, tool) {
			return true
		}
	}
	for _, pattern := range p.ApprovalRequiredTools {
		if matchesPolicy(pattern, server, tool) {
			return true
		}
	}
	return false
}

func matchesPolicy(pattern, server, tool string) bool {
	return gateway.ToolAllowedByAllowlist([]string{pattern}, server, tool) ||
		gateway.ToolDeniedByDenylist([]string{pattern}, server, tool)
}

type MCPToolRoute struct {
	Personal          bool    `json:"personal,omitempty"`
	ExposedName       string  `json:"name"`
	RawToolName       string  `json:"raw_name"`
	ServerName        string  `json:"server"`
	GatewayName       string  `json:"gateway_name"`
	IntegrationScoped bool    `json:"integration_scoped,omitempty"`
	Def               ToolDef `json:"definition"`
	RequiresApproval  bool    `json:"requires_approval"`
	Eager             bool    `json:"eager"`
	Class             string  `json:"class,omitempty"`
}

// ToolCatalog is a serializable, caller-scoped discovery result. Rediscover when
// a turn's identity or profile changes.
type ToolCatalog struct {
	Routes   []MCPToolRoute
	Deferred bool
}

type MCPBridge struct {
	personalEndpoint string
	personalKey      string
	endpoint         string
	client           *mcp.Client
	deferThreshold   int
}

func NewMCPBridge(baseURL string, client *http.Client, deferThreshold int) *MCPBridge {
	if deferThreshold == 0 {
		deferThreshold = DefaultDeferToolsThreshold
	}
	deferThreshold = max(0, deferThreshold)
	policy := mcp.URLPolicy{AllowPrivate: true}
	mcpClient := mcp.NewClient(policy)
	if client == nil {
		client = mcpClient.HTTPClient
	}
	mcpClient.HTTPClient = gatewayHTTPClient(client)
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasSuffix(endpoint, "/mcp") {
		endpoint += "/mcp"
	}
	return &MCPBridge{endpoint: endpoint, client: mcpClient, deferThreshold: deferThreshold}
}

// WithPersonalMCP enables the Guild server's member-scoped MCP callback.
func (b *MCPBridge) WithPersonalMCP(endpoint, key string) *MCPBridge {
	b.personalEndpoint, b.personalKey = endpoint, key
	return b
}

func (b *MCPBridge) personalHeaders(auth CallerAuth, traceparent string) map[string]string {
	headers := map[string]string{
		"X-Guild-Internal-Key": b.personalKey,
		"X-Guild-Org-ID":       auth.OrgID,
		"X-Guild-User-ID":      auth.UserID,
		"X-Guild-Chat-ID":      auth.ChatID,
		"X-Guild-Run-ID":       auth.RunID,
	}
	if traceparent != "" {
		headers["Traceparent"] = traceparent
	}
	return headers
}

func mcpHeaders(auth CallerAuth, traceparent string) map[string]string {
	h := make(http.Header)
	auth.stamp(h, traceparent)
	headers := make(map[string]string, len(h))
	for key, values := range h {
		headers[key] = values[0]
	}
	return headers
}

func (b *MCPBridge) Discover(ctx context.Context, auth CallerAuth, policy ToolPolicy, traceparent string, reserved ...string) (ToolCatalog, error) {
	if strings.EqualFold(strings.TrimSpace(policy.Mode), "none") {
		return ToolCatalog{}, nil
	}
	_, tools, err := b.client.ListTools(ctx, b.endpoint, mcpHeaders(auth, traceparent))
	if err != nil {
		return ToolCatalog{}, classifyMCPError(err)
	}
	var personal []mcp.Tool
	if b.personalEndpoint != "" && !auth.IsBot && !auth.Unattended {
		_, personal, err = b.client.ListTools(ctx, b.personalEndpoint, b.personalHeaders(auth, traceparent))
		if err != nil {
			return ToolCatalog{}, classifyMCPError(err)
		}
	}
	return buildCombinedToolCatalog(tools, personal, policy, b.deferThreshold, reserved...), nil
}

func buildCombinedToolCatalog(gatewayTools, personalTools []mcp.Tool, policy ToolPolicy, threshold int, reserved ...string) ToolCatalog {
	type sourcedTool struct {
		mcp.Tool
		personal bool
	}
	var tools []sourcedTool
	for _, tool := range gatewayTools {
		tools = append(tools, sourcedTool{Tool: tool})
	}
	for _, tool := range personalTools {
		tools = append(tools, sourcedTool{Tool: tool, personal: true})
	}
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	var catalog ToolCatalog
	used := map[string]bool{
		"search_tools": true, "call_tool": true, "ask_user": true, "spawn_subagent": true,
		"steer_subagent": true, "cancel_subagent": true, "exec": true, "read": true,
		"write": true, "edit": true, "upload_file": true, "stage_attachment": true,
	}
	for _, name := range reserved {
		used[name] = true
	}
	deferred := 0
	type toolKey struct {
		name     string
		personal bool
	}
	seen := make(map[toolKey]bool)
	for _, tool := range tools {
		key := toolKey{tool.Name, tool.personal}
		if tool.Name == "" || seen[key] {
			continue
		}
		seen[key] = true
		server, raw := gatewayToolParts(tool.Tool)
		_, integrationScoped := tool.Annotations["guildIntegration"].(string)
		_, rawAnnotated := tool.Annotations["guildTool"].(string)
		if !policy.Allows(server, raw) {
			continue
		}
		name := sanitizeToolName(tool.Name)
		if used[name] {
			source := "guild-gateway"
			if tool.personal {
				source = "personal"
			}
			name = sanitizeToolName(source + "__" + tool.Name)
		}
		base := name
		for i := 2; used[name]; i++ {
			suffix := fmt.Sprintf("_%d", i)
			name = base[:min(len(base), maxToolNameLen-len(suffix))] + suffix
		}
		used[name] = true
		eager := !tool.personal && (server == "guild-tools" || server == "guild-machine")
		if !eager {
			deferred++
		}
		requiresApproval := policy.RequiresApproval(server, raw)
		for _, annotation := range []string{"guildAlwaysAsk", "always_ask", "requireApproval", "requires_approval", "require_approval"} {
			value, _ := tool.Annotations[annotation].(bool)
			requiresApproval = requiresApproval || value
		}
		class, _ := tool.Annotations["guildClass"].(string)
		schema := tool.InputSchema
		if len(schema) == 0 {
			schema = normalizeJSONSchema(schema)
		}
		catalog.Routes = append(catalog.Routes, MCPToolRoute{
			ExposedName: name, RawToolName: raw, ServerName: server, GatewayName: tool.Name,
			Eager: eager, RequiresApproval: requiresApproval, Class: class,
			Personal: tool.personal, IntegrationScoped: !tool.personal && integrationScoped && rawAnnotated,
			Def: ToolDef{Name: name, Description: tool.Description, InputSchema: schema},
		})
	}
	catalog.Deferred = threshold > 0 && deferred > threshold
	return catalog
}

func gatewayToolParts(tool mcp.Tool) (string, string) {
	server, _ := tool.Annotations["guildIntegration"].(string)
	raw, _ := tool.Annotations["guildTool"].(string)
	if server != "" && raw != "" {
		return server, raw
	}
	if server, raw, ok := strings.Cut(tool.Name, "__"); ok && server != "" && raw != "" {
		return server, raw
	}
	if server, raw, ok := strings.Cut(tool.Name, "/"); ok && server != "" && raw != "" {
		return server, raw
	}
	if server, raw, ok := strings.Cut(tool.Name, "_"); ok && server != "" && raw != "" {
		return server, raw
	}
	return "guild-gateway", tool.Name
}

func (c ToolCatalog) ToolDefs() []ToolDef {
	var out []ToolDef
	for _, route := range c.Routes {
		if !c.Deferred || route.Eager {
			out = append(out, route.Def)
		}
	}
	if c.Deferred {
		out = append(out,
			ToolDef{Name: "search_tools", Description: "Search deferred tools and get their argument schemas. Use '*' to list tools.", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":25}},"required":["query"]}`)},
			ToolDef{Name: "call_tool", Description: "Call a tool by its exact name from search_tools and supply its arguments.", InputSchema: json.RawMessage(`{"type":"object","properties":{"tool":{"type":"string","minLength":1},"arguments":{"type":"object"}},"required":["tool"]}`)},
		)
	}
	return out
}

func (c ToolCatalog) DeferredCatalogPrompt() string {
	if !c.Deferred {
		return ""
	}
	counts := make(map[string]int)
	for _, route := range c.Routes {
		if !route.Eager {
			counts[route.ServerName]++
		}
	}
	groups := make([]string, 0, len(counts))
	for group, count := range counts {
		groups = append(groups, fmt.Sprintf("%s (%d)", group, count))
	}
	sort.Strings(groups)
	return "## Deferred Tools\nTool groups: " + strings.Join(groups, ", ") + ". Use search_tools to discover schemas, then call_tool to execute."
}

func (c ToolCatalog) SearchDeferredTools(query string, limit int) ([]MCPToolRoute, int) {
	if !c.Deferred {
		return nil, 0
	}
	if limit <= 0 {
		limit = defaultSearchToolsLimit
	}
	limit = min(limit, maxSearchToolsLimit)
	query = strings.ToLower(strings.TrimSpace(query))
	tokens := tokenizeSearchText(query)
	type match struct {
		route MCPToolRoute
		score int
	}
	var matches []match
	for _, route := range c.Routes {
		if route.Eager {
			continue
		}
		score := 1
		if query != "" && query != "*" {
			score = scoreDeferredTool(route, query, tokens)
		}
		if score > 0 {
			matches = append(matches, match{route, score})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].route.ExposedName < matches[j].route.ExposedName
	})
	n := min(limit, len(matches))
	out := make([]MCPToolRoute, 0, n)
	for _, match := range matches[:n] {
		out = append(out, match.route)
	}
	return out, len(matches)
}

type PreparedToolCall struct {
	Route     MCPToolRoute
	Arguments map[string]any
	Immediate *ToolResult
}

type ToolResult struct {
	Content     string
	Attachments []AttachmentRef
	IsError     bool
}

// Prepare resolves deferred wrappers before approval policy sees the call. The
// returned arguments and raw route are the ones passed to the executor.
func (c ToolCatalog) Prepare(call ToolCall) (PreparedToolCall, error) {
	if call.Name == "search_tools" {
		var search struct {
			Query string
			Limit int
		}
		raw := call.Arguments
		if strings.TrimSpace(raw) == "" {
			raw = "{}"
		}
		if err := json.Unmarshal([]byte(raw), &search); err != nil {
			return PreparedToolCall{}, &PermanentError{err}
		}
		matches, total := c.SearchDeferredTools(search.Query, search.Limit)
		type item struct {
			Name        string          `json:"name"`
			Server      string          `json:"server"`
			Description string          `json:"description,omitempty"`
			InputSchema json.RawMessage `json:"input_schema"`
		}
		items := make([]item, 0, len(matches))
		for _, r := range matches {
			description := truncateRunes(strings.Join(strings.Fields(r.Def.Description), " "), 160)
			items = append(items, item{r.ExposedName, r.ServerName, description, r.Def.InputSchema})
		}
		note := "Pass the exact tool name and arguments to call_tool."
		if !c.Deferred {
			note = "All MCP tools are already eagerly loaded."
		} else if len(items) == 0 {
			note = "No matching deferred tools found. Try different keywords or '*' to list available tools."
		}
		payload, _ := json.Marshal(wireObject{"query": strings.TrimSpace(search.Query), "loaded_count": len(items), "total_matches": total, "tools": items, "note": note})
		return PreparedToolCall{Immediate: &ToolResult{Content: string(payload)}}, nil
	}
	name, raw := call.Name, call.Arguments
	if name == "call_tool" {
		var wrapper struct {
			Tool      string
			Arguments json.RawMessage
		}
		if err := json.Unmarshal([]byte(raw), &wrapper); err != nil {
			return PreparedToolCall{}, &PermanentError{fmt.Errorf("invalid call_tool arguments: %w", err)}
		}
		name, raw = strings.TrimSpace(wrapper.Tool), string(wrapper.Arguments)
	}
	for _, route := range c.Routes {
		if route.ExposedName != name {
			continue
		}
		args, err := decodeToolArguments(raw)
		if err == nil {
			err = validateJSONSchema(route.Def.InputSchema, args)
		}
		if err != nil {
			return PreparedToolCall{}, &PermanentError{fmt.Errorf("invalid arguments for %q: %w", name, err)}
		}
		return PreparedToolCall{Route: route, Arguments: args}, nil
	}
	return PreparedToolCall{}, &PermanentError{fmt.Errorf("unknown MCP tool %q; use search_tools for deferred tools", name)}
}

func decodeToolArguments(raw string) (map[string]any, error) {
	args := make(map[string]any)
	if raw = strings.TrimSpace(raw); raw == "" || raw == "null" {
		return args, nil
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, fmt.Errorf("expected a JSON object: %w", err)
	}
	return args, nil
}

// ToolDispatcher is the execution boundary after the caller has resolved policy
// and any durable approval. StageAttachment stores tool media before returning refs.
type ToolDispatcher interface {
	Execute(context.Context, PreparedToolCall, CallerAuth, ToolExecutionOptions) (ToolResult, error)
}

type ToolExecutionOptions struct {
	Approved        bool
	Traceparent     string
	StageAttachment func(context.Context, mcp.ContentBlock) (AttachmentRef, error)
}

func (b *MCPBridge) Execute(ctx context.Context, call PreparedToolCall, auth CallerAuth, opts ToolExecutionOptions) (ToolResult, error) {
	if call.Immediate != nil {
		return *call.Immediate, nil
	}
	route := call.Route
	if route.GatewayName == "" {
		return ToolResult{}, &PermanentError{errors.New("MCP call has no resolved route")}
	}
	if route.RequiresApproval && !opts.Approved {
		return ToolResult{}, &PermanentError{errors.New("MCP tool requires approval")}
	}
	endpoint, name := b.endpoint, route.GatewayName
	headers := mcpHeaders(auth, opts.Traceparent)
	if route.Personal {
		if auth.IsBot || auth.Unattended || b.personalEndpoint == "" {
			return ToolResult{}, &PermanentError{errors.New("personal MCP is unavailable")}
		}
		endpoint, headers = b.personalEndpoint, b.personalHeaders(auth, opts.Traceparent)
	} else if route.IntegrationScoped {
		// Pin the discovered integration even if the global advertised name changes.
		endpoint, name = endpoint+"/"+url.PathEscape(route.ServerName), route.RawToolName
	}
	result, err := b.client.CallTool(ctx, endpoint, headers, name, call.Arguments)
	if err != nil {
		return ToolResult{}, classifyMCPError(err)
	}
	out := ToolResult{Content: result.Content, IsError: result.IsError}
	if !result.IsError && opts.StageAttachment != nil {
		for _, block := range result.Blocks {
			if len(out.Attachments) >= 4 {
				break
			}
			if !strings.EqualFold(strings.TrimSpace(block.Type), "image") || len(block.Data) > 7<<20 {
				continue
			}
			block.Data = strings.Join(strings.Fields(block.Data), "")
			block.Mime = strings.ToLower(strings.TrimSpace(block.Mime))
			if block.Mime == "" {
				block.Mime = "image/png"
			}
			if block.Data == "" || !strings.HasPrefix(block.Mime, "image/") {
				continue
			}
			ref, err := opts.StageAttachment(ctx, block)
			if err != nil {
				// Tool side effects may already have happened.
				return out, &PermanentError{fmt.Errorf("stage MCP result attachment: %w", err)}
			}
			out.Attachments = append(out.Attachments, ref)
		}
	}
	return out, nil
}

func classifyMCPError(err error) error {
	var status *mcp.HTTPStatusError
	if errors.As(err, &status) {
		switch status.StatusCode {
		case 429, 500, 502, 503, 504:
			return err
		default:
			return &PermanentError{err}
		}
	}
	return classifyLLMError(err)
}

func tokenizeSearchText(s string) []string {
	parts := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(parts) <= 1 {
		return parts
	}
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func tokenSet(s string) map[string]bool {
	parts := tokenizeSearchText(s)
	set := make(map[string]bool, len(parts))
	for _, p := range parts {
		set[p] = true
	}
	return set
}

func scoreDeferredTool(r MCPToolRoute, rawQuery string, tokens []string) int {
	exposedLower := strings.ToLower(r.ExposedName)
	rawLower := strings.ToLower(r.RawToolName)
	serverLower := strings.ToLower(r.ServerName)
	descLower := strings.ToLower(r.Def.Description)
	prefixLower := strings.ToLower(r.ServerName)

	score := 0
	if exposedLower == rawQuery {
		score += 200
	} else if prefixLower == rawQuery {
		score += 150
	} else if strings.HasPrefix(exposedLower, rawQuery) {
		score += 100
	} else if strings.Contains(exposedLower, rawQuery) {
		score += 60
	}

	if rawLower == rawQuery {
		score += 180
	} else if strings.HasPrefix(rawLower, rawQuery) {
		score += 90
	} else if strings.Contains(rawLower, rawQuery) {
		score += 45
	}

	if serverLower == rawQuery {
		score += 120
	} else if strings.HasPrefix(serverLower, rawQuery) {
		score += 70
	} else if strings.Contains(serverLower, rawQuery) {
		score += 40
	}

	if len(tokens) == 0 {
		if strings.Contains(descLower, rawQuery) {
			score += 10
		}
		return score
	}

	exposedTokens := tokenSet(exposedLower)
	rawTokens := tokenSet(rawLower)
	serverTokens := tokenSet(serverLower)
	descTokens := tokenSet(descLower)

	matchedTokens := 0
	for _, tok := range tokens {
		tokScore := 0
		switch {
		case exposedTokens[tok]:
			tokScore += 40
		case strings.Contains(exposedLower, tok):
			tokScore += 25
		}
		switch {
		case rawTokens[tok]:
			tokScore += 30
		case strings.Contains(rawLower, tok):
			tokScore += 15
		}
		switch {
		case serverTokens[tok]:
			tokScore += 35
		case strings.Contains(serverLower, tok):
			tokScore += 15
		}
		switch {
		case descTokens[tok]:
			tokScore += 12
		case strings.Contains(descLower, tok):
			tokScore += 6
		}
		if tokScore > 0 {
			matchedTokens++
			score += tokScore
		}
	}

	if len(tokens) > 1 && matchedTokens == len(tokens) {
		score += 50
	}
	return score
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
	if len(res) > maxToolNameLen {
		res = res[:maxToolNameLen]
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
