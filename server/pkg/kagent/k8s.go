package kagent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// KagentAPIVersion is the Kubernetes CRD apiVersion for kagent resources.
	KagentAPIVersion = "api.kagent.dev/v1alpha3"

	// GuildAgentOwnerAnnotation identifies kagent CRDs managed by Guild
	// (enforced by deploy/kubernetes/guild/templates/agent-manager.yaml).
	GuildAgentOwnerAnnotation = "guild.dev/managed-agent"

	// GuildAgentDisplayNameAnnotation stores the Control Center display name on a Guild-managed Agent.
	GuildAgentDisplayNameAnnotation = "guild.dev/display-name"

	// KagentDisplayNameAnnotation is kagent's optional display name annotation on external Agents.
	KagentDisplayNameAnnotation = "kagent.dev/display-name"

	// GuildAgentAvailabilityLabel stores the Work availability override ("true" / "false") on an Agent.
	GuildAgentAvailabilityLabel = "guild.dev/work-available"

	// Lifecycle hook annotations declared on compatible kagent Harnesses and Agents.
	LifecycleHooksCapabilityAnnotation = "lifecycle.agent.dev/hooks"
	LifecycleEgressPolicyAnnotation    = "lifecycle.agent.dev/egress-policy"
	LifecycleEventsAnnotation          = "lifecycle.agent.dev/events"

	// GuildInstructionsPlaceholder marks where compatible Harnesses inject per-Turn dynamic instructions.
	GuildInstructionsPlaceholder = "{{GUILD_INSTRUCTIONS}}"

	// DefaultK8sServiceAccountDir is the standard in-cluster ServiceAccount mount path.
	DefaultK8sServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	// DefaultK8sAPIBase is the in-cluster Kubernetes API base URL.
	DefaultK8sAPIBase = "https://kubernetes.default.svc"

	defaultK8sTokenReloadTTL = 30 * time.Second
)

// K8sStatusError reports a non-2xx response from the Kubernetes API server.
type K8sStatusError struct {
	Status    int
	Operation string
	Body      string
}

func (e *K8sStatusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d", e.Operation, e.Status)
}

// IsK8sStatus reports whether err wraps a K8sStatusError with the given HTTP status.
func IsK8sStatus(err error, status int) bool {
	var se *K8sStatusError
	return errors.As(err, &se) && se.Status == status
}

// K8sObjectMeta holds Kubernetes metadata fields read and written by Guild.
type K8sObjectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	Generation      int64             `json:"generation,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

// K8sNamedRef is a local Kubernetes object reference carrying a name.
type K8sNamedRef struct {
	Name string `json:"name"`
}

// K8sCondition represents one Kubernetes status condition on a kagent CRD.
type K8sCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// K8sAgentStatus holds runtime rollout status reported by the kagent controller.
type K8sAgentStatus struct {
	ObservedGeneration       int64          `json:"observedGeneration,omitempty"`
	DesiredRevision          string         `json:"desiredRevision,omitempty"`
	LatestSuccessfulRevision string         `json:"latestSuccessfulRevision,omitempty"`
	Conditions               []K8sCondition `json:"conditions,omitempty"`
}

// K8sMCPServerRef references a RemoteMCPServer in an AgentTemplate tool binding.
type K8sMCPServerRef struct {
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

// K8sMCPToolBinding binds an MCP server (and optional tool allowlist) on an AgentTemplate.
type K8sMCPToolBinding struct {
	Server          *K8sMCPServerRef `json:"server,omitempty"`
	Tools           []string         `json:"tools,omitempty"`
	RequireApproval bool             `json:"requireApproval,omitempty"`
}

// K8sSubAgentBinding binds a sub-agent reference on an AgentTemplate.
type K8sSubAgentBinding struct {
	Name string `json:"name,omitempty"`
}

// K8sToolBinding is one entry in AgentTemplate.spec.tools.
type K8sToolBinding struct {
	MCP      *K8sMCPToolBinding  `json:"mcp,omitempty"`
	SubAgent *K8sSubAgentBinding `json:"subAgent,omitempty"`
}

// K8sAgentTemplateSpec is the spec of a kagent AgentTemplate (or inline template on an Agent).
type K8sAgentTemplateSpec struct {
	Description      string           `json:"description,omitempty"`
	ModelConfig      *K8sNamedRef     `json:"modelConfig,omitempty"`
	SystemPrompt     string           `json:"systemPrompt,omitempty"`
	SystemPromptFrom json.RawMessage  `json:"systemPromptFrom,omitempty"`
	PromptTemplate   json.RawMessage  `json:"promptTemplate,omitempty"`
	Tools            []K8sToolBinding `json:"tools,omitempty"`
}

// K8sAgentCRD represents a kagent Agent custom resource (api.kagent.dev/v1alpha3).
type K8sAgentCRD struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   K8sObjectMeta `json:"metadata"`
	Spec       struct {
		HarnessRef *struct {
			Name string `json:"name"`
		} `json:"harnessRef,omitempty"`
		Template *struct {
			Ref *struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace,omitempty"`
			} `json:"ref,omitempty"`
			Inline *K8sAgentTemplateSpec `json:"inline,omitempty"`
		} `json:"template,omitempty"`
		EgressPolicyRefs []K8sNamedRef `json:"egressPolicyRefs,omitempty"`
	} `json:"spec"`
	Status *K8sAgentStatus `json:"status,omitempty"`
}

