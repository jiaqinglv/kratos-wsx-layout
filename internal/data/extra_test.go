package data

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/alicebob/miniredis/v2"
	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data/ent"
	"kratos-wsx-layout/internal/pkg/database/dberr"
	entdb "kratos-wsx-layout/internal/pkg/database/ent"
	redisdb "kratos-wsx-layout/internal/pkg/database/redis"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestMapRepoError(t *testing.T) {
	if err := mapRepoError(nil); err != nil {
		t.Fatalf("mapRepoError(nil) = %v", err)
	}
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		if err := mapRepoError(ctxErr); !errors.Is(err, ctxErr) {
			t.Fatalf("mapRepoError(%v) = %v, want preserved", ctxErr, err)
		}
		wrapped := fmt.Errorf("wrapped: %w", ctxErr)
		if err := mapRepoError(wrapped); !errors.Is(err, wrapped) {
			t.Fatalf("mapRepoError(wrapped %v) = %v, want preserved", ctxErr, err)
		}
	}
	err := mapRepoError(errors.New("driver boom"))
	if !errors.Is(err, biz.ErrTodoInternal) {
		t.Fatalf("mapRepoError(other) = %v", err)
	}

	// 约束冲突映射为 409 并保留 cause。
	ctx := context.Background()
	repo, client := newTestRepo(t)
	id := uuid.Must(uuid.NewV7())
	if _, err := repo.CreateTodo(ctx, &biz.Todo{ID: id, Title: "dup"}); err != nil {
		t.Fatalf("CreateTodo(first) error = %v", err)
	}
	if _, err := repo.CreateTodo(ctx, &biz.Todo{ID: id, Title: "dup"}); !errors.Is(err, biz.ErrTodoConflict) {
		t.Fatalf("CreateTodo(duplicate) error = %v, want conflict", err)
	}
	_, rawConstraintErr := client.Todo.Create().SetID(id).SetTitle("dup").Save(ctx)
	if rawConstraintErr == nil {
		t.Fatal("ent duplicate create error = nil")
	}
	mappedConstraint := mapRepoError(rawConstraintErr)
	if !errors.Is(mappedConstraint, biz.ErrTodoConflict) || !errors.Is(mappedConstraint, rawConstraintErr) {
		t.Fatalf("mapRepoError(constraint) = %v, want conflict with cause", mappedConstraint)
	}
	wrappedConflict := mapRepoError(fmt.Errorf("wrapped: %w", rawConstraintErr))
	if !errors.Is(wrappedConflict, biz.ErrTodoConflict) || !errors.Is(wrappedConflict, rawConstraintErr) {
		t.Fatalf("mapRepoError(wrapped constraint) = %v, want conflict with cause", wrappedConflict)
	}

	// ent 未找到映射为 404。
	_, rawNotFoundErr := client.Todo.Get(ctx, uuid.Must(uuid.NewV7()))
	if rawNotFoundErr == nil {
		t.Fatal("ent get missing error = nil")
	}
	if mapped := mapRepoError(rawNotFoundErr); !errors.Is(mapped, biz.ErrTodoNotFound) {
		t.Fatalf("mapRepoError(not found) = %v, want not found", mapped)
	}
	if mapped := mapRepoError(fmt.Errorf("wrapped: %w", rawNotFoundErr)); !errors.Is(mapped, biz.ErrTodoNotFound) {
		t.Fatalf("mapRepoError(wrapped not found) = %v, want not found", mapped)
	}

	// 连接/网络/基础设施不可用映射为 503 并保留 cause。
	unavailableErrors := []error{
		stdsql.ErrConnDone,
		driver.ErrBadConn,
		testNetError{timeout: true},
		testNetError{temporary: true},
		dberr.ErrNilConfig,
		dberr.ErrNilDB,
		dberr.ErrUnsupportedDBType,
		dberr.ErrInvalidPoolConfig,
		dberr.ErrEmptyDSN,
		dberr.ErrInvalidDSN,
	}
	for _, cause := range unavailableErrors {
		mapped := mapRepoError(cause)
		if !errors.Is(mapped, biz.ErrTodoUnavailable) || !errors.Is(mapped, cause) {
			t.Fatalf("mapRepoError(%v) = %v, want unavailable with cause", cause, mapped)
		}
		wrapped := fmt.Errorf("wrapped: %w", cause)
		mappedWrapped := mapRepoError(wrapped)
		if !errors.Is(mappedWrapped, biz.ErrTodoUnavailable) || !errors.Is(mappedWrapped, cause) {
			t.Fatalf("mapRepoError(wrapped %v) = %v, want unavailable with cause", cause, mappedWrapped)
		}
	}
	// 非超时/临时的 net.Error 不被误判为不可用。
	if mapped := mapRepoError(testNetError{}); !errors.Is(mapped, biz.ErrTodoInternal) {
		t.Fatalf("mapRepoError(non-temporary net error) = %v, want internal", mapped)
	}

	// dberr 校验/编程类 sentinel 不应被当作 503。
	for _, cause := range []error{
		dberr.ErrNilContext,
		dberr.ErrInvalidTimeout,
		dberr.ErrPlaceholderMismatch,
		dberr.ErrEmptySQL,
		dberr.ErrNilDestination,
		dberr.ErrNilTransactionFunc,
		dberr.ErrNilPage,
		dberr.ErrInvalidPageSize,
		dberr.ErrInvalidPageCurrent,
		dberr.ErrMixedPlaceholders,
		dberr.ErrUnsupportedPagination,
		dberr.ErrInvalidCount,
		dberr.ErrInvalidCountResult,
		dberr.ErrTransactionUnsupported,
	} {
		mapped := mapRepoError(cause)
		if !errors.Is(mapped, biz.ErrTodoInternal) || !errors.Is(mapped, cause) {
			t.Fatalf("mapRepoError(%v) = %v, want internal with cause", cause, mapped)
		}
	}
}

