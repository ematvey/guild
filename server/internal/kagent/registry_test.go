package kagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/testutil"
)

type mockK8sStore struct {
	mu          sync.Mutex
	srv         *httptest.Server
	agents      map[string]*kagent.K8sAgentCRD
	templates   map[string]*kagent.K8sAgentTemplateCRD
	harnesses   map[string]*kagent.K8sHarnessCRD
	models      map[string]*kagent.K8sModelConfigCRD
	mcpServers  map[string]*kagent.K8sRemoteMCPServerCRD
	rvSeq       int
	revSeq      int
	rejectApply bool
}

func newMockK8sStore(t *testing.T) *mockK8sStore {
	t.Helper()
	m := &mockK8sStore{
		agents:     make(map[string]*kagent.K8sAgentCRD),
		templates:  make(map[string]*kagent.K8sAgentTemplateCRD),
		harnesses:  make(map[string]*kagent.K8sHarnessCRD),
		models:     make(map[string]*kagent.K8sModelConfigCRD),
		mcpServers: make(map[string]*kagent.K8sRemoteMCPServerCRD),
		rvSeq:      10,
		revSeq:     1,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockK8sStore) nextRV() string {
	m.rvSeq++
	return strconv.Itoa(m.rvSeq)
}

func (m *mockK8sStore) nextRev() string {
	m.revSeq++
	return fmt.Sprintf("rev-%d", m.revSeq)
}

func (m *mockK8sStore) handle(w http.ResponseWriter, r *http.Request) {
	const prefix = "/apis/api.kagent.dev/v1alpha3/namespaces/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	ns := parts[0]
	col := parts[1]
	name := ""
	if len(parts) >= 3 {
		name = parts[2]
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	switch col {
	case "agents":
		m.handleAgents(w, r, ns, name)
	case "agenttemplates":
		m.handleTemplates(w, r, ns, name)
	case "harnesses":
		m.handleHarnesses(w, r, name)
	case "modelconfigs":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		items := make([]kagent.K8sModelConfigCRD, 0, len(m.models))
		for _, mc := range m.models {
			items = append(items, *mc)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case "remotemcpservers":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		items := make([]kagent.K8sRemoteMCPServerCRD, 0, len(m.mcpServers))
		for _, srv := range m.mcpServers {
			items = append(items, *srv)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	default:
		http.Error(w, "unknown resource", http.StatusNotFound)
	}
}

func (m *mockK8sStore) handleHarnesses(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if name == "" {
		items := make([]kagent.K8sHarnessCRD, 0, len(m.harnesses))
		for _, h := range m.harnesses {
			items = append(items, *h)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		return
	}
	h, ok := m.harnesses[name]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(h)
}

func (m *mockK8sStore) handleAgents(w http.ResponseWriter, r *http.Request, ns, name string) {
	switch r.Method {
	case http.MethodGet:
		if name == "" {
			items := make([]kagent.K8sAgentCRD, 0, len(m.agents))
			for _, a := range m.agents {
				items = append(items, *a)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}
		a, ok := m.agents[name]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(a)

	case http.MethodPost:
		var crd kagent.K8sAgentCRD
		if err := json.NewDecoder(r.Body).Decode(&crd); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, exists := m.agents[crd.Metadata.Name]; exists {
			http.Error(w, "already exists", http.StatusConflict)
			return
		}
		if crd.Metadata.UID == "" {
			crd.Metadata.UID = crypto.UUIDv7()
		}
		crd.Metadata.Namespace = ns
		crd.Metadata.Generation = 1
		crd.Metadata.ResourceVersion = m.nextRV()
		rev := m.nextRev()
		crd.Status = &kagent.K8sAgentStatus{
			ObservedGeneration:       1,
			DesiredRevision:          rev,
			LatestSuccessfulRevision: rev,
			Conditions: []kagent.K8sCondition{
				{Type: "Ready", Status: "True", Reason: "Reconciled"},
			},
		}
		m.agents[crd.Metadata.Name] = &crd
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&crd)

	case http.MethodPatch:
		a, ok := m.agents[name]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var ops []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&ops); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := applyJSONPatchToObject(a, ops); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		a.Metadata.ResourceVersion = m.nextRV()
		a.Metadata.Generation++
		if a.Status == nil {
			a.Status = &kagent.K8sAgentStatus{}
		}
		a.Status.ObservedGeneration = a.Metadata.Generation
		if m.rejectApply {
			a.Status.Conditions = []kagent.K8sCondition{
				{Type: "Ready", Status: "False", Reason: "Invalid", Message: "harness rejected"},
				{Type: "Accepted", Status: "False", Reason: "Invalid", Message: "harness rejected"},
			}
		} else {
			rev := m.nextRev()
			a.Status.DesiredRevision = rev
			a.Status.LatestSuccessfulRevision = rev
			a.Status.Conditions = []kagent.K8sCondition{
				{Type: "Ready", Status: "True", Reason: "Reconciled"},
			}
		}
		_ = json.NewEncoder(w).Encode(a)
	}
}

func (m *mockK8sStore) handleTemplates(w http.ResponseWriter, r *http.Request, ns, name string) {
	switch r.Method {
	case http.MethodGet:
		tmpl, ok := m.templates[name]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(tmpl)

	case http.MethodPost:
		var crd kagent.K8sAgentTemplateCRD
		if err := json.NewDecoder(r.Body).Decode(&crd); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, exists := m.templates[crd.Metadata.Name]; exists {
			http.Error(w, "already exists", http.StatusConflict)
			return
		}
		crd.Metadata.Namespace = ns
		crd.Metadata.ResourceVersion = m.nextRV()
		m.templates[crd.Metadata.Name] = &crd
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&crd)

	case http.MethodPatch:
		tmpl, ok := m.templates[name]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var ops []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&ops); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := applyJSONPatchToObject(tmpl, ops); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		tmpl.Metadata.ResourceVersion = m.nextRV()
		// Simulate kagent controller rolling out a new revision on the referencing agent.
		for _, a := range m.agents {
			if a.Spec.Template != nil && a.Spec.Template.Ref != nil && a.Spec.Template.Ref.Name == name {
				a.Metadata.Generation++
				if a.Status == nil {
					a.Status = &kagent.K8sAgentStatus{}
				}
				a.Status.ObservedGeneration = a.Metadata.Generation
				rev := m.nextRev()
				a.Status.DesiredRevision = rev
				a.Status.LatestSuccessfulRevision = rev
				a.Status.Conditions = []kagent.K8sCondition{
					{Type: "Ready", Status: "True", Reason: "Reconciled"},
				}
			}
		}
		_ = json.NewEncoder(w).Encode(tmpl)
	}
}

// applyJSONPatchToObject applies RFC 6902 test/add/remove ops on JSON-marshaled objects for test accuracy.
func applyJSONPatchToObject(obj any, ops []map[string]any) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	unescape := func(seg string) string {
		seg = strings.ReplaceAll(seg, "~1", "/")
		return strings.ReplaceAll(seg, "~0", "~")
	}
	for _, op := range ops {
		kind, _ := op["op"].(string)
		pathStr, _ := op["path"].(string)
		segs := strings.Split(strings.TrimPrefix(pathStr, "/"), "/")
		for i := range segs {
			segs[i] = unescape(segs[i])
		}
		parent := doc
		for i := 0; i < len(segs)-1; i++ {
			next, ok := parent[segs[i]].(map[string]any)
			if !ok {
				if kind == "add" {
					next = make(map[string]any)
					parent[segs[i]] = next
				} else {
					return fmt.Errorf("missing path segment %q", segs[i])
				}
			}
			parent = next
		}
		leaf := segs[len(segs)-1]
		switch kind {
		case "test":
			if fmt.Sprint(parent[leaf]) != fmt.Sprint(op["value"]) {
				return fmt.Errorf("test failed at %s: got %v want %v", pathStr, parent[leaf], op["value"])
			}
		case "add":
			parent[leaf] = op["value"]
		case "remove":
			delete(parent, leaf)
		default:
			return fmt.Errorf("unsupported op %q", kind)
		}
	}
	patched, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	// Reset obj before unmarshaling so removed map keys don't linger.
	switch v := obj.(type) {
	case *kagent.K8sAgentCRD:
		*v = kagent.K8sAgentCRD{}
	case *kagent.K8sAgentTemplateCRD:
		*v = kagent.K8sAgentTemplateCRD{}
	}
	return json.Unmarshal(patched, obj)
}

type fakeMCPCatalogLister struct {
	tools []kagent.CatalogTool
}

func (f fakeMCPCatalogLister) ListCatalogTools(context.Context, string, map[string]string) ([]kagent.CatalogTool, error) {
	return f.tools, nil
}

type callerCtxKey struct{}
type testCaller struct {
	orgID   string
	isAdmin bool
}

type registryHarness struct {
	t        *testing.T
	orgID    string
	otherOrg string
	orgStore *org.Store
	cfg      *config.Config
	k8s      *mockK8sStore
	mux      *http.ServeMux

	primaryUID   string
	secondaryUID string
	externalUID  string
}

const testOpenUIPrompt = "Use openui-lang fenced blocks tagged `openui` for structured interactive UI."

func setupRegistryHarness(t *testing.T, withK8s bool) *registryHarness {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	otherOrg := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name, created_at) VALUES ($1, 'Primary Org', now() - interval '1 hour')`, orgID); err != nil {
		t.Fatalf("insert primary org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name, created_at) VALUES ($1, 'Secondary Org', now())`, otherOrg); err != nil {
		t.Fatalf("insert secondary org: %v", err)
	}

	cfg := &config.Config{
		JWTSecret:    "test-secret",
		SelfBaseURL:  "http://127.0.0.1:8080",
		RemoteImages: config.RemoteImagesAuto,
		Kagent: config.KagentConfig{
			PersonalAgent:     "kagent/guild-managed",
			HostedFilesOrigin: "http://guild-hosted-files.guild.svc.cluster.local:8080",
			ManagedAgent: &config.ManagedAgentConfig{
				Target:                "kagent/guild-managed",
				Harness:               "adk-overlay",
				ModelConfig:           "default-model",
				OrganizationMCPServer: "guild-organization-mcp",
				OrganizationMCPURL:    "http://gateway.example.test/mcp",
				MachineTools:          "guild-machine-tools",
				MachineWriteTools:     "guild-machine-tools-write",
				GuildTools:            "guild-tools",
				PersonalMCP:           "guild-personal-mcp",
				FilesPolicy:           "guild-hosted-files",
				FilesOrigin:           "http://guild-hosted-files.guild.svc.cluster.local:8080",
			},
		},
	}
	orgStore := org.NewStore(pool, cfg)

	h := &registryHarness{
		t:            t,
		orgID:        orgID,
		otherOrg:     otherOrg,
		orgStore:     orgStore,
		cfg:          cfg,
		primaryUID:   crypto.UUIDv7(),
		secondaryUID: crypto.UUIDv7(),
		externalUID:  crypto.UUIDv7(),
	}

	var k8sMgr kagent.K8sManager
	if withK8s {
		mock := newMockK8sStore(t)
		h.k8s = mock
		seedMockK8s(mock, h.primaryUID, h.secondaryUID, h.externalUID)
		client, err := kagent.NewK8sClientFromDir(mock.srv.URL, "")
		if err != nil {
			t.Fatalf("NewK8sClientFromDir: %v", err)
		}
		k8sMgr = client
	}

	svc := kagent.NewRegistryService(
		cfg,
		k8sMgr,
		orgStore,
		kagent.WithOpenUIPrompt(testOpenUIPrompt),
		kagent.WithMCPToolLister(fakeMCPCatalogLister{
			tools: []kagent.CatalogTool{
				{Name: "crm_lookup", Description: "Look up customer records."},
				{Name: "ticket_create", Description: "Create a support ticket."},
			},
		}),
		kagent.WithGatewayTokenProvider(func(context.Context) string { return "gateway-bearer-token" }),
		kagent.WithRolloutWait(2*time.Second, 20*time.Millisecond),
	)
	handler := kagent.NewRegistryHandler(svc, orgStore)

	mux := http.NewServeMux()
	requireAdmin := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, ok := r.Context().Value(callerCtxKey{}).(testCaller)
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"auth required"}}`))
				return
			}
			if !c.isAdmin {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"admin required"}}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	callerOrg := func(ctx context.Context) (string, bool) {
		c, ok := ctx.Value(callerCtxKey{}).(testCaller)
		return c.orgID, ok
	}
	handler.RegisterRoutes(mux, requireAdmin, callerOrg)
	h.mux = mux
	return h
}

func seedMockK8s(m *mockK8sStore, primaryUID, secondaryUID, externalUID string) {
	m.harnesses["adk-overlay"] = &kagent.K8sHarnessCRD{
		Metadata: kagent.K8sObjectMeta{
			Name: "adk-overlay",
			Annotations: map[string]string{
				kagent.LifecycleHooksCapabilityAnnotation: "v1",
				kagent.LifecycleEgressPolicyAnnotation:    "guild-memory-egress",
			},
		},
	}
	m.harnesses["prime"] = &kagent.K8sHarnessCRD{
		Metadata: kagent.K8sObjectMeta{Name: "prime"},
	}
	m.models["default-model"] = &kagent.K8sModelConfigCRD{Metadata: kagent.K8sObjectMeta{Name: "default-model"}}
	m.models["reasoning-model"] = &kagent.K8sModelConfigCRD{Metadata: kagent.K8sObjectMeta{Name: "reasoning-model"}}

	m.mcpServers["guild-machine-tools"] = &kagent.K8sRemoteMCPServerCRD{
		Metadata: kagent.K8sObjectMeta{Name: "guild-machine-tools"},
	}
	m.mcpServers["guild-machine-tools-write"] = &kagent.K8sRemoteMCPServerCRD{
		Metadata: kagent.K8sObjectMeta{Name: "guild-machine-tools-write"},
	}
	m.mcpServers["guild-organization-mcp"] = &kagent.K8sRemoteMCPServerCRD{
		Metadata: kagent.K8sObjectMeta{Name: "guild-organization-mcp"},
	}
	m.mcpServers["kagent-docs"] = &kagent.K8sRemoteMCPServerCRD{
		Metadata: kagent.K8sObjectMeta{Name: "kagent-docs"},
		Status: &struct {
			DiscoveredTools []kagent.K8sDiscoveredTool `json:"discoveredTools,omitempty"`
		}{
			DiscoveredTools: []kagent.K8sDiscoveredTool{
				{Name: "search_docs", Description: "Search product docs"},
				{Name: "get_page", Description: "Fetch a doc page"},
			},
		},
	}
	m.mcpServers["offline-mcp"] = &kagent.K8sRemoteMCPServerCRD{
		Metadata: kagent.K8sObjectMeta{Name: "offline-mcp"},
	}

	compiledInitial := kagent.CompileGuildSystemPrompt("Initial Guild prompt.", testOpenUIPrompt)

	// 1. Primary Guild-managed Agent & Template.
	primary := &kagent.K8sAgentCRD{
		APIVersion: kagent.KagentAPIVersion,
		Kind:       "Agent",
		Metadata: kagent.K8sObjectMeta{
			Name:            "guild-managed",
			Namespace:       "kagent",
			UID:             primaryUID,
			Generation:      1,
			ResourceVersion: "1",
			Annotations: map[string]string{
				kagent.GuildAgentOwnerAnnotation: "kagent/guild-managed",
				kagent.LifecycleEventsAnnotation: `{"firstPrompt":true,"successfulTurn":false}`,
			},
		},
		Status: &kagent.K8sAgentStatus{
			ObservedGeneration:       1,
			DesiredRevision:          "rev-1",
			LatestSuccessfulRevision: "rev-1",
			Conditions:               []kagent.K8sCondition{{Type: "Ready", Status: "True", Reason: "Reconciled"}},
		},
	}
	primary.Spec.HarnessRef = &struct {
		Name string `json:"name"`
	}{Name: "adk-overlay"}
	primary.Spec.Template = &struct {
		Ref *struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace,omitempty"`
		} `json:"ref,omitempty"`
		Inline *kagent.K8sAgentTemplateSpec `json:"inline,omitempty"`
	}{
		Ref: &struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace,omitempty"`
		}{Name: "guild-managed"},
	}
	primary.Spec.EgressPolicyRefs = []kagent.K8sNamedRef{{Name: "guild-hosted-files"}}
	m.agents["guild-managed"] = primary
	m.templates["guild-managed"] = &kagent.K8sAgentTemplateCRD{
		APIVersion: kagent.KagentAPIVersion,
		Kind:       "AgentTemplate",
		Metadata: kagent.K8sObjectMeta{
			Name:            "guild-managed",
			Namespace:       "kagent",
			ResourceVersion: "1",
			Annotations:     map[string]string{kagent.GuildAgentOwnerAnnotation: "kagent/guild-managed"},
		},
		Spec: kagent.K8sAgentTemplateSpec{
			Description:  "Guild Assistant",
			ModelConfig:  &kagent.K8sNamedRef{Name: "default-model"},
			SystemPrompt: compiledInitial,
			Tools: []kagent.K8sToolBinding{
				{MCP: &kagent.K8sMCPToolBinding{
					Server: &kagent.K8sMCPServerRef{Kind: "RemoteMCPServer", Name: "guild-machine-tools"},
					Tools:  []string{"project_status", "project_read"},
				}},
				{MCP: &kagent.K8sMCPToolBinding{
					Server:          &kagent.K8sMCPServerRef{Kind: "RemoteMCPServer", Name: "guild-machine-tools-write"},
					Tools:           []string{"project_write", "project_edit", "project_exec"},
					RequireApproval: true,
				}},
			},
		},
	}

	// 2. Secondary Guild-managed Agent (on prime harness without lifecycle hooks).
	secondary := &kagent.K8sAgentCRD{
		APIVersion: kagent.KagentAPIVersion,
		Kind:       "Agent",
		Metadata: kagent.K8sObjectMeta{
			Name:            "guild-managed-analyst",
			Namespace:       "kagent",
			UID:             secondaryUID,
			Generation:      1,
			ResourceVersion: "2",
			Annotations: map[string]string{
				kagent.GuildAgentOwnerAnnotation:       "kagent/guild-managed-analyst",
				kagent.GuildAgentDisplayNameAnnotation: "Data Analyst",
			},
		},
		Status: &kagent.K8sAgentStatus{
			ObservedGeneration:       1,
			DesiredRevision:          "rev-1",
			LatestSuccessfulRevision: "rev-1",
			Conditions:               []kagent.K8sCondition{{Type: "Ready", Status: "True", Reason: "Reconciled"}},
		},
	}
	secondary.Spec.HarnessRef = &struct {
		Name string `json:"name"`
	}{Name: "prime"}
	secondary.Spec.Template = &struct {
		Ref *struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace,omitempty"`
		} `json:"ref,omitempty"`
		Inline *kagent.K8sAgentTemplateSpec `json:"inline,omitempty"`
	}{
		Ref: &struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace,omitempty"`
		}{Name: "guild-managed-analyst"},
	}
	m.agents["guild-managed-analyst"] = secondary
	m.templates["guild-managed-analyst"] = &kagent.K8sAgentTemplateCRD{
		APIVersion: kagent.KagentAPIVersion,
		Kind:       "AgentTemplate",
		Metadata: kagent.K8sObjectMeta{
			Name:            "guild-managed-analyst",
			Namespace:       "kagent",
			ResourceVersion: "2",
			Annotations:     map[string]string{kagent.GuildAgentOwnerAnnotation: "kagent/guild-managed-analyst"},
		},
		Spec: kagent.K8sAgentTemplateSpec{
			Description:  "Data Analyst",
			ModelConfig:  &kagent.K8sNamedRef{Name: "default-model"},
			SystemPrompt: compiledInitial,
		},
	}

	// 3. External (non-Guild-managed) kagent Agent.
	ext := &kagent.K8sAgentCRD{
		APIVersion: kagent.KagentAPIVersion,
		Kind:       "Agent",
		Metadata: kagent.K8sObjectMeta{
			Name:            "external-ops-bot",
			Namespace:       "kagent",
			UID:             externalUID,
			Generation:      1,
			ResourceVersion: "3",
			Annotations: map[string]string{
				kagent.KagentDisplayNameAnnotation: "External Ops Bot",
			},
		},
		Status: &kagent.K8sAgentStatus{
			ObservedGeneration:       1,
			DesiredRevision:          "rev-9",
			LatestSuccessfulRevision: "rev-9",
			Conditions:               []kagent.K8sCondition{{Type: "Ready", Status: "True", Reason: "Reconciled"}},
		},
	}
	ext.Spec.HarnessRef = &struct {
		Name string `json:"name"`
	}{Name: "adk-overlay"}
	ext.Spec.Template = &struct {
		Ref *struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace,omitempty"`
		} `json:"ref,omitempty"`
		Inline *kagent.K8sAgentTemplateSpec `json:"inline,omitempty"`
	}{
		Ref: &struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace,omitempty"`
		}{Name: "external-ops-bot"},
	}
	m.agents["external-ops-bot"] = ext
	m.templates["external-ops-bot"] = &kagent.K8sAgentTemplateCRD{
		Metadata: kagent.K8sObjectMeta{Name: "external-ops-bot", Namespace: "kagent", ResourceVersion: "3"},
		Spec: kagent.K8sAgentTemplateSpec{
			ModelConfig:  &kagent.K8sNamedRef{Name: "reasoning-model"},
			SystemPrompt: "External prompt not owned by Guild.",
		},
	}
}

