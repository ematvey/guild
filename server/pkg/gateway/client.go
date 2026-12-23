package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"time"
)

func signCallerHeaders(secret, orgID, userID, email, role, teams, roles string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(orgID))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(userID))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(email))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(role))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(teams))
	_, _ = mac.Write([]byte{'\n'})
	_, _ = mac.Write([]byte(roles))
	return hex.EncodeToString(mac.Sum(nil))
}

// callerSignature accepts the original identity-only format when no extended claims are present.
func callerSignature(secret string, h http.Header) string {
	fields := []string{
		h.Get("X-Guild-Org-ID"), h.Get("X-Guild-User-ID"), h.Get("X-Guild-User-Email"),
		h.Get("X-Guild-User-Role"), h.Get("X-Guild-User-Teams"), h.Get("X-Guild-Roles"),
	}
	bot, chat, run := h.Get("X-Guild-Is-Bot"), h.Get("X-Guild-Chat-Id"), h.Get("X-Guild-Run-Id")
	if bot == "" && chat == "" && run == "" {
		return signCallerHeaders(secret, fields[0], fields[1], fields[2], fields[3], fields[4], fields[5])
	}
	payload, _ := json.Marshal(append(fields, bot, chat, run))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("guild-caller-v2\n"))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// Client is the thin HTTP client used by guild-server to talk to the separate guild-gateway
// pod set. guild-server never decrypts provider keys, org connector secrets, or Member OAuth tokens.
type Client struct {
	baseURL      string
	internalKey  string
	publicOrigin string
	httpClient   *http.Client
	proxy        *httputil.ReverseProxy
}

// NewClient constructs a guild-gateway HTTP client/proxy. Returns nil if baseURL is empty.
func NewClient(baseURL, internalKey, publicOrigin string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil
	}
	rp := httputil.NewSingleHostReverseProxy(parsed)
	rp.FlushInterval = -1
	return &Client{
		baseURL:      baseURL,
		internalKey:  internalKey,
		publicOrigin: strings.TrimRight(strings.TrimSpace(publicOrigin), "/"),
		httpClient:   &http.Client{Timeout: 35 * time.Second},
		proxy:        rp,
	}
}

// StampCallerHeaders attaches authenticated internal gateway headers and HMAC signature
// for caller onto h. Pass the optional run ID here so the signature binds it
// with the caller's chat ID. Existing gateway caller headers are cleared first.
func StampCallerHeaders(h http.Header, internalKey string, caller CallerIdentity, runID ...string) {
	if h == nil {
		return
	}
	h.Del("X-Guild-Gateway-Key")
	h.Del("X-Guild-Gateway-Sig")
	h.Del("X-Guild-Org-ID")
	h.Del("X-Guild-User-ID")
	h.Del("X-Guild-User-Email")
	h.Del("X-Guild-User-Role")
	h.Del("X-Guild-User-Teams")
	h.Del("X-Guild-Roles")
	h.Del("X-Guild-Is-Bot")
	h.Del("X-Guild-Chat-Id")
	h.Del("X-Guild-Run-Id")
	if internalKey != "" {
		h.Set("X-Guild-Gateway-Key", internalKey)
	}
	teamsHdr := strings.Join(caller.Teams, ",")
	rolesHdr := strings.Join(caller.Roles, ",")
	h.Set("X-Guild-Org-ID", caller.OrgID)
	h.Set("X-Guild-User-ID", caller.UserID)
	h.Set("X-Guild-User-Email", caller.Email)
	h.Set("X-Guild-User-Role", caller.Role)
	if teamsHdr != "" {
		h.Set("X-Guild-User-Teams", teamsHdr)
	}
	if rolesHdr != "" {
		h.Set("X-Guild-Roles", rolesHdr)
	}
	if caller.IsBot {
		h.Set("X-Guild-Is-Bot", "true")
	}
	if caller.ChatID != "" {
		h.Set("X-Guild-Chat-Id", caller.ChatID)
	}
	if len(runID) > 0 && runID[0] != "" {
		h.Set("X-Guild-Run-Id", runID[0])
	}
	if internalKey != "" {
		h.Set("X-Guild-Gateway-Sig", callerSignature(internalKey, h))
	}
}

