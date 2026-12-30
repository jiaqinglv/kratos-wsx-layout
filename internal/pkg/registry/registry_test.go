package registry

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	if d, err := New(Options{Kind: "direct"}); err != nil || d != nil {
		t.Fatalf("New(direct) = %v, %v", d, err)
	}
	if d, err := New(Options{}); err != nil || d != nil {
		t.Fatalf("New(empty) = %v, %v", d, err)
	}
	if _, err := New(Options{Kind: "static"}); err == nil {
		t.Fatal("New(static empty) error = nil")
	}
	if _, err := New(Options{Kind: "dns"}); err == nil {
		t.Fatal("New(dns empty) error = nil")
	}
	if _, err := New(Options{Kind: "consul"}); err == nil {
		t.Fatal("New(unsupported) error = nil")
	}
	if d, err := New(Options{Kind: "static", Nodes: []string{"127.0.0.1:9000"}}); err != nil || d == nil {
		t.Fatalf("New(static) = %v, %v", d, err)
	}
	if d, err := New(Options{Kind: "dns", DNSName: "localhost", DNSPort: 9000, RefreshInterval: time.Millisecond}); err != nil || d == nil {
		t.Fatalf("New(dns) = %v, %v", d, err)
	}
}

func TestStaticDiscovery(t *testing.T) {
	d := NewStatic([]string{"127.0.0.1:9000", "grpc://127.0.0.2:9000", ""}, false, "v1")
	ctx := context.Background()
	instances, err := d.GetService(ctx, "svc")
	if err != nil {
		t.Fatalf("GetService() error = %v", err)
	}
	if len(instances) != 2 {
		t.Fatalf("instances = %d, want 2", len(instances))
	}
	if instances[0].Endpoints[0] != "grpcs://127.0.0.1:9000" {
		t.Fatalf("endpoint = %q", instances[0].Endpoints[0])
	}
	if instances[1].Endpoints[0] != "grpcs://127.0.0.2:9000" {
		t.Fatalf("endpoint 2 = %q", instances[1].Endpoints[0])
	}
	insecure := NewStatic([]string{"127.0.0.1:9000"}, true, "")
	w, err := insecure.Watch(ctx, "svc")
	if err != nil {
		t.Fatalf("Watch() error = %v", err)
	}
	got, err := w.Next()
	if err != nil || len(got) != 1 || got[0].Endpoints[0] != "grpc://127.0.0.1:9000" {
		t.Fatalf("Watch.Next() = %+v, %v", got, err)
	}
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = w.Stop()
	}()
	if _, err := w.Next(); err == nil {
		t.Fatal("Next after Stop error = nil")
	}
	if err := w.Stop(); err != nil {
		t.Fatalf("second Stop error = %v", err)
	}
}

func TestDNSDiscovery(t *testing.T) {
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		return []string{"127.0.0.1"}, nil
	}
	d := NewDNS("localhost", 9000, 20*time.Millisecond, true, "v1")
	ctx := context.Background()
	instances, err := d.GetService(ctx, "svc")
	if err != nil {
		t.Fatalf("GetService() error = %v", err)
	}
	if len(instances) == 0 {
		t.Fatal("no instances resolved for localhost")
	}
	w, err := d.Watch(ctx, "svc")
	if err != nil {
		t.Fatalf("Watch() error = %v", err)
	}
	got, err := w.Next()
	if err != nil || len(got) == 0 {
		t.Fatalf("Watch.Next() = %+v, %v", got, err)
	}
	if err := w.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if _, err := w.Next(); err == nil {
		t.Fatal("Next after Stop error = nil")
	}
	// context cancellation closes watch
	ctx2, cancel := context.WithCancel(context.Background())
	w2, err := d.Watch(ctx2, "svc")
	if err != nil {
		t.Fatalf("Watch(ctx2) error = %v", err)
	}
	_, _ = w2.Next()
	cancel()
	time.Sleep(20 * time.Millisecond)
	if _, err := w2.Next(); err == nil {
		t.Fatal("Next after ctx cancel error = nil")
	}
}

func TestDefaultDNSLookupHostHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := dnsLookupHost(ctx, net.DefaultResolver, "localhost"); err == nil {
		t.Fatal("default lookup with canceled context error = nil")
	}
}
