package redis

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestNewRedisOptions(t *testing.T) {
	opts, err := newRedisOptions(nil)
	if err != nil || opts != nil {
		t.Fatalf("newRedisOptions(nil) = %v, %v; want nil, nil", opts, err)
	}

	opts, err = newRedisOptions(&RedisPoolConfig{
		Addr:            "127.0.0.1:6379",
		UserName:        "user",
		PassWord:        "pass",
		Db:              2,
		PoolSize:        10,
		MinIdleConns:    3,
		ReadTimeout:     durationpb.New(2 * time.Second),
		WriteTimeout:    durationpb.New(3 * time.Second),
		DialTimeout:     durationpb.New(4 * time.Second),
		ConnMaxIdleTime: durationpb.New(5 * time.Minute),
		ConnMaxLifetime: durationpb.New(6 * time.Minute),
	})
	if err != nil {
		t.Fatalf("newRedisOptions() error = %v", err)
	}
	if opts.Addr != "127.0.0.1:6379" || opts.Username != "user" || opts.Password != "pass" || opts.DB != 2 {
		t.Fatalf("newRedisOptions() basic = %+v", opts)
	}
	if opts.PoolSize != 10 || opts.MinIdleConns != 3 || !opts.PoolFIFO {
		t.Fatalf("newRedisOptions() pool = %+v", opts)
	}
	if opts.ReadTimeout != 2*time.Second || opts.WriteTimeout != 3*time.Second || opts.DialTimeout != 4*time.Second {
		t.Fatalf("newRedisOptions() timeout = %+v", opts)
	}
	if opts.ConnMaxIdleTime != 5*time.Minute || opts.ConnMaxLifetime != 6*time.Minute {
		t.Fatalf("newRedisOptions() conn lifetime = %+v", opts)
	}

	// 未配置超时和空闲回收时保留 go-redis 默认语义，不强制关闭空闲回收。
	opts, err = newRedisOptions(&RedisPoolConfig{Addr: "127.0.0.1:6379"})
	if err != nil {
		t.Fatalf("newRedisOptions(default) error = %v", err)
	}
	if opts.ConnMaxIdleTime != 0 || opts.ReadTimeout != 0 || opts.WriteTimeout != 0 || opts.DialTimeout != 0 {
		t.Fatalf("newRedisOptions(default) = %+v", opts)
	}

	// 除 DialTimeout 外的负数超时按 go-redis 语义归一化为 -1 透传以禁用超时。
	negOpts, err := newRedisOptions(&RedisPoolConfig{
		Addr:            "127.0.0.1:6379",
		ReadTimeout:     durationpb.New(-time.Second),
		WriteTimeout:    durationpb.New(-time.Nanosecond),
		ConnMaxIdleTime: durationpb.New(-3 * time.Second),
		ConnMaxLifetime: durationpb.New(-4 * time.Second),
	})
	if err != nil {
		t.Fatalf("newRedisOptions(negative) error = %v", err)
	}
	if negOpts.ReadTimeout != -1 || negOpts.WriteTimeout != -1 || negOpts.DialTimeout != 0 ||
		negOpts.ConnMaxIdleTime != -1 || negOpts.ConnMaxLifetime != -1 {
		t.Fatalf("newRedisOptions(negative) = %+v", negOpts)
	}
	// DialTimeout 负数会导致立即拨号超时，必须拒绝而不是按禁用语义透传。
	for _, d := range []*durationpb.Duration{
		{Seconds: -1},
		{Seconds: 0, Nanos: -1},
		durationpb.New(-time.Second),
		durationpb.New(-time.Nanosecond),
	} {
		if _, err := newRedisOptions(&RedisPoolConfig{
			Addr:        "127.0.0.1:6379",
			DialTimeout: d,
		}); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("newRedisOptions(negative dial timeout %v) error = %v, want ErrInvalidTimeout", d.AsDuration(), err)
		}
	}
	// 负数转换溢出（绝对值超出 time.Duration 范围）仍返回 ErrInvalidTimeout。
	if _, err := newRedisOptions(&RedisPoolConfig{
		Addr:        "127.0.0.1:6379",
		ReadTimeout: &durationpb.Duration{Seconds: -9_223_372_037},
	}); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("newRedisOptions(negative overflow) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := newRedisOptions(&RedisPoolConfig{Addr: "   "}); !errors.Is(err, ErrEmptyAddr) {
		t.Fatalf("newRedisOptions(blank addr) error = %v, want ErrEmptyAddr", err)
	}
	// Addr 会去除首尾空白后再写入底层 options。
	trimmed, err := newRedisOptions(&RedisPoolConfig{Addr: " \t127.0.0.1:6379\n"})
	if err != nil {
		t.Fatalf("newRedisOptions(trimmed addr) error = %v", err)
	}
	if trimmed.Addr != "127.0.0.1:6379" {
		t.Fatalf("newRedisOptions(trimmed addr).Addr = %q, want 127.0.0.1:6379", trimmed.Addr)
	}
}

