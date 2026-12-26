package gateway_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

const (
	testExternalGatewayKey = "gw-external-test-key"
	testGuildInternalKey   = "guild-internal-test-key"
)

type externalRPCResponse struct {
	Result map[string]any
	Error  map[string]any
	Raw    string
}

func callExternalMCP(t *testing.T, handler http.Handler, path string, headers http.Header, method string, params any) externalRPCResponse {
	t.Helper()
	resp, _ := callExternalMCPWithStatus(t, handler, path, headers, method, params, "2026-07-28", http.StatusOK)
	return resp
}

func callExternalMCPWithStatus(t *testing.T, handler http.Handler, path string, headers http.Header, method string, params any, protocolVersion string, wantStatus int) (externalRPCResponse, http.Header) {
	t.Helper()
	h := headers.Clone()
	if h == nil {
		h = http.Header{}
	}
	if protocolVersion != "" {
		if h.Get("MCP-Protocol-Version") == "" {
			h.Set("MCP-Protocol-Version", protocolVersion)
		}
		if params == nil {
			params = map[string]any{}
		}
		if pm, ok := params.(map[string]any); ok {
			cloned := make(map[string]any, len(pm)+1)
			for k, v := range pm {
				cloned[k] = v
			}
			meta := map[string]any{}
			if existing, ok := cloned["_meta"].(map[string]any); ok {
				for k, v := range existing {
					meta[k] = v
				}
			}
			if _, ok := meta["io.modelcontextprotocol/protocolVersion"]; !ok {
				meta["io.modelcontextprotocol/protocolVersion"] = protocolVersion
			}
			if _, ok := meta["io.modelcontextprotocol/clientCapabilities"]; !ok {
				meta["io.modelcontextprotocol/clientCapabilities"] = map[string]any{}
			}
			cloned["_meta"] = meta
			params = cloned
		}
		if h.Get("Mcp-Method") == "" {
			h.Set("Mcp-Method", method)
		}
		if h.Get("Mcp-Name") == "" {
			if name := testMCPMethodName(method, params); name != "" {
				h.Set("Mcp-Name", name)
			}
		}
	}
	if params == nil {
		params = map[string]any{}
	}
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	}
	return callExternalMCPRaw(t, handler, path, h, body, wantStatus)
}

func testMCPMethodName(method string, params any) string {
	pm, ok := params.(map[string]any)
	if !ok {
		return ""
	}
	switch method {
	case "tools/call", "prompts/get":
		name, _ := pm["name"].(string)
		return name
	case "resources/read":
		uri, _ := pm["uri"].(string)
		return uri
	default:
		return ""
	}
}

