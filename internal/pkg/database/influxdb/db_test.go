package influxdb

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	influxdb2 "github.com/influxdata/influxdb-client-go/v2"
	"github.com/influxdata/influxdb-client-go/v2/api"
	apihttp "github.com/influxdata/influxdb-client-go/v2/api/http"
	"github.com/influxdata/influxdb-client-go/v2/api/write"
	"google.golang.org/protobuf/types/known/durationpb"
)

type fakeQueryAPI struct {
	api.QueryAPI
	queryFn           func(context.Context, string) (*api.QueryTableResult, error)
	queryWithParamsFn func(context.Context, string, any) (*api.QueryTableResult, error)
	queryCalls        int
	paramCalls        int
	lastQuery         string
	lastParam         any
	lastCtx           context.Context
}

func (f *fakeQueryAPI) Query(ctx context.Context, query string) (*api.QueryTableResult, error) {
	f.queryCalls++
	f.lastCtx = ctx
	f.lastQuery = query
	if f.queryFn != nil {
		return f.queryFn(ctx, query)
	}
	return nil, nil
}

func (f *fakeQueryAPI) QueryWithParams(ctx context.Context, query string, params any) (*api.QueryTableResult, error) {
	f.paramCalls++
	f.lastCtx = ctx
	f.lastQuery = query
	f.lastParam = params
	if f.queryWithParamsFn != nil {
		return f.queryWithParamsFn(ctx, query, params)
	}
	return nil, nil
}

type fakeWriteAPI struct {
	api.WriteAPIBlocking
	pointErr   error
	recordErr  error
	writeFn    func(context.Context, ...*write.Point) error
	points     [][]*write.Point
	records    [][]string
	lastCtx    context.Context
	writeCalls int
	lineCalls  int
}

func (f *fakeWriteAPI) WritePoint(ctx context.Context, points ...*write.Point) error {
	f.writeCalls++
	f.lastCtx = ctx
	f.points = append(f.points, points)
	if f.writeFn != nil {
		return f.writeFn(ctx, points...)
	}
	return f.pointErr
}

func (f *fakeWriteAPI) WriteRecord(ctx context.Context, lines ...string) error {
	f.lineCalls++
	f.lastCtx = ctx
	f.records = append(f.records, lines)
	return f.recordErr
}

type fakeInfluxClient struct {
	influxdb2.Client
	pingFn      func(context.Context) (bool, error)
	closeFn     func()
	queryAPI    api.QueryAPI
	queryAPIOrg string
	queryAPIs   int
	pingCalls   int
	closeCnt    int
	pingCtx     context.Context
}

func (f *fakeInfluxClient) QueryAPI(org string) api.QueryAPI {
	f.queryAPIs++
	f.queryAPIOrg = org
	return f.queryAPI
}

func (f *fakeInfluxClient) Ping(ctx context.Context) (bool, error) {
	f.pingCalls++
	f.pingCtx = ctx
	if f.pingFn != nil {
		return f.pingFn(ctx)
	}
	return false, nil
}

func (f *fakeInfluxClient) Close() {
	f.closeCnt++
	if f.closeFn != nil {
		f.closeFn()
	}
}

func buildCSV(columns, datatypes []string, rows ...[]string) string {
	var b strings.Builder
	b.WriteString("#datatype," + strings.Join(datatypes, ",") + "\n")
	groups := make([]string, len(columns))
	for i := range groups {
		groups[i] = "false"
	}
	b.WriteString("#group," + strings.Join(groups, ",") + "\n")
	defaults := make([]string, len(columns))
	b.WriteString("#default," + strings.Join(defaults, ",") + "\n")
	b.WriteString("," + strings.Join(columns, ",") + "\n")
	for _, row := range rows {
		b.WriteString("," + strings.Join(row, ",") + "\n")
	}
	return b.String()
}

func singleValueCSV(datatype, value string) string {
	return buildCSV([]string{"_measurement", "_field", "_value"}, []string{"string", "string", datatype}, []string{"m", "f", value})
}

func newTableResult(csvText string) *api.QueryTableResult {
	return api.NewQueryTableResult(io.NopCloser(strings.NewReader(csvText)))
}

type trackingReadCloser struct {
	io.Reader
	closes   int
	closeErr error
}

func (t *trackingReadCloser) Close() error {
	t.closes++
	return t.closeErr
}

func newTrackedTableResult(csvText string) (*api.QueryTableResult, *trackingReadCloser) {
	tr := &trackingReadCloser{Reader: strings.NewReader(csvText)}
	return api.NewQueryTableResult(tr), tr
}

func newTrackedTableResultWithCloseErr(csvText string, closeErr error) (*api.QueryTableResult, *trackingReadCloser) {
	tr := &trackingReadCloser{Reader: strings.NewReader(csvText), closeErr: closeErr}
	return api.NewQueryTableResult(tr), tr
}

type slowChunkReader struct {
	chunks [][]byte
	reads  int
	closes int
	slow   time.Duration
}

func (r *slowChunkReader) Read(p []byte) (int, error) {
	r.reads++
	if len(r.chunks) > 0 {
		chunk := r.chunks[0]
		r.chunks = r.chunks[1:]
		return copy(p, chunk), nil
	}
	time.Sleep(r.slow)
	return 0, io.EOF
}

func (r *slowChunkReader) Close() error {
	r.closes++
	return nil
}

type blockingStreamReader struct {
	first     []byte
	readOnce  bool
	started   chan struct{}
	startOnce sync.Once
	release   <-chan struct{}
	closes    int
}

func (r *blockingStreamReader) Read(p []byte) (int, error) {
	if !r.readOnce {
		r.readOnce = true
		return copy(p, r.first), nil
	}
	r.startOnce.Do(func() { close(r.started) })
	<-r.release
	return 0, io.EOF
}

func (r *blockingStreamReader) Close() error {
	r.closes++
	return nil
}

func newTestDB(q api.QueryAPI, w api.WriteAPIBlocking) *InfluxDBClient {
	return &InfluxDBClient{
		Config:   &InfluxDBConfig{Org: "org", Bucket: "bucket"},
		Client:   &fakeInfluxClient{},
		QueryAPI: q,
		WriteAPI: w,
	}
}

func TestNewInfluxDBClientValidation(t *testing.T) {
	if _, err := NewInfluxDBClient(nil); !errors.Is(err, ErrNilConfig) {
		t.Fatalf("nil config error = %v", err)
	}
	valid := func() *InfluxDBConfig {
		return &InfluxDBConfig{URL: "http://127.0.0.1:8086", Token: "token", Org: "org", Bucket: "bucket"}
	}
	overflowSeconds := int64(math.MaxInt64/int64(time.Second)) + 1

	cases := []struct {
		name string
		mod  func(*InfluxDBConfig)
		want error
	}{
		{"empty url", func(c *InfluxDBConfig) { c.URL = "" }, ErrEmptyURL},
		{"blank url", func(c *InfluxDBConfig) { c.URL = "   " }, ErrEmptyURL},
		{"bad parse url", func(c *InfluxDBConfig) { c.URL = "http://[::1" }, ErrInvalidURL},
		{"bad scheme", func(c *InfluxDBConfig) { c.URL = "ftp://localhost:8086" }, ErrInvalidURL},
		{"empty host", func(c *InfluxDBConfig) { c.URL = "http:///path" }, ErrInvalidURL},
		{"empty token", func(c *InfluxDBConfig) { c.Token = "" }, ErrEmptyToken},
		{"empty org", func(c *InfluxDBConfig) { c.Org = "" }, ErrEmptyOrg},
		{"empty bucket", func(c *InfluxDBConfig) { c.Bucket = "" }, ErrEmptyBucket},
		{"negative max idle", func(c *InfluxDBConfig) { c.MaxIdleConns = -1 }, ErrInvalidPoolConfig},
		{"negative max idle per host", func(c *InfluxDBConfig) { c.MaxIdleConnsPerHost = -1 }, ErrInvalidPoolConfig},
		{"negative timeout", func(c *InfluxDBConfig) { c.Timeout = durationpb.New(-time.Second) }, ErrInvalidTimeout},
		{"negative idle timeout", func(c *InfluxDBConfig) { c.IdleConnTimeout = durationpb.New(-time.Second) }, ErrInvalidTimeout},
		{"negative dial timeout", func(c *InfluxDBConfig) { c.DialTimeout = durationpb.New(-time.Second) }, ErrInvalidTimeout},
		{"invalid duration", func(c *InfluxDBConfig) { c.Timeout = &durationpb.Duration{Seconds: 1, Nanos: -1} }, ErrInvalidTimeout},
		{"invalid idle duration", func(c *InfluxDBConfig) { c.IdleConnTimeout = &durationpb.Duration{Seconds: 1, Nanos: -1} }, ErrInvalidTimeout},
		{"invalid dial duration", func(c *InfluxDBConfig) { c.DialTimeout = &durationpb.Duration{Seconds: 1, Nanos: -1} }, ErrInvalidTimeout},
		{"timeout positive overflow", func(c *InfluxDBConfig) { c.Timeout = &durationpb.Duration{Seconds: overflowSeconds} }, ErrInvalidTimeout},
		{"timeout negative overflow", func(c *InfluxDBConfig) { c.Timeout = &durationpb.Duration{Seconds: -overflowSeconds} }, ErrInvalidTimeout},
		{"idle timeout positive overflow", func(c *InfluxDBConfig) { c.IdleConnTimeout = &durationpb.Duration{Seconds: overflowSeconds} }, ErrInvalidTimeout},
		{"dial timeout negative overflow", func(c *InfluxDBConfig) { c.DialTimeout = &durationpb.Duration{Seconds: -overflowSeconds} }, ErrInvalidTimeout},
		{"huge max seconds", func(c *InfluxDBConfig) { c.Timeout = &durationpb.Duration{Seconds: math.MaxInt64} }, ErrInvalidTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid()
			tc.mod(cfg)
			if _, err := NewInfluxDBClient(cfg); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func rawInfluxTransport(t *testing.T, rt http.RoundTripper) *http.Transport {
	t.Helper()
	if tracked, ok := rt.(*trackedTransport); ok {
		rt = tracked.base
	}
	tr, ok := rt.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T", rt)
	}
	return tr
}

func TestNewInfluxDBClientConfigAndTransport(t *testing.T) {
	conf := &InfluxDBConfig{
		URL:                 "  https://127.0.0.1:8086  ",
		Token:               "token",
		Org:                 "org",
		Bucket:              "bucket",
		Timeout:             durationpb.New(3 * time.Second),
		IdleConnTimeout:     durationpb.New(4 * time.Second),
		DialTimeout:         durationpb.New(5 * time.Second),
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 5,
		InsecureSkipVerify:  true,
		UseGZip:             true,
	}
	db, err := NewInfluxDBClient(conf)
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	if db.Config == conf {
		t.Fatal("config should be copied")
	}
	if db.Config.Timeout == conf.Timeout || db.Config.IdleConnTimeout == conf.IdleConnTimeout || db.Config.DialTimeout == conf.DialTimeout {
		t.Fatal("duration config pointers should be deeply copied")
	}
	if db.Config.Timeout.AsDuration() != 3*time.Second || db.Config.IdleConnTimeout.AsDuration() != 4*time.Second || db.Config.DialTimeout.AsDuration() != 5*time.Second {
		t.Fatalf("duration config = %+v", db.Config)
	}
	conf.Timeout = durationpb.New(99 * time.Second)
	if db.Config.Timeout.AsDuration() != 3*time.Second {
		t.Fatalf("config mutated after copy: %v", db.Config.Timeout.AsDuration())
	}
	if db.Config.URL != "https://127.0.0.1:8086" || db.Config.ApplicationName != defaultApplicationName {
		t.Fatalf("config = %+v", db.Config)
	}
	if db.Config.MaxIdleConns != 10 || db.Config.MaxIdleConnsPerHost != 5 {
		t.Fatalf("effective pool config = %+v", db.Config)
	}
	if conf.ApplicationName != "" || conf.URL != "  https://127.0.0.1:8086  " {
		t.Fatalf("origin config mutated: %+v", conf)
	}
	if db.Client == nil || db.QueryAPI == nil || db.WriteAPI == nil || db.httpClient == nil {
		t.Fatalf("client fields incomplete: %+v", db)
	}
	if db.Client.ServerURL() != "https://127.0.0.1:8086" {
		t.Fatalf("server url = %q", db.Client.ServerURL())
	}
	opts := db.Client.Options()
	if opts.ApplicationName() != defaultApplicationName || !opts.UseGZip() {
		t.Fatalf("options app=%q gzip=%v", opts.ApplicationName(), opts.UseGZip())
	}
	if opts.HTTPClient() != db.httpClient {
		t.Fatal("options does not use configured http client")
	}
	if opts.HTTPOptions().OwnHTTPClient() {
		t.Fatal("http client should not be owned by influxdb client")
	}
	tr := rawInfluxTransport(t, db.httpClient.Transport)
	if tr.Proxy == nil || tr.DialContext == nil || tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("transport = %+v", tr)
	}
	if tr.MaxIdleConns != 10 || tr.MaxIdleConnsPerHost != 5 || tr.IdleConnTimeout != 4*time.Second {
		t.Fatalf("transport pool = %+v", tr)
	}
	if tr.TLSHandshakeTimeout != 10*time.Second || tr.ExpectContinueTimeout != time.Second || !tr.ForceAttemptHTTP2 {
		t.Fatalf("transport defaults = tls=%v expect=%v h2=%v", tr.TLSHandshakeTimeout, tr.ExpectContinueTimeout, tr.ForceAttemptHTTP2)
	}
	if tr.ResponseHeaderTimeout != 3*time.Second {
		t.Fatalf("response header timeout = %v", tr.ResponseHeaderTimeout)
	}
	if db.httpClient.Timeout != 0 {
		t.Fatalf("client timeout should be disabled, got %v", db.httpClient.Timeout)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	custom, err := NewInfluxDBClient(&InfluxDBConfig{
		URL:             "HTTP://localhost:8086",
		Token:           "token",
		Org:             "org",
		Bucket:          "bucket",
		ApplicationName: "custom-app",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient(custom) error = %v", err)
	}
	if custom.Config.ApplicationName != "custom-app" || custom.Client.Options().ApplicationName() != "custom-app" {
		t.Fatalf("custom app name = %q", custom.Client.Options().ApplicationName())
	}
	if custom.Config.Timeout == nil || custom.Config.Timeout.AsDuration() != defaultTimeout ||
		custom.Config.IdleConnTimeout == nil || custom.Config.IdleConnTimeout.AsDuration() != defaultIdleConnTimeout ||
		custom.Config.DialTimeout == nil || custom.Config.DialTimeout.AsDuration() != defaultDialTimeout ||
		custom.Config.MaxIdleConns != defaultMaxIdleConns || custom.Config.MaxIdleConnsPerHost != defaultMaxIdleConnsPerHost ||
		custom.httpClient.Timeout != 0 {
		t.Fatalf("default timeout config = %+v client=%v", custom.Config, custom.httpClient.Timeout)
	}
	customTransport := rawInfluxTransport(t, custom.httpClient.Transport)
	if customTransport.ResponseHeaderTimeout != defaultTimeout {
		t.Fatalf("default response header timeout = %v", customTransport.ResponseHeaderTimeout)
	}
	if customTransport.MaxIdleConns != defaultMaxIdleConns ||
		customTransport.MaxIdleConnsPerHost != defaultMaxIdleConnsPerHost ||
		customTransport.IdleConnTimeout != defaultIdleConnTimeout ||
		customTransport.TLSHandshakeTimeout != defaultTLSHandshakeTimeout ||
		customTransport.ExpectContinueTimeout != defaultExpectContinueTimeout ||
		!customTransport.ForceAttemptHTTP2 {
		t.Fatalf("custom transport defaults = %+v", customTransport)
	}
	if err := custom.Close(); err != nil {
		t.Fatalf("custom Close() error = %v", err)
	}

	zeroTimeout, err := NewInfluxDBClient(&InfluxDBConfig{
		URL: "http://localhost:8086", Token: "token", Org: "org", Bucket: "bucket",
		Timeout: durationpb.New(0), IdleConnTimeout: durationpb.New(0), DialTimeout: durationpb.New(0),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient(zero duration) error = %v", err)
	}
	zeroTransport := rawInfluxTransport(t, zeroTimeout.httpClient.Transport)
	if zeroTimeout.httpClient.Timeout != 0 || zeroTransport.IdleConnTimeout != 0 ||
		zeroTransport.ResponseHeaderTimeout != 0 ||
		zeroTimeout.Config.Timeout == nil || zeroTimeout.Config.Timeout.AsDuration() != 0 ||
		zeroTimeout.Config.IdleConnTimeout.AsDuration() != 0 || zeroTimeout.Config.DialTimeout.AsDuration() != 0 {
		t.Fatalf("explicit zero duration override lost: timeout=%v idle=%v rht=%v cfg=%+v",
			zeroTimeout.httpClient.Timeout, zeroTransport.IdleConnTimeout, zeroTransport.ResponseHeaderTimeout, zeroTimeout.Config)
	}
	if err := zeroTimeout.Close(); err != nil {
		t.Fatalf("zeroTimeout Close() error = %v", err)
	}
}

func TestInfluxDBConfigJSONTags(t *testing.T) {
	raw, err := jsonMarshal(&InfluxDBConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		`"url"`, `"token"`, `"org"`, `"bucket"`, `"timeout"`, `"idle_conn_timeout"`,
		`"dial_timeout"`, `"max_idle_conns"`, `"max_idle_conns_per_host"`,
		`"insecure_skip_verify"`, `"application_name"`, `"use_gzip"`, `"write_options"`,
	} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("json %s missing key %s", raw, key)
		}
	}
}

func jsonMarshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

type QueryParamsEmbeddedValue struct {
	Base int
}

type QueryParamsEmbeddedPtr struct {
	PtrVal int
}

type queryParamsMixed struct {
	QueryParamsEmbeddedValue
	*QueryParamsEmbeddedPtr
	A      int       `json:"a"`
	When   time.Time `json:"when"`
	Ptr    *int      `json:"ptr"`
	hidden chan int
	secret chan int
}

type QueryParamsBadEmbed struct {
	Bad chan int
}

type queryParamsEmbeddedOnly struct {
	QueryParamsEmbeddedValue
}

type queryParamsEmbeddedPtrOnly struct {
	*QueryParamsEmbeddedPtr
}

type queryParamsBad struct {
	QueryParamsBadEmbed
	X []int
}

type queryParamsBadLeaf struct {
	X chan int
}

type hiddenParamsGood struct {
	Good int
}

type hiddenParamsBad struct {
	Bad chan int
}

type queryParamsHiddenGood struct {
	hiddenParamsGood
}

type queryParamsHiddenBad struct {
	hiddenParamsBad
}

type hiddenChanParams struct {
	hidden chan int
}

type hiddenIntParams struct {
	hidden int
}

type hiddenFloatParams struct {
	hidden float64
}

type hiddenAnyParams struct {
	hidden any
}

type paramKey string

type ptrFieldParams struct {
	P *int
}

type nestedPtrFieldParams struct {
	PP **int
}

type anyFieldParams struct {
	A any
}

type nanFieldParams struct {
	F float64
}

type nanPtrFieldParams struct {
	F *float64
}

func TestValidQueryParams(t *testing.T) {
	type params struct{ A int }
	var nilPtr *params
	var nilMap map[string]any
	x := 5
	nilPtrInt := (*int)(nil)
	nilMapNested := map[string]any(nil)
	nilSlice := []int(nil)
	mixed := queryParamsMixed{
		QueryParamsEmbeddedValue: QueryParamsEmbeddedValue{Base: 1},
		QueryParamsEmbeddedPtr:   &QueryParamsEmbeddedPtr{PtrVal: 2},
		A:                        3,
		When:                     time.Now(),
		Ptr:                      &x,
		hidden:                   make(chan int),
		secret:                   make(chan int),
	}
	badEmbed := queryParamsMixed{
		hidden: make(chan int),
	}
	validPtrMap := map[string]any{"a": 1}
	nan := math.NaN()
	inf := math.Inf(1)
	ptrInt := 7
	doublePtr := &ptrInt
	cases := []struct {
		name  string
		value any
		want  bool
	}{
		{"nil", nil, true},
		{"map", map[string]any{"a": 1}, true},
		{"named map string key", map[string]int{"a": 1}, true},
		{"named string key", map[paramKey]any{"a": 1}, true},
		{"pointer map", &validPtrMap, true},
		{"map pointer value", map[string]any{"a": &x}, false},
		{"map time value", map[string]any{"t": time.Now()}, true},
		{"map NaN", map[string]any{"a": nan}, false},
		{"map +Inf", map[string]any{"a": inf}, false},
		{"map nil value", map[string]any{"a": nil}, false},
		{"map typed nil pointer", map[string]any{"a": nilPtrInt}, false},
		{"map typed nil map", map[string]any{"a": nilMapNested}, false},
		{"map nil slice", map[string]any{"a": nilSlice}, false},
		{"map slice", map[string]any{"a": []int{1}}, false},
		{"map channel", map[string]any{"a": make(chan int)}, false},
		{"map nested map", map[string]any{"a": map[string]any{"b": 1}}, false},
		{"nil typed map", nilMap, false},
		{"struct", params{}, true},
		{"pointer struct", &params{}, true},
		{"nil pointer", nilPtr, false},
		{"nil pointer chain", &nilPtr, false},
		{"embedded value struct rejected upstream", queryParamsEmbeddedOnly{QueryParamsEmbeddedValue{Base: 1}}, false},
		{"embedded pointer struct rejected upstream", queryParamsEmbeddedPtrOnly{&QueryParamsEmbeddedPtr{PtrVal: 2}}, false},
		{"mixed embedded with unexported chan", mixed, false},
		{"mixed embedded ptr nil", badEmbed, false},
		{"embedded with invalid slice field rejected", queryParamsBad{X: []int{1}}, false},
		{"bad leaf", queryParamsBadLeaf{X: make(chan int)}, false},
		{"embedded unexported struct rejected", queryParamsHiddenGood{}, false},
		{"embedded unexported invalid struct rejected", queryParamsHiddenBad{}, false},
		{"hidden struct field valid", hiddenParamsGood{}, true},
		{"unexported chan field", hiddenChanParams{hidden: make(chan int)}, false},
		{"unexported int field", hiddenIntParams{hidden: 1}, true},
		{"unexported NaN field", hiddenFloatParams{hidden: nan}, false},
		{"unexported float field", hiddenFloatParams{hidden: 1.5}, true},
		{"unexported nil any field", hiddenAnyParams{}, false},
		{"unexported chan nil field", hiddenChanParams{}, false},
		{"struct nil pointer field", ptrFieldParams{}, true},
		{"struct pointer field", ptrFieldParams{P: &x}, true},
		{"struct pointer ptr field", nestedPtrFieldParams{PP: &doublePtr}, false},
		{"struct any int", anyFieldParams{A: 1}, true},
		{"struct any nil", anyFieldParams{}, false},
		{"struct any ptr", anyFieldParams{A: &x}, false},
		{"struct any NaN", anyFieldParams{A: nan}, false},
		{"struct NaN", nanFieldParams{F: nan}, false},
		{"struct +Inf", nanFieldParams{F: inf}, false},
		{"struct pointer NaN", nanPtrFieldParams{F: &nan}, false},
		{"struct pointer float", nanPtrFieldParams{F: new(float64)}, true},
		{"int", 1, false},
		{"string", "x", false},
		{"map int key", map[int]any{1: 1}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validQueryParams(tc.value); got != tc.want {
				t.Fatalf("validQueryParams(%#v) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
	if validQueryParamValue(reflect.Value{}) {
		t.Fatal("zero reflect.Value should be invalid")
	}
}

func TestQueryValidation(t *testing.T) {
	ctx := context.Background()
	var dest []map[string]any

	var nilDB *InfluxDBClient
	if err := nilDB.Query(&ctx, &dest, "from(bucket:\"b\")"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil receiver error = %v", err)
	}
	if err := (&InfluxDBClient{}).Query(&ctx, &dest, "from()"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil client error = %v", err)
	}
	if err := (&InfluxDBClient{Client: &fakeInfluxClient{}}).Query(&ctx, &dest, "from()"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil query api error = %v", err)
	}

	q := &fakeQueryAPI{}
	db := newTestDB(q, &fakeWriteAPI{})
	if err := db.Query(nil, &dest, "from()"); !errors.Is(err, ErrNilContext) {
		t.Fatalf("nil ctx error = %v", err)
	}
	var nilCtx context.Context
	if err := db.Query(&nilCtx, &dest, "from()"); !errors.Is(err, ErrNilContext) {
		t.Fatalf("nil *ctx error = %v", err)
	}
	if err := db.Query(&ctx, &dest, ""); !errors.Is(err, ErrEmptySQL) {
		t.Fatalf("empty flux error = %v", err)
	}
	if err := db.Query(&ctx, &dest, "  \n\t "); !errors.Is(err, ErrEmptySQL) {
		t.Fatalf("blank flux error = %v", err)
	}
	if err := db.Query(&ctx, nil, "from()"); !errors.Is(err, ErrNilDestination) {
		t.Fatalf("nil dest error = %v", err)
	}
	if err := db.Query(&ctx, dest, "from()"); !errors.Is(err, ErrNilDestination) {
		t.Fatalf("non ptr dest error = %v", err)
	}
	var nilDest *[]map[string]any
	if err := db.Query(&ctx, nilDest, "from()"); !errors.Is(err, ErrNilDestination) {
		t.Fatalf("nil ptr dest error = %v", err)
	}
	if err := db.Query(&ctx, &dest, "from()", map[string]any{}, map[string]any{}); !errors.Is(err, ErrInvalidQueryParams) {
		t.Fatalf("too many params error = %v", err)
	}
	if err := db.Query(&ctx, &dest, "from()", 123); !errors.Is(err, ErrInvalidQueryParams) {
		t.Fatalf("invalid param error = %v", err)
	}
	if q.queryCalls != 0 || q.paramCalls != 0 {
		t.Fatalf("query api should not be called: query=%d params=%d", q.queryCalls, q.paramCalls)
	}
}

func TestQueryParameterAndErrorPropagation(t *testing.T) {
	ctx := context.Background()
	csv := buildCSV([]string{"_value"}, []string{"long"}, []string{"7"})
	serverErr := errors.New("query failed")
	q := &fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(csv), nil
		},
		queryWithParamsFn: func(context.Context, string, any) (*api.QueryTableResult, error) {
			return newTableResult(csv), nil
		},
	}
	db := newTestDB(q, &fakeWriteAPI{})
	var n int64
	if err := db.Query(&ctx, &n, "from(bucket:\"b\")"); err != nil || n != 7 {
		t.Fatalf("Query() n=%d err=%v", n, err)
	}
	if q.queryCalls != 1 || q.lastQuery != "from(bucket:\"b\")" || q.lastCtx == nil {
		t.Fatalf("Query call info = %+v", q)
	}

	type p struct{ X int }
	params := map[string]any{"x": 1}
	if err := db.Query(&ctx, &n, "from()", params); err != nil || q.lastParam == nil {
		t.Fatalf("QueryWithParams map error = %v", err)
	}
	if err := db.Query(&ctx, &n, "from()", p{X: 2}); err != nil {
		t.Fatalf("QueryWithParams struct error = %v", err)
	}
	if err := db.Query(&ctx, &n, "from()", &p{X: 3}); err != nil {
		t.Fatalf("QueryWithParams pointer struct error = %v", err)
	}
	if err := db.Query(&ctx, &n, "from()", nil); err != nil {
		t.Fatalf("QueryWithParams nil error = %v", err)
	}
	if q.paramCalls != 4 {
		t.Fatalf("param calls = %d", q.paramCalls)
	}

	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return nil, serverErr }
	if err := db.Query(&ctx, &n, "from()"); !errors.Is(err, serverErr) {
		t.Fatalf("Query error = %v", err)
	}
	q.queryWithParamsFn = func(context.Context, string, any) (*api.QueryTableResult, error) { return nil, serverErr }
	if err := db.Query(&ctx, &n, "from()", params); !errors.Is(err, serverErr) {
		t.Fatalf("QueryWithParams error = %v", err)
	}
}

func TestQueryNilResultAndStreamError(t *testing.T) {
	ctx := context.Background()
	q := &fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return nil, nil
		},
	}
	db := newTestDB(q, &fakeWriteAPI{})
	var slice []int64
	if err := db.Query(&ctx, &slice, "from()"); err != nil {
		t.Fatalf("nil result error = %v", err)
	}
	if slice == nil || len(slice) != 0 {
		t.Fatalf("nil result slice = %#v", slice)
	}

	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) {
		return newTableResult("a,b\n"), nil
	}
	var n int64
	if err := db.Query(&ctx, &n, "from()"); err == nil {
		t.Fatal("expected stream error")
	}
}

