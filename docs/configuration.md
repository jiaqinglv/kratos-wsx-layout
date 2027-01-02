# 配置与运行时参考

模板的全部配置定义在 `internal/conf/conf.proto`，默认值分布在
`configs/config.yaml` 与 `config.dev.yaml` / `config.test.yaml` /
`config.prod.yaml` 中。启动时由 `internal/conf/validate.go` 对关键字段做校验，
非法配置会在进程启动阶段直接失败。

## 加载与解析规则

- `-conf` 指向目录时，依次加载共享 `config.yaml` 与匹配环境的
  `config.<env>.yaml`；指向单文件时直接加载该文件。
- 环境由 `-env`、`APP_ENV` 决定，默认 `dev`；默认支持 `dev`/`test`/`prod`，
  可通过 `configx.Options` 自定义环境集合。
- 占位符 `${KEY:default}` 由 `configx.Resolver` 解析，优先级为：
  配置键 → 进程环境变量 → 默认值。缺失且没有默认值时解析失败并返回错误；
  `$${...}` 转义为字面量 `${...}`。整段值仅为单个占位符时，配置键引用保留
  原始类型，环境变量覆盖值仅在默认值显式呈现 bool/int/float/引号字符串时
  按该类型转换，其余保持字符串，避免数字样式字符串被意外强转。
- `KRATOS_*` 环境变量源作为最高优先级覆盖（例如 `KRATOS_LOG_LEVEL=debug`），
  并在配置热更新后继续生效。`configx.EnvSource` 要求前缀后带 `_` 边界，支持
  多词字段名（如 `ADD_SOURCE`、`TRUSTED_PROXIES`）、JSON 数组/对象值，以及
  更深路径优先于浅层覆盖；常见字段映射见 `internal/pkg/configx/env.go`。
- **Protobuf Duration 必须使用秒后缀数字格式**，例如 `1s`、`0.5s`、`3600s`；
  不支持 `1h`、`500ms` 等写法。
- 敏感值只通过环境变量或 Secret 注入，`configs/` 中只保留占位符。
  `auth.enabled=true` 时缺少 `JWT_SECRET` 会校验失败。

## 配置项

### `log`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `level` | `debug`/`info`/`warn`/`error`/`fatal` | `info` |
| `format` | `text` 或 `json` | `text` |
| `add_source` | 记录调用方文件与行号 | `false` |
| `redact` | 开启敏感键值脱敏 | `true` |
| `redact_keys` | 追加脱敏字段名（内置 password/token/secret/authorization/cookie 等） | 空 |
| `sample_ratio` | 低于 `warn` 级别日志的采样比例（按比例保留）；≤0 或 ≥1 不采样 | `0` |
| `slow_threshold` | 慢请求告警阈值 | `0.5s` |
| `file.path` | 日志文件路径；为空时仅写 stdout/远程 | 空 |
| `file.max_size_mb` / `max_backups` / `max_age_days` / `compress` | lumberjack 轮转参数 | `100`/`3`/`28`/`true` |
| `remote.enabled` | 开启 HTTP JSON Lines 远程投递 | `false` |
| `remote.endpoint` / `insecure` / `headers` / `timeout` | 远程投递目标与参数 | 空/`true`/空/`2s` |

`log.level` 支持热加载：修改配置文件后通过 Kratos Watch 动态调整
`slog.LevelVar`。

### `pool`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `size` | 最大并发 worker 数：正数为容量上限，0 使用 `4*GOMAXPROCS`，`-1` 表示不限制；小于 `-1` 非法 | `100`（示例） |
| `pre_alloc` | 启动时预分配 worker；`size=-1` 时不允许开启 | `false` |
| `nonblocking` | 池满时立即返回过载错误 | `false` |
| `max_blocking_tasks` | 阻塞等待数量上限，0 不限制 | `0` |

