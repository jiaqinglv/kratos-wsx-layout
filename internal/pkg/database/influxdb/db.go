// Package influxdb 封装 InfluxDB 2.x 客户端连接、查询与写入等常用能力。
package influxdb

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	"kratos-wsx-layout/internal/pkg/database/dbutil"
	"kratos-wsx-layout/internal/pkg/database/sqlcontract"
	influxdb2 "github.com/influxdata/influxdb-client-go/v2"
	"github.com/influxdata/influxdb-client-go/v2/api"
	apihttp "github.com/influxdata/influxdb-client-go/v2/api/http"
	"github.com/influxdata/influxdb-client-go/v2/api/write"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	defaultApplicationName       = "kratos-wsx-layout/internal/pkg/database/influxdb"
	defaultTimeout               = 20 * time.Second
	defaultDialTimeout           = 5 * time.Second
	defaultIdleConnTimeout       = 90 * time.Second
	defaultMaxIdleConns          = 100
	defaultMaxIdleConnsPerHost   = 100
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultExpectContinueTimeout = 1 * time.Second
)

var (
	// ErrNilConfig 配置为空，重导出 internal/dberr 公共错误。
	ErrNilConfig = dberr.ErrNilConfig
	// ErrNilDB InfluxDB 客户端为空，重导出 internal/dberr 公共错误。
	ErrNilDB = dberr.ErrNilDB
	// ErrNilContext 上下文为空，重导出 internal/dberr 公共错误。
	ErrNilContext = dberr.ErrNilContext
	// ErrEmptyURL InfluxDB 服务地址为空。
	ErrEmptyURL = errors.New("dbpls: influxdb url is empty")
	// ErrInvalidURL InfluxDB 服务地址非法。
	ErrInvalidURL = errors.New("dbpls: influxdb url is invalid")
	// ErrEmptyToken InfluxDB 访问令牌为空。
	ErrEmptyToken = errors.New("dbpls: influxdb token is empty")
	// ErrEmptyOrg InfluxDB 组织为空。
	ErrEmptyOrg = errors.New("dbpls: influxdb org is empty")
	// ErrEmptyBucket InfluxDB bucket 为空。
	ErrEmptyBucket = errors.New("dbpls: influxdb bucket is empty")
	// ErrInvalidTimeout 超时配置为负数或非法，重导出 internal/dberr 公共错误。
	ErrInvalidTimeout = dberr.ErrInvalidTimeout
	// ErrInvalidPoolConfig 连接池配置非法，重导出 internal/dberr 公共错误。
	ErrInvalidPoolConfig = dberr.ErrInvalidPoolConfig
	// ErrEmptySQL 查询语句为空，重导出 internal/dberr 公共错误。
	ErrEmptySQL = dberr.ErrEmptySQL
	// ErrNilDestination 查询结果接收对象为空或不是非 nil 指针，重导出 internal/dberr 公共错误。
	ErrNilDestination = dberr.ErrNilDestination
	// ErrInvalidQueryParams 查询参数非法。
	ErrInvalidQueryParams = errors.New("dbpls: invalid influxdb query params")
	// ErrNilPoint 写入点为 nil。
	ErrNilPoint = errors.New("dbpls: influxdb point is nil")
	// ErrEmptyPoints 写入点列表为空。
	ErrEmptyPoints = errors.New("dbpls: influxdb points is empty")
	// ErrEmptyMeasurement measurement 为空。
	ErrEmptyMeasurement = errors.New("dbpls: influxdb measurement is empty")
	// ErrEmptyFields 字段集合为空。
	ErrEmptyFields = errors.New("dbpls: influxdb fields is empty")
	// ErrInvalidFieldValue 字段值为 nil、typed nil 或非法。
	ErrInvalidFieldValue = errors.New("dbpls: influxdb field value is nil or invalid")
	// ErrInvalidFieldType 字段值类型不受支持，同时可通过 errors.Is 匹配 ErrInvalidFieldValue。
	ErrInvalidFieldType = fmt.Errorf("%w: unsupported field type", ErrInvalidFieldValue)
	// ErrEmptyTagKey tag key 为空。
	ErrEmptyTagKey = errors.New("dbpls: influxdb tag key is empty")
	// ErrEmptyRecord 写入记录为空或没有有效行。
	ErrEmptyRecord = errors.New("dbpls: influxdb record is empty")
	// ErrClientClosed 客户端已关闭后继续调用操作。
	ErrClientClosed = errors.New("dbpls: influxdb client is closed")
	// ErrInvalidPrecision 写入时间精度非法。
	ErrInvalidPrecision = errors.New("dbpls: influxdb write precision is invalid")
	// ErrInvalidWriteOptions 写入选项非法。
	ErrInvalidWriteOptions = errors.New("dbpls: influxdb write options are invalid")
	// ErrNilField point 字段列表中包含 nil 元素。
	ErrNilField = errors.New("dbpls: influxdb point field is nil")
	// ErrNilTag point 标签列表中包含 nil 元素。
	ErrNilTag = errors.New("dbpls: influxdb point tag is nil")
)

// WriteOptions 阻塞写入相关配置。
//
// Precision 支持 "ns"（默认）、"us"、"ms"、"s"；DefaultTags 会附加到每个写入点
// （点自身同名 tag 优先）；MaxRetries 为阻塞写失败后的最大重试次数（0 表示不重试，
// 负数非法），仅对 429/5xx 与瞬态网络错误（Timeout/Temporary）等可重试错误生效；
// 忽略服务端 Retry-After，按 RetryInterval 固定间隔重试；RetryInterval 为重试间隔，
// 单位毫秒（0 表示立即重试）；RetryBufferLimit 仅传给上游异步写配置，阻塞写不使用
// （0 保留上游默认值）。
type WriteOptions struct {
	Precision        string            `json:"precision"`
	DefaultTags      map[string]string `json:"default_tags"`
	MaxRetries       int               `json:"max_retries"`
	RetryInterval    int               `json:"retry_interval"`
	RetryBufferLimit int               `json:"retry_buffer_limit"`
}