func TestQuerySqlUsesBackgroundContext(t *testing.T) {
	q := &fakeQueryAPI{
		queryFn: func(ctx context.Context, _ string) (*api.QueryTableResult, error) {
			if ctx == nil || ctx.Err() != nil {
				return nil, errors.New("bad context")
			}
			return newTableResult(singleValueCSV("string", "ok")), nil
		},
	}
	db := newTestDB(q, &fakeWriteAPI{})
	var got string
	if err := db.QuerySql(&got, "from()"); err != nil || got != "ok" {
		t.Fatalf("QuerySql() got=%q err=%v", got, err)
	}
	stdCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got = ""
	if err := db.QueryWithContext(stdCtx, &got, "from()"); err != nil || got != "ok" {
		t.Fatalf("QueryWithContext() got=%q err=%v", got, err)
	}
	got = ""
	if err := db.QuerySqlContext(stdCtx, &got, "from()"); err != nil || got != "ok" {
		t.Fatalf("QuerySqlContext() got=%q err=%v", got, err)
	}
	if err := db.QueryWithContext(nil, &got, "from()"); !errors.Is(err, ErrNilContext) {
		t.Fatalf("QueryWithContext(nil) error = %v", err)
	}
	var nilDB *InfluxDBClient
	if err := nilDB.QueryWithContext(stdCtx, &got, "from()"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil QueryWithContext() error = %v", err)
	}
}

type rowStruct struct {
	Time        time.Time
	Measurement string
	Field       string
	Value       float64
	First       string `influx:"col" json:"j1"`
	Second      string `json:"col"`
	Col         string
	Third       string `json:"jsonkey"`
	JsonKey     string
	Count       int `json:"count,omitempty"`
	NameOnly    string
	Special     string `influx:"special"`
	Any         any    `json:"any"`
	Missing     int
	Ignored     string `influx:"-" json:"-"`
	Omit        string `json:",omitempty"`
	secret      string
}

type EmbeddedBase struct {
	Base   string `influx:"base_val"`
	Shared string `json:"shared"`
}

type EmbeddedNext struct {
	PtrValue int64 `sql:"ptr_val"`
}

type embeddedTarget struct {
	EmbeddedBase
	*EmbeddedNext
	SQLField  string `sql:"sql_col"`
	JSONField string `json:"json_col"`
	Prio      string `influx:"prio_col" json:"col" sql:"col"`
	Col       string
}

type priorityAll struct {
	Influx string `influx:"col"`
	JSON   string `json:"col"`
	SQL    string `sql:"col"`
	Col    string
}

type priorityJSON struct {
	JSON string `json:"col"`
	SQL  string `sql:"col"`
	Col  string
}

type prioritySQL struct {
	SQL string `sql:"col"`
	Col string
}

type excludedFields struct {
	InfluxExcluded string `influx:"-"`
	JSONExcluded   string `json:"-"`
	SQLExcluded    string `sql:"-"`
	MixedExcluded  string `influx:"mixed" json:"-"`
}

type dashNameFields struct {
	DashName   string `json:"-name"`
	DashOption string `json:"-,omitempty"`
}

type namedRowMap map[string]any
type namedRowMaps []namedRowMap

type smallPtrRow struct {
	Value int8
}

type hiddenBase struct {
	HiddenBase string `influx:"hidden_base"`
}

type hiddenPtrBase struct {
	HiddenPtr string `influx:"hidden_ptr"`
}

type hiddenEmbedRow struct {
	hiddenBase
	*hiddenPtrBase
	Visible string `influx:"visible"`
}

type CyclicA struct {
	*CyclicB
}

type CyclicB struct {
	*CyclicA
}

func TestQueryMapDestinationAndStructMapping(t *testing.T) {
	ctx := context.Background()
	csv := buildCSV(
		[]string{"_time", "_measurement", "_field", "_value", "col", "jsonkey", "count", "nameonly", "special", "any", "secret"},
		[]string{"dateTime:RFC3339", "string", "string", "double", "string", "string", "long", "string", "string", "string", "string"},
		[]string{"2024-01-02T03:04:05Z", "cpu", "usage", "12.5", "influx-first", "json-third", "7", "field-name", "special-value", "anything", "hidden"},
		[]string{"2024-01-02T03:04:06Z", "cpu", "usage", "13.5", "second", "second-json", "8", "second-name", "second-special", "any2", "hidden2"},
	)
	q := &fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(csv), nil
		},
	}
	db := newTestDB(q, &fakeWriteAPI{})

	var items []rowStruct
	if err := db.Query(&ctx, &items, "from()"); err != nil {
		t.Fatalf("Query items error = %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items len = %d", len(items))
	}
	first := items[0]
	wantTime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if !first.Time.Equal(wantTime) || first.Measurement != "cpu" || first.Field != "usage" || first.Value != 12.5 {
		t.Fatalf("common fields = %+v", first)
	}
	if first.First != "influx-first" || first.Second != "" || first.Col != "" {
		t.Fatalf("influx priority = %+v", first)
	}
	if first.Third != "json-third" || first.JsonKey != "" {
		t.Fatalf("json priority = %+v", first)
	}
	if first.Count != 7 || first.NameOnly != "field-name" || first.Special != "special-value" {
		t.Fatalf("tags/names = %+v", first)
	}
	if first.Any != "anything" || first.Missing != 0 || first.Ignored != "" || first.Omit != "" || first.secret != "" {
		t.Fatalf("other fields = %+v", first)
	}
	if items[1].Value != 13.5 || items[1].Time.Equal(wantTime) {
		t.Fatalf("second item = %+v", items[1])
	}

	var single rowStruct
	if err := db.Query(&ctx, &single, "from()"); err != nil || single.First != "influx-first" {
		t.Fatalf("Query single struct = %+v, err=%v", single, err)
	}
	var maps []map[string]any
	if err := db.Query(&ctx, &maps, "from()"); err != nil || len(maps) != 2 || maps[0]["_field"] != "usage" {
		t.Fatalf("Query []map = %#v, err=%v", maps, err)
	}
	var singleMap map[string]any
	if err := db.Query(&ctx, &singleMap, "from()"); err != nil || singleMap["_measurement"] != "cpu" {
		t.Fatalf("Query map = %#v, err=%v", singleMap, err)
	}
}