func TestNewRedisOptionsEffectiveValues(t *testing.T) {
	opts, err := newRedisOptions(&RedisPoolConfig{
		Addr:            " 127.0.0.1:6379 ",
		ReadTimeout:     durationpb.New(-time.Second),
		WriteTimeout:    durationpb.New(-time.Second),
		DialTimeout:     durationpb.New(4 * time.Second),
		ConnMaxIdleTime: durationpb.New(-time.Second),
		ConnMaxLifetime: durationpb.New(-time.Second),
	})
	if err != nil {
		t.Fatalf("newRedisOptions() error = %v", err)
	}
	client := goredis.NewClient(opts)
	defer func() { _ = client.Close() }()
	got := client.Options()
	if got.Addr != "127.0.0.1:6379" || got.DialTimeout != 4*time.Second {
		t.Fatalf("effective addr/dial timeout = %q, %v", got.Addr, got.DialTimeout)
	}
	if got.ReadTimeout != 0 || got.WriteTimeout != 0 {
		t.Fatalf("effective read/write timeout = %v, %v; want disabled", got.ReadTimeout, got.WriteTimeout)
	}
	if got.ConnMaxIdleTime != -1 || got.ConnMaxLifetime != -1 {
		t.Fatalf("effective conn idle/lifetime = %v, %v; want -1", got.ConnMaxIdleTime, got.ConnMaxLifetime)
	}
}

func TestReexportedCommonErrors(t *testing.T) {
	if !errors.Is(ErrNilConfig, dberr.ErrNilConfig) {
		t.Fatal("ErrNilConfig must be the same as dberr.ErrNilConfig")
	}
	if !errors.Is(ErrNilContext, dberr.ErrNilContext) {
		t.Fatal("ErrNilContext must be the same as dberr.ErrNilContext")
	}
	if !errors.Is(ErrInvalidTimeout, dberr.ErrInvalidTimeout) {
		t.Fatal("ErrInvalidTimeout must be the same as dberr.ErrInvalidTimeout")
	}
	if !errors.Is(ErrInvalidPoolConfig, dberr.ErrInvalidPoolConfig) {
		t.Fatal("ErrInvalidPoolConfig must be the same as dberr.ErrInvalidPoolConfig")
	}
	// 模块特有错误保持独立。
	if errors.Is(ErrNilRedisClient, dberr.ErrNilConfig) || errors.Is(ErrNilRedisClient, dberr.ErrNilDB) {
		t.Fatal("ErrNilRedisClient must remain a module-specific error")
	}
	// ErrInvalidCount 是有意保留的模块本地 sentinel（与 dberr 同名错误不同变量身份）。
	if errors.Is(ErrInvalidCount, dberr.ErrInvalidCount) || ErrInvalidCount.Error() != dberr.ErrInvalidCount.Error() {
		t.Fatal("ErrInvalidCount must remain a module-local sentinel with distinct identity")
	}
}

var errFakeClose = errors.New("close failed")

type errCloseConn struct {
	reads int
}

func (c *errCloseConn) Read(p []byte) (int, error) {
	c.reads++
	switch c.reads {
	case 1:
		return copy(p, "-ERR unknown command\r\n"), nil
	case 2, 3:
		return copy(p, "+OK\r\n"), nil
	case 4:
		return copy(p, "+PONG\r\n"), nil
	default:
		return 0, io.EOF
	}
}
func (c *errCloseConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *errCloseConn) Close() error                { return errFakeClose }
func (c *errCloseConn) LocalAddr() net.Addr         { return fakeAddr{} }
func (c *errCloseConn) RemoteAddr() net.Addr        { return fakeAddr{} }
func (c *errCloseConn) SetDeadline(time.Time) error { return nil }
func (c *errCloseConn) SetReadDeadline(time.Time) error {
	return nil
}
func (c *errCloseConn) SetWriteDeadline(time.Time) error {
	return nil
}

type fakeAddr struct{}

func (fakeAddr) Network() string { return "tcp" }
func (fakeAddr) String() string  { return "fake" }

