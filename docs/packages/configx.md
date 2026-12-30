# configx 配置加载与占位符解析

## 概述

`internal/pkg/configx` 是模板的配置加载辅助包，围绕 Kratos v3 的 `config.Source`
与 `config.Resolver` 提供三部分能力：

1. **环境选择与文件源**：校验并归一化运行环境（默认 `dev`/`test`/`prod`），
   按目录（共享 `config.yaml` + 环境覆盖 `config.<env>.yaml`）或单文件构建
   配置源，并支持追加额外来源（如远端配置中心）。
2. **占位符解析**：`Resolver(input map[string]any) error` 就地展开配置中的
   `${KEY:default}`，优先级为「同配置键 → 进程环境变量 → 默认值」，支持
   `$${...}` 转义、类型保留/转换、循环与残留检测，以及跨热更新的幂等状态。
3. **环境变量配置源**：`EnvSource` / `WithEnvPriority` 将 `KRATOS_*` 等带前缀
   的进程环境变量映射为嵌套配置，并在所有本地/远端来源之后生效，热更新时
   重新应用。

包内源码分为三段：`configx.go`（环境归一化与文件源）、`resolver.go`
（占位符与转义状态）、`env.go`（环境变量映射与优先级包装）。

## 配置/选项

### `Options`

```go
type Options struct {
    DefaultEnv    string
    SupportedEnvs []string
}
```

- `DefaultEnv`：未指定环境（空串或仅空白）时使用。为空时回落为 `DefaultEnv`
  常量 `"dev"`。
- `SupportedEnvs`：允许的环境名集合。为空时回落为 `[]string{"dev", "test",
  "prod"}`。
- 归一化逻辑（`Options.normalized` 与 `Options.normalizeEnv`）：
  - 输入先 `TrimSpace`；为空则取 `TrimSpace(DefaultEnv)`；
  - 统一转小写，并与 `SupportedEnvs` 中的每一项做大小写不敏感、
    `TrimSpace` 后比较；
  - 返回的是**转小写后的输入值**（而非支持列表中的原始拼写）；
  - 不匹配时返回 `config: unsupported environment %q (want ...)`；
  - 若 `DefaultEnv` 本身不在 `SupportedEnvs` 中，空环境输入会得到错误。

### 常量与函数签名

- `const DefaultEnv = "dev"`
- `NormalizeEnv(env string) (string, error)`：使用默认选项校验。
- `NormalizeEnvWith(env string, opts Options) (string, error)`：使用自定义选项。
- `Sources(path, env string) ([]kratosconfig.Source, error)`：等价于以空
  `Options{}` 调用 `SourcesWithOptions`。
- `SourcesWithOptions(path, env string, opts Options, extra ...kratosconfig.Source)
  ([]kratosconfig.Source, error)`：自定义环境集合并追加额外配置源。

## API

### 文件源加载规则

`SourcesWithOptions` 的执行顺序：

1. 先调用 `opts.normalizeEnv(env)` 校验环境——即使是单文件路径，环境名也必须
   合法。
2. 对 `path` 执行 `os.Stat`，失败返回 `config: stat %q: %w`。
3. 若 `path` 不是目录（单文件）：
   - 仅创建 `file.NewSource(path)`；
   - 不读取也不要求任何 `config.<env>.yaml`。
4. 若 `path` 是目录：
   - 必须存在 `<path>/config.yaml`，否则返回 `config: shared config: %w`；
   - 必须存在 `<path>/config.<env>.yaml`，否则返回
     `config: <env> overlay: %w`；
   - 依次加入 `file.NewSource(base)`、`file.NewSource(overlay)`，覆盖文件后
     加载，因此覆盖共享默认值。
5. 最后追加 `extra...`，额外来源（如远端配置中心）在本地文件之后加载，可覆盖
   本地默认值。

说明：目录模式下覆盖文件是**必需**的，缺失不会静默跳过。

### 占位符语法与解析

```go
func Resolver(input map[string]any) error
```

- **语法**：`${KEY}` 或 `${KEY:default}`。键与默认值以第一个 `:` 切分
  （`strings.Cut`），键两端空白会被去除，默认值不 Trim，可包含 `:`。
