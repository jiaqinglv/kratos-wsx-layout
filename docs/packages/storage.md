# storage

`internal/pkg/storage` 提供与后端无关的对象存储抽象、基于本地文件系统的
`LocalStore`（开发/测试/单机部署）以及基于 S3 协议的 `S3Store`（AWS S3、
MinIO、COS、OSS 等 S3 兼容服务）。两者实现同一 `ObjectStore` 接口，可在业务
代码中无缝替换；OSS 等其他协议仍可按同一接口扩展。
本文基于 `internal/pkg/storage/storage.go`、`s3.go` 及同目录全部测试编写。

## 概述

- 包暴露接口 `ObjectStore`、元数据结构 `ObjectInfo`、本地实现 `LocalStore`、
  S3 实现 `S3Store`（配置 `S3Options`）以及四个哨兵错误。
- `LocalStore` 将对象 key 映射为存储根目录下的文件，元数据（当前仅
  `ContentType`）以并排的 `<path>.meta` JSON 文件保存。
- 关键性质：路径归一化与转义、旧布局（未转义路径）读写兼容、跨 key 冲突保护、
  符号链接/TOCTOU 防护（`os.Root`）、临时文件 + rename 原子提交、明确的提交点
  错误语义 `ErrCommitted`、并发互斥与上下文取消。

## API

```go
type ObjectInfo struct {
    Key         string
    Size        int64
    ContentType string
    ModTime     time.Time
}

type ObjectStore interface {
    Put(ctx context.Context, key string, r io.Reader, contentType string) (ObjectInfo, error)
    Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
    Delete(ctx context.Context, key string) error
    Exists(ctx context.Context, key string) (bool, error)
}

func NewLocalStore(baseDir string) (*LocalStore, error)
```

### `NewLocalStore`

- `baseDir` 去除空白后为空返回 `errors.New("storage: base dir is required")`。
- 通过 `filepath.Abs` 转为绝对路径，再 `os.MkdirAll(abs, 0o755)`；失败直接
  返回底层错误（例如 base 是文件）。
- 返回的 `*LocalStore` 持有 `baseDir` 和进程内互斥锁 `mu`。

### `Put`

- 入口检查 `ctx.Err()`，随后校验 key 并计算新布局路径、执行路径内符号链接
  检查，再以 `os.OpenRoot(baseDir)` 打开根句柄；打开失败（例如根目录已被
  删除）直接报错。
- 在目标目录内创建临时对象文件（`O_RDWR|O_CREATE|O_EXCL`，权限 `0600`），
  通过 `contextReader` 在每次 `Read` 前检查 `ctx.Err()`，用 `io.Copy` 写入。
- 拷贝完成后关闭临时文件；若拷贝、关闭或关闭后的 `ctx.Err()` 失败，删除
  临时文件并返回错误，目标对象不可见。
- `contentType` 非空时，在提交前把 `{"content_type": ...}` 写入并关闭同目录
  临时 `.meta-*` 文件（`prepareMetaTemp`）；该阶段失败会清理对象临时文件，
  并把 `os.ErrNotExist` 映射为 `ErrNotFound`（其他错误原样包装）。
- 持锁后执行冲突检查（`ErrKeyConflict`）、将对象临时文件 rename 到目标路径
  （提交点），然后 rename 元数据临时文件；`contentType` 为空时改为删除可能
  存在的旧 `.meta` 文件，最后 `stat` 目标文件填充 `ModTime`。
- 成功返回 `ObjectInfo{Key, Size, ContentType, ModTime}`；若数据已提交但元
  数据 rename/删除或 stat 失败，返回携带该 `ObjectInfo` 的 `ErrCommitted`
  包装错误。
- 提交点之后不再检查上下文取消：rename 期间取消仍会把对象与元数据写完并按
  成功返回（`TestLocalStorePutCanceledDuringRenameCompletesCommit`），避免
  数据与元数据不一致或误报取消。

### `Get`