func TestQueryMappingEmbeddedTagsPriorityAndPointers(t *testing.T) {
	ctx := context.Background()
	csv := buildCSV(
		[]string{"base_val", "shared", "ptr_val", "sql_col", "json_col", "prio_col", "col"},
		[]string{"string", "string", "long", "string", "string", "string", "string"},
		[]string{"base-1", "shared-1", "42", "sql-1", "json-1", "prio-1", "name-1"},
		[]string{"base-2", "shared-2", "", "sql-2", "json-2", "prio-2", "name-2"},
	)
	newDB := func(csvText string) *InfluxDBClient {
		q := &fakeQueryAPI{
			queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
				return newTableResult(csvText), nil
			},
		}
		return newTestDB(q, &fakeWriteAPI{})
	}
	db := newDB(csv)

	var items []embeddedTarget
	if err := db.Query(&ctx, &items, "from()"); err != nil {
		t.Fatalf("embedded query error = %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("embedded items = %d", len(items))
	}
	first := items[0]
	if first.Base != "base-1" || first.Shared != "shared-1" || first.SQLField != "sql-1" ||
		first.JSONField != "json-1" || first.Prio != "prio-1" || first.Col != "" {
		t.Fatalf("embedded first = %+v", first)
	}
	if first.EmbeddedNext == nil || first.PtrValue != 42 {
		t.Fatalf("embedded pointer = %+v", first.EmbeddedNext)
	}
	if items[1].EmbeddedNext != nil {
		t.Fatalf("second embedded pointer should be nil: %+v", items[1].EmbeddedNext)
	}

	var ptrItems []*embeddedTarget
	if err := db.Query(&ctx, &ptrItems, "from()"); err != nil {
		t.Fatalf("[]*struct query error = %v", err)
	}
	if len(ptrItems) != 2 || ptrItems[0] == nil || ptrItems[1] == nil || ptrItems[0].Base != "base-1" {
		t.Fatalf("[]*struct items = %+v", ptrItems)
	}

	var singlePtr *embeddedTarget
	if err := db.Query(&ctx, &singlePtr, "from()"); err != nil || singlePtr == nil || singlePtr.SQLField != "sql-1" {
		t.Fatalf("pointer dest = %+v err=%v", singlePtr, err)
	}
	var intPtr *int64
	if err := newDB(singleValueCSV("long", "7")).Query(&ctx, &intPtr, "from()"); err != nil || intPtr == nil || *intPtr != 7 {
		t.Fatalf("pointer basic dest = %v err=%v", intPtr, err)
	}
	emptyCSV := buildCSV(
		[]string{"base_val", "shared", "ptr_val", "sql_col", "json_col", "prio_col", "col"},
		[]string{"string", "string", "long", "string", "string", "string", "string"},
	)
	var emptyPtr *embeddedTarget
	emptyDB := newDB(emptyCSV)
	if err := emptyDB.Query(&ctx, &emptyPtr, "from()"); err != nil || emptyPtr != nil {
		t.Fatalf("empty pointer dest = %+v err=%v", emptyPtr, err)
	}
	var emptyIntPtr *int64
	if err := emptyDB.Query(&ctx, &emptyIntPtr, singleValueCSVEmpty()); err != nil || emptyIntPtr != nil {
		t.Fatalf("empty basic pointer dest = %v err=%v", emptyIntPtr, err)
	}

	// priority: influx > json > sql > field name.
	prioCSV := buildCSV([]string{"col"}, []string{"string"}, []string{"value"})
	var all priorityAll
	if err := newDB(prioCSV).Query(&ctx, &all, "from()"); err != nil || all.Influx != "value" || all.JSON != "" || all.SQL != "" || all.Col != "" {
		t.Fatalf("priority all = %+v err=%v", all, err)
	}
	var jsonPrio priorityJSON
	if err := newDB(prioCSV).Query(&ctx, &jsonPrio, "from()"); err != nil || jsonPrio.JSON != "value" || jsonPrio.SQL != "" || jsonPrio.Col != "" {
		t.Fatalf("priority json = %+v err=%v", jsonPrio, err)
	}
	var sqlPrio prioritySQL
	if err := newDB(prioCSV).Query(&ctx, &sqlPrio, "from()"); err != nil || sqlPrio.SQL != "value" || sqlPrio.Col != "" {
		t.Fatalf("priority sql = %+v err=%v", sqlPrio, err)
	}
	type namePrio struct{ Col string }
	var nameRes namePrio
	if err := newDB(prioCSV).Query(&ctx, &nameRes, "from()"); err != nil || nameRes.Col != "value" {
		t.Fatalf("priority name = %+v err=%v", nameRes, err)
	}

	// exclusions from influx/json/sql "-" tags.
	excludeCSV := buildCSV(
		[]string{"influxexcluded", "jsonexcluded", "sqlexcluded", "mixed", "col"},
		[]string{"string", "string", "string", "string", "string"},
		[]string{"a", "b", "c", "d", "e"},
	)
	var excluded excludedFields
	if err := newDB(excludeCSV).Query(&ctx, &excluded, "from()"); err != nil || excluded != (excludedFields{}) {
		t.Fatalf("excluded fields = %+v err=%v", excluded, err)
	}

	// 仅精确的 "-" 排除；"-name" 是普通名称，带逗号选项的 "-," 也不按排除处理。
	dashCSV := buildCSV(
		[]string{"-name", "-"},
		[]string{"string", "string"},
		[]string{"dash-name", "dash-option"},
	)
	var dash dashNameFields
	if err := newDB(dashCSV).Query(&ctx, &dash, "from()"); err != nil ||
		dash.DashName != "dash-name" || dash.DashOption != "dash-option" {
		t.Fatalf("dash name fields = %+v err=%v", dash, err)
	}

	// unexported value embedded struct maps exported fields; unexported pointer embed is skipped safely.
	hiddenCSV := buildCSV(
		[]string{"hidden_base", "hidden_ptr", "visible"},
		[]string{"string", "string", "string"},
		[]string{"hb", "hp", "vis"},
	)
	var hiddenRows []hiddenEmbedRow
	if err := newDB(hiddenCSV).Query(&ctx, &hiddenRows, "from()"); err != nil {
		t.Fatalf("hidden embed query error = %v", err)
	}
	if len(hiddenRows) != 1 || hiddenRows[0].HiddenBase != "hb" || hiddenRows[0].Visible != "vis" || hiddenRows[0].hiddenPtrBase != nil {
		t.Fatalf("hidden embed rows = %+v", hiddenRows)
	}

	// named map targets.
	var named namedRowMap
	if err := db.Query(&ctx, &named, "from()"); err != nil || named["base_val"] != "base-1" {
		t.Fatalf("named map = %#v err=%v", named, err)
	}
	var namedList namedRowMaps
	if err := db.Query(&ctx, &namedList, "from()"); err != nil || len(namedList) != 2 || namedList[1]["base_val"] != "base-2" {
		t.Fatalf("named map slice = %#v err=%v", namedList, err)
	}
	var emptyNamed namedRowMap
	if err := emptyDB.Query(&ctx, &emptyNamed, "from()"); err != nil || emptyNamed == nil || len(emptyNamed) != 0 {
		t.Fatalf("empty named map = %#v err=%v", emptyNamed, err)
	}

	// pointer-to-unsupported and []*struct mapping error.
	badCSV := buildCSV([]string{"_value"}, []string{"long"}, []string{"300"})
	var pc *chan int
	if err := newDB(badCSV).Query(&ctx, &pc, "from()"); err == nil || !strings.Contains(err.Error(), "unsupported destination type") {
		t.Fatalf("pointer unsupported dest error = %v", err)
	}
	var ptrRows []*smallPtrRow
	if err := newDB(badCSV).Query(&ctx, &ptrRows, "from()"); err == nil || !strings.Contains(err.Error(), "int8") {
		t.Fatalf("[]*struct overflow error = %v", err)
	}
}

func singleValueCSVEmpty() string {
	return buildCSV([]string{"_measurement", "_field", "_value"}, []string{"string", "string", "long"})
}

func TestQueryStreamingAndClosePaths(t *testing.T) {
	ctx := context.Background()

	rows := make([][]string, 0, 250)
	for i := 0; i < 250; i++ {
		rows = append(rows, []string{"m", "f", fmt.Sprintf("%d", i)})
	}
	largeCSV := buildCSV([]string{"_measurement", "_field", "_value"}, []string{"string", "string", "long"}, rows...)
	result, tr := newTrackedTableResult(largeCSV)
	q := &fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) { return result, nil },
	}
	db := newTestDB(q, &fakeWriteAPI{})
	var values []int64
	if err := db.Query(&ctx, &values, "from()"); err != nil || len(values) != 250 || values[249] != 249 {
		t.Fatalf("large query len=%d err=%v", len(values), err)
	}
	if tr.closes < 1 {
		t.Fatalf("large query closes = %d", tr.closes)
	}

	multi := buildCSV(
		[]string{"_value"}, []string{"long"},
		[]string{"1"}, []string{"2"}, []string{"3"},
	)
	result, tr = newTrackedTableResult(multi)
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }
	var first int64
	if err := db.Query(&ctx, &first, "from()"); err != nil || first != 1 {
		t.Fatalf("single first = %d err=%v", first, err)
	}
	if tr.closes < 1 {
		t.Fatalf("single closes = %d", tr.closes)
	}

	// non-nil result with non-nil error must still be closed.
	result, tr = newTrackedTableResult(multi)
	serverErr := errors.New("query failed with result")
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, serverErr }
	if err := db.Query(&ctx, &first, "from()"); !errors.Is(err, serverErr) {
		t.Fatalf("result+err = %v", err)
	}
	if tr.closes < 1 {
		t.Fatalf("result+err closes = %d", tr.closes)
	}

	// stream parse error must close result.
	result, tr = newTrackedTableResult("a,b\n")
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }
	if err := db.Query(&ctx, &first, "from()"); err == nil {
		t.Fatal("expected streaming parse error")
	}
	if tr.closes < 1 {
		t.Fatalf("parse error closes = %d", tr.closes)
	}

	// mapping error mid-stream must close result.
	result, tr = newTrackedTableResult(singleValueCSV("long", "300"))
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }
	var i8 int8
	if err := db.Query(&ctx, &i8, "from()"); err == nil {
		t.Fatal("expected mapping overflow error")
	}
	if tr.closes < 1 {
		t.Fatalf("mapping error closes = %d", tr.closes)
	}
}

func TestQueryEmptyResults(t *testing.T) {
	ctx := context.Background()
	emptyCSV := buildCSV(
		[]string{"_time", "_measurement", "_field", "_value"},
		[]string{"dateTime:RFC3339", "string", "string", "string"},
	)
	q := &fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(emptyCSV), nil
		},
	}
	db := newTestDB(q, &fakeWriteAPI{})

	var structs []rowStruct
	if err := db.Query(&ctx, &structs, "from()"); err != nil || structs == nil || len(structs) != 0 {
		t.Fatalf("empty structs = %#v err=%v", structs, err)
	}
	var stringsSlice []string
	if err := db.Query(&ctx, &stringsSlice, "from()"); err != nil || stringsSlice == nil || len(stringsSlice) != 0 {
		t.Fatalf("empty []string = %#v err=%v", stringsSlice, err)
	}
	var mapsSlice []map[string]any
	if err := db.Query(&ctx, &mapsSlice, "from()"); err != nil || mapsSlice == nil || len(mapsSlice) != 0 {
		t.Fatalf("empty []map = %#v err=%v", mapsSlice, err)
	}
	var singleStruct rowStruct
	singleStruct.Value = 9
	if err := db.Query(&ctx, &singleStruct, "from()"); err != nil || singleStruct.Value != 0 {
		t.Fatalf("empty struct = %+v err=%v", singleStruct, err)
	}
	var singleMap map[string]any
	singleMap = map[string]any{"old": 1}
	if err := db.Query(&ctx, &singleMap, "from()"); err != nil || singleMap == nil || len(singleMap) != 0 {
		t.Fatalf("empty map = %#v err=%v", singleMap, err)
	}
	var singleString string
	singleString = "old"
	if err := db.Query(&ctx, &singleString, "from()"); err != nil || singleString != "" {
		t.Fatalf("empty basic = %q err=%v", singleString, err)
	}
}

func TestQueryBasicTypes(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		datatype string
		value    string
		run      func(t *testing.T, db *InfluxDBClient)
	}{
		{
			name: "string", datatype: "string", value: "hello",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v string
				if err := db.Query(&ctx, &v, "from()"); err != nil || v != "hello" {
					t.Fatalf("string v=%q err=%v", v, err)
				}
				var vs []string
				if err := db.Query(&ctx, &vs, "from()"); err != nil || len(vs) != 1 || vs[0] != "hello" {
					t.Fatalf("[]string = %#v err=%v", vs, err)
				}
			},
		},
		{
			name: "bool", datatype: "boolean", value: "true",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v bool
				if err := db.Query(&ctx, &v, "from()"); err != nil || !v {
					t.Fatalf("bool v=%v err=%v", v, err)
				}
			},
		},
		{
			name: "long", datatype: "long", value: "42",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v int64
				if err := db.Query(&ctx, &v, "from()"); err != nil || v != 42 {
					t.Fatalf("int64 v=%d err=%v", v, err)
				}
				var vi int
				if err := db.Query(&ctx, &vi, "from()"); err != nil || vi != 42 {
					t.Fatalf("int v=%d err=%v", vi, err)
				}
				type item struct{ Value int32 }
				var si []item
				if err := db.Query(&ctx, &si, "from()"); err != nil || len(si) != 1 || si[0].Value != 42 {
					t.Fatalf("struct int32 = %#v err=%v", si, err)
				}
			},
		},
		{
			name: "unsigned long", datatype: "unsignedLong", value: "42",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v uint64
				if err := db.Query(&ctx, &v, "from()"); err != nil || v != 42 {
					t.Fatalf("uint64 v=%d err=%v", v, err)
				}
			},
		},
		{
			name: "double", datatype: "double", value: "3.5",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v float64
				if err := db.Query(&ctx, &v, "from()"); err != nil || v != 3.5 {
					t.Fatalf("float64 v=%v err=%v", v, err)
				}
				var f32 float32
				if err := db.Query(&ctx, &f32, "from()"); err != nil || f32 != 3.5 {
					t.Fatalf("float32 v=%v err=%v", f32, err)
				}
			},
		},
		{
			name: "time", datatype: "dateTime:RFC3339", value: "2024-01-02T03:04:05Z",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v time.Time
				if err := db.Query(&ctx, &v, "from()"); err != nil || v.Year() != 2024 {
					t.Fatalf("time v=%v err=%v", v, err)
				}
			},
		},
		{
			name: "bytes", datatype: "base64Binary", value: "aGk=",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v []byte
				if err := db.Query(&ctx, &v, "from()"); err != nil || string(v) != "hi" {
					t.Fatalf("bytes v=%q err=%v", v, err)
				}
			},
		},
		{
			name: "scanner", datatype: "string", value: "hi",
			run: func(t *testing.T, db *InfluxDBClient) {
				var v testScanner
				if err := db.Query(&ctx, &v, "from()"); err != nil || v.Value != "HI" {
					t.Fatalf("scanner v=%+v err=%v", v, err)
				}
				var vs []testScanner
				if err := db.Query(&ctx, &vs, "from()"); err != nil || len(vs) != 1 || vs[0].Value != "HI" {
					t.Fatalf("scanner slice = %#v err=%v", vs, err)
				}
			},
		},
		{
			name: "nil value", datatype: "string", value: "",
			run: func(t *testing.T, db *InfluxDBClient) {
				type item struct{ Value *int }
				var si []item
				if err := db.Query(&ctx, &si, "from()"); err != nil {
					t.Fatalf("nil value struct error = %v", err)
				}
				var v string
				if err := db.Query(&ctx, &v, "from()"); err != nil || v != "" {
					t.Fatalf("nil value string = %q err=%v", v, err)
				}
				var missing int64
				missing = 5
				if err := db.Query(&ctx, &missing, "from()"); err != nil || missing != 0 {
					// _value exists but is nil; zero value expected.
					t.Fatalf("nil value int = %d err=%v", missing, err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &fakeQueryAPI{
				queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
					return newTableResult(singleValueCSV(tc.datatype, tc.value)), nil
				},
			}
			db := newTestDB(q, &fakeWriteAPI{})
			tc.run(t, db)
		})
	}
}

func TestQueryMappingErrors(t *testing.T) {
	ctx := context.Background()
	debugErr := func(csv string, dest any) error {
		q := &fakeQueryAPI{
			queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
				return newTableResult(csv), nil
			},
		}
		return newTestDB(q, &fakeWriteAPI{}).Query(&ctx, dest, "from()")
	}

	var i8 int8
	err := debugErr(singleValueCSV("long", "300"), &i8)
	if err == nil || !strings.Contains(err.Error(), "_value") || !strings.Contains(err.Error(), "int8") {
		t.Fatalf("overflow error = %v", err)
	}
	var i8s []int8
	err = debugErr(singleValueCSV("long", "300"), &i8s)
	if err == nil || !strings.Contains(err.Error(), "_value") || !strings.Contains(err.Error(), "int8") {
		t.Fatalf("slice overflow error = %v", err)
	}
	type itemWithI8 struct{ Value int8 }
	var structItems []itemWithI8
	err = debugErr(singleValueCSV("long", "300"), &structItems)
	if err == nil || !strings.Contains(err.Error(), "_value") || !strings.Contains(err.Error(), "int8") {
		t.Fatalf("struct slice overflow error = %v", err)
	}
	var u8 uint8
	err = debugErr(singleValueCSV("long", "-1"), &u8)
	if err == nil || !strings.Contains(err.Error(), "int8") && !strings.Contains(err.Error(), "uint8") {
		t.Fatalf("negative uint error = %v", err)
	}
	err = debugErr(singleValueCSV("double", "1e40"), &f32Holder{})
	if err == nil || !strings.Contains(err.Error(), "float32") {
		t.Fatalf("float overflow error = %v", err)
	}
	err = debugErr(singleValueCSV("long", "1"), &badScanner{})
	if err == nil || !strings.Contains(err.Error(), "scan failed") {
		t.Fatalf("scanner error = %v", err)
	}
	var chanDest chan int
	err = debugErr(singleValueCSV("long", "1"), &chanDest)
	if err == nil || !strings.Contains(err.Error(), "unsupported destination type") {
		t.Fatalf("unsupported dest error = %v", err)
	}
	var chanSlice []chan int
	err = debugErr(singleValueCSV("long", "1"), &chanSlice)
	if err == nil || !strings.Contains(err.Error(), "unsupported slice element type") {
		t.Fatalf("unsupported slice error = %v", err)
	}
	var stringMap map[string]string
	err = debugErr(singleValueCSV("long", "1"), &stringMap)
	if err == nil || !strings.Contains(err.Error(), "unsupported destination type") {
		t.Fatalf("unsupported map error = %v", err)
	}
	// 错误发生在结构体字段映射时，错误信息应包含列名与字段类型。
	type badField struct {
		Value string   `sql:"-"`
		X     chan int `influx:"_value"`
	}
	var bf badField
	err = debugErr(singleValueCSV("long", "1"), &bf)
	if err == nil || !strings.Contains(err.Error(), "chan int") {
		t.Fatalf("bad struct field error = %v", err)
	}
	type ptrItem struct{ Value *int }
	var ptrItems []ptrItem
	err = debugErr(singleValueCSV("long", "1"), &ptrItems)
	if err != nil {
		t.Fatalf("pointer field error = %v", err)
	}
}

type f32Holder struct{ Value float32 }

type badScanner struct{}

func (s *badScanner) Scan(any) error { return errors.New("scan failed") }

type testScanner struct {
	Value string
}

func (s *testScanner) Scan(src any) error {
	v, ok := src.(string)
	if !ok {
		return fmt.Errorf("unsupported %T", src)
	}
	s.Value = strings.ToUpper(v)
	return nil
}

