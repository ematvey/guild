package machines_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/machines"
	"guild.dev/server/internal/testutil"
)

func TestExecPolicyBaseRules(t *testing.T) {
	rulesPath := filepath.Join("..", "..", "assets", "exec_policy_base.rules")
	policy, err := machines.LoadExecPolicy(rulesPath, nil)
	if err != nil {
		t.Fatalf("LoadExecPolicy: %v", err)
	}

	cases := []struct {
		cmd  string
		want machines.DecisionKind
	}{
		{"ls -la", machines.DecisionAllow},
		{"git status", machines.DecisionAllow},
		{"git diff HEAD~1", machines.DecisionAllow},
		{"git remote -v", machines.DecisionAllow},
		{"pwd", machines.DecisionAllow},
		{"date +%Y-%m-%d", machines.DecisionAllow},
		// Hard blocks (forbidden -> deny)
		{"shutdown -h now", machines.DecisionDeny},
		{"reboot", machines.DecisionDeny},
		{"dd if=/dev/zero of=/dev/sda", machines.DecisionDeny},
		{"mkfs.ext4 /dev/sdb", machines.DecisionPrompt}, // first token mkfs.ext4 != mkfs
		{"mkfs -t ext4 /dev/sdb", machines.DecisionDeny},
		// Explicit prompt rules
		{"time ls", machines.DecisionPrompt},
		{"wsl ls", machines.DecisionPrompt},
		{"wsl.exe --status", machines.DecisionPrompt},
		// Compound commands fall back to prompt (docs/domain/002-access.md)
		{"date && pwd", machines.DecisionPrompt},
		{"ls | cat", machines.DecisionPrompt},
		{"ls; pwd", machines.DecisionPrompt},
		{"ls\npwd", machines.DecisionPrompt},
		{"echo hello > out.txt", machines.DecisionPrompt},
		{"ls $(whoami)", machines.DecisionPrompt},
		// Forbidden segment inside a compound command STILL denies
		{"date && shutdown -h now", machines.DecisionDeny},
		{"ls\nreboot", machines.DecisionDeny},
		// Side-effect variants of otherwise read-only commands fall back to prompt
		{"hostname new-name", machines.DecisionPrompt},
		{"date -s 2026-01-01", machines.DecisionPrompt},
		{"git diff --output=/tmp/x", machines.DecisionPrompt},
		{"git remote -v add origin https://example.com/r.git", machines.DecisionPrompt},
		// Unmatched commands prompt
		{"rm -rf ./build", machines.DecisionPrompt},
	}

	for _, tc := range cases {
		got := policy.EvaluateCommand(tc.cmd)
		if got.Kind != tc.want {
			t.Errorf("EvaluateCommand(%q) = %s (reason=%q), want %s", tc.cmd, got.Kind, got.Reason, tc.want)
		}
		if tc.want == machines.DecisionDeny && got.Reason == "" {
			t.Errorf("EvaluateCommand(%q) returned deny with empty reason", tc.cmd)
		}
	}
}

type fakeMachineTransport struct {
	mu              sync.Mutex
	online          map[string]bool
	files           map[string][]byte // path -> raw bytes
	execOut         string
	disp            *machines.Dispatcher
	displaced       []string
	dispatchedTools []string
}

func (f *fakeMachineTransport) lastDispatchedTool() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.dispatchedTools) == 0 {
		return ""
	}
	return f.dispatchedTools[len(f.dispatchedTools)-1]
}

func (f *fakeMachineTransport) IsMachineOnline(machineID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.online[machineID]
}

func (f *fakeMachineTransport) DisplaceMachine(machineID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.displaced = append(f.displaced, machineID)
	f.online[machineID] = false
}

