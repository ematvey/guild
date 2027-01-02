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
	"guild.dev/server/pkg/acp"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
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
	if _, err := pool.Exec(ctx, `INSERT INTO projects (id, org_id, user_id, name) VALUES ($1, $2, $3, 'Repo')`, projectID, orgID, userID); err != nil {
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
	if cloudProj.LinkedSpaceCount != 1 {
		t.Fatalf("expected one linked space on cloud project, got %d", cloudProj.LinkedSpaceCount)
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

func TestExternalHarnessMCPToken_MintVerifyAndGuildToolsResolver(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'HMCP Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'alice@example.com', 'Alice Example', '', 'admin')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, $2, 'claude', 'Claude', '', false, true)`,
		harnessID, orgID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}
	rtStore := runtime.NewStore(pool)
	falseVal := false
	prof, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgID,
		Slug:            "coder",
		Label:           "Coder Agent",
		HarnessID:       harnessID,
		ModelRoute:      "default",
		AvailableInWork: true,
		MCPPolicy: runtime.MCPPolicy{
			Mode:              "all",
			IncludeSpaceTools: &falseVal,
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, profile_id, title) VALUES ($1, $2, $3, $4, 'Custom Chat Title')`,
		chatID, orgID, userID, prof.ID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	const secret = "test-internal-hmcp-secret"
	tok, err := mintExternalHarnessMCPToken(secret, orgID, userID, chatID, prof.ID, 30*time.Minute)
	if err != nil {
		t.Fatalf("mintExternalHarnessMCPToken: %v", err)
	}
	if !strings.HasPrefix(tok, "guild-hmcp.") {
		t.Fatalf("expected guild-hmcp. prefix, got %q", tok)
	}
	claims, ok := verifyExternalHarnessMCPToken(secret, "Bearer "+tok)
	if !ok {
		t.Fatal("expected valid token to verify")
	}
	if claims.OrgID != orgID || claims.UserID != userID || claims.ChatID != chatID || claims.ProfileID != prof.ID {
		t.Fatalf("unexpected claims: %+v", claims)
	}
	if _, ok := verifyExternalHarnessMCPToken("wrong-secret", "Bearer "+tok); ok {
		t.Fatal("expected wrong secret to fail verification")
	}
	if _, ok := verifyExternalHarnessMCPToken(secret, "Bearer "+tok+"tampered"); ok {
		t.Fatal("expected tampered token to fail verification")
	}
	// Verify ACP MCPServerConfig JSON matches McpServerHttp schema headers: [{name, value}].
	cfgJSON, err := json.Marshal(acp.MCPServerConfig{
		Name:    "guild",
		Type:    "http",
		URL:     "https://guild.example.com/api/v1/internal/guild-tools",
		Headers: []acp.HTTPHeader{{Name: "Authorization", Value: "Bearer " + tok}},
	})
	if err != nil {
		t.Fatalf("marshal MCPServerConfig: %v", err)
	}
	if !strings.Contains(string(cfgJSON), `"headers":[{"name":"Authorization","value":"Bearer guild-hmcp.`) {
		t.Fatalf("unexpected MCPServerConfig JSON: %s", string(cfgJSON))
	}

	// Verify /api/v1/internal/guild-tools resolves HMAC token without Substrate.
	cfg := &config.Config{
		DevMode:     true,
		APIURL:      "https://guild.example.com",
		InternalKey: secret,
	}
	app := NewApp(cfg, BuildInfo{}, pool, s3.NewMemoryStore(), make([]byte, 32), logger)
	defer app.Close(context.Background())

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	app.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("guild-tools tools/list status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// Space tools were disabled by profile MCPPolicy; ensure spaces_search is excluded while other guild tools work.
	if strings.Contains(body, `"spaces_search"`) {
		t.Fatalf("expected spaces_search disabled by profile MCPPolicy, got %s", body)
	}
	if !strings.Contains(body, `"tools"`) {
		t.Fatalf("expected tools/list result, got %s", body)
	}
}

func TestExternalHarnessHeadlessAutoApproveAndMachineSelection(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	headlessChatID := crypto.UUIDv7()
	interactiveChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Harness Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'alice@example.com', 'Alice Example', '', 'admin')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, internal) VALUES ($1, $2, $3, true)`,
		headlessChatID, orgID, userID,
	); err != nil {
		t.Fatalf("insert headless chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, internal) VALUES ($1, $2, $3, false)`,
		interactiveChatID, orgID, userID,
	); err != nil {
		t.Fatalf("insert interactive chat: %v", err)
	}

	// Verify isHeadlessExternalRun helper.
	if !isHeadlessExternalRun(ctx, pool, restateexec.ExternalHarnessRequest{ChatID: interactiveChatID, Metadata: map[string]string{"internal": "true"}}) {
		t.Fatal("expected internal=true metadata to be headless")
	}
	for _, src := range []string{
		"channel", "channel_mention", "channel_subscription", "channel_task",
		"task_comment", "task_swarm", "task_swarm_lead", "swarm_worker",
		"coordinator_feedback", "task_coordinator_feedback", "routine", "headless_run",
	} {
		if !isHeadlessExternalRun(ctx, pool, restateexec.ExternalHarnessRequest{ChatID: interactiveChatID, Metadata: map[string]string{"source": src}}) {
			t.Fatalf("expected source=%q to be headless", src)
		}
	}
	if !isHeadlessExternalRun(ctx, pool, restateexec.ExternalHarnessRequest{ChatID: headlessChatID}) {
		t.Fatal("expected chats.internal=true to be headless")
	}
	if isHeadlessExternalRun(ctx, pool, restateexec.ExternalHarnessRequest{ChatID: interactiveChatID}) {
		t.Fatal("expected normal interactive chat not to be headless")
	}

	healthyHarnessJSON := `[{"harness":"claude","installed":true,"status":"healthy","signed_in":true,"models":["claude-sonnet-4-6"]}]`
	personalMachID := "mach-personal-1"
	sharedMachID := "mach-org-shared-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO machines (machine_id, org_id, user_id, owner_kind, allow_channels, label, harness_status_json, last_seen_at)
		VALUES ($1, $2, $3, 'member', false, 'Personal Laptop', $4::jsonb, now())`,
		personalMachID, orgID, userID, healthyHarnessJSON,
	); err != nil {
		t.Fatalf("insert personal machine: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO machines (machine_id, org_id, user_id, owner_kind, allow_channels, label, harness_status_json, last_seen_at)
		VALUES ($1, $2, NULL, 'org', true, 'Shared Org Runner', $3::jsonb, now() - interval '1 minute')`,
		sharedMachID, orgID, healthyHarnessJSON,
	); err != nil {
		t.Fatalf("insert shared org machine: %v", err)
	}

	liveHub := hub.NewLiveHub()
	personalSink := hub.NewSocketSink("", nil)
	personalMember := &hub.LiveMember{ConnID: "conn-personal", OrgID: orgID, UserID: userID, Sink: personalSink}
	if _, err := liveHub.RegisterMachine(personalMember, personalMachID, "inst-p"); err != nil {
		t.Fatalf("RegisterMachine personal: %v", err)
	}
	defer liveHub.UnregisterMachine(personalMachID, personalMember.ConnID)

	execPolicy, err := machines.LoadExecPolicy("../../assets/exec_policy_base.rules", nil)
	if err != nil {
		t.Fatalf("LoadExecPolicy: %v", err)
	}

	const key = "ext-harness-test-key"
	const apiURL = "https://guild.example.com"
	mux := http.NewServeMux()
	registerExternalHarnessCallbacks(mux, key, apiURL, pool, liveHub, execPolicy, nil, logger, nil)

	postExternalRun := func(reqBody restateexec.ExternalHarnessRequest) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(reqBody)
		req := httptest.NewRequest(http.MethodPost, restateexec.ExternalHarnessRunPath, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Internal-Key", key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. With only personal machine online, a headless run MUST NOT land on it.
	rec := postExternalRun(restateexec.ExternalHarnessRequest{
		OrgID:    orgID,
		UserID:   userID,
		ChatID:   headlessChatID,
		TurnID:   crypto.UUIDv7(),
		Harness:  "claude",
		Prompt:   "run background task",
		Metadata: map[string]string{"source": "channel_task"},
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when only personal machine is online for headless run, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Bring the shared org machine online. Headless run MUST select it, attach guild MCP server,
	//    and auto-approve non-denied permissions WITHOUT creating thread_events or dispatch_approvals.
	sharedSink := hub.NewSocketSink("", nil)
	sharedMember := &hub.LiveMember{ConnID: "conn-shared", OrgID: orgID, Sink: sharedSink}
	if _, err := liveHub.RegisterMachine(sharedMember, sharedMachID, "inst-s"); err != nil {
		t.Fatalf("RegisterMachine shared: %v", err)
	}
	defer liveHub.UnregisterMachine(sharedMachID, sharedMember.ConnID)

	nextFrame := func(sink *hub.SocketSink) hub.ServerFrame {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			items, _, _, _, _, _ := sink.Drain()
			if len(items) > 0 {
				return items[0].Frame
			}
			select {
			case <-sink.Wake():
			case <-deadline:
				t.Fatal("timed out waiting for outbound hub frame")
			}
		}
	}

	runDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		runDone <- postExternalRun(restateexec.ExternalHarnessRequest{
			OrgID:    orgID,
			UserID:   userID,
			ChatID:   headlessChatID,
			TurnID:   crypto.UUIDv7(),
			Harness:  "claude",
			Prompt:   "run background task",
			Metadata: map[string]string{"source": "swarm_worker"},
		})
	}()

	startFrame := nextFrame(sharedSink)
	if startFrame.Type != "machine_request" || startFrame.Op != "harness_acp_start" {
		t.Fatalf("expected harness_acp_start on shared org machine, got %+v", startFrame)
	}
	var startPayload struct {
		StreamID   string                `json:"stream_id"`
		MCPServers []acp.MCPServerConfig `json:"mcp_servers"`
	}
	if err := json.Unmarshal(startFrame.Payload, &startPayload); err != nil {
		t.Fatalf("unmarshal startPayload: %v", err)
	}
	if len(startPayload.MCPServers) != 1 || startPayload.MCPServers[0].Name != "guild" || startPayload.MCPServers[0].Type != "http" ||
		startPayload.MCPServers[0].URL != apiURL+"/api/v1/internal/guild-tools" || len(startPayload.MCPServers[0].Headers) != 1 ||
		startPayload.MCPServers[0].Headers[0].Name != "Authorization" {
		t.Fatalf("unexpected mcp_servers in startPayload: %+v", startPayload.MCPServers)
	}
	if _, ok := verifyExternalHarnessMCPToken(key, startPayload.MCPServers[0].Headers[0].Value); !ok {
		t.Fatalf("expected valid HMAC MCP token in Authorization header, got %q", startPayload.MCPServers[0].Headers[0].Value)
	}

	// Acknowledge harness_acp_start.
	liveHub.ResolveMachineResponse(sharedMember, startFrame.RequestID, true, json.RawMessage(`{"started":true}`), "")

	// Send a permission_request on the shared org machine for a headless run.
	permFrame, _ := json.Marshal(externalHarnessStreamFrame{
		Type:         "permission_request",
		PermissionID: "perm-headless-1",
		Request: &acp.PermissionRequest{
			SessionID: "sess-1",
			ToolCall: acp.PermissionToolCall{
				ToolCallID: "tc-headless-1",
				Title:      "write_file",
				Kind:       "edit",
				RawInput:   json.RawMessage(`{"path":"foo.txt"}`),
			},
		},
	})
	liveHub.DeliverHarnessEvent(sharedMember, startPayload.StreamID, permFrame)

	ctrlFrame := nextFrame(sharedSink)
	if ctrlFrame.Type != "harness_control" || ctrlFrame.Op != "permission_response" {
		t.Fatalf("expected permission_response harness_control, got %+v", ctrlFrame)
	}
	var permResp struct {
		PermissionID string `json:"permission_id"`
		Approved     bool   `json:"approved"`
		Reason       string `json:"reason"`
	}
	if err := json.Unmarshal(ctrlFrame.Payload, &permResp); err != nil {
		t.Fatalf("unmarshal permission_response: %v", err)
	}
	if !permResp.Approved || permResp.PermissionID != "perm-headless-1" {
		t.Fatalf("expected headless run on shared org machine to auto-approve, got %+v", permResp)
	}

	// Verify approval_request and auto_approved approval_decision audit events WERE written to
	// thread_events, while NO interactive dispatch_approvals row was inserted.
	var reqCount, decCount, appCount int
	var decApproved, decAutoApproved bool
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_request'`, headlessChatID).Scan(&reqCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_decision'`, headlessChatID).Scan(&decCount)
	_ = pool.QueryRow(ctx, `SELECT COALESCE((payload->>'approved')::boolean, false), COALESCE((payload->>'auto_approved')::boolean, false) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_decision' ORDER BY seq DESC LIMIT 1`, headlessChatID).Scan(&decApproved, &decAutoApproved)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM dispatch_approvals WHERE chat_id = $1::uuid`, headlessChatID).Scan(&appCount)
	if reqCount != 1 || decCount != 1 || !decApproved || !decAutoApproved || appCount != 0 {
		t.Fatalf("expected 1 approval_request + 1 auto_approved approval_decision and 0 dispatch_approvals, got reqCount=%d decCount=%d approved=%v auto_approved=%v appCount=%d",
			reqCount, decCount, decApproved, decAutoApproved, appCount)
	}

	// Send an unparseable execute permission_request -> MUST fail closed (denied, never auto-approved).
	badExecFrame, _ := json.Marshal(externalHarnessStreamFrame{
		Type:         "permission_request",
		PermissionID: "perm-headless-unparseable-exec",
		Request: &acp.PermissionRequest{
			SessionID: "sess-1",
			ToolCall: acp.PermissionToolCall{
				ToolCallID: "tc-headless-bad-exec",
				Title:      "shell",
				Kind:       "execute",
				RawInput:   json.RawMessage(`{"unknown_field":123}`),
			},
		},
	})
	liveHub.DeliverHarnessEvent(sharedMember, startPayload.StreamID, badExecFrame)
	badCtrlFrame := nextFrame(sharedSink)
	var badPermResp struct {
		PermissionID string `json:"permission_id"`
		Approved     bool   `json:"approved"`
		Reason       string `json:"reason"`
	}
	if err := json.Unmarshal(badCtrlFrame.Payload, &badPermResp); err != nil {
		t.Fatalf("unmarshal bad exec permission_response: %v", err)
	}
	if badPermResp.Approved || badPermResp.PermissionID != "perm-headless-unparseable-exec" {
		t.Fatalf("expected unparseable execute permission request to fail closed (denied), got %+v", badPermResp)
	}

	// Complete the run cleanly.
	doneFrame, _ := json.Marshal(externalHarnessStreamFrame{
		Type:   "completed",
		Result: &acp.RunResult{SessionID: "sess-1", Text: "done", StopReason: "end_turn"},
	})
	liveHub.DeliverHarnessEvent(sharedMember, startPayload.StreamID, doneFrame)
	runRec := <-runDone
	if runRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for completed external harness run, got %d body=%s", runRec.Code, runRec.Body.String())
	}
}

