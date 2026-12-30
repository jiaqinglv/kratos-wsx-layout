# internal/pkg/mail

邮件与短信发送封装，位于 `internal/pkg/mail/mail.go` 与 `internal/pkg/mail/sms.go`。提供 `Message` 校验与 MIME 构造、SMTP 发送器（含 STARTTLS/隐式 TLS/认证/超时/context 取消）、HTML 模板渲染，以及通用 HTTP JSON 短信发送器。

## 概述

包内有三组能力：

- **邮件模型与渲染**：`Message` 表示一封邮件，支持纯文本、HTML 或二者兼有的 `multipart/alternative`；`RenderHTML` 使用 `html/template` 渲染 HTML 正文。
- **SMTP 发送**：`Sender` 接口与 `SMTPSender` 实现。支持 465 端口隐式 TLS，其他端口按策略升级 STARTTLS，用户名/密码使用 `smtp.PlainAuth`，收件人包含 To、Cc、Bcc。
- **短信发送**：`SMSSender` 接口与 `HTTPSMSSender` 实现，以 JSON（`{"to":...,"content":...}`）POST 到通用供应商网关，禁止重定向并限制响应体读取大小。

## 配置

### SMTP

```go
type SMTPOptions struct {
    Timeout   time.Duration
    TLSMode   TLSMode
    TLSConfig *tls.Config
}
```

| 配置项 | 默认值 | 说明 |
|--------|--------|------|
| `Host` | 必填 | 去除空白后为空则构造函数报错 |
| `Port` | `25` | `<=0` 时归一化为 25 |
| `Timeout` | `30s` | `SMTPSender.Send` 未设置或 `<=0` 时使用 `defaultSMTPTimeout` |
| `TLSMode` | `TLSAuto` | `TLSAuto` / `TLSRequired` / `TLSDisabled` |
| `TLSConfig` | 新建配置 | 传入时会被 `Clone`；未设 `ServerName` 时填为 `Host`，未设 `MinVersion` 时设为 TLS 1.2 |
| `From` | 无 | `Send` 时若 `msg.From` 为空则使用发送器默认 `From` |

`TLSMode` 语义：

- `TLSAuto`：465 端口使用隐式 TLS；其他端口在服务器通告 STARTTLS 时升级，未通告时若配置了 `Username` 则拒绝（避免凭据明文传输），否则允许明文。
- `TLSRequired`：465 端口隐式 TLS；其他端口必须成功完成 STARTTLS，否则返回错误。
- `TLSDisabled`：禁用 TLS，包括 465 端口也按明文处理；仅适用于受信任本地测试或内网明文网关。

### HTTP 短信

`NewHTTPSMSSender(endpoint string, headers map[string]string, timeout time.Duration)`：

| 配置项 | 默认值 | 说明 |
|--------|--------|------|
| `endpoint` | 必填 | URL 解析成功、scheme（忽略大小写）为 `http` 或 `https`、Host 非空 |
| `headers` | 无 | 构造时克隆并校验名称/值；后续修改调用方 map 不影响发送器 |
| `timeout` | `5s` | `<=0` 时使用 5 秒；同时用于 `http.Client.Timeout` |
| 重定向 | 禁止 | 内建 `CheckRedirect` 返回 `http.ErrUseLastResponse` |

## API

### 邮件模型

```go
type Message struct {
    From    string
    To      []string
    Cc      []string
    Bcc     []string
    Subject string
    Text    string
    HTML    string
}

func (m Message) Validate() error
func RenderHTML(name, tmpl string, data any) (string, error)
```

`Message.Validate` 按顺序校验：

1. `From` 非空，否则 `mail: from is required`；
2. `To` 非空，否则 `mail: to is required`；
3. `Subject` 非空，否则 `mail: subject is required`；
4. `Text` 与 `HTML` 至少一个非空，否则 `mail: text or html body is required`；
5. `From`、`Subject` 以及 To/Cc/Bcc 所有地址中包含 `\r` 或 `\n` 则返回 `mail: header contains CR or LF`，防止邮件头注入。
   注意仅检查上述头部相关字段；正文内容不检查 CR/LF。

