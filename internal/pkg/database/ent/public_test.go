package entdb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	dbpls "kratos-wsx-layout/internal/pkg/database/ent"
	_ "modernc.org/sqlite"
)

type User struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Age  int    `json:"age"`
}

// failingDriver 用于验证连接 Ping 失败时能正确返回错误并关闭连接。
type failingDriver struct{}

func (failingDriver) Open(string) (driver.Conn, error) {
	return &failingConn{}, nil
}

type failingConn struct{}

func (*failingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (*failingConn) Close() error {
	failingConnClosed.Add(1)
	return nil
}
func (*failingConn) Begin() (driver.Tx, error) { return nil, errors.New("not implemented") }
func (*failingConn) Ping(context.Context) error {
	return errors.New("ping failed")
}

var failingConnClosed atomic.Int64

func init() {
	sql.Register("dbpls-failing-driver", failingDriver{})
}

func newTestClient(t *testing.T) *dbpls.EntClient {
	t.Helper()
	client, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SqlLite),
		DSN:          filepath.Join(t.TempDir(), "test.db"),
		MaxIdleConns: 1,
		MaxOpenConns: 1,
		MaxLifetimeS: 60,
	})
	if err != nil {
		t.Fatalf("NewEntClient() error = %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return client
}

func prepareUsers(t *testing.T, client *dbpls.EntClient) {
	t.Helper()
	if err := client.ExecSql(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT, age INTEGER)`); err != nil {
		t.Fatalf("create table error = %v", err)
	}
	users := []User{
		{ID: 1, Name: "a", Age: 16},
		{ID: 2, Name: "b", Age: 18},
		{ID: 3, Name: "c", Age: 20},
		{ID: 4, Name: "d", Age: 22},
		{ID: 5, Name: "e", Age: 25},
	}
	for _, u := range users {
		if err := client.ExecSql(`INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, u.ID, u.Name, u.Age); err != nil {
			t.Fatalf("insert error = %v", err)
		}
	}
}

func TestNewEntClient(t *testing.T) {
	if _, err := dbpls.NewEntClient(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("NewEntClient(nil) error = %v, want ErrNilConfig", err)
	}
	if _, err := dbpls.NewEntDriver(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("NewEntDriver(nil) error = %v, want ErrNilConfig", err)
	}
	if _, err := dbpls.NewEntClient(&dbpls.ConnectConfig{DataBaseType: "unknown"}); !errors.Is(err, dbpls.ErrUnsupportedDBType) {
		t.Fatalf("NewEntClient(unknown) error = %v, want ErrUnsupportedDBType", err)
	}
	if _, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SQLite),
		DeviceName:   "dbpls-not-exist-driver",
		DSN:          "test.db",
	}); err == nil {
		t.Fatal("NewEntClient(unknown driver) want error, got nil")
	}

	if _, err := dbpls.NewEntClient(&dbpls.ConnectConfig{DataBaseType: string(dbpls.DB_SQLite), DSN: "  "}); !errors.Is(err, dbpls.ErrEmptyDSN) {
		t.Fatalf("NewEntClient(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{DataBaseType: string(dbpls.DB_SQLite)}); !errors.Is(err, dbpls.ErrEmptyDSN) {
		t.Fatalf("NewEntDriver(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType: "unknown",
		DSN:          "dsn",
	}); err == nil {
		t.Fatal("NewEntDriver(unknown type) want error, got nil")
	}

	_, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_Pg),
		DeviceName:   "database/sql-not-exist-driver",
		DSN:          "dsn",
	})
	if err == nil {
		t.Fatal("NewEntDriver(postgres with unknown driver) want error, got nil")
	}

	client, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SqlLite),
		DSN:          filepath.Join(t.TempDir(), "client.db"),
		MaxIdleConns: 1,
		MaxOpenConns: 1,
		MaxLifetimeS: 60,
	})
	if err != nil {
		t.Fatalf("NewEntClient(sqlite) error = %v", err)
	}
	if client.DataBase == nil {
		t.Fatal("NewEntClient(sqlite) DataBase is nil")
	}
	if client.DataBase.Dialect() != dialect.SQLite {
		t.Fatalf("Dialect() = %q, want %q", client.DataBase.Dialect(), dialect.SQLite)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestNewEntDriverPingError(t *testing.T) {
	failingConnClosed.Store(0)
	drv, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_Pg),
		DeviceName:   "dbpls-failing-driver",
		DSN:          "dsn",
	})
	if err == nil {
		t.Fatal("NewEntDriver() want ping error, got nil")
	}
	if drv != nil {
		t.Fatalf("NewEntDriver() driver = %v, want nil", drv)
	}
	if failingConnClosed.Load() == 0 {
		t.Fatal("NewEntDriver(ping failure) leaked opened connection")
	}
}

