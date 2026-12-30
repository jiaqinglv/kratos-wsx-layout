package job

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	robfigcron "github.com/robfig/cron/v3"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"kratos-wsx-layout/internal/pkg/lock"
)

// JobFunc 是定时任务执行的函数。
type JobFunc func(ctx context.Context) error

// JobOptions 配置单个任务的超时、重试、锁与手动触发行为。
type JobOptions struct {
	// Timeout 限制单次触发（包含所有重试与退避等待）的总时长；<=0 时使用
	// SchedulerOptions.DefaultTimeout。
	Timeout time.Duration
	// Retries 是首次尝试失败后的重试次数。
	Retries int
	// RetryBackoff 是首次重试前的等待时长，之后按指数退避；退避期间不持有
	// 分布式锁。
	RetryBackoff time.Duration
	// LockKey 是分布式锁 key，默认 "job:" + 任务名。
	LockKey string
	// LockTTL 是分布式锁租期；持有锁执行期间会自动续租。<=0 时使用
	// SchedulerOptions.LockTTL，仍为 0 则默认 30s。
	LockTTL time.Duration
}

// SchedulerOptions 配置调度器。
type SchedulerOptions struct {
	// Location 设置解析调度表达式使用的时区，默认使用 time.Local。
	Location *time.Location
	// Seconds 启用 cron 表达式开头的秒字段。
	Seconds bool
	// Logger 接收调度器和任务日志，默认使用 slog.Default()。
	Logger *slog.Logger
	// Locker 非空时任务执行前获取分布式锁，避免多实例重复执行。无论是否配置
	// Locker，同一进程内同名任务（定时与 Trigger）都会通过互斥避免重叠执行，
	// 已在途时直接跳过。
	Locker lock.Locker
	// LockTTL 是分布式锁默认租期，执行期间自动续租。
	LockTTL time.Duration
	// DefaultTimeout 是任务默认超时。
	DefaultTimeout time.Duration
	// DefaultRetries 是任务默认重试次数。
	DefaultRetries int
	// DefaultRetryBackoff 是重试退避间隔。
	DefaultRetryBackoff time.Duration
	// TracerProvider 用于任务执行追踪。
	TracerProvider trace.TracerProvider
	// MeterProvider 用于任务执行指标。
	MeterProvider metric.MeterProvider
}

// lifecycle 保存单次 Start/Stop 生命周期的停止信号与在途状态。
type lifecycle struct {
	ctx         context.Context
	cancel      context.CancelFunc
	active      bool
	started     bool
	stopCh      chan struct{}
	closeStop   sync.Once
	stopOnce    sync.Once
	cronStopCtx context.Context
	forceStop   chan struct{}
	forceOnce   sync.Once
}

func newLifecycle(ctx context.Context) *lifecycle {
	runCtx, cancel := context.WithCancel(ctx)
	return &lifecycle{
		ctx:       runCtx,
		cancel:    cancel,
		stopCh:    make(chan struct{}),
		forceStop: make(chan struct{}),
	}
}

func (l *lifecycle) signalStop() {
	l.closeStop.Do(func() { close(l.stopCh) })
}

func (l *lifecycle) force() {
	l.forceOnce.Do(func() { close(l.forceStop) })
}

// Scheduler 是实现了 transport.Server 的 Cron 调度器，由 Kratos 应用管理其
// 生命周期。
type Scheduler struct {
	cron   *robfigcron.Cron
	logger *slog.Logger
	opts   SchedulerOptions

	tracer  trace.Tracer
	runs    metric.Int64Counter
	seconds metric.Float64Histogram

	mu          sync.RWMutex
	ctx         context.Context
	life        *lifecycle
	jobs        map[string]JobFunc
	triggers    map[uint64]context.CancelFunc
	nextTrigger uint64
	notify      chan struct{}
}

var errAttemptFailed = errors.New("cron: job attempt failed")

type attemptResult struct {
	err        error
	panicValue any
	panicked   bool
}