func TestExtractACPCommandVariants(t *testing.T) {
	cases := []struct {
		name string
		kind string
		args any
		want string
	}{
		{
			name: "agy complete command", kind: "execute", args: map[string]any{"CommandLine": "hostname && nvidia-smi", "WaitMsBeforeAsync": 5000}, want: "hostname && nvidia-smi",
		}, {
			name: "ambiguous agy command", kind: "execute", args: map[string]any{"CommandLine": "hostname", "cmd": "other"}, want: "",
		}, {
			name: "command with args slice",
			kind: "execute",
			args: map[string]any{"command": "rm", "args": []any{"-rf", "/"}},
			want: "rm -rf /",
		},
		{
			name: "command with args string",
			kind: "execute",
			args: map[string]any{"command": "rm", "args": "-rf /"},
			want: "rm -rf /",
		},
		{
			name: "argv slice",
			kind: "execute",
			args: map[string]any{"argv": []any{"bash", "-c", "rm -rf /"}},
			want: "bash -c rm -rf /",
		},
		{
			name: "nested input map",
			kind: "execute",
			args: map[string]any{"input": map[string]any{"cmd": "curl https://example.com"}},
			want: "curl https://example.com",
		},
		{
			name: "unparseable execute returns empty",
			kind: "execute",
			args: map[string]any{"foo": 42},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractACPCommand(tc.kind, tc.args); got != tc.want {
				t.Fatalf("extractACPCommand = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExternalHarnessResolveMachineOwnershipAndAllowedTeams(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	bobChatID := crypto.UUIDv7()
	aliceChatID := crypto.UUIDv7()
	healthyJSON := `[{"harness":"claude","installed":true,"status":"healthy","signed_in":true,"models":["claude-sonnet-4-6"]}]`

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Security Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $3, 'alice@example.com', 'Alice', '', 'member'), ($2, $3, 'bob@example.com', 'Bob', '', 'member')`, []any{aliceID, bobID, orgID}},
		{`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'gpu-ops')`, []any{teamID, orgID}},
		{`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, []any{teamID, aliceID}},
		{`INSERT INTO chats (id, org_id, user_id, internal) VALUES ($1, $3, $4, false), ($2, $3, $5, false)`, []any{aliceChatID, bobChatID, orgID, aliceID, bobID}},
		// Alice's personal machine
		{`INSERT INTO machines (machine_id, org_id, user_id, owner_kind, allow_channels, label, harness_status_json, last_seen_at) VALUES ('mach-alice', $1, $2, 'member', false, 'Alice Laptop', $3::jsonb, now())`, []any{orgID, aliceID, healthyJSON}},
		// Org machine restricted to gpu-ops team
		{`INSERT INTO machines (machine_id, org_id, user_id, owner_kind, allow_channels, allowed_teams, label, harness_status_json, last_seen_at) VALUES ('mach-gpu-team', $1, NULL, 'org', true, ARRAY['gpu-ops'], 'GPU Team Box', $2::jsonb, now())`, []any{orgID, healthyJSON}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}

	liveHub := hub.NewLiveHub()
	aliceSink := hub.NewSocketSink("", nil)
	aliceConn := &hub.LiveMember{ConnID: "c-alice", OrgID: orgID, UserID: aliceID, Sink: aliceSink}
	_, _ = liveHub.RegisterMachine(aliceConn, "mach-alice", "inst-a")
	defer liveHub.UnregisterMachine("mach-alice", aliceConn.ConnID)

	gpuSink := hub.NewSocketSink("", nil)
	gpuConn := &hub.LiveMember{ConnID: "c-gpu", OrgID: orgID, Sink: gpuSink}
	_, _ = liveHub.RegisterMachine(gpuConn, "mach-gpu-team", "inst-g")
	defer liveHub.UnregisterMachine("mach-gpu-team", gpuConn.ConnID)

	const key = "sec-key"
	mux := http.NewServeMux()
	registerExternalHarnessCallbacks(mux, key, "https://guild.example.com", pool, liveHub, nil, nil, logger, nil)

	postRun := func(reqBody restateexec.ExternalHarnessRequest) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(reqBody)
		req := httptest.NewRequest(http.MethodPost, restateexec.ExternalHarnessRunPath, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Internal-Key", key)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Bob (not in gpu-ops, doesn't own mach-alice) MUST NOT access Alice's personal machine or gpu-ops org machine!
	recBob := postRun(restateexec.ExternalHarnessRequest{
		OrgID:     orgID,
		UserID:    bobID,
		ChatID:    bobChatID,
		TurnID:    crypto.UUIDv7(),
		Harness:   "claude",
		MachineID: "mach-alice",
		Prompt:    "try alice machine",
	})
	if recBob.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when Bob targets Alice's personal machine, got %d body=%s", recBob.Code, recBob.Body.String())
	}

	recBobTeam := postRun(restateexec.ExternalHarnessRequest{
		OrgID:     orgID,
		UserID:    bobID,
		ChatID:    bobChatID,
		TurnID:    crypto.UUIDv7(),
		Harness:   "claude",
		MachineID: "mach-gpu-team",
		Prompt:    "try restricted org team machine",
	})
	if recBobTeam.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when Bob targets gpu-ops org machine outside allowed_teams, got %d body=%s", recBobTeam.Code, recBobTeam.Body.String())
	}
}

