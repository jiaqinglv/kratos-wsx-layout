// Package entdb 封装 Ent 数据库连接、查询、分页与事务等常用能力。
package entdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	"kratos-wsx-layout/internal/pkg/database/sqlscan"
)

// DataType 数据库类型。
type DataType string

const (
	DB_Pg          DataType = "postgres"   // PostgreSQL
	DB_Mysql       DataType = "mysql"      // MySQL
	DB_ClientHouse DataType = "clickhouse" // ClickHouse（保留旧名称兼容）
	DB_SqlLite     DataType = "sqlite"     // SQLite
	DB_SqlServer   DataType = "sqlserver"  // SQL Server

	DB_ClickHouse DataType = "clickhouse" // ClickHouse
	DB_SQLite     DataType = "sqlite"     // SQLite
	DB_SQLServer  DataType = "sqlserver"  // SQL Server
)

var (
	// 公共错误与 internal/dberr 共享同一 sentinel，保证跨包 errors.Is 语义。
	ErrNilConfig              = dberr.ErrNilConfig
	ErrNilDB                  = dberr.ErrNilDB
	ErrNilContext             = dberr.ErrNilContext
	ErrNilPage                = dberr.ErrNilPage
	ErrInvalidPageSize        = dberr.ErrInvalidPageSize
	ErrInvalidPageCurrent     = dberr.ErrInvalidPageCurrent
	ErrEmptySQL               = dberr.ErrEmptySQL
	ErrNilDestination         = dberr.ErrNilDestination
	ErrUnsupportedDBType      = dberr.ErrUnsupportedDBType
	ErrInvalidPoolConfig      = dberr.ErrInvalidPoolConfig
	ErrNilTransactionFunc     = dberr.ErrNilTransactionFunc
	ErrTransactionUnsupported = dberr.ErrTransactionUnsupported
	ErrPlaceholderMismatch    = dberr.ErrPlaceholderMismatch
	// ErrParamCountMismatch 兼容别名，与 ErrPlaceholderMismatch 同一 sentinel。
	ErrParamCountMismatch    = dberr.ErrPlaceholderMismatch
	ErrUnsupportedPagination = dberr.ErrUnsupportedPagination
	ErrInvalidTimeout        = dberr.ErrInvalidTimeout
	ErrMixedPlaceholders     = dberr.ErrMixedPlaceholders
	ErrInvalidCount          = dberr.ErrInvalidCount
	ErrInvalidCountResult    = dberr.ErrInvalidCountResult
	ErrEmptyDSN              = dberr.ErrEmptyDSN
	ErrInvalidDSN            = dberr.ErrInvalidDSN
	// ErrPageOffsetOverflow 分页起始偏移 PageCurrent*PageSize 超出 int64 范围。
	ErrPageOffsetOverflow = sqlcontract.ErrPageOffsetOverflow
	// ErrAmbiguousJSONBOperator PostgreSQL 严格占位符模式下检测到 JSONB ? 操作符。
	ErrAmbiguousJSONBOperator = dbutil.ErrAmbiguousJSONBOperator

	// ErrNoUnderlyingDB 底层驱动未暴露 *sql.DB。
	ErrNoUnderlyingDB = errors.New("dbpls: underlying *sql.DB is not available")
	// ErrUnsupportedPlaceholderStyle 占位符改写策略非法。
	ErrUnsupportedPlaceholderStyle = errors.New("dbpls: unsupported placeholder style")
	// ErrTransactionManaged 事务由 Transaction 包装器统一管理，回调中不能直接提交或回滚。
	ErrTransactionManaged = errors.New("dbpls: transaction is managed by wrapper")
	// ErrNilRows 查询返回的行扫描器为空。
	ErrNilRows = errors.New("dbpls: rows is nil")
	// ErrNilTransaction 底层事务为空。
	ErrNilTransaction = errors.New("dbpls: transaction is nil")
)

// ConnectConfig 连接设置。
type ConnectConfig struct {
	DataBaseType       string `json:"data_base_type"`                // 数据库类型
	DeviceName         string `json:"device_name"`                   // 连接驱动
	DSN                string `json:"dsn"`                           // 连接字符串
	MaxIdleConns       int    `json:"max_idle_conns"`                // 设置空闲连接池中连接的最大数量
	MaxOpenConns       int    `json:"max_open_conns"`                // 设置打开数据库连接的最大数量。
	MaxLifetimeS       int    `json:"max_lifetime_s"`                // 设置了连接可复用的最大时间-秒。
	ConnMaxIdleTimeS   int    `json:"conn_max_idle_time_s"`          // 连接最大空闲时间-秒
	ConnectTimeoutS    int    `json:"connect_timeout_s"`             // 连接 Ping 超时时间-秒，0 使用默认 5 秒
	QueryTimeoutS      int    `json:"query_timeout_s"`               // 查询/执行/事务/分页超时时间-秒，0 不限制
	StrictPlaceholders bool   `json:"strict_placeholders,omitempty"` // 严格模式下拒绝歧义 JSONB ? 操作符
}

