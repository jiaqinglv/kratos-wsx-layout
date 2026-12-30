package conf

import (
	"errors"
	"fmt"
)

// DatabaseDriver 描述规范化后的数据库驱动信息，由配置校验与 data 层共享，
// 避免两处维护不同的驱动别名表。
type DatabaseDriver struct {
	// Type 是 internal/pkg/database/ent 使用的数据库类型（postgres/mysql/sqlite）。
	Type string
	// DeviceName 是对应的 database/sql 驱动注册名（postgres/mysql/sqlite）。
	DeviceName string
	// Dialect 是 Ent 使用的 SQL 方言名（postgres/mysql/sqlite3）。
	Dialect string
}

// NormalizeDatabaseDriver 将配置中的驱动名称（含别名）规范化为结构化驱动信息。
// 支持 postgres/postgresql、mysql 以及 sqlite/sqlite3。
func NormalizeDatabaseDriver(driver string) (DatabaseDriver, error) {
	switch driver {
	case "":
		return DatabaseDriver{}, errors.New("config: data.database.driver is required")
	case "postgres", "postgresql":
		return DatabaseDriver{Type: "postgres", DeviceName: "postgres", Dialect: "postgres"}, nil
	case "mysql":
		return DatabaseDriver{Type: "mysql", DeviceName: "mysql", Dialect: "mysql"}, nil
	case "sqlite", "sqlite3":
		return DatabaseDriver{Type: "sqlite", DeviceName: "sqlite", Dialect: "sqlite3"}, nil
	default:
		return DatabaseDriver{}, fmt.Errorf("config: unsupported database driver %q", driver)
	}
}

// ValidateDatabaseDriver 校验配置中的数据库驱动名称是否受支持。
func ValidateDatabaseDriver(driver string) error {
	_, err := NormalizeDatabaseDriver(driver)
	return err
}
