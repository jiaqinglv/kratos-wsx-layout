# internal/pkg/verify

进程内验证码管理器，位于 `internal/pkg/verify/verify.go`。提供验证码签发、校验、过期/尝试次数控制、重发冷却与 subject 容量限制，所有状态保存在当前进程内存中。

## 概述

核心类型为 `Manager`，内部使用互斥锁保护两个 map：

- `data map[string]*entry`：每个 subject 至多一个有效验证码条目，记录 `code`、`expiresAt`、`attempts`、`issuedAt`。
- `cooldowns map[string]time.Time`：记录每个 subject 的冷却截止时间。

`Manager` 同时实现 `Store` 接口，便于在依赖注入时以接口解耦。验证码为纯数字字符串，使用 `crypto/rand` 生成；比较时使用 `crypto/subtle.ConstantTimeCompare` 常量时间比较。当前源码**没有独立的 `Resend` 方法**：重发验证码直接再次调用 `Issue`，由冷却、容量和已有有效条目规则共同约束。

## 配置

配置通过 `Options` 传入 `New(opts Options)`。零值或负数会触发默认值填充：

| 字段 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| `Length` | `int` | `6` | 验证码位数；`<=0` 时使用默认值 |
| `TTL` | `time.Duration` | `5 * time.Minute` | 验证码有效期；`<=0` 时使用默认值 |
| `MaxAttempts` | `int` | `5` | 最大校验尝试次数；`<=0` 时使用默认值 |
| `Cooldown` | `time.Duration` | `0`（无冷却） | 同一 subject 重发冷却时间 |
| `Now` | `func() time.Time` | `time.Now` | 时钟注入点，便于测试 |
| `MaxLength` | `int` | `64` | 允许的最大位数；`<=0` 取 `64`，超过 `1024` 截断为 `1024` |
| `MaxSubjects` | `int` | `10000` | 未过期唯一 subject 容量上限；`<=0` 使用默认值 |

内部清理间隔 `cleanupEvery` 取 `TTL` 与正数 `Cooldown` 的较小值；未配置冷却时即 `TTL`。

## API

### Store 接口

```go
type Store interface {
    Issue(subject string) (string, error)
    Verify(subject, code string) error
}
```

`*Manager` 实现该接口（测试中有编译期断言 `var _ Store = (*Manager)(nil)`）。依赖方可以面向 `Store` 编程并在测试中替换为内存实现。注意 `Store` 只暴露 `Issue`/`Verify`，`Manager` 的清理等行为通过实现细节完成。

### 构造函数与描述

```go
func New(opts Options) *Manager
func (m *Manager) String() string
```

- `New` 归一化 `Options`，初始化 `data`、`cooldowns`，返回非 nil `*Manager`。`nextCleanup` 初始为零值，因此首次调用 `Issue` 或 `Verify` 时会触发一次清理并设置下一次清理时间。
- `String` 返回便于调试的描述：`verify.Manager{ttl=<TTL>,maxAttempts=<MaxAttempts>}`。

### Issue

```go
func (m *Manager) Issue(subject string) (string, error)
```

执行流程：

1. 校验 `subject != ""`，否则返回 `ErrSubjectEmpty`。
2. 校验 `Length`：`<=0` 返回 `ErrInvalidLength`；`Length > MaxLength` 返回 `ErrLengthTooLarge`。
3. 第一次加锁：读取 `Now()`、按需触发惰性清理、调用 `checkIssueLocked` 预检查冷却与容量，然后释放锁。
4. 在**锁外**调用 `randomDigits(Length)` 生成数字验证码，降低持锁时间并允许其他 subject 并发推进；若随机源失败直接返回该错误。
5. 第二次加锁并 `defer Unlock`：重新读取 `Now()` 与执行清理，**再次**调用 `checkIssueLocked` 复核冷却与容量，防止生成期间状态变化。
6. 若 `Cooldown > 0`，写入 `cooldowns[subject] = now.Add(Cooldown)`。
7. 覆盖写入 `data[subject]` 条目，`expiresAt = now.Add(TTL)`、`issuedAt = now`、`attempts = 0`，返回验证码。

`checkIssueLocked` 的规则：

- 若 `cooldowns[subject]` 存在且 `now.Before(until)`，返回 `ErrCooldown`；若已到期则删除该冷却项继续。
- 若 `data[subject]` 存在且未过期（`expiresAt.After(now)`），直接返回 `nil`，允许同一 subject 在无冷却或冷却已结束时覆盖旧验证码，即使当前 subject 容量已满。
- 若 `data[subject]` 已过期，删除该条目，使其不再占用容量，同时必须继续做容量检查，不能借覆盖过期条目绕过 `MaxSubjects`。
- 若当前未过期**唯一** subject 数 `>= MaxSubjects`，返回 `ErrTooManySubjects`。

同一 subject 同时存在有效验证码（`data`）和有效冷却（`cooldowns`）时，`subjectCountLocked` 只计一个名额；已过期条目即使尚未被周期清理也不计入容量。

### Verify