### `cron` 与 `jobs`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `cron.enabled` | 是否注册并启动定时任务 | `true` |
| `cron.location` | Cron 时区，留空使用进程本地时区 | `Asia/Shanghai` |
| `jobs.leader_lock_enabled` | 任务执行前获取分布式锁（避免多实例重复执行） | `true` |
| `jobs.lock_ttl` | 锁租期（运行期间自动续租） | `55s` |
| `jobs.timeout` | 任务总执行超时（含重试与退避） | `30s` |
| `jobs.max_retries` | 失败重试次数 | `2` |
| `jobs.retry_backoff` | 重试退避间隔 | `0.1s` |

Cron 表达式使用标准语法，拒绝 `@every`/`@daily` 等描述符；五字段为标准格式。
同一进程内同名任务默认互斥，重叠触发会跳过；配置分布式锁后每次尝试使用可
续租租约，退避等待期间不持有锁。停机时等待在途任务，超过停机超时后取消任务
上下文并解除 `Start` 等待；手动 `Trigger` 运行中的任务同样受停机管理。

### `tracing` 与 `metrics`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `tracing.enabled` | 导出 OTLP Span | `false` |
| `tracing.endpoint` | OTLP gRPC Collector 地址 | `${TRACING_ENDPOINT:127.0.0.1:4317}` |
| `tracing.insecure` | 禁用 TLS | `true`（prod 为 `false`） |
| `tracing.sample_ratio` | `[0,1]` 采样比例，非正值按 1 处理 | `1.0`（prod 为 `0.1`） |
| `metrics.enabled` | 暴露 Prometheus 指标 | `true` |
| `metrics.path` | 指标 HTTP 路径 | `/metrics` |
| `metrics.namespace` | 指标名称前缀 | `kratos` |

`configs/config.prod.yaml` 默认 `tracing.insecure: false`，要求 OTLP Collector
启用 TLS；本地 `dev`、docker-compose 与 `deploy/k8s/configmap.yaml` 指向集群内
明文 Jaeger（`insecure: true`），仅适用于受信网络链路。接入启用 TLS 的
Collector 时需将其改回 `false` 并确保系统可信 CA 可校验证书。

### `auth`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `enabled` | 开启 Bearer Token 校验 | `${AUTH_ENABLED:false}`（prod 为 `true`） |
| `issuer` | JWT 签发者 | `kratos-layout` |
| `secret` | JWT HMAC 密钥（必须通过环境变量注入） | `${JWT_SECRET:}` |
| `ttl` | JWT 有效期 | `3600s` |
| `whitelist` | 免鉴权路径/操作，支持精确匹配与 `*` 前缀通配 | 健康检查/指标/文档等 |
| `session_enabled` | 启用进程内不透明 Session Token | `true` |
| `session_ttl` | Session 有效期 | `86400s` |
| `oauth2.enabled` | 启用 RFC 7662 Token Introspection | `false` |
| `oauth2.introspection_endpoint` | Introspection 端点 | `${OAUTH2_INTROSPECTION_ENDPOINT:}` |
| `oauth2.client_id` / `client_secret` | 客户端凭据 | 环境变量占位符 |
| `oauth2.timeout` | 请求超时 | `2s` |

认证中间件读取 `Authorization: Bearer <token>`，按顺序尝试 JWT、Session 与
OAuth2 校验器。

### `security`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `cors.enabled` | 启用 CORS 过滤器 | `true` |
| `cors.allowed_origins` / `allowed_methods` / `allowed_headers` | 允许来源/方法/头；`allowed_origins` 为空时拒绝跨域，`*` 不能与凭据同时启用 | `*` / 常用方法 / 常用头 |
| `cors.allow_credentials` | 允许携带凭据 | `false` |
| `cors.max_age` | 预检缓存时长 | `600s` |
| `request_id.enabled` | 生成/透传 Request-ID | `true` |
| `request_id.header` | Request-ID 头名称；客户端值须匹配 `[A-Za-z0-9_-]{1,64}`，否则重新生成 | `X-Request-ID` |
| `metadata.propagated_prefixes` | 允许透传的 metadata 前缀 | `x-md-` |
| `metadata.strip_headers` | 从入站 HTTP/gRPC 请求真正删除的敏感头/metadata 键 | `cookie`、`set-cookie` |
| `trusted_proxies` | 可信反向代理 IP/CIDR 列表；仅来自这些地址的 `X-Forwarded-For`/`X-Real-IP`（含多条头）会被采信 | 空（仅使用 `RemoteAddr`） |

