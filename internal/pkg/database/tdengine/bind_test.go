package tdengine

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dbutil"
)

func TestBindParamsLexical(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		args []interface{}
		want string
	}{
		{
			name: "no placeholders literal question marks",
			sql:  `SELECT '?', "x?y", ` + "`a?b`" + ` /* ? */ -- ?`,
			want: `SELECT '?', "x?y", ` + "`a?b`" + ` /* ? */ -- ?`,
		},
		{
			name: "escaped and doubled quotes",
			sql:  `SELECT 'it\'s ?', 'it''s ?', "a""?b", ` + "`c``?d`" + `, ?`,
			args: []interface{}{1},
			want: `SELECT 'it\'s ?', 'it''s ?', "a""?b", ` + "`c``?d`" + `, 1`,
		},
		{
			name: "backslash before quote and placeholder",
			sql:  `SELECT 'a\\' || '?', ?`,
			args: []interface{}{"v"},
			want: `SELECT 'a\\' || '?', 'v'`,
		},
		{
			name: "comments skipped with placeholders",
			sql:  "SELECT ? -- ?\n, ? /* ? */",
			args: []interface{}{1, 2},
			want: "SELECT 1 -- ?\n, 2 /* ? */",
		},
		{
			name: "line and block comment without terminator",
			sql:  "SELECT ? -- ?",
			args: []interface{}{1},
			want: "SELECT 1 -- ?",
		},
		{
			name: "block comment without terminator",
			sql:  "SELECT ? /* ?",
			args: []interface{}{1},
			want: "SELECT 1 /* ?",
		},
		{
			name: "unterminated quoted tokens",
			sql:  `SELECT ? WHERE a = 'unterminated\`,
			args: []interface{}{1},
			want: `SELECT 1 WHERE a = 'unterminated\`,
		},
		{
			name: "unterminated double and backtick tokens",
			sql:  "SELECT ? WHERE a = \"x? AND b = `y?",
			args: []interface{}{1},
			want: "SELECT 1 WHERE a = \"x? AND b = `y?",
		},
		{
			name: "comments contain placeholders count zero",
			sql:  "SELECT 1 -- ?\n /* ?",
			want: "SELECT 1 -- ?\n /* ?",
		},
		{
			name: "line comment at end",
			sql:  "SELECT 1 -- trailing ?",
			want: "SELECT 1 -- trailing ?",
		},
		{
			name: "escaped question literal",
			sql:  `SELECT \? FROM t WHERE a = ?`,
			args: []interface{}{1},
			want: `SELECT \? FROM t WHERE a = 1`,
		},
		{
			name: "escaped question inside string and comment",
			sql:  "SELECT 'x\\?' -- \\?\n /* \\? */ FROM t WHERE a = ?",
			args: []interface{}{2},
			want: "SELECT 'x\\?' -- \\?\n /* \\? */ FROM t WHERE a = 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BindParams(tc.sql, tc.args...)
			if err != nil {
				t.Fatalf("BindParams() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("BindParams() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBindParamsTypesAndErrors(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 600, time.FixedZone("UTC+8", 8*3600))
	cases := []struct {
		name string
		arg  interface{}
		want string
	}{
		{name: "nil", arg: nil, want: "NULL"},
		{name: "int", arg: int(-1), want: "-1"},
		{name: "int8", arg: int8(-2), want: "-2"},
		{name: "int16", arg: int16(-3), want: "-3"},
		{name: "int32", arg: int32(-4), want: "-4"},
		{name: "int64", arg: int64(-5), want: "-5"},
		{name: "uint", arg: uint(1), want: "1"},
		{name: "uint8", arg: uint8(2), want: "2"},
		{name: "uint16", arg: uint16(3), want: "3"},
		{name: "uint32", arg: uint32(4), want: "4"},
		{name: "uint64", arg: uint64(5), want: "5"},
		{name: "float32", arg: float32(1.25), want: "1.25"},
		{name: "float64", arg: float64(3.141592653589793), want: "3.141592653589793"},
		{name: "bool true", arg: true, want: "true"},
		{name: "bool false", arg: false, want: "false"},
		{name: "string", arg: "abc", want: "'abc'"},
		{name: "bytes", arg: []byte("abc"), want: "'abc'"},
		{name: "time", arg: now, want: "'2026-01-02T03:04:05.0000006+08:00'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BindParams("SELECT ?", tc.arg)
			if err != nil {
				t.Fatalf("BindParams() error = %v", err)
			}
			want := "SELECT " + tc.want
			if got != want {
				t.Fatalf("BindParams() = %q, want %q", got, want)
			}
		})
	}

	escaped, err := BindParams("SELECT ?", "a\\b'c\n\r\t\x00z")
	if err != nil {
		t.Fatalf("BindParams(escape) error = %v", err)
	}
	wantEscaped := `SELECT 'a\\b\'c\n\r\t\0z'`
	if escaped != wantEscaped {
		t.Fatalf("BindParams(escape) = %q, want %q", escaped, wantEscaped)
	}

	if _, err := BindParams("SELECT ?, ?", 1); !errors.Is(err, ErrParamCountMismatch) {
		t.Fatalf("BindParams(too few) error = %v, want ErrParamCountMismatch", err)
	}
	if _, err := BindParams("SELECT ?", 1, 2); !errors.Is(err, ErrParamCountMismatch) {
		t.Fatalf("BindParams(too many) error = %v, want ErrParamCountMismatch", err)
	}
	if _, err := BindParams("SELECT ?", struct{}{}); !errors.Is(err, ErrUnsupportedParamType) {
		t.Fatalf("BindParams(unsupported) error = %v, want ErrUnsupportedParamType", err)
	}
	injectionSQL, err := BindParams("SELECT * FROM t WHERE name = ?", "x'); DROP TABLE t; --")
	if err != nil {
		t.Fatalf("BindParams(injection) error = %v", err)
	}
	wantInjection := `SELECT * FROM t WHERE name = 'x\'); DROP TABLE t; --'`
	if injectionSQL != wantInjection {
		t.Fatalf("BindParams(injection) = %q, want %q", injectionSQL, wantInjection)
	}
	if got, err := BindParams("SELECT 1"); err != nil || got != "SELECT 1" {
		t.Fatalf("BindParams(no args) = %q, %v", got, err)
	}
}

var errValuerFailed = errors.New("valuer failed")

func BindParamsError(query string, args ...interface{}) error {
	_, err := BindParams(query, args...)
	return err
}

type failingValuer struct{}

func (failingValuer) Value() (driver.Value, error) {
	return nil, errValuerFailed
}

func intPtr(v int) *int { return &v }

func TestBindParamsEnhancedTypes(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	strPtr := func(v string) *string { return &v }

	cases := []struct {
		name string
		arg  interface{}
		want string
	}{
		{name: "null string invalid", arg: sql.NullString{}, want: "NULL"},
		{name: "null string valid", arg: sql.NullString{String: "abc", Valid: true}, want: "'abc'"},
		{name: "null int64 invalid", arg: sql.NullInt64{}, want: "NULL"},
		{name: "null int64 valid", arg: sql.NullInt64{Int64: 7, Valid: true}, want: "7"},
		{name: "null float64 invalid", arg: sql.NullFloat64{}, want: "NULL"},
		{name: "null float64 valid", arg: sql.NullFloat64{Float64: 1.5, Valid: true}, want: "1.5"},
		{name: "null bool invalid", arg: sql.NullBool{}, want: "NULL"},
		{name: "null bool valid", arg: sql.NullBool{Bool: true, Valid: true}, want: "true"},
		{name: "null time invalid", arg: sql.NullTime{}, want: "NULL"},
		{name: "null time valid", arg: sql.NullTime{Time: now, Valid: true}, want: "'2026-01-02T03:04:05Z'"},
		{name: "pointer int", arg: intPtr(5), want: "5"},
		{name: "pointer string", arg: strPtr("p"), want: "'p'"},
		{name: "nil pointer int", arg: (*int)(nil), want: "NULL"},
		{name: "nil pointer string", arg: (*string)(nil), want: "NULL"},
		{name: "pointer to null string", arg: &sql.NullString{String: "z", Valid: true}, want: "'z'"},
		{name: "nil pointer to null string", arg: (*sql.NullString)(nil), want: "NULL"},
		{name: "double pointer int", arg: func() **int { p := intPtr(6); return &p }(), want: "6"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BindParams("SELECT ?", tc.arg)
			if err != nil {
				t.Fatalf("BindParams() error = %v", err)
			}
			want := "SELECT " + tc.want
			if got != want {
				t.Fatalf("BindParams() = %q, want %q", got, want)
			}
		})
	}

	valuerErr := BindParamsError("SELECT ?", failingValuer{})
	if !errors.Is(valuerErr, errValuerFailed) || !errors.Is(valuerErr, ErrUnsupportedParamType) || !strings.Contains(valuerErr.Error(), "parameter value") {
		t.Fatalf("BindParams(failing valuer) error = %v, want wrapped %v and ErrUnsupportedParamType", valuerErr, errValuerFailed)
	}

	nonFinite := []interface{}{
		math.NaN(), math.Inf(1), math.Inf(-1),
		float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1)),
	}
	for _, arg := range nonFinite {
		if _, err := BindParams("SELECT ?", arg); !errors.Is(err, ErrUnsupportedParamType) {
			t.Fatalf("BindParams(%v) error = %v, want ErrUnsupportedParamType", arg, err)
		}
	}

	tooLong := strings.Repeat("x", maxTaosSQLLength+1)
	if _, err := BindParams(tooLong); !errors.Is(err, ErrSQLTooLong) {
		t.Fatalf("BindParams(long sql) error = %v, want ErrSQLTooLong", err)
	}
	if _, err := BindParams("SELECT ?", strings.Repeat("x", maxTaosSQLLength)); !errors.Is(err, ErrSQLTooLong) {
		t.Fatalf("BindParams(long bound sql) error = %v, want ErrSQLTooLong", err)
	}
}

