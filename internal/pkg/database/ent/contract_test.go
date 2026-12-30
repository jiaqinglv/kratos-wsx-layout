package entdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
)

func TestSharedErrorsIdentity(t *testing.T) {
	cases := []struct {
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
		{"ErrUnsupportedPagination", ErrUnsupportedPagination, dberr.ErrUnsupportedPagination},
		{"ErrInvalidTimeout", ErrInvalidTimeout, dberr.ErrInvalidTimeout},
		{"ErrMixedPlaceholders", ErrMixedPlaceholders, dberr.ErrMixedPlaceholders},
		{"ErrInvalidCount", ErrInvalidCount, dberr.ErrInvalidCount},
		{"ErrInvalidCountResult", ErrInvalidCountResult, dberr.ErrInvalidCountResult},
		{"ErrEmptyDSN", ErrEmptyDSN, dberr.ErrEmptyDSN},
		{"ErrInvalidDSN", ErrInvalidDSN, dberr.ErrInvalidDSN},
		{"ErrPageOffsetOverflow", ErrPageOffsetOverflow, sqlcontract.ErrPageOffsetOverflow},
		{"ErrAmbiguousJSONBOperator", ErrAmbiguousJSONBOperator, dbutil.ErrAmbiguousJSONBOperator},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Fatalf("%s is not the shared dberr sentinel", tc.name)
		}
	}
}

