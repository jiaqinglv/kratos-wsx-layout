package entdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	_ "modernc.org/sqlite"
)

func TestScanPointerRawBytesAndStrictColumns(t *testing.T) {
	t.Run("pointer raw bytes cloned", func(t *testing.T) {
		raw := []byte("abcd")
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"raw"},
			values:  [][]driver.Value{{raw}},
		}}}}
		var ptr *sql.RawBytes
		if err := client.queryScan(&ptr, `SELECT raw`); err != nil || ptr == nil || string(*ptr) != "abcd" {
			t.Fatalf("queryScan(*RawBytes) = %#v, %v", ptr, err)
		}
		raw[0] = 'z'
		if string(*ptr) != "abcd" {
			t.Fatalf("queryScan(*RawBytes) not cloned: %q", *ptr)
		}
	})

	t.Run("pointer raw bytes slice", func(t *testing.T) {
		raw := []byte("abcd")
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"raw"},
			values:  [][]driver.Value{{raw}, {nil}},
		}}}}
		var ptrs []*sql.RawBytes
		if err := client.queryScan(&ptrs, `SELECT raw`); err != nil {
			t.Fatalf("queryScan([]*RawBytes) error = %v", err)
		}
		if len(ptrs) != 2 || ptrs[0] == nil || string(*ptrs[0]) != "abcd" || ptrs[1] != nil {
			t.Fatalf("queryScan([]*RawBytes) = %#v", ptrs)
		}
		raw[0] = 'q'
		if string(*ptrs[0]) != "abcd" {
			t.Fatalf("queryScan([]*RawBytes) not cloned: %q", *ptrs[0])
		}
	})

	t.Run("map err no rows resets non nil", func(t *testing.T) {
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{err: sql.ErrNoRows}}}}
		m := map[string]any{"keep": 1}
		if err := client.queryScan(&m, `SELECT id`); err != nil {
			t.Fatalf("queryScan(map ErrNoRows) error = %v", err)
		}
		if m == nil || len(m) != 0 {
			t.Fatalf("queryScan(map ErrNoRows) = %#v, want non-nil empty map", m)
		}
	})

	t.Run("column trim and strict unknown", func(t *testing.T) {
		drv := &fakeDriver{responses: []fakeResponse{
			{columns: []string{" id (int) ", " name (text) "}, values: [][]driver.Value{{int64(1), "a"}}},
			{columns: []string{"unknown"}, values: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id", "name"}, values: [][]driver.Value{{int64(1)}}},
		}}
		client := &EntClient{DataBase: drv}
		var user fakeScanUser
		if err := client.queryScan(&user, `SELECT id, name`); err != nil || user.ID != 1 || user.Name != "a" {
			t.Fatalf("queryScan(trimmed columns) = %+v, %v", user, err)
		}
		err := client.queryScan(&user, `SELECT unknown`)
		if err == nil || !strings.Contains(err.Error(), "unknown column") {
			t.Fatalf("queryScan(unknown column) error = %v, want unknown column", err)
		}
		err = client.queryScan(&user, `SELECT id, name`)
		if err == nil || !strings.Contains(err.Error(), "sqlscan: scan row:") {
			t.Fatalf("queryScan(scan row error) error = %v, want wrapped scan row", err)
		}
	})
}

