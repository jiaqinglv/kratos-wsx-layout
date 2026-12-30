package random

import (
	"errors"
	"math"
	"strings"
	"testing"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("random source failed") }

func withFailingReader(t *testing.T) func() {
	t.Helper()
	original := reader
	reader = failingReader{}
	restore := func() { reader = original }
	t.Cleanup(restore)
	return restore
}

func TestStringAndDigits(t *testing.T) {
	value, err := String(32)
	if err != nil {
		t.Fatalf("String() error = %v", err)
	}
	if len(value) != 32 {
		t.Fatalf("String() length = %d, want 32", len(value))
	}
	for _, char := range value {
		if !strings.ContainsRune(CharsetAlphanumeric, char) {
			t.Fatalf("String() produced char %q outside default charset", char)
		}
	}

	digits, err := Digits(10)
	if err != nil {
		t.Fatalf("Digits() error = %v", err)
	}
	if len(digits) != 10 {
		t.Fatalf("Digits() length = %d, want 10", len(digits))
	}
	for _, char := range digits {
		if !strings.ContainsRune(CharsetDigits, char) {
			t.Fatalf("Digits() produced non-digit %q", char)
		}
	}

	custom, err := StringWithCharset(8, "αβγ")
	if err != nil {
		t.Fatalf("StringWithCharset() error = %v", err)
	}
	if len([]rune(custom)) != 8 {
		t.Fatalf("StringWithCharset() rune length = %d, want 8", len([]rune(custom)))
	}
	for _, char := range custom {
		if !strings.ContainsRune("αβγ", char) {
			t.Fatalf("StringWithCharset() produced char %q outside charset", char)
		}
	}

	for _, length := range []int{0, -1} {
		if _, err := String(length); !errors.Is(err, ErrInvalidLength) {
			t.Fatalf("String(%d) error = %v", length, err)
		}
		if _, err := Digits(length); !errors.Is(err, ErrInvalidLength) {
			t.Fatalf("Digits(%d) error = %v", length, err)
		}
	}
	if _, err := StringWithCharset(MaxLength+1, "ab"); !errors.Is(err, ErrLengthTooLarge) {
		t.Fatalf("StringWithCharset(too large) error = %v", err)
	}
	if _, err := StringWithCharset(4, ""); !errors.Is(err, ErrEmptyCharset) {
		t.Fatalf("StringWithCharset(empty charset) error = %v", err)
	}

	withFailingReader(t)
	if _, err := StringWithCharset(4, "ab"); err == nil {
		t.Fatal("StringWithCharset(random error) error = nil")
	}
	if _, err := String(4); err == nil {
		t.Fatal("String(random error) error = nil")
	}
}

func TestBytes(t *testing.T) {
	value, err := Bytes(16)
	if err != nil {
		t.Fatalf("Bytes() error = %v", err)
	}
	if len(value) != 16 {
		t.Fatalf("Bytes() length = %d, want 16", len(value))
	}
	for _, length := range []int{0, -1} {
		if _, err := Bytes(length); !errors.Is(err, ErrInvalidLength) {
			t.Fatalf("Bytes(%d) error = %v", length, err)
		}
	}
	if _, err := Bytes(MaxLength + 1); !errors.Is(err, ErrLengthTooLarge) {
		t.Fatalf("Bytes(too large) error = %v", err)
	}
	withFailingReader(t)
	if _, err := Bytes(16); err == nil {
		t.Fatal("Bytes(random error) error = nil")
	}
}

func TestIntN(t *testing.T) {
	for _, n := range []int64{0, -1} {
		if _, err := IntN(n); !errors.Is(err, ErrInvalidRange) {
			t.Fatalf("IntN(%d) error = %v", n, err)
		}
	}
	value, err := IntN(1)
	if err != nil || value != 0 {
		t.Fatalf("IntN(1) = %d, %v", value, err)
	}
	const upper = 100
	for range 20 {
		value, err := IntN(upper)
		if err != nil || value < 0 || value >= upper {
			t.Fatalf("IntN(%d) = %d, %v", upper, value, err)
		}
	}
	withFailingReader(t)
	if _, err := IntN(10); err == nil {
		t.Fatal("IntN(random error) error = nil")
	}
}

