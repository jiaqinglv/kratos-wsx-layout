# 长期维护性设计审查
- 审查日期：2026-12-20
- 代码基线：`965c738`（`main`）
- 工作区说明：基线提交处工作区干净；当前工作树包含后续未提交修复批次与专题文档更新，状态与行号按当前工作区核对。
- 审查范围：依赖矩阵/版本/体积、可选依赖（时序库、MinIO/S3）与构建面、`internal/pkg/database` 迁入包与数据库封装边界、Ent/GORM/时序库策略、生成链路（buf/wire/mockgen/openapi-envelope）、Makefile/CI、文档体系（含新增 `docs/design/`）、包命名/版本策略、提交规范、模板升级路径、许可证/供应链风险。
- 证据口径：行号/文件路径可在仓库当前基线核对；行数用 `wc -l` 统计，模块/包数用 `go list` 统计，生成物是否受控以 `git ls-files` 为准。

## 目录
1. 现状与设计意图
2. 问题清单（含 ID/严重度/状态/证据/影响/建议）
3. 权衡
4. 非目标
5. 相关文件

## 1. 现状与设计意图
### 1.1 模板定位与分层
本仓库是 Kratos v3 服务模板：提供 `service`/`biz`/`data` 分层、HTTP/gRPC、Proto/OpenAPI、Wire、Ent 示例仓库，同时在 `internal/pkg` 下预置一套较完整的内部基础设施包。近期新增了 `internal/pkg/storage` 的 S3 实现（基于 MinIO Go SDK）、`internal/pkg/file` 文件上传下载封装与 `internal/pkg/redirect` 重定向错误封装，并在 `internal/conf/conf.proto` 预留 S3 配置定义。设计意图是"复制模板即可获得生产常用能力"，并把可复用能力与 Todo 示例解耦，供新项目按需保留或删除。

当前规模：

- `internal/pkg` 下 30 个一级目录（其中 `database` 再分 9 个子包），`internal/job` 为独立调度器包。
- `internal/pkg` 生产代码 61 个文件、20,083 行；测试 122 个文件、44,701 行（约 2.2 倍）。
- `internal/pkg/database` 生产代码 13 个文件、8,375 行，测试 24 个文件、24,924 行，约占 `internal/pkg` 生产代码的 42%、测试代码的 56%。
  - 其中时序封装（`tdengine`/`iotdb`/`influxdb`）生产 4,175 行、测试 12,953 行。
  - 新增可选包：`storage/s3.go` 生产 480 行 + 测试 915 行；`file` 生产 685 行 + 测试 1,044 行；`redirect` 生产 115 行 + 测试 93 行。
- 受控生成物 30 个文件、10,300 行；其中 `internal/data/ent/` 21 个文件、4,417 行，`internal/conf/conf.pb.go` 2,835 行（含 S3 预留配置）。
- `docs/` 约 48 个 Markdown：其中根级 `docs/*.md`（含 `docs/packages.md`、`docs/design-review.md` 等），`docs/packages/` 32 个文件，`docs/design/` 11 个专题文件（含新增 `file-storage.md`）；以下行数/规模为基线 `965c738` 采集值，当前工作树因新增测试与文档更新有所变化。

### 1.2 依赖矩阵与体积
`go.mod`（`go.mod`）声明 `go 1.27.0`（`go.mod:3`）：

- 直接 `require` 43 项（`go.mod:5-49`）。
- 间接 `require` 106 项（`go.mod:51-158`）。
- `go list -m all` 解析出 485 个模块；`go.sum` 473 行。
- `go list -deps ./cmd/kratos-wsx-layout` 包含 711 个包；`cmd/kratos-wsx-layout` 不依赖 MinIO 与时序驱动，但 `go.mod` 直接声明仍是全模板范围的下载/升级/审计面。
- 本机未 strip 的 `bin/server` 构建产物约 66M（`bin/` 已被 `.gitignore` 忽略）。

| 依赖类别 | 直接依赖示例 | 使用位置/形态 | 维护特征 |
|---|---|---|---|
| 框架与传输 | `kratos/v3`、`grpc`、`protobuf`、`genproto`、`aip` | 全仓 Go 文件引用约 151/26/31/10/5 个 | 核心版本需同步，且与生成插件版本相关 |
| 可观测性 | `otel`、`otel/sdk/metric`、`otelhttp`、`prometheus/client_golang`、`contrib/otel` | server/tracing/metrics/service 等 | `otel` 核心 1.48.0 与 OTLP exporter 1.43.0 不一致 |
| 数据与缓存 | `entgo.io/ent`、`go-redis/v9`、`lib/pq`、`go-sql-driver/mysql`、`modernc.org/sqlite` | `internal/data`、Ent 生成物、数据库封装 | 同一批表的 ORM 边界靠约定而非工具强制 |
| 迁入数据库封装 | `taosdata/driver-go/v3`、`iotdb-client-go/v2`、`influxdb-client-go/v2` | `go.mod:10,18,26`；只在 `internal/pkg/database/{tdengine,iotdb,influxdb}` 及其测试引用 | 默认 `internal/data`/Wire/配置均未装配，但均为直接依赖 |
| 对象存储与文件 | `minio/minio-go/v7` v7.4.1 | `go.mod:20`；生产代码仅 `internal/pkg/storage/s3.go:12-14`，测试 `s3_test.go` 与可选 `test/integration/minio_containers_test.go`；`file` 构建在其上 | 新增 1 个直接 + 9 个间接 `require`；未接入 `cmd/kratos-wsx-layout`/`internal/data`/`configs` |
| 治理与安全 | `gobreaker`、`golang-jwt/jwt/v5`、`golang.org/x/crypto`、`ants`、`automaxprocs` | `breaker`、`auth`、`pool`、`main` 等 | 通用库分散在 `internal/pkg`，内部无独立版本 |
| 测试与契约 | `miniredis/v2`、`testcontainers-go`、`kin-openapi`、`mock` | 测试文件；`test/integration/containers_test.go` | `go.mod:9,11,27,39` 与生产依赖同处主模块；testcontainers 引入 19 个 moby/containerd/docker/opencontainers 相关间接模块（`go.mod:57-58,69-76,104-112,118-119`） |
| 工具/生成 | `google/wire`、`go.uber.org/mock`（`tool` 指令，`go.mod:160`）、`gopkg.in/yaml.v3`、`lumberjack` | Wire、mockgen、`cmd/openapi-envelope`、日志轮转 | 生成工具版本与 `buf.gen.yaml`、Makefile、CI 各自声明 |

依赖重复/多版本家族：