func TestPlaceholderResolutionAutoAndExplicit(t *testing.T) {
	t.Run("constructor auto style follows DataBase replacement", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		client, err := NewEntClientWithDriver(&ConnectConfig{
			DataBaseType:       string(DB_SQLite),
			QueryTimeoutS:      1,
			StrictPlaceholders: true,
		}, drv)
		if err != nil {
			t.Fatalf("NewEntClientWithDriver() error = %v", err)
		}
		if client.PlaceholderStyle != "" || !client.StrictPlaceholders {
			t.Fatalf("client style=%q strict=%v", client.PlaceholderStyle, client.StrictPlaceholders)
		}
		if got := client.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
			t.Fatalf("rewriteSQL(sqlite) = %q", got)
		}

		client.DataBase = &fakeDriver{dialectName: "postgresql"}
		if got := client.rewriteSQL(`SELECT ?`); got != `SELECT $1` {
			t.Fatalf("rewriteSQL(replaced postgresql) = %q", got)
		}
		if client.PlaceholderStyle != "postgres" {
			t.Fatalf("PlaceholderStyle after replacement = %q, want postgres", client.PlaceholderStyle)
		}

		client.DataBase = &fakeDriver{dialectName: "SQLServer"}
		if got := client.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
			t.Fatalf("rewriteSQL(replaced sqlserver) = %q, want @p1", got)
		}
		if client.PlaceholderStyle != "sqlserver" {
			t.Fatalf("PlaceholderStyle after sqlserver replacement = %q, want sqlserver", client.PlaceholderStyle)
		}

		client.DataBase = &fakeDriver{dialectName: " POSTGRESQL "}
		if got := client.rewriteSQL(`SELECT ?`); got != `SELECT $1` {
			t.Fatalf("rewriteSQL(replaced uppercase postgres) = %q", got)
		}

		// 调用方在构造后显式设置 PlaceholderStyle 时始终优先，且后续替换 DataBase 不被覆盖。
		client.PlaceholderStyle = "sqlserver"
		if got := client.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
			t.Fatalf("rewriteSQL(explicit sqlserver) = %q", got)
		}
		client.DataBase = &fakeDriver{dialectName: dialect.SQLite}
		if got := client.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
			t.Fatalf("rewriteSQL(explicit persists) = %q", got)
		}
	})

	t.Run("explicit style drives validation dialect", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}},
			{columns: []string{"n"}, values: [][]driver.Value{{int64(2)}}},
		}}
		client := &EntClient{DataBase: drv, PlaceholderStyle: " POSTGRES "}
		var n int
		if err := client.QuerySql(&n, `SELECT $1`, 1); err != nil || n != 1 {
			t.Fatalf("QuerySql(native $1 with explicit postgres) = %d, %v", n, err)
		}
		if drv.queries[0] != `SELECT $1` {
			t.Fatalf("query = %q, want unchanged $1", drv.queries[0])
		}

		client.PlaceholderStyle = "sqlserver"
		if err := client.QuerySql(&n, `SELECT @p1`, 1); err != nil || n != 2 {
			t.Fatalf("QuerySql(native @p1 with explicit sqlserver) = %d, %v", n, err)
		}
		if drv.queries[1] != `SELECT @p1` {
			t.Fatalf("query = %q, want unchanged @p1", drv.queries[1])
		}
	})

	t.Run("constructor validation", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		if _, err := NewEntClientWithDriver(nil, drv); !errors.Is(err, ErrNilConfig) {
			t.Fatalf("nil conf error = %v, want ErrNilConfig", err)
		}
		if _, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite)}, nil); !errors.Is(err, ErrNilDB) {
			t.Fatalf("nil driver error = %v, want ErrNilDB", err)
		}
		if _, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: "unknown"}, drv); !errors.Is(err, ErrUnsupportedDBType) {
			t.Fatalf("unknown type error = %v, want ErrUnsupportedDBType", err)
		}
		if _, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite), QueryTimeoutS: -1}, drv); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("negative query timeout error = %v, want ErrInvalidTimeout", err)
		}
		if _, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite), ConnectTimeoutS: -1}, drv); !errors.Is(err, ErrInvalidTimeout) {
			t.Fatalf("negative connect timeout error = %v, want ErrInvalidTimeout", err)
		}

		pgDrv := &fakeDriver{dialectName: dialect.Postgres}
		pgClient, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_Pg)}, pgDrv)
		if err != nil || pgClient.PlaceholderStyle != "postgres" {
			t.Fatalf("postgres client style=%q err=%v", pgClient.PlaceholderStyle, err)
		}
		sqlDrv := &fakeDriver{dialectName: string(DB_SqlServer)}
		sqlClient, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SqlServer)}, sqlDrv)
		if err != nil || sqlClient.PlaceholderStyle != "" {
			t.Fatalf("sqlserver mssql client style=%q err=%v", sqlClient.PlaceholderStyle, err)
		}
		sqlNative, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SqlServer), DeviceName: "sqlserver"}, sqlDrv)
		if err != nil || sqlNative.PlaceholderStyle != "sqlserver" {
			t.Fatalf("sqlserver native client style=%q err=%v", sqlNative.PlaceholderStyle, err)
		}

		// 配置类型与实际驱动方言不一致时以实际驱动方言为准，避免错误改写占位符。
		mismatchPG, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_Pg)}, drv)
		if err != nil || mismatchPG.PlaceholderStyle != "" {
			t.Fatalf("postgres conf with sqlite driver style=%q err=%v, want empty nil", mismatchPG.PlaceholderStyle, err)
		}
		if got := mismatchPG.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
			t.Fatalf("postgres conf with sqlite driver rewriteSQL = %q, want unchanged", got)
		}
		mismatchSQL, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite)}, sqlDrv)
		if err != nil || mismatchSQL.PlaceholderStyle != "sqlserver" {
			t.Fatalf("sqlite conf with sqlserver driver style=%q err=%v, want sqlserver nil", mismatchSQL.PlaceholderStyle, err)
		}
		if got := mismatchSQL.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
			t.Fatalf("sqlite conf with sqlserver driver rewriteSQL = %q, want @p1", got)
		}
		// NewEntClientWithDriver 复用已有驱动，DSN 可为空。
		if _, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite), DSN: ""}, drv); err != nil {
			t.Fatalf("NewEntClientWithDriver(empty dsn) error = %v, want nil", err)
		}
	})
}

