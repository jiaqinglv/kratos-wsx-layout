package sqlscan

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
)

var (
	_ ColumnScanner = (*sql.Rows)(nil)
	_ ColumnScanner = entsql.ColumnScanner(nil)
	_ ColumnScanner = (*entsql.Rows)(nil)
	_ ColumnScanner = entsql.Rows{}
)

const fakeDriverName = "sqlscan-fake-driver"

var (
	fakeRegistry sync.Map
	fakeSeq      atomic.Int64
)

func init() {
	sql.Register(fakeDriverName, fakeDriver{})
}

type fakeResponse struct {
	columns []string
	rows    [][]driver.Value
	rowErr  error
}

type fakeBehavior struct {
	mu    sync.Mutex
	queue []fakeResponse
}

type fakeDriver struct{}

func (fakeDriver) Open(name string) (driver.Conn, error) {
	v, ok := fakeRegistry.Load(name)
	if !ok {
		return nil, fmt.Errorf("unknown fake dsn %q", name)
	}
	return &fakeConn{b: v.(*fakeBehavior)}, nil
}

type fakeConn struct{ b *fakeBehavior }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not supported")
}
func (c *fakeConn) Close() error              { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) { return nil, errors.New("tx not supported") }

func (c *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.b.mu.Lock()
	defer c.b.mu.Unlock()
	if len(c.b.queue) == 0 {
		return nil, errors.New("no fake response")
	}
	resp := c.b.queue[0]
	c.b.queue = c.b.queue[1:]
	return &fakeRows{columns: resp.columns, rows: resp.rows, rowErr: resp.rowErr}, nil
}

type fakeRows struct {
	columns []string
	rows    [][]driver.Value
	idx     int
	rowErr  error
}

func (r *fakeRows) Columns() []string { return r.columns }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.idx < len(r.rows) {
		copy(dest, r.rows[r.idx])
		r.idx++
		return nil
	}
	if r.rowErr != nil {
		err := r.rowErr
		r.rowErr = nil
		return err
	}
	return io.EOF
}

func newFakeRows(t *testing.T, responses ...fakeResponse) (*sql.Rows, func()) {
	t.Helper()
	dsn := fmt.Sprintf("fake-%d", fakeSeq.Add(1))
	b := &fakeBehavior{queue: responses}
	fakeRegistry.Store(dsn, b)
	db, err := sql.Open(fakeDriverName, dsn)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	rows, err := db.Query(`SELECT fake`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("Query() error = %v", err)
	}
	cleanup := func() {
		_ = rows.Close()
		_ = db.Close()
		fakeRegistry.Delete(dsn)
	}
	return rows, cleanup
}

type Embed struct {
	Name string `sql:"n"`
}

type scanRecord struct {
	Embed
	ID       int `json:"id"`
	Nullable *string
	hidden   int
}

func TestScanRowsArgumentValidation(t *testing.T) {
	if err := ScanRows(nil, &[]int{}); err == nil {
		t.Fatal("ScanRows(nil rows) want error")
	}
	rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"a"}})
	defer cleanup()
	if err := ScanRows(rows, nil); err == nil {
		t.Fatal("ScanRows(nil dest) want error")
	}
	var n int
	if err := ScanRows(rows, n); err == nil {
		t.Fatal("ScanRows(non-pointer) want error")
	}
	var p *int
	if err := ScanRows(rows, p); err == nil {
		t.Fatal("ScanRows(typed nil) want error")
	}
}

func TestScanRowsColumnsAndRowErrors(t *testing.T) {
	rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"a"}})
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close() error = %v", err)
	}
	if err := ScanRows(rows, &[]scanRecord{}); err == nil {
		t.Fatal("ScanRows(closed rows) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"a"}, rowErr: errors.New("row error")})
	if err := ScanRows(rows, &[]int{}); err == nil {
		t.Fatal("ScanRows(slice row error) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"a"}, rowErr: errors.New("row error")})
	if err := ScanRows(rows, &map[string]any{}); err == nil {
		t.Fatal("ScanRows(map row error) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"a"}, rowErr: errors.New("row error")})
	var n int
	if err := ScanRows(rows, &n); err == nil {
		t.Fatal("ScanRows(scalar row error) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"a"}, rowErr: errors.New("row error")})
	var b []byte
	if err := ScanRows(rows, &b); err == nil {
		t.Fatal("ScanRows(bytes row error) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}, rowErr: errors.New("row error")})
	if err := ScanRows(rows, &scanRecord{}); err == nil {
		t.Fatal("ScanRows(struct row error) want error")
	}
	cleanup()
}

func TestScanRowsSlicesAndMaps(t *testing.T) {
	// []map[string]any
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"id", "name"},
		rows:    [][]driver.Value{{int64(1), "a"}, {int64(2), "b"}},
	})
	var maps []map[string]any
	if err := ScanRows(rows, &maps); err != nil || len(maps) != 2 || maps[1]["name"] != "b" {
		t.Fatalf("ScanRows([]map) = %#v, %v", maps, err)
	}
	cleanup()

	// []map 空结果
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}})
	maps = []map[string]any{{"old": 1}}
	if err := ScanRows(rows, &maps); err != nil || maps == nil || len(maps) != 0 {
		t.Fatalf("ScanRows(empty []map) = %#v, %v", maps, err)
	}
	cleanup()

	// []map row error
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}, rowErr: errors.New("map rows error")})
	if err := ScanRows(rows, &maps); err == nil {
		t.Fatal("ScanRows([]map rows.Err) want error")
	}
	cleanup()

	// []基本类型
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"n"},
		rows:    [][]driver.Value{{int64(1)}, {int64(2)}},
	})
	var nums []int
	if err := ScanRows(rows, &nums); err != nil || len(nums) != 2 || nums[1] != 2 {
		t.Fatalf("ScanRows([]int) = %#v, %v", nums, err)
	}
	cleanup()

	// []*int
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"n"},
		rows:    [][]driver.Value{{int64(3)}},
	})
	var ptrs []*int
	if err := ScanRows(rows, &ptrs); err != nil || len(ptrs) != 1 || ptrs[0] == nil || *ptrs[0] != 3 {
		t.Fatalf("ScanRows([]*int) = %#v, %v", ptrs, err)
	}
	cleanup()

	// []基本类型扫描错误
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &nums); err == nil {
		t.Fatal("ScanRows([]int scan error) want error")
	}
	cleanup()
}

func TestScanRowsStructs(t *testing.T) {
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"id", "n", "Nullable", "extra"},
		rows: [][]driver.Value{
			{int64(1), "alice", "x", int64(9)},
			{int64(2), "bob", nil, int64(8)},
		},
	})
	var records []scanRecord
	if err := ScanRows(rows, &records); err != nil {
		t.Fatalf("ScanRows([]struct) error = %v", err)
	}
	if len(records) != 2 || records[0].ID != 1 || records[0].Name != "alice" || records[0].Nullable == nil || *records[0].Nullable != "x" {
		t.Fatalf("ScanRows([]struct) = %#v", records)
	}
	if records[1].Nullable != nil {
		t.Fatalf("ScanRows([]struct) second nullable = %v, want nil", records[1].Nullable)
	}
	cleanup()

	// 空结果 []struct
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}})
	records = []scanRecord{{ID: 9}}
	if err := ScanRows(rows, &records); err != nil || records == nil || len(records) != 0 {
		t.Fatalf("ScanRows(empty []struct) = %#v, %v", records, err)
	}
	cleanup()

	// 单结构体
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"id", "n"},
		rows:    [][]driver.Value{{int64(5), "z"}},
	})
	var rec scanRecord
	if err := ScanRows(rows, &rec); err != nil || rec.ID != 5 || rec.Name != "z" {
		t.Fatalf("ScanRows(struct) = %#v, %v", rec, err)
	}
	cleanup()

	// 指针结构体
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"id", "n"},
		rows:    [][]driver.Value{{int64(6), "p"}},
	})
	var recPtr *scanRecord
	if err := ScanRows(rows, &recPtr); err != nil || recPtr == nil || recPtr.ID != 6 || recPtr.Name != "p" {
		t.Fatalf("ScanRows(*struct) = %#v, %v", recPtr, err)
	}
	cleanup()

	// 空结果单结构体/指针结构体
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}})
	rec = scanRecord{ID: 99}
	if err := ScanRows(rows, &rec); err != nil || rec.ID != 0 {
		t.Fatalf("ScanRows(empty struct) = %#v, %v", rec, err)
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}})
	recPtr = &scanRecord{ID: 99}
	if err := ScanRows(rows, &recPtr); err != nil || recPtr != nil {
		t.Fatalf("ScanRows(empty *struct) = %#v, %v", recPtr, err)
	}
	cleanup()

	// 结构体扫描错误
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &rec); err == nil {
		t.Fatal("ScanRows(struct scan error) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &records); err == nil {
		t.Fatal("ScanRows([]struct scan error) want error")
	}
	cleanup()
}

