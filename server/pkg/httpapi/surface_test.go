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
		{http.MethodGet, "/admin/teams", true},
		{http.MethodGet, "/connections", false},
	}
	for _, tc := range controlCases {
		if got := allowControlRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("allowControlRoute(%s, %s) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}
