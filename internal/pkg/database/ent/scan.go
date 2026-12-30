package entdb

import (
	"strings"

	"kratos-wsx-layout/internal/pkg/database/sqlscan"
)

// columnScanner 适配 sqlscan.ColumnScanner，在扫描前统一清理列名：
// 去除首尾空白并移除列名中 "(" 之后的类型后缀，保持 Ent 既有列名匹配行为。
type columnScanner struct {
	sqlscan.ColumnScanner
}

func (s columnScanner) Columns() ([]string, error) {
	columns, err := s.ColumnScanner.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]string, len(columns))
	for i, col := range columns {
		out[i] = strings.TrimSpace(strings.Split(col, "(")[0])
	}
	return out, nil
}

// scanRowsInto 使用内部共享的 sqlscan 扫描实现，并保持 Ent 对未知列严格报错。
func scanRowsInto(scanner sqlscan.ColumnScanner, dest any) error {
	return sqlscan.ScanColumnScanner(columnScanner{ColumnScanner: scanner}, dest, sqlscan.ScanOptions{StrictColumns: true, DecodeJSON: true})
}
