package agentloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Pure APEC (Asynchronous Progressive Eviction/Compaction) parameters.
// Designed for hosted LLM APIs with standard KV prefix caching (no Suffix Cache Reuse):
//   - Active turns stay strictly append-only until ~70% of the context window.
//   - Background compaction starts once raw messages behind the protected ~16% verbatim
//     tail reach one chunk span (~12% of the context window, i.e., ~28-32% total).
//   - Each compacted segment becomes an immutable append-only chunk on a stable prefix
//     ([System] + [Chunk 1] + ... + [Chunk K] + [Active Tail]).
//   - At ~70% occupancy, already-compacted chunks are swapped onto the head atomically,
//     dropping raw messages covered by those chunks while keeping the verbatim tail intact.
//   - Over long horizons (days/weeks), when active chunks exceed ~28% of the window,
//     oldest chunks are archived rather than merged to avoid summary-of-summary drift.
const (
	APECTailPercent          = 16 // Protected verbatim recent tail (% of context window)
	APECChunkSpanPercent     = 12 // Target raw tokens per immutable chunk (10-15% of window)
	APECStartPercent         = 30 // Background chunking starts around 30-35% occupancy
	APECSwapPercent          = 70 // Atomic head swap triggers at ~70% occupancy
	APECMaxChunkPrefixPct    = 28 // Archive oldest chunks when active chunks exceed 28% of window
	APECMaxTailTokens        = 32_000
	APECMinChunkRawTokens    = 2_000
	APECChunkMessagePrefix   = "[APEC Chunk "
	APECArchiveNoticePrefix  = "[APEC Archive: "
)

// APECChunk is one immutable, append-only compacted summary covering a contiguous
// span of raw thread messages.
type APECChunk struct {
	ID            string `json:"id,omitempty"`
	Index         int    `json:"chunk_index"`
	Generation    int64  `json:"generation,omitempty"`
	StartSeq      int64  `json:"start_seq"`
	EndSeq        int64  `json:"end_seq"`
	CoveredMsgs   int    `json:"covered_msgs,omitempty"` // Message count in the raw slice covered up to EndSeq
	Summary       string `json:"summary"`
	RawTokens     int64  `json:"raw_tokens"`
	SummaryTokens int64  `json:"summary_tokens"`
	Model         string `json:"model,omitempty"`
	Archived      bool   `json:"archived,omitempty"`
}

// APECPlan describes the next raw message span eligible for background chunk compaction.
type APECPlan struct {
	StartIdx  int
	EndIdx    int
	RawTokens int64
}

// APECTailBudgetTokens returns the protected verbatim recent tail budget (~16% of W).
func APECTailBudgetTokens(contextLimit int64) int64 {
	if contextLimit <= 0 {
		return APECMaxTailTokens
	}
	budget := contextLimit * APECTailPercent / 100
	if budget > APECMaxTailTokens {
		budget = APECMaxTailTokens
	}
	if budget < 512 {
		budget = min(512, contextLimit/4)
	}
	return budget
}

// APECChunkSpanTokens returns the target raw token span per immutable chunk (~12% of W).
func APECChunkSpanTokens(contextLimit int64) int64 {
	if contextLimit <= 0 {
		return 24_000
	}
	span := contextLimit * APECChunkSpanPercent / 100
	if span < APECMinChunkRawTokens && contextLimit >= APECMinChunkRawTokens*4 {
		span = APECMinChunkRawTokens
	}
	if span < 256 {
		span = max(128, contextLimit/8)
	}
	return span
}

// ShouldStartAPECBackground reports whether the active thread has grown enough
// (~30%+) to start or continue background progressive chunk compaction.
func ShouldStartAPECBackground(occupancy ContextOccupancy, messages []ModelMessage) bool {
	if occupancy.ContextLimit <= 0 {
		return false
	}
	tokens := max(occupancy.Tokens, EstimateHistoryTokens(messages))
	return tokens >= occupancy.ContextLimit*APECStartPercent/100
}

// ShouldSwapAPECHead reports whether the active thread has reached ~70% of the
// context window and should perform an atomic head swap onto its ready chunks.
func ShouldSwapAPECHead(occupancy ContextOccupancy, messages []ModelMessage) bool {
	if occupancy.ContextLimit <= 0 {
		return false
	}
	tokens := max(occupancy.Tokens, EstimateHistoryTokens(messages))
	return tokens >= occupancy.ContextLimit*APECSwapPercent/100
}

