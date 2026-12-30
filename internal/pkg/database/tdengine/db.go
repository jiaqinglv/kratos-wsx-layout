// Package dbpls 封装 TDengine 数据库连接、查询与分页等常用能力。
package tdengine

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	"kratos-wsx-layout/internal/pkg/database/sqlscan"
	_ "github.com/taosdata/driver-go/v3/taosRestful"
	_ "github.com/taosdata/driver-go/v3/taosWS"
)

// DataType 数据库类型。
type DataType string

const (
	// DB_TDengine TDengine 数据库类型。
	DB_TDengine DataType = "tdengine"
)

const (
	defaultDeviceName     = "taosWS"
	dialectName           = "tdengine"
	defaultConnectTimeout = sqlcontract.DefaultPingTimeout
	serverVersionProbeSQL = "SELECT SERVER_VERSION()"
)

// openTDengineDB 是 sql.Open 的可替换 seam，便于单测观测传入驱动的最终 DSN
// （例如 taosWS 超时注入/保留结果）。生产代码使用 sql.Open。
var openTDengineDB = sql.Open

var (
	// ErrNilConfig 配置为空，与 internal/dberr 中同义 sentinel 同一身份。
	ErrNilConfig = dberr.ErrNilConfig
	// ErrNilDB TDengine 数据库连接为空。
	ErrNilDB = dberr.ErrNilDB
	// ErrNilPage 分页参数为空。
	ErrNilPage = dberr.ErrNilPage
	// ErrInvalidPageSize 分页大小非法。
	ErrInvalidPageSize = dberr.ErrInvalidPageSize
	// ErrInvalidPageCurrent 当前页码非法。
	ErrInvalidPageCurrent = dberr.ErrInvalidPageCurrent
	// ErrEmptySQL SQL 语句为空。
	ErrEmptySQL = dberr.ErrEmptySQL
	// ErrNilDestination 查询结果接收对象为空或不是非 nil 指针。
	ErrNilDestination = dberr.ErrNilDestination
	// ErrUnsupportedDBType 不支持的数据库类型。
	ErrUnsupportedDBType = dberr.ErrUnsupportedDBType
	// ErrInvalidPoolConfig 连接池配置非法。
	ErrInvalidPoolConfig = dberr.ErrInvalidPoolConfig
	// ErrNilTransactionFunc 事务回调为空。
	ErrNilTransactionFunc = dberr.ErrNilTransactionFunc
	// ErrTransactionUnsupported 当前数据库不支持事务。
	ErrTransactionUnsupported = dberr.ErrTransactionUnsupported
	// ErrPlaceholderMismatch SQL 占位符数量与参数数量不匹配。
	ErrPlaceholderMismatch = dberr.ErrPlaceholderMismatch
	// ErrParamCountMismatch 兼容别名，与 ErrPlaceholderMismatch 以及 internal/dberr 同义 sentinel 同一身份。
	ErrParamCountMismatch = dberr.ErrPlaceholderMismatch
	// ErrUnsupportedPagination 分页 SQL 包含不支持的顶层子句。
	ErrUnsupportedPagination = dberr.ErrUnsupportedPagination
	// ErrNilContext 上下文为空。
	ErrNilContext = dberr.ErrNilContext
	// ErrInvalidTimeout 超时配置为负数或溢出。
	ErrInvalidTimeout = dberr.ErrInvalidTimeout
	// ErrInvalidCount 统计总数 count 为负数；与 internal/dberr 中同义 sentinel 同一身份。
	ErrInvalidCount = dberr.ErrInvalidCount
	// ErrInvalidCountResult COUNT 查询返回了非法结果（零行、负值或多行）。
	ErrInvalidCountResult = dberr.ErrInvalidCountResult
	// ErrMixedPlaceholders SQL 混用原生编号占位符与 ? 占位符。
	ErrMixedPlaceholders = dberr.ErrMixedPlaceholders
	// ErrEmptyDSN 连接字符串为空。
	ErrEmptyDSN = dberr.ErrEmptyDSN
	// ErrInvalidDSN 连接字符串格式非法。
	ErrInvalidDSN = dberr.ErrInvalidDSN
	// ErrPageOffsetOverflow 分页偏移计算溢出 int64。
	ErrPageOffsetOverflow = sqlcontract.ErrPageOffsetOverflow
)

