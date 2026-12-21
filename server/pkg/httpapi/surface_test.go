package httpapi

import (
	"net/http"
	"testing"
)

func TestSurfaceAllowlistsIncludeConnectionsAndGateway(t *testing.T) {
	workCases := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/connections", true},
		{http.MethodPost, "/connections/github/oauth/start", true},
		{http.MethodPost, "/connections/github/token", true},
		{http.MethodDelete, "/connections/github", true},
		{http.MethodGet, "/models", true},
		{http.MethodGet, "/api-keys", true},
		{http.MethodPost, "/api-keys", true},
		{http.MethodDelete, "/api-keys/123", true},
		{http.MethodGet, "/me/usage", true},
		{http.MethodGet, "/profiles", true},
		{http.MethodPost, "/threads/123/steer", true},
		{http.MethodGet, "/threads/123/subagents", true},
		{http.MethodPost, "/subagents/456/steer", true},
		{http.MethodPost, "/subagents/456/cancel", true},
		{http.MethodPost, "/runs", true},
		{http.MethodGet, "/runs/789", true},
		{http.MethodGet, "/runs/789/events", true},
		{http.MethodPost, "/runs/789/steer", true},
		{http.MethodPost, "/runs/789/cancel", true},
		{http.MethodGet, "/auth/providers", true},
		{http.MethodGet, "/auth/saml/metadata", true},
		{http.MethodGet, "/auth/saml/login", true},
		{http.MethodPost, "/auth/saml/acs", true},
		{http.MethodGet, "/admin/auth/providers", false},
		{http.MethodPost, "/admin/auth/providers", false},
		{http.MethodGet, "/admin/scim/tokens", false},
		{http.MethodPost, "/admin/scim/tokens", false},
		{http.MethodGet, "/org/harnesses", false},
		{http.MethodGet, "/org/profiles", false},
		{http.MethodGet, "/gateway/catalog", false},
	}
	for _, tc := range workCases {
		if got := allowWorkRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("allowWorkRoute(%s, %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}

	controlCases := []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodGet, "/gateway/catalog", true},
		{http.MethodGet, "/gateway/integrations", true},
		{http.MethodPut, "/gateway/integrations/grafana", true},
		{http.MethodPost, "/gateway/integrations/grafana/probe", true},
		{http.MethodGet, "/gateway/access-matrix", true},
		{http.MethodGet, "/gateway/llm/providers", true},
		{http.MethodGet, "/org/harnesses", true},
		{http.MethodPost, "/org/harnesses", true},
		{http.MethodPut, "/org/harnesses/123", true},
		{http.MethodDelete, "/org/harnesses/123", true},
		{http.MethodGet, "/org/profiles", true},
		{http.MethodPost, "/org/profiles", true},
		{http.MethodPut, "/org/profiles/456", true},
		{http.MethodDelete, "/org/profiles/456", true},
		{http.MethodGet, "/admin/teams", true},
		{http.MethodGet, "/auth/providers", true},
		{http.MethodGet, "/auth/saml/metadata", true},
		{http.MethodGet, "/auth/saml/login", true},
		{http.MethodPost, "/auth/saml/acs", true},
		{http.MethodGet, "/admin/auth/providers", true},
		{http.MethodPost, "/admin/auth/providers", true},
		{http.MethodPut, "/admin/auth/providers/123", true},
		{http.MethodDelete, "/admin/auth/providers/123", true},
		{http.MethodPost, "/admin/auth/providers/123/test", true},
		{http.MethodGet, "/admin/scim/tokens", true},
		{http.MethodPost, "/admin/scim/tokens", true},
		{http.MethodDelete, "/admin/scim/tokens/123", true},
		{http.MethodGet, "/connections", false},
	}
	for _, tc := range controlCases {
		if got := allowControlRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("allowControlRoute(%s, %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}

	bypassCases := []struct {
		suffix string
		want   bool
	}{
		{"/auth/providers", true},
		{"/auth/saml/metadata", true},
		{"/auth/saml/login", true},
		{"/auth/saml/acs", true},
		{"/admin/auth/providers", false},
		{"/admin/scim/tokens", false},
	}
	for _, tc := range bypassCases {
		if got := reControlAdminBypass.MatchString(tc.suffix); got != tc.want {
			t.Errorf("reControlAdminBypass(%s) = %v, want %v", tc.suffix, got, tc.want)
		}
	}
}

func TestPublicGatewayPathIncludesOAuthBrowserStart(t *testing.T) {
	for _, path := range []string{"/oauth/mcp/start", "/oauth/mcp/callback"} {
		if !isPublicGatewayPath(path) {
			t.Errorf("isPublicGatewayPath(%q) = false, want true", path)
		}
	}
}

func TestSurfaceAllowlistsAndBodyLimitsForLibraries(t *testing.T) {
	for _, path := range []string{
		"/libraries",
		"/libraries/search",
		"/libraries/123/documents",
		"/library_documents/456/original",
		"/preview_link",
	} {
		if !allowWorkRoute(http.MethodGet, path) {
			t.Errorf("allowWorkRoute(GET, %q) = false, want true", path)
		}
		if !allowControlRoute(http.MethodGet, path) {
			t.Errorf("allowControlRoute(GET, %q) = false, want true", path)
		}
	}
	if !allowControlRoute(http.MethodGet, "/org/libraries/settings") {
		t.Errorf("allowControlRoute(GET, /org/libraries/settings) = false, want true")
	}
	if allowWorkRoute(http.MethodGet, "/org/libraries/settings") {
		t.Errorf("allowWorkRoute(GET, /org/libraries/settings) = true, want false")
	}
	for _, p := range []string{
		"/api/v1/libraries/123/documents",
		"/api/v1/work/libraries/123/documents",
		"/api/v1/control/libraries/123/documents",
		"/api/v1/libraries/123/documents/456/replace",
		"/api/v1/work/libraries/123/documents/456/replace",
		"/api/v1/libraries/123/assets",
		"/api/v1/work/libraries/123/assets",
		"/api/v1/control/libraries/123/assets",
	} {
		if !isLibraryUploadPath(p) {
			t.Errorf("isLibraryUploadPath(%q) = false, want true", p)
		}
	}
	if isLibraryUploadPath("/api/v1/libraries") {
		t.Errorf("isLibraryUploadPath(/api/v1/libraries) = true, want false")
	}
}
