package logger

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestLoggerExtraBranches(t *testing.T) {
	// SlowThreshold with nil logger and plain request object
	mw := SlowThreshold(nil, 0)
	ctx := transportServerContext()
	if _, err := mw(func(ctx context.Context, req any) (any, error) { return "ok", nil })(ctx, struct{ X int }{1}); err != nil {
		t.Fatalf("SlowThreshold(nil logger) error = %v", err)
	}
	if got := redactArgs(struct{ X int }{1}); got == "" {
		t.Fatal("redactArgs(plain) empty")
	}

	// remote writer url scheme / default timeout / write branches
	w := newRemoteWriter(RemoteOptions{Endpoint: "example.com"})
	if w.endpoint != "https://example.com" || w.client.Timeout != 2*time.Second {
		t.Fatalf("newRemoteWriter defaults = %q %s", w.endpoint, w.client.Timeout)
	}
	if n, err := w.Write([]byte("   ")); err != nil || n != 3 {
		t.Fatalf("Write(empty line) = %d, %v", n, err)
	}
	_ = w.Close()
	_ = w.Close()
	if n, err := w.Write([]byte("after close")); err != nil || n != len("after close") {
		t.Fatalf("Write(after close) = %d, %v", n, err)
	}

	// invalid endpoint -> NewRequest error in run loop
	bad := newRemoteWriter(RemoteOptions{Endpoint: "://bad", Insecure: true})
	_, _ = bad.Write([]byte("line"))
	_ = bad.Close()

	// connection refused -> client.Do error
	down := newRemoteWriter(RemoteOptions{Endpoint: "127.0.0.1:1", Insecure: true, Timeout: 50 * time.Millisecond})
	_, _ = down.Write([]byte("line"))
	_ = down.Close()

	// rotate writer negative values
	rw := newRotatingWriter(&FileOptions{Path: filepath.Join(t.TempDir(), "x.log"), MaxSizeMB: 0, MaxBackups: -1, MaxAgeDays: -1})
	if rw.MaxSize != 100 || rw.MaxBackups != 0 || rw.MaxAge != 0 {
		t.Fatalf("newRotatingWriter defaults = %+v", rw)
	}
	_ = rw.Close()

	// sample handler with ratio out of (0,1) keeps all
	sh := newSampleHandler(slog.NewTextHandler(io.Discard, nil), 2)
	if sh.ratio != 1 {
		t.Fatalf("sample ratio = %v, want 1", sh.ratio)
	}
	sh0 := newSampleHandler(slog.NewTextHandler(io.Discard, nil), 0)
	if sh0.ratio != 1 {
		t.Fatalf("sample ratio(0) = %v, want 1", sh0.ratio)
	}
}

func TestRemoteWriterCloseTimeout(t *testing.T) {
	origTimeout, origWait := remoteCloseTimeout, remoteCancelWait
	remoteCloseTimeout, remoteCancelWait = 50*time.Millisecond, 200*time.Millisecond
	defer func() {
		remoteCloseTimeout, remoteCancelWait = origTimeout, origWait
	}()
	block := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer func() { close(block); server.Close() }()
	w := newRemoteWriter(RemoteOptions{Endpoint: server.URL, Timeout: 10 * time.Second})
	_, _ = w.Write([]byte("line"))
	_, _ = w.Write([]byte("queued"))
	start := time.Now()
	_ = w.Close()
	if time.Since(start) > 3*time.Second {
		t.Fatal("Close() did not respect timeout")
	}
	if w.unsent.Load() != 2 {
		t.Fatalf("unsent = %d, want 2", w.unsent.Load())
	}
	// Close 幂等。
	_ = w.Close()
}

type blockingRoundTripper struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	return nil, errors.New("released")
}

func TestRemoteWriterCloseCancelWaitBounded(t *testing.T) {
	origTimeout, origWait := remoteCloseTimeout, remoteCancelWait
	remoteCloseTimeout, remoteCancelWait = 50*time.Millisecond, 20*time.Millisecond
	defer func() {
		remoteCloseTimeout, remoteCancelWait = origTimeout, origWait
	}()
	rt := &blockingRoundTripper{started: make(chan struct{}, 1), release: make(chan struct{})}
	w := newRemoteWriter(RemoteOptions{Endpoint: "http://example.com", Timeout: time.Hour})
	w.client = &http.Client{Transport: rt, Timeout: time.Hour}
	_, _ = w.Write([]byte("stuck"))
	select {
	case <-rt.started:
	case <-time.After(time.Second):
		t.Fatal("remote request did not start")
	}
	start := time.Now()
	_ = w.Close()
	if time.Since(start) > time.Second {
		t.Fatal("Close() exceeded bounded cancel wait")
	}
	close(rt.release)
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("remote writer goroutine did not exit after release")
	}
}