- **键查找顺序**：
  1. **同配置键**：在根 map 中按 `.` 逐层遍历（`lookupRaw`），如
     `${nested.literal}`；只能遍历 map，不支持数组下标。若找到的值为 `nil`
     归一化为空串。
  2. **进程环境变量**：`os.LookupEnv(key)`；环境变量存在但值为空串时仍视为
     「已找到」。
  3. **默认值**：表达式中带 `:` 时使用 `convertType(default)`。
  4. 三者皆无时返回 `config: unresolved placeholder %q: no config value,
     environment variable, or default`，不再静默替换为空串。
- **整段值解析**：当字符串整体恰好是单个 `${...}`（以 `${` 开头、以 `}`
  结尾、只含一个 `${` 且内部没有 `}`）时走 `resolveKey`，可直接返回非字符串
  原生类型。
- **嵌入解析**：其余情况由 `expandStringState` 逐字符扫描，替换其中每个
  `${...}`；结果经 `stringify` 转为字符串。未闭合的 `${` 原样保留，不报错。
  `[]byte` 值会先转成 `string` 再参与展开。

### 类型转换规则

1. **配置键引用**（整段占位符）：保留配置值原始类型。`normalizeConfigValue`
   原样保留 `string`、`bool`、`int`、`int64`、`float64`；`[]byte` 转
   `string`；`nil` → `""`；其他类型走 `toString`（未知类型返回空串）。
2. **环境变量覆盖 + 带默认值**：以默认值的类型作为「提示」（`convertWithHint`）：
   - 默认值解析为 `bool` → `strconv.ParseBool` 转换环境值；
   - 默认值解析为 `int64` → `strconv.ParseInt` 转换；
   - 默认值解析为 `float64` → `strconv.ParseFloat` 转换；
   - 其他（普通字符串、带引号字符串）→ 环境值保持字符串不变。
   转换失败返回带原始键的错误（`not a valid bool/int/float`）。
3. **环境变量覆盖 + 无默认值**：环境值始终作为字符串返回，即使形如 `00123`
   也不会被强转。
4. **默认值**（`convertType`）：
   - 以 `"` 开头且以 `"` 结尾：去掉两侧引号，返回字符串；
   - 精确等于 `true` / `false`：返回 `bool`；
   - 包含 `.`：`ParseFloat` 且 `FormatFloat(..., -1, 64)` 能精确还原原字符串
     时返回 `float64`（所以 `1.50` 保持字符串）；
   - 可 `ParseInt` 且 `FormatInt` 精确还原时返回 `int64`（所以 `007` 保持
     字符串）；
   - 否则保持字符串。

### `$${...}` 转义与幂等状态

- 扫描时 `$${` 会先被替换为内部哨兵 `\x00configx-escaped-open\x00`，跳过本轮
  展开；收敛完成后再统一还原为字面量 `${`。因此 `$${FOO}` 最终得到
  `${FOO}`，且不会在后续轮次继续展开。`$${FOO` 这类未闭合写法最终得到
  `${FOO`。
- 转义产生的字面量是**幂等热更新**的关键：还原后会记录该字符串中所有完整的
  `${...}` 候选字面量到 `escapeState.literals`。
- 状态保存在配置 map 内的隐藏键
  `\x00configx-escaped-literals\x00`（值为 JSON 字符串数组）：
  - 每次 `Resolver` 开头读取并删除该键（`loadEscapeState`），非法/缺失状态被
    安全忽略；
  - 结束时若仍有字面量，剔除当前配置中已不存在的项（`pruneEscapeState`）后
    写回；集合为空则删除隐藏键；
  - 状态随 map 一起被 Kratos 深拷贝/序列化（测试用 gob 克隆验证），因此热更新
    重解析保持幂等，且不同配置实例之间不会互相污染（无进程级全局状态）。

### 循环、残留与收敛检测

- `Resolver` 最多进行 **10 轮** `resolveMap`，处理「配置键引用尚未展开的
  占位符」这类链式依赖，消除 map 遍历顺序不确定性。