`cors.allowed_origins` 为空时拒绝跨域；启用 CORS 且同时配置 `*` 与
`allow_credentials` 会在启动校验失败。

### `rate_limit` 与 `idempotency`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `rate_limit.enabled` | 启用服务端令牌桶限流 | `true` |
| `rate_limit.qps` / `burst` | 每秒令牌数与突发容量 | `100` / `200` |
| `idempotency.enabled` | 启用幂等中间件 | `true` |
| `idempotency.required` | 写请求必须携带 `Idempotency-Key` | `false` |
| `idempotency.ttl` | 幂等结果缓存时长 | `600s` |
| `idempotency.methods` | 需保护的 HTTP 方法或 gRPC 操作前缀；空表示全部写请求 | 空 |

幂等存储键默认绑定传输类型、操作名、调用者 `user_id`/`tenant_id` 与
`Idempotency-Key`；进程内 Store 不跨副本共享。`client.max_retries` 仅作用于
幂等调用（或携带 `Idempotency-Key` / 显式允许的调用）。

### `client` 与 `registry`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `client.timeout` | 出站请求超时 | `2s` |
| `client.max_retries` | 幂等重试次数 | `2` |
| `client.retry_backoff` | 重试退避基数 | `0.1s` |
| `client.breaker_enabled` | 启用 gobreaker 熔断 | `true` |
| `client.breaker_threshold` | 连续失败阈值 | `5` |
| `client.breaker_timeout` | 熔断打开冷却时间 | `30s` |
| `client.user_agent` | 出站 User-Agent | `kratos-layout` |
| `registry.kind` | `direct`、`static` 或 `dns` | `direct` |
| `registry.nodes` | `static` 模式节点列表（`host:port`） | 空 |
| `registry.dns_name` / `dns_port` | DNS（K8s Headless Service）解析目标与端口 | 空 / `9000` |
| `registry.refresh_interval` | DNS 刷新间隔 | `30s` |

### `cache`、`lock` 与 `mq`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `cache.kind` | `memory` 或 `redis` | `memory` |
| `cache.ttl` / `negative_ttl` | 正向缓存与 NotFound 负缓存时长 | `300s` / `30s` |
| `lock.kind` | `memory` 或 `redis` | `memory` |
| `lock.ttl` | 默认锁租期 | `30s` |
| `mq.enabled` | 启用示例内存 Broker 消费者 | `false` |
| `mq.kind` | Broker 类型，当前内置 `memory` | `memory` |
| `mq.concurrency` | 每个主题消费并发数 | `4` |
| `mq.max_retries` / `retry_backoff` | 消费失败重试次数与退避基数 | `3` / `0.2s` |
| `mq.dead_letter_topic` | 死信主题 | `dead-letter` |

选择 `cache.kind=redis` 或 `lock.kind=redis` 前需要启用 `data.redis.enabled`。

### `ws`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `ws.enabled` | 启用 wsx WebSocket 服务 | `${WS_ENABLED:true}` |
| `ws.path` | 注册到 Kratos HTTP 的升级路径；非空时必须以 `/` 开头，空值代码回退 `/ws` | `/ws` |
| `ws.addr` | wsx 配置校验地址（`host:port`；handler-only 模式不绑定监听端口，主机须为 `localhost`、`127.0.0.0/8` 或 `::1`） | `127.0.0.1:0` |
| `ws.protocol_version` | 协议版本：`auto`、`v1` 或 `v2`；空值按 wsx 默认归一化为 `auto`，其他非法值启动校验失败 | `auto` |
| `ws.max_connections` | 最大连接数；不可为负，0 使用 wsx 默认值 10000 | `10000` |
| `ws.max_message_size` | 单帧最大字节数；不可为负，0 使用 wsx 默认值 4MB，wsx 固定上限 4MB | `4194304` |
| `ws.enable_heartbeat` | 启用心跳检测 | `true` |
| `ws.heartbeat_sleep_time` / `heartbeat_time_seconds` | 心跳扫描间隔（毫秒）/已认证连接心跳超时（秒）；不可为负 | `1000` / `5` |
| `ws.idle_timeout` | 已认证连接读空闲超时（秒）；0 使用默认 60，`-1` 禁用，其他负值非法 | `60` |
| `ws.send_queue_size` / `write_timeout_seconds` | 每连接发送队列长度/单次写超时（秒）；不可为负 | `256` / `10` |
| `ws.auth_timeout_seconds` | 未认证连接绝对认证超时（秒）；不可为负 | `10` |
| `ws.allow_all_origins` | 允许任意 Origin；false 仅允许同源（无 Origin 的非浏览器客户端放行） | `false` |
| `ws.default_accept_auth` | 未校验 Token 时默认放行 AUTH；仅本地开发使用；`auth.enabled=true` 时必须为 false（启动校验拒绝） | `false`（dev/test 为 `true`） |

