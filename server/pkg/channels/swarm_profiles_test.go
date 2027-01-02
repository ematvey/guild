package channels_test

import (
	"context"
	"testing"

	"guild.dev/server/migrations"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
)

func TestSwarmProfileOwnership(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	org, harness := crypto.UUIDv7(), crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Example Org')`, org); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO harnesses(id,org_id,slug,label,image_ref) VALUES($1,$2,'general','General','guild.example.com/general:latest')`, harness, org); err != nil {
		t.Fatal(err)
	}
	r := runtime.NewStore(pool)
	s := channels.NewStore(pool)
	base := runtime.ProfileRow{OrgID: org, Slug: "operator", Label: "Operator", HarnessID: harness, ModelRoute: "example-model", SystemPrompt: "Verify examples.", MCPPolicy: runtime.MCPPolicy{Mode: "none"}, AvailableInWork: true, SessionMode: "singleton", IsDefaultThread: true}
	global, err := r.UpsertProfile(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	fresh := base
	fresh.Slug = "reviewer"
	sw, err := s.CreateAgentSwarm(ctx, org, "", channels.CreateAgentSwarmInput{Label: "Review", ParticipantProfileIDs: []string{global.ID}, NewParticipants: []runtime.ProfileRow{fresh, fresh}})
	if err != nil {
		t.Fatal(err)
	}
	ids := sw.ParticipantProfileIDs
	if len(ids) != 3 || ids[0] == global.ID || ids[1] != ids[2] {
		t.Fatalf("unexpected roster %v", ids)
	}
	for _, id := range ids[:2] {
		p, err := r.GetProfile(ctx, org, id)
		if err != nil {
			t.Fatal(err)
		}
		if p.SwarmID == nil || *p.SwarmID != sw.ID || p.IsDefaultThread || p.AvailableInWork || p.SessionMode != "per_task" || p.MCPPolicy.Mode != "none" || p.ModelRoute != base.ModelRoute || p.SystemPrompt != base.SystemPrompt {
			t.Fatal("participant configuration not isolated")
		}
		p.SwarmID = nil
		p.SystemPrompt = "Independent instructions."
		p.IsDefaultThread = true
		if _, err := r.UpsertProfile(ctx, *p); err != nil {
			t.Fatal(err)
		}
		resolved, err := r.ResolveRunProfile(runtime.WithSwarmProfile(ctx, id), org, p.Slug)
		if err != nil || resolved.ID != id || resolved.SystemPrompt != p.SystemPrompt || resolved.IsDefaultThread {
			t.Fatalf("participant selection failed: %v", err)
		}
		if err := r.DeleteProfile(ctx, org, id); err == nil {
			t.Fatal("private profile deleted directly")
		}
	}
	edit := base
	edit.SystemPrompt = "Updated instructions"
	input := channels.UpdateAgentSwarmInput{ParticipantUpdates: map[string]runtime.ProfileRow{ids[0]: edit}, NewParticipants: []runtime.ProfileRow{base}}
	if _, err = s.UpdateAgentSwarm(ctx, org, sw.ID, input); err == nil {
		t.Fatal("accepted duplicate member slug")
	}
	persisted, err := r.GetProfile(ctx, org, ids[0])
	if err != nil || persisted.SystemPrompt == edit.SystemPrompt {
		t.Fatal("rejected template change leaked a member edit")
	}
	input.NewParticipants = nil
	if _, err = s.UpdateAgentSwarm(ctx, org, sw.ID, input); err != nil {
		t.Fatal(err)
	}
	persisted, err = r.GetProfile(ctx, org, ids[0])
	if err != nil || persisted.SystemPrompt != edit.SystemPrompt {
		t.Fatal("member edit missing")
	}
	profiles, err := r.ListProfiles(ctx, org, false)
	if err != nil || len(profiles) != 1 || profiles[0].ID != global.ID || profiles[0].SystemPrompt != base.SystemPrompt || !profiles[0].IsDefaultThread {
		t.Fatal("global agent changed")
	}
	if _, err := r.ResolveRunProfile(ctx, org, "reviewer"); err == nil {
		t.Fatal("private participant exposed by slug")
	}
	if _, err := s.CreateAgentSwarm(ctx, org, "", channels.CreateAgentSwarmInput{Label: "Other", ParticipantProfileIDs: ids}); err == nil {
		t.Fatal("cross-template reference accepted")
	}
	all, err := s.ListAgentSwarms(ctx, org)
	if err != nil || len(all) != 1 {
		t.Fatal("failed template was not rolled back")
	}
}

func TestSwarmProfilesMigrationPreservesRunningTask(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0229", nil); err != nil {
		t.Fatal(err)
	}
	org, harness, profile, swarm, task := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO orgs(id,name) VALUES($1,'Example Org')`, org)
	exec(`INSERT INTO harnesses(id,org_id,slug,label,image_ref) VALUES($1,$2,'general','General','guild.example.com/general:latest')`, harness, org)
	exec(`INSERT INTO profiles(id,org_id,slug,label,harness_id) VALUES($1,$2,'operator','Operator',$3)`, profile, org, harness)
	exec(`INSERT INTO agent_swarms(id,org_id,slug,label,participant_profile_ids) VALUES($1,$2,'review','Review',ARRAY[$3::uuid,$3::uuid])`, swarm, org, profile)
	exec(`INSERT INTO channel_tasks(id,org_id,title,assignee_type,assignee_id) VALUES($1,$2,'Example','swarm',$3)`, task, org, swarm)
	exec(`INSERT INTO task_swarm_members(org_id,task_id,profile_id,handle,status) VALUES($1,$2,$3,'operator-1','working')`, org, task, profile)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	sw, err := channels.NewStore(pool).GetAgentSwarm(ctx, org, swarm)
	if err != nil {
		t.Fatal(err)
	}
	ids := sw.ParticipantProfileIDs
	if len(ids) != 2 || ids[0] != ids[1] || ids[0] == profile {
		t.Fatal("template was not converted")
	}
	var retained bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM swarm_peers p
			JOIN swarm_instances i ON i.id = p.instance_id
			WHERE i.task_id = $1 AND p.profile_id = $2 AND p.status = 'working'
		)`, task, profile).Scan(&retained); err != nil || !retained {
		t.Fatalf("running participant changed: %v", err)
	}
}
