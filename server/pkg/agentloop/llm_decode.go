package agentloop

import (
	"encoding/json"
	"fmt"
	"io"
)

type modelError struct {
	Message string
	Type    string
	Code    any
}

func (e modelError) code() string {
	if e.Code != nil {
		return fmt.Sprint(e.Code)
	}
	return e.Type
}

type modelUsage struct {
	Reasoning         *int64        `json:"reasoning_tokens"`
	Cached            *int64        `json:"cached_tokens"`
	Input             *int64        `json:"input_tokens"`
	Output            *int64        `json:"output_tokens"`
	Prompt            *int64        `json:"prompt_tokens"`
	Completion        *int64        `json:"completion_tokens"`
	CachedRead        *int64        `json:"cache_read_input_tokens"`
	CachedWrite       *int64        `json:"cache_creation_input_tokens"`
	Total             *int64        `json:"total_tokens"`
	PromptDetails     *tokenDetails `json:"prompt_tokens_details"`
	CompletionDetails *tokenDetails `json:"completion_tokens_details"`
	InputDetails      *tokenDetails `json:"input_tokens_details"`
	OutputDetails     *tokenDetails `json:"output_tokens_details"`
}

type tokenDetails struct {
	Cached    int64 `json:"cached_tokens"`
	Reasoning int64 `json:"reasoning_tokens"`
}

func (s *streamState) usage(u *modelUsage) {
	if u == nil {
		return
	}
	old := &s.result.Usage
	if u.Prompt != nil {
		old.InputTokens = *u.Prompt
	}
	if u.Input != nil {
		old.InputTokens = *u.Input
		if u.CachedRead != nil {
			old.InputTokens += *u.CachedRead
		}
		if u.CachedWrite != nil {
			old.InputTokens += *u.CachedWrite
		}
	}
	if u.Completion != nil {
		old.OutputTokens = *u.Completion
	}
	if u.Output != nil {
		old.OutputTokens = *u.Output
	}
	if u.CachedRead != nil {
		old.CachedTokens = *u.CachedRead
	}
	if u.CachedWrite != nil {
		old.CacheWriteTokens = *u.CachedWrite
	}
	if u.Cached != nil {
		old.CachedTokens = *u.Cached
	}
	if u.Reasoning != nil {
		old.ReasoningTokens = *u.Reasoning
	}
	for _, d := range []*tokenDetails{u.PromptDetails, u.InputDetails} {
		if d != nil {
			old.CachedTokens = d.Cached
		}
	}
	for _, d := range []*tokenDetails{u.CompletionDetails, u.OutputDetails} {
		if d != nil {
			old.ReasoningTokens = d.Reasoning
		}
	}
	if u.Total != nil && *u.Total != 0 {
		old.TotalTokens = *u.Total
	} else {
		old.TotalTokens = old.InputTokens + old.OutputTokens
	}
}

type modelDocument struct {
	Model             string
	Status            string
	Usage             *modelUsage
	Error             *modelError
	Content           []modelBlock
	Output            []modelBlock
	StopReason        string                  `json:"stop_reason"`
	IncompleteDetails struct{ Reason string } `json:"incomplete_details"`
}

type modelBlock struct {
	Type      string
	ID        string
	CallID    string `json:"call_id"`
	Name      string
	Text      string
	Thinking  string
	Arguments string
	Input     json.RawMessage
	Content   []modelBlock
	Summary   []modelBlock
}

type chatDelta struct {
	Content          string
	Reasoning        string
	ReasoningContent string `json:"reasoning_content"`
	ToolCalls        []struct {
		Index    *int
		ID       string
		Function struct{ Name, Arguments string }
	} `json:"tool_calls"`
}

type streamEvent struct {
	modelDocument
	Type         string
	Object       string
	Index        int
	OutputIndex  int `json:"output_index"`
	Delta        json.RawMessage
	Text         string
	Arguments    string
	Message      *modelDocument
	Response     *modelDocument
	Item         *modelBlock
	ContentBlock *modelBlock `json:"content_block"`
	Choices      []struct {
		Index        int
		FinishReason string `json:"finish_reason"`
		Message      *chatDelta
		Delta        chatDelta
	}
}