func TestCloseReturnsClientError(t *testing.T) {
	pool := &RedisPool{Clients: goredis.NewClient(&goredis.Options{
		Addr: "127.0.0.1:6379",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return &errCloseConn{}, nil
		},
		MaxRetries: -1,
	})}
	ctx := context.Background()
	if _, err := pool.Ping(&ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := pool.Close(); !errors.Is(err, errFakeClose) {
		t.Fatalf("Close() error = %v, want close failed", err)
	}
	// 首次 Close 的错误会被缓存，后续 Close 返回一致结果。
	if err := pool.Close(); !errors.Is(err, errFakeClose) {
		t.Fatalf("second Close() error = %v, want cached close failed", err)
	}
	if _, err := pool.Ping(&ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Ping() after close error = %v, want goredis.ErrClosed", err)
	}
}

type gateCloseConn struct {
	*errCloseConn
	start   chan struct{}
	release chan struct{}
	once    sync.Once

	mu    sync.Mutex
	calls int
}

func (c *gateCloseConn) Close() error {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	c.once.Do(func() { close(c.start) })
	<-c.release
	return errFakeClose
}

func (c *gateCloseConn) closeCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestCloseConcurrentWaitsAndCachesError(t *testing.T) {
	conn := &gateCloseConn{
		errCloseConn: &errCloseConn{},
		start:        make(chan struct{}),
		release:      make(chan struct{}),
	}
	pool := &RedisPool{Clients: goredis.NewClient(&goredis.Options{
		Addr: "127.0.0.1:6379",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return conn, nil
		},
		MaxRetries: -1,
	})}
	ctx := context.Background()
	if _, err := pool.Ping(&ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}

	firstDone := make(chan error, 1)
	go func() { firstDone <- pool.Close() }()
	<-conn.start

	// 首次 Close 仍在执行时，第二次 Close 应等待首次关闭完成。
	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondStarted)
		secondDone <- pool.Close()
	}()
	<-secondStarted
	runtime.Gosched()
	// 使用非阻塞 channel 检查（不依赖固定 sleep）确认第二次 Close 尚未返回。
	select {
	case err := <-secondDone:
		t.Fatalf("concurrent Close returned before first Close finished: %v", err)
	default:
	}
	close(conn.release)

	if err := <-firstDone; !errors.Is(err, errFakeClose) {
		t.Fatalf("first Close() error = %v, want close failed", err)
	}
	if err := <-secondDone; !errors.Is(err, errFakeClose) {
		t.Fatalf("second Close() error = %v, want cached close failed", err)
	}
	if calls := conn.closeCalls(); calls != 1 {
		t.Fatalf("underlying Close calls = %d, want 1", calls)
	}

	// 后续并发 Close 均返回缓存结果。
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- pool.Close()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, errFakeClose) {
			t.Fatalf("concurrent Close() error = %v, want cached close failed", err)
		}
	}
	if _, err := pool.Ping(&ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Ping() after close error = %v, want goredis.ErrClosed", err)
	}
}
func TestNegativeTimeoutFieldMatrix(t *testing.T) {
	type fieldCase struct {
		name string
		set  func(*RedisPoolConfig, *durationpb.Duration)
		want func(*goredis.Options) time.Duration
	}
	fields := []fieldCase{
		{
			name: "read",
			set:  func(c *RedisPoolConfig, d *durationpb.Duration) { c.ReadTimeout = d },
			want: func(o *goredis.Options) time.Duration { return o.ReadTimeout },
		},
		{
			name: "write",
			set:  func(c *RedisPoolConfig, d *durationpb.Duration) { c.WriteTimeout = d },
			want: func(o *goredis.Options) time.Duration { return o.WriteTimeout },
		},
		{
			name: "idle",
			set:  func(c *RedisPoolConfig, d *durationpb.Duration) { c.ConnMaxIdleTime = d },
			want: func(o *goredis.Options) time.Duration { return o.ConnMaxIdleTime },
		},
		{
			name: "lifetime",
			set:  func(c *RedisPoolConfig, d *durationpb.Duration) { c.ConnMaxLifetime = d },
			want: func(o *goredis.Options) time.Duration { return o.ConnMaxLifetime },
		},
	}
	negatives := []*durationpb.Duration{
		durationpb.New(-time.Second),
		durationpb.New(-time.Nanosecond),
		{Seconds: -1},
		{Seconds: 0, Nanos: -1},
		{Seconds: -2, Nanos: -5},
	}
	for _, f := range fields {
		for i, negative := range negatives {
			cfg := &RedisPoolConfig{
				Addr:            "127.0.0.1:6379",
				ReadTimeout:     durationpb.New(2 * time.Second),
				WriteTimeout:    durationpb.New(3 * time.Second),
				ConnMaxIdleTime: durationpb.New(4 * time.Second),
				ConnMaxLifetime: durationpb.New(5 * time.Second),
			}
			f.set(cfg, negative)
			opts, err := newRedisOptions(cfg)
			if err != nil {
				t.Fatalf("field %s negative case %d: unexpected error %v", f.name, i, err)
			}
			if got := f.want(opts); got != -1 {
				t.Fatalf("field %s negative case %d = %v, want -1", f.name, i, got)
			}
			// 仅目标字段归一化为 -1，其它字段保持各自配置值，互不影响。
			if f.name != "read" && opts.ReadTimeout != 2*time.Second {
				t.Fatalf("field %s leaked into read timeout: %v", f.name, opts.ReadTimeout)
			}
			if f.name != "write" && opts.WriteTimeout != 3*time.Second {
				t.Fatalf("field %s leaked into write timeout: %v", f.name, opts.WriteTimeout)
			}
			if f.name != "idle" && opts.ConnMaxIdleTime != 4*time.Second {
				t.Fatalf("field %s leaked into idle timeout: %v", f.name, opts.ConnMaxIdleTime)
			}
			if f.name != "lifetime" && opts.ConnMaxLifetime != 5*time.Second {
				t.Fatalf("field %s leaked into lifetime: %v", f.name, opts.ConnMaxLifetime)
			}
			if opts.DialTimeout != 0 {
				t.Fatalf("field %s leaked into dial timeout: %v", f.name, opts.DialTimeout)
			}
		}
	}

	overflows := []*durationpb.Duration{
		{Seconds: math.MaxInt64},
		{Seconds: 9_223_372_036, Nanos: 854_775_808},
		{Seconds: -9_223_372_037},
		{Seconds: -9_223_372_036, Nanos: -854_775_808},
	}
	for _, f := range fields {
		for i, overflow := range overflows {
			cfg := &RedisPoolConfig{Addr: "127.0.0.1:6379"}
			f.set(cfg, overflow)
			_, err := newRedisOptions(cfg)
			if !errors.Is(err, ErrInvalidTimeout) {
				t.Fatalf("field %s overflow case %d error = %v, want ErrInvalidTimeout", f.name, i, err)
			}
			if errors.Is(err, ErrInvalidPoolConfig) {
				t.Fatalf("field %s overflow case %d error = %v, must not match ErrInvalidPoolConfig", f.name, i, err)
			}
		}
	}

	dialNegatives := []*durationpb.Duration{
		{Seconds: -1},
		{Seconds: 0, Nanos: -1},
		durationpb.New(-time.Second),
		durationpb.New(-time.Nanosecond),
	}
	for i, dial := range dialNegatives {
		for _, mode := range []string{"newRedisOptions", "NewRedisPoolWithError"} {
			cfg := &RedisPoolConfig{
				Addr:        "127.0.0.1:6379",
				DialTimeout: dial,
			}
			var err error
			if mode == "newRedisOptions" {
				_, err = newRedisOptions(cfg)
			} else {
				_, err = NewRedisPoolWithError(cfg)
			}
			if !errors.Is(err, ErrInvalidTimeout) {
				t.Fatalf("%s dial negative case %d error = %v, want ErrInvalidTimeout", mode, i, err)
			}
			if errors.Is(err, ErrInvalidPoolConfig) {
				t.Fatalf("%s dial negative case %d error = %v, must not match ErrInvalidPoolConfig", mode, i, err)
			}
		}
	}
}

func TestCloseTreatsRedisErrClosedAsSuccessWithoutCaching(t *testing.T) {
	client := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:0"})
	if err := client.Close(); err != nil {
		t.Fatalf("first underlying client.Close() error = %v", err)
	}
	pool := &RedisPool{Clients: client}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close() with underlying goredis.ErrClosed = %v, want nil", err)
	}
	if pool.closeErr != nil {
		t.Fatalf("Close() cached error = %v, want nil", pool.closeErr)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("second Close() = %v, want nil", err)
	}
	if pool.closeErr != nil {
		t.Fatalf("second Close() cached error = %v, want nil", pool.closeErr)
	}
	ctx := context.Background()
	if _, err := pool.Ping(&ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Ping() after close error = %v, want goredis.ErrClosed", err)
	}
}
