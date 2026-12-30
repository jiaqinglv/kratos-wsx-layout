# 扩展工具类包设计一致性审查

> 审查基线：`965c738`（2026-12-20；上一版基线 `b136184`）；工作树包含后续未提交修复批次，状态与行号按当前工作区核对。
> 审查范围：`internal/pkg/crypto`、`random`、`timeutil`、`idgen`、`verify`、`mail`、`storage`、`lock`、`redirect`。`storage.S3Store` 与 `internal/pkg/file` 的细节由同批审查的 `docs/design/file-storage.md` 覆盖，本文只保留与工具包共性契约相关的 `ValidateKey`、`LocalStore` 边界及引用。
> 审查方式：只读源码、测试与现有文档，对照公共 API、错误契约、Options/默认值、并发与资源所有权、安全提示、包间重复能力、文档与实现一致性。
> 产出约束：本次仅更新本文件；不修改代码、其他文档、`docs/design-review.md`、`README.md`、`CHANGELOG.md`，不执行 `git commit`。

## 1. 现状与设计意图

### 1.1 包清单与公开面

| 包 | 主要公开能力 | 错误契约现状 | 并发与资源模型 | 测试规模 |
|---|---|---|---|---|
| `crypto` | AES-256-GCM（`Encrypt`/`Decrypt` 及 AAD 变体，密文 `v1:` 版本前缀）、HMAC-SHA256（`SignE`/`VerifySignatureE` 及非错误变体）、RSA-OAEP 生成/解析/加解密（2048–4096 位、明文/密文上限）、`MD5`/`MD5Reader` | 对称与签名 sentinel 仍未导出（`errEmptyKey` 等）；RSA 6 个 sentinel 与 `ErrNilReader` 导出（新增明文/密文上限错误）；base64/GCM/短密文仍多为标准库原始错误或内联错误 | 无状态、可并发；密钥由调用方传入；RSA PEM 每次调用解析；`randomReader`/`generateRSAKey` 为包级可变测试 seam | `crypto_test.go` 11 个测试，覆盖率 100% |
| `random` | `String`/`StringWithCharset`/`Digits`/`Bytes`/`IntN`/`IntRange` | 4 个导出 sentinel（长度/字符集/区间），随机源错误直接返回 | 基于 `crypto/rand`，长度上限 `MaxLength=1<<20`；`reader` 为包级可变 seam | `random_test.go` 7 个测试，覆盖率 100% |
| `timeutil` | 严格固定布局解析/格式化、日/周/月边界、`IsSameDay`、Unix 秒/毫秒、时区加载、`WithoutZone`/`NewWithoutZone`/`ParseWithoutZone` | 4 个导出 sentinel（含 `ErrZonedValue`）；`time.LoadLocation` 错误直接返回 | 纯函数、无全局可变状态；无 context | `timeutil_test.go` 14 个测试，覆盖率 100% |
| `idgen` | UUIDv7 四个函数（含 `WithError` 与非错误变体）；`Snowflake` 选项/生成器/字符串方法 | 运行时 `ErrClockRollback`/`ErrTimestampOutOfRange` 导出；构造校验错误为内联 `errors.New`；UUID 错误包装为 `idgen: generate uuidv7: %w` | UUID 无锁；Snowflake 互斥锁保护 `last`/`step`，等待时释放锁；`timeNowMillis`/`newUUIDv7` 为包级 seam | `idgen_test.go` + `idgen_extra_test.go` 15 个测试，覆盖率 100% |
| `verify` | 进程内 `Manager`（`Issue`/`Verify`/`String`）、`Store` 接口、`Options`（含 `MaxSubjectLength`） | 8 个导出 sentinel；`ErrInvalidLength`/`ErrLengthTooLarge` 别名 `random` sentinel；随机源错误直接返回 | `sync.Mutex` + 两 map；随机码默认委托 `random.Digits` 且在锁外生成并二次复核；惰性周期清理；无后台 goroutine | 4 个测试文件 15 个测试，覆盖率 100% |
| `mail` | `Message` 校验、`SMTPSender`/`Sender`、`SMTPOptions`/`TLSMode`、MIME 构造、`RenderHTML`、`HTTPSMSSender`/`SMSSender` | 无导出 sentinel；大量内联 `errors.New`，SMTP/SMS 协议错误返回标准库错误 | SMTP 每次发送独立连接，TLSConfig 克隆；SMS `RWMutex` 保护 client，headers 构造时复制 | 5 个测试文件 19 个测试，覆盖率 100% |
| `storage` | `ObjectStore` 接口、`LocalStore`（及另文审查的 `S3Store`）、`ObjectInfo`、`ValidateKey`、4 个 sentinel | `ErrNotFound`（同时匹配 `os.ErrNotExist`）、`ErrInvalidKey`、`ErrKeyConflict`、`ErrCommitted`；底层错误混合包装/直返 | key 规范由 `ValidateKey` 统一校验，Local/S3 及 `file` 共用；本地对象/元数据临时文件 + rename 原子提交；`os.Root` 防符号链接/TOCTOU；单实例 `mu` 串行化 Put/Get/Delete；Get 返回的 `ReadCloser` 归调用方 | 10 个测试文件 37 个测试（含 `s3_test.go`/`key_test.go`），覆盖率 100% |
| `lock` | `Locker`、`LeaseLocker`、`Lease`/`ReleaseFunc`、`WithLock`、`MemoryLocker`、`RedisLocker` | `ErrTokenGeneration`、`ErrNotAcquired`、`ErrLockLost` 导出；Redis 错误直返 | 内存锁互斥 map；Redis `SET NX` + Lua 原子释放/续租；`WithLock` 对 `LeaseLocker` 自动续租、受 ctx 约束停止、panic 后释放并重新抛出、合并续租/释放错误 | 3 个测试文件 18 个测试，覆盖率 100% |
| `redirect` | `New`/`ValidateLocation`/`ValidStatus`、5 个状态码便捷构造器（301/302/303/307/308）、`Error.Valid()`（实现 `error` 与 `transport/http.Redirector`、nil 接收者安全） | `ErrEmptyLocation`、`ErrInvalidLocation`、`ErrInvalidStatus`；便捷构造器签名仍不返回错误 | 无状态不可变值；仅标准库依赖；无 context | `redirect_test.go` 6 个测试：`TestNewAndValidStatus`、`TestHelpers`、`TestNilReceiver`、`TestValidateLocation`、`TestErrorValid`、`TestConvenienceConstructorsRejectInvalidLocationAtConsumption`（另有 `errs`/`i18n`/`response`/`server` 交叉测试） |

### 1.2 共同设计意图

1. **基础设施下沉且依赖克制的 `internal/pkg` 工具层**：除 `lock` 依赖 `idgen` 与 `go-redis/v9`、`idgen` 依赖 `google/uuid` 外，其余包基本只依赖标准库，`redirect` 仅依赖标准库；均不导入 `api`、`biz`、`data`、`service`，符合 `AGENTS.md` 的分层约定。
2. **安全默认与显式失败**：`random` 使用 `crypto/rand` 且长度封顶；`verify` 使用常量时间比较并限制尝试次数/容量/subject 长度；`mail` 拒绝 CR/LF 头注入、禁止短信重定向并限制响应体；`storage` 强制规范 key 并使用非 root 权限临时文件与原子 rename；`crypto` 采用 AES-GCM（新密文 `v1:` 版本前缀）、RSA-OAEP 且限制 2048–4096 位与输入大小；`lock` 使用随机 token 校验释放/续租；`redirect` 限制允许的状态码，`New`/`ValidateLocation` 拒绝空、控制字符、非法 URL/scheme 的目标，消费侧拒绝非法 tuple/typed nil。
3. **可注入测试 seam**：各包普遍用包级变量替换随机源、时钟、文件操作以覆盖失败分支，测试语句覆盖率达到 100%（本次用 `go test -cover` 验证九个包均为 `100.0% of statements`，另 `file` 包同为 100%）。`redirect` 无 seam。
4. **调用方拥有资源与超时**：`mail`/`storage`/`lock` 接受 `context.Context`；`storage.Get` 明确返回由调用方关闭的 `io.ReadCloser`；`mail` 默认超时分别为 SMTP 30s、SMS 5s；`lock` 默认 TTL 30s。
5. **文档非常详尽**：每个包已有 `docs/packages/*.md` 详细文档（新增 `redirect`、`file` 等），`docs/packages.md` 提供索引与摘要；`storage`/`file` 的 S3 与上传下载细节另见 `docs/design/file-storage.md`。本次审查以行为和代码为准核对文档，不重复整篇文档内容。