func callExternalMCPRaw(t *testing.T, handler http.Handler, path string, headers http.Header, body any, wantStatus int) (externalRPCResponse, http.Header) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	resp := externalRPCResponse{Raw: rec.Body.String()}
	if rec.Code != wantStatus {
		t.Fatalf("rpc %s status %d want %d: %s", body, rec.Code, wantStatus, rec.Body.String())
	}
	var env struct {
		Result map[string]any `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode rpc: %v body=%s", err, rec.Body.String())
	}
	resp.Result = env.Result
	resp.Error = env.Error
	return resp, rec.Header().Clone()
}

func signedExternalHeaders(orgID, userID string, teams []string) http.Header {
	h := http.Header{}
	gateway.StampCallerHeaders(h, testExternalGatewayKey, gateway.CallerIdentity{
		OrgID:  orgID,
		UserID: userID,
		Email:  "alice@example.com",
		Role:   "member",
		Teams:  teams,
	})
	return h
}

type externalGuildStub struct {
	server       *httptest.Server
	skillMD      []byte
	guideMD      []byte
	spaceGuideMD []byte

	mu              sync.Mutex
	toolsListCalls  int
	toolsCallNames  []string
	skillsListCalls int
	skillFileCalls  []string
	extraSkills     int
	lastHeaders     http.Header
}

func newExternalGuildStub(t *testing.T) *externalGuildStub {
	t.Helper()
	stub := &externalGuildStub{
		skillMD:      []byte("---\nname: deploy-checklist\ndescription: Deploy steps\n---\n\n# Deploy checklist\n"),
		guideMD:      []byte("# Guide\n\nRead this before deploy.\n"),
		spaceGuideMD: []byte("# Guide with space\n\nEscaped path content.\n"),
	}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.lastHeaders = r.Header.Clone()
		stub.mu.Unlock()
		if r.Header.Get("X-Guild-Internal-Key") != testGuildInternalKey {
			http.Error(w, "bad internal key", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Guild-Org-ID") == "" || r.Header.Get("X-Guild-User-ID") == "" {
			http.Error(w, "missing identity", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/internal/mcp/guild-tools":
			stub.handleGuildTools(t, w, r)
		case "/internal/mcp/skills":
			stub.mu.Lock()
			stub.skillsListCalls++
			extra := stub.extraSkills
			stub.mu.Unlock()
			skills := []map[string]any{{
				"slug":        "deploy-runbook",
				"name":        "deploy-checklist",
				"description": "Deploy steps",
				"frontmatter": map[string]any{
					"name":        "deploy-checklist",
					"description": "Deploy steps",
				},
				"files": []map[string]any{
					{"path": "SKILL.md", "digest": externalDigest(stub.skillMD), "size": len(stub.skillMD)},
					{"path": "references/guide.md", "digest": externalDigest(stub.guideMD), "size": len(stub.guideMD)},
					{"path": "references/guide notes.md", "digest": externalDigest(stub.spaceGuideMD), "size": len(stub.spaceGuideMD)},
				},
			}}
			for i := 0; i < extra; i++ {
				slug := fmt.Sprintf("paged-skill-%02d", i)
				content := []byte(fmt.Sprintf("---\nname: %s\ndescription: Pagination test\n---\n", slug))
				skills = append(skills, map[string]any{
					"slug":        slug,
					"name":        slug,
					"description": "Pagination test",
					"frontmatter": map[string]any{"name": slug, "description": "Pagination test"},
					"files": []map[string]any{
						{"path": "SKILL.md", "digest": externalDigest(content), "size": len(content)},
					},
				})
			}
			writeExternalJSON(w, map[string]any{"skills": skills})
		case "/internal/mcp/skills/file":
			slug := r.URL.Query().Get("slug")
			path := r.URL.Query().Get("path")
			stub.mu.Lock()
			stub.skillFileCalls = append(stub.skillFileCalls, slug+":"+path)
			stub.mu.Unlock()
			if slug != "deploy-runbook" {
				http.NotFound(w, r)
				return
			}
			switch path {
			case "SKILL.md":
				w.Header().Set("Content-Type", "text/markdown")
				_, _ = w.Write(stub.skillMD)
			case "references/guide.md":
				w.Header().Set("Content-Type", "text/markdown")
				_, _ = w.Write(stub.guideMD)
			case "references/guide notes.md":
				w.Header().Set("Content-Type", "text/markdown")
				_, _ = w.Write(stub.spaceGuideMD)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func externalDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeExternalJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *externalGuildStub) handleGuildTools(t *testing.T, w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case "tools/list":
		s.mu.Lock()
		s.toolsListCalls++
		s.mu.Unlock()
		writeExternalJSON(w, map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"tools": []map[string]any{
					{
						"name":        "thread_search",
						"description": "Search threads",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
					},
					{
						"name":        "thread_history",
						"description": "Read thread history",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"thread_id": map[string]any{"type": "string"}}},
					},
				},
			},
		})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.toolsCallNames = append(s.toolsCallNames, p.Name)
		s.mu.Unlock()
		resultText, _ := json.Marshal(p.Arguments)
		writeExternalJSON(w, map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "guild:" + p.Name + ":" + string(resultText)}},
				"isError": false,
			},
		})
	default:
		writeExternalJSON(w, map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   map[string]any{"code": -32601, "message": "method not found"},
		})
	}
}

func newExternalTestStore(t *testing.T) *gateway.Store {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(context.Background(), pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	return gateway.NewStore(pool, masterKey)
}

func seedSharedIntegration(t *testing.T, store *gateway.Store, orgID, slug, label string, audienceMode string, allowedTeams []string, tools []gateway.DiscoveredTool, curation ...map[string]gateway.ToolCuration) {
	t.Helper()
	enabled := true
	var toolCuration map[string]gateway.ToolCuration
	if len(curation) > 0 {
		toolCuration = curation[0]
	}
	_, err := store.UpsertIntegration(context.Background(), gateway.UpsertIntegrationInput{
		OrgID:        orgID,
		Name:         slug,
		Kind:         "custom",
		Label:        label,
		Mode:         "shared",
		URL:          "https://upstream.example.com/mcp",
		Enabled:      true,
		ToolCuration: toolCuration,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Default",
			Enabled:      &enabled,
			Ceiling:      "read",
			AudienceMode: audienceMode,
			AllowedTeams: allowedTeams,
		}},
	})
	if err != nil {
		t.Fatalf("upsert integration %s: %v", slug, err)
	}
	if err := store.UpdateSharedConnectionProbeResult(context.Background(), orgID, slug, "default", "ok", "", tools); err != nil {
		t.Fatalf("probe result %s: %v", slug, err)
	}
}

func TestMCPExternalDiscoverSkillsResourcesAndGuildTools(t *testing.T) {
	store := newExternalTestStore(t)
	org := seedGatewayTestOrg(t, store)

	seedSharedIntegration(t, store, org.orgID, "docs", "Docs MCP", "org", nil, []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List docs", Class: "read"},
		{Name: "secret_tool", Description: "Secret docs action", Class: "read"},
	}, map[string]gateway.ToolCuration{
		"secret_tool": {Class: "read", AlwaysAsk: true},
	})
	seedSharedIntegration(t, store, org.orgID, "saleshub", "Sales Hub", "teams", []string{"sales"}, []gateway.DiscoveredTool{
		{Name: "list_records", Description: "List sales records", Class: "read"},
	})
	// Collision: an integration slug equal to "guild" owns guild_thread_search,
	// so the Guild tool must disambiguate to guild__thread_search.
	seedSharedIntegration(t, store, org.orgID, "guild", "Legacy Guild", "org", nil, []gateway.DiscoveredTool{
		{Name: "thread_search", Description: "Legacy thread search", Class: "read"},
	})

	stub := newExternalGuildStub(t)
	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:      testExternalGatewayKey,
		GuildServerURL:   stub.server.URL,
		GuildInternalKey: testGuildInternalKey,
		URLPolicy:        mcp.URLPolicy{AllowPrivate: true},
	})
	headers := signedExternalHeaders(org.orgID, org.aliceID, []string{"engineering"})

	// server/discover advertises the 2026-07-28 protocol, skills extension and instructions.
	discover := callExternalMCP(t, srv, "/mcp", headers, "server/discover", map[string]any{
		"_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{}},
	})
	if discover.Error != nil {
		t.Fatalf("server/discover error: %+v", discover.Error)
	}
	if discover.Result["resultType"] != "complete" {
		t.Fatalf("expected resultType complete, got %+v", discover.Result)
	}
	versions, _ := discover.Result["supportedVersions"].([]any)
	foundVersion := false
	for _, v := range versions {
		if v == "2026-07-28" {
			foundVersion = true
		}
	}
	if !foundVersion {
		t.Fatalf("supportedVersions missing 2026-07-28: %+v", discover.Result["supportedVersions"])
	}
	caps, _ := discover.Result["capabilities"].(map[string]any)
	ext, _ := caps["extensions"].(map[string]any)
	if _, ok := ext["io.modelcontextprotocol/skills"]; !ok {
		t.Fatalf("missing skills extension capability: %+v", caps)
	}
	instructions, _ := discover.Result["instructions"].(string)
	for _, want := range []string{"Example Org", "Docs MCP", "Legacy Guild", "skill://guild/SKILL.md"} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("instructions should contain %q, got %q", want, instructions)
		}
	}
	if strings.Contains(instructions, "Sales Hub") {
		t.Fatalf("instructions must not advertise an unavailable domain, got %q", instructions)
	}
	serverInfo, _ := discover.Result["serverInfo"].(map[string]any)
	if serverInfo["name"] != "guild-gateway" || !strings.Contains(fmt.Sprint(serverInfo["title"]), "Example Org") ||
		!strings.Contains(fmt.Sprint(serverInfo["description"]), "Unified MCP gateway for Example Org") ||
		!strings.Contains(fmt.Sprint(serverInfo["description"]), "Docs MCP") ||
		strings.Contains(fmt.Sprint(serverInfo["description"]), "Sales Hub") {
		t.Fatalf("unexpected serverInfo: %+v", serverInfo)
	}
	meta, _ := discover.Result["_meta"].(map[string]any)
	metaServerInfo, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if metaServerInfo["description"] != serverInfo["description"] {
		t.Fatalf("serverInfo metadata mismatch: %+v vs %+v", metaServerInfo, serverInfo)
	}

	// tools/list merges Guild tools, hides always_ask and team-restricted integrations, and resolves collision.
	list := callExternalMCP(t, srv, "/mcp", headers, "tools/list", nil)
	if list.Error != nil {
		t.Fatalf("tools/list error: %+v", list.Error)
	}
	names := map[string]bool{}
	toolsAny, _ := list.Result["tools"].([]any)
	for _, raw := range toolsAny {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		names[name] = true
	}
	for _, want := range []string{"docs_list_items", "guild_thread_search", "guild__thread_search", "guild_thread_history"} {
		if !names[want] {
			t.Fatalf("tools/list missing %s; got %v", want, names)
		}
	}
	for _, hidden := range []string{"docs_secret_tool", "saleshub_list_records"} {
		if names[hidden] {
			t.Fatalf("tools/list must hide %s; got %v", hidden, names)
		}
	}
	// Guild tool disambiguation: guild__thread_search should map to raw thread_search only when called,
	// but the catalog name itself is asserted above. Now verify forwarding with a distinct call.
	call := callExternalMCP(t, srv, "/mcp", headers, "tools/call", map[string]any{
		"name":      "guild_thread_history",
		"arguments": map[string]any{"thread_id": "t-1"},
	})
	if call.Error != nil {
		t.Fatalf("guild tool call error: %+v", call.Error)
	}
	if call.Result["resultType"] != "complete" {
		t.Fatalf("guild tool call missing resultType: %+v", call.Result)
	}
	content, _ := call.Result["content"].([]any)
	if len(content) == 0 || !strings.Contains(fmt.Sprint(content[0]), "guild:thread_history") {
		t.Fatalf("unexpected forwarded guild call result: %+v", call.Result)
	}

	// External always_ask call must be refused before any upstream dispatch.
	refused := callExternalMCP(t, srv, "/mcp", headers, "tools/call", map[string]any{
		"name":      "docs_secret_tool",
		"arguments": map[string]any{},
	})
	if refused.Error == nil || !strings.Contains(fmt.Sprint(refused.Error["message"]), "approval_required") {
		t.Fatalf("expected approval_required refusal, got %+v", refused)
	}

	// /mcp/{slug} stays integration-only: no Guild tools, no skills extension.
	slugList := callExternalMCP(t, srv, "/mcp/docs", headers, "tools/list", nil)
	if slugList.Error != nil {
		t.Fatalf("slug tools/list error: %+v", slugList.Error)
	}
	slugNames := map[string]bool{}
	slugTools, _ := slugList.Result["tools"].([]any)
	for _, raw := range slugTools {
		tool, _ := raw.(map[string]any)
		name, _ := tool["name"].(string)
		slugNames[name] = true
	}
	if !slugNames["list_items"] || slugNames["docs_list_items"] || slugNames["guild_thread_search"] {
		t.Fatalf("unexpected /mcp/docs tools: %v", slugNames)
	}
	slugSkills, _ := callExternalMCPWithStatus(t, srv, "/mcp/docs", headers, "skills/list", nil, "2026-07-28", http.StatusNotFound)
	if slugSkills.Error == nil {
		t.Fatalf("expected skills/list to be unavailable on /mcp/{slug}, got %+v", slugSkills.Result)
	}
	if code, _ := slugSkills.Error["code"].(float64); code != -32601 {
		t.Fatalf("expected method not found code for slug skills/list, got %+v", slugSkills.Error)
	}

	// Skills list: generated Guild skill with domain resources, plus published registry skill.
	skills := callExternalMCP(t, srv, "/mcp", headers, "skills/list", nil)
	if skills.Error != nil {
		t.Fatalf("skills/list error: %+v", skills.Error)
	}
	if skills.Result["resultType"] != "complete" {
		t.Fatalf("skills/list missing resultType: %+v", skills.Result)
	}
	skillList, _ := skills.Result["skills"].([]any)
	if len(skillList) != 2 {
		t.Fatalf("expected 2 skills (guild + registry), got %d: %+v", len(skillList), skillList)
	}
	var guildSkill, registrySkill map[string]any
	for _, raw := range skillList {
		entry, _ := raw.(map[string]any)
		switch entry["uri"] {
		case "skill://guild/SKILL.md":
			guildSkill = entry
		case "skill://registry/deploy-runbook/deploy-checklist/SKILL.md":
			registrySkill = entry
		}
	}
	if guildSkill == nil || registrySkill == nil {
		t.Fatalf("missing expected skill entries: %+v", skillList)
	}
	fm, _ := guildSkill["frontmatter"].(map[string]any)
	if fm["name"] != "guild" {
		t.Fatalf("unexpected guild frontmatter: %+v", fm)
	}
	var guildResourceURIs []string
	gres, _ := guildSkill["resources"].([]any)
	for _, raw := range gres {
		res, _ := raw.(map[string]any)
		guildResourceURIs = append(guildResourceURIs, fmt.Sprint(res["uri"]))
	}
	sort.Strings(guildResourceURIs)
	wantResources := []string{"skill://guild/SKILL.md", "skill://guild/domains/docs.md", "skill://guild/domains/guild.md"}
	if strings.Join(guildResourceURIs, ",") != strings.Join(wantResources, ",") {
		t.Fatalf("unexpected guild resources: got %v want %v", guildResourceURIs, wantResources)
	}
	if strings.Contains(fmt.Sprint(guildSkill), "secret_tool") || strings.Contains(fmt.Sprint(guildSkill), "saleshub") {
		t.Fatalf("generated skill leaked hidden tools/integrations: %+v", guildSkill)
	}

	// skills/get returns the same entry; unknown returns invalid params.
	gotSkill := callExternalMCP(t, srv, "/mcp", headers, "skills/get", map[string]any{"uri": "skill://guild/SKILL.md"})
	if gotSkill.Error != nil {
		t.Fatalf("skills/get error: %+v", gotSkill.Error)
	}
	gotEntry, _ := gotSkill.Result["skill"].(map[string]any)
	if gotEntry["uri"] != "skill://guild/SKILL.md" {
		t.Fatalf("unexpected skills/get result: %+v", gotSkill.Result)
	}
	missingSkill := callExternalMCP(t, srv, "/mcp", headers, "skills/get", map[string]any{"uri": "skill://guild/missing/SKILL.md"})
	if missingSkill.Error == nil {
		t.Fatalf("expected error for unknown skill URI")
	}

	// resources/list includes generated and published SKILL.md resources.
	resList := callExternalMCP(t, srv, "/mcp", headers, "resources/list", nil)
	if resList.Error != nil {
		t.Fatalf("resources/list error: %+v", resList.Error)
	}
	resources, _ := resList.Result["resources"].([]any)
	if len(resources) != 2 {
		t.Fatalf("expected 2 top-level skill resources, got %d: %+v", len(resources), resources)
	}

	// resources/read serves SKILL.md with a digest matching skills/list, then domain and registry files.
	read := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": "skill://guild/SKILL.md"})
	if read.Error != nil {
		t.Fatalf("resources/read guild error: %+v", read.Error)
	}
	contents, _ := read.Result["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("expected one content block, got %+v", read.Result)
	}
	block, _ := contents[0].(map[string]any)
	text, _ := block["text"].(string)
	if !strings.HasPrefix(text, "---\nname: guild\n") ||
		!strings.Contains(text, "# Guild MCP Gateway for Example Org") ||
		!strings.Contains(text, "Docs MCP") ||
		strings.Contains(text, "Sales Hub") ||
		!strings.Contains(text, "skill://registry/<slug>/<name>/SKILL.md") {
		t.Fatalf("unexpected generated SKILL.md: %q", text)
	}
	frontmatter, _, found := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---\n")
	if !found {
		t.Fatalf("generated SKILL.md has no frontmatter delimiter: %q", text)
	}
	var parsedFrontmatter map[string]any
	if err := yaml.Unmarshal([]byte(frontmatter), &parsedFrontmatter); err != nil {
		t.Fatalf("generated SKILL.md frontmatter is not valid YAML: %v\n%s", err, frontmatter)
	}
	if parsedFrontmatter["description"] != "Guild unified MCP gateway for Example Org. Provides Guild workspace tools and connected integrations: Docs MCP, Legacy Guild." {
		t.Fatalf("unexpected generated skill description: %q", parsedFrontmatter["description"])
	}
	// Confirm the digest in skills/list matches the served bytes.
	var listedDigest string
	for _, raw := range gres {
		res, _ := raw.(map[string]any)
		if res["uri"] == "skill://guild/SKILL.md" {
			listedDigest, _ = res["digest"].(string)
		}
	}
	if listedDigest != externalDigest([]byte(text)) {
		t.Fatalf("digest mismatch: listed %q served %q", listedDigest, externalDigest([]byte(text)))
	}

	domainRead := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": "skill://guild/domains/docs.md"})
	if domainRead.Error != nil {
		t.Fatalf("domain read error: %+v", domainRead.Error)
	}
	domainText := fmt.Sprint(domainRead.Result["contents"])
	if !strings.Contains(domainText, "docs_list_items") || strings.Contains(domainText, "secret_tool") {
		t.Fatalf("unexpected domain skill content: %s", domainText)
	}

	registryGet := callExternalMCP(t, srv, "/mcp", headers, "skills/get", map[string]any{"uri": "skill://registry/deploy-runbook/deploy-checklist/SKILL.md"})
	if registryGet.Error != nil {
		t.Fatalf("registry skills/get error: %+v", registryGet.Error)
	}
	registryGot, _ := registryGet.Result["skill"].(map[string]any)
	if registryGot["uri"] != "skill://registry/deploy-runbook/deploy-checklist/SKILL.md" {
		t.Fatalf("unexpected registry skills/get result: %+v", registryGet.Result)
	}
	legacyRegistryGet := callExternalMCP(t, srv, "/mcp", headers, "skills/get", map[string]any{"uri": "skill://registry/deploy-runbook/SKILL.md"})
	if legacyRegistryGet.Error == nil {
		t.Fatalf("expected error for registry skill URI without skill name")
	}
	registryRead := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": "skill://registry/deploy-runbook/deploy-checklist/SKILL.md"})
	if registryRead.Error != nil {
		t.Fatalf("registry read error: %+v", registryRead.Error)
	}
	if !strings.Contains(fmt.Sprint(registryRead.Result["contents"]), "Deploy checklist") {
		t.Fatalf("unexpected registry SKILL.md content: %+v", registryRead.Result)
	}
	guideRead := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": "skill://registry/deploy-runbook/deploy-checklist/references/guide.md"})
	if guideRead.Error != nil || !strings.Contains(fmt.Sprint(guideRead.Result["contents"]), "Read this before deploy") {
		t.Fatalf("unexpected registry guide read: err=%+v result=%+v", guideRead.Error, guideRead.Result)
	}
	missingRead := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": "skill://registry/deploy-runbook/deploy-checklist/nope.md"})
	if missingRead.Error == nil {
		t.Fatalf("expected error for missing registry file")
	}
	stub.mu.Lock()
	fileCallsBeforeTraversal := len(stub.skillFileCalls)
	stub.mu.Unlock()
	for _, badURI := range []string{
		"skill://registry/deploy-runbook/deploy-checklist/../SKILL.md",
		"skill://registry/deploy-runbook/deploy-checklist/%2e%2e/SKILL.md",
		"skill://registry/deploy-runbook/deploy-checklist/./SKILL.md",
		"skill://registry/deploy-runbook/deploy-checklist/%2e/SKILL.md",
	} {
		badRead := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": badURI})
		if badRead.Error == nil {
			t.Fatalf("expected invalid params for dot-segment path %q", badURI)
		}
		if code, _ := badRead.Error["code"].(float64); code != -32602 {
			t.Fatalf("dot-segment path %q expected -32602, got %+v", badURI, badRead.Error)
		}
	}
	stub.mu.Lock()
	fileCallsAfterTraversal := len(stub.skillFileCalls)
	stub.mu.Unlock()
	if fileCallsAfterTraversal != fileCallsBeforeTraversal {
		t.Fatalf("dot-segment paths must not reach file endpoint: before=%d after=%d", fileCallsBeforeTraversal, fileCallsAfterTraversal)
	}

	// Bundle file paths with spaces are percent-encoded in resource URIs and decoded on read.
	escapedURI := "skill://registry/deploy-runbook/deploy-checklist/references/guide%20notes.md"
	foundEscaped := false
	registryResources, _ := registryGot["resources"].([]any)
	for _, raw := range registryResources {
		res, _ := raw.(map[string]any)
		uri, _ := res["uri"].(string)
		if strings.Contains(uri, " ") {
			t.Fatalf("resource URI contains a raw space: %q", uri)
		}
		if uri == escapedURI {
			foundEscaped = true
		}
	}
	if !foundEscaped {
		t.Fatalf("registry resources missing escaped URI %q: %+v", escapedURI, registryResources)
	}
	spaceRead := callExternalMCP(t, srv, "/mcp", headers, "resources/read", map[string]any{"uri": escapedURI})
	if spaceRead.Error != nil || !strings.Contains(fmt.Sprint(spaceRead.Result["contents"]), "Guide with space") {
		t.Fatalf("unexpected escaped guide read: err=%+v result=%+v", spaceRead.Error, spaceRead.Result)
	}

	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.toolsListCalls == 0 || stub.skillsListCalls == 0 || len(stub.skillFileCalls) < 2 {
		t.Fatalf("expected Guild internal calls for tools/skills/files, got tools=%d skills=%d files=%v", stub.toolsListCalls, stub.skillsListCalls, stub.skillFileCalls)
	}
	foundDecodedPath := false
	for _, call := range stub.skillFileCalls {
		if call == "deploy-runbook:references/guide notes.md" {
			foundDecodedPath = true
		}
	}
	if !foundDecodedPath {
		t.Fatalf("expected decoded bundle path in internal file request, got %v", stub.skillFileCalls)
	}
	if stub.lastHeaders.Get("X-Guild-Org-ID") != org.orgID {
		t.Fatalf("expected forwarded identity headers, got %+v", stub.lastHeaders)
	}
}

func TestOpaqueOAuthTokenResolution(t *testing.T) {
	ctx := context.Background()
	store := newExternalTestStore(t)
	tdbPool := store.Pool()
	org := seedGatewayTestOrg(t, store)
	seedSharedIntegration(t, store, org.orgID, "docs", "Docs MCP", "org", nil, []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List docs", Class: "read"},
	})
	// The migration includes last_used_at; keep this test self-contained if applied earlier.
	if _, err := tdbPool.Exec(ctx, `ALTER TABLE oauth_mcp_tokens ADD COLUMN IF NOT EXISTS last_used_at TIMESTAMPTZ`); err != nil {
		t.Fatalf("ensure last_used_at column: %v", err)
	}

	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey: testExternalGatewayKey,
		URLPolicy:   mcp.URLPolicy{AllowPrivate: true},
	})

	insertToken := func(raw, kind string, expires time.Time, revoked bool, generation int, userID string) {
		t.Helper()
		familyID := crypto.UUIDv7()
		var revokedAt any
		if revoked {
			revokedAt = time.Now().Add(-time.Minute)
		}
		_, err := tdbPool.Exec(ctx, `
			INSERT INTO oauth_mcp_tokens (token_hash, kind, family_id, client_id, org_id, user_id, scope, auth_generation, expires_at, revoked_at)
			VALUES ($1, $2, $3::uuid, 'client-external-test', $4::uuid, $5::uuid, 'guild', $6, $7, $8)
		`, crypto.SHA256HexString(raw), kind, familyID, org.orgID, userID, generation, expires, revokedAt)
		if err != nil {
			t.Fatalf("insert oauth token: %v", err)
		}
	}
	postWithToken := func(token string, xAPIKey bool) *httptest.ResponseRecorder {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if xAPIKey {
			req.Header.Set("X-API-Key", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	valid := "gmo_valid_external_token"
	insertToken(valid, "access", time.Now().Add(time.Hour), false, 0, org.aliceID)
	ok := postWithToken(valid, false)
	if ok.Code != http.StatusOK {
		t.Fatalf("valid opaque token expected 200, got %d: %s", ok.Code, ok.Body.String())
	}
	if !strings.Contains(ok.Body.String(), "docs_list_items") {
		t.Fatalf("expected integration tool for token caller, got %s", ok.Body.String())
	}
	var lastUsedSet bool
	if err := tdbPool.QueryRow(ctx, `SELECT last_used_at IS NOT NULL FROM oauth_mcp_tokens WHERE token_hash = $1`, crypto.SHA256HexString(valid)).Scan(&lastUsedSet); err != nil {
		t.Fatalf("query last_used_at: %v", err)
	}
	if !lastUsedSet {
		t.Fatalf("expected successful token resolution to update last_used_at")
	}

	// The MCP access token is valid only for /mcp; other gateway routes reject it.
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/gateway/connections", ""},
		{http.MethodPost, "/v1/chat/completions", `{"model":"test","messages":[]}`},
	} {
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
		req.Header.Set("Authorization", "Bearer "+valid)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "invalid_token") {
			t.Fatalf("MCP token on %s expected 401 invalid_token, got %d: %s", route.path, rec.Code, rec.Body.String())
		}
	}

	// Moving the user to another org invalidates tokens issued for the old org.
	movedOrgID := crypto.UUIDv7()
	if _, err := tdbPool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Moved Org')`, movedOrgID); err != nil {
		t.Fatalf("insert moved org: %v", err)
	}
	if _, err := tdbPool.Exec(ctx, `UPDATE users SET org_id = $1 WHERE id = $2`, movedOrgID, org.aliceID); err != nil {
		t.Fatalf("move user org: %v", err)
	}
	if rec := postWithToken(valid, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token issued for old org expected 401 after org move, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := tdbPool.Exec(ctx, `UPDATE users SET org_id = $1 WHERE id = $2`, org.orgID, org.aliceID); err != nil {
		t.Fatalf("restore user org: %v", err)
	}

	expired := "gmo_expired_external_token"
	insertToken(expired, "access", time.Now().Add(-time.Minute), false, 0, org.aliceID)
	if rec := postWithToken(expired, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	revoked := "gmo_revoked_external_token"
	insertToken(revoked, "access", time.Now().Add(time.Hour), true, 0, org.aliceID)
	if rec := postWithToken(revoked, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := tdbPool.Exec(ctx, `UPDATE users SET auth_generation = 3 WHERE id = $1`, org.bobID); err != nil {
		t.Fatalf("bump auth generation: %v", err)
	}
	stale := "gmo_stale_generation_token"
	insertToken(stale, "access", time.Now().Add(time.Hour), false, 2, org.bobID)
	if rec := postWithToken(stale, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale auth_generation token expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	refresh := "gmo_refresh_kind_token"
	insertToken(refresh, "refresh", time.Now().Add(time.Hour), false, 0, org.aliceID)
	if rec := postWithToken(refresh, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh token used as bearer expected 401, got %d: %s", rec.Code, rec.Body.String())
	}

	xAPIKey := "gmo_x_api_key_token"
	insertToken(xAPIKey, "access", time.Now().Add(time.Hour), false, 0, org.aliceID)
	if rec := postWithToken(xAPIKey, true); rec.Code != http.StatusOK {
		t.Fatalf("opaque token in X-API-Key expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, err := tdbPool.Exec(ctx, `UPDATE users SET active = false WHERE id = $1`, org.aliceID); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	inactive := "gmo_inactive_user_token"
	insertToken(inactive, "access", time.Now().Add(time.Hour), false, 0, org.aliceID)
	rec := postWithToken(inactive, false)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("inactive user token expected 401/403, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMCPExternalProtocolVersionNegotiationAndInitializeInstructions(t *testing.T) {
	store := newExternalTestStore(t)
	org := seedGatewayTestOrg(t, store)
	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  testExternalGatewayKey,
		PublicOrigin: "https://guild.example.com",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	headers := signedExternalHeaders(org.orgID, org.aliceID, []string{"engineering"})

	discover, _ := callExternalMCPWithStatus(t, srv, "/mcp", headers, "server/discover", nil, "2026-07-28", http.StatusOK)
	if discover.Error != nil {
		t.Fatalf("supported version error: %+v", discover.Error)
	}

	unsupported, _ := callExternalMCPWithStatus(t, srv, "/mcp", headers, "server/discover", nil, "1900-01-01", http.StatusBadRequest)
	if unsupported.Error == nil {
		t.Fatalf("expected unsupported protocol version error")
	}
	if code, _ := unsupported.Error["code"].(float64); code != -32022 {
		t.Fatalf("expected error code -32022, got %+v", unsupported.Error)
	}
	data, _ := unsupported.Error["data"].(map[string]any)
	if data["requested"] != "1900-01-01" {
		t.Fatalf("unexpected requested version data: %+v", data)
	}
	supported, _ := data["supported"].([]any)
	if len(supported) < 2 || supported[0] != "2026-07-28" || supported[1] != "2025-03-26" {
		t.Fatalf("unexpected supported versions data: %+v", data)
	}

	headerOnly := headers.Clone()
	headerOnly.Set("MCP-Protocol-Version", "1900-01-01")
	headerUnsupported, _ := callExternalMCPWithStatus(t, srv, "/mcp", headerOnly, "server/discover", nil, "", http.StatusBadRequest)
	if headerUnsupported.Error == nil {
		t.Fatalf("expected unsupported header version error")
	}
	if code, _ := headerUnsupported.Error["code"].(float64); code != -32022 {
		t.Fatalf("expected error code -32022 for header-only version, got %+v", headerUnsupported.Error)
	}

	mismatchHeaders := headers.Clone()
	mismatchHeaders.Set("MCP-Protocol-Version", "2025-03-26")
	mismatchParams := map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}}
	mismatch, _ := callExternalMCPWithStatus(t, srv, "/mcp", mismatchHeaders, "server/discover", mismatchParams, "", http.StatusBadRequest)
	if mismatch.Error == nil {
		t.Fatalf("expected header mismatch error")
	}
	if code, _ := mismatch.Error["code"].(float64); code != -32020 {
		t.Fatalf("expected error code -32020 for header mismatch, got %+v", mismatch.Error)
	}

	legacyHeaders := headers.Clone()
	legacyHeaders.Set("MCP-Protocol-Version", "2025-03-26")
	initResult, _ := callExternalMCPWithStatus(t, srv, "/mcp", legacyHeaders, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "legacy-client", "version": "1.0.0"},
	}, "", http.StatusOK)
	if initResult.Error != nil {
		t.Fatalf("legacy initialize error: %+v", initResult.Error)
	}
	if initResult.Result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("unexpected initialize protocolVersion: %+v", initResult.Result)
	}
	initInstructions, _ := initResult.Result["instructions"].(string)
	for _, want := range []string{"Example Org", "skill://guild/SKILL.md"} {
		if !strings.Contains(initInstructions, want) {
			t.Fatalf("initialize instructions should contain %q, got %q", want, initInstructions)
		}
	}
	initServerInfo, _ := initResult.Result["serverInfo"].(map[string]any)
	if initServerInfo["title"] != "Guild MCP Gateway for Example Org" ||
		initServerInfo["description"] != "Unified MCP gateway for Example Org. Provides Guild workspace tools, connected integration domains, and Org Skills." ||
		initServerInfo["websiteUrl"] != "https://guild.example.com" ||
		initServerInfo["version"] != "dev" {
		t.Fatalf("unexpected initialize serverInfo: %+v", initServerInfo)
	}
	caps, _ := initResult.Result["capabilities"].(map[string]any)
	if _, ok := caps["resources"]; !ok {
		t.Fatalf("initialize must advertise resources capability, got %+v", caps)
	}
	if _, ok := caps["tools"]; !ok {
		t.Fatalf("initialize must advertise tools capability, got %+v", caps)
	}

	slugHeaders := headers.Clone()
	slugHeaders.Set("MCP-Protocol-Version", "2025-03-26")
	slugInit, _ := callExternalMCPWithStatus(t, srv, "/mcp/docs", slugHeaders, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "legacy-client", "version": "1.0.0"},
	}, "", http.StatusOK)
	slugCaps, _ := slugInit.Result["capabilities"].(map[string]any)
	if _, ok := slugCaps["resources"]; ok {
		t.Fatalf("integration-only endpoint must not advertise resources, got %+v", slugCaps)
	}
	if slugInit.Result["instructions"] != "This is the Guild MCP gateway for Example Org, serving the docs integration tools." {
		t.Fatalf("unexpected integration endpoint instructions: %+v", slugInit.Result["instructions"])
	}
	slugInfo, _ := slugInit.Result["serverInfo"].(map[string]any)
	if slugInfo["title"] != "Guild MCP Gateway for Example Org: docs" ||
		slugInfo["description"] != "MCP gateway for Example Org serving docs integration tools." {
		t.Fatalf("unexpected integration endpoint serverInfo: %+v", slugInfo)
	}
}

