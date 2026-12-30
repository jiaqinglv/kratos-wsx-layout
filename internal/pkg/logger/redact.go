package logger

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"unicode"
)

var defaultSensitiveKeys = []string{
	"password",
	"passwd",
	"token",
	"secret",
	"authorization",
	"cookie",
	"api_key",
	"apikey",
}

var sensitiveValuePattern = regexp.MustCompile(`(?i)(["']?\b(?:password|passwd|token|secret|authorization|cookie|set-cookie|api[_-]?key)["']?)(\s*[=:]\s*)("[^"]*"|Bearer\s+[^,;]+|Basic\s+[^,;]+|[^,;\r\n]+(?:;\s*[^,;\r\n]*)*)`)

var quotedSensitivePattern = regexp.MustCompile(`(?i)("(?:[^"]*)(?:password|passwd|token|secret|authorization|cookie|api[_-]?key)"\s*:\s*)("[^"]*"|[^\s,;}]+)`)

// RedactString 对字符串中形如 password=xxx、password:"xxx" 或 JSON 键值
// 形式的敏感片段进行脱敏。
func RedactString(s string) string {
	s = sensitiveValuePattern.ReplaceAllString(s, "${1}${2}[REDACTED]")
	return quotedSensitivePattern.ReplaceAllString(s, "${1}[REDACTED]")
}

func normalizeRedactKey(key string) string {
	lower := strings.ToLower(strings.TrimSpace(key))
	lower = strings.ReplaceAll(lower, "-", "_")
	return strings.ReplaceAll(lower, ".", "_")
}

func camelToSnakeKey(key string) string {
	runes := []rune(strings.TrimSpace(key))
	var b strings.Builder
	b.Grow(len(key) + 4)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) && !unicode.IsUpper(runes[i-1]) {
			b.WriteByte('_')
		}
		b.WriteRune(r)
	}
	return normalizeRedactKey(b.String())
}

func redactAttr(extraKeys []string) func([]string, slog.Attr) slog.Attr {
	keys := make([]string, 0, len(defaultSensitiveKeys)+len(extraKeys))
	keys = append(keys, defaultSensitiveKeys...)
	for _, k := range extraKeys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k != "" {
			keys = append(keys, k)
		}
	}
	isSensitive := func(key string) bool {
		normalized := normalizeRedactKey(key)
		snake := camelToSnakeKey(key)
		for _, k := range keys {
			keyName := normalizeRedactKey(k)
			if normalized == keyName || strings.HasSuffix(normalized, "_"+keyName) {
				return true
			}
			if snake != normalized && (snake == keyName || strings.HasSuffix(snake, "_"+keyName)) {
				return true
			}
		}
		return false
	}
	return func(_ []string, a slog.Attr) slog.Attr {
		if isSensitive(a.Key) {
			return slog.String(a.Key, "[REDACTED]")
		}
		if a.Value.Kind() == slog.KindString {
			if redacted := RedactString(a.Value.String()); redacted != a.Value.String() {
				return slog.String(a.Key, redacted)
			}
		}
		if a.Value.Kind() == slog.KindAny {
			raw := fmt.Sprint(a.Value.Any())
			if redacted := RedactString(raw); redacted != raw {
				return slog.String(a.Key, redacted)
			}
		}
		return a
	}
}
