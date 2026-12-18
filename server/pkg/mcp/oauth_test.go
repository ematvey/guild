package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDiscoverOAuthFallbackRFC8414(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer realm="OAuth", error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           srv.URL,
				"authorization_endpoint":           srv.URL + "/v1/authorize",
				"token_endpoint":                   srv.URL + "/v1/token",
				"registration_endpoint":            srv.URL + "/v1/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	policy := URLPolicy{AllowPrivate: true}
	client := NewClient(policy)
	meta, err := DiscoverOAuth(context.Background(), srv.URL+"/v1/mcp", client, policy)
	if err != nil {
		t.Fatalf("DiscoverOAuth RFC 8414 fallback failed: %v", err)
	}
	if meta == nil {
		t.Fatal("expected OAuthMetadata, got nil")
	}
	if meta.AuthorizationEndpoint != srv.URL+"/v1/authorize" {
		t.Fatalf("unexpected authorization_endpoint: %q", meta.AuthorizationEndpoint)
	}
	if meta.TokenEndpoint != srv.URL+"/v1/token" {
		t.Fatalf("unexpected token_endpoint: %q", meta.TokenEndpoint)
	}
	if meta.RegistrationEndpoint != srv.URL+"/v1/register" {
		t.Fatalf("unexpected registration_endpoint: %q", meta.RegistrationEndpoint)
	}
	if meta.Resource != "" {
		t.Fatalf("expected empty Resource on RFC 8414-only fallback, got %q", meta.Resource)
	}
}

func TestDiscoverOAuthAcceptsOriginProtectedResource(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp/":
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL,
				"authorization_servers": []string{srv.URL},
			})
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           srv.URL,
				"authorization_endpoint":           srv.URL + "/oauth/authorize/",
				"token_endpoint":                   srv.URL + "/oauth/token/",
				"registration_endpoint":            srv.URL + "/oauth/register/mcp/",
				"code_challenge_methods_supported": []string{"S256"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	policy := URLPolicy{AllowPrivate: true}
	client := NewClient(policy)
	meta, err := DiscoverOAuth(context.Background(), srv.URL+"/mcp/", client, policy)
	if err != nil {
		t.Fatalf("DiscoverOAuth origin resource failed: %v", err)
	}
	if meta == nil {
		t.Fatal("expected OAuthMetadata, got nil")
	}
	if meta.Resource != srv.URL {
		t.Fatalf("unexpected resource: %q", meta.Resource)
	}
	if meta.RegistrationEndpoint != srv.URL+"/oauth/register/mcp/" {
		t.Fatalf("unexpected registration_endpoint: %q", meta.RegistrationEndpoint)
	}
}

func TestDiscoverOAuthRejectsUnrelatedProtectedResource(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp/":
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-protected-resource/mcp/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL + "/other",
				"authorization_servers": []string{srv.URL},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	policy := URLPolicy{AllowPrivate: true}
	client := NewClient(policy)
	_, err := DiscoverOAuth(context.Background(), srv.URL+"/mcp/", client, policy)
	if err == nil || !strings.Contains(err.Error(), "did not publish matching protected resource metadata") {
		t.Fatalf("expected protected resource mismatch error, got %v", err)
	}
}

