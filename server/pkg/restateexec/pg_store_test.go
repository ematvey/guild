package restateexec

import (
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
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
}
