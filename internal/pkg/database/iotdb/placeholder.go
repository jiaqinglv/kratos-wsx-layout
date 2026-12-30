package iotdb

import (
	"database/sql"
	stddriver "database/sql/driver"
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	iotdbdriverpkg "github.com/apache/iotdb-client-go/v2/database/driver"
	"kratos-wsx-layout/internal/pkg/database/dberr"
)

// ErrUnsupportedParamType 表示参数类型不受 IoTDB 驱动安全格式化支持。
var ErrUnsupportedParamType = errors.New("dbpls: unsupported iotdb parameter type")

type iotdbLexState byte

const (
	iotdbLexNormal iotdbLexState = iota
	iotdbLexSingleQuote
	iotdbLexLineComment
	iotdbLexBlockComment
)

type iotdbPlaceholderInfo struct {
	positional     int
	numericSeen    bool
	numericInvalid bool
	numericMax     int
	named          map[string]struct{}
}

// scanIoTDBPlaceholders 按 IoTDB v2 驱动 database/bind.go 的 sqlScanStep 词法规则
// 扫描占位符：
//   - 单引号字符串支持反斜杠转义（仅 \\ 与 \' 会跳过后一个字符）和双写单引号转义；
//   - -- 行注释（\n 或 \r 结束）与 /* */ 块注释；
//   - 双引号与反引号不是驱动词法中的引号状态，其中的 ? / $N / @name 仍按占位符处理；
//   - 位于 ? 前紧邻反斜杠的 \? 在普通状态视为转义字面量而不是位置占位符。
func scanIoTDBPlaceholders(sqlStr string) iotdbPlaceholderInfo {
	info := iotdbPlaceholderInfo{named: make(map[string]struct{})}
	state := iotdbLexNormal
	for i := 0; i < len(sqlStr); i++ {
		current := state
		skip := 0
		switch state {
		case iotdbLexNormal:
			switch sqlStr[i] {
			case '\'':
				state = iotdbLexSingleQuote
			case '-':
				if i+1 < len(sqlStr) && sqlStr[i+1] == '-' {
					state = iotdbLexLineComment
					skip = 1
				}
			case '/':
				if i+1 < len(sqlStr) && sqlStr[i+1] == '*' {
					state = iotdbLexBlockComment
					skip = 1
				}
			}
		case iotdbLexSingleQuote:
			if sqlStr[i] == '\\' {
				if i+1 < len(sqlStr) && (sqlStr[i+1] == '\\' || sqlStr[i+1] == '\'') {
					skip = 1
				}
			} else if sqlStr[i] == '\'' {
				if i+1 < len(sqlStr) && sqlStr[i+1] == '\'' {
					skip = 1
				} else {
					state = iotdbLexNormal
				}
			}
		case iotdbLexLineComment:
			if sqlStr[i] == '\n' || sqlStr[i] == '\r' {
				state = iotdbLexNormal
			}
		case iotdbLexBlockComment:
			if sqlStr[i] == '*' && i+1 < len(sqlStr) && sqlStr[i+1] == '/' {
				state = iotdbLexNormal
				skip = 1
			}
		}

		if current == iotdbLexNormal {
			switch sqlStr[i] {
			case '?':
				if i == 0 || sqlStr[i-1] != '\\' {
					info.positional++
				}
			case '$':
				j := i + 1
				for j < len(sqlStr) && sqlStr[j] >= '0' && sqlStr[j] <= '9' {
					j++
				}
				if j > i+1 {
					info.numericSeen = true
					digits := sqlStr[i+1 : j]
					if len(digits) > 1 && digits[0] == '0' {
						info.numericInvalid = true
					}
					if n := parseIoTDBDigits(digits); n > info.numericMax {
						info.numericMax = n
					}
					i = j - 1
				}
			case '@':
				j := i + 1
				for j < len(sqlStr) && isIoTDBIdentChar(sqlStr[j]) {
					j++
				}
				if j > i+1 {
					info.named[sqlStr[i+1:j]] = struct{}{}
					i = j - 1
				}
			}
		}

		if skip > 0 {
			i += skip
		}
	}
	return info
}

func isIoTDBIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_'
}

func maxIoTDBInt() int {
	return int(^uint(0) >> 1)
}

func parseIoTDBDigits(s string) int {
	limit := maxIoTDBInt()
	n := 0
	for i := 0; i < len(s); i++ {
		d := int(s[i] - '0')
		if n > (limit-d)/10 {
			return limit
		}
		n = n*10 + d
	}
	return n
}

// iotdbNamedArgName 判断参数在真实 IoTDB v2 驱动 rebind/bind 路径中是否为命名参数
// 并返回其名称。支持 database/sql.NamedArg、database/sql/driver.NamedValue，以及
// IoTDB 驱动自定义的 NamedValue / NamedDateValue（sql.Named/NamedDateValue）。
func iotdbNamedArgName(v any) (string, bool) {
	switch arg := v.(type) {
	case sql.NamedArg:
		if arg.Name == "" {
			return "", false
		}
		return arg.Name, true
	case stddriver.NamedValue:
		if arg.Name != "" {
			return arg.Name, true
		}
		return "", false
	case iotdbdriverpkg.NamedValue:
		if arg.Name == "" {
			return "", false
		}
		return arg.Name, true
	case iotdbdriverpkg.NamedDateValue:
		if arg.Name == "" {
			return "", false
		}
		return arg.Name, true
	default:
		return "", false
	}
}

