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
	"strings"
	"time"
)

const (
	// GuildAgentOwnerAnnotation identifies kagent CRDs managed by Guild.
	GuildAgentOwnerAnnotation = "guild.dev/managed-by"
	// DefaultK8sServiceAccountDir is the standard in-cluster ServiceAccount mount path.
	DefaultK8sServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	// DefaultK8sAPIBase is the in-cluster Kubernetes API base URL.
	DefaultK8sAPIBase = "https://kubernetes.default.svc"
)

// K8sObjectMeta holds Kubernetes metadata fields read by Guild.
type K8sObjectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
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
		} `json:"template,omitempty"`
	} `json:"spec"`
}

// K8sAgentTemplateCRD represents a kagent AgentTemplate custom resource.
type K8sAgentTemplateCRD struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   K8sObjectMeta `json:"metadata"`
	Spec       struct {
		SystemPrompt string `json:"systemPrompt,omitempty"`
	} `json:"spec"`
}

// K8sHarnessCRD represents a kagent Harness custom resource.
type K8sHarnessCRD struct {
	APIVersion string        `json:"apiVersion,omitempty"`
	Kind       string        `json:"kind,omitempty"`
	Metadata   K8sObjectMeta `json:"metadata"`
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

// HTTPK8sClient talks to the Kubernetes API for api.kagent.dev/v1alpha3 CRDs.
type HTTPK8sClient struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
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
	var token string
	if saDir != "" {
		rawTok, err := os.ReadFile(saDir + "/token")
		if err != nil {
			return nil, fmt.Errorf("read k8s serviceaccount token: %w", err)
		}
		token = strings.TrimSpace(string(rawTok))
		caBytes, err := os.ReadFile(saDir + "/ca.crt")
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
		BaseURL:    strings.TrimRight(baseURL, "/"),
		Token:      token,
		HTTPClient: client,
	}, nil
}

func (c *HTTPK8sClient) do(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return nil, 0, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/json-patch+json")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	return out, resp.StatusCode, err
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
		return nil, fmt.Errorf("k8s get agent %s/%s: HTTP %d", namespace, name, status)
	}
	var out K8sAgentCRD
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPK8sClient) GetAgentTemplate(ctx context.Context, namespace, name string) (*K8sAgentTemplateCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "agenttemplates", name), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("k8s get agenttemplate %s/%s: HTTP %d", namespace, name, status)
	}
	var out K8sAgentTemplateCRD
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *HTTPK8sClient) GetHarness(ctx context.Context, namespace, name string) (*K8sHarnessCRD, error) {
	raw, status, err := c.do(ctx, http.MethodGet, kagentCRDPath(namespace, "harnesses", name), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("k8s get harness %s/%s: HTTP %d", namespace, name, status)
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
		return nil, fmt.Errorf("k8s list harnesses %s: HTTP %d", namespace, status)
	}
	var list struct {
		Items []K8sHarnessCRD `json:"items"`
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
	_, status, err := c.do(ctx, http.MethodPatch, kagentCRDPath(namespace, "agents", name), patch)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("k8s patch agent %s/%s: HTTP %d", namespace, name, status)
	}
	return nil
}

func (c *HTTPK8sClient) PatchAgentTemplatePrompt(ctx context.Context, namespace, name, resourceVersion, systemPrompt string) error {
	patch := []map[string]any{
		{"op": "test", "path": "/metadata/resourceVersion", "value": resourceVersion},
		{"op": "add", "path": "/spec/systemPrompt", "value": systemPrompt},
	}
	_, status, err := c.do(ctx, http.MethodPatch, kagentCRDPath(namespace, "agenttemplates", name), patch)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("k8s patch agenttemplate %s/%s: HTTP %d", namespace, name, status)
	}
	return nil
}

// CompactionCommand resolves metadata.annotations["guild.dev/compaction-command"] on
// the Harness referenced by agentTarget ("namespace/name") (G11).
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