func TestResolveSQLDialectNilBranches(t *testing.T) {
	var nilClient *EntClient
	if got, err := nilClient.resolveSQLDialect(); err != nil || got != "" {
		t.Fatalf("nil client resolveSQLDialect() = %q, %v; want empty nil", got, err)
	}
	if got, err := (&EntClient{}).resolveSQLDialect(); err != nil || got != "" {
		t.Fatalf("empty client resolveSQLDialect() = %q, %v; want empty nil", got, err)
	}
}

func TestPlaceholderStyleFromDriverDefaults(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{args: nil, want: ""},
		{args: []string{"postgres"}, want: "postgres"},
		{args: []string{" PostgreSQL "}, want: "postgres"},
		{args: []string{"pgx"}, want: "postgres"},
		{args: []string{"sqlserver"}, want: "sqlserver"},
		{args: []string{"mssql"}, want: ""},
		{args: []string{"mysql"}, want: ""},
		{args: []string{dialect.Postgres, "custom"}, want: "postgres"},
		{args: []string{"postgresql", "pgx"}, want: "postgres"},
		{args: []string{"sqlserver", "mssql"}, want: ""},
		{args: []string{" SQLSERVER ", " MSSQL "}, want: ""},
		{args: []string{"sqlserver", "sqlserver"}, want: "sqlserver"},
		{args: []string{"sqlserver", ""}, want: "sqlserver"},
		{args: []string{"mssqlserver", "custom"}, want: "sqlserver"},
		{args: []string{dialect.MySQL, "mysql"}, want: ""},
	}
	for _, tc := range cases {
		if got := PlaceholderStyleFromDriver(tc.args...); got != tc.want {
			t.Fatalf("PlaceholderStyleFromDriver(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestEntTxNilArgsAndPlaceholderValidation(t *testing.T) {
	ctx := context.Background()
	drv := &fakeDriver{
		dialectName: dialect.Postgres,
		responses:   []fakeResponse{{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}}},
	}
	client := &EntClient{DataBase: drv}
	err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if err := tx.Exec(ctx, `UPDATE t SET a = 1`, nil, nil); err != nil {
			return err
		}
		if err := tx.Query(ctx, `SELECT n FROM t`, nil, &entsql.Rows{}); err != nil {
			return err
		}
		var nilArgs []any
		if err := tx.Exec(ctx, `UPDATE t SET a = 2`, nilArgs, nil); err != nil {
			return err
		}
		if err := tx.Exec(ctx, `UPDATE t SET a = ?`, []any{}, nil); !errors.Is(err, ErrPlaceholderMismatch) || !errors.Is(err, dberr.ErrPlaceholderMismatch) {
			t.Fatalf("tx.Exec(nil args with placeholder) error = %v, want ErrPlaceholderMismatch", err)
		}
		if err := tx.Exec(ctx, `UPDATE t SET a = ? WHERE id = ?`, []any{1}, nil); !errors.Is(err, ErrPlaceholderMismatch) {
			t.Fatalf("tx.Exec(mismatch) error = %v, want ErrPlaceholderMismatch", err)
		}
		if err := tx.Query(ctx, `SELECT ?`, []any{1, 2}, &entsql.Rows{}); !errors.Is(err, ErrPlaceholderMismatch) {
			t.Fatalf("tx.Query(mismatch) error = %v, want ErrPlaceholderMismatch", err)
		}
		// 非 []any 参数保持透传，不执行占位符数量校验。
		if err := tx.Exec(ctx, `UPDATE t SET a = ?`, []int{1}, nil); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TransactionContext() error = %v", err)
	}
	if len(drv.execArgs) != 3 {
		t.Fatalf("execArgs len = %d, want 3", len(drv.execArgs))
	}
	for i, args := range drv.execArgs[:2] {
		if args == nil || len(args) != 0 {
			t.Fatalf("execArgs[%d] = %#v, want non-nil empty []any", i, args)
		}
	}
	if len(drv.args) != 1 || drv.args[0] == nil || len(drv.args[0]) != 0 {
		t.Fatalf("query args = %#v, want non-nil empty []any", drv.args)
	}
	if drv.execQueries[0] != `UPDATE t SET a = 1` || drv.queries[0] != `SELECT n FROM t` {
		t.Fatalf("queries = %v, %v", drv.execQueries, drv.queries)
	}
}