func TestScanRowsMapsScalarsAndScanner(t *testing.T) {
	// 单 map
	rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"a", "b"}, rows: [][]driver.Value{{int64(1), "x"}}})
	var m map[string]any
	if err := ScanRows(rows, &m); err != nil || m["a"] != int64(1) || m["b"] != "x" {
		t.Fatalf("ScanRows(map) = %#v, %v", m, err)
	}
	cleanup()

	// 空结果 map
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"a"}})
	m = map[string]any{"old": 1}
	if err := ScanRows(rows, &m); err != nil || m == nil || len(m) != 0 {
		t.Fatalf("ScanRows(empty map) = %#v, %v", m, err)
	}
	cleanup()

	// 基础类型
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{int64(7)}}})
	var n int
	if err := ScanRows(rows, &n); err != nil || n != 7 {
		t.Fatalf("ScanRows(int) = %d, %v", n, err)
	}
	cleanup()

	// 空结果基础类型
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}})
	n = 7
	if err := ScanRows(rows, &n); err != nil || n != 0 {
		t.Fatalf("ScanRows(empty int) = %d, %v", n, err)
	}
	cleanup()

	// 基础类型扫描错误
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &n); err == nil {
		t.Fatal("ScanRows(int scan error) want error")
	}
	cleanup()

	// []byte
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}, rows: [][]driver.Value{{"abc"}}})
	var b []byte
	if err := ScanRows(rows, &b); err != nil || string(b) != "abc" {
		t.Fatalf("ScanRows([]byte) = %q, %v", b, err)
	}
	cleanup()

	// 空结果 []byte 为 nil 零值
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	b = []byte("old")
	if err := ScanRows(rows, &b); err != nil || b != nil {
		t.Fatalf("ScanRows(empty []byte) = %#v, %v", b, err)
	}
	cleanup()

	// 命名 []byte 按单值扫描，空结果为 nil
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}, rows: [][]driver.Value{{[]byte("named")}}})
	var nb namedBytes
	if err := ScanRows(rows, &nb); err != nil || string(nb) != "named" {
		t.Fatalf("ScanRows(namedBytes) = %q, %v", nb, err)
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	nb = namedBytes("old")
	if err := ScanRows(rows, &nb); err != nil || nb != nil {
		t.Fatalf("ScanRows(empty namedBytes) = %#v, %v", nb, err)
	}
	cleanup()

	// []byte 扫描错误（多列）
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"a", "b"}, rows: [][]driver.Value{{"x", "y"}}})
	if err := ScanRows(rows, &b); err == nil {
		t.Fatal("ScanRows([]byte scan error) want error")
	}
	cleanup()

	// sql.Scanner
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"s"}, rows: [][]driver.Value{{"scan"}}})
	var sc stringScanner
	if err := ScanRows(rows, &sc); err != nil || string(sc) != "scan" {
		t.Fatalf("ScanRows(Scanner) = %q, %v", sc, err)
	}
	cleanup()

	// 空结果 Scanner
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"s"}})
	sc = "old"
	if err := ScanRows(rows, &sc); err != nil || sc != "" {
		t.Fatalf("ScanRows(empty Scanner) = %q, %v", sc, err)
	}
	cleanup()

	// Scanner 扫描错误
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"s"}, rows: [][]driver.Value{{struct{}{}}}})
	if err := ScanRows(rows, &sc); err == nil {
		t.Fatal("ScanRows(Scanner scan error) want error")
	}
	cleanup()

	// 指针基础类型（覆盖非结构体指针路径）
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{int64(8)}}})
	var np *int
	if err := ScanRows(rows, &np); err != nil || np == nil || *np != 8 {
		t.Fatalf("ScanRows(*int) = %v, %v", np, err)
	}
	cleanup()

	// 指针基础类型扫描错误
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &np); err == nil {
		t.Fatal("ScanRows(*int scan error) want error")
	}
	cleanup()
}

func TestIsScalarType(t *testing.T) {
	if !isScalarType(reflect.TypeOf([]byte{})) {
		t.Fatal("isScalarType([]byte) want true")
	}
	if !isScalarType(reflect.TypeOf(int(0))) {
		t.Fatal("isScalarType(int) want true")
	}
	if !isScalarType(reflect.TypeOf(stringScanner(""))) {
		t.Fatal("isScalarType(Scanner) want true")
	}
	if !isScalarType(reflect.TypeOf(time.Time{})) {
		t.Fatal("isScalarType(time.Time) want true")
	}
	if isScalarType(reflect.TypeOf(struct{}{})) {
		t.Fatal("isScalarType(struct) want false")
	}
	if !isSingleValueType(reflect.TypeOf((*time.Time)(nil))) {
		t.Fatal("isSingleValueType(*time.Time) want true")
	}
	if !isSingleValueType(reflect.TypeOf((**int)(nil))) {
		t.Fatal("isSingleValueType(**int) want true")
	}
	if isSingleValueType(reflect.TypeOf(&struct{}{})) {
		t.Fatal("isSingleValueType(*struct) want false")
	}
	if isSingleValueType(reflect.TypeOf([]int{})) {
		t.Fatal("isSingleValueType([]int) want false")
	}
}

type namedBytes []byte

type stringScanner string

func (s *stringScanner) Scan(src any) error {
	switch v := src.(type) {
	case string:
		*s = stringScanner(v)
	case []byte:
		*s = stringScanner(string(v))
	default:
		return errors.New("unsupported scan value")
	}
	return nil
}

func TestScanRowsScalarAndScannerSlices(t *testing.T) {
	t1 := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	t2 := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)

	// []time.Time
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"t"},
		rows:    [][]driver.Value{{t1}, {t2}},
	})
	var times []time.Time
	if err := ScanRows(rows, &times); err != nil || len(times) != 2 || !times[0].Equal(t1) || !times[1].Equal(t2) {
		t.Fatalf("ScanRows([]time.Time) = %#v, %v", times, err)
	}
	cleanup()

	// []*time.Time，包含 NULL
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"t"},
		rows:    [][]driver.Value{{t1}, {nil}},
	})
	var timePtrs []*time.Time
	if err := ScanRows(rows, &timePtrs); err != nil || len(timePtrs) != 2 ||
		timePtrs[0] == nil || !timePtrs[0].Equal(t1) || timePtrs[1] != nil {
		t.Fatalf("ScanRows([]*time.Time) = %#v, %v", timePtrs, err)
	}
	cleanup()

	// []sql.NullString，包含 NULL
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"s"},
		rows:    [][]driver.Value{{"alice"}, {nil}},
	})
	var nulls []sql.NullString
	if err := ScanRows(rows, &nulls); err != nil || len(nulls) != 2 ||
		!nulls[0].Valid || nulls[0].String != "alice" || nulls[1].Valid {
		t.Fatalf("ScanRows([]sql.NullString) = %#v, %v", nulls, err)
	}
	cleanup()

	// []*sql.NullString，包含 NULL
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"s"},
		rows:    [][]driver.Value{{"bob"}, {nil}},
	})
	var nullPtrs []*sql.NullString
	if err := ScanRows(rows, &nullPtrs); err != nil || len(nullPtrs) != 2 ||
		nullPtrs[0] == nil || !nullPtrs[0].Valid || nullPtrs[0].String != "bob" || nullPtrs[1] != nil {
		t.Fatalf("ScanRows([]*sql.NullString) = %#v, %v", nullPtrs, err)
	}
	cleanup()

	// []自定义 Scanner 类型
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"s"},
		rows:    [][]driver.Value{{"x"}, {"y"}},
	})
	var scanners []stringScanner
	if err := ScanRows(rows, &scanners); err != nil || len(scanners) != 2 ||
		scanners[0] != "x" || scanners[1] != "y" {
		t.Fatalf("ScanRows([]stringScanner) = %#v, %v", scanners, err)
	}
	cleanup()

	// []*自定义 Scanner 类型，包含 NULL
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"s"},
		rows:    [][]driver.Value{{"z"}, {nil}},
	})
	var scannerPtrs []*stringScanner
	if err := ScanRows(rows, &scannerPtrs); err != nil || len(scannerPtrs) != 2 ||
		scannerPtrs[0] == nil || *scannerPtrs[0] != "z" || scannerPtrs[1] != nil {
		t.Fatalf("ScanRows([]*stringScanner) = %#v, %v", scannerPtrs, err)
	}
	cleanup()

	// [][]byte
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{[]byte("aa")}, {[]byte("bb")}},
	})
	var blobs [][]byte
	if err := ScanRows(rows, &blobs); err != nil || len(blobs) != 2 ||
		string(blobs[0]) != "aa" || string(blobs[1]) != "bb" {
		t.Fatalf("ScanRows([][]byte) = %#v, %v", blobs, err)
	}
	cleanup()

	// [][]byte 空结果仍是行集合切片，返回非 nil 空切片
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	blobs = [][]byte{{1}}
	if err := ScanRows(rows, &blobs); err != nil || blobs == nil || len(blobs) != 0 {
		t.Fatalf("ScanRows(empty [][]byte) = %#v, %v", blobs, err)
	}
	cleanup()

	// []sql.RawBytes 在扫描后续行并关闭 rows 后仍保持独立值。
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{[]byte("one")}, {[]byte("two")}},
	})
	var raws []sql.RawBytes
	if err := ScanRows(rows, &raws); err != nil || len(raws) != 2 {
		t.Fatalf("ScanRows([]sql.RawBytes) = %#v, %v", raws, err)
	}
	cleanup()
	if string(raws[0]) != "one" || string(raws[1]) != "two" {
		t.Fatalf("ScanRows([]sql.RawBytes) after close = %q, %q", raws[0], raws[1])
	}

	// []*sql.RawBytes，包含 NULL
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{[]byte("ptr")}, {nil}},
	})
	var rawPtrs []*sql.RawBytes
	if err := ScanRows(rows, &rawPtrs); err != nil || len(rawPtrs) != 2 ||
		rawPtrs[0] == nil || string(*rawPtrs[0]) != "ptr" || rawPtrs[1] != nil {
		t.Fatalf("ScanRows([]*sql.RawBytes) = %#v, %v", rawPtrs, err)
	}
	cleanup()

	// 空结果始终返回非 nil 空切片
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"t"}})
	times = []time.Time{t1}
	if err := ScanRows(rows, &times); err != nil || times == nil || len(times) != 0 {
		t.Fatalf("ScanRows(empty []time.Time) = %#v, %v", times, err)
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	raws = []sql.RawBytes{sql.RawBytes("old")}
	if err := ScanRows(rows, &raws); err != nil || raws == nil || len(raws) != 0 {
		t.Fatalf("ScanRows(empty []sql.RawBytes) = %#v, %v", raws, err)
	}
	cleanup()

	// 标量元素扫描错误（值类型与指针类型）
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"t"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &times); err == nil {
		t.Fatal("ScanRows([]time.Time scan error) want error")
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"t"}, rows: [][]driver.Value{{"bad"}}})
	if err := ScanRows(rows, &timePtrs); err == nil {
		t.Fatal("ScanRows([]*time.Time scan error) want error")
	}
	cleanup()
}

