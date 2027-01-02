package main

import (
	"context"
	"errors"
	"log/slog"
	"time"
	_ "time/tzdata"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data"
	"kratos-wsx-layout/internal/job"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/pkg/idempotency"
	"kratos-wsx-layout/internal/pkg/lock"
	"kratos-wsx-layout/internal/pkg/metrics"
	"kratos-wsx-layout/internal/pkg/mq"
	"kratos-wsx-layout/internal/pkg/pool"
	"kratos-wsx-layout/internal/pkg/tracing"

	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func newDataConf(bc *conf.Bootstrap) *conf.Data       { return bc.GetData() }
func newPoolConf(bc *conf.Bootstrap) *conf.Pool       { return bc.GetPool() }
func newCronConf(bc *conf.Bootstrap) *conf.Cron       { return bc.GetCron() }
func newJobsConf(bc *conf.Bootstrap) *conf.Jobs       { return bc.GetJobs() }
func newTracingConf(bc *conf.Bootstrap) *conf.Tracing { return bc.GetTracing() }
func newMetricsConf(bc *conf.Bootstrap) *conf.Metrics { return bc.GetMetrics() }
func newAuthConf(bc *conf.Bootstrap) *conf.Auth       { return bc.GetAuth() }
func newLockConf(bc *conf.Bootstrap) *conf.Lock       { return bc.GetLock() }
func newMQConf(bc *conf.Bootstrap) *conf.MQ           { return bc.GetMq() }

func newTaskPool(c *conf.Pool, logger *slog.Logger) (*pool.Pool, func(), error) {
	p, err := pool.New(pool.Options{
		Size:             int(c.GetSize()),
		PreAlloc:         c.GetPreAlloc(),
		Nonblocking:      c.GetNonblocking(),
		MaxBlockingTasks: int(c.GetMaxBlockingTasks()),
		Logger:           logger,
	})
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		if err := p.ReleaseTimeout(5 * time.Second); err != nil {
			logger.Warn("task pool shutdown incomplete", slog.Any("error", err))
		}
	}
	return p, cleanup, nil
}

func newTracerProvider(c *conf.Tracing, logger *slog.Logger) (trace.TracerProvider, func(), error) {
	if !c.GetEnabled() {
		return noop.NewTracerProvider(), func() {}, nil
	}
	tp, err := tracing.New(tracing.Options{
		ServiceName:    Name,
		ServiceVersion: Version,
		Endpoint:       c.GetEndpoint(),
		Insecure:       c.GetInsecure(),
		SampleRatio:    c.GetSampleRatio(),
	})
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(ctx); err != nil {
			logger.Warn("tracer provider shutdown incomplete", slog.Any("error", err))
		}
	}
	return tp, cleanup, nil
}

func newMetricsExporter(c *conf.Metrics, logger *slog.Logger) (*metrics.Exporter, func(), error) {
	exporter, cleanup, err := metrics.New(metrics.Options{
		Enabled:        c.GetEnabled(),
		Namespace:      c.GetNamespace(),
		ServiceName:    Name,
		ServiceVersion: Version,
	})
	if err != nil {
		return nil, nil, err
	}
	return exporter, cleanup, nil
}

func newMeterProvider(e *metrics.Exporter) metric.MeterProvider {
	if e == nil || e.Provider == nil {
		return metricnoop.NewMeterProvider()
	}
	return e.Provider
}

func newAuthVerifier(c *conf.Auth) (auth.Verifier, error) {
	if !c.GetEnabled() {
		return auth.Chain{}, nil
	}
	var verifiers []auth.Verifier
	jwtManager, err := auth.NewJWTManager(auth.JWTOptions{
		Secret: []byte(c.GetSecret()),
		Issuer: c.GetIssuer(),
		TTL:    c.GetTtl().AsDuration(),
	})
	if err != nil {
		return nil, err
	}
	verifiers = append(verifiers, jwtManager)
	if c.GetSessionEnabled() {
		verifiers = append(verifiers, auth.NewSessionManager(c.GetSessionTtl().AsDuration()))
	}
	if oauth := c.GetOauth2(); oauth.GetEnabled() {
		verifier, err := auth.NewOAuth2Verifier(auth.OAuth2Options{
			Endpoint:     oauth.GetIntrospectionEndpoint(),
			ClientID:     oauth.GetClientId(),
			ClientSecret: oauth.GetClientSecret(),
			Timeout:      oauth.GetTimeout().AsDuration(),
		})
		if err != nil {
			return nil, err
		}
		verifiers = append(verifiers, verifier)
	}
	return auth.Chain{Verifiers: verifiers}, nil
}

