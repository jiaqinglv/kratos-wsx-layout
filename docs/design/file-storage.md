# 对象存储与文件上传下载设计审查

- 审查对象：`仓库根`
- 代码基线：`965c738`（`main`，2026-12-20）；工作树包含后续未提交修复批次，状态与行号按当前工作区核对
- 审查日期：2026-12-20
- 审查范围：`internal/pkg/storage`（`storage.go`、`s3.go` 及测试）、
  `internal/pkg/file`（`file.go`、`http.go` 及测试）、`internal/conf/conf.proto`
  的 `S3` 配置定义、`configs/` 默认配置、`internal/conf/validate.go`、
  `internal/data`、`cmd/kratos-wsx-layout` 与 `internal/server` 的装配/路由/中间件/健康检查，
  以及 `docs/packages/storage.md`、`docs/packages/file.md`、
  `docs/packages.md`、`docs/configuration.md`、`CHANGELOG.md`、`AGENTS.md` 与
  `go.mod`。
- 审查方法：静态阅读实现、测试、配置和文档，核对调用关系、接口契约与接入路径；
  不修改代码或其他文档，不执行真实 S3/MinIO 集成测试。
- 严重度定义：**高** = 能力不可达或接入后默认即产生明显安全/正确性风险；
  **中** = 需要特定配置、调用方式或接入场景触发，或属于关键契约/治理缺口；
  **低** = 加固项、兼容性或可维护性风险。
- 状态口径：**已修复** = 当前代码与测试已覆盖；**部分修复** = 主要症状已缓解但仍有
  明显残留；**未修复** = 当前实现仍存在该设计问题。历史 ID 保持不变；已有防护与
  合理取舍写在“现状与设计意图”。

## 现状与设计意图

### 本地对象存储（`LocalStore`）

- `storage.go` 定义 `ObjectStore`（`Put`/`Get`/`Delete`/`Exists`）、`ObjectInfo`
  与哨兵错误 `ErrNotFound`、`ErrInvalidKey`、`ErrKeyConflict`、`ErrCommitted`；
  明确不存在对象时 `Get` 返回 `ErrNotFound`（兼容 `os.ErrNotExist`）、
  `Exists` 返回 `false, nil`、`Delete` 返回 `nil`，key 非法返回 `ErrInvalidKey`，
  所有操作响应 `ctx`（`internal/pkg/storage/storage.go:20-59`）。
- 路径安全做得扎实：`ValidateKey` 强制唯一规范形式（拒绝空段、`.`/`..`、
  前导/尾随/重复斜杠、反斜杠、控制字符、段尾点/空格，
  `storage.go:118-146`）；`encodeKey`/`decodeKey` 将 `%` 与 `.meta` 后缀转义，
  避免 `doc` 与 `doc.meta` 互覆盖（`storage.go:217-327`）；所有文件操作优先经
  `os.OpenRoot` 与 `ensureWithin` 阻止符号链接逃逸和 TOCTOU
  （`storage.go:106-108,156-179,356-416`）。
- 写入语义明确：临时文件 + `rename` 原子提交，数据 `rename` 为提交点，之后
  元数据或 `stat` 失败返回包装 `ErrCommitted` 并保留已提交数据
  （`storage.go:438-523`）；旧布局 fallback 与 `ErrKeyConflict` 保护避免误覆盖
  其他 key（`storage.go:181-218,251-299,490-500`）。
- 已有较完整失败注入、并发/安全/旧布局测试（`storage_test.go`、`extra_test.go`、
  `legacy_test.go`、`conflict_test.go`、`security_atomic_test.go`、
  `hardening_test.go`、`reliability_test.go`、`seam_test.go`）。

### S3 对象存储（`S3Store`）

- 以 `minioBackend` 隔离 MinIO SDK 类型，`S3Options` 校验 endpoint、bucket、
  成对静态凭证或自定义 `Credentials`、非负 `MaxRetries`，支持 `PathStyle`、
  `Secure`、`PartSize`/`Concurrency`、自定义 `Transport`
  （`internal/pkg/storage/s3.go:24-54,79-149`）。
- `Put` 对可 Seek reader 计算剩余大小并包装 `contextReadSeeker` 保留 `Seek`
  以支持 SDK 重试回卷，非 Seek 流以未知大小上传，每次 `Read` 前检查 `ctx`；空
  `ContentType` 归一化为 `application/octet-stream`，成功后尽力通过 `Stat` 回填
  服务端元数据，`Stat` 失败回退上传响应值（`s3.go:173-221`）；`Get`/`Stat`/
  `Delete`/`Exists`/`List`/预签名/`BucketExists`/`EnsureBucket` 均已提供
  （`s3.go:259-402`）。
- 测试通过 `fakeS3Backend` 覆盖配置校验、全方法、上下文取消、非法 key/前缀、
  过期时间与错误映射，并使用 `httptest` 假 S3 服务端经真实 MinIO 客户端验证
  基本操作（`internal/pkg/storage/s3_test.go:11-95,580-820`）。

### 文件服务与 HTTP 处理器

- `file.Service` 在 `ObjectStore` 之上提供上传前校验（文件名清理、
  `Content-Type` 解析、`AllowedContentTypes`/`AllowedExtensions`、已知大小预检）、
  流式 `limitReader` 超限中止、`KeyPrefix`/`KeyFunc`/UUIDv7 默认 key、下载/
  `Stat`（底层实现可选 `Stat` 接口时直接调用，否则回退 `Get`+`Close`）/删除/
  存在性与预签名（`internal/pkg/file/file.go:20-134,267-470`）。
