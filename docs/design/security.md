# 认证与安全设计审查

- 审查对象：`仓库根`
- 代码基线：`965c738`（`main`，2026-12-20）；工作树包含后续未提交修复批次，状态与行号按当前工作区核对
- 审查日期：2026-12-20
- 审查范围：`internal/pkg/auth`、`internal/pkg/security`、`internal/conf` 的配置校验、
  `configs/` 与 `deploy/k8s/` 的安全默认值、`internal/server` 的 HTTP/gRPC 传输安全、
  `internal/pkg/ratelimit`、`internal/pkg/idempotency`、`internal/pkg/crypto`、
  `internal/pkg/random`、`internal/pkg/idgen`、`internal/pkg/mail`、
  `internal/pkg/verify`、`internal/pkg/storage`、`internal/pkg/file`，以及它们在
  `cmd/kratos-wsx-layout` 中的装配方式。
- 审查方法：静态阅读代码、配置与测试，核对调用关系、中间件顺序、错误处理与部署清单；
  不执行漏洞利用，不修改代码或其他文档。
- 严重度定义：**高** = 在典型部署或默认配置下即可导致凭据泄露、认证边界失效或
  严重的可用性/横向信任问题；**中** = 需要特定配置、多副本或浏览器场景触发，
  或属于关键防护缺失；**低** = 加固项、兼容性/可维护性风险。
- 状态口径：**已修复** = 当前代码已有完整防护并有测试/实现证据；**部分修复** =
  仅覆盖原问题的一部分路径或场景，残余风险仍存在；**未修复** = 当前实现仍可复现
  原问题。

## 1. 现状与设计意图

### 1.1 信任边界与请求流

模板把安全组件拆成“传输层过滤器 + Kratos 中间件 + 领域/存储封装”三层：

```
client / reverse proxy / cluster ingress
        │
        ▼
HTTP Filters: RequestContext → securityHeadersFilter → i18n.HTTPFilter → httpRecoveryFilter
              → stripHTTPHeadersFilter → CORS → RequestID → ClientIP
              → streamLifecycleFilter
        │
        ▼
Kratos Middleware (unary): recovery → requestContext → i18n.Language
              → unaryTimeout (streams/health skip) → tracing → traceID
              → metrics → SlowThreshold → RequestIDMiddleware
              → MetadataServer → rateLimit → auth.Server
              → i18n.Errors → validate.Validator → idempotency.Server
              → errs.Server
        │
        ▼
service → biz → data → postgres / redis
        │
        └─ 其他出站：OAuth2 Introspection / SMTP / SMS / remote logger / OTLP
           / 对象存储（LocalStore / S3Store）

gRPC：一元链同 unary；流式链由 streamServerInterceptor 组装（不含超时与幂等），
      在最终 handler 前调用 auth.StreamServer，并在每条 RecvMsg/SendMsg
      执行 protovalidate 校验。
```

关键边界：

1. **入站认证边界**：`auth.Server` / `auth.StreamServer` 位于限流之后、校验与幂等
   之前；白名单在认证中间件内判断，命中后直接放行且不写入身份。gRPC health/reflection
   通过 `withoutGovernanceExempt` 跳过超时、限流、校验与幂等，仅保留认证白名单。
2. **身份上下文边界**：认证成功由 `WithPrincipal` 写入私有 context key 与
   `consts` 的 `user_id`/`user_roles`/`tenant_id`；Principal 的 `Roles`/`Scopes`/
   `Extra`（含嵌套 map/slice/array）在写入和读取时均深拷贝；nil Principal 会清理
   残留身份键。
3. **传输与错误边界**：HTTP 统一响应信封把 `reason/message/metadata` 放在
   `data`，`meta` 仅保留请求级 ID；`i18n.Errors` 位于幂等外层，`validate.Validator`
   位于幂等之外（校验错误不进入缓存），`errs.Server()` 位于幂等内层，缓存的是
   归一化后的未翻译错误，回放时按当前语言重新翻译。流式消息在拦截器内校验。
4. **基础设施端点边界**：`/healthz`、`/readyz`、`/metrics`、`/docs`、
   `/openapi.yaml`、可选 `/debug/pprof/` 注册在 Kratos 业务中间件之外
   （`internal/server/http.go:120-135`），但仍经过 HTTP filter 层（CORS/RequestID/
   recovery 等）；gRPC health/reflection 注册在同一 `grpc.Server` 上并豁免业务治理。
5. **配置与密钥边界**：构建期 `conf.Validate` 在启动阶段校验关键配置；敏感值
   通过 `${JWT_SECRET:}`、`${DATABASE_SOURCE:}` 等占位符由环境变量或 K8s
   Secret 注入；容器以非 root、只读根文件系统、无 ServiceAccount token 运行。
   S3 配置目前仅存在于 proto 定义（`internal/conf/conf.proto:43-44,324-350`），
   未写入 `configs/`、未做启动校验、也未装配到服务。

### 1.2 认证组件与设计意图

- **Verifier / Chain**（`internal/pkg/auth/auth.go:168-262`）：抽象不透明/结构化令牌
  校验。`Chain` 先按 `DefaultTokenShape`（或可覆盖的 `TokenShape`）将令牌分类为
  JWT（恰好两个 `.` 分隔的三段非空 base64url）或 Opaque，并在调用前跳过声明不支持
  该形态的 `ShapeAwareVerifier`；`OAuth2Verifier` 声明只接受 Opaque。所有适用
  Verifier 均失败时用 `errors.Join` 聚合错误。`ErrUnavailable` 用于区分“校验依赖
  故障”与“令牌非法”，`auth.Server` 将前者映射 503
  `AUTH_VERIFIER_UNAVAILABLE`（内部保留 cause、消息不泄露），后者统一映射 401
  `invalid or expired token` 且不附带 cause。
- **JWTManager**（`internal/pkg/auth/jwt.go:11-132`）：支持 HS256/HS384/HS512
  （默认 HS256，按配置单算法白名单），固定 `WithValidMethods` 防算法混淆，要求
  `iss` 匹配、`exp` 必须存在、`sub` 非空；不包含 `jti`、`aud`、`nbf`、`typ`、
  `kid` 或密钥轮换标识，也没有撤销列表。
- **SessionManager**（`internal/pkg/auth/session.go:14-112`）：进程内不透明令牌
  （32 字节 `crypto/rand`，base64url），以原始令牌字符串为 map 键；提供 `Revoke`、
  `Len`，清理周期为 `min(ttl, 1 分钟)`，但仍只在 `Create`/`Len` 调用时惰性清理。
  未实现 `ShapeAwareVerifier`，因此启用 OAuth2 时 Session 令牌会进入 Introspection。
- **OAuth2Verifier**（`internal/pkg/auth/oauth2.go:16-221`）：RFC 7662 Introspection，
  POST 表单，可选 BasicAuth；禁止重定向、限制响应体 1 MiB、默认 2s 超时；非 200、
  网络/解码错误映射 `ErrUnavailable`，`active=false` 为普通认证失败；成功结果短期
  缓存默认 30s 且不超过令牌 `exp`；返回与缓存写入 Principal 均 Clone。缓存仍以
  原始 token 为 key，无容量上限与 singleflight；`CacheTTL` 未映射到配置。
- **Password**（`internal/pkg/auth/password.go:9-31`）：bcrypt 默认 cost 哈希与校验，
  空密码/空哈希快速失败。
- **中间件**：`auth.Server` 从 `Authorization: Bearer ...` 读取令牌；
  `StreamServer` 仅在 gRPC 流握手阶段执行同一逻辑；白名单优先匹配操作名/路径模板，
  仅在二者均不可用时回退到规范 URL 路径，避免用编码路径或 `../` 绕过路由模板。
- **授权职责**：包内提供 `Principal.HasRole` / `HasScope`
  （`internal/pkg/auth/auth.go:107-131`），但模板没有装配授权中间件；认证只回答
  “谁在调用”，业务是否按角色/scope/租户做授权检查由业务层自行决定。

### 1.3 安全中间件与传输设计意图

- **CORS**（`internal/pkg/security/security.go:32-212`）：空 `AllowedOrigins` 拒绝
  所有跨域；通配符 `*` 与 `AllowCredentials` 同时配置时启动校验报错且运行时失败
  关闭（忽略通配符）；方法与请求头使用白名单匹配，预检请求逐项过滤请求头；精确
  匹配到允许来源时补 `Vary: Origin`，通配符或未命中来源不添加。
- **RequestID**：校验入站值仅允许 1–64 位 `[A-Za-z0-9_-]`，不合法则生成 UUIDv7；
  同时写回请求头、响应头与 context，降低头注入与日志注入风险。
- **ClientIP**：默认只信 `RemoteAddr`，忽略可伪造的 `X-Forwarded-For` /
  `X-Real-IP`；仅当直连地址命中 `security.trusted_proxies` 的 IP/CIDR 时，才从右
  向左解析多条 `X-Forwarded-For`，并校验候选地址。
- **Metadata 清理/透传**：`StripHTTPHeaders`、`StripGRPCMetadata` 与
  `MetadataServer` 以大小写不敏感方式真正删除配置键（含 Kratos 命名 map header
  carrier 的兼容删除）；`MetadataServer` 只把匹配 `propagated_prefixes`（默认
  `x-md-`）的入站头复制到 Kratos metadata，并清理 `strip_headers`（默认
  `cookie`、`set-cookie`）。
