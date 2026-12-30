// Package random 提供基于 crypto/rand 的安全随机字符串、数字与字节生成。
//
// 所有生成长度按 rune 计算（字符串）或字节计算（Bytes），长度必须为正数且
// 不超过 MaxLength，避免意外分配超大内存。生成失败时返回错误，绝不静默
// 回退到非安全随机源。
package random

import (
	cryptorand "crypto/rand"
	"errors"
	"io"
	"math/big"
	"strings"
)

const (
	// CharsetAlphanumeric 是默认的字母+数字字符集（区分大小写）。
	CharsetAlphanumeric = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	// CharsetLetters 是区分大小写的字母字符集。
	CharsetLetters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	// CharsetDigits 是数字字符集，可能生成前导 0。
	CharsetDigits = "0123456789"
	// MaxLength 是单次生成允许的最大长度，防止调用方传入无界用户输入导致内存耗尽。
	MaxLength = 1 << 20
)

var (
	// ErrInvalidLength 表示请求长度不大于 0。
	ErrInvalidLength = errors.New("random: length must be positive")
	// ErrLengthTooLarge 表示请求长度超过 MaxLength。
	ErrLengthTooLarge = errors.New("random: length exceeds maximum")
	// ErrEmptyCharset 表示自定义字符集为空。
	ErrEmptyCharset = errors.New("random: charset is empty")
	// ErrInvalidRange 表示整数范围非法（min > max 或 n <= 0）。
	ErrInvalidRange = errors.New("random: invalid integer range")
)

// reader 用于测试注入随机源失败；生产使用 crypto/rand.Reader。
var reader io.Reader = cryptorand.Reader

// String 使用默认字母数字字符集生成指定长度的随机字符串。
func String(length int) (string, error) {
	return StringWithCharset(length, CharsetAlphanumeric)
}

// StringWithCharset 使用 charset 生成指定 rune 长度的随机字符串。
// charset 为空返回 ErrEmptyCharset；长度校验见 validateLength。
func StringWithCharset(length int, charset string) (string, error) {
	if err := validateLength(length); err != nil {
		return "", err
	}
	if charset == "" {
		return "", ErrEmptyCharset
	}
	runes := []rune(charset)
	limit := big.NewInt(int64(len(runes)))
	var builder strings.Builder
	builder.Grow(length)
	for range length {
		index, err := cryptorand.Int(reader, limit)
		if err != nil {
			return "", err
		}
		builder.WriteRune(runes[index.Int64()])
	}
	return builder.String(), nil
}

// Digits 使用数字字符集生成指定长度随机数字字符串，可能包含前导 0。
func Digits(length int) (string, error) {
	return StringWithCharset(length, CharsetDigits)
}

// Bytes 生成指定长度的安全随机字节。
func Bytes(length int) ([]byte, error) {
	if err := validateLength(length); err != nil {
		return nil, err
	}
	buffer := make([]byte, length)
	if _, err := io.ReadFull(reader, buffer); err != nil {
		return nil, err
	}
	return buffer, nil
}

// IntN 返回 [0, n) 范围内的安全随机整数；n <= 0 返回 ErrInvalidRange。
func IntN(n int64) (int64, error) {
	if n <= 0 {
		return 0, ErrInvalidRange
	}
	value, err := cryptorand.Int(reader, big.NewInt(n))
	if err != nil {
		return 0, err
	}
	return value.Int64(), nil
}

// IntRange 返回 [min, max] 范围（含端点）内的安全随机整数。
// min > max 返回 ErrInvalidRange；支持完整 int64 范围。
func IntRange(min, max int64) (int64, error) {
	if min > max {
		return 0, ErrInvalidRange
	}
	span := new(big.Int).Sub(big.NewInt(max), big.NewInt(min))
	span.Add(span, big.NewInt(1))
	value, err := cryptorand.Int(reader, span)
	if err != nil {
		return 0, err
	}
	value.Add(value, big.NewInt(min))
	return value.Int64(), nil
}

func validateLength(length int) error {
	if length <= 0 {
		return ErrInvalidLength
	}
	if length > MaxLength {
		return ErrLengthTooLarge
	}
	return nil
}
