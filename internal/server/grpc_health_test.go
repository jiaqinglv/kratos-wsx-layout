package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

type fakeHealthWatchStream struct {
	grpc.ServerStream
	ctx  context.Context
	send func(*healthv1.HealthCheckResponse) error
}

func (f *fakeHealthWatchStream) Context() context.Context { return f.ctx }
func (f *fakeHealthWatchStream) Send(resp *healthv1.HealthCheckResponse) error {
	return f.send(resp)
}

func TestGRPCHealthServerDirect(t *testing.T) {
	// nil checker 视为健康
	nilServer := newGRPCHealthServer(nil)
	resp, err := nilServer.Check(context.Background(), &healthv1.HealthCheckRequest{})
	if err != nil || resp.GetStatus() != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("Check(nil checker) = %+v, %v", resp, err)
	}
	list, err := nilServer.List(context.Background(), &healthv1.HealthListRequest{})
	if err != nil || list.GetStatuses()[""].GetStatus() != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("List(nil checker) = %+v, %v", list, err)
	}
	_, err = nilServer.Check(context.Background(), &healthv1.HealthCheckRequest{Service: "other"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("Check(unknown service) code = %v", status.Code(err))
	}

	// 探针失败时 NOT_SERVING
	failing := newGRPCHealthServer(health.New(health.Probe{
		Name:  "database",
		Check: func(context.Context) error { return errors.New("down") },
	}))
	resp, err = failing.Check(context.Background(), &healthv1.HealthCheckRequest{})
	if err != nil || resp.GetStatus() != healthv1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("Check(failing) = %+v, %v", resp, err)
	}
	list, err = failing.List(context.Background(), &healthv1.HealthListRequest{})
	if err != nil || list.GetStatuses()[""].GetStatus() != healthv1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("List(failing) = %+v, %v", list, err)
	}

	// Watch: 首次发送当前状态，状态变化后推送新状态
	var ready atomic.Bool
	ready.Store(true)
	healthy := newGRPCHealthServer(health.New(health.Probe{
		Name: "database",
		Check: func(context.Context) error {
			if !ready.Load() {
				return errors.New("down")
			}
			return nil
		},
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := make(chan healthv1.HealthCheckResponse_ServingStatus, 4)
	stream := &fakeHealthWatchStream{
		ctx: ctx,
		send: func(resp *healthv1.HealthCheckResponse) error {
			updates <- resp.GetStatus()
			return nil
		},
	}
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- healthy.Watch(&healthv1.HealthCheckRequest{}, stream)
	}()
	select {
	case got := <-updates:
		if got != healthv1.HealthCheckResponse_SERVING {
			t.Fatalf("initial watch status = %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not send initial status")
	}
	ready.Store(false)
	select {
	case got := <-updates:
		if got != healthv1.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("updated watch status = %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not send updated status")
	}
	cancel()
	select {
	case err := <-watchDone:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("watch error code = %v", status.Code(err))
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not stop after context cancel")
	}

	// Watch unknown service 与发送失败分支
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	watchUnknown := healthy.Watch(&healthv1.HealthCheckRequest{Service: "other"}, &fakeHealthWatchStream{
		ctx: ctx2,
		send: func(resp *healthv1.HealthCheckResponse) error {
			if resp.GetStatus() != healthv1.HealthCheckResponse_SERVICE_UNKNOWN {
				t.Fatalf("unknown service status = %v", resp.GetStatus())
			}
			return nil
		},
	})
	if status.Code(watchUnknown) != codes.Canceled {
		t.Fatalf("watch unknown service code = %v", status.Code(watchUnknown))
	}
	sendErr := errors.New("send failed")
	if err := healthy.Watch(&healthv1.HealthCheckRequest{}, &fakeHealthWatchStream{
		ctx:  context.Background(),
		send: func(*healthv1.HealthCheckResponse) error { return sendErr },
	}); !errors.Is(err, sendErr) {
		t.Fatalf("watch send error = %v", err)
	}
	if err := healthy.Watch(&healthv1.HealthCheckRequest{Service: "other"}, &fakeHealthWatchStream{
		ctx:  context.Background(),
		send: func(*healthv1.HealthCheckResponse) error { return sendErr },
	}); !errors.Is(err, sendErr) {
		t.Fatalf("watch unknown send error = %v", err)
	}
}

func TestGRPCServerHealthReflectsChecker(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var down atomic.Bool
	checker := health.New(health.Probe{
		Name: "database",
		Check: func(context.Context) error {
			if down.Load() {
				return errors.New("db down")
			}
			return nil
		},
	})
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Grpc: &conf.Server_GRPC{Network: "tcp", Addr: "127.0.0.1:0"},
		},
	}
	srv := NewGRPCServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, checker, nil)
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}
	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start(context.Background()) }()
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(stopCtx)
		select {
		case err := <-startErr:
			if err != nil {
				t.Errorf("Start() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("server did not stop")
		}
	})
	conn, err := grpc.NewClient(
		ep.Host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	defer conn.Close()
	client := healthv1.NewHealthClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := client.Check(ctx, &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health Check() error = %v", err)
	}
	if resp.GetStatus() != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("health status = %v, want SERVING", resp.GetStatus())
	}
	down.Store(true)
	resp, err = client.Check(ctx, &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health Check(down) error = %v", err)
	}
	if resp.GetStatus() != healthv1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("health status = %v, want NOT_SERVING", resp.GetStatus())
	}
}