func TestPlaceholderStyleResolutionAndValidation(t *testing.T) {
	var nilClient *EntClient
	if got := nilClient.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("nil client rewriteSQL() = %q, want unchanged", got)
	}
	invalid := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}, PlaceholderStyle: "oracle"}
	if got := invalid.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL(invalid style) = %q, want unchanged", got)
	}
	if _, err := invalid.rewriteSQLWithError(`SELECT ?`); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
		t.Fatalf("rewriteSQLWithError(invalid style) error = %v, want ErrUnsupportedPlaceholderStyle", err)
	}
	if err := invalid.ExecSql(`SELECT ?`, 1); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
		t.Fatalf("ExecSql(invalid style) error = %v, want ErrUnsupportedPlaceholderStyle", err)
	}
	var n int
	if err := invalid.QuerySql(&n, `SELECT ?`, 1); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
		t.Fatalf("QuerySql(invalid style) error = %v, want ErrUnsupportedPlaceholderStyle", err)
	}
	var users []fakeScanUser
	page := &PageData{PageSize: 1, PageCurrent: 1}
	if err := invalid.SelectByPage(`SELECT id, name, age FROM users`, &users, page); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
		t.Fatalf("SelectByPage(invalid style) error = %v, want ErrUnsupportedPlaceholderStyle", err)
	}

	client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL() = %q, want unchanged", got)
	}
	client.PlaceholderStyle = "postgres"
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT $1` {
		t.Fatalf("rewriteSQL() after PlaceholderStyle=postgres = %q, want $1", got)
	}
	client.PlaceholderStyle = "sqlserver"
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
		t.Fatalf("rewriteSQL() after PlaceholderStyle=sqlserver = %q, want @p1", got)
	}
	client.PlaceholderStyle = " Postgres "
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT $1` {
		t.Fatalf("rewriteSQL() after PlaceholderStyle=PostgreSQL = %q, want $1", got)
	}

	for _, dialectName := range []string{"postgres", "postgresql", "POSTGRESQL", " Postgres "} {
		c := &EntClient{DataBase: &fakeDriver{dialectName: dialectName}}
		if got := c.rewriteSQL(`SELECT ?`); got != `SELECT $1` {
			t.Fatalf("rewriteSQL(%q) = %q, want $1", dialectName, got)
		}
	}

	// 替换 DataBase 后立即按新方言解析，不存在缓存。
	client = &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}}
	client.DataBase = &fakeDriver{dialectName: "postgresql"}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT $1` {
		t.Fatalf("rewriteSQL() after DataBase replacement = %q, want $1", got)
	}
	client.DataBase = &fakeDriver{dialectName: "sqlserver"}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL() with sqlserver default = %q, want unchanged", got)
	}
}

func TestTransactionManagedAndRollbackJoin(t *testing.T) {
	ctx := context.Background()

	t.Run("callback cannot commit or rollback early", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
			if err := tx.Commit(); !errors.Is(err, ErrTransactionManaged) {
				t.Fatalf("tx.Commit() error = %v, want ErrTransactionManaged", err)
			}
			if err := tx.Rollback(); !errors.Is(err, ErrTransactionManaged) {
				t.Fatalf("tx.Rollback() error = %v, want ErrTransactionManaged", err)
			}
			if drv.lastTx.committed || drv.lastTx.rolledBack {
				t.Fatalf("underlying tx touched early: %+v", drv.lastTx)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("TransactionContext() error = %v", err)
		}
		if drv.lastTx == nil || !drv.lastTx.committed || drv.lastTx.rolledBack {
			t.Fatalf("underlying tx state = %+v, want committed only", drv.lastTx)
		}
	})

	t.Run("callback returning commit error rolls back outer", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
			return tx.Commit()
		})
		if !errors.Is(err, ErrTransactionManaged) {
			t.Fatalf("TransactionContext() error = %v, want ErrTransactionManaged", err)
		}
		if drv.lastTx == nil || drv.lastTx.committed || !drv.lastTx.rolledBack {
			t.Fatalf("underlying tx state = %+v, want rolled back", drv.lastTx)
		}
	})

	t.Run("rollback error joined with callback error", func(t *testing.T) {
		boom := errors.New("callback boom")
		rollbackErr := errors.New("rollback boom")
		drv := &fakeDriver{dialectName: dialect.SQLite, rollbackErr: rollbackErr}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error { return boom })
		if !errors.Is(err, boom) || !errors.Is(err, rollbackErr) {
			t.Fatalf("TransactionContext() error = %v, want both callback and rollback errors", err)
		}
		if drv.lastTx == nil || !drv.lastTx.rolledBack {
			t.Fatalf("underlying tx state = %+v, want rolled back", drv.lastTx)
		}
	})
}

func TestEntTxPrepareErrors(t *testing.T) {
	ctx := context.Background()
	drv := &fakeDriver{dialectName: dialect.SQLite}
	client := &EntClient{DataBase: drv}
	err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if err := tx.Exec(nil, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilContext) {
			t.Fatalf("tx.Exec(nil ctx) error = %v, want ErrNilContext", err)
		}
		if err := tx.Query(nil, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilContext) {
			t.Fatalf("tx.Query(nil ctx) error = %v, want ErrNilContext", err)
		}
		if err := tx.Exec(ctx, ` ; `, nil, nil); !errors.Is(err, ErrEmptySQL) {
			t.Fatalf("tx.Exec(empty sql) error = %v, want ErrEmptySQL", err)
		}
		if err := tx.Query(ctx, `   `, nil, nil); !errors.Is(err, ErrEmptySQL) {
			t.Fatalf("tx.Query(empty sql) error = %v, want ErrEmptySQL", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TransactionContext() error = %v", err)
	}

	bad := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}, PlaceholderStyle: "bad"}
	err = bad.TransactionContext(ctx, func(tx dialect.Tx) error {
		if err := tx.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
			t.Fatalf("tx.Exec(invalid style) error = %v, want ErrUnsupportedPlaceholderStyle", err)
		}
		if err := tx.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
			t.Fatalf("tx.Query(invalid style) error = %v, want ErrUnsupportedPlaceholderStyle", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TransactionContext(invalid style) error = %v", err)
	}

	var nilTx *entTx
	if err := nilTx.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil entTx Exec error = %v, want ErrNilDB", err)
	}
	if err := nilTx.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil entTx Query error = %v, want ErrNilDB", err)
	}
	noTx := &entTx{ec: client}
	if err := noTx.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("entTx(nil tx) Exec error = %v, want ErrNilTransaction", err)
	}
	if err := noTx.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("entTx(nil tx) Query error = %v, want ErrNilTransaction", err)
	}
	noDB := &entTx{tx: &fakeTx{drv: drv}}
	if err := noDB.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilDB) {
		t.Fatalf("entTx(nil ec) Exec error = %v, want ErrNilDB", err)
	}
}

type fakeOptionsDriver struct {
	*fakeDriver
	beginTxCalls int
	beginTxOpts  *sql.TxOptions
	beginTxErr   error
}

func (d *fakeOptionsDriver) BeginTx(ctx context.Context, opts *sql.TxOptions) (dialect.Tx, error) {
	d.beginTxCalls++
	d.beginTxOpts = opts
	d.txCtx = ctx
	if d.beginTxErr != nil {
		return nil, d.beginTxErr
	}
	tx := &fakeTx{drv: d.fakeDriver}
	d.lastTx = tx
	return tx, nil
}

func TestTransactionContextOptions(t *testing.T) {
	ctx := context.Background()
	opts := &sql.TxOptions{ReadOnly: true}
	drv := &fakeOptionsDriver{fakeDriver: &fakeDriver{dialectName: dialect.Postgres}}
	client := &EntClient{DataBase: drv}
	called := false
	err := client.TransactionContextOptions(ctx, opts, func(tx dialect.Tx) error {
		called = true
		if err := tx.Exec(ctx, `UPDATE t SET a = ?`, []any{1}, nil); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("TransactionContextOptions() error = %v", err)
	}
	if !called || drv.beginTxCalls != 1 || drv.beginTxOpts != opts {
		t.Fatalf("TransactionContextOptions() called=%v calls=%d opts=%v", called, drv.beginTxCalls, drv.beginTxOpts)
	}
	if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE t SET a = $1` {
		t.Fatalf("TransactionContextOptions() exec = %v", drv.execQueries)
	}
	if drv.lastTx == nil || !drv.lastTx.committed {
		t.Fatalf("TransactionContextOptions() tx state = %+v, want committed", drv.lastTx)
	}

	beginErr := errors.New("begin with options failed")
	drv.beginTxErr = beginErr
	err = client.TransactionContextOptions(ctx, opts, func(tx dialect.Tx) error { return nil })
	if !errors.Is(err, beginErr) {
		t.Fatalf("TransactionContextOptions(begin error) error = %v, want %v", err, beginErr)
	}

	noOpts := &fakeDriver{dialectName: dialect.SQLite}
	noOptsClient := &EntClient{DataBase: noOpts}
	called = false
	err = noOptsClient.TransactionContextOptions(ctx, opts, func(tx dialect.Tx) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrTransactionUnsupported) || called {
		t.Fatalf("TransactionContextOptions(unsupported) error=%v called=%v", err, called)
	}
}