- 入口检查 `ctx.Err()`，校验 key，打开根句柄并加锁。
- 先尝试新布局路径；仅当错误 `errors.Is(err, os.ErrNotExist)` 时尝试
  `legacyPath` 回退，否则直接返回底层错误（例如父路径是普通文件产生的
  ENOTDIR、符号链接产生的 `ErrInvalidKey`）。
- 主路径与旧路径都不存在时返回 `notFound(key)`（同时匹配 `ErrNotFound` 与
  `os.ErrNotExist`）。
- 打开文件后 `file.Stat()` 获取大小与修改时间；读取并解析元数据文件，失败
  或 JSON 非法时静默忽略，`ContentType` 为空。
- 返回的 `io.ReadCloser` 由调用方负责关闭，`ObjectInfo.Key` 始终是请求的
  key（而非磁盘上的旧路径）。

### `Delete` 与 `Exists`

- `Delete`：入口检查上下文、校验 key、加锁；先删除新布局对象及其 `.meta`
  （两者不存在都视为成功），对象删除失败时不删除元数据并返回错误，元数据
  删除失败会传播错误；随后若 `legacyPath` 安全可用，同样删除旧布局对象及
  其元数据。删除不存在的 key 返回 `nil`。
- `Exists`：入口检查上下文与 key，不加锁；`stat` 新布局路径，不存在时在
  `legacyPath` 可用时回退检查旧路径。存在返回 `true, nil`；`os.ErrNotExist`
  返回 `false, nil`；其他错误（如 ENOTDIR、lstat 失败）向上传播。

## S3 实现（`S3Store`）

`S3Store` 基于 `github.com/minio/minio-go/v7` 封装 S3 协议，实现 `ObjectStore`
的四个方法，并额外提供对象元数据、枚举、预签名 URL 与存储桶管理。底层通过
`minioBackend` 适配层隔离 SDK 类型，便于使用测试替身。

### 配置与构造

```go
type S3Options struct {
    Endpoint     string // 必填，如 s3.amazonaws.com:443 或 http://127.0.0.1:9000
    Region       string
    Bucket       string // 必填，需符合 S3 桶命名规则
    AccessKey    string // 与 SecretKey 成对出现
    SecretKey    string
    SessionToken string
    Credentials  *credentials.Credentials // 可选，优先于静态凭证（IAM/STS 等）
    Secure       bool   // 使用 HTTPS
    PathStyle    bool   // 强制 path-style（MinIO/COS 等常用）
    PartSize     uint64 // 分片大小，0 使用 SDK 默认
    Concurrency  uint   // 分片并发数，0 使用 SDK 默认
    Transport    http.RoundTripper
    MaxRetries   int    // 0 使用 SDK 默认
}

func NewS3Store(opts S3Options) (*S3Store, error)
func (s *S3Store) Bucket() string
```

构造阶段校验：`Endpoint` 非空；`Bucket` 通过 MinIO 的桶命名校验；凭证必须为
非 nil 的 `Credentials`，或同时提供 `AccessKey` 与 `SecretKey`（仅提供其一时
返回错误）；`MaxRetries` 不得为负；`Endpoint` 带 scheme 时必须与 `Secure`
一致（由 SDK 校验并返回错误）。构造本身不发起网络请求。

`internal/conf/conf.proto` 的 `S3` 消息当前仅保留配置定义，未修改默认启动配置、
启动校验或服务装配；后续接入时可将配置字段映射到 `S3Options`（`Credentials`
等运行时凭证链由调用方构造）。

### 方法与语义

```go
func (s *S3Store) Put(ctx context.Context, key string, r io.Reader, contentType string) (ObjectInfo, error)
func (s *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
func (s *S3Store) Stat(ctx context.Context, key string) (ObjectInfo, error)
func (s *S3Store) Delete(ctx context.Context, key string) error
func (s *S3Store) Exists(ctx context.Context, key string) (bool, error)
func (s *S3Store) List(ctx context.Context, prefix string) ([]ObjectInfo, error)
func (s *S3Store) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
func (s *S3Store) PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error)
func (s *S3Store) BucketExists(ctx context.Context) (bool, error)
func (s *S3Store) EnsureBucket(ctx context.Context) error
```

