// Package idgen 封装应用的标识符生成器：时间有序的 UUIDv7 和分布式雪花 ID。
package idgen

import (
	"fmt"

	"github.com/google/uuid"
)

var newUUIDv7 = uuid.NewV7

// NewUUIDWithError 返回新的时间有序 UUIDv7，可处理熵源错误。
func NewUUIDWithError() (uuid.UUID, error) {
	id, err := newUUIDv7()
	if err != nil {
		return uuid.Nil, fmt.Errorf("idgen: generate uuidv7: %w", err)
	}
	return id, nil
}

// NewUUID 返回新的时间有序 UUIDv7；熵源失败时返回 Nil 而不 panic。
func NewUUID() uuid.UUID {
	id, err := NewUUIDWithError()
	if err != nil {
		return uuid.Nil
	}
	return id
}

// NewUUIDStringWithError 返回字符串格式的新 UUIDv7，可处理熵源错误。
func NewUUIDStringWithError() (string, error) {
	id, err := NewUUIDWithError()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

// NewUUIDString 返回字符串格式的新 UUIDv7；熵源失败时返回空串，避免返回
// 看似合法的全零 UUID 被当作有效标识继续使用。需要处理错误时使用
// NewUUIDStringWithError。
func NewUUIDString() string {
	id, err := NewUUIDWithError()
	if err != nil {
		return ""
	}
	return id.String()
}
