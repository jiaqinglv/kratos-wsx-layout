package data

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	entdb "kratos-wsx-layout/internal/pkg/database/ent"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"
)

func TestDataPingAndTx(t *testing.T) {
	ctx := context.Background()
	dataConf := &conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name()),
		},
	}
	d, cleanup, err := NewData(dataConf, nil)
	if err != nil {
		t.Fatalf("NewData() error = %v", err)
	}
	defer cleanup()
	if err := d.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	createTodoSchema(t, d.DB())
	if d.DB() == nil || d.Ent() == nil || d.Database() == nil || d.Redis() != nil || d.Snowflake() == nil {
		t.Fatal("accessor returned unexpected value")
	}
	txDataSeen := false
	if err := d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
		txDataSeen = true
		if tx.Redis() != d.Redis() || tx.Snowflake() != d.Snowflake() {
			t.Error("tx Data did not share redis/snowflake")
		}
		_, err := NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "inside tx"})
		return err
	}); err != nil {
		t.Fatalf("WithTx(commit) error = %v", err)
	}
	if !txDataSeen {
		t.Fatal("WithTx did not invoke callback")
	}
	count, err := d.Ent().Todo.Query().Count(ctx)
	if err != nil || count != 1 {
		t.Fatalf("count after commit = %d, %v", count, err)
	}
	txErr := d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
		if _, err := NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "rolled back"}); err != nil {
			return err
		}
		return fmt.Errorf("abort")
	})
	if txErr == nil {
		t.Fatal("WithTx(rollback) error = nil")
	}
	count, _ = d.Ent().Todo.Query().Count(ctx)
	if count != 1 {
		t.Fatalf("count after rollback = %d, want 1", count)
	}
	// panic rolls back and re-panics
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("WithTx did not re-panic")
			}
		}()
		_ = d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
			_, _ = NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "panic"})
			panic("boom")
		})
	}()
	count, _ = d.Ent().Todo.Query().Count(ctx)
	if count != 1 {
		t.Fatalf("count after panic = %d, want 1", count)
	}

	var nilData *Data
	if err := nilData.WithTx(ctx, func(context.Context, *Data) error { return nil }); err == nil {
		t.Fatal("nil WithTx error = nil")
	}
	if err := (&Data{}).WithTx(ctx, func(context.Context, *Data) error { return nil }); err == nil {
		t.Fatal("empty Data WithTx error = nil")
	}
}

func TestDataRedisPingAndErrors(t *testing.T) {
	mr := miniredis.RunT(t)
	ctx := context.Background()
	dataConf := &conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name()),
		},
		Redis: &conf.Data_Redis{
			Enabled:  true,
			Addr:     mr.Addr(),
			PoolSize: 2,
		},
	}
	d, cleanup, err := NewData(dataConf, nil)
	if err != nil {
		t.Fatalf("NewData() error = %v", err)
	}
	defer cleanup()
	if d.Redis() == nil {
		t.Fatal("Redis() = nil")
	}
	if err := d.PingRedis(ctx); err != nil {
		t.Fatalf("PingRedis() error = %v", err)
	}
	mr.Close()
	if err := d.PingRedis(ctx); err == nil {
		t.Fatal("PingRedis(closed) error = nil")
	}
	if err := d.PingDatabase(ctx); err != nil {
		t.Fatalf("PingDatabase() error = %v", err)
	}
	var nilData *Data
	if err := nilData.PingDatabase(ctx); err == nil {
		t.Fatal("nil PingDatabase error = nil")
	}
	if err := (&Data{}).Ping(ctx); err == nil {
		t.Fatal("empty Data Ping error = nil")
	}
	if err := (&Data{}).PingRedis(ctx); err != nil {
		t.Fatalf("empty Data PingRedis error = %v", err)
	}
}

