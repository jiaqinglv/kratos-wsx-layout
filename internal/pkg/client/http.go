package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	nethttp "net/http"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/breaker"
	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/response"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/metadata"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const defaultMaxRetryBodyBytes = 1 << 20

// HTTPClient 是带重试、熔断、追踪与错误映射的 HTTP 客户端。
type HTTPClient struct {
	opts      Options
	transport nethttp.RoundTripper
	breakers  *breaker.Group
}

// NewHTTP 创建 HTTP 客户端。
func NewHTTP(opts Options) *HTTPClient {
	base := opts.BaseTransport
	if base == nil {
		base = nethttp.DefaultTransport
	}
	transport := otelhttp.NewTransport(base, otelhttp.WithTracerProvider(opts.tracer()))
	return &HTTPClient{
		opts:      opts,
		transport: transport,
		breakers:  breaker.NewGroup(opts.breakerOptions("http-client")),
	}
}

// Do 发送请求，自动处理超时、幂等重试、熔断与错误映射。
func (c *HTTPClient) Do(ctx context.Context, req *nethttp.Request) (*nethttp.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := withClientTimeout(ctx, c.opts.Timeout)
	defer cancel()
	req = req.Clone(ctx)
	if c.opts.UserAgent != "" && req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.opts.UserAgent)
	}
	propagateHTTPMetadata(ctx, req.Header)

	allowRetry := c.opts.MaxRetries > 0 && shouldRetryHTTP(c.opts, req)
	var (
		bodyBytes    []byte
		hasBodyBytes bool
	)
	if allowRetry && req.Body != nil && req.Body != nethttp.NoBody {
		limit := c.maxRetryBodyBytes()
		if req.ContentLength > limit {
			// 已知长度超过上限：保留原请求体，不缓冲并禁用本次重试。
			allowRetry = false
		} else {
			data, readErr := io.ReadAll(io.LimitReader(req.Body, limit+1))
			if readErr != nil {
				_ = req.Body.Close()
				return nil, errs.BadRequest("HTTP_REQUEST_BODY", "failed to read request body").WithCause(readErr)
			}
			if int64(len(data)) > limit {
				// 未知长度且实际内容超过上限：把已读前缀与剩余 body 重新组合，
				// 保留原 Close，确保完整发送一次且不泄漏 body。
				original := req.Body
				req.Body = &combinedReadCloser{
					Reader: io.MultiReader(bytes.NewReader(data), original),
					Closer: original,
				}
				allowRetry = false
			} else {
				_ = req.Body.Close()
				bodyBytes = data
				hasBodyBytes = true
				setRequestBody(req, bodyBytes)
			}
		}
	}

	maxAttempts := c.opts.MaxRetries + 1
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		attemptReq := req.Clone(ctx)
		if allowRetry && hasBodyBytes {
			setRequestBody(attemptReq, bodyBytes)
		}
		resp, err := c.execute(ctx, attemptReq)
		if err != nil {
			lastErr = err
			if attempt+1 < maxAttempts && allowRetry && retryableError(err) {
				if !sleepBackoff(ctx, c.opts.RetryBackoff, attempt) {
					return nil, mapClientTimeoutError(ctx, ctx.Err())
				}
				continue
			}
			return nil, err
		}
		if resp.StatusCode >= nethttp.StatusBadRequest {
			status := resp.StatusCode
			if c.opts.ResponseEnvelope {
				lastErr = decodeEnvelopeError(ctx, resp)
			} else {
				drainAndClose(resp.Body)
				lastErr = mapHTTPStatus(status)
			}
			if attempt+1 < maxAttempts && allowRetry && retryableStatus(status) {
				if !sleepBackoff(ctx, c.opts.RetryBackoff, attempt) {
					return nil, mapClientTimeoutError(ctx, ctx.Err())
				}
				continue
			}
			return nil, lastErr
		}
		return resp, nil
	}
	return nil, mapClientTimeoutError(ctx, context.DeadlineExceeded)
}

// DoJSON 发送 JSON 请求并将响应解码到 out。
func (c *HTTPClient) DoJSON(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return errs.BadRequest("HTTP_ENCODE_REQUEST", "failed to encode request body").WithCause(err)
		}
		body = bytes.NewReader(data)
	}
	req, err := nethttp.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return errs.BadRequest("HTTP_BUILD_REQUEST", "failed to build request").WithCause(err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if c.opts.ResponseEnvelope {
		return decodeEnvelopeResponse(ctx, resp, out)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return errs.InternalServer("HTTP_DECODE_RESPONSE", "failed to decode response").WithCause(err)
	}
	return nil
}

// decodeEnvelopeResponse 复用 response.DecodeResponse 的 envelope 校验逻辑，
// 并将 Kratos 状态错误统一映射为 *errs.Error。
func decodeEnvelopeResponse(ctx context.Context, resp *nethttp.Response, out any) error {
	if err := response.DecodeResponse(ctx, resp, out); err != nil {
		return normalizeEnvelopeError(err)
	}
	return nil
}

func normalizeEnvelopeError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *errs.Error
	if errors.As(err, &appErr) {
		return appErr
	}
	var kratosErr *kerrors.Error
	if errors.As(err, &kratosErr) {
		mapped := errs.New(int(kratosErr.Code), kratosErr.Reason, kratosErr.Message)
		if len(kratosErr.Metadata) > 0 {
			mapped = mapped.WithMetadata(kratosErr.Metadata)
		}
		return mapped
	}
	return errs.InternalServer("HTTP_DECODE_RESPONSE", "failed to decode response").WithCause(err)
}

