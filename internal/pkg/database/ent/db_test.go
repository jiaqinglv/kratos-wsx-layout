package entdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
)

func TestEntDialect(t *testing.T) {
	cases := []struct {
		name       string
		dt         DataType
		deviceName string
		wantEnt    string
		wantDriver string
	}{
		{name: "pg default", dt: DB_Pg, wantEnt: dialect.Postgres, wantDriver: "postgres"},
		{name: "pg custom", dt: DB_Pg, deviceName: "custom-pg", wantEnt: dialect.Postgres, wantDriver: "custom-pg"},
		{name: "mysql default", dt: DB_Mysql, wantEnt: dialect.MySQL, wantDriver: "mysql"},
		{name: "mysql custom", dt: DB_Mysql, deviceName: "custom-mysql", wantEnt: dialect.MySQL, wantDriver: "custom-mysql"},
		{name: "sqlite default", dt: DB_SqlLite, wantEnt: dialect.SQLite, wantDriver: "sqlite"},
		{name: "sqlite custom", dt: DB_SQLite, deviceName: "custom-sqlite", wantEnt: dialect.SQLite, wantDriver: "custom-sqlite"},
		{name: "clickhouse default", dt: DB_ClientHouse, wantEnt: "clickhouse", wantDriver: "clickhouse"},
		{name: "clickhouse alias", dt: DB_ClickHouse, deviceName: "custom-ch", wantEnt: "clickhouse", wantDriver: "custom-ch"},
		{name: "sqlserver default", dt: DB_SqlServer, wantEnt: "sqlserver", wantDriver: "mssql"},
		{name: "sqlserver alias", dt: DB_SQLServer, deviceName: "custom-mssql", wantEnt: "sqlserver", wantDriver: "custom-mssql"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotEnt, gotDriver, err := entDialect(tc.dt, tc.deviceName)
			if err != nil {
				t.Fatalf("entDialect() error = %v", err)
			}
			if gotEnt != tc.wantEnt || gotDriver != tc.wantDriver {
				t.Fatalf("entDialect() = (%q, %q), want (%q, %q)", gotEnt, gotDriver, tc.wantEnt, tc.wantDriver)
			}
		})
	}

	if _, _, err := entDialect("unknown", ""); err == nil {
		t.Fatal("entDialect(unknown) want error, got nil")
	}
}

func TestEntPlaceholderStyle(t *testing.T) {
	cases := []struct {
		name       string
		entName    string
		driverName string
		want       string
	}{
		{name: "postgres", entName: dialect.Postgres, driverName: "pgx", want: "postgres"},
		{name: "sqlserver mssql", entName: "sqlserver", driverName: "mssql", want: ""},
		{name: "sqlserver native", entName: "sqlserver", driverName: "sqlserver", want: "sqlserver"},
		{name: "mysql", entName: dialect.MySQL, driverName: "mysql", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := entPlaceholderStyle(tc.entName, tc.driverName); got != tc.want {
				t.Fatalf("entPlaceholderStyle() = %q, want %q", got, tc.want)
			}
		})
	}
}

type fakeResponse struct {
	columns    []string
	values     [][]driver.Value
	err        error
	rowErr     error
	columnsErr error
	closeErr   error
	scanErr    error
	delay      time.Duration
	nilRows    bool
}

type fakeDriver struct {
	dialectName string
	queries     []string
	args        [][]any
	queryCtx    []context.Context
	execQueries []string
	execArgs    [][]any
	execCtx     []context.Context
	responses   []fakeResponse

	execErr     error
	execResult  sql.Result
	txErr       error
	commitErr   error
	commitPanic bool
	rollbackErr error
	txCtx       context.Context
	lastTx      *fakeTx
	queryDelay  time.Duration
	closeCount  int
	closeErr    error
}

func (d *fakeDriver) Exec(ctx context.Context, query string, args, v any) error {
	d.execQueries = append(d.execQueries, query)
	d.execCtx = append(d.execCtx, ctx)
	if a, ok := args.([]any); ok {
		if a == nil {
			d.execArgs = append(d.execArgs, nil)
		} else {
			d.execArgs = append(d.execArgs, append([]any{}, a...))
		}
	} else if args == nil {
		d.execArgs = append(d.execArgs, nil)
	} else {
		d.execArgs = append(d.execArgs, []any{args})
	}
	if d.execErr != nil {
		return d.execErr
	}
	if result, ok := v.(*sql.Result); ok {
		*result = d.execResult
	}
	return nil
}