// K8sAgentTemplateCRD represents a kagent AgentTemplate custom resource.
type K8sAgentTemplateCRD struct {
	APIVersion string               `json:"apiVersion,omitempty"`
	Kind       string               `json:"kind,omitempty"`
	Metadata   K8sObjectMeta        `json:"metadata"`
	Spec       K8sAgentTemplateSpec `json:"spec"`
}

// K8sHarnessCRD represents a kagent Harness custom resource.
type K8sHarnessCRD struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   K8sObjectMeta `json:"metadata"`
}

// K8sModelConfigCRD represents a kagent ModelConfig custom resource.
type K8sModelConfigCRD struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   K8sObjectMeta `json:"metadata"`
}

// K8sDiscoveredTool is a tool entry reported on RemoteMCPServer.status.discoveredTools.
type K8sDiscoveredTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// K8sRemoteMCPServerCRD represents a kagent RemoteMCPServer custom resource.
type K8sRemoteMCPServerCRD struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   K8sObjectMeta `json:"metadata"`
	Status     *struct {
		DiscoveredTools []K8sDiscoveredTool `json:"discoveredTools,omitempty"`
	} `json:"status,omitempty"`
}

// K8sManager reads and manages Guild-scoped kagent CRDs and resolves Harness annotations.
type K8sManager interface {
	GetAgent(ctx context.Context, namespace, name string) (*K8sAgentCRD, error)
	GetAgentTemplate(ctx context.Context, namespace, name string) (*K8sAgentTemplateCRD, error)
	GetHarness(ctx context.Context, namespace, name string) (*K8sHarnessCRD, error)
	ListHarnesses(ctx context.Context, namespace string) ([]K8sHarnessCRD, error)
	PatchAgentHarness(ctx context.Context, namespace, name, resourceVersion, harnessName string) error
	PatchAgentTemplatePrompt(ctx context.Context, namespace, name, resourceVersion, systemPrompt string) error
	CompactionCommand(ctx context.Context, agentTarget string) (string, error)
}

// K8sRegistryClient extends K8sManager with full kagent CRD listing, creation, and JSON patching
// required by Control Center's Agent Registry and Shared Prompt management.
type K8sRegistryClient interface {
	K8sManager
	ListAgents(ctx context.Context, namespace string) ([]K8sAgentCRD, error)
	ListModelConfigs(ctx context.Context, namespace string) ([]K8sModelConfigCRD, error)
	ListRemoteMCPServers(ctx context.Context, namespace string) ([]K8sRemoteMCPServerCRD, error)
	CreateAgent(ctx context.Context, namespace string, agent *K8sAgentCRD) (*K8sAgentCRD, error)
	CreateAgentTemplate(ctx context.Context, namespace string, tmpl *K8sAgentTemplateCRD) (*K8sAgentTemplateCRD, error)
	PatchAgentJSON(ctx context.Context, namespace, name string, patch []map[string]any) (*K8sAgentCRD, error)
	PatchAgentTemplateJSON(ctx context.Context, namespace, name string, patch []map[string]any) (*K8sAgentTemplateCRD, error)
}

