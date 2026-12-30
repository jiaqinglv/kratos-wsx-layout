// Package sqlscan 提供 database/sql 查询结果的通用扫描能力。
package sqlscan

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// ColumnScanner 是扫描查询结果所需的最小列扫描接口。
// *sql.Rows 直接满足；entsql.Rows/entsql.ColumnScanner 等包含这些方法的类型也可适配。
// 是否关闭底层结果集由调用方负责，本接口不包含 Close。
type ColumnScanner interface {
	Columns() ([]string, error)
	Next() bool
	Scan(dest ...any) error
	Err() error
}

var _ ColumnScanner = (*sql.Rows)(nil)

var scanMapRow = func(scanner ColumnScanner, dest ...any) error {
	return scanner.Scan(dest...)
}

var (
	scannerType  = reflect.TypeOf((*sql.Scanner)(nil)).Elem()
	timeType     = reflect.TypeOf(time.Time{})
	mapType      = reflect.TypeOf(map[string]any{})
	rawBytesType = reflect.TypeOf(sql.RawBytes{})
)

// ScanOptions 控制 ScanColumnScanner 的扫描行为。
type ScanOptions struct {
	// StrictColumns 为 true 时，结构体目标（含结构体切片）遇到无法映射到字段的列
	// 会返回错误，而不是像默认模式那样忽略未知列。
	// 同深度歧义字段无论是否开启严格模式都会返回 ambiguous field 错误。
	StrictColumns bool
	// DecodeJSON 为 true 时，结构体中无法直接由 database/sql 扫描的字段
	// （如 []string、map、嵌套结构体）会将列值按 JSON 文本解码到字段。
	DecodeJSON bool
}

// ScanRows 将 *sql.Rows 扫描到 dest。
// 支持结构体切片、单结构体、基础类型、time.Time、[]byte、sql.RawBytes、
// sql.Scanner、map[string]any 及其切片。行切片中元素为标量/Scanner/时间类型时
// 逐行扫描并 append。未知列默认被忽略（StrictColumns 为 true 时报错），
// 同深度歧义字段始终报错。Columns()/Err() 错误原样返回，Scan 行错误统一包装为
// sqlscan: scan row: %w。调用方负责关闭 rows。
func ScanRows(rows *sql.Rows, dest any) error {
	return ScanRowsWithOptions(rows, dest, ScanOptions{})
}

// ScanRowsWithOptions 与 ScanRows 相同，但可通过 opts 启用严格列映射。
// 严格模式下结构体目标遇到未知列返回明确错误；默认模式保持忽略未知列的兼容行为。
// 调用方负责关闭 rows。
func ScanRowsWithOptions(rows *sql.Rows, dest any, opts ScanOptions) error {
	if rows == nil {
		return errors.New("sqlscan: rows is nil")
	}
	return ScanColumnScanner(rows, dest, opts)
}

// ScanColumnScanner 将任意最小列扫描器（ColumnScanner）的结果扫描到 dest。
// 支持的目标类型、空结果语义与错误规则同 ScanRows；调用方负责关闭 scanner。
func ScanColumnScanner(scanner ColumnScanner, dest any, opts ScanOptions) error {
	if scanner == nil {
		return errors.New("sqlscan: scanner is nil")
	}
	if rv := reflect.ValueOf(scanner); rv.Kind() == reflect.Ptr && rv.IsNil() {
		return errors.New("sqlscan: scanner is nil")
	}
	elem, err := destinationElem(dest)
	if err != nil {
		return err
	}
	if err := validateDestinationType(elem.Type()); err != nil {
		return err
	}
	columns, err := scanner.Columns()
	if err != nil {
		return err
	}

	// 单值目标：基础类型、time.Time、sql.Scanner、[]byte、sql.RawBytes 及其指针。
	if isSingleValueType(elem.Type()) {
		return scanSingle(scanner, elem)
	}

	// 行切片目标：遍历全部行并替换切片，空结果返回非 nil 空切片。
	if elem.Kind() == reflect.Slice {
		return scanSlice(scanner, elem, columns, opts)
	}

	// map 目标：只取第一行。
	if elem.Type() == mapType {
		if !scanner.Next() {
			return handleEmpty(scanner, elem)
		}
		m, err := scanMap(scanner, columns)
		if err != nil {
			return err
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		elem.Set(reflect.ValueOf(m))
		return nil
	}

	// 单结构体/指针结构体/其他单值目标：只扫描第一行。
	mapper, err := newRowMapper(columns, elem.Type(), opts)
	if err != nil {
		return err
	}
	if !scanner.Next() {
		return handleEmpty(scanner, elem)
	}
	v, err := mapper.scan(scanner)
	if err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	elem.Set(v)
	return nil
}

// destinationElem 校验 dest 并返回其指向的元素值。
func destinationElem(dest any) (reflect.Value, error) {
	if dest == nil {
		return reflect.Value{}, errors.New("sqlscan: destination is nil")
	}
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return reflect.Value{}, errors.New("sqlscan: destination must be a non-nil pointer")
	}
	return rv.Elem(), nil
}

