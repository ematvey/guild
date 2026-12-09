package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/httpapi"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/mcp"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
)

// richMockK8sRegistry implements kagent.K8sRegistryClient with realistic managed + external
// kagent Agents, AgentTemplates, Harnesses, ModelConfigs, and RemoteMCPServers.
type richMockK8sRegistry struct {
	mu          sync.Mutex
	agents      map[string]*kagent.K8sAgentCRD
	templates   map[string]*kagent.K8sAgentTemplateCRD
	harnesses   map[string]*kagent.K8sHarnessCRD
	models      []kagent.K8sModelConfigCRD
	mcpServers  []kagent.K8sRemoteMCPServerCRD
}

const (
	mockManagedAgentUID  = "11111111-1111-4111-8111-111111111111"
	mockExternalAgentUID = "22222222-2222-4222-8222-222222222222"
)

func newRichMockK8sRegistry() *richMockK8sRegistry {
	m := &richMockK8sRegistry{
		agents:    make(map[string]*kagent.K8sAgentCRD),
		templates: make(map[string]*kagent.K8sAgentTemplateCRD),
		harnesses: make(map[string]*kagent.K8sHarnessCRD),
	}
	m.harnesses["adk-hooks"] = &kagent.K8sHarnessCRD{
		Metadata: kagent.K8sObjectMeta{
			Name:            "adk-hooks",
			Namespace:       "kagent",
			UID:             "33333333-3333-4333-8333-333333333333",
			ResourceVersion: "1",
			Annotations: map[string]string{
				kagent.LifecycleHooksCapabilityAnnotation: `["firstPrompt","successfulTurn"]`,
			},
		},
	}
	m.models = []kagent.K8sModelConfigCRD{
		{Metadata: kagent.K8sObjectMeta{Name: "platform-model", Namespace: "kagent", UID: "44444444-4444-4444-8444-444444444444"}},
	}
	var mcpSrv kagent.K8sRemoteMCPServerCRD
	_ = json.Unmarshal([]byte(`{
		"metadata": {"name": "org-mcp", "namespace": "kagent", "uid": "55555555-5555-4555-8555-555555555555"},
		"status": {"discoveredTools": [
			{"name": "search_docs", "description": "Search organization docs"},
			{"name": "update_ticket", "description": "Update an issue ticket"}
		]}
	}`), &mcpSrv)
	m.mcpServers = []kagent.K8sRemoteMCPServerCRD{mcpSrv}
	m.templates["guild-managed"] = &kagent.K8sAgentTemplateCRD{
		Metadata: kagent.K8sObjectMeta{
			Name:            "guild-managed",
			Namespace:       "kagent",
			UID:             "66666666-6666-4666-8666-666666666666",
			ResourceVersion: "1",
			Annotations:     map[string]string{kagent.GuildAgentOwnerAnnotation: "kagent/guild-managed"},
		},
		Spec: kagent.K8sAgentTemplateSpec{
			SystemPrompt: "You are a helpful organization assistant.",
			ModelConfig:  &kagent.K8sNamedRef{Name: "platform-model"},
			Tools: []kagent.K8sToolBinding{
				{
					MCP: &kagent.K8sMCPToolBinding{
						Server: &kagent.K8sMCPServerRef{Name: "guild-tools"},
						Tools:  []string{"thread_history", "skill_read"},
					},
				},
			},
		},
	}
	var managed kagent.K8sAgentCRD
	_ = json.Unmarshal([]byte(`{
		"metadata": {
			"name": "guild-managed",
			"namespace": "kagent",
			"uid": "`+mockManagedAgentUID+`",
			"resourceVersion": "1",
			"annotations": {
				"guild.dev/managed-agent": "kagent/guild-managed",
				"guild.dev/display-name": "Guild Assistant"
			}
		},
		"spec": {
			"harnessRef": {"name": "adk-hooks"},
			"template": {"ref": {"name": "guild-managed"}}
		},
		"status": {
			"desiredRevision": "rev-1",
			"latestSuccessfulRevision": "rev-1",
			"conditions": [{"type": "Ready", "status": "True", "reason": "Reconciled", "message": "Agent is ready"}]
		}
	}`), &managed)
	m.agents["guild-managed"] = &managed

	var external kagent.K8sAgentCRD
	_ = json.Unmarshal([]byte(`{
		"metadata": {
			"name": "external-helper",
			"namespace": "kagent",
			"uid": "`+mockExternalAgentUID+`",
			"resourceVersion": "1"
		},
		"spec": {
			"harnessRef": {"name": "adk-hooks"},
			"template": {
				"inline": {
					"systemPrompt": "External helper prompt.",
					"modelConfig": {"name": "platform-model"}
				}
			}
		},
		"status": {
			"desiredRevision": "rev-2",
			"latestSuccessfulRevision": "rev-2",
			"conditions": [{"type": "Ready", "status": "True", "reason": "Reconciled"}]
		}
	}`), &external)
	m.agents["external-helper"] = &external
	return m
}

