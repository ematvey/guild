package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/mcp"
)

const (
	defaultDeferToolsThreshold = 24
	defaultSearchToolsLimit    = 10
	maxSearchToolsLimit        = 25
	maxToolNameLen             = 64
)

// reservedToolNames are native control tools exposed by the harness itself.
// Any MCP tool colliding with one of these names is automatically namespaced.
var reservedToolNames = map[string]bool{
	"ask_user":        true,
	"spawn_subagent":  true,
	"steer_subagent":  true,
	"cancel_subagent": true,
	"search_tools":    true,
	"bash":            true,
	"read_file":       true,
	"write_file":      true,
	"edit_file":       true,
	"list_files":      true,
	"search_files":    true,
	"upload_file":     true,
}

// isEagerMCPServer reports whether tools from serverName stay eagerly loaded
// even when deferred MCP tool loading is active.
func isEagerMCPServer(serverName string) bool {
	switch strings.ToLower(strings.TrimSpace(serverName)) {
	case "guild-tools", "guild-machine":
		return true
	default:
		return false
	}
}

// MCPToolRoute maps an exposed OpenAI tool name back to its upstream MCP server and metadata.
type MCPToolRoute struct {
	ExposedName      string
	RawToolName      string
	ServerName       string
	ServerURL        string
	Headers          map[string]string
	RequiresApproval bool
	Eager            bool
	Def              OpenAIToolDef
}

// MCPBridge discovers and dispatches tools across all configured Streamable HTTP MCP servers.
type MCPBridge struct {
	client         *mcp.Client
	authHeader     string
	deferThreshold int
	logger         *slog.Logger

	mu                sync.RWMutex
	configVersion     uint64
	configs           []*harnesspb.McpServerConfig
	routes            map[string]MCPToolRoute
	order             []string
	eagerOrder        []string
	deferrableOrder   []string
	discoveredServers map[string]bool
	serverTools       map[string][]mcp.Tool
}

// NewMCPBridge constructs an MCPBridge backed by guild's reusable server/pkg/mcp.Client.
// deferThreshold <= 0 disables deferred tool loading.
func NewMCPBridge(authHeader string, deferThreshold int, logger *slog.Logger) *MCPBridge {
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
		client:            client,
		authHeader:        authHeader,
		deferThreshold:    deferThreshold,
		logger:            logger,
		routes:            make(map[string]MCPToolRoute),
		discoveredServers: make(map[string]bool),
		serverTools:       make(map[string][]mcp.Tool),
	}
}

func mcpServerNameAndKey(idx int, cfg *harnesspb.McpServerConfig) (name, key string) {
	name = strings.TrimSpace(cfg.GetName())
	if name == "" {
		name = fmt.Sprintf("mcp_%d", idx+1)
	}
	return name, fmt.Sprintf("%d:%s", idx, name)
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
	b.configVersion++
	b.configs = cloned
	b.routes = make(map[string]MCPToolRoute)
	b.order = nil
	b.eagerOrder = nil
	b.deferrableOrder = nil
	b.discoveredServers = make(map[string]bool, len(cloned))
	b.serverTools = make(map[string][]mcp.Tool, len(cloned))
	b.mu.Unlock()

	if len(cloned) > 0 {
		_ = b.Refresh(ctx, nil)
	}
}

// EnsureDiscovered retries discovery for any configured MCP servers that have not yet succeeded.
func (b *MCPBridge) EnsureDiscovered(ctx context.Context, traceHeaders map[string]string) {
	b.mu.RLock()
	need := false
	for idx, cfg := range b.configs {
		_, key := mcpServerNameAndKey(idx, cfg)
		if !b.discoveredServers[key] {
			need = true
			break
		}
	}
	b.mu.RUnlock()
	if need {
		_ = b.refreshServers(ctx, traceHeaders, true)
	}
}

// Refresh queries tools/list on every configured MCP server and rebuilds the routing table.
func (b *MCPBridge) Refresh(ctx context.Context, traceHeaders map[string]string) error {
	return b.refreshServers(ctx, traceHeaders, false)
}

