// Package dbutil 提供 gorm、ent、tdengine、iotdb 等模块封装共用的 SQL 与目标参数校验工具。
package dbutil

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"kratos-wsx-layout/internal/pkg/database/dberr"
)

// 导出错误用于占位符校验，可通过 errors.Is 判断。
// 通用 sentinel 直接复用 internal/dberr 中的同一变量，保证跨包 errors.Is 一致。
var (
	// ErrMixedPlaceholders 表示 SQL 同时混用了原生编号占位符与 ? 占位符。
	ErrMixedPlaceholders = dberr.ErrMixedPlaceholders
	// ErrPlaceholderMismatch 表示 SQL 占位符数量与传入参数数量不一致。
	ErrPlaceholderMismatch = dberr.ErrPlaceholderMismatch
	// ErrParamCountMismatch 是 ErrPlaceholderMismatch 的兼容别名。
	ErrParamCountMismatch = dberr.ErrPlaceholderMismatch
	// ErrUnsupportedPagination 表示 SQL 已包含不支持的分页/锁/选项子句。
	ErrUnsupportedPagination = dberr.ErrUnsupportedPagination
	// ErrEmptySQL 表示 SQL 规范化后为空。
	ErrEmptySQL = dberr.ErrEmptySQL
	// ErrAmbiguousJSONBOperator 表示 PostgreSQL 查询中 ? 可能是 JSONB 操作符，
	// 无法在严格模式下可靠区分占位符与操作符。
	ErrAmbiguousJSONBOperator = errors.New("dbutil: ambiguous PostgreSQL JSONB ? operator")
)

// ValidDestination 判断查询目标是否为非 nil 指针。
func ValidDestination(dest any) bool {
	if dest == nil {
		return false
	}
	rv := reflect.ValueOf(dest)
	return rv.Kind() == reflect.Ptr && !rv.IsNil()
}

// NormalizeSQL 去除 SQL 首尾空白、末尾注释以及末尾的一个或多个分号。
// 等价于 NormalizeSQLWithDialect(sqlStr, "")：无方言时只识别通用语法，
// 不启用 MySQL # 注释与反斜杠转义、PostgreSQL 嵌套块注释与 E” 转义等方言特性，
// 以保持历史兼容；需要方言相关词法时请使用 NormalizeSQLWithDialect。
func NormalizeSQL(sqlStr string) string {
	return NormalizeSQLWithDialect(sqlStr, "")
}

// NormalizeSQLWithDialect 按方言规范化 SQL，去除首尾空白、末尾注释和末尾分号。
func NormalizeSQLWithDialect(sqlStr, dialectName string) string {
	s := stripTrailingComments(strings.TrimSpace(sqlStr), dialectName)
	for strings.HasSuffix(s, ";") {
		s = stripTrailingComments(strings.TrimSpace(strings.TrimSuffix(s, ";")), dialectName)
	}
	return s
}

// stripTrailingComments 去除 SQL 末尾空白与注释，保留中间注释。
func stripTrailingComments(query, dialectName string) string {
	last := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == '\'' || c == '"' || c == '`':
			i = scanQuoted(query, i, c, dialectName)
			last = i
		case c == '[' && supportsBracketIdent(dialectName):
			i = scanBracket(query, i)
			last = i
		case c == '$' && isPostgresDialect(dialectName):
			if j := scanDollarQuoted(query, i); j > i {
				i = j
				last = j
			} else {
				i++
				last = i
			}
		case isLineCommentStart(query, i, dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				i = len(query)
			} else {
				i += j + 1
			}
		case c == '#' && isMySQLDialect(dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				i = len(query)
			} else {
				i += j + 1
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = scanBlockComment(query, i, dialectName)
		default:
			i++
			last = i
		}
	}
	return strings.TrimSpace(query[:last])
}

// PlaceholderMode 控制占位符改写时对 PostgreSQL JSONB ? 操作符的处理策略。
type PlaceholderMode int

const (
	// PlaceholderModeDefault 将 ?|、?& 以及后跟字符串字面量的裸 ? 视为 JSONB 操作符并原样保留，
	// 其余顶层 ? 改写为占位符。裸 ? 操作符后跟非字面量（如列名）时仍无法可靠区分，
	// 这种查询建议避免与占位符混用或使用显式类型转换。
	PlaceholderModeDefault PlaceholderMode = iota
	// PlaceholderModeStrict 在 PostgreSQL 查询中检测到 ?|、?& 或后跟字符串字面量的裸 ? 时，
	// 返回包装 ErrAmbiguousJSONBOperator 的错误，而不是猜测改写策略。
	PlaceholderModeStrict
)

type placeholderInfo struct {
	question      int
	nativeMax     int
	jsonbOperator bool
}

