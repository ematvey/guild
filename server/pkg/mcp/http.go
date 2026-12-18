package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
)

const oauthCallbackPath = "/api/v1/mcp/oauth/callback"

var (
	reServerName     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	reOAuthState     = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	reCompletionCode = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
	reSlugClean      = regexp.MustCompile(`[^a-z0-9_-]+`)
	reSlugTrim       = regexp.MustCompile(`^[^a-z0-9]+|[-_]+$`)
)

var reservedServerNames = map[string]struct{}{
	"read":          {},
	"write":         {},
	"edit":          {},
	"bash":          {},
	"exec":          {},
	"codemode":      {},
	"read_skill":    {},
	"search_skills": {},
	"push_skill":    {},
	"tool_search":   {},
	"guild":         {},
}

// ValidateServerName checks that name is a valid, non-reserved connection slug.
func ValidateServerName(name string) error {
	if !reServerName.MatchString(name) {
		return errBadRequest("name must match [a-z0-9][a-z0-9_-]{0,63}")
	}
	if _, reserved := reservedServerNames[name]; reserved {
		return errBadRequest(fmt.Sprintf("name %s is reserved", name))
	}
	if strings.HasPrefix(name, "int_") {
		return errBadRequest("names starting with int_ are reserved")
	}
	return nil
}

