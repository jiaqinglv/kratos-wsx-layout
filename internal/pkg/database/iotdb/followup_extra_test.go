package iotdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"net/url"
	"sync"
	"testing"
	"time"

	iotdbdrv "github.com/apache/iotdb-client-go/v2/database/driver"
)

type extraNamedBytes []byte
type extraNamedFloat32 float32
type extraNamedFloat64 float64

func TestIoTDBParamNormalizationBoundaries(t *testing.T) {
	nonFinite := []any{
		math.NaN(), math.Inf(1), math.Inf(-1),
		float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)),
		extraNamedFloat32(math.NaN()), extraNamedFloat32(math.Inf(1)),
		extraNamedFloat64(math.NaN()), extraNamedFloat64(math.Inf(-1)),
		sql.Named("a", math.NaN()),
		iotdbdrv.NamedValue{Name: "a", Value: math.Inf(1)},
		driver.NamedValue{Name: "a", Value: float32(math.Inf(-1))},
	}
	for _, arg := range nonFinite {
		if _, err := normalizeIoTDBParam(arg); !errors.Is(err, ErrUnsupportedParamType) {
			t.Fatalf("normalizeIoTDBParam(%T) error = %v, want ErrUnsupportedParamType", arg, err)
		}
	}
	for _, arg := range []any{float64(1.5), float32(1.5), extraNamedFloat64(2.5), extraNamedFloat32(2.5)} {
		if _, err := normalizeIoTDBParam(arg); err != nil {
			t.Fatalf("normalizeIoTDBParam(%T) error = %v", arg, err)
		}
	}

	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	got, err := normalizeIoTDBParam(iotdbdrv.NamedValue{Name: "", Value: int32(7)})
	if err != nil || got != int64(7) {
		t.Fatalf("normalizeIoTDBParam(empty named value) = %#v, %v, want int64(7)", got, err)
	}
	got, err = normalizeIoTDBParam(iotdbdrv.NamedDateValue{Name: "", Value: now})
	if tm, ok := got.(time.Time); err != nil || !ok || !tm.Equal(now) {
		t.Fatalf("normalizeIoTDBParam(empty named date value) = %#v, %v, want time", got, err)
	}
	got, err = normalizeIoTDBParam(iotdbdrv.NamedValue{Name: "a", Value: int32(8)})
	if nv, ok := got.(iotdbdrv.NamedValue); err != nil || !ok || nv.Name != "a" || nv.Value != int64(8) {
		t.Fatalf("normalizeIoTDBParam(named value) = %#v, %v", got, err)
	}
	got, err = normalizeIoTDBParam(iotdbdrv.NamedDateValue{Name: "a", Value: now})
	if nv, ok := got.(iotdbdrv.NamedDateValue); err != nil || !ok || nv.Name != "a" || !nv.Value.Equal(now) {
		t.Fatalf("normalizeIoTDBParam(named date value) = %#v, %v", got, err)
	}

	args, err := normalizeIoTDBArgs("SELECT ?", []any{iotdbdrv.NamedValue{Name: "", Value: int64(1)}})
	if err != nil || len(args) != 1 || args[0] != int64(1) {
		t.Fatalf("normalizeIoTDBArgs(empty named value) = %#v, %v", args, err)
	}
	args, err = normalizeIoTDBArgs("SELECT ?", []any{iotdbdrv.NamedDateValue{Name: "", Value: now}})
	if err != nil || len(args) != 1 {
		t.Fatalf("normalizeIoTDBArgs(empty named date value) = %#v, %v", args, err)
	}
	if _, err := normalizeIoTDBArgs("SELECT @a", []any{iotdbdrv.NamedDateValue{Name: "", Value: now}}); !errors.Is(err, ErrPlaceholderMismatch) {
		t.Fatalf("normalizeIoTDBArgs(empty named date with @) error = %v, want ErrPlaceholderMismatch", err)
	}

	orig := []byte("abc")
	norm, err := normalizeIoTDBParam(orig)
	if err != nil {
		t.Fatalf("normalizeIoTDBParam(bytes) error = %v", err)
	}
	nb := norm.([]byte)
	orig[0] = 'X'
	if string(nb) != "abc" {
		t.Fatalf("normalized bytes aliased input: %q", nb)
	}
	nb[1] = 'Y'
	if string(orig) != "Xbc" {
		t.Fatalf("input bytes aliased normalized: %q", orig)
	}

	named := extraNamedBytes("xyz")
	norm, err = normalizeIoTDBParam(named)
	if err != nil {
		t.Fatalf("normalizeIoTDBParam(named bytes) error = %v", err)
	}
	nnb := norm.([]byte)
	named[0] = 'Q'
	if string(nnb) != "xyz" {
		t.Fatalf("normalized named bytes aliased input: %q", nnb)
	}

	wrapped, err := normalizeIoTDBParam(sql.NamedArg{Name: "a", Value: orig})
	if err != nil {
		t.Fatalf("normalizeIoTDBParam(named bytes arg) error = %v", err)
	}
	wrappedBytes := wrapped.(sql.NamedArg).Value.([]byte)
	orig[2] = 'Z'
	if string(wrappedBytes) != "Xbc" {
		t.Fatalf("normalized named arg bytes aliased input: %q", wrappedBytes)
	}

	empty := []byte{}
	normEmpty, err := normalizeIoTDBParam(empty)
	if err != nil {
		t.Fatalf("normalizeIoTDBParam(empty bytes) error = %v", err)
	}
	if eb, ok := normEmpty.([]byte); !ok || eb == nil || len(eb) != 0 {
		t.Fatalf("normalizeIoTDBParam(empty bytes) = %#v, want non-nil empty []byte", normEmpty)
	}
}

