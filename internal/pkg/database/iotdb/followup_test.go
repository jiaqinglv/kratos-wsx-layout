package iotdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	iotdbdrv "github.com/apache/iotdb-client-go/v2/database/driver"
)

type followupValuer struct {
	value driver.Value
	err   error
}

func (v followupValuer) Value() (driver.Value, error) { return v.value, v.err }

type followupNamedBool bool
type followupNamedInt int32
type followupNamedUint uint16
type followupNamedFloat float64
type followupNamedString string
type followupNamedBytes []byte

func TestIoTDBNamedArgAndNormalizeFollowup(t *testing.T) {
	now := time.Now()
	namedCases := []struct {
		name string
		arg  any
		want string
		ok   bool
	}{
		{name: "sql.NamedArg empty", arg: sql.NamedArg{}, ok: false},
		{name: "sql.NamedArg named", arg: sql.NamedArg{Name: "a"}, want: "a", ok: true},
		{name: "driver.NamedValue empty", arg: driver.NamedValue{}, ok: false},
		{name: "driver.NamedValue named", arg: driver.NamedValue{Name: "b"}, want: "b", ok: true},
		{name: "iotdb NamedValue empty", arg: iotdbdrv.NamedValue{}, ok: false},
		{name: "iotdb NamedValue named", arg: iotdbdrv.NamedValue{Name: "c"}, want: "c", ok: true},
		{name: "iotdb NamedDateValue empty", arg: iotdbdrv.NamedDateValue{}, ok: false},
		{name: "iotdb NamedDateValue named", arg: iotdbdrv.NamedDateValue{Name: "d"}, want: "d", ok: true},
		{name: "other", arg: struct{}{}, ok: false},
	}
	for _, tc := range namedCases {
		got, ok := iotdbNamedArgName(tc.arg)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("%s: iotdbNamedArgName() = %q, %v; want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}

	normCases := []struct {
		name  string
		in    any
		check func(any) bool
	}{
		{name: "nil", in: nil, check: func(v any) bool { return v == nil }},
		{name: "named arg empty", in: sql.NamedArg{Name: "", Value: int8(2)}, check: func(v any) bool { return v == int64(2) }},
		{name: "named arg named", in: sql.NamedArg{Name: "a", Value: int16(3)}, check: func(v any) bool {
			na, ok := v.(sql.NamedArg)
			return ok && na.Name == "a" && na.Value == int64(3)
		}},
		{name: "driver arg empty", in: driver.NamedValue{Value: int32(4)}, check: func(v any) bool { return v == int64(4) }},
		{name: "driver arg named", in: driver.NamedValue{Name: "b", Value: uint16(5)}, check: func(v any) bool {
			na, ok := v.(sql.NamedArg)
			return ok && na.Name == "b" && na.Value == uint64(5)
		}},
		{name: "iotdb named", in: iotdbdrv.NamedValue{Name: "c", Value: int(6)}, check: func(v any) bool {
			nv, ok := v.(iotdbdrv.NamedValue)
			return ok && nv.Name == "c" && nv.Value == int64(6)
		}},
		{name: "iotdb named date", in: iotdbdrv.NamedDateValue{Name: "d", Value: now}, check: func(v any) bool {
			nv, ok := v.(iotdbdrv.NamedDateValue)
			return ok && nv.Name == "d" && nv.Value.Equal(now)
		}},
		{name: "time", in: now, check: func(v any) bool { tm, ok := v.(time.Time); return ok && tm.Equal(now) }},
		{name: "bool", in: true, check: func(v any) bool { return v == true }},
		{name: "string", in: "x", check: func(v any) bool { return v == "x" }},
		{name: "bytes nil", in: []byte(nil), check: func(v any) bool { return v == nil }},
		{name: "bytes copy", in: []byte("ab"), check: func(v any) bool { b, ok := v.([]byte); return ok && string(b) == "ab" }},
		{name: "int", in: int(1), check: func(v any) bool { return v == int64(1) }},
		{name: "int8", in: int8(1), check: func(v any) bool { return v == int64(1) }},
		{name: "int16", in: int16(1), check: func(v any) bool { return v == int64(1) }},
		{name: "int32", in: int32(1), check: func(v any) bool { return v == int64(1) }},
		{name: "int64", in: int64(1), check: func(v any) bool { return v == int64(1) }},
		{name: "uint", in: uint(1), check: func(v any) bool { return v == uint64(1) }},
		{name: "uint8", in: uint8(1), check: func(v any) bool { return v == uint64(1) }},
		{name: "uint16", in: uint16(1), check: func(v any) bool { return v == uint64(1) }},
		{name: "uint32", in: uint32(1), check: func(v any) bool { return v == uint64(1) }},
		{name: "uint64", in: uint64(1), check: func(v any) bool { return v == uint64(1) }},
		{name: "float32", in: float32(1.5), check: func(v any) bool { return v == float64(1.5) }},
		{name: "float64", in: float64(1.5), check: func(v any) bool { return v == float64(1.5) }},
		{name: "nil ptr", in: (*int)(nil), check: func(v any) bool { return v == nil }},
		{name: "ptr deref", in: func() *int { n := 7; return &n }(), check: func(v any) bool { return v == int64(7) }},
		{name: "valuer", in: sql.NullString{String: "ok", Valid: true}, check: func(v any) bool { return v == "ok" }},
		{name: "valuer null", in: sql.NullString{}, check: func(v any) bool { return v == nil }},
		{name: "named bool", in: followupNamedBool(true), check: func(v any) bool { b, ok := v.(bool); return ok && b }},
		{name: "named int", in: followupNamedInt(8), check: func(v any) bool { return v == int64(8) }},
		{name: "named uint", in: followupNamedUint(9), check: func(v any) bool { return v == uint64(9) }},
		{name: "named float", in: followupNamedFloat(2.5), check: func(v any) bool { return v == float64(2.5) }},
		{name: "named string", in: followupNamedString("s"), check: func(v any) bool { return v == "s" }},
		{name: "named bytes nil", in: followupNamedBytes(nil), check: func(v any) bool { return v == nil }},
		{name: "named bytes", in: followupNamedBytes("xy"), check: func(v any) bool { b, ok := v.([]byte); return ok && string(b) == "xy" }},
	}
	for _, tc := range normCases {
		got, err := normalizeIoTDBParam(tc.in)
		if err != nil || !tc.check(got) {
			t.Fatalf("%s: normalizeIoTDBParam(%T) = %#v, %v", tc.name, tc.in, got, err)
		}
	}

	badCases := []any{
		sql.NamedArg{Name: "a", Value: make(chan int)},
		driver.NamedValue{Name: "a", Value: struct{}{}},
		iotdbdrv.NamedValue{Name: "a", Value: make(chan int)},
		followupValuer{err: errors.New("valuer failed")},
		map[string]any{"a": 1},
		struct{}{},
		uintptr(1),
	}
	for _, in := range badCases {
		if _, err := normalizeIoTDBParam(in); !errors.Is(err, ErrUnsupportedParamType) {
			t.Fatalf("normalizeIoTDBParam(%T) error = %v, want ErrUnsupportedParamType", in, err)
		}
	}
	if _, err := normalizeIoTDBArgs("SELECT ?", []any{struct{}{}}); !errors.Is(err, ErrUnsupportedParamType) {
		t.Fatalf("normalizeIoTDBArgs bad param error = %v", err)
	}
}

func TestIoTDBRecoveryHelpersAndCountSQLFollowup(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic")
			}
		}()
		panic("direct")
	}()
	// recoverIoTDBPanic joins existing error
	var existing = errors.New("existing")
	func() {
		defer recoverIoTDBPanic(context.Background(), "op", &existing)
		panic("boom")
	}()
	if err := joinPanicError(nil, errors.New("only-panic")); err == nil || err.Error() != "only-panic" {
		t.Fatalf("joinPanicError(nil) = %v", err)
	}
	if err := joinPanicError(errors.New("base"), errors.New("panic")); !strings.Contains(err.Error(), "base") || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("joinPanicError(join) = %v", err)
	}
	if existing == nil || !strings.Contains(existing.Error(), "existing") || !strings.Contains(existing.Error(), "boom") {
		t.Fatalf("recoverIoTDBPanic joined error = %v", existing)
	}
	// nil error pointer branch
	var nilErr *error
	func() {
		defer recoverIoTDBPanic(context.Background(), "op", nilErr)
		panic("ignore")
	}()
	closeIoTDBWithRecover(nil)

	// prepareCountSQL with native placeholders
	sqlStr, args, err := prepareCountSQL("SELECT count(*) FROM root.t WHERE time > $1", []any{int64(1)})
	if err != nil || !strings.Contains(sqlStr, "$1") || len(args) != 1 {
		t.Fatalf("prepareCountSQL(native) = %q, %#v, %v", sqlStr, args, err)
	}
}

