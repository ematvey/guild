package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestNormalizeColumnWorkflowRules(t *testing.T) {
	profA := crypto.UUIDv7()
	profB := crypto.UUIDv7()
	existingID := crypto.UUIDv7()

	in := []channels.ColumnWorkflowRule{
		{
			// Invalid profile_id must be dropped.
			ID:        "ignored",
			ProfileID: "not-a-uuid",
			Enabled:   true,
		},
		{
			// Defaults trigger & execution_mode, generates ID, trims/normalizes fields.
			ProfileID:               "  " + profA + "  ",
			Enabled:                 true,
			Trigger:                 "",
			ConditionUnassignedOnly: true,
			ConditionTitleContains:  "  [URGENT]  ",
			ConditionSourceStatus:   " Needs Review ",
			ExecutionMode:           "bogus_mode",
			AutoMoveToStatus:        " In Progress ",
			Instructions:            "  Triage and summarize.  ",
		},
		{
			// Preserves valid explicit ID, trigger, and execution_mode.
			ID:            existingID,
			ProfileID:     profB,
			Enabled:       false,
			Trigger:       "on_comment",
			ExecutionMode: "notify_only",
		},
	}

	got := channels.NormalizeColumnWorkflowRules(in)
	if len(got) != 2 {
		t.Fatalf("expected 2 normalized rules, got %d: %+v", len(got), got)
	}

	r0 := got[0]
	if !crypto.IsUUID(r0.ID) {
		t.Fatalf("expected generated UUID id, got %q", r0.ID)
	}
	if r0.ProfileID != profA {
		t.Fatalf("expected profile_id %q, got %q", profA, r0.ProfileID)
	}
	if r0.Trigger != "on_enter_or_create" {
		t.Fatalf("expected default trigger on_enter_or_create, got %q", r0.Trigger)
	}
	if r0.ExecutionMode != "auto_claim" {
		t.Fatalf("expected default execution_mode auto_claim, got %q", r0.ExecutionMode)
	}
	if r0.ConditionTitleContains != "[URGENT]" {
		t.Fatalf("expected trimmed title filter, got %q", r0.ConditionTitleContains)
	}
	if r0.ConditionSourceStatus != "needs_review" {
		t.Fatalf("expected normalized source status needs_review, got %q", r0.ConditionSourceStatus)
	}
	if r0.AutoMoveToStatus != "in_progress" {
		t.Fatalf("expected normalized auto_move_to_status in_progress, got %q", r0.AutoMoveToStatus)
	}
	if r0.Instructions != "Triage and summarize." {
		t.Fatalf("expected trimmed instructions, got %q", r0.Instructions)
	}

	r1 := got[1]
	if r1.ID != existingID || r1.ProfileID != profB || r1.Enabled {
		t.Fatalf("unexpected second rule: %+v", r1)
	}
	if r1.Trigger != "on_comment" || r1.ExecutionMode != "notify_only" {
		t.Fatalf("expected preserved trigger/execution_mode, got %q/%q", r1.Trigger, r1.ExecutionMode)
	}
}