func TestWithTxBindsEntAndManagedSQL(t *testing.T) {
	ctx := context.Background()
	d, cleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name()),
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewData() error = %v", err)
	}
	defer cleanup()
	createTodoSchema(t, d.DB())

	var createdID uuid.UUID
	if err := d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
		if tx.DB() != nil {
			t.Fatal("tx.DB() must be nil to avoid bypassing the transaction")
		}
		if tx.Database() == nil {
			t.Fatal("tx.Database() must be bound to the transaction")
		}
		if _, err := tx.Ent().Tx(ctx); !errors.Is(err, entdb.ErrTransactionUnsupported) {
			t.Fatalf("nested Ent Tx() error = %v, want ErrTransactionUnsupported", err)
		}
		if _, err := tx.Ent().BeginTx(ctx, nil); !errors.Is(err, entdb.ErrTransactionUnsupported) {
			t.Fatalf("nested Ent BeginTx() error = %v, want ErrTransactionUnsupported", err)
		}
		if err := tx.WithTx(ctx, func(context.Context, *Data) error { return nil }); !errors.Is(err, entdb.ErrTransactionUnsupported) {
			t.Fatalf("nested WithTx() error = %v, want ErrTransactionUnsupported", err)
		}

		repo := NewTodoRepo(tx)
		created, err := repo.CreateTodo(ctx, &biz.Todo{Title: "inside tx", Content: "before"})
		if err != nil {
			return err
		}
		createdID = created.ID

		// 受管 SQL 与 Ent 仓库共享同一事务：SQL 可以读到未提交的 Ent 写入。
		var count int
		if err := tx.Database().QuerySqlContext(ctx, &count, "SELECT COUNT(*) FROM todos"); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("tx managed SQL count = %d, want 1", count)
		}
		if _, err := tx.Database().ExecSqlResultContext(ctx, "UPDATE todos SET content = ? WHERE id = ?", "after", created.ID.String()); err != nil {
			return err
		}
		got, err := repo.FindByID(ctx, created.ID)
		if err != nil {
			return err
		}
		if got.Content != "after" {
			return fmt.Errorf("tx repo content = %q, want updated by managed SQL", got.Content)
		}
		// 事务内的 SelectByPage 通过同一事务连接执行计数与数据查询。
		var pageRows []txTodoRow
		page := &entdb.PageData{PageSize: 10, PageCurrent: 1}
		if err := tx.Database().SelectByPageContext(ctx,
			"SELECT id, title FROM todos WHERE status = ? ORDER BY id", &pageRows, page, 1); err != nil {
			return err
		}
		if page.Count != 1 || len(pageRows) != 1 || pageRows[0].ID != created.ID.String() || pageRows[0].Title != "inside tx" {
			return fmt.Errorf("tx SelectByPage page=%+v rows=%+v", page, pageRows)
		}
		return nil
	}); err != nil {
		t.Fatalf("WithTx(commit) error = %v", err)
	}
	got, err := NewTodoRepo(d).FindByID(ctx, createdID)
	if err != nil || got.Content != "after" {
		t.Fatalf("FindByID(after commit) = %+v, %v", got, err)
	}

	// 回调失败时 Ent 与受管 SQL 的写入都必须回滚。
	if err := d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
		if _, err := NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "rolled back"}); err != nil {
			return err
		}
		if _, err := tx.Database().ExecSqlResultContext(ctx, "UPDATE todos SET title = ? WHERE id = ?", "changed", createdID.String()); err != nil {
			return err
		}
		return errors.New("abort")
	}); err == nil {
		t.Fatal("WithTx(rollback) error = nil")
	}
	got, err = NewTodoRepo(d).FindByID(ctx, createdID)
	if err != nil || got.Title != "inside tx" {
		t.Fatalf("FindByID(after rollback) = %+v, %v; want original title", got, err)
	}
}

type txTodoRow struct {
	ID    string `sql:"id"`
	Title string `sql:"title"`
}

func TestWithTxDebugAndNilLogger(t *testing.T) {
	ctx := context.Background()
	d, cleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name()),
			Debug:  true,
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewData() error = %v", err)
	}
	defer cleanup()
	createTodoSchema(t, d.DB())
	if err := d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
		if _, err := tx.Ent().BeginTx(ctx, nil); !errors.Is(err, entdb.ErrTransactionUnsupported) {
			t.Fatalf("debug nested Ent BeginTx() error = %v, want ErrTransactionUnsupported", err)
		}
		_, err := NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "debug tx"})
		return err
	}); err != nil {
		t.Fatalf("WithTx(debug) error = %v", err)
	}
	d.logger = nil
	if err := d.WithTx(ctx, func(ctx context.Context, tx *Data) error {
		_, err := NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "debug tx nil logger"})
		return err
	}); err != nil {
		t.Fatalf("WithTx(debug, nil logger) error = %v", err)
	}
	count, err := d.Ent().Todo.Query().Count(ctx)
	if err != nil || count != 2 {
		t.Fatalf("count after debug tx = %d, %v", count, err)
	}
}

func TestTodoRepoCreatePreservesConvertedFields(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)
	id := uuid.Must(uuid.NewV7())
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := created.Add(time.Hour)
	got, err := repo.CreateTodo(ctx, &biz.Todo{
		ID:        id,
		Title:     "explicit",
		Content:   "fields",
		Completed: true,
		Status:    biz.TodoStatusDeleted, // 写入路径必须强制为 active
		CreatedAt: created,
		UpdatedAt: updated,
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if got.ID != id || got.Title != "explicit" || got.Content != "fields" || !got.Completed ||
		got.Status != biz.TodoStatusActive || !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(updated) {
		t.Fatalf("CreateTodo() = %+v, want explicit converted fields preserved", got)
	}
}

func TestTxEntDriverMetadata(t *testing.T) {
	driver := &txEntDriver{dialectName: dialect.SQLite}
	if driver.Dialect() != dialect.SQLite {
		t.Fatalf("Dialect() = %q, want sqlite", driver.Dialect())
	}
	if err := driver.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := driver.Tx(context.Background()); !errors.Is(err, entdb.ErrTransactionUnsupported) {
		t.Fatalf("Tx() error = %v, want ErrTransactionUnsupported", err)
	}
	if _, err := driver.BeginTx(context.Background(), nil); !errors.Is(err, entdb.ErrTransactionUnsupported) {
		t.Fatalf("BeginTx() error = %v, want ErrTransactionUnsupported", err)
	}
}