// validateDestinationType 校验目标类型是否受支持，避免空结果与有行路径行为不一致。
func validateDestinationType(t reflect.Type) error {
	if isSupportedDestinationType(t) {
		return nil
	}
	return fmt.Errorf("sqlscan: unsupported destination type %s", t)
}

func isSupportedDestinationType(t reflect.Type) bool {
	if isSingleValueType(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return t.NumMethod() == 0
	case reflect.Map:
		return t == mapType
	case reflect.Struct:
		return true
	case reflect.Slice:
		return isSupportedRowElementType(t.Elem())
	case reflect.Ptr:
		return isSupportedRowElementType(t)
	default:
		return false
	}
}

func isSupportedRowElementType(t reflect.Type) bool {
	if t == mapType || isSingleValueType(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Struct:
		return true
	case reflect.Interface:
		return t.NumMethod() == 0
	case reflect.Ptr:
		elem := t.Elem()
		return elem.Kind() == reflect.Struct || (elem.Kind() == reflect.Interface && elem.NumMethod() == 0)
	default:
		return false
	}
}

// handleEmpty 处理“没有下一行”的情况：
// Err 为 nil 或 sql.ErrNoRows 时按空结果重置目标（map 为非 nil 空 map、
// 行集合切片为非 nil 空切片、单值为零值），并原样返回 Err() 的错误（包括 sql.ErrNoRows）。
func handleEmpty(scanner ColumnScanner, elem reflect.Value) error {
	err := scanner.Err()
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		resetDestination(elem)
	}
	return err
}

// ResetDestination 将 dest 重置为空结果语义：
// map 目标为非 nil 空 map，行集合切片为非 nil 空切片，
// 单值 []byte/命名 []byte/sql.RawBytes 及基础类型等为零值。
// dest 必须是有效非 nil 指针。
func ResetDestination(dest any) error {
	elem, err := destinationElem(dest)
	if err != nil {
		return err
	}
	resetDestination(elem)
	return nil
}

func scanSlice(scanner ColumnScanner, elem reflect.Value, columns []string, opts ScanOptions) error {
	slice := reflect.MakeSlice(elem.Type(), 0, 0)
	elemType := elem.Type().Elem()
	switch {
	case elemType == mapType:
		for scanner.Next() {
			m, err := scanMap(scanner, columns)
			if err != nil {
				return err
			}
			slice = reflect.Append(slice, reflect.ValueOf(m))
		}
	case isSingleValueType(elemType):
		for scanner.Next() {
			v, err := scanScalarValue(scanner, elemType)
			if err != nil {
				return err
			}
			slice = reflect.Append(slice, v)
		}
	default:
		mapper, err := newRowMapper(columns, elemType, opts)
		if err != nil {
			return err
		}
		for scanner.Next() {
			v, err := mapper.scan(scanner)
			if err != nil {
				return err
			}
			slice = reflect.Append(slice, v)
		}
	}
	err := scanner.Err()
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		elem.Set(slice)
	}
	return err
}

// scanScalarValue 扫描一行到标量/Scanner/RawBytes（含指针）元素。
func scanScalarValue(scanner ColumnScanner, typ reflect.Type) (reflect.Value, error) {
	if typ.Kind() == reflect.Ptr {
		tmp := reflect.New(typ)
		if err := scanner.Scan(tmp.Interface()); err != nil {
			return reflect.Value{}, wrapScanError(err)
		}
		val := tmp.Elem()
		cloneRawBytes(val)
		return val, nil
	}
	tmp := reflect.New(typ)
	if err := scanner.Scan(tmp.Interface()); err != nil {
		return reflect.Value{}, wrapScanError(err)
	}
	cloneRawBytes(tmp.Elem())
	return tmp.Elem(), nil
}

// wrapScanError 统一包装行扫描错误并保留 errors.Is 链。
func wrapScanError(err error) error {
	return fmt.Errorf("sqlscan: scan row: %w", err)
}

