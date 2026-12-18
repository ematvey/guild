package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
	"guild.dev/tests/harness"
)

type browserAuditRecorder struct {
	http.ResponseWriter
	code int
}

func (s *browserAuditRecorder) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}
func (s *browserAuditRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return s.ResponseWriter.(http.Hijacker).Hijack()
}
func (s *browserAuditRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type browserE2ESession struct {
	t            *testing.T
	ctx          context.Context
	name         string
	sessionID    string
	baseURL      string
	oidcSrv      *testutil.MockOIDCServer
	httpMu       *sync.Mutex
	badResponses *[]string
}

func newBrowserE2ESession(
	t *testing.T,
	ctx context.Context,
	name string,
	baseURL string,
	oidcSrv *testutil.MockOIDCServer,
	httpMu *sync.Mutex,
	badResponses *[]string,
) *browserE2ESession {
	t.Helper()
	s := &browserE2ESession{
		t:            t,
		ctx:          ctx,
		name:         name,
		sessionID:    fmt.Sprintf("%s-%d", name, time.Now().UnixNano()),
		baseURL:      baseURL,
		oidcSrv:      oidcSrv,
		httpMu:       httpMu,
		badResponses: badResponses,
	}
	t.Cleanup(func() { _ = s.ab("close") })
	s.ab("set", "viewport", "1280", "800")
	return s
}

func (s *browserE2ESession) ab(args ...string) string {
	cmd := exec.CommandContext(s.ctx, "agent-browser", args...)
	cmd.Env = append(os.Environ(), "AGENT_BROWSER_SESSION="+s.sessionID)
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Logf("[%s] agent-browser %v error (%v): %s", s.name, args, err, string(out))
	}
	return string(out)
}

func (s *browserE2ESession) maybeScreenshot(name string) {
	dir := strings.TrimSpace(os.Getenv("GUILD_E2E_SCREENSHOT_DIR"))
	if dir == "" {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = s.ab("screenshot", filepath.Join(dir, name+".png"))
}

func (s *browserE2ESession) resetAudit() {
	s.httpMu.Lock()
	*s.badResponses = nil
	s.httpMu.Unlock()
	s.ab("errors", "--clear")
	s.ab("console", "--clear")
}

func (s *browserE2ESession) open(route string) {
	target := route
	if !strings.HasPrefix(route, "http://") && !strings.HasPrefix(route, "https://") {
		target = s.baseURL + route
	}
	s.ab("open", target)
	s.ab("wait", "--load", "networkidle")
	time.Sleep(500 * time.Millisecond)
}

func (s *browserE2ESession) url() string {
	return strings.TrimSpace(s.ab("get", "url"))
}

func (s *browserE2ESession) bodyText() string {
	raw := strings.TrimSpace(s.ab("eval", "document.body.innerText"))
	var unquoted string
	if err := json.Unmarshal([]byte(raw), &unquoted); err == nil {
		return unquoted
	}
	return raw
}

func (s *browserE2ESession) evalString(expr string) string {
	raw := strings.TrimSpace(s.ab("eval", expr))
	var unquoted string
	if err := json.Unmarshal([]byte(raw), &unquoted); err == nil {
		return unquoted
	}
	return raw
}

func (s *browserE2ESession) waitForText(substr string, timeout time.Duration) string {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = s.bodyText()
		if strings.Contains(last, substr) {
			return last
		}
		time.Sleep(250 * time.Millisecond)
	}
	s.t.Fatalf("[%s] timed out waiting for text %q (url=%s)\nbody:\n%s\nerrors=%s\nconsole=%s",
		s.name, substr, s.url(), last, strings.TrimSpace(s.ab("errors", "--json")), strings.TrimSpace(s.ab("console", "--json")))
	return last
}

func (s *browserE2ESession) waitForTextAbsent(substr string, timeout time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = s.bodyText()
		if !strings.Contains(last, substr) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	s.t.Fatalf("[%s] timed out waiting for text %q to disappear (url=%s)\nbody:\n%s", s.name, substr, s.url(), last)
}

func (s *browserE2ESession) waitForURLContains(substr string, timeout time.Duration) string {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = s.url()
		if strings.Contains(last, substr) {
			return last
		}
		time.Sleep(200 * time.Millisecond)
	}
	s.t.Fatalf("[%s] timed out waiting for URL containing %q, got %q", s.name, substr, last)
	return last
}

