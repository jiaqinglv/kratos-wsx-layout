// Package logger 封装 slog 和 Kratos 日志选项，确保所有组件使用统一的结构化
// 日志配置。
package logger

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	kratoslog "github.com/go-kratos/kratos/v3/log"
)

// Options 配置应用 Logger。
type Options struct {
	// Level 为 debug、info、warn 或 error，默认 info。
	Level string
	// Format 为 text 或 json，默认 text。
	Format string
	// AddSource 控制是否记录调用方文件和行号。
	AddSource bool
	// Writer 接收日志输出，默认 os.Stdout。
	Writer io.Writer
	// Redact 启用敏感字段脱敏。
	Redact bool
	// RedactKeys 追加需要脱敏的字段名。
	RedactKeys []string
	// SampleRatio 控制低于 warn 级别的日志采样比例；不在 (0,1) 内时不采样。
	SampleRatio float64
	// SlowThreshold 是慢请求阈值，请求日志 middleware 使用。
	SlowThreshold time.Duration
	// File 配置文件输出与轮转。
	File *FileOptions
	// Remote 配置 HTTP 远程投递。
	Remote *RemoteOptions
}

// FileOptions 配置文件输出与轮转。
type FileOptions struct {
	Path       string
	MaxSizeMB  int
	MaxBackups int
	MaxAgeDays int
	Compress   bool
}

// RemoteOptions 配置通过 HTTP POST JSON Lines 投递日志。
type RemoteOptions struct {
	Endpoint string
	Insecure bool
	Headers  map[string]string
	Timeout  time.Duration
}

// New 使用给定选项构建 *slog.Logger。自动附加请求上下文中的 Trace 属性和
// Kratos 上下文属性。为避免无法释放资源，New 忽略 opts.File 与 opts.Remote；
// 需要文件轮转或远程投递时请使用 Build 或 NewWithCleanup。
func New(opts Options) *slog.Logger {
	opts.File = nil
	opts.Remote = nil
	logger, _, _ := Build(opts)
	return logger
}

// NewWithCleanup 构建 Logger 并返回幂等的资源释放函数。
func NewWithCleanup(opts Options) (*slog.Logger, func()) {
	logger, _, cleanup := Build(opts)
	return logger, cleanup
}

// Build 构建 Logger，同时返回可动态调整的日志级别和资源释放函数。
func Build(opts Options) (*slog.Logger, *slog.LevelVar, func()) {
	writer := opts.Writer
	if writer == nil {
		writer = os.Stdout
	}
	var closers []func() error
	if opts.File != nil && strings.TrimSpace(opts.File.Path) != "" {
		rotating := newRotatingWriter(opts.File)
		if opts.Writer != nil {
			writer = io.MultiWriter(opts.Writer, rotating)
		} else {
			writer = rotating
		}
		closers = append(closers, rotating.Close)
	}
	if opts.Remote != nil && strings.TrimSpace(opts.Remote.Endpoint) != "" {
		remote := newRemoteWriter(*opts.Remote)
		writer = io.MultiWriter(writer, remote)
		closers = append(closers, remote.Close)
	}

	levelVar := new(slog.LevelVar)
	levelVar.Set(ParseLevel(opts.Level))
	kopts := []kratoslog.Option{
		kratoslog.WithLevel(levelVar),
		kratoslog.WithFormat(parseFormat(opts.Format)),
		kratoslog.WithAddSource(opts.AddSource),
		kratoslog.WithWriter(writer),
		kratoslog.WithExtractor(tracing.TraceAttrs),
	}
	if opts.Redact {
		kopts = append(kopts, kratoslog.WithReplaceAttr(redactAttr(opts.RedactKeys)))
	}
	var handler slog.Handler = kratoslog.NewHandler(kopts...)
	if opts.SampleRatio > 0 && opts.SampleRatio < 1 {
		handler = newSampleHandler(handler, opts.SampleRatio)
	}
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			for _, closeFn := range closers {
				_ = closeFn()
			}
		})
	}
	return slog.New(handler), levelVar, cleanup
}

// SetLevel 动态修改日志级别。
func SetLevel(levelVar *slog.LevelVar, level string) {
	if levelVar != nil {
		levelVar.Set(ParseLevel(level))
	}
}

// ParseLevel 将级别名称转换为 slog.Level，无法识别时默认 info。
func ParseLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	case "fatal":
		return kratoslog.LevelFatal
	default:
		return slog.LevelInfo
	}
}

func parseFormat(format string) kratoslog.Format {
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		return kratoslog.FormatJSON
	}
	return kratoslog.FormatText
}