// ConnectConfig 连接设置。
type ConnectConfig struct {
	DataBaseType     string `json:"data_base_type"`       // 数据库类型，留空默认 tdengine
	DeviceName       string `json:"device_name"`          // 连接驱动，留空默认 taosWS
	DSN              string `json:"dsn"`                  // 连接字符串
	MaxIdleConns     int    `json:"max_idle_conns"`       // 设置空闲连接池中连接的最大数量
	MaxOpenConns     int    `json:"max_open_conns"`       // 设置打开数据库连接的最大数量
	MaxLifetimeS     int    `json:"max_lifetime_s"`       // 设置了连接可复用的最大时间-秒
	ConnMaxIdleTimeS int    `json:"conn_max_idle_time_s"` // 连接空闲时间-秒
	ConnectTimeoutS  int    `json:"connect_timeout_s"`    // 连接/Ping 超时-秒，0 时默认 5 秒；taosWS 未配置 QueryTimeoutS 时注入 read/writeTimeout
	QueryTimeoutS    int    `json:"query_timeout_s"`      // 查询超时-秒，0 表示不额外派生查询超时；taosWS 会注入 read/writeTimeout
	SkipPing         bool   `json:"skip_ping"`            // 跳过连接时的 Ping 探测
}

// TDengineClient TDengine 客户端。
//
// 注意：
//   - DataBase 字段仅为向后兼容保留，直接操作底层 *sql.DB 会绕过本封装的 SQL 方言规范化、
//     参数绑定/转义、超时控制与所有权管理；存在参数注入与资源泄漏风险，推荐使用客户端方法。
//   - taosWS/taosSql 等内置驱动对 context 取消/超时的响应取决于驱动自身实现：在途网络 I/O
//     （例如 Query/Exec 的读写或 Close 阶段）可能无法被 ctx 立即中断，超时只是尽力而为；
//     fake driver 单元测试无法验证真实驱动的取消行为。
//   - taosWS 驱动在 Query/Exec/Ping 中忽略 context，因此构造连接时本封装会把
//     ConnectTimeoutS 注入 DSN 的 writeTimeout，把 QueryTimeoutS（未配置时回退为
//     ConnectTimeoutS，默认 5 秒）注入 readTimeout，以约束驱动真实读写阻塞；若 DSN 已
//     显式配置对应参数则保留用户值不覆盖。两参数均为 Go duration 字符串（如 "5s"）。
//   - taosRestful 的 Ping 为空操作，因此 NewTDengineDb/NewTDengineClient/PingContext 会对
//     内置驱动（taosWS/taosRestful/taosSql）额外执行 SELECT SERVER_VERSION() 轻量查询探针
//     以尽早发现连接问题；SkipPing 可跳过构造期探测。taosSql 驱动同样无法被 ctx 中断在途 I/O。
//   - taosRestful 允许 interpolateParams=false，但驱动在带参数查询时返回 driver.ErrSkip 且
//     未实现服务端 Prepare，因此绕过本封装直接使用 DataBase 带参查询会失败；本封装始终先
//     通过 BindParams 内联参数并以无参 SQL 查询，不受该限制影响。
type TDengineClient struct {
	// DataBase database/sql 连接。仅兼容保留；直接使用会绕过绑定与超时保护。
	DataBase *sql.DB

	queryTimeout   time.Duration
	connectTimeout time.Duration
	driverName     string
	ownsDB         bool
}

// PageData 分页数据。
type PageData struct {
	Count       int `json:"count"`        // 总数据量
	PageCount   int `json:"page_count"`   // 总页数
	PageSize    int `json:"page_size"`    // 页面大小
	PageCurrent int `json:"page_current"` // 当前页码
}

// tdengineDriver 校验数据库类型并返回底层驱动名。
func tdengineDriver(dataBaseType, deviceName string) (string, error) {
	dt := DataType(dataBaseType)
	if dt == "" {
		dt = DB_TDengine
	}
	if dt != DB_TDengine {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedDBType, dt)
	}
	if deviceName == "" {
		deviceName = defaultDeviceName
	}
	return deviceName, nil
}

