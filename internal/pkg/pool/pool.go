// Package pool 对 ants worker 池提供轻量封装，支持 panic 日志、上下文感知
// 提交和优雅关闭。
package pool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"time"

	"github.com/panjf2000/ants/v2"
)

// ErrNilTask 在提交 nil 任务时返回。
var ErrNilTask = errors.New("pool: task is nil")

// ErrTaskPanicked 在 Run 执行的任务发生 panic 时返回。
var ErrTaskPanicked = errors.New("pool: task panicked")

// ErrInvalidSize 在 size 小于 -1 时返回。
var ErrInvalidSize = errors.New("pool: size must be -1 (unlimited), 0 (default) or positive")

// Options 配置 worker 池。
type Options struct {
	// Size 是最大并发 worker 数：正数表示容量上限，0 表示默认
	// 4*GOMAXPROCS，-1 表示不限制（透传给 ants 的无界池）。
	Size int
	// PreAlloc 在启动时预分配 worker。
	PreAlloc bool
	// Nonblocking 使池饱和时 Submit 直接返回 ants.ErrPoolOverload，而不是阻塞
	// 等待。
	Nonblocking bool
	// MaxBlockingTasks 限制在 Submit 中阻塞的调用方数量，0 表示不限制。
	MaxBlockingTasks int
	// Expiry 控制空闲 worker 被回收前的保留时长。
	Expiry time.Duration
	// Logger 接收恢复的 panic，默认 slog.Default()。
	Logger *slog.Logger
}

// Pool 封装 ants worker 池，默认有界，显式配置 Size=-1 时为无界池。
// 容量与阻塞等待由 Pool 自身以可取消方式管理，避免向 ants 提交时不可取消阻塞。
type Pool struct {
	pool   *ants.Pool
	logger *slog.Logger
	opts   Options

	mu      sync.Mutex
	active  int
	waiting int
	notify  chan struct{}
}

var newAntsPool = ants.NewPool

var submitToPool = func(pool *ants.Pool, task func()) error {
	return pool.Submit(task)
}

