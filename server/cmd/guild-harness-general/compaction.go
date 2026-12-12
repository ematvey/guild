package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"guild.dev/server/pkg/harnesspb"
)

const (
	// maxToolResultHistoryBytes caps any tool output (MCP, sandbox, or built-in)
	// before it is appended to conversation history so a single huge response
	// cannot blow out the context window or bloat session.json.
	maxToolResultHistoryBytes = 64 * 1024

	// maxCompactionEntryBytes bounds each individual message/tool result rendered
	// into a compaction summarization transcript chunk.
	maxCompactionEntryBytes = 8 * 1024

	// maxKeepRecentTokens caps verbatim recent-tail preservation during compaction.
	maxKeepRecentTokens = 20_000
)

// truncateUTF8Bytes returns s truncated to at most maxBytes at a valid UTF-8
// rune boundary, along with a boolean reporting whether truncation occurred.
func truncateUTF8Bytes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// boundToolResultForHistory ensures any tool response appended to history fits
// within maxToolResultHistoryBytes on a valid UTF-8 boundary with a clear
// omission notice.
func boundToolResultForHistory(content string) string {
	if len(content) <= maxToolResultHistoryBytes {
		return content
	}
	const noticeReserve = 96
	keepBytes := maxToolResultHistoryBytes - noticeReserve
	if keepBytes < 1024 {
		keepBytes = maxToolResultHistoryBytes / 2
	}
	prefix, _ := truncateUTF8Bytes(content, keepBytes)
	omitted := len(content) - len(prefix)
	return fmt.Sprintf("%s\n...[tool output truncated: omitted %d bytes of %d total bytes]", prefix, omitted, len(content))
}

func estimateTextTokens(text string) int32 {
	if text == "" {
		return 0
	}
	tokens := (len(text) + 3) / 4
	if tokens < 1 {
		tokens = 1
	}
	return int32(tokens)
}

func estimateMessageTokens(m ChatMessage) int32 {
	totalChars := len(m.Text) + 16
	for _, p := range m.Parts {
		totalChars += len(p.Text) + 64
	}
	for _, tc := range m.ToolCalls {
		totalChars += len(tc.Function.Name) + len(tc.Function.Arguments) + 24
	}
	tokens := totalChars / 4
	if tokens < 1 {
		tokens = 1
	}
	return int32(tokens)
}

func estimateHistoryTokens(msgs []ChatMessage) int32 {
	if len(msgs) == 0 {
		return 0
	}
	var total int32
	for _, m := range msgs {
		total += estimateMessageTokens(m)
	}
	if total < 1 {
		total = 1
	}
	return total
}

// autoCompactionReserveTokens returns the headroom reserved below contextLimit
// before proactive auto-compaction triggers. Always keeps threshold >= contextLimit/2.
func autoCompactionReserveTokens(contextLimit int32) int32 {
	if contextLimit <= 0 {
		return 16384
	}
	var reserve int32
	if contextLimit < 32768 {
		reserve = contextLimit * 20 / 100
		if reserve < 128 {
			reserve = 128
		}
	} else {
		reserve = contextLimit * 15 / 100
		if reserve < 16384 {
			reserve = 16384
		}
	}
	maxReserve := contextLimit / 2
	if maxReserve > 0 && reserve > maxReserve {
		reserve = maxReserve
	}
	return reserve
}

// keepRecentTokenBudget returns the maximum token budget kept verbatim as the
// recent conversation tail after compaction.
func keepRecentTokenBudget(contextLimit int32) int32 {
	if contextLimit <= 0 {
		return maxKeepRecentTokens
	}
	budget := contextLimit / 5
	if budget > maxKeepRecentTokens {
		budget = maxKeepRecentTokens
	}
	return budget
}

// summarizationChunkTokenBudget returns the per-call input token budget for
// chunked compaction summarization so compaction itself never overflows.
func summarizationChunkTokenBudget(contextLimit int32) int32 {
	if contextLimit <= 0 {
		return 16000
	}
	chunk := contextLimit * 55 / 100
	if contextLimit < 4000 {
		if chunk < 200 {
			chunk = 200
		}
		return chunk
	}
	if chunk < 2000 {
		chunk = 2000
	}
	return chunk
}

