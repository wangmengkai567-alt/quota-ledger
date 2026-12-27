package metering

import (
	"context"
	"errors"
	"math"
	"testing"

	"tally/internal/chat"
	"tally/internal/config"
)

type counterFunc func(context.Context, string) (int, error)

func (f counterFunc) Count(ctx context.Context, text string) (int, error) {
	return f(ctx, text)
}

func TestEstimate(t *testing.T) {
	t.Parallel()

	model := config.Model{
		Name: "test", BaseOverhead: 3, SystemOverhead: 4,
		UserOverhead: 5, AssistantOverhead: 6, ThinkingOverhead: 7,
	}
	registry := &Registry{
		entries: map[string]entry{
			model.Name: {
				model: model,
				counter: counterFunc(func(_ context.Context, text string) (int, error) {
					return len(text), nil
				}),
			},
		},
		errors: make(map[string]error),
	}
	messages := []chat.Message{{Role: "system", Content: "ab"}, {Role: "user", Content: "cde"}, {Role: "assistant", Content: "f"}}
	estimate, err := registry.Estimate(context.Background(), "test", true, messages)
	if err != nil {
		t.Fatalf("Estimate() error: %v", err)
	}
	if estimate.ContentTokens != 6 || estimate.OverheadTokens != 25 || estimate.InputTokens != 31 {
		t.Fatalf("Estimate() = %+v, want content 6, overhead 25, input 31", estimate)
	}

	estimate, err = registry.Estimate(context.Background(), "test", false, messages[:1])
	if err != nil {
		t.Fatalf("Estimate() error: %v", err)
	}
	if estimate.ContentTokens != 2 || estimate.OverheadTokens != 7 || estimate.InputTokens != 9 {
		t.Fatalf("Estimate() = %+v, want content 2, overhead 7, input 9", estimate)
	}
}

func TestEstimateErrors(t *testing.T) {
	t.Parallel()

	loadErr := errors.New("load failed")
	countErr := errors.New("count failed")
	registry := &Registry{
		entries: map[string]entry{
			"count-error": {
				model: config.Model{Name: "count-error"},
				counter: counterFunc(func(context.Context, string) (int, error) {
					return 0, countErr
				}),
			},
			"overflow": {
				model: config.Model{Name: "overflow"},
				counter: counterFunc(func(context.Context, string) (int, error) {
					return math.MaxInt, nil
				}),
			},
		},
		errors: map[string]error{"load-error": loadErr},
	}
	messages := []chat.Message{{Role: "user", Content: "x"}}
	if _, err := registry.Estimate(context.Background(), "missing", false, messages); err == nil {
		t.Fatal("missing model was accepted")
	}
	if _, err := registry.Estimate(context.Background(), "load-error", false, messages); !errors.Is(err, loadErr) {
		t.Fatalf("load error = %v", err)
	}
	if _, err := registry.Estimate(context.Background(), "count-error", false, messages); !errors.Is(err, countErr) {
		t.Fatalf("count error = %v", err)
	}
	if _, err := registry.Estimate(context.Background(), "overflow", false, []chat.Message{{Role: "user", Content: "a"}, {Role: "user", Content: "b"}}); err == nil {
		t.Fatal("content overflow was accepted")
	}

	unavailable := registry.Unavailable()
	unavailable["new"] = errors.New("new")
	if _, exists := registry.Unavailable()["new"]; exists {
		t.Fatal("Unavailable() returned the internal error map")
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	if err := validate(config.Model{}); err == nil {
		t.Fatal("empty tokenizer path was accepted")
	}
	if err := validate(config.Model{TokenizerPath: "tokenizer.json", UserOverhead: -1}); err == nil {
		t.Fatal("negative overhead was accepted")
	}
	if err := validate(config.Model{TokenizerPath: "tokenizer.json"}); err != nil {
		t.Fatalf("valid model rejected: %v", err)
	}
}

func TestBundledTokenizersLoad(t *testing.T) {
	t.Parallel()

	for _, model := range []config.Model{
		{Name: "qwen", TokenizerPath: "../../assets/tokenizers/qwen3.8-flash/tokenizer.json"},
		{Name: "deepseek", TokenizerPath: "../../assets/tokenizers/deepseek-flash/tokenizer.json"},
	} {
		model := model
		t.Run(model.Name, func(t *testing.T) {
			t.Parallel()
			registry := New([]config.Model{model})
			if unavailable := registry.Unavailable(); len(unavailable) != 0 {
				t.Fatalf("bundled tokenizer unavailable: %v", unavailable)
			}
			estimate, err := registry.Estimate(context.Background(), model.Name, false, []chat.Message{{Role: "user", Content: "你好，Tally！"}})
			if err != nil {
				t.Fatalf("Estimate() error: %v", err)
			}
			if estimate.ContentTokens <= 0 {
				t.Fatalf("ContentTokens = %d, want positive", estimate.ContentTokens)
			}
		})
	}
}