- 一轮无变化后：
  - 扫描残留占位符（`findResidualPlaceholderState`），跳过已登记的字面量、
    跳过 `$${` 序列、忽略未闭合 `${`；
  - 若发现未展开的 `${...}`，返回
    `config: unresolved placeholder or cyclic reference %q`。自引用 `${a}`、
    互相引用 `${a}`↔`${b}` 等最终都落入该分支；
  - 否则执行 `unescapeMap` 还原哨兵、记录字面量并保存状态，返回 `nil`。
- 若 10 轮后仍在变化（如自膨胀表达式 `x${nested.a}`），返回
  `config: placeholder resolution did not converge`。

### `EnvSource` 与 `WithEnvPriority`

```go
func EnvSource(prefixes ...string) kratosconfig.Source
func WithEnvPriority(sources []kratosconfig.Source, prefixes ...string) []kratosconfig.Source
```

**`EnvSource` 前缀与边界**

- `prefixes` 为空或包含空串时读取全部环境变量；否则只接受以
  `prefix+"_"` 开头的变量，`prefix` 单独出现或 `KRATOSFOO` 不会匹配
  `KRATOS`（必须有下划线边界）。多前缀时按 `prefixes` 顺序取第一个匹配项。
- 匹配后去掉前缀，再最多去掉一个前导 `_`；空键跳过；缺少 `=` 或空键在解析
  `os.Environ()` 时跳过。

**键到配置路径映射**（`envKeyToPath`）

- 键先转小写并 `TrimSpace`，按 `.` 分段；显式点号作为路径分隔符。
- 每段按下划线切词，并对照内置复合字段表 `envCompoundKeys` 做**最长优先**
  贪心合并，其余下划线作为层级分隔符，空 token 跳过。例如：
  - `LOG_LEVEL` → `log.level`
  - `LOG_ADD_SOURCE` → `log.add_source`
  - `RATE_LIMIT_ENABLED` → `rate_limit.enabled`
  - `DATA_REDIS_POOL_SIZE` → `data.redis.pool_size`
  - `SECURITY_TRUSTED_PROXIES` → `security.trusted_proxies`
  - `SERVER.HTTP.ADDR` → `server.http.addr`
- 复合字段表覆盖日志、限流/熔断、安全、客户端/注册中心、缓存/MQ、数据库连接
  池、雪花等配置中所有下划线多词字段；新增此类字段时需同步维护该表，否则会被
  拆成多级路径。

**值解析**（`parseEnvValue`）

- 值去空白后以 `{` 或 `[` 开头时先尝试 `json.Unmarshal`，成功则得到 JSON
  数组/对象等原生结构；失败则按普通字符串处理。
- 否则按顺序：大小写不敏感 `true`/`false` → `bool`；不含 `.` 且
  `ParseInt` + `FormatInt` 精确还原 → `int64`；含 `.` 且 `ParseFloat` +
  `FormatFloat(-1,64)` 精确还原 → `float64`；其余为字符串。因此 `00123`、
  `1.50` 保持字符串，`-1` 转为整数。
- 结果以 JSON 编码为单个 `KeyValue{Key: "kratos-env", Format: "json", Value:
  data}`；没有任何匹配变量时 `Load()` 返回 `nil, nil`。包装成 JSON 是为了
  避免 `[]byte` 值在 Kratos 扫描阶段被 base64 编码或因类型问题无法解析。

**排序与深层优先**

- 所有匹配项先收集为 entry，按以下顺序排序后依次 `insertPath`：
  1. 路径深度升序（更浅先应用，更深后应用）；
  2. 路径各段以 `\x00` 连接后的字典序；
  3. 原始键字典序；
  4. 原始值字典序。
- 因此结果与环境变量枚举顺序无关；`KRATOS_LOG=scalar` 先写入标量，随后
  `KRATOS_LOG_LEVEL=debug` 会用它替换标量并生成 map，最终 `log.level=debug`。
  同一路径的重复/不同拼写按键值稳定决胜，后应用者生效。

**`WithEnvPriority`**

- 内部先创建一次 `EnvSource(prefixes...)`（测试中可通过包内变量
  `envJSONMarshal` 注入 marshal 失败）。
