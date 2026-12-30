package lock

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type leaseFunc struct {
	renew   func(context.Context) error
	release func(context.Context) error
}

func (l *leaseFunc) Renew(ctx context.Context) error {
	if l.renew != nil {
		return l.renew(ctx)
	}
	return nil
}

func (l *leaseFunc) Release(ctx context.Context) error {
	if l.release != nil {
		return l.release(ctx)
	}
	return nil
}

type funcLeaseLocker struct {
	acquireLease func(context.Context, string, time.Duration) (Lease, bool, error)
}

func (l *funcLeaseLocker) Acquire(ctx context.Context, key string, ttl time.Duration) (ReleaseFunc, bool, error) {
	lease, ok, err := l.AcquireLease(ctx, key, ttl)
	if err != nil || !ok {
		return nil, false, err
	}
	return lease.Release, true, nil
}

func (l *funcLeaseLocker) AcquireLease(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error) {
	return l.acquireLease(ctx, key, ttl)
}

type plainLocker struct {
	release ReleaseFunc
	ok      bool
	err     error
}

func (l plainLocker) Acquire(context.Context, string, time.Duration) (ReleaseFunc, bool, error) {
	return l.release, l.ok, l.err
}

func TestMemoryLeaseRenew(t *testing.T) {
	locker := NewMemoryLocker()
	now := time.Unix(2000, 0)
	locker.now = func() time.Time { return now }
	ctx := context.Background()
	lease, ok, err := locker.AcquireLease(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("AcquireLease() ok=%v err=%v", ok, err)
	}
	now = now.Add(40 * time.Second)
	if err := lease.Renew(nil); err != nil { //nolint:staticcheck
		t.Fatalf("Renew(nil ctx) error = %v", err)
	}
	// Original deadline was t=60s; renewal extended to t=100s.
	now = now.Add(40 * time.Second)
	if err := lease.Renew(ctx); err != nil {
		t.Fatalf("Renew() error = %v", err)
	}
	now = now.Add(61 * time.Second)
	if err := lease.Renew(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("Renew(expired) error = %v, want ErrLockLost", err)
	}
	// Expired renewal removed the key; acquiring again should succeed.
	newLease, ok, err := locker.AcquireLease(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("AcquireLease after expiry ok=%v err=%v", ok, err)
	}
	// Renew with another token's lease must fail.
	now = now.Add(10 * time.Second)
	if err := lease.Renew(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("stale Renew() error = %v, want ErrLockLost", err)
	}
	// Release stale lease must not remove new token's lock.
	_ = lease.Release(ctx)
	if _, ok, _ := locker.Acquire(ctx, "k", time.Minute); ok {
		t.Fatal("stale release removed new lock")
	}
	_ = newLease.Release(ctx)

	// Missing key and canceled context paths.
	missing := &memoryLease{locker: locker, key: "missing", token: "t", ttl: time.Minute}
	if err := missing.Renew(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("Renew(missing) error = %v, want ErrLockLost", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := missing.Renew(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Renew(canceled) error = %v, want context.Canceled", err)
	}
}

func TestRedisLeaseRenew(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	locker := NewRedisLocker(client)
	ctx := context.Background()

	lease, ok, err := locker.AcquireLease(nil, "k", time.Second) //nolint:staticcheck
	if err != nil || !ok {
		t.Fatalf("AcquireLease(nil ctx) ok=%v err=%v", ok, err)
	}
	// Renew with nil context and with a sub-millisecond TTL (clamped to 1ms).
	if err := lease.Renew(nil); err != nil { //nolint:staticcheck
		t.Fatalf("Renew(nil ctx) error = %v", err)
	}
	tiny, ok, err := locker.AcquireLease(ctx, "tiny", time.Second)
	if err != nil || !ok {
		t.Fatalf("AcquireLease(tiny) ok=%v err=%v", ok, err)
	}
	tiny.(*redisLease).ttl = time.Nanosecond
	if err := tiny.Renew(ctx); err != nil {
		t.Fatalf("Renew(1ns) error = %v", err)
	}
	mr.FastForward(time.Second)
	if err := lease.Renew(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("Renew(expired) error = %v, want ErrLockLost", err)
	}
	// New holder owns the key; stale lease renewal fails.
	newLease, ok, err := locker.AcquireLease(ctx, "k", time.Minute)
	if err != nil || !ok {
		t.Fatalf("re-AcquireLease() ok=%v err=%v", ok, err)
	}
	if err := lease.Renew(ctx); !errors.Is(err, ErrLockLost) {
		t.Fatalf("stale Renew() error = %v, want ErrLockLost", err)
	}
	if err := lease.Release(nil); err != nil { //nolint:staticcheck
		t.Fatalf("stale Release(nil ctx) error = %v", err)
	}
	_ = newLease.Release(ctx)

	mr.Close()
	if err := newLease.Renew(ctx); err == nil {
		t.Fatal("Renew(closed) error = nil")
	}
	if err := newLease.Release(ctx); err == nil {
		t.Fatal("Release(closed) error = nil")
	}
	if _, _, err := locker.AcquireLease(ctx, "x", time.Second); err == nil {
		t.Fatal("AcquireLease(closed) error = nil")
	}
}

func TestWithLockPlainLockerReleaseErrors(t *testing.T) {
	ctx := context.Background()
	if err := WithLock(nil, plainLocker{ok: false}, "k", 0, func(context.Context) error { return nil }); !errors.Is(err, ErrNotAcquired) { //nolint:staticcheck
		t.Fatalf("WithLock(nil ctx, busy) error = %v, want ErrNotAcquired", err)
	}
	releaseErr := errors.New("release failed")
	locker := plainLocker{ok: true, release: func(context.Context) error { return releaseErr }}
	if err := WithLock(ctx, locker, "k", time.Second, func(context.Context) error { return nil }); !errors.Is(err, releaseErr) {
		t.Fatalf("WithLock(release error) error = %v, want %v", err, releaseErr)
	}
	fnErr := errors.New("fn failed")
	if err := WithLock(ctx, locker, "k", time.Second, func(context.Context) error { return fnErr }); !errors.Is(err, fnErr) || !errors.Is(err, releaseErr) {
		t.Fatalf("WithLock(fn error) error = %v, want both %v and %v", err, fnErr, releaseErr)
	}
	if err := WithLock(ctx, plainLocker{ok: true, release: func(context.Context) error { return nil }}, "k", time.Second, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("WithLock(plain success) error = %v", err)
	}
}

func TestWithLockLeaseLockerErrors(t *testing.T) {
	ctx := context.Background()
	acquireErr := errors.New("acquire lease failed")
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return nil, false, acquireErr
	}}
	if err := WithLock(ctx, ll, "k", time.Second, func(context.Context) error { return nil }); !errors.Is(err, acquireErr) {
		t.Fatalf("WithLock(lease acquire error) error = %v, want %v", err, acquireErr)
	}
	busy := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return nil, false, nil
	}}
	if err := WithLock(ctx, busy, "k", time.Second, func(context.Context) error { return nil }); !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("WithLock(lease busy) error = %v, want ErrNotAcquired", err)
	}
}