func TestMCPExternalUnauthorizedWWWAuthenticate(t *testing.T) {
	store := newExternalTestStore(t)
	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  testExternalGatewayKey,
		PublicOrigin: "https://guild.example.com",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	wantHeader := `Bearer resource_metadata="https://guild.example.com/.well-known/oauth-protected-resource/mcp", scope="guild"`
	for _, tc := range []struct {
		path string
		auth string
	}{
		{path: "/mcp"},
		{path: "/mcp/docs"},
		{path: "/mcp", auth: "Bearer gmo_invalid_token"},
		{path: "/mcp/docs", auth: "Bearer not-a-token"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Public-Origin", "https://attacker.example")
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s auth=%q expected 401, got %d: %s", tc.path, tc.auth, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != wantHeader {
			t.Fatalf("%s auth=%q WWW-Authenticate=%q want %q", tc.path, tc.auth, got, wantHeader)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-MCP route expected 401, got %d", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("non-MCP 401 must not include WWW-Authenticate, got %q", got)
	}

	fallbackSrv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey: testExternalGatewayKey,
		URLPolicy:   mcp.URLPolicy{AllowPrivate: true},
	})
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("X-Guild-Public-Origin", "https://attacker.example")
	rec = httptest.NewRecorder()
	fallbackSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("fallback origin request expected 401, got %d", rec.Code)
	}
	wantFallback := `Bearer scope="guild"`
	if got := rec.Header().Get("WWW-Authenticate"); got != wantFallback {
		t.Fatalf("fallback WWW-Authenticate=%q want %q", got, wantFallback)
	}
}

