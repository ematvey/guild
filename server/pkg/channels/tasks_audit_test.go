package channels_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"guild.dev/server/pkg/channels"
)

func TestFormatTaskCreatedEventBodyAndMetadata(t *testing.T) {
	t.Run("with description", func(t *testing.T) {
		body := channels.FormatTaskCreatedEventBody("Ship audit log", "## Details\nCapture title & description.")
		if !strings.Contains(body, `created task "Ship audit log"`) {
			t.Fatalf("unexpected body: %q", body)
		}
		if !strings.Contains(body, "## Details\nCapture title & description.") {
			t.Fatalf("expected description in body, got: %q", body)
		}

		meta := channels.BuildTaskCreatedEventMetadata(
			"Ship audit log",
			"## Details\nCapture title & description.",
			"user",
			"user-123",
			"Alice",
		)
		if meta["event_type"] != channels.TaskAuditEventTypeCreated {
			t.Fatalf("event_type = %v, want %q", meta["event_type"], channels.TaskAuditEventTypeCreated)
		}
		if meta["title"] != "Ship audit log" {
			t.Fatalf("title = %v", meta["title"])
		}
		if meta["description"] != "## Details\nCapture title & description." {
			t.Fatalf("description = %v", meta["description"])
		}
		if meta["author_kind"] != "user" || meta["author_id"] != "user-123" || meta["author_label"] != "Alice" {
			t.Fatalf("unexpected author metadata: %+v", meta)
		}
	})

	t.Run("without description", func(t *testing.T) {
		body := channels.FormatTaskCreatedEventBody("Quick task", "   ")
		want := `created task "Quick task"`
		if body != want {
			t.Fatalf("body = %q, want %q", body, want)
		}
	})
}

func TestFormatTaskUpdatedEventBodyAndMetadata(t *testing.T) {
	t.Run("title only", func(t *testing.T) {
		body := channels.FormatTaskUpdatedEventBody([]string{"title"}, "New Title", "Unchanged desc")
		want := `updated title to "New Title"`
		if body != want {
			t.Fatalf("body = %q, want %q", body, want)
		}
		meta := channels.BuildTaskUpdatedEventMetadata(
			[]string{"title"},
			"New Title", "Unchanged desc",
			"Old Title", "Unchanged desc",
			"user", "user-1", "Alice",
		)
		if meta["event_type"] != channels.TaskAuditEventTypeUpdated {
			t.Fatalf("event_type = %v", meta["event_type"])
		}
		if !reflect.DeepEqual(meta["changed_fields"], []string{"title"}) {
			t.Fatalf("changed_fields = %#v", meta["changed_fields"])
		}
		if meta["previous_title"] != "Old Title" || meta["title"] != "New Title" {
			t.Fatalf("unexpected title diff metadata: %+v", meta)
		}
	})

	t.Run("description only", func(t *testing.T) {
		body := channels.FormatTaskUpdatedEventBody([]string{"description"}, "Same Title", "- Step 1\n- Step 2")
		if !strings.HasPrefix(body, "updated description\n\n") || !strings.Contains(body, "- Step 1\n- Step 2") {
			t.Fatalf("unexpected body: %q", body)
		}
	})

	t.Run("cleared description", func(t *testing.T) {
		body := channels.FormatTaskUpdatedEventBody([]string{"description"}, "Same Title", "")
		if body != "cleared description" {
			t.Fatalf("body = %q, want %q", body, "cleared description")
		}
	})

	t.Run("title and description", func(t *testing.T) {
		body := channels.FormatTaskUpdatedEventBody([]string{"title", "description"}, "Renamed", "New spec")
		if !strings.Contains(body, "updated title and description") ||
			!strings.Contains(body, "Title: Renamed") ||
			!strings.Contains(body, "New spec") {
			t.Fatalf("unexpected body: %q", body)
		}
		meta := channels.BuildTaskUpdatedEventMetadata(
			[]string{"title", "description"},
			"Renamed", "New spec",
			"Original", "Old spec",
			"agent", "prof-1", "Research Agent",
		)
		if !reflect.DeepEqual(meta["changed_fields"], []string{"title", "description"}) {
			t.Fatalf("changed_fields = %#v", meta["changed_fields"])
		}
		if meta["author_kind"] != "agent" || meta["author_id"] != "prof-1" || meta["author_label"] != "Research Agent" {
			t.Fatalf("unexpected author metadata: %+v", meta)
		}
		if meta["previous_title"] != "Original" || meta["previous_description"] != "Old spec" {
			t.Fatalf("unexpected previous values: %+v", meta)
		}
	})

	t.Run("title and cleared description", func(t *testing.T) {
		body := channels.FormatTaskUpdatedEventBody([]string{"title", "description"}, "Renamed", "")
		if body != "updated title and cleared description\n\nTitle: Renamed" {
			t.Fatalf("unexpected body: %q", body)
		}
	})
}