// isContextOverflowError reports whether err represents a provider context-length
// or prompt-too-long overflow error that can be recovered via compaction + retry.
func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	var statusCode int
	var code string
	var msg string
	var llmErr *LLMError
	if errors.As(err, &llmErr) {
		statusCode = llmErr.StatusCode
		code = strings.ToLower(strings.TrimSpace(llmErr.Code))
		msg = strings.ToLower(strings.TrimSpace(llmErr.Message))
	}
	combined := strings.ToLower(err.Error()) + " " + code + " " + msg
	for _, needle := range []string{
		"context_length_exceeded",
		"context_window_exceeded",
		"maximum context length",
		"prompt is too long",
		"input is too long",
		"too many tokens",
		"exceeds the context window",
		"exceeds context window",
		"context window",
		"max_tokens_exceeded",
		"token limit",
		"maximum token",
		"request too large",
		"payload too large",
	} {
		if strings.Contains(combined, needle) {
			return true
		}
	}
	if statusCode == 413 && (strings.Contains(combined, "token") || strings.Contains(combined, "length") || strings.Contains(combined, "size") || strings.Contains(combined, "large")) {
		return true
	}
	return false
}

// isSafeCompactionCut reports whether index cutIdx in msgs is a valid boundary
// between prefix (msgs[:cutIdx]) and kept tail (msgs[cutIdx:]).
// A cut is safe only at a user message boundary where the immediately preceding
// message does not leave dangling tool_calls without matching tool results.
func isSafeCompactionCut(msgs []ChatMessage, cutIdx int) bool {
	if cutIdx <= 0 || cutIdx >= len(msgs) {
		return false
	}
	if msgs[cutIdx].Role != "user" {
		return false
	}
	if len(msgs[cutIdx-1].ToolCalls) > 0 {
		return false
	}
	return true
}

