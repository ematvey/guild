package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
)

// MCPRouter serves curated Org & Personal MCP tools for Direct OIDC clients (`/mcp`, `/mcp/{slug}`),
// Substrate Actors (`/internal/actor-mcp`), and safe read-only App functions.
// Hot-path tool listing, resolution, and secret lookup read from Store's atomic in-RAM RuntimeSnapshot.
const (
	memberEmptyProbeCooldown = 60 * time.Second
	sharedEmptyProbeCooldown = 60 * time.Second
	adminAutoProbeCooldown   = 60 * time.Second
	memberToolSyncTTL        = 15 * time.Minute
	sharedToolSyncTTL        = 15 * time.Minute
	// DefaultToolSyncInterval is the default background cadence for syncing enabled
	// integrations' MCP tool catalogs (diff-before-write).
	DefaultToolSyncInterval = 30 * time.Minute
)

type probeCall struct {
	done  chan struct{}
	tools []DiscoveredTool
	err   error
}

// ProbeIfStaleResult describes the outcome of a freshness-gated integration probe.
type ProbeIfStaleResult struct {
	Tools            []DiscoveredTool
	ProbedConnection string
	Fresh            bool
	Skipped          bool
	Reason           string
}

type MCPRouter struct {
	store     *Store
	oauth     *OAuthManager
	mcpClient *mcp.Client
	policy    mcp.URLPolicy

	probeMu         sync.Mutex
	emptyProbeUntil map[string]time.Time
	inFlightProbes  map[string]*probeCall
	lastSyncedAt    map[string]time.Time

	guildServerURL   string
	guildInternalKey string
	guildHTTPClient  *http.Client

	version      string
	publicOrigin string
}

func discoveredToolsEqual(a, b []DiscoveredTool) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	ab, aerr := json.Marshal(a)
	bb, berr := json.Marshal(b)
	if aerr != nil || berr != nil {
		return false
	}
	return string(ab) == string(bb)
}

func isUnknownToolError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "unknown tool") ||
		strings.Contains(lower, "tool not found") ||
		strings.Contains(lower, "method not found")
}

// NewMCPRouter constructs the unified Tool Gateway MCP router.
func NewMCPRouter(store *Store, oauth *OAuthManager, mcpClient *mcp.Client, policy mcp.URLPolicy) *MCPRouter {
	if mcpClient == nil {
		mcpClient = mcp.NewClient(policy)
	}
	return &MCPRouter{
		store:           store,
		oauth:           oauth,
		mcpClient:       mcpClient,
		policy:          policy,
		guildHTTPClient: &http.Client{Timeout: 20 * time.Second},
		version:         "dev",
	}
}

func classifyDefaultTool(name string, annotations map[string]any) string {
	if annotations != nil {
		if c, ok := annotations["guildClass"].(string); ok && (c == "read" || c == "write" || c == "admin") {
			return c
		}
		if ro, ok := annotations["readOnlyHint"].(bool); ok && ro {
			return "read"
		}
		if dest, ok := annotations["destructiveHint"].(bool); ok && dest {
			return "write"
		}
	}
	low := strings.ToLower(name)
	for _, prefix := range []string{"get", "list", "search", "read", "fetch", "find", "query", "describe", "lookup", "show", "view", "count", "check", "retrieve", "browse"} {
		if low == prefix || strings.HasPrefix(low, prefix+"_") || strings.HasPrefix(low, prefix+"-") || strings.HasPrefix(low, prefix+".") {
			return "read"
		}
	}
	return "write"
}

// buildSharedConnectionHeaders constructs outbound auth headers for one named shared connection
// using the in-RAM decrypted secret cache (0 Postgres queries on cache hit).
func (r *MCPRouter) buildSharedConnectionHeaders(
	ctx context.Context,
	it *IntegrationRow,
	conn *SharedConnectionRow,
	caller *CallerIdentity,
) (map[string]string, error) {
	connName := DefaultSharedConnName
	if conn != nil && conn.Name != "" {
		connName = conn.Name
	}
	secrets, err := r.store.CachedSharedSecrets(ctx, it.OrgID, it.Name, connName)
	if err != nil {
		return nil, err
	}

	// Merge integration-level config with connection-level config (connection config wins).
	mergedCfg := map[string]any{}
	for k, v := range it.Config {
		mergedCfg[k] = v
	}
	if conn != nil {
		for k, v := range conn.Config {
			mergedCfg[k] = v
		}
	}

	headers := map[string]string{}
	if rawMap, ok := mergedCfg["header_map"].(map[string]any); ok {
		for hdr, rawTmpl := range rawMap {
			tmpl, _ := rawTmpl.(string)
			val := tmpl
			for k, sv := range secrets {
				val = strings.ReplaceAll(val, "{{"+k+"}}", sv)
			}
			if val != "" {
				headers[hdr] = val
			}
		}
	} else {
		for k, v := range secrets {
			if k == "oauth_client_secret" {
				continue
			}
			switch strings.ToLower(k) {
			case "authorization":
				headers["Authorization"] = v
			case "bearer_token", "token", "api_key":
				if _, exists := headers["Authorization"]; !exists {
					headers["Authorization"] = "Bearer " + v
				}
			default:
				headers[k] = v
			}
		}
	}

	if caller != nil && !caller.IsBot && caller.Email != "" {
		if imp, _ := mergedCfg["impersonate_header"].(string); imp != "" {
			headers[imp] = caller.Email
		}
	}
	return headers, nil
}