func TestSetValueConversion(t *testing.T) {
	newVal := func(v any) reflect.Value {
		return reflect.New(reflect.TypeOf(v)).Elem()
	}
	// nil 置零值。
	dst := newVal(int64(0))
	if err := setValue(dst, nil); err != nil || dst.Int() != 0 {
		t.Fatalf("nil int = %v err=%v", dst.Int(), err)
	}

	// time.Time 转换。
	tv := newVal(time.Time{})
	wantTime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := setValue(tv, wantTime); err != nil || !tv.Interface().(time.Time).Equal(wantTime) {
		t.Fatalf("time direct err=%v", err)
	}
	if err := setValue(tv, "2024-01-02T03:04:05Z"); err != nil || !tv.Interface().(time.Time).Equal(wantTime) {
		t.Fatalf("time string err=%v", err)
	}
	if err := setValue(tv, "bad-time"); err == nil {
		t.Fatal("expected time parse error")
	}
	if err := setValue(tv, int64(1)); err == nil || !strings.Contains(err.Error(), "time.Time") {
		t.Fatalf("time type error = %v", err)
	}

	// []byte 转换。
	bv := newVal([]byte{})
	srcBytes := []byte("abc")
	if err := setValue(bv, srcBytes); err != nil || string(bv.Bytes()) != "abc" {
		t.Fatalf("bytes direct err=%v", err)
	}
	srcBytes[0] = 'z'
	if string(bv.Bytes()) != "abc" {
		t.Fatalf("bytes should be copied, got %q", bv.Bytes())
	}
	if err := setValue(bv, "xyz"); err != nil || string(bv.Bytes()) != "xyz" {
		t.Fatalf("bytes string err=%v", err)
	}
	if err := setValue(bv, int64(1)); err == nil {
		t.Fatal("expected bytes convert error")
	}

	// bool 转换。
	boolVal := newVal(false)
	if err := setValue(boolVal, true); err != nil || !boolVal.Bool() {
		t.Fatalf("bool direct err=%v", err)
	}
	if err := setValue(boolVal, "false"); err != nil || boolVal.Bool() {
		t.Fatalf("bool string err=%v", err)
	}
	if err := setValue(boolVal, "not-bool"); err == nil {
		t.Fatal("expected bool parse error")
	}
	if err := setValue(boolVal, int64(1)); err == nil {
		t.Fatal("expected bool convert error")
	}

	// string 转换。
	sv := newVal("")
	if err := setValue(sv, "abc"); err != nil || sv.String() != "abc" {
		t.Fatalf("string direct err=%v", err)
	}
	if err := setValue(sv, []byte("xyz")); err != nil || sv.String() != "xyz" {
		t.Fatalf("string bytes err=%v", err)
	}
	if err := setValue(sv, int64(12)); err != nil || sv.String() != "12" {
		t.Fatalf("string number err=%v", err)
	}

	// int 系列。
	i8 := newVal(int8(0))
	if err := setValue(i8, int64(127)); err != nil || i8.Int() != 127 {
		t.Fatalf("int8 max err=%v", err)
	}
	if err := setValue(i8, int64(128)); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("int8 overflow err=%v", err)
	}
	if err := setValue(i8, int64(-128)); err != nil {
		t.Fatalf("int8 min err=%v", err)
	}
	if err := setValue(i8, int64(-129)); err == nil {
		t.Fatal("expected int8 negative overflow")
	}
	i64 := newVal(int64(0))
	if err := setValue(i64, uint64(9)); err != nil || i64.Int() != 9 {
		t.Fatalf("int64 from uint err=%v", err)
	}
	if err := setValue(i64, uint64(math.MaxUint64)); err == nil {
		t.Fatal("expected uint64 overflow")
	}
	if err := setValue(i64, 2.9); err != nil || i64.Int() != 2 {
		t.Fatalf("int64 from float err=%v", err)
	}
	if err := setValue(i64, math.NaN()); err == nil {
		t.Fatal("expected NaN error")
	}
	if err := setValue(i64, math.Inf(1)); err == nil {
		t.Fatal("expected Inf error")
	}
	if err := setValue(i64, 1e30); err == nil {
		t.Fatal("expected float overflow")
	}
	if err := setValue(i64, math.Inf(-1)); err == nil {
		t.Fatal("expected negative Inf error")
	}
	if err := setValue(i64, "10"); err != nil || i64.Int() != 10 {
		t.Fatalf("int64 from string err=%v", err)
	}
	if err := setValue(i64, "bad"); err == nil {
		t.Fatal("expected string parse error")
	}
	if err := setValue(i64, true); err == nil || !strings.Contains(err.Error(), "int64") {
		t.Fatalf("int64 from bool err=%v", err)
	}

	// uint 系列。
	u8 := newVal(uint8(0))
	if err := setValue(u8, uint64(255)); err != nil || u8.Uint() != 255 {
		t.Fatalf("uint8 max err=%v", err)
	}
	if err := setValue(u8, uint64(256)); err == nil {
		t.Fatal("expected uint8 overflow")
	}
	if err := setValue(u8, int64(5)); err != nil || u8.Uint() != 5 {
		t.Fatalf("uint8 from int err=%v", err)
	}
	if err := setValue(u8, int64(-1)); err == nil {
		t.Fatal("expected negative int to uint error")
	}
	if err := setValue(u8, 1.5); err != nil || u8.Uint() != 1 {
		t.Fatalf("uint8 from float err=%v", err)
	}
	if err := setValue(u8, math.NaN()); err == nil {
		t.Fatal("expected NaN error")
	}
	if err := setValue(u8, math.Inf(1)); err == nil {
		t.Fatal("expected Inf error")
	}
	if err := setValue(u8, -1.0); err == nil {
		t.Fatal("expected negative float error")
	}
	if err := setValue(u8, 1e30); err == nil {
		t.Fatal("expected float overflow to uint")
	}
	if err := setValue(u8, "7"); err != nil || u8.Uint() != 7 {
		t.Fatalf("uint8 from string err=%v", err)
	}
	if err := setValue(u8, "bad"); err == nil {
		t.Fatal("expected uint string parse error")
	}
	if err := setValue(u8, true); err == nil || !strings.Contains(err.Error(), "uint64") {
		t.Fatalf("uint from bool err=%v", err)
	}
	u64 := newVal(uint64(0))
	if err := setValue(u64, uint64(math.MaxUint64)); err != nil || u64.Uint() != math.MaxUint64 {
		t.Fatalf("uint64 max err=%v", err)
	}

	// float 系列。
	f32 := newVal(float32(0))
	if err := setValue(f32, 3.5); err != nil || f32.Float() != 3.5 {
		t.Fatalf("float32 err=%v", err)
	}
	if err := setValue(f32, 1e40); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("float32 overflow err=%v", err)
	}
	f64 := newVal(float64(0))
	if err := setValue(f64, int64(3)); err != nil || f64.Float() != 3 {
		t.Fatalf("float64 from int err=%v", err)
	}
	if err := setValue(f64, uint64(4)); err != nil || f64.Float() != 4 {
		t.Fatalf("float64 from uint err=%v", err)
	}
	if err := setValue(f64, "2.5"); err != nil || f64.Float() != 2.5 {
		t.Fatalf("float64 from string err=%v", err)
	}
	if err := setValue(f64, "bad"); err == nil {
		t.Fatal("expected float parse error")
	}
	if err := setValue(f64, true); err == nil || !strings.Contains(err.Error(), "float64") {
		t.Fatalf("float from bool err=%v", err)
	}

	// interface 与 scanner。
	anyVal := reflect.New(reflect.TypeOf((*any)(nil)).Elem()).Elem()
	if err := setValue(anyVal, int64(5)); err != nil || anyVal.Interface() != int64(5) {
		t.Fatalf("any assign err=%v val=%v", err, anyVal.Interface())
	}
	errVal := reflect.New(reflect.TypeOf((*error)(nil)).Elem()).Elem()
	if err := setValue(errVal, "not-error"); err == nil {
		t.Fatal("expected interface assign error")
	}
	scannerVal := reflect.New(reflect.TypeOf(testScanner{})).Elem()
	if err := setValue(scannerVal, "hello"); err != nil || scannerVal.Interface().(testScanner).Value != "HELLO" {
		t.Fatalf("scanner err=%v val=%+v", err, scannerVal.Interface())
	}
	scannerVal = reflect.New(reflect.TypeOf(testScanner{})).Elem()
	if err := setValue(scannerVal, int64(1)); err == nil {
		t.Fatal("expected scanner error")
	}

	// 指针字段：非 nil 时递归转换，转换失败向上返回。
	ptrVal := reflect.New(reflect.TypeOf((*int8)(nil))).Elem()
	if err := setValue(ptrVal, int64(7)); err != nil || ptrVal.Elem().Int() != 7 {
		t.Fatalf("pointer field err=%v val=%v", err, ptrVal)
	}
	ptrVal = reflect.New(reflect.TypeOf((*int8)(nil))).Elem()
	if err := setValue(ptrVal, int64(300)); err == nil {
		t.Fatal("expected pointer overflow error")
	}

	// 不支持的字段类型。
	chanVal := reflect.New(reflect.TypeOf(make(chan int))).Elem()
	if err := setValue(chanVal, int64(1)); err == nil || !strings.Contains(err.Error(), "unsupported destination type") {
		t.Fatalf("unsupported type err=%v", err)
	}
}

func TestSetIntSetUintDirect(t *testing.T) {
	i8 := reflect.New(reflect.TypeOf(int8(0))).Elem()
	if err := setInt(i8, 127); err != nil {
		t.Fatal(err)
	}
	if err := setInt(i8, 128); err == nil {
		t.Fatal("expected int8 overflow")
	}
	i64 := reflect.New(reflect.TypeOf(int64(0))).Elem()
	if err := setInt(i64, 128); err != nil || i64.Int() != 128 {
		t.Fatalf("int64 setInt err=%v", err)
	}
	u8 := reflect.New(reflect.TypeOf(uint8(0))).Elem()
	if err := setUint(u8, 255); err != nil {
		t.Fatal(err)
	}
	if err := setUint(u8, 256); err == nil {
		t.Fatal("expected uint8 overflow")
	}
	u64 := reflect.New(reflect.TypeOf(uint64(0))).Elem()
	if err := setUint(u64, 256); err != nil || u64.Uint() != 256 {
		t.Fatalf("uint64 setUint err=%v", err)
	}
}

func TestScannerNamedTypesAndBasicDetection(t *testing.T) {
	if !isBasicType(reflect.TypeOf(time.Time{})) {
		t.Fatal("time.Time should be basic")
	}
	if !isBasicType(reflect.TypeOf([]byte{})) {
		t.Fatal("[]byte should be basic")
	}
	if !isBasicType(reflect.TypeOf(testScanner{})) {
		t.Fatal("scanner should be basic")
	}
	if !isBasicType(reflect.TypeOf("")) || !isBasicType(reflect.TypeOf(0)) ||
		!isBasicType(reflect.TypeOf(false)) || !isBasicType(reflect.TypeOf(float64(0))) {
		t.Fatal("basic types detection failed")
	}
	if isBasicType(reflect.TypeOf(make(chan int))) || isBasicType(reflect.TypeOf([]int{})) {
		t.Fatal("non-basic type detected as basic")
	}
	if isScannerType(reflect.TypeOf(time.Time{})) {
		t.Fatal("time.Time should not be scanner")
	}
	fm := newStructFieldMap(reflect.TypeOf(CyclicA{}))
	if len(fm.name) != 0 || len(fm.influx) != 0 || len(fm.json) != 0 || len(fm.sql) != 0 {
		t.Fatalf("cyclic struct fields = %+v", fm)
	}
}

func TestWriteValidationAndMethods(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	point := write.NewPoint("m", map[string]string{"t": "v"}, map[string]any{"f": 1.5}, ts)

	// nil receiver/client/WriteAPI 校验覆盖全部写方法及 Ping。
	var nilDB *InfluxDBClient
	if err := nilDB.Write(&ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil Write error = %v", err)
	}
	if err := nilDB.WritePoint(&ctx, point); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WritePoint error = %v", err)
	}
	if err := nilDB.WritePoints(&ctx, point); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WritePoints error = %v", err)
	}
	if err := nilDB.WriteRecord(&ctx, "m f=1"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WriteRecord error = %v", err)
	}
	if _, err := nilDB.Ping(&ctx); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil Ping error = %v", err)
	}
	if err := nilDB.Close(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil Close error = %v", err)
	}
	emptyDB := &InfluxDBClient{}
	if err := emptyDB.Write(&ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilDB) {
		t.Fatalf("empty Write error = %v", err)
	}
	if err := emptyDB.Close(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("empty Close error = %v", err)
	}
	dbNoAPI := &InfluxDBClient{Client: &fakeInfluxClient{}}
	if err := dbNoAPI.Write(&ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilDB) {
		t.Fatalf("no api Write error = %v", err)
	}
	if err := dbNoAPI.WritePoint(&ctx, point); !errors.Is(err, ErrNilDB) {
		t.Fatalf("no api WritePoint error = %v", err)
	}
	if err := dbNoAPI.WritePoints(&ctx, point); !errors.Is(err, ErrNilDB) {
		t.Fatalf("no api WritePoints error = %v", err)
	}
	if err := dbNoAPI.WriteRecord(&ctx, "m f=1"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("no api WriteRecord error = %v", err)
	}

	fw := &fakeWriteAPI{}
	db := newTestDB(&fakeQueryAPI{}, fw)
	if err := db.Write(nil, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Write nil ctx = %v", err)
	}
	if err := db.WritePoint(nil, point); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WritePoint nil ctx = %v", err)
	}
	if err := db.WritePoints(nil, point); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WritePoints nil ctx = %v", err)
	}
	if err := db.WriteRecord(nil, "m f=1"); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WriteRecord nil ctx = %v", err)
	}
	if _, err := db.Ping(nil); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Ping nil ctx = %v", err)
	}
	var nilCtx context.Context
	if err := db.Write(&nilCtx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilContext) {
		t.Fatalf("Write nil *ctx = %v", err)
	}
	if err := db.Write(&ctx, "  ", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrEmptyMeasurement) {
		t.Fatalf("Write empty measurement = %v", err)
	}
	if err := db.Write(&ctx, "m", nil, nil, ts); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("Write empty fields = %v", err)
	}
	if err := db.Write(&ctx, "m", nil, map[string]any{"f": nil}, ts); !errors.Is(err, ErrInvalidFieldValue) {
		t.Fatalf("Write nil field = %v", err)
	}
	if err := db.Write(&ctx, "m", map[string]string{" ": "v"}, map[string]any{"f": 1}, ts); !errors.Is(err, ErrEmptyTagKey) {
		t.Fatalf("Write empty tag key = %v", err)
	}
	if err := db.Write(&ctx, "m", nil, map[string]any{"": 1}, ts); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("Write empty field key = %v", err)
	}
	var nilPtrInt *int
	var nilMap map[string]any
	var nilSlice []byte
	var nilFunc func()
	var nilChan chan int
	for _, typedNil := range []any{nilPtrInt, nilMap, nilSlice, nilFunc, nilChan} {
		if err := db.Write(&ctx, "m", nil, map[string]any{"f": typedNil}, ts); !errors.Is(err, ErrInvalidFieldValue) {
			t.Fatalf("Write typed nil %T = %v", typedNil, err)
		}
	}
	for _, badValue := range []any{struct{}{}, map[string]any{"a": 1}, []int{1}, &ts} {
		err := db.Write(&ctx, "m", nil, map[string]any{"f": badValue}, ts)
		if !errors.Is(err, ErrInvalidFieldType) || !errors.Is(err, ErrInvalidFieldValue) {
			t.Fatalf("Write unsupported %T error = %v", badValue, err)
		}
	}
	allowedFields := map[string]any{
		"bool":    true,
		"int":     int(-1),
		"int64":   int64(2),
		"uint":    uint(3),
		"uint64":  uint64(4),
		"float":   float32(5.5),
		"float64": 6.5,
		"string":  "s",
		"bytes":   []byte("b"),
		"time":    ts,
	}
	if err := db.Write(&ctx, "m", nil, allowedFields, ts); err != nil {
		t.Fatalf("Write allowed fields error = %v", err)
	}
	if err := db.Write(&ctx, "m", map[string]string{"t": "v"}, map[string]any{"f": 1.5}, ts); err != nil {
		t.Fatalf("Write error = %v", err)
	}
	if len(fw.points) != 2 || len(fw.points[len(fw.points)-1]) != 1 {
		t.Fatalf("written points = %+v", fw.points)
	}
	gotPoint := fw.points[len(fw.points)-1][0]
	if gotPoint.Name() != "m" || !gotPoint.Time().Equal(ts) || len(gotPoint.TagList()) != 1 || len(gotPoint.FieldList()) != 1 {
		t.Fatalf("point = name=%s time=%v tags=%v fields=%v", gotPoint.Name(), gotPoint.Time(), gotPoint.TagList(), gotPoint.FieldList())
	}

	if err := db.WritePoint(&ctx, nil); !errors.Is(err, ErrNilPoint) {
		t.Fatalf("WritePoint nil point = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("").AddField("f", 1)); !errors.Is(err, ErrEmptyMeasurement) {
		t.Fatalf("WritePoint empty measurement = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("m")); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("WritePoint empty fields = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("m").AddField("", 1)); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("WritePoint empty field key = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("m").AddField("f", 1).AddTag("", "v")); !errors.Is(err, ErrEmptyTagKey) {
		t.Fatalf("WritePoint empty tag key = %v", err)
	}
	if err := db.WritePoints(&ctx, write.NewPointWithMeasurement("")); !errors.Is(err, ErrEmptyMeasurement) {
		t.Fatalf("WritePoints empty measurement = %v", err)
	}
	if err := db.WritePoints(&ctx, write.NewPointWithMeasurement("m")); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("WritePoints empty fields = %v", err)
	}
	if err := db.WritePoints(&ctx, write.NewPointWithMeasurement("m").AddField("", 1)); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("WritePoints empty field key = %v", err)
	}
	if err := db.WritePoints(&ctx, write.NewPointWithMeasurement("m").AddField("f", 1).AddTag("", "v")); !errors.Is(err, ErrEmptyTagKey) {
		t.Fatalf("WritePoints empty tag key = %v", err)
	}
	if err := db.WritePoint(&ctx, point); err != nil {
		t.Fatalf("WritePoint error = %v", err)
	}
	if err := db.WritePoints(&ctx); !errors.Is(err, ErrEmptyPoints) {
		t.Fatalf("WritePoints empty = %v", err)
	}
	if err := db.WritePoints(&ctx, point, nil); !errors.Is(err, ErrNilPoint) {
		t.Fatalf("WritePoints nil = %v", err)
	}
	if err := db.WritePoints(&ctx, point, point); err != nil {
		t.Fatalf("WritePoints error = %v", err)
	}
	if err := db.WriteRecord(&ctx); !errors.Is(err, ErrEmptyRecord) {
		t.Fatalf("WriteRecord empty = %v", err)
	}
	if err := db.WriteRecord(&ctx, "", "   "); !errors.Is(err, ErrEmptyRecord) {
		t.Fatalf("WriteRecord blank = %v", err)
	}
	if err := db.WriteRecord(&ctx, "", "m f=1", "  ", "m f=2"); err != nil {
		t.Fatalf("WriteRecord error = %v", err)
	}
	last := fw.records[len(fw.records)-1]
	if len(last) != 2 || last[0] != "m f=1" || last[1] != "m f=2" {
		t.Fatalf("WriteRecord lines = %#v", last)
	}

	writeErr := errors.New("write failed")
	fw.pointErr = writeErr
	fw.recordErr = writeErr
	if err := db.Write(&ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, writeErr) {
		t.Fatalf("Write err = %v", err)
	}
	if err := db.WritePoint(&ctx, point); !errors.Is(err, writeErr) {
		t.Fatalf("WritePoint err = %v", err)
	}
	if err := db.WritePoints(&ctx, point); !errors.Is(err, writeErr) {
		t.Fatalf("WritePoints err = %v", err)
	}
	if err := db.WriteRecord(&ctx, "m f=1"); !errors.Is(err, writeErr) {
		t.Fatalf("WriteRecord err = %v", err)
	}

	// Ping 行为。
	fc := db.Client.(*fakeInfluxClient)
	pingErr := errors.New("ping failed")
	fc.pingFn = func(context.Context) (bool, error) { return false, pingErr }
	if ok, err := db.Ping(&ctx); ok || !errors.Is(err, pingErr) {
		t.Fatalf("Ping err ok=%v err=%v", ok, err)
	}
	fc.pingFn = func(context.Context) (bool, error) { return true, nil }
	if ok, err := db.Ping(&ctx); !ok || err != nil {
		t.Fatalf("Ping ok=%v err=%v", ok, err)
	}
}

