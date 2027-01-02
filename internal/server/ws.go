package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	ws "github.com/jiaqinglv/wsx"
	kratosadapter "github.com/jiaqinglv/wsx/adapters/kratos"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/service"
)

// WSServer 封装 wsx Server 的生命周期与 Kratos HTTP 升级路由。
// 对外监听由 Kratos HTTP 承担（TLS 通常由前置 Ingress/网关终止）；wsx 通过
// MountedServer/StartHandlerOnly 运行，不绑定内部监听端口。
type WSServer struct {
	server  *ws.Server
	mounted *kratosadapter.MountedServer
	space   *service.WSSpace // service 层注入的 Space 运行时适配器
	path    string
}

// wsServerOptions 汇总 WSServer 构造依赖，便于测试注入错误路径。
type wsServerOptions struct {
	newSpace func() (*service.WSSpace, error)
}

// defaultWSServerOptions 默认通过 service.NewLobbyWSSpace 创建 Lobby Space。
func defaultWSServerOptions() wsServerOptions {
	return wsServerOptions{newSpace: service.NewLobbyWSSpace}
}

// NewWSServer 根据配置创建 wsx Server，并自动创建 Lobby Space。未启用时返回
// 空壳对象，Start/Stop 为空操作；未注入 Todo 服务时二进制消息使用示例回显回调。
func NewWSServer(bc *conf.Bootstrap, logger *slog.Logger, verifier auth.Verifier) (*WSServer, error) {
	return newWSServerWithOptions(bc, logger, verifier, nil, nil, defaultWSServerOptions())
}

// NewWSServerWithStore 创建 wsx Server，并注入 Todo 服务与 Lobby Space。
func NewWSServerWithStore(bc *conf.Bootstrap, logger *slog.Logger, verifier auth.Verifier, todo *service.TodoService, space *service.WSSpace) (*WSServer, error) {
	return newWSServerWithOptions(bc, logger, verifier, todo, space, defaultWSServerOptions())
}

