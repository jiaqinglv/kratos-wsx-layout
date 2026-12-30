package iotdb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iotdbdriver "github.com/apache/iotdb-client-go/v2/database"
	iotdbdrv "github.com/apache/iotdb-client-go/v2/database/driver"
	dbpls "kratos-wsx-layout/internal/pkg/database/iotdb"
	"kratos-wsx-layout/internal/pkg/database/sqlscan"
)

const fakeDriverName = "dbpls-iotdb-fake-driver"

var (
	fakeRegistry sync.Map
	fakeSeq      atomic.Int64
)

func init() {
	sql.Register(fakeDriverName, fakeDriver{})
}

type iotdbUser struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Age  int    `json:"age"`
}

type scanText struct {
	Value string
}

func (s *scanText) Scan(src any) error {
	switch v := src.(type) {
	case string:
		s.Value = v
	case []byte:
		s.Value = string(v)
	case nil:
		s.Value = ""
	default:
		return fmt.Errorf("unsupported scan type %T", src)
	}
	return nil
}

type fakeResult struct {
	columns  []string
	rows     [][]driver.Value
	queryErr error
	rowErr   error
	started  chan struct{}
	block    chan struct{}
}

type recordedQuery struct {
	query       string
	args        []any
	argNames    []string
	hasDeadline bool
}

type fakeBehavior struct {
	mu         sync.Mutex
	pingErr    error
	execErr    error
	queryDelay time.Duration
	queue      []fakeResult
	queries    []recordedQuery
	execs      []recordedQuery
	rowsClosed int
}

func validateFakeArgs(query string, args []driver.NamedValue) error {
	for i, arg := range args {
		if arg.Ordinal != i+1 {
			return fmt.Errorf("fake: arg %d has ordinal %d", i, arg.Ordinal)
		}
	}
	return nil
}

func (b *fakeBehavior) waitQuery(ctx context.Context) error {
	b.mu.Lock()
	delay := b.queryDelay
	b.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func (b *fakeBehavior) peekStarted() (fakeResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queue) == 0 {
		return fakeResult{}, false
	}
	return b.queue[0], true
}

func (b *fakeBehavior) peekBlock() (fakeResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queue) == 0 {
		return fakeResult{}, false
	}
	return b.queue[0], true
}

func (b *fakeBehavior) popResult() (fakeResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queue) == 0 {
		return fakeResult{}, false
	}
	res := b.queue[0]
	b.queue = b.queue[1:]
	return res, true
}

func (b *fakeBehavior) recordQuery(q string, args []driver.NamedValue, deadline bool) {
	values := make([]any, len(args))
	names := make([]string, len(args))
	for i, a := range args {
		values[i] = a.Value
		names[i] = a.Name
	}
	b.mu.Lock()
	b.queries = append(b.queries, recordedQuery{query: q, args: values, argNames: names, hasDeadline: deadline})
	b.mu.Unlock()
}

func (b *fakeBehavior) recordExec(q string, args []driver.NamedValue, deadline bool) {
	values := make([]any, len(args))
	names := make([]string, len(args))
	for i, a := range args {
		values[i] = a.Value
		names[i] = a.Name
	}
	b.mu.Lock()
	b.execs = append(b.execs, recordedQuery{query: q, args: values, argNames: names, hasDeadline: deadline})
	b.mu.Unlock()
}

func (b *fakeBehavior) getQueries() []recordedQuery {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]recordedQuery, len(b.queries))
	copy(out, b.queries)
	return out
}

func (b *fakeBehavior) getExecs() []recordedQuery {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]recordedQuery, len(b.execs))
	copy(out, b.execs)
	return out
}

func (b *fakeBehavior) closedRows() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rowsClosed
}

type fakeDriver struct{}

func (fakeDriver) Open(name string) (driver.Conn, error) {
	v, ok := fakeRegistry.Load(name)
	if !ok {
		return nil, fmt.Errorf("unknown fake dsn %q", name)
	}
	return &fakeConn{b: v.(*fakeBehavior)}, nil
}

type fakeConn struct {
	b *fakeBehavior
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *fakeConn) Close() error { return nil }

func (c *fakeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func (c *fakeConn) CheckNamedValue(nv *driver.NamedValue) error {
	switch nv.Value.(type) {
	case iotdbdrv.NamedValue, iotdbdrv.NamedDateValue:
		return nil
	}
	v, err := driver.DefaultParameterConverter.ConvertValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = v
	return nil
}

func (c *fakeConn) Ping(context.Context) error {
	c.b.mu.Lock()
	err := c.b.pingErr
	c.b.mu.Unlock()
	return err
}

func (c *fakeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := validateFakeArgs(query, args); err != nil {
		return nil, err
	}
	_, hasDeadline := ctx.Deadline()
	c.b.recordQuery(query, args, hasDeadline)
	if res, ok := c.b.peekStarted(); ok && res.started != nil {
		close(res.started)
	}
	if res, ok := c.b.peekBlock(); ok && res.block != nil {
		select {
		case <-res.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := c.b.waitQuery(ctx); err != nil {
		return nil, err
	}
	res, ok := c.b.popResult()
	if !ok {
		return nil, errors.New("no fake response")
	}
	if res.queryErr != nil {
		return nil, res.queryErr
	}
	return &fakeRows{columns: res.columns, rows: res.rows, rowErr: res.rowErr, b: c.b}, nil
}

func (c *fakeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := validateFakeArgs(query, args); err != nil {
		return nil, err
	}
	_, hasDeadline := ctx.Deadline()
	c.b.recordExec(query, args, hasDeadline)
	if err := c.b.waitQuery(ctx); err != nil {
		return nil, err
	}
	c.b.mu.Lock()
	err := c.b.execErr
	c.b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return driver.RowsAffected(1), nil
}

type fakeRows struct {
	columns     []string
	rows        [][]driver.Value
	idx         int
	rowErr      error
	errReturned bool
	b           *fakeBehavior
}

func (r *fakeRows) Columns() []string { return r.columns }

func (r *fakeRows) Close() error {
	r.b.mu.Lock()
	r.b.rowsClosed++
	r.b.mu.Unlock()
	return nil
}

func (r *fakeRows) Next(dest []driver.Value) error {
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
	if r.rowErr != nil && !r.errReturned {
		r.errReturned = true
		return r.rowErr
	}
	return io.EOF
}

func newFakeClient(t *testing.T, b *fakeBehavior, mutate ...func(*dbpls.ConnectConfig)) *dbpls.IoTDBClient {
	t.Helper()
	dsn := fmt.Sprintf("fake-%d", fakeSeq.Add(1))
	fakeRegistry.Store(dsn, b)
	t.Cleanup(func() {
		fakeRegistry.Delete(dsn)
	})
	conf := &dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_IoTDB),
		DeviceName:   fakeDriverName,
		DSN:          dsn,
	}
	for _, fn := range mutate {
		fn(conf)
	}
	client, err := dbpls.NewIoTDBClient(conf)
	if err != nil {
		t.Fatalf("NewIoTDBClient(fake) error = %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})
	return client
}

func TestNewIoTDBConfigErrors(t *testing.T) {
	if _, err := dbpls.NewIoTDBDb(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("NewIoTDBDb(nil) error = %v, want ErrNilConfig", err)
	}
	if _, err := dbpls.NewIoTDBClient(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("NewIoTDBClient(nil) error = %v, want ErrNilConfig", err)
	}
	for _, conf := range []*dbpls.ConnectConfig{
		{DataBaseType: string(dbpls.DB_IoTDB), DSN: "dsn", MaxIdleConns: -1},
		{DataBaseType: string(dbpls.DB_IoTDB), DSN: "dsn", MaxOpenConns: -1},
		{DataBaseType: string(dbpls.DB_IoTDB), DSN: "dsn", MaxLifetimeS: -1},
		{DataBaseType: string(dbpls.DB_IoTDB), DSN: "dsn", ConnMaxIdleTimeS: -1},
	} {
		if _, err := dbpls.NewIoTDBDb(conf); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
			t.Fatalf("NewIoTDBDb(pool) error = %v, want ErrInvalidPoolConfig", err)
		}
	}
	for _, conf := range []*dbpls.ConnectConfig{
		{DataBaseType: string(dbpls.DB_IoTDB), DSN: "dsn", ConnectTimeoutS: -1},
		{DataBaseType: string(dbpls.DB_IoTDB), DSN: "dsn", QueryTimeoutS: -1},
	} {
		if _, err := dbpls.NewIoTDBDb(conf); !errors.Is(err, dbpls.ErrInvalidTimeout) {
			t.Fatalf("NewIoTDBDb(timeout) error = %v, want ErrInvalidTimeout", err)
		}
	}
	if _, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{
		DataBaseType: "mysql",
		DSN:          "dsn",
	}); !errors.Is(err, dbpls.ErrUnsupportedDBType) {
		t.Fatalf("NewIoTDBDb(unsupported) error = %v, want ErrUnsupportedDBType", err)
	}
	if _, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_IoTDB),
		DSN:          "",
	}); !errors.Is(err, dbpls.ErrEmptyDSN) {
		t.Fatalf("NewIoTDBDb(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_IoTDB),
		DeviceName:   "dbpls-iotdb-missing-driver",
		DSN:          "dsn",
	}); err == nil {
		t.Fatal("NewIoTDBDb(missing driver) want error, got nil")
	}
}

