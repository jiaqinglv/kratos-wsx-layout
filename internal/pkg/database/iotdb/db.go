// Package iotdb 封装 Apache IoTDB 数据库连接、查询与分页等常用能力。
package iotdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	iotdbdriver "github.com/apache/iotdb-client-go/v2/database"
	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	"kratos-wsx-layout/internal/pkg/database/sqlscan"
)

// DataType 数据库类型。
type DataType string

const (
	// DB_IoTDB Apache IoTDB。
	DB_IoTDB DataType = "iotdb"
)

var (
	// ErrNilConfig 配置为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilConfig = dberr.ErrNilConfig
	// ErrNilDB IoTDB 数据库连接为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilDB = dberr.ErrNilDB
	// ErrNilContext context 为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilContext = dberr.ErrNilContext
	// ErrNilPage 分页参数为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilPage = dberr.ErrNilPage
	// ErrInvalidPageSize 分页大小非法，与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidPageSize = dberr.ErrInvalidPageSize
	// ErrInvalidPageCurrent 当前页码非法，与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidPageCurrent = dberr.ErrInvalidPageCurrent
	// ErrEmptySQL SQL 语句为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrEmptySQL = dberr.ErrEmptySQL
	// ErrNilDestination 查询结果接收对象为空或不是非 nil 指针，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilDestination = dberr.ErrNilDestination
	// ErrUnsupportedDBType 不支持的数据库类型，与 internal/dberr 中同义 sentinel 同一身份。
	ErrUnsupportedDBType = dberr.ErrUnsupportedDBType
	// ErrInvalidPoolConfig 连接池配置非法，与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidPoolConfig = dberr.ErrInvalidPoolConfig
	// ErrNilTransactionFunc 事务回调为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilTransactionFunc = dberr.ErrNilTransactionFunc
	// ErrTransactionUnsupported 当前数据库不支持事务，与 internal/dberr 中同义 sentinel 同一身份。
	ErrTransactionUnsupported = dberr.ErrTransactionUnsupported
	// ErrPlaceholderMismatch SQL 占位符数量与参数数量不匹配，与 internal/dberr 中同义 sentinel 同一身份。
	ErrPlaceholderMismatch = dberr.ErrPlaceholderMismatch
	// ErrParamCountMismatch 兼容别名，与 ErrPlaceholderMismatch 同一身份。
	ErrParamCountMismatch = dberr.ErrPlaceholderMismatch
	// ErrMixedPlaceholders SQL 混用位置/编号/命名占位符或混用命名与匿名参数，与 internal/dberr 中同义 sentinel 同一身份。
	ErrMixedPlaceholders = dberr.ErrMixedPlaceholders
	// ErrInvalidTimeout 超时配置为负数或换算溢出，与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidTimeout = dberr.ErrInvalidTimeout
	// ErrUnsupportedPagination 分页 SQL 包含不支持的顶层子句，与 internal/dberr 中同义 sentinel 同一身份。
	ErrUnsupportedPagination = dberr.ErrUnsupportedPagination
	// ErrInvalidCount 统计总数 count 为负数，与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidCount = dberr.ErrInvalidCount
	// ErrInvalidCountResult count 查询返回了非法结果（零行、多行、负数或溢出），与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidCountResult = dberr.ErrInvalidCountResult
	// ErrEmptyDSN 连接字符串为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrEmptyDSN = dberr.ErrEmptyDSN
	// ErrInvalidDSN IoTDB DSN 格式非法，与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidDSN = dberr.ErrInvalidDSN
	// ErrPageOffsetOverflow 分页偏移计算溢出 int64。
	ErrPageOffsetOverflow = sqlcontract.ErrPageOffsetOverflow
)