func TestScanRowsAnyElements(t *testing.T) {
	// []any 覆盖非结构体 mapper 的非指针路径
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"v"},
		rows:    [][]driver.Value{{int64(1)}, {"x"}},
	})
	var anys []any
	if err := ScanRows(rows, &anys); err != nil || len(anys) != 2 ||
		anys[0] != int64(1) || anys[1] != "x" {
		t.Fatalf("ScanRows([]any) = %#v, %v", anys, err)
	}
	cleanup()

	// []*any 覆盖非结构体 mapper 的指针路径
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"v"},
		rows:    [][]driver.Value{{int64(5)}},
	})
	var anyPtrs []*any
	if err := ScanRows(rows, &anyPtrs); err != nil || len(anyPtrs) != 1 ||
		anyPtrs[0] == nil || *anyPtrs[0] != int64(5) {
		t.Fatalf("ScanRows([]*any) = %#v, %v", anyPtrs, err)
	}
	cleanup()

	// 非结构体 mapper 扫描错误
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"a", "b"},
		rows:    [][]driver.Value{{"x", "y"}},
	})
	if err := ScanRows(rows, &anys); err == nil {
		t.Fatal("ScanRows([]any scan error) want error")
	}
	cleanup()
}

type EmbedPtrBase struct {
	P string `sql:"p"`
	Q int    `json:"q"`
}

type ptrEmbedRecord struct {
	*EmbedPtrBase
	Direct string
}

type embedShadowBase struct {
	Name string `sql:"name"`
}

type embedShadowOuter struct {
	Name string `sql:"name"`
	embedShadowBase
}

type tagRuleRecord struct {
	A      string `sql:"sa" json:"ja"`
	B      string `json:"jb,omitempty"`
	C      string `json:",omitempty"`
	D      string `sql:"-" json:"d"`
	E      string `json:"-"`
	F      string `sql:"sf" json:"-"`
	G      string `sql:"" json:"jg"`
	H      string `sql:"-"`
	I      string `json:"-,"`
	hidden string
}

func TestStructFieldsTagsAndEmbeddedPointers(t *testing.T) {
	fields := structFields(reflect.TypeOf(tagRuleRecord{}))
	for _, key := range []string{"sa", "jb", "c", "jg", "-"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("structFields(%q) want present", key)
		}
	}
	for _, key := range []string{"ja", "a", "d", "e", "sf", "f", "h", "i", "hidden"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("structFields(%q) want absent", key)
		}
	}

	// sql > json > 字段名；json 逗号选项；排除字段完全跳过；json:"-," 映射列名 "-"
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"sa", "jb", "c", "jg", "d", "e", "sf", "-"},
		rows:    [][]driver.Value{{"a", "b", "c", "g", "d", "e", "f", "dash"}},
	})
	var rec tagRuleRecord
	if err := ScanRows(rows, &rec); err != nil {
		t.Fatalf("ScanRows(tagRuleRecord) error = %v", err)
	}
	if rec.A != "a" || rec.B != "b" || rec.C != "c" || rec.G != "g" || rec.I != "dash" {
		t.Fatalf("ScanRows(tagRuleRecord) = %#v", rec)
	}
	if rec.D != "" || rec.E != "" || rec.F != "" || rec.H != "" {
		t.Fatalf("excluded fields scanned: %#v", rec)
	}
	cleanup()

	// sql:"-," 表示列名 "-"，优先于 json 标签，不能作为排除处理
	type sqlDashRecord struct {
		J string `sql:"-," json:"j"`
	}
	sqlFields := structFields(reflect.TypeOf(sqlDashRecord{}))
	if _, ok := sqlFields["-"]; !ok {
		t.Fatal(`structFields sql:"-," want column "-"`)
	}
	if _, ok := sqlFields["j"]; ok {
		t.Fatal(`structFields sql:"-," should not use json name`)
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"-"},
		rows:    [][]driver.Value{{"dash-sql"}},
	})
	var sdr sqlDashRecord
	if err := ScanRows(rows, &sdr); err != nil || sdr.J != "dash-sql" {
		t.Fatalf("ScanRows(sqlDashRecord) = %#v, %v", sdr, err)
	}
	cleanup()

	// 匿名嵌入结构体指针
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"p", "q", "Direct"},
		rows:    [][]driver.Value{{"pv", int64(7), "dv"}},
	})
	var emb ptrEmbedRecord
	if err := ScanRows(rows, &emb); err != nil || emb.EmbedPtrBase == nil ||
		emb.P != "pv" || emb.Q != 7 || emb.Direct != "dv" {
		t.Fatalf("ScanRows(ptrEmbedRecord) = %#v, %v", emb, err)
	}
	cleanup()

	// []*结构体
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"id", "n"},
		rows:    [][]driver.Value{{int64(1), "a"}, {int64(2), "b"}},
	})
	var ptrRecords []*scanRecord
	if err := ScanRows(rows, &ptrRecords); err != nil || len(ptrRecords) != 2 ||
		ptrRecords[0] == nil || ptrRecords[0].ID != 1 || ptrRecords[0].Name != "a" ||
		ptrRecords[1] == nil || ptrRecords[1].ID != 2 || ptrRecords[1].Name != "b" {
		t.Fatalf("ScanRows([]*struct) = %#v, %v", ptrRecords, err)
	}
	cleanup()

	// 空结果 []*结构体
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}})
	ptrRecords = []*scanRecord{{ID: 9}}
	if err := ScanRows(rows, &ptrRecords); err != nil || ptrRecords == nil || len(ptrRecords) != 0 {
		t.Fatalf("ScanRows(empty []*struct) = %#v, %v", ptrRecords, err)
	}
	cleanup()

	// 同名字段时浅层字段优先
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"name"},
		rows:    [][]driver.Value{{"outer"}},
	})
	var shadow embedShadowOuter
	if err := ScanRows(rows, &shadow); err != nil || shadow.Name != "outer" {
		t.Fatalf("ScanRows(embedShadowOuter) = %#v, %v", shadow, err)
	}
	cleanup()
}