- `github.com/cenkalti/backoff/v4` 与 `v5` 并存（`go.mod:66-67`）。
- YAML 同时存在 `gopkg.in/yaml.v3`、`go.yaml.in/yaml/v3`、`go.yaml.in/yaml/v4`（`go.mod:47,146-147`）。
- `go.opentelemetry.io/otel` 核心 1.48.0 与 `otel/exporters/otlp/*` 1.43.0 并存（`go.mod:30-32`）。
- MinIO Go SDK 新增直接依赖并带入 `minio/crc64nvme`、`minio/md5-simd`、`klauspost/*`、`tinylib/msgp` 等 9 个间接模块（`go.mod` 间接段）。
- `golang.org/x/*`、`genproto/googleapis/{api,rpc}` 版本需被动跟随 Kratos/protobuf/OTel 升级。

这些并存不一定是错误，但说明依赖升级并非按同一节奏推进，且模板默认把上层生态的传递复杂度直接暴露给新项目。

### 1.3 数据库封装、可选存储与 ORM/时序边界
- `docs/database-orm.md:3-7,18-23,56-65` 明确选择 Ent 作为唯一 ORM，禁止在同一批表上双 ORM 写入；GORM/XORM 只在评估表出现，GORM 封装未迁入。
- `internal/pkg/database` 从独立库 `gitea.com/ljq/db` 迁入并改为内部路径（`docs/packages.md:675-676`、`docs/gap-analysis.md:54-59`）。
- 包依赖链为 `dberr ◄── dbutil ◄── sqlcontract ◄── ent(entdb)`；`dbutil`/`sqlscan` 被 TDengine、IoTDB 复用；Redis 与时序库复用 `dberr`（`docs/packages/database.md:21-22`）。
- `internal/data` 使用 `entdb.NewEntClientWithDriver` 复用同一个 `*sql.DB`，`WithTx` 事务内 `DB()` 返回 nil、`Database()` 绑定事务。
- 时序封装（TDengine/IoTDB/InfluxDB）文档明确为"独立时序能力，不接入默认关系型 `internal/data` 装配"（`docs/packages/database-timeseries.md:30-31,326-327`）；实际配置与 Wire 中也未出现三者引用。
- 但三者仍占用 4,175 行生产代码、12,953 行测试以及 3 个直接依赖，并参与 `go test ./...`、`go vet ./...`、`go build ./...`。
- 新增 `internal/pkg/storage/s3.go` 与 `s3_test.go`，通过 `minioBackend` 适配层封装 MinIO SDK；`test/integration/minio_containers_test.go` 在 `integration && containers` 下可选运行真实 MinIO 基本契约；`internal/pkg/file` 依赖 `storage.ObjectStore` 提供上传下载与 HTTPHandler；`internal/pkg/redirect` 为独立错误封装。三者目前均未进入默认 `cmd/kratos-wsx-layout`/`internal/data`/`configs` 装配，但 `go.mod`、`go build ./...` 与 `go test ./...` 已包含其全部依赖与测试。
- S3 配置仅在 `internal/conf/conf.proto:43-44,324-350` 预留，未加入 `configs/config*.yaml`、`internal/conf/validate.go:13-62` 的 `Validate` 校验链或 Wire provider；详见 MAINT-05。

### 1.4 生成链路
- `buf.yaml` 声明 `api` 与 `internal` 两个 buf 模块，依赖 `googleapis`/`protovalidate` 并锁定在 `buf.lock`；lint 使用 `STANDARD` 但关闭 7 条规则（`PACKAGE_VERSION_SUFFIX`、`PACKAGE_DIRECTORY_MATCH` 等，`buf.yaml:11-18`）。
- `make api`：`buf generate --template buf.gen.yaml` → `buf build --as-file-descriptor-set -o "$tmp" api`（临时文件 `mktemp`）→ `go run ./cmd/openapi-envelope -input openapi.yaml -descriptor "$tmp"` 原地改写 `openapi.yaml` → 复制到 `internal/server/docs/openapi.yaml`（`Makefile:20-26`）。
- `make config`：`buf generate --template buf.gen.config.yaml` 生成 `internal/conf`（`Makefile:15-16`）。
- `make generate`：`go run -mod=mod github.com/google/wire/cmd/wire ./cmd/kratos-wsx-layout` → `go generate ./...` → `go mod tidy`（`Makefile:40-43`）。
- `go generate ./...` 还会触发：`cmd/kratos-wsx-layout/wire_gen.go:3` 的 wire 指令、`internal/data/ent/generate.go:5` 的 Ent 生成、`internal/biz/todo.go:297` 的 mockgen（`go tool mockgen`）。
- `buf.gen.yaml:5,8,11,14` 通过 `go run ...@version` 固定 protoc 插件：`protoc-gen-go@v1.36.11`、`protoc-gen-go-grpc@v1.6.2`、`protoc-gen-go-http/v3@v3.0.0-20260526000039-30da04b769dc`、`protoc-gen-openapi@v0.7.1`；`buf.gen.config.yaml:5` 同样固定 `protoc-gen-go@v1.36.11`；`go.mod:160` 只对 mockgen 使用 `tool go.uber.org/mock/mockgen`。
- 生成文件头与运行库存在漂移迹象：`api/todo/v1/todo.pb.go:3` 为 `protoc-gen-go v1.36.11`（`go.mod:45` 为 protobuf v1.36.12）；`api/todo/v1/todo_http.pb.go:3` 为 `protoc-gen-go-http v2.9.2`（`buf.gen.yaml:11` 为伪版本 `v3.0.0-...`）。
- `cmd/openapi-envelope` 为 616 行实现 + 401 行测试，自行识别流式 RPC、补齐统一响应 envelope schema，并保留默认错误响应 schema。

### 1.5 文档体系
- `docs/packages.md` 848 行是模块概览；`docs/packages/` 32 个文件共 8,737 行是详细文档（新增 `storage.md`、`file.md`、`redirect.md`、`i18n.md`）。
- `docs/design/` 已新增 11 个专题审查文件（含 `file-storage.md`），`docs/design-review.md` 作为索引；本文为其中之一，各专题均已按 `965c738` 基线及当前工作树修复批次更新状态。
- 根目录 `AGENTS.md` 323 行、`README.md` 377 行、`CHANGELOG.md` 233 行（18,140 字节）。
- `docs/configuration.md` 357 行、`docs/database-orm.md` 65 行、`docs/gap-analysis.md` 66 行。
- 当前 `docs/packages.md` 与详细文档多处重复同一事实（例如 `errs` 的构造与错误示例、`logger`/`health`/`response`/`storage`/`file` 行为说明）；`docs/packages.md` 顶部虽已增加详细文档索引表（`docs/packages.md:9-18`），正文仍保留各模块 API 概览。
- `docs/packages.md:761-763` 仍存在"存在请求上下文时会自动填充……（无值时省略）："后缺示例的悬空段落。
- 文档与实现存在局部漂移：`README.md:184-187` 的共享辅助包清单遗漏 `redirect`（正文 `README.md:13,145` 已列出）；`docs/gap-analysis.md:49` 仍称 `storage` 只有本地实现、"S3/OSS 可按接口扩展"，未反映已实现的 `S3Store`；`docs/gap-analysis.md` 是 2026-12-16 的补齐快照（`docs/gap-analysis.md:3`），仍被 `README.md:22` 链接为"缺失能力与依赖清单"。
- `docs/configuration.md:206-213` 已准确说明 `S3` 是预留配置；但 `internal/conf/conf.proto:325-326` 的"启用时会校验 endpoint、bucket 与凭据配置"与当前 `Validate` 未校验 S3 的实现不一致。
- `docs/design/` 各专题均已从 `b136184` 迁移到 `965c738` 基线（并注明当前工作树含后续未提交修复批次），不再是仅本文更新的状态。
- `docs/database-orm.md` 是唯一接近决策记录（ADR）的文档，但仍没有统一的 ADR 目录、状态字段或替代关系。

