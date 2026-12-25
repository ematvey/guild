package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/gateway"
)

// gatewayAppsAdapter bridges guild-gateway's internal safe App tool check/invoke and
// Keycloak Team access simulation endpoints into apps.ToolInvoker and apps.TeamSimulator.
type gatewayAppsAdapter struct {
	client *gateway.Client
	pool   *pgxpool.Pool
}

func (a *gatewayAppsAdapter) caller(ctx context.Context, v apps.Viewer) gateway.CallerIdentity {
	return gateway.CallerIdentity{
		OrgID:  v.OrgID,
		UserID: v.UserID,
		Email:  v.Email,
		Role:   v.Role,
		Teams:  memberTeamsFromDB(ctx, a.pool, v.OrgID, v.UserID),
		Roles:  memberRolesFromDB(ctx, a.pool, v.OrgID, v.UserID),
		IsBot:  false,
	}
}

func (a *gatewayAppsAdapter) CheckReach(ctx context.Context, viewer apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	res, err := a.client.CheckAppTool(ctx, a.caller(ctx, viewer), integration, tool)
	if err != nil {
		return &apps.ToolMetadata{
			Integration: integration,
			Tool:        tool,
			Available:   false,
			Reason:      err.Error(),
		}, nil
	}
	cls := apps.ClassWrite
	if apps.IsToolClass(res.Class) {
		cls = apps.ToolClass(res.Class)
	}
	return &apps.ToolMetadata{
		Integration:      res.Integration,
		IntegrationLabel: res.IntegrationLabel,
		Tool:             res.Tool,
		RawName:          res.RawName,
		Class:            cls,
		AlwaysAsk:        res.AlwaysAsk,
		Available:        res.Available,
		NeedsConnection:  res.NeedsConnection,
		Reason:           res.Reason,
	}, nil
}

func (a *gatewayAppsAdapter) Invoke(ctx context.Context, viewer apps.Viewer, integration, tool string, args map[string]any) (*apps.ToolCallResult, error) {
	ok, content, errMsg, err := a.client.InvokeAppTool(ctx, a.caller(ctx, viewer), integration, tool, args)
	if err != nil {
		return &apps.ToolCallResult{OK: false, Error: err.Error()}, nil
	}
	if !ok {
		return &apps.ToolCallResult{OK: false, Error: errMsg}, nil
	}
	return &apps.ToolCallResult{
		OK:      true,
		Content: content,
		Meta:    map[string]any{"integration": integration, "tool": tool},
	}, nil
}

func (a *gatewayAppsAdapter) SimulateAppTeams(ctx context.Context, orgID string, fns []apps.AppFunction) ([]apps.TeamAppSimulation, error) {
	reqs := make([]gateway.AppToolRequirement, 0, len(fns))
	for _, fn := range fns {
		reqs = append(reqs, gateway.AppToolRequirement{
			Integration: fn.Integration,
			Tool:        fn.Tool,
		})
	}
	sims, err := a.client.SimulateAppTeams(ctx, orgID, reqs)
	if err != nil {
		return nil, err
	}
	out := make([]apps.TeamAppSimulation, 0, len(sims))
	for _, s := range sims {
		blocks := make([]apps.ToolCheckFailure, 0, len(s.BlockingTools))
		for _, b := range s.BlockingTools {
			blocks = append(blocks, apps.ToolCheckFailure{
				Integration: b.Integration,
				Tool:        b.Tool,
				Reason:      b.Reason,
			})
		}
		out = append(out, apps.TeamAppSimulation{
			TeamID:              s.TeamID,
			TeamName:            s.TeamName,
			MemberCount:         s.MemberCount,
			Status:              s.Status,
			RequiredConnections: s.RequiredConnections,
			BlockingTools:       blocks,
		})
	}
	return out, nil
}

func memberTeamsFromDB(ctx context.Context, pool *pgxpool.Pool, orgID, userID string) []string {
	if pool == nil || orgID == "" || userID == "" {
		return nil
	}
	rows, err := pool.Query(ctx, `
		SELECT t.name
		FROM teams t
		JOIN team_members tm ON tm.team_id = t.id
		WHERE t.org_id = $1::uuid AND tm.user_id = $2::uuid
		ORDER BY t.name ASC
	`, orgID, userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var teams []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil && name != "" {
			teams = append(teams, name)
		}
	}
	return teams
}