// RewritePlaceholders 将 SQL 中字符串、标识符、注释之外的 ? 占位符改写为目标方言格式。
// style 为 "postgres" 时改写为 $1、$2...，为 "sqlserver" 时改写为 @p1、@p2...；
// 其他 style 原样返回。若 SQL 已包含原生编号占位符（$N 或 @pN），新编号会从已有最大编号之后续接。
// PostgreSQL 的 ?|、?& 以及后跟字符串字面量的裸 ? 按 JSONB 操作符保护，不改写。
func RewritePlaceholders(query, style string) string {
	rewritten, _ := RewritePlaceholdersWithMode(query, style, PlaceholderModeDefault)
	return rewritten
}

// RewritePlaceholdersWithMode 按指定模式改写占位符。
// 遇到需要返回错误的情况时，返回原始 query 与错误。
func RewritePlaceholdersWithMode(query, style string, mode PlaceholderMode) (string, error) {
	if style != "postgres" && style != "sqlserver" {
		return query, nil
	}
	info := analyzePlaceholders(query, style)
	if mode == PlaceholderModeStrict && isPostgresDialect(style) && info.jsonbOperator {
		return query, fmt.Errorf("%w: SQL contains a PostgreSQL JSONB ? operator alongside placeholder rewriting", ErrAmbiguousJSONBOperator)
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	n := info.nativeMax + 1
	for i := 0; i < len(query); {
		switch c := query[i]; {
		case c == '\'' || c == '"' || c == '`':
			j := scanQuoted(query, i, c, style)
			b.WriteString(query[i:j])
			i = j
		case c == '[' && style == "sqlserver":
			j := scanBracket(query, i)
			b.WriteString(query[i:j])
			i = j
		case c == '$' && style == "postgres":
			if j := scanDollarQuoted(query, i); j > i {
				b.WriteString(query[i:j])
				i = j
				continue
			}
			b.WriteByte(c)
			i++
		case isLineCommentStart(query, i, style):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				b.WriteString(query[i:])
				i = len(query)
			} else {
				b.WriteString(query[i : i+j+1])
				i += j + 1
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			j := scanBlockComment(query, i, style)
			b.WriteString(query[i:j])
			i = j
		case c == '?':
			if isPostgresDialect(style) && isPostgresJSONBQuestion(query, i) {
				b.WriteByte('?')
				i++
				continue
			}
			if style == "postgres" {
				b.WriteString(fmt.Sprintf("$%d", n))
			} else {
				b.WriteString(fmt.Sprintf("@p%d", n))
			}
			n++
			if i+1 < len(query) && isIdentByte(query[i+1]) {
				b.WriteByte(' ')
			}
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), nil
}

func scanQuoted(query string, start int, quote byte, dialectName string) int {
	allowBackslash := false
	lowerDialect := strings.ToLower(dialectName)
	if isMySQLDialect(dialectName) || strings.HasPrefix(lowerDialect, "clickhouse") {
		allowBackslash = true
	} else if quote == '\'' && isTDengineOrIoTDBDialect(dialectName) {
		allowBackslash = true
	} else if isPostgresDialect(dialectName) && quote == '\'' && start > 0 {
		if prev := query[start-1]; (prev == 'E' || prev == 'e') && (start == 1 || !isIdentByte(query[start-2])) {
			allowBackslash = true
		}
	}
	i := start + 1
	for i < len(query) {
		if allowBackslash && query[i] == '\\' && i+1 < len(query) {
			i += 2
			continue
		}
		if query[i] == quote {
			if i+1 < len(query) && query[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(query)
}

// scanDollarQuoted 识别 PostgreSQL 的 $tag$...$tag$ 字符串，未识别返回 start。
func scanDollarQuoted(query string, start int) int {
	i := start + 1
	for i < len(query) && isIdentByte(query[i]) {
		i++
	}
	if i >= len(query) || query[i] != '$' {
		return start
	}
	tag := query[start : i+1]
	end := strings.Index(query[i+1:], tag)
	if end < 0 {
		return len(query)
	}
	return i + 1 + end + len(tag)
}

// scanBracket 识别 SQL Server 方括号标识符，支持 ]] 转义。
func scanBracket(query string, start int) int {
	i := start + 1
	for i < len(query) {
		if query[i] == ']' {
			if i+1 < len(query) && query[i+1] == ']' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(query)
}

func isLineCommentStart(query string, i int, dialectName string) bool {
	if i+1 >= len(query) || query[i] != '-' || query[i+1] != '-' {
		return false
	}
	if !isMySQLDialect(dialectName) {
		return true
	}
	if i+2 >= len(query) {
		return true
	}
	c := query[i+2]
	return c <= ' ' || c == 0x7f
}

func scanBlockComment(query string, start int, dialectName string) int {
	end, _ := scanBlockCommentClosed(query, start, dialectName)
	return end
}

// scanBlockCommentClosed 返回块注释结束位置以及注释是否真正闭合。
// 嵌套方言下，深度未回到 0 的注释即使文本以 */ 结尾也视为未闭合。
func scanBlockCommentClosed(query string, start int, dialectName string) (int, bool) {
	nested := isPostgresDialect(dialectName) || isSQLServerDialect(dialectName)
	depth := 1
	i := start + 2
	for i < len(query) {
		if nested && i+1 < len(query) && query[i] == '/' && query[i+1] == '*' {
			depth++
			i += 2
			continue
		}
		if i+1 < len(query) && query[i] == '*' && query[i+1] == '/' {
			depth--
			i += 2
			if depth == 0 {
				return i, true
			}
			continue
		}
		i++
	}
	return len(query), false
}

func skipSpaceAndComments(query string, i int, dialectName string) int {
	for i < len(query) {
		c := query[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case isLineCommentStart(query, i, dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return len(query)
			}
			i += j + 1
		case c == '#' && isMySQLDialect(dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return len(query)
			}
			i += j + 1
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = scanBlockComment(query, i, dialectName)
		default:
			return i
		}
	}
	return i
}

// CountPlaceholders 统计 SQL 中字符串、标识符、注释之外的占位符逻辑数量。
// 除 ? 外还识别当前方言的原生编号占位符：PostgreSQL 的 $N 与 SQL Server 的 @pN，
// 编号占位符按最大编号计数（重复引用同一编号只计一次），与 ? 混用时返回两者之和。
// PostgreSQL 的 ?|、?& 与后跟字符串字面量的裸 ? 视为 JSONB 操作符，不计入占位符。
func CountPlaceholders(query, dialectName string) int {
	info := analyzePlaceholders(query, dialectName)
	return info.question + info.nativeMax
}

// ValidatePlaceholders 校验 SQL 占位符与原参数数量是否一致。
// 支持 PostgreSQL $N、SQL Server @pN 与 ? 占位符；混用原生占位符与 ? 返回 ErrMixedPlaceholders，
// 数量不一致返回 ErrParamCountMismatch，错误均支持 errors.Is 判断。
func ValidatePlaceholders(sqlStr, dialectName string, argc int) error {
	info := analyzePlaceholders(sqlStr, dialectName)
	if info.question > 0 && info.nativeMax > 0 {
		return fmt.Errorf("%w: %w: found %d native index and %d ? placeholders", ErrMixedPlaceholders, ErrPlaceholderMismatch, info.nativeMax, info.question)
	}
	count := info.question + info.nativeMax
	if count != argc {
		return fmt.Errorf("%w: SQL has %d placeholders, got %d args", ErrParamCountMismatch, count, argc)
	}
	return nil
}

func analyzePlaceholders(query, dialectName string) placeholderInfo {
	var info placeholderInfo
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = scanQuoted(query, i, c, dialectName)
		case c == '[' && supportsBracketIdent(dialectName):
			i = scanBracket(query, i)
		case c == '$' && isPostgresDialect(dialectName):
			if j := scanDollarQuoted(query, i); j > i {
				i = j
				continue
			}
			if next, n := scanNativePlaceholder(query, i, dialectName); next > i {
				if n > info.nativeMax {
					info.nativeMax = n
				}
				i = next
				continue
			}
			i++
		case c == '@' && isSQLServerDialect(dialectName):
			if next, n := scanNativePlaceholder(query, i, dialectName); next > i {
				if n > info.nativeMax {
					info.nativeMax = n
				}
				i = next
				continue
			}
			i++
		case isLineCommentStart(query, i, dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return info
			}
			i += j + 1
		case c == '#' && isMySQLDialect(dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return info
			}
			i += j + 1
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = scanBlockComment(query, i, dialectName)
		case c == '\\' && isTDengineOrIoTDBDialect(dialectName) && i+1 < len(query) && query[i+1] == '?':
			i += 2
		case c == '?':
			if isPostgresDialect(dialectName) && isPostgresJSONBQuestion(query, i) {
				info.jsonbOperator = true
				i++
				continue
			}
			info.question++
			i++
		default:
			i++
		}
	}
	return info
}

// scanNativePlaceholder 识别当前位置的 $N 或 @pN 原生编号占位符。
// 未识别时返回 (start, 0)。
func scanNativePlaceholder(query string, start int, dialectName string) (int, int) {
	if start > 0 && (isIdentByte(query[start-1]) || query[start-1] == '$' || query[start-1] == '@') {
		return start, 0
	}
	if isPostgresDialect(dialectName) && query[start] == '$' {
		j := start + 1
		for j < len(query) && query[j] >= '0' && query[j] <= '9' {
			j++
		}
		if j == start+1 {
			return start, 0
		}
		if j < len(query) && isIdentByte(query[j]) {
			return start, 0
		}
		n := parseDigits(query, start+1, j)
		if n == 0 {
			return start, 0
		}
		return j, n
	}
	if isSQLServerDialect(dialectName) && query[start] == '@' && start+2 < len(query) &&
		(query[start+1] == 'p' || query[start+1] == 'P') && query[start+2] >= '0' && query[start+2] <= '9' {
		j := start + 3
		for j < len(query) && query[j] >= '0' && query[j] <= '9' {
			j++
		}
		if j < len(query) && isIdentByte(query[j]) {
			return start, 0
		}
		n := parseDigits(query, start+2, j)
		if n == 0 {
			return start, 0
		}
		return j, n
	}
	return start, 0
}

func parseDigits(query string, start, end int) int {
	const maxInt = int(^uint(0) >> 1)
	n := 0
	for i := start; i < end; i++ {
		d := int(query[i] - '0')
		if n > (maxInt-d)/10 {
			return 0
		}
		n = n*10 + d
	}
	if n == maxInt {
		return 0
	}
	return n
}

// isPostgresJSONBQuestion 判断 PostgreSQL 中当前位置的 ? 是否应视为 JSONB 操作符：
// ?|、?&，后跟空白/注释后字符串字面量（含 E'...'、U&'...' 与 dollar-quoted 字符串）的裸 ?，
// 或位于表达式操作数之后且后接非字面量的裸 ?（如列名、函数调用、括号表达式或注释后的操作数）。
// 仅当 ?| 后不是 | 时才视为 ?| 操作符，仅当 ?& 后不是 & 时才视为 ?& 操作符，
// 避免把 ?||、?&& 这类占位符与运算符相邻的写法误判为 JSONB 操作符。
func isPostgresJSONBQuestion(query string, i int) bool {
	if i+1 < len(query) && query[i+1] == '|' {
		return i+2 >= len(query) || query[i+2] != '|'
	}
	if i+1 < len(query) && query[i+1] == '&' {
		return i+2 >= len(query) || query[i+2] != '&'
	}
	j := skipSpaceAndComments(query, i+1, "postgres")
	if isPostgresStringLiteralStart(query, j) {
		return true
	}
	if j >= len(query) {
		return false
	}
	next := query[j]
	if !isIdentStartByte(next) && next != '(' && next != '$' && next != '@' && next != '"' {
		return false
	}
	return postgresPreviousTokenEndsOperand(query, i)
}

func isIdentStartByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func postgresPreviousTokenEndsOperand(query string, i int) bool {
	j := i - 1
	for j >= 0 {
		c := query[j]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			j--
			continue
		}
		break
	}
	if j < 0 {
		return false
	}
	c := query[j]
	if isIdentByte(c) {
		start := j
		for start > 0 && isIdentByte(query[start-1]) {
			start--
		}
		return !postgresNonOperandPrevWords[strings.ToUpper(query[start:j+1])]
	}
	return c == ')' || c == ']' || c == '\'' || c == '"' || c == '`'
}

var postgresNonOperandPrevWords = map[string]bool{
	"SELECT": true, "DISTINCT": true, "ALL": true, "FROM": true, "WHERE": true,
	"AND": true, "OR": true, "NOT": true, "IN": true, "LIKE": true, "ILIKE": true,
	"BETWEEN": true, "IS": true, "CASE": true, "WHEN": true, "THEN": true,
	"ELSE": true, "ON": true, "USING": true, "AS": true, "BY": true,
	"GROUP": true, "ORDER": true, "HAVING": true, "LIMIT": true, "OFFSET": true,
	"FETCH": true, "TOP": true, "SET": true, "VALUES": true, "INTO": true,
	"UPDATE": true, "DELETE": true, "INSERT": true, "RETURNING": true,
	"JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true, "FULL": true,
	"CROSS": true, "OUTER": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
	"WITH": true, "RECURSIVE": true, "FOR": true, "LOCK": true, "OPTION": true,
	"SLIMIT": true, "SOFFSET": true,
}

func isPostgresStringLiteralStart(query string, j int) bool {
	if j >= len(query) {
		return false
	}
	switch query[j] {
	case '\'':
		return true
	case '$':
		return scanDollarQuoted(query, j) > j
	case 'E', 'e', 'B', 'b', 'X', 'x', 'N', 'n':
		return j+1 < len(query) && query[j+1] == '\''
	case 'U', 'u':
		return j+2 < len(query) && query[j+1] == '&' && query[j+2] == '\''
	}
	return false
}

// splitLeadingWith 拆分 SQL Server 前导 CTE 与主查询。
// 支持前导空白/注释以及可选的 SQL Server 前导分号（;WITH ...）。
func splitLeadingWith(query, dialectName string) (string, string, bool) {
	i := skipSpaceAndComments(query, 0, dialectName)
	if i < len(query) && query[i] == ';' {
		i++
		i = skipSpaceAndComments(query, i, dialectName)
	}
	if i+4 > len(query) || !strings.EqualFold(query[i:i+4], "WITH") {
		return "", "", false
	}
	if i+4 < len(query) && isIdentByte(query[i+4]) {
		return "", "", false
	}
	depth := 0
	for i += 4; i < len(query); {
		c := query[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = scanQuoted(query, i, c, dialectName)
		case c == '[' && supportsBracketIdent(dialectName):
			i = scanBracket(query, i)
		case isLineCommentStart(query, i, dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return "", "", false
			}
			i += j + 1
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = scanBlockComment(query, i, dialectName)
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case depth == 0 && isIdentByte(c):
			start := i
			for i < len(query) && isIdentByte(query[i]) {
				i++
			}
			if strings.EqualFold(query[start:i], "SELECT") {
				return strings.TrimSpace(query[:start]), strings.TrimSpace(query[start:]), true
			}
		default:
			i++
		}
	}
	return "", "", false
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isMySQLDialect(dialectName string) bool {
	return strings.HasPrefix(strings.ToLower(dialectName), "mysql")
}

func isPostgresDialect(dialectName string) bool {
	return strings.HasPrefix(strings.ToLower(dialectName), "postgres")
}

func isSQLServerDialect(dialectName string) bool {
	switch strings.ToLower(dialectName) {
	case "sqlserver", "mssql", "mssqlserver":
		return true
	default:
		return false
	}
}

func supportsBracketIdent(dialectName string) bool {
	lower := strings.ToLower(dialectName)
	return isSQLServerDialect(lower) || strings.HasPrefix(lower, "sqlite")
}

func isTDengineOrIoTDBDialect(dialectName string) bool {
	switch strings.ToLower(dialectName) {
	case "tdengine", "iotdb":
		return true
	default:
		return false
	}
}

// StripTopLevelOrderBy 按方言移除 SQL 顶层的 ORDER BY 子句及其后的内容，便于包装 COUNT 查询。
func StripTopLevelOrderBy(query, dialectName string) string {
	pos := topLevelOrderByPos(query, dialectName)
	if pos < 0 {
		return strings.TrimSpace(query)
	}
	return strings.TrimSpace(query[:pos])
}

// HasTopLevelOrderBy 按方言判断 SQL 是否包含顶层 ORDER BY 子句。
func HasTopLevelOrderBy(query, dialectName string) bool {
	return topLevelOrderByPos(query, dialectName) >= 0
}

func topLevelOrderByPos(query, dialectName string) int {
	return topLevelKeywordPos(query, "ORDER BY", dialectName)
}

// HasTopLevelKeyword 按方言判断 SQL 顶层（跳过字符串、标识符、注释与括号）是否出现指定关键字。
// keyword 不区分大小写，可包含多个以空白分隔的词（如 "ORDER BY"、"PARTITION BY"）。
func HasTopLevelKeyword(sqlStr, keyword, dialect string) bool {
	return topLevelKeywordPos(sqlStr, keyword, dialect) >= 0
}

var paginationKeywords = []string{"LIMIT", "OFFSET", "FETCH", "TOP", "SLIMIT", "SOFFSET"}

type clauseHit struct {
	clause string
	pos    int
}

// HasPaginationClause 按方言检测 SQL 顶层是否已有分页、锁或选项子句。
//
// 分页子句包括 LIMIT/OFFSET/FETCH/TOP/SLIMIT/SOFFSET；锁/选项子句包括
// FOR UPDATE、FOR SHARE、LOCK IN SHARE MODE、OPTION 等。返回命中的大写
// 子句名与 true；未命中返回 "", false。检测会跳过字符串、标识符、注释与
// 括号中的内容，并按方言和语法上下文排除普通标识符/别名/表达式，供各 SQL
// 模块统一拒绝重复分页或锁定查询。
func HasPaginationClause(sqlStr, dialect string) (string, bool) {
	bestPos := -1
	bestClause := ""
	for _, keyword := range paginationKeywords {
		pos := topLevelKeywordPos(sqlStr, keyword, dialect)
		if pos >= 0 && (bestPos < 0 || pos < bestPos) {
			bestPos = pos
			bestClause = keyword
		}
	}
	for _, hit := range topLevelLockClausePositions(sqlStr, dialect) {
		if bestPos < 0 || hit.pos < bestPos {
			bestPos = hit.pos
			bestClause = hit.clause
		}
	}
	if bestPos < 0 {
		return "", false
	}
	return bestClause, true
}

func topLevelKeywordPos(query, keyword, dialectName string) int {
	parts := strings.Fields(keyword)
	if len(parts) == 0 {
		return -1
	}
	upperKeyword := strings.ToUpper(strings.Join(parts, " "))
	depth := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = scanQuoted(query, i, c, dialectName)
		case c == '[' && supportsBracketIdent(dialectName):
			i = scanBracket(query, i)
		case c == '#' && isMySQLDialect(dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return -1
			}
			i += j + 1
		case c == '$' && isPostgresDialect(dialectName):
			if j := scanDollarQuoted(query, i); j > i {
				i = j
			} else {
				i++
			}
		case isLineCommentStart(query, i, dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				return -1
			}
			i += j + 1
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			j, closed := scanBlockCommentClosed(query, i, dialectName)
			if !closed {
				return -1
			}
			i = j
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case depth == 0 && isIdentByte(c):
			start := i
			for i < len(query) && isIdentByte(query[i]) {
				i++
			}
			if !strings.EqualFold(query[start:i], parts[0]) {
				continue
			}
			if len(parts) == 1 {
				if isContextualPaginationKeyword(upperKeyword) && !isValidPaginationClauseAt(query, start, upperKeyword, dialectName) {
					continue
				}
				return start
			}
			pos := i
			matched := true
			for _, part := range parts[1:] {
				j := skipSpaceAndComments(query, pos, dialectName)
				if j >= len(query) || !isIdentByte(query[j]) {
					matched = false
					break
				}
				k := j
				for k < len(query) && isIdentByte(query[k]) {
					k++
				}
				if !strings.EqualFold(query[j:k], part) {
					matched = false
					break
				}
				pos = k
			}
			if matched {
				return start
			}
		default:
			i++
		}
	}
	return -1
}

func isContextualPaginationKeyword(keyword string) bool {
	switch keyword {
	case "LIMIT", "OFFSET", "FETCH", "TOP", "SLIMIT", "SOFFSET":
		return true
	default:
		return false
	}
}

type topLevelTokenKind int

const (
	tokWord topLevelTokenKind = iota
	tokPunct
	tokValue
)

type topLevelToken struct {
	kind topLevelTokenKind
	text string
	pos  int
}

// tokenizeTopLevel 将顶层（括号外）SQL 拆分为词、标点与字面量/引用标识符 token，
// 跳过空白、字符串、注释与括号内内容，供分页/锁子句的语法上下文判断使用。
func tokenizeTopLevel(query, dialectName string) []topLevelToken {
	tokens := make([]topLevelToken, 0, 16)
	depth := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == '\'' || c == '"' || c == '`':
			j := scanQuoted(query, i, c, dialectName)
			if depth == 0 {
				tokens = append(tokens, topLevelToken{kind: tokValue, pos: i})
			}
			i = j
		case c == '[' && supportsBracketIdent(dialectName):
			j := scanBracket(query, i)
			if depth == 0 {
				tokens = append(tokens, topLevelToken{kind: tokValue, pos: i})
			}
			i = j
		case c == '$' && isPostgresDialect(dialectName):
			if j := scanDollarQuoted(query, i); j > i {
				if depth == 0 {
					tokens = append(tokens, topLevelToken{kind: tokValue, pos: i})
				}
				i = j
			} else {
				if depth == 0 {
					tokens = append(tokens, topLevelToken{kind: tokPunct, text: "$", pos: i})
				}
				i++
			}
		case isLineCommentStart(query, i, dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				i = len(query)
			} else {
				i += j + 1
			}
		case c == '#' && isMySQLDialect(dialectName):
			j := strings.IndexByte(query[i:], '\n')
			if j < 0 {
				i = len(query)
			} else {
				i += j + 1
			}
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			i = scanBlockComment(query, i, dialectName)
		case c == '(':
			if depth == 0 {
				tokens = append(tokens, topLevelToken{kind: tokPunct, text: "(", pos: i})
			}
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
				if depth == 0 {
					tokens = append(tokens, topLevelToken{kind: tokPunct, text: ")", pos: i})
				}
			} else {
				tokens = append(tokens, topLevelToken{kind: tokPunct, text: ")", pos: i})
			}
			i++
		case depth == 0 && isIdentByte(c):
			start := i
			for i < len(query) && isIdentByte(query[i]) {
				i++
			}
			tokens = append(tokens, topLevelToken{kind: tokWord, text: query[start:i], pos: start})
		case depth == 0:
			tokens = append(tokens, topLevelToken{kind: tokPunct, text: query[i : i+1], pos: i})
			i++
		default:
			i++
		}
	}
	return tokens
}