type testNetError struct {
	timeout   bool
	temporary bool
}

func (e testNetError) Error() string   { return "net error" }
func (e testNetError) Timeout() bool   { return e.timeout }
func (e testNetError) Temporary() bool { return e.temporary }

func TestDurationSeconds(t *testing.T) {
	cases := []struct {
		name string
		in   *durationpb.Duration
		want int
	}{
		{"nil", nil, 0},
		{"zero", durationpb.New(0), 0},
		{"negative", durationpb.New(-time.Second), 0},
		{"sub second rounds up", durationpb.New(500 * time.Millisecond), 1},
		{"truncates seconds", durationpb.New(1500 * time.Millisecond), 1},
		{"whole seconds", durationpb.New(2 * time.Second), 2},
	}
	for _, tc := range cases {
		if got := durationSeconds(tc.in); got != tc.want {
			t.Fatalf("durationSeconds(%s) = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestNewDataOptionsAndFailures(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	d, cleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{
			Driver:          "sqlite3",
			Source:          fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name()),
			Debug:           true,
			MaxIdleConns:    2,
			MaxOpenConns:    4,
			ConnMaxLifetime: durationpb.New(time.Minute),
			ConnMaxIdleTime: durationpb.New(time.Second),
		},
		Redis: &conf.Data_Redis{
			Enabled:      true,
			Addr:         mr.Addr(),
			Username:     "",
			Password:     "",
			Db:           0,
			PoolSize:     2,
			ReadTimeout:  durationpb.New(time.Second),
			WriteTimeout: durationpb.New(2 * time.Second),
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewData() error = %v", err)
	}
	redisOpts := d.Redis().Options()
	if redisOpts.ReadTimeout != time.Second || redisOpts.WriteTimeout != 2*time.Second ||
		redisOpts.DialTimeout != 5*time.Second || redisOpts.PoolSize != 2 {
		t.Fatalf("redis options = %+v", redisOpts)
	}
	createTodoSchema(t, d.DB())
	var count int
	if err := d.Database().QuerySqlContext(ctx, &count, "SELECT COUNT(*) FROM todos"); err != nil || count != 0 {
		t.Fatalf("Database().QuerySqlContext() = %d, %v", count, err)
	}
	if _, err := d.Ent().Todo.Query().Count(ctx); err != nil {
		t.Fatalf("debug query error = %v", err)
	}
	if err := d.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	cleanup()
	cleanup() // 清理必须幂等，重复调用不产生错误。

	// negative snowflake node
	if _, _, err := NewData(&conf.Data{
		Database:  &conf.Data_Database{Driver: "sqlite3", Source: "file::memory:"},
		Snowflake: &conf.Data_Snowflake{Node: -1},
	}, nil); err == nil {
		t.Fatal("NewData(negative node) error = nil")
	}
	// unsupported dialect
	if _, _, err := NewData(&conf.Data{
		Database: &conf.Data_Database{Driver: "oracle", Source: ""},
	}, nil); err == nil {
		t.Fatal("NewData(unsupported driver) error = nil")
	}

	// sql.Open failure via injected opener.
	openErr := errors.New("open failed")
	opts := defaultDataOptions()
	opts.openSQL = func(string, string) (*stdsql.DB, error) { return nil, openErr }
	opened, openCleanup, err := newData(&conf.Data{
		Database: &conf.Data_Database{Driver: "postgresql", Source: ""},
	}, nil, opts)
	if !errors.Is(err, openErr) || opened != nil || openCleanup != nil {
		t.Fatalf("newData(open failure) = (%+v, cleanup non-nil), %v", opened, err)
	}

	// 连接池配置非法时关闭已打开的 sql.DB 并返回错误。
	if _, cleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{
			Driver:       "sqlite",
			Source:       "file::memory:",
			MaxIdleConns: -1,
		},
	}, nil); err == nil || cleanup != nil {
		t.Fatalf("NewData(invalid pool) error=%v cleanup-nil=%v", err, cleanup == nil)
	}

	// wrapper 构造失败时关闭 sql.DB。
	entErr := errors.New("ent client failed")
	var openedDB *stdsql.DB
	opts = defaultDataOptions()
	opts.openSQL = func(driver, source string) (*stdsql.DB, error) {
		db, err := stdsql.Open(driver, source)
		openedDB = db
		return db, err
	}
	opts.newEntClient = func(*entdb.ConnectConfig, dialect.Driver) (*entdb.EntClient, error) {
		return nil, entErr
	}
	opened, openCleanup, err = newData(&conf.Data{
		Database: &conf.Data_Database{Driver: "sqlite", Source: "file::memory:?cache=shared"},
	}, nil, opts)
	if !errors.Is(err, entErr) || opened != nil || openCleanup != nil {
		t.Fatalf("newData(ent failure) = (%+v, cleanup non-nil), %v", opened, err)
	}
	if openedDB == nil || openedDB.PingContext(ctx) == nil {
		t.Fatal("sql.DB was not closed after wrapper creation failure")
	}

	// Redis 配置非法时关闭已打开的数据库资源并返回错误。
	var redisFailDB *stdsql.DB
	opts = defaultDataOptions()
	opts.openSQL = func(driver, source string) (*stdsql.DB, error) {
		db, err := stdsql.Open(driver, source)
		redisFailDB = db
		return db, err
	}
	opened, openCleanup, err = newData(&conf.Data{
		Database: &conf.Data_Database{Driver: "sqlite", Source: "file::memory:?cache=shared"},
		Redis:    &conf.Data_Redis{Enabled: true, Addr: ""},
	}, nil, opts)
	if !errors.Is(err, redisdb.ErrEmptyAddr) || opened != nil || openCleanup != nil {
		t.Fatalf("newData(redis failure) = (%+v, cleanup non-nil), %v", opened, err)
	}
	if redisFailDB == nil || redisFailDB.PingContext(ctx) == nil {
		t.Fatal("sql.DB was not closed after redis pool failure")
	}

	// database ping warning at startup
	badDB, badCleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: "file:/proc/1/definitely-missing-dir/db.sqlite?mode=rwc",
		},
	}, nil)
	if err == nil {
		// Ping may fail only on first query depending on driver; ensure Ping path exercised.
		_ = badDB.PingDatabase(ctx)
		badCleanup()
	}
	// redis ping warning at startup: closed server address
	closed := miniredis.RunT(t)
	addr := closed.Addr()
	closed.Close()
	closedData, closedCleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{Driver: "sqlite3", Source: "file::memory:?cache=shared"},
		Redis:    &conf.Data_Redis{Enabled: true, Addr: addr},
	}, nil)
	if err != nil {
		t.Fatalf("NewData(closed redis) error = %v", err)
	}
	if closedData == nil {
		t.Fatal("NewData(closed redis) = nil")
	}
	closedCleanup()

	// PingDatabase error and WithTx begin error after closing DB
	closedDB, closedDBCleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{Driver: "sqlite3", Source: "file::memory:?cache=shared"},
	}, nil)
	if err != nil {
		t.Fatalf("NewData(closed db test) error = %v", err)
	}
	_ = closedDB.DB().Close()
	if err := closedDB.PingDatabase(ctx); err == nil {
		t.Fatal("PingDatabase(closed) error = nil")
	}
	if err := closedDB.WithTx(ctx, func(context.Context, *Data) error { return nil }); err == nil {
		t.Fatal("WithTx(closed) error = nil")
	}
	closedDBCleanup()
}

