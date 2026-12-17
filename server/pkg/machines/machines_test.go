package machines_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/testutil"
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

type recordedCancel struct {
	machineID string
	orgID     string
	connID    string
	callID    string
}

type fakeMachineTransport struct {
	mu              sync.Mutex
	online          map[string]bool
	connIDs         map[string]string
	files           map[string][]byte // path -> raw bytes
	execOut         string
	disp            *machines.Dispatcher
	displaced       []string
	dispatchedTools []string
	holdTools       bool
	dispatchedCh    chan machines.MachineOutboundFrame
	cancellations   []recordedCancel
}

func (f *fakeMachineTransport) CancelTool(machineID, orgID, connID, callID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancellations = append(f.cancellations, recordedCancel{
		machineID: machineID,
		orgID:     orgID,
		connID:    connID,
		callID:    callID,
	})
}

func (f *fakeMachineTransport) snapshotCancellations() []recordedCancel {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedCancel, len(f.cancellations))
	copy(out, f.cancellations)
	return out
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

func (f *fakeMachineTransport) SendToMachine(_ context.Context, machineID string, frame machines.MachineOutboundFrame) (string, error) {
	f.mu.Lock()
	if !f.online[machineID] {
		f.mu.Unlock()
		return "", machines.ErrMachineOffline
	}
	connID := f.connIDs[machineID]
	if connID == "" {
		connID = "conn-" + machineID
	}
	hold := f.holdTools
	dispatchedCh := f.dispatchedCh
	f.mu.Unlock()

	if dispatchedCh != nil {
		select {
		case dispatchedCh <- frame:
		default:
		}
	}
	if hold {
		return connID, nil
	}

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
	return connID, nil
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
	pool, _ := testutil.NewTestDB(t)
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

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
	defer cancelReady()
	if err := notifyHub.WaitReady(readyCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	type notif struct {
		channel string
		payload string
	}
	notifCh := make(chan notif, 32)
	unsubMach := notifyHub.Subscribe(machines.NotifyChannelMachines, func(ch, payload string) {
		notifCh <- notif{channel: ch, payload: payload}
	})
	defer unsubMach()
	unsubWS := notifyHub.Subscribe(machines.NotifyChannelWorkspace, func(ch, payload string) {
		notifCh <- notif{channel: ch, payload: payload}
	})
	defer unsubWS()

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
		select {
		case n := <-notifCh:
			switch n.channel {
			case machines.NotifyChannelMachines:
				machineNotifies++
			case machines.NotifyChannelWorkspace:
				workspacePayloads = append(workspacePayloads, n.payload)
			}
		case <-waitCtx.Done():
			t.Fatalf("missing notifications (machines=%d workspace=%d): %v", machineNotifies, len(workspacePayloads), waitCtx.Err())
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
	chatID, projectID, machineID, folderPath, taskID, tool string,
	args any,
) {
	t.Helper()
	canonical, hash, err := machines.ArgsHash(args)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}
	callID := "kagent:" + taskID + ":" + crypto.UUIDv7()
	reqPayload, _ := json.Marshal(map[string]any{
		"call_id":     callID,
		"name":        tool,
		"arguments":   canonical,
		"args_hash":   hash,
		"project_id":  projectID,
		"machine_id":  machineID,
		"folder_path": folderPath,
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
		"machine_binding": map[string]string{
			"project_id":  projectID,
			"machine_id":  machineID,
			"folder_path": folder,
		},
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
	recordExactApproval(t, ctx, pool, chatID, projectID, machineID, folder, taskID, "project_write", writeArgs)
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
	recordExactApproval(t, ctx, pool, chatID, projectID, machineID, folder, taskID, "project_edit", editArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_edit", editArgs)
	if isErr {
		t.Fatalf("approved project_edit failed: %s", text)
	}
	if string(transport.files["notes.txt"]) != "line1\nLINE_TWO\nline3\nline4" {
		t.Fatalf("unexpected edited content: %q", string(transport.files["notes.txt"]))
	}

	// 6. project_exec: forbidden command denied even if approved
	forbidArgs := map[string]any{"command": "shutdown -h now"}
	recordExactApproval(t, ctx, pool, chatID, projectID, machineID, folder, taskID, "project_exec", forbidArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_exec", forbidArgs)
	if !isErr || !strings.Contains(text, "exec_policy_denied") {
		t.Fatalf("expected exec_policy_denied for shutdown, got (%q, err=%v)", text, isErr)
	}

	// 7. project_exec: approved safe command runs in Project dir + subdirectory
	execArgs := map[string]any{"command": "git status", "cwd": "sub"}
	recordExactApproval(t, ctx, pool, chatID, projectID, machineID, folder, taskID, "project_exec", execArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_exec", execArgs)
	if isErr || !strings.Contains(text, folder+"/sub") {
		t.Fatalf("approved project_exec failed: (%q, err=%v)", text, isErr)
	}

	// 7b. project_exec preserves timeout_ms and explicit empty cwd when matching kagent handlePause approval.
	kagentExecArgs := map[string]any{"command": "git status", "cwd": "", "timeout_ms": 5000}
	kagentArgsJSON, _ := json.Marshal(kagentExecArgs)
	kagentCallID := "kagent:" + taskID + ":" + crypto.UUIDv7()
	reqPayload, _ := json.Marshal(map[string]any{
		"type":        "approval_request",
		"call_id":     kagentCallID,
		"name":        "project_exec",
		"arguments":   string(kagentArgsJSON),
		"project_id":  projectID,
		"machine_id":  machineID,
		"folder_path": folder,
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
	recordExactApproval(t, ctx, pool, chatID, projectID, machineID, folder, taskID, "project_write", largeWriteArgs)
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

func TestApprovalClaimImmutableTargetBinding(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	machineA := "machine-alice-a"
	machineB := "machine-alice-b"
	projectA := crypto.UUIDv7()
	projectB := crypto.UUIDv7()
	folderA := "/home/user/workspace/alpha"
	folderB := "/home/user/workspace/beta"
	chatID := crypto.UUIDv7()
	cmdID := crypto.UUIDv7()
	taskID := "task-immutable-1"

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`, aliceID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label)
		 VALUES ($1, $3, $4, 'WORKSTATION-A'), ($2, $3, $4, 'WORKSTATION-B')`,
		machineA, machineB, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert machines: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id)
		 VALUES ($1, $3, $4, 'alpha', $5, $6), ($2, $3, $4, 'beta', $7, $8)`,
		projectA, projectB, orgID, aliceID, folderA, machineA, folderB, machineB,
	); err != nil {
		t.Fatalf("insert projects: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, project_id, machine_id, kagent_agent, kagent_session_id)
		 VALUES ($1, $2, $3, 'Immutable Test', $4, $5, 'kagent/guild-assistant', $6)`,
		chatID, orgID, aliceID, projectA, machineA, crypto.UUIDv7(),
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	validBindingPayload, _ := json.Marshal(map[string]any{
		"machine_binding": map[string]string{
			"project_id":  projectA,
			"machine_id":  machineA,
			"folder_path": folderA,
		},
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, 'running', $6, $7)`,
		cmdID, orgID, aliceID, chatID, string(validBindingPayload), "kagent:"+taskID, taskID,
	); err != nil {
		t.Fatalf("insert turn_command: %v", err)
	}

	store := machines.NewApprovalStore(pool)
	args := map[string]any{"path": "secret.txt", "content": "hello"}
	canonical, hash, err := machines.ArgsHash(args)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}

	insertApproval := func(reqFields map[string]any) {
		t.Helper()
		callID := "kagent:" + taskID + ":" + crypto.UUIDv7()
		reqFields["call_id"] = callID
		reqFields["name"] = "project_write"
		reqFields["arguments"] = canonical
		reqFields["args_hash"] = hash
		reqJSON, _ := json.Marshal(reqFields)
		decJSON, _ := json.Marshal(map[string]any{
			"call_id":  callID,
			"approved": true,
			"expired":  false,
		})
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', $3::jsonb)`,
			crypto.UUIDv7(), chatID, string(reqJSON),
		); err != nil {
			t.Fatalf("insert approval_request: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_decision', $3::jsonb)`,
			crypto.UUIDv7(), chatID, string(decJSON),
		); err != nil {
			t.Fatalf("insert approval_decision: %v", err)
		}
	}

	baseClaim := machines.ApprovalClaim{
		OrgID:      orgID,
		UserID:     aliceID,
		ChatID:     chatID,
		ProjectID:  projectA,
		MachineID:  machineA,
		FolderPath: folderA,
		TaskID:     taskID,
		Tool:       "project_write",
		Args:       canonical,
		ArgsHash:   hash,
	}

	// 1. Missing project_id on approval_request MUST be rejected.
	insertApproval(map[string]any{
		"machine_id":  machineA,
		"folder_path": folderA,
	})
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection for missing project_id on approval_request, got ok=%v err=%v", ok, err)
	}

	// 2. Mismatched project_id on approval_request MUST be rejected.
	insertApproval(map[string]any{
		"project_id":  projectB,
		"machine_id":  machineA,
		"folder_path": folderA,
	})
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection for mismatched project_id, got ok=%v err=%v", ok, err)
	}

	// 3. Mismatched machine_id on approval_request MUST be rejected.
	insertApproval(map[string]any{
		"project_id":  projectA,
		"machine_id":  machineB,
		"folder_path": folderA,
	})
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection for mismatched machine_id, got ok=%v err=%v", ok, err)
	}

	// 4. Mismatched folder_path on approval_request MUST be rejected.
	insertApproval(map[string]any{
		"project_id":  projectA,
		"machine_id":  machineA,
		"folder_path": folderB,
	})
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection for mismatched folder_path, got ok=%v err=%v", ok, err)
	}

	// Insert a fully valid approval_request now.
	insertApproval(map[string]any{
		"project_id":  projectA,
		"machine_id":  machineA,
		"folder_path": folderA,
	})

	// 5. Empty MachineID or FolderPath on ApprovalClaim MUST fail closed.
	missingMachine := baseClaim
	missingMachine.MachineID = ""
	if ok, err := store.Claim(ctx, missingMachine); err != nil || ok {
		t.Fatalf("expected rejection for empty claim.MachineID, got ok=%v err=%v", ok, err)
	}
	missingFolder := baseClaim
	missingFolder.FolderPath = ""
	if ok, err := store.Claim(ctx, missingFolder); err != nil || ok {
		t.Fatalf("expected rejection for empty claim.FolderPath, got ok=%v err=%v", ok, err)
	}

	// 6. NULL machine_binding on turn_commands MUST fail closed (even with valid approval_request!).
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = '{}'::jsonb WHERE id = $1`, cmdID); err != nil {
		t.Fatalf("clear machine_binding: %v", err)
	}
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection when turn_commands machine_binding is NULL, got ok=%v err=%v", ok, err)
	}

	// 7. Manually tampered machine_binding in DB (wrong folder_path) MUST fail closed!
	tamperedBinding, _ := json.Marshal(map[string]any{
		"machine_binding": map[string]string{
			"project_id":  projectA,
			"machine_id":  machineA,
			"folder_path": folderB,
		},
	})
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = $2::jsonb WHERE id = $1`, cmdID, string(tamperedBinding)); err != nil {
		t.Fatalf("tamper machine_binding: %v", err)
	}
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection when turn_commands machine_binding is tampered, got ok=%v err=%v", ok, err)
	}

	// 8. Manually tampered projects.folder in DB MUST fail closed even if machine_binding is restored!
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = $2::jsonb WHERE id = $1`, cmdID, string(validBindingPayload)); err != nil {
		t.Fatalf("restore machine_binding: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET folder = $2 WHERE id = $1`, projectA, folderB); err != nil {
		t.Fatalf("tamper project folder: %v", err)
	}
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected rejection when projects.folder was tampered in DB, got ok=%v err=%v", ok, err)
	}
	// Restore projects.folder.
	if _, err := pool.Exec(ctx, `UPDATE projects SET folder = $2 WHERE id = $1`, projectA, folderA); err != nil {
		t.Fatalf("restore project folder: %v", err)
	}

	// 9. Exact full immutable tuple match SUCCEEDS once, and replay fails!
	if ok, err := store.Claim(ctx, baseClaim); err != nil || !ok {
		t.Fatalf("expected claim to succeed when full immutable tuple matches, got ok=%v err=%v", ok, err)
	}
	if ok, err := store.Claim(ctx, baseClaim); err != nil || ok {
		t.Fatalf("expected replay claim to fail, got ok=%v err=%v", ok, err)
	}
}