- **限流**（`internal/pkg/ratelimit/ratelimit.go:1-72`）：进程内全局令牌桶，固定
  qps/burst，时钟回拨时不会产生负令牌；`DoneFunc` 为空操作，令牌在放行时消耗。
  未带身份/路由维度，也不被 `Retry-After` 或基础设施端点覆盖。
- **幂等**（`internal/pkg/idempotency/idempotency.go:1-239`）：`Idempotency-Key`
  结果去重，默认键绑定传输类型、操作名、`user_id`、`tenant_id` 与 Header 值；同一
  键的并发请求等待首个结果，瞬态取消/超时不缓存，panic 时移除 leader 并让等待者
  得到统一 500 错误。`methods` 为空时 HTTP 的 GET/HEAD/OPTIONS 自动跳过，gRPC
  业务操作（取不到 HTTP method）仍全部纳入保护；默认不绑定请求体指纹。
- **配置校验**（`internal/conf/validate.go:13-319`）：认证开启时要求 issuer/secret
  非空、ttl 为正、session_ttl 为正、OAuth2 endpoint 非空、OAuth2 timeout 为正且
  `client_id`/`client_secret` 成对设置；CORS 通配符+凭据冲突、负 max_age、非法
  trusted_proxies、非法 `allowed_methods`/`allowed_headers`/`strip_headers`
  token、`request_id.header` 非法头名、限流参数、幂等 ttl 等在启动时拒绝
  （`validate.go:121-212`）。仍未校验 OAuth2 endpoint scheme、JWT/客户端 secret
  最小长度及 S3 配置。
- **对象存储**（`internal/pkg/storage/storage.go:118-179,438-645`）：`LocalStore`
  对 key 做唯一规范形式校验（拒绝空段、`.`/`..`、反斜杠、控制字符、尾随点/空格），
  通过 `os.OpenRoot` 与逐级 `lstat` 防符号链接逃逸/TOCTOU，旧布局回退前检查跨 key
  冲突；`S3Store`（`internal/pkg/storage/s3.go:26-149`）支持静态 AK/SK/临时
  SessionToken 或外部注入 `Credentials`（IAM/STS 等），端点 scheme 需与 `Secure`
  一致，但 `Secure` 默认为 false，配置 proto 仅定义未装配。
- **文件上传下载**（`internal/pkg/file/file.go:42-443`、`http.go:20-242`）：
  `Service` 提供 `MaxSize` 流式限制、Content-Type/扩展名允许列表、显式 key
  `ValidateKey`、文件名清理与 UUIDv7 key 策略；`HTTPHandler` 是独立标准
  `net/http` 处理器，提供 multipart 上传与流式/Range 下载，未接入服务装配，也不
  经过 Kratos 认证/限流中间件。

### 1.4 已修复与已实现缓解（核对）

- **已修复：JWT 形状令牌跳过 OAuth2 与 503/401 错误分级（opaque/Session 残余见 SEC-01）**：`DefaultTokenShape`/`ShapeAwareVerifier`/
  `Chain` 路由（`auth/auth.go:173-262`）与 `OAuth2Verifier.SupportsTokenShape`
  （`auth/oauth2.go:108-111`）使 JWT 形状令牌不再外发到 Introspection；
  `auth.Server` 区分 503 `AUTH_VERIFIER_UNAVAILABLE` 与 401（`auth/auth.go:293-303`）；
  测试见 `auth/sec01_test.go:17-223`、`auth/fixes_test.go:36-104`。
- **已修复：Principal 深拷贝与身份键清理**：`Principal.Clone` 递归复制 `Extra`
  （`auth/auth.go:40-105`），`WithPrincipal`/`PrincipalFromContext` 均 Clone，nil
  Principal 清理残留身份键（`auth/auth.go:135-166`）；测试见
  `auth/fixes_test.go:106-233`。
- **已修复：本地存储 key 规范化与符号链接防护**：`ValidateKey`/`validateKey`
  （`storage/storage.go:118-146`）、`ensureWithin` 逐级拒绝 symlink
  （`storage/storage.go:156-179`）、`os.OpenRoot` 操作（`storage/storage.go:356-416`）、
  旧布局跨 key 冲突保护（`storage/storage.go:181-299`）；测试见
  `storage/security_atomic_test.go:13-100`、`storage/hardening_test.go:13-124`。
- **已修复：文件上传文件名清理与路径/大小限制（Content-Type 残余见 SEC-23）**：`sanitizeFilename`
  （`file/file.go:182-204`）、显式 key 与生成 key 均走 `ValidateKey`
  （`file/file.go:265-269,309-311`）、`limitReader` 流式超限拒绝并避免提交
  （`file/file.go:293-320,337-364`）；测试见 `file/file_test.go:138-384`、
  `file/http_test.go:138-281`。Content-Type 信任与默认无限制仍见 SEC-23。
- **已修复：密文 `v1:` 版本前缀与 RSA 输入上限（旧格式兼容残余见 SEC-17）**：新密文带 `v1:` 前缀
  （`crypto/crypto.go:21-27,84-99`），带前缀密文只接受 32 字节密钥
  （`crypto/crypto.go:106-136`）；RSA 密钥 2048–4096 位、明文/密文长度上限
  （`crypto/crypto.go:199-323`）；测试见 `crypto/crypto_test.go:185-211,240-256,398-440`。
  旧密文派生密钥兼容、MD5 导出等仍见 SEC-17。
- **认证失败关闭**：缺少 transport/Bearer/Verifier/Principal 时失败；非法令牌不附带
  验签或 IdP 细节；JWT 固定算法白名单并强制 iss/exp/sub（测试见
  `auth/sec01_test.go:225-297`）。
- **跨源与代理边界**：CORS 空来源拒绝且拒绝 `*`+凭据；RequestID 字符集/长度校验；
  ClientIP 默认不信转发头、可信代理启动时校验 IP/CIDR、合并多条转发头；测试见
  `security/fixes_test.go:312-360`、`security/security_test.go:299-385`。
- **敏感头清理**：HTTP 入口过滤器与 gRPC 中间件执行大小写不敏感真实删除（含命名
  map 兼容逻辑与 gRPC incoming metadata 清理）；测试见
  `security/fixes_test.go:113-242`。
- **错误与日志**：统一信封隐藏 cause；未知错误归一 500 且隐藏 gRPC >=500 消息；
  日志默认对常见敏感键/值模式脱敏；远程日志队列有界。
- **密码学与随机**：AES-256-GCM 随机 nonce+AAD、HMAC-SHA256 常量时间校验、
  RSA-OAEP SHA-256 且限制密钥与输入规模；MD5 标注非安全用途；随机/验证码用
  `crypto/rand` 且失败不回退，验证码有尝试上限/TTL/容量上限与 subject 长度上限；
  雪花 ID 处理回拨并保证成功 ID 恒大于 0。
- **邮件/短信**：拒绝 CR/LF 头注入、HTML 模板用 `html/template`、SMTP 默认 TLS 1.2
  且带用户名时在未禁用 TLS 的情况下要求 STARTTLS；短信校验头名/值、禁止重定向、
  限制响应体、默认 5s 超时。
- **基础安全响应头**：`internal/server/http.go:66-68,147-159` 的 `securityHeadersFilter`
  为全部 HTTP 响应补充 `X-Content-Type-Options: nosniff` 与
  `Referrer-Policy: no-referrer`，下游已设置的同名头不覆盖；测试见
  `internal/server/security_headers_test.go:15-60`。
- **部署默认**：Dockerfile 设 `APP_ENV=prod`、非 root；`config.prod.yaml` 开启
  鉴权、关闭 pprof；K8s StatefulSet 非 root、只读根文件系统、drop ALL
  capabilities、禁用 ServiceAccount token、Secret 注入凭据。

## 2. 问题清单