- `HTTPHandler.Upload` 流式解析 multipart 单文件并复用 `Service.Upload`，输出
  统一响应信封；`HTTPHandler.Download` 支持 `GET`/`HEAD`、安全
  `Content-Disposition`、`X-Content-Type-Options: nosniff`，底层流可 Seek 时
  委托 `http.ServeContent` 支持 `Range`/条件请求（`internal/pkg/file/http.go:
  49-210`）；错误映射为稳定 Reason（`http.go:217-242`）。
- 文档明确承认 `HTTPHandler` 不自动进入 RPC 业务中间件、`Content-Type` 仅基于
  声明/扩展名、下载 Range 依赖 `io.ReadSeeker` 等限制
  （`docs/packages/file.md:149-161,204-212`）。

### 配置与装配现状

- `internal/conf/conf.proto` 已定义 `S3` 消息并挂到 `Bootstrap.s3`，但注释和
  `docs/configuration.md` 均说明当前仅为预留定义，`configs/config*.yaml` 不含
  该段，`conf.Validate` 未校验，`internal/data`、`cmd/kratos-wsx-layout`、Wire 和
  `internal/server` 均未创建或注册 `storage`/`file`（`conf.proto:43-44,324-350`；
  `internal/conf/validate.go:13-56,292-307`；`internal/data/data.go:36`；
  `docs/configuration.md:205-213`；`internal/server/http.go:118-135`）。
- 由此当前模板可以完整构建，但对象存储与文件上传下载仅是“可测试的库”，尚未
  成为模板默认能力；这既避免了未完成配置把启动流程卡住，也带来下文的首个
  高优先级接入缺口。

## 问题清单

| ID | 严重度 | 状态 | 问题 | 核心证据 |
|---|---|---|---|---|
| FS-01 | 高 | 未修复 | `storage`/`file` 未接入 data/Wire/路由/配置/健康检查/指标，端到端不可用 | `internal/data/data.go:36`；`cmd/kratos-wsx-layout/providers.go:134-148`；`internal/server/http.go:118-135`；`conf.proto:43-44,324-350` |
| FS-02 | 中 | 未修复 | S3 配置仅存 proto 定义，与 `S3Options` 映射/负值/密钥校验及默认配置存在漂移风险 | `internal/conf/conf.proto:324-350`；`internal/conf/validate.go:13-56`；`internal/pkg/storage/s3.go:93-132`；`configs/` 无 `s3` 段 |
| FS-03 | 中 | 未修复 | `HTTPHandler` 作为标准 handler 直接注册，绕过鉴权/限流/幂等/超时/i18n/观测与停机跟踪 | `internal/pkg/file/http.go:95-181`；`internal/server/http.go:94-99,141-144`；`internal/server/middleware.go:119-149,202-212` |
| FS-04 | 中 | 未修复 | `Content-Type` 完全信任客户端声明/扩展名，无魔数或内容扫描；`Inline` 下载存在同源内容渲染风险 | `internal/pkg/file/http.go:120-125,164-170`；`internal/pkg/file/file.go:206-224,283-292` |
| FS-05 | 中 | 未修复 | 文件名清理边界有限，显式 key 可绕过 `KeyPrefix` 且覆盖已有对象无保护/冲突语义 | `internal/pkg/file/file.go:40-41,184-204,265-269,296-312`；`storage.go:490-523`；`s3.go:158-181` |
| FS-06 | 中 | 未修复 | 默认 key 为 UUID+扩展名，原始文件名不持久化，下载/响应头文件名退化为 key 末段 | `internal/pkg/file/file.go:324-335,374-378`；`storage.go:341-343,480-516`；`s3.go:401-406` |
| FS-07 | 中 | 未修复 | 超限中止依赖底层 `Put` 失败不留半成品，S3 未显式 abort，错误链与 HTTP 请求体上限不足 | `internal/pkg/file/file.go:322-330,346-373`；`internal/pkg/file/http.go:95-141,224-226`；`internal/pkg/storage/s3.go:434-441` |
| FS-08 | 中 | 已修复 | S3 `Put` 现已归一化空 `ContentType` 并尽力 Stat 回填 Size/ContentType/ModTime，Stat 失败回退上传值；契约文档同步 | `internal/pkg/storage/s3.go:29-34,173-211`；`internal/pkg/storage/s3_test.go:239-320,944-1012`；`internal/pkg/storage/storage.go:23-33` |
| FS-09 | 中 | 部分修复 | `List` 已补 `ContentType` 与错误映射，但仍全量收集无分页，大桶内存与延迟无界 | `internal/pkg/storage/s3.go:325-349,471-503`；`internal/pkg/storage/s3_test.go:542-636,783-792` |
| FS-10 | 中 | 部分修复 | `Presigner` 已导出且校验顺序调整，但 `PresignPut` 仍绕过 Service 大小/类型/覆盖策略，storage 过期错误仍未统一哨兵 | `internal/pkg/file/file.go:97-102,139-141,439-470`；`internal/pkg/file/file_test.go:562-628`；`internal/pkg/storage/s3.go:352-376` |
| FS-11 | 中 | 部分修复 | 仅对象不存在错误码映射 `ErrNotFound`（保留 cause），`NoSuchBucket` 等不再误判，`List` 已映射；其余错误仍未分类且部分方法未走映射 | `internal/pkg/storage/s3.go:325-338,352-402,408-427`；`internal/pkg/storage/s3_test.go:710-781,944-1146` |
| FS-12 | 低 | 未修复 | 新增 MinIO 依赖并在公共 API/文档暴露 SDK 类型，扩大依赖与耦合面 | `go.mod:20,101-102`；`internal/pkg/storage/s3.go:12-15,41,136-149,379-380`；`docs/packages/storage.md:167-175` |
| FS-13 | 中 | 部分修复 | 已新增 MinIO 容器契约测试与 file HTTP 经 server 挂载测试，但无 Local/S3 共享契约套件、生产装配与签名/分片/分页测试仍缺 | `test/integration/minio_containers_test.go:17-214`；`internal/server/file_http_test.go:79-263`；`internal/pkg/storage/s3_test.go:804-1146` |
| FS-14 | 中 | 部分修复 | `file.Stat` 已优先调用可选 `Stat` 接口（否则回退 `Get`+`Close`）；`ObjectStore` 仍仅四方法，`Upload` 遇到 `ErrCommitted` 仍丢弃已提交 `Info` | `internal/pkg/storage/storage.go:38-60,514-521`；`internal/pkg/file/file.go:104-107,322-330,392-414`；`internal/pkg/file/file_test.go:630-676` |
| FS-15 | 中 | 未修复 | 存储/文件缺少指标、慢日志与追踪；S3 重试/分片 abort、下载截断均不可观测 | `internal/pkg/storage/s3.go:158-181,370-411`；`internal/pkg/file/http.go:171-180`；不存在 metrics/logger/tracer 引用 |
| FS-16 | 低 | 部分修复 | 非 Seek 流遇 Range 已返回 416 `RANGE_NOT_SUPPORTED`；`io.Copy` 错误仍被忽略（`_, _ =`） | `internal/pkg/file/http.go:164-187,244-245`；`internal/pkg/file/http_test.go:400-445`；`internal/pkg/file/file.go:35-36` |

