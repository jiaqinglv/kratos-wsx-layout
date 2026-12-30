package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestEncryptDecrypt(t *testing.T) {
	key := []byte("01234567890123456789012345678901")
	encrypted, err := Encrypt([]byte("hello"), key)
	if err != nil {
		t.Fatalf("Encrypt() error = %v", err)
	}
	if !strings.HasPrefix(encrypted, ciphertextVersionPrefix) {
		t.Fatalf("Encrypt() = %q, want version prefix %q", encrypted, ciphertextVersionPrefix)
	}
	if strings.Contains(encrypted, "hello") {
		t.Fatal("ciphertext contains plaintext")
	}
	decrypted, err := Decrypt(encrypted, key)
	if err != nil || string(decrypted) != "hello" {
		t.Fatalf("Decrypt() = %q, %v", decrypted, err)
	}
	// 32-byte key direct path
	otherKey := []byte("abcdefghijklmnopqrstuvwxyz012345")
	enc, err := Encrypt([]byte("data"), otherKey)
	if err != nil {
		t.Fatalf("Encrypt(32) error = %v", err)
	}
	if out, err := Decrypt(enc, otherKey); err != nil || string(out) != "data" {
		t.Fatalf("Decrypt(32) = %q, %v", out, err)
	}
	if _, err := Decrypt(encrypted, []byte("12345678901234567890123456789012")); err == nil {
		t.Fatal("Decrypt(wrong key) error = nil")
	}
	if _, err := Encrypt([]byte("x"), nil); err == nil {
		t.Fatal("Encrypt(empty key) error = nil")
	}
	if _, err := Encrypt([]byte("x"), []byte("weak")); err == nil {
		t.Fatal("Encrypt(weak key) error = nil")
	}
	if _, err := Encrypt([]byte("x"), []byte("0123456789abcdef")); err == nil {
		t.Fatal("Encrypt(16-byte key) error = nil")
	}
	if _, err := Decrypt("x", nil); err == nil {
		t.Fatal("Decrypt(empty key) error = nil")
	}
	if _, err := Decrypt("x", []byte("weak")); err == nil {
		t.Fatal("Decrypt(weak key) error = nil")
	}
	if _, err := Decrypt("not-base64***", key); err == nil {
		t.Fatal("Decrypt(bad base64) error = nil")
	}
	if _, err := Decrypt("aGVsbG8", key); err == nil {
		t.Fatal("Decrypt(short) error = nil")
	}
}