func (d *fakeDriver) Query(ctx context.Context, query string, args, v any) error {
	d.queries = append(d.queries, query)
	d.queryCtx = append(d.queryCtx, ctx)
	if a, ok := args.([]any); ok {
		if a == nil {
			d.args = append(d.args, nil)
		} else {
			d.args = append(d.args, append([]any{}, a...))
		}
	} else if args == nil {
		d.args = append(d.args, nil)
	} else {
		d.args = append(d.args, []any{args})
	}
	if len(d.responses) == 0 {
		return errors.New("fakeDriver: no response")
	}
	resp := d.responses[0]
	d.responses = d.responses[1:]
	delay := d.queryDelay
	if resp.delay > 0 {
		delay = resp.delay
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	if resp.err != nil {
		return resp.err
	}
	rows, ok := v.(*entsql.Rows)
	if !ok {
		return fmt.Errorf("fakeDriver: invalid rows destination %T", v)
	}
	if resp.nilRows {
		*rows = entsql.Rows{}
		return nil
	}
	*rows = entsql.Rows{ColumnScanner: &fakeRows{
		columns:    resp.columns,
		values:     resp.values,
		err:        resp.rowErr,
		columnsErr: resp.columnsErr,
		closeErr:   resp.closeErr,
		scanErr:    resp.scanErr,
	}}
	return nil
}

func (d *fakeDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	d.txCtx = ctx
	if d.txErr != nil {
		return nil, d.txErr
	}
	tx := &fakeTx{drv: d, commitErr: d.commitErr, commitPanic: d.commitPanic, rollbackErr: d.rollbackErr}
	d.lastTx = tx
	return tx, nil
}

type fakeTx struct {
	drv         *fakeDriver
	committed   bool
	rolledBack  bool
	commitErr   error
	commitPanic bool
	rollbackErr error
}

func (t *fakeTx) Exec(ctx context.Context, query string, args, v any) error {
	return t.drv.Exec(ctx, query, args, v)
}

func (t *fakeTx) Query(ctx context.Context, query string, args, v any) error {
	return t.drv.Query(ctx, query, args, v)
}

func (t *fakeTx) Commit() error {
	t.committed = true
	if t.commitPanic {
		panic("commit panic")
	}
	return t.commitErr
}

func (t *fakeTx) Rollback() error {
	t.rolledBack = true
	return t.rollbackErr
}

func (d *fakeDriver) Close() error {
	d.closeCount++
	return d.closeErr
}

func (d *fakeDriver) Dialect() string {
	if d.dialectName == "" {
		return dialect.SQLite
	}
	return d.dialectName
}

type fakeRows struct {
	columns    []string
	values     [][]driver.Value
	idx        int
	err        error
	columnsErr error
	closeErr   error
	scanErr    error
}

func (r *fakeRows) Close() error                            { return r.closeErr }
func (r *fakeRows) ColumnTypes() ([]*sql.ColumnType, error) { return nil, nil }
func (r *fakeRows) Columns() ([]string, error)              { return r.columns, r.columnsErr }
func (r *fakeRows) Err() error                              { return r.err }
func (r *fakeRows) Next() bool {
	if r.idx < len(r.values) {
		r.idx++
		return true
	}
	return false
}
func (r *fakeRows) NextResultSet() bool { return false }

func (r *fakeRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	if r.idx == 0 || r.idx > len(r.values) {
		return sql.ErrNoRows
	}
	row := r.values[r.idx-1]
	if len(dest) != len(row) {
		return fmt.Errorf("fakeRows: column count mismatch %d != %d", len(dest), len(row))
	}
	for i, v := range row {
		if v == nil {
			continue
		}
		switch p := dest[i].(type) {
		case *any:
			*p = v
		case *[]byte:
			switch vv := v.(type) {
			case []byte:
				*p = vv
			case string:
				*p = []byte(vv)
			default:
				return fmt.Errorf("fakeRows: unsupported bytes value %T", v)
			}
		case **[]byte:
			switch vv := v.(type) {
			case []byte:
				val := append([]byte(nil), vv...)
				*p = &val
			case string:
				val := []byte(vv)
				*p = &val
			default:
				return fmt.Errorf("fakeRows: unsupported bytes value %T", v)
			}
		case *sql.RawBytes:
			switch vv := v.(type) {
			case []byte:
				*p = sql.RawBytes(vv)
			case string:
				*p = sql.RawBytes(vv)
			default:
				return fmt.Errorf("fakeRows: unsupported raw bytes value %T", v)
			}
		case **sql.RawBytes:
			switch vv := v.(type) {
			case []byte:
				val := sql.RawBytes(vv)
				*p = &val
			case string:
				val := sql.RawBytes(vv)
				*p = &val
			default:
				return fmt.Errorf("fakeRows: unsupported raw bytes value %T", v)
			}
		case *int:
			n, ok := v.(int64)
			if !ok {
				return fmt.Errorf("fakeRows: unsupported int value %T", v)
			}
			*p = int(n)
		case **int:
			n, ok := v.(int64)
			if !ok {
				return fmt.Errorf("fakeRows: unsupported int value %T", v)
			}
			val := int(n)
			*p = &val
		case *int64:
			n, ok := v.(int64)
			if !ok {
				return fmt.Errorf("fakeRows: unsupported int64 value %T", v)
			}
			*p = n
		case **int64:
			n, ok := v.(int64)
			if !ok {
				return fmt.Errorf("fakeRows: unsupported int64 value %T", v)
			}
			val := n
			*p = &val
		case *string:
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("fakeRows: unsupported string value %T", v)
			}
			*p = s
		case **string:
			s, ok := v.(string)
			if !ok {
				return fmt.Errorf("fakeRows: unsupported string value %T", v)
			}
			val := s
			*p = &val
		default:
			return fmt.Errorf("fakeRows: unsupported destination %T", dest[i])
		}
	}
	return nil
}

