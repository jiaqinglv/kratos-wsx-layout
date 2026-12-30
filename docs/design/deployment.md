# 配置、环境与部署设计审查

- 审查对象：`仓库根` 的配置加载、环境覆盖、秘密注入、容器化、K8s 编排、CI 与工具链。
- 基线：`HEAD 965c738`（`docs: 补充存储与文件模块文档及代码注释`，2026-12-20），任务开始时工作区干净；当前工作树包含后续未提交修复批次，状态与行号按当前工作区核对。上一版基于 `b136184`；本次保留全部历史 ID（`CFG-01..08`、`DEP-01..08`），新增问题使用 `CFG-09`、`CFG-10`、`IMG-01`、`K8S-01`、`K8S-02`、`CI-01`。
- 文档分工：`docs/configuration.md` 是字段、默认值、端点与加载规则的权威参考，`docs/packages/configx.md` 是 `configx` API 与解析语义参考，`docs/gap-analysis.md` 是能力补齐记录。本文不重复这些事实，只审查设计意图、边界条件、漂移与演进成本，并给出可核对的证据。

## 1. 结论摘要

1. 配置“单一事实源”有实质进展但尚未真正建立：`configs/config.yaml` + `configs/config.prod.yaml` 与 `deploy/k8s/configmap.yaml` 已由 `make check-configmap` 在 CI 做逐叶比对（当前 110 个 key、3 个显式 K8s 覆盖），ConfigMap 注释也已从错误的“Deployment”改为“StatefulSet”；但 ConfigMap 仍是手工维护的独立副本，脚本只做静态 YAML 归一化比对（忽略占位符中的环境变量名、不经过 Go `configx.Resolver`/protojson/`conf.Validate`），环境覆盖文件仍重复默认值，运行时 Go 回退逻辑仍在。
2. `-conf <单文件>` 的静默 fail-open 已有离线缓解：新增 `scripts/check-single-config` 与 `make check-single-config`，要求关键安全/运行分区存在、`auth`/`rate_limit`/`idempotency` 启用且凭据使用占位符；但脚本不随二进制启动执行、不在 CI 中、不感知 `KRATOS_*` 覆盖，也不检查 `security.cors.enabled`、Cron 锁等；运行时 `configx.Sources` 仍只加载单文件，`conf.Validate` 仍对禁用项提前返回。
3. 两套环境变量机制（`${KEY:default}` 与 `KRATOS_*`）的优先级、类型推断、热更新语义仍不一致；`Resolver` 仍对解析出的值做多轮展开，空环境变量对带数值默认值的占位符仍会报类型错误。新增的 S3 配置消息只有定义：`configs/config*.yaml`、ConfigMap、`conf.Validate`、provider 均未接入，检查脚本的 Secret/占位符清单和 `envCompoundKeys` 也未覆盖 S3 字段，proto 注释却声称“启用时会校验”。
4. 秘密管理约定方向正确且检查有所收紧：`check-configmap` 会拒绝 `SECRET_PLACEHOLDER_KEYS` 中的字面量，`check-k8s` 会拒绝名称含 `SECRET`/`PASSWORD`/`TOKEN` 的环境变量直接写值；但 `.env` 仍被跟踪且未加入 `.gitignore`/`.dockerignore`，README 推荐的 `docker compose --env-file .env` 对当前 compose 硬编码 `environment` 仍无效，K8s 仍无 Secret 模板及 Redis/OAuth2/S3 凭据注入路径。
5. K8s 可用性基线明显增强：已加入 `PodDisruptionBudget`（`minAvailable: 1`）、按 hostname 的 preferred `podAntiAffinity`、`topologySpreadConstraints`（`ScheduleAnyway`）、显式 `terminationGracePeriodSeconds: 30` 与 readiness `timeoutSeconds: 5`；但反亲和/拓扑分散仍是软约束，镜像仍是 `:latest`/`IfNotPresent`，无 `preStop`/startupProbe，多副本下 Session、幂等、限流、内存缓存仍是进程内状态，Redis 仍是硬就绪依赖，生产 CORS 仍为 `*`。
6. CI 已增加部署清单检查：`make all` 漂移检查后依次执行 `make check-configmap`、`make check-k8s`、`kubectl kustomize deploy/k8s` 与 `docker compose config -q`；但仍不构建镜像、不做 K8s schema/策略校验、不运行 `check-single-config`、不校验依赖体积/漏洞；actions、buf、golangci-lint、Makefile `init` 版本仍浮动，新增 MinIO 依赖未受镜像构建缓存与体积门禁约束。

## 2. 现状与设计意图

### 2.1 配置加载与生效链路

当前启动链路可归纳为：

```text
flag -env / APP_ENV
  -> configx.NormalizeEnv
  -> configx.Sources(-conf): 单文件，或目录下 config.yaml + config.<env>.yaml
  -> configx.WithEnvPriority(sources, "KRATOS")
  -> Kratos config：逐个 Source.Load 并深度合并 map，最后调用 Resolver
  -> conf.Bootstrap Scan（protojson）
  -> conf.Validate
  -> Wire 构造 logger/data/auth/server...
  -> 仅 Watch("log.level") 做运行期热更新
```

设计意图（对应实现见 `cmd/kratos-wsx-layout/main.go:70-98,137-144`、`internal/pkg/configx/configx.go:70-103`、`internal/pkg/configx/resolver.go:121-140`、`internal/pkg/configx/env.go:253-311`）：

- 用目录模式提供“共享默认值 + 环境覆盖”，环境集合可扩展，额外配置源可接在本地文件之后。
- 占位符 `${KEY:default}` 用于在 YAML 中显式声明外部输入，并在缺失且无默认值时快速失败；敏感值不写入配置文本。
- `KRATOS_*` 作为统一逃生口，要求前缀下划线边界、支持 JSON 复杂值和多词字段，并在文件 watch 重载后保持最高优先级。
- 右侧依赖在启动阶段做基础合法性校验，运行期只对 `log.level` 做热更新；其余结构变化通过重启进程生效。
- `internal/pkg/configx` 对占位符转义、类型保留、循环/残留检测、环境变量排序和 ConfigMap/文件重载有较完整测试，这是当前配置设计最扎实的部分。
- 单文件模式的 fail-closed 由外部离线脚本 `scripts/check-single-config` 补充，而非由配置加载层或 `conf.Validate` 本身保证。

### 2.2 部署与交付现状

- **本地编排**：`docker-compose.yaml` 启动 PostgreSQL 16、Redis 7、Jaeger all-in-one 和应用；应用挂载只读 `./configs:/data/conf`，通过 `APP_ENV=dev` 选择 dev 覆盖；`environment` 仍为硬编码（`docker-compose.yaml:35-42`），未使用 `env_file`/变量插值。
- **镜像**：`Dockerfile` 两阶段构建，builder 为 `golang:1.27`，运行阶段为 `debian:stable-slim`，使用 UID 10001 非 root 用户，`/data/conf` 作为配置卷，`HEALTHCHECK` 使用 `/healthz`（`Dockerfile:1-35`）。`go.mod:20` 新增 `github.com/minio/minio-go/v7 v7.4.1`（含 `crc64nvme`、`md5-simd` 间接依赖，`go.mod:101-102`）；`internal/pkg/storage` 实现 `S3Store`，但当前 `cmd/` 与 `internal/server` 未导入该包，仅 `go build ./...`/测试会编译它。
- **K8s**：`deploy/k8s` 提供 `kustomization.yaml`、ConfigMap、ClusterIP Service、Headless Service、PDB 与 `replicas: 2` 的 StatefulSet。StatefulSet 使用 Pod ordinal 标签注入唯一 `SNOWFLAKE_NODE`（`deploy/k8s/statefulset.yaml:75-80`），通过 `kratos-layout-secrets` 读取数据库 DSN 与 JWT 密钥（`:57-70`），新增 preferred podAntiAffinity、hostname 拓扑分散、30s 终止宽限期（`:26-44`）；PDB 为 `minAvailable: 1`（`deploy/k8s/pdb.yaml:1-11`）并已加入 kustomization（`deploy/k8s/kustomization.yaml:1-7`）。ConfigMap 仍包含完整 `config.yaml` 与精简 `config.prod.yaml` 两份嵌入 YAML（`deploy/k8s/configmap.yaml:6-199`），其头部已声明仅 `log.level` 热更新且一致性由 `make check-configmap` 在 CI 校验（`:7-10`）。数据库、Redis、Jaeger 仍不在清单内。
- **CI**：`.github/workflows/go.yml` 在 push/PR 到 `main` 时执行 `make all` 后的工作区漂移检查、buf/go vet/OpenAPI/golangci-lint、构建、`make test`（race + 100% 过滤后覆盖率）、SQLite 集成测试及 testcontainers 测试；新增 `make check-configmap`（`:55-56`）、`make check-k8s` + `kubectl kustomize deploy/k8s`（`:58-61`）与 `docker compose config -q`（`:63-64`）。
- **离线检查脚本**：`scripts/check-configmap`（261 行）比对合并后的 `configs/config.yaml` + `config.prod.yaml` 与 ConfigMap 的逐叶值、安全值清单、敏感占位符与 `jobs.lock_ttl > jobs.timeout`；`scripts/check-k8s`（167 行）检查 kustomization 引用、单 StatefulSet、安全上下文、PDB、反亲和/拓扑分散、探针与 ConfigMap 双文件；`scripts/check-single-config`（139 行）静态检查单文件配置的关键分区与布尔开关。对应 Makefile 目标见 `Makefile:69-94`（`check-configmap`、`check-k8s`、`lint-deploy`、`check-single-config`），其中 `lint-deploy` 与 `check-single-config` 未接入 CI。
- **预留配置**：`internal/conf/conf.proto:43-44,324-350` 定义 `Bootstrap.s3` 与 `S3` 消息；`docs/configuration.md:206-213` 说明其当前仅保留定义、未提供默认值、未校验、未装配。`configs/config*.yaml`、`deploy/k8s/configmap.yaml`、`internal/conf/validate.go`、`cmd/kratos-wsx-layout/providers.go` 与检查脚本均无 S3 项。
- **模板入口**：仓库根目录跟踪一个 0 字节 `.env`，README 说明其用于本地环境变量导出，并给出 docker compose 读取示例（`README.md:291-310`）。

