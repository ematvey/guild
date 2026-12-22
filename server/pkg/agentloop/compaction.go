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

	result := CompactionResult{Model: req.Step.Model, TokensBefore: before}
	var summary string
	var responseModel string
	exactFits := limit <= 0 || EstimateHistoryTokens(messages)+estimateToolDefsTokens(step.Tools) <= limit
	if exactFits {
		response, err := summarize(ctx, step)
		if err != nil {
			return CompactionResult{}, err
		}
		if response.Usage != (Usage{}) {
			result.Usage = append(result.Usage, response.Usage)
		}
		switch {
		case response.Interrupted:
			return result, context.Canceled
		case response.Overflow:
			// The request did not fit the model window; retry with bounded
			// segmented summarization below.
		case response.Truncated:
			return result, &PermanentError{ErrTruncatedCompactionSummary}
		case strings.TrimSpace(response.Text) == "":
			return result, &PermanentError{ErrEmptyCompactionSummary}
		default:
			summary = strings.TrimSpace(response.Text)
			responseModel = response.Model
		}
	}
	if summary == "" {
		var usage []Usage
		var err error
		summary, responseModel, usage, err = summarizeCompactionFallback(ctx, summarize, req, step, instruction, prefix, limit)
		result.Usage = append(result.Usage, usage...)
		if err != nil {
			return result, err
		}
	}
	result.Summary = summary
	if responseModel != "" {
		result.Model = responseModel
	}
	result.Messages = append(summaryMessages(result.Summary), tail...)
	result.TokensAfter = EstimateHistoryTokens(result.Messages)
	result.Compacted = true
	return result, nil
}

// compactFallbackPlan holds the bounded request envelope used when the exact
// request prefix cannot fit the model context window.
type compactFallbackPlan struct {
	system        string
	tools         []ToolDef
	instruction   string
	maxOutput     int
	contentBudget int64
}

func estimateToolDefsTokens(tools []ToolDef) int64 {
	var chars int
	for _, tool := range tools {
		chars += len(tool.Name) + len(tool.Description) + len(tool.InputSchema) + 32
	}
	return int64((chars + 3) / 4)
}

func compactionOutputReserve(limit int64, maxOutput int) int64 {
	if limit <= 0 {
		return 4096
	}
	reserve := int64(maxOutput)
	if reserve <= 0 {
		reserve = 4096
	}
	capReserve := limit / 4
	if capReserve < 64 && limit >= 128 {
		capReserve = 64
	}
	if reserve > capReserve {
		reserve = capReserve
	}
	if reserve < 0 {
		reserve = 0
	}
	return reserve
}

