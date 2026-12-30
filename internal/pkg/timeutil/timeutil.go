// Package timeutil 提供常用的时间解析、格式化、边界计算与时区转换辅助函数。
//
// 所有没有显式时区的解析默认使用 UTC（Parse）或调用方指定的 Location
// （ParseInLocation），避免依赖进程本地时区导致行为随部署环境变化。
package timeutil

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// LayoutDate 是日期格式（YYYY-MM-DD）。
	LayoutDate = "2006-01-02"
	// LayoutDateTime 是秒级日期时间格式（YYYY-MM-DD HH:MM:SS）。
	LayoutDateTime = "2006-01-02 15:04:05"
	// LayoutDateTimeMillis 是毫秒级日期时间格式（YYYY-MM-DD HH:MM:SS.mmm）。
	LayoutDateTimeMillis = "2006-01-02 15:04:05.000"
)

var (
	// ErrEmptyValue 表示待解析的时间字符串为空。
	ErrEmptyValue = errors.New("timeutil: time value is empty")
	// ErrInvalidValue 表示时间字符串不匹配任何支持的格式。
	ErrInvalidValue = errors.New("timeutil: invalid time value")
	// ErrEmptyLocation 表示时区名称为空。
	ErrEmptyLocation = errors.New("timeutil: location name is empty")
	// ErrZonedValue 表示无时区解析收到了携带时区的时间字符串。
	ErrZonedValue = errors.New("timeutil: expected zone-less time value")

	zoneLayouts = []string{time.RFC3339Nano, time.RFC3339}
)

// Parse 按 UTC 解析常见时间格式，支持 RFC3339/RFC3339Nano 以及
// YYYY-MM-DD[ HH:MM:SS[.mmm]]。带时区的格式保留其偏移，不带时区的格式按 UTC。
func Parse(value string) (time.Time, error) {
	return ParseInLocation(value, time.UTC)
}

// ParseInLocation 与 Parse 类似，但不带时区的格式使用 loc 解析；loc 为 nil 时使用 UTC。
func ParseInLocation(value string, loc *time.Location) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, ErrEmptyValue
	}
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range zoneLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, nil
		}
	}
	if parsed, ok := parseLocal(value, loc); ok {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("%w: %q", ErrInvalidValue, value)
}

