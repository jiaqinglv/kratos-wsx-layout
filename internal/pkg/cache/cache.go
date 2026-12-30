// Package cache 提供 cache-aside 封装：TTL、防穿透负缓存、按 key 串行化加载
// 与可插拔的存储后端（内存/Redis）。
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/redis/go-redis/v9"
)

// Store 是缓存存储后端。
type Store interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}

type memoryEntry struct {
	value     []byte
	expiresAt time.Time
}

// MemoryStore 是进程内缓存实现。
type MemoryStore struct {
	mu      sync.RWMutex
	entries map[string]memoryEntry
	now     func() time.Time
}

// NewMemoryStore 创建内存缓存存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		entries: make(map[string]memoryEntry),
		now:     time.Now,
	}
}

// Get 读取缓存。使用写锁将过期检查与删除原子化，避免并发 Set 写入的
// 新值被过期清理误删。
func (s *MemoryStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return nil, false, nil
	}
	if !entry.expiresAt.IsZero() && !entry.expiresAt.After(s.now()) {
		delete(s.entries, key)
		return nil, false, nil
	}
	return append([]byte(nil), entry.value...), true, nil
}

// Set 写入缓存。
func (s *MemoryStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = s.now().Add(ttl)
	}
	s.mu.Lock()
	s.entries[key] = memoryEntry{value: append([]byte(nil), value...), expiresAt: expiresAt}
	s.mu.Unlock()
	return nil
}

// Delete 删除缓存。
func (s *MemoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
	return nil
}

// RedisStore 是基于 Redis 的缓存实现。
type RedisStore struct {
	client redis.UniversalClient
}

// NewRedisStore 创建 Redis 缓存存储。
func NewRedisStore(client redis.UniversalClient) *RedisStore {
	return &RedisStore{client: client}
}

// Get 读取缓存。
func (s *RedisStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	value, err := s.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}

// Set 写入缓存。
func (s *RedisStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return s.client.Set(ctx, key, value, ttl).Err()
}

// Delete 删除缓存。
func (s *RedisStore) Delete(ctx context.Context, key string) error {
	return s.client.Del(ctx, key).Err()
}