### FS-01 高：`storage`/`file` 未接入 data/Wire/路由/配置/健康检查/指标

- 严重度：高
- 状态：未修复
- 证据：`internal/data/data.go:36` 的 `ProviderSet` 仅注册 `NewData`、
  `NewTodoRepo`，`Data` 结构没有对象存储客户端或配置字段；
  `cmd/kratos-wsx-layout/providers.go:134-148` 的健康探针仅包含 `database` 与可选 `redis`，
  Wire provider 中没有 `file.Service`/`file.HTTPHandler`；`internal/server/http.go:
  118-135` 只注册 Todo HTTP 服务、`/metrics` 与基础设施端点；`conf.proto:43-44,
  324-350` 的 `Bootstrap.s3` 未被 `configs/config.yaml`、`config.*.yaml` 或
  `conf.Validate` 使用；`docs/configuration.md:205-213` 明确其为预留定义。
- 影响：模板二进制无法创建 `LocalStore`/`S3Store`、无法提供任何文件上传下载
  路由，也缺少 S3 可达性/桶检查探针与启动阶段 `EnsureBucket`。使用方需要自行
  补全从配置、provider、健康检查、路由到停机名单的全链路，容易遗漏治理与
  观测项；同时 `S3` 配置段对使用者呈现“存在但无效”的误导状态。
- 建议：明确默认策略（推荐默认 `enabled=false` 的惰性 provider，启用时在
  `conf.Validate` 校验 endpoint/bucket/凭据并映射到 `S3Options`），在
  `configs/config*.yaml` 增加关闭态示例与环境变量占位符，在 `internal/data`
  或独立 provider 中构造 `ObjectStore`（含 `LocalStore` 目录配置与清理），
  在 Wire 中装配 `file.Service`/`HTTPHandler`，注册可选路由并纳入健康检查
  （S3 `BucketExists` 或 `EnsureBucket` 探针）与指标；或在文档中把该能力明确
  标记为“仅库、需手工接入”并提供最小接入清单。

### FS-02 中：S3 配置仅存 proto 定义，存在字段与校验漂移

- 严重度：中
- 状态：未修复
- 证据：`internal/conf/conf.proto:324-350` 定义 `enabled`、`endpoint`、
  `region`、`bucket`、`access_key`、`secret_key`、`session_token`、`secure`、
  `path_style`、`part_size`、`concurrency`、`max_retries`；而
  `internal/pkg/storage/s3.go:26-54` 的 `S3Options` 还包含 `Credentials
  *credentials.Credentials` 与 `Transport http.RoundTripper`，缺少从 proto 到
  选项的映射代码。`internal/conf/validate.go:13-56` 的 `Validate` 未调用任何
  S3 校验；`s3.go:93-132` 仅在构造时校验 endpoint/bucket/凭证与
  `MaxRetries < 0`，`PartSize`、`Concurrency` 的负值（proto 为 `int64`/
  `int32`）与 endpoint scheme 与 `Secure` 一致性直到 SDK/运行时才暴露。
- 影响：proto 字段与 `S3Options` 已经出现无法表达项（运行时凭证链/自定义
  Transport），后续修改字段名或类型没有启动校验与默认配置兜底，错误会延迟到
  首次文件请求才出现；`part_size`/`concurrency` 负值转换为无符号类型时可能
  回绕；`enabled` 语义未被任何代码消费，配置漂移风险高。
- 建议：在接入前补充 `validateS3` 并覆盖 `enabled` 必填条件、endpoint 非空、
  bucket 命名、成对凭证、非负 `part_size`/`concurrency`/`max_retries`、
  `secure` 与 scheme 一致性；在 `S3Options` 之外提供 `FromConf` 映射并明确
  `Credentials`/`Transport` 由运行时注入；为敏感字段使用环境变量占位符并
  避免任何默认值；在 `docs/configuration.md` 标明字段与默认值。

### FS-03 中：`HTTPHandler` 绕过 Kratos 业务中间件与统一治理链