func TestWithLockRenewsLease(t *testing.T) {
	locker := NewMemoryLocker()
	ctx := context.Background()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithLock(ctx, locker, "k", 30*time.Millisecond, func(ctx context.Context) error {
			close(started)
			time.Sleep(120 * time.Millisecond)
			_, ok, err := locker.Acquire(ctx, "k", time.Second)
			if err != nil {
				return err
			}
			if ok {
				return errors.New("lock expired during execution")
			}
			return nil
		})
	}()
	<-started
	if err := <-done; err != nil {
		t.Fatalf("WithLock(renew) error = %v", err)
	}
	release, ok, err := locker.Acquire(ctx, "k", time.Second)
	if err != nil || !ok {
		t.Fatalf("Acquire after WithLock ok=%v err=%v", ok, err)
	}
	_ = release(ctx)
}

func TestWithLockRenewFailurePropagates(t *testing.T) {
	ctx := context.Background()
	renewErr := errors.New("renew failed")
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{renew: func(context.Context) error { return renewErr }}, true, nil
	}}
	var fnCtxErr error
	err := WithLock(ctx, ll, "k", 3*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		fnCtxErr = ctx.Err()
		return ctx.Err()
	})
	if !errors.Is(err, renewErr) {
		t.Fatalf("WithLock(renew error) error = %v, want %v", err, renewErr)
	}
	if !errors.Is(fnCtxErr, context.Canceled) {
		t.Fatalf("fn ctx error = %v, want context.Canceled", fnCtxErr)
	}

	// Renewal failure with a successful fn still returns the renew error.
	failed := make(chan struct{})
	var failOnce sync.Once
	ll2 := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{renew: func(context.Context) error {
			failOnce.Do(func() { close(failed) })
			return renewErr
		}}, true, nil
	}}
	err = WithLock(ctx, ll2, "k", 3*time.Millisecond, func(context.Context) error {
		<-failed
		return nil
	})
	if !errors.Is(err, renewErr) {
		t.Fatalf("WithLock(renew error, fn nil) error = %v, want %v", err, renewErr)
	}
}

