package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	generatedGuildSkillName    = "guild"
	generatedGuildSkillURI     = "skill://guild/SKILL.md"
	registrySkillPrefix        = "skill://registry/"
	guildToolsInternalPath     = "/internal/mcp/guild-tools"
	guildSkillsInternalPath    = "/internal/mcp/skills"
	guildSkillFileInternalPath = "/internal/mcp/skills/file"
	serverInfoMetaKey          = "io.modelcontextprotocol/serverInfo"
	mcpProtocolVersion20260728 = "2026-07-28"
	mcpProtocolVersionLegacy   = "2025-03-26"
	mcpMetaProtocolVersionKey  = "io.modelcontextprotocol/protocolVersion"
	skillsListPageSize         = 50
)

type skillResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

type skillEntry struct {
	URI         string         `json:"uri"`
	Frontmatter map[string]any `json:"frontmatter"`
	Resources   any            `json:"resources"`

	slug string
	name string
}

type guildToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Annotations map[string]any  `json:"annotations,omitempty"`
}

type guildCatalogEntry struct {
	advertisedName string
	rawName        string
	tool           guildToolDef
}

type guildRegistryFile struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

type guildRegistrySkill struct {
	Slug        string              `json:"slug"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Frontmatter map[string]any      `json:"frontmatter"`
	Files       []guildRegistryFile `json:"files"`
}

type guildRegistryListing struct {
	Skills []guildRegistrySkill `json:"skills"`
}

type generatedFile struct {
	URI      string
	MimeType string
	Content  []byte
}

type generatedSkill struct {
	entry skillEntry
	files map[string]generatedFile
	order []string
}

var errSkillResourceNotFound = errors.New("skill resource not found")

func isHostedActorCaller(caller *CallerIdentity, via string) bool {
	if via == "actor_mcp" {
		return true
	}
	if caller == nil {
		return false
	}
	return caller.ActorUID != "" || caller.internalRunID != ""
}

func isExternalMCPCaller(caller *CallerIdentity, via string) bool {
	return via == "mcp" && !isHostedActorCaller(caller, via)
}

func (r *MCPRouter) setGuildServer(baseURL, internalKey string) {
	r.guildServerURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	r.guildInternalKey = strings.TrimSpace(internalKey)
	if r.guildHTTPClient == nil {
		r.guildHTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
}

func (r *MCPRouter) setServerMetadata(version, publicOrigin string) {
	r.version = strings.TrimSpace(version)
	if r.version == "" {
		r.version = "dev"
	}
	r.publicOrigin = strings.TrimRight(strings.TrimSpace(publicOrigin), "/")
}

func (r *MCPRouter) guildServerConfigErr() error {
	if r == nil || strings.TrimSpace(r.guildServerURL) == "" {
		return errors.New("guild server internal URL is not configured")
	}
	if strings.TrimSpace(r.guildInternalKey) == "" {
		return errors.New("guild server internal key is not configured")
	}
	return nil
}

func (r *MCPRouter) guildServerConfigured() bool {
	return r.guildServerConfigErr() == nil
}

type guildBackendLogKey struct{}

type guildBackendLogState struct {
	once sync.Once
}

func withGuildBackendLog(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(guildBackendLogKey{}).(*guildBackendLogState); ok {
		return ctx
	}
	return context.WithValue(ctx, guildBackendLogKey{}, &guildBackendLogState{})
}

func (r *MCPRouter) logGuildBackendFailure(ctx context.Context, operation string, err error) {
	if err == nil {
		return
	}
	emit := func() {
		slog.Warn("guild server unavailable; serving degraded MCP response", "operation", operation, "err", err)
	}
	if ctx != nil {
		if state, ok := ctx.Value(guildBackendLogKey{}).(*guildBackendLogState); ok {
			state.once.Do(emit)
			return
		}
	}
	emit()
}

func mcpSupportedProtocolVersions() []string {
	return []string{mcpProtocolVersion20260728, mcpProtocolVersionLegacy}
}

func isSupportedMCPProtocolVersion(version string) bool {
	for _, supported := range mcpSupportedProtocolVersions() {
		if version == supported {
			return true
		}
	}
	return false
}

type mcpRequestMeta struct {
	versionSeen       bool
	versionValid      bool
	version           string
	capsSeen          bool
	capsValid         bool
	hasModernReserved bool
}

func parseMCPRequestMeta(params json.RawMessage) mcpRequestMeta {
	var meta mcpRequestMeta
	if len(params) == 0 {
		return meta
	}
	var envelope struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(params, &envelope); err != nil || envelope.Meta == nil {
		return meta
	}
	for key := range envelope.Meta {
		if strings.HasPrefix(key, "io.modelcontextprotocol/") {
			meta.hasModernReserved = true
		}
	}
	if raw, ok := envelope.Meta[mcpMetaProtocolVersionKey]; ok {
		meta.versionSeen = true
		var version string
		if err := json.Unmarshal(raw, &version); err == nil {
			meta.versionValid = true
			meta.version = version
		}
	}
	if raw, ok := envelope.Meta["io.modelcontextprotocol/clientCapabilities"]; ok {
		meta.capsSeen = true
		var caps map[string]any
		if err := json.Unmarshal(raw, &caps); err == nil && caps != nil {
			meta.capsValid = true
		}
	}
	return meta
}

func mcpHeaderValue(r *http.Request, name string) (value string, present, single bool) {
	values := r.Header.Values(name)
	if len(values) == 0 {
		return "", false, true
	}
	if len(values) > 1 {
		return "", true, false
	}
	return values[0], true, true
}

func isValidMCPHeaderValue(value string) bool {
	if value == "" || strings.Trim(value, " \t") != value {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == '\t' || (b >= 0x20 && b <= 0x7e) {
			continue
		}
		return false
	}
	return true
}

func decodeMCPHeaderValue(value string) (string, bool) {
	if !isValidMCPHeaderValue(value) {
		return "", false
	}
	const (
		base64Prefix = "=?base64?"
		base64Suffix = "?="
	)
	if !strings.HasPrefix(value, base64Prefix) {
		return value, true
	}
	if !strings.HasSuffix(value, base64Suffix) || len(value) < len(base64Prefix)+len(base64Suffix) {
		return "", false
	}
	payload := value[len(base64Prefix) : len(value)-len(base64Suffix)]
	if payload == "" {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			return "", false
		}
	}
	return string(decoded), true
}

func mcpMethodRequiresName(method string) bool {
	switch method {
	case "tools/call", "resources/read", "prompts/get":
		return true
	default:
		return false
	}
}

func extractMCPMethodName(method string, params json.RawMessage) (string, bool) {
	if len(params) == 0 {
		return "", false
	}
	var p struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return "", false
	}
	switch method {
	case "tools/call", "prompts/get":
		if p.Name == "" {
			return "", false
		}
		return p.Name, true
	case "resources/read":
		if p.URI == "" {
			return "", false
		}
		return p.URI, true
	default:
		return "", false
	}
}

func isModernOnlyMCPMethod(method string) bool {
	switch method {
	case "server/discover", "skills/list", "skills/get":
		return true
	default:
		return false
	}
}

func writeMCPHeaderMismatch(w http.ResponseWriter, id json.RawMessage, message string) {
	writeRPCErrorWithStatus(w, http.StatusBadRequest, id, -32020, "Header mismatch: "+message, nil)
}

func validateMCPProtocolRequest(w http.ResponseWriter, r *http.Request, id json.RawMessage, method string, params json.RawMessage) (modern, ok bool) {
	headerVersion, headerPresent, headerSingle := mcpHeaderValue(r, "MCP-Protocol-Version")
	if headerPresent && (!headerSingle || !isValidMCPHeaderValue(headerVersion)) {
		writeMCPHeaderMismatch(w, id, "MCP-Protocol-Version header is malformed")
		return false, false
	}
	meta := parseMCPRequestMeta(params)

	if headerPresent && meta.versionSeen && meta.versionValid && headerVersion != meta.version {
		writeMCPHeaderMismatch(w, id, fmt.Sprintf("MCP-Protocol-Version header value %q does not match request _meta protocolVersion %q", headerVersion, meta.version))
		return false, false
	}

	requested := ""
	if meta.versionValid && meta.version != "" {
		requested = meta.version
	} else if headerPresent && headerVersion != "" {
		requested = headerVersion
	}
	if requested != "" && !isSupportedMCPProtocolVersion(requested) {
		writeRPCErrorWithStatus(w, http.StatusBadRequest, id, -32022, "Unsupported protocol version", map[string]any{
			"requested": requested,
			"supported": mcpSupportedProtocolVersions(),
		})
		return false, false
	}

	if headerPresent && headerVersion == mcpProtocolVersionLegacy &&
		(!meta.versionSeen || (meta.versionValid && meta.version == mcpProtocolVersionLegacy)) {
		return false, true
	}
	if method == "initialize" &&
		!(headerPresent && headerVersion == mcpProtocolVersion20260728) &&
		!(meta.versionValid && meta.version == mcpProtocolVersion20260728) &&
		!(meta.versionSeen && !meta.versionValid) {
		return false, true
	}

	modern = headerVersion == mcpProtocolVersion20260728 ||
		(meta.versionValid && meta.version == mcpProtocolVersion20260728) ||
		(meta.versionSeen && !meta.versionValid) ||
		(!meta.versionSeen && meta.hasModernReserved) ||
		isModernOnlyMCPMethod(method)
	if !modern {
		if _, methodPresent, _ := mcpHeaderValue(r, "Mcp-Method"); methodPresent {
			modern = true
		}
		if _, namePresent, _ := mcpHeaderValue(r, "Mcp-Name"); namePresent {
			modern = true
		}
	}
	if !modern {
		return false, true
	}

	if !meta.versionSeen || !meta.versionValid || meta.version != mcpProtocolVersion20260728 {
		writeRPCErrorWithStatus(w, http.StatusBadRequest, id, -32602,
			"Invalid params: missing or invalid _meta io.modelcontextprotocol/protocolVersion", nil)
		return true, false
	}
	if !meta.capsSeen || !meta.capsValid {
		writeRPCErrorWithStatus(w, http.StatusBadRequest, id, -32602,
			"Invalid params: missing or invalid _meta io.modelcontextprotocol/clientCapabilities", nil)
		return true, false
	}
	if !headerPresent || headerVersion == "" {
		writeMCPHeaderMismatch(w, id, "MCP-Protocol-Version header is required")
		return true, false
	}
	if headerVersion != meta.version {
		writeMCPHeaderMismatch(w, id, fmt.Sprintf("MCP-Protocol-Version header value %q does not match request _meta protocolVersion %q", headerVersion, meta.version))
		return true, false
	}

	methodHeader, methodPresent, methodSingle := mcpHeaderValue(r, "Mcp-Method")
	if !methodPresent {
		writeMCPHeaderMismatch(w, id, "Mcp-Method header is required")
		return true, false
	}
	if !methodSingle || !isValidMCPHeaderValue(methodHeader) {
		writeMCPHeaderMismatch(w, id, "Mcp-Method header is malformed")
		return true, false
	}
	if methodHeader != method {
		writeMCPHeaderMismatch(w, id, fmt.Sprintf("Mcp-Method header value %q does not match request method %q", methodHeader, method))
		return true, false
	}

	if mcpMethodRequiresName(method) {
		nameHeader, namePresent, nameSingle := mcpHeaderValue(r, "Mcp-Name")
		if !namePresent {
			writeMCPHeaderMismatch(w, id, "Mcp-Name header is required for "+method)
			return true, false
		}
		if !nameSingle {
			writeMCPHeaderMismatch(w, id, "Mcp-Name header is malformed")
			return true, false
		}
		decodedName, valid := decodeMCPHeaderValue(nameHeader)
		if !valid {
			writeMCPHeaderMismatch(w, id, "Mcp-Name header is malformed")
			return true, false
		}
		bodyName, hasBodyName := extractMCPMethodName(method, params)
		if !hasBodyName || decodedName != bodyName {
			writeMCPHeaderMismatch(w, id, fmt.Sprintf("Mcp-Name header value %q does not match request body value %q", decodedName, bodyName))
			return true, false
		}
	}

	return true, true
}

func (r *MCPRouter) guildHTTP() *http.Client {
	if r.guildHTTPClient != nil {
		return r.guildHTTPClient
	}
	return http.DefaultClient
}

func serverInfoMeta(info map[string]any) map[string]any {
	return map[string]any{serverInfoMetaKey: info}
}

func advertisedDomainLabels(entries []advertisedToolEntry) []string {
	seen := map[string]struct{}{}
	for _, e := range entries {
		label := strings.TrimSpace(e.integration.Label)
		if label == "" {
			label = strings.TrimSpace(e.integration.Name)
		}
		if label != "" {
			seen[label] = struct{}{}
		}
	}
	labels := make([]string, 0, len(seen))
	for label := range seen {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	return labels
}

func (r *MCPRouter) connectedDomainLabels(ctx context.Context, caller *CallerIdentity, onlySlug, via string) []string {
	entries, err := r.advertisedToolsForCallerCached(ctx, caller, onlySlug, isExternalMCPCaller(caller, via))
	if err != nil {
		return nil
	}
	return advertisedDomainLabels(entries)
}

func (r *MCPRouter) integrationDomainLabel(ctx context.Context, caller *CallerIdentity, slug string) string {
	if r == nil || r.store == nil || caller == nil {
		return slug
	}
	it, err := r.store.CachedIntegration(ctx, caller.OrgID, slug)
	if err == nil && it != nil {
		if label := strings.TrimSpace(it.Label); label != "" {
			return label
		}
		if name := strings.TrimSpace(it.Name); name != "" {
			return name
		}
	}
	return slug
}

func guildServerDescription(orgName string, labels []string) string {
	description := "Unified MCP gateway"
	if orgName != "" {
		description += " for " + orgName
	}
	if len(labels) > 0 {
		description += " with connected tools including " + strings.Join(labels, ", ")
	}
	description += ". Provides Guild workspace tools, connected integration domains, and Org Skills."
	return description
}

func guildSkillDescription(orgName string, labels []string) string {
	description := "Guild unified MCP gateway"
	if orgName != "" {
		description += " for " + orgName
	}
	description += ". Provides Guild workspace tools and connected integrations"
	if len(labels) > 0 {
		description += ": " + strings.Join(labels, ", ")
	}
	description += "."
	return description
}

func guildServerInstructions(orgName string, labels []string) string {
	instructions := "This is the Guild unified MCP gateway"
	if orgName != "" {
		instructions += " for " + orgName
	}
	if len(labels) > 0 {
		instructions += " with connected tools including " + strings.Join(labels, ", ")
	}
	instructions += ". Read skill://guild/SKILL.md before calling any tool."
	return instructions
}

func (r *MCPRouter) mcpServerIdentity(ctx context.Context, caller *CallerIdentity, onlySlug, via string) (map[string]any, string) {
	orgName := ""
	if r != nil && r.store != nil && caller != nil {
		orgName = strings.TrimSpace(r.store.CachedOrgName(ctx, caller.OrgID))
	}
	labels := r.connectedDomainLabels(ctx, caller, onlySlug, via)
	title := "Guild MCP Gateway"
	if orgName != "" {
		title += " for " + orgName
	}
	description := guildServerDescription(orgName, labels)
	instructions := ""
	if via == "mcp" {
		if onlySlug == "" {
			instructions = guildServerInstructions(orgName, labels)
		} else {
			label := ""
			if len(labels) > 0 {
				label = labels[0]
			} else {
				label = r.integrationDomainLabel(ctx, caller, onlySlug)
			}
			if label != "" {
				title += ": " + label
			}
			description = "MCP gateway"
			if orgName != "" {
				description += " for " + orgName
			}
			if label != "" {
				description += " serving " + label + " integration tools"
			}
			description += "."
			instructions = "This is the Guild MCP gateway"
			if orgName != "" {
				instructions += " for " + orgName
			}
			if label != "" {
				instructions += ", serving the " + label + " integration tools"
			}
			instructions += "."
		}
	}
	version := "dev"
	if r != nil && strings.TrimSpace(r.version) != "" {
		version = strings.TrimSpace(r.version)
	}
	info := map[string]any{
		"name":        "guild-gateway",
		"version":     version,
		"title":       title,
		"description": description,
	}
	if r != nil && r.publicOrigin != "" {
		info["websiteUrl"] = r.publicOrigin
	}
	return info, instructions
}

func (r *MCPRouter) handleServerDiscover(w http.ResponseWriter, id json.RawMessage, ctx context.Context, caller *CallerIdentity, onlySlug, via string) {
	capabilities := map[string]any{"tools": map[string]any{}}
	if onlySlug == "" && via == "mcp" {
		capabilities["resources"] = map[string]any{}
		capabilities["extensions"] = map[string]any{
			"io.modelcontextprotocol/skills": map[string]any{},
		}
	}
	serverInfo, instructions := r.mcpServerIdentity(ctx, caller, onlySlug, via)
	result := map[string]any{
		"resultType":        "complete",
		"supportedVersions": []string{mcpProtocolVersion20260728, "2025-03-26"},
		"capabilities":      capabilities,
		"serverInfo":        serverInfo,
		"_meta":             serverInfoMeta(serverInfo),
		"ttlMs":             0,
		"cacheScope":        "private",
	}
	if instructions != "" {
		result["instructions"] = instructions
	}
	writeRPCResult(w, id, result)
}

func (r *MCPRouter) handleResourcesList(w http.ResponseWriter, id json.RawMessage, ctx context.Context, caller *CallerIdentity, onlySlug, via string) {
	resources := make([]map[string]any, 0)
	if onlySlug == "" && via == "mcp" {
		gen, err := r.buildGeneratedGuildSkill(ctx, caller, isExternalMCPCaller(caller, via))
		if err == nil && gen != nil {
			resources = append(resources, skillResourceMetadata(gen.entry))
		}
		for _, entry := range r.loadRegistrySkillEntries(ctx, caller, "resources/list") {
			resources = append(resources, skillResourceMetadata(entry))
		}
	}
	writeRPCResult(w, id, map[string]any{
		"resources":  resources,
		"resultType": "complete",
		"ttlMs":      0,
		"cacheScope": "private",
	})
}

func skillResourceMetadata(entry skillEntry) map[string]any {
	meta := map[string]any{
		"uri":      entry.URI,
		"mimeType": "text/markdown",
	}
	if name, ok := entry.Frontmatter["name"].(string); ok && name != "" {
		meta["name"] = name
	}
	if desc, ok := entry.Frontmatter["description"].(string); ok && desc != "" {
		meta["description"] = desc
	}
	return meta
}

func (r *MCPRouter) handleResourcesRead(w http.ResponseWriter, id json.RawMessage, ctx context.Context, caller *CallerIdentity, onlySlug, via, uri string) {
	if onlySlug != "" || via != "mcp" {
		writeRPCError(w, id, -32602, fmt.Sprintf("unknown resource %q", uri))
		return
	}
	if strings.HasPrefix(uri, "skill://guild/") {
		gen, err := r.buildGeneratedGuildSkill(ctx, caller, isExternalMCPCaller(caller, via))
		if err != nil {
			writeRPCError(w, id, -32603, err.Error())
			return
		}
		file, ok := gen.files[uri]
		if !ok {
			writeRPCError(w, id, -32602, fmt.Sprintf("unknown resource %q", uri))
			return
		}
		writeRPCResult(w, id, map[string]any{
			"contents":   []map[string]any{resourceContentBlock(uri, file.MimeType, file.Content)},
			"resultType": "complete",
			"ttlMs":      0,
			"cacheScope": "private",
		})
		return
	}
	if strings.HasPrefix(uri, registrySkillPrefix) {
		entries := r.loadRegistrySkillEntries(ctx, caller, "resources/read")
		slug, path, ok := resolveRegistrySkillURI(entries, uri)
		if !ok {
			writeRPCError(w, id, -32602, fmt.Sprintf("unknown resource %q", uri))
			return
		}
		contentType, body, err := r.fetchRegistrySkillFile(ctx, caller, slug, path)
		if errors.Is(err, errSkillResourceNotFound) {
			writeRPCError(w, id, -32602, fmt.Sprintf("unknown resource %q", uri))
			return
		}
		if err != nil {
			r.logGuildBackendFailure(ctx, "resources/read", err)
			writeRPCError(w, id, -32603, err.Error())
			return
		}
		mime := normalizeResourceMimeType(path, contentType)
		writeRPCResult(w, id, map[string]any{
			"contents":   []map[string]any{resourceContentBlock(uri, mime, body)},
			"resultType": "complete",
			"ttlMs":      0,
			"cacheScope": "private",
		})
		return
	}
	writeRPCError(w, id, -32602, fmt.Sprintf("unknown resource %q", uri))
}

func registrySkillBaseURI(slug, name string) string {
	return registrySkillPrefix + slug + "/" + name
}

func encodeSkillFilePath(path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func decodeSkillFilePath(encoded string) (string, bool) {
	if encoded == "" {
		return "", false
	}
	parts := strings.Split(encoded, "/")
	for i, part := range parts {
		if part == "" {
			return "", false
		}
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.Contains(decoded, "/") {
			return "", false
		}
		parts[i] = decoded
	}
	return strings.Join(parts, "/"), true
}

func resolveRegistrySkillURI(entries []skillEntry, uri string) (slug, path string, ok bool) {
	for _, entry := range entries {
		if entry.slug == "" || entry.name == "" {
			continue
		}
		base := registrySkillBaseURI(entry.slug, entry.name)
		if uri == base+"/SKILL.md" {
			return entry.slug, "SKILL.md", true
		}
		prefix := base + "/"
		if strings.HasPrefix(uri, prefix) {
			encodedPath := strings.TrimPrefix(uri, prefix)
			if filePath, valid := decodeSkillFilePath(encodedPath); valid {
				return entry.slug, filePath, true
			}
		}
	}
	return "", "", false
}

func normalizeResourceMimeType(path, contentType string) string {
	if path == "SKILL.md" {
		return "text/markdown"
	}
	if i := strings.Index(contentType, ";"); i >= 0 {
		contentType = contentType[:i]
	}
	contentType = strings.TrimSpace(contentType)
	if contentType != "" {
		return contentType
	}
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".md"), strings.HasSuffix(lower, ".markdown"):
		return "text/markdown"
	case strings.HasSuffix(lower, ".json"):
		return "application/json"
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		return "application/yaml"
	case strings.HasSuffix(lower, ".txt"):
		return "text/plain"
	default:
		return "application/octet-stream"
	}
}

func isTextMimeType(mime string) bool {
	return strings.HasPrefix(mime, "text/") ||
		mime == "application/json" ||
		mime == "application/yaml" ||
		mime == "application/x-yaml"
}

func resourceContentBlock(uri, mime string, content []byte) map[string]any {
	block := map[string]any{
		"uri":      uri,
		"mimeType": mime,
	}
	if isTextMimeType(mime) {
		block["text"] = string(content)
	} else {
		block["blob"] = base64.StdEncoding.EncodeToString(content)
	}
	return block
}

func encodeSkillsCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeSkillsCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, err
	}
	offset, err := strconv.Atoi(string(raw))
	if err != nil || offset < 0 {
		return 0, errors.New("invalid cursor")
	}
	return offset, nil
}

func (r *MCPRouter) handleSkillsList(w http.ResponseWriter, id json.RawMessage, ctx context.Context, caller *CallerIdentity, onlySlug, via, cursor string, modern bool) {
	if onlySlug != "" || via != "mcp" {
		writeRPCMethodNotFound(w, id, modern, "skills extension is only available on /mcp")
		return
	}
	offset, err := decodeSkillsCursor(cursor)
	if err != nil {
		writeRPCError(w, id, -32602, "invalid cursor")
		return
	}
	skills := make([]skillEntry, 0)
	gen, err := r.buildGeneratedGuildSkill(ctx, caller, isExternalMCPCaller(caller, via))
	if err != nil {
		writeRPCError(w, id, -32603, err.Error())
		return
	}
	skills = append(skills, gen.entry)
	skills = append(skills, r.loadRegistrySkillEntries(ctx, caller, "skills/list")...)
	if offset > len(skills) {
		writeRPCError(w, id, -32602, "invalid cursor")
		return
	}
	end := offset + skillsListPageSize
	if end > len(skills) {
		end = len(skills)
	}
	result := map[string]any{
		"skills":     skills[offset:end],
		"resultType": "complete",
		"ttlMs":      0,
		"cacheScope": "private",
	}
	if end < len(skills) {
		result["nextCursor"] = encodeSkillsCursor(end)
	}
	writeRPCResult(w, id, result)
}

func (r *MCPRouter) handleSkillsGet(w http.ResponseWriter, id json.RawMessage, ctx context.Context, caller *CallerIdentity, onlySlug, via, uri string, modern bool) {
	if onlySlug != "" || via != "mcp" {
		writeRPCMethodNotFound(w, id, modern, "skills extension is only available on /mcp")
		return
	}
	if uri == generatedGuildSkillURI {
		gen, err := r.buildGeneratedGuildSkill(ctx, caller, isExternalMCPCaller(caller, via))
		if err != nil {
			writeRPCError(w, id, -32603, err.Error())
			return
		}
		writeRPCResult(w, id, map[string]any{
			"skill":      gen.entry,
			"resultType": "complete",
			"ttlMs":      0,
			"cacheScope": "private",
		})
		return
	}
	if strings.HasPrefix(uri, registrySkillPrefix) && strings.HasSuffix(uri, "/SKILL.md") {
		entries := r.loadRegistrySkillEntries(ctx, caller, "skills/get")
		for _, entry := range entries {
			if entry.URI == uri {
				writeRPCResult(w, id, map[string]any{
					"skill":      entry,
					"resultType": "complete",
					"ttlMs":      0,
					"cacheScope": "private",
				})
				return
			}
		}
	}
	writeRPCError(w, id, -32602, fmt.Sprintf("No skill is served at %s", uri))
}

func (r *MCPRouter) buildGeneratedGuildSkill(ctx context.Context, caller *CallerIdentity, external bool) (*generatedSkill, error) {
	entries, err := r.advertisedToolsForCaller(ctx, caller, "", external)
	if err != nil {
		return nil, err
	}
	var guildTools []guildCatalogEntry
	guildTools, err = r.guildToolCatalogForCaller(ctx, caller, entries)
	if err != nil {
		r.logGuildBackendFailure(ctx, "skills", err)
		guildTools = nil
	}

	type domainGroup struct {
		slug    string
		label   string
		entries []advertisedToolEntry
	}
	groupsBySlug := map[string]*domainGroup{}
	for _, e := range entries {
		slug := e.integration.Name
		g := groupsBySlug[slug]
		if g == nil {
			label := strings.TrimSpace(e.integration.Label)
			if label == "" {
				label = slug
			}
			g = &domainGroup{slug: slug, label: label}
			groupsBySlug[slug] = g
		}
		g.entries = append(g.entries, e)
	}
	slugs := make([]string, 0, len(groupsBySlug))
	for slug := range groupsBySlug {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	groups := make([]*domainGroup, 0, len(slugs))
	for _, slug := range slugs {
		g := groupsBySlug[slug]
		sort.Slice(g.entries, func(i, j int) bool {
			return g.entries[i].advertisedName < g.entries[j].advertisedName
		})
		groups = append(groups, g)
	}
	sort.Slice(guildTools, func(i, j int) bool {
		return guildTools[i].advertisedName < guildTools[j].advertisedName
	})
	orgName := ""
	if r.store != nil && caller != nil {
		orgName = strings.TrimSpace(r.store.CachedOrgName(ctx, caller.OrgID))
	}
	domainLabels := advertisedDomainLabels(entries)
	skillDescription := guildSkillDescription(orgName, domainLabels)

	var skillBody bytes.Buffer
	skillBody.WriteString("---\n")
	skillBody.WriteString("name: " + generatedGuildSkillName + "\n")
	skillBody.WriteString("description: " + strconv.Quote(skillDescription) + "\n")
	skillBody.WriteString("---\n\n")
	if orgName != "" {
		skillBody.WriteString("# Guild MCP Gateway for " + orgName + "\n\n")
	} else {
		skillBody.WriteString("# Guild MCP Gateway\n\n")
	}
	skillBody.WriteString(guildServerDescription(orgName, domainLabels) + "\n\n")
	skillBody.WriteString("Read this skill before you call Guild or integration tools.\n\n")
	skillBody.WriteString("## Guild tools\n\n")
	if len(guildTools) == 0 {
		skillBody.WriteString("No Guild tools are available for this caller.\n\n")
	} else {
		skillBody.WriteString("Call each tool by the name shown. All Guild tools are read-only.\n\n")
		for _, gt := range guildTools {
			fmt.Fprintf(&skillBody, "- `%s` — %s\n", gt.advertisedName, sanitizeInline(gt.tool.Description))
		}
		skillBody.WriteString("\n")
	}
	skillBody.WriteString("## Integration domains\n\n")
	if len(groups) == 0 {
		skillBody.WriteString("No integration tools are connected for this caller.\n\n")
	} else {
		skillBody.WriteString("Each domain has a guide under `domains/`.\n\n")
		for _, g := range groups {
			fmt.Fprintf(&skillBody, "- **%s** (`%s`) — [domain guide](domains/%s.md)\n", g.label, g.slug, g.slug)
		}
		skillBody.WriteString("\n")
	}
	skillBody.WriteString("Published Org Skills are served separately. List them with `skills/list`, or read one at `skill://registry/<slug>/<name>/SKILL.md`.\n")

	gen := &generatedSkill{
		files: make(map[string]generatedFile),
	}
	skillURI := generatedGuildSkillURI
	skillBytes := skillBody.Bytes()
	gen.files[skillURI] = generatedFile{URI: skillURI, MimeType: "text/markdown", Content: append([]byte(nil), skillBytes...)}
	gen.order = append(gen.order, skillURI)

	resources := make([]skillResource, 0, 1+len(groups))
	resources = append(resources, newSkillResource(skillURI, skillBytes))
	for _, g := range groups {
		var domain bytes.Buffer
		fmt.Fprintf(&domain, "# %s\n\n", g.label)
		fmt.Fprintf(&domain, "Integration slug: `%s`\n\n", g.slug)
		connections := map[string]struct{}{}
		for _, e := range g.entries {
			if conn, _ := e.annotations["guildConnection"].(string); conn != "" {
				connections[conn] = struct{}{}
			}
		}
		if len(connections) > 0 {
			names := make([]string, 0, len(connections))
			for conn := range connections {
				names = append(names, conn)
			}
			sort.Strings(names)
			fmt.Fprintf(&domain, "Winning connection: `%s`\n\n", strings.Join(names, "`, `"))
		}
		domain.WriteString("## Tools\n\n")
		for _, e := range g.entries {
			class, _ := e.annotations["guildClass"].(string)
			if class == "" {
				class = "read"
			}
			alwaysAsk, _ := e.annotations["guildAlwaysAsk"].(bool)
			approval := ""
			if alwaysAsk {
				approval = ", requires approval"
			}
			fmt.Fprintf(&domain, "- `%s` (class: `%s`%s) — %s\n", e.advertisedName, class, approval, sanitizeInline(e.tool.Description))
		}
		domain.WriteString("\n## Usage\n\nCall a tool with `tools/call` using the tool name above. Arguments follow the input schema returned by `tools/list`.\n")
		domainURI := "skill://guild/domains/" + g.slug + ".md"
		domainBytes := domain.Bytes()
		gen.files[domainURI] = generatedFile{URI: domainURI, MimeType: "text/markdown", Content: append([]byte(nil), domainBytes...)}
		gen.order = append(gen.order, domainURI)
		resources = append(resources, newSkillResource(domainURI, domainBytes))
	}
	gen.entry = skillEntry{
		URI: skillURI,
		Frontmatter: map[string]any{
			"name":        generatedGuildSkillName,
			"description": skillDescription,
		},
		Resources: resources,
	}
	return gen, nil
}