| ID | 严重度 | 状态 | 标题 | 主要证据 |
|----|--------|------|------|----------|
| SEC-01 | 高 | 部分修复 | 认证链将其他类型令牌外发到 OAuth2 Introspection，并混淆非法令牌与依赖故障 | `auth/auth.go:173-262,293-303`；`auth/oauth2.go:108-111`；`auth/session.go:21-95`；`cmd/kratos-wsx-layout/providers.go:102-131` |
| SEC-02 | 高 | 未修复 | 入站传输无 TLS 基线，部署依赖未在模板中声明的外部终止假设 | `conf/conf.proto:299-322`；`internal/server/http.go:91-116`；`internal/server/grpc.go:53-68`；`deploy/k8s/service.yaml:8-14` |
| SEC-03 | 中 | 未修复 | JWT 密钥与声明校验基线不足（无最小长度、aud、kid/轮换、撤销） | `conf/validate.go:121-145`；`auth/jwt.go:37-43,78-131`；`cmd/kratos-wsx-layout/providers.go:107-115` |
| SEC-04 | 中 | 未修复 | 基础设施端点与默认白名单暴露面过大，且位于鉴权/限流之外 | `configs/config.yaml:99-110`；`internal/server/http.go:120-135`；`internal/server/middleware.go:162-195` |
| SEC-05 | 中 | 未修复 | 认证与授权职责未闭合，Role/Scope 未被强制使用 | `auth/auth.go:107-131,135-157`；`internal/server/middleware.go:121-129` |
| SEC-06 | 中 | 未修复 | 进程内 Session 与多副本部署不一致，缺少撤销接口与容量边界 | `auth/session.go:14-112`；`deploy/k8s/statefulset.yaml:9`；`configs/config.yaml:111-114` |
| SEC-07 | 中 | 未修复 | OAuth2 缓存以原始令牌为键、无容量/并发合并，撤销与配置边界不清 | `auth/oauth2.go:37-53,114-121,184-221`；`conf/conf.proto:163-174`；`cmd/kratos-wsx-layout/providers.go:120-125` |
| SEC-08 | 中 | 未修复 | 长连接流只在握手认证，令牌过期/撤销后流仍持续 | `auth/auth.go:319-330`；`internal/server/stream.go:27-58`；`internal/server/http.go:139-144,165-188` |
| SEC-09 | 中 | 未修复 | 限流为全局单机令牌桶，缺少身份/路由维度与分布式语义 | `ratelimit/ratelimit.go:1-18,28-72`；`internal/server/middleware.go:118-120`；`configs/config.yaml:162-168` |
| SEC-10 | 中 | 未修复 | 幂等存储单机、无界，默认不绑定请求体且 gRPC 读操作语义不一致 | `idempotency/idempotency.go:34-52,122-134,192-224`；`internal/server/middleware.go:136-147` |
| SEC-11 | 中 | 部分修复 | 验证码默认无重发冷却、仅进程内存储、subject 归一化契约缺失 | `verify/verify.go:30-39,118-189,191-244` |
| SEC-12 | 中 | 部分修复 | CORS 仓库默认使用 `*`，与“安全默认空来源”的设计意图不一致 | `configs/config.yaml:124-146`；`deploy/k8s/configmap.yaml:88-108`；`security/security.go:116-212` |
| SEC-13 | 中 | 部分修复 | metadata/header 信任边界过宽：Authorization 不清理、任意 `x-md-*` 可注入 | `configs/config.yaml:152-161`；`security/security.go:444-550`；`internal/pkg/client/http.go:333-349` |
| SEC-14 | 中 | 未修复 | 日志与远程日志存在 PII/凭据泄露与传输/响应读取风险 | `logger/middleware.go:22-85`；`logger/remote.go:38-63,145-165`；`configs/config.yaml:36-42` |
| SEC-15 | 中 | 未修复 | 密码与登录防护只有基础原语，缺少 cost 约束与按身份防爆破契约 | `auth/password.go:9-31`；`ratelimit/ratelimit.go:1-72` |
| SEC-16 | 中 | 未修复 | 出站 OAuth2/SMTP/SMS 的明文与 TLS 策略边界不严 | `auth/oauth2.go:56-59`；`mail/sms.go:73-87,144-152`；`mail/mail.go:32-64,145-159,215-229` |
| SEC-17 | 低 | 部分修复 | 密码学兼容回退与非安全算法导出扩大误用面 | `crypto/crypto.go:59-71,106-136,180-197,199-323` |
| SEC-18 | 低 | 未修复 | 标识生成语义与失败值可能被误用作不可猜测凭证或产生重复 ID | `idgen/snowflake.go:55-155`；`idgen/uuid.go:21-48`；`security/security.go:386-391` |
| SEC-19 | 低 | 部分修复 | 配置校验与安全响应头存在缺口，默认值与运行时行为不一致 | `conf/validate.go:121-212`；`configs/config.yaml:90-92`；`internal/server/http.go:66-68,147-159`；`response/response.go:54-110` |
| SEC-20 | 高 | 未修复 | HTTP WebSocket 在鉴权/限流中间件之前完成 Upgrade | `api/todo/v1/todo_http.pb.go:160-173`；`internal/server/http.go:91-99`；`internal/server/middleware.go:118-129` |
| SEC-21 | 中 | 未修复 | 文件 HTTP 上传下载处理器脱离统一鉴权/限流/幂等边界 | `internal/pkg/file/http.go:95-141,146-181`；`internal/server/http.go:91-110` |
| SEC-22 | 中 | 未修复 | S3 配置与凭证处理未闭合：`secure` 默认关闭、HTTP endpoint 与静态凭据缺少校验 | `conf/conf.proto:43-44,324-350`；`conf/validate.go:12-62`；`storage/s3.go:26-54,92-149,316-342` |
| SEC-23 | 中 | 未修复 | 文件上传/下载信任声明的 Content-Type 与扩展名，缺少魔数校验与安全默认 | `file/file.go:42-56,206-254,283-292`；`file/http.go:120-125,164-170,198-209` |

### SEC-01 [高][部分修复] 认证链将其他类型令牌外发到 OAuth2 Introspection，并混淆非法令牌与依赖故障
- **证据**：`auth/auth.go:173-262` 新增 `TokenShape`/`ShapeAwareVerifier`，`Chain`
  按形态跳过不支持该形态的 Verifier；`auth/oauth2.go:108-111` 让 OAuth2 仅接受
  Opaque；`auth/sec01_test.go:54-115` 证明非法 JWT 不再访问 IdP 且映射 401。
  `cmd/kratos-wsx-layout/providers.go:102-131` 仍按 JWT → Session → OAuth2 顺序构造 Chain，
  Session 未实现 `ShapeAwareVerifier`，`auth/session.go:49-95` 生成的 32 字节
  opaque 令牌及任意其他 opaque 令牌仍会进入 `OAuth2Verifier.Verify`
  （`auth/oauth2.go:114-125` 直接发送表单 `token`）；`Chain.Verify` 仍用
  `errors.Join` 聚合全部失败（`auth/auth.go:244-261`），只要聚合错误包含
  `ErrUnavailable` 就由 `auth/auth.go:293-299` 返回 503。`DefaultTokenShape`
  （`auth/auth.go:183-206`）只按 `a.b.c` 形状判断，形如 `a.b.c` 的 opaque 令牌
  会被判为 JWT（注释允许覆盖，但默认配置未覆盖）。Introspection 仍无令牌长度上限、
  熔断或独立限流。
- **影响**：
  1. 启用 OAuth2 后，JWT 形状令牌（含畸形/过期 JWT）不再外发，但格式正常的
     Session 令牌和任何三段式以外的 opaque 令牌仍会发送给外部 IdP，扩大凭据/
     令牌泄露面（IdP 访问日志、代理与监控可见），并让无效请求放大 IdP 负载。
  2. JWT 形状失败已能稳定返回 401 且不泄露 cause；但 opaque 令牌同时命中本地
     Verifier 拒绝与 OAuth2 不可用时仍因聚合错误返回 503，依赖状态可被探测，
     “非法令牌”与“服务故障”的语义在 opaque 路径上仍混合。
- **建议**：为 SessionManager 增加明确的形状/前缀标记（或独立的 `ShapeAwareVerifier`
  实现），让 Session 令牌不进入 Introspection；将 opaque 令牌错误进一步区分
  “本地已明确拒绝/依赖不可用/不适用”，仅当没有任何适用 Verifier 能给出确定结论
  时才暴露 503；为 Introspection 增加令牌长度上限、独立限流与熔断，并补充
  “Session/opaque 模式路由与依赖故障分级”测试。

### SEC-02 [高][未修复] 入站传输无 TLS 基线，部署依赖未在模板中声明的外部终止假设
- **证据**：`conf/conf.proto:299-322` 的 `Server.HTTP`/`Server.GRPC` 只有
  network/addr/timeout，没有证书、TLS 或 mTLS 配置；`internal/server/http.go:91-116`
  与 `internal/server/grpc.go:53-68` 未传任何 TLS ServerOption；默认监听
  `0.0.0.0:8000`/`0.0.0.0:9000`；`deploy/k8s/service.yaml:8-14,26-32` 直接暴露
  HTTP 80/8000 与 gRPC 9000 端口；`configs/config.prod.yaml` 没有相应 TLS 或反代
  前置声明。wsx 也只在 Kratos HTTP 明文监听上注册 `/ws`，仓库未接入 wsx 的
  `RequireTLS`/代理解析等选项；`validateWS` 虽强制 `ws.addr` 为回环地址（见
  SEC-19），但 wsx 当前采用 handler-only 模式，不绑定该地址的内部监听。
- **影响**：Bearer JWT、Session Token、OAuth2 客户端凭据（出站）、数据库 DSN
  与 Redis 密码若没有外部 Ingress/Service Mesh 强制 TLS，会以明文在网络上传输；
  gRPC 服务间调用同样默认明文；错误配置时模板不会拒绝启动，安全完全依赖未写入
  仓库的外部基础设施。
- **建议**：至少提供可选的入站 TLS 配置（cert/key 路径或 TLS 版本/客户端认证
  策略）或提供启动时强制检查“已声明由外部 TLS 终止”的显式开关/配置项；在文档
  与 deployment 清单中把 TLS 终止、私有端口、网络策略列为生产前置条件，并为
  例外提供显式 `insecure` 开关而不是静默默认。

### SEC-03 [中][未修复] JWT 密钥与声明校验基线不足
- **证据**：`conf/validate.go:121-131` 只检查 `auth.secret` 去除空白后非空；
  `auth/jwt.go:37-43` 只检查非空，未限制密钥长度/熵；`auth/jwt.go:78-131`
  签发与校验没有 `aud`、`jti`、`typ` 校验，也没有 `kid`/多密钥验证；虽然
  `JWTOptions.SigningMethod` 支持 HS256/HS384/HS512（`auth/jwt.go:65-76`），
  `conf/conf.proto:145-175` 无对应字段，`cmd/kratos-wsx-layout/providers.go:107-115` 固定
  使用默认 HS256，未暴露签名算法或密钥轮换配置；JWT 没有撤销列表，`Revoke` 只
  存在于 Session。`auth/sec01_test.go:225-297` 覆盖 iss/secret/exp/alg 基线，但
  不覆盖 aud/kid/密钥长度。
