package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/panjf2000/ants/v2"
)

func TestPoolSubmitRetriesTransientOverload(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.ReleaseTimeout(time.Second) }()

	orig := submitToPool
	defer func() { submitToPool = orig }()
	var calls atomic.Int32
	ran := make(chan struct{}, 1)
	submitToPool = func(_ *ants.Pool, task func()) error {
		if calls.Add(1) == 1 {
			return ants.ErrPoolOverload
		}
		task()
		return nil
	}
	if err := p.Submit(func() { ran <- struct{}{} }); err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	select {
	case <-ran:
	default:
		t.Fatal("task did not run after transient overload")
	}
	if calls.Load() != 2 {
		t.Fatalf("submit calls = %d, want 2", calls.Load())
	}
}

func TestPoolSubmitCancelDuringTransientOverload(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.ReleaseTimeout(time.Second) }()

	orig := submitToPool
	defer func() { submitToPool = orig }()
	entered := make(chan struct{}, 1)
	submitToPool = func(*ants.Pool, func()) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		return ants.ErrPoolOverload
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- p.SubmitContext(ctx, func(context.Context) {
			t.Error("task should not run")
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("submit hook not called")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SubmitContext() error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SubmitContext did not return after cancel")
	}
	// Slot must be released after canceled retry.
	submitToPool = orig
	if err := p.Submit(func() {}); err != nil {
		t.Fatalf("Submit() after canceled retry error = %v", err)
	}
}

func TestPoolSubmitPersistentOverloadReturns(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.ReleaseTimeout(time.Second) }()

	orig := submitToPool
	defer func() { submitToPool = orig }()
	submitToPool = func(*ants.Pool, func()) error { return ants.ErrPoolOverload }
	err = p.Submit(func() { t.Error("task should not run") })
	if !errors.Is(err, ants.ErrPoolOverload) {
		t.Fatalf("Submit() error = %v, want ErrPoolOverload", err)
	}
	submitToPool = orig
	if err := p.Submit(func() {}); err != nil {
		t.Fatalf("Submit() after overload error = %v", err)
	}
}