// IsAPECChunkMessage reports whether msg is a synthetic immutable APEC chunk
// or archive-index message on the stable prefix.
func IsAPECChunkMessage(m ModelMessage) bool {
	return m.Role == "user" && (strings.HasPrefix(m.Text, APECChunkMessagePrefix) || strings.HasPrefix(m.Text, APECArchiveNoticePrefix))
}

// StripAPECPrefix returns the non-APEC raw tail portion of messages.
func StripAPECPrefix(messages []ModelMessage) []ModelMessage {
	i := 0
	for i < len(messages) {
		if IsAPECChunkMessage(messages[i]) {
			i++
			// Skip paired assistant ack immediately following a chunk block.
			if i < len(messages) && messages[i].Role == "assistant" && messages[i].Text == apecChunkAck {
				i++
			}
			continue
		}
		break
	}
	return messages[i:]
}

const apecChunkAck = "Acknowledged compacted thread chunk."

// PlanAPECChunk selects the oldest uncovered safe message span in rawTail
// (starting at coveredCount) that sits strictly behind the protected 16% verbatim
// tail and meets the chunk span target (~12% of contextLimit).
// Returns (plan, true) when a chunk should be generated in the background.
func PlanAPECChunk(rawTail []ModelMessage, coveredCount int, contextLimit int64) (APECPlan, bool) {
	if contextLimit <= 0 || coveredCount < 0 || coveredCount >= len(rawTail) {
		return APECPlan{}, false
	}
	tailBudget := APECTailBudgetTokens(contextLimit)
	chunkTarget := APECChunkSpanTokens(contextLimit)

	// Find the earliest safe cut that still leaves at least tailBudget tokens protected
	// at the end of rawTail.
	totalRemaining := EstimateHistoryTokens(rawTail[coveredCount:])
	if totalRemaining < tailBudget+chunkTarget {
		return APECPlan{}, false
	}

	var accumulated int64
	bestCut := -1
	var bestTokens int64

	for i := coveredCount; i < len(rawTail); i++ {
		if i > coveredCount && isSafeCompactionCut(rawTail, i) {
			remainingAfter := EstimateHistoryTokens(rawTail[i:])
			if remainingAfter < tailBudget {
				break
			}
			if accumulated >= chunkTarget {
				bestCut = i
				bestTokens = accumulated
				break
			}
		}
		accumulated += estimateMessageTokens(rawTail[i])
	}
	if bestCut <= coveredCount {
		return APECPlan{}, false
	}
	return APECPlan{
		StartIdx:  coveredCount,
		EndIdx:    bestCut,
		RawTokens: bestTokens,
	}, true
}

// SelectChunksToArchive returns the number of oldest active chunks to archive
// so that the active chunk prefix stays within APECMaxChunkPrefixPct (~28%) of
// contextLimit. Chunks are archived rather than merged to preserve fidelity and
// avoid repeated prefix-cache invalidation.
func SelectChunksToArchive(activeChunks []APECChunk, contextLimit int64) int {
	if contextLimit <= 0 || len(activeChunks) <= 1 {
		return 0
	}
	maxChunkBudget := contextLimit * APECMaxChunkPrefixPct / 100
	var total int64
	for _, c := range activeChunks {
		t := c.SummaryTokens
		if t <= 0 {
			t = estimateTextTokens(c.Summary) + 32
		}
		total += t
	}
	if total <= maxChunkBudget {
		return 0
	}
	// Archive oldest chunks in a batch down to ~60% of maxChunkBudget so the
	// prefix cache resets infrequently (days/weeks apart, not every single chunk).
	targetBudget := maxChunkBudget * 60 / 100
	archiveCount := 0
	for archiveCount < len(activeChunks)-1 && total > targetBudget {
		c := activeChunks[archiveCount]
		t := c.SummaryTokens
		if t <= 0 {
			t = estimateTextTokens(c.Summary) + 32
		}
		total -= t
		archiveCount++
	}
	return archiveCount
}

// FormatAPECChunkMessage renders one immutable APEC chunk into a deterministic,
// byte-stable message suitable for the stable KV-cached prefix.
func FormatAPECChunkMessage(chunk APECChunk) ModelMessage {
	var header string
	if chunk.StartSeq > 0 && chunk.EndSeq > 0 {
		header = fmt.Sprintf("%s#%d | seq %d-%d]\n", APECChunkMessagePrefix, chunk.Index, chunk.StartSeq, chunk.EndSeq)
	} else {
		header = fmt.Sprintf("%s#%d]\n", APECChunkMessagePrefix, chunk.Index)
	}
	return ModelMessage{
		Role: "user",
		Text: header + strings.TrimSpace(chunk.Summary),
	}
}

