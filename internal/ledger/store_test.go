package ledger

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestValidUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		usage Usage
		want  bool
	}{
		{name: "zero", usage: Usage{}, want: true},
		{name: "valid", usage: Usage{InputTokens: 93, OutputTokens: 75, TotalTokens: 168}, want: true},
		{name: "maximum", usage: Usage{OutputTokens: math.MaxInt64, TotalTokens: math.MaxInt64}, want: true},
		{name: "negative input", usage: Usage{InputTokens: -1, TotalTokens: -1}},
		{name: "negative output", usage: Usage{OutputTokens: -1, TotalTokens: -1}},
		{name: "negative total", usage: Usage{TotalTokens: -1}},
		{name: "wrong total", usage: Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 4}},
		{name: "overflow", usage: Usage{InputTokens: 1, OutputTokens: math.MaxInt64, TotalTokens: math.MinInt64}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := validUsage(test.usage); got != test.want {
				t.Fatalf("validUsage(%+v) = %v, want %v", test.usage, got, test.want)
			}
		})
	}
}

func TestValidateEvidence(t *testing.T) {
	t.Parallel()

	valid := Evidence{
		AttemptID: "attempt", Provider: "mock", ProviderAccountScope: "local",
		Model: "mock-qwen", ProviderRequestID: "upstream", Source: "provider_audit",
		RecordedAt: time.Now(), Usage: Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3},
	}
	if err := validateEvidence(valid); err != nil {
		t.Fatalf("valid evidence rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Evidence)
	}{
		{name: "empty attempt", mutate: func(e *Evidence) { e.AttemptID = "" }},
		{name: "untrimmed provider", mutate: func(e *Evidence) { e.Provider = " mock " }},
		{name: "unsupported source", mutate: func(e *Evidence) { e.Source = "manual" }},
		{name: "missing timestamp", mutate: func(e *Evidence) { e.RecordedAt = time.Time{} }},
		{name: "wrong total", mutate: func(e *Evidence) { e.TotalTokens = 4 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			evidence := valid
			test.mutate(&evidence)
			if err := validateEvidence(evidence); !errors.Is(err, ErrInvalidEvidence) {
				t.Fatalf("validateEvidence() error = %v, want ErrInvalidEvidence", err)
			}
		})
	}
}
