package runtime_test

import (
	"context"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
)

func TestSponsorAndReviewedMemory(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(db.ApplyAllMigrations(ctx, pool, nil))
	org, other, alice, bob := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES ($1,'Example'),($2,'Other')`, org, other)
	check(err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,role,display_name,password_hash) VALUES
 ($1,$2,'alice@example.com','member','Alice',''), ($3,$4,'bob@example.com','member','Bob','')`, alice, org, bob, other)
	check(err)
	s := runtime.NewStore(pool)
	h, err := s.UpsertHarness(ctx, runtime.HarnessRow{OrgID: &org, Slug: "reporter", Label: "Reporter", ImageRef: "ghcr.io/example/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Enabled: true})
	check(err)
	p, err := s.UpsertProfile(ctx, runtime.ProfileRow{OrgID: org, Slug: "reporter", HarnessID: h.ID, SponsorID: &alice, SystemPrompt: "Review the report."})
	check(err)
	if p.MemberView().SponsorName != "Alice" || p.SponsorID == nil || *p.SponsorID != alice {
		t.Fatalf("missing sponsor: %v", p.SponsorID)
	}
	p.SponsorID = &bob
	if _, err := s.UpsertProfile(ctx, *p); err == nil {
		t.Fatal("foreign sponsor accepted")
	}
	p.SponsorID = nil
	p, err = s.UpsertProfile(ctx, *p)
	check(err)
	if p.SponsorID == nil || *p.SponsorID != alice {
		t.Fatal("omission cleared sponsor")
	}
	_, err = pool.Exec(ctx, `UPDATE users SET active=false WHERE id=$1`, alice)
	check(err)
	if _, err := s.UpsertProfile(ctx, *p); err == nil {
		t.Fatal("inactive sponsor accepted")
	}
	empty := ""
	p.SponsorID = &empty
	p, err = s.UpsertProfile(ctx, *p)
	check(err)
	if p.SponsorID != nil {
		t.Fatal("could not clear sponsor")
	}
	changes, err := s.ResponsibilityHistory(ctx, org, p.ID, alice, 0)
	check(err)
	if len(changes) != 0 {
		t.Fatal("inactive member read history")
	}
	_, err = pool.Exec(ctx, `UPDATE users SET active=true WHERE id=$1`, alice)
	check(err)
	changes, err = s.ResponsibilityHistory(ctx, org, p.ID, alice, 0)
	check(err)
	if len(changes) != 0 {
		t.Fatal("member read administrative changes")
	}
	_, err = pool.Exec(ctx, `UPDATE users SET role='admin' WHERE id=$1`, alice)
	check(err)
	changes, err = s.ResponsibilityHistory(ctx, org, p.ID, alice, 0)
	check(err)
	if len(changes) != 1 || changes[0].Summary != "Sponsor removed" {
		t.Fatalf("unexpected history: %v", changes)
	}
	hidden, err := s.ResponsibilityHistory(ctx, other, p.ID, bob, 0)
	check(err)
	if len(hidden) != 0 {
		t.Fatal("history escaped organization")
	}
	f, err := s.GetAgentMemoryFile(ctx, p.ID, runtime.MemoryIndexPath)
	check(err)
	v, err := s.UpdateReviewedMemory(ctx, org, p.ID, f.ID, f.Path, "Paid accounts only", f.UpdatedAt)
	check(err)
	if _, err := s.UpdateReviewedMemory(ctx, org, p.ID, f.ID, f.Path, "Late edit", f.UpdatedAt); err == nil {
		t.Fatal("stale edit applied")
	}
	prev, err := s.PreviousMemoryRevision(ctx, org, p.ID, f.ID, 0)
	check(err)
	if prev == nil || prev.Content != f.Content || prev.UpdatedBy != "system" {
		t.Fatal("expected original version")
	}
	if leak, err := s.PreviousMemoryRevision(ctx, other, p.ID, f.ID, 0); err != nil || leak != nil {
		t.Fatal("history escaped organization")
	}
	_, err = s.UpdateReviewedMemory(ctx, org, p.ID, f.ID, f.Path, prev.Content, v.UpdatedAt)
	check(err)
	newest, err := s.PreviousMemoryRevision(ctx, org, p.ID, f.ID, 0)
	check(err)
	if newest == nil || newest.Content != "Paid accounts only" {
		t.Fatal("undo discarded the correction")
	}
	older, err := s.PreviousMemoryRevision(ctx, org, p.ID, f.ID, newest.Revision)
	check(err)
	if older == nil || older.Revision != prev.Revision {
		t.Fatal("incorrect history cursor")
	}
	check(s.DeleteAgentMemoryFile(ctx, p.ID, f.Path))
	var n int
	check(pool.QueryRow(ctx, `SELECT count(*) FROM agent_memory_revisions WHERE file_id=$1`, f.ID).Scan(&n))
	if n != 0 {
		t.Fatal("deleted note left memory history behind")
	}
}