升级路由通过 `srv.Handle` 注册在 Kratos HTTP 上，只经过 HTTP filter 链（recovery、
安全响应头、敏感头清理、i18n、按配置启用的 CORS、Request-ID、ClientIP 与长连接
生命周期），不经过 Kratos 一元 service middleware 的 Bearer 鉴权、限流、幂等、
超时、tracing/metrics/慢日志与统一响应信封。`streamLifecycleFilter` 只覆盖升级
请求处理器：`ShutdownStreams` 后新的 `/ws` 请求/升级返回 503；已建立的 wsx 连接
不会由 `ShutdownStreams` 直接关闭，而由应用停机时并发执行的 `WSServer.Stop`
（`ws.Server.Stop`）关闭。客户端 AUTH 帧的 token 在 `auth.enabled=true` 时交由
`auth.Verifier`（JWT/Session/OAuth2）校验，成功后以 `Principal.Subject` 设置
wsx 客户端名；`auth.enabled=false` 时需显式配置 `ws.default_accept_auth=true`
才会放行，`auth.enabled=true` 时该值必须为 false（启动校验拒绝，`NewWSServer`
也会忽略）。wsx 通过 `kratosadapter.MountedServer`/`StartHandlerOnly` 以
handler-only 模式运行，不绑定内部监听；`ws.addr` 仅用于满足 wsx 配置校验
（默认 `127.0.0.1:0`，启动校验仍要求回环主机），严禁将其当作对外监听使用；
仓库内 Kratos HTTP 未配置 TLS，生产 TLS 需在 Ingress/网关终止。

`internal/conf/validate.go` 的 `validateWS` 会在启动时校验上述路径、回环地址、
协议版本、`auth.enabled` 与 `ws.default_accept_auth` 组合以及超时/容量字段；
环境变量 `WS_ENABLED` 控制开关，其他字段可通过 `KRATOS_*` 环境变量源覆盖
（如 `KRATOS_WS_DEFAULT_ACCEPT_AUTH`）。

完整架构、认证流程、示例与常见问题见 [wsx WebSocket 集成](wsx.md)。最小示例：

```bash
go run ./example/echo-server   # 默认 127.0.0.1:18080/ws，无需数据库
go run ./example/echo-client   # 另开终端，默认连接 ws://127.0.0.1:18080/ws
```

### `server`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `server.http.network` / `addr` / `timeout` | HTTP 监听与一元 RPC 超时；流式接口与基础设施端点不受该超时限制 | `0.0.0.0:8000` / `1s` |
| `server.grpc.network` / `addr` / `timeout` | gRPC 监听与超时；gRPC health Check/List 跳过一元超时并使用 `health.Checker` 的 2s 探针超时 | `0.0.0.0:9000` / `2s` |
| `server.pprof` | 暴露 `/debug/pprof/` | `false`（dev 为 `true`） |

