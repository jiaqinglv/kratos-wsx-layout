package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	ws "github.com/jiaqinglv/wsx"
	wsconnect "github.com/jiaqinglv/wsx/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// wsxTodoCaller 基于 wsx/connect 实现 TodoServiceWsCaller：
// 请求/响应使用 protojson 编码的二进制帧，消息头为 TODO 操作常量。
type wsxTodoCaller struct {
	conn   *wsconnect.ClientConnect
	mu     sync.Mutex
	result chan wsxCallResult
	errCh  chan error
}

type wsxCallResult struct {
	messageType uint32
	payload     []byte
}

// NewTodoServiceWsClientWithConnect 使用已连接的 wsx 客户端创建 TodoServiceWsClient。
// 注意：会覆盖 conn 的 OnBinaryMessage 回调与 todo.error 事件回调。
func NewTodoServiceWsClientWithConnect(conn *wsconnect.ClientConnect) TodoServiceWsClient {
	caller := &wsxTodoCaller{
		conn:   conn,
		result: make(chan wsxCallResult, 1),
		errCh:  make(chan error, 1),
	}
	conn.SetOnBinaryMessage(func(messageType uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if message == nil {
			return nil
		}
		select {
		case caller.result <- wsxCallResult{messageType: messageType, payload: append([]byte(nil), (*message)...)}:
		default:
		}
		return nil
	})
	conn.On("todo.error", func(payload *[]byte) error {
		if payload == nil {
			return nil
		}
		var data struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(*payload, &data)
		err := fmt.Errorf("ws todo error: reason=%s message=%s", data.Reason, data.Message)
		select {
		case caller.errCh <- err:
		default:
		}
		return nil
	})
	return NewTodoServiceWsClient(caller)
}

func (c *wsxTodoCaller) Invoke(ctx context.Context, messageType uint32, req proto.Message, resp proto.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	payload, err := protojson.Marshal(req)
	if err != nil {
		return err
	}
	if err := c.conn.SendData(ws.ClientMessageType(messageType), json.RawMessage(payload)); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-c.errCh:
		return err
	case result := <-c.result:
		if result.messageType != messageType {
			return errors.New("ws: unexpected response message type")
		}
		return protojson.Unmarshal(result.payload, resp)
	}
}
