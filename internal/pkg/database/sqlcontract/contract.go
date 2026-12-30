// Package sqlcontract 提供 gorm、ent、tdengine、iotdb 等数据库封装共用的
// SQL 分页、占位符、连接池与超时契约 helper。
//
// 本包只依赖标准库与 internal/dberr、internal/dbutil，不导入任何具体数据库模块。
package sqlcontract

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
)

var (
	// ErrPlaceholderMismatch SQL 占位符数量与参数数量不匹配，与 dberr 中同义 sentinel 同一身份。
	ErrPlaceholderMismatch = dberr.ErrPlaceholderMismatch
	// ErrParamCountMismatch 兼容别名，与 ErrPlaceholderMismatch 同一身份。
	ErrParamCountMismatch = dberr.ErrPlaceholderMismatch
	// ErrMixedPlaceholders SQL 混用原生编号占位符与 ? 占位符。
	ErrMixedPlaceholders = dberr.ErrMixedPlaceholders
	// ErrInvalidCount 统计总数 count 为负数。
	ErrInvalidCount = dberr.ErrInvalidCount
	// ErrInvalidCountResult COUNT 查询返回非法结果（负值或多行）。
	ErrInvalidCountResult = dberr.ErrInvalidCountResult
	// ErrEmptyDSN 连接字符串为空。
	ErrEmptyDSN = dberr.ErrEmptyDSN
	// ErrInvalidDSN 连接字符串格式非法。
	ErrInvalidDSN = dberr.ErrInvalidDSN
	// ErrUnsupportedPagination SQL 已包含不支持的分页、锁或选项子句。
	ErrUnsupportedPagination = dberr.ErrUnsupportedPagination
	// ErrPageOffsetOverflow 分页起始偏移 PageCurrent*PageSize 超出 int64 范围。
	ErrPageOffsetOverflow = errors.New("dbpls: page offset overflows int64")
)

// ValidatePage 校验分页参数。
// pageSize <= 0 返回 dberr.ErrInvalidPageSize；pageCurrent <= 0 返回 dberr.ErrInvalidPageCurrent。
func ValidatePage(pageSize, pageCurrent int) error {
	if pageSize <= 0 {
		return dberr.ErrInvalidPageSize
	}
	if pageCurrent <= 0 {
		return dberr.ErrInvalidPageCurrent
	}
	return nil
}

// ComputePage 计算总页数与分页起始偏移。
//
// 先校验 pageSize/pageCurrent，再校验 count 非负；count 为负数返回包装了
// ErrInvalidCount 的错误。总页数使用 count/pageSize 加余数判断的安全算法，
// 避免 (count+pageSize-1) 溢出；起始偏移使用 int64 运算并检查乘法溢出。
func ComputePage(count, pageSize, pageCurrent int) (pageCount int, startNo int64, err error) {
	if err := ValidatePage(pageSize, pageCurrent); err != nil {
		return 0, 0, err
	}
	if count < 0 {
		return 0, 0, fmt.Errorf("%w: got %d", ErrInvalidCount, count)
	}
	pageCount = count / pageSize
	if count%pageSize != 0 {
		pageCount++
	}

	offsetPages := int64(pageCurrent - 1)
	size := int64(pageSize)
	if offsetPages > math.MaxInt64/size {
		return 0, 0, fmt.Errorf("%w: pageCurrent=%d pageSize=%d", ErrPageOffsetOverflow, pageCurrent, pageSize)
	}
	startNo = offsetPages * size
	return pageCount, startNo, nil
}

// CheckUnsupportedPageClauses 检查 SQL 顶层是否包含不支持的分页、锁或选项子句。
//
// 使用 dbutil.HasPaginationClause 检测 LIMIT/OFFSET/FETCH/TOP/SLIMIT/SOFFSET
// 以及 FOR UPDATE/FOR SHARE/LOCK IN SHARE MODE/OPTION 等子句，再依次使用
// dbutil.HasTopLevelKeyword 检测 extraClauses（如 UNION、PARTITION BY）。
// 命中时返回包装了 dberr.ErrUnsupportedPagination 的错误，可通过 errors.Is 判断，
// 错误文本包含命中的子句名。
func CheckUnsupportedPageClauses(sqlStr, dialect string, extraClauses ...string) error {
	if clause, ok := dbutil.HasPaginationClause(sqlStr, dialect); ok {
		return fmt.Errorf("%w: %s", dberr.ErrUnsupportedPagination, clause)
	}
	for _, clause := range extraClauses {
		keyword := strings.ToUpper(strings.TrimSpace(clause))
		if keyword == "" {
			continue
		}
		if dbutil.HasTopLevelKeyword(sqlStr, keyword, dialect) {
			return fmt.Errorf("%w: %s", dberr.ErrUnsupportedPagination, keyword)
		}
	}
	return nil
}