var _ K8sRegistryClient = (*HTTPK8sClient)(nil)

// HTTPK8sClient talks to the Kubernetes API for api.kagent.dev/v1alpha3 CRDs.
type HTTPK8sClient struct {
	BaseURL        string
	Token          string
	TokenPath      string
	TokenReloadTTL time.Duration
	HTTPClient     *http.Client

	tokenMu       sync.RWMutex
	cachedToken   string
	cachedModTime time.Time
	cachedSize    int64
	cachedAt      time.Time
}

func readTokenFile(path string) (string, time.Time, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	defer f.Close()
	fi, statErr := f.Stat()
	raw, err := io.ReadAll(io.LimitReader(f, 1024*1024))
	if err != nil {
		return "", time.Time{}, 0, err
	}
	var modTime time.Time
	var size int64
	if statErr == nil {
		modTime = fi.ModTime()
		size = fi.Size()
	}
	return strings.TrimSpace(string(raw)), modTime, size, nil
}

// NewInClusterK8sClient loads the Kubernetes ServiceAccount token and CA certificate.
func NewInClusterK8sClient() (*HTTPK8sClient, error) {
	return NewK8sClientFromDir(DefaultK8sAPIBase, DefaultK8sServiceAccountDir)
}

// NewK8sClientFromDir loads credentials from saDir (or creates a plain client for tests when saDir is empty).
func NewK8sClientFromDir(baseURL, saDir string) (*HTTPK8sClient, error) {
	if baseURL == "" {
		baseURL = DefaultK8sAPIBase
	}
	client := &http.Client{Timeout: 10 * time.Second}
	var (
		token     string
		tokenPath string
		modTime   time.Time
		size      int64
		cachedAt  time.Time
	)
	if saDir != "" {
		tokenPath = filepath.Join(saDir, "token")
		var err error
		token, modTime, size, err = readTokenFile(tokenPath)
		if err != nil {
			return nil, fmt.Errorf("read k8s serviceaccount token: %w", err)
		}
		cachedAt = time.Now()
		caBytes, err := os.ReadFile(filepath.Join(saDir, "ca.crt"))
		if err != nil {
			return nil, fmt.Errorf("read k8s serviceaccount ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caBytes) {
			return nil, errors.New("parse k8s ca certificate")
		}
		client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}
	}
	return &HTTPK8sClient{
		BaseURL:        strings.TrimRight(baseURL, "/"),
		Token:          token,
		TokenPath:      tokenPath,
		TokenReloadTTL: defaultK8sTokenReloadTTL,
		HTTPClient:     client,
		cachedToken:    token,
		cachedModTime:  modTime,
		cachedSize:     size,
		cachedAt:       cachedAt,
	}, nil
}

func (c *HTTPK8sClient) bearerToken(forceReload bool) string {
	if c.TokenPath == "" {
		return c.Token
	}
	ttl := c.TokenReloadTTL
	if ttl <= 0 {
		ttl = defaultK8sTokenReloadTTL
	}
	if !forceReload {
		c.tokenMu.RLock()
		cached := c.cachedToken
		modTime := c.cachedModTime
		size := c.cachedSize
		cachedAt := c.cachedAt
		c.tokenMu.RUnlock()
		if cached != "" && time.Since(cachedAt) < ttl {
			if fi, err := os.Stat(c.TokenPath); err == nil && fi.ModTime().Equal(modTime) && fi.Size() == size {
				return cached
			}
		}
	}

	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if !forceReload && c.cachedToken != "" && time.Since(c.cachedAt) < ttl {
		if fi, err := os.Stat(c.TokenPath); err == nil && fi.ModTime().Equal(c.cachedModTime) && fi.Size() == c.cachedSize {
			return c.cachedToken
		}
	}
	tok, modTime, size, err := readTokenFile(c.TokenPath)
	if err == nil && tok != "" {
		c.cachedToken = tok
		c.cachedModTime = modTime
		c.cachedSize = size
		c.cachedAt = time.Now()
		return tok
	}
	if c.cachedToken != "" {
		return c.cachedToken
	}
	return c.Token
}