func TestNewIoTDBDefaultDriverAndPingError(t *testing.T) {
	found := false
	for _, name := range sql.Drivers() {
		if name == "iotdb" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("default iotdb driver is not registered")
	}
	_, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{DSN: "://"})
	if !errors.Is(err, dbpls.ErrInvalidDSN) || !strings.HasPrefix(err.Error(), "dbpls: invalid dsn: ") {
		t.Fatalf("NewIoTDBDb(default driver bad dsn) error = %v, want invalid iotdb dsn", err)
	}

	b := &fakeBehavior{}
	dsn := fmt.Sprintf("fake-%d", fakeSeq.Add(1))
	fakeRegistry.Store(dsn, b)
	t.Cleanup(func() { fakeRegistry.Delete(dsn) })
	// DataBaseType 为空默认 iotdb。
	client, err := dbpls.NewIoTDBClient(&dbpls.ConnectConfig{
		DeviceName:       fakeDriverName,
		DSN:              dsn,
		MaxIdleConns:     1,
		MaxOpenConns:     2,
		MaxLifetimeS:     10,
		ConnMaxIdleTimeS: 5,
	})
	if err != nil {
		t.Fatalf("NewIoTDBClient(default type) error = %v", err)
	}
	if client.DataBase == nil {
		t.Fatal("NewIoTDBClient() DataBase is nil")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Ping 失败返回包装错误。
	bFail := &fakeBehavior{pingErr: errors.New("ping failed")}
	dsnFail := fmt.Sprintf("fake-%d", fakeSeq.Add(1))
	fakeRegistry.Store(dsnFail, bFail)
	t.Cleanup(func() { fakeRegistry.Delete(dsnFail) })
	_, err = dbpls.NewIoTDBDb(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_IoTDB),
		DeviceName:   fakeDriverName,
		DSN:          dsnFail,
	})
	if err == nil || !strings.HasPrefix(err.Error(), "ping iotdb: ") || !strings.Contains(err.Error(), "ping failed") {
		t.Fatalf("NewIoTDBDb(ping error) error = %v, want wrapped ping failed", err)
	}
}

func TestNewIoTDBDSNValidation(t *testing.T) {
	badDSNs := []string{
		"://",
		"http://127.0.0.1:6667",
		"iotdb://",
		"iotdb://:6667",
		"iotdb://127.0.0.1",
		"iotdb://127.0.0.1:abc",
		"iotdb://127.0.0.1:0",
		"iotdb://127.0.0.1:70000",
		"iotdb://host1:6667,badhost",
		"iotdb://root:root@127.0.0.1:6667?fetch_size=abc",
		"iotdb://root:root@127.0.0.1:6667?fetch_size=0",
		"iotdb://root:root@127.0.0.1:6667?fetch_size=-1",
		"iotdb://root:root@127.0.0.1:6667?connect_retry_max=xyz",
		"iotdb://root:root@127.0.0.1:6667?connect_retry_max=-1",
		"iotdb://root:root@127.0.0.1:6667?time_zone=NoSuch/Zone",
		"iotdb://root:root@127.0.0.1:6667?unknown=1",
		"iotdb://root:root@127.0.0.1:6667?fetch_size=%zz",
	}
	for _, dsn := range badDSNs {
		_, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{DSN: dsn})
		if !errors.Is(err, dbpls.ErrInvalidDSN) || !strings.HasPrefix(err.Error(), "dbpls: invalid dsn: ") {
			t.Fatalf("NewIoTDBDb(dsn=%q) error = %v, want invalid iotdb dsn", dsn, err)
		}
	}
	// 合法 DSN 的格式校验在 iotdb 包内部单测中直接调用 validateIoTDBDSN 覆盖，
	// 避免对真实 localhost 端口发起拨号。
}

func TestQuerySqlValidationAndNormalization(t *testing.T) {
	var nilClient *dbpls.IoTDBClient
	if err := nilClient.QuerySql(&[]iotdbUser{}, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("QuerySql(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).QuerySql(&[]iotdbUser{}, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("QuerySql(nil db) error = %v, want ErrNilDB", err)
	}

	b := &fakeBehavior{queue: []fakeResult{{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}}}
	client := newFakeClient(t, b)

	if err := client.QuerySql(nil, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("QuerySql(nil dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.QuerySql(iotdbUser{}, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("QuerySql(non-pointer dest) error = %v, want ErrNilDestination", err)
	}
	var nilDest *[]iotdbUser
	if err := client.QuerySql(nilDest, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("QuerySql(nil pointer dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.QuerySql(&[]iotdbUser{}, "  ; -- comment\n"); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("QuerySql(empty) error = %v, want ErrEmptySQL", err)
	}
	if err := client.QuerySql(&[]iotdbUser{}, `SELECT id FROM root.t WHERE age >= ?; -- tail`, 20); err != nil {
		t.Fatalf("QuerySql(normalize) error = %v", err)
	}
	queries := b.getQueries()
	if len(queries) != 1 {
		t.Fatalf("queries len = %d, want 1", len(queries))
	}
	if queries[0].query != `SELECT id FROM root.t WHERE age >= ?` {
		t.Fatalf("normalized query = %q", queries[0].query)
	}
	if !reflect.DeepEqual(queries[0].args, []any{int64(20)}) {
		t.Fatalf("args = %#v, want [20]", queries[0].args)
	}
	if queries[0].hasDeadline {
		t.Fatal("query without timeout has deadline")
	}
	if b.closedRows() == 0 {
		t.Fatal("QuerySql did not close rows")
	}

	// 查询错误。
	bErr := &fakeBehavior{queue: []fakeResult{{queryErr: errors.New("query failed")}}}
	clientErr := newFakeClient(t, bErr)
	if err := clientErr.QuerySql(&[]iotdbUser{}, `SELECT id FROM root.t`); err == nil || err.Error() != "query failed" {
		t.Fatalf("QuerySql(query error) error = %v, want query failed", err)
	}

	// 入口按公共契约校验占位符数量：参数过少/过多统一返回共享 sentinel。
	bBind := &fakeBehavior{}
	clientBind := newFakeClient(t, bBind)
	for name, err := range map[string]error{
		"QuerySql too few":  clientBind.QuerySql(&[]iotdbUser{}, `SELECT id FROM root.t WHERE age >= ?`),
		"QuerySql too many": clientBind.QuerySql(&[]iotdbUser{}, `SELECT id FROM root.t`, 1),
		"ExecSql too many":  clientBind.ExecSql(`DELETE FROM root.t`, 1),
	} {
		if !errors.Is(err, dbpls.ErrPlaceholderMismatch) || !errors.Is(err, dbpls.ErrParamCountMismatch) {
			t.Fatalf("%s error = %v, want ErrPlaceholderMismatch", name, err)
		}
	}
	if got := len(bBind.getQueries()) + len(bBind.getExecs()); got != 0 {
		t.Fatalf("mismatch executed %d operations, want 0", got)
	}

	// 驱动词法只识别单引号字符串与注释：反引号/双引号内的 ? 仍按占位符计数；
	// \? 在普通状态视为转义字面量，不计入占位符。
	bQuote := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(2)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(4)}}},
	}}
	clientQuote := newFakeClient(t, bQuote)
	var quotedIDs []int
	if err := clientQuote.QuerySql(&quotedIDs, "SELECT `a?b` FROM root.t WHERE age >= ?", 20, 1); err != nil {
		t.Fatalf("QuerySql(backtick placeholder) error = %v", err)
	}
	if err := clientQuote.QuerySql(&quotedIDs, "SELECT `a?b` FROM root.t WHERE age >= ?", 20); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("QuerySql(backtick missing arg) error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := clientQuote.QuerySql(&quotedIDs, `SELECT "a?b" FROM root.t`, 1); err != nil {
		t.Fatalf("QuerySql(double quote placeholder) error = %v", err)
	}
	if err := clientQuote.QuerySql(&quotedIDs, `SELECT id FROM root.t WHERE x = \?`); err != nil {
		t.Fatalf("QuerySql(escaped ?) error = %v", err)
	}
	if err := clientQuote.QuerySql(&quotedIDs, `SELECT id FROM root.t WHERE x = \?`, 1); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("QuerySql(escaped ? extra arg) error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := clientQuote.QuerySql(&quotedIDs, `SELECT id FROM root.t WHERE x = \? AND y = ?`, 1); err != nil {
		t.Fatalf("QuerySql(escaped + positional) error = %v", err)
	}
	quoteQueries := bQuote.getQueries()
	if len(quoteQueries) != 4 || !strings.Contains(quoteQueries[0].query, "`a?b`") {
		t.Fatalf("quote queries = %#v", quoteQueries)
	}
	if err := clientQuote.QuerySql(&quotedIDs, "SELECT `a?b` FROM root.t"); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("QuerySql(backtick missing arg) error = %v, want ErrPlaceholderMismatch", err)
	}

	// ? 与原生 $N 混用统一返回共享 sentinel，不执行查询。
	bMixed := &fakeBehavior{}
	clientMixed := newFakeClient(t, bMixed)
	if err := clientMixed.QuerySql(&quotedIDs, `SELECT id FROM root.t WHERE age = ? AND name = $1`, 20); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("QuerySql(mixed 1 arg) error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := clientMixed.ExecSql(`DELETE FROM root.t WHERE age = ? AND name = $1`, 20, "a"); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("ExecSql(mixed 2 args) error = %v, want ErrPlaceholderMismatch", err)
	}
	if got := len(bMixed.getQueries()) + len(bMixed.getExecs()); got != 0 {
		t.Fatalf("mixed placeholders executed %d operations, want 0", got)
	}
}