func (m *richMockK8sRegistry) GetAgent(_ context.Context, _, name string) (*kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.agents[name]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, nil
}
func (m *richMockK8sRegistry) GetAgentTemplate(_ context.Context, _, name string) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		cp := *t
		return &cp, nil
	}
	return nil, nil
}
func (m *richMockK8sRegistry) GetHarness(_ context.Context, _, name string) (*kagent.K8sHarnessCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.harnesses[name]; ok {
		cp := *h
		return &cp, nil
	}
	return nil, nil
}
func (m *richMockK8sRegistry) ListHarnesses(_ context.Context, _ string) ([]kagent.K8sHarnessCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]kagent.K8sHarnessCRD, 0, len(m.harnesses))
	for _, h := range m.harnesses {
		out = append(out, *h)
	}
	return out, nil
}
func (m *richMockK8sRegistry) PatchAgentHarness(_ context.Context, _, name, _, harnessName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.agents[name]; ok {
		a.Spec.HarnessRef = &struct {
			Name string `json:"name"`
		}{Name: harnessName}
	}
	return nil
}
func (m *richMockK8sRegistry) PatchAgentTemplatePrompt(_ context.Context, _, name, _, prompt string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		t.Spec.SystemPrompt = prompt
	}
	return nil
}
func (m *richMockK8sRegistry) CompactionCommand(_ context.Context, _ string) (string, error) {
	return "/compact", nil
}
func (m *richMockK8sRegistry) ListAgents(_ context.Context, _ string) ([]kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]kagent.K8sAgentCRD, 0, len(m.agents))
	for _, a := range m.agents {
		out = append(out, *a)
	}
	return out, nil
}
func (m *richMockK8sRegistry) ListModelConfigs(_ context.Context, _ string) ([]kagent.K8sModelConfigCRD, error) {
	return append([]kagent.K8sModelConfigCRD(nil), m.models...), nil
}
func (m *richMockK8sRegistry) ListRemoteMCPServers(_ context.Context, _ string) ([]kagent.K8sRemoteMCPServerCRD, error) {
	return append([]kagent.K8sRemoteMCPServerCRD(nil), m.mcpServers...), nil
}
func (m *richMockK8sRegistry) CreateAgent(_ context.Context, _ string, a *kagent.K8sAgentCRD) (*kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *a
	if cp.Metadata.UID == "" {
		cp.Metadata.UID = "uid-" + cp.Metadata.Name
	}
	m.agents[cp.Metadata.Name] = &cp
	return &cp, nil
}
func (m *richMockK8sRegistry) CreateAgentTemplate(_ context.Context, _ string, tmpl *kagent.K8sAgentTemplateCRD) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *tmpl
	m.templates[cp.Metadata.Name] = &cp
	return &cp, nil
}
func (m *richMockK8sRegistry) PatchAgentJSON(_ context.Context, _, name string, _ []map[string]any) (*kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.agents[name]; ok {
		cp := *a
		return &cp, nil
	}
	return nil, nil
}
func (m *richMockK8sRegistry) PatchAgentTemplateJSON(_ context.Context, _, name string, _ []map[string]any) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		cp := *t
		return &cp, nil
	}
	return nil, nil
}

type browserAuditRecorder struct {
	http.ResponseWriter
	code int
}

