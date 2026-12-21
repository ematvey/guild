package gateway

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const (
	// MemberSecretScope is the integration_secrets.connection_name used for per-user OAuth client secrets.
	MemberSecretScope = "__member__"
	// MemberDCRSecretScope is the integration_secrets.connection_name used for cached dynamic OAuth client registrations.
	MemberDCRSecretScope = "__member_dcr__"
	// DefaultSharedConnName is the default named shared connection created for single-tier shared integrations.
	DefaultSharedConnName = "default"
)

var reConnectionName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidateConnectionName validates a named shared connection slug.
func ValidateConnectionName(name string) error {
	if !reConnectionName.MatchString(name) {
		return fmt.Errorf("connection name %q must match %s", name, reConnectionName.String())
	}
	if name == "personal" || name == MemberSecretScope || name == MemberDCRSecretScope {
		return fmt.Errorf("connection name %q is reserved", name)
	}
	return nil
}

// normalizeCeiling maps a stored ceiling to its canonical value. "" means no ceiling.
func normalizeCeiling(c string) string {
	switch c {
	case "read", "write", "admin":
		return c
	default:
		return ""
	}
}

// ceilingAllows reports whether a ceiling permits a tool class. "" means no ceiling.
func ceilingAllows(toolClass, ceiling string) bool {
	if ceiling == "" {
		return true
	}
	return classRank(toolClass) <= classRank(ceiling)
}

// formatCeilingReason formats the ceiling clause for a resolved connection reason.
func formatCeilingReason(ceiling string) string {
	if ceiling == "" {
		return "no ceiling"
	}
	return "ceiling: " + ceiling
}

func normalizeAudienceMode(m, fallback string) string {
	switch m {
	case "org", "teams", "admins":
		return m
	default:
		return fallback
	}
}

func normalizeMemberAuthMethod(m string) string {
	switch m {
	case "oauth_dcr", "oauth_static", "personal_token":
		return m
	default:
		return "oauth_dcr"
	}
}

func cleanStringSlice(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		clean := strings.TrimSpace(s)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; !dup {
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
	}
	return out
}

// DeriveIntegrationMode returns "both", "per_user_oauth", or "shared" based on configured connections.
func DeriveIntegrationMode(it *IntegrationRow) string {
	hasShared := len(it.SharedConnections) > 0
	hasMember := integrationAllowsMemberAuth(it) && it.MemberAuth.Enabled
	switch {
	case hasShared && hasMember:
		return "both"
	case hasMember:
		return "per_user_oauth"
	case hasShared:
		return "shared"
	default:
		if integrationAllowsMemberAuth(it) && it.Mode == "per_user_oauth" {
			return "per_user_oauth"
		}
		return "shared"
	}
}

// normalizeIntegration computes capabilities, defaults, and derived Mode on an IntegrationRow in place.
func normalizeIntegration(it *IntegrationRow) {
	populateCapabilities(it)
	if it.SharedConnections == nil {
		it.SharedConnections = []SharedConnectionRow{}
	}
	sortSharedConnections(it.SharedConnections)
	for i := range it.SharedConnections {
		it.SharedConnections[i].AudienceMode = normalizeAudienceMode(it.SharedConnections[i].AudienceMode, "teams")
		it.SharedConnections[i].Ceiling = normalizeCeiling(it.SharedConnections[i].Ceiling)
		if it.SharedConnections[i].AllowedTeams == nil {
			it.SharedConnections[i].AllowedTeams = []string{}
		}
		if it.SharedConnections[i].ToolOverrides == nil {
			it.SharedConnections[i].ToolOverrides = map[string]bool{}
		}
		if it.SharedConnections[i].Config == nil {
			it.SharedConnections[i].Config = map[string]any{}
		}
		if it.SharedConnections[i].SecretKeys == nil {
			it.SharedConnections[i].SecretKeys = []string{}
		}
		if it.SharedConnections[i].DiscoveredTools == nil {
			it.SharedConnections[i].DiscoveredTools = []DiscoveredTool{}
		}
	}
	if it.MemberAuth.AllowedTeams == nil {
		it.MemberAuth.AllowedTeams = []string{}
	}
	if it.MemberAuth.RequiredTeams == nil {
		it.MemberAuth.RequiredTeams = []string{}
	}
	if it.MemberAuth.SecretKeys == nil {
		it.MemberAuth.SecretKeys = []string{}
	}
	it.MemberAuth.Method = normalizeMemberAuthMethod(it.MemberAuth.Method)
	it.MemberAuth.Ceiling = normalizeCeiling(it.MemberAuth.Ceiling)
	it.MemberAuth.AudienceMode = normalizeAudienceMode(it.MemberAuth.AudienceMode, "org")
	it.MemberAuth.OAuthConfig = it.OAuthConfig
	it.Mode = DeriveIntegrationMode(it)
}