// PingWithProbe 使用同一个带超时的 probeCtx 执行 Ping，并对内置驱动
// （taosWS/taosRestful/taosSql）追加 SELECT SERVER_VERSION() 轻量查询探针：
// taosRestful 的 Ping 为空操作，taosWS/taosSql 的 Ping 也不验证查询通路。
// timeout <= 0 时使用 sqlcontract.DefaultPingTimeout（5 秒）；Ping 与查询探针共享同一
// probeCtx，不会重复计算超时。ctx 为 nil 返回 ErrNilContext，db 为 nil 返回 ErrNilDB。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 中断在途 I/O，超时依赖 taosWS DSN 注入的
// readTimeout/writeTimeout 兜底，仅靠 ctx 取消是尽力而为。
func PingWithProbe(ctx context.Context, db *sql.DB, driverName string, timeout time.Duration) error {
	if ctx == nil {
		return ErrNilContext
	}
	if db == nil {
		return ErrNilDB
	}
	if timeout <= 0 {
		timeout = sqlcontract.DefaultPingTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := db.PingContext(probeCtx); err != nil {
		return err
	}
	if !isTDengineDriver(driverName) {
		return nil
	}
	rows, err := db.QueryContext(probeCtx, serverVersionProbeSQL)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// newTDengineDb 创建连接并返回底层驱动名、查询超时与连接超时。
func newTDengineDb(conf *ConnectConfig) (*sql.DB, string, time.Duration, time.Duration, error) {
	if conf == nil {
		return nil, "", 0, 0, ErrNilConfig
	}
	poolCfg := sqlcontract.PoolConfig{
		MaxIdleConns:     conf.MaxIdleConns,
		MaxOpenConns:     conf.MaxOpenConns,
		MaxLifetimeS:     conf.MaxLifetimeS,
		ConnMaxIdleTimeS: conf.ConnMaxIdleTimeS,
	}
	if err := sqlcontract.ValidatePoolConfig(poolCfg); err != nil {
		return nil, "", 0, 0, err
	}
	queryTimeout, err := sqlcontract.SecondsToDuration(conf.QueryTimeoutS, ErrInvalidTimeout)
	if err != nil {
		return nil, "", 0, 0, err
	}
	connectTimeout, err := sqlcontract.SecondsToDuration(conf.ConnectTimeoutS, ErrInvalidTimeout)
	if err != nil {
		return nil, "", 0, 0, err
	}
	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}

	driverName, err := tdengineDriver(conf.DataBaseType, conf.DeviceName)
	if err != nil {
		return nil, "", 0, 0, err
	}
	if err := validateDSN(driverName, conf.DSN); err != nil {
		return nil, "", 0, 0, err
	}
	dsn := conf.DSN
	if driverName == defaultDeviceName {
		dsn = injectTaosWSDSNTimeouts(dsn, connectTimeout, queryTimeout)
	}

	db, err := openTDengineDB(driverName, dsn)
	if err != nil {
		return nil, "", 0, 0, err
	}
	// 先设置连接池参数，再执行可能建立连接的 Ping。
	// poolCfg 已在前面通过 ValidatePoolConfig 校验，ApplyPoolConfig 不会再次失败。
	_ = sqlcontract.ApplyPoolConfig(db, poolCfg)

	if !conf.SkipPing {
		if err := PingWithProbe(context.Background(), db, driverName, connectTimeout); err != nil {
			_ = db.Close()
			return nil, "", 0, 0, fmt.Errorf("ping database: %w", err)
		}
	}

	return db, driverName, queryTimeout, connectTimeout, nil
}

// NewTDengineDb 创建一个 TDengine 数据库连接。
// 连接池参数在 Ping 之前设置；默认 Ping 使用 ConnectTimeoutS（0 时默认 5 秒）。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func NewTDengineDb(conf *ConnectConfig) (*sql.DB, error) {
	db, _, _, _, err := newTDengineDb(conf)
	if err != nil {
		return nil, err
	}
	return db, nil
}

