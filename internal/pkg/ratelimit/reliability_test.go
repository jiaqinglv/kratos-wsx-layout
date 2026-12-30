package ratelimit

import (
	"testing"
	"time"
)

func TestLimiterIgnoresClockRollback(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := New(1, 1)
	limiter.now = func() time.Time { return now }
	limiter.last = now
	if _, err := limiter.Allow(); err != nil {
		t.Fatalf("Allow() error = %v", err)
	}
	now = now.Add(-time.Minute)
	if _, err := limiter.Allow(); err == nil {
		t.Fatal("Allow() after clock rollback should not gain tokens")
	}
	// 恢复到原本时间线，不应因为 last 被回拨而额外补充令牌。
	now = time.Unix(1000, 0)
	if _, err := limiter.Allow(); err == nil {
		t.Fatal("Allow() at same original timestamp should still be limited")
	}
}