type fakeScanUser struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Age  int    `json:"age"`
}

func TestQueryScanEdges(t *testing.T) {
	ec := &EntClient{}
	var n int
	if err := ec.queryScan(nil, `SELECT 1`); !errors.Is(err, ErrNilDestination) {
		t.Fatalf("queryScan(nil) error = %v, want ErrNilDestination", err)
	}

	n = 42
	noRows := &EntClient{DataBase: &fakeDriver{
		responses: []fakeResponse{{err: sql.ErrNoRows}},
	}}
	if err := noRows.queryScan(&n, `SELECT 1`); err != nil || n != 0 {
		t.Fatalf("queryScan(sql.ErrNoRows) = %d, %v; want 0, nil", n, err)
	}
	users := []fakeScanUser{{ID: 1}}
	noRows = &EntClient{DataBase: &fakeDriver{
		responses: []fakeResponse{{err: sql.ErrNoRows}},
	}}
	if err := noRows.queryScan(&users, `SELECT 1`); err != nil || users == nil || len(users) != 0 {
		t.Fatalf("queryScan(slice ErrNoRows) = %#v, %v; want empty non-nil slice", users, err)
	}
	user := fakeScanUser{ID: 1}
	noRows = &EntClient{DataBase: &fakeDriver{
		responses: []fakeResponse{{err: sql.ErrNoRows}},
	}}
	if err := noRows.queryScan(&user, `SELECT 1`); err != nil || user != (fakeScanUser{}) {
		t.Fatalf("queryScan(struct ErrNoRows) = %+v, %v; want zero value", user, err)
	}

	// rows.Err 返回错误
	n = 42
	rowsErr := &EntClient{DataBase: &fakeDriver{
		responses: []fakeResponse{{columns: []string{"n"}, rowErr: errors.New("rows error")}},
	}}
	if err := rowsErr.queryScan(&n, `SELECT 1`); err == nil || err.Error() != "rows error" {
		t.Fatalf("queryScan(rows.Err) error = %v, want rows error", err)
	}

	// 无行且 Err 为 nil 时清零
	n = 42
	emptyRows := &EntClient{DataBase: &fakeDriver{
		responses: []fakeResponse{{columns: []string{"n"}}},
	}}
	if err := emptyRows.queryScan(&n, `SELECT 1`); err != nil || n != 0 {
		t.Fatalf("queryScan(empty rows) = %d, %v; want 0, nil", n, err)
	}

	// rows.Scan 失败
	scanErr := &EntClient{DataBase: &fakeDriver{
		responses: []fakeResponse{{columns: []string{"a", "b"}, values: [][]driver.Value{{int64(1), int64(2)}}}},
	}}
	if err := scanErr.queryScan(&n, `SELECT 1, 2`); err == nil {
		t.Fatal("queryScan(scan error) want error, got nil")
	}
}

func TestRewriteSQLNilDataBase(t *testing.T) {
	ec := &EntClient{}
	if got := ec.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL() = %q, want unchanged", got)
	}
}

