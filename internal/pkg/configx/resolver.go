package configx

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// escapeSentinel 在解析轮次之间保护 `$${` 转义结果，避免下一轮把它当作
// 占位符再次展开；收敛完成后统一还原为字面量 `${`。
const escapeSentinel = "\x00configx-escaped-open\x00"

// escapeStateKey 是配置 map 内部的隐藏状态键，用于保存本次配置中由
// `$${...}` 转义产生的字面量。状态随配置 map 一起被 Kratos 深拷贝与热更新，
// 不会在进程级累积，也不会污染其他配置实例。
const escapeStateKey = "\x00configx-escaped-literals\x00"

type escapeState struct {
	literals map[string]struct{}
}

func newEscapeState() *escapeState {
	return &escapeState{literals: make(map[string]struct{})}
}

func (s *escapeState) isEscaped(value string) bool {
	if value == "" {
		return false
	}
	_, ok := s.literals[value]
	return ok
}

func (s *escapeState) remember(value string) {
	if value != "" {
		s.literals[value] = struct{}{}
	}
}

func loadEscapeState(input map[string]any) *escapeState {
	state := newEscapeState()
	raw, ok := input[escapeStateKey]
	if !ok {
		return state
	}
	delete(input, escapeStateKey)
	encoded, ok := raw.(string)
	if !ok || encoded == "" {
		return state
	}
	var list []string
	if err := json.Unmarshal([]byte(encoded), &list); err != nil {
		return state
	}
	for _, item := range list {
		state.remember(item)
	}
	return state
}

func pruneEscapeState(input map[string]any, state *escapeState) {
	if len(state.literals) == 0 {
		return
	}
	present := make(map[string]struct{}, len(state.literals))
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case string:
			for literal := range state.literals {
				if strings.Contains(typed, literal) {
					present[literal] = struct{}{}
				}
			}
		case map[string]any:
			for key, item := range typed {
				if key == escapeStateKey {
					continue
				}
				walk(item)
			}
		case []any:
			for _, item := range typed {
				walk(item)
			}
		}
	}
	walk(input)
	state.literals = present
}

func storeEscapeState(input map[string]any, state *escapeState) {
	pruneEscapeState(input, state)
	if len(state.literals) == 0 {
		delete(input, escapeStateKey)
		return
	}
	list := make([]string, 0, len(state.literals))
	for literal := range state.literals {
		list = append(list, literal)
	}
	sort.Strings(list)
	data, _ := json.Marshal(list)
	input[escapeStateKey] = string(data)
}

// Resolver 解析配置中的 ${KEY:default} 占位符：优先读取同一份配置中的键，
// 其次读取进程环境变量，最后使用默认值。
//
// 语义约定：
//   - 缺失且没有默认值时返回 error，不再静默替换为空串；
//   - `$${...}` 转义为字面量 `${...}`，不会继续展开；
//   - 整段值仅为单个占位符时，配置键本身保留其原始类型；环境变量覆盖值
//     仅在默认值显式呈现 bool/int/float/引号字符串类型时才按该类型转换，
//     默认值为普通字符串或无默认值时保持字符串，避免 "00123" 等数字样式
//     字符串被意外强转。
func Resolver(input map[string]any) error {
	state := loadEscapeState(input)
	// 配置键引用可能指向尚未展开的占位符，反复解析直到稳定以消除
	// map 遍历顺序带来的不确定性；病态自引用扩展必须报错而不是静默截断。
	for i := 0; i < 10; i++ {
		changed, err := resolveMap(input, input, state)
		if err != nil {
			return err
		}
		if !changed {
			if residual, ok := findResidualPlaceholderState(input, state); ok {
				return fmt.Errorf("config: unresolved placeholder or cyclic reference %q", residual)
			}
			unescapeMap(input, state)
			storeEscapeState(input, state)
			return nil
		}
	}
	return errors.New("config: placeholder resolution did not converge")
}

func resolveMap(root, input map[string]any, state *escapeState) (bool, error) {
	changed := false
	for k, v := range input {
		next, valueChanged, err := resolveValue(root, v, state)
		if err != nil {
			return false, err
		}
		if valueChanged {
			input[k] = next
			changed = true
		}
	}
	return changed, nil
}

func resolveList(root map[string]any, list []any, state *escapeState) (bool, error) {
	changed := false
	for i, item := range list {
		next, itemChanged, err := resolveValue(root, item, state)
		if err != nil {
			return false, err
		}
		if itemChanged {
			list[i] = next
			changed = true
		}
	}
	return changed, nil
}

func resolveValue(root map[string]any, value any, state *escapeState) (any, bool, error) {
	switch typed := value.(type) {
	case []byte:
		next, err := expandValueState(string(typed), root, state)
		if err != nil {
			return nil, false, err
		}
		return next, true, nil
	case string:
		next, err := expandValueState(typed, root, state)
		if err != nil {
			return nil, false, err
		}
		return next, next != typed, nil
	case map[string]any:
		changed, err := resolveMap(root, typed, state)
		return typed, changed, err
	case []any:
		changed, err := resolveList(root, typed, state)
		return typed, changed, err
	default:
		return value, false, nil
	}
}

func expandValue(s string, root map[string]any) (any, error) {
	return expandValueState(s, root, newEscapeState())
}

func expandValueState(s string, root map[string]any, state *escapeState) (any, error) {
	if state.isEscaped(s) {
		return s, nil
	}
	if strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && strings.Count(s, "${") == 1 {
		inner := s[2 : len(s)-1]
		if !strings.Contains(inner, "}") {
			return resolveKey(inner, root)
		}
	}
	return expandStringState(s, root, state)
}

