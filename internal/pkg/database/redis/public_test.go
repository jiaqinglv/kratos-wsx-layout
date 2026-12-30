package redis_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	dbpls "kratos-wsx-layout/internal/pkg/database/redis"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/durationpb"
)

// fakeRedisServer 提供最小化的 RESP 协议响应，避免单元测试依赖真实 Redis 服务。
type fakeRedisServer struct {
	ln   net.Listener
	wg   sync.WaitGroup
	once sync.Once
	done chan struct{}

	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	commands [][]string
	replies  map[string]string
	delays   map[string]time.Duration
}

func startFakeRedisServer(t *testing.T) (*fakeRedisServer, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error = %v", err)
	}
	srv := &fakeRedisServer{
		ln:      ln,
		done:    make(chan struct{}),
		conns:   make(map[net.Conn]struct{}),
		replies: make(map[string]string),
		delays:  make(map[string]time.Duration),
	}
	srv.wg.Add(1)
	go func() {
		defer srv.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conns[conn] = struct{}{}
			srv.mu.Unlock()
			srv.wg.Add(1)
			go func() {
				defer srv.wg.Done()
				srv.handleConn(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		srv.once.Do(func() {
			close(srv.done)
			_ = ln.Close()
			srv.mu.Lock()
			for conn := range srv.conns {
				_ = conn.Close()
			}
			srv.mu.Unlock()
		})
		srv.wg.Wait()
	})
	return srv, ln.Addr().String()
}

func (srv *fakeRedisServer) setDelay(command string, delay time.Duration) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	key := strings.ToUpper(command)
	if delay <= 0 {
		delete(srv.delays, key)
		return
	}
	srv.delays[key] = delay
}

func (srv *fakeRedisServer) delayFor(command string) time.Duration {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.delays[strings.ToUpper(command)]
}

func (srv *fakeRedisServer) setReply(command, reply string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if reply == "" {
		delete(srv.replies, strings.ToUpper(command))
		return
	}
	srv.replies[strings.ToUpper(command)] = reply
}

func (srv *fakeRedisServer) waitForCommand(t *testing.T, name string, match func([]string) bool) [][]string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		cmds := findCommands(srv.recordedCommands(), name, match)
		if len(cmds) > 0 {
			return cmds
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s command; recorded=%v", name, srv.recordedCommands())
		}
		time.Sleep(time.Millisecond)
	}
}

func (srv *fakeRedisServer) recordedCommands() [][]string {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	out := make([][]string, len(srv.commands))
	for i, args := range srv.commands {
		out[i] = append([]string(nil), args...)
	}
	return out
}

func (srv *fakeRedisServer) handleConn(conn net.Conn) {
	defer func() {
		srv.mu.Lock()
		delete(srv.conns, conn)
		srv.mu.Unlock()
		_ = conn.Close()
	}()
	r := bufio.NewReader(conn)
	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		srv.mu.Lock()
		srv.commands = append(srv.commands, append([]string(nil), args...))
		srv.mu.Unlock()
		if delay := srv.delayFor(args[0]); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-srv.done:
				timer.Stop()
				return
			}
		}
		if _, err := io.WriteString(conn, srv.reply(args)); err != nil {
			return
		}
	}
}