func (f *fakeMachineTransport) SendToMachine(_ context.Context, machineID string, frame machines.MachineOutboundFrame) error {
	f.mu.Lock()
	if !f.online[machineID] {
		f.mu.Unlock()
		return machines.ErrMachineOffline
	}
	f.mu.Unlock()

	go func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if frame.Tool != "" {
			f.dispatchedTools = append(f.dispatchedTools, frame.Tool)
		}
		switch frame.Tool {
		case "fs.stat_v1":
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Content:   `{"exists":true,"kind":"directory"}`,
			})
		case "fs.read_project_v1":
			p, _ := frame.Args["path"].(string)
			data, ok := f.files[p]
			if !ok {
				f.disp.Resolve(machines.MachineInboundResult{
					RequestID: frame.RequestID,
					OK:        false,
					IsError:   true,
					Error:     "file not found",
				})
				return
			}
			// Mirrors client/crates/app-server/src/machine_link.rs: fs.read_project_v1 is hard-capped at 64 KiB.
			if len(data) > 64*1024 {
				f.disp.Resolve(machines.MachineInboundResult{
					RequestID: frame.RequestID,
					OK:        false,
					IsError:   true,
					Content:   `{"code":"too_large","message":"file exceeds 64 KiB cap"}`,
				})
				return
			}
			body, _ := json.Marshal(map[string]string{"data_b64": base64.StdEncoding.EncodeToString(data)})
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Content:   string(body),
			})
		case "fs.write_project_v1":
			// Mirrors client/crates/app-server/src/machine_link.rs: text-only and capped at 64 KiB.
			content, ok := frame.Args["content"].(string)
			if !ok || len(content) > 64*1024 || strings.ContainsRune(content, 0) {
				f.disp.Resolve(machines.MachineInboundResult{
					RequestID: frame.RequestID,
					OK:        false,
					IsError:   true,
					Content:   `{"code":"invalid","message":"expected at most 64 KiB of text"}`,
				})
				return
			}
			p, _ := frame.Args["path"].(string)
			f.files[p] = []byte(content)
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Content:   `{"ok":true}`,
			})
		case "project_read":
			p, _ := frame.Args["path"].(string)
			data, ok := f.files[p]
			if !ok {
				f.disp.Resolve(machines.MachineInboundResult{
					RequestID: frame.RequestID,
					OK:        false,
					IsError:   true,
					Content:   `{"code":"not_found","message":"file not found"}`,
				})
				return
			}
			b64 := base64.StdEncoding.EncodeToString(data)
			resp := map[string]any{
				"path":     p,
				"size":     len(data),
				"mtime_ms": 1700000000000,
				"data_b64": b64,
			}
			if bytes.IndexByte(data, 0) >= 0 {
				resp["encoding"] = "base64"
				resp["content_base64"] = b64
			} else {
				resp["encoding"] = "utf-8"
				resp["content"] = string(data)
			}
			body, _ := json.Marshal(resp)
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Content:   string(body),
			})
		case "project_write":
			p, _ := frame.Args["path"].(string)
			var raw []byte
			if b64, ok := frame.Args["content_base64"].(string); ok {
				decoded, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					f.disp.Resolve(machines.MachineInboundResult{
						RequestID: frame.RequestID,
						OK:        false,
						IsError:   true,
						Content:   `{"code":"invalid","message":"invalid base64"}`,
					})
					return
				}
				raw = decoded
			} else if b64, ok := frame.Args["data_b64"].(string); ok {
				decoded, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					f.disp.Resolve(machines.MachineInboundResult{
						RequestID: frame.RequestID,
						OK:        false,
						IsError:   true,
						Content:   `{"code":"invalid","message":"invalid base64"}`,
					})
					return
				}
				raw = decoded
			} else if content, ok := frame.Args["content"].(string); ok {
				raw = []byte(content)
			} else {
				f.disp.Resolve(machines.MachineInboundResult{
					RequestID: frame.RequestID,
					OK:        false,
					IsError:   true,
					Content:   `{"code":"invalid","message":"missing content or content_base64"}`,
				})
				return
			}
			f.files[p] = raw
			body, _ := json.Marshal(map[string]any{"ok": true, "size": len(raw)})
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Content:   string(body),
			})
		case "execute":
			cmd, _ := frame.Args["command"].(string)
			out := f.execOut
			if out == "" {
				out = "ran:" + cmd + " in " + frame.Workdir
			}
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Content:   out,
			})
		default:
			f.disp.Resolve(machines.MachineInboundResult{
				RequestID: frame.RequestID,
				OK:        true,
				Value:     json.RawMessage(`{"entries":["src","README.md"]}`),
			})
		}
	}()
	return nil
}