// ConnectConfig 连接设置。
//
// 注意：database/sql 连接池与 IoTDB v2 驱动内部的 SessionPool 是双层池。
// MaxOpenConns 为 0 表示不限制 database/sql 打开连接数（不调用
// SetMaxOpenConns），每个打开的连接又可能持有一个驱动内部 SessionPool，
// 因此生产环境建议显式设置上限。
type ConnectConfig struct {
	DataBaseType     string `json:"data_base_type"`       // 数据库类型
	DeviceName       string `json:"device_name"`          // 连接驱动
	DSN              string `json:"dsn"`                  // 连接字符串
	MaxIdleConns     int    `json:"max_idle_conns"`       // 空闲连接池中连接的最大数量；0 保留 database/sql 默认值（不调用 SetMaxIdleConns）
	MaxOpenConns     int    `json:"max_open_conns"`       // 打开数据库连接的最大数量；0 表示不限制（不调用 SetMaxOpenConns）
	MaxLifetimeS     int    `json:"max_lifetime_s"`       // 设置了连接可复用的最大时间-秒；0 不设置
	ConnMaxIdleTimeS int    `json:"conn_max_idle_time_s"` // 设置了连接可空闲的最长时间-秒；0 不设置
	ConnectTimeoutS  int    `json:"connect_timeout_s"`    // 连接超时-秒，0 时默认 5 秒
	QueryTimeoutS    int    `json:"query_timeout_s"`      // 查询超时-秒，0 表示不限制（Ping 仍使用默认 5 秒超时）
}

// IoTDBClient IoTDB 客户端。
//
// 注意：IoTDB v2 驱动在 Open（建立连接/获取 SessionPool 会话）、Fetch（读取
// 结果行）与 Close（释放结果集/连接）阶段可能无法及时响应 context 取消；
// context 超时与取消主要在 database/sql 排队以及驱动支持 ctx 的阶段生效。
// 此外上游驱动在部分错误路径（例如 ExecuteStatementWithContext 返回 nil
// response/statement 时继续访问字段）可能直接 panic，客户端对 Query/Exec/Ping
// 及结果扫描调用做了 recover 防护并转为返回 error，避免进程崩溃；这类驱动
// 缺陷仍无法保证连接状态或结果一致性。
type IoTDBClient struct {
	DataBase *sql.DB // database/sql 连接

	connectTimeout time.Duration
	queryTimeout   time.Duration
}

// PageData 分页数据。
type PageData struct {
	Count       int `json:"count"`        // 总数据量
	PageCount   int `json:"page_count"`   // 总页数
	PageSize    int `json:"page_size"`    // 页面大小
	PageCurrent int `json:"page_current"` // 当前页码
}

const iotdbDialect = "iotdb"

// parseTimeouts 使用 sqlcontract.ResolveTimeouts 将配置中的秒数安全转换为
// time.Duration，负数或乘法溢出返回 ErrInvalidTimeout。
// ConnectTimeoutS 为 0 时使用默认 5 秒超时；QueryTimeoutS 为 0 表示不限制。
func parseTimeouts(conf *ConnectConfig) (connectTimeout, queryTimeout time.Duration, err error) {
	connectTimeout, queryTimeout, err = sqlcontract.ResolveTimeouts(conf.ConnectTimeoutS, conf.QueryTimeoutS)
	if err != nil {
		return 0, 0, err
	}
	if connectTimeout <= 0 {
		connectTimeout = sqlcontract.DefaultPingTimeout
	}
	return connectTimeout, queryTimeout, nil
}

// NewIoTDBDb 创建一个 IoTDB 数据库连接。
//
// 使用默认驱动 "iotdb" 时会在 sql.Open 前校验 DSN（scheme、host、端口与
// 驱动参数），非法时返回包装了 ErrInvalidDSN 的错误。自定义 DeviceName 时
// 跳过驱动专属 DSN 校验，仅保留空 DSN 校验。连接池参数通过
// sqlcontract.PoolConfig/ApplyPoolConfig 在 Ping 之前设置。Ping 使用带默认
// 超时的 context 执行，失败时关闭连接并返回包装后的 "ping iotdb: ..." 错误。
//
// MaxOpenConns 为 0 时 database/sql 不限制打开连接数（保留默认值）；IoTDB v2
// 驱动内部还会为每个连接创建 SessionPool，形成双层池，建议显式限制 MaxOpenConns。
// MaxIdleConns 为 0 同样保留 database/sql 默认值，不会调用 SetMaxIdleConns(0)。
func NewIoTDBDb(conf *ConnectConfig) (*sql.DB, error) {
	if conf == nil {
		return nil, ErrNilConfig
	}
	poolCfg := sqlcontract.PoolConfigFrom(
		conf.MaxIdleConns,
		conf.MaxOpenConns,
		conf.MaxLifetimeS,
		conf.ConnMaxIdleTimeS,
	)
	if err := sqlcontract.ValidatePoolConfig(poolCfg); err != nil {
		return nil, err
	}
	connectTimeout, _, err := parseTimeouts(conf)
	if err != nil {
		return nil, err
	}

	dbType := DataType(conf.DataBaseType)
	if dbType == "" {
		dbType = DB_IoTDB
	}
	if dbType != DB_IoTDB {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedDBType, dbType)
	}
	if conf.DSN == "" {
		return nil, ErrEmptyDSN
	}

	driverName := conf.DeviceName
	if driverName == "" {
		driverName = "iotdb"
	}
	if driverName == "iotdb" {
		if err := validateIoTDBDSN(conf.DSN); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open(driverName, conf.DSN)
	if err != nil {
		return nil, err
	}

	if err := applyPoolConfig(db, poolCfg); err != nil {
		closeIoTDBWithRecover(db)
		return nil, err
	}

	if err := pingWithPanicRecovery(context.Background(), db, connectTimeout); err != nil {
		closeIoTDBWithRecover(db)
		return nil, fmt.Errorf("ping iotdb: %w", err)
	}
	return db, nil
}

