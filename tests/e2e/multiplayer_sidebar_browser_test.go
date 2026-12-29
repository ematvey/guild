package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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

type layoutAuditResult struct {
	OK             bool     `json:"ok"`
	Clipped        []string `json:"clipped"`
	Overlaps       []string `json:"overlaps"`
	HeaderMeasures []string `json:"header_measures"`
}

func assertLayoutAudit(t *testing.T, s *browserE2ESession, step string) {
	t.Helper()
	js := `(() => {
		const clipped = [];
		const overlaps = [];
		const headerMeasures = [];

		const isVisible = (el) => {
			if (!el) return false;
			const cs = getComputedStyle(el);
			if (cs.display === 'none' || cs.visibility === 'hidden' || parseFloat(cs.opacity) === 0) return false;
			const r = el.getBoundingClientRect();
			return r.width > 0 && r.height > 0;
		};

		const describe = (el) => {
			const tag = el.tagName.toLowerCase();
			const aria = el.getAttribute('aria-label') || '';
			const txt = (el.innerText || '').replace(/\s+/g, ' ').trim().slice(0, 40);
			return tag + (aria ? '[aria-label="' + aria + '"]' : '') + (txt ? '(' + txt + ')' : '');
		};

		// 1. Check all visible headers, top bars, navs, and close/toggle buttons for top < 0 clipping.
		const topCandidates = document.querySelectorAll(
			'header, nav[aria-label="Workspace sections"], nav[aria-label="Breadcrumb"], nav[aria-label="Channel views"], ' +
			'button[aria-label="Toggle sidebar"], button[aria-label="Close thread"], button[aria-label="Close task"], button[aria-label="Open sidebar"]'
		);
		for (const el of topCandidates) {
			if (!isVisible(el)) continue;
			const r = el.getBoundingClientRect();
			if (r.top < -0.5) {
				clipped.push(describe(el) + ' top=' + r.top.toFixed(1));
			}
		}

		// 2. Check every visible in-flow header / top bar against its next visible element sibling for overlap.
		const headers = new Set(document.querySelectorAll('header'));
		for (const bc of document.querySelectorAll('nav[aria-label="Breadcrumb"]')) {
			// Walk up to the top bar container (direct child of the column flex container).
			let bar = bc.parentElement;
			while (bar && bar.parentElement && !bar.className.includes('h-11') && bar.tagName !== 'HEADER') {
				bar = bar.parentElement;
			}
			if (bar && bar !== document.body) headers.add(bar);
		}

		for (const hdr of headers) {
			if (!isVisible(hdr)) continue;
			const cs = getComputedStyle(hdr);
			if (cs.position === 'absolute' || cs.position === 'fixed') continue;
			const hr = hdr.getBoundingClientRect();
			let next = hdr.nextElementSibling;
			while (next && !isVisible(next)) {
				next = next.nextElementSibling;
			}
			if (!next) continue;
			const ncs = getComputedStyle(next);
			if (ncs.position === 'absolute' || ncs.position === 'fixed') continue;
			const nr = next.getBoundingClientRect();
			headerMeasures.push(describe(hdr) + ' bottom=' + hr.bottom.toFixed(1) + ' -> next ' + describe(next) + ' top=' + nr.top.toFixed(1));
			if (hr.bottom > nr.top + 0.5) {
				overlaps.push(describe(hdr) + ' bottom=' + hr.bottom.toFixed(1) + ' > ' + describe(next) + ' top=' + nr.top.toFixed(1));
			}
		}

		return JSON.stringify({
			ok: clipped.length === 0 && overlaps.length === 0,
			clipped,
			overlaps,
			header_measures: headerMeasures,
		});
	})()`

	raw := s.evalString(js)
	var res layoutAuditResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Errorf("[%s] %s: failed to parse layout audit JSON (%v): %s", s.name, step, err, raw)
		return
	}
	t.Logf("[audit %s] headers=%v clipped=%v overlaps=%v", step, res.HeaderMeasures, res.Clipped, res.Overlaps)
	if len(res.Clipped) > 0 {
		t.Errorf("[%s] %s: elements clipped at top < 0: %v", s.name, step, res.Clipped)
	}
	if len(res.Overlaps) > 0 {
		t.Errorf("[%s] %s: header overlaps next sibling: %v", s.name, step, res.Overlaps)
	}
}