- 严重度：中
- 状态：未修复
- 证据：`internal/pkg/file/http.go:95-181` 的 `Upload`/`Download` 是标准
  `net/http` handler，内部直接调用 `Service` 并用 `response.EncodeError` 写
  错误；`docs/packages/file.md:151-161` 明确说明其只经过 Kratos HTTP Filter
  链，不会进入针对生成 RPC 的一元业务中间件。服务端在
  `internal/server/http.go:94-99` 使用 `http.Timeout(0)` 关闭服务级超时，
  一元超时只由 `internal/server/middleware.go:202-212` 施加于 RPC；鉴权/限流/
  幂等/i18n/errs 归一化位于 `middleware.go:119-149`；`streamingHTTPPaths`
  （`internal/server/http.go:141-144`）只含 Todo 流路径。
- 影响：一旦通过 `srv.HandleFunc` 直接注册，文件接口默认匿名、无限流、无请求
  超时、无幂等、无请求级 trace/metrics 与慢日志；`writeHTTPError` 绕过
  `i18n.Errors`，错误消息不会按请求语言翻译且不进入 `errs.Server` 统一归一化
  链；上传/下载长连接不在停机跟踪范围，实例停机只能等待 15s 超时强制断开；
  未使用 `http.MaxBytesReader` 限制总请求体或 part 数量，攻击者可用慢速/超大
  multipart 或慢下载占满连接与出口带宽（`http.go:101-140`）。
- 建议：提供基于 Kratos 中间件的注册适配器（或在业务 service 内暴露 RPC），
  显式包装鉴权/授权、限流、审计、读写超时与 i18n；上传增加总请求体上限
  （`MaxSize` + multipart 开销）、part 数量/头大小限制并在错误返回前排空/关闭
  请求体；下载设置写超时并响应请求取消；将文件路由纳入实例级停机 tracker；
  补充上传/下载字节、拒绝、超时与活跃连接指标。

### FS-04 中：`Content-Type` 信任与缺少内容扫描

- 严重度：中
- 状态：未修复
- 证据：`internal/pkg/file/http.go:120-125` 将 multipart part 的
  `Content-Type` 原样交给 `Service.Upload`；`internal/pkg/file/file.go:206-224`
  的 `resolveContentType` 仅用 `mime.ParseMediaType` 解析声明值，为空时按扩展名
  推断，无法推断则 `application/octet-stream`，从未读取内容做魔数嗅探或安全
  扫描；`file.go:283-292` 的白名单只比较该声明/推断值；`http.go:164-170`
  将存储中的 `Content-Type` 直接写回响应，仅在 `nosniff` 上做浏览器侧缓解，
  而 `HTTPOptions.Inline`（`http.go:36-37,198-209`）可显式输出
  `Content-Disposition: inline`。
- 影响：客户端可声明 `image/png` 上传 HTML/SVG/脚本并绕过 `AllowedContentTypes`
  与扩展名白名单（例如 multipart filename 扩展名与声明类型不一致时分别命中
  规则）；若业务启用 `Inline` 且与主站同源，浏览器可能按存储的 `text/html`
  或 `image/svg+xml` 渲染，形成存储型 XSS 或钓鱼载体；仅依赖扩展名的类型判断
  也无法阻止双扩展名/伪造文件。
- 建议：在 `Service.Upload` 中对流做有界 `http.DetectContentType` 或魔数
  校验（只读前 512KB 并放回 reader），要求检测结果与声明类型/扩展名一致；
  `AllowedContentTypes` 白名单外再提供“安全下载类型”与默认强制 `attachment`
  策略，`Inline` 仅允许受控类型或独立下载域；对图片/文档增加可选病毒/内容
  扫描钩子；在文档和错误信息中明确声明类型不可信。

### FS-05 中：文件名清理与 key 覆盖/冲突语义不足

- 严重度：中
- 状态：未修复
- 证据：`internal/pkg/file/file.go:184-204` 的 `sanitizeFilename` 只取 basename、
  拒绝控制字符与 `len>255`、去除尾随点/空格，未拒绝 Windows 保留名、`:`/
  `*`/`?`/`<`/`>`/`|` 等跨平台非法字符，也不处理 Unicode 规范化/零宽字符；
  `file.go:40-41,296-312` 明确 `KeyPrefix` 仅作用于自动生成 key，显式
  `UploadInput.Key` 直接使用（仅做 `ValidateKey`），可写入任意前缀甚至覆盖
  已存在 key；`storage.go:490-523` 的 `Put` 在无旧布局冲突时直接 `rename`
  覆盖，`s3.go:158-181` 的 S3 `Put` 默认覆盖同名对象，二者均无
  `If-None-Match`/条件写或“仅新增”语义。
- 影响：多租户或业务方传入显式 key 时可覆盖其他用户/已有文件，形成越权改写
  或数据丢失；`KeyPrefix` 不能作为隔离边界，调用方容易误以为显式 key 也被限制
  在前缀内；清理后的文件名在跨平台下载或二次落盘时仍可能不合法；不同后端的
  覆盖与冲突行为不一致（本地可能返回 `ErrKeyConflict`，S3 永远覆盖），而
  `ErrKeyConflict` 未在 HTTP 错误映射中处理，会被归一为 500。
- 建议：显式 key 也强制应用租户/前缀策略或提供独立的“受信 key”入口；在
  `ObjectStore` 契约与 `file.Service` 中定义覆盖策略（拒绝覆盖/幂等覆盖/
  条件覆盖），S3 使用 `If-None-Match: *` 或版本条件，LocalStore 统一返回可识别
  的冲突错误；扩展文件名清洗规则并提供可配置的保留名/字符集限制；为
  `ErrKeyConflict` 增加明确 HTTP 状态与 Reason。

### FS-06 中：默认 key 与原始文件名丢失

