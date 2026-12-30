// Package redis 封装 Redis 连接池及常用命令。
package redis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/durationpb"
)

// RedisPool Redis 连接池。
//
// Config 是构造时对入参的深拷贝，调用方后续修改原始配置不会影响已创建的连接池；
// Config 与 Clients 为兼容旧版本保留导出，构造后应视为只读，不要在并发场景修改或直接赋值。
// 池方法会在内部锁保护下读取 Clients 与关闭状态快照；直接使用 Clients 会绕过连接池的
// 生命周期与参数校验。Close 为一次性语义：关闭后该池不可复用，池上方法返回 goredis.ErrClosed，
// Client()/Options() 返回 nil，如需重新连接请创建新的 RedisPool。
type RedisPool struct {
	Config  *RedisPoolConfig
	Clients *goredis.Client

	mu        sync.RWMutex
	closed    bool
	closeOnce sync.Once
	closeErr  error
	initErr   error
}

// RedisPoolConfig Redis 连接池配置。
//
// 各超时字段为 nil 表示不设置（使用 go-redis 默认值），0 同样使用 go-redis 默认值
// （例如 ReadTimeout 默认为 3s，WriteTimeout 默认跟随 ReadTimeout，DialTimeout 默认 5s，
// ConnMaxIdleTime 默认 30m）；ReadTimeout/WriteTimeout/ConnMaxIdleTime/ConnMaxLifetime
// 的负数（包括 -1、-1s、-1ns）会归一化为 -1 并按 go-redis 语义禁用对应超时或回收。
// DialTimeout 负数会导致拨号立即超时，因此不接受负值并返回 ErrInvalidTimeout。
// 非法 protobuf duration 或转换溢出同样返回 ErrInvalidTimeout。
type RedisPoolConfig struct {
	Addr            string
	UserName        string
	PassWord        string
	Db              int
	PoolSize        int
	MinIdleConns    int
	ReadTimeout     *durationpb.Duration
	WriteTimeout    *durationpb.Duration
	DialTimeout     *durationpb.Duration
	ConnMaxIdleTime *durationpb.Duration
	ConnMaxLifetime *durationpb.Duration
}

const (
	// REDIS_FIND_NULL_ERROR Redis 查询为空时的错误
	// Deprecated: 请使用 errors.Is(err, goredis.Nil) 判断。
	REDIS_FIND_NULL_ERROR = "redis: nil"
)

