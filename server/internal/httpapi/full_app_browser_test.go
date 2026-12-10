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
	"strconv"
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

// richMockK8sRegistry implements a stateful kagent.K8sRegistryClient supporting
// RFC 6902 JSON Patch mutations on Agents and AgentTemplates so real browser E2E
// saves (tools, hooks, display names, prompts, provisioning) persist across reloads.
type richMockK8sRegistry struct {
	mu         sync.Mutex
	agents     map[string]*kagent.K8sAgentCRD
	templates  map[string]*kagent.K8sAgentTemplateCRD
	harnesses  map[string]*kagent.K8sHarnessCRD
	models     []kagent.K8sModelConfigCRD
	mcpServers []kagent.K8sRemoteMCPServerCRD
	rvSeq      int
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
		rvSeq:     10,
	}
	m.harnesses["adk-hooks"] = &kagent.K8sHarnessCRD{
		Metadata: kagent.K8sObjectMeta{
			Name:            "adk-hooks",
			Namespace:       "kagent",
			UID:             "33333333-3333-4333-8333-333333333333",
			ResourceVersion: "1",
			Annotations: map[string]string{
				kagent.LifecycleHooksCapabilityAnnotation: "v1",
				kagent.LifecycleEgressPolicyAnnotation:    "hindsight-mcp",
			},
		},
	}
	m.models = []kagent.K8sModelConfigCRD{
		{Metadata: kagent.K8sObjectMeta{Name: "platform-model", Namespace: "kagent", UID: "44444444-4444-4444-8444-444444444444"}},
	}
	var orgMCP, guildToolsMCP, machineReadMCP, machineWriteMCP kagent.K8sRemoteMCPServerCRD
	_ = json.Unmarshal([]byte(`{
		"metadata": {"name": "org-mcp", "namespace": "kagent", "uid": "55555555-5555-4555-8555-555555555555"},
		"status": {"discoveredTools": [
			{"name": "search_docs", "description": "Search organization docs"},
			{"name": "update_ticket", "description": "Update an issue ticket"}
		]}
	}`), &orgMCP)
	_ = json.Unmarshal([]byte(`{
		"metadata": {"name": "guild-tools", "namespace": "kagent", "uid": "55555555-5555-4555-8555-555555555556"},
		"status": {"discoveredTools": [
			{"name": "thread_history", "description": "Read earlier thread messages"},
			{"name": "skill_read", "description": "Read published skills"},
			{"name": "app_call_function", "description": "Invoke an app data function"}
		]}
	}`), &guildToolsMCP)
	_ = json.Unmarshal([]byte(`{
		"metadata": {"name": "guild-machine-tools", "namespace": "kagent", "uid": "55555555-5555-4555-8555-555555555557"}
	}`), &machineReadMCP)
	_ = json.Unmarshal([]byte(`{
		"metadata": {"name": "guild-machine-tools-write", "namespace": "kagent", "uid": "55555555-5555-4555-8555-555555555558"}
	}`), &machineWriteMCP)
	m.mcpServers = []kagent.K8sRemoteMCPServerCRD{orgMCP, guildToolsMCP, machineReadMCP, machineWriteMCP}

	// Seed guild-managed with retired pre-v0.8 machine tool names (project_read_text,
	// project_write_text, project_execute) so the Control Center Tools browser E2E test
	// directly verifies migrating legacy bindings via the UI Save button.
	m.templates["guild-managed"] = &kagent.K8sAgentTemplateCRD{
		Metadata: kagent.K8sObjectMeta{
			Name:            "guild-managed",
			Namespace:       "kagent",
			UID:             "66666666-6666-4666-8666-666666666666",
			ResourceVersion: "1",
			Annotations:     map[string]string{kagent.GuildAgentOwnerAnnotation: "kagent/guild-managed"},
		},
		Spec: kagent.K8sAgentTemplateSpec{
			Description:  "Guild Assistant",
			SystemPrompt: kagent.CompileGuildSystemPrompt(kagent.DefaultManagedPrompt, ""),
			ModelConfig:  &kagent.K8sNamedRef{Name: "platform-model"},
			Tools: []kagent.K8sToolBinding{
				{
					MCP: &kagent.K8sMCPToolBinding{
						Server: &kagent.K8sMCPServerRef{Kind: "RemoteMCPServer", Name: "guild-machine-tools"},
						Tools:  []string{"project_status", "project_read_text"},
					},
				},
				{
					MCP: &kagent.K8sMCPToolBinding{
						Server:          &kagent.K8sMCPServerRef{Kind: "RemoteMCPServer", Name: "guild-machine-tools-write"},
						Tools:           []string{"project_write_text", "project_execute"},
						RequireApproval: true,
					},
				},
				{
					MCP: &kagent.K8sMCPToolBinding{
						Server: &kagent.K8sMCPServerRef{Kind: "RemoteMCPServer", Name: "guild-tools"},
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
				"guild.dev/display-name": "Guild Assistant",
				"lifecycle.agent.dev/events": "{\"firstPrompt\":true,\"successfulTurn\":false}"
			}
		},
		"spec": {
			"harnessRef": {"name": "adk-hooks"},
			"template": {"ref": {"name": "guild-managed"}},
			"egressPolicyRefs": [{"name": "hindsight-mcp"}]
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

func (m *richMockK8sRegistry) nextRV() string {
	m.rvSeq++
	return strconv.Itoa(m.rvSeq)
}

func unescapeJSONPointerToken(tok string) string {
	tok = strings.ReplaceAll(tok, "~1", "/")
	tok = strings.ReplaceAll(tok, "~0", "~")
	return tok
}

func applyJSONPatchOps(doc any, ops []map[string]any) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return err
	}
	for _, op := range ops {
		kind, _ := op["op"].(string)
		path, _ := op["path"].(string)
		val := op["value"]
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("invalid json patch path %q", path)
		}
		parts := strings.Split(path[1:], "/")
		for i := range parts {
			parts[i] = unescapeJSONPointerToken(parts[i])
		}
		if kind == "test" {
			cur := any(root)
			for _, seg := range parts {
				mp, ok := cur.(map[string]any)
				if !ok {
					return fmt.Errorf("test path %q missing parent", path)
				}
				cur = mp[seg]
			}
			a, _ := json.Marshal(cur)
			b, _ := json.Marshal(val)
			if string(a) != string(b) {
				return fmt.Errorf("test failed at %q: got %s want %s", path, string(a), string(b))
			}
			continue
		}
		parent := root
		for _, seg := range parts[:len(parts)-1] {
			next, ok := parent[seg].(map[string]any)
			if !ok || next == nil {
				next = map[string]any{}
				parent[seg] = next
			}
			parent = next
		}
		leaf := parts[len(parts)-1]
		switch kind {
		case "add", "replace":
			parent[leaf] = val
		case "remove":
			delete(parent, leaf)
		default:
			return fmt.Errorf("unsupported patch op %q", kind)
		}
	}
	updated, err := json.Marshal(root)
	if err != nil {
		return err
	}
	// Reset struct via zero-out + unmarshal so removed map entries don't linger.
	switch v := doc.(type) {
	case *kagent.K8sAgentCRD:
		*v = kagent.K8sAgentCRD{}
	case *kagent.K8sAgentTemplateCRD:
		*v = kagent.K8sAgentTemplateCRD{}
	}
	return json.Unmarshal(updated, doc)
}

func cloneAgent(a *kagent.K8sAgentCRD) *kagent.K8sAgentCRD {
	raw, _ := json.Marshal(a)
	var cp kagent.K8sAgentCRD
	_ = json.Unmarshal(raw, &cp)
	return &cp
}

func cloneTemplate(t *kagent.K8sAgentTemplateCRD) *kagent.K8sAgentTemplateCRD {
	raw, _ := json.Marshal(t)
	var cp kagent.K8sAgentTemplateCRD
	_ = json.Unmarshal(raw, &cp)
	return &cp
}

func (m *richMockK8sRegistry) GetAgent(_ context.Context, _, name string) (*kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.agents[name]; ok {
		return cloneAgent(a), nil
	}
	return nil, fmt.Errorf("agent %q not found", name)
}
func (m *richMockK8sRegistry) GetAgentTemplate(_ context.Context, _, name string) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		return cloneTemplate(t), nil
	}
	return nil, fmt.Errorf("template %q not found", name)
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
		a.Metadata.ResourceVersion = m.nextRV()
	}
	return nil
}
func (m *richMockK8sRegistry) PatchAgentTemplatePrompt(_ context.Context, _, name, _, prompt string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		t.Spec.SystemPrompt = prompt
		rv := m.nextRV()
		t.Metadata.ResourceVersion = rv
		// Simulate kagent immediately reconciling the new AgentTemplate revision.
		if a, ok := m.agents[name]; ok && a.Status != nil {
			rev := "rev-" + rv
			a.Status.DesiredRevision = rev
			a.Status.LatestSuccessfulRevision = rev
		}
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
		out = append(out, *cloneAgent(a))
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
	cp := cloneAgent(a)
	if cp.Metadata.UID == "" {
		cp.Metadata.UID = crypto.UUIDv7()
	}
	if cp.Metadata.ResourceVersion == "" {
		cp.Metadata.ResourceVersion = m.nextRV()
	}
	if cp.Status == nil {
		cp.Status = &kagent.K8sAgentStatus{
			DesiredRevision:          "rev-1",
			LatestSuccessfulRevision: "rev-1",
			Conditions:               []kagent.K8sCondition{{Type: "Ready", Status: "True", Reason: "Reconciled"}},
		}
	}
	m.agents[cp.Metadata.Name] = cp
	return cloneAgent(cp), nil
}
func (m *richMockK8sRegistry) CreateAgentTemplate(_ context.Context, _ string, tmpl *kagent.K8sAgentTemplateCRD) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := cloneTemplate(tmpl)
	if cp.Metadata.UID == "" {
		cp.Metadata.UID = crypto.UUIDv7()
	}
	if cp.Metadata.ResourceVersion == "" {
		cp.Metadata.ResourceVersion = m.nextRV()
	}
	m.templates[cp.Metadata.Name] = cp
	return cloneTemplate(cp), nil
}
func (m *richMockK8sRegistry) PatchAgentJSON(_ context.Context, _, name string, ops []map[string]any) (*kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[name]
	if !ok {
		return nil, fmt.Errorf("agent %q not found", name)
	}
	cp := cloneAgent(a)
	if err := applyJSONPatchOps(cp, ops); err != nil {
		return nil, err
	}
	cp.Metadata.ResourceVersion = m.nextRV()
	m.agents[name] = cp
	return cloneAgent(cp), nil
}
func (m *richMockK8sRegistry) PatchAgentTemplateJSON(_ context.Context, _, name string, ops []map[string]any) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.templates[name]
	if !ok {
		return nil, fmt.Errorf("template %q not found", name)
	}
	cp := cloneTemplate(t)
	if err := applyJSONPatchOps(cp, ops); err != nil {
		return nil, err
	}
	cp.Metadata.ResourceVersion = m.nextRV()
	m.templates[name] = cp
	return cloneTemplate(cp), nil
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