```go
func (m *Manager) Verify(subject, code string) error
```

在锁内依次执行：

1. 读取 `Now()` 并触发 `maybeCleanupLocked`。
2. 若 `data[subject]` 不存在，返回 `ErrNotFound`。
3. 若条目已过期（`!expiresAt.After(now)`），删除条目并返回 `ErrNotFound`。
4. 若 `attempts >= MaxAttempts`，删除条目并返回 `ErrTooManyTries`（防御已经达到上限的条目）。
5. 先递增 `attempts`，再使用 `subtle.ConstantTimeCompare([]byte(item.code), []byte(code))` 比较。
6. 不匹配：若递增后 `attempts >= MaxAttempts`，删除条目并返回 `ErrTooManyTries`；否则返回 `ErrMismatch`。
7. 匹配：删除 `data[subject]` 并返回 `nil`。冷却项不会因校验成功而删除，因此在冷却期内仍不能重新 `Issue`。

重复超过上限后由于条目已删除，后续 `Verify` 返回 `ErrNotFound` 而非 `ErrTooManyTries`（见测试 `TestManager`）。

### 清理机制

```go
func (m *Manager) maybeCleanupLocked(now time.Time)
func (m *Manager) cleanupLocked(now time.Time)
```

- 没有后台 goroutine 或定时器。清理是**惰性**的：每次 `Issue`（两次加锁阶段各一次）和 `Verify` 都会调用 `maybeCleanupLocked`。
- 当 `now >= nextCleanup` 时，遍历删除 `expiresAt <= now` 的 `data` 条目和 `until <= now` 的 `cooldowns` 条目，然后设置 `nextCleanup = now.Add(cleanupEvery)`；下一次清理前不重复全量扫描。
- 即使尚未到达周期清理时间，`Issue`/`Verify` 也会按当前时间主动识别过期条目并删除或拒绝，因此清理延迟不会导致过期验证码被接受。
- 清理和所有状态访问都在 `Manager.mu` 锁内，容量统计按当前时间过滤过期项，不依赖清理是否已运行。

### 随机数生成

```go
func randomDigits(length int) (string, error)
```

- `length <= 0` 返回 `ErrInvalidLength`，`length > maxAllowedLength(1024)` 返回 `ErrLengthTooLarge`。
- 对每一位调用 `randInt(rand.Reader, big.NewInt(10))`，拼接为 `'0' + n` 的 ASCII 数字字符串。
- 包级变量 `var randInt = rand.Int` 是测试 seam；`extra_test.go` 中替换它以模拟随机源错误。该变量不是并发安全配置项，仅应在测试中串行替换并恢复。

## 错误 Sentinel

所有校验错误均为导出的 sentinel（`errors.New`），可用 `errors.Is` 匹配：

| Sentinel | 消息 | 含义 |
|----------|------|------|
| `ErrNotFound` | `verify: code not found or expired` | subject 无有效验证码或已过期 |
| `ErrMismatch` | `verify: code mismatch` | 验证码不匹配且尚有剩余尝试次数 |
| `ErrTooManyTries` | `verify: too many attempts` | 达到或超过最大尝试次数 |
| `ErrCooldown` | `verify: resend cooldown active` | 冷却期内重发 |
| `ErrInvalidLength` | `verify: length must be positive` | 长度为 0 或负数 |
| `ErrLengthTooLarge` | `verify: length exceeds maximum` | 长度超过 `MaxLength` 或内部上限 1024 |
| `ErrSubjectEmpty` | `verify: subject is empty` | subject 为空字符串 |
| `ErrTooManySubjects` | `verify: too many subjects` | 未过期唯一 subject 达到容量上限 |

随机源错误不会被包装成 sentinel，而是直接返回 `rand.Int` 的错误。

## 示例

```go
clock := func() time.Time { return time.Now() }

store := verify.New(verify.Options{
    Length:      6,
    TTL:         5 * time.Minute,
    MaxAttempts: 5,
    Cooldown:    60 * time.Second,
    MaxSubjects: 10000,
    Now:         clock,
})

code, err := store.Issue("user@example.com")
if err != nil {
    // errors.Is(err, verify.ErrCooldown) 或 ErrTooManySubjects
    return err
}
sendCode("user@example.com", code)

// 冷却期内重发（无 Resend 方法，直接再次 Issue）
if _, err := store.Issue("user@example.com"); errors.Is(err, verify.ErrCooldown) {
    // 提示稍后再试
}

// 校验
switch err := store.Verify("user@example.com", input); {
case err == nil:
    // 通过，验证码已失效，但冷却仍可能持续
case errors.Is(err, verify.ErrMismatch):
    // 输入错误，可继续尝试
case errors.Is(err, verify.ErrTooManyTries):
    // 尝试次数耗尽，条目已删除
case errors.Is(err, verify.ErrNotFound):
    // 不存在、已过期或已被锁定清除
}
```

## 行为、并发与安全

### 并发模型