// ProbeIntegration tests connectivity to an Integration's MCP endpoint and updates discovered_tools.
// If connName is non-empty, probes that named shared connection (or "personal"). Otherwise probes the
// highest-priority enabled shared connection, or falls back to Member Auth / catalog preview.
func (r *MCPRouter) ProbeIntegration(
	ctx context.Context,
	orgID, slug, connName string,
	caller *CallerIdentity,
) ([]DiscoveredTool, string, error) {
	it, err := r.store.GetIntegration(ctx, orgID, slug)
	if err != nil {
		return nil, "", err
	}
	if it == nil {
		return nil, "", errors.New("integration not found")
	}

	var (
		targetURL        string
		headers          map[string]string
		probedConn       string
		targetSharedConn string
		useMember        bool
	)

	persistProbe := func(status, errMsg string, tools []DiscoveredTool) error {
		if targetSharedConn != "" {
			return r.store.UpdateSharedConnectionProbeResult(ctx, orgID, slug, targetSharedConn, status, errMsg, tools)
		}
		return r.store.UpdateProbeResult(ctx, orgID, slug, status, errMsg, tools)
	}

	connName = strings.TrimSpace(connName)
	if connName != "" {
		if connName == "personal" || connName == MemberSecretScope {
			if !it.MemberAuth.Enabled {
				return nil, "", errors.New("personal authentication is not enabled on this integration")
			}
			useMember = true
			probedConn = "personal"
			targetURL = firstNonEmpty(it.MemberAuth.URLOverride, it.URL)
		} else {
			var found *SharedConnectionRow
			for i := range it.SharedConnections {
				if it.SharedConnections[i].Name == connName {
					cp := it.SharedConnections[i]
					found = &cp
					break
				}
			}
			if found == nil {
				return nil, "", fmt.Errorf("shared connection %q not found", connName)
			}
			targetSharedConn = found.Name
			probedConn = "shared:" + found.Name
			targetURL = firstNonEmpty(found.URLOverride, it.URL)
			headers, err = r.buildSharedConnectionHeaders(ctx, it, found, caller)
			if err != nil {
				_ = persistProbe("error", err.Error(), nil)
				return nil, probedConn, err
			}
		}
	} else {
		// Pick highest-priority enabled shared connection first (SharedConnections is sorted Priority DESC, Name ASC).
		var best *SharedConnectionRow
		for i := range it.SharedConnections {
			if it.SharedConnections[i].Enabled {
				cp := it.SharedConnections[i]
				best = &cp
				break
			}
		}
		if best != nil {
			targetSharedConn = best.Name
			probedConn = "shared:" + best.Name
			targetURL = firstNonEmpty(best.URLOverride, it.URL)
			headers, err = r.buildSharedConnectionHeaders(ctx, it, best, caller)
			if err != nil {
				_ = persistProbe("error", err.Error(), nil)
				return nil, probedConn, err
			}
		} else if it.MemberAuth.Enabled {
			useMember = true
			probedConn = "personal"
			targetURL = firstNonEmpty(it.MemberAuth.URLOverride, it.URL)
		} else {
			probedConn = "shared:" + DefaultSharedConnName
			targetURL = it.URL
			headers, err = r.buildSharedConnectionHeaders(ctx, it, nil, caller)
			if err != nil {
				_ = persistProbe("error", err.Error(), nil)
				return nil, probedConn, err
			}
		}
	}

	if targetURL == "" {
		return nil, probedConn, errors.New("integration URL is empty")
	}
	if _, err := mcp.ValidateURL(ctx, targetURL, r.policy); err != nil {
		_ = persistProbe("error", err.Error(), nil)
		return nil, probedConn, err
	}

	if useMember {
		if caller != nil && !caller.IsBot && caller.UserID != "" {
			headers, err = r.oauth.ResolveMemberHeaders(ctx, it.OrgID, caller.UserID, it.Name, false)
		} else {
			err = fmt.Errorf("integration %q requires a verified human Member connection", it.Name)
		}
		if err != nil {
			// For Member-Auth-only integrations with no admin personal connection yet, fall back to catalog tool preview.
			if cat, ok := LookupCatalog(it.Kind); ok && len(cat.ToolPreview) > 0 {
				discovered := make([]DiscoveredTool, 0, len(cat.ToolPreview))
				for _, tp := range cat.ToolPreview {
					discovered = append(discovered, DiscoveredTool{
						Name:        tp.Name,
						Description: tp.Description,
						Class:       classifyDefaultTool(tp.Name, nil),
					})
				}
				if err := persistProbe("ok", "", discovered); err != nil {
					return nil, "catalog_preview", fmt.Errorf("persist probe result: %w", err)
				}
				return discovered, "catalog_preview", nil
			}
			_ = persistProbe("error", err.Error(), nil)
			return nil, probedConn, err
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, tools, err := r.mcpClient.ListTools(probeCtx, targetURL, headers)
	if err != nil && useMember && it.MemberAuth.Method != "personal_token" && caller != nil && !caller.IsBot && caller.UserID != "" {
		var statusErr *mcp.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
			if refreshed, rerr := r.oauth.ResolveMemberHeadersIfStale(probeCtx, it.OrgID, caller.UserID, it.Name, headers["Authorization"]); rerr == nil {
				_, tools, err = r.mcpClient.ListTools(probeCtx, targetURL, refreshed)
			}
		}
	}
	if err != nil {
		_ = persistProbe("error", err.Error(), nil)
		return nil, probedConn, err
	}
	discovered := make([]DiscoveredTool, 0, len(tools))
	for _, t := range tools {
		discovered = append(discovered, DiscoveredTool{
			Name:        t.Name,
			Description: t.Description,
			Class:       classifyDefaultTool(t.Name, t.Annotations),
			InputSchema: t.InputSchema,
		})
	}
	if err := persistProbe("ok", "", discovered); err != nil {
		return nil, probedConn, fmt.Errorf("persist probe result: %w", err)
	}
	if useMember && caller != nil && !caller.IsBot && caller.UserID != "" {
		_ = r.store.UpdateMemberConnectionTools(ctx, orgID, caller.UserID, slug, discovered)
	}
	return discovered, probedConn, nil
}

// ProbeMemberConnection probes the live MCP tool list for one Member's personal connection,
// persists the discovered tool definitions & input schemas on member_integration_connections,
// and returns them.
func (r *MCPRouter) ProbeMemberConnection(ctx context.Context, it *IntegrationRow, caller *CallerIdentity) ([]DiscoveredTool, error) {
	if it == nil || caller == nil || caller.IsBot || caller.UserID == "" || !it.MemberAuth.Enabled {
		return nil, errors.New("personal connection probe requires an enabled member_auth integration and human caller")
	}
	probeKey := "member:" + it.OrgID + ":" + caller.UserID + ":" + it.Name
	r.probeMu.Lock()
	delete(r.emptyProbeUntil, probeKey)
	r.probeMu.Unlock()
	targetURL := firstNonEmpty(it.MemberAuth.URLOverride, it.URL)
	if targetURL == "" {
		return nil, errors.New("integration URL is empty")
	}
	if _, err := mcp.ValidateURL(ctx, targetURL, r.policy); err != nil {
		return nil, err
	}
	headers, creds, err := r.oauth.resolveMemberHeadersWithVersion(ctx, it.OrgID, caller.UserID, it.Name, false)
	if err != nil {
		return nil, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, tools, err := r.mcpClient.ListTools(probeCtx, targetURL, headers)
	transientRefreshErr := false
	if err != nil && it.MemberAuth.Method != "personal_token" {
		var statusErr *mcp.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
			refreshed, refreshedCreds, rerr := r.oauth.resolveMemberHeadersIfStaleWithVersion(probeCtx, it.OrgID, caller.UserID, it.Name, headers["Authorization"])
			if rerr == nil {
				creds = refreshedCreds
				if refreshed["Authorization"] != headers["Authorization"] {
					_, tools, err = r.mcpClient.ListTools(probeCtx, targetURL, refreshed)
				}
			} else if isTerminalOAuthRefreshError(rerr) {
				err = rerr
			} else {
				transientRefreshErr = true
				err = rerr
			}
		}
	}
	if err != nil {
		var statusErr *mcp.HTTPStatusError
		markExpired := !transientRefreshErr &&
			((errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized) || isTerminalOAuthRefreshError(err))
		_ = r.store.RecordMemberConnectionProbeError(
			ctx, it.OrgID, caller.UserID, it.Name,
			creds.oauthEnc, creds.headersEnc,
			markExpired, err.Error(),
		)
		return nil, err
	}

	discovered := make([]DiscoveredTool, 0, len(tools))
	for _, t := range tools {
		discovered = append(discovered, DiscoveredTool{
			Name:        t.Name,
			Description: t.Description,
			Class:       classifyDefaultTool(t.Name, t.Annotations),
			InputSchema: t.InputSchema,
		})
	}
	if err := r.store.UpdateMemberConnectionToolsIfUnchanged(
		ctx, it.OrgID, caller.UserID, it.Name,
		creds.oauthEnc, creds.headersEnc,
		discovered,
	); err != nil {
		return discovered, err
	}
	// Personal-only integrations have no shared connection to probe; whenever any member
	// connection probes cleanly and its tool catalog differs (or the org probe was in error),
	// keep integrations.discovered_tools synchronized with the live MCP catalog.
	hasShared := false
	for i := range it.SharedConnections {
		if it.SharedConnections[i].Enabled {
			hasShared = true
			break
		}
	}
	if !hasShared && (it.LastProbeStatus != "ok" || !discoveredToolsEqual(it.DiscoveredTools, discovered)) {
		_ = r.store.UpdateProbeResult(ctx, it.OrgID, it.Name, "ok", "", discovered)
	}
	r.recordLastSynced("member:" + it.OrgID + ":" + caller.UserID + ":" + it.Name)
	return discovered, nil
}

func (r *MCPRouter) recordLastSynced(key string) {
	r.probeMu.Lock()
	if r.lastSyncedAt == nil {
		r.lastSyncedAt = make(map[string]time.Time)
	}
	r.lastSyncedAt[key] = time.Now()
	r.probeMu.Unlock()
}

func (r *MCPRouter) isFreshlySynced(key string, baseline time.Time, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	r.probeMu.Lock()
	ts := r.lastSyncedAt[key]
	r.probeMu.Unlock()
	if !ts.IsZero() && time.Since(ts) < ttl {
		return true
	}
	if !baseline.IsZero() && time.Since(baseline) < ttl {
		return true
	}
	return false
}

// ProbeIntegrationIfStale probes an enabled integration only when its cached tool catalog
// is missing, errored, or older than maxAge. Disabled integrations are always skipped.
func (r *MCPRouter) ProbeIntegrationIfStale(
	ctx context.Context,
	orgID, slug, connName string,
	maxAge time.Duration,
	caller *CallerIdentity,
) (ProbeIfStaleResult, error) {
	it, err := r.store.GetIntegration(ctx, orgID, slug)
	if err != nil {
		return ProbeIfStaleResult{}, err
	}
	if it == nil {
		return ProbeIfStaleResult{}, errors.New("integration not found")
	}
	if !it.Enabled {
		return ProbeIfStaleResult{Skipped: true, Reason: "disabled", Tools: it.DiscoveredTools}, nil
	}
	probeKey := "admin:" + orgID + ":" + slug + ":" + strings.TrimSpace(connName)
	if maxAge > 0 && it.LastProbeStatus == "ok" && len(it.DiscoveredTools) > 0 {
		var baseline time.Time
		if it.LastProbedAt != nil {
			baseline = *it.LastProbedAt
		}
		if r.isFreshlySynced(probeKey, baseline, maxAge) {
			return ProbeIfStaleResult{Fresh: true, Tools: it.DiscoveredTools}, nil
		}
	}

	hasEnabledShared := false
	for i := range it.SharedConnections {
		if it.SharedConnections[i].Enabled {
			hasEnabledShared = true
			break
		}
	}
	personalOnly := !hasEnabledShared && strings.TrimSpace(connName) == "" && it.MemberAuth.Enabled

	r.probeMu.Lock()
	if until := r.emptyProbeUntil[probeKey]; !until.IsZero() && time.Now().Before(until) {
		r.probeMu.Unlock()
		return ProbeIfStaleResult{Skipped: true, Reason: "cooldown", Tools: it.DiscoveredTools}, nil
	}
	if _, active := r.inFlightProbes[probeKey]; active {
		r.probeMu.Unlock()
		return ProbeIfStaleResult{Skipped: true, Reason: "in_flight", Tools: it.DiscoveredTools}, nil
	}
	call := &probeCall{done: make(chan struct{})}
	if r.inFlightProbes == nil {
		r.inFlightProbes = make(map[string]*probeCall)
	}
	r.inFlightProbes[probeKey] = call
	r.probeMu.Unlock()

	defer func() {
		r.probeMu.Lock()
		delete(r.inFlightProbes, probeKey)
		r.probeMu.Unlock()
		close(call.done)
	}()

	if personalOnly {
		targetUserID := ""
		if caller != nil && !caller.IsBot && caller.UserID != "" {
			if mc, mcErr := r.store.GetMemberConnection(ctx, orgID, caller.UserID, slug); mcErr == nil && mc != nil && mc.Status == "connected" {
				targetUserID = caller.UserID
			}
		}
		if targetUserID == "" {
			if uid, uerr := r.store.FindHealthyConnectedMemberUserID(ctx, orgID, slug); uerr == nil && uid != "" {
				targetUserID = uid
			}
		}
		if targetUserID == "" {
			return ProbeIfStaleResult{Skipped: true, Reason: "no_connected_member", Tools: it.DiscoveredTools}, nil
		}
		tools, err := r.ProbeMemberConnection(ctx, it, &CallerIdentity{OrgID: orgID, UserID: targetUserID})
		if err != nil {
			r.probeMu.Lock()
			if r.emptyProbeUntil == nil {
				r.emptyProbeUntil = make(map[string]time.Time)
			}
			r.emptyProbeUntil[probeKey] = time.Now().Add(adminAutoProbeCooldown)
			r.probeMu.Unlock()
			return ProbeIfStaleResult{ProbedConnection: "personal"}, err
		}
		r.recordLastSynced(probeKey)
		return ProbeIfStaleResult{Tools: tools, ProbedConnection: "personal"}, nil
	}

	tools, probedConn, err := r.ProbeIntegration(ctx, orgID, slug, connName, caller)
	if err != nil {
		r.probeMu.Lock()
		if r.emptyProbeUntil == nil {
			r.emptyProbeUntil = make(map[string]time.Time)
		}
		r.emptyProbeUntil[probeKey] = time.Now().Add(adminAutoProbeCooldown)
		r.probeMu.Unlock()
		return ProbeIfStaleResult{ProbedConnection: probedConn}, err
	}
	r.recordLastSynced(probeKey)
	return ProbeIfStaleResult{Tools: tools, ProbedConnection: probedConn}, nil
}

// TriggerBackgroundSync launches a non-blocking single-flight probe for an enabled integration.
func (r *MCPRouter) TriggerBackgroundSync(orgID, slug, connName string, caller *CallerIdentity) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = r.ProbeIntegrationIfStale(ctx, orgID, slug, connName, 0, caller)
	}()
}