辅助函数：

- `recipients(msg Message) []string` 返回按 `To`、`Cc`、`Bcc` 顺序拼接的收件人切片，用于 SMTP `RCPT TO` 信封。
- `sanitizeHeader(value string) string` 使用 `strings.NewReplacer` 删除所有 `\r` 与 `\n`；`buildMIME` 写入头部前会再次清洗，作为 `Validate` 之外的第二道防线。
- `RenderHTML` 用 `html/template` 解析 `tmpl`（模板名 `name`）并对 `data` 执行渲染，解析或执行错误原样返回；HTML 中的动态值会被自动转义。

### Sender 与 SMTPSender

```go
type Sender interface {
    Send(ctx context.Context, msg Message) error
}

func NewSMTPSender(host string, port int, username, password, from string) (*SMTPSender, error)
func NewSMTPSenderWithOptions(host string, port int, username, password, from string, opts SMTPOptions) (*SMTPSender, error)
func (s *SMTPSender) Send(ctx context.Context, msg Message) error
```

`SMTPSender` 公开字段：`Host`、`Port`、`Username`、`Password`、`From`、`Timeout`、`TLSMode`、`TLSConfig`。私有字段 `dialContext func(ctx, network, addr) (net.Conn, error)` 是测试用拨号 seam；生产代码使用 `net.Dialer.DialContext`。

`Send` 流程：

1. 若 `msg.From == ""`，填充 `s.From`；调用 `msg.Validate()`，失败直接返回，不进行网络连接。
2. 检查传入 `ctx.Err()`，已取消/超时立即返回。
3. 以 `context.WithTimeout(ctx, timeout)` 创建操作上下文（`timeout` 默认 30s）。
4. 使用 `net.JoinHostPort(Host, Port)` 得到地址；调用 `dialContext` 或默认 `net.Dialer.DialContext` 建立 TCP 连接，并 `defer Close`。
5. 将连接 deadline 设为 `opCtx.Deadline()`；注册 `context.AfterFunc(opCtx, func(){ conn.SetDeadline(time.Now()) })` 并在返回时停止，使显式取消能中断阻塞中的 SMTP 读写。
6. 若 `Port == 465 && TLSMode != TLSDisabled`，走隐式 TLS：`tls.Client(conn, s.tlsConfig())` 并用 `HandshakeContext(opCtx)` 握手，失败返回；随后 `smtp.NewClient(tlsConn, Host)`。否则直接 `smtp.NewClient(conn, Host)`。
7. 非隐式 TLS 且 `TLSMode != TLSDisabled` 时：若服务器通告 `STARTTLS`，调用 `client.StartTLS(s.tlsConfig())` 并传播失败；若未通告且 `TLSMode == TLSRequired || Username != ""`，返回 `mail: smtp server does not support STARTTLS`。
8. 若 `Username != ""`，使用 `smtp.PlainAuth("", Username, Password, Host)` 调用 `client.Auth`。
9. 依次执行 `client.Mail(msg.From)`、对 `recipients(msg)` 中每个地址执行 `client.Rcpt(rcpt)`。
10. `client.Data()` 获取写入器，写入 `buildMIME(msg)`；写入失败包装为 `mail: write message: %w`；关闭写入器完成 DATA 阶段。
11. 调用 `client.Quit()` 并返回其结果（QUIT 失败也会返回错误）。

`tlsConfig()` 每次调用克隆 `TLSConfig`（避免修改调用方配置或并发共享），未提供时新建 `&tls.Config{}`，补齐 `ServerName` 为 `Host`、`MinVersion` 为 `tls.VersionTLS12`。

### MIME 构造

```go
func buildMIME(msg Message) string
func mimeBoundary(text, html string) string
var generateMIMEBoundary = func() string {
    return multipart.NewWriter(io.Discard).Boundary()
}
```

