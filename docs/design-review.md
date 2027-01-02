# 项目设计审查报告

- 审查日期：2026-12-20
- 审查基线：`965c738`（`main`，含 i18n、统一响应 data 化、redirect、S3 对象存储、file 上传下载与文档注释更新）；工作树包含后续未提交修复批次，状态与证据按当前工作区核对
- 审查方式：11 个只读子代理按领域并行审查代码、测试、配置、部署清单与文档，主代理汇总；后续修复批次由并行子代理完成代码/测试与专题文档更新，本报告状态同步按当前工作树核对。
- 文档定位：本文件是设计问题索引与优先级摘要；各领域完整证据、当前修复状态、权衡与建议见 `docs/design/` 下的专题文档。较上一版（基线 `b136184`）保留所有历史问题 ID，并新增各领域状态与增量问题。

## 文档索引

| 领域 | 文档 | 主要范围 |
|---|---|---|
| 整体架构 | [design/architecture.md](design/architecture.md) | 分层依赖、包边界、Wire 组合根、可扩展性、新增模块位置 |
| 传输与 API | [design/transport.md](design/transport.md) | HTTP/gRPC、中间件作用域、流式契约、OpenAPI、错误 envelope、i18n、redirect、文件 HTTP 集成 |
| 分层与数据 | [design/data.md](design/data.md) | service/biz/data、DO/PO、仓库接口、事务、Ent、DDL、错误映射、存储/文件接缝 |
| 安全 | [design/security.md](design/security.md) | 认证/授权、传输安全、CORS/ClientIP、密钥、密码学、限流/幂等、文件与 S3 安全边界 |
| 可靠性 | [design/resilience.md](design/resilience.md) | 客户端治理、缓存/锁/幂等/MQ/任务/池、健康与停机、文件流式与 S3 重试 |
| 可观测性 | [design/observability.md](design/observability.md) | 日志、Tracing、Metrics、Health、Request-ID、文件/S3 观测 |
| 配置与部署 | [design/deployment.md](design/deployment.md) | configx、默认值/环境、Docker/K8s、PDB/反亲和、CI、秘密管理、预留 S3 配置 |
| 测试体系 | [design/testing.md](design/testing.md) | 测试分层、覆盖率门禁、集成/fake/DDL、file/S3 测试缺口 |
| 扩展工具 | [design/utilities.md](design/utilities.md) | crypto/random/timeutil/idgen/verify/mail/storage/redirect 的契约一致性 |
| 对象存储与文件 | [design/file-storage.md](design/file-storage.md) | `LocalStore`/`S3Store`、`file.Service`/`HTTPHandler`、S3 预留配置与接入边界 |
| 长期维护性 | [design/maintainability.md](design/maintainability.md) | 依赖矩阵、生成链路、版本、ADR、模板升级、供应链 |

各文档中的问题 ID 在各自领域内唯一；跨领域引用时请同时标注文档名，例如 `transport.md/TR-01`。本报告列出的 ID 已按领域前缀统一：

- `ARCH-*`：架构
- `TR-*`：传输/API
- `D-*`：数据/分层
- `SEC-*`：安全
- `R-*`：可靠性
- `OBS-*`：可观测性
- `CFG-*` / `DEP-*` / `IMG-*` / `K8S-*` / `CI-*`：配置与部署
- `TEST-*`：测试
- `U-*`：扩展工具
- `FS-*`：对象存储与文件
- `MAINT-*` / `GEN-*` / `DB-*` / `DOC-*` / `TPL-*` / `SUP-*`：维护性

状态口径：`已修复`（当前代码与测试已覆盖）、`部分修复`（主要症状缓解但仍有缺口）、`未修复`；历史已修复项保留 ID 以便追踪与回归。

## 总体结论

项目作为 Kratos 服务模板的基础质量较高：分层依赖方向得到遵守，DO/PO 与 AIP 过滤/排序边界清晰，统一错误 envelope、错误 data 化、i18n、鉴权、限流、幂等、超时、protovalidate 已形成治理链，基础设施包测试充分，过滤后总覆盖率保持 100%。相较上一版，若干高危设计问题已落地修复：

