package entdb

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
)

func TestEntClientWithDialectTxPreservesConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("mysql keeps dialect style strict and timeout", func(t *testing.T) {
		parent, err := NewEntClientWithDriver(&ConnectConfig{
			DataBaseType:       string(DB_Mysql),
			QueryTimeoutS:      1,
			StrictPlaceholders: true,
		}, &fakeDriver{dialectName: dialect.MySQL})
		if err != nil {
			t.Fatalf("NewEntClientWithDriver() error = %v", err)
		}
		drv := &fakeDriver{
			dialectName: dialect.MySQL,
			responses: []fakeResponse{
				{columns: []string{"n"}, values: [][]driver.Value{{int64(7)}}},
				{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
				{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
			},
		}
		child := parent.WithDialectTx(&fakeTx{drv: drv})
		if got := child.DataBase.Dialect(); got != dialect.MySQL {
			t.Fatalf("child dialect = %q, want mysql", got)
		}
		if child.PlaceholderStyle != "" || !child.StrictPlaceholders || child.queryTimeout != time.Second {
			t.Fatalf("child style=%q strict=%v timeout=%v", child.PlaceholderStyle, child.StrictPlaceholders, child.queryTimeout)
		}
		if err := child.ExecSqlContext(ctx, `UPDATE t SET a = ? WHERE id = ?`, "x", 1); err != nil {
			t.Fatalf("ExecSqlContext() error = %v", err)
		}
		if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE t SET a = ? WHERE id = ?` {
			t.Fatalf("mysql exec query = %v", drv.execQueries)
		}
		if _, ok := drv.execCtx[0].Deadline(); !ok {
			t.Fatal("mysql exec context missing timeout deadline")
		}
		var n int
		if err := child.QuerySqlContext(ctx, &n, `SELECT ?`, 7); err != nil || n != 7 {
			t.Fatalf("QuerySqlContext() n=%d err=%v", n, err)
		}
		if len(drv.queries) != 1 || drv.queries[0] != `SELECT ?` {
			t.Fatalf("mysql query = %v", drv.queries)
		}
		if _, ok := drv.queryCtx[0].Deadline(); !ok {
			t.Fatal("mysql query context missing timeout deadline")
		}
		var users []fakeScanUser
		page := &PageData{PageSize: 1, PageCurrent: 1}
		if err := child.SelectByPageContext(ctx, `SELECT id, name, age FROM users ORDER BY id`, &users, page); err != nil {
			t.Fatalf("SelectByPageContext() error = %v", err)
		}
		if page.Count != 1 || len(users) != 1 {
			t.Fatalf("mysql page=%+v users=%+v", page, users)
		}
		if len(drv.queries) != 3 || drv.queries[1] != "SELECT COUNT(*) FROM (SELECT id, name, age FROM users\n) x" {
			t.Fatalf("mysql page queries = %v", drv.queries)
		}
	})

	t.Run("postgres keeps style strict and timeout", func(t *testing.T) {
		parent, err := NewEntClientWithDriver(&ConnectConfig{
			DataBaseType:       string(DB_Pg),
			QueryTimeoutS:      2,
			StrictPlaceholders: true,
		}, &fakeDriver{dialectName: dialect.Postgres})
		if err != nil {
			t.Fatalf("NewEntClientWithDriver() error = %v", err)
		}
		drv := &fakeDriver{
			dialectName: dialect.Postgres,
			responses: []fakeResponse{
				{columns: []string{"n"}, values: [][]driver.Value{{int64(9)}}},
				{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
				{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
			},
		}
		child := parent.WithDialectTx(&fakeTx{drv: drv})
		if got := child.DataBase.Dialect(); got != dialect.Postgres {
			t.Fatalf("child dialect = %q, want postgres", got)
		}
		if child.PlaceholderStyle != "postgres" || !child.StrictPlaceholders || child.queryTimeout != 2*time.Second {
			t.Fatalf("child style=%q strict=%v timeout=%v", child.PlaceholderStyle, child.StrictPlaceholders, child.queryTimeout)
		}
		if err := child.ExecSqlContext(ctx, `UPDATE t SET a = ? WHERE id = ?`, "x", 1); err != nil {
			t.Fatalf("ExecSqlContext() error = %v", err)
		}
		if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE t SET a = $1 WHERE id = $2` {
			t.Fatalf("postgres exec query = %v", drv.execQueries)
		}
		var n int
		if err := child.QuerySqlContext(ctx, &n, `SELECT data ? 'k' FROM t WHERE id = ?`, 7); !errors.Is(err, ErrAmbiguousJSONBOperator) || !errors.Is(err, dbutil.ErrAmbiguousJSONBOperator) {
			t.Fatalf("strict JSONB error = %v, want ErrAmbiguousJSONBOperator", err)
		}
		if len(drv.queries) != 0 {
			t.Fatalf("strict JSONB query should not execute, got %v", drv.queries)
		}
		if err := child.QuerySqlContext(ctx, &n, `SELECT ?`, 7); err != nil || n != 9 {
			t.Fatalf("QuerySqlContext() n=%d err=%v", n, err)
		}
		if len(drv.queries) != 1 || drv.queries[0] != `SELECT $1` {
			t.Fatalf("postgres query = %v", drv.queries)
		}
		var users []fakeScanUser
		page := &PageData{PageSize: 1, PageCurrent: 1}
		if err := child.SelectByPageContext(ctx, `SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page, 18); err != nil {
			t.Fatalf("SelectByPageContext() error = %v", err)
		}
		if page.Count != 1 || len(users) != 1 {
			t.Fatalf("postgres page=%+v users=%+v", page, users)
		}
		if len(drv.queries) != 3 || drv.args[1][0] != 18 {
			t.Fatalf("postgres queries=%v args=%v", drv.queries, drv.args)
		}
	})

	t.Run("sqlite keeps dialect and no timeout", func(t *testing.T) {
		parent, err := NewEntClientWithDriver(&ConnectConfig{
			DataBaseType: string(DB_SQLite),
		}, &fakeDriver{dialectName: dialect.SQLite})
		if err != nil {
			t.Fatalf("NewEntClientWithDriver() error = %v", err)
		}
		drv := &fakeDriver{
			dialectName: dialect.SQLite,
			responses: []fakeResponse{
				{columns: []string{"n"}, values: [][]driver.Value{{int64(3)}}},
				{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
				{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
			},
		}
		child := parent.WithDialectTx(&fakeTx{drv: drv})
		if got := child.DataBase.Dialect(); got != dialect.SQLite {
			t.Fatalf("child dialect = %q, want sqlite", got)
		}
		if child.PlaceholderStyle != "" || child.StrictPlaceholders || child.queryTimeout != 0 {
			t.Fatalf("child style=%q strict=%v timeout=%v", child.PlaceholderStyle, child.StrictPlaceholders, child.queryTimeout)
		}
		if err := child.ExecSqlContext(ctx, `UPDATE t SET a = ? WHERE id = ?`, "x", 1); err != nil {
			t.Fatalf("ExecSqlContext() error = %v", err)
		}
		if len(drv.execQueries) != 1 || drv.execQueries[0] != `UPDATE t SET a = ? WHERE id = ?` {
			t.Fatalf("sqlite exec query = %v", drv.execQueries)
		}
		if _, ok := drv.execCtx[0].Deadline(); ok {
			t.Fatal("sqlite exec context unexpectedly has deadline")
		}
		var n int
		if err := child.QuerySqlContext(ctx, &n, `SELECT ?`, 7); err != nil || n != 3 {
			t.Fatalf("QuerySqlContext() n=%d err=%v", n, err)
		}
		var users []fakeScanUser
		page := &PageData{PageSize: 1, PageCurrent: 1}
		if err := child.SelectByPageContext(ctx, `SELECT id, name, age FROM users ORDER BY id`, &users, page); err != nil {
			t.Fatalf("SelectByPageContext() error = %v", err)
		}
		if page.Count != 1 || len(users) != 1 {
			t.Fatalf("sqlite page=%+v users=%+v", page, users)
		}
	})

	t.Run("nil empty and invalid style clients", func(t *testing.T) {
		drv := &fakeDriver{dialectName: dialect.SQLite}
		tx := &fakeTx{drv: drv}
		var nilClient *EntClient
		fallback := nilClient.WithDialectTx(tx)
		if fallback.DataBase.Dialect() != dialect.SQLite || fallback.PlaceholderStyle != "" {
			t.Fatalf("nil client WithDialectTx = %q style=%q", fallback.DataBase.Dialect(), fallback.PlaceholderStyle)
		}
		empty := (&EntClient{}).WithDialectTx(tx)
		if empty.DataBase.Dialect() != dialect.SQLite {
			t.Fatalf("empty client WithDialectTx dialect = %q", empty.DataBase.Dialect())
		}
		invalid := (&EntClient{DataBase: drv, PlaceholderStyle: "oracle"}).WithDialectTx(tx)
		if invalid.PlaceholderStyle != "oracle" {
			t.Fatalf("invalid style child = %q, want preserved oracle", invalid.PlaceholderStyle)
		}
		var n int
		if err := invalid.QuerySqlContext(ctx, &n, `SELECT 1`); !errors.Is(err, ErrUnsupportedPlaceholderStyle) {
			t.Fatalf("invalid child QuerySql error = %v", err)
		}
	})
}

func TestAutoPlaceholderStyleSQLServerDriverReplacement(t *testing.T) {
	client, err := NewEntClientWithDriver(&ConnectConfig{
		DataBaseType: string(DB_SqlServer),
		DeviceName:   "mssql",
	}, &fakeDriver{dialectName: string(DB_SqlServer)})
	if err != nil {
		t.Fatalf("NewEntClientWithDriver(mssql) error = %v", err)
	}
	if client.PlaceholderStyle != "" {
		t.Fatalf("mssql client style = %q, want empty", client.PlaceholderStyle)
	}
	client.DataBase = &fakeDriver{dialectName: "mssql"}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL(replaced mssql same dialect) = %q, want unchanged", got)
	}
	if client.PlaceholderStyle != "" {
		t.Fatalf("style after mssql replacement = %q, want empty", client.PlaceholderStyle)
	}
	client.DataBase = &fakeDriver{dialectName: string(DB_SqlServer)}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT @p1` {
		t.Fatalf("rewriteSQL(replaced native sqlserver) = %q, want @p1", got)
	}
	if client.PlaceholderStyle != "sqlserver" {
		t.Fatalf("style after native replacement = %q, want sqlserver", client.PlaceholderStyle)
	}

	native, err := NewEntClientWithDriver(&ConnectConfig{
		DataBaseType: string(DB_SqlServer),
		DeviceName:   "sqlserver",
	}, &fakeDriver{dialectName: string(DB_SqlServer)})
	if err != nil {
		t.Fatalf("NewEntClientWithDriver(sqlserver) error = %v", err)
	}
	if native.PlaceholderStyle != "sqlserver" {
		t.Fatalf("native sqlserver style = %q, want sqlserver", native.PlaceholderStyle)
	}
	native.DataBase = &fakeDriver{dialectName: "mssql"}
	if got := native.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("native rewriteSQL(replaced mssql) = %q, want unchanged", got)
	}
	if got, err := native.resolveSQLDialect(); err != nil || got != "mssql" {
		t.Fatalf("native resolveSQLDialect() = %q, %v", got, err)
	}
}