func (h *registryHarness) doJSON(caller *testCaller, method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if caller != nil {
		req = req.WithContext(context.WithValue(req.Context(), callerCtxKey{}, *caller))
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func TestControlCenterAgentRegistryAndSharedPromptEndToEnd(t *testing.T) {
	h := setupRegistryHarness(t, true)
	admin := &testCaller{orgID: h.orgID, isAdmin: true}
	member := &testCaller{orgID: h.orgID, isAdmin: false}
	otherAdmin := &testCaller{orgID: h.otherOrg, isAdmin: true}

	// --- Negative Auth Checks across all 10 routes ---
	allRoutes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/org/managed-assistant", nil},
		{http.MethodPut, "/api/v1/org/managed-assistant", map[string]any{"prompt": "hi"}},
		{http.MethodGet, "/api/v1/org/assistant-registry", nil},
		{http.MethodPost, "/api/v1/org/assistant-registry", map[string]any{"name": "x", "harness": "adk-overlay"}},
		{http.MethodPut, "/api/v1/org/assistant-registry", map[string]any{"uid": h.primaryUID, "available": false}},
		{http.MethodGet, "/api/v1/org/assistant-registry/tool-catalog", nil},
		{http.MethodGet, "/api/v1/org/assistant-registry/" + h.primaryUID, nil},
		{http.MethodPut, "/api/v1/org/assistant-registry/" + h.primaryUID, map[string]any{"displayName": "X"}},
		{http.MethodPut, "/api/v1/org/assistant-registry/" + h.primaryUID + "/tools", map[string]any{"server": "guild:tools", "tools": []string{}}},
		{http.MethodPut, "/api/v1/org/assistant-registry/" + h.primaryUID + "/hooks", map[string]any{"firstPrompt": true, "successfulTurn": true}},
	}
	for _, rt := range allRoutes {
		if code, _ := h.doJSON(member, rt.method, rt.path, rt.body); code != http.StatusForbidden {
			t.Fatalf("non-admin %s %s: expected 403, got %d", rt.method, rt.path, code)
		}
		if code, _ := h.doJSON(otherAdmin, rt.method, rt.path, rt.body); code != http.StatusForbidden {
			t.Fatalf("secondary-org admin %s %s: expected 403, got %d", rt.method, rt.path, code)
		}
	}

	// --- 1. GET /api/v1/org/managed-assistant ---
	code, raw := h.doJSON(admin, http.MethodGet, "/api/v1/org/managed-assistant", nil)
	if code != http.StatusOK {
		t.Fatalf("GET managed-assistant: %d %s", code, raw)
	}
	var managed kagent.ManagedAssistantResponse
	if err := json.Unmarshal(raw, &managed); err != nil {
		t.Fatalf("decode managed-assistant: %v", err)
	}
	if !managed.Enabled || managed.Prompt != "Initial Guild prompt." || managed.Harness != "adk-overlay" {
		t.Fatalf("unexpected managed-assistant response: %+v", managed)
	}
	if len(managed.Harnesses) != 2 || managed.Harnesses[0] != "adk-overlay" || managed.Harnesses[1] != "prime" {
		t.Fatalf("unexpected harnesses: %+v", managed.Harnesses)
	}

	// --- 2. PUT /api/v1/org/managed-assistant ---
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/managed-assistant", map[string]any{
		"prompt": "You are Example Corp Assistant. Be concise and accurate.",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT managed-assistant: %d %s", code, raw)
	}
	var savedManaged kagent.ManagedAssistantResponse
	if err := json.Unmarshal(raw, &savedManaged); err != nil {
		t.Fatalf("decode saved managed-assistant: %v", err)
	}
	if !savedManaged.Enabled || savedManaged.Prompt != "You are Example Corp Assistant. Be concise and accurate." {
		t.Fatalf("unexpected saved managed-assistant: %+v", savedManaged)
	}
	if savedManaged.Propagation == nil || savedManaged.Propagation.Updated != 2 || len(savedManaged.Propagation.Failed) != 0 {
		t.Fatalf("expected propagation updated=2 failed=[], got %+v", savedManaged.Propagation)
	}
	if savedManaged.Rollout == nil || savedManaged.Rollout.State != "ready" || savedManaged.Rollout.Revision == "" {
		t.Fatalf("expected rollout ready, got %+v", savedManaged.Rollout)
	}
	// Verify org_kv persisted prompt.
	kvPrompt, ok, err := h.orgStore.GetKV(context.Background(), h.orgID, org.KVManagedAssistantPrompt)
	if err != nil || !ok || kvPrompt != "You are Example Corp Assistant. Be concise and accurate." {
		t.Fatalf("expected org_kv prompt persisted, got %q ok=%v err=%v", kvPrompt, ok, err)
	}
	// Verify BOTH primary & secondary AgentTemplates contain {{GUILD_INSTRUCTIONS}} AND OpenUI prompt, while external is untouched!
	for _, tmplName := range []string{"guild-managed", "guild-managed-analyst"} {
		sp := h.k8s.templates[tmplName].Spec.SystemPrompt
		if !strings.Contains(sp, "You are Example Corp Assistant.") ||
			!strings.Contains(sp, kagent.GuildInstructionsPlaceholder) ||
			!strings.Contains(sp, testOpenUIPrompt) {
			t.Fatalf("template %s missing expected prompt/placeholder/openui: %q", tmplName, sp)
		}
	}
	if h.k8s.templates["external-ops-bot"].Spec.SystemPrompt != "External prompt not owned by Guild." {
		t.Fatalf("external template must not be modified on shared prompt save")
	}

	// Invalid harness on PUT managed-assistant -> 400.
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/managed-assistant", map[string]any{
		"prompt": "Valid prompt", "harness": "nonexistent-harness",
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nonexistent harness, got %d", code)
	}

	// --- 3. GET /api/v1/org/assistant-registry ---
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry", nil)
	if code != http.StatusOK {
		t.Fatalf("GET assistant-registry: %d %s", code, raw)
	}
	var reg kagent.AssistantRegistryResponse
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatalf("decode assistant-registry: %v", err)
	}
	if len(reg.Agents) != 3 || !reg.ProvisioningEnabled ||
		reg.DefaultHarness == nil || *reg.DefaultHarness != "adk-overlay" ||
		reg.DefaultModelConfig == nil || *reg.DefaultModelConfig != "default-model" {
		t.Fatalf("unexpected registry response: %+v", reg)
	}
	if len(reg.ModelConfigs) != 2 || len(reg.Harnesses) != 2 {
		t.Fatalf("unexpected harnesses/modelConfigs: %+v", reg)
	}

	// --- 4. POST /api/v1/org/assistant-registry ---
	code, raw = h.doJSON(admin, http.MethodPost, "/api/v1/org/assistant-registry", map[string]any{
		"name":        "support-bot",
		"harness":     "adk-overlay",
		"modelConfig": "reasoning-model",
		"displayName": "Support Bot",
	})
	if code != http.StatusOK {
		t.Fatalf("POST assistant-registry: %d %s", code, raw)
	}
	var provResp struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &provResp); err != nil || provResp.Target != "kagent/guild-managed-support-bot" {
		t.Fatalf("unexpected provision response: %s", raw)
	}
	// Verify provisioned AgentTemplate & Agent CRDs.
	provTmpl := h.k8s.templates["guild-managed-support-bot"]
	provAgent := h.k8s.agents["guild-managed-support-bot"]
	if provTmpl == nil || provAgent == nil {
		t.Fatalf("expected provisioned Agent & AgentTemplate in mock K8s")
	}
	if provTmpl.Metadata.Annotations[kagent.GuildAgentOwnerAnnotation] != "kagent/guild-managed-support-bot" {
		t.Fatalf("missing ownership annotation on template: %+v", provTmpl.Metadata.Annotations)
	}
	if !strings.Contains(provTmpl.Spec.SystemPrompt, kagent.GuildInstructionsPlaceholder) ||
		!strings.Contains(provTmpl.Spec.SystemPrompt, testOpenUIPrompt) ||
		!strings.Contains(provTmpl.Spec.SystemPrompt, "Example Corp Assistant") {
		t.Fatalf("provisioned template prompt missing shared prompt / placeholder / openui: %q", provTmpl.Spec.SystemPrompt)
	}
	if provAgent.Metadata.Annotations[kagent.GuildAgentDisplayNameAnnotation] != "Support Bot" {
		t.Fatalf("missing display name annotation on provisioned agent")
	}
	// Duplicate name -> 409 Conflict.
	if code, _ := h.doJSON(admin, http.MethodPost, "/api/v1/org/assistant-registry", map[string]any{
		"name": "support-bot", "harness": "adk-overlay",
	}); code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate provision, got %d", code)
	}

	// --- 5. PUT /api/v1/org/assistant-registry (availability toggle + reset + reject external) ---
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry", map[string]any{
		"uid":       provAgent.Metadata.UID,
		"available": false,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT assistant-registry availability=false: %d %s", code, raw)
	}
	var availResp kagent.RegisteredAssistant
	if err := json.Unmarshal(raw, &availResp); err != nil || availResp.Available || availResp.Override == nil || *availResp.Override {
		t.Fatalf("expected available=false override=false, got %+v", availResp)
	}
	// Reset availability back to default (null).
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry", map[string]any{
		"uid":       provAgent.Metadata.UID,
		"available": nil,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT assistant-registry availability=null: %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &availResp); err != nil || !availResp.Available || availResp.Override != nil {
		t.Fatalf("expected available=true override=nil after reset, got %+v", availResp)
	}
	// Mutating external Agent -> 403 Forbidden!
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry", map[string]any{
		"uid": h.externalUID, "available": false,
	}); code != http.StatusForbidden {
		t.Fatalf("expected 403 mutating external agent availability, got %d", code)
	}

	// --- 6. GET /api/v1/org/assistant-registry/tool-catalog ---
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/tool-catalog", nil)
	if code != http.StatusOK {
		t.Fatalf("GET tool-catalog: %d %s", code, raw)
	}
	var catalog kagent.ToolCatalogResponse
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatalf("decode tool-catalog: %v", err)
	}
	if len(catalog.Servers) != 4 || catalog.Servers[0].Name != kagent.GuildToolsCatalogServer {
		t.Fatalf("expected 4 tool catalog servers starting with guild:tools, got %+v", catalog.Servers)
	}
	byName := make(map[string]kagent.ToolCatalogServer)
	for _, s := range catalog.Servers {
		byName[s.Name] = s
	}
	if byName["guild-organization-mcp"].Source != "Agent Gateway" || len(byName["guild-organization-mcp"].Tools) != 2 {
		t.Fatalf("expected live Agent Gateway tools, got %+v", byName["guild-organization-mcp"])
	}
	if byName["kagent-docs"].Source != "kagent" || len(byName["kagent-docs"].Tools) != 2 {
		t.Fatalf("expected kagent-docs discoveredTools, got %+v", byName["kagent-docs"])
	}
	if byName["offline-mcp"].Tools != nil {
		t.Fatalf("expected offline-mcp tools=nil (unavailable), got %+v", byName["offline-mcp"])
	}

	// --- 7. GET /api/v1/org/assistant-registry/{uid} ---
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/"+h.primaryUID, nil)
	if code != http.StatusOK {
		t.Fatalf("GET inspect primary: %d %s", code, raw)
	}
	var details kagent.AssistantDetails
	if err := json.Unmarshal(raw, &details); err != nil {
		t.Fatalf("decode inspect primary: %v", err)
	}
	if !details.GuildProvisioned || !details.Ready || details.TemplateName == nil || *details.TemplateName != "guild-managed" ||
		details.SystemPrompt == nil || details.TurnTemplate == nil || details.Hooks == nil ||
		!details.Hooks.FirstPrompt || details.Hooks.SuccessfulTurn || len(details.GuildTools) != 5 {
		t.Fatalf("unexpected primary details: %+v", details)
	}
	// Inspect external Agent: read-only, no systemPrompt/turnTemplate/hooks.
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/"+h.externalUID, nil)
	if code != http.StatusOK {
		t.Fatalf("GET inspect external: %d %s", code, raw)
	}
	var extDetails kagent.AssistantDetails
	if err := json.Unmarshal(raw, &extDetails); err != nil {
		t.Fatalf("decode inspect external: %v", err)
	}
	if extDetails.GuildProvisioned || extDetails.SystemPrompt != nil || extDetails.TurnTemplate != nil || extDetails.Hooks != nil {
		t.Fatalf("external details leaked managed fields: %+v", extDetails)
	}

	// --- 8. PUT /api/v1/org/assistant-registry/{uid} ---
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.secondaryUID, map[string]any{
		"displayName":  "Revenue Analyst",
		"available":    false,
		"systemPrompt": "You specialize in revenue analytics.",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT assistant/{uid}: %d %s", code, raw)
	}
	var updatedSec kagent.RegisteredAssistant
	if err := json.Unmarshal(raw, &updatedSec); err != nil {
		t.Fatalf("decode updated secondary: %v", err)
	}
	if updatedSec.DisplayName == nil || *updatedSec.DisplayName != "Revenue Analyst" || updatedSec.Available {
		t.Fatalf("unexpected updated secondary: %+v", updatedSec)
	}
	secPrompt := h.k8s.templates["guild-managed-analyst"].Spec.SystemPrompt
	if !strings.Contains(secPrompt, "You specialize in revenue analytics.") ||
		!strings.Contains(secPrompt, kagent.GuildInstructionsPlaceholder) ||
		!strings.Contains(secPrompt, testOpenUIPrompt) {
		t.Fatalf("secondary template systemPrompt missing expected sections: %q", secPrompt)
	}
	// Reject mutating external Agent -> 403 Forbidden!
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.externalUID, map[string]any{
		"displayName": "Hijacked",
	}); code != http.StatusForbidden {
		t.Fatalf("expected 403 mutating external agent via PUT /{uid}, got %d", code)
	}

	// --- 9. PUT /api/v1/org/assistant-registry/{uid}/tools ---
	// Attach kagent-docs search_docs tool.
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.primaryUID+"/tools", map[string]any{
		"server": "kagent-docs",
		"tools":  []string{"search_docs"},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT tools kagent-docs: %d %s", code, raw)
	}
	var toolsDetails kagent.AssistantDetails
	if err := json.Unmarshal(raw, &toolsDetails); err != nil {
		t.Fatalf("decode tools details: %v", err)
	}
	foundDocs := false
	for _, tb := range toolsDetails.Tools {
		if tb.MCP != nil && tb.MCP.Server != nil && tb.MCP.Server.Name == "kagent-docs" && len(tb.MCP.Tools) == 1 && tb.MCP.Tools[0] == "search_docs" {
			foundDocs = true
		}
	}
	if !foundDocs {
		t.Fatalf("expected kagent-docs binding attached, got %+v", toolsDetails.Tools)
	}
	// Restrict guild:tools to project_status only.
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.primaryUID+"/tools", map[string]any{
		"server": kagent.GuildToolsCatalogServer,
		"tools":  []string{"project_status"},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT tools guild:tools: %d %s", code, raw)
	}
	if err := json.Unmarshal(raw, &toolsDetails); err != nil || len(toolsDetails.GuildTools) != 1 || toolsDetails.GuildTools[0] != "project_status" {
		t.Fatalf("expected guildTools=[project_status], got %+v", toolsDetails.GuildTools)
	}
	// Unknown tool rejected -> 400.
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.primaryUID+"/tools", map[string]any{
		"server": "kagent-docs", "tools": []string{"nonexistent_tool"},
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for tool outside catalog, got %d", code)
	}
	// External Agent tools mutation rejected -> 403.
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.externalUID+"/tools", map[string]any{
		"server": "kagent-docs", "tools": []string{"search_docs"},
	}); code != http.StatusForbidden {
		t.Fatalf("expected 403 mutating external agent tools, got %d", code)
	}

	// --- 10. PUT /api/v1/org/assistant-registry/{uid}/hooks ---
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.primaryUID+"/hooks", map[string]any{
		"firstPrompt":    false,
		"successfulTurn": true,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT hooks: %d %s", code, raw)
	}
	var hooksDetails kagent.AssistantDetails
	if err := json.Unmarshal(raw, &hooksDetails); err != nil {
		t.Fatalf("decode hooks details: %v", err)
	}
	if hooksDetails.Hooks == nil || hooksDetails.Hooks.FirstPrompt || !hooksDetails.Hooks.SuccessfulTurn {
		t.Fatalf("expected hooks {firstPrompt:false, successfulTurn:true}, got %+v", hooksDetails.Hooks)
	}
	// Verify harness lifecycle egress policy was attached automatically!
	hasMemoryPolicy := false
	for _, p := range hooksDetails.EgressPolicies {
		if p == "guild-memory-egress" {
			hasMemoryPolicy = true
		}
	}
	if !hasMemoryPolicy {
		t.Fatalf("expected lifecycle egress policy attached, got %+v", hooksDetails.EgressPolicies)
	}
	// Secondary agent on prime harness (no lifecycle hooks) -> 400.
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.secondaryUID+"/hooks", map[string]any{
		"firstPrompt": true, "successfulTurn": false,
	}); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for harness without hooks, got %d", code)
	}
	// External agent hooks mutation -> 403.
	if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+h.externalUID+"/hooks", map[string]any{
		"firstPrompt": true, "successfulTurn": false,
	}); code != http.StatusForbidden {
		t.Fatalf("expected 403 mutating external agent hooks, got %d", code)
	}
}

