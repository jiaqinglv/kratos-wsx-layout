package job

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/lock"
)

func TestSchedulerTriggerRetryAndTimeout(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{
		Logger:              discardLogger(),
		DefaultTimeout:      20 * time.Millisecond,
		DefaultRetries:      1,
		DefaultRetryBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if err := s.AddJob("", "* * * * *", func(context.Context) error { return nil }); err == nil {
		t.Fatal("AddJob(empty name) error = nil")
	}
	var attempts atomic.Int32
	if err := s.AddJobWithOptions("flaky", "* * * * *", func(context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("transient")
		}
		return nil
	}, JobOptions{Retries: 1}); err != nil {
		t.Fatalf("AddJobWithOptions() error = %v", err)
	}
	if err := s.AddJob("flaky", "* * * * *", func(context.Context) error { return nil }); err == nil {
		t.Fatal("duplicate AddJob error = nil")
	}
	if err := s.Trigger(context.Background(), "flaky"); err != nil {
		t.Fatalf("Trigger(flaky) error = %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if names := s.Names(); len(names) != 1 || names[0] != "flaky" {
		t.Fatalf("Names() = %v", names)
	}
	if err := s.Trigger(context.Background(), "missing"); err == nil {
		t.Fatal("Trigger(missing) error = nil")
	}
	if err := s.AddJobWithOptions("slow", "* * * * *", func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			return nil
		}
	}, JobOptions{Timeout: 5 * time.Millisecond}); err != nil {
		t.Fatalf("AddJobWithOptions(slow) error = %v", err)
	}
	if err := s.Trigger(context.Background(), "slow"); err == nil {
		t.Fatal("Trigger(slow) error = nil")
	}
}

func TestSchedulerTriggerUsesLock(t *testing.T) {
	locker := lock.NewMemoryLocker()
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Locker: locker, LockTTL: time.Minute})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	var ran atomic.Int32
	if err := s.AddJob("locked", "* * * * *", func(context.Context) error {
		ran.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("AddJob() error = %v", err)
	}
	release, ok, err := locker.Acquire(context.Background(), "job:locked", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Acquire() ok=%v err=%v", ok, err)
	}
	if err := s.Trigger(context.Background(), "locked"); err != nil {
		t.Fatalf("Trigger(locked skipped) error = %v", err)
	}
	if ran.Load() != 0 {
		t.Fatalf("job ran while lock held")
	}
	_ = release(context.Background())
	if err := s.Trigger(context.Background(), "locked"); err != nil {
		t.Fatalf("Trigger(locked) error = %v", err)
	}
	if ran.Load() != 1 {
		t.Fatalf("job did not run after release")
	}
}

func TestSchedulerTriggerCancelledDuringBackoff(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), DefaultRetries: 2, DefaultRetryBackoff: time.Second})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if err := s.AddJob("fail", "* * * * *", func(context.Context) error { return errors.New("fail") }); err != nil {
		t.Fatalf("AddJob() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := s.Trigger(ctx, "fail"); err == nil {
		t.Fatal("Trigger(cancelled) error = nil")
	}
}

func TestSchedulerTriggerRecoversPanic(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddJob("panic", "* * * * *", func(context.Context) error { panic("boom") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "panic"); err == nil {
		t.Fatal("Trigger(panic) error = nil")
	}
}
