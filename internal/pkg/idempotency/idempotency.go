// Package idempotency 提供进程内幂等键去重中间件。
//
// Store 仅保存在当前进程内存中，多副本部署时各实例互不共享结果，需要跨实例
// 幂等时应替换为基于 Redis/数据库的共享实现。默认存储键绑定传输类型、操作名、
// 调用者身份（consts 中的 user_id/tenant_id）与 Idempotency-Key，因此不同用户
// 或租户复用同一 Header 键互不影响；默认不包含请求体，需要请求体绑定时可通过
// MiddlewareOptions.Fingerprint 提供摘要。
package idempotency

import (
	"context"
	"errors"
	nethttp "net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
)

const headerName = "Idempotency-Key"

type entry struct {
	done      chan struct{}
	reply     any
	err       error
	expiresAt time.Time
}

// Store 缓存幂等键对应的执行结果。
type Store struct {
	mu      sync.Mutex
	entries map[string]*entry
	ttl     time.Duration
	now     func() time.Time
}

// NewStore 创建幂等结果存储。
func NewStore(ttl time.Duration) *Store {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &Store{
		entries: make(map[string]*entry),
		ttl:     ttl,
		now:     time.Now,
	}
}

// Do 在同一个 key 上只执行一次 fn，重复请求等待并复用第一次的结果。
func (s *Store) Do(ctx context.Context, key string, fn func(context.Context) (any, error)) (reply any, err error) {
	for attempt := 0; ; attempt++ {
		s.mu.Lock()
		s.cleanupLocked(s.now())
		if existing, ok := s.entries[key]; ok {
			s.mu.Unlock()
			select {
			case <-existing.done:
				// leader 因瞬态取消被移除时，等待者重试本次加载。
				if attempt == 0 && ctx.Err() == nil && transientContextError(existing.err) {
					continue
				}
				return existing.reply, existing.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		current := &entry{done: make(chan struct{})}
		s.entries[key] = current
		s.mu.Unlock()

		defer func() {
			if p := recover(); p != nil {
				s.mu.Lock()
				delete(s.entries, key)
				s.mu.Unlock()
				current.reply = nil
				current.err = errs.InternalServer("IDEMPOTENCY_PANIC", "request processing panicked")
				close(current.done)
				panic(p)
			}
		}()
		reply, err = fn(ctx)
		current.reply = reply
		current.err = err
		// 请求上下文取消或超时是瞬态错误，不缓存结果，避免后续请求被同一个
		// 取消结果长期拒绝。
		if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil) {
			s.mu.Lock()
			if s.entries[key] == current {
				delete(s.entries, key)
			}
			s.mu.Unlock()
		} else {
			current.expiresAt = s.now().Add(s.ttl)
		}
		close(current.done)
		return reply, err
	}
}

func transientContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (s *Store) cleanupLocked(now time.Time) {
	for key, item := range s.entries {
		select {
		case <-item.done:
			if !item.expiresAt.After(now) {
				delete(s.entries, key)
			}
		default:
		}
	}
}

// MiddlewareOptions 配置幂等中间件。
type MiddlewareOptions struct {
	Enabled  bool
	Required bool
	Store    *Store
	Methods  []string
	// KeyFunc 可选覆盖存储键派生逻辑；默认键包含传输类型、操作名、调用者
	// user_id/tenant_id 与 Idempotency-Key。
	KeyFunc func(ctx context.Context, tr transport.Transporter, key string) string
	// Fingerprint 可选计算请求体摘要并绑定到存储键，使相同键但不同请求体
	// 视为不同请求。默认关闭，避免对任意请求类型做不可靠的通用序列化。
	Fingerprint func(ctx context.Context, req any) (string, error)
}

// Server 返回幂等中间件：读取 Idempotency-Key 并对重复请求返回首次结果。
func Server(opts MiddlewareOptions) middleware.Middleware {
	store := opts.Store
	if store == nil {
		store = NewStore(10 * time.Minute)
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if !opts.Enabled {
				return handler(ctx, req)
			}
			tr, ok := transport.FromServerContext(ctx)
			if !ok || !shouldProtect(tr, opts.Methods) {
				return handler(ctx, req)
			}
			key := headerValue(tr, headerName)
			if key == "" {
				if opts.Required {
					return nil, errs.BadRequest("IDEMPOTENCY_KEY_REQUIRED", "missing Idempotency-Key header")
				}
				return handler(ctx, req)
			}
			storeKey, err := deriveKey(opts, ctx, tr, req, key)
			if err != nil {
				return nil, err
			}
			return store.Do(ctx, storeKey, func(ctx context.Context) (any, error) {
				return handler(ctx, req)
			})
		}
	}
}

func deriveKey(opts MiddlewareOptions, ctx context.Context, tr transport.Transporter, req any, key string) (string, error) {
	storeKey := ""
	if opts.KeyFunc != nil {
		storeKey = opts.KeyFunc(ctx, tr, key)
	} else {
		storeKey = defaultKey(ctx, tr, key)
	}
	if opts.Fingerprint != nil {
		fingerprint, err := opts.Fingerprint(ctx, req)
		if err != nil {
			return "", err
		}
		if fingerprint != "" {
			storeKey = lengthPrefixed(storeKey) + "|fp=" + strconv.Itoa(len(fingerprint)) + ":" + fingerprint
		}
	}
	return storeKey, nil
}

func lengthPrefixed(value string) string {
	return strconv.Itoa(len(value)) + ":" + value
}

func defaultKey(ctx context.Context, tr transport.Transporter, key string) string {
	kind := tr.Kind().String()
	operation := tr.Operation()
	userID := consts.UserIDFromContext(ctx)
	tenantID := consts.TenantIDFromContext(ctx)
	return "kind=" + lengthPrefixed(kind) +
		"|op=" + lengthPrefixed(operation) +
		"|user=" + lengthPrefixed(userID) +
		"|tenant=" + lengthPrefixed(tenantID) +
		"|key=" + lengthPrefixed(key)
}

func shouldProtect(tr transport.Transporter, methods []string) bool {
	operation := tr.Operation()
	method := ""
	if ht, ok := tr.(interface{ Request() *nethttp.Request }); ok {
		if req := ht.Request(); req != nil {
			method = req.Method
		}
	}
	if len(methods) == 0 {
		if method != "" {
			return method != nethttp.MethodGet && method != nethttp.MethodHead && method != nethttp.MethodOptions
		}
		return true
	}
	for _, item := range methods {
		if strings.EqualFold(item, method) || strings.HasPrefix(operation, item) {
			return true
		}
	}
	return false
}

func headerValue(tr transport.Transporter, key string) string {
	header := tr.RequestHeader()
	if header == nil {
		return ""
	}
	for _, k := range header.Keys() {
		if strings.EqualFold(k, key) {
			if values := header.Values(k); len(values) > 0 {
				return values[0]
			}
		}
	}
	return ""
}