// InfluxDBConfig InfluxDB 2.x 客户端配置。
//
// Timeout 同时用于 HTTP Transport.ResponseHeaderTimeout（默认 20s）以及
// 调用方未给 context 设置 deadline 时为单次查询/写入/Ping 派生的
// context.WithTimeout 上限；显式设置为 0 表示关闭这两项超时限制。
type InfluxDBConfig struct {
	URL                 string               `json:"url"`
	Token               string               `json:"token"`
	Org                 string               `json:"org"`
	Bucket              string               `json:"bucket"`
	Timeout             *durationpb.Duration `json:"timeout"`
	IdleConnTimeout     *durationpb.Duration `json:"idle_conn_timeout"`
	DialTimeout         *durationpb.Duration `json:"dial_timeout"`
	MaxIdleConns        int                  `json:"max_idle_conns"`
	MaxIdleConnsPerHost int                  `json:"max_idle_conns_per_host"`
	InsecureSkipVerify  bool                 `json:"insecure_skip_verify"`
	ApplicationName     string               `json:"application_name"`
	UseGZip             bool                 `json:"use_gzip"`
	WriteOptions        *WriteOptions        `json:"write_options"`
}

// InfluxDBClient InfluxDB 2.x 客户端封装。
//
// Config、Client、QueryAPI、WriteAPI 为保持兼容保留为公开字段，创建后不应再修改，
// 可并发读取。构造函数创建时 Query 每次通过 Client.QueryAPI(org) 新建独立
// QueryAPI 实例，避免共享实例并发初始化竞态；QueryAPI 字段仅作兼容展示。
// 手动构造或测试注入自定义 QueryAPI 时（默认 useClientQueryAPI=false）使用该字段。
// 业务操作通过 RWMutex 读锁覆盖完整执行过程，Close 持有写锁等待在途操作结束并
// 释放资源；Close 后业务方法返回 ErrClientClosed。
type InfluxDBClient struct {
	Config            *InfluxDBConfig
	Client            influxdb2.Client
	QueryAPI          api.QueryAPI
	WriteAPI          api.WriteAPIBlocking
	org               string
	useClientQueryAPI bool
	httpClient        *http.Client
	closeOnce         sync.Once
	stateMu           sync.Mutex
	closed            bool
	opCancels         map[*opCancel]struct{}
	opWG              sync.WaitGroup
	writeRetries      int
	retryInterval     time.Duration
}

type opCancel struct {
	cancel context.CancelFunc
}

// beginOp 注册一个可取消的在途操作；Close 会取消全部在途操作并等待其退出。
func (db *InfluxDBClient) beginOp(ctx context.Context) (context.Context, func(), error) {
	if db == nil {
		return nil, nil, ErrNilDB
	}
	opCtx, cancel := context.WithCancel(ctx)
	db.stateMu.Lock()
	if db.closed {
		db.stateMu.Unlock()
		cancel()
		return nil, nil, ErrClientClosed
	}
	if db.opCancels == nil {
		db.opCancels = make(map[*opCancel]struct{})
	}
	op := &opCancel{cancel: cancel}
	db.opCancels[op] = struct{}{}
	db.opWG.Add(1)
	db.stateMu.Unlock()
	var once sync.Once
	finish := func() {
		once.Do(func() {
			db.stateMu.Lock()
			delete(db.opCancels, op)
			db.stateMu.Unlock()
			cancel()
			db.opWG.Done()
		})
	}
	return opCtx, finish, nil
}

func isRetryableWriteError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *apihttp.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == 429 || apiErr.StatusCode >= 500
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout() || netErr.Temporary()
	}
	return false
}

