# WebSocket API 方案（类 HTTP/gRPC 接入）

本文记录当前 wsx WebSocket 接入的 API 契约、自动注册、客户端调用与分层方案。
目标是在 WebSocket 上获得与 HTTP/gRPC 一致的使用体验：API 层声明服务端接口、
自动注册与客户端桩；service 层实现接口；server 层只负责传输适配。

## 分层结构

```text
api/todo/v1/todo_ws.go
  ├─ 手工维护的 WebSocket API 契约（非 protoc 生成物）
  ├─ 二进制消息头常量（10~16）
  ├─ TodoServiceWsServer 接口       // service.TodoService 直接实现
  ├─ RegisterTodoServiceWsServer    // 按消息头自动注册全部方法
  └─ TodoServiceWsClient            // 客户端桩

api/todo/v1/todo_ws_client.go
  └─ NewTodoServiceWsClientWithConnect *wsconnect.ClientConnect 客户端传输

internal/service/todo.go
  └─ TodoService（Go 原生方法，同时满足 TodoServiceWsServer）

internal/service/ws_space.go
  ├─ wsx Space 运行时示例（lobby，认证后加入）
  ├─ WSSpaceAuth / AuthenticatedWSSpaceAuth 准入策略
  ├─ NewWSSpace(name, auth) / NewLobbyWSSpace()
  ├─ WSSpaceLobbyName="lobby" / WSSpaceBroadcastMessageType=120
  └─ WSSpace.WrapBinary 将 Space 消息并入二进制分发链

internal/server/ws.go
  ├─ wsBinaryRegistrar 实现 TodoServiceWsRegistrar
  ├─ registerWsBiary 调用 RegisterTodoServiceWsServer 自动注册
  └─ 帧编解码 / 响应发送 / 错误事件 / 未注册消息回显

internal/biz/todo.go → internal/data/todo.go
  └─ 领域业务逻辑与持久化读写
```

## 二进制消息头

消息头常量定义于 `api/todo/v1/todo_ws.go`：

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
`echoWSBinary` 回显。Space 示例使用的广播消息头为 120（`service.WSSpaceBroadcastMessageType`），
与 Todo 契约（10~16）和回显示例（100）互不冲突。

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

Wire 使用 `NewWSServerWithStore` 注入 `*service.TodoService` 与 `*service.WSSpace`
（`service.ProviderSet` 注册 `NewLobbyWSSpace`，生成的 `wire_gen.go` 调用
`service.NewLobbyWSSpace()` 并传给 `server.NewWSServerWithStore`）；直接调用
`NewWSServer` 时未注入 Todo 服务保持回显示例行为，同时仍会通过
`service.NewLobbyWSSpace` 创建并注册默认 Lobby Space。server 只持有/委托
`*service.WSSpace`，测试可通过 `wsServerOptions.newSpace` 注入 Space 构造错误。

## 分层检查结论

当前模板的分层方向一致，未发现反向依赖：

- `api/`：只放 DTO/契约与客户端桩。`todo_ws.go` 是手工维护的 WebSocket 契约，
  因此不再使用 `.pb.go` 命名，避免与 protoc 生成物混淆；客户端桩依赖
  `wsx/connect`，与生成式 HTTP/gRPC 客户端依赖具体传输库属同类做法。
- `service/`：`TodoService` 负责 DTO ↔ DO 转换与请求校验，并实现
  `TodoServiceWsServer`；`ws_space.go` 的 `WSSpace` 作为 WebSocket 适配器持有
  Space 运行时状态（房间成员只随连接存在，不进入 biz/data）。
- `biz/`：只拥有 DO、用例和仓库接口；不导入 wsx、Space 或传输层类型。
- `data/`：只负责 DO ↔ PO 与持久化；Space 是连接运行时状态，不进入仓库/存储。
- `server/`：只负责 Kratos HTTP/gRPC 与 wsx 生命周期、路由、帧编解码；认证回调、
  二进制分发与 Space 注册委托给 `service.WSSpace`，不保存房间成员状态。
- `cmd/`：通过 Wire 装配各层；`service.ProviderSet` 注册 `NewLobbyWSSpace` 并
  注入 `WSServer`。

若未来需要由业务代码主动触发空间广播，建议在 `biz` 定义与 wsx 无关的端口接口，
由 `service.WSSpace` 提供适配实现；禁止 `biz`/`data` 直接导入 `wsx` 或持有
`*ws.Client`。

