# wsx WebSocket 集成

模板通过 `github.com/jiaqinglv/wsx` 在现有 Kratos HTTP 服务上提供 WebSocket 能力。
对外连接与升级路由由 Kratos HTTP 监听并分发给 wsx；仓库内 Kratos HTTP 未配置 TLS，
生产环境的 TLS 必须在 Ingress/网关等前置层终止（或另行添加 TLS ServerOption），
wsx 自身的 `RequireTLS`/代理解析等设置也未接入本模板配置。wsx 负责协议帧、认证
回调、心跳、连接管理、消息回调与客户端关闭；传输适配代码位于
`internal/server/ws.go`，Space 运行时示例位于 `internal/service/ws_space.go`。

## 依赖与版本说明

- `go.mod` 中固定为：

```text
github.com/jiaqinglv/wsx v0.0.0-20270102112402-971255f5acc3
```

- 该伪版本对应 wsx `v2.3.0` 之后的 main 提交（`971255f`，包含 v2.3.0 的
  性能架构整改、消息路由 API、Kratos `StartHandlerOnly`/`MountedServer` 规范对齐
  以及 gin 依赖 CVE 修复）。wsx 模块路径尚未带 `/v2` 后缀，Go 模块校验不接受
  直接引用 v2 tag，因此模板以伪版本锁定；wsx 发布符合 Go 模块语义的正式版本后，
  可替换为正式版本号并执行 `go mod tidy`。
- 接入使用 wsx 的可选适配包 `github.com/jiaqinglv/wsx/adapters/kratos`；根包保持
  框架无关的 `ws.Server` 与标准库 `http.Handler` 入口。

## 架构

```text
client --ws/wss--> Kratos HTTP :8000 (ws.path=/ws)
                         │  kratosadapter.RegisterPath(srv, path, ws.Server)
                         ▼
                   ws.Server.UpgradeHTTP
                         │  hijack 后的长连接由 wsx 管理
                         ▼
             ws.Client（心跳/读空闲/发送队列/AUTH）

wsx 生命周期：MountedServer.Start → StartHandlerOnly（不绑定监听；ws.addr 仅用于配置校验）
```

- **WSServer 适配器**：`internal/server/ws.go` 的 `WSServer` 包装 `*ws.Server`，
  实现 Kratos `transport.Server` 的 `Start`/`Stop`，生命周期委托
  `kratosadapter.MountedServer`（`Start` 调用 `ws.Server.StartHandlerOnly`，
  不绑定内部监听）。`NewWSServer` 根据 `ws` 配置构造 `ws.WSConfig`，注册
  `OnAuth`、`SetOnBinaryMessage`（wsx v2.3.0 起 `OnBinaryMessage` 公开字段已移除，
  统一通过 `SetOnBinaryMessage` 或 `BinaryRouter` 发布处理器）、`OnTextMessage`、
  `OnClosed` 与连接建立回调。`ws.enabled=false` 时返回空壳对象，`Start`/`Stop`
  为空操作，`Path()`/`Addr()` 返回空字符串；启用时 handler-only 模式不监听网络，
  `Addr()` 也始终为空字符串。
- **Kratos HTTP 路由**：`NewHTTPServerWithStore` 将 `ws.path`（默认 `/ws`）交给
  `streamLifecycleFilter`，并在业务 HTTP 路由之后调用
  `kratosadapter.RegisterPath(srv, path, wsServer)` 经 `srv.Handle` 注册升级入口。
  该路由只经过 Kratos HTTP filter 链（`RequestContext`、安全响应头、i18n、
  recovery、敏感头清理、按配置启用的 CORS、Request-ID、ClientIP 与长连接生命周期），
  不经过 Kratos 一元 service middleware（Bearer 鉴权、限流、幂等、一元超时、
  tracing/metrics/慢请求日志与统一响应信封）；连接建立/关闭日志由 wsx 回调中的
  `slog` 输出。`server.http.timeout` 的一元超时中间件不会作用于该路由，且服务
  通过 `http.Timeout(0)` 关闭了 Kratos 默认的 1 秒服务级超时，避免截断升级握手
  与长连接。