func (db *InfluxDBClient) writeWithRetry(ctx context.Context, fn func(context.Context) error) error {
	attempts := db.writeRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 0; ; attempt++ {
		err := fn(ctx)
		if err == nil || !isRetryableWriteError(err) || attempt >= attempts-1 {
			return err
		}
		if db.retryInterval > 0 {
			timer := time.NewTimer(db.retryInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
}

func timeoutValue(d *durationpb.Duration) (time.Duration, error) {
	if d == nil {
		return 0, nil
	}
	v, err := sqlcontract.DurationFromPB(d)
	if err != nil {
		return 0, err
	}
	if v < 0 {
		return 0, ErrInvalidTimeout
	}
	return v, nil
}

func parseWritePrecision(precision string) (time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(precision)) {
	case "", "ns":
		return time.Nanosecond, nil
	case "us":
		return time.Microsecond, nil
	case "ms":
		return time.Millisecond, nil
	case "s":
		return time.Second, nil
	default:
		return 0, fmt.Errorf("%w: %q", ErrInvalidPrecision, precision)
	}
}

type resolvedWriteOptions struct {
	precision        time.Duration
	defaultTags      map[string]string
	maxRetries       int
	retryInterval    int
	retryBufferLimit int
}

func resolveWriteOptions(opts *WriteOptions) (resolvedWriteOptions, error) {
	res := resolvedWriteOptions{precision: time.Nanosecond}
	if opts == nil {
		return res, nil
	}
	precision, err := parseWritePrecision(opts.Precision)
	if err != nil {
		return res, err
	}
	if opts.MaxRetries < 0 || opts.RetryInterval < 0 || opts.RetryBufferLimit < 0 {
		return res, fmt.Errorf("%w: retry settings must not be negative", ErrInvalidWriteOptions)
	}
	if err := validateTags(opts.DefaultTags); err != nil {
		return res, err
	}
	res.precision = precision
	res.maxRetries = opts.MaxRetries
	res.retryInterval = opts.RetryInterval
	res.retryBufferLimit = opts.RetryBufferLimit
	if len(opts.DefaultTags) > 0 {
		res.defaultTags = make(map[string]string, len(opts.DefaultTags))
		for key, value := range opts.DefaultTags {
			res.defaultTags[key] = value
		}
	}
	return res, nil
}

func applyWriteOptions(wo *write.Options, opts resolvedWriteOptions) {
	wo.SetPrecision(opts.precision)
	for key, value := range opts.defaultTags {
		wo.AddDefaultTag(key, value)
	}
	if opts.maxRetries > 0 {
		wo.SetMaxRetries(uint(opts.maxRetries))
	}
	if opts.retryInterval > 0 {
		wo.SetRetryInterval(uint(opts.retryInterval))
	}
	if opts.retryBufferLimit > 0 {
		wo.SetRetryBufferLimit(uint(opts.retryBufferLimit))
	}
}

// NewInfluxDBClient 创建 InfluxDB 2.x 客户端，构造过程不会访问网络。
func NewInfluxDBClient(conf *InfluxDBConfig) (*InfluxDBClient, error) {
	if conf == nil {
		return nil, ErrNilConfig
	}
	rawURL := strings.TrimSpace(conf.URL)
	if rawURL == "" {
		return nil, ErrEmptyURL
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, ErrInvalidURL
	}
	scheme := strings.ToLower(parsedURL.Scheme)
	if (scheme != "http" && scheme != "https") || parsedURL.Host == "" {
		return nil, ErrInvalidURL
	}
	// InfluxDB 2.x 需要 Token；连接 InfluxDB 1.8 兼容模式时可使用 "username:password" 作为 Token。
	if conf.Token == "" {
		return nil, ErrEmptyToken
	}
	if conf.Org == "" {
		return nil, ErrEmptyOrg
	}
	if conf.Bucket == "" {
		return nil, ErrEmptyBucket
	}
	if conf.MaxIdleConns < 0 || conf.MaxIdleConnsPerHost < 0 {
		return nil, ErrInvalidPoolConfig
	}
	timeout, err := timeoutValue(conf.Timeout)
	if err != nil {
		return nil, err
	}
	if conf.Timeout == nil {
		timeout = defaultTimeout
	}
	idleConnTimeout, err := timeoutValue(conf.IdleConnTimeout)
	if err != nil {
		return nil, err
	}
	if conf.IdleConnTimeout == nil {
		idleConnTimeout = defaultIdleConnTimeout
	}
	dialTimeout, err := timeoutValue(conf.DialTimeout)
	if err != nil {
		return nil, err
	}
	if conf.DialTimeout == nil {
		dialTimeout = defaultDialTimeout
	}

	writeOpts, err := resolveWriteOptions(conf.WriteOptions)
	if err != nil {
		return nil, err
	}

	cfg := *conf
	cfg.URL = rawURL
	// 深拷贝 duration 与写入选项，避免调用方后续修改共享指针/map。
	cfg.Timeout = durationpb.New(timeout)
	cfg.IdleConnTimeout = durationpb.New(idleConnTimeout)
	cfg.DialTimeout = durationpb.New(dialTimeout)
	if conf.WriteOptions != nil {
		woCopy := *conf.WriteOptions
		if conf.WriteOptions.DefaultTags != nil {
			woCopy.DefaultTags = make(map[string]string, len(conf.WriteOptions.DefaultTags))
			for key, value := range conf.WriteOptions.DefaultTags {
				woCopy.DefaultTags[key] = value
			}
		}
		cfg.WriteOptions = &woCopy
	}
	if cfg.ApplicationName == "" {
		cfg.ApplicationName = defaultApplicationName
	}
	maxIdleConns := cfg.MaxIdleConns
	if maxIdleConns == 0 {
		maxIdleConns = defaultMaxIdleConns
	}
	maxIdleConnsPerHost := cfg.MaxIdleConnsPerHost
	if maxIdleConnsPerHost == 0 {
		maxIdleConnsPerHost = defaultMaxIdleConnsPerHost
	}
	// 回写实际生效的连接池默认值，保持 Config 与实际 Transport 一致。
	cfg.MaxIdleConns = maxIdleConns
	cfg.MaxIdleConnsPerHost = maxIdleConnsPerHost

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec // 由调用方显式配置
		},
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ExpectContinueTimeout: defaultExpectContinueTimeout,
		ResponseHeaderTimeout: timeout,
		ForceAttemptHTTP2:     true,
	}
	// 不在 http.Client.Timeout 上设置总时长，避免长流式查询被硬切断；
	// 超时通过 Transport.ResponseHeaderTimeout 与每次调用派生的 context 控制。
	httpClient := &http.Client{
		Transport: &trackedTransport{base: transport},
	}
	options := influxdb2.DefaultOptions().
		SetHTTPClient(httpClient).
		SetApplicationName(cfg.ApplicationName).
		SetUseGZip(cfg.UseGZip)
	applyWriteOptions(options.WriteOptions(), writeOpts)
	client := influxdb2.NewClientWithOptions(cfg.URL, cfg.Token, options)

	return &InfluxDBClient{
		Config:            &cfg,
		Client:            client,
		QueryAPI:          client.QueryAPI(cfg.Org),
		WriteAPI:          client.WriteAPIBlocking(cfg.Org, cfg.Bucket),
		org:               cfg.Org,
		useClientQueryAPI: true,
		httpClient:        httpClient,
		writeRetries:      writeOpts.maxRetries,
		retryInterval:     time.Duration(writeOpts.retryInterval) * time.Millisecond,
	}, nil
}

func contextValue(ctx *context.Context) (context.Context, error) {
	if ctx == nil || *ctx == nil {
		return nil, ErrNilContext
	}
	return *ctx, nil
}

func (db *InfluxDBClient) effectiveTimeout() time.Duration {
	if db.Config == nil || db.Config.Timeout == nil {
		return defaultTimeout
	}
	return db.Config.Timeout.AsDuration()
}

// withTimeout 仅在 context 尚无 deadline 且配置超时大于 0 时派生超时 context。
func (db *InfluxDBClient) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := db.effectiveTimeout()
	if timeout <= 0 {
		return ctx, func() {}
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func validQueryParams(params any) bool {
	if params == nil {
		return true
	}
	v := reflect.ValueOf(params)
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Map:
		return validQueryParamsMap(v)
	case reflect.Struct:
		return validQueryParamsStruct(v)
	default:
		return false
	}
}

func validQueryParamType(t reflect.Type) bool {
	if t == nil {
		return false
	}
	return (t.Kind() > reflect.Invalid && t.Kind() < reflect.Complex64) ||
		t.Kind() == reflect.String ||
		t == timeType
}

func validQueryParamFinite(v reflect.Value) bool {
	if !v.IsValid() {
		return true
	}
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		return !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return true
	}
}

func validQueryParamsMap(v reflect.Value) bool {
	if v.IsNil() {
		return false
	}
	if v.Type().Key().Kind() != reflect.String {
		return false
	}
	iter := v.MapRange()
	for iter.Next() {
		if !validQueryParamValue(iter.Value()) {
			return false
		}
	}
	return true
}

func validQueryParamsStruct(v reflect.Value) bool {
	for _, sf := range reflect.VisibleFields(v.Type()) {
		fv, ok := queryParamFieldValue(v, sf.Index)
		if !ok || !validQueryParamValue(fv) {
			return false
		}
	}
	return true
}

func queryParamFieldValue(v reflect.Value, index []int) (reflect.Value, bool) {
	cur := v
	for _, i := range index {
		if cur.Kind() == reflect.Ptr {
			if cur.IsNil() {
				return reflect.Value{}, false
			}
			cur = cur.Elem()
		}
		if cur.Kind() != reflect.Struct {
			return reflect.Value{}, false
		}
		cur = cur.Field(i)
	}
	return cur, true
}