// AssembleAPECMessages builds the prompt history:
//
//	[optional archive pointer] + [Immutable Chunks 1..K] + [Active Verbatim Tail]
//
// Existing chunks 1..K are never rewritten when Chunk K+1 is appended, keeping
// [System + Chunks 1..K] byte-for-byte identical for hosted API KV prefix caching.
func AssembleAPECMessages(activeChunks []APECChunk, archivedCount int, tail []ModelMessage) []ModelMessage {
	out := make([]ModelMessage, 0, len(activeChunks)*2+len(tail)+2)
	if archivedCount > 0 {
		out = append(out,
			ModelMessage{
				Role: "user",
				Text: fmt.Sprintf("%s%d earlier compacted chunks have been archived to thread history. Use thread_search or thread_history if you need exact details from earlier turns.]", APECArchiveNoticePrefix, archivedCount),
			},
			ModelMessage{Role: "assistant", Text: apecChunkAck},
		)
	}
	for _, chunk := range activeChunks {
		if chunk.Archived || strings.TrimSpace(chunk.Summary) == "" {
			continue
		}
		out = append(out,
			FormatAPECChunkMessage(chunk),
			ModelMessage{Role: "assistant", Text: apecChunkAck},
		)
	}
	out = append(out, tail...)
	return out
}

const apecChunkInstruction = `Produce a concise, high-signal immutable checkpoint summary of ONLY the conversation segment above.
Preserve exact load-bearing details so later turns never lose fidelity:
- Decisions made, active goals, and user constraints
- Exact file paths, command flags, URLs, checkpoint/artifact IDs, and numerical results
- Errors encountered, root causes, and unresolved open questions
- Explicit evidence pointers (speaker names, tool names, or artifact paths) for recall via thread_search
Do not repeat earlier chunks and do not add conversational filler. Output only the structured summary.`

// APECChunkRequest carries the inputs to summarize one immutable APEC chunk.
type APECChunkRequest struct {
	ChunkIndex int
	StartSeq   int64
	EndSeq     int64
	Segment    []ModelMessage
	Step       LLMStepRequest
}

// SummarizeAPECChunk summarizes a single raw message segment into an immutable
// APECChunk. Runs off the critical path in a background Restate workflow.
func SummarizeAPECChunk(ctx context.Context, req APECChunkRequest, summarize ModelStep) (APECChunk, Usage, error) {
	if len(req.Segment) == 0 || summarize == nil {
		return APECChunk{}, Usage{}, &PermanentError{errors.New("apec chunk summarization requires a non-empty segment and summarizer")}
	}
	rawTokens := EstimateHistoryTokens(req.Segment)
	pruned := PruneLargeToolResults(req.Segment, maxPrunedToolResultBytes)

	msgs := make([]ModelMessage, 0, len(pruned)+2)
	msgs = append(msgs, ModelMessage{
		Role: "system",
		Text: "You are a precise conversation checkpoint summarizer producing immutable indexed memory chunks for a long-running AI agent.",
	})
	msgs = append(msgs, pruned...)
	msgs = append(msgs, ModelMessage{
		Role: "user",
		Text: apecChunkInstruction,
	})

	step := req.Step
	step.Tools = nil
	step.Messages = msgs

	resp, err := summarize(ctx, step)
	if err != nil {
		return APECChunk{}, Usage{}, err
	}
	if resp.Interrupted {
		return APECChunk{}, resp.Usage, context.Canceled
	}
	if resp.Truncated {
		return APECChunk{}, resp.Usage, &PermanentError{ErrTruncatedCompactionSummary}
	}
	summary := strings.TrimSpace(resp.Text)
	if summary == "" {
		return APECChunk{}, resp.Usage, &PermanentError{ErrEmptyCompactionSummary}
	}
	model := resp.Model
	if model == "" {
		model = req.Step.Model
	}
	chunk := APECChunk{
		Index:         req.ChunkIndex,
		StartSeq:      req.StartSeq,
		EndSeq:        req.EndSeq,
		CoveredMsgs:   len(req.Segment),
		Summary:       summary,
		RawTokens:     rawTokens,
		SummaryTokens: estimateTextTokens(summary) + 32,
		Model:         model,
	}
	return chunk, resp.Usage, nil
}