func (srv *fakeRedisServer) reply(args []string) string {
	srv.mu.Lock()
	override, ok := srv.replies[strings.ToUpper(args[0])]
	srv.mu.Unlock()
	if ok {
		return override
	}
	return fakeRedisReply(args)
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid array length: %q", line)
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		header = strings.TrimRight(header, "\r\n")
		if !strings.HasPrefix(header, "$") {
			return nil, fmt.Errorf("invalid bulk header: %q", header)
		}
		size, err := strconv.Atoi(header[1:])
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid bulk size: %q", header)
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		if buf[size] != '\r' || buf[size+1] != '\n' {
			return nil, fmt.Errorf("invalid bulk terminator: %q", buf[size:])
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func fakeRedisReply(args []string) string {
	cmd := strings.ToUpper(args[0])
	switch cmd {
	case "PING":
		return "+PONG\r\n"
	case "GET":
		if len(args) > 1 && args[1] == "missing" {
			return "$-1\r\n"
		}
		return "$3\r\nbar\r\n"
	case "SET", "CLIENT", "SELECT":
		return "+OK\r\n"
	case "DEL", "HDEL", "HSET", "EXISTS", "EXPIRE", "XACK", "XDEL":
		return ":1\r\n"
	case "TTL":
		return ":100\r\n"
	case "HGET":
		return "$3\r\nval\r\n"
	case "HKEYS":
		return "*1\r\n$5\r\nfield\r\n"
	case "XADD":
		return "$3\r\n1-1\r\n"
	case "XREADGROUP":
		for _, stream := range xreadGroupKeys(args) {
			if stream == "stream-msg" {
				return "*1\r\n*2\r\n$10\r\nstream-msg\r\n*1\r\n*2\r\n$3\r\n1-1\r\n*2\r\n$5\r\nfield\r\n$5\r\nvalue\r\n"
			}
		}
		return "*-1\r\n"
	case "XPENDING":
		if len(args) > 3 {
			return "*1\r\n*4\r\n$3\r\n1-1\r\n$3\r\ncon\r\n:10\r\n:1\r\n"
		}
		return "*4\r\n:1\r\n$3\r\n1-1\r\n$3\r\n1-1\r\n*1\r\n*2\r\n$3\r\ncon\r\n:1\r\n"
	default:
		return "-ERR unknown command\r\n"
	}
}

// xreadGroupKeys 从 XREADGROUP 命令中解析 streams 后的 key 列表（前一半为 key，后一半为 id）。
func xreadGroupKeys(args []string) []string {
	for i, a := range args {
		if strings.EqualFold(a, "streams") && i+1 < len(args) {
			rest := args[i+1:]
			return rest[:len(rest)/2]
		}
	}
	return nil
}

func hasArgFold(args []string, want string) bool {
	for _, a := range args {
		if strings.EqualFold(a, want) {
			return true
		}
	}
	return false
}

func argAfterFold(args []string, key string) (string, bool) {
	for i, a := range args {
		if strings.EqualFold(a, key) && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func lowerArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = strings.ToLower(a)
	}
	return out
}

func findCommands(cmds [][]string, name string, match func(args []string) bool) [][]string {
	var out [][]string
	for _, cmd := range cmds {
		if len(cmd) == 0 || !strings.EqualFold(cmd[0], name) {
			continue
		}
		if match == nil || match(cmd) {
			out = append(out, cmd)
		}
	}
	return out
}

func newTestPool(t *testing.T) (*dbpls.RedisPool, *context.Context) {
	pool, ctx, _ := newTestPoolWithServer(t)
	return pool, ctx
}

func newTestPoolWithServer(t *testing.T) (*dbpls.RedisPool, *context.Context, *fakeRedisServer) {
	t.Helper()
	srv, addr := startFakeRedisServer(t)
	pool := dbpls.NewRedisPool(&dbpls.RedisPoolConfig{
		Addr:         addr,
		PoolSize:     2,
		ReadTimeout:  durationpb.New(time.Second),
		WriteTimeout: durationpb.New(time.Second),
	})
	t.Cleanup(func() {
		if err := pool.Close(); err != nil && !errors.Is(err, goredis.ErrClosed) {
			t.Errorf("Close() error = %v", err)
		}
	})
	ctx := context.Background()
	return pool, &ctx, srv
}

func TestNewRedisPoolNilConfigAndGuards(t *testing.T) {
	if pool, err := dbpls.NewRedisPoolWithError(nil); !errors.Is(err, dbpls.ErrNilConfig) || !errors.Is(err, dberr.ErrNilConfig) || pool != nil {
		t.Fatalf("NewRedisPoolWithError(nil) = %+v, %v; want nil, ErrNilConfig", pool, err)
	}
	pool := dbpls.NewRedisPool(nil)
	if pool.Clients != nil || pool.Client() != nil {
		t.Fatal("NewRedisPool(nil) Clients want nil")
	}
	if !errors.Is(pool.InitErr(), dbpls.ErrNilConfig) || !errors.Is(pool.InitErr(), dberr.ErrNilConfig) {
		t.Fatalf("NewRedisPool(nil) InitErr() = %v, want ErrNilConfig", pool.InitErr())
	}
	ctx := context.Background()
	if _, err := pool.Ping(&ctx); !errors.Is(err, dbpls.ErrNilRedisClient) {
		t.Fatalf("Ping() error = %v, want ErrNilRedisClient", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("nil client Close() error = %v", err)
	}
	// 关闭状态优先于 Clients == nil：空池关闭后统一返回 goredis.ErrClosed。
	if _, err := pool.Ping(&ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("nil client Ping() after close error = %v, want goredis.ErrClosed", err)
	}

	testPool, stdCtx := newTestPool(t)
	if testPool.InitErr() != nil {
		t.Fatalf("successful pool InitErr() = %v, want nil", testPool.InitErr())
	}
	if _, err := testPool.Ping(nil); !errors.Is(err, dbpls.ErrNilContext) || !errors.Is(err, dberr.ErrNilContext) {
		t.Fatalf("Ping(nil ctx) error = %v, want ErrNilContext", err)
	}
	var nilCtx *context.Context
	if _, err := testPool.Ping(nilCtx); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("Ping(nil *ctx) error = %v, want ErrNilContext", err)
	}

	var nilPool *dbpls.RedisPool
	if _, err := nilPool.Get(stdCtx, "key"); !errors.Is(err, dbpls.ErrNilRedisClient) {
		t.Fatalf("nil pool Get() error = %v, want ErrNilRedisClient", err)
	}
	if nilPool.InitErr() != nil {
		t.Fatalf("nil pool InitErr() = %v, want nil", nilPool.InitErr())
	}
	if err := nilPool.Close(); err != nil {
		t.Fatalf("nil pool Close() error = %v", err)
	}
}

func TestNewRedisPoolInvalidConfig(t *testing.T) {
	cases := []struct {
		name            string
		config          *dbpls.RedisPoolConfig
		want            error
		matchPoolConfig bool
	}{
		{name: "negative pool size", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", PoolSize: -1}, want: dbpls.ErrInvalidPoolSize, matchPoolConfig: true},
		{name: "negative db", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", Db: -1}, want: dbpls.ErrInvalidDB, matchPoolConfig: true},
		{name: "negative min idle", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", MinIdleConns: -1}, want: dbpls.ErrInvalidMinIdleConns, matchPoolConfig: true},
		{name: "invalid nanos range", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", ReadTimeout: &durationpb.Duration{Seconds: 1, Nanos: 1_000_000_000}}, want: dbpls.ErrInvalidTimeout},
		{name: "invalid nanos sign", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", WriteTimeout: &durationpb.Duration{Seconds: 1, Nanos: -1}}, want: dbpls.ErrInvalidTimeout},
		{name: "invalid dial timeout", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", DialTimeout: &durationpb.Duration{Seconds: 1, Nanos: 1_000_000_000}}, want: dbpls.ErrInvalidTimeout},
		{name: "negative dial timeout", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", DialTimeout: durationpb.New(-time.Second)}, want: dbpls.ErrInvalidTimeout},
		{name: "negative nanosecond dial timeout", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", DialTimeout: durationpb.New(-time.Nanosecond)}, want: dbpls.ErrInvalidTimeout},
		{name: "invalid idle time", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", ConnMaxIdleTime: &durationpb.Duration{Seconds: 1, Nanos: 1_000_000_000}}, want: dbpls.ErrInvalidTimeout},
		{name: "invalid lifetime", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", ConnMaxLifetime: &durationpb.Duration{Seconds: 1, Nanos: 1_000_000_000}}, want: dbpls.ErrInvalidTimeout},
		{name: "huge seconds", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", ReadTimeout: &durationpb.Duration{Seconds: math.MaxInt64}}, want: dbpls.ErrInvalidTimeout},
		{name: "duration overflows go duration", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", ReadTimeout: &durationpb.Duration{Seconds: 9_223_372_036, Nanos: 854_775_808}}, want: dbpls.ErrInvalidTimeout},
		{name: "negative duration overflows go duration", config: &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0", ReadTimeout: &durationpb.Duration{Seconds: -9_223_372_037}}, want: dbpls.ErrInvalidTimeout},
		{name: "empty addr", config: &dbpls.RedisPoolConfig{}, want: dbpls.ErrEmptyAddr},
		{name: "blank addr", config: &dbpls.RedisPoolConfig{Addr: " \t "}, want: dbpls.ErrEmptyAddr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dbpls.NewRedisPoolWithError(tc.config)
			if !errors.Is(err, tc.want) {
				t.Fatalf("NewRedisPoolWithError() error = %v, want %v", err, tc.want)
			}
			if tc.matchPoolConfig && (!errors.Is(err, dbpls.ErrInvalidPoolConfig) || !errors.Is(err, dberr.ErrInvalidPoolConfig)) {
				t.Fatalf("NewRedisPoolWithError() error = %v, want also match ErrInvalidPoolConfig/dberr.ErrInvalidPoolConfig", err)
			}
			pool := dbpls.NewRedisPool(tc.config)
			if pool == nil || pool.Clients != nil {
				t.Fatalf("NewRedisPool() invalid config should return pool without client, got %+v", pool)
			}
			if !errors.Is(pool.InitErr(), tc.want) {
				t.Fatalf("NewRedisPool() InitErr() = %v, want %v", pool.InitErr(), tc.want)
			}
			if tc.matchPoolConfig && (!errors.Is(pool.InitErr(), dbpls.ErrInvalidPoolConfig) || !errors.Is(pool.InitErr(), dberr.ErrInvalidPoolConfig)) {
				t.Fatalf("NewRedisPool() InitErr() = %v, want also match ErrInvalidPoolConfig/dberr.ErrInvalidPoolConfig", pool.InitErr())
			}
			if pool.Client() != nil || pool.Options() != nil {
				t.Fatalf("invalid pool Client()/Options() want nil, got %v/%v", pool.Client(), pool.Options())
			}
			if err := pool.Close(); err != nil {
				t.Fatalf("invalid pool Close() error = %v", err)
			}
		})
	}
	if !errors.Is(dberr.ErrInvalidTimeout, dbpls.ErrInvalidTimeout) {
		t.Fatal("ErrInvalidTimeout must be shared with internal/dberr")
	}

	pool, err := dbpls.NewRedisPoolWithError(&dbpls.RedisPoolConfig{
		Addr:         "127.0.0.1:0",
		PoolSize:     1,
		MinIdleConns: 1,
		ReadTimeout:  durationpb.New(time.Second),
		DialTimeout:  durationpb.New(time.Second),
	})
	if err != nil || pool == nil || pool.Clients == nil {
		t.Fatalf("NewRedisPoolWithError(valid) = %+v, %v", pool, err)
	}
	_ = pool.Close()

	// nil 与 0 超时保持 go-redis 默认语义，构造成功。
	zeroPool, err := dbpls.NewRedisPoolWithError(&dbpls.RedisPoolConfig{
		Addr:         "127.0.0.1:0",
		ReadTimeout:  durationpb.New(0),
		WriteTimeout: nil,
	})
	if err != nil || zeroPool == nil || zeroPool.Client() == nil {
		t.Fatalf("NewRedisPoolWithError(zero timeout) = %+v, %v", zeroPool, err)
	}
	_ = zeroPool.Close()
}

func TestRedisPoolConfigDeepCopyAndClientAccessor(t *testing.T) {
	cfg := &dbpls.RedisPoolConfig{
		Addr:            "127.0.0.1:6379",
		UserName:        "user",
		PassWord:        "pass",
		Db:              1,
		PoolSize:        2,
		MinIdleConns:    1,
		ReadTimeout:     durationpb.New(time.Second),
		WriteTimeout:    durationpb.New(2 * time.Second),
		DialTimeout:     durationpb.New(3 * time.Second),
		ConnMaxIdleTime: durationpb.New(4 * time.Second),
		ConnMaxLifetime: durationpb.New(5 * time.Second),
	}
	pool, err := dbpls.NewRedisPoolWithError(cfg)
	if err != nil {
		t.Fatalf("NewRedisPoolWithError() error = %v", err)
	}
	defer func() { _ = pool.Close() }()
	if pool.Client() == nil || pool.Client() != pool.Clients {
		t.Fatalf("Client() = %p, Clients = %p", pool.Client(), pool.Clients)
	}
	if pool.Config == cfg {
		t.Fatal("pool.Config must be a deep copy of cfg")
	}
	if pool.Config.ReadTimeout == cfg.ReadTimeout || pool.Config.WriteTimeout == cfg.WriteTimeout ||
		pool.Config.DialTimeout == cfg.DialTimeout || pool.Config.ConnMaxIdleTime == cfg.ConnMaxIdleTime ||
		pool.Config.ConnMaxLifetime == cfg.ConnMaxLifetime {
		t.Fatal("pool.Config duration pointers must be deep copied")
	}
	cfg.Addr = "changed"
	cfg.Db = 9
	cfg.ReadTimeout.Seconds = 99
	if pool.Config.Addr != "127.0.0.1:6379" || pool.Config.Db != 1 || pool.Config.ReadTimeout.AsDuration() != time.Second {
		t.Fatalf("pool.Config changed after source mutation: %+v, timeout=%v", pool.Config, pool.Config.ReadTimeout.AsDuration())
	}

	invalidCfg := &dbpls.RedisPoolConfig{PoolSize: -1, ReadTimeout: durationpb.New(time.Second)}
	invalidPool := dbpls.NewRedisPool(invalidCfg)
	invalidCfg.ReadTimeout.Seconds = 7
	invalidCfg.PoolSize = 3
	if invalidPool.Config == invalidCfg || invalidPool.Config.ReadTimeout.AsDuration() != time.Second || invalidPool.Config.PoolSize != -1 {
		t.Fatalf("invalid pool config was not deep copied: %+v", invalidPool.Config)
	}

	snapshot := pool.Options()
	if snapshot == nil || snapshot.Addr != "127.0.0.1:6379" {
		t.Fatalf("Options() = %+v, want addr 127.0.0.1:6379", snapshot)
	}
	snapshot.Addr = "mutated"
	if got := pool.Options(); got == nil || got.Addr != "127.0.0.1:6379" {
		t.Fatalf("Options() snapshot mutation leaked into pool: %+v", got)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if pool.Client() != nil || pool.Options() != nil {
		t.Fatalf("closed pool Client()/Options() want nil, got %v/%v", pool.Client(), pool.Options())
	}

	var nilPool *dbpls.RedisPool
	if nilPool.Client() != nil {
		t.Fatal("nil pool Client() want nil")
	}
	if nilPool.Options() != nil {
		t.Fatal("nil pool Options() want nil")
	}
}

func TestRedisTimeoutDefaultsAndDisabled(t *testing.T) {
	cases := []struct {
		name string
		cfg  *dbpls.RedisPoolConfig
		// 期望 goredis.NewClient(opts).Options() 中的有效值。
		read, write, dial, maxIdle, maxLifetime, poolTimeout time.Duration
	}{
		{
			name: "nil durations use go-redis defaults",
			cfg:  &dbpls.RedisPoolConfig{Addr: "127.0.0.1:0"},
			read: 5 * time.Second, write: 5 * time.Second, dial: 5 * time.Second,
			maxIdle: 30 * time.Minute, maxLifetime: 0, poolTimeout: 6 * time.Second,
		},
		{
			name: "zero durations use go-redis defaults",
			cfg: &dbpls.RedisPoolConfig{
				Addr:            "127.0.0.1:0",
				ReadTimeout:     durationpb.New(0),
				WriteTimeout:    durationpb.New(0),
				DialTimeout:     durationpb.New(0),
				ConnMaxIdleTime: durationpb.New(0),
				ConnMaxLifetime: durationpb.New(0),
			},
			read: 5 * time.Second, write: 5 * time.Second, dial: 5 * time.Second,
			maxIdle: 30 * time.Minute, maxLifetime: 0, poolTimeout: 6 * time.Second,
		},
		{
			name: "negative durations disable timeouts",
			cfg: &dbpls.RedisPoolConfig{
				Addr:            "127.0.0.1:0",
				ReadTimeout:     durationpb.New(-time.Nanosecond),
				WriteTimeout:    durationpb.New(-time.Second),
				ConnMaxIdleTime: durationpb.New(-time.Second),
				ConnMaxLifetime: durationpb.New(-time.Second),
			},
			read: 0, write: 0, dial: 5 * time.Second, maxIdle: -1, maxLifetime: -1, poolTimeout: 30 * time.Second,
		},
		{
			name: "negative read timeout disables default write timeout",
			cfg: &dbpls.RedisPoolConfig{
				Addr:        "127.0.0.1:0",
				ReadTimeout: durationpb.New(-time.Second),
			},
			read: 0, write: 0, dial: 5 * time.Second,
			maxIdle: 30 * time.Minute, maxLifetime: 0, poolTimeout: 30 * time.Second,
		},
		{
			name: "positive durations pass through",
			cfg: &dbpls.RedisPoolConfig{
				Addr:            "127.0.0.1:0",
				ReadTimeout:     durationpb.New(2 * time.Second),
				WriteTimeout:    durationpb.New(3 * time.Second),
				DialTimeout:     durationpb.New(4 * time.Second),
				ConnMaxIdleTime: durationpb.New(5 * time.Second),
				ConnMaxLifetime: durationpb.New(6 * time.Second),
			},
			read: 2 * time.Second, write: 3 * time.Second, dial: 4 * time.Second,
			maxIdle: 5 * time.Second, maxLifetime: 6 * time.Second, poolTimeout: 3 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := dbpls.NewRedisPoolWithError(tc.cfg)
			if err != nil {
				t.Fatalf("NewRedisPoolWithError() error = %v", err)
			}
			defer func() { _ = pool.Close() }()
			got := pool.Client().Options()
			if got.ReadTimeout != tc.read || got.WriteTimeout != tc.write || got.DialTimeout != tc.dial ||
				got.ConnMaxIdleTime != tc.maxIdle || got.ConnMaxLifetime != tc.maxLifetime || got.PoolTimeout != tc.poolTimeout {
				t.Fatalf("effective options read=%v write=%v dial=%v maxIdle=%v maxLifetime=%v poolTimeout=%v",
					got.ReadTimeout, got.WriteTimeout, got.DialTimeout, got.ConnMaxIdleTime, got.ConnMaxLifetime, got.PoolTimeout)
			}
		})
	}
}

func TestRedisBasicCommands(t *testing.T) {
	pool, ctx := newTestPool(t)

	val, err := pool.Ping(ctx)
	if err != nil || val != "PONG" {
		t.Fatalf("Ping() = %q, %v; want PONG, nil", val, err)
	}

	val, err = pool.Get(ctx, "key")
	if err != nil || val != "bar" {
		t.Fatalf("Get() = %q, %v; want bar, nil", val, err)
	}
	if _, err := pool.Get(ctx, "missing"); !errors.Is(err, goredis.Nil) {
		t.Fatalf("Get(missing) error = %v, want goredis.Nil", err)
	}

	n, err := pool.Del(ctx, "key")
	if err != nil || n != 1 {
		t.Fatalf("Del() = %d, %v; want 1, nil", n, err)
	}
	status, err := pool.Set(ctx, "key", "value", time.Minute)
	if err != nil || status != "OK" {
		t.Fatalf("Set() = %q, %v; want OK, nil", status, err)
	}
	ok, err := pool.Expire(ctx, "key", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Expire() = %v, %v; want true, nil", ok, err)
	}
	ttl, err := pool.TTL(ctx, "key")
	if err != nil || ttl != 100*time.Second {
		t.Fatalf("TTL() = %v, %v; want 100s, nil", ttl, err)
	}
	n, err = pool.Exists(ctx, "key", "key2")
	if err != nil || n != 1 {
		t.Fatalf("Exists() = %d, %v; want 1, nil", n, err)
	}

	val, err = pool.HGet(ctx, "hash", "field")
	if err != nil || val != "val" {
		t.Fatalf("HGet() = %q, %v; want val, nil", val, err)
	}
	n, err = pool.HSet(ctx, "hash", "field", "value")
	if err != nil || n != 1 {
		t.Fatalf("HSet() = %d, %v; want 1, nil", n, err)
	}
	n, err = pool.HSet(ctx, "hash", map[string]interface{}{"f2": "v2"})
	if err != nil || n != 1 {
		t.Fatalf("HSet(map) = %d, %v; want 1, nil", n, err)
	}
	n, err = pool.HSet(ctx, "hash", []string{"f3", "v3"})
	if err != nil || n != 1 {
		t.Fatalf("HSet(slice) = %d, %v; want 1, nil", n, err)
	}
	n, err = pool.HSet(ctx, "hash", []interface{}{"f4", "v4"})
	if err != nil || n != 1 {
		t.Fatalf("HSet([]interface{}) = %d, %v; want 1, nil", n, err)
	}
	n, err = pool.HSet(ctx, "hash", map[string]string{"f5": "v5"})
	if err != nil || n != 1 {
		t.Fatalf("HSet(map[string]string) = %d, %v; want 1, nil", n, err)
	}
	n, err = pool.HDel(ctx, "hash", "field")
	if err != nil || n != 1 {
		t.Fatalf("HDel() = %d, %v; want 1, nil", n, err)
	}
	keys, err := pool.HKeys(ctx, "hash")
	if err != nil || len(keys) != 1 || keys[0] != "field" {
		t.Fatalf("HKeys() = %v, %v; want [field], nil", keys, err)
	}
	keys, err = pool.HKeys(ctx, "hash", "ignored")
	if err != nil || len(keys) != 1 || keys[0] != "field" {
		t.Fatalf("HKeys(legacy) = %v, %v; want [field], nil", keys, err)
	}
}

func TestRedisArgumentValidation(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)

	keyCases := []struct {
		name string
		call func() error
		want error
	}{
		{name: "Get", call: func() error { _, err := pool.Get(ctx, ""); return err }, want: dbpls.ErrEmptyKey},
		{name: "Set", call: func() error { _, err := pool.Set(ctx, "", "v", 0); return err }, want: dbpls.ErrEmptyKey},
		{name: "Del", call: func() error { _, err := pool.Del(ctx, ""); return err }, want: dbpls.ErrEmptyKey},
		{name: "Exists empty", call: func() error { _, err := pool.Exists(ctx); return err }, want: dbpls.ErrEmptyKey},
		{name: "Exists blank key", call: func() error { _, err := pool.Exists(ctx, "k", ""); return err }, want: dbpls.ErrEmptyKey},
		{name: "Expire", call: func() error { _, err := pool.Expire(ctx, "", time.Second); return err }, want: dbpls.ErrEmptyKey},
		{name: "TTL", call: func() error { _, err := pool.TTL(ctx, ""); return err }, want: dbpls.ErrEmptyKey},
		{name: "HGet empty key", call: func() error { _, err := pool.HGet(ctx, "", "f"); return err }, want: dbpls.ErrEmptyKey},
		{name: "HGet empty field", call: func() error { _, err := pool.HGet(ctx, "k", ""); return err }, want: dbpls.ErrEmptyField},
		{name: "HSet empty key", call: func() error { _, err := pool.HSet(ctx, "", "f", "v"); return err }, want: dbpls.ErrEmptyKey},
		{name: "HSet empty values", call: func() error { _, err := pool.HSet(ctx, "k"); return err }, want: dbpls.ErrEmptyValues},
		{name: "HSet odd values", call: func() error { _, err := pool.HSet(ctx, "k", "f"); return err }, want: dbpls.ErrInvalidValues},
		{name: "HSet empty field", call: func() error { _, err := pool.HSet(ctx, "k", "", "v"); return err }, want: dbpls.ErrEmptyField},
		{name: "HSet non-string field", call: func() error { _, err := pool.HSet(ctx, "k", 123, "v"); return err }, want: dbpls.ErrInvalidValues},
		{name: "HDel empty key", call: func() error { _, err := pool.HDel(ctx, "", "f"); return err }, want: dbpls.ErrEmptyKey},
		{name: "HDel empty field", call: func() error { _, err := pool.HDel(ctx, "k", ""); return err }, want: dbpls.ErrEmptyField},
		{name: "HKeys two args", call: func() error { _, err := pool.HKeys(ctx, ""); return err }, want: dbpls.ErrEmptyKey},
		{name: "HKeys legacy three args", call: func() error { _, err := pool.HKeys(ctx, "", ""); return err }, want: dbpls.ErrEmptyKey},
		{name: "HKeys too many args", call: func() error { _, err := pool.HKeys(ctx, "k", "f", "extra"); return err }, want: dbpls.ErrInvalidArgs},
		{name: "XAdd empty id", call: func() error {
			values := []string{"f", "v"}
			_, err := pool.XAdd(ctx, "s", "", &values)
			return err
		}, want: dbpls.ErrEmptyID},
		{name: "Set negative expiration", call: func() error { _, err := pool.Set(ctx, "k", "v", -time.Second); return err }, want: dbpls.ErrInvalidExpiration},
		{name: "Expire negative expiration", call: func() error { _, err := pool.Expire(ctx, "k", -time.Second); return err }, want: dbpls.ErrInvalidExpiration},
		{name: "Expire zero expiration", call: func() error { _, err := pool.Expire(ctx, "k", 0); return err }, want: dbpls.ErrInvalidExpiration},
		{name: "XAck empty stream", call: func() error { _, err := pool.XAck(ctx, "", "g", "1-1"); return err }, want: dbpls.ErrEmptyStream},
		{name: "XAck empty group", call: func() error { _, err := pool.XAck(ctx, "s", "", "1-1"); return err }, want: dbpls.ErrEmptyGroup},
		{name: "XAck empty ids", call: func() error { _, err := pool.XAck(ctx, "s", "g"); return err }, want: dbpls.ErrEmptyIDs},
		{name: "XAck blank id", call: func() error { _, err := pool.XAck(ctx, "s", "g", ""); return err }, want: dbpls.ErrInvalidIDs},
		{name: "XDel empty stream", call: func() error { _, err := pool.XDel(ctx, ""); return err }, want: dbpls.ErrEmptyStream},
		{name: "XDel empty ids", call: func() error { _, err := pool.XDel(ctx, "s"); return err }, want: dbpls.ErrEmptyIDs},
		{name: "XDel blank id", call: func() error { _, err := pool.XDel(ctx, "s", ""); return err }, want: dbpls.ErrInvalidIDs},
	}
	for _, tc := range keyCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	if cmds := srv.recordedCommands(); len(cmds) != 0 {
		t.Fatalf("validation errors should not send commands, got %v", cmds)
	}
}

func TestRedisNilPoolAllMethods(t *testing.T) {
	var pool *dbpls.RedisPool
	ctx := context.Background()
	stream := "s"
	group := "g"
	streams := []string{"s", ">"}
	values := []string{"f", "v"}
	checks := []struct {
		name string
		err  error
	}{
		{name: "Ping", err: errFrom(func() error { _, err := pool.Ping(&ctx); return err })},
		{name: "Get", err: errFrom(func() error { _, err := pool.Get(&ctx, "k"); return err })},
		{name: "Set", err: errFrom(func() error { _, err := pool.Set(&ctx, "k", "v", 0); return err })},
		{name: "Del", err: errFrom(func() error { _, err := pool.Del(&ctx, "k"); return err })},
		{name: "Exists", err: errFrom(func() error { _, err := pool.Exists(&ctx, "k"); return err })},
		{name: "Expire", err: errFrom(func() error { _, err := pool.Expire(&ctx, "k", time.Second); return err })},
		{name: "TTL", err: errFrom(func() error { _, err := pool.TTL(&ctx, "k"); return err })},
		{name: "HGet", err: errFrom(func() error { _, err := pool.HGet(&ctx, "k", "f"); return err })},
		{name: "HSet", err: errFrom(func() error { _, err := pool.HSet(&ctx, "k", "f", "v"); return err })},
		{name: "HDel", err: errFrom(func() error { _, err := pool.HDel(&ctx, "k", "f"); return err })},
		{name: "HKeys", err: errFrom(func() error { _, err := pool.HKeys(&ctx, "k", ""); return err })},
		{name: "XAdd", err: errFrom(func() error { _, err := pool.XAdd(&ctx, "s", "*", &values); return err })},
		{name: "XReadGroup", err: errFrom(func() error {
			_, err := pool.XReadGroup(&ctx, "g", "c", &streams, 1, 1, false)
			return err
		})},
		{name: "XPendingGroup", err: errFrom(func() error { _, err := pool.XPendingGroup(&ctx, &stream, &group); return err })},
		{name: "XPendingConsumer", err: errFrom(func() error {
			_, err := pool.XPendingConsumer(&ctx, &goredis.XPendingExtArgs{Stream: "s", Group: "g", Start: "-", End: "+", Count: 1})
			return err
		})},
		{name: "XAck", err: errFrom(func() error { _, err := pool.XAck(&ctx, "s", "g", "1-1"); return err })},
		{name: "XDel", err: errFrom(func() error { _, err := pool.XDel(&ctx, "s", "1-1"); return err })},
	}
	for _, tc := range checks {
		if !errors.Is(tc.err, dbpls.ErrNilRedisClient) {
			t.Fatalf("%s error = %v, want ErrNilRedisClient", tc.name, tc.err)
		}
	}
}

func errFrom(fn func() error) error { return fn() }

func TestRedisStreamCommands(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)

	values := []string{"field", "value"}
	id, err := pool.XAdd(ctx, "stream", "*", &values)
	if err != nil || id != "1-1" {
		t.Fatalf("XAdd() = %q, %v; want 1-1, nil", id, err)
	}
	if _, err := pool.XAdd(ctx, "stream", "*", nil); !errors.Is(err, dbpls.ErrNilValues) {
		t.Fatalf("XAdd(nil values) error = %v, want ErrNilValues", err)
	}
	empty := []string{}
	if _, err := pool.XAdd(ctx, "stream", "*", &empty); !errors.Is(err, dbpls.ErrEmptyValues) {
		t.Fatalf("XAdd(empty values) error = %v, want ErrEmptyValues", err)
	}
	odd := []string{"field"}
	if _, err := pool.XAdd(ctx, "stream", "*", &odd); !errors.Is(err, dbpls.ErrInvalidValues) {
		t.Fatalf("XAdd(odd values) error = %v, want ErrInvalidValues", err)
	}
	emptyField := []string{"", "value"}
	if _, err := pool.XAdd(ctx, "stream", "*", &emptyField); !errors.Is(err, dbpls.ErrEmptyField) {
		t.Fatalf("XAdd(empty field) error = %v, want ErrEmptyField", err)
	}
	emptyLaterField := []string{"field", "value", "", "other"}
	if _, err := pool.XAdd(ctx, "stream", "*", &emptyLaterField); !errors.Is(err, dbpls.ErrEmptyField) {
		t.Fatalf("XAdd(empty later field) error = %v, want ErrEmptyField", err)
	}
	if _, err := pool.XAdd(ctx, "", "*", &values); !errors.Is(err, dbpls.ErrEmptyStream) {
		t.Fatalf("XAdd(empty stream) error = %v, want ErrEmptyStream", err)
	}

	streams := []string{"stream", ">"}
	got, err := pool.XReadGroup(ctx, "group", "consumer", &streams, 10, 1000, false)
	if err != nil || got == nil || len(*got) != 0 {
		t.Fatalf("XReadGroup() = %v, %v; want empty non-nil result, nil", got, err)
	}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", nil, 10, 1000, false); !errors.Is(err, dbpls.ErrNilStreams) {
		t.Fatalf("XReadGroup(nil streams) error = %v, want ErrNilStreams", err)
	}
	if _, err := pool.XReadGroup(ctx, "", "consumer", &streams, 10, 1000, false); !errors.Is(err, dbpls.ErrEmptyGroup) {
		t.Fatalf("XReadGroup(empty group) error = %v, want ErrEmptyGroup", err)
	}
	if _, err := pool.XReadGroup(ctx, "group", "", &streams, 10, 1000, false); !errors.Is(err, dbpls.ErrEmptyConsumer) {
		t.Fatalf("XReadGroup(empty consumer) error = %v, want ErrEmptyConsumer", err)
	}
	badStreams := []string{"stream"}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &badStreams, 10, 1000, false); !errors.Is(err, dbpls.ErrInvalidStreams) {
		t.Fatalf("XReadGroup(odd streams) error = %v, want ErrInvalidStreams", err)
	}
	emptyElemStreams := []string{"stream", ""}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &emptyElemStreams, 10, 1000, false); !errors.Is(err, dbpls.ErrInvalidStreams) {
		t.Fatalf("XReadGroup(empty stream element) error = %v, want ErrInvalidStreams", err)
	}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &streams, -1, 1000, false); !errors.Is(err, dbpls.ErrInvalidCount) {
		t.Fatalf("XReadGroup(negative count) error = %v, want ErrInvalidCount", err)
	}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &streams, 10, -2, false); !errors.Is(err, dbpls.ErrInvalidBlock) {
		t.Fatalf("XReadGroup(block < -1) error = %v, want ErrInvalidBlock", err)
	}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &streams, 10, math.MaxInt64, false); !errors.Is(err, dbpls.ErrInvalidBlock) {
		t.Fatalf("XReadGroup(overflow block) error = %v, want ErrInvalidBlock", err)
	}

	findXReadCmd := func(stream string) []string {
		t.Helper()
		cmds := findCommands(srv.recordedCommands(), "XREADGROUP", func(args []string) bool {
			return slices.Contains(xreadGroupKeys(args), stream)
		})
		if len(cmds) != 1 {
			t.Fatalf("recorded %d XREADGROUP commands for stream %q, want 1", len(cmds), stream)
		}
		return lowerArgs(cmds[0])
	}

	nonBlockStreams := []string{"stream-noblock", ">"}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &nonBlockStreams, 10, -1, false); err != nil {
		t.Fatalf("XReadGroup(non-blocking) error = %v", err)
	}
	nonBlockCmd := findXReadCmd("stream-noblock")
	if hasArgFold(nonBlockCmd, "block") {
		t.Fatalf("non-blocking XREADGROUP command = %v, must not contain BLOCK", nonBlockCmd)
	}
	wantNonBlock := []string{"xreadgroup", "group", "group", "consumer", "count", "10", "streams", "stream-noblock", ">"}
	if !slices.Equal(nonBlockCmd, wantNonBlock) {
		t.Fatalf("non-blocking XREADGROUP command = %v, want %v", nonBlockCmd, wantNonBlock)
	}

	zeroBlockStreams := []string{"stream-zero", ">"}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &zeroBlockStreams, 10, 0, false); err != nil {
		t.Fatalf("XReadGroup(block 0) error = %v", err)
	}
	zeroBlockCmd := findXReadCmd("stream-zero")
	if block, ok := argAfterFold(zeroBlockCmd, "block"); !ok || block != "0" {
		t.Fatalf("block 0 XREADGROUP command = %v, want BLOCK 0", zeroBlockCmd)
	}
	wantZeroBlock := []string{"xreadgroup", "group", "group", "consumer", "count", "10", "block", "0", "streams", "stream-zero", ">"}
	if !slices.Equal(zeroBlockCmd, wantZeroBlock) {
		t.Fatalf("block 0 XREADGROUP command = %v, want %v", zeroBlockCmd, wantZeroBlock)
	}

	multiStreams := []string{"stream-a", "0", "stream-b", ">"}
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &multiStreams, 1, 1000, false); err != nil {
		t.Fatalf("XReadGroup(multi streams) error = %v", err)
	}
	multiCmd := findXReadCmd("stream-a")
	wantMulti := []string{"xreadgroup", "group", "group", "consumer", "count", "1", "block", "1000000", "streams", "stream-a", "stream-b", "0", ">"}
	if !slices.Equal(multiCmd, wantMulti) {
		t.Fatalf("XREADGROUP multi streams command = %v, want %v", multiCmd, wantMulti)
	}

	msgStreams := []string{"stream-msg", ">"}
	got, err = pool.XReadGroup(ctx, "group", "consumer", &msgStreams, 1, 2, true)
	if err != nil || got == nil || len(*got) != 1 || len((*got)[0].Messages) != 1 {
		t.Fatalf("XReadGroup(messages) = %v, %v", got, err)
	}
	if (*got)[0].Messages[0].ID != "1-1" || (*got)[0].Messages[0].Values["field"] != "value" {
		t.Fatalf("XReadGroup(messages) message = %+v", (*got)[0].Messages[0])
	}

	// 校验发送给服务端的命令参数。
	readGroupCmd := findXReadCmd("stream-msg")
	wantReadGroup := []string{"xreadgroup", "group", "group", "consumer", "count", "1", "block", "2000", "noack", "streams", "stream-msg", ">"}
	if !slices.Equal(readGroupCmd, wantReadGroup) {
		t.Fatalf("XREADGROUP command = %v, want %v", readGroupCmd, wantReadGroup)
	}

	if _, err := pool.XPendingGroup(ctx, nil, nil); !errors.Is(err, dbpls.ErrNilStream) {
		t.Fatalf("XPendingGroup(nil stream) error = %v, want ErrNilStream", err)
	}
	stream := "stream"
	if _, err := pool.XPendingGroup(ctx, &stream, nil); !errors.Is(err, dbpls.ErrNilGroup) {
		t.Fatalf("XPendingGroup(nil group) error = %v, want ErrNilGroup", err)
	}
	emptyStr := ""
	if _, err := pool.XPendingGroup(ctx, &emptyStr, &stream); !errors.Is(err, dbpls.ErrEmptyStream) {
		t.Fatalf("XPendingGroup(empty stream) error = %v, want ErrEmptyStream", err)
	}
	if _, err := pool.XPendingGroup(ctx, &stream, &emptyStr); !errors.Is(err, dbpls.ErrEmptyGroup) {
		t.Fatalf("XPendingGroup(empty group) error = %v, want ErrEmptyGroup", err)
	}
	group := "group"
	pending, err := pool.XPendingGroup(ctx, &stream, &group)
	if err != nil || pending == nil || pending.Count != 1 || pending.Consumers["con"] != 1 {
		t.Fatalf("XPendingGroup() = %+v, %v", pending, err)
	}

	if _, err := pool.XPendingConsumer(ctx, nil); !errors.Is(err, dbpls.ErrNilData) {
		t.Fatalf("XPendingConsumer(nil data) error = %v, want ErrNilData", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Group: "group"}); !errors.Is(err, dbpls.ErrEmptyStream) {
		t.Fatalf("XPendingConsumer(empty stream) error = %v, want ErrEmptyStream", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream"}); !errors.Is(err, dbpls.ErrEmptyGroup) {
		t.Fatalf("XPendingConsumer(empty group) error = %v, want ErrEmptyGroup", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group"}); !errors.Is(err, dbpls.ErrEmptyRange) {
		t.Fatalf("XPendingConsumer(empty range) error = %v, want ErrEmptyRange", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-"}); !errors.Is(err, dbpls.ErrEmptyRange) {
		t.Fatalf("XPendingConsumer(empty end) error = %v, want ErrEmptyRange", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-", End: "+", Count: -1}); !errors.Is(err, dbpls.ErrInvalidCount) {
		t.Fatalf("XPendingConsumer(negative count) error = %v, want ErrInvalidCount", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-", End: "+", Count: 10, Idle: -time.Second}); !errors.Is(err, dbpls.ErrInvalidIdle) {
		t.Fatalf("XPendingConsumer(negative idle) error = %v, want ErrInvalidIdle", err)
	}
	pendingExt, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-", End: "+", Count: 10})
	if err != nil || pendingExt == nil || len(*pendingExt) != 1 || (*pendingExt)[0].ID != "1-1" {
		t.Fatalf("XPendingConsumer() = %+v, %v", pendingExt, err)
	}
	pendingCmds := findCommands(srv.recordedCommands(), "XPENDING", func(args []string) bool {
		return len(args) > 3 && args[1] == "stream" && args[2] == "group"
	})
	if len(pendingCmds) != 1 {
		t.Fatalf("recorded %d XPENDING commands, want 1: %v", len(pendingCmds), pendingCmds)
	}
	wantDefaultPending := []string{"xpending", "stream", "group", "-", "+", "10"}
	if got := lowerArgs(pendingCmds[0]); !slices.Equal(got, wantDefaultPending) {
		t.Fatalf("XPENDING default command = %v, want %v", got, wantDefaultPending)
	}
	// Idle 与 Count=0 边界：允许 Idle 正时长和 Count=0，并正确传给服务端。
	idlePending, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{
		Stream: "stream", Group: "group", Start: "-", End: "+", Count: 0, Idle: 1500 * time.Millisecond,
	})
	if err != nil || idlePending == nil || len(*idlePending) != 1 {
		t.Fatalf("XPendingConsumer(idle,count=0) = %+v, %v", idlePending, err)
	}
	pendingCmds = findCommands(srv.recordedCommands(), "XPENDING", func(args []string) bool {
		return len(args) > 3 && args[1] == "stream" && args[2] == "group" && hasArgFold(args, "idle")
	})
	if len(pendingCmds) != 1 {
		t.Fatalf("recorded %d IDLE XPENDING commands, want 1: %v", len(pendingCmds), pendingCmds)
	}
	wantIdlePending := []string{"xpending", "stream", "group", "idle", "1500", "-", "+", "0"}
	if got := lowerArgs(pendingCmds[0]); !slices.Equal(got, wantIdlePending) {
		t.Fatalf("XPENDING idle command = %v, want %v", got, wantIdlePending)
	}

	// 空结果约定返回非 nil 空结构。
	srv.setReply("XPENDING", "*-1\r\n")
	emptyPending, err := pool.XPendingGroup(ctx, &stream, &group)
	if err != nil || emptyPending == nil || emptyPending.Count != 0 || emptyPending.Consumers == nil || len(emptyPending.Consumers) != 0 {
		t.Fatalf("XPendingGroup(nil reply) = %+v, %v", emptyPending, err)
	}
	emptyPendingExt, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-", End: "+", Count: 10})
	if err != nil || emptyPendingExt == nil || len(*emptyPendingExt) != 0 {
		t.Fatalf("XPendingConsumer(nil reply) = %+v, %v", emptyPendingExt, err)
	}
	srv.setReply("XPENDING", "*4\r\n:0\r\n$-1\r\n$-1\r\n*0\r\n")
	emptyPending, err = pool.XPendingGroup(ctx, &stream, &group)
	if err != nil || emptyPending == nil || emptyPending.Count != 0 || emptyPending.Consumers == nil {
		t.Fatalf("XPendingGroup(empty reply) = %+v, %v", emptyPending, err)
	}
	srv.setReply("XPENDING", "*0\r\n")
	emptyPendingExt, err = pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-", End: "+", Count: 10})
	if err != nil || emptyPendingExt == nil || len(*emptyPendingExt) != 0 {
		t.Fatalf("XPendingConsumer(empty array reply) = %+v, %v", emptyPendingExt, err)
	}
	srv.setReply("XPENDING", "")

	acked, err := pool.XAck(ctx, "stream", "group", "1-1")
	if err != nil || acked != 1 {
		t.Fatalf("XAck() = %d, %v; want 1, nil", acked, err)
	}
	deleted, err := pool.XDel(ctx, "stream", "1-1")
	if err != nil || deleted != 1 {
		t.Fatalf("XDel() = %d, %v; want 1, nil", deleted, err)
	}
}

func TestRedisCommandArguments(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)
	if _, err := pool.Set(ctx, "key", "value", time.Minute); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if _, err := pool.Set(ctx, "key0", "value0", 0); err != nil {
		t.Fatalf("Set(expiration 0) error = %v", err)
	}
	if _, err := pool.Expire(ctx, "key", time.Minute); err != nil {
		t.Fatalf("Expire() error = %v", err)
	}
	if _, err := pool.HKeys(ctx, "hash"); err != nil {
		t.Fatalf("HKeys(two args) error = %v", err)
	}
	if _, err := pool.HKeys(ctx, "hash", "ignored"); err != nil {
		t.Fatalf("HKeys(legacy) error = %v", err)
	}
	values := []string{"field", "value"}
	if _, err := pool.XAdd(ctx, "stream", "*", &values); err != nil {
		t.Fatalf("XAdd() error = %v", err)
	}
	if _, err := pool.XAck(ctx, "stream", "group", "1-1", "1-2"); err != nil {
		t.Fatalf("XAck() error = %v", err)
	}
	if _, err := pool.XDel(ctx, "stream", "1-1", "1-2"); err != nil {
		t.Fatalf("XDel() error = %v", err)
	}

	cmds := srv.recordedCommands()
	findOne := func(name string, match func(args []string) bool) []string {
		t.Helper()
		found := findCommands(cmds, name, match)
		if len(found) != 1 {
			t.Fatalf("recorded %d %s commands, want 1: %v", len(found), name, found)
		}
		return lowerArgs(found[0])
	}
	setCmd := findOne("SET", func(args []string) bool { return len(args) > 1 && args[1] == "key" })
	wantSet := []string{"set", "key", "value", "ex", "60"}
	if !slices.Equal(setCmd, wantSet) {
		t.Fatalf("SET command = %v, want %v", setCmd, wantSet)
	}
	setZeroCmd := findOne("SET", func(args []string) bool { return len(args) > 1 && args[1] == "key0" })
	wantSetZero := []string{"set", "key0", "value0"}
	if !slices.Equal(setZeroCmd, wantSetZero) {
		t.Fatalf("SET expiration=0 command = %v, want %v (no EX/PX)", setZeroCmd, wantSetZero)
	}
	expireCmd := findOne("EXPIRE", func(args []string) bool { return len(args) > 1 && args[1] == "key" })
	wantExpire := []string{"expire", "key", "60"}
	if !slices.Equal(expireCmd, wantExpire) {
		t.Fatalf("EXPIRE command = %v, want %v", expireCmd, wantExpire)
	}
	hkeysCmds := findCommands(cmds, "HKEYS", nil)
	if len(hkeysCmds) != 2 {
		t.Fatalf("recorded %d HKEYS commands, want 2: %v", len(hkeysCmds), hkeysCmds)
	}
	for _, cmd := range hkeysCmds {
		wantHKeys := []string{"hkeys", "hash"}
		if got := lowerArgs(cmd); !slices.Equal(got, wantHKeys) {
			t.Fatalf("HKEYS command = %v, want %v (no ignored argument)", got, wantHKeys)
		}
	}
	xaddCmd := findOne("XADD", nil)
	wantXAdd := []string{"xadd", "stream", "*", "field", "value"}
	if !slices.Equal(xaddCmd, wantXAdd) {
		t.Fatalf("XADD command = %v, want %v", xaddCmd, wantXAdd)
	}
	xackCmd := findOne("XACK", nil)
	wantXAck := []string{"xack", "stream", "group", "1-1", "1-2"}
	if !slices.Equal(xackCmd, wantXAck) {
		t.Fatalf("XACK command = %v, want %v", xackCmd, wantXAck)
	}
	xdelCmd := findOne("XDEL", nil)
	wantXDel := []string{"xdel", "stream", "1-1", "1-2"}
	if !slices.Equal(xdelCmd, wantXDel) {
		t.Fatalf("XDEL command = %v, want %v", xdelCmd, wantXDel)
	}
}

func TestRedisErrorsContextAndClose(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)
	valuesStreams := []string{"stream", ">"}
	srv.setReply("GET", "-ERR boom\r\n")
	if _, err := pool.Get(ctx, "key"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Get() error = %v, want boom", err)
	}
	srv.setReply("GET", "")
	srv.setReply("XACK", "-ERR ack failed\r\n")
	if _, err := pool.XAck(ctx, "stream", "group", "1-1"); err == nil || !strings.Contains(err.Error(), "ack failed") {
		t.Fatalf("XAck() error = %v, want ack failed", err)
	}
	srv.setReply("XACK", "")
	srv.setReply("XDEL", "-ERR del failed\r\n")
	if _, err := pool.XDel(ctx, "stream", "1-1"); err == nil || !strings.Contains(err.Error(), "del failed") {
		t.Fatalf("XDel() error = %v, want del failed", err)
	}
	srv.setReply("XDEL", "")
	srv.setReply("XREADGROUP", "-ERR read failed\r\n")
	if _, err := pool.XReadGroup(ctx, "group", "consumer", &valuesStreams, 1, 1, false); err == nil || !strings.Contains(err.Error(), "read failed") {
		t.Fatalf("XReadGroup() error = %v, want read failed", err)
	}
	srv.setReply("XREADGROUP", "")
	srv.setReply("XPENDING", "-ERR pending failed\r\n")
	streamName, groupName := "stream", "group"
	if _, err := pool.XPendingGroup(ctx, &streamName, &groupName); err == nil || !strings.Contains(err.Error(), "pending failed") {
		t.Fatalf("XPendingGroup() error = %v, want pending failed", err)
	}
	if _, err := pool.XPendingConsumer(ctx, &goredis.XPendingExtArgs{Stream: "stream", Group: "group", Start: "-", End: "+", Count: 10}); err == nil || !strings.Contains(err.Error(), "pending failed") {
		t.Fatalf("XPendingConsumer() error = %v, want pending failed", err)
	}
	srv.setReply("XPENDING", "")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pool.Get(&canceled, "key"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(canceled) error = %v, want context.Canceled", err)
	}

	if err := pool.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close() twice error = %v", err)
	}
	if _, err := pool.Ping(ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Ping() after close error = %v, want goredis.ErrClosed", err)
	}
	if _, err := pool.Get(ctx, "key"); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Get() after close error = %v, want goredis.ErrClosed", err)
	}
	if pool.Client() != nil || pool.Options() != nil {
		t.Fatalf("closed pool Client()/Options() want nil, got %v/%v", pool.Client(), pool.Options())
	}
}

func TestXAddCopiesValues(t *testing.T) {
	srv, addr := startFakeRedisServer(t)
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var once sync.Once
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		once.Do(func() { close(dialStarted) })
		<-releaseDial
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	client := goredis.NewClient(&goredis.Options{
		Addr:       addr,
		Dialer:     dialer,
		MaxRetries: -1,
	})
	pool := &dbpls.RedisPool{Clients: client}
	t.Cleanup(func() { _ = pool.Close() })
	ctx := context.Background()

	values := []string{"field", "value"}
	type result struct {
		id  string
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := pool.XAdd(&ctx, "stream", "*", &values)
		done <- result{id: id, err: err}
	}()
	// XAdd 在拨号前应已完成入口快照；拨号阻塞期间修改原切片不应影响发送内容。
	<-dialStarted
	values[0] = "changed-field"
	values[1] = "changed-value"
	close(releaseDial)
	res := <-done
	if res.err != nil || res.id != "1-1" {
		t.Fatalf("XAdd() = %q, %v; want 1-1, nil", res.id, res.err)
	}
	xaddCmds := findCommands(srv.recordedCommands(), "XADD", nil)
	if len(xaddCmds) != 1 {
		t.Fatalf("recorded %d XADD commands, want 1: %v", len(xaddCmds), xaddCmds)
	}
	wantCmd := []string{"xadd", "stream", "*", "field", "value"}
	if got := lowerArgs(xaddCmds[0]); !slices.Equal(got, wantCmd) {
		t.Fatalf("XADD command = %v, want %v", got, wantCmd)
	}
}

func TestRedisDialTimeoutAndAddrNormalization(t *testing.T) {
	srv, addr := startFakeRedisServer(t)
	pool, err := dbpls.NewRedisPoolWithError(&dbpls.RedisPoolConfig{
		Addr:            "  \t" + addr + "\n",
		PoolSize:        1,
		MinIdleConns:    1,
		DialTimeout:     durationpb.New(2 * time.Second),
		ReadTimeout:     durationpb.New(-time.Second),
		WriteTimeout:    durationpb.New(-time.Second),
		ConnMaxIdleTime: durationpb.New(-time.Second),
	})
	if err != nil {
		t.Fatalf("NewRedisPoolWithError() error = %v", err)
	}
	defer func() { _ = pool.Close() }()

	got := pool.Client().Options()
	if got.Addr != addr || got.DialTimeout != 2*time.Second {
		t.Fatalf("effective addr/dial timeout = %q, %v; want %q, 2s", got.Addr, got.DialTimeout, addr)
	}
	if got.ReadTimeout != 0 || got.WriteTimeout != 0 || got.ConnMaxIdleTime != -1 {
		t.Fatalf("effective read/write/idle = %v/%v/%v; want 0/0/-1", got.ReadTimeout, got.WriteTimeout, got.ConnMaxIdleTime)
	}
	snapshot := pool.Options()
	if snapshot == nil || snapshot.Addr != addr || snapshot.DialTimeout != 2*time.Second {
		t.Fatalf("Options() snapshot = %+v, want addr %q and dial timeout 2s", snapshot, addr)
	}
	if snapshot == got {
		t.Fatal("Options() must return a snapshot copy, not the client's internal options pointer")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if val, err := pool.Ping(&ctx); err != nil || val != "PONG" {
		t.Fatalf("Ping() with padded addr and DialTimeout = %q, %v; want PONG, nil", val, err)
	}
	if cmds := findCommands(srv.recordedCommands(), "PING", nil); len(cmds) != 1 {
		t.Fatalf("recorded %d PING commands, want 1", len(cmds))
	}
}

func TestRedisDelayedResponsesAndBlockZeroContextCancel(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)

	// 延迟响应在有效读超时内正常返回。
	srv.setDelay("GET", 30*time.Millisecond)
	if val, err := pool.Get(ctx, "key"); err != nil || val != "bar" {
		t.Fatalf("Get(delayed) = %q, %v; want bar, nil", val, err)
	}
	srv.setDelay("GET", 0)

	// block=0 延迟响应：命令携带 BLOCK 0 并正常收到返回。
	srv.setDelay("XREADGROUP", 30*time.Millisecond)
	blockZeroStreams := []string{"stream-delayed", ">"}
	got, err := pool.XReadGroup(ctx, "group", "consumer", &blockZeroStreams, 1, 0, false)
	if err != nil || got == nil || len(*got) != 0 {
		t.Fatalf("XReadGroup(block 0 delayed) = %v, %v; want empty non-nil, nil", got, err)
	}
	cmds := findCommands(srv.recordedCommands(), "XREADGROUP", func(args []string) bool {
		return slices.Contains(xreadGroupKeys(args), "stream-delayed")
	})
	if len(cmds) != 1 {
		t.Fatalf("recorded %d delayed XREADGROUP commands, want 1", len(cmds))
	}
	wantCmd := []string{"xreadgroup", "group", "group", "consumer", "count", "1", "block", "0", "streams", "stream-delayed", ">"}
	if gotCmd := lowerArgs(cmds[0]); !slices.Equal(gotCmd, wantCmd) {
		t.Fatalf("delayed XREADGROUP command = %v, want %v", gotCmd, wantCmd)
	}

	// 服务端延迟回复期间 context 取消/超时应尽快返回对应错误。
	srv.setDelay("XREADGROUP", 5*time.Second)
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	cancelStreams := []string{"stream-cancel", ">"}
	if _, err := pool.XReadGroup(&timeoutCtx, "group", "consumer", &cancelStreams, 1, 0, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("XReadGroup(canceled while delayed) error = %v, want context.DeadlineExceeded", err)
	}
	srv.setDelay("XREADGROUP", 0)
}

func TestRedisConcurrentCloseAndCommands(t *testing.T) {
	// 正常关闭：并发 Close 均返回 nil，与并发命令无数据竞争。
	pool, ctx, _ := newTestPoolWithServer(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = pool.Ping(ctx)
				_, _ = pool.Get(ctx, "key")
			}
		}()
	}
	closeErrs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closeErrs <- pool.Close()
		}()
	}
	wg.Wait()
	close(closeErrs)
	for err := range closeErrs {
		if err != nil {
			t.Fatalf("concurrent Close() error = %v, want nil", err)
		}
	}
	if _, err := pool.Ping(ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Ping() after concurrent close error = %v, want goredis.ErrClosed", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close() after closed error = %v, want nil", err)
	}
}
func TestRedisPoolConfigDeepCopyAllFields(t *testing.T) {
	cfg := &dbpls.RedisPoolConfig{
		Addr:            " 127.0.0.1:6379 ",
		UserName:        "user",
		PassWord:        "pass",
		Db:              2,
		PoolSize:        4,
		MinIdleConns:    3,
		ReadTimeout:     durationpb.New(1 * time.Second),
		WriteTimeout:    durationpb.New(2 * time.Second),
		DialTimeout:     durationpb.New(3 * time.Second),
		ConnMaxIdleTime: durationpb.New(4 * time.Second),
		ConnMaxLifetime: durationpb.New(5 * time.Second),
	}
	pool, err := dbpls.NewRedisPoolWithError(cfg)
	if err != nil {
		t.Fatalf("NewRedisPoolWithError() error = %v", err)
	}
	defer func() { _ = pool.Close() }()

	// 修改源配置每个标量字段、原 duration 指向内容以及指针本身。
	cfg.Addr = "changed"
	cfg.UserName = "changed-user"
	cfg.PassWord = "changed-pass"
	cfg.Db = 9
	cfg.PoolSize = 99
	cfg.MinIdleConns = 88
	cfg.ReadTimeout.Seconds, cfg.ReadTimeout.Nanos = 11, 1
	cfg.WriteTimeout.Seconds, cfg.WriteTimeout.Nanos = 12, 2
	cfg.DialTimeout.Seconds, cfg.DialTimeout.Nanos = 13, 3
	cfg.ConnMaxIdleTime.Seconds, cfg.ConnMaxIdleTime.Nanos = 14, 4
	cfg.ConnMaxLifetime.Seconds, cfg.ConnMaxLifetime.Nanos = 15, 5
	cfg.ReadTimeout = durationpb.New(101 * time.Second)
	cfg.WriteTimeout = durationpb.New(102 * time.Second)
	cfg.DialTimeout = durationpb.New(103 * time.Second)
	cfg.ConnMaxIdleTime = durationpb.New(104 * time.Second)
	cfg.ConnMaxLifetime = durationpb.New(105 * time.Second)

	if pool.Config == cfg {
		t.Fatal("pool.Config must not alias source config")
	}
	if pool.Config.Addr != " 127.0.0.1:6379 " || pool.Config.UserName != "user" ||
		pool.Config.PassWord != "pass" || pool.Config.Db != 2 ||
		pool.Config.PoolSize != 4 || pool.Config.MinIdleConns != 3 {
		t.Fatalf("pool.Config mutated through source: %+v", pool.Config)
	}
	wantDurations := map[string]time.Duration{
		"read":     1 * time.Second,
		"write":    2 * time.Second,
		"dial":     3 * time.Second,
		"idle":     4 * time.Second,
		"lifetime": 5 * time.Second,
	}
	gotDurations := map[string]time.Duration{
		"read":     pool.Config.ReadTimeout.AsDuration(),
		"write":    pool.Config.WriteTimeout.AsDuration(),
		"dial":     pool.Config.DialTimeout.AsDuration(),
		"idle":     pool.Config.ConnMaxIdleTime.AsDuration(),
		"lifetime": pool.Config.ConnMaxLifetime.AsDuration(),
	}
	for name, want := range wantDurations {
		if gotDurations[name] != want {
			t.Fatalf("pool.Config %s timeout = %v, want %v", name, gotDurations[name], want)
		}
	}

	opts := pool.Options()
	if opts == nil {
		t.Fatal("Options() = nil")
	}
	if opts.Addr != "127.0.0.1:6379" || opts.Username != "user" || opts.Password != "pass" ||
		opts.DB != 2 || opts.PoolSize != 4 || opts.MinIdleConns != 3 {
		t.Fatalf("Options() mutated through source: %+v", opts)
	}
	if opts.ReadTimeout != 1*time.Second || opts.WriteTimeout != 2*time.Second ||
		opts.DialTimeout != 3*time.Second || opts.ConnMaxIdleTime != 4*time.Second ||
		opts.ConnMaxLifetime != 5*time.Second {
		t.Fatalf("Options() durations mutated through source: read=%v write=%v dial=%v idle=%v lifetime=%v",
			opts.ReadTimeout, opts.WriteTimeout, opts.DialTimeout, opts.ConnMaxIdleTime, opts.ConnMaxLifetime)
	}
}

