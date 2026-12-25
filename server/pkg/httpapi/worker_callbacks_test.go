package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/push"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

type noopAppInvoker struct{}

func (noopAppInvoker) CheckReach(_ context.Context, _ apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	cls := apps.ClassRead
	if strings.Contains(tool, "write") {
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

func (noopAppInvoker) Invoke(_ context.Context, _ apps.Viewer, _, _ string, _ map[string]any) (*apps.ToolCallResult, error) {
	return &apps.ToolCallResult{OK: true, Content: `{}`}, nil
}

func TestSeedRuntimeDefaultsWithoutSandboxImage(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'No Sandbox Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}

	cfg := &config.Config{
		DevMode:      true,
		OrgName:      "No Sandbox Org",
		SandboxImage: "",
		Substrate:    config.SubstrateConfig{DefaultModelRoute: "default-model"},
	}
	app := NewApp(cfg, BuildInfo{}, pool, s3.NewMemoryStore(), make([]byte, 32), logger)
	defer app.Close(context.Background())

	app.seedRuntimeDefaults(ctx)

	// Built-in general harness must exist with empty image_ref and default org Profile must be seeded.
	h, err := app.RuntimeStore.GetHarnessBySlug(ctx, orgID, "general")
	if err != nil || h == nil {
		t.Fatalf("expected seeded general harness without SandboxImage, got h=%v err=%v", h, err)
	}
	if !h.Builtin || !h.Enabled || h.ImageRef != "" {
		t.Fatalf("unexpected general harness: %+v", h)
	}
	defProf, err := app.RuntimeStore.GetDefaultThreadProfile(ctx, orgID)
	if err != nil || defProf == nil || defProf.HarnessID != h.ID {
		t.Fatalf("expected default org profile linked to general harness, got prof=%+v err=%v", defProf, err)
	}

	// Control Center profile creation omitting harness_id must succeed.
	createdProf, err := app.RuntimeStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgID,
		Slug:            "custom-profile",
		Label:           "Custom Profile",
		ModelRoute:      "default-model",
		AvailableInWork: true,
	})
	if err != nil || createdProf == nil || createdProf.HarnessID != h.ID {
		t.Fatalf("expected UpsertProfile omitting harness_id to succeed, got prof=%+v err=%v", createdProf, err)
	}

	// If an existing general harness already has an image_ref, restarting with SandboxImage="" preserves it.
	pinned := "registry.example.com/guild/sandbox@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := pool.Exec(ctx, `UPDATE harnesses SET image_ref = $2 WHERE id = $1::uuid`, h.ID, pinned); err != nil {
		t.Fatalf("update image_ref: %v", err)
	}
	app.seedRuntimeDefaults(ctx)
	h2, err := app.RuntimeStore.GetHarnessBySlug(ctx, orgID, "general")
	if err != nil || h2 == nil || h2.ImageRef != pinned {
		t.Fatalf("expected existing image_ref %q to be preserved, got h2=%+v err=%v", pinned, h2, err)
	}
}