func isValidPaginationClauseAt(query string, start int, keyword, dialectName string) bool {
	tokens := tokenizeTopLevel(query, dialectName)
	idx := -1
	for j := range tokens {
		if tokens[j].kind == tokWord && tokens[j].pos == start {
			idx = j
			break
		}
	}
	if idx < 0 {
		return false
	}
	switch keyword {
	case "TOP":
		return isValidTopClause(tokens, idx, dialectName)
	case "FETCH":
		return isValidFetchClause(tokens, idx)
	default:
		return isValidTailClause(tokens, idx)
	}
}

func hasAdjacentDot(tokens []topLevelToken, idx int) bool {
	if idx > 0 && tokens[idx-1].kind == tokPunct && tokens[idx-1].text == "." {
		return true
	}
	return idx+1 < len(tokens) && tokens[idx+1].kind == tokPunct && tokens[idx+1].text == "."
}

func tokenWordIs(tok topLevelToken, word string) bool {
	return tok.kind == tokWord && strings.EqualFold(tok.text, word)
}

var invalidClausePrevWords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "GROUP": true, "HAVING": true,
	"ORDER": true, "BY": true, "JOIN": true, "INNER": true, "LEFT": true,
	"RIGHT": true, "FULL": true, "CROSS": true, "OUTER": true, "ON": true,
	"USING": true, "AS": true, "AND": true, "OR": true, "NOT": true,
	"IS": true, "IN": true, "LIKE": true, "ILIKE": true, "BETWEEN": true,
	"CASE": true, "WHEN": true, "THEN": true, "ELSE": true,
	"UNION": true, "INTERSECT": true, "EXCEPT": true, "ALL": true,
	"DISTINCT": true, "WITH": true, "RECURSIVE": true, "VALUES": true,
	"SET": true, "INTO": true, "UPDATE": true, "DELETE": true, "INSERT": true,
	"RETURNING": true, "WINDOW": true, "OVER": true, "PARTITION": true,
	"LIMIT": true, "OFFSET": true, "FETCH": true, "TOP": true,
	"SLIMIT": true, "SOFFSET": true, "FOR": true, "LOCK": true, "OPTION": true,
}

