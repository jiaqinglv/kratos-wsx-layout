package registry

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	kratosregistry "github.com/go-kratos/kratos/v3/registry"
)

func TestDNSDefaultsValidationAndStableIDs(t *testing.T) {
	d := NewDNS(" example.svc ", 9000, 0, true, "v1")
	if d.name != "example.svc" {
		t.Fatalf("name = %q, want trimmed", d.name)
	}
	if d.interval != defaultDNSInterval {
		t.Fatalf("zero interval = %s, want %s", d.interval, defaultDNSInterval)
	}

	if _, err := New(Options{Kind: "dns", DNSName: "example.svc", DNSPort: -1}); err == nil {
		t.Fatal("New(negative port) error = nil")
	}
	if _, err := New(Options{Kind: "dns", DNSName: "example.svc", DNSPort: 70000}); err == nil {
		t.Fatal("New(port too large) error = nil")
	}

	for _, bad := range []*DNS{
		NewDNS("   ", 9000, time.Second, true, ""),
		NewDNS("example.svc", 0, time.Second, true, ""),
		NewDNS("example.svc", 70000, time.Second, true, ""),
	} {
		if _, err := bad.GetService(context.Background(), "svc"); err == nil {
			t.Fatalf("GetService(%+v) error = nil", bad)
		}
		if _, err := bad.Watch(context.Background(), "svc"); err == nil {
			t.Fatalf("Watch(%+v) error = nil", bad)
		}
	}

	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		return []string{"10.0.0.2", "10.0.0.1", "10.0.0.2", "  ", "10.0.0.3"}, nil
	}
	instances, err := d.GetService(context.Background(), "svc")
	if err != nil {
		t.Fatalf("GetService() error = %v", err)
	}
	if len(instances) != 3 {
		t.Fatalf("instances = %d, want 3", len(instances))
	}
	wantIDs := []string{"svc-10.0.0.1:9000", "svc-10.0.0.2:9000", "svc-10.0.0.3:9000"}
	for i, ins := range instances {
		if ins.ID != wantIDs[i] {
			t.Fatalf("instances[%d].ID = %q, want %q", i, ins.ID, wantIDs[i])
		}
		if ins.Endpoints[0] != "grpc://"+wantIDs[i][len("svc-"):] {
			t.Fatalf("instances[%d].Endpoints = %v", i, ins.Endpoints)
		}
	}
}

func TestResolveOrderIndependentAndStaticDedup(t *testing.T) {
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	var order atomic.Int32
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		if order.Add(1) == 1 {
			return []string{"10.0.0.2", "10.0.0.1"}, nil
		}
		return []string{"10.0.0.1", "10.0.0.2", "10.0.0.1"}, nil
	}
	d := NewDNS("example.svc", 9000, time.Second, true, "")
	first, err := d.GetService(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.GetService(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if instancesKey(first) != instancesKey(second) {
		t.Fatalf("order change altered instances key: %q vs %q", instancesKey(first), instancesKey(second))
	}

	static := NewStatic([]string{
		"grpcs://127.0.0.1:9000",
		"127.0.0.1:9000",
		"grpc://127.0.0.2:9000",
		"   ",
	}, false, "v1")
	instances, err := static.GetService(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if len(instances) != 2 {
		t.Fatalf("static instances = %d, want 2: %+v", len(instances), instances)
	}
	if instances[0].ID != "svc-127.0.0.1:9000" || instances[0].Endpoints[0] != "grpcs://127.0.0.1:9000" {
		t.Fatalf("static instance 0 = %+v", instances[0])
	}
	if instances[1].ID != "svc-127.0.0.2:9000" {
		t.Fatalf("static instance 1 = %+v", instances[1])
	}

	// Stop before first Next returns canceled.
	w, err := static.Watch(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Stop()
	if _, err := w.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after immediate Stop error = %v", err)
	}
}

func TestDNSWatcherIgnoresReorderAndEmitsChanges(t *testing.T) {
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	var calls atomic.Int32
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		switch calls.Add(1) {
		case 1:
			return []string{"10.0.0.2", "10.0.0.1"}, nil
		case 2:
			return []string{"10.0.0.1", "10.0.0.2", "10.0.0.1"}, nil
		default:
			return []string{"10.0.0.3", "10.0.0.1"}, nil
		}
	}
	d := NewDNS("example.svc", 9000, 5*time.Millisecond, true, "v1")
	ctx := context.Background()
	w, err := d.Watch(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop() }()
	first, err := w.Next()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || first[0].ID != "svc-10.0.0.1:9000" || first[1].ID != "svc-10.0.0.2:9000" {
		t.Fatalf("first = %+v", first)
	}
	// 第二轮仅为顺序变化与重复，不应触发更新；第三轮新增节点才返回。
	second, err := w.Next()
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 2 || second[0].ID != "svc-10.0.0.1:9000" || second[1].ID != "svc-10.0.0.3:9000" {
		t.Fatalf("second = %+v", second)
	}
}

func TestDNSWatcherStopUnblocksNextAndCancelsLookup(t *testing.T) {
	// 阻塞在 Next 的调用方在 Stop 后返回。
	w := &dnsWatcher{updates: make(chan []*kratosregistry.ServiceInstance), done: make(chan struct{})}
	errCh := make(chan error, 1)
	go func() {
		_, err := w.Next()
		errCh <- err
	}()
	time.Sleep(10 * time.Millisecond)
	_ = w.Stop()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after Stop error = %v", err)
	}

	// 取消发生时若正在等待下游接收更新，run 也会及时退出。
	origEarly := dnsLookupHost
	defer func() { dnsLookupHost = origEarly }()
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		return []string{"10.0.0.1"}, nil
	}
	blockedDNS := NewDNS("example.svc", 9000, time.Hour, true, "")
	blockedCtx, cancelBlocked := context.WithCancel(context.Background())
	blockedWatcher := &dnsWatcher{
		dns:     blockedDNS,
		service: "svc",
		updates: make(chan []*kratosregistry.ServiceInstance),
		done:    make(chan struct{}),
		exit:    make(chan struct{}),
	}
	go blockedWatcher.run(blockedCtx)
	time.Sleep(10 * time.Millisecond)
	cancelBlocked()
	select {
	case <-blockedWatcher.exit:
	case <-time.After(time.Second):
		t.Fatal("run did not exit on context cancellation")
	}

	// Stop 取消在途 DNS 解析，避免后台 goroutine 泄漏。
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	started := make(chan struct{})
	lookupDone := make(chan struct{})
	dnsLookupHost = func(ctx context.Context, _ *net.Resolver, _ string) ([]string, error) {
		close(started)
		<-ctx.Done()
		close(lookupDone)
		return nil, ctx.Err()
	}
	d := NewDNS("example.svc", 9000, time.Hour, true, "")
	watcher, err := d.Watch(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	_ = watcher.Stop()
	select {
	case <-lookupDone:
	case <-time.After(time.Second):
		t.Fatal("Stop did not cancel in-flight lookup")
	}
	if _, err := watcher.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after Stop error = %v", err)
	}
}
