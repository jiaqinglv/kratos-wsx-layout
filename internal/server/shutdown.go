package server

import (
	"context"
	"sync"
)

// streamTracker 跟踪长连接流的取消函数，供优雅停机时主动结束流请求。
//
// shutdown 被调用后进入 shuttingDown 状态：拒绝/立即取消新注册的流，并取消
// 所有活跃流以及由 shutdownContext 派生的后台探针（例如 gRPC health 共享探针）。
// 底层阻塞在系统调用中的连接（如 WebSocket RecvMsg/hijacked conn）无法仅靠
// context 取消中断，HTTP streamLifecycleFilter 会尽量关闭 hijacked 连接；
// 仍无法中断时依赖 Kratos Stop 在 StopTimeout 后执行强制清理。
type streamTracker struct {
	mu             sync.Mutex
	next           uint64
	cancels        map[uint64]context.CancelFunc
	shuttingDown   bool
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
}

func newStreamTracker() *streamTracker {
	ctx, cancel := context.WithCancel(context.Background())
	return &streamTracker{
		cancels:        make(map[uint64]context.CancelFunc),
		shutdownCtx:    ctx,
		shutdownCancel: cancel,
	}
}

// track 返回派生自 ctx 的可取消上下文及幂等释放函数。停机后新流会立即得到
// 已取消的上下文，不进入跟踪表。
func (t *streamTracker) track(ctx context.Context) (context.Context, func()) {
	t.mu.Lock()
	if t.shuttingDown {
		t.mu.Unlock()
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	id := t.next
	t.next++
	t.cancels[id] = cancel
	t.mu.Unlock()
	var once sync.Once
	release := func() {
		once.Do(func() {
			t.mu.Lock()
			delete(t.cancels, id)
			t.mu.Unlock()
			cancel()
		})
	}
	return ctx, release
}

// cancelAll 取消当前所有活跃流；不改变 shuttingDown 状态，后续新流仍可注册。
func (t *streamTracker) cancelAll() {
	t.mu.Lock()
	cancels := t.collectCancelsLocked()
	t.mu.Unlock()
	cancelFuncs(cancels)
}

// shutdown 进入停机状态并取消所有活跃流与共享探针上下文；重复调用安全。
func (t *streamTracker) shutdown() {
	t.mu.Lock()
	alreadyShuttingDown := t.shuttingDown
	t.shuttingDown = true
	cancels := t.collectCancelsLocked()
	t.mu.Unlock()
	if !alreadyShuttingDown {
		t.shutdownCancel()
	}
	cancelFuncs(cancels)
}

func (t *streamTracker) collectCancelsLocked() []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(t.cancels))
	for _, cancel := range t.cancels {
		cancels = append(cancels, cancel)
	}
	return cancels
}

func cancelFuncs(cancels []context.CancelFunc) {
	for _, cancel := range cancels {
		cancel()
	}
}

// shutdownContext 返回随 ShutdownStreams 取消的上下文，用于派生可被停机
// 中断的共享探针上下文。
func (t *streamTracker) shutdownContext() context.Context {
	return t.shutdownCtx
}

var defaultStreamTracker = newStreamTracker()

func trackStream(ctx context.Context) (context.Context, func()) {
	return defaultStreamTracker.track(ctx)
}

// ShutdownStreams 取消所有已跟踪的活跃 HTTP/gRPC 长连接流上下文，使优雅停机
// 无需等待长连接自然结束；同时拒绝停机后的新流并取消共享健康探针。应在应用
// 停止钩子（例如 kratos.BeforeStop）中调用，与 HTTP/gRPC 服务的 Stop 流程配合。
func ShutdownStreams() {
	defaultStreamTracker.shutdown()
}