func validTailClausePrev(tokens []topLevelToken, idx int) bool {
	if idx == 0 {
		return false
	}
	prev := tokens[idx-1]
	if prev.kind == tokWord {
		return !invalidClausePrevWords[strings.ToUpper(prev.text)]
	}
	if prev.kind == tokPunct {
		return prev.text == ")" || prev.text == "?"
	}
	return prev.kind == tokValue
}

var invalidClauseNextWords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "GROUP": true, "HAVING": true,
	"ORDER": true, "BY": true, "JOIN": true, "ON": true, "USING": true,
	"AS": true, "AND": true, "OR": true, "NOT": true, "IS": true, "IN": true,
	"LIKE": true, "BETWEEN": true, "WHEN": true, "THEN": true, "ELSE": true,
	"END": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
	"LIMIT": true, "OFFSET": true, "FETCH": true, "TOP": true,
	"SLIMIT": true, "SOFFSET": true, "FOR": true, "LOCK": true, "OPTION": true,
	"SET": true, "VALUES": true, "INTO": true, "RETURNING": true, "WINDOW": true,
}

func validPaginationArgNext(tokens []topLevelToken, idx int) bool {
	if idx+1 >= len(tokens) {
		return false
	}
	next := tokens[idx+1]
	if next.kind == tokPunct {
		switch next.text {
		case "?", "$", "@", ":", "-", "+":
			return true
		default:
			return false
		}
	}
	if next.kind != tokWord {
		return false
	}
	return !invalidClauseNextWords[strings.ToUpper(next.text)]
}

