package sqlcontract

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestSentinelsAndAliases(t *testing.T) {
	if ErrPlaceholderMismatch != dberr.ErrPlaceholderMismatch {
		t.Fatal("ErrPlaceholderMismatch should be identical to dberr.ErrPlaceholderMismatch")
	}
	if ErrParamCountMismatch != ErrPlaceholderMismatch {
		t.Fatal("ErrParamCountMismatch and ErrPlaceholderMismatch should be the same error value")
	}
	if !errors.Is(ErrParamCountMismatch, dberr.ErrPlaceholderMismatch) {
		t.Fatal("errors.Is(ErrParamCountMismatch, dberr.ErrPlaceholderMismatch) = false")
	}
	aliases := []struct {
		name string
		got  error
		want error
	}{
		{name: "mixed", got: ErrMixedPlaceholders, want: dberr.ErrMixedPlaceholders},
		{name: "invalid count", got: ErrInvalidCount, want: dberr.ErrInvalidCount},
		{name: "invalid count result", got: ErrInvalidCountResult, want: dberr.ErrInvalidCountResult},
		{name: "empty dsn", got: ErrEmptyDSN, want: dberr.ErrEmptyDSN},
		{name: "invalid dsn", got: ErrInvalidDSN, want: dberr.ErrInvalidDSN},
		{name: "unsupported pagination", got: ErrUnsupportedPagination, want: dberr.ErrUnsupportedPagination},
	}
	for _, tc := range aliases {
		if tc.got != tc.want || !errors.Is(tc.got, tc.want) {
			t.Fatalf("%s sentinel is not identical to dberr sentinel", tc.name)
		}
	}
	for _, err := range []error{
		ErrInvalidCount, ErrInvalidCountResult, ErrEmptyDSN, ErrInvalidDSN,
		ErrPageOffsetOverflow, ErrPlaceholderMismatch, ErrMixedPlaceholders,
		ErrUnsupportedPagination,
	} {
		if err == nil || !strings.HasPrefix(err.Error(), "dbpls: ") {
			t.Fatalf("sentinel error %v should be non-nil with dbpls prefix", err)
		}
	}
}

func TestValidatePage(t *testing.T) {
	cases := []struct {
		name        string
		pageSize    int
		pageCurrent int
		want        error
	}{
		{name: "valid", pageSize: 1, pageCurrent: 1, want: nil},
		{name: "zero size", pageSize: 0, pageCurrent: 1, want: dberr.ErrInvalidPageSize},
		{name: "negative size", pageSize: -1, pageCurrent: 1, want: dberr.ErrInvalidPageSize},
		{name: "zero current", pageSize: 1, pageCurrent: 0, want: dberr.ErrInvalidPageCurrent},
		{name: "negative current", pageSize: 1, pageCurrent: -2, want: dberr.ErrInvalidPageCurrent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePage(tc.pageSize, tc.pageCurrent)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ValidatePage(%d,%d) = %v, want %v", tc.pageSize, tc.pageCurrent, err, tc.want)
			}
		})
	}
}

func TestComputePage(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	cases := []struct {
		name            string
		count           int
		pageSize        int
		pageCurrent     int
		wantPageCount   int
		wantStartNo     int64
		wantErr         error
		wantErrContains string
	}{
		{name: "empty", count: 0, pageSize: 10, pageCurrent: 1, wantPageCount: 0, wantStartNo: 0},
		{name: "partial first page", count: 1, pageSize: 10, pageCurrent: 1, wantPageCount: 1, wantStartNo: 0},
		{name: "exact multiple", count: 10, pageSize: 10, pageCurrent: 2, wantPageCount: 1, wantStartNo: 10},
		{name: "remainder", count: 11, pageSize: 10, pageCurrent: 3, wantPageCount: 2, wantStartNo: 20},
		{name: "max count safe page count", count: maxInt, pageSize: 2, pageCurrent: 1, wantPageCount: maxInt/2 + 1, wantStartNo: 0},
		{name: "max current page size one", count: 0, pageSize: 1, pageCurrent: maxInt, wantPageCount: 0, wantStartNo: int64(maxInt - 1)},
		{name: "invalid size", count: 0, pageSize: 0, pageCurrent: 1, wantErr: dberr.ErrInvalidPageSize},
		{name: "invalid current", count: 0, pageSize: 1, pageCurrent: 0, wantErr: dberr.ErrInvalidPageCurrent},
		{name: "negative count", count: -3, pageSize: 2, pageCurrent: 1, wantErr: ErrInvalidCount, wantErrContains: "got -3"},
		{name: "offset overflow", count: 0, pageSize: 2, pageCurrent: maxInt, wantErr: ErrPageOffsetOverflow, wantErrContains: "pageCurrent="},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPageCount, gotStartNo, err := ComputePage(tc.count, tc.pageSize, tc.pageCurrent)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ComputePage() error = %v, want %v", err, tc.wantErr)
				}
				if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("ComputePage() error = %q, want contains %q", err, tc.wantErrContains)
				}
				if gotPageCount != 0 || gotStartNo != 0 {
					t.Fatalf("ComputePage() on error = (%d,%d), want (0,0)", gotPageCount, gotStartNo)
				}
				return
			}
			if err != nil {
				t.Fatalf("ComputePage() error = %v", err)
			}
			if gotPageCount != tc.wantPageCount || gotStartNo != tc.wantStartNo {
				t.Fatalf("ComputePage() = (%d,%d), want (%d,%d)", gotPageCount, gotStartNo, tc.wantPageCount, tc.wantStartNo)
			}
		})
	}
}