自 `b136184` 以来的主要变化：`606240c` 修复 `crypto`（`v1:` 密文前缀、RSA 位数/输入上限）、`verify`（复用 `random.Digits`、subject 长度与 sentinel 别名）、`storage`（规范 key 与 `ValidateKey` 导出）、`timeutil`（严格解析与无时区语义）；`b78b571` 加固 `lock.WithLock` 的取消、panic、错误合并与续租停止；`7ce602e` 新增 `redirect` 并在 `errs`/`i18n` 中保留重定向错误；`e2431ab`/`bb1b860`/`965c738` 新增 `S3Store`、`file` 封装及配套文档。

### 1.3 总体判断

整体实现质量较高，`storage` key 专项、`crypto` 版本/上限、`timeutil` 解析、`verify` subject 基础校验均有实质改进；`redirect` 已补 `ValidateLocation`/`Valid`、消费侧 tuple 校验与 gRPC `REDIRECT_UNSUPPORTED` 隔离。主要设计风险仍集中在**跨包一致性**而非单点功能：错误 sentinel 暴露与包装策略、Options/默认值校验策略（静默回退/截断仍存）、context/空值约定、随机能力复用与测试 seam 的线程安全；`redirect` 便捷构造器签名仍不返回 error（U-18 部分修复）。`storage`/`timeutil`/`idgen`/`crypto`/`verify` 仍有若干文档与实现不一致。

## 2. 问题清单

严重度含义：

- **高**：可能造成数据覆盖/越权/安全误判，或调用方无法可靠处理失败。
- **中**：可误用、跨包行为不一致，或存在边界/资源风险。
- **低**：可维护性、命名或文档精度问题。

### 2.1 问题汇总

| ID | 严重度 | 状态 | 主题 |
|---|---|---|---|
| U-01 | 高 | 已修复 | `storage` key 未规范化，不同 key 别名映射同一文件；跨平台校验不一致 |
| U-02 | 高 | 部分修复 | 错误 sentinel 暴露与包装策略跨包不一致 |
| U-03 | 中 | 未修复 | 非错误便捷变体与命名风格不统一，失败零值互相冲突 |
| U-04 | 中 | 部分修复 | `verify` 重复实现随机数字生成，与 `random` 边界/错误契约分叉 |
| U-05 | 中 | 部分修复 | `verify` subject 无长度/规范化约束，并发与冷却存在隐蔽边界 |
| U-06 | 中 | 未修复 | Options/默认值“静默回退/静默截断/报错”混用，枚举/端口未校验 |
| U-07 | 中 | 未修复 | context 可空性与取消边界跨包不一致 |
| U-08 | 中 | 未修复 | `Snowflake` 无 context 取消/有界重试说明，零值结构体 panic，构造检验 seam 不完整 |
| U-09 | 中 | 部分修复 | `timeutil` 解析分数秒规则与文档不一致，无时区/同日语义存歧义 |
| U-10 | 中 | 未修复 | `LocalStore` 元数据容错/权限/多实例语义说明不足 |
| U-11 | 高 | 部分修复 | `crypto` 密文无版本标识、旧密钥回退过宽、RSA/大输入无资源上限 |
| U-12 | 中 | 未修复 | `mail` 输入校验、TLS/凭据、可变字段与无 sentinel 缺口 |
| U-13 | 中 | 部分修复 | `lock` 内存/Redis context 与清理语义不一致，命名空间/输入校验不足 |
| U-14 | 中 | 未修复 | 包级可变测试 seam 不并发安全，`idgen` 时钟 seam 与运行路径脱节 |
| U-15 | 中 | 部分修复 | 100% 语句覆盖率掩盖语义/边界/并发测试缺口 |
| U-16 | 低 | 未修复 | 抽象层次与可组合性缺口（接口能力、本地错误语义、混合加密等） |
| U-17 | 中 | 部分修复 | 多处文档陈述与当前实现不一致或表述过强 |
| U-18 | 中 | 部分修复 | `redirect` 便捷构造器不校验空 Location，目标 URL 校验边界缺失 |
| U-19 | 中 | 已修复 | `redirect` 仅 HTTP 语义，gRPC 共享路径/typed nil/消费侧状态信任边界缺保护 |
| U-20 | 低 | 部分修复 | `redirect` 单测与跨包/文档边界覆盖不足 |

### 2.2 详细发现

#### U-01 `storage` key 别名与跨平台校验不一致（高，已修复）

- **状态**：已修复（基线 `965c738`）。
- **当前证据**：
  - `storage.go:118-146` 定义并导出 `ValidateKey`：拒绝空 key、`\` 与 NUL，按 `/` 分段拒绝空段、`.`、`..`、各段尾随 `.`/空格、C0 控制字符与 DEL；`LocalStore.pathFor`（`:110-116`）与 `S3Store`（`s3.go:162,233,248,263,281,301,335`）复用同一校验；`file` 包上传/下载/元数据入口同样调用 `storage.ValidateKey`（`file.go:109,266,309,371,398,409,433`）。
  - `key_test.go:11-79` 覆盖空 key、`/a`、`a/`、`a//b`、`.`/`..`、反斜杠、尾随点/空格、NUL/控制字符与合法 Unicode key；`:80-111` 验证别名不能覆盖已有对象；`:114-121` 验证导出 `ValidateKey`。
- **影响**：已消除别名映射同一磁盘路径、跨平台分隔符歧义与绕过旧布局归属检查的风险。
- **后续建议**：归档；其他存储后端继续复用 `ValidateKey`，并同步 `docs/packages/storage.md` 其余陈旧章节（见 U-17）。

#### U-02 错误 sentinel 暴露与包装策略跨包不一致（高，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：
  - 已修复部分：`crypto.go:41-46` 新增导出 `ErrRSAPlaintextTooLarge`/`ErrRSACiphertextTooLarge` 并保留 `ErrNilReader`（`:45-46`）；`verify.go:23-24` 将 `ErrInvalidLength`/`ErrLengthTooLarge` 直接别名为 `random` 的同名 sentinel，消除了双包同名异义问题。
  - 未修复部分：`crypto.go:30-32` 的 `errEmptyKey`/`errInvalidKey`/`errBadSignature` 仍未导出；`:124-127` base64 解码、`:131-133` 内联 `crypto: ciphertext is too short`、`:135` `gcm.Open` 认证失败均返回未分类错误；`:111-114` 版本前缀路径返回的 `errEmptyKey`/`errInvalidKey` 外部无法 `errors.Is`。
  - `mail.go:33-55,128,221,243`、`sms.go:45-59,84-86,138,165`、`idgen/snowflake.go:57-73` 仍为内联 `errors.New` 或标准库错误。
- **影响**：调用方仍无法稳定用 `errors.Is` 区分空密钥、错误密钥、密文篡改、配置错误与网络/协议错误；原始标准库错误容易穿透到响应层。
- **建议**：导出 `crypto` 对称/HMAC 基础 sentinel（并要求测试改用导出名），为密文格式/认证失败提供可分类错误并用 `%w` 保留底层原因；补齐 `mail` 配置/校验/发送失败、`idgen` 构造错误 sentinel；在每包文档列出 sentinel 表。