func TestQueryAndExecSql(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	var users []User
	if err := client.QuerySql(&users, `SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, 20); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if len(users) != 3 {
		t.Fatalf("QuerySql() len = %d, want 3", len(users))
	}
	if users[0].ID != 3 || users[2].ID != 5 {
		t.Fatalf("QuerySql() result = %+v", users)
	}

	// 查询无结果应返回空结果且不报错
	var empty []User
	if err := client.QuerySql(&empty, `SELECT id, name, age FROM users WHERE age > ?`, 100); err != nil {
		t.Fatalf("QuerySql(empty) error = %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("QuerySql(empty) len = %d, want 0", len(empty))
	}

	if err := client.ExecSql(`UPDATE users SET name = ? WHERE id = ?`, "updated", 1); err != nil {
		t.Fatalf("ExecSql(update) error = %v", err)
	}
	var user User
	if err := client.QuerySql(&user, `SELECT id, name, age FROM users WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if user.Name != "updated" {
		t.Fatalf("QuerySql() name = %q, want updated", user.Name)
	}

	var count int
	if err := client.QuerySql(&count, `SELECT COUNT(*) FROM users`); err != nil {
		t.Fatalf("QuerySql(count) error = %v", err)
	}
	if count != 5 {
		t.Fatalf("QuerySql(count) = %d, want 5", count)
	}

	if err := client.QuerySql(&users, `SELECT * FROM not_exists_table`); err == nil {
		t.Fatal("QuerySql(invalid sql) want error, got nil")
	}
	if err := client.ExecSql(`INSERT INTO not_exists_table (id) VALUES (1)`); err == nil {
		t.Fatal("ExecSql(invalid sql) want error, got nil")
	}
}

func TestSelectByPage(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
	var users []User
	if err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page, 18); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if page.Count != 4 || page.PageCount != 2 {
		t.Fatalf("SelectByPage() page = %+v, want Count=4 PageCount=2", page)
	}
	if len(users) != 2 || users[0].ID != 2 || users[1].ID != 3 {
		t.Fatalf("SelectByPage(page1) users = %+v", users)
	}

	page.PageCurrent = 2
	users = nil
	if err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id;`, &users, page, 18); err != nil {
		t.Fatalf("SelectByPage(page2) error = %v", err)
	}
	if len(users) != 2 || users[0].ID != 4 || users[1].ID != 5 {
		t.Fatalf("SelectByPage(page2) users = %+v", users)
	}

	// 超出总页数时返回空列表
	page.PageCurrent = 10
	users = nil
	if err := client.SelectByPage(`SELECT id, name, age FROM users ORDER BY id`, &users, page); err != nil {
		t.Fatalf("SelectByPage(out of range) error = %v", err)
	}
	if page.Count != 5 || page.PageCount != 3 || len(users) != 0 {
		t.Fatalf("SelectByPage(out of range) page=%+v len=%d", page, len(users))
	}
}

func TestSelectByPageInvalidArgs(t *testing.T) {
	client := newTestClient(t)
	var users []User

	if err := client.SelectByPage(`SELECT * FROM users`, &users, nil); !errors.Is(err, dbpls.ErrNilPage) {
		t.Fatalf("nil page error = %v, want ErrNilPage", err)
	}
	if err := client.SelectByPage(`SELECT * FROM users`, &users, &dbpls.PageData{PageSize: 0, PageCurrent: 1}); !errors.Is(err, dbpls.ErrInvalidPageSize) {
		t.Fatalf("invalid page size error = %v, want ErrInvalidPageSize", err)
	}
	if err := client.SelectByPage(`SELECT * FROM users`, &users, &dbpls.PageData{PageSize: 10, PageCurrent: 0}); !errors.Is(err, dbpls.ErrInvalidPageCurrent) {
		t.Fatalf("invalid page current error = %v, want ErrInvalidPageCurrent", err)
	}
	if err := client.SelectByPage(`SELECT * FROM users`, nil, &dbpls.PageData{PageSize: 10, PageCurrent: 1}); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("nil destination error = %v, want ErrNilDestination", err)
	}
	if err := client.QuerySql(nil, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("nil destination QuerySql error = %v, want ErrNilDestination", err)
	}
	if err := client.SelectByPage(`   ; `, &users, &dbpls.PageData{PageSize: 10, PageCurrent: 1}); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("empty sql error = %v, want ErrEmptySQL", err)
	}

	var nilClient *dbpls.EntClient
	if err := nilClient.QuerySql(&users, `SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client QuerySql error = %v, want ErrNilDB", err)
	}
	if err := nilClient.ExecSql(`SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client ExecSql error = %v, want ErrNilDB", err)
	}
	if err := nilClient.SelectByPage(`SELECT 1`, &users, &dbpls.PageData{PageSize: 1, PageCurrent: 1}); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client SelectByPage error = %v, want ErrNilDB", err)
	}
	if err := nilClient.ExecTrans(`SELECT 1`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client ExecTrans error = %v, want ErrNilDB", err)
	}
	if err := nilClient.Transaction(func(tx dialect.Tx) error { return nil }); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client Transaction error = %v, want ErrNilDB", err)
	}
	if err := nilClient.Close(); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client Close error = %v, want ErrNilDB", err)
	}
}

func TestQuerySqlEdgeCases(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	// 单条查询无结果时不报错，目标保持零值
	var notFound User
	if err := client.QuerySql(&notFound, `SELECT id, name, age FROM users WHERE id = ?`, 999); err != nil {
		t.Fatalf("QuerySql(not found) error = %v", err)
	}
	if notFound.ID != 0 || notFound.Name != "" || notFound.Age != 0 {
		t.Fatalf("QuerySql(not found) user = %+v, want zero value", notFound)
	}

	// 非指针目标与类型化 nil 指针返回 ErrNilDestination
	var nilUser *User
	if err := client.QuerySql(nilUser, `SELECT id, name, age FROM users WHERE id = ?`, 1); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("typed nil destination error = %v, want ErrNilDestination", err)
	}
	if err := client.QuerySql(User{}, `SELECT id, name, age FROM users WHERE id = ?`, 1); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("non-pointer destination error = %v, want ErrNilDestination", err)
	}

	// 查询列与结构体字段不匹配时返回扫描错误
	var users []User
	if err := client.QuerySql(&users, `SELECT id AS unknown_col FROM users`); err == nil {
		t.Fatal("QuerySql(slice unknown column) want error, got nil")
	}
	var user User
	if err := client.QuerySql(&user, `SELECT id AS unknown_col FROM users`); err == nil {
		t.Fatal("QuerySql(struct unknown column) want error, got nil")
	}
}

func TestSelectByPageQueryError(t *testing.T) {
	client := newTestClient(t)
	var users []User
	page := &dbpls.PageData{Count: 99, PageCount: 9, PageSize: 10, PageCurrent: 1}
	err := client.SelectByPage(`SELECT * FROM not_exists_table`, &users, page)
	if err == nil {
		t.Fatal("SelectByPage(invalid sql) want error, got nil")
	}
	if !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
		t.Fatalf("SelectByPage(invalid sql) error = %v, want count query wrapper", err)
	}
	if page.Count != 99 || page.PageCount != 9 {
		t.Fatalf("SelectByPage(invalid sql) page = %+v, want unchanged", page)
	}
}

func TestSelectByPageDataFailureKeepsPage(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)
	var users []User
	page := &dbpls.PageData{Count: 99, PageCount: 9, PageSize: 2, PageCurrent: 1}
	err := client.SelectByPage(`SELECT id AS unknown_col FROM users ORDER BY id`, &users, page)
	if err == nil {
		t.Fatal("SelectByPage(data scan error) want error, got nil")
	}
	if !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
		t.Fatalf("SelectByPage(data scan error) error = %v, want page query wrapper", err)
	}
	if page.Count != 99 || page.PageCount != 9 {
		t.Fatalf("SelectByPage(data scan error) page = %+v, want unchanged", page)
	}
}

func TestSelectByPagePlaceholderMismatch(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)
	var users []User

	page := &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
	if err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPage(missing arg) error = %v, want ErrPlaceholderMismatch", err)
	}
	if page.Count != 7 || page.PageCount != 3 {
		t.Fatalf("SelectByPage(missing arg) page = %+v, want unchanged", page)
	}

	page = &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
	if err := client.SelectByPage(`SELECT id, name, age FROM users ORDER BY id`, &users, page, 1); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("SelectByPage(extra arg) error = %v, want ErrPlaceholderMismatch", err)
	}
	if page.Count != 7 || page.PageCount != 3 {
		t.Fatalf("SelectByPage(extra arg) page = %+v, want unchanged", page)
	}
}

func TestTransactionBeginError(t *testing.T) {
	client, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SqlLite),
		DSN:          filepath.Join(t.TempDir(), "closed.db"),
		MaxIdleConns: 1,
		MaxOpenConns: 1,
		MaxLifetimeS: 60,
	})
	if err != nil {
		t.Fatalf("NewEntClient() error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := client.Transaction(func(tx dialect.Tx) error { return nil }); err == nil {
		t.Fatal("Transaction() on closed client want error, got nil")
	}
}

func TestExecTransAndTransaction(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	if err := client.ExecTrans(`UPDATE users SET name = ? WHERE id = ?`, "trans", 1); err != nil {
		t.Fatalf("ExecTrans() error = %v", err)
	}
	var updated User
	if err := client.QuerySql(&updated, `SELECT id, name, age FROM users WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if updated.Name != "trans" {
		t.Fatalf("ExecTrans() name = %q, want trans", updated.Name)
	}
	if err := client.ExecTrans(`UPDATE not_exists_table SET name = ?`, "x"); err == nil {
		t.Fatal("ExecTrans(invalid sql) want error, got nil")
	}

	if err := client.Transaction(func(tx dialect.Tx) error {
		ctx := context.Background()
		if err := tx.Exec(ctx, `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, []any{6, "f", 30}, nil); err != nil {
			return err
		}
		return errors.New("rollback")
	}); err == nil {
		t.Fatal("Transaction() want error, got nil")
	}
	var count int
	if err := client.QuerySql(&count, `SELECT COUNT(*) FROM users WHERE id = ?`, 6); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if count != 0 {
		t.Fatalf("Transaction() rollback failed, count = %d", count)
	}

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Transaction() panic was swallowed")
			}
		}()
		_ = client.Transaction(func(tx dialect.Tx) error {
			ctx := context.Background()
			if err := tx.Exec(ctx, `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, []any{7, "g", 31}, nil); err != nil {
				return err
			}
			panic("boom")
		})
	}()
	if err := client.QuerySql(&count, `SELECT COUNT(*) FROM users WHERE id = ?`, 7); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if count != 0 {
		t.Fatalf("Transaction() panic rollback failed, count = %d", count)
	}

	if err := client.Transaction(nil); err == nil {
		t.Fatal("Transaction(nil) want error, got nil")
	}
}

