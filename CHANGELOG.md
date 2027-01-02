# 变更日志

本文件记录项目的重要变更。格式参考 Keep a Changelog，版本号遵循语义化版本。

## [Unreleased]

### 新增

- 新增 wsx Space 运行时示例（`internal/service/ws_space.go`）：提供
  `WSSpaceAuth`/`AuthenticatedWSSpaceAuth`、`NewWSSpace`/`NewLobbyWSSpace`
  与 `WSSpaceLobbyName`（`lobby`）、`WSSpaceBroadcastMessageType`（120），
  认证成功后自动加入 `lobby` 并广播给空间内其他成员；经 `service.ProviderSet`
  注入 `NewWSServerWithStore`，同步补充分层检查结论与 Space 接入文档
  （`docs/ws-api.md`）、单元测试（`internal/service/ws_space_test.go`、
  `internal/server/ws_space_test.go`），并将手工维护的 WebSocket 契约文件由
  `todo_ws.pb.go` 更名为 `todo_ws.go`。
- 新增 `internal/pkg/file` 文件上传下载封装：`Service` 基于 `storage.ObjectStore`
  提供流式上传（大小/Content-Type/扩展名限制、文件名清理、自动或自定义 key
  策略、超限即中止）、下载、元数据、删除、存在性判断与预签名 URL；
  `HTTPHandler` 提供 multipart 单文件流式上传与流式/Range 下载处理器，输出统一
  响应信封并将业务错误映射为对应 HTTP 状态码。
- 在 `internal/conf/conf.proto` 新增 `S3` 配置消息与 `Bootstrap.s3` 字段
  （`enabled`、`endpoint`、`region`、`bucket`、`access_key`、`secret_key`、
  `session_token`、`secure`、`path_style`、`part_size`、`concurrency`、
  `max_retries`）；当前仅保留配置定义，未修改默认启动配置、校验或服务装配。
- 扩展 `internal/pkg/storage` 封装 S3 模块：新增 `S3Store`（实现 `ObjectStore`）
  与 `S3Options`，基于 `github.com/minio/minio-go/v7` 支持 AWS S3/MinIO/COS/OSS
  等兼容服务、静态或自定义凭证链、path-style、分片上传与并发配置、预签名
  GET/PUT、递归列举、`Stat` 与 `EnsureBucket`，并将缺失对象错误统一映射为
  `ErrNotFound`；补充完整离线测试与文档。
- 新增 `internal/pkg/redirect` 重定向错误封装：提供 `MovedPermanently`、
  `Found`、`SeeOther`、`TemporaryRedirect`、`PermanentRedirect` 及带校验的
  `New`，实现 `error` 与 Kratos HTTP `Redirector`，业务代码直接返回即可输出
  301/302/303/307/308；`errs.Server()` 与 `i18n` 翻译会保留重定向错误。
- 新增 `internal/pkg/consts` 统一管理 context 键（`request_id`、`user_id`、
  `user_roles`、`tenant_id`、`trace_id`、`client_ip`）及读写辅助函数；
  `WithContext` 提供请求级可变容器，`security`、`auth` 与 trace 中间件会
  自动写入对应键。
- `internal/pkg/response` 新增 `DecodeResponse` / `DecodeError` 客户端解码器，
  支持生成的 Kratos HTTP 客户端解析统一响应与错误元数据。
- 新增 `cmd/openapi-envelope`，在 `make api` 中结合 FileDescriptorSet 自动识别
  流式 RPC，为一元 HTTP RPC 的 OpenAPI 响应补充 `response.Envelope` /
  `response.Error` schema，并将 SSE/WebSocket 接口标注为对应协议。
- `internal/pkg/client.Options.ResponseEnvelope` 支持按统一响应 envelope 解码
  成功响应，并将错误 `reason`/`message`/metadata 映射为 `*errs.Error`。
- `consts` 已自动填充 `request_id`、`user_id`、`user_roles`、`tenant_id`、
  `trace_id`、`client_ip`，慢请求日志附带 `request_id`/`user_id`。
- 新增 `internal/pkg/i18n` 多语言模块：内嵌 `en`/`zh-CN` reason→message 目录，
  支持 HTTP `X-Language`/`Accept-Language` 与 gRPC `x-language`/
  `accept-language` 协商，在 `errs.Server()` 外层翻译错误 Message；Code/Reason
  永不翻译，并支持 BFF/网关显式语言与自定义目录。
- 统一错误响应结构调整：错误 `reason`/`message`/metadata 从 `meta` 迁移到
  `data`（`ErrorData`），`meta` 仅保留 request_id/trace_id；客户端解码器支持
  新结构并兼容旧服务端 meta 布局。