- **handler-only 生命周期**：`WSServer.Start` 经 `kratosadapter.MountedServer`
  调用 `ws.Server.StartHandlerOnly`，只启动状态机/心跳等生命周期，不绑定网络
  端口；对外监听完全由 Kratos HTTP 承担。`ws.addr` 仅用于满足 wsx 配置校验
  （wsx 要求非空合法地址，代码在空值时回退 `127.0.0.1:0`）；模板启动校验仍要求
  `ws.addr` 主机为回环地址（`localhost`、`127.0.0.0/8` 或 `::1`），
  `0.0.0.0:0`、`:0` 与公网地址会启动失败。该配置不会产生监听端口，但仍应保持
  回环默认值，避免被误用于独立监听场景。
- **装配**：`WSServer` 在 `internal/server.ProviderSet` 注册，由 Wire 注入
  `cmd/kratos-wsx-layout/wire_gen.go`；`service.ProviderSet` 注册
  `NewLobbyWSSpace`，Wire 调用 `service.NewLobbyWSSpace()` 创建 `*service.WSSpace`
  并传给 `server.NewWSServerWithStore(bootstrap, logger, verifier, todoService,
  wsSpace)`。`WSServer` 只持有/委托 `*service.WSSpace`，`wsServerOptions.newSpace`
  默认指向 `service.NewLobbyWSSpace`（测试可注入 Space 构造错误）。
  `main.newApp` 将 `wsServer` 与其他 `transport.Server` 一起交给 Kratos 管理。
- **停机与长连接跟踪**：`ws.path` 被纳入 `internal/server/http.go` 的
  `streamLifecycleFilter`，但该过滤器只覆盖升级请求处理器的生命周期；wsx
  `UpgradeHTTP` 在 hijack 后立即返回，因此过滤器不会跟踪已建立的 wsx 连接。
  应用 `BeforeStop` 调用 `server.ShutdownStreams()` 后：
  - 新的 `/ws` 请求（包括升级请求）由 filter 立即以统一错误信封返回 `503`
    （reason `SHUTTING_DOWN`）；
  - 若停机恰好发生在升级处理过程中，`streamResponseWriter` 会关闭已 hijack 的
    底层连接；
  - 已建立的 wsx 连接不会由 `ShutdownStreams` 直接关闭，而是由 `WSServer.Stop`
    调用 `ws.Server.Stop` 关闭客户端连接并清理资源。Kratos 应用停机时
    `WSServer` 与 HTTP server 作为并列的 `transport.Server` 并发执行 `Stop`，
    整体等待受 `StopTimeout`（15s）约束，随后执行清理函数。

## 配置参考

字段定义位于 `internal/conf/conf.proto` 的 `WS`，默认值位于
`configs/config.yaml`，`dev`/`test` 覆盖文件见 `configs/config.dev.yaml` 与
`configs/config.test.yaml`。`dev`/`test` 将 `ws.default_accept_auth` 显式设为
`true`，`configs/config.yaml` 与生产默认保持 `false`。