func TestControlCenterGracefulDegradationWithoutKubernetes(t *testing.T) {
	h := setupRegistryHarness(t, false)
	admin := &testCaller{orgID: h.orgID, isAdmin: true}

	// GET managed-assistant degrades cleanly using default / org_kv.
	code, raw := h.doJSON(admin, http.MethodGet, "/api/v1/org/managed-assistant", nil)
	if code != http.StatusOK {
		t.Fatalf("GET managed-assistant without k8s: %d %s", code, raw)
	}
	var managed kagent.ManagedAssistantResponse
	if err := json.Unmarshal(raw, &managed); err != nil || !managed.Enabled || managed.Prompt != kagent.DefaultManagedPrompt {
		t.Fatalf("unexpected managed-assistant without k8s: %+v", managed)
	}

	// PUT managed-assistant persists to org_kv without K8s.
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/managed-assistant", map[string]any{
		"prompt": "Offline saved prompt.",
	})
	if code != http.StatusOK {
		t.Fatalf("PUT managed-assistant without k8s: %d %s", code, raw)
	}
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/managed-assistant", nil)
	if err := json.Unmarshal(raw, &managed); code != http.StatusOK || err != nil || managed.Prompt != "Offline saved prompt." {
		t.Fatalf("expected saved org_kv prompt on reload without k8s, got %d %+v", code, managed)
	}

	// GET assistant-registry degrades cleanly with empty lists & provisioningEnabled=false.
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry", nil)
	if code != http.StatusOK {
		t.Fatalf("GET assistant-registry without k8s: %d %s", code, raw)
	}
	var reg kagent.AssistantRegistryResponse
	if err := json.Unmarshal(raw, &reg); err != nil || len(reg.Agents) != 0 || reg.ProvisioningEnabled {
		t.Fatalf("unexpected registry without k8s: %+v", reg)
	}

	// GET tool-catalog still returns guild:tools.
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/tool-catalog", nil)
	if code != http.StatusOK {
		t.Fatalf("GET tool-catalog without k8s: %d %s", code, raw)
	}
	var catalog kagent.ToolCatalogResponse
	if err := json.Unmarshal(raw, &catalog); err != nil || len(catalog.Servers) != 1 || catalog.Servers[0].Name != kagent.GuildToolsCatalogServer {
		t.Fatalf("unexpected tool-catalog without k8s: %+v", catalog)
	}

	// POST assistant-registry returns 503 when K8s is unavailable.
	if code, _ := h.doJSON(admin, http.MethodPost, "/api/v1/org/assistant-registry", map[string]any{
		"name": "offline-bot", "harness": "adk-overlay",
	}); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 provisioning without k8s, got %d", code)
	}

	// GET inspect returns 404 when K8s is unavailable.
	if code, _ := h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/"+crypto.UUIDv7(), nil); code != http.StatusNotFound {
		t.Fatalf("expected 404 inspecting agent without k8s, got %d", code)
	}
}