func TestBindParamsConsistencyWithDBUtil(t *testing.T) {
	sqls := []string{
		`SELECT \? FROM t WHERE a = ?`,
		`SELECT 'it\'s ?', 'a\\', 'x\?' FROM t WHERE a = ? AND b = \?`,
		"SELECT \"x?y\", `a?b`, ? /* ? */ -- ?\n FROM t WHERE c = ?",
		`SELECT ? \`,
		`SELECT 'unterminated\`,
		"SELECT ? -- no newline ?",
		"SELECT ? /* unclosed ?",
	}
	for _, sqlStr := range sqls {
		n := dbutil.CountPlaceholders(sqlStr, "tdengine")
		if got := countPlaceholders(sqlStr); got != n {
			t.Fatalf("countPlaceholders(%q) = %d, dbutil = %d", sqlStr, got, n)
		}
		args := make([]interface{}, n)
		for i := range args {
			args[i] = i + 1
		}
		if _, err := BindParams(sqlStr, args...); err != nil {
			t.Fatalf("BindParams(%q, %d args) error = %v", sqlStr, n, err)
		}
		if _, err := BindParams(sqlStr, append(append([]interface{}{}, args...), 99)...); !errors.Is(err, ErrParamCountMismatch) {
			t.Fatalf("BindParams(%q, %d args) error = %v, want ErrParamCountMismatch", sqlStr, n+1, err)
		}
	}
}