func TestScanRowsRawBytesAndNull(t *testing.T) {
	// 单值 sql.RawBytes（关闭 rows 后仍有效）
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{[]byte("raw")}},
	})
	var rb sql.RawBytes
	if err := ScanRows(rows, &rb); err != nil {
		cleanup()
		t.Fatalf("ScanRows(sql.RawBytes) = %q, %v", rb, err)
	}
	cleanup()
	if string(rb) != "raw" {
		t.Fatalf("ScanRows(sql.RawBytes) after close = %q", rb)
	}

	// 单值 *sql.RawBytes（关闭 rows 后仍有效）
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{[]byte("ptr")}},
	})
	var rbp *sql.RawBytes
	if err := ScanRows(rows, &rbp); err != nil {
		cleanup()
		t.Fatalf("ScanRows(*sql.RawBytes) = %#v, %v", rbp, err)
	}
	cleanup()
	if rbp == nil || string(*rbp) != "ptr" {
		t.Fatalf("ScanRows(*sql.RawBytes) after close = %#v", rbp)
	}

	// 空结果 sql.RawBytes 为 nil 零值
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	rb = sql.RawBytes("old")
	if err := ScanRows(rows, &rb); err != nil || rb != nil {
		t.Fatalf("ScanRows(empty sql.RawBytes) = %#v, %v", rb, err)
	}
	cleanup()

	// 单值 **sql.RawBytes（关闭 rows 后仍有效）
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{[]byte("ptrptr")}},
	})
	var rbpp **sql.RawBytes
	if err := ScanRows(rows, &rbpp); err != nil {
		cleanup()
		t.Fatalf("ScanRows(**sql.RawBytes) = %#v, %v", rbpp, err)
	}
	cleanup()
	if rbpp == nil || *rbpp == nil || string(**rbpp) != "ptrptr" {
		t.Fatalf("ScanRows(**sql.RawBytes) after close = %#v", rbpp)
	}

	// 空结果 **sql.RawBytes 为 nil 零值
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	old := sql.RawBytes("old")
	oldPtr := &old
	rbpp = &oldPtr
	if err := ScanRows(rows, &rbpp); err != nil || rbpp != nil {
		t.Fatalf("ScanRows(empty **sql.RawBytes) = %#v, %v", rbpp, err)
	}
	cleanup()

	// 结构体 RawBytes 字段（关闭 rows 后仍有效）
	type rawRecord struct {
		RB sql.RawBytes
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"rb"},
		rows:    [][]driver.Value{{[]byte("field")}},
	})
	var rr rawRecord
	if err := ScanRows(rows, &rr); err != nil {
		cleanup()
		t.Fatalf("ScanRows(rawRecord) = %#v, %v", rr, err)
	}
	cleanup()
	if string(rr.RB) != "field" {
		t.Fatalf("ScanRows(rawRecord) after close = %q", rr.RB)
	}

	// 结构体 *sql.RawBytes 字段
	type rawPtrRecord struct {
		RB *sql.RawBytes
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"rb"},
		rows:    [][]driver.Value{{[]byte("field-ptr")}},
	})
	var rpr rawPtrRecord
	if err := ScanRows(rows, &rpr); err != nil {
		cleanup()
		t.Fatalf("ScanRows(rawPtrRecord) = %#v, %v", rpr, err)
	}
	cleanup()
	if rpr.RB == nil || string(*rpr.RB) != "field-ptr" {
		t.Fatalf("ScanRows(rawPtrRecord) after close = %#v", rpr)
	}

	// 结构体 **sql.RawBytes 字段（嵌套指针字段）
	type rawPtrPtrRecord struct {
		RB **sql.RawBytes
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"rb"},
		rows:    [][]driver.Value{{[]byte("field-ptrptr")}},
	})
	var rppr rawPtrPtrRecord
	if err := ScanRows(rows, &rppr); err != nil {
		cleanup()
		t.Fatalf("ScanRows(rawPtrPtrRecord) = %#v, %v", rppr, err)
	}
	cleanup()
	if rppr.RB == nil || *rppr.RB == nil || string(**rppr.RB) != "field-ptrptr" {
		t.Fatalf("ScanRows(rawPtrPtrRecord) after close = %#v", rppr)
	}

	// map 中的 NULL 与未知列兼容
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"a", "b"},
		rows:    [][]driver.Value{{nil, "x"}},
	})
	var m map[string]any
	if err := ScanRows(rows, &m); err != nil || m["a"] != nil || m["b"] != "x" {
		t.Fatalf("ScanRows(map with NULL) = %#v, %v", m, err)
	}
	cleanup()

	// NULL 值写入结构体：零值/指针 nil/Null* 保持无效
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"id", "Name", "ns", "rb", "unknown"},
		rows:    [][]driver.Value{{nil, nil, nil, nil, int64(9)}},
	})
	type nullRecord struct {
		ID   int
		Name *string
		NS   sql.NullString
		RB   sql.RawBytes
	}
	var nr nullRecord
	if err := ScanRows(rows, &nr); err != nil || nr.ID != 0 || nr.Name != nil || nr.NS.Valid || nr.RB != nil {
		t.Fatalf("ScanRows(nullRecord) = %#v, %v", nr, err)
	}
	cleanup()

	// 全部列未知时保持兼容，忽略数据并返回零值结构体
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"nope"},
		rows:    [][]driver.Value{{int64(1)}},
	})
	var rec scanRecord
	if err := ScanRows(rows, &rec); err != nil || rec != (scanRecord{}) {
		t.Fatalf("ScanRows(all unknown columns) = %#v, %v", rec, err)
	}
	cleanup()
}

func TestCloneRawBytesBranches(t *testing.T) {
	var nilPtr *sql.RawBytes
	cloneRawBytes(reflect.ValueOf(nilPtr))

	empty := reflect.New(rawBytesType).Elem()
	cloneRawBytes(empty)

	cloneRawBytes(reflect.ValueOf("plain"))

	rb := reflect.New(rawBytesType).Elem()
	rb.Set(reflect.ValueOf(sql.RawBytes("abc")))
	cloneRawBytes(rb)
	if string(rb.Interface().(sql.RawBytes)) != "abc" {
		t.Fatalf("cloneRawBytes = %q", rb.Interface().(sql.RawBytes))
	}
}

// withScanMapRow 临时替换 scanMapRow seam，并在函数退出时立即恢复，
// 避免测试失败或 panic 时泄漏全局 seam。
func withScanMapRow(t *testing.T, fn func(ColumnScanner, ...any) error, run func()) {
	t.Helper()
	orig := scanMapRow
	scanMapRow = fn
	defer func() { scanMapRow = orig }()
	run()
}

func TestScanRowsMapScanErrorSeam(t *testing.T) {
	seamErr := errors.New("scan map failed")
	withScanMapRow(t, func(ColumnScanner, ...any) error {
		return seamErr
	}, func() {
		rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}})
		defer cleanup()
		maps := []map[string]any{{"old": 1}}
		err := ScanRows(rows, &maps)
		if !errors.Is(err, seamErr) || !strings.HasPrefix(err.Error(), "sqlscan: scan row: ") {
			t.Fatalf("ScanRows([]map scanMap error) = %v, want wrapped seam error", err)
		}
		if len(maps) != 1 || maps[0]["old"] != 1 {
			t.Fatalf("ScanRows([]map error) modified destination: %#v", maps)
		}

		rows2, cleanup2 := newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}})
		defer cleanup2()
		singleMap := map[string]any{"old": 1}
		err = ScanRows(rows2, &singleMap)
		if !errors.Is(err, seamErr) || !strings.HasPrefix(err.Error(), "sqlscan: scan row: ") {
			t.Fatalf("ScanRows(map scanMap error) = %v, want wrapped seam error", err)
		}
		if len(singleMap) != 1 || singleMap["old"] != 1 {
			t.Fatalf("ScanRows(map error) modified destination: %#v", singleMap)
		}
	})

	// seam 已恢复，正常 map 扫描应成功
	rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}})
	defer cleanup()
	var singleMap map[string]any
	if err := ScanRows(rows, &singleMap); err != nil || singleMap["id"] != int64(1) {
		t.Fatalf("ScanRows(map after seam restore) = %#v, %v", singleMap, err)
	}
}

func TestResetDestinationSemantics(t *testing.T) {
	// 行集合切片：非 nil 空切片
	rowSlice := reflect.New(reflect.TypeOf([]int{})).Elem()
	rowSlice.Set(reflect.ValueOf([]int{1, 2}))
	resetDestination(rowSlice)
	if rowSlice.IsNil() || rowSlice.Len() != 0 {
		t.Fatalf("resetDestination([]int) = %#v", rowSlice)
	}

	// map：非 nil 空 map
	mapVal := reflect.New(mapType).Elem()
	mapVal.Set(reflect.ValueOf(map[string]any{"old": 1}))
	resetDestination(mapVal)
	if mapVal.IsNil() || mapVal.Len() != 0 {
		t.Fatalf("resetDestination(map) = %#v", mapVal)
	}

	// 单值 []byte、命名 []byte、sql.RawBytes：nil 零值
	for _, typ := range []reflect.Type{
		reflect.TypeOf([]byte{}),
		reflect.TypeOf(namedBytes{}),
		reflect.TypeOf(sql.RawBytes{}),
	} {
		v := reflect.New(typ).Elem()
		v.Set(reflect.ValueOf([]byte("old")).Convert(typ))
		resetDestination(v)
		if !v.IsNil() {
			t.Fatalf("resetDestination(%s) = %#v, want nil", typ, v.Interface())
		}
	}

	// 基础类型：零值
	n := reflect.New(reflect.TypeOf(0)).Elem()
	n.SetInt(9)
	resetDestination(n)
	if n.Int() != 0 {
		t.Fatalf("resetDestination(int) = %d, want 0", n.Int())
	}
}

var errFailingScanner = errors.New("scanner failed")

type failingScanner struct {
	Value string
}

func (s *failingScanner) Scan(any) error {
	s.Value = "mutated"
	return errFailingScanner
}

func TestScanRowsSingleValueNoPartialMutation(t *testing.T) {
	// 基础类型错误时目标不变
	rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{"bad"}}})
	n := 7
	if err := ScanRows(rows, &n); err == nil || n != 7 {
		cleanup()
		t.Fatalf("ScanRows(int error) = %d, want 7, err=%v", n, err)
	}
	cleanup()

	// 指针基础类型错误时目标指针及值不变
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{"bad"}}})
	v := 5
	np := &v
	if err := ScanRows(rows, &np); err == nil || np != &v || *np != 5 {
		cleanup()
		t.Fatalf("ScanRows(*int error) = %v, want original pointer, err=%v", np, err)
	}
	cleanup()

	// Scanner 已修改临时值后报错，目标仍保持原值
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"s"}, rows: [][]driver.Value{{"x"}}})
	fs := failingScanner{Value: "orig"}
	err := ScanRows(rows, &fs)
	if !errors.Is(err, errFailingScanner) || !strings.HasPrefix(err.Error(), "sqlscan: scan row: ") || fs.Value != "orig" {
		cleanup()
		t.Fatalf("ScanRows(Scanner error) = %#v, want orig, err=%v", fs, err)
	}
	cleanup()
}

