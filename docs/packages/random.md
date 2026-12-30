# internal/pkg/random

`internal/pkg/random` 提供基于 `crypto/rand` 的安全随机字符串、数字串、字节与整数区间生成。所有导出函数在随机源失败时返回错误，不会静默回退到 `math/rand` 或弱随机实现。

## 概述与安全边界

- **随机字符串**：指定 rune 长度，默认字母数字字符集，支持自定义字符集。
- **随机数字串**：指定长度生成 `0-9` 字符串，可能包含前导 0。
- **随机字节**：生成指定长度的安全随机字节（适合密钥/nonce/盐等）。
- **随机整数**：支持 `[0, n)` 与 `[min, max]` 两种区间，内部使用 `crypto/rand.Int` 消除模偏差。
- 所有长度必须为正数且不超过 `MaxLength`（1 MiB），避免无界用户输入导致内存耗尽。
- 随机源为 `crypto/rand.Reader`；包内变量 `reader` 仅供测试注入失败，生产代码不可修改。
- 本包不提供伪随机/可播种生成器、密码哈希、UUID（见 `idgen`）或验证码（见 `verify`）。

## 常量

| 常量 | 值 | 说明 |
|---|---|---|
| `CharsetAlphanumeric` | 大小写字母 + `0-9` | `String` 默认字符集 |
| `CharsetLetters` | 大小写字母 | 仅字母 |
| `CharsetDigits` | `0-9` | `Digits` 使用 |
| `MaxLength` | `1 << 20`（1,048,576） | 单次生成长度上限 |

## API

```go
func String(length int) (string, error)
func StringWithCharset(length int, charset string) (string, error)
func Digits(length int) (string, error)
func Bytes(length int) ([]byte, error)
func IntN(n int64) (int64, error)
func IntRange(min, max int64) (int64, error)
```

### 字符串与数字串

- `String(length)`：使用 `CharsetAlphanumeric` 生成指定 rune 长度字符串。
- `StringWithCharset(length, charset)`：按 `[]rune(charset)` 中的字符逐位均匀选取；支持 Unicode 字符集，长度按 rune 计算而非字节。
- `Digits(length)`：等价于 `StringWithCharset(length, CharsetDigits)`，可能产生前导 0；如需要固定位数的数值，请在业务层额外校验首位。
- 字符集重复字符会导致该字符被更高概率选中（按实现不去重）；字符集为空返回 `ErrEmptyCharset`。

```go
token, err := random.String(32)
if err != nil {
    return err
}
code, err := random.Digits(6) // 例如 "042917"，允许前导 0
custom, err := random.StringWithCharset(12, "ABCDEFGHJKLMNPQRSTUVWXYZ23456789")
```

### 字节

- `Bytes(length)` 使用 `io.ReadFull(crypto/rand.Reader, buffer)` 生成原始随机字节，不进行编码。
- 长度校验与字符串一致；返回字节长度恰为 `length`。
- 适用于生成 AES key（32 字节）、nonce、盐等；需要文本表示时由调用方编码（如 base64/hex）。

```go
key, err := random.Bytes(32)
if err != nil {
    return err
}
```

### 整数

- `IntN(n)`：返回 `[0, n)`，`n <= 0` 返回 `ErrInvalidRange`；`n == 1` 恒返回 0。
- `IntRange(min, max)`：返回 `[min, max]` 闭区间；`min > max` 返回 `ErrInvalidRange`；通过 `big.Int` 计算跨度，支持完整 `int64` 范围（`math.MinInt64` 到 `math.MaxInt64`）。
- 两个函数均使用 `crypto/rand.Int`，不会因取值区间截断产生模偏差。

```go
index, err := random.IntN(int64(len(items))) // [0, len(items))
delay, err := random.IntRange(1, 30)         // [1, 30] 秒
```

## 错误语义

| Sentinel | 触发场景 |
|---|---|
| `ErrInvalidLength` | 长度为 0 或负数 |
| `ErrLengthTooLarge` | 长度超过 `MaxLength` |
| `ErrEmptyCharset` | `StringWithCharset` 字符集为空 |
| `ErrInvalidRange` | `IntN(n<=0)` 或 `IntRange(min>max)` |

随机源读取失败时返回底层 `crypto/rand`/`io.ReadFull` 的错误（未包装），调用方应记录并拒绝继续（如返回 500 或中止密钥生成），不要用时间、计数器等可预测值兜底。

## 并发与随机源

- 所有导出函数不持有可变状态（除测试 seam `reader`），可并发调用。
- `crypto/rand.Reader` 在 Go 中并发安全；每次调用均从操作系统安全随机源读取。
- 不提供 `Seed`：安全随机输出不可复现，测试需要固定输出时应注入确定性 `io.Reader` 或改为对长度/字符集做断言。

## 测试

包内测试覆盖：

- 默认/自定义字符集（含 Unicode rune）、数字串、长度与字符集校验；
- `Bytes` 长度与错误路径；
- `IntN`/`IntRange` 边界、完整 int64 跨度；
- 随机源失败时所有生成函数返回错误；
- 长度上限校验不分配超大内存。

运行：

```bash
go test -race -cover ./internal/pkg/random/...
```

## 注意事项与限制

- 长度按 rune（字符串）或字节（`Bytes`）计算；Unicode 字符集生成的字符串字节长度可能大于 rune 长度，如需要固定字节长度请使用 `Bytes` + 编码或自定义字符集。
- `MaxLength` 为 1 MiB，超大 token/批量随机串请分批生成，避免阻塞与内存峰值。
- 数字串允许前导 0，不等同于固定长度的整数；如需数值语义请自行解析并校验范围。
- 重复字符集会影响分布，若需要严格等概率请使用无重复字符集。
- 随机源失败是系统级故障，不应重试到弱随机源；应通过错误响应/告警暴露。
- 本包生成字符串适合 Token/验证码/盐等安全场景，但密码存储应使用 `auth.HashPassword`（bcrypt），不要直接保存随机明文密码。