func TestCheckUnsupportedPageClauses(t *testing.T) {
	hits := []struct {
		name       string
		sql        string
		dialect    string
		extras     []string
		wantClause string
	}{
		{name: "limit", sql: "SELECT * FROM t LIMIT 1", wantClause: "LIMIT"},
		{name: "offset", sql: "SELECT * FROM t OFFSET 5", wantClause: "OFFSET"},
		{name: "fetch", sql: "SELECT * FROM t FETCH FIRST 1 ROWS ONLY", wantClause: "FETCH"},
		{name: "top", sql: "SELECT TOP 10 * FROM t", dialect: "sqlserver", wantClause: "TOP"},
		{name: "slimit", sql: "SELECT * FROM t SLIMIT 1", wantClause: "SLIMIT"},
		{name: "soffset", sql: "SELECT * FROM t SOFFSET 1", wantClause: "SOFFSET"},
		{name: "union", sql: "SELECT * FROM a UNION SELECT * FROM b", extras: []string{"UNION"}, wantClause: "UNION"},
		{name: "partition by", sql: "SELECT * FROM t PARTITION BY id", extras: []string{"UNION", "PARTITION BY"}, wantClause: "PARTITION BY"},
		{name: "partition by comments", sql: "SELECT * FROM t PARTITION /* c */ -- line\n BY id", extras: []string{"PARTITION BY"}, wantClause: "PARTITION BY"},
		{name: "lowercase extra", sql: "select 1 union select 2", extras: []string{" union "}, wantClause: "UNION"},
		{name: "for update", sql: "SELECT * FROM t FOR UPDATE", wantClause: "FOR UPDATE"},
		{name: "for share", sql: "SELECT * FROM t FOR SHARE", wantClause: "FOR SHARE"},
		{name: "lock in share mode", sql: "SELECT * FROM t LOCK IN SHARE MODE", dialect: "mysql", wantClause: "LOCK IN SHARE MODE"},
		{name: "sqlserver option", sql: "SELECT * FROM t OPTION (RECOMPILE)", dialect: "sqlserver", wantClause: "OPTION"},
		{name: "extra limit contextual hit", sql: "SELECT * FROM t LIMIT 1", extras: []string{"LIMIT"}, wantClause: "LIMIT"},
	}
	for _, tc := range hits {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckUnsupportedPageClauses(tc.sql, tc.dialect, tc.extras...)
			if !errors.Is(err, dberr.ErrUnsupportedPagination) {
				t.Fatalf("CheckUnsupportedPageClauses() error = %v, want ErrUnsupportedPagination", err)
			}
			if !strings.Contains(err.Error(), tc.wantClause) {
				t.Fatalf("CheckUnsupportedPageClauses() error = %q, want clause %q", err, tc.wantClause)
			}
		})
	}

	allowed := []struct {
		name    string
		sql     string
		dialect string
		extras  []string
	}{
		{name: "plain", sql: "SELECT * FROM t"},
		{name: "nested limit", sql: "SELECT * FROM (SELECT * FROM t LIMIT 1) x"},
		{name: "quoted keyword", sql: "SELECT 'LIMIT' FROM t"},
		{name: "commented keyword", sql: "SELECT 1 -- LIMIT\n"},
		{name: "nested union", sql: "SELECT * FROM (SELECT 1 UNION SELECT 2) x", extras: []string{"UNION"}},
		{name: "empty extras", sql: "SELECT 1", extras: []string{"", "   "}},
		{name: "qualified offset identifier", sql: "SELECT t.offset FROM t", extras: []string{"LIMIT", "OFFSET"}},
		{name: "alias limit identifier", sql: "SELECT id AS limit FROM t", extras: []string{"LIMIT"}},
		{name: "select top identifier", sql: "SELECT top FROM t", dialect: "sqlserver", extras: []string{"TOP"}},
		{name: "select fetch identifier", sql: "SELECT fetch FROM t", extras: []string{"FETCH"}},
		{name: "cte top identifier", sql: "WITH top AS (SELECT 1) SELECT * FROM top", dialect: "sqlserver"},
		{name: "qualified table top identifier", sql: "SELECT * FROM root.sg.top", dialect: "sqlserver"},
		{name: "where offset expression", sql: "SELECT * FROM t WHERE offset = 1", extras: []string{"OFFSET"}},
		{name: "option as identifier", sql: "SELECT option FROM t"},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckUnsupportedPageClauses(tc.sql, tc.dialect, tc.extras...); err != nil {
				t.Fatalf("CheckUnsupportedPageClauses() error = %v, want nil", err)
			}
		})
	}
}

