package gateway_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/testutil"
)

func TestOptionalCeilingDefaultsAndDatabaseRoundTrip(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	// New shared connection and Member Auth with omitted ceiling store NULL and read as "".
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "nocap",
		Kind:    "custom",
		Label:   "No Ceiling",
		Mode:    "shared",
		URL:     "https://mcp.example.com/nocap",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			AudienceMode: "org",
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Default",
			Ceiling:      "",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("UpsertIntegration(nocap): %v", err)
	}

	it, err := store.GetIntegration(ctx, org.orgID, "nocap")
	if err != nil || it == nil {
		t.Fatalf("GetIntegration(nocap): row=%+v err=%v", it, err)
	}
	if it.MemberAuth.Ceiling != "" || len(it.SharedConnections) != 1 || it.SharedConnections[0].Ceiling != "" {
		t.Fatalf("expected no ceiling for new connection and member auth, got member=%q conns=%+v", it.MemberAuth.Ceiling, it.SharedConnections)
	}

	var memberNull, connNull bool
	if err := pool.QueryRow(ctx, `
		SELECT i.member_ceiling IS NULL, c.ceiling IS NULL
		FROM integrations i
		JOIN integration_connections c ON c.org_id = i.org_id AND c.integration_name = i.name
		WHERE i.org_id = $1::uuid AND i.name = 'nocap' AND c.name = 'default'
	`, org.orgID).Scan(&memberNull, &connNull); err != nil {
		t.Fatalf("query stored ceilings: %v", err)
	}
	if !memberNull || !connNull {
		t.Fatalf("expected NULL ceilings stored, got member_null=%v conn_null=%v", memberNull, connNull)
	}

	// Auto-created default shared connection also has no ceiling.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "autodefault",
		Kind:    "custom",
		Label:   "Auto Default",
		Mode:    "shared",
		URL:     "https://mcp.example.com/auto",
		Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertIntegration(autodefault): %v", err)
	}
	auto, err := store.GetIntegration(ctx, org.orgID, "autodefault")
	if err != nil || auto == nil || len(auto.SharedConnections) != 1 || auto.SharedConnections[0].Ceiling != "" {
		t.Fatalf("expected auto-created default connection with no ceiling, got row=%+v err=%v", auto, err)
	}

	// Explicit ceilings round-trip unchanged.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "explicit",
		Kind:    "custom",
		Label:   "Explicit",
		Mode:    "shared",
		URL:     "https://mcp.example.com/explicit",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			Ceiling:      "write",
			AudienceMode: "org",
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Default",
			Ceiling:      "read",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("UpsertIntegration(explicit): %v", err)
	}
	explicit, err := store.GetIntegration(ctx, org.orgID, "explicit")
	if err != nil || explicit == nil {
		t.Fatalf("GetIntegration(explicit): row=%+v err=%v", explicit, err)
	}
	if explicit.MemberAuth.Ceiling != "write" || len(explicit.SharedConnections) != 1 || explicit.SharedConnections[0].Ceiling != "read" {
		t.Fatalf("explicit ceilings changed: member=%q conns=%+v", explicit.MemberAuth.Ceiling, explicit.SharedConnections)
	}

	// Invalid non-empty ceiling is rejected.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "badceil",
		Kind:    "custom",
		Label:   "Bad",
		Mode:    "shared",
		URL:     "https://mcp.example.com/bad",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			Ceiling:      "super",
			AudienceMode: "org",
		},
	}); err == nil || !strings.Contains(err.Error(), "invalid member_auth.ceiling") {
		t.Fatalf("expected invalid member_auth.ceiling error, got %v", err)
	}
}