// parseLocal 只接受固定宽度的本地格式，显式校验毫秒为 "." 后恰好三位数字，
// 避免 Go time.Parse 对小数秒长度和逗号分隔符的宽容超集。
func parseLocal(value string, loc *time.Location) (time.Time, bool) {
	var layout string
	switch len(value) {
	case len(LayoutDate):
		layout = LayoutDate
	case len(LayoutDateTime):
		layout = LayoutDateTime
	case len(LayoutDateTimeMillis):
		if value[len(LayoutDateTime)] != '.' || !allDigits(value[len(LayoutDateTime)+1:]) {
			return time.Time{}, false
		}
		layout = LayoutDateTimeMillis
	default:
		return time.Time{}, false
	}
	parsed, err := time.ParseInLocation(layout, value, loc)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func allDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

// FormatDate 使用 LayoutDate 格式化时间。
func FormatDate(t time.Time) string { return t.Format(LayoutDate) }

// FormatDateTime 使用 LayoutDateTime 格式化时间。
func FormatDateTime(t time.Time) string { return t.Format(LayoutDateTime) }

// FormatDateTimeMillis 使用 LayoutDateTimeMillis 格式化时间。
func FormatDateTimeMillis(t time.Time) string { return t.Format(LayoutDateTimeMillis) }

// FormatRFC3339 使用 RFC3339 格式化时间。
func FormatRFC3339(t time.Time) string { return t.Format(time.RFC3339) }

// FormatRFC3339Nano 使用 RFC3339Nano 格式化时间。
func FormatRFC3339Nano(t time.Time) string { return t.Format(time.RFC3339Nano) }

// WithoutZone 将 t 转换为无时区语义的时间：保留其墙上时钟的年/月/日/时分秒/
// 纳秒，丢弃原时区并以 UTC 作为规范 Location。它不是时间点换算（不会改变
// 墙上时钟），而是用于表示不携带时区的日期时间（如数据库 timestamp without
// time zone、纯日期字符串）。
func WithoutZone(t time.Time) time.Time {
	year, month, day := t.Date()
	hour, minute, second := t.Clock()
	return time.Date(year, month, day, hour, minute, second, t.Nanosecond(), time.UTC)
}

// NewWithoutZone 按给定字段初始化一个无时区时间，并以 UTC 作为规范 Location。
// 字段超出常规范围时遵循 time.Date 的归一化规则。
func NewWithoutZone(year int, month time.Month, day, hour, minute, second, nanosecond int) time.Time {
	return time.Date(year, month, day, hour, minute, second, nanosecond, time.UTC)
}

// ParseWithoutZone 只解析不带时区的格式（YYYY-MM-DD、YYYY-MM-DD HH:MM:SS、
// YYYY-MM-DD HH:MM:SS.mmm），并返回 UTC Location 的无时区时间。
// 携带时区的 RFC3339 字符串返回 ErrZonedValue，而不是静默丢弃偏移。
func ParseWithoutZone(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, ErrEmptyValue
	}
	for _, layout := range zoneLayouts {
		if _, err := time.Parse(layout, value); err == nil {
			return time.Time{}, fmt.Errorf("%w: %q", ErrZonedValue, value)
		}
	}
	if parsed, ok := parseLocal(value, time.UTC); ok {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("%w: %q", ErrInvalidValue, value)
}

// IsWithoutZone 报告 t 是否使用本包规范的无时区表示（UTC Location）。
// 注意真实 UTC 时间点同样满足该判断；无时区语义应由写入/解析路径保证。
func IsWithoutZone(t time.Time) bool {
	return t.Location() == time.UTC
}

// StartOfDay 返回 t 所在自然日的 00:00:00（保持 t 的时区）。
func StartOfDay(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
}

// EndOfDay 返回 t 所在自然日的最后一纳秒。
func EndOfDay(t time.Time) time.Time {
	return StartOfDay(t).AddDate(0, 0, 1).Add(-time.Nanosecond)
}

// StartOfWeek 返回 t 所在自然周的周一 00:00:00（保持 t 的时区）。
func StartOfWeek(t time.Time) time.Time {
	day := StartOfDay(t)
	offset := (int(day.Weekday()) + 6) % 7
	return day.AddDate(0, 0, -offset)
}

// EndOfWeek 返回 t 所在自然周周日的最后一纳秒。
func EndOfWeek(t time.Time) time.Time {
	return StartOfWeek(t).AddDate(0, 0, 7).Add(-time.Nanosecond)
}

// StartOfMonth 返回 t 所在自然月 1 日 00:00:00（保持 t 的时区）。
func StartOfMonth(t time.Time) time.Time {
	year, month, _ := t.Date()
	return time.Date(year, month, 1, 0, 0, 0, 0, t.Location())
}

// EndOfMonth 返回 t 所在自然月最后一天的最后一纳秒。
func EndOfMonth(t time.Time) time.Time {
	return StartOfMonth(t).AddDate(0, 1, 0).Add(-time.Nanosecond)
}

// IsSameDay 报告两个时间是否处于同一自然日（按各自时区的年月日比较）。
func IsSameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// ToUnixMillis 返回 Unix 毫秒时间戳。
func ToUnixMillis(t time.Time) int64 { return t.UnixMilli() }

// FromUnixMillis 将 Unix 毫秒时间戳转换为 UTC 时间。
func FromUnixMillis(milliseconds int64) time.Time {
	return time.UnixMilli(milliseconds).UTC()
}

// ToUnixSeconds 返回 Unix 秒时间戳。
func ToUnixSeconds(t time.Time) int64 { return t.Unix() }

// FromUnixSeconds 将 Unix 秒时间戳转换为 UTC 时间。
func FromUnixSeconds(seconds int64) time.Time {
	return time.Unix(seconds, 0).UTC()
}

// LoadLocation 解析时区名称：忽略首尾空白，支持 utc/local（大小写不敏感）及 IANA 名称。
func LoadLocation(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrEmptyLocation
	}
	switch strings.ToLower(name) {
	case "utc":
		return time.UTC, nil
	case "local":
		return time.Local, nil
	default:
		return time.LoadLocation(name)
	}
}

// InLocation 将时间转换到指定时区；时区解析失败时返回错误。
func InLocation(t time.Time, name string) (time.Time, error) {
	location, err := LoadLocation(name)
	if err != nil {
		return time.Time{}, err
	}
	return t.In(location), nil
}
