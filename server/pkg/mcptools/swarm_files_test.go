package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gitmemory"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestSwarmFiles(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, aliceID, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		VALUES ($1, $2, 'pi', 'Pi', 'guild.example.com/pi:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id, runtime_kind, external_harness)
		VALUES ($1, $2, 'pi-worker', 'Pi Worker', $3, 'external_harness', 'pi')`, profileID, orgID, harnessID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Lead Thread')`, chatID, orgID, aliceID)

	chStore := channels.NewStore(pool)
	ch, err := chStore.Create(ctx, orgID, aliceID, "swarm-room", "", nil)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	task, err := chStore.CreateTask(ctx, orgID, aliceID, false, ch.ID, channels.CreateTaskInput{
		Title:  "Run real Pi swarm",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	actorChat := chatID
	service := &channels.SwarmWorkspace{Pool: pool, Objects: s3.NewMemoryStore()}
	h := mcptools.NewHandler(mcptools.Deps{
		SwarmWorkspace: service,
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return &mcptools.ActorIdentity{
				OrgID:        orgID,
				UserID:       aliceID,
				ChatID:       actorChat,
				ProfileID:    profileID,
				ProfileLabel: "Pi Worker",
				Role:         "member",
				Email:        "alice@example.com",
				Label:        "Alice",
			}, nil
		}),
	}).WithChannelTasks(chStore).WithSwarmRuntime(chStore, nil)

	callRPC := func(method string, params any) map[string]any {
		t.Helper()
		payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(raw))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("RPC %s HTTP %d: %s", method, rr.Code, rr.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode RPC %s: %v", method, err)
		}
		return out
	}

	team, sw, directInst, peer, direct := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	mustExec("INSERT INTO teams(id,org_id,name) VALUES($1,$2,'Example')", team, orgID)
	mustExec("INSERT INTO team_members(team_id,user_id) VALUES($1,$2)", team, aliceID)
	mustExec("INSERT INTO agent_swarms(id,org_id,team_id,slug,label) VALUES($1,$2,$3,'pair','Pair')", sw, orgID, team)
	for _, id := range []string{peer, direct} {
		mustExec("INSERT INTO chats (id,org_id,user_id,title) VALUES($1,$2,$3,'Peer')", id, orgID, aliceID)
	}
	mustExec("UPDATE channel_tasks SET assignee_type='swarm',assignee_id=$2,swarm_instance_slug='pair-1' WHERE id=$1", task.ID, sw)
	var taskInst string
	if err := pool.QueryRow(ctx, "SELECT swarm_instance_id::text FROM channel_tasks WHERE id=$1", task.ID).Scan(&taskInst); err != nil {
		t.Fatalf("read task swarm_instance_id: %v", err)
	}
	mustExec("INSERT INTO swarm_peers(id,instance_id,profile_id,chat_id,handle,status,running) VALUES($1,$2,$3,$4,'a','working',true),($5,$2,$3,$6,'b','working',true)", crypto.UUIDv7(), taskInst, profileID, chatID, crypto.UUIDv7(), peer)
	mustExec("INSERT INTO swarm_instances(id,org_id,swarm_id,team_id,slug,instructions,machine_pool,task_id,assigned) VALUES($1,$2,$3,$4,'pair-2','','',$5,false)", directInst, orgID, sw, team, task.ID)
	mustExec("INSERT INTO swarm_peers(id,instance_id,profile_id,chat_id,handle,status,running) VALUES($1,$2,$3,$4,'c','working',true)", crypto.UUIDv7(), directInst, profileID, direct)

	call := func(ok bool, args map[string]any) map[string]any {
		t.Helper()
		result := callRPC("tools/call", map[string]any{"name": "swarm_memory", "arguments": args})["result"].(map[string]any)
		if result["isError"] == ok {
			t.Fatalf("unexpected result %+v", result)
		}
		content, _ := result["structuredContent"].(map[string]any)
		return content
	}
	write := map[string]any{"action": "publish", "path": "plan.md", "content": "test"}
	read := map[string]any{"action": "read", "path": "plan.md"}
	topic := func(id, action string) string {
		t.Helper()
		data, err := service.Channel(ctx, orgID, aliceID, id, profileID, action, "verification", "independent result", "result")
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	topic(peer, "subscribe")
	topic(chatID, "post")
	if !strings.Contains(topic(peer, "list"), `"unread":1`) && !strings.Contains(topic(peer, "list"), `"unread" : 1`) {
		t.Fatal(topic(peer, "list"))
	}
	if topic(direct, "read") != "[]" || !strings.Contains(topic(peer, "search"), "independent result") || !strings.Contains(topic(peer, "unread"), "independent result") || topic(peer, "unread") != "[]" {
		t.Fatal("channel cursor or scope")
	}
	first := call(true, write)
	mux := http.NewServeMux()
	channels.NewHandler(chStore, func(h http.Handler) http.Handler { return h }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: orgID, UserID: aliceID}, true
	}).WithObjects(service.Objects).RegisterSwarmRoutes(mux)
	checkFile := func(id string, status int) {
		t.Helper()
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/swarm-instances/"+id+"/file?path=plan.md", nil))
		if rr.Code != status || status == 200 && !strings.Contains(rr.Body.String(), `"content":"test"`) {
			t.Fatal(rr.Code, rr.Body.String())
		}
	}
	state, err := chStore.GetTaskSwarmInstance(ctx, orgID, aliceID, false, task.ID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil || state == nil || !strings.Contains(string(state.Workspace), "plan.md") || !strings.Contains(string(state.Workspace), "independent result") {
		t.Fatal(err, state)
	}
	checkFile(taskInst, 200)
	actorChat = peer
	if got := call(true, read); got["content"] != "test" || got["revision"] != first["revision"] {
		t.Fatal(got)
	}
	call(false, write)
	// Concurrent writes to distinct files compose cleanly via lock-free optimistic CAS.
	disjointErrs := make(chan error, 2)
	for _, tc := range []struct {
		chat string
		path string
		body string
	}{
		{chat: chatID, path: "notes-a.md", body: "alpha"},
		{chat: peer, path: "notes-b.md", body: "beta"},
	} {
		tc := tc
		go func() {
			_, err := service.Apply(ctx, orgID, aliceID, tc.chat, profileID, gitmemory.Request{
				Action: "publish", Path: tc.path, Content: &tc.body,
			})
			disjointErrs <- err
		}()
	}
	if err1, err2 := <-disjointErrs, <-disjointErrs; err1 != nil || err2 != nil {
		t.Fatalf("expected concurrent distinct-file writes to compose via CAS, got %v and %v", err1, err2)
	}
	if gotA := call(true, map[string]any{"action": "read", "path": "notes-a.md"}); gotA["content"] != "alpha" {
		t.Fatalf("notes-a.md missing after concurrent CAS: %+v", gotA)
	}
	if gotB := call(true, map[string]any{"action": "read", "path": "notes-b.md"}); gotB["content"] != "beta" {
		t.Fatalf("notes-b.md missing after concurrent CAS: %+v", gotB)
	}

	// Race two edits based on the same read. Only one may advance main.
	results := make(chan error, 2)
	for _, id := range []string{chatID, peer} {
		go func() {
			_, err := service.Apply(ctx, orgID, aliceID, id, profileID, gitmemory.Request{
				Action: "publish", Path: "plan.md", Base: first["blob"].(string), Content: &id,
			})
			results <- err
		}()
	}
	a, b := <-results, <-results
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one conflict, got %v and %v", a, b)
	}
	for _, err := range []error{a, b} {
		if err != nil && !strings.Contains(err.Error(), "file changed") {
			t.Fatal(err)
		}
	}
	if got := call(true, map[string]any{"action": "read", "path": "plan.md", "revision": first["revision"]}); got["content"] != "test" {
		t.Fatal(got)
	}
	if _, err := service.Apply(ctx, orgID, aliceID, peer, crypto.UUIDv7(), gitmemory.Request{Action: "list"}); err == nil {
		t.Fatal("accepted wrong profile")
	}
	mustExec("UPDATE swarm_peers SET status='paused', running=false WHERE chat_id=$1", peer)
	call(false, read)
	actorChat = direct
	call(false, read)
	call(true, write)
	checkFile(directInst, 200)
	mustExec("DELETE FROM team_members WHERE team_id=$1", team)
	checkFile(directInst, 403)
	call(false, read)
	actorChat = chatID
	mustExec("UPDATE channel_tasks SET swarm_instance_id=NULL, swarm_instance_slug='' WHERE id=$1", task.ID)
	call(false, read)
	if _, err := service.Channel(ctx, orgID, aliceID, chatID, profileID, "list", "", "", ""); err == nil {
		t.Fatal("old peer channel access survived task unassignment")
	}
	if err := service.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM swarm_archive_gc").Scan(&count); err != nil || count != 0 {
		t.Fatal(err, count)
	}
}
