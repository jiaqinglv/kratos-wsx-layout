# WebSocket API 方案（类 HTTP/gRPC 接入）

本文记录当前 wsx WebSocket 接入的 API 契约、自动注册、客户端调用与分层方案。
目标是在 WebSocket 上获得与 HTTP/gRPC 一致的使用体验：API 层声明服务端接口、
自动注册与客户端桩；service 层实现接口；server 层只负责传输适配。

## 分层结构

```text
api/todo/v1/todo_ws.pb.go
  ├─ 二进制消息头常量（10~16）
  ├─ TodoServiceWsServer 接口       // service.TodoService 直接实现
  ├─ RegisterTodoServiceWsServer    // 按消息头自动注册全部方法
  └─ TodoServiceWsClient            // 客户端桩

api/todo/v1/todo_ws_client.go
  └─ NewTodoServiceWsClientWithConnect *wsconnect.ClientConnect 客户端传输

internal/service/todo.go
  └─ TodoService（Go 原生方法，同时满足 TodoServiceWsServer）

internal/server/ws.go
  ├─ wsBinaryRegistrar 实现 TodoServiceWsRegistrar
  ├─ registerWsBiary 调用 RegisterTodoServiceWsServer 自动注册
  └─ 帧编解码 / 响应发送 / 错误事件 / 未注册消息回显

internal/biz/todo.go → internal/data/todo.go
  └─ 领域业务逻辑与持久化读写
```

## 二进制消息头

消息头常量定义于 `api/todo/v1/todo_ws.pb.go`：

| 常量 | 值 | 对应方法 |
|---|---|---|
| `OperationTodoServiceCreateTodoMessageType` | 10 | `CreateTodo` |
| `OperationTodoServiceDeleteTodoMessageType` | 11 | `DeleteTodo` |
| `OperationTodoServiceGetTodoMessageType` | 12 | `GetTodo` |
| `OperationTodoServiceListTodosMessageType` | 13 | `ListTodos` |
| `OperationTodoServiceSyncTodosMessageType` | 14 | `SyncTodos` |
| `OperationTodoServiceUpdateTodoMessageType` | 15 | `UpdateTodo` |
| `OperationTodoServiceWatchTodosMessageType` | 16 | `WatchTodos` |

`TodoServiceWsOperation(messageType)` 提供消息头到操作名的映射；未注册的消息头继续走
`echoWSBinary` 回显。

## 编解码与协议

- 请求帧：支持 protobuf 二进制与 protojson 两种负载；先尝试 `proto.Unmarshal`，
  失败后回退 `protojson.Unmarshal`。
- 响应帧：与请求编码保持一致；protobuf 请求使用原始 wsx 二进制帧（v1/v2），
  protojson 请求使用 `SendData` JSON 负载。
- 错误：当前通过 `todo.error` 文本事件返回 `{code, reason, message}`，
  由 `sendWSBinaryError` 归一化后发送。
- 流式方法：`SyncTodos`/`WatchTodos` 在当前帧模型下将单次请求适配为流式服务
  调用并收集事件，逐条以同一消息头返回；每个响应帧都是可独立解析的 `TodoEvent`。

## 服务端接入

`service.TodoService` 直接实现 `TodoServiceWsServer`：

```go
var _ v1.TodoServiceWsServer = (*service.TodoService)(nil)
```

传输层只需实现 `TodoServiceWsRegistrar`：

```go
type wsBinaryRegistrar struct {
	handlers map[uint32]v1.WsBinaryHandler
}

func (r *wsBinaryRegistrar) RegisterWsBinary(messageType uint32, handler v1.WsBinaryHandler) {
	if r.handlers == nil {
		r.handlers = make(map[uint32]v1.WsBinaryHandler)
	}
	r.handlers[messageType] = handler
}
```

`registerWsBiary` 中完成自动注册：

```go
registrar := &wsBinaryRegistrar{}
v1.RegisterTodoServiceWsServer(registrar, todo)
```

Wire 使用 `NewWSServerWithStore` 注入 `*service.TodoService`；未注入服务时保持
`NewWSServer` 的回显示例行为。

## 客户端调用

客户端桩支持两种构造方式：

1. 自定义调用器实现 `TodoServiceWsCaller`：

```go
client := v1.NewTodoServiceWsClient(myCaller)
todo, err := client.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "demo"}})
```

2. 直接使用 wsx/connect：

```go
client := v1.NewTodoServiceWsClientWithConnect(connectClient)
todo, err := client.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "demo"}})
```

`TodoServiceWsClient` 当前提供 `CreateTodo`、`DeleteTodo`、`GetTodo`、`ListTodos`、
`UpdateTodo`；`NewTodoServiceWsClientWithConnect` 会占用连接的 `OnBinaryMessage`
与 `todo.error` 事件回调，多个调用串行执行。

## 传输适配细节

- `registerWsBiary` 在 server 层仅做：取注册的 handler → 调用 → 发送响应/错误。
- 未注册消息头（如 100）走 `echoWSBinary`，未注册文本事件走 `echoWSText`。
- `sendWSBinaryReply` 根据 `WsBinaryReply.Binary` 决定 protojson 或 protobuf 编码。
- `encodeWSBinaryFrame` 支持 `v1`（4 字节头）与 `v2`（8 字节头）原始帧。

## 测试

- `api/todo/v1/todo_ws_test.go`：注册表、Watch/Sync 处理器、客户端桩调用。
- `internal/server/ws_transport_test.go`：客户端真实连接调用、响应/错误发送、未注册回显。
- `internal/server` 包覆盖率保持 100%。