func planCompactionFallback(limit int64, systemPrompt string, tools []ToolDef, instruction string, maxOutput int) compactFallbackPlan {
	if limit <= 0 {
		limit = 32000
	}
	reserve := compactionOutputReserve(limit, maxOutput)
	instructionTokens := estimateTextTokens(instruction) + 16
	if instructionTokens+reserve >= limit-32 {
		reserve = 0
	}
	maxInstructionTokens := limit - reserve - 64
	if maxInstructionTokens < 32 {
		maxInstructionTokens = 32
	}
	if instructionTokens > maxInstructionTokens {
		bytes := int(maxInstructionTokens*4) - 16
		if bytes < 32 {
			bytes = 32
		}
		instruction, _ = truncateUTF8Bytes(instruction, bytes)
		instructionTokens = estimateTextTokens(instruction) + 16
	}
	available := limit - reserve - instructionTokens
	if available < 64 {
		reserve = 0
		available = limit - instructionTokens
	}
	// Reserve half of the available window for transcript content so a large
	// system prompt is truncated instead of shrinking transcript chunks to a
	// fixed minimum.
	minContent := available / 2
	if minContent < 16 {
		minContent = 16
	}
	if minContent > available {
		minContent = available
	}
	systemText := systemPrompt
	systemTokens := estimateTextTokens(systemText)
	if systemText != "" {
		systemTokens += 16
	}
	maxSystemTokens := available - minContent
	if maxSystemTokens < 0 {
		maxSystemTokens = 0
	}
	if systemTokens > maxSystemTokens {
		if maxSystemTokens <= 0 {
			systemText = ""
			systemTokens = 0
		} else {
			bytes := int(maxSystemTokens*4) - 16
			if bytes < 16 {
				bytes = 16
			}
			systemText, _ = truncateUTF8Bytes(systemText, bytes)
			systemTokens = estimateTextTokens(systemText) + 16
		}
	}
	remaining := available - systemTokens
	toolsTokens := estimateToolDefsTokens(tools)
	if toolsTokens > remaining-minContent {
		tools = nil
		toolsTokens = 0
	}
	contentBudget := remaining - toolsTokens - 16
	if contentBudget < 32 {
		contentBudget = 32
	}
	// Always return an explicit output bound. A zero incoming limit otherwise
	// leaves the request without max_tokens, and providers apply their own
	// default that can exceed the fallback window.
	maxOut := int(contentBudget / 2)
	if maxOut < 32 {
		maxOut = 32
	}
	if maxOutput <= 0 || maxOutput > maxOut {
		maxOutput = maxOut
	}
	if reserve > 0 && int64(maxOutput) > reserve {
		maxOutput = int(reserve)
	}
	if maxOutput <= 0 {
		maxOutput = 1
	}
	// Keep the explicit output bound inside the window for every plan,
	// including retries with a halved effective limit. Shrink the transcript
	// budget only when the fixed instruction, system prompt, and tools leave
	// no room for a positive output limit.
	messageTokens := func(text string) int64 {
		if text == "" {
			return 0
		}
		return int64((len(text) + 16) / 4)
	}
	chunkTokens := func(budget int64) int64 {
		bytes := int(budget * 4)
		if bytes > 32 {
			bytes -= 16
		}
		return int64((bytes + 16) / 4)
	}
	inputTokens := func(budget int64) int64 {
		return messageTokens(systemText) + messageTokens(instruction) + chunkTokens(budget) + toolsTokens
	}
	if residual := limit - inputTokens(contentBudget); int64(maxOutput) > residual {
		if deficit := 1 - residual; deficit > 0 {
			contentBudget -= deficit
			if contentBudget < 16 {
				contentBudget = 16
			}
		}
		residual = limit - inputTokens(contentBudget)
		if residual < 1 {
			residual = 1
		}
		if int64(maxOutput) > residual {
			maxOutput = int(residual)
		}
	}
	return compactFallbackPlan{
		system:        systemText,
		tools:         tools,
		instruction:   instruction,
		maxOutput:     maxOutput,
		contentBudget: contentBudget,
	}
}

func renderCompactionMessage(m ModelMessage) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s", strings.ToUpper(m.Role))
	if m.Name != "" {
		fmt.Fprintf(&b, " (%s)", m.Name)
	}
	if m.ToolCallID != "" {
		fmt.Fprintf(&b, " [%s]", m.ToolCallID)
	}
	b.WriteByte('\n')
	if m.Thinking != "" {
		b.WriteString(m.Thinking)
		b.WriteByte('\n')
	}
	if m.Text != "" {
		b.WriteString(m.Text)
		b.WriteByte('\n')
	}
	for _, part := range m.Parts {
		if part.Text != "" {
			b.WriteString(part.Text)
			b.WriteByte('\n')
		}
		if part.Attachment != nil {
			fmt.Fprintf(&b, "[Attachment: %s (%s)", part.Attachment.Filename, part.Attachment.ContentType)
			if part.Attachment.ID != "" {
				fmt.Fprintf(&b, ", attachment_id: %s", part.Attachment.ID)
			}
			b.WriteString("]\n")
			if part.Attachment.TextExcerpt != "" {
				b.WriteString(part.Attachment.TextExcerpt)
				b.WriteByte('\n')
			}
		}
	}
	for _, call := range m.ToolCalls {
		fmt.Fprintf(&b, "[tool_call %s(%s)]\n", call.Name, call.Arguments)
	}
	if m.IsError {
		b.WriteString("[error]\n")
	}
	b.WriteByte('\n')
	return b.String()
}