// EntClient Ent 客户端。
// DataBase 可直接传给生成的 ent 客户端：ent.NewClient(ent.Driver(client.DataBase))。
type EntClient struct {
	DataBase dialect.Driver // Ent 驱动

	// PlaceholderStyle 允许手工构造 EntClient 时显式指定占位符改写策略：
	// "postgres" 将 ? 改写为 $1、$2...，"sqlserver" 将 ? 改写为 @p1、@p2...，
	// 空字符串表示按底层驱动默认策略处理（PostgreSQL 由 fallback 改写；
	// SQL Server 默认 mssql 驱动会自行预处理 ?，因此保持原样）。
	// 通过 NewEntClient/NewEntClientWithDriver 创建时会按实际驱动方言自动解析并设置
	// （配置方言与实际驱动不一致时以实际驱动为准）；若之后替换 DataBase 导致方言变化，
	// 未被显式修改过的自动解析值会按新 DataBase 重新解析。
	PlaceholderStyle string
	// StrictPlaceholders 为 true 时，PostgreSQL 占位符改写遇到 JSONB ? 操作符
	// 会返回包装了 ErrAmbiguousJSONBOperator 的错误，而不是按默认模式保护操作符。
	StrictPlaceholders bool

	queryTimeout time.Duration

	// autoStyle/autoDataBase/autoDialect 记录构造时自动解析的占位符策略快照，
	// 用于在 DataBase 被替换后识别并刷新旧的自动值。
	autoStyle    string
	autoDataBase dialect.Driver
	autoDialect  string
	autoSet      bool

	mu sync.Mutex

	ownedDB     *sql.DB
	ownedDriver dialect.Driver
	hasDriver   bool
	closeOnce   sync.Once
	closeErr    error
}

// PageData 页面数据。
type PageData struct {
	Count       int `json:"count"`        // 总数据量
	PageCount   int `json:"page_count"`   // 总页数
	PageSize    int `json:"page_size"`    // 页面大小
	PageCurrent int `json:"page_current"` // 当前页码
}

// entDialect 返回 ent 方言名及 database/sql 驱动名。
func entDialect(dt DataType, deviceName string) (entName string, driverName string, err error) {
	switch dt {
	case DB_Pg:
		if deviceName == "" {
			deviceName = "postgres"
		}
		return dialect.Postgres, deviceName, nil
	case DB_Mysql:
		if deviceName == "" {
			deviceName = "mysql"
		}
		return dialect.MySQL, deviceName, nil
	case DB_SqlLite:
		if deviceName == "" {
			deviceName = "sqlite"
		}
		return dialect.SQLite, deviceName, nil
	case DB_ClientHouse:
		if deviceName == "" {
			deviceName = "clickhouse"
		}
		return string(DB_ClientHouse), deviceName, nil
	case DB_SqlServer:
		if deviceName == "" {
			// mssql 驱动注册了 ? 占位符预处理，sqlserver 驱动要求手写 @pN。
			deviceName = "mssql"
		}
		return string(DB_SqlServer), deviceName, nil
	default:
		return "", "", fmt.Errorf("%w: %q", ErrUnsupportedDBType, dt)
	}
}

// NewEntDriver 创建并返回 Ent 驱动。DSN 为空或仅空白时返回 ErrEmptyDSN，
// 打开后的连接池配置或 Ping 失败时会关闭已打开的 *sql.DB。
func NewEntDriver(conf *ConnectConfig) (dialect.Driver, error) {
	drv, _, _, err := newEntDriver(conf)
	return drv, err
}

func newEntDriver(conf *ConnectConfig) (dialect.Driver, *sql.DB, time.Duration, error) {
	if conf == nil {
		return nil, nil, 0, ErrNilConfig
	}
	poolCfg := sqlcontract.PoolConfigFrom(conf.MaxIdleConns, conf.MaxOpenConns, conf.MaxLifetimeS, conf.ConnMaxIdleTimeS)
	if err := sqlcontract.ValidatePoolConfig(poolCfg); err != nil {
		return nil, nil, 0, err
	}
	connectTimeout, queryTimeout, err := sqlcontract.ResolveTimeouts(conf.ConnectTimeoutS, conf.QueryTimeoutS)
	if err != nil {
		return nil, nil, 0, err
	}
	entName, driverName, err := entDialect(DataType(conf.DataBaseType), conf.DeviceName)
	if err != nil {
		return nil, nil, 0, err
	}
	if strings.TrimSpace(conf.DSN) == "" {
		return nil, nil, 0, ErrEmptyDSN
	}

	sqlDB, err := sql.Open(driverName, conf.DSN)
	if err != nil {
		return nil, nil, 0, err
	}
	// 配置已完成预校验，这里在 Ping 前应用连接池；统一通过一个错误出口清理连接。
	applyErr := sqlcontract.ApplyPoolConfig(sqlDB, poolCfg)
	if applyErr == nil {
		if pingErr := sqlcontract.PingWithTimeout(context.Background(), sqlDB, connectTimeout); pingErr != nil {
			applyErr = fmt.Errorf("ping database: %w", pingErr)
		}
	}
	if applyErr != nil {
		_ = sqlDB.Close()
		return nil, nil, 0, applyErr
	}
	return entsql.OpenDB(entName, sqlDB), sqlDB, queryTimeout, nil
}

