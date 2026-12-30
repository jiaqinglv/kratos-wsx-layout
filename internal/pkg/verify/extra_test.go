package verify

import (
	"errors"
	"testing"
	"time"
)

func TestVerifyExtraBranches(t *testing.T) {
	m := New(Options{})
	if m.opts.Length != 6 || m.opts.TTL != 5*time.Minute || m.opts.MaxAttempts != 5 || m.opts.Now == nil {
		t.Fatalf("defaults = %+v", m.opts)
	}
	m.opts.Length = 0
	if _, err := m.Issue("u"); !errors.Is(err, ErrInvalidLength) {
		t.Fatalf("Issue(invalid length) = %v", err)
	}
	if _, err := randomDigits(0); !errors.Is(err, ErrInvalidLength) {
		t.Fatalf("randomDigits(0) = %v", err)
	}
	// attempts already at max
	m2 := New(Options{MaxAttempts: 2})
	code, err := m2.Issue("u")
	if err != nil {
		t.Fatal(err)
	}
	m2.mu.Lock()
	m2.data["u"].attempts = 2
	m2.mu.Unlock()
	if err := m2.Verify("u", code); !errors.Is(err, ErrTooManyTries) {
		t.Fatalf("Verify(max attempts preexisting) = %v", err)
	}
}

func TestVerifyRandomFailure(t *testing.T) {
	orig := digitsGenerator
	digitsGenerator = func(int) (string, error) { return "", errors.New("rand failed") }
	defer func() { digitsGenerator = orig }()
	m := New(Options{})
	if _, err := m.Issue("u"); err == nil {
		t.Fatal("Issue(random error) error = nil")
	}
}
