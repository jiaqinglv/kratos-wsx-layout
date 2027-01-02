# wsx WebSocket 示例

本目录提供两个无需数据库即可运行的最小示例，演示模板中
`github.com/jiaqinglv/wsx` 的接入方式。生产接入代码见
`internal/server/ws.go`，单元测试见 `internal/server/ws_test.go` 与
`internal/server/ws_edge_test.go`，端到端用例见 `test/integration/ws_test.go`。

## 运行回显服务端

```bash
go run ./example/echo-server
```

可用参数：

- `-addr`：Kratos HTTP 对外监听地址，默认 `127.0.0.1:18080`
- `-path`：WebSocket 升级路由，默认 `/ws`

示例以 handler-only 模式运行 wsx（`MountedServer.Start` 调用
`StartHandlerOnly`），`WSConfig.Addr` 仅用于满足 wsx 配置校验，不会绑定监听端口。

示例将 `ws.WSConfig` 配置为 `MaxConnections: 100`、`EnableHeartbeat: false`、
`DefaultAcceptAuth: true`，并在连接成功、关闭时打印日志；二进制消息按原
消息类型回显，文本事件以 `SYS_MESSAGE` 回显原事件名与数据。

## 运行回显客户端

另开一个终端：

```bash
go run ./example/echo-client
```

可用参数：

- `-url`：连接地址，默认 `ws://127.0.0.1:18080/ws`
- `-token`：AUTH 帧 token，默认 `demo-token`
- `-timeout`：连接与等待回显的总超时，默认 `5s`

预期输出：

```text
binary echo: type=100 payload="{\"hello\":\"wsx\"}"
event echo:  event=echo payload=hello-text
```

客户端会依次发送 `ClientAuthMessage`、类型为 `100` 的二进制消息以及
`EventName: "echo"` 的文本事件，等待两条回显后在超时内打印结果；任何
步骤失败都会以非零状态码退出。

## 连接主模板服务

`example/echo-client` 同样兼容主模板服务。先启动 PostgreSQL（或通过
`DATABASE_SOURCE` 指定可用数据库），再以 `dev` 环境启动服务端：

```bash
docker compose up -d postgres redis
go run ./cmd/kratos-wsx-layout -conf ./configs -env dev
```

或直接指定数据库连接：

```bash
DATABASE_SOURCE='postgres://postgres:postgres@127.0.0.1:5432/test?sslmode=disable' \
  go run ./cmd/kratos-wsx-layout -conf ./configs -env dev
```

dev/test 配置默认监听 HTTP `:8000`、WebSocket 路径 `/ws`，因此使用客户端连接：

```bash
go run ./example/echo-client -url ws://127.0.0.1:8000/ws -token demo-token
```

## 配置说明

- `ws.default_accept_auth` 仅用于本地开发/示例（dev/test 配置为 `true`），生产
  环境必须保持 `false`；`auth.enabled=true` 时启动校验会拒绝该值为 `true`，
  `NewWSServer` 也会忽略它。
- 生产认证复用模板的 `auth.Verifier`（JWT/Session/OAuth2），校验 AUTH
  消息中的 token；客户端需在 `ClientAuthMessage.Token` 中携带有效凭据，
  而不是示例中的 `demo-token`。
- wsx 以 handler-only 模式运行，不绑定内部监听端口；`ws.addr` 仅用于满足 wsx
  配置校验（默认 `127.0.0.1:0`，主机须为回环地址），对外监听由 Kratos HTTP 承担；
  仓库内未配置 TLS（生产 TLS 需前置 Ingress/网关终止）；`ws.path` 被纳入停机
  503 拒绝，已建立的 wsx 连接由 `WSServer.Stop`/`ws.Server.Stop` 关闭。