func memberRolesFromDB(ctx context.Context, pool *pgxpool.Pool, orgID, userID string) []string {
	if pool == nil || orgID == "" || userID == "" {
		return nil
	}
	var roles []string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(oidc_roles, '{}')
		FROM users
		WHERE org_id = $1::uuid AND id = $2::uuid
	`, orgID, userID).Scan(&roles); err != nil {
		return nil
	}
	return roles
}

func callerFromContext(ctx context.Context, pool *pgxpool.Pool) *gateway.CallerIdentity {
	u := auth.UserFromContext(ctx)
	if u == nil {
		return nil
	}
	roles := u.OIDCRoles
	if roles == nil {
		roles = memberRolesFromDB(ctx, pool, u.OrgID, u.ID)
	}
	return &gateway.CallerIdentity{
		OrgID:  u.OrgID,
		UserID: u.ID,
		Email:  u.Email,
		Role:   u.Role,
		Teams:  memberTeamsFromDB(ctx, pool, u.OrgID, u.ID),
		Roles:  roles,
		IsBot:  false,
	}
}

type availableModelRoute struct {
	Model                string   `json:"model"`
	Alias                string   `json:"alias"`
	ContextWindow        int      `json:"context_window"`
	MonthlySpendLimitUSD *float64 `json:"monthly_spend_limit_usd,omitempty"`
}

func registerGatewayAPIRoutes(
	apiMux *http.ServeMux,
	gwClient *gateway.Client,
	pool *pgxpool.Pool,
	requireUser func(http.Handler) http.Handler,
	requireAdmin func(http.Handler) http.Handler,
) {
	notConfigured := func(w http.ResponseWriter) {
		WriteError(w, http.StatusServiceUnavailable, "gateway_unavailable", "guild-gateway is not configured")
	}

	// Member-facing enabled gateway models catalog (for Work Settings & model pickers).
	apiMux.Handle("GET /api/v1/models", requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := auth.UserFromContext(r.Context())
		if u == nil {
			WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		models := []string{}
		aliases := map[string]string{}
		routes := []availableModelRoute{}
		if pool != nil {
			rows, err := pool.Query(r.Context(), `
				SELECT model, COALESCE(alias, ''), COALESCE(context_window, 0), monthly_spend_limit_usd
				FROM model_routes
				WHERE org_id = $1::uuid AND enabled = true
				ORDER BY model ASC
			`, u.OrgID)
			if err != nil {
				WriteError(w, http.StatusInternalServerError, "internal", "failed to list models")
				return
			}
			defer rows.Close()
			for rows.Next() {
				var rt availableModelRoute
				if err := rows.Scan(&rt.Model, &rt.Alias, &rt.ContextWindow, &rt.MonthlySpendLimitUSD); err != nil {
					WriteError(w, http.StatusInternalServerError, "internal", "failed to list models")
					return
				}
				models = append(models, rt.Model)
				if rt.Alias != "" {
					aliases[rt.Model] = rt.Alias
				}
				routes = append(routes, rt)
			}
			if err := rows.Err(); err != nil {
				WriteError(w, http.StatusInternalServerError, "internal", "failed to list models")
				return
			}
		}
		WriteJSON(w, http.StatusOK, map[string]any{
			"models":  models,
			"aliases": aliases,
			"routes":  routes,
		})
	})))

	// Admin Control Center Integrations, Catalog, Access Matrix, Audit, & LLM Gateway routes.
	// surfaceMiddleware rewrites /api/v1/control/gateway/* -> /api/v1/gateway/* after admin check.
	apiMux.Handle("/api/v1/gateway/", requireAdmin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gwClient == nil {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/gateway/llm/routes" {
				WriteJSON(w, http.StatusOK, map[string]any{
					"routes": []gateway.LLMModelRouteRow{},
				})
				return
			}
			if r.Method == http.MethodGet &&
				strings.HasPrefix(r.URL.Path, "/api/v1/gateway/teams/") &&
				strings.HasSuffix(r.URL.Path, "/onboarding") {
				team := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/gateway/teams/"), "/onboarding")
				if team != "" && !strings.Contains(team, "/") {
					WriteJSON(w, http.StatusOK, gateway.TeamOnboardingResponse{
						Team:                  team,
						Integrations:          []string{},
						AvailableIntegrations: []gateway.TeamOnboardingOption{},
					})
					return
				}
			}
			notConfigured(w)
			return
		}
		gwClient.ProxyRequest(w, r, r.URL.Path, callerFromContext(r.Context(), pool))
	})))

	// Member Connections & Onboarding routes.
	memberConnectionsHandler := requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gwClient == nil {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/connections" {
				WriteJSON(w, http.StatusOK, gateway.MemberConnectionsSummary{
					RequiredMissingCount: 0,
					Connections:          []gateway.MemberConnectionView{},
				})
				return
			}
			notConfigured(w)
			return
		}
		suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/connections")
		targetPath := "/api/v1/gateway/connections" + suffix
		gwClient.ProxyRequest(w, r, targetPath, callerFromContext(r.Context(), pool))
	}))
	apiMux.Handle("/api/v1/connections", memberConnectionsHandler)
	apiMux.Handle("/api/v1/connections/", memberConnectionsHandler)
}

func isPublicLLMGatewayPath(path string) bool {
	switch path {
	case "/v1/models", "/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/embeddings", "/v1/rerank",
		"/openai/v1/models", "/openai/v1/chat/completions", "/openai/v1/responses", "/openai/v1/embeddings", "/openai/v1/rerank",
		"/anthropic/v1/messages":
		return true
	}
	return false
}

func normalizePublicGatewayPath(path string) string {
	switch path {
	case "/openai/v1/models":
		return "/v1/models"
	case "/openai/v1/chat/completions":
		return "/v1/chat/completions"
	case "/openai/v1/responses":
		return "/v1/responses"
	case "/openai/v1/embeddings":
		return "/v1/embeddings"
	case "/openai/v1/rerank":
		return "/v1/rerank"
	case "/anthropic/v1/messages":
		return "/v1/messages"
	default:
		return path
	}
}

func isPublicGatewayPath(path string) bool {
	if path == "/oauth/mcp/start" || path == "/oauth/mcp/callback" || path == "/mcp" || strings.HasPrefix(path, "/mcp/") {
		return true
	}
	return isPublicLLMGatewayPath(path)
}

func resolvePublicAPIKeyCaller(
	w http.ResponseWriter,
	r *http.Request,
	authStore *auth.Store,
) (*gateway.CallerIdentity, bool) {
	scheme, bearer, hasBearer := strings.Cut(r.Header.Get("Authorization"), " ")
	var tok string
	fromXAPIKey := false
	if hasBearer && strings.EqualFold(scheme, "Bearer") && strings.TrimSpace(bearer) != "" {
		tok = strings.TrimSpace(bearer)
	} else if xk := strings.TrimSpace(r.Header.Get("x-api-key")); xk != "" {
		tok = xk
		fromXAPIKey = true
	}
	if strings.HasPrefix(tok, mcpOAuthAccessPrefix) {
		return nil, false
	}
	if !fromXAPIKey && !strings.HasPrefix(tok, "gk_") && !strings.HasPrefix(tok, "guild_") {
		return nil, false
	}
	if authStore == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or revoked api key")
		return nil, true
	}
	id, err := authStore.ValidateAPIKey(r.Context(), tok)
	if err != nil {
		var apiErr *auth.APIError
		if errors.As(err, &apiErr) {
			WriteError(w, apiErr.HTTPStatus(), apiErr.ErrorCode(), apiErr.Error())
			return nil, true
		}
		WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or revoked api key")
		return nil, true
	}
	return &gateway.CallerIdentity{
		OrgID:  id.OrgID,
		UserID: id.UserID,
		Email:  id.Email,
		Role:   id.Role,
		Teams:  id.Teams,
		Roles:  id.Roles,
		IsBot:  id.IsBot,
	}, false
}