func TestPlaceholderValidationNumericAndNamed(t *testing.T) {
	b := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(2)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}}},
	}}
	client := newFakeClient(t, b)
	var ids []int
	if err := client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $2 AND b = $1 AND c = $2`, 10, 20); err != nil {
		t.Fatalf("QuerySql(numeric out-of-order reuse) error = %v", err)
	}
	if err := client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $1 AND b = $1`, 10); err != nil {
		t.Fatalf("QuerySql(numeric reuse) error = %v", err)
	}
	if err := client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a AND b = @b`, sql.Named("a", 1), sql.Named("b", 2)); err != nil {
		t.Fatalf("QuerySql(named) error = %v", err)
	}
	if err := client.ExecSql(`INSERT INTO root.t VALUES (@a)`, sql.Named("a", "x")); err != nil {
		t.Fatalf("ExecSql(named) error = %v", err)
	}
	if err := client.ExecSql(`INSERT INTO root.t VALUES (@ts)`, iotdbdriver.DateNamed("ts", time.Unix(1, 0), iotdbdriver.MilliSeconds)); err != nil {
		t.Fatalf("ExecSql(named date value) error = %v", err)
	}
	if queries := b.getQueries(); len(queries) != 3 {
		t.Fatalf("queries len = %d, want 3", len(queries))
	}

	mismatchCases := map[string]error{
		"native zero args":     client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $1`),
		"native missing":       client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $1 AND b = $2`, 1),
		"native extra":         client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $1`, 1, 2),
		"native zero index":    client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $0`, 1),
		"named missing":        client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a`),
		"named wrong":          client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a`, sql.Named("b", 1)),
		"named extra":          client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a`, sql.Named("a", 1), sql.Named("b", 2)),
		"named duplicate args": client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a`, sql.Named("a", 1), sql.Named("a", 2)),
		"named args no @":      client.QuerySql(&ids, `SELECT id FROM root.t`, sql.Named("a", 1)),
		"positional missing":   client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = ?`),
	}
	for name, err := range mismatchCases {
		if !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
			t.Fatalf("%s error = %v, want ErrPlaceholderMismatch", name, err)
		}
	}
	mixedCases := map[string]error{
		"named arg with ?":       client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = ?`, sql.Named("a", 1)),
		"named arg with $1":      client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = $1`, sql.Named("a", 1)),
		"named arg with @a anon": client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a`, 1),
		"mixed @ and ? query":    client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = @a AND b = ?`, sql.Named("a", 1)),
		"mixed args named anon":  client.QuerySql(&ids, `SELECT id FROM root.t WHERE a = ?`, sql.Named("a", 1), 2),
	}
	for name, err := range mixedCases {
		if !errors.Is(err, dbpls.ErrMixedPlaceholders) || !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
			t.Fatalf("%s error = %v, want ErrMixedPlaceholders and ErrPlaceholderMismatch", name, err)
		}
	}
	if err := client.ExecTrans(`INSERT INTO root.t VALUES (?, ?)`, 1); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("ExecTrans mismatch error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := client.ExecTrans(`INSERT INTO root.t VALUES (?, ?)`, 1, 2); !errors.Is(err, dbpls.ErrTransactionUnsupported) {
		t.Fatalf("ExecTrans valid args error = %v, want ErrTransactionUnsupported", err)
	}
	if got := len(b.getQueries()) + len(b.getExecs()); got != 5 {
		t.Fatalf("successful operations = %d, want 5", got)
	}
}

func TestQuerySqlWithOptionsStrictColumns(t *testing.T) {
	var nilClient *dbpls.IoTDBClient
	if err := nilClient.QuerySqlWithOptions(&[]iotdbUser{}, `SELECT 1`, sqlscan.ScanOptions{}); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("QuerySqlWithOptions(nil client) error = %v, want ErrNilDB", err)
	}
	b := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id", "extra"}, rows: [][]driver.Value{{int64(1), "x"}}},
		{columns: []string{"id", "extra"}, rows: [][]driver.Value{{int64(2), "y"}}},
	}}
	client := newFakeClient(t, b)
	var users []iotdbUser
	if err := client.QuerySqlWithOptions(&users, `SELECT id, extra FROM root.u`, sqlscan.ScanOptions{}); err != nil {
		t.Fatalf("QuerySqlWithOptions(default) error = %v", err)
	}
	if len(users) != 1 || users[0].ID != 1 {
		t.Fatalf("users = %+v, want id=1", users)
	}
	if err := client.QuerySqlWithOptions(&users, `SELECT id, extra FROM root.u`, sqlscan.ScanOptions{StrictColumns: true}); err == nil || !strings.Contains(err.Error(), "unknown column") {
		t.Fatalf("QuerySqlWithOptions(strict) error = %v, want unknown column", err)
	}
	if err := client.QuerySqlWithOptionsContext(nil, &users, `SELECT id FROM root.u`, sqlscan.ScanOptions{}); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("QuerySqlWithOptionsContext(nil ctx) error = %v, want ErrNilContext", err)
	}
}