func TestWithDialectTxCallbackHelpers(t *testing.T) {
	ctx := context.Background()
	drv := &fakeDriver{
		dialectName: dialect.Postgres,
		responses: []fakeResponse{
			{columns: []string{"n"}, values: [][]driver.Value{{int64(7)}}},
			{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
			{columns: []string{"n"}, values: [][]driver.Value{{int64(9)}}},
		},
	}
	client := &EntClient{DataBase: drv}
	err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		txc := WithDialectTx(tx, "postgres")
		if txc.PlaceholderStyle != "postgres" {
			t.Fatalf("WithDialectTx style = %q", txc.PlaceholderStyle)
		}
		if err := txc.ExecSqlContext(ctx, `UPDATE t SET a = ? WHERE id = ?`, "x", 1); err != nil {
			return err
		}
		var n int
		if err := txc.QuerySqlContext(ctx, &n, `SELECT ?`, 7); err != nil {
			return err
		}
		if n != 7 {
			t.Fatalf("tx QuerySql n = %d, want 7", n)
		}
		page := &PageData{PageSize: 1, PageCurrent: 1}
		if err := txc.SelectByPageContext(ctx, `SELECT n FROM t ORDER BY n`, &n, page); err != nil {
			return err
		}
		if page.Count != 1 || page.PageCount != 1 || n != 9 {
			t.Fatalf("tx SelectByPage page=%+v n=%d", page, n)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TransactionContext() error = %v", err)
	}
	if drv.execQueries[0] != `UPDATE t SET a = $1 WHERE id = $2` {
		t.Fatalf("exec query = %q", drv.execQueries[0])
	}
	if drv.queries[0] != `SELECT $1` {
		t.Fatalf("query = %q, want SELECT $1", drv.queries[0])
	}

	// 非 postgres/sqlserver 的 style 视为默认方言，不写入非法占位符策略。
	invalidTxClient := WithDialectTx(nil, "oracle")
	if invalidTxClient.PlaceholderStyle != "" || invalidTxClient.DataBase.Dialect() != dialect.SQLite {
		t.Fatalf("WithDialectTx(invalid style) = %q, %q", invalidTxClient.PlaceholderStyle, invalidTxClient.DataBase.Dialect())
	}
	if err := invalidTxClient.ExecSql(`SELECT 1`); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(invalid style nil tx) error = %v, want ErrNilTransaction", err)
	}
	if got := WithDialectTx(nil, "sqlserver").DataBase.Dialect(); got != string(DB_SqlServer) {
		t.Fatalf("WithDialectTx(sqlserver).Dialect() = %q", got)
	}
	if got := WithDialectTx(nil, " POSTGRES ").DataBase.Dialect(); got != dialect.Postgres {
		t.Fatalf("WithDialectTx(postgres).Dialect() = %q", got)
	}
	if got := WithDialectTx(nil, "mysql").DataBase.Dialect(); got != dialect.SQLite {
		t.Fatalf("WithDialectTx(default).Dialect() = %q", got)
	}
	if err := WithDialectTx(nil, "").ExecSql(`SELECT 1`); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(nil tx) ExecSql error = %v, want ErrNilTransaction", err)
	}
	if err := WithDialectTx(nil, "").QuerySql(new(int), `SELECT 1`); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(nil tx) QuerySql error = %v, want ErrNilTransaction", err)
	}
	if _, err := WithDialectTx(nil, "").DataBase.Tx(ctx); !errors.Is(err, ErrTransactionUnsupported) {
		t.Fatalf("WithDialectTx nil tx Tx() error = %v, want ErrTransactionUnsupported", err)
	}
	if err := WithDialectTx(nil, "").Close(); err != nil {
		t.Fatalf("WithDialectTx nil tx Close() error = %v", err)
	}

	var nilDriver *dialectTxDriver
	if err := nilDriver.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("nil dialectTxDriver Exec error = %v", err)
	}
	if err := nilDriver.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("nil dialectTxDriver Query error = %v", err)
	}
	if nilDriver.Dialect() != "" {
		t.Fatalf("nil dialectTxDriver Dialect() = %q", nilDriver.Dialect())
	}
}

