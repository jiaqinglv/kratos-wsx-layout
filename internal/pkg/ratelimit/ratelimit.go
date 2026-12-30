// Package ratelimit 提供服务端令牌桶限流器。
//
// Limiter 为单进程内存实现（单机语义）：令牌状态只保存在当前实例，多副本
// 部署时各副本独立计数；需要全局精确限流时应接入共享存储（如 Redis）限流器。
// DoneFunc 为空操作，令牌在放行时消耗，不随请求延迟归还。
package ratelimit

import (
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/middleware"
	kratosratelimit "github.com/go-kratos/kratos/v3/middleware/ratelimit"
)

// Limiter 是进程内令牌桶限流器，实现 kratos ratelimit.Limiter。
// 并发安全，可在多个 HTTP/gRPC 请求间共享。
type Limiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// New 创建每秒 qps、突发容量 burst 的限流器。
func New(qps float64, burst int) *Limiter {
	if qps <= 0 {
		qps = 1
	}
	if burst <= 0 {
		burst = 1
	}
	now := time.Now
	return &Limiter{
		rate:   qps,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   now(),
		now:    now,
	}
}

// Allow 尝试消耗一个令牌。
func (l *Limiter) Allow() (kratosratelimit.DoneFunc, error) {
	l.mu.Lock()
	now := l.now()
	if now.Before(l.last) {
		now = l.last
	}
	elapsed := now.Sub(l.last).Seconds()
	l.last = now
	if elapsed > 0 {
		l.tokens += elapsed * l.rate
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
	}
	if l.tokens < 1 {
		l.mu.Unlock()
		return nil, kratosratelimit.ErrLimitExceed
	}
	l.tokens--
	l.mu.Unlock()
	return func(kratosratelimit.DoneInfo) {}, nil
}

// Server 返回服务端限流中间件。
func Server(qps float64, burst int) middleware.Middleware {
	return kratosratelimit.Server(kratosratelimit.WithLimiter(New(qps, burst)))
}
