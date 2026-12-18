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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/restatedev/sdk-go"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus/bustest"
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
	"guild.dev/server/pkg/threads"
)

func TestPGStoreExistingSchema(t *testing.T) {
	ctx := t.Context()
	container, err := testcontainers.Run(ctx, "public.ecr.aws/docker/library/postgres:17-alpine",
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
		Label: "Specialist", HarnessID: harnesses[0].ID, ModelRoute: "specialist-model", AllowedTeams: []string{"specialist"},
		SubagentPolicy: runtime.SubagentPolicy{Enabled: true, MaxDepth: 3, MaxConcurrent: 8, MaxTotalPerTurn: 20}})
	require.NoError(t, err)
	spawn := agentloop.ToolCall{ID: "spawn-specialist", Arguments: `{"prompt":"check","role":"reviewer","profile_override":"specialist","model_override":"fixture-override","tool_allowlist":["docs/list","other/read"],"timeout_seconds":1}`}
	_, _, err = store.ReserveChild(ctx, TurnInput{SubmitRequest: input}, spawn, crypto.UUIDv7())
	require.ErrorContains(t, err, "caller is not authorized")
	specialistTeamID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'specialist')`, specialistTeamID, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, specialistTeamID, user)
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
	parentWithApproval.SubagentID = narrowed.SubagentID
	parentWithApproval.SubagentRole = "researcher"
	parentWithApproval.ModelOverride = "fixture-responses"
	narrowed2, _, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: parentWithApproval}, agentloop.ToolCall{ID: "spawn-approval-resume", Arguments: `{"prompt":"check","mode":"async"}`}, crypto.UUIDv7())
	require.NoError(t, err)
	require.NotNil(t, narrowed2.ParentResume)
	require.Equal(t, "auto_deny", narrowed2.ParentResume.SubagentApprovalMode)
	require.Equal(t, parentWithApproval.SubagentID, narrowed2.ParentResume.SubagentID)
	require.Equal(t, "researcher", narrowed2.ParentResume.SubagentRole)
	require.Equal(t, "fixture-responses", narrowed2.ParentResume.ModelOverride)
	resumedSettings, err := store.Settings(ctx, *narrowed2.ParentResume)
	require.NoError(t, err)
	require.Equal(t, "fixture-responses", resumedSettings.Model)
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
	require.False(t, restrictedSettings.Policy.Allows("guild-tools", "thread_search"))
	require.False(t, restrictedSettings.Policy.Allows("guild-tools", "recent_threads"))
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

	t.Run("headless workload keeps verified teams", func(t *testing.T) {
		profile.AllowedTeams = []string{"automation"}
		_, err := store.Runtime.UpsertProfile(ctx, *profile)
		require.NoError(t, err)
		workload := input
		workload.MessageID = crypto.UUIDv7()
		workload.Kind, workload.Unattended = "headless_run", true
		_, err = store.Admit(ctx, workload)
		require.ErrorContains(t, err, "profile access denied")
		workload.Principal = &runtime.PrincipalInfo{OrgID: orgID, UserID: user, PrincipalKind: "workload",
			Role: "bot", IsBot: true, Email: "bot@example.com", OIDCRoles: []string{},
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
		hook := hookInput(TurnInput{SubmitRequest: recovered}, "", "")
		require.Equal(t, persisted.CanonicalID, hook.Principal.CanonicalID)
		require.Equal(t, persisted.PrincipalKind, hook.Principal.PrincipalKind)
	})
	t.Run("hardening fixes", func(t *testing.T) {
		testPGStoreHardeningFixes(t, pool)
	})
	t.Run("compaction state and transactional notify", func(t *testing.T) {
		testPGStoreCompactionStateAndTransactionalNotify(t, pool)
	})
	t.Run("step-scoped subagents and routine delivery", func(t *testing.T) {
		testPGStoreStepScopedSubagentsAndRoutineDelivery(t, pool)
	})
}

type approvalTestTools struct{ testGuildTools }

func (approvalTestTools) RequiresToolApproval(context.Context, SubmitRequest, agentloop.ToolCall) (ToolApprovalRequirement, error) {
	return ToolApprovalRequirement{Required: true}, nil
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
	require.Eventually(t, func() bool {
		var cur *string
		if err := store.Pool.QueryRow(ctx, `SELECT title FROM chats WHERE id=$1`, input.ChatID).Scan(&cur); err != nil || cur == nil {
			return false
		}
		title = *cur
		return title == "Fixture Thread Title"
	}, 5*time.Second, 50*time.Millisecond)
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
	run("write", fmt.Sprintf(`{"path":"generated.csv","content":%q}`, csv))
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

func startTestNotifyCollector(t *testing.T, pool *pgxpool.Pool, channels ...string) func() map[string][]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	b, _ := bustest.Start(t)
	unbind := db.BindBus(pool, b)
	t.Cleanup(unbind)
	hub := db.NewNotifyHub(ctx, b, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(hub.Close)
	require.NoError(t, hub.WaitReady(ctx))

	var mu sync.Mutex
	collected := make(map[string][]string)
	for _, ch := range channels {
		unsub := hub.Subscribe(ch, func(channel, payload string) {
			mu.Lock()
			collected[channel] = append(collected[channel], payload)
			mu.Unlock()
		})
		t.Cleanup(unsub)
	}
	return func() map[string][]string {
		barrierCtx, barrierCancel := context.WithTimeout(ctx, 5*time.Second)
		defer barrierCancel()
		require.NoError(t, hub.Barrier(barrierCtx))
		mu.Lock()
		defer mu.Unlock()
		out := collected
		collected = make(map[string][]string)
		return out
	}
}

func testPGStoreHardeningFixes(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	store := NewPGStore(pool)
	store.Objects = s3.NewMemoryStore()

	orgID := crypto.UUIDv7()
	user := crypto.UUIDv7()
	chat := crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Hardening Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'bob@example.com','x','member')`, user, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, chat, orgID, user)
	require.NoError(t, err)

	// Subscribe via Core NATS NotifyHub on guild_agent_runs, guild_subagent_runs, guild_subagent_tree, guild_chat_status, guild_compaction.
	drainNotifies := startTestNotifyCollector(t, pool, "guild_agent_runs", "guild_subagent_runs", "guild_subagent_tree", "guild_chat_status", "guild_compaction")

	// Non-work profile: user_message denied, but compaction and subagent_result exempted (P2 #4).
	harnesses, err := store.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)
	headlessProfile, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "headless-only", Label: "Headless Only", HarnessID: harnesses[0].ID, ModelRoute: "fixture",
		AvailableInWork: false,
		SubagentPolicy:  runtime.SubagentPolicy{Enabled: true, MaxDepth: 2, MaxConcurrent: 2, MaxTotalPerTurn: 4, AllowedProfiles: []string{"bot-target"}},
	})
	require.NoError(t, err)
	_, err = store.Admit(ctx, SubmitRequest{MessageID: crypto.UUIDv7(), OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &headlessProfile.ID, Kind: "user_message", Text: "blocked"})
	require.Error(t, err)
	compactCmdID := crypto.UUIDv7()
	_, err = store.Admit(ctx, SubmitRequest{MessageID: compactCmdID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &headlessProfile.ID, Kind: "compaction"})
	require.NoError(t, err)
	wakeupCmdID := crypto.UUIDv7()
	_, err = store.Admit(ctx, SubmitRequest{MessageID: wakeupCmdID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &headlessProfile.ID, Kind: "subagent_result", Text: "done"})
	require.NoError(t, err)

	// Headless run sets trigger='manual' (P2 #6) and emits guild_agent_runs (P0 #3).
	headlessRunID := crypto.UUIDv7()
	headlessReq := SubmitRequest{MessageID: headlessRunID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &headlessProfile.ID, Kind: "headless_run", Text: "run"}
	_, err = store.Admit(ctx, headlessReq)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, headlessReq, "runtime:"+headlessRunID))
	// Idempotent retry of SetRunning with same invocation succeeds.
	require.NoError(t, store.SetRunning(ctx, headlessReq, "runtime:"+headlessRunID))
	// Mismatched invocation on non-pending command fails with 409 terminal error (P0 #1).
	err = store.SetRunning(ctx, headlessReq, "runtime:other")
	require.Error(t, err)
	require.EqualValues(t, 409, restate.AsTerminalError(err).Code())

	var trigger string
	require.NoError(t, pool.QueryRow(ctx, `SELECT trigger FROM agent_runs WHERE id=$1`, headlessRunID).Scan(&trigger))
	require.Equal(t, "manual", trigger)
	notifies := drainNotifies()
	require.NotEmpty(t, notifies["guild_agent_runs"])

	// Settings and HookContext resolve full human PrincipalInfo, ProfileSlug, and SubagentRole (P1 #19).
	settings, err := store.Settings(ctx, headlessReq)
	require.NoError(t, err)
	require.NotNil(t, settings.Principal)
	require.Equal(t, "human", settings.Principal.PrincipalKind)
	require.Equal(t, "bob@example.com", settings.Principal.Email)
	require.NotEmpty(t, settings.Principal.CanonicalID)
	require.Equal(t, "headless-only", settings.ProfileSlug)

	// Staged agent attachment is collected onto completing assistant_message with Modality populated (P1 #3, #4).
	staged, err := store.StoreSandboxArtifact(ctx, headlessReq, "export-1", "summary.csv", "text/csv", []byte("a,b\n1,2\n"))
	require.NoError(t, err)
	assistantEventID := crypto.UUIDv7()
	require.NoError(t, store.Events(ctx, chat, []Event{{
		ID: assistantEventID, Type: "assistant_message", RunID: headlessRunID, AttachStaged: true,
		Payload: map[string]any{"type": "assistant_message", "turn": 1, "step": 1, "model": "fixture", "usage": map[string]int64{}, "blocks": []map[string]any{{"type": "text", "text": "attached"}}},
	}}))
	var assistantRaw []byte
	require.NoError(t, pool.QueryRow(ctx, `SELECT payload FROM thread_events WHERE id=$1`, assistantEventID).Scan(&assistantRaw))
	var assistantDoc struct {
		Attachments []agentloop.AttachmentRef `json:"attachments"`
	}
	require.NoError(t, json.Unmarshal(assistantRaw, &assistantDoc))
	require.Len(t, assistantDoc.Attachments, 1)
	require.Equal(t, staged.ID, assistantDoc.Attachments[0].ID)
	require.Equal(t, threads.ModalityOf("text/csv"), assistantDoc.Attachments[0].Modality)
	var boundEventID *string
	require.NoError(t, pool.QueryRow(ctx, `SELECT event_id::text FROM attachments WHERE id=$1`, staged.ID).Scan(&boundEventID))
	require.NotNil(t, boundEventID)
	require.Equal(t, assistantEventID, *boundEventID)

	// Compaction event without task_id still hydrates restate_compaction_tail via restate_compaction_event_id (P1 #7).
	compEventID := eventID(headlessRunID, 1, agentloop.CompactProactive)
	require.NoError(t, store.Events(ctx, chat, []Event{{
		ID: compEventID, Type: "compaction", RunID: headlessRunID,
		CompactionTail: []agentloop.ModelMessage{{Role: "user", Text: "kept tail message"}},
		Payload:        map[string]any{"type": "compaction", "summary": "brief summary", "tokens_before": 500, "reason": "proactive", "model": "fixture"},
	}}))
	hydrated, err := store.Hydrate(ctx, chat)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(hydrated, func(m agentloop.ModelMessage) bool {
		return m.Role == "user" && m.Text == "kept tail message"
	}), "Hydrate must restore restate_compaction_tail without task_id in compaction payload")

	// Bot/workload profile_override checks verified token teams before clearing Principal (P1 #17),
	// ReserveChild emits subagent notifies (P0 #3), and FailChild marks row failed (P1 #18).
	restricted, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "bot-target", Label: "Bot Target", HarnessID: harnesses[0].ID, ModelRoute: "fixture", AllowedTeams: []string{"bot-special-team"},
	})
	require.NoError(t, err)
	_ = restricted
	botParent := TurnInput{SubmitRequest: SubmitRequest{
		MessageID: headlessRunID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &headlessProfile.ID,
		Principal: &runtime.PrincipalInfo{OrgID: orgID, UserID: user, PrincipalKind: "workload", IsBot: true, Role: "bot", Teams: []string{"bot-special-team"}},
	}}
	botChild, _, err := store.ReserveChild(ctx, botParent, agentloop.ToolCall{ID: "bot-spawn", Arguments: `{"prompt":"work","role":"analyst","profile_override":"bot-target"}`}, crypto.UUIDv7())
	require.NoError(t, err)
	require.Equal(t, "analyst", botChild.SubagentRole)
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_subagent_runs"])
	require.NotEmpty(t, notifies["guild_subagent_tree"])

	require.NoError(t, store.FailChild(ctx, botChild.SubagentID, "submit failed"))
	var subStatus string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM subagent_runs WHERE id=$1`, botChild.SubagentID).Scan(&subStatus))
	require.Equal(t, "failed", subStatus)
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_subagent_runs"])

	// Transactional Finish of a compaction command emits guild_chat_status (generating: false, settled_turn_id) + guild_compaction.
	compFinishReq := SubmitRequest{MessageID: compactCmdID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &headlessProfile.ID, Kind: "compaction"}
	require.NoError(t, store.Finish(ctx, headlessReq, TurnResult{TurnID: headlessRunID, Status: "completed"}))
	_ = drainNotifies()
	require.NoError(t, store.SetRunning(ctx, compFinishReq, "runtime:"+compactCmdID))
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_compaction"])
	require.NoError(t, store.Finish(ctx, compFinishReq, TurnResult{TurnID: compactCmdID, Status: "completed"}))
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_chat_status"])
	require.NotEmpty(t, notifies["guild_compaction"])
	require.True(t, slices.ContainsFunc(notifies["guild_chat_status"], func(raw string) bool {
		return strings.Contains(raw, `"generating":false`) && strings.Contains(raw, compactCmdID)
	}))

	// FinishRoutine: empty success skips posting, scheduled failure posts system_message, manual failure does not post, manual success resets consecutive_failures (P1 #20).
	routineChat := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, routineChat, orgID, user)
	require.NoError(t, err)
	routineID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO agent_routines(id,org_id,owner_user_id,created_by_user_id,delivery_chat_id,profile_id,name,kind,schedule,timezone,prompt,delivery)
		VALUES($1,$2,$3,$3,$4,$5,'Daily Check','cron','0 0 * * *','UTC','run','thread')`, routineID, orgID, user, routineChat, headlessProfile.ID)
	require.NoError(t, err)

	// 1. Empty success skips assistant_message.
	emptyOcc := RoutineInput{RoutineID: routineID, OccurrenceID: crypto.UUIDv7(), Scheduled: true, ScheduledFor: time.Now().UTC()}
	emptyTurn, err := store.BeginRoutine(ctx, emptyOcc, crypto.UUIDv7())
	require.NoError(t, err)
	require.False(t, emptyTurn.ManualTrigger)
	_, err = store.FinishRoutine(ctx, emptyOcc, TurnResult{TurnID: emptyTurn.MessageID, Status: "completed", Text: "   "})
	require.NoError(t, err)
	var msgCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1`, routineChat).Scan(&msgCount))
	require.Equal(t, 0, msgCount)

	// 2. Manual failure does not post system_message and sets trigger='manual' on SetRunning.
	manualFailOcc := RoutineInput{RoutineID: routineID, OccurrenceID: crypto.UUIDv7(), Scheduled: false, ScheduledFor: time.Now().UTC()}
	manualFailTurn, err := store.BeginRoutine(ctx, manualFailOcc, crypto.UUIDv7())
	require.NoError(t, err)
	require.True(t, manualFailTurn.ManualTrigger)
	_, err = store.Admit(ctx, manualFailTurn)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, manualFailTurn, "runtime:"+manualFailTurn.MessageID))
	require.NoError(t, pool.QueryRow(ctx, `SELECT trigger FROM agent_runs WHERE id=$1`, manualFailTurn.MessageID).Scan(&trigger))
	require.Equal(t, "manual", trigger)
	_, err = store.FinishRoutine(ctx, manualFailOcc, TurnResult{TurnID: manualFailTurn.MessageID, Status: "failed", Error: "manual boom"})
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1`, routineChat).Scan(&msgCount))
	require.Equal(t, 0, msgCount)

	// 3. Scheduled failure posts system_message and increments consecutive_failures.
	schedFailOcc := RoutineInput{RoutineID: routineID, OccurrenceID: crypto.UUIDv7(), Scheduled: true, ScheduledFor: time.Now().UTC().Add(time.Minute)}
	_, err = store.BeginRoutine(ctx, schedFailOcc, crypto.UUIDv7())
	require.NoError(t, err)
	_, err = store.FinishRoutine(ctx, schedFailOcc, TurnResult{TurnID: crypto.UUIDv7(), Status: "failed", Error: "sched boom"})
	require.NoError(t, err)
	var evType, evContent string
	require.NoError(t, pool.QueryRow(ctx, `SELECT type, payload->>'content' FROM thread_events WHERE chat_id=$1 ORDER BY seq DESC LIMIT 1`, routineChat).Scan(&evType, &evContent))
	require.Equal(t, "system_message", evType)
	require.Contains(t, evContent, "Daily Check")
	var failures int
	require.NoError(t, pool.QueryRow(ctx, `SELECT consecutive_failures FROM agent_routines WHERE id=$1`, routineID).Scan(&failures))
	require.Equal(t, 1, failures)

	// 4. Manual success resets consecutive_failures to 0.
	manualOKOcc := RoutineInput{RoutineID: routineID, OccurrenceID: crypto.UUIDv7(), Scheduled: false, ScheduledFor: time.Now().UTC().Add(2 * time.Minute)}
	_, err = store.BeginRoutine(ctx, manualOKOcc, crypto.UUIDv7())
	require.NoError(t, err)
	_, err = store.FinishRoutine(ctx, manualOKOcc, TurnResult{TurnID: crypto.UUIDv7(), Status: "completed", Text: "all green"})
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT consecutive_failures FROM agent_routines WHERE id=$1`, routineID).Scan(&failures))
	require.Equal(t, 0, failures)

	// AnswerQuestion rejects unknown question_request on chat (P2 #3).
	adapter := &TurnRuntimeAdapter{Store: store}
	err = adapter.AnswerQuestion(ctx, chat, crypto.UUIDv7(), [][]string{{"a"}})
	require.Error(t, err)
	var apiErr *threads.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, 404, apiErr.Status)

	// SetRunning fails on archived chat (P0 #1) and emits no phantom PG NOTIFY on rollback.
	archivedChat := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, archivedChat, orgID, user)
	require.NoError(t, err)
	archivedReq := SubmitRequest{MessageID: crypto.UUIDv7(), OrgID: orgID, UserID: user, ChatID: archivedChat, ProfileID: &headlessProfile.ID, Kind: "headless_run", Text: "x"}
	_, err = store.Admit(ctx, archivedReq)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE chats SET archived_at=now() WHERE id=$1`, archivedChat)
	require.NoError(t, err)
	_ = drainNotifies()
	err = store.SetRunning(ctx, archivedReq, "runtime:"+archivedReq.MessageID)
	require.Error(t, err)
	require.EqualValues(t, 409, restate.AsTerminalError(err).Code())
	require.Empty(t, drainNotifies(), "rolled-back SetRunning must not emit PG NOTIFY")
}