// validQueryParamValue 对齐 influxdb-client-go checkParamsType/getFieldType 规则：
// 至多解引用一层指针，再解析接口动态类型；拒绝接口/映射值中的指针、多级指针、
// 非法类型、typed nil 容器以及 NaN/Inf。
func validQueryParamValue(v reflect.Value) bool {
	if !v.IsValid() {
		return false
	}
	t := v.Type()
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
		if v.IsNil() {
			v = reflect.Value{}
		} else {
			v = v.Elem()
		}
	}
	if t.Kind() == reflect.Interface {
		if !v.IsValid() || v.IsNil() || !v.CanInterface() {
			return false
		}
		dyn := v.Elem()
		if !validQueryParamType(dyn.Type()) {
			return false
		}
		return validQueryParamFinite(dyn)
	}
	if !validQueryParamType(t) {
		return false
	}
	return validQueryParamFinite(v)
}

// QuerySql 使用后台上下文执行 Flux 查询并将结果映射到 data。
//
// Deprecated: QuerySql 实际执行的是 Flux 查询而非 SQL（InfluxDB 2.x 查询语言为
// Flux），请使用 Query 或 QueryWithContext。
func (db *InfluxDBClient) QuerySql(data any, flux string, params ...any) error {
	ctx := context.Background()
	return db.Query(&ctx, data, flux, params...)
}

// QuerySqlContext 使用标准 context.Context 执行 Flux 查询并将结果映射到 data。
//
// Deprecated: QuerySqlContext 实际执行的是 Flux 查询而非 SQL，请使用 QueryWithContext。
func (db *InfluxDBClient) QuerySqlContext(ctx context.Context, data any, flux string, params ...any) error {
	return db.QueryWithContext(ctx, data, flux, params...)
}

// QueryWithContext 使用标准 context.Context 执行 Flux 查询并将结果映射到 data。
func (db *InfluxDBClient) QueryWithContext(ctx context.Context, data any, flux string, params ...any) error {
	return db.Query(&ctx, data, flux, params...)
}

// queryBodyTrackerKey 在查询 context 中携带 response body 追踪器，使 transport
// 能在上游包裹 gzip.Reader 前记录原始 resp.Body。
type queryBodyTrackerKey struct{}

type queryBodyTracker struct {
	mu     sync.Mutex
	bodies []*trackedResponseBody
}

func (t *queryBodyTracker) track(body io.ReadCloser) io.ReadCloser {
	wrapped := &trackedResponseBody{ReadCloser: body}
	t.mu.Lock()
	t.bodies = append(t.bodies, wrapped)
	t.mu.Unlock()
	return wrapped
}

