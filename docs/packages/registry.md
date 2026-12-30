# `internal/pkg/registry`

## 概述

`internal/pkg/registry` 提供服务发现实现，输出 Kratos `registry.Discovery`
接口对象，供 gRPC/HTTP 客户端（例如 `internal/pkg/client` 的
`GRPCOptions.Discovery`）解析可用节点。当前支持三种配置形态：

- `direct`（或空 `kind`）：不创建发现器，`New` 返回 `nil, nil`，客户端使用
  直连地址；
- `static`：使用固定节点列表；
- `dns`：通过系统 DNS 解析 A/AAAA 记录，适用于 K8s Headless Service 等为每个
  Pod 返回独立 IP 的场景。

实现全部位于 `internal/pkg/registry/registry.go`，不依赖具体业务，也不主动
维护注册中心。

## 配置

### `Options`

| 字段 | 含义 | 默认值 / 校验 |
|---|---|---|
| `Kind` | 发现类型：`""`/`direct`、`static`、`dns` | `""` 等同 `direct` |
| `Nodes` | `static` 模式的节点列表，例如 `["127.0.0.1:9000"]` | `New` 要求长度非 0，否则返回 `registry: static nodes are empty` |
| `DNSName` | `dns` 模式解析的域名 | `strings.TrimSpace` 后不得为空 |
| `DNSPort` | `dns` 模式拼接的端口 | `New` 中 `<0` 或 `>65535` 报错，`0` 使用 `9000` |
| `RefreshInterval` | DNS 刷新间隔 | `New` 中 `<=0` 时使用 `30s` |
| `Insecure` | 端点是否使用明文 `grpc://` | `false`，默认生成 `grpcs://` |
| `Version` | 写入实例的 `Version` 字段 | 空串 |

注意 `New` 与直接调用 `NewDNS` 的默认值存在差异：

- `New` 对 `dns` 的刷新间隔默认是 `30s`（与 `configs/config.yaml` 中
  `registry.refresh_interval: 30s`、`docs/configuration.md` 一致）；
- `NewDNS(name, port, interval, ...)` 在 `interval <= 0` 时默认使用包内常量
  `defaultDNSInterval = 5s`。

端口方面，`New` 会把 `DNSPort == 0` 归一为 `9000`；而 `NewDNS` 不归一端口，
实例在 `GetService`/`Watch`/`resolve` 时由 `validate` 检查 `<=0` 或 `>65535`
并报错。`New` 对负端口和超过 65535 的端口直接返回错误。

`configs/config.yaml` 的 `registry` 配置段字段为 `kind`、`nodes`、`dns_name`、
`dns_port`、`refresh_interval`；`internal/conf/validate.go` 校验 `static`
必须有节点、`dns` 必须提供域名、`kind` 必须受支持。`Insecure` 与 `Version`
未出现在 `conf.proto` 的 `Registry` 消息中，需在构造 `registry.Options` 时
由调用方按环境设置。

### 环境默认值参考

- `configs/config.yaml`：`kind: direct`、`nodes: []`、`dns_name: ""`、
  `dns_port: 0`、`refresh_interval: 30s`。
- `deploy/k8s/service.yaml` 提供 `kratos-layout-headless` Headless Service
  （`clusterIP: None`），gRPC 端口 `9000`，可作为 `dns_name` 的目标。

## API

### `New(opts Options) (kratosregistry.Discovery, error)`

按 `Kind` 分发：

- `""`、`"direct"`：返回 `(nil, nil)`；
- `"static"`：`len(Nodes) == 0` 时报错，否则返回 `NewStatic(opts.Nodes, opts.Insecure, opts.Version)`；
- `"dns"`：`DNSName` 去空白后为空报错；校验端口范围后将 `0` 归一为 `9000`；
  `RefreshInterval <= 0` 设为 `30s`；返回
  `NewDNS(opts.DNSName, port, interval, opts.Insecure, opts.Version)`；
- 其他 `Kind`：返回 `fmt.Errorf("registry: unsupported kind %q", opts.Kind)`。

`New` 返回接口类型，调用方无需断言具体实现（测试中可断言为 `*DNS` 以检查
端口与间隔）。

### `NewStatic(nodes []string, insecure bool, version string) *Static`