// StartToolSync periodically refreshes stale MCP tool catalogs for enabled integrations across orgs.
func (r *MCPRouter) StartToolSync(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	if r == nil || interval <= 0 {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	go func() {
		initialDelay := min(30*time.Second, interval)
		timer := time.NewTimer(initialDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		r.SyncStaleToolsPass(ctx, interval, logger)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.SyncStaleToolsPass(ctx, interval, logger)
			}
		}
	}()
}

// SyncStaleToolsPass runs one staggered pass refreshing enabled integrations whose tool
// catalogs are older than maxAge (diff-before-write avoids noise when unchanged).
func (r *MCPRouter) SyncStaleToolsPass(ctx context.Context, maxAge time.Duration, logger *slog.Logger) {
	if r == nil || r.store == nil {
		return
	}
	integrations, err := r.store.ListEnabledIntegrationsForToolSync(ctx)
	if err != nil {
		if logger != nil && ctx.Err() == nil {
			logger.Warn("tool sync list enabled integrations failed", "err", err)
		}
		return
	}
	for i := range integrations {
		if ctx.Err() != nil {
			return
		}
		it := integrations[i]
		if !it.Enabled {
			continue
		}
		if len(it.SharedConnections) > 0 {
			for j := range it.SharedConnections {
				if ctx.Err() != nil {
					return
				}
				sc := it.SharedConnections[j]
				if !sc.Enabled {
					continue
				}
				if maxAge > 0 && sc.LastProbeStatus == "ok" && len(sc.DiscoveredTools) > 0 &&
					sc.LastProbedAt != nil && time.Since(*sc.LastProbedAt) < maxAge {
					continue
				}
				callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				_, _, _ = r.ProbeIntegration(callCtx, it.OrgID, it.Name, sc.Name, nil)
				cancel()
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
			}
			continue
		}
		if !it.MemberAuth.Enabled {
			continue
		}
		if maxAge > 0 && it.LastProbeStatus == "ok" && len(it.DiscoveredTools) > 0 &&
			it.LastProbedAt != nil && time.Since(*it.LastProbedAt) < maxAge {
			continue
		}
		uid, uerr := r.store.FindHealthyConnectedMemberUserID(ctx, it.OrgID, it.Name)
		if uerr != nil || uid == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, _ = r.ProbeMemberConnection(callCtx, &it, &CallerIdentity{OrgID: it.OrgID, UserID: uid})
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ensureSharedConnectionTools lazily probes an enabled Shared Connection when its own
// cached discovered_tools list is empty, ensuring tools/call and discovery never inherit
// another connection's metadata or authorize a tool using guessed annotations.
// Concurrent callers share one single-flight probe and failures enter a cooldown so a
// broken upstream MCP server cannot stall repeated App or catalog checks.
func (r *MCPRouter) ensureSharedConnectionTools(
	ctx context.Context,
	it *IntegrationRow,
	sc *SharedConnectionRow,
	caller *CallerIdentity,
) ([]DiscoveredTool, error) {
	if it == nil || sc == nil {
		return nil, errors.New("shared connection is not configured")
	}
	probeKey := "shared:" + it.OrgID + ":" + it.Name + ":" + sc.Name
	if len(sc.DiscoveredTools) > 0 {
		var baseline time.Time
		if sc.LastProbedAt != nil {
			baseline = *sc.LastProbedAt
		}
		if it.Enabled && sc.Enabled && !r.isFreshlySynced(probeKey, baseline, sharedToolSyncTTL) {
			r.triggerSharedConnectionRefresh(it, sc, caller)
		}
		return sc.DiscoveredTools, nil
	}
	targetURL := firstNonEmpty(sc.URLOverride, it.URL)
	if targetURL == "" {
		return nil, errors.New("integration URL is empty")
	}

	r.probeMu.Lock()
	if until := r.emptyProbeUntil[probeKey]; !until.IsZero() && time.Now().Before(until) {
		r.probeMu.Unlock()
		return nil, errors.New("shared connection probe in cooldown")
	}
	if call, ok := r.inFlightProbes[probeKey]; ok {
		r.probeMu.Unlock()
		select {
		case <-call.done:
			return call.tools, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &probeCall{done: make(chan struct{})}
	if r.inFlightProbes == nil {
		r.inFlightProbes = make(map[string]*probeCall)
	}
	r.inFlightProbes[probeKey] = call
	r.probeMu.Unlock()

	go r.runSharedConnectionProbe(context.WithoutCancel(ctx), probeKey, it, sc, caller, call)

	select {
	case <-call.done:
		return call.tools, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *MCPRouter) triggerSharedConnectionRefresh(it *IntegrationRow, sc *SharedConnectionRow, caller *CallerIdentity) {
	if it == nil || sc == nil || !it.Enabled || !sc.Enabled {
		return
	}
	probeKey := "shared:" + it.OrgID + ":" + it.Name + ":" + sc.Name
	r.probeMu.Lock()
	if until := r.emptyProbeUntil[probeKey]; !until.IsZero() && time.Now().Before(until) {
		r.probeMu.Unlock()
		return
	}
	if _, ok := r.inFlightProbes[probeKey]; ok {
		r.probeMu.Unlock()
		return
	}
	call := &probeCall{done: make(chan struct{})}
	if r.inFlightProbes == nil {
		r.inFlightProbes = make(map[string]*probeCall)
	}
	r.inFlightProbes[probeKey] = call
	r.probeMu.Unlock()

	itCopy := *it
	scCopy := *sc
	go r.runSharedConnectionProbe(context.Background(), probeKey, &itCopy, &scCopy, caller, call)
}

func (r *MCPRouter) runSharedConnectionProbe(
	parentCtx context.Context,
	probeKey string,
	it *IntegrationRow,
	sc *SharedConnectionRow,
	caller *CallerIdentity,
	call *probeCall,
) {
	defer close(call.done)
	targetURL := firstNonEmpty(sc.URLOverride, it.URL)
	probeCtx, cancel := context.WithTimeout(parentCtx, 10*time.Second)
	defer cancel()

	var (
		discovered []DiscoveredTool
		probeErr   error
	)
	if _, err := mcp.ValidateURL(probeCtx, targetURL, r.policy); err != nil {
		probeErr = err
	} else if headers, err := r.buildSharedConnectionHeaders(probeCtx, it, sc, caller); err != nil {
		probeErr = err
	} else if _, tools, err := r.mcpClient.ListTools(probeCtx, targetURL, headers); err != nil {
		probeErr = err
	} else {
		discovered = make([]DiscoveredTool, 0, len(tools))
		for _, t := range tools {
			discovered = append(discovered, DiscoveredTool{
				Name:        t.Name,
				Description: t.Description,
				Class:       classifyDefaultTool(t.Name, t.Annotations),
				InputSchema: t.InputSchema,
			})
		}
		if sc.LastProbeStatus != "ok" || !discoveredToolsEqual(sc.DiscoveredTools, discovered) {
			_ = r.store.UpdateSharedConnectionProbeResult(probeCtx, it.OrgID, it.Name, sc.Name, "ok", "", discovered)
		}
	}

	call.tools = discovered
	call.err = probeErr

	r.probeMu.Lock()
	delete(r.inFlightProbes, probeKey)
	if probeErr != nil {
		if r.emptyProbeUntil == nil {
			r.emptyProbeUntil = make(map[string]time.Time)
		}
		r.emptyProbeUntil[probeKey] = time.Now().Add(sharedEmptyProbeCooldown)
	} else {
		if r.lastSyncedAt == nil {
			r.lastSyncedAt = make(map[string]time.Time)
		}
		r.lastSyncedAt[probeKey] = time.Now()
		if len(discovered) == 0 {
			if r.emptyProbeUntil == nil {
				r.emptyProbeUntil = make(map[string]time.Time)
			}
			r.emptyProbeUntil[probeKey] = time.Now().Add(sharedEmptyProbeCooldown)
		} else {
			delete(r.emptyProbeUntil, probeKey)
		}
	}
	r.probeMu.Unlock()
}

// ensureMemberConnectionTools lazily probes a connected personal connection when its cached
// discovered_tools list is empty (e.g. pre-migration connection or initial probe timeout).
// Concurrent callers share one single-flight probe and failures enter a cooldown.
func (r *MCPRouter) ensureMemberConnectionTools(
	ctx context.Context,
	it *IntegrationRow,
	caller *CallerIdentity,
	mc *MemberConnectionRow,
) *MemberConnectionRow {
	if mc == nil || mc.Status != "connected" {
		return mc
	}
	if caller == nil || caller.IsBot || caller.UserID == "" || !it.MemberAuth.Enabled {
		return mc
	}
	probeKey := "member:" + it.OrgID + ":" + caller.UserID + ":" + it.Name
	if len(mc.DiscoveredTools) > 0 {
		if it.Enabled && !r.isFreshlySynced(probeKey, mc.UpdatedAt, memberToolSyncTTL) {
			if mQual, _, _, _ := EvaluateMemberAuth(it, caller); mQual {
				r.triggerMemberConnectionRefresh(it, caller)
			}
		}
		return mc
	}
	if mQual, _, _, _ := EvaluateMemberAuth(it, caller); !mQual {
		return mc
	}
	r.probeMu.Lock()
	if until := r.emptyProbeUntil[probeKey]; !until.IsZero() && time.Now().Before(until) {
		r.probeMu.Unlock()
		return mc
	}
	call, waiting := r.inFlightProbes[probeKey]
	if !waiting {
		call = &probeCall{done: make(chan struct{})}
		if r.inFlightProbes == nil {
			r.inFlightProbes = make(map[string]*probeCall)
		}
		r.inFlightProbes[probeKey] = call
	}
	r.probeMu.Unlock()

	if !waiting {
		go func() {
			defer close(call.done)
			probeCtx := context.WithoutCancel(ctx)
			probed, err := r.ProbeMemberConnection(probeCtx, it, caller)
			call.tools = probed
			call.err = err

			r.probeMu.Lock()
			delete(r.inFlightProbes, probeKey)
			if err != nil || len(probed) == 0 {
				if r.emptyProbeUntil == nil {
					r.emptyProbeUntil = make(map[string]time.Time)
				}
				r.emptyProbeUntil[probeKey] = time.Now().Add(memberEmptyProbeCooldown)
			}
			r.probeMu.Unlock()
		}()
	}

	select {
	case <-call.done:
	case <-ctx.Done():
		return mc
	}

	probed, err := call.tools, call.err
	if err != nil || len(probed) == 0 {
		var statusErr *mcp.HTTPStatusError
		if err != nil && ((errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized) || isTerminalOAuthRefreshError(err)) {
			cp := *mc
			cp.Status = "expired"
			cp.LastError = err.Error()
			cp.DiscoveredTools = nil
			return &cp
		}
		return mc
	}
	cp := *mc
	cp.DiscoveredTools = probed
	return &cp
}

func (r *MCPRouter) triggerMemberConnectionRefresh(it *IntegrationRow, caller *CallerIdentity) {
	if it == nil || caller == nil || caller.IsBot || caller.UserID == "" || !it.Enabled || !it.MemberAuth.Enabled {
		return
	}
	probeKey := "member:" + it.OrgID + ":" + caller.UserID + ":" + it.Name
	r.probeMu.Lock()
	if until := r.emptyProbeUntil[probeKey]; !until.IsZero() && time.Now().Before(until) {
		r.probeMu.Unlock()
		return
	}
	if _, ok := r.inFlightProbes[probeKey]; ok {
		r.probeMu.Unlock()
		return
	}
	call := &probeCall{done: make(chan struct{})}
	if r.inFlightProbes == nil {
		r.inFlightProbes = make(map[string]*probeCall)
	}
	r.inFlightProbes[probeKey] = call
	r.probeMu.Unlock()

	itCopy := *it
	callerCopy := *caller
	go func() {
		defer close(call.done)
		probeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		probed, err := r.ProbeMemberConnection(probeCtx, &itCopy, &callerCopy)
		call.tools = probed
		call.err = err

		r.probeMu.Lock()
		delete(r.inFlightProbes, probeKey)
		if err != nil || len(probed) == 0 {
			if r.emptyProbeUntil == nil {
				r.emptyProbeUntil = make(map[string]time.Time)
			}
			r.emptyProbeUntil[probeKey] = time.Now().Add(memberEmptyProbeCooldown)
		}
		r.probeMu.Unlock()
	}()
}

// ServeMCP handles MCP JSON-RPC 2.0 requests (initialize, notifications/initialized, ping,
// tools/list, tools/call) scoped strictly to caller's Keycloak Roles/Teams and personal connections.
// If onlySlug is non-empty, only that single Integration is served.
func (r *MCPRouter) ServeMCP(w http.ResponseWriter, req *http.Request, caller *CallerIdentity, onlySlug, via string) {
	if req.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	var rpcReq struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id,omitempty"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 2<<20)).Decode(&rpcReq); err != nil {
		writeRPCError(w, nil, -32700, "parse error")
		return
	}
	modern, ok := validateMCPProtocolRequest(w, req, rpcReq.ID, rpcReq.Method, rpcReq.Params)
	if !ok {
		return
	}
	ctx := withGuildBackendLog(req.Context())

	switch rpcReq.Method {
	case "initialize":
		capabilities := map[string]any{"tools": map[string]any{}}
		if onlySlug == "" && via == "mcp" {
			capabilities["resources"] = map[string]any{}
		}
		serverInfo, instructions := r.mcpServerIdentity(req.Context(), caller, onlySlug, via)
		result := map[string]any{
			"protocolVersion": mcp.ProtocolVersion,
			"capabilities":    capabilities,
			"serverInfo":      serverInfo,
		}
		if instructions != "" {
			result["instructions"] = instructions
		}
		writeRPCResult(w, rpcReq.ID, result)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeRPCResult(w, rpcReq.ID, map[string]any{})
	case "server/discover":
		r.handleServerDiscover(w, rpcReq.ID, ctx, caller, onlySlug, via)
	case "resources/list":
		r.handleResourcesList(w, rpcReq.ID, ctx, caller, onlySlug, via)
	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if len(rpcReq.Params) > 0 {
			if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
				writeRPCError(w, rpcReq.ID, -32602, "invalid resources/read params")
				return
			}
		}
		if params.URI == "" {
			writeRPCError(w, rpcReq.ID, -32602, "missing resource uri")
			return
		}
		r.handleResourcesRead(w, rpcReq.ID, ctx, caller, onlySlug, via, params.URI)
	case "skills/list":
		var params struct {
			Cursor string `json:"cursor"`
		}
		if len(rpcReq.Params) > 0 {
			if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
				writeRPCError(w, rpcReq.ID, -32602, "invalid skills/list params")
				return
			}
		}
		r.handleSkillsList(w, rpcReq.ID, ctx, caller, onlySlug, via, params.Cursor, modern)
	case "skills/get":
		var params struct {
			URI string `json:"uri"`
		}
		if len(rpcReq.Params) > 0 {
			if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
				writeRPCError(w, rpcReq.ID, -32602, "invalid skills/get params")
				return
			}
		}
		if params.URI == "" {
			writeRPCError(w, rpcReq.ID, -32602, "missing skill uri")
			return
		}
		r.handleSkillsGet(w, rpcReq.ID, ctx, caller, onlySlug, via, params.URI, modern)
	case "tools/list":
		tools, err := r.listToolsForCaller(ctx, caller, onlySlug, via)
		if err != nil {
			writeRPCError(w, rpcReq.ID, -32603, err.Error())
			return
		}
		writeRPCResult(w, rpcReq.ID, map[string]any{
			"tools":      tools,
			"resultType": "complete",
			"ttlMs":      0,
			"cacheScope": "private",
		})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if len(rpcReq.Params) > 0 {
			if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
				writeRPCError(w, rpcReq.ID, -32602, "invalid tools/call params")
				return
			}
		}
		if params.Name == "" {
			writeRPCError(w, rpcReq.ID, -32602, "missing tool name")
			return
		}
		res, code, msg := r.callToolForCaller(ctx, caller, onlySlug, params.Name, params.Arguments, via)
		if code != 0 {
			writeRPCError(w, rpcReq.ID, code, msg)
			return
		}
		if res == nil {
			res = map[string]any{}
		}
		if _, ok := res["resultType"]; !ok {
			res["resultType"] = "complete"
		}
		writeRPCResult(w, rpcReq.ID, res)
	default:
		writeRPCMethodNotFound(w, rpcReq.ID, modern, fmt.Sprintf("method not found: %s", rpcReq.Method))
	}
}