type timeoutCtxKey string

func TestQueryTimeoutContexts(t *testing.T) {
	const timeout = 60 * time.Millisecond
	parent := context.WithValue(context.Background(), timeoutCtxKey("k"), "v")
	checkBudget := func(t *testing.T, ctx context.Context) {
		t.Helper()
		if ctx == parent {
			t.Fatal("expected derived context with timeout")
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("derived context has no deadline")
		}
		if remaining := time.Until(deadline); remaining <= 0 || remaining > timeout+500*time.Millisecond {
			t.Fatalf("deadline remaining = %v, want within %v", remaining, timeout)
		}
		if ctx.Value(timeoutCtxKey("k")) != "v" {
			t.Fatal("derived context lost parent value")
		}
	}

	t.Run("query exec result and transaction", func(t *testing.T) {
		drv := &fakeDriver{
			dialectName: dialect.SQLite,
			responses:   []fakeResponse{{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}}},
			execResult:  fakeSQLResult{id: 1, rows: 1},
		}
		client := &EntClient{DataBase: drv, queryTimeout: timeout}
		var n int
		if err := client.QuerySqlContext(parent, &n, `SELECT n`); err != nil {
			t.Fatalf("QuerySqlContext() error = %v", err)
		}
		checkBudget(t, drv.queryCtx[len(drv.queryCtx)-1])

		if err := client.ExecSqlContext(parent, `UPDATE t SET a = 1`); err != nil {
			t.Fatalf("ExecSqlContext() error = %v", err)
		}
		checkBudget(t, drv.execCtx[len(drv.execCtx)-1])

		if _, err := client.ExecSqlResultContext(parent, `UPDATE t SET a = 1`); err != nil {
			t.Fatalf("ExecSqlResultContext() error = %v", err)
		}
		checkBudget(t, drv.execCtx[len(drv.execCtx)-1])

		if err := client.ExecTransContext(parent, `UPDATE t SET a = 1`); err != nil {
			t.Fatalf("ExecTransContext() error = %v", err)
		}
		checkBudget(t, drv.txCtx)
		checkBudget(t, drv.execCtx[len(drv.execCtx)-1])

		drv.txCtx = nil
		drv.execCtx = nil
		if err := client.TransactionContext(parent, func(tx dialect.Tx) error {
			return tx.Exec(parent, `UPDATE t SET a = 1`, nil, nil)
		}); err != nil {
			t.Fatalf("TransactionContext() error = %v", err)
		}
		checkBudget(t, drv.txCtx)
		checkBudget(t, drv.execCtx[len(drv.execCtx)-1])
	})

	t.Run("transaction options", func(t *testing.T) {
		drv := &fakeOptionsDriver{fakeDriver: &fakeDriver{dialectName: dialect.SQLite}}
		client := &EntClient{DataBase: drv, queryTimeout: timeout}
		if err := client.TransactionContextOptions(parent, &sql.TxOptions{}, func(tx dialect.Tx) error {
			return nil
		}); err != nil {
			t.Fatalf("TransactionContextOptions() error = %v", err)
		}
		checkBudget(t, drv.txCtx)
	})

	t.Run("select by page independent deadlines", func(t *testing.T) {
		drv := &fakeDriver{
			dialectName: dialect.SQLite,
			queryDelay:  15 * time.Millisecond,
			responses: []fakeResponse{
				{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
				{columns: []string{"n"}, values: [][]driver.Value{{int64(2)}}},
			},
		}
		client := &EntClient{DataBase: drv, queryTimeout: 200 * time.Millisecond}
		page := &PageData{PageSize: 1, PageCurrent: 1}
		var n int
		if err := client.SelectByPageContext(parent, `SELECT n FROM t ORDER BY n`, &n, page); err != nil {
			t.Fatalf("SelectByPageContext() error = %v", err)
		}
		if len(drv.queryCtx) != 2 {
			t.Fatalf("queryCtx len = %d, want 2", len(drv.queryCtx))
		}
		for i, qctx := range drv.queryCtx {
			if qctx == parent {
				t.Fatalf("queryCtx[%d] must be derived", i)
			}
			if _, ok := qctx.Deadline(); !ok {
				t.Fatalf("queryCtx[%d] has no deadline", i)
			}
		}
		countDeadline, _ := drv.queryCtx[0].Deadline()
		dataDeadline, _ := drv.queryCtx[1].Deadline()
		if dataDeadline.Sub(countDeadline) < 10*time.Millisecond {
			t.Fatalf("data deadline %v should be at least 10ms after count deadline %v", dataDeadline, countDeadline)
		}
	})

	t.Run("constructor query timeout applied", func(t *testing.T) {
		drv := &fakeDriver{
			dialectName: dialect.SQLite,
			responses:   []fakeResponse{{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}}},
		}
		client, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite), QueryTimeoutS: 1}, drv)
		if err != nil {
			t.Fatalf("NewEntClientWithDriver() error = %v", err)
		}
		var n int
		if err := client.QuerySqlContext(parent, &n, `SELECT n`); err != nil {
			t.Fatalf("QuerySqlContext() error = %v", err)
		}
		if drv.queryCtx[0] == parent {
			t.Fatal("constructor query timeout not applied")
		}
		if _, ok := drv.queryCtx[0].Deadline(); !ok {
			t.Fatal("constructor query timeout context has no deadline")
		}
	})

	t.Run("nil client timeout helper", func(t *testing.T) {
		var nilClient *EntClient
		got, cancel := nilClient.withQueryTimeout(parent)
		cancel()
		if got != parent {
			t.Fatal("nil client withQueryTimeout should return original ctx")
		}
	})
}

