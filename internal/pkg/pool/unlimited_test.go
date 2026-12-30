package pool

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolUnlimited(t *testing.T) {
	p, err := New(Options{Size: -1, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("New(unlimited) error = %v", err)
	}
	defer p.ReleaseTimeout(time.Second)
	if p.Cap() != -1 {
		t.Fatalf("Cap(unlimited) = %d, want -1", p.Cap())
	}
	var ran atomic.Int32
	for range 8 {
		if err := p.Submit(func() { ran.Add(1) }); err != nil {
			t.Fatalf("Submit() error = %v", err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if ran.Load() != 8 {
		t.Fatalf("completed tasks = %d, want 8", ran.Load())
	}

	// pre_alloc 与不限制容量不兼容
	if _, err := New(Options{Size: -1, PreAlloc: true, Logger: discardLogger()}); err == nil {
		t.Fatal("New(unlimited pre_alloc) error = nil")
	}
	// 小于 -1 的值非法
	if _, err := New(Options{Size: -2}); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("New(size=-2) error = %v, want ErrInvalidSize", err)
	}
}
