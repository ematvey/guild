package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/httpapi"
	"guild.dev/server/internal/mcp"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
)

type schemaRegistry struct {
	docs map[string]map[string]any
}

func loadProtocolSchemas(t *testing.T) *schemaRegistry {
	t.Helper()
	protoDir, err := filepath.Abs("../../../protocol")
	if err != nil {
		t.Fatalf("resolve protocol dir: %v", err)
	}
	reg := &schemaRegistry{docs: make(map[string]map[string]any)}
	for _, name := range []string{"rest.schema.json", "socket.schema.json"} {
		raw, err := os.ReadFile(filepath.Join(protoDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		reg.docs[name] = doc
	}
	return reg
}

func (r *schemaRegistry) resolveRef(currentFile, ref string) (string, map[string]any, error) {
	file := currentFile
	frag := ref
	if idx := strings.Index(ref, "#"); idx >= 0 {
		if idx > 0 {
			file = filepath.Base(ref[:idx])
		}
		frag = ref[idx+1:]
	}
	doc, ok := r.docs[file]
	if !ok {
		return "", nil, fmt.Errorf("unknown schema file %q in ref %q", file, ref)
	}
	frag = strings.TrimPrefix(frag, "/")
	if frag == "" {
		return file, doc, nil
	}
	var cur any = doc
	for _, part := range strings.Split(frag, "/") {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", nil, fmt.Errorf("ref %q: non-object at %q", ref, part)
		}
		next, exists := m[part]
		if !exists {
			return "", nil, fmt.Errorf("ref %q: missing segment %q", ref, part)
		}
		cur = next
	}
	out, ok := cur.(map[string]any)
	if !ok {
		return "", nil, fmt.Errorf("ref %q did not resolve to schema object", ref)
	}
	return file, out, nil
}

func (r *schemaRegistry) validateDef(file, defName string, val any) []string {
	doc, ok := r.docs[file]
	if !ok {
		return []string{fmt.Sprintf("unknown schema file %q", file)}
	}
	defs, _ := doc["$defs"].(map[string]any)
	schema, ok := defs[defName].(map[string]any)
	if !ok {
		return []string{fmt.Sprintf("unknown $def %s#%s", file, defName)}
	}
	return r.validate(file, schema, val, "$")
}

func (r *schemaRegistry) validate(file string, schema map[string]any, val any, path string) []string {
	if schema == nil {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		targetFile, targetSchema, err := r.resolveRef(file, ref)
		if err != nil {
			return []string{fmt.Sprintf("%s: %v", path, err)}
		}
		return r.validate(targetFile, targetSchema, val, path)
	}

	var errs []string

	if c, hasConst := schema["const"]; hasConst {
		if fmt.Sprintf("%#v", val) != fmt.Sprintf("%#v", c) {
			errs = append(errs, fmt.Sprintf("%s: got %#v, want const %#v", path, val, c))
			return errs
		}
	}

	if enumRaw, ok := schema["enum"].([]any); ok {
		matched := false
		for _, allowed := range enumRaw {
			if fmt.Sprintf("%#v", val) == fmt.Sprintf("%#v", allowed) {
				matched = true
				break
			}
		}
		if !matched {
			errs = append(errs, fmt.Sprintf("%s: value %#v not in enum %v", path, val, enumRaw))
		}
	}

	if allOf, ok := schema["allOf"].([]any); ok {
		for _, sub := range allOf {
			if sm, ok := sub.(map[string]any); ok {
				errs = append(errs, r.validate(file, sm, val, path)...)
			}
		}
	}

	if anyOf, ok := schema["anyOf"].([]any); ok {
		matched := false
		var sampleErrs []string
		for _, sub := range anyOf {
			sm, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			subErrs := r.validate(file, sm, val, path)
			if len(subErrs) == 0 {
				matched = true
				break
			}
			if len(sampleErrs) == 0 || len(subErrs) < len(sampleErrs) {
				sampleErrs = subErrs
			}
		}
		if !matched {
			errs = append(errs, fmt.Sprintf("%s: failed anyOf (closest: %s)", path, strings.Join(sampleErrs, "; ")))
		}
	}

	if oneOf, ok := schema["oneOf"].([]any); ok {
		matched := 0
		var bestErrs []string
		// Prefer matching discriminant "type" if present so error messages stay crisp.
		valObj, valIsObj := val.(map[string]any)
		valType, _ := valObj["type"].(string)
		for _, sub := range oneOf {
			sm, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			subErrs := r.validate(file, sm, val, path)
			if len(subErrs) == 0 {
				matched++
				continue
			}
			if valIsObj && valType != "" {
				if resolvedFile, resolved, err := r.maybeResolve(file, sm); err == nil {
					_ = resolvedFile
					if props, ok := resolved["properties"].(map[string]any); ok {
						if tProp, ok := props["type"].(map[string]any); ok {
							if tConst, ok := tProp["const"].(string); ok && tConst == valType {
								bestErrs = subErrs
								continue
							}
						}
					}
				}
			}
			if len(bestErrs) == 0 || len(subErrs) < len(bestErrs) {
				bestErrs = subErrs
			}
		}
		if matched != 1 {
			errs = append(errs, fmt.Sprintf("%s: matched %d oneOf branches (want 1; details: %s)", path, matched, strings.Join(bestErrs, "; ")))
		}
	}

	if typeSpec, hasType := schema["type"]; hasType {
		if !matchesJSONType(typeSpec, val) {
			errs = append(errs, fmt.Sprintf("%s: got %T (%v), want type %v", path, val, val, typeSpec))
			return errs
		}
	}

	switch v := val.(type) {
	case map[string]any:
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, reqField := range reqRaw {
				key, _ := reqField.(string)
				if _, exists := v[key]; !exists {
					errs = append(errs, fmt.Sprintf("%s: missing required property %q", path, key))
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		addl, hasAddl := schema["additionalProperties"]
		for k, fv := range v {
			if pSchema, ok := props[k].(map[string]any); ok {
				errs = append(errs, r.validate(file, pSchema, fv, path+"."+k)...)
			} else if hasAddl {
				switch a := addl.(type) {
				case bool:
					if !a {
						errs = append(errs, fmt.Sprintf("%s.%s: unexpected additional property", path, k))
					}
				case map[string]any:
					errs = append(errs, r.validate(file, a, fv, path+"."+k)...)
				}
			}
		}
	case []any:
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for i, elem := range v {
				errs = append(errs, r.validate(file, itemSchema, elem, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	}

	return errs
}

func (r *schemaRegistry) maybeResolve(file string, schema map[string]any) (string, map[string]any, error) {
	if ref, ok := schema["$ref"].(string); ok {
		return r.resolveRef(file, ref)
	}
	return file, schema, nil
}

func matchesJSONType(typeSpec any, val any) bool {
	checkOne := func(t string) bool {
		switch t {
		case "null":
			return val == nil
		case "boolean":
			_, ok := val.(bool)
			return ok
		case "string":
			_, ok := val.(string)
			return ok
		case "number":
			_, ok := val.(float64)
			return ok
		case "integer":
			f, ok := val.(float64)
			return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
		case "object":
			_, ok := val.(map[string]any)
			return ok
		case "array":
			_, ok := val.([]any)
			return ok
		default:
			return true
		}
	}
	switch ts := typeSpec.(type) {
	case string:
		return checkOne(ts)
	case []any:
		for _, item := range ts {
			if s, ok := item.(string); ok && checkOne(s) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

// TestProtocolSchemaContracts validates live HTTP responses and live WebSocket ServerFrames
// emitted by httpapi.NewApp against protocol/rest.schema.json and protocol/socket.schema.json.
// Any missing required field (such as Agent.team_ids / Agent.can_manage / Agent.owner_label),
// null array, wrong field type, or extra disallowed property fails this test immediately.
func TestProtocolSchemaContracts(t *testing.T) {
	schemas := loadProtocolSchemas(t)

	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	objStore := s3.NewMemoryStore()
	fx := testutil.Seed0715Fixture(t, pool, objStore)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	// Seed rich entities across all tables so every REST response and WS frame has real rows.
	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, teamID, fx.OrgID); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, fx.AliceUserID); err != nil {
		t.Fatalf("seed team_member: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO agent_access (agent_id, team_id, level) VALUES ($1, $2, 'read')`, fx.LegacyAgentID, teamID); err != nil {
		t.Fatalf("seed agent_access: %v", err)
	}
	personalAgentID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools, tools_mode, generative_ui, visibility, is_personal, status, resources)
		 VALUES ($1, $2, $3, 'Personal Assistant', 'Personal agent', 'claude-sonnet-4', '["thread_history"]'::jsonb, 'selected', true, 'private', true, 'active', '{}'::jsonb)`,
		personalAgentID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed personal agent: %v", err)
	}
	runID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, summary, tokens, internal, created_at)
		 VALUES ($1, $2, $3, $4, 'message', 'succeeded', 'Completed summary', 420, false, now())`,
		runID, fx.LegacyAgentID, fx.AliceUserID, fx.AgentThreadID); err != nil {
		t.Fatalf("seed agent_run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO usage_events (id, org_id, user_id, team_id, chat_id, model, input_tokens, output_tokens, created_at)
		 VALUES ($1, $2, $3, $4, $5, 'claude-sonnet-4', 1200, 350, now())`,
		crypto.UUIDv7(), fx.OrgID, fx.AliceUserID, teamID, fx.ChatID); err != nil {
		t.Fatalf("seed usage_event: %v", err)
	}
	machineID := "workstation-contract-a"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label, os, os_version, app_version)
		 VALUES ($1, $2, $3, 'WORKSTATION-A', 'linux', '6.8', '0.8.0')`,
		machineID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	projectID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, user_id, org_id, name, folder, machine_id)
		 VALUES ($1, $2, $3, 'Contract Project', '/home/user/project', $4)`,
		projectID, fx.AliceUserID, fx.OrgID, machineID); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-contract-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	a2a := newMockA2AServer()
	defer a2a.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	var srv *httptest.Server
	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	cfg.Kagent.URL = a2a.srv.URL
	cfg.Kagent.PersonalAgent = "kagent/guild-managed"
	cfg.Kagent.ManagedAgent = &config.ManagedAgentConfig{
		Target:                "kagent/guild-managed",
		Harness:               "adk-hooks",
		ModelConfig:           "platform-model",
		GuildTools:            "guild-tools",
		OrganizationMCPServer: "org-mcp",
	}

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-contract", Commit: "01234567"},
		pool,
		objStore,
		masterKey,
		nil,
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithK8sManager(newRichMockK8sRegistry()),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
		httpapi.WithPushSender(&noopPushSender{}),
		httpapi.WithRoutinePollInterval(30*time.Second),
	)
	if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		app.Close(shutCtx)
	}()

	srv = httptest.NewServer(app)
	defer srv.Close()
	cfg.APIURL = srv.URL
	cfg.SelfBaseURL = srv.URL

	token, _, _ := performOIDCLogin(t, srv.URL, fx.OrgID)

	// Publish one skill so skill_catalog and GET /api/v1/skills have populated rows.
	skillPayload, _ := json.Marshal(map[string]any{
		"slug":        "contract-skill",
		"description": "Skill for schema validation",
		"body":        "# Contract Skill\n\nInstructions.",
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/skills", bytes.NewReader(skillPayload))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatalf("seed skill: %v", err)
	} else {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("seed skill status=%d body=%s", resp.StatusCode, string(raw))
		}
	}

	getJSON := func(t *testing.T, path string) any {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, resp.StatusCode, string(raw))
		}
		var out any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("GET %s: invalid JSON: %v (raw=%s)", path, err, string(raw))
		}
		return out
	}

	assertDef := func(t *testing.T, label, file, def string, val any) {
		t.Helper()
		if errs := schemas.validateDef(file, def, val); len(errs) > 0 {
			raw, _ := json.Marshal(val)
			t.Errorf("%s failed %s#/$defs/%s:\n  - %s\npayload=%s", label, file, def, strings.Join(errs, "\n  - "), string(raw))
		}
	}

	t.Run("RESTContracts", func(t *testing.T) {
		// /api/v1/auth/me -> UserInfo
		assertDef(t, "GET /api/v1/auth/me", "rest.schema.json", "UserInfo", getJSON(t, "/api/v1/auth/me"))

		// /api/v1/agents -> {agents: Agent[]}
		agentsBody := getJSON(t, "/api/v1/agents").(map[string]any)
		agentsList := agentsBody["agents"].([]any)
		if len(agentsList) < 2 {
			t.Fatalf("expected >= 2 agents, got %d", len(agentsList))
		}
		for i, a := range agentsList {
			assertDef(t, fmt.Sprintf("GET /api/v1/agents[%d]", i), "rest.schema.json", "Agent", a)
		}

		// /api/v1/agents/{id} -> {agent: Agent}
		agentDetail := getJSON(t, "/api/v1/agents/"+fx.LegacyAgentID).(map[string]any)
		assertDef(t, "GET /api/v1/agents/{id}.agent", "rest.schema.json", "Agent", agentDetail["agent"])

		// /api/v1/agents/{id}/threads -> {threads: AgentThread[]}
		agentThreads := getJSON(t, "/api/v1/agents/"+fx.LegacyAgentID+"/threads").(map[string]any)["threads"].([]any)
		if len(agentThreads) == 0 {
			t.Fatalf("expected >= 1 agent thread")
		}
		for i, th := range agentThreads {
			assertDef(t, fmt.Sprintf("GET /api/v1/agents/{id}/threads[%d]", i), "rest.schema.json", "AgentThread", th)
		}

		// /api/v1/runs & /api/v1/runs/{id} -> AgentRun
		runsList := getJSON(t, "/api/v1/runs").(map[string]any)["runs"].([]any)
		if len(runsList) == 0 {
			t.Fatalf("expected >= 1 run")
		}
		for i, run := range runsList {
			assertDef(t, fmt.Sprintf("GET /api/v1/runs[%d]", i), "rest.schema.json", "AgentRun", run)
		}
		runDetail := getJSON(t, "/api/v1/runs/"+runID).(map[string]any)
		assertDef(t, "GET /api/v1/runs/{id}.run", "rest.schema.json", "AgentRun", runDetail["run"])

		// /api/v1/activity/conversations & /{id} -> ActivityConversationRow & ConversationSnapshot
		convs := getJSON(t, "/api/v1/activity/conversations").(map[string]any)["conversations"].([]any)
		if len(convs) == 0 {
			t.Fatalf("expected >= 1 activity conversation")
		}
		for i, c := range convs {
			assertDef(t, fmt.Sprintf("GET /api/v1/activity/conversations[%d]", i), "rest.schema.json", "ActivityConversationRow", c)
		}
		assertDef(t, "GET /api/v1/activity/conversations/{id}", "rest.schema.json", "ConversationSnapshot",
			getJSON(t, "/api/v1/activity/conversations/"+fx.ChatID))

		// /api/v1/threads -> {chats: Chat[]}
		chats := getJSON(t, "/api/v1/threads").(map[string]any)["chats"].([]any)
		if len(chats) == 0 {
			t.Fatalf("expected >= 1 chat")
		}
		for i, ch := range chats {
			assertDef(t, fmt.Sprintf("GET /api/v1/threads[%d]", i), "rest.schema.json", "Chat", ch)
		}

		// /api/v1/apps & /api/v1/apps/{id} -> App
		appsList := getJSON(t, "/api/v1/apps").(map[string]any)["apps"].([]any)
		if len(appsList) == 0 {
			t.Fatalf("expected >= 1 app")
		}
		for i, a := range appsList {
			assertDef(t, fmt.Sprintf("GET /api/v1/apps[%d]", i), "rest.schema.json", "App", a)
		}
		appDetail := getJSON(t, "/api/v1/apps/"+fx.AppID).(map[string]any)
		assertDef(t, "GET /api/v1/apps/{id}.app", "rest.schema.json", "App", appDetail["app"])

		// /api/v1/skills -> {items: SkillCatalogItem[], installs?: SkillInstall[]}
		skillsBody := getJSON(t, "/api/v1/skills").(map[string]any)
		skillItems, _ := skillsBody["items"].([]any)
		if len(skillItems) == 0 {
			t.Fatalf("expected >= 1 skill, body=%v", skillsBody)
		}
		for i, it := range skillItems {
			assertDef(t, fmt.Sprintf("GET /api/v1/skills.items[%d]", i), "rest.schema.json", "SkillCatalogItem", it)
		}
		if rawInstalls, ok := skillsBody["installs"]; ok {
			if installs, ok := rawInstalls.([]any); ok {
				for i, inst := range installs {
					assertDef(t, fmt.Sprintf("GET /api/v1/skills.installs[%d]", i), "rest.schema.json", "SkillInstall", inst)
				}
			} else {
				t.Errorf("GET /api/v1/skills.installs: expected array, got %T", rawInstalls)
			}
		}

		// /api/v1/projects -> {projects: Project[]}
		projs := getJSON(t, "/api/v1/projects").(map[string]any)["projects"].([]any)
		if len(projs) == 0 {
			t.Fatalf("expected >= 1 project")
		}
		for i, p := range projs {
			assertDef(t, fmt.Sprintf("GET /api/v1/projects[%d]", i), "rest.schema.json", "Project", p)
		}

		// /api/v1/machines -> {machines: MachineInfo[]}
		machines := getJSON(t, "/api/v1/machines").(map[string]any)["machines"].([]any)
		if len(machines) == 0 {
			t.Fatalf("expected >= 1 machine")
		}
		for i, m := range machines {
			assertDef(t, fmt.Sprintf("GET /api/v1/machines[%d]", i), "rest.schema.json", "MachineInfo", m)
		}

		// /api/v1/threads/{id}/events -> {events: ThreadEventRow[]}
		evBody := getJSON(t, "/api/v1/threads/"+fx.ChatID+"/events").(map[string]any)
		evs, _ := evBody["events"].([]any)
		if len(evs) == 0 {
			t.Fatalf("expected >= 1 thread event")
		}
		for i, ev := range evs {
			assertDef(t, fmt.Sprintf("GET /api/v1/threads/{id}/events[%d]", i), "rest.schema.json", "ThreadEventRow", ev)
		}

		// Control Center kagent registry, managed-assistant, org, and usage endpoints return 200 with non-null arrays.
		reg := getJSON(t, "/api/v1/control/org/assistant-registry").(map[string]any)
		for _, arrField := range []string{"agents", "harnesses", "modelConfigs"} {
			if _, ok := reg[arrField].([]any); !ok {
				t.Errorf("GET /api/v1/control/org/assistant-registry.%s: want JSON array, got %T", arrField, reg[arrField])
			}
		}
		inspected := getJSON(t, "/api/v1/control/org/assistant-registry/"+mockManagedAgentUID).(map[string]any)
		for _, arrField := range []string{"guildToolServers", "guildTools", "tools", "egressPolicies", "conditions"} {
			if _, ok := inspected[arrField].([]any); !ok {
				t.Errorf("GET /api/v1/control/org/assistant-registry/{uid}.%s: want JSON array, got %T", arrField, inspected[arrField])
			}
		}
		managed := getJSON(t, "/api/v1/control/org/managed-assistant").(map[string]any)
		if enabled, _ := managed["enabled"].(bool); !enabled {
			t.Errorf("GET /api/v1/control/org/managed-assistant: want enabled=true, got %v", managed)
		}
		usageBody := getJSON(t, "/api/v1/usage?group_by=user").(map[string]any)
		if _, ok := usageBody["rows"].([]any); !ok {
			t.Errorf("GET /api/v1/usage.rows: want JSON array, got %T", usageBody["rows"])
		}
		_ = getJSON(t, "/api/v1/usage/summary")
		_ = getJSON(t, "/api/v1/usage/series?bucket=day")
		_ = getJSON(t, "/api/v1/org")
		_ = getJSON(t, "/api/v1/org/settings")
		_ = getJSON(t, "/api/v1/admin/users")
		_ = getJSON(t, "/api/v1/admin/teams")

		// /api/v1/access/{kind}/{id}, /people, /teams -> AccessList, AccessPerson, AccessTeam
		assertDef(t, "GET /api/v1/access/agent/{id}", "rest.schema.json", "AccessList",
			getJSON(t, "/api/v1/access/agent/"+fx.LegacyAgentID))
		assertDef(t, "GET /api/v1/access/app/{id}", "rest.schema.json", "AccessList",
			getJSON(t, "/api/v1/access/app/"+fx.AppID))
		for i, p := range getJSON(t, "/api/v1/access/people").(map[string]any)["people"].([]any) {
			assertDef(t, fmt.Sprintf("GET /api/v1/access/people[%d]", i), "rest.schema.json", "AccessPerson", p)
		}
		for i, tm := range getJSON(t, "/api/v1/access/teams").(map[string]any)["teams"].([]any) {
			assertDef(t, fmt.Sprintf("GET /api/v1/access/teams[%d]", i), "rest.schema.json", "AccessTeam", tm)
		}
	})

	t.Run("WebSocketServerFrames", func(t *testing.T) {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws"
		dialSync := func(t *testing.T, surface string, syncFrame map[string]any, expectedTypes []string, waitForSyncDone bool) {
			t.Helper()
			tReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
			tReq.Header.Set("Authorization", "Bearer "+token)
			tResp, err := http.DefaultClient.Do(tReq)
			if err != nil {
				t.Fatalf("POST /api/v1/ws/ticket: %v", err)
			}
			var ticketBody struct {
				Ticket string `json:"ticket"`
			}
			_ = json.NewDecoder(tResp.Body).Decode(&ticketBody)
			tResp.Body.Close()
			if ticketBody.Ticket == "" {
				t.Fatalf("empty ws ticket (status=%d)", tResp.StatusCode)
			}
			conn, _, err := websocket.DefaultDialer.Dial(wsURL+"?ticket="+ticketBody.Ticket+"&surface="+surface, nil)
			if err != nil {
				t.Fatalf("dial ws (%s): %v", surface, err)
			}
			defer conn.Close()
			if err := conn.WriteJSON(syncFrame); err != nil {
				t.Fatalf("write sync (%s): %v", surface, err)
			}
			seen := make(map[string]int)
			allSeen := func() bool {
				for _, want := range expectedTypes {
					if seen[want] == 0 {
						return false
					}
				}
				return true
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("read ws (%s): %v (seen=%v)", surface, err, seen)
				}
				var frame map[string]any
				if err := json.Unmarshal(raw, &frame); err != nil {
					t.Fatalf("unmarshal ws frame (%s): %v", surface, err)
				}
				ft, _ := frame["type"].(string)
				seen[ft]++
				assertDef(t, fmt.Sprintf("ws[%s] %s", surface, ft), "socket.schema.json", "ServerFrame", frame)
				if waitForSyncDone {
					if ft == "sync_done" {
						break
					}
				} else if allSeen() {
					break
				}
			}
			for _, want := range expectedTypes {
				if seen[want] == 0 {
					t.Errorf("ws[%s] did not emit expected frame %q (seen=%v)", surface, want, seen)
				}
			}
		}

		dialSync(t, "work", map[string]any{
			"type":    "sync",
			"chat_id": fx.ChatID,
		}, []string{
			"sync_begin", "workspace_identity", "member_profile",
			"thread_list", "archived_thread_list", "agent_list",
			"routine_list", "app_list", "skill_catalog",
			"project_list", "machine_list", "thread_state", "sync_done",
		}, true)

		dialSync(t, "control", map[string]any{
			"type":             "sync",
			"activity_list":    map[string]any{"period": "7d", "query": "", "background": true, "limit": 50},
			"activity_chat_id": fx.ChatID,
			"run_id":           runID,
		}, []string{
			"workspace_identity", "member_profile",
			"agent_list", "routine_list", "app_list", "skill_catalog",
			"activity_list", "activity_conversation", "activity_run",
		}, false)
	})

	t.Run("ControlCenterAdminOnlyAccess", func(t *testing.T) {
		oidcSrv.SetProfile(testutil.MockOIDCProfile{
			Subject:       "kc-contract-member",
			Email:         "bob@example.com",
			EmailVerified: true,
			Name:          "Bob Member",
			Roles:         []string{},
			Groups:        []string{"/engineering"},
		})
		memberToken, _, _ := performOIDCLogin(t, srv.URL, fx.OrgID)

		doStatus := func(method, path, bearer string, hdrs map[string]string) int {
			t.Helper()
			req, err := http.NewRequest(method, srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			for k, v := range hdrs {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
			defer resp.Body.Close()
			return resp.StatusCode
		}

		// Non-admin member is blocked (403) from Control Center API routes and WS tickets.
		for _, tc := range []struct {
			method string
			path   string
			hdrs   map[string]string
		}{
			{http.MethodGet, "/api/v1/control/agents", nil},
			{http.MethodGet, "/api/v1/control/skills", nil},
			{http.MethodGet, "/api/v1/control/apps", nil},
			{http.MethodGet, "/api/v1/control/org", nil},
			{http.MethodGet, "/api/v1/control/usage", nil},
			{http.MethodPost, "/api/v1/control/ws/ticket", nil},
			{http.MethodPost, "/api/v1/ws/ticket", map[string]string{"X-Guild-Client-Surface": "control"}},
			{http.MethodPost, "/api/v1/ws/ticket?surface=control", nil},
		} {
			if st := doStatus(tc.method, tc.path, memberToken, tc.hdrs); st != http.StatusForbidden {
				t.Errorf("non-admin %s %s = %d, want 403", tc.method, tc.path, st)
			}
		}

		// Non-admin member cannot upgrade a Control Center WS even with a generic/work ticket.
		mintReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
		mintReq.Header.Set("Authorization", "Bearer "+memberToken)
		mintResp, err := http.DefaultClient.Do(mintReq)
		if err != nil || mintResp.StatusCode != http.StatusOK {
			t.Fatalf("mint member work ticket failed: err=%v status=%v", err, mintResp)
		}
		var t1 struct{ Ticket string `json:"ticket"` }
		_ = json.NewDecoder(mintResp.Body).Decode(&t1)
		mintResp.Body.Close()
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		if conn, resp, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+t1.Ticket+"&surface=control", nil); err == nil {
			conn.Close()
			t.Fatalf("expected non-admin /api/v1/ws?surface=control upgrade to fail")
		} else if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("non-admin /api/v1/ws?surface=control status = %v, want 403", resp)
		}

		mintReq2, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
		mintReq2.Header.Set("Authorization", "Bearer "+memberToken)
		mintResp2, _ := http.DefaultClient.Do(mintReq2)
		var t2 struct{ Ticket string `json:"ticket"` }
		_ = json.NewDecoder(mintResp2.Body).Decode(&t2)
		mintResp2.Body.Close()
		if conn, resp, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/control/ws?ticket="+t2.Ticket, nil); err == nil {
			conn.Close()
			t.Fatalf("expected non-admin /api/v1/control/ws upgrade to fail")
		} else if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("non-admin /api/v1/control/ws status = %v, want 403", resp)
		}

		// Non-admin member can still check /api/v1/control/auth/me (so Control Center renders access denied)
		// and use normal Work routes.
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/v1/control/auth/me"},
			{http.MethodGet, "/api/v1/control/health"},
			{http.MethodGet, "/api/v1/work/threads"},
			{http.MethodGet, "/api/v1/work/skills"},
			{http.MethodGet, "/api/v1/work/apps"},
			{http.MethodPost, "/api/v1/work/ws/ticket"},
		} {
			if st := doStatus(tc.method, tc.path, memberToken, nil); st != http.StatusOK {
				t.Errorf("non-admin %s %s = %d, want 200", tc.method, tc.path, st)
			}
		}

		// Admin continues to access Control Center API and WS normally.
		if st := doStatus(http.MethodGet, "/api/v1/control/agents", token, nil); st != http.StatusOK {
			t.Errorf("admin GET /api/v1/control/agents = %d, want 200", st)
		}
		adminTicketReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/control/ws/ticket", nil)
		adminTicketReq.Header.Set("Authorization", "Bearer "+token)
		adminTicketResp, err := http.DefaultClient.Do(adminTicketReq)
		if err != nil || adminTicketResp.StatusCode != http.StatusOK {
			t.Fatalf("admin POST /api/v1/control/ws/ticket failed: err=%v resp=%v", err, adminTicketResp)
		}
		var at struct{ Ticket string `json:"ticket"` }
		_ = json.NewDecoder(adminTicketResp.Body).Decode(&at)
		adminTicketResp.Body.Close()
		conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/control/ws?ticket="+at.Ticket, nil)
		if err != nil {
			t.Fatalf("admin /api/v1/control/ws dial failed: %v", err)
		}
		conn.Close()

		// Signed Control Center iframe page URLs (/apps/{id}/page?sig=...) work without Authorization
		// header when minted by an admin via page_link, while unsigned /apps/{id}/page stays blocked.
		if st := doStatus(http.MethodGet, "/api/v1/control/apps/"+fx.AppID+"/page", "", nil); st != http.StatusUnauthorized {
			t.Errorf("unsigned GET /api/v1/control/apps/{id}/page = %d, want 401", st)
		}
		pageLinkReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/control/apps/"+fx.AppID+"/page_link", nil)
		pageLinkReq.Header.Set("Authorization", "Bearer "+token)
		pageLinkResp, err := http.DefaultClient.Do(pageLinkReq)
		if err != nil || pageLinkResp.StatusCode != http.StatusOK {
			t.Fatalf("admin GET /api/v1/control/apps/{id}/page_link failed: err=%v resp=%v", err, pageLinkResp)
		}
		var pl struct {
			Path string `json:"path"`
		}
		_ = json.NewDecoder(pageLinkResp.Body).Decode(&pl)
		pageLinkResp.Body.Close()
		if pl.Path == "" {
			t.Fatalf("expected non-empty signed page_link path")
		}
		// Rewrite Work/base /api/v1/apps/... path to /api/v1/control/apps/... as Control Center AppFrame does.
		ctrlPageURL := strings.Replace(pl.Path, "/api/v1/apps/", "/api/v1/control/apps/", 1)
		if st := doStatus(http.MethodGet, ctrlPageURL, "", nil); st != http.StatusOK {
			t.Errorf("signed GET %s = %d, want 200", ctrlPageURL, st)
		}
	})
}
