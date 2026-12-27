package mockupstream

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type Settings struct {
	Scenario     string `json:"scenario"`
	ChunkDelayMS int    `json:"chunk_delay_ms"`
	ChunkBytes   int    `json:"chunk_bytes"`
}

type LastRequest struct {
	Model                 string `json:"model"`
	Stream                bool   `json:"stream"`
	IncludeUsage          bool   `json:"include_usage"`
	MaxCompletionTokens   int64  `json:"max_completion_tokens"`
	MaxTokens             int64  `json:"max_tokens"`
	ThinkingType          string `json:"thinking_type"`
	AuthorizationAccepted bool   `json:"authorization_accepted"`
	CustomData            string `json:"custom_data"`
	IdempotencyForwarded  bool   `json:"idempotency_forwarded"`
}

type Stats struct {
	Requests      int64       `json:"requests"`
	Cancellations int64       `json:"cancellations"`
	Active        int64       `json:"active"`
	LastRequest   LastRequest `json:"last_request"`
}

type Handler struct {
	http.Handler
	apiKey        string
	settings      atomic.Pointer[Settings]
	requests      atomic.Int64
	cancellations atomic.Int64
	active        atomic.Int64
	mu            sync.RWMutex
	last          LastRequest
}

func New(apiKey string, settings Settings) *Handler {
	handler := &Handler{apiKey: apiKey}
	handler.settings.Store(&settings)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", handler.completions)
	mux.HandleFunc("POST /__mock/config", handler.configure)
	mux.HandleFunc("GET /__mock/stats", handler.stats)
	mux.HandleFunc("POST /__mock/reset", func(w http.ResponseWriter, _ *http.Request) {
		handler.requests.Store(0)
		handler.cancellations.Store(0)
		handler.mu.Lock()
		handler.last = LastRequest{}
		handler.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	handler.Handler = mux
	return handler
}

func (h *Handler) completions(w http.ResponseWriter, r *http.Request) {
	h.requests.Add(1)
	h.active.Add(1)
	defer h.active.Add(-1)
	defer func() {
		if r.Context().Err() != nil {
			h.cancellations.Add(1)
		}
	}()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeMockError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var request struct {
		Model               string `json:"model"`
		Stream              bool   `json:"stream"`
		MaxCompletionTokens int64  `json:"max_completion_tokens"`
		MaxTokens           int64  `json:"max_tokens"`
		Thinking            struct {
			Type string `json:"type"`
		} `json:"thinking"`
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if json.Unmarshal(body, &request) != nil {
		writeMockError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	last := LastRequest{
		Model: request.Model, Stream: request.Stream, IncludeUsage: request.StreamOptions.IncludeUsage,
		MaxCompletionTokens: request.MaxCompletionTokens,
		MaxTokens:           request.MaxTokens, ThinkingType: request.Thinking.Type,
		AuthorizationAccepted: r.Header.Get("Authorization") == "Bearer "+h.apiKey,
		CustomData:            r.Header.Get("X-DashScope-Custom-Data"),
		IdempotencyForwarded:  r.Header.Get("Idempotency-Key") != "",
	}
	h.mu.Lock()
	h.last = last
	h.mu.Unlock()
	settings := *h.settings.Load()
	if settings.Scenario == "slow-headers" {
		if !sleep(r, time.Duration(settings.ChunkDelayMS)*time.Millisecond) {
			return
		}
	}
	w.Header().Set("x-request-id", "mock-upstream-"+strconv.FormatInt(h.requests.Load(), 10))
	if !request.Stream {
		h.writeJSON(w, settings)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	if !ok {
		return
	}
	events := streamEvents(settings.Scenario)
	for index, event := range events {
		if !writePieces(r, w, flusher, []byte(event), settings) {
			return
		}
		if index == 0 {
			switch settings.Scenario {
			case "disconnect":
				panic(http.ErrAbortHandler)
			case "hold":
				<-r.Context().Done()
				return
			}
		}
	}
}

func (h *Handler) writeJSON(w http.ResponseWriter, settings Settings) {
	response := map[string]any{
		"id": "chatcmpl-mock-json", "object": "chat.completion", "created": time.Now().Unix(), "model": "mock-qwen",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": "你好，世界🌍", "reasoning_content": "思考🙂"},
		}},
	}
	if settings.Scenario != "no-usage" {
		response["usage"] = map[string]any{"prompt_tokens": 12, "completion_tokens": 9, "total_tokens": 21}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func streamEvents(scenario string) []string {
	events := []string{
		"data: {\"id\":\"chatcmpl-mock-stream\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"mock-qwen\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"chatcmpl-mock-stream\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"mock-qwen\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"思考🙂\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"chatcmpl-mock-stream\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"mock-qwen\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好，\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"chatcmpl-mock-stream\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"mock-qwen\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"世界🌍\"},\"finish_reason\":\"stop\"}]}\n\n",
	}
	if scenario == "usage-with-content" {
		events[len(events)-1] = "data: {\"id\":\"chatcmpl-mock-stream\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"mock-qwen\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"世界🌍\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":9,\"total_tokens\":21}}\n\n"
	} else if scenario != "no-usage" {
		usage := "\"prompt_tokens\":12,\"completion_tokens\":9,\"total_tokens\":21"
		if scenario == "invalid-usage" {
			usage = "\"prompt_tokens\":12,\"completion_tokens\":9,\"total_tokens\":22"
		}
		events = append(events, "data: {\"id\":\"chatcmpl-mock-stream\",\"object\":\"chat.completion.chunk\",\"created\":1760000000,\"model\":\"mock-qwen\",\"choices\":[],\"usage\":{"+usage+"}}\n\n")
	}
	if scenario != "no-done" {
		events = append(events, "data: [DONE]\n\n")
	}
	return events
}

func writePieces(r *http.Request, w http.ResponseWriter, flusher http.Flusher, data []byte, settings Settings) bool {
	width := settings.ChunkBytes
	if width <= 0 {
		width = len(data)
	}
	for offset := 0; offset < len(data); {
		if !sleep(r, time.Duration(settings.ChunkDelayMS)*time.Millisecond) {
			return false
		}
		end := offset + width
		if end > len(data) {
			end = len(data)
		}
		if _, err := w.Write(data[offset:end]); err != nil {
			return false
		}
		flusher.Flush()
		offset = end
	}
	return true
}

func sleep(r *http.Request, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func (h *Handler) configure(w http.ResponseWriter, r *http.Request) {
	var settings Settings
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&settings); err != nil {
		writeMockError(w, http.StatusBadRequest, "invalid mock settings")
		return
	}
	if settings.ChunkDelayMS < 0 || settings.ChunkDelayMS > 60000 || settings.ChunkBytes < 0 {
		writeMockError(w, http.StatusBadRequest, "invalid chunk settings")
		return
	}
	switch settings.Scenario {
	case "normal", "no-usage", "invalid-usage", "usage-with-content", "no-done", "disconnect", "hold", "slow-headers":
	default:
		writeMockError(w, http.StatusBadRequest, "unknown mock scenario")
		return
	}
	h.settings.Store(&settings)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(settings)
}

func (h *Handler) stats(w http.ResponseWriter, _ *http.Request) {
	h.mu.RLock()
	last := h.last
	h.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Stats{
		Requests: h.requests.Load(), Cancellations: h.cancellations.Load(),
		Active: h.active.Load(), LastRequest: last,
	})
}

func writeMockError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "{\"error\":{\"message\":%q}}", message)
}