`test` 环境覆盖端口为 `0.0.0.0:8001` 与 `0.0.0.0:9001`。服务优雅停机超时
为 15s：`BeforeStop` 调用 `ShutdownStreams` 取消活跃流上下文并使新的 `/ws` 升级
返回 503；已建立的 wsx 连接由应用停机时并发执行的 `WSServer.Stop`
（`ws.Server.Stop`）关闭；仍阻塞在底层 I/O 的长连接最多等待该超时后强制结束，
再执行清理函数。

### `data`

| 字段 | 说明 | 默认值 |
|---|---|---|
| `data.database.driver` | `postgres`（含别名 `postgresql`）、`mysql` 或 `sqlite3`（含 `sqlite`） | `postgres` |
| `data.database.source` | 驱动 DSN | `${DATABASE_SOURCE:}` |
| `data.database.debug` | 记录生成的 SQL，仅用于开发 | `false` |
| `data.database.max_idle_conns` / `max_open_conns` | 连接池大小 | `10` / `100` |
| `data.database.conn_max_lifetime` / `conn_max_idle_time` | 连接存活/空闲时长 | `1800s` / `300s` |
| `data.redis.enabled` | 启用 Redis 客户端与健康探测 | `false`（prod 为 `true`） |
| `data.redis.network` / `addr` | Redis 连接 | `tcp` / `${REDIS_ADDR:127.0.0.1:6379}` |
| `data.redis.username` / `password` / `db` / `pool_size` | Redis 认证与连接池 | 环境变量 / `0` / `10` |
| `data.redis.read_timeout` / `write_timeout` | 读写超时 | `0.2s` |
| `data.snowflake.node` | 雪花 worker id（`[0,1023]`，每实例唯一） | `${SNOWFLAKE_NODE:0}` |
| `data.snowflake.epoch_millis` | 自定义纪元毫秒时间戳，0 使用默认值 | `0` |

数据库 schema 与数据必须由人工执行 SQL 修改；模板不提供 migrations 工具、
迁移文件或自动建表（`auto_migrate` 已从配置移除）。

## 预留配置定义

`internal/conf/conf.proto` 定义了 `S3` 消息（`enabled`、`endpoint`、`region`、
`bucket`、`access_key`、`secret_key`、`session_token`、`secure`、`path_style`、
`part_size`、`concurrency`、`max_retries`），用于后续接入对象存储；当前模板
**未**在 `configs/config*.yaml` 提供默认值，也**未**加入启动校验或服务装配，
`configs/` 启动配置无需填写该段。字段语义与 `storage.S3Options` 对应，接入时
请同时更新默认配置、校验与 provider。

## K8s 多副本部署与 Snowflake

`deploy/k8s/statefulset.yaml` 使用 StatefulSet 而非 Deployment，以便为每个
Pod 提供唯一且稳定的 Snowflake node id：

- `SNOWFLAKE_NODE` 通过 Downward API 从 Pod 标签
  `apps.kubernetes.io/pod-index` 注入（值为 `0`、`1`、...），需要集群支持该
  StatefulSet Pod 序号标签（Kubernetes 1.28+ 默认启用，1.32 稳定）。副本数
  上限为 1024（`data.snowflake.node` 取值范围 `[0,1023]`）。
- StatefulSet 通过 Headless Service `kratos-layout-headless` 提供稳定网络标识，
  业务流量仍通过 ClusterIP Service `kratos-layout` 负载均衡。
- 不要把多副本工作负载改回 Deployment，或让多个 Pod 共用默认的 node `0`。
  在 K8s 之外运行多实例时，也必须由编排系统为每个实例注入唯一的
  `SNOWFLAKE_NODE`；`${SNOWFLAKE_NODE:0}` 的默认值只适用于本地单实例。
- StatefulSet 设置 `automountServiceAccountToken: false`（应用不访问 Kubernetes
  API），并保持非 root、只读根文件系统、`/healthz` liveness 与 `/readyz`
  readiness 探针。

生产多副本部署中 `cron.enabled` 与 `jobs.leader_lock_enabled` 保持开启，
`configs/config.prod.yaml` 与 `deploy/k8s/configmap.yaml` 均设置
`lock.kind: redis` 并启用 `data.redis`，保证多个 Pod 通过 Redis 共享锁避免
重复执行定时任务；`jobs.lock_ttl: 55s` 大于 `jobs.timeout: 30s`。