var (
	// ErrNilRedisClient Redis 客户端为空（模块特有错误）。
	ErrNilRedisClient = errors.New("dbpls: redis client is nil")
	// ErrNilConfig Redis 配置为空，与 dberr.ErrNilConfig 为同一变量。
	ErrNilConfig = dberr.ErrNilConfig
	// ErrNilContext 上下文为空，与 dberr.ErrNilContext 为同一变量。
	ErrNilContext = dberr.ErrNilContext
	// ErrInvalidPoolConfig 通用连接池配置错误，与 dberr.ErrInvalidPoolConfig 为同一变量。
	// Redis 构造器对负 PoolSize/Db/MinIdleConns 返回的错误同时匹配对应具体错误与本错误；
	// 超时、地址错误分别返回 ErrInvalidTimeout/ErrEmptyAddr（不匹配本错误），以保持兼容。
	ErrInvalidPoolConfig = dberr.ErrInvalidPoolConfig
	// ErrNilStreams streams 参数为空。
	ErrNilStreams = errors.New("dbpls: streams is nil")
	// ErrNilStream stream 参数为空。
	ErrNilStream = errors.New("dbpls: stream is nil")
	// ErrNilGroup group 参数为空。
	ErrNilGroup = errors.New("dbpls: group is nil")
	// ErrNilData data 参数为空。
	ErrNilData = errors.New("dbpls: data is nil")
	// ErrEmptyKey key 参数为空。
	ErrEmptyKey = errors.New("dbpls: key is empty")
	// ErrEmptyField field 参数为空。
	ErrEmptyField = errors.New("dbpls: field is empty")
	// ErrEmptyStream stream 参数为空字符串。
	ErrEmptyStream = errors.New("dbpls: stream is empty")
	// ErrEmptyGroup group 参数为空字符串。
	ErrEmptyGroup = errors.New("dbpls: group is empty")
	// ErrEmptyConsumer consumer 参数为空字符串。
	ErrEmptyConsumer = errors.New("dbpls: consumer is empty")
	// ErrNilValues values 参数为空指针。
	ErrNilValues = errors.New("dbpls: values is nil")
	// ErrEmptyValues values 参数为空。
	ErrEmptyValues = errors.New("dbpls: values is empty")
	// ErrInvalidValues values 参数不是合法的 key/value 序列（或 field 不是字符串）。
	ErrInvalidValues = errors.New("dbpls: values must be key-value pairs")
	// ErrEmptyRange pending 查询范围 Start/End 为空。
	ErrEmptyRange = errors.New("dbpls: pending range start/end is empty")
	// ErrInvalidStreams streams 参数不是合法的 key/id 序列。
	ErrInvalidStreams = errors.New("dbpls: streams must contain key/id pairs")
	// ErrInvalidCount count 参数为负数。模块本地 sentinel（有意不与 dberr.ErrInvalidCount
	// 共享变量身份），仅用于 Redis 参数校验；不要与 dberr 同名错误混用。
	ErrInvalidCount = errors.New("dbpls: count must not be negative")
	// ErrInvalidBlock block 参数小于 -1 或超出 time.Duration 可表示范围。
	ErrInvalidBlock = errors.New("dbpls: block must be -1 or non-negative and within duration range")
	// ErrInvalidExpiration expiration 参数为负数。
	ErrInvalidExpiration = errors.New("dbpls: expiration must not be negative")
	// ErrEmptyIDs ids 参数为空。
	ErrEmptyIDs = errors.New("dbpls: ids is empty")
	// ErrInvalidIDs ids 参数包含空字符串。
	ErrInvalidIDs = errors.New("dbpls: ids must not contain empty value")
	// ErrInvalidPoolSize pool size 为负数。
	ErrInvalidPoolSize = errors.New("dbpls: pool size must not be negative")
	// ErrInvalidDB db index 为负数。
	ErrInvalidDB = errors.New("dbpls: db index must not be negative")
	// ErrInvalidMinIdleConns min idle conns 为负数。
	ErrInvalidMinIdleConns = errors.New("dbpls: min idle conns must not be negative")
	// ErrInvalidTimeout timeout 或时长参数非法、转换溢出或 DialTimeout 为负数，
	// 与 dberr.ErrInvalidTimeout 为同一变量。
	ErrInvalidTimeout = dberr.ErrInvalidTimeout
	// ErrEmptyAddr addr 参数为空或仅包含空白字符。
	ErrEmptyAddr = errors.New("dbpls: addr is empty")
	// ErrEmptyID id 参数为空。
	ErrEmptyID = errors.New("dbpls: id is empty")
	// ErrInvalidIdle idle 参数为负数。
	ErrInvalidIdle = errors.New("dbpls: idle must not be negative")
	// ErrInvalidArgs 参数数量或组合非法。
	ErrInvalidArgs = errors.New("dbpls: invalid arguments")
)