// NormalizeSQL 按方言规范化 SQL，并校验空 SQL。
// 规范化结果为空返回 dberr.ErrEmptySQL。该函数不再检查分页/锁定子句，
// 供普通 QuerySql/ExecSql 路径安全接受 LIMIT/TOP/FOR UPDATE 等合法 SQL；
// extraClauses 仅保留以兼容旧调用签名，不参与校验。分页构造路径请使用
// NormalizePageSQL 或 BuildCount*/BuildPage* helper。
func NormalizeSQL(sqlStr, dialect string, extraClauses ...string) (string, error) {
	normalized := dbutil.NormalizeSQLWithDialect(sqlStr, dialect)
	if normalized == "" {
		return "", dberr.ErrEmptySQL
	}
	return normalized, nil
}

// NormalizePageSQL 按方言规范化 SQL、校验空 SQL，并拒绝顶层已有的分页、
// 锁或选项子句（以及 extraClauses 指定的额外子句）。命中不支持子句时返回
// 包装了 dberr.ErrUnsupportedPagination 的错误。
func NormalizePageSQL(sqlStr, dialect string, extraClauses ...string) (string, error) {
	normalized, err := NormalizeSQL(sqlStr, dialect)
	if err != nil {
		return "", err
	}
	if err := CheckUnsupportedPageClauses(normalized, dialect, extraClauses...); err != nil {
		return "", err
	}
	return normalized, nil
}

// ValidatePlaceholders 校验 SQL 占位符数量与 args 数量是否一致。
//
// 占位符识别规则（含 PostgreSQL JSONB ? 操作符保护、$N/@pN 原生占位符与方言词法）
// 完全以 dbutil 默认策略为准；数量不一致或混用占位符统一返回包装了
// dberr.ErrPlaceholderMismatch 的错误，错误文本包含期望占位符数量与实际参数数量，
// 并通过 %w 保留底层 ErrMixedPlaceholders 错误链；JSONB 歧义仅在
// RewritePlaceholdersWithMode 严格模式改写时检测并返回 ErrAmbiguousJSONBOperator。
func ValidatePlaceholders(sqlStr, dialect string, args ...any) error {
	if err := dbutil.ValidatePlaceholders(sqlStr, dialect, len(args)); err != nil {
		return wrapPlaceholderMismatch(sqlStr, dialect, len(args), err)
	}
	return nil
}

func wrapPlaceholderMismatch(sqlStr, dialect string, got int, err error) error {
	expected := dbutil.CountPlaceholders(sqlStr, dialect)
	return fmt.Errorf("%w: SQL has %d placeholders, got %d args (%w)", dberr.ErrPlaceholderMismatch, expected, got, err)
}

func checkMixedPlaceholders(sqlStr, dialect string) error {
	count := dbutil.CountPlaceholders(sqlStr, dialect)
	return dbutil.ValidatePlaceholders(sqlStr, dialect, count)
}

// ValidateSQLArgs 是 ValidatePlaceholders 的别名。
func ValidateSQLArgs(sqlStr, dialect string, args ...any) error {
	return ValidatePlaceholders(sqlStr, dialect, args...)
}

// BuildCountQueryArgs 规范化 SQL 并构造派生表 COUNT 查询及其参数。
//
// 会校验空 SQL、不支持的分页子句，并用 dbutil.BuildCountQuery 构造 countSQL。
// countSQL 的占位符数量多于 len(args) 时返回包装了 ErrPlaceholderMismatch 的错误；
// 少于 len(args) 时，仅当原 SQL 顶层存在被剥离的 ORDER BY 子句才允许，此时截取
// args 前缀作为 countArgs（尾部参数视为 ORDER BY 子句占位符参数），否则同样返回
// 占位符数量不匹配错误。错误统一使用 WrapCountError 包装。
func BuildCountQueryArgs(sqlStr, dialect string, args ...any) (countSQL string, countArgs []any, err error) {
	normalized, err := NormalizePageSQL(sqlStr, dialect)
	if err != nil {
		return "", nil, err
	}
	return buildCountQueryArgs(normalized, dialect, args...)
}

