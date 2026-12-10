package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
