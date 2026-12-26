package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"guild.dev/server/pkg/crypto"
)

const (
	// DefaultCacheRefreshInterval is the default periodic background refresh interval for the in-RAM gateway config snapshot.
	DefaultCacheRefreshInterval = 15 * time.Second
	// DefaultMemberConnCacheTTL is the short TTL for per-user personal connection status/credentials in RAM.
	DefaultMemberConnCacheTTL = 30 * time.Second
	// DefaultActorBindingCacheTTL is the short TTL for active Substrate actor_bindings in RAM.
	DefaultActorBindingCacheTTL = 30 * time.Second
)

// CachedProvider holds an upstream LLM provider row alongside its decrypted API key in RAM.
type CachedProvider struct {
	Row    LLMProviderRow
	APIKey string
}

// RuntimeSnapshot is an immutable in-RAM snapshot of all Gateway configuration and decrypted org secrets.
// Hot paths (ServeMCP, LLMProxy, CheckAppTool, InvokeAppTool) read exclusively from this snapshot via atomic.Pointer.
type RuntimeSnapshot struct {
	LoadedAt           time.Time
	OrgNames           map[string]string
	Integrations       map[string]map[string]*IntegrationRow
	IntegrationList    map[string][]*IntegrationRow
	SharedSecrets      map[string]map[string]map[string]map[string]string // orgID -> slug -> connName -> key -> val
	MemberOAuthSecrets map[string]map[string]string                       // orgID -> slug -> oauth_client_secret
	Providers          map[string]map[string]CachedProvider               // orgID -> provider -> CachedProvider
	ModelRoutes        map[string][]LLMModelRouteRow                      // orgID -> routes
}

type memberConnCacheEntry struct {
	conns     map[string]MemberConnectionRow
	expiresAt time.Time
}

type actorBindingCacheEntry struct {
	caller    CallerIdentity
	expiresAt time.Time
}

// RuntimeCache holds the atomic in-RAM RuntimeSnapshot, short-TTL per-member personal connection cache,
// and short-TTL active actor_bindings cache.
type RuntimeCache struct {
	snapshot  atomic.Pointer[RuntimeSnapshot]
	refreshMu sync.Mutex

	memberMu    sync.RWMutex
	memberTTL   time.Duration
	memberConns map[string]memberConnCacheEntry

	actorMu       sync.RWMutex
	actorTTL      time.Duration
	actorBindings map[string]actorBindingCacheEntry
}

func newRuntimeCache() *RuntimeCache {
	return &RuntimeCache{
		memberTTL:     DefaultMemberConnCacheTTL,
		memberConns:   make(map[string]memberConnCacheEntry),
		actorTTL:      DefaultActorBindingCacheTTL,
		actorBindings: make(map[string]actorBindingCacheEntry),
	}
}

func memberCacheKey(orgID, userID string) string {
	return orgID + "\x00" + userID
}

// StartCacheRefresh performs an initial synchronous snapshot load and starts a background refresh ticker
// until ctx is cancelled. If interval <= 0, DefaultCacheRefreshInterval (15s) is used.
func (s *Store) StartCacheRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultCacheRefreshInterval
	}
	if err := s.RefreshCache(ctx); err != nil {
		slog.Warn("initial gateway runtime cache load failed", "err", err)
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				if err := s.RefreshCache(rctx); err != nil && ctx.Err() == nil {
					slog.Warn("periodic gateway runtime cache refresh failed", "err", err)
				}
				cancel()
			}
		}
	}()
}

// Snapshot returns the current immutable RuntimeSnapshot, lazily loading it once if not yet populated.
func (s *Store) Snapshot(ctx context.Context) (*RuntimeSnapshot, error) {
	if snap := s.cache.snapshot.Load(); snap != nil {
		return snap, nil
	}
	if err := s.RefreshCache(ctx); err != nil {
		return nil, err
	}
	return s.cache.snapshot.Load(), nil
}