// validateIoTDBDSN 校验默认 IoTDB 驱动的 DSN，包括 scheme、host、端口与参数。
// 校验失败返回包装了 ErrInvalidDSN 且保留底层错误链的错误。
//
// 仅允许驱动明确支持且本封装验证过的查询参数：fetch_size、time_zone、
// connect_retry_max、username、password；未知参数或非法 URL 转义会被拒绝，
// 避免配置拼写错误被静默忽略。host 支持逗号分隔的多个地址：驱动 ParseDSN
// 会拆分 Addr 并在建立连接时按顺序尝试，但已建立的连接不做运行时故障转移；
// 多地址主要用于连接阶段依次重试不同地址。
func validateIoTDBDSN(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDSN, err)
	}
	if !strings.EqualFold(u.Scheme, iotdbDialect) {
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidDSN, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: missing host", ErrInvalidDSN)
	}
	for _, addr := range strings.Split(u.Host, ",") {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			return fmt.Errorf("%w: invalid address %q", ErrInvalidDSN, addr)
		}
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum <= 0 || portNum > 65535 {
			return fmt.Errorf("%w: invalid port %q", ErrInvalidDSN, port)
		}
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return fmt.Errorf("%w: invalid query parameters: %w", ErrInvalidDSN, err)
	}
	keys := make([]string, 0, len(params))
	for key := range params {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		switch key {
		case "fetch_size", "time_zone", "connect_retry_max", "username", "password":
		default:
			return fmt.Errorf("%w: unknown query parameter %q", ErrInvalidDSN, key)
		}
	}
	opts, err := iotdbdriver.ParseDSN(dsn)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDSN, err)
	}
	if params.Has("fetch_size") && opts.PoolConfig.FetchSize <= 0 {
		return fmt.Errorf("%w: %w", ErrInvalidDSN, fmt.Errorf("fetch_size must be greater than 0, got %d", opts.PoolConfig.FetchSize))
	}
	if params.Has("connect_retry_max") && opts.PoolConfig.ConnectRetryMax < 0 {
		return fmt.Errorf("%w: %w", ErrInvalidDSN, fmt.Errorf("connect_retry_max must not be negative, got %d", opts.PoolConfig.ConnectRetryMax))
	}
	if tz := opts.PoolConfig.TimeZone; tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("%w: invalid time_zone %q: %w", ErrInvalidDSN, tz, err)
		}
	}
	return nil
}

// NewIoTDBClient 创建并封装 IoTDB 客户端。
func NewIoTDBClient(conf *ConnectConfig) (*IoTDBClient, error) {
	if conf == nil {
		return nil, ErrNilConfig
	}
	connectTimeout, queryTimeout, err := parseTimeouts(conf)
	if err != nil {
		return nil, err
	}
	db, err := NewIoTDBDb(conf)
	if err != nil {
		return nil, err
	}
	return &IoTDBClient{
		DataBase:       db,
		connectTimeout: connectTimeout,
		queryTimeout:   queryTimeout,
	}, nil
}

// DB 返回底层 *sql.DB，客户端或连接为空时返回 nil。
func (c *IoTDBClient) DB() *sql.DB {
	if c == nil {
		return nil
	}
	return c.DataBase
}

