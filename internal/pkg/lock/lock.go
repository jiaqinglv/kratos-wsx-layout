// Package lock 提供分布式锁接口及内存/Redis 实现。
package lock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/idgen"
	"github.com/redis/go-redis/v9"
)

const defaultTTL = 30 * time.Second

// ErrTokenGeneration 表示无法生成非空唯一 token，因此拒绝获取锁，避免多个
// 租约共享空 token 导致旧租约释放时误删新锁。
var ErrTokenGeneration = errors.New("lock: generate token failed")

// newToken 是 token 生成接缝，便于测试熵源失败路径。
var newToken = idgen.NewUUIDStringWithError

func generateToken() (string, error) {
	token, err := newToken()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrTokenGeneration, err)
	}
	if token == "" {
		return "", ErrTokenGeneration
	}
	return token, nil
}

// ReleaseFunc 释放锁。
type ReleaseFunc func(context.Context) error

// Lease 表示已获取的锁租约，支持续租与释放。
type Lease interface {
	// Renew 在租约仍由当前持有者持有时延长租期；租约已丢失时返回 ErrLockLost。
	Renew(ctx context.Context) error
	// Release 释放租约。租约已丢失时安全地返回 nil。
	Release(ctx context.Context) error
}

// Locker 是分布式锁接口。
type Locker interface {
	Acquire(ctx context.Context, key string, ttl time.Duration) (ReleaseFunc, bool, error)
}

// LeaseLocker 是支持返回可续租租约的可选扩展接口。
type LeaseLocker interface {
	Locker
	AcquireLease(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error)
}

type memoryLock struct {
	token     string
	expiresAt time.Time
}

// MemoryLocker 是进程内锁实现，适用于单实例与测试。
type MemoryLocker struct {
	mu    sync.Mutex
	locks map[string]memoryLock
	now   func() time.Time
}

// NewMemoryLocker 创建内存锁。
func NewMemoryLocker() *MemoryLocker {
	return &MemoryLocker{
		locks: make(map[string]memoryLock),
		now:   time.Now,
	}
}

type memoryLease struct {
	locker *MemoryLocker
	key    string
	token  string
	ttl    time.Duration
}

// Renew 校验 token 与过期时间后续租。
func (l *memoryLease) Renew(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	l.locker.mu.Lock()
	defer l.locker.mu.Unlock()
	now := l.locker.now()
	current, ok := l.locker.locks[l.key]
	if !ok || current.token != l.token {
		return ErrLockLost
	}
	if !current.expiresAt.After(now) {
		delete(l.locker.locks, l.key)
		return ErrLockLost
	}
	l.locker.locks[l.key] = memoryLock{token: l.token, expiresAt: now.Add(l.ttl)}
	return nil
}

// Release 仅删除仍由当前 token 持有的锁。
func (l *memoryLease) Release(context.Context) error {
	l.locker.mu.Lock()
	defer l.locker.mu.Unlock()
	if current, ok := l.locker.locks[l.key]; ok && current.token == l.token {
		delete(l.locker.locks, l.key)
	}
	return nil
}

// AcquireLease 尝试获取内存锁并返回可续租租约，惰性清理过期锁。
func (l *MemoryLocker) AcquireLease(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	ttl = normalizeTTL(ttl)
	token, err := generateToken()
	if err != nil {
		return nil, false, err
	}
	now := l.now()
	l.mu.Lock()
	for k, item := range l.locks {
		if !item.expiresAt.After(now) {
			delete(l.locks, k)
		}
	}
	if _, exists := l.locks[key]; exists {
		l.mu.Unlock()
		return nil, false, nil
	}
	l.locks[key] = memoryLock{token: token, expiresAt: now.Add(ttl)}
	l.mu.Unlock()
	return &memoryLease{locker: l, key: key, token: token, ttl: ttl}, true, nil
}

// Acquire 尝试获取锁，惰性清理过期锁并返回释放函数。
func (l *MemoryLocker) Acquire(ctx context.Context, key string, ttl time.Duration) (ReleaseFunc, bool, error) {
	lease, ok, err := l.AcquireLease(ctx, key, ttl)
	if err != nil || !ok {
		return nil, false, err
	}
	return lease.Release, true, nil
}

var releaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)

var renewScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0
`)

// RedisLocker 是基于 Redis SET NX 的锁实现。
type RedisLocker struct {
	client redis.UniversalClient
	prefix string
}

// NewRedisLocker 创建 Redis 锁。
func NewRedisLocker(client redis.UniversalClient) *RedisLocker {
	return &RedisLocker{client: client, prefix: "lock:"}
}

type redisLease struct {
	client  redis.UniversalClient
	fullKey string
	token   string
	ttl     time.Duration
}

// Renew 通过 token 校验后刷新 Redis key 的租期。
func (l *redisLease) Renew(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ttlMS := l.ttl.Milliseconds()
	if ttlMS < 1 {
		ttlMS = 1
	}
	res, err := renewScript.Run(ctx, l.client, []string{l.fullKey}, l.token, ttlMS).Int64()
	if err != nil {
		return err
	}
	if res == 0 {
		return ErrLockLost
	}
	return nil
}

// Release 仅删除仍由当前 token 持有的锁。
func (l *redisLease) Release(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := releaseScript.Run(ctx, l.client, []string{l.fullKey}, l.token).Result()
	return err
}

// AcquireLease 尝试获取 Redis 锁并返回可续租租约。
func (l *RedisLocker) AcquireLease(ctx context.Context, key string, ttl time.Duration) (Lease, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ttl = normalizeTTL(ttl)
	token, err := generateToken()
	if err != nil {
		return nil, false, err
	}
	fullKey := l.prefix + key
	ok, err := l.client.SetNX(ctx, fullKey, token, ttl).Result()
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	return &redisLease{client: l.client, fullKey: fullKey, token: token, ttl: ttl}, true, nil
}

// Acquire 尝试获取锁。
func (l *RedisLocker) Acquire(ctx context.Context, key string, ttl time.Duration) (ReleaseFunc, bool, error) {
	lease, ok, err := l.AcquireLease(ctx, key, ttl)
	if err != nil || !ok {
		return nil, false, err
	}
	return lease.Release, true, nil
}

func normalizeTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return defaultTTL
	}
	return ttl
}

type leaseRenewal struct {
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	err    error
}

func startRenewal(base context.Context, lease Lease, ttl time.Duration, onFailure func()) *leaseRenewal {
	ctx, cancel := context.WithCancel(base)
	r := &leaseRenewal{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		interval := ttl / 3
		if interval <= 0 {
			interval = time.Nanosecond
		}
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			callCtx, callCancel := context.WithTimeout(ctx, ttl)
			err := lease.Renew(callCtx)
			callCancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				r.mu.Lock()
				r.err = err
				r.mu.Unlock()
				onFailure()
				return
			}
			timer.Reset(interval)
		}
	}()
	return r
}

func (r *leaseRenewal) stop() {
	r.cancel()
	<-r.done
}

func (r *leaseRenewal) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

type fnResult struct {
	err        error
	panicValue any
	panicked   bool
}

// WithLock 获取锁并执行 fn，未获取到锁时返回 ErrNotAcquired。
// 当 Locker 实现 LeaseLocker 时会在持有期间自动续租；续租与锁的持有生命周期
// 受传入 ctx 约束：ctx 取消或超时后立即停止续租、尽力释放锁并返回 ctx 错误，
// 即使 fn 忽略 ctx 也不会继续续租或阻塞返回（fn 的 goroutine 可能仍在运行）。
// 续租失败会取消传给 fn 的上下文并停止续租，等待 fn 退出（父 ctx 结束时除外）。
// fn 返回错误时优先保留 fn 的错误，否则返回续租错误；释放错误在成功时返回，
// 否则与主错误合并而不被吞掉。
func WithLock(ctx context.Context, locker Locker, key string, ttl time.Duration, fn func(context.Context) error) (err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ttl = normalizeTTL(ttl)
	var (
		lease     Lease
		release   ReleaseFunc
		renewable bool
	)
	if ll, ok := locker.(LeaseLocker); ok {
		acquired, ok, acquireErr := ll.AcquireLease(ctx, key, ttl)
		if acquireErr != nil {
			return acquireErr
		}
		if !ok {
			return ErrNotAcquired
		}
		lease = acquired
		release = acquired.Release
		renewable = true
	} else {
		acquiredRelease, ok, acquireErr := locker.Acquire(ctx, key, ttl)
		if acquireErr != nil {
			return acquireErr
		}
		if !ok {
			return ErrNotAcquired
		}
		release = acquiredRelease
	}

	fnCtx, cancelFn := context.WithCancel(ctx)
	var (
		renewal       *leaseRenewal
		renewalFailed <-chan struct{}
	)
	if renewable {
		failedCh := make(chan struct{})
		renewal = startRenewal(ctx, lease, ttl, func() {
			close(failedCh)
			cancelFn()
		})
		renewalFailed = failedCh
	}
	defer func() {
		cancelFn()
		if renewal != nil {
			renewal.stop()
			if renewErr := renewal.failure(); renewErr != nil && ctx.Err() == nil && (err == nil || errors.Is(err, context.Canceled)) {
				err = renewErr
			}
		}
		if releaseErr := release(context.WithoutCancel(ctx)); releaseErr != nil {
			if err == nil {
				err = releaseErr
			} else {
				err = errors.Join(err, releaseErr)
			}
		}
	}()
	resultCh := make(chan fnResult, 1)
	go func() {
		res := fnResult{}
		defer func() {
			if p := recover(); p != nil {
				res.panicked = true
				res.panicValue = p
			}
			resultCh <- res
		}()
		res.err = fn(fnCtx)
	}()
	for {
		select {
		case res := <-resultCh:
			if res.panicked {
				panic(res.panicValue)
			}
			err = res.err
			return
		case <-ctx.Done():
			err = ctx.Err()
			return
		case <-renewalFailed:
			// 续租失败已触发 cancelFn：继续等待 fn 观察取消，或父 ctx 结束。
			renewalFailed = nil
		}
	}
}

// ErrNotAcquired 表示锁已被占用。
var ErrNotAcquired = errors.New("lock: key is already locked")

// ErrLockLost 表示租约已过期或被其他持有者替换。
var ErrLockLost = errors.New("lock: lease is no longer held")