// NewTDengineClient 创建并封装 TDengine 客户端，客户端拥有底层 *sql.DB 并在 Close 时关闭。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func NewTDengineClient(conf *ConnectConfig) (*TDengineClient, error) {
	db, driverName, queryTimeout, connectTimeout, err := newTDengineDb(conf)
	if err != nil {
		return nil, err
	}
	return &TDengineClient{
		DataBase:       db,
		queryTimeout:   queryTimeout,
		connectTimeout: connectTimeout,
		driverName:     driverName,
		ownsDB:         true,
	}, nil
}

// ClientOption 配置通过 NewTDengineClientWithDB 创建的外部连接客户端。
type ClientOption func(*TDengineClient)

// WithOwnsDB 设置客户端是否拥有底层 *sql.DB（拥有时 Close 会关闭连接，默认不拥有）。
func WithOwnsDB(owns bool) ClientOption {
	return func(tc *TDengineClient) {
		tc.ownsDB = owns
	}
}

// WithDriverName 设置客户端记录的驱动名，用于 PingContext 的查询探针判断。
// 允许传入自定义驱动名（包括空字符串）：只有内置驱动名 taosWS/taosRestful/taosSql
// 会追加 SELECT SERVER_VERSION() 探针，自定义驱动仅执行标准 Ping。
func WithDriverName(driverName string) ClientOption {
	return func(tc *TDengineClient) {
		tc.driverName = driverName
	}
}

// WithQueryTimeout 设置客户端查询超时（<=0 表示不额外设置超时）。
func WithQueryTimeout(timeout time.Duration) ClientOption {
	return func(tc *TDengineClient) {
		tc.queryTimeout = timeout
	}
}

// WithConnectTimeout 设置客户端连接/Ping 超时（<=0 时 PingContext 回退到默认 5 秒）。
func WithConnectTimeout(timeout time.Duration) ClientOption {
	return func(tc *TDengineClient) {
		tc.connectTimeout = timeout
	}
}

// NewTDengineClientWithDB 使用已有 *sql.DB 创建客户端。
// 默认不拥有该 *sql.DB，Close 不会关闭底层连接；可通过 WithOwnsDB(true) 或
// NewTDengineClientWithDBOwned 显式接管所有权。可通过 ClientOption 记录 driverName/queryTimeout。
func NewTDengineClientWithDB(db *sql.DB, opts ...ClientOption) *TDengineClient {
	tc := &TDengineClient{DataBase: db}
	for _, opt := range opts {
		opt(tc)
	}
	return tc
}

// NewTDengineClientWithDBOwned 使用已有 *sql.DB 创建客户端并接管所有权，Close 会关闭底层连接。
// 其余选项可通过 opts 传入（默认先设置 WithOwnsDB(true)，后续选项可覆盖）。
func NewTDengineClientWithDBOwned(db *sql.DB, opts ...ClientOption) *TDengineClient {
	all := make([]ClientOption, 0, len(opts)+1)
	all = append(all, WithOwnsDB(true))
	all = append(all, opts...)
	return NewTDengineClientWithDB(db, all...)
}

// DB 返回底层 *sql.DB。
func (tc *TDengineClient) DB() *sql.DB {
	if tc == nil {
		return nil
	}
	return tc.DataBase
}

// withTimeout 在配置了查询超时时为上下文添加超时。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if tc != nil && tc.queryTimeout > 0 {
		return context.WithTimeout(ctx, tc.queryTimeout)
	}
	return ctx, func() {}
}

// queryScan 执行已绑定参数的查询并将结果扫描到 dest，确保 rows 被关闭。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) queryScan(ctx context.Context, dest any, sqlStr string) error {
	rows, err := tc.DataBase.QueryContext(ctx, sqlStr)
	if err != nil {
		return err
	}
	defer rows.Close()
	return sqlscan.ScanRows(rows, dest)
}