func (r *MCPRouter) listToolsForCaller(ctx context.Context, caller *CallerIdentity, onlySlug, via string) ([]mcp.Tool, error) {
	external := isExternalMCPCaller(caller, via)
	entries, err := r.advertisedToolsForCaller(ctx, caller, onlySlug, external)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.Tool, 0, len(entries))
	for _, e := range entries {
		out = append(out, mcp.Tool{
			Name:        e.advertisedName,
			Description: fmt.Sprintf("[%s] %s", e.integration.Label, e.tool.Description),
			InputSchema: e.schema,
			Annotations: e.annotations,
		})
	}
	if onlySlug == "" && via == "mcp" {
		guildTools, err := r.guildToolCatalogForCaller(ctx, caller, entries)
		if err != nil {
			r.logGuildBackendFailure(ctx, "tools/list", err)
		} else {
			for _, gt := range guildTools {
				out = append(out, mcp.Tool{
					Name:        gt.advertisedName,
					Description: gt.tool.Description,
					InputSchema: gt.tool.InputSchema,
					Annotations: gt.tool.Annotations,
				})
			}
		}
	}
	return out, nil
}

type advertisedToolEntry struct {
	advertisedName string
	integration    *IntegrationRow
	tool           DiscoveredTool
	schema         json.RawMessage
	annotations    map[string]any
}