- **影响**：低熵共享密钥可被离线暴力破解；同一 Issuer 下不同受众/客户端的
  令牌可被跨服务重放；密钥泄露后只能立即替换单一 Secret 并让所有已签发令牌
  失效，缺乏平滑轮换与应急撤销；`admin` 等角色完全由令牌自声明（通过签名
  信任链）决定，缺少受众约束会放大跨系统令牌误用风险。
- **建议**：启动校验强制 HMAC 密钥最小长度（例如 >=32 字节）并拒绝明显占位/
  重复值；引入 `aud` 与 `typ` 校验、`jti` 与短 TTL/撤销策略；支持 `kid` 与
  多密钥验证（新签用新密钥、旧密钥过渡验证）并记录轮换流程；暴露签名算法配置
  或提供 RS256/ES256/外部 JWKS 选项；补充密钥长度与 `aud` 不匹配的负向测试。

### SEC-04 [中][未修复] 基础设施端点与默认白名单暴露面过大，且位于鉴权/限流中间件之外
- **证据**：`configs/config.yaml:99-110` 与 `deploy/k8s/configmap.yaml:68-79`
  默认白名单包含 `/metrics`、`/docs`、`/swagger`、`/openapi.yaml`、`/debug/pprof`
  以及 gRPC health/reflection；`internal/server/http.go:120-135` 通过
  `srv.Handle`/`HandlePrefix` 直接注册 metrics、health、pprof、OpenAPI 文档，
  这些路由只经过 HTTP filter 而不经过 Kratos 鉴权与限流中间件；
  `configs/config.dev.yaml:14-15` 开启 pprof，生产关闭但白名单仍保留。
  `internal/server/middleware.go:162-195` 又通过 `withoutGovernanceExempt` 让
  gRPC health/reflection 跳过业务超时、限流、校验与幂等，仅保留认证白名单。
- **影响**：生产默认暴露指标与 API 文档（内部拓扑、接口枚举信息）；一旦运维
  误开 `server.pprof`，`/debug/pprof/` 可在无鉴权下获取堆/goroutine/分配 profile，
  其中可能包含 Session/OAuth2 缓存中的原始令牌（两者仍以原始 token 作为 map
  键）、请求参数与业务数据；gRPC reflection 白名单在启用反射时允许未认证枚举
  服务；这些端点既不受业务限流，gRPC health/reflection 还显式豁免治理链。
- **建议**：将管理/观测端点拆分到独立监听地址或由网络策略/Ingress 访问控制
  保护；生产白名单移除 `/debug/pprof`，并让 pprof 在非 dev 环境无法仅靠配置
  无意开启或必须配合独立 admin 认证；metrics/docs/openapi/reflection 按需显式
  开放并记录安全前提；仅对 gRPC health 保留必要豁免，reflection 按需启用并单独
  限流。

### SEC-05 [中][未修复] 认证与授权职责未闭合，Role/Scope 未被强制使用
- **证据**：`auth/auth.go:107-131` 定义 `HasRole`/`HasScope`，但全仓库非测试
  代码只在定义处出现（`grep` 未发现调用）；`internal/server/middleware.go:121-129`
  只装配 `auth.Server`；`WithPrincipal`（`auth/auth.go:135-157`）同步
  `user_roles` 与 `Extra["tenant"]` 到 context，但服务/用例没有统一授权拦截或
  默认拒绝策略；OAuth2 的 `Scopes` 来自 IdP `scope` 字段（`auth/oauth2.go:172-180`），
  未经业务校验。新文件 HTTP 处理器与 WebSocket 握手还存在鉴权绕过（SEC-20/21），
  会进一步放大授权缺口。
- **影响**：任何通过认证的调用方都可以调用所有业务接口（包括流式接口），
  OAuth2 scope 与角色只是“可读元数据”，容易被误解为已生效的权限控制；多租户
  隔离取决于业务是否显式校验 `tenant_id`，若遗漏会造成越权访问；流式与普通
  接口若各自实现授权，容易出现不一致。
- **建议**：明确“模板只提供认证，授权由 biz 强制实现”并在文档/接口清单中列出
  默认拒绝建议；提供可复用的授权中间件或 service 层 helper（按 operation +
  role/scope/tenant 校验，未知配置失败关闭），为示例 Todo 接口给出授权示例与
  测试；区分认证错误 401 与授权错误 403，禁止仅依赖前端隐藏入口。

### SEC-06 [中][未修复] 进程内 Session 与多副本部署不一致，缺少撤销接口与容量边界
- **证据**：`auth/session.go:21-45` 使用进程内 `map[string]sessionEntry` 保存
  Session；`auth/session.go:79-95` 只查本进程 map；`auth/session.go:14,36-39,60-64`
  将清理周期限制为 `min(ttl, 1 分钟)` 但仍只在 `Create` 时惰性触发（`Len` 触发
  一次清理，`Verify` 仅删除过期命中项）；`Revoke` 仅在包内 API
  （`auth/session.go:98-102`），项目没有暴露注销/管理接口；默认配置
  `session_enabled: true`（`configs/config.yaml:111-114`、`deploy/k8s/configmap.yaml:80-81`），
  `deploy/k8s/statefulset.yaml:9` 默认 `replicas: 2`。
- **影响**：Pod A 创建的 Session Token 在 Pod B 验证失败，用户表现为随机 401，
  迫使使用粘性会话或单副本；过期条目在无新 `Create`/`Len` 时不清理，结合
  无每用户会话数上限可造成内存增长；Session Token 以原始字符串作为 map 键
  存在堆中，pprof/内存转储可泄露；服务重启会丢失全部会话；无法调用 `Revoke`
  实现登出/禁用。
- **建议**：在多副本模板中默认禁用 Session 或提供 Redis/数据库共享存储实现，
  以令牌哈希（如 SHA-256）作为存储键并设置容量/每用户上限与 TTL 索引；明确
  提供注销/撤销 API 或至少明确“Session 仅单实例示例”；补充多副本与内存
  清理的集成测试。

### SEC-07 [中][未修复] OAuth2 缓存以原始令牌为键、无容量/并发合并，撤销与配置边界不清
- **证据**：`auth/oauth2.go:42-53` 缓存为 `map[string]oauth2CacheEntry`，
  `auth/oauth2.go:114-121,192-221` 直接以原始 token 作为 key；清理只在写缓存
  且到达 `nextCleanup` 时执行（`206-216`），没有容量上限；`Verify` 未命中时
  未使用 singleflight，多个并发请求会同时访问 IdP；`OAuth2Options.CacheTTL`
  （`auth/oauth2.go:31-32,78-81`）未映射到 `conf.Auth.OAuth2`
  （`conf/conf.proto:163-174` 只有 timeout），`cmd/kratos-wsx-layout/providers.go:120-125`
  也未传入；`validateAuth` 已校验 `oauth2.timeout` 为正值与 client_id/client_secret
  成对（`conf/validate.go:143-150`），但 `cache_ttl` 映射与 endpoint scheme/HTTPS
  校验仍缺。当前已把非 200/网络/解码错误映射为
  `ErrUnavailable`（`auth/oauth2.go:127-151`），并在缓存读写时 Clone Principal
  （`auth/oauth2.go:189,203,217-219`）。
- **影响**：缓存中的原始令牌在堆转储或 metrics/pprof 场景下可被读取；缓存
  容量无界，频繁变化的大量有效令牌可放大内存；令牌被 IdP 撤销后最多 30s
  内仍被接受且无法按部署调整；恶意或故障流量可重复打穿缓存造成 IdP 放大；
  错误配置的 `http://` endpoint 会让 BasicAuth 客户端密钥与令牌明文出站。
- **建议**：缓存键改为令牌哈希，使用有界 LRU/容量上限与定时/读时清理；对
  相同令牌加入 singleflight；暴露并校验 `cache_ttl`，继续校验 `timeout`（已 >0）并
  强制 `https://` endpoint（提供显式测试例外）；记录并监控缓存命中率/撤销
  窗口；对不可用/非 200 增加熔断与告警。

### SEC-08 [中][未修复] 长连接流只在握手认证，令牌过期/撤销后流仍持续
- **证据**：`auth/auth.go:319-330` 的 `StreamServer` 只在流建立时执行一次
  `Server` 校验并写入 context；`internal/server/stream.go:27-58` 的流拦截器
  在握手阶段调用 `authInterceptor`，之后只做消息校验与停机取消；
  `internal/server/http.go:139-144,165-188` 对 HTTP 流只跟踪停机生命周期，
  没有最大连接时长或重新校验；`streamingHTTPPaths` 仍硬编码 `/v1/todos/watch`
  与 `/v1/todos/sync`，与 proto 路由存在漂移风险（`streamingHTTPOperations`
  已改为从生成代码派生，仅用于一元超时跳过，见 `middleware.go:153-160`）。
  Principal 已带 `ExpiresAt`/`Provider`（`auth/auth.go:31-38`、`jwt.go:121-131`、
  `oauth2.go:181-183`、`session.go:65-72`），但流层未使用。wsx `/ws` 路由同样
  只在连接建立时调用一次 `auth.Verifier.Verify`（成功后用 `Principal.Subject`
  设置 wsx 客户端名），连接存活期间不重查令牌过期或会话撤销（见 `docs/wsx.md`
  的 TTL 小节）。