- 认证链引入 `TokenShape`/`ShapeAwareVerifier`，JWT 形态令牌不再误发 OAuth2 Introspection，认证基础设施不可用区分 503（`SEC-01` 部分修复）。
- `job`/`lock` 锁续租受任务总时限约束，健康探针 panic 恢复与超时摘除 inflight，gRPC 健康缓存不再被取消污染（`R-01`、`R-04`、`OBS-02` 已修复）。
- gRPC health/reflection 获得治理中间件豁免与白名单回归（`TR-09` 已修复）。
- K8s 新增 PDB、反亲和/拓扑分散与 ConfigMap/K8s 漂移校验脚本，补齐 CI 步骤（`CFG-03`、`DEP-04` 等部分修复）。
- 测试侧统一 DDL helper、补充真实分层契约测试与 deadline，新增 i18n/redirect/S3/file/conf 测试并保持总覆盖率 100%（`TEST-01/03/04/07/08` 部分修复）。
- `storage` key 规范化/别名拒绝与 `ValidateKey` 导出、crypto `v1:` 密文版本前缀、verify 复用 `random.Digits` 与 subject 上限等工具契约得到加固（`U-01` 已修复，`U-11` 等部分修复）。
- 重定向仅在 HTTP 传输保留，gRPC/非 HTTP 上下文统一映射为 `501`/`Unimplemented` 的 `REDIRECT_UNSUPPORTED`，`IsRedirect` 与 HTTP 编码器拒绝 typed nil/非法 Location/状态码（`TR-14`、`U-19` 已修复，`U-18` 部分修复）。
- 客户端自超时映射为 `504 UPSTREAM_TIMEOUT` 并计入熔断失败、调用方取消不计失败，HTTP 重试请求体默认 1MiB 上限且超限禁用重试并重组 body，健康探针残留并发限制为每探针 2 个（`R-05`、`R-24` 已修复，`R-23` 部分修复）。
- S3 `Put` 归一化 ContentType 并尽力 Stat 回填，对象不存在错误保留 cause 且 `NoSuchBucket` 等桶/权限错误不再误判，`List` 补 ContentType 与错误映射；`file.Stat` 优先可选 `Stat` 接口，`Presigner` 导出并调整校验顺序，非 Seek Range 返回 `416 RANGE_NOT_SUPPORTED`；数据层错误映射补 `TODO_CONFLICT`/`TODO_UNAVAILABLE` 枚举、JSON 目录与 `dberr`/网络分类，`CreateTodo` 改用 `newTodo`+`applyTodoPO`（`FS-08` 已修复，`FS-09/10/11/13/14/16` 部分修复，`D-03`/`D-13` 部分修复）。
- redirect 在慢日志与指标按实际 3xx/`REDIRECT` 记录且不输出目标 URL（`OBS-17` 已修复）；配置校验补 OAuth2 timeout/凭据成对与 HTTP token 合法性，HTTP 统一补 `nosniff`/`Referrer-Policy` 响应头（`SEC-19` 部分修复）。
- 测试侧新增 file HTTP 经 server 挂载测试、MinIO 容器契约测试与 i18n 目录/枚举一致性测试（`TEST-10/11/13` 部分修复）。

同时本轮新增能力也引入新的设计风险，主要集中在：

1. **新增存储/文件能力未接入装配与治理**：`storage.S3Store` 与 `file.Service`/`HTTPHandler` 独立可用，但未接入 `internal/data`、Wire、路由、健康检查、指标与默认配置；`file.HTTPHandler` 作为标准 `net/http` handler 绕过鉴权/限流/幂等/超时/i18n/观测链（`FS-01`、`FS-03`、`ARCH-12`、`TR-15`、`OBS-15`、`TEST-10`）。
2. **预留配置漂移**：`conf.proto` 的 `S3` 仅保留定义，未进入 `configs/`、启动校验、`KRATOS_*` 映射或 provider；注释与实现/文档需要保持“预留能力”的一致口径（`CFG-09`、`FS-02`、`D-17`、`MAINT-05`）。
3. **边界顺序与生命周期旧问题仍在**：HTTP 绑定/gRPC 解码早于治理链、WebSocket 在鉴权前完成 Upgrade、HTTP 流上下文取消与停机问题未根治（`TR-01/02/03`、`SEC-20`）。
4. **进程内状态与多副本语义**：幂等 Store、限流、Session、缓存单飞、MQ 去重/结算仍为进程内实现，而 K8s 默认多副本；超时/停机后工作 goroutine 与锁释放缺少 fencing（`R-02/03/22`、`CFG-07`）。
5. **S3/文件正确性与契约细节**：S3 失败 abort、错误分类、`List` 分页、Content-Type 信任无魔数校验、显式 key 绕过前缀/覆盖保护、`ErrCommitted` 信息丢失、`PresignPut` 策略与下载拷贝错误仍存在；ContentType/ModTime、对象不存在错误映射、`file.Stat`、可观测/预签名接口等已部分或全部收敛（`FS-04`~`FS-16`、`TEST-11`）。
6. **依赖与长期维护成本**：MinIO SDK 扩大默认依赖图；生成器/工具链版本漂移、OpenAPI 后处理耦合、文档重复与缺少 ADR/模板版本化仍存在（`MAINT-*`、`GEN-*`、`DOC-*`、`TPL-*`）。

