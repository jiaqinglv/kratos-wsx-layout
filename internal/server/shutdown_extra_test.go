package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/pkg/response"
	"kratos-wsx-layout/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc/codes"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// resetDefaultStreamTracker 隔离会触发全局停机的测试，避免 shuttingDown
// 状态污染后续用例。
func resetDefaultStreamTracker(t *testing.T) {
	t.Helper()
	previous := defaultStreamTracker
	defaultStreamTracker = newStreamTracker()
	t.Cleanup(func() { defaultStreamTracker = previous })
}

func TestStreamTrackerAndShutdown(t *testing.T) {
	resetDefaultStreamTracker(t)
	tracker := newStreamTracker()
	ctx, release := tracker.track(context.Background())
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("track should not add deadline")
	}
	release()
	release() // 幂等释放
	if ctx.Err() == nil {
		t.Fatal("release did not cancel context")
	}

	ctx2, release2 := tracker.track(context.Background())
	tracker.cancelAll()
	if ctx2.Err() == nil {
		t.Fatal("cancelAll did not cancel active stream")
	}
	release2()

	// 取消后新流仍可注册
	ctx3, release3 := tracker.track(context.Background())
	if ctx3.Err() != nil {
		t.Fatal("new stream after cancelAll is already canceled")
	}
	release3()

	// shutdown 进入停机状态：拒绝新流并取消共享上下文；重复调用安全
	shutdownTracker := newStreamTracker()
	shutdownTracker.shutdown()
	shutdownTracker.shutdown()
	if shutdownTracker.shutdownContext().Err() == nil {
		t.Fatal("shutdown did not cancel shutdown context")
	}
	rejectedCtx, rejectedRelease := shutdownTracker.track(context.Background())
	if rejectedCtx.Err() == nil {
		t.Fatal("track after shutdown should return canceled context")
	}
	rejectedRelease()

	// 覆盖包级 ShutdownStreams
	globalCtx, globalRelease := trackStream(context.Background())
	ShutdownStreams()
	if globalCtx.Err() == nil {
		t.Fatal("ShutdownStreams did not cancel tracked stream")
	}
	globalRelease()
}

func TestStripHTTPHeadersFilter(t *testing.T) {
	// 空配置直接透传
	called := false
	stripHTTPHeadersFilter([]string{"", "  "})(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) {
		called = true
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	if !called {
		t.Fatal("empty filter did not call next")
	}
	// 非空配置在路由前删除敏感头
	var gotCookie string
	req := httptest.NewRequest(stdhttp.MethodGet, "/", nil)
	req.Header.Set("Cookie", "session=secret")
	stripHTTPHeadersFilter([]string{"Cookie"})(stdhttp.HandlerFunc(func(_ stdhttp.ResponseWriter, r *stdhttp.Request) {
		gotCookie = r.Header.Get("Cookie")
	})).ServeHTTP(httptest.NewRecorder(), req)
	if gotCookie != "" {
		t.Fatalf("cookie not stripped: %q", gotCookie)
	}
}

func TestStreamLifecycleFilter(t *testing.T) {
	t.Run("non-stream path", func(t *testing.T) {
		called := false
		handler := streamLifecycleFilter()(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) {
			called = true
		}))
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(stdhttp.MethodGet, "/healthz", nil))
		if !called {
			t.Fatal("non-stream handler not called")
		}
	})

	t.Run("stream path canceled by ShutdownStreams", func(t *testing.T) {
		resetDefaultStreamTracker(t)
		canceled := make(chan struct{})
		handler := streamLifecycleFilter()(stdhttp.HandlerFunc(func(_ stdhttp.ResponseWriter, r *stdhttp.Request) {
			<-r.Context().Done()
			close(canceled)
		}))
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(stdhttp.MethodGet, "/v1/todos/sync", nil))
			close(done)
		}()
		time.Sleep(10 * time.Millisecond)
		ShutdownStreams()
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("stream request context not canceled")
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stream handler did not return")
		}
	})

	t.Run("reject new stream after shutdown", func(t *testing.T) {
		resetDefaultStreamTracker(t)
		ShutdownStreams()
		called := false
		handler := streamLifecycleFilter()(stdhttp.HandlerFunc(func(stdhttp.ResponseWriter, *stdhttp.Request) {
			called = true
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(stdhttp.MethodGet, "/v1/todos/sync", nil))
		if called {
			t.Fatal("stream handler called after shutdown")
		}
		if rec.Code != stdhttp.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		var body response.Body
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		if body.Code != stdhttp.StatusServiceUnavailable || errorEnvelopeData(t, body)["reason"] != "SHUTTING_DOWN" {
			t.Fatalf("envelope = %+v", body)
		}
	})

	t.Run("closes hijacked connection on shutdown", func(t *testing.T) {
		resetDefaultStreamTracker(t)
		serverConn, peerConn := net.Pipe()
		defer peerConn.Close()
		// peerConn 持续读，serverConn 被关闭后读取返回错误
		peerRead := make(chan error, 1)
		go func() {
			_, err := peerConn.Read(make([]byte, 1))
			peerRead <- err
		}()
		hijacked := make(chan struct{})
		fake := &fakeHijackWriter{ResponseWriter: httptest.NewRecorder(), conn: serverConn, hijacked: hijacked}
		handler := streamLifecycleFilter()(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			hj, ok := w.(stdhttp.Hijacker)
			if !ok {
				t.Error("wrapped writer does not implement Hijacker")
				return
			}
			if _, _, err := hj.Hijack(); err != nil {
				t.Errorf("Hijack() error = %v", err)
				return
			}
			<-r.Context().Done()
		}))
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(fake, httptest.NewRequest(stdhttp.MethodGet, "/v1/todos/sync", nil))
			close(done)
		}()
		select {
		case <-hijacked:
		case <-time.After(time.Second):
			t.Fatal("handler did not hijack connection")
		}
		ShutdownStreams()
		select {
		case err := <-peerRead:
			if err == nil {
				t.Fatal("hijacked connection was not closed")
			}
		case <-time.After(time.Second):
			t.Fatal("hijacked connection close did not unblock peer read")
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stream handler did not return after shutdown")
		}
	})
}