// advertisedToolsForCaller builds the policy-filtered, collision-disambiguated name-to-tool
// mapping shared by both tools/list discovery and tools/call dispatch.
func (r *MCPRouter) advertisedToolsForCaller(
	ctx context.Context,
	caller *CallerIdentity,
	onlySlug string,
	external bool,
) ([]advertisedToolEntry, error) {
	return r.advertisedToolsForCallerMode(ctx, caller, onlySlug, external, true)
}

func (r *MCPRouter) advertisedToolsForCallerCached(
	ctx context.Context,
	caller *CallerIdentity,
	onlySlug string,
	external bool,
) ([]advertisedToolEntry, error) {
	return r.advertisedToolsForCallerMode(ctx, caller, onlySlug, external, false)
}

func (r *MCPRouter) advertisedToolsForCallerMode(
	ctx context.Context,
	caller *CallerIdentity,
	onlySlug string,
	external bool,
	probe bool,
) ([]advertisedToolEntry, error) {
	if r == nil || r.store == nil || caller == nil {
		return nil, nil
	}
	integrations, err := r.store.CachedIntegrations(ctx, caller.OrgID)
	if err != nil {
		return nil, err
	}
	var conns map[string]MemberConnectionRow
	if !caller.IsBot && caller.UserID != "" {
		conns, _ = r.store.GetCachedMemberConnections(ctx, caller.OrgID, caller.UserID)
	}

	var candidates []listedToolCandidate
	for _, it := range integrations {
		if !it.Enabled {
			continue
		}
		if onlySlug != "" && it.Name != onlySlug {
			continue
		}
		var mc *MemberConnectionRow
		if conns != nil {
			if row, ok := conns[it.Name]; ok {
				cp := row
				mc = &cp
			}
		}
		win := SelectWinningConnection(it, caller, mc)
		if !win.HasWinner {
			continue
		}

		// Strict per-connection isolation: serve tools ONLY from the single winning connection.
		var connTools []DiscoveredTool
		if win.UsePersonal {
			if probe {
				mc = r.ensureMemberConnectionTools(ctx, it, caller, mc)
				if mc != nil {
					connTools = mc.DiscoveredTools
				}
			} else if mc != nil && mc.Status == "connected" {
				connTools = mc.DiscoveredTools
			}
		} else if win.SharedConn != nil {
			if probe {
				connTools, _ = r.ensureSharedConnectionTools(ctx, it, win.SharedConn, caller)
			} else {
				connTools = win.SharedConn.DiscoveredTools
			}
		}

		for _, dt := range connTools {
			if !ToolPermittedByPolicy(caller.ToolAllowlist, caller.ToolDenylist, it.Name, dt.Name) {
				continue
			}
			res := ResolveToolForWinner(it, win, dt)
			if !res.Allowed {
				continue
			}
			if external && res.AlwaysAsk {
				continue
			}
			schema := dt.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			annotations := map[string]any{
				"guildClass":       res.ToolClass,
				"guildConnection":  res.ConnectionLabel,
				"guildIntegration": it.Name,
				"guildTool":        dt.Name,
			}
			if res.AlwaysAsk {
				annotations["guildAlwaysAsk"] = true
				annotations["requireApproval"] = true
				annotations["readOnlyHint"] = false
			}
			candidates = append(candidates, listedToolCandidate{
				integration: it,
				tool:        dt,
				schema:      schema,
				annotations: annotations,
			})
		}
	}

	entries := make([]advertisedToolEntry, 0, len(candidates))
	if onlySlug == "" {
		// Count default "<slug>_<tool>" names ONLY across policy-permitted candidates so
		// disabled or unauthorized tools never shadow or force disambiguation of active ones.
		singleNameCount := make(map[string]int, len(candidates))
		for _, c := range candidates {
			singleNameCount[c.integration.Name+"_"+c.tool.Name]++
		}
		for _, c := range candidates {
			singleName := c.integration.Name + "_" + c.tool.Name
			toolName := singleName
			if singleNameCount[singleName] > 1 {
				toolName = c.integration.Name + "__" + c.tool.Name
			}
			entries = append(entries, advertisedToolEntry{
				advertisedName: toolName,
				integration:    c.integration,
				tool:           c.tool,
				schema:         c.schema,
				annotations:    c.annotations,
			})
		}
	} else {
		for _, c := range candidates {
			entries = append(entries, advertisedToolEntry{
				advertisedName: c.tool.Name,
				integration:    c.integration,
				tool:           c.tool,
				schema:         c.schema,
				annotations:    c.annotations,
			})
		}
	}
	return entries, nil
}