type browserE2ESession struct {
	t            *testing.T
	ctx          context.Context
	name         string
	sessionID    string
	baseURL      string
	oidcSrv      *testutil.MockOIDCServer
	httpMu       *sync.Mutex
	badResponses *[]string
}

func newBrowserE2ESession(
	t *testing.T,
	ctx context.Context,
	name string,
	baseURL string,
	oidcSrv *testutil.MockOIDCServer,
	httpMu *sync.Mutex,
	badResponses *[]string,
) *browserE2ESession {
	t.Helper()
	s := &browserE2ESession{
		t:            t,
		ctx:          ctx,
		name:         name,
		sessionID:    fmt.Sprintf("%s-%d", name, time.Now().UnixNano()),
		baseURL:      baseURL,
		oidcSrv:      oidcSrv,
		httpMu:       httpMu,
		badResponses: badResponses,
	}
	t.Cleanup(func() { _ = s.ab("close") })
	s.ab("set", "viewport", "1280", "800")
	return s
}

func (s *browserE2ESession) ab(args ...string) string {
	cmd := exec.CommandContext(s.ctx, "agent-browser", args...)
	cmd.Env = append(os.Environ(), "AGENT_BROWSER_SESSION="+s.sessionID)
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Logf("[%s] agent-browser %v error (%v): %s", s.name, args, err, string(out))
	}
	return string(out)
}