func TestNormalizeSQLContract(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		dialect string
		extras  []string
		want    string
		wantErr error
	}{
		{name: "empty", sql: "", wantErr: dberr.ErrEmptySQL},
		{name: "only semicolon and comment", sql: "  ; -- tail", wantErr: dberr.ErrEmptySQL},
		{name: "trim semicolon", sql: " SELECT 1; ", want: "SELECT 1"},
		{name: "strip trailing comment", sql: "SELECT 1 -- tail", want: "SELECT 1"},
		{name: "mysql hash comment", sql: "SELECT 1 # tail", dialect: "mysql", want: "SELECT 1"},
		{name: "limit allowed for ordinary sql", sql: "SELECT * FROM t LIMIT 1", want: "SELECT * FROM t LIMIT 1"},
		{name: "top allowed for ordinary sql", sql: "SELECT TOP 10 * FROM t", dialect: "sqlserver", want: "SELECT TOP 10 * FROM t"},
		{name: "lock allowed for ordinary sql", sql: "SELECT * FROM t FOR UPDATE", want: "SELECT * FROM t FOR UPDATE"},
		{name: "extra clauses ignored", sql: "SELECT 1 UNION SELECT 2", extras: []string{"UNION"}, want: "SELECT 1 UNION SELECT 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeSQL(tc.sql, tc.dialect, tc.extras...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NormalizeSQL() error = %v, want %v", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Fatalf("NormalizeSQL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNormalizePageSQL(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		dialect string
		extras  []string
		want    string
		wantErr error
	}{
		{name: "plain", sql: " SELECT * FROM t; ", want: "SELECT * FROM t"},
		{name: "empty", sql: " ; ", wantErr: dberr.ErrEmptySQL},
		{name: "limit rejected", sql: "SELECT * FROM t LIMIT 1", wantErr: dberr.ErrUnsupportedPagination},
		{name: "top rejected", sql: "SELECT TOP 1 id FROM t", dialect: "sqlserver", wantErr: dberr.ErrUnsupportedPagination},
		{name: "lock rejected", sql: "SELECT * FROM t FOR UPDATE", wantErr: dberr.ErrUnsupportedPagination},
		{name: "option rejected", sql: "SELECT * FROM t OPTION (RECOMPILE)", dialect: "sqlserver", wantErr: dberr.ErrUnsupportedPagination},
		{name: "extra rejected", sql: "SELECT 1 UNION SELECT 2", extras: []string{"UNION"}, wantErr: dberr.ErrUnsupportedPagination},
		{name: "identifier allowed", sql: "SELECT t.offset FROM t", extras: []string{"OFFSET"}, want: "SELECT t.offset FROM t"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizePageSQL(tc.sql, tc.dialect, tc.extras...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NormalizePageSQL() error = %v, want %v", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Fatalf("NormalizePageSQL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidatePlaceholders(t *testing.T) {
	cases := []struct {
		name         string
		sql          string
		dialect      string
		args         []any
		wantErr      bool
		wantContains []string
	}{
		{name: "question marks match", sql: "SELECT * FROM t WHERE a = ? AND b = ?", args: []any{1, 2}},
		{name: "none match", sql: "SELECT * FROM t", args: nil},
		{name: "quoted question ignored", sql: "SELECT '?' FROM t WHERE a = ?", args: []any{1}},
		{name: "too few", sql: "SELECT * FROM t WHERE a = ? AND b = ?", args: []any{1}, wantErr: true, wantContains: []string{"2 placeholders", "got 1 args"}},
		{name: "too many", sql: "SELECT * FROM t WHERE a = ?", args: nil, wantErr: true, wantContains: []string{"1 placeholders", "got 0 args"}},
		{name: "extra arg", sql: "SELECT * FROM t", args: []any{1}, wantErr: true, wantContains: []string{"0 placeholders", "got 1 args"}},
		{name: "postgres native", sql: "SELECT * FROM t WHERE a = $1", dialect: "postgres", args: []any{1}},
		{name: "sqlserver native", sql: "SELECT * FROM t WHERE a = @p1", dialect: "sqlserver", args: []any{1}},
		{name: "postgres mixed", sql: "SELECT * FROM t WHERE a = $1 AND b = ?", dialect: "postgres", args: []any{1, 2}, wantErr: true, wantContains: []string{"2 placeholders", "got 2 args"}},
		{name: "postgres jsonb protected", sql: "SELECT data ? 'k' FROM t WHERE id = ?", dialect: "postgres", args: []any{1}},
		{name: "postgres jsonb contains protected", sql: "SELECT data ?| ARRAY['a'] FROM t WHERE id = ?", dialect: "postgres", args: []any{1}},
		{name: "postgres jsonb only mismatch", sql: "SELECT data ? 'k' FROM t WHERE id = ?", dialect: "postgres", args: nil, wantErr: true, wantContains: []string{"1 placeholders", "got 0 args"}},
		{name: "tdengine escaped question", sql: `SELECT \? FROM t WHERE id = ?`, dialect: "tdengine", args: []any{1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePlaceholders(tc.sql, tc.dialect, tc.args...)
			if tc.wantErr {
				if !errors.Is(err, ErrPlaceholderMismatch) {
					t.Fatalf("ValidatePlaceholders() error = %v, want ErrPlaceholderMismatch", err)
				}
				if !errors.Is(err, dberr.ErrParamCountMismatch) {
					t.Fatalf("ValidatePlaceholders() error = %v, want errors.Is ErrParamCountMismatch", err)
				}
				if tc.name == "postgres mixed" {
					if !errors.Is(err, dberr.ErrMixedPlaceholders) || !errors.Is(err, dbutil.ErrMixedPlaceholders) {
						t.Fatalf("ValidatePlaceholders() error = %v, want underlying ErrMixedPlaceholders chain", err)
					}
				}
				for _, sub := range tc.wantContains {
					if !strings.Contains(err.Error(), sub) {
						t.Fatalf("ValidatePlaceholders() error = %q, want contains %q", err, sub)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidatePlaceholders() error = %v", err)
			}
		})
	}
	if err := ValidatePlaceholders("SELECT $1, ?", "postgres", 1, 2); !errors.Is(err, dberr.ErrMixedPlaceholders) || !errors.Is(err, dberr.ErrPlaceholderMismatch) {
		t.Fatalf("ValidatePlaceholders(mixed) error = %v, want both mixed and placeholder mismatch chains", err)
	}

	if err := ValidateSQLArgs("SELECT * FROM t WHERE a = ?", "", 1); err != nil {
		t.Fatalf("ValidateSQLArgs() error = %v", err)
	}
	if err := ValidateSQLArgs("SELECT * FROM t WHERE a = ?", ""); !errors.Is(err, ErrPlaceholderMismatch) {
		t.Fatalf("ValidateSQLArgs() error = %v, want ErrPlaceholderMismatch", err)
	}
}

func TestBuildCountQueryArgs(t *testing.T) {
	t.Run("success basic", func(t *testing.T) {
		sqlStr, args, err := BuildCountQueryArgs("SELECT * FROM t WHERE a = ?;", "", 7)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		wantSQL := "SELECT COUNT(*) FROM (SELECT * FROM t WHERE a = ?\n) x"
		if sqlStr != wantSQL {
			t.Fatalf("BuildCountQueryArgs() sql = %q, want %q", sqlStr, wantSQL)
		}
		if len(args) != 1 || args[0] != 7 {
			t.Fatalf("BuildCountQueryArgs() args = %#v, want [7]", args)
		}
	})

	t.Run("no placeholders nil args", func(t *testing.T) {
		sqlStr, args, err := BuildCountQueryArgs("SELECT * FROM t; -- tail", "", nil...)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		wantSQL := "SELECT COUNT(*) FROM (SELECT * FROM t\n) x"
		if sqlStr != wantSQL {
			t.Fatalf("BuildCountQueryArgs() sql = %q, want %q", sqlStr, wantSQL)
		}
		if args != nil {
			t.Fatalf("BuildCountQueryArgs() args = %#v, want nil", args)
		}
	})

	t.Run("order by trailing placeholder arg", func(t *testing.T) {
		sqlStr, args, err := BuildCountQueryArgs(
			`SELECT id FROM t WHERE a = ? ORDER BY CASE WHEN b = ? THEN 0 ELSE 1 END`, "", 1, 2)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		wantSQL := "SELECT COUNT(*) FROM (SELECT id FROM t WHERE a = ?\n) x"
		if sqlStr != wantSQL {
			t.Fatalf("BuildCountQueryArgs() sql = %q, want %q", sqlStr, wantSQL)
		}
		if len(args) != 1 || args[0] != 1 {
			t.Fatalf("BuildCountQueryArgs() args = %#v, want [1]", args)
		}
	})

	t.Run("order by extra arg without placeholder", func(t *testing.T) {
		sqlStr, args, err := BuildCountQueryArgs(`SELECT id FROM t WHERE a = ? ORDER BY id`, "", 1, 2)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		wantSQL := "SELECT COUNT(*) FROM (SELECT id FROM t WHERE a = ?\n) x"
		if sqlStr != wantSQL {
			t.Fatalf("BuildCountQueryArgs() sql = %q, want %q", sqlStr, wantSQL)
		}
		if len(args) != 1 || args[0] != 1 {
			t.Fatalf("BuildCountQueryArgs() args = %#v, want [1]", args)
		}
	})

	t.Run("order by only placeholders in order by", func(t *testing.T) {
		sqlStr, args, err := BuildCountQueryArgs(
			`SELECT id FROM t ORDER BY CASE WHEN b = ? THEN 0 ELSE 1 END`, "", 5)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		wantSQL := "SELECT COUNT(*) FROM (SELECT id FROM t\n) x"
		if sqlStr != wantSQL {
			t.Fatalf("BuildCountQueryArgs() sql = %q, want %q", sqlStr, wantSQL)
		}
		if args != nil {
			t.Fatalf("BuildCountQueryArgs() args = %#v, want nil", args)
		}
	})

	t.Run("copy count args", func(t *testing.T) {
		orig := []any{1}
		_, countArgs, err := BuildCountQueryArgs("SELECT * FROM t WHERE a = ?", "", orig...)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		countArgs[0] = 99
		if orig[0] != 1 {
			t.Fatalf("BuildCountQueryArgs() countArgs aliases input args: %#v", orig)
		}
	})

	t.Run("postgres native placeholder", func(t *testing.T) {
		sqlStr, args, err := BuildCountQueryArgs("SELECT * FROM t WHERE a = $1 ORDER BY id", "postgres", 7)
		if err != nil {
			t.Fatalf("BuildCountQueryArgs() error = %v", err)
		}
		wantSQL := "SELECT COUNT(*) FROM (SELECT * FROM t WHERE a = $1\n) x"
		if sqlStr != wantSQL {
			t.Fatalf("BuildCountQueryArgs() sql = %q, want %q", sqlStr, wantSQL)
		}
		if len(args) != 1 || args[0] != 7 {
			t.Fatalf("BuildCountQueryArgs() args = %#v, want [7]", args)
		}
	})

	errCases := []struct {
		name      string
		sql       string
		dialect   string
		args      []any
		wantErr   error
		wantParts []string
	}{
		{name: "missing arg", sql: "SELECT * FROM t WHERE a = ? ORDER BY id", wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: count query:", "1 placeholders", "got 0 args"}},
		{name: "extra arg without order by", sql: "SELECT * FROM t WHERE a = ?", args: []any{1, 2}, wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: count query:", "1 placeholders", "got 2 args"}},
		{name: "extra arg no placeholders", sql: "SELECT * FROM t", args: []any{1}, wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: count query:", "0 placeholders", "got 1 args"}},
		{name: "unsupported clause", sql: "SELECT * FROM t LIMIT 1", wantErr: dberr.ErrUnsupportedPagination},
		{name: "unsupported lock clause", sql: "SELECT * FROM t FOR UPDATE", wantErr: dberr.ErrUnsupportedPagination},
		{name: "empty sql", sql: " ; ", wantErr: dberr.ErrEmptySQL},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			sqlStr, args, err := BuildCountQueryArgs(tc.sql, tc.dialect, tc.args...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("BuildCountQueryArgs() error = %v, want %v", err, tc.wantErr)
			}
			if sqlStr != "" || args != nil {
				t.Fatalf("BuildCountQueryArgs() on error = (%q,%#v), want empty", sqlStr, args)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("BuildCountQueryArgs() error = %q, want contains %q", err, part)
				}
			}
		})
	}
}

func TestBuildPageQueryParts(t *testing.T) {
	cases := []struct {
		name        string
		sql         string
		dialect     string
		pageSize    int
		pageCurrent int
		args        []any
		wantSQL     string
		wantArgs    []any
		wantStartNo int64
	}{
		{
			name: "generic with where", sql: "SELECT * FROM t WHERE a = ?;", dialect: "",
			pageSize: 2, pageCurrent: 2, args: []any{5},
			wantSQL:  "SELECT * FROM t WHERE a = ?\nLIMIT ? OFFSET ?",
			wantArgs: []any{5, 2, int64(2)}, wantStartNo: 2,
		},
		{
			name: "generic no args", sql: "SELECT * FROM t", dialect: "",
			pageSize: 3, pageCurrent: 2,
			wantSQL:  "SELECT * FROM t\nLIMIT ? OFFSET ?",
			wantArgs: []any{3, int64(3)}, wantStartNo: 3,
		},
		{
			name: "sqlserver with order by", sql: "SELECT id FROM t WHERE a = ? ORDER BY id", dialect: "sqlserver",
			pageSize: 2, pageCurrent: 3, args: []any{9},
			wantSQL:  "SELECT id FROM t WHERE a = ? ORDER BY id\nOFFSET ? ROWS FETCH NEXT ? ROWS ONLY",
			wantArgs: []any{9, int64(4), 2}, wantStartNo: 4,
		},
		{
			name: "sqlserver without order by", sql: "SELECT id FROM t WHERE a = ?", dialect: "mssql",
			pageSize: 2, pageCurrent: 3, args: []any{9},
			wantSQL:  "SELECT id FROM t WHERE a = ?\nORDER BY (SELECT NULL) OFFSET ? ROWS FETCH NEXT ? ROWS ONLY",
			wantArgs: []any{9, int64(4), 2}, wantStartNo: 4,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotSQL, gotArgs, gotStartNo, err := BuildPageQueryParts(tc.sql, tc.dialect, tc.pageSize, tc.pageCurrent, tc.args...)
			if err != nil {
				t.Fatalf("BuildPageQueryParts() error = %v", err)
			}
			if gotSQL != tc.wantSQL {
				t.Fatalf("BuildPageQueryParts() sql = %q, want %q", gotSQL, tc.wantSQL)
			}
			if gotStartNo != tc.wantStartNo {
				t.Fatalf("BuildPageQueryParts() startNo = %d, want %d", gotStartNo, tc.wantStartNo)
			}
			if len(gotArgs) != len(tc.wantArgs) {
				t.Fatalf("BuildPageQueryParts() args = %#v, want %#v", gotArgs, tc.wantArgs)
			}
			for i := range tc.wantArgs {
				if gotArgs[i] != tc.wantArgs[i] {
					t.Fatalf("BuildPageQueryParts() args = %#v, want %#v", gotArgs, tc.wantArgs)
				}
			}
		})
	}

	maxInt := int(^uint(0) >> 1)
	errCases := []struct {
		name        string
		sql         string
		dialect     string
		pageSize    int
		pageCurrent int
		args        []any
		wantErr     error
		wantParts   []string
	}{
		{name: "invalid size", sql: "SELECT 1", pageSize: 0, pageCurrent: 1, wantErr: dberr.ErrInvalidPageSize},
		{name: "invalid current", sql: "SELECT 1", pageSize: 1, pageCurrent: 0, wantErr: dberr.ErrInvalidPageCurrent},
		{name: "offset overflow", sql: "SELECT 1", pageSize: 2, pageCurrent: maxInt, wantErr: ErrPageOffsetOverflow},
		{name: "empty sql", sql: " ; ", pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrEmptySQL},
		{name: "unsupported clause", sql: "SELECT 1 LIMIT 1", pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrUnsupportedPagination},
		{name: "unsupported lock clause", sql: "SELECT 1 FOR SHARE", pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrUnsupportedPagination},
		{name: "data too few", sql: "SELECT * FROM t WHERE a = ?", pageSize: 2, pageCurrent: 1, args: nil, wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: data query:", "3 placeholders", "got 2 args"}},
		{name: "data too many", sql: "SELECT * FROM t", pageSize: 2, pageCurrent: 1, args: []any{1}, wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: data query:", "2 placeholders", "got 3 args"}},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			gotSQL, gotArgs, gotStartNo, err := BuildPageQueryParts(tc.sql, tc.dialect, tc.pageSize, tc.pageCurrent, tc.args...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("BuildPageQueryParts() error = %v, want %v", err, tc.wantErr)
			}
			if gotSQL != "" || gotArgs != nil || gotStartNo != 0 {
				t.Fatalf("BuildPageQueryParts() on error = (%q,%#v,%d), want zero values", gotSQL, gotArgs, gotStartNo)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("BuildPageQueryParts() error = %q, want contains %q", err, part)
				}
			}
		})
	}
}

func TestBuildCountAndPageQueries(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		sqlStr, dialect := "SELECT id FROM t WHERE a = ? ORDER BY CASE WHEN b = ? THEN 0 ELSE 1 END", ""
		countSQL, countArgs, dataSQL, dataArgs, startNo, err := BuildCountAndPageQueries(sqlStr, dialect, 3, 2, 10, 20)
		if err != nil {
			t.Fatalf("BuildCountAndPageQueries() error = %v", err)
		}
		if countSQL != "SELECT COUNT(*) FROM (SELECT id FROM t WHERE a = ?\n) x" {
			t.Fatalf("BuildCountAndPageQueries() countSQL = %q", countSQL)
		}
		if len(countArgs) != 1 || countArgs[0] != 10 {
			t.Fatalf("BuildCountAndPageQueries() countArgs = %#v, want [10]", countArgs)
		}
		if dataSQL != "SELECT id FROM t WHERE a = ? ORDER BY CASE WHEN b = ? THEN 0 ELSE 1 END\nLIMIT ? OFFSET ?" {
			t.Fatalf("BuildCountAndPageQueries() dataSQL = %q", dataSQL)
		}
		wantDataArgs := []any{10, 20, 3, int64(3)}
		if len(dataArgs) != len(wantDataArgs) {
			t.Fatalf("BuildCountAndPageQueries() dataArgs = %#v, want %#v", dataArgs, wantDataArgs)
		}
		for i := range wantDataArgs {
			if dataArgs[i] != wantDataArgs[i] {
				t.Fatalf("BuildCountAndPageQueries() dataArgs = %#v, want %#v", dataArgs, wantDataArgs)
			}
		}
		if startNo != 3 {
			t.Fatalf("BuildCountAndPageQueries() startNo = %d, want 3", startNo)
		}
	})

	maxInt := int(^uint(0) >> 1)
	errCases := []struct {
		name        string
		sql         string
		pageSize    int
		pageCurrent int
		args        []any
		wantErr     error
		wantParts   []string
	}{
		{name: "invalid size", sql: "SELECT 1", pageSize: 0, pageCurrent: 1, wantErr: dberr.ErrInvalidPageSize},
		{name: "invalid current", sql: "SELECT 1", pageSize: 1, pageCurrent: 0, wantErr: dberr.ErrInvalidPageCurrent},
		{name: "empty sql", sql: " ; ", pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrEmptySQL},
		{name: "unsupported clause", sql: "SELECT 1 LIMIT 1", pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrUnsupportedPagination},
		{name: "unsupported lock clause", sql: "SELECT 1 LOCK IN SHARE MODE", pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrUnsupportedPagination},
		{name: "overflow", sql: "SELECT 1", pageSize: 2, pageCurrent: maxInt, wantErr: ErrPageOffsetOverflow},
		{name: "count mismatch", sql: "SELECT * FROM t WHERE a = ?", pageSize: 1, pageCurrent: 1, wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: count query:"}},
		{name: "data mismatch", sql: "SELECT * FROM t WHERE a = ? ORDER BY id", pageSize: 1, pageCurrent: 1, args: []any{1, 2}, wantErr: ErrPlaceholderMismatch, wantParts: []string{"dbpls: data query:"}},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			countSQL, countArgs, dataSQL, dataArgs, startNo, err := BuildCountAndPageQueries(tc.sql, "", tc.pageSize, tc.pageCurrent, tc.args...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("BuildCountAndPageQueries() error = %v, want %v", err, tc.wantErr)
			}
			if countSQL != "" || countArgs != nil || dataSQL != "" || dataArgs != nil || startNo != 0 {
				t.Fatalf("BuildCountAndPageQueries() on error = (%q,%#v,%q,%#v,%d), want zero values", countSQL, countArgs, dataSQL, dataArgs, startNo)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("BuildCountAndPageQueries() error = %q, want contains %q", err, part)
				}
			}
		})
	}
}

