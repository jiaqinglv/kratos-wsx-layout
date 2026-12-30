# internal/pkg/timeutil

`internal/pkg/timeutil` 提供常用的时间解析、格式化、自然日/周/月边界计算、Unix 时间戳转换与时区加载辅助，避免各模块重复硬编码布局常量或依赖进程本地时区。包内无全局可变状态，所有函数并发安全。

## 概述与边界

- **时间解析**：支持 RFC3339/RFC3339Nano 以及 `YYYY-MM-DD`、`YYYY-MM-DD HH:MM:SS`、`YYYY-MM-DD HH:MM:SS.mmm`；带时区格式保留偏移，无时区格式默认按 UTC 或调用方指定 Location 解析。
- **时间格式化**：提供日期、秒级日期时间、毫秒级日期时间、RFC3339 与 RFC3339Nano 的常用布局。
- **自然边界**：计算自然日、自然周（周一为起点）、自然月的开始/结束时刻，保持输入时间的时区。
- **时间戳转换**：Unix 秒/毫秒与 UTC `time.Time` 互转。
- **无时区时间**：提供 `WithoutZone` 转换、`NewWithoutZone` 初始化和
  `ParseWithoutZone` 解析，统一以 UTC 作为无时区时间的规范 Location。
- **时区**：加载 `utc`/`local`（大小写不敏感）或 IANA 时区名称，并将时间转换到指定时区。
- 本包不包含定时调度、时间戳单调性生成（雪花/分布式 ID 见 `idgen`）、业务时间范围校验（如租约过期）或数据库方言时间格式化；数据库/日志等模块仍应使用各自契约要求的格式。

## 常量与布局

```go
const (
    LayoutDate           = "2006-01-02"
    LayoutDateTime       = "2006-01-02 15:04:05"
    LayoutDateTimeMillis = "2006-01-02 15:04:05.000"
)
```

这些布局均使用 Go reference time 语法，可直接传入 `time.Time.Format` 或 `time.ParseInLocation`。

## API

```go
func Parse(value string) (time.Time, error)
func ParseInLocation(value string, loc *time.Location) (time.Time, error)

func FormatDate(t time.Time) string
func FormatDateTime(t time.Time) string
func FormatDateTimeMillis(t time.Time) string
func FormatRFC3339(t time.Time) string
func FormatRFC3339Nano(t time.Time) string

func StartOfDay(t time.Time) time.Time
func EndOfDay(t time.Time) time.Time
func StartOfWeek(t time.Time) time.Time
func EndOfWeek(t time.Time) time.Time
func StartOfMonth(t time.Time) time.Time
func EndOfMonth(t time.Time) time.Time
func IsSameDay(a, b time.Time) bool

func ToUnixMillis(t time.Time) int64
func FromUnixMillis(milliseconds int64) time.Time
func ToUnixSeconds(t time.Time) int64
func FromUnixSeconds(seconds int64) time.Time

func LoadLocation(name string) (*time.Location, error)
func InLocation(t time.Time, name string) (time.Time, error)

func WithoutZone(t time.Time) time.Time
func NewWithoutZone(year int, month time.Month, day, hour, minute, second, nanosecond int) time.Time
func ParseWithoutZone(value string) (time.Time, error)
func IsWithoutZone(t time.Time) bool
```

### Parse / ParseInLocation

解析顺序：

1. `time.RFC3339Nano`（含小数秒与时区）
2. `time.RFC3339`（含时区）
3. `LayoutDateTimeMillis`、`LayoutDateTime`、`LayoutDate`（无时区，使用目标 Location）

- 输入先执行 `strings.TrimSpace`，因此首尾空白被忽略。
- `Parse` 等价于 `ParseInLocation(value, time.UTC)`，即无时区格式按 UTC 解析，避免服务器本地时区导致结果漂移。
- `ParseInLocation` 的 `loc == nil` 会归一化为 `time.UTC`。
- 空字符串返回 `ErrEmptyValue`；所有格式均无法解析时返回包装 `ErrInvalidValue` 的错误（消息包含原始值）。
- 带时区的 RFC3339 字符串在 `ParseInLocation` 下仍按自身偏移解析，不受 `loc` 影响。

### 格式化辅助

| 函数 | 输出示例（2026-12-19 08:30:45.123456789 UTC） |
|---|---|
| `FormatDate` | `2026-12-19` |
| `FormatDateTime` | `2026-12-19 08:30:45` |
| `FormatDateTimeMillis` | `2026-12-19 08:30:45.123` |
| `FormatRFC3339` | `2026-12-19T08:30:45Z` |
| `FormatRFC3339Nano` | `2026-12-19T08:30:45.123456789Z` |

