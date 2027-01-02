// 手工维护的 WebSocket API 契约：消息头、服务端接口、自动注册与客户端桩。
// 服务端实现 TodoServiceWsServer（service.TodoService 可直接实现），传输层实现
// TodoServiceWsRegistrar 即可通过 RegisterTodoServiceWsServer 自动注册全部方法。
package v1

import (
	"context"
	"errors"
	"io"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// WebSocket 二进制消息头，数值避开 wsx 内置类型（1-6）与示例回显 100。
const (
	// OperationTodoServiceCreateTodoMessageType 是 CreateTodo 的消息头。
	OperationTodoServiceCreateTodoMessageType uint32 = 10
	// OperationTodoServiceDeleteTodoMessageType 是 DeleteTodo 的消息头。
	OperationTodoServiceDeleteTodoMessageType uint32 = 11
	// OperationTodoServiceGetTodoMessageType 是 GetTodo 的消息头。
	OperationTodoServiceGetTodoMessageType uint32 = 12
	// OperationTodoServiceListTodosMessageType 是 ListTodos 的消息头。
	OperationTodoServiceListTodosMessageType uint32 = 13
	// OperationTodoServiceSyncTodosMessageType 是 SyncTodos 的消息头。
	OperationTodoServiceSyncTodosMessageType uint32 = 14
	// OperationTodoServiceUpdateTodoMessageType 是 UpdateTodo 的消息头。
	OperationTodoServiceUpdateTodoMessageType uint32 = 15
	// OperationTodoServiceWatchTodosMessageType 是 WatchTodos 的消息头。
	OperationTodoServiceWatchTodosMessageType uint32 = 16
)

// TodoServiceWsOperations 是二进制消息头到 API 操作名的注册表。
var TodoServiceWsOperations = map[uint32]string{
	OperationTodoServiceCreateTodoMessageType: "CreateTodo",
	OperationTodoServiceDeleteTodoMessageType: "DeleteTodo",
	OperationTodoServiceGetTodoMessageType:    "GetTodo",
	OperationTodoServiceListTodosMessageType:  "ListTodos",
	OperationTodoServiceSyncTodosMessageType:  "SyncTodos",
	OperationTodoServiceUpdateTodoMessageType: "UpdateTodo",
	OperationTodoServiceWatchTodosMessageType: "WatchTodos",
}

// TodoServiceWsOperation 返回二进制消息头对应的 API 操作名。
func TodoServiceWsOperation(messageType uint32) (string, bool) {
	operation, ok := TodoServiceWsOperations[messageType]
	return operation, ok
}

// TodoServiceWsServer 是 WebSocket 传输的服务端接口，service.TodoService 实现它。
type TodoServiceWsServer interface {
	CreateTodo(context.Context, *CreateTodoRequest) (*Todo, error)
	DeleteTodo(context.Context, *DeleteTodoRequest) (*emptypb.Empty, error)
	GetTodo(context.Context, *GetTodoRequest) (*Todo, error)
	ListTodos(context.Context, *ListTodosRequest) (*TodoSet, error)
	SyncTodos(TodoService_SyncTodosServer) error
	UpdateTodo(context.Context, *UpdateTodoRequest) (*Todo, error)
	WatchTodos(*WatchTodosRequest, TodoService_WatchTodosServer) error
}

// WsBinaryReply 是处理函数返回的响应 DTO 与请求编码标记。
type WsBinaryReply struct {
	// Message 是响应消息体。
	Message proto.Message
	// Binary 为 true 时按 protobuf 编码，否则按 protojson 编码。
	Binary bool
}

// WsBinaryHandler 是单条二进制请求处理函数。
type WsBinaryHandler func(ctx context.Context, payload []byte) ([]WsBinaryReply, error)

// TodoServiceWsRegistrar 由 WebSocket 传输层实现，用于注册消息头处理器。
type TodoServiceWsRegistrar interface {
	RegisterWsBinary(messageType uint32, handler WsBinaryHandler)
}

// RegisterTodoServiceWsServer 按消息头自动注册 TodoServiceWsServer 的全部方法。
func RegisterTodoServiceWsServer(registrar TodoServiceWsRegistrar, srv TodoServiceWsServer) {
	registrar.RegisterWsBinary(OperationTodoServiceCreateTodoMessageType, unaryHandler[CreateTodoRequest, *Todo](func(ctx context.Context, req *CreateTodoRequest) (*Todo, error) {
		return srv.CreateTodo(ctx, req)
	}))
	registrar.RegisterWsBinary(OperationTodoServiceDeleteTodoMessageType, unaryHandler[DeleteTodoRequest, *emptypb.Empty](func(ctx context.Context, req *DeleteTodoRequest) (*emptypb.Empty, error) {
		return srv.DeleteTodo(ctx, req)
	}))
	registrar.RegisterWsBinary(OperationTodoServiceGetTodoMessageType, unaryHandler[GetTodoRequest, *Todo](func(ctx context.Context, req *GetTodoRequest) (*Todo, error) {
		return srv.GetTodo(ctx, req)
	}))
	registrar.RegisterWsBinary(OperationTodoServiceListTodosMessageType, unaryHandler[ListTodosRequest, *TodoSet](func(ctx context.Context, req *ListTodosRequest) (*TodoSet, error) {
		return srv.ListTodos(ctx, req)
	}))
	registrar.RegisterWsBinary(OperationTodoServiceUpdateTodoMessageType, unaryHandler[UpdateTodoRequest, *Todo](func(ctx context.Context, req *UpdateTodoRequest) (*Todo, error) {
		return srv.UpdateTodo(ctx, req)
	}))
	registrar.RegisterWsBinary(OperationTodoServiceSyncTodosMessageType, func(ctx context.Context, payload []byte) ([]WsBinaryReply, error) {
		req := &SyncTodoRequest{}
		binary, err := decodeWsMessage(payload, req)
		if err != nil {
			return nil, err
		}
		stream := &wsSyncServerStream{ctx: ctx, req: req}
		if err := srv.SyncTodos(stream); err != nil {
			return nil, err
		}
		replies := make([]WsBinaryReply, 0, len(stream.events))
		for _, event := range stream.events {
			replies = append(replies, WsBinaryReply{Message: event, Binary: binary})
		}
		return replies, nil
	})
	registrar.RegisterWsBinary(OperationTodoServiceWatchTodosMessageType, func(ctx context.Context, payload []byte) ([]WsBinaryReply, error) {
		req := &WatchTodosRequest{}
		binary, err := decodeWsMessage(payload, req)
		if err != nil {
			return nil, err
		}
		stream := &wsWatchServerStream{ctx: ctx}
		if err := srv.WatchTodos(req, stream); err != nil {
			return nil, err
		}
		replies := make([]WsBinaryReply, 0, len(stream.events))
		for _, event := range stream.events {
			replies = append(replies, WsBinaryReply{Message: event, Binary: binary})
		}
		return replies, nil
	})
}

func unaryHandler[Req any, Resp proto.Message](call func(context.Context, *Req) (Resp, error)) WsBinaryHandler {
	return func(ctx context.Context, payload []byte) ([]WsBinaryReply, error) {
		req := new(Req)
		binary, err := decodeWsMessage(payload, any(req).(proto.Message))
		if err != nil {
			return nil, err
		}
		reply, err := call(ctx, req)
		if err != nil {
			return nil, err
		}
		return []WsBinaryReply{{Message: reply, Binary: binary}}, nil
	}
}

// TodoServiceWsClient 是 WebSocket 服务客户端接口，调用方式与 HTTP/gRPC Client 一致。
type TodoServiceWsClient interface {
	CreateTodo(context.Context, *CreateTodoRequest) (*Todo, error)
	DeleteTodo(context.Context, *DeleteTodoRequest) (*emptypb.Empty, error)
	GetTodo(context.Context, *GetTodoRequest) (*Todo, error)
	ListTodos(context.Context, *ListTodosRequest) (*TodoSet, error)
	UpdateTodo(context.Context, *UpdateTodoRequest) (*Todo, error)
}

// TodoServiceWsCaller 由 WebSocket 客户端传输层实现。
type TodoServiceWsCaller interface {
	Invoke(ctx context.Context, messageType uint32, req proto.Message, resp proto.Message) error
}

type todoServiceWsClient struct {
	caller TodoServiceWsCaller
}

// NewTodoServiceWsClient 创建 WebSocket 客户端。
func NewTodoServiceWsClient(caller TodoServiceWsCaller) TodoServiceWsClient {
	return &todoServiceWsClient{caller: caller}
}

func (c *todoServiceWsClient) CreateTodo(ctx context.Context, req *CreateTodoRequest) (*Todo, error) {
	reply := &Todo{}
	if err := c.caller.Invoke(ctx, OperationTodoServiceCreateTodoMessageType, req, reply); err != nil {
		return nil, err
	}
	return reply, nil
}

func (c *todoServiceWsClient) DeleteTodo(ctx context.Context, req *DeleteTodoRequest) (*emptypb.Empty, error) {
	reply := &emptypb.Empty{}
	if err := c.caller.Invoke(ctx, OperationTodoServiceDeleteTodoMessageType, req, reply); err != nil {
		return nil, err
	}
	return reply, nil
}

func (c *todoServiceWsClient) GetTodo(ctx context.Context, req *GetTodoRequest) (*Todo, error) {
	reply := &Todo{}
	if err := c.caller.Invoke(ctx, OperationTodoServiceGetTodoMessageType, req, reply); err != nil {
		return nil, err
	}
	return reply, nil
}

func (c *todoServiceWsClient) ListTodos(ctx context.Context, req *ListTodosRequest) (*TodoSet, error) {
	reply := &TodoSet{}
	if err := c.caller.Invoke(ctx, OperationTodoServiceListTodosMessageType, req, reply); err != nil {
		return nil, err
	}
	return reply, nil
}

func (c *todoServiceWsClient) UpdateTodo(ctx context.Context, req *UpdateTodoRequest) (*Todo, error) {
	reply := &Todo{}
	if err := c.caller.Invoke(ctx, OperationTodoServiceUpdateTodoMessageType, req, reply); err != nil {
		return nil, err
	}
	return reply, nil
}

func decodeWsMessage(payload []byte, message proto.Message) (bool, error) {
	if err := proto.Unmarshal(payload, message); err == nil {
		return true, nil
	}
	if err := protojson.Unmarshal(payload, message); err != nil {
		return false, err
	}
	return false, nil
}

type wsServerStreamBase struct {
	ctx context.Context
}

func (s *wsServerStreamBase) SetHeader(metadata.MD) error  { return nil }
func (s *wsServerStreamBase) SendHeader(metadata.MD) error { return nil }
func (s *wsServerStreamBase) SetTrailer(metadata.MD)       {}
func (s *wsServerStreamBase) Context() context.Context     { return s.ctx }
func (s *wsServerStreamBase) SendMsg(any) error            { return errors.New("ws: SendMsg unsupported") }
func (s *wsServerStreamBase) RecvMsg(any) error            { return errors.New("ws: RecvMsg unsupported") }

type wsWatchServerStream struct {
	wsServerStreamBase
	events []*TodoEvent
}

func (s *wsWatchServerStream) Send(event *TodoEvent) error {
	s.events = append(s.events, event)
	return nil
}

type wsSyncServerStream struct {
	wsServerStreamBase
	req    *SyncTodoRequest
	sent   bool
	events []*TodoEvent
}

func (s *wsSyncServerStream) Recv() (*SyncTodoRequest, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return s.req, nil
}

func (s *wsSyncServerStream) Send(event *TodoEvent) error {
	s.events = append(s.events, event)
	return nil
}