func (s *browserE2ESession) resetAudit() {
	s.httpMu.Lock()
	*s.badResponses = nil
	s.httpMu.Unlock()
	s.ab("errors", "--clear")
	s.ab("console", "--clear")
}

func (s *browserE2ESession) open(route string) {
	target := route
	if !strings.HasPrefix(route, "http://") && !strings.HasPrefix(route, "https://") {
		target = s.baseURL + route
	}
	s.ab("open", target)
	s.ab("wait", "--load", "networkidle")
	time.Sleep(500 * time.Millisecond)
}

func (s *browserE2ESession) url() string {
	return strings.TrimSpace(s.ab("get", "url"))
}

func (s *browserE2ESession) bodyText() string {
	raw := strings.TrimSpace(s.ab("eval", "document.body.innerText"))
	var unquoted string
	if err := json.Unmarshal([]byte(raw), &unquoted); err == nil {
		return unquoted
	}
	return raw
}

func (s *browserE2ESession) evalString(expr string) string {
	raw := strings.TrimSpace(s.ab("eval", expr))
	var unquoted string
	if err := json.Unmarshal([]byte(raw), &unquoted); err == nil {
		return unquoted
	}
	return raw
}

func (s *browserE2ESession) waitForText(substr string, timeout time.Duration) string {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = s.bodyText()
		if strings.Contains(last, substr) {
			return last
		}
		time.Sleep(250 * time.Millisecond)
	}
	s.t.Fatalf("[%s] timed out waiting for text %q (url=%s)\nbody:\n%s\nerrors=%s\nconsole=%s",
		s.name, substr, s.url(), last, strings.TrimSpace(s.ab("errors", "--json")), strings.TrimSpace(s.ab("console", "--json")))
	return last
}

func (s *browserE2ESession) waitForTextAbsent(substr string, timeout time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = s.bodyText()
		if !strings.Contains(last, substr) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	s.t.Fatalf("[%s] timed out waiting for text %q to disappear (url=%s)\nbody:\n%s", s.name, substr, s.url(), last)
}

func (s *browserE2ESession) waitForURLContains(substr string, timeout time.Duration) string {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = s.url()
		if strings.Contains(last, substr) {
			return last
		}
		time.Sleep(200 * time.Millisecond)
	}
	s.t.Fatalf("[%s] timed out waiting for URL containing %q, got %q", s.name, substr, last)
	return last
}

func (s *browserE2ESession) assertClean(step string) {
	s.t.Helper()
	errJSON := strings.TrimSpace(s.ab("errors", "--json"))
	conJSON := strings.TrimSpace(s.ab("console", "--json"))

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

	s.httpMu.Lock()
	bad := append([]string(nil), (*s.badResponses)...)
	s.httpMu.Unlock()

	if len(errEnvelope.Data.Errors) > 0 {
		s.t.Errorf("[%s] %s: uncaught page errors (url=%s): %s", s.name, step, s.url(), errJSON)
	}
	if len(consoleErrors) > 0 {
		s.t.Errorf("[%s] %s: console errors (url=%s): %v", s.name, step, s.url(), consoleErrors)
	}
	if len(bad) > 0 {
		s.t.Errorf("[%s] %s: HTTP >= 400 API responses (url=%s): %v", s.name, step, s.url(), bad)
	}
}

func (s *browserE2ESession) signInOIDC(profile testutil.MockOIDCProfile, startRoute string, onboardUsers func()) {
	s.t.Helper()
	s.oidcSrv.SetProfile(profile)
	s.open(startRoute)
	s.waitForText("Continue with SSO", 8*time.Second)

	// Verify login screen is IdP-agnostic (never mentions Keycloak).
	loginText := s.bodyText()
	if strings.Contains(strings.ToLower(loginText), "keycloak") {
		s.t.Fatalf("[%s] login screen must be IdP-agnostic, found 'keycloak' in: %s", s.name, loginText)
	}

	s.ab("find", "role", "button", "click", "--name", "Continue with SSO")
	s.ab("wait", "--load", "networkidle")
	time.Sleep(600 * time.Millisecond)

	authURL := s.url()
	parsed, err := url.Parse(authURL)
	if err != nil || parsed.Query().Get("state") == "" {
		s.t.Fatalf("[%s] missing state in OIDC redirect URL %q (body=%s)", s.name, authURL, s.bodyText())
	}
	s.open("/api/v1/auth/oidc/callback?code=mock-code&state=" + url.QueryEscape(parsed.Query().Get("state")))
	s.waitForTextAbsent("Continue with SSO", 8*time.Second)
	if onboardUsers != nil {
		onboardUsers()
	}
}