- 输入 `sources` 为空时返回仅含该 env source 的单元素切片。
- 否则把每个 source 包装为 `envPrioritySource`：
  - `Load` 先加载 base 再加载 env，并返回 `append(baseKVs, envKVs...)`，
    env 的 `KeyValue` 排在后面，因此覆盖前面的文件和额外来源；
  - `Watch` 返回包装 watcher：base watcher 为 `nil` 时返回 `nil`；否则每次
    `Next` 先取 base 新值再重新调用 `env.Load()` 追加，保证文件 watch 重载后
    `KRATOS_*` 仍然最高优先级；`Stop` 透传 base。
  - base 或 env 的加载/监听错误逐层向上返回。

## 示例

### 目录与单文件加载

```go
env, err := configx.NormalizeEnv(" DEV ") // "dev", nil
sources, err := configx.Sources("./configs", env)
// 目录模式：config.yaml 后加载 config.dev.yaml

sources, err = configx.Sources("./configs/custom.yaml", "prod")
// 单文件模式：只加载 custom.yaml

sources, err = configx.SourcesWithOptions("./configs", "staging",
    configx.Options{DefaultEnv: "staging", SupportedEnvs: []string{"staging"}},
    remoteSource,
)
```

### 直接使用 Resolver 解析 map

```go
t.Setenv("JWT_SECRET", "s3cret")
cfg := map[string]any{
    "server": map[string]any{
        "http": map[string]any{"addr": "${HTTP_ADDR:0.0.0.0:8000}"},
    },
    "auth": map[string]any{
        "enabled": "${AUTH_ENABLED:false}",
        "secret":  "${JWT_SECRET}",
        "note":    "$${LITERAL} and ${server.http.addr}",
    },
    "ports": []any{"${PORT:8080}"},
}
if err := configx.Resolver(cfg); err != nil { /* 处理错误 */ }
// auth.enabled == false (bool)
// auth.secret  == "s3cret"
// auth.note    == "${LITERAL} and 0.0.0.0:8000"
// ports[0]     == int64(8080)
```

### 占位符与常见配置写法

```yaml
# configs/config.yaml 片段
log:
  remote:
    endpoint: ${LOG_REMOTE_ENDPOINT:} # 默认空串，保证必填文件存在但不强制
auth:
  enabled: ${AUTH_ENABLED:false}      # 默认 false 驱动 bool 转换
  secret: ${JWT_SECRET:}              # 仅通过环境变量注入，禁止提交真实密钥
tracing:
  endpoint: ${TRACING_ENDPOINT:127.0.0.1:4317}  # 默认值可含冒号
data:
  snowflake:
    node: ${SNOWFLAKE_NODE:0}         # 默认 int64(0)
  database:
    source: ${DATABASE_SOURCE:}       # 默认字符串，保留原始内容
  redis:
    addr: ${REDIS_ADDR:127.0.0.1:6379}
```

环境变量源常见示例：

```bash
export KRATOS_LOG_LEVEL=debug          # -> log.level = "debug"
export KRATOS_LOG_ADD_SOURCE=true      # -> log.add_source = true
export KRATOS_SERVER_HTTP_ADDR=:8080   # -> server.http.addr = ":8080"
export KRATOS_SECURITY_ALLOWED_ORIGINS='["https://a.example.com"]'
                                        # -> security.allowed_origins = []any{...}
export KRATOS_LOG_REMOTE_HEADERS='{"X-Env":"prod"}'  # -> JSON 对象
```

## 行为/错误/并发/安全

- **错误行为**：
  - 非法/不支持环境、`Stat` 失败、缺少共享配置或环境覆盖文件均返回错误；
  - 缺失且无默认值的占位符在整段、嵌入、嵌套 map、列表、`[]byte` 中都会报错；
  - 类型提示转换失败（如 `"x"` 配 `:0`）返回错误；
  - 循环引用返回 `unresolved placeholder or cyclic reference`，自膨胀返回
    `placeholder resolution did not converge`。