### 2.3 已有设计保障

- 配置目录模式下缺少 `config.yaml` 或对应环境覆盖文件会直接失败；占位符缺失无默认值、循环引用、非法类型提示转换均会失败（`internal/pkg/configx/configx.go:80-100`、`resolver.go:121-140,257-273`）。
- `conf.Validate` 覆盖了服务地址、鉴权必填项（含 OAuth2 timeout 为正与 client_id/client_secret 成对）、安全头/CORS token 合法性、CORS/可信代理、限流、幂等、客户端熔断、注册中心、缓存/锁与 Redis 依赖、MQ、任务和数据库驱动等启动约束（`internal/conf/validate.go:13-62,121-212`）；但 S3 无对应校验，JWT/客户端 secret 最小长度仍未校验。
- K8s 清单采用非 root、只读根文件系统、`capabilities.drop: ["ALL"]`、禁止提权和禁用 ServiceAccount token 自动挂载（`deploy/k8s/statefulset.yaml:19-25,108-112`），并已有 PDB、反亲和/拓扑分散、探针与资源请求/限制（`:26-44,85-107`、`pdb.yaml:1-11`）。
- 生成物由 `make all` 重建并在 CI 做 `git status --porcelain` 漂移检查（`Makefile:45-50`、`.github/workflows/go.yml:45-48`）。
- 部署清单已有离线门禁：`check-configmap` 当前通过（110 个 key、3 个 K8s 覆盖），`check-k8s` 当前通过，CI 还渲染 `kubectl kustomize deploy/k8s` 并校验 `docker compose config -q`（`.github/workflows/go.yml:55-64`）。

## 3. 问题清单

严重度定义：**高** = 可能导致鉴权失效、生产不可用、秘密泄露或部署不可用；**中** = 可能导致环境行为漂移、运维误操作、更新失效或局部故障；**低** = 可维护性、可复现性或文档/升级成本问题。

| ID | 严重度 | 状态 | 问题 |
|---|---|---|---|
| CFG-01 | 高 | 部分修复 | 单文件配置绕过共享默认值，缺省分区静默 fail-open |
| CFG-02 | 高 | 部分修复 | 默认值分散在 YAML、ConfigMap、运行时回退代码中 |
| CFG-03 | 高 | 部分修复 | K8s ConfigMap 手工复制 `configs/`，已加 CI 漂移校验但仍有静态局限 |
| CFG-04 | 中 | 未修复 | 两套环境变量覆盖机制语义不同，类型推断与热更新不一致 |
| CFG-05 | 中 | 部分修复 | Resolver 重展开、空环境变量与校验缺口造成启动/运行期陷阱 |
| CFG-06 | 高 | 部分修复 | `.env` 与 K8s Secret 管理链路不闭环，凭据交付不完整 |
| CFG-07 | 高 | 未修复 | 多副本 K8s 拓扑与进程内 Session/幂等/限流/缓存冲突 |
| CFG-08 | 中 | 未修复 | 环境覆盖文件重复默认值，配置测试只覆盖最小断言 |
| CFG-09 | 中 | 未修复 | S3 配置预留未接入，proto 注释、校验、占位符与 `KRATOS_*` 映射不一致 |
| CFG-10 | 中 | 未修复 | 部署检查脚本为静态近似，未覆盖真实配置加载与单文件运行期约束 |
| DEP-01 | 高 | 未修复 | K8s 清单缺少 Secret 与外部依赖交付路径，直接应用不可运行 |
| DEP-02 | 高 | 未修复 | 镜像构建不可复现、缓存差、版本信息丢失与健康检查偏弱 |
| DEP-03 | 中 | 未修复 | Compose 本地环境存在弱口令、数据不持久、停机超时与初始化缺口 |
| DEP-04 | 高 | 部分修复 | K8s 已加 PDB/反亲和/拓扑分散，但仍缺不可变镜像、preStop 与强制分散 |
| DEP-05 | 中 | 未修复 | 探针分工与 Snowflake ordinal 注入存在兼容性和可用性风险 |
| DEP-06 | 中 | 部分修复 | 配置/秘密变更缺少自动滚动，生效边界已补充说明 |
| DEP-07 | 中 | 部分修复 | CI 已加配置/清单检查，但镜像、Schema、单文件校验与工具链固定仍缺位 |
| DEP-08 | 中 | 未修复 | Go/生成器/构建工具版本分散，模板升级成本高 |
| IMG-01 | 中 | 未修复 | 新增 MinIO 依赖放大依赖图与构建成本，镜像构建缓存/体积无门禁 |
| K8S-01 | 中 | 未修复 | PDB/反亲和/拓扑分散仍为软约束，多副本滚动与探针/滚动触发未闭环 |
| K8S-02 | 中 | 未修复 | StatefulSet 环境变量注入契约与 ConfigMap 占位符/Secret 范围未校验 |
| CI-01 | 中 | 未修复 | CI 新增部署检查但未覆盖镜像构建、清单 Schema、单文件配置与依赖体积 |

### CFG-01 单文件配置绕过共享默认值，缺省分区静默 fail-open

- **状态**：部分修复。
- **证据**：`-conf` 指向单文件时只加载该文件，不合并 `config.yaml`（`internal/pkg/configx/configx.go:85-87`；README:323-324 亦说明）；新增 `scripts/check-single-config` 要求 `auth`、`security`、`rate_limit`、`idempotency`、`cron`、`jobs`、`server`、`data` 顶层分区存在（`:25-34,89-95`），要求 `auth.enabled`（默认 fail-closed，可用 `--allow-disabled-auth` 豁免）、`rate_limit.enabled`、`idempotency.enabled` 为真（`:97-106`），要求 `security.cors` 存在（`:107-108`）、服务地址/数据库驱动非空（`:110-113`）、敏感字段使用占位符（`:35-41,115-123`），并由 `Makefile:90-94` 提供手动目标。但该脚本不被 `cmd/kratos-wsx-layout/main.go`、CI 或 `configs_test.go` 调用；运行时 `conf.Validate` 仍在 `!GetEnabled()` 时提前返回（`internal/conf/validate.go:121-124,180-183,193-195,263-266,279-281`），CORS 只校验已存在配置的合法性（`:147-178`）；脚本也不检查 `security.cors.enabled`、`cron.enabled`、`jobs.leader_lock_enabled`、Snowflake 范围和 `KRATOS_*` 运行期覆盖（例如 `KRATOS_AUTH_ENABLED=false` 可绕过静态检查）。
- **影响**：用户未先执行检查脚本就直接以 `-conf <单文件>` 启动，或在启动时用 `KRATOS_*` 关闭鉴权/限流/幂等，仍会得到静默不安全状态；静态脚本通过也可能给运维“已 fail-closed”的假象。
- **建议**：把 fail-closed 约束前置到配置加载/`conf.Validate`（区分“显式关闭”与“未配置”，单文件模式要求关键分区完整或显式声明不完整）；CI 增加单文件样例与 `KRATOS_*` 覆盖测试；将 `check-single-config` 接入发布检查并在文档中说明其不是运行时保障，同时补齐 CORS/Cron/锁/Snowflake 校验。

### CFG-02 默认值分散在 YAML、ConfigMap、运行时回退代码中

- **状态**：部分修复。
- **证据**：默认值主体在 `configs/config.yaml:1-284`，环境差异在 `configs/config.dev.yaml`/`test`/`prod`，K8s 副本在 `deploy/k8s/configmap.yaml:6-199`；CI 现在由 `scripts/check-configmap:179-204` 比较合并后的 base+prod 与 ConfigMap 逐叶值（`ALLOWED_K8S_OVERRIDES` 仅 3 项，`:29-33`），并检查安全值与占位符（`:37-60,206-242`）。但 ConfigMap 仍是独立副本、允许的 3 个覆盖硬编码在脚本中；环境覆盖文件仍重复默认值（`configs/config.dev.yaml:3-13`、`config.test.yaml:2-9`、`config.prod.yaml:3-15`）。Go 代码仍保留零值/非法值回退：`metrics.path` 为空回落 `/metrics`（`internal/server/http.go:120-125`）、`pool.size=0` 回落 `4*GOMAXPROCS`（`internal/pkg/pool/pool.go:66-74`）、DNS 注册中心在 `New` 中回落 30s 而 `NewDNS` 常量默认 5s（`internal/pkg/registry/registry.go:21-22,57-61,171-175`）、日志非法 level/format 静默回落 info/text（`internal/pkg/logger/logger.go:130-150`）、JWT/session/idempotency TTL 非正值分别回落 1h/24h/10m（`internal/pkg/auth/jwt.go:48-51`、`internal/pkg/auth/session.go:32-35`、`internal/pkg/idempotency/idempotency.go:43-46`）、数据库时间秒数非正值回落驱动默认（`internal/data/data.go:62-77`）。
- **影响**：同一个配置项在 YAML 缺失、显式 0、被环境变量覆盖时可能得到不同结果；环境覆盖文件与运行时回退继续形成第三/第四事实源；新增字段时仍依赖人工同步 ConfigMap，检查脚本只能发现静态差异而不能发现语义错误。
- **建议**：定义唯一的默认值入口并让 `configs` 只表达“与默认值的差异”，或保留 YAML 为唯一事实源但禁止运行时静默回退（缺失/非法值即启动失败）；将采样、TTL、端口、路径、DNS 间隔等零值语义收敛到 `conf.Validate` 或统一默认函数；更新 `docs/configuration.md` 的默认值表由单一来源生成或校验。

### CFG-03 K8s ConfigMap 手工复制 `configs/`，已加 CI 漂移校验但仍有静态局限