// normalizeIoTDBParam 将参数归一化为 database/sql 与 IoTDB 驱动可安全处理的类型：
//   - sql.NamedArg 空名按匿名参数处理；driver.NamedValue 转为 sql.NamedArg 或裸值；
//   - nil 指针转 NULL；标量按 Kind 转为标准 Go 类型，命名字节切片转 []byte；
//   - 拒绝 map/struct/复杂类型，避免驱动 fmt.Sprint 无引号拼接导致注入或语义错误。
func normalizeIoTDBParam(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case sql.NamedArg:
		val, err := normalizeIoTDBParam(x.Value)
		if err != nil {
			return nil, err
		}
		if x.Name == "" {
			return val, nil
		}
		return sql.NamedArg{Name: x.Name, Value: val}, nil
	case stddriver.NamedValue:
		val, err := normalizeIoTDBParam(x.Value)
		if err != nil {
			return nil, err
		}
		if x.Name == "" {
			return val, nil
		}
		return sql.NamedArg{Name: x.Name, Value: val}, nil
	case iotdbdriverpkg.NamedValue:
		val, err := normalizeIoTDBParam(x.Value)
		if err != nil {
			return nil, err
		}
		if x.Name == "" {
			return val, nil
		}
		return iotdbdriverpkg.NamedValue{Name: x.Name, Value: val}, nil
	case iotdbdriverpkg.NamedDateValue:
		if x.Name == "" {
			return normalizeIoTDBParam(x.Value)
		}
		return x, nil
	case time.Time:
		return x, nil
	case bool:
		return x, nil
	case string:
		return x, nil
	case []byte:
		if x == nil {
			return nil, nil
		}
		cp := make([]byte, len(x))
		copy(cp, x)
		return cp, nil
	case int:
		return int64(x), nil
	case int8:
		return int64(x), nil
	case int16:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case int64:
		return x, nil
	case uint:
		return uint64(x), nil
	case uint8:
		return uint64(x), nil
	case uint16:
		return uint64(x), nil
	case uint32:
		return uint64(x), nil
	case uint64:
		return x, nil
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: non-finite float32", ErrUnsupportedParamType)
		}
		return f, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("%w: non-finite float64", ErrUnsupportedParamType)
		}
		return x, nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Ptr && rv.IsNil() {
		return nil, nil
	}
	if valuer, ok := v.(stddriver.Valuer); ok {
		dv, err := valuer.Value()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedParamType, err)
		}
		return normalizeIoTDBParam(dv)
	}
	if rv.Kind() == reflect.Ptr {
		return normalizeIoTDBParam(rv.Elem().Interface())
	}
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint(), nil
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: non-finite %s", ErrUnsupportedParamType, rv.Kind())
		}
		return f, nil
	case reflect.String:
		return rv.String(), nil
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			if rv.IsNil() {
				return nil, nil
			}
			cp := make([]byte, rv.Len())
			reflect.Copy(reflect.ValueOf(cp), rv)
			return cp, nil
		}
	}
	return nil, fmt.Errorf("%w: %T", ErrUnsupportedParamType, v)
}

func normalizeIoTDBArgs(sqlStr string, args []any) ([]any, error) {
	if len(args) == 0 {
		if err := validateIoTDBArgs(sqlStr, nil); err != nil {
			return nil, err
		}
		return nil, nil
	}
	out := make([]any, len(args))
	for i, arg := range args {
		normalized, err := normalizeIoTDBParam(arg)
		if err != nil {
			return nil, fmt.Errorf("dbpls: iotdb parameter %d: %w", i, err)
		}
		out[i] = normalized
	}
	if err := validateIoTDBArgs(sqlStr, out); err != nil {
		return nil, err
	}
	return out, nil
}

func iotdbMixedPlaceholderError(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	return fmt.Errorf("%w: %w: %s", dberr.ErrMixedPlaceholders, dberr.ErrPlaceholderMismatch, msg)
}

func iotdbPlaceholderMismatch(format string, args ...any) error {
	return fmt.Errorf("%w: %s", dberr.ErrPlaceholderMismatch, fmt.Sprintf(format, args...))
}