func TestQuerySqlReuseAndClearDestination(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	users := []User{{ID: 99, Name: "old", Age: 99}}
	if err := client.QuerySql(&users, `SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, 20); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if len(users) != 3 || users[0].ID != 3 {
		t.Fatalf("QuerySql() should replace slice, got %+v", users)
	}
	if err := client.QuerySql(&users, `SELECT id, name, age FROM users WHERE age > ?`, 100); err != nil {
		t.Fatalf("QuerySql(empty) error = %v", err)
	}
	if users == nil || len(users) != 0 {
		t.Fatalf("QuerySql(empty) users = %#v, want non-nil empty slice", users)
	}

	user := User{ID: 88, Name: "old", Age: 88}
	if err := client.QuerySql(&user, `SELECT id, name, age FROM users WHERE id = ?`, 999); err != nil {
		t.Fatalf("QuerySql(not found) error = %v", err)
	}
	if user != (User{}) {
		t.Fatalf("QuerySql(not found) user = %+v, want zero value", user)
	}
}

func TestQuerySqlScalarTypes(t *testing.T) {
	client := newTestClient(t)
	if err := client.ExecSql(`CREATE TABLE scalars (id INTEGER PRIMARY KEY, payload BLOB, created_at DATETIME, name TEXT)`); err != nil {
		t.Fatalf("create table error = %v", err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := client.ExecSql(`INSERT INTO scalars (id, payload, created_at, name) VALUES (?, ?, ?, ?)`, 1, []byte("abc"), now, "alice"); err != nil {
		t.Fatalf("insert error = %v", err)
	}

	var payload []byte
	if err := client.QuerySql(&payload, `SELECT payload FROM scalars WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql([]byte) error = %v", err)
	}
	if string(payload) != "abc" {
		t.Fatalf("QuerySql([]byte) = %q, want abc", payload)
	}

	var createdAt time.Time
	if err := client.QuerySql(&createdAt, `SELECT created_at FROM scalars WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(time.Time) error = %v", err)
	}
	if !createdAt.Equal(now) {
		t.Fatalf("QuerySql(time.Time) = %v, want %v", createdAt, now)
	}

	var name sql.NullString
	if err := client.QuerySql(&name, `SELECT name FROM scalars WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(sql.NullString) error = %v", err)
	}
	if !name.Valid || name.String != "alice" {
		t.Fatalf("QuerySql(sql.NullString) = %+v", name)
	}
}

