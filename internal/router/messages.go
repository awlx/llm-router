package router

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const countPath = "/v1/messages/count_tokens"

func isMessagesPath(path string) bool { return path == "/v1/messages" || path == countPath }

type object = map[string]any

type messagesRequest struct {
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	MaxTokens   int      `json:"max_tokens"`
	Stream      bool     `json:"stream"`
	Temperature *float64 `json:"temperature"`
	TopP        *float64 `json:"top_p"`
	TopK        *int     `json:"top_k"`
	Stop        []string `json:"stop_sequences"`
	Tools       []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Schema      json.RawMessage `json:"input_schema"`
	} `json:"tools"`
	Choice *struct {
		Type            string `json:"type"`
		Name            string `json:"name"`
		DisableParallel bool   `json:"disable_parallel_tool_use"`
	} `json:"tool_choice"`
	Thinking *struct {
		Type   string `json:"type"`
		Budget int    `json:"budget_tokens"`
	} `json:"thinking"`
	Output *struct {
		Effort string `json:"effort"`
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	} `json:"output_config"`
}

type messageBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
	ToolID   string          `json:"tool_use_id"`
	Content  json.RawMessage `json:"content"`
	IsError  bool            `json:"is_error"`
	Source   struct {
		Type  string `json:"type"`
		Media string `json:"media_type"`
		Data  string `json:"data"`
	} `json:"source"`
}

func contentBlocks(raw json.RawMessage) ([]messageBlock, error) {
	if len(raw) > 0 && raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			return []messageBlock{{Type: "text", Text: text}}, nil
		}
	}
	var blocks []messageBlock
	if json.Unmarshal(raw, &blocks) != nil || len(blocks) == 0 {
		return nil, errors.New("expected text or a nonempty content block array")
	}
	return blocks, nil
}

func textBlocks(raw json.RawMessage) (string, error) {
	blocks, err := contentBlocks(raw)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, b := range blocks {
		if b.Type != "text" {
			return "", errors.New("expected text blocks")
		}
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n"), nil
}

func imagePart(b messageBlock) (object, error) {
	s := b.Source
	switch s.Media {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return nil, errors.New("unsupported image media type")
	}
	if s.Type != "base64" || s.Data == "" {
		return nil, errors.New("only inline base64 images are supported")
	}
	if _, err := base64.StdEncoding.DecodeString(s.Data); err != nil {
		return nil, errors.New("invalid base64 image")
	}
	return object{"type": "image_url", "image_url": object{"url": "data:" + s.Media + ";base64," + s.Data}}, nil
}

func appendMessage(out []object, role string, raw json.RawMessage) ([]object, error) {
	if role != "user" && role != "assistant" {
		return nil, errors.New("expected user or assistant role")
	}
	blocks, err := contentBlocks(raw)
	if err != nil {
		return nil, err
	}
	var parts, calls []object
	var reasoning strings.Builder
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, object{"type": "text", "text": b.Text})
		case "image":
			if role != "user" {
				return nil, errors.New("images require user role")
			}
			part, err := imagePart(b)
			if err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case "thinking":
			if role != "assistant" {
				return nil, errors.New("thinking requires assistant role")
			}
			reasoning.WriteString(b.Thinking)
		case "tool_use":
			if role != "assistant" || b.ID == "" || b.Name == "" || len(b.Input) == 0 || b.Input[0] != '{' {
				return nil, errors.New("invalid tool_use")
			}
			calls = append(calls, object{"type": "function", "id": b.ID, "function": object{"name": b.Name, "arguments": string(b.Input)}})
		case "tool_result":
			if role != "user" || b.ToolID == "" || len(parts) > 0 {
				return nil, errors.New("tool_result must start a user turn and reference a tool_use")
			}
			var result string
			if len(b.Content) > 0 {
				result, err = textBlocks(b.Content)
				if err != nil {
					return nil, err
				}
			}
			if b.IsError {
				result = "Error: " + result
			}
			out = append(out, object{"role": "tool", "tool_call_id": b.ToolID, "content": result})
		default:
			return nil, fmt.Errorf("unsupported content block %q", b.Type)
		}
	}
	if len(parts) == 0 && len(calls) == 0 && reasoning.Len() == 0 {
		return out, nil
	}
	m := object{"role": role, "content": nil}
	if len(parts) == 1 && parts[0]["type"] == "text" {
		m["content"] = parts[0]["text"]
	} else if len(parts) > 0 {
		m["content"] = parts
	}
	if len(calls) > 0 {
		m["tool_calls"] = calls
	}
	if reasoning.Len() > 0 {
		m["reasoning_content"] = reasoning.String()
	}
	return append(out, m), nil
}

