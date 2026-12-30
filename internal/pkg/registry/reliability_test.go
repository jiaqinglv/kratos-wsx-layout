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

func TestDNSWatcherPropagatesEmptyAndSkipsLookupErrors(t *testing.T) {
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	var calls atomic.Int32
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		switch calls.Add(1) {
		case 1:
			return nil, errors.New("temporary lookup failure")
		case 2:
			return []string{"10.0.0.1"}, nil
		default:
			return nil, nil
		}
	}
	d := NewDNS("example.svc", 9000, 10*time.Millisecond, true, "v1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, err := d.Watch(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop() }()
	instances, err := w.Next()
	if err != nil {
		t.Fatalf("Next(first) error = %v", err)
	}
	if len(instances) != 1 || instances[0].Endpoints[0] != "grpc://10.0.0.1:9000" {
		t.Fatalf("instances = %+v", instances)
	}
	instances, err = w.Next()
	if err != nil {
		t.Fatalf("Next(empty) error = %v", err)
	}
	if len(instances) != 0 {
		t.Fatalf("instances after DNS removal = %+v, want empty", instances)
	}
}

func TestDNSWatcherFirstEmptyResultEmitted(t *testing.T) {
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		return nil, nil
	}
	d := NewDNS("empty.svc", 9000, time.Hour, true, "v1")
	w, err := d.Watch(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop() }()
	type result struct {
		instances []*kratosregistry.ServiceInstance
		err       error
	}
	ch := make(chan result, 1)
	go func() {
		instances, err := w.Next()
		ch <- result{instances: instances, err: err}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("Next() error = %v", got.err)
		}
		if len(got.instances) != 0 {
			t.Fatalf("Next() = %+v, want empty instances", got.instances)
		}
	case <-time.After(time.Second):
		t.Fatal("first empty DNS result was not emitted")
	}
}

func TestDNSWatcherLookupErrorDoesNotKillWatch(t *testing.T) {
	orig := dnsLookupHost
	defer func() { dnsLookupHost = orig }()
	var calls atomic.Int32
	dnsLookupHost = func(context.Context, *net.Resolver, string) ([]string, error) {
		switch calls.Add(1) {
		case 1:
			return nil, errors.New("temporary lookup failure")
		default:
			return []string{"10.0.0.9"}, nil
		}
	}
	d := NewDNS("flaky.svc", 9000, 5*time.Millisecond, true, "")
	w, err := d.Watch(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop() }()
	ch := make(chan error, 1)
	go func() {
		instances, err := w.Next()
		if err == nil && (len(instances) != 1 || instances[0].Endpoints[0] != "grpc://10.0.0.9:9000") {
			err = errors.New("unexpected instances")
		}
		ch <- err
	}()
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("Next() after transient lookup failure = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("watch stopped after transient lookup failure")
	}
}