#### U-03 非错误便捷变体与命名风格不统一（中，未修复）

- **状态**：未修复（基线 `965c738`）。
- **当前证据**：
  - `crypto.go:149-155` `Sign` 空 key 返回 `""`，`:176-178` `VerifySignature` 返回 `false`；错误变体仍用后缀 `E`。
  - `idgen/uuid.go:22-28,42-48`：`NewUUID` 失败返回 `uuid.Nil`，`NewUUIDString` 返回 `""`，错误变体用 `WithError`。
  - `idgen/snowflake.go:86-92,153-155`：`NextID` 失败返回 `0`，`NextIDString` 返回 `"0"`，且没有 `NextIDStringWithError`。
- **影响**：失败零值因包而异；空串/0/Nil 与合法边界值或未赋值值难区分；命名风格不统一增加误用概率。
- **建议**：统一错误返回命名（优先 `...WithError` 或所有可失败操作返回 `(T, error)`）；保留兼容旧函数时在注释和文档中显著标注失败零值；为 `Snowflake` 补 `NextIDStringWithError`；模板规则禁止新增静默吞错的便捷变体。

#### U-04 `verify` 重复随机数字生成且契约分叉（中，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：
  - 已修复部分：`verify.go:12,15-16` 引入 `random.Digits` 作为默认 `digitsGenerator`，`:148,267-275` 的 `randomDigits` 最终委派给 `digitsGenerator`；`:23-24` 直接别名 `random.ErrInvalidLength`/`ErrLengthTooLarge`，sentinel 名与消息已统一。
  - 未修复部分：`verify.go:35` 仍硬编码 `maxAllowedLength=1024`，`New` 在 `:91-93` 将 `Options.MaxLength>1024` 静默截断；`randomDigits`（`:267-273`）仍重复长度校验，未使用 `random.go:24` 的 `MaxLength=1<<20`；`digitsGenerator` 为包级变量（`:15-16`），测试在 `limits_test.go:102-170` 直接替换。
- **影响**：核心随机实现已共享，但长度上限/截断语义仍与 `random` 分叉，调用方难以判断实际生效配置；包级 seam 仍限制并发测试。
- **建议**：若验证码 1024 上限是安全约束，应显式报错而非静默截断，并在文档说明与 `random.MaxLength` 的差异；将生成器改为 `Options`/实例注入以替代包级变量；删除重复校验或直接复用 `random.Digits` 校验。

#### U-05 `verify` subject 边界、并发与冷却语义（中，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：
  - 已修复部分：`verify.go:118-126` `validateSubject` 拒绝纯空白 subject（`ErrSubjectEmpty`）并限制长度（`ErrSubjectTooLong`，按字节 `len`）；`Options` 新增 `MaxSubjectLength`（`:57`），默认 256、硬上限 4096（`:37-38,97-102`）；`Verify` 在 `:214-217` 执行同一校验，空 subject 不再返回 `ErrNotFound`。测试 `limits_test.go:439-476` 覆盖空/空白/超长/最大长度与截断。
  - 未修复部分：`:100-102` 对 `MaxSubjectLength>4096` 仍静默截断；`validateSubject` 用字节长度且无 Unicode 规范化（NFC/NFKC/大小写仍为不同 subject）；无冷却时 `checkIssueLocked`（`:178-181`）允许覆盖已有未过期条目，`Issue`（`:160-167`）会重置 `attempts`，削弱 `MaxAttempts` 防猜测（冷却项在成功校验后仍保留的行为已由 `reliability_test.go:9` 验证）。
- **影响**：内存占用已受单 key 长度限制，但超限配置仍不可见；Unicode 等价形式与无冷却覆盖重试仍是业务需自行兜底的安全/去重边界。
- **建议**：对超上限配置选择报错或暴露生效值；明确字节长度与规范化责任（提供可选规范化函数或文档要求调用方先规范化）；评估无冷却覆盖时是否保留原 `attempts` 或提高默认冷却；补 Unicode/无冷却并发覆盖测试。

#### U-06 Options/默认值校验策略混用（中，未修复）

- **状态**：未修复（基线 `965c738`）。
- **当前证据**：
  - `verify.go:78-102`：`Length/TTL/MaxAttempts/MaxLength/MaxSubjects/MaxSubjectLength<=0` 静态取默认，`MaxLength>1024` 与 `MaxSubjectLength>4096` 静默截断。
  - `mail.go:130-132` 端口 `<=0` 取 25；`mail.go:172-175` 超时 `<=0` 取 30s；`sms.go:50-52` 超时 `<=0` 取 5s；`lock.go:243-248` TTL `<=0` 取 30s。
  - `idgen/snowflake.go:34-41,63-66`：`EpochMillis=0` 表示默认纪元，无法表达 Unix 纪元 0。
  - `random.go:114-122` 对长度 `<=0` 明确报错；`mail.go:83-94,126-143` `TLSMode` 无枚举校验，非法值走 `TLSAuto` 分支，端口无上限校验。
- **影响**：负数/拼错枚举/过大端口/误以为 0 是合法 epoch 等配置错误被静默掩盖；同类非法输入在不同包处理相反。
- **建议**：模板层面约定“0/负值=默认”或“非法即报错”，逐包写明并尽量统一；枚举实现 `Valid()`/`String()` 并在构造时拒绝未知值；显式校验端口/位宽/长度范围；`SnowflakeOptions` 增加 `UseDefaultEpoch` 或提供纪元校验工具并文档警告。

#### U-07 context 可空性与取消边界不一致（中，未修复）

- **状态**：未修复（基线 `965c738`）。
- **当前证据**：
  - `lock.go:86-90,118-122,187-189,205-212,214-218,317-320` 接受 `ctx==nil` 并转为 `context.Background()`（`WithLock` 在 `:318-320` 也显式特判，`lease_test.go` 有 nil ctx 用例）。
  - `mail.go:169-171` 直接调用 `ctx.Err()`；`storage.go:526-530,615-618` 等入口直接调用 `ctx.Err()`；`storage.S3Store` 同样依赖调用方提供非 nil ctx。
  - `verify`/`crypto`/`random`/`timeutil`/`idgen`/`redirect` 无 context 参数。
  - `storage.go` 本地/远端读取流仅在每次 `Read` 前检查取消；阻塞 Reader 时仍无法抢占。`lock.WithLock` 注释 `:312-316` 已明确 ctx 结束后 `fn` goroutine 可能仍在运行，属于显式记录的残余边界。
- **影响**：`lock` 的宽容会让用户误以为其他包也支持 nil；`mail.Send` 的 nil ctx 会 panic；`storage.Put` 对阻塞 Reader 或长耗时删除无法及时取消；共享 service 使用 `WithLock` 时需理解 goroutine 未等待退出。
- **建议**：明确所有接受 `context.Context` 的 API 要求非 nil（遵循 Go 惯例），删除或统一 `lock` 的 nil 特判；补充“Reader 阻塞不可抢占”的 storage 契约，提供可选取消包装或分片写入建议；在模板规则中写明 context 约定。

#### U-08 `Snowflake` 取消/有界重试与零值安全（中，未修复）

- **状态**：未修复（基线 `965c738`）。
- **当前证据**：
  - `idgen/snowflake.go:13,67-79`：`timeNowMillis` 只用于构造校验，实例 `nowMillis` 固定为 `func(){ time.Now().UnixMilli() }`；测试只能改包内未导出字段。
  - `snowflake.go:97-149`：回拨时在锁外 `sleepFunc(wait)`（`:115-117`），最长等待 5s；序号耗尽时 `sleep(1ms)` 后继续循环（`:126-130`），没有 context 或总次数上限。
  - `snowflake.go:43-53`：零值 `Snowflake` 的 `nowMillis`/`sleepFunc` 为 nil，调用 `NextID` 会 panic。
  - `snowflake.go:57-73`：构造错误无 sentinel。
