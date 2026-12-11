package db_test

import (
	"context"
	"math"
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

	// Seed integrations, integration_secrets, and personal MCP server.
	if maxPrefix >= "0128" {
		mustExec(`INSERT INTO integrations (org_id, name, kind, config, enabled)
			VALUES ($1, 'github', 'github', '{"team":"eng"}'::jsonb, true)`, orgID)
	} else {
		mustExec(`INSERT INTO integrations (org_id, name, config, enabled)
			VALUES ($1, 'github', '{"team":"eng"}'::jsonb, true)`, orgID)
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

	// Verify integrations, integration_secrets, user_mcp_servers, and usage_events survived intact.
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