var (
	extraRowErrSentinel  = errors.New("extra row err sentinel")
	extraPanicSentinel   = errors.New("extra panic sentinel")
	extraPingErrSentinel = errors.New("extra ping err sentinel")
)

const extraPanicDriverName = "dbpls-iotdb-extra-panic-driver"

func init() { sql.Register(extraPanicDriverName, extraPanicDriver{}) }

type extraPanicDriver struct{}

func (extraPanicDriver) Open(dsn string) (driver.Conn, error) {
	return &extraPanicConn{dsn: dsn}, nil
}

type extraPanicConn struct {
	dsn string
}

func (c *extraPanicConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *extraPanicConn) Close() error              { return nil }
func (c *extraPanicConn) Begin() (driver.Tx, error) { return nil, errors.New("begin not supported") }
func (c *extraPanicConn) Ping(context.Context) error {
	if c.dsn == "ping-err" {
		return extraPingErrSentinel
	}
	return nil
}
func (c *extraPanicConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch c.dsn {
	case "panic-value":
		panic(extraPanicSentinel)
	case "rowerr-panic":
		return &extraPanicRows{}, nil
	case "rowerr-nopanic":
		return &extraPanicRows{noPanic: true}, nil
	default:
		return &extraNormalRows{}, nil
	}
}
func (c *extraPanicConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

type extraPanicRows struct {
	noPanic bool
}

func (r *extraPanicRows) Columns() []string { return []string{"v"} }
func (r *extraPanicRows) Close() error {
	if !r.noPanic {
		panic(extraPanicSentinel)
	}
	return nil
}
func (r *extraPanicRows) Next([]driver.Value) error { return extraRowErrSentinel }

type extraNormalRows struct{}

func (r *extraNormalRows) Columns() []string         { return []string{"v"} }
func (r *extraNormalRows) Close() error              { return nil }
func (r *extraNormalRows) Next([]driver.Value) error { return io.EOF }

func TestIoTDBPanicJoinSentinelChains(t *testing.T) {
	openClient := func(t *testing.T, dsn string) (*IoTDBClient, *sql.DB) {
		t.Helper()
		db, err := sql.Open(extraPanicDriverName, dsn)
		if err != nil {
			t.Fatalf("sql.Open() error = %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return &IoTDBClient{DataBase: db}, db
	}

	t.Run("countByStream joins row error and panic", func(t *testing.T) {
		client, _ := openClient(t, "rowerr-panic")
		count, err := client.countByStream(context.Background(), `SELECT v FROM root.t`, nil)
		if count != 0 || !errors.Is(err, extraRowErrSentinel) || !errors.Is(err, extraPanicSentinel) {
			t.Fatalf("countByStream() = (%d, %v), want 0 + both sentinels", count, err)
		}
	})

	t.Run("countByQuery joins row error and panic", func(t *testing.T) {
		client, _ := openClient(t, "rowerr-panic")
		count, err := client.countByQuery(context.Background(), `SELECT count(*) FROM root.t`, nil)
		if count != 0 || !errors.Is(err, extraRowErrSentinel) || !errors.Is(err, extraPanicSentinel) {
			t.Fatalf("countByQuery() = (%d, %v), want 0 + both sentinels", count, err)
		}
	})

	t.Run("queryScan joins row error and panic", func(t *testing.T) {
		client, _ := openClient(t, "rowerr-panic")
		var dest []int
		err := client.queryScan(context.Background(), &dest, `SELECT v FROM root.t`)
		if !errors.Is(err, extraRowErrSentinel) || !errors.Is(err, extraPanicSentinel) {
			t.Fatalf("queryScan() error = %v, want both sentinels", err)
		}
	})

	t.Run("panic error value chain", func(t *testing.T) {
		client, _ := openClient(t, "panic-value")
		var dest []int
		err := client.QuerySql(&dest, `SELECT v FROM root.t`)
		if !errors.Is(err, extraPanicSentinel) {
			t.Fatalf("QuerySql(panic error) error = %v, want panic sentinel", err)
		}
	})

	t.Run("joinRowsErr branches", func(t *testing.T) {
		base := errors.New("base")
		if got := joinRowsErr(base, nil); got != base {
			t.Fatalf("joinRowsErr(nil rows) = %v, want %v", got, base)
		}
		client, _ := openClient(t, "rowerr-nopanic")
		rows, err := client.DataBase.Query(`SELECT v FROM root.t`)
		if err != nil {
			t.Fatalf("Query() error = %v", err)
		}
		if rows.Next() {
			t.Fatal("Query() unexpectedly returned a row")
		}
		rowErr := rows.Err()
		if !errors.Is(rowErr, extraRowErrSentinel) {
			t.Fatalf("rows.Err() = %v, want sentinel", rowErr)
		}
		if got := joinRowsErr(rowErr, rows); got != rowErr {
			t.Fatalf("joinRowsErr(duplicate) = %v, want %v", got, rowErr)
		}
		_ = rows.Close()

		clientOk, _ := openClient(t, "ok")
		rowsOk, err := clientOk.DataBase.Query(`SELECT v FROM root.t`)
		if err != nil {
			t.Fatalf("Query(ok) error = %v", err)
		}
		for rowsOk.Next() {
		}
		if err := rowsOk.Err(); err != nil {
			t.Fatalf("rowsOk.Err() = %v", err)
		}
		if got := joinRowsErr(base, rowsOk); got != base {
			t.Fatalf("joinRowsErr(nil rowErr) = %v, want %v", got, base)
		}
		_ = rowsOk.Close()
	})

	t.Run("iotdbPanicError branches", func(t *testing.T) {
		if err := iotdbPanicError(context.Background(), "op", extraPanicSentinel); !errors.Is(err, extraPanicSentinel) {
			t.Fatalf("iotdbPanicError(panic error) = %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := iotdbPanicError(ctx, "op", extraPanicSentinel)
		if !errors.Is(err, extraPanicSentinel) || !errors.Is(err, context.Canceled) {
			t.Fatalf("iotdbPanicError(panic error + canceled ctx) = %v, want both chains", err)
		}
		err = iotdbPanicError(ctx, "op", "panic text")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("iotdbPanicError(text + canceled ctx) = %v, want context.Canceled", err)
		}
	})
}

const extraArgsDriverName = "dbpls-iotdb-extra-args-driver"

var (
	extraArgsMu      sync.Mutex
	extraArgsRecords = map[string][]driver.NamedValue{}
)

func init() { sql.Register(extraArgsDriverName, extraArgsDriver{}) }

type extraArgsDriver struct{}

func (extraArgsDriver) Open(dsn string) (driver.Conn, error) {
	return &extraArgsConn{dsn: dsn}, nil
}

type extraArgsConn struct {
	dsn string
}

func (c *extraArgsConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *extraArgsConn) Close() error              { return nil }
func (c *extraArgsConn) Begin() (driver.Tx, error) { return nil, errors.New("begin not supported") }
func (c *extraArgsConn) CheckNamedValue(nv *driver.NamedValue) error {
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
func (c *extraArgsConn) QueryContext(_ context.Context, _ string, args []driver.NamedValue) (driver.Rows, error) {
	extraArgsMu.Lock()
	extraArgsRecords[c.dsn] = append([]driver.NamedValue(nil), args...)
	extraArgsMu.Unlock()
	return &internalRows{rows: [][]driver.Value{{int64(1)}}}, nil
}

func TestInternalCountByStreamNormalizesNamedArgs(t *testing.T) {
	dsn := "extra-args-named"
	db, err := sql.Open(extraArgsDriverName, dsn)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		extraArgsMu.Lock()
		delete(extraArgsRecords, dsn)
		extraArgsMu.Unlock()
	})
	client := &IoTDBClient{DataBase: db}
	count, err := client.countByStream(
		context.Background(),
		`SELECT v FROM root.t WHERE age >= @age ORDER BY id`,
		[]any{iotdbdrv.NamedValue{Name: "age", Value: int32(20)}},
	)
	if err != nil || count != 1 {
		t.Fatalf("countByStream() = (%d, %v), want (1, nil)", count, err)
	}
	extraArgsMu.Lock()
	records := append([]driver.NamedValue(nil), extraArgsRecords[dsn]...)
	extraArgsMu.Unlock()
	if len(records) != 1 {
		t.Fatalf("driver args = %#v, want 1 arg", records)
	}
	nv, ok := records[0].Value.(iotdbdrv.NamedValue)
	if !ok || nv.Name != "age" || nv.Value != int64(20) {
		t.Fatalf("driver arg = %#v, want normalized NamedValue{age:int64(20)}", records[0].Value)
	}
}

func TestInternalCountByStreamArgFilterError(t *testing.T) {
	old := iotdbCountArgsFilter
	iotdbCountArgsFilter = func(string, []any) ([]any, error) {
		return nil, ErrMixedPlaceholders
	}
	defer func() { iotdbCountArgsFilter = old }()
	client := &IoTDBClient{}
	count, err := client.countByStream(context.Background(), `SELECT v FROM root.t`, nil)
	if count != 0 || !errors.Is(err, ErrMixedPlaceholders) {
		t.Fatalf("countByStream(filter error) = (%d, %v), want 0 + ErrMixedPlaceholders", count, err)
	}
}

func TestIoTDBDSNErrorChains(t *testing.T) {
	err := validateIoTDBDSN("://")
	if !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("validateIoTDBDSN(://) error = %v, want ErrInvalidDSN", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("validateIoTDBDSN(://) error = %v, want wrapped *url.Error", err)
	}

	err = validateIoTDBDSN("iotdb://root:root@127.0.0.1:6667?fetch_size=%zz")
	if !errors.Is(err, ErrInvalidDSN) {
		t.Fatalf("validateIoTDBDSN(malformed query) error = %v, want ErrInvalidDSN", err)
	}
	var escapeErr url.EscapeError
	if !errors.As(err, &escapeErr) {
		t.Fatalf("validateIoTDBDSN(malformed query) error = %v, want wrapped url.EscapeError", err)
	}

	if _, err := NewIoTDBDb(&ConnectConfig{DSN: ""}); !errors.Is(err, ErrEmptyDSN) {
		t.Fatalf("NewIoTDBDb(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{DSN: "iotdb://127.0.0.1:6667", DataBaseType: "other"}); !errors.Is(err, ErrUnsupportedDBType) {
		t.Fatalf("NewIoTDBDb(unsupported type) error = %v, want ErrUnsupportedDBType", err)
	}
	if _, err := NewIoTDBDb(&ConnectConfig{DeviceName: extraPanicDriverName, DSN: "ping-err"}); !errors.Is(err, extraPingErrSentinel) {
		t.Fatalf("NewIoTDBDb(ping error) error = %v, want wrapped ping sentinel", err)
	}
}