// closeUnclosed 关闭尚未被关闭的底层响应 body。上游 gzip.Reader.Close 不会关闭
// 底层 body，因此正常 EOF、解析错误、取消与映射错误路径都需要调用此方法。
func (t *queryBodyTracker) closeUnclosed() error {
	t.mu.Lock()
	bodies := append([]*trackedResponseBody(nil), t.bodies...)
	t.mu.Unlock()
	var errs []error
	for _, body := range bodies {
		if err := body.closeIfOpen(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type trackedResponseBody struct {
	io.ReadCloser
	mu       sync.Mutex
	closed   bool
	closeErr error
}

func (b *trackedResponseBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return b.closeErr
	}
	b.closed = true
	b.closeErr = b.ReadCloser.Close()
	return b.closeErr
}

// closeIfOpen 仅在调用方尚未关闭时关闭底层 body，并返回本次关闭错误；避免对
// 已由 result.Closer（非 gzip 路径）关闭的 body 重复报告错误。
func (b *trackedResponseBody) closeIfOpen() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	b.closeErr = b.ReadCloser.Close()
	return b.closeErr
}

type trackedTransport struct {
	base http.RoundTripper
}

func (t *trackedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if tracker, ok := req.Context().Value(queryBodyTrackerKey{}).(*queryBodyTracker); ok && tracker != nil {
		resp.Body = tracker.track(resp.Body)
	}
	return resp, nil
}

func (t *trackedTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// closeQueryResultBody 直接关闭当前 result 的 Closer，不调用上游 result.Close()。
// result.Close() 会先循环读取并排空剩余数据再关闭，遇到慢速或无限流会阻塞，
// 因此错误路径只关闭底层 body。gzip 路径下 Closer 是 gzip.Reader，其 Close 不会
// 关闭底层 resp.Body，需配合 tracker 关闭原始响应 body。
func closeQueryResultBody(result *api.QueryTableResult) error {
	if result == nil || result.Closer == nil {
		return nil
	}
	return result.Closer.Close()
}

func closeQueryResources(result *api.QueryTableResult, tracker *queryBodyTracker) error {
	var errs []error
	if err := closeQueryResultBody(result); err != nil {
		errs = append(errs, err)
	}
	if tracker != nil {
		if err := tracker.closeUnclosed(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Query 执行 Flux 查询并将结果逐行映射到 data。
//
// 目标为切片（或指向切片的指针）时追加映射所有数据行；目标为单值、map 或结构体
// 时仅映射首行（“首行语义”），后续行会被读取但忽略。超时只在 context 无 deadline
// 时按配置派生，显式 deadline 不会被配置超时截断。
//
// 构造函数创建的客户端每次通过 Client.QueryAPI(org) 获取独立 QueryAPI，并发查询
// 不再相互串行；手动构造并注入 QueryAPI 时直接使用注入实例。
func (db *InfluxDBClient) Query(ctx *context.Context, data any, flux string, params ...any) error {
	if db == nil || db.Client == nil || (!db.useClientQueryAPI && db.QueryAPI == nil) {
		return ErrNilDB
	}
	stdCtx, err := contextValue(ctx)
	if err != nil {
		return err
	}
	opCtx, finish, err := db.beginOp(stdCtx)
	if err != nil {
		return err
	}
	defer finish()
	if strings.TrimSpace(flux) == "" {
		return ErrEmptySQL
	}
	if !dbutil.ValidDestination(data) {
		return ErrNilDestination
	}
	switch len(params) {
	case 0:
	case 1:
		if !validQueryParams(params[0]) {
			return ErrInvalidQueryParams
		}
	default:
		return ErrInvalidQueryParams
	}
	// 在任何 QueryAPI 调用前构建并校验 rowMapper，非法目标不会发出请求。
	mapper, err := newRowMapper(reflect.ValueOf(data).Elem())
	if err != nil {
		return err
	}
	queryCtx, cancel := db.withTimeout(opCtx)
	defer cancel()
	tracker := &queryBodyTracker{}
	queryCtx = context.WithValue(queryCtx, queryBodyTrackerKey{}, tracker)
	// 安全网：任何提前返回或 panic 都确保底层响应 body 被关闭。
	defer func() { _ = tracker.closeUnclosed() }()

	queryAPI := db.QueryAPI
	if db.useClientQueryAPI {
		queryAPI = db.Client.QueryAPI(db.org)
	}
	var result *api.QueryTableResult
	switch len(params) {
	case 0:
		result, err = queryAPI.Query(queryCtx, flux)
	case 1:
		result, err = queryAPI.QueryWithParams(queryCtx, flux, params[0])
	}
	if err != nil {
		if closeErr := closeQueryResources(result, tracker); closeErr != nil {
			return errors.Join(err, closeErr)
		}
		return err
	}
	if result != nil {
		for result.Next() {
			if ctxErr := queryCtx.Err(); ctxErr != nil {
				if closeErr := closeQueryResources(result, tracker); closeErr != nil {
					return errors.Join(ctxErr, closeErr)
				}
				return ctxErr
			}
			if mapErr := mapper.add(result.Record().Values()); mapErr != nil {
				if closeErr := closeQueryResources(result, tracker); closeErr != nil {
					return errors.Join(mapErr, closeErr)
				}
				return mapErr
			}
		}
		// 正常 EOF 或解析错误时 QueryTableResult.Next 已自动调用 Close；
		// 非 gzip 路径此时底层 body 已关闭，gzip 路径还需由 tracker 关闭原始
		// resp.Body。注意上游自动关闭若遇到 Close 错误，会将其文本拼进新的
		// result.Err() 错误中（丢失原始 closeErr 身份，仅保留文本）。
		streamErr := result.Err()
		bodyErr := tracker.closeUnclosed()
		if streamErr != nil {
			if bodyErr != nil {
				return errors.Join(streamErr, bodyErr)
			}
			return streamErr
		}
		if bodyErr != nil {
			return bodyErr
		}
	}
	mapper.finish()
	return nil
}

var (
	scannerType = reflect.TypeOf((*sql.Scanner)(nil)).Elem()
	timeType    = reflect.TypeOf(time.Time{})
	stringType  = reflect.TypeOf("")
	anyType     = reflect.TypeOf((*any)(nil)).Elem()
	mapType     = reflect.TypeOf(map[string]any{})
)

type fieldMeta struct {
	index []int
	typ   reflect.Type
	depth int
}

type structFieldMap struct {
	influx map[string]fieldMeta
	json   map[string]fieldMeta
	sql    map[string]fieldMeta
	name   map[string]fieldMeta
	err    error
}

func parseStructTag(tag string) (string, bool) {
	if tag == "" {
		return "", false
	}
	// 仅精确的 "-" 表示排除；"-,omitempty" 等带选项形式按普通字段名处理。
	if tag == "-" {
		return "", true
	}
	return strings.TrimSpace(strings.Split(tag, ",")[0]), false
}

func newStructFieldMap(t reflect.Type) *structFieldMap {
	fm := &structFieldMap{
		influx: make(map[string]fieldMeta),
		json:   make(map[string]fieldMeta),
		sql:    make(map[string]fieldMeta),
		name:   make(map[string]fieldMeta),
	}
	fm.collect(t, nil, 0, make(map[reflect.Type]bool))
	return fm
}

func (fm *structFieldMap) add(table map[string]fieldMeta, key string, meta fieldMeta) {
	if fm.err != nil {
		return
	}
	key = strings.ToLower(key)
	existing, ok := table[key]
	if !ok || meta.depth < existing.depth {
		table[key] = meta
		return
	}
	if meta.depth == existing.depth {
		fm.err = fmt.Errorf("dbpls: ambiguous struct field %q at embedding depth %d", key, meta.depth)
	}
}

func (fm *structFieldMap) collect(t reflect.Type, prefix []int, depth int, visiting map[reflect.Type]bool) {
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		var embeddedType reflect.Type
		embeddedPtr := false
		if sf.Anonymous {
			ft := sf.Type
			if ft.Kind() == reflect.Ptr {
				ft = ft.Elem()
				embeddedPtr = true
			}
			if ft.Kind() == reflect.Struct && ft != timeType {
				embeddedType = ft
			}
		}
		if sf.PkgPath != "" && (embeddedType == nil || embeddedPtr) {
			continue
		}
		influxName, influxSkip := parseStructTag(sf.Tag.Get("influx"))
		jsonName, jsonSkip := parseStructTag(sf.Tag.Get("json"))
		sqlName, sqlSkip := parseStructTag(sf.Tag.Get("sql"))
		if influxSkip || jsonSkip || sqlSkip {
			continue
		}
		index := make([]int, len(prefix)+1)
		copy(index, prefix)
		index[len(prefix)] = i
		if embeddedType != nil {
			fm.collect(embeddedType, index, depth+1, visiting)
			continue
		}
		meta := fieldMeta{index: index, typ: sf.Type, depth: depth}
		fm.add(fm.name, sf.Name, meta)
		if influxName != "" {
			fm.add(fm.influx, influxName, meta)
		}
		if jsonName != "" {
			fm.add(fm.json, jsonName, meta)
		}
		if sqlName != "" {
			fm.add(fm.sql, sqlName, meta)
		}
	}
}

func (fm *structFieldMap) lookup(key string) (fieldMeta, bool) {
	tables := [...]map[string]fieldMeta{fm.influx, fm.json, fm.sql, fm.name}
	var best fieldMeta
	found := false
	for _, table := range tables {
		m, ok := table[key]
		if !ok {
			continue
		}
		if !found || m.depth < best.depth {
			best = m
			found = true
		}
	}
	return best, found
}

func (fm *structFieldMap) resolve(column string) (fieldMeta, bool) {
	key := strings.ToLower(column)
	if m, ok := fm.lookup(key); ok {
		return m, true
	}
	if strings.HasPrefix(key, "_") {
		return fm.lookup(strings.TrimPrefix(key, "_"))
	}
	return fieldMeta{}, false
}

func isScannerType(t reflect.Type) bool {
	return t.Implements(scannerType) || reflect.PointerTo(t).Implements(scannerType)
}

func isBasicType(t reflect.Type) bool {
	if t == timeType || isScannerType(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64,
		reflect.String:
		return true
	case reflect.Slice:
		return t.Elem().Kind() == reflect.Uint8
	default:
		return false
	}
}

func isRowMapType(t reflect.Type) bool {
	return t.Kind() == reflect.Map && t.Key() == stringType && t.Elem() == anyType
}

type rowMapper struct {
	add    func(row map[string]any) error
	finish func()
}

func newRowMapper(dst reflect.Value) (*rowMapper, error) {
	t := dst.Type()
	if isRowMapType(t) {
		var first map[string]any
		hasRow := false
		return &rowMapper{
			add: func(row map[string]any) error {
				if !hasRow {
					hasRow = true
					first = row
				}
				return nil
			},
			finish: func() {
				if hasRow {
					dst.Set(reflect.ValueOf(first).Convert(t))
				} else {
					dst.Set(reflect.MakeMap(t))
				}
			},
		}, nil
	}
	if t.Kind() == reflect.Ptr {
		elem := reflect.New(t.Elem()).Elem()
		child, err := newRowMapper(elem)
		if err != nil {
			return nil, err
		}
		hasRow := false
		return &rowMapper{
			add: func(row map[string]any) error {
				hasRow = true
				return child.add(row)
			},
			finish: func() {
				if !hasRow {
					dst.Set(reflect.Zero(t))
					return
				}
				child.finish()
				ptr := reflect.New(t.Elem())
				ptr.Elem().Set(elem)
				dst.Set(ptr)
			},
		}, nil
	}
	if isBasicType(t) {
		val := reflect.New(t).Elem()
		hasRow := false
		return &rowMapper{
			add: func(row map[string]any) error {
				if !hasRow {
					if err := mapBasicValue(row, val); err != nil {
						return err
					}
					hasRow = true
				}
				return nil
			},
			finish: func() {
				dst.Set(val)
			},
		}, nil
	}
	if t.Kind() == reflect.Slice {
		return newSliceRowMapper(dst, t)
	}
	if t.Kind() == reflect.Struct {
		fm := newStructFieldMap(t)
		if fm.err != nil {
			return nil, fm.err
		}
		val := reflect.New(t).Elem()
		hasRow := false
		return &rowMapper{
			add: func(row map[string]any) error {
				if !hasRow {
					if err := mapRowToStruct(row, val, fm); err != nil {
						return err
					}
					hasRow = true
				}
				return nil
			},
			finish: func() {
				dst.Set(val)
			},
		}, nil
	}
	return nil, fmt.Errorf("dbpls: unsupported destination type %s", t)
}

func newSliceRowMapper(dst reflect.Value, t reflect.Type) (*rowMapper, error) {
	elemType := t.Elem()
	out := reflect.MakeSlice(t, 0, 0)
	var addRow func(row map[string]any) error
	switch {
	case isRowMapType(elemType):
		addRow = func(row map[string]any) error {
			out = reflect.Append(out, reflect.ValueOf(row).Convert(elemType))
			return nil
		}
	case isBasicType(elemType):
		addRow = func(row map[string]any) error {
			v := reflect.New(elemType).Elem()
			if err := mapBasicValue(row, v); err != nil {
				return err
			}
			out = reflect.Append(out, v)
			return nil
		}
	case elemType.Kind() == reflect.Ptr && isBasicType(elemType.Elem()):
		inner := elemType.Elem()
		addRow = func(row map[string]any) error {
			v := reflect.New(inner)
			if err := mapBasicValue(row, v.Elem()); err != nil {
				return err
			}
			out = reflect.Append(out, v)
			return nil
		}
	case elemType.Kind() == reflect.Struct:
		fm := newStructFieldMap(elemType)
		if fm.err != nil {
			return nil, fm.err
		}
		addRow = func(row map[string]any) error {
			v := reflect.New(elemType).Elem()
			if err := mapRowToStruct(row, v, fm); err != nil {
				return err
			}
			out = reflect.Append(out, v)
			return nil
		}
	case elemType.Kind() == reflect.Ptr && elemType.Elem().Kind() == reflect.Struct:
		inner := elemType.Elem()
		fm := newStructFieldMap(inner)
		if fm.err != nil {
			return nil, fm.err
		}
		addRow = func(row map[string]any) error {
			v := reflect.New(inner).Elem()
			if err := mapRowToStruct(row, v, fm); err != nil {
				return err
			}
			out = reflect.Append(out, v.Addr())
			return nil
		}
	default:
		return nil, fmt.Errorf("dbpls: unsupported slice element type %s", elemType)
	}
	return &rowMapper{
		add:    addRow,
		finish: func() { dst.Set(out) },
	}, nil
}

func mapBasicValue(row map[string]any, dst reflect.Value) error {
	return mapValue(row["_value"], dst, "_value")
}

func structFieldByIndex(dst reflect.Value, index []int) reflect.Value {
	cur := dst
	for _, i := range index {
		if cur.Kind() == reflect.Ptr {
			if cur.IsNil() {
				cur.Set(reflect.New(cur.Type().Elem()))
			}
			cur = cur.Elem()
		}
		cur = cur.Field(i)
	}
	return cur
}

func mapRowToStruct(row map[string]any, dst reflect.Value, fm *structFieldMap) error {
	columns := make([]string, 0, len(row))
	for column := range row {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	for _, column := range columns {
		src := row[column]
		if src == nil {
			continue
		}
		meta, ok := fm.resolve(column)
		if !ok {
			continue
		}
		if err := mapValue(src, structFieldByIndex(dst, meta.index), column); err != nil {
			return err
		}
	}
	return nil
}

func mapValue(src any, dst reflect.Value, column string) error {
	if err := setValue(dst, src); err != nil {
		return fmt.Errorf("dbpls: map column %q to %s: %w", column, dst.Type(), err)
	}
	return nil
}

func setValue(dst reflect.Value, src any) error {
	if src == nil {
		dst.Set(reflect.Zero(dst.Type()))
		return nil
	}
	if dst.CanAddr() && dst.Addr().Type().Implements(scannerType) {
		return dst.Addr().Interface().(sql.Scanner).Scan(src)
	}
	t := dst.Type()
	if dst.Kind() == reflect.Ptr {
		ptr := reflect.New(t.Elem())
		if err := setValue(ptr.Elem(), src); err != nil {
			return err
		}
		dst.Set(ptr)
		return nil
	}
	if dst.Kind() == reflect.Interface {
		rv := reflect.ValueOf(src)
		if !rv.Type().AssignableTo(t) {
			return fmt.Errorf("cannot assign %T to %s", src, t)
		}
		dst.Set(rv)
		return nil
	}
	if t == timeType {
		switch v := src.(type) {
		case time.Time:
			dst.Set(reflect.ValueOf(v))
			return nil
		case string:
			parsed, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return err
			}
			dst.Set(reflect.ValueOf(parsed))
			return nil
		default:
			return fmt.Errorf("cannot convert %T to time.Time", src)
		}
	}
	if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		var b []byte
		switch v := src.(type) {
		case []byte:
			b = append([]byte(nil), v...)
		case string:
			b = []byte(v)
		default:
			return fmt.Errorf("cannot convert %T to %s", src, t)
		}
		dst.Set(reflect.ValueOf(b).Convert(t))
		return nil
	}
	switch dst.Kind() {
	case reflect.Bool:
		switch v := src.(type) {
		case bool:
			dst.SetBool(v)
			return nil
		case string:
			b, err := strconv.ParseBool(v)
			if err != nil {
				return err
			}
			dst.SetBool(b)
			return nil
		default:
			return fmt.Errorf("cannot convert %T to bool", src)
		}
	case reflect.String:
		switch v := src.(type) {
		case string:
			dst.SetString(v)
		case []byte:
			dst.SetString(string(v))
		default:
			dst.SetString(fmt.Sprint(src))
		}
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := toInt64(src)
		if err != nil {
			return err
		}
		return setInt(dst, n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := toUint64(src)
		if err != nil {
			return err
		}
		return setUint(dst, n)
	case reflect.Float32, reflect.Float64:
		f, err := toFloat64(src)
		if err != nil {
			return err
		}
		return setFloat(dst, f)
	default:
		return fmt.Errorf("unsupported destination type %s", t)
	}
}

func toInt64(src any) (int64, error) {
	rv := reflect.ValueOf(src)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := rv.Uint()
		if u > math.MaxInt64 {
			return 0, errors.New("integer overflow")
		}
		return int64(u), nil
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f >= 9223372036854775808.0 || f < -9223372036854775808.0 {
			return 0, errors.New("integer overflow")
		}
		return int64(f), nil
	case reflect.String:
		return strconv.ParseInt(rv.String(), 10, 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to int64", src)
	}
}

func setInt(dst reflect.Value, n int64) error {
	bits := dst.Type().Bits()
	if bits < 64 {
		min := -(int64(1) << (bits - 1))
		max := int64(1)<<(bits-1) - 1
		if n < min || n > max {
			return errors.New("integer overflow")
		}
	}
	dst.SetInt(n)
	return nil
}

func toUint64(src any) (uint64, error) {
	rv := reflect.ValueOf(src)
	switch rv.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		i := rv.Int()
		if i < 0 {
			return 0, errors.New("integer overflow")
		}
		return uint64(i), nil
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= 18446744073709551616.0 {
			return 0, errors.New("integer overflow")
		}
		return uint64(f), nil
	case reflect.String:
		return strconv.ParseUint(rv.String(), 10, 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to uint64", src)
	}
}

func setUint(dst reflect.Value, n uint64) error {
	bits := dst.Type().Bits()
	if bits < 64 {
		max := uint64(1)<<bits - 1
		if n > max {
			return errors.New("integer overflow")
		}
	}
	dst.SetUint(n)
	return nil
}

func toFloat64(src any) (float64, error) {
	rv := reflect.ValueOf(src)
	switch rv.Kind() {
	case reflect.Float32, reflect.Float64:
		return rv.Float(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(rv.Uint()), nil
	case reflect.String:
		return strconv.ParseFloat(rv.String(), 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to float64", src)
	}
}

func setFloat(dst reflect.Value, f float64) error {
	if dst.Kind() == reflect.Float32 && math.Abs(f) > math.MaxFloat32 {
		return errors.New("float overflow")
	}
	dst.SetFloat(f)
	return nil
}

func normalizeField(key string, value any) (any, error) {
	if strings.TrimSpace(key) == "" {
		return nil, ErrEmptyFields
	}
	if value == nil {
		return nil, ErrInvalidFieldValue
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		if rv.IsNil() {
			return nil, ErrInvalidFieldValue
		}
	}
	if rv.Type() == timeType {
		return value, nil
	}
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint(), nil
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: field %q has non-finite value", ErrInvalidFieldType, key)
		}
		return f, nil
	case reflect.String:
		return rv.String(), nil
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			b := make([]byte, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				b[i] = byte(rv.Index(i).Uint())
			}
			return string(b), nil
		}
	}
	return nil, fmt.Errorf("%w: field %q has type %T", ErrInvalidFieldType, key, value)
}

func normalizeFields(fields map[string]any) (map[string]any, error) {
	if len(fields) == 0 {
		return nil, ErrEmptyFields
	}
	normalized := make(map[string]any, len(fields))
	for key, value := range fields {
		v, err := normalizeField(key, value)
		if err != nil {
			return nil, err
		}
		normalized[key] = v
	}
	return normalized, nil
}

func validateTags(tags map[string]string) error {
	for key := range tags {
		if strings.TrimSpace(key) == "" {
			return ErrEmptyTagKey
		}
	}
	return nil
}

func validatePointFieldValue(key string, value any) error {
	if value == nil {
		return fmt.Errorf("%w: field %q is nil", ErrInvalidFieldValue, key)
	}
	switch v := value.(type) {
	case []byte:
		if v == nil {
			return fmt.Errorf("%w: field %q is nil", ErrInvalidFieldValue, key)
		}
		return nil
	case bool, int, int64, uint64, string:
		return nil
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return fmt.Errorf("%w: field %q has non-finite value", ErrInvalidFieldType, key)
		}
		return nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%w: field %q has non-finite value", ErrInvalidFieldType, key)
		}
		return nil
	default:
		return fmt.Errorf("%w: field %q has type %T", ErrInvalidFieldType, key, value)
	}
}

func validatePoint(point *write.Point) error {
	if point == nil {
		return ErrNilPoint
	}
	if strings.TrimSpace(point.Name()) == "" {
		return ErrEmptyMeasurement
	}
	fields := point.FieldList()
	if len(fields) == 0 {
		return ErrEmptyFields
	}
	for _, field := range fields {
		if field == nil {
			return ErrNilField
		}
		if strings.TrimSpace(field.Key) == "" {
			return ErrEmptyFields
		}
		if err := validatePointFieldValue(field.Key, field.Value); err != nil {
			return err
		}
	}
	for _, tag := range point.TagList() {
		if tag == nil {
			return ErrNilTag
		}
		if strings.TrimSpace(tag.Key) == "" {
			return ErrEmptyTagKey
		}
	}
	return nil
}

// Write 写入单个数据点（兼容 *context.Context 的旧方法）。
func (db *InfluxDBClient) Write(ctx *context.Context, measurement string, tags map[string]string, fields map[string]any, ts time.Time) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	stdCtx, err := contextValue(ctx)
	if err != nil {
		return err
	}
	return db.WriteWithContext(stdCtx, measurement, tags, fields, ts)
}