type listedToolCandidate struct {
	integration *IntegrationRow
	tool        DiscoveredTool
	schema      json.RawMessage
	annotations map[string]any
}

func (r *MCPRouter) connToolsForCaller(
	ctx context.Context,
	it *IntegrationRow,
	caller *CallerIdentity,
) (WinningConnection, []DiscoveredTool, *MemberConnectionRow) {
	var mc *MemberConnectionRow
	if !caller.IsBot && caller.UserID != "" && it.MemberAuth.Enabled {
		mc, _ = r.store.GetCachedMemberConnection(ctx, caller.OrgID, caller.UserID, it.Name)
	}
	win := SelectWinningConnection(it, caller, mc)
	if !win.HasWinner {
		return win, nil, mc
	}
	var connTools []DiscoveredTool
	if win.UsePersonal {
		mc = r.ensureMemberConnectionTools(ctx, it, caller, mc)
		if mc != nil {
			connTools = mc.DiscoveredTools
		}
	} else if win.SharedConn != nil {
		connTools, _ = r.ensureSharedConnectionTools(ctx, it, win.SharedConn, caller)
	}
	return win, connTools, mc
}

func hasDiscoveredTool(tools []DiscoveredTool, rawTool string) bool {
	for i := range tools {
		if tools[i].Name == rawTool {
			return true
		}
	}
	return false
}

func (r *MCPRouter) resolveIntegrationTool(
	ctx context.Context,
	caller *CallerIdentity,
	onlySlug, toolName string,
	external bool,
) (*IntegrationRow, string, error) {
	orgID := caller.OrgID
	if onlySlug != "" {
		it, err := r.store.CachedIntegration(ctx, orgID, onlySlug)
		return it, toolName, err
	}

	// 1. Primary resolution: match directly against the exact policy-filtered,
	// collision-disambiguated name mapping produced for tools/list discovery so
	// disabled or unauthorized tools on another integration never shadow an advertised tool.
	entries, err := r.advertisedToolsForCaller(ctx, caller, "", external)
	if err != nil {
		return nil, "", err
	}
	for _, e := range entries {
		if e.advertisedName == toolName {
			return e.integration, e.tool.Name, nil
		}
	}
	// Also accept explicit "<slug>__<tool>" targeting a permitted tool even when no collision exists.
	for _, e := range entries {
		if e.integration.Name+"__"+e.tool.Name == toolName {
			return e.integration, e.tool.Name, nil
		}
	}

	// 2. Fallback resolution for direct calls to disabled, denied, unconnected, or unprobed tools
	// so callToolForCaller returns the specific authorization / reconnect / disabled reason.
	integrations, err := r.store.CachedIntegrations(ctx, orgID)
	if err != nil {
		return nil, "", err
	}

	type candidateMatch struct {
		it          *IntegrationRow
		rawTool     string
		doubleSep   bool
		hasConnTool bool
		emptyTools  bool
	}
	var matches []candidateMatch
	for _, it := range integrations {
		// Disabled integrations must never shadow enabled ones during tool resolution.
		if it == nil || !it.Enabled {
			continue
		}
		for _, sep := range []string{"__", "_"} {
			pfx := it.Name + sep
			if strings.HasPrefix(toolName, pfx) && len(toolName) > len(pfx) {
				raw := toolName[len(pfx):]
				_, connTools, _ := r.connToolsForCaller(ctx, it, caller)
				matches = append(matches, candidateMatch{
					it:          it,
					rawTool:     raw,
					doubleSep:   sep == "__",
					hasConnTool: hasDiscoveredTool(connTools, raw),
					emptyTools:  len(connTools) == 0,
				})
				break
			}
		}
	}
	if len(matches) == 0 {
		return nil, "", nil
	}

	// Choose the best match using the same qualification semantics as discovery:
	//   1. Prefer candidates whose active connection actually exposes rawTool.
	//   2. Prefer explicit "__" disambiguation over single "_".
	//   3. Break ties deterministically by longest integration slug.
	best := matches[0]
	for _, m := range matches[1:] {
		if m.hasConnTool != best.hasConnTool {
			if m.hasConnTool {
				best = m
			}
			continue
		}
		if !m.hasConnTool && m.emptyTools != best.emptyTools {
			if m.emptyTools {
				best = m
			}
			continue
		}
		if m.doubleSep != best.doubleSep {
			if m.doubleSep {
				best = m
			}
			continue
		}
		if len(m.it.Name) > len(best.it.Name) {
			best = m
		}
	}
	return best.it, best.rawTool, nil
}