- 新增 `internal/pkg/random` 安全随机模块：`String`/`StringWithCharset`/`Digits`
  支持指定 rune 长度与自定义字符集，`Bytes` 生成原始随机字节，
  `IntN`/`IntRange` 生成无模偏差整数；统一 `MaxLength` 上限与错误 sentinel，
  补全测试与文档。
- 新增 `internal/pkg/timeutil` 时间处理包：常用时间解析/格式化、自然日/周/月
  边界、同日判断、Unix 秒/毫秒转换与 UTC/Local/IANA 时区加载；新增
  `WithoutZone`/`NewWithoutZone`/`ParseWithoutZone`/`IsWithoutZone` 无时区时间
  方案（UTC 规范表示），补全测试与文档。
- `internal/pkg/crypto` 新增 RSA-OAEP（SHA-256）加解密与密钥对生成/PEM 解析
  （PKCS#8/PKCS#1/PKIX，最低 2048 位），以及 `MD5`/`MD5Reader` 摘要工具，
  并补充错误 sentinel、测试与详细文档。
- 从独立数据库库迁入 `internal/pkg/database`：`dberr`、`dbutil`、`sqlcontract`、
  `sqlscan`、`ent`（包名 `entdb`，移除内置驱动 blank import 并默认使用
  `postgres` 设备名）、`redis`（切换到 `github.com/redis/go-redis/v9`）、
  `tdengine`、`iotdb`、`influxdb`，均保留完整离线测试并达到 100% 覆盖率；
  GORM 封装按单一 ORM 约定未迁入。

### 修复

- 修复 wsx Space 运行时状态滞留在 server 层的分层归属问题：将 Space 适配迁至
  `internal/service/ws_space.go`，由 `service.ProviderSet` 注入
  `NewWSServerWithStore`，server 仅委托 `Register`/`Join`/`WrapBinary` 且不保存
  成员逻辑，biz/data 不依赖 wsx；同步更新 `AGENTS.md`/`CLAUDE.md` 分层规范与
  `internal/service/ws_space_test.go`、`internal/server/ws_space_test.go`。
- 修复 `internal/job` 层级违规：将 Todo 快照任务注册从 `internal/job/todo.go`
  迁移至组合根 `cmd/kratos-wsx-layout/jobs.go` 的 `registerTodoJobs`（由
  `providers.go` 的 `newScheduler` 调用），通用调度器包不再依赖 `internal/biz`，
  对应测试迁移至 `cmd/kratos-wsx-layout/jobs_test.go`。
- 修复统一响应模式下生成的 Kratos HTTP 客户端无法反序列化响应、以及错误
  `reason` / `message` 丢失的问题。
- 修复 `response.EncodeError` 丢失 Kratos 错误 metadata、未识别包装后的重定向
  错误的问题；`EncodeResponse` 支持双指针 `httpbody.HttpBody`。
- 修复数据库驱动别名 `postgresql` / `sqlite` 传给 `sql.Open` 时因驱动未注册
  导致启动失败的问题，统一归一化为 `postgres` / `sqlite3`。
- 修复 OpenAPI 契约未体现统一响应包裹、默认错误响应以及 SSE/WebSocket
  流式响应协议的问题。
- 修复 README 本地运行与 Docker 示例缺少 `DATABASE_SOURCE`/`JWT_SECRET` 的
  问题，并让 Docker 镜像仅构建服务端二进制。
- 修复外层慢请求日志无法读取内层中间件写入的 `request_id`/`user_id` 的问题。
- 修复 K8s ConfigMap 中 `tracing.insecure` 与生产 TLS 要求不一致的问题。
- 修复 `MemoryBroker` 并发 Publish 与 Unsubscribe/Close 时可能向已关闭通道
  发送消息导致 panic 的竞态。
- 修复幂等存储处理器 panic 时等待请求永久阻塞、失败条目悬挂的问题；panic 时
  唤醒等待请求并移除该 key，不缓存 panic 结果。
- 修复 `breaker.Middleware` 并发首次调用可能创建多个同 operation 熔断器的
  竞态。
- 修复 SMTP 发送未将 `Cc`/`Bcc` 纳入实际收件人、且未防御邮件头 CR/LF
  注入的问题。
