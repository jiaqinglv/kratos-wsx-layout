// Package health 提供 HTTP 与 gRPC 健康检查能力。
package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// probeTimeout 为单探针超时与整体有界等待默认值。
var probeTimeout = 2 * time.Second

// maxProbeInflight 限制单个探针同时存活的 goroutine 数（含被超时摘除但仍
// 未退出的残留调用），避免忽略 ctx 的探针在高频检查下无限累积 goroutine。
const maxProbeInflight = 2

// Probe 是一项依赖健康检查。
type Probe struct {
	Name  string
	Check func(context.Context) error
}

type probeCall struct {
	result    Result
	completed bool
	waiters   int
	cancel    context.CancelFunc
}

type probeEntry struct {
	probe    Probe
	inflight *probeCall
	running  int
}

// Checker 组合多个依赖探针。同一探针的并发检查共享在途调用；调用方各自
// 有界等待，超时或取消后不完整的在途调用会被摘除，后续检查可重新探测，
// 避免忽略 ctx 的探针永久占位。探针 panic 会被恢复并记为失败。
type Checker struct {
	mu     sync.RWMutex
	probes []*probeEntry
	notify chan struct{}
}

// New 创建健康检查器。
func New(probes ...Probe) *Checker {
	c := &Checker{notify: make(chan struct{})}
	for _, p := range probes {
		if p.Name != "" && p.Check != nil {
			c.probes = append(c.probes, &probeEntry{probe: p})
		}
	}
	return c
}

// Add 追加探针。
func (c *Checker) Add(probe Probe) {
	if probe.Name == "" || probe.Check == nil {
		return
	}
	c.mu.Lock()
	c.probes = append(c.probes, &probeEntry{probe: probe})
	c.mu.Unlock()
}

// Result 是单个探针的结果。
type Result struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Check 并发执行全部探针并返回结果。整体等待有界；超时或探针忽略 ctx 时
// 未完成的探针记为 down 并返回未就绪。同一探针的并发请求共享在途执行；
// 没有等待者的未完成调用会被摘除并取消，后续检查可以重新尝试。
func (c *Checker) Check(ctx context.Context) (map[string]Result, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.RLock()
	probes := append([]*probeEntry(nil), c.probes...)
	c.mu.RUnlock()

	if len(probes) == 0 {
		return map[string]Result{}, true
	}
	timeout := probeTimeout
	calls := make([]*probeCall, len(probes))

	c.mu.Lock()
	if c.notify == nil {
		c.notify = make(chan struct{})
	}
	for i, entry := range probes {
		call := entry.inflight
		if call == nil {
			if entry.running >= maxProbeInflight {
				call = &probeCall{
					result:    Result{Status: "down", Error: "probe still running"},
					completed: true,
				}
			} else {
				probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
				call = &probeCall{cancel: cancel}
				entry.inflight = call
				entry.running++
				go c.runProbe(probeCtx, entry, call)
			}
		}
		call.waiters++
		calls[i] = call
	}
	c.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	c.waitCalls(ctx, calls, timer)

	c.mu.Lock()
	defer c.mu.Unlock()
	snapshot := make(map[string]Result, len(probes))
	ready := true
	for i, entry := range probes {
		call := calls[i]
		call.waiters--
		result := Result{Status: "down", Error: "probe timed out"}
		if call.completed {
			result = call.result
		}
		if call.waiters == 0 && !call.completed {
			entry.inflight = nil
			call.cancel()
		}
		if result.Status != "ok" {
			ready = false
		}
		snapshot[entry.probe.Name] = result
	}
	return snapshot, ready
}

func (c *Checker) waitCalls(ctx context.Context, calls []*probeCall, timer *time.Timer) {
	for {
		c.mu.RLock()
		allDone := true
		for _, call := range calls {
			if !call.completed {
				allDone = false
				break
			}
		}
		notify := c.notify
		c.mu.RUnlock()
		if allDone {
			return
		}
		select {
		case <-notify:
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		}
	}
}

func (c *Checker) runProbe(ctx context.Context, entry *probeEntry, call *probeCall) {
	defer call.cancel()
	result := Result{Status: "ok"}
	func() {
		defer func() {
			if r := recover(); r != nil {
				result = Result{Status: "down", Error: fmt.Sprintf("probe panicked: %v", r)}
			}
		}()
		if err := entry.probe.Check(ctx); err != nil {
			result = Result{Status: "down", Error: err.Error()}
		}
	}()
	c.mu.Lock()
	call.result = result
	call.completed = true
	entry.running--
	if entry.inflight == call {
		entry.inflight = nil
	}
	close(c.notify)
	c.notify = make(chan struct{})
	c.mu.Unlock()
}

// HTTPHandler 返回 liveness 或 readiness 处理器。readiness 失败时返回通用
// 状态与探针状态，不暴露底层探针错误文本。
func (c *Checker) HTTPHandler(live bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if live {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
			return
		}
		if c == nil {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "checks": map[string]Result{}})
			return
		}
		results, ready := c.Check(r.Context())
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		status := "ok"
		if !ready {
			status = "unavailable"
		}
		checks := make(map[string]Result, len(results))
		for name, result := range results {
			checks[name] = Result{Status: result.Status}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "checks": checks})
	}
}

// ErrNotReady 在依赖未就绪时返回。
var ErrNotReady = errors.New("health: service is not ready")

// WaitReady 等待依赖就绪或超时。
func (c *Checker) WaitReady(ctx context.Context, timeout time.Duration) error {
	if c == nil {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, ready := c.Check(ctx); ready {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrNotReady
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