func TestWorkerCallbacksParityPolicyAndDispatch(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Callback Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'alice@example.com', 'Alice Example', '', 'admin')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	masterKey := make([]byte, 32)
	authStore := auth.NewStore(pool)
	rtStore := runtime.NewStore(pool)
	accessStore := access.NewStore(pool)
	appsStore := apps.NewStore(pool)
	appsSvc := apps.NewService(appsStore, accessStore, noopAppInvoker{}, "cb-test-secret")
	skillsSvc := skills.NewService(skills.NewStore(pool), s3.NewMemoryStore())
	projectsStore := projects.NewStore(pool)

	harnessID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, NULL, 'general', 'General', '', true, true)`,
		harnessID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}
	prof, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "default", Label: "Default", HarnessID: harnessID,
		MCPPolicy: runtime.MCPPolicy{Mode: "all"}, AvailableInWork: true, IsDefaultThread: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}

	// Create an app with always_ask=true and read_only=true functions.
	appRow, err := appsStore.Publish(ctx, apps.PublishInput{
		OrgID:       orgID,
		OwnerUserID: userID,
		Role:        "admin",
		Name:        "Ops App",
		Description: "Callback test app",
		HTML:        "<!doctype html><html><body>Ops</body></html>",
		Functions: []apps.AppFunction{
			{Name: "read_only", Integration: "ops", Tool: "list"},
			{Name: "confirm_write", Integration: "ops", Tool: "write_confirm_item"},
		},
	})
	if err != nil {
		t.Fatalf("publish app: %v", err)
	}

	// Fake personal MCP server advertising two tools.
	var personalCalls atomic.Int32
	personalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		var result any
		switch rpc.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcp.ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = map[string]any{"tools": []mcp.Tool{
				{Name: "allowed_tool", Description: "Allowed"},
				{Name: "blocked_tool", Description: "Blocked"},
			}}
		case "tools/call":
			personalCalls.Add(1)
			result = map[string]any{"content": []mcp.ContentBlock{{Type: "text", Text: "ok:" + rpc.Params.Name}}}
		}
		WriteJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}))
	defer personalSrv.Close()
	mcpStore := mcp.NewStore(pool, masterKey)
	if _, err := mcpStore.Create(ctx, orgID, userID, "personal-srv", personalSrv.URL, nil, true, nil); err != nil {
		t.Fatalf("create personal mcp: %v", err)
	}
	mcpPolicy := mcp.URLPolicy{AllowPrivate: true}
	mcpAgg := mcp.NewAggregator(mcpStore, mcp.NewClient(mcpPolicy), mcpPolicy, nil)

	// Fake Restate ingress to capture awakeable resolutions from MachineDispatchPath.
	var resolvedAwakeables sync.Map
	restateIngress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var res agentloop.ToolResult
		_ = json.NewDecoder(r.Body).Decode(&res)
		resolvedAwakeables.Store(r.URL.Path, res)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer restateIngress.Close()

	// Setup project & machine for machine callback tests.
	machineID := "mach-cb-1"
	projectID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'DevBox')`, machineID, orgID, userID); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO machine_roots (org_id, user_id, machine_id, label, folder) VALUES ($1, $2, $3, 'Repo', '/repo')`, orgID, userID, machineID); err != nil {
		t.Fatalf("insert machine root: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'Repo', '/repo', $4)`, projectID, orgID, userID, machineID); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	disp := machines.NewDispatcher(nil, 5*time.Second)
	execPolicy, err := machines.LoadExecPolicy("../../assets/exec_policy_base.rules", nil)
	if err != nil {
		t.Fatalf("LoadExecPolicy: %v", err)
	}
	machineTools := machines.NewToolHandler(machines.ToolHandlerConfig{
		Pool:       pool,
		Dispatcher: disp,
		Policy:     execPolicy,
	})
	guildTools := mcptools.NewHandler(mcptools.Deps{Apps: appsSvc, Skills: skillsSvc})
	dispatchWG := &sync.WaitGroup{}

	const key = "internal-test-key"
	mux := http.NewServeMux()
	registerWorkerCallbacks(
		mux, key, restateexec.NewIngressClient(restateIngress.URL), pool,
		authStore, rtStore, machineTools, guildTools,
		push.NewNotifier(nil, nil, nil), logger, skillsSvc, projectsStore, mcpAgg,
		2*time.Second, dispatchWG, nil,
	)

	insertTurn := func(admitted restateexec.SubmitRequest, withProject bool) restateexec.SubmitRequest {
		t.Helper()
		chatID := crypto.UUIDv7()
		turnID := crypto.UUIDv7()
		admitted.OrgID = orgID
		admitted.UserID = userID
		admitted.ChatID = chatID
		admitted.MessageID = turnID
		rawReq, _ := json.Marshal(admitted)
		var projArg any
		payloadJSON := `{}`
		if withProject {
			projArg = projectID
			b, _ := json.Marshal(map[string]any{
				"machine_binding": map[string]any{
					"project_id":  projectID,
					"machine_id":  machineID,
					"folder_path": "/repo",
				},
			})
			payloadJSON = string(b)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO chats (id, org_id, user_id, profile_id, project_id) VALUES ($1, $2, $3, $4, $5)`,
			chatID, orgID, userID, prof.ID, projArg); err != nil {
			t.Fatalf("insert chat: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands (id, org_id, user_id, chat_id, profile_id, request, payload, status, invocation_id, runtime_run_id)
			 VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, 'running', 'inv_test', $8)`,
			turnID, orgID, userID, chatID, prof.ID, string(rawReq), payloadJSON, turnID,
		); err != nil {
			t.Fatalf("insert turn_command: %v", err)
		}
		return restateexec.SubmitRequest{OrgID: orgID, UserID: userID, ChatID: chatID, MessageID: turnID}
	}

	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Internal-Key", key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. GuildToolApprovalPath returns {"required": bool, "always_ask": bool}.
	turn1 := insertTurn(restateexec.SubmitRequest{}, true)
	argsConfirm, _ := json.Marshal(map[string]any{"app_id": appRow.ID, "function": "confirm_write"})
	rec := postJSON(restateexec.GuildToolApprovalPath, restateexec.GuildToolRequest{
		Turn: turn1, Call: agentloop.ToolCall{Name: "app_call_function", Arguments: string(argsConfirm)},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("GuildToolApprovalPath confirm_write: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var approvalResp map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &approvalResp); err != nil {
		t.Fatalf("decode approvalResp: %v", err)
	}
	if !approvalResp["required"] || !approvalResp["always_ask"] {
		t.Fatalf("expected required=true always_ask=true, got %+v", approvalResp)
	}

	argsRead, _ := json.Marshal(map[string]any{"app_id": appRow.ID, "function": "read_only"})
	rec = postJSON(restateexec.GuildToolApprovalPath, restateexec.GuildToolRequest{
		Turn: turn1, Call: agentloop.ToolCall{Name: "app_call_function", Arguments: string(argsRead)},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("GuildToolApprovalPath read_only: status=%d body=%s", rec.Code, rec.Body.String())
	}
	approvalResp = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &approvalResp)
	if approvalResp["required"] || approvalResp["always_ask"] {
		t.Fatalf("expected required=false always_ask=false, got %+v", approvalResp)
	}

	// 2. PromptSectionsPath omits machine instructions when DisableMachineTools=true.
	noMachTurn := insertTurn(restateexec.SubmitRequest{
		ChildToolPolicy: &agentloop.ToolPolicy{DisableMachineTools: true},
	}, true)
	rec = postJSON(restateexec.PromptSectionsPath, noMachTurn)
	if rec.Code != http.StatusOK {
		t.Fatalf("PromptSectionsPath: status=%d", rec.Code)
	}
	var sections agentloop.PromptSections
	_ = json.Unmarshal(rec.Body.Bytes(), &sections)
	if strings.Contains(sections.MachineInstructions, "## Paired Machines") {
		t.Fatalf("expected paired machines section omitted when includeMachine=false; got %q", sections.MachineInstructions)
	}

	// 3. Composed ParentToolPolicy + ChildToolPolicy enforced across GuildTools, GuildTool, GuildToolApproval, MachineTools, MachineDispatch, PersonalMCP.
	restrictedTurn := insertTurn(restateexec.SubmitRequest{
		ParentToolPolicy: &agentloop.ToolPolicy{
			ToolDenylist: []string{"guild-tools:app_call_function", "guild-machine-write:machine_write", "personal-srv:blocked_tool"},
		},
		ChildToolPolicy: &agentloop.ToolPolicy{
			ToolDenylist: []string{"guild-tools:thread_search"},
		},
	}, true)

	// GuildToolsPath filters denied tools from both ParentToolPolicy and ChildToolPolicy.
	rec = postJSON(restateexec.GuildToolsPath, restrictedTurn)
	if rec.Code != http.StatusOK {
		t.Fatalf("GuildToolsPath: %d", rec.Code)
	}
	var gTools []agentloop.ToolDef
	_ = json.Unmarshal(rec.Body.Bytes(), &gTools)
	for _, d := range gTools {
		if d.Name == "app_call_function" || d.Name == "thread_search" {
			t.Fatalf("expected %q filtered by composed ParentToolPolicy+ChildToolPolicy", d.Name)
		}
	}

	// GuildToolPath rejects denied tool with policy error result.
	rec = postJSON(restateexec.GuildToolPath, restateexec.GuildToolRequest{
		Turn: restrictedTurn, Call: agentloop.ToolCall{Name: "thread_search", Arguments: `{"query":"x"}`},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("GuildToolPath: %d", rec.Code)
	}
	var gtRes agentloop.ToolResult
	_ = json.Unmarshal(rec.Body.Bytes(), &gtRes)
	if !gtRes.IsError || !strings.Contains(gtRes.Content, "disabled by profile policy") {
		t.Fatalf("expected policy error for denied guild tool, got %+v", gtRes)
	}

	// GuildToolApprovalPath rejects denied app_call_function with 422.
	rec = postJSON(restateexec.GuildToolApprovalPath, restateexec.GuildToolRequest{
		Turn: restrictedTurn, Call: agentloop.ToolCall{Name: "app_call_function", Arguments: string(argsConfirm)},
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for denied GuildToolApprovalPath, got %d", rec.Code)
	}

	// MachineToolsPath exposes only dynamic machine_* tools, filtering denied machine_write while keeping machine_read.
	rec = postJSON(restateexec.MachineToolsPath, restrictedTurn)
	if rec.Code != http.StatusOK {
		t.Fatalf("MachineToolsPath: %d", rec.Code)
	}
	var mTools []agentloop.ToolDef
	_ = json.Unmarshal(rec.Body.Bytes(), &mTools)
	var sawRead, sawWrite bool
	for _, d := range mTools {
		if strings.HasPrefix(d.Name, "project_") {
			t.Fatalf("unexpected legacy project_* tool exposed: %q", d.Name)
		}
		if d.Name == "machine_read" {
			sawRead = true
		}
		if d.Name == "machine_write" {
			sawWrite = true
		}
	}
	if !sawRead || sawWrite {
		t.Fatalf("expected machine_read allowed and machine_write filtered, sawRead=%v sawWrite=%v", sawRead, sawWrite)
	}

	// MachineDispatchPath: denied write tool gets 403; legacy project_* tool gets 403; write tool without receipt gets 400; read tool without receipt gets 202 and resolves awakeable via dispatchWG.
	rec = postJSON(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: restrictedTurn, Call: agentloop.ToolCall{Name: "machine_write", Arguments: `{"root_id":"018f2c4e-0000-7000-8000-000000000001","path":"a.txt","content":"x"}`},
		AwakeableID: "prom_write_denied", ApprovalEventID: crypto.UUIDv7(),
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for denied machine_write dispatch, got %d", rec.Code)
	}
	rec = postJSON(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: turn1, Call: agentloop.ToolCall{Name: "project_read", Arguments: `{"path":"a.txt"}`},
		AwakeableID: "prom_legacy_denied", ApprovalEventID: "",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for legacy project_read dispatch, got %d", rec.Code)
	}
	rec = postJSON(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: turn1, Call: agentloop.ToolCall{Name: "machine_write", Arguments: `{"root_id":"018f2c4e-0000-7000-8000-000000000001","path":"a.txt","content":"x"}`},
		AwakeableID: "prom_write_no_receipt", ApprovalEventID: "",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for machine_write without ApprovalEventID, got %d", rec.Code)
	}
	// Non-allowlisted machine_exec without receipt still gets 400.
	rec = postJSON(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: turn1, Call: agentloop.ToolCall{Name: "machine_exec", Arguments: `{"root_id":"018f2c4e-0000-7000-8000-000000000001","command":"rm -rf /tmp/example"}`},
		AwakeableID: "prom_exec_disallowed_no_receipt", ApprovalEventID: "",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-allowlisted machine_exec without ApprovalEventID, got %d", rec.Code)
	}
	// Policy-allowlisted machine_exec without receipt gets 202 and resolves awakeable.
	rec = postJSON(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: turn1, Call: agentloop.ToolCall{Name: "machine_exec", Arguments: `{"root_id":"018f2c4e-0000-7000-8000-000000000001","command":"git status"}`},
		AwakeableID: "prom_exec_allowed_no_receipt", ApprovalEventID: "",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for policy-allowlisted machine_exec without ApprovalEventID, got %d", rec.Code)
	}
	rec = postJSON(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: restrictedTurn, Call: agentloop.ToolCall{Name: "machine_list", Arguments: `{}`},
		AwakeableID: "prom_read_no_receipt", ApprovalEventID: "",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for machine_list without ApprovalEventID, got %d", rec.Code)
	}
	dispatchWG.Wait()
	if _, ok := resolvedAwakeables.Load("/restate/awakeables/prom_read_no_receipt/resolve"); !ok {
		t.Fatal("expected dispatchWG.Wait() to complete after resolving machine awakeable")
	}
	if _, ok := resolvedAwakeables.Load("/restate/awakeables/prom_exec_allowed_no_receipt/resolve"); !ok {
		t.Fatal("expected policy-allowlisted machine_exec awakeable to resolve without receipt")
	}

	// PersonalMCPPath filters tools/list and blocks tools/call according to composed policy.
	postPersonal := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, restateexec.PersonalMCPPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Internal-Key", key)
		req.Header.Set("X-Guild-Org-ID", restrictedTurn.OrgID)
		req.Header.Set("X-Guild-User-ID", restrictedTurn.UserID)
		req.Header.Set("X-Guild-Chat-ID", restrictedTurn.ChatID)
		req.Header.Set("X-Guild-Run-ID", restrictedTurn.MessageID)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	listRec := postPersonal(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if listRec.Code != http.StatusOK {
		t.Fatalf("PersonalMCP tools/list: %d %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "blocked_tool") || !strings.Contains(listRec.Body.String(), "allowed_tool") {
		t.Fatalf("expected allowed_tool present and blocked_tool filtered, got %s", listRec.Body.String())
	}
	callBlocked := postPersonal(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"personal-srv__blocked_tool","arguments":{}}}`)
	if callBlocked.Code != http.StatusOK || !strings.Contains(callBlocked.Body.String(), "not permitted") {
		t.Fatalf("expected blocked personal tool to be rejected, got %d %s", callBlocked.Code, callBlocked.Body.String())
	}
	if personalCalls.Load() != 0 {
		t.Fatalf("expected blocked personal tool never to hit upstream, calls=%d", personalCalls.Load())
	}

	// 4. Bot/workload principal sets ActorIdentity.Role="bot" (cannot publish org skills as admin even if backing user is admin).
	botTurn := insertTurn(restateexec.SubmitRequest{
		Principal: &runtime.PrincipalInfo{OrgID: orgID, UserID: userID, PrincipalKind: "workload", IsBot: true, Role: "admin"},
	}, false)
	publishRes := postJSON(restateexec.GuildToolPath, restateexec.GuildToolRequest{
		Turn: botTurn,
		Call: agentloop.ToolCall{
			Name:      "publish_skill",
			Arguments: `{"slug":"bot-skill","description":"desc","content":"body","scope":"org"}`,
		},
	})
	if publishRes.Code != http.StatusOK {
		t.Fatalf("publish_skill bot turn: %d", publishRes.Code)
	}
	var pubOut agentloop.ToolResult
	_ = json.Unmarshal(publishRes.Body.Bytes(), &pubOut)
	if !pubOut.IsError {
		t.Fatalf("expected bot principal not to inherit admin role for org-scoped publish_skill, got %+v", pubOut)
	}
}

func TestWorkerCallbacks_CloudProjectSpaceResolutionAndNoMachineBinding(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Cloud Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'admin')`, userID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'h', 'H', 'example.com/h:1')`, harnessID, orgID); err != nil {
		t.Fatalf("insert harness: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profiles (id, org_id, slug, label, harness_id, model_route) VALUES ($1, $2, 'p', 'P', $3, 'default')`, profileID, orgID, harnessID); err != nil {
		t.Fatalf("insert profile: %v", err)
	}

	spaceStore := spaces.NewStore(pool)
	spaceSvc := spaces.NewService(spaceStore, s3.NewMemoryStore(), spaces.NewConverter("", nil))
	viewer := spaces.Viewer{OrgID: orgID, UserID: userID, Email: "alice@example.com", Role: "admin"}

	linkedSpace, err := spaceSvc.CreateSpace(ctx, viewer, "Cloud Launch Docs", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace linked: %v", err)
	}
	trueVal := true
	if _, err := spaceSvc.UpdateSpace(ctx, viewer, linkedSpace.ID, spaces.UpdateSpaceInput{
		AgentWritable: &trueVal,
	}); err != nil {
		t.Fatalf("UpdateSpace linked: %v", err)
	}
	projSpaceID := linkedSpace.ID

	projectsStore := projects.NewStore(pool)
	cloudProj, err := projectsStore.CreateWithOptions(ctx, orgID, userID, projects.CreateOptions{
		Name:     "Cloud Launch",
		SpaceIDs: []string{projSpaceID},
		IsAdmin:  true,
	})
	if err != nil {
		t.Fatalf("Create cloud project: %v", err)
	}
	if cloudProj.SpaceID != nil {
		t.Fatalf("expected nil legacy space_id on cloud project")
	}

	threadsStore := threads.NewStore(pool, nil)
	chatRow, err := threadsStore.CreateChat(ctx, orgID, userID, nil, &cloudProj.ID)
	if err != nil {
		t.Fatalf("CreateChat for cloud project: %v", err)
	}
	if chatRow.MachineID != nil && *chatRow.MachineID != "" {
		t.Fatalf("expected nil/empty chat machine_id for cloud project, got %v", *chatRow.MachineID)
	}

	// Create another standalone Space and tag it via space_refs.
	onDemandSpace, err := spaceSvc.CreateSpace(ctx, viewer, "Archive Notes", "Reference notes", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	taggedDoc, err := spaceSvc.CreateMarkdownDocument(ctx, viewer, onDemandSpace.ID, spaces.CreateMarkdownInput{
		Title:   "Tagged Spec",
		Content: "# Tagged Spec\n\nOrbital telemetry cadence is 250ms.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument tagged: %v", err)
	}
	projDoc, err := spaceSvc.CreateMarkdownDocument(ctx, viewer, projSpaceID, spaces.CreateMarkdownInput{
		Title:   "Project Plan",
		Content: "# Project Plan\n\nOrbital telemetry rollout starts Monday.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument project: %v", err)
	}

	// Admit & set running via restateexec.PGStore to verify cloud project produces NO machine_binding.
	pgStore := restateexec.NewPGStore(pool)
	pgStore.Threads = threadsStore
	pgStore.Runtime = runtime.NewStore(pool)
	turnID := crypto.UUIDv7()
	submitReq := restateexec.SubmitRequest{
		MessageID: turnID,
		OrgID:     orgID,
		UserID:    userID,
		ChatID:    chatRow.ID,
		Text:      "Check orbital telemetry plan",
		ProjectID: &cloudProj.ID,
		SpaceRefs: []restateexec.SpaceRef{{Kind: "space", ID: onDemandSpace.ID, Label: "Archive Notes"}},
	}
	if _, _, err := pgStore.AdmitAndStart(ctx, submitReq, "inv_cloud_1"); err != nil {
		t.Fatalf("AdmitAndStart cloud project turn: %v", err)
	}
	var hasMachineBinding bool
	if err := pool.QueryRow(ctx, `SELECT payload ? 'machine_binding' FROM turn_commands WHERE id = $1::uuid`, turnID).Scan(&hasMachineBinding); err != nil {
		t.Fatalf("check machine_binding: %v", err)
	}
	if hasMachineBinding {
		t.Fatal("cloud-only project MUST NOT produce a machine_binding on turn_commands")
	}

	users := auth.NewStore(pool)
	profiles := runtime.NewStore(pool)
	skillsSvc := skills.NewService(skills.NewStore(pool), s3.NewMemoryStore())
	machineTools := machines.NewToolHandler(machines.ToolHandlerConfig{Pool: pool})
	guildTools := mcptools.NewHandler(mcptools.Deps{Spaces: spaceSvc, Projects: projectsStore})
	notifier := push.NewNotifier(push.NewStore(pool), nil, nil)

	mux := http.NewServeMux()
	const key = "cloud-secret"
	registerWorkerCallbacks(mux, key, nil, pool, users, profiles, machineTools, guildTools, notifier, logger, skillsSvc, projectsStore, nil, time.Second, nil, nil)

	postJSON := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Internal-Key", key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. PromptSections includes the Project workspace Space + tagged Space and never calls machineReader.
	rec := postJSON(restateexec.PromptSectionsPath, submitReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PromptSectionsPath: %d %s", rec.Code, rec.Body.String())
	}
	var sections agentloop.PromptSections
	if err := json.Unmarshal(rec.Body.Bytes(), &sections); err != nil {
		t.Fatalf("decode sections: %v", err)
	}
	for _, want := range []string{projSpaceID, "Cloud Launch Docs", "[linked to project]", "(editable)", onDemandSpace.ID, "Archive Notes"} {
		if !strings.Contains(sections.SpacesCatalog, want) {
			t.Fatalf("SpacesCatalog missing %q:\n%s", want, sections.SpacesCatalog)
		}
	}

	// 2. MachineToolsPath returns empty slice cleanly for a cloud-only project.
	rec = postJSON(restateexec.MachineToolsPath, submitReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("MachineToolsPath: %d %s", rec.Code, rec.Body.String())
	}
	var mTools []agentloop.ToolDef
	_ = json.Unmarshal(rec.Body.Bytes(), &mTools)
	if len(mTools) != 0 {
		t.Fatalf("expected 0 machine tools for cloud-only project, got %+v", mTools)
	}

	// 3. GuildToolPath spaces_search (unscoped) automatically finds BOTH the Project workspace doc and the @-tagged Space doc.
	rec = postJSON(restateexec.GuildToolPath, restateexec.GuildToolRequest{
		Turn: submitReq,
		Call: agentloop.ToolCall{
			Name:      "spaces_search",
			Arguments: `{"query":"orbital telemetry"}`,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("GuildToolPath spaces_search: %d %s", rec.Code, rec.Body.String())
	}
	var searchRes agentloop.ToolResult
	if err := json.Unmarshal(rec.Body.Bytes(), &searchRes); err != nil {
		t.Fatalf("decode spaces_search result: %v", err)
	}
	if searchRes.IsError {
		t.Fatalf("spaces_search returned error: %s", searchRes.Content)
	}
	if !strings.Contains(searchRes.Content, projDoc.ID) || !strings.Contains(searchRes.Content, taggedDoc.ID) {
		t.Fatalf("expected both project doc (%s) and tagged doc (%s) in search results, got: %s", projDoc.ID, taggedDoc.ID, searchRes.Content)
	}
}