// WriteWithContext 使用标准 context.Context 写入单个数据点。
// fields 在构造 point 前按 reflect.Kind 规范化：有符号整数转 int64、无符号整数转
// uint64（拒绝 uintptr）、浮点转 float64（拒绝 NaN/Inf）、bool/string 保留、
// []byte/命名 []byte 转 string、time.Time 保留；其他类型或 typed nil 返回错误。
func (db *InfluxDBClient) WriteWithContext(ctx context.Context, measurement string, tags map[string]string, fields map[string]any, ts time.Time) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	opCtx, finish, err := db.beginOp(ctx)
	if err != nil {
		return err
	}
	defer finish()
	if strings.TrimSpace(measurement) == "" {
		return ErrEmptyMeasurement
	}
	if err := validateTags(tags); err != nil {
		return err
	}
	normalized, err := normalizeFields(fields)
	if err != nil {
		return err
	}
	point := write.NewPoint(measurement, tags, normalized, ts)
	writeCtx, cancel := db.withTimeout(opCtx)
	defer cancel()
	return db.writeWithRetry(writeCtx, func(ctx context.Context) error {
		return db.WriteAPI.WritePoint(ctx, point)
	})
}

// WritePoint 写入指定数据点（兼容 *context.Context 的旧方法）。
func (db *InfluxDBClient) WritePoint(ctx *context.Context, point *write.Point) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	stdCtx, err := contextValue(ctx)
	if err != nil {
		return err
	}
	return db.WritePointWithContext(stdCtx, point)
}

