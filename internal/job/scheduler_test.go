package job

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestSchedulerRunsJobAndStops(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}

	ran := make(chan struct{}, 1)
	if err := s.AddJob("test", "* * * * * *", func(ctx context.Context) error {
		select {
		case ran <- struct{}{}:
		default:
		}
		return nil
	}); err != nil {
		t.Fatalf("AddJob() error = %v", err)
	}
	failed := make(chan struct{}, 1)
	if err := s.AddJob("failing", "* * * * * *", func(context.Context) error {
		select {
		case failed <- struct{}{}:
		default:
		}
		return errors.New("job failed")
	}); err != nil {
		t.Fatalf("AddJob(failing) error = %v", err)
	}

	startErr := make(chan error, 1)
	go func() { startErr <- s.Start(context.Background()) }()

	select {
	case <-ran:
	case <-time.After(4 * time.Second):
		t.Fatal("scheduled job did not run")
	}
	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("failing job did not run")
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	select {
	case err := <-startErr:
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start() did not return after Stop()")
	}
}

func TestNewSchedulerOptions(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{
		Location: time.UTC,
		Seconds:  true,
		Logger:   discardLogger(),
	})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if err := s.AddJob("every-second", "* * * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("AddJob(seconds spec) error = %v", err)
	}
}

func TestRegisterTodoJobs(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if err := RegisterTodoJobs(s, nil, nil, discardLogger()); err != nil {
		t.Fatalf("RegisterTodoJobs() error = %v", err)
	}
}

func TestSlogAdapter(t *testing.T) {
	a := &slogAdapter{logger: discardLogger()}
	a.Info("cron info", "key", "value")
	a.Error(errors.New("cron error"), "cron failed", "key", "value")
}

func TestAddJobValidatesInput(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if err := s.AddJob("nil", "* * * * *", nil); err == nil {
		t.Fatal("AddJob(nil job) error = nil, want error")
	}
	if err := s.AddJob("bad", "not a spec", func(context.Context) error { return nil }); err == nil {
		t.Fatal("AddJob(bad spec) error = nil, want error")
	}
	if err := s.AddJob("descriptor", "@every 1s", func(context.Context) error { return nil }); err == nil {
		t.Fatal("AddJob(descriptor spec) error = nil, want error")
	}
}

func TestStopWithoutStart(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}