type trackingTransport struct {
	closed int
}

func (t *trackingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (t *trackingTransport) CloseIdleConnections() {
	t.closed++
}

func TestCloseIdempotent(t *testing.T) {
	fc := &fakeInfluxClient{}
	tr := &trackingTransport{}
	db := &InfluxDBClient{
		Client:     fc,
		httpClient: &http.Client{Transport: tr},
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if fc.closeCnt != 1 || tr.closed != 1 {
		t.Fatalf("closeCnt=%d idleClosed=%d", fc.closeCnt, tr.closed)
	}

	fc2 := &fakeInfluxClient{}
	db2 := &InfluxDBClient{Client: fc2}
	if err := db2.Close(); err != nil {
		t.Fatalf("Close(nil http) error = %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("second Close(nil http) error = %v", err)
	}
	if fc2.closeCnt != 1 {
		t.Fatalf("fc2 closeCnt = %d", fc2.closeCnt)
	}

	trNilClient := &trackingTransport{}
	dbNilClient := &InfluxDBClient{httpClient: &http.Client{Transport: trNilClient}}
	if err := dbNilClient.Close(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("Close(nil client) error = %v", err)
	}
	if err := dbNilClient.Close(); !errors.Is(err, ErrNilDB) {
		t.Fatalf("second Close(nil client) error = %v", err)
	}
	if trNilClient.closed != 1 {
		t.Fatalf("nil client idleClosed = %d", trNilClient.closed)
	}

	// 真实构造的客户端也可安全关闭并重复关闭。
	realDB, err := NewInfluxDBClient(&InfluxDBConfig{
		URL: "http://127.0.0.1:1", Token: "t", Org: "o", Bucket: "b",
		Timeout: durationpb.New(time.Second),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	if err := realDB.Close(); err != nil {
		t.Fatalf("real Close error = %v", err)
	}
	if err := realDB.Close(); err != nil {
		t.Fatalf("second real Close error = %v", err)
	}
}

type depthInner struct {
	Name  string `influx:"name"`
	Extra string `json:"extra"`
}

type depthOuterFirst struct {
	Name string
	depthInner
}

type depthOuterLast struct {
	depthInner
	Name string
}

type conflictSameDepth struct {
	A string `influx:"dup"`
	B string `influx:"dup"`
	C string
}

type conflictEmbedInner struct {
	A string `influx:"dup"`
	B string `influx:"dup"`
}

type conflictEmbed struct {
	conflictEmbedInner
}

type namedInt int32
type namedUint uint16
type namedFloat float32
type namedString string
type namedBool bool
type namedBytes []byte
type namedByte byte
type namedByteSlice []namedByte
type namedUintptr uintptr

func TestQueryPrevalidationAndEmbeddingDepth(t *testing.T) {
	ctx := context.Background()
	q := &fakeQueryAPI{}
	db := newTestDB(q, &fakeWriteAPI{})

	// 非法目标/冲突字段在 QueryAPI 调用前拒绝，且 queryCalls == 0。
	var chanDest chan int
	if err := db.Query(&ctx, &chanDest, "from()"); err == nil || !strings.Contains(err.Error(), "unsupported destination type") {
		t.Fatalf("unsupported destination error = %v", err)
	}
	var conflict conflictSameDepth
	if err := db.Query(&ctx, &conflict, "from()"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("conflict struct error = %v", err)
	}
	var conflictPtr []*conflictSameDepth
	if err := db.Query(&ctx, &conflictPtr, "from()"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("conflict []*struct error = %v", err)
	}
	var conflictSlice []conflictSameDepth
	if err := db.Query(&ctx, &conflictSlice, "from()"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("conflict []struct error = %v", err)
	}
	var conflictEmb conflictEmbed
	if err := db.Query(&ctx, &conflictEmb, "from()"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("conflict embedded error = %v", err)
	}
	var invalidParams []map[string]any
	nan := math.NaN()
	if err := db.Query(&ctx, &invalidParams, "from()", map[string]any{"a": nil}); !errors.Is(err, ErrInvalidQueryParams) {
		t.Fatalf("map nil param error = %v", err)
	}
	if err := db.Query(&ctx, &invalidParams, "from()", map[string]any{"a": nan}); !errors.Is(err, ErrInvalidQueryParams) {
		t.Fatalf("map NaN param error = %v", err)
	}
	if q.queryCalls != 0 || q.paramCalls != 0 {
		t.Fatalf("query api called before validation: query=%d params=%d", q.queryCalls, q.paramCalls)
	}

	// 外层浅字段优先，无论外层字段声明在嵌入字段之前还是之后。
	csv := buildCSV(
		[]string{"name", "extra"},
		[]string{"string", "string"},
		[]string{"outer", "inner-extra"},
	)
	newDepthDB := func() *InfluxDBClient {
		return newTestDB(&fakeQueryAPI{
			queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
				return newTableResult(csv), nil
			},
		}, &fakeWriteAPI{})
	}
	var first depthOuterFirst
	if err := newDepthDB().Query(&ctx, &first, "from()"); err != nil {
		t.Fatalf("outer first query error = %v", err)
	}
	if first.Name != "outer" || first.depthInner.Name != "" || first.Extra != "inner-extra" {
		t.Fatalf("outer first mapping = %+v", first)
	}
	var last depthOuterLast
	if err := newDepthDB().Query(&ctx, &last, "from()"); err != nil {
		t.Fatalf("outer last query error = %v", err)
	}
	if last.Name != "outer" || last.depthInner.Name != "" || last.Extra != "inner-extra" {
		t.Fatalf("outer last mapping = %+v", last)
	}

	// []*基础类型支持成功与映射错误。
	var ptrValues []*int64
	if err := newTestDB(&fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(singleValueCSV("long", "7")), nil
		},
	}, &fakeWriteAPI{}).Query(&ctx, &ptrValues, "from()"); err != nil {
		t.Fatalf("[]*int64 query error = %v", err)
	}
	if len(ptrValues) != 1 || ptrValues[0] == nil || *ptrValues[0] != 7 {
		t.Fatalf("[]*int64 = %#v", ptrValues)
	}
	var ptrI8 []*int8
	if err := newTestDB(&fakeQueryAPI{
		queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(singleValueCSV("long", "300")), nil
		},
	}, &fakeWriteAPI{}).Query(&ctx, &ptrI8, "from()"); err == nil {
		t.Fatal("[]*int8 expected overflow error")
	}

	// 查询参数校验辅助分支。
	if validQueryParamType(nil) {
		t.Fatal("nil type should be invalid")
	}
	if _, ok := queryParamFieldValue(reflect.ValueOf(struct{ P *struct{ X int } }{}), []int{0, 0}); ok {
		t.Fatal("nil embedded pointer traversal should fail")
	}
	inner := struct{ X int }{X: 3}
	if v, ok := queryParamFieldValue(reflect.ValueOf(struct{ P *struct{ X int } }{P: &inner}), []int{0, 0}); !ok || v.Int() != 3 {
		t.Fatalf("pointer traversal = %v ok=%v", v, ok)
	}
	if _, ok := queryParamFieldValue(reflect.ValueOf(5), []int{0}); ok {
		t.Fatal("non-struct traversal should fail")
	}
}

func TestQueryCloseSemanticsAndErrors(t *testing.T) {
	ctx := context.Background()

	// 正常 EOF 只关闭一次。
	result, tr := newTrackedTableResult(singleValueCSV("long", "1"))
	q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }}
	var n int64
	if err := newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &n, "from()"); err != nil || n != 1 {
		t.Fatalf("normal EOF n=%d err=%v", n, err)
	}
	if tr.closes != 1 {
		t.Fatalf("normal EOF closes = %d", tr.closes)
	}

	// 解析错误由 Next 内部关闭，只关闭一次。
	result, tr = newTrackedTableResult("a,b\n")
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }
	if err := newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &n, "from()"); err == nil {
		t.Fatal("expected parse error")
	}
	if tr.closes != 1 {
		t.Fatalf("parse error closes = %d", tr.closes)
	}

	multi := buildCSV([]string{"_value"}, []string{"long"}, []string{"1"})
	closeErr := errors.New("close failed")

	// 正常 EOF 时由 Next 自动关闭并排空底层 body；上游会把 Close 错误文本
	// 包装成新的 errors.New 放进 result.Err()，因此这里只保证文本保留，
	// 不保证 errors.Is 能匹配原始 closeErr 身份，且不会重复 Close。
	result, tr = newTrackedTableResultWithCloseErr(multi, closeErr)
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }
	err := newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &n, "from()")
	if err == nil || err.Error() != closeErr.Error() || errors.Is(err, closeErr) {
		t.Fatalf("normal EOF close error = %v (errors.Is=%v)", err, errors.Is(err, closeErr))
	}
	if tr.closes != 1 {
		t.Fatalf("normal EOF close error closes = %d", tr.closes)
	}

	// result != nil 且 err != nil 时关闭 result 并合并关闭错误。
	result, tr = newTrackedTableResultWithCloseErr(multi, closeErr)
	serverErr := errors.New("query failed with result")
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, serverErr }
	err = newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &n, "from()")
	if !errors.Is(err, serverErr) || !errors.Is(err, closeErr) {
		t.Fatalf("result+err join error = %v", err)
	}
	if tr.closes != 1 {
		t.Fatalf("result+err closes = %d", tr.closes)
	}

	// 映射错误提前退出时关闭 result 并合并关闭错误。
	result, tr = newTrackedTableResultWithCloseErr(singleValueCSV("long", "300"), closeErr)
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }
	var i8 int8
	err = newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &i8, "from()")
	if !errors.Is(err, closeErr) || !strings.Contains(err.Error(), "int8") {
		t.Fatalf("mapping close join error = %v", err)
	}
	if tr.closes != 1 {
		t.Fatalf("mapping error closes = %d", tr.closes)
	}
}

func TestNormalizeWriteFields(t *testing.T) {
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := normalizeField("", 1); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("empty key error = %v", err)
	}
	if _, err := normalizeField("k", nil); !errors.Is(err, ErrInvalidFieldValue) {
		t.Fatalf("nil value error = %v", err)
	}
	for _, bad := range []any{math.NaN(), math.Inf(1), math.Inf(-1), namedFloat(math.NaN())} {
		_, err := normalizeField("k", bad)
		if !errors.Is(err, ErrInvalidFieldValue) || !errors.Is(err, ErrInvalidFieldType) {
			t.Fatalf("non-finite %T error = %v", bad, err)
		}
	}
	for _, bad := range []any{uintptr(1), namedUintptr(1), complex64(1), struct{}{}, map[string]any{}, []int{1}, &ts, []byte(nil)} {
		_, err := normalizeField("k", bad)
		if !errors.Is(err, ErrInvalidFieldValue) {
			t.Fatalf("invalid %T error = %v", bad, err)
		}
	}

	raw := map[string]any{
		"nint":    namedInt(-3),
		"nuint":   namedUint(7),
		"nfloat":  namedFloat(1.5),
		"nstring": namedString("ns"),
		"nbool":   namedBool(true),
		"nbytes":  namedBytes("ab"),
		"nbslice": namedByteSlice{'c', 'd'},
		"bytes":   []byte("ef"),
		"ce":      []byte{},
		"time":    ts,
		"int8":    int8(-1),
		"uint8":   uint8(2),
		"float64": float64(2.5),
		"string":  "s",
		"bool":    false,
	}
	got, err := normalizeFields(raw)
	if err != nil {
		t.Fatalf("normalizeFields error = %v", err)
	}
	wantTypes := map[string]any{
		"nint": int64(-3), "nuint": uint64(7), "nfloat": float64(1.5), "nstring": "ns",
		"nbool": true, "nbytes": "ab", "nbslice": "cd", "bytes": "ef", "ce": "",
		"int8": int64(-1), "uint8": uint64(2), "float64": 2.5, "string": "s", "bool": false,
	}
	for key, want := range wantTypes {
		v := got[key]
		if reflect.TypeOf(v) != reflect.TypeOf(want) || v != want {
			t.Fatalf("normalized %s = %#v (%T), want %#v (%T)", key, v, v, want, want)
		}
	}
	if got["time"] != ts {
		t.Fatalf("time normalized = %#v", got["time"])
	}
	if _, err := normalizeFields(nil); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("normalizeFields empty error = %v", err)
	}

	fw := &fakeWriteAPI{}
	db := newTestDB(&fakeQueryAPI{}, fw)
	if err := db.WriteWithContext(context.Background(), "m", map[string]string{"t": "v"}, raw, ts); err != nil {
		t.Fatalf("WriteWithContext error = %v", err)
	}
	if len(fw.points) != 1 || len(fw.points[0]) != 1 {
		t.Fatalf("write points = %+v", fw.points)
	}
	fieldsByKey := make(map[string]any)
	for _, f := range fw.points[0][0].FieldList() {
		fieldsByKey[f.Key] = f.Value
	}
	if fieldsByKey["nint"] != int64(-3) || fieldsByKey["nuint"] != uint64(7) || fieldsByKey["nfloat"] != float64(1.5) ||
		fieldsByKey["nstring"] != "ns" || fieldsByKey["nbool"] != true || fieldsByKey["nbytes"] != "ab" ||
		fieldsByKey["nbslice"] != "cd" || fieldsByKey["bytes"] != "ef" || fieldsByKey["time"] != ts.Format(time.RFC3339Nano) {
		t.Fatalf("written point fields = %#v", fieldsByKey)
	}
	if err := db.WriteWithContext(context.Background(), "m", nil, map[string]any{"bad": math.NaN()}, ts); !errors.Is(err, ErrInvalidFieldValue) {
		t.Fatalf("Write NaN error = %v", err)
	}
	if len(fw.points) != 1 {
		t.Fatalf("invalid write should not reach API: %+v", fw.points)
	}
}

func TestQueryTimeoutContextSemantics(t *testing.T) {
	ctx := context.Background()
	q := &fakeQueryAPI{}
	db := newTestDB(q, &fakeWriteAPI{})
	db.Config = &InfluxDBConfig{Timeout: durationpb.New(2 * time.Second)}
	var values []int64
	if err := db.Query(&ctx, &values, "from()"); err != nil {
		t.Fatalf("Query default timeout error = %v", err)
	}
	dl, ok := q.lastCtx.Deadline()
	if !ok || time.Until(dl) > 2*time.Second || time.Until(dl) < time.Second {
		t.Fatalf("default timeout deadline = %v ok=%v", dl, ok)
	}

	longCtx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	longDL, _ := longCtx.Deadline()
	if err := db.Query(&longCtx, &values, "from()"); err != nil {
		t.Fatalf("Query explicit deadline error = %v", err)
	}
	dl, ok = q.lastCtx.Deadline()
	if !ok || !dl.Equal(longDL) {
		t.Fatalf("explicit deadline changed: got %v want %v", dl, longDL)
	}

	db.Config.Timeout = durationpb.New(0)
	if err := db.Query(&ctx, &values, "from()"); err != nil {
		t.Fatalf("Query disabled timeout error = %v", err)
	}
	if _, ok := q.lastCtx.Deadline(); ok {
		t.Fatal("timeout=0 should not add deadline")
	}

	db.Config = nil
	if err := db.Query(&ctx, &values, "from()"); err != nil {
		t.Fatalf("Query config nil error = %v", err)
	}
	dl, ok = q.lastCtx.Deadline()
	if !ok || time.Until(dl) > defaultTimeout || time.Until(dl) < defaultTimeout/2 {
		t.Fatalf("nil config default deadline = %v ok=%v", dl, ok)
	}
}

