//go:build integration

package integration

import (
	"database/sql"
	"testing"
)

func TestTodoDDLMatchesEntSchemaSQLite(t *testing.T) {
	d := newSQLiteData(t)

	rows, err := d.DB().Query(`PRAGMA table_info(todos)`)
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	defer rows.Close()
	type columnInfo struct {
		columnType string
		notNull    int
		defaultVal sql.NullString
		primaryKey int
	}
	columns := make(map[string]columnInfo)
	for rows.Next() {
		var cid int
		var name string
		var info columnInfo
		if err := rows.Scan(&cid, &name, &info.columnType, &info.notNull, &info.defaultVal, &info.primaryKey); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		columns[name] = info
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info: %v", err)
	}

	expected := map[string]string{
		"id":         "CHAR(36)",
		"created_at": "TIMESTAMP",
		"updated_at": "TIMESTAMP",
		"title":      "VARCHAR(200)",
		"content":    "VARCHAR(4000)",
		"completed":  "BOOLEAN",
		"status":     "INTEGER",
	}
	for name, wantType := range expected {
		info, ok := columns[name]
		if !ok {
			t.Fatalf("todos missing column %q: %+v", name, columns)
		}
		if info.columnType != wantType {
			t.Fatalf("todos.%s type = %q, want %q", name, info.columnType, wantType)
		}
		if info.notNull != 1 {
			t.Fatalf("todos.%s notnull = %d, want 1", name, info.notNull)
		}
	}
	if columns["id"].primaryKey != 1 {
		t.Fatalf("todos.id primary key = %d, want 1", columns["id"].primaryKey)
	}
	if got := columns["title"].defaultVal.String; got != "''" {
		t.Fatalf("todos.title default = %q, want empty string", got)
	}
	if got := columns["content"].defaultVal.String; got != "''" {
		t.Fatalf("todos.content default = %q, want empty string", got)
	}
	if got := columns["status"].defaultVal.String; got != "1" {
		t.Fatalf("todos.status default = %q, want 1", got)
	}

	indexRows, err := d.DB().Query(`PRAGMA index_list(todos)`)
	if err != nil {
		t.Fatalf("PRAGMA index_list: %v", err)
	}
	defer indexRows.Close()
	indexes := make(map[string]bool)
	for indexRows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := indexRows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatalf("scan index_list: %v", err)
		}
		indexes[name] = true
	}
	if err := indexRows.Err(); err != nil {
		t.Fatalf("iterate index_list: %v", err)
	}
	for _, tc := range []struct {
		index  string
		column string
	}{
		{index: "todo_status", column: "status"},
		{index: "todo_updated_at", column: "updated_at"},
	} {
		if !indexes[tc.index] {
			t.Fatalf("todos missing index %q: %v", tc.index, indexes)
		}
		cols, err := d.DB().Query(`PRAGMA index_info(` + tc.index + `)`)
		if err != nil {
			t.Fatalf("PRAGMA index_info(%s): %v", tc.index, err)
		}
		var indexedColumn string
		if cols.Next() {
			var seqno, cid int
			if err := cols.Scan(&seqno, &cid, &indexedColumn); err != nil {
				cols.Close()
				t.Fatalf("scan index_info(%s): %v", tc.index, err)
			}
		}
		cols.Close()
		if indexedColumn != tc.column {
			t.Fatalf("index %s column = %q, want %q", tc.index, indexedColumn, tc.column)
		}
	}
}
