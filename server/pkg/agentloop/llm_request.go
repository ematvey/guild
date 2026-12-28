package agentloop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"strings"
)

const (
	maxTextAttachmentBytes = 128 << 10
	maxHistoryMediaBytes   = 8 << 20
)

type wireObject = map[string]any

func (c *LLMClient) buildRequest(ctx context.Context, req LLMStepRequest) ([]byte, error) {
	// Hydrate newest first so older attachments cannot crowd the current
	// request out of the gateway's body limit.
	remaining := maxHistoryMediaBytes
	content := make([][]wireObject, len(req.Messages))
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if req.Protocol == AnthropicMessages && (m.Role == "system" || m.Role == "developer") {
			continue
		}
		blocks, err := c.contentBlocks(ctx, req.Protocol, m, req.Modalities, &remaining)
		if err != nil {
			return nil, err
		}
		content[i] = blocks
	}
	var messages []wireObject
	var system []string
	var pendingMedia []wireObject
	appendWire := func(entry wireObject) {
		if req.Protocol == AnthropicMessages && len(messages) > 0 && messages[len(messages)-1]["role"] == entry["role"] {
			last := messages[len(messages)-1]
			last["content"] = append(last["content"].([]wireObject), entry["content"].([]wireObject)...)
		} else {
			messages = append(messages, entry)
		}
	}
	flushMedia := func() {
		if len(pendingMedia) > 0 {
			appendWire(wireObject{"role": "user", "content": pendingMedia})
			pendingMedia = nil
		}
	}
	for i, m := range req.Messages {
		if req.Protocol == AnthropicMessages && (m.Role == "system" || m.Role == "developer") {
			system = append(system, m.Text)
			for _, part := range m.Parts {
				if part.Text != "" {
					system = append(system, part.Text)
				}
			}
			continue
		}
		blocks := content[i]
		switch {
		case m.Role == "tool":
			if req.Protocol == OpenAIChat {
				blocks = nil
				for _, block := range content[i] {
					if block["type"] == "text" {
						blocks = append(blocks, block)
					} else {
						pendingMedia = append(pendingMedia, block)
					}
				}
				if len(blocks) == 0 && len(content[i]) > 0 {
					blocks = []wireObject{{"type": "text", "text": "See attached tool output."}}
				}
			}
		case m.Role == "assistant":
			flushMedia()
			var textBlocks, mediaBlocks []wireObject
			for _, block := range content[i] {
				if block["type"] == "text" || block["type"] == "output_text" {
					textBlocks = append(textBlocks, block)
				} else {
					mediaBlocks = append(mediaBlocks, block)
				}
			}
			if len(mediaBlocks) > 0 {
				blocks = textBlocks
				if len(blocks) == 0 && len(m.ToolCalls) == 0 {
					note := wireObject{"type": "text", "text": "See attached file."}
					if req.Protocol == OpenAIResponses {
						note = wireObject{"type": "output_text", "text": "See attached file.", "annotations": []any{}}
					}
					blocks = []wireObject{note}
				}
				pendingMedia = append(pendingMedia, mediaBlocks...)
			}
		default:
			flushMedia()
		}
		entries, err := wireMessages(req.Protocol, m, blocks)
		if err != nil {
			return nil, &PermanentError{err}
		}
		for _, entry := range entries {
			appendWire(entry)
		}
	}
	flushMedia()
	if messages == nil {
		messages = []wireObject{}
	}
	body := wireObject{"model": req.Model, "stream": true}
	var tools []wireObject
	for _, tool := range req.Tools {
		schema := normalizeJSONSchema(tool.InputSchema)
		switch req.Protocol {
		case OpenAIChat:
			tools = append(tools, wireObject{"type": "function", "function": wireObject{
				"name": tool.Name, "description": tool.Description, "parameters": schema,
			}})
		case OpenAIResponses:
			tools = append(tools, wireObject{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": schema, "strict": false})
		case AnthropicMessages:
			tools = append(tools, wireObject{"name": tool.Name, "description": tool.Description, "input_schema": schema})
		}
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	switch req.Protocol {
	case OpenAIChat:
		body["messages"] = messages
		body["stream_options"] = wireObject{"include_usage": true}
		if req.MaxOutputTokens > 0 {
			body["max_completion_tokens"] = req.MaxOutputTokens
		}
	case OpenAIResponses:
		body["input"] = messages
		body["store"] = false
		if req.MaxOutputTokens > 0 {
			body["max_output_tokens"] = req.MaxOutputTokens
		}
	case AnthropicMessages:
		body["messages"] = messages
		if len(system) > 0 {
			body["system"] = strings.Join(system, "\n\n")
		}
		if req.MaxOutputTokens > 0 {
			body["max_tokens"] = req.MaxOutputTokens
		}
	default:
		return nil, &PermanentError{fmt.Errorf("unsupported model protocol %q", req.Protocol)}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &PermanentError{err}
	}
	if len(raw) > 16<<20 {
		return nil, &PermanentError{errors.New("model request exceeds gateway body size limit")}
	}
	return raw, nil
}

func wireMessages(protocol LLMProtocol, m ModelMessage, blocks []wireObject) ([]wireObject, error) {
	switch protocol {
	case OpenAIChat:
		entry := wireObject{"role": m.Role}
		if len(m.Parts) == 0 || len(blocks) == 0 {
			entry["content"] = m.Text
		} else {
			entry["content"] = blocks
		}
		if m.Name != "" {
			entry["name"] = m.Name
		}
		if m.ToolCallID != "" {
			entry["tool_call_id"] = m.ToolCallID
		}
		if m.Thinking != "" && len(m.ToolCalls) > 0 {
			entry["reasoning_content"] = m.Thinking
		}
		for _, call := range m.ToolCalls {
			calls, _ := entry["tool_calls"].([]wireObject)
			entry["tool_calls"] = append(calls, wireObject{"id": call.ID, "type": "function", "function": wireObject{
				"name": call.Name, "arguments": call.Arguments,
			}})
		}
		return []wireObject{entry}, nil
	case OpenAIResponses:
		var entries []wireObject
		if m.Role == "tool" {
			return []wireObject{{"type": "function_call_output", "call_id": m.ToolCallID, "output": blocks}}, nil
		}
		if len(blocks) > 0 {
			entries = append(entries, wireObject{"role": m.Role, "content": blocks})
		}
		for _, call := range m.ToolCalls {
			entries = append(entries, wireObject{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": call.Arguments})
		}
		return entries, nil
	case AnthropicMessages:
		role := m.Role
		if role == "tool" {
			role = "user"
			blocks = []wireObject{{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": blocks, "is_error": m.IsError}}
		}
		for _, call := range m.ToolCalls {
			args, err := decodeToolArguments(call.Arguments)
			if err != nil {
				return nil, fmt.Errorf("encode tool %q: %w", call.Name, err)
			}
			blocks = append(blocks, wireObject{"type": "tool_use", "id": call.ID, "name": call.Name, "input": args})
		}
		if len(blocks) == 0 {
			return nil, nil
		}
		return []wireObject{{"role": role, "content": blocks}}, nil
	default:
		return nil, fmt.Errorf("unsupported model protocol %q", protocol)
	}
}

func (c *LLMClient) contentBlocks(ctx context.Context, protocol LLMProtocol, m ModelMessage, modalities []string, remaining *int) ([]wireObject, error) {
	blocks := []wireObject{}
	appendText := func(text string) {
		if text == "" {
			return
		}
		kind := "text"
		if protocol == OpenAIResponses {
			kind = "input_text"
			if m.Role == "assistant" {
				kind = "output_text"
			}
		}
		block := wireObject{"type": kind, "text": text}
		if kind == "output_text" {
			block["annotations"] = []any{}
		}
		blocks = append(blocks, block)
	}
	appendText(m.Text)
	for _, part := range m.Parts {
		appendText(part.Text)
		if part.Attachment == nil {
			continue
		}
		ref := *part.Attachment
		label := ref.Filename
		if label == "" {
			label = ref.ID
		}
		ct := strings.ToLower(strings.TrimSpace(ref.ContentType))
		if media, _, err := mime.ParseMediaType(ct); err == nil {
			ct = media
		}
		unknownType := ct == "" && ref.Modality == ""
		kind := attachmentKind(ct, ref.Modality)
		unsupported := kind != "" && !modalitySupports(modalities, kind)
		binary := kind != "" && !unsupported
		isText := ref.Modality == "text" || strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || strings.Contains(ct, "xml")
		excerpt := ref.TextExcerpt
		fitsEstimate := !binary || (*remaining > 0 && ref.SizeBytes <= int64(*remaining/4)*3)
		omitted := !fitsEstimate
		if !unsupported && fitsEstimate && (binary || (isText && excerpt == "") || (unknownType && excerpt == "" && c.Hydrate != nil)) {
			if c.Hydrate == nil {
				if binary && excerpt == "" {
					return nil, &PermanentError{fmt.Errorf("attachment %q requires a hydrator", ref.ID)}
				}
			} else {
				data, hydratedType, err := c.Hydrate(ctx, ref.ID)
				if err != nil {
					if excerpt == "" || ctx.Err() != nil {
						return nil, fmt.Errorf("hydrate attachment %q: %w", ref.ID, err)
					}
				} else if len(data) > 0 {
					if ref.SizeBytes == 0 {
						ref.SizeBytes = int64(len(data))
					}
					if media, _, err := mime.ParseMediaType(hydratedType); err == nil {
						ct = strings.ToLower(media)
					}
					if ct == "" && ref.Modality == "image" {
						ct = "image/png"
					}
					if ct == "" && ref.Modality == "pdf" {
						ct = "application/pdf"
					}
					isText = isText || strings.HasPrefix(ct, "text/") || strings.Contains(ct, "json") || strings.Contains(ct, "xml")
					kind = attachmentKind(ct, ref.Modality)
					if kind != "" && !modalitySupports(modalities, kind) {
						unsupported = true
					} else if kind != "" {
						size := base64.StdEncoding.EncodedLen(len(data))
						if size <= *remaining {
							*remaining -= size
							if ref.ID != "" {
								appendText(fmt.Sprintf("[Attachment: %s (attachment_id: %s)]", label, ref.ID))
							}
							blocks = append(blocks, binaryBlock(protocol, label, ct, data))
							continue
						}
						omitted = true
					}
					if isText {
						excerpt = strings.ToValidUTF8(string(data[:min(len(data), maxTextAttachmentBytes)]), "�")
					}
				}
			}
		}
		idNote := ""
		if ref.ID != "" {
			idNote = fmt.Sprintf(" (attachment_id: %s)", ref.ID)
		}
		if excerpt != "" {
			bounded, _ := truncateUTF8Bytes(excerpt, maxTextAttachmentBytes)
			appendText(fmt.Sprintf("[Attachment: %s%s]\n%s", label, idNote, bounded))
		} else if unsupported {
			appendText(fmt.Sprintf("[Attachment: %s%s (%s, %d bytes) omitted: this model does not accept %s input]", label, idNote, ct, ref.SizeBytes, kind))
		} else if omitted {
			appendText(fmt.Sprintf("[Attachment: %s%s omitted from the model request to fit its media budget]", label, idNote))
		} else {
			appendText(fmt.Sprintf("[Attachment: %s%s (%s, %d bytes)]", label, idNote, ct, ref.SizeBytes))
		}
	}
	return blocks, nil
}

func attachmentKind(ct, modality string) string {
	switch {
	case strings.HasPrefix(ct, "image/"):
		return "image"
	case ct == "application/pdf":
		return "pdf"
	case modality == "image":
		return "image"
	case modality == "pdf":
		return "pdf"
	default:
		return ""
	}
}

func modalitySupports(modalities []string, kind string) bool {
	var aliases []string
	switch kind {
	case "image":
		aliases = []string{"image", "vision"}
	case "pdf":
		aliases = []string{"pdf", "document"}
	default:
		return false
	}
	for _, modality := range modalities {
		m := strings.ToLower(strings.TrimSpace(modality))
		for _, alias := range aliases {
			if m == alias {
				return true
			}
		}
	}
	return false
}

func binaryBlock(protocol LLMProtocol, name, ct string, data []byte) wireObject {
	encoded := base64.StdEncoding.EncodeToString(data)
	url := "data:" + ct + ";base64," + encoded
	pdf := ct == "application/pdf"
	switch protocol {
	case AnthropicMessages:
		kind := "image"
		if pdf {
			kind = "document"
		}
		return wireObject{"type": kind, "source": wireObject{"type": "base64", "media_type": ct, "data": encoded}}
	case OpenAIResponses:
		if pdf {
			return wireObject{"type": "input_file", "filename": name, "file_data": url}
		}
		return wireObject{"type": "input_image", "image_url": url}
	default:
		if pdf {
			return wireObject{"type": "file", "file": wireObject{"filename": name, "file_data": url}}
		}
		return wireObject{"type": "image_url", "image_url": wireObject{"url": url}}
	}
}