- **状态**：部分修复。
- **证据**：`deploy/k8s/configmap.yaml:6-191` 仍是完整复制的 `config.yaml`，`:192-199` 是精简版 `config.prod.yaml`；文件头已修正为 StatefulSet 注入并声明由 `make check-configmap` 在 CI 校验（`:7-10`）。`deploy/k8s/kustomization.yaml:1-7` 新增 PDB；CI 已执行 `make check-configmap`（`.github/workflows/go.yml:55-56`）；`scripts/check-configmap` 深合并 `configs/config.yaml` + `config.prod.yaml` 与 ConfigMap 内两份 YAML（`:179-204`），仅允许 `tracing.endpoint`、`tracing.insecure`、`data.redis.addr` 三个覆盖（`:29-33`），并检查安全值（`:37-60`）、白名单列表（`:213-218`）、`jobs.lock_ttl > jobs.timeout`（`:220-230`）和敏感占位符（`:65-74,232-242`）；当前运行结果为 110 个 key、3 个覆盖通过。遗留局限：ConfigMap 仍需人工同步；`normalize_value` 把占位符解析为默认值进行比较（`:110-125`），不比较 `${JWT_SECRET:}` 与 `${OTHER:}` 的变量名差异；脚本不经过 Go `configx.Resolver`/protojson/`conf.Validate`，无法发现类型、未知字段或跨字段语义问题；只检查 base+prod 组合，不覆盖 dev/test；`docs/configuration.md:254-256` 仍只写人工同步、README:361-365 仍未列出 PDB/校验脚本。
- **影响**：字段值和默认值漂移已被 CI 拦截，但变量名、类型语义、跨字段约束和 StatefulSet 注入契约仍可能偏离；运维若只看文档旧说明仍会误判同步流程。
- **建议**：长期改为 Kustomize `configMapGenerator`/`patches` 或生成文件；至少增加一个 CI 测试从 ConfigMap 提取两份 YAML，经真实 `configx.Resolver` + `conf.Scan` + `conf.Validate` 加载，并比较占位符变量名；同步更新 README/configuration 中已加入的 PDB 与 `make check-configmap` 流程。

### CFG-04 两套环境变量覆盖机制语义不同，类型推断与热更新不一致

- **状态**：未修复。
- **证据**：占位符机制优先级是“同配置键 -> 进程环境变量 -> 默认值”，并且按默认值显式类型转换环境变量（`internal/pkg/configx/resolver.go:257-273,345-370`）；`KRATOS_*` 机制在 `cmd/kratos-wsx-layout/main.go:81` 被包装到每个 source，最终 KV 追加在文件之后，`EnvSource` 通过 JSON 注入，并按键名启发式把数字/布尔/JSON 自动转成原生类型（`internal/pkg/configx/env.go:114-159,173-196,214-251,253-311`）。`envCompoundKeys` 是静态表（`env.go:16-69`），新增下划线字段需同步；环境变量变化没有独立 watch，只有基础 source 重载时重新 `Load` 一次环境变量（`env.go:296-311`）。新增 S3 字段中的 `access_key`、`secret_key`、`session_token`、`path_style`、`part_size` 未列入该表（`conf.proto:334-347`），未来使用 `KRATOS_S3_ACCESS_KEY` 会被拆成错误路径。
- **影响**：同名的密钥或工具若同时设置 `JWT_SECRET` 与 `KRATOS_AUTH_SECRET`，最终结果由 `KRATOS_*` 覆盖，但文档/告警不易解释；运维误写 `KRATOS_JWT_SECRET` 不会生效；字符串字段若通过 `KRATOS_*` 注入纯数字（如某个 client_id/issuer），会被转成 int64 后交给 protojson 解析字符串字段而失败；环境变量变更需重启，配置中心的额外 source 却可能被隐含地认为可热更新。
- **建议**：明确“占位符用于字段级外部值、KRATOS 前缀用于紧急覆盖”的边界并在错误信息中提示；更理想的是只保留一套映射，或让 `KRATOS_*` 先转成字符串 JSON 再由 proto 类型解码，避免字段类型猜测；为 string 字段提供显式字符串 JSON（加引号）约定并补测试；新增配置字段时同步 `envCompoundKeys` 并加校验测试；把环境变量变更写入重启语义，不要暗示热更新。

### CFG-05 Resolver 重展开、空环境变量与校验缺口造成启动/运行期陷阱

- **状态**：部分修复。
- **证据**：
  - `Resolver` 最多迭代 10 轮，每轮都会重新解析所有字符串；环境变量或配置键返回的值在下一轮仍可能被当作 `${...}` 再次展开或报残留错误（`internal/pkg/configx/resolver.go:121-140,172-195,257-273`），只有 `$${...}` 转义状态会被保护。
  - `os.LookupEnv` 对“存在但为空”的环境变量视为命中（`resolver.go:263-267`）；若整段占位符带数值默认值，`convertWithHint("", "0")` 会调用 `ParseInt` 报错。例如 K8s 中 Pod 标签不存在时 `SNOWFLAKE_NODE` 可能被注入空串，而配置为 `${SNOWFLAKE_NODE:0}`（`deploy/k8s/configmap.yaml:169-171`、`deploy/k8s/statefulset.yaml:75-80`），进程会在启动时因“空串不是 int”退出，而不是回退到 0。
  - 采样语义容易误读：`log.sample_ratio <=0` 表示“不采样”，而 `tracing.sample_ratio <=0` 表示“全采样”（`internal/conf/conf.proto:56-59,132-133`、`configs/config.yaml:21-22,79-80`）；校验均只检查 `[0,1]`。
  - 校验缺口：`validateJobs` 不检查 `lock_ttl > timeout`（`validate.go:294-305`），该不变量目前只在 `scripts/check-configmap:220-230` 对 ConfigMap 生效；`validateData` 不检查 `database.source` 是否为空，也不检查 Snowflake node 范围（范围只在 `internal/pkg/idgen/snowflake.go` 构造时校验）；OAuth2 timeout 与 `client_id`/`client_secret` 成对已由 `validateAuth` 校验（`validate.go:143-150`），但 `auth.secret`/OAuth2 secret 最小长度与 endpoint scheme 仍未校验。
- **影响**：包含 `${` 的密码/DSN/自定义 header 值可能被二次解释或导致启动失败；空环境变量导致生产 Pod 启动报底层类型错误；采样配置按直觉设置可能得到与预期相反的链路/日志量；`jobs.lock_ttl` 小于 `timeout` 在运行时配置/single-file 中仍未被启动校验拦截；无效配置推迟到 Wire/运行期才暴露。
- **建议**：在 `resolveKey` 返回环境变量/默认值时把结果登记为已转义/已解析字面量，禁止下一轮再展开；对带默认值的数值/布尔占位符规定“空环境变量是否视作未设置”（建议视作未设置或给出字段级清晰错误）；统一 `sample_ratio` 的零值语义或在 proto 中拆成显式开关；将 Snowflake 范围、DB source 必填、`lock_ttl > timeout`、secret 最小长度/endpoint scheme、枚举值（log level/format、registry/cache/lock/mq kind）全部前移到 `conf.Validate` 并补充表驱动测试（OAuth2 timeout/凭据组合已补）。

### CFG-06 `.env` 与 K8s Secret 管理链路不闭环，凭据交付不完整

- **状态**：部分修复。
- **证据**：`.env` 仍被 git 跟踪且为 0 字节（`git ls-files .env`，`wc -c .env`），`.gitignore:1-38` 未忽略 `.env`，`.dockerignore:1-6` 未排除 `.env`；README:291-310 仍指导用户填写 `.env` 并用 `docker compose --env-file .env up`，但 `docker-compose.yaml:35-42` 的 app 使用硬编码 `environment`，未声明 `env_file`，也没有 `${VAR}` 插值，Compose 不会把 `.env` 的键自动注入容器；`Dockerfile:3` 的 `COPY . /src` 会把用户填写的 `.env` 送入构建上下文。检查侧已加强：`scripts/check-configmap:65-74,232-242` 拒绝 `configs/`/ConfigMap 中敏感字段字面量，`scripts/check-k8s:134-139` 拒绝名称含 `SECRET`/`PASSWORD`/`TOKEN` 的 env 直接写 `value`。交付侧仍不完整：`deploy/k8s/statefulset.yaml:57-70` 只从 `kratos-layout-secrets` 读取 `database-source` 与 `jwt-secret`，清单无 Secret 模板/示例，`kustomization.yaml` 不含 Secret；ConfigMap 的 Redis 用户名/密码仅来自 `${REDIS_USERNAME:}/${REDIS_PASSWORD:}`（`configmap.yaml:188-189`），StatefulSet 未注入对应 Secret；OAuth2 凭据（`configmap.yaml:84-86`）与远程日志 headers 也没有 Secret 化路径；`auth.secret` 只检查非空（`validate.go:128-130`）。
- **影响**：开发者按 README 填写 `.env` 后，极易把凭据提交到版本库；即使不提交，也会进入 Docker 构建上下文和构建缓存；`docker compose --env-file` 对应用容器实际无效，产生“配置已生效”的假象；K8s 直接 `kubectl apply -k deploy/k8s` 会因缺失 Secret 导致 Pod 无法创建容器，且 Redis/OAuth2 凭据只能明文写进 ConfigMap 或另改 StatefulSet；弱 JWT 密钥（如示例中的 `local-dev-secret`）可通过校验。
- **建议**：跟踪 `.env.example`（只含占位符与注释），在 `.gitignore` 忽略 `.env`/`.env.*`（保留 `.env.example`），在 `.dockerignore` 排除 `.env*`；compose 使用 `${VAR:-default}` 或 `env_file:` 并明确仅本地使用；K8s 提供 `secret.example.yaml`（不含真实值，或由 `secretGenerator` + 外部注入生成）及 Redis/OAuth2/S3 可选 `secretKeyRef` 模板，在部署文档中给出创建命令；对 JWT 密钥增加最小长度/熵建议或拒绝明显弱值；配置秘密轮转后的重启方式。

### CFG-07 多副本 K8s 拓扑与进程内 Session/幂等/限流/缓存冲突

