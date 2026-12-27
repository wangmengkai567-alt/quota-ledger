package proxy

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestParseUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		raw         string
		wantPresent bool
		wantValid   bool
		wantInput   int64
		wantOutput  int64
	}{
		{name: "missing"},
		{name: "null", raw: "null"},
		{name: "valid", raw: `{"prompt_tokens":93,"completion_tokens":75,"total_tokens":168}`, wantPresent: true, wantValid: true, wantInput: 93, wantOutput: 75},
		{name: "zero", raw: `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`, wantPresent: true, wantValid: true},
		{name: "wrong total", raw: `{"prompt_tokens":93,"completion_tokens":75,"total_tokens":169}`, wantPresent: true},
		{name: "negative", raw: `{"prompt_tokens":-1,"completion_tokens":75,"total_tokens":74}`, wantPresent: true},
		{name: "fraction", raw: `{"prompt_tokens":1.5,"completion_tokens":2,"total_tokens":3.5}`, wantPresent: true},
		{name: "string", raw: `{"prompt_tokens":"1","completion_tokens":2,"total_tokens":3}`, wantPresent: true},
		{name: "missing field", raw: `{"prompt_tokens":1,"completion_tokens":2}`, wantPresent: true},
		{name: "overflow", raw: `{"prompt_tokens":1,"completion_tokens":9223372036854775807,"total_tokens":0}`, wantPresent: true},
		{name: "malformed", raw: `{`, wantPresent: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			usage, present, valid := parseUsage(json.RawMessage(test.raw))
			if present != test.wantPresent || valid != test.wantValid {
				t.Fatalf("parseUsage() present, valid = %v, %v; want %v, %v", present, valid, test.wantPresent, test.wantValid)
			}
			if valid && (usage.InputTokens != test.wantInput || usage.OutputTokens != test.wantOutput || usage.TotalTokens != test.wantInput+test.wantOutput) {
				t.Fatalf("parseUsage() = %+v", usage)
			}
		})
	}

	raw := json.RawMessage(`{"prompt_tokens":0,"completion_tokens":9223372036854775807,"total_tokens":9223372036854775807}`)
	usage, present, valid := parseUsage(raw)
	if !present || !valid || usage.OutputTokens != math.MaxInt64 {
		t.Fatalf("maximum valid usage rejected: %+v, %v, %v", usage, present, valid)
	}
}

func TestWithoutUsagePreservesOtherEventData(t *testing.T) {
	t.Parallel()

	event := []byte("id: stream-1\r\n" +
		"data: {\"id\":\"stream-1\",\"choices\":[{\"delta\":{\"content\":\"你好🌍\"}}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\r\n")
	result, err := withoutUsage(event)
	if err != nil {
		t.Fatalf("withoutUsage() error: %v", err)
	}
	text := string(result)
	if strings.Contains(text, "usage") {
		t.Fatalf("usage remains in event: %s", text)
	}
	if !strings.Contains(text, "你好🌍") || !strings.HasPrefix(text, "id: stream-1\r\n") {
		t.Fatalf("other event data changed: %s", text)
	}
}

func TestWithoutUsageJoinsMultilineDataBeforeDecoding(t *testing.T) {
	t.Parallel()

	event := []byte("data: {\"choices\":[],\n" +
		"data: \"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2,\"total_tokens\":3}}\n")
	result, err := withoutUsage(event)
	if err != nil {
		t.Fatalf("withoutUsage() error: %v", err)
	}
	if string(result) != `data: {"choices":[]}` {
		t.Fatalf("withoutUsage() = %s", result)
	}
}

func TestWithoutUsageRejectsInvalidEvents(t *testing.T) {
	t.Parallel()

	for _, event := range []string{"data: [DONE]", "data: {", "data: null", "event: message"} {
		if _, err := withoutUsage([]byte(event)); err == nil {
			t.Fatalf("withoutUsage(%q) error = nil", event)
		}
	}
}