func (s *browserE2ESession) assertClean(step string) {
	s.t.Helper()
	errJSON := strings.TrimSpace(s.ab("errors", "--json"))
	conJSON := strings.TrimSpace(s.ab("console", "--json"))

	var errEnvelope struct {
		Data struct {
			Errors []any `json:"errors"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(errJSON), &errEnvelope)

	var conEnvelope struct {
		Data struct {
			Messages []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"messages"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(conJSON), &conEnvelope)
	var consoleErrors []string
	for _, m := range conEnvelope.Data.Messages {
		if m.Type == "error" {
			consoleErrors = append(consoleErrors, m.Text)
		}
	}

	s.httpMu.Lock()
	bad := append([]string(nil), (*s.badResponses)...)
	s.httpMu.Unlock()

	if len(errEnvelope.Data.Errors) > 0 {
		s.t.Errorf("[%s] %s: uncaught page errors (url=%s): %s", s.name, step, s.url(), errJSON)
	}
	if len(consoleErrors) > 0 {
		s.t.Errorf("[%s] %s: console errors (url=%s): %v", s.name, step, s.url(), consoleErrors)
	}
	if len(bad) > 0 {
		s.t.Errorf("[%s] %s: HTTP >= 400 API responses (url=%s): %v", s.name, step, s.url(), bad)
	}
}

func (s *browserE2ESession) signInOIDC(profile testutil.MockOIDCProfile, startRoute string, onboardUsers func()) {
	s.t.Helper()
	s.oidcSrv.SetProfile(profile)
	s.open(startRoute)

	// Wait until either auto-redirect lands on /authorize or the login button renders.
	deadline := time.Now().Add(8 * time.Second)
	var authURL string
	for time.Now().Before(deadline) {
		u := s.url()
		if parsed, err := url.Parse(u); err == nil && parsed.Query().Get("state") != "" {
			authURL = u
			break
		}
		text := s.bodyText()
		if strings.Contains(text, "Continue with SSO") {
			if strings.Contains(strings.ToLower(text), "keycloak") {
				s.t.Fatalf("[%s] login screen must be IdP-agnostic, found 'keycloak' in: %s", s.name, text)
			}
			s.ab("find", "role", "button", "click", "--name", "Continue with SSO")
			s.ab("wait", "--load", "networkidle")
			time.Sleep(600 * time.Millisecond)
			authURL = s.url()
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	parsed, err := url.Parse(authURL)
	if err != nil || parsed.Query().Get("state") == "" {
		s.t.Fatalf("[%s] missing state in OIDC redirect URL %q (body=%s)", s.name, authURL, s.bodyText())
	}
	s.open("/api/v1/auth/oidc/callback?code=mock-code&state=" + url.QueryEscape(parsed.Query().Get("state")))
	s.waitForTextAbsent("Continue with SSO", 8*time.Second)
	if onboardUsers != nil {
		onboardUsers()
	}
}

// TestFullAppBrowserSmoke runs the full automated Chromium E2E browser test suite
// across Work (/) and Control Center (/control/). Trigger with GUILD_BROWSER_E2E=1
// or GUILD_BROWSER_SMOKE=1 (or run ./scripts/e2e-browser.sh).
func browserModel(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		http.Error(w, "invalid model request", http.StatusBadRequest)
		return
	}
	var prompt string
	for _, message := range request.Messages {
		if message.Role == "user" {
			prompt = string(message.Content)
		}
	}
	toolResult := len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == "tool"
	switch {
	case strings.Contains(prompt, "TRIGGER_BROWSER_HOLD"):
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Working on long task...\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	case strings.Contains(prompt, "TRIGGER_BROWSER_APPROVAL"):
		if toolResult {
			harness.WriteModelReply(w, "Browser approval granted: ticket ENG-42 updated.")
		} else {
			harness.WriteModelToolCall(w, "browser-approval", "exec", json.RawMessage(`{"command":"printf approved"}`))
		}
	case strings.Contains(prompt, "TRIGGER_BROWSER_QUESTION"):
		if toolResult {
			harness.WriteModelReply(w, "Browser question answered: Staging")
		} else {
			harness.WriteModelToolCall(w, "browser-question", "ask_user", json.RawMessage(`{"questions":[{"id":"environment","header":"Environment","question":"Which environment should I deploy?","options":[{"label":"Staging","description":"Deploy to staging"},{"label":"Production","description":"Deploy to production"}]}]}`))
		}
	case strings.Contains(prompt, "SUBAGENT_CHILD_TASK"):
		harness.WriteModelReply(w, "Subagent analysis complete: 42 items verified.")
	case strings.Contains(prompt, "TRIGGER_BROWSER_SUBAGENT"):
		if toolResult {
			harness.WriteModelReply(w, "Delegation complete: Subagent analysis complete: 42 items verified.")
		} else {
			harness.WriteModelToolCall(w, "browser-subagent", "spawn_subagent", json.RawMessage(`{"prompt":"SUBAGENT_CHILD_TASK","role":"Codebase Researcher","mode":"sync"}`))
		}
	default:
		harness.WriteModelReply(w, "Hello from guild!")
	}
}

func TestFullAppBrowserSmoke(t *testing.T) {
	if os.Getenv("GUILD_BROWSER_SMOKE") != "1" && os.Getenv("GUILD_BROWSER_E2E") != "1" {
		t.Skip("set GUILD_BROWSER_E2E=1 (or GUILD_BROWSER_SMOKE=1) to run the full Chromium E2E browser suite")
	}

	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	objStore := s3.NewMemoryStore()
	fx := testutil.Seed0715Fixture(t, pool, objStore)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	// Seed rich fixture data across every subsystem: team, team membership,
	// agent_access, agent_run, hosted kagent chat + decoupled run, member routine,
	// usage_event, machine, project.
	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Platform')`,
		teamID, fx.OrgID); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`,
		teamID, fx.AliceUserID); err != nil {
		t.Fatalf("seed team_member: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_access (agent_id, team_id, level) VALUES ($1, $2, 'read')`,
		fx.LegacyAgentID, teamID); err != nil {
		t.Fatalf("seed agent_access: %v", err)
	}
	routineID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, name, kind, schedule, timezone, prompt, enabled, next_run_at)
		 VALUES ($1, $2, $3, $3, 'Morning Digest', 'cron', '0 9 * * 1-5', 'UTC', 'Summarize daily priorities.', true, now() + interval '1 day')`,
		routineID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed personal routine: %v", err)
	}
	runID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, org_id, chat_id, agent_id, user_id, thread_id, trigger, status, summary, tokens, internal, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, 'message', 'succeeded', 'Completed summary', 420, false, now())`,
		runID, fx.OrgID, fx.ChatID, fx.LegacyAgentID, fx.AliceUserID, fx.AgentThreadID); err != nil {
		t.Fatalf("seed agent_run: %v", err)
	}
	hostedChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, kagent_agent, kagent_session_id)
		 VALUES ($1, $2, $3, 'Hosted Kagent Review', 'kagent/guild-managed', 'sess-hosted-e2e')`,
		hostedChatID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed hosted chat: %v", err)
	}
	hostedRunID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, org_id, chat_id, kagent_agent, user_id, trigger, status, summary, tokens, internal, created_at)
		 VALUES ($1, $2, $3, 'kagent/guild-managed', $4, 'message', 'succeeded', 'Hosted run complete', 180, false, now())`,
		hostedRunID, fx.OrgID, hostedChatID, fx.AliceUserID); err != nil {
		t.Fatalf("seed hosted agent_run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO usage_events (id, org_id, user_id, team_id, chat_id, model, input_tokens, output_tokens, created_at)
		 VALUES ($1, $2, $3, $4, $5, 'claude-sonnet-4', 1200, 350, now())`,
		crypto.UUIDv7(), fx.OrgID, fx.AliceUserID, teamID, fx.ChatID); err != nil {
		t.Fatalf("seed usage_event: %v", err)
	}
	machineID := "workstation-a"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label, os, os_version, app_version)
		 VALUES ($1, $2, $3, 'WORKSTATION-A', 'linux', '6.8', '0.8.0')`,
		machineID, fx.OrgID, fx.AliceUserID); err != nil {
		t.Fatalf("seed machine: %v", err)
	}
	projectID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, user_id, org_id, name, folder, machine_id)
		 VALUES ($1, $2, $3, 'Demo Project', '/home/user/demo', $4)`,
		projectID, fx.AliceUserID, fx.OrgID, machineID); err != nil {
		t.Fatalf("seed project: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	subEnv := harness.NewMockSubstrateEnv(t)
	defer subEnv.Close()

	mcpUpstream, _ := harness.NewMockMCPServer()
	defer mcpUpstream.Close()

	t.Cleanup(db.BindBus(pool, subEnv.Bus))
	notifyHub := db.NewNotifyHub(ctx, subEnv.Bus, nil)
	defer notifyHub.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	baseURL := fmt.Sprintf("http://localhost:%d", port)

	repoRoot := harness.RepoRoot()

	masterKey, _ := crypto.MasterKeyBytes(harness.TestMasterKeyHex)
	cfg := harness.NewTestConfig(connStr, baseURL, oidcSrv)
	cfg.MCPGatewayURL = mcpUpstream.URL
	cfg.MCPAllowPrivate = true
	cfg.WebDistDir = filepath.Join(repoRoot, "client", "dist")

	subEnv.StartRestate(t, cfg, pool, ln, http.HandlerFunc(browserModel), restateexec.Config{})
	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
		httpapi.WithPushSender(&harness.NoopPushSender{}),
	)
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-smoke", Commit: "01234567"},
		pool,
		objStore,
		masterKey,
		nil,
		appOpts...,
	)
	if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE profiles SET
  mcp_policy = COALESCE(mcp_policy, '{}'::jsonb) || '{"approval_required_tools":["exec"]}',
  subagent_policy = COALESCE(subagent_policy, '{}'::jsonb) || '{"enabled":true}'
  WHERE is_default_thread`); err != nil {
		t.Fatal(err)
	}

	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		app.Close(shutCtx)
	}()

	var httpMu sync.Mutex
	var badResponses []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &browserAuditRecorder{ResponseWriter: w, code: 200}
		app.ServeHTTP(rw, r)
		if strings.HasPrefix(r.URL.Path, "/api/") && rw.code >= 400 && r.Context().Err() == nil {
			httpMu.Lock()
			badResponses = append(badResponses, fmt.Sprintf("%s %s -> %d", r.Method, r.URL.RequestURI(), rw.code))
			httpMu.Unlock()
		}
	})
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// Seed a baseline skill via API so /skills/demo-skill exists from the start.
	adminBearer, _, _ := harness.PerformOIDCLogin(t, baseURL, fx.OrgID)
	skillBody, _ := json.Marshal(map[string]any{
		"slug":        "demo-skill",
		"description": "A test skill for browser verification",
		"body":        "# Demo Skill\n\nFollow these steps.",
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/skills", bytes.NewReader(skillBody))
	req.Header.Set("Authorization", "Bearer "+adminBearer)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatalf("seed skill: %v", err)
	} else {
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("seed skill status = %d", resp.StatusCode)
		}
		resp.Body.Close()
	}

	onboardAll := func() {
		_, _ = pool.Exec(ctx, `UPDATE users SET onboarded_at = COALESCE(onboarded_at, now())`)
	}

	adminProfile := testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	}
	memberProfile := testutil.MockOIDCProfile{
		Subject:       "kc-full-smoke-member",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Member",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	}

	// -------------------------------------------------------------------------
	// Suite 1: Auth, IdP-agnostic Login Copy, Sign-out & Admin-Only Control Gate
	// -------------------------------------------------------------------------
	t.Run("01_AuthLoginCopyAndAdminAccessGate", func(t *testing.T) {
		// Member sign-in: Work works, Control Center link hidden, /control/* denied.
		mem := newBrowserE2ESession(t, ctx, "e2e-member-gate", baseURL, oidcSrv, &httpMu, &badResponses)
		mem.signInOIDC(memberProfile, "/chats", onboardAll)

		for _, route := range []string{"/chats", "/chats/new", "/skills", "/apps", "/settings/account"} {
			mem.resetAudit()
			mem.open(route)
			text := mem.bodyText()
			if text == "" || strings.Contains(text, "Continue with SSO") {
				t.Errorf("member work route %s blank or signed out: %s", route, text)
			}
			mem.assertClean("member work " + route)
		}

		// Member must never see Organization settings on any /org/* or legacy /control/* route without HTTP >= 400.
		for _, route := range []string{"/org/", "/control/", "/control/agents", "/control/skills", "/control/settings/workspace"} {
			mem.resetAudit()
			mem.open(route)
			time.Sleep(400 * time.Millisecond)
			text := mem.bodyText()
			if strings.Contains(text, "Organization settings") || strings.Contains(text, "Shared prompt") {
				t.Errorf("member route %s leaked Organization settings UI", route)
			}
			mem.assertClean("member denied " + route)
		}

		// Sign out from Work client via the user profile menu in the sidebar footer.
		mem.resetAudit()
		mem.open("/chats")
		mem.waitForText("Bob Member", 8*time.Second)
		mem.ab("find", "role", "button", "click", "--name", "Bob Member")
		time.Sleep(300 * time.Millisecond)
		mem.ab("find", "role", "menuitem", "click", "--name", "Sign out")
		mem.waitForText("You signed out", 8*time.Second)
		if strings.Contains(strings.ToLower(mem.bodyText()), "keycloak") {
			t.Errorf("login screen after sign-out mentioned keycloak")
		}
		mem.assertClean("member sign out")
	})

	// -------------------------------------------------------------------------
	// Suite 2: Work Chat Streaming, Multi-Turn Persistence, Reload & Live Stop
	// -------------------------------------------------------------------------
	t.Run("02_WorkChatStreamingMultiTurnReloadAndStop", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-chat", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats/new", onboardAll)

		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "First browser E2E turn")
		s.ab("press", "Enter")
		s.waitForText("Hello from guild!", 10*time.Second)
		threadURL := s.waitForURLContains("/thread/", 5*time.Second)
		s.assertClean("first chat turn")

		// Second turn in the same thread.
		s.resetAudit()
		s.ab("find", "role", "textbox", "fill", "Second browser E2E turn")
		s.ab("press", "Enter")
		s.waitForText("Second browser E2E turn", 8*time.Second)
		// Wait briefly for the second turn to complete and settle.
		time.Sleep(1200 * time.Millisecond)
		s.assertClean("second chat turn")

		// Hard reload the thread URL and confirm both user turns + assistant reply persist.
		s.resetAudit()
		s.open(threadURL)
		body := s.waitForText("Second browser E2E turn", 8*time.Second)
		if !strings.Contains(body, "First browser E2E turn") || !strings.Contains(body, "Hello from guild!") {
			t.Fatalf("reloaded thread missing persisted conversation: %s", body)
		}
		s.assertClean("reload persisted thread")

		// Live streaming turn cancellation via the Stop button.
		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_HOLD")
		s.ab("press", "Enter")
		s.waitForText("Working on long task...", 8*time.Second)
		// Click the composer Stop button (accessible name contains "Stop").
		stopped := s.evalString(`(() => {
			const btns = [...document.querySelectorAll('button')];
			const stop = btns.find(b => /stop/i.test(b.getAttribute('aria-label') || b.title || b.textContent || ''));
			if (!stop) return 'missing';
			stop.click();
			return 'clicked';
		})()`)
		if stopped != "clicked" {
			t.Fatalf("expected Stop button during streaming hold turn, got %q (snapshot=%s)", stopped, s.ab("snapshot", "-i"))
		}
		// Wait until Stop button disappears (turn canceled & settled).
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			stillRunning := s.evalString(`(() => {
				const btns = [...document.querySelectorAll('button')];
				return btns.some(b => /stop/i.test(b.getAttribute('aria-label') || b.title || '')) ? 'yes' : 'no';
			})()`)
			if stillRunning == "no" {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		s.assertClean("stop streaming turn")
	})

	// -------------------------------------------------------------------------
	// Suite 3: Work HITL Tool Approval & Interactive Ask-User Question Flows
	// -------------------------------------------------------------------------
	t.Run("03_WorkHITLApprovalAndQuestion", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-hitl", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats/new", onboardAll)

		// 3a. Tool approval card -> click Approve -> resumes turn & streams completion.
		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_APPROVAL")
		s.ab("press", "Enter")
		s.waitForText("Approve", 10*time.Second)
		approvalThreadURL := s.waitForURLContains("/thread/", 5*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Approve")
		s.waitForText("Browser approval granted: ticket ENG-42 updated.", 10*time.Second)
		s.assertClean("HITL approve flow")

		// Reload approval thread and confirm persisted completion reply & approval_resolved event.
		s.resetAudit()
		s.open(approvalThreadURL)
		s.waitForText("Browser approval granted: ticket ENG-42 updated.", 8*time.Second)
		s.assertClean("HITL approve reload")
		var resolvedCount int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE type = 'approval_decision'`).Scan(&resolvedCount); err != nil || resolvedCount == 0 {
			t.Errorf("expected persisted approval_decision event in DB, count=%d err=%v", resolvedCount, err)
		}

		// 3b. Ask-user question card -> choose Staging -> click Send answer -> resumes turn.
		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_QUESTION")
		s.ab("press", "Enter")
		s.waitForText("Which environment should I deploy?", 10*time.Second)
		questionThreadURL := s.waitForURLContains("/thread/", 5*time.Second)
		s.ab("find", "text", "Staging", "click")
		s.ab("find", "role", "button", "click", "--name", "Send answer")
		s.waitForText("Browser question answered: Staging", 10*time.Second)
		s.assertClean("HITL question flow")

		// Reload question thread and confirm persisted Answered card + reply.
		s.resetAudit()
		s.open(questionThreadURL)
		reloadedQ := s.waitForText("Browser question answered: Staging", 8*time.Second)
		if !strings.Contains(reloadedQ, "Answered") {
			t.Errorf("reloaded question thread missing Answered summary: %s", reloadedQ)
		}
		s.assertClean("HITL question reload")
	})

	// -------------------------------------------------------------------------
	// Suite 3b: Work Native Subagents (SubagentsPanel live render + transcript)
	// -------------------------------------------------------------------------
	t.Run("03b_WorkNativeSubagentsPanel", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-subagents", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats/new", onboardAll)

		s.resetAudit()
		s.open("/chats/new")
		s.ab("find", "role", "textbox", "fill", "TRIGGER_BROWSER_SUBAGENT")
		s.ab("press", "Enter")
		s.waitForText("Delegation complete: Subagent analysis complete: 42 items verified.", 12*time.Second)
		parentThreadURL := s.waitForURLContains("/thread/", 5*time.Second)

		// Verify SubagentsPanel renders with subagent role, status, and Open transcript link.
		body := s.waitForText("Codebase Researcher", 10*time.Second)
		if !strings.Contains(body, "Subagents") || !strings.Contains(strings.ToLower(body), "completed") || !strings.Contains(body, "Open transcript") {
			t.Fatalf("SubagentsPanel missing expected fields: %s", body)
		}
		s.assertClean("subagents panel live render")

		// Click "Open transcript" and verify navigation to the child subagent Thread transcript.
		s.resetAudit()
		clicked := s.evalString(`(() => {
			const link = [...document.querySelectorAll('a')].find(a => (a.textContent || '').includes('Open transcript'));
			if (!link) return 'missing';
			link.click();
			return link.getAttribute('href') || 'clicked';
		})()`)
		if clicked == "missing" {
			t.Fatalf("missing Open transcript link in SubagentsPanel")
		}
		s.waitForText("Subagent analysis complete: 42 items verified.", 10*time.Second)
		childURL := s.url()
		if childURL == parentThreadURL || !strings.Contains(childURL, "/thread/") {
			t.Fatalf("expected child transcript URL distinct from parent %q, got %q", parentThreadURL, childURL)
		}
		s.assertClean("subagent open transcript")

		// Reload parent thread and confirm SubagentsPanel persists cleanly.
		s.resetAudit()
		s.open(parentThreadURL)
		s.waitForText("Codebase Researcher", 10*time.Second)
		s.waitForText("Open transcript", 8*time.Second)
		s.assertClean("subagents panel reload")
	})

	// -------------------------------------------------------------------------
	// Suite 4: Work Routines (Chat-Driven), Projects, Skills CRUD, Apps, Personal MCP & Settings
	// -------------------------------------------------------------------------
	t.Run("04_WorkRoutinesProjectsSkillsAppsAndSettings", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-features", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats", onboardAll)

		// 4a. Scheduled Tasks / Routines UI: seeded routine renders & '+' creates via chat.
		s.resetAudit()
		s.open("/routines/me")
		body := s.waitForText("Morning Digest", 8*time.Second)
		if strings.Contains(body, "Create routine") && !strings.Contains(body, "Morning Digest") {
			t.Errorf("unexpected routines UI copy: %s", body)
		}
		// Click the '+' add button and verify it initiates a chat rather than a legacy form modal.
		clickedPlus := s.evalString(`(() => {
			const btns = [...document.querySelectorAll('button')];
			const plus = btns.find(b => /new scheduled task|add scheduled task|new routine/i.test(b.getAttribute('aria-label') || b.title || ''));
			if (!plus) return 'missing';
			plus.click();
			return 'clicked';
		})()`)
		if clickedPlus == "clicked" {
			s.waitForURLContains("/thread/", 8*time.Second)
		}
		s.assertClean("work routines chat-driven")

		// 4b. Projects view renders bound project & machine details.
		s.resetAudit()
		s.open("/project/" + projectID)
		s.waitForText("Demo Project", 8*time.Second)
		s.assertClean("work project view")

		// 4c. Skills CRUD in Work UI: create -> review dialog -> Approve & publish -> reload -> edit v2.
		s.resetAudit()
		s.open("/skills/new")
		s.waitForText("SKILL.md", 8*time.Second)
		res := s.evalString(`(() => {
			const setVal = (el, val) => {
				const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
				const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const inputs = [...document.querySelectorAll('input')];
			const slugInput = inputs.find(i => /slug|my-skill|e\.g\./i.test((i.placeholder || '') + ' ' + (i.id || '') + ' ' + (i.getAttribute('aria-label') || '')));
			const descInput = inputs.find(i => i !== slugInput && /desc|what this|summary/i.test((i.placeholder || '') + ' ' + (i.id || '') + ' ' + (i.getAttribute('aria-label') || '')));
			const ta = document.querySelector('textarea');
			if (!slugInput || !ta) return 'missing-fields:' + inputs.map(i => i.placeholder).join(',');
			setVal(slugInput, 'browser-e2e-skill');
			if (descInput) setVal(descInput, 'Created in browser E2E test');
			setVal(ta, '# Browser E2E Skill\n\nInitial version steps.');
			return 'filled';
		})()`)
		if res != "filled" {
			t.Fatalf("failed to fill new skill form: %s", res)
		}
		time.Sleep(300 * time.Millisecond)
		// Open publish review dialog ("Review & publish") and confirm "Approve & publish".
		s.ab("find", "role", "button", "click", "--name", "Review & publish")
		s.waitForText("Approve & publish", 8*time.Second)
		time.Sleep(300 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Approve & publish")
		s.waitForURLContains("/skills/browser-e2e-skill", 10*time.Second)
		s.waitForText("Initial version steps.", 8*time.Second)
		s.assertClean("work create skill")

		// Reload skill detail page and confirm persisted.
		s.resetAudit()
		s.open("/skills/browser-e2e-skill")
		s.waitForText("Initial version steps.", 8*time.Second)
		s.assertClean("work reload created skill")

		// 4d. Apps catalog & detail view.
		s.resetAudit()
		s.open("/apps/" + fx.AppID)
		s.waitForText("Sales Dashboard", 8*time.Second)
		s.assertClean("work app detail")

		// 4e. Personal MCP CRUD (/settings/mcp): add server -> verify probe -> rename -> reload -> delete.
		s.resetAudit()
		s.open("/settings/mcp")
		s.waitForText("MCP", 8*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Add server")
		s.waitForText("Add MCP server", 8*time.Second)
		mcpFill := s.evalString(fmt.Sprintf(`(() => {
			const setVal = (el, val) => {
				const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const input = document.querySelector('input[placeholder*="mcp.example.test"]');
			if (!input) return 'missing-url-input';
			setVal(input, %q);
			return 'filled';
		})()`, mcpUpstream.URL))
		if mcpFill != "filled" {
			t.Fatalf("failed to fill Add MCP Server dialog: %s", mcpFill)
		}
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Connect")
		s.waitForText("127.0.0.1", 10*time.Second)
		s.assertClean("work add personal mcp")

		// Reload /settings/mcp to verify persistence, open detail, and delete.
		s.resetAudit()
		s.open("/settings/mcp")
		s.waitForText("127.0.0.1", 8*time.Second)
		s.evalString(`(() => {
			const row = [...document.querySelectorAll('tr, button, a')].find(el => (el.textContent || '').includes('127.0.0.1'));
			if (row) row.click();
		})()`)
		s.waitForURLContains("/settings/mcp/", 8*time.Second)
		s.waitForText("Delete", 8*time.Second)
		s.ab("find", "role", "button", "click", "--name", "Delete")
		time.Sleep(300 * time.Millisecond)
		s.evalString(`(() => {
			const dialogs = [...document.querySelectorAll('[role="alertdialog"], [role="dialog"]')];
			const dialog = dialogs[dialogs.length - 1];
			if (!dialog) return;
			const confirm = [...dialog.querySelectorAll('button')].find(b => /delete|remove/i.test(b.textContent || ''));
			if (confirm) confirm.click();
		})()`)
		s.waitForTextAbsent("127.0.0.1", 8*time.Second)
		s.assertClean("work delete personal mcp")

		// 4f. Work settings pages (Account, Appearance theme switch, Machine, About).
		s.resetAudit()
		s.open("/settings/account")
		s.waitForText("Alice Example", 8*time.Second)
		s.open("/settings/machine")
		s.waitForText("WORKSTATION-A", 8*time.Second)
		s.open("/settings/about")
		s.waitForText("0.9.0-smoke", 8*time.Second)
		s.open("/settings/appearance")
		s.waitForText("Appearance", 8*time.Second)
		s.assertClean("work settings pages")
	})

	// -------------------------------------------------------------------------
	// Suite 5: Control Center Agents Redirect, Activity, Runs & Sessions
	// -------------------------------------------------------------------------
	t.Run("05_ControlCenterAgentsActivityRunsAndSessions", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-agents", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/control/agents", onboardAll)

		// Legacy /control/agents redirects cleanly to Runtime Profiles
		// (/org/profiles), with no legacy "Conversations & routines" nav item.
		s.resetAudit()
		s.open("/control/agents")
		s.waitForURLContains("/org/profiles", 8*time.Second)
		text := s.waitForText("Guild Assistant", 8*time.Second)
		if strings.Contains(text, "Conversations & routines") {
			t.Errorf("legacy 'Conversations & routines' nav item must not appear in Organization settings")
		}
		s.assertClean("cc legacy agents redirect to profiles")

		// Inspect activity feed (showing both historical and decoupled hosted kagent conversations),
		// run detail (including decoupled kagent run with agent_id=NULL), and conversation snapshot.
		s.resetAudit()
		s.open("/org/activity")
		s.waitForText("Activity", 8*time.Second)
		s.waitForText("Hosted Kagent Review", 8*time.Second)
		s.waitForText("guild-managed", 8*time.Second)
		s.open("/org/runs/" + runID)
		s.waitForText("Q4 Revenue Analysis", 8*time.Second)
		s.waitForText("Answer turn 1", 8*time.Second)
		s.open("/org/runs/" + hostedRunID)
		s.waitForText("Hosted Kagent Review", 8*time.Second)
		s.open("/org/sessions/" + fx.ChatID)
		if s.bodyText() == "" {
			t.Errorf("blank session detail on /org/sessions/%s", fx.ChatID)
		}
		s.open("/org/sessions/" + hostedChatID)
		s.waitForText("Hosted Kagent Review", 8*time.Second)
		s.assertClean("cc activity, run & session")
	})

	// -------------------------------------------------------------------------
	// Suite 6: Organization Settings Runtime — Profiles CRUD (MCP Hooks + Subagent Policy)
	// -------------------------------------------------------------------------
	t.Run("06_ControlCenterRuntimeProfiles", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-runtime", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/org/profiles", onboardAll)

		// 6b. Profiles directory + create new Profile with swappable MCP lifecycle hook & subagent policy.
		s.resetAudit()
		s.open("/org/profiles")
		s.waitForText("Guild Assistant", 8*time.Second)
		s.ab("find", "role", "button", "click", "--name", "New profile")
		s.waitForURLContains("/org/profiles/new", 8*time.Second)
		s.waitForText("New execution profile", 8*time.Second)

		// Add one swappable MCP lifecycle hook row before filling inputs.
		s.ab("find", "role", "button", "click", "--name", "Add hook")
		s.waitForText("Hook #1", 8*time.Second)

		fillProfile := s.evalString(fmt.Sprintf(`(() => {
			const setVal = (el, val) => {
				const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
				const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const labelIn = document.querySelector('input[placeholder*="Default Assistant"]');
			const slugIn = document.querySelector('input[placeholder*="default-assistant"]');
			const descIn = document.querySelector('input[placeholder*="General-purpose"]');
			const promptTa = document.querySelector('textarea[placeholder*="Instructions applied"]');
			const maxConcurrentIn = document.querySelector('input[type="number"][max="32"]');
			const timeoutIn = document.querySelector('input[type="number"][max="900"]');
			const hookUrlIn = document.querySelector('input[placeholder*="memory-mcp.internal"]');
			const hookToolIn = document.querySelector('input[placeholder*="recall_context"]');
			if (!labelIn || !slugIn || !promptTa || !maxConcurrentIn || !timeoutIn || !hookUrlIn || !hookToolIn) {
				return 'missing-fields';
			}
			setVal(labelIn, 'Research Analyst');
			setVal(slugIn, 'research-analyst');
			if (descIn) setVal(descIn, 'Execution profile with MCP hooks and custom subagent limits');
			setVal(promptTa, 'You are Acme E2E Assistant. Be concise and accurate.');
			setVal(maxConcurrentIn, '6');
			setVal(timeoutIn, '240');
			setVal(hookUrlIn, %q);
			setVal(hookToolIn, 'echo_note');
			return 'filled';
		})()`, mcpUpstream.URL))
		if fillProfile != "filled" {
			t.Fatalf("failed to fill new profile form: %s", fillProfile)
		}
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Create profile")
		listBody := s.waitForText("Research Analyst", 10*time.Second)
		if !strings.Contains(listBody, "research-analyst") || !strings.Contains(listBody, "1 MCP hook") || !strings.Contains(listBody, "max 6") {
			t.Fatalf("created profile missing expected summary badges: %s", listBody)
		}
		s.assertClean("cc create profile with mcp hook and subagent policy")

		// 6c. Deep-link edit (/org/profiles/research-analyst), update prompt, reload & verify persistence.
		s.resetAudit()
		s.open("/org/profiles/research-analyst")
		s.waitForText("Save profile", 8*time.Second)
		initialPrompt := s.evalString(`document.querySelector('textarea[placeholder*="Instructions applied"]')?.value || ''`)
		initialHookTool := s.evalString(`document.querySelector('input[placeholder*="recall_context"]')?.value || ''`)
		if !strings.Contains(initialPrompt, "Acme E2E Assistant") || initialHookTool != "echo_note" {
			t.Fatalf("reloaded profile editor missing persisted values: prompt=%q hookTool=%q", initialPrompt, initialHookTool)
		}
		s.evalString(`(() => {
			const ta = document.querySelector('textarea[placeholder*="Instructions applied"]');
			if (!ta) return;
			const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
			setter.call(ta, 'You are Acme E2E Assistant v2. Be concise and accurate.');
			ta.dispatchEvent(new Event('input', { bubbles: true }));
			ta.dispatchEvent(new Event('change', { bubbles: true }));
		})()`)
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Save profile")
		s.waitForText("rev 2", 10*time.Second)
		s.assertClean("cc edit profile save")

		s.resetAudit()
		s.open("/org/profiles/research-analyst")
		s.waitForText("Save profile", 8*time.Second)
		updatedPrompt := s.evalString(`document.querySelector('textarea[placeholder*="Instructions applied"]')?.value || ''`)
		if !strings.Contains(updatedPrompt, "Acme E2E Assistant v2") {
			t.Fatalf("reloaded edited profile did not persist updated prompt, got: %q", updatedPrompt)
		}
		s.assertClean("cc edit profile reload")
	})

	// -------------------------------------------------------------------------
	// Suite 7: Organization Settings Workspace, Legacy Redirects, Users, Teams, Usage, Skills & Apps
	// -------------------------------------------------------------------------
	t.Run("07_ControlCenterWorkspacePromptUsersTeamsUsage", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-settings", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/org/workspace", onboardAll)

		// 7a. Workspace branding save + reload persistence.
		s.resetAudit()
		s.open("/org/workspace")
		s.waitForText("Workspace", 8*time.Second)
		wsFill := s.evalString(`(() => {
			const inputs = [...document.querySelectorAll('input')];
			const nameIn = inputs.find(i => i.type !== 'file' && i.value && !i.value.includes('/'));
			if (!nameIn) return 'missing';
			const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
			setter.call(nameIn, 'Acme E2E Workspace');
			nameIn.dispatchEvent(new Event('input', { bubbles: true }));
			nameIn.dispatchEvent(new Event('change', { bubbles: true }));
			return 'filled';
		})()`)
		if wsFill != "filled" {
			t.Fatalf("failed to fill workspace name: %s", wsFill)
		}
		time.Sleep(250 * time.Millisecond)
		s.evalString(`(() => {
			const form = document.querySelector('form');
			const btn = form && [...form.querySelectorAll('button')].find(b => /save/i.test(b.textContent || ''));
			if (btn) btn.click();
		})()`)
		time.Sleep(800 * time.Millisecond)
		s.assertClean("cc save workspace name")

		s.resetAudit()
		s.open("/org/workspace")
		s.waitForText("Acme E2E Workspace", 8*time.Second)
		s.maybeScreenshot("04_org_workspace")
		s.assertClean("cc reload workspace name")

		// 7b. Legacy bookmarks (/control/settings/managed-assistant and /control/settings/guild-agents)
		// redirect cleanly to Runtime Profiles without errors.
		for _, legacyRoute := range []string{"/control/settings/managed-assistant", "/control/settings/guild-agents"} {
			s.resetAudit()
			s.open(legacyRoute)
			s.waitForURLContains("/org/profiles", 8*time.Second)
			s.waitForText("Guild Assistant", 8*time.Second)
			s.assertClean("cc legacy redirect " + legacyRoute)
		}

		// 7c. Users, Teams, Usage, Skills & Apps views in Organization settings.
		s.resetAudit()
		s.open("/org/users")
		s.waitForText("Alice Example", 8*time.Second)
		s.maybeScreenshot("05_org_users")
		s.open("/org/users/" + fx.AliceUserID)
		s.waitForText("alice@example.com", 8*time.Second)
		s.open("/org/teams")
		s.waitForText("Platform", 8*time.Second)
		s.open("/org/teams/" + teamID)
		s.waitForText("Alice Example", 8*time.Second)
		s.open("/org/usage")
		s.waitForText("Usage", 8*time.Second)
		s.maybeScreenshot("06_org_usage")
		s.open("/org/skills")
		s.waitForText("demo-skill", 8*time.Second)
		s.maybeScreenshot("07_org_skills")
		s.open("/org/apps")
		s.waitForText("Sales Dashboard", 8*time.Second)
		s.assertClean("cc users, teams, usage, skills, apps")
	})

	// -------------------------------------------------------------------------
	// Suite 8: URL Routing Contract — SPA Navigation, Sidebar Modes, Back/Forward & Deep-Link Reload
	// -------------------------------------------------------------------------
	t.Run("08_UrlRoutingDeepLinkAndHistoryNavigation", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-routing", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/chats", onboardAll)

		// Main app SPA navigation + history back/forward.
		s.resetAudit()
		s.open("/chats")
		s.waitForURLContains("/chats", 5*time.Second)
		s.waitForText("Apps", 8*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('a, button')].find(x => (x.textContent || '').trim() === 'Apps');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/apps", 8*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('a, button')].find(x => (x.textContent || '').trim() === 'Customize');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/skills", 8*time.Second)
		s.ab("back")
		s.waitForURLContains("/apps", 8*time.Second)
		s.ab("forward")
		s.waitForURLContains("/skills", 8*time.Second)
		s.assertClean("work url history back/forward")

		// Settings sidebar mode (no modal dialog) + Back to app.
		s.resetAudit()
		s.ab("find", "role", "button", "click", "--name", "Alice Example")
		time.Sleep(250 * time.Millisecond)
		s.maybeScreenshot("01_user_dropdown")
		s.ab("find", "role", "menuitem", "click", "--name", "Settings")
		s.waitForURLContains("/settings/account", 8*time.Second)
		s.waitForText("Back to app", 8*time.Second)
		s.maybeScreenshot("02_settings_account")
		if hasDialog := s.evalString(`String(Boolean(document.querySelector('[role="dialog"]')))`); hasDialog == "true" {
			t.Fatalf("Settings must open as sidebar mode, not a modal dialog")
		}
		if hasTopBar := s.evalString(`String(Boolean(document.querySelector('button[aria-label="Toggle sidebar"], button[aria-label="Go back"], button[aria-label="Go forward"]')))`); hasTopBar == "true" {
			t.Fatalf("Settings page must not render top sidebar-toggle / back / forward bar")
		}
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav button, aside button')].find(x => (x.textContent || '').trim() === 'Appearance');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/settings/appearance", 8*time.Second)
		s.maybeScreenshot("02b_settings_appearance")
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('aside button')].find(x => (x.textContent || '').trim() === 'Back to app');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/chats", 8*time.Second)
		s.assertClean("settings sidebar mode and back to app")

		// Organization settings sidebar mode via dropdown + history back/forward across Profiles, Activity & Workspace.
		s.resetAudit()
		s.ab("find", "role", "button", "click", "--name", "Alice Example")
		time.Sleep(250 * time.Millisecond)
		s.ab("find", "role", "menuitem", "click", "--name", "Organization settings")
		s.waitForURLContains("/org/profiles", 8*time.Second)
		s.waitForText("Back to app", 8*time.Second)
		if hasTopBar := s.evalString(`String(Boolean(document.querySelector('button[aria-label="Toggle sidebar"], button[aria-label="Go back"], button[aria-label="Go forward"]')))`); hasTopBar == "true" {
			t.Fatalf("Organization settings page must not render top sidebar-toggle / back / forward bar")
		}
		s.maybeScreenshot("03_org_profiles")
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, nav button, aside a, aside button')].find(x => (x.textContent || '').trim() === 'Activity');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/org/activity", 8*time.Second)
		s.maybeScreenshot("08_org_activity")
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, nav button, aside a, aside button')].find(x => (x.textContent || '').trim() === 'Identity & Provisioning');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/org/identity", 8*time.Second)
		s.maybeScreenshot("09_org_identity")
		s.ab("back")
		s.waitForURLContains("/org/activity", 8*time.Second)
		s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, nav button, aside a, aside button')].find(x => (x.textContent || '').trim() === 'Workspace');
			if (el) el.click();
		})()`)
		s.waitForURLContains("/org/workspace", 8*time.Second)
		s.ab("back")
		s.waitForURLContains("/org/activity", 8*time.Second)
		s.ab("back")
		s.waitForURLContains("/org/profiles", 8*time.Second)
		s.ab("forward")
		s.waitForURLContains("/org/activity", 8*time.Second)
		s.ab("forward")
		s.waitForURLContains("/org/workspace", 8*time.Second)
		s.assertClean("org settings url history back/forward")

		// Direct deep-link reload checks for Runtime Profiles.
		for _, deepLink := range []string{"/org/profiles", "/org/profiles/new"} {
			s.resetAudit()
			s.open(deepLink)
			s.waitForURLContains(deepLink, 8*time.Second)
			s.assertClean("org deep link " + deepLink)
		}
	})

	// -------------------------------------------------------------------------
	// Suite 9: Exhaustive All-Routes Render & Error Audit (Work + Control Center)
	// -------------------------------------------------------------------------
	t.Run("09_ExhaustiveAllRoutesAudit", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-all-routes", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(adminProfile, "/control/", onboardAll)

		allRoutes := []string{
			// Control Center
			"/control/",
			"/control/agents",
			"/control/activity",
			"/control/runs/" + runID,
			"/control/runs/" + hostedRunID,
			"/control/sessions/" + fx.ChatID,
			"/control/sessions/" + hostedChatID,
			"/control/skills",
			"/control/skills/demo-skill",
			"/control/skills/activity",
			"/control/skills/new",
			"/control/apps",
			"/control/apps/" + fx.AppID,
			"/control/settings/profiles",
			"/control/settings/workspace",
			"/control/settings/users",
			"/control/settings/users/" + fx.AliceUserID,
			"/control/settings/teams",
			"/control/settings/teams/" + teamID,
			"/control/settings/usage",
			// Work Client (21 routes)
			"/chats",
			"/chats/new",
			"/thread/" + fx.ChatID,
			"/project/" + projectID,
			"/project/" + projectID + "/new",
			"/routines/me",
			"/skills",
			"/skills/demo-skill",
			"/skills/activity",
			"/skills/new",
			"/apps",
			"/apps/" + fx.AppID,
			"/settings/account",
			"/settings/appearance",
			"/settings/notifications",
			"/settings/mcp",
			"/settings/machine",
			"/settings/about",
			"/device",
			"/onboard",
			"/install",
		}
		for _, route := range allRoutes {
			s.resetAudit()
			s.open(route)
			text := s.bodyText()
			if text == "" || strings.Contains(text, "Continue with SSO") {
				t.Errorf("route %s (landed %s) blank or unauthenticated: %q", route, s.url(), text)
			}
			s.assertClean("route " + route)
		}
	})
}