// RefreshCache loads all Gateway config tables and decrypts org secrets into a fresh immutable RuntimeSnapshot.
func (s *Store) RefreshCache(ctx context.Context) error {
	s.cache.refreshMu.Lock()
	defer s.cache.refreshMu.Unlock()

	snap := &RuntimeSnapshot{
		LoadedAt:           time.Now().UTC(),
		OrgNames:           make(map[string]string),
		Integrations:       make(map[string]map[string]*IntegrationRow),
		IntegrationList:    make(map[string][]*IntegrationRow),
		SharedSecrets:      make(map[string]map[string]map[string]map[string]string),
		MemberOAuthSecrets: make(map[string]map[string]string),
		Providers:          make(map[string]map[string]CachedProvider),
		ModelRoutes:        make(map[string][]LLMModelRouteRow),
	}

	// 1. Load organization display names.
	orgRows, err := s.pool.Query(ctx, `SELECT id::text, COALESCE(name, '') FROM orgs`)
	if err != nil {
		return err
	}
	defer orgRows.Close()
	for orgRows.Next() {
		var orgID, name string
		if err := orgRows.Scan(&orgID, &name); err != nil {
			return err
		}
		snap.OrgNames[orgID] = name
	}
	if err := orgRows.Err(); err != nil {
		return err
	}

	// 2. Load all integrations.
	iRows, err := s.pool.Query(ctx, `
		SELECT org_id::text, name, kind, label, mode, url, enabled, config,
		       oauth_config,
		       tool_curation, discovered_tools, last_probe_status, last_probe_error,
		       last_probed_at, updated_at,
		       member_auth_enabled, member_auth_method, member_url_override,
		       COALESCE(member_ceiling, ''), member_audience_mode, COALESCE(member_allowed_teams, '{}'),
		       COALESCE(required_teams, '{}')
		FROM integrations
		ORDER BY org_id, name ASC
	`)
	if err != nil {
		return err
	}
	defer iRows.Close()
	for iRows.Next() {
		it, err := scanIntegration(iRows)
		if err != nil {
			return err
		}
		if snap.Integrations[it.OrgID] == nil {
			snap.Integrations[it.OrgID] = make(map[string]*IntegrationRow)
		}
		snap.Integrations[it.OrgID][it.Name] = it
		snap.IntegrationList[it.OrgID] = append(snap.IntegrationList[it.OrgID], it)
	}
	if err := iRows.Err(); err != nil {
		return err
	}

	// 3. Load all named shared connections.
	cRows, err := s.pool.Query(ctx, `
		SELECT org_id::text, integration_name, name, label, priority, enabled,
		       url_override, COALESCE(ceiling, ''), audience_mode, COALESCE(allowed_teams, '{}'),
		       allow_autonomous, tool_overrides, config,
		       discovered_tools, last_probe_status, last_probe_error, last_probed_at,
		       updated_at
		FROM integration_connections
		ORDER BY org_id, integration_name, priority DESC, name ASC
	`)
	if err != nil {
		return err
	}
	defer cRows.Close()
	for cRows.Next() {
		var orgID, intName string
		var sc SharedConnectionRow
		var ovRaw, cfgRaw, toolsRaw []byte
		if err := cRows.Scan(
			&orgID, &intName, &sc.Name, &sc.Label, &sc.Priority, &sc.Enabled,
			&sc.URLOverride, &sc.Ceiling, &sc.AudienceMode, &sc.AllowedTeams,
			&sc.AllowAutonomous, &ovRaw, &cfgRaw,
			&toolsRaw, &sc.LastProbeStatus, &sc.LastProbeError, &sc.LastProbedAt,
			&sc.UpdatedAt,
		); err != nil {
			return err
		}
		sc.ToolOverrides = map[string]bool{}
		if len(ovRaw) > 0 {
			_ = json.Unmarshal(ovRaw, &sc.ToolOverrides)
		}
		sc.Config = map[string]any{}
		if len(cfgRaw) > 0 {
			_ = json.Unmarshal(cfgRaw, &sc.Config)
		}
		sc.DiscoveredTools = []DiscoveredTool{}
		if len(toolsRaw) > 0 {
			_ = json.Unmarshal(toolsRaw, &sc.DiscoveredTools)
		}
		if sc.Label == "" {
			sc.Label = sc.Name
		}
		if sc.AllowedTeams == nil {
			sc.AllowedTeams = []string{}
		}
		if sc.SecretKeys == nil {
			sc.SecretKeys = []string{}
		}
		if bySlug := snap.Integrations[orgID]; bySlug != nil {
			if it := bySlug[intName]; it != nil {
				it.SharedConnections = append(it.SharedConnections, sc)
			}
		}
	}
	if err := cRows.Err(); err != nil {
		return err
	}

	// 4. Load and decrypt all org integration secrets scoped by (org_id, integration, connection_name, name).
	sRows, err := s.pool.Query(ctx, `
		SELECT org_id::text, integration, connection_name, name, secret_enc
		FROM integration_secrets
		ORDER BY org_id, integration, connection_name, name ASC
	`)
	if err != nil {
		return err
	}
	defer sRows.Close()
	memberSecKeys := map[string]map[string][]string{}            // orgID -> slug -> []key
	sharedSecKeys := map[string]map[string]map[string][]string{} // orgID -> slug -> connName -> []key
	defaultOAuthFallback := map[string]map[string]string{}       // orgID -> slug -> fallback oauth_client_secret from 'default'
	for sRows.Next() {
		var orgID, slug, connName, key, enc string
		if err := sRows.Scan(&orgID, &slug, &connName, &key, &enc); err != nil {
			return err
		}
		if connName == MemberDCRSecretScope {
			continue
		}
		plain, derr := crypto.DecryptSecret(s.masterKey, enc)
		if derr != nil {
			slog.Warn("failed to decrypt integration secret during cache refresh", "integration", slug, "connection", connName, "key", key, "err", derr)
			continue
		}
		if connName == MemberSecretScope {
			if memberSecKeys[orgID] == nil {
				memberSecKeys[orgID] = map[string][]string{}
			}
			memberSecKeys[orgID][slug] = append(memberSecKeys[orgID][slug], key)
			if key == "oauth_client_secret" {
				if snap.MemberOAuthSecrets[orgID] == nil {
					snap.MemberOAuthSecrets[orgID] = map[string]string{}
				}
				snap.MemberOAuthSecrets[orgID][slug] = plain
			}
			continue
		}
		if snap.SharedSecrets[orgID] == nil {
			snap.SharedSecrets[orgID] = map[string]map[string]map[string]string{}
		}
		if snap.SharedSecrets[orgID][slug] == nil {
			snap.SharedSecrets[orgID][slug] = map[string]map[string]string{}
		}
		if snap.SharedSecrets[orgID][slug][connName] == nil {
			snap.SharedSecrets[orgID][slug][connName] = map[string]string{}
		}
		snap.SharedSecrets[orgID][slug][connName][key] = plain

		if sharedSecKeys[orgID] == nil {
			sharedSecKeys[orgID] = map[string]map[string][]string{}
		}
		if sharedSecKeys[orgID][slug] == nil {
			sharedSecKeys[orgID][slug] = map[string][]string{}
		}
		sharedSecKeys[orgID][slug][connName] = append(sharedSecKeys[orgID][slug][connName], key)

		if connName == DefaultSharedConnName && key == "oauth_client_secret" {
			if defaultOAuthFallback[orgID] == nil {
				defaultOAuthFallback[orgID] = map[string]string{}
			}
			defaultOAuthFallback[orgID][slug] = plain
		}
	}
	if err := sRows.Err(); err != nil {
		return err
	}

	// Fallback oauth_client_secret from 'default' to MemberOAuthSecrets if not explicitly in '__member__'.
	for orgID, bySlug := range defaultOAuthFallback {
		for slug, secret := range bySlug {
			if snap.MemberOAuthSecrets[orgID] == nil {
				snap.MemberOAuthSecrets[orgID] = map[string]string{}
			}
			if _, exists := snap.MemberOAuthSecrets[orgID][slug]; !exists {
				snap.MemberOAuthSecrets[orgID][slug] = secret
			}
		}
	}

	// Attach secret key names & normalize every integration.
	for orgID, list := range snap.IntegrationList {
		for _, it := range list {
			if byConn := sharedSecKeys[orgID][it.Name]; byConn != nil {
				if defKeys := byConn[DefaultSharedConnName]; len(defKeys) > 0 {
					it.SecretKeys = append([]string(nil), defKeys...)
				}
				for i := range it.SharedConnections {
					if keys := byConn[it.SharedConnections[i].Name]; len(keys) > 0 {
						it.SharedConnections[i].SecretKeys = append([]string(nil), keys...)
					}
				}
			}
			if mKeys := memberSecKeys[orgID][it.Name]; len(mKeys) > 0 {
				it.MemberAuth.SecretKeys = append([]string(nil), mKeys...)
			} else if _, hasFallback := defaultOAuthFallback[orgID][it.Name]; hasFallback {
				it.MemberAuth.SecretKeys = []string{"oauth_client_secret"}
			}
			normalizeIntegration(it)
		}
		sort.SliceStable(list, func(i, j int) bool {
			return list[i].Name < list[j].Name
		})
	}

	// 5. Load and decrypt all LLM providers.
	pRows, err := s.pool.Query(ctx, `
		SELECT id::text, org_id::text, provider, COALESCE(protocol, 'openai'), base_url,
		       encrypted_key, created_at, COALESCE(updated_at, created_at)
		FROM provider_keys
		ORDER BY org_id, provider ASC
	`)
	if err != nil {
		return err
	}
	defer pRows.Close()
	for pRows.Next() {
		var r LLMProviderRow
		var enc string
		if err := pRows.Scan(&r.ID, &r.OrgID, &r.Provider, &r.Protocol, &r.BaseURL, &enc, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return err
		}
		r.HasKey = enc != ""
		plain := ""
		if enc != "" {
			var derr error
			plain, derr = crypto.DecryptSecret(s.masterKey, enc)
			if derr != nil {
				slog.Warn("failed to decrypt LLM provider key during cache refresh", "provider", r.Provider, "err", derr)
			}
		}
		if snap.Providers[r.OrgID] == nil {
			snap.Providers[r.OrgID] = make(map[string]CachedProvider)
		}
		snap.Providers[r.OrgID][r.Provider] = CachedProvider{Row: r, APIKey: plain}
	}
	if err := pRows.Err(); err != nil {
		return err
	}

	// 6. Load all LLM model routes.
	mRows, err := s.pool.Query(ctx, `
		SELECT org_id::text, model, COALESCE(NULLIF(alias, ''), model),
		       COALESCE(NULLIF(upstream_model, ''), model), provider, enabled,
		       COALESCE(context_window, 0), price_per_mtok_in_usd, price_per_mtok_out_usd,
		       monthly_spend_limit_usd,
		       reasoning, COALESCE(modalities, '{}'), max_output_tokens, temperature
		FROM model_routes
		ORDER BY org_id, model ASC
	`)
	if err != nil {
		return err
	}
	defer mRows.Close()
	for mRows.Next() {
		r, err := scanModelRoute(mRows)
		if err != nil {
			return err
		}
		snap.ModelRoutes[r.OrgID] = append(snap.ModelRoutes[r.OrgID], *r)
	}
	if err := mRows.Err(); err != nil {
		return err
	}

	s.cache.snapshot.Store(snap)
	return nil
}