type namedInt int
type namedInt8 int8
type namedUint uint
type namedUint8 uint8
type namedFloat32 float32
type namedFloat64 float64
type namedBool bool
type namedString string
type namedBytes []byte
type namedUintptr uintptr

type namedValuer struct{ err error }

func (v namedValuer) Value() (driver.Value, error) { return nil, v.err }

func TestBindParamsReflectFallbackAndLimits(t *testing.T) {
	cases := []struct {
		name string
		arg  interface{}
		want string
	}{
		{name: "named int", arg: namedInt(-7), want: "-7"},
		{name: "named int8", arg: namedInt8(-8), want: "-8"},
		{name: "named uint", arg: namedUint(9), want: "9"},
		{name: "named uint8", arg: namedUint8(10), want: "10"},
		{name: "named float32", arg: namedFloat32(1.5), want: "1.5"},
		{name: "named float64", arg: namedFloat64(2.25), want: "2.25"},
		{name: "named bool", arg: namedBool(true), want: "true"},
		{name: "named string", arg: namedString("x'y"), want: `'x\'y'`},
		{name: "named bytes", arg: namedBytes("ab"), want: "'ab'"},
		{name: "sql raw bytes", arg: sql.RawBytes("raw"), want: "'raw'"},
		{name: "json number", arg: json.Number("123.5"), want: "'123.5'"},
		{name: "nil bytes", arg: []byte(nil), want: "NULL"},
		{name: "nil named bytes", arg: namedBytes(nil), want: "NULL"},
		{name: "nil sql raw bytes", arg: sql.RawBytes(nil), want: "NULL"},
		{name: "uint64 max int64", arg: uint64(math.MaxInt64), want: "9223372036854775807"},
		{name: "pointer named bytes", arg: func() *namedBytes { v := namedBytes("p"); return &v }(), want: "'p'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BindParams("SELECT ?", tc.arg)
			if err != nil {
				t.Fatalf("BindParams() error = %v", err)
			}
			want := "SELECT " + tc.want
			if got != want {
				t.Fatalf("BindParams() = %q, want %q", got, want)
			}
		})
	}

	// 命名浮点与有符号/无符号边界。
	nonFinite := []interface{}{
		namedFloat32(math.NaN()), namedFloat32(math.Inf(1)),
		namedFloat64(math.NaN()), namedFloat64(math.Inf(-1)),
	}
	for _, arg := range nonFinite {
		if _, err := BindParams("SELECT ?", arg); !errors.Is(err, ErrUnsupportedParamType) {
			t.Fatalf("BindParams(%v) error = %v, want ErrUnsupportedParamType", arg, err)
		}
	}
	overflowUint := []interface{}{
		uint64(math.MaxInt64) + 1,
		uint(math.MaxInt64) + 1,
	}
	if strconv.IntSize == 32 {
		overflowUint = overflowUint[:1]
	}
	for _, arg := range overflowUint {
		if _, err := BindParams("SELECT ?", arg); !errors.Is(err, ErrUnsupportedParamType) {
			t.Fatalf("BindParams(%v) error = %v, want ErrUnsupportedParamType", arg, err)
		}
	}
	for _, arg := range []interface{}{uintptr(1), namedUintptr(2), []int{1}, [1]byte{'a'}} {
		if _, err := BindParams("SELECT ?", arg); !errors.Is(err, ErrUnsupportedParamType) {
			t.Fatalf("BindParams(%T) error = %v, want ErrUnsupportedParamType", arg, err)
		}
	}
	if got, err := BindParams("SELECT ?", uint(math.MaxInt64)); err != nil || got != "SELECT 9223372036854775807" {
		t.Fatalf("BindParams(max uint) = %q, %v", got, err)
	}
	if got, err := BindParams("SELECT ?", namedValuer{err: errValuerFailed}); !errors.Is(err, ErrUnsupportedParamType) || !errors.Is(err, errValuerFailed) || got != "" {
		t.Fatalf("BindParams(named valuer) = %q, %v, want wrapped errors", got, err)
	}
}