- **影响**：单次 `NextID` 可能阻塞 goroutine 5s 且不可取消；系统时钟冻结/回退测试或异常环境可能长时间重试；直接声明零值 `var sf idgen.Snowflake` 会 panic；构造校验 sentinel 不可分类。
- **建议**：增加 `NextIDWithContext(ctx)` 或在 `SnowflakeOptions` 加入可选时钟/最大等待/重试上限；构造与生成共用同一可注入时钟；为 `Snowflake` 增加初始化检查或零值安全错误；导出构造校验 sentinel 并补 `NextIDStringWithError`。

#### U-09 `timeutil` 解析边界与无时区/同日语义（中，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：
  - 已修复部分：`timeutil.go:62-84` 新增 `parseLocal`，按固定长度分支并显式校验 `.` 后恰好三位数字（`:72,86-93`），不再接受 Go `time.Parse` 的任意长度小数秒或逗号；`TestParseRejectsNonFixedFractionalSeconds`（`timeutil_test.go:380-404`）覆盖 `.1`/`.1234`/`.`/`,`/非数字。`:110-124` 明确 `WithoutZone`/`NewWithoutZone` 保留墙上时钟并以 UTC 为规范 Location；`:129-143` `ParseWithoutZone` 对 RFC3339/RFC3339Nano 返回 `ErrZonedValue`；`:145-149` 注释明确 `IsWithoutZone` 对真实 UTC 与零值也为 true；`:185-190` `IsSameDay` 明确按各自时区日历日比较，测试 `timeutil_test.go:352-366` 覆盖同一瞬间跨时区返回 false。
  - 未修复部分：`EndOfDay/EndOfWeek/EndOfMonth`（`:158-160,170-172,181-183`）对 `time.Time{}` 仍返回非零时间，而 `docs/packages/timeutil.md:100` 仍称“保持零值语义”（仅 `StartOfDay` 测试了零值 `timeutil_test.go:134`）；`docs/packages/timeutil.md:106` 的“毫秒转换不会丢失毫秒以下精度”表述与 `UnixMilli` 截断语义矛盾；`IsSameDay` 仍无显式时区参数版本。
- **影响**：未声明格式已不能进入解析；剩余风险主要是零值边界文档误导与跨时区调用方对 `IsSameDay` 的期望差异。
- **建议**：修正 timeutil 文档零值/毫秒表述（可在 U-17 一并处理）；为 `EndOf*` 零值补显式测试或定义零值短路；需要“同一时区同一天”时提供显式时区参数或调用方先 `InLocation`；补 DST 午夜/切换用例。

#### U-10 `LocalStore` 元数据容错/权限/多实例语义（中，未修复）

- **状态**：未修复（基线 `965c738`）；`S3Store` 与 `file` 细节见 `docs/design/file-storage.md`。
- **当前证据**：
  - `storage.go:565-571` `Get` 对 `.meta` 读取失败或 JSON 解析失败静默忽略 `ContentType`（含权限错误/损坏文件）。
  - `storage.go:100,392-397` 目录权限固定 `0755`，`:407` 临时文件 `0600`，文档未说明最终对象权限。
  - `storage.go:86-89` `mu` 仅保护单实例；`storage.go:614-643` `Exists` 不加锁，Put/Delete 并发时只能得到瞬时结果；临时文件崩溃遗留只写在文档限制中。
- **影响**：元数据损坏或权限错误被伪装成“没有 ContentType”，排障困难；对象/目录权限依赖实现细节；多实例部署可能误以为 `LocalStore` 提供跨进程互斥。
- **建议**：在 `ObjectInfo`/文档明确元数据错误策略（建议显式选项区分忽略/报错，至少可观测）；公开或文档化权限策略；接口文档醒目标注单实例串行化限制；补元数据损坏/权限/多实例并发测试。

#### U-11 `crypto` 密文版本、旧密钥回退与资源上限（高，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：
  - 已修复部分：`crypto.go:26,80-99` 新密文带 `v1:` 前缀；`:109-123` 带前缀密文只接受 32 字节密钥（`:111-114` 复用 `validateKey`），仅无前缀旧密文走 `decryptionKey` 的 SHA-256 派生回退；`crypto_test.go:398-413` 验证 `v1:` 拒绝短/空 key，`:185-215` 验证旧密文兼容且短 key 禁止新加密。`crypto.go:24,38,201-207` 将 RSA 位数限制为 0（默认 2048）或 2048–4096；`:289-303` 明文超过 OAEP 块大小返回 `ErrRSAPlaintextTooLarge`；`:307-323` 密文编码/解码后超限返回 `ErrRSACiphertextTooLarge`（测试 `crypto_test.go:240-317,415-439`）。
  - 未修复部分：无前缀旧密文的短密钥回退仍自动发生且无显式 `DecryptLegacy`/选项开关（`:117-123`），认证失败/短密文/base64 仍未分类（U-02）；`crypto.go:221-323` 每次 RSA 调用仍重新解析 PEM；AES 仍一次性载入明文/密文；密钥为裸 `[]byte`，无轮换/版本关联/归零约定。
- **影响**：新写入格式已可识别、RSA 资源上限已封顶；剩余风险是历史兼容路径仍宽、误配置短密钥在旧密文路径表现为 GCM 认证失败而非配置错误、高频 RSA 解析成本与密钥生命周期未成文。
- **建议**：将无前缀回退收敛为显式 legacy API/选项或迁移期开关；导出密文格式/认证失败 sentinel；为高频场景提供可复用密钥句柄或解析缓存；文档化密钥注入、轮换、零化限制及混合加密范例，并同步 `docs/packages/crypto.md`（见 U-17）。

#### U-12 `mail` 输入校验、TLS/凭据与可变状态（中，未修复）

- **状态**：未修复（基线 `965c738`，该包本次无代码改动）。
- **当前证据**：
  - `mail.go:33-55` `Validate` 只检查非空和 CR/LF，不校验邮箱语法/空收件人项/其他控制字符（如 NUL）。
  - `mail.go:97-116` `SMTPSender` 暴露可变导出字段（含 `Password`、`TLSConfig`、`Timeout`）；测试 seam `dialContext` 私有。
  - `mail.go:126-143` 不校验端口范围、用户名/密码组合；`:199-229` 非法 `TLSMode` 不报错，`TLSDisabled`+`Username` 允许明文 `PlainAuth`。
  - `mail.go:266-313` 直接拼接原始头，未做 RFC 2047 非 ASCII 编码。
  - `sms.go:43-71,136-168` SMS 无 `To`/`Content` 长度上限，非 2xx 仅保留状态码并丢弃响应体（最多读 1MiB，`:161-166`），`WithClient`（`:122-133`）原地 setter 修改 sender。
- **影响**：无效地址/控制字符到 SMTP 阶段才暴露或产生协议异常；公开可变字段与并发 `Send` 存在数据竞争风险，密码易被 `%+v`/日志泄露；明文 PLAIN 组合可能误用于生产；无长度上限的短信内容可能造成内存/供应商拒绝；无 sentinel 使重试/降级分类困难。
- **建议**：导出 `ErrInvalidMessage/ErrInvalidConfig/ErrSendFailed` 等 sentinel 并包装底层原因；校验地址、拒绝空收件人项和 C0 控制字符；校验端口 `1..65535`、`TLSMode.Valid()`，对 `TLSDisabled`+认证要求显式不安全开关或直接拒绝；SMTP 配置构造时不可变化并提供脱敏日志策略；短信增加长度上限并保留截断响应的诊断摘要；补非 ASCII/并发字段修改测试。

