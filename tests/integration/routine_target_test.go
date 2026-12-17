package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
	"guild.dev/tests/harness"
)

func TestRoutineRunUsesSelectedProfileAndReplacesArchivedDeliveryThread(t *testing.T) {
	ctx := t.Context()
	pool, dsn := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	oidc := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject: "routine-member", Email: "alice@example.com", EmailVerified: true, Name: "Alice Example", Roles: []string{"guild-admin"},
	})
	defer oidc.Close()
	cfg := newTestConfig(dsn, "", oidc)
	sub := newMockSubstrateEnv(t)
	defer sub.Close()
	server := httptest.NewUnstartedServer(nil)
	models := make(chan string, 8)
	model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model    string `json:"model"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		select {
		case models <- request.Model:
		case <-r.Context().Done():
			return
		}
		if len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == "tool" {
			harness.WriteModelReply(w, "Routine delivery result")
			return
		}
		harness.WriteModelToolCall(w, "routine-shell", "exec", json.RawMessage(`{"command":"printf routine-sandbox-result"}`))
	})
	sub.StartRestate(t, cfg, pool, server.Listener, model, restateexec.Config{})
	key, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	notify := db.NewNotifyHub(ctx, sub.Bus, nil)
	defer notify.Close()
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{}, pool, s3.NewMemoryStore(), key, nil, append(sub.AppOptions(), httpapi.WithNotifyHub(notify))...)
	defer app.Close(context.Background())
	if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = app
	server.Start()
	defer server.Close()

	token, response, body := performOIDCLogin(t, server.URL, "")
	if response.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("OIDC login: %d %s", response.StatusCode, body)
	}
	status, me := doJSON(t, http.MethodGet, server.URL+"/api/v1/auth/me", token, nil)
	if status != http.StatusOK {
		t.Fatalf("auth/me: %d %v", status, me)
	}
	org := me["org_id"].(string)
	builtin, err := app.RuntimeStore.GetHarnessBySlug(ctx, org, "general")
	if err != nil {
		t.Fatal(err)
	}
	profile, err := app.RuntimeStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: org, Slug: "routine-specialist", Label: "Routine Specialist", HarnessID: builtin.ID, ModelRoute: "routine-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, created := doJSON(t, http.MethodPost, server.URL+"/api/v1/work/routines", token, map[string]any{
		"name": "Morning Digest", "schedule": "0 9 * * *", "timezone": "UTC", "prompt": "Summarize overnight activity", "profile_id": profile.ID,
	})
	if status != http.StatusOK {
		t.Fatalf("create routine: %d %v", status, created)
	}
	routine := created["routine"].(map[string]any)
	oldDelivery := routine["delivery_chat_id"].(string)
	if _, err := pool.Exec(ctx, `UPDATE chats SET archived_at=now() WHERE id=$1`, oldDelivery); err != nil {
		t.Fatal(err)
	}
	base := server.URL + "/api/v1/work/routines/" + routine["id"].(string)
	status, receipt := doJSON(t, http.MethodPost, base+"/run", token, nil)
	if status != http.StatusOK {
		t.Fatalf("Run Now: %d %v", status, receipt)
	}
	queued := receipt["run"].(map[string]any)
	if queued["status"] != "queued" {
		t.Fatalf("expected a queued receipt: %v", queued)
	}
	occurrenceID := queued["occurrence_id"].(string)
	waitForCondition(t, 15*time.Second, "routine delivery", func() bool {
		var status string
		_ = pool.QueryRow(ctx, `SELECT status FROM routine_occurrences WHERE id=$1`, occurrenceID).Scan(&status)
		return status == "succeeded"
	})
	select {
	case got := <-models:
		if got != "routine-model" {
			t.Fatalf("model = %q", got)
		}
	default:
		t.Fatal("routine made no model request")
	}
	_, current := doJSON(t, http.MethodGet, base+"/delivery-chat", token, nil)
	delivery, _ := current["chat_id"].(string)
	if delivery == "" || delivery == oldDelivery {
		t.Fatalf("expected a replacement delivery thread, got %v", current)
	}
	var private, delivered, sandboxOK bool
	err = pool.QueryRow(ctx, `SELECT c.internal AND c.parent_chat_id = $2, EXISTS(
 SELECT 1 FROM thread_events WHERE chat_id=$2 AND type='assistant_message' AND payload::text LIKE '%Routine delivery result%'), EXISTS(
 SELECT 1 FROM thread_events WHERE chat_id=c.id AND type='tool_result'
 AND payload->>'call_id'='routine-shell' AND payload->>'is_error'='false'
 AND payload->>'content' LIKE '%routine-sandbox-result%')
 FROM routine_occurrences o JOIN chats c ON c.id=o.run_chat_id WHERE o.id=$1`, occurrenceID, delivery).Scan(&private, &delivered, &sandboxOK)
	if err != nil || !private || !delivered || !sandboxOK {
		t.Fatalf("routine projection: private=%v delivered=%v sandbox=%v err=%v", private, delivered, sandboxOK, err)
	}
}
