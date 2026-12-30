package pool

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestPoolRunsTasks(t *testing.T) {
	p, err := New(Options{Size: 2, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = p.ReleaseTimeout(time.Second) })

	var done sync.WaitGroup
	var count atomic.Int32
	for range 8 {
		done.Add(1)
		if err := p.Submit(func() {
			defer done.Done()
			count.Add(1)
		}); err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
	}
	done.Wait()
	if got := count.Load(); got != 8 {
		t.Fatalf("completed tasks = %d, want 8", got)
	}
	if p.Cap() != 2 {
		t.Fatalf("Cap() = %d, want 2", p.Cap())
	}
}

func TestPoolSubmitContextAndStats(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "value")
	got := make(chan any, 1)
	if err := p.SubmitContext(ctx, func(ctx context.Context) {
		got <- ctx.Value(ctxKey{})
	}); err != nil {
		t.Fatalf("SubmitContext() error = %v", err)
	}
	if v := <-got; v != "value" {
		t.Fatalf("task context value = %v, want value", v)
	}
	if p.Running() < 0 || p.Waiting() < 0 || p.Cap() != 1 {
		t.Fatalf("unexpected stats: running=%d waiting=%d cap=%d", p.Running(), p.Waiting(), p.Cap())
	}
	p.Tune(3)
	if p.Cap() != 3 {
		t.Fatalf("Cap() after Tune = %d, want 3", p.Cap())
	}
	p.Release()
	if !p.IsClosed() {
		t.Fatal("IsClosed() = false after Release")
	}
}

func TestPoolNilAndContext(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer p.ReleaseTimeout(time.Second)

	if err := p.Submit(nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("Submit(nil) error = %v, want ErrNilTask", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var ran atomic.Bool
	if err := p.SubmitContext(ctx, func(context.Context) { ran.Store(true) }); !errors.Is(err, context.Canceled) {
		t.Fatalf("SubmitContext(cancelled) error = %v, want context.Canceled", err)
	}
	if ran.Load() {
		t.Fatal("task ran with cancelled context")
	}
}

func TestPoolRecoversPanic(t *testing.T) {
	logged := make(chan struct{}, 1)
	logger := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		select {
		case logged <- struct{}{}:
		default:
		}
		return len(p), nil
	}), nil))
	p, err := New(Options{Size: 1, Logger: logger})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer p.ReleaseTimeout(time.Second)

	if err := p.Submit(func() { panic("boom") }); err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	select {
	case <-logged:
	case <-time.After(2 * time.Second):
		t.Fatal("panic was not logged")
	}
}

func TestPoolDefaults(t *testing.T) {
	p, err := New(Options{Expiry: time.Second})
	if err != nil {
		t.Fatalf("New(defaults) error = %v", err)
	}
	defer p.ReleaseTimeout(time.Second)

	if p.Cap() <= 0 {
		t.Fatalf("Cap() = %d, want positive", p.Cap())
	}
	if err := p.SubmitContext(context.Background(), nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("SubmitContext(nil task) error = %v, want ErrNilTask", err)
	}

	done := make(chan struct{})
	if err := p.SubmitContext(nil, func(context.Context) { close(done) }); err != nil {
		t.Fatalf("SubmitContext(nil ctx) error = %v", err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("task with nil context did not run")
	}
}

func TestPoolReleaseRejectsNewTasks(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := p.ReleaseTimeout(time.Second); err != nil {
		t.Fatalf("ReleaseTimeout() error = %v", err)
	}
	if !p.IsClosed() {
		t.Fatal("IsClosed() = false after release")
	}
	if err := p.Submit(func() {}); err == nil {
		t.Fatal("Submit() after release = nil, want error")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