func sortSharedConnections(conns []SharedConnectionRow) {
	sort.SliceStable(conns, func(i, j int) bool {
		if conns[i].Priority != conns[j].Priority {
			return conns[i].Priority > conns[j].Priority
		}
		return conns[i].Name < conns[j].Name
	})
}

func hasAnyTeam(callerTeams []string, required []string) (bool, string) {
	if len(callerTeams) == 0 || len(required) == 0 {
		return false, ""
	}
	have := make(map[string]struct{}, len(callerTeams))
	for _, t := range callerTeams {
		if clean := strings.ToLower(strings.TrimSpace(t)); clean != "" {
			have[clean] = struct{}{}
		}
	}
	for _, req := range required {
		if clean := strings.TrimSpace(req); clean != "" {
			if _, ok := have[strings.ToLower(clean)]; ok {
				return true, clean
			}
		}
	}
	return false, ""
}

func missingTeamsReason(allowedTeams []string) string {
	if len(allowedTeams) == 0 {
		return "no teams allowed"
	}
	return fmt.Sprintf("requires team %s", strings.Join(allowedTeams, " or "))
}

func adminOverrideTeamsReason(allowedTeams []string) string {
	if len(allowedTeams) == 0 {
		return "org admin override (no teams allowed)"
	}
	return fmt.Sprintf("org admin override (missing team %s)", strings.Join(allowedTeams, " or "))
}

// RequiredTeamsForMember returns whether any of caller's teams require personal onboarding
// for this integration, plus the matching team names.
func RequiredTeamsForMember(it *IntegrationRow, teams []string) (bool, []string) {
	if !integrationAllowsMemberAuth(it) || !it.MemberAuth.Enabled || len(teams) == 0 {
		return false, nil
	}
	teamSet := make(map[string]struct{}, len(teams))
	for _, t := range teams {
		if clean := strings.ToLower(strings.TrimSpace(t)); clean != "" {
			teamSet[clean] = struct{}{}
		}
	}
	seen := make(map[string]struct{})
	var matched []string
	for _, rt := range it.MemberAuth.RequiredTeams {
		clean := strings.TrimSpace(rt)
		if clean == "" {
			continue
		}
		if _, ok := teamSet[strings.ToLower(clean)]; ok {
			if _, dup := seen[strings.ToLower(clean)]; !dup {
				seen[strings.ToLower(clean)] = struct{}{}
				matched = append(matched, clean)
			}
		}
	}
	sort.Strings(matched)
	return len(matched) > 0, matched
}

// EvaluateSharedConnection evaluates whether caller qualifies for one named shared connection.
func EvaluateSharedConnection(
	it *IntegrationRow,
	conn *SharedConnectionRow,
	caller *CallerIdentity,
) (qualified bool, ceiling string, reason string, adminOverride bool) {
	if conn == nil || !conn.Enabled {
		return false, "", "connection is disabled", false
	}
	connCeiling := normalizeCeiling(conn.Ceiling)
	if caller == nil {
		return false, "", "missing caller identity", false
	}
	mode := normalizeAudienceMode(conn.AudienceMode, "teams")
	if caller.IsBot {
		if !conn.AllowAutonomous {
			return false, "", fmt.Sprintf("autonomous agents not permitted on shared:%s", conn.Name), false
		}
		switch mode {
		case "org":
			return true, connCeiling, "autonomous org-wide access", false
		case "admins":
			return false, "", "restricted to human org admins", false
		default: // "teams"
			allowedTeams := cleanStringSlice(conn.AllowedTeams)
			if ok, matched := hasAnyTeam(caller.Teams, allowedTeams); ok {
				return true, connCeiling, fmt.Sprintf("autonomous matched team %q", matched), false
			}
			return false, "", missingTeamsReason(allowedTeams), false
		}
	}

	switch mode {
	case "org":
		return true, connCeiling, "org-wide access", false
	case "admins":
		if caller.Role == "admin" {
			return true, connCeiling, "org admin", false
		}
		return false, "", "restricted to org admins", false
	default: // "teams"
		allowedTeams := cleanStringSlice(conn.AllowedTeams)
		if ok, matched := hasAnyTeam(caller.Teams, allowedTeams); ok {
			return true, connCeiling, fmt.Sprintf("matched team %q", matched), false
		}
		if caller.Role == "admin" {
			return true, connCeiling, adminOverrideTeamsReason(allowedTeams), true
		}
		return false, "", missingTeamsReason(allowedTeams), false
	}
}

