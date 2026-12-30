package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data/ent"
	"kratos-wsx-layout/internal/pkg/database/dberr"
	entdb "kratos-wsx-layout/internal/pkg/database/ent"
	redisdb "kratos-wsx-layout/internal/pkg/database/redis"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	"kratos-wsx-layout/internal/pkg/idgen"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-kratos/kratos/v3/log"
	_ "github.com/go-sql-driver/mysql"
	"github.com/google/wire"
	_ "github.com/lib/pq"
	goredis "github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/types/known/durationpb"
	_ "modernc.org/sqlite"
)

// ProviderSet 是 data 层的依赖提供者集合。
//
// 本模板默认使用 Ent：Schema 与生成客户端提供编译期字段/关系检查；领域过滤与
// 排序选项在仓库内转换为 Ent predicate/order。不要在同一个仓库/同一批表上再
// 引入 GORM 或 XORM 写入；复杂报表可在 data 层内部使用 Data.DB() 执行原生 SQL，
// 或通过 Data.Database() 使用共享的 database/ent 封装执行受管 SQL。
var ProviderSet = wire.NewSet(NewData, NewTodoRepo)

// Data 持有仓库共享的长期存储客户端。
type Data struct {
	db        *ent.Client
	sqlDB     *sql.DB
	database  *entdb.EntClient
	redisPool *redisdb.RedisPool
	redis     *goredis.Client
	snowflake *idgen.Snowflake
	logger    *slog.Logger
	debug     bool
}

type dataOptions struct {
	openSQL      func(driver, source string) (*sql.DB, error)
	newEntClient func(cfg *entdb.ConnectConfig, drv dialect.Driver) (*entdb.EntClient, error)
}

func defaultDataOptions() dataOptions {
	return dataOptions{
		openSQL:      sql.Open,
		newEntClient: entdb.NewEntClientWithDriver,
	}
}

// durationSeconds 将 protobuf Duration 换算为配置需要的整秒数。
// nil 与非正值返回 0（保留驱动/连接池默认值）；正的小于 1 秒的时长向上取整
// 为 1 秒，避免被连接池静默当作“未设置”而禁用回收。
func durationSeconds(d *durationpb.Duration) int {
	if d == nil {
		return 0
	}
	value := d.AsDuration()
	if value <= 0 {
		return 0
	}
	if value < time.Second {
		return 1
	}
	return int(value / time.Second)
}

// NewData 打开数据库、Redis 客户端并返回清理函数。
func NewData(c *conf.Data, logger *slog.Logger) (*Data, func(), error) {
	return newData(c, logger, defaultDataOptions())
}