// entPlaceholderStyle 根据 ent 方言与驱动名确定占位符改写方式。
// mssql 驱动会自行预处理 ?，因此不需要改写。
func entPlaceholderStyle(entName, driverName string) string {
	lowerDialect := strings.ToLower(strings.TrimSpace(entName))
	switch {
	case strings.HasPrefix(lowerDialect, "postgres"):
		return "postgres"
	case lowerDialect == string(DB_SqlServer), lowerDialect == "mssql", lowerDialect == "mssqlserver":
		if strings.EqualFold(strings.TrimSpace(driverName), "mssql") {
			return ""
		}
		return "sqlserver"
	default:
		return ""
	}
}

// PlaceholderStyleFromDriver 返回驱动对应的默认占位符改写策略。
// 传入两个参数时按（方言名, 驱动名）解析；传入一个参数时可传入方言名或驱动名。
func PlaceholderStyleFromDriver(args ...string) string {
	switch len(args) {
	case 1:
		name := strings.ToLower(strings.TrimSpace(args[0]))
		switch {
		case strings.HasPrefix(name, "postgres"), name == "pgx":
			return "postgres"
		case name == string(DB_SqlServer):
			return "sqlserver"
		default:
			return ""
		}
	case 2:
		return entPlaceholderStyle(args[0], args[1])
	default:
		return ""
	}
}

func newEntClientWith(drv dialect.Driver, sqlDB *sql.DB, style string, timeout time.Duration, strict bool) *EntClient {
	return &EntClient{
		DataBase:           drv,
		PlaceholderStyle:   style,
		StrictPlaceholders: strict,
		queryTimeout:       timeout,
		autoStyle:          style,
		autoDataBase:       drv,
		autoDialect:        drv.Dialect(),
		autoSet:            true,
		ownedDB:            sqlDB,
		ownedDriver:        drv,
		hasDriver:          true,
	}
}

// NewEntClient 创建并封装 Ent 客户端。DSN 为空或仅空白时返回 ErrEmptyDSN。
func NewEntClient(conf *ConnectConfig) (*EntClient, error) {
	if conf == nil {
		return nil, ErrNilConfig
	}
	entName, driverName, err := entDialect(DataType(conf.DataBaseType), conf.DeviceName)
	if err != nil {
		return nil, err
	}
	drv, sqlDB, queryTimeout, err := newEntDriver(conf)
	if err != nil {
		return nil, err
	}
	style := deriveAutoPlaceholderStyle(drv.Dialect(), entName, driverName)
	return newEntClientWith(drv, sqlDB, style, queryTimeout, conf.StrictPlaceholders), nil
}

// NewEntClientWithDriver 使用已有 Ent 驱动创建客户端，并按实际驱动方言与 conf 解析
// 占位符策略、查询超时与严格占位符模式；不会接管或关闭 drv，DSN 可为空。
func NewEntClientWithDriver(conf *ConnectConfig, drv dialect.Driver) (*EntClient, error) {
	if conf == nil {
		return nil, ErrNilConfig
	}
	if isNilInterfaceValue(drv) {
		return nil, ErrNilDB
	}
	entName, driverName, err := entDialect(DataType(conf.DataBaseType), conf.DeviceName)
	if err != nil {
		return nil, err
	}
	_, queryTimeout, err := sqlcontract.ResolveTimeouts(conf.ConnectTimeoutS, conf.QueryTimeoutS)
	if err != nil {
		return nil, err
	}
	style := deriveAutoPlaceholderStyle(drv.Dialect(), entName, driverName)
	c := newEntClientWith(drv, nil, style, queryTimeout, conf.StrictPlaceholders)
	// 外部注入的驱动由调用方负责生命周期，Close 不关闭该驱动。
	c.ownedDriver = nil
	return c, nil
}

func sameEntDriver(a, b dialect.Driver) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if !va.Type().Comparable() {
		return false
	}
	return a == b
}

// isNilInterfaceValue 判断接口是否为 nil 或持有 typed nil 值。
func isNilInterfaceValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func (ec *EntClient) nilDataBase() bool {
	return ec == nil || isNilInterfaceValue(ec.DataBase)
}

func normalizeDialectName(dialectName string) string {
	return strings.ToLower(strings.TrimSpace(dialectName))
}

func dialectKind(dialectName string) string {
	lower := normalizeDialectName(dialectName)
	switch {
	case strings.HasPrefix(lower, "postgres"):
		return "postgres"
	case lower == string(DB_SqlServer), lower == "mssql", lower == "mssqlserver":
		return "sqlserver"
	default:
		return lower
	}
}

