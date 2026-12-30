package iotdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	iotdbdrv "github.com/apache/iotdb-client-go/v2/database/driver"
	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
)

const (
	internalTimeoutDriverName = "dbpls-iotdb-internal-timeout-driver"
	internalPanicDriverName   = "dbpls-iotdb-internal-panic-driver"
)

var (
	internalPingCloseCount atomic.Int64
	internalQueryCalls     atomic.Int64
)

func init() {
	sql.Register(internalTimeoutDriverName, internalTimeoutDriver{})
	sql.Register(internalPanicDriverName, internalPanicDriver{})
}

type internalTimeoutDriver struct{}

func (internalTimeoutDriver) Open(dsn string) (driver.Conn, error) {
	return &internalTimeoutConn{dsn: dsn}, nil
}

type internalTimeoutConn struct {
	dsn string
}

func (c *internalTimeoutConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *internalTimeoutConn) Close() error {
	if c.dsn != "ok" {
		internalPingCloseCount.Add(1)
	}
	return nil
}

func (c *internalTimeoutConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func (c *internalTimeoutConn) Ping(ctx context.Context) error {
	switch c.dsn {
	case "slow-ping":
		<-ctx.Done()
		return ctx.Err()
	case "fail-ping":
		return errors.New("ping failed")
	case "expect-default-deadline":
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("missing ping deadline")
		}
		if remaining := time.Until(deadline); remaining < 4*time.Second || remaining > 6*time.Second {
			return fmt.Errorf("unexpected ping deadline remaining %v", remaining)
		}
		return nil
	case "expect-custom-deadline":
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("missing custom ping deadline")
		}
		if remaining := time.Until(deadline); remaining < time.Second || remaining > 2200*time.Millisecond {
			return fmt.Errorf("unexpected custom ping deadline remaining %v", remaining)
		}
		return nil
	default:
		return nil
	}
}