// runAttemptBounded 在独立 goroutine 中执行一次尝试；ctx 结束后立即返回 ctx
// 错误，避免忽略 ctx 的任务阻塞调度器与停机流程。
func runAttemptBounded(ctx context.Context, fn JobFunc) error {
	resultCh := make(chan attemptResult, 1)
	go func() {
		res := attemptResult{}
		defer func() {
			if p := recover(); p != nil {
				res.panicked = true
				res.panicValue = p
			}
			resultCh <- res
		}()
		res.err = fn(ctx)
	}()
	select {
	case res := <-resultCh:
		if res.panicked {
			panic(res.panicValue)
		}
		return res.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

var _ interface {
	Start(context.Context) error
	Stop(context.Context) error
} = (*Scheduler)(nil)

// NewScheduler 创建调度器。
func NewScheduler(opts SchedulerOptions) (*Scheduler, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	adapter := &slogAdapter{logger: logger}
	parseOption := robfigcron.Minute | robfigcron.Hour | robfigcron.Dom | robfigcron.Month | robfigcron.Dow
	if opts.Seconds {
		parseOption |= robfigcron.Second
	}
	copts := []robfigcron.Option{
		robfigcron.WithLogger(adapter),
		robfigcron.WithChain(robfigcron.Recover(adapter)),
		robfigcron.WithParser(robfigcron.NewParser(parseOption)),
	}
	if opts.Location != nil {
		copts = append(copts, robfigcron.WithLocation(opts.Location))
	}
	tp := opts.TracerProvider
	if tp == nil {
		tp = tracenoop.NewTracerProvider()
	}
	mp := opts.MeterProvider
	if mp == nil {
		mp = noop.NewMeterProvider()
	}
	meter := mp.Meter("kratos-layout/job")
	runs, _ := meter.Int64Counter("jobs_runs_total", metric.WithUnit("{run}"))
	seconds, _ := meter.Float64Histogram("jobs_duration_seconds", metric.WithUnit("s"))
	return &Scheduler{
		cron:     robfigcron.New(copts...),
		logger:   logger,
		opts:     opts,
		tracer:   tp.Tracer("kratos-layout/job"),
		runs:     runs,
		seconds:  seconds,
		ctx:      context.Background(),
		life:     newLifecycle(context.Background()),
		jobs:     make(map[string]JobFunc),
		triggers: make(map[uint64]context.CancelFunc),
		notify:   make(chan struct{}),
	}, nil
}

// AddJob 使用给定的 cron 表达式以 name 注册任务。
func (s *Scheduler) AddJob(name, spec string, job JobFunc) error {
	return s.AddJobWithOptions(name, spec, job, JobOptions{})
}

// AddJobWithOptions 注册带超时、重试与锁选项的任务。
func (s *Scheduler) AddJobWithOptions(name, spec string, job JobFunc, opts JobOptions) error {
	if job == nil {
		return errors.New("cron: job is nil")
	}
	if name == "" {
		return errors.New("cron: job name is empty")
	}
	s.mu.Lock()
	if _, exists := s.jobs[name]; exists {
		s.mu.Unlock()
		return fmt.Errorf("cron: job %q already registered", name)
	}
	wrapped := s.wrapJob(name, job, opts)
	s.jobs[name] = wrapped
	s.mu.Unlock()
	if _, err := s.cron.AddJob(spec, robfigcron.FuncJob(func() {
		_ = wrapped(s.context())
	})); err != nil {
		s.mu.Lock()
		delete(s.jobs, name)
		s.mu.Unlock()
		return err
	}
	return nil
}

// Trigger 手动触发已注册任务，执行与定时调度相同的锁、超时和重试逻辑。
// 运行中的 Trigger 会被跟踪，停机超时时与定时任务一起取消。
func (s *Scheduler) Trigger(ctx context.Context, name string) (err error) {
	s.mu.RLock()
	job, ok := s.jobs[name]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("cron: job %q not found", name)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	triggerCtx, cancel := context.WithCancel(ctx)
	id := s.addTrigger(cancel)
	defer func() {
		cancel()
		s.removeTrigger(id)
		if p := recover(); p != nil {
			err = fmt.Errorf("cron: job %q panicked: %v", name, p)
		}
	}()
	return job(triggerCtx)
}

func (s *Scheduler) addTrigger(cancel context.CancelFunc) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTrigger++
	id := s.nextTrigger
	s.triggers[id] = cancel
	return id
}

func (s *Scheduler) removeTrigger(id uint64) {
	s.mu.Lock()
	delete(s.triggers, id)
	s.broadcastLocked()
	s.mu.Unlock()
}

func (s *Scheduler) broadcastLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

// Names 返回已注册任务名称。
func (s *Scheduler) Names() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.jobs))
	for name := range s.jobs {
		names = append(names, name)
	}
	return names
}

