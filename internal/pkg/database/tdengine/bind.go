package tdengine

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dbutil"
)

// ErrUnsupportedParamType 不支持的 SQL 参数类型。
var ErrUnsupportedParamType = errors.New("dbpls: unsupported parameter type")

// ErrSQLTooLong 绑定后的 SQL 超出 TDengine 驱动允许的最大长度（1 MiB，
// 与 taosSql 驱动 common.MaxTaosSqlLen 一致）。
var ErrSQLTooLong = errors.New("dbpls: sql exceeds max length")

// maxTaosSQLLength 与 taosSql 驱动的 MaxTaosSqlLen 保持一致。
const maxTaosSQLLength = 1 << 20

// BindParams 将 SQL 中字符串、标识符、注释之外的 ? 占位符按位置替换为 TDengine 字面量。
//
// 该函数是导出的兼容 API：调用方在自行访问底层 DataBase 时可复用同一套安全字面量
// 绑定逻辑；常规使用应优先调用 TDengineClient 的 Query/Exec 方法，由客户端统一完成
// SQL 规范化、超时控制与参数校验。
//
// 注意：返回值中的 SQL 已内联所有参数，应直接以无参数方式发送给驱动，避免
// taosWS/taosSql 驱动 interpolateParams=true 时对字符串/[]byte 原样拼接导致的注入风险。
//
// 占位符识别规则（单引号反斜杠转义、双引号/反引号双写转义、-- 与 /* */ 注释边界、
// `\?` 转义字面量）与 internal/dbutil.CountPlaceholders(query, "tdengine") 完全一致。
// 支持基础标量、按 reflect.Kind 兜底的命名整数/无符号/浮点/布尔/字符串、json.Number
// （string kind，按字符串绑定）、命名 []byte/sql.RawBytes（nil []byte 绑定为 NULL）、nil、
// driver.Valuer（含 sql.NullString/NullInt64/NullFloat64/NullBool/NullTime，Value 出错时
// 同时包装 ErrUnsupportedParamType 与原始错误）、指针解引用（nil 指针绑定为 NULL）；
// 拒绝 NaN/Inf 等非有限浮点数、uint64 超过 math.MaxInt64、uintptr 及不支持的类型。
func BindParams(query string, args ...interface{}) (string, error) {
	if len(query) > maxTaosSQLLength {
		return "", fmt.Errorf("%w: sql is %d bytes, limit is %d", ErrSQLTooLong, len(query), maxTaosSQLLength)
	}
	count := dbutil.CountPlaceholders(query, dialectName)
	if count != len(args) {
		return "", fmt.Errorf("%w: got %d args, want %d", ErrParamCountMismatch, len(args), count)
	}
	if count == 0 {
		return query, nil
	}

	var b strings.Builder
	b.Grow(len(query) + len(args)*8)
	argIdx := 0
	for i := 0; i < len(query); {
		c := query[i]
		switch {
		case c == '\'':
			j := scanTDengineQuoted(query, i, c)
			b.WriteString(query[i:j])
			i = j
		case c == '"' || c == '`':
			j := scanDoubledQuoted(query, i, c)
			b.WriteString(query[i:j])
			i = j
		case c == '-' && i+1 < len(query) && query[i+1] == '-':
			j := scanLineCommentToken(query, i)
			b.WriteString(query[i:j])
			i = j
		case c == '/' && i+1 < len(query) && query[i+1] == '*':
			j := scanBlockCommentToken(query, i)
			b.WriteString(query[i:j])
			i = j
		case c == '\\' && i+1 < len(query) && query[i+1] == '?':
			b.WriteString(`\?`)
			i += 2
		case c == '?':
			literal, err := formatParam(args[argIdx])
			if err != nil {
				return "", err
			}
			b.WriteString(literal)
			argIdx++
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	result := b.String()
	if len(result) > maxTaosSQLLength {
		return "", fmt.Errorf("%w: bound sql is %d bytes, limit is %d", ErrSQLTooLong, len(result), maxTaosSQLLength)
	}
	return result, nil
}

// countPlaceholders 复用 internal/dbutil 的 TDengine 占位符计数规则。
func countPlaceholders(query string) int {
	return dbutil.CountPlaceholders(query, dialectName)
}

// scanTDengineQuoted 扫描 TDengine 单引号字符串，兼容反斜杠转义与连续两个单引号转义。
func scanTDengineQuoted(query string, start int, quote byte) int {
	i := start + 1
	for i < len(query) {
		if query[i] == '\\' && i+1 < len(query) {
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

// scanDoubledQuoted 扫描双引号/反引号标识符，仅支持连续两个引号转义（与 dbutil 对齐）。
func scanDoubledQuoted(query string, start int, quote byte) int {
	i := start + 1
	for i < len(query) {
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

// scanLineCommentToken 扫描 -- 行注释到换行符（含换行符）。
func scanLineCommentToken(query string, start int) int {
	if idx := strings.IndexByte(query[start:], '\n'); idx >= 0 {
		return start + idx + 1
	}
	return len(query)
}

// scanBlockCommentToken 扫描 /* ... */ 块注释。
func scanBlockCommentToken(query string, start int) int {
	if idx := strings.Index(query[start+2:], "*/"); idx >= 0 {
		return start + 2 + idx + 2
	}
	return len(query)
}

// formatParam 将单个参数格式化为 TDengine 字面量。
func formatParam(arg interface{}) (string, error) {
	for {
		if arg == nil {
			return "NULL", nil
		}
		rv := reflect.ValueOf(arg)
		if rv.Kind() == reflect.Ptr {
			if rv.IsNil() {
				return "NULL", nil
			}
			if _, ok := arg.(driver.Valuer); !ok {
				arg = rv.Elem().Interface()
				continue
			}
		}
		break
	}
	if valuer, ok := arg.(driver.Valuer); ok {
		val, err := valuer.Value()
		if err != nil {
			return "", fmt.Errorf("%w: parameter value: %w", ErrUnsupportedParamType, err)
		}
		return formatParam(val)
	}
	if v, ok := arg.(time.Time); ok {
		return "'" + v.Format(time.RFC3339Nano) + "'", nil
	}
	rv := reflect.ValueOf(arg)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := rv.Uint()
		if u > math.MaxInt64 {
			return "", fmt.Errorf("%w: uint64 value %d exceeds MaxInt64", ErrUnsupportedParamType, u)
		}
		return strconv.FormatUint(u, 10), nil
	case reflect.Float32:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", fmt.Errorf("%w: non-finite float32", ErrUnsupportedParamType)
		}
		return strconv.FormatFloat(f, 'g', -1, 32), nil
	case reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", fmt.Errorf("%w: non-finite float64", ErrUnsupportedParamType)
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	case reflect.Bool:
		if rv.Bool() {
			return "true", nil
		}
		return "false", nil
	case reflect.String:
		return quoteTDengineString(rv.String()), nil
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			if rv.IsNil() {
				return "NULL", nil
			}
			return quoteTDengineString(string(rv.Bytes())), nil
		}
	}
	return "", fmt.Errorf("%w: %T", ErrUnsupportedParamType, arg)
}

// quoteTDengineString 使用单引号包裹字符串，并转义反斜杠、单引号与控制字符。
func quoteTDengineString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}
