# internal/pkg/crypto

对称/非对称加解密、HMAC、RSA-OAEP 与 MD5 摘要的基础封装，位于 `internal/pkg/crypto/crypto.go`。包内没有全局状态型配置，所有密钥均由调用方在每次调用时显式传入。

## 概述

包提供四组能力：

- **认证加密**：基于 Go 标准库 `crypto/aes` 与 `crypto/cipher` 的 AES-256-GCM，提供 `Encrypt` / `Decrypt` 以及带附加认证数据（AAD）的 `EncryptWithAAD` / `DecryptWithAAD`。
- **消息签名**：基于 `crypto/hmac` + `crypto/sha256` 的 HMAC-SHA256，提供返回错误的 `SignE` / `VerifySignatureE` 以及便捷布尔/字符串版本 `Sign` / `VerifySignature`。
- **RSA 非对称加密**：基于 `crypto/rsa` 的 RSA-OAEP（SHA-256），提供密钥对生成、PEM 解析、`RSAEncrypt` / `RSADecrypt`，支持 PKCS#8/PKCS#1 私钥与 PKIX/PKCS#1 公钥，最低密钥长度 2048 位。
- **MD5 摘要**：提供 `MD5` 与流式 `MD5Reader`，返回小写十六进制摘要；仅适用于非安全场景的完整性校验。

AES 加密输出为无填充的 base64url（`base64.RawURLEncoding`）字符串，内容布局为 `nonce || ciphertext || tag`，其中 nonce 由 GCM 的 `NonceSize()` 决定（标准为 12 字节），tag 为 GCM 的 16 字节认证标签。RSA 密文同样使用无填充 base64url 编码。

## 配置

本包不使用配置文件或环境变量；关键输入只有每次调用传入的 `key`、明文/密文、签名与可选的 `aad`。

| 项目 | 值 | 说明 |
|------|----|------|
| 密钥长度（加密路径） | 32 字节 | 对应 AES-256，必须严格满足 |
| 密钥长度（解密路径） | 非空任意长度 | 32 字节直接使用；其他长度回退 SHA-256 派生 |
| 加密算法 | AES-256-GCM | 由 32 字节密钥构造 |
| 编码 | `base64.RawURLEncoding` | 无 `=` 填充的 URL 安全 base64 |
| 签名算法 | HMAC-SHA256 | 输出小写十六进制字符串 |
| RSA 加密 | RSA-OAEP（SHA-256） | 最低 2048 位；密文 `base64.RawURLEncoding` |
| MD5 摘要 | MD5 | 输出小写十六进制字符串；非安全场景 |
| 随机源 | `crypto/rand.Reader` | 包级变量 `randomReader`，仅测试注入 |

## API

### 加解密

```go
func Encrypt(plaintext, key []byte) (string, error)
func EncryptWithAAD(plaintext, key, aad []byte) (string, error)
func Decrypt(ciphertext string, key []byte) ([]byte, error)
func DecryptWithAAD(ciphertext string, key, aad []byte) ([]byte, error)
func validateKey(key []byte) error
func decryptionKey(key []byte) ([]byte, error)
```

- `Encrypt` 等价于 `EncryptWithAAD(plaintext, key, nil)`。
- `Decrypt` 等价于 `DecryptWithAAD(ciphertext, key, nil)`。
- `EncryptWithAAD` 先调用 `validateKey` 校验密钥：空 key 返回 `errEmptyKey`，长度不为 32 返回 `errInvalidKey`。随后生成随机 nonce，调用 `gcm.Seal(nonce, nonce, plaintext, aad)`，再以 `base64.RawURLEncoding` 编码。若 `io.ReadFull(randomReader, nonce)` 失败，原样返回随机源错误。
- `DecryptWithAAD` 的密钥选择由 `decryptionKey` 完成：
  - key 长度为 0：返回 `errEmptyKey`；
  - key 长度恰为 32：直接使用 key；
  - key 非空且长度不为 32：计算 `sha256.Sum256(key)`，使用其 32 字节摘要作为 AES-256 密钥。
  之后进行 base64url 解码（失败返回 `encoding/base64` 的原始错误），检查解码结果长度不小于 `gcm.NonceSize()`（否则返回 `errors.New("crypto: ciphertext is too short")`），切分 nonce 与密文后调用 `gcm.Open(nil, nonce, data, aad)`。认证失败（密钥错误、AAD 不匹配、密文被篡改）返回 GCM 错误，明文不会被返回。