格式化输出使用时间自身的时区；需要输出特定时区请先调用 `InLocation`。

### 自然边界

| 函数 | 行为 |
|---|---|
| `StartOfDay(t)` | 当日 00:00:00.000000000，保留 `t.Location()` |
| `EndOfDay(t)` | 当日 23:59:59.999999999，保留 `t.Location()` |
| `StartOfWeek(t)` | 所在周周一 00:00:00，保留位置（周一为一周起点） |
| `EndOfWeek(t)` | 所在周周日 23:59:59.999999999 |
| `StartOfMonth(t)` | 当月 1 日 00:00:00 |
| `EndOfMonth(t)` | 当月最后一日 23:59:59.999999999（正确支持闰年 2 月） |
| `IsSameDay(a, b)` | 按各自时区的年/月/日判断是否同一天 |

边界计算按日历 `AddDate` 递减纳秒实现，使用时间所在 Location 的日历规则；测试使用固定偏移时区验证结果。`time.Time{}` 作为输入时保持零值语义。

### Unix 时间戳

- `ToUnixMillis`/`ToUnixSeconds` 直接返回 `UnixMilli()`/`Unix()`。
- `FromUnixMillis`/`FromUnixSeconds` 返回 UTC 时间（`Location()` 为 `time.UTC`）。
- 支持负数时间戳（1970 之前）与毫秒/秒精度；毫秒转换不会丢失毫秒以下的输入子秒精度（仅按毫秒取整，与 `time.UnixMilli` 一致）。

### 时区

```go
location, err := timeutil.LoadLocation(" UTC ") // time.UTC
location, err = timeutil.LoadLocation("Local") // time.Local
location, err = timeutil.LoadLocation("Asia/Shanghai") // 依赖系统/内嵌 tzdata
```

- `LoadLocation` 去除首尾空白；空名称返回 `ErrEmptyLocation`。
- `"utc"`/`"local"` 大小写不敏感匹配；其他名称交给 `time.LoadLocation`，非法名称返回原始错误。
- 在精简容器镜像中解析 IANA 时区需要系统安装 tzdata，或在 `main` 中 blank import `time/tzdata`（本项目 `cmd/kratos-wsx-layout/providers.go` 已引入）。
- `InLocation` 在 `LoadLocation` 失败时返回错误，不返回半转换的时间；成功时保留时间瞬间并改变时区表示。

### 无时区时间方案

Go 的 `time.Time` 始终携带 Location，无法表达真正“没有时区”的类型。本包约定：
**以 `time.UTC` 作为无时区时间的规范 Location**，其墙上时钟字段表示业务期望的
本地日期时间，不用于表示真实 UTC 瞬间。数据库 `timestamp without time zone`、
纯日期字符串、按用户时区展示的班次/账单日等场景适合该约定。

| API | 行为 |
|---|---|
| `WithoutZone(t)` | 保留 t 的年/月/日/时分秒/纳秒墙上时钟字段，丢弃原时区并以 `time.UTC` 重建；**不是**时间点换算 |
| `NewWithoutZone(...)` | 按给定字段直接构造无时区时间（UTC Location）；字段越界遵循 `time.Date` 归一化 |
| `ParseWithoutZone(value)` | 只接受无时区格式（日期、日期时间、毫秒日期时间），返回 UTC Location；带时区的 RFC3339 返回 `ErrZonedValue` |
| `IsWithoutZone(t)` | Location 是否为 `time.UTC`；真实 UTC 瞬间也满足该判断，语义需由写入路径保证 |

```go
local := time.Date(2026, 12, 19, 8, 30, 0, 0, time.FixedZone("UTC+8", 8*3600))
naive := timeutil.WithoutZone(local) // 2026-12-19 08:30:00 +0000 UTC（墙上时钟不变）
_ = naive

created := timeutil.NewWithoutZone(2026, time.December, 19, 8, 30, 0, 0)
parsed, err := timeutil.ParseWithoutZone("2026-12-19 08:30:00")
if err != nil {
    return err
}
if timeutil.IsWithoutZone(created) && timeutil.IsWithoutZone(parsed) {
    // 可安全按同一墙钟语义比较/存储
}
```

使用建议：

- **存储/传输**：无时区字段保持 UTC Location，并以 `LayoutDateTime` 等固定布局
  序列化，不要调用 `InLocation` 或 `Local()`。