### 1.6 命名、版本、提交与分发
- API 包：`api/todo/v1` 使用带版本目录与 `todo.v1` 包；`internal/conf/conf.proto:2` 使用未版本化的 `package kratos.api`，`buf.yaml` 因此关闭版本/目录匹配规则。
- 包命名：`internal/pkg/database/ent` 的 Go 包名为 `entdb`，而 `internal/data/ent` 包名为 `ent`，仓库内有 2 个 ent 相关包名/目录，需要调用方区分。
- 版本：仓库没有任何 git tag（`git tag -l` 为空）；Makefile 的 `VERSION` 依赖 `git describe --tags --always`（`Makefile:3`），无 tag 时退化为短哈希；`CHANGELOG.md:5` 只有 `[Unreleased]` 一节。
- 提交规范：使用 Conventional Commits；`AGENTS.md:314-315` 规定重新生成文件与源文件同一提交。
- 模板分发：README 的"创建新项目"（`README.md:26-43`）要求复制仓库、`go mod edit -module`、手工替换 import、重命名命令/API、替换示例资源后 `make all`。
- 非生成文件 112 个、生成文件 18 个包含 `kratos-wsx-layout` 路径（全仓相关匹配 310 处），没有脚本或升级指南。

## 2. 问题清单
严重度定义：

- 高 = 影响模板用户升级/供应链/不可审查风险。
- 中 = 显著增加长期维护或漂移成本。
- 低 = 局部体验或清理项。

状态定义：`已修复`（附当前证据）、`部分修复`、`未修复`。历史 ID 保持稳定；本次新增问题使用下一个编号 `MAINT-05`。

### 2.1 问题汇总
| ID | 严重度 | 状态 | 主题 |
|---|---|---|---|
| MAINT-01 | 高 | 未修复 | 可选时序库/对象存储与迁入包扩大默认依赖/构建面 |
| MAINT-02 | 中 | 未修复 | 测试与工具依赖无法在主模块中隔离 |
| MAINT-03 | 高 | 未修复 | 生成器、运行时与工具版本漂移 |
| MAINT-04 | 中 | 部分修复 | 工具链版本声明分散且不封闭 |
| MAINT-05 | 中 | 未修复 | S3 配置预留但未接线/校验，注释与实现漂移 |
| GEN-01 | 高 | 未修复 | OpenAPI 后处理是深度耦合的自定义生成器 |
| GEN-02 | 中 | 未修复 | 生成命令重复执行与隐式改写 |
| GEN-03 | 中 | 未修复 | 生成物与 OpenAPI 双副本增加审查和替换成本 |
| GEN-04 | 低 | 未修复 | 无迁移策略但与 Ent migrate 生成能力并存 |
| CI-01 | 高 | 未修复 | CI 非封闭且缺少供应链/依赖健康检查 |
| CI-02 | 中 | 未修复 | 100% 覆盖率门禁与测试体量的长期成本 |
| DB-01 | 中 | 未修复 | 数据库迁入包体量与历史兼容 API 形成包袱 |
| DB-02 | 中 | 未修复 | 分层与 ORM/时序边界有文档但缺少自动执行 |
| DOC-01 | 高 | 部分修复 | 缺少 ADR/决策记录体系 |
| DOC-02 | 高 | 未修复 | 文档重复导致高漂移风险 |
| DOC-03 | 中 | 部分修复 | 文档契约缺少自动校验，历史快照仍作为现状入口 |
| TPL-01 | 高 | 未修复 | 缺少模板版本化与升级路径 |
| TPL-02 | 中 | 未修复 | 命名/版本约定不一致且 lint 例外偏宽 |
| SUP-01 | 高 | 未修复 | 许可证/来源与供应链合规信息不足 |

### 2.2 问题详情
#### MAINT-01｜高｜可选时序库/对象存储与迁入包扩大默认依赖/构建面
- 状态：未修复
- 证据：
  - `go.mod:10,18,20,26` 直接引入 IoTDB/InfluxDB/MinIO/TDengine 客户端；MinIO 新增 1 个直接与 9 个间接 `require`。
  - 时序三者只在 `internal/pkg/database/{iotdb,influxdb,tdengine}` 与测试中被引用；MinIO 只在 `internal/pkg/storage/s3.go:12-14`/`s3_test.go` 中被引用；`internal/data`、`cmd/kratos-wsx-layout`、`configs` 无引用（grep 结果为空，`go list -deps ./cmd/kratos-wsx-layout` 中 MinIO 与时序驱动包数量均为 0）。
  - `internal/pkg/database` 生产 8,375 行、测试 24,924 行（其中时序 4,175/12,953 行）；`internal/pkg` 生产 20,083 行、测试 44,701 行；`go test ./...`/`go vet ./...`/`go build ./...` 覆盖整个模块。
- 影响：
  - 模板用户即使不使用时序库或 S3，也要下载/升级这些驱动，`go.mod` 安全更新、模块缓存与编译时间被可选能力拖累；`cmd/kratos-wsx-layout` 二进制虽未链接它们，但全仓构建/测试面已包含。
  - 迁入包的大测试集约占 `internal/pkg` 测试 56%，新增 S3/文件封装又增加约 3,491 行生产与测试代码，成为默认维护负担。
- 建议：
  - 在文档中明确时序库与 S3 的"可选/实验"状态及默认未装配事实。
  - 评估拆分为独立 Go module、独立 `internal/pkg/database/timeseries`/`internal/pkg/storage/s3` 包组或 build tag。
  - 在 `Makefile`/CI 增加可选的单元测试分组，默认快速流水线不编译未装配驱动。