## 高优先级问题摘要

以下为各领域标记为“高”的代表性问题（含已验证修复项，便于回归确认）；完整证据与建议见对应文档。

| ID | 领域 | 状态 | 问题摘要 | 首要建议 |
|---|---|---|---|---|
| `ARCH-01` | 架构 | 未修复 | 传输/流式治理硬编码 Todo；新增资源或流需改多处 | 资源注册器 + 从 descriptor 派生流路由 |
| `ARCH-02` | 架构 | 未修复 | `cmd/kratos-wsx-layout` 组合根耦合 Todo 与内存 MQ | 拆分领域 provider/装配，MQ 按 kind 选择适配器 |
| `TR-01` | 传输 | 部分修复 | HTTP 绑定/gRPC 解码在鉴权、限流、追踪之前 | 鉴权/限流/恢复前置到绑定前或 filter 层 |
| `TR-02` | 传输 | 未修复 | WebSocket 在鉴权前完成 101 Upgrade | 升级前执行认证/限流，失败返回 HTTP 错误 |
| `TR-03` | 传输 | 未修复 | HTTP 流上下文剥离取消，停机取消无法触达 handler | 跟踪底层连接/请求，明确 StopTimeout 兜底 |
| `D-01` | 数据 | 未修复 | 事务只在 data 层暴露，biz 无法编排跨仓库事务 | 在 biz 定义窄事务/工作单元端口，由 data 实现 |
| `SEC-01` | 安全 | 部分修复 | 认证链会把非 JWT/Session 令牌发往外部 OAuth2 Introspection，且混淆非法令牌与依赖故障 | 按 token 类型选择 verifier，区分 401/503（TokenShape 已落地，剩余见文档） |
| `SEC-02` | 安全 | 未修复 | 入站传输无 TLS 基线，依赖未声明的外部终止假设 | 明确 TLS/mTLS 部署契约与启动校验 |
| `SEC-20` | 安全 | 未修复 | HTTP WebSocket 在鉴权/限流中间件之前完成 Upgrade | 握手前执行认证/限流，失败返回 HTTP 错误 |
| `R-01` | 可靠性 | 已修复 | 锁续租不受任务总超时约束，挂起任务可永久占锁 | 保持回归测试，并补 fencing token 防超时后并发写（见 `R-22`） |
| `R-02` | 可靠性 | 未修复 | MQ 无 ACK/结算边界，无法保证至少一次交付 | 增加 Ack/Nack/租约重投接口或明确 Broker 契约 |
| `R-03` | 可靠性 | 未修复 | 幂等 Store 进程内且取消时删除结果，跨副本重试可重复写 | 共享存储、保留结果、绑定身份/请求体 |
| `R-04` | 可靠性 | 已修复 | 健康探针 panic 未恢复，挂死探针永久占位 | 保持超时/panic 回归测试，残留探针已按每探针并发 2 限制（见 `R-23` 部分修复） |
| `R-05` | 可靠性 | 已修复 | 客户端自超时被熔断计为成功，慢依赖不触发熔断 | 自超时映射 `504 UPSTREAM_TIMEOUT` 并计熔断失败，调用方取消不计；保持回归测试 |
| `R-22` | 可靠性 | 未修复 | 超时/停机后任务 goroutine 仍在运行且锁已提前释放，缺 fencing | 引入 fencing token 或撤销正在执行的工作 |
| `OBS-01` | 可观测 | 部分修复 | panic/绑定/404/405 绕过观测链，错误契约分裂 | 统一 HTTP filter 观测与错误信封（边界日志已脱敏） |
| `OBS-02` | 可观测 | 已修复 | 探针超时后 inflight 永久粘滞，健康状态无法自愈 | 保持回归测试并处理残留探测并发（见 `OBS` 后续项） |
| `CFG-01` | 配置 | 部分修复 | 单文件配置绕过共享默认值，缺省分区静默 fail-open | 单文件模式合并默认值/启动校验强制关键项（脚本已部分缓解） |
| `CFG-02` | 配置 | 部分修复 | 默认值分散在 YAML、ConfigMap、运行时回退代码 | 收敛 `ApplyDefaults`/单一事实源 |
| `CFG-03` | 配置 | 部分修复 | K8s ConfigMap 手工复制，无 CI 漂移校验 | 已加 drift 脚本，继续补镜像/Secret/运行期校验 |
| `CFG-07` | 配置 | 未修复 | 多副本 K8s 拓扑与进程内 Session/幂等/限流/缓存冲突 | 明确单副本/粘性/共享存储方案 |
| `DEP-01` | 部署 | 未修复 | K8s 清单缺少 Secret 与外部依赖交付路径，直接应用不可运行 | 补全部署依赖与 Secret 交付说明/清单 |
| `DEP-02` | 部署 | 未修复 | 镜像构建不可复现、缓存差、版本信息丢失与健康检查偏弱 | 固定基础镜像/依赖缓存，注入版本并增强探针 |
| `DEP-04` | 部署 | 部分修复 | K8s 已加 PDB/反亲和/拓扑分散，但仍缺不可变镜像、preStop 与强制分散 | 补 preStop/拓扑约束/镜像策略 |
| `TEST-01` | 测试 | 部分修复 | 覆盖率门禁排除范围过宽，手写 cmd/schema 不受约束 | 精准排除生成物，纳入手写装配 |
| `TEST-02` | 测试 | 未修复 | 集成测试手工装配，未覆盖生产 Wire/main | 提供生产装配测试入口 |
| `TEST-03` | 测试 | 部分修复 | 三套 fake/真实仓库过滤排序契约分裂 | 共享契约测试套件（已补 SQLite/PG 仓库契约） |
| `TEST-04` | 测试 | 部分修复 | 手工 DDL 仍有两份来源，PostgreSQL 契约已补但默认生产数据库路径与 MySQL 覆盖仍不足 | 继续收敛单一 DDL 事实源并补 MySQL/生产路径 |
| `TEST-10` | 测试 | 部分修复 | `file.HTTPHandler` 仅补 server 挂载与 Filter/信封测试，未接入生产路由，鉴权/限流/超时/i18n 与真实监听端口仍缺 | 补生产装配、鉴权/限流/超时/大小限制端到端测试 |
| `TEST-11` | 测试 | 部分修复 | S3 已补真实 MinIO 容器契约测试（无 Docker 跳过），仍未接入 `conf.Validate`/Wire 启动装配 | 补 S3 配置校验/映射与 provider 装配测试并固定容器测试执行策略 |
| `U-01` | 工具 | 已修复 | storage key 未规范化，别名映射同一文件 | 保持 `ValidateKey` 边界测试 |
| `U-02` | 工具 | 部分修复 | 错误 sentinel 暴露与包装策略跨包不一致 | 统一错误契约/导出策略 |
| `U-11` | 工具 | 部分修复 | crypto 密文无版本、旧密钥回退过宽、RSA/大输入无上限 | 已加 `v1:` 前缀与 RSA 上限，继续收窄旧格式兼容与轮换 |
| `FS-01` | 文件存储 | 未修复 | `storage`/`file` 未接入 data/Wire/路由/配置/健康/指标，端到端不可用 | 明确启用策略并补齐 provider、配置校验、路由治理与健康检查 |
| `MAINT-01` | 维护 | 未修复 | 可选时序库/对象存储与迁入包扩大默认依赖与构建面 | 拆分可选模块/构建标签，增加依赖体积门禁 |
| `MAINT-03` | 维护 | 未修复 | 生成器、运行时与工具版本漂移 | 统一版本清单/锁定工具 |
| `CI-01` | 维护 | 未修复 | CI 非封闭且缺少供应链/依赖健康检查 | 固定工具链、增加依赖/镜像/清单检查 |
| `DOC-02` | 维护 | 未修复 | 文档重复导致高漂移风险 | 明确权威来源，增加自动一致性检查 |
| `TPL-01` | 维护 | 未修复 | 缺少模板版本化与升级路径 | 引入模板版本/迁移指南与 ADR |

