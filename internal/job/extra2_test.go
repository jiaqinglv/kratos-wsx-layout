package job

import (
	"context"
	"errors"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/lock"
)

type failingLocker struct{ err error }

func (l failingLocker) Acquire(context.Context, string, time.Duration) (lock.ReleaseFunc, bool, error) {
	return nil, false, l.err
}

func TestSchedulerExtraBranches(t *testing.T) {
	// default logger path
	s, err := NewScheduler(SchedulerOptions{})
	if err != nil {
		t.Fatalf("NewScheduler(default) error = %v", err)
	}
	if err := s.AddJob("j", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Trigger with nil context
	if err := s.Trigger(nil, "j"); err != nil { //nolint:staticcheck
		t.Fatalf("Trigger(nil ctx) error = %v", err)
	}

	// lock acquisition error
	lockErr := errors.New("lock backend down")
	ls, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Locker: failingLocker{err: lockErr}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ls.AddJob("locked", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := ls.Trigger(context.Background(), "locked"); !errors.Is(err, lockErr) {
		t.Fatalf("Trigger(lock error) = %v", err)
	}

	// Start(nil) then Stop(nil)
	ns, _ := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	done := make(chan error, 1)
	go func() { done <- ns.Start(nil) }() //nolint:staticcheck
	time.Sleep(10 * time.Millisecond)
	if err := ns.Stop(nil); err != nil { //nolint:staticcheck
		t.Fatalf("Stop(nil) error = %v", err)
	}
	<-done

	// Start with already canceled context hits ctx.Done branch
	cs, _ := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cs.Start(ctx); err != nil {
		t.Fatalf("Start(canceled) error = %v", err)
	}
}

func TestSchedulerStopTimeout(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	if err := s.AddJob("block", "* * * * * *", func(context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Start(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not start")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Stop(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop(canceled ctx) = %v", err)
	}
	close(unblock)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	_ = s.Stop(stopCtx)
}
