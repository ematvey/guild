package threads_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

func TestGetChatProvenanceEndpoint(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	// Seed a board, a profile, and a channel_task.
	boardID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO boards (id, org_id, board_key, name, description)
		 VALUES ($1, $2, 'RES', 'Research', 'Research board')`,
		boardID, f.orgID,
	); err != nil {
		t.Fatalf("insert board: %v", err)
	}

	harnessID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		 VALUES ($1, NULL, 'general', 'General', 'registry.example.com/guild/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef')`,
		harnessID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}

	profileID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO profiles (id, org_id, slug, label, harness_id, model_route)
		 VALUES ($1, $2, 'fm-implementer', 'FM Implementer', $3, 'default')`,
		profileID, f.orgID, harnessID,
	); err != nil {
		t.Fatalf("insert profile: %v", err)
	}

	// 1. Task lead chat (internal = TRUE) — nested inside swarm instance research-swarm-4.
	leadChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, internal, type, profile_id)
		 VALUES ($1, $2, $3, 'research-lead-1 · Benchmark memory footprints', true, 'user', $4)`,
		leadChatID, f.orgID, f.alice.ID, profileID,
	); err != nil {
		t.Fatalf("insert lead chat: %v", err)
	}

	taskID := crypto.UUIDv7()
	swarmInstID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO channel_tasks (id, org_id, board_id, task_number, task_key, title, chat_id, swarm_instance_slug)
		 VALUES ($1, $2, $3, 1, 'RES-1', 'Benchmark memory footprints', $4, 'research-swarm-4')`,
		taskID, f.orgID, boardID, leadChatID,
	); err != nil {
		t.Fatalf("insert channel_task: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO swarm_instances (id, org_id, slug, instructions, machine_pool, task_id, assigned)
		 VALUES ($1, $2, 'research-swarm-4', '', '', $3, true)`,
		swarmInstID, f.orgID, taskID,
	); err != nil {
		t.Fatalf("insert swarm_instance: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE channel_tasks SET swarm_instance_id = $1 WHERE id = $2`,
		swarmInstID, taskID,
	); err != nil {
		t.Fatalf("link swarm_instance: %v", err)
	}

	// Register lead in swarm_peers with its own instance handle (distinct from swarm_instance_slug).
	if _, err := pool.Exec(ctx,
		`INSERT INTO swarm_peers (id, instance_id, profile_id, handle, status, chat_id)
		 VALUES ($1, $2, $3, 'research-lead-1', 'working', $4)`,
		crypto.UUIDv7(), swarmInstID, profileID, leadChatID,
	); err != nil {
		t.Fatalf("insert lead swarm peer: %v", err)
	}

	// 2. Swarm worker chat with NULL parent_chat_id (internal = TRUE).
	workerChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, internal, type, profile_id, parent_chat_id)
		 VALUES ($1, $2, $3, 'fm-implementer-2 · Implement provenance', true, 'user', $4, NULL)`,
		workerChatID, f.orgID, f.alice.ID, profileID,
	); err != nil {
		t.Fatalf("insert worker chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO swarm_peers (id, instance_id, profile_id, handle, status, chat_id)
		 VALUES ($1, $2, $3, 'fm-implementer-2', 'working', $4)`,
		crypto.UUIDv7(), swarmInstID, profileID, workerChatID,
	); err != nil {
		t.Fatalf("insert worker swarm peer: %v", err)
	}

	// 3. Nested subagent chat under the worker chat (via parent_chat_id).
	subagentChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, internal, type, parent_chat_id)
		 VALUES ($1, $2, $3, 'code-reviewer-1 · Review diff', true, 'subagent', $4)`,
		subagentChatID, f.orgID, f.alice.ID, workerChatID,
	); err != nil {
		t.Fatalf("insert subagent chat: %v", err)
	}

	// 4. Regular user chat (not internal, no parent, no task).
	plainTitle := "Morning notes"
	plainChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &plainTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Also verify ChatRow.Internal is populated accurately and ListChats excludes internal chats.
	leadRow, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, leadChatID)
	if err != nil || !leadRow.Internal {
		t.Fatalf("expected leadRow.Internal=true, got row=%+v err=%v", leadRow, err)
	}
	if plainRow, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, plainChat.ID); err != nil || plainRow.Internal {
		t.Fatalf("expected plainRow.Internal=false, got row=%+v err=%v", plainRow, err)
	}
	listed, err := f.store.ListChats(ctx, f.orgID, f.alice.ID, false)
	if err != nil {
		t.Fatalf("ListChats: %v", err)
	}
	for _, r := range listed {
		if r.Internal || r.ID == leadChatID || r.ID == workerChatID || r.ID == subagentChatID {
			t.Fatalf("ListChats leaked internal thread: %+v", r)
		}
	}

	// Wire HTTP handler with Alice as authenticated caller.
	h := threads.NewHandler(f.store, f.objs, f.cfg, nil, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	})

	fetchProvenance := func(chatID string) threads.ChatProvenance {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chats/"+chatID+"/provenance", nil)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/chats/%s/provenance returned %d: %s", chatID, rec.Code, rec.Body.String())
		}
		var out threads.ChatProvenance
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode provenance: %v", err)
		}
		return out
	}

	// Case 1: Swarm peer thread -> rooted at clickable Swarm (research-swarm-4), NOT nested under Board/Task.
	leadProv := fetchProvenance(leadChatID)
	if leadProv.Board != nil || leadProv.Task != nil {
		t.Fatalf("expected swarm peer provenance not to nest under board/task, got board=%+v task=%+v", leadProv.Board, leadProv.Task)
	}
	if leadProv.Swarm == nil || leadProv.Swarm.ID != swarmInstID || leadProv.Swarm.Slug != "research-swarm-4" {
		t.Fatalf("unexpected lead swarm: %+v", leadProv.Swarm)
	}
	if leadProv.SwarmInstanceSlug != "research-swarm-4" {
		t.Fatalf("unexpected lead swarm_instance_slug: %q", leadProv.SwarmInstanceSlug)
	}
	if len(leadProv.Ancestors) != 0 {
		t.Fatalf("expected no fake swarm ancestor for direct peer, got %+v", leadProv.Ancestors)
	}
	if leadProv.Current.ID != leadChatID || leadProv.Current.Label != "research-lead-1" || leadProv.Current.Subtitle != "Benchmark memory footprints" {
		t.Fatalf("unexpected lead current: %+v", leadProv.Current)
	}

	// Case 2: Sibling peer thread also roots directly at the clickable Swarm instance.
	workerProv := fetchProvenance(workerChatID)
	if workerProv.Board != nil || workerProv.Task != nil {
		t.Fatalf("expected worker peer not to nest under board/task, got board=%+v task=%+v", workerProv.Board, workerProv.Task)
	}
	if workerProv.Swarm == nil || workerProv.Swarm.ID != swarmInstID || workerProv.Swarm.Slug != "research-swarm-4" {
		t.Fatalf("unexpected worker swarm: %+v", workerProv.Swarm)
	}
	if len(workerProv.Ancestors) != 0 {
		t.Fatalf("expected no fake swarm ancestor for worker peer, got %+v", workerProv.Ancestors)
	}
	if workerProv.Current.ID != workerChatID || workerProv.Current.Label != "fm-implementer-2" || workerProv.Current.Subtitle != "Implement provenance" {
		t.Fatalf("unexpected worker current: %+v", workerProv.Current)
	}

	// Case 3: Nested subagent thread -> walks parent_chat_id to worker and roots at clickable Swarm / worker / subagent.
	subProv := fetchProvenance(subagentChatID)
	if subProv.Board != nil || subProv.Task != nil {
		t.Fatalf("expected swarm subagent not to nest under board/task, got board=%+v task=%+v", subProv.Board, subProv.Task)
	}
	if subProv.Swarm == nil || subProv.Swarm.ID != swarmInstID || subProv.Swarm.Slug != "research-swarm-4" {
		t.Fatalf("unexpected subagent swarm: %+v", subProv.Swarm)
	}
	if len(subProv.Ancestors) != 1 || subProv.Ancestors[0].ID != workerChatID || subProv.Ancestors[0].Label != "fm-implementer-2" {
		t.Fatalf("expected subagent ancestors=[worker fm-implementer-2], got %+v", subProv.Ancestors)
	}
	if subProv.Current.ID != subagentChatID || subProv.Current.Label != "code-reviewer-1" || subProv.Current.Subtitle != "Review diff" {
		t.Fatalf("unexpected subagent current: %+v", subProv.Current)
	}

	// Case 3b: Standalone non-swarm task thread still roots at Board (RES) / Task (RES-2) / Current.
	soloChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, internal, type, profile_id)
		 VALUES ($1, $2, $3, 'fm-implementer · Standalone task', true, 'user', $4)`,
		soloChatID, f.orgID, f.alice.ID, profileID,
	); err != nil {
		t.Fatalf("insert solo chat: %v", err)
	}
	soloTaskID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO channel_tasks (id, org_id, board_id, task_number, task_key, title, chat_id)
		 VALUES ($1, $2, $3, 2, 'RES-2', 'Standalone task', $4)`,
		soloTaskID, f.orgID, boardID, soloChatID,
	); err != nil {
		t.Fatalf("insert solo task: %v", err)
	}
	soloProv := fetchProvenance(soloChatID)
	if soloProv.Swarm != nil {
		t.Fatalf("expected no swarm on standalone task thread, got %+v", soloProv.Swarm)
	}
	if soloProv.Board == nil || soloProv.Board.BoardKey != "RES" || soloProv.Task == nil || soloProv.Task.TaskKey != "RES-2" {
		t.Fatalf("expected RES / RES-2 on standalone task thread, got board=%+v task=%+v", soloProv.Board, soloProv.Task)
	}

	// Case 4: Regular user chat -> no board, no task, no ancestors, current label = title.
	plainProv := fetchProvenance(plainChat.ID)
	if plainProv.Board != nil || plainProv.Task != nil || len(plainProv.Ancestors) != 0 {
		t.Fatalf("expected empty hierarchy for plain chat, got %+v", plainProv)
	}
	if plainProv.Current.ID != plainChat.ID || plainProv.Current.Label != plainTitle || plainProv.Current.Subtitle != "" {
		t.Fatalf("unexpected plain current: %+v", plainProv.Current)
	}

	// Authorization check: Bob cannot read Alice's chat provenance.
	bobMux := http.NewServeMux()
	h.RegisterRoutes(bobMux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.bob)))
		})
	})
	rec := httptest.NewRecorder()
	bobMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/chats/"+plainChat.ID+"/provenance", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for Bob reading Alice's chat provenance, got %d", rec.Code)
	}
}