func TestMatchColumnWorkflowRule(t *testing.T) {
	assignee := crypto.UUIDv7()
	unassignedTask := channels.ChannelTask{
		ID:     crypto.UUIDv7(),
		Title:  "Fix OAuth callback timeout",
		Status: "queued",
	}
	assignedTask := channels.ChannelTask{
		ID:         crypto.UUIDv7(),
		Title:      "Fix OAuth callback timeout",
		Status:     "queued",
		AssigneeID: &assignee,
	}

	baseRule := channels.ColumnWorkflowRule{
		ID:        crypto.UUIDv7(),
		ProfileID: crypto.UUIDv7(),
		Enabled:   true,
		Trigger:   "on_enter_or_create",
	}

	cases := []struct {
		name string
		rule channels.ColumnWorkflowRule
		ev   channels.ColumnWorkflowEvent
		want bool
	}{
		{
			name: "disabled rule skipped",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.Enabled = false; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: unassignedTask},
			want: false,
		},
		{
			name: "on_create matches task_created",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.Trigger = "on_create"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: unassignedTask},
			want: true,
		},
		{
			name: "on_create rejects task_moved",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.Trigger = "on_create"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_moved", Task: unassignedTask},
			want: false,
		},
		{
			name: "on_enter matches task_moved",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.Trigger = "on_enter"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_moved", Task: unassignedTask},
			want: true,
		},
		{
			name: "on_enter rejects task_created",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.Trigger = "on_enter"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: unassignedTask},
			want: false,
		},
		{
			name: "on_enter_or_create matches both create and move",
			rule: baseRule,
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_moved", Task: unassignedTask},
			want: true,
		},
		{
			name: "on_enter_or_create rejects comment_created",
			rule: baseRule,
			ev:   channels.ColumnWorkflowEvent{EventKind: "comment_created", Task: unassignedTask},
			want: false,
		},
		{
			name: "on_comment matches comment_created",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.Trigger = "on_comment"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "comment_created", Task: unassignedTask},
			want: true,
		},
		{
			name: "unassigned_only matches unassigned task",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionUnassignedOnly = true; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: unassignedTask},
			want: true,
		},
		{
			name: "unassigned_only rejects assigned task",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionUnassignedOnly = true; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: assignedTask},
			want: false,
		},
		{
			name: "title_contains case-insensitive match",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionTitleContains = "oauth"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: unassignedTask},
			want: true,
		},
		{
			name: "title_contains mismatch",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionTitleContains = "billing"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_created", Task: unassignedTask},
			want: false,
		},
		{
			name: "source_status matches previous status",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionSourceStatus = "in_progress"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_moved", PreviousStatus: "in_progress", Task: unassignedTask},
			want: true,
		},
		{
			name: "source_status rejects different previous status",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionSourceStatus = "in_progress"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_moved", PreviousStatus: "blocked", Task: unassignedTask},
			want: false,
		},
		{
			name: "source_status rejects empty previous status",
			rule: func() channels.ColumnWorkflowRule { r := baseRule; r.ConditionSourceStatus = "in_progress"; return r }(),
			ev:   channels.ColumnWorkflowEvent{EventKind: "task_moved", PreviousStatus: "", Task: unassignedTask},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := channels.MatchColumnWorkflowRule(tc.rule, tc.ev); got != tc.want {
				t.Fatalf("MatchColumnWorkflowRule = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFormatWorkflowRulePromptSection(t *testing.T) {
	if got := channels.FormatWorkflowRulePromptSection(nil); got != "" {
		t.Fatalf("expected empty string for nil rule, got %q", got)
	}
	if got := channels.FormatWorkflowRulePromptSection(&channels.ColumnWorkflowRule{}); got != "" {
		t.Fatalf("expected empty string for empty rule, got %q", got)
	}
	got := channels.FormatWorkflowRulePromptSection(&channels.ColumnWorkflowRule{
		Instructions:     "Run unit tests and post a concise changelog.",
		AutoMoveToStatus: "needs_review",
	})
	if !strings.Contains(got, "Run unit tests and post a concise changelog.") {
		t.Fatalf("missing instructions in prompt section: %q", got)
	}
	if !strings.Contains(got, `needs_review`) {
		t.Fatalf("missing auto_move_to_status in prompt section: %q", got)
	}
}

func TestBoardStatusWorkflowRulesPersistenceAndDispatch(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profTriageID := crypto.UUIDv7()
	profLegacyID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, aliceID, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id)
		VALUES ($1, $3, 'triage-bot', 'Triage Bot', $4),
		       ($2, $3, 'legacy-bot', 'Legacy Bot', $4)`,
		profTriageID, profLegacyID, orgID, harnessID)

	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "ops-board", "Ops workflow", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	// 1. Upsert a column with workflow_rules and description; verify listener_profile_ids sync.
	st, err := store.UpsertBoardStatus(ctx, orgID, ch.ID, "", channels.UpsertBoardStatusInput{
		Slug:        "queued",
		Label:       "Queued",
		Description: "Incoming tasks awaiting triage",
		Color:       "muted",
		WorkflowRules: []channels.ColumnWorkflowRule{
			{
				ProfileID:               profTriageID,
				Enabled:                 true,
				Trigger:                 "on_create",
				ConditionUnassignedOnly: true,
				ConditionTitleContains:  "incident",
				ExecutionMode:           "auto_claim",
				AutoMoveToStatus:        "needs_review",
				Instructions:            "Classify severity and summarize impact.",
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert queued status: %v", err)
	}
	if st.Description != "Incoming tasks awaiting triage" {
		t.Fatalf("unexpected description: %q", st.Description)
	}
	if len(st.WorkflowRules) != 1 || st.WorkflowRules[0].ProfileID != profTriageID {
		t.Fatalf("unexpected workflow_rules: %+v", st.WorkflowRules)
	}
	if len(st.ListenerProfileIDs) != 1 || st.ListenerProfileIDs[0] != profTriageID {
		t.Fatalf("expected listener_profile_ids synced to [%s], got %+v", profTriageID, st.ListenerProfileIDs)
	}

	// 2. Upsert a legacy column with only listener_profile_ids (WorkflowRules nil).
	legacySt, err := store.UpsertBoardStatus(ctx, orgID, ch.ID, "", channels.UpsertBoardStatusInput{
		Slug:               "needs_review",
		Label:              "Needs Review",
		Color:              "violet",
		ListenerProfileIDs: []string{profLegacyID},
	})
	if err != nil {
		t.Fatalf("upsert legacy status: %v", err)
	}
	if len(legacySt.ListenerProfileIDs) != 1 || legacySt.ListenerProfileIDs[0] != profLegacyID {
		t.Fatalf("expected legacy listener_profile_ids [%s], got %+v", profLegacyID, legacySt.ListenerProfileIDs)
	}
	if len(legacySt.WorkflowRules) != 0 {
		t.Fatalf("expected empty workflow_rules for legacy column, got %+v", legacySt.WorkflowRules)
	}

	// 3. Dispatch on workflow_rules column: non-matching title should NOT invoke runner.
	runner := &fakeHeadlessRunner{
		result:  channels.HeadlessRunResult{Status: "completed", FinalText: "Triaged."},
		invoked: make(chan struct{}, 2),
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	nonMatching, err := store.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{
		Title:  "Routine maintenance",
		Status: "queued",
	})
	if err != nil {
		t.Fatalf("create non-matching task: %v", err)
	}
	dispatcher.HandleTaskAutoDispatch(ctx, channels.TaskAutoDispatchEvent{
		OrgID:         orgID,
		CallerUserID:  aliceID,
		CallerIsAdmin: true,
		Task:          *nonMatching,
		StatusChanged: true,
	})
	select {
	case <-runner.invoked:
		t.Fatalf("expected non-matching task NOT to trigger workflow rule")
	case <-time.After(150 * time.Millisecond):
	}

	// 4. Matching task triggers workflow rule and includes instructions in prompt.
	matching, err := store.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{
		Title:  "INCIDENT: API latency spike",
		Status: "queued",
	})
	if err != nil {
		t.Fatalf("create matching task: %v", err)
	}
	dispatcher.HandleTaskAutoDispatch(ctx, channels.TaskAutoDispatchEvent{
		OrgID:         orgID,
		CallerUserID:  aliceID,
		CallerIsAdmin: true,
		Task:          *matching,
		StatusChanged: true,
	})
	select {
	case <-runner.invoked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for workflow rule dispatch")
	}

	runner.mu.Lock()
	if len(runner.calls) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(runner.calls))
	}
	call := runner.calls[0]
	runner.mu.Unlock()

	if call.ProfileSlug != "triage-bot" {
		t.Fatalf("expected profile triage-bot, got %q", call.ProfileSlug)
	}
	if !strings.Contains(call.Prompt, "Classify severity and summarize impact.") {
		t.Fatalf("expected workflow instructions in prompt, got:\n%s", call.Prompt)
	}
	if !strings.Contains(call.Prompt, "needs_review") {
		t.Fatalf("expected auto_move_to_status in prompt, got:\n%s", call.Prompt)
	}

	// 5. Legacy fallback: column with listener_profile_ids and no workflow_rules dispatches legacy listener.
	legacyTask, err := store.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{
		Title:  "Review PR #42",
		Status: "needs_review",
	})
	if err != nil {
		t.Fatalf("create legacy task: %v", err)
	}
	dispatcher.HandleTaskAutoDispatch(ctx, channels.TaskAutoDispatchEvent{
		OrgID:         orgID,
		CallerUserID:  aliceID,
		CallerIsAdmin: true,
		Task:          *legacyTask,
		StatusChanged: true,
	})
	select {
	case <-runner.invoked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for legacy listener fallback dispatch")
	}

	runner.mu.Lock()
	if len(runner.calls) != 2 || runner.calls[1].ProfileSlug != "legacy-bot" {
		t.Fatalf("expected second call to legacy-bot, got %+v", runner.calls)
	}
	runner.mu.Unlock()
}

func TestFirstClassBoardWorkflowRulesAndConditionSourceStatus(t *testing.T) {
	_, store, orgID, aliceID, profBoardID, profChannelID, _, _, _ := setupBoardsFixture(t)
	ctx := context.Background()

	board, err := store.CreateBoard(ctx, orgID, aliceID, channels.CreateBoardInput{
		BoardKey: "WF",
		Name:     "Workflow Board",
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	ch, err := store.Create(ctx, orgID, aliceID, "wf-channel", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	// Configure a board-scoped rule on needs_review that ONLY fires when moved from in_progress.
	if _, err := store.UpsertBoardStatusForBoard(ctx, orgID, board.ID, channels.UpsertBoardStatusInput{
		Slug:  "needs_review",
		Label: "Needs Review",
		Color: "violet",
		WorkflowRules: []channels.ColumnWorkflowRule{
			{
				ProfileID:             profBoardID,
				Enabled:               true,
				Trigger:               "on_enter",
				ConditionSourceStatus: "in_progress",
				ExecutionMode:         "notify_only",
				Instructions:          "Board-scoped reviewer rule.",
			},
			{
				ProfileID:     profBoardID,
				Enabled:       true,
				Trigger:       "on_comment",
				ExecutionMode: "notify_only",
				Instructions:  "Board-scoped comment rule.",
			},
		},
	}); err != nil {
		t.Fatalf("UpsertBoardStatusForBoard: %v", err)
	}

	// Also attach a DIFFERENT channel-scoped rule on the same status to verify board_id > channel_id precedence.
	if _, err := store.UpsertBoardStatus(ctx, orgID, ch.ID, "", channels.UpsertBoardStatusInput{
		Slug:  "needs_review",
		Label: "Needs Review",
		Color: "violet",
		WorkflowRules: []channels.ColumnWorkflowRule{
			{
				ProfileID:     profChannelID,
				Enabled:       true,
				Trigger:       "on_enter_or_create",
				ExecutionMode: "notify_only",
				Instructions:  "Channel-scoped rule should be shadowed by board_id.",
			},
		},
	}); err != nil {
		t.Fatalf("UpsertBoardStatus channel: %v", err)
	}

	runner := &fakeHeadlessRunner{
		result:  channels.HeadlessRunResult{Status: "completed", FinalText: "Reviewed."},
		invoked: make(chan struct{}, 4),
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	task, err := store.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{
		BoardID: &board.ID,
		Title:   "Validate source status condition",
		Status:  "needs_review",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// 1. Created directly in needs_review (PreviousStatus == "") -> on_enter rule MUST NOT fire.
	dispatcher.HandleTaskAutoDispatch(ctx, channels.TaskAutoDispatchEvent{
		OrgID:          orgID,
		CallerUserID:   aliceID,
		CallerIsAdmin:  true,
		Task:           *task,
		StatusChanged:  true,
		PreviousStatus: "",
	})
	select {
	case <-runner.invoked:
		t.Fatalf("expected on_enter rule NOT to fire on task creation")
	case <-time.After(120 * time.Millisecond):
	}

	// 2. Moved from queued -> needs_review -> ConditionSourceStatus="in_progress" MUST NOT fire.
	dispatcher.HandleTaskAutoDispatch(ctx, channels.TaskAutoDispatchEvent{
		OrgID:          orgID,
		CallerUserID:   aliceID,
		CallerIsAdmin:  true,
		Task:           *task,
		StatusChanged:  true,
		PreviousStatus: "queued",
	})
	select {
	case <-runner.invoked:
		t.Fatalf("expected ConditionSourceStatus=in_progress NOT to fire when moved from queued")
	case <-time.After(120 * time.Millisecond):
	}

	// 3. Moved from in_progress -> needs_review -> board-scoped rule fires (NOT shadowed channel rule).
	dispatcher.HandleTaskAutoDispatch(ctx, channels.TaskAutoDispatchEvent{
		OrgID:          orgID,
		CallerUserID:   aliceID,
		CallerIsAdmin:  true,
		Task:           *task,
		StatusChanged:  true,
		PreviousStatus: "in_progress",
	})
	select {
	case <-runner.invoked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for board-scoped ConditionSourceStatus rule")
	}
	runner.mu.Lock()
	if len(runner.calls) != 1 || !strings.Contains(runner.calls[0].Prompt, "Board-scoped reviewer rule.") {
		runner.mu.Unlock()
		t.Fatalf("expected board-scoped reviewer rule (higher precedence than channel), got %+v", runner.calls)
	}
	runner.mu.Unlock()

	// 4. Board-only task (no channel_id/project_id) with on_comment rule fires on task comment.
	boardOnlyTask, err := store.CreateTask(ctx, orgID, aliceID, true, "", channels.CreateTaskInput{
		BoardID: &board.ID,
		Title:   "Board-only task comment trigger",
		Status:  "needs_review",
	})
	if err != nil {
		t.Fatalf("CreateTask boardOnlyTask: %v", err)
	}
	comment, err := store.PostTaskComment(ctx, orgID, aliceID, true, boardOnlyTask.ID, "Please check this board-only task.")
	if err != nil {
		t.Fatalf("PostTaskComment: %v", err)
	}
	dispatcher.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{
		OrgID:         orgID,
		TaskID:        boardOnlyTask.ID,
		CallerUserID:  aliceID,
		CallerIsAdmin: true,
		Comment:       comment,
	})
	select {
	case <-runner.invoked:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for board-scoped on_comment rule")
	}
	runner.mu.Lock()
	if len(runner.calls) != 2 || !strings.Contains(runner.calls[1].Prompt, "Board-scoped comment rule.") {
		runner.mu.Unlock()
		t.Fatalf("expected board-scoped comment rule, got %+v", runner.calls)
	}
	runner.mu.Unlock()
}

func TestChannelBoardStatusesHTTPAuthorizationAndWorkflowRules(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	openProfileID := crypto.UUIDv7()
	restrictedProfileID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'admin@example.com', 'hash', 'admin', 'Admin')`, []any{adminID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'Bob')`, []any{bobID, orgID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams) VALUES ($1, $2, 'open-bot', 'Open Bot', $3, '{}')`, []any{openProfileID, orgID, harnessID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams) VALUES ($1, $2, 'sec-bot', 'Sec Bot', $3, ARRAY['Security'])`, []any{restrictedProfileID, orgID, harnessID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.sql, err)
		}
	}

	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "alice-board", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	var activeCaller channels.Caller
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return activeCaller, true },
	)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doReq := func(caller channels.Caller, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		activeCaller = caller
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, &buf))
		return rec
	}

	adminCaller := channels.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}
	aliceCaller := channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobCaller := channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}

	// 1. Non-owner member Bob cannot upsert or delete channel board statuses.
	rec := doReq(bobCaller, http.MethodPut, "/api/v1/channels/"+ch.ID+"/board-statuses", map[string]any{
		"slug":  "triage",
		"label": "Triage",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT channel board-status as non-owner Bob: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(bobCaller, http.MethodDelete, "/api/v1/channels/"+ch.ID+"/board-statuses/blocked", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE channel board-status as non-owner Bob: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Channel owner Alice (non-admin) CANNOT configure workflow_rules (requires admin).
	rec = doReq(aliceCaller, http.MethodPut, "/api/v1/channels/"+ch.ID+"/board-statuses", map[string]any{
		"slug":  "triage",
		"label": "Triage",
		"workflow_rules": []map[string]any{{
			"profile_id":   openProfileID,
			"enabled":      true,
			"trigger":      "on_enter",
			"instructions": "Run privileged action",
		}},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT channel workflow_rules as non-admin owner Alice: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Channel owner Alice (non-admin) CANNOT attach a team-restricted profile she cannot access.
	rec = doReq(aliceCaller, http.MethodPut, "/api/v1/channels/"+ch.ID+"/board-statuses", map[string]any{
		"slug":                 "triage",
		"label":                "Triage",
		"listener_profile_ids": []string{restrictedProfileID},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT channel board-status with restricted profile as Alice: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Channel owner Alice CAN manage a column without workflow_rules using an accessible profile, and delete it.
	rec = doReq(aliceCaller, http.MethodPut, "/api/v1/channels/"+ch.ID+"/board-statuses", map[string]any{
		"slug":                 "triage",
		"label":                "Triage",
		"listener_profile_ids": []string{openProfileID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT channel board-status as owner Alice: expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(aliceCaller, http.MethodDelete, "/api/v1/channels/"+ch.ID+"/board-statuses/triage", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE channel board-status as owner Alice: expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Org admin CAN configure workflow_rules on the shared channel.
	rec = doReq(adminCaller, http.MethodPut, "/api/v1/channels/"+ch.ID+"/board-statuses", map[string]any{
		"slug":  "triage",
		"label": "Triage",
		"workflow_rules": []map[string]any{{
			"profile_id":   restrictedProfileID,
			"enabled":      true,
			"trigger":      "on_enter",
			"instructions": "Run security review",
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT channel workflow_rules as Admin: expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
}