func testPGStoreCompactionStateAndTransactionalNotify(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	store := NewPGStore(pool)
	// Nil Ingress proves zero Restate GetState dependency.
	adapter := &TurnRuntimeAdapter{Store: store}

	orgID := crypto.UUIDv7()
	user := crypto.UUIDv7()
	chat := crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'PG Compaction Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'charlie@example.com','x','member')`, user, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, chat, orgID, user)
	require.NoError(t, err)
	harnesses, err := store.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)
	profile, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "default", Label: "Default", HarnessID: harnesses[0].ID, ModelRoute: "fixture",
		AvailableInWork: true, IsDefaultThread: true,
	})
	require.NoError(t, err)

	drainNotifies := startTestNotifyCollector(t, pool, "guild_chat_status", "guild_compaction", "guild_turn_queue", "guild_thread_committed")

	// 1. Idle thread: CompactionAvailable=true, IsCompacting=false.
	require.True(t, adapter.CompactionAvailable(ctx, chat))
	require.False(t, adapter.IsCompacting(ctx, chat))
	require.False(t, adapter.CompactionAvailable(ctx, "not-a-uuid"))
	require.False(t, adapter.IsCompacting(ctx, "not-a-uuid"))

	// 2. Pending & running user turn disables CompactionAvailable while keeping IsCompacting=false.
	turnID := crypto.UUIDv7()
	turnReq := SubmitRequest{MessageID: turnID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &profile.ID, Kind: "user_message", Text: "hi"}
	_, err = store.Admit(ctx, turnReq)
	require.NoError(t, err)
	require.False(t, adapter.CompactionAvailable(ctx, chat))
	require.False(t, adapter.IsCompacting(ctx, chat))
	require.NoError(t, store.SetRunning(ctx, turnReq, "runtime:"+turnID))
	require.False(t, adapter.CompactionAvailable(ctx, chat))
	require.False(t, adapter.IsCompacting(ctx, chat))
	_ = drainNotifies()

	// 3. Assistant step event emits structured guild_thread_committed with turn_id/step; failed Events rolls back with zero notify.
	badAttachment := crypto.UUIDv7()
	err = store.Events(ctx, chat, []Event{{
		ID: crypto.UUIDv7(), Type: "user_message",
		Payload: map[string]any{"type": "user_message", "content": "x", "attachments": []agentloop.AttachmentRef{{ID: badAttachment}}},
	}})
	require.Error(t, err)
	require.Empty(t, drainNotifies(), "rolled-back Events must not emit PG NOTIFY")

	require.NoError(t, store.Events(ctx, chat, []Event{{
		ID: eventID(turnID, 1, "assistant"), Type: "assistant_message", RunID: turnID,
		Payload: map[string]any{"type": "assistant_message", "turn": 1, "step": 1, "model": "fixture", "usage": map[string]int64{}, "blocks": []map[string]any{{"type": "text", "text": "hello"}}},
	}}))
	notifies := drainNotifies()
	require.Len(t, notifies["guild_thread_committed"], 1)
	var committed struct {
		ChatID    string `json:"chat_id"`
		TurnID    string `json:"turn_id"`
		Step      int    `json:"step"`
		EventType string `json:"event_type"`
	}
	require.NoError(t, json.Unmarshal([]byte(notifies["guild_thread_committed"][0]), &committed))
	require.Equal(t, chat, committed.ChatID)
	require.Equal(t, turnID, committed.TurnID)
	require.Equal(t, 1, committed.Step)
	require.Equal(t, "assistant_message", committed.EventType)

	// 4. Finishing the turn restores CompactionAvailable=true immediately upon commit.
	require.NoError(t, store.Finish(ctx, turnReq, TurnResult{TurnID: turnID, Status: "completed", Text: "hello"}))
	require.True(t, adapter.CompactionAvailable(ctx, chat))
	require.False(t, adapter.IsCompacting(ctx, chat))
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_chat_status"])
	require.True(t, slices.ContainsFunc(notifies["guild_chat_status"], func(raw string) bool {
		return strings.Contains(raw, `"generating":false`) && strings.Contains(raw, `"settled_turn_id":"`+turnID+`"`)
	}))

	// 5. Compaction admit -> running -> finish (noop / zero ContextLimit) flips IsCompacting and emits guild_compaction transactionally.
	compID := crypto.UUIDv7()
	compReq := SubmitRequest{MessageID: compID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &profile.ID, Kind: "compaction"}
	_, err = store.Admit(ctx, compReq)
	require.NoError(t, err)
	require.True(t, adapter.IsCompacting(ctx, chat))
	require.False(t, adapter.CompactionAvailable(ctx, chat))
	_ = drainNotifies()

	require.NoError(t, store.SetRunning(ctx, compReq, "runtime:"+compID))
	require.True(t, adapter.IsCompacting(ctx, chat))
	require.False(t, adapter.CompactionAvailable(ctx, chat))
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_compaction"])

	require.NoError(t, store.Finish(ctx, compReq, TurnResult{TurnID: compID, Status: "completed"}))
	require.False(t, adapter.IsCompacting(ctx, chat))
	require.True(t, adapter.CompactionAvailable(ctx, chat))
	notifies = drainNotifies()
	require.NotEmpty(t, notifies["guild_compaction"])
	require.NotEmpty(t, notifies["guild_chat_status"])

	// 6. Archived or deleted chat reports CompactionAvailable=false.
	_, err = pool.Exec(ctx, `UPDATE chats SET archived_at=now() WHERE id=$1`, chat)
	require.NoError(t, err)
	require.False(t, adapter.CompactionAvailable(ctx, chat))
	_, err = pool.Exec(ctx, `UPDATE chats SET archived_at=NULL, deleted_at=now() WHERE id=$1`, chat)
	require.NoError(t, err)
	require.False(t, adapter.CompactionAvailable(ctx, chat))
}