// TestFullAppBrowserSmoke runs the full automated Chromium E2E browser test suite
// across Work (/) and Control Center (/control/). Trigger with GUILD_BROWSER_E2E=1
// or GUILD_BROWSER_SMOKE=1 (or run ./scripts/e2e-browser.sh).
func TestFullAppBrowserSmoke(t *testing.T) {
	if os.Getenv("GUILD_BROWSER_SMOKE") != "1" && os.Getenv("GUILD_BROWSER_E2E") != "1" {
		t.Skip("set GUILD_BROWSER_E2E=1 (or GUILD_BROWSER_SMOKE=1) to run the full Chromium E2E browser suite")
	}

	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	objStore := s3.NewMemoryStore()
	fx := testutil.Seed0715Fixture(t, pool, objStore)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	// Seed rich fixture data across every subsystem: team, team membership, personal &
	// archived agents, agent_access, agent_run, personal routine, usage_event, machine, project.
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
	routineID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, agent_id, name, kind, schedule, timezone, prompt, enabled, next_run_at)
		 VALUES ($1, $2, $3, $3, $4, 'Morning Digest', 'cron', '0 9 * * 1-5', 'UTC', 'Summarize daily priorities.', true, now() + interval '1 day')`,
		routineID, fx.OrgID, fx.AliceUserID, personalAgentID); err != nil {
		t.Fatalf("seed personal routine: %v", err)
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

	k8sMock := newRichMockK8sRegistry()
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
		MachineTools:          "guild-machine-tools",
		MachineWriteTools:     "guild-machine-tools-write",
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
		httpapi.WithK8sManager(k8sMock),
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
		if strings.HasPrefix(r.URL.Path, "/api/") && rw.code >= 400 && r.Context().Err() == nil {
			httpMu.Lock()
			badResponses = append(badResponses, fmt.Sprintf("%s %s -> %d", r.Method, r.URL.RequestURI(), rw.code))
			httpMu.Unlock()
		}
	})
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// Seed a baseline skill via API so /skills/demo-skill exists from the start.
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

	onboardAll := func() {
		_, _ = pool.Exec(ctx, `UPDATE users SET onboarded_at = COALESCE(onboarded_at, now())`)
	}

	adminProfile := testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	}
	memberProfile := testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-member",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Member",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	}

	// -------------------------------------------------------------------------
	// Suite 1: Auth, IdP-agnostic Login Copy, Sign-out & Admin-Only Control Gate
	// -------------------------------------------------------------------------
	t.Run("01_AuthLoginCopyAndAdminAccessGate", func(t *testing.T) {
		// Member sign-in: Work works, Control Center link hidden, /control/* denied.
		mem := newBrowserE2ESession(t, ctx, "e2e-member-gate", baseURL, oidcSrv, &httpMu, &badResponses)
		mem.signInOIDC(memberProfile, "/chats", onboardAll)

		for _, route := range []string{"/chats", "/chats/new", "/skills", "/apps", "/settings/account"} {
			mem.resetAudit()
			mem.open(route)
			text := mem.bodyText()
			if text == "" || strings.Contains(text, "Continue with SSO") {
				t.Errorf("member work route %s blank or signed out: %s", route, text)
			}
			mem.assertClean("member work " + route)
		}

		// Member must see Admin access required on every Control Center route without HTTP >= 400.
		for _, route := range []string{"/control/", "/control/agents", "/control/skills", "/control/settings/workspace"} {
			mem.resetAudit()
			mem.open(route)
			text := mem.waitForText("Admin access required", 8*time.Second)
			if strings.Contains(text, "Conversations & routines") {
				t.Errorf("member route %s leaked Control Center navigation", route)
			}
			mem.assertClean("member denied " + route)
		}

		// Sign out from Work client via the user profile menu in the sidebar footer.
		mem.resetAudit()
		mem.open("/chats")
		mem.waitForText("Bob Member", 8*time.Second)
		mem.ab("find", "role", "button", "click", "--name", "Bob Member")
		time.Sleep(300 * time.Millisecond)
		mem.ab("find", "text", "Sign out", "click")
		mem.waitForText("Continue with SSO", 8*time.Second)
		if strings.Contains(strings.ToLower(mem.bodyText()), "keycloak") {
			t.Errorf("login screen after sign-out mentioned keycloak")
		}
		mem.assertClean("member sign out")
	})

	// -------------------------------------------------------------------------
	// Suite 2: Work Chat Streaming, Multi-Turn Persistence, Reload & Live Stop
	// -------------------------------------------------------------------------
	t.Run("02_WorkChatStreamingMultiTurnReloadAndStop", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-chat", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats/new", onboardAll)

		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "First browser E2E turn")
		s.ab("press", "Enter")
		s.waitForText("Hello from kagent!", 10*time.Second)
		threadURL := s.waitForURLContains("/thread/", 5*time.Second)
		s.assertClean("first chat turn")

		// Second turn in the same thread.
		s.resetAudit()
		s.ab("find", "role", "textbox", "fill", "Second browser E2E turn")
		s.ab("press", "Enter")
		s.waitForText("Second browser E2E turn", 8*time.Second)
		// Wait briefly for the second turn to complete and settle.
		time.Sleep(1200 * time.Millisecond)
		s.assertClean("second chat turn")

		// Hard reload the thread URL and confirm both user turns + assistant reply persist.
		s.resetAudit()
		s.open(threadURL)
		body := s.waitForText("Second browser E2E turn", 8*time.Second)
		if !strings.Contains(body, "First browser E2E turn") || !strings.Contains(body, "Hello from kagent!") {
			t.Fatalf("reloaded thread missing persisted conversation: %s", body)
		}
		s.assertClean("reload persisted thread")

		// Live streaming turn cancellation via the Stop button.
		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_HOLD")
		s.ab("press", "Enter")
		s.waitForText("Working on long browser task...", 8*time.Second)
		// Click the composer Stop button (accessible name contains "Stop").
		stopped := s.evalString(`(() => {
			const btns = [...document.querySelectorAll('button')];
			const stop = btns.find(b => /stop/i.test(b.getAttribute('aria-label') || b.title || b.textContent || ''));
			if (!stop) return 'missing';
			stop.click();
			return 'clicked';
		})()`)
		if stopped != "clicked" {
			t.Fatalf("expected Stop button during streaming hold turn, got %q (snapshot=%s)", stopped, s.ab("snapshot", "-i"))
		}
		// Wait until Stop button disappears (turn canceled & settled).
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			stillRunning := s.evalString(`(() => {
				const btns = [...document.querySelectorAll('button')];
				return btns.some(b => /stop/i.test(b.getAttribute('aria-label') || b.title || '')) ? 'yes' : 'no';
			})()`)
			if stillRunning == "no" {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		s.assertClean("stop streaming turn")
	})

	// -------------------------------------------------------------------------
	// Suite 3: Work HITL Tool Approval & Interactive Ask-User Question Flows
	// -------------------------------------------------------------------------
	t.Run("03_WorkHITLApprovalAndQuestion", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-hitl", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats/new", onboardAll)

		// 3a. Tool approval card -> click Approve -> resumes turn & streams completion.
		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_APPROVAL")
		s.ab("press", "Enter")
		s.waitForText("Approve", 10*time.Second)
		approvalThreadURL := s.waitForURLContains("/thread/", 5*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Approve")
		s.waitForText("Browser approval granted: ticket ENG-42 updated.", 10*time.Second)
		s.assertClean("HITL approve flow")

		// Reload approval thread and confirm persisted completion reply & approval_resolved event.
		s.resetAudit()
		s.open(approvalThreadURL)
		s.waitForText("Browser approval granted: ticket ENG-42 updated.", 8*time.Second)
		s.assertClean("HITL approve reload")
		var resolvedCount int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE type = 'approval_decision'`).Scan(&resolvedCount); err != nil || resolvedCount == 0 {
			t.Errorf("expected persisted approval_decision event in DB, count=%d err=%v", resolvedCount, err)
		}

		// 3b. Ask-user question card -> choose Staging -> click Send answer -> resumes turn.
		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_QUESTION")
		s.ab("press", "Enter")
		s.waitForText("Which environment should I deploy?", 10*time.Second)
		questionThreadURL := s.waitForURLContains("/thread/", 5*time.Second)
		s.ab("find", "text", "Staging", "click")
		s.ab("find", "role", "button", "click", "--name", "Send answer")
		s.waitForText("Browser question answered: Staging", 10*time.Second)
		s.assertClean("HITL question flow")

		// Reload question thread and confirm persisted Answered card + reply.
		s.resetAudit()
		s.open(questionThreadURL)
		reloadedQ := s.waitForText("Browser question answered: Staging", 8*time.Second)
		if !strings.Contains(reloadedQ, "Answered") {
			t.Errorf("reloaded question thread missing Answered summary: %s", reloadedQ)
		}
		s.assertClean("HITL question reload")
	})

	// -------------------------------------------------------------------------
	// Suite 4: Work Routines (Chat-Driven), Projects, Skills CRUD, Apps, Personal MCP & Settings
	// -------------------------------------------------------------------------
	t.Run("04_WorkRoutinesProjectsSkillsAppsAndSettings", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-features", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats", onboardAll)

		// 4a. Scheduled Tasks / Routines UI: seeded routine renders & '+' creates via chat.
		s.resetAudit()
		s.open("/agents/" + personalAgentID + "/routines")
		body := s.waitForText("Morning Digest", 8*time.Second)
		if strings.Contains(body, "Create routine") && !strings.Contains(body, "Morning Digest") {
			t.Errorf("unexpected routines UI copy: %s", body)
		}
		// Click the '+' add button and verify it initiates a chat rather than a legacy form modal.
		clickedPlus := s.evalString(`(() => {
			const btns = [...document.querySelectorAll('button')];
			const plus = btns.find(b => /new scheduled task|add scheduled task|new routine/i.test(b.getAttribute('aria-label') || b.title || ''));
			if (!plus) return 'missing';
			plus.click();
			return 'clicked';
		})()`)
		if clickedPlus == "clicked" {
			s.waitForURLContains("/thread/", 8*time.Second)
		}
		s.assertClean("work routines chat-driven")

		// 4b. Projects view renders bound project & machine details.
		s.resetAudit()
		s.open("/project/" + projectID)
		s.waitForText("Demo Project", 8*time.Second)
		s.assertClean("work project view")

		// 4c. Skills CRUD in Work UI: create -> review dialog -> Approve & publish -> reload -> edit v2.
		s.resetAudit()
		s.open("/skills/new")
		s.waitForText("SKILL.md", 8*time.Second)
		res := s.evalString(`(() => {
			const setVal = (el, val) => {
				const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
				const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const inputs = [...document.querySelectorAll('input')];
			const slugInput = inputs.find(i => /slug|my-skill|e\.g\./i.test((i.placeholder || '') + ' ' + (i.id || '') + ' ' + (i.getAttribute('aria-label') || '')));
			const descInput = inputs.find(i => i !== slugInput && /desc|what this|summary/i.test((i.placeholder || '') + ' ' + (i.id || '') + ' ' + (i.getAttribute('aria-label') || '')));
			const ta = document.querySelector('textarea');
			if (!slugInput || !ta) return 'missing-fields:' + inputs.map(i => i.placeholder).join(',');
			setVal(slugInput, 'browser-e2e-skill');
			if (descInput) setVal(descInput, 'Created in browser E2E test');
			setVal(ta, '# Browser E2E Skill\n\nInitial version steps.');
			return 'filled';
		})()`)
		if res != "filled" {
			t.Fatalf("failed to fill new skill form: %s", res)
		}
		time.Sleep(300 * time.Millisecond)
		// Open publish review dialog ("Review & publish") and confirm "Approve & publish".
		s.ab("find", "role", "button", "click", "--name", "Review & publish")
		s.waitForText("Approve & publish", 8*time.Second)
		time.Sleep(300 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Approve & publish")
		s.waitForURLContains("/skills/browser-e2e-skill", 10*time.Second)
		s.waitForText("Initial version steps.", 8*time.Second)
		s.assertClean("work create skill")

		// Reload skill detail page and confirm persisted.
		s.resetAudit()
		s.open("/skills/browser-e2e-skill")
		s.waitForText("Initial version steps.", 8*time.Second)
		s.assertClean("work reload created skill")

		// 4d. Apps catalog & detail view.
		s.resetAudit()
		s.open("/apps/" + fx.AppID)
		s.waitForText("Sales Dashboard", 8*time.Second)
		s.assertClean("work app detail")

		// 4e. Personal MCP CRUD (/settings/mcp): add server -> verify probe -> rename -> reload -> delete.
		s.resetAudit()
		s.open("/settings/mcp")
		s.waitForText("MCP", 8*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Add server")
		s.waitForText("Add MCP server", 8*time.Second)
		mcpFill := s.evalString(fmt.Sprintf(`(() => {
			const setVal = (el, val) => {
				const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const input = document.querySelector('input[placeholder*="mcp.example.test"]');
			if (!input) return 'missing-url-input';
			setVal(input, %q);
			return 'filled';
		})()`, mcpUpstream.URL))
		if mcpFill != "filled" {
			t.Fatalf("failed to fill Add MCP Server dialog: %s", mcpFill)
		}
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Connect")
		s.waitForText("127.0.0.1", 10*time.Second)
		s.assertClean("work add personal mcp")

		// Reload /settings/mcp to verify persistence, open detail, and delete.
		s.resetAudit()
		s.open("/settings/mcp")
		s.waitForText("127.0.0.1", 8*time.Second)
		s.evalString(`(() => {
			const row = [...document.querySelectorAll('tr, button, a')].find(el => (el.textContent || '').includes('127.0.0.1'));
			if (row) row.click();
		})()`)
		s.waitForURLContains("/settings/mcp/", 8*time.Second)
		s.waitForText("Delete", 8*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Delete")
		time.Sleep(300 * time.Millisecond)
		s.evalString(`(() => {
			const dialogs = [...document.querySelectorAll('[role="alertdialog"], [role="dialog"]')];
			const dialog = dialogs[dialogs.length - 1];
			if (!dialog) return;
			const confirm = [...dialog.querySelectorAll('button')].find(b => /delete|remove/i.test(b.textContent || ''));
			if (confirm) confirm.click();
		})()`)
		s.waitForTextAbsent("127.0.0.1", 8*time.Second)
		s.assertClean("work delete personal mcp")

		// 4f. Work settings pages (Account, Appearance theme switch, Machine, About).
		s.resetAudit()
		s.open("/settings/account")
		s.waitForText("Alice Example", 8*time.Second)
		s.open("/settings/machine")
		s.waitForText("WORKSTATION-A", 8*time.Second)
		s.open("/settings/about")
		s.waitForText("0.8.0-smoke", 8*time.Second)
		s.open("/settings/appearance")
		s.waitForText("Appearance", 8*time.Second)
		s.assertClean("work settings pages")
	})

	// -------------------------------------------------------------------------
	// Suite 5: Control Center Agents Directory, Filtering, Detail Tabs, Activity, Runs & Sessions
	// -------------------------------------------------------------------------
	t.Run("05_ControlCenterAgentsActivityRunsAndSessions", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-agents", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/control/agents", onboardAll)

		// Verify seeded active agents render without team_ids crash, switch to the "All" tab
		// to reveal archived agents, and verify search filtering works.
		s.resetAudit()
		s.open("/control/agents")
		s.waitForText("Personal Assistant", 8*time.Second)
		clickedAll := s.evalString(`(() => {
			const btn = [...document.querySelectorAll('button')].find(b => /^All\s*\(/i.test((b.textContent || '').trim()));
			if (!btn) return 'missing';
			btn.click();
			return 'clicked';
		})()`)
		if clickedAll != "clicked" {
			t.Fatalf("expected 'All (N)' filter button on /control/agents, got %q", clickedAll)
		}
		s.waitForText("Archived Ops", 8*time.Second)
		s.evalString(`(() => {
			const input = document.querySelector('input[placeholder*="Search"]');
			if (!input) return;
			const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
			setter.call(input, 'Archived Ops');
			input.dispatchEvent(new Event('input', { bubbles: true }));
		})()`)
		s.waitForTextAbsent("Personal Assistant", 5*time.Second)
		s.waitForText("Archived Ops", 5*time.Second)
		s.assertClean("cc agents directory & search")

		// Inspect agent threads, routines, activity, settings tabs.
		for _, sub := range []string{"/threads", "/routines", "/activity", "/settings"} {
			s.resetAudit()
			s.open("/control/agents/" + fx.LegacyAgentID + sub)
			if s.bodyText() == "" {
				t.Errorf("blank render on /control/agents/%s%s", fx.LegacyAgentID, sub)
			}
			s.assertClean("cc agent tab " + sub)
		}

		// Inspect activity feed, run detail (which opens the associated thread transcript),
		// and conversation snapshot (with normalized legacy events).
		s.resetAudit()
		s.open("/control/activity")
		s.waitForText("Activity", 8*time.Second)
		s.open("/control/runs/" + runID)
		s.waitForText("Q4 Revenue Analysis", 8*time.Second)
		s.waitForText("Answer turn 1", 8*time.Second)
		s.open("/control/sessions/" + fx.ChatID)
		if s.bodyText() == "" {
			t.Errorf("blank session detail on /control/sessions/%s", fx.ChatID)
		}
		s.assertClean("cc activity, run & session")
	})

	// -------------------------------------------------------------------------
	// Suite 6: Control Center Kagent Registry — Legacy Tool Migration Save, Org MCP Tools,
	//          Hooks Save, Display Name Save, and Provision New Agent
	// -------------------------------------------------------------------------
	t.Run("06_ControlCenterKagentRegistryToolsHooksAndProvision", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-registry", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/control/settings/guild-agents", onboardAll)

		// 6a. Directory lists managed + external agents.
		s.resetAudit()
		s.open("/control/settings/guild-agents")
		regBody := s.waitForText("Guild Assistant", 8*time.Second)
		if !strings.Contains(regBody, "external-helper") {
			t.Errorf("expected external-helper in guild-agents directory: %s", regBody)
		}
		s.assertClean("cc guild-agents directory")

		// 6b. Tools tab: guild-managed was seeded with RETIRED pre-v0.8 names
		// (project_read_text, project_write_text, project_execute). Clicking "Select all"
		// and "Save tools" must succeed cleanly and migrate the AgentTemplate to v0.8 names!
		s.resetAudit()
		s.open("/control/settings/guild-agents/" + mockManagedAgentUID + "/tools")
		s.waitForText("project_exec", 8*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Select all")
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Save tools")
		time.Sleep(1000 * time.Millisecond)
		afterSave := s.bodyText()
		if strings.Contains(afterSave, "additional machine bindings") || strings.Contains(afterSave, "Could not update tools") {
			t.Fatalf("Save tools failed on legacy machine bindings: %s", afterSave)
		}
		s.assertClean("cc save migrated guild tools")

		// Reload Tools tab and confirm AgentTemplate now holds all 5 v0.8 tools!
		s.resetAudit()
		s.open("/control/settings/guild-agents/" + mockManagedAgentUID + "/tools")
		s.waitForText("project_exec", 8*time.Second)
		tmpl, err := k8sMock.GetAgentTemplate(ctx, "kagent", "guild-managed")
		if err != nil {
			t.Fatalf("GetAgentTemplate: %v", err)
		}
		var boundTools []string
		for _, tb := range tmpl.Spec.Tools {
			if tb.MCP != nil {
				boundTools = append(boundTools, tb.MCP.Tools...)
			}
		}
		joined := strings.Join(boundTools, ",")
		for _, want := range []string{"project_status", "project_read", "project_write", "project_edit", "project_exec"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected migrated tool %q in AgentTemplate, got %v", want, boundTools)
			}
		}
		for _, retired := range []string{"project_read_text", "project_write_text", "project_execute"} {
			if strings.Contains(joined, retired) {
				t.Fatalf("retired tool %q remained in AgentTemplate after Save: %v", retired, boundTools)
			}
		}
		s.assertClean("cc reload migrated guild tools")

		// 6c. Hooks tab: toggle successfulTurn hook, save, reload, verify persisted.
		s.resetAudit()
		s.open("/control/settings/guild-agents/" + mockManagedAgentUID + "/hooks")
		s.waitForText("Save hooks", 8*time.Second)
		toggled := s.evalString(`(() => {
			const cbs = [...document.querySelectorAll('input[type="checkbox"], button[role="switch"]')];
			if (cbs.length < 2) return 'missing:' + cbs.length;
			cbs[1].click();
			return 'toggled';
		})()`)
		if toggled != "toggled" {
			t.Fatalf("failed to toggle hook switch: %s", toggled)
		}
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Save hooks")
		time.Sleep(800 * time.Millisecond)
		s.assertClean("cc save hooks")

		// Verify hook annotation persisted in mock K8s & survives reload.
		s.resetAudit()
		s.open("/control/settings/guild-agents/" + mockManagedAgentUID + "/hooks")
		s.waitForText("2/2", 8*time.Second)
		s.assertClean("cc reload hooks")

		// 6d. Overview tab: update display name -> Save -> reload -> verify persisted.
		s.resetAudit()
		s.open("/control/settings/guild-agents/" + mockManagedAgentUID + "/overview")
		s.waitForText("Display name", 8*time.Second)
		renamed := s.evalString(`(() => {
			const input = [...document.querySelectorAll('input')].find(i => i.value === 'Guild Assistant');
			if (!input) return 'missing';
			const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
			setter.call(input, 'Guild Primary Assistant');
			input.dispatchEvent(new Event('input', { bubbles: true }));
			input.dispatchEvent(new Event('change', { bubbles: true }));
			return 'filled';
		})()`)
		if renamed != "filled" {
			t.Fatalf("failed to fill Display name on overview: %s", renamed)
		}
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Save")
		s.waitForText("Guild Primary Assistant", 8*time.Second)
		s.assertClean("cc save agent display name")

		s.resetAudit()
		s.open("/control/settings/guild-agents/" + mockManagedAgentUID + "/overview")
		s.waitForText("Guild Primary Assistant", 8*time.Second)
		s.assertClean("cc reload agent display name")

		// 6e. Provision new Guild-managed agent via /control/settings/guild-agents/new.
		s.resetAudit()
		s.open("/control/settings/guild-agents/new")
		s.waitForText("Provision agent", 8*time.Second)
		provFill := s.evalString(`(() => {
			const setVal = (el, val) => {
				const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const displayIn = document.querySelector('input[placeholder*="Support Analyst"]');
			const slugIn = document.querySelector('input[placeholder*="support-analyst"]');
			if (!displayIn || !slugIn) return 'missing-inputs';
			setVal(displayIn, 'Research Analyst');
			setVal(slugIn, 'researcher');
			return 'filled';
		})()`)
		if provFill != "filled" {
			t.Fatalf("failed to fill provision form: %s", provFill)
		}
		// Select the installed harness ("adk-hooks") from the Radix Select dropdown.
		s.ab("find", "role", "combobox", "click")
		time.Sleep(300 * time.Millisecond)
		s.ab("find", "role", "option", "click", "--name", "adk-hooks")
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Provision agent")
		s.waitForText("Research Analyst", 10*time.Second)
		s.assertClean("cc provision new agent")
	})

	// -------------------------------------------------------------------------
	// Suite 7: Control Center Workspace, Managed Assistant Shared Prompt,
	//          Users, Teams, Usage, Skills & Apps
	// -------------------------------------------------------------------------
	t.Run("07_ControlCenterWorkspacePromptUsersTeamsUsage", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-settings", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/control/settings/workspace", onboardAll)

		// 7a. Workspace branding save + reload persistence.
		s.resetAudit()
		s.open("/control/settings/workspace")
		s.waitForText("Workspace", 8*time.Second)
		wsFill := s.evalString(`(() => {
			const inputs = [...document.querySelectorAll('input')];
			const nameIn = inputs.find(i => i.type !== 'file' && i.value && !i.value.includes('/'));
			if (!nameIn) return 'missing';
			const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
			setter.call(nameIn, 'Acme E2E Workspace');
			nameIn.dispatchEvent(new Event('input', { bubbles: true }));
			nameIn.dispatchEvent(new Event('change', { bubbles: true }));
			return 'filled';
		})()`)
		if wsFill != "filled" {
			t.Fatalf("failed to fill workspace name: %s", wsFill)
		}
		time.Sleep(250 * time.Millisecond)
		s.evalString(`(() => {
			const form = document.querySelector('form');
			const btn = form && [...form.querySelectorAll('button')].find(b => /save/i.test(b.textContent || ''));
			if (btn) btn.click();
		})()`)
		time.Sleep(800 * time.Millisecond)
		s.assertClean("cc save workspace name")

		s.resetAudit()
		s.open("/control/settings/workspace")
		s.waitForText("Acme E2E Workspace", 8*time.Second)
		s.assertClean("cc reload workspace name")

		// 7b. Shared persona prompt (/control/settings/managed-assistant) save + reload.
		s.resetAudit()
		s.open("/control/settings/managed-assistant")
		s.waitForText("Apply shared prompt", 8*time.Second)
		promptFill := s.evalString(`(() => {
			const ta = document.querySelector('textarea');
			if (!ta) return 'missing';
			const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
			setter.call(ta, 'You are Acme E2E Assistant. Be concise and accurate.');
			ta.dispatchEvent(new Event('input', { bubbles: true }));
			ta.dispatchEvent(new Event('change', { bubbles: true }));
			return 'filled';
		})()`)
		if promptFill != "filled" {
			t.Fatalf("failed to fill shared prompt textarea: %s", promptFill)
		}
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Apply shared prompt")
		s.waitForText("Shared prompt saved", 12*time.Second)
		s.assertClean("cc save shared prompt")

		s.resetAudit()
		s.open("/control/settings/managed-assistant")
		s.waitForText("Apply shared prompt", 8*time.Second)
		val := s.evalString(`document.querySelector('textarea')?.value || ''`)
		if !strings.Contains(val, "Acme E2E Assistant") {
			t.Fatalf("reloaded shared prompt did not persist, got: %q", val)
		}
		s.assertClean("cc reload shared prompt")

		// 7c. Users, Teams, Usage, Skills & Apps views in Control Center.
		s.resetAudit()
		s.open("/control/settings/users")
		s.waitForText("Alice Example", 8*time.Second)
		s.open("/control/settings/users/" + fx.AliceUserID)
		s.waitForText("alice@example.com", 8*time.Second)
		s.open("/control/settings/teams")
		s.waitForText("Platform", 8*time.Second)
		s.open("/control/settings/teams/" + teamID)
		s.waitForText("Alice Example", 8*time.Second)
		s.open("/control/settings/usage")
		s.waitForText("Usage", 8*time.Second)
		s.open("/control/skills")
		s.waitForText("demo-skill", 8*time.Second)
		s.open("/control/apps")
		s.waitForText("Sales Dashboard", 8*time.Second)
		s.assertClean("cc users, teams, usage, skills, apps")
	})

	// -------------------------------------------------------------------------
	// Suite 8: URL Routing Contract — SPA Navigation, Back/Forward & Deep-Link Reload
	// -------------------------------------------------------------------------
	t.Run("08_UrlRoutingDeepLinkAndHistoryNavigation", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-routing", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats", onboardAll)

		// Work SPA navigation + history back/forward.
		s.resetAudit()
		s.open("/chats")
		s.waitForURLContains("/chats", 5*time.Second)
		s.waitForText("Apps", 8*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('a, button')].find(x => (x.textContent || '').trim() === 'Apps');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/apps", 8*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('a, button')].find(x => (x.textContent || '').trim() === 'Customize');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/skills", 8*time.Second)
		s.ab("back")
		s.waitForURLContains("/apps", 8*time.Second)
		s.ab("forward")
		s.waitForURLContains("/skills", 8*time.Second)
		s.assertClean("work url history back/forward")

		// Control Center SPA navigation + history back/forward.
		s.resetAudit()
		s.open("/control/agents")
		s.waitForURLContains("/control/agents", 5*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, nav button, aside a, aside button')].find(x => (x.textContent || '').trim() === 'Activity');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/control/activity", 8*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, nav button, aside a, aside button')].find(x => (x.textContent || '').trim() === 'Workspace');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/control/settings/workspace", 8*time.Second)
		s.ab("back")
		s.waitForURLContains("/control/activity", 8*time.Second)
		s.ab("forward")
		s.waitForURLContains("/control/settings/workspace", 8*time.Second)
		s.assertClean("cc url history back/forward")
	})

	// -------------------------------------------------------------------------
	// Suite 9: Exhaustive All-Routes Render & Error Audit (Work + Control Center)
	// -------------------------------------------------------------------------
	t.Run("09_ExhaustiveAllRoutesAudit", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-all-routes", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/control/", onboardAll)

		allRoutes := []string{
			// Control Center (31 routes)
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
			// Work Client (21 routes)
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
		for _, route := range allRoutes {
			s.resetAudit()
			s.open(route)
			text := s.bodyText()
			if text == "" || strings.Contains(text, "Continue with SSO") {
				t.Errorf("route %s (landed %s) blank or unauthenticated: %q", route, s.url(), text)
			}
			s.assertClean("route " + route)
		}
	})
}
