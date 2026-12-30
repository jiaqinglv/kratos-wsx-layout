// echo-server 是一个最小的 wsx WebSocket 回显示例：
// 使用 Kratos v3 HTTP Server 承担对外监听与路由，通过
// github.com/jiaqinglv/wsx/adapters/kratos 将升级入口注册到指定路径，
// 不依赖数据库与任何业务服务，适合本地演示与调试验证。
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	stdhttp "net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-kratos/kratos/v3/transport/http"
	ws "github.com/jiaqinglv/wsx"
	kratosadapter "github.com/jiaqinglv/wsx/adapters/kratos"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "Kratos HTTP 对外监听地址")
	wsAddr := flag.String("ws-addr", "127.0.0.1:0", "wsx 内部生命周期监听地址")
	path := flag.String("path", "/ws", "WebSocket 升级路由路径")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	// 创建 wsx Server：对外连接由 Kratos HTTP 承担，wsx 仅监听内部回环端口。
	// DefaultAcceptAuth 为 true 方便本地演示，生产环境应关闭并配置真实认证。
	wsCfg := &ws.WSConfig{
		Addr:              *wsAddr,
		MaxConnections:    100,
		EnableHeartbeat:   false,
		DefaultAcceptAuth: true,
	}
	wsSrv, err := ws.NewServer(context.Background(), wsCfg, logger, func(s *ws.Server) {
		// 二进制消息：按原消息类型回显 payload。
		s.OnBinaryMessage = func(messageType uint32, c *ws.Client, message *[]byte) error {
			if message == nil {
				return nil
			}
			return c.SendData(ws.ClientMessageType(messageType), string(*message))
		}
		// 文本事件：以 SYS_MESSAGE 回显原事件名与事件数据。
		s.OnTextMessage = func(c *ws.Client, eventName string, message *[]byte) error {
			if message == nil {
				return nil
			}
			return c.SendData(ws.SYS_MESSAGE, ws.EventMessage{EventName: eventName, Data: *message})
		}
		s.OnClosed = func(c *ws.Client) error {
			logger.Info("ws client closed", slog.Int64("client_id", c.ID))
			return nil
		}
	}, func(_ *stdhttp.Request, c *ws.Client) error {
		logger.Info("ws client connected", slog.Int64("client_id", c.ID))
		return nil
	})
	if err != nil {
		logger.Error("create ws server failed", slog.Any("error", err))
		os.Exit(1)
	}

	// 启动 wsx 生命周期（同步绑定内部监听地址）。
	if err := wsSrv.Start(context.Background()); err != nil {
		logger.Error("start ws server failed", slog.Any("error", err))
		os.Exit(1)
	}

	// 构建 Kratos HTTP Server，关闭服务级超时以免截断长连接。
	httpSrv := http.NewServer(
		http.Address(*addr),
		http.Timeout(0),
	)
	// 将 WebSocket 升级入口注册到 Kratos 路由。
	kratosadapter.RegisterPath(httpSrv, *path, wsSrv)

	httpErr := make(chan error, 1)
	go func() { httpErr <- httpSrv.Start(context.Background()) }()
	logger.Info("echo server listening", slog.String("addr", *addr), slog.String("path", *path), slog.String("ws_addr", wsSrv.Addr()))

	// 等待退出信号或 HTTP 服务异常退出。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", slog.String("signal", sig.String()))
	case err := <-httpErr:
		if err != nil && !errors.Is(err, stdhttp.ErrServerClosed) {
			logger.Error("http server stopped unexpectedly", slog.Any("error", err))
			stopServers(logger, httpSrv, wsSrv)
			os.Exit(1)
		}
	}

	// 优雅停止两个服务：先关闭 HTTP 监听，再关闭 wsx 客户端连接。
	if err := stopServers(logger, httpSrv, wsSrv); err != nil {
		logger.Warn("stop servers finished with error", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("echo server stopped")
}

// stopServers 使用统一超时优雅停止 Kratos HTTP 与 wsx Server。
func stopServers(logger *slog.Logger, httpSrv *http.Server, wsSrv *ws.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var firstErr error
	if err := httpSrv.Stop(ctx); err != nil {
		logger.Warn("stop http server failed", slog.Any("error", err))
		firstErr = err
	}
	if err := wsSrv.Stop(ctx); err != nil {
		logger.Warn("stop ws server failed", slog.Any("error", err))
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
