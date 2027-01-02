package service

import (
	"errors"

	ws "github.com/jiaqinglv/wsx"
)

const (
	// WSSpaceLobbyName 是模板内置 Lobby Space 的名称；认证成功后客户端自动加入。
	WSSpaceLobbyName = "lobby"
	// WSSpaceBroadcastMessageType 是示例 Space 广播消息类型（避开 wsx 内置类型
	// 1-6、Todo 契约 10-16 与回显示例 100）。
	WSSpaceBroadcastMessageType uint32 = 120
)

// WSSpaceAuth 定义 Space 的准入认证方法；后续存在多个空间时，可按空间提供
// 不同实现以区分成员准入策略。
type WSSpaceAuth interface {
	// Auth 返回客户端是否允许加入该 Space。
	Auth(c *ws.Client) bool
}

// AuthenticatedWSSpaceAuth 是要求客户端已通过 wsx AUTH 帧认证的默认策略。
type AuthenticatedWSSpaceAuth struct{}

// Auth 报告客户端是否已完成认证。
func (AuthenticatedWSSpaceAuth) Auth(c *ws.Client) bool {
	return c.IsAuthenticated()
}

// WSSpaceBinaryHandler 是 WebSocket 二进制消息处理函数签名。
type WSSpaceBinaryHandler func(messageType uint32, c *ws.Client, message *[]byte) error

// WSSpace 封装 wsx Space 的运行时成员管理示例。
//
// Space 绑定 *ws.Server 与 *ws.Client，属于 WebSocket 运行时状态，由 service
// 层的 WebSocket 适配持有；禁止进入 biz（领域模型）或 data（持久化），避免领域/
// 存储层依赖 WebSocket 连接实现。
type WSSpace struct {
	space *ws.Space
}

// NewWSSpace 使用指定认证策略创建 wsx Space。名称为空或 auth 为 nil 时返回错误。
func NewWSSpace(name string, auth WSSpaceAuth) (*WSSpace, error) {
	if auth == nil {
		return nil, errors.New("ws: space auth is nil")
	}
	space, err := ws.NewSpace(name, auth.Auth)
	if err != nil {
		return nil, err
	}
	return &WSSpace{space: space}, nil
}

// NewLobbyWSSpace 创建模板内置的 lobby Space，供 Wire 装配使用。
func NewLobbyWSSpace() (*WSSpace, error) {
	return NewWSSpace(WSSpaceLobbyName, AuthenticatedWSSpaceAuth{})
}

// Name 返回 Space 名称。
func (s *WSSpace) Name() string {
	return s.space.GetName()
}

// MemberCount 返回当前空间成员数。
func (s *WSSpace) MemberCount() int {
	return s.space.MemberCount()
}

// Register 将空间注册到 wsx Server；必须在 Server.Start 之前调用。
func (s *WSSpace) Register(srv *ws.Server) error {
	return srv.JoinSpace(s.space)
}

// Join 将已认证客户端加入空间。
func (s *WSSpace) Join(c *ws.Client) error {
	return c.JoinSpace(s.space)
}

// Broadcast 将消息广播给空间内除发送者外的其他成员；消息体封装为
// {"from":<client_id>,"data":"<raw payload>"}。
// 客户端未加入空间时返回错误，避免未认证/未入组连接触发广播。
func (s *WSSpace) Broadcast(c *ws.Client, messageType uint32, message []byte) error {
	name := s.Name()
	if c == nil || c.GetSpace(name) != s.space {
		return errors.New("ws: client is not in space")
	}
	return errors.Join(c.SendAllSpace(name, ws.ClientMessageType(messageType), map[string]any{
		"from": c.ID,
		"data": string(message),
	})...)
}

// WrapBinary 包装二进制消息处理器：空消息忽略，Space 广播消息类型分发给
// 当前空间，其余消息继续交给 next（Todo WS API 或示例回显）。
func (s *WSSpace) WrapBinary(next WSSpaceBinaryHandler) WSSpaceBinaryHandler {
	return func(messageType uint32, c *ws.Client, message *[]byte) error {
		if message == nil {
			return nil
		}
		if messageType == WSSpaceBroadcastMessageType {
			return s.Broadcast(c, messageType, *message)
		}
		return next(messageType, c, message)
	}
}
