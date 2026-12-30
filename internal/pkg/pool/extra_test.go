package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/panjf2000/ants/v2"
)

type cancelAfterFirstCheck struct {
	context.Context
	calls atomic.Int32
}

func (c *cancelAfterFirstCheck) Err() error {
	if c.calls.Add(1) <= 1 {
		return nil
	}
	return context.Canceled
}

func TestPoolSubmitContextSkipsCanceled(t *testing.T) {
	p, err := New(Options{Size: 1, Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer p.ReleaseTimeout(time.Second)
	custom := &cancelAfterFirstCheck{Context: context.Background()}
	called := atomic.Bool{}
	if err := p.SubmitContext(custom, func(context.Context) { called.Store(true) }); err != nil {
		t.Fatalf("SubmitContext() error = %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if called.Load() {
		t.Fatal("task ran with canceled context")
	}
}

func TestPoolNewError(t *testing.T) {
	orig := newAntsPool
	newAntsPool = func(int, ...ants.Option) (*ants.Pool, error) { return nil, errors.New("pool failed") }
	defer func() { newAntsPool = orig }()
	if _, err := New(Options{}); err == nil {
		t.Fatal("New(pool error) error = nil")
	}
}