func scanSingle(scanner ColumnScanner, elem reflect.Value) error {
	if !scanner.Next() {
		return handleEmpty(scanner, elem)
	}
	// 先扫描到临时值，成功后再写回目标，避免错误时部分修改目标。
	tmp := reflect.New(elem.Type())
	if err := scanner.Scan(tmp.Interface()); err != nil {
		return wrapScanError(err)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	cloneRawBytes(tmp.Elem())
	elem.Set(tmp.Elem())
	return nil
}

// resetDestination 重置目标：
// map 置为非 nil 空 map；行集合切片（如 []struct、[]int、[][]byte）置为非 nil 空切片；
// 单值切片（[]byte、命名 []byte、sql.RawBytes）等单值目标置为零值（nil/零值）。
func resetDestination(elem reflect.Value) {
	switch {
	case elem.Kind() == reflect.Slice && !isSingleValueType(elem.Type()):
		elem.Set(reflect.MakeSlice(elem.Type(), 0, 0))
	case elem.Kind() == reflect.Map:
		elem.Set(reflect.MakeMap(elem.Type()))
	default:
		elem.Set(reflect.Zero(elem.Type()))
	}
}

func scanMap(scanner ColumnScanner, columns []string) (map[string]any, error) {
	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	if err := scanMapRow(scanner, ptrs...); err != nil {
		return nil, wrapScanError(err)
	}
	m := make(map[string]any, len(columns))
	for i, col := range columns {
		m[col] = values[i]
	}
	return m, nil
}

func isScannerType(t reflect.Type) bool {
	return t.Implements(scannerType) || reflect.PointerTo(t).Implements(scannerType)
}

func isScalarType(t reflect.Type) bool {
	if t == timeType || isScannerType(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.String:
		return true
	case reflect.Slice:
		return t.Elem().Kind() == reflect.Uint8
	default:
		return false
	}
}

// isSingleValueType 判断目标是否为单值扫描目标，支持指针逐层解引用。
func isSingleValueType(t reflect.Type) bool {
	for {
		if isScalarType(t) {
			return true
		}
		if t.Kind() != reflect.Ptr {
			return false
		}
		t = t.Elem()
	}
}

// cloneRawBytes 将 sql.RawBytes 从驱动缓冲区复制为独立切片，避免 rows.Next/Close 后失效。
// 支持指针链（如 *sql.RawBytes、**sql.RawBytes）及结构体字段中的指针；
// 其他类型保持不变；nil 指针与 nil RawBytes 保持 nil。
func cloneRawBytes(v reflect.Value) {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Type() != rawBytesType || v.IsNil() {
		return
	}
	cp := reflect.MakeSlice(rawBytesType, v.Len(), v.Len())
	reflect.Copy(cp, v)
	v.Set(cp)
}

type structField struct {
	index []int
	typ   reflect.Type
	depth int
}

type fieldCandidate struct {
	key   string
	field structField
}

type structFieldSet struct {
	fields    map[string]structField
	ambiguous map[string]bool
}

type rowMapper struct {
	isPtr      bool
	elemTyp    reflect.Type
	fields     []structField
	hasField   []bool
	jsonField  []bool
	mapColumns int
	columns    []string
}

func newRowMapper(columns []string, typ reflect.Type, opts ScanOptions) (*rowMapper, error) {
	m := &rowMapper{elemTyp: typ, mapColumns: len(columns), columns: append([]string(nil), columns...)}
	if typ.Kind() == reflect.Ptr {
		m.isPtr = true
		m.elemTyp = typ.Elem()
	}
	if m.elemTyp.Kind() == reflect.Struct {
		indexed := indexStructFields(m.elemTyp)
		m.fields = make([]structField, len(columns))
		m.hasField = make([]bool, len(columns))
		m.jsonField = make([]bool, len(columns))
		for i, col := range columns {
			key := strings.ToLower(col)
			if indexed.ambiguous[key] {
				return nil, fmt.Errorf("sqlscan: ambiguous field %q for destination type %s", col, m.elemTyp)
			}
			if f, ok := indexed.fields[key]; ok {
				m.fields[i] = f
				m.hasField[i] = true
				m.jsonField[i] = opts.DecodeJSON && !canDirectScan(f.typ)
				continue
			}
			if opts.StrictColumns {
				return nil, fmt.Errorf("sqlscan: unknown column %q for destination type %s", col, m.elemTyp)
			}
		}
	}
	return m, nil
}

// structFields 返回可映射字段集合（不含同深度歧义字段）。
func structFields(t reflect.Type) map[string]structField {
	return indexStructFields(t).fields
}

// indexStructFields 收集结构体字段并记录同深度歧义字段名。
func indexStructFields(t reflect.Type) structFieldSet {
	var candidates []fieldCandidate
	collectStructFields(t, nil, 0, &candidates)
	names := make(map[string]structField, t.NumField())
	ambiguous := make(map[string]bool)
	for _, c := range candidates {
		prev, ok := names[c.key]
		if !ok {
			names[c.key] = c.field
			continue
		}
		switch {
		case c.field.depth < prev.depth:
			// 外层（更浅）字段遮蔽嵌入的深层同名字段。
			names[c.key] = c.field
			delete(ambiguous, c.key)
		case c.field.depth == prev.depth:
			// 同深度冲突视为歧义，记录后由 newRowMapper 明确报错。
			ambiguous[c.key] = true
		}
	}
	for key := range ambiguous {
		delete(names, key)
	}
	return structFieldSet{fields: names, ambiguous: ambiguous}
}

func collectStructFields(t reflect.Type, prefix []int, depth int, out *[]fieldCandidate) {
	collectStructFieldsVisited(t, prefix, depth, out, make(map[reflect.Type]bool))
}

func collectStructFieldsVisited(t reflect.Type, prefix []int, depth int, out *[]fieldCandidate, visiting map[reflect.Type]bool) {
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" { // unexported
			continue
		}
		sqlTag := f.Tag.Get("sql")
		jsonTag := f.Tag.Get("json")
		if isExcludedTag(sqlTag) || isExcludedTag(jsonTag) {
			continue
		}
		name := tagName(sqlTag)
		if name == "" {
			name = tagName(jsonTag)
		}
		idx := make([]int, 0, len(prefix)+1)
		idx = append(idx, prefix...)
		idx = append(idx, i)

		ft := f.Type
		if f.Anonymous {
			inner := ft
			if inner.Kind() == reflect.Ptr {
				inner = inner.Elem()
			}
			if inner.Kind() == reflect.Struct && name == "" {
				collectStructFieldsVisited(inner, idx, depth+1, out, visiting)
				continue
			}
		}
		if name == "" {
			name = f.Name
		}
		field := structField{index: idx, typ: f.Type, depth: depth}
		*out = append(*out, fieldCandidate{key: strings.ToLower(name), field: field})
	}
}