- 严重度：中
- 状态：未修复
- 证据：`internal/pkg/file/file.go:324-335` 的 `defaultKey` 仅生成
  `KeyPrefix/UUIDv7 + 小写扩展名`；`file.go:321` 将清理后的 `Filename` 只放在
  本次上传返回值 `Info` 中；存储层只持久化 `ContentType`（`storage.go:341-343`
  的 `localMeta`、`480-516` 的写入与 `565-572` 的读取，`s3.go:401-406` 仅设置
  `Content-Type`），没有原始文件名元数据；`file.go:374-378` 的 `Download`
  和 `382-391` 的 `Stat` 使用 `path.Base(key)` 作为 `Info.Filename`；
  `http.go:169` 用它生成 `Content-Disposition`。
- 影响：默认上传后响应虽返回原始文件名，但后续下载/`Stat` 只能得到
  `UUID.ext`，用户下载时看到的是随机名；`HTTPHandler.Upload` 响应中的
  `filename` 与 `HTTPHandler.Download` 的 `Content-Disposition` 不一致，前端
  若未自行记录映射将无法还原文件名；也缺少按原始文件名检索/展示的数据基础。
- 建议：将清理后的显示文件名作为对象元数据持久化（LocalStore 扩展 `localMeta`，
  S3 使用 `x-amz-meta-filename` 或业务元数据；`ObjectInfo` 增加字段或返回
  `UserMetadata`），在 `Download`/`Stat`/`List` 中回填；若暂不持久化，至少
  在文档中明确原始文件名只在上传响应返回且下载名由 key 决定，并在 `Info` 中
  区分 `DisplayName` 与 `Key`。

### FS-07 中：上传超限中止依赖底层 `Put` 失败不留半成品

- 严重度：中
- 状态：未修复（仍依赖 SDK 内部 abort；本轮未改 S3 上传中止与 HTTP 请求体上限）
- 证据：`internal/pkg/file/file.go:322-330` 将 `limitReader` 交给
  `s.store.Put`，`file.go:346-373` 在超过 `MaxSize` 时返回 `ErrFileTooLarge`；
  `ObjectStore` 注释（`storage.go:37`）要求“失败时不应提交半成品对象”。
  `LocalStore.Put` 在拷贝/关闭失败时删除临时文件（`storage.go:466-479`），而
  `S3Store.Put`（`s3.go:173-199,434-441`）只调用 `client.PutObject`，没有显式
  `AbortMultipartUpload`、失败清理重试或观测；`normalizeHTTPError`
  （`http.go:224-226`）仅通过 `errors.Is(err, ErrFileTooLarge)` 映射 413。
  此外 `HTTPHandler.Upload`（`http.go:106-140`）未限制总请求体大小与 part 数量，
  上传失败提前返回时未排空剩余请求体。
- 影响：S3 SDK 在不同版本/错误路径下是否保留 reader 返回的错误链并无契约保证，
  若 `ErrFileTooLarge` 未被包装保留，HTTP 会返回 500 而非 413；超限/客户端
  取消时若 SDK 未及时 abort，可能残留未完成分片并产生存储计费；非 Seek 流
  以未知大小上传且重试无法回卷（同时受 FS-11 错误映射影响）；未限制总请求体
  时恶意客户端可在目标 part 之前塞入超大非文件 part。
- 建议：在 `S3Store.Put` 中显式跟踪上传 ID/失败时调用 abort（或明确声明依赖
  SDK 并补充测试锁定错误链与 abort 行为），保证 `%w` 保留 `ErrFileTooLarge`
  等 reader 错误；对未知大小流提供上限并在 `Service.Upload` 校验
  `Size`/实际读取一致性；`HTTPHandler` 使用 `MaxBytesReader` 限制总请求体、
  限制 part 数量/头大小并在错误路径 drain/关闭 body；为超限、abort 与失败
  清理增加指标和日志。

### FS-08 中：S3 `Put` 元数据返回与 `ObjectStore`/`LocalStore` 契约差异

- 严重度：中
- 状态：已修复。
- 已修复内容：`normalizeS3ContentType` 将空 `ContentType` 归一化为
  `application/octet-stream` 后写入 SDK（`internal/pkg/storage/s3.go:29-36,187`）；
  `Put` 成功后调用 `backend.statObject` 尽力回填 `Size`/`ContentType`/`ModTime`，
  `Stat` 失败时回退到上传响应与归一化 `ContentType`（`s3.go:187,196-210`）。
  `ObjectInfo` 文档明确 S3 空值按服务端默认归一化、`Put` 的 `ModTime` 仅在
  Stat 失败时可能为零（`storage.go:23-33`）；`docs/packages/storage.md` 已同步。
  测试 `TestS3StorePut` 覆盖空 ContentType 与 Stat 失败回退
  （`internal/pkg/storage/s3_test.go:239-320`），`TestS3StoreWithMinioClient`
  验证真实客户端下 Put/Get/Stat/List 的 ContentType 与 ModTime 一致
  （`s3_test.go:944-1012`）。
- 残留说明：`LocalStore.Put` 对空 `ContentType` 仍删除旧 `.meta`，与 S3 默认
  `application/octet-stream` 的语义未完全统一；调用方若需要跨后端一致值仍应
  显式传入 `ContentType`。
- 影响：`Put` 返回值与后续 `Get`/`Stat` 的 `ContentType` 已对齐，`ModTime`
  在服务端元数据可用时非零；剩余差异限于 Local 空值语义与 Stat 失败回退提示。
- 建议：后续在 `ObjectStore` 契约与 `LocalStore` 文档中继续明确空 `ContentType`
  是“清除旧类型”还是“使用默认类型”，或统一为空值写入默认类型。