- 头部依次写入 `From`、`To`（逗号加空格连接）、可选 `Cc`（仅当 `len(Cc) > 0`）、`Subject`、`MIME-Version: 1.0`；所有值经 `sanitizeHeader` 去除 CR/LF。`Bcc` 不写入头部，只通过 `recipients` 出现在 SMTP 信封中。
- 同时提供 `Text` 与 `HTML` 时生成 `Content-Type: multipart/alternative; boundary="..."`，通过 `mime/multipart.Writer` 创建两个 part：`text/plain; charset=UTF-8` 与 `text/html; charset=UTF-8`，顺序为先纯文本后 HTML，最后 `writer.Close()` 写入结束边界。
- `mimeBoundary` 循环调用 `generateMIMEBoundary` 直到生成的 boundary 不出现在 `text` 与 `html` 正文中，避免正文中的 `--boundary` 破坏 MIME 结构；`generateMIMEBoundary` 是可替换变量（测试中模拟冲突与非法 boundary）。
- `SetBoundary` 失败时回退到 `multipart.NewWriter` 自动生成的 boundary。生成的 boundary 来自 `mime/multipart.Writer`，符合 RFC 2046 且长度不超过限制（测试验证 `<=70`）。
- 仅 `HTML` 非空时使用 `Content-Type: text/html; charset=UTF-8`；否则使用 `text/plain; charset=UTF-8`。正文直接原样写入（不做换行规范化）。

### 短信

```go
type SMSMessage struct {
    To      string `json:"to"`
    Content string `json:"content"`
}

type SMSSender interface {
    Send(ctx context.Context, msg SMSMessage) error
}

func NewHTTPSMSSender(endpoint string, headers map[string]string, timeout time.Duration) (*HTTPSMSSender, error)
func (s *HTTPSMSSender) WithClient(client *http.Client) *HTTPSMSSender
func (s *HTTPSMSSender) Send(ctx context.Context, msg SMSMessage) error
```

构造函数校验：

- `strings.TrimSpace(endpoint) == ""` 返回 `mail: sms endpoint is required`；
- `validateEndpoint`：`url.Parse` 失败包装 `mail: invalid sms endpoint: %w`；scheme 非 `http`/`https` 返回 `mail: unsupported sms endpoint scheme %q`；Host 为空返回 `mail: sms endpoint host is required`；
- 每个 header 名称必须是 RFC 7230 token 字符（字母、数字及 `!#$%&'*+-.^_`|~`），否则返回 `mail: invalid sms header name %q`；
- header 值不得包含 CR、LF、DEL（0x7f）或其他控制字符（`\t` 例外），否则返回 `mail: invalid sms header value for %q`；
- headers 被复制到新 map，与调用方解耦。

`Send` 流程：

1. `To` 或 `Content` 为空返回 `mail: sms to and content are required`。
2. 通过包级变量 `jsonMarshal = json.Marshal` 序列化 `SMSMessage`；失败返回原始错误（该变量为测试序列化失败分支的 seam）。
3. `http.NewRequestWithContext(ctx, POST, endpoint, bytes.NewReader(body))`，构建失败返回错误。
4. 写入克隆后的自定义 headers，随后**强制**设置 `Content-Type: application/json`，调用方无法用自定义头覆盖 Content-Type。
5. 在 `RWMutex` 读锁下取出当前 `*http.Client`，调用 `client.Do(req)`；关闭响应体。
6. 使用 `io.Copy(io.Discard, io.LimitReader(resp.Body, maxSMSResponseBytes))` 读取并丢弃最多 `1 << 20` 字节（1 MiB）响应体；读取过程中出错直接返回该错误（读取发生在状态码判断之前）。
7. 状态码不在 `[200, 300)` 返回 `mail: sms gateway returned status ` 加 `resp.Status`（如 `500 Internal Server Error`）。

`WithClient` 可选注入自定义客户端：传入非 nil 时对 `*client` 做浅拷贝，强制覆盖 `CheckRedirect = disallowRedirects`，再在写锁下替换 `s.client`；传入 nil 时不做修改；始终返回 `s` 自身便于链式调用。由于每次发送都读取设置时的副本，调用方构造后修改原 client 不影响发送器。

## 示例

### 发送含纯文本与 HTML 的邮件

```go
html, err := mail.RenderHTML("welcome", "<h1>你好 {{.Name}}</h1>", map[string]string{"Name": "用户"})
if err != nil {
    return err
}