func TestEmptySQLAndPoolConfigErrors(t *testing.T) {
	client := newTestClient(t)
	var users []User
	if err := client.QuerySql(&users, ` ; ; `); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("QuerySql(empty) error = %v, want ErrEmptySQL", err)
	}
	if err := client.ExecSql(""); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("ExecSql(empty) error = %v, want ErrEmptySQL", err)
	}
	if err := client.ExecTrans("  "); !errors.Is(err, dbpls.ErrEmptySQL) {
		t.Fatalf("ExecTrans(empty) error = %v, want ErrEmptySQL", err)
	}

	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SQLite),
		DSN:          filepath.Join(t.TempDir(), "neg.db"),
		MaxOpenConns: -1,
	}); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
		t.Fatalf("NewEntDriver(negative pool) error = %v, want ErrInvalidPoolConfig", err)
	}
	if err := client.Transaction(nil); !errors.Is(err, dbpls.ErrNilTransactionFunc) {
		t.Fatalf("Transaction(nil) error = %v, want ErrNilTransactionFunc", err)
	}
}

type csvList []string

func (l *csvList) Scan(src any) error {
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return errors.New("unsupported scan source")
	}
	*l = strings.Split(s, ",")
	return nil
}

func TestEntScannerSliceAndOrderByPlaceholder(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	var list csvList
	if err := client.QuerySql(&list, `SELECT ?`, "a,b"); err != nil {
		t.Fatalf("QuerySql(scanner slice) error = %v", err)
	}
	if len(list) != 2 || list[0] != "a" || list[1] != "b" {
		t.Fatalf("QuerySql(scanner slice) = %#v", list)
	}

	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
	var users []User
	if err := client.SelectByPage(
		`SELECT id, name, age FROM users WHERE age >= ? ORDER BY CASE WHEN name = ? THEN 0 ELSE 1 END, id`,
		&users, page, 18, "b",
	); err != nil {
		t.Fatalf("SelectByPage(order by placeholder) error = %v", err)
	}
	if page.Count != 4 || len(users) != 2 || users[0].ID != 2 {
		t.Fatalf("SelectByPage(order by placeholder) page=%+v users=%+v", page, users)
	}
}

func TestNewEntClientAndDriverErrorPaths(t *testing.T) {
	if _, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SqlLite),
		DSN:          filepath.Join(t.TempDir(), "neg.db"),
		MaxIdleConns: -1,
	}); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
		t.Fatalf("NewEntClient(negative pool) error = %v, want ErrInvalidPoolConfig", err)
	}
	if _, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_Pg),
		DeviceName:   "dbpls-failing-driver",
		DSN:          "dsn",
	}); err == nil {
		t.Fatal("NewEntClient(ping failed) want error, got nil")
	}

	// 池参数为 0 时保持 database/sql 默认值且可正常连接。
	drv, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SQLite),
		DSN:          filepath.Join(t.TempDir(), "zero_pool.db"),
	})
	if err != nil {
		t.Fatalf("NewEntDriver(zero pool) error = %v", err)
	}
	if err := drv.Close(); err != nil {
		t.Fatalf("NewEntDriver(zero pool) Close() error = %v", err)
	}

	for _, conf := range []*dbpls.ConnectConfig{
		{DataBaseType: string(dbpls.DB_SQLite), DSN: "dsn", MaxIdleConns: -1},
		{DataBaseType: string(dbpls.DB_SQLite), DSN: "dsn", MaxOpenConns: -1},
		{DataBaseType: string(dbpls.DB_SQLite), DSN: "dsn", MaxLifetimeS: -1},
	} {
		if _, err := dbpls.NewEntDriver(conf); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
			t.Fatalf("NewEntDriver(%+v) error = %v, want ErrInvalidPoolConfig", conf, err)
		}
	}
}