#### MAINT-02｜中｜测试与工具依赖无法在主模块中隔离
- 状态：未修复
- 证据：
  - `go.mod:9,11,27` 将 `miniredis`、`kin-openapi`、`testcontainers-go` 列为直接 `require`。
  - `testcontainers-go` 带出 19 个 moby/containerd/docker/opencontainers 相关间接模块（`go.mod:57-58,69-76,104-112,118-119`）。
  - mockgen 通过 `tool` 指令固定在主模块（`go.mod:160`）。
- 影响：
  - Go 主模块没有 dev-dependency 区分，所有模板用户都继承测试容器/契约测试依赖及其间接依赖面。
  - `go mod download` 成本、供应链审计面与 CVE 跟踪范围扩大。
- 建议：
  - 保留单模块是简化优先，但应提供明确的 `go mod` 依赖分类说明。
  - 若依赖体积是核心指标，可把容器集成测试拆到 `test/containers` 子模块（普通集成测试仍留主模块），并在 CI 中分别执行。

#### MAINT-03｜高｜生成器、运行时与工具版本漂移
- 状态：未修复
- 证据：
  - `go.mod:45` 为 `protobuf v1.36.12`，但 `buf.gen.yaml:5`/`buf.gen.config.yaml:5` 固定 `protoc-gen-go@v1.36.11`；生成文件头（`api/todo/v1/todo.pb.go:3`、`internal/conf/conf.pb.go` 头部）也是 `v1.36.11`。
  - `buf.gen.yaml:11` 固定 `protoc-gen-go-http/v3@v3.0.0-20260526000039-30da04b769dc`，而 `api/todo/v1/todo_http.pb.go:3` 头部打印 `protoc-gen-go-http v2.9.2`。
  - `go.mod:30-32` 的 `otel` 1.48.0 与 OTLP exporter 1.43.0 不同步。
  - `go.mod:66-67` backoff v4/v5 并存；`go.mod:47,146-147` 存在三套 YAML 模块。
- 影响：
  - 运行时与生成代码版本语义可能错位；插件伪版本与生成头不一致使"生成物是否来自当前工具链"难以审计。
  - 多版本家族增加升级/安全补丁遗漏概率。
- 建议：
  - 建立版本对齐清单（`protobuf`/`grpc`/protoc 插件、otel 全家桶、YAML 统一到一套）。
  - 升级时以 `go get` + 重新生成 + `make all` 一次性提交。
  - 在 CI 增加插件版本/生成头一致性断言，避免伪版本与运行库长期漂移。

#### MAINT-04｜中｜工具链版本声明分散且不封闭
- 状态：部分修复
- 证据：
  - 已部分改善：mockgen 已通过 `go.mod:160` 的 `tool go.uber.org/mock/mockgen`（v0.6.0）及 `internal/biz/todo.go:297` 的 `go tool mockgen` 固定，不再依赖网络解析版本。
  - 仍未封闭：`Makefile:8-11` 仍用 `@latest` 安装 wire/buf/mockgen（mockgen 与 `go tool` 形成两套来源）。
  - `Makefile:41` 与 `cmd/kratos-wsx-layout/wire_gen.go:3` 用 `go run -mod=mod github.com/google/wire/cmd/wire`。
  - `buf.gen.yaml:5,8,11,14` 与 `buf.gen.config.yaml:5` 使用 `go run ...@version` 每次联网解析。
  - CI 中 `bufbuild/buf-setup-action@v1` 未指定 buf 版本（`.github/workflows/go.yml:40-43`）。
  - CI 中 `golangci-lint-action@v7` 使用 `version: latest`（`.github/workflows/go.yml:69-72`）；Go 由 `go-version-file: go.mod` 决定（第 17-20 行）。
- 影响：
  - 本地 `make init` 与 CI 使用的 buf/wire/mockgen/golangci 版本可能不同。
  - 插件 `go run @version` 依赖网络与模块缓存，离线/受限网络不可复现。
  - `latest` 会在上游发布时无预警改变 lint 或生成行为。
- 建议：
  - 把 buf/wire/mockgen 统一为固定版本来源（推荐 `go tool` 或仓库内版本清单，Makefile/CI 共用），移除 `@latest`。
  - `buf-setup-action` 指定版本，golangci-lint 固定版本并提交 `.golangci.yml`。
  - CI 增加 `go mod verify` 与生成工具版本打印。

#### MAINT-05｜中｜S3 配置预留但未接线/校验，注释与实现漂移
- 状态：未修复（本次新增）
- 证据：
  - `internal/conf/conf.proto:43-44` 在 `Bootstrap` 增加 `S3 s3 = 18`；`:324-350` 定义 12 个字段，`:325-326` 注释称"当前模板尚未装配到服务，默认关闭。启用时会校验 endpoint、bucket 与凭据配置"。
  - `internal/conf/validate.go:13-62` 的 `Validate` 依次校验 log/pool/server/tracing/metrics/auth/security/rate_limit/idempotency/client/registry/cache/lock/mq/jobs/data，全文无 S3 校验函数或调用；`configs/config*.yaml` 无 `s3` 配置段；`cmd/kratos-wsx-layout`、`internal/data` 无 `internal/pkg/storage`/S3 provider。
  - `internal/pkg/storage/s3.go:92-148` 的 `NewS3Store` 会校验 endpoint、bucket、凭证、`MaxRetries < 0`，但 `S3Options` 的 `PartSize uint64`、`Concurrency uint` 与 proto 的 `int64`/`int32`（注释要求"不得为负"）需要显式转换与校验；proto 无 `Credentials` 字段，`S3Options.Credentials` 只能由调用方构造。
  - 生成的 `internal/conf/conf.pb.go:61-62`、`:1448-1451` 已包含 `S3` 字段与相同注释；`docs/configuration.md:206-213`、`docs/packages/storage.md:125-127`、`AGENTS.md:305-310` 均说明其未接入；但 `docs/gap-analysis.md:49` 仍停留在"本地实现，S3/OSS 可按接口扩展"。
- 影响：
  - 模板使用者在配置结构/生成代码中看到 S3 选项，但设置后不会生效；proto 注释承诺的 endpoint/bucket/凭据校验实际不存在，且负数 `part_size`/`concurrency` 等非法值可通过配置加载。
  - 未来接入时需要同时补齐默认配置、环境变量占位符、Secret/K8s 注入、校验、provider 与健康/关闭生命周期，字段类型与凭证链映射分散，容易产生二次漂移。
- 建议：
  - 二选一并保持同一提交：完整接线 S3（补默认配置与 `${S3_*}` 占位符、`validateS3`、provider/健康检查、类型转换与映射测试、文档/ConfigMap/Secret 约定）；或在真正接入前移除/暂缓 `Bootstrap.s3` 与生成字段，避免死配置面。
  - 至少修正 `conf.proto` 注释，增加 `Validate` 对 enabled/endpoint/bucket/凭证/负数限制的校验及 `conf.S3`→`storage.S3Options` 映射测试，并同步 `docs/gap-analysis.md` 等过时描述。

