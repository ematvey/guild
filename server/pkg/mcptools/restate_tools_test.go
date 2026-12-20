package mcptools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/testutil"
)

type alwaysAskAppInvoker struct{}

func (alwaysAskAppInvoker) CheckReach(_ context.Context, _ apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	cls := apps.ClassRead
	if strings.Contains(tool, "write") || strings.Contains(tool, "update") {
		cls = apps.ClassWrite
	}
	return &apps.ToolMetadata{
		Integration: integration,
		Tool:        tool,
		RawName:     tool,
		Class:       cls,
		AlwaysAsk:   strings.Contains(tool, "confirm"),
		Available:   true,
	}, nil
}

func (alwaysAskAppInvoker) Invoke(_ context.Context, _ apps.Viewer, _, _ string, _ map[string]any) (*apps.ToolCallResult, error) {
	return &apps.ToolCallResult{OK: true, Content: `{}`}, nil
}

func TestRestateToolRequiresApprovalPreservesAlwaysAsk(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	appsStore := apps.NewStore(pool)
	appsSvc := apps.NewService(appsStore, access.NewStore(pool), alwaysAskAppInvoker{}, "restate-approval-test-secret")

	created, err := appsStore.Publish(ctx, apps.PublishInput{
		OrgID:       orgID,
		OwnerUserID: userID,
		Role:        "member",
		Name:        "CRM Board",
		Description: "App approval test",
		HTML:        "<!doctype html><html><body>CRM</body></html>",
		Functions: []apps.AppFunction{
			{Name: "read_deals", Integration: "crm", Tool: "list_deals"},
			{Name: "read_sensitive", Integration: "crm", Tool: "list_confirm_deals"},
			{Name: "update_deal", Integration: "crm", Tool: "update_deal"},
			{Name: "update_deal_confirm", Integration: "crm", Tool: "update_confirm_deal"},
		},
	})
	if err != nil {
		t.Fatalf("publish app: %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{Apps: appsSvc})
	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: userID, ChatID: chatID, Role: "member"}

	cases := []struct {
		fn            string
		wantRequired  bool
		wantAlwaysAsk bool
	}{
		{"read_deals", false, false},
		{"read_sensitive", true, true},
		{"update_deal", true, false},
		{"update_deal_confirm", true, true},
	}
	for _, tc := range cases {
		rawArgs, _ := json.Marshal(map[string]any{"app_id": created.ID, "function": tc.fn})
		required, alwaysAsk, err := h.RestateToolRequiresApproval(ctx, actor, agentloop.ToolCall{
			Name:      "app_call_function",
			Arguments: string(rawArgs),
		})
		if err != nil {
			t.Fatalf("RestateToolRequiresApproval(%s): unexpected err=%v", tc.fn, err)
		}
		if required != tc.wantRequired || alwaysAsk != tc.wantAlwaysAsk {
			t.Fatalf("RestateToolRequiresApproval(%s) = (required=%v, alwaysAsk=%v), want (%v, %v)",
				tc.fn, required, alwaysAsk, tc.wantRequired, tc.wantAlwaysAsk)
		}
	}
}

type fixtureToolOutputs struct{}

func (fixtureToolOutputs) ReadToolOutput(_ context.Context, _, _, id string) (string, error) {
	if id != "artifact-1" {
		return "", context.Canceled
	}
	return strings.Repeat("line\n", 3), nil
}

func TestReadToolOutputPaginatesAndFormatsErrors(t *testing.T) {
	h := mcptools.NewHandler(mcptools.Deps{ToolOutputs: fixtureToolOutputs{}})
	actor := &mcptools.ActorIdentity{OrgID: "org", UserID: "user", ChatID: "chat"}
	ok := h.ExecuteRestateTool(context.Background(), actor, agentloop.ToolCall{Name: "read_tool_output", Arguments: `{"artifact_id":"artifact-1","offset":2,"limit":1}`})
	if ok.IsError || !strings.Contains(ok.Content, "2: line") || !strings.Contains(ok.Content, "Showing lines 2-2 of 3") {
		t.Fatalf("read_tool_output result: %+v", ok)
	}
	missing := h.ExecuteRestateTool(context.Background(), actor, agentloop.ToolCall{Name: "read_tool_output", Arguments: `{"artifact_id":"missing"}`})
	if !missing.IsError || !strings.HasPrefix(missing.Content, "Error:") {
		t.Fatalf("missing artifact error: %+v", missing)
	}
}