## 跨领域主题

### 1. 边界顺序与生命周期

鉴权/限流/超时/追踪的“作用域”仍没有统一模型：HTTP filter、Kratos 一元中间件、gRPC 流拦截器、HTTP 生成流的 `ctx.Middleware` 各自形成边界。绑定失败、WebSocket 升级、长驻 SSE、health/reflection、基础设施端点表现不同。新增的 `file.HTTPHandler` 作为原生 `net/http` handler 直接注册时又跳出了 Kratos 一元业务中间件链，放大了这一缺口。建议继续维护“端点 × 治理能力矩阵”，把能统一的能力下沉到 filter/流拦截器或适配器层，不能统一的能力在契约中显式声明。

### 2. 通用能力与示例资源耦合

`internal/server`、`cmd/kratos-wsx-layout` 的若干通用入口仍直接依赖 Todo 类型、路径和事件主题（原 `internal/job` 的 Todo 示例任务已迁移到组合根 `cmd/kratos-wsx-layout/jobs.go`）；新增对象存储/文件模块也未提供资源注册与装配接缝。模板用户新增资源、传输或存储时会修改全局装配。建议把“资源/存储注册”与“通用服务构建”分离，将 Todo 专属装配收拢到独立模块。

### 3. 进程内状态与分布式语义

