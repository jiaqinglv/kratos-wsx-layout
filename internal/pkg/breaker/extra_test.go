package breaker

import "testing"

func TestBreakerDefaults(t *testing.T) {
	cb := New(Options{Name: "default"})
	if cb == nil {
		t.Fatal("New(defaults) = nil")
	}
}