| 字段 | 说明 | 默认值（`config.yaml`） | 校验/说明 |
|---|---|---|---|
| `ws.enabled` | 启用 wsx WebSocket 服务 | `${WS_ENABLED:true}` | 关闭时跳过路由注册与生命周期 |
| `ws.path` | Kratos HTTP 上的升级路径 | `/ws` | 非空时必须以 `/` 开头；代码在空值时回退 `/ws` |
| `ws.addr` | wsx 配置校验地址（handler-only 模式不绑定监听端口） | `127.0.0.1:0` | 必须为 `host:port`，主机仅允许 `localhost`、`127.0.0.0/8` 或 `::1`；空值由代码回退 `127.0.0.1:0` |
| `ws.protocol_version` | 协议版本：`auto`、`v1` 或 `v2` | `auto` | 其他值启动校验失败；空值由 wsx 归一化为 `auto`；`auto` 优先 v2 并兼容 v1 |
| `ws.max_connections` | 最大连接数 | `10000` | 不可为负；`0` 使用 wsx 默认值 10000 |
| `ws.max_message_size` | 单帧最大字节数 | `4194304`（4MB） | 不可为负；`0` 使用 wsx 默认 4MB；wsx 固定上限 4MB |
| `ws.enable_heartbeat` | 启用心跳检测 | `true` | — |
| `ws.heartbeat_sleep_time` | 心跳扫描间隔（毫秒） | `1000` | 不可为负；`0` 使用 wsx 默认 1000 |
| `ws.heartbeat_time_seconds` | 已认证连接心跳超时（秒） | `5` | 不可为负；`0` 使用 wsx 默认 5 |
| `ws.idle_timeout` | 已认证连接读空闲超时（秒） | `60` | `-1` 禁用；其他负值启动校验失败；`0` 使用 wsx 默认 60 |
| `ws.send_queue_size` | 每连接发送队列长度 | `256` | 不可为负；`0` 使用 wsx 默认 256 |
| `ws.write_timeout_seconds` | 单次写超时（秒） | `10` | 不可为负；`0` 使用 wsx 默认 10 |
| `ws.auth_timeout_seconds` | 未认证连接绝对认证超时（秒） | `10` | 不可为负；`0` 使用 wsx 默认 10 |
| `ws.allow_all_origins` | 允许任意 Origin | `false` | `false` 时仅允许同源；无 `Origin` 的非浏览器客户端放行 |
| `ws.default_accept_auth` | 未校验 token 时默认放行 AUTH | `false`（dev/test 为 `true`） | **仅用于本地开发**；`auth.enabled=true` 时必须为 `false`（启动校验拒绝），且 `NewWSServer` 在 auth 启用时忽略该值；生产保持 `false` |

环境变量 `WS_ENABLED` 用于开关 WebSocket；其他字段可通过共享 `KRATOS_*` 环境
变量源覆盖（例如 `KRATOS_WS_DEFAULT_ACCEPT_AUTH`），或直接修改配置文件。启动
时 `internal/conf/validate.go` 的 `validateWS` 校验路径、回环地址、协议版本、
各超时/容量字段以及 `auth.enabled` 与 `ws.default_accept_auth` 的组合，非法
配置会立即启动失败。`ws.default_accept_auth` 仅在 `auth.enabled=false` 时生效：
`NewWSServer` 按 `default_accept_auth && !auth.enabled` 计算实际值，即使绕过
启动校验也不会在启用 auth 时放行未校验的 AUTH。

完整字段表另见 [配置与运行时参考](configuration.md) 的 `ws` 小节。

## 认证流程

WebSocket 路由不使用 HTTP `Authorization: Bearer` 中间件；认证通过 wsx AUTH
帧与 `auth.Verifier` 完成：

1. 客户端连接 `ws://<host>:<http-port>/ws`（或 TLS 终止后的 `wss://`）并启动
   wsx 客户端读循环/心跳（客户端示例见 `example/echo-client`）。
2. 客户端发送 wsx AUTH 帧，payload 为 JSON 编码的 `ws.ClientAuthMessage`：

   ```json
   {"type":0,"id":2001,"timestamp":1700000000,"token":"<token>"}
   ```

   字段包括 `type`（`ClientType`）、`id`（客户端 ID）、`timestamp` 与 `token`。
   `connect` 客户端可直接使用 `ClientAuthMessage` 加 `SendAuthData`。
3. 服务端 `OnAuth` 回调（`internal/server/ws.go` 的 `newWSAuthHandler`）处理：
   - `ws.default_accept_auth=true` 且 `auth.enabled=false`：直接 `c.SetAuth(true)`，
     不解析也不校验 token，仅用于本地联调；
   - 否则 AUTH 数据必须非空，能通过 `ws.ParseClientAuthMessage` 解析，token
     非空白且 `auth.Verifier` 非 nil；随后调用 `verifier.Verify(ctx, token)`，
     失败返回错误拒绝认证；成功后若返回的 `Principal.Subject` 非空，会调用
     `c.ReName(principal.Subject)` 将 wsx 客户端名设为该 subject，再调用
     `c.SetAuth(true)`；
   - 认证成功后 `OnAuth` 继续调用 `WSSpace.Join` 将客户端加入注入的 Space（默认
     `lobby`），加入失败同样返回错误。认证失败不会加入空间。
