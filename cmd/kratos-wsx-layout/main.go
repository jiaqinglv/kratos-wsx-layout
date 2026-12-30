package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/job"
	"kratos-wsx-layout/internal/pkg/configx"
	"kratos-wsx-layout/internal/pkg/logger"
	"kratos-wsx-layout/internal/pkg/mq"
	serverpkg "kratos-wsx-layout/internal/server"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/log"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"

	_ "go.uber.org/automaxprocs"
)

// stopTimeout 限制优雅停机等待时间，超时后 Kratos 结束等待并执行清理函数。
const stopTimeout = 15 * time.Second

// go build -ldflags "-X main.Version=x.y.z"
var (
	// Name 是编译后软件的名称。
	Name string
	// Version 是编译后软件的版本。
	Version string
	// flagconf 是配置文件路径参数。
	flagconf string
	// flagEnv 是配置环境参数。
	flagEnv string

	id, _ = os.Hostname()
)

func init() {
	flag.StringVar(&flagconf, "conf", "../../configs", "config directory or file, eg: -conf ./configs")
	flag.StringVar(&flagEnv, "env", os.Getenv("APP_ENV"), "config environment: dev, test or prod (default dev)")
}

func newApp(logger *slog.Logger, gs *grpc.Server, hs *http.Server, scheduler *job.Scheduler, mqServer *mq.Consumer, wsServer *serverpkg.WSServer) *kratos.App {
	return kratos.New(
		kratos.ID(id),
		kratos.Name(Name),
		kratos.Version(Version),
		kratos.Metadata(map[string]string{}),
		kratos.Logger(logger),
		kratos.StopTimeout(stopTimeout),
		kratos.BeforeStop(func(context.Context) error {
			// 主动取消活跃的 SSE/WebSocket/gRPC 长连接流，避免 Shutdown 等待长连接。
			serverpkg.ShutdownStreams()
			return nil
		}),
		kratos.Server(
			gs,
			hs,
			scheduler,
			mqServer,
			wsServer,
		),
	)
}

func main() {
	flag.Parse()

	appEnv, err := configx.NormalizeEnv(flagEnv)
	if err != nil {
		panic(err)
	}
	sources, err := configx.Sources(flagconf, appEnv)
	if err != nil {
		panic(err)
	}
	sources = configx.WithEnvPriority(sources, "KRATOS")
	c := config.New(
		config.WithSource(sources...),
		config.WithResolver(configx.Resolver),
	)
	defer c.Close()

	if err := c.Load(); err != nil {
		panic(err)
	}

	var bc conf.Bootstrap
	if err := c.Scan(&bc); err != nil {
		panic(err)
	}
	if err := conf.Validate(&bc); err != nil {
		panic(err)
	}

	logConf := bc.GetLog()
	logOpts := logger.Options{
		Level:         logConf.GetLevel(),
		Format:        logConf.GetFormat(),
		AddSource:     logConf.GetAddSource(),
		Writer:        os.Stdout,
		Redact:        logConf.GetRedact(),
		RedactKeys:    logConf.GetRedactKeys(),
		SampleRatio:   logConf.GetSampleRatio(),
		SlowThreshold: logConf.GetSlowThreshold().AsDuration(),
	}
	if f := logConf.GetFile(); f != nil && f.GetPath() != "" {
		logOpts.File = &logger.FileOptions{
			Path:       f.GetPath(),
			MaxSizeMB:  int(f.GetMaxSizeMb()),
			MaxBackups: int(f.GetMaxBackups()),
			MaxAgeDays: int(f.GetMaxAgeDays()),
			Compress:   f.GetCompress(),
		}
	}
	if r := logConf.GetRemote(); r != nil && r.GetEnabled() && r.GetEndpoint() != "" {
		logOpts.Remote = &logger.RemoteOptions{
			Endpoint: r.GetEndpoint(),
			Insecure: r.GetInsecure(),
			Headers:  r.GetHeaders(),
			Timeout:  r.GetTimeout().AsDuration(),
		}
	}
	loggerInstance, levelVar, closeLogger := logger.Build(logOpts)
	defer closeLogger()
	loggerInstance = loggerInstance.With(
		slog.String("service.id", id),
		slog.String("service.name", Name),
		slog.String("service.version", Version),
		slog.String("service.env", appEnv),
	)
	log.SetDefault(loggerInstance)
	_ = c.Watch("log.level", func(_ string, value config.Value) {
		level, err := value.String()
		if err != nil {
			return
		}
		logger.SetLevel(levelVar, level)
		loggerInstance.Info("log level reloaded", slog.String("level", level))
	})

	app, cleanup, err := wireApp(&bc, loggerInstance)
	if err != nil {
		panic(err)
	}
	defer cleanup()

	// 启动并等待停止信号
	if err := app.Run(); err != nil {
		panic(err)
	}
}