func TestIntRange(t *testing.T) {
	if _, err := IntRange(2, 1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("IntRange(2,1) error = %v", err)
	}
	const min, max = -5, 5
	for range 20 {
		value, err := IntRange(min, max)
		if err != nil || value < min || value > max {
			t.Fatalf("IntRange(%d,%d) = %d, %v", min, max, value, err)
		}
	}
	// Full int64 range is supported through big.Int arithmetic.
	if value, err := IntRange(math.MinInt64, math.MaxInt64); err != nil {
		t.Fatalf("IntRange(full) error = %v", err)
	} else if value < math.MinInt64 || value > math.MaxInt64 {
		t.Fatalf("IntRange(full) = %d", value)
	}
	withFailingReader(t)
	if _, err := IntRange(0, 10); err == nil {
		t.Fatal("IntRange(random error) error = nil")
	}
}

func TestCharsetsAndSingleChar(t *testing.T) {
	charsets := []struct {
		name    string
		charset string
	}{
		{name: "alphanumeric", charset: CharsetAlphanumeric},
		{name: "letters", charset: CharsetLetters},
		{name: "digits", charset: CharsetDigits},
	}
	for _, tc := range charsets {
		seen := make(map[rune]struct{}, len(tc.charset))
		for _, char := range tc.charset {
			seen[char] = struct{}{}
		}
		if len(seen) != len([]rune(tc.charset)) {
			t.Fatalf("%s charset contains duplicate characters", tc.name)
		}
		if len(seen) == 0 {
			t.Fatalf("%s charset is empty", tc.name)
		}
	}
	// A one-character charset is deterministic.
	value, err := StringWithCharset(16, "x")
	if err != nil {
		t.Fatalf("StringWithCharset(single char) error = %v", err)
	}
	if value != "xxxxxxxxxxxxxxxx" {
		t.Fatalf("StringWithCharset(single char) = %q", value)
	}
	// Empty charset is rejected before any random read.
	withFailingReader(t)
	if _, err := StringWithCharset(4, ""); !errors.Is(err, ErrEmptyCharset) {
		t.Fatalf("StringWithCharset(empty charset) = %v", err)
	}
}

func TestIntegerBoundariesAndInclusiveRange(t *testing.T) {
	value, err := IntRange(7, 7)
	if err != nil || value != 7 {
		t.Fatalf("IntRange(7,7) = %d, %v", value, err)
	}
	for range 50 {
		value, err := IntRange(math.MinInt64, math.MinInt64+1)
		if err != nil || value < math.MinInt64 || value > math.MinInt64+1 {
			t.Fatalf("IntRange(min boundary) = %d, %v", value, err)
		}
	}
	for range 50 {
		value, err := IntRange(math.MaxInt64-1, math.MaxInt64)
		if err != nil || value < math.MaxInt64-1 || value > math.MaxInt64 {
			t.Fatalf("IntRange(max boundary) = %d, %v", value, err)
		}
	}
	value, err = IntN(math.MaxInt64)
	if err != nil || value < 0 || value >= math.MaxInt64 {
		t.Fatalf("IntN(MaxInt64) = %d, %v", value, err)
	}
}

func TestBytesBoundaryAndSourceRecovery(t *testing.T) {
	value, err := Bytes(1)
	if err != nil || len(value) != 1 {
		t.Fatalf("Bytes(1) = %v, %v", value, err)
	}
	restore := withFailingReader(t)
	if _, err := Bytes(1); err == nil {
		t.Fatal("Bytes(source failure) error = nil")
	}
	restore()
	// After restore, generation works again.
	restored, err := String(4)
	if err != nil || len(restored) != 4 {
		t.Fatalf("String(after restore) = %q, %v", restored, err)
	}
}