func (s *streamState) consume(raw []byte) error {
	var event streamEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		if err.Error() == "unexpected end of JSON input" {
			return io.ErrUnexpectedEOF
		}
		return &PermanentError{fmt.Errorf("decode model event: %w", err)}
	}
	if event.Error != nil {
		return &LLMError{Code: event.Error.code(), Message: event.Error.Message}
	}
	if event.Model != "" {
		s.result.Model = event.Model
	}
	s.usage(event.Usage)
	for _, ch := range event.Choices {
		if ch.Index != 0 {
			continue
		}
		delta := ch.Delta
		if ch.Message != nil {
			delta = *ch.Message
		}
		reasoning := delta.ReasoningContent
		if reasoning == "" {
			reasoning = delta.Reasoning
		}
		s.append(LiveThinkingDelta, reasoning)
		s.append(LiveDelta, delta.Content)
		for _, tc := range delta.ToolCalls {
			index := s.lastTool
			switch {
			case tc.Index != nil:
				index = *tc.Index
			case tc.ID != "":
				index = s.nextTool
				for i, tool := range s.tools {
					if tool.ID == tc.ID {
						index = i
						break
					}
				}
			}
			call := s.tools[index]
			if tc.ID != "" {
				call.ID = tc.ID
			}
			call.Name += tc.Function.Name
			call.Arguments += tc.Function.Arguments
			s.tools[index] = call
			s.lastTool = index
			s.nextTool = max(s.nextTool, index+1)
		}
		if ch.FinishReason != "" {
			s.chatFinished = true
			s.result.FinishReason = ch.FinishReason
			s.result.Truncated = isTruncatedFinishReason(ch.FinishReason)
		}
	}
	switch event.Type {
	case "message_start":
		if event.Message != nil {
			return s.document(event.Message, false)
		}
	case "content_block_start":
		if event.ContentBlock != nil {
			s.block(event.Index, *event.ContentBlock, true)
		}
	case "content_block_delta", "message_delta":
		var delta struct {
			Type        string
			Text        string
			Thinking    string
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		}
		if err := json.Unmarshal(event.Delta, &delta); err != nil {
			return &PermanentError{err}
		}
		s.append(LiveDelta, delta.Text)
		s.append(LiveThinkingDelta, delta.Thinking)
		if delta.PartialJSON != "" {
			call := s.tools[event.Index]
			call.Arguments += delta.PartialJSON
			s.tools[event.Index] = call
		}
		if delta.StopReason != "" {
			s.result.FinishReason = delta.StopReason
			s.result.Truncated = isTruncatedFinishReason(delta.StopReason)
		}
	case "message_stop":
		s.done = true
	case "response.created", "response.in_progress":
		if event.Response != nil {
			return s.document(event.Response, false)
		}
	case "response.output_item.added", "response.output_item.done":
		if event.Item != nil && event.Item.Type == "function_call" {
			s.block(event.OutputIndex, *event.Item, false)
		}
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.function_call_arguments.delta":
		var value string
		if err := json.Unmarshal(event.Delta, &value); err != nil {
			return &PermanentError{err}
		}
		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			s.append(LiveDelta, value)
		case "response.function_call_arguments.delta":
			call := s.tools[event.OutputIndex]
			call.Arguments += value
			s.tools[event.OutputIndex] = call
		default:
			s.append(LiveThinkingDelta, value)
		}
	case "response.function_call_arguments.done":
		if event.Arguments != "" {
			call := s.tools[event.OutputIndex]
			call.Arguments = event.Arguments
			s.tools[event.OutputIndex] = call
		}
	case "response.completed", "response.incomplete", "response.failed":
		s.done = true
		if event.Response != nil {
			return s.document(event.Response, true)
		}
		if event.Type == "response.failed" {
			return &LLMError{Message: "provider response failed"}
		}
	case "message":
		return s.document(&event.modelDocument, true)
	case "error":
		return &LLMError{Message: "provider returned an error event"}
	default:
		if event.Object == "response" {
			return s.document(&event.modelDocument, true)
		}
	}
	return nil
}

func (s *streamState) document(doc *modelDocument, complete bool) error {
	if doc.Error != nil {
		return &LLMError{Code: doc.Error.code(), Message: doc.Error.Message}
	}
	if doc.Status == "failed" {
		return &LLMError{Message: "provider response failed"}
	}
	if doc.Model != "" {
		s.result.Model = doc.Model
	}
	s.usage(doc.Usage)
	if doc.StopReason != "" {
		s.result.FinishReason = doc.StopReason
	}
	if doc.Status == "completed" {
		s.result.FinishReason = "stop"
	}
	if doc.Status == "incomplete" && doc.IncompleteDetails.Reason != "max_output_tokens" {
		return &LLMError{Code: doc.IncompleteDetails.Reason, Message: "provider response was incomplete"}
	}
	s.result.Truncated = s.result.Truncated || isTruncatedFinishReason(doc.StopReason) ||
		doc.IncompleteDetails.Reason == "max_output_tokens"
	if complete {
		emitText, emitThinking := s.text.Len() == 0, s.thinking.Len() == 0
		items := doc.Output
		if len(items) == 0 {
			items = doc.Content
		}
		for i, item := range items {
			s.block(i, item, false)
			for _, block := range append(append([]modelBlock{item}, item.Content...), item.Summary...) {
				if emitText && block.Type != "summary_text" && block.Type != "reasoning_text" {
					s.append(LiveDelta, block.Text)
				}
				if emitThinking {
					s.append(LiveThinkingDelta, block.Thinking)
					if block.Type == "summary_text" || block.Type == "reasoning_text" {
						s.append(LiveThinkingDelta, block.Text)
					}
				}
			}
		}
	}
	return nil
}

func (s *streamState) block(index int, block modelBlock, incremental bool) {
	switch block.Type {
	case "tool_use", "function_call":
		call := s.tools[index]
		if block.ID != "" && call.ID == "" {
			call.ID = block.ID
		}
		if block.CallID != "" {
			call.ID = block.CallID
		}
		if block.Name != "" {
			call.Name = block.Name
		}
		if block.Arguments != "" {
			call.Arguments = block.Arguments
		} else if len(block.Input) > 0 && (!incremental || string(block.Input) != "{}") {
			call.Arguments = string(block.Input)
		}
		s.tools[index] = call
	case "text":
		if incremental {
			s.append(LiveDelta, block.Text)
		}
	case "thinking":
		if incremental {
			s.append(LiveThinkingDelta, block.Thinking)
		}
	}
}
