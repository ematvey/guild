package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	// TurnInstructionsExtensionURI carries per-Turn dynamic system instructions
	// on inbound A2A Message.Metadata and declares support on the AgentCard.
	TurnInstructionsExtensionURI = "https://guild.dev/extensions/turn-instructions/v1"

	// ManualCompactionExtensionURI carries manual compaction requests on inbound
	// A2A Message.Metadata and structured confirmation results on outbound
	// Artifact and terminal Task/TaskStatusUpdateEvent metadata.
	ManualCompactionExtensionURI = "https://guild.dev/extensions/manual-compaction/v1"

	// ContextOccupancyExtensionURI carries the latest single-request prompt
	// occupancy snapshot on outbound Artifact and terminal Task/Status metadata.
	ContextOccupancyExtensionURI = "https://guild.dev/extensions/context-occupancy/v1"

	// TurnPhaseMetadataKey carries fine-grained runtime turn phase on A2A
	// TaskStatusUpdateEvent metadata (e.g. "recalling_memory", "working").
	TurnPhaseMetadataKey     = "guild.dev/phase"
	TurnPhaseRecallingMemory = "recalling_memory"
	TurnPhaseWorking         = "working"

	// GuildInstructionsPlaceholder is the AgentTemplate system prompt token
	// replaced per Turn with dynamic Guild instructions.
	GuildInstructionsPlaceholder = "{{GUILD_INSTRUCTIONS}}"
)

var (
	primeTurnInstructionsExtension = a2a.AgentExtension{
		URI:         TurnInstructionsExtensionURI,
		Description: "Per-turn dynamic system instructions",
		Required:    false,
	}
	primeManualCompactionExtension = a2a.AgentExtension{
		URI:         ManualCompactionExtensionURI,
		Description: "Headless manual session compaction with confirmation metadata",
		Required:    false,
	}
	primeContextOccupancyExtension = a2a.AgentExtension{
		URI:         ContextOccupancyExtensionURI,
		Description: "Latest single-request session context occupancy",
		Required:    false,
	}
)

func primeGuildExtensions(hasModelProxy bool) []a2a.AgentExtension {
	exts := []a2a.AgentExtension{primeManualCompactionExtension}
	if hasModelProxy {
		exts = append(exts, primeTurnInstructionsExtension, primeContextOccupancyExtension)
	}
	return exts
}

func guildExtensionActivationInterceptor() a2asrv.CallInterceptor {
	return &primeGuildActivationInterceptor{}
}

type primeGuildActivationInterceptor struct {
	a2asrv.PassthroughCallInterceptor
}

func (*primeGuildActivationInterceptor) Before(ctx context.Context, callCtx *a2asrv.CallContext, _ *a2asrv.Request) (context.Context, any, error) {
	if callCtx == nil {
		return ctx, nil, nil
	}
	for _, ext := range []*a2a.AgentExtension{
		&primeTurnInstructionsExtension,
		&primeManualCompactionExtension,
		&primeContextOccupancyExtension,
	} {
		if primeExtensionRequested(callCtx, ext.URI) {
			callCtx.Extensions().Activate(ext)
		}
	}
	return ctx, nil, nil
}

func primeExtensionRequested(callCtx *a2asrv.CallContext, uri string) bool {
	if callCtx == nil {
		return false
	}
	for _, value := range callCtx.Extensions().RequestedURIs() {
		for requested := range strings.SplitSeq(value, ",") {
			if strings.TrimSpace(requested) == uri {
				return true
			}
		}
	}
	return false
}

func configuredContextWindow() int {
	if n := parsePositiveInt(os.Getenv("GUILD_MODEL_CONTEXT_WINDOW")); n > 0 {
		return n
	}
	return parsePositiveInt(os.Getenv("PRIME_CONTEXT_WINDOW"))
}

func parsePositiveInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func extractTurnInstructions(metadata map[string]any) (string, bool) {
	if len(metadata) == 0 {
		return "", false
	}
	raw, ok := metadata[TurnInstructionsExtensionURI]
	if !ok || raw == nil {
		return "", false
	}
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		return trimmed, trimmed != ""
	case map[string]any:
		if text, ok := v["instructions"].(string); ok {
			trimmed := strings.TrimSpace(text)
			return trimmed, trimmed != ""
		}
		return "", false
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		var obj struct {
			Instructions string `json:"instructions"`
		}
		if err := json.Unmarshal(encoded, &obj); err != nil {
			return "", false
		}
		trimmed := strings.TrimSpace(obj.Instructions)
		return trimmed, trimmed != ""
	}
}