// TestAdvertisedMachineToolBindingsAndCatalog verifies that guild:tools and provisioned
// AgentTemplate MCP bindings use the exact advertised paired-Machine tool names from
// machines/mcp.go and bind read vs write/edit/exec tools to the matching servers.
func TestAdvertisedMachineToolBindingsAndCatalog(t *testing.T) {
	h := setupRegistryHarness(t, true)
	// Clear MachineWriteTools to verify default binding still targets guild-machine-tools-write.
	h.cfg.Kagent.ManagedAgent.MachineTools = ""
	h.cfg.Kagent.ManagedAgent.MachineWriteTools = ""
	admin := &testCaller{orgID: h.orgID, isAdmin: true}

	// 1. Catalog advertises exact read + write/edit/exec tool names and no retired names.
	code, raw := h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/tool-catalog", nil)
	if code != http.StatusOK {
		t.Fatalf("GET tool-catalog: %d %s", code, raw)
	}
	var catalog kagent.ToolCatalogResponse
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatalf("decode tool-catalog: %v", err)
	}
	var guildTools []kagent.CatalogTool
	for _, srv := range catalog.Servers {
		if srv.Name == kagent.GuildToolsCatalogServer {
			guildTools = srv.Tools
			break
		}
	}
	wantApproval := map[string]bool{
		"project_status": false,
		"project_read":   false,
		"project_write":  true,
		"project_edit":   true,
		"project_exec":   true,
	}
	if len(guildTools) != len(wantApproval) {
		t.Fatalf("expected %d guild:tools entries, got %+v", len(wantApproval), guildTools)
	}
	for _, tool := range guildTools {
		want, ok := wantApproval[tool.Name]
		if !ok {
			t.Fatalf("unexpected tool in guild:tools catalog: %q", tool.Name)
		}
		if tool.RequireApproval == nil || *tool.RequireApproval != want {
			t.Fatalf("tool %q RequireApproval=%v, want %v", tool.Name, tool.RequireApproval, want)
		}
	}

	// 2. Provisioned AgentTemplate binds read tools to guild-machine-tools and write/edit/exec
	// tools to guild-machine-tools-write with RequireApproval=true.
	code, raw = h.doJSON(admin, http.MethodPost, "/api/v1/org/assistant-registry", map[string]any{
		"name":    "machine-worker",
		"harness": "adk-overlay",
	})
	if code != http.StatusOK {
		t.Fatalf("POST assistant-registry: %d %s", code, raw)
	}
	tmpl := h.k8s.templates["guild-managed-machine-worker"]
	if tmpl == nil {
		t.Fatal("expected provisioned AgentTemplate guild-managed-machine-worker")
	}
	byServer := make(map[string]*kagent.K8sMCPToolBinding)
	for _, tb := range tmpl.Spec.Tools {
		if tb.MCP != nil && tb.MCP.Server != nil {
			byServer[tb.MCP.Server.Name] = tb.MCP
		}
	}
	readBinding := byServer["guild-machine-tools"]
	writeBinding := byServer["guild-machine-tools-write"]
	if readBinding == nil || readBinding.RequireApproval || strings.Join(readBinding.Tools, ",") != "project_status,project_read" {
		t.Fatalf("unexpected read machine binding: %+v", readBinding)
	}
	if writeBinding == nil || !writeBinding.RequireApproval || strings.Join(writeBinding.Tools, ",") != "project_write,project_edit,project_exec" {
		t.Fatalf("unexpected write machine binding: %+v", writeBinding)
	}

	// 3. ConfigureTools splits advertised read vs write/edit/exec tools across the two servers.
	workerUID := h.k8s.agents["guild-managed-machine-worker"].Metadata.UID
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+workerUID+"/tools", map[string]any{
		"server": kagent.GuildToolsCatalogServer,
		"tools":  []string{"project_read", "project_edit", "project_exec"},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT tools guild:tools: %d %s", code, raw)
	}
	var updated kagent.AssistantDetails
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatalf("decode updated details: %v", err)
	}
	if strings.Join(updated.GuildTools, ",") != "project_read,project_edit,project_exec" {
		t.Fatalf("unexpected updated GuildTools: %+v", updated.GuildTools)
	}
	updatedBySrv := make(map[string]*kagent.DetailMCPBinding)
	for _, tb := range updated.Tools {
		if tb.MCP != nil && tb.MCP.Server != nil {
			updatedBySrv[tb.MCP.Server.Name] = tb.MCP
		}
	}
	if b := updatedBySrv["guild-machine-tools"]; b == nil || b.RequireApproval || strings.Join(b.Tools, ",") != "project_read" {
		t.Fatalf("unexpected updated read binding: %+v", b)
	}
	if b := updatedBySrv["guild-machine-tools-write"]; b == nil || !b.RequireApproval || strings.Join(b.Tools, ",") != "project_edit,project_exec" {
		t.Fatalf("unexpected updated write binding: %+v", b)
	}

	// 4. Retired machine tool names are rejected with 400 Bad Request when requested directly.
	for _, retired := range []string{"project_read_text", "project_write_text", "project_execute"} {
		if code, _ := h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+workerUID+"/tools", map[string]any{
			"server": kagent.GuildToolsCatalogServer,
			"tools":  []string{retired},
		}); code != http.StatusBadRequest {
			t.Fatalf("expected 400 for retired tool %q, got %d", retired, code)
		}
	}

	// 5. Legacy AgentTemplate bindings containing retired Guild machine tool names can be
	// migrated cleanly via ConfigureTools, while unknown custom bindings are still blocked.
	tmpl = h.k8s.templates["guild-managed-machine-worker"]
	tmpl.Spec.Tools = []kagent.K8sToolBinding{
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
	}
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+workerUID+"/tools", map[string]any{
		"server": kagent.GuildToolsCatalogServer,
		"tools":  []string{"project_status", "project_read", "project_write", "project_edit", "project_exec"},
	})
	if code != http.StatusOK {
		t.Fatalf("expected legacy machine tool bindings to migrate cleanly, got %d %s", code, raw)
	}
	var migrated kagent.AssistantDetails
	if err := json.Unmarshal(raw, &migrated); err != nil {
		t.Fatalf("decode migrated details: %v", err)
	}
	if strings.Join(migrated.GuildTools, ",") != "project_status,project_read,project_write,project_edit,project_exec" {
		t.Fatalf("unexpected migrated GuildTools: %+v", migrated.GuildTools)
	}

	// Custom operator-added machine tool name must still be protected.
	tmpl = h.k8s.templates["guild-managed-machine-worker"]
	tmpl.Spec.Tools = []kagent.K8sToolBinding{
		{
			MCP: &kagent.K8sMCPToolBinding{
				Server: &kagent.K8sMCPServerRef{Kind: "RemoteMCPServer", Name: "guild-machine-tools"},
				Tools:  []string{"project_status", "custom_operator_tool"},
			},
		},
	}
	if code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+workerUID+"/tools", map[string]any{
		"server": kagent.GuildToolsCatalogServer,
		"tools":  []string{"project_status", "project_read"},
	}); code != http.StatusBadRequest || !strings.Contains(string(raw), "additional machine bindings") {
		t.Fatalf("expected 400 additional machine bindings for custom tool, got %d %s", code, raw)
	}
}