// CachedOrgName returns the display name of an Org from the in-RAM snapshot.
func (s *Store) CachedOrgName(ctx context.Context, orgID string) string {
	if s == nil || orgID == "" {
		return ""
	}
	snap, err := s.Snapshot(ctx)
	if err != nil || snap == nil {
		return ""
	}
	return snap.OrgNames[orgID]
}

// CachedIntegrations returns all Integrations for an Org from the in-RAM snapshot.
func (s *Store) CachedIntegrations(ctx context.Context, orgID string) ([]*IntegrationRow, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snap.IntegrationList[orgID], nil
}

// CachedIntegration returns one Integration by slug from the in-RAM snapshot (or nil if not found).
func (s *Store) CachedIntegration(ctx context.Context, orgID, slug string) (*IntegrationRow, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if bySlug := snap.Integrations[orgID]; bySlug != nil {
		return bySlug[slug], nil
	}
	return nil, nil
}

// CachedSharedSecrets returns decrypted secrets for (orgID, slug, connName) from the in-RAM snapshot.
func (s *Store) CachedSharedSecrets(ctx context.Context, orgID, slug, connName string) (map[string]string, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if byOrg := snap.SharedSecrets[orgID]; byOrg != nil {
		if bySlug := byOrg[slug]; bySlug != nil {
			if byConn := bySlug[connName]; byConn != nil {
				cp := make(map[string]string, len(byConn))
				for k, v := range byConn {
					cp[k] = v
				}
				return cp, nil
			}
		}
	}
	return map[string]string{}, nil
}