// EvaluateMemberAuth evaluates whether caller qualifies to use personal Member Auth on this integration.
func EvaluateMemberAuth(
	it *IntegrationRow,
	caller *CallerIdentity,
) (qualified bool, ceiling string, reason string, adminOverride bool) {
	if !integrationAllowsMemberAuth(it) || !it.MemberAuth.Enabled {
		return false, "", "personal authentication is not enabled", false
	}
	if caller == nil || caller.IsBot {
		return false, "", "personal connections are restricted to human members", false
	}
	maCeiling := normalizeCeiling(it.MemberAuth.Ceiling)
	mode := normalizeAudienceMode(it.MemberAuth.AudienceMode, "org")
	switch mode {
	case "org":
		return true, maCeiling, "org-wide personal auth", false
	case "admins":
		if caller.Role == "admin" {
			return true, maCeiling, "org admin", false
		}
		return false, "", "personal auth restricted to org admins", false
	default: // "teams"
		allowedTeams := cleanStringSlice(it.MemberAuth.AllowedTeams)
		if ok, matched := hasAnyTeam(caller.Teams, allowedTeams); ok {
			return true, maCeiling, fmt.Sprintf("matched team %q", matched), false
		}
		if caller.Role == "admin" {
			return true, maCeiling, adminOverrideTeamsReason(allowedTeams), true
		}
		return false, "", missingTeamsReason(allowedTeams), false
	}
}

// ToolResolution is the deterministic outcome of resolving one tool for one caller on one integration.
type ToolResolution struct {
	Allowed         bool
	UsePersonal     bool
	SharedConn      *SharedConnectionRow // non-nil when Allowed && !UsePersonal
	ConnectionLabel string               // "personal" | "shared:<name>"
	UpstreamURL     string
	ToolClass       string
	AlwaysAsk       bool
	NeedsConnection bool
	NeedsReconnect  bool
	Reason          string
}

// WinningConnection identifies the single active connection selected for one (caller, integration) pair.
// Runtime strictly serves tools ONLY from this winning connection with zero mixing or fallback across connections.
type WinningConnection struct {
	HasWinner           bool
	UsePersonal         bool
	SharedConn          *SharedConnectionRow // non-nil when HasWinner && !UsePersonal
	ConnectionLabel     string               // "personal" | "shared:<name>"
	UpstreamURL         string
	Ceiling             string // effective ceiling for the winning connection ("" means no ceiling; otherwise "read" | "write" | "admin")
	AdminOverride       bool
	NeedsConnection     bool   // true when no connection is active and Personal Auth is qualified but not connected
	NeedsReconnect      bool   // true when no connection is active and Personal Auth is qualified but expired/error
	PendingPersonal     string // "not_connected" | "expired" | "error" when caller qualifies for MemberAuth while a shared fallback won
	PendingPersonalCeil string // effective ceiling if Personal Auth were connected
	Reason              string
}

func memberConnStatus(mc *MemberConnectionRow) string {
	if mc == nil || mc.Status == "" || mc.Status == "disconnected" {
		return "not_connected"
	}
	return mc.Status
}

