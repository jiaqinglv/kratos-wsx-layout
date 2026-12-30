package tdengine

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
)

func TestTDengineDriver(t *testing.T) {
	cases := []struct {
		name         string
		dataBaseType string
		deviceName   string
		want         string
	}{
		{name: "defaults", want: "taosWS"},
		{name: "empty type custom device", deviceName: "custom", want: "custom"},
		{name: "tdengine default device", dataBaseType: string(DB_TDengine), want: "taosWS"},
		{name: "tdengine custom device", dataBaseType: string(DB_TDengine), deviceName: "taosRestful", want: "taosRestful"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tdengineDriver(tc.dataBaseType, tc.deviceName)
			if err != nil {
				t.Fatalf("tdengineDriver() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("tdengineDriver() = %q, want %q", got, tc.want)
			}
		})
	}

	if _, err := tdengineDriver("mysql", ""); !errors.Is(err, ErrUnsupportedDBType) {
		t.Fatalf("tdengineDriver(mysql) error = %v, want ErrUnsupportedDBType", err)
	}
}

func TestNewTDengineDbConfigValidation(t *testing.T) {
	if _, err := NewTDengineDb(nil); !errors.Is(err, ErrNilConfig) {
		t.Fatalf("NewTDengineDb(nil) error = %v, want ErrNilConfig", err)
	}

	negativeCases := []*ConnectConfig{
		{MaxIdleConns: -1},
		{MaxOpenConns: -1},
		{MaxLifetimeS: -1},
	}
	for _, conf := range negativeCases {
		if _, err := NewTDengineDb(conf); !errors.Is(err, ErrInvalidPoolConfig) {
			t.Fatalf("NewTDengineDb(negative pool %+v) error = %v, want ErrInvalidPoolConfig", conf, err)
		}
	}

	if _, err := NewTDengineDb(&ConnectConfig{DataBaseType: "mysql", DSN: "dsn"}); !errors.Is(err, ErrUnsupportedDBType) {
		t.Fatalf("NewTDengineDb(mysql) error = %v, want ErrUnsupportedDBType", err)
	}

	if _, err := NewTDengineDb(&ConnectConfig{
		DataBaseType: string(DB_TDengine),
		DeviceName:   "dbpls-tdengine-missing-driver",
		DSN:          "dsn",
	}); err == nil {
		t.Fatal("NewTDengineDb(unknown driver) want error, got nil")
	}

	// 空数据库类型默认 tdengine，仍会因未知驱动在 sql.Open 阶段失败。
	if _, err := NewTDengineDb(&ConnectConfig{
		DeviceName: "dbpls-tdengine-missing-driver",
		DSN:        "dsn",
	}); err == nil {
		t.Fatal("NewTDengineDb(default type, unknown driver) want error, got nil")
	}
}