func TestDriverAndDBAccessors(t *testing.T) {
	client := newTestClient(t)
	if client.Driver() != client.DataBase || client.Driver() == nil {
		t.Fatalf("Driver() = %v, want DataBase", client.Driver())
	}
	sqlDB, err := client.DB()
	if err != nil {
		t.Fatalf("DB() error = %v", err)
	}
	if sqlDB == nil {
		t.Fatal("DB() = nil, want underlying *sql.DB")
	}
	var one int
	if err := sqlDB.QueryRow(`SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("DB().QueryRow() = %d, %v; want 1, nil", one, err)
	}

	// Debug 包装后仍可获取底层 *sql.DB。
	client.DataBase = dialect.DebugWithContext(client.DataBase, func(context.Context, ...any) {})
	wrappedDB, err := client.DB()
	if err != nil || wrappedDB != sqlDB {
		t.Fatalf("DB(debug wrapped) = %v, %v; want underlying", wrappedDB, err)
	}
}

func TestContextMethodsAndCancellation(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)
	ctx := context.Background()

	var users []User
	if err := client.QuerySqlContext(ctx, &users, `SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, 20); err != nil {
		t.Fatalf("QuerySqlContext() error = %v", err)
	}
	if len(users) != 3 || users[0].ID != 3 {
		t.Fatalf("QuerySqlContext() users = %+v", users)
	}
	if err := client.ExecSqlContext(ctx, `UPDATE users SET name = ? WHERE id = ?`, "ctx", 1); err != nil {
		t.Fatalf("ExecSqlContext() error = %v", err)
	}

	page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
	users = nil
	if err := client.SelectByPageContext(ctx, `SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page, 18); err != nil {
		t.Fatalf("SelectByPageContext() error = %v", err)
	}
	if page.Count != 4 || page.PageCount != 2 || len(users) != 2 {
		t.Fatalf("SelectByPageContext() page=%+v users=%+v", page, users)
	}

	if err := client.ExecTransContext(ctx, `UPDATE users SET name = ? WHERE id = ?`, "trans-ctx", 2); err != nil {
		t.Fatalf("ExecTransContext() error = %v", err)
	}
	if err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		return tx.Exec(ctx, `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, []any{6, "f", 30}, nil)
	}); err != nil {
		t.Fatalf("TransactionContext(commit) error = %v", err)
	}
	var user User
	if err := client.QuerySqlContext(ctx, &user, `SELECT id, name, age FROM users WHERE id = ?`, 6); err != nil {
		t.Fatalf("QuerySqlContext(id=6) error = %v", err)
	}
	if user.ID != 6 || user.Name != "f" || user.Age != 30 {
		t.Fatalf("TransactionContext(commit) user = %+v", user)
	}

	rollbackErr := errors.New("rollback ctx")
	err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if err := tx.Exec(ctx, `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, []any{7, "g", 31}, nil); err != nil {
			return err
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("TransactionContext(rollback) error = %v, want %v", err, rollbackErr)
	}
	var count int
	if err := client.QuerySqlContext(ctx, &count, `SELECT COUNT(*) FROM users WHERE id = ?`, 7); err != nil {
		t.Fatalf("QuerySqlContext(count) error = %v", err)
	}
	if count != 0 {
		t.Fatalf("TransactionContext(rollback) inserted count = %d, want 0", count)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var one int
	if err := client.QuerySqlContext(canceled, &one, `SELECT 1`); !errors.Is(err, context.Canceled) {
		t.Fatalf("QuerySqlContext(canceled) error = %v, want context.Canceled", err)
	}
	if err := client.ExecSqlContext(canceled, `UPDATE users SET name = ? WHERE id = ?`, "x", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecSqlContext(canceled) error = %v, want context.Canceled", err)
	}
	canceledPage := &dbpls.PageData{Count: 5, PageCount: 3, PageSize: 2, PageCurrent: 1}
	if err := client.SelectByPageContext(canceled, `SELECT id, name, age FROM users ORDER BY id`, &users, canceledPage); !errors.Is(err, context.Canceled) {
		t.Fatalf("SelectByPageContext(canceled) error = %v, want context.Canceled", err)
	}
	if canceledPage.Count != 5 || canceledPage.PageCount != 3 {
		t.Fatalf("SelectByPageContext(canceled) page = %+v, want unchanged", canceledPage)
	}
	if err := client.ExecTransContext(canceled, `UPDATE users SET name = ? WHERE id = ?`, "x", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecTransContext(canceled) error = %v, want context.Canceled", err)
	}
	if err := client.TransactionContext(canceled, func(tx dialect.Tx) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("TransactionContext(canceled) error = %v, want context.Canceled", err)
	}

	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	if err := client.QuerySqlContext(deadlineCtx, &one, `SELECT 1`); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("QuerySqlContext(deadline) error = %v, want context.DeadlineExceeded", err)
	}
	if err := client.ExecSqlContext(deadlineCtx, `UPDATE users SET name = ? WHERE id = ?`, "x", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecSqlContext(deadline) error = %v, want context.DeadlineExceeded", err)
	}
	deadlinePage := &dbpls.PageData{Count: 5, PageCount: 3, PageSize: 2, PageCurrent: 1}
	if err := client.SelectByPageContext(deadlineCtx, `SELECT id, name, age FROM users ORDER BY id`, &users, deadlinePage); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SelectByPageContext(deadline) error = %v, want context.DeadlineExceeded", err)
	}
	if deadlinePage.Count != 5 || deadlinePage.PageCount != 3 {
		t.Fatalf("SelectByPageContext(deadline) page = %+v, want unchanged", deadlinePage)
	}
	if err := client.TransactionContext(deadlineCtx, func(tx dialect.Tx) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("TransactionContext(deadline) error = %v, want context.DeadlineExceeded", err)
	}
}

type upperText string

func (u *upperText) Scan(src any) error {
	switch v := src.(type) {
	case string:
		*u = upperText(strings.ToUpper(v))
	case []byte:
		*u = upperText(strings.ToUpper(string(v)))
	case nil:
		*u = ""
	default:
		return errors.New("unsupported scan source")
	}
	return nil
}

func TestQuerySqlScalarSlices(t *testing.T) {
	client := newTestClient(t)
	if err := client.ExecSql(`CREATE TABLE scalar_slices (id INTEGER PRIMARY KEY, ts DATETIME, name TEXT, tag TEXT)`); err != nil {
		t.Fatalf("create table error = %v", err)
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := now.Add(2 * time.Hour)
	rows := []struct {
		id   int
		ts   any
		name any
		tag  any
	}{
		{id: 1, ts: now, name: "alice", tag: "a,b"},
		{id: 2, ts: later, name: nil, tag: "c"},
		{id: 3, ts: nil, name: "carol", tag: nil},
	}
	for _, row := range rows {
		if err := client.ExecSql(`INSERT INTO scalar_slices (id, ts, name, tag) VALUES (?, ?, ?, ?)`, row.id, row.ts, row.name, row.tag); err != nil {
			t.Fatalf("insert error = %v", err)
		}
	}

	var times []time.Time
	if err := client.QuerySql(&times, `SELECT ts FROM scalar_slices WHERE ts IS NOT NULL ORDER BY id`); err != nil {
		t.Fatalf("QuerySql([]time.Time) error = %v", err)
	}
	if len(times) != 2 || !times[0].Equal(now) || !times[1].Equal(later) {
		t.Fatalf("QuerySql([]time.Time) = %v, want [%v %v]", times, now, later)
	}
	times = []time.Time{now}
	if err := client.QuerySql(&times, `SELECT ts FROM scalar_slices WHERE id = ?`, 999); err != nil {
		t.Fatalf("QuerySql(empty []time.Time) error = %v", err)
	}
	if times == nil || len(times) != 0 {
		t.Fatalf("QuerySql(empty []time.Time) = %#v, want non-nil empty slice", times)
	}

	var timePtrs []*time.Time
	if err := client.QuerySql(&timePtrs, `SELECT ts FROM scalar_slices ORDER BY id`); err != nil {
		t.Fatalf("QuerySql([]*time.Time) error = %v", err)
	}
	if len(timePtrs) != 3 || timePtrs[0] == nil || !timePtrs[0].Equal(now) ||
		timePtrs[1] == nil || !timePtrs[1].Equal(later) || timePtrs[2] != nil {
		t.Fatalf("QuerySql([]*time.Time) = %#v", timePtrs)
	}

	var names []sql.NullString
	if err := client.QuerySql(&names, `SELECT name FROM scalar_slices ORDER BY id`); err != nil {
		t.Fatalf("QuerySql([]sql.NullString) error = %v", err)
	}
	if len(names) != 3 || !names[0].Valid || names[0].String != "alice" ||
		names[1].Valid || names[1].String != "" ||
		!names[2].Valid || names[2].String != "carol" {
		t.Fatalf("QuerySql([]sql.NullString) = %+v", names)
	}

	var namePtrs []*sql.NullString
	if err := client.QuerySql(&namePtrs, `SELECT name FROM scalar_slices ORDER BY id`); err != nil {
		t.Fatalf("QuerySql([]*sql.NullString) error = %v", err)
	}
	if len(namePtrs) != 3 ||
		namePtrs[0] == nil || !namePtrs[0].Valid || namePtrs[0].String != "alice" ||
		namePtrs[1] != nil ||
		namePtrs[2] == nil || !namePtrs[2].Valid || namePtrs[2].String != "carol" {
		t.Fatalf("QuerySql([]*sql.NullString) = %#v", namePtrs)
	}

	var tags []upperText
	if err := client.QuerySql(&tags, `SELECT tag FROM scalar_slices WHERE tag IS NOT NULL ORDER BY id`); err != nil {
		t.Fatalf("QuerySql([]upperText) error = %v", err)
	}
	if len(tags) != 2 || tags[0] != "A,B" || tags[1] != "C" {
		t.Fatalf("QuerySql([]upperText) = %#v, want [A,B C]", tags)
	}
}

func TestExecSqlResult(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	res, err := client.ExecSqlResult(`UPDATE users SET name = ? WHERE id = ?`, "res", 1)
	if err != nil {
		t.Fatalf("ExecSqlResult() error = %v", err)
	}
	affected, err := res.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatalf("ExecSqlResult() RowsAffected = %d, %v; want 1, nil", affected, err)
	}
	res, err = client.ExecSqlResultContext(context.Background(), `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, 6, "f", 30)
	if err != nil {
		t.Fatalf("ExecSqlResultContext() error = %v", err)
	}
	if id, err := res.LastInsertId(); err != nil || id != 6 {
		t.Fatalf("ExecSqlResultContext() LastInsertId = %d, %v; want 6, nil", id, err)
	}
	if _, err := client.ExecSqlResult(`UPDATE not_exists SET name = ?`, "x"); err == nil {
		t.Fatal("ExecSqlResult(invalid sql) want error, got nil")
	}
	if _, err := client.ExecSqlResultContext(nil, `UPDATE users SET name = ?`, "x"); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("ExecSqlResultContext(nil ctx) error = %v, want ErrNilContext", err)
	}
}