func TestMachineToolCancelDispatcher(t *testing.T) {
	orgID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	machineID := "WORKSTATION-A"

	t.Run("context cancel sends correlated CancelTool before returning", func(t *testing.T) {
		transport := &fakeMachineTransport{
			online:       map[string]bool{machineID: true},
			connIDs:      map[string]string{machineID: "conn-cancel-1"},
			holdTools:    true,
			dispatchedCh: make(chan machines.MachineOutboundFrame, 1),
		}
		disp := machines.NewDispatcher(transport, 5*time.Second)
		transport.disp = disp

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := disp.Dispatch(ctx, machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "execute",
				Args:      map[string]any{"command": "sleep 60"},
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			errCh <- err
		}()

		var dispatched machines.MachineOutboundFrame
		select {
		case dispatched = <-transport.dispatchedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for tool_dispatch")
		}

		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Dispatch to return after cancel")
		}

		cancels := transport.snapshotCancellations()
		if len(cancels) != 1 {
			t.Fatalf("expected exactly 1 CancelTool call, got %d (%+v)", len(cancels), cancels)
		}
		want := recordedCancel{
			machineID: machineID,
			orgID:     orgID,
			connID:    "conn-cancel-1",
			callID:    dispatched.RequestID,
		}
		if cancels[0] != want {
			t.Fatalf("CancelTool = %+v, want %+v", cancels[0], want)
		}
	})

	t.Run("dispatch timeout sends correlated CancelTool before returning", func(t *testing.T) {
		transport := &fakeMachineTransport{
			online:       map[string]bool{machineID: true},
			connIDs:      map[string]string{machineID: "conn-timeout-2"},
			holdTools:    true,
			dispatchedCh: make(chan machines.MachineOutboundFrame, 1),
		}
		disp := machines.NewDispatcher(transport, 5*time.Second)
		transport.disp = disp

		_, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     orgID,
			ChatID:    chatID,
			Tool:      "execute",
			Args:      map[string]any{"command": "sleep 60"},
			Workdir:   "/home/user/demo",
			Timeout:   40 * time.Millisecond,
		})
		if !errors.Is(err, machines.ErrMachineTimeout) {
			t.Fatalf("expected ErrMachineTimeout, got %v", err)
		}

		var dispatched machines.MachineOutboundFrame
		select {
		case dispatched = <-transport.dispatchedCh:
		default:
			t.Fatal("expected dispatched frame to be recorded")
		}

		cancels := transport.snapshotCancellations()
		if len(cancels) != 1 {
			t.Fatalf("expected exactly 1 CancelTool call, got %d (%+v)", len(cancels), cancels)
		}
		want := recordedCancel{
			machineID: machineID,
			orgID:     orgID,
			connID:    "conn-timeout-2",
			callID:    dispatched.RequestID,
		}
		if cancels[0] != want {
			t.Fatalf("CancelTool = %+v, want %+v", cancels[0], want)
		}
	})

	t.Run("normal completion does not send CancelTool", func(t *testing.T) {
		transport := &fakeMachineTransport{
			online:  map[string]bool{machineID: true},
			connIDs: map[string]string{machineID: "conn-ok-3"},
		}
		disp := machines.NewDispatcher(transport, 5*time.Second)
		transport.disp = disp

		out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     orgID,
			ChatID:    chatID,
			Tool:      "execute",
			Args:      map[string]any{"command": "git status"},
			Workdir:   "/home/user/demo",
			Timeout:   5 * time.Second,
		})
		if err != nil {
			t.Fatalf("unexpected Dispatch error: %v", err)
		}
		if out == nil || out.IsError || !strings.Contains(out.Content, "git status") {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		if cancels := transport.snapshotCancellations(); len(cancels) != 0 {
			t.Fatalf("expected 0 CancelTool calls on normal completion, got %+v", cancels)
		}
	})
}

