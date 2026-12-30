// Package redirect 提供统一的 HTTP 重定向错误封装。业务在 handler/service 中
// 返回本包构造的错误，由统一响应层输出 Location 与 3xx 状态码，不包装业务
// 响应信封，也不进入 i18n 错误翻译。适用于接口版本迁移等需要代码控制跳转的
// 场景。
//
// 本包仅用于 HTTP 传输：gRPC/共享 RPC 上下文中的重定向错误会被 errs.Server
// 与 i18n.TranslateError 转换为稳定的 REDIRECT_UNSUPPORTED 错误。
//
// 安全约束：不得把未校验的用户可控输入直接拼入 location。location 仅允许
// 站内相对路径或 http/https 绝对 URL（外链须由调用方做白名单校验），空值、
// 控制字符与其它 scheme 会被拒绝。
package redirect

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

var (
	// ErrEmptyLocation 表示重定向目标为空。
	ErrEmptyLocation = errors.New("redirect: location is required")
	// ErrInvalidStatus 表示状态码不是受支持的重定向状态码。
	ErrInvalidStatus = errors.New("redirect: status code must be 301, 302, 303, 307 or 308")
	// ErrInvalidLocation 表示重定向目标包含控制字符、非法 URL 或不被允许的 scheme。
	ErrInvalidLocation = errors.New("redirect: location is invalid")
)

// Error 描述一次 HTTP 重定向。它同时实现 error 与 Kratos HTTP 的
// Redirector 接口（Redirect() (string, int)），因此可直接作为 handler 返回值
// 由统一错误编码器处理。
type Error struct {
	location string
	status   int
}

// New 使用显式状态码构造重定向错误；状态码必须为 301、302、303、307 或 308，
// location 不能为空或纯空白，必须通过 ValidateLocation 校验。
func New(location string, statusCode int) (*Error, error) {
	location = strings.TrimSpace(location)
	if err := ValidateLocation(location); err != nil {
		return nil, err
	}
	if !ValidStatus(statusCode) {
		return nil, ErrInvalidStatus
	}
	return &Error{location: location, status: statusCode}, nil
}

// ValidateLocation 校验重定向目标：去除首尾空白后不得为空，不得包含控制
// 字符，必须是可解析的站内相对路径或 http/https 绝对 URL；scheme-relative
// 外链（//host/...）与其它 scheme 被拒绝。外链目标的安全白名单仍由调用方负责。
func ValidateLocation(location string) error {
	trimmed := strings.TrimSpace(location)
	if trimmed == "" {
		return ErrEmptyLocation
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidLocation
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ErrInvalidLocation
	}
	if parsed.Scheme != "" && !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return ErrInvalidLocation
	}
	if parsed.Scheme == "" && strings.HasPrefix(trimmed, "//") {
		return ErrInvalidLocation
	}
	return nil
}

// ValidStatus 报告状态码是否为支持的重定向状态码。
func ValidStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// MovedPermanently 返回 301 永久重定向；客户端可能将非 GET 请求改写为 GET。
func MovedPermanently(location string) *Error {
	return newError(location, http.StatusMovedPermanently)
}

// Found 返回 302 临时重定向；客户端可能将非 GET 请求改写为 GET。
func Found(location string) *Error {
	return newError(location, http.StatusFound)
}

// SeeOther 返回 303 查看其他地址；客户端通常以 GET 访问目标地址。
func SeeOther(location string) *Error {
	return newError(location, http.StatusSeeOther)
}

// TemporaryRedirect 返回 307 临时重定向，保留请求方法与请求体。
func TemporaryRedirect(location string) *Error {
	return newError(location, http.StatusTemporaryRedirect)
}

// PermanentRedirect 返回 308 永久重定向，保留请求方法与请求体。
func PermanentRedirect(location string) *Error {
	return newError(location, http.StatusPermanentRedirect)
}

func newError(location string, statusCode int) *Error {
	return &Error{location: strings.TrimSpace(location), status: statusCode}
}

// Valid 报告错误是否携带合法且安全的 Location 与状态码。便捷构造器保持签名
// 兼容，不返回 error；消费侧（errs.IsRedirect、response 编码器）会调用 Valid
// 拒绝无效值，不会把空地址、控制字符或非法状态码交给 http.Redirect。
func (e *Error) Valid() error {
	if e == nil {
		return ErrEmptyLocation
	}
	if err := ValidateLocation(e.location); err != nil {
		return err
	}
	if !ValidStatus(e.status) {
		return ErrInvalidStatus
	}
	return nil
}

// Error 实现 error 接口。
func (e *Error) Error() string {
	if e == nil {
		return "redirect"
	}
	return fmt.Sprintf("redirect %d to %s", e.status, e.location)
}

// Redirect 实现 transport/http.Redirector 接口。
func (e *Error) Redirect() (string, int) {
	if e == nil {
		return "", 0
	}
	return e.location, e.status
}

// Location 返回重定向目标地址。
func (e *Error) Location() string {
	if e == nil {
		return ""
	}
	return e.location
}

// StatusCode 返回重定向状态码。
func (e *Error) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.status
}