type fakeHijackWriter struct {
	stdhttp.ResponseWriter
	conn     net.Conn
	rw       *bufio.ReadWriter
	err      error
	hijacked chan struct{}
	once     sync.Once
}

func (f *fakeHijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if f.hijacked != nil {
		f.once.Do(func() { close(f.hijacked) })
	}
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.conn, f.rw, nil
}

type minimalResponseWriter struct {
	header stdhttp.Header
}

func (m *minimalResponseWriter) Header() stdhttp.Header {
	if m.header == nil {
		m.header = stdhttp.Header{}
	}
	return m.header
}
func (m *minimalResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (m *minimalResponseWriter) WriteHeader(int)             {}

func TestStreamResponseWriterOptionalInterfaces(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := newStreamResponseWriter(rec)
	if sw.Unwrap() != rec {
		t.Fatal("Unwrap() did not return underlying ResponseWriter")
	}
	sw.Flush()
	if !rec.Flushed {
		t.Fatal("Flush() did not delegate to underlying Flusher")
	}

	plain := &minimalResponseWriter{}
	swPlain := newStreamResponseWriter(plain)
	swPlain.Flush() // 无 Flusher 时安全忽略
	if _, _, err := swPlain.Hijack(); err == nil {
		t.Fatal("Hijack() on non-hijacker should fail")
	}

	hijackErr := errors.New("hijack failed")
	swErr := newStreamResponseWriter(&fakeHijackWriter{ResponseWriter: rec, err: hijackErr})
	if _, _, err := swErr.Hijack(); !errors.Is(err, hijackErr) {
		t.Fatalf("Hijack() error = %v", err)
	}

	serverConn, peerConn := net.Pipe()
	defer peerConn.Close()
	swHijack := newStreamResponseWriter(&fakeHijackWriter{ResponseWriter: rec, conn: serverConn})
	swHijack.closeHijacked() // conn 为 nil 分支，并标记 closed
	conn, _, err := swHijack.Hijack()
	if err != nil || conn != serverConn {
		t.Fatalf("Hijack() conn=%v err=%v", conn, err)
	}
	// Hijack 在已关闭状态下返回并立即关闭新连接
	swHijack.closeHijacked()
	swHijack.closeHijacked()
}

func TestGRPCHealthSingleflightAndCache(t *testing.T) {
	resetDefaultStreamTracker(t)
	var calls atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	checker := health.New(health.Probe{
		Name: "dep",
		Check: func(context.Context) error {
			calls.Add(1)
			entered <- struct{}{}
			<-release
			return nil
		},
	})
	srv := newGRPCHealthServer(checker)

	first := make(chan *healthv1.HealthCheckResponse, 1)
	go func() {
		resp, err := srv.Check(context.Background(), &healthv1.HealthCheckRequest{})
		if err != nil {
			first <- nil
			return
		}
		first <- resp
	}()
	<-entered

	// 并发调用合并到同一次探针
	second := make(chan *healthv1.HealthCheckResponse, 1)
	go func() {
		resp, err := srv.Check(context.Background(), &healthv1.HealthCheckRequest{})
		if err != nil {
			second <- nil
			return
		}
		second <- resp
	}()

	// 等待中的调用方上下文取消时返回 NOT_SERVING，不阻塞
	cancelCtx, cancel := context.WithCancel(context.Background())
	canceledStatus := make(chan healthv1.HealthCheckResponse_ServingStatus, 1)
	go func() {
		canceledStatus <- srv.servingStatus(cancelCtx)
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case st := <-canceledStatus:
		if st != healthv1.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("canceled waiter status = %v", st)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter blocked")
	}

	close(release)
	for _, ch := range []chan *healthv1.HealthCheckResponse{first, second} {
		select {
		case resp := <-ch:
			if resp == nil || resp.GetStatus() != healthv1.HealthCheckResponse_SERVING {
				t.Fatalf("Check response = %v", resp)
			}
		case <-time.After(time.Second):
			t.Fatal("Check did not return")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}

	// 缓存命中与过期刷新
	cached := newGRPCHealthServer(health.New(health.Probe{
		Name: "dep",
		Check: func(context.Context) error {
			calls.Add(1)
			return nil
		},
	}))
	calls.Store(0)
	if st := cached.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("cachedServingStatus = %v", st)
	}
	if st := cached.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("cachedServingStatus(fresh) = %v", st)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("fresh cache probe calls = %d, want 1", got)
	}
	cached.mu.Lock()
	cached.cachedAt = time.Now().Add(-grpcHealthCacheTTL)
	cached.mu.Unlock()
	if st := cached.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("cachedServingStatus(expired) = %v", st)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expired cache probe calls = %d, want 2", got)
	}

	// 探针失败时缓存 NOT_SERVING
	down := newGRPCHealthServer(health.New(health.Probe{
		Name:  "dep",
		Check: func(context.Context) error { return errors.New("down") },
	}))
	if st := down.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("cachedServingStatus(down) = %v", st)
	}
}

