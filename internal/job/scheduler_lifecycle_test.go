package job

import (
	"context"
	"testing"
	"time"
)

// TestSchedulerWaitStoppedForceStopAfterCronDone 覆盖 cron 已停止但仍有在途
// Trigger 时，Start 等待路径被 forceStop 解除的分支。
func TestSchedulerWaitStoppedForceStopAfterCronDone(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	life := newLifecycle(context.Background())
	life.started = true
	life.active = true
	s.mu.Lock()
	s.life = life
	s.triggers[1] = func() {}
	s.mu.Unlock()
	stopCtx, cancel := context.WithCancel(context.Background())
	cancel()
	life.stopOnce.Do(func() {})
	life.cronStopCtx = stopCtx
	go func() {
		life.force()
	}()
	done := make(chan struct{})
	go func() {
		s.waitStopped(life)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("waitStopped did not return on forceStop")
	}
}

// TestSchedulerStartAfterPreStartStopReturns 覆盖 Stop 先于 Start 执行时
// Start 直接返回，不再创建新生命周期并永久阻塞。
func TestSchedulerStartAfterPreStartStopReturns(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Stop(stopCtx); err != nil {
		t.Fatalf("Stop(before start) error = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Start(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start(after pre-start stop) error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Start hung after pre-start Stop")
	}
}
