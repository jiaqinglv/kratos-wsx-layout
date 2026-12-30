# idgen 标识符生成器（UUIDv7 与雪花 ID）

## 概述

`internal/pkg/idgen` 封装应用使用的两类标识符：

- **UUIDv7**：基于 `github.com/google/uuid` 的时间有序 UUID，适合作为数据库
  主键或请求级标识；提供可返回错误与静默降级两组 API。
- **Snowflake（雪花 ID）**：64 位、按时间单调递增的整数 ID，适合分布式环境中
  需要趋势递增的整型主键；由 `internal/data` 以单例形式长期持有，并从
  `data.snowflake` 配置初始化。

源码只有两个实现文件：`uuid.go`（UUIDv7 封装）与 `snowflake.go`（雪花生成器
与选项/错误定义）。包内通过 `newUUIDv7` 与 `timeNowMillis` 两个包级变量提供
测试注入口，生产代码不依赖它们。

## 配置/选项

### UUIDv7

UUIDv7 无运行时配置，直接调用 `github.com/google/uuid` 的 `NewV7`。

### `SnowflakeOptions`

```go
type SnowflakeOptions struct {
    Node        int64 // [0, 1023] 范围内唯一 worker id，每个实例必须不同
    EpochMillis int64 // 自定义纪元（Unix 毫秒）；0 表示使用默认值
}
```

`NewSnowflake(opts SnowflakeOptions) (*Snowflake, error)` 的校验规则：

1. `Node < 0 || Node > 1023`（`nodeBits=10`）→
   `snowflake: node must be in [0, 1023]`。
2. `EpochMillis < 0` → `snowflake: epoch must not be negative`。
3. `EpochMillis == 0` 使用默认纪元 `defaultEpochMillis = 1288834974657`
   （2010-11-04T01:42:54Z）。
4. 纪元晚于当前时间（`epoch > now`）→
   `snowflake: epoch must not be in the future`。
5. 当前时间与纪元之差超过 41 位毫秒上限（`maxTimestamp = (1<<41)-1`）→
   `snowflake: epoch is too far in the past`。

构造时读取当前时间仅用于上述校验；实例保存 `node`、`epoch` 以及注入用的
`nowMillis`、`sleepFunc`、`maxRollbackMillis`（默认 5000）。

### 常量与位布局

| 项目 | 值 |
|---|---|
| 时间位 | 41 位（毫秒，相对 `epoch`） |
| 节点位 | 10 位（`nodeBits`，0–1023） |
| 序列位 | 12 位（`stepBits`，每毫秒 4096 个） |
| `timeShift` | 22（`nodeBits + stepBits`） |
| `maxTimestamp` | `(1<<41) - 1` |
| `maxClockRollbackMillis` | `5000`（5 秒） |

生成公式：`id = (deltaMs << 22) | (node << 12) | step`。
解码时间戳：`(id >> 22) + epoch`。

## API

### UUIDv7

```go
func NewUUIDWithError() (uuid.UUID, error)
func NewUUID() uuid.UUID
func NewUUIDStringWithError() (string, error)
func NewUUIDString() string
```

- `NewUUIDWithError`：调用 UUIDv7 生成器；熵源失败返回 `uuid.Nil` 和包装错误
  `idgen: generate uuidv7: %w`。
- `NewUUID`：委托 `NewUUIDWithError`，失败时返回 `uuid.Nil`，**不会 panic**。
- `NewUUIDStringWithError`：返回标准字符串格式 UUIDv7；失败返回空串与错误。
- `NewUUIDString`：委托 `NewUUIDWithError`，失败时返回空串 `""`。
  设计上刻意不返回全零 UUID 的字符串表示，避免调用方把
  `00000000-0000-0000-0000-000000000000` 当作合法标识继续使用。需要区分
  失败原因时使用 `NewUUIDStringWithError`。

### Snowflake

```go
func NewSnowflake(opts SnowflakeOptions) (*Snowflake, error)

func (s *Snowflake) NextID() int64
func (s *Snowflake) NextIDWithError() (int64, error)
func (s *Snowflake) NextIDString() string
```

- `NextIDWithError()`：返回下一个 ID；失败返回 `0, err`。
- `NextID()`：调用 `NextIDWithError()`，失败返回 `0`。合法 ID **始终严格大于
  0**，因此 `0` 可明确识别为失败，无需检查 error。
- `NextIDString()`：`strconv.FormatInt(s.NextID(), 10)` 的十进制字符串
  （不补零）；失败时返回 `"0"`。
- 错误哨兵：
  - `ErrClockRollback = errors.New("snowflake: clock moved backwards beyond
    tolerance")`：时钟回拨（相对纪元或已生成的最大时间戳）超过允许阈值；
  - `ErrTimestampOutOfRange = errors.New("snowflake: timestamp out of range")`：
    当前时间与纪元差值 `< 0` 或 `> maxTimestamp`（包含极端溢出场景）。
  - 可用 `errors.Is(err, ErrClockRollback)` /
    `errors.Is(err, ErrTimestampOutOfRange)` 判定。