func (c *internalTimeoutConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	internalQueryCalls.Add(1)
	if c.dsn == "count-11" {
		return &internalRows{rows: [][]driver.Value{{int64(11)}}}, nil
	}
	if c.dsn == "page-separate-timeout" {
		if strings.Contains(query, "LIMIT") {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) < 70*time.Millisecond {
				return nil, errors.New("data phase deadline is not independent")
			}
			select {
			case <-time.After(10 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &internalRows{rows: [][]driver.Value{{int64(1)}}}, nil
		}
		select {
		case <-time.After(60 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &internalRows{rows: [][]driver.Value{{int64(1)}}}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

type internalRows struct {
	rows [][]driver.Value
	idx  int
}

func (r *internalRows) Columns() []string { return []string{"v"} }

func (r *internalRows) Close() error { return nil }

func (r *internalRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.idx]
	r.idx++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		}
	}
	return nil
}

func (c *internalTimeoutConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	internalQueryCalls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestInternalNewIoTDBDbValidation(t *testing.T) {
	if _, err := NewIoTDBDb(nil); !errors.Is(err, ErrNilConfig) {
		t.Fatalf("NewIoTDBDb(nil) error = %v, want ErrNilConfig", err)
	}
	for _, conf := range []*ConnectConfig{
		{MaxIdleConns: -1, DSN: "dsn", DeviceName: internalTimeoutDriverName},
		{MaxOpenConns: -1, DSN: "dsn", DeviceName: internalTimeoutDriverName},
		{MaxLifetimeS: -1, DSN: "dsn", DeviceName: internalTimeoutDriverName},
		{ConnMaxIdleTimeS: -1, DSN: "dsn", DeviceName: internalTimeoutDriverName},
	} {
		if _, err := NewIoTDBDb(conf); !errors.Is(err, ErrInvalidPoolConfig) {
			t.Fatalf("NewIoTDBDb(pool invalid) error = %v, want ErrInvalidPoolConfig", err)
		}
	}
	for _, conf := range []*ConnectConfig{
		{ConnectTimeoutS: -1, DSN: "dsn", DeviceName: internalTimeoutDriverName},
		{QueryTimeoutS: -1, DSN: "dsn", DeviceName: internalTimeoutDriverName},
	} {
		if _, err := NewIoTDBDb(conf); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("NewIoTDBDb(timeout invalid) error = %v, want ErrInvalidTimeout", err)
		}
	}
	if _, err := NewIoTDBDb(&ConnectConfig{
		DataBaseType: "mysql",
		DSN:          "dsn",
		DeviceName:   internalTimeoutDriverName,
	}); !errors.Is(err, ErrUnsupportedDBType) {
		t.Fatalf("NewIoTDBDb(unsupported) error = %v, want ErrUnsupportedDBType", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{
		DeviceName: internalTimeoutDriverName,
	}); !errors.Is(err, ErrEmptyDSN) {
		t.Fatalf("NewIoTDBDb(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{
		DSN:        "dsn",
		DeviceName: "dbpls-iotdb-not-exist-driver",
	}); err == nil {
		t.Fatal("NewIoTDBDb(unknown driver) want error, got nil")
	}
	if _, err := NewIoTDBClient(nil); !errors.Is(err, ErrNilConfig) {
		t.Fatalf("NewIoTDBClient(nil) error = %v, want ErrNilConfig", err)
	}
	if _, err := NewIoTDBClient(&ConnectConfig{
		DataBaseType: "mysql",
		DSN:          "dsn",
		DeviceName:   internalTimeoutDriverName,
	}); !errors.Is(err, ErrUnsupportedDBType) {
		t.Fatalf("NewIoTDBClient(unsupported) error = %v, want ErrUnsupportedDBType", err)
	}
}

func TestInternalConnectTimeoutAndClose(t *testing.T) {
	internalPingCloseCount.Store(0)
	start := time.Now()
	_, err := NewIoTDBDb(&ConnectConfig{
		DataBaseType:    string(DB_IoTDB),
		DeviceName:      internalTimeoutDriverName,
		DSN:             "slow-ping",
		ConnectTimeoutS: 1,
	})
	if err == nil {
		t.Fatal("NewIoTDBDb(slow ping) want timeout error, got nil")
	}
	if !strings.HasPrefix(err.Error(), "ping iotdb: ") {
		t.Fatalf("NewIoTDBDb(slow ping) error = %v, want ping iotdb prefix", err)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Fatalf("NewIoTDBDb(slow ping) elapsed = %v, want timeout wait", elapsed)
	}
	if internalPingCloseCount.Load() == 0 {
		t.Fatal("NewIoTDBDb(slow ping) did not close connection after ping failure")
	}

	_, err = NewIoTDBDb(&ConnectConfig{
		DataBaseType: string(DB_IoTDB),
		DeviceName:   internalTimeoutDriverName,
		DSN:          "fail-ping",
	})
	if err == nil || !strings.HasPrefix(err.Error(), "ping iotdb: ") || !strings.Contains(err.Error(), "ping failed") {
		t.Fatalf("NewIoTDBDb(fail ping) error = %v, want wrapped ping failed", err)
	}
	if internalPingCloseCount.Load() < 2 {
		t.Fatal("NewIoTDBDb(fail ping) did not close connection after ping failure")
	}
}

func TestInternalConnectDefaultsAndPools(t *testing.T) {
	// 默认数据库类型、默认连接超时 5 秒均可用。
	db, err := NewIoTDBDb(&ConnectConfig{
		DeviceName: internalTimeoutDriverName,
		DSN:        "ok",
	})
	if err != nil {
		t.Fatalf("NewIoTDBDb(default) error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	db, err = NewIoTDBDb(&ConnectConfig{
		DataBaseType:     string(DB_IoTDB),
		DeviceName:       internalTimeoutDriverName,
		DSN:              "ok",
		MaxIdleConns:     2,
		MaxOpenConns:     3,
		MaxLifetimeS:     30,
		ConnMaxIdleTimeS: 15,
		ConnectTimeoutS:  2,
	})
	if err != nil {
		t.Fatalf("NewIoTDBDb(pool) error = %v", err)
	}
	if got := db.Stats().MaxOpenConnections; got != 3 {
		t.Fatalf("MaxOpenConnections = %d, want 3", got)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestInternalDefaultDriverRegistered(t *testing.T) {
	found := false
	for _, name := range sql.Drivers() {
		if name == "iotdb" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("iotdb driver is not registered")
	}
	// 使用默认驱动时非法 DSN 在 sql.Open 前被校验，返回 ErrInvalidDSN。
	_, err := NewIoTDBDb(&ConnectConfig{DSN: "://"})
	if !errors.Is(err, ErrInvalidDSN) || !strings.HasPrefix(err.Error(), "dbpls: invalid dsn: ") {
		t.Fatalf("NewIoTDBDb(default driver bad dsn) error = %v, want invalid iotdb dsn", err)
	}
	// 合法 DSN 仅校验格式，不拨号真实端口。
	if err := validateIoTDBDSN("iotdb://root:root@127.0.0.1:6667"); err != nil {
		t.Fatalf("validateIoTDBDSN(valid) error = %v", err)
	}
}

func TestInternalQueryTimeout(t *testing.T) {
	db, err := sql.Open(internalTimeoutDriverName, "ok")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	client := &IoTDBClient{DataBase: db, queryTimeout: 20 * time.Millisecond}
	var dest []int
	if err := client.QuerySql(&dest, `SELECT value FROM root.t`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("QuerySql(timeout) error = %v, want DeadlineExceeded", err)
	}
	if err := client.ExecSql(`INSERT INTO root.t VALUES (1)`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecSql(timeout) error = %v, want DeadlineExceeded", err)
	}
	page := &PageData{PageSize: 1, PageCurrent: 1}
	if err := client.SelectByPage(`SELECT value FROM root.t`, &dest, page); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SelectByPage(timeout) error = %v, want DeadlineExceeded", err)
	}
	if err := client.SelectByPageWithCount(`SELECT value FROM root.t`, `SELECT count(*) FROM root.t`, &dest, page); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SelectByPageWithCount(timeout) error = %v, want DeadlineExceeded", err)
	}

	// 零超时使用 Background（无 deadline）。
	zeroClient := &IoTDBClient{DataBase: db}
	ctx, cancel := zeroClient.newContext(context.Background())
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("zero timeout context has deadline, want none")
	}

	// newContext 基于传入 ctx 派生，保留更早的 deadline。
	parent, parentCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer parentCancel()
	parentDeadline, _ := parent.Deadline()
	derivedClient := &IoTDBClient{queryTimeout: time.Second}
	derived, derivedCancel := derivedClient.newContext(parent)
	defer derivedCancel()
	derivedDeadline, ok := derived.Deadline()
	if !ok || derivedDeadline.After(parentDeadline) {
		t.Fatalf("derived deadline = %v, want not after %v", derivedDeadline, parentDeadline)
	}

	// 配置构造客户端时 QueryTimeoutS 被转换为内部超时。
	confClient, err := NewIoTDBClient(&ConnectConfig{
		DeviceName:    internalTimeoutDriverName,
		DSN:           "ok",
		QueryTimeoutS: 3,
	})
	if err != nil {
		t.Fatalf("NewIoTDBClient() error = %v", err)
	}
	t.Cleanup(func() { _ = confClient.Close() })
	if confClient.queryTimeout != 3*time.Second {
		t.Fatalf("queryTimeout = %v, want 3s", confClient.queryTimeout)
	}
	confCtx, confCancel := confClient.newContext(context.Background())
	defer confCancel()
	deadline, ok := confCtx.Deadline()
	if !ok || time.Until(deadline) > 3*time.Second {
		t.Fatalf("conf context deadline = %v, ok = %v", deadline, ok)
	}
}

func TestInternalSelectByPageIndependentTimeouts(t *testing.T) {
	db, err := sql.Open(internalTimeoutDriverName, "page-separate-timeout")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	client := &IoTDBClient{DataBase: db, queryTimeout: 100 * time.Millisecond}

	var dest []int
	page := &PageData{PageSize: 1, PageCurrent: 1}
	if err := client.SelectByPage(`SELECT v FROM root.t ORDER BY time`, &dest, page); err != nil {
		t.Fatalf("SelectByPage(independent ctx) error = %v", err)
	}
	if page.Count != 1 || len(dest) != 1 {
		t.Fatalf("page=%+v dest=%v, want Count=1 len=1", page, dest)
	}

	var dest2 []int
	page2 := &PageData{PageSize: 1, PageCurrent: 1}
	if err := client.SelectByPageWithCount(
		`SELECT v FROM root.t WHERE x = ?`,
		`SELECT count(*) FROM root.t WHERE x = ?`,
		&dest2, page2, "a",
	); err != nil {
		t.Fatalf("SelectByPageWithCount(independent ctx) error = %v", err)
	}
	if page2.Count != 1 || len(dest2) != 1 {
		t.Fatalf("page2=%+v dest2=%v, want Count=1 len=1", page2, dest2)
	}
}

func TestInternalSharedErrorIdentity(t *testing.T) {
	pairs := []struct {
		name string
		got  error
		want error
	}{
		{"ErrNilConfig", ErrNilConfig, dberr.ErrNilConfig},
		{"ErrNilDB", ErrNilDB, dberr.ErrNilDB},
		{"ErrNilContext", ErrNilContext, dberr.ErrNilContext},
		{"ErrNilPage", ErrNilPage, dberr.ErrNilPage},
		{"ErrInvalidPageSize", ErrInvalidPageSize, dberr.ErrInvalidPageSize},
		{"ErrInvalidPageCurrent", ErrInvalidPageCurrent, dberr.ErrInvalidPageCurrent},
		{"ErrEmptySQL", ErrEmptySQL, dberr.ErrEmptySQL},
		{"ErrNilDestination", ErrNilDestination, dberr.ErrNilDestination},
		{"ErrUnsupportedDBType", ErrUnsupportedDBType, dberr.ErrUnsupportedDBType},
		{"ErrInvalidPoolConfig", ErrInvalidPoolConfig, dberr.ErrInvalidPoolConfig},
		{"ErrNilTransactionFunc", ErrNilTransactionFunc, dberr.ErrNilTransactionFunc},
		{"ErrTransactionUnsupported", ErrTransactionUnsupported, dberr.ErrTransactionUnsupported},
		{"ErrPlaceholderMismatch", ErrPlaceholderMismatch, dberr.ErrPlaceholderMismatch},
		{"ErrParamCountMismatch", ErrParamCountMismatch, dberr.ErrPlaceholderMismatch},
		{"ErrMixedPlaceholders", ErrMixedPlaceholders, dberr.ErrMixedPlaceholders},
		{"ErrInvalidTimeout", ErrInvalidTimeout, dberr.ErrInvalidTimeout},
		{"ErrUnsupportedPagination", ErrUnsupportedPagination, dberr.ErrUnsupportedPagination},
		{"ErrInvalidCount", ErrInvalidCount, dberr.ErrInvalidCount},
		{"ErrInvalidCountResult", ErrInvalidCountResult, dberr.ErrInvalidCountResult},
		{"ErrEmptyDSN", ErrEmptyDSN, dberr.ErrEmptyDSN},
		{"ErrInvalidDSN", ErrInvalidDSN, dberr.ErrInvalidDSN},
	}
	for _, tc := range pairs {
		if tc.got != tc.want {
			t.Fatalf("%s identity mismatch: got %p want %p", tc.name, tc.got, tc.want)
		}
	}
	if ErrParamCountMismatch != ErrPlaceholderMismatch {
		t.Fatal("ErrParamCountMismatch must be alias of ErrPlaceholderMismatch")
	}
}

func TestInternalValidateIoTDBDSN(t *testing.T) {
	badDSNs := []struct {
		dsn        string
		wantSubstr string
	}{
		{"://", ""},
		{"http://127.0.0.1:6667", "unsupported scheme"},
		{"iotdb://", "missing host"},
		{"iotdb://:6667", "invalid address"},
		{"iotdb://127.0.0.1", "invalid address"},
		{"iotdb://127.0.0.1:abc", "invalid port"},
		{"iotdb://127.0.0.1:0", "invalid port"},
		{"iotdb://127.0.0.1:70000", "invalid port"},
		{"iotdb://host1:6667,badhost", "invalid port"},
		{"iotdb://root:root@127.0.0.1:6667?fetch_size=abc", "fetch size"},
		{"iotdb://root:root@127.0.0.1:6667?fetch_size=0", "fetch_size must be greater than 0"},
		{"iotdb://root:root@127.0.0.1:6667?fetch_size=-1", "fetch_size must be greater than 0"},
		{"iotdb://root:root@127.0.0.1:6667?connect_retry_max=xyz", "connect retry"},
		{"iotdb://root:root@127.0.0.1:6667?connect_retry_max=-1", "connect_retry_max must not be negative"},
		{"iotdb://root:root@127.0.0.1:6667?time_zone=NoSuch/Zone", "invalid time_zone"},
	}
	for _, tc := range badDSNs {
		err := validateIoTDBDSN(tc.dsn)
		if !errors.Is(err, ErrInvalidDSN) {
			t.Fatalf("validateIoTDBDSN(%q) error = %v, want ErrInvalidDSN", tc.dsn, err)
		}
		if !strings.HasPrefix(err.Error(), "dbpls: invalid dsn: ") {
			t.Fatalf("validateIoTDBDSN(%q) error = %v, want dbpls prefix", tc.dsn, err)
		}
		if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
			t.Fatalf("validateIoTDBDSN(%q) error = %v, want contain %q", tc.dsn, err, tc.wantSubstr)
		}
	}

	// url.Parse 与 ParseDSN 的底层错误链必须保留。
	var parseErr error
	if _, err := url.Parse("://"); err == nil {
		t.Fatal("url.Parse(://) expected error")
	} else {
		parseErr = err
	}
	if err := validateIoTDBDSN("://"); !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("validateIoTDBDSN(://) error = %v", err)
	} else if errors.Unwrap(err) == nil && !strings.Contains(err.Error(), parseErr.Error()) {
		t.Fatalf("validateIoTDBDSN(://) did not preserve underlying error: %v", err)
	}
	if err := validateIoTDBDSN("iotdb://root:root@127.0.0.1:6667?fetch_size=abc"); err == nil || !strings.Contains(err.Error(), "fetch size invalid value") {
		t.Fatalf("validateIoTDBDSN(bad fetch) error = %v, want driver ParseDSN message", err)
	}

	validDSNs := []string{
		"iotdb://root:root@127.0.0.1:6667",
		"iotdb://root:root@127.0.0.1:6667?fetch_size=1024&time_zone=UTC&connect_retry_max=1",
		"iotdb://root:root@127.0.0.1:6667?connect_retry_max=0",
		"iotdb://127.0.0.1:1,127.0.0.1:2",
	}
	for _, dsn := range validDSNs {
		if err := validateIoTDBDSN(dsn); err != nil {
			t.Fatalf("validateIoTDBDSN(%q) error = %v", dsn, err)
		}
	}
}