func tagName(tag string) string {
	if tag == "" {
		return ""
	}
	if i := strings.IndexByte(tag, ','); i >= 0 {
		tag = tag[:i]
	}
	return tag
}

// isExcludedTag 判断原始 tag 是否完全等于 "-"。
// 例如 `json:"-,"` 与 `sql:"-,"` 表示列名为 "-"，不属于排除。
func isExcludedTag(tag string) bool {
	return tag == "-"
}

// fieldByIndexAlloc 按索引定位字段，沿途为 nil 的匿名嵌入结构体指针分配内存。
func fieldByIndexAlloc(v reflect.Value, index []int) reflect.Value {
	for _, i := range index {
		if v.Kind() == reflect.Ptr {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v
}

func canDirectScan(t reflect.Type) bool {
	if t == nil {
		return false
	}
	if isScannerType(t) || t == timeType {
		return true
	}
	if t.Kind() == reflect.Ptr {
		return canDirectScan(t.Elem())
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.String:
		return true
	case reflect.Slice:
		return t.Elem().Kind() == reflect.Uint8
	default:
		return false
	}
}

var byteSlicePtrType = reflect.TypeOf((*[]byte)(nil))

func (m *rowMapper) scan(scanner ColumnScanner) (reflect.Value, error) {
	if m.elemTyp.Kind() == reflect.Struct {
		elem := reflect.New(m.elemTyp).Elem()
		values := make([]any, m.mapColumns)
		for i := 0; i < m.mapColumns; i++ {
			if !m.hasField[i] {
				values[i] = new(any)
				continue
			}
			f := m.fields[i]
			if m.jsonField[i] {
				values[i] = reflect.New(reflect.PointerTo(byteSlicePtrType.Elem())).Interface()
				continue
			}
			values[i] = reflect.New(reflect.PointerTo(f.typ)).Interface()
		}
		if err := scanner.Scan(values...); err != nil {
			return reflect.Value{}, wrapScanError(err)
		}
		for i := 0; i < m.mapColumns; i++ {
			if !m.hasField[i] {
				continue
			}
			f := m.fields[i]
			ptr := reflect.ValueOf(values[i]).Elem() // *T，NULL 时为 nil
			if ptr.IsNil() {
				continue
			}
			if m.jsonField[i] {
				raw := ptr.Interface().(*[]byte)
				target := fieldByIndexAlloc(elem, f.index)
				if err := json.Unmarshal(*raw, target.Addr().Interface()); err != nil {
					return reflect.Value{}, fmt.Errorf("sqlscan: decode json column %q: %w", m.columns[i], err)
				}
				continue
			}
			val := ptr.Elem()
			cloneRawBytes(val)
			fieldByIndexAlloc(elem, f.index).Set(val)
		}
		if m.isPtr {
			p := reflect.New(m.elemTyp)
			p.Elem().Set(elem)
			return p, nil
		}
		return elem, nil
	}

	// 非结构体行元素（如 []any）：按单列扫描。
	tmp := reflect.New(m.elemTyp)
	if err := scanner.Scan(tmp.Interface()); err != nil {
		return reflect.Value{}, wrapScanError(err)
	}
	if m.isPtr {
		return tmp, nil
	}
	return tmp.Elem(), nil
}