4. `auth.Verifier` 由 `cmd/kratos-wsx-layout/providers.go` 的
   `newAuthVerifier` 构造：
   - `auth.enabled=false`：返回空的 `auth.Chain{}`，`Verify` 没有可用校验器，
     此时只有 `ws.default_accept_auth=true` 才能放行；
   - `auth.enabled=true`：按 **JWT → Session（可选）→ OAuth2（可选）** 顺序
     组成 `auth.Chain`。JWT 使用 `auth.issuer`/`auth.secret`/`auth.ttl`；
     `auth.session_enabled`（默认 `true`）启用进程内 Session（`session_ttl`）；
     `auth.oauth2.enabled` 启用 RFC 7662 Token Introspection（端点、客户端凭据
     与超时）。JWT 形态 token 不会外发到 OAuth2 Introspection。
5. 生产环境必须保持 `ws.default_accept_auth=false` 并启用 `auth.enabled=true`
   （提供 `JWT_SECRET` 等配置），客户端在 AUTH 帧的 `Token` 中携带有效凭据，
   而不是示例中的 `demo-token`。

注意：AUTH 校验只在连接认证时执行一次，连接存活期间不会重新检查 token 过期或
会话撤销；`newWSAuthHandler` 使用 `context.Background()`，wsx 通过
`ws.auth_timeout_seconds` 约束未认证连接的认证等待时间。关联 TTL 与令牌过期语义
见“常见问题”的 TTL 小节。

## 示例回调与替换位置

`internal/server/ws.go` 中的示例回调仅用于演示接入，实际项目应在
`NewWSServer` 的 `ws.NewServer` 选项回调中替换为业务逻辑：

- `echoWSBinary(messageType, c, message)`：收到二进制消息后按原消息类型
  `c.SendData(ws.ClientMessageType(messageType), string(*message))` 回显；`nil`
  payload 直接忽略。实际注册链为 `space.WrapBinary(registerWsBiary(...))`，
  Space 广播消息头（120）在内置 `service.WSSpace` 中处理，其余消息头进入 Todo
  WS 分发或回显；业务可在 `SetOnBinaryMessage` 中继续路由到 `service`/`biz` 或
  自定义空间广播。
- `echoWSText(c, eventName, message)`：收到 `SYS_MESSAGE`/文本事件后，以
  `ws.SYS_MESSAGE` 回显 `ws.EventMessage{EventName: eventName, Data: *message}`；
  可替换为 `OnTextMessage` 事件名分发、业务处理或自定义 `OnEventMessage`。
- `OnAuth`：由 `newWSAuthHandler` 完成认证决策后调用 `space.Join(c)`；替换为项目
  自己的认证决策时，如仍需要 Space 能力，应在认证成功后自行调用
  `WSSpace.Join`，或在其中补充会话恢复/权限映射。
- `OnClosed` 与连接建立回调：当前打印 `client_id` 日志，可按需清理连接状态、
  取消订阅或记录指标。

回调运行在 wsx 回调/连接处理链路中，应避免长时间阻塞；需要耗时业务处理时
应尽快入队或交给有界并发池，并注意发送队列容量与慢消费者行为。

## Space 示例（lobby）

模板内置一个位于 `internal/service/ws_space.go` 的 wsx Space 运行时示例，用于
演示按空间广播，同时保持分层边界：Space 绑定 `*ws.Server`/`*ws.Client`，属于
WebSocket 传输适配器运行时状态，由 `service` 层持有，禁止进入 `biz`/`data`。

- **创建与准入**：`NewWSSpace(name string, auth WSSpaceAuth)` 接受名称与准入策略
  接口（`Auth(c *ws.Client) bool`）；名称为空或 `auth` 为 nil 返回错误。
  `AuthenticatedWSSpaceAuth` 是默认策略（要求 `c.IsAuthenticated()`），
  `NewLobbyWSSpace()` 使用 `WSSpaceLobbyName = "lobby"` 与默认策略创建模板内置
  Lobby Space。`WSSpace.Name` 从 `ws.Space.GetName()` 读取名称，不再重复保存。