- **键校验**：除 `List` 的前缀外，所有对象 key 复用 `storage.ValidateKey`
  （拒绝空 key、`..`、空段、反斜杠、控制字符、尾随点/空格等），不合法返回
  `ErrInvalidKey`。`List` 的 `prefix` 允许为空（整个桶）或以 `/` 结尾，去掉
  尾部 `/` 后按 `ValidateKey` 校验，例如 `/`、`../x`、`a//b` 非法。
- **Put**：入口检查 `ctx`；空 `contentType` 归一化为
  `application/octet-stream` 并写入 S3，使返回值与后续 `Get`/`Stat` 一致；
  若 `r` 实现 `io.ReadSeeker`，先计算剩余长度并在上传前恢复原位置，保留
  `Seek` 能力包装为 `contextReadSeeker` 以支持 SDK 重试；否则以未知大小
  （`-1`）交给 SDK 自动分片上传。读取过程中每次 `Read` 前检查 `ctx`。
  上传成功后尽力调用 `Stat` 回填服务端元数据（`Size`/`ContentType`/
  `ModTime`）；`Stat` 失败不否定已提交的上传，返回上传响应中的 `Size` 与
  归一化 `ContentType`，`ModTime` 保持零值。`r == nil` 返回错误；上传或
  reader 失败返回错误（保留 `ErrFileTooLarge`、上下文取消等原始 cause）。
- **Get**：返回对象读取流与元数据（`Size`、`ContentType`、`ModTime`），
  调用方负责关闭。底层先 `GetObject` 再 `Stat` 获取元数据并校验存在性。
- **Stat**：仅 `HEAD` 返回元数据；不存在时返回 `ErrNotFound`。
- **Delete**：对象不存在（含服务端返回 404/NoSuchKey）按幂等语义返回 `nil`。
- **Exists**：`Stat` 成功返回 `true`；映射为 `ErrNotFound` 返回 `false, nil`；
  其他错误向上返回。
- **List**：递归列举并返回 `Key`、`Size`、`ContentType`、`ModTime`，顺序由
  服务端决定。底层使用 `ListObjectsOptions{WithMetadata: true}`，优先读取
  `ContentType` 或 `UserMetadata` 中的 `content-type`；不支持元数据列举的
  兼容服务可能返回空 `ContentType`。列举错误经统一 `mapS3Error` 映射，保留
  上下文取消与桶级 S3 错误。
- **PresignGet / PresignPut**：生成预签名 URL；`expiry` 必须在
  `[MinPresignExpiry (1s), MaxPresignExpiry (7 天)]` 范围内，否则返回错误。
- **BucketExists / EnsureBucket**：`EnsureBucket` 先检查桶是否存在，不存在时
  创建；检查或创建失败会包装上下文错误返回。

### 错误映射

- 仅显式对象不存在类错误码 `NoSuchKey`、`NoSuchObject`、`NotFound` 映射为
  `ErrNotFound`（同时满足 `errors.Is(err, os.ErrNotExist)`），并保留原始
  S3 cause 以便 `errors.As`/`errors.Is` 检查，使调用方与 `LocalStore` 使用
  同一套判断。
- 不再仅凭 HTTP 404 映射：`NoSuchBucket` 等桶级错误即使状态码为 404 也保持
  原始 S3 错误，避免配置错误的 bucket 被误判为对象不存在。
- `context.Canceled` / `context.DeadlineExceeded` 原样保留。
- 其他 S3 错误（如 `AccessDenied`、`SlowDown`、`PreconditionFailed`、5xx、
  网络错误）原样返回，可用 `errors.As(err, &minio.ErrorResponse{})` 提取
  S3 错误码与状态码；`EnsureBucket` 使用 `fmt.Errorf("...: %w")` 保留
  cause。

### S3 元数据契约

- `Put` 对空 `ContentType` 显式归一化为 `application/octet-stream` 并与实际
  写入值保持相同，随后通过一次 `Stat` 尽力回填 `Size`/`ContentType`/
  `ModTime`，使 `Put` 与 `Get`/`Stat` 对同一对象返回一致元数据；`Stat` 失败
  时退化为上传响应元数据且 `ModTime` 为零值，不把已提交的上传报告为失败。

