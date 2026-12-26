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
	"guild.dev/server/pkg/projects"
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

	projStore := projects.NewStore(pool)
	proj, err := projStore.Create(ctx, orgID, userID, "Field Notes")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	rootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ('mach-1', $1, $2, 'WORKSTATION-A')`,
		orgID, userID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, 'mach-1', 'Alice Repo', '/home/alice/repo')`,
		rootID, orgID, userID,
	); err != nil {
		t.Fatalf("insert root: %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{Apps: appsSvc, Projects: projStore})
	actor := &mcptools.ActorIdentity{OrgID: orgID, UserID: userID, ChatID: chatID, Role: "member", ProjectID: proj.ID}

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

	// space_create, project_link_space, and project_link_local_folder are always-ask human approval gates.
	for _, spaceTool := range []struct {
		name     string
		args     string
		contains string
	}{
		{"space_create", `{"name":"Patent Filings"}`, "Patent Filings"},
		{"project_link_space", `{"space_id":"018f2c4e-0000-7000-8000-000000000001"}`, "Field Notes"},
		{"project_link_local_folder", `{"root_id":"` + rootID + `"}`, `Alice Repo`},
	} {
		required, alwaysAsk, err := h.RestateToolRequiresApproval(ctx, actor, agentloop.ToolCall{
			Name:      spaceTool.name,
			Arguments: spaceTool.args,
		})
		if err != nil || !required || !alwaysAsk {
			t.Fatalf("RestateToolRequiresApproval(%s) = (req=%v, alwaysAsk=%v, err=%v), want (true, true, nil)",
				spaceTool.name, required, alwaysAsk, err)
		}
		summary := h.RestateToolApprovalSummary(ctx, actor, agentloop.ToolCall{
			Name:      spaceTool.name,
			Arguments: spaceTool.args,
		})
		if summary == "" || !strings.Contains(summary, spaceTool.contains) {
			t.Fatalf("approval summary for %s = %q, want substring %q", spaceTool.name, summary, spaceTool.contains)
		}
	}

	// When Projects is configured without Spaces, only project_link_local_folder is exposed (not space_* tools).
	defs := h.RestateToolDefinitions(actor)
	var sawLocalFolder, sawSpaceList bool
	for _, d := range defs {
		if d.Name == "project_link_local_folder" {
			sawLocalFolder = true
		}
		if d.Name == "spaces_list" {
			sawSpaceList = true
		}
	}
	if !sawLocalFolder || sawSpaceList {
		t.Fatalf("RestateToolDefinitions with Projects-only: sawLocalFolder=%v sawSpaceList=%v, want true/false", sawLocalFolder, sawSpaceList)
	}
}