幂等、MQ 去重/结算、限流、Session、缓存单飞在单实例下自洽，但 K8s 清单默认多副本。`R-01`/`R-04` 等生命周期死锁已修复，但超时/停机后工作 goroutine 仍在运行且锁提前释放（`R-22`）需要 fencing token 或任务取消契约。需要在文档与配置中明确“单实例/多副本”能力矩阵，并提供共享存储适配器或显式部署约束。

### 4. 错误与 API 契约

错误 `reason`/`message`/metadata 已迁移到统一响应 `data`，`redirect` 封装了 301/302/303/307/308；有效 Redirector 仅在 HTTP 传输保留，gRPC/共享 RPC 统一映射为 `REDIRECT_UNSUPPORTED`（HTTP 501 / gRPC `Unimplemented`），`IsRedirect`/`response` 拒绝 typed nil、非法 Location 与非法状态码（`TR-14`、`U-19` 已修复；便捷构造器签名仍不返回 error，`U-18` 部分修复）。Reason 目录、OpenAPI 与运行时/校验约束仍由不同路径维护（`error_reason.proto` 已补 `TODO_CONFLICT`/`TODO_UNAVAILABLE` 与 JSON 目录）。建议把 Reason 目录、OpenAPI schema、客户端 decoder、BFF 翻译与重定向契约收敛到单一来源，并补契约测试。

### 5. 配置、部署与测试闭环

ConfigMap 漂移脚本、单文件配置检查、PDB 与反亲和已补齐部分闭环（`CFG-03`、`DEP-04`），但默认值仍分散、单文件配置运行期约束仍靠启动校验、集成测试绕过生产 Wire/main，镜像/依赖/S3 配置预留与实现也缺自动化校验。建议把 `defaults + validate + providers` 视为可测试组合根，CI 同时校验生成物、ConfigMap、镜像、真实装配与可选存储适配器契约。

### 6. 新增对象存储与文件能力

`S3Store` 与 `file.Service`/`HTTPHandler` 已实现较完整的单元/httptest 覆盖，并新增 server 挂载测试与 MinIO 容器契约测试（无 Docker 跳过），但仍未接入 `internal/data`/Wire/路由/配置/健康/指标；`Put` 元数据归一化与 Stat 回填、`List` ContentType/错误映射、对象不存在错误保留 cause 与 `NoSuchBucket` 隔离、`file.Stat` 可选接口、`Presigner` 导出与非 Seek Range 416 已修复或部分修复，但 S3 上传中止、错误分类、`List` 分页、Content-Type 信任与魔数校验、显式 key 前缀/覆盖保护、`ErrCommitted` 信息、`PresignPut` 策略、下载 `io.Copy` 错误与真实 MinIO 启动装配仍存在设计缺口（详见 `docs/design/file-storage.md`）。在接入前应明确默认关闭策略与治理边界。