func (s *Scheduler) wrapJob(name string, job JobFunc, opts JobOptions) JobFunc {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = s.opts.DefaultTimeout
	}
	retries := opts.Retries
	if retries <= 0 {
		retries = s.opts.DefaultRetries
	}
	backoff := opts.RetryBackoff
	if backoff <= 0 {
		backoff = s.opts.DefaultRetryBackoff
	}
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	lockTTL := opts.LockTTL
	if lockTTL <= 0 {
		lockTTL = s.opts.LockTTL
	}
	if lockTTL <= 0 {
		lockTTL = 30 * time.Second
	}
	lockKey := opts.LockKey
	if lockKey == "" {
		lockKey = "job:" + name
	}
	var localMu sync.Mutex
	return func(parent context.Context) error {
		ctx, span := s.tracer.Start(parent, "job.run "+name,
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithAttributes(attribute.String("job.name", name)),
		)
		defer span.End()
		attrs := metric.WithAttributes(attribute.String("job", name))
		if !localMu.TryLock() {
			s.logger.DebugContext(ctx, "cron job skipped: already running", slog.String("job", name))
			s.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("job", name), attribute.String("status", "skipped")))
			return nil
		}
		defer localMu.Unlock()
		start := time.Now()

		deadlineCtx := ctx
		var cancel context.CancelFunc
		if timeout > 0 {
			deadlineCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}

		var lastErr error
		attempts := retries + 1
		for attempt := 0; attempt < attempts; attempt++ {
			if attempt > 0 {
				timer := time.NewTimer(backoff << (attempt - 1))
				select {
				case <-deadlineCtx.Done():
					timer.Stop()
					lastErr = deadlineCtx.Err()
					goto done
				case <-timer.C:
				}
			}
			if err := deadlineCtx.Err(); err != nil {
				lastErr = err
				goto done
			}
			var runErr error
			if s.opts.Locker != nil {
				var jobErr error
				lockErr := lock.WithLock(deadlineCtx, s.opts.Locker, lockKey, lockTTL, func(ctx context.Context) error {
					jobErr = job(ctx)
					if jobErr != nil {
						return fmt.Errorf("%w: %w", errAttemptFailed, jobErr)
					}
					return nil
				})
				if errors.Is(lockErr, lock.ErrNotAcquired) {
					s.logger.DebugContext(ctx, "cron job skipped: lock not acquired", slog.String("job", name))
					s.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("job", name), attribute.String("status", "skipped")))
					return nil
				}
				if lockErr == nil {
					runErr = nil
				} else if errors.Is(lockErr, errAttemptFailed) {
					runErr = jobErr
				} else if cerr := deadlineCtx.Err(); cerr != nil && errors.Is(lockErr, cerr) {
					lastErr = cerr
					goto done
				} else {
					span.RecordError(lockErr)
					span.SetStatus(codes.Error, lockErr.Error())
					s.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("job", name), attribute.String("status", "lock_error")))
					s.logger.ErrorContext(ctx, "cron job lock failed", slog.String("job", name), slog.Any("error", lockErr))
					return lockErr
				}
			} else if timeout > 0 {
				runErr = runAttemptBounded(deadlineCtx, job)
			} else {
				runErr = job(deadlineCtx)
			}
			if runErr == nil {
				s.seconds.Record(ctx, time.Since(start).Seconds(), attrs)
				s.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("job", name), attribute.String("status", "success")))
				s.logger.DebugContext(ctx, "cron job finished",
					slog.String("job", name),
					slog.Duration("latency", time.Since(start)),
				)
				return nil
			}
			lastErr = runErr
			s.logger.WarnContext(ctx, "cron job attempt failed",
				slog.String("job", name),
				slog.Int("attempt", attempt+1),
				slog.Any("error", runErr),
			)
		}
	done:
		span.RecordError(lastErr)
		span.SetStatus(codes.Error, lastErr.Error())
		s.seconds.Record(ctx, time.Since(start).Seconds(), attrs)
		s.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("job", name), attribute.String("status", "error")))
		s.logger.ErrorContext(ctx, "cron job failed",
			slog.String("job", name),
			slog.Any("error", lastErr),
			slog.Duration("latency", time.Since(start)),
		)
		return lastErr
	}
}