// queryCount 执行已绑定参数的 count 查询并扫描第一行，要求结果恰好为单行非负整数。
// 零行、多行与负值均包装 ErrInvalidCountResult；负值与多行同时保留 ErrInvalidCount
// 错误链，便于跨包 errors.Is 兼容。注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) queryCount(ctx context.Context, sqlStr string) (int, error) {
	rows, err := tc.DataBase.QueryContext(ctx, sqlStr)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%w: count query returned no rows", ErrInvalidCountResult)
	}
	count := 0
	if err := rows.Scan(&count); err != nil {
		return 0, err
	}
	if rows.Next() {
		return 0, fmt.Errorf("%w: %w: count query returned multiple rows", ErrInvalidCountResult, ErrInvalidCount)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if count < 0 {
		return 0, fmt.Errorf("%w: %w: count query returned negative value %d", ErrInvalidCountResult, ErrInvalidCount, count)
	}
	return count, nil
}

// QuerySql 查询数据并扫描到 data。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) QuerySql(data any, sqlStr string, values ...interface{}) error {
	return tc.QuerySqlContext(context.Background(), data, sqlStr, values...)
}

// QuerySqlContext 使用上下文查询数据并扫描到 data。
// 配置 QueryTimeoutS 时会在 ctx 基础上派生更早的 deadline，但 taosWS/taosSql 驱动
// 可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) QuerySqlContext(ctx context.Context, data any, sqlStr string, values ...interface{}) error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if !dbutil.ValidDestination(data) {
		return ErrNilDestination
	}
	sqlStr = dbutil.NormalizeSQLWithDialect(sqlStr, dialectName)
	if sqlStr == "" {
		return ErrEmptySQL
	}
	boundSQL, err := BindParams(sqlStr, values...)
	if err != nil {
		return err
	}
	ctx, cancel := tc.withTimeout(ctx)
	defer cancel()
	return tc.queryScan(ctx, data, boundSQL)
}

// ExecSql 执行 SQL 语句。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) ExecSql(sqlStr string, values ...interface{}) error {
	_, err := tc.ExecSqlResult(sqlStr, values...)
	return err
}

// ExecSqlContext 使用上下文执行 SQL 语句。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) ExecSqlContext(ctx context.Context, sqlStr string, values ...interface{}) error {
	_, err := tc.ExecSqlResultContext(ctx, sqlStr, values...)
	return err
}

// ExecSqlResult 执行 SQL 语句并返回 sql.Result。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) ExecSqlResult(sqlStr string, values ...interface{}) (sql.Result, error) {
	return tc.ExecSqlResultContext(context.Background(), sqlStr, values...)
}

// ExecSqlResultContext 使用上下文执行 SQL 语句并返回 sql.Result。
// 配置 QueryTimeoutS 时会在 ctx 基础上派生更早的 deadline，但 taosWS/taosSql 驱动
// 可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) ExecSqlResultContext(ctx context.Context, sqlStr string, values ...interface{}) (sql.Result, error) {
	if tc == nil || tc.DataBase == nil {
		return nil, ErrNilDB
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	sqlStr = dbutil.NormalizeSQLWithDialect(sqlStr, dialectName)
	if sqlStr == "" {
		return nil, ErrEmptySQL
	}
	boundSQL, err := BindParams(sqlStr, values...)
	if err != nil {
		return nil, err
	}
	ctx, cancel := tc.withTimeout(ctx)
	defer cancel()
	return tc.DataBase.ExecContext(ctx, boundSQL)
}

func validatePageTarget(pd any, page *PageData) error {
	if page == nil {
		return ErrNilPage
	}
	if !dbutil.ValidDestination(pd) {
		return ErrNilDestination
	}
	return sqlcontract.ValidatePage(page.PageSize, page.PageCurrent)
}

// SelectByPage 分页查询，sqlStr 要执行的SQL语句，pd 接收查询结果，page 页面数据，where 占位符参数。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) SelectByPage(sqlStr string, pd any, page *PageData, where ...interface{}) error {
	return tc.SelectByPageContext(context.Background(), sqlStr, pd, page, where...)
}

