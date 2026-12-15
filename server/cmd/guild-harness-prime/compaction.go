package main

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"guild.dev/server/pkg/harnesspb"
)

const (
	// DefaultCompactionCommand is the verified headless compaction command
	// supported by prime-agent.
	DefaultCompactionCommand = "/compact"

	// manualCompactionMetadataKey matches prime-agent's optional structured
	// compaction confirmation metadata key if emitted over A2A.
	manualCompactionMetadataKey = "https://guild.dev/extensions/manual-compaction/v1"

	maxCompactionSummaryChars = 4096
)

type compactionResult struct {
	Compacted    bool   `json:"compacted"`
	BeforeTokens int    `json:"before_tokens,omitempty"`
	AfterTokens  int    `json:"after_tokens,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

func clampInt32(n int) int32 {
	if n <= 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

func (r compactionResult) toProto() *harnesspb.CompactionCompleted {
	return &harnesspb.CompactionCompleted{
		Compacted:    r.Compacted,
		Summary:      r.Summary,
		TokensBefore: clampInt32(r.BeforeTokens),
		TokensAfter:  clampInt32(r.AfterTokens),
		Reason:       r.Reason,
	}
}

var tokenTransitionRegex = regexp.MustCompile(`(?i)(\d[\d,]*)\s*(?:tokens?)?\s*(?:->|→|to)\s*(\d[\d,]*)\s*(?:tokens?)?`)

func parseIntWithCommas(s string) int {
	n, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(s), ",", ""), 10, 32)
	if err != nil || n < 0 {
		return 0
	}
	return int(n)
}

func boundedSummary(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxCompactionSummaryChars {
		return s
	}
	return s[:maxCompactionSummaryChars]
}

// evaluatePrimeCompaction inspects prime-agent's response to a forwarded
// manual compaction command and returns Compacted=true ONLY when prime-agent
// explicitly confirms compaction succeeded.
func evaluatePrimeCompaction(
	state string,
	answer string,
	upstreamMeta map[string]any,
	priorOccupied, proxyInput, proxyOutput int,
	streamErr error,
) compactionResult {
	if streamErr != nil {
		return compactionResult{Compacted: false, Reason: streamErr.Error()}
	}
	if upstreamMeta != nil {
		if raw, ok := upstreamMeta[manualCompactionMetadataKey].(map[string]any); ok {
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
	if state != "TASK_STATE_COMPLETED" {
		return compactionResult{Compacted: false, Reason: "compaction task did not complete: " + state}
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
		Summary:      boundedSummary(trimmed),
	}
}

// occupancyTracker retains the last single-request context occupancy per
// session so compaction and ConfigureSession updates report accurate values.
type occupancyTracker struct {
	mu           sync.RWMutex
	contextLimit int32
	defaultModel string
	bySession    map[string]*harnesspb.ContextOccupancy
}

func newOccupancyTracker() *occupancyTracker {
	return &occupancyTracker{
		bySession: make(map[string]*harnesspb.ContextOccupancy),
	}
}

func (t *occupancyTracker) configure(contextLimit int32, defaultModel string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if contextLimit >= 0 {
		t.contextLimit = contextLimit
	}
	if m := strings.TrimSpace(defaultModel); m != "" {
		t.defaultModel = m
	}
}

func (t *occupancyTracker) contextLimitTokens() int32 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.contextLimit
}

func (t *occupancyTracker) record(sessionID string, occupied int32, model string) *harnesspb.ContextOccupancy {
	t.mu.Lock()
	defer t.mu.Unlock()
	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		if prev, ok := t.bySession[sessionID]; ok && prev.Model != "" {
			resolvedModel = prev.Model
		} else {
			resolvedModel = t.defaultModel
		}
	}
	occ := &harnesspb.ContextOccupancy{
		SessionId:      sessionID,
		OccupiedTokens: max(occupied, 0),
		ContextLimit:   t.contextLimit,
		Model:          resolvedModel,
	}
	t.bySession[sessionID] = occ
	return &harnesspb.ContextOccupancy{
		SessionId:      occ.SessionId,
		OccupiedTokens: occ.OccupiedTokens,
		ContextLimit:   occ.ContextLimit,
		Model:          occ.Model,
	}
}

func (t *occupancyTracker) get(sessionID string) (*harnesspb.ContextOccupancy, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	occ, ok := t.bySession[sessionID]
	if !ok || occ == nil {
		return nil, false
	}
	return &harnesspb.ContextOccupancy{
		SessionId:      occ.SessionId,
		OccupiedTokens: occ.OccupiedTokens,
		ContextLimit:   occ.ContextLimit,
		Model:          occ.Model,
	}, true
}