### FS-09 中：`S3Store.List` 仍全量收集无分页（ContentType/错误映射已补）

- 严重度：中
- 状态：部分修复。
- 已修复内容：`List` 已通过 `mapS3Error` 映射错误（`internal/pkg/storage/s3.go:334-336`），
  `s3ListedObject` 增加 `contentType`（`s3.go:85-92`），`minioBackend.listObjects`
  启用 `WithMetadata: true` 并通过 `s3ListedContentType` 提取 ContentType
  （`s3.go:471-503`），组装 `ObjectInfo` 时回填 `ContentType`（`s3.go:338-347`）。
  测试覆盖 List ContentType、错误映射与 `NoSuchBucket` 保留
  （`internal/pkg/storage/s3_test.go:542-636,783-792`）。
- 仍存在：`List` 仍一次性把结果收集为 `[]ObjectInfo`；
  `minioBackend.listObjects` 仍无 `MaxKeys`、续页 token、结果上限或回调流式
  消费（`s3.go:471-491`），没有分页 API；大桶/宽前缀的内存与延迟仍无界。
- 影响：`ContentType` 与错误形态已与 Get/Stat 对齐；大桶列举仍可能 OOM 或
  长时间阻塞且无法按页取消释放。
- 建议：为 `List` 增加分页选项（`MaxKeys`/`ContinuationToken`/回调或迭代器）
  并设置默认上限，保留现有 ContentType/错误映射与上下文取消语义；对列举
  页数/条目数增加指标。

### FS-10 中：预签名能力检测隐式与 `PresignPut` 策略绕过

- 严重度：中
- 状态：部分修复。
- 已修复内容：私有 `presigner` 改为导出接口 `file.Presigner`
  （`internal/pkg/file/file.go:97-102`），`NewService` 在构造时探测并缓存
  （`file.go:139-141`）；`presign` 先校验 `ctx`、key 与有效期，再检查能力，
  避免 `ErrPresignUnsupported` 掩盖非法输入（`file.go:452-470`），测试
  `TestPresign` 覆盖不支持场景下的输入校验顺序与哨兵
  （`internal/pkg/file/file_test.go:562-628`）。`docs/packages/file.md` 已同步
  `Presigner` 与 `PresignPut` 限制说明。
- 仍存在：`PresignPut` 生成的 PUT URL 仍不携带 `MaxSize`/
  `AllowedContentTypes`/扩展名/覆盖策略约束，持有者可绕过 `Service.Upload`
  直接写入任意内容/大小或覆盖已有对象（`file.go:446-449` 注释仍为人工约定，
  无代码策略）；`storage.S3Store.presign` 对无效过期时间仍返回普通
  `errors.New` 而非导出哨兵（`internal/pkg/storage/s3.go:373-375`，经 Service
  调用时由前层 `ErrInvalidExpiry` 遮蔽，直接调用仍语义不一致）；预签名 URL
  的审计/失效/生命周期说明仍有限。
- 影响：能力探测已显式可用；`PresignPut` 仍是绕过上传策略的旁路，错误契约
  在 storage 直调层仍不统一。
- 建议：为 `PresignPut` 定义并实现可执行策略（受控 key 命名空间、禁止覆盖、
  签名约束 `Content-Type`/`Content-Length` 或仅内部流程使用）；统一导出
  `storage.ErrInvalidExpiry` 哨兵并贯穿两层；补充预签名 URL 审计与生命周期文档。

### FS-11 中：S3 错误映射已隔离对象不存在/桶错误，仍缺错误分类与部分方法映射

- 严重度：中
- 状态：部分修复。
- 已修复内容：`mapS3Error` 已移除 `StatusCode == 404` 兜底，仅对显式对象级
  `NoSuchKey`/`NoSuchObject`/`NotFound` 返回 `fmt.Errorf("%w: %w", notFound(key), err)`
  以保留原始 cause，`NoSuchBucket`/`AccessDenied`/`SlowDown` 等保持原样
  （`internal/pkg/storage/s3.go:408-427`）；`List` 已经 `mapS3Error` 映射
  （`s3.go:334-336`）。测试覆盖对象不存在保留 cause、`NoSuchBucket` 404
  不被误判以及 List 错误映射（`internal/pkg/storage/s3_test.go:710-781,634`）。
- 仍存在：`AccessDenied`/`SlowDown`/`PreconditionFailed`/5xx/网络错误仍未
  分类为权限/可重试临时错误，进入文件 HTTP 默认分支仍归一为 500；
  `Presign*`（`s3.go:352-376`）、`BucketExists`（`s3.go:380-385`）与
  `EnsureBucket`（`s3.go:388-402`）仍未经过 `mapS3Error`（EnsureBucket 仅
  `fmt.Errorf` 包装）。
- 影响：桶级 404 误判已消除、List 与 Get/Stat 错误形态一致；权限/限流/临时
  故障仍无法与对象不存在或内部错误区分，无法稳定触发 503/重试。
- 建议：按 S3 错误码补充显式映射表（`NoSuchBucket` → 桶/基础设施错误，
  `AccessDenied` → 权限错误，`SlowDown`/5xx/网络 → 可重试临时错误并保留
  cause）；让预签名与桶操作也统一经过映射并补测试。

### FS-12 低：MinIO 依赖与公共 API 暴露 SDK 类型