// newContext 基于传入 ctx 派生查询超时 context；若 c 配置了 queryTimeout，
// 则会取 ctx 与查询超时中更早的 deadline。
func (c *IoTDBClient) newContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.queryTimeout > 0 {
		return context.WithTimeout(ctx, c.queryTimeout)
	}
	return ctx, func() {}
}

// pingWithPanicRecovery 执行 sqlcontract.PingWithTimeout 并捕获上游驱动 panic。
// 若 ctx 已取消/超时则优先保留 ctx.Err() 错误链，同时附带 panic 信息。
func pingWithPanicRecovery(ctx context.Context, db *sql.DB, timeout time.Duration) (err error) {
	defer recoverIoTDBPanic(ctx, "ping", &err)
	return sqlcontract.PingWithTimeout(ctx, db, timeout)
}

// recoverIoTDBPanic 将驱动内部 panic 转为 error，写入 *errp；已有错误通过 errors.Join 保留。
func joinPanicError(err, panicErr error) error {
	if err != nil {
		return errors.Join(err, panicErr)
	}
	return panicErr
}

func recoverIoTDBPanic(ctx context.Context, op string, errp *error) {
	if r := recover(); r != nil {
		panicErr := iotdbPanicError(ctx, op, r)
		if errp != nil {
			*errp = joinPanicError(*errp, panicErr)
		}
	}
}

// joinRowsErr 在驱动 panic 路径上补全 rows.Err() 错误链，避免数据库/sql 在
// Next/Close 自动关闭结果集时触发的 panic 覆盖已记录的驱动行错误。
func joinRowsErr(err error, rows *sql.Rows) error {
	if rows == nil {
		return err
	}
	rowErr := rows.Err()
	if rowErr == nil || errors.Is(err, rowErr) {
		return err
	}
	return joinPanicError(err, rowErr)
}

// closeIoTDBWithRecover 关闭 db 并吞掉驱动 Close panic，用于构造失败清理路径。
func closeIoTDBWithRecover(db *sql.DB) {
	if db == nil {
		return
	}
	defer func() { _ = recover() }()
	_ = db.Close()
}

// iotdbPanicError 构造驱动 panic 错误；ctx 已有错误时通过 %w 保留其错误链。
func iotdbPanicError(ctx context.Context, op string, panicValue any) error {
	ctxErr := ctx.Err()
	panicErr, isErr := panicValue.(error)
	switch {
	case ctxErr != nil && isErr:
		return fmt.Errorf("dbpls: iotdb driver panic in %s: %w: %w", op, panicErr, ctxErr)
	case ctxErr != nil:
		return fmt.Errorf("dbpls: iotdb driver panic in %s: %v: %w", op, panicValue, ctxErr)
	case isErr:
		return fmt.Errorf("dbpls: iotdb driver panic in %s: %w", op, panicErr)
	default:
		return fmt.Errorf("dbpls: iotdb driver panic in %s: %v", op, panicValue)
	}
}

// maxIoTDBCountInt64 是 countByQuery 可安全转换为 int 的上界；独立为变量便于
// 在 64 位平台单测中覆盖溢出分支。
var maxIoTDBCountInt64 = int64(^uint(0) >> 1)

// iotdbCountArgsFilter 指向 iotdbCountArgsForSQL；独立为变量便于单测覆盖
// 参数归一化成功后的防御性过滤错误分支。
var iotdbCountArgsFilter = iotdbCountArgsForSQL

// applyPoolConfig 指向 sqlcontract.ApplyPoolConfig；独立为变量便于单测覆盖
// “已验证配置后应用连接池仍返回错误”的防御性清理分支。
var applyPoolConfig = sqlcontract.ApplyPoolConfig

func validatePageParams(pd any, page *PageData) error {
	if page == nil {
		return ErrNilPage
	}
	if !dbutil.ValidDestination(pd) {
		return ErrNilDestination
	}
	return sqlcontract.ValidatePage(page.PageSize, page.PageCurrent)
}