#### U-13 `lock` 跨实现 parity、命名空间与输入校验（中，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：
  - 已修复部分：`lock.go:317-406` `WithLock` 将 `fn` 放入独立 goroutine，捕获 panic 后先释放锁再重新抛出（`:378-394`，测试 `lease_test.go:296-314`）；续租停止与释放受父 ctx 约束，ctx 结束返回 ctx 错误且释放锁（`:354-377,398-400`，测试 `:315-376`）；释放错误不再被主错误掩盖，而是 `errors.Join` 合并（`:370-376`，测试 `:163-181,422-445`）；续租失败取消传给 `fn` 的上下文（`:356-359`，测试 `:377-421`）；注释 `:308-316` 明确 fn goroutine 可能仍在运行。
  - 未修复部分：`lock.go:107-114` `memoryLease.Release` 忽略 ctx 恒返回 nil，而 `:205-212` `redisLease.Release` 使用 ctx（nil 转 Background）；`lock.go:86-94` 内存 Renew 仅入口检查 ctx，Redis Renew（`:187-203`）使用 Lua 调用 ctx；`lock.go:174-176` Redis 前缀硬编码 `"lock:"` 无命名空间/选项且构造不校验 nil client；`lock.go:117-142,214-231` 不校验空 key；`:128-134` 每次 Acquire 全表扫描过期项；`WithLock`（`:327-347`）仍不检查 nil locker/返回的 nil ReleaseFunc。
- **影响**：同一调用在 Memory 与 Redis 下对取消的返回值不同；共享 Redis 的多应用可能用相同 `lock:key` 互相干扰；缺省配置错误仍会延迟到运行时 panic/误锁；高基数 key 使内存 map 与扫描成本增长。
- **建议**：统一 `Release`/`Renew` 对 ctx 的契约；`NewRedisLocker` 增加 `Options{Prefix}` 并校验非 nil client；校验非空/长度限制 key；`WithLock` 增加 nil locker/lease 检查；考虑可配置清理策略；保留已实现的错误合并/panic 行为并补跨实现取消与 nil 输入测试。

#### U-14 包级可变测试 seam 与 `idgen` 时钟 seam 脱节（中，未修复）

- **状态**：未修复（基线 `965c738`）。
- **当前证据**：
  - 包级可替换变量：`crypto.go:73,76`、`random.go:38-39`、`verify.go:15-16`、`idgen/uuid.go:10`、`idgen/snowflake.go:13`、`mail.go:114-115,253-255`、`sms.go:39-40`、`storage.go:63-83`、`lock.go:22`。
  - 测试直接赋值恢复：如 `verify/limits_test.go:102-170`（替换 `digitsGenerator`）、`crypto/crypto_test.go:158-163,431-435`。
  - `storage.go:79-83` 用反射比较函数指针判断是否被替换；替换后文件操作会退回非 `os.Root` 路径（`:400-407`）。
  - `idgen/snowflake.go:13,67,77` 构造函数用 `timeNowMillis` 校验，但实例生成始终用 `time.Now().UnixMilli()`；`idgen_extra_test.go:18-23` 只验证构造期。
- **影响**：并行测试或同包并发调用会互相污染 seam；生产代码误改包级变量会产生数据竞争；`storage` 替换 seam 后失去部分 TOCTOU 保证；`timeNowMillis` 看似控制雪花生成实际不控制。
- **建议**：新/改 API 优先使用不可变 `Options`/依赖注入（时钟、随机源、文件操作接口）或受控构造函数；存量 seam 集中同步并禁止并行测试，文档标注仅包内测试使用；修复或移除 `timeNowMillis`，使构造与实例共用时钟字段并在 Options 暴露时钟；为 `storage` seam 改写增加并发/TOCTOU 回归说明。

#### U-15 100% 覆盖率掩盖语义/边界/并发测试缺口（中，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：九个包 `go test -cover` 均为 `100.0% of statements`，部分旧缺口已补测，但仍存在未覆盖场景：
  - 已补测：`crypto` 版本前缀拒绝短 key、RSA 位数边界、明文/密文上限、MD5（`crypto_test.go:217-439`）；`verify` subject 校验/容量/冷却并发/随机失败（`limits_test.go:102-476`、`extra_test.go:35-43`、`reliability_test.go:9`）；`timeutil` 固定分数秒拒绝、无时区转换/带时区拒绝、跨时区同日（`timeutil_test.go:197-404`）；`random` int64 边界与随机源恢复（`random_test.go:191-229`）；`storage` 非规范 key/别名覆盖/导出 `ValidateKey`（`key_test.go:11-121`）；`lock` panic/ctx/续租失败/错误合并（`lease_test.go:296-445`）。
  - 仍未覆盖：`crypto` 篡改/截断错误分类（导出语义）、并发调用；`verify` Unicode/规范化 subject、无冷却并发覆盖导致 `attempts` 重置；`timeutil` DST 午夜/切换、`EndOf*` 零值（见 `timeutil_test.go:134` 仅测 `StartOfDay`）；`idgen` 零值 Snowflake、`timeNowMillis` 驱动生成、不可取消长等待、构造错误 sentinel；`mail` 非法 `TLSMode`/端口、NUL 头、`SMTPSender` 导出字段并发写、SMS `Content` 长度与非 2xx 分类；`lock` 跨实现取消差异、nil client/空 key/nil locker、并发内存锁；`redirect` 303 端到端与 server 层非法 Redirector 路径（空/非法 location、typed nil、gRPC 隔离已由 `redirect_test.go:95-181`、`errs/redirect_test.go:64-133`、`response/response_test.go:473-540`、`i18n/i18n_test.go:366-390` 覆盖，见 U-18~U-20）；`random` Unicode 多字节与并行 seam 竞态。
- **影响**：回归风险集中在接口契约和异常输入而非普通分支；覆盖率门禁无法发现跨平台、时区、并发取消和资源生命周期问题。
- **建议**：在 `AGENTS.md`/包文档说明“100% 覆盖率是下限、不是契约证明”；按上述清单补边界/并发/跨平台用例；为关键包增加 fuzz（key 编码、时间解析、MIME 边界、PEM/base64 解析）与 `-race` 回归；测试避免共享全局 seam。

#### U-16 抽象层次与可组合性（低，未修复）

- **状态**：未修复（基线 `965c738`）。
- **当前证据**：`storage.go:32-45` `ObjectStore` 仍只有 Put/Get/Delete/Exists，无 Stat/List/范围读/元数据选项；`S3Store` 在具体类型上额外提供 `Stat`/`List`/预签名/桶管理（`s3.go`，细节见 `docs/design/file-storage.md`），验证了可选能力扩展方向但未进入通用接口。`storage.go:52-58` `ErrKeyConflict`/`ErrCommitted` 与本地旧布局/提交点强绑定但仍暴露在通用包级错误中；`verify.go:41-45` `Store` 仅 Issue/Verify，无容量/TTL 观测或关闭语义；`crypto.go` 仍只有裸 RSA-OAEP，无混合加密 helper；`mail.go:78-81` 与 `sms.go:23-26` 两个独立 Sender 接口无法统一发送渠道。
- **影响**：其他远端对象存储适配器需自行定义 Stat/List 等扩展；验证码跨实例替换无法感知容量或清理；业务层重复实现 RSA+AES 混合加密和密钥版本；多渠道通知需要额外适配层。
- **建议**：保持 `ObjectStore`/`Store` 最小接口稳定，继续通过可选接口（如 `S3Store` 的扩展能力）或 `Options` 扩展；将本地遗留语义限制在 `LocalStore` 文档并避免成为通用契约依赖；提供经过测试的混合加密 helper 与密文版本约定；根据真实业务需求决定是否抽象统一 `Notifier`。

#### U-17 文档与实现不一致（中，部分修复）