- 严重度：低
- 状态：未修复
- 证据：`go.mod:20` 新增 `github.com/minio/minio-go/v7 v7.4.1`，并带入
  `minio/crc64nvme`、`minio/md5-simd` 等间接依赖（`go.mod:101-102`）；
  `internal/pkg/storage/s3.go:12-15` 在包顶层导入 MinIO 与 `credentials`/
  `s3utils`；`S3Options.Credentials` 直接暴露 `*credentials.Credentials`
  （`s3.go:41`），`s3Credentials` 也返回该类型（`s3.go:136-149`）；错误
  映射通过 `errors.As(err, &minio.ErrorResponse{})` 识别 SDK 类型
  （`s3.go:379-380`），`docs/packages/storage.md:167-175` 也建议调用方用
  `errors.As` 提取 `minio.ErrorResponse`。
- 影响：公共 API 与错误契约耦合到 MinIO SDK，后续替换 S3 客户端或屏蔽
  依赖时影响面扩大到调用方；`internal/pkg/storage` 的任何使用者都会引入
  MinIO 依赖树与编译/供应链面，即使未启用 S3；凭证构造方式对调用方不统一。
- 建议：在 `storage` 包内定义与 SDK 解耦的凭证接口/函数选项（静态凭证通过
  字段即可，IAM/STS 通过工厂函数注入），在文档与错误契约中暴露自有错误类型
  而非 `minio.ErrorResponse`；评估是否将 S3 实现拆为独立子包/构建标签以
  控制默认二进制依赖面，或在文档中明确依赖成本。

### FS-13 中：测试仍以 fake/httptest 为主，已补 MinIO 基础契约但缺共享契约与生产装配测试

- 严重度：中
- 状态：部分修复。
- 已修复内容：新增 `test/integration/minio_containers_test.go:17-214`
  （`integration && containers`），启动固定版本 MinIO 容器并调用真实
  `storage.NewS3Store` 覆盖 `BucketExists`/`EnsureBucket`、Put/Get/Stat/
  Exists/List/Delete、预签名 GET 实际 HTTP 访问与 `ErrNotFound`；新增
  `internal/server/file_http_test.go:79-263` 将 `file.HTTPHandler` 挂载到
  真实 Kratos HTTP 服务验证 Filter、统一信封、Range/HEAD/404/413 与 CORS
  预检；`internal/pkg/file/file_test.go` 新增 `Stat` 可选接口与 Presign 输入
  校验测试。
- 仍存在：MinIO 容器测试在无 Docker 时 `t.Skipf` 跳过，且未覆盖分片上传/
  分片 abort、预签名 PUT 实际访问与错误桶/错误凭证映射；仍没有 LocalStore
  与 S3Store 共享的可复用 `ObjectStore` 契约测试套件；假 S3 handler 仍不
  校验 SigV4/分片/多页；file HTTP 测试未验证正式生产路由、鉴权/限流/超时/
  i18n 翻译与并发/慢客户端；文件与真实 S3Store 组合仍缺端到端链路。
- 影响：真实客户端的基本协议路径已被覆盖；异常协议行为、跨实现契约偏差
  （FS-07/FS-08/FS-11 边界）与生产装配链路仍可能回归。
- 建议：抽取 `ObjectStore` 共享契约套件对 LocalStore/MinIO/fake 运行；扩展
  MinIO 测试覆盖分片、预签名 PUT、错误凭证/桶错误；把 file HTTP 测试推进
  到生产路由与治理链，或在文档/配置中明确不默认接入。

### FS-14 中：`ObjectStore` 能力与 `file.Service` 不匹配，`ErrCommitted` 信息丢失

- 严重度：中
- 状态：部分修复。
- 已修复内容：`file.Service` 定义私有可选接口 `statter`（
  `internal/pkg/file/file.go:104-107`），`Stat` 先校验 `ctx`/key，底层实现
  `Stat(ctx, key)` 时直接调用（S3 走轻量 `StatObject`），否则回退
  `Download` 后立即 `Close`（`file.go:392-414`）；测试 `TestStatStatter`
  验证不调用 `Get`、错误透传与输入校验（`internal/pkg/file/file_test.go:630-676`）。
  `ObjectStore` 仍保持最小四方法，`List`/预签名通过可选能力接口扩展。
- 仍存在：`ErrCommitted` 信息丢失未改——`file.Service.Upload` 对 `Put`
  返回的任意 `err != nil` 仍返回 `Info{}, err`（`file.go:322-330`），丢弃
  `LocalStore.Put` 在提交后收尾失败时返回的非零 `ObjectStore` 信息
  （`internal/pkg/storage/storage.go:514-521`）；`ObjectStore` 接口仍未内建
  `Stat`，其他实现若忘记 `Stat` 会静默回退到 `Get`+`Close`。
- 影响：S3 `Stat` 已避免不必要的读取流；非 `Stat` 实现与 `ErrCommitted`
  调用方仍无法获知已提交对象信息，盲目重试可能产生孤儿对象。
- 建议：`file.Service.Upload` 在 `errors.Is(err, ErrCommitted)` 时返回携带
  已提交 `Info` 的错误或专用结果类型，并在文档/HTTP 层说明“可能已写入、
  不可盲目重试”；评估把 `Stat` 提升为 `ObjectStore` 方法或导出可选 `Statter`。

### FS-15 中：存储/文件缺少指标、日志与追踪

- 严重度：中
- 状态：未修复
- 证据：`internal/pkg/storage/s3.go` 与 `internal/pkg/file/file.go`、
  `http.go` 的导入与实现中没有 OTel metrics/tracing 或 slog 记录（仅返回
  错误）；S3 重试、分片 abort 依赖 SDK 日志，`Put`/`Get`/`List` 无耗时、
  字节数、重试次数与失败分类指标（`s3.go:158-181,401-447`）；
  `HTTPHandler.Download` 非 Seek 分支忽略 `io.Copy` 错误
  （`http.go:180`），无法区分客户端断连与存储读错；`cmd/kratos-wsx-layout/providers.go:
  134-148` 的健康检查没有对象存储探针，`internal/conf/validate.go:13-56`
  也没有启动阶段连通性/桶检查。