func TestBuildCountAndPage(t *testing.T) {
	countSQL, countArgs, dataSQL, dataArgs, pageCount, startNo, err := BuildCountAndPage(
		"SELECT id FROM t WHERE a = ? ORDER BY id", "", 5, 2, 2, 18)
	if err != nil {
		t.Fatalf("BuildCountAndPage() error = %v", err)
	}
	if countSQL != "SELECT COUNT(*) FROM (SELECT id FROM t WHERE a = ?\n) x" {
		t.Fatalf("BuildCountAndPage() countSQL = %q", countSQL)
	}
	if len(countArgs) != 1 || countArgs[0] != 18 {
		t.Fatalf("BuildCountAndPage() countArgs = %#v, want [18]", countArgs)
	}
	if dataSQL != "SELECT id FROM t WHERE a = ? ORDER BY id\nLIMIT ? OFFSET ?" {
		t.Fatalf("BuildCountAndPage() dataSQL = %q", dataSQL)
	}
	wantDataArgs := []any{18, 2, int64(2)}
	if len(dataArgs) != len(wantDataArgs) {
		t.Fatalf("BuildCountAndPage() dataArgs = %#v, want %#v", dataArgs, wantDataArgs)
	}
	for i := range wantDataArgs {
		if dataArgs[i] != wantDataArgs[i] {
			t.Fatalf("BuildCountAndPage() dataArgs = %#v, want %#v", dataArgs, wantDataArgs)
		}
	}
	if pageCount != 3 || startNo != 2 {
		t.Fatalf("BuildCountAndPage() page = (%d,%d), want (3,2)", pageCount, startNo)
	}

	t.Run("zero count", func(t *testing.T) {
		_, _, _, _, gotPageCount, gotStartNo, err := BuildCountAndPage("SELECT id FROM t", "", 0, 2, 1)
		if err != nil {
			t.Fatalf("BuildCountAndPage() error = %v", err)
		}
		if gotPageCount != 0 || gotStartNo != 0 {
			t.Fatalf("BuildCountAndPage() page = (%d,%d), want (0,0)", gotPageCount, gotStartNo)
		}
	})

	maxInt := int(^uint(0) >> 1)
	errCases := []struct {
		name        string
		sql         string
		count       int
		pageSize    int
		pageCurrent int
		args        []any
		wantErr     error
	}{
		{name: "negative count", sql: "SELECT 1", count: -1, pageSize: 1, pageCurrent: 1, wantErr: ErrInvalidCount},
		{name: "invalid size", sql: "SELECT 1", count: 0, pageSize: 0, pageCurrent: 1, wantErr: dberr.ErrInvalidPageSize},
		{name: "invalid current", sql: "SELECT 1", count: 0, pageSize: 1, pageCurrent: 0, wantErr: dberr.ErrInvalidPageCurrent},
		{name: "overflow", sql: "SELECT 1", count: 0, pageSize: 2, pageCurrent: maxInt, wantErr: ErrPageOffsetOverflow},
		{name: "empty sql", sql: " ; ", count: 5, pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrEmptySQL},
		{name: "unsupported clause", sql: "SELECT 1 LIMIT 1", count: 5, pageSize: 1, pageCurrent: 1, wantErr: dberr.ErrUnsupportedPagination},
		{name: "count mismatch", sql: "SELECT * FROM t WHERE a = ?", count: 5, pageSize: 1, pageCurrent: 1, wantErr: ErrPlaceholderMismatch},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			countSQL, countArgs, dataSQL, dataArgs, pageCount, startNo, err := BuildCountAndPage(
				tc.sql, "", tc.count, tc.pageSize, tc.pageCurrent, tc.args...)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("BuildCountAndPage() error = %v, want %v", err, tc.wantErr)
			}
			if countSQL != "" || countArgs != nil || dataSQL != "" || dataArgs != nil || pageCount != 0 || startNo != 0 {
				t.Fatalf("BuildCountAndPage() on error = (%q,%#v,%q,%#v,%d,%d), want zero values",
					countSQL, countArgs, dataSQL, dataArgs, pageCount, startNo)
			}
		})
	}
}

