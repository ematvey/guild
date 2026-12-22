package apps

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

const (
	// AppLinkTTLSeconds is the lifetime of a signed iframe page link token.
	AppLinkTTLSeconds = 600
	// MaxAppResultBytes caps the size of a data-function result returned to an App page.
	MaxAppResultBytes = 4 * 1024 * 1024
	// AppCallsPerMinute is the per-member, per-App sliding-minute call budget.
	AppCallsPerMinute = 120
)

const appCDNs = "https://cdn.jsdelivr.net https://cdnjs.cloudflare.com https://unpkg.com"

// AppCSP is the strict sandbox Content-Security-Policy served on App iframe pages.
var AppCSP = strings.Join([]string{
	"sandbox allow-scripts allow-forms allow-modals",
	"default-src 'none'",
	"script-src 'unsafe-inline' 'unsafe-eval' " + appCDNs,
	"style-src 'unsafe-inline' https://fonts.googleapis.com " + appCDNs,
	"font-src data: https://fonts.gstatic.com " + appCDNs,
	"img-src data: blob:",
	"media-src data: blob:",
	"worker-src blob:",
	"connect-src 'none'",
	"frame-src 'none'",
	"form-action 'none'",
	"base-uri 'none'",
	"frame-ancestors 'self' tauri://localhost http://tauri.localhost https://tauri.localhost",
}, "; ")

// AppBridge is the postMessage client bridge injected into every served App HTML page.
const AppBridge = `<script>
(function () {
  var pending = {};
  var seq = 0;
  var resolveReady;
  var guild = {
    app: null,
    functions: [],
    theme: "light",
    ready: new Promise(function (resolve) { resolveReady = resolve; }),
    call: function (name, params) {
      return guild.callRaw(name, params).then(function (result) { return result.data; });
    },
    callRaw: function (name, params) {
      return send("call", { name: String(name), params: params || {} });
    },
  };
  function send(op, body) {
    var id = ++seq;
    return new Promise(function (resolve, reject) {
      pending[id] = { resolve: resolve, reject: reject };
      var message = { guild: 1, id: id, op: op };
      for (var key in body) message[key] = body[key];
      window.parent.postMessage(message, "*");
    });
  }
  function applyTheme(theme) {
    guild.theme = theme === "dark" ? "dark" : "light";
    document.documentElement.setAttribute("data-theme", guild.theme);
    document.documentElement.style.colorScheme = guild.theme;
  }
  window.addEventListener("message", function (event) {
    if (event.source !== window.parent) return;
    var message = event.data;
    if (!message || message.guild !== 1) return;
    if (message.op === "init") {
      guild.app = message.app;
      guild.functions = message.functions || [];
      applyTheme(message.theme);
      resolveReady(guild);
      return;
    }
    if (message.op === "theme") {
      applyTheme(message.theme);
      window.dispatchEvent(new CustomEvent("guild:theme", { detail: guild.theme }));
      return;
    }
    var entry = pending[message.id];
    if (!entry) return;
    delete pending[message.id];
    if (message.ok) entry.resolve(message.result);
    else entry.reject(new Error(message.error || "call failed"));
  });
  window.guild = guild;
  window.parent.postMessage({ guild: 1, op: "hello" }, "*");
})();
</script>`

var bridgeAnchorPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)<head(\s[^>]*)?>`),
	regexp.MustCompile(`(?i)<html(\s[^>]*)?>`),
	regexp.MustCompile(`(?i)<!doctype[^>]*>`),
}

// InjectBridge places AppBridge right after <head>, else <html>, else <!doctype>, else at top.
func InjectBridge(html string) string {
	for _, re := range bridgeAnchorPatterns {
		if loc := re.FindStringIndex(html); loc != nil {
			return html[:loc[1]] + AppBridge + html[loc[1]:]
		}
	}
	return AppBridge + html
}

// Viewer identifies the Member inspecting, authoring, or calling an App.
type Viewer struct {
	OrgID  string
	UserID string
	Email  string
	Role   string
}

func (v Viewer) IsAdmin() bool { return v.Role == "admin" }

// ToolMetadata describes one Gateway/MCP tool from a specific viewer's perspective.
type ToolMetadata struct {
	Integration      string
	IntegrationLabel string
	Tool             string
	RawName          string
	Class            ToolClass
	AlwaysAsk        bool
	Available        bool
	NeedsConnection  bool
	Reason           string
}

// ToolCallResult is returned by POST /api/v1/apps/{id}/functions/{name}.
type ToolCallResult struct {
	OK      bool   `json:"ok"`
	Content string `json:"content,omitempty"`
	Meta    any    `json:"meta,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ToolInvoker is the Gateway/MCP tool boundary used by Apps for viewer reach checks and execution.