复制传入节点切片（避免外部修改影响实例），保存 `insecure` 与 `version`。节点
在每次 `GetService`/`Watch` 时经 `newInstances` 规范化、去空、去重并生成实例。
`NewStatic` 本身不校验节点数量；直接使用空切片会得到空实例列表。`New` 的
`static` 分支才检查 `len(Node) == 0`，且仅检查原始长度：仅含空字符串的列表能
通过 `New` 但规范化后实例为空。

### `Static.GetService(ctx, serviceName) ([]*ServiceInstance, error)`

忽略 `ctx`，返回由当前节点列表生成的实例快照。错误恒为 `nil`。

### `Static.Watch(ctx, serviceName) (kratosregistry.Watcher, error)`

在调用 `Watch` 时立即生成实例快照并创建 `staticWatcher`，保存传入 `ctx`。
`Stop` 使用 `sync.Once` 幂等关闭内部 `stop` channel。

### `NewDNS(name string, port int, interval time.Duration, insecure bool, version string) *DNS`

- `name` 做 `TrimSpace`；
- `interval <= 0` 使用 `defaultDNSInterval`（`5s`）；
- `port` 原样保存，延迟到 `validate` 校验；
- 内置 `resolver` 为 `net.DefaultResolver`；
- `insecure` 与 `version` 原样保存。

### `DNS.GetService(ctx, serviceName) ([]*ServiceInstance, error)`

调用 `resolve(ctx)`：

1. `validate()` 检查 `name` 非空、`port` 在 `1..65535`；
2. 通过包级变量 `dnsLookupHost(ctx, d.resolver, d.name)` 解析主机；
3. 解析错误包装为 `registry: lookup "<name>": <err>` 返回；
4. 过滤空白主机，使用 `net.JoinHostPort(host, strconv.Itoa(port))` 生成节点
   （支持 IPv6 地址加方括号）；
5. 对节点列表按字符串升序排序，并去除相邻重复；
6. 调用 `newInstances` 生成实例。

### `DNS.Watch(ctx, serviceName) (kratosregistry.Watcher, error)`

先执行 `validate()`，失败立即返回错误。成功后创建子 context
`watchCtx, cancel := context.WithCancel(ctx)` 并启动后台 goroutine `run`：

- `updates` 为容量 1 的缓冲 channel；
- `done` 用于通知 watcher 已停止；
- `exit` 在后台 goroutine 退出时关闭；
- 返回 `*dnsWatcher` 实现 `Watcher`。

### Watcher 语义

`staticWatcher.Next()`：

1. 先非阻塞检查 `stop`，若已停止返回 `context.Canceled`（因此 `Watch` 后立刻
   `Stop` 再 `Next` 不会返回静态实例）；
2. 第一次调用通过 `atomic.Bool` `CompareAndSwap(false, true)` 返回静态实例；
3. 之后阻塞，直到 `Stop()` 返回 `context.Canceled`，或传入 `Watch` 的 `ctx`
   结束返回 `ctx.Err()`。

`dnsWatcher.Next()`：

1. 先非阻塞检查 `done`，已关闭则返回 `context.Canceled`；
2. 阻塞等待 `updates` 或 `done`，`done` 关闭返回 `context.Canceled`。

`Stop()`：

- `staticWatcher.Stop`：`sync.Once` 关闭 `stop`，解除阻塞中的 `Next`；
- `dnsWatcher.Stop`：幂等调用 `stop()`（取消子 context 并关闭 `done`），随后
  等待 `exit` 关闭，确保后台解析协程退出（`exit` 为 nil 时跳过等待）；
- 取消传给 `Watch` 的父 context 也会使后台 `run` 结束并执行内部 `stop`，随后
  `Next` 返回 `context.Canceled`。

## 示例

```go
// direct：不使用服务发现，客户端直接配置 host:port
disc, err := registry.New(registry.Options{Kind: "direct"})
// disc == nil, err == nil

// static：固定节点
disc, err = registry.New(registry.Options{
	Kind:     "static",
	Nodes:    []string{"10.0.0.1:9000", "grpc://10.0.0.2:9000"},
	Insecure: true,
	Version:  "v1",
})

// dns：K8s Headless Service
disc, err = registry.New(registry.Options{
	Kind:            "dns",
	DNSName:         "kratos-layout-headless.default.svc.cluster.local",
	DNSPort:         9000,
	RefreshInterval: 10 * time.Second,
	Insecure:        true,
	Version:         "v1",
})
if err != nil {
	return err
}
```