func expandString(s string, root map[string]any) (string, error) {
	return expandStringState(s, root, newEscapeState())
}

func expandStringState(s string, root map[string]any, state *escapeState) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") {
			b.WriteString(escapeSentinel)
			i += 3
			continue
		}
		if strings.HasPrefix(s[i:], "${") {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				b.WriteString(s[i:])
				break
			}
			candidate := s[i : i+2+end+1]
			if state.isEscaped(candidate) {
				b.WriteString(candidate)
				i += 2 + end + 1
				continue
			}
			inner := s[i+2 : i+2+end]
			value, err := resolveKey(inner, root)
			if err != nil {
				return "", err
			}
			b.WriteString(stringify(value))
			i += 2 + end + 1
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), nil
}

func resolveKey(expression string, root map[string]any) (any, error) {
	key, fallback, hasDefault := strings.Cut(expression, ":")
	key = strings.TrimSpace(key)
	if raw, ok := lookupRaw(root, key); ok {
		return normalizeConfigValue(raw), nil
	}
	if value, ok := os.LookupEnv(key); ok {
		if hasDefault {
			return convertWithHint(value, fallback)
		}
		return value, nil
	}
	if hasDefault {
		return convertType(fallback), nil
	}
	return nil, fmt.Errorf("config: unresolved placeholder %q: no config value, environment variable, or default", key)
}

func normalizeConfigValue(value any) any {
	if value == nil {
		return ""
	}
	switch value.(type) {
	case string, bool, int, int64, float64:
		return value
	case []byte:
		return string(value.([]byte))
	default:
		return toString(value)
	}
}

func stringify(value any) string {
	if value == nil {
		return ""
	}
	if s, ok := value.(string); ok {
		return s
	}
	return toString(value)
}

func lookupRaw(root map[string]any, path string) (any, bool) {
	parts := strings.Split(strings.TrimSpace(path), ".")
	var current any = root
	for _, part := range parts {
		next, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = next[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func lookup(root map[string]any, path string) (string, bool) {
	value, ok := lookupRaw(root, path)
	if !ok {
		return "", false
	}
	if value == nil {
		return "", true
	}
	return toString(value), true
}

func toString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case []byte:
		return string(typed)
	default:
		return ""
	}
}

// convertWithHint 根据默认值的显式类型转换环境变量覆盖值。默认值为普通
// 字符串时不做类型转换。
func convertWithHint(value, fallback string) (any, error) {
	switch convertType(fallback).(type) {
	case bool:
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return nil, fmt.Errorf("config: placeholder value %q is not a valid bool: %w", value, err)
		}
		return parsed, nil
	case int64:
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("config: placeholder value %q is not a valid int: %w", value, err)
		}
		return parsed, nil
	case float64:
		parsed, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return nil, fmt.Errorf("config: placeholder value %q is not a valid float: %w", value, err)
		}
		return parsed, nil
	default:
		return value, nil
	}
}

func convertType(input string) any {
	if strings.HasPrefix(input, "\"") && strings.HasSuffix(input, "\"") {
		return strings.Trim(input, "\"")
	}
	if input == "true" || input == "false" {
		return input == "true"
	}
	if strings.Contains(input, ".") {
		if f, err := strconv.ParseFloat(input, 64); err == nil && strconv.FormatFloat(f, 'f', -1, 64) == input {
			return f
		}
	}
	if i, err := strconv.ParseInt(input, 10, 64); err == nil && strconv.FormatInt(i, 10) == input {
		return i
	}
	return input
}

func unescapeMap(input map[string]any, state *escapeState) {
	for k, v := range input {
		input[k] = unescapeValue(v, state)
	}
}

func unescapeValue(value any, state *escapeState) any {
	switch typed := value.(type) {
	case string:
		if strings.Contains(typed, escapeSentinel) {
			final := strings.ReplaceAll(typed, escapeSentinel, "${")
			recordEscapedCandidates(final, state)
			return final
		}
		return typed
	case map[string]any:
		unescapeMap(typed, state)
		return typed
	case []any:
		for i, item := range typed {
			typed[i] = unescapeValue(item, state)
		}
		return typed
	default:
		return value
	}
}

// recordEscapedCandidates 记录最终字符串中由 `$${...}` 产生的字面量占位符，
// 使同一配置 map 在热更新重解析时保持幂等。
func recordEscapedCandidates(s string, state *escapeState) {
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "${") {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return
			}
			candidate := s[i : i+2+end+1]
			state.remember(candidate)
			i += 2 + end + 1
			continue
		}
		i++
	}
}

func findResidualPlaceholder(value any) (string, bool) {
	return findResidualPlaceholderState(value, newEscapeState())
}

func findResidualPlaceholderState(value any, state *escapeState) (string, bool) {
	switch typed := value.(type) {
	case string:
		return findResidualInStringState(typed, state)
	case map[string]any:
		for _, item := range typed {
			if residual, ok := findResidualPlaceholderState(item, state); ok {
				return residual, true
			}
		}
	case []any:
		for _, item := range typed {
			if residual, ok := findResidualPlaceholderState(item, state); ok {
				return residual, true
			}
		}
	}
	return "", false
}

func findResidualInString(s string) (string, bool) {
	return findResidualInStringState(s, newEscapeState())
}

func findResidualInStringState(s string, state *escapeState) (string, bool) {
	if state.isEscaped(s) {
		return "", false
	}
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") {
			i += 3
			continue
		}
		if strings.HasPrefix(s[i:], "${") {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", false
			}
			candidate := s[i : i+2+end+1]
			if !state.isEscaped(candidate) {
				return candidate, true
			}
			i += 2 + end + 1
			continue
		}
		i++
	}
	return "", false
}