func TestQuerySqlScanTargets(t *testing.T) {
	ts := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("struct slice", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id", "name", "age"},
			rows:    [][]driver.Value{{int64(1), "a", int64(10)}, {int64(2), "b", int64(20)}},
		}}}
		client := newFakeClient(t, b)
		var users []iotdbUser
		if err := client.QuerySql(&users, `SELECT id, name, age FROM root.u`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		want := []iotdbUser{{ID: 1, Name: "a", Age: 10}, {ID: 2, Name: "b", Age: 20}}
		if !reflect.DeepEqual(users, want) {
			t.Fatalf("users = %+v, want %+v", users, want)
		}
	})

	t.Run("single struct", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id", "name", "age"},
			rows:    [][]driver.Value{{int64(3), "c", int64(30)}, {int64(4), "d", int64(40)}},
		}}}
		client := newFakeClient(t, b)
		var user iotdbUser
		if err := client.QuerySql(&user, `SELECT id, name, age FROM root.u`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if user != (iotdbUser{ID: 3, Name: "c", Age: 30}) {
			t.Fatalf("user = %+v", user)
		}
	})

	t.Run("scalar int", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"n"}, rows: [][]driver.Value{{int64(42)}}}}}
		client := newFakeClient(t, b)
		var n int
		if err := client.QuerySql(&n, `SELECT count FROM root.n`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if n != 42 {
			t.Fatalf("n = %d, want 42", n)
		}
	})

	t.Run("scalar string", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"s"}, rows: [][]driver.Value{{"hello"}}}}}
		client := newFakeClient(t, b)
		var s string
		if err := client.QuerySql(&s, `SELECT s FROM root.s`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if s != "hello" {
			t.Fatalf("s = %q, want hello", s)
		}
	})

	t.Run("time.Time", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"ts"}, rows: [][]driver.Value{{ts}}}}}
		client := newFakeClient(t, b)
		var got time.Time
		if err := client.QuerySql(&got, `SELECT ts FROM root.t`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if !got.Equal(ts) {
			t.Fatalf("time = %v, want %v", got, ts)
		}
	})

	t.Run("bytes", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"payload"}, rows: [][]driver.Value{{[]byte("abc")}}}}}
		client := newFakeClient(t, b)
		var payload []byte
		if err := client.QuerySql(&payload, `SELECT payload FROM root.b`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if string(payload) != "abc" {
			t.Fatalf("payload = %q, want abc", payload)
		}
	})

	t.Run("sql.Scanner", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"v"}, rows: [][]driver.Value{{"scanned"}}}}}
		client := newFakeClient(t, b)
		var st scanText
		if err := client.QuerySql(&st, `SELECT v FROM root.s`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if st.Value != "scanned" {
			t.Fatalf("scanText = %+v, want scanned", st)
		}
	})

	t.Run("map", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id", "name"},
			rows:    [][]driver.Value{{int64(7), "g"}},
		}}}
		client := newFakeClient(t, b)
		var m map[string]any
		if err := client.QuerySql(&m, `SELECT id, name FROM root.m`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if m["id"] != int64(7) || m["name"] != "g" {
			t.Fatalf("map = %#v", m)
		}
	})

	t.Run("map slice", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(1)}, {int64(2)}},
		}}}
		client := newFakeClient(t, b)
		var ms []map[string]any
		if err := client.QuerySql(&ms, `SELECT id FROM root.m`); err != nil {
			t.Fatalf("QuerySql() error = %v", err)
		}
		if len(ms) != 2 || ms[0]["id"] != int64(1) || ms[1]["id"] != int64(2) {
			t.Fatalf("ms = %#v", ms)
		}
	})

	t.Run("empty results", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"id", "name"}, rows: nil},
			{columns: []string{"id", "name"}, rows: nil},
			{columns: []string{"id"}, rows: nil},
			{columns: []string{"id"}, rows: nil},
			{columns: []string{"id"}, rows: nil},
		}}
		client := newFakeClient(t, b)
		users := []iotdbUser{{ID: 99}}
		if err := client.QuerySql(&users, `SELECT id, name FROM root.u`); err != nil {
			t.Fatalf("QuerySql(empty slice) error = %v", err)
		}
		if users == nil || len(users) != 0 {
			t.Fatalf("empty slice = %#v, want non-nil empty", users)
		}
		user := iotdbUser{ID: 99, Name: "old"}
		if err := client.QuerySql(&user, `SELECT id, name FROM root.u`); err != nil {
			t.Fatalf("QuerySql(empty struct) error = %v", err)
		}
		if user != (iotdbUser{}) {
			t.Fatalf("empty struct = %+v, want zero", user)
		}
		var n int = 9
		if err := client.QuerySql(&n, `SELECT id FROM root.u`); err != nil {
			t.Fatalf("QuerySql(empty scalar) error = %v", err)
		}
		if n != 0 {
			t.Fatalf("empty scalar = %d, want 0", n)
		}
		var payload []byte = []byte("old")
		if err := client.QuerySql(&payload, `SELECT id FROM root.u`); err != nil {
			t.Fatalf("QuerySql(empty bytes) error = %v", err)
		}
		if payload != nil {
			t.Fatalf("empty bytes = %#v, want nil (sqlscan unified behavior)", payload)
		}
		m := map[string]any{"old": 1}
		if err := client.QuerySql(&m, `SELECT id FROM root.u`); err != nil {
			t.Fatalf("QuerySql(empty map) error = %v", err)
		}
		if m == nil || len(m) != 0 {
			t.Fatalf("empty map = %#v, want non-nil empty", m)
		}
	})

	t.Run("rows error slice", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(1)}},
			rowErr:  errors.New("rows err"),
		}}}
		client := newFakeClient(t, b)
		var users []iotdbUser
		if err := client.QuerySql(&users, `SELECT id FROM root.u`); err == nil || err.Error() != "rows err" {
			t.Fatalf("QuerySql(rows err) error = %v, want rows err", err)
		}
		if b.closedRows() == 0 {
			t.Fatal("QuerySql(rows err) did not close rows")
		}
	})

	t.Run("rows error bytes", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"payload"}, rowErr: errors.New("rows err")}}}
		client := newFakeClient(t, b)
		var payload []byte
		if err := client.QuerySql(&payload, `SELECT payload FROM root.b`); err == nil || err.Error() != "rows err" {
			t.Fatalf("QuerySql(bytes rows err) error = %v, want rows err", err)
		}
	})

	t.Run("rows error struct", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{columns: []string{"id"}, rowErr: errors.New("rows err")}}}
		client := newFakeClient(t, b)
		var user iotdbUser
		if err := client.QuerySql(&user, `SELECT id FROM root.u`); err == nil || err.Error() != "rows err" {
			t.Fatalf("QuerySql(struct rows err) error = %v, want rows err", err)
		}
	})

	t.Run("scan error", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"a", "b"},
			rows:    [][]driver.Value{{int64(1), int64(2)}},
		}}}
		client := newFakeClient(t, b)
		var n int
		if err := client.QuerySql(&n, `SELECT a, b FROM root.u`); err == nil {
			t.Fatal("QuerySql(scan error) want error, got nil")
		}
	})
}

func TestExecSql(t *testing.T) {
	var nilClient *dbpls.IoTDBClient
	if err := nilClient.ExecSql(`INSERT INTO root.t VALUES (1)`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("ExecSql(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).ExecSql(`INSERT INTO root.t VALUES (1)`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("ExecSql(nil db) error = %v, want ErrNilDB", err)
	}

	b := &fakeBehavior{}
	client := newFakeClient(t, b)
	if err := client.ExecSql(" ; -- comment"); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("ExecSql(empty) error = %v, want ErrEmptySQL", err)
	}
	if err := client.ExecSql(`INSERT INTO root.t VALUES (?, ?, ?);`, 1, "a", true); err != nil {
		t.Fatalf("ExecSql() error = %v", err)
	}
	execs := b.getExecs()
	if len(execs) != 1 {
		t.Fatalf("execs len = %d, want 1", len(execs))
	}
	if execs[0].query != `INSERT INTO root.t VALUES (?, ?, ?)` {
		t.Fatalf("exec query = %q", execs[0].query)
	}
	if !reflect.DeepEqual(execs[0].args, []any{int64(1), "a", true}) {
		t.Fatalf("exec args = %#v", execs[0].args)
	}
	if execs[0].hasDeadline {
		t.Fatal("exec without timeout has deadline")
	}

	bErr := &fakeBehavior{execErr: errors.New("exec failed")}
	clientErr := newFakeClient(t, bErr)
	if err := clientErr.ExecSql(`DELETE FROM root.t WHERE time <= ?`, 1); err == nil || err.Error() != "exec failed" {
		t.Fatalf("ExecSql(error) error = %v, want exec failed", err)
	}

	// QueryTimeoutS 生效。
	bTimeout := &fakeBehavior{queue: []fakeResult{{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}}}
	clientTimeout := newFakeClient(t, bTimeout, func(c *dbpls.ConnectConfig) {
		c.QueryTimeoutS = 5
	})
	var n int
	if err := clientTimeout.QuerySql(&n, `SELECT id FROM root.t`); err != nil {
		t.Fatalf("QuerySql(timeout config) error = %v", err)
	}
	if err := clientTimeout.ExecSql(`DELETE FROM root.t WHERE time <= ?`, 1); err != nil {
		t.Fatalf("ExecSql(timeout config) error = %v", err)
	}
	tq := bTimeout.getQueries()
	if len(tq) != 1 || !tq[0].hasDeadline {
		t.Fatalf("query timeout deadline = %#v, want true", tq)
	}
	te := bTimeout.getExecs()
	if len(te) != 1 || !te[0].hasDeadline {
		t.Fatalf("exec timeout deadline = %#v, want true", te)
	}
}