### 部署约束

- **外部依赖**：`deploy/k8s` 只提供应用 StatefulSet、Service、Headless Service
  与 ConfigMap，不提供 PostgreSQL 或 Redis 的工作负载；部署前必须准备可被
  应用访问的 PostgreSQL 与 Redis，并通过 `DATABASE_SOURCE`、`REDIS_ADDR`
  注入地址。
- **Secret**：StatefulSet 通过 `kratos-layout-secrets` 读取
  `database-source` 和 `jwt-secret`；缺少这些 key 时 Pod 会因配置校验或数据库
  连接失败而无法就绪。
- **只读根文件系统**：StatefulSet 设置 `readOnlyRootFilesystem: true`，当前只
  挂载只读配置。若启用本地对象存储或 `log.file`，必须额外挂载可写
  `emptyDir`/PVC，否则写入会失败；生产建议使用远程对象存储或远程日志。
- **Tracing TLS**：`deploy/k8s/configmap.yaml` 面向集群内明文 Jaeger 设置
  `tracing.insecure: true`，仅适用于受信网络链路；`configs/config.prod.yaml`
  等外部生产配置默认 `insecure: false`，要求 `TRACING_ENDPOINT` 指向启用 TLS
  的 OTLP Collector。不要将明文配置直接暴露到不可信网络。
- **配置同步**：`deploy/k8s/configmap.yaml` 中的配置是独立副本，不读取
  `configs/`；修改 `configs/config*.yaml` 时需要同步 ConfigMap，否则生产行为
  会与仓库默认值漂移。ConfigMap 更新通过 Pod 滚动重启生效。
- **StatefulSet 约束**：依赖 Kubernetes 1.28+ 的
  `apps.kubernetes.io/pod-index` Pod 标签；副本数不得超过 1024。Headless
  Service 仅用于稳定网络标识，业务流量仍走 ClusterIP Service。不要改回
  Deployment 或让多个 Pod 共用默认 node 0。
- **探针与端点**：`/healthz`、`/readyz` 位于服务中间件之外；K8s 探针
  `timeoutSeconds: 5` 高于 `health.Checker` 默认 2s 探针超时，避免探针被
  K8s 默认 1s 截断。生产关闭 pprof，`/docs`、`/openapi.yaml` 只读暴露，
  若不需要应从路由或 Ingress 层限制。

## 环境变量

| 环境变量 | 用途 |
|---|---|
| `APP_ENV` | 运行环境（默认 `dev`） |
| `DATABASE_SOURCE` | 数据库 DSN |
| `REDIS_ENABLED` / `REDIS_ADDR` / `REDIS_USERNAME` / `REDIS_PASSWORD` | Redis 开关与连接 |
| `JWT_SECRET` / `AUTH_ENABLED` | JWT 密钥与鉴权开关 |
| `OAUTH2_INTROSPECTION_ENDPOINT` / `OAUTH2_CLIENT_ID` / `OAUTH2_CLIENT_SECRET` | OAuth2 Introspection |
| `TRACING_ENDPOINT` | OTLP gRPC Collector 地址 |
| `LOG_REMOTE_ENDPOINT` | 远程日志 HTTP 端点 |
| `SNOWFLAKE_NODE` | 雪花 worker id（多实例必须唯一；K8s StatefulSet 自动注入） |
| `WS_ENABLED` | WebSocket 服务开关（默认 `true`） |

## 运行时端点与中间件顺序

HTTP 端点：

- `GET /healthz`：liveness，始终返回 200。
- `GET /readyz`：readiness，探测数据库与已启用的 Redis，失败返回 503。
- `GET /metrics`：Prometheus 指标（`metrics.enabled=true`）。
- `GET /docs`、`GET /openapi.yaml`：Swagger UI 与内嵌契约。
- `GET /debug/pprof/`：`server.pprof=true` 时启用。
- `GET /ws`：wsx WebSocket 升级入口（`ws.enabled=true`，路径由 `ws.path` 配置）；
  仅经过 HTTP filter 链，认证在 101 升级后由 wsx AUTH 帧完成。