- **注册与加入**：`WSSpace.Register(srv *ws.Server)` 调用 `Server.JoinSpace`，在
  `ws.NewServer` 之后、服务启动之前执行；`WSSpace.Join(c *ws.Client)` 在 `OnAuth`
  认证成功后调用。`WSSpace.MemberCount()` 返回当前成员数，测试用其等待客户端入组。
- **二进制分发与广播**：`WSServer` 通过 `SetOnBinaryMessage` 注册
  `space.WrapBinary(registerWsBiary(...))`。`WrapBinary` 忽略 `nil` 消息：消息头为
  `WSSpaceBroadcastMessageType`（120）时调用 `WSSpace.Broadcast`，将其余消息交给
  `next`（Todo WS API 或 `echoWSBinary`）。`Broadcast` 校验 `c.GetSpace(name)`
  是否为该 Space，未入组客户端返回 `ws: client is not in space`；校验通过后按空间
  名称调用 `Client.SendAllSpace` 排除发送者，并将消息封装为
  `{"from":<client_id>,"data":"<raw payload>"}` 广播给其他成员。
- **Wire 装配**：`service.ProviderSet` 注册 `NewTodoService` 与 `NewLobbyWSSpace`；
  `cmd/kratos-wsx-layout/wire_gen.go` 调用 `service.NewLobbyWSSpace()` 并传给
  `server.NewWSServerWithStore`；`NewWSServer` 未注入 Space 时也通过
  `wsServerOptions.newSpace`（默认 `service.NewLobbyWSSpace`）创建默认 Space。
- **清理与持久化**：连接关闭后由 wsx 清理空间成员关系；模板不持久化 Space，也
  不提供 Repo/数据库表。
- **多空间扩展**：可用 `NewWSSpace(name, customAuth)` 创建不同名称与准入策略的
  Space；当前 `WSServer` 只自动加入单个注入的 Space，多空间同时接入需要扩展
  `WSServer` 的构造、`OnAuth` 加入与消息路由。需要业务代码触发广播或在 `biz`
  暴露能力时，在 `biz` 定义与 wsx 无关的端口接口，由 `service.WSSpace` 适配，
  禁止 `biz`/`data` 导入 `wsx` 或持有 `*ws.Client`。

更完整的 API 契约、客户端调用与分层说明见 [WebSocket API 方案](ws-api.md)。

## 测试

- `internal/server/ws_test.go` 覆盖：禁用与默认配置、非法配置、AUTH handler
  （默认放行、缺失/非法 AUTH、空白 token、nil verifier、拒绝/接受校验器）、
  nil 消息回显、通过真实 Kratos HTTP 服务与 `wsx/connect` 客户端完成升级、
  AUTH、二进制回显与文本事件回显、`streamLifecycleFilter` 对 `/ws` 的
  升级请求生命周期处理，以及 handler-only 模式下 `Addr()` 为空。
- `internal/server/ws_edge_test.go` 覆盖：真实客户端 AUTH 接受与拒绝（拒绝后连接
  关闭）、禁用/未启用路由 404 统一信封、自定义 `ws.path`、非升级 GET 返回 400、
  默认同源与 `allow_all_origins` Origin 策略、`ShutdownStreams` 后新请求/升级
  返回 `503 SHUTTING_DOWN`、`WSServer.Stop` 关闭活跃客户端，以及 `Start`/`Stop`
  生命周期幂等与错误语义。
- `internal/service/ws_space_test.go` 覆盖：`NewWSSpace` 空名称/nil 认证错误、
  默认与自定义 `WSSpaceAuth`、`Name`/`MemberCount`/`Register`/`Join`/`Broadcast`
  错误、`WrapBinary` 对 `nil`/转发/广播的区分，以及两个真实 `wsx/connect` 客户端
  认证后加入 `lobby` 并互相广播。
- `internal/server/ws_space_test.go` 覆盖：`WSServer` 创建/注册 Space 的错误路径、
  `OnAuth` 加入失败错误，以及经 `WSServer` 的两个真实客户端空间广播。
- `internal/server/ws_transport_test.go` 覆盖：Todo WS 二进制传输（缺失/未注册/
  畸形消息、protojson 与二进制响应编码、真实连接调用 `CreateTodo`、响应/错误
  发送失败路径）。
