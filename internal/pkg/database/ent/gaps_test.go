package entdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"
)

type entTypedNilTxDriver struct {
	*fakeDriver
}

func (d *entTypedNilTxDriver) Tx(context.Context) (dialect.Tx, error) {
	var tx *fakeTx
	return tx, nil
}

func (d *entTypedNilTxDriver) BeginTx(context.Context, *sql.TxOptions) (dialect.Tx, error) {
	var tx *fakeTx
	return tx, nil
}

func TestEntTypedNilMatrix(t *testing.T) {
	ctx := context.Background()
	if isNilInterfaceValue(struct{}{}) {
		t.Fatal("isNilInterfaceValue(non-pointer struct) = true, want false")
	}
	var nilClient *EntClient
	if style, err := nilClient.resolvePlaceholderStyle(); err != nil || style != "" {
		t.Fatalf("nil resolvePlaceholderStyle() = %q, %v", style, err)
	}
	if style, err := nilClient.resolvePlaceholderStyleLocked(); err != nil || style != "" {
		t.Fatalf("nil resolvePlaceholderStyleLocked() = %q, %v", style, err)
	}
	if err := nilClient.transactionWithContext(ctx, nil, func(dialect.Tx) error { return nil }); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil transactionWithContext() error = %v, want ErrNilDB", err)
	}
	normal := &EntClient{DataBase: &fakeDriver{dialectName: dialect.Postgres}}
	if style, err := normal.resolvePlaceholderStyle(); err != nil || style != "postgres" {
		t.Fatalf("resolvePlaceholderStyle() = %q, %v, want postgres nil", style, err)
	}
	var nilDrv *fakeDriver
	if _, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite)}, nilDrv); !errors.Is(err, ErrNilDB) {
		t.Fatalf("NewEntClientWithDriver(typed nil) error = %v, want ErrNilDB", err)
	}

	client := &EntClient{DataBase: nilDrv}
	var n int
	if err := client.QuerySql(&n, `SELECT 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("QuerySql(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.QuerySqlContext(ctx, &n, `SELECT 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("QuerySqlContext(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.ExecSql(`UPDATE t SET n = 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("ExecSql(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.ExecSqlContext(ctx, `UPDATE t SET n = 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("ExecSqlContext(typed nil db) error = %v, want ErrNilDB", err)
	}
	if _, err := client.ExecSqlResult(`UPDATE t SET n = 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("ExecSqlResult(typed nil db) error = %v, want ErrNilDB", err)
	}
	if _, err := client.ExecSqlResultContext(ctx, `UPDATE t SET n = 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("ExecSqlResultContext(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.ExecTrans(`UPDATE t SET n = 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("ExecTrans(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.ExecTransContext(ctx, `UPDATE t SET n = 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("ExecTransContext(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.Transaction(func(tx dialect.Tx) error { return nil }); !errors.Is(err, ErrNilDB) {
		t.Fatalf("Transaction(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.TransactionContextOptions(ctx, &sql.TxOptions{}, func(tx dialect.Tx) error { return nil }); !errors.Is(err, ErrNilDB) {
		t.Fatalf("TransactionContextOptions(typed nil db) error = %v, want ErrNilDB", err)
	}
	var users []fakeScanUser
	if err := client.SelectByPage(`SELECT id, name, age FROM users`, &users, &PageData{PageSize: 1, PageCurrent: 1}); !errors.Is(err, ErrNilDB) {
		t.Fatalf("SelectByPage(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.SelectByPageContext(ctx, `SELECT id, name, age FROM users`, &users, &PageData{PageSize: 1, PageCurrent: 1}); !errors.Is(err, ErrNilDB) {
		t.Fatalf("SelectByPageContext(typed nil db) error = %v, want ErrNilDB", err)
	}
	if err := client.queryScan(&n, `SELECT 1`); !errors.Is(err, ErrNilDB) {
		t.Fatalf("queryScan(typed nil db) error = %v, want ErrNilDB", err)
	}
	if _, err := client.DB(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("DB(typed nil db) error = %v, want ErrNilDB", err)
	}
	if client.Driver() != nil {
		t.Fatalf("Driver(typed nil db) = %v, want nil", client.Driver())
	}
	if err := client.Close(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("Close(typed nil db) error = %v, want ErrNilDB", err)
	}
	if got := client.rewriteSQL(`SELECT ?`); got != `SELECT ?` {
		t.Fatalf("rewriteSQL(typed nil db) = %q, want unchanged", got)
	}

	var nilSQLDriver *entsql.Driver
	if underlyingSQLDB(nilSQLDriver) != nil {
		t.Fatal("underlyingSQLDB(typed nil entsql.Driver) != nil")
	}
	var nilDebugDriver *dialect.DebugDriver
	if underlyingSQLDB(nilDebugDriver) != nil {
		t.Fatal("underlyingSQLDB(typed nil DebugDriver) != nil")
	}
	if underlyingSQLDB(&entsql.Driver{}) != nil {
		t.Fatal("underlyingSQLDB(empty entsql.Driver) != nil")
	}
	if _, err := (&EntClient{DataBase: &entsql.Driver{}}).DB(); !errors.Is(err, ErrNoUnderlyingDB) {
		t.Fatalf("DB(empty entsql.Driver) error = %v, want ErrNoUnderlyingDB", err)
	}

	var nilTx *fakeTx
	txClient := WithDialectTx(nilTx, "postgres")
	if txClient.PlaceholderStyle != "postgres" || txClient.DataBase.Dialect() != dialect.Postgres {
		t.Fatalf("WithDialectTx(typed nil tx) style=%q dialect=%q", txClient.PlaceholderStyle, txClient.DataBase.Dialect())
	}
	if err := txClient.ExecSql(`UPDATE t SET n = ?`, 1); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(typed nil tx) ExecSql error = %v, want ErrNilTransaction", err)
	}
	if err := txClient.QuerySql(&n, `SELECT ?`, 1); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(typed nil tx) QuerySql error = %v, want ErrNilTransaction", err)
	}
	if _, err := txClient.ExecSqlResult(`UPDATE t SET n = ?`, 1); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(typed nil tx) ExecSqlResult error = %v, want ErrNilTransaction", err)
	}
	if err := txClient.SelectByPage(`SELECT id, name, age FROM users`, &users, &PageData{PageSize: 1, PageCurrent: 1}); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(typed nil tx) SelectByPage error = %v, want ErrNilTransaction", err)
	}
	if err := txClient.DataBase.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(typed nil tx) driver Exec error = %v, want ErrNilTransaction", err)
	}
	if err := txClient.DataBase.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("WithDialectTx(typed nil tx) driver Query error = %v, want ErrNilTransaction", err)
	}
	if _, err := txClient.DataBase.Tx(ctx); !errors.Is(err, ErrTransactionUnsupported) {
		t.Fatalf("WithDialectTx(typed nil tx) driver Tx error = %v, want ErrTransactionUnsupported", err)
	}
	if err := txClient.Close(); err != nil {
		t.Fatalf("WithDialectTx(typed nil tx) Close error = %v", err)
	}

	drv := &fakeDriver{dialectName: dialect.SQLite}
	base := &EntClient{DataBase: drv}
	typedTx := &entTx{tx: nilTx, ec: base}
	if err := typedTx.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("entTx(typed nil tx) Exec error = %v, want ErrNilTransaction", err)
	}
	if err := typedTx.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilTransaction) {
		t.Fatalf("entTx(typed nil tx) Query error = %v, want ErrNilTransaction", err)
	}
	typedDB := &entTx{tx: &fakeTx{drv: drv}, ec: &EntClient{DataBase: nilDrv}}
	if err := typedDB.Exec(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilDB) {
		t.Fatalf("entTx(typed nil db) Exec error = %v, want ErrNilDB", err)
	}
	var nilEntTx *entTx
	if err := nilEntTx.Query(ctx, `SELECT 1`, nil, nil); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil entTx Query error = %v, want ErrNilDB", err)
	}

	for _, opts := range []*sql.TxOptions{nil, {ReadOnly: true}} {
		nilTxDrv := &entTypedNilTxDriver{fakeDriver: &fakeDriver{dialectName: dialect.SQLite}}
		c := &EntClient{DataBase: nilTxDrv}
		called := false
		err := c.TransactionContextOptions(ctx, opts, func(tx dialect.Tx) error { called = true; return nil })
		if !errors.Is(err, ErrNilTransaction) || called {
			t.Fatalf("TransactionContextOptions(typed nil returned tx, opts=%v) err=%v called=%v", opts, err, called)
		}
	}
}