type staticActorResolver struct {
	actor *machines.ActorIdentity
}

func (r *staticActorResolver) ResolveActor(_ context.Context, _ string, authHeader string) (*machines.ActorIdentity, error) {
	if authHeader != "Bearer valid-actor-token" {
		return nil, http.ErrNoCookie
	}
	return r.actor, nil
}

type callerCtxKey struct{}

func TestMachineRegistryCRUDAndBoundProjectGuard(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`, aliceID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	listenConn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatalf("listen connect: %v", err)
	}
	defer listenConn.Close(ctx)
	if _, err := listenConn.Exec(ctx, "LISTEN "+machines.NotifyChannelMachines); err != nil {
		t.Fatalf("listen machines: %v", err)
	}
	if _, err := listenConn.Exec(ctx, "LISTEN "+machines.NotifyChannelWorkspace); err != nil {
		t.Fatalf("listen workspace: %v", err)
	}

	store := machines.NewStore(pool)
	transport := &fakeMachineTransport{online: map[string]bool{"m-1": true}}
	disp := machines.NewDispatcher(transport, 5*time.Second)
	transport.disp = disp

	mux := http.NewServeMux()
	h := machines.NewHandler(
		store,
		transport,
		disp,
		nil,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (machines.Caller, bool) {
			c, ok := ctx.Value(callerCtxKey{}).(machines.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	alice := machines.Caller{OrgID: orgID, UserID: aliceID}
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req = req.WithContext(context.WithValue(req.Context(), callerCtxKey{}, alice))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Register machine
	rec := doReq(http.MethodPost, "/api/v1/machines", map[string]any{
		"machine_id": "m-1",
		"label":      "WORKSTATION-A",
		"os":         "linux",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create machine: %d %s", rec.Code, rec.Body.String())
	}

	// Patch machine label
	rec = doReq(http.MethodPatch, "/api/v1/machines/m-1", map[string]any{"label": "WORKSTATION-B"})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch machine: %d %s", rec.Code, rec.Body.String())
	}

	// Bind a Project to m-1 -> DELETE must return 409 Conflict.
	projID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'demo', '/home/user/demo', 'm-1')`,
		projID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	rec = doReq(http.MethodDelete, "/api/v1/machines/m-1", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting machine with bound project, got %d: %s", rec.Code, rec.Body.String())
	}

	// Remove bound project -> DELETE succeeds and emits NOTIFY.
	if _, err := pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	rec = doReq(http.MethodDelete, "/api/v1/machines/m-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting unbound machine, got %d: %s", rec.Code, rec.Body.String())
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	machineNotifies := 0
	var workspacePayloads []string
	for machineNotifies < 3 || len(workspacePayloads) < 3 {
		n, err := listenConn.WaitForNotification(waitCtx)
		if err != nil {
			t.Fatalf("missing notifications (machines=%d workspace=%d): %v", machineNotifies, len(workspacePayloads), err)
		}
		switch n.Channel {
		case machines.NotifyChannelMachines:
			machineNotifies++
		case machines.NotifyChannelWorkspace:
			workspacePayloads = append(workspacePayloads, n.Payload)
		}
	}
	for i, raw := range workspacePayloads {
		var ws struct {
			OrgID  string   `json:"org_id"`
			UserID string   `json:"user_id"`
			Parts  []string `json:"parts"`
		}
		if err := json.Unmarshal([]byte(raw), &ws); err != nil {
			t.Fatalf("workspace notify #%d invalid json: %v (%s)", i+1, err, raw)
		}
		if ws.OrgID != orgID || ws.UserID != aliceID || len(ws.Parts) != 1 || ws.Parts[0] != "machines" {
			t.Fatalf("workspace notify #%d unexpected payload: %s", i+1, raw)
		}
	}
}

