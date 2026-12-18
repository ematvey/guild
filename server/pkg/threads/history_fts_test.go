package threads_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

func appendUserMsg(t *testing.T, f *testFixture, chatID, text string) *threads.ThreadEventRow {
	t.Helper()
	row, _, err := f.store.AppendEvent(context.Background(), chatID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": text, "attachments": []any{},
	})
	if err != nil {
		t.Fatalf("append user_message: %v", err)
	}
	return row
}

func appendAssistantMsg(t *testing.T, f *testFixture, chatID, text string, extraBlocks ...map[string]any) *threads.ThreadEventRow {
	t.Helper()
	blocks := make([]map[string]any, 0, len(extraBlocks)+1)
	blocks = append(blocks, extraBlocks...)
	if text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	row, _, err := f.store.AppendEvent(context.Background(), chatID, crypto.UUIDv7(), "assistant_message", map[string]any{
		"type":   "assistant_message",
		"turn":   1,
		"step":   0,
		"blocks": blocks,
		"usage":  map[string]any{"input_tokens": 100, "output_tokens": 50},
		"model":  "gpt-5-mini",
	})
	if err != nil {
		t.Fatalf("append assistant_message: %v", err)
	}
	return row
}

func TestThreadSearchFTSMultilingualIdentifiersAndNoJSONLeak(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	titleMain := "Quarterly release checklist"
	chatMain, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &titleMain, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	appendUserMsg(t, f, chatMain.ID, "Please check PROJ-263 and set GUILD_ALLOW_SHELL_TOOLS on app.example.com before deploying widgets.")
	appendAssistantMsg(t, f, chatMain.ID,
		"Успешно завершили миграцию сервисов и проверили статус.",
		map[string]any{"type": "reasoning", "text": "secret_reasoning_token_only"},
		map[string]any{"type": "tool_call", "id": "call-1", "name": "secret_tool_name", "arguments": `{"arg":"secret_tool_arg"}`},
	)

	// Title-only matching thread (no messages mention "obsidian").
	titleOnly := "Obsidian architecture roadmap"
	chatTitleOnly, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &titleOnly, nil)
	if err != nil {
		t.Fatalf("CreateChat titleOnly: %v", err)
	}
	appendUserMsg(t, f, chatTitleOnly.ID, "Let us review milestone dates.")

	// Symbol-only fallback thread.
	titleCode := "Rust trait syntax"
	chatCode, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &titleCode, nil)
	if err != nil {
		t.Fatalf("CreateChat chatCode: %v", err)
	}
	appendUserMsg(t, f, chatCode.ID, "Why does std::fmt::Display use :: here?")

	// Bob's thread (other user in same org) + another org's thread + deleted + internal threads.
	bobTitle := "Bob PROJ-263 notes"
	bobChat, _ := f.store.CreateChat(ctx, f.orgID, f.bob.ID, &bobTitle, nil)
	appendUserMsg(t, f, bobChat.ID, "PROJ-263 belongs to bob only")

	delTitle := "Deleted PROJ-263"
	delChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &delTitle, nil)
	appendUserMsg(t, f, delChat.ID, "PROJ-263 in deleted thread")
	if _, err := f.store.Pool().Exec(ctx, `UPDATE chats SET deleted_at = now() WHERE id = $1`, delChat.ID); err != nil {
		t.Fatalf("soft-delete chat: %v", err)
	}

	intTitle := "Internal PROJ-263"
	intChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &intTitle, nil)
	appendUserMsg(t, f, intChat.ID, "PROJ-263 in internal routine thread")
	if _, err := f.store.Pool().Exec(ctx, `UPDATE chats SET internal = TRUE WHERE id = $1`, intChat.ID); err != nil {
		t.Fatalf("mark internal: %v", err)
	}

	// 1. English morphological match: "deployed widget" matches "deploying widgets".
	enRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "deployed widget", threads.SearchOptions{})
	if err != nil || len(enRes.Hits) != 1 || enRes.Hits[0].ChatID != chatMain.ID {
		t.Fatalf("English FTS expected 1 hit in chatMain, got %+v err=%v", enRes, err)
	}

	// 2. Russian morphological match: "миграции сервиса" matches "миграцию сервисов".
	ruRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "миграции сервиса", threads.SearchOptions{})
	if err != nil || len(ruRes.Hits) != 1 || ruRes.Hits[0].ChatID != chatMain.ID {
		t.Fatalf("Russian FTS expected 1 hit in chatMain, got %+v err=%v", ruRes, err)
	}

	// 3. Exact identifiers: PROJ-263, GUILD_ALLOW_SHELL_TOOLS, app.example.com.
	for _, idQuery := range []string{"PROJ-263", "GUILD_ALLOW_SHELL_TOOLS", "app.example.com"} {
		res, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", idQuery, threads.SearchOptions{})
		if err != nil || len(res.Hits) != 1 || res.Hits[0].ChatID != chatMain.ID {
			t.Fatalf("exact identifier %q expected 1 hit in chatMain (no bob/deleted/internal leak), got %+v err=%v", idQuery, res, err)
		}
	}

	// 4. Zero JSON-key, metadata, reasoning, or tool_call false positives.
	for _, forbidden := range []string{
		"blocks", "model", "usage", "attachments", "gpt-5-mini",
		"secret_reasoning_token_only", "secret_tool_name", "secret_tool_arg",
	} {
		res, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", forbidden, threads.SearchOptions{})
		if err != nil {
			t.Fatalf("search %q failed: %v", forbidden, err)
		}
		if len(res.Hits) != 0 {
			t.Fatalf("search %q leaked JSON/non-text content: %+v", forbidden, res.Hits)
		}
	}

	// 5. Title-only matching.
	titleRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "obsidian", threads.SearchOptions{})
	if err != nil || len(titleRes.Hits) != 1 {
		t.Fatalf("title match expected 1 hit, got %+v err=%v", titleRes, err)
	}
	if titleRes.Hits[0].ChatID != chatTitleOnly.ID || titleRes.Hits[0].Type != "title" || titleRes.Hits[0].Seq != 0 {
		t.Fatalf("unexpected title hit shape: %+v", titleRes.Hits[0])
	}

	// 6. Symbol-only fallback (websearch_to_tsquery returns empty tsquery for "::").
	symRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "::", threads.SearchOptions{})
	if err != nil || len(symRes.Hits) != 1 || symRes.Hits[0].ChatID != chatCode.ID {
		t.Fatalf("symbol fallback expected 1 hit in chatCode, got %+v err=%v", symRes, err)
	}
}