func apiPostJSON(t *testing.T, baseURL, bearer, path string, payload any) map[string]any {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("new request %s: %v", path, err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("POST %s status=%d body=%s", path, resp.StatusCode, string(body))
	}
	var out map[string]any
	if len(bytes.TrimSpace(body)) > 0 {
		_ = json.Unmarshal(body, &out)
	}
	return out
}

func TestMultiplayerSidebarAndTasksBrowserAudit(t *testing.T) {
	if os.Getenv("GUILD_BROWSER_SMOKE") != "1" && os.Getenv("GUILD_BROWSER_E2E") != "1" {
		t.Skip("set GUILD_BROWSER_E2E=1 (or GUILD_BROWSER_SMOKE=1) to run the browser audit")
	}

	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	objStore := s3.NewMemoryStore()
	fx := testutil.Seed0715Fixture(t, pool, objStore)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-audit-alice",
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
		httpapi.BuildInfo{Version: "0.9.0-audit", Commit: "01234567"},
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

	// Seed real data via the real HTTP API as Alice.
	adminBearer, _, _ := harness.PerformOIDCLogin(t, baseURL, fx.OrgID)

	projResp := apiPostJSON(t, baseURL, adminBearer, "/api/v1/projects", map[string]any{
		"name": "Guild Core",
	})
	projectID, _ := projResp["id"].(string)
	if projectID == "" {
		t.Fatalf("expected project id, got %v", projResp)
	}

	chanResp := apiPostJSON(t, baseURL, adminBearer, "/api/v1/channels", map[string]any{
		"name":  "engineering",
		"topic": "Core systems and latency",
	})
	channelID, _ := chanResp["id"].(string)
	if channelID == "" {
		t.Fatalf("expected channel id, got %v", chanResp)
	}

	msgResp := apiPostJSON(t, baseURL, adminBearer, "/api/v1/channels/"+channelID+"/messages", map[string]any{
		"body": "@default please check latency",
	})
	parentMsgID, _ := msgResp["id"].(string)
	if parentMsgID == "" {
		t.Fatalf("expected parent message id, got %v", msgResp)
	}

	_ = apiPostJSON(t, baseURL, adminBearer, "/api/v1/channels/"+channelID+"/messages", map[string]any{
		"body":              "Checked p99 latency; spike traced to cache warm-up.",
		"parent_message_id": parentMsgID,
	})

	// Seed 3 tasks: channel-linked, project-linked (in_progress), standalone (needs_review).
	_ = apiPostJSON(t, baseURL, adminBearer, "/api/v1/tasks", map[string]any{
		"channel_id":  channelID,
		"title":       "Investigate p99 latency regression",
		"description": "Profile hot path in gateway.",
		"status":      "queued",
	})
	_ = apiPostJSON(t, baseURL, adminBearer, "/api/v1/tasks", map[string]any{
		"project_id":  projectID,
		"title":       "Ship dual-pane workspace rail",
		"description": "Verify rail collapse and contextual sidebar.",
		"status":      "in_progress",
	})
	_ = apiPostJSON(t, baseURL, adminBearer, "/api/v1/tasks", map[string]any{
		"title":       "Review Q4 architecture RFC",
		"description": "Standalone review task.",
		"status":      "needs_review",
	})

	onboardAll := func() {
		_, _ = pool.Exec(ctx, `UPDATE users SET onboarded_at = COALESCE(onboarded_at, now())`)
	}

	aliceProfile := testutil.MockOIDCProfile{
		Subject:       "kc-audit-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	}

	s := newBrowserE2ESession(t, ctx, "audit-alice", baseURL, oidcSrv, &httpMu, &badResponses)
	s.signInOIDC(aliceProfile, "/chats", onboardAll)

	// 1. 01-chats-expanded.png (/chats)
	s.resetAudit()
	s.open("/chats")
	s.waitForText("Chats", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	assertLayoutAudit(t, s, "01-chats-expanded")
	s.assertClean("01-chats-expanded")
	s.maybeScreenshot("01-chats-expanded")

	// 2. 02-chats-collapsed-rail.png (click Toggle sidebar button in rail)
	s.resetAudit()
	s.ab("find", "role", "button", "click", "--name", "Toggle sidebar")
	time.Sleep(400 * time.Millisecond)
	assertLayoutAudit(t, s, "02-chats-collapsed-rail")
	s.assertClean("02-chats-collapsed-rail")
	s.maybeScreenshot("02-chats-collapsed-rail")

	// 3. 03-channels-messages.png (expand sidebar, click Channels rail icon, open #engineering, type @default #engineering in composer)
	s.resetAudit()
	s.ab("find", "role", "button", "click", "--name", "Toggle sidebar")
	time.Sleep(300 * time.Millisecond)
	s.ab("find", "role", "button", "click", "--name", "Channels")
	s.waitForText("engineering", 8*time.Second)
	// Click #engineering in the sidebar or list.
	s.ab("eval", `(() => {
		const buttons = Array.from(document.querySelectorAll('button, a'));
		const target = buttons.find(b => (b.innerText || '').trim().includes('engineering'));
		if (target) target.click();
	})()`)
	s.waitForText("please check latency", 8*time.Second)
	// Type @default #engineering in the channel composer to verify live mention highlight.
	s.ab("find", "role", "textbox", "fill", "--name", "Message #engineering", "@default #engineering")
	time.Sleep(400 * time.Millisecond)
	highlightCheck := s.evalString(`(() => {
		const ta = document.querySelector('textarea[aria-label="Message #engineering"]');
		if (!ta) return 'missing-textarea';
		const parent = ta.parentElement;
		const marks = parent ? parent.querySelectorAll('mark, span') : [];
		const colored = Array.from(marks).filter(el => (el.textContent || '').includes('@default') || (el.textContent || '').includes('#engineering'));
		return 'val=' + ta.value + '|tokens=' + colored.length;
	})()`)
	t.Logf("[audit 03-channels-messages] composer highlight check: %s", highlightCheck)
	if !strings.Contains(highlightCheck, "val=@default #engineering") {
		t.Errorf("03-channels-messages: composer did not receive '@default #engineering': %s", highlightCheck)
	}
	assertLayoutAudit(t, s, "03-channels-messages")
	s.assertClean("03-channels-messages")
	s.maybeScreenshot("03-channels-messages")

	// 4. 04-channels-thread-drawer.png (open reply thread drawer on #engineering, verify Thread header and Close thread x button visible at y >= 0)
	s.resetAudit()
	s.ab("eval", `(() => {
		const btns = Array.from(document.querySelectorAll('button'));
		const replyBtn = btns.find(b => /repl(y|ies)/i.test(b.innerText || '') || b.getAttribute('aria-label') === 'Reply in thread');
		if (replyBtn) replyBtn.click();
	})()`)
	s.waitForText("Checked p99 latency", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	threadCheck := s.evalString(`(() => {
		const closeBtn = document.querySelector('button[aria-label="Close thread"]');
		if (!closeBtn) return 'missing-close-thread';
		const cr = closeBtn.getBoundingClientRect();
		const hdr = closeBtn.closest('header') || closeBtn.parentElement;
		const hr = hdr ? hdr.getBoundingClientRect() : null;
		const hasThreadText = hdr ? (hdr.innerText || '').includes('Thread') : false;
		return JSON.stringify({
			hasThreadText,
			closeTop: cr.top,
			closeHeight: cr.height,
			headerTop: hr ? hr.top : -1,
			headerBottom: hr ? hr.bottom : -1
		});
	})()`)
	t.Logf("[audit 04-channels-thread-drawer] %s", threadCheck)
	if strings.Contains(threadCheck, "missing-close-thread") || !strings.Contains(threadCheck, `"hasThreadText":true`) {
		t.Errorf("04-channels-thread-drawer: Thread header or Close thread button missing: %s", threadCheck)
	}
	assertLayoutAudit(t, s, "04-channels-thread-drawer")
	s.assertClean("04-channels-thread-drawer")
	s.maybeScreenshot("04-channels-thread-drawer")

	// 5. 05-channels-tasks.png (switch to Tasks tab in #engineering)
	s.resetAudit()
	s.ab("eval", `(() => {
		const nav = document.querySelector('nav[aria-label="Channel views"]');
		if (!nav) return;
		const btn = Array.from(nav.querySelectorAll('button')).find(b => (b.innerText || '').includes('Tasks'));
		if (btn) btn.click();
	})()`)
	s.waitForText("Investigate p99 latency regression", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	assertLayoutAudit(t, s, "05-channels-tasks")
	s.assertClean("05-channels-tasks")
	s.maybeScreenshot("05-channels-tasks")

	// 6. 06-work-all-tasks-list.png (click Work rail icon -> All tasks /tasks List view)
	s.resetAudit()
	s.ab("find", "role", "button", "click", "--name", "Work")
	s.waitForText("All tasks", 8*time.Second)
	s.ab("eval", `(() => {
		const btns = Array.from(document.querySelectorAll('button, a'));
		const target = btns.find(b => (b.innerText || '').trim().startsWith('All tasks'));
		if (target) target.click();
	})()`)
	s.waitForURLContains("/tasks", 8*time.Second)
	s.waitForText("Ship dual-pane workspace rail", 8*time.Second)
	s.waitForText("Review Q4 architecture RFC", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	assertLayoutAudit(t, s, "06-work-all-tasks-list")
	s.assertClean("06-work-all-tasks-list")
	s.maybeScreenshot("06-work-all-tasks-list")

	// 7. 07-work-all-tasks-board.png (click Board view toggle on /tasks)
	s.resetAudit()
	s.ab("find", "role", "button", "click", "--name", "Board view")
	time.Sleep(400 * time.Millisecond)
	boardPressed := s.evalString(`document.querySelector('button[aria-label="Board view"]')?.getAttribute('aria-pressed') || 'missing'`)
	t.Logf("[audit 07-work-all-tasks-board] Board view aria-pressed=%s", boardPressed)
	if boardPressed != "true" {
		t.Errorf("07-work-all-tasks-board: expected Board view aria-pressed=true, got %q", boardPressed)
	}
	assertLayoutAudit(t, s, "07-work-all-tasks-board")
	s.assertClean("07-work-all-tasks-board")
	s.maybeScreenshot("07-work-all-tasks-board")

	// 8. 08-work-task-drawer.png (click a task to open Task Detail Drawer, verify header + Close task x + inline Project/Channel pickers)
	s.resetAudit()
	s.ab("eval", `(() => {
		const candidates = Array.from(document.querySelectorAll('button, [role="button"]'));
		const target = candidates.find(el => (el.innerText || '').includes('Ship dual-pane workspace rail'));
		if (target) target.click();
	})()`)
	s.waitForText("Verify rail collapse and contextual sidebar.", 8*time.Second)
	s.waitForText("created this task", 8*time.Second)
	// Post a collaborative comment in the Task Detail Drawer and verify it renders.
	s.ab("eval", `(() => {
		const ta = document.querySelector('textarea[aria-label="Add task comment"]');
		if (!ta) return;
		ta.focus();
		const setter = Object.getOwnPropertyDescriptor(window.HTMLTextAreaElement.prototype, 'value').set;
		setter.call(ta, '@default please verify the mobile drawer polish');
		ta.dispatchEvent(new Event('input', { bubbles: true }));
		ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
	})()`)
	s.waitForText("please verify the mobile drawer polish", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	taskDrawerCheck := s.evalString(`(() => {
		const closeBtn = document.querySelector('button[aria-label="Close task"]');
		if (!closeBtn) return 'missing-close-task';
		const cr = closeBtn.getBoundingClientRect();
		const drawer = closeBtn.closest('aside') || closeBtn.closest('div[class*="border-l"]') || closeBtn.parentElement?.parentElement;
		const text = drawer ? (drawer.innerText || '') : document.body.innerText;
		const needsReviewTab = Array.from(document.querySelectorAll('button[role="tab"]')).find(
			b => (b.innerText || '').trim() === 'Needs review'
		);
		const nrHeight = needsReviewTab ? needsReviewTab.getBoundingClientRect().height : 0;
		return JSON.stringify({
			closeTop: cr.top,
			closeHeight: cr.height,
			hasProjectPicker: text.includes('Project') && text.includes('Guild Core'),
			hasChannelPicker: text.includes('Channel'),
			hasActivity: text.includes('Activity') && text.includes('created this task'),
			hasComment: text.includes('please verify the mobile drawer polish'),
			needsReviewSingleLine: nrHeight > 0 && nrHeight <= 32
		});
	})()`)
	t.Logf("[audit 08-work-task-drawer] %s", taskDrawerCheck)
	if strings.Contains(taskDrawerCheck, "missing-close-task") ||
		!strings.Contains(taskDrawerCheck, `"hasProjectPicker":true`) ||
		!strings.Contains(taskDrawerCheck, `"hasChannelPicker":true`) ||
		!strings.Contains(taskDrawerCheck, `"hasActivity":true`) ||
		!strings.Contains(taskDrawerCheck, `"hasComment":true`) ||
		!strings.Contains(taskDrawerCheck, `"needsReviewSingleLine":true`) {
		t.Errorf("08-work-task-drawer: failed drawer/activity/filter assertions: %s", taskDrawerCheck)
	}
	assertLayoutAudit(t, s, "08-work-task-drawer")
	s.assertClean("08-work-task-drawer")
	s.maybeScreenshot("08-work-task-drawer")

	// 8b. 08b-work-task-fullscreen.png (expand Task Detail Drawer to full-screen 2-column view)
	s.resetAudit()
	s.ab("find", "role", "button", "click", "--name", "Expand to full view")
	time.Sleep(400 * time.Millisecond)
	fullScreenCheck := s.evalString(`(() => {
		const exitBtn = document.querySelector('button[aria-label="Exit full view"]');
		const drawer = exitBtn ? exitBtn.closest('aside') : null;
		return JSON.stringify({
			hasExitBtn: Boolean(exitBtn),
			width: drawer ? Math.round(drawer.getBoundingClientRect().width) : 0
		});
	})()`)
	t.Logf("[audit 08b-work-task-fullscreen] %s", fullScreenCheck)
	if !strings.Contains(fullScreenCheck, `"hasExitBtn":true`) {
		t.Errorf("08b-work-task-fullscreen: expected full-screen task view: %s", fullScreenCheck)
	}
	assertLayoutAudit(t, s, "08b-work-task-fullscreen")
	s.assertClean("08b-work-task-fullscreen")
	s.maybeScreenshot("08b-work-task-fullscreen")
	// Exit full view back to drawer before navigating to Project.
	s.ab("find", "role", "button", "click", "--name", "Exit full view")
	time.Sleep(250 * time.Millisecond)

	// 9. 09-project-overview.png (click Guild Core in Work -> Projects)
	s.resetAudit()
	s.ab("eval", `(() => {
		const sidebar = document.querySelector('#work-sidebar') || document.body;
		const btns = Array.from(sidebar.querySelectorAll('button, a'));
		const target = btns.find(b => (b.innerText || '').trim().includes('Guild Core'));
		if (target) target.click();
	})()`)
	s.waitForURLContains("/project/", 8*time.Second)
	s.waitForText("Guild Core", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	assertLayoutAudit(t, s, "09-project-overview")
	s.assertClean("09-project-overview")
	s.maybeScreenshot("09-project-overview")

	// 10. 10-project-tasks.png (click Tasks tab on Guild Core, verify Project header bottom <= Tasks sub-toolbar top)
	s.resetAudit()
	s.ab("eval", `(() => {
		const btns = Array.from(document.querySelectorAll('button, [role="tab"]'));
		// Prefer the Tasks button in the Project header (top < 60px).
		const target = btns.find(b => {
			const txt = (b.innerText || '').trim();
			const r = b.getBoundingClientRect();
			return txt.startsWith('Tasks') && r.top >= 0 && r.top < 60 && r.left > 200;
		});
		if (target) target.click();
	})()`)
	s.waitForText("Ship dual-pane workspace rail", 8*time.Second)
	time.Sleep(400 * time.Millisecond)
	projOverlapCheck := s.evalString(`(() => {
		const bc = document.querySelector('nav[aria-label="Breadcrumb"]');
		let hdr = bc ? bc.parentElement : null;
		while (hdr && hdr.parentElement && !hdr.className.includes('h-11') && hdr.tagName !== 'HEADER') {
			hdr = hdr.parentElement;
		}
		if (!hdr) return 'missing-project-header';
		const hr = hdr.getBoundingClientRect();
		const next = hdr.nextElementSibling;
		if (!next) return 'missing-next-sibling';
		const nr = next.getBoundingClientRect();
		return JSON.stringify({
			headerTop: hr.top,
			headerBottom: hr.bottom,
			nextTop: nr.top,
			overlap: hr.bottom > nr.top + 0.5
		});
	})()`)
	t.Logf("[audit 10-project-tasks] %s", projOverlapCheck)
	if strings.Contains(projOverlapCheck, "missing-") || strings.Contains(projOverlapCheck, `"overlap":true`) {
		t.Errorf("10-project-tasks: Project header overlaps Tasks sub-toolbar: %s", projOverlapCheck)
	}
	assertLayoutAudit(t, s, "10-project-tasks")
	s.assertClean("10-project-tasks")
	s.maybeScreenshot("10-project-tasks")

	// 11. 11-knowledge-spaces.png (click Knowledge rail icon)
	s.resetAudit()
	s.ab("find", "role", "button", "click", "--name", "Knowledge")
	time.Sleep(500 * time.Millisecond)
	assertLayoutAudit(t, s, "11-knowledge-spaces")
	s.assertClean("11-knowledge-spaces")
	s.maybeScreenshot("11-knowledge-spaces")

	// 12. 12-attention.png (click Inbox rail icon; verify secondary sidebar auto-collapses and Split Inbox renders list + detail)
	s.resetAudit()
	s.ab("eval", `(() => {
		const btn = document.querySelector('nav[aria-label="Workspace sections"] button[title="Inbox"]');
		if (btn) btn.click();
	})()`)
	s.waitForText("Review Q4 architecture RFC", 8*time.Second)
	time.Sleep(500 * time.Millisecond)
	inboxCheck := s.evalString(`(() => {
		const sb = document.querySelector('#work-sidebar');
		const sbWidth = sb ? Math.round(sb.getBoundingClientRect().width) : -1;
		const text = document.body.innerText || '';
		return JSON.stringify({
			secondarySidebarCollapsed: sbWidth === 0,
			hasInboxHeader: text.includes('Inbox'),
			hasTaskInInbox: text.includes('Review Q4 architecture RFC'),
			hasActivityInDetail: text.includes('Activity')
		});
	})()`)
	t.Logf("[audit 12-attention] %s", inboxCheck)
	if !strings.Contains(inboxCheck, `"secondarySidebarCollapsed":true`) ||
		!strings.Contains(inboxCheck, `"hasInboxHeader":true`) ||
		!strings.Contains(inboxCheck, `"hasTaskInInbox":true`) ||
		!strings.Contains(inboxCheck, `"hasActivityInDetail":true`) {
		t.Errorf("12-attention: failed split inbox assertions: %s", inboxCheck)
	}
	assertLayoutAudit(t, s, "12-attention")
	s.assertClean("12-attention")
	s.maybeScreenshot("12-attention")

	// 13. 13-mobile-drawer.png (resize viewport to 390x844, open sidebar drawer)
	s.resetAudit()
	s.open("/chats")
	s.ab("set", "viewport", "390", "844")
	time.Sleep(500 * time.Millisecond)
	s.ab("eval", `(() => {
		const btn = document.querySelector('button[aria-label="Open sidebar"]');
		if (btn) btn.click();
	})()`)
	time.Sleep(500 * time.Millisecond)
	assertLayoutAudit(t, s, "13-mobile-drawer")
	s.assertClean("13-mobile-drawer")
	s.maybeScreenshot("13-mobile-drawer")
}
