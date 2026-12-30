package data

import (
	"context"
	stdsql "database/sql"
	"errors"
	"testing"

	"kratos-wsx-layout/internal/data/ent"
	entdb "kratos-wsx-layout/internal/pkg/database/ent"

	"entgo.io/ent/dialect"
)

func newMainTxData(t *testing.T, drv dialect.Driver) *Data {
	t.Helper()
	wrapper, err := entdb.NewEntClientWithDriver(&entdb.ConnectConfig{DataBaseType: string(entdb.DB_SQLite)}, drv)
	if err != nil {
		t.Fatalf("NewEntClientWithDriver() error = %v", err)
	}
	return &Data{
		db:       ent.NewClient(ent.Driver(wrapper.DataBase)),
		database: wrapper,
	}
}

func TestWithTxMainBranchFailureAndRollback(t *testing.T) {
	ctx := context.Background()
	errBegin := errors.New("main begin failed")
	errCommit := errors.New("main commit failed")
	errRollback := errors.New("main rollback failed")
	errCallback := errors.New("main callback failed")

	t.Run("begin", func(t *testing.T) {
		drv := &mainTxDriver{beginErr: errBegin}
		d := newMainTxData(t, drv)
		if err := d.WithTx(ctx, func(context.Context, *Data) error { return nil }); !errors.Is(err, errBegin) {
			t.Fatalf("WithTx(begin) error = %v, want begin error", err)
		}
	})
	t.Run("commit failure rolls back raw dialect tx", func(t *testing.T) {
		drv := &mainTxDriver{commitErr: errCommit}
		d := newMainTxData(t, drv)
		if err := d.WithTx(ctx, func(context.Context, *Data) error { return nil }); !errors.Is(err, errCommit) {
			t.Fatalf("WithTx(commit) error = %v, want commit error", err)
		}
		if drv.commits != 1 || drv.rollbacks != 1 {
			t.Fatalf("commits=%d rollbacks=%d, want 1/1", drv.commits, drv.rollbacks)
		}
	})
	t.Run("commit failure ignores ErrTxDone rollback", func(t *testing.T) {
		drv := &mainTxDriver{commitErr: errCommit, rollbackErr: stdsql.ErrTxDone}
		d := newMainTxData(t, drv)
		err := d.WithTx(ctx, func(context.Context, *Data) error { return nil })
		if !errors.Is(err, errCommit) || errors.Is(err, stdsql.ErrTxDone) {
			t.Fatalf("WithTx(commit, ErrTxDone) error = %v, want commit error only", err)
		}
		if drv.commits != 1 || drv.rollbacks != 1 {
			t.Fatalf("commits=%d rollbacks=%d, want 1/1", drv.commits, drv.rollbacks)
		}
	})
	t.Run("commit and rollback errors joined", func(t *testing.T) {
		drv := &mainTxDriver{commitErr: errCommit, rollbackErr: errRollback}
		d := newMainTxData(t, drv)
		err := d.WithTx(ctx, func(context.Context, *Data) error { return nil })
		if !errors.Is(err, errCommit) || !errors.Is(err, errRollback) {
			t.Fatalf("WithTx(commit+rollback) error = %v, want both errors", err)
		}
	})
	t.Run("callback error rolls back", func(t *testing.T) {
		drv := &mainTxDriver{}
		d := newMainTxData(t, drv)
		if err := d.WithTx(ctx, func(context.Context, *Data) error { return errCallback }); !errors.Is(err, errCallback) {
			t.Fatalf("WithTx(callback) error = %v, want callback error", err)
		}
		if drv.commits != 0 || drv.rollbacks != 1 {
			t.Fatalf("commits=%d rollbacks=%d, want 0/1", drv.commits, drv.rollbacks)
		}
	})
	t.Run("panic rolls back", func(t *testing.T) {
		drv := &mainTxDriver{}
		d := newMainTxData(t, drv)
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

type mainTxDriver struct {
	beginErr    error
	commitErr   error
	rollbackErr error
	commits     int
	rollbacks   int
}

func (d *mainTxDriver) Dialect() string { return dialect.SQLite }
func (d *mainTxDriver) Close() error    { return nil }
func (d *mainTxDriver) Tx(context.Context) (dialect.Tx, error) {
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	return &mainTx{driver: d}, nil
}
func (d *mainTxDriver) Exec(context.Context, string, any, any) error {
	return errors.New("unexpected main exec")
}
func (d *mainTxDriver) Query(context.Context, string, any, any) error {
	return errors.New("unexpected main query")
}

type mainTx struct{ driver *mainTxDriver }

func (t *mainTx) Commit() error {
	t.driver.commits++
	return t.driver.commitErr
}
func (t *mainTx) Rollback() error {
	t.driver.rollbacks++
	return t.driver.rollbackErr
}
func (t *mainTx) Exec(context.Context, string, any, any) error {
	return errors.New("unexpected main tx exec")
}
func (t *mainTx) Query(context.Context, string, any, any) error {
	return errors.New("unexpected main tx query")
}