func newData(c *conf.Data, logger *slog.Logger, opts dataOptions) (*Data, func(), error) {
	if logger == nil {
		logger = slog.Default()
	}
	sc := c.GetSnowflake()
	sf, err := idgen.NewSnowflake(idgen.SnowflakeOptions{
		Node:        sc.GetNode(),
		EpochMillis: sc.GetEpochMillis(),
	})
	if err != nil {
		return nil, nil, err
	}
	dc := c.GetDatabase()
	driver, err := conf.NormalizeDatabaseDriver(dc.GetDriver())
	if err != nil {
		return nil, nil, err
	}
	cfg := &entdb.ConnectConfig{
		DataBaseType:     driver.Type,
		DeviceName:       driver.DeviceName,
		DSN:              dc.GetSource(),
		MaxIdleConns:     int(dc.GetMaxIdleConns()),
		MaxOpenConns:     int(dc.GetMaxOpenConns()),
		MaxLifetimeS:     durationSeconds(dc.GetConnMaxLifetime()),
		ConnMaxIdleTimeS: durationSeconds(dc.GetConnMaxIdleTime()),
		// 启动探测与查询超时沿用调用方 context；0 表示不额外限制。
		ConnectTimeoutS: 0,
		QueryTimeoutS:   0,
	}
	sqlDB, err := opts.openSQL(driver.DeviceName, cfg.DSN)
	if err != nil {
		return nil, nil, fmt.Errorf("data: open database: %w", err)
	}
	if err := sqlcontract.ApplyPoolConfig(sqlDB, sqlcontract.PoolConfigFrom(
		cfg.MaxIdleConns,
		cfg.MaxOpenConns,
		cfg.MaxLifetimeS,
		cfg.ConnMaxIdleTimeS,
	)); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("data: configure pool: %w", err)
	}
	// 复用同一个 *sql.DB：由 wrapper 负责占位符改写等能力，生成的 ent.Client
	// 直接使用 wrapper.DataBase，避免双连接池与双 Ping/Close。
	wrapper, err := opts.newEntClient(cfg, entsql.OpenDB(driver.Dialect, sqlDB))
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("data: create ent client: %w", err)
	}
	entOpts := []ent.Option{
		ent.Driver(wrapper.DataBase),
		ent.Log(func(args ...any) {
			logger.Info("ent sql", slog.String("statement", fmt.Sprint(args...)))
		}),
	}
	db := ent.NewClient(entOpts...)
	debug := dc.GetDebug()
	if debug {
		db = db.Debug()
	}
	var redisPool *redisdb.RedisPool
	var redisClient *goredis.Client
	rc := c.GetRedis()
	if rc.GetEnabled() {
		redisPool, err = redisdb.NewRedisPoolWithError(&redisdb.RedisPoolConfig{
			Addr:         rc.GetAddr(),
			UserName:     rc.GetUsername(),
			PassWord:     rc.GetPassword(),
			Db:           int(rc.GetDb()),
			PoolSize:     int(rc.GetPoolSize()),
			ReadTimeout:  rc.GetReadTimeout(),
			WriteTimeout: rc.GetWriteTimeout(),
			DialTimeout:  durationpb.New(5 * time.Second),
		})
		if err != nil {
			_ = wrapper.Close()
			_ = sqlDB.Close()
			return nil, nil, fmt.Errorf("data: create redis pool: %w", err)
		}
		redisClient = redisPool.Client()
	}

	data := &Data{
		db:        db,
		sqlDB:     sqlDB,
		database:  wrapper,
		redisPool: redisPool,
		redis:     redisClient,
		snowflake: sf,
		logger:    logger,
		debug:     debug,
	}

	// 启动时探测依赖状态，失败只记录日志，由 readiness 探针决定流量接入。
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(probeCtx); err != nil {
		logger.Warn("database ping failed at startup", slog.Any("error", err))
	}
	if redisClient != nil {
		if err := redisClient.Ping(probeCtx).Err(); err != nil {
			logger.Warn("redis ping failed at startup", slog.Any("error", err))
		}
	}

	var closeRedis func() error
	if redisPool != nil {
		closeRedis = redisPool.Close
	}
	cleanup := func() {
		closeResources(closeRedis, func() error {
			// NewEntClientWithDriver 注入的驱动归调用方管理，wrapper.Close 不会
			// 关闭底层驱动；显式关闭 sqlDB，database/sql 的 Close 幂等可重复调用。
			wrapperErr := wrapper.Close()
			sqlErr := sqlDB.Close()
			return errors.Join(wrapperErr, sqlErr)
		})
	}
	return data, cleanup, nil
}

func closeResources(closeRedis, closeDB func() error) {
	log.Info("closing the data resources")
	if closeRedis != nil {
		if err := closeRedis(); err != nil {
			log.Error("failed closing redis", "err", err)
		}
	}
	if err := closeDB(); err != nil {
		log.Error("failed closing the database", "err", err)
	}
}

// Ping 探测数据库与 Redis 健康状态。
func (d *Data) Ping(ctx context.Context) error {
	if err := d.PingDatabase(ctx); err != nil {
		return err
	}
	return d.PingRedis(ctx)
}

// PingDatabase 探测数据库健康状态。
func (d *Data) PingDatabase(ctx context.Context) error {
	if d == nil || d.sqlDB == nil {
		return errors.New("data: database is not initialized")
	}
	if err := d.sqlDB.PingContext(ctx); err != nil {
		return fmt.Errorf("database: %w", err)
	}
	return nil
}

// PingRedis 探测 Redis 健康状态；未启用 Redis 时返回 nil。
func (d *Data) PingRedis(ctx context.Context) error {
	if d == nil || d.redis == nil {
		return nil
	}
	if err := d.redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	return nil
}

// txController 抽象 ent.Tx 与 dialect.Tx 共有的提交/回滚能力。
type txController interface {
	Commit() error
	Rollback() error
}

// txEntDriver 将事务中的 dialect.Tx 适配为 dialect.Driver，使生成的 ent.Client
// 可以直接在事务内执行读写，同时禁止在事务内再次开启嵌套事务。
type txEntDriver struct {
	tx          dialect.Tx
	dialectName string
}

func (d *txEntDriver) Exec(ctx context.Context, query string, args, v any) error {
	return d.tx.Exec(ctx, query, args, v)
}

func (d *txEntDriver) Query(ctx context.Context, query string, args, v any) error {
	return d.tx.Query(ctx, query, args, v)
}

func (d *txEntDriver) Tx(context.Context) (dialect.Tx, error) {
	return nil, entdb.ErrTransactionUnsupported
}

// BeginTx 拒绝在事务内再次开启嵌套事务；生成的 ent.Client.BeginTx 会断言
// 驱动实现该接口，缺少此方法会直接触发类型断言 panic。
func (d *txEntDriver) BeginTx(context.Context, *sql.TxOptions) (dialect.Tx, error) {
	return nil, entdb.ErrTransactionUnsupported
}

func (d *txEntDriver) Close() error { return nil }

func (d *txEntDriver) Dialect() string { return d.dialectName }

