package conf

import (
	"strings"
	"testing"
)

func TestNormalizeDatabaseDriver(t *testing.T) {
	cases := []struct {
		driver string
		want   DatabaseDriver
	}{
		{"postgres", DatabaseDriver{Type: "postgres", DeviceName: "postgres", Dialect: "postgres"}},
		{"postgresql", DatabaseDriver{Type: "postgres", DeviceName: "postgres", Dialect: "postgres"}},
		{"mysql", DatabaseDriver{Type: "mysql", DeviceName: "mysql", Dialect: "mysql"}},
		{"sqlite", DatabaseDriver{Type: "sqlite", DeviceName: "sqlite", Dialect: "sqlite3"}},
		{"sqlite3", DatabaseDriver{Type: "sqlite", DeviceName: "sqlite", Dialect: "sqlite3"}},
	}
	for _, tc := range cases {
		got, err := NormalizeDatabaseDriver(tc.driver)
		if err != nil {
			t.Fatalf("NormalizeDatabaseDriver(%q) error = %v", tc.driver, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeDatabaseDriver(%q) = %+v, want %+v", tc.driver, got, tc.want)
		}
	}
	if _, err := NormalizeDatabaseDriver(""); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("NormalizeDatabaseDriver(empty) error = %v", err)
	}
	if _, err := NormalizeDatabaseDriver("oracle"); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("NormalizeDatabaseDriver(oracle) error = %v", err)
	}
	if err := ValidateDatabaseDriver("sqlite3"); err != nil {
		t.Fatalf("ValidateDatabaseDriver(sqlite3) error = %v", err)
	}
	if err := ValidateDatabaseDriver("oracle"); err == nil {
		t.Fatal("ValidateDatabaseDriver(oracle) error = nil")
	}
}