const followupClosePanicDriverName = "dbpls-iotdb-followup-close-panic"

func init() { sql.Register(followupClosePanicDriverName, followupClosePanicDriver{}) }

type followupClosePanicDriver struct{}

func (followupClosePanicDriver) Open(string) (driver.Conn, error) {
	return &followupClosePanicConn{}, nil
}

type followupClosePanicConn struct{}

func (c *followupClosePanicConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no") }
func (c *followupClosePanicConn) Close() error                        { panic("close panic") }
func (c *followupClosePanicConn) Begin() (driver.Tx, error)           { return nil, errors.New("no") }
func (c *followupClosePanicConn) Ping(context.Context) error          { return errors.New("ping fail") }

func TestIoTDBCloseCleanupPanicRecovery(t *testing.T) {
	_, err := NewIoTDBDb(&ConnectConfig{DeviceName: followupClosePanicDriverName, DSN: "x"})
	if err == nil || !strings.Contains(err.Error(), "ping fail") {
		t.Fatalf("NewIoTDBDb(close panic cleanup) error = %v, want ping fail", err)
	}
}

const followupRowErrClosePanicDriverName = "dbpls-iotdb-followup-rowerr-close-panic"

func init() { sql.Register(followupRowErrClosePanicDriverName, followupRowErrClosePanicDriver{}) }

type followupRowErrClosePanicDriver struct{}

func (followupRowErrClosePanicDriver) Open(string) (driver.Conn, error) {
	return &followupRowErrClosePanicConn{}, nil
}

type followupRowErrClosePanicConn struct{}

func (c *followupRowErrClosePanicConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("no")
}
func (c *followupRowErrClosePanicConn) Close() error               { return nil }
func (c *followupRowErrClosePanicConn) Begin() (driver.Tx, error)  { return nil, errors.New("no") }
func (c *followupRowErrClosePanicConn) Ping(context.Context) error { return nil }
func (c *followupRowErrClosePanicConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &followupRowErrClosePanicRows{}, nil
}

type followupRowErrClosePanicRows struct{}

func (r *followupRowErrClosePanicRows) Columns() []string { return []string{"v"} }
func (r *followupRowErrClosePanicRows) Close() error      { panic("rows close panic") }
func (r *followupRowErrClosePanicRows) Next([]driver.Value) error {
	return errors.New("row next error")
}

func TestIoTDBCountByStreamJoinExistingError(t *testing.T) {
	db, err := sql.Open(followupRowErrClosePanicDriverName, "x")
	if err != nil {
		t.Fatalf("sql.Open error = %v", err)
	}
	defer db.Close()
	client := &IoTDBClient{DataBase: db}
	var dest []int
	page := &PageData{PageSize: 1, PageCurrent: 1}
	err = client.SelectByPage("SELECT v FROM root.t", &dest, page)
	if err == nil || !strings.Contains(err.Error(), "rows close panic") {
		t.Fatalf("SelectByPage panic error = %v", err)
	}
}