- 修复出站 gRPC 错误归一化丢失错误 metadata 的问题。
- 改进日志脱敏，支持 `"password":"..."` 等 JSON 键值形式。
- 修复远程日志 `Close` 后并发 `Write` 可能向已关闭队列发送导致 panic 的问题。
- 修复采样 Handler 经 `WithAttrs`/`WithGroup` 派生后采样计数状态被重置的问题。
- 修复 static watcher 并发调用 `Next` 时访问状态字段的数据竞争。
- 修复 `SyncTodos` 流式消息绕过 `protovalidate` 字段校验的问题。
- 修复 `LocalStore` 覆盖对象时未清理旧元数据、且元数据写入失败被忽略的问题。
- 修复 `Scheduler.Trigger` 手动触发任务发生 panic 时未恢复为错误返回的问题。
- 修复配置键引用链依赖 map 遍历顺序、可能解析不完整的问题。
- 修复 JWT/OAuth2 认证接受空主体的问题；OAuth2 缺少用户标识时回退到 client_id。
- 修复 CreateTodo 未忽略客户端 id、ListTodos 恰好满页返回无效 next_page_token、
  SyncTodos update 未使用请求 id 与流式消息未校验的问题。
- 修复 CORS 预检未校验请求方法与请求头、MetadataServer 敏感头残留、
  OAuth2 过期 token、nil principal 放行、配置默认环境与嵌套列表解析、
  Snowflake 全局 Epoch 污染、客户端退避溢出/包装网络错误/5xx 错误透传、
  统一响应 nil body、日志 Bearer/Cookie/JSON 脱敏、验证码冷却与常量时间比较、
  对象存储 key 冲突/中途取消、DNS 空结果、限流时钟回拨、内存锁取消上下文、
  sqlite3 驱动回退、缓存加载期间失效、MQ 优雅停止/并发去重/消息 ID 冲突及
  handler panic、幂等取消错误缓存等问题。
- 修复 K8s ConfigMap 与生产配置漂移、Cron 多副本使用内存锁、Docker 镜像
  带入陈旧 bin、compose 未挂载配置、CI 生成器版本漂移等问题。
- 修复 K8s 多副本共用默认 Snowflake node 0 导致 ID 重复的风险：工作负载改为
  StatefulSet，通过 `apps.kubernetes.io/pod-index` 标签经 Downward API 为每个
  Pod 注入唯一 `SNOWFLAKE_NODE`，并补充 Headless Service 与禁用
  ServiceAccount token 自动挂载。
- 修复 `configs/config.prod.yaml` 未启用 Redis 分布式锁导致生产多副本 Cron
  可能重复执行的问题，与 K8s ConfigMap 的 `lock.kind: redis` 语义对齐。
- 修复 SyncTodos/WatchTodos 静态流式路由被 `/v1/todos/{id}` 遮蔽的问题，
  SyncTodos HTTP 契约统一为 WebSocket GET 握手并调整路由注册顺序。
- 修复 `SyncTodos` 的 HTTP proto rule 与 OpenAPI 契约问题：proto 改为
  `post` + `body: "*"` 消除生成器警告，OpenAPI 后处理将双向流归一化为实际
  使用的 GET WebSocket 握手，并把帧负载 schema 移入 `x-websocket` 扩展。
- 明确 `WatchTodos` 为单页 Todo 快照语义：SSE 流逐个发送 action 为
  `snapshot` 的 `TodoEvent` 后结束，并同步 proto 注释与 OpenAPI 描述。
- 修复 gRPC 流式 RPC 未经过认证中间件的问题，新增 `auth.StreamServer` 握手拦截器。
- 缓存改为按 key 串行化加载与失效，避免失效期间旧值返回/脏写回及全局锁 I/O。
- MQ 去重 claim 增加 token，避免长任务或并发消费者互相覆盖去重状态。
- 修复 MQ 消费者停机时仍可能处理缓冲区额外消息的问题：优先响应停止信号，
  不取消在途 handler。
- 修复 MQ 并发重复消息在 leader 最终失败/死信后因已被跳过而静默丢失的问题：
  重复消息等待 leader 结果，leader 失败释放 claim 后重新接管重试。
- 对象存储在复制完成后再次检查 context，避免取消后仍提交对象；rename 作为
  提交点后继续完成元数据收尾并补充取消/残留文件测试。
- 修复 `LocalStore` 升级转义规则后旧 `%`/`.meta` 对象无法 Get/Exists/Delete
  的问题：增加旧路径 fallback，并在前缀对象存在时避免 `.meta` 元数据冲突误读
  误删，普通 key 磁盘布局保持不变。
- 日志进一步增强含空格、Bearer/Cookie/JSON 敏感值脱敏。
- 修复 `MemoryStore` 过期清理与并发 `Set` 之间的竞态，避免误删刚写入的新值。
- 修复 MQ 消费者 handler panic 直接终止消费协程的问题，panic 会转为错误并
  进入重试/死信流程。
