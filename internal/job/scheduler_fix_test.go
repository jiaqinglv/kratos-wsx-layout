package job

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/lock"
)

type blockingLocker struct{}

func (blockingLocker) Acquire(ctx context.Context, _ string, _ time.Duration) (lock.ReleaseFunc, bool, error) {
	<-ctx.Done()
	return nil, false, ctx.Err()
}

func TestSchedulerLocalMutexSkipsOverlap(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	var count atomic.Int32
	if err := s.AddJob("single", "* * * * *", func(context.Context) error {
		if count.Add(1) == 1 {
			close(started)
		}
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() { first <- s.Trigger(context.Background(), "single") }()
	<-started
	if err := s.Trigger(context.Background(), "single"); err != nil {
		t.Fatalf("Trigger(overlap) error = %v", err)
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("overlapping run count = %d, want 1", got)
	}
	close(unblock)
	if err := <-first; err != nil {
		t.Fatalf("first Trigger() error = %v", err)
	}
	if err := s.Trigger(context.Background(), "single"); err != nil {
		t.Fatalf("Trigger(after finish) error = %v", err)
	}
	if got := count.Load(); got != 2 {
		t.Fatalf("run count after unlock = %d, want 2", got)
	}
}

func TestSchedulerCronAndTriggerShareMutex(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	var count atomic.Int32
	if err := s.AddJob("shared", "* * * * * *", func(context.Context) error {
		if count.Add(1) == 1 {
			close(started)
		}
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Start(context.Background()) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduled job did not start")
	}
	if err := s.Trigger(context.Background(), "shared"); err != nil {
		t.Fatalf("Trigger(while cron running) error = %v", err)
	}
	if got := count.Load(); got != 1 {
		t.Fatalf("overlap count = %d, want 1", got)
	}
	close(unblock)
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestSchedulerLockReleasedDuringBackoff(t *testing.T) {
	locker := lock.NewMemoryLocker()
	s, err := NewScheduler(SchedulerOptions{
		Logger:              discardLogger(),
		Locker:              locker,
		LockTTL:             time.Minute,
		DefaultRetryBackoff: 200 * time.Millisecond,
		DefaultRetries:      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	if err := s.AddJob("backoff", "* * * * *", func(context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("transient")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "backoff") }()
	deadline := time.Now().Add(time.Second)
	acquiredDuringBackoff := false
	for time.Now().Before(deadline) {
		if attempts.Load() >= 1 {
			release, ok, err := locker.Acquire(context.Background(), "job:backoff", time.Minute)
			if err != nil {
				t.Fatalf("Acquire() error = %v", err)
			}
			if ok {
				acquiredDuringBackoff = true
				_ = release(context.Background())
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !acquiredDuringBackoff {
		t.Fatal("lock was still held during retry backoff")
	}
	if err := <-done; err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

func TestSchedulerRenewsLockDuringAttempt(t *testing.T) {
	locker := lock.NewMemoryLocker()
	s, err := NewScheduler(SchedulerOptions{
		Logger:         discardLogger(),
		Locker:         locker,
		LockTTL:        20 * time.Millisecond,
		DefaultTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	if err := s.AddJob("renew", "* * * * *", func(ctx context.Context) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
			return nil
		}
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "renew") }()
	<-started
	time.Sleep(50 * time.Millisecond)
	release, ok, err := locker.Acquire(context.Background(), "job:renew", time.Second)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	if ok {
		_ = release(context.Background())
		t.Fatal("lock expired before attempt finished (not renewed)")
	}
	if err := <-done; err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	release, ok, err = locker.Acquire(context.Background(), "job:renew", time.Second)
	if err != nil || !ok {
		t.Fatalf("Acquire after finish ok=%v err=%v", ok, err)
	}
	_ = release(context.Background())
}

func TestSchedulerTotalTimeoutAcrossRetries(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{
		Logger:              discardLogger(),
		DefaultRetryBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	if err := s.AddJobWithOptions("total-timeout", "* * * * *", func(ctx context.Context) error {
		attempts.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}, JobOptions{Timeout: 40 * time.Millisecond, Retries: 2}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = s.Trigger(context.Background(), "total-timeout")
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Trigger() error = %v, want DeadlineExceeded", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (retry must not reset budget)", got)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("elapsed = %v, timeout was not enforced as total budget", elapsed)
	}
}

func TestSchedulerRetryUsesRemainingTimeoutBudget(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{
		Logger:              discardLogger(),
		DefaultRetryBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	if err := s.AddJobWithOptions("remaining", "* * * * *", func(ctx context.Context) error {
		if attempts.Add(1) == 1 {
			time.Sleep(20 * time.Millisecond)
			return errors.New("transient")
		}
		<-ctx.Done()
		return ctx.Err()
	}, JobOptions{Timeout: 60 * time.Millisecond, Retries: 1}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = s.Trigger(context.Background(), "remaining")
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Trigger() error = %v, want DeadlineExceeded", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if elapsed < 50*time.Millisecond || elapsed > 300*time.Millisecond {
		t.Fatalf("elapsed = %v, want roughly total timeout", elapsed)
	}
}

func TestSchedulerTriggerCanceledBeforeAttempt(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Bool
	if err := s.AddJob("canceled", "* * * * *", func(context.Context) error {
		ran.Store(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Trigger(ctx, "canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Trigger(canceled) error = %v, want context.Canceled", err)
	}
	if ran.Load() {
		t.Fatal("job ran with canceled context")
	}
}

func TestSchedulerLockContextErrorIsTimeout(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Locker: blockingLocker{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddJobWithOptions("blocked-lock", "* * * * *", func(context.Context) error { return nil },
		JobOptions{Timeout: 10 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "blocked-lock"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Trigger() error = %v, want DeadlineExceeded", err)
	}
}

func TestSchedulerLockReleasedOnPanic(t *testing.T) {
	locker := lock.NewMemoryLocker()
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Locker: locker, LockTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddJob("panic-lock", "* * * * *", func(context.Context) error { panic("boom") }); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "panic-lock"); err == nil {
		t.Fatal("Trigger(panic) error = nil")
	}
	release, ok, err := locker.Acquire(context.Background(), "job:panic-lock", time.Second)
	if err != nil || !ok {
		t.Fatalf("lock not released after panic ok=%v err=%v", ok, err)
	}
	_ = release(context.Background())
}

func TestSchedulerStartCancelWaitsRunningJob(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	if err := s.AddJob("slow-stop", "* * * * * *", func(context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- s.Start(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not start")
	}
	cancel()
	select {
	case err := <-startErr:
		t.Fatalf("Start returned before running job completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(unblock)
	select {
	case err := <-startErr:
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after running job completed")
	}
}

func TestSchedulerStopIdempotent(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			errs <- s.Stop(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Stop() error = %v", err)
		}
	}
}
