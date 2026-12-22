package agentloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// maxToolResultHistoryBytes caps any tool output (MCP, sandbox, or built-in)
	// before it is appended to conversation history so a single huge response
	// cannot consume the model window or inflate the working state.
	maxToolResultHistoryBytes = 64 * 1024

	// maxKeepRecentTokens caps verbatim recent-tail preservation during compaction.
	maxKeepRecentTokens = 20_000

	// Default pre-compaction pruning bounds for large tool results.
	maxPrunedToolResultBytes = 8 * 1024
	prunedToolResultHead     = 4 * 1024
	prunedToolResultTail     = 1024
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

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

// BoundToolResultForHistory ensures any tool response appended to history fits
// within maxToolResultHistoryBytes on a valid UTF-8 boundary with a clear
// omission notice.
func BoundToolResultForHistory(content string) string {
	return BoundToolResultWithFile(content, "")
}

// BoundToolResultWithFile bounds tool output to maxToolResultHistoryBytes on a
// valid UTF-8 boundary. When workspacePath is set, the truncation notice points
// the model at the full output file in the sandbox workspace so it can inspect
// the omitted bytes with exec and standard shell tools.
func BoundToolResultWithFile(content, workspacePath string) string {
	return boundToolResultHeadTail(content, maxToolResultHistoryBytes, workspacePath)
}

func toolOutputTruncationNotice(omitted, total int, workspacePath string) string {
	if workspacePath != "" {
		return fmt.Sprintf("\n...[tool output truncated: omitted %d bytes of %d total bytes; full output saved to %s; inspect it with exec (for example grep, sed, head, tail)]\n", omitted, total, workspacePath)
	}
	return fmt.Sprintf("\n...[tool output truncated: omitted %d bytes of %d total bytes]\n", omitted, total)
}

func boundToolResultHeadTail(content string, maxBytes int, workspacePath string) string {
	if len(content) <= maxBytes {
		return content
	}
	notice := toolOutputTruncationNotice(len(content), len(content), workspacePath)
	reserve := len(notice)
	keepBytes := maxBytes - reserve
	if keepBytes < 2 {
		prefix, _ := truncateUTF8Bytes(content, max(0, maxBytes-reserve))
		return prefix + toolOutputTruncationNotice(len(content)-len(prefix), len(content), workspacePath)
	}
	headBudget := keepBytes * 2 / 3
	tailBudget := keepBytes - headBudget
	head, _ := truncateUTF8Bytes(content, headBudget)
	tail := content
	if len(content)-tailBudget > 0 && len(content)-tailBudget < len(content) {
		tail = content[len(content)-tailBudget:]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
	} else if len(content)-tailBudget <= 0 {
		tail = ""
	}
	omitted := len(content) - len(head) - len(tail)
	return head + toolOutputTruncationNotice(omitted, len(content), workspacePath) + tail
}

// extractToolOutputNotice returns the truncation notice embedded in a bounded
// tool result, including its leading newline. It returns an empty string when
// the result has no notice.
func extractToolOutputNotice(text string) string {
	const prefix = "\n...[tool output truncated:"
	start := strings.Index(text, prefix)
	if start < 0 {
		return ""
	}
	rest := text[start+1:]
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		rest = rest[:end]
	}
	return "\n" + rest
}

// PruneLargeToolResults replaces oversized tool results with a head and tail
// preview before compaction summarizes the history. It keeps original message
// order and never changes non-tool messages. A truncation notice that points at
// a full output workspace file survives pruning.
func PruneLargeToolResults(msgs []ModelMessage, maxBytes int) []ModelMessage {
	if maxBytes <= 0 {
		maxBytes = maxPrunedToolResultBytes
	}
	out := make([]ModelMessage, len(msgs))
	copy(out, msgs)
	for i := range out {
		if out[i].Role != "tool" || len(out[i].Text) <= maxBytes {
			continue
		}
		original := out[i].Text
		preservedNotice := extractToolOutputNotice(original)
		if len(preservedNotice) >= maxBytes/2 {
			preservedNotice = ""
		}
		headBudget := min(prunedToolResultHead, maxBytes/2)
		tailBudget := min(prunedToolResultTail, maxBytes/4)
		notice := fmt.Sprintf("\n...[pruned %d middle bytes before compaction]\n", len(original)-headBudget-tailBudget)
		head, _ := truncateUTF8Bytes(original, maxBytes-len(notice)-len(preservedNotice)-tailBudget)
		tail := original
		if tailBudget > 0 {
			tail = original[len(original)-tailBudget:]
			for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
				tail = tail[1:]
			}
		} else {
			tail = ""
		}
		omitted := len(original) - len(head) - len(tail)
		out[i].Text = head + fmt.Sprintf("\n...[pruned %d middle bytes before compaction]\n", omitted) + preservedNotice + tail
	}
	return out
}

