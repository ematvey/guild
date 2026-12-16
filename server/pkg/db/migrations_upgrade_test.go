package db_test

import (
	"context"
	"encoding/json"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"guild.dev/server/migrations"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestUpgradesFromMasterAndDevelopPreserveGatewayAndKeyData(t *testing.T) {
	t.Run("from_master_0118", func(t *testing.T) {
		testUpgradeFromBaseline(t, "0118", false)
	})
	t.Run("from_develop_0145", func(t *testing.T) {
		testUpgradeFromBaseline(t, "0145", false)
	})
	t.Run("from_v09_0165_with_usage_events", func(t *testing.T) {
		testUpgradeFromBaseline(t, "0165", true)
	})
	t.Run("from_legacy_delegation_artifacts_0145", func(t *testing.T) {
		testLegacyDelegationArtifactsSurviveUpgrade(t, "0145")
	})
	t.Run("from_legacy_delegation_artifacts_0165", func(t *testing.T) {
		testLegacyDelegationArtifactsSurviveUpgrade(t, "0165")
	})
}

func testUpgradeFromBaseline(t *testing.T, maxPrefix string, seedUsage bool) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()

	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, maxPrefix, nil); err != nil {
		t.Fatalf("ApplyPlatformMigrationsUpTo(%s): %v", maxPrefix, err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("ApplyDurableMigrations: %v", err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	personalKeyID := crypto.UUIDv7()
	revokedKeyID := crypto.UUIDv7()
	orgKeyID := crypto.UUIDv7()
	openaiProvID := crypto.UUIDv7()
	anthropicProvID := crypto.UUIDv7()
	customProvID := crypto.UUIDv7()
	userMCPID := crypto.UUIDv7()

	personalHash := crypto.SHA256HexString("gk_testpersonalkey0123456789abcdef")
	revokedHash := crypto.SHA256HexString("gk_testrevokedkey0123456789abcdef")
	orgHash := crypto.SHA256HexString("gk_testorgkey0123456789abcdef")

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Upgrade Co')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, auth_generation)
		VALUES ($1, $3, 'alice@example.com', 'hash', 'member', 'oidc', 2),
		       ($2, $3, 'admin@example.com', 'hash', 'admin', 'oidc', 1)`,
		aliceID, adminID, orgID)

	// Seed active personal key, revoked personal key, and org-wide key with preserved auth_generation.
	mustExec(`INSERT INTO api_keys (id, org_id, created_by, name, prefix, key_hash, user_id, auth_generation)
		VALUES ($1, $2, $3, 'Alice CLI', 'gk_testper', $4, $3, 2)`,
		personalKeyID, orgID, aliceID, personalHash)
	mustExec(`INSERT INTO api_keys (id, org_id, created_by, name, prefix, key_hash, user_id, auth_generation, revoked_at)
		VALUES ($1, $3, $2, 'Alice Old', 'gk_testrev', $4, $2, 2, now())`,
		revokedKeyID, aliceID, orgID, revokedHash)
	mustExec(`INSERT INTO api_keys (id, org_id, created_by, name, prefix, key_hash, user_id, auth_generation)
		VALUES ($1, $3, $2, 'Org Automation', 'gk_testorg', $4, NULL, 1)`,
		orgKeyID, adminID, orgID, orgHash)

	// Seed provider_keys with 0.7.x base_url values (without /v1 for OpenAI & Anthropic) and a custom endpoint.
	mustExec(`INSERT INTO provider_keys (id, org_id, provider, name, protocol, base_url, encrypted_key)
		VALUES ($1, $4, 'openai', 'OpenAI', 'openai', 'https://api.openai.com/', 'enc:openai-secret'),
		       ($2, $4, 'anthropic', 'Anthropic', 'anthropic', 'https://api.anthropic.com', 'enc:anthropic-secret'),
		       ($3, $4, 'local-vllm', 'Local vLLM', 'openai', 'https://llm.internal.example.com/v1', 'enc:vllm-secret')`,
		openaiProvID, anthropicProvID, customProvID, orgID)

	// Seed model_routes using legacy quota_monthly_usd, alias, context_window, and enabled state.
	mustExec(`INSERT INTO model_routes (
			org_id, model, alias, provider, enabled, context_window,
			price_per_mtok_in_usd, price_per_mtok_out_usd, quota_monthly_usd
		) VALUES
			($1, 'gpt-4o', 'GPT-4o Team', 'openai', true, 128000, 2.5, 10.0, 42.5),
			($1, 'claude-sonnet', 'Claude Sonnet', 'anthropic', false, 200000, 3.0, 15.0, 15.0),
			($1, 'local-qwen', '', 'local-vllm', true, NULL, 0, 0, NULL)`,
		orgID)

	// Seed team, integrations, integration_secrets, and personal MCP server.
	teamID := crypto.UUIDv7()
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'engineering')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID)

	var personalAgentID, personalChatID, personalRunID, personalAttachmentID string
	if maxPrefix < "0161" {
		if maxPrefix >= "0128" {
			mustExec(`INSERT INTO integrations (org_id, name, kind, config, enabled, audience, org_ceiling)
				VALUES ($1, 'github', 'github', '{"team":"eng"}'::jsonb, true, 'admins', 'read')`, orgID)
			mustExec(`INSERT INTO integrations (org_id, name, kind, config, enabled, audience, org_ceiling)
				VALUES ($1, 'notion', 'notion', '{"url":"https://mcp.notion.example.com/sse"}'::jsonb, true, 'org', 'write')`, orgID)
		} else {
			mustExec(`INSERT INTO integrations (org_id, name, config, enabled, audience, org_ceiling)
				VALUES ($1, 'github', '{"team":"eng"}'::jsonb, true, 'admins', 'read')`, orgID)
			mustExec(`INSERT INTO integrations (org_id, name, config, enabled, audience, org_ceiling)
				VALUES ($1, 'notion', '{"url":"https://mcp.notion.example.com/sse"}'::jsonb, true, 'org', 'write')`, orgID)
		}

		var slackID string
		if maxPrefix >= "0128" {
			if err := pool.QueryRow(ctx, `
				INSERT INTO integrations (org_id, name, kind, config, enabled, audience, org_ceiling)
				VALUES ($1, 'slack', 'slack', '{"endpoint":"https://mcp.slack.example.com/mcp"}'::jsonb, true, 'team', 'read')
				RETURNING id::text
			`, orgID).Scan(&slackID); err != nil {
				t.Fatalf("insert slack integration: %v", err)
			}
		} else {
			if err := pool.QueryRow(ctx, `
				INSERT INTO integrations (org_id, name, config, enabled, audience, org_ceiling)
				VALUES ($1, 'slack', '{"endpoint":"https://mcp.slack.example.com/mcp"}'::jsonb, true, 'team', 'read')
				RETURNING id::text
			`, orgID).Scan(&slackID); err != nil {
				t.Fatalf("insert slack integration: %v", err)
			}
		}
		mustExec(`INSERT INTO integration_grants (integration_id, org_id, team_id, ceiling)
			VALUES ($1::uuid, $2, $3, 'write')`, slackID, orgID, teamID)

		// Seed a retired personal agent with a chat, run, and agent attachment to verify 0160 preserves historical records.
		personalAgentID = crypto.UUIDv7()
		personalChatID = crypto.UUIDv7()
		personalThreadID := crypto.UUIDv7()
		personalRunID = crypto.UUIDv7()
		personalAttachmentID = crypto.UUIDv7()
		mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
			VALUES ($1, $2, $3, 'Assistant', 'gpt-4o', 'private', true, 'active')`,
			personalAgentID, orgID, aliceID)
		mustExec(`INSERT INTO chats (id, org_id, user_id, title)
			VALUES ($1, $2, $3, 'Personal Thread')`,
			personalChatID, orgID, aliceID)
		mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
			VALUES ($1, $2, $3, $4, 'Personal Thread', 'user')`,
			personalThreadID, personalAgentID, personalChatID, aliceID)
		mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, tokens)
			VALUES ($1, $2, $3, $4, 'message', 'succeeded', 42)`,
			personalRunID, personalAgentID, aliceID, personalThreadID)
		mustExec(`INSERT INTO attachments (id, org_id, chat_id, filename, content_type, size_bytes, object_key, author_kind, author_id, source_path)
			VALUES ($1, $2, $3, 'summary.md', 'text/markdown', 128, $4, 'agent', $5, 'outputs/summary.md')`,
			personalAttachmentID, orgID, personalChatID, "orgs/"+orgID+"/chats/"+personalChatID+"/attachments/"+personalAttachmentID+"/summary.md", personalAgentID)
	} else {
		mustExec(`INSERT INTO integrations (org_id, name, kind, label, config, enabled)
			VALUES ($1, 'github', 'github', 'GitHub', '{"team":"eng"}'::jsonb, true)`, orgID)
		// Simulate already-migrated v0.9 rows from pre-fix 0161/0162 alongside a customized connection.
		mustExec(`INSERT INTO integrations (org_id, name, kind, label, url, config, enabled, audience, org_ceiling, audience_mode, audience_ceiling)
			VALUES ($1, 'legacy-org', '', '', '', '{"url":"https://mcp.legacy-org.example.com"}'::jsonb, true, 'org', 'write', 'admins', 'read')`, orgID)
		mustExec(`INSERT INTO integration_connections (org_id, integration_name, name, label, priority, enabled, ceiling, audience_mode, allowed_roles)
			VALUES ($1, 'legacy-org', 'default', 'Customized', 100, true, 'read', 'roles', ARRAY['mcp:legacy-org:custom'])`, orgID)

		var legacyTeamID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO integrations (org_id, name, kind, label, config, enabled, audience, org_ceiling, audience_mode, audience_ceiling, team_grants)
			VALUES ($1, 'legacy-team', 'legacy-team', 'Legacy Team', '{}'::jsonb, true, 'team', 'read', 'admins', 'read', '{}'::jsonb)
			RETURNING id::text
		`, orgID).Scan(&legacyTeamID); err != nil {
			t.Fatalf("insert legacy-team integration: %v", err)
		}
		mustExec(`INSERT INTO integration_grants (integration_id, org_id, team_id, ceiling)
			VALUES ($1::uuid, $2, $3, 'write')`, legacyTeamID, orgID, teamID)

		mustExec(`INSERT INTO integrations (org_id, name, kind, label, config, enabled, audience, org_ceiling, audience_mode, audience_ceiling)
			VALUES ($1, 'v09-custom', 'custom', 'Customized', '{}'::jsonb, true, 'org', 'write', 'team', 'read')`, orgID)
	}
	mustExec(`INSERT INTO integration_secrets (org_id, integration, name, secret_enc, masked)
		VALUES ($1, 'github', 'token', 'enc:gh-pat', '••••9999')`, orgID)
	mustExec(`INSERT INTO user_mcp_servers (id, org_id, user_id, name, url, enabled)
		VALUES ($1, $2, $3, 'personal-docs', 'https://mcp.example.com/sse', true)`,
		userMCPID, orgID, aliceID)

	var seededUsageID string
	if seedUsage {
		seededUsageID = crypto.UUIDv7()
		mustExec(`INSERT INTO usage_events (id, org_id, user_id, model, provider, source, input_tokens, output_tokens, cost_usd, token_known)
			VALUES ($1, $2, $3, 'gpt-4o', 'openai', 'gateway', 1200, 300, 0.006, true)`,
			seededUsageID, orgID, aliceID)
	}

	// Apply remaining migrations up to latest, twice to verify idempotency.
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations (upgrade): %v", err)
	}
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations (idempotent repeat): %v", err)
	}

	// Verify api_keys preserved intact.
	var keyCount, activePersonal int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM api_keys WHERE org_id = $1`, orgID).Scan(&keyCount); err != nil {
		t.Fatalf("count api_keys: %v", err)
	}
	if keyCount != 3 {
		t.Fatalf("expected 3 preserved api_keys, got %d", keyCount)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM api_keys
		WHERE id = $1 AND key_hash = $2 AND user_id = $3 AND auth_generation = 2 AND revoked_at IS NULL
	`, personalKeyID, personalHash, aliceID).Scan(&activePersonal); err != nil || activePersonal != 1 {
		t.Fatalf("personal api_key modified or lost: count=%d err=%v", activePersonal, err)
	}

	// Verify provider_keys preserved and standard base URLs normalized to /v1 without breaking custom URLs.
	type provRow struct {
		baseURL string
		encKey  string
		proto   string
	}
	gotProvs := map[string]provRow{}
	pRows, err := pool.Query(ctx, `SELECT provider, base_url, encrypted_key, protocol FROM provider_keys WHERE org_id = $1`, orgID)
	if err != nil {
		t.Fatalf("query provider_keys: %v", err)
	}
	defer pRows.Close()
	for pRows.Next() {
		var p string
		var r provRow
		if err := pRows.Scan(&p, &r.baseURL, &r.encKey, &r.proto); err != nil {
			t.Fatalf("scan provider_keys: %v", err)
		}
		gotProvs[p] = r
	}
	if err := pRows.Err(); err != nil {
		t.Fatalf("iterate provider_keys: %v", err)
	}
	if gotProvs["openai"] != (provRow{"https://api.openai.com/v1", "enc:openai-secret", "openai"}) {
		t.Fatalf("unexpected upgraded openai provider row: %+v", gotProvs["openai"])
	}
	if gotProvs["anthropic"] != (provRow{"https://api.anthropic.com/v1", "enc:anthropic-secret", "anthropic"}) {
		t.Fatalf("unexpected upgraded anthropic provider row: %+v", gotProvs["anthropic"])
	}
	if gotProvs["local-vllm"] != (provRow{"https://llm.internal.example.com/v1", "enc:vllm-secret", "openai"}) {
		t.Fatalf("unexpected upgraded local-vllm provider row: %+v", gotProvs["local-vllm"])
	}

	// Verify model_routes preserved and monthly_spend_limit_usd backfilled from quota_monthly_usd.
	type routeRow struct {
		alias   string
		enabled bool
		ctxWin  int64
		capUSD  *float64
	}
	gotRoutes := map[string]routeRow{}
	rRows, err := pool.Query(ctx, `
		SELECT model, alias, enabled, COALESCE(context_window, 0), monthly_spend_limit_usd
		FROM model_routes WHERE org_id = $1
	`, orgID)
	if err != nil {
		t.Fatalf("query model_routes: %v", err)
	}
	defer rRows.Close()
	for rRows.Next() {
		var m string
		var r routeRow
		if err := rRows.Scan(&m, &r.alias, &r.enabled, &r.ctxWin, &r.capUSD); err != nil {
			t.Fatalf("scan model_routes: %v", err)
		}
		gotRoutes[m] = r
	}
	if err := rRows.Err(); err != nil {
		t.Fatalf("iterate model_routes: %v", err)
	}
	gpt4o := gotRoutes["gpt-4o"]
	if gpt4o.alias != "GPT-4o Team" || !gpt4o.enabled || gpt4o.ctxWin != 128000 || gpt4o.capUSD == nil || math.Abs(*gpt4o.capUSD-42.5) > 1e-9 {
		t.Fatalf("unexpected upgraded gpt-4o route: %+v", gpt4o)
	}
	sonnet := gotRoutes["claude-sonnet"]
	if sonnet.alias != "Claude Sonnet" || sonnet.enabled || sonnet.ctxWin != 200000 || sonnet.capUSD == nil || math.Abs(*sonnet.capUSD-15.0) > 1e-9 {
		t.Fatalf("unexpected upgraded claude-sonnet route: %+v", sonnet)
	}
	if gotRoutes["local-qwen"].capUSD != nil || !gotRoutes["local-qwen"].enabled {
		t.Fatalf("unexpected upgraded local-qwen route: %+v", gotRoutes["local-qwen"])
	}

	// Verify integrations, integration_connections, integration_secrets, user_mcp_servers, and usage_events survived intact.
	type integState struct {
		kind            string
		label           string
		url             string
		audienceMode    string
		audienceCeiling string
		teamGrantsRaw   []byte
	}
	loadInteg := func(name string) integState {
		t.Helper()
		var s integState
		if err := pool.QueryRow(ctx, `
			SELECT kind, label, url, audience_mode, audience_ceiling, team_grants
			FROM integrations WHERE org_id = $1 AND name = $2
		`, orgID, name).Scan(&s.kind, &s.label, &s.url, &s.audienceMode, &s.audienceCeiling, &s.teamGrantsRaw); err != nil {
			t.Fatalf("query integration %q: %v", name, err)
		}
		return s
	}
	type connState struct {
		audienceMode string
		ceiling      string
		allowedRoles []string
	}
	loadDefaultConn := func(name string) connState {
		t.Helper()
		var c connState
		if err := pool.QueryRow(ctx, `
			SELECT audience_mode, ceiling, COALESCE(allowed_roles, '{}')
			FROM integration_connections
			WHERE org_id = $1 AND integration_name = $2 AND name = 'default'
		`, orgID, name).Scan(&c.audienceMode, &c.ceiling, &c.allowedRoles); err != nil {
			t.Fatalf("query default connection for %q: %v", name, err)
		}
		return c
	}

	if maxPrefix < "0161" {
		gh := loadInteg("github")
		if gh.kind == "" || gh.label != "github" || gh.audienceMode != "admins" || gh.audienceCeiling != "read" {
			t.Fatalf("unexpected upgraded github integration: %+v", gh)
		}
		if ghConn := loadDefaultConn("github"); ghConn.audienceMode != "admins" || ghConn.ceiling != "read" {
			t.Fatalf("unexpected github default connection: %+v", ghConn)
		}

		notion := loadInteg("notion")
		if notion.kind == "" || notion.label != "notion" || notion.url != "https://mcp.notion.example.com/sse" ||
			notion.audienceMode != "org" || notion.audienceCeiling != "write" {
			t.Fatalf("unexpected upgraded org-shared notion integration: %+v", notion)
		}
		if notionConn := loadDefaultConn("notion"); notionConn.audienceMode != "org" || notionConn.ceiling != "write" {
			t.Fatalf("unexpected notion default connection: %+v", notionConn)
		}

		slack := loadInteg("slack")
		if slack.kind == "" || slack.label != "slack" || slack.url != "https://mcp.slack.example.com/mcp" ||
			slack.audienceMode != "team" || slack.audienceCeiling != "read" {
			t.Fatalf("unexpected upgraded team-scoped slack integration: %+v", slack)
		}
		var grants map[string]map[string]string
		if err := json.Unmarshal(slack.teamGrantsRaw, &grants); err != nil {
			t.Fatalf("unmarshal slack team_grants %q: %v", string(slack.teamGrantsRaw), err)
		}
		if grants["engineering"]["ceiling"] != "write" {
			t.Fatalf("expected slack team_grants engineering=write, got %+v", grants)
		}
		if slackConn := loadDefaultConn("slack"); slackConn.audienceMode != "roles" || slackConn.ceiling != "write" {
			t.Fatalf("unexpected slack default connection: %+v", slackConn)
		}

		// Verify retired personal agent was removed while its chat, run, and agent attachment survived 0160.
		var agentCount, chatCount, runCount, attCount int
		var runAgentID *string
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM agents WHERE id = $1`, personalAgentID).Scan(&agentCount)
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM chats WHERE id = $1`, personalChatID).Scan(&chatCount)
		if err := pool.QueryRow(ctx, `SELECT COUNT(*), MAX(agent_id::text) FROM agent_runs WHERE id = $1`, personalRunID).Scan(&runCount, &runAgentID); err != nil {
			t.Fatalf("query personal agent_run: %v", err)
		}
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM attachments WHERE id = $1`, personalAttachmentID).Scan(&attCount)
		if agentCount != 0 || chatCount != 1 || runCount != 1 || runAgentID != nil || attCount != 1 {
			t.Fatalf("unexpected personal agent retirement survival: agents=%d chats=%d runs=%d runAgentID=%v attachments=%d",
				agentCount, chatCount, runCount, runAgentID, attCount)
		}
	} else {
		legOrg := loadInteg("legacy-org")
		if legOrg.kind != "legacy-org" || legOrg.label != "legacy-org" || legOrg.url != "https://mcp.legacy-org.example.com" ||
			legOrg.audienceMode != "org" || legOrg.audienceCeiling != "write" {
			t.Fatalf("unexpected repaired legacy-org integration: %+v", legOrg)
		}
		if legConn := loadDefaultConn("legacy-org"); legConn.audienceMode != "roles" || legConn.ceiling != "read" ||
			len(legConn.allowedRoles) != 1 || legConn.allowedRoles[0] != "mcp:legacy-org:custom" {
			t.Fatalf("0167 must not clobber customized integration_connections: %+v", legConn)
		}

		legTeam := loadInteg("legacy-team")
		if legTeam.audienceMode != "team" {
			t.Fatalf("unexpected repaired legacy-team integration: %+v", legTeam)
		}
		var grants map[string]map[string]string
		if err := json.Unmarshal(legTeam.teamGrantsRaw, &grants); err != nil || grants["engineering"]["ceiling"] != "write" {
			t.Fatalf("expected repaired legacy-team team_grants engineering=write, got %s err=%v", string(legTeam.teamGrantsRaw), err)
		}

		v09Custom := loadInteg("v09-custom")
		if v09Custom.audienceMode != "team" || v09Custom.audienceCeiling != "read" {
			t.Fatalf("0167 must not overwrite already-customized v09 integration: %+v", v09Custom)
		}
	}

	var secretEnc, mcpName string
	if err := pool.QueryRow(ctx, `
		SELECT secret_enc FROM integration_secrets
		WHERE org_id = $1 AND integration = 'github' AND connection_name = 'default' AND name = 'token'
	`, orgID).Scan(&secretEnc); err != nil || secretEnc != "enc:gh-pat" {
		t.Fatalf("integration_secrets lost/corrupted: enc=%q err=%v", secretEnc, err)
	}
	if err := pool.QueryRow(ctx, `SELECT name FROM user_mcp_servers WHERE id = $1`, userMCPID).Scan(&mcpName); err != nil || mcpName != "personal-docs" {
		t.Fatalf("user_mcp_servers lost: name=%q err=%v", mcpName, err)
	}
	if seedUsage {
		var cost float64
		var inTok int64
		if err := pool.QueryRow(ctx, `SELECT input_tokens, cost_usd FROM usage_events WHERE id = $1`, seededUsageID).Scan(&inTok, &cost); err != nil || inTok != 1200 || math.Abs(cost-0.006) > 1e-9 {
			t.Fatalf("usage_events lost/corrupted: inTok=%d cost=%f err=%v", inTok, cost, err)
		}
	}
}