// newTxEntClient 构造绑定到事务的 ent.Client，保留日志与 debug 配置。
// 限制：生成的 ent.Client 内部 hooks/interceptors 为未导出字段，无法安全复制，
// 因此事务绑定客户端不会继承父客户端的 hooks/interceptors；需要 hook 的逻辑应
// 在业务调用点显式执行或通过仓库封装保持。
func (d *Data) newTxEntClient(tx dialect.Tx, dialectName string) *ent.Client {
	opts := []ent.Option{ent.Driver(&txEntDriver{tx: tx, dialectName: dialectName})}
	if d.logger != nil {
		logger := d.logger
		opts = append(opts, ent.Log(func(args ...any) {
			logger.Info("ent sql", slog.String("statement", fmt.Sprint(args...)))
		}))
	}
	client := ent.NewClient(opts...)
	if d.debug {
		client = client.Debug()
	}
	return client
}

// WithTx 在事务中执行 fn，并向回调提供事务绑定的 *Data。
//
// 回调内的 *Data 使用事务绑定的 ent Client，允许直接调用 NewTodoRepo(txData)
// 将仓库操作纳入同一事务；同时 Database() 也绑定到同一事务，受管 SQL 通过
// QuerySqlContext/ExecSqlContext 执行时不会逃逸出事务。Redis 与 Snowflake 与
// 父 Data 共享。回调返回错误或发生 panic 时自动回滚（panic 会原样重抛）；提交
// 失败也会尝试回滚，提交/回滚错误通过 %w / errors.Join 保留原始错误链。
//
// 注意：*sql.DB 无法绑定到单个事务，因此事务内 DB() 返回 nil，避免原生 SQL
// 静默绕过事务；需要在事务内执行 SQL 时必须通过 Database() 的受管 SQL 接口。
// 使用仅构造了 Ent 客户端的手工 Data 且未配置 database 时，事务内同样不暴露
// Database()，避免返回父连接导致绕过。
func (d *Data) WithTx(ctx context.Context, fn func(ctx context.Context, tx *Data) error) (err error) {
	if d == nil || d.db == nil {
		return errors.New("data: database is not initialized")
	}
	if ctx == nil {
		return fmt.Errorf("data: transaction context is required: %w", dberr.ErrNilContext)
	}
	if fn == nil {
		return fmt.Errorf("data: transaction function is required: %w", dberr.ErrNilTransactionFunc)
	}
	var (
		tx     txController
		txData *Data
	)
	if d.database != nil && d.database.Driver() != nil {
		driver := d.database.Driver()
		dialectTx, beginErr := driver.Tx(ctx)
		if beginErr != nil {
			return fmt.Errorf("data: begin transaction: %w", beginErr)
		}
		tx = dialectTx
		txData = &Data{
			db:        d.newTxEntClient(dialectTx, driver.Dialect()),
			sqlDB:     nil,
			database:  d.database.WithDialectTx(dialectTx),
			redisPool: d.redisPool,
			redis:     d.redis,
			snowflake: d.snowflake,
			logger:    d.logger,
			debug:     d.debug,
		}
	} else {
		entTx, beginErr := d.db.Tx(ctx)
		if beginErr != nil {
			return fmt.Errorf("data: begin transaction: %w", beginErr)
		}
		tx = entTx
		txData = &Data{
			db:        entTx.Client(),
			sqlDB:     nil,
			database:  nil,
			redisPool: d.redisPool,
			redis:     d.redis,
			snowflake: d.snowflake,
			logger:    d.logger,
			debug:     d.debug,
		}
	}
	committed := false
	defer func() {
		if p := recover(); p != nil {
			if !committed {
				_ = tx.Rollback()
			}
			panic(p)
		}
		if err == nil || committed {
			return
		}
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("data: rollback transaction: %w", rollbackErr))
		}
	}()
	if err = fn(ctx, txData); err != nil {
		return err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		err = fmt.Errorf("data: commit transaction: %w", commitErr)
		return err
	}
	committed = true
	return nil
}

// DB 返回底层 *sql.DB；事务内的 *Data 返回 nil（见 WithTx）。
func (d *Data) DB() *sql.DB { return d.sqlDB }

// Database 返回共享的 internal/pkg/database/ent 封装客户端，可用于
// QuerySql/ExecSql/SelectByPage 等受管 SQL 能力；它不会额外打开连接。
// 事务内的 *Data 返回绑定到当前事务的客户端，受管 SQL 不会绕过事务。
func (d *Data) Database() *entdb.EntClient { return d.database }

// Redis 返回 Redis 客户端，未启用时为 nil。
func (d *Data) Redis() *goredis.Client { return d.redis }

// Ent 返回 ent 客户端。
func (d *Data) Ent() *ent.Client { return d.db }

// Snowflake 返回雪花 ID 生成器。
func (d *Data) Snowflake() *idgen.Snowflake { return d.snowflake }
