package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// LLMProxy implements the Guild Hosted LLM Gateway:
//   - GET  /v1/models
//   - POST /v1/chat/completions  (OpenAI Chat Completions, streaming & non-streaming)
//   - POST /v1/responses         (OpenAI Responses, streaming & non-streaming)
//   - POST /v1/messages          (Anthropic Messages, streaming & non-streaming)
//
// It resolves encrypted provider keys inside guild-gateway, enforces monthly spend caps,
// streams responses transparently, and records authoritative token & dollar usage in PostgreSQL.
type LLMProxy struct {
	store      *Store
	httpClient *http.Client
}

// NewLLMProxy creates a Hosted LLM Gateway handler backed by Store.
func NewLLMProxy(store *Store) *LLMProxy {
	return &LLMProxy{
		store:      store,
		httpClient: &http.Client{Timeout: 5 * time.Minute},
	}
}

// HandleModels serves GET /v1/models in OpenAI-compatible list format from the in-RAM snapshot.
func (p *LLMProxy) HandleModels(w http.ResponseWriter, r *http.Request, caller *CallerIdentity) {
	routes, err := p.store.CachedModelRoutes(r.Context(), caller.OrgID, true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "failed to list model routes")
		return
	}
	data := make([]map[string]any, 0, len(routes))
	now := time.Now().Unix()
	for _, rt := range routes {
		item := map[string]any{
			"id":             rt.Model,
			"object":         "model",
			"created":        now,
			"owned_by":       "guild-gateway",
			"context_window": rt.ContextWindow,
		}
		if rt.Alias != "" && rt.Alias != rt.Model {
			item["alias"] = rt.Alias
		}
		data = append(data, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// HandleProxy routes OpenAI/Anthropic model inference requests through the configured provider.
func (p *LLMProxy) HandleProxy(w http.ResponseWriter, r *http.Request, caller *CallerIdentity, endpointPath string) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "failed to read request body")
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	requestedModel, _ := payload["model"].(string)
	if requestedModel == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "model is required")
		return
	}
	route, err := p.store.CachedFindModelRoute(r.Context(), caller.OrgID, requestedModel)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", "failed to resolve model route")
		return
	}
	if route == nil {
		writeJSONError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("model %q is not configured or enabled", requestedModel))
		return
	}

	// Enforce monthly spend limit when configured.
	if route.MonthlySpendLimitUSD != nil && *route.MonthlySpendLimitUSD > 0 {
		spent, serr := p.store.MonthlySpendUSD(r.Context(), caller.OrgID, route.Model)
		if serr == nil && spent >= *route.MonthlySpendLimitUSD {
			modelLabel := route.Alias
			if modelLabel == "" {
				modelLabel = route.Model
			}
			writeJSONError(w, http.StatusTooManyRequests, "spend_limit_exceeded",
				fmt.Sprintf("monthly spend limit ($%.2f) reached for model %q", *route.MonthlySpendLimitUSD, modelLabel))
			return
		}
	}

	proto, baseURL, apiKey, err := p.store.CachedResolveProvider(r.Context(), caller.OrgID, route.Provider)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "provider_not_found", fmt.Sprintf("provider %q is not configured", route.Provider))
		return
	}

	// Rewrite alias to upstream provider model identifier.
	if route.UpstreamModel != "" && route.UpstreamModel != requestedModel {
		payload["model"] = route.UpstreamModel
		bodyBytes, _ = json.Marshal(payload)
	}

	upstreamURL := normalizeProviderBaseURL(baseURL) + endpointPath
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		if proto == "anthropic" || endpointPath == "/messages" {
			upReq.Header.Set("x-api-key", apiKey)
			if av := r.Header.Get("anthropic-version"); av != "" {
				upReq.Header.Set("anthropic-version", av)
			} else {
				upReq.Header.Set("anthropic-version", "2023-06-01")
			}
		} else {
			upReq.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	upResp, err := p.httpClient.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", fmt.Sprintf("upstream model request failed: %v", err))
		return
	}
	defer upResp.Body.Close()

	ct := upResp.Header.Get("Content-Type")
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	isStream := strings.Contains(strings.ToLower(ct), "text/event-stream")
	if !isStream {
		respBytes, err := io.ReadAll(io.LimitReader(upResp.Body, 32<<20))
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "upstream_error", "failed reading upstream response")
			return
		}
		w.WriteHeader(upResp.StatusCode)
		_, _ = w.Write(respBytes)
		if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
			inTok, outTok := extractUsageFromJSON(respBytes)
			p.recordUsage(r.Context(), caller, route, inTok, outTok)
		}
		return
	}

	// Streaming SSE pass-through while observing usage chunks.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(upResp.StatusCode)
	flusher, _ := w.(http.Flusher)

	var inTok, outTok *int64
	scanner := bufio.NewScanner(upResp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = io.WriteString(w, line+"\n")
		if flusher != nil {
			flusher.Flush()
		}
		if strings.HasPrefix(line, "data:") {
			raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if raw != "" && raw != "[DONE]" {
				i, o := extractUsageFromJSON([]byte(raw))
				if i != nil && (*i > 0 || inTok == nil) {
					inTok = i
				}
				if o != nil && (*o > 0 || outTok == nil) {
					outTok = o
				}
			}
		}
	}
	if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
		p.recordUsage(r.Context(), caller, route, inTok, outTok)
	}
}

func (p *LLMProxy) recordUsage(ctx context.Context, caller *CallerIdentity, route *LLMModelRouteRow, inTok, outTok *int64) {
	var cost *float64
	if inTok != nil || outTok != nil {
		var inVal, outVal float64
		if inTok != nil {
			inVal = float64(*inTok)
		}
		if outTok != nil {
			outVal = float64(*outTok)
		}
		c := (inVal/1_000_000.0)*route.PricePerMTokInUSD + (outVal/1_000_000.0)*route.PricePerMTokOutUSD
		cost = &c
	}
	_ = p.store.RecordLLMUsage(context.WithoutCancel(ctx), caller.OrgID, caller.UserID, route.Provider, route.Model, inTok, outTok, cost)
}

func normalizeProviderBaseURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch strings.ToLower(trimmed) {
	case "https://api.openai.com",
		"https://api.anthropic.com",
		"https://openrouter.ai/api",
		"https://api.groq.com/openai":
		return trimmed + "/v1"
	default:
		return trimmed
	}
}

func extractUsageFromJSON(raw []byte) (inTok, outTok *int64) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil
	}
	u, ok := doc["usage"].(map[string]any)
	if !ok {
		if msg, ok := doc["message"].(map[string]any); ok {
			u, _ = msg["usage"].(map[string]any)
		} else if resp, ok := doc["response"].(map[string]any); ok {
			u, _ = resp["usage"].(map[string]any)
		}
	}
	if u == nil {
		return nil, nil
	}
	if v, ok := numToInt64(u["prompt_tokens"]); ok {
		inTok = &v
	} else if v, ok := numToInt64(u["input_tokens"]); ok {
		if cc, ok := numToInt64(u["cache_creation_input_tokens"]); ok {
			v += cc
		}
		if cr, ok := numToInt64(u["cache_read_input_tokens"]); ok {
			v += cr
		}
		inTok = &v
	}
	if v, ok := numToInt64(u["completion_tokens"]); ok {
		outTok = &v
	} else if v, ok := numToInt64(u["output_tokens"]); ok {
		outTok = &v
	}
	return inTok, outTok
}

func numToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}