// splitHistoryForCompaction splits msgs into (prefixToSummarize, keptTail) while
// preserving up to keepBudget tokens of the most recent messages at a safe user
// boundary (never splitting an assistant(tool_calls) message from its tool results).
//
// When preserveActiveTurn is true (in-turn auto/overflow compaction), the active
// user request is preserved so the assistant still answers what was asked.
// When preserveActiveTurn is false (manual /compact) and no safe cut leaves a
// non-empty prefix, all messages are summarized so manual compaction always makes
// progress on short conversations.
func splitHistoryForCompaction(
	msgs []ChatMessage,
	keepBudget int32,
	preserveActiveTurn bool,
	aggressive bool,
) (prefix []ChatMessage, tail []ChatMessage) {
	if len(msgs) == 0 {
		return nil, nil
	}

	var safeCuts []int
	for i := 1; i < len(msgs); i++ {
		if isSafeCompactionCut(msgs, i) {
			safeCuts = append(safeCuts, i)
		}
	}

	if aggressive {
		// On context overflow, keep only the latest safe user turn if one exists
		// and fits reasonably; otherwise summarize everything and keep a synthetic
		// continuation prompt (or the bare final user message).
		if len(safeCuts) > 0 {
			lastCut := safeCuts[len(safeCuts)-1]
			tailTokens := estimateHistoryTokens(msgs[lastCut:])
			if !preserveActiveTurn || tailTokens <= keepBudget || (len(msgs)-lastCut == 1 && msgs[lastCut].Role == "user") {
				return append([]ChatMessage(nil), msgs[:lastCut]...), append([]ChatMessage(nil), msgs[lastCut:]...)
			}
		}
		if preserveActiveTurn {
			if len(msgs) > 1 && msgs[len(msgs)-1].Role == "user" && len(msgs[len(msgs)-2].ToolCalls) == 0 {
				return append([]ChatMessage(nil), msgs[:len(msgs)-1]...), append([]ChatMessage(nil), msgs[len(msgs)-1:]...)
			}
			// Single massive turn mid-tool-loop: summarize all messages and provide
			// a clean continuation user turn so the assistant completes the task.
			return append([]ChatMessage(nil), msgs...), []ChatMessage{{
				Role: "user",
				Text: "Continue fulfilling my latest request using the compacted conversation summary above.",
			}}
		}
		return append([]ChatMessage(nil), msgs...), nil
	}

	// Normal (non-aggressive) split: pick the earliest safe cut whose tail fits within keepBudget.
	if len(safeCuts) > 0 && keepBudget > 0 {
		chosenCut := -1
		for _, cut := range safeCuts {
			if estimateHistoryTokens(msgs[cut:]) <= keepBudget {
				chosenCut = cut
				break
			}
		}
		if chosenCut > 0 {
			return append([]ChatMessage(nil), msgs[:chosenCut]...), append([]ChatMessage(nil), msgs[chosenCut:]...)
		}
		// Even the last single turn exceeds keepBudget; still cut at the latest safe
		// user boundary so all earlier turns get summarized and the active/latest turn stays intact.
		lastCut := safeCuts[len(safeCuts)-1]
		return append([]ChatMessage(nil), msgs[:lastCut]...), append([]ChatMessage(nil), msgs[lastCut:]...)
	}

	if preserveActiveTurn {
		// Only one user turn in history (no safe cut > 0): if the final message is a
		// user prompt with prior context, keep it; otherwise summarize everything and
		// append a clean continuation prompt.
		if len(msgs) > 1 && msgs[len(msgs)-1].Role == "user" && len(msgs[len(msgs)-2].ToolCalls) == 0 {
			return append([]ChatMessage(nil), msgs[:len(msgs)-1]...), append([]ChatMessage(nil), msgs[len(msgs)-1:]...)
		}
		return append([]ChatMessage(nil), msgs...), []ChatMessage{{
			Role: "user",
			Text: "Continue fulfilling my latest request using the compacted conversation summary above.",
		}}
	}

	// Manual /compact on a short (e.g. 1-turn) conversation: summarize all messages.
	return append([]ChatMessage(nil), msgs...), nil
}

func renderMessageForCompaction(m ChatMessage) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s", strings.ToUpper(m.Role))
	if m.Name != "" {
		fmt.Fprintf(&b, " (%s)", m.Name)
	}
	b.WriteByte('\n')
	if m.Text != "" {
		txt := m.Text
		if truncated, did := truncateUTF8Bytes(txt, maxCompactionEntryBytes); did {
			txt = fmt.Sprintf("%s\n...[truncated %d bytes for compaction]", truncated, len(txt)-len(truncated))
		}
		b.WriteString(txt)
		b.WriteByte('\n')
	}
	for _, p := range m.Parts {
		if p.Type == "text" && p.Text != "" {
			txt := p.Text
			if truncated, did := truncateUTF8Bytes(txt, maxCompactionEntryBytes); did {
				txt = fmt.Sprintf("%s\n...[truncated %d bytes for compaction]", truncated, len(txt)-len(truncated))
			}
			b.WriteString(txt)
			b.WriteByte('\n')
		} else if p.Type == "image_url" {
			b.WriteString("[image attachment]\n")
		}
	}
	for _, tc := range m.ToolCalls {
		args := tc.Function.Arguments
		if truncated, did := truncateUTF8Bytes(args, maxCompactionEntryBytes/2); did {
			args = truncated + "...[truncated]"
		}
		fmt.Fprintf(&b, "[tool_call %s(%s)]\n", tc.Function.Name, args)
	}
	b.WriteByte('\n')
	return b.String()
}

func renderTranscriptForCompaction(msgs []ChatMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(renderMessageForCompaction(m))
	}
	return b.String()
}