func TestGRPCHealthWatchCanceledByShutdown(t *testing.T) {
	resetDefaultStreamTracker(t)
	srv := newGRPCHealthServer(health.New(health.Probe{
		Name:  "dep",
		Check: func(context.Context) error { return nil },
	}))
	updates := make(chan healthv1.HealthCheckResponse_ServingStatus, 1)
	stream := &fakeHealthWatchStream{
		ctx: context.Background(),
		send: func(resp *healthv1.HealthCheckResponse) error {
			updates <- resp.GetStatus()
			return nil
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- srv.Watch(&healthv1.HealthCheckRequest{}, stream)
	}()
	select {
	case st := <-updates:
		if st != healthv1.HealthCheckResponse_SERVING {
			t.Fatalf("initial status = %v", st)
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not send initial status")
	}
	ShutdownStreams()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("watch error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not stop after shutdown")
	}
}

func TestGRPCHealthProbeIndependentOfCallerCancel(t *testing.T) {
	resetDefaultStreamTracker(t)
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	checker := health.New(health.Probe{
		Name: "dep",
		Check: func(ctx context.Context) error {
			calls.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	srv := newGRPCHealthServer(checker)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	first := make(chan healthv1.HealthCheckResponse_ServingStatus, 1)
	go func() { first <- srv.servingStatus(firstCtx) }()
	<-entered

	second := make(chan healthv1.HealthCheckResponse_ServingStatus, 1)
	go func() { second <- srv.servingStatus(context.Background()) }()
	time.Sleep(10 * time.Millisecond)
	cancelFirst()
	select {
	case st := <-first:
		if st != healthv1.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("canceled first caller status = %v", st)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled first caller blocked")
	}

	// 首个调用者取消不应写入缓存，也不应影响共享探针
	srv.mu.Lock()
	cachedAt := srv.cachedAt
	srv.mu.Unlock()
	if !cachedAt.IsZero() {
		t.Fatal("probe result cached before completion")
	}
	close(release)
	select {
	case st := <-second:
		if st != healthv1.HealthCheckResponse_SERVING {
			t.Fatalf("shared waiter status = %v", st)
		}
	case <-time.After(time.Second):
		t.Fatal("shared waiter blocked")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
	if st := srv.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("cached status = %v", st)
	}
}

func TestGRPCHealthProbeTimeoutAndShutdown(t *testing.T) {
	t.Run("probe timeout caches NOT_SERVING", func(t *testing.T) {
		srv := newGRPCHealthServer(health.New(health.Probe{
			Name: "hang",
			Check: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}))
		srv.probeTimeout = 30 * time.Millisecond
		if st := srv.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("timeout status = %v", st)
		}
		srv.mu.Lock()
		cachedAt := srv.cachedAt
		cache := srv.cache
		srv.mu.Unlock()
		if cachedAt.IsZero() || cache != healthv1.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("cache = %v at %v, want cached NOT_SERVING", cache, cachedAt)
		}
	})

	t.Run("shutdown cancels inflight probe without caching", func(t *testing.T) {
		resetDefaultStreamTracker(t)
		entered := make(chan struct{}, 1)
		srv := newGRPCHealthServer(health.New(health.Probe{
			Name: "hang",
			Check: func(ctx context.Context) error {
				entered <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			},
		}))
		statusCh := make(chan healthv1.HealthCheckResponse_ServingStatus, 1)
		go func() { statusCh <- srv.servingStatus(context.Background()) }()
		<-entered
		ShutdownStreams()
		select {
		case st := <-statusCh:
			if st != healthv1.HealthCheckResponse_NOT_SERVING {
				t.Fatalf("shutdown probe status = %v", st)
			}
		case <-time.After(time.Second):
			t.Fatal("shutdown did not cancel inflight probe")
		}
		srv.mu.Lock()
		cachedAt := srv.cachedAt
		srv.mu.Unlock()
		if !cachedAt.IsZero() {
			t.Fatal("shutdown-canceled probe polluted cache")
		}
	})
}

func TestGRPCHealthWatchCanceledDuringProbe(t *testing.T) {
	resetDefaultStreamTracker(t)
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := newGRPCHealthServer(health.New(health.Probe{
		Name: "dep",
		Check: func(ctx context.Context) error {
			calls.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}))
	watchCtx, cancel := context.WithCancel(context.Background())
	updates := make(chan healthv1.HealthCheckResponse_ServingStatus, 2)
	done := make(chan error, 1)
	go func() {
		done <- srv.Watch(&healthv1.HealthCheckRequest{}, &fakeHealthWatchStream{
			ctx: watchCtx,
			send: func(resp *healthv1.HealthCheckResponse) error {
				updates <- resp.GetStatus()
				return nil
			},
		})
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("watch error code = %v", status.Code(err))
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not return after caller cancel")
	}
	select {
	case st := <-updates:
		t.Fatalf("canceled watch sent status %v", st)
	default:
	}
	close(release)
	if st := srv.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("cached status = %v", st)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
}

func TestGRPCHealthCanceledContextSkipsProbe(t *testing.T) {
	var calls atomic.Int32
	srv := newGRPCHealthServer(health.New(health.Probe{
		Name: "dep",
		Check: func(context.Context) error {
			calls.Add(1)
			return nil
		},
	}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if st := srv.servingStatus(ctx); st != healthv1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("canceled status = %v", st)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("probe calls = %d, want 0", got)
	}
}

func TestHTTPTrustedProxiesConfig(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Security: &conf.Security{
			TrustedProxies: []string{"10.0.0.0/8"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, nil, nil)
	srv.HandleFunc("/client-ip", func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		_, _ = io.WriteString(w, consts.ClientIPFromContext(r.Context()))
	})
	req := httptest.NewRequest(stdhttp.MethodGet, "/client-ip", nil)
	req.RemoteAddr = "10.1.2.3:4321"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if got := rec.Body.String(); got != "203.0.113.7" {
		t.Fatalf("client ip = %q, want forwarded ip", got)
	}
}

func TestHTTPNotFoundAndMethodNotAllowedEnvelope(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Security: &conf.Security{
			RequestId:      &conf.Security_RequestId{Enabled: true, Header: "X-Request-ID"},
			TrustedProxies: []string{"10.0.0.0/8"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, nil, nil)

	cases := []struct {
		name, method, path string
		wantCode           int
		wantReason         string
	}{
		{"not found", stdhttp.MethodGet, "/missing", stdhttp.StatusNotFound, "NOT_FOUND"},
		{"method not allowed", stdhttp.MethodPost, "/v1/todos/list", stdhttp.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.RemoteAddr = "10.0.0.1:1234"
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
			var body response.Body
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			data := errorEnvelopeData(t, body)
			if body.Code != tc.wantCode || body.Status || data["reason"] != tc.wantReason {
				t.Fatalf("envelope = %+v", body)
			}
			if rec.Header().Get("X-Request-ID") == "" {
				t.Fatal("missing request id header")
			}
		})
	}
}