## 示例

### 生成 UUIDv7

```go
id, err := idgen.NewUUIDWithError()
if err != nil {
    return fmt.Errorf("generate request id: %w", err)
}
text := id.String()

// 生成失败时返回 Nil / 空串，不 panic：
raw := idgen.NewUUID()          // 失败为 uuid.Nil
s := idgen.NewUUIDString()      // 失败为 ""
```

### 创建雪花生成器

```go
sf, err := idgen.NewSnowflake(idgen.SnowflakeOptions{
    Node:        3,                  // 每个实例唯一，0-1023
    EpochMillis: 0,                  // 0 使用默认纪元
})
if err != nil {
    return err
}

id := sf.NextID()                    // 失败返回 0
if id == 0 {
    // 回拨超过 5s 或时间越界
}
id2, err := sf.NextIDWithError()     // 需要错误原因时使用
text := sf.NextIDString()            // 失败为 "0"
```

### 自定义纪元

```go
sf, err := idgen.NewSnowflake(idgen.SnowflakeOptions{
    Node:        1,
    EpochMillis: 1700000000000,
})
// 仅该实例使用自定义纪元，不影响其他实例或全局状态。
// 解码时间戳：ms := (id >> 22) + 1700000000000
```

### 项目内使用方式（`internal/data`）

```go
type Data struct {
    // ...
    snowflake *idgen.Snowflake
}

sc := c.GetSnowflake()
sf, err := idgen.NewSnowflake(idgen.SnowflakeOptions{
    Node:        sc.GetNode(),
    EpochMillis: sc.GetEpochMillis(),
})
if err != nil {
    return nil, nil, err
}
// Data.Snowflake() 返回该长期持有的生成器
```

对应配置位于 `configs/config.yaml`：

```yaml
data:
  snowflake:
    node: ${SNOWFLAKE_NODE:0}   # 0-1023，每个实例必须不同
    epoch_millis: 0             # 0 使用默认纪元
```

## 行为/错误/并发/安全

### 雪花生成流程（`NextIDWithError` 循环）

每次调用在 `sync.Mutex` 内读取当前毫秒 `now`，计算
`target = max(epoch, last)`：

1. **时钟落后于目标（`now < target`）**：`wait = target - now` 毫秒。
   - 若 `wait > maxRollbackMillis`（默认 5000ms），解锁并立即返回
     `0, ErrClockRollback`；
   - 否则**解锁后**调用 `sleepFunc(wait ms)`，然后重新循环。等待恰好等于
     5000ms 是允许的，超过 1ms 才报错。这覆盖「当前时间早于自定义纪元」和
     「时钟回拨到 `last` 之前」两种情况；等待使时间追平 `target` 后，若 `now
     == last` 则按同一毫秒继续递增序列，从而保持严格递增。
2. **时间戳越界**：`delta = now - epoch`，若 `delta < 0 || delta >
   maxTimestamp`，解锁返回 `0, ErrTimestampOutOfRange`。
3. **同一毫秒内**（`now == last`）：`step = (step + 1) & 0xFFF`；若回绕为 0，
   表示该毫秒 4096 个序列耗尽，解锁休眠 1ms 后重试；否则更新 `step` 并返回
   `(delta<<22)|(node<<12)|step`。
4. **进入新毫秒**（`now > last`）：`step = 0`、`last = now`；计算 ID。若得到
   `0`（仅当 `delta == 0`、`node == 0` 且 `step == 0`），改为 `step = 1`、
   返回 `1`，保证合法 ID 永不为 0。

要点：

- **锁外等待**：任何 `sleepFunc` 调用都发生在释放互斥锁之后；测试通过阻塞
  `sleepFunc` 并让另一 goroutine 获取 `mu` 验证等待期间不持锁，避免一个调用
  等待回拨时阻塞其他并发生成。
- **不修改全局 Epoch**：默认纪元是常量，自定义纪元仅保存在实例字段 `epoch`
  中；`NewSnowflake` 不会改写任何包级状态。测试验证自定义纪元和默认纪元实例
  并发创建时互不污染，各自解码出的时间都接近真实当前时间。
- **单调性**：同一实例、同毫秒内 `step` 递增；跨毫秒时间位增大；回拨不超过
  阈值时等待到 `last` 并继续递增。
- **直接构造 `Snowflake` 的兜底**：若 `maxRollbackMillis <= 0`（例如测试中
  直接构造结构体未设置该字段），`NextIDWithError` 回落使用默认 5000ms。
  生产代码应始终通过 `NewSnowflake` 创建。

### UUIDv7 行为

- 生成结果 `Version() == 7`，可按标准 UUID 字符串解析。
- 无锁、无共享状态（依赖 `google/uuid` 的熵源）；测试通过替换包内
  `newUUIDv7` 验证熵失败路径。