// validateIoTDBArgs 按真实 IoTDB v2 驱动的绑定规则校验占位符与参数：
//   - 支持 ?（按出现次数计数，\? 转义不计入）、$N（按最大编号计数，可乱序/复用）
//     与 @name（按唯二命名集合匹配）；单一 SQL 中混用任一种占位符形式返回同时包装
//     ErrMixedPlaceholders 与 ErrPlaceholderMismatch 的错误；
//   - 参数混用命名与匿名返回混合错误；
//   - 封装契约比驱动更严格：占位符所需参数数量必须恰好等于传入参数数量，
//     多余参数同样返回 ErrPlaceholderMismatch；纯 $N/$0 且零参数也会报错，
//     避免漏到服务端后才由驱动报错；
//   - 命名参数支持 sql.NamedArg、database/sql/driver.NamedValue 以及
//     IoTDB 驱动的 NamedValue/NamedDateValue（名称按 @name 匹配）。
func validateIoTDBArgs(sqlStr string, args []any) error {
	info := scanIoTDBPlaceholders(sqlStr)
	if info.positional > 0 && info.numericSeen ||
		len(info.named) > 0 && (info.positional > 0 || info.numericSeen) {
		return iotdbMixedPlaceholderError("mixed placeholder forms are not supported")
	}

	namedArgs := make(map[string]struct{}, len(args))
	haveNamed, haveAnonymous := false, false
	for _, arg := range args {
		if name, ok := iotdbNamedArgName(arg); ok {
			haveNamed = true
			namedArgs[name] = struct{}{}
			continue
		}
		haveAnonymous = true
	}
	if haveNamed && haveAnonymous {
		return iotdbMixedPlaceholderError("mixed named and anonymous arguments are not supported")
	}

	if len(info.named) > 0 {
		if haveAnonymous {
			return iotdbMixedPlaceholderError("named placeholders require named arguments")
		}
		if !haveNamed || len(args) != len(namedArgs) {
			return iotdbPlaceholderMismatch("SQL has %d named placeholders, got %d named args", len(info.named), len(args))
		}
		for name := range info.named {
			if _, ok := namedArgs[name]; !ok {
				return iotdbPlaceholderMismatch("SQL missing named argument %q", "@"+name)
			}
		}
		for name := range namedArgs {
			if _, ok := info.named[name]; !ok {
				return iotdbPlaceholderMismatch("SQL has no named placeholder for argument %q", "@"+name)
			}
		}
		return nil
	}
	if haveNamed {
		if info.positional > 0 || info.numericSeen {
			return iotdbMixedPlaceholderError("named arguments cannot bind positional or numeric placeholders")
		}
		return iotdbPlaceholderMismatch("SQL has 0 placeholders, got %d named args", len(args))
	}

	switch {
	case info.numericSeen:
		if info.numericInvalid || info.numericMax <= 0 || info.numericMax != len(args) {
			return iotdbPlaceholderMismatch("SQL numeric placeholders require $1..$%d, got %d args", info.numericMax, len(args))
		}
		return nil
	case info.positional > 0:
		if info.positional != len(args) {
			return iotdbPlaceholderMismatch("SQL has %d placeholders, got %d args", info.positional, len(args))
		}
		return nil
	default:
		if len(args) != 0 {
			return iotdbPlaceholderMismatch("SQL has 0 placeholders, got %d args", len(args))
		}
		return nil
	}
}

// iotdbCountArgsForSQL 在流式计数剥离顶层 ORDER BY 后，按剩余 SQL 的占位符
// 重新截取/筛选参数，确保传递的参数数量与剥离后的 SQL 匹配：
//   - 位置占位符保留前 N 个参数；
//   - $N 保留前 maxN 个参数以维持编号索引；
//   - @name 仅保留被剩余 SQL 引用的命名参数；
//   - 剥离后已无占位符时返回 nil 参数。
func iotdbCountArgsForSQL(sqlStr string, args []any) ([]any, error) {
	info := scanIoTDBPlaceholders(sqlStr)
	if info.positional > 0 && info.numericSeen ||
		len(info.named) > 0 && (info.positional > 0 || info.numericSeen) {
		return nil, iotdbMixedPlaceholderError("stripped count SQL has mixed placeholder forms")
	}
	switch {
	case len(info.named) > 0:
		selected := make([]any, 0, len(info.named))
		seen := make(map[string]struct{}, len(info.named))
		for _, arg := range args {
			name, ok := iotdbNamedArgName(arg)
			if !ok {
				return nil, iotdbMixedPlaceholderError("stripped count SQL has named placeholders with anonymous arguments")
			}
			if _, wanted := info.named[name]; !wanted {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			selected = append(selected, arg)
		}
		if len(seen) != len(info.named) {
			return nil, iotdbPlaceholderMismatch("stripped count SQL has %d named placeholders, got %d args", len(info.named), len(seen))
		}
		return selected, nil
	case info.numericSeen:
		if info.numericInvalid || info.numericMax <= 0 {
			return nil, iotdbPlaceholderMismatch("stripped count SQL has invalid numeric placeholder $%d", info.numericMax)
		}
		if info.numericMax > len(args) {
			return nil, iotdbPlaceholderMismatch("stripped count SQL requires $%d, got %d args", info.numericMax, len(args))
		}
		return args[:info.numericMax], nil
	case info.positional > 0:
		if info.positional > len(args) {
			return nil, iotdbPlaceholderMismatch("stripped count SQL has %d placeholders, got %d args", info.positional, len(args))
		}
		return args[:info.positional], nil
	default:
		return nil, nil
	}
}