func TestThreadSearchPerChatCapAndFilters(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	// Create a project for Alice.
	projID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, machine_id, folder) VALUES ($1, $2, $3, 'Alpha Repo', 'm-1', '/home/alice/alpha')`,
		projID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	chat1Title := "Long discussion"
	chat1, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &chat1Title, &projID)
	for i := 0; i < 6; i++ {
		appendUserMsg(t, f, chat1.ID, fmt.Sprintf("Telemetry pipeline check #%d", i))
	}

	chat2Title := "Second discussion"
	chat2, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &chat2Title, nil)
	appendUserMsg(t, f, chat2.ID, "Telemetry pipeline summary")

	// Cross-chat search caps chat1 to at most 3 hits so chat2 is still surfaced.
	res, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "telemetry pipeline", threads.SearchOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ThreadSearch: %v", err)
	}
	chat1Count, chat2Count := 0, 0
	for _, h := range res.Hits {
		if h.ChatID == chat1.ID {
			chat1Count++
		}
		if h.ChatID == chat2.ID {
			chat2Count++
		}
	}
	if chat1Count != 3 || chat2Count != 1 {
		t.Fatalf("expected 3 hits from chat1 and 1 from chat2, got chat1=%d chat2=%d", chat1Count, chat2Count)
	}

	// ProjectID filter narrows strictly to chat1.
	projRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "telemetry", threads.SearchOptions{ProjectID: projID})
	if err != nil || len(projRes.Hits) != 3 {
		t.Fatalf("ProjectID filter expected 3 hits in chat1, got %+v err=%v", projRes, err)
	}
	for _, h := range projRes.Hits {
		if h.ProjectID == nil || *h.ProjectID != projID {
			t.Fatalf("expected project_id %s on hit, got %+v", projID, h)
		}
	}

	// ExcludeChatID omits chat1.
	exclRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "telemetry", threads.SearchOptions{ExcludeChatID: chat1.ID})
	if err != nil || len(exclRes.Hits) != 1 || exclRes.Hits[0].ChatID != chat2.ID {
		t.Fatalf("ExcludeChatID expected only chat2, got %+v err=%v", exclRes, err)
	}

	// TargetChatID lifts the per-chat cap and searches only chat1.
	targetRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "telemetry", threads.SearchOptions{TargetChatID: chat1.ID, Limit: 10})
	if err != nil || len(targetRes.Hits) != 6 {
		t.Fatalf("TargetChatID expected all 6 hits in chat1, got %d err=%v", len(targetRes.Hits), err)
	}

	// After / Before time bounds.
	oldTime := time.Now().UTC().Add(-48 * time.Hour)
	if _, err := f.store.Pool().Exec(ctx, `UPDATE thread_events SET created_at = $2 WHERE chat_id = $1`, chat2.ID, oldTime); err != nil {
		t.Fatalf("backdate chat2 events: %v", err)
	}
	cutoff := time.Now().UTC().Add(-24 * time.Hour)
	afterRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "telemetry", threads.SearchOptions{After: &cutoff})
	if err != nil || len(afterRes.Hits) != 3 {
		t.Fatalf("After filter expected only chat1's 3 hits, got %+v err=%v", afterRes, err)
	}
	beforeRes, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "telemetry", threads.SearchOptions{Before: &cutoff})
	if err != nil || len(beforeRes.Hits) != 1 || beforeRes.Hits[0].ChatID != chat2.ID {
		t.Fatalf("Before filter expected only chat2's 1 hit, got %+v err=%v", beforeRes, err)
	}
}

func TestRecentThreadsFiltersAndPreviews(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	projID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, machine_id, folder) VALUES ($1, $2, $3, 'Core Engine', 'm-1', '/home/alice/core')`,
		projID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	t1 := "Recent project thread"
	c1, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &t1, &projID)
	appendUserMsg(t, f, c1.ID, "Opening question about caching")
	appendAssistantMsg(t, f, c1.ID, "First reply")
	appendUserMsg(t, f, c1.ID, "Follow up")
	appendAssistantMsg(t, f, c1.ID, "Latest assistant summary about caching")

	t2 := "Archived thread"
	c2, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &t2, nil)
	appendUserMsg(t, f, c2.ID, "Old archived question")
	if _, err := f.store.Pool().Exec(ctx, `UPDATE chats SET archived_at = now() WHERE id = $1`, c2.ID); err != nil {
		t.Fatalf("archive c2: %v", err)
	}

	t3 := "Current active thread"
	c3, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &t3, nil)
	appendUserMsg(t, f, c3.ID, "Working right now")

	// Bob's thread must never appear.
	bobTitle := "Bob thread"
	bobChat, _ := f.store.CreateChat(ctx, f.orgID, f.bob.ID, &bobTitle, nil)
	appendUserMsg(t, f, bobChat.ID, "Bob's private message")

	// Default RecentThreads excludes archived, excludes Bob, orders newest first.
	res, err := f.store.RecentThreads(ctx, f.orgID, f.alice.ID, threads.RecentThreadsOptions{
		ExcludeChatID: c3.ID,
	})
	if err != nil {
		t.Fatalf("RecentThreads: %v", err)
	}
	if len(res.Threads) != 1 || res.Threads[0].ChatID != c1.ID {
		t.Fatalf("expected only c1, got %+v", res.Threads)
	}
	got := res.Threads[0]
	if got.MessageCount != 4 || got.ProjectName == nil || *got.ProjectName != "Core Engine" {
		t.Fatalf("unexpected c1 metadata: %+v", got)
	}
	if got.FirstUserPreview != "Opening question about caching" {
		t.Fatalf("unexpected first_user_preview: %q", got.FirstUserPreview)
	}
	if got.LastAssistantPreview != "Latest assistant summary about caching" {
		t.Fatalf("unexpected last_assistant_preview: %q", got.LastAssistantPreview)
	}

	// IncludeArchived surfaces c2 too.
	withArch, err := f.store.RecentThreads(ctx, f.orgID, f.alice.ID, threads.RecentThreadsOptions{
		IncludeArchived: true,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("RecentThreads with archived: %v", err)
	}
	if len(withArch.Threads) != 2 || !withArch.Truncated {
		t.Fatalf("expected 2 threads and truncated=true (3 total), got len=%d truncated=%v", len(withArch.Threads), withArch.Truncated)
	}

	// ProjectID filter.
	byProj, err := f.store.RecentThreads(ctx, f.orgID, f.alice.ID, threads.RecentThreadsOptions{
		ProjectID:       projID,
		IncludeArchived: true,
	})
	if err != nil || len(byProj.Threads) != 1 || byProj.Threads[0].ChatID != c1.ID {
		t.Fatalf("RecentThreads ProjectID filter failed: %+v err=%v", byProj, err)
	}
}