sender, err := mail.NewSMTPSenderWithOptions(
    "smtp.example.com", 587, "user", os.Getenv("SMTP_PASSWORD"), "noreply@example.com",
    mail.SMTPOptions{Timeout: 10 * time.Second, TLSMode: mail.TLSRequired},
)
if err != nil {
    return err
}

err = sender.Send(ctx, mail.Message{
    To:      []string{"to@example.com"},
    Cc:      []string{"cc@example.com"},
    Bcc:     []string{"audit@example.com"},
    Subject: "欢迎注册",
    Text:    "欢迎注册",
    HTML:    html,
})
```

### 通过 HTTP 网关发送短信

```go
sms, err := mail.NewHTTPSMSSender(
    "https://sms.example.com/v1/send",
    map[string]string{"Authorization": "Bearer " + os.Getenv("SMS_TOKEN")},
    3*time.Second,
)
if err != nil {
    return err
}
err = sms.Send(ctx, mail.SMSMessage{To: "13800000000", Content: "验证码 123456"})
```

## 行为、错误、并发与安全

### 错误语义

- 邮件校验错误均为 `errors.New` 构造的普通错误，包含固定英文消息；SMTP 协议错误来自 `net/smtp`，拨号/TLS/认证/命令失败原样返回或由标准库提供上下文。
- SMTP DATA 写入阶段的错误被包装为 `mail: write message: %w`，其余步骤错误直接返回。
- 短信错误包括固定消息（空字段、状态码非 2xx、端点/头校验）与原始 `url`/`json`/`http`/读取错误；状态码错误使用 `resp.Status` 拼接，不包含响应体。
- 包内未定义导出的错误 sentinel，调用方如需分类应在业务层判断错误消息或根据发送器类型自行包装。

### 超时与取消

- SMTP 总超时由 `SMTPOptions.Timeout`（默认 30s）与调用方 `ctx` 共同决定：以 `WithTimeout(ctx, timeout)` 派生操作上下文，超时或被取消时通过 `context.AfterFunc` 将连接 deadline 设为当前时间，尽快中断阻塞中的网络 I/O；dial 本身也接收 `opCtx`。
- 隐式 TLS 握手使用 `HandshakeContext(opCtx)`，受上下文约束。
- 调用前已取消的 `ctx` 在校验消息后立即返回 `ctx.Err()`，不会建立连接。
- 短信通过 `http.NewRequestWithContext` 与 `http.Client.Timeout` 受调用方 context 与配置超时共同约束。

### 并发

- `SMTPSender` 的 `Send` 每次创建独立连接与 SMTP 客户端，不共享可变连接状态；`tlsConfig()` 每次克隆配置。调用方在发送期间不要并发修改 `SMTPSender` 的导出字段（如 `Timeout`、`TLSConfig`），否则会产生数据竞争。
- `HTTPSMSSender` 使用 `sync.RWMutex` 保护 `client` 的读写：`WithClient` 写锁替换，`Send` 读锁获取指针。`headers` 和 `endpoint` 构造后不可变，可被并发读取；`WithClient` 使用浅拷贝客户端并强制禁重定向。测试覆盖了并发 `Send` 以及并发 `WithClient` + `Send`（需配合 `-race` 验证）。
- `http.Client` 本身可安全并发使用；默认 Transport 连接池由调用方或 `WithClient` 注入的客户端管理。

### 安全注意事项

- **邮件头注入**：`Validate` 拒绝 From/Subject/收件人中的 CR/LF；`buildMIME` 再次通过 `sanitizeHeader` 剥除 CR/LF 作为纵深防御。正文（Text/HTML）不做 MIME 头注入防护以外的编码处理，HTML 内容应由 `RenderHTML` 或可信模板生成。
- **凭据传输**：`TLSAuto` 下配置了 `Username` 时，若服务器不支持 STARTTLS 会直接失败，避免密码明文发送；`TLSRequired` 强制 TLS；`TLSDisabled` 仅用于可信网络，若此时同时配置 `Username`，`PlainAuth` 会在明文连接上使用，生产环境应避免该组合。
- **TLS 校验**：默认使用系统根证书并校验 `ServerName=Host`；自定义 `TLSConfig` 时会被克隆并补齐默认 ServerName/MinVersion，但不会阻止调用方设置 `InsecureSkipVerify`，生产环境应避免。
- **SMTP 信封**：`Bcc` 不写入 MIME 头部，但在 `Rcpt` 阶段发送，避免在邮件内容中暴露密送地址；`msg.From` 若为空会回退发送器默认 From。
- **响应体限制**：短信响应最多读取 1 MiB，防止恶意或异常网关返回超大响应消耗内存；只读取不解析业务 JSON。
- **禁重定向**：`NewHTTPSMSSender` 与 `WithClient` 均强制 `CheckRedirect` 返回 `http.ErrUseLastResponse`，避免短信正文与自定义鉴权头被转发到其他主机；测试验证重定向目标未收到请求。
- **头校验**：短信自定义 header 名称按 token 字符集白名单校验，值拒绝 CR/LF/DEL/控制字符（允许 tab），防止头注入与请求走私。
- **输入校验**：短信 `To`/`Content` 非空校验；端点只允许 `http`/`https` 且必须有 host，拒绝 `ftp`、畸形 URL 与缺失 host。

## 集成

- 当前仓库内没有业务代码直接引用该包；可在 `biz` 用例中面向 `mail.Sender` / `mail.SMSSender` 接口编程，并在 `cmd/kratos-wsx-layout/providers.go` 中构造具体发送器注入，便于测试替换。
- 邮件发送器可配置 `TLSMode: mail.TLSRequired` 并设置环境变量密码占位符；不要把真实密码写入 `configs/` 或日志。发送失败时错误信息可能包含服务器状态，记录日志前应评估敏感信息。
- 短信发送器适合作为通用网关适配层，不同供应商的鉴权头可通过 `headers` 传入；请求体固定为 `{"to","content"}`，若供应商协议不同需另行封装 `SMSSender` 实现。
- 可用 `verify.Manager` 生成验证码后调用邮件或短信发送器，二者均通过 `context.Context` 控制超时取消。

## 限制

- SMTP 发送器不支持连接复用、批量发送、邮件附件、自定义头部、`Reply-To`、DKIM 签名或本地 MIME 编码（非 ASCII 主题/地址直接写入 UTF-8，未做 RFC 2047 编码）；部分严格邮件客户端可能无法正确显示非 ASCII 头部。
- `Message.Validate` 不校验邮箱地址格式，只检查非空与头部 CR/LF；也不校验 `Cc`/`Bcc` 是否为空。
- 正文不做 7bit/base64/quoted-printable 传输编码或行长度折叠判断，直接写入原始字符串。
- `SMTPSender` 固定使用 `smtp.PlainAuth`，不支持 LOGIN、CRAM-MD5、OAuth2 等认证方式；465 端口判断基于端口数字，非标准隐式 TLS 端口需另行处理（当前仅 465 走隐式 TLS）。
- `SMTPSender.Send` 顺序发送 `RCPT`，任一收件人被拒即中断并返回错误，不支持部分收件人成功。
- 短信仅支持 JSON POST 到单一端点，不校验响应业务码/响应体，只按 HTTP 2xx 判定成功；不支持批量号码、模板 ID、签名等供应商专有字段。
- 短信端点无 SSRF 主机白名单或私有地址过滤；调用方需确保配置的端点可信。自定义 `headers` 可设置任意合法 HTTP 头（Content-Type 会被强制覆盖为 `application/json`）。
- `RenderHTML` 每次重新解析模板，无模板缓存；适合低频邮件，热点场景需调用方自行缓存。