func buildCountQueryArgs(normalized, dialect string, args ...any) (string, []any, error) {
	if err := checkMixedPlaceholders(normalized, dialect); err != nil {
		return "", nil, WrapCountError(wrapPlaceholderMismatch(normalized, dialect, len(args), err))
	}
	countSQL := dbutil.BuildCountQuery(normalized, dialect)
	placeholders := dbutil.CountPlaceholders(countSQL, dialect)
	if placeholders > len(args) {
		return "", nil, WrapCountError(fmt.Errorf("%w: SQL has %d placeholders, got %d args", dberr.ErrPlaceholderMismatch, placeholders, len(args)))
	}
	if placeholders < len(args) && !dbutil.HasTopLevelOrderBy(normalized, dialect) {
		return "", nil, WrapCountError(fmt.Errorf("%w: SQL has %d placeholders, got %d args", dberr.ErrPlaceholderMismatch, placeholders, len(args)))
	}
	if placeholders == 0 {
		return countSQL, nil, nil
	}
	countArgs := make([]any, placeholders)
	copy(countArgs, args[:placeholders])
	return countSQL, countArgs, nil
}

// BuildPageQueryParts 规范化 SQL 并构造分页数据查询、参数与起始偏移。
//
// 会校验分页参数、空 SQL、不支持的分页子句，用 dbutil.BuildPageQuery 追加分页
// 参数，并校验 dataSQL 的占位符数量等于 len(args)+len(pageArgs)。占位符不匹配
// 返回通过 WrapDataError 包装、且 errors.Is ErrPlaceholderMismatch 为真的错误。
// pageCount 依赖 COUNT 查询结果，调用方拿到 count 后可调用 ComputePage 计算。
func BuildPageQueryParts(sqlStr, dialect string, pageSize, pageCurrent int, args ...any) (dataSQL string, dataArgs []any, startNo int64, err error) {
	if err := ValidatePage(pageSize, pageCurrent); err != nil {
		return "", nil, 0, err
	}
	normalized, err := NormalizePageSQL(sqlStr, dialect)
	if err != nil {
		return "", nil, 0, err
	}
	return buildPageQueryParts(normalized, dialect, pageSize, pageCurrent, args...)
}

func buildPageQueryParts(normalized, dialect string, pageSize, pageCurrent int, args ...any) (string, []any, int64, error) {
	_, startNo, err := ComputePage(0, pageSize, pageCurrent)
	if err != nil {
		return "", nil, 0, err
	}
	dataSQL, pageArgs := dbutil.BuildPageQuery(normalized, dialect, startNo, pageSize)
	dataArgs := make([]any, 0, len(args)+len(pageArgs))
	dataArgs = append(dataArgs, args...)
	dataArgs = append(dataArgs, pageArgs...)
	if err := checkMixedPlaceholders(dataSQL, dialect); err != nil {
		return "", nil, 0, WrapDataError(wrapPlaceholderMismatch(dataSQL, dialect, len(dataArgs), err))
	}
	placeholders := dbutil.CountPlaceholders(dataSQL, dialect)
	if placeholders != len(dataArgs) {
		return "", nil, 0, WrapDataError(fmt.Errorf("%w: SQL has %d placeholders, got %d args", dberr.ErrPlaceholderMismatch, placeholders, len(dataArgs)))
	}
	return dataSQL, dataArgs, startNo, nil
}

// BuildCountAndPageQueries 在尚未执行 COUNT 查询前构造分页所需全部 SQL 与参数。
//
// 返回的 countSQL/countArgs 用于统计总数，dataSQL/dataArgs 用于数据查询，
// startNo 为当前页起始偏移。执行 COUNT 得到 count 后，调用方应调用
// ComputePage(count, pageSize, pageCurrent) 计算 pageCount 并在数据查询成功后
// 原子写回分页状态。该 helper 适合派生表计数型模块的默认分页路径。
func BuildCountAndPageQueries(sqlStr, dialect string, pageSize, pageCurrent int, args ...any) (countSQL string, countArgs []any, dataSQL string, dataArgs []any, startNo int64, err error) {
	if err := ValidatePage(pageSize, pageCurrent); err != nil {
		return "", nil, "", nil, 0, err
	}
	normalized, err := NormalizePageSQL(sqlStr, dialect)
	if err != nil {
		return "", nil, "", nil, 0, err
	}
	return preparePagedQueries(normalized, dialect, pageSize, pageCurrent, args...)
}