配合 `internal/pkg/client` 使用：

```go
conn, err := client.NewGRPC(ctx, client.GRPCOptions{
	Options: client.Options{
		Timeout:     2 * time.Second,
		MaxRetries:  2,
		RetryBackoff: 100 * time.Millisecond,
	},
	Endpoint:  "discovery:///kratos-layout",
	Discovery: disc,
})
```

直接调用发现器与 watcher：

```go
instances, err := disc.GetService(ctx, "kratos-layout")
if err != nil {
	return err
}
for _, ins := range instances {
	fmt.Println(ins.ID, ins.Endpoints)
}

w, err := disc.Watch(ctx, "kratos-layout")
if err != nil {
	return err
}
defer w.Stop()
for {
	instances, err := w.Next()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	updatePool(instances)
}
```

## 行为 / 错误 / 并发 / 安全

### 节点规范化与实例 ID

- `normalizeNode` 先 `TrimSpace`，再依次去除 `grpc://` 与 `grpcs://` 前缀；
  空节点被跳过；
- 同一规范化节点在单批实例中只保留第一次出现的项（`seen` map 去重），保留
  原始输入顺序（static）或排序后的顺序（DNS）；
- 每个实例字段为：
  - `ID = serviceName + "-" + node`；
  - `Name = serviceName`；
  - `Version = version`；
  - `Endpoints = [scheme + "://" + node]`，`scheme` 在 `insecure=true` 时为
    `grpc`，否则为 `grpcs`。
- 稳定实例 ID：只要 `serviceName` 与节点 `host:port` 不变，ID 就确定且可预测。
  DNS 解析结果先排序再去重，因此底层 DNS 返回顺序变化不会改变实例顺序、ID
  或 `instancesKey`；节点变化（例如 Pod 重建后 IP 改变）会生成新 ID。

### DNS 刷新与变更检测

`dnsWatcher.run`：

1. 进入循环后立即调用 `resolve(ctx)`，不等首个 ticker；
2. 解析失败时，若 context 尚未取消，记录
   `registry: dns lookup failed` 警告日志（包含 service、dns name 与 error），
   不退出 watcher，也不向订阅者发送错误或空列表；
3. 解析成功时生成实例并计算 `instancesKey`（实例的 `ID:endpoints` 以 `|`
   拼接）。首次成功结果（包括空列表）一定发送；之后仅在 key 变化时发送，
   顺序变化与重复结果不触发更新；
4. 发送更新到容量 1 的 `updates` channel；若下游消费较慢，发送阻塞但可被
   context 取消打断，取消后退出；
5. 随后等待 `interval` ticker 或 context 结束，再进入下一轮解析。

当 DNS 记录全部消失时，`resolve` 得到空节点列表并生成空实例列表，watcher
会将空列表作为有效变更发出，使客户端感知所有实例被移除。

### 错误行为

- `New` 返回普通 `error` 文本：空静态节点、缺失 DNS 名称、非法端口、不支持
  的 `kind`；
- `DNS.validate` 返回 `registry: dns name is required` 或
  `registry: invalid dns port <port>`；
- `resolve` 的 lookup 失败使用 `%w` 包装底层错误，可用 `errors.Is/As` 追溯；
- watcher 的 `Stop` 与已停止后的 `Next` 统一以 `context.Canceled` 表示关闭；
  父 context 取消后 `dnsWatcher.Next` 也返回 `context.Canceled`（因为 `run`
  退出时关闭 `done`），`staticWatcher.Next` 则返回父 `ctx.Err()`。

### 并发语义

- `Static` 与 `DNS` 的字段在构造后只读，可被多个请求并发调用 `GetService`；
- `staticWatcher` 用 `sync.Once` 保护 `Stop`，`atomic.Bool` 保护首轮发送；
- `dnsWatcher` 的 `stopOnce` 保护取消与关闭 `done`，`Stop` 等待 `exit` 确保
  后台 goroutine 回收；
- `updates` 容量为 1，只保存待消费更新而不覆盖旧值：消费者长时间不调用
  `Next` 时，后台会阻塞在发送处直到消费者读取或 context 取消；
- 实现假设调用方按 Kratos Watcher 约定顺序调用 `Next`，未对多个 goroutine
  同时调用 `Next` 做额外串行化；通常由单个发现循环消费；