- 单元测试（竞态检测 + 覆盖率门禁，`make test` 的覆盖率过滤会排除 `example/`）：

  ```bash
  go test ./internal/server -run 'TestWS|TestStreamLifecycleFilterExtraPaths' -count=1
  go test ./internal/service -run TestWSSpace -count=1
  make test
  ```

- 集成测试（内存 SQLite，真实 HTTP + wsx 端到端）：

  ```bash
  make test-integration
  ```

  `test/integration/ws_test.go` 验证同一真实 HTTP 服务上的 SQLite Todo API 与
  wsx 路由共存：非升级 GET `/ws` 返回 400、有效 AUTH 后二进制/文本回显、
  无效 token 的 AUTH 被拒绝并关闭连接。

## 可运行示例

仓库提供两个不依赖数据库的最小示例：

```bash
# 终端 1：启动回显服务端（默认 127.0.0.1:18080，路径 /ws，允许演示 AUTH）
go run ./example/echo-server

# 终端 2：发送 AUTH、二进制消息与 echo 文本事件并等待回显
go run ./example/echo-client
```

预期输出：

```text
binary echo: type=100 payload="{\"hello\":\"wsx\"}"
event echo:  event=echo payload=hello-text
```

`echo-server` 支持 `-addr`、`-path`；`echo-client` 支持 `-url`、
`-token`、`-timeout`，默认 `-url ws://127.0.0.1:18080/ws`。示例说明见
[example/README.md](../example/README.md)，代码位于
[example/echo-server/main.go](../example/echo-server/main.go) 与
[example/echo-client/main.go](../example/echo-client/main.go)。