func preparePagedQueries(normalized, dialect string, pageSize, pageCurrent int, args ...any) (string, []any, string, []any, int64, error) {
	countSQL, countArgs, err := buildCountQueryArgs(normalized, dialect, args...)
	if err != nil {
		return "", nil, "", nil, 0, err
	}
	dataSQL, dataArgs, startNo, err := buildPageQueryParts(normalized, dialect, pageSize, pageCurrent, args...)
	if err != nil {
		return "", nil, "", nil, 0, err
	}
	return countSQL, countArgs, dataSQL, dataArgs, startNo, nil
}

// BuildCountAndPage 构造分页 SQL 并基于已知 count 计算 pageCount 与 startNo。
// 参数顺序中 count 位于 pageSize/pageCurrent 之前；若尚未执行 COUNT 查询，
// 请使用 BuildCountAndPageQueries 并随后调用 ComputePage。
func BuildCountAndPage(sqlStr, dialect string, count, pageSize, pageCurrent int, args ...any) (countSQL string, countArgs []any, dataSQL string, dataArgs []any, pageCount int, startNo int64, err error) {
	pageCount, startNo, err = ComputePage(count, pageSize, pageCurrent)
	if err != nil {
		return "", nil, "", nil, 0, 0, err
	}
	normalized, err := NormalizePageSQL(sqlStr, dialect)
	if err != nil {
		return "", nil, "", nil, 0, 0, err
	}
	countSQL, countArgs, dataSQL, dataArgs, _, err = preparePagedQueries(normalized, dialect, pageSize, pageCurrent, args...)
	if err != nil {
		return "", nil, "", nil, 0, 0, err
	}
	return countSQL, countArgs, dataSQL, dataArgs, pageCount, startNo, nil
}

// PoolConfig 数据库连接池配置，时间字段单位均为秒。
type PoolConfig struct {
	MaxIdleConns     int
	MaxOpenConns     int
	MaxLifetimeS     int
	ConnMaxIdleTimeS int
}

// ValidatePoolConfig 校验连接池配置，任一字段为负数或秒数转 Duration 溢出
// 返回 dberr.ErrInvalidPoolConfig。
func ValidatePoolConfig(cfg PoolConfig) error {
	if cfg.MaxIdleConns < 0 || cfg.MaxOpenConns < 0 || cfg.MaxLifetimeS < 0 || cfg.ConnMaxIdleTimeS < 0 {
		return dberr.ErrInvalidPoolConfig
	}
	if _, err := SecondsToDuration(cfg.MaxLifetimeS, dberr.ErrInvalidPoolConfig); err != nil {
		return err
	}
	if _, err := SecondsToDuration(cfg.ConnMaxIdleTimeS, dberr.ErrInvalidPoolConfig); err != nil {
		return err
	}
	return nil
}

// PoolConfigFrom 依次按 maxIdle、maxOpen、maxLifetime、connMaxIdle 秒构造 PoolConfig。
func PoolConfigFrom(maxIdle, maxOpen, maxLifetime, connMaxIdle int) PoolConfig {
	return PoolConfig{
		MaxIdleConns:     maxIdle,
		MaxOpenConns:     maxOpen,
		MaxLifetimeS:     maxLifetime,
		ConnMaxIdleTimeS: connMaxIdle,
	}
}

// ApplyPoolConfig 校验配置并应用到 *sql.DB。
//
// 保持“0 保留默认值”语义：只有字段 > 0 时才调用对应的 Set 方法，字段为 0 时
// 不修改底层 database/sql 默认设置。配置非法（负数或秒数转 Duration 溢出）返回
// dberr.ErrInvalidPoolConfig；db 为 nil 返回 dberr.ErrNilDB。
func ApplyPoolConfig(db *sql.DB, cfg PoolConfig) error {
	if err := ValidatePoolConfig(cfg); err != nil {
		return err
	}
	if db == nil {
		return dberr.ErrNilDB
	}
	// ValidatePoolConfig 已保证秒数可安全转换，这里不会失败。
	lifetime, _ := SecondsToDuration(cfg.MaxLifetimeS, dberr.ErrInvalidPoolConfig)
	idleTime, _ := SecondsToDuration(cfg.ConnMaxIdleTimeS, dberr.ErrInvalidPoolConfig)
	if cfg.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxLifetimeS > 0 {
		db.SetConnMaxLifetime(lifetime)
	}
	if cfg.ConnMaxIdleTimeS > 0 {
		db.SetConnMaxIdleTime(idleTime)
	}
	return nil
}