func (b *MCPBridge) refreshServers(ctx context.Context, traceHeaders map[string]string, onlyUndiscovered bool) error {
	b.mu.RLock()
	cfgVer := b.configVersion
	configs := append([]*harnesspb.McpServerConfig(nil), b.configs...)
	prevDiscovered := make(map[string]bool, len(b.discoveredServers))
	for k, v := range b.discoveredServers {
		prevDiscovered[k] = v
	}
	b.mu.RUnlock()

	newlyDiscovered := make(map[string]bool)
	newlyListed := make(map[string][]mcp.Tool)

	for idx, cfg := range configs {
		serverName, key := mcpServerNameAndKey(idx, cfg)
		if onlyUndiscovered && prevDiscovered[key] {
			continue
		}
		headers := b.buildHeaders(cfg.GetHeaders(), traceHeaders)
		_, tools, err := b.client.ListTools(ctx, cfg.GetUrl(), headers)
		if err != nil {
			b.logger.Warn("failed to list tools from MCP server", "server", serverName, "url", cfg.GetUrl(), "err", err)
			continue
		}
		allowList, denyList := splitToolPolicyPatterns(cfg.GetAllowedTools())
		filtered := make([]mcp.Tool, 0, len(tools))
		for _, t := range tools {
			rawName := strings.TrimSpace(t.Name)
			if rawName == "" {
				continue
			}
			if isToolDenied(denyList, serverName, rawName) {
				continue
			}
			if !isToolAllowed(allowList, serverName, rawName) {
				continue
			}
			t.Name = rawName
			filtered = append(filtered, t)
		}
		newlyDiscovered[key] = true
		newlyListed[key] = filtered
	}

	b.mu.Lock()
	if b.configVersion != cfgVer {
		b.mu.Unlock()
		return nil
	}
	if b.discoveredServers == nil {
		b.discoveredServers = make(map[string]bool, len(b.configs))
	}
	if b.serverTools == nil {
		b.serverTools = make(map[string][]mcp.Tool, len(b.configs))
	}
	for k := range newlyDiscovered {
		b.discoveredServers[k] = true
		b.serverTools[k] = newlyListed[k]
	}

	type discoveredTool struct {
		cfg  *harnesspb.McpServerConfig
		name string
		tool mcp.Tool
	}
	var collected []discoveredTool
	rawCounts := make(map[string]int)
	for idx, cfg := range b.configs {
		serverName, key := mcpServerNameAndKey(idx, cfg)
		for _, t := range b.serverTools[key] {
			collected = append(collected, discoveredTool{
				cfg:  cfg,
				name: serverName,
				tool: t,
			})
			rawCounts[t.Name]++
		}
	}

	routes := make(map[string]MCPToolRoute, len(collected))
	order := make([]string, 0, len(collected))
	eagerOrder := make([]string, 0)
	deferrableOrder := make([]string, 0, len(collected))
	usedNames := make(map[string]bool, len(collected))

	for _, item := range collected {
		rawName := item.tool.Name
		exposed := sanitizeToolName(rawName)
		if rawCounts[rawName] > 1 || reservedToolNames[exposed] || usedNames[exposed] {
			exposed = sanitizeToolName(item.name + "__" + rawName)
		}
		baseExposed := exposed
		for suffix := 2; usedNames[exposed] || reservedToolNames[exposed]; suffix++ {
			suffixStr := fmt.Sprintf("_%d", suffix)
			prefixLen := maxToolNameLen - len(suffixStr)
			if prefixLen < 1 {
				prefixLen = 1
			}
			prefix := baseExposed
			if len(prefix) > prefixLen {
				prefix = prefix[:prefixLen]
			}
			exposed = sanitizeToolName(prefix + suffixStr)
		}
		usedNames[exposed] = true

		eager := isEagerMCPServer(item.name)
		params := normalizeJSONSchema(item.tool.InputSchema)
		route := MCPToolRoute{
			ExposedName:      exposed,
			RawToolName:      rawName,
			ServerName:       item.name,
			ServerURL:        item.cfg.GetUrl(),
			Headers:          b.buildHeaders(item.cfg.GetHeaders(), nil),
			RequiresApproval: isApprovalRequired(item.cfg, item.name, rawName, exposed, item.tool.Annotations),
			Eager:            eager,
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
		if eager {
			eagerOrder = append(eagerOrder, exposed)
		} else {
			deferrableOrder = append(deferrableOrder, exposed)
		}
	}

	b.routes = routes
	b.order = order
	b.eagerOrder = eagerOrder
	b.deferrableOrder = deferrableOrder
	deferActive := b.deferralActiveLocked()
	b.mu.Unlock()

	if deferActive {
		b.logger.Info("deferred MCP tool loading active",
			"eager_tools", len(eagerOrder),
			"deferred_tools", len(deferrableOrder),
			"threshold", b.deferThreshold,
		)
	}
	return nil
}

func (b *MCPBridge) deferralActiveLocked() bool {
	return b.deferThreshold > 0 && len(b.deferrableOrder) > b.deferThreshold
}

// DeferralActive reports whether deferred MCP tool loading is currently active.
func (b *MCPBridge) DeferralActive() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.deferralActiveLocked()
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

// ActiveToolDefs returns the OpenAI tool definitions to expose to the LLM for the current step.
// When deferral is inactive, all discovered MCP tools are returned eagerly.
// When deferral is active, only always-eager server tools (guild-tools, guild-machine) and
// tools explicitly present in activated are returned.
func (b *MCPBridge) ActiveToolDefs(activated map[string]bool) []OpenAIToolDef {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.deferralActiveLocked() {
		defs := make([]OpenAIToolDef, 0, len(b.order))
		for _, name := range b.order {
			if r, ok := b.routes[name]; ok {
				defs = append(defs, r.Def)
			}
		}
		return defs
	}
	defs := make([]OpenAIToolDef, 0, len(b.eagerOrder)+len(activated))
	for _, name := range b.order {
		r, ok := b.routes[name]
		if !ok {
			continue
		}
		if r.Eager || activated[name] {
			defs = append(defs, r.Def)
		}
	}
	return defs
}

// DeferredCatalogPrompt returns a compact catalog index section to append to the system prompt
// when deferral is active, or an empty string when deferral is inactive.
func (b *MCPBridge) DeferredCatalogPrompt() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.deferralActiveLocked() {
		return ""
	}
	counts := make(map[string]int)
	for _, name := range b.deferrableOrder {
		r, ok := b.routes[name]
		if !ok {
			continue
		}
		group := deferredToolGroup(r)
		counts[group]++
	}
	groups := make([]string, 0, len(counts))
	for g := range counts {
		groups = append(groups, g)
	}
	sort.Strings(groups)

	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		parts = append(parts, fmt.Sprintf("%s (%d)", g, counts[g]))
	}
	return fmt.Sprintf(
		"## Deferred Tools (%d available on demand)\nTool groups: %s.\nCall `search_tools` with keywords (e.g. integration name or action) to load matching tool schemas before calling them.",
		len(b.deferrableOrder),
		strings.Join(parts, ", "),
	)
}