func TestStrictJSONBPlaceholders(t *testing.T) {
	drv := &fakeDriver{
		dialectName: dialect.Postgres,
		responses:   []fakeResponse{{columns: []string{"v"}, values: [][]driver.Value{{"ab"}}}},
	}
	client := &EntClient{DataBase: drv, StrictPlaceholders: true}
	var n int
	err := client.QuerySql(&n, `SELECT data ? 'k' FROM t WHERE id = ?`, 7)
	if !errors.Is(err, ErrAmbiguousJSONBOperator) || !errors.Is(err, dbutil.ErrAmbiguousJSONBOperator) {
		t.Fatalf("QuerySql(strict JSONB) error = %v, want ErrAmbiguousJSONBOperator", err)
	}
	if len(drv.queries) != 0 {
		t.Fatalf("strict JSONB query should not execute, got %d", len(drv.queries))
	}
	if got := client.rewriteSQL(`SELECT data ?| array['a']`); got != `SELECT data ?| array['a']` {
		t.Fatalf("rewriteSQL(strict error) = %q, want original", got)
	}

	rewritten, err := client.rewriteSQLWithError(`SELECT ?||?`)
	if err != nil || rewritten != `SELECT $1||$2` {
		t.Fatalf("rewrite ?||? = %q, %v; want SELECT $1||$2", rewritten, err)
	}
	rewritten, err = client.rewriteSQLWithError(`SELECT ?&&?`)
	if err != nil || rewritten != `SELECT $1&&$2` {
		t.Fatalf("rewrite ?&&? = %q, %v; want SELECT $1&&$2", rewritten, err)
	}

	var value string
	if err := client.QuerySql(&value, `SELECT ?||? FROM t`, "a", "b"); err != nil || value != "ab" {
		t.Fatalf("QuerySql(?||?) = %q, %v", value, err)
	}
	if drv.queries[0] != `SELECT $1||$2 FROM t` {
		t.Fatalf("QuerySql(?||?) query = %q", drv.queries[0])
	}

	nonPG := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}, PlaceholderStyle: "sqlserver", StrictPlaceholders: true}
	if got, err := nonPG.rewriteSQLWithError(`SELECT ?`); err != nil || got != `SELECT @p1` {
		t.Fatalf("strict non-postgres rewrite = %q, %v", got, err)
	}

	if err := client.ExecSql(`SELECT data ? 'k' FROM t`); !errors.Is(err, ErrAmbiguousJSONBOperator) {
		t.Fatalf("ExecSql(strict JSONB) error = %v, want ErrAmbiguousJSONBOperator", err)
	}
	if err := client.TransactionContext(context.Background(), func(tx dialect.Tx) error {
		return tx.Exec(context.Background(), `SELECT data ? 'k' FROM t`, nil, nil)
	}); !errors.Is(err, ErrAmbiguousJSONBOperator) {
		t.Fatalf("tx.Exec(strict JSONB) error = %v, want ErrAmbiguousJSONBOperator", err)
	}
}

