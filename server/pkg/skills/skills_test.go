package skills_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/testutil"
)

type skillsFixture struct {
	orgID  string
	alice  *auth.User
	bob    *auth.User
	admin  *auth.User
	teamID string
}

func seedSkillsFixture(t *testing.T, pool *pgxpool.Pool) skillsFixture {
	t.Helper()
	ctx := context.Background()
	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, $2)", orgID, "Example Org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	mk := func(email, name, role string) *auth.User {
		id := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			"INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, $3, '', $4, $5)",
			id, orgID, email, name, role,
		); err != nil {
			t.Fatalf("insert user: %v", err)
		}
		n := name
		return &auth.User{ID: id, OrgID: orgID, Email: email, DisplayName: &n, Role: role}
	}
	alice := mk("alice@example.com", "Alice", "member")
	bob := mk("bob@example.com", "Bob", "member")
	admin := mk("admin@example.com", "Admin", "admin")

	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO teams (id, org_id, name) VALUES ($1, $2, $3)", teamID, orgID, "Platform"); err != nil {
		t.Fatalf("insert team: %v", err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)", teamID, alice.ID); err != nil {
		t.Fatalf("insert team_member: %v", err)
	}
	return skillsFixture{orgID: orgID, alice: alice, bob: bob, admin: admin, teamID: teamID}
}

