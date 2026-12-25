package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/testutil"
)

func TestRestateHeadlessRunStreamsThroughGuildServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pool, _ := testutil.NewTestDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, logger))
	natsBus, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, natsBus))
	org, user := crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id, name) VALUES($1, 'Example Org')`, org)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member')`, user, org)
	require.NoError(t, err)

	var personalLists, personalCalls atomic.Int32
	personal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage
			Method string
			Params struct{ Name string }
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil || r.Header.Get("Authorization") != "Bearer fixture-personal" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcp.ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			personalLists.Add(1)
			result = map[string]any{"tools": []mcp.Tool{{Name: "lookup", Description: "Look up a fixture"}}}
		case "tools/call":
			if request.Params.Name != "lookup" {
				t.Errorf("unexpected personal MCP tool %q", request.Params.Name)
			}
			personalCalls.Add(1)
			result = map[string]any{"content": []mcp.ContentBlock{{Type: "text", Text: "personal fixture result"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	t.Cleanup(personal.Close)
	masterKey := make([]byte, 32)
	_, err = mcp.NewStore(pool, masterKey).Create(ctx, org, user, "fixture-personal", personal.URL,
		map[string]string{"Authorization": "Bearer fixture-personal"}, true, nil)
	require.NoError(t, err)

	finish := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			var rpc struct {
				ID     json.RawMessage
				Method string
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
				result = map[string]any{"tools": []mcp.Tool{}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
			return
		}
		var request struct {
			Messages []struct{ Role, Content string }
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		foundHistory, foundPersonal := false, false
		for _, tool := range request.Tools {
			foundHistory = foundHistory || tool.Function.Name == "thread_history"
			foundPersonal = foundPersonal || tool.Function.Name == "fixture-personal__lookup"
		}
		bot := r.Header.Get("X-Guild-Is-Bot") == "true"
		if foundPersonal == bot {
			t.Errorf("personal MCP exposure = %v for bot = %v", foundPersonal, bot)
		}
		var gotPersonalResult, hasOpenUI, hasSkills bool
		for _, message := range request.Messages {
			gotPersonalResult = gotPersonalResult || (message.Role == "tool" && strings.Contains(message.Content, "personal fixture result"))
			hasSkills = hasSkills || (strings.Contains(message.Content, "Fixture Skill instructions") &&
				(strings.Contains(message.Content, "Installed Skills") || strings.Contains(message.Content, "<guild_context source=\"skills\"")))
			hasOpenUI = hasOpenUI || (message.Role == "system" && strings.Contains(message.Content, strings.TrimSpace(apps.OpenUIPrompt())))
		}
		if !bot && !hasSkills {
			t.Error("installed and matched Skill missing from system prompt")
		}
		if !hasOpenUI {
			t.Error("OpenUI instructions missing from system prompt")
		}
		if !foundHistory {
			http.Error(w, "thread_history was not passed from the Guild callback", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !bot && !gotPersonalResult {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"personal-call","type":"function","function":{"name":"fixture-personal__lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"live answer\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(gateway.Close)

	server := httptest.NewUnstartedServer(nil)
	const internalKey = "fixture-key"
	publisher := restateexec.NewNATSLivePublisher(natsBus)
	stops := restateexec.NewStopRegistry()
	stopSub, err := restateexec.SubscribeTurnStops(natsBus, stops)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stopSub.Unsubscribe() })
	store := restateexec.NewPGStore(pool)
	callbacks := restateexec.WorkerCallbacks{URL: "http://" + server.Listener.Addr().String(), InternalKey: internalKey}
	worker := restateexec.NewRestateServer(restateexec.Deps{
		Store: store, Routines: store, LLM: agentloop.NewLLMClient(gateway.URL),
		Live: publisher, Stops: stops, StopPublisher: restateexec.NewNATSStopPublisher(natsBus),
		MCP:    callbacks.WithPersonalMCP(agentloop.NewMCPBridge(gateway.URL, nil, 0)),
		Prompt: callbacks, GuildTools: callbacks, Machine: restateexec.MachineCallbacks{WorkerCallbacks: callbacks}, Push: callbacks,
	}, restateexec.Config{}).
		WithLogger(slog.NewTextHandler(io.Discard, nil), true)
	env := restatetest.StartWithOptions(t, worker, restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"), restatetest.DisableRestateLogs)

	notify := db.NewNotifyHub(ctx, natsBus, logger)
	t.Cleanup(notify.Close)
	cfg := &config.Config{DevMode: true, OrgName: "Example Org", InternalKey: internalKey, MCPAllowPrivate: true,
		SandboxImage:      "registry.example.com/guild/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Substrate:         config.SubstrateConfig{DefaultModelRoute: "fixture-model"},
		RestateIngressURL: fmt.Sprintf("http://127.0.0.1:%d", env.IngressPort())}
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{}, pool, s3.NewMemoryStore(), masterKey, logger, httpapi.WithBus(natsBus), httpapi.WithNotifyHub(notify))
	t.Cleanup(func() { app.Close(context.Background()) })
	require.NoError(t, app.Start(ctx))
	server.Config.Handler = app
	server.Start()
	t.Cleanup(server.Close)

	actor := skills.Actor{OrgID: org, UserID: user, Role: "member"}
	_, err = app.SkillsService.PublishSkill(ctx, actor, "fixture-skill", "Match the fixture prompt",
		"# Fixture Skill instructions", nil, nil)
	require.NoError(t, err)
	_, err = app.SkillsService.Install(ctx, actor, "fixture-skill", nil)
	require.NoError(t, err)

	for _, path := range []string{restateexec.PromptSectionsPath, restateexec.PersonalMCPPath} {
		res, err := server.Client().Post(server.URL+path, "application/json", strings.NewReader("{}"))
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, http.StatusUnauthorized, res.StatusCode)
	}

	// Verify include_machine_tools=false blocks both discovery and dispatch on project-bound turns.
	defaultProfile, err := store.Runtime.GetDefaultThreadProfile(ctx, org)
	require.NoError(t, err)
	require.NotNil(t, defaultProfile)
	noMachineProfile, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: org, Slug: "no-machine", Label: "No Machine", HarnessID: defaultProfile.HarnessID, ModelRoute: "fixture-model",
		MCPPolicy: runtime.MCPPolicy{Mode: "all", IncludeMachineTools: new(false)}, AvailableInWork: true,
	})
	require.NoError(t, err)
	machProjID, machChatID, machTurnID := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO machines(machine_id,org_id,user_id,label) VALUES('mach-no-tools',$1,$2,'Laptop')`, org, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO machine_roots(org_id,user_id,machine_id,label,folder) VALUES($1,$2,'mach-no-tools','Repo','/workspace')`, org, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO projects(id,org_id,user_id,name,folder,machine_id) VALUES($1,$2,$3,'Repo','/workspace','mach-no-tools')`, machProjID, org, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id,project_id) VALUES($1,$2,$3,$4,$5)`, machChatID, org, user, noMachineProfile.ID, machProjID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO turn_commands(id,org_id,user_id,chat_id,profile_id,request,payload,status,invocation_id,runtime_run_id)
		VALUES($1,$2,$3,$4,$5,'{}'::jsonb,jsonb_build_object('machine_binding',jsonb_build_object('project_id',$6::text,'machine_id','mach-no-tools','folder_path','/workspace')),'running','inv_nomach',$7)`,
		machTurnID, org, user, machChatID, noMachineProfile.ID, machProjID, machTurnID)
	require.NoError(t, err)
	internalPost := func(path string, payload any) *http.Response {
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Internal-Key", internalKey)
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		return res
	}
	machTurnReq := restateexec.SubmitRequest{OrgID: org, UserID: user, ChatID: machChatID, MessageID: machTurnID}
	toolsRes := internalPost(restateexec.MachineToolsPath, machTurnReq)
	defer toolsRes.Body.Close()
	require.Equal(t, http.StatusOK, toolsRes.StatusCode)
	var discovered []agentloop.ToolDef
	require.NoError(t, json.NewDecoder(toolsRes.Body).Decode(&discovered))
	require.Empty(t, discovered)
	dispatchRes := internalPost(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: machTurnReq, Call: agentloop.ToolCall{Name: "machine_read", Arguments: `{"root_id":"018f2c4e-0000-7000-8000-000000000001","path":"README.md"}`},
		AwakeableID: "prom_1test", ApprovalEventID: crypto.UUIDv7(),
	})
	defer dispatchRes.Body.Close()
	require.Equal(t, http.StatusForbidden, dispatchRes.StatusCode)

	// Verify inherited ancestor exclusions in turn_commands.request override a permissive child Profile.
	childChatID, childTurnID := crypto.UUIDv7(), crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id,project_id) VALUES($1,$2,$3,$4,$5)`, childChatID, org, user, defaultProfile.ID, machProjID)
	require.NoError(t, err)
	admittedChildReq, err := json.Marshal(restateexec.SubmitRequest{
		OrgID: org, UserID: user, ChatID: childChatID, MessageID: childTurnID,
		ParentToolPolicy: &agentloop.ToolPolicy{DisableMachineTools: true, DisableAppTools: true, DisableHistoryTools: true},
	})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO turn_commands(id,org_id,user_id,chat_id,profile_id,request,payload,status,invocation_id,runtime_run_id)
		VALUES($1,$2,$3,$4,$5,$6::jsonb,jsonb_build_object('machine_binding',jsonb_build_object('project_id',$7::text,'machine_id','mach-no-tools','folder_path','/workspace')),'running','inv_child',$8)`,
		childTurnID, org, user, childChatID, defaultProfile.ID, string(admittedChildReq), machProjID, childTurnID)
	require.NoError(t, err)
	childReq := restateexec.SubmitRequest{OrgID: org, UserID: user, ChatID: childChatID, MessageID: childTurnID}
	childMachToolsRes := internalPost(restateexec.MachineToolsPath, childReq)
	defer childMachToolsRes.Body.Close()
	require.Equal(t, http.StatusOK, childMachToolsRes.StatusCode)
	var childDiscovered []agentloop.ToolDef
	require.NoError(t, json.NewDecoder(childMachToolsRes.Body).Decode(&childDiscovered))
	require.Empty(t, childDiscovered)
	childDispatchRes := internalPost(restateexec.MachineDispatchPath, restateexec.MachineDispatch{
		Turn: childReq, Call: agentloop.ToolCall{Name: "machine_read", Arguments: `{"root_id":"018f2c4e-0000-7000-8000-000000000001","path":"README.md"}`},
		AwakeableID: "prom_1child", ApprovalEventID: crypto.UUIDv7(),
	})
	defer childDispatchRes.Body.Close()
	require.Equal(t, http.StatusForbidden, childDispatchRes.StatusCode)
	childGuildToolsRes := internalPost(restateexec.GuildToolsPath, childReq)
	defer childGuildToolsRes.Body.Close()
	require.Equal(t, http.StatusOK, childGuildToolsRes.StatusCode)
	var childGuildTools []agentloop.ToolDef
	require.NoError(t, json.NewDecoder(childGuildToolsRes.Body).Decode(&childGuildTools))
	for _, def := range childGuildTools {
		require.NotEqual(t, "thread_history", def.Name)
		require.False(t, strings.HasPrefix(def.Name, "app_"))
	}

	// Verify routine tools are advertised and create_routine syncs with Restate RoutineScheduler.
	var foundCreateRoutine bool
	for _, def := range childGuildTools {
		if def.Name == "create_routine" {
			foundCreateRoutine = true
		}
	}
	require.True(t, foundCreateRoutine, "expected create_routine in guild-tools definitions")
	createRoutineRes := internalPost(restateexec.GuildToolPath, restateexec.GuildToolRequest{
		Turn: childReq,
		Call: agentloop.ToolCall{
			Name:      "create_routine",
			Arguments: `{"name":"Minute ping","prompt":"Ping test","schedule":"* * * * *","timezone":"UTC"}`,
		},
	})
	defer createRoutineRes.Body.Close()
	require.Equal(t, http.StatusOK, createRoutineRes.StatusCode)
	var createdRoutineResult agentloop.ToolResult
	require.NoError(t, json.NewDecoder(createRoutineRes.Body).Decode(&createdRoutineResult))
	require.False(t, createdRoutineResult.IsError, createdRoutineResult.Content)
	require.Contains(t, createdRoutineResult.Content, "Minute ping")
	require.Contains(t, createdRoutineResult.Content, `"next_run_at"`)

	_, key, err := app.Auth.Store().CreateAPIKey(ctx, org, user, "fixture", &user, nil)
	require.NoError(t, err)
	request := func(method, path, body, cursor string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewBufferString(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		if cursor != "" {
			req.Header.Set("Last-Event-ID", cursor)
		}
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		return res
	}

	created := request(http.MethodPost, "/api/v1/runs", `{"text":"test the live feed with fixture-skill","unattended":false}`, "")
	defer created.Body.Close()
	require.Equal(t, http.StatusCreated, created.StatusCode)
	var run struct {
		ID   string `json:"run_id"`
		Chat string `json:"thread_id"`
	}
	require.NoError(t, json.NewDecoder(created.Body).Decode(&run))
	require.Eventually(t, func() bool { return app.LiveHub.LiveBuffersOrFetch(ctx, run.Chat).Text == "live answer" }, 8*time.Second, 10*time.Millisecond)

	path := "/api/v1/runs/" + run.ID + "/events"
	stream := request(http.MethodGet, path, "", "")
	defer stream.Body.Close()
	require.Equal(t, http.StatusOK, stream.StatusCode)
	reader := bufio.NewScanner(stream.Body)
	var cursor string
	for reader.Scan() {
		line := reader.Text()
		if strings.HasPrefix(line, "id: ") {
			cursor = strings.TrimPrefix(line, "id: ")
		}
		if strings.Contains(line, "live answer") {
			break
		}
	}
	require.NoError(t, reader.Err())
	require.Contains(t, reader.Text(), "live answer")
	require.NotEmpty(t, cursor)
	close(finish)
	var trailing []string
	for reader.Scan() {
		trailing = append(trailing, reader.Text())
	}
	require.NoError(t, reader.Err())
	require.Contains(t, strings.Join(trailing, "\n"), "event: completed")
	require.Empty(t, app.LiveHub.LiveBuffers(run.Chat).Text)

	replay := request(http.MethodGet, path, "", cursor)
	defer replay.Body.Close()
	body, err := io.ReadAll(replay.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "event: assistant_message")
	require.Contains(t, string(body), "event: completed")
	require.NotContains(t, string(body), "event: user_message")
	require.EqualValues(t, 1, personalLists.Load())
	require.EqualValues(t, 1, personalCalls.Load())

	botChat, botTurn := crypto.UUIDv7(), crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, botChat, org, user)
	require.NoError(t, err)
	ingress := restateexec.NewIngressClient(cfg.RestateIngressURL)
	_, err = ingress.Submit(ctx, botChat, restateexec.SubmitRequest{
		ChatID: botChat, MessageID: botTurn, OrgID: org, UserID: user, Text: "bot fixture",
		Principal: &runtime.PrincipalInfo{OrgID: org, UserID: user, PrincipalKind: "workload", IsBot: true},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var status string
		err := pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id=$1`, botTurn).Scan(&status)
		return err == nil && status == "completed"
	}, 8*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 1, personalLists.Load())
	require.EqualValues(t, 1, personalCalls.Load())
}
