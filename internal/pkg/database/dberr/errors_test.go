package dberr

import (
	"errors"
	"strings"
	"testing"
)

func TestSentinels(t *testing.T) {
	all := map[string]error{
		"ErrNilConfig":              ErrNilConfig,
		"ErrNilDB":                  ErrNilDB,
		"ErrNilContext":             ErrNilContext,
		"ErrNilPage":                ErrNilPage,
		"ErrInvalidPageSize":        ErrInvalidPageSize,
		"ErrInvalidPageCurrent":     ErrInvalidPageCurrent,
		"ErrEmptySQL":               ErrEmptySQL,
		"ErrNilDestination":         ErrNilDestination,
		"ErrUnsupportedDBType":      ErrUnsupportedDBType,
		"ErrInvalidPoolConfig":      ErrInvalidPoolConfig,
		"ErrNilTransactionFunc":     ErrNilTransactionFunc,
		"ErrTransactionUnsupported": ErrTransactionUnsupported,
		"ErrPlaceholderMismatch":    ErrPlaceholderMismatch,
		"ErrParamCountMismatch":     ErrParamCountMismatch,
		"ErrMixedPlaceholders":      ErrMixedPlaceholders,
		"ErrUnsupportedPagination":  ErrUnsupportedPagination,
		"ErrInvalidTimeout":         ErrInvalidTimeout,
		"ErrInvalidCount":           ErrInvalidCount,
		"ErrInvalidCountResult":     ErrInvalidCountResult,
		"ErrEmptyDSN":               ErrEmptyDSN,
		"ErrInvalidDSN":             ErrInvalidDSN,
	}

	for name, err := range all {
		if err == nil {
			t.Errorf("%s is nil", name)
			continue
		}
		if !strings.HasPrefix(err.Error(), "dbpls: ") {
			t.Errorf("%s message %q lacks dbpls prefix", name, err.Error())
		}
		if !errors.Is(err, err) {
			t.Errorf("%s does not match itself with errors.Is", name)
		}
	}
}

func TestSentinelMessages(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want []string
	}{
		{name: "invalid timeout", err: ErrInvalidTimeout, want: []string{"timeout", "invalid"}},
		{name: "invalid pool config", err: ErrInvalidPoolConfig, want: []string{"pool config", "negative", "overflow"}},
		{name: "unsupported pagination", err: ErrUnsupportedPagination, want: []string{"pagination", "lock", "unsupported"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := strings.ToLower(tc.err.Error())
			for _, sub := range tc.want {
				if !strings.Contains(msg, sub) {
					t.Errorf("%s message %q does not contain %q", tc.name, msg, sub)
				}
			}
		})
	}
}

func TestParamCountMismatchAlias(t *testing.T) {
	if ErrParamCountMismatch != ErrPlaceholderMismatch {
		t.Fatal("ErrParamCountMismatch and ErrPlaceholderMismatch should be the same error value")
	}
	if !errors.Is(ErrParamCountMismatch, ErrPlaceholderMismatch) {
		t.Fatal("errors.Is(ErrParamCountMismatch, ErrPlaceholderMismatch) = false, want true")
	}
	if !errors.Is(ErrPlaceholderMismatch, ErrParamCountMismatch) {
		t.Fatal("errors.Is(ErrPlaceholderMismatch, ErrParamCountMismatch) = false, want true")
	}
}