func TestSelectByPageLockClausesFalsePositivesAndOverflow(t *testing.T) {
	t.Run("sqlserver top rejected", func(t *testing.T) {
		drv := &fakeDriver{dialectName: "sqlserver"}
		client := &EntClient{DataBase: drv, PlaceholderStyle: "sqlserver"}
		var users []fakeScanUser
		page := &PageData{PageSize: 1, PageCurrent: 1}
		err := client.SelectByPage(`SELECT TOP 1 id, name, age FROM users ORDER BY id`, &users, page)
		if !errors.Is(err, ErrUnsupportedPagination) || len(drv.queries) != 0 {
			t.Fatalf("SelectByPage(TOP) error=%v queries=%d", err, len(drv.queries))
		}
	})

	t.Run("identifier false positives allowed", func(t *testing.T) {
		queries := []string{
			`SELECT id AS top, name AS [limit] FROM users ORDER BY id`,
			`SELECT top FROM items ORDER BY id`,
			`SELECT root.sg.top FROM items ORDER BY id`,
		}
		for _, query := range queries {
			drv := &fakeDriver{
				dialectName: "sqlserver",
				responses: []fakeResponse{
					{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
					{columns: []string{"id", "name"}, values: [][]driver.Value{{int64(1), "a"}}},
				},
			}
			client := &EntClient{DataBase: drv}
			var m map[string]any
			page := &PageData{PageSize: 1, PageCurrent: 1}
			if err := client.SelectByPage(query, &m, page); err != nil {
				t.Fatalf("SelectByPage(%q) error = %v", query, err)
			}
			if len(drv.queries) != 2 {
				t.Fatalf("SelectByPage(%q) queries = %d, want 2", query, len(drv.queries))
			}
		}
	})

	t.Run("offset overflow", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		client := &EntClient{DataBase: drv}
		var n int
		page := &PageData{PageSize: 2, PageCurrent: math.MaxInt}
		err := client.SelectByPage(`SELECT n FROM t`, &n, page)
		if !errors.Is(err, ErrPageOffsetOverflow) || !errors.Is(err, sqlcontract.ErrPageOffsetOverflow) {
			t.Fatalf("SelectByPage(offset overflow) error = %v, want ErrPageOffsetOverflow", err)
		}
		if len(drv.queries) != 0 || page.Count != 0 || page.PageCount != 0 {
			t.Fatalf("queries=%d page=%+v, want unchanged", len(drv.queries), page)
		}
	})
}

