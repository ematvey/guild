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
		{http.MethodGet, "/connections", false},
	}
	for _, tc := range controlCases {
		if got := allowControlRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("allowControlRoute(%s, %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