- **状态**：部分修复（基线 `965c738`）。
- **当前证据**：`docs/packages.md:11,829-836`、`docs/packages/errs.md:165-171`、`docs/packages/i18n.md`、`docs/packages/response.md:96-98`、`docs/packages/storage.md:145` 已补充 `redirect`/`file`/`ValidateKey`/S3 说明；但仍有以下偏差（本次按约束未修改这些文档）：
  - `docs/packages.md:807` 称 `SMTPOptions` 含“dial/TLS 配置”，实际 `mail.go:97-101` 仅 `Timeout/TLSMode/TLSConfig`，`dialContext` 为私有 seam（`mail.go:114-115`）。
  - `docs/packages/storage.md:213-219` 仍描述“按 `/` 切分只拒绝 `..`、`filepath.Clean` 折叠、保留原始 key”，与 `storage.go:118-146` 的规范 key 校验冲突；`:228` 仍称 `.meta` 后缀“长度大于 6”才转义，而 `storage.go:222-232` 对所有 `.meta` 尾段转义；`:241` 未注明 `legacyMetaConflict` 对恰好 `.meta`（`len<=len(".meta")` 返回 false，`storage.go:197-203`）的例外。
  - `docs/packages/timeutil.md:100` 的 `time.Time{}` 零值语义仍与 `EndOfDay/EndOfWeek/EndOfMonth`（`timeutil.go:158-160,170-172,181-183`）不一致；`:106` 毫秒转换“不会丢失毫秒以下精度”与 `UnixMilli` 截断矛盾。解析固定布局描述与 `:380-404` 已一致。
  - `docs/packages/idgen.md:14,45,285` 仍暗示 `timeNowMillis`/`nowMillis` 可注入生成，但 `snowflake.go:13,67,77` 仅构造校验使用包级变量，实例固定 `time.Now().UnixMilli()`。
  - `docs/packages/random.md:90` 建议测试注入确定性 `io.Reader`，但 `random.go:38-39` 的 `reader` 未导出。
  - `docs/packages/crypto.md:3,46,158-175,194-198` 已因本次修复产生新漂移：文档称密文无版本号、解密始终经 `decryptionKey`、无全局可变状态，与 `crypto.go:26,98,111-123,201-207,289-322` 及 test seam（`:73,76`）不一致。
  - `docs/packages/verify.md:19-27,61,81,120-132` 未列出 `MaxSubjectLength`/`ErrSubjectTooLong`，且仍只写 `subject != ""`，未反映 `strings.TrimSpace` 与字节长度限制（`verify.go:25-26,37-38,118-126`）。
  - `docs/packages/redirect.md` 已按本轮修复更新 `ValidateLocation`/`Valid`、便捷构造器消费侧拒绝与 gRPC `REDIRECT_UNSUPPORTED` 说明（不再列入偏差）。
- **影响**：调用方按文档编写测试或依赖错误行为（如以为 `.meta`/反斜杠/分数秒/测试注入/密文无版本）会在运行、跨平台或升级时失败；详细文档与实现漂移降低模板可信度。
- **建议**：修正上述文档条目，尤其将 `storage`/`crypto`/`verify`/`redirect` 的本次行为变化同步；为关键行为声明增加对应测试或示例验证；在包文档顶部标注“与 `xxx.go` 同步，修改行为须同步更新文档与测试”。

#### U-18 `redirect` 便捷构造器不校验空 Location，目标 URL 校验边界缺失（中，部分修复）

- **状态**：部分修复（基线 `965c738` + 当前工作树修复批次）。
- **已修复内容**：
  - `redirect.ValidateLocation` 拒绝空/空白（`ErrEmptyLocation`）、控制字符、非法 URL、`//host` scheme-relative 与非 `http`/`https` scheme（`redirect.go:55-77`），`New` 复用同一校验；`Error.Valid()` 校验非 nil、Location 与状态码（`redirect.go:124-136`）。
  - 消费侧 `errs.IsRedirect` 拒绝 typed nil、非法 Location 与非法状态码（`errs.go:380-402`），`response.EncodeResponse`/`EncodeError` 经 `validRedirect` 校验合法后才调用 `http.Redirect`，非法 tuple 输出 500 统一信封（`response.go:54-70,80-100,235-260`）。
  - 测试覆盖空/空白/CRLF/非法转义/scheme-relative/非 http(s) scheme、`Error.Valid` 与五个便捷构造器消费侧拒绝（`redirect_test.go:95-181`）、非法 tuple/typed nil 消费（`errs/redirect_test.go:64-91`、`response/response_test.go:473-540`）；`docs/packages/redirect.md` 已记录安全约束与消费侧校验。
- **残留项**：五个便捷构造器仍保持原签名返回 `*Error` 且不返回 error，构造阶段不校验空/非法 Location（`MovedPermanently("")` 仍得到非 nil `*Error`，需经 `Valid()` 或消费侧识别，`redirect.go:93-122`）；外链 `http/https` 目标的白名单仍由调用方负责，`ValidateLocation` 仅做 scheme/shape 校验。
- **影响**：非法 Location 已不会进入 `http.Redirect`，开放重定向由文档与站点内路径校验部分缓解；直接检查 `Location()`/`Error()` 而未调用 `Valid()` 的调用方仍可能看到非法值。
- **建议**：后续版本考虑让便捷构造器返回 error 或提供 `Must...` 严格变体，并在业务文档中继续强调外链白名单与不拼接用户输入。

#### U-19 `redirect` 仅 HTTP 语义，gRPC 共享路径/typed nil/消费侧状态信任边界缺保护（中，已修复）

- **状态**：已修复（基线 `965c738` + 当前工作树修复批次）。
- **已修复内容**：
  - `errs.RedirectSupported(ctx)` 按 transport kind 分流：HTTP 或无 transport 的测试上下文保留重定向；gRPC 等非 HTTP transport 由 `errs.Server()` 与 `i18n.TranslateError` 改为返回 `errs.UnsupportedRedirect()`（HTTP 501、Reason `REDIRECT_UNSUPPORTED`，gRPC 映射 `Unimplemented`，消息不包含原始 Location）（`errs.go:337-375`、`i18n.go:170-180`、`redirect.go:5-14`）。
  - typed nil 与消费侧校验：`errs.IsRedirect` 排除 typed nil 与非法 `(location, status)`（`errs.go:380-402`），`response.EncodeResponse`/`EncodeError` 经 `validRedirect` 校验（`response.go:235-260`），非法 Redirector 输出 500 标准信封而非 `http.Redirect`。
  - 测试：`TestServerRedirectTransport`、`TestTranslateErrorRedirectTransport`、`TestIsRedirectRejectsTypedNilAndInvalidTuple`、`TestRedirectValidation` 覆盖 gRPC 隔离、不泄露 Location、typed nil 与自定义非法 Redirector（`errs/redirect_test.go:64-133`、`i18n/i18n_test.go:366-390`、`response/response_test.go:473-540`）；`docs/packages/redirect.md` 已同步 HTTP-only 与 gRPC 兜底说明。
- **残留说明**：便捷构造器不返回 error 属 U-18 残留；`redirect.Error` 本身仍不实现 `GRPCStatus`，依赖中间件/错误边界转换。
- **影响**：共享 RPC 误用重定向错误不再返回 `Unknown` 原始文本或泄露跳转目标；typed nil/非法自定义 Redirector 不再触发 panic 或绕过错误信封；HTTP 3xx 语义保持不变。
- **建议**：保持回归测试；如未来直接在非中间件入口使用 redirect，可在构造/调用边界显式调用 `RedirectSupported`/`Valid`。

#### U-20 `redirect` 单测与跨包/文档边界覆盖不足（低，部分修复）

