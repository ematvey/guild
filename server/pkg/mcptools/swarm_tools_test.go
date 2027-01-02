package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/testutil"
)

type spySwarmDispatcher struct {
	mu    sync.Mutex
	woken []string
	posts []channels.SwarmPost
}

func (s *spySwarmDispatcher) RunPendingPeers(_, instanceID string) {
	s.mu.Lock()
	s.woken = append(s.woken, instanceID)
	s.mu.Unlock()
}

func (s *spySwarmDispatcher) DeliverLivePeerPost(_ context.Context, _, _ string, post channels.SwarmPost) {
	s.mu.Lock()
	s.posts = append(s.posts, post)
	s.mu.Unlock()
}

func (s *spySwarmDispatcher) wokenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.woken)
}

func TestUnifiedSwarmMCPToolsInstanceBound(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	peerAChat := crypto.UUIDv7()
	peerBChat := crypto.UUIDv7()
	outsideChat := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, aliceID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id) VALUES ($1, $2, 'worker', 'Worker', $3)`, profileID, orgID, harnessID)
	for _, cid := range []string{peerAChat, peerBChat, outsideChat} {
		mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'peer', true)`, cid, orgID, aliceID)
	}

	chStore := channels.NewStore(pool)
	sw, err := chStore.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		TeamID:                teamID,
		Slug:                  "direct-squad",
		Label:                 "Direct Squad",
		ParticipantProfileIDs: []string{profileID, profileID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	// Start a direct swarm (no task_id at all!).
	instID, err := chStore.StartDirectSwarm(ctx, orgID, aliceID, true, sw.ID, "Compare benchmarks", "")
	if err != nil {
		t.Fatalf("StartDirectSwarm: %v", err)
	}
	inst, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil || len(inst.Peers) != 2 {
		t.Fatalf("GetSwarmInstance: %+v err=%v", inst, err)
	}
	peerA, peerB := inst.Peers[0], inst.Peers[1]
	mustExec(`UPDATE swarm_peers SET chat_id = $1, status = 'working', running = true WHERE id = $2`, peerAChat, peerA.ID)
	mustExec(`UPDATE swarm_peers SET chat_id = $1, status = 'idle', running = false WHERE id = $2`, peerBChat, peerB.ID)

	// Add 14 extra idle peers so bounded roster listing is exercised via MCP.
	base := time.Now().UTC().Add(-2 * time.Hour)
	for i := 1; i <= 14; i++ {
		p, err := chStore.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
			ProfileID: sw.ParticipantProfileIDs[0],
			Handle:    fmt.Sprintf("extra-%02d", i),
		})
		if err != nil {
			t.Fatalf("add extra-%02d: %v", i, err)
		}
		mustExec(`UPDATE swarm_peers SET status='idle', last_activity_at=$2, updated_at=$2 WHERE id=$1`, p.ID, base.Add(time.Duration(i)*time.Minute))
	}

	activeChat := peerAChat
	activeProfile := peerA.ProfileID
	spy := &spySwarmDispatcher{}
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return &mcptools.ActorIdentity{
				OrgID:        orgID,
				UserID:       aliceID,
				ChatID:       activeChat,
				ProfileID:    activeProfile,
				ProfileLabel: "Worker",
				Role:         "admin",
				Email:        "alice@example.com",
				Label:        "Alice",
			}, nil
		}),
	}).WithChannelTasks(chStore).WithSwarmRuntime(chStore, spy)

	callRPC := func(method string, params any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(raw)))
		if rr.Code != http.StatusOK {
			t.Fatalf("RPC %s HTTP %d: %s", method, rr.Code, rr.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode RPC %s: %v", method, err)
		}
		return out
	}

	// 1. tools/list advertises unified instance-bound tools and NO retired task_swarm_* tools.
	listResp := callRPC("tools/list", map[string]any{})
	toolsArr := listResp["result"].(map[string]any)["tools"].([]any)
	toolNames := map[string]bool{}
	for _, item := range toolsArr {
		toolNames[item.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"swarm_post", "swarm_read", "swarm_roster", "swarm_add_peer"} {
		if !toolNames[want] {
			t.Fatalf("expected tool %q in tools/list", want)
		}
	}
	if toolNames["swarm_files"] {
		t.Fatalf("retired tool name swarm_files must not be advertised")
	}
	for _, retired := range []string{"task_swarm_assignment", "task_swarm_roster", "task_swarm_spawn_worker", "task_swarm_post", "task_swarm_read", "task_swarm_set_status"} {
		if toolNames[retired] {
			t.Fatalf("retired tool %q must not be advertised", retired)
		}
	}

	// 2. swarm_roster without task_id returns bounded active+recent peers (1 working + 12 idle = 13 visible, 3 dormant).
	rosterRes := callRPC("tools/call", map[string]any{
		"name":      "swarm_roster",
		"arguments": map[string]any{},
	})["result"].(map[string]any)
	if rosterRes["isError"] == true {
		t.Fatalf("swarm_roster error: %+v", rosterRes)
	}
	rosterSC := rosterRes["structuredContent"].(map[string]any)
	if int(rosterSC["total_peers"].(float64)) != 16 || int(rosterSC["dormant_count"].(float64)) != 3 || len(rosterSC["peers"].([]any)) != 13 {
		t.Fatalf("unexpected default roster: %+v", rosterSC)
	}
	// include_dormant=true returns all 16 peers.
	allRosterRes := callRPC("tools/call", map[string]any{
		"name":      "swarm_roster",
		"arguments": map[string]any{"include_dormant": true},
	})["result"].(map[string]any)["structuredContent"].(map[string]any)
	if len(allRosterRes["peers"].([]any)) != 16 {
		t.Fatalf("expected 16 peers with include_dormant=true, got %d", len(allRosterRes["peers"].([]any)))
	}

	// 3. swarm_post without task_id posts a public message addressing peerB and wakes pending peers.
	postRes := callRPC("tools/call", map[string]any{
		"name": "swarm_post",
		"arguments": map[string]any{
			"body":       "Baseline numbers are ready.",
			"recipients": []string{peerB.Handle},
		},
	})["result"].(map[string]any)
	if postRes["isError"] == true {
		t.Fatalf("swarm_post error: %+v", postRes)
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline) && spy.wokenCount() == 0; {
		time.Sleep(10 * time.Millisecond)
	}
	if spy.wokenCount() == 0 {
		t.Fatal("expected swarm_post to notify dispatcher")
	}

	// 4. Unified @mention addressing in swarm_post without explicit recipients.
	mentionRes := callRPC("tools/call", map[string]any{
		"name": "swarm_post",
		"arguments": map[string]any{
			"body": fmt.Sprintf("@%s please double check the latency histogram.", peerB.Handle),
		},
	})["result"].(map[string]any)
	if mentionRes["isError"] == true {
		t.Fatalf("swarm_post @mention error: %+v", mentionRes)
	}
	mentionPost := mentionRes["structuredContent"].(map[string]any)["post"].(map[string]any)
	addressedRaw, _ := mentionPost["addressed_handles"].([]any)
	if len(addressedRaw) != 1 || addressedRaw[0] != peerB.Handle {
		t.Fatalf("expected body @mention to address %s, got %+v", peerB.Handle, mentionPost)
	}

	// 5. Private DM via swarm_post(to_handle) is visible to sender & recipient when include_dms=true.
	dmRes := callRPC("tools/call", map[string]any{
		"name": "swarm_post",
		"arguments": map[string]any{
			"body":      "Side note for you only.",
			"to_handle": peerB.Handle,
		},
	})["result"].(map[string]any)
	if dmRes["isError"] == true {
		t.Fatalf("swarm_post DM error: %+v", dmRes)
	}
	readRes := callRPC("tools/call", map[string]any{
		"name":      "swarm_read",
		"arguments": map[string]any{"include_dms": true},
	})["result"].(map[string]any)
	if readRes["isError"] == true {
		t.Fatalf("swarm_read error: %+v", readRes)
	}
	posts := readRes["structuredContent"].(map[string]any)["posts"].([]any)
	if len(posts) < 4 {
		t.Fatalf("expected opening + targeted post + mention post + DM in swarm_read, got %d", len(posts))
	}

	// 6. Full room history visibility: a third peer sees room posts targeted at peerB,
	// but does NOT see private DMs between peerA and peerB.
	thirdChat := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'third', true)`, thirdChat, orgID, aliceID)
	thirdPeer, err := chStore.AddSwarmPeer(ctx, orgID, instID, channels.AddSwarmPeerInput{
		ProfileID: sw.ParticipantProfileIDs[0],
		Handle:    "observer-1",
	})
	if err != nil {
		t.Fatalf("AddSwarmPeer observer-1: %v", err)
	}
	mustExec(`UPDATE swarm_peers SET chat_id = $1, status = 'working', running = true WHERE id = $2`, thirdChat, thirdPeer.ID)
	activeChat = thirdChat
	activeProfile = thirdPeer.ProfileID
	obsRead := callRPC("tools/call", map[string]any{
		"name":      "swarm_read",
		"arguments": map[string]any{"include_dms": true},
	})["result"].(map[string]any)
	if obsRead["isError"] == true {
		t.Fatalf("observer swarm_read error: %+v", obsRead)
	}
	obsPosts := obsRead["structuredContent"].(map[string]any)["posts"].([]any)
	sawTargeted := false
	sawDM := false
	for _, raw := range obsPosts {
		m := raw.(map[string]any)
		body, _ := m["body"].(string)
		if body == "Baseline numbers are ready." {
			sawTargeted = true
		}
		if body == "Side note for you only." {
			sawDM = true
		}
	}
	if !sawTargeted {
		t.Fatalf("expected third peer to see public room post addressed to another peer; posts=%+v", obsPosts)
	}
	if sawDM {
		t.Fatalf("third peer must not see private DM between peerA and peerB")
	}
	activeChat = peerAChat
	activeProfile = peerA.ProfileID

	// 5. swarm_add_peer adds a new participant to the active swarm instance without task_id.
	addRes := callRPC("tools/call", map[string]any{
		"name": "swarm_add_peer",
		"arguments": map[string]any{
			"profile_id": sw.ParticipantProfileIDs[0],
			"handle":     "bench-verifier",
			"brief":      "Verify benchmark variance",
		},
	})["result"].(map[string]any)
	if addRes["isError"] == true {
		t.Fatalf("swarm_add_peer error: %+v", addRes)
	}
	if gotHandle := addRes["structuredContent"].(map[string]any)["peer"].(map[string]any)["handle"]; gotHandle != "bench-verifier" {
		t.Fatalf("unexpected added peer: %+v", addRes["structuredContent"])
	}

	// 6. Outside non-swarm thread is rejected.
	activeChat = outsideChat
	outsideRes := callRPC("tools/call", map[string]any{
		"name":      "swarm_roster",
		"arguments": map[string]any{},
	})["result"].(map[string]any)
	if outsideRes["isError"] != true {
		t.Fatalf("expected error for non-swarm thread, got %+v", outsideRes)
	}
}