- 修复 HTTP 服务级 1s 超时截断 SSE/WebSocket 流与 `/readyz` 的问题：关闭
  Kratos 服务级超时，仅对一元 RPC 施加超时，流式与基础设施端点豁免。
- 修复 gRPC 流式 RPC 缺少 recovery/tracing/metrics/慢日志/RequestID/metadata/
  限流/错误归一化的问题，并补充逐消息 `protovalidate` 校验；gRPC Health
  接入 `health.Checker`，依赖故障返回 `NOT_SERVING`。
- 修复 HTTP 路由绑定失败绕过统一错误信封的问题：HTTP filter 增加 panic 兜底
  与错误归一化；幂等 Store 改为 HTTP/gRPC 共享单例。
- 修复 OAuth2 Introspection 可被重定向外带凭据、无响应体上限与无缓存的问题；
  `scope` 移入 `Principal.Scopes` 并新增 `HasScope`，Principal 改为拷贝传递；
  白名单匹配收紧段边界并默认拒绝缺少 transport 的上下文。
- 修复 ClientIP 无条件信任转发头、CORS 空来源默认放行及 `*`+凭据 fail-open、
  RequestID 未校验客户端值、MetadataServer 清理残留空值头的问题。
- 修复统一响应解码器忽略 2xx 内 `status=false`、不校验 envelope 状态与无响应体
  上限的问题；错误响应不再被错误 metadata 覆盖 `request_id`/`trace_id`。
- 修复 gRPC 客户端无条件重试非幂等写、熔断被重试掩盖、HTTP 客户端全局共享
  单个熔断器以及流式无熔断的问题；熔断不计入取消/超时/业务 4xx。
- 修复定时任务经线程池异步提交后立即返回成功导致重试/超时/锁失效的问题，
  新增阻塞式 `pool.Run`；任务增加进程内互斥、可续租锁、总时限超时与停机等待。
- 修复分布式锁无续租、`WithLock` 吞掉释放错误的问题，新增 `Lease`/
  `LeaseLocker`、`ErrLockLost` 与自动续租。
- 修复 `MemoryBroker` 慢消费者阻塞发布/关闭的问题：每个订阅者使用有界队列，
  队列满返回 `ErrSubscriberFull`；消费者停机退订，死信发布失败重试并告警。
- 修复幂等键未绑定调用者身份、可跨用户复用结果的问题；默认键绑定
  `user_id`/`tenant_id`，并支持 `KeyFunc` 与 `Fingerprint`。
- 修复配置占位符缺失静默变空串、字面量 `${...}` 被误展开及数字样式字符串被
  强转的问题；缺失无默认值改为报错，支持 `$${...}` 转义与显式类型转换。
- 修复 Logger 采样比例截断与 `logger.New` 丢弃资源释放函数的问题；`Build`
  返回幂等 cleanup，新增 `NewWithCleanup`。
- 修复 DNS 发现零值 interval 触发 panic、节点顺序变化导致无效更新及关闭等待
  问题；解析结果排序去重并使用稳定实例 ID。
- 修复存储 `.meta` 元数据非原子写入与符号链接逃逸路径校验问题，导出
  `ErrNotFound`/`ErrInvalidKey`；验证码随机码改为锁外生成并增加周期清理与
  数量/长度上限；Snowflake 改为自有并发安全状态机并校验 node/epoch。
- 修复 SMTP 发送不响应 context/无超时/仅机会性 TLS 与 boundary 冲突问题，
  SMS 修复 headers 竞态、注入与无界响应体读取；crypto 要求 32 字节密钥、
  拒绝空 HMAC 密钥并支持 AAD。
- 修复数据层 `WithTx` 暴露事务外 ent Client 导致仓库写入无法加入事务的问题：
  改为 `WithTx(ctx, func(ctx, tx *Data) error)`，事务内可通过 `NewTodoRepo(tx)`
  操作；同时移除全局可变 `sqlOpen` 测试 seam，配置驱动别名规范化收敛到
  `conf.NormalizeDatabaseDriver`。
- 修复 `UpdateTodo` 先查后写导致并发丢失更新的问题：biz 引入 `TodoPatch`，
  data 按补丁单条 SQL 原子更新，service 不再先 `GetTodo`。
- 修复 Ent Schema 反向导入 `biz.TodoStatus` 导致 PO 归属混乱的问题：`status`
  改为 `int32`，由 data 提供 `newTodo`/`toBiz` 与状态映射。
- 将 `ListOptions` 从 AIP AST 解耦为存储无关的领域过滤树/排序类型，分页默认与
  上限统一到 biz；service 负责 AIP 转译，data 负责映射 Ent predicate/order，
  并移除对 `aip-go/ents` 的依赖。