func isSetOperatorWord(word string) bool {
	return strings.EqualFold(word, "UNION") ||
		strings.EqualFold(word, "INTERSECT") ||
		strings.EqualFold(word, "EXCEPT")
}

// isSelectProjectionPosition 判断 token 是否位于当前 SELECT 的投影列区域
// （排除 SELECT limit、SELECT id AS limit、CTE 名等普通标识符场景）。
func isSelectProjectionPosition(tokens []topLevelToken, idx int) bool {
	segStart := 0
	for j := idx - 1; j >= 0; j-- {
		if tokens[j].kind == tokWord && isSetOperatorWord(tokens[j].text) {
			segStart = j + 1
			break
		}
	}
	selectIdx := -1
	for j := segStart; j < idx; j++ {
		if tokenWordIs(tokens[j], "SELECT") {
			selectIdx = j
			break
		}
	}
	if selectIdx < 0 {
		return true
	}
	for j := selectIdx + 1; j < idx; j++ {
		if tokenWordIs(tokens[j], "FROM") {
			return false
		}
	}
	for j := idx + 1; j < len(tokens); j++ {
		if tokens[j].kind == tokWord && isSetOperatorWord(tokens[j].text) {
			return false
		}
		if tokenWordIs(tokens[j], "FROM") {
			return true
		}
	}
	return false
}