// ValidateHeaders checks custom HTTP headers submitted for a personal MCP server.
func ValidateHeaders(raw map[string]any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	if len(raw) > 32 {
		return nil, errBadRequest("too many headers")
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if strings.TrimSpace(k) == "" || len(k) > 128 {
			return nil, errBadRequest("invalid header name")
		}
		s, ok := v.(string)
		if !ok {
			return nil, errBadRequest("header values must be strings")
		}
		if len(s) > 8192 {
			return nil, errBadRequest("header value too long")
		}
		out[k] = s
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ProbeTool is one tool entry returned in a probe or /tools response.
type ProbeTool struct {
	Name        string `json:"name"`
	CallName    string `json:"call_name"`
	Description string `json:"description"`
}

// ProbeResult is the HTTP 200 payload returned by probe and /tools endpoints.
type ProbeResult struct {
	OK    bool        `json:"ok"`
	Name  string      `json:"name,omitempty"`
	Tools []ProbeTool `json:"tools,omitempty"`
	Error string      `json:"error,omitempty"`
}

// Handler serves personal MCP CRUD, probe, OAuth, and optional internal aggregation routes.
type Handler struct {
	store      *Store
	client     *Client
	policy     URLPolicy
	apiURL     string
	aggregator *Aggregator
}

// NewHandler creates a personal MCP Handler.
func NewHandler(store *Store, client *Client, policy URLPolicy, apiURL string) *Handler {
	if client == nil {
		client = NewClient(policy)
	}
	return &Handler{
		store:  store,
		client: client,
		policy: policy,
		apiURL: strings.TrimRight(apiURL, "/"),
	}
}

// WithAggregator attaches an Aggregator so RegisterRoutes also mounts /api/v1/internal/personal-mcp.
func (h *Handler) WithAggregator(agg *Aggregator) *Handler {
	h.aggregator = agg
	return h
}

// RegisterRoutes mounts the personal MCP Settings API and OAuth routes onto mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /api/v1/mcp/servers", requireUser(http.HandlerFunc(h.handleList)))
	mux.Handle("POST /api/v1/mcp/servers", requireUser(http.HandlerFunc(h.handleCreate)))
	mux.Handle("PATCH /api/v1/mcp/servers/{id}", requireUser(http.HandlerFunc(h.handlePatch)))
	mux.Handle("DELETE /api/v1/mcp/servers/{id}", requireUser(http.HandlerFunc(h.handleDelete)))
	mux.Handle("POST /api/v1/mcp/probe", requireUser(http.HandlerFunc(h.handleProbeDraft)))
	mux.Handle("POST /api/v1/mcp/servers/{id}/probe", requireUser(http.HandlerFunc(h.handleProbeSaved)))
	mux.Handle("GET /api/v1/mcp/servers/{id}/tools", requireUser(http.HandlerFunc(h.handleProbeSaved)))
	mux.Handle("POST /api/v1/mcp/oauth/start", requireUser(http.HandlerFunc(h.handleOAuthStart)))
	mux.HandleFunc("GET "+oauthCallbackPath, h.handleOAuthCallback)
	mux.Handle("POST /api/v1/mcp/oauth/complete", requireUser(http.HandlerFunc(h.handleOAuthComplete)))
	if h.aggregator != nil {
		h.aggregator.RegisterRoutes(mux)
	}
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	rows, err := h.store.List(r.Context(), u.OrgID, u.ID)
	if err != nil {
		writeError(w, errInternal("failed to list personal MCP servers"))
		return
	}
	views := make([]ServerView, 0, len(rows))
	for _, row := range rows {
		views = append(views, h.store.View(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": views})
}

func (h *Handler) handleCreate(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	name, rawURL, headers, err := h.parseDraft(r.Context(), body)
	if err != nil {
		writeError(w, err)
		return
	}
	enabled := true
	if v, ok := body["enabled"]; ok {
		b, ok := v.(bool)
		if !ok {
			writeError(w, errBadRequest("enabled must be a boolean"))
			return
		}
		enabled = b
	}

	existing, err := h.store.List(r.Context(), u.OrgID, u.ID)
	if err != nil {
		writeError(w, errInternal("failed to list existing servers"))
		return
	}
	used := make(map[string]struct{}, len(existing))
	for _, row := range existing {
		used[row.Name] = struct{}{}
	}
	if name != "" {
		if _, dup := used[name]; dup {
			writeError(w, errConflict("name_taken", fmt.Sprintf("a server named %s already exists", name)))
			return
		}
	}

	var probe *ProbeResult
	if name == "" {
		pr := h.probeEndpoint(r.Context(), "", rawURL, headers, used)
		probe = &pr
		if pr.OK && pr.Name != "" {
			name = pr.Name
		} else {
			name = discoveredServerName(rawURL, used, "")
		}
	}

	row, err := h.store.Create(r.Context(), u.OrgID, u.ID, name, rawURL, headers, enabled, nil)
	if err != nil {
		writeError(w, err)
		return
	}
	resp := map[string]any{"server": h.store.View(*row)}
	if probe != nil {
		resp["probe"] = probe
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handlePatch(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid server id"))
		return
	}
	body, err := decodeJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	var patch UpdatePatch
	if v, ok := body["name"]; ok {
		s, ok := v.(string)
		if !ok {
			writeError(w, errBadRequest("name must be a string"))
			return
		}
		if err := ValidateServerName(s); err != nil {
			writeError(w, err)
			return
		}
		patch.Name = &s
	}
	if v, ok := body["url"]; ok {
		s, ok := v.(string)
		if !ok {
			writeError(w, errBadRequest("url must be a string"))
			return
		}
		if _, err := ValidateURL(r.Context(), s, h.policy); err != nil {
			writeError(w, err)
			return
		}
		patch.URL = &s
	}
	if v, ok := body["headers"]; ok {
		patch.HeadersSet = true
		if v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				writeError(w, errBadRequest("headers must be a JSON object of name -> value"))
				return
			}
			hdrs, err := ValidateHeaders(m)
			if err != nil {
				writeError(w, err)
				return
			}
			patch.Headers = hdrs
		}
	}
	if v, ok := body["enabled"]; ok {
		b, ok := v.(bool)
		if !ok {
			writeError(w, errBadRequest("enabled must be a boolean"))
			return
		}
		patch.Enabled = &b
	}

	if patch.Name != nil {
		existing, err := h.store.List(r.Context(), u.OrgID, u.ID)
		if err != nil {
			writeError(w, errInternal("failed to list servers"))
			return
		}
		for _, row := range existing {
			if row.ID != id && row.Name == *patch.Name {
				writeError(w, errConflict("name_taken", fmt.Sprintf("a server named %s already exists", *patch.Name)))
				return
			}
		}
	}

	row, err := h.store.Update(r.Context(), u.OrgID, u.ID, id, patch)
	if err != nil {
		writeError(w, err)
		return
	}
	if row == nil {
		writeError(w, errNotFound("no such server"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"server": h.store.View(*row)})
}

func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid server id"))
		return
	}
	gone, err := h.store.Delete(r.Context(), u.OrgID, u.ID, id)
	if err != nil {
		writeError(w, errInternal("failed to delete server"))
		return
	}
	if !gone {
		writeError(w, errNotFound("no such server"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleProbeDraft(w http.ResponseWriter, r *http.Request) {
	if auth.UserFromContext(r.Context()) == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	name, rawURL, headers, err := h.parseDraft(r.Context(), body)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.probeEndpoint(r.Context(), name, rawURL, headers, nil))
}

func (h *Handler) handleProbeSaved(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid server id"))
		return
	}
	row, err := h.store.Get(r.Context(), u.OrgID, u.ID, id)
	if err != nil {
		writeError(w, errInternal("failed to load server"))
		return
	}
	if row == nil {
		writeError(w, errNotFound("no such server"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	headers, err := h.store.ResolveAuthHeaders(ctx, row, h.client.httpClient(), h.policy, "")
	if err != nil {
		writeJSON(w, http.StatusOK, ProbeResult{OK: false, Error: err.Error()})
		return
	}
	res := h.probeEndpoint(ctx, row.Name, row.URL, headers, nil)
	if !res.OK && len(row.OAuthEnc) > 0 && strings.Contains(res.Error, "HTTP 401") {
		if refreshed, rerr := h.store.ResolveAuthHeaders(ctx, row, h.client.httpClient(), h.policy, headers["Authorization"]); rerr == nil {
			res = h.probeEndpoint(ctx, row.Name, row.URL, refreshed, nil)
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	name, rawURL, _, err := h.parseDraft(r.Context(), body)
	if err != nil {
		writeError(w, err)
		return
	}
	if name != "" {
		existing, err := h.store.List(r.Context(), u.OrgID, u.ID)
		if err != nil {
			writeError(w, errInternal("failed to list servers"))
			return
		}
		for _, row := range existing {
			if row.Name == name {
				writeError(w, errConflict("name_taken", fmt.Sprintf("a server named %s already exists", name)))
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	meta, err := DiscoverOAuth(ctx, rawURL, h.client, h.policy)
	if err != nil {
		slog.Warn("personal mcp oauth metadata discovery failed",
			"org_id", u.OrgID,
			"user_id", u.ID,
			"reason", OAuthDiscoveryReason(err),
		)
		writeError(w, errBadRequest(err.Error()))
		return
	}
	if meta == nil {
		writeJSON(w, http.StatusOK, map[string]any{"authorizationUrl": nil})
		return
	}
	if meta.RegistrationEndpoint == "" {
		writeError(w, errBadRequest("This MCP server requires a pre-registered OAuth client"))
		return
	}
	callbackURL, err := url.Parse(h.apiURL + oauthCallbackPath)
	if err != nil || (!h.policy.AllowPrivate && callbackURL.Scheme != "https") {
		writeError(w, errBadRequest("The Guild OAuth callback must use HTTPS"))
		return
	}
	redirectURI := callbackURL.String()

	regResp, err := OAuthPostJSON(ctx, meta.RegistrationEndpoint, map[string]any{
		"client_name":                "Guild",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}, h.client.httpClient(), h.policy)
	if err != nil {
		writeError(w, errBadRequest(err.Error()))
		return
	}
	clientID, _ := regResp["client_id"].(string)
	if clientID == "" {
		writeError(w, errBadRequest("OAuth registration did not return a client ID"))
		return
	}
	if authMethod, ok := regResp["token_endpoint_auth_method"].(string); ok && authMethod != "" && authMethod != "none" {
		writeError(w, errBadRequest("MCP OAuth server did not register a public client"))
		return
	}

	state, err := randomBase64URL(32)
	if err != nil {
		writeError(w, errInternal("failed to generate state"))
		return
	}
	verifier, err := randomBase64URL(32)
	if err != nil {
		writeError(w, errInternal("failed to generate PKCE verifier"))
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := crypto.Base64URLEncode(sum[:])

	authURL, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		writeError(w, errBadRequest("invalid authorization endpoint"))
		return
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("resource", meta.Resource)
	if meta.Scope != "" {
		q.Set("scope", meta.Scope)
	}
	authURL.RawQuery = q.Encode()

	err = h.store.BeginOAuth(r.Context(), u.OrgID, u.ID, state, OAuthDraft{
		Name:        name,
		URL:         rawURL,
		RedirectURI: redirectURI,
		Verifier:    verifier,
		Issuer:      meta.Issuer,
		Client: OAuthTokenState{
			ClientID:      clientID,
			TokenEndpoint: meta.TokenEndpoint,
			Resource:      meta.Resource,
		},
	}, 10*time.Minute)
	if err != nil {
		writeError(w, errInternal("failed to persist OAuth state"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authorizationUrl": authURL.String()})
}

func (h *Handler) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	q := r.URL.Query()
	state := q.Get("state")
	code := q.Get("code")
	oauthErr := q.Get("error")
	iss := q.Get("iss")

	if !reOAuthState.MatchString(state) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Invalid MCP authorization request."))
		return
	}
	pending, err := h.store.ConsumeOAuth(r.Context(), state)
	if err != nil || pending == nil || code == "" || oauthErr != "" || (iss != "" && iss != pending.Draft.Issuer) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("MCP authorization was declined, expired, or invalid. Start again in Guild."))
		return
	}
	completion, err := randomBase64URL(16)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("MCP authorization could not be completed. Start again in Guild."))
		return
	}
	draft := pending.Draft
	draft.Code = code
	if err := h.store.BeginOAuth(r.Context(), pending.OrgID, pending.UserID, completion, draft, 10*time.Minute); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("MCP authorization could not be completed. Start again in Guild."))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "Paste this one-time code into Guild to connect your MCP server:\n\n%s", completion)
}

func (h *Handler) handleOAuthComplete(w http.ResponseWriter, r *http.Request) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		writeError(w, errUnauthorized("authentication required"))
		return
	}
	body, err := decodeJSONMap(r)
	if err != nil {
		writeError(w, err)
		return
	}
	completion, _ := body["completion"].(string)
	if !reCompletionCode.MatchString(completion) {
		writeError(w, errBadRequest("Enter the one-time code from your browser"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	draft, err := h.store.ExchangeOAuthCompletion(ctx, completion, u.OrgID, u.ID, h.client.httpClient(), h.policy)
	if err != nil {
		writeError(w, errBadRequest(err.Error()))
		return
	}
	if draft == nil {
		writeError(w, errBadRequest("This authorization code expired or was already used"))
		return
	}
	existing, err := h.store.List(r.Context(), u.OrgID, u.ID)
	if err != nil {
		writeError(w, errInternal("failed to list existing servers"))
		return
	}
	used := make(map[string]struct{}, len(existing))
	for _, row := range existing {
		used[row.Name] = struct{}{}
	}
	probe := h.probeEndpoint(ctx, draft.Name, draft.URL, map[string]string{
		"Authorization": "Bearer " + draft.Client.AccessToken,
	}, used)
	if !probe.OK {
		writeError(w, errBadRequest(probe.Error))
		return
	}
	row, err := h.store.SaveOAuthCompletion(r.Context(), completion, u.OrgID, u.ID, probe.Name)
	if err != nil {
		writeError(w, errBadRequest(err.Error()))
		return
	}
	if row == nil {
		writeError(w, errBadRequest("This authorization code expired or was already used"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server": h.store.View(*row),
		"probe":  probe,
	})
}

func (h *Handler) parseDraft(ctx context.Context, body map[string]any) (string, string, map[string]string, error) {
	var name string
	if rawName, ok := body["name"]; ok && rawName != nil {
		s, ok := rawName.(string)
		if !ok {
			return "", "", nil, errBadRequest("name must be a string")
		}
		if s != "" {
			if err := ValidateServerName(s); err != nil {
				return "", "", nil, err
			}
			name = s
		}
	}
	rawURL, ok := body["url"].(string)
	if !ok || strings.TrimSpace(rawURL) == "" {
		return "", "", nil, errBadRequest("missing url")
	}
	if _, err := ValidateURL(ctx, rawURL, h.policy); err != nil {
		return "", "", nil, err
	}
	var headers map[string]string
	if rawHdrs, ok := body["headers"]; ok && rawHdrs != nil {
		m, ok := rawHdrs.(map[string]any)
		if !ok {
			return "", "", nil, errBadRequest("headers must be a JSON object of name -> value")
		}
		var err error
		headers, err = ValidateHeaders(m)
		if err != nil {
			return "", "", nil, err
		}
	}
	return name, rawURL, headers, nil
}

func (h *Handler) probeEndpoint(
	ctx context.Context,
	serverName string,
	rawURL string,
	headers map[string]string,
	usedNames map[string]struct{},
) ProbeResult {
	info, tools, err := h.client.ListTools(ctx, rawURL, headers)
	if err != nil {
		return ProbeResult{OK: false, Error: err.Error()}
	}
	name := serverName
	if name == "" {
		name = discoveredServerName(rawURL, usedNames, info.Name)
	}
	probeTools := make([]ProbeTool, 0, len(tools))
	for _, t := range tools {
		probeTools = append(probeTools, ProbeTool{
			Name:        t.Name,
			CallName:    NamespaceTool(name, t.Name),
			Description: t.Description,
		})
	}
	return ProbeResult{
		OK:    true,
		Name:  name,
		Tools: probeTools,
	}
}

func discoveredServerName(rawURL string, used map[string]struct{}, reportedName string) string {
	slugify := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = reSlugClean.ReplaceAllString(s, "-")
		s = reSlugTrim.ReplaceAllString(s, "")
		if len(s) > 64 {
			s = s[:64]
		}
		return s
	}
	base := slugify(reportedName)
	if base == "" {
		if u, err := url.Parse(rawURL); err == nil {
			base = slugify(u.Hostname())
		}
	}
	if base == "" {
		base = "mcp-server"
	}
	if _, reserved := reservedServerNames[base]; reserved || strings.HasPrefix(base, "int_") {
		base = "mcp-" + base
		if len(base) > 64 {
			base = base[:64]
		}
	}
	name := base
	for i := 2; ; i++ {
		if _, exists := used[name]; !exists {
			return name
		}
		suffix := fmt.Sprintf("-%d", i)
		prefix := base
		if len(prefix)+len(suffix) > 64 {
			prefix = prefix[:64-len(suffix)]
		}
		name = prefix + suffix
	}
}

func randomBase64URL(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return crypto.Base64URLEncode(b), nil
}

func decodeJSONMap(r *http.Request) (map[string]any, error) {
	if r.Body == nil {
		return nil, errBadRequest("expected JSON body")
	}
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&out); err != nil || out == nil {
		return nil, errBadRequest("invalid JSON body")
	}
	return out, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, apiErr.Status, map[string]any{
			"error": map[string]string{
				"code":    apiErr.Code,
				"message": apiErr.Message,
			},
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": map[string]string{
			"code":    "internal",
			"message": "internal server error",
		},
	})
}