- 失败语义差异：
  - `NewUUID` 返回 `uuid.Nil`、`NewUUIDString` 返回 `""`，调用方若超出内存
    约束（例如用作唯一主键）应优先使用 `*WithError` 形式，或显式检查零值/
    空串；
  - `uuid.Nil.String()` 是全零字符串，仍看起来像 UUID，因此字符串版本选择
    返回空串以降低误用风险。

### 并发

- `Snowflake` 通过互斥锁保护 `last`/`step`，可被多 goroutine 并发调用且
  保证不重复；测试以 16 worker × 1000 次验证全部 ID 为正且唯一。
- 等待回拨/序列耗尽时释放锁，允许多个调用并发进入重试循环；重试期间状态
  仍由锁保护。
- `NewSnowflake` 仅做局部状态初始化与校验，可并发创建多个实例；测试覆盖
  32 个并发创建不同 node/epoch 实例。
- UUID API 无共享可变状态（注入点仅在测试中用），并发安全依赖底层库。

### 安全

- ID 中包含毫秒时间戳与节点号，属于可预测信息；不要将雪花 ID 用作安全令牌、
  验证码、密码重置凭证或需要不可预测性的标识。需要不可预测性时使用加密随机
  或 UUIDv7 的随机部分。
- 节点号必须在所有共享数据库/集群的实例间唯一；冲突会导致不同实例在同一
  毫秒产生相同 ID。模板不自动分配或检查节点号，需通过
  `SNOWFLAKE_NODE`/`data.snowflake.node` 按实例配置（K8s 中通常由
  StatefulSet 序号或独立配置提供）。
- `NextID`/`NextIDString` 用 `0`/`"0"` 表示失败，合法 ID 恒为正；调用方在
  收到 0 时应视为失败并中止依赖该 ID 的写入，避免使用无效主键。

## 项目集成

- **`internal/data/data.go`**：
  - `Data` 结构体持有 `snowflake *idgen.Snowflake` 字段；
  - `newData` 从 `conf.Data.Snowflake` 读取 `Node` 与 `EpochMillis` 调用
    `idgen.NewSnowflake`，校验失败直接使 `NewData` 返回错误、阻断启动；
  - 提供访问器 `func (d *Data) Snowflake() *idgen.Snowflake`；
  - 事务绑定的 `*Data` 复用同一个生成器指针（测试断言
    `tx.Snowflake() == d.Snowflake()`），事务内不重新创建，保证全局单调性；
  - 数据层不负责节点分配，仅透传配置并在初始化时执行范围/纪元校验。
- **`internal/data/ent/schema/mixin.go`**：`IDMixin` 为 schema 添加
  `field.UUID("id", uuid.Nil).Default(newUUID).Immutable()`，`newUUID` 调用
  `idgen.NewUUID()`，即实体主键默认使用 UUIDv7。
- **`internal/pkg/security`**：请求/响应相关标识生成调用
  `idgen.NewUUIDString()`。
- **`internal/pkg/lock`**：锁租约 token 生成默认使用
  `idgen.NewUUIDStringWithError`，可感知熵源错误。
- **配置链路**：`configs/config.yaml` 中 `data.snowflake.node` 使用占位符
  `${SNOWFLAKE_NODE:0}`，由 `configx.Resolver` 按配置键→环境变量→默认值
  解析，再经 `env`/`data` 层传给 `NewSnowflake`。

## 限制

- 雪花 ID 的节点唯一性不由库保证，也不与数据库或注册中心协调；部署时需确保
  每实例 `node` 不同且位于 `[0, 1023]`，否则可能重复。
- 时间位宽固定 41 位毫秒，默认纪元约可覆盖到 2080 年前后；纪元过旧会被
  构造校验拒绝，运行期超出 `maxTimestamp` 返回 `ErrTimestampOutOfRange`。
- 时钟回拨超过 5 秒直接失败（返回 0 / 错误），不会阻塞等待更久，也不会通过
  修改纪元等副作用恢复；调用方需处理失败或等待时钟同步。回拨不超过 5 秒会
  同步休眠 `wait` 毫秒，可能增加单次调用延迟。
- 每毫秒最多 4096 个 ID（单实例）；超过后休眠 1ms 等待下一秒。极高吞吐下
  延迟由 `step` 回绕决定。
- `NextID` / `NextIDString` 吞掉错误；对失败敏感的场景应使用
  `NextIDWithError`。
- UUID 非错误版本在熵源失败时静默返回 `uuid.Nil` / `""`，调用方若不检查可能
  写入零值；安全敏感或不可失败路径应使用 `*WithError` 并处理错误。
- 包内 `newUUIDv7`、`timeNowMillis`、`Snowflake` 的 `nowMillis`/`sleepFunc`/
  `maxRollbackMillis` 字段未导出，仅供包内测试替换；外部无法注入时钟或自定义
  回拨阈值。
- `Snowflake` 不可零值直接使用（`epoch`、`node`、`nowMillis` 等均需初始化），
  必须通过 `NewSnowflake` 构造；实例生命周期内节点号不可更改。