func TestSelectByPageSQLServerDialect(t *testing.T) {
	drv := &fakeDriver{
		dialectName: "sqlserver",
		responses: []fakeResponse{
			{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
		},
	}
	client := &EntClient{DataBase: drv, PlaceholderStyle: "sqlserver"}
	page := &PageData{PageSize: 10, PageCurrent: 2}
	var users []fakeScanUser
	if err := client.SelectByPage(`SELECT id, name, age FROM users ORDER BY id`, &users, page); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if page.Count != 1 || page.PageCount != 1 {
		t.Fatalf("SelectByPage() page = %+v, want Count=1 PageCount=1", page)
	}
	if len(users) != 1 || users[0].ID != 1 || users[0].Name != "a" || users[0].Age != 20 {
		t.Fatalf("SelectByPage() users = %+v", users)
	}
	if len(drv.queries) != 2 {
		t.Fatalf("queries len = %d, want 2", len(drv.queries))
	}
	if drv.queries[0] != "SELECT COUNT(*) FROM (SELECT id, name, age FROM users\n) x" {
		t.Fatalf("SelectByPage() count query = %q", drv.queries[0])
	}
	if drv.queries[1] != "SELECT id, name, age FROM users ORDER BY id\nOFFSET @p1 ROWS FETCH NEXT @p2 ROWS ONLY" {
		t.Fatalf("SelectByPage() sqlserver query = %q", drv.queries[1])
	}
	if len(drv.args[1]) != 2 || drv.args[1][0] != int64(10) || drv.args[1][1] != 10 {
		t.Fatalf("SelectByPage() sqlserver args = %#v, want [10 10]", drv.args[1])
	}
}

func TestSelectByPageSQLServerWithoutOrderBy(t *testing.T) {
	drv := &fakeDriver{
		dialectName: "sqlserver",
		responses: []fakeResponse{
			{columns: []string{"count"}, values: [][]driver.Value{{int64(0)}}},
			{columns: []string{"id", "name", "age"}},
		},
	}
	client := &EntClient{DataBase: drv, PlaceholderStyle: "sqlserver"}
	page := &PageData{PageSize: 5, PageCurrent: 1}
	var users []fakeScanUser
	if err := client.SelectByPage(`SELECT id, name, age FROM users`, &users, page); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if len(drv.queries) != 2 {
		t.Fatalf("queries len = %d, want 2", len(drv.queries))
	}
	want := "SELECT id, name, age FROM users\nORDER BY (SELECT NULL) OFFSET @p1 ROWS FETCH NEXT @p2 ROWS ONLY"
	if drv.queries[1] != want {
		t.Fatalf("SelectByPage() query = %q, want %q", drv.queries[1], want)
	}
	if page.Count != 0 || page.PageCount != 0 || len(users) != 0 || users == nil {
		t.Fatalf("SelectByPage() page=%+v users=%#v", page, users)
	}
}

func TestPostgresPlaceholderRewrite(t *testing.T) {
	drv := &fakeDriver{
		dialectName: dialect.Postgres,
		responses: []fakeResponse{
			{columns: []string{"count"}, values: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
		},
	}
	client := &EntClient{DataBase: drv}
	page := &PageData{PageSize: 1, PageCurrent: 1}
	var users []fakeScanUser
	if err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page, 18); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if len(drv.queries) != 2 {
		t.Fatalf("queries len = %d, want 2", len(drv.queries))
	}
	wantCount := "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= $1\n) x"
	wantData := "SELECT id, name, age FROM users WHERE age >= $1 ORDER BY id\nLIMIT $2 OFFSET $3"
	if drv.queries[0] != wantCount {
		t.Fatalf("SelectByPage() count query = %q, want %q", drv.queries[0], wantCount)
	}
	if drv.queries[1] != wantData {
		t.Fatalf("SelectByPage() data query = %q, want %q", drv.queries[1], wantData)
	}
	if len(drv.args[0]) != 1 || drv.args[0][0] != 18 {
		t.Fatalf("SelectByPage() count args = %#v", drv.args[0])
	}
	if len(drv.args[1]) != 3 || drv.args[1][0] != 18 || drv.args[1][1] != 1 || drv.args[1][2] != int64(0) {
		t.Fatalf("SelectByPage() data args = %#v", drv.args[1])
	}

	if err := client.ExecSql(`UPDATE users SET name = ? WHERE id = ? AND note <> '?'`, "n", 1); err != nil {
		t.Fatalf("ExecSql() error = %v", err)
	}
	if len(drv.execQueries) != 1 {
		t.Fatalf("execQueries len = %d, want 1", len(drv.execQueries))
	}
	wantExec := "UPDATE users SET name = $1 WHERE id = $2 AND note <> '?'"
	if drv.execQueries[0] != wantExec {
		t.Fatalf("ExecSql() query = %q, want %q", drv.execQueries[0], wantExec)
	}
}

func TestDestinationValidatedBeforeQuery(t *testing.T) {
	drv := &fakeDriver{dialectName: dialect.SQLite}
	client := &EntClient{DataBase: drv}
	var users []fakeScanUser
	if err := client.SelectByPage(`SELECT * FROM users`, users, &PageData{PageSize: 1, PageCurrent: 1}); !errors.Is(err, ErrNilDestination) {
		t.Fatalf("SelectByPage() error = %v, want ErrNilDestination", err)
	}
	if len(drv.queries) != 0 {
		t.Fatalf("SelectByPage() executed %d queries, want 0", len(drv.queries))
	}
	page := &PageData{PageSize: 1, PageCurrent: 1}
	if err := client.SelectByPage(`SELECT * FROM not_exists`, fakeScanUser{}, page); !errors.Is(err, ErrNilDestination) {
		t.Fatalf("SelectByPage() non-pointer error = %v, want ErrNilDestination", err)
	}
	if page.Count != 0 || page.PageCount != 0 || len(drv.queries) != 0 {
		t.Fatalf("SelectByPage() page=%+v queries=%d", page, len(drv.queries))
	}
}

func TestTransactionUnsupportedForClickHouse(t *testing.T) {
	client := &EntClient{DataBase: &fakeDriver{dialectName: "clickhouse"}}
	if err := client.Transaction(func(tx dialect.Tx) error { return nil }); !errors.Is(err, ErrTransactionUnsupported) {
		t.Fatalf("Transaction() error = %v, want ErrTransactionUnsupported", err)
	}
	if err := client.ExecTrans(`INSERT INTO t VALUES (?)`, 1); !errors.Is(err, ErrTransactionUnsupported) {
		t.Fatalf("ExecTrans() error = %v, want ErrTransactionUnsupported", err)
	}
}

func TestMSSQLDriverDoesNotRewritePlaceholders(t *testing.T) {
	drv := &fakeDriver{dialectName: "sqlserver"}
	// 模拟 NewEntClient 使用默认 mssql 驱动时解析出的占位符策略。
	client := &EntClient{DataBase: drv}
	if err := client.ExecSql(`UPDATE users SET name = ? WHERE id = ?`, "a", 1); err != nil {
		t.Fatalf("ExecSql() error = %v", err)
	}
	if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE users SET name = ? WHERE id = ?` {
		t.Fatalf("ExecSql() query = %v, want original ? placeholders", drv.execQueries)
	}
}

func TestTransactionRewritesPlaceholders(t *testing.T) {
	drv := &fakeDriver{
		dialectName: dialect.Postgres,
		responses:   []fakeResponse{{columns: []string{"x"}}},
	}
	client := &EntClient{DataBase: drv}
	err := client.Transaction(func(tx dialect.Tx) error {
		if err := tx.Exec(context.Background(), `UPDATE users SET name = ? WHERE id = ?`, []any{"n", 1}, nil); err != nil {
			return err
		}
		var rows entsql.Rows
		return tx.Query(context.Background(), `SELECT * FROM users WHERE id = ?`, []any{1}, &rows)
	})
	if err != nil {
		t.Fatalf("Transaction() error = %v", err)
	}
	if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE users SET name = $1 WHERE id = $2` {
		t.Fatalf("Transaction() exec query = %v, want rewritten placeholders", drv.execQueries)
	}
	if len(drv.queries) != 1 || drv.queries[0] != `SELECT * FROM users WHERE id = $1` {
		t.Fatalf("Transaction() query = %v, want rewritten placeholders", drv.queries)
	}
}

func TestRewriteSQLPlaceholderStyleAndFallback(t *testing.T) {
	client := &EntClient{DataBase: &fakeDriver{dialectName: "sqlserver"}, PlaceholderStyle: "sqlserver"}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
		t.Fatalf("rewriteSQL() = %q, want SQL Server placeholders", got)
	}
	sqlite := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}}
	if got := sqlite.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL(sqlite) = %q, want unchanged", got)
	}
}