func TestGRPCServerHealthNotTruncatedByUnaryTimeout(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	checker := health.New(health.Probe{
		Name: "slow",
		Check: func(ctx context.Context) error {
			deadline, ok := ctx.Deadline()
			// health.Checker 探针超时为 2s；若被 20ms 的业务 gRPC 超时截断则失败。
			if !ok || time.Until(deadline) < 500*time.Millisecond {
				return errors.New("health probe truncated by unary timeout")
			}
			select {
			case <-time.After(80 * time.Millisecond):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Grpc: &conf.Server_GRPC{
				Network: "tcp",
				Addr:    "127.0.0.1:0",
				Timeout: durationpb.New(20 * time.Millisecond),
			},
		},
	}
	srv := NewGRPCServer(bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(), nil, checker, nil)
	ep, err := srv.Endpoint()
	if err != nil {
		t.Fatalf("Endpoint() error = %v", err)
	}
	startErr := make(chan error, 1)
	go func() { startErr <- srv.Start(context.Background()) }()
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Stop(stopCtx)
		select {
		case err := <-startErr:
			if err != nil {
				t.Errorf("Start() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("server did not stop")
		}
	})
	conn, err := grpc.NewClient(
		ep.Host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := healthv1.NewHealthClient(conn).Check(ctx, &healthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health Check() error = %v", err)
	}
	if resp.GetStatus() != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("health status = %v, want SERVING", resp.GetStatus())
	}
}

func TestGRPCHealthCanceledWaiterDoesNotPolluteCache(t *testing.T) {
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

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	first := make(chan *healthv1.HealthCheckResponse, 1)
	go func() {
		resp, _ := srv.Check(callerCtx, &healthv1.HealthCheckRequest{})
		first <- resp
	}()
	<-entered
	cancelCaller()
	select {
	case resp := <-first:
		if resp == nil || resp.GetStatus() != healthv1.HealthCheckResponse_NOT_SERVING {
			t.Fatalf("canceled Check = %v", resp)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled Check blocked")
	}
	srv.mu.Lock()
	cachedAt := srv.cachedAt
	srv.mu.Unlock()
	if !cachedAt.IsZero() {
		t.Fatal("canceled caller polluted cache")
	}

	// 共享探针真实完成后写入真实结果，而不是缓存被取消调用者的 NOT_SERVING。
	close(release)
	if st := srv.cachedServingStatus(context.Background()); st != healthv1.HealthCheckResponse_SERVING {
		t.Fatalf("cached status = %v", st)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("probe calls = %d, want 1", got)
	}
}
