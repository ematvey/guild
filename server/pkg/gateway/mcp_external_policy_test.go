package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/mcp"
)

// The Guild tool catalog filters by the caller's tool policy under the
// canonical guild-tools namespace. tools/list, tools/call and the generated
// skill all read this catalog.
func TestGuildToolCatalogFiltersByCallerToolPolicy(t *testing.T) {
	var calls int
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/internal/mcp/guild-tools" || r.Header.Get("X-Guild-Internal-Key") != "key" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"tools": []map[string]any{
					{"name": "thread_search", "description": "Search"},
					{"name": "recent_threads", "description": "Recent"},
					{"name": "spaces_list", "description": "Spaces"},
				},
			},
		})
	}))
	defer stub.Close()

	router := &MCPRouter{
		policy:           mcp.URLPolicy{},
		guildServerURL:   stub.URL,
		guildInternalKey: "key",
	}
	caller := &CallerIdentity{OrgID: "org", UserID: "user"}

	names := func(allow, deny []string) []string {
		c := *caller
		c.ToolAllowlist = allow
		c.ToolDenylist = deny
		entries, err := router.guildToolCatalogForCaller(context.Background(), &c, nil)
		if err != nil {
			t.Fatalf("catalog: %v", err)
		}
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			out = append(out, e.advertisedName)
		}
		return out
	}

	if got := names([]string{"guild-tools:thread_search", "guild-tools_spaces_list"}, nil); len(got) != 2 || got[0] != "guild_spaces_list" || got[1] != "guild_thread_search" {
		t.Fatalf("allowlist filter = %v, want guild_spaces_list and guild_thread_search", got)
	}
	if got := names(nil, []string{"guild-tools:recent_threads"}); len(got) != 2 {
		t.Fatalf("denylist filter = %v, want two tools", got)
	}
	if got := names([]string{DenyAllToolAllowlistSentinel}, nil); len(got) != 0 {
		t.Fatalf("deny-all sentinel must hide all Guild tools, got %v", got)
	}
	if got := names([]string{"guild-tools:thread_search"}, []string{"guild-tools:thread_search"}); len(got) != 0 {
		t.Fatalf("denylist must win over allowlist, got %v", got)
	}
	if calls == 0 {
		t.Fatal("expected the catalog to query the Guild server")
	}
}