func TestSelectByPage(t *testing.T) {
	var nilClient *dbpls.IoTDBClient
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 2}
	var dest []iotdbUser
	if err := nilClient.SelectByPage(`SELECT id FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPage(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).SelectByPage(`SELECT id FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPage(nil db) error = %v, want ErrNilDB", err)
	}

	client := newFakeClient(t, &fakeBehavior{})
	if err := client.SelectByPage(`SELECT id FROM root.u`, &dest, nil); !errors.Is(err, dbpls.ErrNilPage) {
		t.Fatalf("SelectByPage(nil page) error = %v, want ErrNilPage", err)
	}
	if err := client.SelectByPage(`SELECT id FROM root.u`, nil, page); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("SelectByPage(nil dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.SelectByPage(`SELECT id FROM root.u`, &dest, &dbpls.PageData{PageSize: 0, PageCurrent: 1}); !errors.Is(err, dbpls.ErrInvalidPageSize) {
		t.Fatalf("SelectByPage(invalid size) error = %v, want ErrInvalidPageSize", err)
	}
	if err := client.SelectByPage(`SELECT id FROM root.u`, &dest, &dbpls.PageData{PageSize: 2, PageCurrent: 0}); !errors.Is(err, dbpls.ErrInvalidPageCurrent) {
		t.Fatalf("SelectByPage(invalid current) error = %v, want ErrInvalidPageCurrent", err)
	}
	if err := client.SelectByPage("  ; -- comment\n", &dest, page); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("SelectByPage(empty sql) error = %v, want ErrEmptySQL", err)
	}

	b := &fakeBehavior{queue: []fakeResult{
		{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(1)}, {int64(2)}, {int64(3)}, {int64(4)}, {int64(5)}},
		},
		{
			columns: []string{"id", "name"},
			rows:    [][]driver.Value{{int64(3), "c"}, {int64(4), "d"}},
		},
	}}
	client = newFakeClient(t, b)
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 2}
	if err := client.SelectByPage(`SELECT id, name FROM root.u WHERE age >= ? ORDER BY id;`, &dest, page, "20"); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if page.Count != 5 || page.PageCount != 3 {
		t.Fatalf("page = %+v, want Count=5 PageCount=3", page)
	}
	wantUsers := []iotdbUser{{ID: 3, Name: "c"}, {ID: 4, Name: "d"}}
	if !reflect.DeepEqual(dest, wantUsers) {
		t.Fatalf("dest = %+v, want %+v", dest, wantUsers)
	}
	queries := b.getQueries()
	if len(queries) != 2 {
		t.Fatalf("queries len = %d, want 2", len(queries))
	}
	if queries[0].query != `SELECT id, name FROM root.u WHERE age >= ?` {
		t.Fatalf("count stream query = %q", queries[0].query)
	}
	if !reflect.DeepEqual(queries[0].args, []any{"20"}) {
		t.Fatalf("count stream args = %#v, want [20]", queries[0].args)
	}
	wantPageQuery := "SELECT id, name FROM root.u WHERE age >= ? ORDER BY id\nLIMIT ? OFFSET ?"
	if queries[1].query != wantPageQuery {
		t.Fatalf("page query = %q, want %q", queries[1].query, wantPageQuery)
	}
	if !reflect.DeepEqual(queries[1].args, []any{"20", int64(2), int64(2)}) {
		t.Fatalf("page args = %#v", queries[1].args)
	}
	if b.closedRows() < 2 {
		t.Fatalf("rows closed = %d, want >= 2", b.closedRows())
	}

	// 分页 SQL 占位符数量与 where 参数数量不匹配：过少/过多。
	bMismatch := &fakeBehavior{}
	clientMismatch := newFakeClient(t, bMismatch)
	if err := clientMismatch.SelectByPage(`SELECT id FROM root.u WHERE age >= ? AND name = ?`, &dest, page, "20"); !errors.Is(err, dbpls.ErrParamCountMismatch) || !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPage(args too few) error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := clientMismatch.SelectByPage(`SELECT id FROM root.u WHERE age >= ?`, &dest, page, "20", "a"); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("SelectByPage(args too many) error = %v, want ErrParamCountMismatch", err)
	}
	if err := clientMismatch.SelectByPage(`SELECT id FROM root.u WHERE age = ? AND name = $1`, &dest, page, "20"); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPage(mixed placeholders) error = %v, want ErrPlaceholderMismatch", err)
	}
	if got := len(bMismatch.getQueries()); got != 0 {
		t.Fatalf("SelectByPage mismatch executed %d queries, want 0", got)
	}
}

func TestSelectByPageErrors(t *testing.T) {
	var dest []iotdbUser
	maxInt := int(^uint(0) >> 1)

	// 流式计数查询错误：包装为 count query，PageData 保持原值。
	countErr := errors.New("count query err")
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b := &fakeBehavior{queue: []fakeResult{{queryErr: countErr}}}
	client := newFakeClient(t, b)
	err := client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
	if !errors.Is(err, countErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPage(count query err) error = %v", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after count error = %+v, want unchanged", page)
	}

	// 流式计数行错误。
	countRowsErr := errors.New("count rows err")
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b = &fakeBehavior{queue: []fakeResult{{
		columns: []string{"id"},
		rows:    [][]driver.Value{{int64(1)}},
		rowErr:  countRowsErr,
	}}}
	client = newFakeClient(t, b)
	err = client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
	if !errors.Is(err, countRowsErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPage(count rows err) error = %v", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after count rows error = %+v, want unchanged", page)
	}
	if b.closedRows() == 0 {
		t.Fatal("SelectByPage(count rows err) did not close rows")
	}

	// 分页数据查询错误：包装为 data query，PageData 仅在 data 成功后写回。
	pageErr := errors.New("page query err")
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{queryErr: pageErr},
	}}
	client = newFakeClient(t, b)
	err = client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
	if !errors.Is(err, pageErr) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPage(page query err) error = %v", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after data error = %+v, want unchanged", page)
	}

	// 分页数据扫描错误。
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"a", "b"}, rows: [][]driver.Value{{int64(1), int64(2)}}},
	}}
	client = newFakeClient(t, b)
	var n int
	err = client.SelectByPage(`SELECT a, b FROM root.u`, &n, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPage(scan err) error = %v, want data query prefix", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after scan error = %+v, want unchanged", page)
	}

	// 分页偏移溢出由 sqlcontract.BuildPageQueryParts 拒绝，且不执行 count 查询。
	bOverflow := &fakeBehavior{}
	clientOverflow := newFakeClient(t, bOverflow)
	if err := clientOverflow.SelectByPage(`SELECT id FROM root.u`, &dest, &dbpls.PageData{PageSize: 2, PageCurrent: maxInt}); err == nil {
		t.Fatal("SelectByPage(offset overflow) want error, got nil")
	}
	if got := len(bOverflow.getQueries()); got != 0 {
		t.Fatalf("offset overflow executed %d queries, want 0", got)
	}
}

func TestSelectByPageUnsupportedPagination(t *testing.T) {
	var dest []iotdbUser
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
	unsupported := []string{
		`SELECT id FROM root.u LIMIT 1`,
		`SELECT id FROM root.u OFFSET 1`,
		`SELECT id FROM root.u FETCH FIRST 1 ROWS ONLY`,
		`SELECT id FROM root.u FOR UPDATE`,
		`SELECT id FROM root.u FOR SHARE`,
	}
	for _, sqlStr := range unsupported {
		b := &fakeBehavior{}
		client := newFakeClient(t, b)
		err := client.SelectByPage(sqlStr, &dest, page)
		if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("SelectByPage(%q) error = %v, want ErrUnsupportedPagination with data prefix", sqlStr, err)
		}
		if got := len(b.getQueries()); got != 0 {
			t.Fatalf("SelectByPage(%q) executed %d queries, want 0", sqlStr, got)
		}
	}

	// SelectByPageWithCount / Args：数据 SQL 或 countSQL 已有分页/锁定子句均按阶段拒绝。
	cases := []struct {
		name     string
		sqlStr   string
		countSQL string
		prefix   string
	}{
		{"data limit", `SELECT id FROM root.u LIMIT 1`, `SELECT count(*) FROM root.u`, "dbpls: data query: "},
		{"data offset", `SELECT id FROM root.u OFFSET 1`, `SELECT count(*) FROM root.u`, "dbpls: data query: "},
		{"data lock", `SELECT id FROM root.u FOR UPDATE`, `SELECT count(*) FROM root.u`, "dbpls: data query: "},
		{"count limit", `SELECT id FROM root.u`, `SELECT count(*) FROM root.u LIMIT 1`, "dbpls: count query: "},
		{"count fetch", `SELECT id FROM root.u`, `SELECT count(*) FROM root.u FETCH FIRST 1 ROWS ONLY`, "dbpls: count query: "},
		{"count lock", `SELECT id FROM root.u`, `SELECT count(*) FROM root.u FOR UPDATE`, "dbpls: count query: "},
	}
	for _, tc := range cases {
		b := &fakeBehavior{}
		client := newFakeClient(t, b)
		err := client.SelectByPageWithCount(tc.sqlStr, tc.countSQL, &dest, page)
		if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), tc.prefix) {
			t.Fatalf("%s: SelectByPageWithCount error = %v, want ErrUnsupportedPagination with prefix %q", tc.name, err, tc.prefix)
		}
		err = client.SelectByPageWithCountArgs(tc.sqlStr, tc.countSQL, nil, nil, &dest, page)
		if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), tc.prefix) {
			t.Fatalf("%s: SelectByPageWithCountArgs error = %v, want ErrUnsupportedPagination with prefix %q", tc.name, err, tc.prefix)
		}
		if got := len(b.getQueries()); got != 0 {
			t.Fatalf("%s: executed %d queries, want 0", tc.name, got)
		}
	}
}