func splitCompactionText(text string, maxBytes int) []string {
	if maxBytes < 64 {
		maxBytes = 64
	}
	var chunks []string
	for len(text) > maxBytes {
		cut := maxBytes
		minCut := maxBytes * 4 / 5
		if idx := strings.LastIndexByte(text[:maxBytes], '\n'); idx >= minCut {
			cut = idx + 1
		} else {
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		if cut <= 0 {
			cut = maxBytes
		}
		chunks = append(chunks, text[:cut])
		text = text[cut:]
	}
	if len(text) > 0 {
		chunks = append(chunks, text)
	}
	return chunks
}

func buildCompactionTextChunks(msgs []ModelMessage, contentBudget int64) []string {
	maxBytes := int(contentBudget * 4)
	if maxBytes > 32 {
		maxBytes -= 16
	}
	var chunks []string
	var current strings.Builder
	flush := func() {
		if current.Len() > 0 {
			chunks = append(chunks, current.String())
			current.Reset()
		}
	}
	for _, msg := range msgs {
		entry := renderCompactionMessage(msg)
		if len(entry) > maxBytes {
			flush()
			chunks = append(chunks, splitCompactionText(entry, maxBytes)...)
			continue
		}
		if current.Len() > 0 && current.Len()+len(entry) > maxBytes {
			flush()
		}
		current.WriteString(entry)
	}
	flush()
	return chunks
}

func compactionMergeGroupTokens(group []string) int64 {
	return estimateTextTokens(renderCompactionMergeGroup(group))
}

func compactionSummaryTargetTokens(groupBudget int64) int64 {
	target := groupBudget/2 - 16
	if target < 16 {
		target = 16
	}
	return target
}

func shrinkCompactionSummary(
	summary string,
	groupBudget int64,
	doCall func(string) (string, bool, error),
	depth int,
) ([]string, bool, error) {
	target := compactionSummaryTargetTokens(groupBudget)
	if estimateTextTokens(summary) <= target {
		return []string{summary}, false, nil
	}
	if depth >= 4 {
		return nil, false, &PermanentError{errors.New("compaction checkpoint exceeded bounded summarization budget")}
	}
	maxBytes := int(target*4) - 16
	if maxBytes < 64 {
		maxBytes = 64
	}
	pieces := splitCompactionText(summary, maxBytes)
	out := make([]string, 0, len(pieces))
	for _, piece := range pieces {
		reduced, overflow, err := doCall(renderCompactionMergeGroup([]string{piece}))
		if err != nil || overflow {
			return nil, overflow, err
		}
		sub, overflow, err := shrinkCompactionSummary(reduced, groupBudget, doCall, depth+1)
		if err != nil || overflow {
			return nil, overflow, err
		}
		out = append(out, sub...)
	}
	return out, false, nil
}

func normalizeCompactionSummaries(
	summaries []string,
	groupBudget int64,
	doCall func(string) (string, bool, error),
) ([]string, bool, error) {
	out := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		sub, overflow, err := shrinkCompactionSummary(summary, groupBudget, doCall, 0)
		if err != nil || overflow {
			return nil, overflow, err
		}
		out = append(out, sub...)
	}
	return out, false, nil
}