func TestBindParamsEmptyBytesAndExactLimitBoundaries(t *testing.T) {
	emptyCases := []struct {
		name string
		arg  interface{}
	}{
		{name: "empty bytes", arg: []byte{}},
		{name: "empty raw bytes", arg: sql.RawBytes{}},
		{name: "empty named bytes", arg: namedBytes{}},
		{name: "empty named bytes slice", arg: namedBytes("")},
	}
	for _, tc := range emptyCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BindParams("SELECT ?", tc.arg)
			if err != nil {
				t.Fatalf("BindParams() error = %v", err)
			}
			if got != "SELECT ''" {
				t.Fatalf("BindParams() = %q, want %q", got, "SELECT ''")
			}
		})
	}

	// 原始 SQL 长度恰好达到上限允许，+1 拒绝。
	exactQuery := "SELECT 1" + strings.Repeat(" ", maxTaosSQLLength-len("SELECT 1"))
	if len(exactQuery) != maxTaosSQLLength {
		t.Fatalf("exact query len = %d, want %d", len(exactQuery), maxTaosSQLLength)
	}
	if got, err := BindParams(exactQuery); err != nil || got != exactQuery {
		t.Fatalf("BindParams(exact query len) error = %v, len = %d", err, len(got))
	}
	if _, err := BindParams(exactQuery + " "); !errors.Is(err, ErrSQLTooLong) {
		t.Fatalf("BindParams(max+1 query) error = %v, want ErrSQLTooLong", err)
	}

	// 绑定后结果长度恰好达到上限允许，+1 拒绝。
	// "SELECT ?" 前缀长度 7，加上单引号包裹的字符串长度为 7+len(s)+2。
	exactArg := strings.Repeat("x", maxTaosSQLLength-9)
	bound, err := BindParams("SELECT ?", exactArg)
	if err != nil {
		t.Fatalf("BindParams(exact bound len) error = %v", err)
	}
	if len(bound) != maxTaosSQLLength {
		t.Fatalf("bound len = %d, want %d", len(bound), maxTaosSQLLength)
	}
	if _, err := BindParams("SELECT ?", exactArg+"x"); !errors.Is(err, ErrSQLTooLong) {
		t.Fatalf("BindParams(bound max+1) error = %v, want ErrSQLTooLong", err)
	}
}
