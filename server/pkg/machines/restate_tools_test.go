package machines_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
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
	policy, err := machines.LoadExecPolicy(filepath.Join("..", "..", "assets", "exec_policy_base.rules"), nil)
	if err != nil {
		t.Fatalf("LoadExecPolicy: %v", err)
	}
	mcpHandler := machines.NewMCPHandler(machines.MCPConfig{
		Pool:       pool,
		Dispatcher: disp,
		Approvals:  machines.NewApprovalStore(pool),
		Policy:     policy,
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

	// 6. Dynamic paired-Machine approved roots: AddRoot, prompt discovery, machine_list, machine_read,
	//    single-use approval receipt on machine_write, cross-member isolation, and RemoveRoot.
	store := machines.NewStore(pool)
	root, err := store.AddRoot(ctx, orgID, userID, machineID, "/home/user/notes", "Notes")
	if err != nil {
		t.Fatalf("AddRoot: %v", err)
	}
	listedMachines, err := store.ListForUser(ctx, orgID, userID)
	if err != nil || len(listedMachines) != 1 || len(listedMachines[0].Roots) != 1 || listedMachines[0].Roots[0].ID != root.ID {
		t.Fatalf("expected ListForUser to hydrate added root, got %+v (err=%v)", listedMachines, err)
	}
	if !mcpHandler.HasDynamicRoots(ctx, orgID, userID) {
		t.Fatalf("expected HasDynamicRoots=true for alice")
	}
	promptSec := mcpHandler.BuildMachinesPromptSection(ctx, orgID, userID)
	for _, want := range []string{"## Paired Machines & Approved Folders", "Workstation", "(online)", "Notes", root.ID, "/home/user/notes"} {
		if !strings.Contains(promptSec, want) {
			t.Fatalf("BuildMachinesPromptSection missing %q:\n%s", want, promptSec)
		}
	}
	if got := mcpHandler.BuildMachinesPromptSection(ctx, orgID, crypto.UUIDv7()); got != "" {
		t.Fatalf("expected empty machines prompt for unrelated member, got %q", got)
	}

	// 6a. machine_list without root_id returns alice's machines + roots.
	listOut, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_list", `{}`, "", nil, nil)
	if isErr || !strings.Contains(listOut, root.ID) || !strings.Contains(listOut, "Workstation") {
		t.Fatalf("machine_list failed: isErr=%v out=%s", isErr, listOut)
	}

	// 6b. machine_read reads a file inside the approved root without a Project binding.
	dynReadArgs := fmt.Sprintf(`{"root_id":%q,"path":"README.md"}`, root.ID)
	dynReadOut, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_read", dynReadArgs, "", nil, nil)
	if isErr || !strings.Contains(dynReadOut, "hello restate") {
		t.Fatalf("machine_read failed: isErr=%v out=%s", isErr, dynReadOut)
	}

	// 6c. Cross-member isolation: another Member cannot resolve alice's root_id.
	otherUser := crypto.UUIDv7()
	deniedOut, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, otherUser, chatID, turnID, "machine_read", dynReadArgs, "", nil, nil)
	if !isErr || !strings.Contains(deniedOut, "approved folder not found") {
		t.Fatalf("expected cross-member machine_read denial, got isErr=%v out=%q", isErr, deniedOut)
	}

	// 6d. machine_write requires an exact single-use approval receipt and rejects reuse.
	dynWriteMap := map[string]any{"root_id": root.ID, "path": "note.txt", "content": "hi"}
	dynWriteJSON, _ := json.Marshal(dynWriteMap)
	if out, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_write", string(dynWriteJSON), "", nil, nil); !isErr || out != "Missing tool approval receipt." {
		t.Fatalf("expected machine_write without receipt to fail, got isErr=%v out=%q", isErr, out)
	}
	dynReceipt := crypto.UUIDv7()
	_, dynWriteHash, err := machines.ArgsHash(dynWriteMap)
	if err != nil {
		t.Fatalf("ArgsHash(dynWriteMap): %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', '{}'::jsonb)`,
		dynReceipt, chatID,
	); err != nil {
		t.Fatalf("insert dynamic approval_request event: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved)
		 VALUES ($1, $2, $3, $4, 'machine_write', $5, true)`,
		dynReceipt, orgID, chatID, turnID, dynWriteHash,
	); err != nil {
		t.Fatalf("insert dynamic dispatch_approvals: %v", err)
	}
	if out, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_write", string(dynWriteJSON), dynReceipt, nil, nil); isErr {
		t.Fatalf("expected approved machine_write to succeed, got error: %s", out)
	}
	if out, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_write", string(dynWriteJSON), dynReceipt, nil, nil); !isErr {
		t.Fatalf("expected reused machine_write receipt to fail, got %s", out)
	}

	// 6e. machine_exec with a policy-allowlisted read-only command (`ls`) runs
	// without an approval receipt, while non-allowlisted commands still require one.
	allowExecJSON, _ := json.Marshal(map[string]any{"root_id": root.ID, "command": "ls -la --time-style=long-iso"})
	if out, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_exec", string(allowExecJSON), "", nil, nil); isErr {
		t.Fatalf("expected policy-allowed machine_exec (ls) without receipt to succeed, got error: %s", out)
	}
	unlistedExecJSON, _ := json.Marshal(map[string]any{"root_id": root.ID, "command": "rm -rf tmp"})
	if out, isErr := mcpHandler.ExecuteDynamicRestateTool(ctx, orgID, userID, chatID, turnID, "machine_exec", string(unlistedExecJSON), "", nil, nil); !isErr || out != "Missing tool approval receipt." {
		t.Fatalf("expected non-allowlisted machine_exec without receipt to fail, got isErr=%v out=%q", isErr, out)
	}

	// 6f. RemoveRoot removes the approved folder.
	if err := store.RemoveRoot(ctx, orgID, userID, machineID, root.ID); err != nil {
		t.Fatalf("RemoveRoot: %v", err)
	}
	if mcpHandler.HasDynamicRoots(ctx, orgID, userID) {
		t.Fatalf("expected HasDynamicRoots=false after removing only root")
	}
}