// buildCompactionChunks splits rendered transcript entries into chunks whose
// estimated token counts each stay <= maxChunkTokens.
func buildCompactionChunks(msgs []ChatMessage, maxChunkTokens int32) []string {
	if maxChunkTokens <= 0 {
		maxChunkTokens = 2000
	}
	maxEntryBytes := int(maxChunkTokens) * 4
	if maxEntryBytes < 512 {
		maxEntryBytes = 512
	}

	var chunks []string
	var cur strings.Builder
	var curTokens int32

	for _, m := range msgs {
		entry := renderMessageForCompaction(m)
		if truncated, did := truncateUTF8Bytes(entry, maxEntryBytes); did {
			entry = truncated + "\n...[entry truncated to fit compaction chunk]\n\n"
		}
		entryTokens := estimateTextTokens(entry)
		if cur.Len() > 0 && curTokens+entryTokens > maxChunkTokens {
			chunks = append(chunks, cur.String())
			cur.Reset()
			curTokens = 0
		}
		cur.WriteString(entry)
		curTokens += entryTokens
	}
	if cur.Len() > 0 {
		chunks = append(chunks, cur.String())
	}
	return chunks
}

type compactionOutcome struct {
	CompactedHistory []ChatMessage
	Summary          string
	TokensBefore     int32
	TokensAfter      int32
	ModelName        string
}

func (s *HarnessServer) compactHistory(
	ctx context.Context,
	turn *turnExecution,
	sess *PersistedSession,
	history []ChatMessage,
	tokensBefore int32,
	contextLimit int32,
	instructions string,
	preserveActiveTurn bool,
	aggressive bool,
	traceHeaders map[string]string,
) (*compactionOutcome, error) {
	if len(history) == 0 {
		return nil, errors.New("no conversation history to compact")
	}
	if tokensBefore <= 0 {
		tokensBefore = estimateHistoryTokens(history)
	}

	keepBudget := keepRecentTokenBudget(contextLimit)
	if aggressive {
		// On overflow, tighten tail budget so compaction frees substantial headroom.
		if keepBudget > contextLimit/6 && contextLimit > 0 {
			keepBudget = contextLimit / 6
		}
	}
	prefix, tail := splitHistoryForCompaction(history, keepBudget, preserveActiveTurn, aggressive)
	if len(prefix) == 0 {
		return nil, errors.New("nothing to summarize in conversation history")
	}

	var sysPrompt strings.Builder
	sysPrompt.WriteString("You are compacting a conversation history so the assistant can continue seamlessly with minimal token usage. ")
	sysPrompt.WriteString("Produce a concise, faithful summary preserving key facts, decisions, tool outputs, file paths, identifiers, constraints, and pending work.")
	if extra := strings.TrimSpace(instructions); extra != "" {
		sysPrompt.WriteString("\n\nAdditional focus instructions:\n")
		sysPrompt.WriteString(extra)
	}

	maxChunkTokens := summarizationChunkTokenBudget(contextLimit)
	chunks := buildCompactionChunks(prefix, maxChunkTokens)
	if len(chunks) == 0 {
		return nil, errors.New("empty compaction transcript")
	}

	var rollingSummary string
	modelName := sess.ModelRoute
	var lastCompletionTokens int64

	for idx, chunk := range chunks {
		var userPrompt string
		if idx == 0 {
			userPrompt = "Summarize the following conversation history:\n\n" + chunk
		} else {
			// Cap carried summary so rolling summary + next chunk stays within budget.
			prior := rollingSummary
			maxPriorBytes := int(maxChunkTokens)
			if maxPriorBytes < 512 {
				maxPriorBytes = 512
			}
			if truncated, did := truncateUTF8Bytes(prior, maxPriorBytes); did {
				prior = truncated + "...[truncated]"
			}
			userPrompt = fmt.Sprintf(
				"Update and refine the running conversation summary with the next segment (%d/%d).\n\n"+
					"## Existing Summary\n%s\n\n## Next Conversation Segment\n%s",
				idx+1, len(chunks), prior, chunk,
			)
		}

		compactMsgs := []ChatMessage{
			{Role: "system", Text: sysPrompt.String()},
			{Role: "user", Text: userPrompt},
		}
		resp, err := s.llm.StreamChatCompletion(
			ctx,
			sess.GatewayBaseURL,
			sess.ModelRoute,
			compactMsgs,
			nil,
			traceHeaders,
			LLMStreamCallbacks{},
		)
		if err != nil {
			return nil, err
		}
		if resp.Model != "" {
			modelName = resp.Model
		}
		if resp.Usage != nil {
			lastCompletionTokens = resp.Usage.CompletionTokens
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{
					InputTokens:     resp.Usage.PromptTokens,
					OutputTokens:    resp.Usage.CompletionTokens,
					CachedTokens:    resp.Usage.CachedTokens,
					ReasoningTokens: resp.Usage.ReasoningTokens,
					Model:           modelName,
				},
			}})
		}
		if isTruncatedFinishReason(resp.FinishReason) {
			return nil, errTruncatedCompactionSummary
		}
		partSummary := strings.TrimSpace(resp.Text)
		if partSummary == "" {
			return nil, errEmptyCompactionSummary
		}
		rollingSummary = partSummary
	}

	compacted := make([]ChatMessage, 0, 2+len(tail))
	compacted = append(compacted,
		ChatMessage{
			Role: "user",
			Text: "[Compacted Conversation Summary]\n" + rollingSummary,
		},
		ChatMessage{
			Role: "assistant",
			Text: "Understood. I have the compacted conversation context and am ready to continue.",
		},
	)
	compacted = append(compacted, tail...)

	tokensAfter := estimateHistoryTokens(compacted)
	if len(tail) == 0 && lastCompletionTokens > 0 && int32(lastCompletionTokens) < tokensBefore {
		tokensAfter = int32(lastCompletionTokens)
	}

	return &compactionOutcome{
		CompactedHistory: compacted,
		Summary:          rollingSummary,
		TokensBefore:     tokensBefore,
		TokensAfter:      tokensAfter,
		ModelName:        modelName,
	}, nil
}