// placeholderStyleForDialect 返回未显式指定策略时的默认改写策略。
// PostgreSQL 由 fallback 改写；SQL Server 默认 mssql 驱动会自行预处理 ?，保持原样。
func placeholderStyleForDialect(dialectName string) string {
	if strings.HasPrefix(normalizeDialectName(dialectName), "postgres") {
		return "postgres"
	}
	return ""
}

// autoPlaceholderStyleForDialect 返回自动解析（含构造后替换 DataBase）使用的策略。
// 与默认策略不同，SQL Server 方言在自动模式下需要区分驱动：mssql 驱动会自行
// 预处理 ?，因此保持为空；原生 sqlserver 驱动才改写为 @pN。
func autoPlaceholderStyleForDialect(dialectName string) string {
	switch dialectKind(dialectName) {
	case "postgres":
		return "postgres"
	case "sqlserver":
		return entPlaceholderStyle(dialectName, dialectName)
	default:
		return ""
	}
}

// deriveAutoPlaceholderStyle 以实际驱动方言为准推导自动占位符策略；
// 仅当实际方言与配置方言一致时才参考配置中的驱动名（例如区分 sqlserver 与 mssql）。
func deriveAutoPlaceholderStyle(actualDialect, confEntName, confDriverName string) string {
	actualKind := dialectKind(actualDialect)
	if actualKind != "" && actualKind == dialectKind(confEntName) {
		switch actualKind {
		case "postgres":
			return "postgres"
		case "sqlserver":
			return entPlaceholderStyle(confEntName, confDriverName)
		}
	}
	return autoPlaceholderStyleForDialect(actualDialect)
}

// resolvePlaceholderStyle 以公开字段 PlaceholderStyle 为真实来源解析占位符策略；
// 通过构造函数自动写入且 DataBase 已被替换时，按当前 DataBase 方言重新解析，
// 避免旧的自动值覆盖新方言；调用方显式修改后的值始终优先。
func (ec *EntClient) resolvePlaceholderStyle() (string, error) {
	if ec == nil {
		return "", nil
	}
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.resolvePlaceholderStyleLocked()
}

func (ec *EntClient) resolvePlaceholderStyleLocked() (string, error) {
	if ec == nil {
		return "", nil
	}
	dialectName := ""
	if !isNilInterfaceValue(ec.DataBase) {
		dialectName = ec.DataBase.Dialect()
	}
	raw := strings.TrimSpace(ec.PlaceholderStyle)
	if ec.autoSet {
		if raw != ec.autoStyle {
			// 调用方显式修改了 PlaceholderStyle，此后不再自动覆盖。
			ec.autoSet = false
		} else if !sameEntDriver(ec.DataBase, ec.autoDataBase) || normalizeDialectName(dialectName) != normalizeDialectName(ec.autoDialect) {
			if normalizeDialectName(dialectName) != normalizeDialectName(ec.autoDialect) {
				style := autoPlaceholderStyleForDialect(dialectName)
				ec.PlaceholderStyle = style
				ec.autoStyle = style
				raw = style
			}
			ec.autoDataBase = ec.DataBase
			ec.autoDialect = dialectName
		}
	}
	if raw != "" {
		lower := strings.ToLower(raw)
		switch lower {
		case "postgres", "sqlserver":
			return lower, nil
		default:
			return "", fmt.Errorf("%w: %q", ErrUnsupportedPlaceholderStyle, ec.PlaceholderStyle)
		}
	}
	return placeholderStyleForDialect(dialectName), nil
}

// resolveSQLDialect 返回 SQL 规范化/校验使用的有效方言与占位符策略。
// 显式指定 postgres/sqlserver 占位符策略时，校验方言跟随该策略。
func (ec *EntClient) resolveSQLDialect() (string, error) {
	if ec == nil {
		return "", nil
	}
	ec.mu.Lock()
	style, err := ec.resolvePlaceholderStyleLocked()
	if err != nil {
		ec.mu.Unlock()
		return "", err
	}
	switch style {
	case "postgres":
		ec.mu.Unlock()
		return dialect.Postgres, nil
	case "sqlserver":
		ec.mu.Unlock()
		return string(DB_SqlServer), nil
	}
	if isNilInterfaceValue(ec.DataBase) {
		ec.mu.Unlock()
		return "", nil
	}
	dialectName := ec.DataBase.Dialect()
	ec.mu.Unlock()
	return dialectName, nil
}

// rewriteSQL 按方言改写占位符，统一使用 ? 作为占位符；失败时返回原始 SQL。
func (ec *EntClient) rewriteSQL(query string) string {
	rewritten, err := ec.rewriteSQLWithError(query)
	if err != nil {
		return query
	}
	return rewritten
}

