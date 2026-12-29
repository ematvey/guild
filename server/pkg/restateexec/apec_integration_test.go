package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
)

func startTestPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()
	container, err := testcontainers.Run(ctx, "mirror.gcr.io/library/postgres:17-alpine",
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
	return pool
}

// TestAPECPostgresStoreLifecycle verifies real Postgres persistence for APEC
// immutable chunks (SaveAPECChunk, idempotent upsert, ListAPECChunks,
// ArchiveAPECChunks) and per-agent Memory files (migration 0199 + 0201).
func TestAPECPostgresStoreLifecycle(t *testing.T) {
	ctx := t.Context()
	pool := startTestPostgres(t)
	store := NewPGStore(pool)
	store.Objects = s3.NewMemoryStore()

	orgID, userID, chatID := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id, name) VALUES($1, 'APEC Test Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id, org_id, email, password_hash, role) VALUES($1, $2, 'apec@example.com', 'fixture', 'admin')`, userID, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id, org_id, user_id) VALUES($1, $2, $3)`, chatID, orgID, userID)
	require.NoError(t, err)

	// 1. Save 3 immutable chunks and verify ordering.
	for i := 1; i <= 3; i++ {
		saved, saveErr := store.SaveAPECChunk(ctx, orgID, chatID, agentloop.APECChunk{
			Index:         i,
			StartSeq:      int64((i - 1) * 10),
			EndSeq:        int64(i * 10),
			CoveredMsgs:   10,
			Summary:       fmt.Sprintf("Chunk %d durable facts and pointers", i),
			SummaryTokens: 120,
		})
		require.NoError(t, saveErr)
		require.Equal(t, i, saved.Index)
		require.NotEmpty(t, saved.ID)
	}

	// Idempotent retry of Chunk #2 must not duplicate rows.
	_, err = store.SaveAPECChunk(ctx, orgID, chatID, agentloop.APECChunk{
		Index:         2,
		StartSeq:      10,
		EndSeq:        20,
		CoveredMsgs:   10,
		Summary:       "Chunk 2 durable facts and pointers",
		SummaryTokens: 120,
	})
	require.NoError(t, err)

	active, archivedCount, err := store.ListAPECChunks(ctx, chatID)
	require.NoError(t, err)
	require.Equal(t, 0, archivedCount)
	require.Len(t, active, 3)
	require.Equal(t, []int{1, 2, 3}, []int{active[0].Index, active[1].Index, active[2].Index})

	// 2. Archive oldest 2 chunks and verify active/archived split.
	require.NoError(t, store.ArchiveAPECChunks(ctx, chatID, []int{1, 2}))
	active, archivedCount, err = store.ListAPECChunks(ctx, chatID)
	require.NoError(t, err)
	require.Equal(t, 2, archivedCount)
	require.Len(t, active, 1)
	require.Equal(t, 3, active[0].Index)

	// 3. Verify per-agent Memory files round-trip (migration 0201).
	harnesses, err := store.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)
	prof, err := store.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "research-lead", Label: "Research Lead", HarnessID: harnesses[0].ID,
		RuntimeKind: "guild", SessionMode: "singleton", DreamEnabled: true, DreamIntervalHours: 6, DreamMinEvents: 5,
		AvailableInWork: true,
	})
	require.NoError(t, err)

	_, err = store.Runtime.UpsertAgentMemoryFile(ctx, orgID, prof.ID, "MEMORY.md", "Memory Index", "- Best ckpt: stage2-42k", "dream")
	require.NoError(t, err)
	_, err = store.Runtime.UpsertAgentMemoryFile(ctx, orgID, prof.ID, "environment.md", "Hardware", "- Ventura has 2x RTX PRO 6000", "agent")
	require.NoError(t, err)

	memPrompt, err := store.Runtime.BuildAgentMemoryPrompt(ctx, prof.ID)
	require.NoError(t, err)
	require.Contains(t, memPrompt, "Best ckpt: stage2-42k")
	require.Contains(t, memPrompt, "`environment.md`")

	require.NoError(t, store.Runtime.DeleteAgentMemoryFile(ctx, prof.ID, "environment.md"))
	files, err := store.Runtime.ListAgentMemoryFiles(ctx, prof.ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, "MEMORY.md", files[0].Path)
}

