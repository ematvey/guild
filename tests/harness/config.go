package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/push"
	"guild.dev/server/pkg/testutil"
)

const TestMasterKeyHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// RepoRoot returns the absolute path to the Guild repository root.
func RepoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "../.."
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// NewTestConfig returns a fully populated test server configuration pointing at
// connStr, apiURL, and optional mock OIDC server, with ExecPolicyRulesPath resolved
// against the repository root.
func NewTestConfig(connStr, apiURL string, oidc *testutil.MockOIDCServer) *config.Config {
	cfg := &config.Config{
		BindAddr:            "127.0.0.1:0",
		BindHost:            "127.0.0.1",
		BindPort:            8080,
		LogLevel:            "error",
		DevMode:             true,
		DatabaseURL:         connStr,
		PoolMax:             5,
		MasterKeyHex:        TestMasterKeyHex,
		JWTSecret:           "integration-test-jwt-secret",
		APIURL:              apiURL,
		SelfBaseURL:         apiURL,
		OrgName:             "Guild Default",
		RemoteImages:        config.RemoteImagesAuto,
		IDPRecheckSeconds:   900,
		AgentMaxDepth:       3,
		AgentMaxChildren:    16,
		TracePayloads:       true,
		OTLPTraceUserEmail:  true,
		ExecPolicyRulesPath: filepath.Join(RepoRoot(), "server", "assets", "exec_policy_base.rules"),
		OIDCRolesClaim:      config.DefaultOIDCRolesClaim,
		OIDCAdminRole:       config.DefaultOIDCAdminRole,
		OIDCGroupsClaim:     config.DefaultOIDCGroupsClaim,
		SandboxImage:        "registry.example.test/guild/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Substrate: config.SubstrateConfig{
			Atespace:            "guild",
			WorkerPoolName:      "guild-default",
			WorkerPoolNamespace: "guild",
			ActorJWTAudience:    "guild-control",
			DefaultModelRoute:   "claude-sonnet-4",
			GuildInternalHost:   "guild.guild.svc.cluster.local",
			GuildInternalPort:   8080,
			GuildGatewayHost:    "guild-gateway.guild.svc.cluster.local",
			GuildGatewayPort:    8081,
		},
	}
	if oidc != nil {
		cfg.OIDC = &config.OIDCConfig{
			Issuer:       oidc.Issuer(),
			ClientID:     oidc.ClientID,
			ClientSecret: oidc.ClientSecret,
			RolesClaim:   config.DefaultOIDCRolesClaim,
			AdminRole:    config.DefaultOIDCAdminRole,
			GroupsClaim:  config.DefaultOIDCGroupsClaim,
		}
	}
	return cfg
}

// PerformOIDCLogin drives GET /api/v1/auth/oidc/login -> /api/v1/auth/oidc/callback
// against srvURL and returns the issued bearer token and callback HTTP response.
func PerformOIDCLogin(t *testing.T, srvURL string, orgID string) (string, *http.Response, string) {
	t.Helper()
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	nonce, err := crypto.RandomHex(32)
	if err != nil {
		t.Fatal(err)
	}
	loginURL := srvURL + "/api/v1/auth/oidc/login?nonce=" + nonce
	if orgID != "" {
		loginURL += "&org_id=" + orgID
	}
	resp, err := client.Get(loginURL)
	if err != nil {
		t.Fatalf("GET oidc/login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 302 from oidc/login, got %d: %s", resp.StatusCode, string(body))
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse login redirect: %v", err)
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatal("missing state in authorize redirect")
	}

	cbReq, err := http.NewRequest(http.MethodGet, srvURL+"/api/v1/auth/oidc/callback?code=mock-code&state="+url.QueryEscape(state), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Cookies() {
		cbReq.AddCookie(c)
	}
	cbResp, err := client.Do(cbReq)
	if err != nil {
		t.Fatalf("GET oidc/callback: %v", err)
	}
	bodyBytes, _ := io.ReadAll(cbResp.Body)
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		return "", cbResp, string(bodyBytes)
	}
	finalLoc, err := url.Parse(cbResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback redirect: %v", err)
	}
	frag, err := url.ParseQuery(finalLoc.Fragment)
	if err != nil {
		t.Fatalf("parse callback fragment: %v", err)
	}
	return frag.Get("oidc_token"), cbResp, string(bodyBytes)
}

// DoJSON sends an HTTP JSON request and decodes the JSON object response body.
func DoJSON(t *testing.T, method, targetURL, token string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, targetURL, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, targetURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

// NoopPushSender records push payloads in memory without sending network requests.
type NoopPushSender struct {
	Mu   sync.Mutex
	Sent []push.Payload
}

func (s *NoopPushSender) Send(_ context.Context, _ push.SubscriptionRow, payload push.Payload, _ string) push.SendResult {
	s.Mu.Lock()
	s.Sent = append(s.Sent, payload)
	s.Mu.Unlock()
	return push.SendResult{Outcome: push.OutcomeOK}
}