func TestOptionalCeilingPolicy(t *testing.T) {
	connectedMC := &gateway.MemberConnectionRow{Status: "connected"}
	expiredMC := &gateway.MemberConnectionRow{Status: "expired"}
	notConnectedMC := &gateway.MemberConnectionRow{Status: "not_connected"}
	member := &gateway.CallerIdentity{UserID: "u-member", Role: "member", Teams: []string{"engineering"}}
	admin := &gateway.CallerIdentity{UserID: "u-admin", Role: "admin"}

	adminTool := gateway.DiscoveredTool{Name: "delete_all", Class: "admin"}
	writeTool := gateway.DiscoveredTool{Name: "update_item", Class: "write"}
	readTool := gateway.DiscoveredTool{Name: "list_items", Class: "read"}

	makeIntegration := func(sharedCeiling, memberCeiling string) *gateway.IntegrationRow {
		return &gateway.IntegrationRow{
			Name:    "svc",
			Enabled: true,
			URL:     "https://mcp.example.com/svc",
			SharedConnections: []gateway.SharedConnectionRow{{
				Name:          "default",
				Label:         "Default",
				Priority:      100,
				Enabled:       true,
				Ceiling:       sharedCeiling,
				AudienceMode:  "org",
				ToolOverrides: map[string]bool{},
			}},
			MemberAuth: gateway.MemberAuthConfig{
				Enabled:      true,
				Method:       "personal_token",
				Ceiling:      memberCeiling,
				AudienceMode: "org",
			},
		}
	}

	// No ceiling allows admin-class tools on shared and personal connections.
	it := makeIntegration("", "")
	win := gateway.SelectWinningConnection(it, member, nil)
	if !win.HasWinner || win.UsePersonal || win.Ceiling != "" || !strings.Contains(win.Reason, "no ceiling") || strings.Contains(win.Reason, "ceiling: ") {
		t.Fatalf("unexpected shared no-ceiling winner: %+v", win)
	}
	if res := gateway.ResolveToolForWinner(it, win, adminTool); !res.Allowed {
		t.Fatalf("expected admin tool allowed on shared connection with no ceiling, got %+v", res)
	}

	personalWin := gateway.SelectWinningConnection(it, member, connectedMC)
	if !personalWin.HasWinner || !personalWin.UsePersonal || personalWin.Ceiling != "" || !strings.Contains(personalWin.Reason, "no ceiling") {
		t.Fatalf("unexpected personal no-ceiling winner: %+v", personalWin)
	}
	if res := gateway.ResolveToolForWinner(it, personalWin, adminTool); !res.Allowed {
		t.Fatalf("expected admin tool allowed on personal connection with no ceiling, got %+v", res)
	}
	if !gateway.ClassAllowed("admin", "", false) {
		t.Fatal("expected ClassAllowed to skip the class check when ceiling is empty")
	}
	if gateway.ClassAllowed("admin", "read", false) || !gateway.ClassAllowed("read", "read", false) {
		t.Fatal("expected explicit read ceiling to allow read and deny admin")
	}

	// Tool curation and shared tool overrides still apply when no ceiling is set.
	curated := makeIntegration("", "")
	disabled := false
	curated.ToolCuration = map[string]gateway.ToolCuration{"delete_all": {Enabled: &disabled}}
	curatedWin := gateway.SelectWinningConnection(curated, member, nil)
	if res := gateway.ResolveToolForWinner(curated, curatedWin, adminTool); res.Allowed || !strings.Contains(res.Reason, "disabled") {
		t.Fatalf("expected disabled tool curation to block with no ceiling, got %+v", res)
	}
	overridden := makeIntegration("", "")
	overridden.SharedConnections[0].ToolOverrides = map[string]bool{"delete_all": false}
	overrideWin := gateway.SelectWinningConnection(overridden, member, nil)
	if res := gateway.ResolveToolForWinner(overridden, overrideWin, adminTool); res.Allowed || !strings.Contains(res.Reason, "blocked by tool overrides") {
		t.Fatalf("expected shared tool override to block with no ceiling, got %+v", res)
	}

	// Explicit read/write ceilings still deny higher classes.
	readIt := makeIntegration("read", "read")
	readWin := gateway.SelectWinningConnection(readIt, member, nil)
	if res := gateway.ResolveToolForWinner(readIt, readWin, writeTool); res.Allowed {
		t.Fatalf("expected read ceiling to deny write tool, got %+v", res)
	}
	if res := gateway.ResolveToolForWinner(readIt, readWin, adminTool); res.Allowed {
		t.Fatalf("expected read ceiling to deny admin tool, got %+v", res)
	}
	writeIt := makeIntegration("write", "write")
	writeWin := gateway.SelectWinningConnection(writeIt, member, nil)
	if res := gateway.ResolveToolForWinner(writeIt, writeWin, writeTool); !res.Allowed {
		t.Fatalf("expected write ceiling to allow write tool, got %+v", res)
	}
	if res := gateway.ResolveToolForWinner(writeIt, writeWin, adminTool); res.Allowed {
		t.Fatalf("expected write ceiling to deny admin tool, got %+v", res)
	}

	// Admin override qualifies an org admin for a teams-restricted connection without changing its ceiling.
	teamRestricted := makeIntegration("", "")
	teamRestricted.SharedConnections[0].AudienceMode = "teams"
	teamRestricted.SharedConnections[0].AllowedTeams = []string{"engineering"}
	qual, ceil, _, override := gateway.EvaluateSharedConnection(teamRestricted, &teamRestricted.SharedConnections[0], admin)
	if !qual || !override || ceil != "" {
		t.Fatalf("expected admin override to qualify with no ceiling, got qual=%v override=%v ceil=%q", qual, override, ceil)
	}
	adminWin := gateway.SelectWinningConnection(teamRestricted, admin, nil)
	if !adminWin.HasWinner || !adminWin.AdminOverride || adminWin.Ceiling != "" {
		t.Fatalf("admin override must not change no-ceiling connection: %+v", adminWin)
	}
	teamRestricted.SharedConnections[0].Ceiling = "read"
	qual, ceil, _, override = gateway.EvaluateSharedConnection(teamRestricted, &teamRestricted.SharedConnections[0], admin)
	if !qual || !override || ceil != "read" {
		t.Fatalf("expected admin override to preserve explicit read ceiling, got qual=%v override=%v ceil=%q", qual, override, ceil)
	}

	// Pending personal reconnect guides the member even when personal has no ceiling.
	pendingIt := makeIntegration("read", "")
	pendingIt.SharedConnections[0].AudienceMode = "teams"
	pendingIt.SharedConnections[0].AllowedTeams = []string{"engineering"}
	for _, tc := range []struct {
		mc     *gateway.MemberConnectionRow
		reason string
	}{
		{expiredMC, "reconnect personal"},
		{notConnectedMC, "personal connection required"},
	} {
		res := gateway.ResolveToolCandidate(pendingIt, adminTool, member, tc.mc)
		if res.Allowed || !strings.Contains(res.Reason, tc.reason) {
			t.Fatalf("expected pending personal guidance %q with no personal ceiling, got %+v", tc.reason, res)
		}
		if tc.mc == expiredMC && !res.NeedsReconnect {
			t.Fatalf("expected NeedsReconnect, got %+v", res)
		}
		if tc.mc == notConnectedMC && !res.NeedsConnection {
			t.Fatalf("expected NeedsConnection, got %+v", res)
		}
	}

	// Access Tester reports the empty ceiling as-is.
	conns, _, _ := gateway.EvaluateIntegrationForCaller(it, member, nil)
	if len(conns) < 2 {
		t.Fatalf("expected personal and shared access tester entries, got %+v", conns)
	}
	for _, c := range conns {
		if c.Ceiling != "" {
			t.Fatalf("expected empty ceiling in access tester, got %+v", c)
		}
	}

	// Keep unused read tool assertion meaningful and compile-checked.
	if res := gateway.ResolveToolForWinner(readIt, readWin, readTool); !res.Allowed {
		t.Fatalf("expected read ceiling to allow read tool, got %+v", res)
	}
}