// WritePointWithContext 使用标准 context.Context 写入指定数据点。
func (db *InfluxDBClient) WritePointWithContext(ctx context.Context, point *write.Point) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	opCtx, finish, err := db.beginOp(ctx)
	if err != nil {
		return err
	}
	defer finish()
	if err := validatePoint(point); err != nil {
		return err
	}
	writeCtx, cancel := db.withTimeout(opCtx)
	defer cancel()
	return db.writeWithRetry(writeCtx, func(ctx context.Context) error {
		return db.WriteAPI.WritePoint(ctx, point)
	})
}

// WritePoints 批量写入数据点（兼容 *context.Context 的旧方法）。
func (db *InfluxDBClient) WritePoints(ctx *context.Context, points ...*write.Point) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	stdCtx, err := contextValue(ctx)
	if err != nil {
		return err
	}
	return db.WritePointsWithContext(stdCtx, points...)
}

// WritePointsWithContext 使用标准 context.Context 批量写入数据点。
func (db *InfluxDBClient) WritePointsWithContext(ctx context.Context, points ...*write.Point) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	opCtx, finish, err := db.beginOp(ctx)
	if err != nil {
		return err
	}
	defer finish()
	if len(points) == 0 {
		return ErrEmptyPoints
	}
	for _, point := range points {
		if err := validatePoint(point); err != nil {
			return err
		}
	}
	writeCtx, cancel := db.withTimeout(opCtx)
	defer cancel()
	return db.writeWithRetry(writeCtx, func(ctx context.Context) error {
		return db.WriteAPI.WritePoint(ctx, points...)
	})
}