### 示例

```go
store, err := storage.NewS3Store(storage.S3Options{
    Endpoint:  "minio:9000",
    Region:    "us-east-1",
    Bucket:    "uploads",
    AccessKey: os.Getenv("S3_ACCESS_KEY"),
    SecretKey: os.Getenv("S3_SECRET_KEY"),
    PathStyle: true,
})
if err != nil {
    return err
}
if err := store.EnsureBucket(ctx); err != nil {
    return err
}
if _, err := store.Put(ctx, "avatars/user-1.png", r, "image/png"); err != nil {
    return err
}
url, err := store.PresignGet(ctx, "avatars/user-1.png", 15*time.Minute)
```

### 与本地实现的差异与限制

- S3 实现不存在本地布局兼容、`ErrKeyConflict` 与 `ErrCommitted` 语义；远端
  对象操作由 S3 服务端提供原子性。
- 未提供桶策略、生命周期、CORS、标签、对象 ACL、多版本与 SSE 等高级配置，
  需要时可在适配层按 MinIO SDK 扩展。
- `List` 仅递归列举，不支持分隔符模拟目录、分页回调或按修改时间过滤；
  大桶列举会一次性收集全部结果，调用方应使用前缀缩小范围。
- 大对象在 `Put` 中由 SDK 自动使用分片上传（可配置 `PartSize` 与
  `Concurrency`）；`Get` 返回的是流式读取器，不支持断点续传或范围读取。

## 路径与存储布局

### Key 校验与规范化