var (
	errEmptyCompactionSummary     = errors.New("compaction model returned empty summary")
	errTruncatedCompactionSummary = errors.New("compaction model truncated summary at output token limit")
)

func isTruncatedFinishReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens":
		return true
	default:
		return false
	}
}

func (s *HarnessServer) runInTurnCompaction(
	ctx context.Context,
	turn *turnExecution,
	sess *PersistedSession,
	history []ChatMessage,
	tokensBefore int32,
	contextLimit int32,
	aggressive bool,
	traceHeaders map[string]string,
) ([]ChatMessage, int32, bool) {
	detail := "Compacting conversation context automatically"
	if aggressive {
		detail = "Recovering from context overflow by compacting conversation history"
	}
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_COMPACTING,
			Detail: detail,
		},
	}})

	res, err := s.compactHistory(ctx, turn, sess, history, tokensBefore, contextLimit, "", true, aggressive, traceHeaders)
	if err != nil {
		s.logger.Warn("in-turn auto-compaction failed", "aggressive", aggressive, "err", err)
		return history, tokensBefore, false
	}

	if err := s.commitHistory(res.CompactedHistory, res.TokensAfter, true); err != nil {
		s.logger.Warn("in-turn auto-compaction session persist failed", "aggressive", aggressive, "err", err)
		return history, tokensBefore, false
	}
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ContextOccupancy{
		ContextOccupancy: &harnesspb.ContextOccupancy{
			SessionId:      sess.SessionID,
			OccupiedTokens: res.TokensAfter,
			ContextLimit:   contextLimit,
			Model:          res.ModelName,
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CompactionCompleted{
		CompactionCompleted: &harnesspb.CompactionCompleted{
			Compacted:    true,
			Summary:      res.Summary,
			TokensBefore: res.TokensBefore,
			TokensAfter:  res.TokensAfter,
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
			Detail: "Continuing turn after compaction",
		},
	}})
	return res.CompactedHistory, res.TokensAfter, true
}
