package health

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

func TestChecker(t *testing.T) {
	checker := New(
		Probe{Name: "ok", Check: func(context.Context) error { return nil }},
		Probe{Name: "empty"},
	)
	checker.Add(Probe{Name: "bad", Check: func(context.Context) error { return errors.New("down") }})
	results, ready := checker.Check(context.Background())
	if ready {
		t.Fatal("Check() ready = true with failing probe")
	}
	if results["ok"].Status != "ok" || results["bad"].Status != "down" || results["bad"].Error == "" {
		t.Fatalf("results = %+v", results)
	}
	if _, ok := results["empty"]; ok {
		t.Fatal("empty probe registered")
	}

	healthy := New(Probe{Name: "ok", Check: func(context.Context) error { return nil }})
	if _, ready := healthy.Check(context.Background()); !ready {
		t.Fatal("healthy Check() ready = false")
	}

	live := httptest.NewRecorder()
	healthy.HTTPHandler(true).ServeHTTP(live, httptest.NewRequest("GET", "/healthz", nil))
	if live.Code != 200 || live.Body.Len() == 0 {
		t.Fatalf("live status=%d body=%q", live.Code, live.Body.String())
	}
	readyRec := httptest.NewRecorder()
	healthy.HTTPHandler(false).ServeHTTP(readyRec, httptest.NewRequest("GET", "/readyz", nil))
	if readyRec.Code != 200 {
		t.Fatalf("ready status = %d", readyRec.Code)
	}
	notReadyRec := httptest.NewRecorder()
	checker.HTTPHandler(false).ServeHTTP(notReadyRec, httptest.NewRequest("GET", "/readyz", nil))
	if notReadyRec.Code != 503 {
		t.Fatalf("not ready status = %d", notReadyRec.Code)
	}
	var nilChecker *Checker
	nilRec := httptest.NewRecorder()
	nilChecker.HTTPHandler(false).ServeHTTP(nilRec, httptest.NewRequest("GET", "/readyz", nil))
	if nilRec.Code != 200 {
		t.Fatalf("nil checker status = %d", nilRec.Code)
	}
	if err := nilChecker.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatalf("nil WaitReady error = %v", err)
	}
	if err := healthy.WaitReady(context.Background(), time.Second); err != nil {
		t.Fatalf("WaitReady error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := checker.WaitReady(ctx, 50*time.Millisecond); err == nil {
		t.Fatal("WaitReady(failing) error = nil")
	}
}

func TestCheckerEmpty(t *testing.T) {
	results, ready := New().Check(context.Background())
	if !ready || len(results) != 0 {
		t.Fatalf("empty checker = %+v, ready=%v", results, ready)
	}
}

func TestCheckerBoundedWaitOnUnresponsiveProbe(t *testing.T) {
	orig := probeTimeout
	probeTimeout = 30 * time.Millisecond
	defer func() { probeTimeout = orig }()

	release := make(chan struct{})
	finished := make(chan struct{})
	checker := New(Probe{Name: "hang", Check: func(context.Context) error {
		defer close(finished)
		<-release
		return nil
	}})
	start := time.Now()
	results, ready := checker.Check(context.Background())
	if ready {
		t.Fatal("ready = true for unresponsive probe")
	}
	if time.Since(start) > time.Second {
		t.Fatal("Check() was not bounded")
	}
	if results["hang"].Status != "down" || results["hang"].Error == "" {
		t.Fatalf("hang result = %+v", results["hang"])
	}
	close(release)
	<-finished
}

func TestCheckerHonorsContextCancellation(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	checker := New(Probe{Name: "hang", Check: func(context.Context) error {
		defer close(finished)
		<-release
		return nil
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	results, ready := checker.Check(ctx)
	if ready || results["hang"].Status != "down" {
		t.Fatalf("Check(canceled) = %+v, ready=%v", results, ready)
	}
	close(release)
	<-finished
}

func TestCheckerProbeTimeoutAndHTTPStatus(t *testing.T) {
	orig := probeTimeout
	probeTimeout = 20 * time.Millisecond
	defer func() { probeTimeout = orig }()

	checker := New(Probe{Name: "ctx", Check: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}})
	results, ready := checker.Check(context.Background())
	if ready || results["ctx"].Status != "down" || results["ctx"].Error == "" {
		t.Fatalf("Check(timeout) = %+v, ready=%v", results, ready)
	}
	rec := httptest.NewRecorder()
	checker.HTTPHandler(false).ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	if rec.Code != 503 {
		t.Fatalf("timeout readyz status = %d, want 503", rec.Code)
	}
}

func TestCheckerConcurrentProbes(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	probe := func(context.Context) error {
		started <- struct{}{}
		<-release
		return nil
	}
	checker := New(
		Probe{Name: "a", Check: probe},
		Probe{Name: "b", Check: probe},
	)
	type result struct {
		results map[string]Result
		ready   bool
	}
	ch := make(chan result, 1)
	go func() {
		results, ready := checker.Check(context.Background())
		ch <- result{results: results, ready: ready}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("probes did not run concurrently")
		}
	}
	close(release)
	got := <-ch
	if !got.ready || len(got.results) != 2 {
		t.Fatalf("concurrent results = %+v ready=%v", got.results, got.ready)
	}
}