func testLegacyDelegationArtifactsSurviveUpgrade(t *testing.T, maxPrefix string) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()

	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, maxPrefix, nil); err != nil {
		t.Fatalf("ApplyPlatformMigrationsUpTo(%s): %v", maxPrefix, err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("ApplyDurableMigrations: %v", err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// Recreate legacy 0079_delegation_artifacts schema (NOT NULL + ON DELETE CASCADE on agents)
	// to verify both 0160 and 0167 preserve rows when retired agents are deleted.
	mustExec(`CREATE TABLE IF NOT EXISTS agent_delegation_artifacts (
		id UUID PRIMARY KEY,
		run_id UUID NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
		parent_run_id UUID NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
		agent_id UUID NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
		path TEXT NOT NULL,
		size BIGINT NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'inbox'
			CHECK (status IN ('inbox', 'staged', 'released')),
		inbox_path TEXT,
		staging_path TEXT,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		UNIQUE (run_id, path)
	)`)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	retiredAgentID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	threadID := crypto.UUIDv7()
	parentRunID := crypto.UUIDv7()
	childRunID := crypto.UUIDv7()
	artifactID := crypto.UUIDv7()

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Artifact Co')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'oidc')`, aliceID, orgID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		VALUES ($1, $2, $3, 'Assistant', 'gpt-4o', 'private', true, 'active')`,
		retiredAgentID, orgID, aliceID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Delegation Chat')`,
		chatID, orgID, aliceID)
	mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		VALUES ($1, $2, $3, $4, 'Delegation Chat', 'user')`,
		threadID, retiredAgentID, chatID, aliceID)
	mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, tokens)
		VALUES ($1, $2, $3, $4, 'message', 'succeeded', 10)`,
		parentRunID, retiredAgentID, aliceID, threadID)
	mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, parent_run_id, trigger, status, tokens)
		VALUES ($1, $2, $3, $4, $5, 'delegation', 'succeeded', 20)`,
		childRunID, retiredAgentID, aliceID, threadID, parentRunID)
	mustExec(`INSERT INTO agent_delegation_artifacts (id, run_id, parent_run_id, agent_id, path, size, status)
		VALUES ($1, $2, $3, $4, 'outputs/report.csv', 512, 'released')`,
		artifactID, childRunID, parentRunID, retiredAgentID)

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations (upgrade): %v", err)
	}
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations (idempotent repeat): %v", err)
	}

	var isNullable, delType string
	if err := pool.QueryRow(ctx, `
		SELECT is_nullable
		FROM information_schema.columns
		WHERE table_schema = 'public'
		  AND table_name = 'agent_delegation_artifacts'
		  AND column_name = 'agent_id'
	`).Scan(&isNullable); err != nil || isNullable != "YES" {
		t.Fatalf("expected agent_delegation_artifacts.agent_id nullable, got %q err=%v", isNullable, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT c.confdeltype::text
		FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
		WHERE c.conrelid = 'public.agent_delegation_artifacts'::regclass
		  AND c.contype = 'f'
		  AND c.confrelid = 'public.agents'::regclass
		  AND a.attname = 'agent_id'
	`).Scan(&delType); err != nil || delType != "n" {
		t.Fatalf("expected agent_delegation_artifacts.agent_id FK ON DELETE SET NULL ('n'), got %q err=%v", delType, err)
	}

	if maxPrefix >= "0160" {
		// On 0165+, 0160 had already run before seeding; deleting the agent after 0167 must preserve the artifact.
		mustExec(`DELETE FROM agents WHERE id = $1`, retiredAgentID)
	}

	var agentCount, artifactCount int
	var artifactAgentID *string
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM agents WHERE id = $1`, retiredAgentID).Scan(&agentCount)
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), MAX(agent_id::text)
		FROM agent_delegation_artifacts
		WHERE id = $1
	`, artifactID).Scan(&artifactCount, &artifactAgentID); err != nil {
		t.Fatalf("query agent_delegation_artifacts: %v", err)
	}
	if agentCount != 0 || artifactCount != 1 || artifactAgentID != nil {
		t.Fatalf("expected retired agent deleted and artifact preserved with agent_id=NULL, got agents=%d artifacts=%d agent_id=%v",
			agentCount, artifactCount, artifactAgentID)
	}
}

