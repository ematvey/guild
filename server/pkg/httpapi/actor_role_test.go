package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/config"
	guildcrypto "guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/substrate/subtest"
	"guild.dev/server/pkg/testutil"
)

func TestActorToolsUseLiveMemberRoleAfterAdminDemotion(t *testing.T) {
	ctx := context.Background()
	pool, connStr := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	fakeIDP := subtest.NewFakeIDP()
	t.Cleanup(fakeIDP.Close)
	actorVerifier, err := fakeIDP.NewVerifier("guild-control")
	if err != nil {
		t.Fatalf("fakeIDP.NewVerifier: %v", err)
	}

	masterKeyHex, _ := guildcrypto.RandomToken()
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	mockSub := subtest.NewMockManager()

	cfg := &config.Config{
		DatabaseURL: connStr,
		DevMode:     true,
		OrgName:     "Example Org",
		Substrate: config.SubstrateConfig{
			Atespace:         "guild",
			ActorJWTAudience: "guild-control",
		},
	}

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "test", Commit: "abc"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithSubstrateManager(mockSub),
		httpapi.WithActorJWTVerifier(actorVerifier),
	)
	t.Cleanup(func() { app.Close(context.Background()) })

	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)

	orgID := guildcrypto.UUIDv7()
	aliceID := guildcrypto.UUIDv7()
	bobID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES
		  ($1::uuid, $3::uuid, 'alice@example.com', '', 'admin', 'Alice'),
		  ($2::uuid, $3::uuid, 'bob@example.com', '', 'member', 'Bob')
	`, aliceID, bobID, orgID); err != nil {
		t.Fatalf("insert users: %v", err)
	}

	// Bob publishes a skill and marks it maintainer-gated so non-admin non-maintainers cannot update it.
	if _, _, err := app.SkillsService.PublishOrUpdateSkill(ctx, skills.Actor{
		OrgID:  orgID,
		UserID: bobID,
		Role:   "member",
		Label:  "Bob",
	}, "protected-skill", "Bob's skill", "v1 body", nil, nil); err != nil {
		t.Fatalf("PublishOrUpdateSkill(bob): %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE registry_items SET maintainer_gated = true WHERE org_id = $1::uuid AND slug = 'protected-skill'`, orgID); err != nil {
		t.Fatalf("enable maintainer_gated: %v", err)
	}

	// Provision a long-lived thread Actor binding for Alice while she is still an admin.
	chat, err := app.ThreadsStore.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	actorUID := "actor-uid-alice-demote"
	actorName := "thread-alice-demote"
	if _, err := app.RuntimeStore.CreateActorBinding(ctx, runtime.ActorBindingRow{
		ActorUID:      actorUID,
		Atespace:      "guild",
		ActorName:     actorName,
		OrgID:         orgID,
		UserID:        &aliceID,
		PrincipalKind: "human",
		Email:         "alice@example.com",
		Role:          "admin", // stale role stored at provisioning time
		ChatID:        &chat.ID,
	}); err != nil {
		t.Fatalf("CreateActorBinding: %v", err)
	}

	actorJWT, err := fakeIDP.MintActorJWT("guild", actorName, actorUID, []string{"guild-control"}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT: %v", err)
	}

	callSkillPublish := func(bodyText string) (isErr bool, text string) {
		t.Helper()
		rpcReq := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "skill_publish",
				"arguments": map[string]any{
					"slug":        "protected-skill",
					"description": "Updated",
					"body":        bodyText,
				},
			},
		}
		raw, _ := json.Marshal(rpcReq)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/internal/guild-tools", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+actorJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST guild-tools: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected HTTP 200 from guild-tools, got %d", resp.StatusCode)
		}
		var out struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode rpc response: %v", err)
		}
		var msg string
		if len(out.Result.Content) > 0 {
			msg = out.Result.Content[0].Text
		}
		return out.Result.IsError, msg
	}

	// 1. While Alice is still admin in users, updating Bob's skill via guild-tools succeeds.
	if isErr, msg := callSkillPublish("v2 by active admin"); isErr {
		t.Fatalf("expected admin update to succeed before demotion, got error: %s", msg)
	}

	// 2. Demote Alice to 'member' in users WITHOUT modifying actor_bindings (binding.Role remains 'admin').
	if _, err := pool.Exec(ctx, `UPDATE users SET role = 'member' WHERE id = $1::uuid`, aliceID); err != nil {
		t.Fatalf("demote alice: %v", err)
	}

	// 3. The SAME long-lived Actor JWT MUST now be rejected by skill maintainer gate!
	isErr, msg := callSkillPublish("v3 by demoted member")
	if !isErr {
		t.Fatalf("expected demoted member actor to be blocked from updating Bob's skill, got success: %s", msg)
	}
	if !strings.Contains(strings.ToLower(msg), "maintainer") && !strings.Contains(strings.ToLower(msg), "forbidden") && !strings.Contains(strings.ToLower(msg), "admin") {
		t.Fatalf("expected maintainer/permission error after demotion, got: %s", msg)
	}
}