func estimateTextTokens(text string) int64 {
	if text == "" {
		return 0
	}
	return int64((len(text) + 3) / 4)
}

func estimateMessageTokens(m ModelMessage) int64 {
	totalChars := len(m.Text) + 16
	for _, p := range m.Parts {
		totalChars += len(p.Text) + 64
		if p.Attachment != nil {
			totalChars += len(p.Attachment.TextExcerpt)
			if p.Attachment.Modality == "image" || strings.HasPrefix(p.Attachment.ContentType, "image/") {
				totalChars += 1024
			}
		}
	}
	for _, tc := range m.ToolCalls {
		totalChars += len(tc.Name) + len(tc.Arguments) + 24
	}
	return int64(totalChars / 4)
}

func EstimateHistoryTokens(msgs []ModelMessage) int64 {
	var total int64
	for _, m := range msgs {
		total += estimateMessageTokens(m)
	}
	return total
}

// autoCompactionReserveTokens returns the headroom reserved below contextLimit
// before proactive auto-compaction triggers. Always keeps threshold >= contextLimit/2.
func autoCompactionReserveTokens(contextLimit int64) int64 {
	if contextLimit <= 0 {
		return 16384
	}
	reserve := contextLimit * 20 / 100
	if reserve < 128 {
		reserve = 128
	}
	maxReserve := contextLimit / 2
	if maxReserve > 0 && reserve > maxReserve {
		reserve = maxReserve
	}
	return reserve
}

// keepRecentTokenBudget returns the maximum token budget kept verbatim as the
// recent conversation tail after compaction.
func keepRecentTokenBudget(contextLimit int64) int64 {
	if contextLimit <= 0 {
		return maxKeepRecentTokens
	}
	budget := contextLimit * 16 / 100
	if budget > maxKeepRecentTokens {
		budget = maxKeepRecentTokens
	}
	return budget
}

// isSafeCompactionCut reports whether index cutIdx in msgs is a valid boundary
// between prefix (msgs[:cutIdx]) and kept tail (msgs[cutIdx:]).
// A cut is safe only at a user message boundary where the immediately preceding
// message does not leave dangling tool_calls without matching tool results.
func isSafeCompactionCut(msgs []ModelMessage, cutIdx int) bool {
	if cutIdx <= 0 || cutIdx >= len(msgs) {
		return false
	}
	if msgs[cutIdx].Role != "user" || IsContextMessage(msgs[cutIdx]) {
		return false
	}
	if len(msgs[cutIdx-1].ToolCalls) > 0 || msgs[cutIdx-1].Role == "tool" && !toolGroupComplete(msgs[:cutIdx]) {
		return false
	}
	return true
}