#### GEN-01｜高｜OpenAPI 后处理是深度耦合的自定义生成器
- 状态：未修复
- 证据：
  - `cmd/openapi-envelope/main.go` 616 行 + `main_test.go` 401 行（仅 2 个测试函数），依赖 `protoc-gen-openapi@v0.7.1`（`buf.gen.yaml:14`）生成的 YAML 节点结构。
  - `make api`（`Makefile:20-26`）先原地改写根目录 `openapi.yaml`，再无校验地复制到 `internal/server/docs/openapi.yaml`；虽然已使用 `mktemp` 生成临时 FileDescriptorSet（`Makefile:22-24`），但后处理仍是原地改写。
  - 后处理通过路径/operationId 中的 `stream|bidi|watch|sync` 等启发式识别流式接口（`main.go:119-134`）。
- 影响：
  - 升级 `protoc-gen-openapi` 或调整 proto 命名可能静默改变 YAML 结构/流式识别结果。
  - 后处理器与生成器版本、流式约定、统一响应 schema 三处需要同步维护，是模板中最脆弱的生成环节之一。
- 建议：
  - 把该后处理视为受版本约束的代码生成组件，固定 `protoc-gen-openapi` 版本并在 CI 保存 golden/契约测试。
  - 优先将 envelope/流式识别改由显式 proto option 驱动，减少对 operationId/路径关键字的启发式依赖。
  - `make api` 复制前做一次 schema 校验，而不是仅生成后由 `TestOpenAPISpec` 事后检查。

#### GEN-02｜中｜生成命令存在重复执行与隐式改写行为
- 状态：未修复
- 证据：
  - `Makefile:40-43` 的 `generate` 先显式运行 wire，再执行 `go generate ./...`。
  - `cmd/kratos-wsx-layout/wire_gen.go:3` 自身也有 `//go:generate go run -mod=mod github.com/google/wire/cmd/wire`，导致 wire 被触发两次。
  - `go generate ./...` 同时触发 `internal/data/ent/generate.go:5`（Ent）与 `internal/biz/todo.go:297`（mockgen），最后 `go mod tidy`。
  - wire/ent 命令都使用 `-mod=mod`，允许生成过程改写 `go.mod`/`go.sum`。
- 影响：
  - 生成顺序和副作用不直观；本地生成可能短暂修改依赖文件。
  - CI 仅靠 `make all` 后的 `git status --porcelain` 才发现漂移；新增生成包时容易漏掉入口或重复执行。
- 建议：
  - 明确"唯一生成入口"，去掉 `wire_gen.go` 的重复 `go:generate` 或取消 Makefile 的显式 wire 步骤。
  - 拆分 `generate-proto`/`generate-wire`/`generate-ent`/`generate-mocks` 子目标。
  - 统一使用只读依赖模式，并在末尾由单一目标执行 tidy/漂移检查。

#### GEN-03｜中｜生成物与 OpenAPI 双副本增加审查和替换成本
- 状态：未修复
- 证据：
  - 受控生成物 30 个文件、10,300 行；其中 `internal/conf/conf.pb.go` 2,835 行（含 S3 预留字段），`internal/data/ent/` 21 个文件、4,417 行。
  - `openapi.yaml` 与 `internal/server/docs/openapi.yaml` 均为 448 行且内容相同（`cmp` 无差异），前者是生成源，后者是内嵌副本。
  - 生成器在 `api/todo/v1/todo.pb.go`、`internal/data/ent/*`、`internal/conf/conf.pb.go:2702`、`internal/biz/mocks/mock_todo.go:16` 等 18 个文件中写入模板模块路径（全仓相关匹配 310 处，非生成文件 112 个）。
- 影响：
  - 生成物 diff 与业务 diff 混在一起，审查者难以区分真实语义变化。
  - `AGENTS.md` 禁止手改生成物，但模板用户替换模块路径/服务名时必须处理生成物。
  - 双 OpenAPI 副本若绕过 `make api` 手工编辑会立即失配；预留 S3 配置也会进入受控生成物形成额外审查噪声。
- 建议：
  - 继续提交生成物以支持模板开箱即用，但在 PR 模板/CI 中强制"生成物变更必须与源 proto/schema 同提交"，并考虑按生成目录拆分 CODEOWNERS。
  - 为模板创建流程提供 `make init-project MODULE=...` 脚本，统一处理 import、proto package、示例资源与生成物重生成。

#### GEN-04｜低｜无迁移策略但与 Ent migrate 生成能力并存
- 状态：未修复
- 证据：
  - `docs/configuration.md:203-204` 与 `docs/database-orm.md:64-65` 声明模板不提供 migrations 工具、已移除 `auto_migrate`；`AGENTS.md:259-262` 同样约定手工 SQL/手工 DDL。
  - 默认 Ent 生成物仍包含 `internal/data/ent/migrate/migrate.go`、`migrate/schema.go`。
  - `internal/data/ent/client.go:24-25,38` 暴露 `Schema *migrate.Schema` 与 `Schema.Create`。
- 影响：
  - 仓库同时传达"禁止自动建表"与"生成的 Client 暴露迁移入口"，模板用户可能误用 `client.Schema.Create`。
  - 与文档所说的手工 SQL 变更约定产生认知冲突。
- 建议：
  - 在 Ent 生成配置中明确是否禁用 migrate 包/字段（或在生成后裁剪并加测试）。
  - 若必须保留，在文档中明确"仅测试/禁用 auto migrate 的运行约定"，并用 wrapper 隐藏迁移入口。

#### CI-01｜高｜CI 非封闭且缺少供应链/依赖健康检查
- 状态：未修复
- 证据：
  - `.github/workflows/go.yml` 仅一个 workflow：`actions/checkout@v4`、`actions/setup-go@v5`、`actions/cache@v4`、`bufbuild/buf-setup-action@v1`、`golangci/golangci-lint-action@v7` 均用可变 tag 而非提交 SHA（第 15、18、28、41、70 行）。
  - 无 `.golangci.yml`；工作流无 `permissions`/`concurrency`。
  - 仓库没有 Dependabot/Renovate 配置，也没有 `govulncheck`、许可证扫描、SBOM 生成或 `go mod verify` 步骤。
  - 静态检查为 `buf lint`、`go vet ./...`、`make lint-openapi` 与最新 golangci-lint（第 50-53、66-72 行）；新增的 ConfigMap/K8s/Compose 检查（第 55-64 行）覆盖部署一致性但未覆盖供应链健康。
- 影响：
  - 上游 action/tool 更新或标签移动会改变构建结果。
  - 依赖 CVE 与许可证变化不会被 CI 主动发现；模板复制到私有仓库后供应链基线不完整，也不利于企业合规审计。