- **并发**：`Resolver` 与 `EnvSource` 均无包级可变共享状态（`envJSONMarshal`、
  UUID/时间注入点仅用于测试），每次调用以局部 `escapeState` 操作传入 map；
  同一 map 不应被并发写，调用方需保证串行解析/重载。`envValues` 每次读取
  `os.Environ()` 快照，排序后构建独立 map。
- **安全与敏感配置**：
  - 配置文件中只保留 `${KEY}` / `${KEY:default}` 占位符，真实凭据通过环境
    变量或 Secret 注入；`conf.Validate` 会对启用项做必填校验（如 `JWT_SECRET`）；
  - 缺失占位符按错误处理，避免静默空串导致鉴权等被意外绕过；
  - `EnvSource` 严格前缀边界，避免 `KRATOSFOO` 之类变量误入配置命名空间；
  - 隐藏转义状态键使用 NUL 包围的控制字符，假定配置键不包含该键；它属于配置
    map 的一部分，扫描到结构体前会保留在原始 map 中但不会被业务字段消费。
- **`$${}` 误用提示**：如果确实想输出字面量 `${...}`，必须写 `$${...}`；普通
  配置里直接出现 `${...}` 会被解析或报错，而不是原样保留。

## 项目集成

- **`cmd/kratos-wsx-layout/main.go`**：`-env` 默认取 `APP_ENV`，经 `NormalizeEnv` 归一化；
  `Sources(flagconf, appEnv)` 生成文件源；`WithEnvPriority(sources, "KRATOS")`
  保证环境变量最高优先级；通过 `config.WithResolver(configx.Resolver)` 注册
  解析器；`Load` → `Scan` 到 `conf.Bootstrap` → `conf.Validate`。
- **热更新 Watch**：`c.Watch("log.level", ...)` 监听配置变化并更新
  `logger.SetLevel`。Kratos 重载时会重新经过 `Resolver`；隐藏转义状态键随
  克隆保留，`WithEnvPriority` 包装的 watcher 会在每次 `Next` 重新追加
  `KRATOS_*` 环境变量，使两者在重载后仍成立。
- **`internal/conf/validate.go`**：启动阶段校验关键配置（环境、服务地址、
  数据库驱动、鉴权等），与 `configx` 的格式/存在性校验互补——`configx` 负责
  文件与环境选择、占位符解析和环境映射，`Validate` 负责业务合法性。
- **`internal/conf/configs_test.go`**：对 `configs/` 下各环境使用
  `configx.Sources` + `config.WithResolver(configx.Resolver)` 加载验证。
- **`configs/config*.yaml`**：共享 `config.yaml` 提供全部默认值，环境覆盖文件
  仅覆盖差异项，敏感值全部使用占位符。

## 限制

- `SourcesWithOptions` 的目录模式要求环境覆盖文件必须存在；如需「仅共享文件」
  请使用单文件路径或自行构造 source。
- 单文件模式仍会校验 `env` 参数，但不会按环境拼接文件名。
- `Resolver` 的配置键引用仅支持 map 点路径，不支持数组索引、切片或跨文件
  直接引用；仅 `string`/`[]byte` 值会被递归展开，数字、布尔等原样保留。
- 整段占位符依赖 `strings.Count(s, "${") == 1` 且内部无 `}`；复杂嵌套表达式
  会落入嵌入字符串路径，不支持函数、嵌套默认值等高级语法。
- 最多 10 轮收敛；更长的引用链或自膨胀引用会报错。
- 环境变量映射依赖静态 `envCompoundKeys` 表，新下划线字段若未加入会被拆成
  额外层级；同时依赖 `EnvSource` 的 JSON 编码路径，值中若含 JSON 结构会按
  原生结构注入而非字符串。
- `parseEnvValue` 只做保守类型推断：带前导零的整数、末尾带零的小数保持字符串，
  接收方若期望数值需在配置解码层转换。
- 转义字面量按字符串集合记录并只保留当前配置中出现的候选；若业务字符串本身
  恰好等于先前转义产生的 `${KEY}` 且共享同一 map，重解析时会被视为已转义而
  不再展开（这是幂等性的代价）。
- 不支持并发修改同一个配置 map；`Resolver` 会就地改写输入。
