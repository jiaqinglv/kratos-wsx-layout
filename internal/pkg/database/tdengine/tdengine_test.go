package tdengine_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	dbpls "kratos-wsx-layout/internal/pkg/database/tdengine"
)

const fakeTDengineDriverName = "dbpls-tdengine-fake-driver"

var (
	fakeTDengineRegistry sync.Map
	fakeTDengineSeq      atomic.Int64
)

func init() {
	sql.Register(fakeTDengineDriverName, fakeTDengineDriver{})
}

type tdUser struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Age  int    `json:"age"`
}

type fakeQuery struct {
	query       string
	args        []driver.Value
	ctx         context.Context
	hasDeadline bool
}

type fakeResult struct {
	columns  []string
	rows     [][]driver.Value
	queryErr error
	rowErr   error
	waitCtx  bool
	delay    time.Duration
	started  chan struct{}
	block    chan struct{}
}

type fakeBehavior struct {
	mu              sync.Mutex
	pingErr         error
	closeErr        error
	closeCount      int
	rowsClosed      int
	pingCalls       int
	pingHasDeadline bool
	pingWaitCtx     bool
	execWaitCtx     bool
	queryQueue      []fakeResult
	queries         []fakeQuery
	execQueue       []error
	execQueries     []fakeQuery
}

func (b *fakeBehavior) recordedQueries() []fakeQuery {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]fakeQuery(nil), b.queries...)
}

func (b *fakeBehavior) recordedExecQueries() []fakeQuery {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]fakeQuery(nil), b.execQueries...)
}

func (b *fakeBehavior) counts() (closeCount, rowsClosed int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closeCount, b.rowsClosed
}

func (b *fakeBehavior) pingInfo() (calls int, hasDeadline bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pingCalls, b.pingHasDeadline
}

type fakeTDengineDriver struct{}

func (fakeTDengineDriver) Open(name string) (driver.Conn, error) {
	v, ok := fakeTDengineRegistry.Load(name)
	if !ok {
		return nil, fmt.Errorf("unknown fake dsn %q", name)
	}
	return &fakeTDengineConn{b: v.(*fakeBehavior)}, nil
}

type fakeTDengineConn struct {
	b *fakeBehavior
}

func (c *fakeTDengineConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *fakeTDengineConn) Close() error {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	c.b.closeCount++
	return c.b.closeErr
}

func (c *fakeTDengineConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func (c *fakeTDengineConn) Ping(ctx context.Context) error {
	c.b.mu.Lock()
	c.b.pingCalls++
	_, c.b.pingHasDeadline = ctx.Deadline()
	wait := c.b.pingWaitCtx
	err := c.b.pingErr
	c.b.mu.Unlock()
	if wait {
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func namedValues(args []driver.NamedValue) []driver.Value {
	values := make([]driver.Value, len(args))
	for i, arg := range args {
		values[i] = arg.Value
	}
	return values
}

func (c *fakeTDengineConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	_, hasDeadline := ctx.Deadline()
	c.b.mu.Lock()
	c.b.queries = append(c.b.queries, fakeQuery{query: query, args: namedValues(args), ctx: ctx, hasDeadline: hasDeadline})
	if len(args) != 0 {
		c.b.mu.Unlock()
		return nil, fmt.Errorf("fake driver: query must not receive args, got %d", len(args))
	}
	if len(c.b.queryQueue) == 0 {
		c.b.mu.Unlock()
		return nil, errors.New("no fake response")
	}
	res := c.b.queryQueue[0]
	c.b.queryQueue = c.b.queryQueue[1:]
	c.b.mu.Unlock()

	if res.started != nil {
		close(res.started)
	}
	if res.block != nil {
		select {
		case <-res.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if res.waitCtx {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if res.delay > 0 {
		time.Sleep(res.delay)
	}
	if res.queryErr != nil {
		return nil, res.queryErr
	}
	return &fakeTDengineRows{b: c.b, columns: res.columns, rows: res.rows, err: res.rowErr}, nil
}

func (c *fakeTDengineConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	_, hasDeadline := ctx.Deadline()
	c.b.mu.Lock()
	c.b.execQueries = append(c.b.execQueries, fakeQuery{query: query, args: namedValues(args), ctx: ctx, hasDeadline: hasDeadline})
	if len(args) != 0 {
		c.b.mu.Unlock()
		return nil, fmt.Errorf("fake driver: exec must not receive args, got %d", len(args))
	}
	var err error
	if len(c.b.execQueue) > 0 {
		err = c.b.execQueue[0]
		c.b.execQueue = c.b.execQueue[1:]
	}
	wait := c.b.execWaitCtx
	c.b.mu.Unlock()

	if wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(1), nil
}

type fakeTDengineRows struct {
	b       *fakeBehavior
	columns []string
	rows    [][]driver.Value
	idx     int
	err     error
}

func (r *fakeTDengineRows) Columns() []string {
	return r.columns
}

func (r *fakeTDengineRows) Close() error {
	r.b.mu.Lock()
	r.b.rowsClosed++
	r.b.mu.Unlock()
	return nil
}

func (r *fakeTDengineRows) Next(dest []driver.Value) error {
	if r.idx < len(r.rows) {
		row := r.rows[r.idx]
		r.idx++
		for i := range dest {
			if i < len(row) {
				dest[i] = row[i]
			} else {
				dest[i] = nil
			}
		}
		return nil
	}
	if r.err != nil {
		err := r.err
		r.err = nil
		return err
	}
	return io.EOF
}

func registerFake(t *testing.T, b *fakeBehavior) string {
	t.Helper()
	dsn := fmt.Sprintf("fake-tdengine-%d", fakeTDengineSeq.Add(1))
	fakeTDengineRegistry.Store(dsn, b)
	t.Cleanup(func() { fakeTDengineRegistry.Delete(dsn) })
	return dsn
}

func newFakeClient(t *testing.T, b *fakeBehavior, opts ...func(*dbpls.ConnectConfig)) *dbpls.TDengineClient {
	t.Helper()
	dsn := registerFake(t, b)
	conf := &dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_TDengine),
		DeviceName:   fakeTDengineDriverName,
		DSN:          dsn,
		MaxIdleConns: 2,
		MaxOpenConns: 2,
		MaxLifetimeS: 30,
	}
	for _, opt := range opts {
		opt(conf)
	}
	client, err := dbpls.NewTDengineClient(conf)
	if err != nil {
		t.Fatalf("NewTDengineClient(fake) error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func newFakeClientWithResult(t *testing.T, res fakeResult) (*dbpls.TDengineClient, *fakeBehavior) {
	t.Helper()
	b := &fakeBehavior{queryQueue: []fakeResult{res}}
	return newFakeClient(t, b), b
}

func TestNewTDengineClient(t *testing.T) {
	if _, err := dbpls.NewTDengineClient(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("NewTDengineClient(nil) error = %v, want ErrNilConfig", err)
	}
	if _, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_TDengine),
		MaxOpenConns: -1,
	}); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
		t.Fatalf("NewTDengineClient(negative pool) error = %v, want ErrInvalidPoolConfig", err)
	}
	if _, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType: "mysql",
		DSN:          "dsn",
	}); !errors.Is(err, dbpls.ErrUnsupportedDBType) {
		t.Fatalf("NewTDengineClient(mysql) error = %v, want ErrUnsupportedDBType", err)
	}
	if _, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_TDengine),
		DeviceName:   "dbpls-tdengine-missing-driver",
		DSN:          "dsn",
	}); err == nil {
		t.Fatal("NewTDengineClient(unknown driver) want error, got nil")
	}

	// Ping 失败时关闭连接并包装错误。
	pingErr := errors.New("ping failed")
	b := &fakeBehavior{pingErr: pingErr}
	dsn := registerFake(t, b)
	client, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_TDengine),
		DeviceName:   fakeTDengineDriverName,
		DSN:          dsn,
	})
	if err == nil {
		t.Fatal("NewTDengineClient(ping failure) want error, got nil")
	}
	if client != nil {
		t.Fatalf("NewTDengineClient(ping failure) client = %v, want nil", client)
	}
	if !errors.Is(err, pingErr) || !strings.Contains(err.Error(), "ping database:") {
		t.Fatalf("NewTDengineClient(ping failure) error = %v", err)
	}
	closeCount, _ := b.counts()
	if closeCount == 0 {
		t.Fatal("NewTDengineClient(ping failure) did not close connection")
	}

	// 空数据库类型默认 tdengine，空 DeviceName 默认 taosWS；非法 DSN 在解析阶段失败。
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{DSN: "bad"}); !errors.Is(err, dbpls.ErrInvalidDSN) {
		t.Fatalf("NewTDengineDb(default taosWS driver) error = %v, want ErrInvalidDSN", err)
	}
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{}); !errors.Is(err, dbpls.ErrEmptyDSN) {
		t.Fatalf("NewTDengineDb(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{DSN: "bad", ConnectTimeoutS: -1}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
		t.Fatalf("NewTDengineDb(negative connect timeout) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{DSN: "bad", QueryTimeoutS: -1}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
		t.Fatalf("NewTDengineDb(negative query timeout) error = %v, want ErrInvalidTimeout", err)
	}

	// SkipPing 跳过连接探测。
	skipBehavior := &fakeBehavior{pingErr: errors.New("should not ping")}
	skipDSN := registerFake(t, skipBehavior)
	skipClient, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DeviceName: fakeTDengineDriverName,
		DSN:        skipDSN,
		SkipPing:   true,
	})
	if err != nil {
		t.Fatalf("NewTDengineClient(skip ping) error = %v", err)
	}
	if calls, _ := skipBehavior.pingInfo(); calls != 0 {
		t.Fatalf("SkipPing ping calls = %d, want 0", calls)
	}
	if err := skipClient.Close(); err != nil {
		t.Fatalf("skipClient.Close() error = %v", err)
	}

	// 连接超时配置会传给 PingContext。
	timeoutBehavior := &fakeBehavior{}
	timeoutDSN := registerFake(t, timeoutBehavior)
	timeoutClient, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DeviceName:      fakeTDengineDriverName,
		DSN:             timeoutDSN,
		ConnectTimeoutS: 2,
	})
	if err != nil {
		t.Fatalf("NewTDengineClient(connect timeout) error = %v", err)
	}
	if calls, hasDeadline := timeoutBehavior.pingInfo(); calls != 1 || !hasDeadline {
		t.Fatalf("connect ping calls=%d hasDeadline=%v, want 1 true", calls, hasDeadline)
	}
	if err := timeoutClient.Close(); err != nil {
		t.Fatalf("timeoutClient.Close() error = %v", err)
	}

	// taosRestful 允许 interpolateParams=false：驱动带参查询会走 Prepare 失败，但本封装
	// 始终先内联参数再以无参 SQL 查询；这里用 SkipPing 验证 DSN 可被接受。
	restfulDSN := "root:taosdata@http(127.0.0.1:6042)/?interpolateParams=false"
	restfulNoInterpDB, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{
		DeviceName: "taosRestful",
		DSN:        restfulDSN,
		SkipPing:   true,
	})
	if err != nil {
		t.Fatalf("NewTDengineDb(taosRestful interpolateParams=false) error = %v", err)
	}
	if err := restfulNoInterpDB.Close(); err != nil {
		t.Fatalf("restfulNoInterpDB.Close() error = %v", err)
	}
	// SkipPing 时合法 DSN 可以创建连接，验证内置 taosRestful/taosWS 驱动已注册。
	restfulDB, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{
		DeviceName: "taosRestful",
		DSN:        "root:taosdata@http(127.0.0.1:6042)/",
		SkipPing:   true,
	})
	if err != nil {
		t.Fatalf("NewTDengineDb(taosRestful skip ping) error = %v", err)
	}
	if err := restfulDB.Close(); err != nil {
		t.Fatalf("restfulDB.Close() error = %v", err)
	}
	wsDB, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{
		DSN:      "root:taosdata@ws(127.0.0.1:6041)/",
		SkipPing: true,
	})
	if err != nil {
		t.Fatalf("NewTDengineDb(taosWS skip ping) error = %v", err)
	}
	if err := wsDB.Close(); err != nil {
		t.Fatalf("wsDB.Close() error = %v", err)
	}

	// 空池参数不会设置连接池限制。
	b2 := &fakeBehavior{}
	dsn2 := registerFake(t, b2)
	db, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{
		DeviceName: fakeTDengineDriverName,
		DSN:        dsn2,
	})
	if err != nil {
		t.Fatalf("NewTDengineDb(default type) error = %v", err)
	}
	if db.Stats().MaxOpenConnections != 0 {
		t.Fatalf("MaxOpenConnections = %d, want 0 (unset)", db.Stats().MaxOpenConnections)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() error = %v", err)
	}

	// 正数池参数会生效。
	b3 := &fakeBehavior{}
	dsn3 := registerFake(t, b3)
	client3, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType:     string(dbpls.DB_TDengine),
		DeviceName:       fakeTDengineDriverName,
		DSN:              dsn3,
		MaxIdleConns:     3,
		MaxOpenConns:     4,
		MaxLifetimeS:     5,
		ConnMaxIdleTimeS: 10,
	})
	if err != nil {
		t.Fatalf("NewTDengineClient(pool config) error = %v", err)
	}
	if got := client3.DataBase.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("MaxOpenConnections = %d, want 4", got)
	}
	if err := client3.Close(); err != nil {
		t.Fatalf("client3.Close() error = %v", err)
	}
}