func TestThreadHistoryAroundSeqAndAfterSeq(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	title := "Long thread"
	chat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
	seqs := make([]int64, 0, 8)
	for i := 1; i <= 8; i++ {
		if i%2 == 1 {
			ev := appendUserMsg(t, f, chat.ID, fmt.Sprintf("turn-%d", i))
			seqs = append(seqs, ev.Seq)
		} else {
			ev := appendAssistantMsg(t, f, chat.ID, fmt.Sprintf("turn-%d", i))
			seqs = append(seqs, ev.Seq)
		}
	}

	// AroundSeq in the middle (index 4 -> turn-5), limit 4 -> 2 before (turn-3, turn-4), 2 at/after (turn-5, turn-6), chronological.
	mid := seqs[4]
	around, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, chat.ID, threads.HistoryOptions{
		AroundSeq: &mid,
		Limit:     4,
	})
	if err != nil {
		t.Fatalf("ThreadHistory around_seq: %v", err)
	}
	if len(around.Events) != 4 {
		t.Fatalf("expected 4 events around seq %d, got %d", mid, len(around.Events))
	}
	wantTexts := []string{"turn-3", "turn-4", "turn-5", "turn-6"}
	for i, want := range wantTexts {
		if around.Events[i].Text != want {
			t.Fatalf("event[%d] = %q, want %q", i, around.Events[i].Text, want)
		}
	}
	if around.NextBeforeSeq == nil || *around.NextBeforeSeq != seqs[2] {
		t.Fatalf("expected NextBeforeSeq=%d, got %v", seqs[2], around.NextBeforeSeq)
	}
	if around.NextAfterSeq == nil || *around.NextAfterSeq != seqs[5] {
		t.Fatalf("expected NextAfterSeq=%d, got %v", seqs[5], around.NextAfterSeq)
	}

	// AfterSeq forward pagination from NextAfterSeq -> turn-7, turn-8.
	after, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, chat.ID, threads.HistoryOptions{
		AfterSeq: around.NextAfterSeq,
		Limit:    5,
	})
	if err != nil {
		t.Fatalf("ThreadHistory after_seq: %v", err)
	}
	if len(after.Events) != 2 || after.Events[0].Text != "turn-7" || after.Events[1].Text != "turn-8" || after.NextAfterSeq != nil {
		t.Fatalf("unexpected after_seq result: %+v", after)
	}

	// Combining AroundSeq and BeforeSeq returns ErrBadRequest.
	if _, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, chat.ID, threads.HistoryOptions{
		AroundSeq: &mid,
		BeforeSeq: &mid,
	}); err == nil {
		t.Fatal("expected error when combining around_seq and before_seq")
	}
}