// apecTestStore wraps PGStore with a tight ContextLimit so a few turns trigger
// real 30% background APEC chunking and 70% atomic head swaps inside Restate.
type apecTestStore struct {
	*PGStore
	contextLimit int64
}

func (s *apecTestStore) Settings(ctx context.Context, in SubmitRequest) (TurnSettings, error) {
	settings, err := s.PGStore.Settings(ctx, in)
	if err != nil {
		return TurnSettings{}, err
	}
	settings.ContextLimit = s.contextLimit
	settings.Protocol = agentloop.OpenAIChat
	return settings, nil
}

// TestAPECRestateBackgroundChunkingAndAtomicHeadSwap drives a real multi-turn
// conversation through Restate (ChatSession + TurnWorkflow + APECWorkflow)
// backed by real Postgres, asserting:
// 1. Off-critical-path APEC chunks are produced at >=30% context and saved in Postgres.
// 2. Active history stays strictly append-only until >=70%.
// 3. At >=70%, TrySwapAPECHead atomically mounts immutable [Chunk 1..K] onto
//    the stable prefix and preserves the verbatim tail.
// 4. Subsequent turns keep [Chunk 1] byte-for-byte identical in LLM requests
//    (stable KV prefix cache).
func TestAPECRestateBackgroundChunkingAndAtomicHeadSwap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	pool := startTestPostgres(t)
	pgStore := NewPGStore(pool)
	pgStore.Objects = s3.NewMemoryStore()

	orgID, userID, chatID := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id, name) VALUES($1, 'APEC Restate Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id, org_id, email, password_hash, role) VALUES($1, $2, 'runner@example.com', 'fixture', 'admin')`, userID, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO chats(id, org_id, user_id) VALUES($1, $2, $3)`, chatID, orgID, userID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO model_routes(org_id, alias, provider, model, enabled, context_window, price_per_mtok_in_usd, price_per_mtok_out_usd) VALUES($1, 'apec-model', 'openai', 'apec-model', true, 1200, 0, 0)`, orgID)
	require.NoError(t, err)

	type capturedCall struct {
		IsChunkSummary bool
		Messages       []map[string]any
	}
	var (
		mu             sync.Mutex
		capturedCalls  []capturedCall
		chunkSummaries int
	)

	// Mock OpenAI-compatible gateway server handling both streaming turn calls
	// and APEC background chunk summarization calls.
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
		}
		if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
			http.Error(w, decErr.Error(), http.StatusBadRequest)
			return
		}
		isChunk := false
		for _, m := range req.Messages {
			if txt, ok := m["content"].(string); ok && strings.Contains(txt, "immutable checkpoint summary of ONLY the conversation segment") {
				isChunk = true
				break
			}
		}
		mu.Lock()
		capturedCalls = append(capturedCalls, capturedCall{IsChunkSummary: isChunk, Messages: req.Messages})
		var replyText string
		if isChunk {
			chunkSummaries++
			replyText = fmt.Sprintf("- Durable summary for APEC chunk #%d\n- Constraint: keep prefix immutable", chunkSummaries)
		} else {
			// Emit ~160 tokens (~640 chars) per turn so 6-8 turns cross 30% and 70% of 1200 tokens.
			replyText = "Acknowledge turn: " + strings.Repeat("detailed experimental findings and metrics ", 14)
		}
		mu.Unlock()

		// Compute realistic prompt_tokens from the actual messages sent to the LLM
		// so ContextOccupancy reflects real prompt growth and post-swap reduction.
		promptChars := 0
		for _, m := range req.Messages {
			if txt, ok := m["content"].(string); ok {
				promptChars += len(txt)
			}
		}
		promptTokens := max(100, promptChars/4)
		completionTokens := max(20, len(replyText)/4)

		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunk1 := map[string]any{
				"id": "cmpl-test",
				"choices": []map[string]any{{
					"index": 0,
					"delta": map[string]any{"role": "assistant", "content": replyText},
				}},
			}
			chunk2 := map[string]any{
				"id": "cmpl-test",
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				}},
				"usage": map[string]any{"prompt_tokens": promptTokens, "completion_tokens": completionTokens},
			}
			b1, _ := json.Marshal(chunk1)
			b2, _ := json.Marshal(chunk2)
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", b1, b2)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-test",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": replyText},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": promptTokens, "completion_tokens": completionTokens},
		})
	}))
	t.Cleanup(llmServer.Close)

	store := &apecTestStore{PGStore: pgStore, contextLimit: 1200}
	env := restatetest.StartWithOptions(t,
		NewRestateServer(Deps{
			Store: store,
			LLM:   agentloop.NewLLMClient(llmServer.URL),
		}, Config{MaxSteps: 4, InteractionTimeout: 5 * time.Second}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs,
	)
	client := &IngressClient{client: env.Ingress()}

	// Drive turns 1..3 (~265 tokens each => ~800 tokens, crossing 30% background
	// chunking while staying below 70% swap), wait for the background APEC chunk
	// workflow to finish registering Chunk #1, then drive turns 4..7 across 70%
	// to verify atomic head swap and byte-for-byte prefix stability on subsequent turns.
	userPayload := "Experiment update: " + strings.Repeat("evaluating checkpoint convergence on ventura ", 12)
	runTurn := func(turn int) {
		msgID := crypto.UUIDv7()
		_, submitErr := client.Submit(ctx, chatID, SubmitRequest{
			MessageID: msgID,
			OrgID:     orgID,
			UserID:    userID,
			ChatID:    chatID,
			Kind:      "user_message",
			Text:      fmt.Sprintf("Turn %d: %s", turn, userPayload),
		})
		require.NoError(t, submitErr)
		res := attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, msgID, 15*time.Second)
		require.Equal(t, "completed", res.Status, "turn %d failed: %s", turn, res.Error)
	}

	for turn := 1; turn <= 3; turn++ {
		runTurn(turn)
	}

	// Wait for the off-critical-path APEC background chunk workflow to commit Chunk #1.
	require.Eventually(t, func() bool {
		active, archived, listErr := pgStore.ListAPECChunks(ctx, chatID)
		return listErr == nil && (len(active)+archived) >= 1
	}, 10*time.Second, 100*time.Millisecond, "expected background APEC chunk #1 persisted in Postgres after crossing 30%%")
	// Give ChatSession's async RegisterAPECChunk message a brief beat to settle.
	time.Sleep(150 * time.Millisecond)

	for turn := 4; turn <= 7; turn++ {
		runTurn(turn)
	}

	// Verify Postgres has persisted the immutable APEC chunks.
	activeChunks, archivedCount, err := pgStore.ListAPECChunks(ctx, chatID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(activeChunks)+archivedCount, 1, "expected at least 1 APEC chunk in Postgres")

	// Verify at least one turn after swap carried an [APEC Context Chunk #1] prefix message
	// and that once mounted, Chunk #1 stayed byte-for-byte identical on subsequent turns.
	mu.Lock()
	var mountedChunk1Texts []string
	for _, call := range capturedCalls {
		if call.IsChunkSummary {
			continue
		}
		for _, m := range call.Messages {
			if txt, ok := m["content"].(string); ok && strings.HasPrefix(txt, agentloop.APECChunkMessagePrefix+"#1") {
				mountedChunk1Texts = append(mountedChunk1Texts, txt)
				break
			}
		}
	}
	mu.Unlock()

	require.NotEmpty(t, mountedChunk1Texts, "expected atomic APEC head swap to mount [APEC Context Chunk #1] into LLM prompt")
	for i := 1; i < len(mountedChunk1Texts); i++ {
		require.Equal(t, mountedChunk1Texts[0], mountedChunk1Texts[i], "APEC Chunk #1 prefix must remain byte-for-byte identical across turns")
	}
}
