package threads_test

import (
	"context"
	"encoding/json"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

func TestGetChatLinkedInternalThreadAccessControl(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// Seed harness + profile + board + org channel + private channel.
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	boardID := crypto.UUIDv7()
	orgChannelID := crypto.UUIDv7()
	privateChannelID := crypto.UUIDv7()

	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, NULL, 'general', 'General', 'registry.example.com/guild/harness:latest')`, harnessID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id, model_route) VALUES ($1, $2, 'worker', 'Worker', $3, 'default')`, profileID, f.orgID, harnessID)
	mustExec(`INSERT INTO boards (id, org_id, board_key, name) VALUES ($1, $2, 'OPS', 'Ops Board')`, boardID, f.orgID)
	mustExec(`INSERT INTO channels (id, org_id, name, owner_user_id, visibility) VALUES ($1, $2, 'public-ops', $3, 'org')`, orgChannelID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO channels (id, org_id, name, owner_user_id, visibility) VALUES ($1, $2, 'secret-ops', $3, 'private')`, privateChannelID, f.orgID, f.alice.ID)

	// 1. Internal chat linked to an org board task (owned by Alice) -> Bob (non-admin org member) CAN read.
	boardTaskChatID := crypto.UUIDv7()
	boardTaskID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'worker-1', true)`, boardTaskChatID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO channel_tasks (id, org_id, board_id, task_number, task_key, title, chat_id) VALUES ($1, $2, $3, 1, 'OPS-1', 'Board task', $4)`, boardTaskID, f.orgID, boardID, boardTaskChatID)

	// 2. Internal chat linked to a swarm_peers row on an org-visible channel task -> Bob CAN read.
	swarmWorkerChatID := crypto.UUIDv7()
	orgChTaskID := crypto.UUIDv7()
	swarmInstID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'worker-2', true)`, swarmWorkerChatID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO channel_tasks (id, org_id, channel_id, title) VALUES ($1, $2, $3, 'Org channel task')`, orgChTaskID, f.orgID, orgChannelID)
	mustExec(`INSERT INTO swarm_instances (id, org_id, slug, instructions, machine_pool, task_id, assigned) VALUES ($1, $2, 'ops-swarm-1', '', '', $3, true)`, swarmInstID, f.orgID, orgChTaskID)
	mustExec(`UPDATE channel_tasks SET swarm_instance_id = $1 WHERE id = $2`, swarmInstID, orgChTaskID)
	mustExec(`INSERT INTO swarm_peers (id, instance_id, profile_id, handle, status, chat_id) VALUES ($1, $2, $3, 'worker-2', 'idle', $4)`,
		crypto.UUIDv7(), swarmInstID, profileID, swarmWorkerChatID)

	// 3. Internal chat linked to a private channel task (Alice only) -> Bob CANNOT read.
	privTaskChatID := crypto.UUIDv7()
	privTaskID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'worker-3', true)`, privTaskChatID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO channel_tasks (id, org_id, channel_id, title, chat_id) VALUES ($1, $2, $3, 'Secret task', $4)`, privTaskID, f.orgID, privateChannelID, privTaskChatID)

	// 4. Internal chat linked via thread_subscriptions to org channel -> Bob CAN read; private channel -> Bob CANNOT read.
	orgSubChatID := crypto.UUIDv7()
	privSubChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'ch-agent-1', true)`, orgSubChatID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'ch-agent-2', true)`, privSubChatID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO thread_subscriptions (id, org_id, source, external_id, chat_id, profile_id) VALUES ($1, $2, 'channel_thread', $3, $4, $5)`,
		crypto.UUIDv7(), f.orgID, orgChannelID+":"+crypto.UUIDv7(), orgSubChatID, profileID)
	mustExec(`INSERT INTO thread_subscriptions (id, org_id, source, external_id, chat_id, profile_id) VALUES ($1, $2, 'channel_thread', $3, $4, $5)`,
		crypto.UUIDv7(), f.orgID, privateChannelID+":"+crypto.UUIDv7(), privSubChatID, profileID)

	// 5. Unlinked internal chat (e.g. Alice's private routine) -> Bob CANNOT read.
	unlinkedInternalChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'alice-routine', true)`, unlinkedInternalChatID, f.orgID, f.alice.ID)

	// 6. Non-internal 1:1 chat owned by Alice -> Bob CANNOT read even if referenced.
	personalChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'alice-personal', false)`, personalChatID, f.orgID, f.alice.ID)

	// 7. Singleton coordinator profile chat owned by Alice, even when linked to an org-visible
	// task comment (origin_chat_id) and org channel subscription -> Bob CANNOT read (prevents
	// cross-channel transcript leakage from private channels), while Alice owner CAN read.
	singletonProfileID := crypto.UUIDv7()
	singletonChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'Coordinator', true)`, singletonChatID, f.orgID, f.alice.ID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id, model_route, session_mode, singleton_chat_id) VALUES ($1, $2, 'coordinator', 'Coordinator', $3, 'default', 'singleton', $4)`,
		singletonProfileID, f.orgID, harnessID, singletonChatID)
	mustExec(`INSERT INTO channel_task_comments (id, org_id, task_id, kind, author_profile_id, author_label, body, metadata) VALUES ($1, $2, $3, 'event', $4, 'Coordinator', 'created task', jsonb_build_object('origin_chat_id', $5::text))`,
		crypto.UUIDv7(), f.orgID, boardTaskID, singletonProfileID, singletonChatID)
	mustExec(`INSERT INTO thread_subscriptions (id, org_id, source, external_id, chat_id, profile_id) VALUES ($1, $2, 'channel_thread', $3, $4, $5)`,
		crypto.UUIDv7(), f.orgID, orgChannelID+":"+crypto.UUIDv7(), singletonChatID, singletonProfileID)

	// Verify Bob (non-admin org member) access decisions for BOTH GetChat and CaptureThreadState.
	for _, allowed := range []struct {
		name   string
		chatID string
	}{
		{"org board task chat", boardTaskChatID},
		{"org channel swarm worker chat", swarmWorkerChatID},
		{"org channel thread subscription chat", orgSubChatID},
	} {
		if _, err := f.store.GetChat(ctx, f.orgID, allowed.chatID, f.bob); err != nil {
			t.Errorf("expected Bob to read %s (%s) via GetChat, got err: %v", allowed.name, allowed.chatID, err)
		}
		if _, err := f.store.CaptureThreadState(ctx, f.orgID, allowed.chatID, f.bob, threads.LiveBuffers{}, false); err != nil {
			t.Errorf("expected Bob to read %s (%s) via CaptureThreadState, got err: %v", allowed.name, allowed.chatID, err)
		}
	}

	for _, denied := range []struct {
		name   string
		chatID string
	}{
		{"private channel task chat", privTaskChatID},
		{"private channel thread subscription chat", privSubChatID},
		{"unlinked internal chat", unlinkedInternalChatID},
		{"personal non-internal chat", personalChatID},
		{"singleton profile chat", singletonChatID},
	} {
		if _, err := f.store.GetChat(ctx, f.orgID, denied.chatID, f.bob); err == nil {
			t.Errorf("expected Bob to be DENIED reading %s (%s) via GetChat, but succeeded", denied.name, denied.chatID)
		}
		if _, err := f.store.CaptureThreadState(ctx, f.orgID, denied.chatID, f.bob, threads.LiveBuffers{}, false); err == nil {
			t.Errorf("expected Bob to be DENIED reading %s (%s) via CaptureThreadState, but succeeded", denied.name, denied.chatID)
		}
	}

	// Owner (Alice) can still read the singleton coordinator chat via both GetChat and CaptureThreadState.
	if _, err := f.store.GetChat(ctx, f.orgID, singletonChatID, f.alice); err != nil {
		t.Errorf("expected owner Alice to read singleton profile chat via GetChat, got err: %v", err)
	}
	if _, err := f.store.CaptureThreadState(ctx, f.orgID, singletonChatID, f.alice, threads.LiveBuffers{}, false); err != nil {
		t.Errorf("expected owner Alice to read singleton profile chat via CaptureThreadState, got err: %v", err)
	}

	// 8. Execution chat owned by Bob in Alice's private channel -> once Bob has no channel access,
	// Bob (even as chat owner) is DENIED reading the linked execution chat via GetChat and CaptureThreadState.
	revokedOwnerChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'revoked-ch-agent', true)`, revokedOwnerChatID, f.orgID, f.bob.ID)
	mustExec(`INSERT INTO thread_subscriptions (id, org_id, source, external_id, chat_id, profile_id) VALUES ($1, $2, 'channel_thread', $3, $4, $5)`,
		crypto.UUIDv7(), f.orgID, privateChannelID+":"+crypto.UUIDv7(), revokedOwnerChatID, profileID)
	if _, err := f.store.GetChat(ctx, f.orgID, revokedOwnerChatID, f.bob); err == nil {
		t.Errorf("expected revoked owner Bob to be DENIED reading private-channel execution chat via GetChat, but succeeded")
	}
	if _, err := f.store.CaptureThreadState(ctx, f.orgID, revokedOwnerChatID, f.bob, threads.LiveBuffers{}, false); err == nil {
		t.Errorf("expected revoked owner Bob to be DENIED reading private-channel execution chat via CaptureThreadState, but succeeded")
	}
}

func TestToolOutputWithNULDoesNotBlockTranscript(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	chat := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx, "INSERT INTO chats (id, org_id, user_id, title) VALUES ($1,$2,$3,'Worker')", chat, f.orgID, f.alice.ID); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"a\x00b\\u0000\\\x00", "a␀b\\u0000\\␀"}, {"next", "next"}} {
		row, ok, err := f.store.AppendEvent(ctx, chat, "", "tool_result", map[string]string{"content": pair[0]})
		if err != nil || !ok {
			t.Fatalf("append failed: %v", err)
		}
		var got map[string]string
		if err := json.Unmarshal(row.Event, &got); err != nil || got["content"] != pair[1] {
			t.Fatalf("got %q: %v", got["content"], err)
		}
	}
}
