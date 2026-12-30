package registry

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestRegistryExtraBranches(t *testing.T) {
	d, err := New(Options{Kind: "dns", DNSName: "localhost"})
	if err != nil {
		t.Fatalf("New(dns defaults) = %v", err)
	}
	dns := d.(*DNS)
	if dns.port != 9000 || dns.interval != 30*time.Second {
		t.Fatalf("dns defaults = %+v", dns)
	}
	// static watcher stops when context cancelled
	ctx, cancel := context.WithCancel(context.Background())
	w, err := NewStatic([]string{"127.0.0.1:9000"}, true, "").Watch(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Next(); err != nil {
		t.Fatalf("first Next() error = %v", err)
	}
	cancel()
	time.Sleep(20 * time.Millisecond)
	if _, err := w.Next(); err == nil {
		t.Fatal("Next after context cancel error = nil")
	}
	// DNS lookup error（打桩避免依赖真实 DNS 环境）
	origLookup := dnsLookupHost
	defer func() { dnsLookupHost = origLookup }()
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		return nil, errors.New("lookup failed")
	}
	bad := NewDNS("invalid-name-that-does-not-exist.invalid", 9000, time.Second, true, "")
	if _, err := bad.GetService(context.Background(), "svc"); err == nil {
		t.Fatal("GetService(invalid dns) error = nil")
	}
	// DNS resolve error direct
	if _, err := bad.resolve(context.Background()); err == nil {
		t.Fatal("resolve(invalid dns) error = nil")
	}
}

func TestDNSWatcherStopAndCancel(t *testing.T) {
	origLookup := dnsLookupHost
	defer func() { dnsLookupHost = origLookup }()
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		return []string{"127.0.0.1"}, nil
	}
	d := NewDNS("localhost", 9000, time.Hour, true, "")
	// context 取消后后台 goroutine 退出。
	ctx, cancel := context.WithCancel(context.Background())
	w, err := d.Watch(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Next(); err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	cancel()
	if err := w.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if _, err := w.Next(); err == nil {
		t.Fatal("Next after cancel error = nil")
	}

	// Stop 主动关闭后台 goroutine。
	w2, err := d.Watch(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.Next(); err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	if err := w2.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if _, err := w2.Next(); err == nil {
		t.Fatal("Next after Stop error = nil")
	}
}