func TestQuerySqlScanTargets(t *testing.T) {
	t.Run("struct slice", func(t *testing.T) {
		client, b := newFakeClientWithResult(t, fakeResult{
			columns: []string{"id", "name", "age"},
			rows: [][]driver.Value{
				{int64(1), "a", int64(16)},
				{int64(2), "b", int64(18)},
			},
		})
		var users []tdUser
		if err := client.QuerySql(&users, "  SELECT id, name, age FROM users WHERE age >= ?; -- tail comment\n", 16); err != nil {
			t.Fatalf("QuerySql(struct slice) error = %v", err)
		}
		if len(users) != 2 || users[0] != (tdUser{ID: 1, Name: "a", Age: 16}) || users[1] != (tdUser{ID: 2, Name: "b", Age: 18}) {
			t.Fatalf("QuerySql(struct slice) users = %+v", users)
		}
		queries := b.recordedQueries()
		if len(queries) != 1 {
			t.Fatalf("recorded queries = %d, want 1", len(queries))
		}
		if queries[0].query != "SELECT id, name, age FROM users WHERE age >= 16" {
			t.Fatalf("bound query = %q", queries[0].query)
		}
		if len(queries[0].args) != 0 {
			t.Fatalf("query args = %#v, want empty", queries[0].args)
		}
		_, rowsClosed := b.counts()
		if rowsClosed == 0 {
			t.Fatal("QuerySql did not close rows")
		}
	})

	t.Run("single struct", func(t *testing.T) {
		client, _ := newFakeClientWithResult(t, fakeResult{
			columns: []string{"id", "name", "age"},
			rows: [][]driver.Value{
				{int64(3), "c", int64(20)},
				{int64(4), "d", int64(22)},
			},
		})
		var user tdUser
		if err := client.QuerySql(&user, `SELECT id, name, age FROM users`); err != nil {
			t.Fatalf("QuerySql(single struct) error = %v", err)
		}
		if user != (tdUser{ID: 3, Name: "c", Age: 20}) {
			t.Fatalf("QuerySql(single struct) user = %+v", user)
		}
	})

	t.Run("basic types", func(t *testing.T) {
		client, _ := newFakeClientWithResult(t, fakeResult{
			columns: []string{"total"},
			rows:    [][]driver.Value{{int64(42)}},
		})
		var total int
		if err := client.QuerySql(&total, `SELECT COUNT(*) FROM t`); err != nil {
			t.Fatalf("QuerySql(int) error = %v", err)
		}
		if total != 42 {
			t.Fatalf("QuerySql(int) total = %d, want 42", total)
		}

		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"name"},
			rows:    [][]driver.Value{{"alice"}},
		})
		var name string
		if err := client.QuerySql(&name, `SELECT name FROM t`); err != nil {
			t.Fatalf("QuerySql(string) error = %v", err)
		}
		if name != "alice" {
			t.Fatalf("QuerySql(string) name = %q, want alice", name)
		}
	})

	t.Run("bytes time scanner", func(t *testing.T) {
		client, _ := newFakeClientWithResult(t, fakeResult{
			columns: []string{"payload"},
			rows:    [][]driver.Value{{[]byte("abc")}},
		})
		var payload []byte
		if err := client.QuerySql(&payload, `SELECT payload FROM t`); err != nil {
			t.Fatalf("QuerySql([]byte) error = %v", err)
		}
		if string(payload) != "abc" {
			t.Fatalf("QuerySql([]byte) = %q, want abc", payload)
		}

		now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"created_at"},
			rows:    [][]driver.Value{{now}},
		})
		var createdAt time.Time
		if err := client.QuerySql(&createdAt, `SELECT created_at FROM t`); err != nil {
			t.Fatalf("QuerySql(time.Time) error = %v", err)
		}
		if !createdAt.Equal(now) {
			t.Fatalf("QuerySql(time.Time) = %v, want %v", createdAt, now)
		}

		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"name"},
			rows:    [][]driver.Value{{"alice"}},
		})
		var nullName sql.NullString
		if err := client.QuerySql(&nullName, `SELECT name FROM t`); err != nil {
			t.Fatalf("QuerySql(sql.Scanner) error = %v", err)
		}
		if !nullName.Valid || nullName.String != "alice" {
			t.Fatalf("QuerySql(sql.Scanner) = %+v", nullName)
		}
	})

	t.Run("map", func(t *testing.T) {
		client, _ := newFakeClientWithResult(t, fakeResult{
			columns: []string{"id", "name"},
			rows:    [][]driver.Value{{int64(1), "alice"}},
		})
		var row map[string]any
		if err := client.QuerySql(&row, `SELECT id, name FROM t`); err != nil {
			t.Fatalf("QuerySql(map) error = %v", err)
		}
		if !reflect.DeepEqual(row, map[string]any{"id": int64(1), "name": "alice"}) {
			t.Fatalf("QuerySql(map) = %#v", row)
		}

		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(1)}, {int64(2)}},
		})
		var rows []map[string]any
		if err := client.QuerySql(&rows, `SELECT id FROM t`); err != nil {
			t.Fatalf("QuerySql([]map) error = %v", err)
		}
		if len(rows) != 2 || rows[1]["id"] != int64(2) {
			t.Fatalf("QuerySql([]map) = %#v", rows)
		}
	})

	t.Run("empty results", func(t *testing.T) {
		users := []tdUser{{ID: 9, Name: "old"}}
		client, _ := newFakeClientWithResult(t, fakeResult{columns: []string{"id", "name", "age"}})
		if err := client.QuerySql(&users, `SELECT id, name, age FROM t WHERE 1 = 0`); err != nil {
			t.Fatalf("QuerySql(empty slice) error = %v", err)
		}
		if users == nil || len(users) != 0 {
			t.Fatalf("QuerySql(empty slice) = %#v, want non-nil empty slice", users)
		}

		user := tdUser{ID: 8, Name: "old"}
		client, _ = newFakeClientWithResult(t, fakeResult{columns: []string{"id", "name", "age"}})
		if err := client.QuerySql(&user, `SELECT id, name, age FROM t WHERE 1 = 0`); err != nil {
			t.Fatalf("QuerySql(empty struct) error = %v", err)
		}
		if user != (tdUser{}) {
			t.Fatalf("QuerySql(empty struct) = %+v, want zero value", user)
		}

		total := 7
		client, _ = newFakeClientWithResult(t, fakeResult{columns: []string{"total"}})
		if err := client.QuerySql(&total, `SELECT total FROM t WHERE 1 = 0`); err != nil {
			t.Fatalf("QuerySql(empty scalar) error = %v", err)
		}
		if total != 0 {
			t.Fatalf("QuerySql(empty scalar) = %d, want 0", total)
		}

		payload := []byte("old")
		client, _ = newFakeClientWithResult(t, fakeResult{columns: []string{"payload"}})
		if err := client.QuerySql(&payload, `SELECT payload FROM t WHERE 1 = 0`); err != nil {
			t.Fatalf("QuerySql(empty []byte) error = %v", err)
		}
		if len(payload) != 0 {
			t.Fatalf("QuerySql(empty []byte) = %q, want empty", payload)
		}

		row := map[string]any{"old": true}
		client, _ = newFakeClientWithResult(t, fakeResult{columns: []string{"id"}})
		if err := client.QuerySql(&row, `SELECT id FROM t WHERE 1 = 0`); err != nil {
			t.Fatalf("QuerySql(empty map) error = %v", err)
		}
		if row == nil || len(row) != 0 {
			t.Fatalf("QuerySql(empty map) = %#v, want empty non-nil map", row)
		}
	})
}

