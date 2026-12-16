package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestRestateHeadlessRunStreamsThroughGuildServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pool, dsn := testutil.NewTestDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, logger))
	org, user := crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id, name) VALUES($1, 'Example Org')`, org)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member')`, user, org)
	require.NoError(t, err)

	finish := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		foundHistory := false
		for _, tool := range request.Tools {
			foundHistory = foundHistory || tool.Function.Name == "thread_history"
		}
		if !foundHistory {
			http.Error(w, "thread_history was not passed from the Guild callback", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"live answer\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(gateway.Close)

	server := httptest.NewUnstartedServer(nil)
	publisher := &restateexec.HTTPLivePublisher{URL: "http://" + server.Listener.Addr().String(), InternalKey: "fixture-key"}
	store := restateexec.NewPGStore(pool)
	callbacks := restateexec.WorkerCallbacks{URL: publisher.URL, InternalKey: publisher.InternalKey}
	worker := restateexec.NewRestateServer(restateexec.Deps{
		Store: store, Routines: store, LLM: agentloop.NewLLMClient(gateway.URL), Live: publisher,
		GuildTools: callbacks, Machine: restateexec.MachineCallbacks{WorkerCallbacks: callbacks}, Push: callbacks,
	}, restateexec.Config{}).
		WithLogger(slog.NewTextHandler(io.Discard, nil), true)
	env := restatetest.StartWithOptions(t, worker, restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"), restatetest.DisableRestateLogs)

	notify := db.NewNotifyHub(ctx, dsn, logger)
	t.Cleanup(notify.Close)
	cfg := &config.Config{DevMode: true, OrgName: "Example Org", InternalKey: publisher.InternalKey,
		SandboxImage:      "registry.example.com/guild/sandbox@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Substrate:         config.SubstrateConfig{DefaultModelRoute: "fixture-model"},
		RestateIngressURL: fmt.Sprintf("http://127.0.0.1:%d", env.IngressPort())}
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{}, pool, s3.NewMemoryStore(), make([]byte, 32), logger, httpapi.WithNotifyHub(notify))
	t.Cleanup(func() { app.Close(context.Background()) })
	require.NoError(t, app.Start(ctx))
	require.Nil(t, app.RoutinesScheduler)
	server.Config.Handler = app
	server.Start()
	t.Cleanup(server.Close)

	_, key, err := app.Auth.Store().CreateAPIKey(ctx, org, user, "fixture", &user, nil)
	require.NoError(t, err)
	request := func(method, path, body, cursor string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewBufferString(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		if cursor != "" {
			req.Header.Set("Last-Event-ID", cursor)
		}
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		return res
	}

	created := request(http.MethodPost, "/api/v1/runs", `{"text":"test the live feed"}`, "")
	defer created.Body.Close()
	require.Equal(t, http.StatusCreated, created.StatusCode)
	var run struct {
		ID   string `json:"run_id"`
		Chat string `json:"thread_id"`
	}
	require.NoError(t, json.NewDecoder(created.Body).Decode(&run))
	require.Eventually(t, func() bool { return app.LiveHub.LiveBuffers(run.Chat).Text == "live answer" }, 8*time.Second, 10*time.Millisecond)

	path := "/api/v1/runs/" + run.ID + "/events"
	stream := request(http.MethodGet, path, "", "")
	defer stream.Body.Close()
	require.Equal(t, http.StatusOK, stream.StatusCode)
	reader := bufio.NewScanner(stream.Body)
	var cursor string
	for reader.Scan() {
		line := reader.Text()
		if strings.HasPrefix(line, "id: ") {
			cursor = strings.TrimPrefix(line, "id: ")
		}
		if strings.Contains(line, "live answer") {
			break
		}
	}
	require.NoError(t, reader.Err())
	require.Contains(t, reader.Text(), "live answer")
	require.NotEmpty(t, cursor)
	close(finish)
	var trailing []string
	for reader.Scan() {
		trailing = append(trailing, reader.Text())
	}
	require.NoError(t, reader.Err())
	require.Contains(t, strings.Join(trailing, "\n"), "event: completed")
	require.Empty(t, app.LiveHub.LiveBuffers(run.Chat).Text)

	replay := request(http.MethodGet, path, "", cursor)
	defer replay.Body.Close()
	body, err := io.ReadAll(replay.Body)
	require.NoError(t, err)
	require.Contains(t, string(body), "event: assistant_message")
	require.Contains(t, string(body), "event: completed")
	require.NotContains(t, string(body), "event: user_message")
}
