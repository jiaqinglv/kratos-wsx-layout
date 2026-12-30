package logger

import (
	"io"

	"gopkg.in/natefinch/lumberjack.v2"
)

// newRotatingWriter 构建轮转 writer。MaxBackups 或 MaxAgeDays 为 0 时
// lumberjack 保留全部历史备份，生产环境应显式设置上限以避免日志文件无限增长。
func newRotatingWriter(opts *FileOptions) *lumberjack.Logger {
	maxSize := opts.MaxSizeMB
	if maxSize <= 0 {
		maxSize = 100
	}
	maxBackups := opts.MaxBackups
	if maxBackups < 0 {
		maxBackups = 0
	}
	maxAge := opts.MaxAgeDays
	if maxAge < 0 {
		maxAge = 0
	}
	return &lumberjack.Logger{
		Filename:   opts.Path,
		MaxSize:    maxSize,
		MaxBackups: maxBackups,
		MaxAge:     maxAge,
		Compress:   opts.Compress,
	}
}

var _ io.WriteCloser = (*lumberjack.Logger)(nil)