- 每次 `resolve` 创建新的实例切片与指针，调用方不应依赖跨次调用对象同一性。

### 安全

- `DNSName` 规范化仅做去空白与非空校验，不限制域名格式或白名单；
  配置来源必须可信，避免被指向非预期解析目标；
- 节点字符串直接拼接为 `ServiceInstance.ID` 与 `Endpoints`，不会进行额外
  转义或协议校验；`Insecure=true` 会生成 `grpc://` 明文端点，生产环境应
  显式评估 TLS 需求；
- 解析使用 `net.DefaultResolver`，不支持自定义 Resolver、DNS 服务器或
  SRV 记录；A/AAAA 记录通过 `LookupHost` 获取。

### 测试 seam：`dnsLookupHost`

包级变量：

```go
var dnsLookupHost = func(ctx context.Context, resolver *net.Resolver, name string) ([]string, error) {
	return resolver.LookupHost(ctx, name)
}
```

- 生产代码统一通过该变量解析，便于单测替换；
- 测试通过保存原值、替换实现、延迟恢复的方式注入确定的主机列表或错误，
  覆盖排序去重、变更检测、空结果、失败恢复、停止取消等场景；
- 该变量是全局可变状态，修改它会影响同进程内所有 DNS 实例；并行测试中不能
  同时改写，生产代码也不应在运行时修改。

## 集成

- Kratos 客户端通过 `GRPCOptions.Discovery` 接收 `registry.Discovery`；
  `New` 返回 `direct` 的 `nil` 时，客户端跳过 `WithDiscovery`，改用
  `Endpoint` 直连地址；
- 使用 `static` 或 `dns` 时，Kratos `Endpoint` 通常写成
  `discovery:///<service-name>`；发现的实例 `Endpoints` 为
  `grpc://host:port`（`Insecure=true`）或 `grpcs://host:port`
  （`Insecure=false`）；
- DNS 模式适配 K8s Headless Service：将 `DNSName` 设为 Headless Service 的
  FQDN（例如 `<service>.<namespace>.svc.cluster.local`），`DNSPort` 设为
  容器 gRPC 端口；刷新间隔应结合服务端 Pod 扩缩容速度与 DNS 负载设置；
- DNS 解析失败期间 watcher 保留上一次实例集合（不发送更新），依赖方继续使用
  旧实例；解析成功但结果为空时发送空列表，客户端会清空可用节点；
- 模板未在 `cmd` 中强制装配服务发现，按需在 Wire Provider 中根据
  `conf.Bootstrap.Registry` 构造 `Options` 并注入客户端。

## 限制

- 仅支持 A/AAAA 主机解析与静态列表，不支持 SRV、TXT、健康检查、权重、
  标签路由或动态注册；`ServiceInstance` 的 `Metadata` 未填充；
- DNS 解析只调用 `LookupHost`，不保证 K8s 中记录更新与 Pod readiness 完全
  同步；
- `DNS` 不支持自定义 `net.Resolver` 或 nameserver 配置；无法覆盖系统默认
  DNS 行为（除测试 seam 外）；
- `New` 与 `NewDNS` 对 DNS 刷新间隔的默认值不一致（`30s` 与 `5s`），直接
  构造 `NewDNS` 且 interval 传 0 时得到 `5s`；
- `New` 的 `static` 空节点校验只检查原始切片长度，不检查规范化后是否为空；
  `NewDNS` 的端口校验延迟到调用时，构造阶段不会立即失败；
- watcher 更新检测仅比较 `ID` 与 `Endpoints`，不感知 `Version` 或未来新增
  元数据字段的变化；
- `dnsWatcher` 的 `updates` 无合并/丢弃策略，慢消费者会阻塞后台刷新直至
  被消费或取消；父 context 取消后 `Next` 可能仍先读出已缓冲的一条旧更新，
  再在后续调用中返回 `context.Canceled`（`Next` 先检查 `done`，但若 `run`
  关闭 `done` 前已有缓冲项且 select 随机选中，可能返回缓冲值；通常由
  `run` 退出关闭 `done` 后稳定返回取消）；
- 实例切片由发现器内部生成并直接返回，未做深拷贝；调用方修改实例或端点
  会影响后续共享该切片的逻辑，应视为只读数据。
