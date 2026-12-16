package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
)

func TestPGStoreExistingSchema(t *testing.T) {
	ctx := t.Context()
	container, err := testcontainers.Run(ctx, "postgres:17-alpine",
		testcontainers.WithEnv(map[string]string{"POSTGRES_DB": "guild", "POSTGRES_USER": "guild", "POSTGRES_PASSWORD": "fixture"}),
		testcontainers.WithExposedPorts("5432/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	testcontainers.CleanupContainer(t, container)
	require.NoError(t, err)
	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	pool, err := pgxpool.New(ctx, fmt.Sprintf("postgres://guild:fixture@%s:%s/guild?sslmode=disable", host, port.Port()))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	orgID, user, chat, turn, projectID := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Example Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member')`, user, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO machines(machine_id,org_id,user_id,label) VALUES('mach-child',$1,$2,'Laptop')`, orgID, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO projects(id,org_id,user_id,name,folder,machine_id) VALUES($1,$2,$3,'Repo','/workspace','mach-child')`, projectID, orgID, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,project_id) VALUES($1,$2,$3,$4)`, chat, orgID, user, projectID)
	require.NoError(t, err)
	store := NewPGStore(pool)
	store.Objects = s3.NewMemoryStore()
	harnesses, err := store.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)
	profile, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{OrgID: orgID, Slug: "general", Label: "General", HarnessID: harnesses[0].ID, ModelRoute: "fixture-model",
		EgressProfile:   runtime.EgressProfileConfig{HTTPSAllowlist: []string{"api.example.test"}, TLSAllowlist: []string{"tls.example.test"}},
		MCPPolicy:       runtime.MCPPolicy{ApprovalRequiredTools: []string{"check"}, ToolAllowlist: []string{"docs/*", "check", "app_call_function"}},
		IsDefaultThread: true, IsDefaultRoutine: true, AvailableInWork: true, SubagentPolicy: runtime.SubagentPolicy{Enabled: true, MaxDepth: 1, AllowedProfiles: []string{"specialist"}}})
	require.NoError(t, err)
	input := SubmitRequest{MessageID: turn, OrgID: orgID, UserID: user, ChatID: chat, Kind: "user_message", Text: "hello", ProfileID: &profile.ID}
	cmd, err := store.Admit(ctx, input)
	require.NoError(t, err)
	require.Equal(t, "pending", cmd.Status)
	require.NoError(t, store.SetRunning(ctx, input, "invocation-example"))
	ref := SandboxRef{ActorName: "sandbox-fixture", ActorUID: "fixture-actor-uid", TemplateHash: "fixture-template", EgressHash: "fixture-egress"}
	require.NoError(t, store.SaveSandbox(ctx, chat, ref))
	const policyPrompt = "Approve calls that inspect a fixture."
	require.NoError(t, org.NewStore(pool, nil).SetKV(ctx, orgID, "assistant_approval_policy_prompt", policyPrompt))
	settings, err := store.Settings(ctx, input)
	require.NoError(t, err)
	require.Equal(t, "fixture-model", settings.Model)
	require.Equal(t, agentloop.OpenAIChat, settings.Protocol)
	_, err = pool.Exec(ctx, `INSERT INTO model_routes(org_id,alias,provider,model,enabled,price_per_mtok_in_usd,price_per_mtok_out_usd) VALUES($1,'fixture-responses','openai_responses','gpt-responses',true,0,0)`, orgID)
	require.NoError(t, err)
	respInput := input
	respInput.SubagentID, respInput.ModelOverride = crypto.UUIDv7(), "fixture-responses"
	respSettings, err := store.Settings(ctx, respInput)
	require.NoError(t, err)
	require.Equal(t, agentloop.OpenAIResponses, respSettings.Protocol)
	require.Equal(t, policyPrompt, settings.ApprovalPolicyPrompt)
	require.Equal(t, profile.EgressProfile, settings.EgressProfile)
	askIndex := slices.IndexFunc(settings.Tools, func(def agentloop.ToolDef) bool { return def.Name == "ask_user" })
	require.GreaterOrEqual(t, askIndex, 0)
	require.JSONEq(t, `{"type":"object","properties":{"questions":{"type":"array","minItems":1,"items":{"type":"object","properties":{"question":{"type":"string","minLength":1},"choices":{"type":"array","items":{"type":"string"}},"multiple":{"type":"boolean"}},"required":["question"]}}},"required":["questions"]}`, string(settings.Tools[askIndex].InputSchema))
	require.NoError(t, org.NewStore(pool, nil).SetKV(ctx, orgID, runtime.DefaultHooksKVKey,
		`[{"event":"before_turn","mcp_url":"https://hooks.example.test/mcp","tool_name":"recall"}]`))
	inherited, err := store.Hooks(ctx, input)
	require.NoError(t, err)
	require.Len(t, inherited.Hooks, 1)
	require.Equal(t, "recall", inherited.Hooks[0].ToolName)
	_, err = pool.Exec(ctx, `UPDATE profiles SET hooks_config='[]'::jsonb WHERE id=$1`, profile.ID)
	require.NoError(t, err)
	disabled, err := store.Hooks(ctx, input)
	require.NoError(t, err)
	require.Empty(t, disabled.Hooks)
	_, err = pool.Exec(ctx, `UPDATE profiles SET hooks_config=NULL WHERE id=$1`, profile.ID)
	require.NoError(t, err)

	specialist, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{OrgID: orgID, Slug: "specialist",
		Label: "Specialist", HarnessID: harnesses[0].ID, ModelRoute: "specialist-model", AllowedRoles: []string{"specialist"},
		SubagentPolicy: runtime.SubagentPolicy{Enabled: true, MaxDepth: 3, MaxConcurrent: 8, MaxTotalPerTurn: 20}})
	require.NoError(t, err)
	spawn := agentloop.ToolCall{ID: "spawn-specialist", Arguments: `{"prompt":"check","role":"reviewer","profile_override":"specialist","model_override":"fixture-override","tool_allowlist":["docs/list","other/read"],"timeout_seconds":1}`}
	_, _, err = store.ReserveChild(ctx, TurnInput{SubmitRequest: input}, spawn, crypto.UUIDv7())
	require.ErrorContains(t, err, "caller is not authorized")
	_, err = pool.Exec(ctx, `UPDATE users SET oidc_roles=ARRAY['specialist'] WHERE id=$1`, user)
	require.NoError(t, err)
	narrowed, _, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: input}, spawn, crypto.UUIDv7())
	require.NoError(t, err)
	require.Equal(t, specialist.ID, *narrowed.ProfileID)
	require.NotNil(t, narrowed.ProjectID)
	require.Equal(t, projectID, *narrowed.ProjectID)
	var storedChildProject string
	require.NoError(t, pool.QueryRow(ctx, `SELECT project_id::text FROM chats WHERE id=$1`, narrowed.ChatID).Scan(&storedChildProject))
	require.Equal(t, projectID, storedChildProject)
	require.Equal(t, 30, narrowed.TimeoutSeconds)
	parentWithApproval := input
	parentWithApproval.SubagentApprovalMode = "auto_deny"
	narrowed2, _, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: parentWithApproval}, agentloop.ToolCall{ID: "spawn-approval-resume", Arguments: `{"prompt":"check","mode":"async"}`}, crypto.UUIDv7())
	require.NoError(t, err)
	require.NotNil(t, narrowed2.ParentResume)
	require.Equal(t, "auto_deny", narrowed2.ParentResume.SubagentApprovalMode)
	_, err = pool.Exec(ctx, `UPDATE subagent_runs SET status='completed' WHERE id=$1`, narrowed2.SubagentID)
	require.NoError(t, err)
	// Ancestor depth limit (MaxDepth=1 on root profile) must cap specialist child's looser MaxDepth=3.
	_, _, err = store.ReserveChild(ctx, TurnInput{SubmitRequest: narrowed}, agentloop.ToolCall{ID: "grandchild", Arguments: `{"prompt":"nested"}`}, crypto.UUIDv7())
	require.ErrorContains(t, err, "subagent depth limit reached")
	var role string
	require.NoError(t, pool.QueryRow(ctx, `SELECT role FROM subagent_runs WHERE id=$1`, narrowed.SubagentID).Scan(&role))
	require.Equal(t, "reviewer", role)
	// Bubbled child approvals must read the ancestor thread's chat approval mode override.
	_, err = pool.Exec(ctx, `UPDATE chats SET approval='{"default":"ask"}'::jsonb WHERE id=$1`, chat)
	require.NoError(t, err)
	bubbledSettings, err := store.Settings(ctx, narrowed)
	require.NoError(t, err)
	require.Equal(t, "ask", bubbledSettings.Approval.ChatMode)
	_, err = pool.Exec(ctx, `UPDATE chats SET approval='{}'::jsonb WHERE id=$1`, chat)
	require.NoError(t, err)
	narrowedSettings, err := store.Settings(ctx, narrowed)
	require.NoError(t, err)
	require.Equal(t, "fixture-override", narrowedSettings.Model)
	require.True(t, narrowedSettings.Policy.Allows("docs", "list"))
	require.False(t, narrowedSettings.Policy.Allows("docs", "write"))
	require.False(t, narrowedSettings.Policy.Allows("other", "read"))
	// Ancestor surface exclusions must survive delegation to a child Profile that enables those surfaces.
	restrictedParent := input
	restrictedParent.ParentToolPolicy = &agentloop.ToolPolicy{DisableMachineTools: true, DisableAppTools: true, DisableHistoryTools: true}
	restrictedChild, _, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: restrictedParent}, agentloop.ToolCall{ID: "spawn-restricted-surfaces", Arguments: `{"prompt":"check","profile_override":"specialist"}`}, crypto.UUIDv7())
	require.NoError(t, err)
	restrictedSettings, err := store.Settings(ctx, restrictedChild)
	require.NoError(t, err)
	require.True(t, restrictedSettings.Policy.MachineToolsDisabled())
	require.True(t, restrictedSettings.Policy.AppToolsDisabled())
	require.True(t, restrictedSettings.Policy.HistoryToolsDisabled())
	require.False(t, restrictedSettings.Policy.Allows("guild-machine", "project_read"))
	require.False(t, restrictedSettings.Policy.Allows("guild-tools", "app_publish"))
	require.False(t, restrictedSettings.Policy.Allows("guild-tools", "thread_history"))
	_, err = pool.Exec(ctx, `UPDATE subagent_runs SET status='completed' WHERE id=$1`, restrictedChild.SubagentID)
	require.NoError(t, err)
	target, err := store.ChildTarget(ctx, input, narrowed.SubagentID)
	require.NoError(t, err)
	require.Equal(t, subagentTarget{ChatID: narrowed.ChatID, TurnID: narrowed.MessageID}, target)
	otherParent := input
	otherParent.ChatID = crypto.UUIDv7()
	_, err = store.ChildTarget(ctx, otherParent, narrowed.SubagentID)
	require.ErrorContains(t, err, "does not belong")
	_, err = pool.Exec(ctx, `UPDATE subagent_runs SET status='completed' WHERE id=$1`, narrowed.SubagentID)
	require.NoError(t, err)

	reqID := eventID(turn, "approval")
	require.NoError(t, store.Events(ctx, chat, []Event{
		userEvent(turn, "hello", nil),
		{ID: reqID, Type: "approval_request", RunID: turn, Payload: map[string]any{"type": "approval_request", "runtime_run_id": turn, "call_id": "call-1", "name": "fixture", "arguments": "{}"}},
		{ID: eventID(turn, "decision"), Type: "approval_decision", RequestEventID: reqID, Payload: map[string]any{"type": "approval_decision", "request_id": reqID, "approved": true}},
	}))
	approval, err := store.Runtime.ClaimDispatchApproval(ctx, reqID)
	require.NoError(t, err)
	require.NotNil(t, approval)
	require.True(t, approval.Approved)
	child, async, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: input}, agentloop.ToolCall{ID: "spawn-1", Arguments: `{"prompt":"check","mode":"async"}`}, crypto.UUIDv7())
	require.NoError(t, err)
	require.True(t, async)
	require.NotEmpty(t, child.ChatID)
	require.True(t, child.Unattended)
	require.Equal(t, "judge_or_deny", child.SubagentApprovalMode)
	require.Equal(t, 300, child.TimeoutSeconds)
	childSettings, err := store.Settings(ctx, child)
	require.NoError(t, err)
	require.False(t, slices.ContainsFunc(childSettings.Tools, func(def agentloop.ToolDef) bool { return def.Name == "ask_user" }))
	_, err = store.Admit(ctx, child)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, child, "child-invocation"))
	require.NoError(t, store.Finish(ctx, child, TurnResult{TurnID: child.MessageID, Status: "timed_out"}))
	var childStatus string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM subagent_runs WHERE id=$1`, child.SubagentID).Scan(&childStatus))
	require.Equal(t, "timed_out", childStatus)
	// Legacy context_session_id must be cleared when Restate saves fresh context occupancy.
	_, err = pool.Exec(ctx, `UPDATE chats SET context_session_id='legacy-actor-uid' WHERE id=$1`, chat)
	require.NoError(t, err)
	result := TurnResult{TurnID: turn, Status: "completed", Text: "hi", Occupancy: agentloop.ContextOccupancy{Tokens: 20, ContextLimit: 1000},
		Usage: agentloop.Usage{Model: "fixture-model", TotalTokens: 4, InputTokens: 3, OutputTokens: 1}}
	require.NoError(t, store.Finish(ctx, input, result))
	require.NoError(t, store.Finish(ctx, input, result))
	occ, err := store.Threads.GetContextOccupancy(ctx, orgID, chat)
	require.NoError(t, err)
	require.NotNil(t, occ.Tokens)
	require.Equal(t, 20, *occ.Tokens)
	require.Nil(t, occ.SessionID)
	state, err := store.ColdState(ctx, chat)
	require.NoError(t, err)
	require.EqualValues(t, 20, state.Occupancy.Tokens)
	require.Len(t, state.Messages, 1)
	require.Equal(t, ref.ActorUID, state.Sandbox.ActorUID)
	require.Equal(t, ref.EgressHash, state.Sandbox.EgressHash)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM usage_events WHERE run_id=$1`, turn).Scan(&count))
	require.Equal(t, 1, count)

	routineID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO agent_routines(id,org_id,owner_user_id,created_by_user_id,delivery_chat_id,profile_id,name,kind,schedule,timezone,prompt,delivery)
 VALUES($1,$2,$3,$3,$4,$5,'Fixture','cron','0 0 * * *','UTC','run','thread')`, routineID, orgID, user, chat, profile.ID)
	require.NoError(t, err)
	occurrence := RoutineInput{RoutineID: routineID, OccurrenceID: crypto.UUIDv7(), ScheduledFor: time.Now().UTC()}
	routineTurn, err := store.BeginRoutine(ctx, occurrence, crypto.UUIDv7())
	require.NoError(t, err)
	require.True(t, routineTurn.Ephemeral)
	_, err = store.Admit(ctx, routineTurn)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, routineTurn, "routine-invocation"))
	var runningRoutineID string
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(routine_id::text,'') FROM agent_runs WHERE id=$1`, routineTurn.MessageID).Scan(&runningRoutineID))
	require.Equal(t, routineID, runningRoutineID)
	attachment, err := store.StageMCPAttachment(ctx, routineTurn, mcp.ContentBlock{Type: "image", Data: "AQID", Mime: "image/png"})
	require.NoError(t, err)
	exported := testSandboxAttachmentRoundTrip(t, store, routineTurn)
	result.TurnID = routineTurn.MessageID
	result.Text = "Delivered result"
	require.NoError(t, store.Finish(ctx, routineTurn, result))
	deliveryChat, err := store.FinishRoutine(ctx, occurrence, result)
	require.NoError(t, err)
	require.Equal(t, chat, deliveryChat)
	_, err = store.FinishRoutine(ctx, occurrence, result)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='assistant_message'`, chat).Scan(&count))
	require.Equal(t, 1, count)
	delivered, err := store.Threads.GetAttachment(ctx, orgID, attachment.ID)
	require.NoError(t, err)
	require.Equal(t, chat, delivered.ChatID)
	require.NotNil(t, delivered.EventID)

	deliveredExport, err := store.Threads.GetAttachment(ctx, orgID, exported.ID)
	require.NoError(t, err)
	require.Equal(t, chat, deliveredExport.ChatID)
	require.NotNil(t, deliveredExport.EventID)
	resolved, err := store.ResolveAttachments(ctx, chat, []string{attachment.ID, exported.ID})
	require.NoError(t, err)
	require.Len(t, resolved, 2)
	require.Equal(t, "image/png", resolved[0].ContentType)
	require.Equal(t, "image", resolved[0].Modality)
	require.Equal(t, "report.csv", resolved[1].Filename)
	require.Equal(t, "text/csv", resolved[1].ContentType)
	require.Equal(t, "document", resolved[1].Modality)

	t.Run("hosted approvals and thread naming", func(t *testing.T) {
		testHostedApprovalsAndTitles(t, store, input, policyPrompt)
	})

	t.Run("sync approval modes and timeout limits", func(t *testing.T) {
		profile.SubagentPolicy.SyncApprovalMode = "auto_deny"
		profile.SubagentPolicy.DefaultTimeoutSeconds = 60
		profile.SubagentPolicy.MaxTimeoutSeconds = 120
		_, err := store.Runtime.UpsertProfile(ctx, *profile)
		require.NoError(t, err)
		for index, test := range []struct{ request, want int }{{1, 30}, {999, 120}, {0, 60}} {
			args := fmt.Sprintf(`{"prompt":"child","mode":"sync","timeout_seconds":%d}`, test.request)
			child, async, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: input},
				agentloop.ToolCall{ID: fmt.Sprintf("limits-%d", index), Arguments: args}, crypto.UUIDv7())
			require.NoError(t, err)
			require.False(t, async)
			require.True(t, child.Unattended)
			require.Equal(t, "auto_deny", child.SubagentApprovalMode)
			require.Equal(t, test.want, child.TimeoutSeconds)
			_, err = pool.Exec(ctx, `UPDATE subagent_runs SET status='completed' WHERE id=$1`, child.SubagentID)
			require.NoError(t, err)
		}
	})

	t.Run("headless workload keeps verified roles", func(t *testing.T) {
		profile.AllowedRoles = []string{"mcp:crm:readonly"}
		_, err := store.Runtime.UpsertProfile(ctx, *profile)
		require.NoError(t, err)
		workload := input
		workload.MessageID = crypto.UUIDv7()
		workload.Kind, workload.Unattended = "headless_run", true
		_, err = store.Admit(ctx, workload)
		require.ErrorContains(t, err, "profile access denied")
		workload.Principal = &runtime.PrincipalInfo{OrgID: orgID, UserID: user, PrincipalKind: "workload",
			Role: "bot", IsBot: true, Email: "bot@example.com", OIDCRoles: []string{"mcp:crm:readonly"},
			Teams: []string{"automation"}, CanonicalID: "workload|https://identity.example.test|automation",
		}
		cmd, err := store.Admit(ctx, workload)
		require.NoError(t, err)
		var persisted *runtime.PrincipalInfo
		require.NoError(t, pool.QueryRow(ctx, `SELECT payload->'principal' FROM turn_commands WHERE id=$1`, cmd.ID).Scan(&persisted))
		require.Equal(t, workload.Principal, persisted)
		var recovered SubmitRequest
		require.NoError(t, json.Unmarshal(cmd.Request, &recovered))
		require.Equal(t, persisted, recovered.Principal)
		settings, err := store.Settings(ctx, recovered)
		require.NoError(t, err)
		require.Equal(t, persisted, settings.Principal)
		auth, err := (Deps{Store: store}).auth(ctx, recovered, settings)
		require.NoError(t, err)
		require.True(t, auth.CallerIdentity.IsBot)
		require.Equal(t, "bot", auth.CallerIdentity.Role)
		require.Equal(t, persisted.OIDCRoles, auth.CallerIdentity.Roles)
		require.Equal(t, persisted.Teams, auth.CallerIdentity.Teams)
		hook := hookInput(TurnInput{SubmitRequest: recovered})
		require.Equal(t, persisted.CanonicalID, hook.Principal.CanonicalID)
		require.Equal(t, persisted.PrincipalKind, hook.Principal.PrincipalKind)
	})
}

type approvalTestTools struct{ testGuildTools }

func (approvalTestTools) RequiresToolApproval(context.Context, SubmitRequest, agentloop.ToolCall) (bool, error) {
	return true, nil
}

func testHostedApprovalsAndTitles(t *testing.T, store *PGStore, input SubmitRequest, policyPrompt string) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var titleCalls, judgeCalls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/title" {
			titleCalls.Add(1)
			fmt.Fprint(w, `{"choices":[{"message":{"content":"Fixture Thread Title"}}]}`)
			return
		}
		var req struct {
			Model    string
			Messages []struct{ Role, Content string }
		}
		if !assert.NoError(t, json.Unmarshal(body, &req)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		delta := map[string]any{"content": "answer"}
		tool := func(name, args string) {
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "shared-call-id", "type": "function",
				"function": map[string]string{"name": name, "arguments": args}}}}
		}
		switch {
		case req.Model == "fixture-judge":
			judgeCalls.Add(1)
			if assert.NotEmpty(t, req.Messages) {
				assert.Equal(t, policyPrompt, req.Messages[0].Content)
			}
			delta["content"] = `{"approve":true,"reason":"fixture policy"}`
		case strings.Contains(string(body), "tool succeeded"),
			strings.Contains(string(body), `"role":"tool"`):
		case strings.Contains(string(body), "async child work"):
			assert.NotContains(t, string(body), `"name":"ask_user"`)
			tool("check", "{}")
		case strings.Contains(string(body), "child work"):
			tool("check", "{}")
		case strings.Contains(string(body), "delegate asynchronously"):
			tool("spawn_subagent", `{"prompt":"async child work","mode":"async"}`)
		case strings.Contains(string(body), "delegate work"):
			tool("spawn_subagent", `{"prompt":"child work"}`)
		case strings.Contains(string(body), "judge work"):
			tool("app_call_function", "{}")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
		fmt.Fprintf(w, "data: %s\n\n", raw)
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(model.Close)
	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{Store: store, Subagents: store, GuildTools: approvalTestTools{},
		LLM: agentloop.NewLLMClient(model.URL), ApprovalJudgeModel: "fixture-judge",
		TitleModel: &config.TitleModelConfig{URL: model.URL + "/title", Model: "fixture-title"}}, Config{InteractionTimeout: 10 * time.Second}),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}), restatetest.DisableRestateLogs)
	client := &IngressClient{client: env.Ingress()}
	adapter := &TurnRuntimeAdapter{Ingress: client, Store: store}

	input.ChatID, input.MessageID, input.Text = crypto.UUIDv7(), crypto.UUIDv7(), "delegate work"
	_, err := store.Pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, input.ChatID, input.OrgID, input.UserID)
	require.NoError(t, err)
	_, err = client.Submit(ctx, input.ChatID, input)
	require.NoError(t, err)
	var call, child, childChat, childRun string
	require.Eventually(t, func() bool {
		return store.Pool.QueryRow(ctx, `SELECT e.payload->>'call_id',da.runtime_run_id,s.child_chat_id::text,s.id::text
			FROM thread_events e JOIN dispatch_approvals da ON da.request_event_id=e.id
			JOIN subagent_runs s ON s.id=da.subagent_run_id
			WHERE e.chat_id=$1 AND e.type='approval_request' AND s.status='waiting_approval'
			AND e.payload->>'child_chat_id'=s.child_chat_id::text AND e.payload->>'subagent_run_id'=s.id::text`, input.ChatID).
			Scan(&call, &child, &childChat, &childRun) == nil
	}, 8*time.Second, 20*time.Millisecond)
	require.NotEqual(t, "shared-call-id", call)
	var childRequests int
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='approval_request'`, childChat).Scan(&childRequests))
	require.Zero(t, childRequests)
	require.NoError(t, adapter.RecordApproval(ctx, input.ChatID, call, true))
	require.NoError(t, adapter.ResolveApproval(ctx, input.ChatID, call))
	got, err := client.TurnResult(ctx, child)
	require.NoError(t, err)
	require.Equal(t, "completed", got.Status)
	require.Equal(t, "answer", got.Text)
	got, err = client.TurnResult(ctx, input.MessageID)
	require.NoError(t, err)
	require.Equal(t, "completed", got.Status)
	var approved bool
	var receiptChat string
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT approved, chat_id::text FROM dispatch_approvals WHERE subagent_run_id=$1`, childRun).Scan(&approved, &receiptChat))
	require.True(t, approved)
	require.Equal(t, childChat, receiptChat)
	_, argsHash, err := machines.ArgsHash(map[string]any{})
	require.NoError(t, err)
	claimed, err := gateway.NewStore(store.Pool, nil).ClaimActorToolApproval(ctx, &gateway.CallerIdentity{OrgID: input.OrgID, ChatID: childChat, SubagentRunID: childRun}, "", "", "check", argsHash)
	require.NoError(t, err)
	require.True(t, claimed)
	var title string
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT title FROM chats WHERE id=$1`, input.ChatID).Scan(&title))
	require.Equal(t, "Fixture Thread Title", title)
	require.EqualValues(t, 1, titleCalls.Load())
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT title IS NULL FROM chats WHERE id=$1`, childChat).Scan(&approved))
	require.True(t, approved)

	input.ChatID, input.MessageID, input.Text = crypto.UUIDv7(), crypto.UUIDv7(), "judge work"
	_, err = store.Pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,title) VALUES($1,$2,$3,'Manual title')`, input.ChatID, input.OrgID, input.UserID)
	require.NoError(t, err)
	_, err = client.Submit(ctx, input.ChatID, input)
	require.NoError(t, err)
	got, err = client.TurnResult(ctx, input.MessageID)
	require.NoError(t, err)
	require.Equal(t, "completed", got.Status)
	require.EqualValues(t, 1, judgeCalls.Load())
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT title FROM chats WHERE id=$1`, input.ChatID).Scan(&title))
	require.Equal(t, "Manual title", title)
	require.EqualValues(t, 1, titleCalls.Load())

	input.ChatID, input.MessageID, input.Text = crypto.UUIDv7(), crypto.UUIDv7(), "delegate asynchronously"
	_, err = store.Pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,title) VALUES($1,$2,$3,'Another title')`, input.ChatID, input.OrgID, input.UserID)
	require.NoError(t, err)
	_, err = client.Submit(ctx, input.ChatID, input)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var denied bool
		err := store.Pool.QueryRow(ctx, `SELECT e.payload->>'content'='tool approval denied'
			FROM subagent_runs s JOIN thread_events e ON e.chat_id=s.child_chat_id
			WHERE s.parent_turn_id=$1 AND s.mode='async' AND s.status='completed' AND e.type='tool_result'`, input.MessageID).Scan(&denied)
		return err == nil && denied
	}, 5*time.Second, 20*time.Millisecond)
	var asyncParentRequests int
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='approval_request'`, input.ChatID).Scan(&asyncParentRequests))
	require.Zero(t, asyncParentRequests)
}

func testSandboxAttachmentRoundTrip(t *testing.T, store *PGStore, in SubmitRequest) agentloop.AttachmentRef {
	t.Helper()
	ctx := t.Context()
	mock := subtest.NewMockManager()
	t.Cleanup(func() { require.NoError(t, mock.Close()) })
	const space = "sandbox-test"
	require.NoError(t, mock.EnsureAtespace(ctx, space))
	dataDir := t.TempDir()
	daemon, err := sandboxd.New(dataDir, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	manager := SubstrateSandboxManager{
		Manager: sandboxFixture{mock, daemon}, Artifacts: store,
		Template: substrate.TemplateSpec{Atespace: space, HarnessName: "sandbox", CPUMillicores: 500, MemoryBytes: 512 << 20,
			Image: "example.test/sandbox@sha256:" + strings.Repeat("a", 64), DisableGoldenSnapshot: true},
		Hydrate: store.HydrateAttachment,
	}
	ref, err := manager.Ensure(ctx, TurnInput{SubmitRequest: in}, SandboxRef{})
	require.NoError(t, err)
	run := func(name, arguments string) agentloop.ToolResult {
		t.Helper()
		result, err := manager.Execute(ctx, in, ref, agentloop.ToolCall{Name: name, Arguments: arguments}, name+"-fixture")
		require.NoError(t, err)
		require.False(t, result.IsError, result.Content)
		return result
	}
	const csv = "item,total\nfixture,42\n"
	run("write_file", fmt.Sprintf(`{"path":"generated.csv","content":%q}`, csv))
	upload := run("upload_file", `{"path":"generated.csv","filename":"report.csv","content_type":"text/csv"}`)
	require.Len(t, upload.Attachments, 1)
	exported := upload.Attachments[0]
	require.JSONEq(t, fmt.Sprintf(`{"attachment_id":%q,"filename":"report.csv","content_type":"text/csv","size_bytes":%d,"download_url":%q}`,
		exported.ID, len(csv), "/api/v1/attachments/"+exported.ID), upload.Content)
	var commandID, actorKind string
	require.NoError(t, store.Pool.QueryRow(ctx, `SELECT hosted_command_id::text,author_kind FROM attachments WHERE id=$1 AND org_id=$2 AND chat_id=$3`,
		exported.ID, in.OrgID, in.ChatID).Scan(&commandID, &actorKind))
	require.Equal(t, in.MessageID, commandID)
	require.Equal(t, "agent", actorKind)
	row, err := store.Threads.GetAttachment(ctx, in.OrgID, exported.ID)
	require.NoError(t, err)
	data, err := store.Objects.Get(ctx, row.ObjectKey)
	require.NoError(t, err)
	require.Equal(t, csv, string(data))
	require.Equal(t, upload, run("upload_file", `{"path":"generated.csv"}`))
	run("stage_attachment", fmt.Sprintf(`{"path":"staged.csv","attachment_id":%q}`, exported.ID))
	staged, err := os.ReadFile(filepath.Join(dataDir, "workspace", "staged.csv"))
	require.NoError(t, err)
	require.Equal(t, csv, string(staged))
	return exported
}