AAD 语义：`EncryptWithAAD` 与 `DecryptWithAAD` 必须使用**完全相同**的 AAD 字节串；改变或缺失 AAD 会导致认证失败。`Encrypt`/`Decrypt` 使用 `nil` AAD，因此可与 `EncryptWithAAD(..., nil)`/`DecryptWithAAD(..., nil)` 互相兼容。

### 签名验签

```go
func SignE(payload, key []byte) (string, error)
func Sign(payload, key []byte) string
func VerifySignatureE(payload []byte, signature string, key []byte) error
func VerifySignature(payload []byte, signature string, key []byte) bool
```

- `SignE`：`len(key) == 0` 返回 `errEmptyKey`；否则使用 `hmac.New(sha256.New, key)` 写入 `payload`，返回 `hex.EncodeToString` 结果。
- `Sign`：调用 `SignE`，出错时返回空字符串 `""`；成功返回与 `SignE` 相同的十六进制签名。
- `VerifySignatureE`：空 key 返回 `errEmptyKey`；`hex.DecodeString(signature)` 失败返回 `errBadSignature`；重新计算 HMAC 后通过 `hmac.Equal(sig, expected)` 做常量时间比较，不相等返回 `errBadSignature`。签名长度无关，但解码后的字节必须与期望值完全相等。
- `VerifySignature`：返回 `VerifySignatureE(...) == nil`，因此空 key、非法十六进制、签名不匹配均返回 `false`。

注意：`Sign`/`VerifySignature` 不返回错误，无法区分「空 key」与「签名不匹配/格式错误」；需要精确区分时应使用 `E` 后缀版本。签名 key 没有长度限制，但生产环境应使用足够长的随机密钥。

### RSA 加解密

```go
func GenerateRSAKeyPair(bits int) (privateKeyPEM, publicKeyPEM []byte, err error)
func RSAPublicKeyFromPEM(publicKeyPEM []byte) (*rsa.PublicKey, error)
func RSAPrivateKeyFromPEM(privateKeyPEM []byte) (*rsa.PrivateKey, error)
func RSAEncrypt(plaintext, publicKeyPEM []byte) (string, error)
func RSADecrypt(ciphertext string, privateKeyPEM []byte) ([]byte, error)
```

- `GenerateRSAKeyPair`：`bits == 0` 使用默认 2048 位，低于 2048 位返回 `ErrInvalidRSAKeyBits`；私钥使用 PKCS#8 `PRIVATE KEY` PEM，公钥使用 PKIX `PUBLIC KEY` PEM。随机源读取失败返回原始错误。
- `RSAPublicKeyFromPEM`：解析 `PUBLIC KEY`（PKIX）或 `RSA PUBLIC KEY`（PKCS#1）；无效 PEM/类型/内容返回 `ErrInvalidRSAPublicKey`（包装底层解析错误），非 RSA 公钥返回 `ErrInvalidRSAPublicKey`；密钥模数低于 2048 位返回 `ErrRSAKeyTooSmall`。
- `RSAPrivateKeyFromPEM`：解析 `PRIVATE KEY`（PKCS#8）或 `RSA PRIVATE KEY`（PKCS#1）；无效 PEM/类型/内容或非 RSA 私钥返回 `ErrInvalidRSAPrivateKey`；低于 2048 位返回 `ErrRSAKeyTooSmall`。x509 解析器已执行 RSA 私钥 Validate 校验。
- `RSAEncrypt`：使用 RSA-OAEP + SHA-256（label 为 nil）加密明文并返回无填充 base64url 密文。明文长度受 RSA-OAEP 块大小限制（2048 位密钥下最多 190 字节，超出返回 `rsa.ErrMessageTooLong`）；需要加密任意长度数据时应在上层使用混合加密（例如 RSA-OAEP 封装随机 AES 密钥 + `EncryptWithAAD`）。
- `RSADecrypt`：解析私钥、base64url 解码并执行 RSA-OAEP 解密；无效私钥/base64/密文分别返回对应错误，认证失败不会返回明文。

### MD5 摘要

```go
func MD5(data []byte) string
func MD5Reader(r io.Reader) (string, error)
```

- `MD5`：返回 `md5.Sum(data)` 的小写十六进制字符串（例如空数据为 `d41d8cd98f00b204e9800998ecf8427e`）。
- `MD5Reader`：从 `io.Reader` 流式计算，适合大文件/流；`r == nil` 返回 `ErrNilReader`，读取失败返回原始错误。
- MD5 已被证明存在碰撞且不具备抗碰撞安全强度，仅用于缓存键、去重或非安全完整性校验；**禁止用于密码哈希、数字签名或任何安全认证场景**，密码请使用 `auth.HashPassword`（bcrypt），消息完整性请使用 HMAC/RSA 或更现代哈希。