// SelectWinningConnection deterministically picks the SINGLE active connection for (caller, it):
//  1. Personal Member Auth (if !caller.IsBot, enabled, qualified, and connected) -> Personal wins exclusively.
//  2. Otherwise, the single highest-priority enabled Shared Connection (Priority DESC, Name ASC) caller qualifies for.
//  3. Otherwise, no active connection (reporting NeedsReconnect / NeedsConnection if Personal Auth applies).
func SelectWinningConnection(
	it *IntegrationRow,
	caller *CallerIdentity,
	memberConn *MemberConnectionRow,
) WinningConnection {
	if it == nil || !it.Enabled {
		return WinningConnection{Reason: "integration is disabled"}
	}

	var pendingPersonal string
	var pendingPersonalCeil string

	// Priority #0: Personal Member Auth (exclusively wins when enabled, qualified, and connected).
	if caller != nil && !caller.IsBot && integrationAllowsMemberAuth(it) && it.MemberAuth.Enabled {
		mQual, mCeil, _, mAdminOvr := EvaluateMemberAuth(it, caller)
		if mQual {
			effCeil := mCeil
			st := memberConnStatus(memberConn)
			if st == "connected" {
				return WinningConnection{
					HasWinner:       true,
					UsePersonal:     true,
					ConnectionLabel: "personal",
					UpstreamURL:     firstNonEmpty(it.MemberAuth.URLOverride, it.URL),
					Ceiling:         effCeil,
					AdminOverride:   mAdminOvr,
					Reason:          fmt.Sprintf("personal (%s, %s)", it.MemberAuth.Method, formatCeilingReason(effCeil)),
				}
			}
			pendingPersonal = st
			pendingPersonalCeil = effCeil
		}
	}

	// Priorities #1..N: pick the SINGLE highest-priority enabled Shared Connection caller qualifies for.
	for i := range it.SharedConnections {
		conn := &it.SharedConnections[i]
		if !conn.Enabled {
			continue
		}
		sQual, sCeil, _, sAdminOvr := EvaluateSharedConnection(it, conn, caller)
		if !sQual {
			continue
		}
		effCeil := sCeil
		return WinningConnection{
			HasWinner:           true,
			UsePersonal:         false,
			SharedConn:          conn,
			ConnectionLabel:     "shared:" + conn.Name,
			UpstreamURL:         firstNonEmpty(conn.URLOverride, it.URL),
			Ceiling:             effCeil,
			AdminOverride:       sAdminOvr,
			PendingPersonal:     pendingPersonal,
			PendingPersonalCeil: pendingPersonalCeil,
			Reason:              fmt.Sprintf("shared:%s (%s)", conn.Name, formatCeilingReason(effCeil)),
		}
	}

	// No active connection.
	if pendingPersonal == "expired" || pendingPersonal == "error" {
		return WinningConnection{
			NeedsReconnect:      true,
			PendingPersonal:     pendingPersonal,
			PendingPersonalCeil: pendingPersonalCeil,
			Reason:              fmt.Sprintf("reconnect personal %s", it.Name),
		}
	}
	if pendingPersonal == "not_connected" {
		return WinningConnection{
			NeedsConnection:     true,
			PendingPersonal:     pendingPersonal,
			PendingPersonalCeil: pendingPersonalCeil,
			Reason:              fmt.Sprintf("personal connection required for %s", it.Name),
		}
	}
	return WinningConnection{
		Reason: fmt.Sprintf("caller does not have access to integration %q", it.Name),
	}
}

// winningConnectionToolsForEval returns the isolated tool list for static/read-only evaluations
// (Access Tester, Access Matrix, Member Connections summary) matching strict single-connection selection.
func winningConnectionToolsForEval(it *IntegrationRow, win WinningConnection, mc *MemberConnectionRow) []DiscoveredTool {
	if !win.HasWinner {
		return it.DiscoveredTools
	}
	if win.UsePersonal {
		if mc != nil && len(mc.DiscoveredTools) > 0 {
			return mc.DiscoveredTools
		}
		// A real persisted member connection with 0 discovered tools (e.g. failed or empty probe)
		// must NEVER fall back to shared/integration-level tools.
		if mc != nil && (mc.UserID != "" || mc.ConnectedAt != nil) {
			return nil
		}
		// Synthetic pre-connect / team-simulation fallback is only valid when personal auth
		// targets the same MCP server as the integration summary (no distinct member_url_override
		// backed by shared connections).
		if strings.TrimSpace(it.MemberAuth.URLOverride) != "" && len(it.SharedConnections) > 0 {
			return nil
		}
		return it.DiscoveredTools
	}
	if win.SharedConn != nil && len(win.SharedConn.DiscoveredTools) > 0 {
		return win.SharedConn.DiscoveredTools
	}
	return it.DiscoveredTools
}