- 影响：线上无法量化上传/下载吞吐、超限拒绝、S3 重试/限流/权限失败、
  分片中止与下载截断，故障只能通过最终 5xx 或人工检索 SDK 日志发现；
  存储依赖不可用时 `/readyz` 仍为 200，实例可能带病接流量。
- 建议：为 `storage`/`file` 注入可选 `Tracer`/`Meter`/`Logger`（或通过
  context 中的请求日志），记录操作类型、key 前缀（避免高基数完整 key）、
  结果分类、耗时与字节数；为超限、abort、截断、S3 错误码增加计数指标；
  将可选对象存储探针加入 `health.Checker`，并在启动配置启用时校验桶可达性。

### FS-16 低：非 Seek 下载仍忽略拷贝错误（Range 已返回 416）

- 严重度：低
- 状态：部分修复。
- 已修复内容：`HTTPHandler.Download` 先判定底层流是否实现 `io.ReadSeeker`；
  非 Seek 流收到非空 `Range` 头时立即返回 416 错误信封，Reason 为
  `RANGE_NOT_SUPPORTED`（`internal/pkg/file/http.go:164-169,244-245`；哨兵
  `ErrRangeNotSupported` 定义于 `file.go:35-36`）；`docs/packages/file.md`
  已同步；测试覆盖非 Seek GET/HEAD 的 Range 返回 416 且不输出全量内容
  （`internal/pkg/file/http_test.go:400-445`）。
- 仍存在：非 Seek 分支写 200 后仍执行 `_, _ = io.Copy(w, rc)`（`http.go:185`），
  忽略读/写错误且不区分客户端断连与存储读错；无 `Range` 时仍返回 200 全量
  （符合当前文档约定），未设置 `Accept-Ranges: none`。
- 影响：Range 静默降级已消除；下载中途失败/客户端断连仍无日志或指标，
  截断与读写失败无法观测。
- 建议：检查并处理 `io.Copy` 错误（区分客户端取消与存储读错并记录日志/指标），
  必要时设置 `Accept-Ranges`/`Content-Range` 语义或为 S3 提供范围读取实现。

## 结论与建议优先级

- 新增 `LocalStore`、`S3Store` 与 `file` 封装在安全路径处理、原子提交、流式
  上传限制、Range 下载与错误信封方面具备较好基础，且文档/离线测试完整；
  当前主要问题不在单点实现，而在**接入边界**与**跨实现契约一致性**：能力
  尚未进入启动装配与治理链，S3 与 Local 在元数据、错误、覆盖/冲突、能力
  接口上存在未声明差异，安全边界仍依赖调用方补齐。
- 建议优先级：
  1. **P0（先决策再接入）**：FS-01（明确默认启用策略并补齐 Wire/配置/健康/
     路由）、FS-02（配置校验与映射同步）、FS-03（文件 HTTP 接入治理链/超时/
     请求体上限）、FS-04（类型信任与 Inline 策略）、FS-07（S3 上传中止与错误
     链）、FS-11（继续补权限/限流/5xx 错误分类与桶/预签名方法映射；
     `NoSuchBucket` 误判与 List 映射已修复）。
  2. **P1（在线功能前必须收敛）**：FS-05/FS-06（key 覆盖与原始文件名）、
     FS-14（`ErrCommitted` 契约；`Stat` 可选接口已补）、FS-09（List 分页；
     ContentType/错误映射已补）、FS-10（`PresignPut` 策略与哨兵统一；
     `Presigner` 导出已补）、FS-13（共享 Local/S3 契约套件、生产装配与
     MinIO 分片/预签名 PUT；基础 MinIO 容器测试已补）、FS-15（指标/健康探针）。
  3. **P2（加固与清理）**：FS-12（依赖/API 解耦）、FS-16（`io.Copy` 错误处理；
     Range 416 已补）；FS-08 已修复，保留回归测试。
- 在完成接入前，建议在 `docs/configuration.md` 与包文档中保持“预留能力”的
  明确定位，不把当前 `storage`/`file` 视为已具备生产端到端能力；后续任何
  接入改动都应同时补充共享契约测试与安全/可观测性验证。

## 非目标

- 不修改任何实现代码、配置、生成文件、其他设计文档或包文档。
- 不评审具体业务如何组织上传权限、租户隔离或文件生命周期策略，仅指出当前
  接口与实现的边界缺口。
- 不进行真实 S3/MinIO 兼容性矩阵、性能压测或 SLO 评估；严重度为基于静态
  代码与测试覆盖的工程判断，上线前应结合目标 S3 服务与压测校准。
- 不重复 `docs/packages/storage.md` 与 `docs/packages/file.md` 已完整列出的
  字段表和逐方法说明。

## 相关文件

- 存储实现：`internal/pkg/storage/storage.go`、`internal/pkg/storage/s3.go`
- 文件封装：`internal/pkg/file/file.go`、`internal/pkg/file/http.go`
- 测试：`internal/pkg/storage/*_test.go`、`internal/pkg/file/*_test.go`
- 配置与校验：`internal/conf/conf.proto`、`internal/conf/validate.go`、
  `configs/config*.yaml`、`docs/configuration.md`
- 装配与路由：`internal/data/data.go`、`cmd/kratos-wsx-layout/providers.go`、
  `internal/server/http.go`、`internal/server/middleware.go`
- 文档与依赖：`docs/packages/storage.md`、`docs/packages/file.md`、
  `docs/packages.md`、`CHANGELOG.md`、`AGENTS.md`、`go.mod`
