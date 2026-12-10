package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/kagent"
)

const (
	MockManagedAgentUID  = "11111111-1111-4111-8111-111111111111"
	MockExternalAgentUID = "22222222-2222-4222-8222-222222222222"
)

// MockK8sHarness implements kagent.K8sManager for tests that only need compaction commands.
type MockK8sHarness struct {
	CompactionByAgent map[string]string
}

func (m *MockK8sHarness) GetAgent(context.Context, string, string) (*kagent.K8sAgentCRD, error) {
	return nil, nil
}
func (m *MockK8sHarness) GetAgentTemplate(context.Context, string, string) (*kagent.K8sAgentTemplateCRD, error) {
	return nil, nil
}
func (m *MockK8sHarness) GetHarness(context.Context, string, string) (*kagent.K8sHarnessCRD, error) {
	return nil, nil
}
func (m *MockK8sHarness) ListHarnesses(context.Context, string) ([]kagent.K8sHarnessCRD, error) {
	return nil, nil
}
func (m *MockK8sHarness) PatchAgentHarness(context.Context, string, string, string, string) error {
	return nil
}
func (m *MockK8sHarness) PatchAgentTemplatePrompt(context.Context, string, string, string, string) error {
	return nil
}
func (m *MockK8sHarness) CompactionCommand(_ context.Context, agentTarget string) (string, error) {
	return m.CompactionByAgent[agentTarget], nil
}

// RichMockK8sRegistry implements a stateful kagent.K8sRegistryClient supporting
// RFC 6902 JSON Patch mutations on Agents and AgentTemplates so real browser E2E
// saves (tools, hooks, display names, prompts, provisioning) persist across reloads.
type RichMockK8sRegistry struct {
	mu         sync.Mutex
	agents     map[string]*kagent.K8sAgentCRD
	templates  map[string]*kagent.K8sAgentTemplateCRD
	harnesses  map[string]*kagent.K8sHarnessCRD
	models     []kagent.K8sModelConfigCRD
	mcpServers []kagent.K8sRemoteMCPServerCRD
	rvSeq      int
}

func NewRichMockK8sRegistry() *RichMockK8sRegistry {
	m := &RichMockK8sRegistry{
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
			"uid": "`+MockManagedAgentUID+`",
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
			"uid": "`+MockExternalAgentUID+`",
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

func (m *RichMockK8sRegistry) nextRV() string {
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

func (m *RichMockK8sRegistry) GetAgent(_ context.Context, _, name string) (*kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.agents[name]; ok {
		return cloneAgent(a), nil
	}
	return nil, fmt.Errorf("agent %q not found", name)
}
func (m *RichMockK8sRegistry) GetAgentTemplate(_ context.Context, _, name string) (*kagent.K8sAgentTemplateCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		return cloneTemplate(t), nil
	}
	return nil, fmt.Errorf("template %q not found", name)
}
func (m *RichMockK8sRegistry) GetHarness(_ context.Context, _, name string) (*kagent.K8sHarnessCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h, ok := m.harnesses[name]; ok {
		cp := *h
		return &cp, nil
	}
	return nil, nil
}
func (m *RichMockK8sRegistry) ListHarnesses(_ context.Context, _ string) ([]kagent.K8sHarnessCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]kagent.K8sHarnessCRD, 0, len(m.harnesses))
	for _, h := range m.harnesses {
		out = append(out, *h)
	}
	return out, nil
}
func (m *RichMockK8sRegistry) PatchAgentHarness(_ context.Context, _, name, _, harnessName string) error {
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
func (m *RichMockK8sRegistry) PatchAgentTemplatePrompt(_ context.Context, _, name, _, prompt string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.templates[name]; ok {
		t.Spec.SystemPrompt = prompt
		rv := m.nextRV()
		t.Metadata.ResourceVersion = rv
		if a, ok := m.agents[name]; ok && a.Status != nil {
			rev := "rev-" + rv
			a.Status.DesiredRevision = rev
			a.Status.LatestSuccessfulRevision = rev
		}
	}
	return nil
}
func (m *RichMockK8sRegistry) CompactionCommand(_ context.Context, _ string) (string, error) {
	return "/compact", nil
}
func (m *RichMockK8sRegistry) ListAgents(_ context.Context, _ string) ([]kagent.K8sAgentCRD, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]kagent.K8sAgentCRD, 0, len(m.agents))
	for _, a := range m.agents {
		out = append(out, *cloneAgent(a))
	}
	return out, nil
}
func (m *RichMockK8sRegistry) ListModelConfigs(_ context.Context, _ string) ([]kagent.K8sModelConfigCRD, error) {
	return append([]kagent.K8sModelConfigCRD(nil), m.models...), nil
}
func (m *RichMockK8sRegistry) ListRemoteMCPServers(_ context.Context, _ string) ([]kagent.K8sRemoteMCPServerCRD, error) {
	return append([]kagent.K8sRemoteMCPServerCRD(nil), m.mcpServers...), nil
}
func (m *RichMockK8sRegistry) CreateAgent(_ context.Context, _ string, a *kagent.K8sAgentCRD) (*kagent.K8sAgentCRD, error) {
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
func (m *RichMockK8sRegistry) CreateAgentTemplate(_ context.Context, _ string, tmpl *kagent.K8sAgentTemplateCRD) (*kagent.K8sAgentTemplateCRD, error) {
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
func (m *RichMockK8sRegistry) PatchAgentJSON(_ context.Context, _, name string, ops []map[string]any) (*kagent.K8sAgentCRD, error) {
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
func (m *RichMockK8sRegistry) PatchAgentTemplateJSON(_ context.Context, _, name string, ops []map[string]any) (*kagent.K8sAgentTemplateCRD, error) {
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
