//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// Todo 表字段长度与索引必须与 internal/data/ent/schema/todo.go、mixin.go
// 保持一致；SQLite 与 PostgreSQL 容器测试共用这一份 DDL 来源。
const (
	todoTitleMaxLen   = 200
	todoContentMaxLen = 4000
)

// todoDDLStatements 返回指定方言的 todos 表 DDL 与索引语句。
func todoDDLStatements(driver string) ([]string, error) {
	var idType, timestampType string
	switch driver {
	case "sqlite", "sqlite3":
		idType, timestampType = "CHAR(36)", "TIMESTAMP"
	case "postgres":
		idType, timestampType = "UUID", "TIMESTAMPTZ"
	default:
		return nil, fmt.Errorf("unsupported todo DDL driver %q", driver)
	}
	return []string{
		fmt.Sprintf(`CREATE TABLE todos (
  id %s NOT NULL PRIMARY KEY,
  created_at %s NOT NULL,
  updated_at %s NOT NULL,
  title VARCHAR(%d) NOT NULL DEFAULT '',
  content VARCHAR(%d) NOT NULL DEFAULT '',
  completed BOOLEAN NOT NULL DEFAULT FALSE,
  status INTEGER NOT NULL DEFAULT 1
)`, idType, timestampType, timestampType, todoTitleMaxLen, todoContentMaxLen),
		`CREATE INDEX todo_status ON todos (status)`,
		`CREATE INDEX todo_updated_at ON todos (updated_at)`,
	}, nil
}

// applyTodoDDL 在给定方言的数据库上执行手工建表与索引语句。
func applyTodoDDL(ctx context.Context, db *sql.DB, driver string) error {
	statements, err := todoDDLStatements(driver)
	if err != nil {
		return err
	}
	for i, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("apply todo DDL statement %d: %w", i, err)
		}
	}
	return nil
}

// createTodoSchema 在测试数据库中创建 todos 表与索引，失败时终止测试。
func createTodoSchema(t *testing.T, db *sql.DB, driver string) {
	t.Helper()
	if err := applyTodoDDL(context.Background(), db, driver); err != nil {
		t.Fatalf("create todos schema: %v", err)
	}
}