func TestMigration0172ChatTypesAndLegacyRoutineThreads(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0171", nil); err != nil {
		t.Fatalf("ApplyPlatformMigrationsUpTo(0171): %v", err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("ApplyDurableMigrations: %v", err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Routine Migration Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
		VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'oidc')`, userID, orgID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		VALUES ($1, $2, $3, 'Migrated Agent', 'gpt-4o', 'private', false, 'active')`, agentID, orgID, userID)

	routineA := crypto.UUIDv7()
	routineB := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, name, kind, schedule, timezone, prompt, delivery)
		VALUES ($1, $2, $3, $3, 'Morning digest', 'cron', '0 9 * * *', 'UTC', 'Morning prompt', 'thread'),
		       ($4, $2, $3, $3, 'Evening digest', 'cron', '0 18 * * *', 'UTC', 'Evening prompt', 'new_chat')`,
		routineA, orgID, userID, routineB)

	feedChat := crypto.UUIDv7()
	runSixDigit := crypto.UUIDv7()
	runThreeDigit := crypto.UUIDv7()
	runOrphan := crypto.UUIDv7()
	runInternal := crypto.UUIDv7()
	runAgentThread := crypto.UUIDv7()
	runNewChat := crypto.UUIDv7()
	subagentChat := crypto.UUIDv7()
	normalChat := crypto.UUIDv7()
	ordinarySuffix := crypto.UUIDv7()
	ordinaryRunSuffix := crypto.UUIDv7()

	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES
		($1, $2, $3, 'Morning digest', false),
		($4, $2, $3, 'Morning digest — 2026-10-25T11:15:00.000000Z', false),
		($5, $2, $3, 'Morning digest — 2026-11-03T13:05:47.139Z', false),
		($6, $2, $3, 'Removed routine — 2026-10-25T11:20:00Z', false),
		($7, $2, $3, 'Internal routine run', true),
		($8, $2, $3, 'Agent thread routine run', false),
		($9, $2, $3, 'Evening digest — 2026-11-03T13:05:47.139Z', false),
		($10, $2, $3, 'Subagent child', false),
		($11, $2, $3, 'Normal chat', false),
		($12, $2, $3, 'Launch plan — 2026-10-25T11:25:00Z', false),
		($13, $2, $3, 'Budget review — 2026-10-25T11:30:00Z', false)`,
		feedChat, orgID, userID, runSixDigit, runThreeDigit, runOrphan, runInternal, runAgentThread, runNewChat, subagentChat, normalChat, ordinarySuffix, ordinaryRunSuffix)
	mustExec(`UPDATE chats SET parent_chat_id = $2 WHERE id = $1`, subagentChat, feedChat)

	mustExec(`INSERT INTO agent_runs (id, user_id, thread_id, routine_id, trigger, status, tokens, chat_id, org_id) VALUES
		($1, $2, NULL, $3, 'routine', 'succeeded', 1, $4, $5),
		($6, $2, NULL, $3, 'routine', 'succeeded', 1, $7, $5),
		($8, $2, NULL, $3, 'routine', 'succeeded', 1, $9, $5),
		($10, $2, NULL, $11, 'routine', 'succeeded', 1, $12, $5)`,
		crypto.UUIDv7(), userID, routineA, runSixDigit, orgID,
		crypto.UUIDv7(), runThreeDigit,
		crypto.UUIDv7(), runInternal,
		crypto.UUIDv7(), routineB, runNewChat)
	mustExec(`INSERT INTO agent_runs (id, user_id, thread_id, routine_id, trigger, status, tokens, chat_id, org_id) VALUES
		($1, $2, NULL, NULL, 'routine', 'succeeded', 1, $3, $4),
		($5, $2, NULL, NULL, 'message', 'succeeded', 1, $6, $4)`,
		crypto.UUIDv7(), userID, runOrphan, orgID, crypto.UUIDv7(), ordinaryRunSuffix)

	agentThreadID := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, title, user_id, type, routine_id)
		VALUES ($1, $2, $3, 'Agent thread routine run', $4, 'routine', $5)`,
		agentThreadID, agentID, runAgentThread, userID, routineA)

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations repeat: %v", err)
	}

	assertChat := func(id, wantType, wantTitle string, wantInternal bool, wantParent *string) {
		t.Helper()
		var gotType, title string
		var internal bool
		var parent *string
		if err := pool.QueryRow(ctx,
			`SELECT type, internal, title, parent_chat_id::text FROM chats WHERE id = $1::uuid`, id,
		).Scan(&gotType, &internal, &title, &parent); err != nil {
			t.Fatalf("read chat %s: %v", id, err)
		}
		if gotType != wantType || internal != wantInternal || title != wantTitle {
			t.Fatalf("chat %s: type=%q internal=%v title=%q, want type=%q internal=%v title=%q",
				id, gotType, internal, title, wantType, wantInternal, wantTitle)
		}
		if wantParent == nil {
			if parent != nil {
				t.Fatalf("chat %s: parent=%q, want nil", id, *parent)
			}
		} else if parent == nil || *parent != *wantParent {
			t.Fatalf("chat %s: parent=%v, want %q", id, parent, *wantParent)
		}
	}

	assertChat(feedChat, "user", "Morning digest", false, nil)
	assertChat(runSixDigit, "routine", "Morning digest — 2026-10-25T11:15:00.000000Z", true, &feedChat)
	assertChat(runThreeDigit, "routine", "Morning digest — 2026-11-03T13:05:47.139Z", true, &feedChat)
	assertChat(runOrphan, "routine", "Removed routine — 2026-10-25T11:20:00Z", true, nil)
	assertChat(runInternal, "routine", "Internal routine run", true, &feedChat)
	assertChat(runAgentThread, "routine", "Agent thread routine run", true, &feedChat)
	assertChat(runNewChat, "routine", "Evening digest — 2026-11-03T13:05:47.139Z", true, nil)
	assertChat(subagentChat, "subagent", "Subagent child", false, &feedChat)
	assertChat(normalChat, "user", "Normal chat", false, nil)
	assertChat(ordinarySuffix, "user", "Launch plan — 2026-10-25T11:25:00Z", false, nil)
	assertChat(ordinaryRunSuffix, "user", "Budget review — 2026-10-25T11:30:00Z", false, nil)

	var deliveryA, deliveryB *string
	if err := pool.QueryRow(ctx, `SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1::uuid`, routineA).Scan(&deliveryA); err != nil {
		t.Fatalf("read routine A delivery: %v", err)
	}
	if deliveryA == nil || *deliveryA != feedChat {
		t.Fatalf("routine A delivery_chat_id=%v, want %q", deliveryA, feedChat)
	}
	if err := pool.QueryRow(ctx, `SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1::uuid`, routineB).Scan(&deliveryB); err != nil {
		t.Fatalf("read routine B delivery: %v", err)
	}
	if deliveryB != nil {
		t.Fatalf("routine B delivery_chat_id=%q, want nil", *deliveryB)
	}

	occID := crypto.UUIDv7()
	mustExec(`INSERT INTO routine_occurrences (id, routine_id, occurrence_key, scheduled_for)
		VALUES ($1, $2, $3, now())`, occID, routineA, "sched:"+occID)
	if _, err := pool.Exec(ctx, `UPDATE routine_occurrences SET run_chat_id = $2 WHERE id = $1`, occID, runSixDigit); err != nil {
		t.Fatalf("set routine_occurrences.run_chat_id: %v", err)
	}
	var storedRunChat *string
	if err := pool.QueryRow(ctx, `SELECT run_chat_id::text FROM routine_occurrences WHERE id = $1`, occID).Scan(&storedRunChat); err != nil {
		t.Fatalf("read run_chat_id: %v", err)
	}
	if storedRunChat == nil || *storedRunChat != runSixDigit {
		t.Fatalf("run_chat_id=%v, want %q", storedRunChat, runSixDigit)
	}
}

func TestMigration0173RestoresDetachedRoutineDeliveryThread(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0172", nil); err != nil {
		t.Fatalf("ApplyPlatformMigrationsUpTo(0172): %v", err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("ApplyDurableMigrations: %v", err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	routineID := crypto.UUIDv7()
	feedChat := crypto.UUIDv7()
	detachedChat := crypto.UUIDv7()
	run1 := crypto.UUIDv7()
	run2 := crypto.UUIDv7()
	occ1 := crypto.UUIDv7()
	occ2 := crypto.UUIDv7()

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Routine Delivery Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
		VALUES ($1, $2, 'carol@example.com', 'hash', 'member', 'oidc')`, userID, orgID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, created_at) VALUES
		($1, $2, $3, 'Morning digest', now() - interval '30 days'),
		($4, $2, $3, 'Morning digest', now() - interval '1 day')`,
		feedChat, orgID, userID, detachedChat)
	mustExec(`INSERT INTO thread_events (id, chat_id, type, payload, created_at)
		VALUES ($1, $2, 'assistant_message', '{"type":"assistant_message","posted":true,"blocks":[{"type":"text","text":"Earlier digest"}]}'::jsonb, now() - interval '10 days')`,
		crypto.UUIDv7(), feedChat)
	mustExec(`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, name, kind, schedule, timezone, prompt, delivery, delivery_chat_id)
		VALUES ($1, $2, $3, $3, 'Morning digest', 'cron', '0 9 * * *', 'UTC', 'Morning prompt', 'thread', $4)`,
		routineID, orgID, userID, detachedChat)

	for _, at := range []string{"2026-12-14 04:00:00+00", "2026-12-15 04:00:00+00"} {
		eventID := crypto.UUIDv7()
		mustExec(`INSERT INTO thread_events (id, chat_id, type, payload, created_at)
			VALUES ($1, $2, 'user_message', jsonb_build_object('content', 'Morning prompt'), $3::timestamptz),
			       ($4, $2, 'assistant_message', jsonb_build_object('blocks', jsonb_build_array(jsonb_build_object('type', 'text', 'text', 'Final output'))), $3::timestamptz + interval '1 minute')`,
			eventID, detachedChat, at, crypto.UUIDv7())
	}

	mustExec(`INSERT INTO agent_runs (id, user_id, thread_id, routine_id, trigger, status, tokens, chat_id, org_id, summary, started_at, finished_at) VALUES
		($1, $2, NULL, $3, 'routine', 'succeeded', 1, $4, $5, 'Summary one', '2026-12-14 04:00:00+00', '2026-12-14 04:02:38+00'),
		($6, $2, NULL, $3, 'routine', 'succeeded', 1, $4, $5, 'Summary two', '2026-12-15 04:00:00+00', '2026-12-15 04:00:29+00')`,
		run1, userID, routineID, detachedChat, orgID, run2)
	mustExec(`INSERT INTO routine_occurrences (id, routine_id, occurrence_key, scheduled_for, run_id) VALUES
		($1, $3, 'routine:2026-12-14', '2026-12-14 04:00:00+00', $4),
		($2, $3, 'routine:2026-12-15', '2026-12-15 04:00:00+00', $5)`,
		occ1, occ2, routineID, run1, run2)

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations repeat: %v", err)
	}

	var deliveryChat string
	if err := pool.QueryRow(ctx, `SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1`, routineID).Scan(&deliveryChat); err != nil {
		t.Fatalf("read routine delivery: %v", err)
	}
	if deliveryChat != feedChat {
		t.Fatalf("delivery_chat_id=%s, want %s", deliveryChat, feedChat)
	}

	var chatType string
	var internal bool
	var parent *string
	if err := pool.QueryRow(ctx, `SELECT type, internal, parent_chat_id::text FROM chats WHERE id = $1`, detachedChat).Scan(&chatType, &internal, &parent); err != nil {
		t.Fatalf("read detached chat: %v", err)
	}
	if chatType != "routine" || !internal || parent == nil || *parent != feedChat {
		t.Fatalf("detached chat: type=%q internal=%v parent=%v, want routine/true/%s", chatType, internal, parent, feedChat)
	}

	for _, occID := range []string{occ1, occ2} {
		var runChat *string
		if err := pool.QueryRow(ctx, `SELECT run_chat_id::text FROM routine_occurrences WHERE id = $1`, occID).Scan(&runChat); err != nil {
			t.Fatalf("read occurrence %s: %v", occID, err)
		}
		if runChat == nil || *runChat != detachedChat {
			t.Fatalf("occurrence %s run_chat_id=%v, want %s", occID, runChat, detachedChat)
		}
	}

	var posted int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id = $1 AND type = 'assistant_message' AND payload->>'posted' = 'true'`, feedChat).Scan(&posted); err != nil {
		t.Fatalf("count feed posted: %v", err)
	}
	if posted != 3 {
		t.Fatalf("feed posted messages=%d, want 3", posted)
	}
	var promptsInFeed int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id = $1 AND type = 'user_message'`, feedChat).Scan(&promptsInFeed); err != nil {
		t.Fatalf("count feed prompts: %v", err)
	}
	if promptsInFeed != 0 {
		t.Fatalf("feed user messages=%d, want 0", promptsInFeed)
	}
	var summaries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM thread_events e
		WHERE e.chat_id = $1 AND e.type = 'assistant_message' AND e.payload->>'posted' = 'true'
		  AND (e.payload->'blocks' @> '[{"type":"text","text":"Summary one"}]'::jsonb
		    OR e.payload->'blocks' @> '[{"type":"text","text":"Summary two"}]'::jsonb)`, feedChat).Scan(&summaries); err != nil {
		t.Fatalf("count feed summaries: %v", err)
	}
	if summaries != 2 {
		t.Fatalf("feed summaries=%d, want 2", summaries)
	}
}