基础设施端点不经过 Kratos 服务中间件（不鉴权/不限流）；`/ws` 同样不经过一元
service middleware，认证与限流需依赖 wsx AUTH 回调或前置网关。业务请求的中间件
顺序为：

```text
recovery → requestContext → i18n.Language → 一元超时 → tracing → metrics →
慢请求日志 → Request-ID → metadata 清理/透传 → rate_limit → auth → idempotency →
i18n.Errors → errs 归一化 → protovalidate 校验
```

HTTP filter 层在路由与参数绑定之外提供 panic 恢复、敏感请求头删除、长连接
停机跟踪与统一错误信封；404/405 同样返回统一 JSON 错误结构。gRPC 流式 RPC
复用同一治理链并在每条消息上执行校验；gRPC health 使用自定义 `health.Checker`
服务（Check/List 合并并发探针，Watch 复用 250ms 缓存），依赖故障返回
`NOT_SERVING`；reflection v1/v1alpha 均在白名单中。

## HTTP 统一响应

一元业务 HTTP 接口（`/v1/...` 中非流式接口）统一返回以下 JSON 结构：

```json
{"code":200,"status":true,"meta":{},"data":{}}
```

存在请求上下文时会自动填充 `meta.request_id` 与 `meta.trace_id`；无值时省略。


错误响应保持相同结构，HTTP 状态码与 `code` 一致；错误信息放在 `data`，
`meta` 只保留 request_id/trace_id 等请求级元数据：

```json
{"code":404,"status":false,"meta":{"request_id":"..."}, "data":{"reason":"TODO_NOT_FOUND","message":"todo not found","metadata":{}}}
```

实现位于 `internal/pkg/response`，通过 Kratos `ResponseEncoder` 与
`ErrorEncoder` 应用到 HTTP 服务。统一响应固定为 JSON。生成的 Kratos HTTP
客户端需配置 `response.DecodeResponse` / `response.DecodeError` 解码器；
`internal/pkg/client.Options.ResponseEnvelope` 可在出站封装中启用同一套解码。

### 错误本地化与语言协商

错误响应的 `data` 结构为：

```json
{"reason":"TODO_NOT_FOUND","message":"Todo 不存在","metadata":{}}
```

- `reason` 是稳定机器码，永不翻译；客户端/BFF 应以此做业务分支或再次翻译；
- `message` 由 `internal/pkg/i18n` 在错误边界按请求语言替换；
- `metadata` 可选，只接受字符串值（如 `field`、`rule`、`retry_after`）。

语言来源优先级：

1. HTTP `X-Language` / gRPC `x-language`（BFF/网关显式指定）；
2. HTTP `Accept-Language` / gRPC `accept-language`（标准 q-value 协商）；
3. 默认语言 `en`。

响应会设置 `Content-Language` 与 `Vary: Accept-Language, X-Language`；按语言缓存
错误响应时必须按这两个头区分。默认内嵌 `en`/`zh-CN` 目录，缺少翻译时回退默认
语言和原始 Message，Code/Reason 不受影响。
`WatchTodos`（SSE，发送 action 为 `snapshot` 的一页 Todo 快照后结束流）与
`SyncTodos`（WebSocket，GET 握手后交换帧）等流式接口不经过该封装；
`/healthz`、`/readyz`、`/metrics`、`/docs`、`/openapi.yaml`、pprof 等基础设施
端点保持原有格式；gRPC 响应不经过该封装。`/openapi.yaml` 中一元接口响应
声明 `response.Envelope` / `response.Error` schema，流式接口分别声明
`text/event-stream` 与 GET WebSocket `101` 升级；`SyncTodos` 的帧负载 schema
（`SyncTodoRequest` / `TodoEvent`）通过 `x-websocket` 扩展描述。

本地 Jaeger UI 位于 `http://localhost:16686`；默认配置向
`127.0.0.1:4317`（OTLP gRPC）导出 Span，docker-compose 中应用通过
`TRACING_ENDPOINT=jaeger:4317` 指向 Jaeger 服务。