- **状态**：未修复。
- **证据**：`SessionManager` 是进程内映射（`internal/pkg/auth/session.go:21-46` 明确注释“生产环境可替换为 Redis 等共享存储”）；`idempotency.Store` 同样是进程内实现（`internal/pkg/idempotency/idempotency.go:35-51`），`cmd/kratos-wsx-layout/providers.go:148-151` 仅保证 HTTP/gRPC 进程内共享单例；限流器与内存 cache 也按进程实例化；`configs/config.prod.yaml:27-31` 只把 `lock.kind` 设为 redis 并启用 Redis，未切换 `cache.kind`/会话/幂等存储；`deploy/k8s/statefulset.yaml:9` 固定 `replicas: 2`，Service 为普通 ClusterIP（`deploy/k8s/service.yaml:1-14`），HTTP 流量会被随机分发到两个 Pod；`configmap.yaml:143-150` 也保持 `cache.kind: memory` 与 `lock.kind: redis`，且 `scripts/check-configmap:50` 明确把 `cache.kind: memory` 列为必须保持的“安全值”。`readyz` 探针检查已启用的 Redis（`cmd/kratos-wsx-layout/providers.go:134-146`、`internal/server/http.go:130-131`），Redis 故障会让所有 Pod 同时 NotReady；生产基线仍保留 `security.cors.allowed_origins: ["*"]`（`configs/config.yaml:128-130`、`configmap.yaml:91-93`）。
- **影响**：Session Token 在 Pod A 创建后在 Pod B 校验失败，用户表现为间歇 401；带 `Idempotency-Key` 的写请求落到不同 Pod 时可能重复执行（仅同 Pod 去重）；限流阈值实际变成“每 Pod 一份”，多副本扩容绕过限流；Redis 仅因 Cron 分布式锁被启用，却成为整站就绪的单点，Redis 抖动导致 Service 无可用 Endpoint；生产 CORS 全开放不符合最小暴露原则。
- **建议**：在模板中明确“多副本模式”与“单副本模式”：多副本时必须将会话、幂等、限流、缓存迁移到共享存储（或关闭 Session/不承诺跨副本幂等并在文档标注），单副本则不必把这些组件标为已支持 HA；将 Redis 就绪拆分为可配置的依赖策略（例如 `readyz` 只强制 DB，Redis 探针作为降级观测/或明确无法提供跨副本锁时是否继续服务）；生产默认 `allowed_origins` 改为空或显式占位符，由部署注入；`check-configmap` 不应无条件把 `cache.kind: memory` 固定为安全值。

### CFG-08 环境覆盖文件重复默认值，配置测试只覆盖最小断言

- **状态**：未修复。
- **证据**：`configs/config.dev.yaml:3-13` 重复了共享配置的日志与 tracing 字段；`configs/config.test.yaml:2-9` 重复了 `log`/`tracing` 默认值；`configs/config.prod.yaml:3-15` 重复 `log` 与 `tracing` 字段；`internal/conf/configs_test.go:13-47` 只对三个环境做加载/校验和两个布尔断言（dev pprof、prod auth），未断言有效配置与共享默认值的一致性，也未覆盖单文件、`KRATOS_*` 优先级、环境变量空值或 ConfigMap。新增的 `scripts/check-configmap` 只覆盖 base+prod 与 ConfigMap，未覆盖 dev/test 覆盖文件及单文件脚本。
- **影响**：修改 `config.yaml` 的共享默认值后，环境覆盖文件的重复值会悄悄“钉死”旧行为，形成与 CFG-03 同源的漂移；测试无法发现覆盖文件中的拼写错误/过期字段，也无法防止 ConfigMap 的语义偏离（静态脚本只比 leaf 默认值）。
- **建议**：覆盖文件只保留真正的差异项；在测试中为每个环境生成“有效配置快照/关键字段表”，并对未知字段启用严格校验或显式白名单；增加针对目录/单文件、环境变量优先级、空值的表驱动测试；把基线和 prod 覆盖与 ConfigMap 的等价性纳入 Go 测试或 CI 检查。

### CFG-09 S3 配置预留未接入，proto 注释、校验、占位符与 `KRATOS_*` 映射不一致

- **状态**：未修复（新增）。
- **证据**：`internal/conf/conf.proto:43-44` 将 `S3 s3 = 18` 加入 `Bootstrap`，`:324-350` 定义 `enabled/endpoint/region/bucket/access_key/secret_key/session_token/secure/path_style/part_size/concurrency/max_retries`；注释 `:325-326` 写“当前模板尚未装配到服务，默认关闭。启用时会校验 endpoint、bucket 与凭据配置”，但 `internal/conf/validate.go:13-62` 没有 `validateS3`，当前启用 S3 不会在启动阶段校验任何字段。`configs/config.yaml`、`configs/config.prod.yaml` 与 `deploy/k8s/configmap.yaml` 均无 `s3` 段；`docs/configuration.md:206-213` 说明仅保留定义、未校验未装配、无需填写，与 proto 注释“启用时会校验”不一致。`scripts/check-configmap:65-74` 的 `SECRET_PLACEHOLDER_KEYS` 与 `scripts/check-single-config:35-41` 的 `SECRET_KEYS` 均不包含 `s3.access_key`/`s3.secret_key`/`s3.session_token`；`internal/pkg/configx/env.go:16-69` 的 `envCompoundKeys` 也缺少 `access_key`、`secret_key`、`session_token`、`path_style`、`part_size`。另一方面 `internal/pkg/storage/s3.go:24-60,93-` 已实现基于 MinIO SDK 的 `S3Store`，`go.mod:20` 已引入 `minio-go/v7 v7.4.1`，但当前 `cmd/` 与 `internal/server` 未导入 `internal/pkg/storage`，S3 配置与运行时服务之间没有装配路径。
- **影响**：未来维护者按 proto 注释以为“启用即校验”，实际会把空 endpoint/bucket、缺少凭据或负值配置带入运行期；运维若按其他敏感字段经验写 `s3.secret_key`，现有配置检查不会阻止字面量；使用 `KRATOS_S3_ACCESS_KEY` 等覆盖时会被错误拆分为嵌套路径；文档与注释对“是否校验”口径不一致，增加接入时遗漏项。
- **建议**：明确当前为“仅预留定义”状态，修正 `conf.proto:325-326` 注释，删去“启用时会校验”的承诺，或在接入前补齐 `validateS3`（endpoint/bucket/凭据组合、part_size/concurrency/max_retries 非负、合法 scheme/secure 一致性）并加入 `conf.Validate`；将 S3 凭据加入两个检查脚本的敏感占位符集合，将 S3 下划线字段加入 `envCompoundKeys`；决定是否在 `configs`/ConfigMap 提前放置 `s3.enabled: false` 默认段并提供占位符示例，并在接入 provider 时同步更新 `docs/configuration.md`、ConfigMap 默认值与测试。

### CFG-10 部署检查脚本为静态近似，未覆盖真实配置加载与单文件运行期约束

- **状态**：未修复（新增）。
- **证据**：`scripts/check-configmap` 只解析 YAML 并比较展平后的叶子默认值（`:99-129,179-204`），`normalize_value` 将 `${KEY:default}` 折叠为默认值（`:110-125`），因此变量名变化（如把 `JWT_SECRET` 改成 `OTHER_SECRET` 且默认同为空）和占位符类型差异不会被发现；它不执行 `configx.Resolver`、protojson `Scan` 或 `conf.Validate`，不校验未知字段/字段类型/跨字段语义；只比较 `configs/config.yaml` + `config.prod.yaml` 与 ConfigMap，不比较 dev/test 或 StatefulSet 注入的 env。`scripts/check-single-config` 仅检查顶层分区存在、三个布尔开关为真、`security.cors` 存在、三个字符串非空与五类敏感占位符（`:25-41,89-123`），不检查 `security.cors.enabled`、`cron.enabled`、`jobs.leader_lock_enabled`、Snowflake node 范围、未知字段或 `KRATOS_*` 覆盖，且只在 `Makefile:90-94` 手动目标中提供，未出现在 CI。`scripts/check-k8s` 只做结构断言（`:44-154`），不验证清单渲染后的 CEL/schema、不检查 `startupProbe`、镜像不可变性或 StatefulSet env 是否覆盖 ConfigMap 中所有占位符；两个脚本依赖 `python3` + `PyYAML`（`Makefile:70,75,91`），CI 未固定该依赖版本。
- **影响**：检查通过容易被误解为“生产配置已被 Go 侧加载/校验通过”，实际仍可能因字段类型、未知字段、跨字段约束、环境变量名或运行期 `KRATOS_*` 覆盖而启动失败或安全选项关闭；单文件配置风险被静态脚本部分掩盖，K8s 注入缺口也无门禁。
- **建议**：新增 Go 侧测试/命令，从 `configs/` 与 ConfigMap 提取配置后走真实 `configx.Sources`+`Resolver`+`conf.Scan`+`conf.Validate`（可按环境表驱动）；`check-configmap` 增加对原始占位符表达式（变量名与默认值）的比对；将 `check-single-config` 纳入 CI 或提供样例配置回归测试，并补齐 CORS/Cron/锁/Snowflake/KRATOS 覆盖检查；将 Python 依赖或检查逻辑迁移到 Go/固定镜像中，避免 runner 环境差异。

### DEP-01 K8s 清单缺少 Secret 与外部依赖交付路径，直接应用不可运行

- **状态**：未修复。
- **证据**：`deploy/k8s/kustomization.yaml:1-7` 现包含 `statefulset.yaml`、`service.yaml`、`configmap.yaml`、`pdb.yaml`，但仍无 Secret/外部依赖；`deploy/k8s/statefulset.yaml:57-70` 强依赖 `kratos-layout-secrets` 的 `database-source`、`jwt-secret`，`:62-65` 硬编码 `REDIS_ADDR=redis:6379` 与 `REDIS_ENABLED=true`，`:73-74` 硬编码 `TRACING_ENDPOINT=jaeger-collector:4317`；清单目录没有 PostgreSQL、Redis、Jaeger 工作负载或 Secret 示例；`docs/configuration.md:240-246` 仅以文字说明“部署前必须准备”，README:361-365 只说明 Secret 注入，没有给出创建步骤；`scripts/check-k8s` 不校验这些外部依赖/Secret 是否存在。
- **影响**：模板用户按 Kustomize 常规流程 `kubectl apply -k deploy/k8s` 时 Pod 因 Secret 缺失无法启动；即使补齐 Secret，若集群内没有名为 `redis`、`jaeger-collector` 的服务，readiness 会持续失败或 tracing 无导出目标；外部依赖地址以硬编码 env 与 ConfigMap 默认值双重维护，换命名空间/服务名需改 StatefulSet；Redis 启用与地址无法从 Secret/ConfigMap 参数化。
- **建议**：在 `deploy/k8s` 增加不包含真实值的 Secret 示例或用 Kustomize `secretGenerator` 配合部署时注入，并在部署说明中给出 `kubectl create secret` 示例；将外部依赖地址改为 StatefulSet 可替换的 ConfigMap/env 模板或 overlay，明确 Redis/Jaeger 为前置条件；让缺失关键 env/Secret 的失败信息在启动日志中明确指向配置项；将 `kustomize build` 与 schema 校验纳入 CI。

