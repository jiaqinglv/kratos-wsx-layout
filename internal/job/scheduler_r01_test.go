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

type trackingLease struct {
	renews   *atomic.Int32
	releases *atomic.Int32
}

func (l *trackingLease) Renew(context.Context) error {
	l.renews.Add(1)
	return nil
}

func (l *trackingLease) Release(context.Context) error {
	l.releases.Add(1)
	return nil
}

type trackingLeaseLocker struct {
	mu       sync.Mutex
	lease    lock.Lease
	acquires atomic.Int32
}

func (l *trackingLeaseLocker) Acquire(ctx context.Context, key string, ttl time.Duration) (lock.ReleaseFunc, bool, error) {
	lease, ok, err := l.AcquireLease(ctx, key, ttl)
	if err != nil || !ok {
		return nil, false, err
	}
	return lease.Release, true, nil
}

func (l *trackingLeaseLocker) AcquireLease(context.Context, string, time.Duration) (lock.Lease, bool, error) {
	l.acquires.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lease, true, nil
}

func TestSchedulerHungJobTotalTimeoutReleasesLock(t *testing.T) {
	locker := lock.NewMemoryLocker()
	s, err := NewScheduler(SchedulerOptions{
		Logger:  discardLogger(),
		Locker:  locker,
		LockTTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	var attempts atomic.Int32
	if err := s.AddJobWithOptions("hung-lock", "* * * * *", func(context.Context) error {
		attempts.Add(1)
		close(started)
		<-unblock
		return nil
	}, JobOptions{Timeout: 30 * time.Millisecond, Retries: 2, RetryBackoff: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- s.Trigger(context.Background(), "hung-lock") }()
	<-started
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Trigger() error = %v, want DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Trigger did not return at total timeout")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("elapsed = %v, total timeout was not enforced", elapsed)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	release, ok, err := locker.Acquire(context.Background(), "job:hung-lock", time.Second)
	if err != nil || !ok {
		t.Fatalf("lock not released at total timeout ok=%v err=%v", ok, err)
	}
	_ = release(context.Background())
	close(unblock)
}

func TestSchedulerHungJobStopsRenewal(t *testing.T) {
	var renews, releases atomic.Int32
	locker := &trackingLeaseLocker{lease: &trackingLease{renews: &renews, releases: &releases}}
	s, err := NewScheduler(SchedulerOptions{
		Logger:  discardLogger(),
		Locker:  locker,
		LockTTL: 6 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	if err := s.AddJobWithOptions("hung-renew", "* * * * *", func(context.Context) error {
		close(started)
		<-unblock
		return nil
	}, JobOptions{Timeout: 30 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "hung-renew") }()
	<-started
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Trigger() error = %v, want DeadlineExceeded", err)
	}
	if got := locker.acquires.Load(); got != 1 {
		t.Fatalf("acquires = %d, want 1", got)
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
	before := renews.Load()
	time.Sleep(30 * time.Millisecond)
	if after := renews.Load(); after != before {
		t.Fatalf("renewals continued after timeout: before=%d after=%d", before, after)
	}
	close(unblock)
}

func TestSchedulerHungJobWithoutLockerTimeout(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	var attempts atomic.Int32
	if err := s.AddJobWithOptions("hung", "* * * * *", func(context.Context) error {
		attempts.Add(1)
		close(started)
		<-unblock
		return nil
	}, JobOptions{Timeout: 30 * time.Millisecond, Retries: 2, RetryBackoff: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Trigger(context.Background(), "hung") }()
	<-started
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Trigger() error = %v, want DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Trigger did not return at total timeout")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	close(unblock)
}

func TestSchedulerTimeoutPanicPropagates(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddJobWithOptions("panic-timeout", "* * * * *", func(context.Context) error {
		panic("boom")
	}, JobOptions{Timeout: time.Second}); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "panic-timeout"); err == nil {
		t.Fatal("Trigger(panic) error = nil")
	}
}

func TestSchedulerRetryReacquiresLockPerAttempt(t *testing.T) {
	var renews, releases atomic.Int32
	locker := &trackingLeaseLocker{lease: &trackingLease{renews: &renews, releases: &releases}}
	s, err := NewScheduler(SchedulerOptions{
		Logger:              discardLogger(),
		Locker:              locker,
		LockTTL:             time.Minute,
		DefaultRetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	if err := s.AddJobWithOptions("retry-lock", "* * * * *", func(context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("transient")
		}
		return nil
	}, JobOptions{Retries: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger(context.Background(), "retry-lock"); err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if got := locker.acquires.Load(); got != 2 {
		t.Fatalf("acquires = %d, want 2", got)
	}
	if got := releases.Load(); got != 2 {
		t.Fatalf("releases = %d, want 2", got)
	}
}

func TestSchedulerStopTimeoutReleasesHungJobLock(t *testing.T) {
	locker := lock.NewMemoryLocker()
	s, err := NewScheduler(SchedulerOptions{
		Logger:  discardLogger(),
		Locker:  locker,
		LockTTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	if err := s.AddJob("hung-stop", "* * * * *", func(context.Context) error {
		close(started)
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	triggerDone := make(chan error, 1)
	go func() { triggerDone <- s.Trigger(context.Background(), "hung-stop") }()
	<-started
	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(timeout) error = %v, want DeadlineExceeded", err)
	}
	select {
	case err := <-triggerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Trigger() error = %v, want Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Trigger did not return after Stop timeout")
	}
	release, ok, err := locker.Acquire(context.Background(), "job:hung-stop", time.Second)
	if err != nil || !ok {
		t.Fatalf("lock not released on shutdown ok=%v err=%v", ok, err)
	}
	_ = release(context.Background())
	close(unblock)
	finalCtx, finalCancel := context.WithTimeout(context.Background(), time.Second)
	defer finalCancel()
	if err := s.Stop(finalCtx); err != nil {
		t.Fatalf("Stop(final) error = %v", err)
	}
}