func TestQuerySqlErrors(t *testing.T) {
	var nilClient *dbpls.TDengineClient
	var users []tdUser
	if err := nilClient.QuerySql(&users, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client QuerySql error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.TDengineClient{}).QuerySql(&users, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db QuerySql error = %v, want ErrNilDB", err)
	}

	client := newFakeClient(t, &fakeBehavior{})
	if err := client.QuerySql(nil, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("QuerySql(nil dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.QuerySql(tdUser{}, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("QuerySql(non-pointer dest) error = %v, want ErrNilDestination", err)
	}
	var nilUsers *[]tdUser
	if err := client.QuerySql(nilUsers, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("QuerySql(typed nil dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.QuerySql(&users, "  ; -- tail"); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("QuerySql(empty sql) error = %v, want ErrEmptySQL", err)
	}

	queryErr := errors.New("query failed")
	client, _ = newFakeClientWithResult(t, fakeResult{queryErr: queryErr})
	if err := client.QuerySql(&users, `SELECT id FROM t`); !errors.Is(err, queryErr) {
		t.Fatalf("QuerySql(query error) error = %v, want %v", err, queryErr)
	}

	client, _ = newFakeClientWithResult(t, fakeResult{
		columns: []string{"a", "b"},
		rows:    [][]driver.Value{{int64(1), int64(2)}},
	})
	var n int
	if err := client.QuerySql(&n, `SELECT a, b FROM t`); err == nil {
		t.Fatal("QuerySql(scan error) want error, got nil")
	}

	rowsErr := errors.New("rows failed")
	client, _ = newFakeClientWithResult(t, fakeResult{
		columns: []string{"id", "name", "age"},
		rowErr:  rowsErr,
	})
	if err := client.QuerySql(&users, `SELECT id, name, age FROM t`); !errors.Is(err, rowsErr) {
		t.Fatalf("QuerySql(slice rows.Err) error = %v, want %v", err, rowsErr)
	}

	client, _ = newFakeClientWithResult(t, fakeResult{
		columns: []string{"id"},
		rowErr:  rowsErr,
	})
	if err := client.QuerySql(&n, `SELECT id FROM t`); !errors.Is(err, rowsErr) {
		t.Fatalf("QuerySql(scalar rows.Err) error = %v, want %v", err, rowsErr)
	}

	client, _ = newFakeClientWithResult(t, fakeResult{
		columns: []string{"id"},
		rowErr:  rowsErr,
	})
	var row map[string]any
	if err := client.QuerySql(&row, `SELECT id FROM t`); !errors.Is(err, rowsErr) {
		t.Fatalf("QuerySql(map rows.Err) error = %v, want %v", err, rowsErr)
	}

	client, _ = newFakeClientWithResult(t, fakeResult{
		columns: []string{"payload"},
		rowErr:  rowsErr,
	})
	var payload []byte
	if err := client.QuerySql(&payload, `SELECT payload FROM t`); !errors.Is(err, rowsErr) {
		t.Fatalf("QuerySql([]byte rows.Err) error = %v, want %v", err, rowsErr)
	}
}

func TestExecSql(t *testing.T) {
	var nilClient *dbpls.TDengineClient
	if err := nilClient.ExecSql(`SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client ExecSql error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.TDengineClient{}).ExecSql(`SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db ExecSql error = %v, want ErrNilDB", err)
	}

	b := &fakeBehavior{}
	client := newFakeClient(t, b)
	if err := client.ExecSql(" ; \n"); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("ExecSql(empty) error = %v, want ErrEmptySQL", err)
	}
	if err := client.ExecSql("  UPDATE t SET v = ? WHERE id = ?; -- tail", "x", 2); err != nil {
		t.Fatalf("ExecSql() error = %v", err)
	}
	execQueries := b.recordedExecQueries()
	if len(execQueries) != 1 {
		t.Fatalf("recorded exec queries = %d, want 1", len(execQueries))
	}
	if execQueries[0].query != "UPDATE t SET v = 'x' WHERE id = 2" {
		t.Fatalf("bound exec query = %q", execQueries[0].query)
	}
	if len(execQueries[0].args) != 0 {
		t.Fatalf("exec args = %#v, want empty", execQueries[0].args)
	}

	execErr := errors.New("exec failed")
	b2 := &fakeBehavior{execQueue: []error{execErr}}
	client2 := newFakeClient(t, b2)
	if err := client2.ExecSql(`DELETE FROM t WHERE id = ?`, 1); !errors.Is(err, execErr) {
		t.Fatalf("ExecSql(exec error) error = %v, want %v", err, execErr)
	}
}

func TestSelectByPage(t *testing.T) {
	var nilClient *dbpls.TDengineClient
	var users []tdUser
	page := &dbpls.PageData{PageSize: 10, PageCurrent: 1}
	if err := nilClient.SelectByPage(`SELECT 1`, &users, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client SelectByPage error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.TDengineClient{}).SelectByPage(`SELECT 1`, &users, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db SelectByPage error = %v, want ErrNilDB", err)
	}

	client := newFakeClient(t, &fakeBehavior{})
	if err := client.SelectByPage(`SELECT 1`, &users, nil); !errors.Is(err, dbpls.ErrNilPage) {
		t.Fatalf("SelectByPage(nil page) error = %v, want ErrNilPage", err)
	}
	if err := client.SelectByPage(`SELECT 1`, nil, page); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("SelectByPage(nil dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.SelectByPage(`SELECT 1`, tdUser{}, page); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("SelectByPage(non-pointer dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.SelectByPage(`SELECT 1`, &users, &dbpls.PageData{PageSize: 0, PageCurrent: 1}); !errors.Is(err, dbpls.ErrInvalidPageSize) {
		t.Fatalf("SelectByPage(invalid size) error = %v, want ErrInvalidPageSize", err)
	}
	if err := client.SelectByPage(`SELECT 1`, &users, &dbpls.PageData{PageSize: 1, PageCurrent: 0}); !errors.Is(err, dbpls.ErrInvalidPageCurrent) {
		t.Fatalf("SelectByPage(invalid current) error = %v, want ErrInvalidPageCurrent", err)
	}
	if err := client.SelectByPage(`  ;; -- tail`, &users, page); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("SelectByPage(empty sql) error = %v, want ErrEmptySQL", err)
	}

	t.Run("count and data", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(4)}}},
			{columns: []string{"id", "name", "age"}, rows: [][]driver.Value{
				{int64(2), "b", int64(18)},
				{int64(3), "c", int64(20)},
			}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		users := []tdUser{{ID: 99}}
		if err := client.SelectByPage(
			` SELECT id, name, age FROM users WHERE age >= ? ORDER BY id; -- tail`,
			&users, page, 18,
		); err != nil {
			t.Fatalf("SelectByPage() error = %v", err)
		}
		if page.Count != 4 || page.PageCount != 2 {
			t.Fatalf("SelectByPage() page = %+v, want Count=4 PageCount=2", page)
		}
		if len(users) != 2 || users[0].ID != 2 || users[1].ID != 3 {
			t.Fatalf("SelectByPage() users = %+v", users)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("recorded queries = %d, want 2", len(queries))
		}
		wantCountSQL := "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= 18\n) x"
		if queries[0].query != wantCountSQL {
			t.Fatalf("count query = %q, want %q", queries[0].query, wantCountSQL)
		}
		if len(queries[0].args) != 0 {
			t.Fatalf("count args = %#v, want empty", queries[0].args)
		}
		wantDataSQL := "SELECT id, name, age FROM users WHERE age >= 18 ORDER BY id\nLIMIT 2 OFFSET 0"
		if queries[1].query != wantDataSQL {
			t.Fatalf("data query = %q, want %q", queries[1].query, wantDataSQL)
		}
		if len(queries[1].args) != 0 {
			t.Fatalf("data args = %#v, want empty", queries[1].args)
		}
	})

	t.Run("order by placeholder trims count args", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(5)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}, {int64(4)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 2}
		var ids []int
		if err := client.SelectByPage(
			`SELECT id FROM users WHERE age >= ? ORDER BY CASE WHEN name = ? THEN 0 ELSE 1 END`,
			&ids, page, 18, "b",
		); err != nil {
			t.Fatalf("SelectByPage(order by placeholder) error = %v", err)
		}
		if page.Count != 5 || page.PageCount != 3 || len(ids) != 2 || ids[0] != 3 {
			t.Fatalf("SelectByPage(order by placeholder) page=%+v ids=%v", page, ids)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("recorded queries = %d, want 2", len(queries))
		}
		wantCountSQL := "SELECT COUNT(*) FROM (SELECT id FROM users WHERE age >= 18\n) x"
		if queries[0].query != wantCountSQL {
			t.Fatalf("count query = %q, want %q", queries[0].query, wantCountSQL)
		}
		if len(queries[0].args) != 0 {
			t.Fatalf("count args = %#v, want empty", queries[0].args)
		}
		wantDataSQL := `SELECT id FROM users WHERE age >= 18 ORDER BY CASE WHEN name = 'b' THEN 0 ELSE 1 END` + "\nLIMIT 2 OFFSET 2"
		if queries[1].query != wantDataSQL {
			t.Fatalf("data query = %q, want %q", queries[1].query, wantDataSQL)
		}
		if len(queries[1].args) != 0 {
			t.Fatalf("data args = %#v, want empty", queries[1].args)
		}
	})

	t.Run("empty count", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 10, PageCurrent: 1}
		var ids []int
		err := client.SelectByPage(`SELECT id FROM users`, &ids, page)
		if !errors.Is(err, dbpls.ErrInvalidCountResult) || !strings.Contains(err.Error(), "count query") || !strings.Contains(err.Error(), "no rows") {
			t.Fatalf("SelectByPage(empty count) error = %v, want count query ErrInvalidCountResult", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("page mutated on empty count: %+v", page)
		}
		if queries := b.recordedQueries(); len(queries) != 1 {
			t.Fatalf("empty count executed %d queries, want only count query", len(queries))
		}
	})

	t.Run("errors", func(t *testing.T) {
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var target []tdUser

		countQueryErr := errors.New("count query failed")
		client, _ := newFakeClientWithResult(t, fakeResult{queryErr: countQueryErr})
		if err := client.SelectByPage(`SELECT id FROM t`, &target, page); !errors.Is(err, countQueryErr) {
			t.Fatalf("SelectByPage(count query error) = %v, want %v", err, countQueryErr)
		}

		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"count"},
			rows:    [][]driver.Value{{"bad"}},
		})
		if err := client.SelectByPage(`SELECT id FROM t`, &target, page); err == nil {
			t.Fatal("SelectByPage(count scan error) want error, got nil")
		}

		countRowsErr := errors.New("count rows failed")
		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"count"},
			rowErr:  countRowsErr,
		})
		if err := client.SelectByPage(`SELECT id FROM t`, &target, page); !errors.Is(err, countRowsErr) {
			t.Fatalf("SelectByPage(count rows error) = %v, want %v", err, countRowsErr)
		}

		// 首行扫描成功后第二次 Next 才返回行错误。
		countRowsErr2 := errors.New("count second rows iteration failed")
		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"count"},
			rows:    [][]driver.Value{{int64(1)}},
			rowErr:  countRowsErr2,
		})
		if err := client.SelectByPage(`SELECT id FROM t`, &target, page); !errors.Is(err, countRowsErr2) {
			t.Fatalf("SelectByPage(count rows error after row) = %v, want %v", err, countRowsErr2)
		}

		dataQueryErr := errors.New("data query failed")
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{queryErr: dataQueryErr},
		}}
		client = newFakeClient(t, b)
		if err := client.SelectByPage(`SELECT id FROM t`, &target, page); !errors.Is(err, dataQueryErr) {
			t.Fatalf("SelectByPage(data query error) = %v, want %v", err, dataQueryErr)
		}

		b = &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"a", "b"}, rows: [][]driver.Value{{int64(1), int64(2)}}},
		}}
		client = newFakeClient(t, b)
		var total int
		if err := client.SelectByPage(`SELECT id FROM t`, &total, page); err == nil {
			t.Fatal("SelectByPage(data scan error) want error, got nil")
		}

		client, _ = newFakeClientWithResult(t, fakeResult{
			columns: []string{"count"},
			rows:    [][]driver.Value{{int64(-1)}},
		})
		page = &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		err := client.SelectByPage(`SELECT id FROM t`, &target, page)
		if !errors.Is(err, sqlcontract.ErrInvalidCount) || !errors.Is(err, dberr.ErrInvalidCountResult) || !strings.Contains(err.Error(), "count query") {
			t.Fatalf("SelectByPage(negative count) error = %v, want count query ErrInvalidCount/ErrInvalidCountResult", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("page mutated on negative count: %+v", page)
		}

		b = &fakeBehavior{queryQueue: []fakeResult{{
			columns: []string{"count"},
			rows:    [][]driver.Value{{int64(1)}, {int64(2)}},
		}}}
		client = newFakeClient(t, b)
		page = &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		err = client.SelectByPage(`SELECT id FROM t`, &target, page)
		if !errors.Is(err, dbpls.ErrInvalidCountResult) || !errors.Is(err, dberr.ErrInvalidCount) || !strings.Contains(err.Error(), "count query") {
			t.Fatalf("SelectByPage(multiple count rows) error = %v, want ErrInvalidCountResult/ErrInvalidCount", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("page mutated on multiple count rows: %+v", page)
		}
	})
}