// newWSServerWithOptions 是 WSServer 的统一构造入口；space 非 nil 时直接复用
// 注入实例，否则通过 opts.newSpace 创建默认 Space。
func newWSServerWithOptions(bc *conf.Bootstrap, logger *slog.Logger, verifier auth.Verifier, todo *service.TodoService, space *service.WSSpace, opts wsServerOptions) (*WSServer, error) {
	cfg := bc.GetWs()
	if !cfg.GetEnabled() {
		return &WSServer{}, nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	// 默认放行仅用于未启用 auth 的本地开发环境；auth.enabled=true 时始终校验 token。
	defaultAccept := cfg.GetDefaultAcceptAuth() && !bc.GetAuth().GetEnabled()
	path := cfg.GetPath()
	if path == "" {
		path = "/ws"
	}
	addr := cfg.GetAddr()
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	if space == nil {
		var err error
		space, err = opts.newSpace()
		if err != nil {
			return nil, fmt.Errorf("ws: create space: %w", err)
		}
	}
	wsCfg := &ws.WSConfig{
		Addr:                 addr,
		ProtocolVersion:      cfg.GetProtocolVersion(),
		MaxConnections:       int(cfg.GetMaxConnections()),
		MaxMessageSize:       cfg.GetMaxMessageSize(),
		EnableHeartbeat:      cfg.GetEnableHeartbeat(),
		HeartbeatSleepTime:   int(cfg.GetHeartbeatSleepTime()),
		HeartbeatTimeSeconds: int(cfg.GetHeartbeatTimeSeconds()),
		IdleTimeout:          int(cfg.GetIdleTimeout()),
		SendQueueSize:        int(cfg.GetSendQueueSize()),
		WriteTimeoutSeconds:  int(cfg.GetWriteTimeoutSeconds()),
		AuthTimeoutSeconds:   int(cfg.GetAuthTimeoutSeconds()),
		AllowAllOrigins:      cfg.GetAllowAllOrigins(),
		DefaultAcceptAuth:    defaultAccept,
	}
	srv, err := ws.NewServer(context.Background(), wsCfg, logger, func(s *ws.Server) {
		authHandler := newWSAuthHandler(defaultAccept, verifier)
		s.OnAuth = func(c *ws.Client, authData *[]byte) error {
			if err := authHandler(c, authData); err != nil {
				return err
			}
			return space.Join(c)
		}
		s.SetOnBinaryMessage(space.WrapBinary(registerWsBiary(todo, cfg.GetProtocolVersion())))
		s.OnTextMessage = echoWSText
		s.OnClosed = func(c *ws.Client) error {
			logger.Info("ws client closed", slog.Int64("client_id", c.ID))
			return nil
		}
	}, func(_ *http.Request, c *ws.Client) error {
		logger.Info("ws client connected", slog.Int64("client_id", c.ID))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ws: create server: %w", err)
	}
	if err := space.Register(srv); err != nil {
		return nil, fmt.Errorf("ws: register space: %w", err)
	}
	return &WSServer{server: srv, mounted: kratosadapter.NewMountedServer(srv), space: space, path: path}, nil
}

// Enabled 报告是否启用了 wsx Server。
func (w *WSServer) Enabled() bool {
	return w != nil && w.server != nil
}

// Path 返回注册到 Kratos HTTP 的升级路径；未启用时返回空字符串。
func (w *WSServer) Path() string {
	if !w.Enabled() {
		return ""
	}
	return w.path
}

// Addr 返回 wsx 实际监听地址；handler-only 模式不绑定监听，始终返回空字符串。
func (w *WSServer) Addr() string {
	if !w.Enabled() {
		return ""
	}
	return w.server.Addr()
}

// Start 启动 wsx 生命周期（StartHandlerOnly，不绑定监听）；实现 Kratos transport.Server。
func (w *WSServer) Start(ctx context.Context) error {
	if !w.Enabled() {
		return nil
	}
	return w.mounted.Start(ctx)
}

// Stop 停止 wsx 服务并关闭客户端连接；实现 Kratos transport.Server。
func (w *WSServer) Stop(ctx context.Context) error {
	if !w.Enabled() {
		return nil
	}
	return w.mounted.Stop(ctx)
}

// register 将升级入口注册到 Kratos HTTP Server；未启用时跳过。
func (w *WSServer) register(s kratosadapter.Registrar) {
	if !w.Enabled() {
		return
	}
	kratosadapter.RegisterPath(s, w.path, w.server)
}

// newWSAuthHandler 返回 wsx AUTH 回调：本地开发可默认放行，生产复用既有
// auth.Verifier（JWT/Session/OAuth2）校验 AUTH 消息中的 token。
func newWSAuthHandler(defaultAccept bool, verifier auth.Verifier) func(*ws.Client, *[]byte) error {
	return func(c *ws.Client, authData *[]byte) error {
		if defaultAccept {
			c.SetAuth(true)
			return nil
		}
		if authData == nil || len(*authData) == 0 {
			return errors.New("ws: missing auth data")
		}
		msg, err := ws.ParseClientAuthMessage(*authData)
		if err != nil {
			return fmt.Errorf("ws: parse auth message: %w", err)
		}
		if strings.TrimSpace(msg.Token) == "" || verifier == nil {
			return errors.New("ws: invalid token")
		}
		principal, err := verifier.Verify(context.Background(), msg.Token)
		if err != nil {
			return fmt.Errorf("ws: verify token: %w", err)
		}
		if principal != nil && principal.Subject != "" {
			_ = c.ReName(principal.Subject)
		}
		c.SetAuth(true)
		return nil
	}
}

// echoWSBinary 是示例二进制消息处理器：将 payload 以相同消息类型回显给发送者。
func echoWSBinary(messageType uint32, c *ws.Client, message *[]byte) error {
	if message == nil {
		return nil
	}
	return c.SendData(ws.ClientMessageType(messageType), string(*message))
}

// echoWSText 是示例文本事件处理器：按原事件名回显事件数据。
func echoWSText(c *ws.Client, eventName string, message *[]byte) error {
	if message == nil {
		return nil
	}
	return c.SendData(ws.SYS_MESSAGE, ws.EventMessage{EventName: eventName, Data: *message})
}

// wsBinaryRegistrar 实现 api 层 TodoServiceWsRegistrar，保存按消息头注册的处理函数。
type wsBinaryRegistrar struct {
	handlers map[uint32]v1.WsBinaryHandler
}

// RegisterWsBinary 保存消息头对应的二进制处理函数。
func (r *wsBinaryRegistrar) RegisterWsBinary(messageType uint32, handler v1.WsBinaryHandler) {
	if r.handlers == nil {
		r.handlers = make(map[uint32]v1.WsBinaryHandler)
	}
	r.handlers[messageType] = handler
}

// registerWsBiary 通过 api.RegisterTodoServiceWsServer 自动注册 TodoService 的
// 全部 WebSocket 二进制方法；未注入服务或未注册的消息头保留示例回显。
func registerWsBiary(todo *service.TodoService, protocolVersion string) func(uint32, *ws.Client, *[]byte) error {
	if todo == nil {
		return echoWSBinary
	}
	registrar := &wsBinaryRegistrar{}
	v1.RegisterTodoServiceWsServer(registrar, todo)
	return func(messageType uint32, c *ws.Client, message *[]byte) error {
		if message == nil {
			return nil
		}
		handler, ok := registrar.handlers[messageType]
		if !ok {
			return echoWSBinary(messageType, c, message)
		}
		replies, err := handler(context.Background(), *message)
		if err != nil {
			return sendWSBinaryError(c, err)
		}
		for _, reply := range replies {
			if err := sendWSBinaryReply(c, messageType, reply, protocolVersion); err != nil {
				return err
			}
		}
		return nil
	}
}

func sendWSBinaryReply(c *ws.Client, messageType uint32, reply v1.WsBinaryReply, protocolVersion string) error {
	if !reply.Binary {
		payload, err := protojson.Marshal(reply.Message)
		if err != nil {
			return err
		}
		return c.SendData(ws.ClientMessageType(messageType), json.RawMessage(payload))
	}
	payload, err := proto.Marshal(reply.Message)
	if err != nil {
		return err
	}
	frame := encodeWSBinaryFrame(protocolVersion, messageType, payload)
	return c.SendBytes(&frame)
}

func encodeWSBinaryFrame(protocolVersion string, messageType uint32, payload []byte) []byte {
	if protocolVersion == "v1" {
		frame := make([]byte, 4+len(payload))
		binary.BigEndian.PutUint32(frame[:4], messageType)
		copy(frame[4:], payload)
		return frame
	}
	frame := make([]byte, 8+len(payload))
	frame[0], frame[1], frame[2], frame[3] = 0x57, 0x53, 2, 0
	binary.BigEndian.PutUint32(frame[4:8], messageType)
	copy(frame[8:], payload)
	return frame
}

func sendWSBinaryError(c *ws.Client, err error) error {
	se := kerrors.FromError(err)
	payload, _ := json.Marshal(map[string]any{"code": se.Code, "reason": se.Reason, "message": se.Message})
	return c.SendData(ws.SYS_MESSAGE, ws.EventMessage{EventName: "todo.error", Data: payload})
}