// WriteRecord 写入行协议记录，忽略空白行（兼容 *context.Context 的旧方法）。
func (db *InfluxDBClient) WriteRecord(ctx *context.Context, lines ...string) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	stdCtx, err := contextValue(ctx)
	if err != nil {
		return err
	}
	return db.WriteRecordWithContext(stdCtx, lines...)
}

// WriteRecordWithContext 使用标准 context.Context 写入行协议记录，忽略空白行。
func (db *InfluxDBClient) WriteRecordWithContext(ctx context.Context, lines ...string) error {
	if db == nil || db.Client == nil || db.WriteAPI == nil {
		return ErrNilDB
	}
	if ctx == nil {
		return ErrNilContext
	}
	opCtx, finish, err := db.beginOp(ctx)
	if err != nil {
		return err
	}
	defer finish()
	validLines := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			validLines = append(validLines, line)
		}
	}
	if len(validLines) == 0 {
		return ErrEmptyRecord
	}
	writeCtx, cancel := db.withTimeout(opCtx)
	defer cancel()
	return db.writeWithRetry(writeCtx, func(ctx context.Context) error {
		return db.WriteAPI.WriteRecord(ctx, validLines...)
	})
}

// Ping 检查 InfluxDB 服务是否可用，仅检查服务连通性，不校验 Token/Org/Bucket 权限或数据读写能力。
func (db *InfluxDBClient) Ping(ctx *context.Context) (bool, error) {
	if db == nil || db.Client == nil {
		return false, ErrNilDB
	}
	stdCtx, err := contextValue(ctx)
	if err != nil {
		return false, err
	}
	return db.PingWithContext(stdCtx)
}

// PingWithContext 使用标准 context.Context 检查 InfluxDB 服务连通性。
func (db *InfluxDBClient) PingWithContext(ctx context.Context) (bool, error) {
	if db == nil || db.Client == nil {
		return false, ErrNilDB
	}
	if ctx == nil {
		return false, ErrNilContext
	}
	opCtx, finish, err := db.beginOp(ctx)
	if err != nil {
		return false, err
	}
	defer finish()
	pingCtx, cancel := db.withTimeout(opCtx)
	defer cancel()
	return db.Client.Ping(pingCtx)
}

// Close 关闭客户端并释放空闲连接，可重复调用；即使 Client 为空也会释放底层 httpClient。
// Close 获取写锁，等待所有在途 Query/Write/Ping 操作结束后才设置 closed 并释放资源，
// 因此 Close 返回后不会再有使用底层客户端的操作，后续业务调用返回 ErrClientClosed。
func (db *InfluxDBClient) Close() error {
	if db == nil {
		return ErrNilDB
	}
	db.closeOnce.Do(func() {
		db.stateMu.Lock()
		db.closed = true
		cancels := make([]context.CancelFunc, 0, len(db.opCancels))
		for op := range db.opCancels {
			cancels = append(cancels, op.cancel)
		}
		db.stateMu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		db.opWG.Wait()
		if db.httpClient != nil {
			db.httpClient.CloseIdleConnections()
		}
		if db.Client != nil {
			db.Client.Close()
		}
	})
	if db.Client == nil {
		return ErrNilDB
	}
	return nil
}
