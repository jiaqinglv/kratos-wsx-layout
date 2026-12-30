// Package configx 根据运行环境选择配置文件。
package configx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	kratosconfig "github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/file"
)

// DefaultEnv 是未指定环境时使用的默认值。
const DefaultEnv = "dev"

// Options 允许扩展默认环境集合。
type Options struct {
	DefaultEnv    string
	SupportedEnvs []string
}

func defaultOptions() Options {
	return Options{
		DefaultEnv:    DefaultEnv,
		SupportedEnvs: []string{"dev", "test", "prod"},
	}
}

func (o Options) normalized() Options {
	def := o.DefaultEnv
	if strings.TrimSpace(def) == "" {
		def = DefaultEnv
	}
	envs := o.SupportedEnvs
	if len(envs) == 0 {
		envs = []string{"dev", "test", "prod"}
	}
	return Options{DefaultEnv: def, SupportedEnvs: envs}
}

func (o Options) normalizeEnv(env string) (string, error) {
	o = o.normalized()
	env = strings.TrimSpace(env)
	if env == "" {
		env = strings.TrimSpace(o.DefaultEnv)
	}
	env = strings.ToLower(env)
	for _, supported := range o.SupportedEnvs {
		if strings.EqualFold(strings.TrimSpace(supported), env) {
			return env, nil
		}
	}
	return "", fmt.Errorf("config: unsupported environment %q (want %s)", env, strings.Join(o.SupportedEnvs, ", "))
}

// NormalizeEnv 校验并归一化环境名称。
func NormalizeEnv(env string) (string, error) {
	return defaultOptions().normalizeEnv(env)
}

// NormalizeEnvWith 使用自定义环境集合校验并归一化环境名称。
func NormalizeEnvWith(env string, opts Options) (string, error) {
	return opts.normalizeEnv(env)
}

// Sources 返回指定 path 和 env 的文件配置源。path 为目录时必须包含共享的
// config.yaml 和 config.<env>.yaml 覆盖文件；覆盖文件最后加载，用于覆盖共享
// 默认值。path 为单个文件时，直接使用该文件。
func Sources(path, env string) ([]kratosconfig.Source, error) {
	return SourcesWithOptions(path, env, Options{})
}

// SourcesWithOptions 支持自定义环境集合与额外配置源（例如远端配置中心）。
func SourcesWithOptions(path, env string, opts Options, extra ...kratosconfig.Source) ([]kratosconfig.Source, error) {
	env, err := opts.normalizeEnv(env)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("config: stat %q: %w", path, err)
	}
	var sources []kratosconfig.Source
	if !info.IsDir() {
		sources = append(sources, file.NewSource(path))
	} else {
		base := filepath.Join(path, "config.yaml")
		if _, err := os.Stat(base); err != nil {
			return nil, fmt.Errorf("config: shared config: %w", err)
		}
		overlay := filepath.Join(path, "config."+env+".yaml")
		if _, err := os.Stat(overlay); err != nil {
			return nil, fmt.Errorf("config: %s overlay: %w", env, err)
		}
		sources = append(sources,
			file.NewSource(base),
			file.NewSource(overlay),
		)
	}
	// 额外来源在本地文件之后加载，用于远端配置中心覆盖本地默认值。
	sources = append(sources, extra...)
	return sources, nil
}
