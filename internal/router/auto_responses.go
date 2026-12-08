package router

import (
	"encoding/json"
	"errors"
)

// Normalize only the inspection copy. The upstream receives the original Responses fields.
func inspectAutoResponses(body []byte) (autoRequirements, autoHistory, error) {
	var request struct {
		Input              json.RawMessage   `json:"input"`
		Instructions       string            `json:"instructions"`
		Tools              []json.RawMessage `json:"tools"`
		ToolChoice         json.RawMessage   `json:"tool_choice"`
		ParallelToolCalls  *bool             `json:"parallel_tool_calls"`
		MaxOutputTokens    int               `json:"max_output_tokens"`
		PreviousResponseID json.RawMessage   `json:"previous_response_id"`
		Conversation       json.RawMessage   `json:"conversation"`
		Text               *struct {
			Format *struct {
				Type string `json:"type"`
			} `json:"format"`
		} `json:"text"`
	}
	invalid := errors.New("invalid Responses input for auto routing")
	if err := json.Unmarshal(body, &request); err != nil || request.MaxOutputTokens < 0 {
		return autoRequirements{}, autoHistory{}, invalid
	}
	continuation := isSet(request.PreviousResponseID) || isSet(request.Conversation)
	var input []json.RawMessage
	var text string
	if json.Unmarshal(request.Input, &text) == nil && isSet(request.Input) {
		message, err := json.Marshal(map[string]string{"role": "user", "content": text})
		if err != nil {
			return autoRequirements{}, autoHistory{}, err
		}
		input = append(input, message)
	} else if err := json.Unmarshal(request.Input, &input); err != nil && isSet(request.Input) {
		return autoRequirements{}, autoHistory{}, invalid
	}
	var messages []autoMessage
	for _, raw := range input {
		var item struct {
			Type    string          `json:"type"`
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return autoRequirements{}, autoHistory{}, invalid
		}
		switch item.Type {
		case "", "message":
			switch item.Role {
			case "user", "assistant", "system", "developer":
			default:
				return autoRequirements{}, autoHistory{}, invalid
			}
			content, err := responsesInspectionContent(item.Content)
			if err != nil {
				return autoRequirements{}, autoHistory{}, err
			}
			messages = append(messages, autoMessage{Role: item.Role, Content: content})
		case "function_call", "function_call_output":
			messages = append(messages, autoMessage{Role: "tool"})
		case "reasoning":
			messages = append(messages, autoMessage{Role: "assistant"})
		default:
			return autoRequirements{}, autoHistory{}, errors.New("unsupported Responses input type for auto routing")
		}
	}
	for _, raw := range request.Tools {
		var tool struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &tool) != nil || tool.Type != "function" {
			return autoRequirements{}, autoHistory{}, errors.New("auto routing supports only function tools")
		}
	}
	// A continuation may have no new input. It must still match an existing explicit pin.
	if continuation && len(messages) == 0 {
		messages = append(messages, autoMessage{Role: "assistant"})
	}
	inspection, err := json.Marshal(map[string]any{
		"messages": messages, "tools": request.Tools, "tool_choice": request.ToolChoice,
		"parallel_tool_calls": request.ParallelToolCalls, "max_completion_tokens": request.MaxOutputTokens,
	})
	if err != nil {
		return autoRequirements{}, autoHistory{}, err
	}
	requirements, err := inspectAutoRequest(inspection)
	if err != nil {
		return autoRequirements{}, autoHistory{}, err
	}
	requirements.continuation = continuation
	if isCompactionPrompt(request.Instructions) && !requirements.tools && !requirements.images {
		requirements.compaction = true
	}
	requirements.structured = request.Text != nil && request.Text.Format != nil && request.Text.Format.Type != "text"
	history, err := hashAutoHistory(input, false)
	if len(input) == 0 && continuation {
		err = nil
	}
	return requirements, history, err
}

func responsesInspectionContent(raw json.RawMessage) (json.RawMessage, error) {
	var text string
	if !isSet(raw) || json.Unmarshal(raw, &text) == nil {
		return raw, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, errors.New("invalid Responses content for auto routing")
	}
	for i := range parts {
		switch parts[i].Type {
		case "input_text", "output_text":
			parts[i].Type = "text"
		case "input_image":
			parts[i].Type = "image_url"
		case "refusal":
		default:
			return nil, errors.New("unsupported Responses content type for auto routing")
		}
	}
	return json.Marshal(parts)
}