### DEP-02 镜像构建不可复现、缓存差、版本信息丢失与健康检查偏弱

- **状态**：未修复。
- **证据**：`Dockerfile:1` 使用浮动 `golang:1.27`，`:8` 使用浮动 `debian:stable-slim`，`:10-15` 运行期执行 `apt-get update` 安装未固定版本的 `wget`/`netbase`/`ca-certificates`；`:6` 硬编码 `GOPROXY=https://goproxy.cn`；`:3` 在下载依赖前 `COPY . /src`，任意文件变更都会使依赖层失效；`:17` 只复制二进制，但 `.dockerignore:1-6` 排除 `.git`，而 `Makefile:3` 的 `VERSION` 依赖 `git describe`，镜像内版本实际退化为 `dev`；`Dockerfile:32-33` 的 `HEALTHCHECK` 探测 `/healthz`（该端点始终返回 200，见 `internal/pkg/health/health.go:183-189`），不反映数据库/Redis 未就绪。新增 MinIO 依赖（`go.mod:20,101-102`）与 `internal/pkg/storage` 扩大了模块图，但 Dockerfile 仍未拆分依赖下载层。
- **影响**：同一提交在不同时间构建可能得到不同基础系统、不同包版本与不同二进制；镜像构建慢、缓存命中率低；镜像元数据的 `Version` 丢失使排障与发布追溯失效；Docker/Compose 的 health 状态在依赖故障时仍显示 healthy，误导自动化与本地开发。
- **建议**：基础镜像固定到具体 patch tag 或 digest；builder 先复制 `go.mod`/`go.sum` 并 `go mod download`，再复制源码；将 `GOPROXY`、`VERSION` 改为 `ARG` 并有默认值；运行阶段优先使用 distroless/static 或明确说明保留 Debian + wget 的理由；若保留 Docker `HEALTHCHECK`，使用 `/readyz` 或明确区分 liveness/readiness；在 CI 增加 `docker build`（可带 `--target` 或缓存）验证。

### DEP-03 Compose 本地环境存在弱口令、数据不持久、停机超时与初始化缺口

- **状态**：未修复。
- **证据**：`docker-compose.yaml:5,39` 提交固定 `POSTGRES_PASSWORD: postgres` 与含该口令的 DSN；`:7-8,16-17` 将 PostgreSQL/Redis 端口映射到宿主所有地址；`:2-24` 未给 PostgreSQL 配置 named volume；`:35-54` 未设置 `stop_grace_period`，而应用 `stopTimeout = 15s`（`cmd/kratos-wsx-layout/main.go:25`），Compose 默认 10s 后会发送 SIGKILL；`:53-54` 仅等 Jaeger `service_started`；`:47` 挂载配置但 Compose 不执行数据库 DDL，而模板明确无自动迁移（`docs/configuration.md:203-204`），首次打开业务接口会因缺表失败；`:37-42` 环境变量硬编码，未消费 `.env`。CI 新增 `docker compose config -q`（`.github/workflows/go.yml:63-64`）只校验 Compose 文件语法，不改变上述运行时缺口。
- **影响**：本地模板“一键启动”后 `/readyz` 可能通过（数据库可连）但业务 API 因缺表失败；停止容器时在途请求/长连接可能被 SIGKILL 截断；开发数据重启即丢；在共享网络的主机上弱口令数据库/Redis 暴露到 0.0.0.0；硬编码凭据给生产复制提供坏范例。
- **建议**：为本地数据卷添加 named volume；提供可选的初始化 SQL 示例或明确说明手工执行 DDL 的步骤；绑定端口到 `127.0.0.1`；PostgreSQL 口令改为 `${POSTGRES_PASSWORD:-postgres}` 或仅本地默认并添加注释；增加 `stop_grace_period: 20s`、Jaeger healthcheck、应用 readiness 健康检查；compose 使用 `env_file` 或变量插值，真正接通 `.env.example`。

### DEP-04 K8s 已加 PDB/反亲和/拓扑分散，但仍缺不可变镜像、preStop 与强制分散

- **状态**：部分修复。
- **证据**：`deploy/k8s/statefulset.yaml:26-44` 新增 preferred `podAntiAffinity`（weight 100，topologyKey `kubernetes.io/hostname`，`ScheduleAnyway` 语义）与 `topologySpreadConstraints`（maxSkew 1、hostname、`ScheduleAnyway`），并显式设置 `terminationGracePeriodSeconds: 30`；`deploy/k8s/pdb.yaml:1-11` 新增 `minAvailable: 1` 并已加入 `kustomization.yaml:7`；`scripts/check-k8s:83-117` 校验 PDB 选择器/值以及“反亲和或拓扑分散至少存在一个”，`:140-141` 要求 liveness/readiness。仍存在：`statefulset.yaml:47-48` 使用 `image: kratos-layout:latest` + `imagePullPolicy: IfNotPresent`；无 `preStop`、无 NetworkPolicy、无 zone/region 拓扑域；反亲和与拓扑分散都是软约束（单节点/资源不足时仍可同节点部署），`check-k8s:98-117` 也不要求 `requiredDuringScheduling` 或同时配置；PDB 注释自己指出 StatefulSet 滚动更新不受 PDB 限制（`pdb.yaml:6-7`），StatefulSet 默认 RollingUpdate 无 `maxUnavailable`/partition 配套，且 `podManagementPolicy: Parallel` 让初始/扩缩容并发启动；Pod 模板无 ConfigMap/Secret checksum 注解触发滚动；无 HPA/NetworkPolicy。
- **影响**：节点故障或维护时两个副本仍可能同节点、同时丢失；`ScheduleAnyway` 在资源紧张时无法保证分散；`:latest` + `IfNotPresent` 在节点已有旧镜像时不会拉新版本，滚动更新结果不确定；缺少 preStop 时 SIGTERM 与 Endpoint 摘除存在竞态，可能给已下线 Pod 发送请求；StatefulSet 滚动更新期间容量下降且 PDB 不约束。
- **建议**：生产环境使用不可变 tag 或 digest 并考虑 `imagePullPolicy: Always`/固定 digest；为多副本场景提供 required anti-affinity 或更强的 topology spread（含 zone 拓扑），并评估 `minAvailable` 与滚动策略；增加 preStop sleep 或应用侧先摘除就绪；补充 ConfigMap/Secret 变更触发的 Pod 模板 hash；评估 HPA 上限（Snowflake 1024 与外部依赖）及 NetworkPolicy；`check-k8s` 增加对不可变镜像引用、preStop、startupProbe 与 required 分散策略的检查。

### DEP-05 探针分工与 Snowflake ordinal 注入存在兼容性和可用性风险

- **状态**：未修复。
- **证据**：`deploy/k8s/statefulset.yaml:85-100` 只有 liveness/readiness，没有 startupProbe；liveness 使用 `/healthz`，实现恒返回 200（`internal/pkg/health/health.go:183-189`）；readiness `/readyz` 探测 DB 与已启用的 Redis（`cmd/kratos-wsx-layout/providers.go:134-146`），Redis 故障使所有副本 NotReady；readiness `timeoutSeconds: 5`（`statefulset.yaml:98-100`）已覆盖 `health.Checker` 2s 探针超时并写入文档（`docs/configuration.md:261-262`）。`:75-80` 通过 Downward API 读取 `metadata.labels['apps.kubernetes.io/pod-index']`，依赖 K8s 1.28+ 标签且最多 1024 副本；若标签缺失，env 值为空字符串，结合 CFG-05 的 `${SNOWFLAKE_NODE:0}` 解析会在启动时报 int 转换错误，而不是给出“pod-index 标签缺失”的明确错误。`internal/data/data.go:177-187` 启动时数据库/Redis Ping 仍只有 2s 且失败仅告警，随后服务仍会监听端口；K8s 依赖 readiness 拒绝流量，Compose/Docker 则使用 `/healthz` 会显示 healthy。`scripts/check-k8s:140-141` 只要求 liveness/readiness，不要求 startupProbe。
- **影响**：旧集群或自定义工作负载使用该清单时启动失败原因隐晦；没有 startupProbe 时，若未来初始化逻辑变重或镜像拉取/启动较慢，liveness/readiness 可能提前失败并触发重启；readiness 与 Redis 强耦合导致 Redis 维护引发全量摘流；liveness 恒 200 使卡死/依赖不可用的自动恢复能力有限；Docker/Compose 健康状态与 K8s 语义不一致。
- **建议**：为 StatefulSet 添加 `startupProbe`（或明确说明启动快速、无需）并显式设置失败阈值/周期；决定 Redis 是否为硬依赖：仅 Cron 锁使用时应考虑降级策略或独立就绪检查；对 `SNOWFLAKE_NODE` 在注入处做显式校验/错误提示，或在 K8s 版本不满足时使用 initContainer/启动脚本生成 node；补充副本上限与跨集群共享数据库的 Snowflake 冲突约束；统一 Docker/Compose 与 K8s 的健康检查端点语义。

### DEP-06 配置/秘密变更缺少自动滚动，生效边界已补充说明