type countingSlogHandler struct {
	mu    sync.Mutex
	count int
}

func (h *countingSlogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *countingSlogHandler) Handle(_ context.Context, _ slog.Record) error {
	h.mu.Lock()
	h.count++
	h.mu.Unlock()
	return nil
}

func (h *countingSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countingSlogHandler) WithGroup(string) slog.Handler      { return h }

func (h *countingSlogHandler) reset() {
	h.mu.Lock()
	h.count = 0
	h.mu.Unlock()
}

func (h *countingSlogHandler) total() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

func TestMCPExternalDegradesWithoutGuildServer(t *testing.T) {
	t.Setenv("GUILD_SERVER_INTERNAL_URL", "")
	t.Setenv("GUILD_SERVICE_HOST", "")
	t.Setenv("GUILD_SERVICE_PORT", "")
	t.Setenv("GUILD_INTERNAL_KEY", "")

	store := newExternalTestStore(t)
	ctx := context.Background()
	org := seedGatewayTestOrg(t, store)
	seedSharedIntegration(t, store, org.orgID, "docs", "Docs MCP", "org", nil, []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List docs", Class: "read"},
		{Name: "secret_tool", Description: "Confirm docs action", Class: "read"},
	}, map[string]gateway.ToolCuration{
		"secret_tool": {Class: "read", AlwaysAsk: true},
	})
	var failingMu sync.Mutex
	failingCalls := 0
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failingMu.Lock()
		failingCalls++
		failingMu.Unlock()
		http.Error(w, "guild server down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)

	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:      testExternalGatewayKey,
		GuildServerURL:   failing.URL,
		GuildInternalKey: testGuildInternalKey,
		PublicOrigin:     "https://guild.example.com",
		URLPolicy:        mcp.URLPolicy{AllowPrivate: true},
	})
	headers := signedExternalHeaders(org.orgID, org.aliceID, []string{"engineering"})

	counter := &countingSlogHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(counter))
	t.Cleanup(func() { slog.SetDefault(previous) })

	counter.reset()
	list := callExternalMCP(t, srv, "/mcp", headers, "tools/list", nil)
	if list.Error != nil {
		t.Fatalf("tools/list should degrade, got error: %+v", list.Error)
	}
	if !strings.Contains(list.Raw, "docs_list_items") {
		t.Fatalf("tools/list missing integration tool while degraded: %s", list.Raw)
	}
	if strings.Contains(list.Raw, `"guild_`) {
		t.Fatalf("tools/list must omit guild tools while degraded: %s", list.Raw)
	}
	if got := counter.total(); got != 1 {
		t.Fatalf("expected one guild failure log per tools/list request, got %d", got)
	}

	counter.reset()
	skills := callExternalMCP(t, srv, "/mcp", headers, "skills/list", nil)
	if skills.Error != nil {
		t.Fatalf("skills/list should degrade, got error: %+v", skills.Error)
	}
	skillEntries, _ := skills.Result["skills"].([]any)
	if len(skillEntries) != 1 {
		t.Fatalf("skills/list should serve only the generated guild skill, got %+v", skillEntries)
	}
	onlySkill, _ := skillEntries[0].(map[string]any)
	if onlySkill["uri"] != "skill://guild/SKILL.md" {
		t.Fatalf("unexpected degraded skills/list entry: %+v", onlySkill)
	}
	if got := counter.total(); got != 1 {
		t.Fatalf("expected one guild failure log per skills/list request, got %d", got)
	}

	counter.reset()
	registryGet := callExternalMCP(t, srv, "/mcp", headers, "skills/get", map[string]any{
		"uri": "skill://registry/deploy-runbook/deploy-checklist/SKILL.md",
	})
	if registryGet.Error == nil {
		t.Fatalf("registry skills/get should return not found while degraded")
	}
	if code, _ := registryGet.Error["code"].(float64); code != -32602 {
		t.Fatalf("registry skills/get should return -32602, got %+v", registryGet.Error)
	}
	if got := counter.total(); got != 1 {
		t.Fatalf("expected one guild failure log per skills/get request, got %d", got)
	}

	counter.reset()
	guildCall := callExternalMCP(t, srv, "/mcp", headers, "tools/call", map[string]any{
		"name":      "guild_thread_history",
		"arguments": map[string]any{"chat_id": "chat-1"},
	})
	if guildCall.Error == nil {
		t.Fatalf("guild tool call should return a clear error while degraded")
	}
	msg := fmt.Sprint(guildCall.Error["message"])
	if !strings.Contains(strings.ToLower(msg), "guild") || !strings.Contains(strings.ToLower(msg), "unavailable") {
		t.Fatalf("guild tool call error is not clear: %q", msg)
	}
	if got := counter.total(); got != 1 {
		t.Fatalf("expected one guild failure log per tools/call request, got %d", got)
	}

	failingMu.Lock()
	if failingCalls == 0 {
		failingMu.Unlock()
		t.Fatalf("expected requests to the failing Guild stub")
	}
	failingBeforeIntegration := failingCalls
	failingMu.Unlock()

	counter.reset()
	integrationCall := callExternalMCP(t, srv, "/mcp", headers, "tools/call", map[string]any{
		"name":      "docs_secret_tool",
		"arguments": map[string]any{},
	})
	if integrationCall.Error == nil || !strings.Contains(fmt.Sprint(integrationCall.Error["message"]), "approval_required") {
		t.Fatalf("integration call must not depend on Guild server, got %+v", integrationCall)
	}
	failingMu.Lock()
	failingAfterIntegration := failingCalls
	failingMu.Unlock()
	if failingAfterIntegration != failingBeforeIntegration {
		t.Fatalf("integration tool call contacted Guild server: before=%d after=%d", failingBeforeIntegration, failingAfterIntegration)
	}
	if got := counter.total(); got != 0 {
		t.Fatalf("integration tool call must not log a Guild backend failure, got %d", got)
	}

	// Missing internal URL degrades the same way.
	noURLSrv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  testExternalGatewayKey,
		PublicOrigin: "https://guild.example.com",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	counter.reset()
	noURLList := callExternalMCP(t, noURLSrv, "/mcp", headers, "tools/list", nil)
	if noURLList.Error != nil || !strings.Contains(noURLList.Raw, "docs_list_items") || strings.Contains(noURLList.Raw, `"guild_`) {
		t.Fatalf("missing URL tools/list should degrade: err=%+v raw=%s", noURLList.Error, noURLList.Raw)
	}
	if got := counter.total(); got != 1 {
		t.Fatalf("expected one guild failure log for missing URL, got %d", got)
	}
	noURLSkills := callExternalMCP(t, noURLSrv, "/mcp", headers, "skills/list", nil)
	if noURLSkills.Error != nil {
		t.Fatalf("missing URL skills/list should degrade: %+v", noURLSkills.Error)
	}
	if entries, _ := noURLSkills.Result["skills"].([]any); len(entries) != 1 {
		t.Fatalf("missing URL skills/list should serve only generated skill, got %+v", entries)
	}
	noURLGet := callExternalMCP(t, noURLSrv, "/mcp", headers, "skills/get", map[string]any{
		"uri": "skill://registry/deploy-runbook/deploy-checklist/SKILL.md",
	})
	if noURLGet.Error == nil {
		t.Fatalf("missing URL registry skills/get should be not found")
	}
	noURLCall := callExternalMCP(t, noURLSrv, "/mcp", headers, "tools/call", map[string]any{
		"name":      "guild_thread_history",
		"arguments": map[string]any{},
	})
	if noURLCall.Error == nil || !strings.Contains(fmt.Sprint(noURLCall.Error["message"]), "not configured") {
		t.Fatalf("missing URL guild tool call should explain missing configuration, got %+v", noURLCall.Error)
	}

	// Missing internal key degrades using opaque token auth.
	noKeySrv := gateway.NewServer(store, gateway.ServerConfig{
		GuildServerURL: failing.URL,
		PublicOrigin:   "https://guild.example.com",
		URLPolicy:      mcp.URLPolicy{AllowPrivate: true},
	})
	token := "gmo_degrade_missing_key_token"
	familyID := crypto.UUIDv7()
	if _, err := store.Pool().Exec(ctx, `
		INSERT INTO oauth_mcp_tokens (token_hash, kind, family_id, client_id, org_id, user_id, scope, auth_generation, expires_at)
		VALUES ($1, 'access', $2::uuid, 'client-degrade-test', $3::uuid, $4::uuid, 'guild', 0, $5)
	`, crypto.SHA256HexString(token), familyID, org.orgID, org.aliceID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("insert missing-key oauth token: %v", err)
	}
	tokenHeaders := http.Header{"Authorization": []string{"Bearer " + token}}
	counter.reset()
	noKeyList := callExternalMCP(t, noKeySrv, "/mcp", tokenHeaders, "tools/list", nil)
	if noKeyList.Error != nil || !strings.Contains(noKeyList.Raw, "docs_list_items") || strings.Contains(noKeyList.Raw, `"guild_`) {
		t.Fatalf("missing key tools/list should degrade: err=%+v raw=%s", noKeyList.Error, noKeyList.Raw)
	}
	if got := counter.total(); got != 1 {
		t.Fatalf("expected one guild failure log for missing key, got %d", got)
	}
	noKeyCall := callExternalMCP(t, noKeySrv, "/mcp", tokenHeaders, "tools/call", map[string]any{
		"name":      "guild_thread_history",
		"arguments": map[string]any{},
	})
	if noKeyCall.Error == nil || !strings.Contains(fmt.Sprint(noKeyCall.Error["message"]), "internal key") {
		t.Fatalf("missing key guild tool call should explain missing key, got %+v", noKeyCall.Error)
	}
}