func deferredToolGroup(r MCPToolRoute) string {
	if idx := strings.IndexByte(r.ExposedName, '_'); idx > 0 {
		return r.ExposedName[:idx]
	}
	if s := strings.TrimSpace(r.ServerName); s != "" {
		return s
	}
	return r.ExposedName
}

// SearchDeferredTools scores all deferred MCP tools against query and returns up to limit matches
// along with the total number of matching deferred tools.
func (b *MCPBridge) SearchDeferredTools(query string, limit int) ([]MCPToolRoute, int) {
	if limit <= 0 {
		limit = defaultSearchToolsLimit
	}
	if limit > maxSearchToolsLimit {
		limit = maxSearchToolsLimit
	}

	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.deferralActiveLocked() {
		return nil, 0
	}

	trimmed := strings.TrimSpace(query)
	if trimmed == "" || trimmed == "*" {
		total := len(b.deferrableOrder)
		n := limit
		if n > total {
			n = total
		}
		out := make([]MCPToolRoute, 0, n)
		for _, name := range b.deferrableOrder[:n] {
			if r, ok := b.routes[name]; ok {
				out = append(out, r)
			}
		}
		return out, total
	}

	rawQuery := strings.ToLower(trimmed)
	tokens := tokenizeSearchText(rawQuery)

	type scoredRoute struct {
		route MCPToolRoute
		score int
		index int
	}
	matches := make([]scoredRoute, 0)
	for idx, name := range b.deferrableOrder {
		r, ok := b.routes[name]
		if !ok {
			continue
		}
		score := scoreDeferredTool(r, rawQuery, tokens)
		if score > 0 {
			matches = append(matches, scoredRoute{route: r, score: score, index: idx})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].route.ExposedName < matches[j].route.ExposedName
	})

	total := len(matches)
	n := limit
	if n > total {
		n = total
	}
	out := make([]MCPToolRoute, 0, n)
	for _, m := range matches[:n] {
		out = append(out, m.route)
	}
	return out, total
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
	descLower := strings.ToLower(r.Def.Function.Description)
	prefixLower := strings.ToLower(deferredToolGroup(r))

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