func TestPoolConfig(t *testing.T) {
	validCases := []PoolConfig{
		{},
		{MaxIdleConns: 1, MaxOpenConns: 2, MaxLifetimeS: 3, ConnMaxIdleTimeS: 4},
	}
	for _, cfg := range validCases {
		if err := ValidatePoolConfig(cfg); err != nil {
			t.Fatalf("ValidatePoolConfig(%+v) error = %v", cfg, err)
		}
	}
	overflowSeconds := int(math.MaxInt64/int64(time.Second)) + 1
	invalidCases := []PoolConfig{
		{MaxIdleConns: -1},
		{MaxOpenConns: -1},
		{MaxLifetimeS: -1},
		{ConnMaxIdleTimeS: -1},
		{MaxLifetimeS: overflowSeconds},
		{ConnMaxIdleTimeS: overflowSeconds},
	}
	for _, cfg := range invalidCases {
		err := ValidatePoolConfig(cfg)
		if !errors.Is(err, dberr.ErrInvalidPoolConfig) {
			t.Fatalf("ValidatePoolConfig(%+v) error = %v, want ErrInvalidPoolConfig", cfg, err)
		}
	}

	db := openSQLDB(nil)
	defer db.Close()

	if err := ApplyPoolConfig(db, PoolConfig{MaxIdleConns: -1}); !errors.Is(err, dberr.ErrInvalidPoolConfig) {
		t.Fatalf("ApplyPoolConfig(negative) error = %v, want ErrInvalidPoolConfig", err)
	}
	if err := ApplyPoolConfig(nil, PoolConfig{}); !errors.Is(err, dberr.ErrNilDB) {
		t.Fatalf("ApplyPoolConfig(nil db) error = %v, want ErrNilDB", err)
	}
	if err := ApplyPoolConfig(nil, PoolConfig{MaxOpenConns: -1}); !errors.Is(err, dberr.ErrInvalidPoolConfig) {
		t.Fatalf("ApplyPoolConfig(nil db, invalid cfg) error = %v, want ErrInvalidPoolConfig", err)
	}
	if err := ApplyPoolConfig(db, PoolConfig{MaxLifetimeS: overflowSeconds}); !errors.Is(err, dberr.ErrInvalidPoolConfig) {
		t.Fatalf("ApplyPoolConfig(lifetime overflow) error = %v, want ErrInvalidPoolConfig", err)
	}
	if err := ApplyPoolConfig(db, PoolConfig{ConnMaxIdleTimeS: overflowSeconds}); !errors.Is(err, dberr.ErrInvalidPoolConfig) {
		t.Fatalf("ApplyPoolConfig(idle overflow) error = %v, want ErrInvalidPoolConfig", err)
	}
	if err := ApplyPoolConfig(db, PoolConfig{}); err != nil {
		t.Fatalf("ApplyPoolConfig(zero) error = %v", err)
	}
	if got := db.Stats().MaxOpenConnections; got != 0 {
		t.Fatalf("ApplyPoolConfig(zero) MaxOpenConnections = %d, want default 0", got)
	}
	if err := ApplyPoolConfig(db, PoolConfig{
		MaxIdleConns: 2, MaxOpenConns: 7, MaxLifetimeS: 3, ConnMaxIdleTimeS: 4,
	}); err != nil {
		t.Fatalf("ApplyPoolConfig(positive) error = %v", err)
	}
	if got := db.Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("ApplyPoolConfig(positive) MaxOpenConnections = %d, want 7", got)
	}
	// MaxOpenConns 为 0 时保留默认值，仅应用其他字段。
	db2 := openSQLDB(nil)
	defer db2.Close()
	if err := ApplyPoolConfig(db2, PoolConfig{MaxIdleConns: 1, MaxLifetimeS: 2, ConnMaxIdleTimeS: 3}); err != nil {
		t.Fatalf("ApplyPoolConfig(partial) error = %v", err)
	}
	if got := db2.Stats().MaxOpenConnections; got != 0 {
		t.Fatalf("ApplyPoolConfig(partial) MaxOpenConnections = %d, want default 0", got)
	}
}

