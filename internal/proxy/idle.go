package proxy

import (
	"context"
	"errors"
	"io"
	"time"
)

var errReadIdleTimeout = errors.New("upstream read idle timeout")

type readResult struct {
	data []byte
	err  error
}

type idleReader struct {
	ctx        context.Context
	body       io.ReadCloser
	idle       time.Duration
	results    chan readResult
	pending    []byte
	pendingErr error
}

func newIdleReader(ctx context.Context, body io.ReadCloser, idle time.Duration) *idleReader {
	reader := &idleReader{ctx: ctx, body: body, idle: idle, results: make(chan readResult, 1)}
	go reader.pump()
	return reader
}

func (r *idleReader) pump() {
	defer close(r.results)
	for {
		buffer := make([]byte, 32*1024)
		n, err := r.body.Read(buffer)
		result := readResult{data: buffer[:n], err: err}
		select {
		case r.results <- result:
		case <-r.ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func (r *idleReader) Read(p []byte) (int, error) {
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	if r.pendingErr != nil {
		return 0, r.pendingErr
	}
	timer := time.NewTimer(r.idle)
	defer timer.Stop()
	select {
	case result, ok := <-r.results:
		if !ok {
			return 0, io.EOF
		}
		r.pending = result.data
		r.pendingErr = result.err
		if len(r.pending) == 0 {
			r.pending = nil
			if r.pendingErr != nil {
				return 0, r.pendingErr
			}
			return r.Read(p)
		}
		return r.Read(p)
	case <-timer.C:
		r.body.Close()
		return 0, errReadIdleTimeout
	case <-r.ctx.Done():
		r.body.Close()
		return 0, r.ctx.Err()
	}
}

func readLimited(ctx context.Context, body io.ReadCloser, limit int64, idle time.Duration) ([]byte, error) {
	reader := newIdleReader(ctx, body, idle)
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("upstream response exceeds size limit")
	}
	return data, nil
}