// rewriteSQLWithError 与 rewriteSQL 相同，但占位符策略非法或严格模式歧义时返回错误。
func (ec *EntClient) rewriteSQLWithError(query string) (string, error) {
	if ec == nil {
		return dbutil.RewritePlaceholdersWithMode(query, "", dbutil.PlaceholderModeDefault)
	}
	ec.mu.Lock()
	style, err := ec.resolvePlaceholderStyleLocked()
	strict := ec.StrictPlaceholders
	ec.mu.Unlock()
	if err != nil {
		return "", err
	}
	mode := dbutil.PlaceholderModeDefault
	if strict {
		mode = dbutil.PlaceholderModeStrict
	}
	return dbutil.RewritePlaceholdersWithMode(query, style, mode)
}

// Driver 返回底层 Ent 驱动。
func (ec *EntClient) Driver() dialect.Driver {
	if ec == nil || isNilInterfaceValue(ec.DataBase) {
		return nil
	}
	return ec.DataBase
}

func underlyingSQLDB(drv dialect.Driver) *sql.DB {
	for depth := 0; !isNilInterfaceValue(drv) && depth < 8; depth++ {
		switch d := drv.(type) {
		case *entsql.Driver:
			if db, ok := d.ExecQuerier.(*sql.DB); ok && db != nil {
				return db
			}
			return nil
		case *dialect.DebugDriver:
			drv = d.Driver
		default:
			return nil
		}
	}
	return nil
}

// DB 返回底层 *sql.DB（优先使用创建时记录的连接，或解包已知驱动包装）。
func (ec *EntClient) DB() (*sql.DB, error) {
	if ec.nilDataBase() {
		return nil, ErrNilDB
	}
	if sqlDB := underlyingSQLDB(ec.DataBase); sqlDB != nil {
		return sqlDB, nil
	}
	if ec.ownedDB != nil && sameEntDriver(ec.DataBase, ec.ownedDriver) {
		return ec.ownedDB, nil
	}
	return nil, ErrNoUnderlyingDB
}

func isClickHouseDialect(dialectName string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(dialectName)), string(DB_ClientHouse))
}

// queryScan 执行查询并将结果扫描到 dest（使用 context.Background）。
func (ec *EntClient) queryScan(dest any, sqlStr string, where ...interface{}) error {
	return ec.queryScanContext(context.Background(), dest, sqlStr, where...)
}

// queryScanContext 使用传入 ctx 执行查询并将结果扫描到 dest。
func (ec *EntClient) queryScanContext(ctx context.Context, dest any, sqlStr string, where ...interface{}) (err error) {
	if !dbutil.ValidDestination(dest) {
		return ErrNilDestination
	}
	if ec.nilDataBase() {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	query, err := ec.rewriteSQLWithError(sqlStr)
	if err != nil {
		return err
	}
	args := make([]any, len(where))
	for i, v := range where {
		args[i] = v
	}

	var rows entsql.Rows
	if err := ec.DataBase.Query(ctx, query, args, &rows); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sqlscan.ResetDestination(dest)
		}
		return err
	}
	if rows.ColumnScanner == nil {
		return ErrNilRows
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	return scanRowsInto(rows.ColumnScanner, dest)
}

// withQueryTimeout 在配置了查询超时时基于调用方 ctx 派生更早的 deadline。
func (ec *EntClient) withQueryTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ec == nil || ec.queryTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, ec.queryTimeout)
}

// SelectByPageContext 使用传入 ctx 执行分页查询。
func (ec *EntClient) SelectByPageContext(ctx context.Context, sqlStr string, pd any, page *PageData, where ...interface{}) error {
	if ctx == nil {
		return ErrNilContext
	}
	if ec.nilDataBase() {
		return ErrNilDB
	}
	if page == nil {
		return ErrNilPage
	}
	if !dbutil.ValidDestination(pd) {
		return ErrNilDestination
	}
	dialectName, err := ec.resolveSQLDialect()
	if err != nil {
		return err
	}
	if normalized := dbutil.NormalizeSQLWithDialect(sqlStr, dialectName); normalized != "" {
		if mixErr := sqlcontract.ValidateSQLArgs(normalized, dialectName, where...); errors.Is(mixErr, dbutil.ErrMixedPlaceholders) {
			return sqlcontract.WrapCountError(mixErr)
		}
	}

	countSQL, countArgs, dataSQL, dataArgs, _, err := sqlcontract.BuildCountAndPageQueries(
		sqlStr, dialectName, page.PageSize, page.PageCurrent, where...,
	)
	if err != nil {
		return err
	}

	var count int
	countCtx, cancelCount := ec.withQueryTimeout(ctx)
	err = ec.queryScanContext(countCtx, &count, countSQL, countArgs...)
	cancelCount()
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}
	pageCount, _, err := sqlcontract.ComputePage(count, page.PageSize, page.PageCurrent)
	if err != nil {
		return sqlcontract.WrapCountError(err)
	}

	dataCtx, cancelData := ec.withQueryTimeout(ctx)
	err = ec.queryScanContext(dataCtx, pd, dataSQL, dataArgs...)
	cancelData()
	if err != nil {
		return sqlcontract.WrapDataError(err)
	}

	// 仅在数据扫描成功后写回分页统计，避免失败时修改调用方 page。
	page.Count = count
	page.PageCount = pageCount
	return nil
}