func newHealthChecker(d *data.Data) *health.Checker {
	checker := health.New(health.Probe{
		Name:  "database",
		Check: d.PingDatabase,
	})
	if d != nil && d.Redis() != nil {
		checker.Add(health.Probe{
			Name:  "redis",
			Check: d.PingRedis,
		})
	}
	return checker
}

// newIdempotencyStore 创建 HTTP 与 gRPC 共享的幂等结果 Store 单例。
func newIdempotencyStore(bc *conf.Bootstrap) *idempotency.Store {
	return idempotency.NewStore(bc.GetIdempotency().GetTtl().AsDuration())
}

func newLocker(c *conf.Lock, d *data.Data) (lock.Locker, error) {
	switch c.GetKind() {
	case "", "memory":
		return lock.NewMemoryLocker(), nil
	case "redis":
		if d == nil || d.Redis() == nil {
			return nil, errors.New("lock: redis locker requires data.redis.enabled=true")
		}
		return lock.NewRedisLocker(d.Redis()), nil
	default:
		return nil, errors.New("lock: unsupported kind " + c.GetKind())
	}
}

// newScheduler 根据 cron/jobs 配置创建调度器；cron.enabled 为真时在组合根
// 注册 Todo 示例任务（具体任务定义见 jobs.go）。
func newScheduler(
	c *conf.Cron,
	jc *conf.Jobs,
	uc *biz.TodoUsecase,
	p *pool.Pool,
	logger *slog.Logger,
	locker lock.Locker,
	tracerProvider trace.TracerProvider,
	meterProvider metric.MeterProvider,
) (*job.Scheduler, error) {
	opts := job.SchedulerOptions{
		Logger:              logger,
		DefaultTimeout:      jc.GetTimeout().AsDuration(),
		DefaultRetries:      int(jc.GetMaxRetries()),
		DefaultRetryBackoff: jc.GetRetryBackoff().AsDuration(),
		LockTTL:             jc.GetLockTtl().AsDuration(),
		TracerProvider:      tracerProvider,
		MeterProvider:       meterProvider,
	}
	if jc.GetLeaderLockEnabled() {
		opts.Locker = locker
	}
	if loc := c.GetLocation(); loc != "" {
		location, err := time.LoadLocation(loc)
		if err != nil {
			return nil, err
		}
		opts.Location = location
	}
	s, err := job.NewScheduler(opts)
	if err != nil {
		return nil, err
	}
	if c.GetEnabled() {
		if err := registerTodoJobs(s, uc, p, logger); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func newMQServer(c *conf.MQ, logger *slog.Logger) (*mq.Consumer, func(), error) {
	broker := mq.NewMemoryBroker()
	consumer := mq.NewConsumer(broker, mq.ConsumerOptions{
		Concurrency:     int(c.GetConcurrency()),
		MaxRetries:      int(c.GetMaxRetries()),
		RetryBackoff:    c.GetRetryBackoff().AsDuration(),
		DeadLetterTopic: c.GetDeadLetterTopic(),
		Logger:          logger,
	})
	if c.GetEnabled() {
		if err := consumer.Subscribe("todo.events", func(_ context.Context, msg mq.Message) error {
			logger.Info("mq todo event consumed",
				slog.String("topic", msg.Topic),
				slog.String("id", msg.ID),
			)
			return nil
		}); err != nil {
			_ = broker.Close()
			return nil, nil, err
		}
	}
	cleanup := func() {
		_ = broker.Close()
	}
	return consumer, cleanup, nil
}