- **影响**：持有较短 TTL 令牌或被撤销令牌的客户端可在令牌过期后继续维持
  SSE/WebSocket/gRPC 长连接并执行收发，直到主动断开或服务停机；长时间流占用
  连接资源且无每用户并发流上限；附件路径硬编码若与 proto 不同步，可能导致
  流超时被截断或停机无法及时取消。
- **建议**：为流定义最大生命周期、空闲超时与周期性 Principal 过期/撤销检查
  （至少在每次消息处理前检查 `ExpiresAt`，并接入共享撤销源）；认证结果中
  保留 `Provider`/expiry 供流层判断；限制每身份/连接数的流配额；从生成代码
  或 proto 元数据派生流式路径集合，消除硬编码路径。

### SEC-09 [中][未修复] 限流为全局单机令牌桶，缺少身份/路由维度与分布式语义
- **证据**：`ratelimit/ratelimit.go:1-18` 明确说明单进程内存、各副本独立计数；
  `ratelimit/ratelimit.go:28-72` 仅一个全局 qps/burst 桶，无 key 维度、无
  `Retry-After` 注入；`internal/server/middleware.go:118-120` 在认证之前装配，
  且 `configs/config.yaml:162-168` 默认单桶 `qps: 100/burst: 200`；HTTP 基础
  设施端点位于业务中间件之外，gRPC health/reflection 通过
  `withoutGovernanceExempt` 豁免限流（`middleware.go:162-195`）。
- **影响**：单一客户端或突发流量可占满全局限额，造成其他调用方饥饿；登录/
  验证码/密码校验等高风险接口没有单独按账号/IP 限流，认证前限流只能按全局桶
  粗粒度防护，无法阻止分布式暴力尝试；N 个副本的总放行量变成 N 倍；客户端
  无法从响应识别限流原因（虽然 Kratos `ErrLimitExceed` 为 429 `RATELIMIT`，
  但缺少可重试信息）。
- **建议**：提供按 IP/用户/操作/租户的键控限流器与路由级配置，至少为认证与
  验证码接口设置更严格的独立预算；支持 Redis/共享限流实现或明确单机边界；
  对 429 增加 `Retry-After`/metadata 并记录审计指标；考虑在认证后按 Principal
  限流，同时保留认证前按 IP 的粗粒度保护。

### SEC-10 [中][未修复] 幂等存储单机、无界，默认不绑定请求体且 gRPC 读操作语义不一致
- **证据**：`idempotency/idempotency.go:1-7` 声明仅进程内存、多副本不共享；
  `Store.entries`（`35-52`）无容量上限与后台清理，只在 `Do` 时清理
  （`110-120`）；`deriveKey`/`defaultKey`（`169-202`）默认 key 不含请求体摘要；
  `MiddlewareOptions.Fingerprint`/`KeyFunc` 存在（`122-134`），但
  `internal/server/middleware.go:136-147` 装配时未传入；`shouldProtect`
  （`204-224`）在 `methods` 为空时对 HTTP 排除 GET/HEAD/OPTIONS，但对取不到
  method 的 gRPC 业务操作全部返回 true，`Required=true` 时仍要求 gRPC 读操作
  也带 `Idempotency-Key`（gRPC health/reflection 目前已豁免，见
  `middleware.go:162-195`）；非瞬态错误结果也会缓存 TTL；
  `configs/config.yaml:169-177` 默认 `required: false`。当前
  `middleware.go:130-149` 已将校验置于幂等外层、i18n.Errors 置于幂等外层，
  校验错误不再被缓存且回放错误可按请求语言翻译，但上述存储/键语义未变。
- **影响**：多副本部署下同一幂等键可被不同 Pod 各执行一次，重复扣款/创建等
  副作用仍可能发生；客户端可用随机超长键与大量唯一键造成 map 增长与响应对象
  内存驻留（默认 10 分钟）；相同键提交不同请求体默认返回旧响应，存在误用数据
  的风险；gRPC 与 HTTP 的保护范围/必填语义不一致；失败的 5xx 结果缓存会延迟
  重试恢复。
- **建议**：提供共享存储（Redis/DB）或明确单副本边界；限制键长度与条目数，
  增加定期清理/淘汰；写操作默认纳入请求指纹（可配置哈希算法）并拒绝同键不同
  指纹；仅缓存可重放的成功/特定确定性错误，或增加可重试分类；区分 HTTP 写
  方法与 gRPC 操作保护规则，暴露 `methods` 清晰语义并补充跨副本测试。

### SEC-11 [中][部分修复] 验证码默认无重发冷却、仅进程内存储、subject 归一化契约缺失
- **证据**：`verify/verify.go:30-39,78-103` 默认 `Cooldown` 为 0，未配置时
  `Issue` 仍可在有效期内覆盖同一 subject，但已补齐 `MaxSubjects`/
  `MaxSubjectLength` 默认值并按唯一 subject 计数；`verify/verify.go:118-126`
  拒绝空/超长 subject；`Issue` 在锁外生成随机数、锁内复核冷却与容量
  （`128-189`）；`Verify` 使用常量时间比较并限制尝试次数（`213-244`）；
  `Manager` 仍为进程内 map 与 cooldowns map，`cleanupLocked` 周期性清理
  （`246-265`）。subject 仍未做大小写/空白/格式规范化，只做 `TrimSpace` 判空。
- **影响**：默认配置下同一 subject 仍可在有效期内反复触发重发与重置尝试次数，
  配合无按账号/IP 的验证码发送/校验限流，增加短信/邮件轰炸与验证码暴力尝试
  风险；多副本下验证码签发与校验落在不同 Pod 会直接失败（或被迫粘性路由），
  各副本独立计数也会放大尝试次数；subject 若未在业务层规范化（邮箱大小写、
  空白、手机号格式），可绕过冷却与容量语义。
- **建议**：默认 `Cooldown` 设为不小于 TTL 或提供安全默认；在 API 契约中强制
  subject 规范化并拒绝控制字符（当前已限制长度/空值）；提供共享存储实现
  （Redis TTL + 原子计数/HMAC 存储）或明确单实例限制；将发送与校验接入按
  subject/IP 的限流，并统一错误映射避免向客户端区分过多内部状态。

### SEC-12 [中][部分修复] CORS 仓库默认使用 `*`，与“安全默认空来源”的设计意图不一致
- **证据**：`security/security.go:33-43,116-147` 规定空 `AllowedOrigins` 拒绝
  跨域、`*`+凭据启动校验报错且运行时失败关闭；精确匹配到允许来源时添加
  `Vary: Origin`（`security/security.go:172-176`）；但
  `configs/config.yaml:124-146` 与 `deploy/k8s/configmap.yaml:88-108` 默认启用
  CORS 且 `allowed_origins: ["*"]`，同时允许 `Authorization`、`Idempotency-Key`
  与 `x-md-global-` 请求头；`security/security.go:181-207` 预检仍直接返回
  204/403，早于 `RequestID` 过滤器执行（`internal/server/http.go:70-84` 顺序为
  CORS 在 RequestID 之前）；通配符来源和未命中来源的响应仍不设置
  `Vary: Origin`。
- **影响**：默认配置允许任意网页来源发起跨域请求并读取响应；虽然
  `allow_credentials: false` 阻断了浏览器自动携带 Cookie 的组合，但一旦运维
  误开凭据（启动校验会阻止 `*`，但替换为显式来源后其他来源仍需治理）或前端
  将令牌暴露给脚本，跨域数据读取面扩大；预检响应绕过 RequestID 与统一响应
  头，日志/排障与安全头不完整；禁止来源/通配响应缺少 `Vary: Origin` 时可能被
  共享缓存错误复用。
- **建议**：生产默认改为显式来源列表（空表示拒绝），把 `*` 仅保留在开发
  示例并加显式注释/校验；为所有带 Origin 的响应补 `Vary: Origin`；预检路径
  也写入 RequestID 与必要的安全响应头；增加 CORS 与凭据组合、Vary、预检顺序
  的集成测试。

### SEC-13 [中][部分修复] metadata/header 信任边界过宽：Authorization 不清理、任意 `x-md-*` 可注入
- **证据**：`configs/config.yaml:152-161` 默认只清理 `cookie`、`set-cookie`；
  `security/security.go:438-550` 的 `MetadataServer` 把任何匹配
  `propagated_prefixes` 的入站头复制进服务端 metadata，默认前缀 `x-md-`；
  `internal/pkg/client/http.go:333-349` 将服务端 metadata 中 `x-md-global-*`
  透传到出站 HTTP 请求。已修复部分是 `StripHTTPHeaders`/`StripGRPCMetadata`/
  `MetadataServer` 在 HTTP 与 gRPC 两端执行大小写不敏感的真实删除（含命名 map
  header carrier 兼容逻辑，`security/security.go:444-494,552-607`），测试见
  `security/fixes_test.go:113-242`。但 `Authorization` 在认证中间件
  （`internal/server/middleware.go:121-129`）之后仍保留在请求头/传输上下文；
  HTTP 入口 `stripHTTPHeadersFilter`（`internal/server/http.go:69,146-163`）
  只删除配置项。
- **影响**：客户端可自行注入任意 `x-md-*` 头，若下游服务把该前缀当作可信
  内部元数据（用户、租户、追踪上下文）会造成身份/租户伪造或跨请求污染；
  `Authorization` 等凭据头在认证后仍可被业务 handler、日志或错误输出读取，
  增加凭据扩散面；默认 strip 列表未覆盖 `proxy-authorization` 等敏感头。