func recordExactApproval(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	chatID, projectID, taskID, tool string,
	args any,
) {
	t.Helper()
	canonical, hash, err := machines.ArgsHash(args)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}
	callID := "kagent:" + taskID + ":" + crypto.UUIDv7()
	reqPayload, _ := json.Marshal(map[string]any{
		"call_id":    callID,
		"name":       tool,
		"arguments":  canonical,
		"args_hash":  hash,
		"project_id": projectID,
	})
	decPayload, _ := json.Marshal(map[string]any{
		"call_id":  callID,
		"approved": true,
		"expired":  false,
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', $3::jsonb)`,
		crypto.UUIDv7(), chatID, string(reqPayload),
	); err != nil {
		t.Fatalf("insert approval_request: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_decision', $3::jsonb)`,
		crypto.UUIDv7(), chatID, string(decPayload),
	); err != nil {
		t.Fatalf("insert approval_decision: %v", err)
	}
}

func callMCPTool(
	t *testing.T,
	mux *http.ServeMux,
	endpoint string,
	tool string,
	args map[string]any,
) (text string, isError bool) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	req := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer valid-actor-token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP %s %s HTTP %d: %s", endpoint, tool, rec.Code, rec.Body.String())
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode MCP response: %v (%s)", err, rec.Body.String())
	}
	if resp.Error != nil {
		t.Fatalf("unexpected JSON-RPC error: %s", resp.Error.Message)
	}
	if len(resp.Result.Content) == 0 {
		return "", resp.Result.IsError
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestMachineToolsMCPReadWriteEditExecAndOffline(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	machineID := "machine-alice-mcp"
	projectID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	sessionID := crypto.UUIDv7()
	taskID := "task-123"
	folder := "/home/user/workspace/demo"

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`, aliceID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'WORKSTATION-A')`, machineID, orgID, aliceID); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'demo', $4, $5)`, projectID, orgID, aliceID, folder, machineID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, project_id, machine_id, kagent_agent, kagent_session_id)
		 VALUES ($1, $2, $3, 'Demo', $4, $5, 'kagent/guild-assistant', $6)`,
		chatID, orgID, aliceID, projectID, machineID, sessionID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	bindingPayload, _ := json.Marshal(map[string]any{
		"machine_binding": []string{projectID, machineID, folder},
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, 'running', $6, $7)`,
		crypto.UUIDv7(), orgID, aliceID, chatID, string(bindingPayload), "kagent:"+taskID, taskID,
	); err != nil {
		t.Fatalf("insert turn_command: %v", err)
	}

	binaryPNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff, 0xfe, 0x01}
	transport := &fakeMachineTransport{
		online: map[string]bool{machineID: true},
		files: map[string][]byte{
			"logo.png":  binaryPNG,
			"notes.txt": []byte("line1\nline2\nline3\nline4"),
		},
	}
	disp := machines.NewDispatcher(transport, 5*time.Second)
	transport.disp = disp

	policy, err := machines.LoadExecPolicy(filepath.Join("..", "..", "assets", "exec_policy_base.rules"), nil)
	if err != nil {
		t.Fatalf("load policy: %v", err)
	}
	mcpHandler := machines.NewMCPHandler(machines.MCPConfig{
		Pool: pool,
		Resolver: &staticActorResolver{actor: &machines.ActorIdentity{
			SessionID:      sessionID,
			AgentNamespace: "kagent",
			AgentName:      "guild-assistant",
		}},
		Dispatcher:      disp,
		Policy:          policy,
		AllowShellTools: true,
	})
	mux := http.NewServeMux()
	mcpHandler.RegisterRoutes(mux)

	// 1. project_read exact binary bytes
	text, isErr := callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{
		"path": "logo.png",
	})
	if isErr {
		t.Fatalf("project_read binary failed: %s", text)
	}
	var binResp struct {
		Encoding  string `json:"encoding"`
		SizeBytes int    `json:"size_bytes"`
		DataB64   string `json:"data_b64"`
	}
	if err := json.Unmarshal([]byte(text), &binResp); err != nil {
		t.Fatalf("decode binary read: %v", err)
	}
	gotBytes, err := base64.StdEncoding.DecodeString(binResp.DataB64)
	if err != nil || !bytes.Equal(gotBytes, binaryPNG) {
		t.Fatalf("binary bytes mismatch: got %x want %x", gotBytes, binaryPNG)
	}

	// 2. project_read text range
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{
		"path":   "notes.txt",
		"offset": 2,
		"limit":  2,
	})
	if isErr || text != "line2\nline3" {
		t.Fatalf("project_read range = (%q, err=%v), want ('line2\\nline3', false)", text, isErr)
	}

	// 3. project_read rejects path traversal
	for _, bad := range []string{"../etc/passwd", "sub/../../secret", "/etc/passwd", `C:\Windows\win.ini`} {
		text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{"path": bad})
		if !isErr {
			t.Fatalf("expected path traversal rejection for %q, got success: %s", bad, text)
		}
	}

	// 4. project_write rejected without approval, succeeds with exact approval, rejects replay!
	writeArgs := map[string]any{"path": "out.bin", "data_b64": base64.StdEncoding.EncodeToString(binaryPNG)}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", writeArgs)
	if !isErr || !strings.Contains(text, "approval_required") {
		t.Fatalf("expected approval_required for unapproved project_write, got (%q, err=%v)", text, isErr)
	}
	recordExactApproval(t, ctx, pool, chatID, projectID, taskID, "project_write", writeArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", writeArgs)
	if isErr {
		t.Fatalf("approved project_write failed: %s", text)
	}
	if !bytes.Equal(transport.files["out.bin"], binaryPNG) {
		t.Fatalf("written binary mismatch")
	}
	// Replay must fail (approval already consumed).
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", writeArgs)
	if !isErr || !strings.Contains(text, "approval_required") {
		t.Fatalf("expected replay rejection, got (%q, err=%v)", text, isErr)
	}

	// 5. project_edit with exact approval modifies target file
	editArgs := map[string]any{"path": "notes.txt", "old_text": "line2", "new_text": "LINE_TWO"}
	recordExactApproval(t, ctx, pool, chatID, projectID, taskID, "project_edit", editArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_edit", editArgs)
	if isErr {
		t.Fatalf("approved project_edit failed: %s", text)
	}
	if string(transport.files["notes.txt"]) != "line1\nLINE_TWO\nline3\nline4" {
		t.Fatalf("unexpected edited content: %q", string(transport.files["notes.txt"]))
	}

	// 6. project_exec: forbidden command denied even if approved
	forbidArgs := map[string]any{"command": "shutdown -h now"}
	recordExactApproval(t, ctx, pool, chatID, projectID, taskID, "project_exec", forbidArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_exec", forbidArgs)
	if !isErr || !strings.Contains(text, "exec_policy_denied") {
		t.Fatalf("expected exec_policy_denied for shutdown, got (%q, err=%v)", text, isErr)
	}

	// 7. project_exec: approved safe command runs in Project dir + subdirectory
	execArgs := map[string]any{"command": "git status", "cwd": "sub"}
	recordExactApproval(t, ctx, pool, chatID, projectID, taskID, "project_exec", execArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_exec", execArgs)
	if isErr || !strings.Contains(text, folder+"/sub") {
		t.Fatalf("approved project_exec failed: (%q, err=%v)", text, isErr)
	}

	// 7b. project_exec preserves timeout_ms and explicit empty cwd when matching kagent handlePause approval.
	kagentExecArgs := map[string]any{"command": "git status", "cwd": "", "timeout_ms": 5000}
	kagentArgsJSON, _ := json.Marshal(kagentExecArgs)
	kagentCallID := "kagent:" + taskID + ":" + crypto.UUIDv7()
	reqPayload, _ := json.Marshal(map[string]any{
		"type":      "approval_request",
		"call_id":   kagentCallID,
		"name":      "project_exec",
		"arguments": string(kagentArgsJSON),
	})
	decPayload, _ := json.Marshal(map[string]any{
		"call_id":  kagentCallID,
		"approved": true,
		"expired":  false,
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', $3::jsonb)`,
		crypto.UUIDv7(), chatID, string(reqPayload),
	); err != nil {
		t.Fatalf("insert kagent approval_request: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_decision', $3::jsonb)`,
		crypto.UUIDv7(), chatID, string(decPayload),
	); err != nil {
		t.Fatalf("insert kagent approval_decision: %v", err)
	}
	// Mismatched timeout_ms must NOT claim the approval.
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_exec", map[string]any{
		"command": "git status", "cwd": "", "timeout_ms": 15000,
	})
	if !isErr || !strings.Contains(text, "approval_required") {
		t.Fatalf("expected approval_required for mismatched timeout_ms, got (%q, err=%v)", text, isErr)
	}
	// Exact matching arguments (including timeout_ms and cwd:"") must succeed!
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_exec", kagentExecArgs)
	if isErr || !strings.Contains(text, "ran:git status in "+folder) {
		t.Fatalf("approved project_exec with timeout_ms & empty cwd failed: (%q, err=%v)", text, isErr)
	}

	// 7c. Large (> 64 KiB) binary project_write and project_read dispatch to project_write / project_read ops.
	largeBin := bytes.Repeat([]byte{0x00, 0x01, 0x7f, 0xff, 'A', 'B', 'C', 'D'}, 16*1024) // 128 KiB with NUL bytes
	largeWriteArgs := map[string]any{
		"path":     "large.bin",
		"data_b64": base64.StdEncoding.EncodeToString(largeBin),
		"encoding": "base64",
	}
	recordExactApproval(t, ctx, pool, chatID, projectID, taskID, "project_write", largeWriteArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", largeWriteArgs)
	if isErr {
		t.Fatalf("large binary project_write failed: %s", text)
	}
	if gotTool := transport.lastDispatchedTool(); gotTool != "project_write" {
		t.Fatalf("expected project_write machine op, got %q", gotTool)
	}
	if !bytes.Equal(transport.files["large.bin"], largeBin) {
		t.Fatalf("large binary file contents mismatch (got %d bytes, want %d)", len(transport.files["large.bin"]), len(largeBin))
	}

	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{
		"path": "large.bin",
	})
	if isErr {
		t.Fatalf("large binary project_read failed: %s", text)
	}
	if gotTool := transport.lastDispatchedTool(); gotTool != "project_read" {
		t.Fatalf("expected project_read machine op, got %q", gotTool)
	}
	var largeReadResp struct {
		Encoding   string `json:"encoding"`
		TotalBytes int    `json:"total_bytes"`
		SizeBytes  int    `json:"size_bytes"`
		DataB64    string `json:"data_b64"`
	}
	if err := json.Unmarshal([]byte(text), &largeReadResp); err != nil {
		t.Fatalf("decode large binary read: %v", err)
	}
	decodedLarge, err := base64.StdEncoding.DecodeString(largeReadResp.DataB64)
	if err != nil || !bytes.Equal(decodedLarge, largeBin) {
		t.Fatalf("large binary read mismatch: err=%v len=%d want=%d", err, len(decodedLarge), len(largeBin))
	}

	// 8. Offline machine returns clean machine_offline error
	transport.mu.Lock()
	transport.online[machineID] = false
	transport.mu.Unlock()
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{"path": "notes.txt"})
	if !isErr || !strings.Contains(text, "machine_offline") {
		t.Fatalf("expected machine_offline error, got (%q, err=%v)", text, isErr)
	}
}
