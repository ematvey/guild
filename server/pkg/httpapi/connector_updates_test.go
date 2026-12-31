package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/testutil"
)

func TestConnectorReleaseFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "linux-amd64"), 0700))
	for _, name := range []string{"latest.json", "2.json", "2.bin", "private.key"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "linux-amd64", name), []byte("fixture"), 0600))
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{platform}/{artifact}", connectorArtifact(dir))
	for _, name := range []string{"latest.json", "2.json", "2.bin", "private.key", "%2e%2e%2f2.bin"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/linux-amd64/"+name, nil))
		if name == "private.key" || strings.HasPrefix(name, "%") {
			require.Equal(t, 404, w.Code)
		} else {
			require.Equal(t, 200, w.Code)
			require.Equal(t, "fixture", w.Body.String())
		}
	}
}

func TestConnectorRemoteUpdateOwnership(t *testing.T) {
	ctx := t.Context()
	pool, _ := testutil.NewTestDB(t)
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	org, owner, admin := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Example')`, org)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member'),($3,$2,'bob@example.com','fixture','admin')`, owner, org, admin)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO machines(machine_id,org_id,user_id,owner_kind) VALUES('personal',$1,$2,'member'),('shared',$1,$2,'org')`, org, owner)
	require.NoError(t, err)
	live := hub.NewLiveHub()
	mux := http.NewServeMux()
	registerConnectorUpdates(mux, pool, live, func(h http.Handler) http.Handler { return h })
	for _, tc := range []struct {
		machine, user, role, body string
		code                      int
	}{
		{"personal", admin, "admin", `{"version":"latest"}`, 404},
		{"shared", owner, "member", `{"version":"2"}`, 404},
		{"personal", owner, "member", `{"version":"../2"}`, 400},
		{"personal", owner, "member", `{"version":"2","url":"https://example.org"}`, 400},
		{"personal", owner, "member", `{"version":"latest"}`, 202},
		{"shared", admin, "admin", `{"version":"2"}`, 202},
	} {
		t.Run(tc.machine+"-"+tc.role, func(t *testing.T) {
			sink := hub.NewSocketSink("", nil)
			defer sink.Close()
			member := &hub.LiveMember{ConnID: "fixture", UserID: owner, OrgID: org, Sink: sink}
			_, err := live.RegisterMachine(member, tc.machine, "fixture")
			require.NoError(t, err)
			defer live.UnregisterMachine(tc.machine, member.ConnID)
			req := httptest.NewRequestWithContext(auth.WithUser(ctx, &auth.User{ID: tc.user, OrgID: org, Role: tc.role}), "POST", "/api/v1/machines/"+tc.machine+"/connector", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { mux.ServeHTTP(w, req); close(done) }()
			if tc.code == 202 {
				select {
				case <-sink.Wake():
				case <-done:
					t.Fatalf("unexpected %d %s", w.Code, w.Body.String())
				case <-time.After(2 * time.Second):
					t.Fatal("missing RPC")
				}
				items, _, _, _, _, _ := sink.Drain()
				require.Len(t, items, 1)
				frame := items[0].Frame
				require.Equal(t, "connector.update", frame.Op)
				require.JSONEq(t, tc.body, string(frame.Payload))
				live.ResolveMachineResponse(member, frame.RequestID, true, json.RawMessage(`{"state":"queued"}`), "")
			}
			<-done
			require.Equal(t, tc.code, w.Code)
		})
	}
}
