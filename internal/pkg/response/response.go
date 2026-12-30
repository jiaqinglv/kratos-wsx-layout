// Package response 提供统一的 HTTP 响应封装。成功响应格式为
// {code:200, status:true, meta:{}, data:{}}；错误响应将错误信息放在 data，
// meta 仅保留请求级元数据。同时提供配套的 Kratos HTTP 客户端解码器，
// 供生成的 HTTP 客户端在统一响应模式下使用。
package response

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/redirect"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	httptransport "github.com/go-kratos/kratos/v3/transport/http"

	"google.golang.org/genproto/googleapis/api/httpbody"
)

// Body 是统一响应体。
type Body struct {
	// Code 为业务/HTTP 状态码；成功时为 200。
	Code int `json:"code"`
	// Status 表示请求是否成功。
	Status bool `json:"status"`
	// Meta 携带请求级元数据；成功/错误响应均可能包含 request_id/trace_id。
	Meta map[string]any `json:"meta"`
	// Data 为业务数据；失败时为 ErrorData 错误对象。
	Data any `json:"data"`
}

// ErrorData 是错误响应的 data 结构。
type ErrorData struct {
	// Reason 是稳定的机器可读错误原因。
	Reason string `json:"reason"`
	// Message 是可读错误消息，可由 i18n 中间件按请求语言本地化。
	Message string `json:"message"`
	// Metadata 是可选的结构化错误元数据（如 field、rule、retry_after）。
	Metadata map[string]string `json:"metadata,omitempty"`
}

// New 构建成功响应体。
func New(data any) *Body {
	return &Body{Code: http.StatusOK, Status: true, Meta: map[string]any{}, Data: data}
}

// EncodeResponse 将成功响应包装为统一结构。
func EncodeResponse(w http.ResponseWriter, r *http.Request, v any) error {
	if isHTTPBody(v) {
		return httptransport.DefaultResponseEncoder(w, r, v)
	}
	if rd, ok := v.(httptransport.Redirector); ok {
		if location, code, valid := validRedirect(rd); valid {
			http.Redirect(w, r, location, code)
			return nil
		}
		EncodeError(w, r, invalidRedirectError())
		return nil
	}
	body := New(v)
	body.Meta = responseMeta(r)
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, err = w.Write(data)
	return err
}

// EncodeError 将错误响应包装为统一结构：meta 只保留请求级元数据
// （request_id/trace_id），reason/message/metadata 放入 data。code <= 0
// 时归一为 500。
func EncodeError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	var rd httptransport.Redirector
	if errors.As(err, &rd) {
		if location, code, valid := validRedirect(rd); valid {
			http.Redirect(w, r, location, code)
			return
		}
		err = invalidRedirectError()
	}
	se := kerrors.FromError(err)
	code := int(se.Code)
	if code <= 0 {
		code = http.StatusInternalServerError
	}
	payload := ErrorData{
		Reason:  se.Reason,
		Message: se.Message,
	}
	if len(se.Metadata) > 0 {
		metadata := make(map[string]string, len(se.Metadata))
		for key, value := range se.Metadata {
			switch key {
			case "reason", "message", "request_id", "trace_id":
				// 错误身份与请求级 ID 分别位于 data/meta 的固定字段。
				continue
			}
			metadata[key] = value
		}
		if len(metadata) > 0 {
			payload.Metadata = metadata
		}
	}
	body := &Body{
		Code:   code,
		Status: false,
		Meta:   responseMeta(r),
		Data:   payload,
	}
	data, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