// New 创建 worker 池。
func New(opts Options) (*Pool, error) {
	size := opts.Size
	switch {
	case size == -1:
		// 保持 -1 交给 ants 作为不限制容量。
	case size == 0:
		size = runtime.GOMAXPROCS(0) * 4
	case size < -1:
		return nil, ErrInvalidSize
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	antOpts := []ants.Option{
		ants.WithPreAlloc(opts.PreAlloc),
		// 容量与阻塞策略由 Pool 的准入控制统一实现；底层始终非阻塞，避免
		// 准入成功后阻塞在不可取消的 ants.Submit。
		ants.WithNonblocking(true),
		ants.WithPanicHandler(func(v any) {
			logger.Error("worker pool panic recovered",
				slog.Any("panic", v),
				slog.String("stack", string(debug.Stack())),
			)
		}),
	}
	if opts.Expiry > 0 {
		antOpts = append(antOpts, ants.WithExpiryDuration(opts.Expiry))
	}
	p, err := newAntsPool(size, antOpts...)
	if err != nil {
		return nil, err
	}
	return &Pool{pool: p, logger: logger, opts: opts, notify: make(chan struct{})}, nil
}

// Submit 将任务加入执行队列。池满时会阻塞，除非设置了 Options.Nonblocking。
func (p *Pool) Submit(task func()) error {
	if task == nil {
		return ErrNilTask
	}
	return p.submit(context.Background(), task, p.opts.Nonblocking)
}

// SubmitContext 携带 ctx 提交任务。提交前已取消的上下文会直接返回错误；
// 容量等待期间 ctx 取消会中止等待且不执行任务；任务开始前上下文已取消的
// 任务会被跳过。
func (p *Pool) SubmitContext(ctx context.Context, task func(context.Context)) error {
	if task == nil {
		return ErrNilTask
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.submit(ctx, func() {
		if err := ctx.Err(); err != nil {
			p.logger.WarnContext(ctx, "task skipped: context done", slog.Any("error", err))
			return
		}
		task(ctx)
	}, p.opts.Nonblocking)
}

// Run 在池中阻塞执行 task 并返回其结果错误。ctx 取消会中止阻塞入队或等待并返回
// ctx.Err；任务上下文也会同步取消。任务 panic 会被恢复为 ErrTaskPanicked 包装
// 错误返回。与 SubmitContext 不同，Run 不会丢弃任务错误。任务开始前上下文已取消
// 时任务会被跳过并直接返回 ctx.Err。
func (p *Pool) Run(ctx context.Context, task func(context.Context) error) error {
	if task == nil {
		return ErrNilTask
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	results := make(chan error, 1)
	err := p.submit(ctx, func() {
		if err := ctx.Err(); err != nil {
			results <- err
			return
		}
		results <- p.runTask(ctx, task)
	}, p.opts.Nonblocking)
	if err != nil {
		return err
	}
	select {
	case err := <-results:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pool) submit(ctx context.Context, task func(), nonblocking bool) error {
	if err := p.acquire(ctx, nonblocking); err != nil {
		return err
	}
	wrapped := func() {
		defer p.releaseSlot()
		task()
	}
	retryUntil := time.Now().Add(100 * time.Millisecond)
	for {
		err := submitToPool(p.pool, wrapped)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ants.ErrPoolOverload) {
			p.releaseSlot()
			return err
		}
		// 槽位释放与 ants worker 归还之间存在瞬态时窗；底层非阻塞提交
		// 返回过载时让出调度并按 ctx 取消约束重试，避免不可取消阻塞。
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.releaseSlot()
			return ctxErr
		}
		if time.Now().After(retryUntil) {
			p.releaseSlot()
			return err
		}
		runtime.Gosched()
	}
}

func (p *Pool) acquire(ctx context.Context, nonblocking bool) error {
	for {
		p.mu.Lock()
		if p.pool.IsClosed() {
			p.mu.Unlock()
			return ants.ErrPoolClosed
		}
		capacity := p.pool.Cap()
		if capacity < 0 || p.active < capacity {
			p.active++
			p.mu.Unlock()
			return nil
		}
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return err
		}
		if nonblocking {
			p.mu.Unlock()
			return ants.ErrPoolOverload
		}
		if p.opts.MaxBlockingTasks > 0 && p.waiting >= p.opts.MaxBlockingTasks {
			p.mu.Unlock()
			return ants.ErrPoolOverload
		}
		p.waiting++
		notify := p.notify
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			p.mu.Lock()
			p.waiting--
			p.mu.Unlock()
			return ctx.Err()
		case <-notify:
			p.mu.Lock()
			p.waiting--
			p.mu.Unlock()
		}
	}
}

func (p *Pool) releaseSlot() {
	p.mu.Lock()
	p.active--
	p.broadcastLocked()
	p.mu.Unlock()
}

func (p *Pool) broadcastLocked() {
	close(p.notify)
	p.notify = make(chan struct{})
}

func (p *Pool) runTask(ctx context.Context, task func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			p.logger.ErrorContext(ctx, "worker pool panic recovered",
				slog.Any("panic", r),
				slog.String("stack", string(debug.Stack())),
			)
			err = fmt.Errorf("%w: %v", ErrTaskPanicked, r)
		}
	}()
	return task(ctx)
}

// Running 返回正在运行的 worker 数。
func (p *Pool) Running() int { return p.pool.Running() }

// Waiting 返回等待可用执行名额的调用方数量。
func (p *Pool) Waiting() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waiting
}

// Cap 返回池容量。
func (p *Pool) Cap() int { return p.pool.Cap() }

// IsClosed 报告池是否已释放。
func (p *Pool) IsClosed() bool { return p.pool.IsClosed() }

// Tune 在运行时调整池容量。
func (p *Pool) Tune(size int) {
	p.pool.Tune(size)
	p.mu.Lock()
	p.broadcastLocked()
	p.mu.Unlock()
}

// Release 关闭池，不等待运行中的任务。
func (p *Pool) Release() {
	p.pool.Release()
	p.mu.Lock()
	p.broadcastLocked()
	p.mu.Unlock()
}

// ReleaseTimeout 关闭池，最多等待 timeout 让运行中的任务完成。
func (p *Pool) ReleaseTimeout(timeout time.Duration) error {
	err := p.pool.ReleaseTimeout(timeout)
	p.mu.Lock()
	p.broadcastLocked()
	p.mu.Unlock()
	return err
}