type envelope struct {
	Negative bool            `json:"negative,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}

// Options 配置 Cache。
type Options struct {
	Namespace     string
	TTL           time.Duration
	NegativeTTL   time.Duration
	NegativeError error
	// OnError 在缓存读写失败（例如 Redis 短暂不可用）时于 per-key gate 之外
	// 被调用，便于观测与告警；回调执行在请求路径上，应保持轻量，可安全重入
	// Cache。不影响已成功加载的结果返回。
	OnError func(key string, err error)
}

// Cache 是泛型 cache-aside 封装。
type keyGate struct {
	token chan struct{}
	refs  int
}

type Cache[T any] struct {
	store Store
	opts  Options

	gatesMu sync.Mutex
	gates   map[string]*keyGate
}

// New 创建 Cache。
func New[T any](store Store, opts Options) *Cache[T] {
	if store == nil {
		store = NewMemoryStore()
	}
	if opts.TTL <= 0 {
		opts.TTL = 5 * time.Minute
	}
	if opts.NegativeTTL <= 0 {
		opts.NegativeTTL = 30 * time.Second
	}
	if opts.NegativeError == nil {
		opts.NegativeError = errs.NotFound("CACHE_NOT_FOUND", "resource not found")
	}
	return &Cache[T]{
		store: store,
		opts:  opts,
		gates: make(map[string]*keyGate),
	}
}

func (c *Cache[T]) fullKey(key string) string {
	if c.opts.Namespace == "" {
		return key
	}
	return c.opts.Namespace + ":" + key
}

// GetOrLoad 优先从缓存读取，未命中时通过 loader 加载并写回缓存。
// 同一 key 的加载与失效通过 per-key gate 串行化，不阻塞其他 key；等待同一
// key 时会响应 ctx 取消。读失败或写回失败会降级到 loader 并稍后在锁外上报
// OnError，避免回调重入死锁。
func (c *Cache[T]) GetOrLoad(ctx context.Context, key string, loader func(context.Context) (T, error)) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	gate, err := c.acquireGate(ctx, key)
	if err != nil {
		return zero, err
	}
	var reportErrs []error
	defer func() {
		c.releaseGate(key, gate)
		for _, reportErr := range reportErrs {
			c.reportError(key, reportErr)
		}
	}()

	if err := ctx.Err(); err != nil {
		return zero, err
	}
	value, ok, negative, getErr := c.get(ctx, key)
	if ok {
		return value, nil
	}
	if negative {
		return zero, c.opts.NegativeError
	}
	if getErr != nil {
		reportErrs = append(reportErrs, getErr)
	} else {
		// 二次检查，减少同进程内重复加载。
		value, ok, negative, err = c.get(ctx, key)
		if ok {
			return value, nil
		}
		if negative {
			return zero, c.opts.NegativeError
		}
		if err != nil {
			reportErrs = append(reportErrs, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	value, err = loader(ctx)
	if err != nil {
		if kerrors.IsNotFound(err) || errors.Is(err, c.opts.NegativeError) {
			if setErr := c.setRaw(ctx, key, envelope{Negative: true}, c.opts.NegativeTTL); setErr != nil {
				reportErrs = append(reportErrs, setErr)
			}
			return zero, err
		}
		return zero, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return zero, err
	}
	if setErr := c.setRaw(ctx, key, envelope{Value: data}, c.opts.TTL); setErr != nil {
		reportErrs = append(reportErrs, setErr)
	}
	return value, nil
}

func (c *Cache[T]) reportError(key string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if c.opts.OnError != nil {
		c.opts.OnError(key, err)
	}
}

// Invalidate 删除指定 key 的缓存；等待该 key 的在途加载结束后再删除。
func (c *Cache[T]) Invalidate(ctx context.Context, key string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gate, err := c.acquireGate(ctx, key)
	if err != nil {
		return err
	}
	defer c.releaseGate(key, gate)
	return c.store.Delete(ctx, c.fullKey(key))
}

func (c *Cache[T]) acquireGate(ctx context.Context, key string) (*keyGate, error) {
	fullKey := c.fullKey(key)
	c.gatesMu.Lock()
	gate := c.gates[fullKey]
	if gate == nil {
		gate = &keyGate{token: make(chan struct{}, 1)}
		c.gates[fullKey] = gate
	}
	gate.refs++
	c.gatesMu.Unlock()
	if err := ctx.Err(); err != nil {
		c.dropGateRef(fullKey, gate)
		return nil, err
	}
	select {
	case gate.token <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate.token
			c.dropGateRef(fullKey, gate)
			return nil, err
		}
		return gate, nil
	case <-ctx.Done():
		c.dropGateRef(fullKey, gate)
		return nil, ctx.Err()
	}
}

func (c *Cache[T]) releaseGate(key string, gate *keyGate) {
	<-gate.token
	c.dropGateRef(c.fullKey(key), gate)
}

func (c *Cache[T]) dropGateRef(fullKey string, gate *keyGate) {
	c.gatesMu.Lock()
	gate.refs--
	if gate.refs <= 0 {
		delete(c.gates, fullKey)
	}
	c.gatesMu.Unlock()
}

func (c *Cache[T]) get(ctx context.Context, key string) (T, bool, bool, error) {
	var zero T
	raw, ok, err := c.store.Get(ctx, c.fullKey(key))
	if err != nil || !ok {
		return zero, false, false, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return zero, false, false, nil
	}
	if env.Negative {
		return zero, false, true, nil
	}
	var value T
	if err := json.Unmarshal(env.Value, &value); err != nil {
		return zero, false, false, nil
	}
	return value, true, false, nil
}

func (c *Cache[T]) setRaw(ctx context.Context, key string, env envelope, ttl time.Duration) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	return c.store.Set(ctx, c.fullKey(key), data, ttl)
}