type gatedSendCall struct {
	connID    string
	enteredCh chan struct{}
	releaseCh chan struct{}
	frameCh   chan machines.MachineOutboundFrame
}

type gatedMachineTransport struct {
	mu      sync.Mutex
	online  map[string]bool
	byTool  map[string]*gatedSendCall
	cancels []recordedCancel
}

func (g *gatedMachineTransport) IsMachineOnline(machineID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.online[machineID]
}

func (g *gatedMachineTransport) SendToMachine(_ context.Context, machineID string, frame machines.MachineOutboundFrame) (string, error) {
	g.mu.Lock()
	if !g.online[machineID] {
		g.mu.Unlock()
		return "", machines.ErrMachineOffline
	}
	call := g.byTool[frame.Tool]
	g.mu.Unlock()

	if call == nil {
		return "conn-default", nil
	}
	if call.frameCh != nil {
		call.frameCh <- frame
	}
	if call.enteredCh != nil {
		close(call.enteredCh)
	}
	if call.releaseCh != nil {
		<-call.releaseCh
	}
	return call.connID, nil
}

func (g *gatedMachineTransport) CancelTool(machineID, orgID, connID, callID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancels = append(g.cancels, recordedCancel{
		machineID: machineID,
		orgID:     orgID,
		connID:    connID,
		callID:    callID,
	})
}