- **状态**：部分修复。
- **证据**：`cmd/kratos-wsx-layout/main.go:137-144` 仅对 `log.level` 注册了 `config.Watch`；其他配置项在启动时通过 Wire 注入，运行期不会重新读取；`deploy/k8s/configmap.yaml:7-10` 新增注释“修改后需重启/滚动 StatefulSet（仅 log.level 支持运行期热更新）”，`docs/configuration.md:254-256` 也说明 ConfigMap 更新通过 Pod 滚动重启生效；但 `deploy/k8s/statefulset.yaml:14-18` 的 Pod 模板仍没有 ConfigMap/Secret 的 checksum annotation 或其他 reloader 机制，`configmap.yaml` 更新后不会自动滚动 StatefulSet；Secret 同样需要通过重启 Pod 才能被 `secretKeyRef` 重新读取；`scripts/check-configmap` 只校验内容一致性，不涉及滚动。
- **影响**：运维更新 ConfigMap 后，Kubelet 会异步更新挂载文件，但除 `log.level` 外的变更不会生效，且 Pod 不会自动重建；若 `log.level` 变化被 Kratos file watcher 捕获，其他配置与 Pod 内运行状态出现“部分热更新、部分旧值”的不一致；Secret 轮转若未重启 Pod，旧凭据继续使用；生效边界虽已文档化，但缺少操作自动化，仍容易误以为配置已生效。
- **建议**：在 StatefulSet Pod 模板中加入 ConfigMap/Secret 的 `checksum/config` 注解（或用 Flux/Argo/Reloader 在变更时触发滚动），并在发布流程中明确“修改 ConfigMap/Secret 必须滚动”；继续在部署文档与 ConfigMap 注释中列出生效边界；考虑将可变运行配置与启动期配置分离。

### DEP-07 CI 已加配置/清单检查，但镜像、Schema、单文件校验与工具链固定仍缺位

- **状态**：部分修复。
- **证据**：`.github/workflows/go.yml:17-20` 从 `go.mod` 读取 `go 1.27.0`；`:40-43` `buf-setup-action@v1` 未固定 buf 版本；`:69-72` `golangci-lint-action@v7` 使用 `version: latest`；actions 使用 tag（`@v4`/`@v5`）而非 commit SHA；`:45-48` 先执行 `make all`（包含 `go run ...@v...` 下载外部生成器）再做漂移检查；新增 `make check-configmap`（`:55-56`）、`make check-k8s` + `kubectl kustomize deploy/k8s`（`:58-61`）、`docker compose config -q`（`:63-64`）；仍只有 `go build -v ./...`（`:74-75`），没有 `docker build`、K8s schema/策略校验（kubeconform/kubectl dry-run 等）、`check-single-config` 或依赖体积/漏洞检查；`:80-84` 的 containers 测试在本地无 Docker 时自动跳过（项目约定），CI 没有显式断言测试确实执行；`Makefile:8-11` 的 `make init` 使用 `@latest` 安装工具，而 `Makefile:39-43`、`buf.gen.yaml:5-14` 又使用各自版本。`scripts/check-configmap`/`check-k8s` 依赖 Python + PyYAML，CI 未固定其版本。
- **影响**：CI 通过但 `Dockerfile` 仍可能不可构建或健康检查语义错误；K8s 清单可能通过结构检查但缺少集群级 schema/策略约束；单文件配置脚本未进入 CI，回归无保护；`golangci-lint latest` 升级可能突然引入新规则导致无关 PR 失败或与本地结果不一致；生成检查依赖网络与外部工具版本，构建可复现性差；如果 Docker 不可用或测试因标签/环境跳过，容器集成测试可能“绿色空白”；供应链上未固定 action/tool 版本增加被替换风险；MinIO 依赖新增后无体积/漏洞门禁。
- **建议**：固定 action 到 commit SHA，固定 golangci-lint/buf/生成器/检查脚本依赖版本并在本地与 CI 共用；在 CI 增加 `docker build`（至少构建验证）、K8s schema 校验与策略检查（非 root/只读根文件系统/不可变镜像）、`check-single-config` 样例回归与依赖清单/体积检查；对容器集成测试输出并断言未跳过（或区分 required/optional job）；将工具版本集中到 `Makefile`/tool 声明或 `go.mod` tool 指令。

### DEP-08 Go/生成器/构建工具版本分散，模板升级成本高

- **状态**：未修复。
- **证据**：`go.mod:3` 声明 `go 1.27.0`，`Dockerfile:1` 使用 `golang:1.27`（非精确 patch），CI 通过 `go-version-file` 跟随 `go.mod`；`Makefile:8-11` 混合 `@latest` 安装 wire/buf/mockgen，但 `go.mod`（`go.uber.org/mock v0.6.0`）已有 mockgen 工具版本；`buf.gen.yaml:5-14` 与 `buf.gen.config.yaml:5` 又在插件命令中内嵌 protoc-gen-go v1.36.11、protoc-gen-go-grpc v1.6.2、protoc-gen-go-http 与 gnostic 的版本，而 `go.mod` 的 protobuf/grpc 版本另行列示；`Makefile:3` 版本来自 `git describe`，Docker 构建因 `.dockerignore:1-6` 排除 `.git` 只能得到 `dev`（见 DEP-02）；新增 MinIO 依赖版本只在 `go.mod`/`go.sum` 维护，升级仍需人工联动检查生成与镜像构建。
- **影响**：本地生成、CI 生成与容器构建可能使用不同工具版本；升级 Go 或 protobuf 时需要人工同步 Dockerfile、go.mod、buf.gen、Makefile、CI 多处；`make init` 安装的 `@latest` 可能与项目实际使用版本不一致，开发者得到不同生成结果；新项目基于模板克隆后，基础镜像/Go 版本的升级成本被放大。
- **建议**：以 `go.mod` 的 `toolchain`/`tool` 和锁定版本作为生成工具事实源，`make init` 不再安装 `@latest` 或改为 `go install` 固定版本；Docker builder 使用与 `go.mod` 一致的精确 Go tag/digest；在 Makefile 或 CI 中集中声明并检查版本；提供模板升级检查清单（Go、buf、生成器、基础镜像、ConfigMap/清单同步、依赖升级）。

### IMG-01 新增 MinIO 依赖放大依赖图与构建成本，镜像构建缓存/体积无门禁

- **状态**：未修复（新增）。
- **证据**：`go.mod:20` 新增直接依赖 `github.com/minio/minio-go/v7 v7.4.1`，并引入 `github.com/minio/crc64nvme v1.1.1`、`github.com/minio/md5-simd v1.1.2` 等间接依赖（`go.mod:101-102`）；`internal/pkg/storage/s3.go:24-60` 基于 MinIO SDK 实现 `S3Store`，但当前 `cmd/` 与 `internal/server` 未导入 `internal/pkg/storage`，服务二进制尚未接入 S3，而 `go build ./...`/测试与 `go mod download` 仍会编译/下载整棵依赖；`Dockerfile:3` 在下载依赖前 `COPY . /src`，`:6` 硬编码 `GOPROXY`，`:8-15` 运行阶段使用浮动 `debian:stable-slim` 并安装 `wget`/`netbase`/`ca-certificates`，镜像体积与可复现性无 CI 度量。CI 只有 `go build -v ./...`（`.github/workflows/go.yml:74-75`），无 `docker build`、镜像大小/SBOM/依赖漏洞检查。
- **影响**：新增依赖使本地与 CI 的模块下载、编译面变大，并会在未来接入 S3 后增加镜像体积；当前 Dockerfile 无法利用依赖层缓存，任意文件变更（包括文档/配置/脚本）都会使 builder 重新执行依赖获取与构建；浮动基础镜像与未固定 apt 包使镜像不可复现；CI 对镜像体积和依赖风险无感知，模板克隆后容易累积依赖与镜像膨胀。
- **建议**：Dockerfile 拆分 `go.mod`/`go.sum` 复制与 `go mod download` 层，使用固定 digest 的基础镜像和静态/distroless 运行阶段，清理不必要的 `wget`/`netbase`；CI 增加 `docker build` 验证、镜像大小预算、依赖漏洞/SBOM 检查；若 S3 尚未接线，考虑在文档与模块边界上明确按需引入/后续接入计划，接入时再评估构建标签或独立包裁剪；固定 `GOPROXY` 为 build arg。

### K8S-01 PDB/反亲和/拓扑分散仍为软约束，多副本滚动与探针/滚动触发未闭环

- **状态**：未修复（新增）。
- **证据**：`deploy/k8s/statefulset.yaml:26-44` 使用 `preferredDuringSchedulingIgnoredDuringExecution` 与 `whenUnsatisfiable: ScheduleAnyway`，单节点或资源不足时仍允许两个副本同节点；`pdb.yaml:6-8` 仅约束节点 drain 等主动驱逐（且注释承认 StatefulSet 滚动更新不受 PDB 限制）；`statefulset.yaml:9-10` 为 `replicas: 2` 与 `podManagementPolicy: Parallel`，默认 RollingUpdate 无 `maxUnavailable`/分区策略；`:47-48` 镜像仍为 `kratos-layout:latest` + `IfNotPresent`；`:85-100` 无 startupProbe，liveness 依赖恒 200 的 `/healthz`；`:14-18` Pod 模板无 ConfigMap/Secret 校验和注解，`configmap.yaml`/Secret 更新不会触发滚动；`scripts/check-k8s:98-117` 只要求 anti-affinity 或 topology spread 二者之一且不区分 preferred/required；`:152-154` 只检查存在两个 Service，不检查 NetworkPolicy 或 zone 拓扑。
- **影响**：模板表面具备高可用配置，但节点/资源受限时仍可能单点部署；节点维护/滚动更新期间可能同时丢失全部可用副本；旧镜像因 `IfNotPresent` 不更新；缺少 startupProbe/preStop 时启动慢或摘流竞态会误伤流量；配置/Secret 变更不自动滚动（见 DEP-06）；结构检查通过不能证明生产高可用。
- **建议**：为生产多副本提供 required 反亲和或带 zone 的强制拓扑分散，明确单副本/多副本两种清单；选择不可变镜像 digest；为 StatefulSet 评估 `RollingUpdate`/`partition` 与 PDB 的配合，增加 preStop、startupProbe、ConfigMap/Secret checksum 注解；补充 NetworkPolicy 与副本上限说明；扩展 `check-k8s` 对 required 分散、startupProbe、preStop、不可变镜像与 PDB 覆盖范围的断言。

### K8S-02 StatefulSet 环境变量注入契约与 ConfigMap 占位符/Secret 范围未校验

