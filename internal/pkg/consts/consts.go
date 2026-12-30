// Package consts 提供写入 context 的通用键常量与读写辅助函数。
// 业务层与中间件应通过本包读写请求级元数据，避免各包定义私有键导致丢失。
package consts

import (
	"context"
	"sync"
)

// ContextKey 是 context 值键类型，避免与其它包的键冲突。
type ContextKey string

const (
	// ContextKeyRequestID 请求 ID 键。
	ContextKeyRequestID ContextKey = "request_id"
	// ContextKeyUserID 认证后的用户标识键。
	ContextKeyUserID ContextKey = "user_id"
	// ContextKeyUserRoles 认证后的用户角色列表键。
	ContextKeyUserRoles ContextKey = "user_roles"
	// ContextKeyTenantID 租户标识键。
	ContextKeyTenantID ContextKey = "tenant_id"
	// ContextKeyTraceID 链路追踪 ID 键。
	ContextKeyTraceID ContextKey = "trace_id"
	// ContextKeyClientIP 客户端 IP 键。
	ContextKeyClientIP ContextKey = "client_ip"
	// ContextKeyLanguage 请求语言键（规范化 BCP 47 标签）。
	ContextKeyLanguage ContextKey = "language"
)

// contextKeys 列出需要从父 context 复制到 carrier 的已知键。
var contextKeys = []ContextKey{
	ContextKeyRequestID,
	ContextKeyUserID,
	ContextKeyUserRoles,
	ContextKeyTenantID,
	ContextKeyTraceID,
	ContextKeyClientIP,
	ContextKeyLanguage,
}

type valueCarrier struct {
	mu     sync.RWMutex
	values map[ContextKey]any
}

type carrierKey struct{}

// WithContext 初始化请求级可变上下文容器，使外层中间件（例如慢请求日志）
// 在调用返回后仍能读取内层中间件写入的 request_id、user_id 等值。
//
// 调用顺序：应在请求入口、任何 With* 写入之前调用，以便写入值被同一请求的
// 外层读取。若父 context 中已存在已知键（例如在 WithContext 之前写入的值），
// 它们会被复制进 carrier；carrier 内的切片值会被复制，避免外部修改。
//
// 注意：carrier 在同一请求作用域内共享，写入对同一作用域的所有派生 context
// 可见（这是响应编码器与慢日志能读取内层值的机制）。需要完全隔离的并发分支
// 不应复用同一个带 carrier 的父 context。
func WithContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if carrierFromContext(ctx) != nil {
		return ctx
	}
	carrier := &valueCarrier{values: make(map[ContextKey]any, len(contextKeys))}
	for _, key := range contextKeys {
		value := ctx.Value(key)
		if value == nil {
			continue
		}
		if roles, ok := value.([]string); ok {
			value = append([]string(nil), roles...)
		}
		carrier.values[key] = value
	}
	return context.WithValue(ctx, carrierKey{}, carrier)
}

func carrierFromContext(ctx context.Context) *valueCarrier {
	if ctx == nil {
		return nil
	}
	carrier, _ := ctx.Value(carrierKey{}).(*valueCarrier)
	return carrier
}

func (c *valueCarrier) set(key ContextKey, value any) {
	c.mu.Lock()
	c.values[key] = value
	c.mu.Unlock()
}

func (c *valueCarrier) get(key ContextKey) (any, bool) {
	c.mu.RLock()
	value, ok := c.values[key]
	c.mu.RUnlock()
	return value, ok
}

func withValue(ctx context.Context, key ContextKey, value any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if carrier := carrierFromContext(ctx); carrier != nil {
		carrier.set(key, value)
	}
	return context.WithValue(ctx, key, value)
}

func valueFromContext(ctx context.Context, key ContextKey) any {
	if ctx == nil {
		return nil
	}
	if carrier := carrierFromContext(ctx); carrier != nil {
		if value, ok := carrier.get(key); ok {
			return value
		}
	}
	return ctx.Value(key)
}

// WithRequestID 将 request_id 写入 context。
func WithRequestID(ctx context.Context, id string) context.Context {
	return withValue(ctx, ContextKeyRequestID, id)
}

// RequestIDFromContext 从 context 读取 request_id。
func RequestIDFromContext(ctx context.Context) string {
	return stringFromContext(ctx, ContextKeyRequestID)
}

// WithUserID 将 user_id 写入 context。
func WithUserID(ctx context.Context, id string) context.Context {
	return withValue(ctx, ContextKeyUserID, id)
}

// UserIDFromContext 从 context 读取 user_id。
func UserIDFromContext(ctx context.Context) string {
	return stringFromContext(ctx, ContextKeyUserID)
}

// WithUserRoles 将用户角色列表写入 context，写入前复制切片避免外部修改。
func WithUserRoles(ctx context.Context, roles []string) context.Context {
	cloned := append([]string(nil), roles...)
	return withValue(ctx, ContextKeyUserRoles, cloned)
}

// UserRolesFromContext 从 context 读取用户角色列表并返回副本。
func UserRolesFromContext(ctx context.Context) []string {
	roles, _ := valueFromContext(ctx, ContextKeyUserRoles).([]string)
	return append([]string(nil), roles...)
}

// WithTenantID 将 tenant_id 写入 context。
func WithTenantID(ctx context.Context, id string) context.Context {
	return withValue(ctx, ContextKeyTenantID, id)
}

// TenantIDFromContext 从 context 读取 tenant_id。
func TenantIDFromContext(ctx context.Context) string {
	return stringFromContext(ctx, ContextKeyTenantID)
}

// WithLanguage 将规范化语言标签（例如 zh-CN）写入 context。
func WithLanguage(ctx context.Context, language string) context.Context {
	return withValue(ctx, ContextKeyLanguage, language)
}

// LanguageFromContext 从 context 读取请求语言标签，未设置时返回空串。
func LanguageFromContext(ctx context.Context) string {
	return stringFromContext(ctx, ContextKeyLanguage)
}

// WithTraceID 将 trace_id 写入 context。
func WithTraceID(ctx context.Context, id string) context.Context {
	return withValue(ctx, ContextKeyTraceID, id)
}

// TraceIDFromContext 从 context 读取 trace_id。
func TraceIDFromContext(ctx context.Context) string {
	return stringFromContext(ctx, ContextKeyTraceID)
}

// WithClientIP 将 client_ip 写入 context。
func WithClientIP(ctx context.Context, ip string) context.Context {
	return withValue(ctx, ContextKeyClientIP, ip)
}

// ClientIPFromContext 从 context 读取 client_ip。
func ClientIPFromContext(ctx context.Context) string {
	return stringFromContext(ctx, ContextKeyClientIP)
}

func stringFromContext(ctx context.Context, key ContextKey) string {
	value, _ := valueFromContext(ctx, key).(string)
	return value
}