func TestDriverAndDBAccessors(t *testing.T) {
	var nilClient *EntClient
	if nilClient.Driver() != nil {
		t.Fatalf("nil Driver() = %v, want nil", nilClient.Driver())
	}
	if _, err := nilClient.DB(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil DB() error = %v, want ErrNilDB", err)
	}
	drv := &fakeDriver{dialectName: dialect.SQLite}
	client := &EntClient{DataBase: drv}
	if client.Driver() != drv {
		t.Fatalf("Driver() = %v, want underlying driver", client.Driver())
	}
	if _, err := client.DB(); !errors.Is(err, ErrNoUnderlyingDB) {
		t.Fatalf("DB(fake) error = %v, want ErrNoUnderlyingDB", err)
	}
}

func TestQueryScanScalarSlices(t *testing.T) {
	t.Run("ints", func(t *testing.T) {
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"n"},
			values:  [][]driver.Value{{int64(1)}, {int64(2)}},
		}}}}
		values := []int{9}
		if err := client.queryScan(&values, `SELECT n`); err != nil {
			t.Fatalf("queryScan([]int) error = %v", err)
		}
		if len(values) != 2 || values[0] != 1 || values[1] != 2 {
			t.Fatalf("queryScan([]int) = %v, want [1 2]", values)
		}
	})

	t.Run("empty non-nil", func(t *testing.T) {
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"n"},
		}}}}
		values := []int{9}
		if err := client.queryScan(&values, `SELECT n`); err != nil {
			t.Fatalf("queryScan(empty []int) error = %v", err)
		}
		if values == nil || len(values) != 0 {
			t.Fatalf("queryScan(empty []int) = %#v, want non-nil empty slice", values)
		}
	})

	t.Run("pointer elements", func(t *testing.T) {
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"n"},
			values:  [][]driver.Value{{int64(5)}, {nil}},
		}}}}
		values := []*int{}
		if err := client.queryScan(&values, `SELECT n`); err != nil {
			t.Fatalf("queryScan([]*int) error = %v", err)
		}
		if len(values) != 2 || values[0] == nil || *values[0] != 5 || values[1] != nil {
			t.Fatalf("queryScan([]*int) = %#v, want [5 nil]", values)
		}
	})

	t.Run("rows err", func(t *testing.T) {
		rowsErr := errors.New("scalar rows error")
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"n"},
			rowErr:  rowsErr,
		}}}}
		values := []int{9}
		if err := client.queryScan(&values, `SELECT n`); !errors.Is(err, rowsErr) {
			t.Fatalf("queryScan([]int rows.Err) error = %v, want %v", err, rowsErr)
		}
	})

	t.Run("scan err", func(t *testing.T) {
		client := &EntClient{DataBase: &fakeDriver{responses: []fakeResponse{{
			columns: []string{"n"},
			values:  [][]driver.Value{{"bad"}},
		}}}}
		values := []int{}
		if err := client.queryScan(&values, `SELECT n`); err == nil {
			t.Fatal("queryScan([]int scan error) want error, got nil")
		}
	})
}

