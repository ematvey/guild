package gateway_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/testutil"
)

func TestIntegrationUsageAndAdoptionAnalytics(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	// Create 4 Revenue users (3 active in Guild, 1 inactive) + 1 deactivated SCIM user + 1 Account Mgmt user.
	salesTeamID := uuid.NewString()
	acctTeamID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1::uuid, $2::uuid, 'Revenue'), ($3::uuid, $2::uuid, 'Account Management')`,
		salesTeamID, org.orgID, acctTeamID); err != nil {
		t.Fatalf("seed teams: %v", err)
	}

	insertUser := func(email, name string, active bool, teamID string) string {
		uid := uuid.NewString()
		if _, err := pool.Exec(ctx, `
			INSERT INTO users (id, org_id, email, password_hash, role, display_name, active)
			VALUES ($1::uuid, $2::uuid, $3, 'x', 'member', $4, $5)
		`, uid, org.orgID, email, name, active); err != nil {
			t.Fatalf("insert user %s: %v", email, err)
		}
		if teamID != "" {
			if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, teamID, uid); err != nil {
				t.Fatalf("insert team_member %s: %v", email, err)
			}
		}
		return uid
	}

	aliceID := insertUser("alice.sales@example.com", "Alice Chen", true, salesTeamID)
	elenaID := insertUser("elena.sales@example.com", "Elena Vance", true, salesTeamID)
	marcusID := insertUser("marcus.sales@example.com", "Marcus Cole", true, salesTeamID)
	jordanID := insertUser("jordan.sales@example.com", "Jordan Patel", true, salesTeamID)
	_ = insertUser("deactivated.sales@example.com", "Deactivated User", false, salesTeamID)
	davidID := insertUser("david.am@example.com", "David Kim", true, acctTeamID)

	// Upsert HubSpot Personal (required for Sales, optional for Account Management).
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "hubspot-personal",
		Kind:    "hubspot",
		Label:   "HubSpot · Personal",
		Mode:    "per_user_oauth",
		URL:     "https://mcp.hubspot.com",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:       true,
			Method:        "oauth_static",
			Ceiling:       "write",
			AudienceMode:  "teams",
			AllowedTeams:  []string{"Revenue", "Account Management"},
			RequiredTeams: []string{"Revenue"},
		},
	}); err != nil {
		t.Fatalf("upsert hubspot-personal: %v", err)
	}

	// Seed member connection states:
	// - Alice (Sales, active): connected
	// - Elena (Sales, active): expired
	// - Marcus (Sales, active): not connected
	// - Jordan (Sales, inactive): not connected
	// - David (Account Mgmt, active): connected
	now := time.Now().UTC()
	if _, err := pool.Exec(ctx, `
		INSERT INTO member_integration_connections (org_id, user_id, integration_name, status, last_error, connected_at)
		VALUES
			($1::uuid, $2::uuid, 'hubspot-personal', 'connected', '', $5),
			($1::uuid, $3::uuid, 'hubspot-personal', 'expired', 'refresh token revoked', $5),
			($1::uuid, $4::uuid, 'hubspot-personal', 'connected', '', $5)
	`, org.orgID, aliceID, elenaID, davidID, now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("seed member connections: %v", err)
	}

	// Mark Alice, Elena, Marcus, David as recently active via usage_events; Jordan was active 40 days ago.
	seedActivity := func(uid string, at time.Time) {
		if _, err := pool.Exec(ctx, `
			INSERT INTO usage_events (id, org_id, user_id, model, provider, source, input_tokens, output_tokens, created_at)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'gpt-5', 'openai', 'gateway', 100, 50, $4)
		`, uuid.NewString(), org.orgID, uid, at); err != nil {
			t.Fatalf("seed usage_events: %v", err)
		}
	}
	seedActivity(aliceID, now.Add(-2*time.Hour))
	seedActivity(elenaID, now.Add(-6*time.Hour))
	seedActivity(marcusID, now.Add(-1*time.Hour))
	seedActivity(davidID, now.Add(-3*time.Hour))
	seedActivity(jordanID, now.AddDate(0, 0, -40))

	// Seed tool audit events:
	// - Alice: 2 ok calls (100ms, 300ms) + 1 approval_required (must NOT count as error)
	// - Elena: 1 error call (500ms, "401 unauthorized")
	store.RecordAudit(ctx, gateway.AuditEventRow{
		OrgID: org.orgID, UserID: &aliceID, IntegrationName: "hubspot-personal",
		ConnectionName: "personal", ToolName: "search_crm_objects", Via: "actor_mcp", Outcome: "ok", LatencyMs: 100,
	})
	store.RecordAudit(ctx, gateway.AuditEventRow{
		OrgID: org.orgID, UserID: &aliceID, IntegrationName: "hubspot-personal",
		ConnectionName: "personal", ToolName: "search_crm_objects", Via: "actor_mcp", Outcome: "ok", LatencyMs: 300,
	})
	store.RecordAudit(ctx, gateway.AuditEventRow{
		OrgID: org.orgID, UserID: &aliceID, IntegrationName: "hubspot-personal",
		ConnectionName: "personal", ToolName: "update_contact", Via: "actor_mcp", Outcome: "approval_required", LatencyMs: 10,
	})
	store.RecordAudit(ctx, gateway.AuditEventRow{
		OrgID: org.orgID, UserID: &elenaID, IntegrationName: "hubspot-personal",
		ConnectionName: "personal", ToolName: "update_contact", Via: "actor_mcp", Outcome: "error", LatencyMs: 500, ErrorText: "401 unauthorized",
	})

	// 1. Verify Usage Summary
	sum, err := store.GetUsageSummary(ctx, org.orgID, 30)
	if err != nil {
		t.Fatalf("GetUsageSummary: %v", err)
	}
	if sum.Totals.Calls != 4 || sum.Totals.Errors != 1 || sum.Totals.People != 2 {
		t.Fatalf("unexpected usage summary totals: %+v", sum.Totals)
	}
	if len(sum.Items) != 1 || sum.Items[0].Slug != "hubspot-personal" || sum.Items[0].Calls != 4 {
		t.Fatalf("unexpected usage summary items: %+v", sum.Items)
	}

	// 2. Verify Per-Integration Usage
	usage, err := store.GetIntegrationUsage(ctx, org.orgID, "hubspot-personal", 30)
	if err != nil {
		t.Fatalf("GetIntegrationUsage: %v", err)
	}
	if usage.Totals.Calls != 4 || usage.Totals.Errors != 1 || usage.Totals.People != 2 {
		t.Fatalf("unexpected integration usage totals: %+v", usage.Totals)
	}
	if usage.Totals.P50Ms == nil || usage.Totals.P95Ms == nil {
		t.Fatalf("expected latency percentiles, got p50=%v p95=%v", usage.Totals.P50Ms, usage.Totals.P95Ms)
	}
	if len(usage.ByTool) != 2 || usage.ByTool[0].Tool != "search_crm_objects" {
		t.Fatalf("unexpected by_tool: %+v", usage.ByTool)
	}
	if len(usage.ByPerson) != 2 {
		t.Fatalf("unexpected by_person: %+v", usage.ByPerson)
	}
	if len(usage.RecentFailures) != 1 || usage.RecentFailures[0].Tool != "update_contact" || usage.RecentFailures[0].Error != "401 unauthorized" {
		t.Fatalf("unexpected recent_failures: %+v", usage.RecentFailures)
	}

	// 3. Verify Per-Integration Adoption (active vs all required users; SCIM deactivated excluded)
	adoption, err := store.GetIntegrationAdoption(ctx, org.orgID, "hubspot-personal", 14)
	if err != nil {
		t.Fatalf("GetIntegrationAdoption: %v", err)
	}
	if adoption.RequiredActiveTotal != 3 || adoption.RequiredActiveConnected != 1 || adoption.RequiredActiveExpired != 1 || adoption.RequiredActiveMissing != 1 {
		t.Fatalf("unexpected required active metrics: %+v", adoption)
	}
	if adoption.RequiredAllTotal != 4 || adoption.RequiredAllConnected != 1 || adoption.RequiredAllExpired != 1 || adoption.RequiredAllMissing != 2 {
		t.Fatalf("unexpected required all metrics: %+v", adoption)
	}
	if adoption.OptionalActiveTotal != 1 || adoption.OptionalActiveConnected != 1 {
		t.Fatalf("unexpected optional metrics: %+v", adoption)
	}
	// Active non-compliant Sales members (Marcus & Elena) must appear first!
	if len(adoption.Members) < 2 || !adoption.Members[0].Required || !adoption.Members[0].IsActive || adoption.Members[0].Status == "connected" {
		t.Fatalf("expected active non-compliant required member first, got %+v", adoption.Members)
	}

	// 4. Verify all 4 HTTP endpoints through gateway.NewServer + gateway.Client proxy signing
	srv := gateway.NewServer(store, gateway.ServerConfig{InternalKey: "test-key"})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	gwClient := gateway.NewClient(ts.URL, "test-key", ts.URL)
	adminCaller := &gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.adminID,
		Email:  "admin@example.com",
		Role:   "admin",
	}
	callAdmin := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		gwClient.ProxyRequest(rec, req, req.URL.Path, adminCaller)
		return rec
	}

	if rec := callAdmin("/api/v1/gateway/usage-summary?days=30"); rec.Code != http.StatusOK {
		t.Fatalf("GET /usage-summary status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := callAdmin("/api/v1/gateway/integrations/hubspot-personal/usage?days=30"); rec.Code != http.StatusOK {
		t.Fatalf("GET /integrations/.../usage status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := callAdmin("/api/v1/gateway/integrations/hubspot-personal/adoption?active_days=14"); rec.Code != http.StatusOK {
		t.Fatalf("GET /integrations/.../adoption status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec := callAdmin("/api/v1/gateway/compliance?active_days=14")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /compliance status=%d body=%s", rec.Code, rec.Body.String())
	}
	var comp gateway.OrgComplianceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &comp); err != nil {
		t.Fatalf("decode compliance: %v", err)
	}
	if comp.ActiveMembersNeeding != 2 || comp.AllMembersNeeding != 3 || comp.TotalRequiredActive != 3 || comp.ConnectedRequiredActive != 1 {
		t.Fatalf("unexpected org compliance response: %+v", comp)
	}
	hubspotAdoption := comp.Adoptions["hubspot-personal"]
	if hubspotAdoption == nil {
		t.Fatalf("expected comp.Adoptions[\"hubspot-personal\"] to be populated, got %+v", comp.Adoptions)
	}
	if hubspotAdoption.RequiredActiveTotal != 3 || hubspotAdoption.RequiredActiveConnected != 1 || hubspotAdoption.RequiredActiveExpired != 1 || hubspotAdoption.RequiredActiveMissing != 1 {
		t.Fatalf("unexpected bundled adoption metrics: %+v", hubspotAdoption)
	}
	if len(hubspotAdoption.Members) != len(adoption.Members) {
		t.Fatalf("expected bundled adoption members (%d) to match per-integration adoption (%d)", len(hubspotAdoption.Members), len(adoption.Members))
	}

	// 5. Restricting audience_mode to "admins" while retaining required_teams must exclude
	// non-admin Revenue members from Adoption requirements, matching org-wide Compliance.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "hubspot-personal",
		Kind:    "hubspot",
		Label:   "HubSpot · Personal",
		Mode:    "per_user_oauth",
		URL:     "https://mcp.hubspot.com",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:       true,
			Method:        "oauth_static",
			Ceiling:       "write",
			AudienceMode:  "admins",
			RequiredTeams: []string{"Revenue"},
		},
	}); err != nil {
		t.Fatalf("upsert hubspot-personal(admins): %v", err)
	}
	adminOnlyAdoption, err := store.GetIntegrationAdoption(ctx, org.orgID, "hubspot-personal", 14)
	if err != nil {
		t.Fatalf("GetIntegrationAdoption(admins): %v", err)
	}
	if adminOnlyAdoption.RequiredActiveTotal != 0 || adminOnlyAdoption.RequiredAllTotal != 0 {
		t.Fatalf("expected ineligible non-admin required team members excluded from adoption, got %+v", adminOnlyAdoption)
	}
	adminOnlyComp, err := store.GetOrgCompliance(ctx, org.orgID, 14)
	if err != nil {
		t.Fatalf("GetOrgCompliance(admins): %v", err)
	}
	if adminOnlyComp.TotalRequiredAll != 0 || adminOnlyComp.Adoptions["hubspot-personal"].RequiredAllTotal != 0 {
		t.Fatalf("expected compliance and bundled adoption to agree on 0 ineligible required members, got comp=%+v adoption=%+v",
			adminOnlyComp, adminOnlyComp.Adoptions["hubspot-personal"])
	}
}