- `Manager` 通过 `sync.Mutex` 串行化对 `data`、`cooldowns`、`nextCleanup` 的访问，方法可被多 goroutine 并发调用。
- `Issue` 将耗时的随机数生成放在锁外，并在第二次加锁时重新检查冷却与容量。并发对同一 subject 签发且启用冷却时，只有一个调用能成功写入，其余返回 `ErrCooldown`；并发对多个 subject 签发时，成功数不会超过 `MaxSubjects`（测试 `TestIssueConcurrentCooldownAndCapacity` 覆盖）。
- `Now()` 在持锁后读取，测试 `TestVerifySamplesTimeInsideLock` 验证了持锁期间推进时钟后 `Verify` 会看到新时间，`Issue` 第二次加锁会使用新的时间计算 `expiresAt` 与冷却。
- 清理在锁内执行，subject 数量很大时一次清理会短暂阻塞所有操作；默认 `MaxSubjects=10000` 将扫描规模限制在可控范围。
- 调用方注入的 `Now` 自身需并发安全，因为它可能在不同 goroutine 中持锁调用（虽然同一 `Manager` 的调用经锁串行，测试注入的时钟实现使用了额外互斥锁）。

### 唯一 subject 容量

- 容量按「未过期唯一 subject」计算：有效 `data` 条目计一个；有效冷却但无有效 `data` 条目的 subject 计一个；同时存在有效 `data` 与有效冷却的同一 subject 只计一个。
- 过期边界使用严格 `After`：在 `now == expiresAt` 或 `now == cooldownUntil` 时即视为过期，释放容量；测试覆盖了精确边界。
- 已过期但尚未清理的旧 subject 重新 `Issue` 时，删除旧条目后仍需经过容量检查；若此时其他 subject 占满容量会返回 `ErrTooManySubjects`，不能通过覆盖过期条目绕过容量。
- 有效验证码在 `Verify` 成功后从 `data` 删除，但冷却仍保留直至其截止时间，因此该 subject 仍占用容量名额一段时间。

### 冷却语义

- 仅当 `Cooldown > 0` 时写入冷却；否则同一 subject 可在有效期内部重复 `Issue` 覆盖旧验证码。
- 冷却从 `Issue` 成功写入时开始计时；`Verify` 成功或尝试次数耗尽都不会清除冷却。
- 冷却过期后会在后续 `Issue` 的 `checkIssueLocked` 中被删除，或在惰性清理中被删除。

### 安全注意事项

- 验证码使用 `crypto/rand` 生成每一位十进制数字，避免可预测的 `math/rand`；短期有效期内应配合 `MaxAttempts` 防止暴力猜测，默认 6 位数字与 5 次尝试的组合仍需业务侧评估风险。
- 校验使用 `subtle.ConstantTimeCompare`，减少验证码逐字节比较的时序泄露；但先判断「不存在/过期/尝试次数」等分支仍存在可观察差异。
- 验证码以明文保存在进程内存，进程转储或调试工具可读取；这是进程内实现的固有限制。
- subject 为空被拒绝，避免调用方遗漏用户标识导致所有请求共享同一记录。
- `MaxLength` 默认 64、硬上限 1024，防止超大 `Length` 造成的生成开销与内存占用；`MaxSubjects` 防止无界 map 增长。

## 集成

- 典型接入方式是在依赖注入层（`cmd/kratos-wsx-layout/providers.go` 或业务服务构造处）创建单个 `*verify.Manager`，并以 `verify.Store` 接口注入 `biz` 层，避免业务直接依赖具体实现。
- 当前仓库内没有业务代码引用该包；需要发送验证码时，可在 `biz` 用例中调用 `Issue` 后通过 `internal/pkg/mail` 的邮件/短信接口发送。
- 多实例部署时，进程内 `Manager` 不共享状态：在 A 实例签发的验证码无法在 B 实例校验，容量与冷却也各自独立。需要跨实例一致时应实现 `Store` 接口并替换为 Redis 等共享存储实现（本包不提供）。
- 建议将 `ErrCooldown`、`ErrTooManyTries`、`ErrNotFound` 等映射为适当的 API 错误原因（如业务错误枚举），不要直接暴露内部错误文本。

## 限制

- 仅支持纯数字验证码，不支持字母、大小写混合或自定义字符集。
- 仅进程内内存存储，重启或多副本之间不共享，不具备持久化能力。
- 没有 `Resend` 便捷方法，重发语义通过再次 `Issue` 加冷却实现。
- 无后台清理，长时间无任何调用时过期条目会保留在内存直到下一次 `Issue`/`Verify` 触发清理。
- 冷却按 subject 记录，`MaxSubjects` 同时计入冷却中的 subject；在冷却较长、TTL 较短的配置下，冷却中的 subject 仍会占用容量。
- `Issue` 在无冷却时允许覆盖同一 subject 的有效验证码并重置 `attempts`；若业务要求「有效期内禁止重发」，必须配置 `Cooldown >= TTL` 或在调用侧额外控制。
- 未提供验证码发送、存储加密、审计日志等能力，需由调用方组合其他包完成。