func packCompactionMergeGroups(summaries []string, groupBudget int64) [][]string {
	var groups [][]string
	var current []string
	for _, summary := range summaries {
		candidate := make([]string, 0, len(current)+1)
		candidate = append(candidate, current...)
		candidate = append(candidate, summary)
		if len(current) > 0 && compactionMergeGroupTokens(candidate) > groupBudget {
			groups = append(groups, current)
			current = []string{summary}
			continue
		}
		current = candidate
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

func compactionSummaryTokens(summaries []string) int64 {
	var total int64
	for _, summary := range summaries {
		total += estimateTextTokens(summary)
	}
	return total
}

const maxCompactionMergeStallRounds = 4

func mergeCompactionSummaries(
	summaries []string,
	contentBudget int64,
	doCall func(string) (string, bool, error),
) (string, bool, error) {
	groupBudget := contentBudget - 16
	if groupBudget < 32 {
		groupBudget = 32
	}
	summaries, overflow, err := normalizeCompactionSummaries(summaries, groupBudget, doCall)
	if err != nil || overflow {
		return "", overflow, err
	}
	stalledRounds := 0
	for len(summaries) > 1 {
		previousTokens := compactionSummaryTokens(summaries)
		groups := packCompactionMergeGroups(summaries, groupBudget)
		next := make([]string, 0, len(groups))
		for _, group := range groups {
			summary, overflow, err := doCall(renderCompactionMergeGroup(group))
			if err != nil || overflow {
				return "", overflow, err
			}
			next = append(next, summary)
		}
		next, overflow, err = normalizeCompactionSummaries(next, groupBudget, doCall)
		if err != nil || overflow {
			return "", overflow, err
		}
		if len(next) >= len(summaries) {
			if compactionSummaryTokens(next) >= previousTokens {
				return "", false, &PermanentError{errors.New("compaction merge made no progress")}
			}
			stalledRounds++
			if stalledRounds > maxCompactionMergeStallRounds {
				return "", false, &PermanentError{errors.New("compaction merge made no progress")}
			}
		} else {
			stalledRounds = 0
		}
		summaries = next
	}
	if len(summaries) != 1 {
		return "", false, &PermanentError{ErrEmptyCompactionSummary}
	}
	return summaries[0], false, nil
}

func renderCompactionMergeGroup(group []string) string {
	var b strings.Builder
	for i, summary := range group {
		fmt.Fprintf(&b, "### Partial checkpoint %d\n%s\n\n", i+1, summary)
	}
	return b.String()
}

func summarizeCompactionFallback(
	ctx context.Context,
	summarize ModelStep,
	req CompactionRequest,
	step LLMStepRequest,
	instruction string,
	prefix []ModelMessage,
	limit int64,
) (string, string, []Usage, error) {
	baseLimit := limit
	if baseLimit <= 0 {
		baseLimit = 32000
	}
	var allUsage []Usage
	for attempt := 0; attempt < 4; attempt++ {
		effectiveLimit := baseLimit
		for i := 0; i < attempt; i++ {
			effectiveLimit /= 2
		}
		if effectiveLimit < 64 {
			effectiveLimit = 64
		}
		plan := planCompactionFallback(effectiveLimit, req.SystemPrompt, step.Tools, instruction, step.MaxOutputTokens)
		chunks := buildCompactionTextChunks(prefix, plan.contentBudget)
		if len(chunks) == 0 {
			return "", "", allUsage, &PermanentError{errors.New("empty compaction transcript")}
		}
		var model string
		doCall := func(content string) (string, bool, error) {
			callStep := step
			callStep.Tools = plan.tools
			callStep.MaxOutputTokens = plan.maxOutput
			messages := make([]ModelMessage, 0, 3)
			if plan.system != "" {
				messages = append(messages, ModelMessage{Role: "system", Text: plan.system})
			}
			messages = append(messages, ModelMessage{Role: "user", Text: content})
			messages = append(messages, ModelMessage{Role: "user", Text: plan.instruction})
			callStep.Messages = messages
			response, err := summarize(ctx, callStep)
			if err != nil {
				return "", false, err
			}
			if response.Usage != (Usage{}) {
				allUsage = append(allUsage, response.Usage)
			}
			if response.Model != "" {
				model = response.Model
			}
			switch {
			case response.Interrupted:
				return "", false, context.Canceled
			case response.Overflow:
				return "", true, nil
			case response.Truncated:
				return "", false, &PermanentError{ErrTruncatedCompactionSummary}
			case strings.TrimSpace(response.Text) == "":
				return "", false, &PermanentError{ErrEmptyCompactionSummary}
			}
			return strings.TrimSpace(response.Text), false, nil
		}
		summaries := make([]string, 0, len(chunks))
		overflowed := false
		for _, chunk := range chunks {
			summary, overflow, err := doCall(chunk)
			if err != nil {
				return "", "", allUsage, err
			}
			if overflow {
				overflowed = true
				break
			}
			summaries = append(summaries, summary)
		}
		if overflowed {
			continue
		}
		summary, overflow, err := mergeCompactionSummaries(summaries, plan.contentBudget, doCall)
		if err != nil {
			return "", "", allUsage, err
		}
		if overflow {
			continue
		}
		return summary, model, allUsage, nil
	}
	return "", "", allUsage, &PermanentError{errors.New("compaction request exceeded model context")}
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