func TestUnsupportedPaginationClause(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want bool
	}{
		{name: "limit", sql: "SELECT * FROM t LIMIT 1", want: true},
		{name: "limit lower", sql: "select * from t limit 1", want: true},
		{name: "offset", sql: "SELECT * FROM t OFFSET 1", want: true},
		{name: "union", sql: "SELECT a FROM t UNION SELECT b FROM u", want: true},
		{name: "partition by", sql: "SELECT * FROM t PARTITION BY id", want: true},
		{name: "partition block comment", sql: "SELECT * FROM t PARTITION /* c */ BY id", want: true},
		{name: "partition line comment", sql: "SELECT * FROM t PARTITION -- c\n BY id", want: true},
		{name: "partition to end", sql: "SELECT * FROM t PARTITION", want: false},
		{name: "partition not by", sql: "SELECT partition FROM t", want: false},
		{name: "partition prefix word", sql: "SELECT partitionx FROM t", want: false},
		{name: "nested clauses", sql: "SELECT * FROM (SELECT * FROM t LIMIT 1 PARTITION BY x UNION SELECT 1) x", want: false},
		{name: "quoted clauses", sql: "SELECT 'LIMIT', \"OFFSET\", `UNION` FROM t", want: false},
		{name: "line comment clause", sql: "SELECT 1 -- LIMIT 1\n FROM t", want: false},
		{name: "block comment clause", sql: "SELECT 1 /* LIMIT 1 */ FROM t", want: false},
		{name: "unmatched paren", sql: "SELECT ) FROM t", want: false},
		{name: "identifier in paren", sql: "SELECT (LIMIT) FROM t", want: false},
		{name: "non keyword", sql: "SELECT union_all, party FROM t", want: false},
		{name: "for update", sql: "SELECT * FROM t FOR UPDATE", want: true},
		{name: "for share", sql: "SELECT * FROM t FOR SHARE", want: true},
		{name: "lock in share mode", sql: "SELECT * FROM t LOCK IN SHARE MODE", want: true},
		{name: "option clause", sql: "SELECT * FROM t OPTION (MAXDOP 1)", want: true},
		{name: "for update in string", sql: "SELECT 'FOR UPDATE' FROM t", want: false},
		{name: "for update in comment", sql: "SELECT * FROM t -- FOR UPDATE", want: false},
		{name: "for update in subquery", sql: "SELECT * FROM (SELECT * FROM t FOR UPDATE) x", want: false},
		{name: "update column", sql: "SELECT update FROM t", want: false},
		{name: "offset column", sql: "SELECT offset FROM t", want: false},
		{name: "limit alias", sql: "SELECT id AS limit FROM t", want: false},
		{name: "where offset", sql: "SELECT * FROM t WHERE offset = 1", want: false},
		{name: "where limit rhs", sql: "SELECT * FROM t WHERE a = limit", want: false},
		{name: "for something", sql: "SELECT * FROM t FOR something", want: false},
		{name: "lock column", sql: "SELECT lock FROM t", want: false},
		{name: "option projection", sql: "SELECT option (x) FROM t", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := sqlcontract.CheckUnsupportedPageClauses(tc.sql, "tdengine", "UNION", "PARTITION BY")
			if got := err != nil; got != tc.want {
				t.Fatalf("CheckUnsupportedPageClauses(%q) = %v, want error %v", tc.sql, err, tc.want)
			}
			if err != nil && !errors.Is(err, ErrUnsupportedPagination) {
				t.Fatalf("CheckUnsupportedPageClauses(%q) error = %v, want ErrUnsupportedPagination", tc.sql, err)
			}
		})
	}
}

const unitFakeDriverName = "dbpls-tdengine-unit-fake"

var (
	unitFakeRegistry sync.Map
	unitFakeSeq      atomic.Int64
)

func init() {
	sql.Register(unitFakeDriverName, unitFakeDriver{})
}

type unitBehavior struct {
	pingErr    error
	queryErr   error
	rows       [][]driver.Value
	rowErr     error
	queries    []string
	pingDelay  time.Duration
	queryDelay time.Duration
	pingCtx    context.Context
	queryCtx   context.Context
	rowsClosed int
}

type unitFakeDriver struct{}

func (unitFakeDriver) Open(name string) (driver.Conn, error) {
	v, ok := unitFakeRegistry.Load(name)
	if !ok {
		return nil, fmt.Errorf("unknown unit fake dsn %q", name)
	}
	return &unitFakeConn{b: v.(*unitBehavior)}, nil
}

type unitFakeConn struct {
	b *unitBehavior
}

func (c *unitFakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *unitFakeConn) Close() error { return nil }

func (c *unitFakeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func (c *unitFakeConn) Ping(ctx context.Context) error {
	c.b.pingCtx = ctx
	if c.b.pingDelay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.b.pingDelay):
		}
	}
	return c.b.pingErr
}

func (c *unitFakeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.b.queries = append(c.b.queries, query)
	c.b.queryCtx = ctx
	if c.b.queryDelay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.b.queryDelay):
		}
	}
	if len(args) != 0 {
		return nil, fmt.Errorf("unexpected args: %d", len(args))
	}
	if c.b.queryErr != nil {
		return nil, c.b.queryErr
	}
	return &unitFakeRows{b: c.b, rows: c.b.rows, rowErr: c.b.rowErr}, nil
}

type unitFakeRows struct {
	b      *unitBehavior
	rows   [][]driver.Value
	idx    int
	rowErr error
}

func (r *unitFakeRows) Columns() []string { return []string{"value"} }
func (r *unitFakeRows) Close() error {
	if r.b != nil {
		r.b.rowsClosed++
	}
	return nil
}

func (r *unitFakeRows) Next(dest []driver.Value) error {
	if r.idx < len(r.rows) {
		row := r.rows[r.idx]
		r.idx++
		for i := range dest {
			if i < len(row) {
				dest[i] = row[i]
			}
		}
		return nil
	}
	if r.rowErr != nil {
		err := r.rowErr
		r.rowErr = nil
		return err
	}
	return io.EOF
}

