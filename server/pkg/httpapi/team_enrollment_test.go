package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/testutil"
)

func TestTeamEnrollment(t *testing.T) {
	ctx := t.Context()
	pool, _ := testutil.NewTestDB(t)
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	exec := func(q string, args ...any) { t.Helper(); _, err := pool.Exec(ctx, q, args...); require.NoError(t, err) }
	org, admin := crypto.UUIDv7(), crypto.UUIDv7()
	exec(`INSERT INTO orgs(id,name) VALUES($1,'Example')`, org)
	exec(`INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','admin')`, admin, org)
	exec(`INSERT INTO machines(machine_id,org_id,user_id) VALUES('existing',$1,$2)`, org, admin)
	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifications := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifications.Close)
	changes := make(chan string, 8)
	defer notifications.Subscribe("guild_workspace_sync", func(_, payload string) { changes <- payload })()
	require.NoError(t, b.Flush(ctx))
	store := auth.NewStore(pool)
	validator := &hubSessionValidatorAdapter{authStore: store}
	access := connectorAccess{pool: pool, validator: validator, tickets: hub.NewTicketStore("", nil), user: func(h http.Handler) http.Handler { return h }}
	issue := func() string {
		t.Helper()
		tok, err := machines.NewStore(pool).CreateTeamEnrollmentToken(ctx, org, admin, "build", []string{"ops"}, true, 60)
		require.NoError(t, err)
		return tok.Token
	}
	enroll := func(code, id string, expected int) map[string]string {
		t.Helper()
		data, err := json.Marshal(machines.TeamEnrollment{Code: code, MachineID: id, Label: "Build", Roots: []machines.EnrollRootInput{{Folder: "/build", IsolationMode: "worktree"}, {Folder: "/build"}}})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/org/executors/enroll", bytes.NewReader(data))
		w := httptest.NewRecorder()
		access.enrollTeam(w, req)
		require.Equal(t, expected, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		if expected != 200 {
			return nil
		}
		var result map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		return result
	}
	_, personal, err := store.CreatePairingToken(ctx, org, admin, 60, nil)
	require.NoError(t, err)
	enroll(personal, "denied", 401)
	_, _, _, err = store.RedeemPairingToken(ctx, personal)
	require.NoError(t, err)
	code := issue()
	_, _, _, err = store.RedeemPairingToken(ctx, code)
	require.Error(t, err)
	enroll(code, " existing ", 409)
	result := enroll(code, "fresh", 200)
	require.Len(t, result, 2)
	require.Equal(t, "fresh", result["machine_id"])
	select {
	case change := <-changes:
		require.JSONEq(t, `{"resource":"team_executors","org_id":"`+org+`","entity_id":"fresh"}`, change)
	case <-time.After(3 * time.Second):
		t.Fatal("committed offline enrollment did not reach the workspace feed")
	}
	require.True(t, strings.HasPrefix(result["token"], "gmc_"))
	enroll(code, "replay", 401)
	var eligible bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM machines m JOIN machine_roots r USING(machine_id,org_id)
        WHERE m.machine_id='fresh' AND m.user_id=$1 AND m.org_id=$2 AND m.owner_kind='org'
          AND m.pool='build' AND m.allowed_teams=ARRAY['ops'] AND m.allow_channels
          AND r.user_id IS NULL AND r.folder='/build' AND r.isolation_mode='worktree')`, admin, org).Scan(&eligible))
	require.True(t, eligible)
	c, err := access.tickets.VerifyConnector(strings.TrimPrefix(result["token"], "gmc_"))
	require.NoError(t, err)
	require.Equal(t, "fresh", c.MachineID)
	require.Equal(t, "org", c.Scope)
	for _, guess := range []string{result["token"], code, c.SessionHash} {
		_, err := store.ValidateSession(ctx, guess)
		require.Error(t, err)
	}
	mux := http.NewServeMux()
	for _, pattern := range []string{"POST /api/v1/machines/{id}/telemetry", "POST /api/v1/org/executors", "POST /api/v1/ws/ticket"} {
		mux.Handle(pattern, access.require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })))
	}
	post := func(path string, expected int) {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/"+path, nil)
		r.Header.Set("Authorization", "Bearer "+result["token"])
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		require.Equal(t, expected, w.Code)
	}
	exec(`UPDATE sessions SET expires_at=now()+interval '1 hour' WHERE token_hash=$1`, c.SessionHash)
	post("org/executors", 401)
	post("machines/existing/telemetry", 401)
	post("machines/fresh/telemetry", 204)
	_, exp, err := validator.ValidateSession(ctx, c.SessionHash)
	require.NoError(t, err)
	require.Greater(t, time.Until(exp), 29*24*time.Hour)
	post("ws/ticket", 200)
	personalRows, err := machines.NewStore(pool).ListForUser(ctx, org, admin)
	require.NoError(t, err)
	require.Len(t, personalRows, 1)
	require.Equal(t, "existing", personalRows[0].MachineID)
	require.NoError(t, machines.NewStore(pool).DeleteTeamExecutor(ctx, org, "fresh"))
	_, _, err = validator.ValidateSession(ctx, c.SessionHash)
	require.Error(t, err)
	replacement := enroll(issue(), "fresh", 200)
	post("ws/ticket", 401)
	registry := machines.NewStore(pool)
	claimed := false
	claim := func(personal bool) error { claimed = true; require.False(t, personal); return nil }
	require.Error(t, registry.WithRegistration(ctx, org, admin, "fresh", c.SessionHash, claim))
	require.False(t, claimed)
	next, err := access.tickets.VerifyConnector(strings.TrimPrefix(replacement["token"], "gmc_"))
	require.NoError(t, err)
	require.NoError(t, registry.WithRegistration(ctx, org, admin, "fresh", next.SessionHash, claim))
	require.True(t, claimed)
	generated := enroll(issue(), "", 200)
	require.True(t, crypto.IsUUID(generated["machine_id"]))
	credential, err := access.tickets.VerifyConnector(strings.TrimPrefix(generated["token"], "gmc_"))
	require.NoError(t, err)
	require.Equal(t, generated["machine_id"], credential.MachineID)
	require.NoError(t, registry.WithRegistration(ctx, org, admin, credential.MachineID, credential.SessionHash, claim))
	expired := issue()
	exec(`UPDATE pairing_tokens SET expires_at=now()-interval '1 second' WHERE secret_hash=$1`, crypto.SHA256HexString(expired))
	enroll(expired, "expired", 401)
	stale := issue()
	exec(`UPDATE users SET auth_generation=auth_generation+1 WHERE id=$1`, admin)
	enroll(stale, "stale", 401)
	post("ws/ticket", 401)
	demoted := issue()
	exec(`UPDATE users SET role='member' WHERE id=$1`, admin)
	enroll(demoted, "demoted", 401)
}
