package logger

import (
	"context"
	"log/slog"
	"math"
	"sync"
)

type sampleState struct {
	mu  sync.Mutex
	acc float64
}

type sampleHandler struct {
	next  slog.Handler
	ratio float64
	state *sampleState
}

func newSampleHandler(next slog.Handler, ratio float64) *sampleHandler {
	if ratio <= 0 || ratio >= 1 {
		ratio = 1
	}
	return &sampleHandler{next: next, ratio: ratio, state: &sampleState{}}
}

// Enabled 透传底层 Handler 的级别判断。
func (h *sampleHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// Handle 对低于 warn 的日志按 SampleRatio 累加采样，保留比例严格对应配置值；
// 达到 1 时保留一条并扣除 1，避免浮点误差长期累积。
func (h *sampleHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Level < slog.LevelWarn {
		h.state.mu.Lock()
		h.state.acc += h.ratio
		keep := false
		if h.state.acc >= 1-1e-12 {
			h.state.acc = math.Max(0, h.state.acc-1)
			keep = true
		}
		h.state.mu.Unlock()
		if !keep {
			return nil
		}
	}
	return h.next.Handle(ctx, record)
}

// WithAttrs 返回携带附加属性的采样 Handler。
func (h *sampleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &sampleHandler{next: h.next.WithAttrs(attrs), ratio: h.ratio, state: h.state}
}

// WithGroup 返回携带分组的采样 Handler。
func (h *sampleHandler) WithGroup(name string) slog.Handler {
	return &sampleHandler{next: h.next.WithGroup(name), ratio: h.ratio, state: h.state}
}
