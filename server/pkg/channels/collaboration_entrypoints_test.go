package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcptools"
)

// Both entry points must persist the Task overrides, even when the template
// has a different default. Read back through the same roster used at dispatch.
func TestTaskCollaborationEntryPoints(t *testing.T) {
	s, org, user, lead, worker, coordinator, _ := setupSwarmsFixture(t)
	ctx := context.Background()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	createSwarm := func(slug string) string {
		t.Helper()
		swarm, err := s.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{
			Slug: slug, Label: slug, LeadProfileID: &lead, ParticipantProfileIDs: []string{worker}, Coordination: "solo",
		})
		check(err)
		return swarm.ID
	}
	first, next := createSwarm("analysis"), createSwarm("validation")
	board, err := s.CreateBoard(ctx, org, user, channels.CreateBoardInput{
		BoardKey: "REV", Name: "Review", MemberProfileIDs: []string{coordinator}, MemberSwarmIDs: []string{first, next},
	})
	check(err)
	mux := http.NewServeMux()
	h := channels.NewHandler(s, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: org, UserID: user, IsAdmin: true}, true
	})
	h.RegisterRoutes(mux)
	h.RegisterBoardRoutes(mux)
	mcp := mcptools.NewHandler(mcptools.Deps{Resolver: mcptools.ActorResolverFunc(func(*http.Request) (*mcptools.ActorIdentity, error) {
		return &mcptools.ActorIdentity{OrgID: org, UserID: user, Role: "admin", ProfileID: coordinator, ProfileLabel: "Coordinator"}, nil
	})}).WithChannelTasks(s)
	request := func(h http.Handler, method, path string, input any) map[string]any {
		t.Helper()
		data, err := json.Marshal(input)
		check(err)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code < 200 || rec.Code >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		var out map[string]any
		check(json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	rpc := func(name string, args map[string]any) map[string]any {
		t.Helper()
		resp := request(mcp, "POST", "/api/v1/internal/guild-tools", map[string]any{
			"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": map[string]any{"name": name, "arguments": args},
		})
		res, ok := resp["result"].(map[string]any)
		if !ok || res["isError"] == true {
			t.Fatalf("tool error: %+v", resp)
		}
		return res["structuredContent"].(map[string]any)
	}
	verify := func(id, plan, style string) {
		t.Helper()
		state, err := s.GetTaskSwarm(ctx, org, user, true, id)
		check(err)
		if state.CoordinationPolicy != plan || state.CoordinationPlan != plan || state.Collaboration != style {
			t.Fatalf("want %s and %s, got %+v", plan, style, state)
		}
	}
	for _, actor := range []string{"human", "coordinator"} {
		create := map[string]any{"title": "Check evidence", "assignee_type": "swarm", "assignee_id": first, "coordination": "parallel", "collaboration": "pipeline"}
		var task map[string]any
		if actor == "human" {
			task = request(mux, "POST", "/api/v1/boards/"+board.ID+"/tasks", create)["task"].(map[string]any)
		} else {
			create["board_id"] = board.ID
			task = rpc("channel_task_create", create)
		}
		id := task["id"].(string)
		verify(id, "parallel", "pipeline")
		update := map[string]any{"assignee_type": "swarm", "assignee_id": next, "coordination": "verified", "collaboration": "independent_check"}
		if actor == "human" {
			request(mux, "PATCH", "/api/v1/tasks/"+id, update)
		} else {
			update["task_id"] = id
			rpc("channel_task_update", update)
		}
		verify(id, "verified", "independent_check")
	}
}

func TestWorkerChatTitle(t *testing.T) {
	s, org, user, _, _, _, exec := setupSwarmsFixture(t)
	chat := crypto.UUIDv7()
	exec("INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1,$2,$3,'',true)", chat, org, user)
	for _, title := range []string{"Inspect input", "Verify output"} {
		if err := s.SetSwarmChatThreadTitle(context.Background(), org, chat, "", "worker", title); err != nil {
			t.Fatal(err)
		}
	}
	exec("SELECT 1 / (title = 'worker · Verify output')::int FROM chats WHERE id=$1", chat)
}