func isValidTailClause(tokens []topLevelToken, idx int) bool {
	if hasAdjacentDot(tokens, idx) {
		return false
	}
	if isSelectProjectionPosition(tokens, idx) {
		return false
	}
	if !validTailClausePrev(tokens, idx) {
		return false
	}
	return validPaginationArgNext(tokens, idx)
}

func isValidTopClause(tokens []topLevelToken, idx int, dialectName string) bool {
	if !isSQLServerDialect(dialectName) {
		return false
	}
	if hasAdjacentDot(tokens, idx) {
		return false
	}
	if idx == 0 {
		return false
	}
	prev := tokens[idx-1]
	if prev.kind != tokWord {
		return false
	}
	switch strings.ToUpper(prev.text) {
	case "SELECT":
	case "DISTINCT":
		if idx < 2 || !tokenWordIs(tokens[idx-2], "SELECT") {
			return false
		}
	default:
		return false
	}
	if idx+1 >= len(tokens) {
		return false
	}
	next := tokens[idx+1]
	if next.kind == tokWord {
		return next.text != "" && next.text[0] >= '0' && next.text[0] <= '9'
	}
	if next.kind != tokPunct {
		return false
	}
	switch next.text {
	case "(", "?", "$", "@", ":":
		return true
	default:
		return false
	}
}