- **状态**：未修复（新增）。
- **证据**：`deploy/k8s/configmap.yaml` 中存在多个环境变量占位符：`LOG_REMOTE_ENDPOINT`（`:32`）、`JWT_SECRET`（`:66`）、`OAUTH2_INTROSPECTION_ENDPOINT`/`OAUTH2_CLIENT_ID`/`OAUTH2_CLIENT_SECRET`（`:84-86`）、`SNOWFLAKE_NODE`（`:171`）、`DATABASE_SOURCE`（`:176`）、`REDIS_ENABLED`/`REDIS_ADDR`/`REDIS_USERNAME`/`REDIS_PASSWORD`（`:183-189`）；`deploy/k8s/statefulset.yaml:54-80` 只注入 `APP_ENV`、`DATABASE_SOURCE`（secretKeyRef）、`REDIS_ADDR`、`REDIS_ENABLED`、`JWT_SECRET`（secretKeyRef）、`TRACING_ENDPOINT`、`SNOWFLAKE_NODE`，未注入 `REDIS_USERNAME`/`REDIS_PASSWORD`/`OAUTH2_*`/`LOG_REMOTE_ENDPOINT` 的 env/Secret；`scripts/check-configmap:65-74` 只检查占位符存在，不检查 StatefulSet 是否提供对应变量/Secret；`scripts/check-k8s:134-139` 只检查名称含敏感词的环境变量没有字面量值，不检查 `secretKeyRef` 引用完整性或 ConfigMap 占位符与 env 的对应关系；`deploy/k8s` 仍无 Secret 模板（见 CFG-06/DEP-01）。
- **影响**：运维启用 OAuth2 或为 Redis 设置 ACL 凭据时，修改 ConfigMap 后没有对应的 Secret 注入路径，只能明文写入 ConfigMap 或手工改 StatefulSet；占位符默认值可能静默为空导致运行期认证失败或未按预期启用；检查脚本的“占位符安全”通过会掩盖缺失注入契约；Secret 轮转/缺失 key 缺少自动化校验。
- **建议**：建立 ConfigMap 占位符到 StatefulSet env/Secret 的契约表并让 `check-configmap`/`check-k8s` 交叉校验（列出每个占位符的期望来源或显式默认值）；为 Redis/OAuth2/远程日志提供可选 `secretKeyRef` 模板或 Kustomize overlay；校验 Secret key 引用在渲染清单中的完整性；在部署文档中明确哪些占位符是可选、哪些是必填以及缺失时的启动行为。

### CI-01 CI 新增部署检查但未覆盖镜像构建、清单 Schema、单文件配置与依赖体积

- **状态**：未修复（新增）。
- **证据**：`.github/workflows/go.yml:55-64` 已执行 `make check-configmap`、`make check-k8s`、`kubectl kustomize deploy/k8s >/dev/null` 与 `docker compose config -q`；但仍无 `docker build`、无 kubeconform/kubectl dry-run/OPA 等 K8s schema/策略校验、无 `make check-single-config` 样例、无依赖漏洞/SBOM/体积检查（`:74-84` 只有 `go build`、测试与集成测试）；`:40-43` buf 版本未固定、`:69-72` golangci-lint 使用 `latest`、actions 使用浮动 tag；`:80-84` 容器集成测试在无 Docker 时可能跳过但 CI 未断言用例数或标签覆盖率；`scripts/check-configmap`/`check-k8s` 依赖 runner 自带的 Python/PyYAML，未固定版本；`make lint-deploy`（`Makefile:79-88`）只在本地可用，CI 重复调用其中两个子目标但未覆盖渲染失败之外的检查。
- **影响**：CI 仍可能在 `Dockerfile` 不可构建、镜像健康检查错误、K8s 清单不符合集群 schema、单文件配置回归或依赖体积骤增时保持绿色；工具链漂移使 CI 结果不可复现；容器测试跳过可能造成覆盖假象；MinIO 等新依赖的影响无法被门禁量化。
- **建议**：在 CI 增加 `docker build`（可缓存）、镜像体积/漏洞/SBOM 检查、`kubeconform` 或 `kubectl apply --dry-run=server/client` 与策略检查、单文件/ConfigMap 真实 Go 加载测试；显式断言容器测试运行数量或拆分 required job；固定 action SHA 与工具/脚本依赖版本；将 `make lint-deploy` 与 `make check-single-config` 的样例检查纳入统一入口，避免本地与 CI 漂移。

## 4. 权衡

- **快速失败 vs 配置最小化**：当前 `conf.Validate` 在少数必填项上快速失败，但为了支持“单文件最小配置”和零值即关闭的惯例，保留了大量静默默认；新增静态检查脚本缓解了单文件风险，但没有改变运行时语义。更安全的方向是默认值集中化并让缺失/关闭可区分，代价是单文件配置需要更多样板或明确选项。
- **配置复用 vs K8s 独立可读**：把 ConfigMap 直接写成完整可读的 YAML 便于集群内查看，但必然产生漂移；现在 CI 已有逐叶比对，降低了漂移概率，但静态脚本与独立副本仍带来占位符变量名/语义校验局限。建议接受少量生成复杂度（Kustomize `configMapGenerator` 或 Go 测试走真实加载），换取单一事实源。
- **秘密不入库 vs 模板可用性**：不在仓库提供 Secret 清单和真实值是正确的安全边界，但可用性需要 `.env.example`、`secret.example.yaml`、创建命令与占位符文档来补偿；检查脚本只能防止字面量，不能替代 Secret 交付模板。不建议为了“一键部署”提交任何默认凭据。
- **StatefulSet 稳定标识 vs 运行复杂度**：用 StatefulSet 的 ordinal 解决 Snowflake node 唯一性是简单有效的模板方案；新增 PDB/反亲和/拓扑分散与终止宽限期提高了可用性，但软约束、滚动更新不受 PDB 限制、无 startupProbe/preStop 与 K8s 版本依赖仍需明确边界。长期可考虑引入独立的节点分配/集中 ID 服务，但这超出模板定位。
- **多副本连接共享 Redis vs 依赖面**：生产通过 Redis 解决 Cron 锁是必要的；若进一步用 Redis 承载 Session/幂等/限流/缓存，会提升多副本一致性但扩大 Redis 单点影响面；若保持单副本则简化依赖，却失去高可用。模板应明确选择并让两种模式都有清晰配置；当前把 `cache.kind: memory` 写进安全断言并不等于解决了多副本一致性问题。
- **Docker 可调试性 vs 最小攻击面**：Debian slim + wget 支持健康检查与 shell 排障，但增加包数量和浮动更新面；distroless/static 更小更安全，但需要放弃 Dockerfile HEALTHCHECK 或额外二进制；MinIO 依赖进一步放大了镜像/构建体积治理的必要性。
- **中国镜像代理 vs 全局可复现**：`GOPROXY=https://goproxy.cn` 改善国内构建速度，但硬编码会破坏其他环境/离线构建；改为 build arg 并保留上游默认是低成本的折中。
- **严格 CI 门禁 vs 维护成本**：100% 过滤覆盖率、竞态与生成物漂移能防止模板退化，但会让小的配置/部署改动也需要补测试并依赖固定工具链；新增的 ConfigMap/K8s/Compose 检查是正确方向，应继续补齐镜像构建、Schema、单文件配置与依赖治理，而不是只对 Go 代码严格、对部署产物宽松。
- **自动加载 `.env` vs 显式环境变量**：应用不自动读取 `.env` 是更安全的选择，保留它作为可导出模板即可；需要补齐忽略规则和 Compose 的真实接线，而不是在进程内引入隐式 dotenv 加载。
- **预留 S3 定义 vs 及时接入**：提前定义 `conf.proto` 的 S3 消息有助于统一字段，但“仅定义未校验未装配”的中间态容易与注释/文档/检查脚本产生口径漂移；应明确状态并避免在注释中承诺未实现行为。

## 5. 非目标

- 不修改任何代码、配置、部署清单、CI、README、CHANGELOG 或其他文档；不修改 `docs/design-review.md`；不执行 git commit。
- 不重新定义 `docs/configuration.md` 已记录的字段逐项默认值表、加载 API 细节和中间件顺序，也不重新设计 `internal/conf` 的领域配置模型。
- 不设计数据库 schema/迁移、PostgreSQL/Redis/Jaeger 的高可用供给、Ingress/Service Mesh/TLS 终止、多集群服务发现与跨集群 Snowflake 协调。
- 不设计 Secret Manager、Vault、Sealed Secrets、External Secrets Operator 的具体接入方案，仅指出当前模板的交付缺口。
- 不设计 S3/MinIO 的完整服务装配方案，仅审查当前“预留配置定义”与文档/校验/检查脚本的一致性。
- 不涉及镜像仓库、签名、SBOM、漏洞扫描、发布流水线与制品晋级策略；不覆盖应用业务逻辑、性能容量规划与可观测性后端。

## 6. 相关文件

- `internal/pkg/configx/configx.go`
- `internal/pkg/configx/resolver.go`
- `internal/pkg/configx/env.go`
- `internal/conf/conf.proto`
- `internal/conf/validate.go`
- `internal/conf/database.go`
- `internal/conf/configs_test.go`
- `cmd/kratos-wsx-layout/main.go`
- `cmd/kratos-wsx-layout/providers.go`
- `internal/data/data.go`
- `internal/pkg/health/health.go`
- `internal/pkg/auth/session.go`
- `internal/pkg/auth/jwt.go`
- `internal/pkg/idempotency/idempotency.go`
- `internal/pkg/registry/registry.go`
- `internal/pkg/pool/pool.go`
- `internal/pkg/logger/logger.go`
- `internal/pkg/idgen/snowflake.go`
- `internal/pkg/storage/s3.go`
- `internal/server/http.go`
- `configs/config.yaml`
- `configs/config.dev.yaml`
- `configs/config.test.yaml`
- `configs/config.prod.yaml`
- `Dockerfile`
- `.dockerignore`
- `docker-compose.yaml`
- `deploy/k8s/kustomization.yaml`
- `deploy/k8s/statefulset.yaml`
- `deploy/k8s/service.yaml`
- `deploy/k8s/configmap.yaml`
- `deploy/k8s/pdb.yaml`
- `scripts/check-configmap`
- `scripts/check-k8s`
- `scripts/check-single-config`
- `.github/workflows/go.yml`
- `Makefile`
- `buf.gen.yaml`
- `buf.gen.config.yaml`
- `go.mod`
- `.env`
- `.gitignore`
- `docs/configuration.md`
- `docs/packages/configx.md`