func TestTaskCreationAndEditAuditLogIntegration(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	// 1. Human creates task -> task_created audit event with user actor + title/description snapshot.
	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Design webhook retries",
		Description: "Initial spec:\n- Exponential backoff\n- Cap at 30s",
	})
	if err != nil {
		t.Fatalf("CreateTask (human): %v", err)
	}

	// 2. Human updates title only -> task_updated with changed_fields=["title"].
	newTitle := "Design webhook retry policy"
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{
		Title: &newTitle,
	}); err != nil {
		t.Fatalf("UpdateTaskByID title: %v", err)
	}

	// 3. Agent updates description only -> task_updated with agent identity + changed_fields=["description"].
	agentDesc := "Updated by agent:\n- Exponential backoff with jitter\n- Dead-letter queue after 5 attempts"
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{
		Description:       &agentDesc,
		ActorProfileID:    profileID,
		ActorProfileLabel: "Research Agent",
	}); err != nil {
		t.Fatalf("UpdateTaskByID description (agent): %v", err)
	}

	// 4. Human updates BOTH title and description -> single task_updated with changed_fields=["title","description"].
	finalTitle := "Implement webhook retry policy"
	finalDesc := "Final spec:\n- Backoff + jitter\n- DLQ + metrics"
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{
		Title:       &finalTitle,
		Description: &finalDesc,
	}); err != nil {
		t.Fatalf("UpdateTaskByID both: %v", err)
	}

	// 5. No-op update with identical title & description -> must NOT append another task_updated event.
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{
		Title:       &finalTitle,
		Description: &finalDesc,
	}); err != nil {
		t.Fatalf("UpdateTaskByID noop: %v", err)
	}

	// Verify ListTaskComments returns all 4 audit events chronologically with full metadata.
	comments, err := store.ListTaskComments(ctx, orgID, aliceID, false, task.ID)
	if err != nil {
		t.Fatalf("ListTaskComments: %v", err)
	}
	if len(comments) != 4 {
		t.Fatalf("expected 4 audit events, got %d: %+v", len(comments), comments)
	}

	// Event 0: task_created by human
	ev0 := comments[0]
	if ev0.Kind != "event" || ev0.AuthorUserID == nil || *ev0.AuthorUserID != aliceID || ev0.AuthorProfileID != nil {
		t.Fatalf("ev0 author mismatch: %+v", ev0)
	}
	if ev0.Metadata["event_type"] != channels.TaskAuditEventTypeCreated ||
		ev0.Metadata["author_kind"] != "user" ||
		ev0.Metadata["author_id"] != aliceID ||
		ev0.Metadata["title"] != "Design webhook retries" ||
		ev0.Metadata["description"] != "Initial spec:\n- Exponential backoff\n- Cap at 30s" {
		t.Fatalf("ev0 metadata mismatch: %+v", ev0.Metadata)
	}
	if !strings.Contains(ev0.Body, "Design webhook retries") || !strings.Contains(ev0.Body, "Exponential backoff") {
		t.Fatalf("ev0 body missing snapshot: %q", ev0.Body)
	}

	// Event 1: title-only edit by human
	ev1 := comments[1]
	if ev1.AuthorUserID == nil || *ev1.AuthorUserID != aliceID {
		t.Fatalf("ev1 author mismatch: %+v", ev1)
	}
	if ev1.Metadata["event_type"] != channels.TaskAuditEventTypeUpdated ||
		ev1.Metadata["author_kind"] != "user" ||
		ev1.Metadata["author_id"] != aliceID ||
		ev1.Metadata["previous_title"] != "Design webhook retries" ||
		ev1.Metadata["title"] != newTitle {
		t.Fatalf("ev1 metadata mismatch: %+v", ev1.Metadata)
	}
	if got := toStringSlice(ev1.Metadata["changed_fields"]); !reflect.DeepEqual(got, []string{"title"}) {
		t.Fatalf("ev1 changed_fields = %#v, want [title]", got)
	}

	// Event 2: description-only edit by agent
	ev2 := comments[2]
	if ev2.AuthorProfileID == nil || *ev2.AuthorProfileID != profileID || ev2.AuthorUserID != nil {
		t.Fatalf("ev2 agent author mismatch: %+v", ev2)
	}
	if ev2.AuthorLabel != "Research Agent" {
		t.Fatalf("ev2 author_label = %q, want Research Agent", ev2.AuthorLabel)
	}
	if ev2.Metadata["event_type"] != channels.TaskAuditEventTypeUpdated ||
		ev2.Metadata["author_kind"] != "agent" ||
		ev2.Metadata["author_id"] != profileID ||
		ev2.Metadata["author_label"] != "Research Agent" ||
		ev2.Metadata["description"] != agentDesc ||
		ev2.Metadata["previous_description"] != "Initial spec:\n- Exponential backoff\n- Cap at 30s" {
		t.Fatalf("ev2 metadata mismatch: %+v", ev2.Metadata)
	}
	if got := toStringSlice(ev2.Metadata["changed_fields"]); !reflect.DeepEqual(got, []string{"description"}) {
		t.Fatalf("ev2 changed_fields = %#v, want [description]", got)
	}
	if !strings.Contains(ev2.Body, "Dead-letter queue after 5 attempts") {
		t.Fatalf("ev2 body missing updated description: %q", ev2.Body)
	}

	// Event 3: title + description edit by human
	ev3 := comments[3]
	if ev3.Metadata["event_type"] != channels.TaskAuditEventTypeUpdated ||
		ev3.Metadata["author_kind"] != "user" ||
		ev3.Metadata["title"] != finalTitle ||
		ev3.Metadata["description"] != finalDesc ||
		ev3.Metadata["previous_title"] != newTitle ||
		ev3.Metadata["previous_description"] != agentDesc {
		t.Fatalf("ev3 metadata mismatch: %+v", ev3.Metadata)
	}
	if got := toStringSlice(ev3.Metadata["changed_fields"]); !reflect.DeepEqual(got, []string{"title", "description"}) {
		t.Fatalf("ev3 changed_fields = %#v, want [title description]", got)
	}

	// Verify ListSwarmMessagesInternal (used by MCP task_swarm_read) also returns these events with metadata.
	swarmMsgs, err := store.ListSwarmMessagesInternal(ctx, orgID, task.ID, "", "", true, 30)
	if err != nil {
		t.Fatalf("ListSwarmMessagesInternal: %v", err)
	}
	if len(swarmMsgs) != 4 {
		t.Fatalf("expected 4 swarm messages, got %d", len(swarmMsgs))
	}
	if swarmMsgs[0].Metadata["event_type"] != channels.TaskAuditEventTypeCreated ||
		swarmMsgs[3].Metadata["event_type"] != channels.TaskAuditEventTypeUpdated {
		t.Fatalf("swarm messages missing audit metadata: first=%+v last=%+v", swarmMsgs[0].Metadata, swarmMsgs[3].Metadata)
	}

	// 6. Agent creates task -> task_created audit event records agent identity.
	agentTask, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:             "Agent-created follow-up",
		Description:       "Verify retry metrics in Grafana",
		ActorProfileID:    profileID,
		ActorProfileLabel: "Research Agent",
	})
	if err != nil {
		t.Fatalf("CreateTask (agent): %v", err)
	}
	agentComments, err := store.ListTaskComments(ctx, orgID, aliceID, false, agentTask.ID)
	if err != nil {
		t.Fatalf("ListTaskComments (agentTask): %v", err)
	}
	if len(agentComments) != 1 {
		t.Fatalf("expected 1 event on agentTask, got %d", len(agentComments))
	}
	aev := agentComments[0]
	if aev.AuthorProfileID == nil || *aev.AuthorProfileID != profileID || aev.AuthorUserID != nil {
		t.Fatalf("expected agent author on agentTask, got %+v", aev)
	}
	if aev.Metadata["event_type"] != channels.TaskAuditEventTypeCreated ||
		aev.Metadata["author_kind"] != "agent" ||
		aev.Metadata["author_id"] != profileID ||
		aev.Metadata["author_label"] != "Research Agent" {
		t.Fatalf("unexpected agent task_created metadata: %+v", aev.Metadata)
	}
}

func toStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
