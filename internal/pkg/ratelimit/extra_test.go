package ratelimit

import "testing"

func TestRatelimitDefaults(t *testing.T) {
	l := New(0, 0)
	if l.rate != 1 || l.burst != 1 || l.tokens != 1 {
		t.Fatalf("limiter defaults = %+v", l)
	}
}
