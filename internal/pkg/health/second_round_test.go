package health

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckerSharesInFlightProbe(t *testing.T) {
	orig := probeTimeout
	probeTimeout = time.Second
	defer func() { probeTimeout = orig }()

	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	checker := New(Probe{Name: "hang", Check: func(ctx context.Context) error {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})

	type result struct {
		results map[string]Result
		ready   bool
	}
	first := make(chan result, 1)
	go func() {
		results, ready := checker.Check(context.Background())
		first <- result{results: results, ready: ready}
	}()
	<-started
	second := make(chan result, 1)
	go func() {
		results, ready := checker.Check(context.Background())
		second <- result{results: results, ready: ready}
	}()
	waitForWaiters(t, checker, 2)
	close(release)
	for _, ch := range []chan result{first, second} {
		select {
		case got := <-ch:
			if !got.ready || got.results["hang"].Status != "ok" {
				t.Fatalf("shared Check = %+v ready=%v", got.results, got.ready)
			}
		case <-time.After(time.Second):
			t.Fatal("shared Check did not finish")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1 (shared in-flight)", got)
	}
}

func waitForWaiters(t *testing.T, checker *Checker, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		checker.mu.RLock()
		got := 0
		if len(checker.probes) > 0 && checker.probes[0].inflight != nil {
			got = checker.probes[0].inflight.waiters
		}
		checker.mu.RUnlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("waiters did not reach %d", want)
}

func TestCheckerRetriesHungProbeAfterTimeout(t *testing.T) {
	orig := probeTimeout
	probeTimeout = 25 * time.Millisecond
	defer func() { probeTimeout = orig }()

	var calls atomic.Int32
	releaseFirst := make(chan struct{})
	firstStarted := make(chan struct{})
	first := atomic.Bool{}
	checker := New(Probe{Name: "hang", Check: func(context.Context) error {
		calls.Add(1)
		if first.CompareAndSwap(false, true) {
			close(firstStarted)
			<-releaseFirst
			return nil
		}
		return nil
	}})

	type result struct {
		results map[string]Result
		ready   bool
	}
	firstCh := make(chan result, 1)
	go func() {
		results, ready := checker.Check(context.Background())
		firstCh <- result{results: results, ready: ready}
	}()
	<-firstStarted
	got := <-firstCh
	if got.ready || got.results["hang"].Status != "down" || got.results["hang"].Error == "" {
		t.Fatalf("timed out Check = %+v ready=%v", got.results, got.ready)
	}

	// 超时后旧调用被摘除，下一次检查必须重新探测而不是复用挂起结果。
	results, ready := checker.Check(context.Background())
	if !ready || results["hang"].Status != "ok" {
		t.Fatalf("retry Check = %+v ready=%v", results, ready)
	}
	if gotCalls := calls.Load(); gotCalls != 2 {
		t.Fatalf("probe calls = %d, want 2", gotCalls)
	}

	// 释放旧的挂起探针，其完成不得清理或影响已完成的后续状态。
	checker.mu.RLock()
	notify := checker.notify
	checker.mu.RUnlock()
	close(releaseFirst)
	select {
	case <-notify:
	case <-time.After(time.Second):
		t.Fatal("abandoned probe did not complete")
	}
}

func TestCheckerRecoversProbePanic(t *testing.T) {
	var calls atomic.Int32
	checker := New(Probe{Name: "panic", Check: func(context.Context) error {
		calls.Add(1)
		panic("kaboom")
	}})
	results, ready := checker.Check(nil) //nolint:staticcheck
	if ready || results["panic"].Status != "down" {
		t.Fatalf("panic Check = %+v ready=%v", results, ready)
	}
	if !strings.Contains(results["panic"].Error, "panic") || !strings.Contains(results["panic"].Error, "kaboom") {
		t.Fatalf("panic error = %q", results["panic"].Error)
	}
	if _, ready := checker.Check(context.Background()); ready {
		t.Fatal("second panic Check ready = true")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("panic probe calls = %d, want 2", got)
	}
}

func TestCheckerConcurrentCancelKeepsSharedProbe(t *testing.T) {
	orig := probeTimeout
	probeTimeout = time.Second
	defer func() { probeTimeout = orig }()

	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	checker := New(Probe{Name: "dep", Check: func(context.Context) error {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return nil
	}})

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstDone := make(chan bool, 1)
	go func() {
		_, ready := checker.Check(firstCtx)
		firstDone <- ready
	}()
	<-started
	secondDone := make(chan bool, 1)
	go func() {
		_, ready := checker.Check(context.Background())
		secondDone <- ready
	}()
	waitForWaiters(t, checker, 2)

	cancelFirst()
	select {
	case ready := <-firstDone:
		if ready {
			t.Fatal("canceled Check ready = true")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled Check blocked")
	}
	close(release)
	select {
	case ready := <-secondDone:
		if !ready {
			t.Fatal("shared Check not ready after peer cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("shared Check blocked")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
}

func TestHTTPReadyzRedactsProbeErrors(t *testing.T) {
	const secret = "connection refused: password=super-secret"
	checker := New(Probe{Name: "database", Check: func(context.Context) error {
		return errors.New(secret)
	}})
	results, ready := checker.Check(context.Background())
	if ready || results["database"].Error != secret {
		t.Fatalf("internal Check = %+v ready=%v", results, ready)
	}
	rec := httptest.NewRecorder()
	checker.HTTPHandler(false).ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	if rec.Code != 503 {
		t.Fatalf("readyz status = %d, want 503", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, secret) || strings.Contains(body, "super-secret") {
		t.Fatalf("readyz leaked probe error: %s", body)
	}
	if strings.Contains(body, `"error"`) {
		t.Fatalf("readyz exposed error field: %s", body)
	}
	if !strings.Contains(body, `"database"`) || !strings.Contains(body, `"unavailable"`) {
		t.Fatalf("readyz body = %s", body)
	}
}

func TestCheckerWaitsForAllProbesOnNotify(t *testing.T) {
	fastDone := make(chan struct{})
	releaseSlow := make(chan struct{})
	checker := New(
		Probe{Name: "fast", Check: func(context.Context) error {
			close(fastDone)
			return nil
		}},
		Probe{Name: "slow", Check: func(context.Context) error {
			<-fastDone
			<-releaseSlow
			return nil
		}},
	)
	done := make(chan bool, 1)
	go func() {
		_, ready := checker.Check(context.Background())
		done <- ready
	}()
	time.Sleep(10 * time.Millisecond)
	close(releaseSlow)
	select {
	case ready := <-done:
		if !ready {
			t.Fatal("Check() not ready after slow probe")
		}
	case <-time.After(time.Second):
		t.Fatal("Check() did not finish")
	}
}

func TestCheckerProbeErrorResult(t *testing.T) {
	checker := New(Probe{Name: "bad", Check: func(context.Context) error { return errors.New("boom") }})
	results, ready := checker.Check(context.Background())
	if ready || results["bad"].Status != "down" || results["bad"].Error != "boom" {
		t.Fatalf("results = %+v ready=%v", results, ready)
	}
}

func TestZeroValueCheckerWorks(t *testing.T) {
	var checker Checker
	checker.Add(Probe{Name: "ok", Check: func(context.Context) error { return nil }})
	results, ready := checker.Check(context.Background())
	if !ready || results["ok"].Status != "ok" {
		t.Fatalf("zero Checker = %+v ready=%v", results, ready)
	}
}

func TestCheckerBoundsResidualProbes(t *testing.T) {
	orig := probeTimeout
	probeTimeout = 10 * time.Millisecond
	defer func() { probeTimeout = orig }()

	var calls atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	checker := New(Probe{Name: "stuck", Check: func(context.Context) error {
		calls.Add(1)
		<-release
		return nil
	}})
	for i := 0; i < maxProbeInflight; i++ {
		results, ready := checker.Check(context.Background())
		if ready || results["stuck"].Status != "down" {
			t.Fatalf("timed out check %d = %+v ready=%v", i, results, ready)
		}
	}
	results, ready := checker.Check(context.Background())
	if ready || results["stuck"].Status != "down" || results["stuck"].Error != "probe still running" {
		t.Fatalf("bounded check = %+v ready=%v", results, ready)
	}
	if got := calls.Load(); got != maxProbeInflight {
		t.Fatalf("probe calls = %d, want %d", got, maxProbeInflight)
	}

	releaseOnce.Do(func() { close(release) })
	deadline := time.Now().Add(time.Second)
	for {
		checker.mu.RLock()
		running := checker.probes[0].running
		checker.mu.RUnlock()
		if running == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("residual probes did not finish, running=%d", running)
		}
		time.Sleep(time.Millisecond)
	}
	results, ready = checker.Check(context.Background())
	if !ready || results["stuck"].Status != "ok" {
		t.Fatalf("recovered check = %+v ready=%v", results, ready)
	}
	if got := calls.Load(); got != maxProbeInflight+1 {
		t.Fatalf("probe calls = %d, want %d", got, maxProbeInflight+1)
	}
}