type ToolInvoker interface {
	CheckReach(ctx context.Context, viewer Viewer, integration, tool string) (*ToolMetadata, error)
	Invoke(ctx context.Context, viewer Viewer, integration, tool string, args map[string]any) (*ToolCallResult, error)
}

// TeamSimulator simulates which Keycloak Teams can access an App's safe data functions.
type TeamSimulator interface {
	SimulateAppTeams(ctx context.Context, orgID string, fns []AppFunction) ([]TeamAppSimulation, error)
}

// GatewayToolInvoker adapts an MCP Gateway endpoint (via internal/mcp.Client) into a ToolInvoker.
// HeaderProvider supplies per-viewer Gateway authentication headers (e.g. delegated token exchange).
type GatewayToolInvoker struct {
	EndpointURL    string
	Client         *mcp.Client
	HeaderProvider func(ctx context.Context, viewer Viewer) (map[string]string, error)
}

func (g *GatewayToolInvoker) CheckReach(ctx context.Context, viewer Viewer, integration, tool string) (*ToolMetadata, error) {
	if g == nil || g.EndpointURL == "" || g.Client == nil {
		return &ToolMetadata{
			Integration: integration,
			Tool:        tool,
			Available:   false,
			Reason:      "gateway tool runtime is not configured",
		}, nil
	}
	headers, err := g.headers(ctx, viewer)
	if err != nil {
		return &ToolMetadata{
			Integration: integration,
			Tool:        tool,
			Available:   false,
			Reason:      err.Error(),
		}, nil
	}
	_, tools, err := g.Client.ListTools(ctx, g.EndpointURL, headers)
	if err != nil {
		return &ToolMetadata{
			Integration: integration,
			Tool:        tool,
			Available:   false,
			Reason:      err.Error(),
		}, nil
	}
	wantNames := []string{
		tool,
		integration + "_" + tool,
		mcp.NamespaceTool(integration, tool),
	}
	for _, t := range tools {
		matched := false
		for _, cand := range wantNames {
			if t.Name == cand {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		rawName := StripToolNamespace(t.Name, integration)
		cls := ClassifyMCPTool(rawName, t.Annotations)
		alwaysAsk := false
		if v, ok := t.Annotations["alwaysAsk"].(bool); ok && v {
			alwaysAsk = true
		}
		return &ToolMetadata{
			Integration: integration,
			Tool:        t.Name,
			RawName:     rawName,
			Class:       cls,
			AlwaysAsk:   alwaysAsk,
			Available:   true,
		}, nil
	}
	return &ToolMetadata{
		Integration: integration,
		Tool:        tool,
		Available:   false,
		Reason:      fmt.Sprintf("tool %s/%s is not reachable for this member", integration, tool),
	}, nil
}

func (g *GatewayToolInvoker) Invoke(ctx context.Context, viewer Viewer, integration, tool string, args map[string]any) (*ToolCallResult, error) {
	if g == nil || g.EndpointURL == "" || g.Client == nil {
		return &ToolCallResult{OK: false, Error: "gateway tool runtime is not configured"}, nil
	}
	meta, err := g.CheckReach(ctx, viewer, integration, tool)
	if err != nil {
		return nil, err
	}
	if !meta.Available {
		return &ToolCallResult{OK: false, Error: meta.Reason}, nil
	}
	headers, err := g.headers(ctx, viewer)
	if err != nil {
		return &ToolCallResult{OK: false, Error: err.Error()}, nil
	}
	res, err := g.Client.CallTool(ctx, g.EndpointURL, headers, meta.Tool, args)
	if err != nil {
		return &ToolCallResult{OK: false, Error: err.Error()}, nil
	}
	if res.IsError {
		return &ToolCallResult{OK: false, Error: res.Content}, nil
	}
	return &ToolCallResult{OK: true, Content: res.Content, Meta: map[string]any{"integration": integration, "tool": meta.Tool}}, nil
}

func (g *GatewayToolInvoker) headers(ctx context.Context, viewer Viewer) (map[string]string, error) {
	if g.HeaderProvider == nil {
		return nil, nil
	}
	return g.HeaderProvider(ctx, viewer)
}

// StripToolNamespace removes a single recognized integration namespace prefix
// (longest-first: "__", "_", ".", ":", "/") from toolName when the remainder
// is non-empty.
func StripToolNamespace(toolName, integration string) string {
	if integration == "" || toolName == "" {
		return toolName
	}
	seps := []string{mcp.ToolNamespaceSep, "_", ".", ":", "/"}
	for _, sep := range seps {
		prefix := integration + sep
		if len(toolName) < len(prefix) || !strings.EqualFold(toolName[:len(prefix)], prefix) {
			continue
		}
		if len(toolName) == len(prefix) {
			return toolName
		}
		return toolName[len(prefix):]
	}
	return toolName
}

var leadingReadVerbs = []string{
	"get",
	"list",
	"search",
	"read",
	"fetch",
	"find",
	"query",
	"describe",
	"lookup",
	"show",
	"view",
	"count",
	"check",
	"retrieve",
	"browse",
}

func hasLeadingReadVerb(name string) bool {
	for _, verb := range leadingReadVerbs {
		n := len(verb)
		if len(name) < n || !strings.EqualFold(name[:n], verb) {
			continue
		}
		if len(name) == n {
			return true
		}
		next := name[n]
		if next == '_' || next == '-' || next == '.' {
			return true
		}
		lastVerbChar := name[n-1]
		if lastVerbChar >= 'a' && lastVerbChar <= 'z' && next >= 'A' && next <= 'Z' {
			return true
		}
	}
	return false
}

// ClassifyMCPTool determines the ToolClass of an MCP tool from explicit
// annotations or, when unannotated, an anchored leading read verb on its
// namespace-stripped name. Unrecognized names default to ClassWrite.
func ClassifyMCPTool(rawToolName string, annotations map[string]any) ToolClass {
	if annotations != nil {
		if c, ok := annotations["guildClass"].(string); ok && IsToolClass(c) {
			return ToolClass(c)
		}
		if ro, ok := annotations["readOnlyHint"].(bool); ok && ro {
			return ClassRead
		}
		if dest, ok := annotations["destructiveHint"].(bool); ok && dest {
			return ClassWrite
		}
	}
	if hasLeadingReadVerb(rawToolName) {
		return ClassRead
	}
	return ClassWrite
}

// ViewerFunction is one data function as seen by a specific viewer.
type ViewerFunction struct {
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	Integration      string              `json:"integration"`
	IntegrationLabel string              `json:"integration_label,omitempty"`
	Tool             string              `json:"tool"`
	Params           map[string]AppParam `json:"params"`
	Class            *string             `json:"class"`
	Available        bool                `json:"available"`
	NeedsConnection  bool                `json:"needs_connection,omitempty"`
	Confirm          bool                `json:"confirm"`
	Granted          bool                `json:"granted"`
	Args             map[string]any      `json:"args"`
	Reason           *string             `json:"reason"`
}

// AppDetail is returned by GET /api/v1/apps/{id}.
type AppDetail struct {
	App                *AppRow             `json:"app"`
	Functions          []ViewerFunction    `json:"functions"`
	AccessStatus       string              `json:"access_status,omitempty"`
	MissingConnections []string            `json:"missing_connections,omitempty"`
	MissingTools       []string            `json:"missing_tools,omitempty"`
	TeamAccess         []TeamAppSimulation `json:"team_access,omitempty"`
}

// PageLink is returned by GET /api/v1/apps/{id}/page_link.
type PageLink struct {
	Path    string `json:"path"`
	Version int    `json:"version"`
}

type pageLinkClaims struct {
	Sub     string `json:"sub"`
	AppID   string `json:"app_id"`
	Version int    `json:"v"`
	Exp     int64  `json:"exp"`
}

type callBudget struct {
	mu    sync.Mutex
	calls map[string][]time.Time
}

func newCallBudget() *callBudget {
	return &callBudget{calls: make(map[string][]time.Time)}
}

func (b *callBudget) take(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	recent := b.calls[key][:0]
	for _, ts := range b.calls[key] {
		if ts.After(cutoff) {
			recent = append(recent, ts)
		}
	}
	if len(recent) >= AppCallsPerMinute {
		b.calls[key] = recent
		return false
	}
	b.calls[key] = append(recent, now)
	if len(b.calls) > 10000 {
		b.calls = map[string][]time.Time{key: b.calls[key]}
	}
	return true
}

// Service implements Apps visibility, authoring, sharing, page serving, and live data-function execution.
type Service struct {
	store     *Store
	access    *access.Store
	invoker   ToolInvoker
	simulator TeamSimulator
	jwtSecret string
	budget    *callBudget
}

// NewService constructs an Apps Service.
func NewService(store *Store, accessStore *access.Store, invoker ToolInvoker, jwtSecret string) *Service {
	return &Service{
		store:     store,
		access:    accessStore,
		invoker:   invoker,
		jwtSecret: jwtSecret,
		budget:    newCallBudget(),
	}
}

// WithTeamSimulator attaches a Keycloak Team access simulator for App owners/editors/admins.
func (s *Service) WithTeamSimulator(sim TeamSimulator) *Service {
	s.simulator = sim
	return s
}

// ListVisible returns all Apps visible to viewer, annotated with viewer availability status.
func (s *Service) ListVisible(ctx context.Context, viewer Viewer) ([]AppRow, error) {
	rows, err := s.store.ListVisible(ctx, viewer.OrgID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	cache := make(map[string]*ToolMetadata)
	for i := range rows {
		status, missingConns, missingTools := s.computeAvailability(ctx, &rows[i], viewer, cache)
		rows[i].AccessStatus = status
		rows[i].MissingConnections = missingConns
		rows[i].MissingTools = missingTools
	}
	return rows, nil
}

// GetDetail returns one visible App together with viewer-resolved function metadata,
// Member availability status, and (for owners/editors/admins) per-Team simulated access.
func (s *Service) GetDetail(ctx context.Context, viewer Viewer, appID string) (*AppDetail, error) {
	if !crypto.IsUUID(appID) {
		return nil, errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	vfns, err := s.viewerFunctions(ctx, row, viewer)
	if err != nil {
		return nil, err
	}
	status, missingConns, missingTools := summarizeViewerFunctions(vfns)
	row.AccessStatus = status
	row.MissingConnections = missingConns
	row.MissingTools = missingTools
	detail := &AppDetail{
		App:                row,
		Functions:          vfns,
		AccessStatus:       status,
		MissingConnections: missingConns,
		MissingTools:       missingTools,
	}
	if (row.CanEdit || viewer.IsAdmin()) && s.simulator != nil {
		if sims, serr := s.simulator.SimulateAppTeams(ctx, viewer.OrgID, row.Functions); serr == nil {
			detail.TeamAccess = sims
		}
	}
	return detail, nil
}

// SimulateTeamAccess runs a Keycloak Team access simulation for an App's owner, editor, or Org Admin.
func (s *Service) SimulateTeamAccess(ctx context.Context, viewer Viewer, appID string) ([]TeamAppSimulation, error) {
	if !crypto.IsUUID(appID) {
		return nil, errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	if !row.CanEdit && !viewer.IsAdmin() {
		return nil, errForbidden("only app owners, editors, or admins can simulate team access")
	}
	if s.simulator == nil {
		return []TeamAppSimulation{}, nil
	}
	return s.simulator.SimulateAppTeams(ctx, viewer.OrgID, row.Functions)
}

// Page returns the raw HTML and SHA-256 of a visible App's latest version.
func (s *Service) Page(ctx context.Context, viewer Viewer, appID string) (*AppRow, string, error) {
	if !crypto.IsUUID(appID) {
		return nil, "", errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, "", err
	}
	html, _, err := s.store.Page(ctx, row.ID, row.Version)
	if err != nil {
		return nil, "", err
	}
	return row, html, nil
}

// Publish creates a new App (v1) after validating HTML size, functions, and author's own tool reach.
func (s *Service) Publish(ctx context.Context, viewer Viewer, in PublishInput) (*AppRow, error) {
	return s.publishInternal(ctx, viewer, in)
}

// Update publishes a new version of an existing App editable by viewer.
func (s *Service) Update(ctx context.Context, viewer Viewer, appID string, in PublishInput) (*AppRow, error) {
	if !crypto.IsUUID(appID) {
		return nil, errBadRequest("invalid app id")
	}
	in.AppID = &appID
	return s.publishInternal(ctx, viewer, in)
}

func (s *Service) publishInternal(ctx context.Context, viewer Viewer, in PublishInput) (*AppRow, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len([]rune(name)) > MaxAppName {
		return nil, errBadRequest(fmt.Sprintf("name must be 1-%d characters", MaxAppName))
	}
	desc := strings.TrimSpace(in.Description)
	if len([]rune(desc)) > MaxAppDesc {
		return nil, errBadRequest(fmt.Sprintf("description must be at most %d characters", MaxAppDesc))
	}
	if len(in.HTML) == 0 {
		return nil, errBadRequest("html is required")
	}
	if len(in.HTML) > MaxAppHTMLBytes {
		return nil, errBadRequest("the page is larger than 2 MiB")
	}
	parsedFns, err := ParseAppFunctions(in.Functions)
	if err != nil {
		return nil, errBadRequest("functions: " + err.Error())
	}

	// Verify author's own reach and class declarations on every declared function.
	if len(parsedFns) > 0 {
		if s.invoker == nil {
			return nil, errBadRequest("gateway tool runtime is not configured")
		}
		var problems []string
		for _, fn := range parsedFns {
			meta, err := s.invoker.CheckReach(ctx, viewer, fn.Integration, fn.Tool)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s (%s/%s): %v", fn.Name, fn.Integration, fn.Tool, err))
				continue
			}
			if meta == nil || !meta.Available {
				reason := "unavailable"
				if meta != nil && meta.Reason != "" {
					reason = meta.Reason
				}
				problems = append(problems, fmt.Sprintf("%s (%s/%s): %s", fn.Name, fn.Integration, fn.Tool, reason))
				continue
			}
			if WeakerDeclaration(fn, meta.Class, meta.RawName) {
				problems = append(problems, fmt.Sprintf(
					"%s (%s/%s): class %q is weaker than the tool's %q; only the raw api tool takes a lower class",
					fn.Name, fn.Integration, fn.Tool, fn.Class, meta.Class,
				))
				continue
			}
			effClass := AppFunctionClass(fn, meta.Class, meta.RawName)
			if effClass != ClassRead || meta.AlwaysAsk {
				problems = append(problems, fmt.Sprintf(
					"%s (%s/%s): apps may only use safe read-only tools (got %s; write, admin, and always-ask tools are not allowed in apps)",
					fn.Name, fn.Integration, fn.Tool, effClass,
				))
			}
		}
		if len(problems) > 0 {
			return nil, errBadRequest("these functions cannot run for the member:\n" + strings.Join(problems, "\n"))
		}
	}

	in.OrgID = viewer.OrgID
	in.OwnerUserID = viewer.UserID
	in.Role = viewer.Role
	in.Name = name
	in.Description = desc
	in.Functions = parsedFns
	return s.store.Publish(ctx, in)
}

// Share atomically updates sharing grants (org, team, or user) for an App editable by viewer.
func (s *Service) Share(ctx context.Context, viewer Viewer, appID string, entries []access.Input) ([]access.Entry, error) {
	if !crypto.IsUUID(appID) {
		return nil, errBadRequest("invalid app id")
	}
	if s.access == nil {
		return nil, errInternal("access store not configured")
	}
	lv, err := s.access.Level(ctx, viewer.OrgID, access.KindApp, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	if lv == "" {
		return nil, errNotFound("no such app")
	}
	if lv != access.LevelEdit {
		return nil, errForbidden("you do not have permission to edit access")
	}
	if err := s.access.Replace(ctx, viewer.OrgID, access.KindApp, appID, entries); err != nil {
		return nil, err
	}
	return s.access.Entries(ctx, viewer.OrgID, access.KindApp, appID)
}

// PageLink mints a signed short-lived HS256 JWT iframe URL for a visible App.
func (s *Service) PageLink(ctx context.Context, viewer Viewer, appID string) (*PageLink, error) {
	if !crypto.IsUUID(appID) {
		return nil, errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	token, err := crypto.SignHS256JWT(s.jwtSecret, pageLinkClaims{
		Sub:     "app-page",
		AppID:   row.ID,
		Version: row.Version,
		Exp:     time.Now().Unix() + AppLinkTTLSeconds,
	})
	if err != nil {
		return nil, errInternal("failed to sign app page link")
	}
	return &PageLink{
		Path:    fmt.Sprintf("/api/v1/apps/%s/page?v=%d&sig=%s", row.ID, row.Version, token),
		Version: row.Version,
	}, nil
}

// VerifyAndLoadPage verifies a signed HS256 page link token and returns the bridge-injected HTML.
func (s *Service) VerifyAndLoadPage(ctx context.Context, appID string, version int, sig string) (string, error) {
	if !crypto.IsUUID(appID) || version < 1 || sig == "" {
		return "", errBadRequest("bad app link")
	}
	var claims pageLinkClaims
	if err := crypto.VerifyHS256JWT(s.jwtSecret, sig, 5*time.Second, &claims); err != nil {
		if strings.Contains(err.Error(), "expired") {
			return "", errUnauthorized("app link expired")
		}
		return "", errUnauthorized("bad app link")
	}
	if claims.Sub != "app-page" || claims.AppID != appID || claims.Version != version {
		return "", errUnauthorized("bad app link")
	}
	html, _, err := s.store.Page(ctx, appID, version)
	if err != nil {
		return "", err
	}
	return InjectBridge(html), nil
}

type resolvedFunctionCall struct {
	row           *AppRow
	fn            *AppFunction
	boundArgs     map[string]any
	effClass      ToolClass
	needsApproval bool
}

// AppFunctionApprovalPolicy describes whether an Actor-initiated App function call
// can auto-proceed (read-only) or requires explicit Member confirmation (always-ask).
type AppFunctionApprovalPolicy struct {
	ReadOnlyAutoAllow bool // true iff effective class is ClassRead && !AlwaysAsk
	AlwaysAsk         bool // true iff AlwaysAsk (must wait for a Member even under full_access/approve_for_me)
}

// InspectActorFunctionApproval resolves viewer visibility, function definition, and
// underlying tool reach/metadata without binding parameters, returning the approval
// policy for an Actor-initiated app_call_function pause.
func (s *Service) InspectActorFunctionApproval(
	ctx context.Context,
	viewer Viewer,
	appID string,
	fnName string,
) (AppFunctionApprovalPolicy, error) {
	if !crypto.IsUUID(appID) {
		return AppFunctionApprovalPolicy{}, errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return AppFunctionApprovalPolicy{}, err
	}
	var fn *AppFunction
	for i := range row.Functions {
		if row.Functions[i].Name == fnName {
			fn = &row.Functions[i]
			break
		}
	}
	if fn == nil {
		return AppFunctionApprovalPolicy{}, errNotFound("no such function")
	}
	if s.invoker == nil {
		return AppFunctionApprovalPolicy{}, errForbidden("gateway tool runtime is not configured")
	}
	meta, err := s.invoker.CheckReach(ctx, viewer, fn.Integration, fn.Tool)
	if err != nil {
		return AppFunctionApprovalPolicy{}, errForbidden(err.Error())
	}
	if meta == nil || !meta.Available {
		reason := fmt.Sprintf("tool %s/%s is not reachable for this member", fn.Integration, fn.Tool)
		if meta != nil && meta.Reason != "" {
			reason = meta.Reason
		}
		return AppFunctionApprovalPolicy{}, errForbidden(reason)
	}
	effClass := AppFunctionClass(*fn, meta.Class, meta.RawName)
	return AppFunctionApprovalPolicy{
		ReadOnlyAutoAllow: effClass == ClassRead && !meta.AlwaysAsk,
		AlwaysAsk:         meta.AlwaysAsk,
	}, nil
}

func (s *Service) resolveFunctionCall(
	ctx context.Context,
	viewer Viewer,
	appID string,
	fnName string,
	params map[string]any,
) (*resolvedFunctionCall, error) {
	if !crypto.IsUUID(appID) {
		return nil, errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return nil, err
	}
	var fn *AppFunction
	for i := range row.Functions {
		if row.Functions[i].Name == fnName {
			fn = &row.Functions[i]
			break
		}
	}
	if fn == nil {
		return nil, errNotFound("no such function")
	}

	boundArgs, err := BindAppFunction(*fn, params)
	if err != nil {
		var fnErr *AppFunctionError
		if errors.As(err, &fnErr) {
			return nil, errBadRequest(fnErr.Error())
		}
		return nil, err
	}

	if s.invoker == nil {
		return nil, errForbidden("gateway tool runtime is not configured")
	}
	meta, err := s.invoker.CheckReach(ctx, viewer, fn.Integration, fn.Tool)
	if err != nil {
		return nil, errForbidden(err.Error())
	}
	if meta == nil || !meta.Available {
		reason := fmt.Sprintf("tool %s/%s is not reachable for this member", fn.Integration, fn.Tool)
		if meta != nil && meta.Reason != "" {
			reason = meta.Reason
		}
		return nil, errForbidden(reason)
	}

	effClass := AppFunctionClass(*fn, meta.Class, meta.RawName)
	return &resolvedFunctionCall{
		row:           row,
		fn:            fn,
		boundArgs:     boundArgs,
		effClass:      effClass,
		needsApproval: effClass != ClassRead || meta.AlwaysAsk,
	}, nil
}

func (s *Service) executeFunctionCall(
	ctx context.Context,
	viewer Viewer,
	rc *resolvedFunctionCall,
	via string,
	extraAudit map[string]any,
) (*ToolCallResult, error) {
	if !s.budget.take(viewer.UserID + ":" + rc.row.ID) {
		return nil, errRateLimited("this app is calling too often; wait a minute")
	}

	res, err := s.invoker.Invoke(ctx, viewer, rc.fn.Integration, rc.fn.Tool, rc.boundArgs)
	if err != nil {
		res = &ToolCallResult{OK: false, Error: err.Error()}
	}
	if res == nil {
		res = &ToolCallResult{OK: false, Error: "empty tool response"}
	}

	auditPayload := map[string]any{
		"via":         via,
		"app_id":      rc.row.ID,
		"app_version": rc.row.Version,
		"function":    rc.fn.Name,
		"slug":        rc.fn.Integration,
		"tool":        rc.fn.Tool,
		"class":       string(rc.effClass),
		"user_id":     viewer.UserID,
		"user_email":  viewer.Email,
		"ok":          res.OK,
	}
	for k, v := range extraAudit {
		auditPayload[k] = v
	}

	// Best-effort audit record matching the org event log contract.
	_ = s.store.RecordAuditEvent(ctx, viewer.OrgID, "integration.tool_called", auditPayload)

	if res.OK && len(res.Content) > MaxAppResultBytes {
		return &ToolCallResult{
			OK:    false,
			Error: "the result is larger than 4 MiB; narrow the function's query",
		}, nil
	}
	return res, nil
}

// CallFunction executes one safe App data function on behalf of viewer from a browser/iframe page:
//  1. Enforces App visibility (owner / shared viewer / Team grant).
//  2. Validates and binds parameters against the function's schema.
//  3. Enforces viewer's OWN reach (sharing an App never lends author's reach).
//  4. Enforces the safe-tools-only invariant: Apps never run write, admin, or always-ask tools and
//     never display confirmation dialogs or standing grants.
//  5. Enforces per-member per-App rate budget and 4 MiB response size cap.
//  6. Dispatches through ToolInvoker and records an org audit event.
func (s *Service) CallFunction(
	ctx context.Context,
	viewer Viewer,
	appID string,
	fnName string,
	params map[string]any,
	_ bool,
	_ bool,
) (*ToolCallResult, error) {
	rc, err := s.resolveFunctionCall(ctx, viewer, appID, fnName, params)
	if err != nil {
		return nil, err
	}
	if rc.effClass != ClassRead || rc.needsApproval {
		return nil, errForbidden(fmt.Sprintf("%s uses a non-safe tool (%s); apps may only invoke safe read-only tools", rc.fn.Name, rc.effClass))
	}
	return s.executeFunctionCall(ctx, viewer, rc, "app", nil)
}

// ActorCallFunction executes one safe App data function on behalf of an Actor acting for viewer.
// Apps only allow safe read-only tools; write, admin, and always-ask tools are refused even if
// previously published before a tool was reclassified.
func (s *Service) ActorCallFunction(
	ctx context.Context,
	viewer Viewer,
	appID string,
	fnName string,
	params map[string]any,
	approvalVerified bool,
) (*ToolCallResult, error) {
	rc, err := s.resolveFunctionCall(ctx, viewer, appID, fnName, params)
	if err != nil {
		return nil, err
	}
	if rc.effClass != ClassRead || rc.needsApproval {
		return nil, errForbidden(fmt.Sprintf("%s uses a non-safe tool (%s); apps may only invoke safe read-only tools", rc.fn.Name, rc.effClass))
	}
	return s.executeFunctionCall(ctx, viewer, rc, "app_actor", map[string]any{
		"approval_verified": approvalVerified,
	})
}

// ClearGrants revokes all remembered function grants viewer gave appID.
func (s *Service) ClearGrants(ctx context.Context, viewer Viewer, appID string) error {
	if !crypto.IsUUID(appID) {
		return errBadRequest("invalid app id")
	}
	row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
	if err != nil {
		return err
	}
	return s.store.ClearGrants(ctx, row.ID, viewer.UserID)
}

// Delete removes appID if viewer is its owner or an admin (preserving Work vs Control boundary).
func (s *Service) Delete(ctx context.Context, viewer Viewer, appID string, isWorkSurface bool) error {
	if !crypto.IsUUID(appID) {
		return errBadRequest("invalid app id")
	}
	if isWorkSurface && viewer.IsAdmin() {
		row, err := s.store.GetVisible(ctx, viewer.OrgID, appID, viewer.UserID, true)
		if err != nil {
			return err
		}
		if row.OwnerUserID != viewer.UserID {
			return errForbidden("manage shared apps in the Control Center")
		}
	}
	return s.store.Delete(ctx, viewer.OrgID, appID, viewer.UserID, viewer.IsAdmin())
}

func (s *Service) viewerFunctions(ctx context.Context, row *AppRow, viewer Viewer) ([]ViewerFunction, error) {
	out := make([]ViewerFunction, 0, len(row.Functions))
	for _, fn := range row.Functions {
		params := fn.Params
		if params == nil {
			params = map[string]AppParam{}
		}
		args := fn.Args
		if args == nil {
			args = map[string]any{}
		}
		vf := ViewerFunction{
			Name:        fn.Name,
			Description: fn.Description,
			Integration: fn.Integration,
			Tool:        fn.Tool,
			Params:      params,
			Args:        args,
			Confirm:     false,
			Granted:     false,
		}
		if s.invoker == nil {
			reason := "gateway tool runtime is not configured"
			vf.Available = false
			vf.Reason = &reason
			out = append(out, vf)
			continue
		}
		meta, err := s.invoker.CheckReach(ctx, viewer, fn.Integration, fn.Tool)
		if err != nil || meta == nil {
			reason := "unavailable"
			if err != nil {
				reason = err.Error()
			}
			vf.Available = false
			vf.Reason = &reason
			out = append(out, vf)
			continue
		}
		vf.IntegrationLabel = meta.IntegrationLabel
		if meta.NeedsConnection {
			reason := "connect your personal account in Connections to use this app"
			if meta.Reason != "" {
				reason = meta.Reason
			}
			vf.Available = false
			vf.NeedsConnection = true
			vf.Reason = &reason
			out = append(out, vf)
			continue
		}
		if !meta.Available {
			reason := "unavailable"
			if meta.Reason != "" {
				reason = meta.Reason
			}
			vf.Available = false
			vf.Reason = &reason
			out = append(out, vf)
			continue
		}
		effClass := AppFunctionClass(fn, meta.Class, meta.RawName)
		clsStr := string(effClass)
		vf.Class = &clsStr
		if effClass != ClassRead || meta.AlwaysAsk {
			reason := "apps may only use safe read-only tools"
			vf.Available = false
			vf.Reason = &reason
			out = append(out, vf)
			continue
		}
		vf.Available = true
		vf.Confirm = false
		out = append(out, vf)
	}
	return out, nil
}

func summarizeViewerFunctions(vfns []ViewerFunction) (status string, missingConns []string, missingTools []string) {
	if len(vfns) == 0 {
		return "ready", nil, nil
	}
	connSet := map[string]struct{}{}
	toolSet := map[string]struct{}{}
	for _, vf := range vfns {
		if vf.Available {
			continue
		}
		if vf.NeedsConnection {
			connSet[vf.Integration] = struct{}{}
		} else {
			toolSet[vf.Integration+"/"+vf.Tool] = struct{}{}
		}
	}
	for k := range connSet {
		missingConns = append(missingConns, k)
	}
	for k := range toolSet {
		missingTools = append(missingTools, k)
	}
	sort.Strings(missingConns)
	sort.Strings(missingTools)
	switch {
	case len(missingTools) > 0:
		return "unavailable", missingConns, missingTools
	case len(missingConns) > 0:
		return "needs_connection", missingConns, nil
	default:
		return "ready", nil, nil
	}
}

func (s *Service) computeAvailability(ctx context.Context, row *AppRow, viewer Viewer, cache map[string]*ToolMetadata) (string, []string, []string) {
	if len(row.Functions) == 0 {
		return "ready", nil, nil
	}
	if s.invoker == nil {
		missing := make([]string, 0, len(row.Functions))
		for _, fn := range row.Functions {
			missing = append(missing, fn.Integration+"/"+fn.Tool)
		}
		sort.Strings(missing)
		return "unavailable", nil, missing
	}
	connSet := map[string]struct{}{}
	toolSet := map[string]struct{}{}
	for _, fn := range row.Functions {
		key := fn.Integration + "\x00" + fn.Tool
		errKey := "\x00integration_err\x00" + fn.Integration
		meta, seen := cache[key]
		if !seen {
			if prevErr, failed := cache[errKey]; failed {
				meta = &ToolMetadata{Integration: fn.Integration, Tool: fn.Tool, Available: false, Reason: prevErr.Reason}
				cache[key] = meta
			} else if ctx.Err() != nil {
				meta = &ToolMetadata{Integration: fn.Integration, Tool: fn.Tool, Available: false, Reason: ctx.Err().Error()}
				cache[key] = meta
			} else {
				m, err := s.invoker.CheckReach(ctx, viewer, fn.Integration, fn.Tool)
				if err != nil {
					m = &ToolMetadata{Integration: fn.Integration, Tool: fn.Tool, Available: false, Reason: err.Error()}
					cache[errKey] = m
				}
				cache[key] = m
				meta = m
			}
		}
		if meta == nil {
			toolSet[fn.Integration+"/"+fn.Tool] = struct{}{}
			continue
		}
		if meta.NeedsConnection {
			connSet[fn.Integration] = struct{}{}
			continue
		}
		if !meta.Available {
			toolSet[fn.Integration+"/"+fn.Tool] = struct{}{}
			continue
		}
		effClass := AppFunctionClass(fn, meta.Class, meta.RawName)
		if effClass != ClassRead || meta.AlwaysAsk {
			toolSet[fn.Integration+"/"+fn.Tool] = struct{}{}
		}
	}
	var missingConns, missingTools []string
	for k := range connSet {
		missingConns = append(missingConns, k)
	}
	for k := range toolSet {
		missingTools = append(missingTools, k)
	}
	sort.Strings(missingConns)
	sort.Strings(missingTools)
	switch {
	case len(missingTools) > 0:
		return "unavailable", missingConns, missingTools
	case len(missingConns) > 0:
		return "needs_connection", missingConns, nil
	default:
		return "ready", nil, nil
	}
}