// DecodeResponse 是统一响应模式下的 Kratos HTTP 客户端响应解码器。
// 对 text/event-stream、multipart 或其它明显非 JSON 的流式响应跳过读取，
// 保留响应体供流式客户端或后续处理使用。
func DecodeResponse(ctx context.Context, res *http.Response, out any) error {
	if res == nil {
		return errors.New("response: empty body")
	}
	if isSuccessStatus(res.StatusCode) && isNoContentStatus(res.StatusCode) {
		closeBody(res.Body)
		return nil
	}
	if isSuccessStatus(res.StatusCode) && (res.Body == nil || res.Body == http.NoBody) {
		return nil
	}
	if isHTTPBody(out) {
		return httptransport.DefaultResponseDecoder(ctx, res, out)
	}
	if skipsEnvelope(res) {
		if isSuccessStatus(res.StatusCode) {
			return nil
		}
		closeBody(res.Body)
		return kerrors.Newf(normalizeErrorCode(res.StatusCode), kerrors.UnknownReason, "")
	}
	env, err := readEnvelope(res)
	if err != nil {
		if errors.Is(err, errEmptyBody) {
			if isSuccessStatus(res.StatusCode) {
				return nil
			}
			return kerrors.Newf(normalizeErrorCode(res.StatusCode), kerrors.UnknownReason, "")
		}
		return err
	}
	if !isSuccessStatus(res.StatusCode) || !*env.Status || *env.Code != res.StatusCode {
		return envelopeError(res, env)
	}
	if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

// DecodeError 是统一响应模式下的 Kratos HTTP 客户端错误解码器。
func DecodeError(_ context.Context, res *http.Response) error {
	if res == nil {
		return errors.New("response: empty response")
	}
	if isSuccessStatus(res.StatusCode) {
		return decodeSuccessError(res)
	}
	if skipsEnvelope(res) {
		closeBody(res.Body)
		return kerrors.Newf(normalizeErrorCode(res.StatusCode), kerrors.UnknownReason, "")
	}
	env, err := readEnvelope(res)
	if err != nil {
		return kerrors.Newf(res.StatusCode, kerrors.UnknownReason, "").WithCause(err)
	}
	return envelopeError(res, env)
}

func decodeSuccessError(res *http.Response) error {
	if res.Body == nil || res.Body == http.NoBody {
		return nil
	}
	if isNoContentStatus(res.StatusCode) {
		closeBody(res.Body)
		return nil
	}
	mediaType := responseMediaType(res)
	if isStreamingContentType(mediaType) || isNonJSONContentType(mediaType) {
		// 流式/二进制等非 JSON 响应不读取响应体，避免阻塞或截断。
		return nil
	}
	if res.ContentLength > MaxResponseBodySize {
		_ = res.Body.Close()
		return newBodyTooLargeError(res.StatusCode)
	}
	// Kratos 客户端会先调用 errorDecoder 再调用 responseDecoder，因此成功
	// 分支必须保留并恢复可读的响应体。
	data, err := io.ReadAll(io.LimitReader(res.Body, MaxResponseBodySize+1))
	_ = res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(data))
	if err != nil {
		return kerrors.Newf(res.StatusCode, kerrors.UnknownReason, "").WithCause(err)
	}
	if len(data) > MaxResponseBodySize {
		return newBodyTooLargeError(res.StatusCode)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	env, err := parseEnvelope(data)
	if err != nil {
		// 非统一响应（例如流式响应）不视为错误。
		return nil
	}
	if *env.Status && *env.Code == res.StatusCode {
		return nil
	}
	return envelopeError(res, env)
}

func newBodyTooLargeError(statusCode int) error {
	return kerrors.Newf(statusCode, kerrors.UnknownReason, "").WithCause(errors.New("response: body too large"))
}

func validRedirect(rd httptransport.Redirector) (string, int, bool) {
	if rd == nil || isNilRedirector(rd) {
		return "", 0, false
	}
	location, code := rd.Redirect()
	if !redirect.ValidStatus(code) || redirect.ValidateLocation(location) != nil {
		return "", 0, false
	}
	return location, code, true
}

func isNilRedirector(rd httptransport.Redirector) bool {
	value := reflect.ValueOf(rd)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func invalidRedirectError() error {
	return kerrors.New(http.StatusInternalServerError, kerrors.UnknownReason, http.StatusText(http.StatusInternalServerError))
}

func normalizeErrorCode(code int) int {
	if code <= 0 {
		return http.StatusInternalServerError
	}
	return code
}

func responseMediaType(res *http.Response) string {
	if res == nil {
		return ""
	}
	ct := strings.TrimSpace(res.Header.Get("Content-Type"))
	if ct == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(ct); err == nil {
		return strings.ToLower(mediaType)
	}
	return strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
}

func isStreamingContentType(mediaType string) bool {
	switch mediaType {
	case "text/event-stream",
		"application/x-ndjson",
		"application/ndjson",
		"application/stream+json",
		"application/grpc":
		return true
	}
	return strings.HasPrefix(mediaType, "multipart/") ||
		strings.HasPrefix(mediaType, "application/grpc+")
}

func isNonJSONContentType(mediaType string) bool {
	if mediaType == "" {
		return false
	}
	return !strings.Contains(mediaType, "json")
}

func skipsEnvelope(res *http.Response) bool {
	mediaType := responseMediaType(res)
	return isStreamingContentType(mediaType) || isNonJSONContentType(mediaType)
}

func isSuccessStatus(code int) bool {
	return code >= http.StatusOK && code <= 299
}

func isNoContentStatus(code int) bool {
	return code == http.StatusNoContent || code == http.StatusResetContent
}

func closeBody(body io.ReadCloser) {
	if body != nil && body != http.NoBody {
		_ = body.Close()
	}
}

func envelopeError(res *http.Response, env *envelope) error {
	code := http.StatusInternalServerError
	if res.StatusCode > 0 {
		code = res.StatusCode
	}
	if env.Code != nil && *env.Code > 0 && isSuccessStatus(code) {
		code = *env.Code
	}
	reason, message, metadata := errorPayload(env)
	if reason == "" {
		reason = kerrors.UnknownReason
	}
	statusErr := kerrors.New(code, reason, message)
	if len(metadata) > 0 {
		statusErr = statusErr.WithMetadata(metadata)
	}
	return statusErr
}

// errorPayload 优先读取 data 中的错误对象；为兼容旧服务端，data 为空时
// 回退到 meta.reason/meta.message 及 meta 中的字符串 metadata。
func errorPayload(env *envelope) (reason, message string, metadata map[string]string) {
	if env == nil {
		return "", "", nil
	}
	if len(env.Data) > 0 && string(env.Data) != "null" {
		var payload ErrorData
		if err := json.Unmarshal(env.Data, &payload); err == nil && payload.Reason != "" {
			return payload.Reason, payload.Message, payload.Metadata
		}
	}
	if env.Meta == nil {
		return "", "", nil
	}
	reason, _ = env.Meta["reason"].(string)
	message, _ = env.Meta["message"].(string)
	return reason, message, envelopeMetadata(env.Meta)
}

func responseMeta(r *http.Request) map[string]any {
	meta := map[string]any{}
	if r == nil {
		return meta
	}
	if id := consts.RequestIDFromContext(r.Context()); id != "" {
		meta["request_id"] = id
	}
	if id := consts.TraceIDFromContext(r.Context()); id != "" {
		meta["trace_id"] = id
	}
	return meta
}

type envelope struct {
	Code   *int            `json:"code"`
	Status *bool           `json:"status"`
	Meta   map[string]any  `json:"meta"`
	Data   json.RawMessage `json:"data"`
}

// MaxResponseBodySize 是统一响应 envelope 读取的最大字节数（4 MiB）。
const MaxResponseBodySize = 4 << 20

var errEmptyBody = errors.New("response: empty body")

func readEnvelope(res *http.Response) (*envelope, error) {
	if res == nil || res.Body == nil {
		return nil, errEmptyBody
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, MaxResponseBodySize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxResponseBodySize {
		return nil, errors.New("response: body too large")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errEmptyBody
	}
	return parseEnvelope(data)
}

func parseEnvelope(data []byte) (*envelope, error) {
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, err
	}
	if env.Code == nil || env.Status == nil || *env.Code <= 0 {
		return nil, errors.New("response: invalid envelope")
	}
	return &env, nil
}

func envelopeMetadata(meta map[string]any) map[string]string {
	md := make(map[string]string, len(meta))
	for key, value := range meta {
		switch key {
		case "reason", "message", "request_id", "trace_id":
			continue
		}
		if str, ok := value.(string); ok {
			md[key] = str
		}
	}
	return md
}

func isHTTPBody(v any) bool {
	switch v.(type) {
	case *httpbody.HttpBody, **httpbody.HttpBody:
		return true
	default:
		return false
	}
}