// newRedisOptions 将配置转换为 go-redis 配置并校验非法值。
func newRedisOptions(config *RedisPoolConfig) (*goredis.Options, error) {
	if config == nil {
		return nil, nil
	}
	if config.PoolSize < 0 {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPoolConfig, ErrInvalidPoolSize)
	}
	if config.Db < 0 {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPoolConfig, ErrInvalidDB)
	}
	if config.MinIdleConns < 0 {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPoolConfig, ErrInvalidMinIdleConns)
	}
	addr := strings.TrimSpace(config.Addr)
	if addr == "" {
		return nil, ErrEmptyAddr
	}
	opts := &goredis.Options{
		Addr:                  addr,
		Username:              config.UserName,
		Password:              config.PassWord,
		DB:                    config.Db,
		PoolSize:              config.PoolSize,
		MinIdleConns:          config.MinIdleConns,
		PoolFIFO:              true,
		ContextTimeoutEnabled: true,
	}
	// setDuration 将 durationpb.Duration 转换为 time.Duration。
	// nil 表示不设置；0 保持 go-redis 默认值；allowNegative 为 true 时负数（含 -1、-1ns）
	// 归一化为 -1 后透传，按 go-redis 语义禁用对应超时（DialTimeout 不允许负值）。
	// 非法 protobuf duration、不允许的负值或转换溢出（超出 Go time.Duration 范围）返回 ErrInvalidTimeout。
	setDuration := func(dst *time.Duration, src *durationpb.Duration, allowNegative bool) error {
		if src == nil {
			return nil
		}
		if err := src.CheckValid(); err != nil {
			return ErrInvalidTimeout
		}
		secs, nanos := src.GetSeconds(), src.GetNanos()
		negative := secs < 0 || nanos < 0
		if negative {
			if !allowNegative {
				return ErrInvalidTimeout
			}
			// CheckValid 保证 seconds/nanos 同号，取绝对值后统一做溢出检查。
			secs, nanos = -secs, -nanos
		}
		maxSeconds := int64(math.MaxInt64 / int64(time.Second))
		maxNanos := int32(math.MaxInt64 % int64(time.Second))
		if secs > maxSeconds || (secs == maxSeconds && nanos > maxNanos) {
			return ErrInvalidTimeout
		}
		d := src.AsDuration()
		if negative {
			d = -1
		}
		*dst = d
		return nil
	}
	if err := setDuration(&opts.ReadTimeout, config.ReadTimeout, true); err != nil {
		return nil, err
	}
	if err := setDuration(&opts.WriteTimeout, config.WriteTimeout, true); err != nil {
		return nil, err
	}
	if err := setDuration(&opts.DialTimeout, config.DialTimeout, false); err != nil {
		return nil, err
	}
	if err := setDuration(&opts.ConnMaxIdleTime, config.ConnMaxIdleTime, true); err != nil {
		return nil, err
	}
	if err := setDuration(&opts.ConnMaxLifetime, config.ConnMaxLifetime, true); err != nil {
		return nil, err
	}
	return opts, nil
}

// cloneDuration 深拷贝 durationpb.Duration，保留原始字段（包括非法值）用于诊断。
func cloneDuration(src *durationpb.Duration) *durationpb.Duration {
	if src == nil {
		return nil
	}
	return &durationpb.Duration{Seconds: src.GetSeconds(), Nanos: src.GetNanos()}
}

// cloneRedisPoolConfig 深拷贝配置及其中所有 durationpb.Duration 值。
func cloneRedisPoolConfig(config *RedisPoolConfig) *RedisPoolConfig {
	cp := *config
	cp.ReadTimeout = cloneDuration(config.ReadTimeout)
	cp.WriteTimeout = cloneDuration(config.WriteTimeout)
	cp.DialTimeout = cloneDuration(config.DialTimeout)
	cp.ConnMaxIdleTime = cloneDuration(config.ConnMaxIdleTime)
	cp.ConnMaxLifetime = cloneDuration(config.ConnMaxLifetime)
	return &cp
}

// NewRedisPoolWithError 创建 Redis 连接池并返回配置错误；config 为 nil 时返回 ErrNilConfig，
// Addr 为空或仅含空白时返回 ErrEmptyAddr，非空 Addr 会去除首尾空白后传给底层客户端。
// PoolSize/Db/MinIdleConns 为负时返回对应具体错误（同时匹配 ErrInvalidPoolConfig）；
// 超时非法（包括 DialTimeout 为负）或发生转换溢出时返回 ErrInvalidTimeout。
// 构造时会深拷贝 config 及其中的 durationpb 值。
func NewRedisPoolWithError(config *RedisPoolConfig) (*RedisPool, error) {
	if config == nil {
		return nil, ErrNilConfig
	}
	cloned := cloneRedisPoolConfig(config)
	opts, err := newRedisOptions(cloned)
	if err != nil {
		return nil, err
	}
	pool := &RedisPool{Config: cloned}
	pool.Clients = goredis.NewClient(opts)
	return pool, nil
}