- **建议**：将透传规则从“前缀复制”收敛为明确白名单与来源标记，并规定
  metadata 一律视为不可信输入（下游必须重新校验/签名）；认证完成后按需在
  安全边界剥离 Authorization（若业务不需要），或将认证中间件读取的令牌与
  请求头分离；扩充默认清理头并验证重复/大小写变体；增加客户端伪造
  `x-md-*` 不改变下游信任判断的测试。

### SEC-14 [中][未修复] 日志与远程日志存在 PII/凭据泄露与传输/响应读取风险
- **证据**：`internal/pkg/logger/middleware.go:22-85` 的 `SlowThreshold`
  对每个请求打印 `server request`，包含 `redactArgs(req)`（对请求对象做
  `fmt`/`String` 后正则脱敏）与完整 `error`；`logger/redact.go:11-31,52-91`
  依赖固定键名与正则模式，未覆盖邮箱、手机号、验证码、证件号等业务 PII，也无法
  识别结构体中未按默认命名的敏感字段；`logger/remote.go:38-63,145-165` 未禁止
  重定向、未限制响应体大小（`io.Copy(io.Discard, resp.Body)` 无 LimitReader）；
  `configs/config.yaml:36-42` 与 `deploy/k8s/configmap.yaml:30-34` 默认
  `log.remote.insecure: true`（启用远程日志且未写 scheme 时使用 http）；
  `configs/config.yaml:71-80` 的 tracing 基础默认同样为 `insecure: true`
  （prod 覆盖为 false，K8s 示例显式 true）。
- **影响**：默认 access log 级别记录全部请求参数，容易把密码重置令牌、验证码、
  个人数据写入日志或远程日志；正则脱敏可能被转义/序列化格式绕过；远程日志
  若启用且使用 `insecure: true`，日志内容与自定义鉴权头可明文传输；恶意或
  被劫持的日志接收端可通过重定向把日志与头部转发到其他主机，或返回超大/
  无限响应体耗尽转发 goroutine；错误 cause 可能带出底层地址/响应细节。
- **建议**：默认降低请求参数日志（仅 debug 或显式 opt-in），提供基于 proto
  字段选项/allowlist 的结构化脱敏而非仅正则；将认证、验证码、密码相关字段
  列入默认敏感集合并在测试中覆盖；远程日志强制显式 scheme、默认 HTTPS、
  禁止重定向、限制响应体并校验 header 注入；错误日志仅记录归一化后的
  reason/code 与受控 cause。

### SEC-15 [中][未修复] 密码与登录防护只有基础原语，缺少 cost 约束与按身份防爆破契约
- **证据**：`auth/password.go:9-31` 暴露 `HashPasswordWithCost` 透传任意 cost，
  默认仅 `bcrypt.DefaultCost`，没有最小/最大 cost 校验；模板没有登录用例/
  密码策略/按账号或 IP 的失败计数（`ratelimit` 仅全局单机桶，`verify` 仅针对
  验证码）；`HashPassword` 只拒绝空密码，不处理 bcrypt 72 字节截断/超长输入
  语义，也没有防用户名枚举的虚拟哈希比较流程。
- **影响**：若业务把 cost 配置为 `MinCost`，密码哈希抗离线破解能力显著下降；
  若配置为极高 cost，登录接口可被并发请求放大为 CPU 拒绝服务；缺少按身份
  限流与恒定时间失败路径，真实用户不存在与密码错误的响应/耗时差异可用于
  枚举账号，在线爆破也没有统一约束；模板使用者可能误以为已有认证组件就
  具备完整登录安全。
- **建议**：暴露经过校验的 cost 配置（建议默认 12 且限制最小/最大范围），
  对密码长度上限与 bcrypt 72 字节限制做明确错误/预哈希策略；在登录场景提供
  可复用的按账号+IP 限流、失败递增退避与用户名不存在时的固定成本 dummy
  hash；在安全文档中明确“认证原语不等于完整账号体系”，并增加相应测试。

### SEC-16 [中][未修复] 出站 OAuth2/SMTP/SMS 的明文与 TLS 策略边界不严
- **证据**：`auth/oauth2.go:56-63` 只校验 Introspection Endpoint 去除空白后
  非空，不校验 scheme/Host，允许 `http://` 并默认携带 BasicAuth 客户端凭据
  与令牌；`mail/sms.go:73-87` 的 `validateEndpoint` 同时允许 `http` 与
  `https`，`mail/sms.go:144-152` 会把自定义鉴权 header 与短信内容发往该
  endpoint（已禁止重定向、限制 1 MiB 响应体、默认 5s 超时，见
  `mail/sms.go:37,43-71,89-92,156-166`）；`mail/mail.go:215-229` 在
  `TLSDisabled` 且配置了 `Username` 时跳过 STARTTLS 并仍会走
  `smtp.PlainAuth`；`mail/mail.go:145-159` 克隆用户提供的 `TLSConfig` 但不阻止
  `InsecureSkipVerify`；`mail/mail.go:32-64` 只检查 CR/LF，不校验邮箱地址格式。
- **影响**：缺省或误配的 `http://` 端点会使 OAuth2 客户端密钥、Bearer Token
  与短信正文/鉴权头在网络上明文传输；禁用 TLS 同时使用 SMTP 认证会把密码
  暴露到明文连接；`InsecureSkipVerify` 会静默关闭证书校验；不严格校验地址
  可能导致信封注入/多收件人解析歧义（CR/LF 已覆盖，其他分隔符仍有业务风险）。
- **建议**：OAuth2/SMS 默认只允许 `https://` 并提供显式 `allow_insecure_http`
  测试开关；`SMTPSender` 在 `TLSDisabled` 且配置 Username 时直接返回配置错误，
  并拒绝/显式警告 `InsecureSkipVerify`；按 RFC 校验邮箱地址并限制长度/域名；
  为所有出站客户端统一禁止重定向、限制响应体、设置超时并记录安全失败指标。

### SEC-17 [低][部分修复] 密码学兼容回退与非安全算法导出扩大误用面
- **证据**：已修复部分为新密文统一带 `v1:` 版本前缀
  （`crypto/crypto.go:21-27,78-99`），`DecryptWithAAD` 对带前缀密文强制要求
  32 字节密钥、不再使用旧派生回退（`crypto/crypto.go:106-123`）；RSA 生成限定
  2048–4096 位（`crypto/crypto.go:23-26,199-217`），解析拒绝 <2048 位
  （`220-285`），`RSAEncrypt` 限制明文块大小、`RSADecrypt` 限制密文长度
  （`287-323`）；测试见 `crypto/crypto_test.go:185-211,240-256,398-440`。
  残余：无 `v1:` 前缀的历史密文对任意非空非 32 字节密钥仍回退到
  `sha256.Sum256(key)`（`crypto/crypto.go:59-71,117-123`）；`MD5`/`MD5Reader`
  仍从公共包导出（`180-197`）；密文没有密钥标识，没有 Argon2/scrypt 等口令
  KDF，也没有显式的 legacy-only 解密接口或删除计划。
- **影响**：短口令或误配密钥在加密时失败、旧密文解密时却可工作，掩盖密钥
  管理错误；SHA-256 直接派生低熵口令不等于密码学 KDF，离线暴力成本低；MD5
  在公共 crypto 包中仍可能被业务误用于签名/口令/完整性安全场景；缺少 key id
  使多密钥轮换和旧密文识别仍困难（只能靠版本前缀识别新旧格式）。
- **建议**：为 `v1` 信封扩展密钥标识（如 `v1:<kid>:...`），把旧无前缀兼容
  收敛到显式 `DecryptLegacy` 并设定删除条件；禁止 legacy 路径处理新写入数据；
  将 MD5 标记 Deprecated 或移至明确非安全工具包；文档明确口令应使用
  bcrypt/Argon2 而非 AES 密钥派生；补充版本/密钥轮换与误用测试。

### SEC-18 [低][未修复] 标识生成语义与失败值可能被误用作不可猜测凭证或产生重复 ID
- **证据**：`idgen/snowflake.go:55-81` 要求调用方保证 Node 唯一，默认
  `configs/config.yaml:250-255` 的 `node` 为 `${SNOWFLAKE_NODE:0}`（仅
  K8s StatefulSet 注入 pod-index）；`idgen/snowflake.go:83-92,151-155`
  失败时 `NextID` 返回 0、`NextIDString` 返回 `"0"`；`NextIDWithError`
  （`94-149`）在回拨超过 5s 或时间戳越界时返回错误，且成功 ID 恒大于 0；
  `idgen/uuid.go:21-48` 的 `NewUUID` 在熵源失败时返回 `uuid.Nil`，
  `NewUUIDString` 返回空串（`NewUUID*WithError` 变体存在，文件 key 已使用
  `NewUUIDStringWithError`，`file/file.go:128,324-334`）；`security.RequestID`
  的 `sanitizeRequestID` 仍调用无错误返回的 `idgen.NewUUIDString`
  （`security/security.go:386-391`），熵失败可能写入空 ID；Snowflake/UUIDv7
  均为时间有序，可预测创建时间与近似顺序。
- **影响**：非 StatefulSet 的多实例若忘记设置不同 node 会产生重复 ID；
  调用方若未检查 0/空串失败值可能写入非法主键/请求 ID；把雪花 ID/时间有序 ID
  当作外部不可猜测凭证或资源授权依据时，可被枚举/预测，增加 IDOR 与信息推断
  风险。