func TestDBUnwrapAndSavedConnection(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "underlying.db"))
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	base := entsql.OpenDB(dialect.SQLite, sqlDB)
	wrapped := dialect.DebugWithContext(base, func(context.Context, ...any) {})
	client := &EntClient{DataBase: wrapped}
	got, err := client.DB()
	if err != nil || got != sqlDB {
		t.Fatalf("DB(debug wrapped) = %v, %v; want underlying", got, err)
	}

	// 超过已知解包深度上限时返回 ErrNoUnderlyingDB。
	deep := wrapped
	for i := 0; i < 9; i++ {
		deep = dialect.DebugWithContext(deep, func(context.Context, ...any) {})
	}
	if _, err := (&EntClient{DataBase: deep}).DB(); !errors.Is(err, ErrNoUnderlyingDB) {
		t.Fatalf("DB(deep debug) error = %v, want ErrNoUnderlyingDB", err)
	}

	// *entsql.Driver 但底层 ExecQuerier 不是 *sql.DB。
	bad := &EntClient{DataBase: entsql.NewDriver(dialect.SQLite, entsql.Conn{})}
	if _, err := bad.DB(); !errors.Is(err, ErrNoUnderlyingDB) {
		t.Fatalf("DB(non sql.DB ExecQuerier) error = %v, want ErrNoUnderlyingDB", err)
	}

	// 创建时记录的 *sql.DB 回退路径。
	owned := &sql.DB{}
	fake := &fakeDriver{dialectName: dialect.SQLite}
	saved := &EntClient{DataBase: fake, ownedDB: owned, ownedDriver: fake}
	if got, err := saved.DB(); err != nil || got != owned {
		t.Fatalf("DB(saved owned) = %v, %v; want owned", got, err)
	}
	replaced := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}, ownedDB: owned, ownedDriver: fake}
	if _, err := replaced.DB(); !errors.Is(err, ErrNoUnderlyingDB) {
		t.Fatalf("DB(owned but replaced) error = %v, want ErrNoUnderlyingDB", err)
	}
}

type uncomparableDriver struct {
	name string
	data []string
}

func (d uncomparableDriver) Exec(context.Context, string, any, any) error  { return nil }
func (d uncomparableDriver) Query(context.Context, string, any, any) error { return nil }
func (d uncomparableDriver) Tx(context.Context) (dialect.Tx, error)        { return nil, nil }
func (d uncomparableDriver) Close() error                                  { return nil }
func (d uncomparableDriver) Dialect() string                               { return d.name }

func TestSameEntDriverAndDialectTxClose(t *testing.T) {
	if !sameEntDriver(nil, nil) {
		t.Fatal("sameEntDriver(nil,nil) want true")
	}
	fd := &fakeDriver{dialectName: dialect.SQLite}
	if sameEntDriver(nil, fd) || sameEntDriver(fd, nil) {
		t.Fatal("sameEntDriver(nil, nonnil) want false")
	}
	if sameEntDriver(fd, &dialectTxDriver{}) {
		t.Fatal("sameEntDriver(different types) want false")
	}
	var a dialect.Driver = uncomparableDriver{name: "sqlite"}
	var b dialect.Driver = uncomparableDriver{name: "sqlite"}
	if sameEntDriver(a, b) {
		t.Fatal("sameEntDriver(uncomparable) want false")
	}
	if err := (&dialectTxDriver{}).Close(); err != nil {
		t.Fatalf("dialectTxDriver.Close() error = %v", err)
	}
}
