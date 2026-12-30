// Package crypto 提供加解密、签名验签等基础密码学封装。
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"strings"
)

const (
	keySize                 = 32
	rsaMinKeyBits           = 2048
	rsaMaxKeyBits           = 4096
	rsaDefaultBits          = 2048
	ciphertextVersionPrefix = "v1:"
)

var (
	errEmptyKey     = errors.New("crypto: key is empty")
	errInvalidKey   = errors.New("crypto: key must be 32 bytes")
	errBadSignature = errors.New("crypto: invalid signature")
	// ErrInvalidRSAPublicKey 表示无法从 PEM 解析有效的 RSA 公钥。
	ErrInvalidRSAPublicKey = errors.New("crypto: invalid RSA public key")
	// ErrInvalidRSAPrivateKey 表示无法从 PEM 解析有效的 RSA 私钥。
	ErrInvalidRSAPrivateKey = errors.New("crypto: invalid RSA private key")
	// ErrInvalidRSAKeyBits 表示请求的 RSA 密钥位数不受支持。
	ErrInvalidRSAKeyBits = errors.New("crypto: RSA key bits must be 0 (default 2048) or between 2048 and 4096")
	// ErrRSAKeyTooSmall 表示 RSA 密钥长度低于最低安全要求。
	ErrRSAKeyTooSmall = errors.New("crypto: RSA key must be at least 2048 bits")
	// ErrRSAPlaintextTooLarge 表示 RSA 明文超过当前密钥的 OAEP 块大小上限。
	ErrRSAPlaintextTooLarge = errors.New("crypto: RSA plaintext exceeds maximum size for key")
	// ErrRSACiphertextTooLarge 表示 RSA 密文超过支持的密钥长度上限。
	ErrRSACiphertextTooLarge = errors.New("crypto: RSA ciphertext exceeds maximum size")
	// ErrNilReader 表示流式摘要读取器为空。
	ErrNilReader = errors.New("crypto: reader is nil")
)

func validateKey(key []byte) error {
	if len(key) == 0 {
		return errEmptyKey
	}
	if len(key) != keySize {
		return errInvalidKey
	}
	return nil
}

// decryptionKey 为解密选择密钥：32 字节密钥直接使用新格式；非空的其他长度
// 密钥回退到旧版 SHA-256 派生方式，以便升级后仍能读取历史密文。加密路径
// 仍严格只接受 32 字节密钥。
func decryptionKey(key []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, errEmptyKey
	}
	if len(key) == keySize {
		return key, nil
	}
	sum := sha256.Sum256(key)
	return sum[:], nil
}

var randomReader io.Reader = rand.Reader

// generateRSAKey 用于测试注入密钥生成失败，生产代码使用 rsa.GenerateKey。
var generateRSAKey = rsa.GenerateKey

// Encrypt 使用 AES-256-GCM 加密明文，返回 v1: 前缀的 base64url(nonce||ciphertext)。
// key 必须为 32 字节。
func Encrypt(plaintext, key []byte) (string, error) {
	return EncryptWithAAD(plaintext, key, nil)
}