func TestMachineDisconnectScopedToConnection(t *testing.T) {
	orgID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	machineID := "WORKSTATION-A"

	type dispatchOutcome struct {
		out *machines.ToolDispatchOutcome
		err error
	}

	t.Run("fails only departed connection and preserves replacement connection", func(t *testing.T) {
		transport := &fakeMachineTransport{
			online:       map[string]bool{machineID: true},
			connIDs:      map[string]string{machineID: "conn-old"},
			holdTools:    true,
			dispatchedCh: make(chan machines.MachineOutboundFrame, 2),
		}
		disp := machines.NewDispatcher(transport, 5*time.Second)
		transport.disp = disp

		oldResCh := make(chan dispatchOutcome, 1)
		go func() {
			out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "execute",
				Args:      map[string]any{"command": "echo old"},
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			oldResCh <- dispatchOutcome{out: out, err: err}
		}()

		var oldFrame machines.MachineOutboundFrame
		select {
		case oldFrame = <-transport.dispatchedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for conn-old dispatch")
		}
		if oldFrame.RequestID == "" {
			t.Fatal("expected non-empty request ID for conn-old")
		}

		// Switch active connection to replacement socket conn-new and dispatch tool B.
		transport.mu.Lock()
		transport.connIDs[machineID] = "conn-new"
		transport.mu.Unlock()

		newResCh := make(chan dispatchOutcome, 1)
		go func() {
			out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "execute",
				Args:      map[string]any{"command": "echo new"},
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			newResCh <- dispatchOutcome{out: out, err: err}
		}()

		var newFrame machines.MachineOutboundFrame
		select {
		case newFrame = <-transport.dispatchedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for conn-new dispatch")
		}

		// Old connection finishes unregistering after replacement is already active.
		disp.FailConnection(machineID, "conn-old")

		select {
		case got := <-oldResCh:
			if !errors.Is(got.err, machines.ErrMachineOffline) {
				t.Fatalf("conn-old dispatch err = %v, want ErrMachineOffline", got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for conn-old dispatch to fail")
		}

		// Replacement connection request must still be pending and resolve cleanly.
		select {
		case got := <-newResCh:
			t.Fatalf("conn-new dispatch returned early after conn-old disconnect: out=%+v err=%v", got.out, got.err)
		default:
		}

		if ok := disp.Resolve(machines.MachineInboundResult{
			RequestID: newFrame.RequestID,
			OK:        true,
			Content:   "new-connection-result",
		}); !ok {
			t.Fatal("expected conn-new request to remain pending in dispatcher")
		}

		select {
		case got := <-newResCh:
			if got.err != nil {
				t.Fatalf("conn-new dispatch err = %v, want nil", got.err)
			}
			if got.out == nil || got.out.IsError || got.out.Content != "new-connection-result" {
				t.Fatalf("conn-new dispatch outcome = %+v, want content=new-connection-result", got.out)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for conn-new dispatch result")
		}
	})

	t.Run("FailConnection racing before roundTrip stores connID fails departed and keeps replacement", func(t *testing.T) {
		oldCall := &gatedSendCall{
			connID:    "conn-old",
			enteredCh: make(chan struct{}),
			releaseCh: make(chan struct{}),
			frameCh:   make(chan machines.MachineOutboundFrame, 1),
		}
		newCall := &gatedSendCall{
			connID:    "conn-new",
			enteredCh: make(chan struct{}),
			releaseCh: make(chan struct{}),
			frameCh:   make(chan machines.MachineOutboundFrame, 1),
		}
		transport := &gatedMachineTransport{
			online: map[string]bool{machineID: true},
			byTool: map[string]*gatedSendCall{
				"tool_old": oldCall,
				"tool_new": newCall,
			},
		}
		disp := machines.NewDispatcher(transport, 5*time.Second)

		oldResCh := make(chan dispatchOutcome, 1)
		go func() {
			out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "tool_old",
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			oldResCh <- dispatchOutcome{out: out, err: err}
		}()

		newResCh := make(chan dispatchOutcome, 1)
		go func() {
			out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "tool_new",
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			newResCh <- dispatchOutcome{out: out, err: err}
		}()

		// Wait until both goroutines are inside SendToMachine (entry.connID == "" in pending map).
		select {
		case <-oldCall.enteredCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for tool_old SendToMachine")
		}
		select {
		case <-newCall.enteredCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for tool_new SendToMachine")
		}
		newFrame := <-newCall.frameCh

		// Fail conn-old BEFORE either SendToMachine returns its connID.
		disp.FailConnection(machineID, "conn-old")

		// Release both SendToMachine calls.
		close(oldCall.releaseCh)
		close(newCall.releaseCh)

		// tool_old must fail immediately with ErrMachineOffline (not wait 5s for timeout).
		select {
		case got := <-oldResCh:
			if !errors.Is(got.err, machines.ErrMachineOffline) {
				t.Fatalf("raced conn-old dispatch err = %v, want ErrMachineOffline", got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("raced conn-old dispatch hung instead of failing immediately")
		}

		// tool_new must remain pending and succeed when resolved.
		select {
		case got := <-newResCh:
			t.Fatalf("raced conn-new dispatch returned early: out=%+v err=%v", got.out, got.err)
		default:
		}

		if ok := disp.Resolve(machines.MachineInboundResult{
			RequestID: newFrame.RequestID,
			OK:        true,
			Content:   "raced-new-ok",
		}); !ok {
			t.Fatal("expected raced conn-new request to remain pending")
		}

		select {
		case got := <-newResCh:
			if got.err != nil {
				t.Fatalf("raced conn-new dispatch err = %v, want nil", got.err)
			}
			if got.out == nil || got.out.IsError || got.out.Content != "raced-new-ok" {
				t.Fatalf("raced conn-new dispatch outcome = %+v, want content=raced-new-ok", got.out)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for raced conn-new dispatch")
		}
	})

	t.Run("empty connID delegates to FailMachine", func(t *testing.T) {
		transport := &fakeMachineTransport{
			online:       map[string]bool{machineID: true},
			connIDs:      map[string]string{machineID: "conn-1"},
			holdTools:    true,
			dispatchedCh: make(chan machines.MachineOutboundFrame, 2),
		}
		disp := machines.NewDispatcher(transport, 5*time.Second)
		transport.disp = disp

		res1Ch := make(chan dispatchOutcome, 1)
		go func() {
			out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "execute",
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			res1Ch <- dispatchOutcome{out: out, err: err}
		}()
		<-transport.dispatchedCh

		transport.mu.Lock()
		transport.connIDs[machineID] = "conn-2"
		transport.mu.Unlock()

		res2Ch := make(chan dispatchOutcome, 1)
		go func() {
			out, err := disp.Dispatch(context.Background(), machines.ToolDispatchRequest{
				MachineID: machineID,
				OrgID:     orgID,
				ChatID:    chatID,
				Tool:      "execute",
				Workdir:   "/home/user/demo",
				Timeout:   5 * time.Second,
			})
			res2Ch <- dispatchOutcome{out: out, err: err}
		}()
		<-transport.dispatchedCh

		disp.FailConnection(machineID, "")

		for idx, ch := range []chan dispatchOutcome{res1Ch, res2Ch} {
			select {
			case got := <-ch:
				if !errors.Is(got.err, machines.ErrMachineOffline) {
					t.Fatalf("request %d err = %v, want ErrMachineOffline", idx+1, got.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for request %d to fail on empty connID", idx+1)
			}
		}
	})
}

func TestMachineToolsMCPCommandScopedRoutineSession(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	machineID := "machine-alice-routine"
	projectID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	cmdID := crypto.UUIDv7()
	personalSessionID := crypto.UUIDv7()
	routineSessionID := crypto.UUIDv7()
	taskID := "task-routine-project-1"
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
	// Thread is bound to personal-assistant + personalSessionID, NOT routine-runner.
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, project_id, machine_id, kagent_agent, kagent_session_id)
		 VALUES ($1, $2, $3, 'Project Thread', $4, $5, 'kagent/personal-assistant', $6)`,
		chatID, orgID, aliceID, projectID, machineID, personalSessionID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	validPayload, _ := json.Marshal(map[string]any{
		"kagent_target":       "kagent/routine-runner",
		"force_kagent_target": true,
		"kagent_session_id":   routineSessionID,
		"machine_binding": map[string]string{
			"project_id":  projectID,
			"machine_id":  machineID,
			"folder_path": folder,
		},
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, 'running', $6, $7)`,
		cmdID, orgID, aliceID, chatID, string(validPayload), "kagent:"+taskID, taskID,
	); err != nil {
		t.Fatalf("insert turn_command: %v", err)
	}

	transport := &fakeMachineTransport{
		online: map[string]bool{machineID: true},
		files: map[string][]byte{
			"notes.txt": []byte("routine project note"),
		},
	}
	disp := machines.NewDispatcher(transport, 5*time.Second)
	transport.disp = disp

	actorResolver := &staticActorResolver{actor: &machines.ActorIdentity{
		SessionID:      routineSessionID,
		AgentNamespace: "kagent",
		AgentName:      "routine-runner",
	}}
	mcpHandler := machines.NewMCPHandler(machines.MCPConfig{
		Pool:       pool,
		Resolver:   actorResolver,
		Dispatcher: disp,
	})
	mux := http.NewServeMux()
	mcpHandler.RegisterRoutes(mux)

	// 1. Running command-scoped Routine session resolves Project binding cleanly for project_status and project_read.
	text, isErr := callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_status", map[string]any{})
	if isErr || !strings.Contains(text, "Project folder available") {
		t.Fatalf("project_status for running command-scoped Routine session = (%q, err=%v), want available", text, isErr)
	}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{"path": "notes.txt"})
	if isErr || text != "routine project note" {
		t.Fatalf("project_read for running command-scoped Routine session = (%q, err=%v), want 'routine project note'", text, isErr)
	}

	// 2. Wrong Agent identity claiming the Routine's command-scoped Session fails closed.
	actorResolver.actor = &machines.ActorIdentity{
		SessionID:      routineSessionID,
		AgentNamespace: "kagent",
		AgentName:      "personal-assistant",
	}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_status", map[string]any{})
	if !isErr || !strings.Contains(text, "No active paired-Machine Project") {
		t.Fatalf("expected wrong agent to fail closed, got (%q, err=%v)", text, isErr)
	}
	actorResolver.actor = &machines.ActorIdentity{
		SessionID:      routineSessionID,
		AgentNamespace: "kagent",
		AgentName:      "routine-runner",
	}

	// 3. Immutable machine_binding check is preserved on write tools for command-scoped sessions.
	writeArgs := map[string]any{"path": "out.txt", "content": "hello"}
	recordExactApproval(t, ctx, pool, chatID, projectID, machineID, folder, taskID, "project_write", writeArgs)

	tamperedPayload, _ := json.Marshal(map[string]any{
		"kagent_target":       "kagent/routine-runner",
		"force_kagent_target": true,
		"kagent_session_id":   routineSessionID,
		"machine_binding": map[string]string{
			"project_id":  projectID,
			"machine_id":  machineID,
			"folder_path": "/home/user/workspace/other",
		},
	})
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = $2::jsonb WHERE id = $1`, cmdID, string(tamperedPayload)); err != nil {
		t.Fatalf("tamper machine_binding: %v", err)
	}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", writeArgs)
	if !isErr || !strings.Contains(text, "approval_required") {
		t.Fatalf("expected tampered machine_binding to fail closed on project_write, got (%q, err=%v)", text, isErr)
	}

	// Restore valid immutable machine_binding -> approved project_write succeeds.
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = $2::jsonb WHERE id = $1`, cmdID, string(validPayload)); err != nil {
		t.Fatalf("restore machine_binding: %v", err)
	}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", writeArgs)
	if isErr {
		t.Fatalf("expected approved project_write with valid machine_binding to succeed, got %q", text)
	}

	// 4. Without force_kagent_target = true, command-scoped fallback does NOT match.
	unforcedPayload, _ := json.Marshal(map[string]any{
		"kagent_target":       "kagent/routine-runner",
		"force_kagent_target": false,
		"kagent_session_id":   routineSessionID,
	})
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = $2::jsonb WHERE id = $1`, cmdID, string(unforcedPayload)); err != nil {
		t.Fatalf("clear force_kagent_target: %v", err)
	}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_status", map[string]any{})
	if !isErr || !strings.Contains(text, "No active paired-Machine Project") {
		t.Fatalf("expected force_kagent_target=false to fail closed, got (%q, err=%v)", text, isErr)
	}

	// 5. Once the command is no longer running (completed), Routine session MUST fail closed!
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET payload = $2::jsonb, status = 'completed', finished_at = now() WHERE id = $1`, cmdID, string(validPayload)); err != nil {
		t.Fatalf("complete turn_command: %v", err)
	}
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_status", map[string]any{})
	if !isErr || !strings.Contains(text, "No active paired-Machine Project") {
		t.Fatalf("expected completed command-scoped Routine session to fail closed, got (%q, err=%v)", text, isErr)
	}
}

func TestMCPToolsResolveAdmittedCommandProjectOverChatProject(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	machineID := "workstation-admitted"
	projectA := crypto.UUIDv7()
	projectB := crypto.UUIDv7()
	folderA := "/home/user/workspace/project-a"
	folderB := "/home/user/workspace/project-b"
	chatID := crypto.UUIDv7()
	sessionID := crypto.UUIDv7()
	cmdID := crypto.UUIDv7()
	taskID := "task-admitted-override"

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("exec %q: %v", sql, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Admitted Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', 'x', 'member')`, userID, orgID)
	mustExec(`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'WORKSTATION-A')`, machineID, orgID, userID)
	mustExec(`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'Project A', $4, $5)`, projectA, orgID, userID, folderA, machineID)
	mustExec(`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'Project B', $4, $5)`, projectB, orgID, userID, folderB, machineID)
	// Chat row still points at Project A while the active admitted command is bound to Project B.
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, project_id, kagent_agent, kagent_session_id) VALUES ($1, $2, $3, 'Override Chat', $4, 'kagent/guild-managed', $5)`,
		chatID, orgID, userID, projectA, sessionID)

	payloadB, _ := json.Marshal(map[string]any{
		"kagent_target": "kagent/guild-managed",
		"project_id":    projectB,
		"machine_binding": map[string]string{
			"project_id":  projectB,
			"machine_id":  machineID,
			"folder_path": folderB,
		},
	})
	mustExec(`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
		VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, 'running', $6, $7)`,
		cmdID, orgID, userID, chatID, string(payloadB), "kagent:"+taskID, taskID)

	dispatchedCh := make(chan machines.MachineOutboundFrame, 8)
	transport := &fakeMachineTransport{
		online:       map[string]bool{machineID: true},
		files:        map[string][]byte{"readme.txt": []byte("from project B")},
		dispatchedCh: dispatchedCh,
	}
	disp := machines.NewDispatcher(transport, 5*time.Second)
	transport.disp = disp

	actorResolver := &staticActorResolver{
		actor: &machines.ActorIdentity{
			SessionID:      sessionID,
			AgentNamespace: "kagent",
			AgentName:      "guild-managed",
		},
	}
	mcpHandler := machines.NewMCPHandler(machines.MCPConfig{
		Pool:            pool,
		Resolver:        actorResolver,
		Dispatcher:      disp,
		AllowShellTools: true,
	})
	mux := http.NewServeMux()
	mcpHandler.RegisterRoutes(mux)

	// 1. project_read must target Project B (admitted binding), NOT chats.project_id (Project A).
	text, isErr := callMCPTool(t, mux, "/api/v1/internal/machine-tools", "project_read", map[string]any{"path": "readme.txt"})
	if isErr || !strings.Contains(text, "from project B") {
		t.Fatalf("expected project_read on admitted Project B to succeed, got (%q, err=%v)", text, isErr)
	}
	f1 := <-dispatchedCh
	if f1.Workdir != folderB {
		t.Fatalf("expected project_read workdir=%q (admitted Project B), got %q", folderB, f1.Workdir)
	}

	// 2. project_write with exact approval for Project B must also target Project B and pass write_bound.
	writeArgs := map[string]any{"path": "notes.txt", "content": "written to B"}
	recordExactApproval(t, ctx, pool, chatID, projectB, machineID, folderB, taskID, "project_write", writeArgs)
	text, isErr = callMCPTool(t, mux, "/api/v1/internal/machine-tools-write", "project_write", writeArgs)
	if isErr {
		t.Fatalf("expected project_write on admitted Project B to succeed, got %q", text)
	}
	f2 := <-dispatchedCh
	if f2.Workdir != folderB {
		t.Fatalf("expected project_write workdir=%q (admitted Project B), got %q", folderB, f2.Workdir)
	}
}