## 建议推进顺序

### P0：先修正确性与安全边界

1. `TR-01`/`TR-02`/`TR-03`、`SEC-20`：调整 HTTP/gRPC 绑定与 WebSocket/流认证/取消顺序，统一长连接停机，补齐 `Allow`/内容协商边界（`TR-14` 已修复保留回归）。
2. `SEC-01`/`SEC-02`：完成令牌形态路由剩余边界，明确入站 TLS 基线，补齐 JWT 校验与秘密注入约束。
3. `CFG-01`/`CFG-02`/`CFG-03`：单文件配置合并默认值，关键安全项 fail-closed，继续补 ConfigMap/镜像/运行期一致性校验。
4. `R-22`/`R-23`：为超时/停机后任务引入 fencing 或取消契约；`R-23` 已限制每探针残留并发为 2，继续补退避与残留/超时指标。

### P1：再收紧数据、存储与可靠性语义

1. `D-01`/`D-03`：在 biz 定义事务/工作单元端口，data 实现；`D-03` 已补枚举/JSON 目录与 `dberr`/网络分类，继续补序列化/死锁分类与真实 PostgreSQL 错误测试。
2. `FS-01`/`FS-02`/`FS-03`/`FS-04`/`FS-07`：决定 S3/file 的默认启用与接线方式，接入治理/超时/大小限制，补 S3 abort 与类型/魔数校验策略；`FS-08` 已修复保留回归，`FS-09/10/11/14/16` 继续补 List 分页、错误分类、`PresignPut` 策略、`ErrCommitted`、拷贝错误与下载 Range 语义。
3. `R-02`/`R-03`：MQ ACK 契约与共享幂等存储（或明确单实例部署约束）。
4. `TEST-01`/`TEST-02`/`TEST-10`/`TEST-11`：覆盖率门禁纳入手写装配，集成测试走生产装配；`TEST-10/11` 已补 server 挂载与 MinIO 容器测试，继续补生产路由/鉴权限流超时 i18n 与 S3 配置校验/启动装配测试。
5. `CFG-07`/`R-03`/`SEC-06` 等跨副本状态：给出共享存储或部署约束方案。

### P2：降低长期维护成本

1. `ARCH-01`/`ARCH-02`/`ARCH-12`：资源/存储注册器、组合根拆分、可选适配器装配。
2. `TEST-03`/`TEST-04`/`TEST-12`/`TEST-13`：共享契约测试、单一 DDL 事实源、扩展容器与配置/生成物一致性测试；`TEST-13` 已补 i18n 目录/枚举一致性，继续补部署脚本与配置/生成物本地校验测试。
3. `U-02`/`U-11` 与 `FS-09`/`FS-10`/`FS-14`/`FS-16`：统一工具/存储错误与契约，密文轮换与旧格式退出，完善 S3/文件契约与文档（`FS-08`、`FS-11` 已修复保留回归）。
4. `MAINT-01`/`MAINT-03`/`CI-01`/`GEN-*`/`DOC-*`/`TPL-*`/`SUP-*`：拆分可选依赖、锁定工具链、增加供应链与 ADR/模板版本化/升级路径。

## 使用说明与边界

- 本报告与 `docs/design/` 是**设计审查**，不是缺陷工单；是否修复、修复顺序需结合模板定位（演示模板/生产基础）决定。
- 各专题文档中的“高”表示需要优先决策或至少明确接受风险，不等同于“必须立即实现”；已修复项保留用于回归追踪，避免再次退化。
- 文档证据基于基线 `965c738`，当前状态与行号按包含后续未提交修复批次的工作树核对；后续代码变更后应同步复核相关行号、状态与结论；新增能力/配置变更请同步更新对应专题文档与 `docs/design-review.md`。
- 非目标：不替代 `docs/configuration.md`（配置字段权威参考）、`docs/packages/*.md`（模块 API 权威参考）、`docs/database-orm.md`（ORM 选型）和 `AGENTS.md`（编码规范）。
- 相关入口：[内部包文档](packages.md)、[配置参考](configuration.md)、[数据库 ORM 选型](database-orm.md)、[能力缺口](gap-analysis.md)。