func TestContextNilAndPropagation(t *testing.T) {
	drv := &fakeDriver{dialectName: dialect.SQLite}
	client := &EntClient{DataBase: drv}
	var users []fakeScanUser
	page := &PageData{PageSize: 1, PageCurrent: 1}

	if err := client.QuerySqlContext(nil, &users, `SELECT 1`); !errors.Is(err, ErrNilContext) {
		t.Fatalf("QuerySqlContext(nil) error = %v, want ErrNilContext", err)
	}
	if err := client.ExecSqlContext(nil, `SELECT 1`); !errors.Is(err, ErrNilContext) {
		t.Fatalf("ExecSqlContext(nil) error = %v, want ErrNilContext", err)
	}
	if err := client.SelectByPageContext(nil, `SELECT 1`, &users, page); !errors.Is(err, ErrNilContext) {
		t.Fatalf("SelectByPageContext(nil) error = %v, want ErrNilContext", err)
	}
	if err := client.ExecTransContext(nil, `SELECT 1`); !errors.Is(err, ErrNilContext) {
		t.Fatalf("ExecTransContext(nil) error = %v, want ErrNilContext", err)
	}
	if err := client.TransactionContext(nil, func(tx dialect.Tx) error { return nil }); !errors.Is(err, ErrNilContext) {
		t.Fatalf("TransactionContext(nil) error = %v, want ErrNilContext", err)
	}

	type ctxKey int
	ctxQuery := context.WithValue(context.Background(), ctxKey(1), "query")
	drv.responses = []fakeResponse{{columns: []string{"n"}, values: [][]driver.Value{{int64(3)}}}}
	var n int
	if err := client.QuerySqlContext(ctxQuery, &n, `SELECT n`); err != nil {
		t.Fatalf("QuerySqlContext() error = %v", err)
	}
	if n != 3 || len(drv.queryCtx) != 1 || drv.queryCtx[0] != ctxQuery {
		t.Fatalf("QuerySqlContext() n=%d ctx=%v, want 3 and propagated ctx", n, drv.queryCtx)
	}

	ctxExec := context.WithValue(context.Background(), ctxKey(2), "exec")
	if err := client.ExecSqlContext(ctxExec, `UPDATE t SET n = ?`, 1); err != nil {
		t.Fatalf("ExecSqlContext() error = %v", err)
	}
	if len(drv.execCtx) != 1 || drv.execCtx[0] != ctxExec {
		t.Fatalf("ExecSqlContext() ctx = %v, want propagated ctx", drv.execCtx)
	}

	ctxPage := context.WithValue(context.Background(), ctxKey(3), "page")
	drv.responses = []fakeResponse{
		{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
		{columns: []string{"n"}, values: [][]driver.Value{{int64(4)}}},
	}
	drv.queries, drv.args, drv.queryCtx = nil, nil, nil
	var pageN int
	if err := client.SelectByPageContext(ctxPage, `SELECT n FROM t ORDER BY n`, &pageN, page); err != nil {
		t.Fatalf("SelectByPageContext() error = %v", err)
	}
	if pageN != 4 || len(drv.queryCtx) != 2 || drv.queryCtx[0] != ctxPage || drv.queryCtx[1] != ctxPage {
		t.Fatalf("SelectByPageContext() pageN=%d ctx=%v, want propagated ctx", pageN, drv.queryCtx)
	}

	ctxTx := context.WithValue(context.Background(), ctxKey(4), "tx")
	ctxInner := context.WithValue(context.Background(), ctxKey(5), "tx-exec")
	drv.execCtx = nil
	if err := client.TransactionContext(ctxTx, func(tx dialect.Tx) error {
		return tx.Exec(ctxInner, `UPDATE t SET n = ?`, []any{1}, nil)
	}); err != nil {
		t.Fatalf("TransactionContext() error = %v", err)
	}
	if drv.txCtx != ctxTx || len(drv.execCtx) != 1 || drv.execCtx[0] != ctxInner {
		t.Fatalf("TransactionContext() txCtx=%v execCtx=%v, want propagated ctx", drv.txCtx, drv.execCtx)
	}
	if drv.lastTx == nil || !drv.lastTx.committed || drv.lastTx.rolledBack {
		t.Fatalf("TransactionContext() tx state = %+v, want committed without rollback", drv.lastTx)
	}

	ctxTrans := context.WithValue(context.Background(), ctxKey(6), "trans")
	drv.execCtx = nil
	if err := client.ExecTransContext(ctxTrans, `UPDATE t SET n = ?`, 2); err != nil {
		t.Fatalf("ExecTransContext() error = %v", err)
	}
	if drv.txCtx != ctxTrans || len(drv.execCtx) != 1 || drv.execCtx[0] != ctxTrans {
		t.Fatalf("ExecTransContext() txCtx=%v execCtx=%v, want propagated ctx", drv.txCtx, drv.execCtx)
	}
}

func TestTransactionContextStates(t *testing.T) {
	ctx := context.Background()

	t.Run("commit and normalize", func(t *testing.T) {
		drv := &fakeDriver{
			dialectName: dialect.Postgres,
			responses:   []fakeResponse{{columns: []string{"id"}, values: [][]driver.Value{{int64(1)}}}},
		}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
			if err := tx.Exec(ctx, `UPDATE users SET name = ? WHERE id = ?;`, []any{"n", 1}, nil); err != nil {
				return err
			}
			var rows entsql.Rows
			return tx.Query(ctx, `SELECT * FROM users WHERE id = ?;`, []any{1}, &rows)
		})
		if err != nil {
			t.Fatalf("TransactionContext() error = %v", err)
		}
		if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE users SET name = $1 WHERE id = $2` {
			t.Fatalf("TransactionContext() exec query = %v", drv.execQueries)
		}
		if len(drv.queries) != 1 || drv.queries[0] != `SELECT * FROM users WHERE id = $1` {
			t.Fatalf("TransactionContext() query = %v", drv.queries)
		}
		if drv.lastTx == nil || !drv.lastTx.committed || drv.lastTx.rolledBack {
			t.Fatalf("TransactionContext() tx state = %+v, want committed", drv.lastTx)
		}
	})

	t.Run("callback error rollback", func(t *testing.T) {
		boom := errors.New("boom")
		drv := &fakeDriver{dialectName: dialect.SQLite}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error { return boom })
		if !errors.Is(err, boom) {
			t.Fatalf("TransactionContext() error = %v, want %v", err, boom)
		}
		if drv.lastTx == nil || drv.lastTx.committed || !drv.lastTx.rolledBack {
			t.Fatalf("TransactionContext() tx state = %+v, want rolled back", drv.lastTx)
		}
	})

	t.Run("callback panic rollback", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		client := &EntClient{DataBase: drv}
		func() {
			defer func() {
				if r := recover(); r != "tx panic" {
					t.Fatalf("TransactionContext() panic = %v, want tx panic", r)
				}
				if drv.lastTx == nil || drv.lastTx.committed || !drv.lastTx.rolledBack {
					t.Fatalf("TransactionContext() tx state = %+v, want rolled back", drv.lastTx)
				}
			}()
			_ = client.TransactionContext(ctx, func(tx dialect.Tx) error { panic("tx panic") })
		}()
	})

	t.Run("commit error does not rollback", func(t *testing.T) {
		commitErr := errors.New("commit failed")
		drv := &fakeDriver{dialectName: dialect.SQLite, commitErr: commitErr}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error { return nil })
		if !errors.Is(err, commitErr) {
			t.Fatalf("TransactionContext() error = %v, want %v", err, commitErr)
		}
		if drv.lastTx == nil || !drv.lastTx.committed || drv.lastTx.rolledBack {
			t.Fatalf("TransactionContext() tx state = %+v, want commit without rollback", drv.lastTx)
		}
	})

	t.Run("commit panic does not rollback", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, commitPanic: true}
		client := &EntClient{DataBase: drv}
		func() {
			defer func() {
				if r := recover(); r != "commit panic" {
					t.Fatalf("TransactionContext() panic = %v, want commit panic", r)
				}
				if drv.lastTx == nil || !drv.lastTx.committed || drv.lastTx.rolledBack {
					t.Fatalf("TransactionContext() tx state = %+v, want commit without rollback", drv.lastTx)
				}
			}()
			_ = client.TransactionContext(ctx, func(tx dialect.Tx) error { return nil })
		}()
	})

	t.Run("begin error", func(t *testing.T) {
		beginErr := errors.New("begin failed")
		drv := &fakeDriver{dialectName: dialect.SQLite, txErr: beginErr}
		client := &EntClient{DataBase: drv}
		err := client.TransactionContext(ctx, func(tx dialect.Tx) error { return nil })
		if !errors.Is(err, beginErr) {
			t.Fatalf("TransactionContext() error = %v, want %v", err, beginErr)
		}
		if drv.lastTx != nil {
			t.Fatalf("TransactionContext() lastTx = %+v, want nil", drv.lastTx)
		}
	})
}

func TestTransactionUnsupportedClickHousePrefix(t *testing.T) {
	client := &EntClient{DataBase: &fakeDriver{dialectName: " ClickHouse-Go "}}
	if err := client.TransactionContext(context.Background(), func(tx dialect.Tx) error { return nil }); !errors.Is(err, ErrTransactionUnsupported) {
		t.Fatalf("TransactionContext() error = %v, want ErrTransactionUnsupported", err)
	}
}

func TestSelectByPagePlaceholderMismatch(t *testing.T) {
	drv := &fakeDriver{dialectName: dialect.SQLite}
	client := &EntClient{DataBase: drv}
	var users []fakeScanUser

	page := &PageData{Count: 7, PageCount: 3, PageSize: 10, PageCurrent: 1}
	err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page)
	if !errors.Is(err, ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") || !strings.Contains(err.Error(), "SQL has 1 placeholders, got 0 args") {
		t.Fatalf("SelectByPage(missing arg) error = %v, want count placeholder mismatch", err)
	}
	if page.Count != 7 || page.PageCount != 3 || len(drv.queries) != 0 {
		t.Fatalf("SelectByPage(missing arg) page=%+v queries=%d", page, len(drv.queries))
	}

	page = &PageData{Count: 7, PageCount: 3, PageSize: 10, PageCurrent: 1}
	err = client.SelectByPage(`SELECT id, name, age FROM users ORDER BY id`, &users, page, 1)
	if !errors.Is(err, ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") || !strings.Contains(err.Error(), "SQL has 2 placeholders, got 3 args") {
		t.Fatalf("SelectByPage(extra arg) error = %v, want data placeholder mismatch", err)
	}
	if page.Count != 7 || page.PageCount != 3 || len(drv.queries) != 0 {
		t.Fatalf("SelectByPage(extra arg) page=%+v queries=%d", page, len(drv.queries))
	}
}

func TestSelectByPageErrorWrappingKeepsPage(t *testing.T) {
	query := `SELECT id, name, age FROM users ORDER BY id`

	t.Run("count query error", func(t *testing.T) {
		countErr := errors.New("count boom")
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{err: countErr}}}
		client := &EntClient{DataBase: drv}
		page := &PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var users []fakeScanUser
		err := client.SelectByPage(query, &users, page)
		if !errors.Is(err, countErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
			t.Fatalf("SelectByPage() error = %v, want wrapped count query error", err)
		}
		if page.Count != 7 || page.PageCount != 3 || len(drv.queries) != 1 {
			t.Fatalf("SelectByPage() page=%+v queries=%d, want unchanged page", page, len(drv.queries))
		}
	})

	t.Run("count rows error", func(t *testing.T) {
		rowsErr := errors.New("count rows boom")
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{{
			columns: []string{"count"},
			rowErr:  rowsErr,
		}}}
		client := &EntClient{DataBase: drv}
		page := &PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var users []fakeScanUser
		err := client.SelectByPage(query, &users, page)
		if !errors.Is(err, rowsErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
			t.Fatalf("SelectByPage() error = %v, want wrapped count rows error", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("SelectByPage() page=%+v, want unchanged", page)
		}
	})

	t.Run("page query error", func(t *testing.T) {
		dataErr := errors.New("data boom")
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"count"}, values: [][]driver.Value{{int64(3)}}},
			{err: dataErr},
		}}
		client := &EntClient{DataBase: drv}
		page := &PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var users []fakeScanUser
		err := client.SelectByPage(query, &users, page)
		if !errors.Is(err, dataErr) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("SelectByPage() error = %v, want wrapped page query error", err)
		}
		if page.Count != 7 || page.PageCount != 3 || len(drv.queries) != 2 {
			t.Fatalf("SelectByPage() page=%+v queries=%d, want unchanged page", page, len(drv.queries))
		}
	})

	t.Run("page scan error", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
			{columns: []string{"count"}, values: [][]driver.Value{{int64(3)}}},
			{columns: []string{"a", "b"}, values: [][]driver.Value{{int64(1), int64(2)}}},
		}}
		client := &EntClient{DataBase: drv}
		page := &PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var value int
		err := client.SelectByPage(`SELECT 1`, &value, page)
		if err == nil || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("SelectByPage() error = %v, want wrapped page scan error", err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("SelectByPage() page=%+v, want unchanged", page)
		}
	})
}

func TestSelectByPageSQLServerWhereAndPageArgs(t *testing.T) {
	drv := &fakeDriver{
		dialectName: "sqlserver",
		responses: []fakeResponse{
			{columns: []string{"count"}, values: [][]driver.Value{{int64(5)}}},
			{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(3), "c", int64(20)}}},
		},
	}
	client := &EntClient{DataBase: drv, PlaceholderStyle: "sqlserver"}
	page := &PageData{PageSize: 10, PageCurrent: 2}
	var users []fakeScanUser
	if err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page, 18); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if page.Count != 5 || page.PageCount != 1 {
		t.Fatalf("SelectByPage() page = %+v, want Count=5 PageCount=1", page)
	}
	if len(users) != 1 || users[0].ID != 3 || users[0].Name != "c" || users[0].Age != 20 {
		t.Fatalf("SelectByPage() users = %+v", users)
	}
	wantCount := "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= @p1\n) x"
	wantData := "SELECT id, name, age FROM users WHERE age >= @p1 ORDER BY id\nOFFSET @p2 ROWS FETCH NEXT @p3 ROWS ONLY"
	if len(drv.queries) != 2 || drv.queries[0] != wantCount || drv.queries[1] != wantData {
		t.Fatalf("SelectByPage() queries = %#v, want [%q %q]", drv.queries, wantCount, wantData)
	}
	if len(drv.args[0]) != 1 || drv.args[0][0] != 18 {
		t.Fatalf("SelectByPage() count args = %#v, want [18]", drv.args[0])
	}
	if len(drv.args[1]) != 3 || drv.args[1][0] != 18 || drv.args[1][1] != int64(10) || drv.args[1][2] != 10 {
		t.Fatalf("SelectByPage() data args = %#v, want [18 10 10]", drv.args[1])
	}
}