- **展示**：需要按用户时区展示时，先明确该值是无时区语义（例如按业务时区
  解释为某个真实时区的墙钟），再显式构造带 Location 的时间；不要把无时区
  时间直接当作 UTC 瞬间做跨时区换算。
- **比较**：同一无时区语义的时间可直接 `Equal`/比较；不同无时区来源（一个用
  `NewWithoutZone`、一个用 `WithoutZone`）只要墙钟字段一致即相等。
- **解析边界**：`ParseWithoutZone` 拒绝带时区的输入，避免静默丢弃偏移导致
  8 小时误差；需要同时接受两种输入时先用 `Parse` 再按业务规则处理。
- **零值**：`time.Time{}` 的 Location 为 UTC，`IsWithoutZone` 返回 true；业务
  是否接受零值需自行校验。

## 使用示例

```go
package main

import (
    "fmt"
    "time"

    "kratos-wsx-layout/internal/pkg/timeutil"
)

func main() {
    start, err := timeutil.Parse("2026-12-19")
    if err != nil {
        panic(err)
    }
    fmt.Println(start.Format(time.RFC3339))           // 2026-12-19T00:00:00Z
    fmt.Println(timeutil.EndOfDay(start).UTC())       // 2026-12-19 23:59:59.999999999 +0000 UTC

    ts, err := timeutil.Parse("2026-12-19T08:30:45.123+08:00")
    if err != nil {
        panic(err)
    }
    local, err := timeutil.InLocation(ts, "Asia/Shanghai")
    if err != nil {
        panic(err)
    }
    fmt.Println(timeutil.FormatDateTimeMillis(local)) // 2026-12-19 08:30:45.123
    fmt.Println(timeutil.ToUnixMillis(local))

    if timeutil.IsSameDay(ts, local) {
        fmt.Println("same calendar day")
    }
}
```

## 错误语义

| Sentinel | 触发场景 |
|---|---|
| `ErrEmptyValue` | `Parse`/`ParseInLocation` 收到空字符串或仅空白字符串 |
| `ErrInvalidValue` | 所有支持的布局解析均失败（`errors.Is` 可匹配，错误消息包含输入值） |
| `ErrEmptyLocation` | `LoadLocation`/`InLocation` 收到空时区名称 |
| `ErrZonedValue` | `ParseWithoutZone` 收到带时区的 RFC3339 字符串 |

`LoadLocation` 对非法 IANA 名称返回 `time.LoadLocation` 的原始错误（通常为 `time: unknown time zone ...`）。

## 测试

包内测试覆盖：

- 全部支持布局的解析、空白裁剪、带时区与无时区行为、nil/自定义 Location；
- 全部格式化辅助；
- 周日/周一、普通年与闰年 2 月、非零时区下的日/周/月边界；
- 同日判断、Unix 秒/毫秒互转与负数时间戳；
- 无时区转换/初始化/解析（含墙上时钟保持、UTC Location、拒绝带时区输入）；
- `LoadLocation`/`InLocation` 的 UTC/Local/空名称/非法名称错误路径。

运行：

```bash
go test -race -cover ./internal/pkg/timeutil/...
```

## 注意事项与限制

- 无时区字符串一律按 UTC 或显式 Location 解析，不会自动推断系统本地时区；需要本地时区时请显式传入 `time.Local`。
- 支持的时间格式固定为上述布局，不支持可变格式或自定义解析器；如有额外格式，请先调用标准库解析后使用本包的格式化/边界函数。
- 自然周边界以周一为一周开始，不提供周日或可配置周起始日的变体。
- 无时区时间以 UTC Location 作为规范表示，但 Go 无法区分“真实 UTC 瞬间”和
  “无时区墙钟”；`IsWithoutZone` 只能校验 Location，不能证明业务语义。跨系统
  交换时应明确约定字段无时区并使用固定布局序列化。
- `ParseWithoutZone` 只接受固定的无时区布局；需要其他布局时请自行解析后调用
  `WithoutZone`。
- `EndOfDay`/`EndOfWeek`/`EndOfMonth` 返回最后一纳秒；与仅支持秒精度的存储交互时，请按业务约定使用 `StartOfDay(t).AddDate(0,0,1)` 做半开区间查询，避免纳秒精度被数据库截断。
- `IsSameDay` 直接比较各自时区的年月日，不做时区归一化；比较不同时区的同一瞬间时请先 `InLocation` 到统一时区。
- `FromUnixMillis`/`FromUnixSeconds` 固定返回 UTC；展示给用户前按需 `InLocation`。