// prepareDataQuery 校验并规范化数据 SQL 与参数，并构造带分页参数的数据查询。
// 返回值中的 normalizedArgs 与数据查询使用同一份规范化参数，供流式计数复用。
// 所有数据阶段的 SQL/参数校验错误均通过 WrapDataError 包装。
func prepareDataQuery(sqlStr string, page *PageData, args []any) (normalized, dataSQL string, normalizedArgs, dataArgs []any, err error) {
	normalized, err = sqlcontract.NormalizePageSQL(sqlStr, iotdbDialect)
	if err != nil {
		return "", "", nil, nil, sqlcontract.WrapDataError(err)
	}
	normalizedArgs, err = normalizeIoTDBArgs(normalized, args)
	if err != nil {
		return "", "", nil, nil, sqlcontract.WrapDataError(err)
	}
	info := scanIoTDBPlaceholders(normalized)
	if info.numericSeen || len(info.named) > 0 {
		return "", "", nil, nil, sqlcontract.WrapDataError(iotdbMixedPlaceholderError(
			"SQL native or named placeholders cannot be combined with appended LIMIT ? OFFSET ? pagination placeholders"))
	}
	_, startNo, err := sqlcontract.ComputePage(0, page.PageSize, page.PageCurrent)
	if err != nil {
		return "", "", nil, nil, sqlcontract.WrapDataError(err)
	}
	dataSQL, pageArgs := dbutil.BuildPageQuery(normalized, iotdbDialect, startNo, page.PageSize)
	dataArgs = make([]any, 0, len(normalizedArgs)+len(pageArgs))
	dataArgs = append(dataArgs, normalizedArgs...)
	dataArgs = append(dataArgs, pageArgs...)
	return normalized, dataSQL, normalizedArgs, dataArgs, nil
}

// prepareCountSQL 校验并规范化调用方提供的 countSQL 与参数；错误由调用方按
// count 阶段包装为 WrapCountError。
func prepareCountSQL(sqlStr string, args []any) (string, []any, error) {
	normalized, err := sqlcontract.NormalizePageSQL(sqlStr, iotdbDialect)
	if err != nil {
		return "", nil, err
	}
	normalizedArgs, err := normalizeIoTDBArgs(normalized, args)
	if err != nil {
		return "", nil, err
	}
	info := scanIoTDBPlaceholders(normalized)
	if info.numericSeen || len(info.named) > 0 {
		// count 查询不追加分页占位符，允许原生/命名占位符；仅需参数归一化。
		_ = info
	}
	return normalized, normalizedArgs, nil
}

// queryScan 执行查询并将结果扫描到 dest。
func (c *IoTDBClient) queryScan(ctx context.Context, dest any, sqlStr string, args ...any) error {
	return c.queryScanWithOptions(ctx, dest, sqlStr, sqlscan.ScanOptions{}, args...)
}

// queryScanWithOptions 执行查询并将结果按 opts 扫描到 dest。
// 驱动在 QueryContext/行读取/Slow Close 内部触发 panic 时会被 recover 转为 error。
func (c *IoTDBClient) queryScanWithOptions(ctx context.Context, dest any, sqlStr string, opts sqlscan.ScanOptions, args ...any) (err error) {
	var rows *sql.Rows
	defer func() {
		if r := recover(); r != nil {
			err = joinRowsErr(err, rows)
			err = joinPanicError(err, iotdbPanicError(ctx, "query", r))
		}
	}()
	rows, err = c.DataBase.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return sqlscan.ScanRowsWithOptions(rows, dest, opts)
}