func TestScanRowsErrorsKeepDestination(t *testing.T) {
	// 行切片错误时保留原切片
	rows, cleanup := newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{"bad"}}})
	recs := []scanRecord{{ID: 9}}
	if err := ScanRows(rows, &recs); err == nil || len(recs) != 1 || recs[0].ID != 9 {
		cleanup()
		t.Fatalf("ScanRows([]struct error) = %#v, err=%v", recs, err)
	}
	cleanup()

	// 标量切片错误时保留原切片
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}, rows: [][]driver.Value{{"bad"}}})
	nums := []int{1, 2}
	if err := ScanRows(rows, &nums); err == nil || len(nums) != 2 || nums[0] != 1 || nums[1] != 2 {
		cleanup()
		t.Fatalf("ScanRows([]int error) = %#v, err=%v", nums, err)
	}
	cleanup()

	// 单结构体错误时保留原值
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id"}, rows: [][]driver.Value{{"bad"}}})
	rec := scanRecord{ID: 9}
	if err := ScanRows(rows, &rec); err == nil || rec.ID != 9 {
		cleanup()
		t.Fatalf("ScanRows(struct error) = %#v, err=%v", rec, err)
	}
	cleanup()
}

func TestScanRowsStrictColumns(t *testing.T) {
	// 严格模式：[]struct 未知列返回明确错误
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"id", "unknown"},
		rows:    [][]driver.Value{{int64(1), "x"}},
	})
	recs := []scanRecord{{ID: 9}}
	err := ScanRowsWithOptions(rows, &recs, ScanOptions{StrictColumns: true})
	if err == nil || !strings.Contains(err.Error(), "unknown column") || !strings.Contains(err.Error(), "unknown") {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(strict []struct) err = %v", err)
	}
	if len(recs) != 1 || recs[0].ID != 9 {
		cleanup()
		t.Fatalf("strict []struct error modified destination: %#v", recs)
	}
	cleanup()

	// 严格模式：单结构体未知列（即使空结果也校验列）
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"id", "extra"}})
	rec := scanRecord{ID: 5}
	if err := ScanRowsWithOptions(rows, &rec, ScanOptions{StrictColumns: true}); err == nil ||
		!strings.Contains(err.Error(), "extra") {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(strict struct empty rows) err = %v", err)
	}
	if rec.ID != 5 {
		cleanup()
		t.Fatalf("strict struct error modified destination: %#v", rec)
	}
	cleanup()

	// 严格模式：*struct 未知列
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"nope"}})
	var recPtr *scanRecord
	if err := ScanRowsWithOptions(rows, &recPtr, ScanOptions{StrictColumns: true}); err == nil {
		cleanup()
		t.Fatal("ScanRowsWithOptions(strict *struct) want error")
	}
	cleanup()

	// 严格模式：所有列均映射成功
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"id", "n"},
		rows:    [][]driver.Value{{int64(2), "ok"}},
	})
	var okRecs []scanRecord
	if err := ScanRowsWithOptions(rows, &okRecs, ScanOptions{StrictColumns: true}); err != nil ||
		len(okRecs) != 1 || okRecs[0].ID != 2 || okRecs[0].Name != "ok" {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(strict known) = %#v, %v", okRecs, err)
	}
	cleanup()

	// 严格模式不影响 map 与 []any 等非结构体目标
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"a"},
		rows:    [][]driver.Value{{int64(1)}},
	})
	var m map[string]any
	if err := ScanRowsWithOptions(rows, &m, ScanOptions{StrictColumns: true}); err != nil || m["a"] != int64(1) {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(strict map) = %#v, %v", m, err)
	}
	cleanup()

	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"v"},
		rows:    [][]driver.Value{{"x"}},
	})
	var anys []any
	if err := ScanRowsWithOptions(rows, &anys, ScanOptions{StrictColumns: true}); err != nil ||
		len(anys) != 1 || anys[0] != "x" {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(strict []any) = %#v, %v", anys, err)
	}
	cleanup()
}

type AmbiguousBaseA struct {
	X string `sql:"x"`
}

type AmbiguousBaseB struct {
	X string `sql:"x"`
}

type ambiguousOuter struct {
	AmbiguousBaseA
	AmbiguousBaseB
}

type ShadowBaseFirst struct {
	Name string `sql:"name"`
}

type shadowOuterAfter struct {
	ShadowBaseFirst
	Name string `sql:"name"`
}

func TestStructFieldsEmbeddingRules(t *testing.T) {
	// 同深度嵌入字段冲突：记录歧义并在列命中时返回明确错误，避免静默零值
	fields := structFields(reflect.TypeOf(ambiguousOuter{}))
	if _, ok := fields["x"]; ok {
		t.Fatal("structFields ambiguous embedded field should be omitted")
	}
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"x"},
		rows:    [][]driver.Value{{"ignored"}},
	})
	var amb ambiguousOuter
	err := ScanRows(rows, &amb)
	if err == nil || !strings.Contains(err.Error(), "sqlscan: ambiguous field") ||
		!strings.Contains(err.Error(), `"x"`) {
		cleanup()
		t.Fatalf("ScanRows(ambiguousOuter) err = %v, want ambiguous field error", err)
	}
	if amb.AmbiguousBaseA.X != "" || amb.AmbiguousBaseB.X != "" {
		cleanup()
		t.Fatalf("ScanRows(ambiguousOuter) modified destination: %#v", amb)
	}
	cleanup()

	// 严格模式同样返回歧义错误，且不修改原有目标
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"x"}})
	amb = ambiguousOuter{
		AmbiguousBaseA: AmbiguousBaseA{X: "keep-a"},
		AmbiguousBaseB: AmbiguousBaseB{X: "keep-b"},
	}
	err = ScanRowsWithOptions(rows, &amb, ScanOptions{StrictColumns: true})
	if err == nil || !strings.Contains(err.Error(), "sqlscan: ambiguous field") {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(ambiguousOuter strict) err = %v, want ambiguous field error", err)
	}
	if amb.AmbiguousBaseA.X != "keep-a" || amb.AmbiguousBaseB.X != "keep-b" {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(ambiguousOuter strict) modified destination: %#v", amb)
	}
	cleanup()

	// 歧义字段同时存在外层同名字段时，外层字段遮蔽歧义并正常扫描
	type ambiguousWithOuter struct {
		AmbiguousBaseA
		AmbiguousBaseB
		X string `sql:"x"`
	}
	fields = structFields(reflect.TypeOf(ambiguousWithOuter{}))
	if _, ok := fields["x"]; !ok {
		t.Fatal("structFields(ambiguousWithOuter) want shadowed outer field")
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"x"},
		rows:    [][]driver.Value{{"outer"}},
	})
	var shadowAmb ambiguousWithOuter
	if err := ScanRows(rows, &shadowAmb); err != nil || shadowAmb.X != "outer" {
		cleanup()
		t.Fatalf("ScanRows(ambiguousWithOuter) = %#v, %v", shadowAmb, err)
	}
	cleanup()

	// 外层字段定义在嵌入字段之后时仍优先
	fields = structFields(reflect.TypeOf(shadowOuterAfter{}))
	f, ok := fields["name"]
	if !ok || f.depth != 0 || len(f.index) != 1 || f.index[0] != 1 {
		t.Fatalf("structFields(shadowOuterAfter) = %#v, ok=%v", f, ok)
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"name"},
		rows:    [][]driver.Value{{"outer-after"}},
	})
	var shadow shadowOuterAfter
	if err := ScanRows(rows, &shadow); err != nil || shadow.Name != "outer-after" ||
		shadow.ShadowBaseFirst.Name != "" {
		cleanup()
		t.Fatalf("ScanRows(shadowOuterAfter) = %#v, %v", shadow, err)
	}
	cleanup()
}

// scriptedScanner 是仅实现最小 ColumnScanner 接口的测试替身，
// 用于验证 ScanColumnScanner 与 *sql.Rows 解耦后的行为。
type scriptedScanner struct {
	columns []string
	colErr  error
	rows    int
	next    int
	scanFn  func(dest ...any) error
	err     error
}

func (s *scriptedScanner) Columns() ([]string, error) { return s.columns, s.colErr }

func (s *scriptedScanner) Next() bool {
	if s.next >= s.rows {
		return false
	}
	s.next++
	return true
}

func (s *scriptedScanner) Scan(dest ...any) error {
	if s.scanFn != nil {
		return s.scanFn(dest...)
	}
	return nil
}

func (s *scriptedScanner) Err() error { return s.err }

// rowsColumnScanner 适配 *sql.Rows 为 ColumnScanner，模拟 entsql.Rows 等包装类型。
type rowsColumnScanner struct{ rows *sql.Rows }

func (r rowsColumnScanner) Columns() ([]string, error) { return r.rows.Columns() }
func (r rowsColumnScanner) Next() bool                 { return r.rows.Next() }
func (r rowsColumnScanner) Scan(dest ...any) error     { return r.rows.Scan(dest...) }
func (r rowsColumnScanner) Err() error                 { return r.rows.Err() }