func TestContextAPIsClosedAndWriteContextTimeouts(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	point := write.NewPoint("m", nil, map[string]any{"f": 1.5}, ts)

	var nilDB *InfluxDBClient
	if err := nilDB.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WriteWithContext error = %v", err)
	}
	if err := nilDB.WritePointWithContext(ctx, point); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WritePointWithContext error = %v", err)
	}
	if err := nilDB.WritePointsWithContext(ctx, point); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WritePointsWithContext error = %v", err)
	}
	if err := nilDB.WriteRecordWithContext(ctx, "m f=1"); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil WriteRecordWithContext error = %v", err)
	}
	if _, err := nilDB.PingWithContext(ctx); !errors.Is(err, ErrNilDB) {
		t.Fatalf("nil PingWithContext error = %v", err)
	}

	fc := &fakeInfluxClient{pingFn: func(context.Context) (bool, error) { return true, nil }}
	fw := &fakeWriteAPI{}
	db := &InfluxDBClient{
		Config:   &InfluxDBConfig{Org: "org", Bucket: "bucket", Timeout: durationpb.New(3 * time.Second)},
		Client:   fc,
		QueryAPI: &fakeQueryAPI{},
		WriteAPI: fw,
	}
	if err := db.WriteWithContext(nil, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WriteWithContext nil ctx = %v", err)
	}
	if err := db.WritePointWithContext(nil, point); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WritePointWithContext nil ctx = %v", err)
	}
	if err := db.WritePointsWithContext(nil, point); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WritePointsWithContext nil ctx = %v", err)
	}
	if err := db.WriteRecordWithContext(nil, "m f=1"); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WriteRecordWithContext nil ctx = %v", err)
	}
	if _, err := db.PingWithContext(nil); !errors.Is(err, ErrNilContext) {
		t.Fatalf("PingWithContext nil ctx = %v", err)
	}

	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); err != nil {
		t.Fatalf("WriteWithContext error = %v", err)
	}
	dl, ok := fw.lastCtx.Deadline()
	if !ok || time.Until(dl) > 3*time.Second || time.Until(dl) < 2*time.Second {
		t.Fatalf("write timeout deadline = %v ok=%v", dl, ok)
	}
	longCtx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	longDL, _ := longCtx.Deadline()
	if err := db.WritePointWithContext(longCtx, point); err != nil {
		t.Fatalf("WritePointWithContext error = %v", err)
	}
	dl, ok = fw.lastCtx.Deadline()
	if !ok || !dl.Equal(longDL) {
		t.Fatalf("WritePoint explicit deadline = %v want %v", dl, longDL)
	}
	if err := db.WritePointsWithContext(ctx, point, point); err != nil {
		t.Fatalf("WritePointsWithContext error = %v", err)
	}
	if err := db.WriteRecordWithContext(ctx, "", "m f=1"); err != nil {
		t.Fatalf("WriteRecordWithContext error = %v", err)
	}
	if ok, err := db.PingWithContext(ctx); !ok || err != nil {
		t.Fatalf("PingWithContext ok=%v err=%v", ok, err)
	}
	if _, ok := fc.pingCtx.Deadline(); !ok {
		t.Fatal("PingWithContext should apply configured timeout")
	}
	db.Config.Timeout = durationpb.New(0)
	if err := db.WriteRecordWithContext(ctx, "m f=1"); err != nil {
		t.Fatalf("WriteRecordWithContext no timeout error = %v", err)
	}
	if _, ok := fw.lastCtx.Deadline(); ok {
		t.Fatal("WriteRecordWithContext timeout=0 should not add deadline")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close error = %v", err)
	}
	var rows []map[string]any
	if err := db.Query(&ctx, &rows, "from()"); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed Query error = %v", err)
	}
	if err := db.QueryWithContext(ctx, &rows, "from()"); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed QueryWithContext error = %v", err)
	}
	if err := db.QuerySql(&rows, "from()"); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed QuerySql error = %v", err)
	}
	if err := db.Write(&ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed Write error = %v", err)
	}
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WriteWithContext error = %v", err)
	}
	if err := db.WritePoint(&ctx, point); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WritePoint error = %v", err)
	}
	if err := db.WritePointWithContext(ctx, point); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WritePointWithContext error = %v", err)
	}
	if err := db.WritePoints(&ctx, point); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WritePoints error = %v", err)
	}
	if err := db.WritePointsWithContext(ctx, point); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WritePointsWithContext error = %v", err)
	}
	if err := db.WriteRecord(&ctx, "m f=1"); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WriteRecord error = %v", err)
	}
	if err := db.WriteRecordWithContext(ctx, "m f=1"); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WriteRecordWithContext error = %v", err)
	}
	if ok, err := db.Ping(&ctx); ok || !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed Ping ok=%v err=%v", ok, err)
	}
	if ok, err := db.PingWithContext(ctx); ok || !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed PingWithContext ok=%v err=%v", ok, err)
	}
}

func TestQueryUsesClientQueryAPIWhenEnabled(t *testing.T) {
	ctx := context.Background()
	q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
		return newTableResult(singleValueCSV("long", "1")), nil
	}}
	injected := &fakeQueryAPI{}
	fc := &fakeInfluxClient{queryAPI: q}
	db := &InfluxDBClient{
		Config:            &InfluxDBConfig{Org: "org", Bucket: "bucket"},
		Client:            fc,
		QueryAPI:          injected,
		org:               "org",
		useClientQueryAPI: true,
	}
	var n int64
	if err := db.Query(&ctx, &n, "from()"); err != nil || n != 1 {
		t.Fatalf("Query() n=%d err=%v", n, err)
	}
	if fc.queryAPIs != 1 || fc.queryAPIOrg != "org" {
		t.Fatalf("client QueryAPI calls=%d org=%q", fc.queryAPIs, fc.queryAPIOrg)
	}
	if injected.queryCalls != 0 || injected.paramCalls != 0 {
		t.Fatalf("injected QueryAPI should be bypassed: %+v", injected)
	}
}

func TestWriteOptionsConfig(t *testing.T) {
	base := func() *InfluxDBConfig {
		return &InfluxDBConfig{URL: "http://127.0.0.1:8086", Token: "token", Org: "org", Bucket: "bucket"}
	}
	nilOpts, err := NewInfluxDBClient(base())
	if err != nil {
		t.Fatalf("NewInfluxDBClient(default) error = %v", err)
	}
	if nilOpts.Config.WriteOptions != nil || nilOpts.Client.Options().WriteOptions().Precision() != time.Nanosecond {
		t.Fatalf("default write options = %+v precision=%v", nilOpts.Config.WriteOptions, nilOpts.Client.Options().WriteOptions().Precision())
	}
	if err := nilOpts.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	precisionCases := []struct {
		in   string
		want time.Duration
	}{
		{"", time.Nanosecond},
		{"ns", time.Nanosecond},
		{"us", time.Microsecond},
		{"ms", time.Millisecond},
		{"s", time.Second},
		{" MS ", time.Millisecond},
	}
	for _, tc := range precisionCases {
		cfg := base()
		cfg.WriteOptions = &WriteOptions{Precision: tc.in}
		db, err := NewInfluxDBClient(cfg)
		if err != nil {
			t.Fatalf("precision %q error = %v", tc.in, err)
		}
		if got := db.Client.Options().WriteOptions().Precision(); got != tc.want {
			t.Fatalf("precision %q = %v, want %v", tc.in, got, tc.want)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}

	badPrecision := base()
	badPrecision.WriteOptions = &WriteOptions{Precision: "m"}
	if _, err := NewInfluxDBClient(badPrecision); !errors.Is(err, ErrInvalidPrecision) || !strings.Contains(err.Error(), `"m"`) {
		t.Fatalf("invalid precision error = %v", err)
	}
	for _, mod := range []func(*WriteOptions){
		func(o *WriteOptions) { o.MaxRetries = -1 },
		func(o *WriteOptions) { o.RetryInterval = -1 },
		func(o *WriteOptions) { o.RetryBufferLimit = -1 },
	} {
		cfg := base()
		cfg.WriteOptions = &WriteOptions{}
		mod(cfg.WriteOptions)
		if _, err := NewInfluxDBClient(cfg); !errors.Is(err, ErrInvalidWriteOptions) {
			t.Fatalf("negative write option error = %v", err)
		}
	}
	badTag := base()
	badTag.WriteOptions = &WriteOptions{DefaultTags: map[string]string{" ": "v"}}
	if _, err := NewInfluxDBClient(badTag); !errors.Is(err, ErrEmptyTagKey) {
		t.Fatalf("invalid default tag error = %v", err)
	}

	conf := base()
	conf.WriteOptions = &WriteOptions{
		Precision:        "ms",
		DefaultTags:      map[string]string{"env": "prod"},
		MaxRetries:       2,
		RetryInterval:    100,
		RetryBufferLimit: 2000,
	}
	db, err := NewInfluxDBClient(conf)
	if err != nil {
		t.Fatalf("NewInfluxDBClient(write options) error = %v", err)
	}
	if db.Config.WriteOptions == conf.WriteOptions || db.Config.WriteOptions.DefaultTags == nil {
		t.Fatal("write options should be deeply copied")
	}
	wo := db.Client.Options().WriteOptions()
	if wo.Precision() != time.Millisecond || wo.MaxRetries() != 2 || wo.RetryInterval() != 100 ||
		wo.RetryBufferLimit() != 2000 || wo.DefaultTags()["env"] != "prod" {
		t.Fatalf("applied write options precision=%v retries=%d interval=%d buffer=%d tags=%v",
			wo.Precision(), wo.MaxRetries(), wo.RetryInterval(), wo.RetryBufferLimit(), wo.DefaultTags())
	}
	conf.WriteOptions.Precision = "s"
	conf.WriteOptions.DefaultTags["env"] = "dev"
	if db.Config.WriteOptions.Precision != "ms" || db.Config.WriteOptions.DefaultTags["env"] != "prod" {
		t.Fatalf("config mutated after copy: %+v", db.Config.WriteOptions)
	}
	if wo.DefaultTags()["env"] != "prod" {
		t.Fatalf("applied default tags mutated: %v", wo.DefaultTags())
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestQueryErrorCloseAvoidsDraining(t *testing.T) {
	ctx := context.Background()

	// 映射错误后立即返回，不读取后续慢行。
	slow := &slowChunkReader{chunks: [][]byte{[]byte(singleValueCSV("long", "300"))}, slow: 2 * time.Second}
	slowResult := api.NewQueryTableResult(slow)
	q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) { return slowResult, nil }}
	var i8 int8
	start := time.Now()
	err := newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &i8, "from()")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "int8") {
		t.Fatalf("mapping error = %v", err)
	}
	if slow.reads != 1 || slow.closes != 1 {
		t.Fatalf("mapping error slow reads=%d closes=%d", slow.reads, slow.closes)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("mapping error took %v, should not drain slow stream", elapsed)
	}

	// result != nil 且 err != nil 时直接关闭底层 body，不读取任何数据。
	slow = &slowChunkReader{chunks: [][]byte{[]byte(singleValueCSV("long", "1"))}, slow: 2 * time.Second}
	slowResult = api.NewQueryTableResult(slow)
	serverErr := errors.New("result error")
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) { return slowResult, serverErr }
	var n int64
	start = time.Now()
	err = newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &n, "from()")
	elapsed = time.Since(start)
	if !errors.Is(err, serverErr) {
		t.Fatalf("result+err error = %v", err)
	}
	if slow.reads != 0 || slow.closes != 1 {
		t.Fatalf("result+err slow reads=%d closes=%d", slow.reads, slow.closes)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("result+err took %v, should close body directly", elapsed)
	}

	// result 非 nil 但 Closer 为 nil 时不 panic。
	q.queryFn = func(context.Context, string) (*api.QueryTableResult, error) {
		return &api.QueryTableResult{}, serverErr
	}
	if err := newTestDB(q, &fakeWriteAPI{}).Query(&ctx, &n, "from()"); !errors.Is(err, serverErr) {
		t.Fatalf("nil closer result error = %v", err)
	}
}

func TestCloseWaitsForInFlightQueryAndWrite(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)

	// Query 迭代期间持有读锁，Close 必须等待其结束。
	releaseQuery := make(chan struct{})
	br := &blockingStreamReader{
		first:   []byte(singleValueCSV("long", "1")),
		started: make(chan struct{}),
		release: releaseQuery,
	}
	result := api.NewQueryTableResult(br)
	q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) { return result, nil }}
	db := newTestDB(q, &fakeWriteAPI{})
	queryDone := make(chan error, 1)
	go func() {
		var values []int64
		err := db.Query(&ctx, &values, "from()")
		if err == nil && (len(values) != 1 || values[0] != 1) {
			err = fmt.Errorf("unexpected values %v", values)
		}
		queryDone <- err
	}()
	select {
	case <-br.started:
	case <-time.After(time.Second):
		t.Fatal("query did not reach blocking row")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before in-flight query finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseQuery)
	if err := <-queryDone; err != nil {
		t.Fatalf("in-flight query error = %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close after query error = %v", err)
	}
	if br.closes != 1 {
		t.Fatalf("blocking stream closes = %d", br.closes)
	}
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WriteWithContext error = %v", err)
	}

	// Write 请求期间持有读锁，Close 必须等待其结束。
	startedWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	fw := &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		close(startedWrite)
		<-releaseWrite
		return nil
	}}
	db2 := newTestDB(&fakeQueryAPI{}, fw)
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- db2.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts)
	}()
	select {
	case <-startedWrite:
	case <-time.After(time.Second):
		t.Fatal("write did not start")
	}
	closeDone = make(chan error, 1)
	go func() { closeDone <- db2.Close() }()
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before in-flight write finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseWrite)
	if err := <-writeDone; err != nil {
		t.Fatalf("in-flight write error = %v", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("Close after write error = %v", err)
	}
	if err := db2.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrClientClosed) {
		t.Fatalf("closed WriteWithContext error = %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("second Close error = %v", err)
	}
}

func TestValidatePointFieldAndTagBoundaries(t *testing.T) {
	ctx := context.Background()
	fw := &fakeWriteAPI{}
	db := newTestDB(&fakeQueryAPI{}, fw)

	nilFieldPoint := write.NewPointWithMeasurement("m").AddField("f", 1)
	nilFieldPoint.FieldList()[0] = nil
	if err := db.WritePoint(&ctx, nilFieldPoint); !errors.Is(err, ErrNilField) {
		t.Fatalf("nil field element error = %v", err)
	}
	nilTagPoint := write.NewPointWithMeasurement("m").AddField("f", 1).AddTag("t", "v")
	nilTagPoint.TagList()[0] = nil
	if err := db.WritePoints(&ctx, nilTagPoint); !errors.Is(err, ErrNilTag) {
		t.Fatalf("nil tag element error = %v", err)
	}

	badValues := []struct {
		name  string
		value any
		want  error
	}{
		{"nil value", nil, ErrInvalidFieldValue},
		{"typed nil pointer", (*int)(nil), ErrInvalidFieldValue},
		{"typed nil map", map[string]any(nil), ErrInvalidFieldValue},
		{"typed nil slice", []byte(nil), ErrInvalidFieldValue},
		{"int8 unsupported", int8(2), ErrInvalidFieldType},
		{"uint unsupported", uint(4), ErrInvalidFieldType},
		{"NaN", math.NaN(), ErrInvalidFieldType},
		{"Inf", math.Inf(-1), ErrInvalidFieldType},
		{"non byte slice", []int{1}, ErrInvalidFieldType},
		{"struct", struct{}{}, ErrInvalidFieldType},
		{"complex", complex(1, 2), ErrInvalidFieldType},
		{"non nil pointer", new(int), ErrInvalidFieldType},
		{"uintptr", uintptr(1), ErrInvalidFieldType},
		{"non nil chan", make(chan int), ErrInvalidFieldType},
	}
	for _, tc := range badValues {
		point := write.NewPointWithMeasurement("m").AddField("f", 1)
		point.FieldList()[0].Value = tc.value
		err := db.WritePoint(&ctx, point)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s error = %v, want %v", tc.name, err, tc.want)
		}
		if tc.want == ErrInvalidFieldType && !errors.Is(err, ErrInvalidFieldValue) {
			t.Fatalf("%s should wrap ErrInvalidFieldValue: %v", tc.name, err)
		}
	}
	if len(fw.points) != 0 {
		t.Fatalf("invalid points should not reach write API: %+v", fw.points)
	}

	validValues := []any{true, int(1), int64(3), uint64(5), float32(1.5), float64(2.5), "s", []byte("b")}
	for _, value := range validValues {
		point := write.NewPointWithMeasurement("m").AddField("f", 1)
		point.FieldList()[0].Value = value
		if err := db.WritePoint(&ctx, point); err != nil {
			t.Fatalf("valid value %T error = %v", value, err)
		}
		if err := db.WritePoints(&ctx, point); err != nil {
			t.Fatalf("WritePoints valid value %T error = %v", value, err)
		}
	}
	if len(fw.points) != len(validValues)*2 {
		t.Fatalf("valid point writes = %d, want %d", len(fw.points), len(validValues)*2)
	}
}

var _ sql.Scanner = (*testScanner)(nil)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type closeCheckBody struct {
	mu       sync.Mutex
	data     []byte
	off      int
	reads    int
	closes   int
	closeErr error
}

func (b *closeCheckBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads++
	if b.off >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	return n, nil
}

func (b *closeCheckBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closes++
	return b.closeErr
}

func (b *closeCheckBody) closeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closes
}

func gzipTestCSV(t *testing.T, csvText string) []byte {
	t.Helper()
	var sb strings.Builder
	zw := gzip.NewWriter(&sb)
	if _, err := io.WriteString(zw, csvText); err != nil {
		t.Fatalf("gzip write error = %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close error = %v", err)
	}
	return []byte(sb.String())
}

func newResponseTrackingDB(t *testing.T, body *closeCheckBody, gzipped bool, afterResponse func()) *InfluxDBClient {
	t.Helper()
	transport := &trackedTransport{base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if afterResponse != nil {
			afterResponse()
		}
		header := http.Header{"Content-Type": []string{"text/csv"}}
		if gzipped {
			header.Set("Content-Encoding", "gzip")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     header,
			Body:       body,
			Request:    req,
		}, nil
	})}
	httpClient := &http.Client{Transport: transport}
	client := influxdb2.NewClientWithOptions("http://example.invalid", "token", influxdb2.DefaultOptions().SetHTTPClient(httpClient))
	t.Cleanup(client.Close)
	return &InfluxDBClient{
		Config:            &InfluxDBConfig{Org: "org", Bucket: "bucket"},
		Client:            client,
		QueryAPI:          client.QueryAPI("org"),
		org:               "org",
		useClientQueryAPI: true,
		httpClient:        httpClient,
	}
}

