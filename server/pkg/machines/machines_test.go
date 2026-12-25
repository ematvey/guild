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

	// Projects are decoupled from machines: legacy projects.machine_id rows must
	// not block deauthorization, and the project row must remain intact.
	projID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'demo', '/home/user/demo', 'm-1')`,
		projID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	rec = doReq(http.MethodDelete, "/api/v1/machines/m-1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting machine even with legacy project machine_id, got %d: %s", rec.Code, rec.Body.String())
	}
	var projExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE id = $1)`, projID).Scan(&projExists); err != nil || !projExists {
		t.Fatalf("expected project %s to remain intact after machine deauthorize (exists=%v err=%v)", projID, projExists, err)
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

