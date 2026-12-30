package verify

import (
	"errors"
	"testing"
	"time"
)

func TestCooldownPersistsAfterVerificationAndLockout(t *testing.T) {
	now := time.Unix(1000, 0)
	m := New(Options{
		Length:      4,
		TTL:         time.Minute,
		MaxAttempts: 1,
		Cooldown:    time.Minute,
		Now:         func() time.Time { return now },
	})
	code, err := m.Issue("verified")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Verify("verified", code); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if _, err := m.Issue("verified"); !errors.Is(err, ErrCooldown) {
		t.Fatalf("Issue(after verify) error = %v, want ErrCooldown", err)
	}
	if _, err := m.Issue("locked"); err != nil {
		t.Fatal(err)
	}
	if err := m.Verify("locked", "wrong"); !errors.Is(err, ErrTooManyTries) {
		t.Fatalf("Verify(wrong) error = %v", err)
	}
	if _, err := m.Issue("locked"); !errors.Is(err, ErrCooldown) {
		t.Fatalf("Issue(after lockout) error = %v, want ErrCooldown", err)
	}
	now = now.Add(time.Minute)
	if _, err := m.Issue("verified"); err != nil {
		t.Fatalf("Issue(after cooldown) error = %v", err)
	}
}