// Lookup finds the MCPToolRoute for an exposed OpenAI tool name.
func (b *MCPBridge) Lookup(exposedName string) (MCPToolRoute, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	r, ok := b.routes[exposedName]
	return r, ok
}

const (
	maxMCPToolImages          = 4
	maxMCPImageBase64Bytes    = 7 * 1024 * 1024 // ~5 MiB decoded image payload
	maxTotalHistoryImageBytes = 8 * 1024 * 1024 // cumulative budget well below Gateway's 16 MiB request cap
)

// pruneHistoryImages bounds cumulative base64/URL image payloads across conversation history
// by walking newest-to-oldest, retaining the newest image_url parts that fit within maxBytes
// and replacing older image_url parts with compact text placeholders.
func pruneHistoryImages(messages []ChatMessage, maxBytes int) []ChatMessage {
	if len(messages) == 0 || maxBytes <= 0 {
		out := make([]ChatMessage, len(messages))
		copy(out, messages)
		return out
	}
	out := make([]ChatMessage, len(messages))
	copy(out, messages)
	used := 0
	for i := len(out) - 1; i >= 0; i-- {
		if len(out[i].Parts) == 0 {
			continue
		}
		var clonedParts []ContentPart
		for j := len(out[i].Parts) - 1; j >= 0; j-- {
			p := out[i].Parts[j]
			if p.Type != "image_url" || p.ImageURL == nil || p.ImageURL.URL == "" {
				continue
			}
			sz := len(p.ImageURL.URL)
			if used+sz <= maxBytes {
				used += sz
				continue
			}
			if clonedParts == nil {
				clonedParts = make([]ContentPart, len(out[i].Parts))
				copy(clonedParts, out[i].Parts)
			}
			clonedParts[j] = ContentPart{
				Type: "text",
				Text: "[earlier image omitted to stay within request size limit]",
			}
		}
		if clonedParts != nil {
			out[i].Parts = clonedParts
		}
	}
	return out
}

// MCPToolImage carries a bounded base64-encoded image returned by an MCP tool block.
type MCPToolImage struct {
	ToolName string
	MimeType string
	Data     string
}

func extractMCPToolImages(toolName string, blocks []mcp.ContentBlock) []MCPToolImage {
	if len(blocks) == 0 {
		return nil
	}
	var out []MCPToolImage
	for _, blk := range blocks {
		if len(out) >= maxMCPToolImages {
			break
		}
		if !strings.EqualFold(strings.TrimSpace(blk.Type), "image") {
			continue
		}
		data := strings.Join(strings.Fields(blk.Data), "")
		if len(data) == 0 || len(data) > maxMCPImageBase64Bytes {
			continue
		}
		mime := strings.ToLower(strings.TrimSpace(blk.Mime))
		if mime == "" {
			mime = "image/png"
		}
		if !strings.HasPrefix(mime, "image/") {
			continue
		}
		out = append(out, MCPToolImage{
			ToolName: toolName,
			MimeType: mime,
			Data:     data,
		})
	}
	return out
}

func buildMCPToolImagesMessage(images []MCPToolImage) ChatMessage {
	seenNames := make(map[string]struct{}, len(images))
	var toolNames []string
	for _, img := range images {
		if img.ToolName != "" {
			if _, ok := seenNames[img.ToolName]; !ok {
				seenNames[img.ToolName] = struct{}{}
				toolNames = append(toolNames, img.ToolName)
			}
		}
	}
	label := "Image(s) returned by MCP tool:"
	if len(toolNames) > 0 {
		label = fmt.Sprintf("Image(s) returned by MCP tool %s:", strings.Join(toolNames, ", "))
	}
	parts := make([]ContentPart, 0, 1+len(images))
	parts = append(parts, ContentPart{Type: "text", Text: label})
	for _, img := range images {
		parts = append(parts, ContentPart{
			Type:     "image_url",
			ImageURL: &ImageURLPart{URL: fmt.Sprintf("data:%s;base64,%s", img.MimeType, img.Data)},
		})
	}
	return ChatMessage{
		Role:  "user",
		Parts: parts,
	}
}