func TestQueryExecValidationAndPlaceholders(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	var users []User
	if err := client.QuerySql(&users, `SELECT id, name, age FROM users WHERE age >= ?`, 18, 19); !errors.Is(err, dbpls.ErrPlaceholderMismatch) {
		t.Fatalf("QuerySql(mismatch) error = %v, want ErrPlaceholderMismatch", err)
	}
	if !errors.Is(dbpls.ErrParamCountMismatch, dbpls.ErrPlaceholderMismatch) {
		t.Fatal("ErrParamCountMismatch must alias ErrPlaceholderMismatch")
	}
	if err := client.ExecSql(`UPDATE users SET name = ? WHERE id = ?`, "only-one"); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("ExecSql(mismatch) error = %v, want ErrParamCountMismatch", err)
	}
	if err := client.ExecTrans(`UPDATE users SET name = ? WHERE id = ?`, "only-one"); !errors.Is(err, dbpls.ErrParamCountMismatch) {
		t.Fatalf("ExecTrans(mismatch) error = %v, want ErrParamCountMismatch", err)
	}

	// 字符串/注释/反引号内的 ? 与占位符共存
	if err := client.ExecSql(`UPDATE users SET name = ? WHERE id = ? AND name <> '?'`, "q", 1); err != nil {
		t.Fatalf("ExecSql(literal ?) error = %v", err)
	}
	if err := client.QuerySql(&users, `SELECT id, name, age FROM users WHERE name = '?' OR name = ? ORDER BY id`, "b"); err != nil {
		t.Fatalf("QuerySql(literal ?) error = %v", err)
	}
	if len(users) != 1 || users[0].ID != 2 {
		t.Fatalf("QuerySql(literal ?) users = %+v, want user 2", users)
	}
}

