package idempotency

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/transport"
)

func TestStoreDeduplicatesConcurrent(t *testing.T) {
	store := NewStore(time.Minute)
	var calls atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]any, 5)
	errsList := make([]error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errsList[i] = store.Do(context.Background(), "key", func(context.Context) (any, error) {
				calls.Add(1)
				time.Sleep(10 * time.Millisecond)
				return "reply", nil
			})
		}(i)
	}
	close(start)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("loader called %d times, want 1", calls.Load())
	}
	for i := range results {
		if results[i] != "reply" || errsList[i] != nil {
			t.Fatalf("result[%d] = %v, %v", i, results[i], errsList[i])
		}
	}
}

func TestStoreTTL(t *testing.T) {
	store := NewStore(time.Minute)
	now := time.Unix(1000, 0)
	store.now = func() time.Time { return now }
	count := 0
	_, _ = store.Do(context.Background(), "k", func(context.Context) (any, error) { count++; return 1, nil })
	_, _ = store.Do(context.Background(), "k", func(context.Context) (any, error) { count++; return 2, nil })
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	now = now.Add(2 * time.Minute)
	_, _ = store.Do(context.Background(), "k", func(context.Context) (any, error) { count++; return 3, nil })
	if count != 2 {
		t.Fatalf("count after expiry = %d, want 2", count)
	}
}

func TestStoreContextCancelWaiting(t *testing.T) {
	store := NewStore(time.Minute)
	block := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_, _ = store.Do(context.Background(), "k", func(context.Context) (any, error) {
			close(started)
			<-block
			return "ok", nil
		})
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := store.Do(ctx, "k", func(context.Context) (any, error) { return nil, nil }); err == nil {
		t.Fatal("Do(waiting cancelled) error = nil")
	}
	close(block)
}

type header map[string][]string

func (h header) Get(k string) string {
	if v := h[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (h header) Set(k, v string) { h[k] = []string{v} }
func (h header) Add(k, v string) { h[k] = append(h[k], v) }
func (h header) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	return keys
}
func (h header) Values(k string) []string { return h[k] }

type testTransport struct {
	header header
	method string
	op     string
	kind   transport.Kind
}

func (t *testTransport) Kind() transport.Kind            { return t.kind }
func (t *testTransport) Endpoint() string                { return "x" }
func (t *testTransport) Operation() string               { return t.op }
func (t *testTransport) RequestHeader() transport.Header { return t.header }
func (t *testTransport) ReplyHeader() transport.Header   { return header{} }
func (t *testTransport) Request() *http.Request {
	return httptest.NewRequest(t.method, "/", nil)
}

func TestMiddleware(t *testing.T) {
	// disabled passthrough
	if reply, err := Server(MiddlewareOptions{})(func(context.Context, any) (any, error) { return "x", nil })(context.Background(), nil); err != nil || reply != "x" {
		t.Fatalf("disabled = %v, %v", reply, err)
	}
	// no transport passthrough
	enabled := Server(MiddlewareOptions{Enabled: true})
	if reply, err := enabled(func(context.Context, any) (any, error) { return "y", nil })(context.Background(), nil); err != nil || reply != "y" {
		t.Fatalf("no transport = %v, %v", reply, err)
	}

	calls := 0
	handler := enabled(func(ctx context.Context, req any) (any, error) {
		calls++
		return "reply", nil
	})
	tr := &testTransport{header: header{"Idempotency-Key": {"abc"}}, method: http.MethodPost, op: "/v1/todos/create", kind: transport.KindHTTP}
	ctx := transport.NewServerContext(context.Background(), tr)
	for i := 0; i < 2; i++ {
		reply, err := handler(ctx, nil)
		if err != nil || reply != "reply" {
			t.Fatalf("call %d = %v, %v", i, reply, err)
		}
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	// GET bypasses protection
	getTr := &testTransport{header: header{}, method: http.MethodGet, op: "/v1/todos/list", kind: transport.KindHTTP}
	if _, err := handler(transport.NewServerContext(context.Background(), getTr), nil); err != nil {
		t.Fatalf("GET call error = %v", err)
	}
	if calls != 2 {
		t.Fatalf("GET should bypass cache and call handler, calls = %d", calls)
	}

	// required missing key
	required := Server(MiddlewareOptions{Enabled: true, Required: true})
	_, err := required(func(context.Context, any) (any, error) { return "ok", nil })(
		transport.NewServerContext(context.Background(), &testTransport{header: header{}, method: http.MethodPost, op: "/op", kind: transport.KindHTTP}), nil)
	if err == nil {
		t.Fatal("required missing key error = nil")
	}

	// explicit methods list matching operation prefix
	filtered := Server(MiddlewareOptions{Enabled: true, Methods: []string{"/svc/Create"}})
	called := 0
	fh := filtered(func(context.Context, any) (any, error) { called++; return "ok", nil })
	if _, err := fh(transport.NewServerContext(context.Background(), &testTransport{header: header{}, method: "", op: "/svc/Create", kind: transport.KindGRPC}), nil); err != nil {
		t.Fatalf("grpc call error = %v", err)
	}
	if called != 1 {
		t.Fatalf("called = %d", called)
	}
	if _, err := fh(transport.NewServerContext(context.Background(), &testTransport{header: header{}, method: "", op: "/svc/List", kind: transport.KindGRPC}), nil); err != nil {
		t.Fatalf("unmatched call error = %v", err)
	}
}

func TestStorePanicReleasesWaiters(t *testing.T) {
	store := NewStore(time.Minute)
	started := make(chan struct{})
	block := make(chan struct{})
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		defer func() { _ = recover() }()
		_, _ = store.Do(context.Background(), "k", func(context.Context) (any, error) {
			close(started)
			<-block
			panic("boom")
		})
	}()
	<-started
	waiterDone := make(chan error, 1)
	go func() {
		_, err := store.Do(context.Background(), "k", func(context.Context) (any, error) { return "second", nil })
		waiterDone <- err
	}()
	time.Sleep(10 * time.Millisecond)
	close(block)
	select {
	case err := <-waiterDone:
		if err == nil {
			t.Fatal("waiter error = nil")
		}
	case <-time.After(time.Second):
		t.Fatal("waiter blocked after panic")
	}
	<-firstDone
	// 发生 panic 的 key 不应缓存失败结果，后续请求应重新执行
	result, err := store.Do(context.Background(), "k", func(context.Context) (any, error) { return "recovered", nil })
	if err != nil || result != "recovered" {
		t.Fatalf("Do(after panic) = %v, %v", result, err)
	}
}