## 示例

### 加密并绑定租户上下文

```go
key := []byte(os.Getenv("DATA_ENCRYPTION_KEY")) // 必须 32 字节

ciphertext, err := crypto.EncryptWithAAD([]byte("sensitive-value"), key, []byte("tenant-42"))
if err != nil {
    return err
}

plaintext, err := crypto.DecryptWithAAD(ciphertext, key, []byte("tenant-42"))
if err != nil {
    return err // AAD 不同或密钥不同都会在这里失败
}
_ = plaintext
```

### 生成与校验 HMAC 签名

```go
sig, err := crypto.SignE([]byte(payload), []byte(secret))
if err != nil {
    return err // 例如 secret 为空
}

if err := crypto.VerifySignatureE([]byte(payload), sig, []byte(secret)); err != nil {
    return errors.New("signature rejected")
}
```

## 行为、错误、并发与安全

### 错误语义

包内三个未导出 sentinel：

| 变量 | 消息 | 触发场景 |
|------|------|----------|
| `errEmptyKey` | `crypto: key is empty` | 加解密或签名验签传入空 key |
| `errInvalidKey` | `crypto: key must be 32 bytes` | 加密路径传入非 32 字节 key |
| `errBadSignature` | `crypto: invalid signature` | 验签时签名非十六进制或不匹配 |

其他错误直接来自标准库或包内临时构造：随机源读取失败、base64 解码失败、密文长度不足、GCM/OAEP 认证失败。除以下导出错误外，内部 sentinel 未导出，外部调用方通常只能通过错误文本或行为判断，不能直接 `errors.Is`；如需对外暴露稳定错误码，应在业务层重新包装。

| 导出 Sentinel | 消息 | 触发场景 |
|---|---|---|
| `ErrInvalidRSAPublicKey` | `crypto: invalid RSA public key` | RSA 公钥 PEM 类型/内容非法或非 RSA 公钥 |
| `ErrInvalidRSAPrivateKey` | `crypto: invalid RSA private key` | RSA 私钥 PEM 类型/内容非法或非 RSA 私钥 |
| `ErrInvalidRSAKeyBits` | `crypto: RSA key bits must be 0 (default 2048) or >= 2048` | 生成密钥请求位数非法 |
| `ErrRSAKeyTooSmall` | `crypto: RSA key must be at least 2048 bits` | 解析到低于 2048 位的 RSA 密钥 |
| `ErrNilReader` | `crypto: reader is nil` | `MD5Reader` 传入 nil |

`DecryptWithAAD` 对旧密钥路径不会执行 `len(key) != 32` 的拒绝：只要 key 非空就会尝试解密，因此错误 key 通常表现为 GCM 认证失败，而不是 `errInvalidKey`。

### 兼容性回退规则

- 历史密文若由「SHA-256(短 key) 作为 AES-256 密钥」生成，当前 `Decrypt` / `DecryptWithAAD` 使用相同短 key 时会派生相同 32 字节密钥并成功解密。
- 32 字节 key 在解密时直接使用，不走派生，因此由 32 字节 key 生成的旧格式密文同样可解。
- 加密路径始终严格校验 32 字节，禁止使用短 key 生成新密文；测试中验证了短 key 调用 `EncryptWithAAD` 返回 `errInvalidKey`。
- 回退规则意味着任意非空长度（包括 1 字节、16 字节）的 key 都会被 SHA-256 扩展后接受用于解密，这仅用于历史兼容，不应作为新密钥方案。

### 随机源与测试 seam

- 包级变量 `var randomReader io.Reader = rand.Reader` 用于生成 nonce，测试通过替换该变量模拟随机源失败（`crypto_test.go` 中 `failingRandom`）。
- `randomReader` 是全局可变变量，不是并发安全的注入点；仅应在测试串行阶段临时替换并在 `defer` 中恢复，生产代码不要修改。

### 并发

所有导出函数不持有包级可变状态（除只读随机源），可并发调用。每次加密都会读取全新随机 nonce，同一个 key 下重复加密相同明文得到不同密文。`Sign`/`VerifySignature` 亦无共享状态。

### 安全注意事项