- 建议：
  - action 按 commit SHA 固定并加注释，指定 buf/golangci 版本。
  - 增加 `permissions: contents: read`、并发取消。
  - 引入 `govulncheck`、依赖更新自动化（Dependabot/Renovate 分组更新）和许可证/SBOM 生成（`go-licenses` 或 CycloneDX）。
  - 提供 `.golangci.yml` 作为显式 lint 契约。

#### CI-02｜中｜100% 覆盖率门禁与测试体量的长期成本
- 状态：未修复
- 证据：
  - `Makefile:4` `COVERAGE_MIN?=100`；`Makefile:99-103` 通过 grep 排除 `api/`、`cmd/`、`internal/data/ent/`、`mocks/`、`.pb.go` 后强制 100%。
  - `internal/pkg` 生产 20,083 行对应测试 44,701 行（约 2.2 倍），其中迁入数据库封装测试 24,924 行；新增 `file`/`storage`/`redirect` 测试约 2,052 行（`file` 1,044、`s3_test.go` 915、`redirect` 93 等）。
  - CI 重复运行单元测试（`make test` + `go test -v -race -tags=integration` 以及容器集成测试）、构建与部署检查（`.github/workflows/go.yml:74-84`）。
- 影响：
  - 每个小改动（包括可选时序封装、S3 与工具型 helper）都要求补齐高密度测试，模板升级和删除包时测试清理量大于生产代码。
  - 100% 门禁容易诱发为覆盖率而写的脆弱测试，CI 时长随模板扩张明显增长。
- 建议：
  - 把 100% 作为核心层目标，对迁入的兼容/可选包评估按目录分组门禁或允许合理排除（如平台驱动适配分支）。
  - 把数据库时序/S3/容器测试拆为可选 CI job，保留核心 `service`/`biz`/`data`/`server` 的覆盖率门禁。

#### DB-01｜中｜数据库迁入包体量与历史兼容 API 形成长期包袱
- 状态：未修复
- 证据：
  - `internal/pkg/database` 9 个子包、8,375 行生产代码（测试 24,924 行）。
  - `NewRedisPool(config)` 不返回 error（`internal/pkg/database/redis/redis.go:256`，推荐 `NewRedisPoolWithError` 在第 235 行）。
  - 大量 Redis 方法使用 `*context.Context` 历史签名（如 `Get(ctx *context.Context, ...)` 第 337 行、`HGet` 第 420 行）；弃用常量 `REDIS_FIND_NULL_ERROR`（第 59-61 行）。
  - InfluxDB 的 `Deprecated: QuerySql/QuerySqlContext`（`internal/pkg/database/influxdb/db.go:599,608-609`）；包级 `WithDialectTx(tx, style)` 旧版本仍保留。
  - `docs/packages/database.md` 与 `docs/packages/database-timeseries.md` 大量记录"兼容旧签名/旧布局"（例如 `docs/packages/database.md:293-305,324-325`、`docs/packages/database-timeseries.md:268-269`）。
- 影响：
  - 迁入包的兼容层成为模板的永久 API 面，未来重构需要一直保留双接口。
  - 模板用户又不需要这些历史包袱，维护者需要同时维护新旧路径与文档。
- 建议：
  - 为迁入包设定明确的兼容窗口与弃用计划（例如下一个模板大版本移除 `NewRedisPool`/指针 context/`QuerySql`）。
  - 将兼容层与核心实现隔离并标注目标删除版本。
  - 文档区分"模板推荐 API"与"历史兼容 API"。

#### DB-02｜中｜分层与 ORM/时序边界有文档但缺少自动执行
- 状态：未修复
- 证据：
  - `AGENTS.md` 与 `docs/database-orm.md:56-65` 规定 `service` 不得导入 `data`、`biz` 不得导入 DTO/PO、禁止双 ORM 写同一批表。
  - 仓库中没有分层架构测试、`depguard` 或 `.golangci.yml`（全文搜索 `go/parser`/`go/ast`/`depguard`/架构规则无结果）。
  - 数据库封装保留公开逃生口：`EntClient.DataBase dialect.Driver`（`internal/pkg/database/ent/db.go:94-96`）、`TDengineClient.DataBase *sql.DB`（`internal/pkg/database/tdengine/db.go:116-118`）、`RedisPool.Client()` 直接返回底层客户端（`internal/pkg/database/redis/redis.go:278-281`）；三套时序客户端也公开底层句柄。
- 影响：
  - 边界目前依赖评审与自觉；模板使用者复制后很容易直接使用公开底层句柄或跨层 import。
  - 长期会侵蚀可测试性与双 ORM 约束；文档中的"禁止"没有可验证门禁。
- 建议：
  - 增加轻量 import 规则测试或 go-arch/depguard 配置，至少检查 `biz`/`service`/`data` 的禁止 import。
  - 为"逃生口"补充使用场景与封装替代方案，必要时在 `internal/data` 内收口暴露范围。

#### DOC-01｜高｜缺少 ADR/决策记录体系
- 状态：部分修复
- 证据：
  - 已建立 `docs/design/`（11 个专题，含 `file-storage.md`）与 `docs/design-review.md` 作为设计审查与问题索引（`docs/design-review.md:1-12`），各专题状态已按当前工作树修复批次同步，但整套文档仍是审查报告形态。
  - 仍没有 `docs/adr/` 或 `docs/design/adr/` 目录，也没有统一的 ADR 模板（Status/Date/Context/Decision/Consequences/Supersedes）或替代关系。
  - 决策仍分散在 `docs/database-orm.md`（无状态/日期）、`docs/gap-analysis.md`（日期为 2026-12-16 的补齐清单，`docs/gap-analysis.md:3`）、`AGENTS.md`、`CHANGELOG.md` 和代码注释中；设计专题已统一基线但尚未形成 ADR 目录。
- 影响：
  - 后续维护者难以判断某条约束为何存在、何时可以变更、是否被替代。
  - 例如"Ent-only""不提供 migrations""统一 envelope 只用于一元 HTTP""time series 不接入默认 Data""S3 配置预留不接线"等决策的上下文散落，人员更替后容易重复讨论或悄然违反。
- 建议：
  - 建立 `docs/adr/`（或 `docs/design/adr/`）最小模板：标题/编号、Status、Date、Context、Decision、Consequences、Supersedes。
  - 把已有 `database-orm.md`、gap-analysis 中的长期决策和新增加的 S3 预留决策迁移为 ADR；`gap-analysis` 转为历史归档。
  - 变更规则/选型时要求新增或 supersede ADR。

