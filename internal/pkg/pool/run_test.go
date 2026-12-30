package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolRunSuccessAndError(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer p.ReleaseTimeout(time.Second)

	if err := p.Run(nil, nil); !errors.Is(err, ErrNilTask) { //nolint:staticcheck
		t.Fatalf("Run(nil ctx, nil task) error = %v, want ErrNilTask", err)
	}
	if err := p.Run(context.Background(), nil); !errors.Is(err, ErrNilTask) {
		t.Fatalf("Run(nil task) error = %v, want ErrNilTask", err)
	}
	var got any
	if err := p.Run(nil, func(ctx context.Context) error { //nolint:staticcheck
		got = ctx
		return nil
	}); err != nil {
		t.Fatalf("Run(nil ctx) error = %v", err)
	}
	if got == nil {
		t.Fatal("task did not receive a non-nil context")
	}

	taskErr := errors.New("task failed")
	if err := p.Run(context.Background(), func(context.Context) error { return taskErr }); !errors.Is(err, taskErr) {
		t.Fatalf("Run(error) error = %v, want %v", err, taskErr)
	}
}

func TestPoolRunCanceledAndPanic(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer p.ReleaseTimeout(time.Second)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Run(canceled, func(context.Context) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(canceled) error = %v, want context.Canceled", err)
	}

	if err := p.Run(context.Background(), func(context.Context) error { panic("boom") }); !errors.Is(err, ErrTaskPanicked) {
		t.Fatalf("Run(panic) error = %v, want ErrTaskPanicked", err)
	}

	// Context cancellation while the task is running returns ctx.Err promptly.
	started := make(chan struct{})
	unblock := make(chan struct{})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.Run(ctx, func(context.Context) error {
			close(started)
			<-unblock
			return nil
		})
	}()
	<-started
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(running canceled) error = %v, want context.Canceled", err)
	}
	close(unblock)
}

func TestPoolRunCancelWhileBlocked(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	blocker := make(chan struct{})
	started := make(chan struct{})
	if err := p.Submit(func() {
		close(started)
		<-blocker
	}); err != nil {
		t.Fatal(err)
	}
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	var ran atomic.Bool
	done := make(chan error, 1)
	go func() {
		done <- p.Run(ctx, func(context.Context) error {
			ran.Store(true)
			return nil
		})
	}()
	deadline := time.Now().Add(time.Second)
	for p.Waiting() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run(blocked canceled) error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
	close(blocker)
	deadline = time.Now().Add(time.Second)
	for (p.Waiting() != 0 || p.Running() != 0) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := p.ReleaseTimeout(time.Second); err != nil {
		t.Fatalf("ReleaseTimeout() error = %v", err)
	}
	if ran.Load() {
		t.Fatal("canceled queued task ran")
	}
}

func TestPoolRunSubmitError(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ReleaseTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := p.Run(context.Background(), func(context.Context) error { return nil }); err == nil {
		t.Fatal("Run(closed pool) error = nil")
	}
}