// EncryptWithAAD 使用 AES-256-GCM 加密明文并绑定附加认证数据（AAD）。
// 返回 "v1:" 版本前缀加 base64url(nonce||ciphertext)；key 必须为 32 字节。
func EncryptWithAAD(plaintext, key, aad []byte) (string, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	// 32 字节 key 已校验，AES-256 与 GCM 构造不会失败。
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(randomReader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, aad)
	return ciphertextVersionPrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Decrypt 解密 Encrypt 生成的密文。
func Decrypt(ciphertext string, key []byte) ([]byte, error) {
	return DecryptWithAAD(ciphertext, key, nil)
}

// DecryptWithAAD 解密 EncryptWithAAD 生成并绑定同一 AAD 的密文。
// 带 "v1:" 版本前缀的新密文只接受 32 字节密钥；无前缀的旧密文为兼容历史
// 数据，非空且非 32 字节的密钥会回退到 SHA-256 派生密钥解密。
func DecryptWithAAD(ciphertext string, key, aad []byte) ([]byte, error) {
	var derived []byte
	if strings.HasPrefix(ciphertext, ciphertextVersionPrefix) {
		if err := validateKey(key); err != nil {
			return nil, err
		}
		derived = key
		ciphertext = strings.TrimPrefix(ciphertext, ciphertextVersionPrefix)
	} else {
		var err error
		derived, err = decryptionKey(key)
		if err != nil {
			return nil, err
		}
	}
	raw, err := base64.RawURLEncoding.DecodeString(ciphertext)
	if err != nil {
		return nil, err
	}
	// 派生后的 key 恒为 32 字节，AES-256 与 GCM 构造不会失败。
	block, _ := aes.NewCipher(derived)
	gcm, _ := cipher.NewGCM(block)
	if len(raw) < gcm.NonceSize() {
		return nil, errors.New("crypto: ciphertext is too short")
	}
	nonce, data := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	return gcm.Open(nil, nonce, data, aad)
}

// SignE 计算 HMAC-SHA256 签名并返回十六进制字符串，空 key 返回错误。
func SignE(payload, key []byte) (string, error) {
	if len(key) == 0 {
		return "", errEmptyKey
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Sign 计算 HMAC-SHA256 签名，返回十六进制字符串。空 key 时返回空串。
func Sign(payload, key []byte) string {
	signature, err := SignE(payload, key)
	if err != nil {
		return ""
	}
	return signature
}

// VerifySignatureE 常量时间校验 HMAC 签名，空 key 或无效签名返回错误。
func VerifySignatureE(payload []byte, signature string, key []byte) error {
	if len(key) == 0 {
		return errEmptyKey
	}
	sig, err := hex.DecodeString(signature)
	if err != nil {
		return errBadSignature
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	expected := mac.Sum(nil)
	if !hmac.Equal(sig, expected) {
		return errBadSignature
	}
	return nil
}

// VerifySignature 常量时间校验 HMAC 签名。空 key 时返回 false。
func VerifySignature(payload []byte, signature string, key []byte) bool {
	return VerifySignatureE(payload, signature, key) == nil
}

// MD5 计算数据的 MD5 摘要并返回小写十六进制字符串。
// MD5 仅适用于非安全场景的完整性校验，不应用于密码、签名或抗碰撞需求。
func MD5(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// MD5Reader 从 r 流式计算 MD5 摘要并返回小写十六进制字符串。
func MD5Reader(r io.Reader) (string, error) {
	if r == nil {
		return "", ErrNilReader
	}
	hash := md5.New()
	if _, err := io.Copy(hash, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// GenerateRSAKeyPair 生成 RSA 密钥对并返回 PKCS#8 私钥 PEM 与 PKIX 公钥 PEM。
// bits 为 0 时使用默认 2048 位；仅支持 2048 至 4096 位。
func GenerateRSAKeyPair(bits int) (privateKeyPEM, publicKeyPEM []byte, err error) {
	if bits == 0 {
		bits = rsaDefaultBits
	}
	if bits < rsaMinKeyBits || bits > rsaMaxKeyBits {
		return nil, nil, ErrInvalidRSAKeyBits
	}
	privateKey, err := generateRSAKey(randomReader, bits)
	if err != nil {
		return nil, nil, err
	}
	// RSA 私钥/公钥的 PKCS#8/PKIX 编码不会失败。
	privateDER, _ := x509.MarshalPKCS8PrivateKey(privateKey)
	publicDER, _ := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	privateKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})
	publicKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	return privateKeyPEM, publicKeyPEM, nil
}

// RSAPublicKeyFromPEM 解析 PKIX（PUBLIC KEY）或 PKCS#1（RSA PUBLIC KEY）公钥 PEM。
func RSAPublicKeyFromPEM(publicKeyPEM []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(publicKeyPEM)
	if block == nil {
		return nil, ErrInvalidRSAPublicKey
	}
	var publicKey *rsa.PublicKey
	switch strings.TrimSpace(block.Type) {
	case "RSA PUBLIC KEY":
		parsed, err := x509.ParsePKCS1PublicKey(block.Bytes)
		if err != nil {
			return nil, errors.Join(ErrInvalidRSAPublicKey, err)
		}
		publicKey = parsed
	case "PUBLIC KEY":
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, errors.Join(ErrInvalidRSAPublicKey, err)
		}
		casted, ok := parsed.(*rsa.PublicKey)
		if !ok {
			return nil, ErrInvalidRSAPublicKey
		}
		publicKey = casted
	default:
		return nil, ErrInvalidRSAPublicKey
	}
	if publicKey == nil || publicKey.N == nil || publicKey.N.BitLen() < rsaMinKeyBits {
		return nil, ErrRSAKeyTooSmall
	}
	return publicKey, nil
}

// RSAPrivateKeyFromPEM 解析 PKCS#8（PRIVATE KEY）或 PKCS#1（RSA PRIVATE KEY）私钥 PEM。
func RSAPrivateKeyFromPEM(privateKeyPEM []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(privateKeyPEM)
	if block == nil {
		return nil, ErrInvalidRSAPrivateKey
	}
	var privateKey *rsa.PrivateKey
	switch strings.TrimSpace(block.Type) {
	case "RSA PRIVATE KEY":
		parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.Join(ErrInvalidRSAPrivateKey, err)
		}
		privateKey = parsed
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.Join(ErrInvalidRSAPrivateKey, err)
		}
		casted, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, ErrInvalidRSAPrivateKey
		}
		privateKey = casted
	default:
		return nil, ErrInvalidRSAPrivateKey
	}
	if privateKey == nil || privateKey.N == nil || privateKey.N.BitLen() < rsaMinKeyBits {
		return nil, ErrRSAKeyTooSmall
	}
	// x509 解析器已对 RSA 私钥执行 Validate 校验。
	return privateKey, nil
}

// RSAEncrypt 使用 RSA-OAEP（SHA-256）公钥加密明文，返回无填充 base64url 密文。
// 明文长度受 RSA 块大小限制，超长时返回 ErrRSAPlaintextTooLarge，应改用混合加密。
func RSAEncrypt(plaintext, publicKeyPEM []byte) (string, error) {
	publicKey, err := RSAPublicKeyFromPEM(publicKeyPEM)
	if err != nil {
		return "", err
	}
	maxPlaintext := publicKey.Size() - 2*sha256.Size - 2
	if len(plaintext) > maxPlaintext {
		return "", ErrRSAPlaintextTooLarge
	}
	encrypted, err := rsa.EncryptOAEP(sha256.New(), randomReader, publicKey, plaintext, nil)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encrypted), nil
}

// RSADecrypt 使用 RSA-OAEP（SHA-256）私钥解密并返回明文。
// 密文输入超过支持密钥长度上限时返回 ErrRSACiphertextTooLarge。
func RSADecrypt(ciphertext string, privateKeyPEM []byte) ([]byte, error) {
	if len(ciphertext) > base64.RawURLEncoding.EncodedLen(rsaMaxKeyBits/8) {
		return nil, ErrRSACiphertextTooLarge
	}
	privateKey, err := RSAPrivateKeyFromPEM(privateKeyPEM)
	if err != nil {
		return nil, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(ciphertext)
	if err != nil {
		return nil, err
	}
	if len(raw) > privateKey.Size() {
		return nil, ErrRSACiphertextTooLarge
	}
	return rsa.DecryptOAEP(sha256.New(), randomReader, privateKey, raw, nil)
}