func TestExecTransTransactionAndClose(t *testing.T) {
	var nilClient *dbpls.TDengineClient
	if err := nilClient.ExecTrans(`SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client ExecTrans error = %v, want ErrNilDB", err)
	}
	if err := nilClient.Transaction(func(*sql.Tx) error { return nil }); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client Transaction error = %v, want ErrNilDB", err)
	}
	if err := nilClient.Close(); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client Close error = %v, want ErrNilDB", err)
	}

	emptyClient := &dbpls.TDengineClient{}
	if err := emptyClient.ExecTrans(`SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db ExecTrans error = %v, want ErrNilDB", err)
	}
	if err := emptyClient.Transaction(func(*sql.Tx) error { return nil }); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db Transaction error = %v, want ErrNilDB", err)
	}
	if err := emptyClient.Close(); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db Close error = %v, want ErrNilDB", err)
	}

	client := newFakeClient(t, &fakeBehavior{})
	if err := client.ExecTrans(" ; "); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("ExecTrans(empty) error = %v, want ErrEmptySQL", err)
	}
	if err := client.ExecTrans(`INSERT INTO t VALUES (?)`, 1); !errors.Is(err, dbpls.ErrTransactionUnsupported) {
		t.Fatalf("ExecTrans(non-empty) error = %v, want ErrTransactionUnsupported", err)
	}
	if err := client.Transaction(nil); !errors.Is(err, dbpls.ErrNilTransactionFunc) {
		t.Fatalf("Transaction(nil) error = %v, want ErrNilTransactionFunc", err)
	}
	called := false
	if err := client.Transaction(func(*sql.Tx) error {
		called = true
		return nil
	}); !errors.Is(err, dbpls.ErrTransactionUnsupported) {
		t.Fatalf("Transaction(fn) error = %v, want ErrTransactionUnsupported", err)
	}
	if called {
		t.Fatal("Transaction(fn) should not invoke callback")
	}

	repeatClient := newFakeClient(t, &fakeBehavior{})
	if err := repeatClient.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := repeatClient.Close(); err != nil {
		t.Fatalf("repeated Close() error = %v", err)
	}

	closeErr := errors.New("close failed")
	b := &fakeBehavior{closeErr: closeErr}
	dsn := registerFake(t, b)
	closingClient, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_TDengine),
		DeviceName:   fakeTDengineDriverName,
		DSN:          dsn,
	})
	if err != nil {
		t.Fatalf("NewTDengineClient(close error) error = %v", err)
	}
	if err := closingClient.Close(); err == nil {
		t.Fatal("Close(driver close error) want error, got nil")
	} else if !errors.Is(err, closeErr) {
		t.Fatalf("Close(driver close error) error = %v, want %v", err, closeErr)
	}
}