// NewRedisPool 创建 Redis 连接池。
//
// 为兼容旧调用，config 为 nil 或配置非法时不返回 error，也不 panic，而是返回一个
// Clients 为 nil 的池（此时方法调用返回 ErrNilRedisClient，具体构造错误可通过 InitErr() 查询）。
// 新代码建议使用 NewRedisPoolWithError 以获取 ErrNilConfig、ErrEmptyAddr、ErrInvalidTimeout 等具体错误
// （负 PoolSize/Db/MinIdleConns 的具体错误同时匹配 ErrInvalidPoolConfig）。
// 构造时会深拷贝 config 及其中的 durationpb 值。
func NewRedisPool(config *RedisPoolConfig) *RedisPool {
	if config == nil {
		return &RedisPool{initErr: ErrNilConfig}
	}
	pool, err := NewRedisPoolWithError(config)
	if err != nil {
		return &RedisPool{Config: cloneRedisPoolConfig(config), initErr: err}
	}
	return pool
}

// InitErr 返回旧构造方法 NewRedisPool 在初始化失败时保存的错误；
// 构造成功或非失败构造的池返回 nil。返回值在构造后不再变化。
func (pool *RedisPool) InitErr() error {
	if pool == nil {
		return nil
	}
	return pool.initErr
}

// Client 返回底层 go-redis 客户端快照；池为 nil、未初始化或已关闭时返回 nil。
//
// 注意：Client() 返回的客户端绕过 RedisPool 的生命周期管理：直接调用其 Close 或修改其
// Options 不会被池的关闭状态跟踪。通常仅用于访问 go-redis 扩展能力，不要用它绕过参数
// 校验或直接关闭底层客户端。
func (pool *RedisPool) Client() *goredis.Client {
	if pool == nil {
		return nil
	}
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	if pool.closed {
		return nil
	}
	return pool.Clients
}

// Options 返回底层客户端有效配置的只读快照；池为 nil、未初始化或已关闭时返回 nil。
// 返回的是副本，修改它不会影响连接池。
func (pool *RedisPool) Options() *goredis.Options {
	client := pool.Client()
	if client == nil {
		return nil
	}
	snapshot := *client.Options()
	return &snapshot
}

func (pool *RedisPool) client(ctx *context.Context) (*goredis.Client, context.Context, error) {
	if pool == nil {
		return nil, nil, ErrNilRedisClient
	}
	// 在锁内读取关闭状态与客户端快照；外部直接改写导出字段不受支持。
	pool.mu.RLock()
	closed := pool.closed
	client := pool.Clients
	pool.mu.RUnlock()
	// 关闭状态优先于 Clients == nil：NewRedisPool(nil) 等失败构造的空池在 Close 之后
	// 也统一返回 goredis.ErrClosed。
	if closed {
		return nil, nil, goredis.ErrClosed
	}
	if client == nil {
		return nil, nil, ErrNilRedisClient
	}
	if ctx == nil || *ctx == nil {
		return nil, nil, ErrNilContext
	}
	return client, *ctx, nil
}

// Ping ping 命令。
func (pool *RedisPool) Ping(ctx *context.Context) (string, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return "", err
	}
	return c.Ping(stdCtx).Result()
}

// Get 获取 key 对应的值。
func (pool *RedisPool) Get(ctx *context.Context, key string) (string, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", ErrEmptyKey
	}
	return c.Get(stdCtx, key).Result()
}

// Set 设置 key 的值，expiration 为 0 表示不过期。
func (pool *RedisPool) Set(ctx *context.Context, key string, value any, expiration time.Duration) (string, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", ErrEmptyKey
	}
	if expiration < 0 {
		return "", ErrInvalidExpiration
	}
	return c.Set(stdCtx, key, value, expiration).Result()
}

// Del 删除 key。
func (pool *RedisPool) Del(ctx *context.Context, key string) (int64, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if key == "" {
		return 0, ErrEmptyKey
	}
	return c.Del(stdCtx, key).Result()
}

// Exists 检查 key 是否存在。
func (pool *RedisPool) Exists(ctx *context.Context, keys ...string) (int64, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if len(keys) == 0 {
		return 0, ErrEmptyKey
	}
	for _, key := range keys {
		if key == "" {
			return 0, ErrEmptyKey
		}
	}
	return c.Exists(stdCtx, keys...).Result()
}