// Start 启动调度器并阻塞，直到调用 Stop 或 ctx 结束，并等待运行中的任务完成。
// 当 Stop 超时或被取消时，Start 的等待也会被解除并返回。
func (s *Scheduler) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	life := s.life
	first := false
	if !life.active {
		// Stop 可能在 Start 协程真正执行前被调用：此时初始生命周期已被标记停止，
		// 直接返回避免 Start 在 Stop 之后创建新生命周期并永久阻塞。
		if !life.started {
			select {
			case <-life.stopCh:
				s.mu.Unlock()
				return nil
			default:
			}
		}
		life = newLifecycle(ctx)
		life.active = true
		life.started = true
		s.ctx = life.ctx
		s.life = life
		first = true
	}
	if first {
		// 与 Stop 的读锁/停止动作互斥，避免 cron.Stop 与 cron.Start 交错。
		s.cron.Start()
		s.logger.Info("cron scheduler started", slog.Int("entries", len(s.cron.Entries())))
	}
	s.mu.Unlock()
	defer life.cancel()
	select {
	case <-ctx.Done():
		s.stopCronFor(life)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.cancelRunning()
		}
	case <-life.stopCh:
	}
	s.waitStopped(life)
	s.markStopped(life)
	return nil
}

// Stop 停止调度新任务并等待运行中的任务完成，同时解除 Start 的阻塞。
// 重复调用是安全的，并共享同一个 cron 停止过程；超时或 ctx 取消时取消
// 在途定时任务与 Trigger 并解除 Start 等待。
func (s *Scheduler) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	life := s.life
	life.signalStop()
	s.mu.Unlock()
	stopCtx := s.stopCronFor(life)
	for {
		if err := ctx.Err(); err != nil {
			s.markStopped(life)
			s.cancelRunning()
			return err
		}
		stopDone := contextDone(stopCtx)
		s.mu.RLock()
		triggers := len(s.triggers)
		notify := s.notify
		s.mu.RUnlock()
		if stopDone && triggers == 0 {
			s.markStopped(life)
			s.logger.Info("cron scheduler stopped")
			return nil
		}
		if stopDone {
			select {
			case <-ctx.Done():
				s.markStopped(life)
				s.cancelRunning()
				return ctx.Err()
			case <-notify:
			}
		} else {
			select {
			case <-ctx.Done():
				s.markStopped(life)
				s.cancelRunning()
				return ctx.Err()
			case <-notify:
			case <-stopCtx.Done():
			}
		}
	}
}

func (s *Scheduler) markStopped(life *lifecycle) {
	s.mu.Lock()
	life.active = false
	s.mu.Unlock()
}

func (s *Scheduler) stopCronFor(life *lifecycle) context.Context {
	life.stopOnce.Do(func() {
		life.cronStopCtx = s.cron.Stop()
	})
	return life.cronStopCtx
}

func contextDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func (s *Scheduler) waitStopped(life *lifecycle) {
	stopCtx := s.stopCronFor(life)
	for {
		stopDone := contextDone(stopCtx)
		s.mu.RLock()
		triggers := len(s.triggers)
		notify := s.notify
		s.mu.RUnlock()
		if stopDone && triggers == 0 {
			return
		}
		if stopDone {
			select {
			case <-life.forceStop:
				return
			case <-notify:
			}
		} else {
			select {
			case <-life.forceStop:
				return
			case <-stopCtx.Done():
			case <-notify:
			}
		}
	}
}

func (s *Scheduler) context() context.Context {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ctx
}

func (s *Scheduler) cancelRunning() {
	s.mu.Lock()
	life := s.life
	cancels := make([]context.CancelFunc, 0, len(s.triggers))
	for _, cancel := range s.triggers {
		cancels = append(cancels, cancel)
	}
	s.mu.Unlock()
	life.cancel()
	life.force()
	for _, cancel := range cancels {
		cancel()
	}
}

type slogAdapter struct {
	logger *slog.Logger
}

// Info 将 robfig/cron 的 Info 日志写为 Debug 级别。
func (a *slogAdapter) Info(msg string, keysAndValues ...any) {
	a.logger.Debug(msg, keysAndValues...)
}

// Error 将 cron 错误日志写入结构化 Logger。
func (a *slogAdapter) Error(err error, msg string, keysAndValues ...any) {
	attrs := make([]any, 0, len(keysAndValues)+2)
	attrs = append(attrs, slog.Any("error", err))
	attrs = append(attrs, keysAndValues...)
	a.logger.Error(msg, attrs...)
}