// countByStream 执行原查询并流式统计总行数，不扫描行内容。
// 统计前会剥离顶层 ORDER BY，避免对计数无意义的排序开销；若剥离后占位符
// 减少，会按剩余 SQL 重新截取/筛选参数，确保参数数量与 SQL 匹配。
//
// 注意：流式计数的真实成本与服务端结果集行数成正比，服务端仍需执行原查询
// 并传输所有匹配行；结果集很大时应优先使用 SelectByPageWithCount 提供高效
// 统计 SQL。IoTDB v2 驱动在 Fetch/Close 阶段可能无法及时响应 ctx 取消。
func (c *IoTDBClient) countByStream(ctx context.Context, sqlStr string, args []any) (count int, err error) {
	var rows *sql.Rows
	defer func() {
		if r := recover(); r != nil {
			err = joinRowsErr(err, rows)
			err = joinPanicError(err, iotdbPanicError(ctx, "query", r))
			count = 0
		}
	}()
	normalizedArgs, err := normalizeIoTDBArgs(sqlStr, args)
	if err != nil {
		return 0, err
	}
	sqlStr = dbutil.StripTopLevelOrderBy(sqlStr, iotdbDialect)
	countArgs, err := iotdbCountArgsFilter(sqlStr, normalizedArgs)
	if err != nil {
		return 0, err
	}
	rows, err = c.DataBase.QueryContext(ctx, sqlStr, countArgs...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	total := 0
	for rows.Next() {
		total++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return total, nil
}

// countByQuery 执行 countSQL 并扫描第一行作为总数。
// 使用 int64 扫描并校验非负与可转换为 int 的范围，避免数据库返回超大值时
// 静默截断或溢出。驱动 panic 同样转成 error 返回。
func (c *IoTDBClient) countByQuery(ctx context.Context, countSQL string, args []any) (count int, err error) {
	var rows *sql.Rows
	defer func() {
		if r := recover(); r != nil {
			count = 0
			err = joinRowsErr(err, rows)
			err = joinPanicError(err, iotdbPanicError(ctx, "query", r))
		}
	}()
	rows, err = c.DataBase.QueryContext(ctx, countSQL, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	if rows.Next() {
		var raw int64
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		if rows.Next() {
			return 0, fmt.Errorf("%w: count query returned more than one row", ErrInvalidCountResult)
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
		if raw < 0 {
			return 0, fmt.Errorf("%w: %w: count must not be negative, got %d", ErrInvalidCountResult, ErrInvalidCount, raw)
		}
		if raw > maxIoTDBCountInt64 {
			return 0, fmt.Errorf("%w: count %d overflows int", ErrInvalidCountResult, raw)
		}
		return int(raw), nil
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("%w: count query returned no rows", ErrInvalidCountResult)
}

// QuerySql 查询数据并扫描到 data。
func (c *IoTDBClient) QuerySql(data any, sqlStr string, values ...interface{}) error {
	return c.QuerySqlContext(context.Background(), data, sqlStr, values...)
}

// QuerySqlWithOptions 使用默认 Background context 查询，并按 opts 控制扫描行为。
// 例如 opts.StrictColumns=true 时结构体目标遇到未映射列会返回错误；默认
// QuerySql 保持忽略未知列的兼容行为。
func (c *IoTDBClient) QuerySqlWithOptions(data any, sqlStr string, opts sqlscan.ScanOptions, values ...interface{}) error {
	return c.QuerySqlWithOptionsContext(context.Background(), data, sqlStr, opts, values...)
}

// QuerySqlContext 使用 ctx 查询数据并扫描到 data。
// 若配置了 QueryTimeoutS，会在 ctx 基础上派生更早的 deadline。
// 入口按 IoTDB 驱动规则校验 SQL 占位符（?、$N、@name）与参数数量/命名，
// 不匹配返回 ErrPlaceholderMismatch，混用返回 ErrMixedPlaceholders（同时
// 保留 ErrPlaceholderMismatch 错误链）。
func (c *IoTDBClient) QuerySqlContext(ctx context.Context, data any, sqlStr string, values ...interface{}) error {
	return c.QuerySqlWithOptionsContext(ctx, data, sqlStr, sqlscan.ScanOptions{}, values...)
}

// QuerySqlWithOptionsContext 是带 context 与扫描选项的查询入口。
func (c *IoTDBClient) QuerySqlWithOptionsContext(ctx context.Context, data any, sqlStr string, opts sqlscan.ScanOptions, values ...interface{}) error {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if !dbutil.ValidDestination(data) {
		return ErrNilDestination
	}
	normalized, err := sqlcontract.NormalizeSQL(sqlStr, iotdbDialect)
	if err != nil {
		return err
	}
	normalizedValues, err := normalizeIoTDBArgs(normalized, values)
	if err != nil {
		return err
	}

	queryCtx, cancel := c.newContext(ctx)
	defer cancel()
	return c.queryScanWithOptions(queryCtx, data, normalized, opts, normalizedValues...)
}

// ExecSql 执行 SQL 语句。
func (c *IoTDBClient) ExecSql(sqlStr string, values ...interface{}) error {
	return c.ExecSqlContext(context.Background(), sqlStr, values...)
}

// ExecSqlContext 使用 ctx 执行 SQL 语句。
// 若配置了 QueryTimeoutS，会在 ctx 基础上派生更早的 deadline。
// 入口按 IoTDB 驱动规则校验 SQL 占位符与参数；驱动内部 panic 会转为 error。
func (c *IoTDBClient) ExecSqlContext(ctx context.Context, sqlStr string, values ...interface{}) (err error) {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	normalized, err := sqlcontract.NormalizeSQL(sqlStr, iotdbDialect)
	if err != nil {
		return err
	}
	normalizedValues, err := normalizeIoTDBArgs(normalized, values)
	if err != nil {
		return err
	}

	queryCtx, cancel := c.newContext(ctx)
	defer cancel()
	defer recoverIoTDBPanic(queryCtx, "exec", &err)
	_, err = c.DataBase.ExecContext(queryCtx, normalized, normalizedValues...)
	return err
}

// Ping 使用 Background context 检查连接。
func (c *IoTDBClient) Ping() error {
	return c.PingContext(context.Background())
}

// PingContext 使用 ctx 检查连接。
// 统一使用 ConnectTimeoutS 语义（与 NewIoTDBDb 的连接建立 Ping 一致）：
// 未配置或非正数时使用默认 5 秒超时，QueryTimeoutS 不影响 Ping 超时。
// 驱动内部 panic 会转为 error。
func (c *IoTDBClient) PingContext(ctx context.Context) error {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	return pingWithPanicRecovery(ctx, c.DataBase, c.connectTimeout)
}

// SelectByPage 分页查询，通过流式遍历原查询统计总行数。
func (c *IoTDBClient) SelectByPage(sqlStr string, pd any, page *PageData, where ...interface{}) error {
	return c.SelectByPageContext(context.Background(), sqlStr, pd, page, where...)
}

// SelectByPageContext 使用 ctx 分页查询，通过流式遍历原查询统计总行数。
//
// 入口使用 sqlcontract.NormalizePageSQL 校验空 SQL 与分页/锁定子句，并按
// IoTDB 驱动占位符规则校验参数；数据处理阶段错误（空 SQL、不支持子句、
// 占位符不匹配、偏移溢出等）包装为 "dbpls: data query:"，count 阶段错误
// 包装为 "dbpls: count query:"。count 与 data 两个阶段各自从 ctx 派生独立
// 的查询超时 context；PageData 仅在 data 查询成功后原子写回。
//
// 注意：流式计数会完整遍历原查询结果集，成本与行数成正比；IoTDB v2 驱动在
// Open/Fetch/Close 阶段可能无法响应 ctx 取消，且可能触发内部 panic（已 recover）。
func (c *IoTDBClient) SelectByPageContext(ctx context.Context, sqlStr string, pd any, page *PageData, where ...interface{}) error {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if err := validatePageParams(pd, page); err != nil {
		return err
	}
	normalized, dataSQL, normalizedWhere, dataArgs, err := prepareDataQuery(sqlStr, page, where)
	if err != nil {
		return err
	}

	countCtx, cancelCount := c.newContext(ctx)
	count, err := c.countByStream(countCtx, normalized, normalizedWhere)
	cancelCount()
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}

	// 页面参数与偏移已在前面校验，count 非负，此处 ComputePage 不会失败。
	pageCount, _, _ := sqlcontract.ComputePage(count, page.PageSize, page.PageCurrent)

	dataCtx, cancelData := c.newContext(ctx)
	defer cancelData()
	if err := c.queryScan(dataCtx, pd, dataSQL, dataArgs...); err != nil {
		return sqlcontract.WrapDataError(err)
	}

	page.Count = count
	page.PageCount = pageCount
	return nil
}

// SelectByPageWithCount 使用调用方提供的 countSQL 统计总数后分页查询。
// where 同时用于 countSQL 与数据查询，两处占位符数量都必须严格与 len(where)
// 一致，否则返回共享的 ErrPlaceholderMismatch（别名 ErrParamCountMismatch）。
// 数据段错误包装为 "dbpls: data query:"，countSQL 校验或执行错误包装为
// "dbpls: count query:"。若两处参数不同请使用 SelectByPageWithCountArgs。
func (c *IoTDBClient) SelectByPageWithCount(sqlStr, countSQL string, pd any, page *PageData, where ...interface{}) error {
	return c.SelectByPageWithCountContext(context.Background(), sqlStr, countSQL, pd, page, where...)
}

// SelectByPageWithCountContext 使用 ctx 与调用方提供的 countSQL 统计总数后分页查询。
// count 与 data 两个阶段各自从 ctx 派生独立的查询超时 context。
// PageData 仅在 data 查询成功后原子写回；错误分别包装为
// "dbpls: count query:" 与 "dbpls: data query:"。
func (c *IoTDBClient) SelectByPageWithCountContext(ctx context.Context, sqlStr, countSQL string, pd any, page *PageData, where ...interface{}) error {
	return c.SelectByPageWithCountArgsContext(ctx, sqlStr, countSQL, where, where, pd, page)
}

// SelectByPageWithCountArgs 使用调用方提供的 countSQL 统计总数后分页查询，
// 允许 countSQL 与数据查询使用不同的参数列表。两处占位符数量分别与对应参数
// 数量严格校验，不匹配返回共享的 ErrPlaceholderMismatch（别名 ErrParamCountMismatch）。
// 该方法使用 context.Background()，需要自定义 context 请使用
// SelectByPageWithCountArgsContext。
func (c *IoTDBClient) SelectByPageWithCountArgs(sqlStr, countSQL string, countArgs, dataArgs []any, pd any, page *PageData) error {
	return c.SelectByPageWithCountArgsContext(context.Background(), sqlStr, countSQL, countArgs, dataArgs, pd, page)
}

// SelectByPageWithCountArgsContext 使用 ctx 与调用方提供的 countSQL 统计总数后分页查询，
// 允许 countSQL 与数据查询使用不同的参数列表。
//
// 数据 SQL 与 countSQL 都会经过 sqlcontract.NormalizePageSQL/CheckUnsupportedPageClauses
// 校验空 SQL 及不支持的分页/锁定子句，并按 IoTDB 驱动占位符规则严格校验参数。
// 数据阶段校验错误包装为 "dbpls: data query:"；countSQL 校验错误（空 SQL、不支持
// 子句、占位符不匹配）与执行错误包装为 "dbpls: count query:"。count 与 data 阶段
// 各自从 ctx 派生独立的超时 context；PageData 仅在 data 查询成功后原子写回。
func (c *IoTDBClient) SelectByPageWithCountArgsContext(ctx context.Context, sqlStr, countSQL string, countArgs, dataArgs []any, pd any, page *PageData) error {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if err := validatePageParams(pd, page); err != nil {
		return err
	}
	_, dataSQL, _, args, err := prepareDataQuery(sqlStr, page, dataArgs)
	if err != nil {
		return err
	}
	normalizedCount, normalizedCountArgs, err := prepareCountSQL(countSQL, countArgs)
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}

	countCtx, cancelCount := c.newContext(ctx)
	count, err := c.countByQuery(countCtx, normalizedCount, normalizedCountArgs)
	cancelCount()
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}

	// 页面参数与偏移已在前面校验，count 非负，此处 ComputePage 不会失败。
	pageCount, _, _ := sqlcontract.ComputePage(count, page.PageSize, page.PageCurrent)

	dataCtx, cancelData := c.newContext(ctx)
	defer cancelData()
	if err := c.queryScan(dataCtx, pd, dataSQL, args...); err != nil {
		return sqlcontract.WrapDataError(err)
	}

	page.Count = count
	page.PageCount = pageCount
	return nil
}

// ExecTrans 在事务中执行单条 SQL。IoTDB 不支持事务。
// 入口与 QuerySql/ExecSql 一致：先校验连接、SQL 规范化（空 SQL 返回
// ErrEmptySQL）及占位符/参数匹配，再进行返回 ErrTransactionUnsupported。
func (c *IoTDBClient) ExecTrans(sqlStr string, values ...interface{}) error {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	normalized, err := sqlcontract.NormalizeSQL(sqlStr, iotdbDialect)
	if err != nil {
		return err
	}
	if _, err := normalizeIoTDBArgs(normalized, values); err != nil {
		return err
	}
	return ErrTransactionUnsupported
}

// Transaction 在事务中执行自定义操作。IoTDB 不支持事务。
func (c *IoTDBClient) Transaction(fn func(tx *sql.Tx) error) error {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	if fn == nil {
		return ErrNilTransactionFunc
	}
	return ErrTransactionUnsupported
}

// Close 关闭连接。客户端或连接为空时返回 ErrNilDB；底层 *sql.DB 重复关闭
// 是安全的（后续调用返回 nil）。若驱动 Close 路径触发 panic，会被 recover
// 转为返回 error。
func (c *IoTDBClient) Close() (err error) {
	if c == nil || c.DataBase == nil {
		return ErrNilDB
	}
	defer recoverIoTDBPanic(context.Background(), "close", &err)
	return c.DataBase.Close()
}
