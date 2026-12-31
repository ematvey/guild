package machines_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/testutil"
)

func TestToolHandlerApprovedRootsAndExactApprovals(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	turnID := crypto.UUIDv7()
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
		`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Machine Tool Test')`,
		chatID, orgID, userID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'running', 'inv_read', $5)`,
		turnID, orgID, userID, chatID, turnID,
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
	handler := machines.NewToolHandler(machines.ToolHandlerConfig{
		Pool:       pool,
		Dispatcher: disp,
		Approvals:  machines.NewApprovalStore(pool),
		Policy:     policy,
	})

	// 1. Approved roots: AddRoot, prompt discovery, ToolDefinitions.
	store := machines.NewStore(pool)
	root, err := store.AddRoot(ctx, orgID, userID, machineID, "/home/user/notes", "Notes")
	if err != nil {
		t.Fatalf("AddRoot: %v", err)
	}
	listedMachines, err := store.ListForUser(ctx, orgID, userID)
	if err != nil || len(listedMachines) != 1 || len(listedMachines[0].Roots) != 1 || listedMachines[0].Roots[0].ID != root.ID {
		t.Fatalf("expected ListForUser to hydrate added root, got %+v (err=%v)", listedMachines, err)
	}
	if !handler.HasDynamicRoots(ctx, orgID, userID) {
		t.Fatalf("expected HasDynamicRoots=true for alice")
	}
	defs := handler.ToolDefinitions(nil, nil)
	if len(defs) != 5 {
		t.Fatalf("expected 5 machine_* tool definitions, got %d", len(defs))
	}
	promptSec := handler.BuildMachinesPromptSection(ctx, orgID, userID)
	for _, want := range []string{"## Paired Machines & Approved Folders", "Workstation", "(online)", "Notes", root.ID, "/home/user/notes"} {
		if !strings.Contains(promptSec, want) {
			t.Fatalf("BuildMachinesPromptSection missing %q:\n%s", want, promptSec)
		}
	}
	if got := handler.BuildMachinesPromptSection(ctx, orgID, crypto.UUIDv7()); got != "" {
		t.Fatalf("expected empty machines prompt for unrelated member, got %q", got)
	}

	// 2. machine_list without root_id returns alice's machines + roots.
	listOut, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_list", `{}`, "", nil, nil)
	if isErr || !strings.Contains(listOut, root.ID) || !strings.Contains(listOut, "Workstation") {
		t.Fatalf("machine_list failed: isErr=%v out=%s", isErr, listOut)
	}

	// 3. machine_read reads a file inside the approved root without requiring a receipt.
	readArgs := fmt.Sprintf(`{"root_id":%q,"path":"README.md"}`, root.ID)
	readOut, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_read", readArgs, "", nil, nil)
	if isErr || !strings.Contains(readOut, "hello restate") {
		t.Fatalf("machine_read failed: isErr=%v out=%s", isErr, readOut)
	}

	// 4. machine_read rejects path traversal outside the approved root.
	badPathArgs := fmt.Sprintf(`{"root_id":%q,"path":"../etc/passwd"}`, root.ID)
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_read", badPathArgs, "", nil, nil); !isErr {
		t.Fatalf("expected path traversal rejection, got %q", out)
	}

	// 5. Cross-member isolation: another Member cannot resolve alice's root_id.
	otherUser := crypto.UUIDv7()
	deniedOut, isErr := handler.ExecuteTool(ctx, orgID, otherUser, chatID, turnID, "machine_read", readArgs, "", nil, nil)
	if !isErr || !strings.Contains(deniedOut, "approved folder not found") {
		t.Fatalf("expected cross-member machine_read denial, got isErr=%v out=%q", isErr, deniedOut)
	}

	// 6. machine_read WITH an unapproved receipt fails closed; WITH a valid receipt consumes once.
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_read", readArgs, crypto.UUIDv7(), nil, nil); !isErr {
		t.Fatalf("expected machine_read with unapproved receipt to fail closed, got %s", out)
	}
	readReceipt := crypto.UUIDv7()
	_, readHash, err := machines.ArgsHash(map[string]any{"root_id": root.ID, "path": "README.md"})
	if err != nil {
		t.Fatalf("ArgsHash(read): %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', '{}'::jsonb)`,
		readReceipt, chatID,
	); err != nil {
		t.Fatalf("insert read approval_request: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved)
		 VALUES ($1, $2, $3, $4, 'machine_read', $5, true)`,
		readReceipt, orgID, chatID, turnID, readHash,
	); err != nil {
		t.Fatalf("insert read dispatch_approvals: %v", err)
	}
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_read", readArgs, readReceipt, nil, nil); isErr {
		t.Fatalf("expected approved machine_read to succeed, got %s", out)
	}
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_read", readArgs, readReceipt, nil, nil); !isErr {
		t.Fatalf("expected consumed receipt replay on machine_read to fail, got %s", out)
	}

	// 7. machine_write requires an exact single-use approval receipt and rejects reuse.
	writeMap := map[string]any{"root_id": root.ID, "path": "note.txt", "content": "hi"}
	writeJSON, _ := json.Marshal(writeMap)
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_write", string(writeJSON), "", nil, nil); !isErr || out != "Missing tool approval receipt." {
		t.Fatalf("expected machine_write without receipt to fail, got isErr=%v out=%q", isErr, out)
	}
	writeReceipt := crypto.UUIDv7()
	_, writeHash, err := machines.ArgsHash(writeMap)
	if err != nil {
		t.Fatalf("ArgsHash(writeMap): %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', '{}'::jsonb)`,
		writeReceipt, chatID,
	); err != nil {
		t.Fatalf("insert dynamic approval_request event: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved)
		 VALUES ($1, $2, $3, $4, 'machine_write', $5, true)`,
		writeReceipt, orgID, chatID, turnID, writeHash,
	); err != nil {
		t.Fatalf("insert dynamic dispatch_approvals: %v", err)
	}
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_write", string(writeJSON), writeReceipt, nil, nil); isErr {
		t.Fatalf("expected approved machine_write to succeed, got error: %s", out)
	}
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_write", string(writeJSON), writeReceipt, nil, nil); !isErr {
		t.Fatalf("expected second machine_write reusing receipt to fail closed, got: %s", out)
	}

	// 8. machine_exec rejects prompt-gated commands without receipt and allows policy-allowed commands.
	promptExecJSON, _ := json.Marshal(map[string]any{"root_id": root.ID, "command": "rm -rf build"})
	if out, isErr := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_exec", string(promptExecJSON), "", nil, nil); !isErr || out != "Missing tool approval receipt." {
		t.Fatalf("expected unapproved machine_exec to fail, got isErr=%v out=%q", isErr, out)
	}

	// The connector needs the original approved root to reject symlink escapes.
	transport.mu.Lock()
	transport.dispatchedCh = make(chan machines.MachineOutboundFrame, 1)
	transport.mu.Unlock()
	scopedExec := fmt.Sprintf(`{"root_id":%q,"command":"pwd","cwd":"sub/folder"}`, root.ID)
	if out, failed := handler.ExecuteTool(ctx, orgID, userID, chatID, turnID, "machine_exec", scopedExec, "", nil, nil); failed {
		t.Fatal(out)
	}
	select {
	case frame := <-transport.dispatchedCh:
		if frame.Workdir != "/home/user/notes" || frame.Args["cwd"] != "sub/folder" || frame.Tool != "project_exec" {
			t.Fatalf("unexpected command scope: %+v", frame)
		}
	default:
		t.Fatal("missing dispatch")
	}
	// 9. RemoveRoot revokes access cleanly.
	if err := store.RemoveRoot(ctx, orgID, userID, machineID, root.ID); err != nil {
		t.Fatalf("RemoveRoot: %v", err)
	}
	if handler.HasDynamicRoots(ctx, orgID, userID) {
		t.Fatalf("expected HasDynamicRoots=false after RemoveRoot")
	}

	// 10. AddRoot truncates long multibyte UTF-8 basenames on a valid rune boundary (<= 120 bytes).
	multibyteBase := "a" + strings.Repeat("文", 40) // 1 + 120 = 121 bytes, crossing byte 120 mid-rune
	mbRoot, err := store.AddRoot(ctx, orgID, userID, machineID, "/home/user/"+multibyteBase, "")
	if err != nil {
		t.Fatalf("AddRoot with multibyte basename failed: %v", err)
	}
	if !utf8.ValidString(mbRoot.Label) || len(mbRoot.Label) > 120 || len(mbRoot.Label) != 118 {
		t.Fatalf("expected valid UTF-8 truncated label of 118 bytes, got len=%d valid=%v label=%q",
			len(mbRoot.Label), utf8.ValidString(mbRoot.Label), mbRoot.Label)
	}
}

func TestUpsertConnectedCascadesMachineIDToApprovedRoots(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	store := machines.NewStore(pool)
	oldID := "mach-old-" + crypto.UUIDv7()
	newID := "mach-new-" + crypto.UUIDv7()
	label := "Workstation"
	fp := "hw-fp-cascade-test"
	osName := "linux"

	if _, err := store.UpsertConnected(ctx, machines.UpsertInput{
		MachineID:           oldID,
		OrgID:               orgID,
		UserID:              userID,
		Label:               &label,
		HardwareFingerprint: &fp,
		OS:                  &osName,
	}); err != nil {
		t.Fatalf("initial UpsertConnected: %v", err)
	}

	root, err := store.AddRoot(ctx, orgID, userID, oldID, "/home/user/workspace", "Workspace")
	if err != nil {
		t.Fatalf("AddRoot: %v", err)
	}

	outcome, err := store.UpsertConnected(ctx, machines.UpsertInput{
		MachineID:           newID,
		OrgID:               orgID,
		UserID:              userID,
		Label:               &label,
		HardwareFingerprint: &fp,
		OS:                  &osName,
	})
	if err != nil {
		t.Fatalf("reconnect UpsertConnected with new machine_id failed: %v", err)
	}
	if outcome.AdoptedFrom == nil || *outcome.AdoptedFrom != oldID || outcome.Row.MachineID != newID {
		t.Fatalf("expected adoption from %q to %q, got %+v", oldID, newID, outcome)
	}

	listed, err := store.ListForUser(ctx, orgID, userID)
	if err != nil {
		t.Fatalf("ListForUser: %v", err)
	}
	if len(listed) != 1 || listed[0].MachineID != newID {
		t.Fatalf("expected single adopted machine %q, got %+v", newID, listed)
	}
	if len(listed[0].Roots) != 1 || listed[0].Roots[0].ID != root.ID || listed[0].Roots[0].MachineID != newID {
		t.Fatalf("expected approved root %q to cascade to %q, got %+v", root.ID, newID, listed[0].Roots)
	}
}
