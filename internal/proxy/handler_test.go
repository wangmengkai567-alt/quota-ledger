package proxy

import (
	"math"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReserveTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		values  []int64
		want    int64
		wantErr bool
	}{
		{name: "valid", values: []int64{10, 20, 30}, want: 60},
		{name: "single", values: []int64{1}, want: 1},
		{name: "empty", wantErr: true},
		{name: "zero", values: []int64{0, 0}, wantErr: true},
		{name: "negative", values: []int64{1, -1}, wantErr: true},
		{name: "overflow", values: []int64{math.MaxInt64, 1}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := reserveTokens(test.values...)
			if (err != nil) != test.wantErr {
				t.Fatalf("reserveTokens() error = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("reserveTokens() = %d, want %d", got, test.want)
			}
		})
	}
}

func TestRequestIdempotencyKey(t *testing.T) {
	t.Parallel()

	request := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	request.Header.Set("Idempotency-Key", "  request-123  ")
	key, err := requestIdempotencyKey(request)
	if err != nil || key == nil || *key != "request-123" {
		t.Fatalf("requestIdempotencyKey() = %v, %v", key, err)
	}

	request.Header.Set("Idempotency-Key", strings.Repeat("x", 256))
	if _, err := requestIdempotencyKey(request); err == nil {
		t.Fatal("256-byte idempotency key was accepted")
	}

	request.Header.Set("Idempotency-Key", "   ")
	key, err = requestIdempotencyKey(request)
	if err != nil || key != nil {
		t.Fatalf("blank idempotency key = %v, %v; want nil, nil", key, err)
	}
}
