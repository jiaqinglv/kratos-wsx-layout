package configx

import (
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"

	kratosconfig "github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
)

// envCompoundKeys 列出配置中使用下划线连接的多词字段名，用于把环境变量名
// （例如 KRATOS_LOG_ADD_SOURCE）无歧义地映射为配置路径（log.add_source）。
var envCompoundKeys = func() map[string]struct{} {
	keys := []string{
		"add_source",
		"redact_keys",
		"sample_ratio",
		"slow_threshold",
		"max_size_mb",
		"max_backups",
		"max_age_days",
		"pre_alloc",
		"max_blocking_tasks",
		"leader_lock_enabled",
		"lock_ttl",
		"max_retries",
		"retry_backoff",
		"session_enabled",
		"session_ttl",
		"introspection_endpoint",
		"client_id",
		"client_secret",
		"allowed_origins",
		"allowed_methods",
		"allowed_headers",
		"allow_credentials",
		"trusted_proxies",
		"max_age",
		"request_id",
		"propagated_prefixes",
		"strip_headers",
		"rate_limit",
		"breaker_enabled",
		"breaker_threshold",
		"breaker_timeout",
		"user_agent",
		"dns_name",
		"dns_port",
		"refresh_interval",
		"negative_ttl",
		"dead_letter_topic",
		"max_idle_conns",
		"max_open_conns",
		"conn_max_lifetime",
		"conn_max_idle_time",
		"read_timeout",
		"write_timeout",
		"pool_size",
		"epoch_millis",
	}
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}()

type envSource struct {
	prefixes []string
}

var envJSONMarshal = json.Marshal

// EnvSource 创建读取进程环境变量并映射为嵌套配置的配置源。prefixes 与
// Kratos env.NewSource 语义一致：只接受以 prefix+"_" 开头的变量（prefix 也可
// 省略以读取全部变量），去掉前缀后按配置路径映射，例如 KRATOS_LOG_LEVEL
// 映射为 log.level，KRATOS_LOG_ADD_SOURCE 映射为 log.add_source。
// 值会被转换为原生类型（bool）并以 JSON 格式交给配置解码器，避免 []byte
// 值在扫描阶段被 base64 编码或无法解析。
func EnvSource(prefixes ...string) kratosconfig.Source {
	return &envSource{prefixes: append([]string(nil), prefixes...)}
}

func (e *envSource) Load() ([]*kratosconfig.KeyValue, error) {
	values := envValues(os.Environ(), e.prefixes)
	if len(values) == 0 {
		return nil, nil
	}
	data, err := envJSONMarshal(values)
	if err != nil {
		return nil, err
	}
	return []*kratosconfig.KeyValue{{
		Key:    "kratos-env",
		Format: "json",
		Value:  data,
	}}, nil
}

func (e *envSource) Watch() (kratosconfig.Watcher, error) {
	return env.NewWatcher()
}

type envEntry struct {
	key   string
	raw   string
	path  []string
	depth int
}

func envValues(environ, prefixes []string) map[string]any {
	result := make(map[string]any)
	entries := make([]envEntry, 0, len(environ))
	for _, item := range environ {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" {
			continue
		}
		if len(prefixes) > 0 {
			prefix, matched := matchEnvPrefix(prefixes, key)
			if !matched || key == prefix {
				continue
			}
			key = strings.TrimPrefix(key, prefix)
			key = strings.TrimPrefix(key, "_")
		}
		if key == "" {
			continue
		}
		path := envKeyToPath(key)
		if len(path) == 0 {
			continue
		}
		entries = append(entries, envEntry{key: key, raw: value, path: path, depth: len(path)})
	}
	// 按路径深度升序应用，使更具体的路径（如 KRATOS_LOG_LEVEL）稳定覆盖
	// 较浅的标量路径（如 KRATOS_LOG），结果不依赖环境变量顺序。
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].depth != entries[j].depth {
			return entries[i].depth < entries[j].depth
		}
		pi := strings.Join(entries[i].path, "\x00")
		pj := strings.Join(entries[j].path, "\x00")
		if pi != pj {
			return pi < pj
		}
		if entries[i].key != entries[j].key {
			return entries[i].key < entries[j].key
		}
		return entries[i].raw < entries[j].raw
	})
	for _, entry := range entries {
		insertPath(result, entry.path, parseEnvValue(entry.raw))
	}
	return result
}