func isValidFetchClause(tokens []topLevelToken, idx int) bool {
	if hasAdjacentDot(tokens, idx) {
		return false
	}
	if isSelectProjectionPosition(tokens, idx) {
		return false
	}
	if !validTailClausePrev(tokens, idx) {
		return false
	}
	if idx+1 >= len(tokens) || tokens[idx+1].kind != tokWord {
		return false
	}
	return tokenWordIs(tokens[idx+1], "FIRST") || tokenWordIs(tokens[idx+1], "NEXT")
}

func topLevelLockClausePositions(query, dialectName string) []clauseHit {
	tokens := tokenizeTopLevel(query, dialectName)
	var hits []clauseHit
	for i := range tokens {
		tok := tokens[i]
		if tok.kind != tokWord {
			continue
		}
		switch strings.ToUpper(tok.text) {
		case "FOR":
			clause, ok := matchForLockClause(tokens, i)
			if ok && !hasAdjacentDot(tokens, i) && validTailClausePrev(tokens, i) {
				hits = append(hits, clauseHit{clause: clause, pos: tok.pos})
			}
		case "LOCK":
			if matchLockClause(tokens, i) && !hasAdjacentDot(tokens, i) && validTailClausePrev(tokens, i) {
				hits = append(hits, clauseHit{clause: "LOCK IN SHARE MODE", pos: tok.pos})
			}
		case "OPTION":
			if matchOptionClause(tokens, i) && !hasAdjacentDot(tokens, i) && validTailClausePrev(tokens, i) {
				hits = append(hits, clauseHit{clause: "OPTION", pos: tok.pos})
			}
		}
	}
	return hits
}

