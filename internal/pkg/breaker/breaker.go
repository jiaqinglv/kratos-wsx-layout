// Package breaker 基于 gobreaker 封装依赖调用熔断。
package breaker

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/sony/gobreaker"
)

const (
	defaultFailureThreshold = 5
	defaultTimeout          = 30 * time.Second
	defaultMaxBreakers      = 1024
)

// Options 配置熔断器。
type Options struct {
	Name             string
	MaxRequests      uint32
	Interval         time.Duration
	Timeout          time.Duration
	FailureThreshold int
	// IsSuccessful 判断一次调用是否计为成功（不计入连续失败）。为 nil 时使用
	// DefaultIsSuccessful。
	IsSuccessful func(error) bool
	// MaxBreakers 限制按 operation 缓存的熔断器数量，<=0 时使用默认值 1024。
	MaxBreakers int
}

// DefaultIsSuccessful 定义默认熔断计数规则：nil、context.Canceled、
// context.DeadlineExceeded 以及业务 4xx 错误（不含 408 与 429）视为成功，
// 避免客户端调用方取消、父 deadline 或业务错误误触发依赖熔断。带明确
// 状态码的错误优先按状态码判定，使客户端自超时映射的 504 即使保留
// context.DeadlineExceeded cause 也会作为依赖失败计数。
func DefaultIsSuccessful(err error) bool {
	if err == nil {
		return true
	}
	var se *kerrors.Error
	if errors.As(err, &se) {
		code := int(se.Code)
		return code >= 400 && code < 500 && code != 408 && code != 429
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return false
}

func newCircuitBreaker(opts Options) *gobreaker.CircuitBreaker {
	threshold := opts.FailureThreshold
	if threshold <= 0 {
		threshold = defaultFailureThreshold
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	maxRequests := opts.MaxRequests
	if maxRequests == 0 {
		maxRequests = 1
	}
	isSuccessful := opts.IsSuccessful
	if isSuccessful == nil {
		isSuccessful = DefaultIsSuccessful
	}
	return gobreaker.NewCircuitBreaker(gobreaker.Settings{
		Name:         opts.Name,
		MaxRequests:  maxRequests,
		Interval:     opts.Interval,
		Timeout:      timeout,
		IsSuccessful: isSuccessful,
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			return int(counts.ConsecutiveFailures) >= threshold
		},
	})
}

// New 创建与 Options 对应的 gobreaker 熔断器。
func New(opts Options) *gobreaker.CircuitBreaker {
	return newCircuitBreaker(opts)
}

// Execute 通过熔断器执行调用，熔断打开时返回 ServiceUnavailable 错误。
func Execute(ctx context.Context, cb *gobreaker.CircuitBreaker, fn func(context.Context) (any, error)) (any, error) {
	reply, err := cb.Execute(func() (any, error) {
		return fn(ctx)
	})
	if errors.Is(err, gobreaker.ErrOpenState) || errors.Is(err, gobreaker.ErrTooManyRequests) {
		return nil, errs.ServiceUnavailable("CIRCUIT_OPEN", "dependency circuit breaker is open").WithCause(err)
	}
	return reply, err
}

type groupEntry struct {
	key string
	cb  *gobreaker.CircuitBreaker
}

// Group 按 key（通常为 operation）隔离并缓存熔断器，使用 LRU 淘汰控制实例上限。
type Group struct {
	opts    Options
	max     int
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
}

// NewGroup 创建有界熔断器组。
func NewGroup(opts Options) *Group {
	max := opts.MaxBreakers
	if max <= 0 {
		max = defaultMaxBreakers
	}
	return &Group{
		opts:    opts,
		max:     max,
		order:   list.New(),
		entries: make(map[string]*list.Element),
	}
}

// Get 返回 key 对应的熔断器，不存在时创建并在超过上限时淘汰最久未使用的实例。
func (g *Group) Get(key string) *gobreaker.CircuitBreaker {
	g.mu.Lock()
	defer g.mu.Unlock()
	if el, ok := g.entries[key]; ok {
		g.order.MoveToFront(el)
		return el.Value.(*groupEntry).cb
	}
	next := g.opts
	next.Name = g.opts.Name + ":" + key
	cb := newCircuitBreaker(next)
	inserted := g.order.PushFront(&groupEntry{key: key, cb: cb})
	g.entries[key] = inserted
	for g.order.Len() > g.max {
		// 优先淘汰最久未使用的非 open 实例，避免高基数 key 冲掉正在
		// 熔断保护的实例；若已有项全部为 open 则淘汰最旧的 open 项，
		// 绝不淘汰刚刚插入的新实例，保证新 key 能进入缓存。
		oldest := g.order.Back()
		target := oldest
		for el := oldest; el != nil && el != inserted; el = el.Prev() {
			if el.Value.(*groupEntry).cb.State() != gobreaker.StateOpen {
				target = el
				break
			}
		}
		g.order.Remove(target)
		delete(g.entries, target.Value.(*groupEntry).key)
	}
	return cb
}

// Middleware 返回按 operation 隔离熔断器的客户端中间件。
func Middleware(opts Options) middleware.Middleware {
	group := NewGroup(opts)
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			operation := ""
			if tr, ok := transport.FromClientContext(ctx); ok {
				operation = tr.Operation()
			}
			cb := group.Get(operation)
			return Execute(ctx, cb, func(ctx context.Context) (any, error) {
				return handler(ctx, req)
			})
		}
	}
}