func TestNewDataDriverAliasesAndSQLiteFallback(t *testing.T) {
	openErr := errors.New("open stub")
	cases := map[string]string{
		"postgres":   "postgres",
		"postgresql": "postgres",
		"mysql":      "mysql",
		"sqlite":     "sqlite",
		"sqlite3":    "sqlite",
	}
	for configured, wantDriver := range cases {
		var gotDriver string
		opts := defaultDataOptions()
		opts.openSQL = func(driver, source string) (*stdsql.DB, error) {
			gotDriver = driver
			return nil, openErr
		}
		d, cleanup, err := newData(&conf.Data{
			Database: &conf.Data_Database{Driver: configured, Source: "dsn"},
		}, nil, opts)
		if !errors.Is(err, openErr) || d != nil || cleanup != nil {
			t.Fatalf("newData(%q) = (%+v, cleanup non-nil), %v", configured, d, err)
		}
		if gotDriver != wantDriver {
			t.Fatalf("newData(%q) opened driver %q, want %q", configured, gotDriver, wantDriver)
		}
	}
}

func TestTodoRepoErrorPaths(t *testing.T) {
	ctx := context.Background()
	raw, err := stdsql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	createTodoSchema(t, raw)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, raw)))
	t.Cleanup(func() { _ = client.Close() })
	repo := NewTodoRepo(&Data{db: client})
	// drop table to induce storage errors from every repo method
	if _, err := raw.ExecContext(ctx, "DROP TABLE todos"); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if _, err := repo.FindByID(ctx, uuid.New()); err == nil || !kratoserrors.IsInternalServer(err) {
		t.Fatalf("FindByID(dropped) error = %v", err)
	}
	if _, err := repo.ListTodos(ctx, biz.ListLimit(10)); err == nil || !kratoserrors.IsInternalServer(err) {
		t.Fatalf("ListTodos(dropped) error = %v", err)
	}
	if _, err := repo.CreateTodo(ctx, &biz.Todo{Title: "x"}); err == nil || !kratoserrors.IsInternalServer(err) {
		t.Fatalf("CreateTodo(dropped) error = %v", err)
	}
	if _, err := repo.UpdateTodo(ctx, uuid.New(), biz.TodoPatch{Title: stringPtr("x")}); err == nil || !kratoserrors.IsInternalServer(err) {
		t.Fatalf("UpdateTodo(dropped) error = %v", err)
	}
	if err := repo.DeleteTodo(ctx, uuid.New()); err == nil || !kratoserrors.IsInternalServer(err) {
		t.Fatalf("DeleteTodo(dropped) error = %v", err)
	}
}