func (r *MCPRouter) callToolForCaller(
	ctx context.Context,
	caller *CallerIdentity,
	onlySlug, namespacedName string,
	args map[string]any,
	via string,
) (map[string]any, int, string) {
	start := time.Now()
	external := isExternalMCPCaller(caller, via)
	var guildBackendErr error
	if onlySlug == "" && via == "mcp" && strings.HasPrefix(namespacedName, "guild_") {
		entries, err := r.advertisedToolsForCaller(ctx, caller, "", external)
		if err != nil {
			return nil, -32603, "failed to resolve guild tools"
		}
		guildTools, err := r.guildToolCatalogForCaller(ctx, caller, entries)
		if err != nil {
			guildBackendErr = err
			r.logGuildBackendFailure(ctx, "tools/call", err)
		} else {
			for _, gt := range guildTools {
				if gt.advertisedName == namespacedName {
					return r.callGuildTool(ctx, caller, gt.rawName, args)
				}
			}
		}
	}
	it, rawTool, err := r.resolveIntegrationTool(ctx, caller, onlySlug, namespacedName, external)
	if err != nil {
		return nil, -32603, "failed to resolve integration"
	}
	if it == nil || !it.Enabled {
		if guildBackendErr != nil && strings.HasPrefix(namespacedName, "guild_") {
			return nil, -32603, fmt.Sprintf("Guild tool %q is unavailable: %v", namespacedName, guildBackendErr)
		}
		return nil, -32602, fmt.Sprintf("unknown or disabled tool %q", namespacedName)
	}
	if ToolDeniedByDenylist(caller.ToolDenylist, it.Name, rawTool) {
		return nil, -32602, fmt.Sprintf("tool %q is denied by actor tool denylist", namespacedName)
	}
	if !toolAllowedByAllowlist(caller.ToolAllowlist, it.Name, rawTool) {
		return nil, -32602, fmt.Sprintf("tool %q is not permitted by actor tool allowlist", namespacedName)
	}

	var mc *MemberConnectionRow
	if !caller.IsBot && caller.UserID != "" && it.MemberAuth.Enabled {
		mc, _ = r.store.GetCachedMemberConnection(ctx, caller.OrgID, caller.UserID, it.Name)
	}
	win := SelectWinningConnection(it, caller, mc)
	if !win.HasWinner {
		if win.NeedsReconnect || win.NeedsConnection {
			return map[string]any{
				"content": []mcp.ContentBlock{{Type: "text", Text: win.Reason}},
				"isError": true,
			}, 0, ""
		}
		return nil, -32602, win.Reason
	}

	// Strict per-connection isolation: resolve tools ONLY from the single winning connection.
	// Fail closed when discovered tool metadata is unavailable rather than authorizing with
	// guessed classifications that miss upstream annotations such as destructiveHint.
	var connTools []DiscoveredTool
	var discoveryErr error
	if win.UsePersonal {
		mc = r.ensureMemberConnectionTools(ctx, it, caller, mc)
		if mc != nil {
			connTools = mc.DiscoveredTools
		}
	} else if win.SharedConn != nil {
		connTools, discoveryErr = r.ensureSharedConnectionTools(ctx, it, win.SharedConn, caller)
	}
	if len(connTools) == 0 {
		msg := fmt.Sprintf("tool catalog for %q (%s) has not been discovered; refusing unverified tool call", it.Name, win.ConnectionLabel)
		if discoveryErr != nil {
			msg = fmt.Sprintf("tool discovery failed for %q (%s): %v", it.Name, win.ConnectionLabel, discoveryErr)
		}
		return nil, -32602, msg
	}

	var matched *DiscoveredTool
	for j := range connTools {
		if connTools[j].Name == rawTool {
			matched = &connTools[j]
			break
		}
	}
	if matched == nil {
		return nil, -32602, fmt.Sprintf("tool %q is not available on active connection %s", rawTool, win.ConnectionLabel)
	}
	toolMeta := *matched

	resolution := ResolveToolForWinner(it, win, toolMeta)
	if !resolution.Allowed {
		if resolution.NeedsReconnect || resolution.NeedsConnection {
			return map[string]any{
				"content": []mcp.ContentBlock{{Type: "text", Text: resolution.Reason}},
				"isError": true,
			}, 0, ""
		}
		return nil, -32602, resolution.Reason
	}

	// Enforce App safety invariants against the final dispatch resolution so a curation
	// or winning-connection change between CheckAppTool and callToolForCaller can never
	// execute a non-read or always_ask tool on behalf of an App.
	if via == "app" && (resolution.ToolClass != "read" || resolution.AlwaysAsk) {
		var uidPtr *string
		if caller.UserID != "" {
			uid := caller.UserID
			uidPtr = &uid
		}
		r.store.RecordAudit(ctx, AuditEventRow{
			OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name,
			ConnectionName: resolution.ConnectionLabel, ToolName: rawTool,
			Via: via, Outcome: "denied", LatencyMs: int(time.Since(start).Milliseconds()),
			ErrorText: "app_tool_unsafe",
		})
		return nil, -32602, "apps may only use safe read-only tools without confirmations"
	}

	// External /mcp callers cannot satisfy confirmation prompts; refuse them explicitly.
	if resolution.AlwaysAsk && external {
		var uidPtr *string
		if caller.UserID != "" {
			uid := caller.UserID
			uidPtr = &uid
		}
		r.store.RecordAudit(ctx, AuditEventRow{
			OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name,
			ConnectionName: resolution.ConnectionLabel, ToolName: rawTool,
			Via: via, Outcome: "approval_required", LatencyMs: int(time.Since(start).Milliseconds()),
			ErrorText: "approval_required",
		})
		return nil, -32602, fmt.Sprintf("approval_required: tool %q is not available to external MCP clients", namespacedName)
	}

	// Enforce admin-curated always_ask server-side for hosted calls:
	// require an unused, exact-argument approved dispatch_approvals receipt.
	if resolution.AlwaysAsk && (caller.ActorUID != "" || via == "actor_mcp" || caller.internalRunID != "") {
		argsForHash := args
		if argsForHash == nil {
			argsForHash = map[string]any{}
		}
		_, argsHash, hashErr := machines.ArgsHash(argsForHash)
		var claimed bool
		var claimErr error
		if hashErr == nil {
			claimed, claimErr = r.store.ClaimActorToolApproval(ctx, caller, it.Name, rawTool, namespacedName, argsHash)
		}
		if hashErr != nil || claimErr != nil || !claimed {
			var uidPtr *string
			if caller.UserID != "" {
				uid := caller.UserID
				uidPtr = &uid
			}
			errText := "approval_required"
			if hashErr != nil {
				errText = hashErr.Error()
			} else if claimErr != nil {
				errText = claimErr.Error()
			}
			r.store.RecordAudit(ctx, AuditEventRow{
				OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name,
				ConnectionName: resolution.ConnectionLabel, ToolName: rawTool,
				Via: via, Outcome: "approval_required", LatencyMs: int(time.Since(start).Milliseconds()),
				ErrorText: errText,
			})
			return map[string]any{
				"content": []mcp.ContentBlock{{
					Type: "text",
					Text: fmt.Sprintf("approval_required: tool %q requires explicit approval for these exact arguments", namespacedName),
				}},
				"isError": true,
			}, 0, ""
		}
	}

	targetURL := resolution.UpstreamURL
	if targetURL == "" {
		return nil, -32602, fmt.Sprintf("integration %q has no upstream URL configured", it.Name)
	}
	if _, err := mcp.ValidateURL(ctx, targetURL, r.policy); err != nil {
		return nil, -32602, err.Error()
	}

	var headers map[string]string
	if resolution.UsePersonal {
		headers, err = r.oauth.ResolveMemberHeaders(ctx, it.OrgID, caller.UserID, it.Name, false)
	} else {
		headers, err = r.buildSharedConnectionHeaders(ctx, it, resolution.SharedConn, caller)
	}
	if err != nil {
		return map[string]any{
			"content": []mcp.ContentBlock{{Type: "text", Text: err.Error()}},
			"isError": true,
		}, 0, ""
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := r.mcpClient.CallTool(callCtx, targetURL, headers, rawTool, args)
	if err != nil && resolution.UsePersonal {
		var statusErr *mcp.HTTPStatusError
		if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized {
			if refreshed, rerr := r.oauth.ResolveMemberHeadersIfStale(callCtx, it.OrgID, caller.UserID, it.Name, headers["Authorization"]); rerr == nil {
				res, err = r.mcpClient.CallTool(callCtx, targetURL, refreshed, rawTool, args)
			}
		}
	}

	var uidPtr *string
	if caller.UserID != "" {
		uid := caller.UserID
		uidPtr = &uid
	}
	latency := int(time.Since(start).Milliseconds())
	if err != nil {
		if it.Enabled && isUnknownToolError(err) {
			if resolution.UsePersonal {
				r.triggerMemberConnectionRefresh(it, caller)
			} else if resolution.SharedConn != nil {
				r.triggerSharedConnectionRefresh(it, resolution.SharedConn, caller)
			}
		}
		r.store.RecordAudit(ctx, AuditEventRow{
			OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name,
			ConnectionName: resolution.ConnectionLabel, ToolName: rawTool,
			Via: via, Outcome: "error", LatencyMs: latency, ErrorText: err.Error(),
		})
		return map[string]any{
			"content": []mcp.ContentBlock{{Type: "text", Text: fmt.Sprintf("tool call failed: %v", err)}},
			"isError": true,
		}, 0, ""
	}
	outcome := "ok"
	if res.IsError {
		outcome = "tool_error"
	}
	r.store.RecordAudit(ctx, AuditEventRow{
		OrgID: caller.OrgID, UserID: uidPtr, IntegrationName: it.Name,
		ConnectionName: resolution.ConnectionLabel, ToolName: rawTool,
		Via: via, Outcome: outcome, LatencyMs: latency,
	})
	blocks := res.Blocks
	if len(blocks) == 0 {
		blocks = []mcp.ContentBlock{{Type: "text", Text: res.Content}}
	}
	out := map[string]any{"content": blocks, "isError": res.IsError}
	if len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null" {
		out["structuredContent"] = json.RawMessage(res.StructuredContent)
	}
	return out, 0, ""
}