func TestSelectByPageOrderByPlaceholderArgs(t *testing.T) {
	b := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(2)}}},
	}}
	client := newFakeClient(t, b)
	var ids []int
	page := &dbpls.PageData{PageSize: 1, PageCurrent: 2}
	sqlStr := `SELECT id FROM root.u ORDER BY CASE WHEN ? = 1 THEN id ELSE name END`
	if err := client.SelectByPage(sqlStr, &ids, page, "x"); err != nil {
		t.Fatalf("SelectByPage(order by param) error = %v", err)
	}
	if page.Count != 2 || page.PageCount != 2 || len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("page=%+v ids=%v, want Count=2 PageCount=2 ids=[2]", page, ids)
	}
	queries := b.getQueries()
	if len(queries) != 2 {
		t.Fatalf("queries len = %d, want 2", len(queries))
	}
	if queries[0].query != `SELECT id FROM root.u` || len(queries[0].args) != 0 {
		t.Fatalf("count stream query = %q args=%#v, want stripped no args", queries[0].query, queries[0].args)
	}
	wantPageSQL := sqlStr + "\nLIMIT ? OFFSET ?"
	if queries[1].query != wantPageSQL || !reflect.DeepEqual(queries[1].args, []any{"x", int64(1), int64(1)}) {
		t.Fatalf("page query = %q args=%#v", queries[1].query, queries[1].args)
	}

	b2 := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	client2 := newFakeClient(t, b2)
	ids = nil
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1}
	sqlStr = `SELECT id FROM root.u WHERE age >= ? ORDER BY CASE WHEN ? = 1 THEN id ELSE name END`
	if err := client2.SelectByPage(sqlStr, &ids, page, "20", "x"); err != nil {
		t.Fatalf("SelectByPage(where+order by params) error = %v", err)
	}
	queries = b2.getQueries()
	if len(queries) != 2 || !reflect.DeepEqual(queries[0].args, []any{"20"}) {
		t.Fatalf("count args = %#v, want [20]", queries[0].args)
	}
	if !reflect.DeepEqual(queries[1].args, []any{"20", "x", int64(2), int64(0)}) {
		t.Fatalf("page args = %#v", queries[1].args)
	}

	// 数据 SQL 使用 $N/@name 时追加 ? 分页占位符会混用，按 data 阶段拒绝。
	b3 := &fakeBehavior{}
	client3 := newFakeClient(t, b3)
	page = &dbpls.PageData{PageSize: 1, PageCurrent: 1}
	err := client3.SelectByPage(`SELECT id FROM root.u WHERE age >= $1`, &ids, page, 20)
	if !errors.Is(err, dbpls.ErrMixedPlaceholders) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPage(native pagination) error = %v, want mixed data error", err)
	}
	err = client3.SelectByPage(`SELECT id FROM root.u WHERE age >= @age`, &ids, page, sql.Named("age", 20))
	if !errors.Is(err, dbpls.ErrMixedPlaceholders) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPage(named pagination) error = %v, want mixed data error", err)
	}
	if len(b3.getQueries()) != 0 {
		t.Fatalf("mixed pagination executed queries, want 0")
	}
}