// SplitHistoryForCompaction splits msgs into (prefixToSummarize, keptTail) while
// preserving up to keepBudget tokens of the most recent messages at a safe user
// boundary (never splitting an assistant(tool_calls) message from its tool results).
//
// When preserveActiveTurn is true (in-turn auto/overflow compaction), the active
// user request is preserved so the assistant still answers what was asked.
// When preserveActiveTurn is false (manual /compact) and no safe cut leaves a
// non-empty prefix, all messages are summarized so manual compaction always makes
// progress on short conversations.
func SplitHistoryForCompaction(
	msgs []ModelMessage,
	keepBudget int64,
	preserveActiveTurn bool,
	aggressive bool,
) (prefix []ModelMessage, tail []ModelMessage) {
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
			tailTokens := EstimateHistoryTokens(msgs[lastCut:])
			if !preserveActiveTurn || tailTokens <= keepBudget || (len(msgs)-lastCut == 1 && msgs[lastCut].Role == "user") {
				return append([]ModelMessage(nil), msgs[:lastCut]...), append([]ModelMessage(nil), msgs[lastCut:]...)
			}
		}
		if preserveActiveTurn {
			if len(msgs) > 1 && msgs[len(msgs)-1].Role == "user" && isSafeCompactionCut(msgs, len(msgs)-1) {
				return append([]ModelMessage(nil), msgs[:len(msgs)-1]...), append([]ModelMessage(nil), msgs[len(msgs)-1:]...)
			}
			// Single massive turn mid-tool-loop: summarize all messages and provide
			// a clean continuation user turn so the assistant completes the task.
			return append([]ModelMessage(nil), msgs...), []ModelMessage{{
				Role: "user",
				Text: "Continue fulfilling my latest request using the compacted conversation summary above.",
			}}
		}
		return append([]ModelMessage(nil), msgs...), nil
	}

	// Normal (non-aggressive) split: pick the earliest safe cut whose tail fits within keepBudget.
	if len(safeCuts) > 0 && keepBudget > 0 {
		chosenCut := -1
		tokens := EstimateHistoryTokens(msgs)
		last := 0
		for _, cut := range safeCuts {
			tokens -= EstimateHistoryTokens(msgs[last:cut])
			last = cut
			if tokens <= keepBudget {
				chosenCut = cut
				break
			}
		}
		if chosenCut > 0 {
			return append([]ModelMessage(nil), msgs[:chosenCut]...), append([]ModelMessage(nil), msgs[chosenCut:]...)
		}
		// Even the last single turn exceeds keepBudget; still cut at the latest safe
		// user boundary so all earlier turns get summarized and the active/latest turn stays intact.
		lastCut := safeCuts[len(safeCuts)-1]
		return append([]ModelMessage(nil), msgs[:lastCut]...), append([]ModelMessage(nil), msgs[lastCut:]...)
	}

	if preserveActiveTurn {
		// Only one user turn in history (no safe cut > 0): if the final message is a
		// user prompt with prior context, keep it; otherwise summarize everything and
		// append a clean continuation prompt.
		if len(msgs) > 1 && msgs[len(msgs)-1].Role == "user" && isSafeCompactionCut(msgs, len(msgs)-1) {
			return append([]ModelMessage(nil), msgs[:len(msgs)-1]...), append([]ModelMessage(nil), msgs[len(msgs)-1:]...)
		}
		return append([]ModelMessage(nil), msgs...), []ModelMessage{{
			Role: "user",
			Text: "Continue fulfilling my latest request using the compacted conversation summary above.",
		}}
	}

	// Manual /compact on a short (e.g. 1-turn) conversation: summarize all messages.
	return append([]ModelMessage(nil), msgs...), nil
}

func toolGroupComplete(prefix []ModelMessage) bool {
	seen := make(map[string]bool)
	i := len(prefix) - 1
	for ; i >= 0 && prefix[i].Role == "tool"; i-- {
		seen[prefix[i].ToolCallID] = true
	}
	if i < 0 || len(prefix[i].ToolCalls) == 0 {
		return false
	}
	for _, call := range prefix[i].ToolCalls {
		if !seen[call.ID] {
			return false
		}
	}
	return true
}

func isTruncatedFinishReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens":
		return true
	default:
		return false
	}
}

type CompactionMode string

const (
	CompactProactive CompactionMode = "proactive"
	CompactOverflow  CompactionMode = "overflow"
	CompactManual    CompactionMode = "manual"
)

var (
	ErrEmptyCompactionSummary     = errors.New("compaction model returned empty summary")
	ErrTruncatedCompactionSummary = errors.New("compaction model truncated summary at output token limit")
)

type CompactionRequest struct {
	History      []ModelMessage
	Occupancy    ContextOccupancy
	Mode         CompactionMode
	Instructions string
	// SystemPrompt is the exact system prompt from the conversation's last
	// routed request. Compact replays it before the shadowed history so the
	// summarization call reuses the provider's prefix cache.
	SystemPrompt string
	Step         LLMStepRequest
}

type CompactionResult struct {
	Messages     []ModelMessage
	Summary      string
	TokensBefore int64
	TokensAfter  int64
	Model        string
	Usage        []Usage
	Compacted    bool
}

type ModelStep func(context.Context, LLMStepRequest) (LLMStepResult, error)

func ShouldCompact(occupancy ContextOccupancy, messages []ModelMessage) bool {
	occupancy.Tokens = max(occupancy.Tokens, EstimateHistoryTokens(messages))
	return occupancy.ContextLimit > 0 && occupancy.Tokens >= occupancy.ContextLimit-autoCompactionReserveTokens(occupancy.ContextLimit)
}

