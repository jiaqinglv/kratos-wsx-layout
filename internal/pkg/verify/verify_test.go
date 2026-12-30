package verify

import (
	"errors"
	"testing"
	"time"
)

func TestManager(t *testing.T) {
	now := time.Unix(1000, 0)
	manager := New(Options{
		Length:      4,
		TTL:         time.Minute,
		MaxAttempts: 2,
		Cooldown:    time.Second,
		Now:         func() time.Time { return now },
	})
	if manager.String() == "" {
		t.Fatal("String() empty")
	}
	code, err := manager.Issue("user")
	if err != nil || len(code) != 4 {
		t.Fatalf("Issue() = %q, %v", code, err)
	}
	if _, err := manager.Issue("user"); !errors.Is(err, ErrCooldown) {
		t.Fatalf("Issue(cooldown) error = %v", err)
	}
	if err := manager.Verify("user", "wrong"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Verify(wrong) error = %v", err)
	}
	if err := manager.Verify("user", "wrong"); !errors.Is(err, ErrTooManyTries) {
		t.Fatalf("Verify(max attempts) error = %v", err)
	}
	if err := manager.Verify("user", code); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Verify after max attempts error = %v", err)
	}

	code, _ = manager.Issue("user2")
	if err := manager.Verify("user2", code); err != nil {
		t.Fatalf("Verify(correct) error = %v", err)
	}
	if _, err := manager.Issue("user3"); err != nil {
		t.Fatalf("Issue(user3) error = %v", err)
	}
	now = now.Add(2 * time.Minute)
	if err := manager.Verify("user3", "0000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Verify(expired) error = %v", err)
	}
	if _, err := manager.Issue(""); err == nil {
		t.Fatal("Issue(empty subject) error = nil")
	}
}
