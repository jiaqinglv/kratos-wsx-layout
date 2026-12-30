// Package job 包含定时后台任务。
package job

import (
	"context"
	"log/slog"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/pkg/pool"
)

// todoSnapshotSpec 定义每分钟执行的 todo 快照任务。
const todoSnapshotSpec = "* * * * *"

// RegisterTodoJobs 注册 Todo 的示例定时任务。
func RegisterTodoJobs(s *Scheduler, uc *biz.TodoUsecase, p *pool.Pool, logger *slog.Logger) error {
	return s.AddJob("todo-snapshot", todoSnapshotSpec, func(ctx context.Context) error {
		// 通过有界线程池阻塞执行，任务错误会返回给调度器用于重试与指标。
		return p.Run(ctx, func(ctx context.Context) error {
			todos, err := uc.ListTodos(ctx, biz.ListLimit(100))
			if err != nil {
				logger.ErrorContext(ctx, "todo snapshot failed", slog.Any("error", err))
				return err
			}
			logger.InfoContext(ctx, "todo snapshot", slog.Int("active", len(todos)))
			return nil
		})
	})
}