`echo-client` 也可连接主模板服务（需要先启动 PostgreSQL，见
[本地运行](../README.md#本地运行)）：

```bash
DATABASE_SOURCE='postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable' \
  go run ./cmd/kratos-wsx-layout -conf ./configs -env dev

# dev 默认 HTTP :8000、路径 /ws、default_accept_auth=true
go run ./example/echo-client -url ws://127.0.0.1:8000/ws -token demo-token
```

## 常见问题

### Origin 校验

`ws.allow_all_origins` 默认 `false`，wsx 执行同源校验：无 `Origin` 头的非浏览器
客户端放行，浏览器请求需满足同源（scheme/host/port）。从 `file://` 或不同端口/
域名页面访问会被拒绝；仅在开发环境可临时开启 `allow_all_origins: true`，生产
不要开启。使用反向代理时确保正确转发 `Host`/`Origin`，并在网关层配置来源
白名单。模板的 HTTP `security.cors` 配置不会替代 WebSocket Origin 校验。

### TLS 终止与反向代理

- 仓库内 Kratos HTTP 服务只监听明文 HTTP，没有配置 TLS ServerOption；生产环境
  必须在前置 Ingress/网关终止 TLS（或另行给 Kratos HTTP 添加 TLS 配置）。wsx 的
  `RequireTLS`/代理解析等选项当前未接入 `conf.WS` 与 `NewWSServer`。Kratos 侧
  关闭了服务级 1 秒超时，升级后的连接超时由 wsx 心跳、`idle_timeout` 与写超时
  管理。
- 若前面还有反向代理，必须转发 `Upgrade`/`Connection` 头并支持 WebSocket
  升级；代理的读/空闲超时应大于 `ws.idle_timeout` 与心跳周期，避免连接被中间层
  提前断开。
- wsx 以 handler-only 模式运行，不绑定内部监听端口；`ws.addr` 仅用于满足 wsx
  配置校验（默认回环地址 `127.0.0.1:0`），公网/集群 Service 只暴露 Kratos HTTP
  端口。TLS 由边缘终止时，浏览器使用 `wss://`，代理再转发到 HTTP `/ws`。

### 慢消费者

- `ws.send_queue_size` 控制每连接发送队列长度（默认 256）。客户端读取过慢时
  队列会满并丢弃消息；`ws.write_timeout_seconds` 限制单次写超时。
- 模板的 `WS` 配置尚未暴露 wsx 的 `max_queued_bytes`、`max_total_queued_bytes`
  与 `slow_consumer_max_drops` 等细粒度预算开关；wsx 默认
  `slow_consumer_max_drops=0` 表示不按连续丢弃自动隔离连接。大消息或大量广播
  场景需在业务层限制单条消息大小/广播频率，必要时扩展 `conf.WS` 与
  `NewWSServer` 映射并评估 wsx 队列预算配置。
- 回调中不要阻塞或执行慢 I/O；业务处理应转为有界队列/并发池，发送侧按需做
  连接级背压与清理。

### 协议版本 v2 / auto

- 默认 `ws.protocol_version: auto`：wsx 优先 v2（8 字节帧头），服务端 `auto`
  通过首帧嗅探兼容 v1/v2，首帧解码成功后锁定版本，之后混用版本会被拒绝并交由
  畸形帧策略处理。
- 需要兼容旧 v1 对端时显式设置 `protocol_version: v1`（4 字节帧头）；新客户端
  默认使用 v2。`connect` 客户端与自定义客户端都必须使用兼容协议。
- `max_message_size` 在 `auto`/`v2` 下至少为 8（需容纳 v2 帧头），且 wsx 编解码
  固定上限为 4MB；超限会导致握手/配置校验失败或消息错误。
- 模板未暴露 wsx 的 `malformed_frame_policy`、`map_legacy_type7_to_sys` 等
  高级协议开关，旧协议迁移需在 `NewWSServer` 构造 `ws.WSConfig` 时按需扩展。

### TTL 与令牌过期

- 模板的 `auth.ttl`（JWT）、`auth.session_ttl`（Session）与 OAuth2 超时只影响
  AUTH 帧到达时的 `auth.Verifier.Verify` 校验及 OAuth2 校验器内部缓存。
- wsx 连接认证成功后只记录 `SetAuth(true)`，模板没有在连接存活期间周期性
  重新校验 token、强制令牌过期断开或同步会话吊销。长时间存活的连接可能在令牌
  过期后仍保持已认证状态。
- 需要严格控制会话寿命时，应缩短 `ws.idle_timeout`/心跳超时、在客户端重连时
  重新发送 AUTH，并在业务回调中检查连接认证状态或引入定期重新鉴权/主动踢线
  逻辑；`ws.auth_timeout_seconds` 仅约束未认证连接的绝对认证等待时间，不续期。

### 指标范围

- 模板 `/metrics` 暴露的是 `internal/pkg/metrics` 的 OTel/Prometheus 服务端指标；
  wsx 连接数、发送队列、丢弃/慢消费者、回调耗时等统计不会自动出现在该端点，
  `ws` 配置中也没有 metrics 开关。
- wsx 提供独立的可选 `github.com/jiaqinglv/wsx/prometheus` 统计文本导出以及
  `prometheus/metricsadmin` 独立内部 `/metrics` 服务，但模板当前未装配。需要
  接入时应在 `cmd/kratos-wsx-layout` 中显式创建并挂到受保护的内网端口或单独
  采集路径，不要误以为模板 `/metrics` 已包含 wsx 指标。

### 中间件与路由边界

- `/ws` 通过 `srv.Handle` 直接注册为升级入口，不经过 Kratos 一元业务中间件
  （Bearer 鉴权、限流、幂等、一元超时、tracing/metrics/慢请求日志与统一响应
  信封），认证在 101 升级完成后由 wsx AUTH 帧回调负责；HTTP filter 层的 recovery、
  安全响应头、敏感头清理、i18n、按配置启用的 CORS、Request-ID、ClientIP 与
  升级请求生命周期跟踪仍然生效。
- Kratos 的一元慢请求日志不会记录该路由的连接，连接建立/关闭仅由 wsx 回调中的
  `slog` 日志体现；如需握手阶段限流、按 IP/来源白名单、统一网关鉴权或连接访问
  日志，请在 wsx 回调或前置网关中实现；不要依赖 `auth.whitelist`、`rate_limit`
  来保护 `/ws`。握手阶段没有认证/限流拒绝能力：未认证客户端仍会先收到
  `101 Switching Protocols`，再在 AUTH 帧校验失败后被关闭。