func TestSkillsCRUDRegistryBundleAnalyticsAndTurnDiscovery(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	fx := seedSkillsFixture(t, pool)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	hub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(hub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := hub.WaitReady(waitCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	skillNotifyCh := make(chan string, 32)
	unsub := hub.Subscribe("guild_skills", func(_, payload string) {
		select {
		case skillNotifyCh <- payload:
		default:
		}
	})
	defer unsub()

	var hookMu sync.Mutex
	var installHookCalls []string
	objects := s3.NewMemoryStore()
	store := skills.NewStore(pool)
	svc := skills.NewService(
		store,
		objects,
		skills.WithSelfBaseURL("https://guild.example.com"),
		skills.WithOnInstallChange(func(orgID, userID string) {
			hookMu.Lock()
			installHookCalls = append(installHookCalls, orgID+":"+userID)
			hookMu.Unlock()
		}),
	)
	handler := skills.NewHandler(svc)

	users := map[string]*auth.User{
		"alice": fx.alice,
		"bob":   fx.bob,
		"admin": fx.admin,
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := users[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			if u == nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	requireAdmin := func(next http.Handler) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := auth.UserFromContext(r.Context())
			if u == nil || u.Role != "admin" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, requireUser, requireAdmin)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	doJSON := func(method, path, tok string, body any) (int, []byte) {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Create Skill v1 via POST /api/v1/skills with extra file and team ownership.
	st, raw := doJSON(http.MethodPost, "/api/v1/skills", "alice", map[string]any{
		"slug":          "deploy-checklist",
		"description":   "Production Kubernetes rollout verification checklist",
		"body":          "# Deploy Checklist\n\nAlways verify Helm dry-run and pod readiness probes before rollout.",
		"owner_team_id": fx.teamID,
		"files": []map[string]string{
			{"path": "scripts/check.sh", "content": "#!/bin/sh\necho ok\n"},
		},
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"v1"`) {
		t.Fatalf("POST /api/v1/skills: %d %s", st, string(raw))
	}

	// Verify guild_skills PG NOTIFY fired and OnInstallChange hook fired (auto-install).
	select {
	case payload := <-skillNotifyCh:
		if !strings.Contains(payload, fx.orgID) {
			t.Fatalf("unexpected guild_skills notify: %s", payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for guild_skills NOTIFY")
	}
	hookMu.Lock()
	if len(installHookCalls) == 0 {
		t.Fatal("expected OnInstallChange hook to fire on publish auto-install")
	}
	hookMu.Unlock()

	// 2. Publish v2 via PUT /api/v1/skills/deploy-checklist.
	st, raw = doJSON(http.MethodPut, "/api/v1/skills/deploy-checklist", "alice", map[string]any{
		"description": "Production Kubernetes rollout verification checklist v2",
		"body":        "# Deploy Checklist v2\n\nVerify canary metrics, Helm dry-run, and rollback readiness.",
		"files": []map[string]string{
			{"path": "scripts/check.sh", "content": "#!/bin/sh\necho ok-v2\n"},
		},
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"v2"`) {
		t.Fatalf("PUT /api/v1/skills/deploy-checklist: %d %s", st, string(raw))
	}

	// 3. Download bundle from S3 via GET /api/v1/registry/skill/deploy-checklist/v2/bundle and verify contents.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/registry/skill/deploy-checklist/v2/bundle", nil)
	req.Header.Set("Authorization", "Bearer bob")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("download bundle: %v", err)
	}
	bundleBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 downloading bundle, got %d", resp.StatusCode)
	}
	parsed, err := skills.ParseBundle(bundleBytes)
	if err != nil {
		t.Fatalf("parse downloaded S3 bundle: %v", err)
	}
	if parsed.Manifest.Slug != "deploy-checklist" || parsed.Manifest.Version != "v2" {
		t.Fatalf("unexpected manifest in S3 bundle: %+v", parsed.Manifest)
	}
	if string(parsed.ReadFile("scripts/check.sh")) != "#!/bin/sh\necho ok-v2\n" {
		t.Fatalf("unexpected extra file content in S3 bundle: %q", string(parsed.ReadFile("scripts/check.sh")))
	}

	// 4. Bob installs deploy-checklist pinned to v1, then verifies source + sync-payload.
	st, raw = doJSON(http.MethodPost, "/api/v1/skills/deploy-checklist/install", "bob", map[string]any{"version": "v1"})
	if st != http.StatusOK {
		t.Fatalf("bob install v1: %d %s", st, string(raw))
	}
	st, raw = doJSON(http.MethodGet, "/api/v1/skills/deploy-checklist/source", "bob", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"version":"v1"`) || !strings.Contains(string(raw), "echo ok") {
		t.Fatalf("bob source should resolve pinned v1: %d %s", st, string(raw))
	}
	st, raw = doJSON(http.MethodGet, "/api/v1/skills/sync-payload", "bob", nil)
	if st != http.StatusOK || !strings.Contains(string(raw), "https://guild.example.com/api/v1/registry/skill/deploy-checklist/v1/bundle") {
		t.Fatalf("unexpected sync-payload: %d %s", st, string(raw))
	}

	// 5. Maintainer gate blocks Bob (non-team-member), allows Alice (team member).
	if st, raw = doJSON(http.MethodPost, "/api/v1/skills/deploy-checklist/gate", "alice", map[string]any{"enabled": true}); st != http.StatusOK {
		t.Fatalf("alice gate: %d %s", st, string(raw))
	}
	if st, raw = doJSON(http.MethodPut, "/api/v1/skills/deploy-checklist", "bob", map[string]any{
		"description": "bob attempt",
		"body":        "should be refused",
	}); st != http.StatusForbidden {
		t.Fatalf("expected 403 for non-maintainer update on gated skill, got %d: %s", st, string(raw))
	}

	// 6. Fork skill via POST /api/v1/skills with forked_from.
	if st, raw = doJSON(http.MethodPost, "/api/v1/skills", "bob", map[string]any{
		"slug":        "bob-deploy",
		"forked_from": "deploy-checklist@v2",
	}); st != http.StatusOK {
		t.Fatalf("bob fork: %d %s", st, string(raw))
	}

	// 7. PG skill_read_events analytics: record recent + backdated reads and verify ReadStats + GET detail.
	ctrl, err := store.ItemControl(ctx, fx.orgID, "skill", "deploy-checklist")
	if err != nil || ctrl == nil {
		t.Fatalf("item control: %v", err)
	}
	if err := svc.RecordRead(ctx, fx.orgID, ctrl.ID, fx.alice.ID); err != nil {
		t.Fatalf("record read 1: %v", err)
	}
	if err := svc.RecordRead(ctx, fx.orgID, ctrl.ID, fx.bob.ID); err != nil {
		t.Fatalf("record read 2: %v", err)
	}
	// Insert a 10-day-old read (in 14d series + 30d/total, outside 7d), a 20-day-old read
	// (in 30d/total, outside 14d series and 7d), and a 45-day-old read by a distinct user
	// (excluded from total, unique_readers, last_30d, last_7d, and series).
	if _, err := pool.Exec(ctx,
		"INSERT INTO skill_read_events (id, org_id, skill_id, user_id, created_at) VALUES ($1, $2, $3, $4, now() - interval '10 days')",
		crypto.UUIDv7(), fx.orgID, ctrl.ID, fx.alice.ID,
	); err != nil {
		t.Fatalf("insert 10d read: %v", err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO skill_read_events (id, org_id, skill_id, user_id, created_at) VALUES ($1, $2, $3, $4, now() - interval '20 days')",
		crypto.UUIDv7(), fx.orgID, ctrl.ID, fx.bob.ID,
	); err != nil {
		t.Fatalf("insert 20d read: %v", err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO skill_read_events (id, org_id, skill_id, user_id, created_at) VALUES ($1, $2, $3, $4, now() - interval '45 days')",
		crypto.UUIDv7(), fx.orgID, ctrl.ID, fx.admin.ID,
	); err != nil {
		t.Fatalf("insert 45d read: %v", err)
	}

	assertReadStats := func(label string, got *skills.ReadStats) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s: expected non-nil ReadStats", label)
		}
		if got.Total != 4 || got.Last30Days != got.Total || got.UniqueReaders != 2 || got.Last7Days != 2 {
			t.Fatalf("%s: unexpected ReadStats: %+v (want total=4 last_30d=4 unique_readers=2 last_7d=2)", label, got)
		}
		if len(got.Series) < 2 {
			t.Fatalf("%s: expected >=2 daily buckets in 14-day series, got %+v", label, got.Series)
		}
		cutoff14d := time.Now().UTC().AddDate(0, 0, -15).Format("2006-01-02")
		seriesReads := 0
		for _, pt := range got.Series {
			if _, err := time.Parse("2006-01-02", pt.Day); err != nil {
				t.Fatalf("%s: invalid series day %q: %v", label, pt.Day, err)
			}
			if pt.Day < cutoff14d {
				t.Fatalf("%s: series day %q outside 14-day window (cutoff %q)", label, pt.Day, cutoff14d)
			}
			seriesReads += pt.Reads
		}
		if seriesReads != 3 {
			t.Fatalf("%s: expected 3 reads inside 14-day series (excluding 20d and 45d reads), got %d (%+v)", label, seriesReads, got.Series)
		}
	}

	storeStats, err := store.ReadStats(ctx, fx.orgID, ctrl.ID)
	if err != nil {
		t.Fatalf("store.ReadStats: %v", err)
	}
	assertReadStats("store.ReadStats", storeStats)

	stats, err := svc.ReadStats(ctx, fx.orgID, ctrl.ID)
	if err != nil {
		t.Fatalf("svc.ReadStats: %v", err)
	}
	assertReadStats("svc.ReadStats", stats)

	// Verify GET /api/v1/skills/deploy-checklist includes bounded PG read_stats.
	st, raw = doJSON(http.MethodGet, "/api/v1/skills/deploy-checklist", "alice", nil)
	if st != http.StatusOK {
		t.Fatalf("GET skill detail: %d %s", st, string(raw))
	}
	var detail skills.SkillDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	assertReadStats("GET /api/v1/skills/deploy-checklist", detail.ReadStats)

	// 8. Registry publish + admin review gate.
	regBundle, err := skills.PackBundle(map[string][]byte{
		"manifest.json": []byte(`{"kind":"skill","slug":"incident-runbook","version":"v1","description":"Incident response"}`),
		"SKILL.md":      []byte("# Incident Runbook\n\nPage on-call and open a war room channel."),
	})
	if err != nil {
		t.Fatalf("pack registry bundle: %v", err)
	}
	pubReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/registry/skill?slug=incident-runbook&version=v1", bytes.NewReader(regBundle))
	pubReq.Header.Set("Authorization", "Bearer alice")
	pubResp, err := http.DefaultClient.Do(pubReq)
	if err != nil {
		t.Fatalf("POST registry bundle: %v", err)
	}
	pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 registry publish, got %d", pubResp.StatusCode)
	}
	// Admin approves incident-runbook v1 with matching sha256.
	verMeta, _ := store.GetVersion(ctx, fx.orgID, "skill", "incident-runbook", "v1")
	if st, raw = doJSON(http.MethodPost, "/api/v1/registry/skill/incident-runbook/review", "admin", map[string]any{
		"status":                 "approved",
		"reviewed_version":       "v1",
		"reviewed_bundle_sha256": *verMeta.BundleSHA256,
	}); st != http.StatusOK {
		t.Fatalf("admin review: %d %s", st, string(raw))
	}

	// 9. Automatic Skills discovery & Turn instruction rendering (AssembleTurnSkills).
	// Install incident-runbook for Alice too so Alice has two installed skills.
	if _, err := svc.Install(ctx, skills.Actor{OrgID: fx.orgID, UserID: fx.alice.ID, Role: "member", Label: "Alice"}, "incident-runbook", nil); err != nil {
		t.Fatalf("install incident-runbook: %v", err)
	}
	// Prompt matching deploy-checklist via explicit mention:
	ts, err := svc.AssembleTurnSkills(ctx, fx.orgID, fx.alice.ID, "Please run /deploy-checklist before shipping")
	if err != nil {
		t.Fatalf("AssembleTurnSkills explicit: %v", err)
	}
	if len(ts.Catalog) != 2 {
		t.Fatalf("expected 2 installed skills in catalog, got %d", len(ts.Catalog))
	}
	if len(ts.Matched) != 1 || ts.Matched[0].Slug != "deploy-checklist" || ts.Matched[0].Version != "v2" {
		t.Fatalf("expected deploy-checklist v2 matched, got %+v", ts.Matched)
	}
	if !strings.Contains(ts.Instructions, "Verify canary metrics") {
		t.Fatalf("expected matched Skill body injected into instructions, got:\n%s", ts.Instructions)
	}

	// Prompt matching incident-runbook via keywords (no explicit slash mention):
	ts2, err := svc.AssembleTurnSkills(ctx, fx.orgID, fx.alice.ID, "We have an incident response needed right now")
	if err != nil {
		t.Fatalf("AssembleTurnSkills keyword: %v", err)
	}
	if len(ts2.Matched) != 1 || ts2.Matched[0].Slug != "incident-runbook" {
		t.Fatalf("expected incident-runbook matched via keywords, got %+v", ts2.Matched)
	}
	if !strings.Contains(ts2.Instructions, "war room channel") {
		t.Fatalf("expected incident-runbook body injected, got:\n%s", ts2.Instructions)
	}

	// Bob (pinned at v1) receives v1 body when matching deploy-checklist:
	tsBob, err := svc.AssembleTurnSkills(ctx, fx.orgID, fx.bob.ID, "Walk through deploy-checklist")
	if err != nil {
		t.Fatalf("AssembleTurnSkills bob: %v", err)
	}
	foundPinned := false
	for _, m := range tsBob.Matched {
		if m.Slug == "deploy-checklist" && m.Version == "v1" && strings.Contains(m.SkillMD, "pod readiness probes") {
			foundPinned = true
			break
		}
	}
	if !foundPinned {
		t.Fatalf("expected bob pinned v1 deploy-checklist body, got %+v", tsBob.Matched)
	}
}

func TestReadSkillIncludesBoundedSupportingFileContents(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	fx := seedSkillsFixture(t, pool)

	svc := skills.NewService(skills.NewStore(pool), s3.NewMemoryStore())
	alice := skills.Actor{
		OrgID:  fx.orgID,
		UserID: fx.alice.ID,
		Role:   "member",
		Label:  "Alice",
	}

	skillMD := "# Release Runbook\n\nFollow references/runbook.md and run scripts/verify.sh."
	runbookMD := "# Verification Steps\n\n1. Check health endpoints.\n2. Confirm error budgets.\n"
	verifySH := "#!/bin/sh\nset -eu\necho verified\n"
	binaryLogo := string([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, '\r', 0xff})
	nulASCII := "header\x00payload"

	ver, err := svc.PublishSkill(ctx, alice, "release-runbook", "Release verification steps", skillMD, map[string]string{
		"references/runbook.md": runbookMD,
		"scripts/verify.sh":     verifySH,
		"assets/logo.bin":       binaryLogo,
		"assets/nul-ascii.bin":  nulASCII,
	}, nil)
	if err != nil {
		t.Fatalf("PublishSkill release-runbook: %v", err)
	}
	if ver != "v1" {
		t.Fatalf("expected v1, got %q", ver)
	}

	res, err := svc.ReadSkill(ctx, fx.orgID, fx.bob.ID, "release-runbook", "")
	if err != nil {
		t.Fatalf("ReadSkill release-runbook: %v", err)
	}
	if res.SkillMD != skillMD {
		t.Fatalf("unexpected SkillMD: got %q want %q", res.SkillMD, skillMD)
	}

	byPath := make(map[string]skills.SourceFile, len(res.Files))
	for _, f := range res.Files {
		byPath[f.Path] = f
	}
	if _, has := byPath["manifest.json"]; has {
		t.Fatal("ReadSkill.Files must exclude manifest.json")
	}
	if _, has := byPath["SKILL.md"]; has {
		t.Fatal("ReadSkill.Files must not duplicate SKILL.md already returned in skill_md")
	}

	for path, wantBody := range map[string]string{
		"references/runbook.md": runbookMD,
		"scripts/verify.sh":     verifySH,
	} {
		f, ok := byPath[path]
		if !ok {
			t.Fatalf("expected %q in ReadSkill.Files, got %+v", path, res.Files)
		}
		if f.Size != len(wantBody) || f.SHA256 != crypto.SHA256Hex([]byte(wantBody)) {
			t.Fatalf("%s metadata mismatch: got size=%d sha=%q", path, f.Size, f.SHA256)
		}
		if f.Content == nil || *f.Content != wantBody {
			t.Fatalf("%s inline content mismatch: got %v want %q", path, f.Content, wantBody)
		}
	}

	for path, rawBin := range map[string]string{
		"assets/logo.bin":      binaryLogo,
		"assets/nul-ascii.bin": nulASCII,
	} {
		f, ok := byPath[path]
		if !ok {
			t.Fatalf("expected binary file %q in ReadSkill.Files, got %+v", path, res.Files)
		}
		if f.Size != len(rawBin) || f.SHA256 != crypto.SHA256Hex([]byte(rawBin)) {
			t.Fatalf("%s metadata mismatch: got size=%d sha=%q", path, f.Size, f.SHA256)
		}
		if f.Content != nil {
			t.Fatalf("expected nil inline content for binary/NUL file %q, got %q", path, *f.Content)
		}
	}

	// Verify per-file and total inline byte caps on a large multi-file bundle.
	chunk200K := strings.Repeat("a", 200*1024)
	oversized := strings.Repeat("z", skills.SourceFileInlineLimit+1)
	smallNote := "Small trailing guide\n"
	if _, err := svc.PublishSkill(ctx, alice, "large-bundle", "Large supporting files", "# Large Bundle", map[string]string{
		"docs/a-part1.txt":   chunk200K,
		"docs/b-part2.txt":   chunk200K,
		"docs/c-part3.txt":   chunk200K,
		"docs/d-small.txt":   smallNote,
		"docs/oversized.txt": oversized,
	}, nil); err != nil {
		t.Fatalf("PublishSkill large-bundle: %v", err)
	}

	largeRes, err := svc.ReadSkill(ctx, fx.orgID, fx.bob.ID, "large-bundle", "")
	if err != nil {
		t.Fatalf("ReadSkill large-bundle: %v", err)
	}
	largeByPath := make(map[string]skills.SourceFile, len(largeRes.Files))
	for _, f := range largeRes.Files {
		largeByPath[f.Path] = f
	}
	for _, wantInline := range []string{"docs/a-part1.txt", "docs/b-part2.txt", "docs/d-small.txt"} {
		f, ok := largeByPath[wantInline]
		if !ok || f.Content == nil {
			t.Fatalf("expected %q to include inline content within cap, got %+v", wantInline, f)
		}
	}
	if largeByPath["docs/d-small.txt"].Content == nil || *largeByPath["docs/d-small.txt"].Content != smallNote {
		t.Fatalf("unexpected docs/d-small.txt content: %+v", largeByPath["docs/d-small.txt"])
	}
	for path, expectedLen := range map[string]int{
		"docs/c-part3.txt":   len(chunk200K),
		"docs/oversized.txt": len(oversized),
	} {
		f, ok := largeByPath[path]
		if !ok {
			t.Fatalf("expected %q metadata entry in ReadSkill.Files", path)
		}
		if f.Size != expectedLen || f.SHA256 == "" {
			t.Fatalf("%s metadata mismatch: got %+v", path, f)
		}
		if f.Content != nil {
			t.Fatalf("expected %q inline content to be omitted due to cap, got %d bytes", path, len(*f.Content))
		}
	}
}

func TestSkillFrontmatterValidationOnCreateAndUpdate(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	fx := seedSkillsFixture(t, pool)
	svc := skills.NewService(skills.NewStore(pool), s3.NewMemoryStore())
	alice := skills.Actor{
		OrgID:  fx.orgID,
		UserID: fx.alice.ID,
		Role:   "member",
		Label:  "Alice",
	}

	badFrontmatter := "---\nname: ontology\ndescription: Ontology (prefix: wd/bd products)\n---\n# Ontology\n"
	if _, err := svc.PublishSkill(ctx, alice, "ontology", "Ontology", badFrontmatter, nil, nil); err == nil || !strings.Contains(err.Error(), "frontmatter") {
		t.Fatalf("expected invalid frontmatter rejection on create, got %v", err)
	}

	goodFrontmatter := "---\nname: ontology\ndescription: >-\n  Ontology (prefix: wd/bd products)\n---\n# Ontology\n"
	if v, err := svc.PublishSkill(ctx, alice, "ontology", "Ontology", goodFrontmatter, nil, nil); err != nil || v != "v1" {
		t.Fatalf("expected valid frontmatter create v1, got %q %v", v, err)
	}
	if _, err := svc.UpdateSkill(ctx, alice, "ontology", "Ontology", badFrontmatter, nil); err == nil || !strings.Contains(err.Error(), "frontmatter") {
		t.Fatalf("expected invalid frontmatter rejection on update, got %v", err)
	}

	if _, err := svc.PublishSkill(ctx, alice, "plain-skill", "Plain skill", "# Plain\n", nil, nil); err != nil {
		t.Fatalf("expected skill without frontmatter to publish, got %v", err)
	}
	nonStringDescription := "---\nname: list-desc\ndescription:\n  - one\n---\n# Body\n"
	if _, err := svc.PublishSkill(ctx, alice, "list-desc", "List desc", nonStringDescription, nil, nil); err == nil || !strings.Contains(err.Error(), "must be a string") {
		t.Fatalf("expected non-string description rejection, got %v", err)
	}
	unclosed := "---\nname: open\ndescription: Open\n# Body\n"
	if _, err := svc.PublishSkill(ctx, alice, "open-skill", "Open", unclosed, nil, nil); err == nil || !strings.Contains(err.Error(), "not closed") {
		t.Fatalf("expected unclosed frontmatter rejection, got %v", err)
	}
}

func TestRejectedRepublishKeepsSkillTombstoned(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	fx := seedSkillsFixture(t, pool)
	svc := skills.NewService(skills.NewStore(pool), s3.NewMemoryStore())
	alice := skills.Actor{
		OrgID:  fx.orgID,
		UserID: fx.alice.ID,
		Role:   "member",
		Label:  "Alice",
	}

	good := "---\nname: ontology\ndescription: Ontology\n---\n# Ontology\n"
	if _, err := svc.PublishSkill(ctx, alice, "ontology", "Ontology", good, nil, nil); err != nil {
		t.Fatalf("PublishSkill: %v", err)
	}
	if err := svc.Unpublish(ctx, alice, "ontology"); err != nil {
		t.Fatalf("Unpublish: %v", err)
	}
	bad := "---\nname: ontology\ndescription:\n  - bad\n---\n# Ontology\n"
	if _, err := svc.PublishSkill(ctx, alice, "ontology", "Ontology", bad, nil, nil); err == nil || !strings.Contains(err.Error(), "must be a string") {
		t.Fatalf("expected invalid republish rejection, got %v", err)
	}
	detail, err := svc.GetDetail(ctx, fx.orgID, fx.alice.ID, "ontology")
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if !detail.Tombstoned {
		t.Fatal("rejected republish cleared the tombstone")
	}
}
