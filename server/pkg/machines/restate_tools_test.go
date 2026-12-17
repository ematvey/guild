package machines_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/testutil"
)

func TestExecuteRestateToolReadDoesNotRequireReceipt(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	turnID := crypto.UUIDv7()
	projectID := crypto.UUIDv7()
	machineID := "mach-restate-read"

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'Workstation')`,
		machineID, orgID, userID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'Repo', '/workspace', $4)`,
		projectID, orgID, userID, machineID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, project_id) VALUES ($1, $2, $3, 'Read Test', $4)`,
		chatID, orgID, userID, projectID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb,
		   jsonb_build_object('machine_binding', jsonb_build_object('project_id', $5::text, 'machine_id', $6::text, 'folder_path', '/workspace')),
		   'running', 'inv_read', $7)`,
		turnID, orgID, userID, chatID, projectID, machineID, turnID,
	); err != nil {
		t.Fatalf("insert turn_command: %v", err)
	}

	transport := &fakeMachineTransport{
		online: map[string]bool{machineID: true},
		files:  map[string][]byte{"README.md": []byte("hello restate")},
	}
	disp := machines.NewDispatcher(transport, 5*time.Second)
	transport.disp = disp
	mcpHandler := machines.NewMCPHandler(machines.MCPConfig{
		Pool:       pool,
		Dispatcher: disp,
		Approvals:  machines.NewApprovalStore(pool),
	})

	binding := &machines.ActiveProjectBinding{
		OrgID:      orgID,
		UserID:     userID,
		ChatID:     chatID,
		TaskID:     turnID,
		ProjectID:  projectID,
		MachineID:  machineID,
		Folder:     "/workspace",
		WriteBound: true,
	}

	// 1. project_status with empty receipt succeeds without forcing write approval.
	statusOut, isErr := mcpHandler.ExecuteRestateTool(ctx, binding, "project_status", `{}`, "", nil, nil)
	if isErr {
		t.Fatalf("expected project_status without receipt to succeed, got error: %s", statusOut)
	}

	// 2. project_read with empty receipt succeeds without forcing write approval.
	readOut, isErr := mcpHandler.ExecuteRestateTool(ctx, binding, "project_read", `{"path":"README.md"}`, "", nil, nil)
	if isErr {
		t.Fatalf("expected project_read without receipt to succeed, got error: %s", readOut)
	}
	if !strings.Contains(readOut, "hello restate") {
		t.Fatalf("unexpected project_read output: %s", readOut)
	}

	// 3. project_read WITH a non-empty unapproved receipt fails closed (explicit approval gate).
	unapprovedReceipt := crypto.UUIDv7()
	out, isErr := mcpHandler.ExecuteRestateTool(ctx, binding, "project_read", `{"path":"README.md"}`, unapprovedReceipt, nil, nil)
	if !isErr {
		t.Fatalf("expected project_read with unapproved receipt to fail closed, got %s", out)
	}

	// 4. project_read WITH a valid approved receipt claims it once and rejects reuse.
	approvedReceipt := crypto.UUIDv7()
	_, argsHash, err := machines.ArgsHash(map[string]any{"path": "README.md"})
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', '{}'::jsonb)`,
		approvedReceipt, chatID,
	); err != nil {
		t.Fatalf("insert approval_request event: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved)
		 VALUES ($1, $2, $3, $4, 'project_read', $5, true)`,
		approvedReceipt, orgID, chatID, turnID, argsHash,
	); err != nil {
		t.Fatalf("insert dispatch_approvals: %v", err)
	}
	out, isErr = mcpHandler.ExecuteRestateTool(ctx, binding, "project_read", `{"path":"README.md"}`, approvedReceipt, nil, nil)
	if isErr {
		t.Fatalf("expected project_read with approved receipt to succeed, got error: %s", out)
	}
	out, isErr = mcpHandler.ExecuteRestateTool(ctx, binding, "project_read", `{"path":"README.md"}`, approvedReceipt, nil, nil)
	if !isErr {
		t.Fatalf("expected second project_read reusing consumed receipt to fail closed, got: %s", out)
	}

	// 5. Write tools MUST still reject an empty receipt.
	for _, writeTool := range []string{"project_write", "project_edit", "project_exec"} {
		out, isErr = mcpHandler.ExecuteRestateTool(ctx, binding, writeTool, `{}`, "", nil, nil)
		if !isErr || out != "Missing tool approval receipt." {
			t.Fatalf("expected %s without receipt to fail with missing receipt, got isErr=%v out=%q", writeTool, isErr, out)
		}
	}
}