func TestBindParamsIntegration(t *testing.T) {
	t.Run("query binds string time bool with escaping", func(t *testing.T) {
		client, b := newFakeClientWithResult(t, fakeResult{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(1)}},
		})
		now := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
		var ids []int
		if err := client.QuerySql(&ids, `SELECT id FROM t WHERE name = ? AND ts = ? AND flag = ?`, "a' OR '1'='1\\", now, true); err != nil {
			t.Fatalf("QuerySql(injection safe) error = %v", err)
		}
		queries := b.recordedQueries()
		if len(queries) != 1 {
			t.Fatalf("queries = %d, want 1", len(queries))
		}
		want := `SELECT id FROM t WHERE name = 'a\' OR \'1\'=\'1\\' AND ts = '2026-01-02T03:04:05.123456789Z' AND flag = true`
		if queries[0].query != want {
			t.Fatalf("bound query = %q, want %q", queries[0].query, want)
		}
		if len(queries[0].args) != 0 {
			t.Fatalf("args = %#v, want empty", queries[0].args)
		}
	})

	t.Run("literal question marks preserved", func(t *testing.T) {
		client, b := newFakeClientWithResult(t, fakeResult{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(7)}},
		})
		var id int
		sqlStr := "SELECT id FROM t WHERE label = '?' AND ident = \"x?y\" AND `a?b` = ? /* ? */ -- ?\n AND id = ?"
		if err := client.QuerySql(&id, sqlStr, 7, 7); err != nil {
			t.Fatalf("QuerySql(literal ?) error = %v", err)
		}
		if id != 7 {
			t.Fatalf("id = %d, want 7", id)
		}
		queries := b.recordedQueries()
		want := "SELECT id FROM t WHERE label = '?' AND ident = \"x?y\" AND `a?b` = 7 /* ? */ -- ?\n AND id = 7"
		if queries[0].query != want {
			t.Fatalf("bound query = %q, want %q", queries[0].query, want)
		}
	})

	t.Run("exec result binds bytes and float precision", func(t *testing.T) {
		b := &fakeBehavior{}
		client := newFakeClient(t, b)
		x, y := 0.1, 0.2
		res, err := client.ExecSqlResult(`INSERT INTO t VALUES (?, ?, ?, ?)`, []byte("b'\\"), x+y, float32(1.1), nil)
		if err != nil {
			t.Fatalf("ExecSqlResult() error = %v", err)
		}
		affected, err := res.RowsAffected()
		if err != nil || affected != 1 {
			t.Fatalf("RowsAffected() = %d, %v, want 1, nil", affected, err)
		}
		queries := b.recordedExecQueries()
		want := `INSERT INTO t VALUES ('b\'\\', 0.30000000000000004, 1.1, NULL)`
		if queries[0].query != want {
			t.Fatalf("bound exec query = %q, want %q", queries[0].query, want)
		}
	})

	t.Run("mismatch and unsupported params", func(t *testing.T) {
		b := &fakeBehavior{}
		client := newFakeClient(t, b)
		var ids []int
		if err := client.QuerySql(&ids, `SELECT id FROM t WHERE a = ?`); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("QuerySql(missing arg) error = %v, want ErrParamCountMismatch", err)
		}
		if err := client.QuerySql(&ids, `SELECT id FROM t`, 1); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("QuerySql(extra arg) error = %v, want ErrParamCountMismatch", err)
		}
		if err := client.ExecSql(`UPDATE t SET a = ?`, struct{}{}); !errors.Is(err, dbpls.ErrUnsupportedParamType) {
			t.Fatalf("ExecSql(unsupported type) error = %v, want ErrUnsupportedParamType", err)
		}
		if err := client.ExecSql(`UPDATE t SET a = ?`, 1, 2); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("ExecSql(extra arg) error = %v, want ErrParamCountMismatch", err)
		}
		if err := client.ExecTrans(`INSERT INTO t VALUES (?)`, 1); !errors.Is(err, dbpls.ErrTransactionUnsupported) {
			t.Fatalf("ExecTrans(valid params) error = %v, want ErrTransactionUnsupported", err)
		}
		if err := client.ExecTrans(`INSERT INTO t VALUES (?)`, 1, 2); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("ExecTrans(mismatch) error = %v, want ErrParamCountMismatch", err)
		}
		if len(b.recordedQueries()) != 0 || len(b.recordedExecQueries()) != 0 {
			t.Fatalf("mismatch should not reach driver")
		}
	})
}