func TestScanColumnScannerValidationAndErrorPassthrough(t *testing.T) {
	if err := ScanColumnScanner(nil, &[]int{}, ScanOptions{}); err == nil {
		t.Fatal("ScanColumnScanner(nil scanner) want error")
	}
	var typedNil *sql.Rows
	if err := ScanColumnScanner(typedNil, &[]int{}, ScanOptions{}); err == nil {
		t.Fatal("ScanColumnScanner(typed nil scanner) want error")
	}
	sc := &scriptedScanner{columns: []string{"a"}}
	if err := ScanColumnScanner(sc, nil, ScanOptions{}); err == nil {
		t.Fatal("ScanColumnScanner(nil dest) want error")
	}
	if err := ScanColumnScanner(sc, 1, ScanOptions{}); err == nil {
		t.Fatal("ScanColumnScanner(non-pointer) want error")
	}
	var nilPtr *int
	if err := ScanColumnScanner(sc, nilPtr, ScanOptions{}); err == nil {
		t.Fatal("ScanColumnScanner(typed nil) want error")
	}

	// Columns() 错误原样返回
	colErr := errors.New("columns failed")
	if err := ScanColumnScanner(&scriptedScanner{colErr: colErr}, &[]int{}, ScanOptions{}); err != colErr {
		t.Fatalf("ScanColumnScanner(Columns error) = %v, want exact %v", err, colErr)
	}

	// Err() 非 ErrNoRows 错误原样返回，且保持原目标不变
	rowsErr := errors.New("rows err")
	m := map[string]any{"old": int64(1)}
	if err := ScanColumnScanner(&scriptedScanner{columns: []string{"a"}, err: rowsErr}, &m, ScanOptions{}); err != rowsErr {
		t.Fatalf("ScanColumnScanner(Err error) = %v, want exact %v", err, rowsErr)
	}
	if len(m) != 1 || m["old"] != int64(1) {
		t.Fatalf("ScanColumnScanner(Err error) modified map: %#v", m)
	}

	// sql.ErrNoRows 路径：错误原样返回，同时目标按空结果重置为非 nil 空 map
	m = map[string]any{"old": int64(1)}
	err := ScanColumnScanner(&scriptedScanner{columns: []string{"a"}, err: sql.ErrNoRows}, &m, ScanOptions{})
	if err != sql.ErrNoRows {
		t.Fatalf("ScanColumnScanner(ErrNoRows map) = %v, want exact sql.ErrNoRows", err)
	}
	if m == nil || len(m) != 0 {
		t.Fatalf("ScanColumnScanner(ErrNoRows map) = %#v, want non-nil empty map", m)
	}

	// sql.ErrNoRows 路径：行集合切片重置为非 nil 空切片
	nums := []int{1, 2}
	err = ScanColumnScanner(&scriptedScanner{columns: []string{"n"}, err: sql.ErrNoRows}, &nums, ScanOptions{})
	if err != sql.ErrNoRows || nums == nil || len(nums) != 0 {
		t.Fatalf("ScanColumnScanner(ErrNoRows slice) = %#v, %v", nums, err)
	}

	// sql.ErrNoRows 路径：单值重置为零值
	n := 5
	err = ScanColumnScanner(&scriptedScanner{columns: []string{"n"}, err: sql.ErrNoRows}, &n, ScanOptions{})
	if err != sql.ErrNoRows || n != 0 {
		t.Fatalf("ScanColumnScanner(ErrNoRows single) = %d, %v", n, err)
	}

	// Next/Scan 成功后 Err() 返回错误：错误原样返回且不修改目标
	afterErr := errors.New("deferred rows error")
	n = 7
	err = ScanColumnScanner(&scriptedScanner{columns: []string{"n"}, rows: 1, err: afterErr}, &n, ScanOptions{})
	if err != afterErr || n != 7 {
		t.Fatalf("ScanColumnScanner(single deferred Err) = %d, %v", n, err)
	}
	m = map[string]any{"old": int64(1)}
	err = ScanColumnScanner(&scriptedScanner{columns: []string{"a"}, rows: 1, err: afterErr}, &m, ScanOptions{})
	if err != afterErr || len(m) != 1 || m["old"] != int64(1) {
		t.Fatalf("ScanColumnScanner(map deferred Err) = %#v, %v", m, err)
	}
	rec := scanRecord{ID: 9}
	err = ScanColumnScanner(&scriptedScanner{columns: []string{"id"}, rows: 1, err: afterErr}, &rec, ScanOptions{})
	if err != afterErr || rec.ID != 9 {
		t.Fatalf("ScanColumnScanner(struct deferred Err) = %#v, %v", rec, err)
	}
}

func TestScanColumnScannerAdapter(t *testing.T) {
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"id", "n"},
		rows:    [][]driver.Value{{int64(1), "a"}, {int64(2), "b"}},
	})
	defer cleanup()
	var records []scanRecord
	if err := ScanColumnScanner(rowsColumnScanner{rows: rows}, &records, ScanOptions{}); err != nil ||
		len(records) != 2 || records[0].ID != 1 || records[1].Name != "b" {
		t.Fatalf("ScanColumnScanner(adapter) = %#v, %v", records, err)
	}

	rows2, cleanup2 := newFakeRows(t, fakeResponse{columns: []string{"id", "extra"}})
	defer cleanup2()
	var rec scanRecord
	if err := ScanColumnScanner(rowsColumnScanner{rows: rows2}, &rec, ScanOptions{StrictColumns: true}); err == nil ||
		!strings.Contains(err.Error(), "unknown column") {
		t.Fatalf("ScanColumnScanner(adapter strict) err = %v", err)
	}
}

func TestScanColumnScannerScanErrorWrapping(t *testing.T) {
	sentinel := errors.New("scan boom")
	destinations := []struct {
		name string
		dest any
	}{
		{name: "single", dest: new(int)},
		{name: "single-pointer", dest: new(*int)},
		{name: "map", dest: new(map[string]any)},
		{name: "struct", dest: new(scanRecord)},
		{name: "struct-pointer", dest: new(*scanRecord)},
		{name: "scalar-slice", dest: new([]int)},
		{name: "pointer-slice", dest: new([]*int)},
		{name: "struct-slice", dest: new([]scanRecord)},
		{name: "any-slice", dest: new([]any)},
		{name: "map-slice", dest: new([]map[string]any)},
	}
	for _, tc := range destinations {
		sc := &scriptedScanner{
			columns: []string{"a"},
			rows:    1,
			scanFn: func(...any) error {
				return sentinel
			},
		}
		err := ScanColumnScanner(sc, tc.dest, ScanOptions{})
		if !errors.Is(err, sentinel) {
			t.Fatalf("%s: errors.Is(err, sentinel) = false, err = %v", tc.name, err)
		}
		if !strings.HasPrefix(err.Error(), "sqlscan: scan row: ") {
			t.Fatalf("%s: err = %q, want sqlscan: scan row prefix", tc.name, err.Error())
		}
	}
}

func TestResetDestinationExported(t *testing.T) {
	if err := ResetDestination(nil); err == nil {
		t.Fatal("ResetDestination(nil) want error")
	}
	if err := ResetDestination(1); err == nil {
		t.Fatal("ResetDestination(non-pointer) want error")
	}
	var nilPtr *map[string]any
	if err := ResetDestination(nilPtr); err == nil {
		t.Fatal("ResetDestination(typed nil) want error")
	}

	m := map[string]any{"old": 1}
	if err := ResetDestination(&m); err != nil || m == nil || len(m) != 0 {
		t.Fatalf("ResetDestination(map) = %#v, %v", m, err)
	}

	s := []int{1, 2}
	if err := ResetDestination(&s); err != nil || s == nil || len(s) != 0 {
		t.Fatalf("ResetDestination(slice) = %#v, %v", s, err)
	}

	b := []byte("old")
	if err := ResetDestination(&b); err != nil || b != nil {
		t.Fatalf("ResetDestination([]byte) = %#v, %v", b, err)
	}

	rb := sql.RawBytes("old")
	if err := ResetDestination(&rb); err != nil || rb != nil {
		t.Fatalf("ResetDestination(RawBytes) = %#v, %v", rb, err)
	}

	n := 9
	if err := ResetDestination(&n); err != nil || n != 0 {
		t.Fatalf("ResetDestination(int) = %d, %v", n, err)
	}
}

type jsonFallbackNested struct {
	Count int `json:"count"`
}

type jsonFallbackRecord struct {
	Tags   []string            `json:"tags"`
	Meta   map[string]any      `json:"meta"`
	Nested *jsonFallbackNested `json:"nested"`
	Title  string              `json:"title"`
}

