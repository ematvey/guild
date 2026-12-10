package gateway

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const (
	// DefaultRolePrefix is the default Keycloak role prefix used when a connection's allowed_roles is empty.
	DefaultRolePrefix = "mcp:"
	// MemberSecretScope is the integration_secrets.connection_name used for per-user OAuth client secrets.
	MemberSecretScope = "__member__"
	// DefaultSharedConnName is the default named shared connection created for single-tier shared integrations.
	DefaultSharedConnName = "default"
)

var reConnectionName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidateConnectionName validates a named shared connection slug.
func ValidateConnectionName(name string) error {
	if !reConnectionName.MatchString(name) {
		return fmt.Errorf("connection name %q must match %s", name, reConnectionName.String())
	}
	if name == "personal" || name == MemberSecretScope {
		return fmt.Errorf("connection name %q is reserved", name)
	}
	return nil
}

func normalizeRolePrefix(prefix string) string {
	if strings.TrimSpace(prefix) == "" {
		return DefaultRolePrefix
	}
	return prefix
}

func normalizeCeiling(c, fallback string) string {
	switch c {
	case "read", "write", "admin":
		return c
	default:
		return fallback
	}
}

func normalizeAudienceMode(m, fallback string) string {
	switch m {
	case "org", "roles", "admins":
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

// DefaultSharedRole returns the default Keycloak role name for a named shared connection:
//   - "default" -> "<prefix><slug>" (e.g. "mcp:hubspot")
//   - "<name>"  -> "<prefix><slug>:<name>" (e.g. "mcp:hubspot:extended")
func DefaultSharedRole(rolePrefix, slug, connName string) string {
	p := normalizeRolePrefix(rolePrefix)
	if connName == "" || connName == DefaultSharedConnName {
		return p + slug
	}
	return p + slug + ":" + connName
}

// DefaultMemberRole returns the default Keycloak role name for Member Auth ("<prefix><slug>:personal").
func DefaultMemberRole(rolePrefix, slug string) string {
	return normalizeRolePrefix(rolePrefix) + slug + ":personal"
}

// EffectiveSharedRoles returns the roles evaluated for a shared connection when audience_mode == "roles".
func EffectiveSharedRoles(rolePrefix, slug string, conn *SharedConnectionRow) []string {
	if conn == nil || normalizeAudienceMode(conn.AudienceMode, "roles") != "roles" {
		return []string{}
	}
	cleaned := cleanStringSlice(conn.AllowedRoles)
	if len(cleaned) > 0 {
		return cleaned
	}
	return []string{DefaultSharedRole(rolePrefix, slug, conn.Name)}
}

// EffectiveMemberRoles returns the roles evaluated for Member Auth when audience_mode == "roles".
func EffectiveMemberRoles(rolePrefix, slug string, ma *MemberAuthConfig) []string {
	if ma == nil || normalizeAudienceMode(ma.AudienceMode, "org") != "roles" {
		return []string{}
	}
	cleaned := cleanStringSlice(ma.AllowedRoles)
	if len(cleaned) > 0 {
		return cleaned
	}
	return []string{DefaultMemberRole(rolePrefix, slug)}
}

// DeriveIntegrationMode returns "both", "per_user_oauth", or "shared" based on configured connections.
func DeriveIntegrationMode(it *IntegrationRow) string {
	hasShared := len(it.SharedConnections) > 0
	hasMember := it.MemberAuth.Enabled
	switch {
	case hasShared && hasMember:
		return "both"
	case hasMember:
		return "per_user_oauth"
	case hasShared:
		return "shared"
	default:
		if it.Mode == "per_user_oauth" {
			return "per_user_oauth"
		}
		return "shared"
	}
}

// populateEffectiveRoles computes EffectiveRoles and derived Mode on an IntegrationRow in place.
func populateEffectiveRoles(it *IntegrationRow, rolePrefix string) {
	if it.SharedConnections == nil {
		it.SharedConnections = []SharedConnectionRow{}
	}
	sortSharedConnections(it.SharedConnections)
	for i := range it.SharedConnections {
		if it.SharedConnections[i].AllowedRoles == nil {
			it.SharedConnections[i].AllowedRoles = []string{}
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
		it.SharedConnections[i].EffectiveRoles = EffectiveSharedRoles(rolePrefix, it.Name, &it.SharedConnections[i])
	}
	if it.MemberAuth.AllowedRoles == nil {
		it.MemberAuth.AllowedRoles = []string{}
	}
	if it.MemberAuth.RequiredTeams == nil {
		it.MemberAuth.RequiredTeams = []string{}
	}
	if it.MemberAuth.SecretKeys == nil {
		it.MemberAuth.SecretKeys = []string{}
	}
	it.MemberAuth.Method = normalizeMemberAuthMethod(it.MemberAuth.Method)
	it.MemberAuth.Ceiling = normalizeCeiling(it.MemberAuth.Ceiling, "write")
	it.MemberAuth.AudienceMode = normalizeAudienceMode(it.MemberAuth.AudienceMode, "org")
	it.MemberAuth.OAuthConfig = it.OAuthConfig
	it.MemberAuth.EffectiveRoles = EffectiveMemberRoles(rolePrefix, it.Name, &it.MemberAuth)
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

func hasAnyRole(callerRoles []string, required []string) (bool, string) {
	if len(callerRoles) == 0 || len(required) == 0 {
		return false, ""
	}
	have := make(map[string]struct{}, len(callerRoles))
	for _, r := range callerRoles {
		if clean := strings.ToLower(strings.TrimSpace(r)); clean != "" {
			have[clean] = struct{}{}
		}
	}
	for _, req := range required {
		if _, ok := have[strings.ToLower(strings.TrimSpace(req))]; ok {
			return true, req
		}
	}
	return false, ""
}

func legacyTeamGrantCeiling(it *IntegrationRow, teams []string) (bool, string) {
	if it.AudienceMode != "team" || len(it.TeamGrants) == 0 {
		return false, ""
	}
	teamSet := make(map[string]struct{}, len(teams))
	for _, t := range teams {
		if clean := strings.ToLower(strings.TrimSpace(t)); clean != "" {
			teamSet[clean] = struct{}{}
		}
	}
	best := ""
	for teamName, grant := range it.TeamGrants {
		if _, ok := teamSet[strings.ToLower(strings.TrimSpace(teamName))]; !ok {
			continue
		}
		c := normalizeCeiling(grant.Ceiling, "read")
		if best == "" || classRank(c) > classRank(best) {
			best = c
		}
	}
	return best != "", best
}

// RequiredTeamsForMember returns whether any of caller's teams require personal onboarding
// for this integration, plus the matching team names.
func RequiredTeamsForMember(it *IntegrationRow, teams []string) (bool, []string) {
	if !it.MemberAuth.Enabled || len(teams) == 0 {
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
	for teamName, grant := range it.TeamGrants {
		if !grant.Required {
			continue
		}
		clean := strings.TrimSpace(teamName)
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
	rolePrefix string,
) (qualified bool, ceiling string, reason string, adminOverride bool) {
	if conn == nil || !conn.Enabled {
		return false, "", "connection is disabled", false
	}
	connCeiling := normalizeCeiling(conn.Ceiling, "read")
	if caller == nil {
		return false, "", "missing caller identity", false
	}
	if caller.IsBot {
		if !conn.AllowAutonomous {
			return false, "", "autonomous bot access is not enabled on this connection", false
		}
		return true, connCeiling, "autonomous bot access enabled", false
	}

	mode := normalizeAudienceMode(conn.AudienceMode, "roles")
	switch mode {
	case "org":
		return true, connCeiling, "org-wide access", false
	case "admins":
		if caller.Role == "admin" {
			return true, connCeiling, "org admin", false
		}
		return false, "", "restricted to org admins", false
	default: // "roles"
		effRoles := EffectiveSharedRoles(rolePrefix, it.Name, conn)
		if ok, matched := hasAnyRole(caller.Roles, effRoles); ok {
			return true, connCeiling, fmt.Sprintf("matched role %q", matched), false
		}
		// Backward-compatible fallback for legacy team_grants integrations with default connection.
		if conn.Name == DefaultSharedConnName && len(conn.AllowedRoles) == 0 {
			if ok, teamCeiling := legacyTeamGrantCeiling(it, caller.Teams); ok {
				return true, teamCeiling, "matched legacy team grant", false
			}
		}
		if caller.Role == "admin" {
			return true, "admin", fmt.Sprintf("org admin override (missing role %s)", strings.Join(effRoles, " or ")), true
		}
		return false, "", fmt.Sprintf("requires role %s", strings.Join(effRoles, " or ")), false
	}
}

// EvaluateMemberAuth evaluates whether caller qualifies to use personal Member Auth on this integration.
func EvaluateMemberAuth(
	it *IntegrationRow,
	caller *CallerIdentity,
	rolePrefix string,
) (qualified bool, ceiling string, reason string, adminOverride bool) {
	if !it.MemberAuth.Enabled {
		return false, "", "personal authentication is not enabled", false
	}
	if caller == nil || caller.IsBot {
		return false, "", "personal connections are restricted to human members", false
	}
	maCeiling := normalizeCeiling(it.MemberAuth.Ceiling, "write")
	mode := normalizeAudienceMode(it.MemberAuth.AudienceMode, "org")
	switch mode {
	case "org":
		return true, maCeiling, "org-wide personal auth", false
	case "admins":
		if caller.Role == "admin" {
			return true, maCeiling, "org admin", false
		}
		return false, "", "personal auth restricted to org admins", false
	default: // "roles"
		effRoles := EffectiveMemberRoles(rolePrefix, it.Name, &it.MemberAuth)
		if ok, matched := hasAnyRole(caller.Roles, effRoles); ok {
			return true, maCeiling, fmt.Sprintf("matched role %q", matched), false
		}
		// Backward-compatible fallback for legacy per_user_oauth integrations using team_grants.
		if len(it.MemberAuth.AllowedRoles) == 0 {
			if ok, teamCeiling := legacyTeamGrantCeiling(it, caller.Teams); ok {
				return true, teamCeiling, "matched legacy team grant", false
			}
		}
		if caller.Role == "admin" {
			return true, "admin", fmt.Sprintf("org admin override (missing role %s)", strings.Join(effRoles, " or ")), true
		}
		return false, "", fmt.Sprintf("requires role %s", strings.Join(effRoles, " or ")), false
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

func memberConnStatus(mc *MemberConnectionRow) string {
	if mc == nil || mc.Status == "" || mc.Status == "disconnected" {
		return "not_connected"
	}
	return mc.Status
}

// ResolveToolCandidate deterministically selects the highest-priority candidate connection that permits tool.
// Priority order:
//  0. Personal Member Auth (if enabled, qualified, and connected)
//  1..N. Enabled Shared Connections in Priority DESC, Name ASC order
func ResolveToolCandidate(
	it *IntegrationRow,
	tool DiscoveredTool,
	caller *CallerIdentity,
	memberConn *MemberConnectionRow,
	rolePrefix string,
) ToolResolution {
	if it == nil || !it.Enabled {
		return ToolResolution{Allowed: false, Reason: "integration is disabled"}
	}
	en, cls, ask := EffectiveToolPolicy(it, tool)
	if !en {
		return ToolResolution{Allowed: false, ToolClass: cls, AlwaysAsk: ask, Reason: fmt.Sprintf("tool %q is disabled", tool.Name)}
	}

	// Candidate #0: Personal Member Auth (highest priority when connected).
	pendingPersonalStatus := ""
	memberBlockedByCeiling := false
	if !caller.IsBot && it.MemberAuth.Enabled {
		mQual, mCeil, _, mAdminOvr := EvaluateMemberAuth(it, caller, rolePrefix)
		if mQual {
			effCeil := mCeil
			if mAdminOvr {
				effCeil = "admin"
			}
			if classRank(cls) <= classRank(effCeil) {
				st := memberConnStatus(memberConn)
				if st == "connected" {
					return ToolResolution{
						Allowed:         true,
						UsePersonal:     true,
						ConnectionLabel: "personal",
						UpstreamURL:     firstNonEmpty(it.MemberAuth.URLOverride, it.URL),
						ToolClass:       cls,
						AlwaysAsk:       ask,
						Reason:          fmt.Sprintf("allowed via personal (%s, ceiling: %s)", it.MemberAuth.Method, effCeil),
					}
				}
				pendingPersonalStatus = st
			} else {
				memberBlockedByCeiling = true
			}
		}
	}

	// Candidates #1..N: Shared Connections sorted Priority DESC, Name ASC.
	var blockedByOverride bool
	var blockedByCeiling bool
	var highestCeiling string
	for i := range it.SharedConnections {
		conn := &it.SharedConnections[i]
		if !conn.Enabled {
			continue
		}
		sQual, sCeil, _, sAdminOvr := EvaluateSharedConnection(it, conn, caller, rolePrefix)
		if !sQual {
			continue
		}
		if ov, hasOv := conn.ToolOverrides[tool.Name]; hasOv {
			if !ov {
				blockedByOverride = true
				continue
			}
			// Explicit per-tool allow override permits this tool on this connection.
			return ToolResolution{
				Allowed:         true,
				UsePersonal:     false,
				SharedConn:      conn,
				ConnectionLabel: "shared:" + conn.Name,
				UpstreamURL:     firstNonEmpty(conn.URLOverride, it.URL),
				ToolClass:       cls,
				AlwaysAsk:       ask,
				Reason:          fmt.Sprintf("allowed via shared:%s (tool override)", conn.Name),
			}
		}
		effCeil := sCeil
		if sAdminOvr {
			effCeil = "admin"
		}
		if highestCeiling == "" || classRank(effCeil) > classRank(highestCeiling) {
			highestCeiling = effCeil
		}
		if classRank(cls) <= classRank(effCeil) {
			return ToolResolution{
				Allowed:         true,
				UsePersonal:     false,
				SharedConn:      conn,
				ConnectionLabel: "shared:" + conn.Name,
				UpstreamURL:     firstNonEmpty(conn.URLOverride, it.URL),
				ToolClass:       cls,
				AlwaysAsk:       ask,
				Reason:          fmt.Sprintf("allowed via shared:%s (ceiling: %s)", conn.Name, effCeil),
			}
		}
		blockedByCeiling = true
	}

	// No connected candidate permitted the tool. Check if Personal Auth would permit it once connected/reconnected.
	if pendingPersonalStatus == "expired" || pendingPersonalStatus == "error" {
		return ToolResolution{
			Allowed:        false,
			ToolClass:      cls,
			AlwaysAsk:      ask,
			NeedsReconnect: true,
			Reason:         fmt.Sprintf("reconnect personal %s", it.Name),
		}
	}
	if pendingPersonalStatus == "not_connected" {
		return ToolResolution{
			Allowed:         false,
			ToolClass:       cls,
			AlwaysAsk:       ask,
			NeedsConnection: true,
			Reason:          fmt.Sprintf("personal connection required for %s", it.Name),
		}
	}
	if blockedByOverride && !blockedByCeiling {
		return ToolResolution{
			Allowed:   false,
			ToolClass: cls,
			AlwaysAsk: ask,
			Reason:    fmt.Sprintf("tool %q is blocked by connection tool overrides", tool.Name),
		}
	}
	if blockedByCeiling || memberBlockedByCeiling {
		if highestCeiling == "" {
			highestCeiling = normalizeCeiling(it.MemberAuth.Ceiling, "read")
		}
		return ToolResolution{
			Allowed:   false,
			ToolClass: cls,
			AlwaysAsk: ask,
			Reason:    fmt.Sprintf("caller ceiling (%s) does not allow %s-class tool %q", highestCeiling, cls, tool.Name),
		}
	}
	return ToolResolution{
		Allowed:   false,
		ToolClass: cls,
		AlwaysAsk: ask,
		Reason:    fmt.Sprintf("caller does not have access to integration %q", it.Name),
	}
}

// EvaluateIntegrationForCaller produces the detailed Access Tester connection & tool breakdown for one caller.
func EvaluateIntegrationForCaller(
	it *IntegrationRow,
	caller *CallerIdentity,
	memberConn *MemberConnectionRow,
	rolePrefix string,
) (conns []AccessTestConnectionResult, tools []AccessTestToolResult, personalStatus string) {
	personalStatus = "not_applicable"
	conns = make([]AccessTestConnectionResult, 0, len(it.SharedConnections)+1)

	winCounts := map[string]int{}
	tools = make([]AccessTestToolResult, 0, len(it.DiscoveredTools))
	for _, dt := range it.DiscoveredTools {
		en, cls, ask := EffectiveToolPolicy(it, dt)
		res := ResolveToolCandidate(it, dt, caller, memberConn, rolePrefix)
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

	winnerAssigned := false

	// Candidate #0: Personal Member Auth (always listed first when enabled).
	if it.MemberAuth.Enabled {
		mQual, mCeil, mReason, mAdminOvr := EvaluateMemberAuth(it, caller, rolePrefix)
		st := memberConnStatus(memberConn)
		personalStatus = st
		connected := st == "connected"
		isWinner := false
		if mQual && connected {
			isWinner = true
			winnerAssigned = true
		}
		conns = append(conns, AccessTestConnectionResult{
			Name:             "personal",
			Kind:             "personal",
			Label:            fmt.Sprintf("Personal (%s)", it.MemberAuth.Method),
			Priority:         0,
			Enabled:          true,
			Ceiling:          mCeil,
			AudienceMode:     it.MemberAuth.AudienceMode,
			EffectiveRoles:   EffectiveMemberRoles(rolePrefix, it.Name, &it.MemberAuth),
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
		sQual, sCeil, sReason, sAdminOvr := EvaluateSharedConnection(it, sc, caller, rolePrefix)
		st := "org_managed"
		if !sc.Enabled {
			st = "disabled"
		}
		isWinner := false
		if sc.Enabled && sQual && !winnerAssigned {
			isWinner = true
			winnerAssigned = true
		}
		if sCeil == "" {
			sCeil = normalizeCeiling(sc.Ceiling, "read")
		}
		conns = append(conns, AccessTestConnectionResult{
			Name:             sc.Name,
			Kind:             "shared",
			Label:            firstNonEmpty(sc.Label, sc.Name),
			Priority:         sc.Priority,
			Enabled:          sc.Enabled,
			Ceiling:          sCeil,
			AudienceMode:     sc.AudienceMode,
			EffectiveRoles:   EffectiveSharedRoles(rolePrefix, it.Name, sc),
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