func (r messagesRequest) chat(model string) (object, error) {
	var messages []object
	if isSet(r.System) {
		text, err := textBlocks(r.System)
		if err != nil {
			return nil, err
		}
		messages = append(messages, object{"role": "system", "content": text})
	}
	for _, m := range r.Messages {
		var err error
		messages, err = appendMessage(messages, m.Role, m.Content)
		if err != nil {
			return nil, err
		}
	}
	chat := object{"model": model, "messages": messages}
	var tools []object
	for _, t := range r.Tools {
		if t.Name == "" || len(t.Schema) == 0 || t.Schema[0] != '{' {
			return nil, errors.New("expected a custom tool with name and input_schema")
		}
		tools = append(tools, object{"type": "function", "function": object{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
	}
	if len(tools) > 0 {
		chat["tools"] = tools
	}
	if t := r.Choice; t != nil {
		switch t.Type {
		case "auto", "none":
			chat["tool_choice"] = t.Type
		case "any":
			chat["tool_choice"] = "required"
		case "tool":
			if t.Name == "" {
				return nil, errors.New("tool_choice needs a name")
			}
			chat["tool_choice"] = object{"type": "function", "function": object{"name": t.Name}}
		default:
			return nil, errors.New("unsupported tool_choice")
		}
		if t.DisableParallel {
			chat["parallel_tool_calls"] = false
		}
	}
	if t := r.Thinking; t != nil {
		switch t.Type {
		case "enabled", "adaptive":
			chat["reasoning_effort"] = "high"
			if t.Budget > 0 {
				chat["thinking_budget"] = t.Budget
			}
		case "disabled":
			chat["reasoning_effort"] = "none"
		default:
			return nil, errors.New("invalid thinking type")
		}
	}
	if o := r.Output; o != nil {
		if o.Effort != "" {
			chat["reasoning_effort"] = o.Effort
		}
		if f := o.Format; f != nil {
			if f.Type != "json_schema" || len(f.Schema) == 0 || f.Schema[0] != '{' {
				return nil, errors.New("invalid output format")
			}
			chat["response_format"] = object{"type": "json_schema", "json_schema": object{"name": "output", "schema": f.Schema}}
		}
	}
	return chat, nil
}

func translateMessages(raw []byte, model string, count bool) ([]byte, bool, int, error) {
	var req messagesRequest
	if !validJobModel(raw, model) || json.Unmarshal(raw, &req) != nil || len(req.Messages) == 0 || (!count && req.MaxTokens < 1) {
		return nil, false, 0, errors.New("expected model, nonempty messages and positive max_tokens for generation")
	}
	chat, err := req.chat(model)
	if err != nil {
		return nil, false, 0, err
	}
	// Count input only. A local estimate never sends prompts to an inference backend.
	size := utf8.RuneCount(req.System)
	for _, m := range req.Messages {
		size += utf8.RuneCount(m.Content) + 12
	}
	for _, tool := range req.Tools {
		size += utf8.RuneCountInString(tool.Name+tool.Description) + utf8.RuneCount(tool.Schema)
	}
	estimate := (size + 3) / 4
	if count {
		return nil, false, estimate, nil
	}
	chat["max_tokens"] = req.MaxTokens
	chat["stream"] = req.Stream
	if req.Stream {
		chat["stream_options"] = object{"include_usage": true}
	}
	if req.Temperature != nil {
		chat["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		chat["top_p"] = *req.TopP
	}
	if req.TopK != nil {
		chat["top_k"] = *req.TopK
	}
	if len(req.Stop) > 0 {
		chat["stop"] = req.Stop
	}
	body, err := marshalJSONNoEscapeHTML(chat)
	return body, req.Stream, estimate, err
}
