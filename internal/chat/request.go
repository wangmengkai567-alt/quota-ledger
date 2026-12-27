package chat

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

type Message struct {
	Role    string
	Content string
}

type Request struct {
	Model          string
	Messages       []Message
	Stream         bool
	EnableThinking bool
	ThinkingSet    bool
	UsageRequested bool
	OutputTokens   int64
	Digest         string
	Body           []byte
}

func Parse(body []byte, defaultOutput, maxOutput int64) (Request, error) {
	if !utf8.Valid(body) {
		return Request{}, errors.New("request body must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return Request{}, fmt.Errorf("invalid JSON: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return Request{}, errors.New("request body must contain one JSON object")
	}
	if fields == nil {
		return Request{}, errors.New("request body must be a JSON object")
	}

	allowed := map[string]bool{
		"model": true, "messages": true, "stream": true, "max_tokens": true,
		"max_completion_tokens": true, "temperature": true, "top_p": true,
		"n": true, "stop": true, "presence_penalty": true, "frequency_penalty": true,
		"logit_bias": true, "seed": true, "stream_options": true,
		"enable_thinking": true, "thinking": true, "response_format": true, "user": true,
	}
	for name := range fields {
		if !allowed[name] {
			return Request{}, fmt.Errorf("unsupported request field %q", name)
		}
	}
	for _, name := range []string{"tools", "tool_choice", "tool_calls", "modalities", "audio"} {
		if _, ok := fields[name]; ok {
			return Request{}, errors.New("tool calls and multimodal requests are not supported")
		}
	}

	model, ok := fields["model"].(string)
	if !ok || strings.TrimSpace(model) == "" {
		return Request{}, errors.New("model must be a non-empty string")
	}
	messages, err := parseMessages(fields["messages"])
	if err != nil {
		return Request{}, err
	}
	stream, err := optionalBool(fields, "stream")
	if err != nil {
		return Request{}, err
	}
	thinking, err := optionalBool(fields, "enable_thinking")
	if err != nil {
		return Request{}, err
	}
	_, thinkingSet := fields["enable_thinking"]
	if value, exists := fields["thinking"]; exists {
		if thinkingSet {
			return Request{}, errors.New("enable_thinking and thinking cannot both be set")
		}
		options, ok := value.(map[string]any)
		if !ok || len(options) != 1 {
			return Request{}, errors.New("thinking must be an object containing only type")
		}
		kind, ok := options["type"].(string)
		if !ok || (kind != "enabled" && kind != "disabled") {
			return Request{}, errors.New("thinking.type must be enabled or disabled")
		}
		thinking = kind == "enabled"
		thinkingSet = true
		delete(fields, "thinking")
	}
	if thinkingSet {
		fields["enable_thinking"] = thinking
	}
	if n, exists := fields["n"]; exists {
		number, ok := n.(json.Number)
		if !ok || number.String() != "1" {
			return Request{}, errors.New("only a single candidate is supported")
		}
	}
	if _, hasLegacy := fields["max_tokens"]; hasLegacy {
		if _, hasModern := fields["max_completion_tokens"]; hasModern {
			return Request{}, errors.New("max_tokens and max_completion_tokens cannot both be set")
		}
	}
	output := defaultOutput
	for _, name := range []string{"max_completion_tokens", "max_tokens"} {
		if value, exists := fields[name]; exists {
			number, ok := value.(json.Number)
			if !ok {
				return Request{}, fmt.Errorf("%s must be an integer", name)
			}
			output, err = number.Int64()
			if err != nil || output <= 0 || output > maxOutput {
				return Request{}, fmt.Errorf("%s must be between 1 and %d", name, maxOutput)
			}
		}
	}
	if output <= 0 || output > maxOutput {
		return Request{}, errors.New("invalid configured output token limit")
	}
	delete(fields, "max_tokens")
	fields["max_completion_tokens"] = output
	canonical, err := json.Marshal(fields)
	if err != nil {
		return Request{}, fmt.Errorf("canonicalize request: %w", err)
	}
	digest := sha256.Sum256(canonical)
	usageRequested := false
	if stream {
		streamOptions, ok := fields["stream_options"].(map[string]any)
		if !ok {
			if value, exists := fields["stream_options"]; exists && value != nil {
				return Request{}, errors.New("stream_options must be an object")
			}
			streamOptions = make(map[string]any)
		}
		if value, exists := streamOptions["include_usage"]; exists {
			var valid bool
			usageRequested, valid = value.(bool)
			if !valid {
				return Request{}, errors.New("stream_options.include_usage must be a boolean")
			}
		}
		streamOptions["include_usage"] = true
		fields["stream_options"] = streamOptions
	} else {
		delete(fields, "stream_options")
	}
	normalized, err := json.Marshal(fields)
	if err != nil {
		return Request{}, fmt.Errorf("normalize request: %w", err)
	}
	return Request{
		Model: model, Messages: messages, Stream: stream, EnableThinking: thinking, ThinkingSet: thinkingSet,
		UsageRequested: usageRequested, OutputTokens: output,
		Digest: fmt.Sprintf("%x", digest), Body: normalized,
	}, nil
}

func (r Request) UpstreamBody(provider string) ([]byte, error) {
	if provider != "whu" {
		return r.Body, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(r.Body))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return nil, fmt.Errorf("adapt WHU request: %w", err)
	}
	delete(fields, "max_completion_tokens")
	fields["max_tokens"] = r.OutputTokens
	delete(fields, "enable_thinking")
	if r.ThinkingSet {
		kind := "disabled"
		if r.EnableThinking {
			kind = "enabled"
		}
		fields["thinking"] = map[string]any{"type": kind}
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("adapt WHU request: %w", err)
	}
	return body, nil
}

func parseMessages(value any) ([]Message, error) {
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return nil, errors.New("messages must be a non-empty array")
	}
	messages := make([]Message, 0, len(items))
	for _, item := range items {
		fields, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New("each message must be an object")
		}
		for name := range fields {
			if name != "role" && name != "content" {
				return nil, fmt.Errorf("unsupported message field %q", name)
			}
		}
		role, roleOK := fields["role"].(string)
		content, contentOK := fields["content"].(string)
		if !roleOK || !contentOK {
			return nil, errors.New("message role and string content are required; multimodal content is not supported")
		}
		switch role {
		case "system", "user", "assistant":
		default:
			return nil, fmt.Errorf("unsupported message role %q", role)
		}
		messages = append(messages, Message{Role: role, Content: content})
	}
	return messages, nil
}

func optionalBool(fields map[string]any, name string) (bool, error) {
	value, exists := fields[name]
	if !exists {
		return false, nil
	}
	result, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", name)
	}
	return result, nil
}