func TestQueryGzipClosesUnderlyingResponseBody(t *testing.T) {
	ctx := context.Background()

	t.Run("normal EOF", func(t *testing.T) {
		body := &closeCheckBody{data: gzipTestCSV(t, singleValueCSV("long", "1"))}
		db := newResponseTrackingDB(t, body, true, nil)
		var n int64
		if err := db.QueryWithContext(ctx, &n, "from()"); err != nil || n != 1 {
			t.Fatalf("Query() n=%d err=%v", n, err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})

	t.Run("non gzip normal EOF", func(t *testing.T) {
		body := &closeCheckBody{data: []byte(singleValueCSV("long", "1"))}
		db := newResponseTrackingDB(t, body, false, nil)
		var n int64
		if err := db.QueryWithContext(ctx, &n, "from()"); err != nil || n != 1 {
			t.Fatalf("Query() n=%d err=%v", n, err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})

	t.Run("mapping error", func(t *testing.T) {
		body := &closeCheckBody{data: gzipTestCSV(t, singleValueCSV("long", "300"))}
		db := newResponseTrackingDB(t, body, true, nil)
		var n int8
		if err := db.QueryWithContext(ctx, &n, "from()"); err == nil || !strings.Contains(err.Error(), "int8") {
			t.Fatalf("Query() error = %v, want int8 error", err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		body := &closeCheckBody{data: gzipTestCSV(t, singleValueCSV("long", "1"))}
		queryCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		db := newResponseTrackingDB(t, body, true, cancel)
		var n int64
		if err := db.QueryWithContext(queryCtx, &n, "from()"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Query() error = %v, want context.Canceled", err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})

	t.Run("normal close error surfaced", func(t *testing.T) {
		closeErr := errors.New("underlying close failed")
		body := &closeCheckBody{data: gzipTestCSV(t, singleValueCSV("long", "1")), closeErr: closeErr}
		db := newResponseTrackingDB(t, body, true, nil)
		var n int64
		if err := db.QueryWithContext(ctx, &n, "from()"); !errors.Is(err, closeErr) {
			t.Fatalf("Query() error = %v, want closeErr", err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})

	t.Run("stream parse error joins close error", func(t *testing.T) {
		closeErr := errors.New("underlying close failed")
		body := &closeCheckBody{data: gzipTestCSV(t, "a,b\n"), closeErr: closeErr}
		db := newResponseTrackingDB(t, body, true, nil)
		var n int64
		if err := db.QueryWithContext(ctx, &n, "from()"); !errors.Is(err, closeErr) || !strings.Contains(err.Error(), "parsing error") {
			t.Fatalf("Query() error = %v, want parse error + closeErr", err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})

	t.Run("invalid gzip response closes body", func(t *testing.T) {
		closeErr := errors.New("underlying close failed")
		body := &closeCheckBody{data: []byte("not-gzip"), closeErr: closeErr}
		db := newResponseTrackingDB(t, body, true, nil)
		var n int64
		if err := db.QueryWithContext(ctx, &n, "from()"); !errors.Is(err, closeErr) {
			t.Fatalf("Query() error = %v, want closeErr joined with gzip error", err)
		}
		if body.closeCount() != 1 {
			t.Fatalf("underlying body closes = %d, want 1", body.closeCount())
		}
	})
}

func TestTrackedTransportAndBodyHelpers(t *testing.T) {
	ctx := context.Background()
	baseErr := errors.New("transport failed")
	tr := &trackedTransport{base: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, baseErr
	})}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	if _, err := tr.RoundTrip(req); !errors.Is(err, baseErr) {
		t.Fatalf("RoundTrip() error = %v, want baseErr", err)
	}
	tr.base = roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })
	if resp, err := tr.RoundTrip(req); err != nil || resp != nil {
		t.Fatalf("RoundTrip(nil response) = (%v, %v), want nil/nil", resp, err)
	}
	tr.base = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK}, nil
	})
	if resp, err := tr.RoundTrip(req); err != nil || resp == nil || resp.Body != nil {
		t.Fatalf("RoundTrip(nil body) = (%+v, %v)", resp, err)
	}
	tr.CloseIdleConnections()

	tracker := &queryBodyTracker{}
	body := &closeCheckBody{data: []byte("x")}
	wrapped := tracker.track(body)
	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped Close() error = %v", err)
	}
	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped second Close() error = %v", err)
	}
	if err := tracker.closeUnclosed(); err != nil {
		t.Fatalf("closeUnclosed() after close error = %v", err)
	}
	if body.closeCount() != 1 {
		t.Fatalf("body closes = %d, want 1", body.closeCount())
	}

	closeErr := errors.New("close failed")
	openTracker := &queryBodyTracker{}
	openBody := &closeCheckBody{data: []byte("x"), closeErr: closeErr}
	openTracker.track(openBody)
	if err := openTracker.closeUnclosed(); !errors.Is(err, closeErr) {
		t.Fatalf("closeUnclosed() error = %v, want closeErr", err)
	}
	if openBody.closeCount() != 1 {
		t.Fatalf("open body closes = %d, want 1", openBody.closeCount())
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }

type closeErrCSVReader struct {
	data     []byte
	closed   int
	closeErr error
}

func (r *closeErrCSVReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
func (r *closeErrCSVReader) Close() error {
	r.closed++
	return r.closeErr
}

func TestInfluxDBRetryAndCancellationCoverage(t *testing.T) {
	if _, _, err := (*InfluxDBClient)(nil).beginOp(context.Background()); !errors.Is(err, ErrNilDB) {
		t.Fatalf("beginOp(nil) error = %v, want ErrNilDB", err)
	}
	if isRetryableWriteError(nil) || isRetryableWriteError(context.Canceled) || isRetryableWriteError(errors.New("plain")) {
		t.Fatal("non-retryable errors classified as retryable")
	}
	if !isRetryableWriteError(timeoutNetError{}) {
		t.Fatal("net timeout should be retryable")
	}

	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	ctx := context.Background()

	// writeRetries 负数归一为 1 次尝试
	var calls int
	fw := &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		calls++
		return nil
	}}
	db := newTestDB(&fakeQueryAPI{}, fw)
	db.writeRetries = -2
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); err != nil || calls != 1 {
		t.Fatalf("WriteWithContext retries<0 calls=%d err=%v", calls, err)
	}

	// 429 重试后成功（带 retryInterval）
	attempts := 0
	db = newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		attempts++
		if attempts == 1 {
			return &apihttp.Error{StatusCode: 429, Message: "busy"}
		}
		return nil
	}})
	db.writeRetries = 2
	db.retryInterval = time.Millisecond
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); err != nil || attempts != 2 {
		t.Fatalf("WriteWithContext retry attempts=%d err=%v", attempts, err)
	}

	// retryInterval=0 且 ctx 未取消，立即重试成功
	quick := 0
	db = newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		quick++
		if quick == 1 {
			return &apihttp.Error{StatusCode: 502, Message: "bad gateway"}
		}
		return nil
	}})
	db.writeRetries = 1
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); err != nil || quick != 2 {
		t.Fatalf("immediate retry quick=%d err=%v", quick, err)
	}

	// retryInterval 等待期间 ctx 取消
	retryCtx, cancelRetry := context.WithCancel(context.Background())
	started := make(chan struct{})
	called := false
	db = newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		if !called {
			called = true
			close(started)
			return &apihttp.Error{StatusCode: 503, Message: "unavailable"}
		}
		return nil
	}})
	db.writeRetries = 1
	db.retryInterval = time.Hour
	done := make(chan error, 1)
	go func() { done <- db.WriteWithContext(retryCtx, "m", nil, map[string]any{"f": 1}, ts) }()
	<-started
	// 等待重试进入定时器后取消
	time.Sleep(10 * time.Millisecond)
	cancelRetry()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("retry cancel error = %v, want context.Canceled", err)
	}

	// retryInterval=0 立即重试前 ctx 已取消
	ctxCancel, cancelNow := context.WithCancel(context.Background())
	db = newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		cancelNow()
		return &apihttp.Error{StatusCode: 500, Message: "err"}
	}})
	db.writeRetries = 1
	if err := db.WriteWithContext(ctxCancel, "m", nil, map[string]any{"f": 1}, ts); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry immediate cancel error = %v, want context.Canceled", err)
	}

	// 不可重试错误不重试
	calls = 0
	db = newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		calls++
		return &apihttp.Error{StatusCode: 400, Message: "bad"}
	}})
	db.writeRetries = 3
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); err == nil || calls != 1 {
		t.Fatalf("non-retryable calls=%d err=%v", calls, err)
	}

	// Query 映射循环检测 ctx 取消并关闭 result（含 Close 错误合并）
	bad := errors.New("close failed")
	reader := &closeErrCSVReader{data: []byte(singleValueCSV("long", "1")), closeErr: bad}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
		return api.NewQueryTableResult(reader), nil
	}}
	var v int64
	if err := newTestDB(q, &fakeWriteAPI{}).Query(&canceled, &v, "from()"); !errors.Is(err, context.Canceled) || !errors.Is(err, bad) {
		t.Fatalf("cancelled query error = %v", err)
	}

	// Query ctx 取消但 Close 正常
	reader2 := &closeErrCSVReader{data: []byte(singleValueCSV("long", "1"))}
	q = &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
		return api.NewQueryTableResult(reader2), nil
	}}
	if err := newTestDB(q, &fakeWriteAPI{}).Query(&canceled, &v, "from()"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled query close-nil error = %v", err)
	}

	// float32 NaN 校验分支
	point := write.NewPointWithMeasurement("m").AddField("f", int64(1))
	point.FieldList()[0].Value = float32(math.NaN())
	fw = &fakeWriteAPI{}
	if err := newTestDB(&fakeQueryAPI{}, fw).WritePointWithContext(ctx, point); !errors.Is(err, ErrInvalidFieldType) {
		t.Fatalf("float32 NaN error = %v, want ErrInvalidFieldType", err)
	}

	// Close 取消在途 Write 并等待其退出
	writeStarted := make(chan struct{})
	writeStopped := make(chan struct{})
	db = newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{writeFn: func(c context.Context, _ ...*write.Point) error {
		close(writeStarted)
		<-c.Done()
		close(writeStopped)
		return c.Err()
	}})
	writeErr := make(chan error, 1)
	go func() {
		writeErr <- db.WriteWithContext(context.Background(), "m", nil, map[string]any{"f": 1}, ts)
	}()
	<-writeStarted
	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel in-flight write")
	}
	if err := <-writeErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write error = %v, want context.Canceled", err)
	}
	<-writeStopped
}
func TestQueryCancellationCloseSlowStreamAndErrors(t *testing.T) {
	ctx := context.Background()
	closeErr := errors.New("close failed")
	slow := &slowChunkReader{
		chunks: [][]byte{[]byte(singleValueCSV("long", "1"))},
		slow:   2 * time.Second,
	}
	// slowChunkReader.Close 返回 nil，这里用包装类型同时记录 close 错误。
	closeTracking := &errorCloseReader{inner: slow, closeErr: closeErr}
	cancelCtx, cancel := context.WithCancel(ctx)
	q := &fakeQueryAPI{queryFn: func(qctx context.Context, _ string) (*api.QueryTableResult, error) {
		result := api.NewQueryTableResult(closeTracking)
		// 查询返回后、读取首行前取消：命中流式取消路径。
		cancel()
		return result, nil
	}}
	db := newTestDB(q, &fakeWriteAPI{})
	var values []int64
	start := time.Now()
	err := db.Query(&cancelCtx, &values, "from()")
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, closeErr) {
		t.Fatalf("cancelled query error = %v, want context.Canceled and closeErr", err)
	}
	if slow.reads != 1 || slow.closes != 1 || closeTracking.closes != 1 {
		t.Fatalf("slow reads=%d closes=%d wrapperCloses=%d, want 1/1/1", slow.reads, slow.closes, closeTracking.closes)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("cancelled query took %v, should not drain slow stream", elapsed)
	}
	if len(values) != 0 {
		t.Fatalf("cancelled query values = %v, want empty", values)
	}
}

type errorCloseReader struct {
	inner    *slowChunkReader
	closeErr error
	closes   int
}

func (r *errorCloseReader) Read(p []byte) (int, error) { return r.inner.Read(p) }
func (r *errorCloseReader) Close() error {
	r.closes++
	_ = r.inner.Close()
	return r.closeErr
}

func TestQueryMappingFailureLeavesDestinationUnchanged(t *testing.T) {
	ctx := context.Background()
	overflow := singleValueCSV("long", "300")
	multiOverflow := buildCSV(
		[]string{"_value"},
		[]string{"long"},
		[]string{"1"},
		[]string{"300"},
	)
	queryErr := func(csvText string, dest any) error {
		q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(csvText), nil
		}}
		return newTestDB(q, &fakeWriteAPI{}).Query(&ctx, dest, "from()")
	}

	single := int8(7)
	if err := queryErr(overflow, &single); err == nil {
		t.Fatal("expected single int8 overflow")
	}
	if single != 7 {
		t.Fatalf("single destination mutated on failure: %d", single)
	}

	slice := []int8{9, 10}
	if err := queryErr(multiOverflow, &slice); err == nil {
		t.Fatal("expected slice second-row overflow")
	}
	if len(slice) != 2 || slice[0] != 9 || slice[1] != 10 {
		t.Fatalf("slice destination partially mutated: %#v", slice)
	}

	type item struct {
		Value int8
	}
	items := []item{{Value: 9}}
	if err := queryErr(multiOverflow, &items); err == nil {
		t.Fatal("expected struct slice second-row overflow")
	}
	if len(items) != 1 || items[0].Value != 9 {
		t.Fatalf("struct slice destination partially mutated: %#v", items)
	}

	type structDest struct {
		Value int8
		Name  string
	}
	sd := structDest{Value: 7, Name: "old"}
	rowCSV := buildCSV(
		[]string{"Value", "Name"},
		[]string{"long", "string"},
		[]string{"300", "new"},
	)
	if err := queryErr(rowCSV, &sd); err == nil {
		t.Fatal("expected struct overflow")
	}
	if sd.Value != 7 || sd.Name != "old" {
		t.Fatalf("struct destination mutated on failure: %+v", sd)
	}

	val := int8(5)
	ptr := &val
	if err := queryErr(overflow, &ptr); err == nil {
		t.Fatal("expected pointer basic overflow")
	}
	if ptr != &val || val != 5 {
		t.Fatalf("pointer destination mutated on failure: val=%d ptr=%p want=%p", val, ptr, &val)
	}

	ptrSlice := []*int8{}
	first := int8(3)
	ptrSlice = append(ptrSlice, &first)
	if err := queryErr(multiOverflow, &ptrSlice); err == nil {
		t.Fatal("expected pointer slice second-row overflow")
	}
	if len(ptrSlice) != 1 || ptrSlice[0] != &first || first != 3 {
		t.Fatalf("pointer slice destination partially mutated: %#v", ptrSlice)
	}
}

func TestQueryEmptyPointerAndNestedResults(t *testing.T) {
	ctx := context.Background()
	empty := singleValueCSVEmpty()
	nonEmpty := singleValueCSV("long", "7")
	queryWith := func(csvText string, dest any) error {
		q := &fakeQueryAPI{queryFn: func(context.Context, string) (*api.QueryTableResult, error) {
			return newTableResult(csvText), nil
		}}
		return newTestDB(q, &fakeWriteAPI{}).Query(&ctx, dest, "from()")
	}

	var ptrs []*int64
	if err := queryWith(empty, &ptrs); err != nil || ptrs == nil || len(ptrs) != 0 {
		t.Fatalf("empty []*int64 = %#v err=%v, want non-nil empty", ptrs, err)
	}

	var slicePtr *[]int64
	if err := queryWith(empty, &slicePtr); err != nil || slicePtr != nil {
		t.Fatalf("empty *[]int64 = %#v err=%v, want nil", slicePtr, err)
	}
	if err := queryWith(nonEmpty, &slicePtr); err != nil || slicePtr == nil || len(*slicePtr) != 1 || (*slicePtr)[0] != 7 {
		t.Fatalf("non-empty *[]int64 = %#v err=%v", slicePtr, err)
	}

	var doublePtr **int64
	if err := queryWith(empty, &doublePtr); err != nil || doublePtr != nil {
		t.Fatalf("empty **int64 = %#v err=%v, want nil", doublePtr, err)
	}
	if err := queryWith(nonEmpty, &doublePtr); err != nil || doublePtr == nil || *doublePtr == nil || **doublePtr != 7 {
		t.Fatalf("non-empty **int64 = %#v err=%v", doublePtr, err)
	}

	var singlePtr *int64
	if err := queryWith(empty, &singlePtr); err != nil || singlePtr != nil {
		t.Fatalf("empty *int64 = %#v err=%v, want nil", singlePtr, err)
	}
}

type InfluxEmbeddedInt int

