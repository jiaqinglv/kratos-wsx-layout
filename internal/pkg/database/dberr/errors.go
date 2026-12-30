// Package dberr defines shared sentinel errors for the database wrappers.
//
// Modules should re-export these variables directly (for example
// `var ErrNilConfig = dberr.ErrNilConfig`) so that errors.Is works across
// packages. Driver- or module-specific errors may remain local, while common
// errors should reuse this package.
package dberr

import "errors"

const prefix = "dbpls: "

func newSentinel(msg string) error {
	return errors.New(prefix + msg)
}

var (
	ErrNilConfig              = newSentinel("config is nil")
	ErrNilDB                  = newSentinel("db is nil")
	ErrNilContext             = newSentinel("context is nil")
	ErrNilPage                = newSentinel("page data is nil")
	ErrInvalidPageSize        = newSentinel("page size must be greater than 0")
	ErrInvalidPageCurrent     = newSentinel("page current must be greater than 0")
	ErrEmptySQL               = newSentinel("sql is empty")
	ErrNilDestination         = newSentinel("destination must be a non-nil pointer")
	ErrUnsupportedDBType      = newSentinel("unsupported database type")
	ErrInvalidPoolConfig      = newSentinel("pool config is invalid: values must not be negative or overflow")
	ErrNilTransactionFunc     = newSentinel("transaction function is nil")
	ErrTransactionUnsupported = newSentinel("transaction is not supported by current database")
	ErrPlaceholderMismatch    = newSentinel("sql placeholder count does not match argument count")
	ErrParamCountMismatch     = ErrPlaceholderMismatch
	ErrMixedPlaceholders      = newSentinel("mixed native and ? placeholders")
	ErrUnsupportedPagination  = newSentinel("SQL already contains unsupported pagination or lock clause")
	ErrInvalidTimeout         = newSentinel("timeout is invalid: must not be negative or overflow")
	ErrInvalidCount           = newSentinel("count must not be negative")
	ErrInvalidCountResult     = newSentinel("invalid count result")
	ErrEmptyDSN               = newSentinel("dsn is empty")
	ErrInvalidDSN             = newSentinel("invalid dsn")
)
