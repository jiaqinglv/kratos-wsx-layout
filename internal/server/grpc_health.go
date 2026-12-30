package server

import (
	"context"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/health"
	"google.golang.org/grpc/codes"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// grpcHealthWatchInterval 是 Watch 推送状态的轮询间隔。
const grpcHealthWatchInterval = 100 * time.Millisecond

// grpcHealthCacheTTL 是 Watch 复用最近一次探针结果的缓存时长，避免每个
// Watch 连接高频重复执行全部依赖探针。
const grpcHealthCacheTTL = 250 * time.Millisecond

// grpcHealthProbeTimeout 是共享探针独立上下文的有界超时，与 health.Checker
// 默认 2s 探针超时对齐；不继承首个调用者的 ctx，避免其取消/超时污染共享结果。
const grpcHealthProbeTimeout = 2 * time.Second

// grpcHealthServer 将 health.Checker 适配为 gRPC Health 服务。Check/List
// 仍实时执行探针（并发调用通过 singleflight 合并），Watch 在短时间内复用
// 缓存结果；依赖故障时返回 NOT_SERVING。
type grpcHealthServer struct {
	healthv1.UnimplementedHealthServer
	checker      *health.Checker
	probeTimeout time.Duration

	mu       sync.Mutex
	cache    healthv1.HealthCheckResponse_ServingStatus
	cachedAt time.Time
	inflight *healthCheckCall
}

type healthCheckCall struct {
	done   chan struct{}
	status healthv1.HealthCheckResponse_ServingStatus
}

func newGRPCHealthServer(checker *health.Checker) *grpcHealthServer {
	return &grpcHealthServer{checker: checker, probeTimeout: grpcHealthProbeTimeout}
}

func (s *grpcHealthServer) Check(ctx context.Context, req *healthv1.HealthCheckRequest) (*healthv1.HealthCheckResponse, error) {
	if req.GetService() != "" {
		return nil, status.Error(codes.NotFound, "unknown service")
	}
	return &healthv1.HealthCheckResponse{Status: s.servingStatus(ctx)}, nil
}

func (s *grpcHealthServer) List(ctx context.Context, _ *healthv1.HealthListRequest) (*healthv1.HealthListResponse, error) {
	return &healthv1.HealthListResponse{
		Statuses: map[string]*healthv1.HealthCheckResponse{
			"": {Status: s.servingStatus(ctx)},
		},
	}, nil
}

func (s *grpcHealthServer) Watch(req *healthv1.HealthCheckRequest, stream healthv1.Health_WatchServer) error {
	ctx, release := trackStream(stream.Context())
	defer release()
	if req.GetService() != "" {
		if err := stream.Send(&healthv1.HealthCheckResponse{Status: healthv1.HealthCheckResponse_SERVICE_UNKNOWN}); err != nil {
			return err
		}
		<-ctx.Done()
		return status.Error(codes.Canceled, "stream has ended")
	}
	ticker := time.NewTicker(grpcHealthWatchInterval)
	defer ticker.Stop()
	first := true
	var last healthv1.HealthCheckResponse_ServingStatus
	for {
		current := s.cachedServingStatus(ctx)
		if ctx.Err() != nil {
			return status.Error(codes.Canceled, "stream has ended")
		}
		if first || current != last {
			if err := stream.Send(&healthv1.HealthCheckResponse{Status: current}); err != nil {
				return err
			}
			last = current
			first = false
		}
		select {
		case <-ctx.Done():
			return status.Error(codes.Canceled, "stream has ended")
		case <-ticker.C:
		}
	}
}

func (s *grpcHealthServer) servingStatus(ctx context.Context) healthv1.HealthCheckResponse_ServingStatus {
	return s.runCheck(ctx)
}

func (s *grpcHealthServer) cachedServingStatus(ctx context.Context) healthv1.HealthCheckResponse_ServingStatus {
	s.mu.Lock()
	if !s.cachedAt.IsZero() && time.Since(s.cachedAt) < grpcHealthCacheTTL {
		cached := s.cache
		s.mu.Unlock()
		return cached
	}
	s.mu.Unlock()
	return s.runCheck(ctx)
}

// runCheck 通过 singleflight 合并并发探针执行，并刷新 Watch 使用的缓存快照。
// 共享探针使用独立的有界上下文，不随首个调用者取消；每个等待者各自 select
// 自己的 ctx。探针真实完成后才写入缓存，停机取消的探针不会缓存 NOT_SERVING。
func (s *grpcHealthServer) runCheck(ctx context.Context) healthv1.HealthCheckResponse_ServingStatus {
	if s.checker == nil {
		return healthv1.HealthCheckResponse_SERVING
	}
	if ctx.Err() != nil {
		return healthv1.HealthCheckResponse_NOT_SERVING
	}
	s.mu.Lock()
	if call := s.inflight; call != nil {
		s.mu.Unlock()
		return waitHealthCall(ctx, call)
	}
	call := &healthCheckCall{done: make(chan struct{})}
	s.inflight = call
	s.mu.Unlock()

	go s.executeCheck(call)
	return waitHealthCall(ctx, call)
}

func waitHealthCall(ctx context.Context, call *healthCheckCall) healthv1.HealthCheckResponse_ServingStatus {
	select {
	case <-call.done:
		return call.status
	case <-ctx.Done():
		return healthv1.HealthCheckResponse_NOT_SERVING
	}
}

func (s *grpcHealthServer) executeCheck(call *healthCheckCall) {
	status := healthv1.HealthCheckResponse_NOT_SERVING
	completed := false
	defer func() {
		s.mu.Lock()
		call.status = status
		// 仅缓存真实完成（含探针自身超时）的结果；停机取消共享上下文产生的
		// NOT_SERVING 不应污染缓存。
		if completed {
			s.cache = status
			s.cachedAt = time.Now()
		}
		s.inflight = nil
		close(call.done)
		s.mu.Unlock()
	}()
	probeCtx, cancel := context.WithTimeout(defaultStreamTracker.shutdownContext(), s.probeTimeout)
	defer cancel()
	_, ready := s.checker.Check(probeCtx)
	if ready {
		status = healthv1.HealthCheckResponse_SERVING
	}
	completed = probeCtx.Err() != context.Canceled
}