func TestHTTPThreadsSearchEndpoint(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	title := "HTTP search thread"
	aliceChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
	appendUserMsg(t, f, aliceChat.ID, "Deploy nebula cluster with PROJ-263")

	bobTitle := "Bob nebula"
	bobChat, _ := f.store.CreateChat(ctx, f.orgID, f.bob.ID, &bobTitle, nil)
	appendUserMsg(t, f, bobChat.ID, "Bob nebula secret")

	handler := threads.NewHandler(f.store, f.objs, f.cfg, nil, nil)
	mux := http.NewServeMux()
	requireAlice := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireAlice)

	// 1. Valid search hits /api/v1/threads/search (NOT shadowed by /api/v1/threads/{id}).
	req := httptest.NewRequest(http.MethodGet, "/api/v1/threads/search?q=nebula&limit=5", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/threads/search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Hits []struct {
			ChatID    string  `json:"chat_id"`
			ChatTitle *string `json:"chat_title"`
			Seq       int64   `json:"seq"`
			Type      string  `json:"type"`
			TS        string  `json:"ts"`
			Snippet   string  `json:"snippet"`
			Archived  bool    `json:"archived"`
			ProjectID *string `json:"project_id"`
		} `json:"hits"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, rec.Body.String())
	}
	if len(payload.Hits) != 1 || payload.Hits[0].ChatID != aliceChat.ID || payload.Truncated {
		t.Fatalf("unexpected search payload: %+v", payload)
	}
	if payload.Hits[0].ChatTitle == nil || *payload.Hits[0].ChatTitle != title || !strings.Contains(payload.Hits[0].Snippet, "nebula") {
		t.Fatalf("unexpected hit fields: %+v", payload.Hits[0])
	}

	// 2. Query too short -> 400.
	shortRec := httptest.NewRecorder()
	mux.ServeHTTP(shortRec, httptest.NewRequest(http.MethodGet, "/api/v1/threads/search?q=a", nil))
	if shortRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for 1-char query, got %d", shortRec.Code)
	}

	// 3. Invalid project_id / after timestamp -> 400.
	badProjRec := httptest.NewRecorder()
	mux.ServeHTTP(badProjRec, httptest.NewRequest(http.MethodGet, "/api/v1/threads/search?q=nebula&project_id=not-a-uuid", nil))
	if badProjRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid project_id, got %d", badProjRec.Code)
	}
	badAfterRec := httptest.NewRecorder()
	mux.ServeHTTP(badAfterRec, httptest.NewRequest(http.MethodGet, "/api/v1/threads/search?q=nebula&after=yesterday", nil))
	if badAfterRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid after timestamp, got %d", badAfterRec.Code)
	}
}

func TestThreadSearchPhrasePositionsAndStemmedNegation(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	title := "alpha beta title"
	chat1, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
	appendUserMsg(t, f, chat1.ID, "alpha beta")

	title2 := "Deploy status"
	chat2, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title2, nil)
	appendUserMsg(t, f, chat2.ID, "deploy runs cleanly")
	appendAssistantMsg(t, f, chat2.ID, "нашли ошибку в базе данных")

	// 1. Exact phrase order preserved: "alpha beta" matches, reversed "beta alpha" must NOT match
	// (neither message body nor title).
	fwd, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", `"alpha beta"`, threads.SearchOptions{})
	if err != nil {
		t.Fatalf("ThreadSearch(\"alpha beta\"): %v", err)
	}
	if len(fwd.Hits) != 1 || fwd.Hits[0].ChatID != chat1.ID {
		t.Fatalf("expected exact phrase hit on chat1, got %+v", fwd.Hits)
	}
	rev, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", `"beta alpha"`, threads.SearchOptions{})
	if err != nil {
		t.Fatalf("ThreadSearch(\"beta alpha\"): %v", err)
	}
	if len(rev.Hits) != 0 {
		t.Fatalf("expected 0 hits for reversed phrase \"beta alpha\", got %+v", rev.Hits)
	}

	// 2. Stemmed negation applies across all dictionary forms:
	// "deploy -running" must exclude "deploy runs cleanly" (both stem to "run").
	negEn, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "deploy -running", threads.SearchOptions{})
	if err != nil {
		t.Fatalf("ThreadSearch(deploy -running): %v", err)
	}
	for _, h := range negEn.Hits {
		if h.ChatID == chat2.ID && h.Type != "title" {
			t.Fatalf("expected deploy -running to exclude 'deploy runs cleanly', got %+v", h)
		}
	}

	// Russian stemmed negation: "база -ошибки" must exclude "нашли ошибку в базе данных".
	negRu, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "база -ошибки", threads.SearchOptions{})
	if err != nil {
		t.Fatalf("ThreadSearch(база -ошибки): %v", err)
	}
	if len(negRu.Hits) != 0 {
		t.Fatalf("expected 0 hits for Russian stemmed negation, got %+v", negRu.Hits)
	}
}

func TestThreadHistoryLegacyPiAroundAndAfterSeq(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	legacyTitle := "Legacy Pi imported chat"
	legacyChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &legacyTitle, nil)
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO conversations (id, record) VALUES (9201, '{}')`); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO chat_conversations (chat_id, conversation_id) VALUES ($1, 9201)`, legacyChat.ID); err != nil {
		t.Fatalf("insert chat_conversations: %v", err)
	}
	for i := 1; i <= 6; i++ {
		kind := "pi.user"
		if i%2 == 0 {
			kind = "pi.assistant"
		}
		rec := fmt.Sprintf(`{"text":"legacy-msg-%d specialtoken"}`, i)
		if i != 4 {
			rec = fmt.Sprintf(`{"text":"legacy-msg-%d"}`, i)
		}
		if _, err := f.store.Pool().Exec(ctx,
			`INSERT INTO entries (id, conversation_id, commit_seq, kind, record) VALUES ($1, 9201, $1, $2, $3)`,
			i, kind, rec,
		); err != nil {
			t.Fatalf("insert entry %d: %v", i, err)
		}
	}

	// Follow a ThreadSearch hit on seq=4 using AroundSeq and AfterSeq.
	search, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, "", "specialtoken", threads.SearchOptions{})
	if err != nil || len(search.Hits) != 1 || search.Hits[0].Seq != 4 {
		t.Fatalf("expected legacy Pi search hit at seq=4, got %+v err=%v", search, err)
	}
	hitSeq := search.Hits[0].Seq
	around, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		AroundSeq: &hitSeq,
		Limit:     4,
	})
	if err != nil {
		t.Fatalf("legacy ThreadHistory around_seq: %v", err)
	}
	wantAround := []int64{2, 3, 4, 5}
	if len(around.Events) != len(wantAround) {
		t.Fatalf("expected %d around events, got %+v", len(wantAround), around.Events)
	}
	for i, w := range wantAround {
		if around.Events[i].Seq != w {
			t.Fatalf("around[%d].Seq = %d, want %d", i, around.Events[i].Seq, w)
		}
	}
	if around.NextBeforeSeq == nil || *around.NextBeforeSeq != 2 {
		t.Fatalf("expected NextBeforeSeq=2, got %v", around.NextBeforeSeq)
	}
	if around.NextAfterSeq == nil || *around.NextAfterSeq != 5 {
		t.Fatalf("expected NextAfterSeq=5, got %v", around.NextAfterSeq)
	}

	after, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		AfterSeq: around.NextAfterSeq,
		Limit:    5,
	})
	if err != nil {
		t.Fatalf("legacy ThreadHistory after_seq: %v", err)
	}
	if len(after.Events) != 1 || after.Events[0].Seq != 6 || after.NextAfterSeq != nil {
		t.Fatalf("unexpected legacy after_seq result: %+v", after)
	}
}