func applyTurnInstructionsText(base, turnInstructions string) string {
	trimmed := strings.TrimSpace(turnInstructions)
	if strings.Contains(base, GuildInstructionsPlaceholder) {
		out := strings.ReplaceAll(base, GuildInstructionsPlaceholder, trimmed)
		if trimmed == "" {
			for strings.Contains(out, "\n\n\n") {
				out = strings.ReplaceAll(out, "\n\n\n", "\n\n")
			}
			out = strings.TrimSpace(out)
		}
		return out
	}
	if trimmed == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return trimmed
	}
	return strings.TrimRight(base, "\n") + "\n\n" + trimmed
}

func extractCompactionCommand(metadata map[string]any) (string, bool) {
	if len(metadata) == 0 {
		return "", false
	}
	raw, ok := metadata[ManualCompactionExtensionURI]
	if !ok || raw == nil {
		return "", false
	}
	switch v := raw.(type) {
	case string:
		cmd := strings.TrimSpace(v)
		return cmd, cmd != ""
	case map[string]any:
		cmd, _ := v["command"].(string)
		cmd = strings.TrimSpace(cmd)
		return cmd, cmd != ""
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		var obj struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(encoded, &obj); err != nil {
			return "", false
		}
		cmd := strings.TrimSpace(obj.Command)
		return cmd, cmd != ""
	}
}

func matchManualCompaction(configuredCommand string, msg *a2a.Message) (matched bool, rejectReason string) {
	if msg == nil {
		return false, ""
	}
	configured := strings.TrimSpace(configuredCommand)
	text := messagePlainText(msg)
	cmd, hasMeta := extractCompactionCommand(msg.Metadata)
	if hasMeta {
		if configured != "" && cmd != configured {
			return true, "unrecognized compaction command"
		}
		if text != "" && text != cmd {
			return true, "message text does not match compaction command"
		}
		return true, ""
	}
	if configured != "" && text == configured {
		return true, ""
	}
	return false, ""
}

func messagePlainText(msg *a2a.Message) string {
	if msg == nil {
		return ""
	}
	var texts []string
	for _, part := range msg.Parts {
		if part != nil {
			if t, ok := part.Content.(a2a.Text); ok {
				texts = append(texts, string(t))
			}
		}
	}
	return strings.TrimSpace(strings.Join(texts, "\n"))
}