// ProxyRequest forwards an HTTP request to guild-gateway at targetPath, stamping verified caller headers.
func (c *Client) ProxyRequest(w http.ResponseWriter, r *http.Request, targetPath string, caller *CallerIdentity) {
	clone := r.Clone(r.Context())
	clone.URL.Path = targetPath
	clone.Header.Del("X-Guild-Gateway-Key")
	clone.Header.Del("X-Guild-Gateway-Sig")
	clone.Header.Del("X-Guild-Org-ID")
	clone.Header.Del("X-Guild-User-ID")
	clone.Header.Del("X-Guild-User-Email")
	clone.Header.Del("X-Guild-User-Role")
	clone.Header.Del("X-Guild-User-Teams")
	clone.Header.Del("X-Guild-Roles")
	clone.Header.Del("X-Guild-Is-Bot")
	clone.Header.Del("X-Guild-Chat-Id")
	clone.Header.Del("X-Guild-Run-Id")
	clone.Header.Del("X-Guild-Public-Origin")
	if c.publicOrigin != "" {
		clone.Header.Set("X-Guild-Public-Origin", c.publicOrigin)
	}
	if caller != nil {
		StampCallerHeaders(clone.Header, c.internalKey, *caller)
	}
	c.proxy.ServeHTTP(w, clone)
}