// AppToolCheckResult describes whether a safe App tool is reachable and connected for a viewer.
type AppToolCheckResult struct {
	Integration      string `json:"integration"`
	Tool             string `json:"tool"`
	RawName          string `json:"raw_name"`
	Class            string `json:"class"`
	AlwaysAsk        bool   `json:"always_ask"`
	Available        bool   `json:"available"`
	NeedsConnection  bool   `json:"needs_connection"`
	IntegrationLabel string `json:"integration_label,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// CheckAppTool validates whether (integration, tool) is accessible AND safe (`read`-class && !always_ask) for caller.
// Reads from Store's in-RAM snapshot and short-TTL member cache without querying Postgres on cache hit.
func (r *MCPRouter) CheckAppTool(ctx context.Context, caller *CallerIdentity, integration, tool string) (*AppToolCheckResult, error) {
	it, err := r.store.CachedIntegration(ctx, caller.OrgID, integration)
	if err != nil {
		return nil, err
	}
	if it == nil || !it.Enabled {
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool,
			Available: false, Reason: fmt.Sprintf("integration %q is not enabled", integration),
		}, nil
	}
	if ToolDeniedByDenylist(caller.ToolDenylist, it.Name, tool) {
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
			Available: false, Reason: fmt.Sprintf("tool %q is denied by actor tool denylist", tool),
		}, nil
	}
	if !toolAllowedByAllowlist(caller.ToolAllowlist, it.Name, tool) {
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
			Available: false, Reason: fmt.Sprintf("tool %q is not permitted by actor tool allowlist", tool),
		}, nil
	}

	var mc *MemberConnectionRow
	if !caller.IsBot && caller.UserID != "" && it.MemberAuth.Enabled {
		mc, _ = r.store.GetCachedMemberConnection(ctx, caller.OrgID, caller.UserID, it.Name)
	}
	win := SelectWinningConnection(it, caller, mc)

	var connTools []DiscoveredTool
	if win.HasWinner {
		if win.UsePersonal {
			mc = r.ensureMemberConnectionTools(ctx, it, caller, mc)
			if mc != nil {
				connTools = mc.DiscoveredTools
			}
		} else if win.SharedConn != nil {
			connTools, _ = r.ensureSharedConnectionTools(ctx, it, win.SharedConn, caller)
		}
	} else {
		connTools = it.DiscoveredTools
	}

	var found *DiscoveredTool
	for j := range connTools {
		if connTools[j].Name == tool {
			found = &connTools[j]
			break
		}
	}
	if found == nil {
		if !win.HasWinner && (win.NeedsConnection || win.NeedsReconnect) {
			return &AppToolCheckResult{
				Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
				Available: false, NeedsConnection: true, Reason: win.Reason,
			}, nil
		}
		return &AppToolCheckResult{
			Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
			Available: false, Reason: fmt.Sprintf("tool %q not found on %s", tool, it.Label),
		}, nil
	}

	en, cls, ask := EffectiveToolPolicy(it, *found)
	res := &AppToolCheckResult{
		Integration: integration, Tool: tool, RawName: tool, IntegrationLabel: it.Label,
		Class: cls, AlwaysAsk: ask,
	}
	if !en {
		res.Reason = fmt.Sprintf("tool %q is disabled", tool)
		return res, nil
	}
	if cls != "read" || ask {
		res.Reason = "apps may only use safe read-only tools without confirmations"
		return res, nil
	}

	resolved := ResolveToolForWinner(it, win, *found)
	if !resolved.Allowed {
		if resolved.NeedsConnection || resolved.NeedsReconnect {
			res.NeedsConnection = true
			res.Reason = resolved.Reason
			return res, nil
		}
		res.Reason = resolved.Reason
		return res, nil
	}

	res.Available = true
	return res, nil
}

// InvokeAppTool executes a safe read-only tool on behalf of an App viewer and records via="app" audit.
func (r *MCPRouter) InvokeAppTool(ctx context.Context, caller *CallerIdentity, integration, tool string, args map[string]any) (ok bool, content string, errMsg string) {
	check, err := r.CheckAppTool(ctx, caller, integration, tool)
	if err != nil {
		return false, "", err.Error()
	}
	if !check.Available {
		return false, "", check.Reason
	}
	res, code, msg := r.callToolForCaller(ctx, caller, integration, tool, args, "app")
	if code != 0 {
		return false, "", msg
	}
	isErr, _ := res["isError"].(bool)
	var parts []string
	if blocks, ok := res["content"].([]mcp.ContentBlock); ok {
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	text := strings.Join(parts, "\n")
	if isErr {
		return false, "", text
	}
	return true, text, ""
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	resp := map[string]any{"jsonrpc": "2.0", "result": result}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	writeRPCErrorWithStatus(w, http.StatusOK, id, code, msg, nil)
}

func writeRPCMethodNotFound(w http.ResponseWriter, id json.RawMessage, modern bool, msg string) {
	if modern {
		writeRPCErrorWithStatus(w, http.StatusNotFound, id, -32601, msg, nil)
		return
	}
	writeRPCError(w, id, -32601, msg)
}

func writeRPCErrorWithStatus(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string, data any) {
	errObj := map[string]any{"code": code, "message": msg}
	if data != nil {
		errObj["data"] = data
	}
	resp := map[string]any{"jsonrpc": "2.0", "error": errObj}
	if len(id) > 0 {
		resp["id"] = id
	}
	writeJSON(w, status, resp)
}

// DenyAllToolAllowlistSentinel is persisted in actor_bindings.tool_allowlist when
// intersecting parent/child allowlists yields an empty set, preserving empty slice
// semantics ("unrestricted") while explicitly denying every tool.
const DenyAllToolAllowlistSentinel = "__guild_deny_all__"

// ToolAllowedByAllowlist restricts exposed/callable tools to caller's ToolAllowlist when non-empty.
// Entries match "<slug>_<tool>", "<slug>__<tool>", "<slug>.<tool>", "<slug>:<tool>",
// raw "<tool>", "<slug>:*", "<slug>_*", "<slug>.*", or "*".
// If allowlist contains DenyAllToolAllowlistSentinel, every tool is denied regardless of other entries.
func ToolAllowedByAllowlist(allowlist []string, slug, rawTool string) bool {
	if len(allowlist) == 0 {
		return true
	}
	for _, rawEntry := range allowlist {
		if strings.TrimSpace(rawEntry) == DenyAllToolAllowlistSentinel {
			return false
		}
	}
	qualifiedUnderscore := slug + "_" + rawTool
	qualifiedDoubleUnderscore := slug + "__" + rawTool
	qualifiedDot := slug + "." + rawTool
	qualifiedColon := slug + ":" + rawTool
	qualifiedSlash := slug + "/" + rawTool
	wildcardColon := slug + ":*"
	wildcardUnderscore := slug + "_*"
	wildcardDoubleUnderscore := slug + "__*"
	wildcardDot := slug + ".*"
	wildcardSlash := slug + "/*"

	for _, rawEntry := range allowlist {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}
		if entry == "*" ||
			entry == qualifiedUnderscore ||
			entry == qualifiedDoubleUnderscore ||
			entry == qualifiedDot ||
			entry == qualifiedColon ||
			entry == qualifiedSlash ||
			entry == rawTool ||
			entry == wildcardColon ||
			entry == wildcardUnderscore ||
			entry == wildcardDoubleUnderscore ||
			entry == wildcardDot ||
			entry == wildcardSlash {
			return true
		}
	}
	return false
}

// ToolDeniedByDenylist reports whether (slug, rawTool) matches any entry in denylist.
// Entries match the same forms as ToolAllowedByAllowlist ("<slug>_<tool>", "<slug>__<tool>",
// "<slug>.<tool>", "<slug>:<tool>", raw "<tool>", "<slug>:*", "<slug>_*", "<slug>__*", "<slug>.*", "*").
func ToolDeniedByDenylist(denylist []string, slug, rawTool string) bool {
	if len(denylist) == 0 {
		return false
	}
	qualifiedUnderscore := slug + "_" + rawTool
	qualifiedDoubleUnderscore := slug + "__" + rawTool
	qualifiedDot := slug + "." + rawTool
	qualifiedColon := slug + ":" + rawTool
	qualifiedSlash := slug + "/" + rawTool
	gatewayDoubleUnderscore := "guild-gateway__" + qualifiedUnderscore
	gatewayDisambiguatedDoubleUnderscore := "guild-gateway__" + qualifiedDoubleUnderscore
	gatewayDot := "guild-gateway." + qualifiedUnderscore
	gatewayDisambiguatedDot := "guild-gateway." + qualifiedDoubleUnderscore
	wildcardColon := slug + ":*"
	wildcardUnderscore := slug + "_*"
	wildcardDoubleUnderscore := slug + "__*"
	wildcardDot := slug + ".*"
	wildcardSlash := slug + "/*"

	for _, rawEntry := range denylist {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}
		if entry == "*" ||
			entry == qualifiedUnderscore ||
			entry == qualifiedDoubleUnderscore ||
			entry == qualifiedDot ||
			entry == qualifiedColon ||
			entry == qualifiedSlash ||
			entry == gatewayDoubleUnderscore ||
			entry == gatewayDisambiguatedDoubleUnderscore ||
			entry == gatewayDot ||
			entry == gatewayDisambiguatedDot ||
			entry == rawTool ||
			entry == wildcardColon ||
			entry == wildcardUnderscore ||
			entry == wildcardDoubleUnderscore ||
			entry == wildcardDot ||
			entry == wildcardSlash {
			return true
		}
	}
	return false
}

// ToolPermittedByPolicy evaluates both denylist and allowlist for (slug, rawTool).
// Denylist always takes precedence over allowlist.
func ToolPermittedByPolicy(allowlist, denylist []string, slug, rawTool string) bool {
	if ToolDeniedByDenylist(denylist, slug, rawTool) {
		return false
	}
	return ToolAllowedByAllowlist(allowlist, slug, rawTool)
}

func toolAllowedByAllowlist(allowlist []string, slug, rawTool string) bool {
	return ToolAllowedByAllowlist(allowlist, slug, rawTool)
}