func TestMCPExternalSkillsListPagination(t *testing.T) {
	store := newExternalTestStore(t)
	org := seedGatewayTestOrg(t, store)
	seedSharedIntegration(t, store, org.orgID, "docs", "Docs MCP", "org", nil, []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List docs", Class: "read"},
	})
	stub := newExternalGuildStub(t)
	stub.mu.Lock()
	stub.extraSkills = 55
	stub.mu.Unlock()
	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:      testExternalGatewayKey,
		GuildServerURL:   stub.server.URL,
		GuildInternalKey: testGuildInternalKey,
		URLPolicy:        mcp.URLPolicy{AllowPrivate: true},
	})
	headers := signedExternalHeaders(org.orgID, org.aliceID, []string{"engineering"})

	seen := map[string]bool{}
	collectURIs := func(entries []any) {
		t.Helper()
		for _, raw := range entries {
			entry, _ := raw.(map[string]any)
			uri, _ := entry["uri"].(string)
			if uri == "" {
				t.Fatalf("skill entry missing uri: %+v", entry)
			}
			if seen[uri] {
				t.Fatalf("duplicate skill uri across pages: %s", uri)
			}
			seen[uri] = true
		}
	}

	page1 := callExternalMCP(t, srv, "/mcp", headers, "skills/list", nil)
	if page1.Error != nil {
		t.Fatalf("skills/list page 1 error: %+v", page1.Error)
	}
	entries1, _ := page1.Result["skills"].([]any)
	if len(entries1) != 50 {
		t.Fatalf("page 1 expected 50 skills, got %d", len(entries1))
	}
	nextCursor, _ := page1.Result["nextCursor"].(string)
	if nextCursor == "" {
		t.Fatalf("page 1 missing nextCursor: %+v", page1.Result)
	}
	collectURIs(entries1)

	page2 := callExternalMCP(t, srv, "/mcp", headers, "skills/list", map[string]any{"cursor": nextCursor})
	if page2.Error != nil {
		t.Fatalf("skills/list page 2 error: %+v", page2.Error)
	}
	entries2, _ := page2.Result["skills"].([]any)
	if len(entries2) != 7 {
		t.Fatalf("page 2 expected 7 skills, got %d", len(entries2))
	}
	if next, _ := page2.Result["nextCursor"].(string); next != "" {
		t.Fatalf("final page must not include nextCursor, got %q", next)
	}
	collectURIs(entries2)
	if len(seen) != 57 {
		t.Fatalf("expected 57 distinct skills across pages, got %d", len(seen))
	}
	for _, uri := range []string{
		"skill://guild/SKILL.md",
		"skill://registry/deploy-runbook/deploy-checklist/SKILL.md",
		"skill://registry/paged-skill-00/paged-skill-00/SKILL.md",
		"skill://registry/paged-skill-54/paged-skill-54/SKILL.md",
	} {
		if !seen[uri] {
			t.Fatalf("paginated listing missing %s", uri)
		}
	}

	invalid := callExternalMCP(t, srv, "/mcp", headers, "skills/list", map[string]any{"cursor": "not-a-cursor"})
	if invalid.Error == nil {
		t.Fatalf("expected invalid cursor error")
	}
	if code, _ := invalid.Error["code"].(float64); code != -32602 {
		t.Fatalf("invalid cursor expected -32602, got %+v", invalid.Error)
	}
}