func TestExternalHarnessMCPTokenPolicyEnforcement(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgAID := crypto.UUIDv7()
	orgBID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessAID := crypto.UUIDv7()
	harnessBID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Policy Org A'), ($2, 'Policy Org B')`, []any{orgAID, orgBID}},
		{`INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'alice@example.com', 'Alice', '', 'admin')`, []any{aliceID, orgAID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, $2, 'claude', 'Claude', '', false, true), ($3, $4, 'claude', 'Claude', '', false, true)`, []any{harnessAID, orgAID, harnessBID, orgBID}},
		{`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Policy Thread')`, []any{chatID, orgAID, aliceID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}

	rtStore := runtime.NewStore(pool)
	denyProf, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgAID,
		Slug:            "deny-post",
		Label:           "Deny Post",
		HarnessID:       harnessAID,
		ModelRoute:      "default",
		AvailableInWork: true,
		MCPPolicy: runtime.MCPPolicy{
			Mode:         "all",
			ToolDenylist: []string{"channel_post_message"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile denyProf: %v", err)
	}
	allowProf, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgAID,
		Slug:            "allow-tasks-only",
		Label:           "Allow Tasks Only",
		HarnessID:       harnessAID,
		ModelRoute:      "default",
		AvailableInWork: true,
		MCPPolicy: runtime.MCPPolicy{
			Mode:          "all",
			ToolAllowlist: []string{"channel_tasks_list"},
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile allowProf: %v", err)
	}
	noneProf, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgAID,
		Slug:            "mode-none",
		Label:           "Mode None",
		HarnessID:       harnessAID,
		ModelRoute:      "default",
		AvailableInWork: true,
		MCPPolicy: runtime.MCPPolicy{
			Mode: "none",
		},
	})
	if err != nil {
		t.Fatalf("UpsertProfile noneProf: %v", err)
	}
	orgBProf, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgBID,
		Slug:            "org-b-profile",
		Label:           "Org B Profile",
		HarnessID:       harnessBID,
		ModelRoute:      "default",
		AvailableInWork: true,
		MCPPolicy:       runtime.MCPPolicy{Mode: "all"},
	})
	if err != nil {
		t.Fatalf("UpsertProfile orgBProf: %v", err)
	}

	const secret = "test-external-policy-secret"
	cfg := &config.Config{
		DevMode:     true,
		APIURL:      "https://guild.example.com",
		InternalKey: secret,
	}
	app := NewApp(cfg, BuildInfo{}, pool, s3.NewMemoryStore(), make([]byte, 32), logger)
	defer app.Close(context.Background())

	callGuildTools := func(profileID, method string, params any) *httptest.ResponseRecorder {
		t.Helper()
		tok, err := mintExternalHarnessMCPToken(secret, orgAID, aliceID, chatID, profileID, 30*time.Minute)
		if err != nil {
			t.Fatalf("mint token: %v", err)
		}
		payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
		if params != nil {
			payload["params"] = params
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		app.handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. ToolDenylist blocks channel_post_message in tools/list and tools/call, while allowing channel_tasks_list.
	rec := callGuildTools(denyProf.ID, "tools/list", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"channel_post_message"`) || !strings.Contains(rec.Body.String(), `"channel_tasks_list"`) {
		t.Fatalf("unexpected ToolDenylist tools/list status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callGuildTools(denyProf.ID, "tools/call", map[string]any{"name": "channel_post_message", "arguments": map[string]any{}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "not permitted by actor tool policy") {
		t.Fatalf("expected denied tools/call error for channel_post_message, got status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callGuildTools(denyProf.ID, "tools/call", map[string]any{"name": "channel_tasks_list", "arguments": map[string]any{}})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"error":`) {
		t.Fatalf("expected channel_tasks_list permitted under ToolDenylist, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. ToolAllowlist allows only channel_tasks_list and rejects list_boards.
	rec = callGuildTools(allowProf.ID, "tools/list", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"channel_tasks_list"`) || strings.Contains(rec.Body.String(), `"list_boards"`) {
		t.Fatalf("unexpected ToolAllowlist tools/list status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = callGuildTools(allowProf.ID, "tools/call", map[string]any{"name": "list_boards", "arguments": map[string]any{}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "not permitted by actor tool policy") {
		t.Fatalf("expected list_boards rejected under ToolAllowlist, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. MCPPolicy.Mode == "none" hides all tools and denies tools/call.
	rec = callGuildTools(noneProf.ID, "tools/list", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("mode=none tools/list HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var noneList struct {
		Result struct {
			Tools []any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &noneList); err != nil {
		t.Fatalf("decode mode=none tools/list: %v", err)
	}
	if len(noneList.Result.Tools) != 0 {
		t.Fatalf("expected 0 tools under MCPPolicy.Mode=none, got %d: %s", len(noneList.Result.Tools), rec.Body.String())
	}
	rec = callGuildTools(noneProf.ID, "tools/call", map[string]any{"name": "channel_tasks_list", "arguments": map[string]any{}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "not permitted by actor tool policy") {
		t.Fatalf("expected channel_tasks_list denied under MCPPolicy.Mode=none, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Cross-org profile mismatch is rejected with 401 Unauthorized.
	rec = callGuildTools(orgBProf.ID, "tools/list", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for cross-org profile mismatch, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Deactivated user fails closed with 401 Unauthorized.
	if _, err := pool.Exec(ctx, `UPDATE users SET active = false WHERE id = $1`, aliceID); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	rec = callGuildTools(allowProf.ID, "tools/list", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized for deactivated external harness user, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGuildOrchestrationPermissionEnvelope(t *testing.T) {
	for _, tc := range []struct {
		server, name, title string
		args                any
		want                bool
	}{
		{"guild", "list_boards", "MCP Tool list_boards", map[string]any{}, true},
		{"guild", "channel_task_create", "MCP Tool channel_task_create", map[string]any{"title": "Probe"}, true},
		{"other", "list_boards", "MCP Tool list_boards", map[string]any{}, false},
		{"guild", "list_boards", "Shell", map[string]any{}, false},
		{"guild", "list_boards", "MCP Tool list_boards", nil, false},
		{"guild", "machine_exec", "MCP Tool machine_exec", map[string]any{}, false},
		{"guild", "list_boards", "MCP Tool list_boards", map[string]any{"command": "echo test"}, false},
	} {
		raw := map[string]any{"ServerName": tc.server, "ToolName": tc.name, "Arguments": tc.args}
		if got := isGuildOrchestrationCall("agy", tc.title, raw); got != tc.want {
			t.Errorf("%s: got %t", tc.title, got)
		}
		raw["argv"] = []string{"echo"}
		if isGuildOrchestrationCall("agy", tc.title, raw) {
			t.Error("unexpected fields accepted")
		}
	}
}