// ResolveToolForWinner evaluates whether tool is permitted on the single winning connection win.
// There is ZERO fallback to lower-priority connections.
func ResolveToolForWinner(
	it *IntegrationRow,
	win WinningConnection,
	tool DiscoveredTool,
) ToolResolution {
	if it == nil || !it.Enabled {
		return ToolResolution{Allowed: false, Reason: "integration is disabled"}
	}
	en, cls, ask := EffectiveToolPolicy(it, tool)
	if !en {
		return ToolResolution{Allowed: false, ToolClass: cls, AlwaysAsk: ask, Reason: fmt.Sprintf("tool %q is disabled", tool.Name)}
	}

	if !win.HasWinner {
		return ToolResolution{
			Allowed:         false,
			ToolClass:       cls,
			AlwaysAsk:       ask,
			NeedsConnection: win.NeedsConnection,
			NeedsReconnect:  win.NeedsReconnect,
			Reason:          win.Reason,
		}
	}

	if win.UsePersonal {
		if ceilingAllows(cls, win.Ceiling) {
			return ToolResolution{
				Allowed:         true,
				UsePersonal:     true,
				ConnectionLabel: win.ConnectionLabel,
				UpstreamURL:     win.UpstreamURL,
				ToolClass:       cls,
				AlwaysAsk:       ask,
				Reason:          fmt.Sprintf("allowed via %s", win.Reason),
			}
		}
		return ToolResolution{
			Allowed:   false,
			ToolClass: cls,
			AlwaysAsk: ask,
			Reason:    fmt.Sprintf("caller ceiling (%s) on personal connection does not allow %s-class tool %q", win.Ceiling, cls, tool.Name),
		}
	}

	// Winning connection is a single SharedConnectionRow (NO fallback to lower-priority shared connections).
	conn := win.SharedConn
	if ov, hasOv := conn.ToolOverrides[tool.Name]; hasOv {
		if !ov {
			return ToolResolution{
				Allowed:   false,
				ToolClass: cls,
				AlwaysAsk: ask,
				Reason:    fmt.Sprintf("tool %q is blocked by tool overrides on shared:%s", tool.Name, conn.Name),
			}
		}
		return ToolResolution{
			Allowed:         true,
			UsePersonal:     false,
			SharedConn:      conn,
			ConnectionLabel: win.ConnectionLabel,
			UpstreamURL:     win.UpstreamURL,
			ToolClass:       cls,
			AlwaysAsk:       ask,
			Reason:          fmt.Sprintf("allowed via shared:%s (tool override)", conn.Name),
		}
	}
	if ceilingAllows(cls, win.Ceiling) {
		return ToolResolution{
			Allowed:         true,
			UsePersonal:     false,
			SharedConn:      conn,
			ConnectionLabel: win.ConnectionLabel,
			UpstreamURL:     win.UpstreamURL,
			ToolClass:       cls,
			AlwaysAsk:       ask,
			Reason:          fmt.Sprintf("allowed via %s", win.Reason),
		}
	}

	// Denied by the winning shared connection's ceiling. If caller qualifies for Personal Auth
	// with a sufficient ceiling, guide them to connect/reconnect their personal account.
	if win.PendingPersonal != "" && ceilingAllows(cls, win.PendingPersonalCeil) {
		if win.PendingPersonal == "expired" || win.PendingPersonal == "error" {
			return ToolResolution{
				Allowed:        false,
				ToolClass:      cls,
				AlwaysAsk:      ask,
				NeedsReconnect: true,
				Reason:         fmt.Sprintf("reconnect personal %s", it.Name),
			}
		}
		if win.PendingPersonal == "not_connected" {
			return ToolResolution{
				Allowed:         false,
				ToolClass:       cls,
				AlwaysAsk:       ask,
				NeedsConnection: true,
				Reason:          fmt.Sprintf("personal connection required for %s", it.Name),
			}
		}
	}

	return ToolResolution{
		Allowed:   false,
		ToolClass: cls,
		AlwaysAsk: ask,
		Reason:    fmt.Sprintf("caller ceiling (%s) on shared:%s does not allow %s-class tool %q", win.Ceiling, conn.Name, cls, tool.Name),
	}
}

