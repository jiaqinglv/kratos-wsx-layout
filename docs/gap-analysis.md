# 模板能力补齐与依赖清单

记录日期：2026-12-16（2026-12-17 已按清单补齐 P0-P2 能力）

本清单检查模板的封装与依赖缺口，按优先级排列；数据库封装已迁入
`internal/pkg/database`，状态见文末。

## 当前已具备

- `internal/pkg/errs`：统一错误包装与归一化中间件。
- `internal/pkg/logger`：基于 `slog` 的结构化日志，支持脱敏、采样、慢请求日志、级别热更新、文件轮转与 HTTP 远程投递。
- `internal/pkg/configx`：按 `dev`/`test`/`prod`（可通过 Options 扩展）合并 `config.yaml` 与环境覆盖文件；`${KEY:default}` 按配置键 → 环境变量 → 默认值解析；`internal/conf/validate.go` 启动校验与 `log.level` 热加载。
- `internal/pkg/tracing`：OpenTelemetry 链路追踪，OTLP gRPC 导出，并设置全局 TraceContext/Baggage propagator。
- `internal/pkg/metrics`：OpenTelemetry Metrics + Prometheus exporter，`/metrics` 暴露与服务端指标中间件。
- `internal/pkg/health`：依赖探针、`/healthz`、`/readyz`；自定义 gRPC health（singleflight/缓存）与 reflection。
- `internal/pkg/idgen`：UUIDv7 与自有 Snowflake（失败返回 0/错误、回拨阈值）；Snowflake 由 data 层持有。
- `internal/pkg/pool`：基于 `ants` 的受控协程池。
- `internal/pkg/auth` / `security`：JWT、Session、OAuth2 Token Introspection、bcrypt；CORS、Request-ID、metadata 透传/清理。
- `internal/pkg/client` / `registry`：出站 HTTP/gRPC 客户端封装（超时、幂等重试、gobreaker 熔断、trace/metadata 透传、日志与错误映射）；direct/static/DNS 服务发现。
- `internal/pkg/ratelimit` / `breaker` / `idempotency`：令牌桶限流、gobreaker 熔断、`Idempotency-Key` 幂等中间件。
- `internal/pkg/cache` / `lock`：TTL/负缓存/按 key 串行化加载的 cache-aside 与内存/Redis 实现；分布式锁（内存/Redis）。
- 数据库变更约定：不提供 migrations 或自动建表，schema 与数据由人工执行 SQL 维护。
- `internal/pkg/mq`：统一消息模型、可替换 Broker、内存 Broker、消费者 `transport.Server`、重试/死信/幂等去重/trace 透传。
- `internal/job`：基于 `robfig/cron/v3` 的调度器（`transport.Server`），支持分布式锁、超时、重试、Trace/Metrics、手动触发。
- `internal/pkg/crypto` / `verify` / `mail` / `storage`：加解密/签名、验证码、邮件/短信、本地对象存储及可替换接口。
- `internal/server`：Swagger UI `/docs`、内嵌 `/openapi.yaml`、可选 `/debug/pprof/`、protovalidate 字段校验；统一中间件链。
- 测试与部署：mockgen 生成 mock、SQLite 集成测试、PostgreSQL/Redis testcontainers 测试、竞态与覆盖率门禁、`buf lint`/`go vet`/golangci-lint、生成物漂移检查；`docker-compose.yaml`、非 root Dockerfile + healthcheck、K8s 清单。

## P0：新项目基本必备

1. ✅ **出站 HTTP/gRPC 客户端封装** — `internal/pkg/client`：超时、幂等重试、gobreaker 熔断、trace/metadata 透传、统一日志与错误映射；`otelhttp` + Kratos 客户端中间件。
2. ✅ **鉴权、安全与通用中间件** — `internal/pkg/auth`（JWT/Session/OAuth2 Introspection/bcrypt）与 `internal/pkg/security`（CORS、Request-ID、metadata 清理）；配置白名单与 `JWT_SECRET`/OAuth2 环境变量约定。
3. ✅ **Metrics、健康检查与 pprof** — `internal/pkg/metrics`（Prometheus `/metrics`）、`internal/pkg/health`（`/healthz`、`/readyz`，DB/Redis 探测）、Kratos gRPC health/reflection、`server.pprof` 开关；Data 启动时探测并记录日志。
4. ✅ **字段级参数校验** — `buf.validate` 规则 + `protovalidate`，经 `validate.Validator` 在 HTTP/gRPC 校验中间件执行；`buf.yaml` 纳入 `bufbuild/protovalidate` 依赖。
5. ✅ **限流、熔断与幂等** — `internal/pkg/ratelimit` 令牌桶 + Kratos 限流中间件；`internal/pkg/breaker` gobreaker；`internal/pkg/idempotency` 幂等键结果去重中间件。
6. ⛔ **数据库版本化迁移** — 按项目约定不采用 migrations 与自动建表；schema/data 变更由人工执行 SQL。已移除迁移工具、迁移文件、Atlas 配置与 `auto_migrate`。

## P1：生产常用能力