- **状态**：部分修复（基线 `965c738` + 当前工作树修复批次）。
- **已补覆盖**：`redirect/redirect_test.go` 新增 `TestValidateLocation`、`TestErrorValid` 与五个便捷构造器消费侧拒绝测试（`:95-181`）；`errs/redirect_test.go:64-133` 覆盖 typed nil/非法 tuple、HTTP 放行与 gRPC 转换；`i18n/i18n_test.go:366-390` 覆盖 gRPC 转换；`response/response_test.go:473-540` 覆盖 `EncodeError`/`EncodeResponse` 的非法 Redirector 与合法自定义 Redirector；`docs/packages/redirect.md` 已同步新边界。
- **仍缺**：`server/redirect_test.go:45-82` 端到端 HTTP 仅覆盖 301/307/308 与包装后的 302，仍缺 303 端到端与非法 Redirector 经过完整 server 中间件链（含 i18n/边界日志）的用例；`redirect.Error` 经 `errs.Server()` 真实链路在 HTTP 侧已有，但 gRPC 真实 server 路由级联仍仅以 transport context 单测覆盖。
- **影响**：核心安全边界与包级契约已有回归；端到端状态码与中间件组合覆盖仍不完整。
- **建议**：补 303 端到端、真实 gRPC server 误用重定向的集成测试及非法 Redirector 经完整 server 链的用例。

### 2.3 重点问题展开

**U-01 已收敛：** `ValidateKey`（`storage.go:118-146`）把 key 唯一规范形式固化到共享入口，`LocalStore`、`S3Store` 与 `file` 均复用同一规则，别名覆盖测试已补齐。剩余工作主要是同步 `docs/packages/storage.md` 中仍按旧逻辑描述 key 校验的章节（U-17）。

**U-02/U-03 的组合影响：** `crypto` 虽新增 RSA 上限 sentinel、`verify` 也与 `random` 对齐了长度 sentinel，但 HMAC/对称加密的空 key/错误密钥/密文篡改、`mail` 的配置/网关失败、`idgen` 的非法 node/epoch 仍只能拿到未分类错误或字符串；同时 `Sign`/`VerifySignature` 与 `NewUUID`/`NextID` 仍把错误折叠为零值，调用方只看返回值会把“安全配置错误”误判为“业务校验失败”。两者应作为统一的错误契约治理项处理。

**U-04/U-06 的重复与分叉：** `verify` 现已默认委托 `random.Digits` 并复用其 sentinel，核心随机能力不再重复实现；但 `verify` 仍自维护 `maxAllowedLength=1024` 与“超限静默截断”，`Options` 大量“<=0 取默认”与 `MaxSubjectLength` 的静默截断叠加，调用方仍难以从构造结果判断实际配置。建议把剩余上限策略统一为“显式报错或暴露生效值”。

**U-08/U-14 的时钟 seam：** `NewSnowflake` 在 `idgen/snowflake.go:67` 用包级 `timeNowMillis()` 做纪元校验，却在 `:77` 把实例 `nowMillis` 设为直接调用 `time.Now().UnixMilli()`。现有测试改 `timeNowMillis` 只能影响构造边界，不能控制 `NextID`；其他测试只能绕过封装直接写未导出字段。如果未来扩展 `SnowflakeOptions.Now`，应与构造校验共用同一源；`verify` 新增的 `digitsGenerator` 也应改为实例/选项注入，避免扩大包级 seam 的并发问题。

**U-11 的密钥生命周期：** 新密文已有 `v1:` 前缀，带前缀密文只接受 32 字节 key，AES-GCM 格式演进与误配置短密钥风险明显收敛；RSA 也限制 2048–4096 位并限制明文/密文大小。剩余兼容回退仅作用于无前缀旧密文，但仍自动发生且无显式开关，认证失败仍无导出 sentinel；RSA 每次加解密仍解析 PEM，适合低频但高频调用会重复做密钥校验。建议将 legacy 回退收敛为显式 `DecryptLegacy`/选项，并提供可复用密钥句柄与轮换/零化文档。

**U-12 的凭据与可变字段：** `SMTPSender` 将 `Password`、`Username`、`TLSConfig`、`Timeout` 作为导出字段，`docs/packages/mail.md:228` 已提示并发修改会数据竞争，但导出接口本身没有阻止误用，也无法阻止日志打印结构体时泄露密码。`NewSMTPSenderWithOptions` 只校验 host，不校验端口、TLSMode、用户名/密码组合；`TLSDisabled` 与 `Username` 可组合出明文 `smtp.PlainAuth`，构造阶段更应显式拒绝或要求 `AllowInsecureAuth` 开关。

**U-18/U-19 的 redirect 边界：** `redirect` 以极小的标准库 API 覆盖了统一的 HTTP 3xx 返回，并已被 `errs`/`i18n`/`response`/`server` 识别。本轮已补 `ValidateLocation`/`Valid`、消费侧 typed nil/Location/状态码校验与 gRPC `REDIRECT_UNSUPPORTED` 隔离（U-19 已修复），并更新包文档；便捷构造器为兼容保留“无 error 签名”，构造阶段仍不拒绝空/非法 Location（U-18 部分修复），需依赖 `Valid()` 与消费侧兜底，外链白名单仍由调用方负责。

## 3. 文档与实现核对表

| 文档位置 | 文档陈述 | 实现/核对结果 | 判定 |
|---|---|---|---|
| `docs/packages.md:807` | `SMTPOptions` 包含 TLS 模式、dial/TLS 配置 | `mail.go:97-101` 仅 `Timeout/TLSMode/TLSConfig`；`dialContext` 为私有测试 seam（`mail.go:114-115`），无公开 dial 配置 | 不一致（删“dial”或新增公开选项并测试） |
| `docs/packages/storage.md:213-219` | `ValidateKey` 只按 `/` 切分拒绝 `..`；`pathFor` 用 `filepath.Clean` 折叠，保留原始 key | `storage.go:118-146` 已拒绝空段、`.`/`..`、前导/尾随/重复 `/`、反斜杠、控制字符、尾随点/空格；`:220-232` 仅对 `.meta` 后缀转义；`docs/packages/storage.md:145` 的 S3 章节已更新 | 部分更新，仍不一致 |
| `docs/packages/storage.md:228` | `.meta` 后缀“长度大于 6”才转义 | `storage.go:222-232` 对所有以 `.meta` 结尾的段（含恰好 `.meta`）执行 `%2Emeta` 转义 | 不一致 |
| `docs/packages/storage.md:241` | 最后一段以 `.meta` 结尾就取前缀作为属主 key | `storage.go:197-203` 对 `len(last) <= len(".meta")` 直接返回 false（不取空前缀） | 细节不一致（注明精确 `.meta` 例外） |
| `docs/packages/timeutil.md:100` | `time.Time{}` 作为输入保持零值语义 | `StartOfDay` 保持零值（`timeutil_test.go:134`），但 `EndOfDay/EndOfWeek/EndOfMonth`（`timeutil.go:158-160,170-172,181-183`）返回非零时间 | 不一致（限定仅 `StartOfDay`） |
| `docs/packages/timeutil.md:106` | 毫秒转换不会丢失毫秒以下子秒精度（仅按毫秒取整） | `ToUnixMillis` 调用 `UnixMilli` 会截断子毫秒；`FromUnixMillis` 无法恢复被截断子毫秒 | 表述自相矛盾/易误解 |
| `docs/packages/timeutil.md:7,132,232` | 只支持固定 `.mmm` 无时区格式/固定布局 | `timeutil.go:62-93` 已显式校验固定长度与 `.` 后三位数字；测试 `timeutil_test.go:380-404` 拒绝其他分数秒/逗号 | 已一致（已修复） |
| `docs/packages/idgen.md:14,45,285` | 包级 `timeNowMillis` 与实例 `nowMillis` 是测试注入口/注入用 | `snowflake.go:67` 仅构造校验使用 `timeNowMillis`，`:77` 实例固定用 `time.Now().UnixMilli()`；构造不接受时钟参数 | 不一致/易误导 |
| `docs/packages/random.md:90` | 测试固定输出时应注入确定性 `io.Reader` | `random.go:38-39` 的 `reader` 未导出，外部测试无法注入确定性 reader | 不一致（公开 Reader/选项或改为断言不变式） |
| `docs/packages/crypto.md:3,46,158-175,194-198` | 无全局状态/无版本字段，解密始终走 `decryptionKey` 派生，密文不携带版本号 | `crypto.go:26,98,111-123` 新密文带 `v1:` 前缀且版本化解密仅接受 32 字节 key，仅无前缀旧密文可派生；`:24,38,201-207,289-323` 新增 RSA 位数/输入上限；`:73,76` 存在测试 seam | 不一致（本次新增漂移，需同步） |
| `docs/packages/verify.md:19-27,61,81,120-132` | Options/sentinel 表未含 `MaxSubjectLength`/`ErrSubjectTooLong`；仅描述 `subject != ""` | `verify.go:25-26,37-38,57,118-126` 增加去空白判空、字节长度上限与对应 sentinel；测试 `limits_test.go:439-476` | 不一致 |
| `docs/packages/redirect.md` | 已说明 `ValidateLocation`/`Valid`、安全约束、便捷构造器需消费侧校验与 gRPC `REDIRECT_UNSUPPORTED` | 与当前 `redirect.go:55-136`、`errs.go:337-402`、`response.go:235-260` 行为一致 | 已一致（U-18 仅剩便捷构造器签名约束） |
| `docs/packages/verify.md:179,199-219` | 并发冷却/容量与安全行为说明 | 与 `verify.go:171-211` 及 `limits_test.go:170-241` 基本一致；无冷却覆盖重置 attempts 的安全提示仍需加强（U-05） | 行为一致，提示可加强 |

