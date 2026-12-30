//go:build wireinject
// +build wireinject

// 该构建标签确保桩代码不会进入最终构建。

package main

import (
	"log/slog"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data"
	"kratos-wsx-layout/internal/server"
	"kratos-wsx-layout/internal/service"

	"github.com/go-kratos/kratos/v3"
	"github.com/google/wire"
)

// wireApp 初始化 kratos 应用。
func wireApp(*conf.Bootstrap, *slog.Logger) (*kratos.App, func(), error) {
	panic(wire.Build(
		server.ProviderSet,
		data.ProviderSet,
		biz.ProviderSet,
		service.ProviderSet,
		newDataConf,
		newPoolConf,
		newCronConf,
		newJobsConf,
		newTracingConf,
		newMetricsConf,
		newAuthConf,
		newLockConf,
		newMQConf,
		newTracerProvider,
		newMetricsExporter,
		newMeterProvider,
		newAuthVerifier,
		newHealthChecker,
		newIdempotencyStore,
		newLocker,
		newTaskPool,
		newScheduler,
		newMQServer,
		newApp,
	))
}