func matchEnvPrefix(prefixes []string, key string) (string, bool) {
	for _, prefix := range prefixes {
		if prefix == "" {
			return "", true
		}
		if strings.HasPrefix(key, prefix+"_") {
			return prefix, true
		}
	}
	return "", false
}

func parseEnvValue(value string) any {
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var decoded any
		if err := json.Unmarshal([]byte(trimmed), &decoded); err == nil {
			return decoded
		}
	}
	switch {
	case strings.EqualFold(value, "true"):
		return true
	case strings.EqualFold(value, "false"):
		return false
	case !strings.Contains(value, "."):
		if i, err := strconv.ParseInt(value, 10, 64); err == nil && strconv.FormatInt(i, 10) == value {
			return i
		}
	default:
		if f, err := strconv.ParseFloat(value, 64); err == nil && strconv.FormatFloat(f, 'f', -1, 64) == value {
			return f
		}
	}
	return value
}

func insertPath(root map[string]any, path []string, value any) {
	current := root
	for i, part := range path {
		if i == len(path)-1 {
			current[part] = value
			return
		}
		next, ok := current[part].(map[string]any)
		if !ok {
			next = make(map[string]any)
			current[part] = next
		}
		current = next
	}
}

// envKeyToPath 将环境变量后缀转换为配置路径分段。支持以 "." 显式分隔，
// 同时基于已知复合字段名合并连续的下划线分段，其余下划线作为路径分隔符。
func envKeyToPath(key string) []string {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" {
		return nil
	}
	var path []string
	for _, part := range strings.Split(key, ".") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		tokens := strings.Split(part, "_")
		for i := 0; i < len(tokens); {
			if tokens[i] == "" {
				i++
				continue
			}
			matched := 0
			for end := len(tokens); end > i; end-- {
				candidate := strings.Join(tokens[i:end], "_")
				if _, ok := envCompoundKeys[candidate]; ok {
					path = append(path, candidate)
					matched = end - i
					break
				}
			}
			if matched > 0 {
				i += matched
				continue
			}
			path = append(path, tokens[i])
			i++
		}
	}
	return path
}

// WithEnvPriority 包装配置源，使指定前缀的环境变量在所有来源（包括本地文件
// 覆盖和远端来源）之后生效，并在文件 watch 重载时重新应用，保持 KRATOS_*
// 最高优先级语义。
func WithEnvPriority(sources []kratosconfig.Source, prefixes ...string) []kratosconfig.Source {
	envSrc := EnvSource(prefixes...)
	if len(sources) == 0 {
		return []kratosconfig.Source{envSrc}
	}
	wrapped := make([]kratosconfig.Source, 0, len(sources))
	for _, source := range sources {
		wrapped = append(wrapped, &envPrioritySource{base: source, env: envSrc})
	}
	return wrapped
}

type envPrioritySource struct {
	base kratosconfig.Source
	env  kratosconfig.Source
}

func (s *envPrioritySource) Load() ([]*kratosconfig.KeyValue, error) {
	baseKVs, err := s.base.Load()
	if err != nil {
		return nil, err
	}
	envKVs, err := s.env.Load()
	if err != nil {
		return nil, err
	}
	return append(baseKVs, envKVs...), nil
}

func (s *envPrioritySource) Watch() (kratosconfig.Watcher, error) {
	baseWatcher, err := s.base.Watch()
	if err != nil {
		return nil, err
	}
	if baseWatcher == nil {
		return nil, nil
	}
	return &envPriorityWatcher{base: baseWatcher, env: s.env}, nil
}

type envPriorityWatcher struct {
	base kratosconfig.Watcher
	env  kratosconfig.Source
}

func (w *envPriorityWatcher) Next() ([]*kratosconfig.KeyValue, error) {
	baseKVs, err := w.base.Next()
	if err != nil {
		return nil, err
	}
	envKVs, err := w.env.Load()
	if err != nil {
		return nil, err
	}
	return append(baseKVs, envKVs...), nil
}

func (w *envPriorityWatcher) Stop() error {
	return w.base.Stop()
}