func sanitizeInline(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "No description."
	}
	return s
}

func newSkillResource(uri string, content []byte) skillResource {
	sum := sha256.Sum256(content)
	return skillResource{
		URI:    uri,
		Digest: "sha256:" + hex.EncodeToString(sum[:]),
		Size:   len(content),
	}
}

func (r *MCPRouter) guildToolCatalogForCaller(ctx context.Context, caller *CallerIdentity, integrationEntries []advertisedToolEntry) ([]guildCatalogEntry, error) {
	if err := r.guildServerConfigErr(); err != nil {
		return nil, err
	}
	tools, err := r.listGuildToolsInternal(ctx, caller)
	if err != nil {
		return nil, err
	}
	taken := make(map[string]struct{}, len(integrationEntries)+len(tools))
	for _, e := range integrationEntries {
		taken[e.advertisedName] = struct{}{}
	}
	filtered := tools[:0]
	for _, t := range tools {
		if ToolPermittedByPolicy(caller.ToolAllowlist, caller.ToolDenylist, "guild-tools", t.Name) {
			filtered = append(filtered, t)
		}
	}
	tools = filtered
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	out := make([]guildCatalogEntry, 0, len(tools))
	for _, t := range tools {
		sep := "guild_"
		name := sep + t.Name
		for {
			if _, exists := taken[name]; !exists {
				break
			}
			sep += "_"
			name = sep + t.Name
		}
		taken[name] = struct{}{}
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		t.InputSchema = schema
		if t.Annotations == nil {
			t.Annotations = map[string]any{"readOnlyHint": true}
		}
		out = append(out, guildCatalogEntry{advertisedName: name, rawName: t.Name, tool: t})
	}
	return out, nil
}

type internalRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type internalRPCEnvelope struct {
	Result json.RawMessage   `json:"result"`
	Error  *internalRPCError `json:"error"`
}

func (r *MCPRouter) guildInternalRequest(ctx context.Context, method, path string, caller *CallerIdentity, body []byte) (*http.Response, error) {
	if err := r.guildServerConfigErr(); err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.guildServerURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Guild-Internal-Key", r.guildInternalKey)
	if caller != nil {
		req.Header.Set("X-Guild-Org-ID", caller.OrgID)
		req.Header.Set("X-Guild-User-ID", caller.UserID)
		req.Header.Set("X-Guild-User-Email", caller.Email)
		req.Header.Set("X-Guild-User-Role", caller.Role)
	}
	return r.guildHTTP().Do(req)
}

func (r *MCPRouter) listGuildToolsInternal(ctx context.Context, caller *CallerIdentity) ([]guildToolDef, error) {
	if caller == nil || caller.OrgID == "" || caller.UserID == "" {
		return nil, nil
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if err != nil {
		return nil, err
	}
	resp, err := r.guildInternalRequest(ctx, http.MethodPost, guildToolsInternalPath, caller, payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("guild tools request failed: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var env internalRPCEnvelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&env); err != nil {
		return nil, fmt.Errorf("decode guild tools response: %w", err)
	}
	if env.Error != nil {
		return nil, fmt.Errorf("guild tools error %d: %s", env.Error.Code, env.Error.Message)
	}
	if len(env.Result) == 0 {
		return nil, nil
	}
	var result struct {
		Tools []guildToolDef `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return nil, fmt.Errorf("decode guild tools result: %w", err)
	}
	return result.Tools, nil
}

func (r *MCPRouter) callGuildTool(ctx context.Context, caller *CallerIdentity, rawTool string, args map[string]any) (map[string]any, int, string) {
	if args == nil {
		args = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      rawTool,
			"arguments": args,
		},
	})
	if err != nil {
		return nil, -32603, err.Error()
	}
	resp, err := r.guildInternalRequest(ctx, http.MethodPost, guildToolsInternalPath, caller, payload)
	if err != nil {
		r.logGuildBackendFailure(ctx, "tools/call", err)
		return nil, -32603, fmt.Sprintf("Guild tool %q is unavailable: %v", rawTool, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		callErr := fmt.Errorf("guild server returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
		r.logGuildBackendFailure(ctx, "tools/call", callErr)
		return nil, -32603, fmt.Sprintf("Guild tool %q is unavailable: %v", rawTool, callErr)
	}
	var env internalRPCEnvelope
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&env); err != nil {
		r.logGuildBackendFailure(ctx, "tools/call", err)
		return nil, -32603, fmt.Sprintf("Guild tool %q is unavailable: %v", rawTool, err)
	}
	if env.Error != nil {
		return nil, env.Error.Code, env.Error.Message
	}
	if len(env.Result) == 0 || string(env.Result) == "null" {
		return map[string]any{}, 0, ""
	}
	var result map[string]any
	if err := json.Unmarshal(env.Result, &result); err != nil {
		return nil, -32603, fmt.Sprintf("invalid guild tool result: %v", err)
	}
	if _, ok := result["resultType"]; !ok {
		result["resultType"] = "complete"
	}
	return result, 0, ""
}

func (r *MCPRouter) loadRegistrySkillEntries(ctx context.Context, caller *CallerIdentity, operation string) []skillEntry {
	entries, err := r.registrySkillEntries(ctx, caller)
	if err != nil {
		r.logGuildBackendFailure(ctx, operation, err)
		return nil
	}
	return entries
}

func (r *MCPRouter) registrySkillEntries(ctx context.Context, caller *CallerIdentity) ([]skillEntry, error) {
	if err := r.guildServerConfigErr(); err != nil {
		return nil, err
	}
	if caller == nil || caller.OrgID == "" || caller.UserID == "" {
		return nil, nil
	}
	resp, err := r.guildInternalRequest(ctx, http.MethodGet, guildSkillsInternalPath, caller, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("guild skills request failed: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var listing guildRegistryListing
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&listing); err != nil {
		return nil, fmt.Errorf("decode guild skills response: %w", err)
	}
	sort.Slice(listing.Skills, func(i, j int) bool {
		return listing.Skills[i].Slug < listing.Skills[j].Slug
	})
	entries := make([]skillEntry, 0, len(listing.Skills))
	for _, sk := range listing.Skills {
		if strings.TrimSpace(sk.Slug) == "" {
			continue
		}
		frontmatter := make(map[string]any, len(sk.Frontmatter)+2)
		for k, v := range sk.Frontmatter {
			frontmatter[k] = v
		}
		frontmatterName := ""
		if v, ok := frontmatter["name"].(string); ok {
			frontmatterName = strings.TrimSpace(v)
		}
		servedName := strings.TrimSpace(sk.Name)
		if servedName == "" {
			servedName = frontmatterName
		}
		if servedName == "" {
			servedName = strings.TrimSpace(sk.Slug)
		}
		if frontmatterName == "" {
			frontmatter["name"] = servedName
		}
		if _, ok := frontmatter["description"].(string); !ok {
			frontmatter["description"] = sk.Description
		}
		base := registrySkillBaseURI(sk.Slug, servedName)
		files := append([]guildRegistryFile(nil), sk.Files...)
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		resources := make([]skillResource, 0, len(files))
		for _, f := range files {
			path := strings.TrimPrefix(strings.TrimSpace(f.Path), "/")
			if path == "" {
				continue
			}
			resources = append(resources, skillResource{
				URI:    base + "/" + encodeSkillFilePath(path),
				Digest: f.Digest,
				Size:   f.Size,
			})
		}
		entries = append(entries, skillEntry{
			URI:         base + "/SKILL.md",
			Frontmatter: frontmatter,
			Resources:   resources,
			slug:        sk.Slug,
			name:        servedName,
		})
	}
	return entries, nil
}

func (r *MCPRouter) fetchRegistrySkillFile(ctx context.Context, caller *CallerIdentity, slug, path string) (string, []byte, error) {
	q := url.Values{}
	q.Set("slug", slug)
	q.Set("path", path)
	resp, err := r.guildInternalRequest(ctx, http.MethodGet, guildSkillFileInternalPath+"?"+q.Encode(), caller, nil)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil, errSkillResourceNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", nil, fmt.Errorf("guild skill file request failed: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", nil, err
	}
	return resp.Header.Get("Content-Type"), body, nil
}
