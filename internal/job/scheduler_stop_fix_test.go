package job

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSchedulerStopTimeoutCancelsRunningJob(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	canceled := make(chan struct{})
	if err := s.AddJob("cancelable", "* * * * * *", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not start")
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(timeout) error = %v, want DeadlineExceeded", err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("running job context was not canceled on Stop timeout")
	}
	// Job exits after cancellation, allowing subsequent Stop and Start to finish.
	finalCtx, finalCancel := context.WithTimeout(context.Background(), time.Second)
	defer finalCancel()
	if err := s.Stop(finalCtx); err != nil {
		t.Fatalf("Stop(after cancel) error = %v", err)
	}
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not return")
	}
}

func TestSchedulerStopBeforeStartCanceled(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// cancelRunning with nil cancel func must be safe.
	if err := s.Stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop(before start canceled) error = %v", err)
	}
}