7. ✅ **缓存与分布式锁封装** — `internal/pkg/cache`（cache-aside、TTL、负缓存防穿透、按 key 串行化加载、内存/Redis Store）与 `internal/pkg/lock`（内存/Redis 分布式锁）。
8. ✅ **消息队列封装** — `internal/pkg/mq` 统一消息模型/Broker 抽象、内存 Broker、消费者 `transport.Server`、重试、死信、幂等去重、trace 透传；在 `cmd/kratos-wsx-layout` 作为额外 `transport.Server` 装配，生产按选型替换 NATS/MQTT/Kafka 适配器。
9. ✅ **服务发现与 RPC 治理** — `internal/pkg/registry` 支持 direct/static/DNS（K8s Headless Service，默认方案）；客户端接入发现、负载均衡选择器（Kratos selector）与健康检查（`WithHealthCheck`）。
10. ✅ **配置增强** — `configx.SourcesWithOptions` 支持自定义环境与额外配置源（远端配置中心 source 可直接追加）；`configx.Resolver` 环境变量解析、`conf.Validate` 校验、`log.level` 热加载（Kratos Watch）、Secret 通过环境变量/Secret 注入的约定。
11. ✅ **定时任务增强** — `internal/job`：分布式锁避免多实例重复、单任务超时、失败重试与退避、Trace/Metrics、`Trigger` 手动触发与 `Names`。
12. ✅ **日志完善** — 敏感字段脱敏、采样、慢请求告警中间件、lumberjack 轮转与 HTTP JSON Lines 远程投递选项。

## P2：工程化与按需封装

13. ✅ **外部集成封装** — `internal/pkg/crypto`（AES-GCM/HMAC）、`internal/pkg/verify`（验证码）、`internal/pkg/mail`（SMTP + HTTP 短信）、`internal/pkg/storage`（对象存储接口与本地实现，S3/OSS 可按接口扩展）。
14. ✅ **OpenAPI 文档服务** — `/docs` Swagger UI 与 `/openapi.yaml` 内嵌服务；`TestOpenAPISpec` 使用 kin-openapi 校验契约；代码生成时同步内嵌副本并在 CI 检查漂移。
15. ✅ **测试与 CI 工具链** — `test/integration` 支持 SQLite 与 `integration containers` 标签的 PostgreSQL/Redis testcontainers 测试（无 Docker 自动跳过）；mockgen 通过 `go tool` 固定版本并生成 `internal/biz/mocks`；CI 使用 `go mod download`、运行 `buf lint`/`go vet`/golangci-lint/OpenAPI 校验、`make test`（`-race` + 覆盖率门禁 100%）、生成物漂移检查与集成测试。
16. ✅ **本地与部署编排** — `docker-compose.yaml`（PostgreSQL/Redis/Jaeger/App）；Dockerfile 非 root 用户与 `HEALTHCHECK`；`deploy/k8s` StatefulSet/Service/Headless Service/ConfigMap 含 liveness/readiness 探针、只读根文件系统与资源限制。

## DB 集成状态（已由 `internal/pkg/database` 迁入）

- **配置匹配（模板侧已扩展）**：`conf.Data.Database` 已补齐 `max_idle_conns`、`max_open_conns`、`conn_max_lifetime`、`conn_max_idle_time`；`conf.Data.Redis` 已补齐 `enabled`、`username`、`password`、`db`、`pool_size`。`Data` 已接入 Redis 客户端生命周期（Ping/Close）、健康探针与连接池配置。
- **数据层边界**：模板仍以 Ent 为唯一 ORM；已迁入 `dberr`、`dbutil`、`sqlcontract`、`sqlscan`、`ent`、`redis`、`tdengine`、`iotdb`、`influxdb`（统一 internal 包路径，go-redis 使用 `github.com/redis/go-redis/v9`），GORM 封装不迁入以避免双 ORM 写同一批表。`internal/data` 已通过 `entdb`/`redis` 封装管理连接、事务（`WithTx(ctx, func(ctx, tx *Data) error)`，事务内 `Database()` 绑定同一事务、`DB()` 返回 nil）、驱动规范化（`conf.NormalizeDatabaseDriver`）与错误映射（`mapRepoError`）。
- **驱动与依赖**：布局模块直接依赖迁入包的 Go 1.27 兼容版本（taosdata driver-go、iotdb-client-go、influxdb-client-go）；驱动由 `internal/data` 统一注册 mysql/lib/pq/modernc sqlite，不再存在旧 go-redis beta 或私有 `gitea.com/ljq/db` 模块依赖。
- **API 约定**：`internal/pkg/database/redis.RedisPool` 保持迁入库契约，`internal/data` 通过其管理生命周期并暴露 `*go-redis/v9.Client`；受管 SQL/分页查询使用 `Data.Database()` 的 `entdb` 封装。

## 建议推进顺序

1. ✅ 出站 client 封装、鉴权/通用中间件、Metrics + 健康检查、字段校验、限流熔断。
2. ✅ 接入 DB 时同步扩展 `conf.proto` 与数据层封装（Redis 生命周期、连接池、探针；数据库结构与数据由人工 SQL 维护）。
3. ✅ 版本化迁移、缓存/锁、MQ、服务发现与配置增强。
4. ✅ 测试与部署工具链补齐。