type entJSONNested struct {
	Count int `json:"count"`
}

type entJSONRecord struct {
	Tags   []string       `json:"tags"`
	Meta   map[string]any `json:"meta"`
	Nested *entJSONNested `json:"nested"`
	Title  string         `json:"title"`
}

type entJSONFailMarker struct{}

var errEntJSONFail = errors.New("custom json unmarshal failure")

func (*entJSONFailMarker) UnmarshalJSON([]byte) error { return errEntJSONFail }

type entJSONFailRecord struct {
	Bad entJSONFailMarker `json:"bad"`
}

func TestEntDecodeJSONWrapper(t *testing.T) {
	drv := &fakeDriver{responses: []fakeResponse{
		{
			columns: []string{"tags", "meta", "nested", "title"},
			values: [][]driver.Value{
				{[]byte(`["a","b"]`), []byte(`{"k":"v"}`), []byte(`{"count":2}`), "hello"},
				{nil, nil, nil, "only-title"},
			},
		},
		{
			columns: []string{"tags", "meta", "nested", "title"},
			values:  [][]driver.Value{{nil, nil, nil, "fresh"}},
		},
		{
			columns: []string{"tags"},
			values:  [][]driver.Value{{[]byte("not-json")}},
		},
		{
			columns: []string{"bad"},
			values:  [][]driver.Value{{[]byte(`{}`)}},
		},
	}}
	client := &EntClient{DataBase: drv}

	var records []entJSONRecord
	if err := client.queryScan(&records, `SELECT tags, meta, nested, title`); err != nil {
		t.Fatalf("queryScan(DecodeJSON slice) error = %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("queryScan(DecodeJSON slice) len = %d, want 2", len(records))
	}
	if len(records[0].Tags) != 2 || records[0].Tags[0] != "a" || records[0].Tags[1] != "b" {
		t.Fatalf("records[0].Tags = %#v", records[0].Tags)
	}
	if records[0].Meta["k"] != "v" {
		t.Fatalf("records[0].Meta = %#v", records[0].Meta)
	}
	if records[0].Nested == nil || records[0].Nested.Count != 2 || records[0].Title != "hello" {
		t.Fatalf("records[0] = %#v", records[0])
	}
	if len(records[1].Tags) != 0 || records[1].Meta != nil || records[1].Nested != nil || records[1].Title != "only-title" {
		t.Fatalf("records[1] = %#v, want NULL fields reset", records[1])
	}

	record := entJSONRecord{
		Tags:   []string{"stale"},
		Meta:   map[string]any{"stale": true},
		Nested: &entJSONNested{Count: 9},
		Title:  "stale",
	}
	if err := client.queryScan(&record, `SELECT tags, meta, nested, title`); err != nil {
		t.Fatalf("queryScan(DecodeJSON single null) error = %v", err)
	}
	if record.Tags != nil || record.Meta != nil || record.Nested != nil || record.Title != "fresh" {
		t.Fatalf("queryScan(DecodeJSON single null) = %#v, want stale fields cleared", record)
	}

	var bad entJSONRecord
	err := client.queryScan(&bad, `SELECT tags`)
	if err == nil || !strings.Contains(err.Error(), `sqlscan: decode json column "tags"`) {
		t.Fatalf("queryScan(invalid json) error = %v, want decode json column error", err)
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Fatalf("queryScan(invalid json) error = %v, want wrapped *json.SyntaxError", err)
	}

	var failRec entJSONFailRecord
	err = client.queryScan(&failRec, `SELECT bad`)
	if !errors.Is(err, errEntJSONFail) || !strings.Contains(err.Error(), `sqlscan: decode json column "bad"`) {
		t.Fatalf("queryScan(custom json error) error = %v, want wrapped sentinel", err)
	}
}

type entNullUser struct {
	ID   int     `json:"id"`
	Name string  `json:"name"`
	Age  int     `json:"age"`
	Note *string `json:"note"`
}

type entNullScannerUser struct {
	ID   int            `json:"id"`
	Name sql.NullString `json:"name"`
}

type entKeepScanner struct {
	Val string
}

func (s *entKeepScanner) Scan(src any) error {
	if src != nil {
		if b, ok := src.([]byte); ok {
			s.Val = string(b)
		} else if str, ok := src.(string); ok {
			s.Val = str
		}
	}
	return nil
}

func TestEntNullRealSQLiteStaleReset(t *testing.T) {
	client, err := NewEntClient(&ConnectConfig{
		DataBaseType: string(DB_SQLite),
		DSN:          filepath.Join(t.TempDir(), "null.db"),
	})
	if err != nil {
		t.Fatalf("NewEntClient() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.ExecSql(`CREATE TABLE null_ent (id INTEGER PRIMARY KEY, name TEXT, age INTEGER, note TEXT, payload BLOB)`); err != nil {
		t.Fatalf("create table error = %v", err)
	}
	if err := client.ExecSql(`INSERT INTO null_ent (id, name, age, note, payload) VALUES (?, NULL, NULL, NULL, NULL)`, 1); err != nil {
		t.Fatalf("insert error = %v", err)
	}

	staleNote := "stale"
	user := entNullUser{ID: 9, Name: "stale", Age: 42, Note: &staleNote}
	if err := client.QuerySql(&user, `SELECT id, name, age, note FROM null_ent WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(struct null) error = %v", err)
	}
	if user.ID != 1 || user.Name != "" || user.Age != 0 || user.Note != nil {
		t.Fatalf("QuerySql(struct null) = %+v, want stale fields cleared", user)
	}

	users := []entNullUser{{ID: 9, Name: "stale", Age: 42, Note: &staleNote}}
	if err := client.QuerySql(&users, `SELECT id, name, age, note FROM null_ent WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(slice null) error = %v", err)
	}
	if len(users) != 1 || users[0].ID != 1 || users[0].Name != "" || users[0].Age != 0 || users[0].Note != nil {
		t.Fatalf("QuerySql(slice null) = %+v, want stale fields cleared", users)
	}

	userPtr := &entNullUser{ID: 9, Name: "stale", Age: 42, Note: &staleNote}
	if err := client.QuerySql(&userPtr, `SELECT id, name, age, note FROM null_ent WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(pointer struct null) error = %v", err)
	}
	if userPtr == nil || userPtr.ID != 1 || userPtr.Name != "" || userPtr.Age != 0 || userPtr.Note != nil {
		t.Fatalf("QuerySql(pointer struct null) = %+v, want stale fields cleared", userPtr)
	}

	scannerUser := entNullScannerUser{ID: 9, Name: sql.NullString{String: "stale", Valid: true}}
	if err := client.QuerySql(&scannerUser, `SELECT id, name FROM null_ent WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(scanner field null) error = %v", err)
	}
	if scannerUser.ID != 1 || scannerUser.Name.Valid || scannerUser.Name.String != "" {
		t.Fatalf("QuerySql(scanner field null) = %+v, want cleared", scannerUser)
	}

	ns := sql.NullString{String: "stale", Valid: true}
	if err := client.QuerySql(&ns, `SELECT name FROM null_ent WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(sql.Scanner null) error = %v", err)
	}
	if ns.Valid || ns.String != "" {
		t.Fatalf("QuerySql(sql.Scanner null) = %+v, want zero", ns)
	}

	keep := entKeepScanner{Val: "stale"}
	if err := client.QuerySql(&keep, `SELECT name FROM null_ent WHERE id = ?`, 1); err != nil {
		t.Fatalf("QuerySql(keep scanner null) error = %v", err)
	}
	if keep.Val != "" {
		t.Fatalf("QuerySql(keep scanner null) = %q, want cleared", keep.Val)
	}
}

func TestEntTransactionPanicWithRollbackErr(t *testing.T) {
	rollbackErr := errors.New("rollback boom")
	drv := &fakeDriver{dialectName: dialect.SQLite, rollbackErr: rollbackErr}
	client := &EntClient{DataBase: drv}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = client.TransactionContext(context.Background(), func(tx dialect.Tx) error {
			panic("panic with rollback error")
		})
	}()
	if recovered != "panic with rollback error" {
		t.Fatalf("panic = %v, want original panic", recovered)
	}
	if drv.lastTx == nil || drv.lastTx.committed || !drv.lastTx.rolledBack {
		t.Fatalf("tx state = %+v, want rolled back", drv.lastTx)
	}
}

func TestEntCloseLifecycle(t *testing.T) {
	t.Run("external driver not closed", func(t *testing.T) {
		ext := &fakeDriver{dialectName: dialect.SQLite, closeErr: errors.New("must not close")}
		client, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite)}, ext)
		if err != nil {
			t.Fatalf("NewEntClientWithDriver() error = %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("Close() error = %v, want nil", err)
		}
		if ext.closeCount != 0 {
			t.Fatalf("external driver closed %d times, want 0", ext.closeCount)
		}
		// 注入驱动由调用方管理，Close 不再依赖当前 DataBase 字段。
		client.DataBase = nil
		if err := client.Close(); err != nil {
			t.Fatalf("repeated Close(cleared DataBase) error = %v, want nil", err)
		}
		if ext.closeCount != 0 {
			t.Fatalf("external driver closed %d times after repeated Close, want 0", ext.closeCount)
		}
	})

	t.Run("owned driver close error", func(t *testing.T) {
		closeErr := errors.New("owned close failed")
		drv := &fakeDriver{dialectName: dialect.SQLite, closeErr: closeErr}
		client := &EntClient{DataBase: drv, ownedDriver: drv}
		if err := client.Close(); !errors.Is(err, closeErr) {
			t.Fatalf("Close() error = %v, want %v", err, closeErr)
		}
		if drv.closeCount != 1 {
			t.Fatalf("owned driver close count = %d, want 1", drv.closeCount)
		}
		if err := client.Close(); !errors.Is(err, closeErr) {
			t.Fatalf("repeated Close() error = %v, want cached %v", err, closeErr)
		}
		if drv.closeCount != 1 {
			t.Fatalf("owned driver repeated close count = %d, want 1", drv.closeCount)
		}
	})

	t.Run("owned close independent of current DataBase", func(t *testing.T) {
		owned := &fakeDriver{dialectName: dialect.SQLite}
		replacement := &fakeDriver{dialectName: dialect.SQLite}
		client := &EntClient{DataBase: replacement, ownedDriver: owned}
		if err := client.Close(); err != nil {
			t.Fatalf("Close(replaced DataBase) error = %v, want nil", err)
		}
		if owned.closeCount != 1 || replacement.closeCount != 0 {
			t.Fatalf("close counts owned=%d replacement=%d, want 1/0", owned.closeCount, replacement.closeCount)
		}
		if err := client.Close(); err != nil || owned.closeCount != 1 {
			t.Fatalf("repeated Close(replaced DataBase) err=%v count=%d, want nil/1", err, owned.closeCount)
		}

		manual := &EntClient{DataBase: &fakeDriver{dialectName: dialect.SQLite}}
		if err := manual.Close(); err != nil {
			t.Fatalf("Close(manual non-owned DataBase) error = %v, want nil", err)
		}

		ownedNil := &fakeDriver{dialectName: dialect.SQLite}
		nilClient := &EntClient{DataBase: nil, ownedDriver: ownedNil}
		if err := nilClient.Close(); err != nil {
			t.Fatalf("Close(nil DataBase, owned driver) error = %v, want nil", err)
		}
		if ownedNil.closeCount != 1 {
			t.Fatalf("owned close count with nil DataBase = %d, want 1", ownedNil.closeCount)
		}
	})

	t.Run("owned concurrent close once", func(t *testing.T) {
		closeErr := errors.New("concurrent owned close failed")
		drv := &concurrentEntDriver{name: dialect.SQLite, closeErr: closeErr}
		client := &EntClient{DataBase: drv, ownedDriver: drv}
		var wg sync.WaitGroup
		errCh := make(chan error, 16)
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errCh <- client.Close()
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if !errors.Is(err, closeErr) {
				t.Fatalf("concurrent Close() error = %v, want %v", err, closeErr)
			}
		}
		if got := drv.closeCount.Load(); got != 1 {
			t.Fatalf("concurrent owned driver close count = %d, want 1", got)
		}
	})

	t.Run("owned repeated close and query after close", func(t *testing.T) {
		client, err := NewEntClient(&ConnectConfig{
			DataBaseType: string(DB_SQLite),
			DSN:          filepath.Join(t.TempDir(), "close.db"),
		})
		if err != nil {
			t.Fatalf("NewEntClient() error = %v", err)
		}
		if err := client.ExecSql(`CREATE TABLE close_ent (id INTEGER PRIMARY KEY)`); err != nil {
			t.Fatalf("create table error = %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("repeated Close() error = %v", err)
		}
		var n int
		if err := client.QuerySql(&n, `SELECT COUNT(*) FROM close_ent`); err == nil {
			t.Fatal("QuerySql() after Close want error, got nil")
		}
	})
}

func TestEntScanFailureLeavesTargetAndJoinsCloseError(t *testing.T) {
	scanErr := errors.New("scan boom")
	closeErr := errors.New("close boom")
	drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
		{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}, scanErr: scanErr},
		{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}, scanErr: scanErr},
		{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}, scanErr: scanErr},
		{columns: []string{"a", "b"}, values: [][]driver.Value{{int64(1), int64(2)}}, scanErr: scanErr, closeErr: closeErr},
	}}
	client := &EntClient{DataBase: drv}

	user := fakeScanUser{ID: 9, Name: "keep", Age: 7}
	if err := client.queryScan(&user, `SELECT id, name, age`); !errors.Is(err, scanErr) {
		t.Fatalf("queryScan(struct scan error) error = %v, want %v", err, scanErr)
	}
	if user != (fakeScanUser{ID: 9, Name: "keep", Age: 7}) {
		t.Fatalf("queryScan(struct scan error) modified target: %+v", user)
	}

	users := []fakeScanUser{{ID: 9, Name: "keep", Age: 7}}
	if err := client.queryScan(&users, `SELECT id, name, age`); !errors.Is(err, scanErr) {
		t.Fatalf("queryScan(slice scan error) error = %v, want %v", err, scanErr)
	}
	if len(users) != 1 || users[0] != (fakeScanUser{ID: 9, Name: "keep", Age: 7}) {
		t.Fatalf("queryScan(slice scan error) modified target: %+v", users)
	}

	n := 42
	if err := client.queryScan(&n, `SELECT n`); !errors.Is(err, scanErr) {
		t.Fatalf("queryScan(scalar scan error) error = %v, want %v", err, scanErr)
	}
	if n != 42 {
		t.Fatalf("queryScan(scalar scan error) = %d, want 42", n)
	}

	var joined int
	err := client.queryScan(&joined, `SELECT a, b`)
	if !errors.Is(err, scanErr) || !errors.Is(err, closeErr) {
		t.Fatalf("queryScan(scan+close) error = %v, want both scan and close errors", err)
	}
}

func TestEntEmptyResultResetsMapSliceAndPointers(t *testing.T) {
	drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
		{columns: []string{"id"}},
		{columns: []string{"n"}},
		{columns: []string{"n"}},
		{columns: []string{"id", "name", "age"}},
		{columns: []string{"id"}},
	}}
	client := &EntClient{DataBase: drv}

	m := map[string]any{"keep": 1}
	if err := client.queryScan(&m, `SELECT id`); err != nil || m == nil || len(m) != 0 {
		t.Fatalf("queryScan(empty map) = %#v, %v; want non-nil empty map", m, err)
	}

	nums := []int{9}
	if err := client.queryScan(&nums, `SELECT n`); err != nil || nums == nil || len(nums) != 0 {
		t.Fatalf("queryScan(empty []int) = %#v, %v; want non-nil empty slice", nums, err)
	}

	initial := 9
	scalarPtr := &initial
	if err := client.queryScan(&scalarPtr, `SELECT n`); err != nil || scalarPtr != nil {
		t.Fatalf("queryScan(empty *int) = %v, %v; want nil", scalarPtr, err)
	}

	structPtr := &fakeScanUser{ID: 9}
	if err := client.queryScan(&structPtr, `SELECT id, name, age`); err != nil || structPtr != nil {
		t.Fatalf("queryScan(empty *struct) = %+v, %v; want nil", structPtr, err)
	}

	maps := []map[string]any{{"keep": 1}}
	if err := client.queryScan(&maps, `SELECT id`); err != nil || maps == nil || len(maps) != 0 {
		t.Fatalf("queryScan(empty []map) = %#v, %v; want non-nil empty slice", maps, err)
	}
}

func TestEntExactSQLMultiDialect(t *testing.T) {
	type dialectCase struct {
		name         string
		dialectName  string
		style        string
		wantQuery    string
		wantExec     string
		wantCount    string
		wantData     string
		wantDataArgs []any
	}
	cases := []dialectCase{
		{
			name:         "postgres",
			dialectName:  dialect.Postgres,
			wantQuery:    `SELECT n FROM t WHERE a = $1 AND b = $2`,
			wantExec:     `UPDATE t SET n = $1 WHERE id = $2`,
			wantCount:    "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= $1\n) x",
			wantData:     "SELECT id, name, age FROM users WHERE age >= $1 ORDER BY id\nLIMIT $2 OFFSET $3",
			wantDataArgs: []any{18, 2, int64(2)},
		},
		{
			name:         "mysql",
			dialectName:  dialect.MySQL,
			wantQuery:    `SELECT n FROM t WHERE a = ? AND b = ?`,
			wantExec:     `UPDATE t SET n = ? WHERE id = ?`,
			wantCount:    "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= ?\n) x",
			wantData:     "SELECT id, name, age FROM users WHERE age >= ? ORDER BY id\nLIMIT ? OFFSET ?",
			wantDataArgs: []any{18, 2, int64(2)},
		},
		{
			name:         "sqlite",
			dialectName:  dialect.SQLite,
			wantQuery:    `SELECT n FROM t WHERE a = ? AND b = ?`,
			wantExec:     `UPDATE t SET n = ? WHERE id = ?`,
			wantCount:    "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= ?\n) x",
			wantData:     "SELECT id, name, age FROM users WHERE age >= ? ORDER BY id\nLIMIT ? OFFSET ?",
			wantDataArgs: []any{18, 2, int64(2)},
		},
		{
			name:         "clickhouse",
			dialectName:  string(DB_ClickHouse),
			wantQuery:    `SELECT n FROM t WHERE a = ? AND b = ?`,
			wantExec:     `UPDATE t SET n = ? WHERE id = ?`,
			wantCount:    "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= ?\n) x",
			wantData:     "SELECT id, name, age FROM users WHERE age >= ? ORDER BY id\nLIMIT ? OFFSET ?",
			wantDataArgs: []any{18, 2, int64(2)},
		},
		{
			name:         "sqlserver default mssql",
			dialectName:  string(DB_SQLServer),
			wantQuery:    `SELECT n FROM t WHERE a = ? AND b = ?`,
			wantExec:     `UPDATE t SET n = ? WHERE id = ?`,
			wantCount:    "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= ?\n) x",
			wantData:     "SELECT id, name, age FROM users WHERE age >= ? ORDER BY id\nOFFSET ? ROWS FETCH NEXT ? ROWS ONLY",
			wantDataArgs: []any{18, int64(2), 2},
		},
		{
			name:         "sqlserver explicit style",
			dialectName:  string(DB_SQLServer),
			style:        "sqlserver",
			wantQuery:    `SELECT n FROM t WHERE a = @p1 AND b = @p2`,
			wantExec:     `UPDATE t SET n = @p1 WHERE id = @p2`,
			wantCount:    "SELECT COUNT(*) FROM (SELECT id, name, age FROM users WHERE age >= @p1\n) x",
			wantData:     "SELECT id, name, age FROM users WHERE age >= @p1 ORDER BY id\nOFFSET @p2 ROWS FETCH NEXT @p3 ROWS ONLY",
			wantDataArgs: []any{18, int64(2), 2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv := &fakeDriver{
				dialectName: tc.dialectName,
				responses: []fakeResponse{
					{columns: []string{"n"}, values: [][]driver.Value{{int64(1)}}},
					{columns: []string{"count"}, values: [][]driver.Value{{int64(1)}}},
					{columns: []string{"id", "name", "age"}, values: [][]driver.Value{{int64(1), "a", int64(20)}}},
				},
			}
			client := &EntClient{DataBase: drv, PlaceholderStyle: tc.style}
			var n int
			if err := client.QuerySql(&n, `SELECT n FROM t WHERE a = ? AND b = ?`, 1, "x"); err != nil || n != 1 {
				t.Fatalf("QuerySql() n=%d err=%v", n, err)
			}
			if err := client.ExecSql(`UPDATE t SET n = ? WHERE id = ?`, "y", 2); err != nil {
				t.Fatalf("ExecSql() error = %v", err)
			}
			var users []fakeScanUser
			page := &PageData{PageSize: 2, PageCurrent: 2}
			if err := client.SelectByPage(`SELECT id, name, age FROM users WHERE age >= ? ORDER BY id`, &users, page, 18); err != nil {
				t.Fatalf("SelectByPage() error = %v", err)
			}

			if len(drv.queries) != 3 {
				t.Fatalf("queries len = %d, want 3", len(drv.queries))
			}
			if drv.queries[0] != tc.wantQuery {
				t.Fatalf("QuerySql query = %q, want %q", drv.queries[0], tc.wantQuery)
			}
			if len(drv.args[0]) != 2 || drv.args[0][0] != 1 || drv.args[0][1] != "x" {
				t.Fatalf("QuerySql args = %#v, want [1 x]", drv.args[0])
			}
			if len(drv.execQueries) != 1 || drv.execQueries[0] != tc.wantExec {
				t.Fatalf("ExecSql query = %v, want %q", drv.execQueries, tc.wantExec)
			}
			if len(drv.execArgs) != 1 || len(drv.execArgs[0]) != 2 || drv.execArgs[0][0] != "y" || drv.execArgs[0][1] != 2 {
				t.Fatalf("ExecSql args = %#v, want [y 2]", drv.execArgs)
			}
			if drv.queries[1] != tc.wantCount || drv.queries[2] != tc.wantData {
				t.Fatalf("SelectByPage queries = [%q %q], want [%q %q]", drv.queries[1], drv.queries[2], tc.wantCount, tc.wantData)
			}
			if len(drv.args[1]) != 1 || drv.args[1][0] != 18 {
				t.Fatalf("SelectByPage count args = %#v, want [18]", drv.args[1])
			}
			if len(drv.args[2]) != len(tc.wantDataArgs) {
				t.Fatalf("SelectByPage data args = %#v, want %#v", drv.args[2], tc.wantDataArgs)
			}
			for i := range tc.wantDataArgs {
				if drv.args[2][i] != tc.wantDataArgs[i] {
					t.Fatalf("SelectByPage data args = %#v, want %#v", drv.args[2], tc.wantDataArgs)
				}
			}
		})
	}
}

func TestEntMixedPlaceholdersAllEntries(t *testing.T) {
	ctx := context.Background()
	assertErr := func(t *testing.T, label string, err error) {
		t.Helper()
		if !errors.Is(err, ErrPlaceholderMismatch) || !errors.Is(err, ErrMixedPlaceholders) {
			t.Fatalf("%s error = %v, want ErrPlaceholderMismatch and ErrMixedPlaceholders", label, err)
		}
	}
	assertIdle := func(t *testing.T, label string, drv *fakeDriver, page *PageData) {
		t.Helper()
		if len(drv.queries) != 0 || len(drv.execQueries) != 0 || drv.lastTx != nil {
			t.Fatalf("%s executed work: queries=%d execs=%d lastTx=%v", label, len(drv.queries), len(drv.execQueries), drv.lastTx)
		}
		if page != nil && (page.Count != 0 || page.PageCount != 0) {
			t.Fatalf("%s modified page: %+v", label, page)
		}
	}
	newClient := func() (*EntClient, *fakeDriver) {
		drv := &fakeDriver{dialectName: dialect.Postgres, responses: []fakeResponse{{
			columns: []string{"n"}, values: [][]driver.Value{{int64(1)}},
		}}}
		return &EntClient{DataBase: drv}, drv
	}

	client, drv := newClient()
	var n int
	assertErr(t, "QuerySql", client.QuerySql(&n, `SELECT $1, ?`, 1, 2))
	assertIdle(t, "QuerySql", drv, nil)

	client, drv = newClient()
	assertErr(t, "QuerySqlContext", client.QuerySqlContext(ctx, &n, `SELECT $1, ?`, 1, 2))
	assertIdle(t, "QuerySqlContext", drv, nil)

	client, drv = newClient()
	assertErr(t, "ExecSql", client.ExecSql(`UPDATE t SET a = $1 WHERE b = ?`, 1, 2))
	assertIdle(t, "ExecSql", drv, nil)

	client, drv = newClient()
	assertErr(t, "ExecSqlContext", client.ExecSqlContext(ctx, `UPDATE t SET a = $1 WHERE b = ?`, 1, 2))
	assertIdle(t, "ExecSqlContext", drv, nil)

	client, drv = newClient()
	_, err := client.ExecSqlResult(`UPDATE t SET a = $1 WHERE b = ?`, 1, 2)
	assertErr(t, "ExecSqlResult", err)
	assertIdle(t, "ExecSqlResult", drv, nil)

	client, drv = newClient()
	_, err = client.ExecSqlResultContext(ctx, `UPDATE t SET a = $1 WHERE b = ?`, 1, 2)
	assertErr(t, "ExecSqlResultContext", err)
	assertIdle(t, "ExecSqlResultContext", drv, nil)

	client, drv = newClient()
	assertErr(t, "ExecTrans", client.ExecTrans(`UPDATE t SET a = $1 WHERE b = ?`, 1, 2))
	assertIdle(t, "ExecTrans", drv, nil)

	client, drv = newClient()
	assertErr(t, "ExecTransContext", client.ExecTransContext(ctx, `UPDATE t SET a = $1 WHERE b = ?`, 1, 2))
	assertIdle(t, "ExecTransContext", drv, nil)

	client, drv = newClient()
	var users []fakeScanUser
	page := &PageData{PageSize: 2, PageCurrent: 1}
	assertErr(t, "SelectByPage", client.SelectByPage(`SELECT id, name, age FROM users WHERE id = $1 AND name = ? ORDER BY id`, &users, page, 1, "x"))
	assertIdle(t, "SelectByPage", drv, page)

	client, drv = newClient()
	page = &PageData{PageSize: 2, PageCurrent: 1}
	assertErr(t, "SelectByPageContext", client.SelectByPageContext(ctx, `SELECT id, name, age FROM users WHERE id = $1 AND name = ? ORDER BY id`, &users, page, 1, "x"))
	assertIdle(t, "SelectByPageContext", drv, page)

	client, drv = newClient()
	err = client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if execErr := tx.Exec(ctx, `UPDATE t SET a = $1 WHERE b = ?`, []any{1, 2}, nil); execErr != nil {
			return execErr
		}
		return nil
	})
	assertErr(t, "tx.Exec", err)
	if len(drv.execQueries) != 0 || drv.lastTx == nil || !drv.lastTx.rolledBack {
		t.Fatalf("tx.Exec execQueries=%d lastTx=%+v", len(drv.execQueries), drv.lastTx)
	}

	client, drv = newClient()
	err = client.TransactionContext(ctx, func(tx dialect.Tx) error {
		if queryErr := tx.Query(ctx, `SELECT $1, ?`, []any{1, 2}, &entsql.Rows{}); queryErr != nil {
			return queryErr
		}
		return nil
	})
	assertErr(t, "tx.Query", err)
	if len(drv.queries) != 0 || drv.lastTx == nil || !drv.lastTx.rolledBack {
		t.Fatalf("tx.Query queries=%d lastTx=%+v", len(drv.queries), drv.lastTx)
	}
}

func TestEntSelectByPageStageTimeouts(t *testing.T) {
	t.Run("count stage timeout keeps page", func(t *testing.T) {
		drv := &fakeDriver{
			dialectName: dialect.SQLite,
			responses:   []fakeResponse{{columns: []string{"count"}, delay: 200 * time.Millisecond}},
		}
		client := &EntClient{DataBase: drv, queryTimeout: 20 * time.Millisecond}
		page := &PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var users []fakeScanUser
		err := client.SelectByPage(`SELECT id, name, age FROM users ORDER BY id`, &users, page)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
			t.Fatalf("SelectByPage(count timeout) error = %v, want wrapped DeadlineExceeded", err)
		}
		if page.Count != 7 || page.PageCount != 3 || len(drv.queries) != 1 {
			t.Fatalf("SelectByPage(count timeout) page=%+v queries=%d", page, len(drv.queries))
		}
	})

	t.Run("data stage timeout keeps page", func(t *testing.T) {
		drv := &fakeDriver{
			dialectName: dialect.SQLite,
			responses: []fakeResponse{
				{columns: []string{"count"}, values: [][]driver.Value{{int64(3)}}},
				{columns: []string{"id", "name", "age"}, delay: 200 * time.Millisecond},
			},
		}
		client := &EntClient{DataBase: drv, queryTimeout: 20 * time.Millisecond}
		page := &PageData{Count: 7, PageCount: 3, PageSize: 2, PageCurrent: 1}
		var users []fakeScanUser
		err := client.SelectByPage(`SELECT id, name, age FROM users ORDER BY id`, &users, page)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("SelectByPage(data timeout) error = %v, want wrapped DeadlineExceeded", err)
		}
		if page.Count != 7 || page.PageCount != 3 || len(drv.queries) != 2 {
			t.Fatalf("SelectByPage(data timeout) page=%+v queries=%d", page, len(drv.queries))
		}
	})
}

type entTagRecord struct {
	SQLName      string `sql:"sql_name" json:"json_name"`
	JSONOnly     string `json:"json_only"`
	Plain        string
	ExcludedSQL  string       `sql:"-"`
	ExcludedJSON string       `json:"-"`
	Raw          sql.RawBytes `json:"raw"`
}

func TestEntTagPriorityAndRawBytesField(t *testing.T) {
	raw := []byte("abcd")
	drv := &fakeDriver{dialectName: dialect.SQLite, responses: []fakeResponse{
		{columns: []string{"sql_name", "json_only", "plain", "raw"}, values: [][]driver.Value{{"s", "j", "p", raw}}},
		{columns: []string{"json_name"}, values: [][]driver.Value{{"x"}}},
		{columns: []string{"excludedsql"}, values: [][]driver.Value{{"x"}}},
		{columns: []string{"excludedjson"}, values: [][]driver.Value{{"x"}}},
	}}
	client := &EntClient{DataBase: drv}
	var rec entTagRecord
	if err := client.queryScan(&rec, `SELECT sql_name, json_only, plain, raw`); err != nil {
		t.Fatalf("queryScan(tags) error = %v", err)
	}
	if rec.SQLName != "s" || rec.JSONOnly != "j" || rec.Plain != "p" {
		t.Fatalf("queryScan(tags) = %+v", rec)
	}
	if string(rec.Raw) != "abcd" {
		t.Fatalf("queryScan(RawBytes field) = %q, want abcd", rec.Raw)
	}
	raw[0] = 'z'
	if string(rec.Raw) != "abcd" {
		t.Fatalf("queryScan(RawBytes field) not cloned: %q", rec.Raw)
	}

	if err := client.queryScan(&rec, `SELECT json_name`); err == nil || !strings.Contains(err.Error(), "unknown column") {
		t.Fatalf("queryScan(json tag shadowed by sql tag) error = %v, want unknown column", err)
	}
	if err := client.queryScan(&rec, `SELECT excludedsql`); err == nil || !strings.Contains(err.Error(), "unknown column") {
		t.Fatalf("queryScan(sql:-) error = %v, want unknown column", err)
	}
	if err := client.queryScan(&rec, `SELECT excludedjson`); err == nil || !strings.Contains(err.Error(), "unknown column") {
		t.Fatalf("queryScan(json:-) error = %v, want unknown column", err)
	}
}

type concurrentEntDriver struct {
	name       string
	closeErr   error
	closeCount atomic.Int64
}

func (d *concurrentEntDriver) Exec(context.Context, string, any, any) error { return nil }
func (d *concurrentEntDriver) Query(_ context.Context, _ string, _, v any) error {
	rows, ok := v.(*entsql.Rows)
	if !ok {
		return errors.New("concurrentEntDriver: invalid rows destination")
	}
	*rows = entsql.Rows{ColumnScanner: &fakeRows{
		columns: []string{"n"},
		values:  [][]driver.Value{{int64(1)}},
	}}
	return nil
}
func (d *concurrentEntDriver) Tx(context.Context) (dialect.Tx, error) {
	return nil, ErrTransactionUnsupported
}
func (d *concurrentEntDriver) Close() error {
	d.closeCount.Add(1)
	return d.closeErr
}
func (d *concurrentEntDriver) Dialect() string { return d.name }

func TestEntConcurrentReplaceDataBaseAndClose(t *testing.T) {
	drvA := &concurrentEntDriver{name: dialect.SQLite}
	drvB := &concurrentEntDriver{name: dialect.Postgres}
	client, err := NewEntClientWithDriver(&ConnectConfig{DataBaseType: string(DB_SQLite)}, drvA)
	if err != nil {
		t.Fatalf("NewEntClientWithDriver() error = %v", err)
	}
	ctx := context.Background()
	for round := 0; round < 4; round++ {
		if round%2 == 0 {
			client.DataBase = drvB
		} else {
			client.DataBase = drvA
		}
		start := make(chan struct{})
		errCh := make(chan error, 64)
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for j := 0; j < 20; j++ {
					var n int
					if err := client.QuerySqlContext(ctx, &n, `SELECT n FROM t`); err != nil {
						errCh <- err
						return
					}
					if n != 1 {
						errCh <- errors.New("unexpected query result")
						return
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 20; j++ {
				if err := client.Close(); err != nil {
					errCh <- err
					return
				}
			}
		}()
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("round %d error = %v", round, err)
		}
	}
}