- **密钥管理**：32 字节密钥应来自安全随机源并通过环境变量或密钥管理服务注入，不要硬编码或写入 `configs/`。
- **nonce 唯一性**：GCM 安全性依赖 nonce 不重复；实现每次从 `crypto/rand` 读取完整 nonce，调用方不要自行预生成或复用 nonce。
- **AAD 绑定**：将租户、资源 ID、用途等上下文放入 AAD，可防止密文被跨上下文重放；但 AAD 不在密文中明文保存，需由调用方一致重建。
- **完整性提示**：GCM 同时提供机密性与完整性，但密文格式未包含版本号；更换格式时需要业务层兼容策略。
- **常量时间**：HMAC 验签使用 `hmac.Equal`，避免逐字节短路比较；但 base64/hex 解码失败与认证失败的错误路径不同，不应向外部泄露过多内部细节。
- **空 key 防护**：`SignE`/`VerifySignatureE` 显式拒绝空 key，避免以空 HMAC 密钥接受伪造签名；不要依赖 `Sign`/`VerifySignature` 的零值返回值做安全判断之外的处理。
- **短 key 派生仅解密**：新系统统一使用 32 字节 key；短 key 回退路径的存在不应被当作弱密钥可接受的依据。
- **RSA 使用规范**：使用 RSA-OAEP（当前实现固定 SHA-256）而不是 PKCS#1 v1.5；拒绝低于 2048 位的密钥；不要用 RSA 加密超过 OAEP 长度限制的明文，长数据使用混合加密。
- **RSA 密钥管理**：私钥 PEM 必须通过 Secret/KMS 注入并限制文件权限，不要写入仓库或日志；公钥可公开分发，但应校验来源避免被替换。
- **MD5 禁用范围**：`MD5`/`MD5Reader` 不提供安全强度，不能用于密码、Token、签名或防篡改校验；仅用于非安全兼容场景（如与既有 MD5 协议/文件校验值对齐）。

## 集成

- 本包目前未被仓库内业务代码直接引用，可直接在 `biz` 或 `data` 层按需导入；注意不要将明文密钥写入日志或错误信息。除加载密钥外，RSA 密钥生成与加解密开销较高，避免在高频热路径使用，且同一密钥对象/RSA 操作应遵循标准库并发安全约定。
- 需要与外部系统交换 RSA 密文时，对方必须使用相同的 RSA-OAEP + SHA-256 与无填充 base64url 编码；PEM 私钥支持 PKCS#8/PKCS#1，公钥支持 PKIX/PKCS#1。
- MD5 仅用于历史格式兼容或非安全校验，新安全功能请选择 HMAC-SHA256、SHA-256 或 RSA-OAEP 等本包已有算法。
- 调用位于业务逻辑中时，建议将 `EncryptWithAAD`/`DecryptWithAAD` 的失败包装为 `internal/pkg/errs` 中的领域错误，避免原始标准库错误直接暴露。
- 用于 webhook、令牌、回调参数签名时，建议使用 `SignE`/`VerifySignatureE`，并在签名前规范化 payload 编码；`Sign`/`VerifySignature` 适合无需区分失败原因的简单场景。
- 解密旧数据时保留原始短 key 即可兼容历史密文；迁移时可逐步解密后再以 32 字节 key 重新加密，但当前包不提供自动迁移工具。

## 限制

- 对称加密仅支持 AES-256-GCM 单一算法，不提供 AES-CBC、流式加解密或密钥轮换/版本字段。
- RSA 仅实现 RSA-OAEP 加密/解密与密钥生成/解析，不提供 RSA-PSS/PKCS#1 v1.5 签名验签；需要签名请使用 HMAC 或另行封装 RSA-PSS。RSA 不内置混合加密，大消息需业务层组合 AES。
- RSA PEM 解析要求密钥不低于 2048 位；已有 1024 位历史密钥无法用于本封装的加解密。
- MD5 不抗碰撞，仅为兼容/非安全摘要提供；不要用于安全边界。
- 密文未携带密钥版本，无法在一次调用中自动尝试多把密钥；多密钥轮换需由调用方循环尝试或自行加前缀。
- 整个明文/密文需一次性载入内存（`Encrypt`/`RSAEncrypt`）；大文件摘要可使用流式 `MD5Reader`。
- 旧的内部错误 sentinel 未导出，无法用 `errors.Is` 区分具体原因；短密文错误每次构造新错误值。RSA/MD5 新增错误已导出。
- `Sign`/`VerifySignature` 将空 key 折叠为 `""`/`false`，丢失原因信息。
- 旧密钥回退对任意非空长度 key 做 SHA-256 派生，不具备新密钥的强度约束检查。
