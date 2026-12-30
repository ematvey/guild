package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// LLMProxy implements the Guild Hosted LLM Gateway:
//   - GET  /v1/models
//   - POST /v1/chat/completions  (OpenAI Chat Completions, streaming & non-streaming)
//   - POST /v1/responses         (OpenAI Responses, streaming & non-streaming)
//   - POST /v1/messages          (Anthropic Messages, streaming & non-streaming)
//   - POST /v1/embeddings        (OpenAI Embeddings)
//   - POST /v1/rerank            (OpenAI-compatible / Cohere / Jina / TEI Rerank)
//
// It resolves encrypted provider keys inside guild-gateway, translates between OpenAI Chat
// Completions and Anthropic Messages when caller and upstream protocols differ, enforces
// monthly spend caps, streams responses transparently, and records authoritative token &
// dollar usage in PostgreSQL.
type LLMProxy struct {
	store      *Store
	httpClient *http.Client
}

// NewLLMProxy creates a Hosted LLM Gateway handler backed by Store.
func NewLLMProxy(store *Store) *LLMProxy {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &LLMProxy{
		store: store,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   0,
		},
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

// HandleProxy routes OpenAI/Anthropic model inference requests through the configured provider,
// translating OpenAI Chat Completions <-> Anthropic Messages when caller and provider protocols differ.
func (p *LLMProxy) HandleProxy(w http.ResponseWriter, r *http.Request, caller *CallerIdentity, endpointPath string) {
	requestedRunID := strings.TrimSpace(r.Header.Get("X-Guild-Run-Id"))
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
	if proto == "" {
		proto = "openai"
	}

	upstreamModel := requestedModel
	if route.UpstreamModel != "" {
		upstreamModel = route.UpstreamModel
	}

	defaultsApplied := applyRouteDefaults(payload, endpointPath, route)
	if endpointPath == "/messages" && proto == "anthropic" && caller.internalRunID != "" && payload["max_tokens"] == nil {
		payload["max_tokens"] = 16384
		defaultsApplied = true
	}

	var translateMode string
	var injectedStreamUsage bool
	upstreamPath := endpointPath
	switch {
	case endpointPath == "/chat/completions" && proto == "anthropic":
		translateMode = "openai_to_anthropic"
		upstreamPath = "/messages"
		bodyBytes, err = translateOpenAIChatToAnthropicRequest(payload, upstreamModel)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("failed to translate request: %v", err))
			return
		}
	case endpointPath == "/messages" && proto == "openai":
		translateMode = "anthropic_to_openai"
		upstreamPath = "/chat/completions"
		bodyBytes, err = translateAnthropicToOpenAIChatRequest(payload, upstreamModel)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("failed to translate request: %v", err))
			return
		}
	case endpointPath == "/responses" && proto == "anthropic":
		writeJSONError(w, http.StatusBadRequest, "unsupported_protocol", fmt.Sprintf("provider %q uses anthropic protocol and does not support /responses", route.Provider))
		return
	default:
		modified := upstreamModel != requestedModel || defaultsApplied
		if endpointPath == "/chat/completions" {
			if stream, _ := payload["stream"].(bool); stream {
				so, _ := payload["stream_options"].(map[string]any)
				if inc, _ := so["include_usage"].(bool); !inc {
					nextSO := make(map[string]any, len(so)+1)
					for k, v := range so {
						nextSO[k] = v
					}
					nextSO["include_usage"] = true
					payload["stream_options"] = nextSO
					injectedStreamUsage = true
					modified = true
				}
			}
		}
		if modified {
			payload["model"] = upstreamModel
			bodyBytes, _ = json.Marshal(payload)
		}
	}

	upstreamURL := normalizeProviderBaseURL(baseURL) + upstreamPath
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	for _, header := range []string{"Traceparent", "Tracestate"} {
		if value := r.Header.Get(header); value != "" {
			upReq.Header.Set(header, value)
		}
	}
	if proto == "anthropic" {
		if apiKey != "" {
			upReq.Header.Set("x-api-key", apiKey)
		}
		if av := r.Header.Get("anthropic-version"); av != "" {
			upReq.Header.Set("anthropic-version", av)
		} else {
			upReq.Header.Set("anthropic-version", "2023-06-01")
		}
		if ab := r.Header.Get("anthropic-beta"); ab != "" {
			upReq.Header.Set("anthropic-beta", ab)
		}
	} else if apiKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	upResp, err := p.httpClient.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", fmt.Sprintf("upstream model request failed: %v", err))
		return
	}
	defer upResp.Body.Close()

	ct := upResp.Header.Get("Content-Type")
	isStream := upResp.StatusCode >= 200 && upResp.StatusCode < 300 &&
		strings.Contains(strings.ToLower(ct), "text/event-stream")

	if !isStream {
		respBytes, err := io.ReadAll(io.LimitReader(upResp.Body, 32<<20))
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "upstream_error", "failed reading upstream response")
			return
		}
		if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
			if ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.WriteHeader(upResp.StatusCode)
			_, _ = w.Write(respBytes)
			return
		}

		var usage llmUsageCounts
		switch translateMode {
		case "openai_to_anthropic":
			var outBytes []byte
			outBytes, usage, err = translateAnthropicToOpenAIChatResponse(respBytes, requestedModel)
			if err != nil {
				writeJSONError(w, http.StatusBadGateway, "upstream_error", "failed to translate upstream response")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(upResp.StatusCode)
			_, _ = w.Write(outBytes)
		case "anthropic_to_openai":
			var outBytes []byte
			outBytes, usage, err = translateOpenAIChatToAnthropicResponse(respBytes, requestedModel)
			if err != nil {
				writeJSONError(w, http.StatusBadGateway, "upstream_error", "failed to translate upstream response")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(upResp.StatusCode)
			_, _ = w.Write(outBytes)
		default:
			if ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.WriteHeader(upResp.StatusCode)
			_, _ = w.Write(respBytes)
			usage = extractUsageFromJSON(respBytes)
		}
		p.recordUsage(r.Context(), caller, route, requestedRunID, usage)
		return
	}

	// Streaming SSE (pass-through or cross-protocol translated) while observing usage.
	if translateMode != "" {
		w.Header().Set("Content-Type", "text/event-stream")
	} else if ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(upResp.StatusCode)
	flusher, _ := w.(http.Flusher)

	var usage llmUsageCounts
	switch translateMode {
	case "openai_to_anthropic":
		usage = streamAnthropicToOpenAIChatSSE(upResp.Body, w, flusher, requestedModel)
	case "anthropic_to_openai":
		usage = streamOpenAIChatToAnthropicSSE(upResp.Body, w, flusher, requestedModel)
	default:
		scanner := bufio.NewScanner(upResp.Body)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		skipNextBlank := false
		for scanner.Scan() {
			line := scanner.Text()
			if skipNextBlank && line == "" {
				skipNextBlank = false
				continue
			}
			skipNextBlank = false
			if strings.HasPrefix(line, "data:") {
				raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if raw != "" && raw != "[DONE]" {
					rawBytes := []byte(raw)
					usage.merge(extractUsageFromJSON(rawBytes))
					if injectedStreamUsage && isUsageOnlyOpenAIChunk(rawBytes) {
						skipNextBlank = true
						continue
					}
				}
			}
			_, _ = io.WriteString(w, line+"\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
	p.recordUsage(r.Context(), caller, route, requestedRunID, usage)
}

// HandleEmbeddings proxies OpenAI-compatible POST /v1/embeddings requests through
// the configured upstream provider, enforcing monthly spend limits and recording usage.
func (p *LLMProxy) HandleEmbeddings(w http.ResponseWriter, r *http.Request, caller *CallerIdentity) {
	p.handleOpenAIJSONProxy(w, r, caller, "/embeddings")
}

// HandleRerank proxies POST /v1/rerank requests through the configured upstream
// provider, enforcing monthly spend limits and recording usage when reported.
func (p *LLMProxy) HandleRerank(w http.ResponseWriter, r *http.Request, caller *CallerIdentity) {
	p.handleOpenAIJSONProxy(w, r, caller, "/rerank")
}

func (p *LLMProxy) handleOpenAIJSONProxy(w http.ResponseWriter, r *http.Request, caller *CallerIdentity, endpointPath string) {
	requestedRunID := strings.TrimSpace(r.Header.Get("X-Guild-Run-Id"))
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
	if proto == "" {
		proto = "openai"
	}
	if proto == "anthropic" {
		writeJSONError(w, http.StatusBadRequest, "unsupported_protocol", fmt.Sprintf("provider %q uses anthropic protocol and does not support %s", route.Provider, endpointPath))
		return
	}

	upstreamModel := requestedModel
	if route.UpstreamModel != "" {
		upstreamModel = route.UpstreamModel
	}
	if upstreamModel != requestedModel {
		payload["model"] = upstreamModel
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", "failed to encode request body")
			return
		}
	}

	upstreamURL := normalizeProviderBaseURL(baseURL) + endpointPath
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	for _, header := range []string{"Traceparent", "Tracestate"} {
		if value := r.Header.Get(header); value != "" {
			upReq.Header.Set(header, value)
		}
	}
	if apiKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	upResp, err := p.httpClient.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", fmt.Sprintf("upstream model request failed: %v", err))
		return
	}
	defer upResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(upResp.Body, 32<<20))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_error", "failed reading upstream response")
		return
	}
	if ct := upResp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(upResp.StatusCode)
	_, _ = w.Write(respBytes)

	if upResp.StatusCode >= 200 && upResp.StatusCode < 300 {
		usage := extractUsageFromJSON(respBytes)
		p.recordUsage(r.Context(), caller, route, requestedRunID, usage)
	}
}