## Space 示例（模板内置 lobby）

`internal/service/ws_space.go` 提供一个可直接替换的 wsx Space 运行时示例，导出的
组件与方法如下：

- 常量：`WSSpaceLobbyName = "lobby"`、`WSSpaceBroadcastMessageType uint32 = 120`。
- 类型：`WSSpaceAuth` 接口（方法 `Auth(c *ws.Client) bool`）；默认实现
  `AuthenticatedWSSpaceAuth` 要求客户端已认证（`IsAuthenticated()`）；
  `WSSpaceBinaryHandler` 为二进制处理函数签名
  `func(messageType uint32, c *ws.Client, message *[]byte) error`。
- 构造：`NewWSSpace(name string, auth WSSpaceAuth) (*WSSpace, error)`（名称为空或
  `auth` 为 nil 返回错误）、`NewLobbyWSSpace() (*WSSpace, error)`（使用
  `WSSpaceLobbyName` 与 `AuthenticatedWSSpaceAuth`）。
- 方法：`Name()`（读取 `ws.Space.GetName()`）、`MemberCount()`、`Register(*ws.Server)`
  （调用 `Server.JoinSpace`，必须在 `Server.Start` 前调用）、`Join(*ws.Client)`、
  `Broadcast(c, messageType, message)`、`WrapBinary(next)`。

使用流程：

- **创建与注册**：`NewWSSpace(name, auth)` 接收 `WSSpaceAuth` 认证接口，便于后续
  多空间使用不同准入策略；`NewLobbyWSSpace()` 即使用默认认证策略创建 `lobby`。
  `NewWSServer` 在未注入 Space 时通过 `service.NewLobbyWSSpace` 自行创建默认
  Space，`NewWSServerWithStore` 由 Wire 注入 `*service.WSSpace`；两者都会在
  `ws.NewServer` 之后调用 `WSSpace.Register`。
- **加入**：认证成功（生产 `auth.Verifier` 或 dev/test 的
  `default_accept_auth=true`）后，`OnAuth` 回调在认证处理器成功返回后执行
  `WSSpace.Join`；认证失败不加入空间。
- **广播**：客户端发送二进制消息头 `WSSpaceBroadcastMessageType`（120），payload
  由 `WSSpace.WrapBinary` 分发并封装为 `{"from":<client_id>,"data":"<raw payload>"}`
  广播给空间内其他成员；`Broadcast` 使用空间名称调用 `Client.SendAllSpace`，
  默认排除发送者。未加入空间的客户端发送该消息会返回
  `ws: client is not in space`，不会触发广播；`WrapBinary` 对 `nil` 消息直接忽略，
  其他消息头继续交给 `next`（Todo WS API 或示例回显）。
- **成员清理**：连接关闭后由 wsx 清理空间成员关系；模板不持久化 Space，也不为
  其提供 Repo/数据库表。
- **扩展方式**：需要多房间/权限模型时，可用 `NewWSSpace(name, auth)` 为不同房间
  提供自定义 `WSSpaceAuth` 实现：

  ```go
  type roomAuth struct{}

  func (roomAuth) Auth(c *ws.Client) bool { return c.IsAuthenticated() }

  room, err := service.NewWSSpace("room-a", roomAuth{})
  ```

  当前 `WSServer` 只注入并自动加入单个 `WSSpace`；多空间同时接入时需扩展
  `WSServer` 的构造与 `OnAuth` 加入/消息路由逻辑，仍然把这些运行时状态留在
  `service`/`server` 适配层，不要放进 `biz`/`data`。持久房间/权限模型如需落库，
  应通过 `biz` 定义与 wsx 无关的接口，再由 `data` 持久化。

相关常量与方法导出在 `internal/service` 包中，测试和同仓示例可直接引用；生产客户端
也可以按“二进制消息头 120 + JSON payload”的契约对接。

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
- `internal/service/ws_space_test.go`：Space 创建/注册/加入/广播错误、二进制分发
  以及两个真实客户端之间的空间加入与广播。
- `internal/server/ws_space_test.go`：`WSServer` 的 Space 构造/注册错误与经
  `WSServer` 的空间广播。
- `internal/server` 与 `internal/service` 包覆盖率保持 100%。