func TestRestoreRoutineThreadProvenanceScript(t *testing.T) {
	for _, tool := range []string{"pg_dump", "psql", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed: %v", tool, err)
		}
	}
	script, err := filepath.Abs("../../../scripts/restore-routine-thread-provenance.py")
	if err != nil {
		t.Fatalf("resolve script path: %v", err)
	}
	if _, err := filepath.Glob(script); err != nil {
		t.Fatalf("script path: %v", err)
	}

	ctx := context.Background()
	sourcePool, sourceURL := testutil.NewTestDB(t)
	for _, q := range []string{
		`CREATE TABLE agent_routines (id uuid PRIMARY KEY)`,
		`CREATE TABLE agent_threads (id uuid PRIMARY KEY, chat_id uuid, type text, routine_id uuid, routine_feed boolean, origin_thread_id uuid)`,
		`CREATE TABLE agent_runs (id uuid PRIMARY KEY, thread_id uuid, routine_id uuid)`,
	} {
		if _, err := sourcePool.Exec(ctx, q); err != nil {
			t.Fatalf("create source table: %v", err)
		}
	}

	routineA := crypto.UUIDv7()
	routineB := crypto.UUIDv7()
	routineDeleted := crypto.UUIDv7()
	feedChat := crypto.UUIDv7()
	runAChat := crypto.UUIDv7()
	runBChat := crypto.UUIDv7()
	outputBChat := crypto.UUIDv7()
	runOrphanChat := crypto.UUIDv7()
	threadFeed := crypto.UUIDv7()
	threadRunA := crypto.UUIDv7()
	threadRunB := crypto.UUIDv7()
	threadOutputB := crypto.UUIDv7()
	threadRunOrphan := crypto.UUIDv7()
	runA := crypto.UUIDv7()
	runB := crypto.UUIDv7()
	runOrphan := crypto.UUIDv7()

	mustSource := func(q string, args ...any) {
		t.Helper()
		if _, err := sourcePool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("source exec: %v", err)
		}
	}
	mustSource(`INSERT INTO agent_routines (id) VALUES ($1), ($2)`, routineA, routineB)
	mustSource(`INSERT INTO agent_threads (id, chat_id, type, routine_id, routine_feed, origin_thread_id) VALUES
		($1, $2, 'user', $3, true, NULL),
		($4, $5, 'routine', $3, false, NULL),
		($6, $7, 'routine', $8, false, NULL),
		($9, $10, 'user', NULL, false, $6),
		($11, $12, 'routine', $13, false, NULL)`,
		threadFeed, feedChat, routineA,
		threadRunA, runAChat,
		threadRunB, runBChat, routineB,
		threadOutputB, outputBChat,
		threadRunOrphan, runOrphanChat, routineDeleted)
	mustSource(`INSERT INTO agent_runs (id, thread_id, routine_id) VALUES
		($1, $2, $3), ($4, $5, $6), ($7, $8, $9)`,
		runA, threadRunA, routineA,
		runB, threadRunB, routineB,
		runOrphan, threadRunOrphan, routineDeleted)

	dumpPath := filepath.Join(t.TempDir(), "source.dump")
	dumpCmd := exec.Command("pg_dump", "--format=custom", "--file", dumpPath,
		"--table=agent_threads", "--table=agent_runs", "--table=agent_routines", sourceURL)
	if out, err := dumpCmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "server version mismatch") {
			t.Skipf("pg_dump version does not match the test PostgreSQL server: %s", strings.TrimSpace(string(out)))
		}
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}

	targetPool, targetURL := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, targetPool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	mustTarget := func(q string, args ...any) {
		t.Helper()
		if _, err := targetPool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("target exec: %v", err)
		}
	}
	mustTarget(`INSERT INTO orgs (id, name) VALUES ($1, 'Restore Org')`, orgID)
	mustTarget(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'oidc')`, userID, orgID)
	mustTarget(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES
		($1, $2, $3, 'Morning digest', false),
		($4, $2, $3, 'Morning digest — 2026-10-25T11:15:00.000000Z', false),
		($5, $2, $3, 'Evening digest — 2026-10-25T12:00:00Z', false),
		($6, $2, $3, 'Evening digest result', false),
		($7, $2, $3, 'Removed routine — 2026-10-25T11:20:00Z', false)`,
		feedChat, orgID, userID, runAChat, runBChat, outputBChat, runOrphanChat)
	mustTarget(`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, name, kind, schedule, timezone, prompt, delivery)
		VALUES ($1, $2, $3, $3, 'Morning digest', 'cron', '0 9 * * *', 'UTC', 'Morning prompt', 'thread'),
		       ($4, $2, $3, $3, 'Evening digest', 'cron', '0 18 * * *', 'UTC', 'Evening prompt', 'new_chat')`,
		routineA, orgID, userID, routineB)

	runScript := func() {
		t.Helper()
		cmd := exec.Command("python3", script, "--dump", dumpPath, "--database-url", targetURL)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restore script: %v\n%s", err, out)
		}
	}
	runScript()
	runScript()

	assertTargetChat := func(id, wantType string, wantInternal bool, wantParent *string) {
		t.Helper()
		var gotType string
		var internal bool
		var parent *string
		if err := targetPool.QueryRow(ctx,
			`SELECT type, internal, parent_chat_id::text FROM chats WHERE id = $1::uuid`, id,
		).Scan(&gotType, &internal, &parent); err != nil {
			t.Fatalf("read chat %s: %v", id, err)
		}
		if gotType != wantType || internal != wantInternal {
			t.Fatalf("chat %s: type=%q internal=%v, want type=%q internal=%v", id, gotType, internal, wantType, wantInternal)
		}
		if wantParent == nil {
			if parent != nil {
				t.Fatalf("chat %s: parent=%q, want nil", id, *parent)
			}
		} else if parent == nil || *parent != *wantParent {
			t.Fatalf("chat %s: parent=%v, want %q", id, parent, *wantParent)
		}
	}

	assertTargetChat(feedChat, "user", false, nil)
	assertTargetChat(runAChat, "routine", true, &feedChat)
	assertTargetChat(runBChat, "routine", true, &outputBChat)
	assertTargetChat(outputBChat, "user", false, nil)
	assertTargetChat(runOrphanChat, "routine", true, nil)

	var deliveryA *string
	if err := targetPool.QueryRow(ctx, `SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1::uuid`, routineA).Scan(&deliveryA); err != nil {
		t.Fatalf("read routine A delivery: %v", err)
	}
	if deliveryA == nil || *deliveryA != feedChat {
		t.Fatalf("routine A delivery_chat_id=%v, want %q", deliveryA, feedChat)
	}
	var deliveryB *string
	if err := targetPool.QueryRow(ctx, `SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1::uuid`, routineB).Scan(&deliveryB); err != nil {
		t.Fatalf("read routine B delivery: %v", err)
	}
	if deliveryB != nil {
		t.Fatalf("routine B delivery_chat_id=%q, want nil", *deliveryB)
	}
}