func TestCleanValidatedURL(t *testing.T) {
	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "https://mcp.example.com/v1/rpc?mode=stream", want: "https://mcp.example.com/v1/rpc?mode=stream"},
		{raw: "http://198.51.100.10:8080/mcp", want: "http://198.51.100.10:8080/mcp"},
		{raw: "https://[2001:db8::1]:8443/v1/mcp?x=1", want: "https://[2001:db8::1]:8443/v1/mcp?x=1"},
		{raw: "https://[2001:db8::1]/v1/mcp", want: "https://[2001:db8::1]/v1/mcp"},
		// Fragment and userinfo are stripped by normalization.
		{raw: "https://user:pass@mcp.example.com/v1/mcp#frag", want: "https://mcp.example.com/v1/mcp"},
	}
	for _, tc := range validCases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		got, err := cleanValidatedURL(u)
		if err != nil {
			t.Fatalf("cleanValidatedURL(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("cleanValidatedURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Verify safeHTTPURLPattern rejects userinfo (@), whitespace, control chars, fragments, and non-http schemes.
	rejectedPatterns := []string{
		"https://user@mcp.example.com/v1/mcp",
		"https://mcp.example.com/v1/mcp#fragment",
		"https://mcp.example.com/v1/mcp with space",
		"https://mcp.example.com/v1/mcp\r\nX-Injected: 1",
		"file:///etc/passwd",
		"ftp://mcp.example.com/v1",
	}
	for _, raw := range rejectedPatterns {
		if safeHTTPURLPattern.MatchString(raw) {
			t.Fatalf("safeHTTPURLPattern unexpectedly accepted %q", raw)
		}
	}

	// cleanValidatedURL also rejects non-http(s) schemes and empty hosts.
	for _, bad := range []*url.URL{
		nil,
		{Scheme: "ftp", Host: "mcp.example.com", Path: "/rpc"},
		{Scheme: "https", Host: "", Path: "/rpc"},
		{Scheme: "https", Host: "mcp.example.com", Path: "/rpc", RawQuery: "a=1 b=2"},
		{Scheme: "https", Host: "mcp.example.com", Path: "/rpc", RawQuery: "a=1\x7f"},
	} {
		if got, err := cleanValidatedURL(bad); err == nil {
			t.Fatalf("cleanValidatedURL(%+v) unexpectedly succeeded with %q", bad, got)
		}
	}
}

func TestSafeHTTPClientSetsUserAgent(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := SafeHTTPClient(URLPolicy{AllowPrivate: true}, 5*time.Second)
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	resp.Body.Close()
	if got != mcpUserAgent {
		t.Fatalf("default User-Agent = %q, want %q", got, mcpUserAgent)
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("User-Agent", "custom-agent")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET with custom Agent failed: %v", err)
	}
	resp.Body.Close()
	if got != "custom-agent" {
		t.Fatalf("custom User-Agent = %q, want custom-agent", got)
	}
}

func TestOAuthDiscoveryReason(t *testing.T) {
	secretURL := "https://secret.example.com/path?token=abc"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"mismatch", errors.New("MCP server did not publish matching protected resource metadata"), "protected_resource_mismatch"},
		{"wrapped mismatch", fmt.Errorf("discover OAuth metadata: %w", errors.New("MCP server did not publish matching protected resource metadata")), "protected_resource_mismatch"},
		{"missing authorization servers", errors.New("MCP server did not publish authorization servers"), "missing_authorization_servers"},
		{"missing metadata", errors.New("MCP server did not publish OAuth protected resource or authorization server metadata"), "missing_oauth_metadata"},
		{"issuer mismatch", errors.New("OAuth metadata issuer does not match"), "issuer_mismatch"},
		{"missing endpoints", errors.New("OAuth metadata is missing authorization or token endpoint"), "missing_authorization_endpoints"},
		{"missing pkce", errors.New("authorization server does not advertise S256 PKCE"), "missing_pkce_s256"},
		{"initialize status", errors.New("MCP initialization returned HTTP 500"), "initialize_http_status"},
		{"invalid url", errors.New("url must use https"), "invalid_url"},
		{"canceled", context.Canceled, "canceled"},
		{"timeout", context.DeadlineExceeded, "timeout"},
		{"wrapped timeout", fmt.Errorf("probe: %w", context.DeadlineExceeded), "timeout"},
		{"request failed", &url.Error{Op: "Get", URL: secretURL, Err: errors.New("boom")}, "request_failed"},
		{"wrapped request failed", fmt.Errorf("probe: %w", &url.Error{Op: "Get", URL: secretURL, Err: errors.New("boom")}), "request_failed"},
		{"other", errors.New("dial " + secretURL + " failed"), "other"},
		{"wrapped other", fmt.Errorf("probe %s: %w", secretURL, errors.New("boom")), "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := OAuthDiscoveryReason(tc.err)
			if got != tc.want {
				t.Fatalf("OAuthDiscoveryReason() = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "secret") || strings.Contains(got, "token") {
				t.Fatalf("reason leaked error data: %q", got)
			}
		})
	}
}