## 4. 权衡

1. **错误契约完整性 vs 模板 API 体积**：为每个内部失败增加导出 sentinel 会扩大公共面，但工具包被业务层广泛复用，错误分类是刚需。本次 `crypto` RSA 上限与 `verify` 长度 sentinel 的做法可延续到对称/HMAC、`mail` 与 `idgen`：只为调用方需要分支处理的条件导出稳定 sentinel，底层原因用 `%w` 保留。
2. **历史兼容 vs 格式与路径简洁性**：`crypto` 已用 `v1:` 前缀隔离新旧格式，仅无前缀旧密文保留短密钥派生回退，方向正确；建议把 legacy 回退收敛为显式 API/选项，避免新写入继续产生歧义。`storage` 已强制规范 key，旧布局 fallback 复杂性被限制在本地实现文档与代码中。
3. **测试 seam 的简单性 vs 并发/真实性**：包级变量替换让失败注入测试容易达到 100% 覆盖率，但牺牲并行测试能力，并产生 `storage` seam 关闭 `os.Root`、`idgen` 时钟 seam 脱节、`verify` 新增 `digitsGenerator` 等问题。新扩展（如 `redirect`）保持无状态是正确方向；存量 seam 至少标注“仅包内串行测试”，新能力优先使用不可变 Options 注入依赖。
4. **安全默认 vs 灵活配置**：`mail` 的 `TLSAuto` 在配置用户名时拒绝无 STARTTLS 的连接是正确的安全默认，但 `TLSDisabled`/非法 `TLSMode` 的宽松分支削弱了默认；`redirect` 已由消费侧校验兜底便捷构造器的非法 Location，但构造入口仍不返回 error，同类入口的契约不一致尚存（U-18）。建议把“不安全模式”和“宽松输入”做成显式且易审计的选项，并统一“非法配置报错”而非静默回退。
5. **最小接口 vs 远端适配能力**：`ObjectStore` 保持最小四方法是合理的；`S3Store` 通过具体类型提供 Stat/List/预签名/桶管理，验证了“可选接口扩展”而非把所有能力塞进主接口的方向（细节见 `docs/design/file-storage.md`）。`ErrKeyConflict`/`ErrCommitted` 等本地语义仍应限制在 `LocalStore` 契约中。
6. **惰性清理 vs 后台生命周期**：`verify` 与 `MemoryLocker` 用惰性清理避免 goroutine/Close 生命周期，适合模板默认；`verify` 已修复容量统计忽略过期条目/重复 subject 的问题，但代价仍是空闲时过期条目常驻与全表扫描。建议文档化容量假设，必要时提供 `Cleanup()`/`Close()` 或容量上限选项。
7. **文档详尽度 vs 漂移成本**：`docs/packages/*.md` 非常详尽，此前行为修复曾产生漂移（`crypto` 版本/上限、`verify` subject、`storage` key）；本轮 `redirect`/`file`/`errs`/`response`/`i18n`/`storage` 文档已同步新行为与边界；后续仍建议将关键行为声明绑定到测试/示例，修改行为时同次提交同步文档，以降低同步负担。

## 5. 非目标

- 不修改任何代码、其他文档（含 `docs/design/file-storage.md`）、`docs/design-review.md`、`README.md`、`CHANGELOG.md`，不执行 `git commit`；本文件仅记录审查结论与建议。
- 不展开 `storage.S3Store`、`internal/pkg/file` 的配置/分片/预签名/上传下载细节，仅保留与工具包共性相关的 key/LocalStore 边界并引用 `docs/design/file-storage.md`；不覆盖本次范围之外的包（如 `auth`、`cache`、`configx`、`client`、`database`、`i18n`、`logger`、`mq`、`response` 等），除非它们与工具包契约或 `redirect` 集成直接相关。
- 不进行渗透测试、密码学形式化证明、性能基准测试或第三方依赖 CVE 审计；安全结论基于源码审查与现有测试。
- 不要求实现新的加密算法、分布式锁算法（如 Redlock/fencing token 服务端实现）、S3/OSS 适配器或迁移工具；只给出模板扩展方向与契约建议。
- 不将现有包强行合并成统一大包或引入全局 `errs` 依赖；目标是让各工具包在保持独立性的前提下约定一致（例如 `redirect` 通过 `Redirector` 接口与 `errs`/`i18n`/`response` 协同）。

## 6. 相关文件

- 实现源码：
  - `internal/pkg/crypto/crypto.go`
  - `internal/pkg/random/random.go`
  - `internal/pkg/timeutil/timeutil.go`
  - `internal/pkg/idgen/uuid.go`、`internal/pkg/idgen/snowflake.go`
  - `internal/pkg/verify/verify.go`
  - `internal/pkg/mail/mail.go`、`internal/pkg/mail/sms.go`
  - `internal/pkg/storage/storage.go`、`internal/pkg/storage/s3.go`（S3 细节见 `docs/design/file-storage.md`）
  - `internal/pkg/lock/lock.go`
  - `internal/pkg/redirect/redirect.go`
  - 集成点：`internal/pkg/errs/errs.go`、`internal/pkg/i18n/i18n.go`、`internal/pkg/response/response.go`、`internal/server/http.go`、`internal/server/middleware.go`、`internal/server/grpc.go`
- 测试文件：
  - `internal/pkg/crypto/crypto_test.go`
  - `internal/pkg/random/random_test.go`
  - `internal/pkg/timeutil/timeutil_test.go`
  - `internal/pkg/idgen/idgen_test.go`、`internal/pkg/idgen/idgen_extra_test.go`
  - `internal/pkg/verify/{verify,extra,limits,reliability}_test.go`
  - `internal/pkg/mail/{mail,extra,sms,smtp,reliability}_test.go`
  - `internal/pkg/storage/{storage,extra,legacy,conflict,hardening,reliability,security_atomic,seam,key,s3}_test.go`
  - `internal/pkg/lock/{lock,extra,lease}_test.go`
  - `internal/pkg/redirect/redirect_test.go`、`internal/pkg/errs/redirect_test.go`、`internal/pkg/i18n/i18n_test.go`、`internal/pkg/response/response_test.go`、`internal/server/redirect_test.go`
- 文档基线：
  - `docs/packages/crypto.md`、`docs/packages/random.md`、`docs/packages/timeutil.md`、`docs/packages/idgen.md`
  - `docs/packages/verify.md`、`docs/packages/mail.md`、`docs/packages/storage.md`、`docs/packages/lock.md`、`docs/packages/redirect.md`
  - `docs/design/file-storage.md`（存储/文件边界引用）、`docs/packages.md`、`docs/gap-analysis.md`、`AGENTS.md`
