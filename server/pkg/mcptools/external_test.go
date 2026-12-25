package mcptools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/spaces"
)

type fakeHistoryForExternal struct{}

func (fakeHistoryForExternal) ReadHistory(context.Context, string, string, string, HistoryReadOptions) (*HistoryPage, error) {
	return &HistoryPage{}, nil
}

func (fakeHistoryForExternal) SearchHistory(context.Context, string, string, string, string, HistorySearchOptions) ([]HistoryEvent, error) {
	return []HistoryEvent{}, nil
}

func (fakeHistoryForExternal) ListRecentThreads(context.Context, string, string, RecentThreadsOptions) (*RecentThreadsPage, error) {
	return &RecentThreadsPage{Threads: []RecentThreadSummary{}}, nil
}

type fakeRoutinesForExternal struct{}

func (fakeRoutinesForExternal) List(context.Context, string, string) ([]routines.Routine, error) {
	return []routines.Routine{}, nil
}

func (fakeRoutinesForExternal) Create(context.Context, string, string, routines.CreateInput) (*routines.Routine, error) {
	return &routines.Routine{}, nil
}

func (fakeRoutinesForExternal) Update(context.Context, string, string, string, routines.UpdateInput) (*routines.Routine, error) {
	return &routines.Routine{}, nil
}

func (fakeRoutinesForExternal) Delete(context.Context, string, string, string) error {
	return nil
}

func externalTestHandler() *Handler {
	return NewHandler(Deps{
		History:  fakeHistoryForExternal{},
		Routines: fakeRoutinesForExternal{},
		Spaces:   &spaces.Service{},
	})
}

func TestExternalActorToolRestriction(t *testing.T) {
	h := externalTestHandler()
	actor := &ActorIdentity{
		OrgID:    "11111111-1111-7111-8111-111111111111",
		UserID:   "22222222-2222-7222-8222-222222222222",
		Email:    "alice@example.com",
		Role:     "member",
		Label:    "Alice Example",
		External: true,
		ChatID:   "33333333-3333-7333-8333-333333333333",
	}

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "list",
			body: map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/list",
			},
		},
		{
			name: "excluded_call",
			body: map[string]any{
				"jsonrpc": "2.0",
				"id":      2,
				"method":  "tools/call",
				"params":  map[string]any{"name": "app_publish", "arguments": map[string]any{}},
			},
		},
		{
			name: "allowed_call",
			body: map[string]any{
				"jsonrpc": "2.0",
				"id":      3,
				"method":  "tools/call",
				"params":  map[string]any{"name": "thread_search", "arguments": map[string]any{"query": "deploy"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.body)
			req := httptest.NewRequest(http.MethodPost, "/internal/mcp/guild-tools", bytes.NewReader(raw))
			rec := httptest.NewRecorder()
			h.ServeExternal(rec, req, actor)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Result struct {
					Tools []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"result"`
				Error *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			switch tc.name {
			case "list":
				if resp.Error != nil {
					t.Fatalf("unexpected error: %+v", resp.Error)
				}
				got := map[string]bool{}
				for _, tool := range resp.Result.Tools {
					got[tool.Name] = true
				}
				for _, want := range []string{
					"thread_history", "thread_search", "recent_threads",
					"spaces_list", "spaces_search", "space_list_documents", "space_read_document",
					"app_list", "app_get", "app_call_function",
					"skill_search", "skill_read", "list_routines",
				} {
					if !got[want] {
						t.Errorf("external tools/list missing %s", want)
					}
				}
				for _, forbidden := range []string{
					"app_publish", "app_update", "app_share",
					"skill_publish", "create_routine", "update_routine", "delete_routine",
					"space_create_document", "space_update_document",
				} {
					if got[forbidden] {
						t.Errorf("external tools/list must not include %s", forbidden)
					}
				}
				if len(got) != 13 {
					t.Errorf("external tools/list count = %d, want 13", len(got))
				}
			case "excluded_call":
				if resp.Error == nil || resp.Error.Code != -32602 {
					t.Fatalf("expected -32602 refusal, got %+v", resp.Error)
				}
			case "allowed_call":
				if resp.Error != nil {
					t.Fatalf("unexpected error for allowed tool: %+v", resp.Error)
				}
			}
		})
	}
}

func TestExternalRestrictionDoesNotAffectInternalActor(t *testing.T) {
	actor := &ActorIdentity{
		OrgID:  "11111111-1111-7111-8111-111111111111",
		UserID: "22222222-2222-7222-8222-222222222222",
	}
	h := NewHandler(Deps{
		Resolver: ActorResolverFunc(func(*http.Request) (*ActorIdentity, error) { return actor, nil }),
		History:  fakeHistoryForExternal{},
		Routines: fakeRoutinesForExternal{},
		Spaces:   &spaces.Service{},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	found := map[string]bool{}
	for _, tool := range resp.Result.Tools {
		found[tool.Name] = true
	}
	for _, want := range []string{"app_publish", "skill_publish", "create_routine"} {
		if !found[want] {
			t.Errorf("internal tools/list missing %s", want)
		}
	}
}
