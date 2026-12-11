package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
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
