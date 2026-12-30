package dbutil

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"kratos-wsx-layout/internal/pkg/database/dberr"
)

func TestValidDestination(t *testing.T) {
	var v int
	var nilPtr *int
	var nilSlice []int
	cases := []struct {
		name string
		dest any
		want bool
	}{
		{name: "nil", dest: nil, want: false},
		{name: "typed nil pointer", dest: nilPtr, want: false},
		{name: "non pointer", dest: 1, want: false},
		{name: "non pointer slice", dest: nilSlice, want: false},
		{name: "pointer", dest: &v, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidDestination(tc.dest); got != tc.want {
				t.Fatalf("ValidDestination() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNormalizeSQL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "   ; ; ", want: ""},
		{in: "SELECT 1", want: "SELECT 1"},
		{in: " SELECT 1; ", want: "SELECT 1"},
		{in: "SELECT 1;;;", want: "SELECT 1"},
		{in: "SELECT 1 -- comment", want: "SELECT 1"},
		{in: "SELECT 1; -- comment", want: "SELECT 1"},
		{in: "SELECT 1 ; /* comment */", want: "SELECT 1"},
		{in: "SELECT 1;; -- comment\n", want: "SELECT 1"},
		{in: "SELECT 1 /* mid */ FROM t", want: "SELECT 1 /* mid */ FROM t"},
		{in: "SELECT ';'", want: "SELECT ';'"},
	}
	for _, tc := range cases {
		if got := NormalizeSQL(tc.in); got != tc.want {
			t.Fatalf("NormalizeSQL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	dialectCases := []struct {
		name    string
		sql     string
		dialect string
		want    string
	}{
		{name: "mysql hash comment", sql: "SELECT 1 # comment", dialect: "mysql", want: "SELECT 1"},
		{name: "mysql backslash quote", sql: `SELECT 'O\'Reilly -- x' FROM t`, dialect: "mysql", want: `SELECT 'O\'Reilly -- x' FROM t`},
		{name: "sqlserver temp table", sql: "SELECT * FROM #temp WHERE id = ?", dialect: "sqlserver", want: "SELECT * FROM #temp WHERE id = ?"},
		{name: "postgres json operator", sql: "SELECT data #>> '{a}' FROM t", dialect: "postgres", want: "SELECT data #>> '{a}' FROM t"},
		{name: "postgres nested unclosed", sql: "SELECT 1 /* /* */ /* */ FROM t", dialect: "postgres", want: "SELECT 1"},
		{name: "postgres nested closed", sql: "SELECT 1 /* /* */ */ FROM t", dialect: "postgres", want: "SELECT 1 /* /* */ */ FROM t"},
		{name: "tdengine escaped quote", sql: `SELECT 'it\'s; ?' FROM t;`, dialect: "tdengine", want: `SELECT 'it\'s; ?' FROM t`},
		{name: "tdengine escaped backslash", sql: `SELECT 'a\\' FROM t;`, dialect: "tdengine", want: `SELECT 'a\\' FROM t`},
		{name: "tdengine escaped question", sql: `SELECT 'x\?' FROM t;`, dialect: "tdengine", want: `SELECT 'x\?' FROM t`},
		{name: "tdengine literal question outside string", sql: `SELECT \? FROM t;`, dialect: "tdengine", want: `SELECT \? FROM t`},
		{name: "iotdb escaped quote", sql: `SELECT 'it\'s; ?' FROM t;`, dialect: "iotdb", want: `SELECT 'it\'s; ?' FROM t`},
		{name: "iotdb escaped backslash", sql: `SELECT 'a\\' FROM t;`, dialect: "iotdb", want: `SELECT 'a\\' FROM t`},
		{name: "iotdb escaped question", sql: `SELECT 'x\?' FROM t;`, dialect: "iotdb", want: `SELECT 'x\?' FROM t`},
		{name: "iotdb literal question outside string", sql: `SELECT \? FROM t;`, dialect: "iotdb", want: `SELECT \? FROM t`},
	}
	for _, tc := range dialectCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeSQLWithDialect(tc.sql, tc.dialect); got != tc.want {
				t.Fatalf("NormalizeSQLWithDialect() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRewritePlaceholders(t *testing.T) {
	cases := []struct {
		name  string
		query string
		style string
		want  string
	}{
		{
			name:  "postgres basic",
			query: "SELECT * FROM users WHERE age >= ? AND name = ?",
			style: "postgres",
			want:  "SELECT * FROM users WHERE age >= $1 AND name = $2",
		},
		{
			name:  "postgres skip literals and comments",
			query: "SELECT '?' AS q, \"a?b\" FROM t /* ? */ WHERE x = ? -- ?\n AND y = ?",
			style: "postgres",
			want:  "SELECT '?' AS q, \"a?b\" FROM t /* ? */ WHERE x = $1 -- ?\n AND y = $2",
		},
		{
			name:  "postgres dollar quoted",
			query: "SELECT $$?$$, $tag$?$tag$, $1 FROM t WHERE a = ?",
			style: "postgres",
			want:  "SELECT $$?$$, $tag$?$tag$, $1 FROM t WHERE a = $2",
		},
		{
			name:  "postgres escaped quote",
			query: "SELECT 'it''s ?' WHERE a = ?",
			style: "postgres",
			want:  "SELECT 'it''s ?' WHERE a = $1",
		},
		{
			name:  "sqlserver bracket and backtick identifiers",
			query: "SELECT [a?b], `c?d` FROM t WHERE x = ?",
			style: "sqlserver",
			want:  "SELECT [a?b], `c?d` FROM t WHERE x = @p1",
		},
		{
			name:  "postgres backtick identifier",
			query: "SELECT `a?b` FROM t WHERE x = ?",
			style: "postgres",
			want:  "SELECT `a?b` FROM t WHERE x = $1",
		},
		{
			name:  "postgres array brackets rewrite placeholders",
			query: "SELECT * FROM t WHERE tags @> ARRAY[?, ?]",
			style: "postgres",
			want:  "SELECT * FROM t WHERE tags @> ARRAY[$1, $2]",
		},
		{
			name:  "postgres E string escape",
			query: `SELECT E'it\'s ?' AS v WHERE id = ?`,
			style: "postgres",
			want:  `SELECT E'it\'s ?' AS v WHERE id = $1`,
		},
		{
			name:  "sqlserver",
			query: "SELECT * FROM users WHERE id = ? AND name = ?",
			style: "sqlserver",
			want:  "SELECT * FROM users WHERE id = @p1 AND name = @p2",
		},
		{
			name:  "mysql unchanged",
			query: "SELECT ?",
			style: "mysql",
			want:  "SELECT ?",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RewritePlaceholders(tc.query, tc.style); got != tc.want {
				t.Fatalf("RewritePlaceholders() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStripTopLevelOrderBy(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		dialect string
		want    string
		has     bool
	}{
		{
			name:  "no order by",
			query: "SELECT * FROM users WHERE id = ?",
			want:  "SELECT * FROM users WHERE id = ?",
			has:   false,
		},
		{
			name:  "top level order by",
			query: "SELECT * FROM users WHERE id > ? ORDER BY id DESC",
			want:  "SELECT * FROM users WHERE id > ?",
			has:   true,
		},
		{
			name:  "nested order by ignored",
			query: "SELECT * FROM (SELECT * FROM users ORDER BY id) x WHERE x.id > ?",
			want:  "SELECT * FROM (SELECT * FROM users ORDER BY id) x WHERE x.id > ?",
			has:   false,
		},
		{
			name:  "window order by ignored",
			query: "SELECT row_number() OVER (ORDER BY id) rn FROM users",
			want:  "SELECT row_number() OVER (ORDER BY id) rn FROM users",
			has:   false,
		},
		{
			name:  "order by in string ignored",
			query: "SELECT 'ORDER BY' FROM users WHERE name = 'ORDER BY'",
			want:  "SELECT 'ORDER BY' FROM users WHERE name = 'ORDER BY'",
			has:   false,
		},
		{
			name:  "order by after union",
			query: "SELECT id FROM a UNION SELECT id FROM b ORDER BY id",
			want:  "SELECT id FROM a UNION SELECT id FROM b",
			has:   true,
		},
		{
			name:    "backtick identifier ignored",
			query:   "SELECT `ORDER BY` FROM t",
			dialect: "mysql",
			want:    "SELECT `ORDER BY` FROM t",
			has:     false,
		},
		{
			name:    "bracket identifier ignored",
			query:   "SELECT [ORDER BY] FROM t",
			dialect: "sqlserver",
			want:    "SELECT [ORDER BY] FROM t",
			has:     false,
		},
		{
			name:    "mysql hash comment ignored",
			query:   "SELECT id FROM t # ORDER BY id",
			dialect: "mysql",
			want:    "SELECT id FROM t # ORDER BY id",
			has:     false,
		},
		{
			name:    "sqlserver temp table order by",
			query:   "SELECT * FROM #temp ORDER BY id",
			dialect: "sqlserver",
			want:    "SELECT * FROM #temp",
			has:     true,
		},
		{
			name:    "postgres hash operator ignored",
			query:   "SELECT data #>> '{a}' FROM t ORDER BY id",
			dialect: "postgres",
			want:    "SELECT data #>> '{a}' FROM t",
			has:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripTopLevelOrderBy(tc.query, tc.dialect); got != tc.want {
				t.Fatalf("StripTopLevelOrderBy() = %q, want %q", got, tc.want)
			}
			if got := HasTopLevelOrderBy(tc.query, tc.dialect); got != tc.has {
				t.Fatalf("HasTopLevelOrderBy() = %v, want %v", got, tc.has)
			}
		})
	}
}

func TestBuildPageQuery(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		dialect  string
		startNo  int64
		pageSize int
		wantSQL  string
		wantArgs []any
	}{
		{
			name:     "mysql",
			query:    "SELECT * FROM users -- comment",
			dialect:  "mysql",
			startNo:  20,
			pageSize: 10,
			wantSQL:  "SELECT * FROM users -- comment\nLIMIT ? OFFSET ?",
			wantArgs: []any{10, int64(20)},
		},
		{
			name:     "sqlserver with order by",
			query:    "SELECT * FROM users ORDER BY id",
			dialect:  "sqlserver",
			startNo:  20,
			pageSize: 10,
			wantSQL:  "SELECT * FROM users ORDER BY id\nOFFSET ? ROWS FETCH NEXT ? ROWS ONLY",
			wantArgs: []any{int64(20), 10},
		},
		{
			name:     "sqlserver without order by",
			query:    "SELECT * FROM users",
			dialect:  "mssql",
			startNo:  20,
			pageSize: 10,
			wantSQL:  "SELECT * FROM users\nORDER BY (SELECT NULL) OFFSET ? ROWS FETCH NEXT ? ROWS ONLY",
			wantArgs: []any{int64(20), 10},
		},
		{
			name:     "mssqlserver without order by",
			query:    "SELECT * FROM users",
			dialect:  "mssqlserver",
			startNo:  0,
			pageSize: 5,
			wantSQL:  "SELECT * FROM users\nORDER BY (SELECT NULL) OFFSET ? ROWS FETCH NEXT ? ROWS ONLY",
			wantArgs: []any{int64(0), 5},
		},
		{
			name:     "postgres",
			query:    "SELECT * FROM users",
			dialect:  "postgres",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
		{
			name:     "sqlite",
			query:    "SELECT * FROM users",
			dialect:  "sqlite",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
		{
			name:     "sqlite3",
			query:    "SELECT * FROM users",
			dialect:  "sqlite3",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
		{
			name:     "clickhouse",
			query:    "SELECT * FROM users",
			dialect:  "clickhouse",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
		{
			name:     "tdengine",
			query:    "SELECT * FROM users",
			dialect:  "tdengine",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
		{
			name:     "iotdb",
			query:    "SELECT * FROM users",
			dialect:  "iotdb",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
		{
			name:     "unknown dialect falls back to limit",
			query:    "SELECT * FROM users",
			dialect:  "oracle",
			startNo:  5,
			pageSize: 15,
			wantSQL:  "SELECT * FROM users\nLIMIT ? OFFSET ?",
			wantArgs: []any{15, int64(5)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotSQL, gotArgs := BuildPageQuery(tc.query, tc.dialect, tc.startNo, tc.pageSize)
			if gotSQL != tc.wantSQL {
				t.Fatalf("BuildPageQuery() sql = %q, want %q", gotSQL, tc.wantSQL)
			}
			if len(gotArgs) != len(tc.wantArgs) || gotArgs[0] != tc.wantArgs[0] || gotArgs[1] != tc.wantArgs[1] {
				t.Fatalf("BuildPageQuery() args = %#v, want %#v", gotArgs, tc.wantArgs)
			}
		})
	}
	if got := BuildCountQuery("SELECT * FROM users ORDER BY id", ""); got != "SELECT COUNT(*) FROM (SELECT * FROM users\n) x" {
		t.Fatalf("BuildCountQuery() = %q", got)
	}
}

func TestNormalizeSQLLexerBranches(t *testing.T) {
	cases := []struct {
		sql     string
		dialect string
		want    string
	}{
		{sql: "SELECT [a b] FROM t", dialect: "sqlserver", want: "SELECT [a b] FROM t"},
		{sql: "SELECT $$x ; $$ FROM t", dialect: "postgres", want: "SELECT $$x ; $$ FROM t"},
		{sql: "SELECT $1 FROM t", dialect: "postgres", want: "SELECT $1 FROM t"},
		{sql: "SELECT 1 -- c\nFROM t", dialect: "postgres", want: "SELECT 1 -- c\nFROM t"},
		{sql: "SELECT 1 # c\nFROM t", dialect: "mysql", want: "SELECT 1 # c\nFROM t"},
		{sql: "SELECT 1--", dialect: "mysql", want: "SELECT 1"},
		{sql: "SELECT 1--2", dialect: "mysql", want: "SELECT 1--2"},
		{sql: "SELECT 1 /* /* nested */ */ FROM t", dialect: "postgres", want: "SELECT 1 /* /* nested */ */ FROM t"},
		{sql: "SELECT 1 /* unclosed", dialect: "postgres", want: "SELECT 1"},
		{sql: "SELECT 'unclosed ;", dialect: "postgres", want: "SELECT 'unclosed"},
		{sql: `SELECT "a""b" FROM t;`, dialect: "postgres", want: `SELECT "a""b" FROM t`},
		{sql: "SELECT [a]]b] FROM t;", dialect: "sqlserver", want: "SELECT [a]]b] FROM t"},
		{sql: "SELECT [unclosed ;", dialect: "sqlserver", want: "SELECT [unclosed"},
		{sql: "SELECT 'O\\'Reilly' FROM t;", dialect: "clickhouse", want: "SELECT 'O\\'Reilly' FROM t"},
		{sql: "SELECT 1;\t", dialect: "mysql", want: "SELECT 1"},
	}
	for _, tc := range cases {
		if got := NormalizeSQLWithDialect(tc.sql, tc.dialect); got != tc.want {
			t.Fatalf("NormalizeSQLWithDialect(%q, %q) = %q, want %q", tc.sql, tc.dialect, got, tc.want)
		}
	}
}

func TestRewritePlaceholderBranches(t *testing.T) {
	cases := []struct {
		query string
		style string
		want  string
	}{
		{query: "SELECT ? -- tail", style: "postgres", want: "SELECT $1 -- tail"},
		{query: "SELECT ? /* unclosed", style: "postgres", want: "SELECT $1 /* unclosed"},
		{query: "SELECT $a, ?", style: "postgres", want: "SELECT $a, $1"},
		{query: "SELECT $tag$ ?", style: "postgres", want: "SELECT $tag$ ?"},
		{query: "SELECT [a]]b?] FROM t WHERE x = ?", style: "sqlserver", want: "SELECT [a]]b?] FROM t WHERE x = @p1"},
		{query: "SELECT [unclosed ?", style: "sqlserver", want: "SELECT [unclosed ?"},
		{query: "SELECT 'unclosed ?", style: "postgres", want: "SELECT 'unclosed ?"},
		{query: "SELECT ? /* /* nested ? */ ? */ , ?", style: "postgres", want: "SELECT $1 /* /* nested ? */ ? */ , $2"},
	}
	for _, tc := range cases {
		if got := RewritePlaceholders(tc.query, tc.style); got != tc.want {
			t.Fatalf("RewritePlaceholders(%q, %q) = %q, want %q", tc.query, tc.style, got, tc.want)
		}
	}
}

func TestCountPlaceholders(t *testing.T) {
	cases := []struct {
		query   string
		dialect string
		want    int
	}{
		{query: "SELECT '?', \"?\", `?` WHERE a = ?", dialect: "mysql", want: 1},
		{query: "SELECT [a?b] FROM t WHERE x = ?", dialect: "sqlserver", want: 1},
		{query: "SELECT $$?$$, $tag$?$tag$, $1, ARRAY[?, ?]", dialect: "postgres", want: 3},
		{query: "SELECT 1 -- ?\nWHERE a = ?", dialect: "postgres", want: 1},
		{query: "SELECT 1 -- ?", dialect: "postgres", want: 0},
		{query: "SELECT 1 # ?\nWHERE a = ?", dialect: "mysql", want: 1},
		{query: "SELECT 1 # ?", dialect: "mysql", want: 0},
		{query: "SELECT /* ? */ ?", dialect: "postgres", want: 1},
		{query: "SELECT ? + ?", dialect: "sqlite", want: 2},
	}
	for _, tc := range cases {
		if got := CountPlaceholders(tc.query, tc.dialect); got != tc.want {
			t.Fatalf("CountPlaceholders(%q, %q) = %d, want %d", tc.query, tc.dialect, got, tc.want)
		}
	}
}

func TestSQLHelperEdgeCases(t *testing.T) {
	if got := scanQuoted("SELECT 'abc", 7, '\'', "postgres"); got != len("SELECT 'abc") {
		t.Fatalf("scanQuoted(unclosed) = %d", got)
	}
	if got := scanDollarQuoted("$tag$abc", 0); got != len("$tag$abc") {
		t.Fatalf("scanDollarQuoted(unclosed) = %d", got)
	}
	if got := scanDollarQuoted("$abc", 0); got != 0 {
		t.Fatalf("scanDollarQuoted(non-dollar) = %d, want 0", got)
	}
	if got := scanBracket("[abc", 0); got != len("[abc") {
		t.Fatalf("scanBracket(unclosed) = %d", got)
	}
	if !isLineCommentStart("--", 0, "mysql") {
		t.Fatal("isLineCommentStart(--) want true")
	}
	if isLineCommentStart("--x", 0, "mysql") {
		t.Fatal("isLineCommentStart(--x mysql) want false")
	}
	if got := scanBlockComment("/* /* */ */", 0, "postgres"); got != len("/* /* */ */") {
		t.Fatalf("scanBlockComment(nested) = %d", got)
	}
	if got := scanBlockComment("/* unclosed", 0, "postgres"); got != len("/* unclosed") {
		t.Fatalf("scanBlockComment(unclosed) = %d", got)
	}
	if got := skipSpaceAndComments("  -- c\n# d\n/* e */x", 0, "mysql"); got != len("  -- c\n# d\n/* e */x")-1 {
		t.Fatalf("skipSpaceAndComments() = %d", got)
	}
	if got := skipSpaceAndComments("-- tail", 0, "postgres"); got != len("-- tail") {
		t.Fatalf("skipSpaceAndComments(line tail) = %d", got)
	}
	if got := skipSpaceAndComments("# tail", 0, "mysql"); got != len("# tail") {
		t.Fatalf("skipSpaceAndComments(hash tail) = %d", got)
	}
	if got := skipSpaceAndComments("   ", 0, "mysql"); got != 3 {
		t.Fatalf("skipSpaceAndComments(spaces) = %d", got)
	}
}

func TestSplitLeadingWithAndCountQuery(t *testing.T) {
	cases := []struct {
		query   string
		dialect string
		ok      bool
		prefix  string
		main    string
	}{
		{query: "", dialect: "sqlserver", ok: false},
		{query: "WIT", dialect: "sqlserver", ok: false},
		{query: "SELECT * FROM users", dialect: "sqlserver", ok: false},
		{query: ";SELECT 1", dialect: "sqlserver", ok: false},
		{query: "WITHIN x SELECT 1", dialect: "sqlserver", ok: false},
		{query: "WITH cte AS (SELECT 1) SELECT * FROM cte", dialect: "sqlserver", ok: true, prefix: "WITH cte AS (SELECT 1)", main: "SELECT * FROM cte"},
		{query: "  WITH cte AS (SELECT 1) SELECT * FROM cte", dialect: "sqlserver", ok: true, prefix: "WITH cte AS (SELECT 1)", main: "SELECT * FROM cte"},
		{query: "WITH [c] AS (SELECT 'x' /* c */ FROM t) SELECT * FROM c", dialect: "sqlserver", ok: true, prefix: "WITH [c] AS (SELECT 'x' /* c */ FROM t)", main: "SELECT * FROM c"},
		{query: "WITH a AS (SELECT 1), b AS (SELECT 2) SELECT * FROM a", dialect: "sqlserver", ok: true, prefix: "WITH a AS (SELECT 1), b AS (SELECT 2)", main: "SELECT * FROM a"},
		{query: "WITH c AS (SELECT 1) -- c\nSELECT * FROM c", dialect: "sqlserver", ok: true, prefix: "WITH c AS (SELECT 1) -- c", main: "SELECT * FROM c"},
		{query: "-- lead\nWITH c AS (SELECT 1) SELECT * FROM c", dialect: "sqlserver", ok: true, prefix: "-- lead\nWITH c AS (SELECT 1)", main: "SELECT * FROM c"},
		{query: "/* lead */ WITH c AS (SELECT 1) SELECT * FROM c", dialect: "sqlserver", ok: true, prefix: "/* lead */ WITH c AS (SELECT 1)", main: "SELECT * FROM c"},
		{query: ";WITH c AS (SELECT 1) SELECT * FROM c", dialect: "sqlserver", ok: true, prefix: ";WITH c AS (SELECT 1)", main: "SELECT * FROM c"},
		{query: "/* lead */ ; WITH c AS (SELECT 1) SELECT * FROM c", dialect: "sqlserver", ok: true, prefix: "/* lead */ ; WITH c AS (SELECT 1)", main: "SELECT * FROM c"},
		{query: "WITH c AS (SELECT 1) -- tail", dialect: "sqlserver", ok: false},
		{query: "WITH c AS (SELECT 1)", dialect: "sqlserver", ok: false},
	}
	for _, tc := range cases {
		prefix, main, ok := splitLeadingWith(tc.query, tc.dialect)
		if ok != tc.ok {
			t.Fatalf("splitLeadingWith(%q) ok = %v, want %v", tc.query, ok, tc.ok)
		}
		if tc.ok && (prefix != tc.prefix || main != tc.main) {
			t.Fatalf("splitLeadingWith(%q) = (%q, %q), want (%q, %q)", tc.query, prefix, main, tc.prefix, tc.main)
		}
	}
	countCases := []struct {
		name    string
		query   string
		dialect string
		want    string
	}{
		{
			name:    "cte order by",
			query:   "WITH cte AS (SELECT 1) SELECT * FROM cte ORDER BY id",
			dialect: "sqlserver",
			want:    "WITH cte AS (SELECT 1)\nSELECT COUNT(*) FROM (SELECT * FROM cte\n) x",
		},
		{
			name:    "cte line comment order by",
			query:   "WITH cte AS (SELECT 1) -- c\nSELECT * FROM cte ORDER BY id",
			dialect: "sqlserver",
			want:    "WITH cte AS (SELECT 1) -- c\nSELECT COUNT(*) FROM (SELECT * FROM cte\n) x",
		},
		{
			name:    "leading comment cte order by",
			query:   "/* lead */ WITH cte AS (SELECT 1) SELECT * FROM cte ORDER BY id",
			dialect: "sqlserver",
			want:    "/* lead */ WITH cte AS (SELECT 1)\nSELECT COUNT(*) FROM (SELECT * FROM cte\n) x",
		},
		{
			name:    "semicolon with cte order by",
			query:   ";WITH cte AS (SELECT 1) SELECT * FROM cte ORDER BY id",
			dialect: "sqlserver",
			want:    ";WITH cte AS (SELECT 1)\nSELECT COUNT(*) FROM (SELECT * FROM cte\n) x",
		},
	}
	for _, tc := range countCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildCountQuery(tc.query, tc.dialect); got != tc.want {
				t.Fatalf("BuildCountQuery() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTopLevelOrderByBranches(t *testing.T) {
	cases := []struct {
		query   string
		dialect string
		has     bool
	}{
		{query: "SELECT 1 # ORDER BY id\nORDER BY id", dialect: "mysql", has: true},
		{query: "SELECT 1 # ORDER BY id", dialect: "mysql", has: false},
		{query: "SELECT $$ ORDER BY $$ FROM t", dialect: "postgres", has: false},
		{query: "SELECT $1 FROM t ORDER BY id", dialect: "postgres", has: true},
		{query: "SELECT 1 -- ORDER BY id\nORDER BY id", dialect: "postgres", has: true},
		{query: "SELECT 1 -- ORDER BY id", dialect: "postgres", has: false},
		{query: "SELECT 1 /* unclosed ORDER BY id", dialect: "postgres", has: false},
		{query: "SELECT 1 /* closed ORDER BY id */", dialect: "postgres", has: false},
		{query: "SELECT 1 /* c */ ORDER /* x */ BY id", dialect: "postgres", has: true},
		{query: "(SELECT 1) ORDER BY id", dialect: "postgres", has: true},
		{query: "SELECT ) ORDER BY id", dialect: "postgres", has: true},
		{query: "SELECT ORDER ", dialect: "postgres", has: false},
	}
	for _, tc := range cases {
		if got := HasTopLevelOrderBy(tc.query, tc.dialect); got != tc.has {
			t.Fatalf("HasTopLevelOrderBy(%q, %q) = %v, want %v", tc.query, tc.dialect, got, tc.has)
		}
	}
}

// NormalizeSQL 无方言时保持历史兼容：不启用 MySQL # 注释、反斜杠转义与嵌套块注释，
// 以避免改变既有调用语义；方言相关词法请显式使用 NormalizeSQLWithDialect。
func TestNormalizeSQLNoDialectLegacyBehavior(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "SELECT 1 # c", want: "SELECT 1 # c"},
		{in: "SELECT 1 /* /* */ FROM t", want: "SELECT 1 /* /* */ FROM t"},
		{in: "SELECT 'O\\'Reilly' FROM t", want: "SELECT 'O\\'Reilly' FROM t"},
	}
	for _, tc := range cases {
		if got := NormalizeSQL(tc.in); got != tc.want {
			t.Fatalf("NormalizeSQL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRewritePlaceholdersNativeAndJSONB(t *testing.T) {
	cases := []struct {
		name  string
		query string
		style string
		want  string
	}{
		{
			name:  "postgres continues after native placeholders",
			query: "SELECT $1, $3, ?",
			style: "postgres",
			want:  "SELECT $1, $3, $4",
		},
		{
			name:  "postgres native inside literal ignored",
			query: "SELECT '$9', $2, ?",
			style: "postgres",
			want:  "SELECT '$9', $2, $3",
		},
		{
			name:  "postgres invalid native syntaxes",
			query: "SELECT $0, $a, foo$1, $, ?",
			style: "postgres",
			want:  "SELECT $0, $a, foo$1, $, $1",
		},
		{
			name:  "sqlserver continues after native placeholders",
			query: "SELECT @p1, @p2, ?",
			style: "sqlserver",
			want:  "SELECT @p1, @p2, @p3",
		},
		{
			name:  "sqlserver uppercase native",
			query: "SELECT @P5, ?",
			style: "sqlserver",
			want:  "SELECT @P5, @p6",
		},
		{
			name:  "sqlserver multi digit native",
			query: "SELECT @p12, ?",
			style: "sqlserver",
			want:  "SELECT @p12, @p13",
		},
		{
			name:  "sqlserver invalid native syntaxes",
			query: "SELECT @p0, @p, @@p2, foo@p3, ?",
			style: "sqlserver",
			want:  "SELECT @p0, @p, @@p2, foo@p3, @p1",
		},
		{
			name:  "sqlserver trailing bare at p",
			query: "SELECT ?, @p",
			style: "sqlserver",
			want:  "SELECT @p1, @p",
		},
		{
			name:  "postgres jsonb ?| and ?& preserved",
			query: "SELECT data ?| ARRAY['a'], data ?& ARRAY['b'] FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ?| ARRAY['a'], data ?& ARRAY['b'] FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with literal preserved",
			query: "SELECT data ? 'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? 'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with dollar literal preserved",
			query: "SELECT data ?  $$key$$ FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ?  $$key$$ FROM t WHERE id = $1",
		},
		{
			name:  "postgres question at end",
			query: "SELECT ?",
			style: "postgres",
			want:  "SELECT $1",
		},
		{
			name:  "postgres native placeholder boundary rejects ident suffix",
			query: "SELECT $1abc, $1foo, $1_ , $1, ?",
			style: "postgres",
			want:  "SELECT $1abc, $1foo, $1_ , $1, $2",
		},
		{
			name:  "sqlserver native placeholder boundary rejects ident suffix",
			query: "SELECT @p1x, @p1_, @p1, ?",
			style: "sqlserver",
			want:  "SELECT @p1x, @p1_, @p1, @p2",
		},
		{
			name:  "postgres jsonb bare operator with E string preserved",
			query: "SELECT data ? E'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? E'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with lowercase e string preserved",
			query: "SELECT data ? e'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? e'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with U& string preserved",
			query: "SELECT data ? U&'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? U&'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with lowercase u& string preserved",
			query: "SELECT data ? u&'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? u&'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with N string preserved",
			query: "SELECT data ? N'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? N'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with line comment before literal",
			query: "SELECT data ? -- comment\n 'key' FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? -- comment\n 'key' FROM t WHERE id = $1",
		},
		{
			name:  "postgres jsonb bare operator with block comment before dollar literal",
			query: "SELECT data ? /* comment */ $tag$key$tag$ FROM t WHERE id = ?",
			style: "postgres",
			want:  "SELECT data ? /* comment */ $tag$key$tag$ FROM t WHERE id = $1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RewritePlaceholders(tc.query, tc.style); got != tc.want {
				t.Fatalf("RewritePlaceholders() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRewritePlaceholdersWithMode(t *testing.T) {
	ambiguous := []string{
		"SELECT data ?| ARRAY['a'] FROM t WHERE id = ?",
		"SELECT data ?& ARRAY['a'] FROM t WHERE id = ?",
		"SELECT data ? 'key' FROM t WHERE id = ?",
		"SELECT data ? $$key$$ FROM t WHERE id = ?",
		"SELECT data ? E'key' FROM t WHERE id = ?",
		"SELECT data ? e'key' FROM t WHERE id = ?",
		"SELECT data ? U&'key' FROM t WHERE id = ?",
		"SELECT data ? -- comment\n 'key' FROM t WHERE id = ?",
		"SELECT data ? /* comment */ $tag$key$tag$ FROM t WHERE id = ?",
	}
	for _, query := range ambiguous {
		got, err := RewritePlaceholdersWithMode(query, "postgres", PlaceholderModeStrict)
		if !errors.Is(err, ErrAmbiguousJSONBOperator) {
			t.Fatalf("RewritePlaceholdersWithMode(strict, %q) err = %v, want ErrAmbiguousJSONBOperator", query, err)
		}
		if got != query {
			t.Fatalf("RewritePlaceholdersWithMode(strict, %q) = %q, want original query", query, got)
		}
		got, err = RewritePlaceholdersWithMode(query, "postgres", PlaceholderModeDefault)
		if err != nil {
			t.Fatalf("RewritePlaceholdersWithMode(default, %q) err = %v", query, err)
		}
		if got != RewritePlaceholders(query, "postgres") {
			t.Fatalf("RewritePlaceholdersWithMode(default, %q) = %q, want %q", query, got, RewritePlaceholders(query, "postgres"))
		}
	}

	got, err := RewritePlaceholdersWithMode("SELECT * FROM t WHERE a = ? AND b = ?", "postgres", PlaceholderModeStrict)
	if err != nil || got != "SELECT * FROM t WHERE a = $1 AND b = $2" {
		t.Fatalf("RewritePlaceholdersWithMode(strict safe) = (%q, %v)", got, err)
	}
	got, err = RewritePlaceholdersWithMode("SELECT ?", "sqlserver", PlaceholderModeStrict)
	if err != nil || got != "SELECT @p1" {
		t.Fatalf("RewritePlaceholdersWithMode(strict sqlserver) = (%q, %v)", got, err)
	}
	got, err = RewritePlaceholdersWithMode("SELECT ?", "mysql", PlaceholderModeStrict)
	if err != nil || got != "SELECT ?" {
		t.Fatalf("RewritePlaceholdersWithMode(strict mysql) = (%q, %v)", got, err)
	}
}

func TestValidatePlaceholders(t *testing.T) {
	okCases := []struct {
		name    string
		query   string
		dialect string
		argc    int
	}{
		{name: "postgres native", query: "SELECT * FROM t WHERE a = $1 AND b = $2", dialect: "postgres", argc: 2},
		{name: "postgres repeated native", query: "SELECT $1, $1", dialect: "postgres", argc: 1},
		{name: "postgres question", query: "SELECT '?' AS q, ? FROM t", dialect: "postgres", argc: 1},
		{name: "postgres jsonb operators", query: "SELECT data ? 'k', data ?| ARRAY['x'] FROM t WHERE id = ?", dialect: "postgres", argc: 1},
		{name: "sqlserver native", query: "SELECT @p1, @p2", dialect: "sqlserver", argc: 2},
		{name: "sqlserver question", query: "SELECT ?, ?", dialect: "mssql", argc: 2},
		{name: "no placeholders", query: "SELECT 1", dialect: "mysql", argc: 0},
		{name: "tdengine escaped question", query: `SELECT \? FROM t WHERE a = ?`, dialect: "tdengine", argc: 1},
	}
	for _, tc := range okCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidatePlaceholders(tc.query, tc.dialect, tc.argc); err != nil {
				t.Fatalf("ValidatePlaceholders() = %v, want nil", err)
			}
		})
	}

	errCases := []struct {
		name    string
		query   string
		dialect string
		argc    int
		want    error
	}{
		{name: "mixed postgres", query: "SELECT $1, ?", dialect: "postgres", argc: 2, want: ErrMixedPlaceholders},
		{name: "mixed sqlserver", query: "SELECT @p1, ?", dialect: "sqlserver", argc: 2, want: ErrMixedPlaceholders},
		{name: "mismatch too few", query: "SELECT ?, ?", dialect: "postgres", argc: 1, want: ErrParamCountMismatch},
		{name: "mismatch too many", query: "SELECT $1", dialect: "postgres", argc: 2, want: ErrParamCountMismatch},
		{name: "mismatch none", query: "SELECT 1", dialect: "mysql", argc: 1, want: ErrParamCountMismatch},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePlaceholders(tc.query, tc.dialect, tc.argc)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ValidatePlaceholders() = %v, want errors.Is %v", err, tc.want)
			}
		})
	}
}

func TestCountPlaceholdersNativeAndLexer(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		dialect string
		want    int
	}{
		{name: "postgres max native plus question", query: "SELECT $1, $3, $3, ?", dialect: "postgres", want: 4},
		{name: "postgres invalid native", query: "SELECT $0, $a, $, foo$1", dialect: "postgres", want: 0},
		{name: "postgres native boundary suffix", query: "SELECT $1abc, $1foo, $1_, $2 FROM t", dialect: "postgres", want: 2},
		{name: "postgres jsonb operators", query: "SELECT data ?| ARRAY['a'], data ?& ARRAY['b'], data ? 'k', data ? $$k$$, ?", dialect: "postgres", want: 1},
		{name: "postgres only jsonb literal", query: "SELECT ? 'k'", dialect: "postgres", want: 0},
		{name: "sqlserver native plus question", query: "SELECT @p1, @p2, ?", dialect: "sqlserver", want: 3},
		{name: "sqlserver uppercase and invalid", query: "SELECT @P2, @p0, @p, @@p7, foo@p8", dialect: "sqlserver", want: 2},
		{name: "sqlserver native boundary suffix", query: "SELECT @p1x, @p1_, @p3 FROM t", dialect: "sqlserver", want: 3},
		{name: "tdengine escapes", query: `SELECT 'it\'s ?', 'a\\', 'x\?' FROM t WHERE a = ? AND b = \?`, dialect: "tdengine", want: 1},
		{name: "iotdb escapes", query: `SELECT 'it\'s ?', 'a\\', 'x\?' FROM t WHERE a = ? AND b = \?`, dialect: "iotdb", want: 1},
		{name: "tdengine trailing backslash", query: `SELECT ? \`, dialect: "tdengine", want: 1},
		{name: "mysql literal question", query: `SELECT \?`, dialect: "mysql", want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CountPlaceholders(tc.query, tc.dialect); got != tc.want {
				t.Fatalf("CountPlaceholders(%q, %q) = %d, want %d", tc.query, tc.dialect, got, tc.want)
			}
		})
	}
}

func TestHasTopLevelKeyword(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		keyword string
		dialect string
		want    bool
	}{
		{name: "limit top level", query: "SELECT * FROM t LIMIT 10", keyword: "LIMIT", want: true},
		{name: "limit nested", query: "SELECT * FROM (SELECT 1 LIMIT 1) x", keyword: "LIMIT", want: false},
		{name: "limit in string", query: "SELECT 'LIMIT' FROM t", keyword: "LIMIT", want: false},
		{name: "offset top level", query: "SELECT * FROM t OFFSET 5", keyword: "OFFSET", want: true},
		{name: "union top level", query: "SELECT id FROM a UNION SELECT id FROM b", keyword: "UNION", want: true},
		{name: "union nested", query: "SELECT * FROM (SELECT 1 UNION SELECT 2) x", keyword: "UNION", want: false},
		{name: "union all multiword", query: "SELECT 1 UNION ALL SELECT 2", keyword: "UNION ALL", want: true},
		{name: "partition by top level", query: "SELECT * FROM t PARTITION BY id", keyword: "PARTITION BY", want: true},
		{name: "partition by with comment", query: "SELECT * FROM t PARTITION /* c */ BY id", keyword: "PARTITION BY", dialect: "postgres", want: true},
		{name: "partition by nested", query: "SELECT * FROM (SELECT * FROM t PARTITION BY id) x", keyword: "PARTITION BY", want: false},
		{name: "partition non matching", query: "SELECT * FROM t PARTITION x BY id", keyword: "PARTITION BY", want: false},
		{name: "partition comma between words", query: "SELECT PARTITION, BY FROM t", keyword: "PARTITION BY", want: false},
		{name: "partition at end", query: "SELECT PARTITION", keyword: "PARTITION BY", want: false},
		{name: "multiword continue after mismatch", query: "SELECT ORDER x BY ORDER BY id", keyword: "ORDER BY", want: true},
		{name: "single word prefix mismatch", query: "SELECT LIMIT_X FROM t LIMIT 1", keyword: "LIMIT", want: true},
		{name: "empty keyword", query: "SELECT 1", keyword: "   ", want: false},
		{name: "line comment", query: "SELECT 1 -- LIMIT\nFROM t", keyword: "LIMIT", want: false},
		{name: "line comment no newline", query: "SELECT 1 -- LIMIT", keyword: "LIMIT", want: false},
		{name: "mysql hash comment", query: "SELECT 1 # LIMIT\nFROM t", keyword: "LIMIT", dialect: "mysql", want: false},
		{name: "mysql hash comment no newline", query: "SELECT 1 # LIMIT", keyword: "LIMIT", dialect: "mysql", want: false},
		{name: "block comment", query: "SELECT 1 /* LIMIT */ FROM t", keyword: "LIMIT", want: false},
		{name: "nested unclosed block comment", query: "SELECT 1 /* /* */ /* */ LIMIT 1", keyword: "LIMIT", dialect: "postgres", want: false},
		{name: "postgres dollar quote", query: "SELECT $$ LIMIT $$ FROM t", keyword: "LIMIT", dialect: "postgres", want: false},
		{name: "postgres dollar param", query: "SELECT $1 FROM t LIMIT 1", keyword: "LIMIT", dialect: "postgres", want: true},
		{name: "bracket identifier", query: "SELECT [LIMIT] FROM t", keyword: "LIMIT", dialect: "sqlserver", want: false},
		{name: "backtick identifier", query: "SELECT `LIMIT` FROM t", keyword: "LIMIT", dialect: "mysql", want: false},
		{name: "unmatched right paren", query: "SELECT ) LIMIT 1", keyword: "LIMIT", want: true},
		{name: "case insensitive", query: "select * from t limit 1", keyword: "LIMIT", want: true},
		{name: "unclosed comment between words", query: "SELECT ORDER /* unclosed", keyword: "ORDER BY", want: false},
		{name: "non ident after first word", query: "SELECT ORDER , BY", keyword: "ORDER BY", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasTopLevelKeyword(tc.query, tc.keyword, tc.dialect); got != tc.want {
				t.Fatalf("HasTopLevelKeyword(%q, %q, %q) = %v, want %v", tc.query, tc.keyword, tc.dialect, got, tc.want)
			}
		})
	}
}

func TestBuildCountQueryDialects(t *testing.T) {
	query := "SELECT * FROM users ORDER BY id"
	wantWrapped := "SELECT COUNT(*) FROM (SELECT * FROM users\n) x"
	for _, dialect := range []string{"", "postgres", "mysql", "sqlite", "sqlite3", "clickhouse", "tdengine", "iotdb", "oracle"} {
		if got := BuildCountQuery(query, dialect); got != wantWrapped {
			t.Fatalf("BuildCountQuery(%q) = %q, want %q", dialect, got, wantWrapped)
		}
	}
	for _, dialect := range []string{"sqlserver", "mssql", "mssqlserver"} {
		if got := BuildCountQuery(query, dialect); got != wantWrapped {
			t.Fatalf("BuildCountQuery(%q) = %q, want %q", dialect, got, wantWrapped)
		}
	}
}

func TestBlockCommentClosedAndDialectHelpers(t *testing.T) {
	if end, closed := scanBlockCommentClosed("/* /* */ */", 0, "postgres"); end != len("/* /* */ */") || !closed {
		t.Fatalf("scanBlockCommentClosed(closed nested) = (%d, %v)", end, closed)
	}
	if end, closed := scanBlockCommentClosed("/* /* */ /* */", 0, "postgres"); end != len("/* /* */ /* */") || closed {
		t.Fatalf("scanBlockCommentClosed(unclosed nested ending */) = (%d, %v)", end, closed)
	}
	if end, closed := scanBlockCommentClosed("/* /* */", 0, "mysql"); end != len("/* /* */") || !closed {
		t.Fatalf("scanBlockCommentClosed(non-nested) = (%d, %v)", end, closed)
	}
	if !isTDengineOrIoTDBDialect("TDengine") || !isTDengineOrIoTDBDialect("iotdb") || isTDengineOrIoTDBDialect("postgres") {
		t.Fatal("isTDengineOrIoTDBDialect mismatch")
	}
}

func TestHasPaginationClause(t *testing.T) {
	cases := []struct {
		name    string
		query   string
		dialect string
		clause  string
		found   bool
	}{
		{name: "limit", query: "SELECT * FROM t LIMIT 10", clause: "LIMIT", found: true},
		{name: "limit before offset", query: "SELECT * FROM t LIMIT 10 OFFSET 5", clause: "LIMIT", found: true},
		{name: "offset", query: "SELECT * FROM t OFFSET 5", clause: "OFFSET", found: true},
		{name: "offset before fetch", query: "SELECT * FROM t ORDER BY id OFFSET 5 ROWS FETCH NEXT 10 ROWS ONLY", dialect: "sqlserver", clause: "OFFSET", found: true},
		{name: "fetch", query: "SELECT * FROM t FETCH FIRST 10 ROWS ONLY", clause: "FETCH", found: true},
		{name: "top", query: "SELECT TOP 10 * FROM t", dialect: "sqlserver", clause: "TOP", found: true},
		{name: "slimit", query: "SELECT * FROM t SLIMIT 10", clause: "SLIMIT", found: true},
		{name: "soffset", query: "SELECT * FROM t SOFFSET 5", clause: "SOFFSET", found: true},
		{name: "nested ignored", query: "SELECT * FROM (SELECT 1 LIMIT 1) x"},
		{name: "string ignored", query: "SELECT 'LIMIT' FROM t"},
		{name: "line comment ignored", query: "SELECT 1 -- LIMIT\nFROM t"},
		{name: "block comment ignored", query: "SELECT 1 /* LIMIT */ FROM t"},
		{name: "mysql hash comment ignored", query: "SELECT 1 # LIMIT\nFROM t", dialect: "mysql"},
		{name: "postgres dollar quote ignored", query: "SELECT $$ LIMIT $$ FROM t", dialect: "postgres"},
		{name: "bracket identifier ignored", query: "SELECT [LIMIT] FROM t", dialect: "sqlserver"},
		{name: "backtick identifier ignored", query: "SELECT `LIMIT` FROM t", dialect: "mysql"},
		{name: "identifier prefix not matched", query: "SELECT LIMIT_X FROM t"},
		{name: "unclosed comment ignored", query: "SELECT 1 /* LIMIT", dialect: "postgres"},
		{name: "none", query: "SELECT * FROM t WHERE id = ?"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clause, found := HasPaginationClause(tc.query, tc.dialect)
			if clause != tc.clause || found != tc.found {
				t.Fatalf("HasPaginationClause(%q, %q) = (%q, %v), want (%q, %v)", tc.query, tc.dialect, clause, found, tc.clause, tc.found)
			}
		})
	}
}

func TestTDengineIoTDBEscapingConsistency(t *testing.T) {
	cases := []struct {
		name         string
		query        string
		wantNorm     string
		wantCount    int
		wantOrderBy  bool
		wantStripped string
	}{
		{
			name:         "escaped question literal",
			query:        `SELECT \? FROM t WHERE a = ?`,
			wantNorm:     `SELECT \? FROM t WHERE a = ?`,
			wantCount:    1,
			wantStripped: `SELECT \? FROM t WHERE a = ?`,
		},
		{
			name:         "escaped question with trailing comment and semicolon",
			query:        `SELECT \? FROM t; -- tail`,
			wantNorm:     `SELECT \? FROM t`,
			wantCount:    0,
			wantStripped: `SELECT \? FROM t; -- tail`,
		},
		{
			name:         "single quote escaped quote hides question and order by",
			query:        `SELECT 'it\'s ? ORDER BY x' FROM t WHERE a = ?`,
			wantNorm:     `SELECT 'it\'s ? ORDER BY x' FROM t WHERE a = ?`,
			wantCount:    1,
			wantStripped: `SELECT 'it\'s ? ORDER BY x' FROM t WHERE a = ?`,
		},
		{
			name:         "single quote escaped backslash hides question",
			query:        `SELECT 'a\\?' FROM t WHERE a = ? ORDER BY id`,
			wantNorm:     `SELECT 'a\\?' FROM t WHERE a = ? ORDER BY id`,
			wantCount:    1,
			wantOrderBy:  true,
			wantStripped: `SELECT 'a\\?' FROM t WHERE a = ?`,
		},
		{
			name:         "line comment hides question and order by",
			query:        "SELECT ? -- ? ORDER BY x\nFROM t ORDER BY id",
			wantNorm:     "SELECT ? -- ? ORDER BY x\nFROM t ORDER BY id",
			wantCount:    1,
			wantOrderBy:  true,
			wantStripped: "SELECT ? -- ? ORDER BY x\nFROM t",
		},
		{
			name:         "block comment hides question and order by",
			query:        "SELECT /* ? ORDER BY x */ ? FROM t ORDER BY id",
			wantNorm:     "SELECT /* ? ORDER BY x */ ? FROM t ORDER BY id",
			wantCount:    1,
			wantOrderBy:  true,
			wantStripped: "SELECT /* ? ORDER BY x */ ? FROM t",
		},
		{
			name:         "double quote boundary hides question and order by",
			query:        `SELECT "ORDER BY ?" FROM t WHERE a = ?`,
			wantNorm:     `SELECT "ORDER BY ?" FROM t WHERE a = ?`,
			wantCount:    1,
			wantStripped: `SELECT "ORDER BY ?" FROM t WHERE a = ?`,
		},
		{
			name:         "backtick boundary hides question and order by",
			query:        "SELECT `ORDER BY ?` FROM t WHERE a = ?",
			wantNorm:     "SELECT `ORDER BY ?` FROM t WHERE a = ?",
			wantCount:    1,
			wantStripped: "SELECT `ORDER BY ?` FROM t WHERE a = ?",
		},
		{
			name:         "combined escapes comments and order by",
			query:        "SELECT 'it\\'s ? ORDER BY x' FROM t WHERE a = \\? -- ORDER BY c\nORDER BY id",
			wantNorm:     "SELECT 'it\\'s ? ORDER BY x' FROM t WHERE a = \\? -- ORDER BY c\nORDER BY id",
			wantCount:    0,
			wantOrderBy:  true,
			wantStripped: "SELECT 'it\\'s ? ORDER BY x' FROM t WHERE a = \\? -- ORDER BY c",
		},
	}
	for _, dialect := range []string{"tdengine", "iotdb"} {
		for _, tc := range cases {
			t.Run(dialect+"/"+tc.name, func(t *testing.T) {
				if got := NormalizeSQLWithDialect(tc.query, dialect); got != tc.wantNorm {
					t.Fatalf("NormalizeSQLWithDialect() = %q, want %q", got, tc.wantNorm)
				}
				if got := CountPlaceholders(tc.query, dialect); got != tc.wantCount {
					t.Fatalf("CountPlaceholders() = %d, want %d", got, tc.wantCount)
				}
				if got := RewritePlaceholders(tc.query, dialect); got != tc.query {
					t.Fatalf("RewritePlaceholders() = %q, want unchanged %q", got, tc.query)
				}
				if got := StripTopLevelOrderBy(tc.query, dialect); got != tc.wantStripped {
					t.Fatalf("StripTopLevelOrderBy() = %q, want %q", got, tc.wantStripped)
				}
				if got := HasTopLevelOrderBy(tc.query, dialect); got != tc.wantOrderBy {
					t.Fatalf("HasTopLevelOrderBy() = %v, want %v", got, tc.wantOrderBy)
				}
			})
		}
	}
}

func TestErrorIdentityWithDBErr(t *testing.T) {
	cases := []struct {
		name string
		got  error
		want error
	}{
		{name: "mixed", got: ErrMixedPlaceholders, want: dberr.ErrMixedPlaceholders},
		{name: "placeholder mismatch", got: ErrPlaceholderMismatch, want: dberr.ErrPlaceholderMismatch},
		{name: "param count mismatch", got: ErrParamCountMismatch, want: dberr.ErrPlaceholderMismatch},
		{name: "unsupported pagination", got: ErrUnsupportedPagination, want: dberr.ErrUnsupportedPagination},
		{name: "empty sql", got: ErrEmptySQL, want: dberr.ErrEmptySQL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("error identity mismatch: got %v, want %v", tc.got, tc.want)
			}
			if !errors.Is(tc.got, tc.want) {
				t.Fatalf("errors.Is(%v, %v) = false", tc.got, tc.want)
			}
		})
	}
	if ErrParamCountMismatch != ErrPlaceholderMismatch {
		t.Fatal("ErrParamCountMismatch and ErrPlaceholderMismatch must be identical")
	}
}

func TestRewritePlaceholdersJSONBBoundary(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "double pipe is not jsonb operator",
			query: "SELECT data ?|| ARRAY['a'] FROM t WHERE id = ?",
			want:  "SELECT data $1|| ARRAY['a'] FROM t WHERE id = $2",
		},
		{
			name:  "double amp is not jsonb operator",
			query: "SELECT data ?&& ARRAY['a'] FROM t WHERE id = ?",
			want:  "SELECT data $1&& ARRAY['a'] FROM t WHERE id = $2",
		},
		{
			name:  "operator followed by pipe is placeholder",
			query: "SELECT data ?||? FROM t",
			want:  "SELECT data $1||$2 FROM t",
		},
		{
			name:  "operator followed by amp is placeholder",
			query: "SELECT data ?&&? FROM t",
			want:  "SELECT data $1&&$2 FROM t",
		},
		{
			name:  "question pipe at end is jsonb operator",
			query: "SELECT data ?|",
			want:  "SELECT data ?|",
		},
		{
			name:  "question amp at end is jsonb operator",
			query: "SELECT data ?&",
			want:  "SELECT data ?&",
		},
		{
			name:  "question pipe with space is jsonb operator",
			query: "SELECT data ?| ARRAY['a'], ?",
			want:  "SELECT data ?| ARRAY['a'], $1",
		},
		{
			name:  "question amp with space is jsonb operator",
			query: "SELECT data ?& ARRAY['a'], ?",
			want:  "SELECT data ?& ARRAY['a'], $1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RewritePlaceholders(tc.query, "postgres"); got != tc.want {
				t.Fatalf("RewritePlaceholders(%q) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}

	strictCases := []string{
		"SELECT data ?|| ARRAY['a'] FROM t WHERE id = ?",
		"SELECT data ?&& ARRAY['a'] FROM t WHERE id = ?",
	}
	strictWant := []string{
		"SELECT data $1|| ARRAY['a'] FROM t WHERE id = $2",
		"SELECT data $1&& ARRAY['a'] FROM t WHERE id = $2",
	}
	for i, query := range strictCases {
		got, err := RewritePlaceholdersWithMode(query, "postgres", PlaceholderModeStrict)
		if err != nil {
			t.Fatalf("RewritePlaceholdersWithMode(strict, %q) error = %v", query, err)
		}
		if got != strictWant[i] {
			t.Fatalf("RewritePlaceholdersWithMode(strict, %q) = %q, want %q", query, got, strictWant[i])
		}
	}
	for _, query := range []string{"SELECT data ?|", "SELECT data ?&"} {
		if _, err := RewritePlaceholdersWithMode(query, "postgres", PlaceholderModeStrict); !errors.Is(err, ErrAmbiguousJSONBOperator) {
			t.Fatalf("RewritePlaceholdersWithMode(strict, %q) err = %v, want ErrAmbiguousJSONBOperator", query, err)
		}
	}
	countCases := []struct {
		query string
		want  int
	}{
		{query: "SELECT data ?|| ARRAY['a'] FROM t WHERE id = ?", want: 2},
		{query: "SELECT data ?&& ARRAY['a'] FROM t WHERE id = ?", want: 2},
		{query: "SELECT data ?|", want: 0},
		{query: "SELECT data ?&", want: 0},
		{query: "SELECT data ?| ARRAY['a'] FROM t WHERE id = ?", want: 1},
		{query: "SELECT data ?& ARRAY['a'] FROM t WHERE id = ?", want: 1},
	}
	for _, tc := range countCases {
		if got := CountPlaceholders(tc.query, "postgres"); got != tc.want {
			t.Fatalf("CountPlaceholders(%q) = %d, want %d", tc.query, got, tc.want)
		}
	}
}

func TestHasPaginationClauseContextAndLocks(t *testing.T) {
	posCases := []struct {
		name    string
		query   string
		dialect string
		clause  string
	}{
		{name: "limit", query: "SELECT * FROM t LIMIT 10", clause: "LIMIT"},
		{name: "limit offset", query: "SELECT * FROM t LIMIT 10 OFFSET 5", clause: "LIMIT"},
		{name: "offset only", query: "SELECT * FROM t OFFSET 5", clause: "OFFSET"},
		{name: "limit placeholders", query: "SELECT * FROM t WHERE a = ? LIMIT ?", clause: "LIMIT"},
		{name: "offset placeholder", query: "SELECT * FROM t WHERE a = ? OFFSET ?", clause: "OFFSET"},
		{name: "no from", query: "SELECT 1 LIMIT 1", clause: "LIMIT"},
		{name: "paren expression before limit", query: "SELECT (1 + 2) LIMIT 1", clause: "LIMIT"},
		{name: "in list before limit", query: "SELECT * FROM t WHERE id IN (1, 2) LIMIT 10", clause: "LIMIT"},
		{name: "string before limit", query: "SELECT * FROM t WHERE name = 'x' LIMIT 10", clause: "LIMIT"},
		{name: "order desc before limit", query: "SELECT * FROM t WHERE a = 1 ORDER BY id DESC LIMIT 10", clause: "LIMIT"},
		{name: "group having order offset", query: "SELECT * FROM t GROUP BY id HAVING count(*) > 1 ORDER BY id OFFSET 5", clause: "OFFSET"},
		{name: "union limit", query: "SELECT id FROM a UNION SELECT id FROM b LIMIT 5", clause: "LIMIT"},
		{name: "intersect limit", query: "SELECT id FROM a INTERSECT SELECT id FROM b LIMIT 5", clause: "LIMIT"},
		{name: "except limit", query: "SELECT id FROM a EXCEPT SELECT id FROM b LIMIT 5", clause: "LIMIT"},
		{name: "comment tail limit", query: "SELECT * FROM t LIMIT 10 -- tail", clause: "LIMIT"},
		{name: "postgres native arg", query: "SELECT * FROM t LIMIT $1", dialect: "postgres", clause: "LIMIT"},
		{name: "sqlserver native arg", query: "SELECT * FROM t LIMIT @p1", dialect: "sqlserver", clause: "LIMIT"},
		{name: "colon arg", query: "SELECT * FROM t LIMIT :n", clause: "LIMIT"},
		{name: "negative arg", query: "SELECT * FROM t LIMIT -1", clause: "LIMIT"},
		{name: "plus arg", query: "SELECT * FROM t LIMIT +1", clause: "LIMIT"},
		{name: "all arg", query: "SELECT * FROM t LIMIT ALL", clause: "LIMIT"},
		{name: "mysql comma limit", query: "SELECT * FROM t LIMIT 10, 20", clause: "LIMIT"},
		{name: "unique before offset", query: "SELECT DISTINCT name FROM t OFFSET 1", clause: "OFFSET"},
		{name: "fetch first", query: "SELECT * FROM t FETCH FIRST 10 ROWS ONLY", clause: "FETCH"},
		{name: "offset fetch next", query: "SELECT * FROM t ORDER BY id OFFSET 5 ROWS FETCH NEXT 10 ROWS ONLY", dialect: "sqlserver", clause: "OFFSET"},
		{name: "top", query: "SELECT TOP 10 * FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "top distinct paren", query: "SELECT DISTINCT TOP (10) id FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "top percent ties", query: "SELECT TOP 10 PERCENT WITH TIES * FROM t", dialect: "mssql", clause: "TOP"},
		{name: "top question arg", query: "SELECT TOP ? * FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "top dollar arg", query: "SELECT TOP $1 * FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "top at arg", query: "SELECT TOP @n * FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "top colon arg", query: "SELECT TOP :n * FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "top decimal", query: "SELECT TOP 10.5 * FROM t", dialect: "sqlserver", clause: "TOP"},
		{name: "slimit", query: "SELECT * FROM t SLIMIT 10", clause: "SLIMIT"},
		{name: "soffset", query: "SELECT * FROM t SOFFSET 5", clause: "SOFFSET"},
		{name: "for update", query: "SELECT * FROM t FOR UPDATE", clause: "FOR UPDATE"},
		{name: "for share", query: "SELECT * FROM t FOR SHARE", clause: "FOR SHARE"},
		{name: "for update skip locked", query: "SELECT * FROM t FOR UPDATE SKIP LOCKED", clause: "FOR UPDATE"},
		{name: "for no key update", query: "SELECT * FROM t FOR NO KEY UPDATE", clause: "FOR NO KEY UPDATE"},
		{name: "for key share", query: "SELECT * FROM t FOR KEY SHARE", clause: "FOR KEY SHARE"},
		{name: "lock in share mode", query: "SELECT * FROM t LOCK IN SHARE MODE", dialect: "mysql", clause: "LOCK IN SHARE MODE"},
		{name: "option", query: "SELECT * FROM t OPTION (RECOMPILE)", dialect: "sqlserver", clause: "OPTION"},
		{name: "where before for update", query: "SELECT * FROM t WHERE id = ? FOR UPDATE", clause: "FOR UPDATE"},
		{name: "limit before lock", query: "SELECT * FROM t LIMIT 10 FOR UPDATE", clause: "LIMIT"},
		{name: "lock precedes pagination", query: "SELECT * FROM t FOR UPDATE LIMIT 10", clause: "FOR UPDATE"},
		{name: "quoted double identifier", query: `SELECT "LIMIT" FROM t`, clause: ""},
		{name: "mysql hash tail no newline", query: "SELECT 1 # LIMIT", dialect: "mysql", clause: ""},
		{name: "quoted keyword value", query: "SELECT 'OFFSET' FROM t", clause: ""},
	}
	for _, tc := range posCases {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			clause, found := HasPaginationClause(tc.query, tc.dialect)
			if tc.clause == "" {
				if found || clause != "" {
					t.Fatalf("HasPaginationClause(%q, %q) = (%q, %v), want no hit", tc.query, tc.dialect, clause, found)
				}
				return
			}
			if !found || clause != tc.clause {
				t.Fatalf("HasPaginationClause(%q, %q) = (%q, %v), want (%q, true)", tc.query, tc.dialect, clause, found, tc.clause)
			}
		})
	}

	noHitCases := []struct {
		name    string
		query   string
		dialect string
	}{
		{name: "qualified offset", query: "SELECT t.offset FROM t"},
		{name: "as limit alias", query: "SELECT id AS limit FROM t"},
		{name: "select top column", query: "SELECT top FROM t"},
		{name: "select top column sqlserver", query: "SELECT top FROM t", dialect: "sqlserver"},
		{name: "select fetch column", query: "SELECT fetch FROM t"},
		{name: "cte top name", query: "WITH top AS (SELECT 1) SELECT * FROM top"},
		{name: "cte top name sqlserver", query: "WITH top AS (SELECT 1) SELECT * FROM top", dialect: "sqlserver"},
		{name: "qualified table top", query: "SELECT * FROM root.sg.top"},
		{name: "qualified table top sqlserver", query: "SELECT * FROM root.sg.top", dialect: "sqlserver"},
		{name: "select limit column", query: "SELECT limit FROM t"},
		{name: "select offset column", query: "SELECT offset FROM t"},
		{name: "select slimit column", query: "SELECT slimit FROM t"},
		{name: "select soffset column", query: "SELECT soffset FROM t"},
		{name: "as offset alias", query: "SELECT id AS offset FROM t"},
		{name: "where offset lhs", query: "SELECT * FROM t WHERE offset = 1"},
		{name: "where limit rhs", query: "SELECT * FROM t WHERE a = limit"},
		{name: "where limit comparison", query: "SELECT * FROM t WHERE limit > 1"},
		{name: "where offset and", query: "SELECT * FROM t WHERE a = offset AND b = 1"},
		{name: "width offset", query: "SELECT * FROM t WHERE width(offset) > 1"},
		{name: "order by limit", query: "SELECT * FROM t ORDER BY limit"},
		{name: "order by offset", query: "SELECT * FROM t ORDER BY offset"},
		{name: "group by offset", query: "SELECT * FROM t GROUP BY offset"},
		{name: "having offset", query: "SELECT * FROM t HAVING offset > 0"},
		{name: "from comma limit table", query: "SELECT * FROM t, limit"},
		{name: "join offset table", query: "SELECT * FROM t JOIN offset ON t.id = offset.id"},
		{name: "cte limit name", query: "WITH limit AS (SELECT 1) SELECT * FROM limit"},
		{name: "nested select limit", query: "SELECT * FROM (SELECT 1 LIMIT 1) x"},
		{name: "nested select top", query: "SELECT * FROM (SELECT TOP 10 * FROM t) x", dialect: "sqlserver"},
		{name: "top non sqlserver", query: "SELECT TOP 10 * FROM t"},
		{name: "top postgres", query: "SELECT TOP 10 * FROM t", dialect: "postgres"},
		{name: "top after all", query: "SELECT ALL TOP 10 * FROM t", dialect: "sqlserver"},
		{name: "top distinct without select", query: "DISTINCT TOP 10 * FROM t", dialect: "sqlserver"},
		{name: "top after all distinct", query: "SELECT ALL DISTINCT TOP 10 * FROM t", dialect: "sqlserver"},
		{name: "top comma", query: "SELECT top, id FROM t", dialect: "sqlserver"},
		{name: "top alias", query: "SELECT top AS x FROM t", dialect: "sqlserver"},
		{name: "top string arg", query: "SELECT TOP 'x' * FROM t", dialect: "sqlserver"},
		{name: "top plus arg", query: "SELECT TOP +10 * FROM t", dialect: "sqlserver"},
		{name: "top alpha arg", query: "SELECT TOP x * FROM t", dialect: "sqlserver"},
		{name: "top missing arg", query: "SELECT TOP", dialect: "sqlserver"},
		{name: "top at start", query: "TOP 10 * FROM t", dialect: "sqlserver"},
		{name: "top after plus", query: "SELECT + TOP 10 * FROM t", dialect: "sqlserver"},
		{name: "top qualified column", query: "SELECT t.top FROM t", dialect: "sqlserver"},
		{name: "top from conflict", query: "SELECT * FROM TOP 10", dialect: "sqlserver"},
		{name: "qualified fetch", query: "SELECT t.fetch FROM t"},
		{name: "fetch projection", query: "SELECT fetch FIRST FROM t"},
		{name: "fetch where", query: "SELECT * FROM t WHERE fetch FIRST"},
		{name: "fetch missing", query: "SELECT * FROM t FETCH"},
		{name: "fetch punct next", query: "SELECT * FROM t FETCH ("},
		{name: "fetch wrong next", query: "SELECT * FROM t FETCH LAST"},
		{name: "limit missing arg", query: "SELECT * FROM t LIMIT"},
		{name: "limit punct next", query: "SELECT * FROM t LIMIT ("},
		{name: "limit string next", query: "SELECT * FROM t LIMIT '10'"},
		{name: "limit clause word next", query: "SELECT * FROM t LIMIT FROM"},
		{name: "limit after plus", query: "SELECT + LIMIT 1"},
		{name: "limit before union", query: "SELECT limit UNION SELECT 1"},
		{name: "limit dot after", query: "SELECT * FROM t LIMIT.1"},
		{name: "limit only projection", query: "SELECT limit"},
		{name: "for not lock", query: "SELECT * FROM t FOR something"},
		{name: "for punct", query: "SELECT * FROM t FOR (x)"},
		{name: "for no key wrong", query: "SELECT * FROM t FOR NO KEY DELETE"},
		{name: "for key wrong", query: "SELECT * FROM t FOR KEY UPDATE"},
		{name: "for alias", query: "SELECT * FROM t AS for UPDATE"},
		{name: "for projection", query: "SELECT for UPDATE"},
		{name: "lock missing", query: "SELECT lock FROM t"},
		{name: "lock wrong", query: "SELECT * FROM t LOCK IN EXCLUSIVE MODE"},
		{name: "lock alias", query: "SELECT * FROM t AS lock IN SHARE MODE"},
		{name: "option projection", query: "SELECT option (x) FROM t"},
		{name: "option where", query: "SELECT * FROM t WHERE option (x)"},
		{name: "option no paren", query: "SELECT * FROM t OPTION x"},
		{name: "option dot", query: "SELECT * FROM t option.x"},
	}
	for _, tc := range noHitCases {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			if clause, found := HasPaginationClause(tc.query, tc.dialect); found {
				t.Fatalf("HasPaginationClause(%q, %q) = (%q, true), want no hit", tc.query, tc.dialect, clause)
			}
		})
	}
}

func TestHasTopLevelKeywordContext(t *testing.T) {
	cases := []struct {
		query   string
		keyword string
		dialect string
		want    bool
	}{
		{query: "SELECT t.offset FROM t", keyword: "OFFSET", want: false},
		{query: "SELECT id AS limit FROM t", keyword: "LIMIT", want: false},
		{query: "SELECT top FROM t", keyword: "TOP", dialect: "sqlserver", want: false},
		{query: "SELECT fetch FROM t", keyword: "FETCH", want: false},
		{query: "WITH top AS (SELECT 1) SELECT * FROM top", keyword: "TOP", dialect: "sqlserver", want: false},
		{query: "SELECT * FROM root.sg.top", keyword: "TOP", dialect: "sqlserver", want: false},
		{query: "SELECT * FROM t LIMIT 10", keyword: "LIMIT", want: true},
		{query: "SELECT TOP 10 * FROM t", keyword: "TOP", dialect: "sqlserver", want: true},
		{query: "SELECT * FROM t FETCH FIRST 1 ROWS ONLY", keyword: "FETCH", want: true},
		{query: "SELECT * FROM t SLIMIT 1", keyword: "SLIMIT", want: true},
		{query: "SELECT * FROM t SOFFSET 1", keyword: "SOFFSET", want: true},
	}
	for _, tc := range cases {
		if got := HasTopLevelKeyword(tc.query, tc.keyword, tc.dialect); got != tc.want {
			t.Fatalf("HasTopLevelKeyword(%q, %q, %q) = %v, want %v", tc.query, tc.keyword, tc.dialect, got, tc.want)
		}
	}
}

func TestPaginationHelperBranches(t *testing.T) {
	if isValidPaginationClauseAt("SELECT 1", 999, "LIMIT", "") {
		t.Fatal("isValidPaginationClauseAt with missing token = true, want false")
	}
	if validTailClausePrev([]topLevelToken{{kind: tokWord, text: "x"}}, 0) {
		t.Fatal("validTailClausePrev idx 0 = true, want false")
	}
	tokens := tokenizeTopLevel("SELECT 1", "")
	if isSelectProjectionPosition(tokens, 1) {
		t.Fatal("isSelectProjectionPosition on literal token = true, want false")
	}
	if !isSelectProjectionPosition([]topLevelToken{{kind: tokWord, text: "LIMIT"}}, 0) {
		t.Fatal("isSelectProjectionPosition before any SELECT = false, want true")
	}
	if isSetOperatorWord("LIMIT") || !isSetOperatorWord("intersect") {
		t.Fatal("isSetOperatorWord mismatch")
	}
	if !tokenWordIs(topLevelToken{kind: tokWord, text: "select"}, "SELECT") {
		t.Fatal("tokenWordIs case-insensitive match failed")
	}
	if tokenWordIs(topLevelToken{kind: tokPunct, text: "SELECT"}, "SELECT") {
		t.Fatal("tokenWordIs should reject non-word token")
	}
	if _, ok := matchForLockClause([]topLevelToken{{kind: tokWord, text: "FOR"}}, 0); ok {
		t.Fatal("matchForLockClause missing next = true, want false")
	}
	if _, ok := matchForLockClause([]topLevelToken{{kind: tokWord, text: "FOR"}, {kind: tokPunct, text: "("}}, 0); ok {
		t.Fatal("matchForLockClause punct next = true, want false")
	}
	if matchLockClause([]topLevelToken{{kind: tokWord, text: "LOCK"}}, 0) {
		t.Fatal("matchLockClause short = true, want false")
	}
	if matchOptionClause([]topLevelToken{{kind: tokWord, text: "OPTION"}}, 0) {
		t.Fatal("matchOptionClause missing next = true, want false")
	}
}

func TestParseDigitsAndLargeNativePlaceholders(t *testing.T) {
	if got := parseDigits("42", 0, 2); got != 42 {
		t.Fatalf("parseDigits(42) = %d", got)
	}
	if got := parseDigits("99999999999999999999", 0, 20); got != 0 {
		t.Fatalf("parseDigits(overflow) = %d, want 0", got)
	}
	maxIntStr := strconv.Itoa(int(^uint(0) >> 1))
	if got := parseDigits(maxIntStr, 0, len(maxIntStr)); got != 0 {
		t.Fatalf("parseDigits(maxInt) = %d, want 0", got)
	}

	cases := []struct {
		name    string
		query   string
		dialect string
		want    string
	}{
		{
			name:    "postgres huge native",
			query:   "SELECT $99999999999999999999, ?",
			dialect: "postgres",
			want:    "SELECT $99999999999999999999, $1",
		},
		{
			name:    "sqlserver huge native",
			query:   "SELECT @p99999999999999999999, ?",
			dialect: "sqlserver",
			want:    "SELECT @p99999999999999999999, @p1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CountPlaceholders(tc.query, tc.dialect); got != 1 {
				t.Fatalf("CountPlaceholders() = %d, want 1", got)
			}
			if got := RewritePlaceholders(tc.query, tc.dialect); got != tc.want {
				t.Fatalf("RewritePlaceholders() = %q, want %q", got, tc.want)
			}
			if err := ValidatePlaceholders(tc.query, tc.dialect, 1); err != nil {
				t.Fatalf("ValidatePlaceholders() = %v", err)
			}
			if strings.Contains(RewritePlaceholders(tc.query, tc.dialect), "-") {
				t.Fatalf("RewritePlaceholders() produced negative placeholder: %q", tc.query)
			}
		})
	}
}

func TestJSONBStrictNonLiteralBareQuestion(t *testing.T) {
	cases := []struct {
		query       string
		wantDefault string
	}{
		{query: "SELECT data ? col FROM t WHERE id = ?", wantDefault: "SELECT data ? col FROM t WHERE id = $1"},
		{query: "SELECT data ? lower(key) FROM t WHERE id = ?", wantDefault: "SELECT data ? lower(key) FROM t WHERE id = $1"},
		{query: "SELECT data ? (key) FROM t WHERE id = ?", wantDefault: "SELECT data ? (key) FROM t WHERE id = $1"},
		{query: "SELECT data ? /* c */ col FROM t WHERE id = ?", wantDefault: "SELECT data ? /* c */ col FROM t WHERE id = $1"},
		{query: "SELECT data ? -- c\n col FROM t WHERE id = ?", wantDefault: "SELECT data ? -- c\n col FROM t WHERE id = $1"},
		{query: "SELECT data ?readTimeout FROM t WHERE id = ?", wantDefault: "SELECT data ?readTimeout FROM t WHERE id = $1"},
		{query: "SELECT data ? \"col\" FROM t WHERE id = ?", wantDefault: "SELECT data ? \"col\" FROM t WHERE id = $1"},
		{query: "SELECT (data) ? col FROM t WHERE id = ?", wantDefault: "SELECT (data) ? col FROM t WHERE id = $1"},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			if got := CountPlaceholders(tc.query, "postgres"); got != 1 {
				t.Fatalf("CountPlaceholders() = %d, want 1", got)
			}
			if got := RewritePlaceholders(tc.query, "postgres"); got != tc.wantDefault {
				t.Fatalf("RewritePlaceholders() = %q, want %q", got, tc.wantDefault)
			}
			if err := ValidatePlaceholders(tc.query, "postgres", 1); err != nil {
				t.Fatalf("ValidatePlaceholders() = %v", err)
			}
			got, err := RewritePlaceholdersWithMode(tc.query, "postgres", PlaceholderModeStrict)
			if !errors.Is(err, ErrAmbiguousJSONBOperator) {
				t.Fatalf("RewritePlaceholdersWithMode(strict) err = %v, want ErrAmbiguousJSONBOperator", err)
			}
			if got != tc.query {
				t.Fatalf("RewritePlaceholdersWithMode(strict) = %q, want original", got)
			}
		})
	}

	// 无左侧操作数的裸 ? 仍按占位符处理，不误判为 JSONB 操作符。
	placeholderCases := []struct {
		query   string
		want    string
		wantCnt int
	}{
		{query: "? column", want: "$1 column", wantCnt: 1},
		{query: "SELECT ? column FROM t", want: "SELECT $1 column FROM t", wantCnt: 1},
		{query: "SELECT data ?", want: "SELECT data $1", wantCnt: 1},
		{query: "SELECT data ? + 1 FROM t WHERE id = ?", want: "SELECT data $1 + 1 FROM t WHERE id = $2", wantCnt: 2},
		{query: "SELECT data + ? column FROM t", want: "SELECT data + $1 column FROM t", wantCnt: 1},
		{query: "SELECT data ? 1E'key' FROM t WHERE id = ?", want: "SELECT data $1 1E'key' FROM t WHERE id = $2", wantCnt: 2},
	}
	for _, tc := range placeholderCases {
		t.Run("placeholder/"+tc.query, func(t *testing.T) {
			if got := CountPlaceholders(tc.query, "postgres"); got != tc.wantCnt {
				t.Fatalf("CountPlaceholders() = %d, want %d", got, tc.wantCnt)
			}
			if got := RewritePlaceholders(tc.query, "postgres"); got != tc.want {
				t.Fatalf("RewritePlaceholders() = %q, want %q", got, tc.want)
			}
			got, err := RewritePlaceholdersWithMode(tc.query, "postgres", PlaceholderModeStrict)
			if err != nil {
				t.Fatalf("RewritePlaceholdersWithMode(strict safe) error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("RewritePlaceholdersWithMode(strict safe) = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPostgresStringPrefixesAndContinuation(t *testing.T) {
	prefixCases := []struct {
		name  string
		query string
		want  string
	}{
		{name: "U& prefix preserved", query: "SELECT data ? U&'key' FROM t WHERE id = ?", want: "SELECT data ? U&'key' FROM t WHERE id = $1"},
		{name: "B prefix preserved", query: "SELECT data ? B'1010' FROM t WHERE id = ?", want: "SELECT data ? B'1010' FROM t WHERE id = $1"},
		{name: "lowercase b prefix preserved", query: "SELECT data ? b'1010' FROM t WHERE id = ?", want: "SELECT data ? b'1010' FROM t WHERE id = $1"},
		{name: "X prefix preserved", query: "SELECT data ? X'FF' FROM t WHERE id = ?", want: "SELECT data ? X'FF' FROM t WHERE id = $1"},
		{name: "lowercase x prefix preserved", query: "SELECT data ? x'ff' FROM t WHERE id = ?", want: "SELECT data ? x'ff' FROM t WHERE id = $1"},
		{name: "N prefix preserved", query: "SELECT data ? N'key' FROM t WHERE id = ?", want: "SELECT data ? N'key' FROM t WHERE id = $1"},
		{name: "lowercase n prefix preserved", query: "SELECT data ? n'key' FROM t WHERE id = ?", want: "SELECT data ? n'key' FROM t WHERE id = $1"},
	}
	for _, tc := range prefixCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RewritePlaceholders(tc.query, "postgres"); got != tc.want {
				t.Fatalf("RewritePlaceholders() = %q, want %q", got, tc.want)
			}
			if _, err := RewritePlaceholdersWithMode(tc.query, "postgres", PlaceholderModeStrict); !errors.Is(err, ErrAmbiguousJSONBOperator) {
				t.Fatalf("RewritePlaceholdersWithMode(strict) err = %v, want ErrAmbiguousJSONBOperator", err)
			}
		})
	}

	// 1E 前有数字，不能当作 PostgreSQL E'' 前缀启用反斜杠转义。
	oneE := `1E'a\'b'`
	if got := scanQuoted(oneE, 2, '\'', "postgres"); got != 6 {
		t.Fatalf("scanQuoted(1E string) = %d, want 6", got)
	}
	realE := `E'a\'b'`
	if got := scanQuoted(realE, 1, '\'', "postgres"); got != 7 {
		t.Fatalf("scanQuoted(E string) = %d, want 7", got)
	}

	// ? 出现在 $2 前从已有最大编号之后继续；重复 $1 只计一次并续接。
	if got := RewritePlaceholders("SELECT ?, $2", "postgres"); got != "SELECT $3, $2" {
		t.Fatalf("RewritePlaceholders(? before $2) = %q", got)
	}
	if got := RewritePlaceholders("SELECT $1, $1, ?", "postgres"); got != "SELECT $1, $1, $2" {
		t.Fatalf("RewritePlaceholders(repeated $1) = %q", got)
	}
	if got := CountPlaceholders("SELECT $1, $1, ?", "postgres"); got != 2 {
		t.Fatalf("CountPlaceholders(repeated $1) = %d, want 2", got)
	}

	// 独立 ?readTimeout 占位符计数、校验与改写保持词法边界稳定。
	if got := CountPlaceholders("SELECT ?readTimeout", "postgres"); got != 1 {
		t.Fatalf("CountPlaceholders(?readTimeout) = %d, want 1", got)
	}
	if err := ValidatePlaceholders("SELECT ?readTimeout", "postgres", 1); err != nil {
		t.Fatalf("ValidatePlaceholders(?readTimeout) = %v", err)
	}
	if got := RewritePlaceholders("SELECT ?readTimeout", "postgres"); got != "SELECT $1 readTimeout" {
		t.Fatalf("RewritePlaceholders(?readTimeout) = %q, want %q", got, "SELECT $1 readTimeout")
	}
	if got := RewritePlaceholders("SELECT ?readTimeout", "sqlserver"); got != "SELECT @p1 readTimeout" {
		t.Fatalf("RewritePlaceholders(?readTimeout sqlserver) = %q, want %q", got, "SELECT @p1 readTimeout")
	}
}

func TestNormalizeSQLMultipleSemicolonsWithComments(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "SELECT 1; -- c\n; /* d */;", want: "SELECT 1"},
		{in: "SELECT 1;; /* c */ ; -- d\n;;", want: "SELECT 1"},
		{in: "SELECT ';'; /* c */ ; -- d\n", want: "SELECT ';'"},
	}
	for _, tc := range cases {
		if got := NormalizeSQL(tc.in); got != tc.want {
			t.Fatalf("NormalizeSQL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidatePlaceholdersMixedErrorChain(t *testing.T) {
	err := ValidatePlaceholders("SELECT $1, ?", "postgres", 2)
	if !errors.Is(err, ErrMixedPlaceholders) || !errors.Is(err, ErrPlaceholderMismatch) ||
		!errors.Is(err, dberr.ErrMixedPlaceholders) || !errors.Is(err, dberr.ErrPlaceholderMismatch) {
		t.Fatalf("ValidatePlaceholders(mixed) error = %v, want mixed + mismatch chains", err)
	}
}