func TestRedisHSetFormsExactCommandsAndBoundaries(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)

	if n, err := pool.HSet(ctx, "hash", "f0", "v0"); err != nil || n != 1 {
		t.Fatalf("HSet(flat) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", []string{"f1", "v1", "f2", "v2"}); err != nil || n != 1 {
		t.Fatalf("HSet([]string) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", []interface{}{"f3", "v3", "f4", nil}); err != nil || n != 1 {
		t.Fatalf("HSet([]interface{} nil value) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", map[string]interface{}{"f5": "v5"}); err != nil || n != 1 {
		t.Fatalf("HSet(map[string]interface{}) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", map[string]string{"f6": "v6"}); err != nil || n != 1 {
		t.Fatalf("HSet(map[string]string) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", "f7", nil); err != nil || n != 1 {
		t.Fatalf("HSet(flat nil value) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", map[string]interface{}{"f8": nil}); err != nil || n != 1 {
		t.Fatalf("HSet(map nil value) = %d, %v; want 1, nil", n, err)
	}
	if n, err := pool.HSet(ctx, "hash", map[string]interface{}{"f9": "v9", "f10": "v10"}); err != nil || n != 1 {
		t.Fatalf("HSet(map multi) = %d, %v; want 1, nil", n, err)
	}

	cmds := findCommands(srv.recordedCommands(), "HSET", nil)
	if len(cmds) != 8 {
		t.Fatalf("recorded %d HSET commands, want 8: %v", len(cmds), cmds)
	}
	wantCommands := [][]string{
		{"hset", "hash", "f0", "v0"},
		{"hset", "hash", "f1", "v1", "f2", "v2"},
		{"hset", "hash", "f3", "v3", "f4", ""},
		{"hset", "hash", "f5", "v5"},
		{"hset", "hash", "f6", "v6"},
		{"hset", "hash", "f7", ""},
		{"hset", "hash", "f8", ""},
	}
	for i, want := range wantCommands {
		if got := lowerArgs(cmds[i]); !slices.Equal(got, want) {
			t.Fatalf("HSET command %d = %v, want %v", i, got, want)
		}
	}
	multi := lowerArgs(cmds[7])
	if len(multi) != 6 || multi[0] != "hset" || multi[1] != "hash" {
		t.Fatalf("multi-map HSET command = %v", multi)
	}
	pairs := map[string]string{multi[2]: multi[3], multi[4]: multi[5]}
	if len(pairs) != 2 || pairs["f9"] != "v9" || pairs["f10"] != "v10" {
		t.Fatalf("multi-map HSET pairs = %v, want f9=v9 f10=v10", pairs)
	}

	before := len(findCommands(srv.recordedCommands(), "HSET", nil))
	emptyCases := []struct {
		name string
		call func() error
	}{
		{"no values", func() error { _, err := pool.HSet(ctx, "hash"); return err }},
		{"empty []string", func() error {
			_, err := pool.HSet(ctx, "hash", []string{})
			return err
		}},
		{"nil []string", func() error {
			var values []string
			_, err := pool.HSet(ctx, "hash", values)
			return err
		}},
		{"empty []interface{}", func() error {
			_, err := pool.HSet(ctx, "hash", []interface{}{})
			return err
		}},
		{"nil []interface{}", func() error {
			var values []interface{}
			_, err := pool.HSet(ctx, "hash", values)
			return err
		}},
		{"empty map[string]interface{}", func() error {
			_, err := pool.HSet(ctx, "hash", map[string]interface{}{})
			return err
		}},
		{"nil map[string]interface{}", func() error {
			var values map[string]interface{}
			_, err := pool.HSet(ctx, "hash", values)
			return err
		}},
		{"empty map[string]string", func() error {
			_, err := pool.HSet(ctx, "hash", map[string]string{})
			return err
		}},
		{"nil map[string]string", func() error {
			var values map[string]string
			_, err := pool.HSet(ctx, "hash", values)
			return err
		}},
	}
	for _, tc := range emptyCases {
		if err := tc.call(); !errors.Is(err, dbpls.ErrEmptyValues) {
			t.Fatalf("%s error = %v, want ErrEmptyValues", tc.name, err)
		}
	}

	invalidCases := []struct {
		name string
		call func() error
		want error
	}{
		{"odd flat", func() error { _, err := pool.HSet(ctx, "hash", "f"); return err }, dbpls.ErrInvalidValues},
		{"odd []string", func() error {
			_, err := pool.HSet(ctx, "hash", []string{"f"})
			return err
		}, dbpls.ErrInvalidValues},
		{"odd []interface{}", func() error {
			_, err := pool.HSet(ctx, "hash", []interface{}{"f"})
			return err
		}, dbpls.ErrInvalidValues},
		{"non-string flat field", func() error { _, err := pool.HSet(ctx, "hash", 123, "v"); return err }, dbpls.ErrInvalidValues},
		{"nil flat field", func() error { _, err := pool.HSet(ctx, "hash", nil, "v"); return err }, dbpls.ErrInvalidValues},
		{"non-string slice field", func() error {
			_, err := pool.HSet(ctx, "hash", []interface{}{123, "v"})
			return err
		}, dbpls.ErrInvalidValues},
		{"non-string later field", func() error {
			_, err := pool.HSet(ctx, "hash", "f", "v", 456, "w")
			return err
		}, dbpls.ErrInvalidValues},
		{"unsupported map type", func() error {
			_, err := pool.HSet(ctx, "hash", map[string]int{"f": 1})
			return err
		}, dbpls.ErrInvalidValues},
		{"empty flat field", func() error { _, err := pool.HSet(ctx, "hash", "", "v"); return err }, dbpls.ErrEmptyField},
		{"empty []string field", func() error {
			_, err := pool.HSet(ctx, "hash", []string{"", "v"})
			return err
		}, dbpls.ErrEmptyField},
		{"empty []interface{} field", func() error {
			_, err := pool.HSet(ctx, "hash", []interface{}{"", "v"})
			return err
		}, dbpls.ErrEmptyField},
		{"empty map[string]string field", func() error {
			_, err := pool.HSet(ctx, "hash", map[string]string{"": "v"})
			return err
		}, dbpls.ErrEmptyField},
		{"empty map[string]interface{} field", func() error {
			_, err := pool.HSet(ctx, "hash", map[string]interface{}{"": "v"})
			return err
		}, dbpls.ErrEmptyField},
		{"second empty field", func() error {
			_, err := pool.HSet(ctx, "hash", "f", "v", "", "w")
			return err
		}, dbpls.ErrEmptyField},
	}
	for _, tc := range invalidCases {
		if err := tc.call(); !errors.Is(err, tc.want) {
			t.Fatalf("%s error = %v, want %v", tc.name, err, tc.want)
		}
	}
	if after := len(findCommands(srv.recordedCommands(), "HSET", nil)); after != before {
		t.Fatalf("validation failures sent HSET commands: before=%d after=%d", before, after)
	}
}

func TestXReadGroupBlockEdgesAndCancellation(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)

	// count=0 不发送 COUNT；block=1 秒转换为 1000 毫秒。
	countZeroStreams := []string{"stream-count-zero", ">"}
	got, err := pool.XReadGroup(ctx, "g", "c", &countZeroStreams, 0, 1, false)
	if err != nil || got == nil || len(*got) != 0 {
		t.Fatalf("XReadGroup(count=0,block=1) = %v, %v; want empty non-nil, nil", got, err)
	}
	cmds := srv.waitForCommand(t, "XREADGROUP", func(args []string) bool {
		return slices.Contains(xreadGroupKeys(args), "stream-count-zero")
	})
	if len(cmds) != 1 {
		t.Fatalf("recorded %d count=0 XREADGROUP commands, want 1", len(cmds))
	}
	wantCountZero := []string{"xreadgroup", "group", "g", "c", "block", "1000", "streams", "stream-count-zero", ">"}
	if gotCmd := lowerArgs(cmds[0]); !slices.Equal(gotCmd, wantCountZero) {
		t.Fatalf("count=0 block=1 command = %v, want %v", gotCmd, wantCountZero)
	}

	// block 最大合法值为 time.Duration 可表示的整秒上限；+1 必须拒绝且不发命令。
	maxBlock := math.MaxInt64 / int64(time.Second)
	maxStreams := []string{"stream-max-block", ">"}
	if _, err := pool.XReadGroup(ctx, "g", "c", &maxStreams, 1, maxBlock, false); err != nil {
		t.Fatalf("XReadGroup(block=max) error = %v", err)
	}
	cmds = srv.waitForCommand(t, "XREADGROUP", func(args []string) bool {
		return slices.Contains(xreadGroupKeys(args), "stream-max-block")
	})
	wantMax := []string{
		"xreadgroup", "group", "g", "c", "count", "1", "block",
		strconv.FormatInt(maxBlock*1000, 10), "streams", "stream-max-block", ">",
	}
	if gotCmd := lowerArgs(cmds[0]); !slices.Equal(gotCmd, wantMax) {
		t.Fatalf("max block command = %v, want %v", gotCmd, wantMax)
	}
	before := len(findCommands(srv.recordedCommands(), "XREADGROUP", nil))
	overflowStreams := []string{"stream-block-overflow", ">"}
	if _, err := pool.XReadGroup(ctx, "g", "c", &overflowStreams, 1, maxBlock+1, false); !errors.Is(err, dbpls.ErrInvalidBlock) {
		t.Fatalf("XReadGroup(block=max+1) error = %v, want ErrInvalidBlock", err)
	}
	if after := len(findCommands(srv.recordedCommands(), "XREADGROUP", nil)); after != before {
		t.Fatalf("block overflow sent command: before=%d after=%d", before, after)
	}

	// go-redis v9 仅将 ctx deadline 映射为 socket 读超时：纯 cancel 不会中断已阻塞的
	// socket 读，命令仍会在服务端回复后完成；deadline 或 Close 才能打断阻塞读。
	for _, tc := range []struct {
		name  string
		block int64
	}{
		{name: "block0", block: 0},
		{name: "block1", block: 1},
	} {
		t.Run(tc.name+" pure cancel", func(t *testing.T) {
			const delay = 150 * time.Millisecond
			srv.setDelay("XREADGROUP", delay)
			defer srv.setDelay("XREADGROUP", 0)
			cancelCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			streams := []string{"stream-pure-cancel-" + tc.name, ">"}
			done := make(chan error, 1)
			go func() {
				_, err := pool.XReadGroup(&cancelCtx, "g", "c", &streams, 1, tc.block, false)
				done <- err
			}()
			srv.waitForCommand(t, "XREADGROUP", func(args []string) bool {
				return slices.Contains(xreadGroupKeys(args), streams[0])
			})
			cancel()
			start := time.Now()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("XReadGroup(%s pure cancel) error = %v, want nil after delayed reply", tc.name, err)
				}
				if elapsed := time.Since(start); elapsed < delay/2 {
					t.Fatalf("XReadGroup(%s pure cancel) returned after %v; pure cancel must not interrupt blocked socket read", tc.name, elapsed)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("XReadGroup(%s pure cancel) did not return after delayed reply", tc.name)
			}
		})

		t.Run(tc.name+" deadline", func(t *testing.T) {
			srv.setDelay("XREADGROUP", 5*time.Second)
			defer srv.setDelay("XREADGROUP", 0)
			timeoutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			streams := []string{"stream-deadline-" + tc.name, ">"}
			start := time.Now()
			_, err := pool.XReadGroup(&timeoutCtx, "g", "c", &streams, 1, tc.block, false)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("XReadGroup(%s deadline) error = %v, want context.DeadlineExceeded", tc.name, err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("XReadGroup(%s deadline) took %v", tc.name, elapsed)
			}
		})
	}
}

func TestRedisCloseWithBlockedInFlightCommand(t *testing.T) {
	pool, ctx, srv := newTestPoolWithServer(t)
	srv.setDelay("GET", 200*time.Millisecond)

	type getResult struct {
		val string
		err error
	}
	done := make(chan getResult, 1)
	go func() {
		val, err := pool.Get(ctx, "key")
		done <- getResult{val: val, err: err}
	}()
	srv.waitForCommand(t, "GET", nil)

	closeDone := make(chan error, 1)
	go func() { closeDone <- pool.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() with in-flight command error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not return with in-flight command")
	}

	// 关闭不主动取消在途命令，允许其成功完成或返回关闭/连接相关错误。
	select {
	case res := <-done:
		if res.err == nil && res.val != "bar" {
			t.Fatalf("in-flight Get() = %q, nil; want bar or non-nil error", res.val)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Get() did not return after Close()")
	}
	if _, err := pool.Ping(ctx); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("Ping() after close error = %v, want goredis.ErrClosed", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("second Close() error = %v, want nil", err)
	}
}

func TestRedisCloseUnblocksBlockedXReadGroup(t *testing.T) {
	pool, _, srv := newTestPoolWithServer(t)
	srv.setDelay("XREADGROUP", 5*time.Second)
	ctx := context.Background()
	streams := []string{"stream-close-unblock", ">"}
	done := make(chan error, 1)
	go func() {
		_, err := pool.XReadGroup(&ctx, "g", "c", &streams, 1, 0, false)
		done <- err
	}()
	srv.waitForCommand(t, "XREADGROUP", func(args []string) bool {
		return slices.Contains(xreadGroupKeys(args), streams[0])
	})
	closeDone := make(chan error, 1)
	go func() { closeDone <- pool.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() with blocked XReadGroup error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not return with blocked XReadGroup")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("XReadGroup(blocked) want error after Close, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked XReadGroup did not return after Close")
	}
}
