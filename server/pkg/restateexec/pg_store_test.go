package restateexec

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcp"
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
	org, user, chat, turn := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Example Org')`, org)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member')`, user, org)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id) VALUES($1,$2,$3)`, chat, org, user)
	require.NoError(t, err)
	store := NewPGStore(pool)
	store.Objects = s3.NewMemoryStore()
	harnesses, err := store.Runtime.EnsureBuiltinHarnesses(ctx, &org, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)
	profile, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{OrgID: org, Slug: "general", Label: "General", HarnessID: harnesses[0].ID, ModelRoute: "fixture-model",
		EgressProfile:   runtime.EgressProfileConfig{HTTPSAllowlist: []string{"api.example.test"}, TLSAllowlist: []string{"tls.example.test"}},
		IsDefaultThread: true, IsDefaultRoutine: true, AvailableInWork: true, SubagentPolicy: runtime.SubagentPolicy{Enabled: true}})
	require.NoError(t, err)
	input := SubmitRequest{MessageID: turn, OrgID: org, UserID: user, ChatID: chat, Kind: "user_message", Text: "hello", ProfileID: &profile.ID}
	cmd, err := store.Admit(ctx, input)
	require.NoError(t, err)
	require.Equal(t, "pending", cmd.Status)
	require.NoError(t, store.SetRunning(ctx, input, "invocation-example"))
	ref := SandboxRef{ActorName: "sandbox-fixture", ActorUID: "fixture-actor-uid", TemplateHash: "fixture-template", EgressHash: "fixture-egress"}
	require.NoError(t, store.SaveSandbox(ctx, chat, ref))
	settings, err := store.Settings(ctx, input)
	require.NoError(t, err)
	require.Equal(t, "fixture-model", settings.Model)
	require.Equal(t, profile.EgressProfile, settings.EgressProfile)
	askIndex := slices.IndexFunc(settings.Tools, func(def agentloop.ToolDef) bool { return def.Name == "ask_user" })
	require.GreaterOrEqual(t, askIndex, 0)
	require.JSONEq(t, `{"type":"object","properties":{"questions":{"type":"array","minItems":1,"items":{"type":"object","properties":{"question":{"type":"string","minLength":1},"choices":{"type":"array","items":{"type":"string"}},"multiple":{"type":"boolean"}},"required":["question"]}}},"required":["questions"]}`, string(settings.Tools[askIndex].InputSchema))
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
	result := TurnResult{TurnID: turn, Status: "completed", Text: "hi", Occupancy: agentloop.ContextOccupancy{Tokens: 20, ContextLimit: 1000},
		Usage: agentloop.Usage{Model: "fixture-model", TotalTokens: 4, InputTokens: 3, OutputTokens: 1}}
	require.NoError(t, store.Finish(ctx, input, result))
	require.NoError(t, store.Finish(ctx, input, result))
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
 VALUES($1,$2,$3,$3,$4,$5,'Fixture','cron','0 0 * * *','UTC','run','thread')`, routineID, org, user, chat, profile.ID)
	require.NoError(t, err)
	occurrence := RoutineInput{RoutineID: routineID, OccurrenceID: crypto.UUIDv7(), ScheduledFor: time.Now().UTC()}
	routineTurn, err := store.BeginRoutine(ctx, occurrence, crypto.UUIDv7())
	require.NoError(t, err)
	require.True(t, routineTurn.Ephemeral)
	_, err = store.Admit(ctx, routineTurn)
	require.NoError(t, err)
	require.NoError(t, store.SetRunning(ctx, routineTurn, "routine-invocation"))
	attachment, err := store.StageMCPAttachment(ctx, routineTurn, mcp.ContentBlock{Type: "image", Data: "AQID", Mime: "image/png"})
	require.NoError(t, err)
	exported := testSandboxAttachmentRoundTrip(t, store, routineTurn)
	result.TurnID = routineTurn.MessageID
	result.Text = "Delivered result"
	require.NoError(t, store.Finish(ctx, routineTurn, result))
	require.NoError(t, store.FinishRoutine(ctx, occurrence, result))
	require.NoError(t, store.FinishRoutine(ctx, occurrence, result))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='assistant_message'`, chat).Scan(&count))
	require.Equal(t, 1, count)
	delivered, err := store.Threads.GetAttachment(ctx, org, attachment.ID)
	require.NoError(t, err)
	require.Equal(t, chat, delivered.ChatID)
	require.NotNil(t, delivered.EventID)

	deliveredExport, err := store.Threads.GetAttachment(ctx, org, exported.ID)
	require.NoError(t, err)
	require.Equal(t, chat, deliveredExport.ChatID)
	require.NotNil(t, deliveredExport.EventID)

	t.Run("headless workload keeps verified roles", func(t *testing.T) {
		profile.AllowedRoles = []string{"mcp:crm:readonly"}
		_, err := store.Runtime.UpsertProfile(ctx, *profile)
		require.NoError(t, err)
		workload := input
		workload.MessageID = crypto.UUIDv7()
		workload.Kind, workload.Unattended = "headless_run", true
		_, err = store.Admit(ctx, workload)
		require.ErrorContains(t, err, "profile access denied")
		workload.Principal = &runtime.PrincipalInfo{OrgID: org, UserID: user, PrincipalKind: "workload",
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