// Expire 设置 key 的过期时间，expiration 必须大于 0。
func (pool *RedisPool) Expire(ctx *context.Context, key string, expiration time.Duration) (bool, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return false, err
	}
	if key == "" {
		return false, ErrEmptyKey
	}
	if expiration <= 0 {
		return false, ErrInvalidExpiration
	}
	return c.Expire(stdCtx, key, expiration).Result()
}

// TTL 获取 key 的剩余过期时间。
func (pool *RedisPool) TTL(ctx *context.Context, key string) (time.Duration, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if key == "" {
		return 0, ErrEmptyKey
	}
	return c.TTL(stdCtx, key).Result()
}

// HGet 获取 HashTable 中的值。
func (pool *RedisPool) HGet(ctx *context.Context, key, field string) (string, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", ErrEmptyKey
	}
	if field == "" {
		return "", ErrEmptyField
	}
	return c.HGet(stdCtx, key, field).Result()
}

// flattenHashValues 将 HSet 支持的平铺参数、[]string、[]interface{} 或 map 参数展开为 field/value 序列。
func flattenHashValues(values []interface{}) ([]interface{}, error) {
	if len(values) == 1 {
		switch v := values[0].(type) {
		case []string:
			values = make([]interface{}, len(v))
			for i, s := range v {
				values[i] = s
			}
		case []interface{}:
			values = v
		case map[string]interface{}:
			values = make([]interface{}, 0, len(v)*2)
			for k, val := range v {
				values = append(values, k, val)
			}
		case map[string]string:
			values = make([]interface{}, 0, len(v)*2)
			for k, val := range v {
				values = append(values, k, val)
			}
		}
	}
	if len(values) == 0 {
		return nil, ErrEmptyValues
	}
	if len(values)%2 != 0 {
		return nil, ErrInvalidValues
	}
	for i := 0; i < len(values); i += 2 {
		field, ok := values[i].(string)
		if !ok {
			return nil, ErrInvalidValues
		}
		if field == "" {
			return nil, ErrEmptyField
		}
	}
	return values, nil
}

// HSet 设置 HashTable 中的字段值，支持平铺 field/value、[]string、[]interface{} 或 map 参数。
// field 必须为非空字符串；非字符串 field 或不是成对序列返回 ErrInvalidValues，
// 空字符串 field 返回 ErrEmptyField。
func (pool *RedisPool) HSet(ctx *context.Context, key string, values ...interface{}) (int64, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if key == "" {
		return 0, ErrEmptyKey
	}
	flat, err := flattenHashValues(values)
	if err != nil {
		return 0, err
	}
	return c.HSet(stdCtx, key, flat...).Result()
}

// HDel 删除 HashTable 中的某个值。
func (pool *RedisPool) HDel(ctx *context.Context, key, field string) (int64, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if key == "" {
		return 0, ErrEmptyKey
	}
	if field == "" {
		return 0, ErrEmptyField
	}
	return c.HDel(stdCtx, key, field).Result()
}

// HKeys 获取 HashTable 中所有的 field。
// 支持新两参调用 `HKeys(ctx, key)`；为兼容旧三参调用 `HKeys(ctx, key, field)`，
// 最多允许一个兼容参数且不参与查询，超过一个参数返回 ErrInvalidArgs。
func (pool *RedisPool) HKeys(ctx *context.Context, key string, legacy ...string) ([]string, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, ErrEmptyKey
	}
	if len(legacy) > 1 {
		return nil, ErrInvalidArgs
	}
	return c.HKeys(stdCtx, key).Result()
}