func TestMigration0174RepairsLegacyRoutineThreadsMissedByEarlier0172(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0171", nil); err != nil {
		t.Fatalf("ApplyPlatformMigrationsUpTo(0171): %v", err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("ApplyDurableMigrations: %v", err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// State left by the earlier accepted 0172 hash: its schema exists, but its
	// data backfill missed whole-second titles.
	mustExec(`ALTER TABLE chats ADD COLUMN type TEXT NOT NULL DEFAULT 'user'`)
	mustExec(`ALTER TABLE chats ADD CONSTRAINT chats_type_check CHECK (type IN ('user', 'subagent', 'routine'))`)
	mustExec(`ALTER TABLE routine_occurrences ADD COLUMN run_chat_id UUID REFERENCES chats(id) ON DELETE SET NULL`)
	mustExec(`CREATE INDEX chats_routine_parent_idx ON chats (parent_chat_id, created_at DESC) WHERE type = 'routine'`)
	mustExec(`INSERT INTO schema_history (name, content_hash)
		VALUES ('0172_legacy_routine_threads', '88998d23f20e32f899e3a533b69d226c964c700fe00e5328aa58c4a8e848c541')`)

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	routineID := crypto.UUIDv7()
	feedChat := crypto.UUIDv7()
	wholeSecondRun := crypto.UUIDv7()
	ordinarySuffix := crypto.UUIDv7()
	ordinaryRunSuffix := crypto.UUIDv7()
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Routine Repair Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type)
		VALUES ($1, $2, 'dave@example.com', 'hash', 'member', 'oidc')`, userID, orgID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES
		($1, $2, $3, 'Morning digest', false),
		($4, $2, $3, 'Morning digest — 2026-10-25T11:20:00Z', false),
		($5, $2, $3, 'Launch plan — 2026-10-25T11:25:00Z', false),
		($6, $2, $3, 'Budget review — 2026-10-25T11:30:00Z', false)`,
		feedChat, orgID, userID, wholeSecondRun, ordinarySuffix, ordinaryRunSuffix)
	mustExec(`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, name, kind, schedule, timezone, prompt, delivery)
		VALUES ($1, $2, $3, $3, 'Morning digest', 'cron', '0 9 * * *', 'UTC', 'Morning prompt', 'thread')`,
		routineID, orgID, userID)
	mustExec(`INSERT INTO agent_runs (id, user_id, thread_id, routine_id, trigger, status, tokens, chat_id, org_id) VALUES
		($1, $2, NULL, $3, 'routine', 'succeeded', 1, $4, $5),
		($6, $2, NULL, NULL, 'message', 'succeeded', 1, $7, $5)`,
		crypto.UUIDv7(), userID, routineID, wholeSecondRun, orgID, crypto.UUIDv7(), ordinaryRunSuffix)

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations repeat: %v", err)
	}

	var gotType string
	var internal bool
	var parent *string
	if err := pool.QueryRow(ctx, `SELECT type, internal, parent_chat_id::text FROM chats WHERE id = $1`, wholeSecondRun).Scan(&gotType, &internal, &parent); err != nil {
		t.Fatalf("read repaired run chat: %v", err)
	}
	if gotType != "routine" || !internal || parent == nil || *parent != feedChat {
		t.Fatalf("repaired run chat type=%q internal=%v parent=%v, want routine/true/%s", gotType, internal, parent, feedChat)
	}
	var delivery *string
	if err := pool.QueryRow(ctx, `SELECT delivery_chat_id::text FROM agent_routines WHERE id = $1`, routineID).Scan(&delivery); err != nil {
		t.Fatalf("read routine delivery: %v", err)
	}
	if delivery == nil || *delivery != feedChat {
		t.Fatalf("routine delivery_chat_id=%v, want %s", delivery, feedChat)
	}
	for _, id := range []string{ordinarySuffix, ordinaryRunSuffix} {
		var ordinaryType string
		var ordinaryInternal bool
		var ordinaryParent *string
		if err := pool.QueryRow(ctx, `SELECT type, internal, parent_chat_id::text FROM chats WHERE id = $1`, id).Scan(&ordinaryType, &ordinaryInternal, &ordinaryParent); err != nil {
			t.Fatalf("read ordinary suffix chat %s: %v", id, err)
		}
		if ordinaryType != "user" || ordinaryInternal || ordinaryParent != nil {
			t.Fatalf("ordinary suffix chat %s: type=%q internal=%v parent=%v, want user/false/nil", id, ordinaryType, ordinaryInternal, ordinaryParent)
		}
	}
}