// SelectByPageContext 使用上下文分页查询。
//
// 使用 sqlcontract 规范化 SQL、拒绝顶层 LIMIT/OFFSET/UNION/PARTITION BY 等不支持子句，
// 并通过 BuildCountAndPageQueries 校验占位符与构造 count/data 查询。COUNT 与数据查询
// 阶段各自从调用方 ctx 派生独立的 QueryTimeoutS 超时，避免 count 阶段消耗 data deadline。
// 仅在数据查询与扫描成功后原子写回 page.Count/PageCount；COUNT 结果必须为单行非负值。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) SelectByPageContext(ctx context.Context, sqlStr string, pd any, page *PageData, where ...interface{}) error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if err := validatePageTarget(pd, page); err != nil {
		return err
	}
	normalized, err := sqlcontract.NormalizePageSQL(sqlStr, dialectName, "UNION", "PARTITION BY")
	if err != nil {
		return err
	}
	countSQL, countArgs, dataSQL, dataArgs, _, err := sqlcontract.BuildCountAndPageQueries(
		normalized, dialectName, page.PageSize, page.PageCurrent, where...,
	)
	if err != nil {
		return err
	}
	return tc.runPagination(ctx, countSQL, countArgs, dataSQL, dataArgs, pd, page)
}

// SelectByPageWithCount 使用自定义 countSQL 统计总数后分页查询。
// where 同时用于数据查询与 countSQL，因此要求两者占位符数量都与 len(where) 一致，
// 不再静默截断 where。若 count 与 data 参数不同，请使用 SelectByPageWithCountArgs。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) SelectByPageWithCount(sqlStr, countSQL string, pd any, page *PageData, where ...interface{}) error {
	return tc.SelectByPageWithCountContext(context.Background(), sqlStr, countSQL, pd, page, where...)
}

// SelectByPageWithCountContext 使用上下文与自定义 countSQL 统计总数后分页查询。
// where 同时用于数据查询与 countSQL，要求 countSQL 占位符数量与 len(where) 一致。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) SelectByPageWithCountContext(ctx context.Context, sqlStr, countSQL string, pd any, page *PageData, where ...interface{}) error {
	return tc.selectByPageWithCount(ctx, sqlStr, countSQL, where, where, pd, page)
}

// SelectByPageWithCountArgs 使用自定义 countSQL 与独立参数统计总数后分页查询。
// countArgs 仅用于 countSQL，dataArgs 仅用于数据查询（分页参数自动追加）。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) SelectByPageWithCountArgs(sqlStr, countSQL string, countArgs, dataArgs []interface{}, pd any, page *PageData) error {
	return tc.SelectByPageWithCountArgsContext(context.Background(), sqlStr, countSQL, countArgs, dataArgs, pd, page)
}

// SelectByPageWithCountArgsContext 使用上下文、自定义 countSQL 与独立参数分页查询。
// 注意：taosWS/taosSql 驱动可能无法被 ctx 立即中断在途 I/O。
func (tc *TDengineClient) SelectByPageWithCountArgsContext(ctx context.Context, sqlStr, countSQL string, countArgs, dataArgs []interface{}, pd any, page *PageData) error {
	return tc.selectByPageWithCount(ctx, sqlStr, countSQL, countArgs, dataArgs, pd, page)
}

func (tc *TDengineClient) selectByPageWithCount(ctx context.Context, sqlStr, countSQL string, countArgs, dataArgs []interface{}, pd any, page *PageData) error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if err := validatePageTarget(pd, page); err != nil {
		return err
	}
	normalizedData, err := sqlcontract.NormalizePageSQL(sqlStr, dialectName, "UNION", "PARTITION BY")
	if err != nil {
		return err
	}
	normalizedCount, err := sqlcontract.NormalizePageSQL(countSQL, dialectName)
	if err != nil {
		return err
	}
	if err := sqlcontract.ValidatePlaceholders(normalizedCount, dialectName, countArgs...); err != nil {
		return sqlcontract.WrapCountError(err)
	}
	dataSQL, boundDataArgs, _, err := sqlcontract.BuildPageQueryParts(
		normalizedData, dialectName, page.PageSize, page.PageCurrent, dataArgs...,
	)
	if err != nil {
		return err
	}
	return tc.runPagination(ctx, normalizedCount, countArgs, dataSQL, boundDataArgs, pd, page)
}