// XAdd redis XADD 命令，Values 必须为非空、偶数个的 field/value 序列（*[]string）。
// id 不能为空（否则返回 ErrEmptyID），自动生成 ID 请传入 "*"。
// 字段名（偶数下标）不能为空，否则返回 ErrEmptyField；字段数量非法返回 ErrInvalidValues/ErrEmptyValues。
// 发送前会复制 values，调用方在调用开始后修改原切片不会影响本次命令。
func (pool *RedisPool) XAdd(
	ctx *context.Context,
	stream string,
	id string,
	values *[]string,
) (string, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return "", err
	}
	if stream == "" {
		return "", ErrEmptyStream
	}
	if id == "" {
		return "", ErrEmptyID
	}
	if values == nil {
		return "", ErrNilValues
	}
	// 尽快复制一份 values 快照，避免调用方在命令构造/执行期间修改原切片影响本次命令。
	flat := append([]string(nil), (*values)...)
	if len(flat) == 0 {
		return "", ErrEmptyValues
	}
	if len(flat)%2 != 0 {
		return "", ErrInvalidValues
	}
	for i := 0; i < len(flat); i += 2 {
		if flat[i] == "" {
			return "", ErrEmptyField
		}
	}
	data := &goredis.XAddArgs{
		Stream: stream,
		ID:     id,
		Values: flat,
	}
	return c.XAdd(stdCtx, data).Result()
}

// XReadGroup redis XREADGROUP 命令，streams 需按 key/id 成对提供（形如 stream1 id1 stream2 id2，
// Redis 协议要求所有 key 在前、所有 id 在后，本方法会重新排序）。
//
// block 单位为秒：
//   - block == -1 表示非阻塞读取，不向服务端发送 BLOCK 参数；
//   - block >= 0 时转换为毫秒传给 BLOCK，其中 block == 0 表示永久阻塞；
//   - block < -1 或超过 time.Duration 可表示范围时返回 ErrInvalidBlock。
//
// 取消语义（go-redis v9）：封装启用 ContextTimeoutEnabled，仅把 ctx 的 deadline 映射为
// socket 读超时；对已开始的阻塞读，仅取消 ctx（WithCancel，无 deadline）不会中断底层
// socket 读取，需要 ctx deadline、关闭连接池（Close）或等待服务端在 BLOCK 时间内返回。
// block == 0 且 ctx 无 deadline 时可能永久阻塞，调用方应提供 deadline 或可触发 Close 的
// 生命周期控制。
//
// count 不能为负数，group/consumer 不能为空，streams 必须是非空的成对序列。
func (pool *RedisPool) XReadGroup(
	ctx *context.Context,
	group string,
	consumer string,
	streams *[]string,
	count int64,
	block int64,
	noAck bool,
) (*[]goredis.XStream, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return nil, err
	}
	if group == "" {
		return nil, ErrEmptyGroup
	}
	if consumer == "" {
		return nil, ErrEmptyConsumer
	}
	if streams == nil {
		return nil, ErrNilStreams
	}
	if len(*streams) < 2 || len(*streams)%2 != 0 {
		return nil, ErrInvalidStreams
	}
	for _, s := range *streams {
		if s == "" {
			return nil, ErrInvalidStreams
		}
	}
	if count < 0 {
		return nil, ErrInvalidCount
	}
	if block < -1 || block > math.MaxInt64/int64(time.Second) {
		return nil, ErrInvalidBlock
	}
	blockDuration := time.Duration(-1) // <0 时 go-redis 不发送 BLOCK 参数
	if block >= 0 {
		blockDuration = time.Duration(block) * time.Second
	}
	// 入参按 key/id 成对提供，go-redis / Redis 协议要求所有 key 在前、所有 id 在后。
	half := len(*streams) / 2
	ordered := make([]string, 0, len(*streams))
	for i := 0; i < half; i++ {
		ordered = append(ordered, (*streams)[i*2])
	}
	for i := 0; i < half; i++ {
		ordered = append(ordered, (*streams)[i*2+1])
	}
	// 设置查询数据
	data := &goredis.XReadGroupArgs{
		Group:    group,
		Consumer: consumer,
		Streams:  ordered,
		Count:    count,
		Block:    blockDuration,
		NoAck:    noAck,
	}
	values, err := c.XReadGroup(stdCtx, data).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			empty := []goredis.XStream{}
			return &empty, nil
		}
		return nil, err
	}
	return &values, nil
}