func isUsageOnlyOpenAIChunk(raw []byte) bool {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return false
	}
	if _, hasErr := doc["error"]; hasErr {
		return false
	}
	u, ok := doc["usage"].(map[string]any)
	if !ok || len(u) == 0 {
		return false
	}
	choices, ok := doc["choices"].([]any)
	if ok && len(choices) > 0 {
		return false
	}
	return true
}

func (p *LLMProxy) recordUsage(ctx context.Context, caller *CallerIdentity, route *LLMModelRouteRow, requestedRunID string, usage llmUsageCounts) {
	var cost *float64
	if usage.InputTokens != nil || usage.OutputTokens != nil {
		var inVal, outVal float64
		if usage.InputTokens != nil {
			inVal = float64(*usage.InputTokens)
		}
		if usage.OutputTokens != nil {
			outVal = float64(*usage.OutputTokens)
		}
		c := (inVal/1_000_000.0)*route.PricePerMTokInUSD + (outVal/1_000_000.0)*route.PricePerMTokOutUSD
		cost = &c
	}
	_ = p.store.RecordLLMUsageForChatRun(
		context.WithoutCancel(ctx),
		caller.OrgID, caller.UserID, caller.ChatID, requestedRunID, route.Provider, route.Model,
		usage.InputTokens, usage.OutputTokens, usage.ReasoningTokens, usage.CachedTokens,
		cost,
	)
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