// Compact summarizes the selected prefix and returns a replacement history only
// after every summarization call completes successfully.
func Compact(ctx context.Context, req CompactionRequest, summarize ModelStep) (CompactionResult, error) {
	before := req.Occupancy.Tokens
	if before <= 0 || req.Mode == CompactProactive {
		before = max(before, EstimateHistoryTokens(req.History))
	}
	switch req.Mode {
	case CompactProactive:
		occupancy := req.Occupancy
		occupancy.Tokens = before
		if !ShouldCompact(occupancy, nil) {
			return CompactionResult{Messages: req.History, TokensBefore: before, TokensAfter: before}, nil
		}
	case CompactManual, CompactOverflow:
	default:
		return CompactionResult{}, &PermanentError{fmt.Errorf("unknown compaction mode %q", req.Mode)}
	}
	if len(req.History) == 0 || summarize == nil {
		return CompactionResult{}, &PermanentError{errors.New("compaction requires history and a summarizer")}
	}
	limit := req.Occupancy.ContextLimit
	keep := keepRecentTokenBudget(limit)
	if req.Mode == CompactOverflow && limit > 0 {
		keep = min(keep, limit/6)
	}
	history := PruneLargeToolResults(req.History, maxPrunedToolResultBytes)
	prefix, tail := SplitHistoryForCompaction(history, keep, req.Mode != CompactManual, req.Mode == CompactOverflow)
	if len(prefix) == 0 {
		return CompactionResult{}, &PermanentError{errors.New("empty compaction transcript")}
	}
	instruction := compactionInstruction
	if extra := strings.TrimSpace(req.Instructions); extra != "" {
		bounded, _ := truncateUTF8Bytes(extra, max(64, int(limit)/2))
		if limit <= 0 {
			bounded, _ = truncateUTF8Bytes(extra, 16<<10)
		}
		instruction += "\n\nAdditional focus instructions:\n" + bounded
	}
	// Replay the conversation's exact system prompt, tool schemas, and
	// shadowed messages, then append the compaction instruction as the final
	// user message. This makes the summarization call a genuine prefix of the
	// last routed request so the provider's KV cache is reused.
	step := req.Step
	messages := make([]ModelMessage, 0, len(prefix)+2)
	if req.SystemPrompt != "" {
		messages = append(messages, ModelMessage{Role: "system", Text: req.SystemPrompt})
	}
	messages = append(messages, prefix...)
	messages = append(messages, ModelMessage{Role: "user", Text: instruction})
	step.Messages = messages
	response, err := summarize(ctx, step)
	if err != nil {
		return CompactionResult{}, err
	}
	result := CompactionResult{Model: req.Step.Model, TokensBefore: before}
	if response.Usage != (Usage{}) {
		result.Usage = append(result.Usage, response.Usage)
	}
	switch {
	case response.Interrupted:
		return result, context.Canceled
	case response.Overflow:
		return result, &PermanentError{errors.New("compaction request exceeded model context")}
	case response.Truncated:
		return result, &PermanentError{ErrTruncatedCompactionSummary}
	case strings.TrimSpace(response.Text) == "":
		return result, &PermanentError{ErrEmptyCompactionSummary}
	}
	result.Summary = strings.TrimSpace(response.Text)
	if response.Model != "" {
		result.Model = response.Model
	}
	result.Messages = append(summaryMessages(result.Summary), tail...)
	result.TokensAfter = EstimateHistoryTokens(result.Messages)
	result.Compacted = true
	return result, nil
}

const compactionInstruction = `You are now acting as a compaction engine for this AI coding assistant. Condense the conversation ABOVE into a structured checkpoint that lets another model resume the work with no loss of essential context.
Return only a Markdown checkpoint with exactly these eight sections in this order:
## Primary Request and Intent
## Key Technical Concepts
## Files and Code
## Errors and Fixes
## Pending Jobs
## Current Work
## Next Step
## Critical Context

Preserve exact user requests, constraints, decisions, file paths, identifiers, commands, tool outputs, and errors. Do not invent facts. Do not omit unresolved work. Keep the summary concise but complete.`

const compactSummaryPreamble = "[Compacted conversation checkpoint] The earlier conversation was compacted into the summary below. Continue from it without repeating completed work."

// SummaryMessageCount is the number of messages summaryMessages creates at the
// start of a compacted history.
const SummaryMessageCount = 1

func summaryMessages(summary string) []ModelMessage {
	return []ModelMessage{{
		Role: "user",
		Text: compactSummaryPreamble + "\n\n<compacted-summary>\n" + summary + "\n</compacted-summary>",
	}}
}