func TestSelectByPageContracts(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	var users []User
	page := &dbpls.PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
	for _, sqlStr := range []string{
		`SELECT id, name, age FROM users ORDER BY id LIMIT 1`,
		`SELECT id, name, age FROM users ORDER BY id OFFSET 1`,
		`SELECT id, name, age FROM users ORDER BY id FETCH NEXT 1 ROWS ONLY`,
		`SELECT id, name, age FROM users ORDER BY id FOR UPDATE`,
		`SELECT id, name, age FROM users ORDER BY id FOR SHARE`,
		`SELECT id, name, age FROM users ORDER BY id LOCK IN SHARE MODE`,
		`SELECT id, name, age FROM users ORDER BY id OPTION (RECOMPILE)`,
	} {
		err := client.SelectByPage(sqlStr, &users, page)
		if !errors.Is(err, dbpls.ErrUnsupportedPagination) {
			t.Fatalf("SelectByPage(%q) error = %v, want ErrUnsupportedPagination", sqlStr, err)
		}
		if page.Count != 7 || page.PageCount != 3 {
			t.Fatalf("SelectByPage(%q) page = %+v, want unchanged", sqlStr, page)
		}
	}

	// CTE + 分页
	page = &dbpls.PageData{PageSize: 2, PageCurrent: 2}
	err := client.SelectByPage(
		`WITH filtered AS (SELECT id, name, age FROM users WHERE age >= ?) SELECT id, name, age FROM filtered ORDER BY id;`,
		&users, page, 18,
	)
	if err != nil {
		t.Fatalf("SelectByPage(CTE) error = %v", err)
	}
	if page.Count != 4 || page.PageCount != 2 || len(users) != 2 || users[0].ID != 4 || users[1].ID != 5 {
		t.Fatalf("SelectByPage(CTE) page=%+v users=%+v", page, users)
	}
}