func TestInternalPlaceholderScanAndValidation(t *testing.T) {
	scanCases := []struct {
		sql  string
		want iotdbPlaceholderInfo
	}{
		{"SELECT ?, $1, @a", iotdbPlaceholderInfo{positional: 1, numericSeen: true, numericMax: 1, named: map[string]struct{}{"a": {}}}},
		{"SELECT ? -- comment ?\n, $2", iotdbPlaceholderInfo{positional: 1, numericSeen: true, numericMax: 2, named: map[string]struct{}{}}},
		{"SELECT /* ? $1 */ @a ?", iotdbPlaceholderInfo{positional: 1, numericSeen: false, numericMax: 0, named: map[string]struct{}{"a": {}}}},
		{"SELECT 'a''?' , '\\'?' FROM t", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT \"a?\" , `b$1`, @x1", iotdbPlaceholderInfo{positional: 1, numericSeen: true, numericMax: 1, named: map[string]struct{}{"x1": {}}}},
		{"SELECT 'a\\\\?', 'a\\'?'", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT 'unterminated ?", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT -- $1 ?\r @a", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{"a": {}}}},
		{"SELECT -- $1 ?", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT /* $1 ?", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT \\? , $1", iotdbPlaceholderInfo{positional: 0, numericSeen: true, numericMax: 1, named: map[string]struct{}{}}},
		{"SELECT $a, ?, @", iotdbPlaceholderInfo{positional: 1, named: map[string]struct{}{}}},
		{"SELECT `unterminated ?", iotdbPlaceholderInfo{positional: 1, named: map[string]struct{}{}}},
		{"SELECT plain FROM t", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT ''", iotdbPlaceholderInfo{positional: 0, named: map[string]struct{}{}}},
		{"SELECT $1", iotdbPlaceholderInfo{positional: 0, numericSeen: true, numericMax: 1, named: map[string]struct{}{}}},
		{"SELECT $999999999999999999999999999999", iotdbPlaceholderInfo{positional: 0, numericSeen: true, numericMax: maxIoTDBInt(), named: map[string]struct{}{}}},
	}
	for _, tc := range scanCases {
		got := scanIoTDBPlaceholders(tc.sql)
		if got.positional != tc.want.positional || got.numericSeen != tc.want.numericSeen || got.numericMax != tc.want.numericMax {
			t.Fatalf("scanIoTDBPlaceholders(%q) = %+v, want %+v", tc.sql, got, tc.want)
		}
		if len(got.named) != len(tc.want.named) {
			t.Fatalf("scanIoTDBPlaceholders(%q) named = %v, want %v", tc.sql, got.named, tc.want.named)
		}
		for name := range tc.want.named {
			if _, ok := got.named[name]; !ok {
				t.Fatalf("scanIoTDBPlaceholders(%q) missing named %q", tc.sql, name)
			}
		}
	}

	validCases := []struct {
		sql  string
		args []any
	}{
		{`SELECT ?`, []any{1}},
		{`SELECT ?, ?`, []any{1, 2}},
		{`SELECT $1, $1, $2`, []any{1, 2}},
		{`SELECT @a, @b`, []any{sql.Named("a", 1), sql.Named("b", 2)}},
		{`SELECT @a, @a`, []any{iotdbdrv.NamedValue{Name: "a", Value: 1}}},
		{`SELECT @a`, []any{iotdbdrv.NamedDateValue{Name: "a", Value: time.Unix(0, 0)}}},
		{`SELECT @a`, []any{driver.NamedValue{Name: "a", Value: 1}}},
		{`SELECT plain SQL`, nil},
		{`SELECT '?', -- ?` + "\n" + `FROM t`, nil},
		{`SELECT \?`, nil},
		{`SELECT ?`, []any{driver.NamedValue{Value: 1}}},
	}
	for _, tc := range validCases {
		if err := validateIoTDBArgs(tc.sql, tc.args); err != nil {
			t.Fatalf("validateIoTDBArgs(%q, %#v) error = %v", tc.sql, tc.args, err)
		}
	}

	mismatchCases := []struct {
		sql  string
		args []any
	}{
		{`SELECT ?`, nil},
		{`SELECT ?`, []any{1, 2}},
		{`SELECT plain`, []any{1}},
		{`SELECT $1`, nil},
		{`SELECT $0`, []any{1}},
		{`SELECT $1`, []any{1, 2}},
		{`SELECT $1, $3`, []any{1, 2}},
		{`SELECT $01`, []any{1}},
		{`SELECT @a`, nil},
		{`SELECT @a`, []any{sql.Named("b", 1)}},
		{`SELECT @a`, []any{sql.Named("a", 1), sql.Named("b", 2)}},
		{`SELECT @a`, []any{sql.Named("a", 1), sql.Named("a", 2)}},
		{`SELECT plain`, []any{sql.Named("a", 1)}},
	}
	for _, tc := range mismatchCases {
		err := validateIoTDBArgs(tc.sql, tc.args)
		if !errors.Is(err, ErrPlaceholderMismatch) {
			t.Fatalf("validateIoTDBArgs(%q, %#v) error = %v, want ErrPlaceholderMismatch", tc.sql, tc.args, err)
		}
		if errors.Is(err, ErrMixedPlaceholders) {
			// 同一占位符形式但数量不匹配不应归类为 mixed。
			// 注意：混用错误同时保留 ErrPlaceholderMismatch 链，这里只检查没有其它 mixed 条件。
			// SQL 无/单形式占位符场景下不应命中。
			if strings.Contains(tc.sql, "$") && strings.Contains(tc.sql, "@") {
				t.Fatalf("unexpected mixed for %q", tc.sql)
			}
		}
	}

	mixedCases := []struct {
		sql  string
		args []any
	}{
		{`SELECT ? , $1`, []any{1}},
		{`SELECT ? , @a`, []any{sql.Named("a", 1)}},
		{`SELECT $1 , @a`, []any{sql.Named("a", 1)}},
		{`SELECT ?`, []any{sql.Named("a", 1)}},
		{`SELECT $1`, []any{sql.Named("a", 1)}},
		{`SELECT @a`, []any{1}},
		{`SELECT plain`, []any{sql.Named("a", 1), 2}},
		{`SELECT plain`, []any{1, sql.Named("a", 2)}},
	}
	for _, tc := range mixedCases {
		err := validateIoTDBArgs(tc.sql, tc.args)
		if !errors.Is(err, ErrMixedPlaceholders) || !errors.Is(err, ErrPlaceholderMismatch) {
			t.Fatalf("validateIoTDBArgs(%q, %#v) error = %v, want mixed + mismatch", tc.sql, tc.args, err)
		}
	}
}

func TestInternalCountArgsForSQL(t *testing.T) {
	valid := []struct {
		sql  string
		args []any
		want []any
	}{
		{`SELECT id FROM t`, []any{1}, nil},
		{`SELECT id FROM t WHERE a = ?`, []any{1, 2}, []any{1}},
		{`SELECT id FROM t WHERE a = $2`, []any{1, 2, 3}, []any{1, 2}},
		{`SELECT id FROM t WHERE a = $1`, []any{1, 2}, []any{1}},
		{`SELECT id FROM t WHERE a = @a`, []any{sql.Named("a", 1), sql.Named("b", 2)}, []any{sql.Named("a", 1)}},
		{`SELECT id FROM t WHERE a = @a`, []any{sql.Named("a", 1), sql.Named("a", 2)}, []any{sql.Named("a", 1)}},
	}
	for _, tc := range valid {
		got, err := iotdbCountArgsForSQL(tc.sql, tc.args)
		if err != nil {
			t.Fatalf("iotdbCountArgsForSQL(%q) error = %v", tc.sql, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("iotdbCountArgsForSQL(%q) = %#v, want %#v", tc.sql, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("iotdbCountArgsForSQL(%q)[%d] = %#v, want %#v", tc.sql, i, got[i], tc.want[i])
			}
		}
	}

	invalid := []struct {
		sql  string
		args []any
		want error
	}{
		{`SELECT ? , $1`, []any{1}, ErrMixedPlaceholders},
		{`SELECT @a , ?`, []any{1}, ErrMixedPlaceholders},
		{`SELECT @a`, []any{1}, ErrMixedPlaceholders},
		{`SELECT @a`, nil, ErrPlaceholderMismatch},
		{`SELECT $0`, nil, ErrPlaceholderMismatch},
		{`SELECT $01`, []any{1}, ErrPlaceholderMismatch},
		{`SELECT $2`, []any{1}, ErrPlaceholderMismatch},
		{`SELECT ?`, nil, ErrPlaceholderMismatch},
	}
	for _, tc := range invalid {
		if _, err := iotdbCountArgsForSQL(tc.sql, tc.args); !errors.Is(err, tc.want) {
			t.Fatalf("iotdbCountArgsForSQL(%q) error = %v, want %v", tc.sql, err, tc.want)
		}
	}
}

func TestInternalTimeoutOverflowAndPoolApplyErrors(t *testing.T) {
	if _, err := NewIoTDBDb(&ConnectConfig{
		DeviceName:      internalTimeoutDriverName,
		DSN:             "ok",
		ConnectTimeoutS: math.MaxInt,
	}); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("NewIoTDBDb(connect timeout overflow) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{
		DeviceName:    internalTimeoutDriverName,
		DSN:           "ok",
		QueryTimeoutS: math.MaxInt,
	}); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("NewIoTDBDb(query timeout overflow) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{
		DeviceName:   internalTimeoutDriverName,
		DSN:          "ok",
		MaxLifetimeS: math.MaxInt,
	}); !errors.Is(err, ErrInvalidPoolConfig) {
		t.Fatalf("NewIoTDBDb(lifetime overflow) error = %v, want ErrInvalidPoolConfig", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{
		DeviceName:       internalTimeoutDriverName,
		DSN:              "ok",
		ConnMaxIdleTimeS: math.MaxInt,
	}); !errors.Is(err, ErrInvalidPoolConfig) {
		t.Fatalf("NewIoTDBDb(idle timeout overflow) error = %v, want ErrInvalidPoolConfig", err)
	}
	if _, err := NewIoTDBClient(&ConnectConfig{
		DeviceName:    internalTimeoutDriverName,
		DSN:           "ok",
		QueryTimeoutS: -1,
	}); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("NewIoTDBClient(negative query timeout) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := NewIoTDBClient(&ConnectConfig{
		DeviceName:    internalTimeoutDriverName,
		DSN:           "ok",
		QueryTimeoutS: math.MaxInt,
	}); !errors.Is(err, ErrInvalidTimeout) {
		t.Fatalf("NewIoTDBClient(query timeout overflow) error = %v, want ErrInvalidTimeout", err)
	}
}

func TestInternalPingDefaultTimeout(t *testing.T) {
	db, err := NewIoTDBDb(&ConnectConfig{
		DeviceName: internalTimeoutDriverName,
		DSN:        "expect-default-deadline",
	})
	if err != nil {
		t.Fatalf("NewIoTDBDb(default ping deadline) error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	client := &IoTDBClient{DataBase: db}
	if err := client.PingContext(context.Background()); err != nil {
		t.Fatalf("PingContext(default timeout) error = %v", err)
	}
	if err := client.Ping(); err != nil {
		t.Fatalf("Ping(default timeout) error = %v", err)
	}
}

func TestInternalPingUsesConnectTimeout(t *testing.T) {
	client, err := NewIoTDBClient(&ConnectConfig{
		DeviceName:    internalTimeoutDriverName,
		DSN:           "expect-default-deadline",
		QueryTimeoutS: 60,
	})
	if err != nil {
		t.Fatalf("NewIoTDBClient(default) error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if client.connectTimeout != 5*time.Second {
		t.Fatalf("connectTimeout = %v, want 5s", client.connectTimeout)
	}
	if err := client.Ping(); err != nil {
		t.Fatalf("Ping(QueryTimeoutS large) error = %v", err)
	}

	custom, err := NewIoTDBClient(&ConnectConfig{
		DeviceName:      internalTimeoutDriverName,
		DSN:             "expect-custom-deadline",
		ConnectTimeoutS: 2,
		QueryTimeoutS:   60,
	})
	if err != nil {
		t.Fatalf("NewIoTDBClient(custom) error = %v", err)
	}
	t.Cleanup(func() { _ = custom.Close() })
	if custom.connectTimeout != 2*time.Second {
		t.Fatalf("custom connectTimeout = %v, want 2s", custom.connectTimeout)
	}
	if err := custom.PingContext(context.Background()); err != nil {
		t.Fatalf("PingContext(ConnectTimeoutS=2) error = %v", err)
	}
}

func TestInternalDSNUnknownParamAndMalformedQuery(t *testing.T) {
	bad := []struct {
		dsn  string
		want string
	}{
		{"iotdb://root:root@127.0.0.1:6667?unknown=1", "unknown query parameter"},
		{"iotdb://root:root@127.0.0.1:6667?fetch_size=10&bad=2", "unknown query parameter"},
		{"iotdb://root:root@127.0.0.1:6667?fetch_size=%zz", "invalid query parameters"},
	}
	for _, tc := range bad {
		err := validateIoTDBDSN(tc.dsn)
		if !errors.Is(err, ErrInvalidDSN) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("validateIoTDBDSN(%q) error = %v, want ErrInvalidDSN containing %q", tc.dsn, err, tc.want)
		}
	}
	if err := validateIoTDBDSN("iotdb://root:root@127.0.0.1:6667?fetch_size=%zz"); err == nil || !strings.Contains(err.Error(), "invalid URL escape") {
		t.Fatalf("validateIoTDBDSN(malformed query) error = %v, want underlying escape error chain", err)
	}
	for _, dsn := range []string{
		"iotdb://127.0.0.1:6667?username=u&password=p",
		"iotdb://root:root@127.0.0.1:6667?username=new&password=new",
	} {
		if err := validateIoTDBDSN(dsn); err != nil {
			t.Fatalf("validateIoTDBDSN(%q) error = %v", dsn, err)
		}
	}
}

func TestInternalCountResultOverflow(t *testing.T) {
	db, err := sql.Open(internalTimeoutDriverName, "count-11")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	old := maxIoTDBCountInt64
	maxIoTDBCountInt64 = 10
	defer func() { maxIoTDBCountInt64 = old }()
	client := &IoTDBClient{DataBase: db}
	got, err := client.countByQuery(context.Background(), "SELECT count(*) FROM root.t", nil)
	if got != 0 || !errors.Is(err, ErrInvalidCountResult) || !strings.Contains(err.Error(), "overflows int") {
		t.Fatalf("countByQuery(overflow) = (%d, %v), want 0 + overflow error", got, err)
	}
}

type internalPanicDriver struct{}

func (internalPanicDriver) Open(dsn string) (driver.Conn, error) {
	return &internalPanicConn{dsn: dsn}, nil
}

type internalPanicConn struct {
	dsn string
}

func (c *internalPanicConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}

func (c *internalPanicConn) Close() error {
	if c.dsn == "panic-close-conn" {
		panic("boom conn close")
	}
	return nil
}

func (c *internalPanicConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin not supported")
}

func markPanicCtxCanceled(ctx context.Context) {
	if flag, ok := ctx.Value(panicCancelFlagKey{}).(*atomic.Bool); ok {
		flag.Store(true)
	}
}

type panicCancelFlagKey struct{}

type panicCancelCtx struct {
	context.Context
	flag *atomic.Bool
}

func (c *panicCancelCtx) Value(key any) any {
	if _, ok := key.(panicCancelFlagKey); ok {
		return c.flag
	}
	return c.Context.Value(key)
}

func (c *panicCancelCtx) Err() error {
	if c.flag.Load() {
		return context.Canceled
	}
	return nil
}

func (c *internalPanicConn) Ping(ctx context.Context) error {
	switch c.dsn {
	case "panic-ping":
		panic("boom ping")
	case "panic-cancel-ping":
		markPanicCtxCanceled(ctx)
		panic("boom canceled ping")
	default:
		return nil
	}
}

func (c *internalPanicConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch c.dsn {
	case "panic-query":
		panic("boom query")
	case "panic-cancel-query":
		markPanicCtxCanceled(ctx)
		panic("boom query")
	case "panic-next":
		return &internalPanicRows{panicNext: true}, nil
	case "panic-close":
		return &internalPanicRows{panicClose: true}, nil
	case "panic-page-data":
		if strings.Contains(query, "LIMIT") {
			return &internalPanicRows{panicNext: true}, nil
		}
		return &internalRows{rows: [][]driver.Value{{int64(1)}}}, nil
	case "panic-count":
		return &internalPanicRows{panicNext: true}, nil
	case "panic-count-close":
		return &internalPanicRows{panicClose: true}, nil
	default:
		return &internalRows{rows: [][]driver.Value{{int64(1)}}}, nil
	}
}

func (c *internalPanicConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	switch c.dsn {
	case "panic-exec":
		panic("boom exec")
	case "panic-cancel-exec":
		markPanicCtxCanceled(ctx)
		panic("boom canceled exec")
	default:
		return driver.RowsAffected(0), nil
	}
}

type internalPanicRows struct {
	panicNext  bool
	panicClose bool
	done       bool
}

func (r *internalPanicRows) Columns() []string { return []string{"v"} }

func (r *internalPanicRows) Close() error {
	if r.panicClose {
		panic("boom rows close")
	}
	return nil
}

func (r *internalPanicRows) Next(dest []driver.Value) error {
	if r.panicNext {
		panic("boom rows next")
	}
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

func TestInternalDriverPanicRecovery(t *testing.T) {
	open := func(t *testing.T, dsn string) *IoTDBClient {
		t.Helper()
		db, err := sql.Open(internalPanicDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open(%q) error = %v", dsn, err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return &IoTDBClient{DataBase: db}
	}

	queryClient := open(t, "panic-query")
	var dest []int
	err := queryClient.QuerySql(&dest, `SELECT v FROM root.t`)
	if err == nil || !strings.Contains(err.Error(), "dbpls: iotdb driver panic in query: boom query") {
		t.Fatalf("QuerySql(panic) error = %v", err)
	}

	nextClient := open(t, "panic-next")
	err = nextClient.QuerySql(&dest, `SELECT v FROM root.t`)
	if err == nil || !strings.Contains(err.Error(), "boom rows next") {
		t.Fatalf("QuerySql(rows panic) error = %v", err)
	}

	closeClient := open(t, "panic-close")
	err = closeClient.QuerySql(&dest, `SELECT v FROM root.t`)
	if err == nil || !strings.Contains(err.Error(), "boom rows close") {
		t.Fatalf("QuerySql(close panic) error = %v", err)
	}

	execClient := open(t, "panic-exec")
	err = execClient.ExecSql(`INSERT INTO root.t VALUES (1)`)
	if err == nil || !strings.Contains(err.Error(), "dbpls: iotdb driver panic in exec: boom exec") {
		t.Fatalf("ExecSql(panic) error = %v", err)
	}

	pingClient := open(t, "panic-ping")
	err = pingClient.Ping()
	if err == nil || !strings.Contains(err.Error(), "dbpls: iotdb driver panic in ping: boom ping") {
		t.Fatalf("Ping(panic) error = %v", err)
	}
	_, err = NewIoTDBDb(&ConnectConfig{DeviceName: internalPanicDriverName, DSN: "panic-ping"})
	if err == nil || !strings.HasPrefix(err.Error(), "ping iotdb: ") || !strings.Contains(err.Error(), "boom ping") {
		t.Fatalf("NewIoTDBDb(ping panic) error = %v", err)
	}

	cancelFlag := &atomic.Bool{}
	canceled := &panicCancelCtx{Context: context.Background(), flag: cancelFlag}
	cancelQuery := open(t, "panic-cancel-query")
	err = cancelQuery.QuerySqlContext(canceled, &dest, `SELECT v FROM root.t`)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "boom query") {
		t.Fatalf("QuerySqlContext(canceled panic) error = %v, want canceled + panic", err)
	}
	cancelFlag.Store(false)
	cancelExec := open(t, "panic-cancel-exec")
	err = cancelExec.ExecSqlContext(canceled, `INSERT INTO root.t VALUES (1)`)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "boom canceled exec") {
		t.Fatalf("ExecSqlContext(canceled panic) error = %v, want canceled + panic", err)
	}
	cancelFlag.Store(false)
	cancelPing := open(t, "panic-cancel-ping")
	err = cancelPing.PingContext(canceled)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "boom canceled ping") {
		t.Fatalf("PingContext(canceled panic) error = %v, want canceled + panic", err)
	}

	pageDataClient := open(t, "panic-page-data")
	page := &PageData{PageSize: 1, PageCurrent: 1}
	err = pageDataClient.SelectByPage(`SELECT v FROM root.t`, &dest, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: data query: ") || !strings.Contains(err.Error(), "boom rows next") {
		t.Fatalf("SelectByPage(data panic) error = %v", err)
	}
	if page.Count != 0 || page.PageCount != 0 {
		t.Fatalf("page after data panic = %+v, want unchanged", page)
	}

	streamClient := open(t, "panic-next")
	err = streamClient.SelectByPage(`SELECT v FROM root.t`, &dest, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: count query: ") || !strings.Contains(err.Error(), "boom rows next") {
		t.Fatalf("SelectByPage(stream panic) error = %v", err)
	}

	countClient := open(t, "panic-count")
	err = countClient.SelectByPageWithCount(`SELECT v FROM root.t`, `SELECT count(*) FROM root.t`, &dest, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: count query: ") || !strings.Contains(err.Error(), "boom rows next") {
		t.Fatalf("SelectByPageWithCount(panic) error = %v", err)
	}

	countCloseClient := open(t, "panic-count-close")
	err = countCloseClient.SelectByPageWithCount(`SELECT v FROM root.t`, `SELECT count(*) FROM root.t`, &dest, page)
	if err == nil || !strings.HasPrefix(err.Error(), "dbpls: count query: ") || !strings.Contains(err.Error(), "boom rows close") {
		t.Fatalf("SelectByPageWithCount(close panic) error = %v", err)
	}

	closeConnClient := open(t, "panic-close-conn")
	if err := closeConnClient.ExecSql(`INSERT INTO root.t VALUES (1)`); err != nil {
		t.Fatalf("ExecSql(close conn setup) error = %v", err)
	}
	err = closeConnClient.Close()
	if err == nil || !strings.Contains(err.Error(), "dbpls: iotdb driver panic in close: boom conn close") {
		t.Fatalf("Close(panic) error = %v", err)
	}
}

func TestInternalCountByStreamArgMismatch(t *testing.T) {
	client := &IoTDBClient{}
	count, err := client.countByStream(context.Background(), `SELECT ? , $1`, []any{1})
	if count != 0 || !errors.Is(err, ErrMixedPlaceholders) {
		t.Fatalf("countByStream(mixed stripped) = (%d, %v), want 0 + ErrMixedPlaceholders", count, err)
	}
}

func TestInternalApplyPoolConfigErrorClosesDB(t *testing.T) {
	old := applyPoolConfig
	applyPoolConfig = func(*sql.DB, sqlcontract.PoolConfig) error {
		return errors.New("apply pool failed")
	}
	defer func() { applyPoolConfig = old }()
	_, err := NewIoTDBDb(&ConnectConfig{
		DeviceName: internalTimeoutDriverName,
		DSN:        "close-check",
	})
	if err == nil || err.Error() != "apply pool failed" {
		t.Fatalf("NewIoTDBDb(apply pool error) error = %v, want apply pool failed", err)
	}
}