func TestInternalMCPServersEnforceActorToolAllowlist(t *testing.T) {
	ctx := context.Background()
	pool, connStr := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	fakeIDP := subtest.NewFakeIDP()
	t.Cleanup(fakeIDP.Close)
	actorVerifier, err := fakeIDP.NewVerifier("guild-control")
	if err != nil {
		t.Fatalf("fakeIDP.NewVerifier: %v", err)
	}

	masterKeyHex, _ := guildcrypto.RandomToken()
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	mockSub := subtest.NewMockManager()

	cfg := &config.Config{
		DatabaseURL: connStr,
		DevMode:     true,
		OrgName:     "Example Org",
		Substrate: config.SubstrateConfig{
			Atespace:         "guild",
			ActorJWTAudience: "guild-control",
		},
	}

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "test", Commit: "abc"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithSubstrateManager(mockSub),
		httpapi.WithActorJWTVerifier(actorVerifier),
	)
	t.Cleanup(func() { app.Close(context.Background()) })

	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)

	orgID := guildcrypto.UUIDv7()
	aliceID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1::uuid, $2::uuid, 'alice@example.com', '', 'member', 'Alice')
	`, aliceID, orgID); err != nil {
		t.Fatalf("insert alice: %v", err)
	}

	chat, err := app.ThreadsStore.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	actorUID := "actor-uid-restricted-allowlist"
	actorName := "sub-restricted-allowlist"
	if _, err := app.RuntimeStore.CreateActorBinding(ctx, runtime.ActorBindingRow{
		ActorUID:      actorUID,
		Atespace:      "guild",
		ActorName:     actorName,
		OrgID:         orgID,
		UserID:        &aliceID,
		PrincipalKind: "human",
		Email:         "alice@example.com",
		Role:          "member",
		ChatID:        &chat.ID,
		ToolAllowlist: []string{"thread_history"},
	}); err != nil {
		t.Fatalf("CreateActorBinding: %v", err)
	}

	actorJWT, err := fakeIDP.MintActorJWT("guild", actorName, actorUID, []string{"guild-control"}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT: %v", err)
	}

	postRPC := func(path string, payload map[string]any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+actorJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s HTTP %d", path, resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	// 1. guild-tools tools/list must expose ONLY thread_history (not app_publish or skill_publish).
	listGuild := postRPC("/api/v1/internal/guild-tools", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	guildTools, _ := listGuild["result"].(map[string]any)["tools"].([]any)
	if len(guildTools) != 1 || guildTools[0].(map[string]any)["name"] != "thread_history" {
		t.Fatalf("expected guild-tools tools/list to contain only [thread_history], got %+v", guildTools)
	}

	// 2. guild-tools tools/call for app_publish must be rejected server-side; thread_history succeeds.
	callBlocked := postRPC("/api/v1/internal/guild-tools", map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "app_publish", "arguments": map[string]any{}},
	})
	if callBlocked["error"] == nil {
		t.Fatalf("expected app_publish to be rejected by actor tool allowlist, got %+v", callBlocked)
	}
	callAllowed := postRPC("/api/v1/internal/guild-tools", map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "thread_history", "arguments": map[string]any{}},
	})
	if callAllowed["error"] != nil {
		t.Fatalf("expected thread_history to succeed under allowlist, got %+v", callAllowed)
	}

	// 3. machine-tools-write tools/list must return 0 tools and project_write call must be rejected.
	listMachine := postRPC("/api/v1/internal/machine-tools-write", map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/list",
	})
	machineTools, _ := listMachine["result"].(map[string]any)["tools"].([]any)
	if len(machineTools) != 0 {
		t.Fatalf("expected machine-tools-write tools/list to be empty under [thread_history] allowlist, got %+v", machineTools)
	}
	callMachineWrite := postRPC("/api/v1/internal/machine-tools-write", map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "project_write", "arguments": map[string]any{"path": "x.txt", "content": "hi"}},
	})
	resMap, _ := callMachineWrite["result"].(map[string]any)
	if isErr, _ := resMap["isError"].(bool); !isErr {
		t.Fatalf("expected project_write to be rejected under [thread_history] allowlist, got %+v", callMachineWrite)
	}
}