- **建议**：在配置校验中要求生产多实例显式设置唯一 node（或提供实例注册
  分配机制）；继续推行 error 优先 API 并让关键路径（如 RequestID）检查错误；
  文档明确资源 ID 不等于授权凭证，对外资源如需防枚举应使用随机标识或
  强制授权校验。

### SEC-19 [低][部分修复] 配置校验与安全响应头存在缺口，默认值与运行时行为不一致
- **状态**：部分修复（基线 `965c738` + 当前工作树修复批次）。
- **已修复内容**：
  - `validateAuth` 校验 OAuth2 `timeout > 0`，并要求 `client_id`/`client_secret`
    同时设置或同时为空（`internal/conf/validate.go:143-150`），测试覆盖零/负
    timeout、单边凭据与合法公开/机密客户端（`internal/conf/validate_extra_test.go:113-230`）。
  - `validateSecurity` 校验 `security.cors.allowed_methods`/`allowed_headers`、
    `security.metadata.strip_headers` 为合法 RFC 7230 token，`security.request_id.header`
    非空时校验为合法头名（`validate.go:156-212`），测试覆盖非法头名/列表
    （`validate_extra_test.go:155-230`）。
  - `securityHeadersFilter` 为所有 HTTP 响应（含基础设施端点、错误与未注册路由）
    补充 `X-Content-Type-Options: nosniff` 与 `Referrer-Policy: no-referrer`，
    不覆盖下游已设置值（`internal/server/http.go:66-68,147-159`）；测试见
    `internal/server/security_headers_test.go:15-60`。
  - `validateWS` 要求 `ws.addr` 主机为回环地址（`localhost`、`127.0.0.0/8` 或
    `::1`），并拒绝 `auth.enabled=true` 与 `ws.default_accept_auth=true` 的组合；
    `NewWSServer` 在 auth 启用时也会忽略 `default_accept_auth`（纵深防御），测试见
    `internal/conf/validate_ws_test.go` 与 `internal/server/ws_edge_test.go`。
- **仍存在**：`auth.secret` 与 OAuth2 client_secret 仍未校验最小长度/熵；
  OAuth2 introspection endpoint 仍未校验 scheme；共享默认 `auth.enabled` 仍为
  `${AUTH_ENABLED:false}`（prod overlay 置 true，但单 config.yaml/默认 dev 仍
  关闭认证）；未设置 `Cache-Control: no-store`（认证/错误响应）与 HSTS；
  `response.EncodeResponse`/`EncodeError` 仍无统一安全头配置中间件；S3 配置
  仍无启动校验（见 SEC-22）。
- **影响**：OAuth2 超时/凭据组合、非法 header/CORS token 等错误配置已在启动期
  暴露，基础响应头降低 MIME sniffing/Referrer 泄露风险；弱 secret、缓存控制、
  HSTS、默认认证开关与 S3 校验缺口仍依赖部署层补齐。
- **建议**：继续补齐 secret 最小长度/熵与 endpoint scheme 校验；为认证/错误
  响应增加 `Cache-Control: no-store`、为 HTTPS 场景提供可配置 HSTS 与安全头
  中间件；在非 prod 环境对关闭认证/开启 pprof 输出醒目告警或拒绝默认部署；
  同步补 S3 配置校验（SEC-22）。

### SEC-20 [高][未修复] HTTP WebSocket 在鉴权/限流中间件之前完成 Upgrade
- **证据**：生成的 `_TodoService_SyncTodos0_HTTP_Handler`
  （`api/todo/v1/todo_http.pb.go:160-173`）先调用
  `http.NewWebSocketServerStream(ctx)`（第 162 行）完成 WebSocket Upgrade，之后
  才 `http.SetOperation` 与 `ctx.Middleware`（第 166-171 行），而
  `auth.Server`、限流、校验、幂等都是通过 `ctx.Middleware` 装配
  （`internal/server/http.go:91-99`、`internal/server/middleware.go:118-149`）；
  Kratos `NewWebSocketServerStream` 内部在返回前即调用
  `upgrader.Upgrade`（参见 `docs/design/transport.md:100-104` 的依赖源码核对）。
  SSE 路径同样在 `ctx.Middleware` 之前创建 stream 对象
  （`api/todo/v1/todo_http.pb.go:143-156`），但尚未发送响应头。项目没有在
  HTTP filter 中对 WebSocket/流式握手做认证或限流预检。
- **同类边界（wsx `/ws`）**：模板新增的 wsx 路由经 `srv.Handle` 注册
  （`internal/server/http.go:115-118`、`internal/server/ws.go:116-121`），完全不进入
  一元 service middleware：Bearer 鉴权、限流、幂等、超时、tracing/metrics/慢日志
  与统一响应信封均不适用；认证在 101 升级完成后由 wsx AUTH 帧回调执行，握手
  阶段没有认证/限流拒绝能力，需要在前置网关或 wsx 回调中补充（详见
  `docs/wsx.md` 的“中间件与路由边界”）。`ws.default_accept_auth` 已限定为
  `auth.enabled=false` 的本地开发场景，避免生产默认放行。
- **影响**：启用认证后未认证 WebSocket 客户端会先收到 `101 Switching
  Protocols`，随后才在流内收到控制帧并被关闭，而不是握手阶段返回 HTTP 401
  JSON 错误信封；限流无法拒绝或计数握手请求；认证/授权失败请求已经占用升级
  连接与资源；若升级失败（非 WebSocket 请求）还可能发生底层写 400 与统一
  ErrorEncoder 的双重响应风险。
- **建议**：在 HTTP filter 或路由级 pre-filter 中、`NewWebSocketServerStream`
  之前完成认证/限流/黑白名单判断，失败直接返回 HTTP 401/429 统一错误信封；
  或由模板生成自定义 WebSocket handler，先执行治理链再 Upgrade；为启用认证与
  低限流的 WS 握手失败补充集成测试，并明确升级前/升级后的错误契约。对 wsx
  `/ws` 同样应在网关层限流/鉴权，或在 wsx 升级前 preflight 与 AUTH 回调中补充
  来源与配额控制。

### SEC-21 [中][未修复] 文件 HTTP 上传下载处理器脱离统一鉴权/限流/幂等边界
- **证据**：`internal/pkg/file/http.go:95-141` 的 `Upload` 与 `146-181` 的
  `Download` 是独立 `net/http` 处理器，直接解析请求、调用 `Service` 并写统一
  响应信封，自身不执行认证、限流、幂等或授权；`internal/server/http.go:91-110`
  的 `unaryMiddlewares` 只通过生成的 Kratos handler 内 `ctx.Middleware` 生效，
  对 `srv.HandleFunc`/标准 mux 注册的处理器不生效（若注册在 Kratos HTTP 服务上
  仅经过 HTTP filter 层，不经过 Kratos service middleware）。当前仓库尚未在
  生产装配中注册 `file.HTTPHandler`（`cmd/kratos-wsx-layout`、`internal/server` 无引用），
  但 `docs/packages/file.md:14,193` 明确将其描述为可直接注册到 Kratos HTTP 服务
  或标准 mux 的处理器。`Download` 按 URL 路径/查询参数取任意 key，无调用者与
  对象归属校验（`file/http.go:152-157,184-194`）。
- **影响**：一旦按文档直接注册到服务或 mux，上传/下载端点会绕过项目统一的
  认证、限流、幂等与授权边界，形成未认证上传/下载或越权读取任意已知 key
  （key 可能被猜测/枚举或从日志泄露）的通道；大流量上传也不会受按身份限流
  保护；问题与 SEC-20 一样属于“直接注册的 handler 脱离 Kratos 中间件”的
  系统性陷阱。
- **建议**：将文件 HTTP 端点封装为 Kratos service 或提供显式中间件包装器，
  强制先经过认证/限流与租户/归属授权；在 `HTTPHandler` 文档与示例中把
  “必须置于认证/授权中间件之后”写成契约，并在构造参数中要求注入授权回调
  （默认拒绝）；补充未认证/无权限/限流拒绝的测试；同时在模板装配中给出
  安全注册示例。

### SEC-22 [中][未修复] S3 配置与凭证处理未闭合：`secure` 默认关闭、HTTP endpoint 与静态凭据缺少校验
- **证据**：`internal/conf/conf.proto:43-44,324-350` 定义了 `S3` 配置，包含
  `access_key`、`secret_key`、`session_token` 明文字段，`secure` 布尔默认值
  为 false，endpoint 注释示例含 `http://127.0.0.1:9000`，并声称“启用时会校验
  endpoint、bucket 与凭据配置”；但 `conf/validate.go:12-62` 的 `Validate`
  没有调用任何 S3 校验函数，`configs/config*.yaml` 与 `deploy/k8s/configmap.yaml`
  也没有 S3 配置段或环境变量占位符（因此实际部署不会注入凭据，proto 注释与
  实现不一致）。`storage/s3.go:26-54` 的 `S3Options.Secure` 默认为 false，
  `NewS3Store`（`92-131`）仅在 `minio.New` 层校验 endpoint scheme 与 `Secure`
  的一致性（测试 `storage/s3_test.go:147` 覆盖 scheme 不匹配报错），
  `s3Credentials`（`134-149`）要求静态 AK/SK 成对或外部注入 `Credentials`；
  `PresignGet/PresignPut` 支持最长 7 天有效期（`storage/s3.go:17-22,316-342`）；
  `S3Store` 尚未在 `cmd/kratos-wsx-layout` 装配。