func TestGuildToolsAppCallFunctionRequiresApprovalBinding(t *testing.T) {
	h := setupRegistryHarness(t, true)
	admin := &testCaller{orgID: h.orgID, isAdmin: true}

	// Register guild-tools in mock K8s with discovered tools for catalog + ConfigureTools testing.
	h.k8s.mcpServers["guild-tools"] = &kagent.K8sRemoteMCPServerCRD{
		Metadata: kagent.K8sObjectMeta{Name: "guild-tools"},
		Status: &struct {
			DiscoveredTools []kagent.K8sDiscoveredTool `json:"discoveredTools,omitempty"`
		}{
			DiscoveredTools: []kagent.K8sDiscoveredTool{
				{Name: "thread_history", Description: "Read thread history"},
				{Name: "app_list", Description: "List visible apps"},
				{Name: "app_call_function", Description: "Call a named app data function"},
				{Name: "skill_search", Description: "Search org skills"},
			},
		},
	}

	// 1. Provisioned AgentTemplate splits guild-tools into standard (RequireApproval=false)
	// and app_call_function (RequireApproval=true).
	code, raw := h.doJSON(admin, http.MethodPost, "/api/v1/org/assistant-registry", map[string]any{
		"name":    "app-runner",
		"harness": "adk-overlay",
	})
	if code != http.StatusOK {
		t.Fatalf("POST assistant-registry: %d %s", code, raw)
	}
	tmpl := h.k8s.templates["guild-managed-app-runner"]
	if tmpl == nil {
		t.Fatal("expected provisioned AgentTemplate guild-managed-app-runner")
	}

	var stdBinding, approvalBinding *kagent.K8sMCPToolBinding
	for _, tb := range tmpl.Spec.Tools {
		if tb.MCP == nil || tb.MCP.Server == nil || tb.MCP.Server.Name != "guild-tools" {
			continue
		}
		if tb.MCP.RequireApproval {
			approvalBinding = tb.MCP
		} else {
			stdBinding = tb.MCP
		}
	}
	if stdBinding == nil {
		t.Fatalf("expected non-approval guild-tools binding, got %+v", tmpl.Spec.Tools)
	}
	if approvalBinding == nil {
		t.Fatalf("expected approval-required guild-tools binding for app_call_function, got %+v", tmpl.Spec.Tools)
	}
	if strings.Join(approvalBinding.Tools, ",") != "app_call_function" {
		t.Fatalf("expected approval guild-tools binding=[app_call_function], got %+v", approvalBinding.Tools)
	}
	for _, toolName := range stdBinding.Tools {
		if toolName == "app_call_function" {
			t.Fatalf("app_call_function must not appear in non-approval guild-tools binding: %+v", stdBinding.Tools)
		}
	}
	wantStd := []string{
		"thread_history", "thread_search",
		"app_list", "app_get", "app_publish", "app_update", "app_share",
		"skill_search", "skill_read", "skill_publish",
		"list_routines", "create_routine", "update_routine", "delete_routine",
	}
	if strings.Join(stdBinding.Tools, ",") != strings.Join(wantStd, ",") {
		t.Fatalf("unexpected standard guild-tools binding: got %v want %v", stdBinding.Tools, wantStd)
	}

	// 2. ToolCatalog marks app_call_function with RequireApproval=true.
	code, raw = h.doJSON(admin, http.MethodGet, "/api/v1/org/assistant-registry/tool-catalog", nil)
	if code != http.StatusOK {
		t.Fatalf("GET tool-catalog: %d %s", code, raw)
	}
	var catalog kagent.ToolCatalogResponse
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatalf("decode tool-catalog: %v", err)
	}
	var sawAppCallInCatalog bool
	for _, srv := range catalog.Servers {
		if srv.Name != "guild-tools" {
			continue
		}
		for _, tool := range srv.Tools {
			if tool.Name == "app_call_function" {
				sawAppCallInCatalog = true
				if tool.RequireApproval == nil || !*tool.RequireApproval {
					t.Fatalf("expected app_call_function catalog entry RequireApproval=true, got %+v", tool)
				}
			}
		}
	}
	if !sawAppCallInCatalog {
		t.Fatalf("expected guild-tools/app_call_function in tool catalog, got %+v", catalog.Servers)
	}

	// 3. ConfigureTools on guild-tools preserves RequireApproval=true for app_call_function
	// and RequireApproval=false for standard Guild tools.
	agentUID := h.k8s.agents["guild-managed-app-runner"].Metadata.UID
	code, raw = h.doJSON(admin, http.MethodPut, "/api/v1/org/assistant-registry/"+agentUID+"/tools", map[string]any{
		"server": "guild-tools",
		"tools":  []string{"app_list", "app_call_function", "skill_search"},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT tools guild-tools: %d %s", code, raw)
	}
	var updated kagent.AssistantDetails
	if err := json.Unmarshal(raw, &updated); err != nil {
		t.Fatalf("decode updated details: %v", err)
	}
	var gotStd, gotApp *kagent.DetailMCPBinding
	for _, tb := range updated.Tools {
		if tb.MCP == nil || tb.MCP.Server == nil || tb.MCP.Server.Name != "guild-tools" {
			continue
		}
		if tb.MCP.RequireApproval {
			gotApp = tb.MCP
		} else {
			gotStd = tb.MCP
		}
	}
	if gotStd == nil || strings.Join(gotStd.Tools, ",") != "app_list,skill_search" {
		t.Fatalf("expected standard guild-tools=[app_list,skill_search], got %+v", gotStd)
	}
	if gotApp == nil || !gotApp.RequireApproval || strings.Join(gotApp.Tools, ",") != "app_call_function" {
		t.Fatalf("expected approval guild-tools=[app_call_function], got %+v", gotApp)
	}
}