type fakeSQLResult struct {
	id   int64
	rows int64
	err  error
}

func (r fakeSQLResult) LastInsertId() (int64, error) { return r.id, r.err }
func (r fakeSQLResult) RowsAffected() (int64, error) { return r.rows, r.err }

func TestExecSqlResult(t *testing.T) {
	ctx := context.Background()
	want := fakeSQLResult{id: 7, rows: 2}
	drv := &fakeDriver{dialectName: dialect.Postgres, execResult: want}
	client := &EntClient{DataBase: drv}
	res, err := client.ExecSqlResultContext(ctx, `UPDATE t SET a = ? WHERE id = ?`, "x", 1)
	if err != nil {
		t.Fatalf("ExecSqlResultContext() error = %v", err)
	}
	id, _ := res.LastInsertId()
	rows, _ := res.RowsAffected()
	if id != 7 || rows != 2 {
		t.Fatalf("ExecSqlResultContext() result = (%d, %d), want (7, 2)", id, rows)
	}
	if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE t SET a = $1 WHERE id = $2` {
		t.Fatalf("ExecSqlResultContext() query = %v", drv.execQueries)
	}

	res, err = client.ExecSqlResult(`UPDATE t SET a = ?`, "y")
	if err != nil || res == nil {
		t.Fatalf("ExecSqlResult() result=%v err=%v", res, err)
	}

	execErr := errors.New("exec result boom")
	drv.execErr = execErr
	res, err = client.ExecSqlResult(`UPDATE t SET a = ?`, "y")
	if res != nil || !errors.Is(err, execErr) {
		t.Fatalf("ExecSqlResult(error) result=%v err=%v, want nil and %v", res, err, execErr)
	}

	res, err = client.ExecSqlResultContext(nil, `UPDATE t SET a = ?`, "y")
	if res != nil || !errors.Is(err, ErrNilContext) {
		t.Fatalf("ExecSqlResultContext(nil ctx) result=%v err=%v, want ErrNilContext", res, err)
	}
}

func TestQueryScanDefenses(t *testing.T) {
	var n int
	var nilClient *EntClient
	if err := nilClient.queryScan(&n, `SELECT 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil client queryScan() error = %v, want ErrNilDB", err)
	}
	emptyClient := &EntClient{}
	if err := emptyClient.queryScan(&n, `SELECT 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil DataBase queryScan() error = %v, want ErrNilDB", err)
	}

	client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}}
	if err := client.queryScanContext(nil, &n, `SELECT 1`); !errors.Is(err, ErrNilContext) {
		t.Fatalf("queryScanContext(nil ctx) error = %v, want ErrNilContext", err)
	}

	nilRows := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{nilRows: true}}}}
	if err := nilRows.queryScan(&n, `SELECT 1`); !errors.Is(err, ErrNilRows) {
		t.Fatalf("queryScan(nil rows) error = %v, want ErrNilRows", err)
	}

	closeErr := errors.New("close boom")
	closeClient := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{
		columns:  []string{"n"},
		values:   [][]driver.Value{{int64(5)}},
		closeErr: closeErr,
	}}}}
	n = 0
	err := closeClient.queryScan(&n, `SELECT n`)
	if !errors.Is(err, closeErr) {
		t.Fatalf("queryScan(close error) error = %v, want %v", err, closeErr)
	}
	if n != 5 {
		t.Fatalf("queryScan(close error) n = %d, want 5", n)
	}

	scanCloseClient := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{
		columns:  []string{"a", "b"},
		values:   [][]driver.Value{{int64(1), int64(2)}},
		closeErr: closeErr,
	}}}}
	if err := scanCloseClient.queryScan(&n, `SELECT a, b`); !errors.Is(err, closeErr) || !strings.Contains(err.Error(), "column count mismatch") {
		t.Fatalf("queryScan(scan+close error) error = %v, want joined errors", err)
	}
}

func TestQueryScanMapAndStructBranches(t *testing.T) {
	t.Run("map single and slice", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"id", "name"}, values: [][]driver.Value{{int64(1), "a"}}},
			{columns: []string{"id"}, values: [][]driver.Value{{int64(1)}, {int64(2)}}},
			{columns: []string{"id"}},
			{columns: []string{"id"}},
		}}
		client := &EntClient{DataBase: drv}
		var m map[string]any
		if err := client.queryScan(&m, `SELECT id, name`); err != nil || m["id"] != int64(1) || m["name"] != "a" {
			t.Fatalf("queryScan(map) = %#v, %v", m, err)
		}
		var maps []map[string]any
		if err := client.queryScan(&maps, `SELECT id`); err != nil || len(maps) != 2 {
			t.Fatalf("queryScan([]map) = %#v, %v", maps, err)
		}
		m = map[string]any{"keep": 1}
		if err := client.queryScan(&m, `SELECT id`); err != nil || m == nil || len(m) != 0 {
			t.Fatalf("queryScan(empty map) = %#v, %v, want non-nil empty map", m, err)
		}
		maps = []map[string]any{{"keep": 1}}
		if err := client.queryScan(&maps, `SELECT id`); err != nil || maps == nil || len(maps) != 0 {
			t.Fatalf("queryScan(empty []map) = %#v, %v, want non-nil empty slice", maps, err)
		}
	})

	t.Run("map scan error", func(t *testing.T) {
		for _, dest := range []any{new(map[string]any), new([]map[string]any)} {
			client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{
				columns: []string{"a", "b"},
				values:  [][]driver.Value{{int64(1)}},
			}}}}
			if err := client.queryScan(dest, `SELECT a, b`); err == nil {
				t.Fatalf("queryScan(%T scan error) want error, got nil", dest)
			}
		}
	})

	t.Run("columns errors", func(t *testing.T) {
		columnsErr := errors.New("columns boom")
		cases := []struct {
			name string
			new  func() any
		}{
			{"map", func() any { return new(map[string]any) }},
			{"map slice", func() any { return new([]map[string]any) }},
			{"struct", func() any { return new(fakeScanUser) }},
			{"struct slice", func() any { return new([]fakeScanUser) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{
					columnsErr: columnsErr,
				}}}}
				if err := client.queryScan(tc.new(), `SELECT 1`); !errors.Is(err, columnsErr) {
					t.Fatalf("queryScan(columns error) error = %v, want %v", err, columnsErr)
				}
			})
		}
	})

	t.Run("rows errors", func(t *testing.T) {
		rowsErr := errors.New("rows boom")
		cases := []struct {
			name string
			new  func() any
			resp fakeResponse
		}{
			{
				name: "single value after scan",
				new:  func() any { var v int; return &v },
				resp: fakeResponse{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}, rowErr: rowsErr},
			},
			{
				name: "single map after scan",
				new:  func() any { return new(map[string]any) },
				resp: fakeResponse{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}, rowErr: rowsErr},
			},
			{
				name: "single map no rows",
				new:  func() any { return new(map[string]any) },
				resp: fakeResponse{columns: []string{"n"}, rowErr: rowsErr},
			},
			{
				name: "map slice",
				new:  func() any { return new([]map[string]any) },
				resp: fakeResponse{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}, rowErr: rowsErr},
			},
			{
				name: "single struct after scan",
				new:  func() any { return new(fakeScanUser) },
				resp: fakeResponse{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}, rowErr: rowsErr},
			},
			{
				name: "single struct no rows",
				new:  func() any { return new(fakeScanUser) },
				resp: fakeResponse{columns: []string{"id", "name", "age"}, rowErr: rowsErr},
			},
			{
				name: "struct slice",
				new:  func() any { return new([]fakeScanUser) },
				resp: fakeResponse{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}, rowErr: rowsErr},
			},
			{
				name: "scalar slice",
				new:  func() any { return new([]int) },
				resp: fakeResponse{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}, rowErr: rowsErr},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{tc.resp}}}
				if err := client.queryScan(tc.new(), `SELECT 1`); !errors.Is(err, rowsErr) {
					t.Fatalf("queryScan(rows error) error = %v, want %v", err, rowsErr)
				}
			})
		}
	})

	t.Run("scan errors", func(t *testing.T) {
		cases := []struct {
			name string
			new  func() any
			resp fakeResponse
		}{
			{
				name: "single struct scan",
				new:  func() any { return new(fakeScanUser) },
				resp: fakeResponse{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a"}}},
			},
			{
				name: "struct slice scan",
				new:  func() any { return new([]fakeScanUser) },
				resp: fakeResponse{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a"}}},
			},
			{
				name: "direct slice scan",
				new:  func() any { return new([]any) },
				resp: fakeResponse{columns: []string{"a", "b"}, values: [][]driver.Value{{int64(1), int64(2)}}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{tc.resp}}}
				if err := client.queryScan(tc.new(), `SELECT 1`); err == nil {
					t.Fatal("queryScan(scan error) want error, got nil")
				}
			})
		}
	})

	t.Run("interface and pointer elements", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"name"}, values: [][]driver.Value{{"x"}}},
			{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
			{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(2), "b", int64(30)}}},
		}}
		client := &EntClient{DataBase: drv}
		var anys []any
		if err := client.queryScan(&anys, `SELECT name`); err != nil || len(anys) != 1 || anys[0] != "x" {
			t.Fatalf("queryScan([]any) = %#v, %v", anys, err)
		}
		var ptrs []*fakeScanUser
		if err := client.queryScan(&ptrs, `SELECT id, name, age`); err != nil || len(ptrs) != 1 || ptrs[0] == nil || ptrs[0].ID != 1 {
			t.Fatalf("queryScan([]*struct) = %#v, %v", ptrs, err)
		}
		var single *fakeScanUser
		if err := client.queryScan(&single, `SELECT id, name, age`); err != nil || single == nil || single.ID != 2 {
			t.Fatalf("queryScan(**struct) = %#v, %v", single, err)
		}
	})

	t.Run("raw bytes and byte slices", func(t *testing.T) {
		raw := []byte("abcd")
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"raw"}, values: [][]driver.Value{{raw}}},
			{columns: []string{"raw"}, values: [][]driver.Value{{raw}}},
			{columns: []string{"raw"}},
			{columns: []string{"raw"}, values: [][]driver.Value{{raw}, {raw}}},
		}}
		client := &EntClient{DataBase: drv}
		var rb sql.RawBytes
		if err := client.queryScan(&rb, `SELECT raw`); err != nil || string(rb) != "abcd" {
			t.Fatalf("queryScan(RawBytes) = %q, %v", rb, err)
		}
		raw[0] = 'z'
		if string(rb) != "abcd" {
			t.Fatalf("queryScan(RawBytes) was not cloned: %q", rb)
		}
		var rbs []sql.RawBytes
		if err := client.queryScan(&rbs, `SELECT raw`); err != nil || len(rbs) != 1 || string(rbs[0]) != "zbcd" {
			t.Fatalf("queryScan([]RawBytes) = %q, %v", rbs, err)
		}
		var nilRaw sql.RawBytes
		if err := client.queryScan(&nilRaw, `SELECT raw`); err != nil || nilRaw != nil {
			t.Fatalf("queryScan(empty RawBytes) = %#v, %v, want nil", nilRaw, err)
		}
		var blob []byte
		blob = []byte("old")
		if err := client.queryScan(&blob, `SELECT raw`); err != nil || string(blob) != "zbcd" {
			t.Fatalf("queryScan([]byte) = %q, %v", blob, err)
		}
	})
}

type ScanEmbeddedBase struct {
	Name string `sql:"name,omitempty"`
}

type ScanEmbeddedOuter struct {
	ScanEmbeddedBase
	ID int `json:"id,omitempty"`
}

type ScanPtrBase struct {
	Age  int
	City string
}

type ScanPtrOuter struct {
	*ScanPtrBase
	ID int
}

type ScanExcluded struct {
	ID       int
	internal string
	Secret   string `sql:"-"`
	Hidden   string `json:"-"`
}

type ScanShadowA struct {
	ID   int
	Name string
}

type ScanShadowB struct {
	ID   int
	Name string
}

type ScanShadow struct {
	ScanShadowA
	ScanShadowB
	ID int `sql:"id"`
}

type ScanAmbiguous struct {
	ScanShadowA
	ScanShadowB
}

func TestQueryScanStructMapping(t *testing.T) {
	t.Run("embedded and tags", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"id", "name"}, values: [][]driver.Value{{int64(1), "a"}}},
			{columns: []string{"id", "age", "city"}, values: [][]driver.Value{{int64(2), int64(30), "bj"}}},
		}}
		client := &EntClient{DataBase: drv}
		var out ScanEmbeddedOuter
		if err := client.queryScan(&out, `SELECT id, name`); err != nil || out.ID != 1 || out.Name != "a" {
			t.Fatalf("queryScan(embedded) = %+v, %v", out, err)
		}
		var ptrOut ScanPtrOuter
		if err := client.queryScan(&ptrOut, `SELECT id, age, city`); err != nil ||
			ptrOut.ID != 2 || ptrOut.ScanPtrBase == nil || ptrOut.Age != 30 || ptrOut.City != "bj" {
			t.Fatalf("queryScan(embedded ptr) = %+v, %v", ptrOut, err)
		}
	})

	t.Run("excluded fields", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"id"}, values: [][]driver.Value{{int64(1)}}},
			{columns: []string{"secret"}, values: [][]driver.Value{{"s"}}},
		}}
		client := &EntClient{DataBase: drv}
		var out ScanExcluded
		if err := client.queryScan(&out, `SELECT id`); err != nil || out.ID != 1 {
			t.Fatalf("queryScan(excluded ok) = %+v, %v", out, err)
		}
		if err := client.queryScan(&out, `SELECT secret`); err == nil {
			t.Fatal("queryScan(sql:\"-\") want unknown column error, got nil")
		}
	})

	t.Run("null fields preserved zero", func(t *testing.T) {
		client := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{
			columns: []string{"id", "name", "age"},
			values:  [][]driver.Value{{int64(1), nil, nil}},
		}}}}
		var user fakeScanUser
		if err := client.queryScan(&user, `SELECT id, name, age`); err != nil || user.ID != 1 || user.Name != "" || user.Age != 0 {
			t.Fatalf("queryScan(null fields) = %+v, %v", user, err)
		}
	})

	t.Run("shadowing and ambiguity", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"id"}, values: [][]driver.Value{{int64(9)}}},
			{columns: []string{"name"}, values: [][]driver.Value{{"x"}}},
		}}
		client := &EntClient{DataBase: drv}
		var shadow ScanShadow
		if err := client.queryScan(&shadow, `SELECT id`); err != nil || shadow.ID != 9 || shadow.ScanShadowA.ID != 0 {
			t.Fatalf("queryScan(shadow) = %+v, %v", shadow, err)
		}
		var ambiguous ScanAmbiguous
		if err := client.queryScan(&ambiguous, `SELECT name`); err == nil {
			t.Fatal("queryScan(ambiguous) want error, got nil")
		}
	})
}

func TestSelectByPageNegativeCount(t *testing.T) {
	drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
		{columns: []string{"count"}, values: [][]driver.Value{{int64(-1)}}},
	}}
	client := &EntClient{DataBase: drv}
	page := &PageData{Count: 9, PageCount: 3, PageSize: 2, PageCurrent: 1}
	var users []fakeScanUser
	err := client.SelectByPage(`SELECT id, name, age FROM users`, &users, page)
	if !errors.Is(err, sqlcontract.ErrInvalidCount) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPage(negative count) error = %v, want wrapped ErrInvalidCount", err)
	}
	if page.Count != 9 || page.PageCount != 3 || len(drv.queries) != 1 {
		t.Fatalf("SelectByPage(negative count) page=%+v queries=%d, want unchanged", page, len(drv.queries))
	}
}

func TestPostgresJSONBPlaceholderProtection(t *testing.T) {
	drv := &fakeDriver{dialectName: dialect.Postgres, responses: []fakeResponse{{
		columns: []string{"n"},
		values:  [][]driver.Value{{int64(1)}},
	}}}
	client := &EntClient{DataBase: drv}
	var n int
	err := client.QuerySql(&n, `SELECT data ?| array['a'] FROM t WHERE data ?& array['b'] AND data ? 'k' AND id = ?`, 7)
	if err != nil {
		t.Fatalf("QuerySql(JSONB) error = %v", err)
	}
	if len(drv.queries) != 1 {
		t.Fatalf("QuerySql(JSONB) queries = %d, want 1", len(drv.queries))
	}
	query := drv.queries[0]
	for _, want := range []string{"?|", "?&", "? 'k'", "id = $1"} {
		if !strings.Contains(query, want) {
			t.Fatalf("QuerySql(JSONB) query = %q, want %q preserved/rewritten", query, want)
		}
	}
	if len(drv.args[0]) != 1 || drv.args[0][0] != 7 {
		t.Fatalf("QuerySql(JSONB) args = %#v, want [7]", drv.args[0])
	}
}
