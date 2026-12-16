package agentloop

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ThreadEvent is the sequence and event JSON projected from a thread_events row.
type ThreadEvent struct {
	Seq   int64
	Event json.RawMessage
}

type storedEvent struct {
	Type        string
	Turn        int
	Step        int
	Content     string
	Summary     string
	CallID      string `json:"call_id"`
	Name        string
	IsError     bool `json:"is_error"`
	Attachments []AttachmentRef
	Blocks      []struct {
		Type      string
		ID        string
		Name      string
		Text      string
		Arguments json.RawMessage
	}
}

// BuildColdHydrationMessages reconstructs a model window from the latest nonempty
// compaction anchor and the committed events after it. It reconciles separate
// assistant/tool rows into a provider-compatible assistant call and result group.
func BuildColdHydrationMessages(events []ThreadEvent) ([]ModelMessage, error) {
	ordered := slices.Clone(events)
	slices.SortStableFunc(ordered, func(a, b ThreadEvent) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		default:
			return 0
		}
	})
	start := 0
	var messages []ModelMessage
	for i := len(ordered) - 1; i >= 0; i-- {
		var event struct{ Type, Summary string }
		if json.Unmarshal(ordered[i].Event, &event) == nil && event.Type == "compaction" && strings.TrimSpace(event.Summary) != "" {
			start = i + 1
			messages = summaryMessages(event.Summary)
			break
		}
	}

	// Result rows can arrive out of call order, and an injected user row can be
	// persisted before the current assistant step is done.
	results := make(map[string]ModelMessage)
	decoded := make([]storedEvent, 0, len(ordered)-start)
	for _, row := range ordered[start:] {
		var header struct{ Type string }
		if err := json.Unmarshal(row.Event, &header); err != nil {
			return nil, fmt.Errorf("decode thread event %d: %w", row.Seq, err)
		}
		switch header.Type {
		case "user_message", "assistant_message", "tool_result", "system_message":
		default:
			continue
		}
		var event storedEvent
		if err := json.Unmarshal(row.Event, &event); err != nil {
			return nil, fmt.Errorf("decode %s event %d: %w", header.Type, row.Seq, err)
		}
		if event.Type == "tool_result" && event.CallID != "" {
			results[event.CallID] = ModelMessage{Role: "tool", ToolCallID: event.CallID, Name: event.Name,
				Text: BoundToolResultForHistory(event.Content), IsError: event.IsError, Parts: attachmentParts(event.Attachments)}
		}
		decoded = append(decoded, event)
	}

	var pending ModelMessage
	var turn, step int
	var deferred []ModelMessage
	flush := func() {
		if pending.Role != "" {
			messages = append(messages, pending)
			for _, call := range pending.ToolCalls {
				result, ok := results[call.ID]
				if !ok {
					result = ModelMessage{Role: "tool", ToolCallID: call.ID, Name: call.Name, Text: "Tool execution was interrupted before a result was recorded.", IsError: true}
				}
				messages = append(messages, result)
			}
		}
		messages = append(messages, deferred...)
		pending = ModelMessage{}
		deferred = nil
	}
	for _, event := range decoded {
		switch event.Type {
		case "user_message", "system_message":
			role, _ := strings.CutSuffix(event.Type, "_message")
			message := ModelMessage{Role: role, Text: event.Content, Parts: attachmentParts(event.Attachments)}
			if pending.Role != "" {
				deferred = append(deferred, message)
			} else {
				messages = append(messages, message)
			}
		case "assistant_message":
			if pending.Role != "" && (turn != event.Turn || step != event.Step || (len(deferred) > 0 && event.Turn == 0)) {
				flush()
			}
			pending.Role, turn, step = "assistant", event.Turn, event.Step
			pending.Text = joinMessageText(pending.Text, event.Content)
			for _, block := range event.Blocks {
				switch block.Type {
				case "text":
					pending.Text = joinMessageText(pending.Text, block.Text)
				case "reasoning", "thinking":
					pending.Thinking = joinMessageText(pending.Thinking, block.Text)
				case "tool_call":
					if block.ID == "" || block.Name == "" || slices.ContainsFunc(pending.ToolCalls, func(call ToolCall) bool { return call.ID == block.ID }) {
						continue
					}
					args := string(block.Arguments)
					if len(args) > 0 && args[0] == '"' {
						_ = json.Unmarshal(block.Arguments, &args)
					}
					if _, err := decodeToolArguments(args); err != nil {
						args = "{}"
					}
					pending.ToolCalls = append(pending.ToolCalls, ToolCall{ID: block.ID, Name: block.Name, Arguments: args})
				}
			}
		}
	}
	flush()
	return messages, nil
}

func joinMessageText(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "\n" + b
}

func attachmentParts(refs []AttachmentRef) []ContentPart {
	var parts []ContentPart
	for _, ref := range refs {
		if ref.ID != "" {
			ref.TextExcerpt, _ = truncateUTF8Bytes(ref.TextExcerpt, maxTextAttachmentBytes)
			parts = append(parts, ContentPart{Type: "attachment", Attachment: &ref})
		}
	}
	return parts
}