## 7. 典型故障路径（复核用）

以下路径用于把清单中的设计问题落到可复现的操作场景，便于后续修复时编写回归测试。

### 7.1 单文件配置漏段导致鉴权关闭

1. 用户把服务地址和数据库配置写成一个 `prod-single.yaml`，只通过 `-conf ./prod-single.yaml -env prod` 启动。
2. `configx.Sources` 检测到路径不是目录，只返回该单文件 source（`configx.go:85-87`），不会读取 `configs/config.yaml`。
3. 文件中未写 `auth`，proto 零值使 `auth.enabled=false`；`conf.Validate` 在 `validateAuth` 首行因 `!GetEnabled()` 返回（`validate.go:121-124`），进程正常启动且业务接口无需 Bearer Token；即使用户手动执行 `scripts/check-single-config`，也需先记得运行，且 `KRATOS_AUTH_ENABLED=false` 等运行期覆盖不在脚本视野内。
4. 修复验收：单文件缺少关键安全分区时应报错或给出明确“已禁用鉴权”的启动失败/警告；脚本进入 CI/发布流程并覆盖运行期覆盖语义；对应测试覆盖单文件模式。

### 7.2 K8s Pod 序号标签缺失导致启动失败

1. 集群不支持 `apps.kubernetes.io/pod-index` 标签，或工作负载被改成非 StatefulSet 形态，Downward API 注入的 `SNOWFLAKE_NODE` 为空字符串。
2. `Resolver` 对 `${SNOWFLAKE_NODE:0}` 调用 `os.LookupEnv("SNOWFLAKE_NODE")` 得到 `("", true)`（`resolver.go:263-267`）。
3. 因为默认值 `"0"` 被推断为 int64，`convertWithHint("", "0")` 执行 `ParseInt("", 10, 64)` 返回错误，进程在 `main.go:88-89` panic；日志只显示占位符值不是 int，缺少“Pod ordinal 标签不可用”的上下文。
4. 修复验收：空值按未设置处理或由部署模板显式生成并校验 node；错误信息包含 `data.snowflake.node` 与 Pod ordinal 来源。

### 7.3 含 `${` 的密钥或密码被二次解析

1. 对象存储密码、数据库 DSN 或远程日志 header 的值中包含字面量 `${...}`（例如某些生成的随机凭据）。
2. 第一轮解析把对应环境变量写入配置 map；第二轮 `resolveMap` 再次遍历该字符串（`resolver.go:125-140,172-185`），把它当作新的占位符解析，可能得到另一个配置键的值、报 `unresolved placeholder`，或在 10 轮后报不收敛。
3. 修复验收：环境变量与已解析值不再参与后续轮次展开；保留 `$${...}` 显式转义能力，但不需要用户预先把每个外部凭据转义。

### 7.4 多副本下 Session/幂等失效与 Redis 故障放大

1. StatefulSet 两个 Pod 通过 ClusterIP Service 接收流量（`service.yaml:1-14`）；用户在 Pod A 登录得到 Session Token。
2. 下一次请求被负载均衡到 Pod B，`SessionManager` 的进程内 map 查不到 token（`session.go:21-46`），返回未认证；带 `Idempotency-Key` 的写请求同理可能在两 Pod 各执行一次（`idempotency.go:35-51`）。
3. 当外部 Redis 不可达时，两个 Pod 的 `/readyz` 都因启用的 Redis 探针返回 503（`providers.go:134-146`、`data.go:217-243`），K8s 同时将全部 Pod 摘出 Service Endpoint；即使 Redis 只用于 Cron 锁也会造成整站不可用。
4. 修复验收：明确多副本共享存储策略或提供一个副本的默认模式；Redis 依赖在 readiness 中可按配置降级，并有对应集成测试/文档；`check-configmap` 不把 `cache.kind: memory` 固定为唯一安全值。

### 7.5 ConfigMap 与 Secret 更新不生效

1. 运维修改 `deploy/k8s/configmap.yaml` 并执行 `kubectl apply -k deploy/k8s`；Pod 模板没有 checksum 注解，StatefulSet 不触发滚动。
2. Kubelet 异步更新挂载的 `config.yaml`/`config.prod.yaml`；应用只在启动时读取大部分配置，仅注册了 `log.level` 的 Watch（`main.go:137-144`），因此只有日志级别可能热更新，其他字段仍为旧值；ConfigMap 头部注释虽已提示需重启（`configmap.yaml:7-10`），但没有自动滚动机制。
3. 若同时修改 Secret（如轮换 `JWT_SECRET`），旧 Pod 继续使用进程启动时的环境变量，直到人工重启。
4. 修复验收：ConfigMap/Secret 变更能通过 checksum annotation、GitOps 工具或发布手册触发滚动；文档明确“仅 log.level 热更新”。

### 7.6 `.env` 被误提交或未进入容器

1. 开发者按 README:291-310 把数据库口令与 JWT 密钥写入 `.env`，并在本地执行 `docker compose --env-file .env up`。
2. 因为 `docker-compose.yaml:35-42` 的 app 环境是硬编码且没有 `env_file`/`${...}` 插值，容器实际仍得到 compose 中写死的 `dev`/`postgres:postgres` 组合；`--env-file` 仅影响 Compose 自身的变量插值。
3. `.gitignore:1-38` 未忽略 `.env`，`git status` 直接显示可提交修改；同时 `.dockerignore:1-6` 未排除 `.env`，Docker 构建上下文会包含该文件，存在被构建缓存或中间阶段保留的风险。
4. 修复验收：仓库只跟踪 `.env.example`；`.env` 被 `.gitignore` 与 `.dockerignore` 同时排除；compose 使用变量插值或 `env_file` 并有 `docker compose config` 检查。

### 7.7 S3 预留配置被误认为已接入校验

1. 运维在单文件/自定义配置中开启 `s3.enabled: true`，只填写部分字段或把 `access_key`/`secret_key` 写为字面量。
2. `conf.Validate` 没有 `validateS3`，进程启动不报错；`scripts/check-configmap`/`check-single-config` 的敏感字段清单也不包含 S3 凭据，不阻止字面量；`KRATOS_S3_ACCESS_KEY` 还会因 `envCompoundKeys` 缺少 `access_key` 被拆成错误路径。
3. 若后续直接装配 provider，错误配置会延迟到 `NewS3Store` 或首次对象操作才暴露，与 proto 注释“启用时会校验”的预期不符。
4. 修复验收：修正注释/文档口径或补齐 `validateS3`、占位符清单与 `envCompoundKeys`；增加 S3 配置的加载/校验测试，明确仅预留定义期间不产生运行期配置依赖。

## 8. 建议实施顺序与验收检查点

### 8.1 第一优先级（发布/新项目克隆前）

- **CFG-01 / CFG-02**：集中默认值与严格校验；单文件模式不再静默关闭鉴权、限流、幂等、Cron 分布式锁；补齐 `conf.Validate` 的枚举、跨字段和 Snowflake 范围校验；将单文件检查接入 CI 或运行时。
- **CFG-06 / K8S-02**：补齐 `.env.example`、忽略规则与 Secret 交付示例；禁止把 `.env` 纳入构建上下文；为 K8s Secret/Redis/OAuth2 凭据提供不泄密的创建流程并校验注入契约。
- **CFG-03 / CFG-10**：把 ConfigMap 校验升级为真实 Go 配置加载/`conf.Validate` 测试，并比较占位符变量名；更新 README/configuration 的同步流程说明。
- **DEP-01 / DEP-02 / IMG-01**：修复镜像基础版本固定与依赖缓存；补齐 K8s Secret 前置条件与部署说明；固定镜像 tag/digest，移除浮动 `:latest` 的生产默认；建立镜像构建/体积门禁。
- **CFG-09**：修正 S3 预留配置的 proto 注释/文档口径，或在接入前补齐 `validateS3`、敏感字段检查与 `envCompoundKeys`。

### 8.2 第二优先级（上线前验收）

- **CFG-04 / CFG-05**：收敛环境变量语义与类型转换；防止环境值二次展开；统一 `sample_ratio` 语义；补空环境变量与 `${` 值测试。
- **CFG-07 / DEP-04 / DEP-05 / K8S-01**：决定多副本会话/幂等方案与 Redis readiness 策略；增强反亲和/拓扑分散与 PDB/滚动策略；增加 preStop/startupProbe；修正探针与 Docker Healthcheck 语义；处理 Snowflake ordinal 兼容性。
- **DEP-03**：Compose 增加数据卷、超时、端口绑定、初始化 SQL 说明与 `.env` 接线。
- **DEP-06**：ConfigMap/Secret 变更滚动机制与生效边界文档（边界说明已补，补齐自动滚动）。

### 8.3 第三优先级（持续演进）

- **DEP-07 / DEP-08 / CFG-08 / CI-01**：固定 action 与工具版本、集中版本声明；CI 增加 Docker/Kustomize Schema/策略/单文件/依赖体积检查；减少覆盖文件重复项；补充配置快照测试。
- 建立模板升级清单：Go 次版本与 patch、基础镜像 digest、buf/生成器版本、`internal/conf` 字段新增时的 ConfigMap/环境变量/检查脚本同步与 CI 校验。

### 8.4 可直接采用的检查点

```text
[ ] 运行 go test ./internal/conf ./internal/pkg/configx 覆盖单文件、空环境变量、KRATOS 优先级、含 ${ 的值
[ ] 运行 make check-configmap && make check-k8s && kubectl kustomize deploy/k8s >/dev/null
[ ] 运行 make check-single-config FILE=... 并接入 CI/发布检查，覆盖缺段与 KRATOS 覆盖样例
[ ] 运行 docker compose config，确认 .env 插值/挂载只读性/stop_grace_period
[ ] 运行 docker build 与容器健康检查，确认镜像内 Version 非 dev、基础镜像固定且构建体积受控
[ ] 在测试中加载 ConfigMap 内嵌 config.yaml + config.prod.yaml 并通过真实 configx.Resolver + conf.Scan + conf.Validate
[ ] 检查 S3 预留配置的注释/文档/脚本口径，确认启用前不会产生“已校验”误解
[ ] 检查 git status 与 docker build context，确认 .env、coverage.*、本地 bin 不会进入交付物
```