#### DOC-02｜高｜文档重复导致高漂移风险
- 状态：未修复
- 证据：
  - `docs/packages.md` 848 行与 `docs/packages/*.md` 8,737 行大量重复（同一模块的 API、示例、行为在总览与详细页各写一份）；新增的 `storage`/`file`/`redirect` 也同时在总览与详细页重复摘要。
  - `docs/packages.md:761-763` 仍存在"存在请求上下文时会自动填充 `meta.request_id` 和 `meta.trace_id`（无值时省略）："后无示例的悬空内容。
  - `docs/configuration.md`、README、AGENTS、`docs/packages/database.md` 对中间件顺序、配置项、模块边界也各有复述。
  - 已出现具体漂移：`README.md:184-187` 的共享辅助包清单遗漏 `redirect`；`docs/gap-analysis.md:49` 仍写 S3/OSS 可按接口扩展而 S3Store 已实现；`internal/conf/conf.proto:326` 的校验承诺与 `Validate` 不一致。
  - 近期 `8be1d74`/`965c738` 等提交持续手工同步 README、AGENTS、CHANGELOG、docs/packages 与多个详细页，反映出手工同步面仍然很大。
- 影响：
  - 每次行为/API/配置变动需要人工同步 3-5 处，漏改即产生代码与文档矛盾。
  - 总览页与详细页对同一事实的表述会随时间分叉，模板用户无法判断哪一份是权威来源。
- 建议：
  - 把 `docs/packages.md` 瘦身为索引 + 分类导航（每个模块只保留一句话定位并链接到 `docs/packages/<module>.md`），删除重复 API/示例。
  - 把配置项参考和中间件顺序各归口到唯一文档。
  - 在 PR 规范中要求文档变更与代码同提交（已有 CHANGELOG/生成物规则可扩展），并同步修正 README/AGENTS/gap-analysis 的漏项。

#### DOC-03｜中｜文档契约缺少自动校验，历史快照仍作为现状入口
- 状态：部分修复
- 证据：
  - 已部分补充部署/配置自动校验：新增 `scripts/check-configmap`、`scripts/check-k8s`、`scripts/check-single-config` 与 `Makefile:69-94` 目标，并在 CI 运行 ConfigMap 漂移、K8s 结构与 Compose 校验（`.github/workflows/go.yml:55-64`）。
  - 仍缺少文档契约自动校验：没有配置键与 `internal/conf/conf.proto` 的对照测试、包文档链接/示例校验或 README 命令测试；`TestOpenAPISpec` 只校验 OpenAPI（`Makefile:64-67`）。
  - `docs/gap-analysis.md` 是 2026-12-16 的"补齐清单"（`docs/gap-analysis.md:3`），P0-P2 全部勾选，却仍被 `README.md:22` 链接为"缺失能力与依赖清单"，且其中 `storage` 仍描述为本地实现（`:49`），容易被误读为当前缺口/路线图。
- 影响：
  - 配置/Package API 变化时文档漂移只能靠人工发现（S3 注释与实现矛盾、README 清单遗漏 redirect 已发生）。
  - 历史快照与现状文档混放，增加新成员判断成本。
- 建议：
  - 将 `gap-analysis.md` 标注为历史快照并移动到 `docs/archive/` 或重写为 ADR/路线图，README 链接同步改名。
  - 在现有部署脚本基础上增加配置键 smoke test（解析 `configs/config*.yaml` 与 `conf.proto` 字段一致性，含 S3 预留段）、文档链接/代码块引用检查。
  - 让 `docs/configuration.md` 中关键默认值由测试或脚本核对，并在文档中固定"权威来源"边界。

#### TPL-01｜高｜缺少模板版本化与升级路径
- 状态：未修复
- 证据：
  - `git tag -l` 为空；`Makefile:3` 的版本来自 `git describe --tags --always`；`CHANGELOG.md` 只有 `[Unreleased]`（`CHANGELOG.md:5`）。
  - README 的"创建新项目"（`README.md:26-43`）只说明复制仓库、`go mod edit -module`、手工替换 import/命令/API、替换示例资源。
  - 没有升级指南、迁移脚本、模板版本号或"从上游模板同步变更"的命令。
  - 模板模块路径出现在 112 个非生成文件与 18 个生成文件中，全仓相关匹配 310 处。
- 影响：
  - 模板用户一旦复制就无法低成本获取上游修复（依赖升级、安全修复、新包、生成链路调整），只能逐文件合并。
  - 缺少 tag/release 也使 `VERSION`、CHANGELOG、下游锁定模板版本不可用。
  - 模板本身演进越快（如近期增加 S3/文件/重定向与设计文档），下游分叉成本越高。
- 建议：
  - 为模板发布语义化 tag，并在 CHANGELOG 中维护版本段。
  - 提供 `make init-project MODULE=...`/`make upgrade-template` 脚本与 `UPGRADING.md`（说明不可自动合并的目录和重生成步骤）。
  - 在 CI 增加"用脚本从模板创建项目并 `make all && go test`"的冒烟测试，验证替换成本。

#### TPL-02｜中｜命名/版本约定不一致且 lint 例外偏宽
- 状态：未修复
- 证据：
  - `api/todo/v1` 使用版本化包 `todo.v1`，`internal/conf/conf.proto:2` 使用未版本化 `package kratos.api`。
  - `buf.yaml:11-18` 关闭 7 条 lint 规则（`PACKAGE_VERSION_SUFFIX`、`PACKAGE_DIRECTORY_MATCH`、`PACKAGE_SAME_JAVA_PACKAGE`、`ENUM_VALUE_PREFIX`、`RPC_REQUEST_RESPONSE_UNIQUE`、`RPC_REQUEST_STANDARD_NAME`、`RPC_RESPONSE_STANDARD_NAME`）。
  - `internal/pkg/database/ent` 包名 `entdb` 与 `internal/data/ent` 包名 `ent` 并存，`docs/packages/database.md:12,21` 用 `entdb` 作为公共包名说明。
- 影响：
  - 新资源/新内部 proto 缺少明确命名模板；宽泛 lint 例外会掩盖新 proto 的 AIP 偏差。
  - 同名 ent 包让 import 别名与文档阅读成本上升；例外虽有 AGENTS 解释，但没有"新增代码必须遵守的最小规则"清单。
- 建议：
  - 在 AGENTS/文档中列出新增 proto 的命名与版本模板（含 `internal/conf` 是否允许继续使用 `kratos.api` 的边界）。
  - 把 lint 例外限定到具体路径/文件（buf ignore 或分模块配置），避免全局关闭影响 `api/` 新文件。
  - 评估统一 Ent 包命名或明确 alias 约定。

