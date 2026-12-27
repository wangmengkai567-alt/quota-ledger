package metering

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/sokolovb/tokcount"

	"tally/internal/chat"
	"tally/internal/config"
)

type Counter interface {
	Count(context.Context, string) (int, error)
}

type Estimate struct {
	ContentTokens  int64
	OverheadTokens int64
	InputTokens    int64
}

type entry struct {
	counter Counter
	model   config.Model
}

type Registry struct {
	mu      sync.RWMutex
	entries map[string]entry
	errors  map[string]error
}

func New(models []config.Model) *Registry {
	registry := &Registry{entries: make(map[string]entry), errors: make(map[string]error)}
	for _, model := range models {
		if err := validate(model); err != nil {
			registry.errors[model.Name] = err
			continue
		}
		counter, err := tokcount.LoadHF(model.TokenizerPath, nil)
		if err != nil {
			registry.errors[model.Name] = fmt.Errorf("load tokenizer: %w", err)
			continue
		}
		registry.entries[model.Name] = entry{counter: counter, model: model}
	}
	return registry
}

func (r *Registry) Estimate(ctx context.Context, model string, thinking bool, messages []chat.Message) (Estimate, error) {
	r.mu.RLock()
	item, ok := r.entries[model]
	loadErr := r.errors[model]
	r.mu.RUnlock()
	if !ok {
		if loadErr != nil {
			return Estimate{}, fmt.Errorf("model %q metering unavailable: %w", model, loadErr)
		}
		return Estimate{}, fmt.Errorf("model %q is not configured", model)
	}
	var result Estimate
	for _, message := range messages {
		count, err := item.counter.Count(ctx, message.Content)
		if err != nil {
			return Estimate{}, fmt.Errorf("count message content: %w", err)
		}
		if count < 0 || int64(count) > math.MaxInt64-result.ContentTokens {
			return Estimate{}, fmt.Errorf("input estimate overflow")
		}
		result.ContentTokens += int64(count)
		switch message.Role {
		case "system":
			result.OverheadTokens = add(result.OverheadTokens, item.model.SystemOverhead)
		case "user":
			result.OverheadTokens = add(result.OverheadTokens, item.model.UserOverhead)
		case "assistant":
			result.OverheadTokens = add(result.OverheadTokens, item.model.AssistantOverhead)
		}
	}
	result.OverheadTokens = add(result.OverheadTokens, item.model.BaseOverhead)
	if thinking {
		result.OverheadTokens = add(result.OverheadTokens, item.model.ThinkingOverhead)
	}
	if result.ContentTokens > math.MaxInt64-result.OverheadTokens {
		return Estimate{}, fmt.Errorf("input estimate overflow")
	}
	result.InputTokens = result.ContentTokens + result.OverheadTokens
	return result, nil
}

func (r *Registry) Unavailable() map[string]error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make(map[string]error, len(r.errors))
	for model, err := range r.errors {
		result[model] = err
	}
	return result
}

func validate(model config.Model) error {
	if model.TokenizerPath == "" {
		return fmt.Errorf("missing tokenizer path")
	}
	values := []int64{model.BaseOverhead, model.SystemOverhead, model.UserOverhead, model.AssistantOverhead, model.ThinkingOverhead}
	for _, value := range values {
		if value < 0 {
			return fmt.Errorf("metering overhead cannot be negative")
		}
	}
	return nil
}

func add(left, right int64) int64 {
	if left > math.MaxInt64-right {
		return math.MaxInt64
	}
	return left + right
}