func matchForLockClause(tokens []topLevelToken, i int) (string, bool) {
	if i+1 >= len(tokens) || tokens[i+1].kind != tokWord {
		return "", false
	}
	switch strings.ToUpper(tokens[i+1].text) {
	case "UPDATE":
		return "FOR UPDATE", true
	case "SHARE":
		return "FOR SHARE", true
	case "NO":
		if i+3 < len(tokens) && tokenWordIs(tokens[i+2], "KEY") && tokenWordIs(tokens[i+3], "UPDATE") {
			return "FOR NO KEY UPDATE", true
		}
	case "KEY":
		if i+2 < len(tokens) && tokenWordIs(tokens[i+2], "SHARE") {
			return "FOR KEY SHARE", true
		}
	}
	return "", false
}

func matchLockClause(tokens []topLevelToken, i int) bool {
	return i+3 < len(tokens) &&
		tokenWordIs(tokens[i+1], "IN") &&
		tokenWordIs(tokens[i+2], "SHARE") &&
		tokenWordIs(tokens[i+3], "MODE")
}

func matchOptionClause(tokens []topLevelToken, i int) bool {
	return i+1 < len(tokens) && tokens[i+1].kind == tokPunct && tokens[i+1].text == "("
}

// BuildCountQuery 按方言构造分页统计总数 SQL。
func BuildCountQuery(sqlStr, dialectName string) string {
	base := StripTopLevelOrderBy(sqlStr, dialectName)
	if isSQLServerDialect(dialectName) {
		if prefix, main, ok := splitLeadingWith(base, dialectName); ok {
			return prefix + "\nSELECT COUNT(*) FROM (" + main + "\n) x"
		}
	}
	return "SELECT COUNT(*) FROM (" + base + "\n) x"
}

// BuildPageQuery 根据方言构造分页查询 SQL 及追加参数。
// SQL Server 保留调用方顶层 ORDER BY，不存在时补充稳定排序。
func BuildPageQuery(sqlStr, dialectName string, startNo int64, pageSize int) (string, []any) {
	switch strings.ToLower(dialectName) {
	case "sqlserver", "mssql", "mssqlserver":
		if HasTopLevelOrderBy(sqlStr, dialectName) {
			return sqlStr + "\nOFFSET ? ROWS FETCH NEXT ? ROWS ONLY", []any{startNo, pageSize}
		}
		return sqlStr + "\nORDER BY (SELECT NULL) OFFSET ? ROWS FETCH NEXT ? ROWS ONLY", []any{startNo, pageSize}
	case "postgres", "postgresql", "mysql", "sqlite", "sqlite3", "clickhouse", "tdengine", "iotdb":
		return sqlStr + "\nLIMIT ? OFFSET ?", []any{pageSize, startNo}
	default:
		// 未知方言保持历史兼容，按 LIMIT ? OFFSET ? 追加分页。
		return sqlStr + "\nLIMIT ? OFFSET ?", []any{pageSize, startNo}
	}
}