func TestStructFieldMapConflictsPriorityAnonymousAndBlankTags(t *testing.T) {
	type conflictInflux struct {
		A string `influx:"dup"`
		B string `influx:"dup"`
	}
	conflictJSON := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: reflect.TypeOf(""), Tag: reflect.StructTag(`json:"dup"`)},
		{Name: "B", Type: reflect.TypeOf(""), Tag: reflect.StructTag(`json:"dup"`)},
	})
	type conflictSQL struct {
		A string `sql:"dup"`
		B string `sql:"dup"`
	}
	type conflictInnerA struct{ Same string }
	type conflictInnerB struct{ Same string }
	type conflictName struct {
		conflictInnerA
		conflictInnerB
	}
	conflicts := []struct {
		name string
		typ  reflect.Type
		key  string
	}{
		{"influx", reflect.TypeOf(conflictInflux{}), "dup"},
		{"json", conflictJSON, "dup"},
		{"sql", reflect.TypeOf(conflictSQL{}), "dup"},
		{"name", reflect.TypeOf(conflictName{}), "same"},
	}
	for _, tc := range conflicts {
		fm := newStructFieldMap(tc.typ)
		if fm.err == nil || !strings.Contains(fm.err.Error(), "ambiguous struct field") || !strings.Contains(fm.err.Error(), tc.key) {
			t.Fatalf("%s conflict error = %v, want ambiguous %q", tc.name, fm.err, tc.key)
		}
	}

	// 同一字段跨表同名不冲突；不同字段跨表同深度按 influx > json > sql > name 选择。
	type crossTable struct {
		Influx string `influx:"col"`
		JSON   string `json:"col"`
		SQL    string `sql:"col"`
		Col    string
	}
	fm := newStructFieldMap(reflect.TypeOf(crossTable{}))
	if fm.err != nil {
		t.Fatalf("cross-table struct should not conflict: %v", fm.err)
	}
	meta, ok := fm.resolve("COL")
	if !ok || len(meta.index) != 1 || meta.index[0] != 0 {
		t.Fatalf("cross-table resolve(col) = %+v ok=%v, want influx field index 0", meta, ok)
	}
	type crossTableNoInflux struct {
		JSON string `json:"col"`
		SQL  string `sql:"col"`
		Col  string
	}
	meta, _ = newStructFieldMap(reflect.TypeOf(crossTableNoInflux{})).resolve("col")
	if len(meta.index) != 1 || meta.index[0] != 0 {
		t.Fatalf("cross-table resolve without influx = %+v, want json index 0", meta)
	}
	type crossTableOnlySQL struct {
		SQL string `sql:"col"`
		Col string
	}
	meta, _ = newStructFieldMap(reflect.TypeOf(crossTableOnlySQL{})).resolve("col")
	if len(meta.index) != 1 || meta.index[0] != 0 {
		t.Fatalf("cross-table resolve sql = %+v, want sql index 0", meta)
	}

	// 浅层低优先级字段仍然遮蔽深层高优先级字段。
	type deepInner struct {
		X string `influx:"x"`
	}
	type shallowOuter struct {
		deepInner
		X string `json:"x"`
	}
	meta, ok = newStructFieldMap(reflect.TypeOf(shallowOuter{})).resolve("x")
	if !ok || len(meta.index) != 1 || meta.index[0] != 1 {
		t.Fatalf("shallow override resolve = %+v ok=%v, want outer index 1", meta, ok)
	}

	// 匿名 time.Time 按普通标量字段 Time 处理，不展开其内部字段。
	type embeddedTimeRow struct {
		time.Time
		Value    int64  `influx:"_value"`
		Blank    string `json:" "`
		OmitOnly string `influx:" ,omitempty"`
		Spaced   string `json:"  spaced  "`
		Excluded string `json:"-" influx:"-"`
	}
	ft := reflect.TypeOf(embeddedTimeRow{})
	fm = newStructFieldMap(ft)
	if fm.err != nil {
		t.Fatalf("embedded time struct field map error = %v", fm.err)
	}
	meta, ok = fm.resolve("_time")
	if !ok || len(meta.index) != 1 || meta.index[0] != 0 || meta.typ != timeType {
		t.Fatalf("anonymous time.Time resolve(_time) = %+v typ=%v ok=%v", meta, meta.typ, ok)
	}
	if meta, ok = fm.resolve("time"); !ok || meta.index[0] != 0 {
		t.Fatalf("anonymous time.Time resolve(time) = %+v ok=%v", meta, ok)
	}
	if meta, ok = fm.resolve("_value"); !ok || meta.index[0] != 1 {
		t.Fatalf("_value resolve = %+v ok=%v", meta, ok)
	}
	if meta, ok = fm.resolve("blank"); !ok || meta.index[0] != 2 {
		t.Fatalf("blank tag should fall back to field name: %+v ok=%v", meta, ok)
	}
	if meta, ok = fm.resolve("omitonly"); !ok || meta.index[0] != 3 {
		t.Fatalf("blank whitespace tag should fall back to field name: %+v ok=%v", meta, ok)
	}
	if meta, ok = fm.resolve("spaced"); !ok || meta.index[0] != 4 {
		t.Fatalf("spaced tag should be trimmed: %+v ok=%v", meta, ok)
	}
	if _, ok = fm.resolve("excluded"); ok {
		t.Fatal("excluded field should not resolve")
	}
	if _, ok = fm.lookup(""); ok {
		t.Fatal("blank tag must not register empty key")
	}

	// 匿名非结构体（命名基础类型）按普通字段名处理。
	type embeddedIntRow struct {
		InfluxEmbeddedInt
		Name string
	}
	data := embeddedIntRow{InfluxEmbeddedInt: 5, Name: "n"}
	meta, ok = newStructFieldMap(reflect.TypeOf(data)).resolve("InfluxEmbeddedInt")
	if !ok || len(meta.index) != 1 || meta.index[0] != 0 || meta.typ != reflect.TypeOf(InfluxEmbeddedInt(0)) {
		t.Fatalf("anonymous non-struct resolve = %+v ok=%v", meta, ok)
	}
}

func TestWritePointNamedTypesAndWriteWithContextNormalization(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	fw := &fakeWriteAPI{}
	db := newTestDB(&fakeQueryAPI{}, fw)

	newPoint := func() *write.Point {
		return write.NewPointWithMeasurement("m").AddField("f", 1)
	}
	rejected := []struct {
		name  string
		value any
	}{
		{"named int", namedInt(1)},
		{"named uint", namedUint(2)},
		{"named float", namedFloat(1.5)},
		{"named string", namedString("s")},
		{"named bool", namedBool(true)},
		{"named bytes", namedBytes("b")},
		{"time.Time", ts},
		{"float32 +Inf", float32(math.Inf(1))},
		{"float64 -Inf", math.Inf(-1)},
	}
	for _, tc := range rejected {
		point := newPoint()
		point.FieldList()[0].Value = tc.value
		err := db.WritePoint(&ctx, point)
		if !errors.Is(err, ErrInvalidFieldType) || !errors.Is(err, ErrInvalidFieldValue) {
			t.Fatalf("WritePoint(%s) error = %v, want ErrInvalidFieldType wrapping ErrInvalidFieldValue", tc.name, err)
		}
		if err := db.WritePoints(&ctx, point); !errors.Is(err, ErrInvalidFieldType) {
			t.Fatalf("WritePoints(%s) error = %v, want ErrInvalidFieldType", tc.name, err)
		}
	}
	if len(fw.points) != 0 {
		t.Fatalf("rejected points reached write API: %+v", fw.points)
	}

	// WritePoint 空白 measurement/field key/tag key 校验。
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("  ").AddField("f", 1)); !errors.Is(err, ErrEmptyMeasurement) {
		t.Fatalf("blank point measurement error = %v", err)
	}
	blankFieldPoint := write.NewPointWithMeasurement("m").AddField("f", 1)
	blankFieldPoint.FieldList()[0].Key = "  "
	if err := db.WritePoint(&ctx, blankFieldPoint); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("blank point field key error = %v", err)
	}
	blankTagPoint := write.NewPointWithMeasurement("m").AddField("f", 1).AddTag("t", "v")
	blankTagPoint.TagList()[0].Key = "  "
	if err := db.WritePoint(&ctx, blankTagPoint); !errors.Is(err, ErrEmptyTagKey) {
		t.Fatalf("blank point tag key error = %v", err)
	}

	// WriteWithContext 规范化命名类型、接受 time.Time，并拒绝 ±Inf/空白 key。
	fields := map[string]any{
		"nint":    namedInt(-3),
		"nuint":   namedUint(7),
		"nfloat":  namedFloat(1.5),
		"nstring": namedString("ns"),
		"nbool":   namedBool(true),
		"nbytes":  namedBytes("ab"),
		"ctime":   ts,
	}
	if err := db.WriteWithContext(ctx, "m", map[string]string{"tag": "v"}, fields, ts); err != nil {
		t.Fatalf("WriteWithContext named/time fields error = %v", err)
	}
	if len(fw.points) != 1 || len(fw.points[0]) != 1 {
		t.Fatalf("normalized write points = %+v", fw.points)
	}
	gotFields := map[string]any{}
	for _, f := range fw.points[0][0].FieldList() {
		gotFields[f.Key] = f.Value
	}
	if gotFields["nint"] != int64(-3) || gotFields["nuint"] != uint64(7) || gotFields["nfloat"] != float64(1.5) ||
		gotFields["nstring"] != "ns" || gotFields["nbool"] != true || gotFields["nbytes"] != "ab" ||
		gotFields["ctime"] != ts.Format(time.RFC3339Nano) {
		t.Fatalf("normalized point fields = %#v", gotFields)
	}

	for _, bad := range []any{math.Inf(1), math.Inf(-1), float32(math.Inf(1)), float32(math.Inf(-1))} {
		if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": bad}, ts); !errors.Is(err, ErrInvalidFieldType) || !errors.Is(err, ErrInvalidFieldValue) {
			t.Fatalf("WriteWithContext(%v) error = %v", bad, err)
		}
	}
	if err := db.WriteWithContext(ctx, "  ", nil, map[string]any{"f": 1}, ts); !errors.Is(err, ErrEmptyMeasurement) {
		t.Fatalf("WriteWithContext blank measurement error = %v", err)
	}
	if err := db.WriteWithContext(ctx, "m", map[string]string{"  ": "v"}, map[string]any{"f": 1}, ts); !errors.Is(err, ErrEmptyTagKey) {
		t.Fatalf("WriteWithContext blank tag key error = %v", err)
	}
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"  ": 1}, ts); !errors.Is(err, ErrEmptyFields) {
		t.Fatalf("WriteWithContext blank field key error = %v", err)
	}
	if len(fw.points) != 1 {
		t.Fatalf("invalid WriteWithContext reached API: %+v", fw.points)
	}
}

type nonTimeoutNetError struct{}

func (nonTimeoutNetError) Error() string   { return "non-timeout" }
func (nonTimeoutNetError) Timeout() bool   { return false }
func (nonTimeoutNetError) Temporary() bool { return false }

type temporaryNetError struct{}

func (temporaryNetError) Error() string   { return "temporary" }
func (temporaryNetError) Timeout() bool   { return false }
func (temporaryNetError) Temporary() bool { return true }

func TestInfluxDBRetryMatrixAndAttemptCounts(t *testing.T) {
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	ctx := context.Background()
	point := write.NewPoint("m", nil, map[string]any{"f": 1}, ts)

	// 包装的 *apihttp.Error 429/5xx 可重试；net.Error Timeout=false 与 DeadlineExceeded 不可重试。
	cases := []struct {
		name       string
		err        error
		retryable  bool
		writeCalls int
	}{
		{"wrapped 429", fmt.Errorf("wrap: %w", &apihttp.Error{StatusCode: 429, Message: "busy"}), true, 3},
		{"wrapped 500", fmt.Errorf("wrap: %w", &apihttp.Error{StatusCode: 500, Message: "err"}), true, 3},
		{"wrapped 502", &apihttp.Error{StatusCode: 502, Message: "bad gateway"}, true, 3},
		{"wrapped 503", fmt.Errorf("wrap: %w", &apihttp.Error{StatusCode: 503, Message: "unavailable"}), true, 3},
		{"api 400", &apihttp.Error{StatusCode: 400, Message: "bad"}, false, 1},
		{"wrapped net timeout", fmt.Errorf("wrap: %w", timeoutNetError{}), true, 3},
		{"net temporary", temporaryNetError{}, true, 3},
		{"net non-timeout", nonTimeoutNetError{}, false, 1},
		{"wrapped net non-timeout", fmt.Errorf("wrap: %w", nonTimeoutNetError{}), false, 1},
		{"deadline exceeded", context.DeadlineExceeded, false, 1},
		{"wrapped deadline", fmt.Errorf("wrap: %w", context.DeadlineExceeded), false, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableWriteError(tc.err); got != tc.retryable {
				t.Fatalf("isRetryableWriteError(%v) = %v, want %v", tc.err, got, tc.retryable)
			}
			calls := 0
			fw := &fakeWriteAPI{pointErr: tc.err, recordErr: tc.err}
			db := newTestDB(&fakeQueryAPI{}, fw)
			db.writeRetries = 2
			err := db.WritePointWithContext(ctx, point)
			calls = fw.writeCalls
			if calls != tc.writeCalls {
				t.Fatalf("WritePointWithContext calls = %d, want %d", calls, tc.writeCalls)
			}
			if err == nil {
				t.Fatalf("WritePointWithContext err = nil, want %v", tc.err)
			}
		})
	}

	// 全部重试失败时按 MaxRetries+1 次尝试，且各写入入口次数精确。
	allFail := &apihttp.Error{StatusCode: 503, Message: "down"}
	for _, tc := range []struct {
		name  string
		call  func(*InfluxDBClient) error
		count func(*fakeWriteAPI) int
	}{
		{"WritePoint", func(db *InfluxDBClient) error { return db.WritePointWithContext(ctx, point) }, func(fw *fakeWriteAPI) int { return fw.writeCalls }},
		{"WritePoints", func(db *InfluxDBClient) error { return db.WritePointsWithContext(ctx, point, point) }, func(fw *fakeWriteAPI) int { return fw.writeCalls }},
		{"WriteRecord", func(db *InfluxDBClient) error { return db.WriteRecordWithContext(ctx, "m f=1") }, func(fw *fakeWriteAPI) int { return fw.lineCalls }},
	} {
		t.Run(tc.name+" all attempts", func(t *testing.T) {
			fw := &fakeWriteAPI{
				writeFn: func(context.Context, ...*write.Point) error { return fmt.Errorf("wrapped: %w", allFail) },
			}
			if tc.name == "WriteRecord" {
				fw.recordErr = fmt.Errorf("wrapped: %w", allFail)
			}
			db := newTestDB(&fakeQueryAPI{}, fw)
			db.writeRetries = 2
			err := tc.call(db)
			if !errors.Is(err, allFail) {
				t.Fatalf("%s error = %v, want wrapped apihttp error", tc.name, err)
			}
			if got := tc.count(fw); got != 3 {
				t.Fatalf("%s attempts = %d, want 3", tc.name, got)
			}
		})
	}

	// 真实退避等待时长不低于配置间隔。
	interval := 25 * time.Millisecond
	calls := 0
	fw := &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		calls++
		if calls < 2 {
			return &apihttp.Error{StatusCode: 500, Message: "retry"}
		}
		return nil
	}}
	db := newTestDB(&fakeQueryAPI{}, fw)
	db.writeRetries = 1
	db.retryInterval = interval
	start := time.Now()
	if err := db.WriteWithContext(ctx, "m", nil, map[string]any{"f": 1}, ts); err != nil {
		t.Fatalf("backoff write error = %v", err)
	}
	elapsed := time.Since(start)
	if calls != 2 {
		t.Fatalf("backoff calls = %d, want 2", calls)
	}
	if elapsed < interval-5*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("backoff elapsed = %v, want >= ~%v and < 2s", elapsed, interval)
	}

	// 退避等待期间到达 context deadline 返回 DeadlineExceeded。
	deadlineCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	fw = &fakeWriteAPI{writeFn: func(context.Context, ...*write.Point) error {
		return &apihttp.Error{StatusCode: 503, Message: "retry"}
	}}
	db = newTestDB(&fakeQueryAPI{}, fw)
	db.writeRetries = 2
	db.retryInterval = time.Hour
	start = time.Now()
	err := db.WriteWithContext(deadlineCtx, "m", nil, map[string]any{"f": 1}, ts)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("backoff deadline error = %v, want context.DeadlineExceeded", err)
	}
	if fw.writeCalls != 1 {
		t.Fatalf("backoff deadline calls = %d, want 1", fw.writeCalls)
	}
	if elapsed := time.Since(start); elapsed < 10*time.Millisecond || elapsed > time.Second {
		t.Fatalf("backoff deadline elapsed = %v", elapsed)
	}
}

func TestCloseCancelsInFlightQueryAndPingAndClosesOnce(t *testing.T) {
	ctx := context.Background()
	fc := &fakeInfluxClient{}
	tr := &trackingTransport{}
	var br *ctxBlockingReader
	queryCreated := make(chan struct{})
	q := &fakeQueryAPI{queryFn: func(qctx context.Context, _ string) (*api.QueryTableResult, error) {
		br = newCtxBlockingReader(qctx, singleValueCSV("long", "1"))
		close(queryCreated)
		return api.NewQueryTableResult(br), nil
	}}
	db := newTestDB(q, &fakeWriteAPI{})
	db.Client = fc
	db.httpClient = &http.Client{Transport: tr}

	queryDone := make(chan error, 1)
	var values []int64
	go func() { queryDone <- db.Query(&ctx, &values, "from()") }()
	select {
	case <-queryCreated:
	case <-time.After(time.Second):
		t.Fatal("query did not start")
	}
	select {
	case <-br.started:
	case <-time.After(time.Second):
		t.Fatal("query did not reach blocking read")
	}
	readsBefore := br.readCount()

	var wg sync.WaitGroup
	results := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- db.Close()
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("concurrent Close() error = %v, want nil", err)
		}
	}
	if fc.closeCnt != 1 || tr.closed != 1 {
		t.Fatalf("close counts client=%d httpIdle=%d, want 1/1", fc.closeCnt, tr.closed)
	}
	select {
	case err := <-queryDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled query error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel blocked query")
	}
	if br.closeCount() != 1 {
		t.Fatalf("stream closes = %d, want 1", br.closeCount())
	}
	readsAfter := br.readCount()
	if readsAfter > readsBefore+2 {
		// 允许阻塞 read 返回一次错误与一次关闭前探测，但不允许排空慢流。
		t.Fatalf("stream reads grew from %d to %d after cancellation", readsBefore, readsAfter)
	}
	time.Sleep(20 * time.Millisecond)
	if got := br.readCount(); got != readsAfter {
		t.Fatalf("stream kept reading after Close: %d -> %d", readsAfter, got)
	}
	if len(values) != 0 {
		t.Fatalf("cancelled query values = %v, want empty", values)
	}

	// Ping 阻塞在 ctx 上，Close 取消并等待其退出。
	pingStarted := make(chan struct{})
	fc2 := &fakeInfluxClient{pingFn: func(c context.Context) (bool, error) {
		close(pingStarted)
		<-c.Done()
		return false, c.Err()
	}}
	db2 := newTestDB(&fakeQueryAPI{}, &fakeWriteAPI{})
	db2.Client = fc2
	type pingResult struct {
		ok  bool
		err error
	}
	pingDone := make(chan pingResult, 1)
	go func() {
		ok, err := db2.PingWithContext(context.Background())
		pingDone <- pingResult{ok, err}
	}()
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		t.Fatal("Ping did not block")
	}
	closed := make(chan error, 1)
	go func() { closed <- db2.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close() during Ping error = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel blocked Ping")
	}
	res := <-pingDone
	if res.ok || !errors.Is(res.err, context.Canceled) {
		t.Fatalf("cancelled Ping = (%v, %v), want (false, context.Canceled)", res.ok, res.err)
	}
	if fc2.closeCnt != 1 {
		t.Fatalf("ping client closeCnt = %d, want 1", fc2.closeCnt)
	}
	if ok, err := db2.PingWithContext(context.Background()); ok || !errors.Is(err, ErrClientClosed) {
		t.Fatalf("Ping after Close = (%v, %v), want ErrClientClosed", ok, err)
	}
}

type ctxBlockingReader struct {
	ctx       context.Context
	first     []byte
	readOnce  bool
	started   chan struct{}
	startOnce sync.Once
	mu        sync.Mutex
	reads     int
	closes    int
}

func newCtxBlockingReader(ctx context.Context, first string) *ctxBlockingReader {
	return &ctxBlockingReader{ctx: ctx, first: []byte(first), started: make(chan struct{})}
}

func (r *ctxBlockingReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	r.reads++
	r.mu.Unlock()
	if !r.readOnce {
		r.readOnce = true
		return copy(p, r.first), nil
	}
	r.startOnce.Do(func() { close(r.started) })
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *ctxBlockingReader) Close() error {
	r.mu.Lock()
	r.closes++
	r.mu.Unlock()
	return nil
}

func (r *ctxBlockingReader) readCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func (r *ctxBlockingReader) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closes
}