#### SUP-01｜高｜许可证/来源与供应链合规信息不足
- 状态：未修复
- 证据：
  - `LICENSE:1-3` 仅包含 MIT License 与 `Copyright (c) 2020 go-kratos`。
  - `docs/packages.md:675` 与 `docs/gap-analysis.md:58` 说明 `internal/pkg/database` 由独立库 `gitea.com/ljq/db` 迁移改造，但仓库没有 NOTICE/THIRD_PARTY_LICENSES 或迁入代码的许可证/版权说明。
  - CI 无许可证检查、SBOM、`go mod verify` 或漏洞扫描（见 CI-01）。
  - `go.mod` 43 个直接依赖覆盖数据库驱动（MySQL/PostgreSQL/SQLite/TDengine/IoTDB/InfluxDB）、对象存储（MinIO）、Auth、OpenTelemetry、Docker/testcontainers 等广泛生态；新增 MinIO 依赖进一步扩大供应链表面。
- 影响：
  - 模板分发/商用前难以证明迁入代码与全部直接/间接依赖的许可证兼容性。
  - 来源链与版权归属在长期维护/审计时不可追溯；依赖漏洞响应缺少自动化发现与记录。
- 建议：
  - 补充 `NOTICE`/第三方许可证清单（包含 `gitea.com/ljq/db` 迁入部分的原始许可证/版权；若同源需明确授权）。
  - 在 CI 增加许可证扫描与 SBOM（CycloneDX/SPDX）产物、`govulncheck` 与依赖更新策略。
  - 在 README/AGENTS 记录供应链基线（版本固定、发布签名/tag、漏洞响应流程）。

## 3. 权衡
1. **大而全模板 vs 按需裁剪**
   - 预置 30 个 `internal/pkg` 模块、3 个时序封装与 MinIO/S3 封装显著降低新项目起步成本，但把所有能力放进单模块必然带来依赖/测试面膨胀。
   - 若目标用户主要是中大型团队，保留全量并增加"可选能力清单/裁剪脚本"比直接删除更现实；若目标是轻量模板，应把时序封装、S3/文件封装与容器测试拆出默认路径。

2. **提交生成物 vs 现场生成**
   - 提交 30 个生成文件（10,300 行）让模板开箱可构建/可测试并支撑 CI 漂移检查，但牺牲 diff 可读性，且增加模块路径替换成本。
   - 保留生成物是合理默认，前提是生成源单一、生成命令幂等、PR 将生成物与源文件绑定审查。

3. **Ent-only + 无迁移工具**
   - 避免双 ORM 与自动建表带来的生产风险，换来人工 SQL 与 Ent 生成物（含 `migrate` 包）之间的张力。
   - 短期保持 Ent-only 更稳；需要清理的是生成物中未被允许的迁移入口与文档表述，而不是引入第二套 ORM。

4. **100% 覆盖率门禁**
   - 对模板核心分层非常有效，能防止复制后的回归；但对迁入的大封装包/时序适配器/S3 可选实现成本过高。
   - 可按目录分层门禁，保留核心层 100% 与可选包的独立阈值，而非全局 100%。

5. **文档详尽 vs 单一事实源**
   - 当前 `docs/` 14,095 行（其中 `docs/packages.md` 与详细页合计 9,585 行）保证上手信息充足，但总览与详细页重复、手工同步成本高。
   - 短期不值得重写全部文档；先把 `docs/packages.md` 变成索引、把配置/决策归口并加自动校验，收益最大。

6. **模板复制 vs 版本升级**
   - 复制模式简单、无需维护模板分发工具，但下游永久分叉。
   - 发布 tag + 迁移脚本 + 创建项目冒烟测试的成本远低于长期逐文件合并成本；如果仓库主要作为内部脚手架，可只做到"版本 tag + 明确升级清单"。

7. **私有迁入包 vs 外部模块**
   - 内部化后可自由修改、避免私有网络依赖，适合内部复用；代价是许可证/来源说明与兼容 API 成为模板自身负担。
   - 应至少补齐来源/许可证信息与兼容窗口，是否再拆回独立模块取决于复用范围。

8. **S3 配置预留 vs 完整接线**
   - 预留 proto 字段为后续接入提供接口草案，且不增加运行时依赖；但当前无校验/无默认值/无 provider，注释却承诺校验，已形成死配置面与文档漂移（MAINT-05）。
   - 若短期不接入，应移除或明确隔离；若决定接入，应把配置、Secret、校验、provider、健康检查与测试作为同一次变更交付。

## 4. 非目标
- 不评估业务功能正确性、运行时性能基准或具体部署可用性（如 K8s 清单、Dockerfile 细节）。
- 不执行代码修改、依赖升级、生成物重写或迁移；本文只给出维护性设计问题与建议。
- 不重新讨论 Kratos/Ent/时序库/S3 的技术选型优劣（仅在边界/维护成本层面评估）；不要求立即切换 ORM。
- 不审计单个第三方库源码或出具正式法律/许可证意见；"供应链风险"仅指仓库工程实践缺口。
- 不评价尚未接入默认装配的 S3/文件/重定向运行时功能实现，仅评估其依赖、配置预留、文档与维护边界。
- 不覆盖生产密钥扫描、运行时安全测试、发布签名等独立安全审计流程（可作为后续专项）；其他设计专题问题见 `docs/design/` 下对应文档。

## 5. 相关文件
- `go.mod`
- `go.sum`
- `Makefile`
- `.github/workflows/go.yml`
- `buf.yaml`
- `buf.gen.yaml`
- `buf.gen.config.yaml`
- `buf.lock`
- `cmd/openapi-envelope/main.go`
- `cmd/openapi-envelope/main_test.go`
- `cmd/kratos-wsx-layout/wire_gen.go`
- `internal/data/ent/generate.go`
- `internal/data/ent/client.go`
- `internal/biz/todo.go`
- `internal/pkg/database/redis/redis.go`
- `internal/pkg/database/influxdb/db.go`
- `internal/pkg/database/tdengine/db.go`
- `internal/pkg/database/ent/db.go`
- `internal/pkg/storage/storage.go`
- `internal/pkg/storage/s3.go`
- `internal/pkg/storage/s3_test.go`
- `internal/pkg/file/file.go`
- `internal/pkg/file/http.go`
- `internal/pkg/redirect/redirect.go`
- `internal/data/data.go`
- `internal/conf/conf.proto`
- `internal/conf/conf.pb.go`
- `internal/conf/validate.go`
- `api/todo/v1/todo.proto`
- `api/todo/v1/todo_http.pb.go`
- `openapi.yaml`
- `internal/server/docs/openapi.yaml`
- `docs/packages.md`
- `docs/packages/database.md`
- `docs/packages/database-timeseries.md`
- `docs/packages/storage.md`
- `docs/packages/file.md`
- `docs/packages/redirect.md`
- `docs/database-orm.md`
- `docs/gap-analysis.md`
- `docs/configuration.md`
- `docs/design-review.md`
- `docs/design/`
- `README.md`
- `AGENTS.md`
- `CHANGELOG.md`
- `LICENSE`
- `scripts/check-configmap`
- `scripts/check-k8s`
- `scripts/check-single-config`