func TestCloseResources(t *testing.T) {
	closeResources(func() error { return errors.New("redis close") }, func() error { return errors.New("db close") })
	closeResources(nil, func() error { return nil })
}

func TestNewDataSQLiteFallsBackToModerncDriver(t *testing.T) {
	var gotDriver string
	opts := defaultDataOptions()
	opts.openSQL = func(driver, source string) (*stdsql.DB, error) {
		gotDriver = driver
		return stdsql.Open(driver, source)
	}
	d, cleanup, err := newData(&conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()),
		},
	}, nil, opts)
	if err != nil {
		t.Fatalf("newData(sqlite fallback) error = %v", err)
	}
	defer cleanup()
	if gotDriver != "sqlite" {
		t.Fatalf("sql.Open driver = %q, want sqlite", gotDriver)
	}
	if d == nil {
		t.Fatal("newData(sqlite fallback) = nil")
	}
}

func TestWithTxErrorPaths(t *testing.T) {
	ctx := context.Background()
	errBegin := errors.New("begin failed")
	errCommit := errors.New("commit failed")
	errCallback := errors.New("callback failed")
	errRollback := errors.New("rollback failed")

	t.Run("nil context", func(t *testing.T) {
		drv := &txFailDriver{}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		err := d.WithTx(nil, func(context.Context, *Data) error { return nil })
		if !errors.Is(err, dberr.ErrNilContext) {
			t.Fatalf("WithTx(nil ctx) error = %v, want ErrNilContext", err)
		}
		if drv.begins != 0 {
			t.Fatalf("WithTx(nil ctx) began %d transactions, want 0", drv.begins)
		}
	})
	t.Run("nil function", func(t *testing.T) {
		drv := &txFailDriver{}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		err := d.WithTx(ctx, nil)
		if !errors.Is(err, dberr.ErrNilTransactionFunc) {
			t.Fatalf("WithTx(nil fn) error = %v, want ErrNilTransactionFunc", err)
		}
		if drv.begins != 0 {
			t.Fatalf("WithTx(nil fn) began %d transactions, want 0", drv.begins)
		}
	})
	t.Run("begin", func(t *testing.T) {
		drv := &txFailDriver{beginErr: errBegin}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		if err := d.WithTx(ctx, func(context.Context, *Data) error { return nil }); !errors.Is(err, errBegin) {
			t.Fatalf("WithTx(begin) error = %v, want begin error", err)
		}
	})
	t.Run("commit", func(t *testing.T) {
		drv := &txFailDriver{commitErr: errCommit}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		if err := d.WithTx(ctx, func(context.Context, *Data) error { return nil }); !errors.Is(err, errCommit) {
			t.Fatalf("WithTx(commit) error = %v, want commit error", err)
		}
		if drv.commits != 1 || drv.rollbacks != 1 {
			t.Fatalf("commit=%d rollback=%d, want 1/1 (commit failure must rollback)", drv.commits, drv.rollbacks)
		}
	})
	t.Run("commit rollback error joined", func(t *testing.T) {
		drv := &txFailDriver{commitErr: errCommit, rollbackErr: errRollback}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		err := d.WithTx(ctx, func(context.Context, *Data) error { return nil })
		if !errors.Is(err, errCommit) || !errors.Is(err, errRollback) {
			t.Fatalf("WithTx(commit+rollback error) error = %v, want both errors", err)
		}
		if drv.commits != 1 || drv.rollbacks != 1 {
			t.Fatalf("commit=%d rollback=%d, want 1/1", drv.commits, drv.rollbacks)
		}
	})
	t.Run("commit rollback already done ignored", func(t *testing.T) {
		drv := &txFailDriver{commitErr: errCommit, rollbackErr: stdsql.ErrTxDone}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		err := d.WithTx(ctx, func(context.Context, *Data) error { return nil })
		if !errors.Is(err, errCommit) {
			t.Fatalf("WithTx(commit, ErrTxDone rollback) error = %v, want commit error", err)
		}
		if errors.Is(err, stdsql.ErrTxDone) {
			t.Fatalf("WithTx() error = %v, must ignore ErrTxDone from rollback", err)
		}
		if drv.commits != 1 || drv.rollbacks != 1 {
			t.Fatalf("commit=%d rollback=%d, want 1/1", drv.commits, drv.rollbacks)
		}
	})
	t.Run("rollback", func(t *testing.T) {
		drv := &txFailDriver{}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		if err := d.WithTx(ctx, func(context.Context, *Data) error { return errCallback }); !errors.Is(err, errCallback) {
			t.Fatalf("WithTx(rollback) error = %v, want callback error", err)
		}
		if drv.rollbacks != 1 {
			t.Fatalf("rollbacks = %d, want 1", drv.rollbacks)
		}
	})
	t.Run("rollback error", func(t *testing.T) {
		drv := &txFailDriver{rollbackErr: errRollback}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		err := d.WithTx(ctx, func(context.Context, *Data) error { return errCallback })
		if !errors.Is(err, errCallback) || !errors.Is(err, errRollback) {
			t.Fatalf("WithTx(rollback error) error = %v, want both errors", err)
		}
	})
	t.Run("panic", func(t *testing.T) {
		drv := &txFailDriver{}
		d := &Data{db: ent.NewClient(ent.Driver(drv))}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("WithTx did not re-panic")
				}
			}()
			_ = d.WithTx(ctx, func(context.Context, *Data) error { panic("boom") })
		}()
		if drv.rollbacks != 1 {
			t.Fatalf("rollbacks = %d, want 1", drv.rollbacks)
		}
	})
}

type txFailDriver struct {
	beginErr    error
	commitErr   error
	rollbackErr error
	begins      int
	commits     int
	rollbacks   int
}

func (d *txFailDriver) Dialect() string { return dialect.SQLite }

func (d *txFailDriver) Close() error { return nil }

func (d *txFailDriver) Tx(context.Context) (dialect.Tx, error) {
	d.begins++
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	return &txFailTx{driver: d}, nil
}

func (d *txFailDriver) Exec(context.Context, string, any, any) error {
	return errors.New("unexpected exec")
}

func (d *txFailDriver) Query(context.Context, string, any, any) error {
	return errors.New("unexpected query")
}

type txFailTx struct {
	driver *txFailDriver
}

func (t *txFailTx) Commit() error {
	t.driver.commits++
	return t.driver.commitErr
}

func (t *txFailTx) Rollback() error {
	t.driver.rollbacks++
	return t.driver.rollbackErr
}

func (t *txFailTx) Exec(context.Context, string, any, any) error {
	return errors.New("unexpected tx exec")
}

func (t *txFailTx) Query(context.Context, string, any, any) error {
	return errors.New("unexpected tx query")
}