func TestWithLockStopsRenewDuringInflightRenew(t *testing.T) {
	ctx := context.Background()
	renewStarted := make(chan struct{})
	var once sync.Once
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{renew: func(ctx context.Context) error {
			once.Do(func() { close(renewStarted) })
			<-ctx.Done()
			return ctx.Err()
		}}, true, nil
	}}
	err := WithLock(ctx, ll, "k", 3*time.Millisecond, func(context.Context) error {
		<-renewStarted
		return nil
	})
	if err != nil {
		t.Fatalf("WithLock(stop inflight renew) error = %v", err)
	}
}

func TestWithLockTinyTTLInterval(t *testing.T) {
	ctx := context.Background()
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{}, true, nil
	}}
	if err := WithLock(ctx, ll, "k", time.Nanosecond, func(context.Context) error { return nil }); err != nil {
		t.Fatalf("WithLock(tiny ttl) error = %v", err)
	}
}

func TestWithLockPanicPropagatesAndReleases(t *testing.T) {
	locker := NewMemoryLocker()
	var got any
	func() {
		defer func() { got = recover() }()
		_ = WithLock(context.Background(), locker, "k", time.Second, func(context.Context) error {
			panic("boom")
		})
	}()
	if got != "boom" {
		t.Fatalf("recover() = %v, want boom", got)
	}
	release, ok, err := locker.Acquire(context.Background(), "k", time.Second)
	if err != nil || !ok {
		t.Fatalf("lock not released after panic ok=%v err=%v", ok, err)
	}
	_ = release(context.Background())
}

func TestWithLockContextDoneStopsRenewalAndReleases(t *testing.T) {
	locker := NewMemoryLocker()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := make(chan struct{})
	unblock := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- WithLock(ctx, locker, "k", time.Minute, func(context.Context) error {
			close(started)
			<-unblock
			return nil
		})
	}()
	<-started
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WithLock(hung fn) error = %v, want DeadlineExceeded", err)
	}
	release, ok, err := locker.Acquire(context.Background(), "k", time.Second)
	if err != nil || !ok {
		t.Fatalf("lock not released on ctx done ok=%v err=%v", ok, err)
	}
	_ = release(context.Background())
	close(unblock)
}

func TestWithLockContextDoneStopsRenewLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := make(chan struct{})
	unblock := make(chan struct{})
	var renews atomic.Int32
	var releases atomic.Int32
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{
			renew:   func(context.Context) error { renews.Add(1); return nil },
			release: func(context.Context) error { releases.Add(1); return nil },
		}, true, nil
	}}
	done := make(chan error, 1)
	go func() {
		done <- WithLock(ctx, ll, "k", 6*time.Millisecond, func(context.Context) error {
			close(started)
			<-unblock
			return nil
		})
	}()
	<-started
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WithLock(hung fn) error = %v, want DeadlineExceeded", err)
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
	before := renews.Load()
	time.Sleep(30 * time.Millisecond)
	if after := renews.Load(); after != before {
		t.Fatalf("renewals continued after ctx done: before=%d after=%d", before, after)
	}
	close(unblock)
}

func TestWithLockRenewFailureWaitsForParentCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	unblock := make(chan struct{})
	renewFailed := make(chan struct{})
	var releases atomic.Int32
	renewErr := errors.New("renew failed")
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{
			renew: func(context.Context) error {
				close(renewFailed)
				return renewErr
			},
			release: func(context.Context) error {
				releases.Add(1)
				return nil
			},
		}, true, nil
	}}
	done := make(chan error, 1)
	go func() {
		done <- WithLock(ctx, ll, "k", 3*time.Millisecond, func(context.Context) error {
			close(started)
			<-unblock
			return nil
		})
	}()
	<-started
	<-renewFailed
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WithLock(renew fail + cancel) error = %v, want Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WithLock did not return after parent cancel")
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
	close(unblock)
}

func TestWithLockRenewAndReleaseErrorJoined(t *testing.T) {
	ctx := context.Background()
	renewErr := errors.New("renew failed")
	releaseErr := errors.New("release failed")
	ll := &funcLeaseLocker{acquireLease: func(context.Context, string, time.Duration) (Lease, bool, error) {
		return &leaseFunc{
			renew:   func(context.Context) error { return renewErr },
			release: func(context.Context) error { return releaseErr },
		}, true, nil
	}}
	err := WithLock(ctx, ll, "k", 3*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, renewErr) || !errors.Is(err, releaseErr) {
		t.Fatalf("WithLock error = %v, want both %v and %v", err, renewErr, releaseErr)
	}
}