func TestSelectByPageWithCount(t *testing.T) {
	var dest []iotdbUser
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 2}

	// 参数校验与 SelectByPage 一致。
	var nilClient *dbpls.IoTDBClient
	if err := nilClient.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPageWithCount(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPageWithCount(nil db) error = %v, want ErrNilDB", err)
	}
	client := newFakeClient(t, &fakeBehavior{})
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, nil); !errors.Is(err, dbpls.ErrNilPage) {
		t.Fatalf("SelectByPageWithCount(nil page) error = %v, want ErrNilPage", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, page); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("SelectByPageWithCount(nil dest) error = %v, want ErrNilDestination", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, &dbpls.PageData{PageSize: 0, PageCurrent: 1}); !errors.Is(err, dbpls.ErrInvalidPageSize) {
		t.Fatalf("SelectByPageWithCount(invalid size) error = %v, want ErrInvalidPageSize", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, &dbpls.PageData{PageSize: 2, PageCurrent: 0}); !errors.Is(err, dbpls.ErrInvalidPageCurrent) {
		t.Fatalf("SelectByPageWithCount(invalid current) error = %v, want ErrInvalidPageCurrent", err)
	}
	if err := client.SelectByPageWithCount(" ; ", `SELECT count(*) FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("SelectByPageWithCount(empty sql) error = %v, want ErrEmptySQL", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u`, " ; -- comment\n", &dest, page); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("SelectByPageWithCount(empty count sql) error = %v, want ErrEmptySQL", err)
	}

	// 成功：使用 Args 变体，countSQL 无占位符，where 参数只传给数据查询。
	b := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(5)}}},
		{columns: []string{"id", "name"}, rows: [][]driver.Value{{int64(3), "c"}, {int64(4), "d"}}},
	}}
	client = newFakeClient(t, b)
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 2}
	if err := client.SelectByPageWithCountArgs(
		`SELECT id, name FROM root.u WHERE age >= ? ORDER BY id;`,
		`SELECT count(*) FROM root.u;`,
		nil, []any{"20"},
		&dest, page,
	); err != nil {
		t.Fatalf("SelectByPageWithCountArgs() error = %v", err)
	}
	if page.Count != 5 || page.PageCount != 3 {
		t.Fatalf("page = %+v, want Count=5 PageCount=3", page)
	}
	wantUsers := []iotdbUser{{ID: 3, Name: "c"}, {ID: 4, Name: "d"}}
	if !reflect.DeepEqual(dest, wantUsers) {
		t.Fatalf("dest = %+v, want %+v", dest, wantUsers)
	}
	queries := b.getQueries()
	if len(queries) != 2 {
		t.Fatalf("queries len = %d, want 2", len(queries))
	}
	if queries[0].query != `SELECT count(*) FROM root.u` {
		t.Fatalf("count query = %q", queries[0].query)
	}
	if len(queries[0].args) != 0 {
		t.Fatalf("count args = %#v, want empty", queries[0].args)
	}
	wantPageQuery := "SELECT id, name FROM root.u WHERE age >= ? ORDER BY id\nLIMIT ? OFFSET ?"
	if queries[1].query != wantPageQuery {
		t.Fatalf("page query = %q, want %q", queries[1].query, wantPageQuery)
	}
	if !reflect.DeepEqual(queries[1].args, []any{"20", int64(2), int64(2)}) {
		t.Fatalf("page args = %#v", queries[1].args)
	}

	// countSQL 含占位符时参数透传。
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	client = newFakeClient(t, b)
	page = &dbpls.PageData{PageSize: 10, PageCurrent: 1}
	var ids []int
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u WHERE age >= ?`, `SELECT count(*) FROM root.u WHERE age >= ?`, &ids, page, "20"); err != nil {
		t.Fatalf("SelectByPageWithCount(placeholder) error = %v", err)
	}
	queries = b.getQueries()
	if !reflect.DeepEqual(queries[0].args, []any{"20"}) {
		t.Fatalf("count args = %#v, want [20]", queries[0].args)
	}

	// count 无结果属于畸形 COUNT 结果，不再静默按 0 处理。
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: nil},
		{columns: []string{"id"}, rows: nil},
	}}
	client = newFakeClient(t, b)
	page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 1, PageCurrent: 1}
	ids = []int{9}
	err := client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &ids, page)
	if !errors.Is(err, dbpls.ErrInvalidCountResult) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(empty count) error = %v, want count query ErrInvalidCountResult", err)
	}
	if page.Count != 77 || page.PageCount != 88 || !reflect.DeepEqual(ids, []int{9}) {
		t.Fatalf("page=%+v ids=%v, want unchanged after empty count", page, ids)
	}
	if got := len(b.getQueries()); got != 1 {
		t.Fatalf("empty count executed %d queries, want only count query", got)
	}

	// 旧签名要求 countSQL 与数据 SQL 的占位符数量都与 where 一致。
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	client = newFakeClient(t, b)
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1}
	ids = nil
	if err := client.SelectByPageWithCount(
		`SELECT id FROM root.u WHERE age >= ?`,
		`SELECT count(*) FROM root.u WHERE age >= ?`,
		&ids, page, "20",
	); err != nil {
		t.Fatalf("SelectByPageWithCount(aligned) error = %v", err)
	}
}

func TestSelectByPageWithCountErrors(t *testing.T) {
	var dest []iotdbUser
	maxInt := int(^uint(0) >> 1)
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}

	// count 查询错误：包装为 count query，PageData 保持原值。
	countErr := errors.New("count query err")
	b := &fakeBehavior{queue: []fakeResult{{queryErr: countErr}}}
	client := newFakeClient(t, b)
	err := client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, countErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(count query err) error = %v", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after count error = %+v, want unchanged", page)
	}

	// count 扫描错误。
	b = &fakeBehavior{queue: []fakeResult{{columns: []string{"count"}, rows: [][]driver.Value{{"bad"}}}}}
	client = newFakeClient(t, b)
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(count scan err) error = %v, want count query prefix", err)
	}

	// count 行错误（无行时由 rows.Err 返回）。
	countRowsErr := errors.New("count rows err")
	b = &fakeBehavior{queue: []fakeResult{{columns: []string{"count"}, rowErr: countRowsErr}}}
	client = newFakeClient(t, b)
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, countRowsErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(count rows err) error = %v", err)
	}

	// count 首行之后读取下一行时的 rows.Err。
	nextRowsErr := errors.New("count next rows err")
	b = &fakeBehavior{queue: []fakeResult{{
		columns: []string{"count"},
		rows:    [][]driver.Value{{int64(1)}},
		rowErr:  nextRowsErr,
	}}}
	client = newFakeClient(t, b)
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, nextRowsErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(count next rows err) error = %v", err)
	}

	// count 返回多行。
	b = &fakeBehavior{queue: []fakeResult{{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}}}}
	client = newFakeClient(t, b)
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, dbpls.ErrInvalidCountResult) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(multi rows) error = %v, want ErrInvalidCountResult wrapped", err)
	}

	// count 返回负数。
	b = &fakeBehavior{queue: []fakeResult{{columns: []string{"count"}, rows: [][]driver.Value{{int64(-1)}}}}}
	client = newFakeClient(t, b)
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, dbpls.ErrInvalidCountResult) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCount(negative count) error = %v, want ErrInvalidCountResult wrapped", err)
	}

	// 旧签名参数强校验：数据 SQL 或 countSQL 占位符数量不匹配。
	b = &fakeBehavior{}
	client = newFakeClient(t, b)
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u WHERE age >= ?`, `SELECT count(*) FROM root.u`, &dest, page, "20"); !errors.Is(err, dbpls.ErrParamCountMismatch) || !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPageWithCount(count mismatch) error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := client.SelectByPageWithCount(`SELECT id FROM root.u WHERE age >= ?`, `SELECT count(*) FROM root.u WHERE age >= ?`, &dest, page, "20", "30"); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("SelectByPageWithCount(data mismatch) error = %v, want ErrParamCountMismatch", err)
	}
	if got := len(b.getQueries()); got != 0 {
		t.Fatalf("mismatch executed %d queries, want 0", got)
	}

	// Args 变体分别严格校验 countArgs 与 dataArgs，不再静默截断。
	b = &fakeBehavior{}
	client = newFakeClient(t, b)
	if err := client.SelectByPageWithCountArgs(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u WHERE age >= ?`, nil, nil, &dest, page); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("SelectByPageWithCountArgs(count mismatch) error = %v, want ErrParamCountMismatch", err)
	}
	if err := client.SelectByPageWithCountArgs(`SELECT id FROM root.u WHERE age >= ?`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("SelectByPageWithCountArgs(data mismatch) error = %v, want ErrParamCountMismatch", err)
	}
	if err := client.SelectByPageWithCountArgs(`SELECT id FROM root.u WHERE age >= ?`, `SELECT count(*) FROM root.u`, nil, []any{"20", "extra"}, &dest, page); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPageWithCountArgs(data extra args) error = %v, want ErrPlaceholderMismatch", err)
	}
	if err := client.SelectByPageWithCountArgs(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u WHERE age = ? AND name = $1`, []any{"20"}, nil, &dest, page); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPageWithCountArgs(mixed placeholders) error = %v, want ErrPlaceholderMismatch", err)
	}
	if got := len(b.getQueries()); got != 0 {
		t.Fatalf("args mismatch executed %d queries, want 0", got)
	}

	// 分页偏移溢出：在 count 查询前拒绝。
	bOverflow := &fakeBehavior{}
	clientOverflow := newFakeClient(t, bOverflow)
	if err := clientOverflow.SelectByPageWithCountArgs(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, &dbpls.PageData{PageSize: 2, PageCurrent: maxInt}); err == nil {
		t.Fatal("SelectByPageWithCountArgs(offset overflow) want error, got nil")
	}
	if got := len(bOverflow.getQueries()); got != 0 {
		t.Fatalf("offset overflow executed %d queries, want 0", got)
	}

	// 分页数据查询错误：包装为 data query，PageData 保持原值。
	pageErr := errors.New("page query err")
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
		{queryErr: pageErr},
	}}
	client = newFakeClient(t, b)
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, pageErr) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPageWithCount(page query err) error = %v, want data query prefix", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after data error = %+v, want unchanged", page)
	}

	// 分页数据扫描错误。
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b = &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"a", "b"}, rows: [][]driver.Value{{int64(1), int64(2)}}},
	}}
	client = newFakeClient(t, b)
	var n int
	err = client.SelectByPageWithCount(`SELECT a, b FROM root.u`, `SELECT count(*) FROM root.u`, &n, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPageWithCount(scan err) error = %v, want data query prefix", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page after scan error = %+v, want unchanged", page)
	}
}

func TestSelectByPageValidationErrorPhases(t *testing.T) {
	var dest []iotdbUser
	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	b := &fakeBehavior{}
	client := newFakeClient(t, b)

	// data 阶段：占位符不匹配/空 SQL/不支持子句均带 data 前缀且不改写 PageData。
	err := client.SelectByPageWithCount(`SELECT id FROM root.u WHERE age >= ?`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, dbpls.ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("data placeholder mismatch error = %v, want data prefix", err)
	}
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 1, Count: 77, PageCount: 88}
	err = client.SelectByPageWithCount(`   ; -- empty`, `SELECT count(*) FROM root.u`, &dest, page)
	if !errors.Is(err, dbpls.ErrEmptySQL) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("data empty sql error = %v, want data prefix", err)
	}

	// count 阶段：空 SQL/不支持子句/占位符不匹配均带 count 前缀且不改写 PageData。
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `   ; -- empty`, &dest, page)
	if !errors.Is(err, dbpls.ErrEmptySQL) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("count empty sql error = %v, want count prefix", err)
	}
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u LIMIT 1`, &dest, page)
	if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("count unsupported error = %v, want count prefix", err)
	}
	err = client.SelectByPageWithCount(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u WHERE age >= ?`, &dest, page)
	if !errors.Is(err, dbpls.ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("count placeholder mismatch error = %v, want count prefix", err)
	}
	err = client.SelectByPageWithCountArgs(`SELECT id FROM root.u`, `SELECT count(*) FROM root.u WHERE age >= ?`, nil, nil, &dest, page)
	if !errors.Is(err, dbpls.ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPageWithCountArgs count mismatch error = %v, want count prefix", err)
	}
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page = %+v, want unchanged validation errors", page)
	}
}