func testPGStoreStepScopedSubagentsAndRoutineDelivery(t *testing.T, pool *pgxpool.Pool) {
	ctx := t.Context()
	store := NewPGStore(pool)

	orgID := crypto.UUIDv7()
	user := crypto.UUIDv7()
	projectID := crypto.UUIDv7()
	chat := crypto.UUIDv7()
	parentTurnID := crypto.UUIDv7()

	_, err := pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Routine And Subagent Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'dana@example.com','fixture','member')`, user, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO machines(machine_id,org_id,user_id,label) VALUES('mach-routine',$1,$2,'Workstation')`, orgID, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO projects(id,org_id,user_id,name,folder,machine_id) VALUES($1,$2,$3,'Project Alpha','/workspace','mach-routine')`, projectID, orgID, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,project_id) VALUES($1,$2,$3,$4)`, chat, orgID, user, projectID)
	require.NoError(t, err)

	harnesses, err := store.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)
	profile, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "general", Label: "General", HarnessID: harnesses[0].ID, ModelRoute: "fixture-model",
		IsDefaultThread: true, IsDefaultRoutine: true, AvailableInWork: true,
		SubagentPolicy: runtime.SubagentPolicy{Enabled: true, MaxDepth: 2, MaxConcurrent: 4, MaxTotalPerTurn: 10},
	})
	require.NoError(t, err)

	// 1. ReserveChild step-scoping: same parent.MessageID + same call.ID at Step 1 vs Step 2
	// creates two distinct subagent runs, while replaying Step 1 deduplicates to the first run.
	parentBase := SubmitRequest{MessageID: parentTurnID, OrgID: orgID, UserID: user, ChatID: chat, ProfileID: &profile.ID, Kind: "user_message", Text: "delegate"}
	_, err = store.Admit(ctx, parentBase)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, parentBase, "runtime:"+parentTurnID))
	call := agentloop.ToolCall{ID: "call_1", Arguments: `{"prompt":"check step","mode":"sync"}`}

	step1Parent := TurnInput{SubmitRequest: parentBase, Step: 1}
	step2Parent := TurnInput{SubmitRequest: parentBase, Step: 2}

	child1, _, err := store.ReserveChild(ctx, step1Parent, call, crypto.UUIDv7())
	require.NoError(t, err)
	child2, _, err := store.ReserveChild(ctx, step2Parent, call, crypto.UUIDv7())
	require.NoError(t, err)
	require.NotEqual(t, child1.SubagentID, child2.SubagentID, "Step 1 and Step 2 with same call.ID must create distinct subagent runs")
	require.NotEqual(t, child1.ChatID, child2.ChatID)

	replay1, _, err := store.ReserveChild(ctx, step1Parent, call, crypto.UUIDv7())
	require.NoError(t, err)
	require.Equal(t, child1.SubagentID, replay1.SubagentID, "replaying Step 1 with same call.ID must deduplicate to first run")
	require.Equal(t, child1.ChatID, replay1.ChatID)

	var reqID1, reqID2 string
	require.NoError(t, pool.QueryRow(ctx, `SELECT request_id FROM subagent_runs WHERE id=$1`, child1.SubagentID).Scan(&reqID1))
	require.NoError(t, pool.QueryRow(ctx, `SELECT request_id FROM subagent_runs WHERE id=$1`, child2.SubagentID).Scan(&reqID2))
	require.Equal(t, "step:1:call_1", reqID1)
	require.Equal(t, "step:2:call_1", reqID2)

	// 2. BeginRoutine project and approval-policy inheritance from active delivery thread, preserved on retry.
	_, err = pool.Exec(ctx, `UPDATE users SET approval = '{"default":"full_access"}'::jsonb WHERE id=$1`, user)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE chats SET approval = '{"default":"deny"}'::jsonb WHERE id=$1`, chat)
	require.NoError(t, err)
	threadRoutineID := crypto.UUIDv7()
	const routinePrompt = "Check open build failures"
	_, err = pool.Exec(ctx, `INSERT INTO agent_routines(id,org_id,owner_user_id,created_by_user_id,delivery_chat_id,profile_id,name,kind,schedule,timezone,prompt,delivery)
		VALUES($1,$2,$3,$3,$4,$5,'Build Watch','cron','0 9 * * *','Asia/Dubai',$6,'thread')`,
		threadRoutineID, orgID, user, chat, profile.ID, routinePrompt)
	require.NoError(t, err)

	occ1 := RoutineInput{RoutineID: threadRoutineID, OccurrenceID: crypto.UUIDv7(), Scheduled: true, ScheduledFor: time.Now().UTC()}
	turn1, err := store.BeginRoutine(ctx, occ1, crypto.UUIDv7())
	require.NoError(t, err)
	require.NotNil(t, turn1.ProjectID)
	require.Equal(t, projectID, *turn1.ProjectID)
	require.Equal(t, chat, turn1.DeliveryChatID)
	require.Equal(t, "Build Watch", turn1.RoutineName)
	require.Equal(t, "Asia/Dubai", turn1.RoutineTimezone)
	require.Equal(t, "thread", turn1.RoutineDelivery)
	require.Equal(t, routinePrompt, turn1.Text)

	routineSettings, err := store.Settings(ctx, turn1)
	require.NoError(t, err)
	require.Equal(t, "deny", routineSettings.Approval.ChatMode)
	require.Equal(t, "full_access", routineSettings.Approval.UserDefault)

	var runChatProject, runChatParent string
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(project_id::text,''), COALESCE(parent_chat_id::text,'') FROM chats WHERE id=$1`, turn1.ChatID).Scan(&runChatProject, &runChatParent))
	require.Equal(t, projectID, runChatProject)
	require.Equal(t, chat, runChatParent)

	// Retry BeginRoutine on the same occurrence preserves project_id and delivery_chat_id.
	turn1Retry, err := store.BeginRoutine(ctx, occ1, turn1.MessageID)
	require.NoError(t, err)
	require.NotNil(t, turn1Retry.ProjectID)
	require.Equal(t, projectID, *turn1Retry.ProjectID)
	require.Equal(t, chat, turn1Retry.DeliveryChatID)
	require.Equal(t, "Build Watch", turn1Retry.RoutineName)
	require.Equal(t, "Asia/Dubai", turn1Retry.RoutineTimezone)
	require.Equal(t, "thread", turn1Retry.RoutineDelivery)

	// 3. FinishRoutine NO_REPLY suppression on thread-mode routine: no assistant message posted, deliveredChat == "".
	var beforeCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1`, chat).Scan(&beforeCount))
	delivered, err := store.FinishRoutine(ctx, occ1, TurnResult{TurnID: turn1.MessageID, Status: "completed", Text: "NO_REPLY"})
	require.NoError(t, err)
	require.Empty(t, delivered)
	var eventCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1`, chat).Scan(&eventCount))
	require.Equal(t, beforeCount, eventCount)

	// Backtick-wrapped lowercase no_reply is also suppressed.
	occ2 := RoutineInput{RoutineID: threadRoutineID, OccurrenceID: crypto.UUIDv7(), Scheduled: true, ScheduledFor: time.Now().UTC().Add(time.Minute)}
	turn2, err := store.BeginRoutine(ctx, occ2, crypto.UUIDv7())
	require.NoError(t, err)
	delivered, err = store.FinishRoutine(ctx, occ2, TurnResult{TurnID: turn2.MessageID, Status: "completed", Text: "  `no_reply`\n"})
	require.NoError(t, err)
	require.Empty(t, delivered)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1`, chat).Scan(&eventCount))
	require.Equal(t, beforeCount, eventCount)

	// 4. FinishRoutine NO_REPLY suppression on new_chat routine: no delivery chat created, deliveredChat == "".
	newChatRoutineID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO agent_routines(id,org_id,owner_user_id,created_by_user_id,profile_id,name,kind,schedule,timezone,prompt,delivery)
		VALUES($1,$2,$3,$3,$4,'Alert Watch','cron','*/15 * * * *','UTC','Check alerts','new_chat')`,
		newChatRoutineID, orgID, user, profile.ID)
	require.NoError(t, err)

	var nonInternalBefore int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM chats WHERE org_id=$1 AND user_id=$2 AND NOT internal`, orgID, user).Scan(&nonInternalBefore))

	silentNewOcc := RoutineInput{RoutineID: newChatRoutineID, OccurrenceID: crypto.UUIDv7(), Scheduled: true, ScheduledFor: time.Now().UTC()}
	silentNewTurn, err := store.BeginRoutine(ctx, silentNewOcc, crypto.UUIDv7())
	require.NoError(t, err)
	require.Equal(t, "new_chat", silentNewTurn.RoutineDelivery)
	require.Empty(t, silentNewTurn.DeliveryChatID)

	delivered, err = store.FinishRoutine(ctx, silentNewOcc, TurnResult{TurnID: silentNewTurn.MessageID, Status: "completed", Text: "NO_REPLY"})
	require.NoError(t, err)
	require.Empty(t, delivered)
	var nonInternalAfter int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM chats WHERE org_id=$1 AND user_id=$2 AND NOT internal`, orgID, user).Scan(&nonInternalAfter))
	require.Equal(t, nonInternalBefore, nonInternalAfter, "silent new_chat run must not create a delivery thread")

	// Non-silent new_chat run creates a delivery thread, posts one message, and retry returns the same deliveredChat.
	alertOcc := RoutineInput{RoutineID: newChatRoutineID, OccurrenceID: crypto.UUIDv7(), Scheduled: true, ScheduledFor: time.Now().UTC().Add(15 * time.Minute)}
	alertTurn, err := store.BeginRoutine(ctx, alertOcc, crypto.UUIDv7())
	require.NoError(t, err)
	delivered, err = store.FinishRoutine(ctx, alertOcc, TurnResult{TurnID: alertTurn.MessageID, Status: "completed", Text: "Alert: latency high"})
	require.NoError(t, err)
	require.NotEmpty(t, delivered)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM chats WHERE org_id=$1 AND user_id=$2 AND NOT internal`, orgID, user).Scan(&nonInternalAfter))
	require.Equal(t, nonInternalBefore+1, nonInternalAfter)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='assistant_message'`, delivered).Scan(&eventCount))
	require.Equal(t, 1, eventCount)

	retryDelivered, err := store.FinishRoutine(ctx, alertOcc, TurnResult{TurnID: alertTurn.MessageID, Status: "completed", Text: "Alert: latency high"})
	require.NoError(t, err)
	require.Equal(t, delivered, retryDelivered)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='assistant_message'`, delivered).Scan(&eventCount))
	require.Equal(t, 1, eventCount)

	// GetRoutine returns the persisted Routine row and (nil, nil) for missing IDs.
	gotRoutine, err := store.GetRoutine(ctx, threadRoutineID)
	require.NoError(t, err)
	require.NotNil(t, gotRoutine)
	require.Equal(t, threadRoutineID, gotRoutine.ID)
	missingRoutine, err := store.GetRoutine(ctx, crypto.UUIDv7())
	require.NoError(t, err)
	require.Nil(t, missingRoutine)

	// 5. Subagent parent receiving two separate async child deliveries while idle:
	// PGStore.Admit deduplicates by DeliveringSubagentID, not the resumed parent's
	// own SubagentID, so both children wake the parent cleanly.
	parentSubID := child1.SubagentID
	parentSubagentChat := child1.ChatID
	_, err = store.Admit(ctx, child1)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, child1, "runtime:"+child1.MessageID))

	grandchildCall1 := agentloop.ToolCall{ID: "gc_1", Arguments: `{"prompt":"gc1","mode":"async"}`}
	grandchildCall2 := agentloop.ToolCall{ID: "gc_2", Arguments: `{"prompt":"gc2","mode":"async"}`}
	gc1, _, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: child1, Step: 1}, grandchildCall1, crypto.UUIDv7())
	require.NoError(t, err)
	require.NotNil(t, gc1.ParentResume)
	require.Greater(t, gc1.ParentResume.TimeoutSeconds, 0, "async parent resume must preserve a positive execution timeout")
	gc2, _, err := store.ReserveChild(ctx, TurnInput{SubmitRequest: child1, Step: 1}, grandchildCall2, crypto.UUIDv7())
	require.NoError(t, err)

	// Complete child1's initial turn so it transitions to 'completed' before waking on gc1.
	require.NoError(t, store.Finish(ctx, child1, TurnResult{TurnID: child1.MessageID, Status: "completed", Text: "initial summary"}))
	var parentSubStatus string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM subagent_runs WHERE id=$1`, parentSubID).Scan(&parentSubStatus))
	require.Equal(t, "completed", parentSubStatus)

	req1 := SubmitRequest{
		ChatID:               parentSubagentChat,
		OrgID:                orgID,
		UserID:               user,
		ProfileID:            &profile.ID,
		MessageID:            gc1.SubagentID,
		Kind:                 "subagent_result",
		SubagentID:           parentSubID,
		DeliveringSubagentID: gc1.SubagentID,
		Text:                 "Subagent gc1 completed: alpha",
	}
	cmd1, err := store.Admit(ctx, req1)
	require.NoError(t, err)
	require.Equal(t, gc1.SubagentID, cmd1.ID)

	// Starting the resumed continuation marks subagent_runs active ('running', completed_at NULL)
	// until the continuation settles in Finish.
	require.NoError(t, store.SetRunning(ctx, req1, "runtime:"+req1.MessageID))
	var resumedCompletedAt *time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT status, completed_at FROM subagent_runs WHERE id=$1`, parentSubID).Scan(&parentSubStatus, &resumedCompletedAt))
	require.Equal(t, "running", parentSubStatus)
	require.Nil(t, resumedCompletedAt)
	require.NoError(t, store.Finish(ctx, req1, TurnResult{TurnID: req1.MessageID, Status: "completed", Text: "resumed summary"}))
	var resumedResultText string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status, COALESCE(result_text,''), completed_at FROM subagent_runs WHERE id=$1`, parentSubID).Scan(&parentSubStatus, &resumedResultText, &resumedCompletedAt))
	require.Equal(t, "completed", parentSubStatus)
	require.Equal(t, "resumed summary", resumedResultText)
	require.NotNil(t, resumedCompletedAt)

	req2 := SubmitRequest{
		ChatID:               parentSubagentChat,
		OrgID:                orgID,
		UserID:               user,
		ProfileID:            &profile.ID,
		MessageID:            gc2.SubagentID,
		Kind:                 "subagent_result",
		SubagentID:           parentSubID,
		DeliveringSubagentID: gc2.SubagentID,
		Text:                 "Subagent gc2 completed: beta",
	}
	cmd2, err := store.Admit(ctx, req2)
	require.NoError(t, err)
	require.Equal(t, gc2.SubagentID, cmd2.ID)
	require.NotEqual(t, cmd1.ID, cmd2.ID, "second async child delivery must not collide with first")

	// Re-admitting gc1 with a fresh MessageID still deduplicates by (chat_id, gc1.SubagentID).
	req1Dup := req1
	req1Dup.MessageID = crypto.UUIDv7()
	cmd1Dup, err := store.Admit(ctx, req1Dup)
	require.NoError(t, err)
	require.Equal(t, cmd1.ID, cmd1Dup.ID)

	var subagentRunID1, subagentRunID2 string
	require.NoError(t, pool.QueryRow(ctx, `SELECT subagent_run_id::text FROM turn_commands WHERE id=$1`, cmd1.ID).Scan(&subagentRunID1))
	require.NoError(t, pool.QueryRow(ctx, `SELECT subagent_run_id::text FROM turn_commands WHERE id=$1`, cmd2.ID).Scan(&subagentRunID2))
	require.Equal(t, gc1.SubagentID, subagentRunID1)
	require.Equal(t, gc2.SubagentID, subagentRunID2)

	// 6. ChildTarget resolves the live continuation turn ID rather than the stale initial child-turn ID,
	// and SteerSubagent sends an empty TurnID so EnqueueSteer targets the active continuation turn.
	require.NoError(t, store.SetRunning(ctx, req2, "runtime:"+req2.MessageID))
	target, err := store.ChildTarget(ctx, parentBase, parentSubID)
	require.NoError(t, err)
	require.Equal(t, parentSubagentChat, target.ChatID)
	require.Equal(t, req2.MessageID, target.TurnID)

	var steerPath string
	var steerBody SteerInput
	steerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		steerPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &steerBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("null"))
	}))
	defer steerSrv.Close()
	steerAdapter := &TurnRuntimeAdapter{Ingress: NewIngressClient(steerSrv.URL), Store: store}
	require.NoError(t, steerAdapter.SteerSubagent(ctx, parentSubID, "adjust continuation"))
	require.Equal(t, "/"+chatService+"/"+parentSubagentChat+"/EnqueueSteer", steerPath)
	require.Empty(t, steerBody.TurnID)
	require.Equal(t, "adjust continuation", steerBody.Text)

	require.NoError(t, store.Finish(ctx, req2, TurnResult{TurnID: req2.MessageID, Status: "completed", Text: "done"}))

	// 7. AnswerQuestion rejects already-settled (including timed-out) questions with 409 Conflict.
	qReqID := crypto.UUIDv7()
	require.NoError(t, store.Events(ctx, chat, []Event{
		{ID: qReqID, Type: "question_request", Payload: map[string]any{"type": "question_request", "request_id": qReqID, "questions": []any{}}},
		{ID: eventID(qReqID, "answer"), Type: "question_answer", Payload: map[string]any{"type": "question_answer", "request_id": qReqID, "answers": [][]string{}, "timed_out": true}},
	}))
	qAdapter := &TurnRuntimeAdapter{Store: store}
	qErr := qAdapter.AnswerQuestion(ctx, chat, qReqID, [][]string{{"late"}})
	var qAPIErr *threads.APIError
	require.ErrorAs(t, qErr, &qAPIErr)
	require.Equal(t, 409, qAPIErr.Status)

	// 8. Legacy pre-Restate turn_commands reconciliation settles legacy running rows without
	// touching active Restate commands, and surfaces legacy pending rows for transfer.
	legacyChat := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id,generating) VALUES($1,$2,$3,$4,true)`, legacyChat, orgID, user, profile.ID)
	require.NoError(t, err)
	legacyRunID := crypto.UUIDv7()
	legacyPendingID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO turn_commands(id,org_id,user_id,chat_id,kind,profile_id,request,payload,status,invocation_id)
		VALUES($1,$2,$3,$4,'user_message',$5,'{"messages":[{"role":"user","content":"old"}]}'::jsonb,'{"user_text":"old"}'::jsonb,'running','sub:178635')`,
		legacyRunID, orgID, user, legacyChat, profile.ID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO turn_commands(id,org_id,user_id,chat_id,kind,profile_id,request,payload,status)
		VALUES($1,$2,$3,$4,'user_message',$5,'{"messages":[{"role":"user","content":"queued"}]}'::jsonb,'{"user_text":"queued"}'::jsonb,'pending')`,
		legacyPendingID, orgID, user, legacyChat, profile.ID)
	require.NoError(t, err)

	// Active Restate command on another chat must remain untouched.
	restateChat := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id) VALUES($1,$2,$3,$4)`, restateChat, orgID, user, profile.ID)
	require.NoError(t, err)
	restateTurn := SubmitRequest{MessageID: crypto.UUIDv7(), OrgID: orgID, UserID: user, ChatID: restateChat, ProfileID: &profile.ID, Kind: "user_message", Text: "live restate"}
	_, err = store.Admit(ctx, restateTurn)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, restateTurn, "runtime:"+restateTurn.MessageID))

	settledCount, err := store.SettleLegacyRunningCommands(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, settledCount)
	var legacyRunStatus, restateRunStatus string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id=$1`, legacyRunID).Scan(&legacyRunStatus))
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id=$1`, restateTurn.MessageID).Scan(&restateRunStatus))
	require.Equal(t, "cancelled", legacyRunStatus)
	require.Equal(t, "running", restateRunStatus)

	pendingLegacy, err := store.ListLegacyPendingCommands(ctx)
	require.NoError(t, err)
	require.Len(t, pendingLegacy, 1)
	require.Equal(t, legacyPendingID, pendingLegacy[0].ID)
	require.Equal(t, "queued", pendingLegacy[0].UserText)

	require.NoError(t, store.CancelLegacyPendingCommand(ctx, legacyPendingID, orgID, user, legacyChat))
	var legacyGenerating bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT generating FROM chats WHERE id=$1`, legacyChat).Scan(&legacyGenerating))
	require.False(t, legacyGenerating)
	pendingLegacy, err = store.ListLegacyPendingCommands(ctx)
	require.NoError(t, err)
	require.Empty(t, pendingLegacy)

	// 9. AdmitAndStart atomically transitions an idle chat to running, emits user_message
	// and guild_chat_status together, and never emits a transient guild_turn_queue notify.
	directChat := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id) VALUES($1,$2,$3,$4)`, directChat, orgID, user, profile.ID)
	require.NoError(t, err)
	drainDirect := startTestNotifyCollector(t, pool, "guild_turn_queue", "guild_chat_status", "guild_thread_committed")
	directReq := SubmitRequest{
		MessageID: crypto.UUIDv7(), OrgID: orgID, UserID: user, ChatID: directChat,
		ProfileID: &profile.ID, Kind: "user_message", Text: "no queue flash",
	}
	directCmd, started, err := store.AdmitAndStart(ctx, directReq, "runtime:"+directReq.MessageID)
	require.NoError(t, err)
	require.True(t, started)
	require.Equal(t, "running", directCmd.Status)
	directNotifies := drainDirect()
	require.Empty(t, directNotifies["guild_turn_queue"], "idle AdmitAndStart must not emit transient guild_turn_queue")
	require.NotEmpty(t, directNotifies["guild_chat_status"])
	require.NotEmpty(t, directNotifies["guild_thread_committed"])

	// Crash-recovery retry while running with same invocation returns started=true so
	// ChatSession.Submit still launches TurnWorkflow, without emitting duplicate notifies.
	retryCmd, retryStarted, err := store.AdmitAndStart(ctx, directReq, "runtime:"+directReq.MessageID)
	require.NoError(t, err)
	require.True(t, retryStarted)
	require.Equal(t, "running", retryCmd.Status)
	require.Empty(t, drainDirect()["guild_turn_queue"])

	// Workflow-side user_message persist is idempotent (still exactly 1 row).
	require.NoError(t, store.Events(ctx, directChat, []Event{userEvent(directReq.MessageID, directReq.Text, nil)}))
	var directEvents int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='user_message'`, directChat).Scan(&directEvents))
	require.Equal(t, 1, directEvents)

	// Duplicate AdmitAndStart after the turn has settled returns started=false.
	require.NoError(t, store.Finish(ctx, directReq, TurnResult{TurnID: directReq.MessageID, Status: "completed", Text: "ok"}))
	settledCmd, settledStarted, err := store.AdmitAndStart(ctx, directReq, "runtime:"+directReq.MessageID)
	require.NoError(t, err)
	require.False(t, settledStarted)
	require.Equal(t, "completed", settledCmd.Status)
}