func TestSecondsToDuration(t *testing.T) {
	custom := errors.New("custom timeout")
	maxSeconds := math.MaxInt64 / int64(time.Second)
	cases := []struct {
		name     string
		seconds  int
		sentinel error
		want     time.Duration
		wantErr  error
	}{
		{name: "zero nil sentinel", seconds: 0, sentinel: nil, want: 0},
		{name: "zero custom sentinel", seconds: 0, sentinel: custom, want: 0},
		{name: "positive nil sentinel", seconds: 2, sentinel: nil, want: 2 * time.Second},
		{name: "positive custom sentinel", seconds: 2, sentinel: custom, want: 2 * time.Second},
		{name: "max boundary", seconds: int(maxSeconds), sentinel: nil, want: time.Duration(maxSeconds) * time.Second},
		{name: "negative nil sentinel", seconds: -1, sentinel: nil, wantErr: dberr.ErrInvalidTimeout},
		{name: "negative custom sentinel", seconds: -2, sentinel: custom, wantErr: custom},
		{name: "overflow nil sentinel", seconds: int(maxSeconds) + 1, sentinel: nil, wantErr: dberr.ErrInvalidTimeout},
		{name: "overflow custom sentinel", seconds: int(maxSeconds) + 1, sentinel: custom, wantErr: custom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SecondsToDuration(tc.seconds, tc.sentinel)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("SecondsToDuration() error = %v, want %v", err, tc.wantErr)
				}
				if got != 0 {
					t.Fatalf("SecondsToDuration() = %d on error, want 0", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SecondsToDuration() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("SecondsToDuration() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWrapErrors(t *testing.T) {
	if err := WrapCountError(nil); err != nil {
		t.Fatalf("WrapCountError(nil) = %v, want nil", err)
	}
	if err := WrapDataError(nil); err != nil {
		t.Fatalf("WrapDataError(nil) = %v, want nil", err)
	}
	base := errors.New("boom")
	countErr := WrapCountError(base)
	if countErr.Error() != "dbpls: count query: boom" {
		t.Fatalf("WrapCountError() = %q", countErr)
	}
	if !errors.Is(countErr, base) {
		t.Fatal("WrapCountError() does not preserve errors.Is")
	}
	dataErr := WrapDataError(dberr.ErrPlaceholderMismatch)
	if dataErr.Error() != "dbpls: data query: "+dberr.ErrPlaceholderMismatch.Error() {
		t.Fatalf("WrapDataError() = %q", dataErr)
	}
	if !errors.Is(dataErr, dberr.ErrPlaceholderMismatch) {
		t.Fatal("WrapDataError() does not preserve errors.Is")
	}
}

type pingConnector struct {
	ping func(context.Context) error
}

func (c *pingConnector) Connect(context.Context) (driver.Conn, error) {
	return &pingConn{ping: c.ping}, nil
}

func (c *pingConnector) Driver() driver.Driver { return pingDriver{} }

type pingDriver struct{}

func (pingDriver) Open(string) (driver.Conn, error) { return &pingConn{}, nil }

type pingConn struct {
	ping func(context.Context) error
}

func (c *pingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}

func (c *pingConn) Close() error { return nil }

func (c *pingConn) Begin() (driver.Tx, error) {
	return nil, errors.New("not implemented")
}

func (c *pingConn) Ping(ctx context.Context) error {
	if c.ping != nil {
		return c.ping(ctx)
	}
	return nil
}

func openSQLDB(ping func(context.Context) error) *sql.DB {
	return sql.OpenDB(&pingConnector{ping: ping})
}

func TestPing(t *testing.T) {
	db := openSQLDB(nil)
	defer db.Close()

	if err := PingWithTimeout(nil, db, time.Second); !errors.Is(err, dberr.ErrNilContext) {
		t.Fatalf("PingWithTimeout(nil ctx) error = %v, want ErrNilContext", err)
	}
	if err := PingWithTimeout(context.Background(), nil, time.Second); !errors.Is(err, dberr.ErrNilDB) {
		t.Fatalf("PingWithTimeout(nil db) error = %v, want ErrNilDB", err)
	}
	if err := PingWithTimeout(nil, nil, time.Second); !errors.Is(err, dberr.ErrNilContext) {
		t.Fatalf("PingWithTimeout(nil ctx and db) error = %v, want ErrNilContext", err)
	}
	if err := Ping(nil, time.Second); !errors.Is(err, dberr.ErrNilDB) {
		t.Fatalf("Ping(nil db) error = %v, want ErrNilDB", err)
	}

	t.Run("default timeout applies when timeout <= 0", func(t *testing.T) {
		var deadline time.Time
		var hasDeadline bool
		recordingDB := openSQLDB(func(ctx context.Context) error {
			deadline, hasDeadline = ctx.Deadline()
			return nil
		})
		defer recordingDB.Close()
		if err := PingWithTimeout(context.Background(), recordingDB, 0); err != nil {
			t.Fatalf("PingWithTimeout(0) error = %v", err)
		}
		if !hasDeadline {
			t.Fatal("PingWithTimeout(0) did not set deadline")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || remaining > DefaultPingTimeout+time.Second {
			t.Fatalf("PingWithTimeout(0) deadline remaining = %v, want within DefaultPingTimeout", remaining)
		}

		hasDeadline = false
		if err := Ping(recordingDB, -time.Second); err != nil {
			t.Fatalf("Ping(negative timeout) error = %v", err)
		}
		if !hasDeadline {
			t.Fatal("Ping(negative timeout) did not use default timeout deadline")
		}
	})

	t.Run("success with positive timeout", func(t *testing.T) {
		if err := PingWithTimeout(context.Background(), db, time.Second); err != nil {
			t.Fatalf("PingWithTimeout() error = %v", err)
		}
	})

	t.Run("propagates driver error", func(t *testing.T) {
		pingErr := errors.New("ping failed")
		errDB := openSQLDB(func(context.Context) error { return pingErr })
		defer errDB.Close()
		err := PingWithTimeout(context.Background(), errDB, time.Second)
		if !errors.Is(err, pingErr) {
			t.Fatalf("PingWithTimeout() error = %v, want %v", err, pingErr)
		}
	})

	t.Run("timeout expires", func(t *testing.T) {
		slowDB := openSQLDB(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		defer slowDB.Close()
		err := PingWithTimeout(context.Background(), slowDB, 10*time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("PingWithTimeout() error = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestDurationFromPB(t *testing.T) {
	maxSeconds := int64(math.MaxInt64 / int64(time.Second))
	maxNanos := int32(math.MaxInt64 % int64(time.Second))
	minSeconds := int64(math.MinInt64 / int64(time.Second))
	// MinInt64 / 1e9 in Go truncates toward zero: -9223372036, remainder -854775808.
	minNanos := int32(math.MinInt64 % int64(time.Second))
	cases := []struct {
		name    string
		in      *durationpb.Duration
		want    time.Duration
		wantErr error
	}{
		{name: "nil", in: nil, want: 0},
		{name: "zero", in: durationpb.New(0), want: 0},
		{name: "positive", in: durationpb.New(1500 * time.Millisecond), want: 1500 * time.Millisecond},
		{name: "negative", in: durationpb.New(-2 * time.Second), want: -2 * time.Second},
		{name: "max boundary", in: &durationpb.Duration{Seconds: maxSeconds, Nanos: maxNanos}, want: time.Duration(math.MaxInt64)},
		{name: "min boundary", in: &durationpb.Duration{Seconds: minSeconds, Nanos: minNanos}, want: time.Duration(math.MinInt64)},
		{name: "invalid nanos high", in: &durationpb.Duration{Seconds: 1, Nanos: 1_000_000_000}, wantErr: dberr.ErrInvalidTimeout},
		{name: "invalid nanos sign", in: &durationpb.Duration{Seconds: 1, Nanos: -1}, wantErr: dberr.ErrInvalidTimeout},
		{name: "invalid huge seconds", in: &durationpb.Duration{Seconds: math.MaxInt64}, wantErr: dberr.ErrInvalidTimeout},
		{name: "positive overflow seconds", in: &durationpb.Duration{Seconds: maxSeconds + 1}, wantErr: dberr.ErrInvalidTimeout},
		{name: "positive overflow nanos", in: &durationpb.Duration{Seconds: maxSeconds, Nanos: maxNanos + 1}, wantErr: dberr.ErrInvalidTimeout},
		{name: "negative overflow seconds", in: &durationpb.Duration{Seconds: minSeconds - 1}, wantErr: dberr.ErrInvalidTimeout},
		{name: "negative overflow nanos", in: &durationpb.Duration{Seconds: minSeconds, Nanos: minNanos - 1}, wantErr: dberr.ErrInvalidTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DurationFromPB(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("DurationFromPB() error = %v, want %v", err, tc.wantErr)
				}
				if got != 0 {
					t.Fatalf("DurationFromPB() = %d on error, want 0", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("DurationFromPB() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("DurationFromPB() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestResolveTimeouts(t *testing.T) {
	maxSeconds := int(math.MaxInt64 / int64(time.Second))
	cases := []struct {
		name      string
		connectS  int
		queryS    int
		wantConn  time.Duration
		wantQuery time.Duration
		wantErr   error
	}{
		{name: "both zero", connectS: 0, queryS: 0, wantConn: 0, wantQuery: 0},
		{name: "positive", connectS: 5, queryS: 10, wantConn: 5 * time.Second, wantQuery: 10 * time.Second},
		{name: "zero and positive", connectS: 0, queryS: 3, wantConn: 0, wantQuery: 3 * time.Second},
		{name: "max boundary", connectS: maxSeconds, queryS: maxSeconds, wantConn: time.Duration(maxSeconds) * time.Second, wantQuery: time.Duration(maxSeconds) * time.Second},
		{name: "negative connect", connectS: -1, queryS: 1, wantErr: dberr.ErrInvalidTimeout},
		{name: "negative query", connectS: 1, queryS: -1, wantErr: dberr.ErrInvalidTimeout},
		{name: "overflow connect", connectS: maxSeconds + 1, queryS: 1, wantErr: dberr.ErrInvalidTimeout},
		{name: "overflow query", connectS: 1, queryS: maxSeconds + 1, wantErr: dberr.ErrInvalidTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			connect, query, err := ResolveTimeouts(tc.connectS, tc.queryS)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ResolveTimeouts() error = %v, want %v", err, tc.wantErr)
				}
				if connect != 0 || query != 0 {
					t.Fatalf("ResolveTimeouts() = (%v, %v) on error, want zeros", connect, query)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveTimeouts() error = %v", err)
			}
			if connect != tc.wantConn || query != tc.wantQuery {
				t.Fatalf("ResolveTimeouts() = (%v, %v), want (%v, %v)", connect, query, tc.wantConn, tc.wantQuery)
			}
		})
	}
}

func TestPoolConfigFrom(t *testing.T) {
	cfg := PoolConfigFrom(1, 2, 3, 4)
	want := PoolConfig{MaxIdleConns: 1, MaxOpenConns: 2, MaxLifetimeS: 3, ConnMaxIdleTimeS: 4}
	if cfg != want {
		t.Fatalf("PoolConfigFrom() = %+v, want %+v", cfg, want)
	}
	if err := ValidatePoolConfig(cfg); err != nil {
		t.Fatalf("ValidatePoolConfig(PoolConfigFrom()) = %v", err)
	}
}

func TestBuildersRejectMixedPlaceholders(t *testing.T) {
	countCases := []struct {
		name    string
		sql     string
		dialect string
		args    []any
	}{
		{name: "postgres mixed", sql: "SELECT * FROM t WHERE a = $1 AND b = ? ORDER BY id", dialect: "postgres", args: []any{1, 2}},
		{name: "sqlserver mixed", sql: "SELECT * FROM t WHERE a = @p1 AND b = ? ORDER BY id", dialect: "sqlserver", args: []any{1, 2}},
		{name: "postgres mixed only in order by", sql: "SELECT * FROM t WHERE a = $1 ORDER BY CASE WHEN b = ? THEN 0 ELSE 1 END", dialect: "postgres", args: []any{1, 2}},
	}
	for _, tc := range countCases {
		t.Run("count/"+tc.name, func(t *testing.T) {
			sqlStr, args, err := BuildCountQueryArgs(tc.sql, tc.dialect, tc.args...)
			if !errors.Is(err, ErrMixedPlaceholders) || !errors.Is(err, dberr.ErrMixedPlaceholders) ||
				!errors.Is(err, ErrPlaceholderMismatch) || !errors.Is(err, dberr.ErrPlaceholderMismatch) {
				t.Fatalf("BuildCountQueryArgs() error = %v, want mixed + mismatch chains", err)
			}
			if !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
				t.Fatalf("BuildCountQueryArgs() error = %q, want count query prefix", err)
			}
			if sqlStr != "" || args != nil {
				t.Fatalf("BuildCountQueryArgs() on error = (%q,%#v), want zero values", sqlStr, args)
			}
		})
	}

	pageCases := []struct {
		name    string
		sql     string
		dialect string
		args    []any
	}{
		{name: "postgres native then appended question", sql: "SELECT * FROM t WHERE a = $1", dialect: "postgres", args: []any{1}},
		{name: "sqlserver native then appended question", sql: "SELECT * FROM t WHERE a = @p1", dialect: "sqlserver", args: []any{1}},
		{name: "postgres original mixed", sql: "SELECT * FROM t WHERE a = ? AND b = $1", dialect: "postgres", args: []any{1, 2}},
	}
	for _, tc := range pageCases {
		t.Run("page/"+tc.name, func(t *testing.T) {
			dataSQL, dataArgs, startNo, err := BuildPageQueryParts(tc.sql, tc.dialect, 2, 1, tc.args...)
			if !errors.Is(err, ErrMixedPlaceholders) || !errors.Is(err, dberr.ErrMixedPlaceholders) ||
				!errors.Is(err, ErrPlaceholderMismatch) || !errors.Is(err, dberr.ErrPlaceholderMismatch) {
				t.Fatalf("BuildPageQueryParts() error = %v, want mixed + mismatch chains", err)
			}
			if !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
				t.Fatalf("BuildPageQueryParts() error = %q, want data query prefix", err)
			}
			if dataSQL != "" || dataArgs != nil || startNo != 0 {
				t.Fatalf("BuildPageQueryParts() on error = (%q,%#v,%d), want zero values", dataSQL, dataArgs, startNo)
			}
		})
	}

	allCases := []struct {
		name       string
		sql        string
		dialect    string
		args       []any
		wantPrefix string
	}{
		{name: "count stage mixed", sql: "SELECT * FROM t WHERE a = $1 AND b = ?", dialect: "postgres", args: []any{1, 2}, wantPrefix: "dbpls: count query: "},
		{name: "page stage mixed", sql: "SELECT * FROM t WHERE a = $1", dialect: "postgres", args: []any{1}, wantPrefix: "dbpls: data query: "},
	}
	for _, tc := range allCases {
		t.Run("count-and-page/"+tc.name, func(t *testing.T) {
			countSQL, countArgs, dataSQL, dataArgs, startNo, err := BuildCountAndPageQueries(
				tc.sql, tc.dialect, 2, 1, tc.args...)
			if !errors.Is(err, ErrMixedPlaceholders) || !errors.Is(err, ErrPlaceholderMismatch) {
				t.Fatalf("BuildCountAndPageQueries() error = %v, want mixed + mismatch", err)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Fatalf("BuildCountAndPageQueries() error = %q, want prefix %q", err, tc.wantPrefix)
			}
			if countSQL != "" || countArgs != nil || dataSQL != "" || dataArgs != nil || startNo != 0 {
				t.Fatalf("BuildCountAndPageQueries() on error = (%q,%#v,%q,%#v,%d), want zeros",
					countSQL, countArgs, dataSQL, dataArgs, startNo)
			}

			countSQL, countArgs, dataSQL, dataArgs, pageCount, startNo, err := BuildCountAndPage(
				tc.sql, tc.dialect, 5, 2, 1, tc.args...)
			if !errors.Is(err, ErrMixedPlaceholders) || !errors.Is(err, ErrPlaceholderMismatch) {
				t.Fatalf("BuildCountAndPage() error = %v, want mixed + mismatch", err)
			}
			if countSQL != "" || countArgs != nil || dataSQL != "" || dataArgs != nil || pageCount != 0 || startNo != 0 {
				t.Fatalf("BuildCountAndPage() on error = (%q,%#v,%q,%#v,%d,%d), want zeros",
					countSQL, countArgs, dataSQL, dataArgs, pageCount, startNo)
			}
		})
	}
}

func TestBuildersJSONBPlaceholderAlignment(t *testing.T) {
	const sqlStr = "SELECT * FROM t WHERE data ? 'k' AND id = ?"
	if err := ValidatePlaceholders(sqlStr, "postgres", 42); err != nil {
		t.Fatalf("ValidatePlaceholders(jsonb) error = %v", err)
	}
	if err := ValidatePlaceholders(sqlStr, "postgres"); !errors.Is(err, ErrPlaceholderMismatch) || errors.Is(err, ErrMixedPlaceholders) {
		t.Fatalf("ValidatePlaceholders(jsonb missing arg) error = %v, want mismatch only", err)
	}

	countSQL, countArgs, err := BuildCountQueryArgs(sqlStr, "postgres", 42)
	if err != nil {
		t.Fatalf("BuildCountQueryArgs(jsonb) error = %v", err)
	}
	wantCountSQL := "SELECT COUNT(*) FROM (SELECT * FROM t WHERE data ? 'k' AND id = ?\n) x"
	if countSQL != wantCountSQL {
		t.Fatalf("BuildCountQueryArgs(jsonb) sql = %q, want %q", countSQL, wantCountSQL)
	}
	if len(countArgs) != 1 || countArgs[0] != 42 {
		t.Fatalf("BuildCountQueryArgs(jsonb) args = %#v, want [42]", countArgs)
	}

	dataSQL, dataArgs, startNo, err := BuildPageQueryParts(sqlStr, "postgres", 10, 2, 42)
	if err != nil {
		t.Fatalf("BuildPageQueryParts(jsonb) error = %v", err)
	}
	wantDataSQL := sqlStr + "\nLIMIT ? OFFSET ?"
	if dataSQL != wantDataSQL {
		t.Fatalf("BuildPageQueryParts(jsonb) sql = %q, want %q", dataSQL, wantDataSQL)
	}
	wantDataArgs := []any{42, 10, int64(10)}
	if len(dataArgs) != len(wantDataArgs) {
		t.Fatalf("BuildPageQueryParts(jsonb) args = %#v, want %#v", dataArgs, wantDataArgs)
	}
	for i := range wantDataArgs {
		if dataArgs[i] != wantDataArgs[i] {
			t.Fatalf("BuildPageQueryParts(jsonb) args = %#v, want %#v", dataArgs, wantDataArgs)
		}
	}
	if startNo != 10 {
		t.Fatalf("BuildPageQueryParts(jsonb) startNo = %d, want 10", startNo)
	}
	if err := ValidatePlaceholders(dataSQL, "postgres", dataArgs...); err != nil {
		t.Fatalf("ValidatePlaceholders(jsonb page) error = %v", err)
	}

	cSQL, cArgs, dSQL, dArgs, sNo, err := BuildCountAndPageQueries(sqlStr, "postgres", 10, 2, 42)
	if err != nil {
		t.Fatalf("BuildCountAndPageQueries(jsonb) error = %v", err)
	}
	if cSQL != wantCountSQL || dSQL != wantDataSQL || sNo != 10 {
		t.Fatalf("BuildCountAndPageQueries(jsonb) = (%q,%q,%d)", cSQL, dSQL, sNo)
	}
	if len(cArgs) != 1 || cArgs[0] != 42 || len(dArgs) != 3 || dArgs[0] != 42 || dArgs[1] != 10 || dArgs[2] != int64(10) {
		t.Fatalf("BuildCountAndPageQueries(jsonb) args = (%#v,%#v)", cArgs, dArgs)
	}
}

func TestNormalizePageSQLEdges(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		dialect string
		want    string
	}{
		{name: "quoted limit allowed", sql: "SELECT * FROM t WHERE note = 'LIMIT 1' -- tail", want: "SELECT * FROM t WHERE note = 'LIMIT 1'"},
		{name: "jsonb literal limit allowed", sql: "SELECT * FROM t WHERE data ? 'LIMIT' ; /* c */", dialect: "postgres", want: "SELECT * FROM t WHERE data ? 'LIMIT'"},
		{name: "multiple semicolons and comments", sql: "SELECT * FROM t WHERE a = ?; -- c\n; /* d */;", want: "SELECT * FROM t WHERE a = ?"},
		{name: "block comment clause ignored", sql: "SELECT * FROM t /* ORDER BY id */ WHERE a = ?", want: "SELECT * FROM t /* ORDER BY id */ WHERE a = ?"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizePageSQL(tc.sql, tc.dialect)
			if err != nil {
				t.Fatalf("NormalizePageSQL() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("NormalizePageSQL() = %q, want %q", got, tc.want)
			}
		})
	}
}