func TestMCPExternalProtocol20260728RequestValidation(t *testing.T) {
	store := newExternalTestStore(t)
	org := seedGatewayTestOrg(t, store)
	stub := newExternalGuildStub(t)
	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:      testExternalGatewayKey,
		GuildServerURL:   stub.server.URL,
		GuildInternalKey: testGuildInternalKey,
		URLPolicy:        mcp.URLPolicy{AllowPrivate: true},
	})
	authHeaders := signedExternalHeaders(org.orgID, org.aliceID, []string{"engineering"})
	modernMeta := func() map[string]any {
		return map[string]any{"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}}
	}
	methodHeaders := func(method string) http.Header {
		h := authHeaders.Clone()
		h.Set("MCP-Protocol-Version", "2026-07-28")
		h.Set("Mcp-Method", method)
		return h
	}
	body := func(method string, params map[string]any) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	}
	assertRPCError := func(resp externalRPCResponse, wantCode float64) {
		t.Helper()
		if resp.Error == nil {
			t.Fatalf("expected JSON-RPC error code %v, got result %+v", wantCode, resp.Result)
		}
		if code, _ := resp.Error["code"].(float64); code != wantCode {
			t.Fatalf("expected error code %v, got %+v", wantCode, resp.Error)
		}
	}

	// Missing required protocol header.
	missingHeaderHeaders := authHeaders.Clone()
	missingHeaderHeaders.Set("Mcp-Method", "server/discover")
	resp, _ := callExternalMCPRaw(t, srv, "/mcp", missingHeaderHeaders, body("server/discover", modernMeta()), http.StatusBadRequest)
	assertRPCError(resp, -32020)

	// Missing required per-request metadata fields.
	h := methodHeaders("server/discover")
	noVersionParams := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/clientCapabilities": map[string]any{}}}
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", h, body("server/discover", noVersionParams), http.StatusBadRequest)
	assertRPCError(resp, -32602)
	noCapsParams := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28"}}
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", h, body("server/discover", noCapsParams), http.StatusBadRequest)
	assertRPCError(resp, -32602)
	noMetaParams := map[string]any{}
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", h, body("server/discover", noMetaParams), http.StatusBadRequest)
	assertRPCError(resp, -32602)

	// Missing or mismatched Mcp-Method.
	noMethodHeaders := authHeaders.Clone()
	noMethodHeaders.Set("MCP-Protocol-Version", "2026-07-28")
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", noMethodHeaders, body("server/discover", modernMeta()), http.StatusBadRequest)
	assertRPCError(resp, -32020)
	wrongMethodHeaders := methodHeaders("tools/list")
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", wrongMethodHeaders, body("server/discover", modernMeta()), http.StatusBadRequest)
	assertRPCError(resp, -32020)
	badMethodHeaders := methodHeaders("bad\x01method")
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", badMethodHeaders, body("server/discover", modernMeta()), http.StatusBadRequest)
	assertRPCError(resp, -32020)

	// Missing or mismatched Mcp-Name for tools/call.
	toolParams := modernMeta()
	toolParams["name"] = "guild_thread_history"
	toolParams["arguments"] = map[string]any{}
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", methodHeaders("tools/call"), body("tools/call", toolParams), http.StatusBadRequest)
	assertRPCError(resp, -32020)
	wrongNameHeaders := methodHeaders("tools/call")
	wrongNameHeaders.Set("Mcp-Name", "guild__thread_search")
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", wrongNameHeaders, body("tools/call", toolParams), http.StatusBadRequest)
	assertRPCError(resp, -32020)
	malformedNameHeaders := methodHeaders("tools/call")
	malformedNameHeaders.Set("Mcp-Name", "=?base64?***?=")
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", malformedNameHeaders, body("tools/call", toolParams), http.StatusBadRequest)
	assertRPCError(resp, -32020)

	// A Base64 sentinel Mcp-Name decodes and matches the body value.
	readParams := modernMeta()
	readParams["uri"] = "skill://guild/SKILL.md"
	encodedNameHeaders := methodHeaders("resources/read")
	encodedNameHeaders.Set("Mcp-Name", "=?base64?"+base64.StdEncoding.EncodeToString([]byte("skill://guild/SKILL.md"))+"?=")
	readResp, _ := callExternalMCPRaw(t, srv, "/mcp", encodedNameHeaders, body("resources/read", readParams), http.StatusOK)
	if readResp.Error != nil {
		t.Fatalf("base64 Mcp-Name read error: %+v", readResp.Error)
	}

	// Unknown modern method returns HTTP 404 with method-not-found.
	unknownHeaders := methodHeaders("unknown/method")
	resp, _ = callExternalMCPRaw(t, srv, "/mcp", unknownHeaders, body("unknown/method", modernMeta()), http.StatusNotFound)
	assertRPCError(resp, -32601)

	// Legacy initialize without modern headers/meta remains unchanged.
	initParams := map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "legacy-client", "version": "1.0.0"},
	}
	initResp, _ := callExternalMCPRaw(t, srv, "/mcp", authHeaders, body("initialize", initParams), http.StatusOK)
	if initResp.Error != nil {
		t.Fatalf("legacy initialize error: %+v", initResp.Error)
	}
	if initResp.Result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("unexpected legacy initialize protocolVersion: %+v", initResp.Result)
	}

	// Unknown legacy method keeps HTTP 200 JSON-RPC behavior.
	legacyUnknown, _ := callExternalMCPRaw(t, srv, "/mcp", authHeaders, body("legacy/unknown", map[string]any{}), http.StatusOK)
	assertRPCError(legacyUnknown, -32601)
}
