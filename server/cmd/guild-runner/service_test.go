package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestRegistrationIsolation(t *testing.T) {
	a, err := serviceFor("https://guild.example.com/", "workstation")
	require.NoError(t, err)
	b, err := serviceFor("https://guild.example.com", "workstation")
	require.NoError(t, err)
	require.Equal(t, a, b)
	for _, pair := range [][2]string{{"https://guild.example.org", "workstation"}, {"https://guild.example.com", "machine"}} {
		c, err := serviceFor(pair[0], pair[1])
		require.NoError(t, err)
		require.NotEqual(t, a.dir, c.dir)
	}
	_, err = serviceFor("https://guild.example.com", "../escape")
	require.Error(t, err)
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, writePrivate(path, strings.NewReader("test"), 0600))
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), st.Mode().Perm())
}

func TestConnectorSessionScope(t *testing.T) {
	t.Setenv("GUILD_SKILLS_ROOT", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pool, _ := testutil.NewTestDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, logger))
	bus, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, bus))
	nh := db.NewNotifyHub(ctx, bus, logger)
	t.Cleanup(nh.Close)
	app := httpapi.NewApp(&config.Config{DevMode: true, OrgName: "Example Org", JWTSecret: "connector-test"}, httpapi.BuildInfo{}, pool, s3.NewMemoryStore(), make([]byte, 32), logger, httpapi.WithBus(bus), httpapi.WithNotifyHub(nh))
	t.Cleanup(func() { app.Close(context.Background()) })
	require.NoError(t, app.Start(ctx))
	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)
	org, user := crypto.UUIDv7(), crypto.UUIDv7()
	_, err := pool.Exec(ctx, "INSERT INTO orgs(id,name) VALUES($1,'Example Org')", org)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member')`, user, org)
	require.NoError(t, err)
	t.Run("Team enrollment and live status", func(t *testing.T) {
		admin := crypto.UUIDv7()
		_, err := pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'bob@example.com','fixture','admin')`, admin, org)
		require.NoError(t, err)
		code, err := machines.NewStore(pool).CreateTeamEnrollmentToken(ctx, org, admin, "build", nil, false, 60)
		require.NoError(t, err)
		token, id, err := enrollRunner(ctx, srv.Client(), srv.URL, code.Token, "", "WORKSTATION-B", []string{t.TempDir()}, false)
		require.NoError(t, err)
		cfg := runnerConfig{ServerURL: srv.URL, MachineID: id, Token: token, InstanceID: crypto.UUIDv7()}
		require.NoError(t, pushTelemetry(ctx, srv.Client(), cfg, machines.MachineTelemetry{}, nil))
		sup := NewHarnessSupervisor(t.TempDir())
		defer sup.CloseAll()
		teamCtx, stop := context.WithCancel(ctx)
		defer stop()
		go runMachineWSLoop(teamCtx, srv.Client(), cfg, sup)
		require.Eventually(t, func() bool { return app.LiveHub.MachineOnline(id) }, 5*time.Second, 20*time.Millisecond)
		_, err = app.LiveHub.MachineRequestForUser(ctx, id, org, admin, "skills.sync_v1", nil, time.Second)
		require.ErrorIs(t, err, hub.ErrForeignOwner)
		bearer, err := app.Auth.Store().CreateSessionForCredential(ctx, admin, 0)
		require.NoError(t, err)
		req, err := http.NewRequest("GET", srv.URL+"/api/v1/machines/"+id+"/connector", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, 200, resp.StatusCode)
	})
	session, err := app.Auth.Store().CreateSessionForCredential(ctx, user, 0)
	require.NoError(t, err)
	cfg := runnerConfig{MachineID: crypto.UUIDv7(), ServerURL: srv.URL, Personal: true, Token: session, InstanceID: crypto.UUIDv7()}
	require.NoError(t, exchangeCredential(&cfg))
	require.NotEqual(t, session, cfg.Token)
	for path, status := range map[string]int{"/machines": 401, "/skills/sync-payload": 200} {
		req, err := http.NewRequest("GET", srv.URL+"/api/v1"+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, status, resp.StatusCode, path)
	}
	ticket, err := mintWSTicket(ctx, srv.Client(), srv.URL, cfg.Token)
	require.NoError(t, err)
	bad := cfg
	bad.MachineID = "other"
	endpoint, err := buildWSURL(bad, ticket)
	require.NoError(t, err)
	_, resp, err := websocket.DefaultDialer.Dial(endpoint, nil)
	require.Error(t, err)
	require.Equal(t, 403, resp.StatusCode)
	resp.Body.Close()
	if runner := os.Getenv("GUILD_TEST_INSTALLED_RUNNER"); runner != "" {
		invoke := func(action string) {
			cmd := exec.Command(runner, action)
			data, _ := json.Marshal(registration{Server: srv.URL, ID: cfg.MachineID, Token: session, Label: "WORKSTATION-A"})
			cmd.Stdin = bytes.NewReader(data)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
		}
		defer invoke("detach")
		invoke("attach")
		invoke("attach")
		svc, err := serviceFor(srv.URL, cfg.MachineID)
		require.NoError(t, err)
		data, err := os.ReadFile(svc.config)
		require.NoError(t, err)
		require.False(t, bytes.Contains(data, []byte(session)))
	} else {
		sup := NewHarnessSupervisor(t.TempDir())
		defer sup.CloseAll()
		go runMachineWSLoop(ctx, srv.Client(), cfg, sup)
	}
	require.Eventually(t, func() bool { return app.LiveHub.MachineOnline(cfg.MachineID) }, 5*time.Second, 20*time.Millisecond)
	raw, err := app.LiveHub.MachineRequestForUser(ctx, cfg.MachineID, org, user, "connector.status", nil, 3*time.Second)
	require.NoError(t, err)
	var status updateStatus
	require.NoError(t, json.Unmarshal(raw, &status))
	require.NotEmpty(t, status.Installed)
	require.NoError(t, app.Auth.Store().RevokeSession(ctx, session))
	_, err = mintWSTicket(ctx, srv.Client(), srv.URL, cfg.Token)
	require.Error(t, err)
}

func TestForegroundRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	cfg := runnerConfig{ServerURL: "https://guild.example.com", MachineID: "machine", Personal: true, Token: "member-token", DefaultWorkdir: t.TempDir()}
	require.Error(t, saveRunnerCredentials(path, cfg))
	require.NoFileExists(t, path)
	cfg.Token = "gmc_test"
	require.NoError(t, saveRunnerCredentials(path, cfg))
	var resumed runnerConfig
	require.NoError(t, restoreRunnerCredentials(path, &resumed))
	require.Equal(t, cfg, resumed)
	for _, other := range []runnerConfig{{ServerURL: "https://other.example.com"}, {MachineID: "other"}, {WorktreeRoots: []string{t.TempDir()}}} {
		require.Error(t, restoreRunnerCredentials(path, &other))
		require.Empty(t, other.Token)
	}
	cfg.Personal = false
	cfg.WorktreeRoots = []string{cfg.DefaultWorkdir}
	require.NoError(t, saveRunnerCredentials(path, cfg))
	resumed = runnerConfig{}
	require.NoError(t, restoreRunnerCredentials(path, &resumed))
	require.Equal(t, cfg, resumed)
}