// SelectByPage 分页查询，sqlStr 要执行的SQL语句， pd 接收查询结果， page 页面数据， where 占位符参数。
func (ec *EntClient) SelectByPage(sqlStr string, pd any, page *PageData, where ...interface{}) error {
	return ec.SelectByPageContext(context.Background(), sqlStr, pd, page, where...)
}

// QuerySqlContext 使用传入 ctx 查询数据并扫描到 data。
func (ec *EntClient) QuerySqlContext(ctx context.Context, data any, sqlStr string, values ...interface{}) error {
	if ctx == nil {
		return ErrNilContext
	}
	if ec.nilDataBase() {
		return ErrNilDB
	}
	if !dbutil.ValidDestination(data) {
		return ErrNilDestination
	}
	dialectName, err := ec.resolveSQLDialect()
	if err != nil {
		return err
	}
	sqlStr = dbutil.NormalizeSQLWithDialect(sqlStr, dialectName)
	if sqlStr == "" {
		return ErrEmptySQL
	}
	if err := sqlcontract.ValidateSQLArgs(sqlStr, dialectName, values...); err != nil {
		return err
	}
	queryCtx, cancel := ec.withQueryTimeout(ctx)
	defer cancel()
	return ec.queryScanContext(queryCtx, data, sqlStr, values...)
}

// QuerySql 查询数据并扫描到 data。
func (ec *EntClient) QuerySql(data any, sqlStr string, values ...interface{}) error {
	return ec.QuerySqlContext(context.Background(), data, sqlStr, values...)
}

// prepareExec 校验上下文、数据库、SQL 与占位符参数，并规范化改写 SQL。
func (ec *EntClient) prepareExec(ctx context.Context, sqlStr string, values []interface{}) (string, []any, error) {
	if ctx == nil {
		return "", nil, ErrNilContext
	}
	if ec.nilDataBase() {
		return "", nil, ErrNilDB
	}
	dialectName, err := ec.resolveSQLDialect()
	if err != nil {
		return "", nil, err
	}
	sqlStr = dbutil.NormalizeSQLWithDialect(sqlStr, dialectName)
	if sqlStr == "" {
		return "", nil, ErrEmptySQL
	}
	if err := sqlcontract.ValidateSQLArgs(sqlStr, dialectName, values...); err != nil {
		return "", nil, err
	}
	query, err := ec.rewriteSQLWithError(sqlStr)
	if err != nil {
		return "", nil, err
	}
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return query, args, nil
}

// ExecSqlContext 使用传入 ctx 执行 SQL 语句。
func (ec *EntClient) ExecSqlContext(ctx context.Context, sqlStr string, values ...interface{}) error {
	query, args, err := ec.prepareExec(ctx, sqlStr, values)
	if err != nil {
		return err
	}
	execCtx, cancel := ec.withQueryTimeout(ctx)
	defer cancel()
	return ec.DataBase.Exec(execCtx, query, args, nil)
}

// ExecSql 执行 SQL 语句。
func (ec *EntClient) ExecSql(sqlStr string, values ...interface{}) error {
	return ec.ExecSqlContext(context.Background(), sqlStr, values...)
}