func registerUnitFake(t *testing.T, b *unitBehavior) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("unit-fake-%d", unitFakeSeq.Add(1))
	unitFakeRegistry.Store(dsn, b)
	t.Cleanup(func() { unitFakeRegistry.Delete(dsn) })
	db, err := sql.Open(unitFakeDriverName, dsn)
	if err != nil {
		t.Fatalf("sql.Open(unit fake) error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPingWithProbe(t *testing.T) {
	pingErr := errors.New("ping failed")
	db := registerUnitFake(t, &unitBehavior{pingErr: pingErr})
	if err := PingWithProbe(context.Background(), db, "taosWS", time.Second); !errors.Is(err, pingErr) {
		t.Fatalf("PingWithProbe(ping error) = %v, want %v", err, pingErr)
	}

	queryErr := errors.New("query failed")
	b := &unitBehavior{queryErr: queryErr}
	db = registerUnitFake(t, b)
	if err := PingWithProbe(context.Background(), db, "custom-driver", time.Second); err != nil {
		t.Fatalf("PingWithProbe(custom driver) = %v, want nil", err)
	}
	if len(b.queries) != 0 {
		t.Fatalf("custom driver probe queries = %v, want empty", b.queries)
	}

	for _, driverName := range []string{"taosWS", "taosRestful", "taosSql"} {
		probeErr := errors.New("probe failed for " + driverName)
		db = registerUnitFake(t, &unitBehavior{queryErr: probeErr})
		if err := PingWithProbe(context.Background(), db, driverName, time.Second); !errors.Is(err, probeErr) {
			t.Fatalf("PingWithProbe(%s query error) = %v, want %v", driverName, err, probeErr)
		}

		b = &unitBehavior{rows: [][]driver.Value{{int64(1)}}}
		db = registerUnitFake(t, b)
		if err := PingWithProbe(context.Background(), db, driverName, time.Second); err != nil {
			t.Fatalf("PingWithProbe(%s success) = %v, want nil", driverName, err)
		}
		if len(b.queries) != 1 || b.queries[0] != serverVersionProbeSQL {
			t.Fatalf("%s probe queries = %v", driverName, b.queries)
		}
	}

	rowErr := errors.New("row failed")
	db = registerUnitFake(t, &unitBehavior{rowErr: rowErr})
	if err := PingWithProbe(context.Background(), db, "taosWS", time.Second); !errors.Is(err, rowErr) {
		t.Fatalf("PingWithProbe(rows error) = %v, want %v", err, rowErr)
	}

	// timeout <= 0 时回退到默认 5 秒超时。
	db = registerUnitFake(t, &unitBehavior{})
	if err := PingWithProbe(context.Background(), db, "taosWS", 0); err != nil {
		t.Fatalf("PingWithProbe(default timeout) = %v, want nil", err)
	}
	if err := PingWithProbe(nil, db, "taosWS", time.Second); !errors.Is(err, ErrNilContext) {
		t.Fatalf("PingWithProbe(nil ctx) = %v, want ErrNilContext", err)
	}
	if err := PingWithProbe(context.Background(), nil, "taosWS", time.Second); !errors.Is(err, ErrNilDB) {
		t.Fatalf("PingWithProbe(nil db) = %v, want ErrNilDB", err)
	}

	// Ping 与查询探针共享同一个 probeCtx：Ping 消耗部分超时后查询阶段应复用剩余 deadline。
	shared := &unitBehavior{pingDelay: 30 * time.Millisecond, queryDelay: 30 * time.Millisecond}
	db = registerUnitFake(t, shared)
	err := PingWithProbe(context.Background(), db, "taosWS", 45*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PingWithProbe(shared probe timeout) = %v, want context.DeadlineExceeded", err)
	}
	if shared.pingCtx == nil || shared.queryCtx == nil {
		t.Fatalf("PingWithProbe did not invoke ping/query: ping=%v query=%v", shared.pingCtx, shared.queryCtx)
	}
	pingDeadline, _ := shared.pingCtx.Deadline()
	queryDeadline, _ := shared.queryCtx.Deadline()
	if !pingDeadline.Equal(queryDeadline) {
		t.Fatalf("PingWithProbe used different deadlines: ping=%v query=%v", pingDeadline, queryDeadline)
	}
}

func TestPingWithProbeCloseDeadlineAndCanceled(t *testing.T) {
	t.Run("probe rows closed", func(t *testing.T) {
		b := &unitBehavior{rows: [][]driver.Value{{int64(1)}}}
		db := registerUnitFake(t, b)
		if err := PingWithProbe(context.Background(), db, "taosWS", time.Second); err != nil {
			t.Fatalf("PingWithProbe() error = %v", err)
		}
		if b.rowsClosed != 1 {
			t.Fatalf("probe rowsClosed = %d, want 1", b.rowsClosed)
		}
	})

	t.Run("default timeout is about five seconds", func(t *testing.T) {
		for _, timeout := range []time.Duration{0, -time.Second} {
			b := &unitBehavior{rows: [][]driver.Value{{int64(1)}}}
			db := registerUnitFake(t, b)
			before := time.Now()
			if err := PingWithProbe(context.Background(), db, "taosWS", timeout); err != nil {
				t.Fatalf("PingWithProbe(timeout=%v) error = %v", timeout, err)
			}
			if b.pingCtx == nil {
				t.Fatal("PingWithProbe did not record ping context")
			}
			deadline, ok := b.pingCtx.Deadline()
			if !ok {
				t.Fatal("PingWithProbe missing deadline")
			}
			if d := deadline.Sub(before); d < 4*time.Second || d > 6*time.Second {
				t.Fatalf("PingWithProbe(timeout=%v) deadline delta = %v, want ~5s", timeout, d)
			}
		}
	})

	t.Run("already canceled context", func(t *testing.T) {
		b := &unitBehavior{}
		db := registerUnitFake(t, b)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := PingWithProbe(ctx, db, "taosWS", time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("PingWithProbe(canceled ctx) error = %v, want context.Canceled", err)
		}
	})

	t.Run("WithConnectTimeout non-positive falls back to default", func(t *testing.T) {
		for _, timeout := range []time.Duration{0, -time.Second} {
			b := &unitBehavior{}
			db := registerUnitFake(t, b)
			tc := NewTDengineClientWithDB(db, WithDriverName("custom-driver"), WithConnectTimeout(timeout))
			before := time.Now()
			if err := tc.PingContext(context.Background()); err != nil {
				t.Fatalf("PingContext(connectTimeout=%v) error = %v", timeout, err)
			}
			if b.pingCtx == nil {
				t.Fatal("PingContext did not record ping context")
			}
			deadline, ok := b.pingCtx.Deadline()
			if !ok {
				t.Fatal("PingContext missing deadline")
			}
			if d := deadline.Sub(before); d < 4*time.Second || d > 6*time.Second {
				t.Fatalf("PingContext(connectTimeout=%v) deadline delta = %v, want ~5s", timeout, d)
			}
		}
	})
}

func TestNewTDengineDbDSNSeamInjectionAndPreservation(t *testing.T) {
	oldOpen := openTDengineDB
	defer func() { openTDengineDB = oldOpen }()

	var gotDriver, gotDSN string
	b := &unitBehavior{}
	fakeDB := registerUnitFake(t, b)
	openTDengineDB = func(driverName, dsn string) (*sql.DB, error) {
		gotDriver, gotDSN = driverName, dsn
		return fakeDB, nil
	}

	if _, err := NewTDengineDb(&ConnectConfig{
		DSN:             "root:taosdata@ws(host:6041)/db",
		SkipPing:        true,
		ConnectTimeoutS: 2,
		QueryTimeoutS:   3,
	}); err != nil {
		t.Fatalf("NewTDengineDb(inject) error = %v", err)
	}
	if gotDriver != "taosWS" {
		t.Fatalf("sql.Open driver = %q, want taosWS", gotDriver)
	}
	if want := "root:taosdata@ws(host:6041)/db?readTimeout=3s&writeTimeout=3s"; gotDSN != want {
		t.Fatalf("sql.Open dsn = %q, want %q", gotDSN, want)
	}

	gotDriver, gotDSN = "", ""
	if _, err := NewTDengineDb(&ConnectConfig{
		DSN:             "user@ws(host:6041)/db?readTimeout=10s&writeTimeout",
		SkipPing:        true,
		ConnectTimeoutS: 2,
		QueryTimeoutS:   3,
	}); err != nil {
		t.Fatalf("NewTDengineDb(preserve) error = %v", err)
	}
	if want := "user@ws(host:6041)/db?readTimeout=10s&writeTimeout&writeTimeout=3s"; gotDSN != want {
		t.Fatalf("sql.Open dsn = %q, want %q", gotDSN, want)
	}
}