func TestScanJSONDecodeFallback(t *testing.T) {
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"tags", "meta", "nested", "title"},
		rows: [][]driver.Value{
			{[]byte(`["a","b"]`), []byte(`{"k":"v"}`), []byte(`{"count":2}`), "hello"},
			{nil, nil, nil, "only-title"},
		},
	})
	defer cleanup()
	var records []jsonFallbackRecord
	if err := ScanRowsWithOptions(rows, &records, ScanOptions{DecodeJSON: true}); err != nil {
		t.Fatalf("ScanRowsWithOptions(DecodeJSON) error = %v", err)
	}
	if len(records) != 2 || len(records[0].Tags) != 2 || records[0].Tags[0] != "a" || records[0].Meta["k"] != "v" {
		t.Fatalf("records[0] = %#v", records[0])
	}
	if records[0].Nested == nil || records[0].Nested.Count != 2 || records[0].Title != "hello" {
		t.Fatalf("records[0] = %#v", records[0])
	}
	if len(records[1].Tags) != 0 || records[1].Meta != nil || records[1].Nested != nil || records[1].Title != "only-title" {
		t.Fatalf("records[1] = %#v", records[1])
	}

	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags"},
		rows:    [][]driver.Value{{[]byte("not-json")}},
	})
	defer cleanup()
	var bad jsonFallbackRecord
	if err := ScanRowsWithOptions(rows, &bad, ScanOptions{DecodeJSON: true}); err == nil {
		t.Fatal("ScanRowsWithOptions(invalid json) want error")
	}

	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags"},
		rows:    [][]driver.Value{{[]byte(`["a"]`)}},
	})
	defer cleanup()
	if err := ScanRows(rows, &bad); err == nil {
		t.Fatal("ScanRows([]string without DecodeJSON) want error")
	}

	type pointerRecord struct {
		Tags *[]string `json:"tags"`
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags"},
		rows:    [][]driver.Value{{[]byte(`["x"]`)}},
	})
	defer cleanup()
	var pr pointerRecord
	if err := ScanRowsWithOptions(rows, &pr, ScanOptions{DecodeJSON: true}); err != nil {
		t.Fatalf("ScanRowsWithOptions(pointer json) error = %v", err)
	}
	if pr.Tags == nil || len(*pr.Tags) != 1 || (*pr.Tags)[0] != "x" {
		t.Fatalf("pr = %#v", pr)
	}
}

func TestCanDirectScan(t *testing.T) {
	if canDirectScan(nil) {
		t.Fatal("canDirectScan(nil) want false")
	}
	cases := []struct {
		typ  reflect.Type
		want bool
	}{
		{reflect.TypeOf(time.Time{}), true},
		{reflect.TypeOf(stringScanner("")), true},
		{reflect.TypeOf((*int)(nil)).Elem(), true},
		{reflect.TypeOf([]byte(nil)), true},
		{reflect.TypeOf([]string(nil)), false},
		{reflect.TypeOf(struct{}{}), false},
	}
	for _, tc := range cases {
		if got := canDirectScan(tc.typ); got != tc.want {
			t.Fatalf("canDirectScan(%v) = %v, want %v", tc.typ, got, tc.want)
		}
	}
	ptrSlice := reflect.TypeOf((*[]string)(nil))
	if canDirectScan(ptrSlice) {
		t.Fatal("canDirectScan(*[]string) want false")
	}
	ptrTime := reflect.TypeOf((*time.Time)(nil))
	if !canDirectScan(ptrTime) {
		t.Fatal("canDirectScan(*time.Time) want true")
	}
}

type SelfCycleNode struct {
	*SelfCycleNode
	ID int `sql:"id"`
}

type MutualCycleA struct {
	*MutualCycleB
	A string `sql:"a"`
}

type MutualCycleB struct {
	*MutualCycleA
	B string `sql:"b"`
}

func TestStructFieldsCycleGuard(t *testing.T) {
	fields := structFields(reflect.TypeOf(SelfCycleNode{}))
	if len(fields) != 1 {
		t.Fatalf("structFields(SelfCycleNode) = %#v, want only id", fields)
	}
	if _, ok := fields["id"]; !ok {
		t.Fatal("structFields(SelfCycleNode) missing id")
	}
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"id"},
		rows:    [][]driver.Value{{int64(7)}},
	})
	var node SelfCycleNode
	if err := ScanRows(rows, &node); err != nil || node.ID != 7 {
		cleanup()
		t.Fatalf("ScanRows(SelfCycleNode) = %#v, %v", node, err)
	}
	cleanup()

	fields = structFields(reflect.TypeOf(MutualCycleA{}))
	if len(fields) != 2 {
		t.Fatalf("structFields(MutualCycleA) = %#v, want a and b", fields)
	}
	for _, key := range []string{"a", "b"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("structFields(MutualCycleA) missing %q", key)
		}
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"a", "b"},
		rows:    [][]driver.Value{{"va", "vb"}},
	})
	var a MutualCycleA
	if err := ScanRows(rows, &a); err != nil || a.A != "va" || a.B != "vb" || a.MutualCycleB == nil {
		cleanup()
		t.Fatalf("ScanRows(MutualCycleA) = %#v, %v", a, err)
	}
	cleanup()
}

type ambiguousWithKnown struct {
	AmbiguousBaseA
	AmbiguousBaseB
	OK string `sql:"ok"`
}

func TestAmbiguousFieldNotSelected(t *testing.T) {
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"ok"},
		rows:    [][]driver.Value{{"value"}},
	})
	defer cleanup()
	var rec ambiguousWithKnown
	if err := ScanRows(rows, &rec); err != nil || rec.OK != "value" {
		t.Fatalf("ScanRows(ambiguousWithKnown) = %#v, %v", rec, err)
	}

	rows2, cleanup2 := newFakeRows(t, fakeResponse{
		columns: []string{"ok"},
		rows:    [][]driver.Value{{"strict"}},
	})
	defer cleanup2()
	rec = ambiguousWithKnown{}
	if err := ScanRowsWithOptions(rows2, &rec, ScanOptions{StrictColumns: true}); err != nil || rec.OK != "strict" {
		t.Fatalf("ScanRowsWithOptions(ambiguousWithKnown strict) = %#v, %v", rec, err)
	}

	// 歧义列未命中时默认模式忽略未知列，严格模式报 unknown column 而非 ambiguous。
	rows3, cleanup3 := newFakeRows(t, fakeResponse{
		columns: []string{"unrelated"},
		rows:    [][]driver.Value{{"ignored"}},
	})
	defer cleanup3()
	var amb ambiguousOuter
	if err := ScanRows(rows3, &amb); err != nil {
		t.Fatalf("ScanRows(ambiguousOuter unrelated) error = %v", err)
	}
	rows4, cleanup4 := newFakeRows(t, fakeResponse{
		columns: []string{"unrelated"},
		rows:    [][]driver.Value{{"ignored"}},
	})
	defer cleanup4()
	err := ScanRowsWithOptions(rows4, &amb, ScanOptions{StrictColumns: true})
	if err == nil || !strings.Contains(err.Error(), "unknown column") || strings.Contains(err.Error(), "ambiguous field") {
		t.Fatalf("ScanRowsWithOptions(ambiguousOuter unrelated strict) err = %v", err)
	}
}

func TestUnsupportedDestinationTypes(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 1
	chs := []chan int{ch}
	mm := map[string]string{"old": "v"}
	maps := []map[string]string{{"old": "v"}}
	var fn func()
	var anyErr error
	type destCase struct {
		name string
		dest any
		ok   func() bool
	}
	cases := []destCase{
		{name: "chan", dest: &ch, ok: func() bool { return ch == ch && len(ch) == 1 }},
		{name: "slice-of-chan", dest: &chs, ok: func() bool { return len(chs) == 1 && chs[0] == ch }},
		{name: "map-string-string", dest: &mm, ok: func() bool { return len(mm) == 1 && mm["old"] == "v" }},
		{name: "slice-of-map-string-string", dest: &maps, ok: func() bool { return len(maps) == 1 && maps[0]["old"] == "v" }},
		{name: "func", dest: &fn, ok: func() bool { return fn == nil }},
		{name: "non-empty-interface", dest: &anyErr, ok: func() bool { return anyErr == nil }},
	}
	for _, tc := range cases {
		for _, withRows := range []bool{false, true} {
			name := tc.name + "/empty"
			if withRows {
				name = tc.name + "/rows"
			}
			t.Run(name, func(t *testing.T) {
				resp := fakeResponse{columns: []string{"a"}}
				if withRows {
					resp.rows = [][]driver.Value{{int64(1)}}
				}
				rows, cleanup := newFakeRows(t, resp)
				defer cleanup()
				err := ScanRows(rows, tc.dest)
				if err == nil || !strings.Contains(err.Error(), "unsupported destination type") {
					t.Fatalf("ScanRows() error = %v, want unsupported destination type", err)
				}
				if !tc.ok() {
					t.Fatalf("ScanRows() modified destination for %s", tc.name)
				}
			})
		}
	}

	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"v"},
		rows:    [][]driver.Value{{int64(4)}},
	})
	var anyDest any
	if err := ScanRows(rows, &anyDest); err != nil || anyDest != int64(4) {
		cleanup()
		t.Fatalf("ScanRows(single any) = %#v, %v", anyDest, err)
	}
	cleanup()
}