type compactionResult struct {
	Compacted    bool   `json:"compacted"`
	BeforeTokens int    `json:"before_tokens,omitempty"`
	AfterTokens  int    `json:"after_tokens,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

func compactionResultMetadata(res compactionResult) map[string]any {
	out := map[string]any{
		"compacted": res.Compacted,
	}
	if res.Compacted {
		out["before_tokens"] = res.BeforeTokens
		out["after_tokens"] = res.AfterTokens
		if res.Summary != "" {
			out["summary"] = res.Summary
		}
	} else if res.Reason != "" {
		out["reason"] = res.Reason
	}
	return out
}

type contextOccupancy struct {
	SessionID      string `json:"session_id"`
	OccupiedTokens int    `json:"occupied_tokens"`
	ContextLimit   int    `json:"context_limit,omitempty"`
	Model          string `json:"model,omitempty"`
}

func contextOccupancyMetadata(occ contextOccupancy) map[string]any {
	out := map[string]any{
		"session_id":      occ.SessionID,
		"occupied_tokens": occ.OccupiedTokens,
	}
	if occ.ContextLimit > 0 {
		out["context_limit"] = occ.ContextLimit
	}
	if occ.Model != "" {
		out["model"] = occ.Model
	}
	return out
}

type primeOccupancyTracker struct {
	mu           sync.RWMutex
	contextLimit int
	defaultModel string
	bySession    map[string]contextOccupancy
}

func newPrimeOccupancyTracker(contextLimit int, defaultModel string) *primeOccupancyTracker {
	return &primeOccupancyTracker{
		contextLimit: max(contextLimit, 0),
		defaultModel: strings.TrimSpace(defaultModel),
		bySession:    make(map[string]contextOccupancy),
	}
}

func (t *primeOccupancyTracker) record(sessionID string, occupiedTokens int, model string) contextOccupancy {
	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = t.defaultModel
	}
	occ := contextOccupancy{
		SessionID:      sessionID,
		OccupiedTokens: max(occupiedTokens, 0),
		ContextLimit:   t.contextLimit,
		Model:          resolvedModel,
	}
	t.mu.Lock()
	t.bySession[sessionID] = occ
	t.mu.Unlock()
	return occ
}

func (t *primeOccupancyTracker) reset(sessionID string, occupiedTokens int, model string) contextOccupancy {
	resolvedModel := strings.TrimSpace(model)
	t.mu.Lock()
	defer t.mu.Unlock()
	if resolvedModel == "" {
		if prev, ok := t.bySession[sessionID]; ok && prev.Model != "" {
			resolvedModel = prev.Model
		} else {
			resolvedModel = t.defaultModel
		}
	}
	occ := contextOccupancy{
		SessionID:      sessionID,
		OccupiedTokens: max(occupiedTokens, 0),
		ContextLimit:   t.contextLimit,
		Model:          resolvedModel,
	}
	t.bySession[sessionID] = occ
	return occ
}

func (t *primeOccupancyTracker) get(sessionID string) (contextOccupancy, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	occ, ok := t.bySession[sessionID]
	return occ, ok
}

var tokenTransitionRegex = regexp.MustCompile(`(?i)(\d[\d,]*)\s*(?:tokens?)?\s*(?:->|→|to)\s*(\d[\d,]*)\s*(?:tokens?)?`)

func parseIntWithCommas(s string) int {
	n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(s), ",", ""))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// evaluatePrimeCompaction inspects prime-agent's response to a forwarded
// manual compaction command and produces the structured confirmation payload.
// It confirms compacted=true only when prime-agent explicitly reports
// compaction succeeded.
func evaluatePrimeCompaction(
	status a2a.TaskState,
	answer string,
	upstreamMeta map[string]any,
	priorOccupied, proxyInput, proxyOutput int,
	streamErr error,
) compactionResult {
	if streamErr != nil {
		return compactionResult{Compacted: false, Reason: streamErr.Error()}
	}
	if upstreamMeta != nil {
		if raw, ok := upstreamMeta[ManualCompactionExtensionURI].(map[string]any); ok {
			encoded, err := json.Marshal(raw)
			if err == nil {
				var parsed compactionResult
				if json.Unmarshal(encoded, &parsed) == nil {
					if !parsed.Compacted && parsed.Reason == "" {
						parsed.Reason = "harness reported compaction was not performed"
					}
					return parsed
				}
			}
		}
	}
	if status != a2a.TaskStateCompleted {
		return compactionResult{Compacted: false, Reason: "compaction task did not complete: " + string(status)}
	}
	trimmed := strings.TrimSpace(answer)
	lower := strings.ToLower(trimmed)

	for _, refusal := range []string{
		"nothing to compact",
		"no messages to compact",
		"no history to compact",
		"no conversation to compact",
		"not enough",
		"too short to compact",
		"already compact",
		"compaction failed",
		"failed to compact",
		"cannot compact",
		"unable to compact",
		"unknown command",
		"unrecognized command",
		"not supported",
	} {
		if strings.Contains(lower, refusal) {
			return compactionResult{Compacted: false, Reason: trimmed}
		}
	}

	beforeTokens := priorOccupied
	if beforeTokens == 0 && proxyInput > 0 {
		beforeTokens = proxyInput
	}
	afterTokens := proxyOutput

	hasTransition := false
	if matches := tokenTransitionRegex.FindStringSubmatch(trimmed); len(matches) == 3 {
		hasTransition = true
		beforeTokens = parseIntWithCommas(matches[1])
		afterTokens = parseIntWithCommas(matches[2])
	}

	confirmed := hasTransition ||
		strings.Contains(lower, "compacted") ||
		strings.Contains(lower, "compaction complete") ||
		strings.Contains(lower, "compaction succeeded") ||
		strings.Contains(lower, "context compacted") ||
		strings.Contains(lower, "session compacted")
	if !confirmed {
		return compactionResult{
			Compacted: false,
			Reason:    "harness response did not confirm compaction",
		}
	}

	return compactionResult{
		Compacted:    true,
		BeforeTokens: beforeTokens,
		AfterTokens:  afterTokens,
		Summary:      boundedText(trimmed),
	}
}

// observeModelUsage proxies an LLM request while recording the completed
// request's token usage on turn across OpenAI Chat Completions, OpenAI
// Responses, and Anthropic Messages (both streaming SSE and non-streaming JSON).
func observeModelUsage(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy, api string, turn *modelTurn) {
	if turn == nil {
		proxy.ServeHTTP(w, r)
		return
	}
	r.Header.Set("Accept-Encoding", "identity")
	observed := *proxy
	var encoding string
	var capture cappedModelCapture
	capture.limit = 512 << 10
	observed.ModifyResponse = func(response *http.Response) error {
		if response.StatusCode == http.StatusOK {
			encoding = response.Header.Get("Content-Encoding")
			response.Body = &prefixedBody{Reader: io.TeeReader(response.Body, &capture), Closer: response.Body}
		}
		return nil
	}
	observed.ServeHTTP(w, r)
	data := capture.Bytes()
	if strings.EqualFold(encoding, "gzip") {
		data = decodeChatCapture(data, capture.limit)
	}
	if in, out, model, ok := extractProviderUsage(api, data); ok {
		turn.recordUsage(in, out, model)
	}
}

func extractProviderUsage(api string, data []byte) (inputTokens, outputTokens int, model string, ok bool) {
	if len(data) == 0 {
		return 0, 0, "", false
	}
	var lastIn, lastOut int
	var lastModel string
	var found bool

	consume := func(payload []byte) {
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			return
		}
		switch api {
		case "openai-completions":
			var chunk struct {
				Model string `json:"model"`
				Usage *struct {
					PromptTokens     int `json:"prompt_tokens"`
					CompletionTokens int `json:"completion_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(payload, &chunk) != nil {
				return
			}
			if chunk.Model != "" {
				lastModel = chunk.Model
			}
			if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
				lastIn = chunk.Usage.PromptTokens
				lastOut = chunk.Usage.CompletionTokens
				found = true
			}
		case "openai-responses":
			var evt struct {
				Type     string `json:"type"`
				Model    string `json:"model"`
				Usage    *struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
				Response *struct {
					Model string `json:"model"`
					Usage *struct {
						InputTokens  int `json:"input_tokens"`
						OutputTokens int `json:"output_tokens"`
					} `json:"usage"`
				} `json:"response"`
			}
			if json.Unmarshal(payload, &evt) != nil {
				return
			}
			if evt.Model != "" {
				lastModel = evt.Model
			}
			if evt.Usage != nil && (evt.Usage.InputTokens > 0 || evt.Usage.OutputTokens > 0) {
				lastIn = evt.Usage.InputTokens
				lastOut = evt.Usage.OutputTokens
				found = true
			}
			if evt.Response != nil {
				if evt.Response.Model != "" {
					lastModel = evt.Response.Model
				}
				if evt.Response.Usage != nil && (evt.Response.Usage.InputTokens > 0 || evt.Response.Usage.OutputTokens > 0) {
					lastIn = evt.Response.Usage.InputTokens
					lastOut = evt.Response.Usage.OutputTokens
					found = true
				}
			}
		case "anthropic-messages":
			var evt struct {
				Type  string `json:"type"`
				Model string `json:"model"`
				Usage *struct {
					InputTokens              int `json:"input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					OutputTokens             int `json:"output_tokens"`
				} `json:"usage"`
				Message *struct {
					Model string `json:"model"`
					Usage *struct {
						InputTokens              int `json:"input_tokens"`
						CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
						CacheReadInputTokens     int `json:"cache_read_input_tokens"`
						OutputTokens             int `json:"output_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(payload, &evt) != nil {
				return
			}
			if evt.Model != "" {
				lastModel = evt.Model
			}
			if evt.Message != nil {
				if evt.Message.Model != "" {
					lastModel = evt.Message.Model
				}
				if evt.Message.Usage != nil {
					in := evt.Message.Usage.InputTokens + evt.Message.Usage.CacheCreationInputTokens + evt.Message.Usage.CacheReadInputTokens
					if in > 0 || evt.Message.Usage.OutputTokens > 0 {
						lastIn = in
						lastOut = evt.Message.Usage.OutputTokens
						found = true
					}
				}
			}
			if evt.Usage != nil {
				in := evt.Usage.InputTokens + evt.Usage.CacheCreationInputTokens + evt.Usage.CacheReadInputTokens
				if in > 0 {
					lastIn = in
					found = true
				}
				if evt.Usage.OutputTokens > 0 {
					lastOut = evt.Usage.OutputTokens
					found = true
				}
			}
		}
	}

	if json.Valid(data) {
		consume(data)
	} else {
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 4096), len(data)+1)
		for scanner.Scan() {
			if frame, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:")); ok {
				consume(bytes.TrimSpace(frame))
			}
		}
	}
	return lastIn, lastOut, lastModel, found
}

// Keep gzip import used cleanly for decodeChatCapture compatibility in tests.
var _ = gzip.NewReader