func (c *Client) postJSON(ctx context.Context, path string, in any, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.internalKey != "" {
		req.Header.Set("X-Guild-Gateway-Key", c.internalKey)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("guild-gateway %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out != nil && len(body) > 0 {
		return json.Unmarshal(body, out)
	}
	return nil
}

// CheckAppTool calls /internal/app-tool-check on guild-gateway.
func (c *Client) CheckAppTool(ctx context.Context, caller CallerIdentity, integration, tool string) (*AppToolCheckResult, error) {
	var out AppToolCheckResult
	err := c.postJSON(ctx, "/internal/app-tool-check", map[string]any{
		"org_id":      caller.OrgID,
		"user_id":     caller.UserID,
		"email":       caller.Email,
		"role":        caller.Role,
		"teams":       caller.Teams,
		"roles":       caller.Roles,
		"integration": integration,
		"tool":        tool,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// InvokeAppTool calls /internal/app-tool-call on guild-gateway.
func (c *Client) InvokeAppTool(ctx context.Context, caller CallerIdentity, integration, tool string, args map[string]any) (ok bool, content, errMsg string, err error) {
	var out struct {
		OK      bool   `json:"ok"`
		Content string `json:"content"`
		Error   string `json:"error"`
	}
	err = c.postJSON(ctx, "/internal/app-tool-call", map[string]any{
		"org_id":      caller.OrgID,
		"user_id":     caller.UserID,
		"email":       caller.Email,
		"role":        caller.Role,
		"teams":       caller.Teams,
		"roles":       caller.Roles,
		"integration": integration,
		"tool":        tool,
		"args":        args,
	}, &out)
	return out.OK, out.Content, out.Error, err
}

// SimulateAppTeams calls /internal/app-team-simulate on guild-gateway.
func (c *Client) SimulateAppTeams(ctx context.Context, orgID string, reqs []AppToolRequirement) ([]TeamAppSimulation, error) {
	var out struct {
		Teams []TeamAppSimulation `json:"teams"`
	}
	err := c.postJSON(ctx, "/internal/app-team-simulate", map[string]any{
		"org_id":       orgID,
		"requirements": reqs,
	}, &out)
	if err != nil {
		return nil, err
	}
	return out.Teams, nil
}

// MemberConnections fetches a Member's live Connections & Onboarding summary from guild-gateway.
func (c *Client) MemberConnections(ctx context.Context, caller CallerIdentity) (*MemberConnectionsSummary, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/gateway/connections", nil)
	if err != nil {
		return nil, err
	}
	StampCallerHeaders(req.Header, c.internalKey, caller)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("guild-gateway connections returned HTTP %d", resp.StatusCode)
	}
	var out MemberConnectionsSummary
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AdminIntegrations fetches the authoritative committed list of org integrations
// (including shared connections, priorities, and probe status) for an admin caller
// from guild-gateway.
func (c *Client) AdminIntegrations(ctx context.Context, caller CallerIdentity) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/gateway/integrations", nil)
	if err != nil {
		return nil, err
	}
	StampCallerHeaders(req.Header, c.internalKey, caller)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("guild-gateway admin integrations returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		Integrations json.RawMessage `json:"integrations"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	raw := out.Integrations
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("[]")
	}
	return raw, nil
}

// AdminCompliance fetches the authoritative org-wide connection compliance and per-integration
// adoption snapshot for an admin caller from guild-gateway.
func (c *Client) AdminCompliance(ctx context.Context, caller CallerIdentity) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/gateway/compliance?active_days=14", nil)
	if err != nil {
		return nil, err
	}
	StampCallerHeaders(req.Header, c.internalKey, caller)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("guild-gateway admin compliance returned HTTP %d", resp.StatusCode)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(trimmed), nil
}

// AdminLLMConfig fetches the authoritative committed list of org LLM providers
// (never returning API key material) and model routes for an admin caller from guild-gateway.
func (c *Client) AdminLLMConfig(ctx context.Context, caller CallerIdentity) (providers json.RawMessage, routes json.RawMessage, err error) {
	fetchRaw := func(path, field string) (json.RawMessage, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
		if err != nil {
			return nil, err
		}
		StampCallerHeaders(req.Header, c.internalKey, caller)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("guild-gateway %s returned HTTP %d", path, resp.StatusCode)
		}
		var env map[string]json.RawMessage
		if err := json.Unmarshal(body, &env); err != nil {
			return nil, err
		}
		raw := env[field]
		if len(raw) == 0 || string(raw) == "null" {
			raw = json.RawMessage("[]")
		}
		return raw, nil
	}
	providers, err = fetchRaw("/api/v1/gateway/llm/providers", "providers")
	if err != nil {
		return nil, nil, err
	}
	routes, err = fetchRaw("/api/v1/gateway/llm/routes", "routes")
	if err != nil {
		return nil, nil, err
	}
	return providers, routes, nil
}

// EmbedRequest is the request payload for Client.Embed (POST /v1/embeddings).
type EmbedRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	Dimensions     int      `json:"dimensions,omitempty"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
}

// EmbedResponse holds the parsed embeddings and token usage returned by POST /v1/embeddings.
type EmbedResponse struct {
	Model        string      `json:"model"`
	Embeddings   [][]float32 `json:"embeddings"`
	PromptTokens int64       `json:"prompt_tokens"`
	TotalTokens  int64       `json:"total_tokens"`
}

// Embed calls POST /v1/embeddings on guild-gateway and returns the embedding vectors ordered by index.
func (c *Client) Embed(ctx context.Context, caller CallerIdentity, req EmbedRequest) (*EmbedResponse, error) {
	if c == nil {
		return nil, fmt.Errorf("guild-gateway client is not configured")
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/embeddings", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	StampCallerHeaders(httpReq.Header, c.internalKey, caller)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("guild-gateway /v1/embeddings returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Model string `json:"model"`
		Data  []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int64 `json:"prompt_tokens"`
			TotalTokens  int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode /v1/embeddings response: %w", err)
	}

	sort.Slice(parsed.Data, func(i, j int) bool {
		return parsed.Data[i].Index < parsed.Data[j].Index
	})
	embeddings := make([][]float32, len(parsed.Data))
	for i, item := range parsed.Data {
		embeddings[i] = item.Embedding
	}
	model := parsed.Model
	if model == "" {
		model = req.Model
	}
	return &EmbedResponse{
		Model:        model,
		Embeddings:   embeddings,
		PromptTokens: parsed.Usage.PromptTokens,
		TotalTokens:  parsed.Usage.TotalTokens,
	}, nil
}

// CaptionImage sends an image to a configured vision model route on guild-gateway
// via POST /v1/chat/completions and returns a Markdown visual description.
func (c *Client) CaptionImage(ctx context.Context, caller CallerIdentity, route, contentType string, data []byte) (string, error) {
	if c == nil {
		return "", fmt.Errorf("guild-gateway client is not configured")
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "image/png"
	}
	dataURI := "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(data)
	payload := map[string]any{
		"model": route,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "text",
						"text": "Describe this image in clear, detailed Markdown so its visual content, diagrams, charts, labels, and visible text are accurately searchable.",
					},
					{
						"type": "image_url",
						"image_url": map[string]string{
							"url": dataURI,
						},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	StampCallerHeaders(httpReq.Header, c.internalKey, caller)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("guild-gateway /v1/chat/completions returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode vision caption response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("vision model returned no choices")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

// RerankRequest is the request payload for Client.Rerank (POST /v1/rerank).
type RerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
	TopN      int      `json:"top_n,omitempty"`
}

// RerankResult holds one reranked document index and relevance score from POST /v1/rerank.
type RerankResult struct {
	Index          int     `json:"index"`
	RelevanceScore float64 `json:"relevance_score"`
}

// Rerank calls POST /v1/rerank on guild-gateway and returns scored results ordered by
// relevance score descending. Both "relevance_score" and "score" response fields are accepted.
func (c *Client) Rerank(ctx context.Context, caller CallerIdentity, req RerankRequest) ([]RerankResult, error) {
	if c == nil {
		return nil, fmt.Errorf("guild-gateway client is not configured")
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/rerank", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	StampCallerHeaders(httpReq.Header, c.internalKey, caller)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("guild-gateway /v1/rerank returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Results []struct {
			Index          int      `json:"index"`
			RelevanceScore *float64 `json:"relevance_score"`
			Score          *float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode /v1/rerank response: %w", err)
	}

	out := make([]RerankResult, 0, len(parsed.Results))
	for _, item := range parsed.Results {
		score := 0.0
		if item.RelevanceScore != nil {
			score = *item.RelevanceScore
		} else if item.Score != nil {
			score = *item.Score
		}
		out = append(out, RerankResult{
			Index:          item.Index,
			RelevanceScore: score,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].RelevanceScore > out[j].RelevanceScore
	})
	return out, nil
}

// CompleteText calls POST /v1/chat/completions on guild-gateway with deterministic
// settings (temperature 0, stream false) and returns the trimmed assistant text.
func (c *Client) CompleteText(ctx context.Context, caller CallerIdentity, model, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	if c == nil {
		return "", fmt.Errorf("guild-gateway client is not configured")
	}
	messages := make([]map[string]any, 0, 2)
	if strings.TrimSpace(systemPrompt) != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": systemPrompt,
		})
	}
	messages = append(messages, map[string]any{
		"role":    "user",
		"content": userPrompt,
	})
	payload := map[string]any{
		"model":       model,
		"messages":    messages,
		"temperature": 0,
		"stream":      false,
	}
	if maxTokens > 0 {
		payload["max_tokens"] = maxTokens
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	StampCallerHeaders(httpReq.Header, c.internalKey, caller)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("guild-gateway /v1/chat/completions returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode /v1/chat/completions response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("model returned no choices")
	}
	rawContent := parsed.Choices[0].Message.Content
	var text string
	if err := json.Unmarshal(rawContent, &text); err == nil {
		return strings.TrimSpace(text), nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rawContent, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
		return strings.TrimSpace(b.String()), nil
	}
	return "", nil
}