// CachedMemberOAuthSecret returns the decrypted oauth_client_secret for an integration from RAM.
func (s *Store) CachedMemberOAuthSecret(ctx context.Context, orgID, slug string) (string, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return "", err
	}
	if byOrg := snap.MemberOAuthSecrets[orgID]; byOrg != nil {
		return byOrg[slug], nil
	}
	return "", nil
}

// CachedModelRoutes returns LLM model routes for an Org from the in-RAM snapshot.
func (s *Store) CachedModelRoutes(ctx context.Context, orgID string, onlyEnabled bool) ([]LLMModelRouteRow, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	all := snap.ModelRoutes[orgID]
	out := make([]LLMModelRouteRow, 0, len(all))
	for _, r := range all {
		if onlyEnabled && !r.Enabled {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// CachedFindModelRoute matches a requested model by model name or alias from the in-RAM snapshot.
func (s *Store) CachedFindModelRoute(ctx context.Context, orgID, requested string) (*LLMModelRouteRow, error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range snap.ModelRoutes[orgID] {
		if !r.Enabled {
			continue
		}
		if r.Model == requested || r.Alias == requested {
			cp := r
			return &cp, nil
		}
	}
	return nil, nil
}

// CachedResolveProvider returns protocol, baseURL, and decrypted API key from the in-RAM snapshot.
func (s *Store) CachedResolveProvider(ctx context.Context, orgID, provider string) (protocol, baseURL, apiKey string, err error) {
	snap, err := s.Snapshot(ctx)
	if err != nil {
		return "", "", "", err
	}
	if byOrg := snap.Providers[orgID]; byOrg != nil {
		if p, ok := byOrg[provider]; ok {
			return p.Row.Protocol, p.Row.BaseURL, p.APIKey, nil
		}
	}
	return "", "", "", errors.New("provider not found")
}

// GetCachedMemberConnections returns a Member's personal connections from the short-TTL (30s) in-RAM cache,
// populating from PostgreSQL on cache miss or expiry.
func (s *Store) GetCachedMemberConnections(ctx context.Context, orgID, userID string) (map[string]MemberConnectionRow, error) {
	if orgID == "" || userID == "" {
		return map[string]MemberConnectionRow{}, nil
	}
	key := memberCacheKey(orgID, userID)
	now := time.Now()
	s.cache.memberMu.RLock()
	entry, ok := s.cache.memberConns[key]
	s.cache.memberMu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		return entry.conns, nil
	}
	conns, err := s.ListMemberConnections(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	s.storeMemberConnectionsCache(orgID, userID, conns)
	return conns, nil
}

// storeMemberConnectionsCache updates this replica's short-TTL member connection cache
// entry from a committed database read.
func (s *Store) storeMemberConnectionsCache(orgID, userID string, conns map[string]MemberConnectionRow) {
	if orgID == "" || userID == "" {
		return
	}
	if conns == nil {
		conns = map[string]MemberConnectionRow{}
	}
	key := memberCacheKey(orgID, userID)
	s.cache.memberMu.Lock()
	s.cache.memberConns[key] = memberConnCacheEntry{
		conns:     conns,
		expiresAt: time.Now().Add(s.cache.memberTTL),
	}
	s.cache.memberMu.Unlock()
}

// GetCachedMemberConnection returns a single personal connection row from the 30s member cache.
func (s *Store) GetCachedMemberConnection(ctx context.Context, orgID, userID, integrationName string) (*MemberConnectionRow, error) {
	conns, err := s.GetCachedMemberConnections(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	if mc, ok := conns[integrationName]; ok {
		cp := mc
		return &cp, nil
	}
	return nil, nil
}

// InvalidateMemberConnections evicts one Member's cached personal connections immediately.
func (s *Store) InvalidateMemberConnections(orgID, userID string) {
	if orgID == "" || userID == "" {
		return
	}
	s.cache.memberMu.Lock()
	delete(s.cache.memberConns, memberCacheKey(orgID, userID))
	s.cache.memberMu.Unlock()
}

// InvalidateActorBinding evicts one cached actor_bindings entry immediately (e.g. on revoke).
func (s *Store) InvalidateActorBinding(actorUID string) {
	if actorUID == "" {
		return
	}
	s.cache.actorMu.Lock()
	delete(s.cache.actorBindings, actorUID)
	s.cache.actorMu.Unlock()
}

func cloneCallerIdentity(in CallerIdentity) *CallerIdentity {
	cp := in
	if in.Teams != nil {
		cp.Teams = append([]string(nil), in.Teams...)
	}
	if in.Roles != nil {
		cp.Roles = append([]string(nil), in.Roles...)
	}
	if in.ToolAllowlist != nil {
		cp.ToolAllowlist = append([]string(nil), in.ToolAllowlist...)
	}
	if in.ToolDenylist != nil {
		cp.ToolDenylist = append([]string(nil), in.ToolDenylist...)
	}
	return &cp
}