// ResolveToolCandidate selects the single winning connection for (caller, it) and evaluates tool on it.
func ResolveToolCandidate(
	it *IntegrationRow,
	tool DiscoveredTool,
	caller *CallerIdentity,
	memberConn *MemberConnectionRow,
) ToolResolution {
	win := SelectWinningConnection(it, caller, memberConn)
	return ResolveToolForWinner(it, win, tool)
}

// EvaluateIntegrationForCaller produces the detailed Access Tester connection & tool breakdown for one caller
// using strict single-winning-connection selection matching runtime.
func EvaluateIntegrationForCaller(
	it *IntegrationRow,
	caller *CallerIdentity,
	memberConn *MemberConnectionRow,
) (conns []AccessTestConnectionResult, tools []AccessTestToolResult, personalStatus string) {
	personalStatus = "not_applicable"
	conns = make([]AccessTestConnectionResult, 0, len(it.SharedConnections)+1)

	win := SelectWinningConnection(it, caller, memberConn)
	evalTools := winningConnectionToolsForEval(it, win, memberConn)

	winCounts := map[string]int{}
	tools = make([]AccessTestToolResult, 0, len(evalTools))
	for _, dt := range evalTools {
		en, cls, ask := EffectiveToolPolicy(it, dt)
		res := ResolveToolForWinner(it, win, dt)
		if res.Allowed && res.ConnectionLabel != "" {
			winCounts[res.ConnectionLabel]++
		}
		tools = append(tools, AccessTestToolResult{
			Name:              dt.Name,
			Class:             cls,
			Enabled:           en,
			AlwaysAsk:         ask,
			Allowed:           res.Allowed,
			WinningConnection: res.ConnectionLabel,
			Reason:            res.Reason,
		})
	}

	// Candidate #0: Personal Member Auth (always listed first when enabled).
	if integrationAllowsMemberAuth(it) && it.MemberAuth.Enabled {
		mQual, mCeil, mReason, mAdminOvr := EvaluateMemberAuth(it, caller)
		st := memberConnStatus(memberConn)
		personalStatus = st
		connected := st == "connected"
		isWinner := win.HasWinner && win.UsePersonal
		conns = append(conns, AccessTestConnectionResult{
			Name:             "personal",
			Kind:             "personal",
			Label:            fmt.Sprintf("Personal (%s)", it.MemberAuth.Method),
			Priority:         0,
			Enabled:          true,
			Ceiling:          mCeil,
			AudienceMode:     it.MemberAuth.AudienceMode,
			AllowedTeams:     append([]string{}, it.MemberAuth.AllowedTeams...),
			Qualified:        mQual,
			AdminOverride:    mAdminOvr,
			Connected:        connected,
			Status:           st,
			IsWinner:         isWinner,
			WinningToolCount: winCounts["personal"],
			Reason:           mReason,
		})
	}

	// Candidates #1..N: Shared Connections in Priority DESC, Name ASC order.
	for i := range it.SharedConnections {
		sc := &it.SharedConnections[i]
		sQual, sCeil, sReason, sAdminOvr := EvaluateSharedConnection(it, sc, caller)
		st := "org_managed"
		if !sc.Enabled {
			st = "disabled"
		}
		isWinner := win.HasWinner && !win.UsePersonal && win.SharedConn != nil && win.SharedConn.Name == sc.Name
		conns = append(conns, AccessTestConnectionResult{
			Name:             sc.Name,
			Kind:             "shared",
			Label:            firstNonEmpty(sc.Label, sc.Name),
			Priority:         sc.Priority,
			Enabled:          sc.Enabled,
			Ceiling:          sCeil,
			AudienceMode:     sc.AudienceMode,
			AllowedTeams:     append([]string{}, sc.AllowedTeams...),
			AllowAutonomous:  sc.AllowAutonomous,
			Qualified:        sQual,
			AdminOverride:    sAdminOvr,
			Connected:        sc.Enabled,
			Status:           st,
			IsWinner:         isWinner,
			WinningToolCount: winCounts["shared:"+sc.Name],
			Reason:           sReason,
		})
	}

	return conns, tools, personalStatus
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