func (c *HTTPK8sClient) do(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var rawBody []byte
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
	}
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	execute := func(tok string) ([]byte, int, error) {
		var rdr io.Reader
		if rawBody != nil {
			rdr = bytes.NewReader(rawBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
		if err != nil {
			return nil, 0, err
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/json-patch+json")
		} else if rawBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		return out, resp.StatusCode, err
	}

	tok := c.bearerToken(false)
	out, status, err := execute(tok)
	if err == nil && status == http.StatusUnauthorized && c.TokenPath != "" {
		if refreshed := c.bearerToken(true); refreshed != "" && refreshed != tok {
			return execute(refreshed)
		}
	}
	return out, status, err
}

func kagentCRDPath(namespace, collection, name string) string {
	p := fmt.Sprintf("/apis/api.kagent.dev/v1alpha3/namespaces/%s/%s", url.PathEscape(namespace), collection)
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

func (c *HTTPK8sClient) GetAgent(ctx context.Context, namespace, name string) (*K8sAgentCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "agents", name), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s get agent %s/%s", namespace, name), Body: string(raw)}
	}
	var out K8sAgentCRD
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPK8sClient) ListAgents(ctx context.Context, namespace string) ([]K8sAgentCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "agents", ""), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s list agents %s", namespace), Body: string(raw)}
	}
	var list struct {
		Items []K8sAgentCRD `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *HTTPK8sClient) CreateAgent(ctx context.Context, namespace string, agent *K8sAgentCRD) (*K8sAgentCRD, error) {
	raw, status, err := c.do(ctx, http.MethodPost, kagentCRDPath(namespace, "agents", ""), agent)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s create agent %s/%s", namespace, agent.Metadata.Name), Body: string(raw)}
	}
	var out K8sAgentCRD
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

func (c *HTTPK8sClient) PatchAgentJSON(ctx context.Context, namespace, name string, patch []map[string]any) (*K8sAgentCRD, error) {
	raw, status, err := c.do(ctx, http.MethodPatch, kagentCRDPath(namespace, "agents", name), patch)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s patch agent %s/%s", namespace, name), Body: string(raw)}
	}
	var out K8sAgentCRD
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

func (c *HTTPK8sClient) GetAgentTemplate(ctx context.Context, namespace, name string) (*K8sAgentTemplateCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "agenttemplates", name), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s get agenttemplate %s/%s", namespace, name), Body: string(raw)}
	}
	var out K8sAgentTemplateCRD
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPK8sClient) CreateAgentTemplate(ctx context.Context, namespace string, tmpl *K8sAgentTemplateCRD) (*K8sAgentTemplateCRD, error) {
	raw, status, err := c.do(ctx, http.MethodPost, kagentCRDPath(namespace, "agenttemplates", ""), tmpl)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s create agenttemplate %s/%s", namespace, tmpl.Metadata.Name), Body: string(raw)}
	}
	var out K8sAgentTemplateCRD
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

func (c *HTTPK8sClient) PatchAgentTemplateJSON(ctx context.Context, namespace, name string, patch []map[string]any) (*K8sAgentTemplateCRD, error) {
	raw, status, err := c.do(ctx, http.MethodPatch, kagentCRDPath(namespace, "agenttemplates", name), patch)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s patch agenttemplate %s/%s", namespace, name), Body: string(raw)}
	}
	var out K8sAgentTemplateCRD
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

func (c *HTTPK8sClient) GetHarness(ctx context.Context, namespace, name string) (*K8sHarnessCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "harnesses", name), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s get harness %s/%s", namespace, name), Body: string(raw)}
	}
	var out K8sHarnessCRD
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPK8sClient) ListHarnesses(ctx context.Context, namespace string) ([]K8sHarnessCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "harnesses", ""), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s list harnesses %s", namespace), Body: string(raw)}
	}
	var list struct {
		Items []K8sHarnessCRD `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *HTTPK8sClient) ListModelConfigs(ctx context.Context, namespace string) ([]K8sModelConfigCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "modelconfigs", ""), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s list modelconfigs %s", namespace), Body: string(raw)}
	}
	var list struct {
		Items []K8sModelConfigCRD `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *HTTPK8sClient) ListRemoteMCPServers(ctx context.Context, namespace string) ([]K8sRemoteMCPServerCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "remotemcpservers", ""), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &K8sStatusError{Status: status, Operation: fmt.Sprintf("k8s list remotemcpservers %s", namespace), Body: string(raw)}
	}
	var list struct {
		Items []K8sRemoteMCPServerCRD `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (c *HTTPK8sClient) PatchAgentHarness(ctx context.Context, namespace, name, resourceVersion, harnessName string) error {
	patch := []map[string]any{
		{"op": "test", "path": "/metadata/resourceVersion", "value": resourceVersion},
		{"op": "add", "path": "/spec/harnessRef", "value": map[string]string{"name": harnessName}},
	}
	_, err := c.PatchAgentJSON(ctx, namespace, name, patch)
	return err
}

func (c *HTTPK8sClient) PatchAgentTemplatePrompt(ctx context.Context, namespace, name, resourceVersion, systemPrompt string) error {
	patch := []map[string]any{
		{"op": "test", "path": "/metadata/resourceVersion", "value": resourceVersion},
		{"op": "add", "path": "/spec/systemPrompt", "value": systemPrompt},
	}
	_, err := c.PatchAgentTemplateJSON(ctx, namespace, name, patch)
	return err
}

// CompactionCommand resolves metadata.annotations["guild.dev/compaction-command"] on
// the Harness referenced by agentTarget ("namespace/name").
func (c *HTTPK8sClient) CompactionCommand(ctx context.Context, agentTarget string) (string, error) {
	ns, name := splitTarget(agentTarget)
	if ns == "" || name == "" {
		return "", nil
	}
	agent, err := c.GetAgent(ctx, ns, name)
	if err != nil {
		return "", err
	}
	if agent.Spec.HarnessRef == nil || strings.TrimSpace(agent.Spec.HarnessRef.Name) == "" {
		return "", nil
	}
	harness, err := c.GetHarness(ctx, ns, strings.TrimSpace(agent.Spec.HarnessRef.Name))
	if err != nil {
		return "", err
	}
	if harness.Metadata.Annotations == nil {
		return "", nil
	}
	return strings.TrimSpace(harness.Metadata.Annotations[AnnotationCompactionCommand]), nil
}

// ThinkingEnabled reports whether the Harness referenced by agentTarget declares
// guild.dev/thinking: "true" (as a label or annotation).
func (c *HTTPK8sClient) ThinkingEnabled(ctx context.Context, agentTarget string) (bool, error) {
	enabled, _, err := ResolveThinkingEnabled(ctx, c, agentTarget)
	return enabled, err
}

// ResolveThinkingEnabled inspects the Harness referenced by agentTarget for
// guild.dev/thinking: "true" on metadata.labels (or metadata.annotations).
// known is true when a Harness CRD was actually resolved from Kubernetes.
func ResolveThinkingEnabled(ctx context.Context, k8s K8sManager, agentTarget string) (enabled bool, known bool, err error) {
	if k8s == nil {
		return true, false, nil
	}
	ns, name := splitTarget(agentTarget)
	if ns == "" || name == "" {
		return false, false, nil
	}
	agent, err := k8s.GetAgent(ctx, ns, name)
	if err != nil {
		return false, false, err
	}
	if agent == nil || agent.Spec.HarnessRef == nil || strings.TrimSpace(agent.Spec.HarnessRef.Name) == "" {
		return false, false, nil
	}
	harness, err := k8s.GetHarness(ctx, ns, strings.TrimSpace(agent.Spec.HarnessRef.Name))
	if err != nil {
		return false, false, err
	}
	if harness == nil {
		return false, false, nil
	}
	if harness.Metadata.Labels != nil {
		if v, ok := harness.Metadata.Labels[LabelThinking]; ok {
			return strings.EqualFold(strings.TrimSpace(v), "true"), true, nil
		}
	}
	if harness.Metadata.Annotations != nil {
		if v, ok := harness.Metadata.Annotations[LabelThinking]; ok {
			return strings.EqualFold(strings.TrimSpace(v), "true"), true, nil
		}
	}
	return false, true, nil
}