func TestScanJSONDecodeErrorsAndNulls(t *testing.T) {
	// 非法 JSON：精确列名、底层 *json.SyntaxError、目标不变（单结构体与切片）
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"tags", "title"},
		rows:    [][]driver.Value{{[]byte("{bad"), "new"}},
	})
	dest := jsonFallbackRecord{Tags: []string{"old"}, Title: "orig"}
	err := ScanRowsWithOptions(rows, &dest, ScanOptions{DecodeJSON: true})
	cleanup()
	if err == nil || !strings.Contains(err.Error(), `sqlscan: decode json column "tags"`) {
		t.Fatalf("ScanRowsWithOptions(invalid json) err = %v", err)
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("ScanRowsWithOptions(invalid json) err = %v, want *json.SyntaxError", err)
	}
	if len(dest.Tags) != 1 || dest.Tags[0] != "old" || dest.Title != "orig" {
		t.Fatalf("ScanRowsWithOptions(invalid json) modified destination: %#v", dest)
	}

	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags"},
		rows:    [][]driver.Value{{[]byte("{bad")}},
	})
	recs := []jsonFallbackRecord{{Tags: []string{"old"}, Title: "orig"}}
	err = ScanRowsWithOptions(rows, &recs, ScanOptions{DecodeJSON: true})
	cleanup()
	if err == nil || len(recs) != 1 || recs[0].Title != "orig" || len(recs[0].Tags) != 1 {
		t.Fatalf("ScanRowsWithOptions(invalid json slice) recs=%#v err=%v", recs, err)
	}

	// 空 []byte 按非法 JSON 处理并保留目标
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags"},
		rows:    [][]driver.Value{{[]byte{}}},
	})
	dest = jsonFallbackRecord{Tags: []string{"keep"}}
	err = ScanRowsWithOptions(rows, &dest, ScanOptions{DecodeJSON: true})
	cleanup()
	if err == nil || !strings.Contains(err.Error(), `decode json column "tags"`) {
		t.Fatalf("ScanRowsWithOptions(empty json) err = %v", err)
	}
	syntaxErr = nil
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("ScanRowsWithOptions(empty json) err = %v, want *json.SyntaxError", err)
	}
	if len(dest.Tags) != 1 || dest.Tags[0] != "keep" {
		t.Fatalf("ScanRowsWithOptions(empty json) modified destination: %#v", dest)
	}

	// 字符串列中的 JSON
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags", "meta", "nested", "title"},
		rows:    [][]driver.Value{{`["x","y"]`, `{"k":"v"}`, `{"count":3}`, "str"}},
	})
	var strRec jsonFallbackRecord
	if err := ScanRowsWithOptions(rows, &strRec, ScanOptions{DecodeJSON: true}); err != nil ||
		len(strRec.Tags) != 2 || strRec.Tags[1] != "y" || strRec.Meta["k"] != "v" ||
		strRec.Nested == nil || strRec.Nested.Count != 3 || strRec.Title != "str" {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(string json) = %#v, %v", strRec, err)
	}
	cleanup()

	// JSON null 写入指针与非指针字段
	type jsonNullRecord struct {
		Tags   *[]string           `json:"tags"`
		List   []string            `json:"list"`
		Meta   map[string]int      `json:"meta"`
		Nested jsonFallbackNested  `json:"nested"`
		Ptr    *jsonFallbackNested `json:"ptr"`
	}
	oldTags := []string{"old"}
	oldNested := jsonFallbackNested{Count: 9}
	nullDest := jsonNullRecord{
		Tags:   &oldTags,
		List:   []string{"old"},
		Meta:   map[string]int{"old": 1},
		Nested: oldNested,
		Ptr:    &oldNested,
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags", "list", "meta", "nested", "ptr"},
		rows:    [][]driver.Value{{[]byte("null"), []byte("null"), []byte("null"), []byte("null"), []byte("null")}},
	})
	if err := ScanRowsWithOptions(rows, &nullDest, ScanOptions{DecodeJSON: true}); err != nil {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(json null) error = %v", err)
	}
	cleanup()
	if nullDest.Tags != nil || nullDest.List != nil || nullDest.Meta != nil ||
		nullDest.Nested != (jsonFallbackNested{}) || nullDest.Ptr != nil {
		t.Fatalf("ScanRowsWithOptions(json null) = %#v", nullDest)
	}

	// 匿名嵌入指针按需分配后解码 JSON
	type JSONEmbedBase struct {
		Tags []string `json:"tags"`
	}
	type jsonEmbedHolder struct {
		*JSONEmbedBase
		Title string `json:"title"`
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"tags", "title"},
		rows:    [][]driver.Value{{[]byte(`["embed"]`), "t"}},
	})
	var holder jsonEmbedHolder
	if err := ScanRowsWithOptions(rows, &holder, ScanOptions{DecodeJSON: true}); err != nil {
		cleanup()
		t.Fatalf("ScanRowsWithOptions(json embed) error = %v", err)
	}
	cleanup()
	if holder.JSONEmbedBase == nil || len(holder.Tags) != 1 || holder.Tags[0] != "embed" || holder.Title != "t" {
		t.Fatalf("ScanRowsWithOptions(json embed) = %#v", holder)
	}
}

func TestRawBytesNilAndEmptyResultSemantics(t *testing.T) {
	// cloneRawBytes 外层非 nil、内层 nil
	var inner *sql.RawBytes
	outer := &inner
	cloneRawBytes(reflect.ValueOf(outer))
	if outer == nil || *outer != nil {
		t.Fatalf("cloneRawBytes(outer nonnil inner nil) = %v", outer)
	}

	// NULL *sql.RawBytes 单值目标
	rows, cleanup := newFakeRows(t, fakeResponse{
		columns: []string{"b"},
		rows:    [][]driver.Value{{nil}},
	})
	oldRaw := sql.RawBytes("old")
	rbp := &oldRaw
	if err := ScanRows(rows, &rbp); err != nil || rbp != nil {
		cleanup()
		t.Fatalf("ScanRows(NULL *RawBytes) = %#v, %v", rbp, err)
	}
	cleanup()

	// NULL *sql.RawBytes 结构体字段
	type rawNullRecord struct {
		RB *sql.RawBytes
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"rb"},
		rows:    [][]driver.Value{{nil}},
	})
	var rawNull rawNullRecord
	if err := ScanRows(rows, &rawNull); err != nil || rawNull.RB != nil {
		cleanup()
		t.Fatalf("ScanRows(NULL raw field) = %#v, %v", rawNull, err)
	}
	cleanup()

	// NULL **sql.RawBytes 结构体字段
	type rawPtrPtrNullRecord struct {
		RB **sql.RawBytes
	}
	rows, cleanup = newFakeRows(t, fakeResponse{
		columns: []string{"rb"},
		rows:    [][]driver.Value{{nil}},
	})
	var rawPP rawPtrPtrNullRecord
	if err := ScanRows(rows, &rawPP); err != nil || rawPP.RB != nil {
		cleanup()
		t.Fatalf("ScanRows(NULL raw field ptrptr) = %#v, %v", rawPP, err)
	}
	cleanup()

	// 空结果：[]*int / []*sql.RawBytes / []*time.Time / []any 均重置为非 nil 空切片
	intVal := 1
	intPtrs := []*int{&intVal}
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"n"}})
	if err := ScanRows(rows, &intPtrs); err != nil || intPtrs == nil || len(intPtrs) != 0 {
		cleanup()
		t.Fatalf("ScanRows(empty []*int) = %#v, %v", intPtrs, err)
	}
	cleanup()

	rawPtrs := []*sql.RawBytes{&oldRaw}
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"b"}})
	if err := ScanRows(rows, &rawPtrs); err != nil || rawPtrs == nil || len(rawPtrs) != 0 {
		cleanup()
		t.Fatalf("ScanRows(empty []*RawBytes) = %#v, %v", rawPtrs, err)
	}
	cleanup()

	tm := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	timePtrs := []*time.Time{&tm}
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"t"}})
	if err := ScanRows(rows, &timePtrs); err != nil || timePtrs == nil || len(timePtrs) != 0 {
		cleanup()
		t.Fatalf("ScanRows(empty []*time.Time) = %#v, %v", timePtrs, err)
	}
	cleanup()

	anys := []any{int64(1)}
	rows, cleanup = newFakeRows(t, fakeResponse{columns: []string{"v"}})
	if err := ScanRows(rows, &anys); err != nil || anys == nil || len(anys) != 0 {
		cleanup()
		t.Fatalf("ScanRows(empty []any) = %#v, %v", anys, err)
	}
	cleanup()
}

func TestScanColumnScannerErrNoRowsReset(t *testing.T) {
	mkErr := func() ColumnScanner {
		return &scriptedScanner{columns: []string{"v"}, err: sql.ErrNoRows}
	}
	intVal := 5
	intPtrs := []*int{&intVal}
	rawValue := sql.RawBytes("old")
	rawPtrs := []*sql.RawBytes{&rawValue}
	tm := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	timePtrs := []*time.Time{&tm}
	anys := []any{int64(1)}
	n := 5
	p := &intVal
	rec := scanRecord{ID: 9, Embed: Embed{Name: "old"}}

	cases := []struct {
		name string
		dest any
		ok   func() bool
	}{
		{name: "[]*int", dest: &intPtrs, ok: func() bool { return intPtrs != nil && len(intPtrs) == 0 }},
		{name: "[]*RawBytes", dest: &rawPtrs, ok: func() bool { return rawPtrs != nil && len(rawPtrs) == 0 }},
		{name: "[]*time.Time", dest: &timePtrs, ok: func() bool { return timePtrs != nil && len(timePtrs) == 0 }},
		{name: "[]any", dest: &anys, ok: func() bool { return anys != nil && len(anys) == 0 }},
		{name: "int", dest: &n, ok: func() bool { return n == 0 }},
		{name: "*int", dest: &p, ok: func() bool { return p == nil }},
		{name: "struct", dest: &rec, ok: func() bool { return rec == (scanRecord{}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ScanColumnScanner(mkErr(), tc.dest, ScanOptions{})
			if err != sql.ErrNoRows {
				t.Fatalf("ScanColumnScanner(ErrNoRows) = %v, want sql.ErrNoRows", err)
			}
			if !tc.ok() {
				t.Fatalf("ScanColumnScanner(ErrNoRows %s) reset failed: dest=%#v", tc.name, tc.dest)
			}
		})
	}
}