func TestContextAPIs(t *testing.T) {
	ctx := context.Background()
	var dest []iotdbUser
	page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}

	var nilClient *dbpls.IoTDBClient
	if err := nilClient.PingContext(ctx); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("PingContext(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).PingContext(ctx); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("PingContext(nil db) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.QuerySqlContext(ctx, &dest, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("QuerySqlContext(nil client) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.ExecSqlContext(ctx, `DELETE FROM root.t`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("ExecSqlContext(nil client) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.SelectByPageContext(ctx, `SELECT id FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPageContext(nil client) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.SelectByPageWithCountContext(ctx, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPageWithCountContext(nil client) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.SelectByPageWithCountArgsContext(ctx, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("SelectByPageWithCountArgsContext(nil client) error = %v, want ErrNilDB", err)
	}

	b := &fakeBehavior{}
	client := newFakeClient(t, b)
	if err := client.QuerySqlContext(nil, &dest, `SELECT id FROM root.u`); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("QuerySqlContext(nil ctx) error = %v, want ErrNilContext", err)
	}
	if err := client.ExecSqlContext(nil, `DELETE FROM root.t`); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("ExecSqlContext(nil ctx) error = %v, want ErrNilContext", err)
	}
	if err := client.SelectByPageContext(nil, `SELECT id FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("SelectByPageContext(nil ctx) error = %v, want ErrNilContext", err)
	}
	if err := client.SelectByPageWithCountContext(nil, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, &dest, page); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("SelectByPageWithCountContext(nil ctx) error = %v, want ErrNilContext", err)
	}
	if err := client.SelectByPageWithCountArgsContext(nil, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("SelectByPageWithCountArgsContext(nil ctx) error = %v, want ErrNilContext", err)
	}
	if err := client.PingContext(nil); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("PingContext(nil ctx) error = %v, want ErrNilContext", err)
	}

	if err := client.Ping(); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := client.PingContext(ctx); err != nil {
		t.Fatalf("PingContext() error = %v", err)
	}
	bPing := &fakeBehavior{}
	pingClient := newFakeClient(t, bPing)
	bPing.mu.Lock()
	bPing.pingErr = errors.New("ping failed")
	bPing.mu.Unlock()
	if err := pingClient.PingContext(ctx); err == nil || err.Error() != "ping failed" {
		t.Fatalf("PingContext(error) error = %v, want ping failed", err)
	}

	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer deadlineCancel()

	bQ := &fakeBehavior{queue: []fakeResult{{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}}}}
	qClient := newFakeClient(t, bQ)
	if err := qClient.QuerySqlContext(deadlineCtx, &dest, `SELECT id FROM root.u`); err != nil {
		t.Fatalf("QuerySqlContext() error = %v", err)
	}
	qQueries := bQ.getQueries()
	if len(qQueries) != 1 || !qQueries[0].hasDeadline {
		t.Fatalf("QuerySqlContext queries = %#v, want deadline", qQueries)
	}

	bE := &fakeBehavior{}
	eClient := newFakeClient(t, bE)
	if err := eClient.ExecSqlContext(deadlineCtx, `DELETE FROM root.t WHERE time <= ?`, 1); err != nil {
		t.Fatalf("ExecSqlContext() error = %v", err)
	}
	eExecs := bE.getExecs()
	if len(eExecs) != 1 || !eExecs[0].hasDeadline {
		t.Fatalf("ExecSqlContext execs = %#v, want deadline", eExecs)
	}

	// 传入 ctx 的更早 deadline 生效，即使客户端配置了更长的 QueryTimeoutS。
	bTimeout := &fakeBehavior{queryDelay: 100 * time.Millisecond}
	timeoutClient := newFakeClient(t, bTimeout, func(c *dbpls.ConnectConfig) {
		c.QueryTimeoutS = 5
	})
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if err := timeoutClient.QuerySqlContext(shortCtx, &dest, `SELECT id FROM root.u`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("QuerySqlContext(short ctx) error = %v, want DeadlineExceeded", err)
	}
	if err := timeoutClient.ExecSqlContext(shortCtx, `DELETE FROM root.t`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecSqlContext(short ctx) error = %v, want DeadlineExceeded", err)
	}

	bPage := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	pClient := newFakeClient(t, bPage)
	pPage := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
	if err := pClient.SelectByPageContext(deadlineCtx, `SELECT id FROM root.u`, &dest, pPage); err != nil {
		t.Fatalf("SelectByPageContext() error = %v", err)
	}
	pQueries := bPage.getQueries()
	if len(pQueries) != 2 || !pQueries[0].hasDeadline || !pQueries[1].hasDeadline {
		t.Fatalf("SelectByPageContext queries = %#v, want deadlines", pQueries)
	}

	bCount := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	cClient := newFakeClient(t, bCount)
	cPage := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
	if err := cClient.SelectByPageWithCountContext(
		deadlineCtx,
		`SELECT id FROM root.u WHERE age >= ?`,
		`SELECT count(*) FROM root.u WHERE age >= ?`,
		&dest, cPage, 20,
	); err != nil {
		t.Fatalf("SelectByPageWithCountContext() error = %v", err)
	}
	cQueries := bCount.getQueries()
	if len(cQueries) != 2 || !cQueries[0].hasDeadline || !cQueries[1].hasDeadline {
		t.Fatalf("SelectByPageWithCountContext queries = %#v, want deadlines", cQueries)
	}

	// 新增 ArgsContext：独立 countArgs/dataArgs 与独立超时 context。
	bArgs := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	argsClient := newFakeClient(t, bArgs)
	argsPage := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
	var argsDest []iotdbUser
	if err := argsClient.SelectByPageWithCountArgsContext(
		deadlineCtx,
		`SELECT id FROM root.u WHERE age >= ?`,
		`SELECT count(*) FROM root.u WHERE age >= ? AND status = ?`,
		[]any{20, "ok"},
		[]any{20},
		&argsDest, argsPage,
	); err != nil {
		t.Fatalf("SelectByPageWithCountArgsContext() error = %v", err)
	}
	if argsPage.Count != 2 || argsPage.PageCount != 2 || len(argsDest) != 1 {
		t.Fatalf("argsPage=%+v dest=%v, want Count=2 PageCount=2 len=1", argsPage, argsDest)
	}
	argsQueries := bArgs.getQueries()
	if len(argsQueries) != 2 || !argsQueries[0].hasDeadline || !argsQueries[1].hasDeadline {
		t.Fatalf("SelectByPageWithCountArgsContext queries = %#v, want deadlines", argsQueries)
	}
	if !reflect.DeepEqual(argsQueries[0].args, []any{int64(20), "ok"}) {
		t.Fatalf("count args = %#v, want [20 ok]", argsQueries[0].args)
	}
	if !reflect.DeepEqual(argsQueries[1].args, []any{int64(20), int64(1), int64(0)}) {
		t.Fatalf("data args = %#v, want [20 1 0]", argsQueries[1].args)
	}
}

func TestDBAccessorAndCloseRepeat(t *testing.T) {
	var nilClient *dbpls.IoTDBClient
	if nilClient.DB() != nil {
		t.Fatal("nil client DB() want nil")
	}
	if (&dbpls.IoTDBClient{}).DB() != nil {
		t.Fatal("client without db DB() want nil")
	}
	client := newFakeClient(t, &fakeBehavior{})
	if client.DB() != client.DataBase {
		t.Fatal("DB() did not return underlying *sql.DB")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() first error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() second error = %v", err)
	}
}

func TestTransactionAndClose(t *testing.T) {
	var nilClient *dbpls.IoTDBClient
	if err := nilClient.ExecTrans(`INSERT INTO root.t VALUES (1)`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("ExecTrans(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).ExecTrans(`INSERT INTO root.t VALUES (1)`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("ExecTrans(nil db) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.Transaction(func(*sql.Tx) error { return nil }); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("Transaction(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).Transaction(func(*sql.Tx) error { return nil }); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("Transaction(nil db) error = %v, want ErrNilDB", err)
	}
	if err := nilClient.Close(); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("Close(nil client) error = %v, want ErrNilDB", err)
	}
	if err := (&dbpls.IoTDBClient{}).Close(); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("Close(nil db) error = %v, want ErrNilDB", err)
	}

	client := newFakeClient(t, &fakeBehavior{})
	if err := client.ExecTrans(" ; -- comment\n"); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("ExecTrans(empty sql) error = %v, want ErrEmptySQL", err)
	}
	if err := client.ExecTrans(`INSERT INTO root.t VALUES (1)`); !errors.Is(err, dbpls.ErrTransactionUnsupported) {
		t.Fatalf("ExecTrans(valid) error = %v, want ErrTransactionUnsupported", err)
	}
	if err := client.Transaction(nil); !errors.Is(err, dbpls.ErrNilTransactionFunc) {
		t.Fatalf("Transaction(nil fn) error = %v, want ErrNilTransactionFunc", err)
	}
	if err := client.Transaction(func(*sql.Tx) error { return nil }); !errors.Is(err, dbpls.ErrTransactionUnsupported) {
		t.Fatalf("Transaction(valid fn) error = %v, want ErrTransactionUnsupported", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() repeat error = %v", err)
	}
	if err := client.ExecSql(`INSERT INTO root.t VALUES (1)`); err == nil {
		t.Fatal("ExecSql after Close want error, got nil")
	}
}