// inspectEnvelopeResponse 在 HTTP 2xx 响应中识别统一响应 envelope 业务错误，
// 使重试与熔断按业务错误码生效，同时保留响应体供 DoJSON 后续解码。
func inspectEnvelopeResponse(ctx context.Context, resp *nethttp.Response) error {
	if envelopeResponseSkipped(resp) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, response.MaxResponseBodySize+1))
	_ = resp.Body.Close()
	if err != nil {
		return errs.InternalServer("HTTP_DECODE_RESPONSE", "failed to decode response").WithCause(err)
	}
	if len(data) > response.MaxResponseBodySize {
		return errs.InternalServer("HTTP_DECODE_RESPONSE", "failed to decode response").WithCause(errors.New("response: body too large"))
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	decoded := response.DecodeError(ctx, resp)
	if decoded == nil {
		return nil
	}
	_ = resp.Body.Close()
	return normalizeEnvelopeError(decoded)
}

// envelopeResponseSkipped 与 response.DecodeResponse 一致：流式或明显非 JSON
// 响应不按 envelope 解析，避免阻塞或误判。
func envelopeResponseSkipped(resp *nethttp.Response) bool {
	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	} else {
		mediaType = strings.ToLower(mediaType)
	}
	switch mediaType {
	case "text/event-stream",
		"application/x-ndjson",
		"application/ndjson",
		"application/stream+json",
		"application/grpc":
		return true
	}
	if strings.HasPrefix(mediaType, "multipart/") || strings.HasPrefix(mediaType, "application/grpc+") {
		return true
	}
	return !strings.Contains(mediaType, "json")
}

func decodeEnvelopeError(ctx context.Context, resp *nethttp.Response) error {
	decoded := response.DecodeError(ctx, resp)
	if decoded == nil {
		return mapHTTPStatus(resp.StatusCode)
	}
	se := kerrors.FromError(decoded)
	mapped := errs.New(int(se.Code), se.Reason, se.Message)
	if len(se.Metadata) > 0 {
		mapped = mapped.WithMetadata(se.Metadata)
	}
	return mapped
}

func (c *HTTPClient) execute(ctx context.Context, req *nethttp.Request) (*nethttp.Response, error) {
	logger := c.opts.logger()
	call := func(ctx context.Context) (any, error) {
		start := time.Now()
		resp, err := c.transport.RoundTrip(req.WithContext(ctx))
		latency := time.Since(start)
		if err != nil {
			rawErr := err
			err = mapClientTimeoutError(ctx, err)
			logger.LogAttrs(ctx, slog.LevelError, "http client request",
				slog.String("method", req.Method),
				slog.String("url", req.URL.Path),
				slog.Any("error", rawErr),
				slog.Float64("latency", latency.Seconds()),
			)
			return nil, err
		}
		level := slog.LevelInfo
		if resp.StatusCode >= nethttp.StatusInternalServerError {
			level = slog.LevelWarn
		}
		logger.LogAttrs(ctx, level, "http client request",
			slog.String("method", req.Method),
			slog.String("url", req.URL.Path),
			slog.Int("status", resp.StatusCode),
			slog.Float64("latency", latency.Seconds()),
		)
		if resp.StatusCode == nethttp.StatusTooManyRequests || resp.StatusCode >= nethttp.StatusInternalServerError {
			status := resp.StatusCode
			if c.opts.ResponseEnvelope {
				return nil, decodeEnvelopeError(ctx, resp)
			}
			drainAndClose(resp.Body)
			return nil, mapHTTPStatus(status)
		}
		if resp.StatusCode >= nethttp.StatusOK && resp.StatusCode <= 299 && c.opts.ResponseEnvelope {
			if err := inspectEnvelopeResponse(ctx, resp); err != nil {
				return nil, err
			}
		}
		return resp, nil
	}
	var (
		reply any
		err   error
	)
	if c.opts.BreakerEnabled {
		reply, err = breaker.Execute(ctx, c.breakers.Get(httpBreakerKey(req)), call)
	} else {
		reply, err = call(ctx)
	}
	if err != nil {
		return nil, err
	}
	return reply.(*nethttp.Response), nil
}

func (c *HTTPClient) maxRetryBodyBytes() int64 {
	if c.opts.MaxRetryBodyBytes > 0 {
		return c.opts.MaxRetryBodyBytes
	}
	return defaultMaxRetryBodyBytes
}

// combinedReadCloser 顺序读取前缀与剩余请求体，并保留原始 Close。
type combinedReadCloser struct {
	io.Reader
	io.Closer
}

func httpBreakerKey(req *nethttp.Request) string {
	return req.Method + " " + req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
}

func idempotentRequest(req *nethttp.Request) bool {
	switch req.Method {
	case nethttp.MethodGet, nethttp.MethodHead, nethttp.MethodOptions, nethttp.MethodTrace, nethttp.MethodPut, nethttp.MethodDelete:
		return true
	}
	return req.Header.Get("Idempotency-Key") != ""
}

func shouldRetryHTTP(opts Options, req *nethttp.Request) bool {
	operation := ""
	if req.URL != nil {
		operation = req.URL.Path
	}
	return shouldRetryOperation(opts, operation, req.Method, idempotentRequest(req))
}

func setRequestBody(req *nethttp.Request, data []byte) {
	req.Body = io.NopCloser(bytes.NewReader(data))
	req.ContentLength = int64(len(data))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}

func propagateHTTPMetadata(ctx context.Context, header nethttp.Header) {
	if md, ok := metadata.FromClientContext(ctx); ok {
		for key, values := range md {
			for _, value := range values {
				header.Add(key, value)
			}
		}
	}
	if md, ok := metadata.FromServerContext(ctx); ok {
		for key, values := range md {
			if strings.HasPrefix(strings.ToLower(key), "x-md-global-") {
				for _, value := range values {
					header.Add(key, value)
				}
			}
		}
	}
}