// CallTool executes an MCP tool via tools/call with JSON arguments and returns (content, images, isError, err).
func (b *MCPBridge) CallTool(ctx context.Context, route MCPToolRoute, argsJSON string, traceHeaders map[string]string) (string, []MCPToolImage, bool, error) {
	args := map[string]any{}
	if trimmed := strings.TrimSpace(argsJSON); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return fmt.Sprintf("invalid JSON arguments for tool %s: %v", route.RawToolName, err), nil, true, nil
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
		return fmt.Sprintf("MCP tool %s failed: %v", route.RawToolName, err), nil, true, err
	}
	content := res.Content
	if content == "" && len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		content = string(res.StructuredContent)
	}
	images := extractMCPToolImages(route.ExposedName, res.Blocks)
	return content, images, res.IsError, nil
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
		if p == exposedName || matchesToolPattern(p, serverName, rawName) {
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

const denyAllToolAllowlistSentinel = "__guild_deny_all__"

func splitToolPolicyPatterns(items []string) ([]string, []string) {
	if len(items) == 0 {
		return nil, nil
	}
	var allow []string
	var deny []string
	for _, it := range items {
		s := strings.TrimSpace(it)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "!") {
			if pat := strings.TrimSpace(strings.TrimPrefix(s, "!")); pat != "" {
				deny = append(deny, pat)
			}
			continue
		}
		allow = append(allow, s)
	}
	return allow, deny
}

func matchesToolPattern(pat, serverName, rawName string) bool {
	if pat == "" {
		return false
	}
	if pat == "*" ||
		pat == rawName ||
		pat == serverName+"."+rawName ||
		pat == serverName+"/"+rawName ||
		pat == serverName+"__"+rawName ||
		pat == serverName+":"+rawName ||
		pat == serverName+"_"+rawName ||
		pat == serverName+":*" ||
		pat == serverName+"_*" ||
		pat == serverName+"__*" ||
		pat == serverName+".*" ||
		pat == serverName+"/*" {
		return true
	}

	rawSlug, rawTool, isDisambiguated := strings.Cut(rawName, "__")
	if isDisambiguated && (rawSlug == "" || rawTool == "") {
		isDisambiguated = false
	}

	// Match wildcard "<slug>:*" / "<slug>__*" / "<slug>.*" / "<slug>_*" / "<slug>/*"
	// against both "<slug>_<tool>" and disambiguated "<slug>__<tool>" gateway names.
	for _, suffix := range []string{":*", "__*", ".*", "_*", "/*"} {
		if strings.HasSuffix(pat, suffix) {
			slug := strings.TrimSuffix(pat, suffix)
			if slug == "" {
				continue
			}
			if isDisambiguated {
				return slug == rawSlug
			}
			return strings.HasPrefix(rawName, slug+"_")
		}
	}

	// Match explicitly qualified "<slug>__<tool>" / "<slug>.<tool>" / "<slug>:<tool>" / "<slug>/<tool>"
	// against both "<slug>_<tool>" and disambiguated "<slug>__<tool>" gateway names without
	// cross-matching colliding integrations (e.g. docs:list_items vs docs_list__items).
	for _, sep := range []string{"__", ".", ":", "/"} {
		if patSlug, patTool, ok := strings.Cut(pat, sep); ok && patSlug != "" && patTool != "" {
			if isDisambiguated {
				return patSlug == rawSlug && patTool == rawTool
			}
			return patSlug+"_"+patTool == rawName
		}
	}

	// Match un-namespaced or single-underscore pattern (e.g. "list_items" or "docs_list_items").
	if isDisambiguated {
		return pat == rawTool || pat == rawSlug+"_"+rawTool
	}
	if !strings.ContainsAny(pat, ".:/*") {
		if strings.HasSuffix(rawName, "_"+pat) && len(rawName) > len(pat)+1 {
			return true
		}
	}
	return false
}

func isToolDenied(denyPatterns []string, serverName, rawName string) bool {
	for _, pat := range denyPatterns {
		if matchesToolPattern(pat, serverName, rawName) {
			return true
		}
	}
	return false
}

func isToolAllowed(allowPatterns []string, serverName, rawName string) bool {
	if len(allowPatterns) == 0 {
		return true
	}
	for _, pat := range allowPatterns {
		if pat == denyAllToolAllowlistSentinel {
			return false
		}
	}
	for _, pat := range allowPatterns {
		if matchesToolPattern(pat, serverName, rawName) {
			return true
		}
	}
	return false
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