func (s *browserAuditRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}
func (s *browserAuditRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return s.ResponseWriter.(http.Hijacker).Hijack()
}
func (s *browserAuditRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// TestFullAppBrowserSmoke exercises the entire Work client (/) and Control Center (/control/)
// in real Chromium via agent-browser across admin and non-admin member views, asserting zero
// uncaught errors, zero console errors, zero HTTP >= 400 API responses, and non-blank renders.
func TestFullAppBrowserSmoke(t *testing.T) {
	if os.Getenv("GUILD_BROWSER_SMOKE") != "1" {
		t.Skip("set GUILD_BROWSER_SMOKE=1 to run full-app Chromium smoke test")
	}

	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	objStore := s3.NewMemoryStore()
	fx := testutil.Seed0715Fixture(t, pool, objStore)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	// Seed rich data across every subsystem: private personal agent, archived agent, team,
	// team access grant, agent_run, usage_event, project, machine, and personal routine.
	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Platform')`,
		teamID, fx.OrgID); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`,
		teamID, fx.AliceUserID); err != nil {
		t.Fatalf("seed team_member: %v", err)
	}
	personalAgentID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools, tools_mode, generative_ui, visibility, is_personal, status, resources)
		 VALUES ($1, $2, $3, 'Personal Assistant', 'Personal agent', 'claude-sonnet-4', '["thread_history"]'::jsonb, 'selected', true, 'private', true, 'active', '{}'::jsonb)`,
		personalAgentID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed personal agent: %v", err)
	}
	archivedAgentID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools, tools_mode, generative_ui, visibility, is_personal, status, resources)
		 VALUES ($1, $2, $3, 'Archived Ops', 'Old archived agent', 'claude-sonnet-4', '[]'::jsonb, 'selected', false, 'private', false, 'archived', '{}'::jsonb)`,
		archivedAgentID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed archived agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_access (agent_id, team_id, level) VALUES ($1, $2, 'read')`,
		fx.LegacyAgentID, teamID); err != nil {
		t.Fatalf("seed agent_access: %v", err)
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
	machineID := "workstation-a"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label, os, os_version, app_version)
		 VALUES ($1, $2, $3, 'WORKSTATION-A', 'linux', '6.8', '0.8.0')`,
		machineID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	projectID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, user_id, org_id, name, folder, machine_id)
		 VALUES ($1, $2, $3, 'Demo Project', '/home/user/demo', $4)`,
		projectID, fx.AliceUserID, fx.OrgID, machineID); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	a2a := newMockA2AServer()
	defer a2a.Close()

	mcpUpstream, _ := newMockMCPServer()
	defer mcpUpstream.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	baseURL := fmt.Sprintf("http://localhost:%d", port)

	repoRoot, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, baseURL, oidcSrv)
	cfg.Kagent.URL = a2a.srv.URL
	cfg.Kagent.PersonalAgent = "kagent/guild-managed"
	cfg.MCPGatewayURL = mcpUpstream.URL
	cfg.MCPAllowPrivate = true
	cfg.Kagent.ManagedAgent = &config.ManagedAgentConfig{
		Target:                "kagent/guild-managed",
		Harness:               "adk-hooks",
		ModelConfig:           "platform-model",
		GuildTools:            "guild-tools",
		OrganizationMCPServer: "org-mcp",
	}
	cfg.WebDistDir = filepath.Join(repoRoot, "client", "dist")
	cfg.ControlDistDir = filepath.Join(repoRoot, "controlcenter", "dist")

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-smoke", Commit: "01234567"},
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

	var httpMu sync.Mutex
	var badResponses []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &browserAuditRecorder{ResponseWriter: w, code: 200}
		app.ServeHTTP(rw, r)
		if strings.HasPrefix(r.URL.Path, "/api/") && rw.code >= 400 {
			// Expected 401 before login is ignored by clearing before route assertions.
			httpMu.Lock()
			badResponses = append(badResponses, fmt.Sprintf("%s %s -> %d", r.Method, r.URL.RequestURI(), rw.code))
			httpMu.Unlock()
		}
	})
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// Seed a skill via API after OIDC login so /skills/<slug> has a real published skill.
	adminBearer, _, _ := performOIDCLogin(t, baseURL, fx.OrgID)
	skillBody, _ := json.Marshal(map[string]any{
		"slug":        "demo-skill",
		"description": "A test skill for browser verification",
		"body":        "# Demo Skill\n\nFollow these steps.",
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/skills", bytes.NewReader(skillBody))
	req.Header.Set("Authorization", "Bearer "+adminBearer)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatalf("seed skill: %v", err)
	} else {
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("seed skill status = %d", resp.StatusCode)
		}
		resp.Body.Close()
	}

	checkRoutes := func(t *testing.T, sessionName string, profile testutil.MockOIDCProfile, routes []string) {
		t.Helper()
		oidcSrv.SetProfile(profile)
		uniqueSession := fmt.Sprintf("%s-%d", sessionName, time.Now().UnixNano())
		runAB := func(args ...string) string {
			cmd := exec.CommandContext(ctx, "agent-browser", args...)
			cmd.Env = append(os.Environ(), "AGENT_BROWSER_SESSION="+uniqueSession)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("agent-browser %v error (%v): %s", args, err, string(out))
			}
			return string(out)
		}
		defer func() { _ = runAB("close") }()

		// Sign in through real browser OIDC callback.
		openOut := runAB("open", baseURL+routes[0])
		runAB("wait", "--load", "networkidle")
		time.Sleep(1200 * time.Millisecond)
		snap := runAB("snapshot", "-i")
		if !strings.Contains(snap, "Continue with SSO") {
			t.Fatalf("[%s] expected SSO button on initial load (openOut=%q), got:\n%s\nurl=%s\nerrors=%s\nconsole=%s\ntext=%s\nbad=%v",
				sessionName, openOut, snap,
				strings.TrimSpace(runAB("get", "url")),
				strings.TrimSpace(runAB("errors", "--json")),
				strings.TrimSpace(runAB("console", "--json")),
				strings.TrimSpace(runAB("eval", "document.body.innerHTML.slice(0, 400)")),
				badResponses)
		}
		runAB("find", "role", "button", "click", "--name", "Continue with SSO")
		runAB("wait", "--load", "networkidle")
		time.Sleep(800 * time.Millisecond)
		authURL := strings.TrimSpace(runAB("get", "url"))
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Fatalf("parse auth url %q: %v", authURL, err)
		}
		state := parsed.Query().Get("state")
		if state == "" {
			t.Fatalf("[%s] missing state in auth url %q (snap=%s)", sessionName, authURL, runAB("snapshot", "-i"))
		}
		runAB("open", baseURL+"/api/v1/auth/oidc/callback?code=mock-code&state="+url.QueryEscape(state))
		runAB("wait", "--load", "networkidle")
		time.Sleep(1200 * time.Millisecond)
		// Mark users onboarded so Work routes render their actual views instead of redirecting to /onboard.
		_, _ = pool.Exec(ctx, `UPDATE users SET onboarded_at = COALESCE(onboarded_at, now())`)
		afterText := strings.TrimSpace(runAB("eval", "document.body.innerText.slice(0, 200)"))
		if strings.Contains(afterText, "Continue with SSO") {
			t.Fatalf("[%s] OIDC callback did not sign in: url=%s text=%s bad=%v",
				sessionName, strings.TrimSpace(runAB("get", "url")), afterText, badResponses)
		}

		for _, route := range routes {
			httpMu.Lock()
			badResponses = nil
			httpMu.Unlock()
			runAB("errors", "--clear")
			runAB("console", "--clear")

			runAB("open", baseURL+route)
			runAB("wait", "--load", "networkidle")
			time.Sleep(1000 * time.Millisecond)

			urlNow := strings.TrimSpace(runAB("get", "url"))
			errJSON := strings.TrimSpace(runAB("errors", "--json"))
			conJSON := strings.TrimSpace(runAB("console", "--json"))
			text := strings.TrimSpace(runAB("eval", "document.body.innerText.slice(0, 240)"))

			var errEnvelope struct {
				Data struct {
					Errors []any `json:"errors"`
				} `json:"data"`
			}
			_ = json.Unmarshal([]byte(errJSON), &errEnvelope)

			var conEnvelope struct {
				Data struct {
					Messages []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"messages"`
				} `json:"data"`
			}
			_ = json.Unmarshal([]byte(conJSON), &conEnvelope)
			var consoleErrors []string
			for _, m := range conEnvelope.Data.Messages {
				if m.Type == "error" {
					consoleErrors = append(consoleErrors, m.Text)
				}
			}

			httpMu.Lock()
			bad := append([]string(nil), badResponses...)
			httpMu.Unlock()

			if text == `""` || text == "" || strings.Contains(text, "Continue with SSO") {
				t.Errorf("[%s] route %s (landed %s) blank or unauthenticated: text=%s", sessionName, route, urlNow, text)
			}
			if len(errEnvelope.Data.Errors) > 0 {
				t.Errorf("[%s] route %s (landed %s) uncaught page errors: %s", sessionName, route, urlNow, errJSON)
			}
			if len(consoleErrors) > 0 {
				t.Errorf("[%s] route %s (landed %s) console errors: %v", sessionName, route, urlNow, consoleErrors)
			}
			if len(bad) > 0 {
				t.Errorf("[%s] route %s (landed %s) HTTP >= 400 responses: %v", sessionName, route, urlNow, bad)
			}
			t.Logf("[%s] OK %-46s -> %-46s | %s", sessionName, route, strings.TrimPrefix(urlNow, baseURL), strings.ReplaceAll(text, "\n", " / "))
		}
	}

	adminProfile := testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	}

	adminControlRoutes := []string{
		"/control/",
		"/control/agents",
		"/control/agents/" + fx.LegacyAgentID,
		"/control/agents/" + fx.LegacyAgentID + "/threads",
		"/control/agents/" + fx.LegacyAgentID + "/routines",
		"/control/agents/" + fx.LegacyAgentID + "/activity",
		"/control/agents/" + fx.LegacyAgentID + "/settings",
		"/control/agents/" + personalAgentID,
		"/control/agents/" + personalAgentID + "/settings",
		"/control/activity",
		"/control/runs/" + runID,
		"/control/sessions/" + fx.ChatID,
		"/control/skills",
		"/control/skills/demo-skill",
		"/control/skills/activity",
		"/control/skills/new",
		"/control/apps",
		"/control/apps/" + fx.AppID,
		"/control/settings/guild-agents",
		"/control/settings/guild-agents/new",
		"/control/settings/guild-agents/" + mockManagedAgentUID + "/overview",
		"/control/settings/guild-agents/" + mockManagedAgentUID + "/tools",
		"/control/settings/guild-agents/" + mockManagedAgentUID + "/hooks",
		"/control/settings/guild-agents/" + mockExternalAgentUID + "/overview",
		"/control/settings/managed-assistant",
		"/control/settings/workspace",
		"/control/settings/users",
		"/control/settings/users/" + fx.AliceUserID,
		"/control/settings/teams",
		"/control/settings/teams/" + teamID,
		"/control/settings/usage",
	}

	adminWorkRoutes := []string{
		"/chats",
		"/chats/new",
		"/thread/" + fx.ChatID,
		"/project/" + projectID,
		"/project/" + projectID + "/new",
		"/agents/" + personalAgentID + "/routines",
		"/skills",
		"/skills/demo-skill",
		"/skills/activity",
		"/skills/new",
		"/apps",
		"/apps/" + fx.AppID,
		"/settings/account",
		"/settings/appearance",
		"/settings/notifications",
		"/settings/mcp",
		"/settings/machine",
		"/settings/about",
		"/device",
		"/onboard",
		"/install",
	}

	memberProfile := testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-member",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Member",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	}
	memberWorkRoutes := []string{
		"/chats",
		"/chats/new",
		"/skills",
		"/apps",
		"/settings/account",
	}
	memberControlDeniedRoutes := []string{
		"/control/",
		"/control/agents",
		"/control/skills",
	}

	t.Run("AdminControlCenter", func(t *testing.T) {
		checkRoutes(t, "guild-smoke-admin-cc", adminProfile, adminControlRoutes)
	})
	t.Run("AdminWorkClient", func(t *testing.T) {
		checkRoutes(t, "guild-smoke-admin-work", adminProfile, adminWorkRoutes)
	})
	t.Run("AdminWorkLiveChatTurn", func(t *testing.T) {
		oidcSrv.SetProfile(adminProfile)
		uniqueSession := fmt.Sprintf("guild-smoke-chat-%d", time.Now().UnixNano())
		runAB := func(args ...string) string {
			cmd := exec.CommandContext(ctx, "agent-browser", args...)
			cmd.Env = append(os.Environ(), "AGENT_BROWSER_SESSION="+uniqueSession)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("agent-browser %v error (%v): %s", args, err, string(out))
			}
			return string(out)
		}
		defer func() { _ = runAB("close") }()

		runAB("open", baseURL+"/chats/new")
		runAB("wait", "--load", "networkidle")
		time.Sleep(1000 * time.Millisecond)
		runAB("find", "role", "button", "click", "--name", "Continue with SSO")
		runAB("wait", "--load", "networkidle")
		time.Sleep(600 * time.Millisecond)
		parsed, err := url.Parse(strings.TrimSpace(runAB("get", "url")))
		if err != nil || parsed.Query().Get("state") == "" {
			t.Fatalf("missing OIDC state: %v", err)
		}
		runAB("open", baseURL+"/api/v1/auth/oidc/callback?code=mock-code&state="+url.QueryEscape(parsed.Query().Get("state")))
		runAB("wait", "--load", "networkidle")
		time.Sleep(1000 * time.Millisecond)
		_, _ = pool.Exec(ctx, `UPDATE users SET onboarded_at = COALESCE(onboarded_at, now())`)

		httpMu.Lock()
		badResponses = nil
		httpMu.Unlock()
		runAB("errors", "--clear")
		runAB("console", "--clear")

		runAB("open", baseURL+"/chats/new")
		runAB("wait", "--load", "networkidle")
		time.Sleep(1000 * time.Millisecond)
		runAB("find", "role", "textbox", "fill", "Hello browser smoke test")
		runAB("press", "Enter")

		// Wait up to 8 seconds for the streamed kagent assistant reply to appear.
		var finalText string
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			finalText = strings.TrimSpace(runAB("eval", "document.body.innerText"))
			if strings.Contains(finalText, "Hello from kagent!") {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		if !strings.Contains(finalText, "Hello from kagent!") {
			t.Fatalf("expected streamed assistant reply 'Hello from kagent!' in DOM, got: %s", finalText)
		}
		errJSON := strings.TrimSpace(runAB("errors", "--json"))
		if !strings.Contains(errJSON, `"errors":[]`) {
			t.Errorf("live chat turn produced page errors: %s", errJSON)
		}
		httpMu.Lock()
		bad := append([]string(nil), badResponses...)
		httpMu.Unlock()
		if len(bad) > 0 {
			t.Errorf("live chat turn produced HTTP >= 400 responses: %v", bad)
		}
	})
	t.Run("MemberWorkAndControlDenied", func(t *testing.T) {
		checkRoutes(t, "guild-smoke-member-work", memberProfile, memberWorkRoutes)

		oidcSrv.SetProfile(memberProfile)
		uniqueSession := fmt.Sprintf("guild-smoke-member-cc-%d", time.Now().UnixNano())
		runAB := func(args ...string) string {
			cmd := exec.CommandContext(ctx, "agent-browser", args...)
			cmd.Env = append(os.Environ(), "AGENT_BROWSER_SESSION="+uniqueSession)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("agent-browser %v error (%v): %s", args, err, string(out))
			}
			return string(out)
		}
		defer func() { _ = runAB("close") }()

		runAB("open", baseURL+"/control/")
		runAB("wait", "--load", "networkidle")
		time.Sleep(1000 * time.Millisecond)
		runAB("find", "role", "button", "click", "--name", "Continue with SSO")
		runAB("wait", "--load", "networkidle")
		time.Sleep(600 * time.Millisecond)
		parsed, err := url.Parse(strings.TrimSpace(runAB("get", "url")))
		if err != nil || parsed.Query().Get("state") == "" {
			t.Fatalf("missing OIDC state: %v", err)
		}
		runAB("open", baseURL+"/api/v1/auth/oidc/callback?code=mock-code&state="+url.QueryEscape(parsed.Query().Get("state")))
		runAB("wait", "--load", "networkidle")
		time.Sleep(1000 * time.Millisecond)

		for _, route := range memberControlDeniedRoutes {
			httpMu.Lock()
			badResponses = nil
			httpMu.Unlock()
			runAB("errors", "--clear")
			runAB("console", "--clear")
			runAB("open", baseURL+route)
			runAB("wait", "--load", "networkidle")
			time.Sleep(800 * time.Millisecond)
			text := strings.TrimSpace(runAB("eval", "document.body.innerText"))
			if !strings.Contains(text, "Admin access required") {
				t.Errorf("non-admin route %s did not show 'Admin access required': %s", route, text)
			}
			if strings.Contains(text, "Conversations & routines") {
				t.Errorf("non-admin route %s leaked Control Center navigation: %s", route, text)
			}
			errJSON := strings.TrimSpace(runAB("errors", "--json"))
			if !strings.Contains(errJSON, `"errors":[]`) {
				t.Errorf("non-admin route %s had page errors: %s", route, errJSON)
			}
			httpMu.Lock()
			bad := append([]string(nil), badResponses...)
			httpMu.Unlock()
			if len(bad) > 0 {
				t.Errorf("non-admin route %s triggered unexpected API >= 400 calls: %v", route, bad)
			}
		}
	})
}