- `ValidateKey` 导出并复用内部 `validateKey`：拒绝空 key，并把 key 按 `/` 切分，任一段为 `..` 即返回
  `ErrInvalidKey`（同时覆盖 `\` 经 `filepath.ToSlash` 转换后的情形）。
- `pathFor` 使用 `filepath.Clean("/" + encodeKey(key))` 归一化，再由
  `joinPath` 拼接 `baseDir` 并校验结果必须严格位于 `baseDir` 之内，否则返回
  `ErrInvalidKey`。因此 `/`、`.`、反斜杠或清理后退化到根目录的 key 均被拒绝。
- `filepath.Clean` 会把重复 `/`、`.` 段折叠；`Put`/`Get` 的 `ObjectInfo.Key`
  保留调用方传入的原始 key。

### 编码（`encodeKey` / `decodeKey`）

逐路径段处理，普通 key 的磁盘布局保持不变：

1. 段内所有 `%` 替换为 `%25`；
2. 若段以 `.meta` 结尾（长度大于 6），把后缀替换为 `%2Emeta`。

`decodeKey` 是严格逆操作，只接受 `%25` 和出现在段尾的 `%2Emeta`，其他 `%`
序列视为非法。这样 `doc` 与 `doc.meta` 可作为两个独立对象共存：前者数据为
`doc`、元数据为 `doc.meta`；后者数据被编码为 `doc%2Emeta`、元数据为
`doc%2Emeta.meta`，不会相互覆盖或被误删。

### 旧布局与 `legacyPath` fallback

升级前路径未做转义。`legacyPath(root, key, primary)` 计算
`joinPath(filepath.Clean("/" + key))`，满足以下条件时返回旧路径用于读取/删除：

- 旧路径与新布局主路径不同；
- `legacyMetaConflict` 为假：若 key 最后一段以 `.meta` 结尾，取其前缀作为
  属主 key，若属主对象在规范路径或旧路径上存在，则认为该 `.meta` 文件是属主
  元数据而不是独立对象，禁用 fallback；
- 旧路径本身不是其他 key 的规范新布局路径，即
  `canonicalKeyForPath(rel)` 解出的属主 key 必须等于当前 key（或路径不是规范
  布局）。例如 key `a%25b` 的旧路径 `a%25b` 正是 key `a%b` 的新布局路径，
  fallback 被禁用，避免跨 key 读取或误删。

写入永远使用新布局路径，读取优先新布局；只有存在旧文件时 fallback 才生效。

### 冲突键保护（`ErrKeyConflict`）

`checkPutConflicts` 在提交 rename 前检查两类风险，命中时返回
`ErrKeyConflict` 并清理所有临时文件：

- 目标相对路径 `rel` 不是规范新布局路径（`encodeKey(rel) != rel`），且目标
  已存在非目录文件：该文件可能是裸 key 等于 `rel` 的其他 key 的旧对象，拒绝
  覆盖；
- `.meta` 路径已存在且为非目录文件，同时当前 key 的数据文件尚不存在：该文件
  可能属于裸 key 等于 `relMeta` 的旧对象，拒绝写入/删除（即使本次
  `contentType` 为空也会拒绝）。

若当前 key 的数据文件已存在，则其 `.meta` 视为自身元数据，允许正常更新。

## 原子性、并发与安全

### 原子写入与提交点

- 对象先写入同目录临时文件 `.upload-<pid>-<seq>`，再通过 `root.Rename`
  原子替换目标路径；临时文件以 `O_EXCL` 创建，避免名称碰撞。
- 非空 `contentType` 的元数据临时文件 `.meta-<pid>-<seq>` 在对象提交前写完
  并关闭，大部分元数据写入失败发生在数据可见之前；提交后再原子 rename 到
  `.meta`。
- 数据 rename 成功即提交点。此后元数据失败（rename/删除）或最终 `stat` 失败
  返回 `fmt.Errorf("%w: %w", ErrCommitted, ...)`，对象数据已可见且保留，
  调用方不得按“完全未写入”处理；此时返回的 `ObjectInfo` 已含 Key/Size/
  ContentType，`ModTime` 可能为零值。
- 对象 rename 之前的所有失败路径都会删除对象与元数据临时文件；`contentType`
  为空时会删除旧 `.meta`，清除过期的 ContentType。

### 并发与限制

- `Put`、`Get`、`Delete` 通过 `LocalStore.mu` 在单实例内串行化整个提交/读取/
  删除过程；`Exists` 不持锁，仅做 stat。该锁不跨进程，多进程写同一目录不在
  保护范围内。
- 临时文件名包含 PID 与原子递增序号，降低跨实例碰撞概率，但并非分布式锁。
- 上传内容流式写入临时文件，`io.Copy` 不缓存整个对象；`Get` 返回打开的文件
  句柄，由调用方关闭。
- 不提供分片上传、对象列举、TTL、删除目录或自动清理孤儿临时文件的能力；
  进程崩溃可能遗留 `.upload-*`/`.meta-*` 临时文件，需要外部清理。
- `Get`/`Delete`/`Exists` 仅在入口检查一次 `ctx`；`Put` 在入口、每次 `Read`
  前及拷贝后检查，提交点后不再响应取消。
- `Put` 不调用 fsync，rename 的持久性依赖底层文件系统。

### 符号链接与 TOCTOU 防护

- `ensureWithin` 逐级 `lstat` 目标路径的每个组件，发现任一组件为符号链接即
  返回包装 `ErrInvalidKey` 的错误；组件不存在时提前返回 `nil` 交给实际操作
  判定，其他 `lstat` 错误（含权限错误）向上传播。
- 所有文件系统操作优先使用 `os.OpenRoot(baseDir)` 返回的 `*os.Root`：`Open`、
  `Stat`、`Remove`、`Rename`、`MkdirAll`、`OpenFile`、`ReadFile` 均以相对根
  目录的路径执行，由运行时在目录句柄层面阻止符号链接逃逸，避免 `lstat` 检查
  与真正操作之间的 TOCTOU（测试用伪造的 `lstatFile` 模拟检查与操作间被替换
  为符号链接，操作仍被 `os.Root` 拒绝）。
- 只读元数据通过带 `ensureWithin` 的 `readMeta` 读取；元数据是符号链接时读取
  被拒绝并被 `Get` 静默忽略，ContentType 为空。
- 为便于测试失败注入，`absPath`、`createTempFile`、`closeTempFile`、
  `renameFile`、`statFile`、`lstatFile`、`openFile` 为可替换变量；当
  `renameFile`/`statFile`/`openFile`/`createTempFile` 被替换时相应操作回退到
  直接路径调用（此时 `os.Root` 的无 TOCTOU 保证仅对未替换的操作成立）。

## 错误表

| 错误 | 触发场景 | 判定方式 |
|------|----------|----------|
| `ErrNotFound` | 目标不存在；底层 `os.ErrNotExist` 被包装（Get 主/旧路径打开、Put 的 rename/meta/stat 阶段、Put 元数据写入） | `errors.Is(err, ErrNotFound)` 且 `errors.Is(err, os.ErrNotExist)` |
| `ErrInvalidKey` | 空 key、含 `..` 段、清理后等于根目录或越界、路径组件为符号链接、`ensureWithin` 遇到越界路径 | `errors.Is(err, ErrInvalidKey)` |
| `ErrKeyConflict` | 新布局目标或其 `.meta` 可能是其他 key 的旧布局对象且将/可能被覆盖 | `errors.Is(err, ErrKeyConflict)` |
| `ErrCommitted` | 数据 rename 成功后，元数据 rename/删除或最终 stat 失败，对象已提交 | `errors.Is(err, ErrCommitted)`，且通常同时用 `errors.Is` 检查内层原因 |
| 上下文错误 | 入口 `ctx` 已取消/超时；`Put` 拷贝期间或拷贝后取消 | 直接返回 `ctx.Err()`（`context.Canceled`/`context.DeadlineExceeded`） |
| 底层错误 | 根目录打开失败、`MkdirAll`/建临时文件/写/关闭/`io.Copy` 读错、rename 非 NotExist 错、`ReadMeta` 之外的 stat/open 错误 | 直接或经 `fmt.Errorf` 包装返回，可用 `errors.Is`/`errors.As` 检查 |

注意：`Get` 读取元数据失败、`Exists` 与 `Delete` 遇到对象不存在均被静默容错；
`Delete` 中对象删除失败不会被 `.meta` 删除掩盖，元数据删除失败会向上返回。

## 示例

```go
ctx := context.Background()
store, err := storage.NewLocalStore("/var/lib/app/objects")
if err != nil {
    return err
}