func TestEncryptDecryptWithAAD(t *testing.T) {
	key := []byte("01234567890123456789012345678901")
	enc, err := EncryptWithAAD([]byte("secret"), key, []byte("tenant-1"))
	if err != nil {
		t.Fatalf("EncryptWithAAD() error = %v", err)
	}
	out, err := DecryptWithAAD(enc, key, []byte("tenant-1"))
	if err != nil || string(out) != "secret" {
		t.Fatalf("DecryptWithAAD() = %q, %v", out, err)
	}
	if _, err := DecryptWithAAD(enc, key, []byte("tenant-2")); err == nil {
		t.Fatal("DecryptWithAAD(wrong aad) error = nil")
	}
	if _, err := DecryptWithAAD(enc, key, nil); err == nil {
		t.Fatal("DecryptWithAAD(missing aad) error = nil")
	}
	if _, err := EncryptWithAAD([]byte("x"), nil, []byte("aad")); err == nil {
		t.Fatal("EncryptWithAAD(empty key) error = nil")
	}
	if _, err := EncryptWithAAD([]byte("x"), []byte("weak"), []byte("aad")); err == nil {
		t.Fatal("EncryptWithAAD(weak key) error = nil")
	}
	if _, err := DecryptWithAAD("x", nil, []byte("aad")); err == nil {
		t.Fatal("DecryptWithAAD(empty key) error = nil")
	}
	if _, err := DecryptWithAAD("x", []byte("weak"), []byte("aad")); err == nil {
		t.Fatal("DecryptWithAAD(weak key) error = nil")
	}
	if _, err := DecryptWithAAD("not-base64***", key, nil); err == nil {
		t.Fatal("DecryptWithAAD(bad base64) error = nil")
	}
	if _, err := DecryptWithAAD("aGVsbG8", key, nil); err == nil {
		t.Fatal("DecryptWithAAD(short) error = nil")
	}
	// Encrypt/Decrypt 与 nil AAD 互通
	enc, err = EncryptWithAAD([]byte("plain"), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := Decrypt(enc, key); err != nil || string(out) != "plain" {
		t.Fatalf("Decrypt(enc with nil aad) = %q, %v", out, err)
	}
}

func TestSign(t *testing.T) {
	sig := Sign([]byte("payload"), []byte("key"))
	if sig == "" {
		t.Fatal("Sign() returned empty")
	}
	if !VerifySignature([]byte("payload"), sig, []byte("key")) {
		t.Fatal("VerifySignature(correct) = false")
	}
	if VerifySignature([]byte("other"), sig, []byte("key")) {
		t.Fatal("VerifySignature(other) = true")
	}
	if VerifySignature([]byte("payload"), sig, []byte("other")) {
		t.Fatal("VerifySignature(wrong key) = true")
	}
	if VerifySignature([]byte("payload"), "not-hex", []byte("key")) {
		t.Fatal("VerifySignature(invalid hex) = true")
	}
	// 空 key 必须拒绝签名和验签，即使签名为空串也不能通过。
	if got := Sign([]byte("payload"), nil); got != "" {
		t.Fatalf("Sign(empty key) = %q, want empty", got)
	}
	if _, err := SignE([]byte("payload"), nil); err == nil {
		t.Fatal("SignE(empty key) error = nil")
	}
	if VerifySignature([]byte("payload"), "", nil) {
		t.Fatal("VerifySignature(empty key) = true")
	}
	if err := VerifySignatureE([]byte("payload"), "", nil); err == nil {
		t.Fatal("VerifySignatureE(empty key) error = nil")
	}
	if err := VerifySignatureE([]byte("payload"), "not-hex", []byte("key")); err == nil {
		t.Fatal("VerifySignatureE(invalid hex) error = nil")
	}
	if err := VerifySignatureE([]byte("other"), sig, []byte("key")); err == nil {
		t.Fatal("VerifySignatureE(mismatch) error = nil")
	}
	if err := VerifySignatureE([]byte("payload"), sig, []byte("key")); err != nil {
		t.Fatalf("VerifySignatureE(correct) error = %v", err)
	}
}

type failingRandom struct{}

func (failingRandom) Read([]byte) (int, error) { return 0, errors.New("rand failed") }

func TestEncryptRandomError(t *testing.T) {
	orig := randomReader
	randomReader = failingRandom{}
	defer func() { randomReader = orig }()
	if _, err := Encrypt([]byte("x"), []byte("01234567890123456789012345678901")); err == nil {
		t.Fatal("Encrypt(random error) error = nil")
	}
	if _, err := EncryptWithAAD([]byte("x"), []byte("01234567890123456789012345678901"), []byte("aad")); err == nil {
		t.Fatal("EncryptWithAAD(random error) error = nil")
	}
}

func legacyEncrypt(plaintext, key []byte) string {
	derived := key
	if len(key) != 32 {
		sum := sha256.Sum256(key)
		derived = sum[:]
	}
	block, _ := aes.NewCipher(derived)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	sealed := gcm.Seal(nonce, nonce, plaintext, nil)
	return base64.RawURLEncoding.EncodeToString(sealed)
}

func TestDecryptLegacyDerivedKeyCompatibility(t *testing.T) {
	legacyKey := []byte("legacy-short-key")
	ciphertext := legacyEncrypt([]byte("legacy secret"), legacyKey)
	out, err := Decrypt(ciphertext, legacyKey)
	if err != nil || string(out) != "legacy secret" {
		t.Fatalf("Decrypt(legacy) = %q, %v", out, err)
	}
	if out, err := DecryptWithAAD(ciphertext, legacyKey, nil); err != nil || string(out) != "legacy secret" {
		t.Fatalf("DecryptWithAAD(legacy) = %q, %v", out, err)
	}
	if _, err := Decrypt(ciphertext, []byte("wrong-short-key")); err == nil {
		t.Fatal("Decrypt(legacy wrong key) error = nil")
	}
	if _, err := DecryptWithAAD(ciphertext, legacyKey, []byte("aad")); err == nil {
		t.Fatal("DecryptWithAAD(legacy wrong aad) error = nil")
	}
	// 非 32 字节密钥仍禁止用于新加密。
	if _, err := EncryptWithAAD([]byte("x"), legacyKey, nil); !errors.Is(err, errInvalidKey) {
		t.Fatalf("EncryptWithAAD(short key) error = %v, want errInvalidKey", err)
	}
	// 32 字节密钥使用直接路径，旧密文同样兼容。
	key32 := []byte("01234567890123456789012345678901")
	out, err = Decrypt(legacyEncrypt([]byte("direct"), key32), key32)
	if err != nil || string(out) != "direct" {
		t.Fatalf("Decrypt(legacy 32-byte) = %q, %v", out, err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestMD5Helpers(t *testing.T) {
	if got, want := MD5(nil), "d41d8cd98f00b204e9800998ecf8427e"; got != want {
		t.Fatalf("MD5(empty) = %q, want %q", got, want)
	}
	if got, want := MD5([]byte("abc")), "900150983cd24fb0d6963f7d28e17f72"; got != want {
		t.Fatalf("MD5(abc) = %q, want %q", got, want)
	}
	got, err := MD5Reader(strings.NewReader("abc"))
	if err != nil || got != "900150983cd24fb0d6963f7d28e17f72" {
		t.Fatalf("MD5Reader() = %q, %v", got, err)
	}
	if _, err := MD5Reader(nil); !errors.Is(err, ErrNilReader) {
		t.Fatalf("MD5Reader(nil) error = %v", err)
	}
	if _, err := MD5Reader(failingReader{}); err == nil {
		t.Fatal("MD5Reader(read error) error = nil")
	}
}

func encodePEM(blockType string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
}

func TestRSAKeyParsingAndEncryption(t *testing.T) {
	privateKeyPEM, publicKeyPEM, err := GenerateRSAKeyPair(0)
	if err != nil {
		t.Fatalf("GenerateRSAKeyPair(0) error = %v", err)
	}
	if len(privateKeyPEM) == 0 || len(publicKeyPEM) == 0 {
		t.Fatal("GenerateRSAKeyPair() returned empty PEM")
	}
	if _, _, err := GenerateRSAKeyPair(1024); !errors.Is(err, ErrInvalidRSAKeyBits) {
		t.Fatalf("GenerateRSAKeyPair(1024) error = %v", err)
	}
	if _, _, err := GenerateRSAKeyPair(-1); !errors.Is(err, ErrInvalidRSAKeyBits) {
		t.Fatalf("GenerateRSAKeyPair(-1) error = %v", err)
	}
	if _, _, err := GenerateRSAKeyPair(4097); !errors.Is(err, ErrInvalidRSAKeyBits) {
		t.Fatalf("GenerateRSAKeyPair(4097) error = %v", err)
	}

	encrypted, err := RSAEncrypt([]byte("hello rsa"), publicKeyPEM)
	if err != nil {
		t.Fatalf("RSAEncrypt() error = %v", err)
	}
	decrypted, err := RSADecrypt(encrypted, privateKeyPEM)
	if err != nil || string(decrypted) != "hello rsa" {
		t.Fatalf("RSADecrypt() = %q, %v", decrypted, err)
	}

	privateKey, err := RSAPrivateKeyFromPEM(privateKeyPEM)
	if err != nil {
		t.Fatalf("RSAPrivateKeyFromPEM() error = %v", err)
	}
	publicKey, err := RSAPublicKeyFromPEM(publicKeyPEM)
	if err != nil {
		t.Fatalf("RSAPublicKeyFromPEM() error = %v", err)
	}

	// PKCS#1 compatibility for both public and private keys.
	encryptedPKCS1, err := RSAEncrypt([]byte("pkcs1"),
		encodePEM("RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(publicKey)))
	if err != nil {
		t.Fatalf("RSAEncrypt(PKCS1 public) error = %v", err)
	}
	if out, err := RSADecrypt(encryptedPKCS1, encodePEM("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(privateKey))); err != nil || string(out) != "pkcs1" {
		t.Fatalf("RSADecrypt(PKCS1 private) = %q, %v", out, err)
	}

	// Encrypting too-long data exceeds the RSA-OAEP block limit.
	if _, err := RSAEncrypt(make([]byte, 256), publicKeyPEM); !errors.Is(err, ErrRSAPlaintextTooLarge) {
		t.Fatalf("RSAEncrypt(too long) error = %v, want ErrRSAPlaintextTooLarge", err)
	}
	if _, err := RSAEncrypt(make([]byte, publicKey.Size()-2*sha256.Size-1), publicKeyPEM); !errors.Is(err, ErrRSAPlaintextTooLarge) {
		t.Fatalf("RSAEncrypt(over key limit) error = %v, want ErrRSAPlaintextTooLarge", err)
	}
	if _, err := RSAEncrypt([]byte("x"), []byte("not-pem")); !errors.Is(err, ErrInvalidRSAPublicKey) {
		t.Fatalf("RSAEncrypt(invalid public) error = %v", err)
	}
	if _, err := RSADecrypt("not-base64***", privateKeyPEM); err == nil {
		t.Fatal("RSADecrypt(bad base64) error = nil")
	}
	if _, err := RSADecrypt("x", []byte("not-pem")); !errors.Is(err, ErrInvalidRSAPrivateKey) {
		t.Fatalf("RSADecrypt(invalid private) error = %v", err)
	}
	otherPrivatePEM, otherPublicPEM, err := GenerateRSAKeyPair(2048)
	if err != nil {
		t.Fatal(err)
	}
	otherEncrypted, err := RSAEncrypt([]byte("other"), otherPublicPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RSADecrypt(otherEncrypted, privateKeyPEM); err == nil {
		t.Fatal("RSADecrypt(wrong key) error = nil")
	}
	if out, err := RSADecrypt(encrypted, otherPrivatePEM); err == nil || out != nil {
		t.Fatalf("RSADecrypt(swapped key) = %q, %v", out, err)
	}
}

func TestRSAKeyParseErrors(t *testing.T) {
	if _, err := RSAPublicKeyFromPEM([]byte("not-pem")); !errors.Is(err, ErrInvalidRSAPublicKey) {
		t.Fatalf("RSAPublicKeyFromPEM(not pem) error = %v", err)
	}
	if _, err := RSAPublicKeyFromPEM(encodePEM("CERTIFICATE", []byte("x"))); !errors.Is(err, ErrInvalidRSAPublicKey) {
		t.Fatalf("RSAPublicKeyFromPEM(wrong type) error = %v", err)
	}
	if _, err := RSAPublicKeyFromPEM(encodePEM("PUBLIC KEY", []byte("bad"))); !errors.Is(err, ErrInvalidRSAPublicKey) {
		t.Fatalf("RSAPublicKeyFromPEM(bad pkix) error = %v", err)
	}
	if _, err := RSAPublicKeyFromPEM(encodePEM("RSA PUBLIC KEY", []byte("bad"))); !errors.Is(err, ErrInvalidRSAPublicKey) {
		t.Fatalf("RSAPublicKeyFromPEM(bad pkcs1) error = %v", err)
	}

	if _, err := RSAPrivateKeyFromPEM([]byte("not-pem")); !errors.Is(err, ErrInvalidRSAPrivateKey) {
		t.Fatalf("RSAPrivateKeyFromPEM(not pem) error = %v", err)
	}
	if _, err := RSAPrivateKeyFromPEM(encodePEM("CERTIFICATE", []byte("x"))); !errors.Is(err, ErrInvalidRSAPrivateKey) {
		t.Fatalf("RSAPrivateKeyFromPEM(wrong type) error = %v", err)
	}
	if _, err := RSAPrivateKeyFromPEM(encodePEM("PRIVATE KEY", []byte("bad"))); !errors.Is(err, ErrInvalidRSAPrivateKey) {
		t.Fatalf("RSAPrivateKeyFromPEM(bad pkcs8) error = %v", err)
	}
	if _, err := RSAPrivateKeyFromPEM(encodePEM("RSA PRIVATE KEY", []byte("bad"))); !errors.Is(err, ErrInvalidRSAPrivateKey) {
		t.Fatalf("RSAPrivateKeyFromPEM(bad pkcs1) error = %v", err)
	}

	// Non-RSA keys in PKIX/PKCS#8 form must be rejected.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPublicDER, err := x509.MarshalPKIXPublicKey(&ecKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RSAPublicKeyFromPEM(encodePEM("PUBLIC KEY", ecPublicDER)); !errors.Is(err, ErrInvalidRSAPublicKey) {
		t.Fatalf("RSAPublicKeyFromPEM(ecdsa) error = %v", err)
	}
	ecPrivateDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RSAPrivateKeyFromPEM(encodePEM("PRIVATE KEY", ecPrivateDER)); !errors.Is(err, ErrInvalidRSAPrivateKey) {
		t.Fatalf("RSAPrivateKeyFromPEM(ecdsa) error = %v", err)
	}

	// Keys below 2048 bits must be rejected.
	smallKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	smallPublicDER, err := x509.MarshalPKIXPublicKey(&smallKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RSAPublicKeyFromPEM(encodePEM("PUBLIC KEY", smallPublicDER)); !errors.Is(err, ErrRSAKeyTooSmall) {
		t.Fatalf("RSAPublicKeyFromPEM(small) error = %v", err)
	}
	smallPrivateDER, err := x509.MarshalPKCS8PrivateKey(smallKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RSAPrivateKeyFromPEM(encodePEM("PRIVATE KEY", smallPrivateDER)); !errors.Is(err, ErrRSAKeyTooSmall) {
		t.Fatalf("RSAPrivateKeyFromPEM(small) error = %v", err)
	}
}

func TestRSAGenerateError(t *testing.T) {
	origGenerate := generateRSAKey
	generateRSAKey = func(io.Reader, int) (*rsa.PrivateKey, error) {
		return nil, errors.New("generate failed")
	}
	defer func() { generateRSAKey = origGenerate }()

	if _, _, err := GenerateRSAKeyPair(2048); err == nil {
		t.Fatal("GenerateRSAKeyPair(generate error) error = nil")
	}
}

func TestDecryptVersionedRejectsLegacyDerivedKey(t *testing.T) {
	key := []byte("01234567890123456789012345678901")
	enc, err := EncryptWithAAD([]byte("secret"), key, []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecryptWithAAD(enc, []byte("legacy-short-key"), []byte("aad")); !errors.Is(err, errInvalidKey) {
		t.Fatalf("DecryptWithAAD(short key) error = %v, want errInvalidKey", err)
	}
	if _, err := DecryptWithAAD(enc, nil, []byte("aad")); !errors.Is(err, errEmptyKey) {
		t.Fatalf("DecryptWithAAD(empty key) error = %v, want errEmptyKey", err)
	}
	if out, err := DecryptWithAAD(enc, key, []byte("aad")); err != nil || string(out) != "secret" {
		t.Fatalf("DecryptWithAAD(valid) = %q, %v", out, err)
	}
}

func TestRSADecryptCiphertextBounds(t *testing.T) {
	privateKeyPEM, publicKeyPEM, err := GenerateRSAKeyPair(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RSADecrypt(strings.Repeat("A", base64.RawURLEncoding.EncodedLen(rsaMaxKeyBits/8)+1), privateKeyPEM); !errors.Is(err, ErrRSACiphertextTooLarge) {
		t.Fatalf("RSADecrypt(encoded too large) error = %v, want ErrRSACiphertextTooLarge", err)
	}
	oversizedRaw := base64.RawURLEncoding.EncodeToString(make([]byte, 300))
	if _, err := RSADecrypt(oversizedRaw, privateKeyPEM); !errors.Is(err, ErrRSACiphertextTooLarge) {
		t.Fatalf("RSADecrypt(decoded too large) error = %v, want ErrRSACiphertextTooLarge", err)
	}
	encrypted, err := RSAEncrypt([]byte("ok"), publicKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := RSADecrypt(encrypted, privateKeyPEM); err != nil || string(out) != "ok" {
		t.Fatalf("RSADecrypt(valid) = %q, %v", out, err)
	}
	orig := randomReader
	randomReader = failingRandom{}
	defer func() { randomReader = orig }()
	if _, err := RSAEncrypt([]byte("ok"), publicKeyPEM); err == nil {
		t.Fatal("RSAEncrypt(random error) error = nil")
	}
}
