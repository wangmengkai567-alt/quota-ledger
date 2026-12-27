package chat

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParseNormalizesEquivalentRequests(t *testing.T) {
	t.Parallel()

	legacy := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"你好"}],"max_tokens":64,"thinking":{"type":"enabled"}}`)
	modern := []byte(`{"max_completion_tokens":64,"enable_thinking":true,"messages":[{"content":"你好","role":"user"}],"model":"deepseek-flash"}`)
	first, err := Parse(legacy, 1024, 32768)
	if err != nil {
		t.Fatalf("Parse(legacy) error: %v", err)
	}
	second, err := Parse(modern, 1024, 32768)
	if err != nil {
		t.Fatalf("Parse(modern) error: %v", err)
	}
	if first.Digest != second.Digest {
		t.Fatalf("equivalent requests have different digests: %q != %q", first.Digest, second.Digest)
	}
	if string(first.Body) != string(second.Body) {
		t.Fatalf("equivalent requests have different bodies:\n%s\n%s", first.Body, second.Body)
	}
	if !first.EnableThinking || !first.ThinkingSet || first.OutputTokens != 64 {
		t.Fatalf("unexpected normalized request: %+v", first)
	}
}

func TestParseStreamUsageAndProviderAdaptation(t *testing.T) {
	t.Parallel()

	request, err := Parse([]byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hello"}],"stream":true,"stream_options":{"include_usage":false},"enable_thinking":false,"max_completion_tokens":128}`), 1024, 32768)
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	if request.UsageRequested {
		t.Fatal("UsageRequested = true, want false")
	}
	var normalized map[string]any
	if err := json.Unmarshal(request.Body, &normalized); err != nil {
		t.Fatalf("unmarshal normalized body: %v", err)
	}
	options := normalized["stream_options"].(map[string]any)
	if options["include_usage"] != true {
		t.Fatalf("upstream include_usage = %v, want true", options["include_usage"])
	}

	whu, err := request.UpstreamBody("whu")
	if err != nil {
		t.Fatalf("UpstreamBody(whu) error: %v", err)
	}
	var adapted map[string]any
	if err := json.Unmarshal(whu, &adapted); err != nil {
		t.Fatalf("unmarshal WHU body: %v", err)
	}
	if _, exists := adapted["max_completion_tokens"]; exists {
		t.Fatal("WHU body retains max_completion_tokens")
	}
	if _, exists := adapted["enable_thinking"]; exists {
		t.Fatal("WHU body retains enable_thinking")
	}
	if adapted["max_tokens"] != float64(128) {
		t.Fatalf("WHU max_tokens = %v, want 128", adapted["max_tokens"])
	}
	thinking := adapted["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Fatalf("WHU thinking.type = %v, want disabled", thinking["type"])
	}

	bailian, err := request.UpstreamBody("bailian")
	if err != nil {
		t.Fatalf("UpstreamBody(bailian) error: %v", err)
	}
	if string(bailian) != string(request.Body) {
		t.Fatal("non-WHU upstream body was modified")
	}
}

func TestParseNonStreamRemovesStreamOptions(t *testing.T) {
	t.Parallel()

	request, err := Parse([]byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"hello"}],"stream_options":{"include_usage":true}}`), 64, 128)
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	if strings.Contains(string(request.Body), "stream_options") {
		t.Fatalf("non-stream body contains stream_options: %s", request.Body)
	}
	if request.OutputTokens != 64 {
		t.Fatalf("OutputTokens = %d, want default 64", request.OutputTokens)
	}
}

func TestParseRejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body []byte
	}{
		{name: "invalid UTF-8", body: []byte{0xff}},
		{name: "null object", body: []byte(`null`)},
		{name: "trailing JSON", body: []byte(`{"model":"mock-qwen","messages":[]} {}`)},
		{name: "unknown field", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"unknown":true}`)},
		{name: "tools", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"tools":[]}`)},
		{name: "multimodal", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":[]}]}`)},
		{name: "empty messages", body: []byte(`{"model":"mock-qwen","messages":[]}`)},
		{name: "unsupported role", body: []byte(`{"model":"mock-qwen","messages":[{"role":"tool","content":"x"}]}`)},
		{name: "message field", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x","name":"n"}]}`)},
		{name: "multiple candidates", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"n":2}`)},
		{name: "fractional candidates", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"n":1.0}`)},
		{name: "dual output limits", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"max_tokens":1,"max_completion_tokens":1}`)},
		{name: "fractional output limit", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"max_tokens":1.5}`)},
		{name: "zero output limit", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"max_tokens":0}`)},
		{name: "excess output limit", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"max_tokens":129}`)},
		{name: "conflicting thinking fields", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"enable_thinking":true,"thinking":{"type":"enabled"}}`)},
		{name: "invalid thinking object", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"thinking":{"type":"auto"}}`)},
		{name: "invalid stream options", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":false}`)},
		{name: "invalid usage flag", body: []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}],"stream":true,"stream_options":{"include_usage":"yes"}}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(test.body, 64, 128); err == nil {
				t.Fatal("Parse() error = nil, want rejection")
			}
		})
	}
}

func TestParseDigestUsesFinalNormalizedBody(t *testing.T) {
	t.Parallel()

	bodies := []string{
		`{"model":"mock-qwen","messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"mock-qwen","messages":[{"role":"user","content":"hello"}],"stream_options":{"include_usage":true}}`,
		`{"model":"mock-qwen","messages":[{"role":"user","content":"hello"}],"stream_options":{"custom":1}}`,
	}
	wantDigest := ""
	wantBody := ""
	for _, body := range bodies {
		request, err := Parse([]byte(body), 64, 128)
		if err != nil {
			t.Fatalf("Parse() error: %v", err)
		}
		sum := sha256.Sum256(request.Body)
		if request.Digest != fmt.Sprintf("%x", sum) {
			t.Fatalf("Digest = %s, want SHA-256 of Body %s", request.Digest, fmt.Sprintf("%x", sum))
		}
		if wantBody == "" {
			wantBody, wantDigest = string(request.Body), request.Digest
			continue
		}
		if string(request.Body) != wantBody || request.Digest != wantDigest {
			t.Fatalf("equivalent upstream bodies have different digests: %s != %s", request.Digest, wantDigest)
		}
	}
}

func TestParseRejectsInvalidConfiguredDefault(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"mock-qwen","messages":[{"role":"user","content":"x"}]}`)
	for _, limits := range [][2]int64{{0, 128}, {129, 128}} {
		if _, err := Parse(body, limits[0], limits[1]); err == nil {
			t.Fatalf("Parse(default=%d, max=%d) error = nil", limits[0], limits[1])
		}
	}
}