func TestTransactionContractEdges(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)
	ctx := context.Background()

	if err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if err := tx.Commit(); !errors.Is(err, dbpls.ErrTransactionManaged) {
			return err
		}
		if err := tx.Rollback(); !errors.Is(err, dbpls.ErrTransactionManaged) {
			return err
		}
		return tx.Exec(ctx, `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, []any{6, "f", 30}, nil)
	}); err != nil {
		t.Fatalf("TransactionContext(managed) error = %v", err)
	}
	var count int
	if err := client.QuerySql(&count, `SELECT COUNT(*) FROM users WHERE id = ?`, 6); err != nil || count != 1 {
		t.Fatalf("TransactionContext(managed) count = %d, %v; want 1", count, err)
	}

	if err := client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if err := tx.Exec(ctx, `INSERT INTO users (id, name, age) VALUES (?, ?, ?)`, []any{7, "g", 30}, nil); err != nil {
			return err
		}
		return tx.Commit()
	}); !errors.Is(err, dbpls.ErrTransactionManaged) {
		t.Fatalf("TransactionContext(commit in callback) error = %v, want ErrTransactionManaged", err)
	}
	if err := client.QuerySql(&count, `SELECT COUNT(*) FROM users WHERE id = ?`, 7); err != nil || count != 0 {
		t.Fatalf("TransactionContext(commit in callback) rolled back count = %d, %v; want 0", count, err)
	}

	// 事务选项 + 回调出错自动回滚
	rollbackErr := errors.New("options rollback")
	err := client.TransactionContextOptions(ctx, &sql.TxOptions{ReadOnly: true}, func(tx dialect.Tx) error {
		if err := tx.Exec(ctx, `UPDATE users SET name = ? WHERE id = ?`, []any{"ro", 1}, nil); err != nil {
			return err
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("TransactionContextOptions(rollback) error = %v, want %v", err, rollbackErr)
	}
	var name string
	if err := client.QuerySql(&name, `SELECT name FROM users WHERE id = ?`, 1); err != nil || name != "a" {
		t.Fatalf("TransactionContextOptions(rollback) name = %q, %v; want a", name, err)
	}
	// 普通选项成功
	if err := client.TransactionContextOptions(ctx, &sql.TxOptions{}, func(tx dialect.Tx) error {
		return tx.Exec(ctx, `UPDATE users SET name = ? WHERE id = ?`, []any{"opt", 1}, nil)
	}); err != nil {
		t.Fatalf("TransactionContextOptions() error = %v", err)
	}
}

type ScanTagBase struct {
	Name string `sql:"name,omitempty"`
}

type ScanTagUser struct {
	ScanTagBase
	ID     int    `json:"id,omitempty"`
	Secret string `sql:"-"`
	Hidden string `json:"-"`
}

type ScanPtrBase struct {
	Age  int
	City string
}

type ScanPtrUser struct {
	*ScanPtrBase
	ID int
}

func TestQuerySqlMapRawBytesAndStructTags(t *testing.T) {
	client := newTestClient(t)
	prepareUsers(t, client)

	var m map[string]any
	if err := client.QuerySql(&m, `SELECT id, name, age FROM users WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(map) error = %v", err)
	}
	if len(m) != 3 || m["name"] != "a" {
		t.Fatalf("QuerySql(map) = %#v", m)
	}
	m = nil
	if err := client.QuerySql(&m, `SELECT id FROM users WHERE id = ?`, 999); err != nil || m == nil || len(m) != 0 {
		t.Fatalf("QuerySql(empty map) = %#v, %v; want non-nil empty map", m, err)
	}
	var maps []map[string]any
	if err := client.QuerySql(&maps, `SELECT id, name FROM users WHERE id <= ? ORDER BY id`, 2); err != nil || len(maps) != 2 {
		t.Fatalf("QuerySql([]map) = %#v, %v", maps, err)
	}
	if err := client.QuerySql(&maps, `SELECT id FROM users WHERE id = ?`, 999); err != nil || maps == nil || len(maps) != 0 {
		t.Fatalf("QuerySql(empty []map) = %#v, %v; want non-nil empty slice", maps, err)
	}

	if err := client.ExecSql(`CREATE TABLE blobs (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatalf("create blobs error = %v", err)
	}
	if err := client.ExecSql(`INSERT INTO blobs (id, payload) VALUES (?, ?)`, 1, []byte("abcd")); err != nil {
		t.Fatalf("insert blob error = %v", err)
	}
	if err := client.ExecSql(`INSERT INTO blobs (id, payload) VALUES (?, ?)`, 2, nil); err != nil {
		t.Fatalf("insert null blob error = %v", err)
	}
	var raw sql.RawBytes
	if err := client.QuerySql(&raw, `SELECT payload FROM blobs WHERE id = ?`, 1); err != nil || string(raw) != "abcd" {
		t.Fatalf("QuerySql(RawBytes) = %q, %v", raw, err)
	}
	var raws []sql.RawBytes
	if err := client.QuerySql(&raws, `SELECT payload FROM blobs ORDER BY id`); err != nil || len(raws) != 2 || string(raws[0]) != "abcd" || raws[1] != nil {
		t.Fatalf("QuerySql([]RawBytes) = %#v, %v", raws, err)
	}
	var nilRaw sql.RawBytes = sql.RawBytes("old")
	if err := client.QuerySql(&nilRaw, `SELECT payload FROM blobs WHERE id = ?`, 2); err != nil || nilRaw != nil {
		t.Fatalf("QuerySql(null RawBytes) = %#v, %v; want nil", nilRaw, err)
	}
	var payload []byte = []byte("old")
	if err := client.QuerySql(&payload, `SELECT payload FROM blobs WHERE id = ?`, 2); err != nil || payload != nil {
		t.Fatalf("QuerySql(null []byte) = %#v, %v; want nil", payload, err)
	}

	var tagged ScanTagUser
	if err := client.QuerySql(&tagged, `SELECT id, name FROM users WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(embedded tag) error = %v", err)
	}
	if tagged.ID != 1 || tagged.Name != "a" {
		t.Fatalf("QuerySql(embedded tag) = %+v", tagged)
	}
	if err := client.QuerySql(&tagged, `SELECT secret FROM users WHERE id = ?`, 1); err == nil {
		t.Fatal("QuerySql(sql:\"-\") want error, got nil")
	}
	var ptrUser ScanPtrUser
	if err := client.QuerySql(&ptrUser, `SELECT id, age FROM users WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(embedded pointer) error = %v", err)
	}
	if ptrUser.ID != 1 || ptrUser.ScanPtrBase == nil || ptrUser.Age != 16 {
		t.Fatalf("QuerySql(embedded pointer) = %+v", ptrUser)
	}
}

func TestConnectConfigTimeoutsAndPoolEdges(t *testing.T) {
	client, err := dbpls.NewEntClient(&dbpls.ConnectConfig{
		DataBaseType:     string(dbpls.DB_SqlLite),
		DSN:              filepath.Join(t.TempDir(), "timeout.db"),
		MaxIdleConns:     1,
		MaxOpenConns:     1,
		MaxLifetimeS:     60,
		ConnMaxIdleTimeS: 30,
		ConnectTimeoutS:  2,
		QueryTimeoutS:    1,
	})
	if err != nil {
		t.Fatalf("NewEntClient(timeouts) error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType:     string(dbpls.DB_SQLite),
		DSN:              filepath.Join(t.TempDir(), "neg.db"),
		ConnMaxIdleTimeS: -1,
	}); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
		t.Fatalf("NewEntDriver(negative idle time) error = %v, want ErrInvalidPoolConfig", err)
	}
	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType:    string(dbpls.DB_SQLite),
		DSN:             filepath.Join(t.TempDir(), "neg.db"),
		ConnectTimeoutS: -1,
	}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
		t.Fatalf("NewEntDriver(negative connect timeout) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType:    string(dbpls.DB_SQLite),
		DSN:             filepath.Join(t.TempDir(), "neg.db"),
		ConnectTimeoutS: 1 << 62,
	}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
		t.Fatalf("NewEntDriver(overflow connect timeout) error = %v, want ErrInvalidTimeout", err)
	}
	if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_SQLite),
		DSN:          filepath.Join(t.TempDir(), "overflow.db"),
		MaxLifetimeS: 1 << 62,
	}); !errors.Is(err, dbpls.ErrInvalidPoolConfig) {
		t.Fatalf("NewEntDriver(overflow lifetime) error = %v, want ErrInvalidPoolConfig", err)
	}
	for _, queryTimeout := range []int{-1, 1 << 62} {
		if _, err := dbpls.NewEntDriver(&dbpls.ConnectConfig{
			DataBaseType:  string(dbpls.DB_SQLite),
			DSN:           filepath.Join(t.TempDir(), "neg.db"),
			QueryTimeoutS: queryTimeout,
		}); !errors.Is(err, dbpls.ErrInvalidTimeout) {
			t.Fatalf("NewEntDriver(QueryTimeoutS=%d) error = %v, want ErrInvalidTimeout", queryTimeout, err)
		}
	}
}