// runPagination 在执行任何查询前预绑定 count 与 data 参数（data 参数非法或 SQL 超长时
// 不会消耗 count 查询），随后执行 count 与 data 两阶段查询，仅在数据扫描成功后写回分页统计。
// count 与 data 各自派生独立的超时 context。
func (tc *TDengineClient) runPagination(ctx context.Context, countSQL string, countArgs []interface{}, dataSQL string, dataArgs []interface{}, pd any, page *PageData) error {
	boundCountSQL, err := BindParams(countSQL, countArgs...)
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}
	boundDataSQL, err := BindParams(dataSQL, dataArgs...)
	if err != nil {
		return sqlcontract.WrapDataError(err)
	}
	countCtx, countCancel := tc.withTimeout(ctx)
	count, err := tc.queryCount(countCtx, boundCountSQL)
	countCancel()
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}
	// 分页参数与偏移已在构造阶段校验，count 已由 queryCount 保证非负，这里不会失败。
	pageCount, _, _ := sqlcontract.ComputePage(count, page.PageSize, page.PageCurrent)

	dataCtx, dataCancel := tc.withTimeout(ctx)
	defer dataCancel()
	if err := tc.queryScan(dataCtx, pd, boundDataSQL); err != nil {
		return sqlcontract.WrapDataError(err)
	}

	page.Count = count
	page.PageCount = pageCount
	return nil
}

// ExecTrans 在事务中执行单条 SQL；TDengine 不支持事务。
func (tc *TDengineClient) ExecTrans(sqlStr string, values ...interface{}) error {
	return tc.ExecTransContext(context.Background(), sqlStr, values...)
}

// ExecTransContext 在事务中执行单条 SQL；TDengine 不支持事务，仍校验上下文与参数绑定。
func (tc *TDengineClient) ExecTransContext(ctx context.Context, sqlStr string, values ...interface{}) error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	sqlStr = dbutil.NormalizeSQLWithDialect(sqlStr, dialectName)
	if sqlStr == "" {
		return ErrEmptySQL
	}
	if _, err := BindParams(sqlStr, values...); err != nil {
		return err
	}
	return ErrTransactionUnsupported
}

// Transaction 在事务中执行自定义操作；TDengine 不支持事务。
func (tc *TDengineClient) Transaction(fn func(tx *sql.Tx) error) error {
	return tc.TransactionContext(context.Background(), fn)
}

// TransactionContext 使用上下文在事务中执行自定义操作；TDengine 不支持事务。
func (tc *TDengineClient) TransactionContext(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	if fn == nil {
		return ErrNilTransactionFunc
	}
	return ErrTransactionUnsupported
}

// PingContext 检查数据库连接；对内置驱动（taosWS/taosRestful/taosSql）复用同一 probeCtx
// 执行 Ping 与轻量 SELECT SERVER_VERSION() 探针，避免 taosRestful 空操作 Ping 漏报错误。
//
// 默认使用 ConnectTimeoutS 或 WithConnectTimeout（<=0 时回退默认 5 秒）派生超时 context；
// ctx 为 nil 返回 ErrNilContext。注意：taosWS/taosSql 驱动可能无法被 ctx 中断在途 I/O，
// Ping 超时依赖 taosWS DSN 注入的 readTimeout/writeTimeout 兜底，fake driver 单元测试
// 无法验证真实驱动取消行为。
func (tc *TDengineClient) PingContext(ctx context.Context) error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	timeout := tc.connectTimeout
	if timeout <= 0 {
		timeout = defaultConnectTimeout
	}
	return PingWithProbe(ctx, tc.DataBase, tc.driverName, timeout)
}

// Close 关闭连接。
// 仅当客户端拥有底层 *sql.DB 时才会关闭（NewTDengineClient/NewTDengineClientWithDBOwned
// 或 WithOwnsDB(true)）；NewTDengineClientWithDB 默认不拥有外部连接，Close 为空操作。
// 重复 Close 是安全的：非拥有连接直接返回 nil，拥有连接依赖 database/sql 的幂等关闭。
func (tc *TDengineClient) Close() error {
	if tc == nil || tc.DataBase == nil {
		return ErrNilDB
	}
	if !tc.ownsDB {
		return nil
	}
	return tc.DataBase.Close()
}
