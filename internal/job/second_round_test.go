package job

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSchedulerStopCancelsTriggerOnTimeout(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	canceled := make(chan struct{})
	if err := s.AddJob("hang", "* * * * *", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	triggerDone := make(chan error, 1)
	go func() { triggerDone <- s.Trigger(context.Background(), "hang") }()
	<-started
	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(timeout) error = %v, want DeadlineExceeded", err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("trigger context was not canceled on Stop timeout")
	}
	select {
	case err := <-triggerDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Trigger() error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Trigger did not return")
	}
}

func TestSchedulerStopWaitsTriggerWithStart(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	if err := s.AddJob("manual", "* * * * *", func(context.Context) error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(context.Background()) }()
	triggerDone := make(chan error, 1)
	go func() { triggerDone <- s.Trigger(context.Background(), "manual") }()
	<-started
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stopDone := make(chan error, 1)
	go func() { stopDone <- s.Stop(stopCtx) }()
	// Give Stop/Start time to reach the trigger-wait path after cron stop completes.
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned before trigger finished: %v", err)
	default:
	}
	close(release)
	if err := <-triggerDone; err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func TestSchedulerStopNotifiesTriggerBeforeCronStop(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatal(err)
	}
	cronStarted := make(chan struct{})
	cronRelease := make(chan struct{})
	if err := s.AddJob("cron-block", "* * * * * *", func(context.Context) error {
		select {
		case cronStarted <- struct{}{}:
		default:
		}
		<-cronRelease
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	triggerStarted := make(chan struct{})
	triggerRelease := make(chan struct{})
	if err := s.AddJob("trigger-block", "0 0 0 1 1 *", func(context.Context) error {
		close(triggerStarted)
		<-triggerRelease
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(context.Background()) }()
	select {
	case <-cronStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("cron job did not start")
	}
	triggerDone := make(chan error, 1)
	go func() { triggerDone <- s.Trigger(context.Background(), "trigger-block") }()
	<-triggerStarted

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stopDone := make(chan error, 1)
	go func() { stopDone <- s.Stop(stopCtx) }()
	time.Sleep(30 * time.Millisecond)
	// Trigger completes while cron stop is still pending; Stop/Start observe notify.
	close(triggerRelease)
	if err := <-triggerDone; err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned before cron job finished: %v", err)
	default:
	}
	close(cronRelease)
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func TestSchedulerRestartAfterStop(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{}, 2)
	if err := s.AddJob("job", "* * * * *", func(context.Context) error {
		ran <- struct{}{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		startDone := make(chan error, 1)
		go func() { startDone <- s.Start(context.Background()) }()
		time.Sleep(10 * time.Millisecond)
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		if err := s.Stop(stopCtx); err != nil {
			cancel()
			t.Fatalf("Stop() error = %v", err)
		}
		cancel()
		select {
		case err := <-startDone:
			if err != nil {
				t.Fatalf("Start() error = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Start did not return")
		}
	}
}

func TestSchedulerStartReturnsOnStopTimeoutWithHungTrigger(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	if err := s.AddJob("ignore-ctx", "* * * * *", func(context.Context) error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() { startDone <- s.Start(context.Background()) }()
	triggerDone := make(chan error, 1)
	go func() { triggerDone <- s.Trigger(context.Background(), "ignore-ctx") }()
	<-started

	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := s.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop(timeout) error = %v, want DeadlineExceeded", err)
	}
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not return after Stop timeout")
	}
	close(release)
	if err := <-triggerDone; err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	finalCtx, finalCancel := context.WithTimeout(context.Background(), time.Second)
	defer finalCancel()
	if err := s.Stop(finalCtx); err != nil {
		t.Fatalf("Stop(after trigger release) error = %v", err)
	}
}

func TestSchedulerStartIdempotentAndDeadline(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- s.Start(context.Background()) }()
	go func() { second <- s.Start(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	if err := s.Stop(stopCtx); err != nil {
		cancel()
		t.Fatalf("Stop() error = %v", err)
	}
	cancel()
	for i, ch := range []chan error{first, second} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("Start[%d] error = %v", i, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("Start[%d] did not return", i)
		}
	}

	// Start context deadline releases a hung trigger without waiting forever.
	s2, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	if err := s2.AddJob("hung", "* * * * *", func(context.Context) error {
		close(started)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	startCtx, startCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer startCancel()
	startDone := make(chan error, 1)
	go func() { startDone <- s2.Start(startCtx) }()
	triggerDone := make(chan error, 1)
	go func() { triggerDone <- s2.Trigger(context.Background(), "hung") }()
	<-started
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Start(deadline) error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not return after context deadline")
	}
	close(release)
	if err := <-triggerDone; err != nil {
		t.Fatalf("Trigger() error = %v", err)
	}
	finalCtx, finalCancel := context.WithTimeout(context.Background(), time.Second)
	defer finalCancel()
	if err := s2.Stop(finalCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}