info, err := store.Put(ctx, "avatar/100%done.meta", bytes.NewReader(data), "image/png")
if errors.Is(err, storage.ErrCommitted) {
    // 对象数据已可见，但元数据/收尾失败；info 仍可用于记录已提交状态
    log.Warn("storage finalize failed", "key", info.Key, "err", err)
} else if err != nil {
    return err
}

rc, meta, err := store.Get(ctx, "avatar/100%done.meta")
if errors.Is(err, storage.ErrNotFound) {
    // 不存在
} else if err != nil {
    return err
}
defer rc.Close()
_, _ = io.Copy(dst, rc)

exists, err := store.Exists(ctx, "avatar/100%done.meta")
if err != nil {
    return err
}
_ = exists

if err := store.Delete(ctx, "avatar/100%done.meta"); err != nil {
    return err
}

// 冲突键需要显式迁移：拒绝覆盖旧对象时返回 ErrKeyConflict
if _, err := store.Put(ctx, "a%b", src, ""); errors.Is(err, storage.ErrKeyConflict) {
    // 处理旧布局冲突（迁移或报错）
}
```

### 错误处理建议

- 先用 `errors.Is` 区分 `ErrNotFound`、`ErrInvalidKey`、`ErrKeyConflict`、
  `ErrCommitted` 与 `context.Canceled`；不要把 `ErrCommitted` 当成回滚成功。
- `Put` 的 `io.Reader` 读错通常原样返回，调用方可按自己的错误类型展开。
- 遇到 `ErrKeyConflict` 时不要删除或覆盖冲突文件，应通过离线迁移脚本把旧布局
  对象迁移到新转义路径后再写入。

## S3 / OSS 适配器替换边界

- 远端实现只需满足 `ObjectStore` 四个方法和 `ObjectInfo` 字段语义；调用方只
  依赖接口，不依赖 `LocalStore` 的具体类型。`S3Store` 已按此边界实现，
  OSS 等其他协议可按同样方式适配。
- 需要保持的契约：
  - `Get` 返回的 `io.ReadCloser` 由调用方关闭，`ObjectInfo.Key` 为请求 key；
  - `ErrNotFound` 同时可通过 `errors.Is(err, os.ErrNotExist)` 判断；
  - 路径非法/越权 key 返回 `ErrInvalidKey`；本地特有的
    `ErrKeyConflict`/`ErrCommitted` 在远端实现中可不产生，但调用方仍应具有
    处理能力；
  - `ctx` 取消应尽快中止操作；`Put` 的 `contentType` 回显在后续 `Get` 的
    `ObjectInfo` 中（本地实现空值表示清除元数据；S3 协议总会保存默认
    `Content-Type`，`S3Store` 将空值归一化为 `application/octet-stream` 并
    在 `Put` 返回值与写入请求中使用同一值）；
  - `Exists`/`Get`/`Delete` 不存在时的语义与本地一致（`Exists` 返回
    `false, nil`，`Delete` 返回 `nil`，`Get` 返回 `ErrNotFound`）。
- 本地布局、`legacyPath` fallback、冲突键检查与 `os.Root` 加固属于
  `LocalStore` 内部细节，适配器无需复刻；远端的多部分上传、分页等能力可按需
  在适配器内部扩展，但不应破坏上述接口语义。

## 测试覆盖说明

同目录测试覆盖了以下行为：

- `storage_test.go`：基础 Put/Get/Exists/Delete、空 baseDir、遍历 key 拒绝、
  空 contentType 清除旧元数据、已取消上下文的四个操作。
- `extra_test.go`：无效 key 全操作、`.meta` 后缀隔离、base 为文件/嵌套创建、
  元数据路径为目录、读错、父路径为文件、目标为目录、只读目录、ENOTDIR 的
  Exists 错误。
- `legacy_test.go`：普通 key 布局不变；`%` 与 `.meta` 旧布局 fallback 读取、
  删除和清理；属主存在时 `.meta` 冲突禁用 fallback；legacy fallback 打开/stat
  错误传播；新/旧路径删除非空目录错误。
- `conflict_test.go`：`ErrKeyConflict` 拒绝覆盖旧数据文件与旧 `.meta`；冲突
  检查中的 stat 错误；`ErrCommitted` 在元数据 rename 失败、元数据删除失败及
  提交后 stat 失败时的语义和临时文件清理。
- `security_atomic_test.go`：符号链接目录/文件逃逸返回 `ErrInvalidKey`、
  `ensureWithin` 边界检查、元数据符号链接被忽略、元数据临时文件创建/写/关闭/
  rename 失败清理、Put 将 NotExist 映射为 `ErrNotFound`、Get 旧路径映射。
- `hardening_test.go`：跨 key 旧路径安全（`a%b` 与 `a%25b`、`a.meta` 与
  `a%2Emeta` 互不干扰）、`lstat` 错误传播、`os.Root` 在隐藏符号链接下的防
  逃逸、缺失根目录错误、`MkdirAll` 失败、元数据预准备先于提交、Delete 的
  数据/元数据错误顺序。
- `reliability_test.go`：空/`/`/`.` key 拒绝、`.meta` 隔离、拷贝后取消、拷贝
  中取消且无残留、rename 期间取消仍完成提交。
- `seam_test.go`：测试接缝覆盖 `filepath.Abs`、根路径校验、临时文件关闭、
  rename、stat 及 Get 后 `file.Stat` 失败等错误分支。
- `s3_test.go`：`NewS3Store` 配置校验；`S3Store` 全方法（含上下文取消、
  非法 key/前缀、过期时间、按错误码/状态码/包装错误的显式映射、上传大小探测
  与 Seek 失败回退、上传中取消与 reader 错误传播、Put 元数据回填及 Stat 失败
  回退、List 错误映射与 ContentType、桶检查与创建）使用 fake backend；另起
  `httptest` 假 S3 服务端经真实 MinIO 客户端验证 Put/Get/Stat/Exists/List/
  Delete/PresignGet/PresignPut/BucketExists/EnsureBucket、空 ContentType
  归一化、失败上传无残留、List 元数据以及 `NoSuchBucket` 错误保留。