// DurationFromPB 将 protobuf Duration 安全转换为 time.Duration。
//
// nil 返回 (0, nil)，表示未配置；0 返回 (0, nil)。合法负值在 int64 纳秒范围内
// 原样返回，由调用方决定是否拒绝。protobuf 校验失败或换算结果超出
// [math.MinInt64, math.MaxInt64] 纳秒范围时返回包装了 dberr.ErrInvalidTimeout
// 的错误，避免 AsDuration 回绕。
func DurationFromPB(d *durationpb.Duration) (time.Duration, error) {
	if d == nil {
		return 0, nil
	}
	if err := d.CheckValid(); err != nil {
		return 0, dberr.ErrInvalidTimeout
	}
	seconds := d.GetSeconds()
	nanos := d.GetNanos()
	maxSeconds := int64(math.MaxInt64 / int64(time.Second))
	maxNanosPos := int32(math.MaxInt64 % int64(time.Second))
	maxNanosNeg := int32(-(math.MinInt64 % int64(time.Second)))
	if seconds < 0 || nanos < 0 {
		absSeconds := -seconds
		absNanos := -nanos
		if absSeconds > maxSeconds || (absSeconds == maxSeconds && absNanos > maxNanosNeg) {
			return 0, dberr.ErrInvalidTimeout
		}
	} else if seconds > maxSeconds || (seconds == maxSeconds && nanos > maxNanosPos) {
		return 0, dberr.ErrInvalidTimeout
	}
	return time.Duration(seconds)*time.Second + time.Duration(nanos), nil
}

// ResolveTimeouts 将配置中的连接/查询超时秒数安全转换为 time.Duration。
// 0 返回 0；负数或换算溢出返回 dberr.ErrInvalidTimeout，且出错时两个结果均为 0。
func ResolveTimeouts(connectS, queryS int) (connect, query time.Duration, err error) {
	connect, err = SecondsToDuration(connectS, dberr.ErrInvalidTimeout)
	if err != nil {
		return 0, 0, err
	}
	query, err = SecondsToDuration(queryS, dberr.ErrInvalidTimeout)
	if err != nil {
		return 0, 0, err
	}
	return connect, query, nil
}

// SecondsToDuration 将秒数转换为 time.Duration。
//
// seconds 为 0 返回 0；负数或乘法将超出 int64 纳秒范围时返回 errSentinel；
// errSentinel 为 nil 时使用 dberr.ErrInvalidTimeout。
func SecondsToDuration(seconds int, errSentinel error) (time.Duration, error) {
	if errSentinel == nil {
		errSentinel = dberr.ErrInvalidTimeout
	}
	if seconds < 0 {
		return 0, errSentinel
	}
	if seconds == 0 {
		return 0, nil
	}
	if int64(seconds) > math.MaxInt64/int64(time.Second) {
		return 0, errSentinel
	}
	return time.Duration(seconds) * time.Second, nil
}

// WrapCountError 统一包装 COUNT 查询错误，保留 errors.Is 语义。
func WrapCountError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("dbpls: count query: %w", err)
}

// WrapDataError 统一包装数据查询错误，保留 errors.Is 语义。
func WrapDataError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("dbpls: data query: %w", err)
}

// DefaultPingTimeout 默认 Ping 超时时间。
const DefaultPingTimeout = 5 * time.Second

// PingWithTimeout 使用带超时的 context 执行 db.PingContext。
//
// ctx 为 nil 返回 dberr.ErrNilContext；db 为 nil 返回 dberr.ErrNilDB。
// timeout <= 0 时使用 DefaultPingTimeout，而不是退化为无超时的 Background 等待，
// 避免连接异常时 Ping 无限阻塞。
func PingWithTimeout(ctx context.Context, db *sql.DB, timeout time.Duration) error {
	if ctx == nil {
		return dberr.ErrNilContext
	}
	if db == nil {
		return dberr.ErrNilDB
	}
	if timeout <= 0 {
		timeout = DefaultPingTimeout
	}
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return db.PingContext(pingCtx)
}

// Ping 使用 context.Background 与给定超时调用 PingWithTimeout。
// timeout <= 0 时同样使用 DefaultPingTimeout。
func Ping(db *sql.DB, timeout time.Duration) error {
	return PingWithTimeout(context.Background(), db, timeout)
}