- `internal/data` 接入迁入的 `database/ent` 与 `database/redis` 封装：复用同一
  `*sql.DB`、通过 RedisPool 管理连接生命周期、提供 `Database()` 受管 SQL 访问，
  并同步对齐集成测试 DDL 与 proto 字段长度约束。
- 修复事务内 `tx.Database()` 未绑定事务/方言丢失及 `tx.DB()` 绕过事务的问题：
  `WithTx` 使用同一 `dialect.Tx` 绑定 Ent 仓库与受管 SQL，事务内 `DB()` 返回
  nil，提交失败尝试回滚，并补齐 `BeginTx` 拒绝与主分支事务测试；Ent 新增保留
  方言/严格模式的 `WithDialectTx` 方法。
- 修复服务端优雅停机无超时、长时间流阻塞清理的问题：配置 15s `StopTimeout`，
  `BeforeStop` 调用 `ShutdownStreams` 取消活跃流；gRPC health 使用独立探针
  超时、singleflight 与缓存；K8s 探针 `timeoutSeconds` 调为 5。
- 修复 CORS/可信代理配置未接线的问题：新增 `security.trusted_proxies` 配置并
  接入 `ClientIPWithOptions`，启动校验 CORS 通配符与凭据冲突、server timeout、
  cache/lock redis 依赖与 metrics path 默认值；补充 reflection v1 白名单。
- 修复认证不可用错误映射、gRPC 状态码归一化、敏感 metadata 删除与 Principal
  深拷贝/身份残留问题；404/405 统一错误信封；PostgreSQL/K8s 明文 Jaeger 的
  tracing 配置与文档对齐。
- 修复 `configx` 环境变量源不正确映射 `KRATOS_*`/数组值、循环引用和转义状态
  全局泄漏的问题；补齐多词字段、前缀边界、JSON 数组/对象与热更新幂等。
- 修复 MQ 死信跨主题同 Key 被误判重复、无订阅者发布被静默接受的问题；修复
  breaker LRU 淘汰新项、logger 远程投递失败统计、client 响应体关闭/业务码
  重试/流 EOF 处理、registry 首次空结果与 health 探针并发泄漏。
- 修复 storage 旧布局冲突键覆盖、元数据提交语义与符号链接防护，verify 过期
  subject 占用容量，idgen 回拨阈值/零值 ID 语义，lock 空 token，SMS 重定向与
  URL 校验，crypto 旧密钥解密兼容等问题。

### 变更

- 默认数据库驱动切换为 PostgreSQL（仍支持 `mysql` / `sqlite3`），同步更新
  `docker-compose.yaml`、K8s 清单、testcontainers 测试与文档。
- 工具链升级至 Go 1.27。
- 开发/测试配置移除明文默认数据库凭据，改由 `DATABASE_SOURCE` 注入。
- 统一响应仅应用于一元业务 HTTP 接口；SSE/WebSocket 流式接口与基础设施端点
  保持原有格式。
- SyncTodos 的 HTTP 契约统一为 WebSocket GET 握手（流式消息通过 WebSocket
  帧传输），并调整流式路由注册顺序，避免被 `/v1/todos/{id}` 遮蔽。
- 升级 `github.com/jiaqinglv/wsx` 至 v2.3.0 之后的 main 提交（含 v2.3.0 与 gin
  依赖 CVE 修复）：二进制处理器改用 `SetOnBinaryMessage` 注册，挂载模式改用
  `adapters/kratos` 的 `MountedServer`/`StartHandlerOnly`，不再绑定 `ws.addr`
  内部监听端口。

### 文档

- 补充 K8s 部署约束：外部 PostgreSQL/Redis、Secret 依赖、只读文件系统、
  Tracing TLS、ConfigMap 同步与 StatefulSet 版本/副本限制。
- 新增数据层 ORM 选型说明，比较 Ent/GORM/XORM 的维护性、性能与迁移边界。
- 在 data 层代码中注明 Ent 单一 ORM 边界与复杂查询的原生 SQL 处理方式。
- 新增 `internal/pkg/database` 使用说明，并同步更新数据层 ORM 选型、DB 集成
  状态与仓库规范文档。
- 新增 `docs/design/` 下 10 篇设计审查文档与 `docs/design-review.md` 汇总报告，
  覆盖架构、传输/API、数据、安全、可靠性、可观测性、配置部署、测试、扩展工具
  与长期维护性的设计问题、证据与优先级建议。

### 变更

- HTTP 统一响应成功与错误 meta 自动写入可用的 `request_id`、`trace_id`。