- **影响**：当前因未装配，静态凭据不会从默认配置泄露；但 proto 是公开配置
  契约，一旦按注释接入服务，`secure` 缺省 false 且允许 http endpoint 会使
  AccessKey/SecretKey/SessionToken 与对象内容以明文出站；静态密钥直接放在
  配置字段中容易落入配置文件/日志/版本库，且缺少启动校验会把空凭据、错误
  bucket、http+secure 组合推迟到运行期；配置只暴露静态凭据，IAM/STS 凭证链
  只能改代码注入，实际接入时容易诱导继续使用长期静态密钥；7 天预签名 URL
  扩大泄露窗口。
- **建议**：将 S3 endpoint 默认/强制 HTTPS（`secure` 默认改为 true，或拒绝
  `http://` 除非显式 `allow_insecure_http` 并启动告警），明确 scheme 与
  `secure` 冲突时启动失败；补充 `validateS3` 校验 enabled/endpoint/bucket/
  凭据成对/大小限制/占位符拒绝，并在示例配置中只使用环境变量占位符（缺失则
  拒绝启动）；支持显式 IAM/Workload Identity 凭证链并优先于静态密钥，禁止
  在错误/日志中输出凭据；限制预签名最大有效期并增加审计；接入时纳入统一
  传输超时/TLS 最低版本与启动测试。

### SEC-23 [中][未修复] 文件上传/下载信任声明的 Content-Type 与扩展名，缺少魔数校验与安全默认
- **证据**：`file/file.go:42-56` 的 `Options` 中 `MaxSize: 0`、空的
  `AllowedContentTypes`/`AllowedExtensions` 分别表示“不限制”；`resolveContentType`
  （`206-224`）在客户端提供 `Content-Type` 时直接解析信任（只校验
  `mime.ParseMediaType`），为空时按扩展名推断，从不读取内容做魔数/
  `http.DetectContentType` 校验；`Upload`（`283-292`）仅按该结果与扩展名
  匹配允许列表；`HTTPHandler.Upload`（`file/http.go:120-125`）直接把
  multipart part 的 `Content-Type` 头和原始文件名传入；`Download`
  （`file/http.go:164-170`）把存储的 `ContentType` 原样写回响应（空则
  `application/octet-stream`），仅在 `HTTPOptions.Inline` 为 true 时用
  `Content-Disposition: inline`（`file/http.go:36,198-209`）并设置
  `X-Content-Type-Options: nosniff`。文件名清理/路径穿越与 key 校验已修复
  （见 1.4）。
- **影响**：恶意文件可声明 `text/html`/`image/svg+xml` 并配 `.html`/`.svg`
  扩展名绕过仅基于声明类型/扩展名的允许列表；若业务将允许类型配置为
  `image/*` 或空（默认不限制），攻击者可上传伪装内容；下载端信任存储的
  Content-Type 且在 Inline 模式下可形成同源存储型 XSS/内容嗅探风险；默认
  无大小限制且 HTTP 上传未设置整体请求体上限，单请求可耗尽内存/磁盘或长时
  占用连接（需业务显式配置 MaxSize 才有限制）。
- **建议**：默认拒绝/收敛允许类型与扩展名，并在示例中显式配置 MaxSize 与
  MIME 白名单；上传时用 `http.DetectContentType` 或专用魔数库读取头部校验
  实际类型，并与声明类型/扩展名一致性校验（不一致拒绝或降级为
  `application/octet-stream`）；下载默认 `attachment`，仅对可信静态类型
  （排除 HTML/SVG/XML 等主动内容）允许 `inline`，可附加 CSP/`sandbox`；为
  HTTP 上传增加整体 `http.MaxBytesReader`/multipart 内存上限；补充伪装类型、
  恶意 SVG/HTML、超限与 XSS 场景测试。

## 3. 权衡

- **进程内状态换取零依赖**：Session、OAuth2 缓存、限流、幂等、验证码均采用进程内实现，易测试但多副本不一致、重启丢失、容量需治理；模板示例可接受，K8s 默认 2 副本的生产清单必须提示或改为共享实现。
- **无状态 JWT 换取撤销缺失**：JWT 便于水平扩展，但无即时撤销且依赖单一 HMAC 密钥；Session/OAuth2 缓存提供部分撤销可能，却引入状态存储与撤销窗口（OAuth2 默认最多 30s）。需在短 TTL、密钥轮换、撤销列表与 IdP 可用性之间显式取舍。
- **令牌形态路由换取外发收敛**：按 `TokenShape` 跳过非适用 Verifier 能阻止无效 JWT 外发，但形状判断不是令牌来源证明，opaque/Session 仍会进入 Introspection；需要明确约定每个 Verifier 支持的形状与不可用语义，避免把“形状”当作安全边界。
- **CORS 通配换取开箱可用**：`*` 便于本地联调，但扩大跨域响应读取面；`allow_credentials: false` 与启动校验阻止了最危险的 Cookie+通配组合，生产仍应收敛为显式来源。
- **认证与授权分离**：通用认证中间件降低领域耦合，但只提供 `HasRole`/`HasScope` 查询易产生“已授权”错觉；更安全的设计是默认拒绝的授权接缝或明确示例授权。
- **错误归一化与可观测性**：隐藏 cause 防泄露，但排障依赖服务端日志；日志需足够上下文又与 PII 最小化冲突，应通过结构化字段与脱敏策略平衡。
- **基础设施端点同端口**：健康检查/指标/文档与业务共用端口简化部署但绕过业务中间件；K8s 可依赖网络策略兜底，模板仍应把分离管理面或显式访问控制列为生产建议。
- **遗留兼容**：AES 解密对无前缀旧密文的 SHA-256 回退支持旧数据升级，降低成本但延长弱密钥风险；已通过 `v1:` 前缀阻止新格式走回退，仍需限定一次性迁移路径并设定删除条件。
- **本地/远端对象存储与文件策略**：`LocalStore` 通过 `os.Root` 与规范 key 获得较严格路径边界，`S3Store` 以灵活 endpoint/静态或 IAM 凭证换取兼容性，但 `secure` 默认关闭且配置未校验/未接入；文件模块把文件名/大小/类型策略交给调用方配置，默认宽松适合示例而非生产。S3 `Put` 空 ContentType 已归一化、`NoSuchBucket` 不再误判对象不存在（`FS-08`/`FS-11`），但上传中止、错误分类与内容类型魔数校验仍未闭环（`FS-07`/`FS-23`）。
- **HTTP 原生处理器与流式升级**：`HTTPHandler` 与 WebSocket 直接基于 `net/http` 性能/集成简单，但绕过了 Kratos service middleware 的认证、限流、幂等与校验；需要显式前置治理或统一封装，否则会成为边界缺口（SEC-20/21）。

## 4. 非目标

- 不实现登录/注册、刷新令牌、密码找回、MFA、OAuth2 授权服务器/令牌签发端点，也不设计账号生命周期与会话管理 UI。
- 不实现 RBAC/ABAC/策略引擎或具体租户隔离模型；仅指出认证与授权职责缺口及建议接缝。
- 不替代外部 TLS 终止、Ingress/WAF、API 网关、Kubernetes NetworkPolicy/Service Mesh，也不提供证书签发/轮换方案。
- 不引入 Redis/数据库共享 Session、限流、幂等、验证码存储或迁移脚本；不修改配置 Schema/生成代码。
- 不集成 Vault/KMS/HSM 或设计完整密钥分发运营流程；不做依赖漏洞扫描、镜像 CVE 修复、云 IAM/集群权限审计或渗透测试。
- 不修改任何代码、其他文档、README、CHANGELOG 或 `docs/design-review.md`，也不执行 git commit。

## 5. 相关文件

- 入口与装配：`cmd/kratos-wsx-layout/main.go`、`cmd/kratos-wsx-layout/providers.go`
- 配置：`internal/conf/conf.proto`、`internal/conf/validate.go`、`configs/config.yaml`、`config.dev.yaml`、`config.test.yaml`、`config.prod.yaml`
- 认证：`internal/pkg/auth/auth.go`、`jwt.go`、`session.go`、`oauth2.go`、`password.go`、`sec01_test.go`、`fixes_test.go`
- 安全与服务器：`internal/pkg/security/security.go`、`internal/server/middleware.go`、`http.go`、`grpc.go`、`stream.go`
- 防滥用：`internal/pkg/ratelimit/ratelimit.go`、`internal/pkg/idempotency/idempotency.go`、`internal/pkg/verify/verify.go`
- 密码学与标识：`internal/pkg/crypto/crypto.go`、`internal/pkg/random/random.go`、`internal/pkg/idgen/snowflake.go`、`uuid.go`
- 存储与文件：`internal/pkg/storage/storage.go`、`s3.go`、`internal/pkg/file/file.go`、`http.go`
- 出站与日志：`internal/pkg/mail/mail.go`、`sms.go`、`internal/pkg/logger/middleware.go`、`redact.go`、`remote.go`、`internal/pkg/client/http.go`
- 错误/响应/上下文：`internal/pkg/response/response.go`、`internal/pkg/errs/errs.go`、`internal/pkg/consts/consts.go`
- 部署：`deploy/k8s/configmap.yaml`、`statefulset.yaml`、`service.yaml`、`Dockerfile`、`docker-compose.yaml`