// XPendingGroup 查询消费者组的待处理消息统计（待处理总数、最小/最大 ID 及各消费者数量）。
// stream 与 group 均不能为 nil 或空字符串。
func (pool *RedisPool) XPendingGroup(
	ctx *context.Context,
	stream *string,
	group *string,
) (*goredis.XPending, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return nil, err
	}
	if stream == nil {
		return nil, ErrNilStream
	}
	if *stream == "" {
		return nil, ErrEmptyStream
	}
	if group == nil {
		return nil, ErrNilGroup
	}
	if *group == "" {
		return nil, ErrEmptyGroup
	}
	values, err := c.XPending(stdCtx, *stream, *group).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return &goredis.XPending{Consumers: map[string]int64{}}, nil
		}
		return nil, err
	}
	return values, nil
}

// XPendingConsumer 查询消费者待处理消息范围及每条消息 ID。
// data 不能为空；Stream、Group 必须非空，Start/End 必须为非空范围（否则返回 ErrEmptyRange），
// Count 不能为负（ErrInvalidCount），Idle 不能为负（ErrInvalidIdle）。
func (pool *RedisPool) XPendingConsumer(
	ctx *context.Context,
	data *goredis.XPendingExtArgs,
) (*[]goredis.XPendingExt, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, ErrNilData
	}
	if data.Stream == "" {
		return nil, ErrEmptyStream
	}
	if data.Group == "" {
		return nil, ErrEmptyGroup
	}
	if data.Start == "" || data.End == "" {
		return nil, ErrEmptyRange
	}
	if data.Count < 0 {
		return nil, ErrInvalidCount
	}
	if data.Idle < 0 {
		return nil, ErrInvalidIdle
	}
	values, err := c.XPendingExt(stdCtx, data).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			empty := []goredis.XPendingExt{}
			return &empty, nil
		}
		return nil, err
	}
	return &values, nil
}

// XAck 消息ACK。
func (pool *RedisPool) XAck(
	ctx *context.Context,
	stream string,
	group string,
	ids ...string,
) (int64, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if stream == "" {
		return 0, ErrEmptyStream
	}
	if group == "" {
		return 0, ErrEmptyGroup
	}
	if len(ids) == 0 {
		return 0, ErrEmptyIDs
	}
	for _, id := range ids {
		if id == "" {
			return 0, ErrInvalidIDs
		}
	}
	return c.XAck(stdCtx, stream, group, ids...).Result()
}

// XDel 删除消息。
func (pool *RedisPool) XDel(
	ctx *context.Context,
	stream string,
	ids ...string,
) (int64, error) {
	c, stdCtx, err := pool.client(ctx)
	if err != nil {
		return 0, err
	}
	if stream == "" {
		return 0, ErrEmptyStream
	}
	if len(ids) == 0 {
		return 0, ErrEmptyIDs
	}
	for _, id := range ids {
		if id == "" {
			return 0, ErrInvalidIDs
		}
	}
	return c.XDel(stdCtx, stream, ids...).Result()
}

// Close 关闭 Redis 连接池，可重复且可并发调用（幂等）。
//
// 生命周期契约：
//   - 首次 Close 会同步关闭底层客户端；并发的其他 Close 调用会等待首次关闭完成，
//     并返回与首次调用一致的结果（首次 Close 的错误会被缓存，后续调用同样返回该错误；
//     底层客户端返回 goredis.ErrClosed 视为成功）。
//   - 关闭后池进入永久关闭状态，后续命令方法返回 goredis.ErrClosed（包括 NewRedisPool(nil)
//     这类 Clients 为 nil 的空池，关闭状态优先于 nil client）；该池不可复用，如需重连请
//     创建新的 RedisPool。nil 池调用 Close 返回 nil。
//   - 关闭时已在执行中的命令不会被本封装取消，可能正常完成，也可能由底层 go-redis
//     返回连接关闭或 goredis.ErrClosed 相关错误。
func (pool *RedisPool) Close() error {
	if pool == nil {
		return nil
	}
	pool.closeOnce.Do(func() {
		pool.mu.Lock()
		pool.closed = true
		client := pool.Clients
		pool.mu.Unlock()
		if client == nil {
			return
		}
		if err := client.Close(); err != nil && !errors.Is(err, goredis.ErrClosed) {
			pool.mu.Lock()
			pool.closeErr = err
			pool.mu.Unlock()
		}
	})
	pool.mu.RLock()
	err := pool.closeErr
	pool.mu.RUnlock()
	return err
}