// ExecSqlResultContext 使用传入 ctx 执行 SQL 语句并返回 sql.Result。
func (ec *EntClient) ExecSqlResultContext(ctx context.Context, sqlStr string, values ...interface{}) (sql.Result, error) {
	query, args, err := ec.prepareExec(ctx, sqlStr, values)
	if err != nil {
		return nil, err
	}
	execCtx, cancel := ec.withQueryTimeout(ctx)
	defer cancel()
	var result sql.Result
	if err := ec.DataBase.Exec(execCtx, query, args, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// ExecSqlResult 执行 SQL 语句并返回 sql.Result。
func (ec *EntClient) ExecSqlResult(sqlStr string, values ...interface{}) (sql.Result, error) {
	return ec.ExecSqlResultContext(context.Background(), sqlStr, values...)
}

// ExecTransContext 使用传入 ctx 在事务中执行单条 SQL，出错自动回滚。
func (ec *EntClient) ExecTransContext(ctx context.Context, sqlStr string, values ...interface{}) error {
	query, args, err := ec.prepareExec(ctx, sqlStr, values)
	if err != nil {
		return err
	}
	txCtx, cancel := ec.withQueryTimeout(ctx)
	defer cancel()
	return ec.transactionWithContext(txCtx, nil, func(tx dialect.Tx) error {
		return tx.Exec(txCtx, query, args, nil)
	})
}

// ExecTrans 在事务中执行单条 SQL，出错自动回滚。
func (ec *EntClient) ExecTrans(sqlStr string, values ...interface{}) error {
	return ec.ExecTransContext(context.Background(), sqlStr, values...)
}

type txOptionsBeginner interface {
	BeginTx(context.Context, *sql.TxOptions) (dialect.Tx, error)
}

// TransactionContext 使用传入 ctx 在事务中执行自定义操作，返回错误或 panic 时自动回滚。
func (ec *EntClient) TransactionContext(ctx context.Context, fn func(tx dialect.Tx) error) error {
	return ec.transaction(ctx, nil, fn)
}

// TransactionContextOptions 使用传入 ctx 与事务选项在事务中执行自定义操作。
func (ec *EntClient) TransactionContextOptions(ctx context.Context, opts *sql.TxOptions, fn func(tx dialect.Tx) error) error {
	return ec.transaction(ctx, opts, fn)
}

func (ec *EntClient) beginTx(ctx context.Context, opts *sql.TxOptions) (dialect.Tx, error) {
	if opts == nil {
		return ec.DataBase.Tx(ctx)
	}
	beginner, ok := ec.DataBase.(txOptionsBeginner)
	if !ok {
		return nil, ErrTransactionUnsupported
	}
	return beginner.BeginTx(ctx, opts)
}

func (ec *EntClient) transaction(ctx context.Context, opts *sql.TxOptions, fn func(tx dialect.Tx) error) error {
	if ctx == nil {
		return ErrNilContext
	}
	if ec.nilDataBase() {
		return ErrNilDB
	}
	if fn == nil {
		return ErrNilTransactionFunc
	}
	txCtx, cancel := ec.withQueryTimeout(ctx)
	defer cancel()
	return ec.transactionWithContext(txCtx, opts, fn)
}

func (ec *EntClient) transactionWithContext(ctx context.Context, opts *sql.TxOptions, fn func(tx dialect.Tx) error) (err error) {
	if ec.nilDataBase() {
		return ErrNilDB
	}
	dialectName := ec.DataBase.Dialect()
	if isClickHouseDialect(dialectName) {
		return ErrTransactionUnsupported
	}
	tx, err := ec.beginTx(ctx, opts)
	if err != nil {
		return err
	}
	if isNilInterfaceValue(tx) {
		return ErrNilTransaction
	}
	commitAttempted := false
	defer func() {
		if p := recover(); p != nil {
			if !commitAttempted {
				_ = tx.Rollback()
			}
			panic(p)
		}
		if err == nil || commitAttempted {
			return
		}
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			err = errors.Join(err, rollbackErr)
		}
	}()

	if err = fn(&entTx{tx: tx, ec: ec}); err != nil {
		return err
	}
	// 一旦进入 Commit，失败后不再 Rollback（事务状态由底层驱动维护）。
	commitAttempted = true
	return tx.Commit()
}

// Transaction 在事务中执行自定义操作，返回错误或 panic 时自动回滚。
func (ec *EntClient) Transaction(fn func(tx dialect.Tx) error) error {
	return ec.TransactionContext(context.Background(), fn)
}

// entTx 包装 dialect.Tx，在回调中执行 SQL 时自动规范化、校验参数并按方言改写占位符。
// Commit/Rollback 不转发到底层事务，避免回调提前提交或回滚。
type entTx struct {
	tx dialect.Tx
	ec *EntClient
}

func (t *entTx) prepare(ctx context.Context, query string, args any) (string, any, error) {
	if ctx == nil {
		return "", nil, ErrNilContext
	}
	if t == nil || t.ec.nilDataBase() {
		return "", nil, ErrNilDB
	}
	if isNilInterfaceValue(t.tx) {
		return "", nil, ErrNilTransaction
	}
	dialectName, err := t.ec.resolveSQLDialect()
	if err != nil {
		return "", nil, err
	}
	query = dbutil.NormalizeSQLWithDialect(query, dialectName)
	if query == "" {
		return "", nil, ErrEmptySQL
	}
	normalizedArgs := args
	if normalizedArgs == nil {
		normalizedArgs = []any{}
	}
	if slice, ok := normalizedArgs.([]any); ok {
		if slice == nil {
			slice = []any{}
			normalizedArgs = slice
		}
		if err := sqlcontract.ValidateSQLArgs(query, dialectName, slice...); err != nil {
			return "", nil, err
		}
	}
	rewritten, err := t.ec.rewriteSQLWithError(query)
	if err != nil {
		return "", nil, err
	}
	return rewritten, normalizedArgs, nil
}

func (t *entTx) Exec(ctx context.Context, query string, args, v any) error {
	query, args, err := t.prepare(ctx, query, args)
	if err != nil {
		return err
	}
	execCtx, cancel := t.ec.withQueryTimeout(ctx)
	defer cancel()
	return t.tx.Exec(execCtx, query, args, v)
}

func (t *entTx) Query(ctx context.Context, query string, args, v any) error {
	query, args, err := t.prepare(ctx, query, args)
	if err != nil {
		return err
	}
	queryCtx, cancel := t.ec.withQueryTimeout(ctx)
	defer cancel()
	return t.tx.Query(queryCtx, query, args, v)
}

// Commit 始终返回 ErrTransactionManaged，事务由 TransactionContext 统一提交。
func (t *entTx) Commit() error {
	return ErrTransactionManaged
}

// Rollback 始终返回 ErrTransactionManaged，事务由 TransactionContext 统一回滚。
func (t *entTx) Rollback() error {
	return ErrTransactionManaged
}

// dialectTxDriver 将 dialect.Tx 适配为 dialect.Driver，供回调内的轻量客户端复用
// QuerySql/ExecSql/SelectByPage 等能力。
type dialectTxDriver struct {
	tx          dialect.Tx
	dialectName string
}

func (d *dialectTxDriver) Exec(ctx context.Context, query string, args, v any) error {
	if d == nil || isNilInterfaceValue(d.tx) {
		return ErrNilTransaction
	}
	return d.tx.Exec(ctx, query, args, v)
}

func (d *dialectTxDriver) Query(ctx context.Context, query string, args, v any) error {
	if d == nil || isNilInterfaceValue(d.tx) {
		return ErrNilTransaction
	}
	return d.tx.Query(ctx, query, args, v)
}

func (d *dialectTxDriver) Tx(context.Context) (dialect.Tx, error) {
	return nil, ErrTransactionUnsupported
}

func (d *dialectTxDriver) Close() error {
	return nil
}

func (d *dialectTxDriver) Dialect() string {
	if d == nil {
		return ""
	}
	return d.dialectName
}

// WithDialectTx 基于现有事务返回绑定当前客户端配置的轻量 EntClient，
// 便于在事务回调内复用 QuerySql/ExecSql/SelectByPage。新客户端沿用父客户端的
// 实际驱动方言（DataBase.Dialect）、解析后的占位符策略、严格占位符模式与查询超时，
// 避免 MySQL/SQLite 等空占位符策略被错误退化为其他方言或丢失配置。
func (ec *EntClient) WithDialectTx(tx dialect.Tx) *EntClient {
	if ec == nil {
		return WithDialectTx(tx, "")
	}
	ec.mu.Lock()
	dialectName := ""
	if !isNilInterfaceValue(ec.DataBase) {
		dialectName = ec.DataBase.Dialect()
	}
	style, err := ec.resolvePlaceholderStyleLocked()
	if err != nil {
		// 保留非法策略以便子客户端与父客户端返回一致的校验错误。
		style = strings.TrimSpace(ec.PlaceholderStyle)
	}
	strict := ec.StrictPlaceholders
	timeout := ec.queryTimeout
	ec.mu.Unlock()
	if dialectName == "" {
		dialectName = dialect.SQLite
	}
	return &EntClient{
		DataBase:           &dialectTxDriver{tx: tx, dialectName: dialectName},
		PlaceholderStyle:   style,
		StrictPlaceholders: strict,
		queryTimeout:       timeout,
		hasDriver:          true,
	}
}

// WithDialectTx 基于现有事务返回轻量 EntClient，便于在事务回调内复用
// QuerySql/ExecSql/SelectByPage；style 为占位符改写策略。
// 该包级函数保留旧调用方兼容；需要继承父客户端方言与配置时使用
// (*EntClient).WithDialectTx。
func WithDialectTx(tx dialect.Tx, style string) *EntClient {
	normalized := strings.ToLower(strings.TrimSpace(style))
	dialectName := dialect.SQLite
	placeholderStyle := ""
	switch normalized {
	case "postgres":
		dialectName = dialect.Postgres
		placeholderStyle = "postgres"
	case "sqlserver":
		dialectName = string(DB_SqlServer)
		placeholderStyle = "sqlserver"
	}
	return &EntClient{
		DataBase:         &dialectTxDriver{tx: tx, dialectName: dialectName},
		PlaceholderStyle: placeholderStyle,
		hasDriver:        true,
	}
}

// Close 关闭连接。仅关闭由 NewEntClient 创建并拥有的驱动；
// NewEntClientWithDriver 注入的外部驱动不会被关闭。
// Close 幂等且可并发调用：固定关闭创建时拥有的驱动，不受之后替换或置空 DataBase 影响，
// 后续调用返回首次关闭的结果。
func (ec *EntClient) Close() error {
	if ec == nil {
		return ErrNilDB
	}
	ec.mu.Lock()
	owned := ec.ownedDriver
	hasDriver := ec.hasDriver
	ec.mu.Unlock()
	if isNilInterfaceValue(owned) {
		if hasDriver {
			return nil
		}
		if ec.nilDataBase() {
			return ErrNilDB
		}
		return nil
	}

	ec.closeOnce.Do(func() {
		err := owned.Close()
		ec.mu.Lock()
		ec.closeErr = err
		ec.mu.Unlock()
	})
	ec.mu.Lock()
	err := ec.closeErr
	ec.mu.Unlock()
	return err
}
