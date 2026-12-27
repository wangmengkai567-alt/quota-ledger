package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

type blockingReadCloser struct {
	closed chan struct{}
	once   sync.Once
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{closed: make(chan struct{})}
}

func (r *blockingReadCloser) Read([]byte) (int, error) {
	<-r.closed
	return 0, io.ErrClosedPipe
}

func (r *blockingReadCloser) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func TestIdleReaderCancellationClosesBody(t *testing.T) {
	t.Parallel()

	body := newBlockingReadCloser()
	ctx, cancel := context.WithCancel(context.Background())
	reader := newIdleReader(ctx, body, time.Minute)
	cancel()
	buffer := make([]byte, 1)
	if _, err := reader.Read(buffer); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read() error = %v, want context.Canceled", err)
	}
	select {
	case <-body.closed:
	case <-time.After(time.Second):
		t.Fatal("body was not closed after cancellation")
	}
}

func TestIdleReaderTimeoutClosesBody(t *testing.T) {
	t.Parallel()

	body := newBlockingReadCloser()
	reader := newIdleReader(context.Background(), body, 10*time.Millisecond)
	if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, errReadIdleTimeout) {
		t.Fatalf("Read() error = %v, want errReadIdleTimeout", err)
	}
	select {
	case <-body.closed:
	case <-time.After(time.Second):
		t.Fatal("body was not closed after idle timeout")
	}
}

func TestReadLimited(t *testing.T) {
	t.Parallel()

	body := io.NopCloser(bytes.NewBufferString("12345"))
	data, err := readLimited(context.Background(), body, 5, time.Second)
	if err != nil || string(data) != "12345" {
		t.Fatalf("readLimited() = %q, %v", data, err)
	}

	body = io.NopCloser(bytes.NewBufferString("123456"))
	if _, err := readLimited(context.Background(), body, 5, time.Second); err == nil {
		t.Fatal("oversized response was accepted")
	}
}