func TestContextAndTimeout(t *testing.T) {
	t.Run("nil context errors", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		var ids []int
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		if err := client.QuerySqlContext(nil, &ids, `SELECT id FROM t`); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("QuerySqlContext(nil) error = %v, want ErrNilContext", err)
		}
		if err := client.ExecSqlContext(nil, `DELETE FROM t`); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("ExecSqlContext(nil) error = %v, want ErrNilContext", err)
		}
		if _, err := client.ExecSqlResultContext(nil, `DELETE FROM t`); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("ExecSqlResultContext(nil) error = %v, want ErrNilContext", err)
		}
		if err := client.SelectByPageContext(nil, `SELECT id FROM t`, &ids, page); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("SelectByPageContext(nil) error = %v, want ErrNilContext", err)
		}
		if err := client.SelectByPageWithCountContext(nil, `SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &ids, page); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("SelectByPageWithCountContext(nil) error = %v, want ErrNilContext", err)
		}
		if err := client.ExecTransContext(nil, `DELETE FROM t`); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("ExecTransContext(nil) error = %v, want ErrNilContext", err)
		}
		if err := client.TransactionContext(nil, func(*sql.Tx) error { return nil }); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("TransactionContext(nil) error = %v, want ErrNilContext", err)
		}
		if err := client.PingContext(nil); !errors.Is(err, dbpls.ErrNilContext) {
			t.Fatalf("PingContext(nil) error = %v, want ErrNilContext", err)
		}
	})

	t.Run("explicit context propagates deadline", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		var id int
		if err := client.QuerySqlContext(ctx, &id, `SELECT id FROM t WHERE id = ?`, 1); err != nil {
			t.Fatalf("QuerySqlContext error = %v", err)
		}
		if err := client.ExecSqlContext(ctx, `DELETE FROM t WHERE id = ?`, 1); err != nil {
			t.Fatalf("ExecSqlContext error = %v", err)
		}
		var ids []int
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		if err := client.SelectByPageContext(ctx, `SELECT id FROM t WHERE id = ?`, &ids, page, 1); err != nil {
			t.Fatalf("SelectByPageContext error = %v", err)
		}
		queries := b.recordedQueries()
		if len(queries) != 3 {
			t.Fatalf("queries = %d, want 3", len(queries))
		}
		for i, q := range queries {
			if !q.hasDeadline {
				t.Fatalf("query %d missing deadline", i)
			}
		}
		execs := b.recordedExecQueries()
		if len(execs) != 1 || !execs[0].hasDeadline {
			t.Fatalf("exec missing deadline: %+v", execs)
		}
	})

	t.Run("canceled context propagates", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var ids []int
		if err := client.QuerySqlContext(ctx, &ids, `SELECT id FROM t`); !errors.Is(err, context.Canceled) {
			t.Fatalf("QuerySqlContext(canceled) error = %v, want context.Canceled", err)
		}
		if err := client.ExecSqlContext(ctx, `DELETE FROM t`); !errors.Is(err, context.Canceled) {
			t.Fatalf("ExecSqlContext(canceled) error = %v, want context.Canceled", err)
		}
	})

	t.Run("query timeout config applies to legacy methods", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b, func(conf *dbpls.ConnectConfig) {
			conf.QueryTimeoutS = 5
		})
		var id int
		if err := client.QuerySql(&id, `SELECT id FROM t WHERE id = ?`, 1); err != nil {
			t.Fatalf("QuerySql error = %v", err)
		}
		if err := client.ExecSql(`DELETE FROM t WHERE id = ?`, 1); err != nil {
			t.Fatalf("ExecSql error = %v", err)
		}
		var ids []int
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		if err := client.SelectByPage(`SELECT id FROM t WHERE id = ?`, &ids, page, 1); err != nil {
			t.Fatalf("SelectByPage error = %v", err)
		}
		if err := client.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext error = %v", err)
		}
		for i, q := range b.recordedQueries() {
			if !q.hasDeadline {
				t.Fatalf("query %d missing configured deadline", i)
			}
		}
		for i, q := range b.recordedExecQueries() {
			if !q.hasDeadline {
				t.Fatalf("exec %d missing configured deadline", i)
			}
		}
		if _, hasDeadline := b.pingInfo(); !hasDeadline {
			t.Fatal("PingContext missing configured deadline")
		}
	})

	t.Run("legacy methods without timeout have no deadline", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		var id int
		if err := client.QuerySql(&id, `SELECT id FROM t`); err != nil {
			t.Fatalf("QuerySql error = %v", err)
		}
		if b.recordedQueries()[0].hasDeadline {
			t.Fatal("QuerySql without timeout has deadline")
		}
	})

	t.Run("count and data stages use independent timeouts", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b, func(conf *dbpls.ConnectConfig) { conf.QueryTimeoutS = 5 })
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		if err := client.SelectByPageContext(context.Background(), `SELECT id FROM t`, &ids, page); err != nil {
			t.Fatalf("SelectByPageContext error = %v", err)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if !queries[0].hasDeadline || !queries[1].hasDeadline {
			t.Fatalf("count/data missing deadline: %+v", queries)
		}
		if queries[0].ctx == queries[1].ctx {
			t.Fatal("count and data stages shared the same timeout context")
		}
	})

	t.Run("ping default and configured connect timeout", func(t *testing.T) {
		b := &fakeBehavior{}
		client := newFakeClient(t, b, func(conf *dbpls.ConnectConfig) { conf.SkipPing = true })
		if err := client.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext(default timeout) error = %v", err)
		}
		if calls, hasDeadline := b.pingInfo(); calls != 1 || !hasDeadline {
			t.Fatalf("default ping calls=%d hasDeadline=%v, want 1 true", calls, hasDeadline)
		}

		b2 := &fakeBehavior{}
		client2 := newFakeClient(t, b2, func(conf *dbpls.ConnectConfig) {
			conf.SkipPing = true
			conf.ConnectTimeoutS = 2
		})
		if err := client2.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext(configured timeout) error = %v", err)
		}
		if calls, hasDeadline := b2.pingInfo(); calls != 1 || !hasDeadline {
			t.Fatalf("configured ping calls=%d hasDeadline=%v, want 1 true", calls, hasDeadline)
		}
	})

	t.Run("ping context", func(t *testing.T) {
		pingErr := errors.New("ping failed")
		b := &fakeBehavior{pingErr: pingErr}
		client := newFakeClient(t, b, func(conf *dbpls.ConnectConfig) { conf.SkipPing = true })
		if err := client.PingContext(context.Background()); !errors.Is(err, pingErr) {
			t.Fatalf("PingContext error = %v, want %v", err, pingErr)
		}
		if calls, _ := b.pingInfo(); calls != 1 {
			t.Fatalf("ping calls = %d, want 1", calls)
		}
		var nilClient *dbpls.TDengineClient
		if err := nilClient.PingContext(context.Background()); !errors.Is(err, dbpls.ErrNilDB) {
			t.Fatalf("nil client PingContext error = %v, want ErrNilDB", err)
		}
		if err := (&dbpls.TDengineClient{}).PingContext(context.Background()); !errors.Is(err, dbpls.ErrNilDB) {
			t.Fatalf("nil db PingContext error = %v, want ErrNilDB", err)
		}
	})
}

func TestDBAndClientWithDB(t *testing.T) {
	var nilClient *dbpls.TDengineClient
	if nilClient.DB() != nil {
		t.Fatal("nil client DB() want nil")
	}
	b := &fakeBehavior{}
	client := newFakeClient(t, b)
	if client.DB() != client.DataBase {
		t.Fatal("DB() did not return underlying *sql.DB")
	}
	withDB := dbpls.NewTDengineClientWithDB(client.DataBase)
	if withDB.DataBase != client.DataBase || withDB.DB() != client.DataBase {
		t.Fatal("NewTDengineClientWithDB did not preserve *sql.DB")
	}
	var ids []int
	if err := withDB.QuerySql(&ids, `SELECT id FROM t`); err == nil {
		t.Fatal("QuerySql with empty fake queue want error")
	}
}

func TestSelectByPageEnhanced(t *testing.T) {
	t.Run("unsupported pagination clauses", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		sqls := []string{
			`SELECT id FROM t LIMIT 10`,
			`SELECT id FROM t LIMIT 10 OFFSET 5`,
			`SELECT id FROM a UNION SELECT id FROM b`,
			`SELECT id FROM t PARTITION BY id`,
			`SELECT id FROM t PARTITION /* c */ -- line
			 BY id`,
			`SELECT id FROM t FOR UPDATE`,
			`SELECT id FROM t FOR SHARE`,
			`SELECT id FROM t LOCK IN SHARE MODE`,
			`SELECT id FROM t OPTION (MAXDOP 1)`,
		}
		for _, sqlStr := range sqls {
			if err := client.SelectByPage(sqlStr, &ids, page); !errors.Is(err, dbpls.ErrUnsupportedPagination) {
				t.Fatalf("SelectByPage(%q) error = %v, want ErrUnsupportedPagination", sqlStr, err)
			}
		}
	})

	t.Run("pagination keyword false positives allowed", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		sqlStr := `SELECT id, name FROM t WHERE update = 1 AND option = 2 AND name = 'FOR UPDATE' -- LIMIT 1`
		if err := client.SelectByPage(sqlStr, &ids, page); err != nil {
			t.Fatalf("SelectByPage(keyword false positive) error = %v", err)
		}
		if page.Count != 1 || len(ids) != 1 {
			t.Fatalf("page=%+v ids=%v", page, ids)
		}
	})

	t.Run("nested limit allowed", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		if err := client.SelectByPage(`SELECT id FROM (SELECT id FROM t LIMIT 5) x`, &ids, page); err != nil {
			t.Fatalf("SelectByPage(nested limit) error = %v", err)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if queries[1].query != "SELECT id FROM (SELECT id FROM t LIMIT 5) x\nLIMIT 2 OFFSET 0" {
			t.Fatalf("data query = %q", queries[1].query)
		}
	})

	t.Run("parameter count mismatch", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		if err := client.SelectByPage(`SELECT id FROM t WHERE a = ?`, &ids, page); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("SelectByPage(missing arg) error = %v, want ErrParamCountMismatch", err)
		}
		if err := client.SelectByPage(`SELECT id FROM t`, &ids, page, 1); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("SelectByPage(extra arg) error = %v, want ErrParamCountMismatch", err)
		}
	})

	t.Run("stage errors wrapped and page state atomic", func(t *testing.T) {
		countErr := errors.New("count boom")
		b := &fakeBehavior{queryQueue: []fakeResult{{queryErr: countErr}}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var ids []int
		err := client.SelectByPage(`SELECT id FROM t`, &ids, page)
		if !errors.Is(err, countErr) || !strings.Contains(err.Error(), "count query") {
			t.Fatalf("count query error = %v", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("page mutated on count error: %+v", page)
		}

		dataErr := errors.New("data boom")
		b = &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(10)}}},
			{queryErr: dataErr},
		}}
		client = newFakeClient(t, b)
		page = &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		err = client.SelectByPage(`SELECT id FROM t`, &ids, page)
		if !errors.Is(err, dataErr) || !strings.Contains(err.Error(), "data query") {
			t.Fatalf("data query error = %v", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("page mutated on data error: %+v", page)
		}

		b = &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{"bad"}}},
		}}
		client = newFakeClient(t, b)
		page = &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		if err := client.SelectByPage(`SELECT id FROM t`, &ids, page); err == nil || !strings.Contains(err.Error(), "count query") {
			t.Fatalf("count scan error = %v", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("page mutated on count scan error: %+v", page)
		}
	})
}

func TestSelectByPageWithCount(t *testing.T) {
	var dest []tdUser
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 2}
	var nilClient *dbpls.TDengineClient
	if err := nilClient.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.TDengineClient{}).SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil db error = %v, want ErrNilDB", err)
	}

	client := newFakeClient(t, &fakeBehavior{})
	if err := client.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &dest, nil); !errors.Is(err, dbpls.ErrNilPage) {
		t.Fatalf("nil page error = %v, want ErrNilPage", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, nil, page); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("nil dest error = %v, want ErrNilDestination", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &dest, &dbpls.PageData{PageSize: 0, PageCurrent: 1}); !errors.Is(err, dbpls.ErrInvalidPageSize) {
		t.Fatalf("invalid size error = %v, want ErrInvalidPageSize", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &dest, &dbpls.PageData{PageSize: 1, PageCurrent: 0}); !errors.Is(err, dbpls.ErrInvalidPageCurrent) {
		t.Fatalf("invalid current error = %v, want ErrInvalidPageCurrent", err)
	}
	if err := client.SelectByPageWithCount(" ; ", `SELECT COUNT(*) FROM t`, &dest, page); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("empty sql error = %v, want ErrEmptySQL", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t`, " ; -- tail", &dest, page); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("empty count sql error = %v, want ErrEmptySQL", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t LIMIT 1`, `SELECT COUNT(*) FROM t`, &dest, page); !errors.Is(err, dbpls.ErrUnsupportedPagination) {
		t.Fatalf("unsupported pagination error = %v, want ErrUnsupportedPagination", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t`, &dest, page); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("data param mismatch error = %v, want ErrParamCountMismatch", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t LIMIT 1`, &dest, page); !errors.Is(err, dbpls.ErrUnsupportedPagination) {
		t.Fatalf("count unsupported pagination error = %v, want ErrUnsupportedPagination", err)
	}

	// countSQL 参数多于数据参数时报错。
	if err := client.SelectByPageWithCount(`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t WHERE a = ? AND b = ?`, &dest, page, 1); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("count param mismatch error = %v, want ErrParamCountMismatch", err)
	}
	if err := (&dbpls.TDengineClient{}).SelectByPageWithCountArgs(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, nil, nil, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("Args nil client error = %v, want ErrNilDB", err)
	}
	if err := client.SelectByPageWithCountArgsContext(nil, `SELECT id FROM t`, `SELECT COUNT(*) FROM t`, nil, nil, &dest, page); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("ArgsContext nil ctx error = %v, want ErrNilContext", err)
	}
	if err := client.SelectByPageWithCountArgs(`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t WHERE a = ?`, []interface{}{1}, nil, &dest, page); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("Args data mismatch error = %v, want ErrParamCountMismatch", err)
	}

	t.Run("success with independent count and data args", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(5)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}, {int64(4)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 2}
		var ids []int
		if err := client.SelectByPageWithCountArgs(
			`SELECT id FROM t WHERE age >= ? ORDER BY CASE WHEN name = ? THEN 0 ELSE 1 END`,
			`SELECT COUNT(*) FROM t WHERE age >= ?`,
			[]interface{}{18}, []interface{}{18, "b"},
			&ids, page,
		); err != nil {
			t.Fatalf("SelectByPageWithCountArgs error = %v", err)
		}
		if page.Count != 5 || page.PageCount != 3 || len(ids) != 2 || ids[0] != 3 {
			t.Fatalf("page=%+v ids=%v", page, ids)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if queries[0].query != `SELECT COUNT(*) FROM t WHERE age >= 18` {
			t.Fatalf("count query = %q", queries[0].query)
		}
		wantData := `SELECT id FROM t WHERE age >= 18 ORDER BY CASE WHEN name = 'b' THEN 0 ELSE 1 END` + "\nLIMIT 2 OFFSET 2"
		if queries[1].query != wantData {
			t.Fatalf("data query = %q, want %q", queries[1].query, wantData)
		}
	})

	t.Run("with count requires matching placeholders", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		// countSQL 占位符少于 where：不再静默截断 where，而是明确报错。
		err := client.SelectByPageWithCount(
			`SELECT id FROM t WHERE age >= ? ORDER BY CASE WHEN name = ? THEN 0 ELSE 1 END`,
			`SELECT COUNT(*) FROM t WHERE age >= ?`,
			&ids, page, 18, "b",
		)
		if !errors.Is(err, dbpls.ErrParamCountMismatch) || !strings.Contains(err.Error(), "count query") {
			t.Fatalf("SelectByPageWithCount(short count placeholders) error = %v, want count placeholder mismatch", err)
		}
		// countSQL 没有占位符但传入了 where。
		err = client.SelectByPageWithCount(`SELECT id FROM t WHERE age >= ?`, `SELECT COUNT(*) FROM t`, &ids, page, 18)
		if !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("SelectByPageWithCount(no count placeholders) error = %v, want ErrParamCountMismatch", err)
		}
	})

	t.Run("countSQL without placeholders", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 10, PageCurrent: 1}
		var ids []int
		if err := client.SelectByPageWithCountArgs(`SELECT id FROM t WHERE age >= ?`, `SELECT COUNT(*) FROM t`, nil, []interface{}{18}, &ids, page); err != nil {
			t.Fatalf("SelectByPageWithCountArgs error = %v", err)
		}
		queries := b.recordedQueries()
		if queries[0].query != `SELECT COUNT(*) FROM t` || queries[1].query != `SELECT id FROM t WHERE age >= 18`+"\nLIMIT 10 OFFSET 0" {
			t.Fatalf("queries = %q, %q", queries[0].query, queries[1].query)
		}
	})

	t.Run("success with shared where args", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 10, PageCurrent: 1}
		var ids []int
		if err := client.SelectByPageWithCount(
			`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t WHERE a = ?`,
			&ids, page, 1,
		); err != nil {
			t.Fatalf("SelectByPageWithCount error = %v", err)
		}
		if len(ids) != 1 || ids[0] != 1 {
			t.Fatalf("ids = %v", ids)
		}
	})

	t.Run("bind errors wrapped by stage", func(t *testing.T) {
		b := &fakeBehavior{}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		var ids []int
		err := client.SelectByPageWithCount(`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t WHERE a = ?`, &ids, page, struct{}{})
		if !errors.Is(err, dbpls.ErrUnsupportedParamType) || !strings.Contains(err.Error(), "count query") {
			t.Fatalf("count bind error = %v", err)
		}
		if len(b.recordedQueries()) != 0 {
			t.Fatal("count bind error should not execute queries")
		}

		// data 参数不支持或绑定后超长时，必须在 count 查询执行前失败，不能消耗 count 响应。
		for _, tc := range []struct {
			name string
			arg  interface{}
		}{
			{name: "unsupported type", arg: struct{}{}},
			{name: "sql too long", arg: strings.Repeat("x", 1<<20)},
		} {
			t.Run("data prebind "+tc.name, func(t *testing.T) {
				b := &fakeBehavior{queryQueue: []fakeResult{
					{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
				}}
				client := newFakeClient(t, b)
				page := &dbpls.PageData{Count: 9, PageCount: 9, PageSize: 1, PageCurrent: 1}
				var ids []int
				err := client.SelectByPageWithCountArgs(
					`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t WHERE a = ?`,
					[]interface{}{1}, []interface{}{tc.arg}, &ids, page,
				)
				want := dbpls.ErrUnsupportedParamType
				if tc.name == "sql too long" {
					want = dbpls.ErrSQLTooLong
				}
				if !errors.Is(err, want) || !strings.Contains(err.Error(), "data query") {
					t.Fatalf("data bind error = %v, want %v", err, want)
				}
				if page.Count != 9 || page.PageCount != 9 {
					t.Fatalf("page mutated on data bind error: %+v", page)
				}
				if queries := b.recordedQueries(); len(queries) != 0 {
					t.Fatalf("data prebind failure executed queries: %+v", queries)
				}
				// Context 变体共享同一预绑定路径。
				err = client.SelectByPageWithCountArgsContext(context.Background(),
					`SELECT id FROM t WHERE a = ?`, `SELECT COUNT(*) FROM t WHERE a = ?`,
					[]interface{}{1}, []interface{}{tc.arg}, &ids, page,
				)
				if !errors.Is(err, want) || len(b.recordedQueries()) != 0 {
					t.Fatalf("ArgsContext prebind error = %v, queries=%d", err, len(b.recordedQueries()))
				}
			})
		}
	})
}

func TestSharedErrorsContract(t *testing.T) {
	pairs := []struct {
		name string
		got  error
		want error
	}{
		{name: "ErrNilConfig", got: dbpls.ErrNilConfig, want: dberr.ErrNilConfig},
		{name: "ErrNilDB", got: dbpls.ErrNilDB, want: dberr.ErrNilDB},
		{name: "ErrNilContext", got: dbpls.ErrNilContext, want: dberr.ErrNilContext},
		{name: "ErrNilPage", got: dbpls.ErrNilPage, want: dberr.ErrNilPage},
		{name: "ErrInvalidPageSize", got: dbpls.ErrInvalidPageSize, want: dberr.ErrInvalidPageSize},
		{name: "ErrInvalidPageCurrent", got: dbpls.ErrInvalidPageCurrent, want: dberr.ErrInvalidPageCurrent},
		{name: "ErrEmptySQL", got: dbpls.ErrEmptySQL, want: dberr.ErrEmptySQL},
		{name: "ErrNilDestination", got: dbpls.ErrNilDestination, want: dberr.ErrNilDestination},
		{name: "ErrUnsupportedDBType", got: dbpls.ErrUnsupportedDBType, want: dberr.ErrUnsupportedDBType},
		{name: "ErrInvalidPoolConfig", got: dbpls.ErrInvalidPoolConfig, want: dberr.ErrInvalidPoolConfig},
		{name: "ErrNilTransactionFunc", got: dbpls.ErrNilTransactionFunc, want: dberr.ErrNilTransactionFunc},
		{name: "ErrTransactionUnsupported", got: dbpls.ErrTransactionUnsupported, want: dberr.ErrTransactionUnsupported},
		{name: "ErrPlaceholderMismatch", got: dbpls.ErrPlaceholderMismatch, want: dberr.ErrPlaceholderMismatch},
		{name: "ErrParamCountMismatch", got: dbpls.ErrParamCountMismatch, want: dberr.ErrPlaceholderMismatch},
		{name: "ErrUnsupportedPagination", got: dbpls.ErrUnsupportedPagination, want: dberr.ErrUnsupportedPagination},
		{name: "ErrInvalidTimeout", got: dbpls.ErrInvalidTimeout, want: dberr.ErrInvalidTimeout},
		{name: "ErrInvalidCount", got: dbpls.ErrInvalidCount, want: dberr.ErrInvalidCount},
		{name: "ErrInvalidCountResult", got: dbpls.ErrInvalidCountResult, want: dberr.ErrInvalidCountResult},
		{name: "ErrMixedPlaceholders", got: dbpls.ErrMixedPlaceholders, want: dberr.ErrMixedPlaceholders},
		{name: "ErrEmptyDSN", got: dbpls.ErrEmptyDSN, want: dberr.ErrEmptyDSN},
		{name: "ErrInvalidDSN", got: dbpls.ErrInvalidDSN, want: dberr.ErrInvalidDSN},
	}
	for _, tc := range pairs {
		if tc.got != tc.want || !errors.Is(tc.got, tc.want) {
			t.Fatalf("%s is not the shared sentinel from internal/dberr", tc.name)
		}
	}
	if dbpls.ErrParamCountMismatch != dbpls.ErrPlaceholderMismatch {
		t.Fatal("ErrParamCountMismatch must be the same sentinel as ErrPlaceholderMismatch")
	}
}

func TestBindParamsPublicConsistencyWithDBUtil(t *testing.T) {
	sqls := []string{
		`SELECT \? FROM t WHERE a = ?`,
		"SELECT 'a\\' ?', \"x?y\", `a?b` /* ? */ -- ?\n WHERE c = ?",
		"SELECT ? /* ? */ -- ?",
	}
	for _, sqlStr := range sqls {
		n := dbutil.CountPlaceholders(sqlStr, "tdengine")
		args := make([]interface{}, n)
		for i := range args {
			args[i] = i + 1
		}
		if _, err := dbpls.BindParams(sqlStr, args...); err != nil {
			t.Fatalf("BindParams(%q) error = %v", sqlStr, err)
		}
		if _, err := dbpls.BindParams(sqlStr, append(args, 99)...); !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("BindParams(%q, extra arg) error = %v, want ErrParamCountMismatch", sqlStr, err)
		}
	}
}

func TestConnectPoolAndTimeoutValidation(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{ConnMaxIdleTimeS: -1}); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
		t.Fatalf("NewTDengineDb(negative idle time) error = %v, want ErrInvalidPoolConfig", err)
	}
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{DSN: "bad", ConnectTimeoutS: maxInt}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
		t.Fatalf("NewTDengineDb(connect timeout overflow) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{DSN: "bad", QueryTimeoutS: maxInt}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
		t.Fatalf("NewTDengineDb(query timeout overflow) error = %v, want ErrInvalidTimeout", err)
	}
	for _, conf := range []*dbpls.ConnectConfig{
		{DeviceName: fakeTDengineDriverName, DSN: "pool-overflow", SkipPing: true, MaxLifetimeS: maxInt},
		{DeviceName: fakeTDengineDriverName, DSN: "pool-overflow", SkipPing: true, ConnMaxIdleTimeS: maxInt},
	} {
		if _, err := dbpls.NewTDengineDb(conf); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
			t.Fatalf("NewTDengineDb(pool overflow %+v) error = %v, want ErrInvalidPoolConfig", conf, err)
		}
	}

	b := &fakeBehavior{}
	dsn := registerFake(t, b)
	db, err := dbpls.NewTDengineDb(&dbpls.ConnectConfig{
		DeviceName:       fakeTDengineDriverName,
		DSN:              dsn,
		SkipPing:         true,
		ConnMaxIdleTimeS: 10,
	})
	if err != nil {
		t.Fatalf("NewTDengineDb(idle time) error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() error = %v", err)
	}
}

func TestClientOwnershipAndOptions(t *testing.T) {
	t.Run("non-owned close keeps db open", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(2)}}},
		}}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db)
		var id int
		if err := ext.QuerySql(&id, `SELECT id FROM t`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if err := ext.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		if err := ext.Close(); err != nil {
			t.Fatalf("repeated Close() error = %v", err)
		}
		closeCount, _ := b.counts()
		if closeCount != 0 {
			t.Fatalf("non-owned Close closed driver connection: %d", closeCount)
		}
		if err := ext.QuerySql(&id, `SELECT id FROM t`); err != nil {
			t.Fatalf("QuerySql() after non-owned Close error = %v", err)
		}
		if id != 2 {
			t.Fatalf("id = %d, want 2", id)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("underlying db.Close() error = %v", err)
		}
	})

	t.Run("owned close closes once", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		owned := dbpls.NewTDengineClientWithDBOwned(db, dbpls.WithDriverName("custom-driver"))
		var id int
		if err := owned.QuerySql(&id, `SELECT id FROM t`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if err := owned.Close(); err != nil {
			t.Fatalf("first Close() error = %v", err)
		}
		if err := owned.Close(); err != nil {
			t.Fatalf("repeated Close() error = %v", err)
		}
		closeCount, _ := b.counts()
		if closeCount != 1 {
			t.Fatalf("owned Close driver count = %d, want 1", closeCount)
		}
		if err := owned.QuerySql(&id, `SELECT id FROM t`); err == nil {
			t.Fatal("QuerySql() after owned Close want error, got nil")
		}
	})

	t.Run("options record driver and query timeout", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"version"}, rows: [][]driver.Value{{"3.0"}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(5)}}},
		}}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db,
			dbpls.WithOwnsDB(false),
			dbpls.WithDriverName("taosRestful"),
			dbpls.WithQueryTimeout(2*time.Second),
			dbpls.WithConnectTimeout(3*time.Second),
		)
		if err := ext.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext() error = %v", err)
		}
		if calls, hasDeadline := b.pingInfo(); calls != 1 || !hasDeadline {
			t.Fatalf("ping calls=%d hasDeadline=%v, want 1 true", calls, hasDeadline)
		}
		var id int
		if err := ext.QuerySql(&id, `SELECT id FROM t`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if id != 5 {
			t.Fatalf("id = %d, want 5", id)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 || queries[0].query != "SELECT SERVER_VERSION()" {
			t.Fatalf("recorded queries = %+v", queries)
		}
		for i, q := range queries {
			if !q.hasDeadline {
				t.Fatalf("query %d missing deadline", i)
			}
		}
		if err := ext.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	})

	t.Run("with db default ping timeout", func(t *testing.T) {
		b := &fakeBehavior{}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db)
		if err := ext.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext() error = %v", err)
		}
		if calls, hasDeadline := b.pingInfo(); calls != 1 || !hasDeadline {
			t.Fatalf("default ping calls=%d hasDeadline=%v, want 1 true", calls, hasDeadline)
		}
		if err := ext.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	})

	t.Run("custom driver name skips query probe", func(t *testing.T) {
		b := &fakeBehavior{}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db, dbpls.WithDriverName("custom-driver"))
		if err := ext.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext() error = %v", err)
		}
		if queries := b.recordedQueries(); len(queries) != 0 {
			t.Fatalf("custom driver executed probe queries: %+v", queries)
		}
		if calls, _ := b.pingInfo(); calls != 1 {
			t.Fatalf("ping calls = %d, want 1", calls)
		}
	})

	t.Run("built-in driver names all probe", func(t *testing.T) {
		for _, driverName := range []string{"taosWS", "taosRestful", "taosSql"} {
			b := &fakeBehavior{queryQueue: []fakeResult{
				{columns: []string{"version"}, rows: [][]driver.Value{{"3.0"}}},
			}}
			dsn := registerFake(t, b)
			db, err := sql.Open(fakeTDengineDriverName, dsn)
			if err != nil {
				t.Fatalf("sql.Open() error = %v", err)
			}
			ext := dbpls.NewTDengineClientWithDBOwned(db, dbpls.WithDriverName(driverName))
			if err := ext.PingContext(context.Background()); err != nil {
				t.Fatalf("%s PingContext() error = %v", driverName, err)
			}
			queries := b.recordedQueries()
			if len(queries) != 1 || queries[0].query != "SELECT SERVER_VERSION()" || !queries[0].hasDeadline {
				t.Fatalf("%s probe queries = %+v", driverName, queries)
			}
			if err := ext.Close(); err != nil {
				t.Fatalf("%s Close() error = %v", driverName, err)
			}
		}
	})

	t.Run("with connect timeout option bounds ping", func(t *testing.T) {
		b := &fakeBehavior{pingWaitCtx: true}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db, dbpls.WithConnectTimeout(20*time.Millisecond))
		start := time.Now()
		err = ext.PingContext(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("PingContext(with connect timeout) error = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("PingContext took too long: %v", time.Since(start))
		}
		if calls, hasDeadline := b.pingInfo(); calls != 1 || !hasDeadline {
			t.Fatalf("ping calls=%d hasDeadline=%v, want 1 true", calls, hasDeadline)
		}
	})
}

func TestBlockingContextPaths(t *testing.T) {
	t.Run("query respects caller deadline", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{{waitCtx: true}}}
		client := newFakeClient(t, b)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		var id int
		start := time.Now()
		err := client.QuerySqlContext(ctx, &id, `SELECT id FROM t`)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("QuerySqlContext(deadline) error = %v, want context.DeadlineExceeded", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("QuerySqlContext(deadline) blocked too long: %v", time.Since(start))
		}
	})

	t.Run("query respects cancellation during wait", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{{waitCtx: true}}}
		client := newFakeClient(t, b)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(10*time.Millisecond, cancel)
		defer cancel()
		var id int
		err := client.QuerySqlContext(ctx, &id, `SELECT id FROM t`)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("QuerySqlContext(cancel) error = %v, want context.Canceled", err)
		}
	})

	t.Run("with query timeout bounds blocking query", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{{waitCtx: true}}}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db, dbpls.WithQueryTimeout(20*time.Millisecond))
		var id int
		err = ext.QuerySqlContext(context.Background(), &id, `SELECT id FROM t`)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("QuerySqlContext(with query timeout) error = %v, want context.DeadlineExceeded", err)
		}
		queries := b.recordedQueries()
		if len(queries) != 1 || !queries[0].hasDeadline {
			t.Fatalf("queries = %+v, want 1 with deadline", queries)
		}
	})

	t.Run("exec respects derived timeout", func(t *testing.T) {
		b := &fakeBehavior{execWaitCtx: true}
		dsn := registerFake(t, b)
		db, err := sql.Open(fakeTDengineDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ext := dbpls.NewTDengineClientWithDB(db, dbpls.WithQueryTimeout(20*time.Millisecond))
		err = ext.ExecSqlContext(context.Background(), `DELETE FROM t`)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ExecSqlContext(timeout) error = %v, want context.DeadlineExceeded", err)
		}
		execs := b.recordedExecQueries()
		if len(execs) != 1 || !execs[0].hasDeadline {
			t.Fatalf("execs = %+v, want 1 with deadline", execs)
		}
	})

	t.Run("driver ignoring context still blocks until response", func(t *testing.T) {
		// 真实 taosWS/taosSql 驱动可能忽略 ctx 或在途 I/O 不可中断；fake 用 delay 模拟
		// 忽略 ctx 的慢响应，验证封装不会在 ctx 到期后立即返回，只能依赖驱动/DSN 超时。
		slowErr := errors.New("slow response")
		b := &fakeBehavior{queryQueue: []fakeResult{{delay: 30 * time.Millisecond, queryErr: slowErr}}}
		client := newFakeClient(t, b)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		defer cancel()
		var id int
		start := time.Now()
		err := client.QuerySqlContext(ctx, &id, `SELECT id FROM t`)
		elapsed := time.Since(start)
		if !errors.Is(err, slowErr) {
			t.Fatalf("QuerySqlContext(ignored ctx) error = %v, want %v", err, slowErr)
		}
		if elapsed < 25*time.Millisecond {
			t.Fatalf("QuerySqlContext(ignored ctx) returned too early: %v", elapsed)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Now().Before(deadline) {
			t.Fatalf("ctx deadline should have elapsed: deadline=%v ok=%v", deadline, ok)
		}
	})
}

type publicNamedInt int
type publicNamedBytes []byte

type publicFailingValuer struct{ err error }

func (v publicFailingValuer) Value() (driver.Value, error) { return nil, v.err }

func TestBindParamsPublicEnhancedTypes(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	valuerErr := errors.New("public valuer failed")
	cases := []struct {
		name string
		arg  interface{}
		want string
	}{
		{name: "named int", arg: publicNamedInt(-3), want: "SELECT -3"},
		{name: "named bytes", arg: publicNamedBytes("xy"), want: "SELECT 'xy'"},
		{name: "sql raw bytes", arg: sql.RawBytes("raw"), want: "SELECT 'raw'"},
		{name: "json number", arg: json.Number("42"), want: "SELECT '42'"},
		{name: "nil bytes", arg: []byte(nil), want: "SELECT NULL"},
		{name: "nil named bytes", arg: publicNamedBytes(nil), want: "SELECT NULL"},
		{name: "uint64 max", arg: uint64(7), want: "SELECT 7"},
		{name: "time", arg: now, want: "SELECT '2026-01-02T03:04:05Z'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := dbpls.BindParams("SELECT ?", tc.arg)
			if err != nil {
				t.Fatalf("BindParams() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("BindParams() = %q, want %q", got, tc.want)
			}
		})
	}
	for _, arg := range []interface{}{uint64(math.MaxInt64) + 1, uintptr(1), []int{1}} {
		if _, err := dbpls.BindParams("SELECT ?", arg); !errors.Is(err, dbpls.ErrUnsupportedParamType) {
			t.Fatalf("BindParams(%T) error = %v, want ErrUnsupportedParamType", arg, err)
		}
	}
	_, err := dbpls.BindParams("SELECT ?", publicFailingValuer{err: valuerErr})
	if !errors.Is(err, dbpls.ErrUnsupportedParamType) || !errors.Is(err, valuerErr) {
		t.Fatalf("BindParams(failing valuer) error = %v, want ErrUnsupportedParamType and %v", err, valuerErr)
	}
}