func TestRemoteWriterCancelWhileIdle(t *testing.T) {
	w := newRemoteWriter(RemoteOptions{Endpoint: "http://example.com", Timeout: time.Second})
	// 用成功响应替换默认 transport，先完成一条日志再取消空闲协程。
	w.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       http.NoBody,
			Header:     make(http.Header),
		}, nil
	}), Timeout: time.Second}
	_, _ = w.Write([]byte("line"))
	deadline := time.Now().Add(time.Second)
	for w.pending.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if w.pending.Load() != 0 {
		t.Fatal("line was not processed")
	}
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("run did not exit on cancellation")
	}
	_ = w.Close()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func transportServerContext() context.Context {
	return context.Background()
}

func TestRemoteWriterQueueFullDrops(t *testing.T) {
	w := &remoteWriter{lines: make(chan []byte), done: make(chan struct{})}
	if n, err := w.Write([]byte("full")); err != nil || n != 4 {
		t.Fatalf("Write(full) = %d, %v", n, err)
	}
	if w.pending.Load() != 0 {
		t.Fatalf("pending = %d, want 0", w.pending.Load())
	}
}

func TestRemoteWriterFailureAndHTTPStatusAccounting(t *testing.T) {
	// Non-2xx status is treated as a failed delivery and counted as unsent.
	statusWriter := newRemoteWriter(RemoteOptions{Endpoint: "http://example.com", Timeout: time.Second})
	statusWriter.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       http.NoBody,
			Header:     make(http.Header),
		}, nil
	}), Timeout: time.Second}
	_, _ = statusWriter.Write([]byte("one"))
	_, _ = statusWriter.Write([]byte("two"))
	_ = statusWriter.Close()
	if statusWriter.pending.Load() != 0 || statusWriter.unsent.Load() != 2 {
		t.Fatalf("non-2xx pending=%d unsent=%d, want 0/2", statusWriter.pending.Load(), statusWriter.unsent.Load())
	}

	// Non-cancel transport failure is counted as unsent instead of silently handled.
	failWriter := newRemoteWriter(RemoteOptions{Endpoint: "http://example.com", Timeout: time.Second})
	failWriter.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("send failed")
	}), Timeout: time.Second}
	_, _ = failWriter.Write([]byte("line"))
	_ = failWriter.Close()
	if failWriter.pending.Load() != 0 || failWriter.unsent.Load() != 1 {
		t.Fatalf("send failure pending=%d unsent=%d, want 0/1", failWriter.pending.Load(), failWriter.unsent.Load())
	}

	// Successful 2xx delivery clears pending without incrementing unsent.
	okWriter := newRemoteWriter(RemoteOptions{Endpoint: "http://example.com", Timeout: time.Second})
	okWriter.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Body:       http.NoBody,
			Header:     make(http.Header),
		}, nil
	}), Timeout: time.Second}
	_, _ = okWriter.Write([]byte("ok"))
	_ = okWriter.Close()
	if okWriter.pending.Load() != 0 || okWriter.unsent.Load() != 0 {
		t.Fatalf("2xx pending=%d unsent=%d, want 0/0", okWriter.pending.Load(), okWriter.unsent.Load())
	}
}

type blockingSuccessRoundTripper struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingSuccessRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       http.NoBody,
		Header:     make(http.Header),
	}, nil
}

func TestRemoteWriterFinalizedAccountingAfterCancelWait(t *testing.T) {
	origTimeout, origWait := remoteCloseTimeout, remoteCancelWait
	remoteCloseTimeout, remoteCancelWait = 20*time.Millisecond, 20*time.Millisecond
	defer func() {
		remoteCloseTimeout, remoteCancelWait = origTimeout, origWait
	}()
	rt := &blockingSuccessRoundTripper{started: make(chan struct{}, 1), release: make(chan struct{})}
	w := newRemoteWriter(RemoteOptions{Endpoint: "http://example.com", Timeout: time.Hour})
	w.client = &http.Client{Transport: rt, Timeout: time.Hour}
	_, _ = w.Write([]byte("stuck"))
	select {
	case <-rt.started:
	case <-time.After(time.Second):
		t.Fatal("remote request did not start")
	}
	start := time.Now()
	_ = w.Close()
	if time.Since(start) > time.Second {
		t.Fatal("Close() exceeded bounded cancel wait")
	}
	if w.pending.Load() != 0 || w.unsent.Load() != 1 {
		t.Fatalf("after Close pending=%d unsent=%d, want 0/1", w.pending.Load(), w.unsent.Load())
	}
	close(rt.release)
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("remote writer goroutine did not exit after release")
	}
	if w.pending.Load() != 0 || w.unsent.Load() != 1 {
		t.Fatalf("after release pending=%d unsent=%d, want 0/1", w.pending.Load(), w.unsent.Load())
	}
	_ = w.Close()
}
