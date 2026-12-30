package influxdb_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/database/dberr"
	dbpls "kratos-wsx-layout/internal/pkg/database/influxdb"
	apihttp "github.com/influxdata/influxdb-client-go/v2/api/http"
	"github.com/influxdata/influxdb-client-go/v2/api/write"
	"google.golang.org/protobuf/types/known/durationpb"
)

type capturedRequest struct {
	method          string
	path            string
	query           string
	auth            string
	ua              string
	contentType     string
	accept          string
	acceptEncoding  string
	contentEncoding string
	body            string
}

type captureServer struct {
	mu       sync.Mutex
	requests []capturedRequest
}

func (s *captureServer) add(req capturedRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
}

func (s *captureServer) all() []capturedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

const queryCSV = "#datatype,string,long,dateTime:RFC3339,string,string,double\n" +
	"#group,false,false,false,true,true,false\n" +
	"#default,_result,,,,,\n" +
	",result,table,_time,_measurement,_field,_value\n" +
	",,0,2024-01-02T03:04:05Z,cpu,usage,12.5\n"

func TestInfluxDBClientWithHTTPServer(t *testing.T) {
	cap := &captureServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.add(capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			auth:   r.Header.Get("Authorization"),
			ua:     r.Header.Get("User-Agent"),
			body:   string(body),
		})
		switch {
		case r.URL.Path == "/ping":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/api/v2/query"):
			w.Header().Set("Content-Type", "text/csv")
			_, _ = io.WriteString(w, queryCSV)
		case strings.HasSuffix(r.URL.Path, "/api/v2/write"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:    server.URL,
		Token:  "test-token",
		Org:    "test-org",
		Bucket: "test-bucket",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	if db.Config == nil || db.Config.ApplicationName != "kratos-wsx-layout/internal/pkg/database/influxdb" {
		t.Fatalf("config = %+v", db.Config)
	}

	type reading struct {
		Time        time.Time
		Measurement string
		Field       string
		Value       float64
	}
	ctx := context.Background()
	var rows []reading
	if err := db.QuerySql(&rows, `from(bucket:"test-bucket")`); err != nil {
		t.Fatalf("QuerySql() error = %v", err)
	}
	if len(rows) != 1 || rows[0].Value != 12.5 || rows[0].Measurement != "cpu" || rows[0].Time.Year() != 2024 {
		t.Fatalf("rows = %+v", rows)
	}
	var single reading
	if err := db.Query(&ctx, &single, `from(bucket:"test-bucket")`, map[string]any{"limit": 1}); err != nil {
		t.Fatalf("Query(map params) error = %v", err)
	}
	type queryParams struct {
		Limit int `json:"limit"`
	}
	if err := db.Query(&ctx, &single, `from(bucket:"test-bucket")`, queryParams{Limit: 1}); err != nil {
		t.Fatalf("Query(struct params) error = %v", err)
	}
	var singleMap map[string]any
	if err := db.Query(&ctx, &singleMap, `from(bucket:"test-bucket")`); err != nil {
		t.Fatalf("Query(map dest) error = %v", err)
	}
	if singleMap["_field"] != "usage" {
		t.Fatalf("map result = %#v", singleMap)
	}

	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := db.Write(&ctx, "cpu", map[string]string{"host": "h1"}, map[string]any{"usage": 12.5}, ts); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	point := write.NewPoint("cpu", map[string]string{"host": "h2"}, map[string]any{"usage": 1.5}, ts)
	if err := db.WritePoint(&ctx, point); err != nil {
		t.Fatalf("WritePoint() error = %v", err)
	}
	if err := db.WritePoints(&ctx, point, point); err != nil {
		t.Fatalf("WritePoints() error = %v", err)
	}
	if err := db.WriteRecord(&ctx, "cpu,host=h3 usage=2.5 1704164645000000000"); err != nil {
		t.Fatalf("WriteRecord() error = %v", err)
	}

	ok, err := db.Ping(&ctx)
	if err != nil || !ok {
		t.Fatalf("Ping() ok=%v err=%v", ok, err)
	}

	requests := cap.all()
	if len(requests) == 0 {
		t.Fatal("no requests captured")
	}
	var sawQuery, sawWrite, sawPing bool
	for _, req := range requests {
		if req.auth != "Token test-token" {
			t.Fatalf("authorization = %q", req.auth)
		}
		if !strings.Contains(req.ua, "kratos-wsx-layout/internal/pkg/database/influxdb") {
			t.Fatalf("user-agent = %q", req.ua)
		}
		switch {
		case req.path == "/ping":
			sawPing = true
		case strings.HasSuffix(req.path, "/api/v2/query"):
			sawQuery = true
			if !strings.Contains(req.query, "org=test-org") {
				t.Fatalf("query url = %q", req.query)
			}
			if !strings.Contains(req.body, `"query"`) {
				t.Fatalf("query body = %q", req.body)
			}
		case strings.HasSuffix(req.path, "/api/v2/write"):
			sawWrite = true
			if !strings.Contains(req.query, "bucket=test-bucket") || !strings.Contains(req.query, "org=test-org") {
				t.Fatalf("write url = %q", req.query)
			}
			if !strings.Contains(req.body, "cpu") {
				t.Fatalf("write body = %q", req.body)
			}
		}
	}
	if !sawQuery || !sawWrite || !sawPing {
		t.Fatalf("requests query=%v write=%v ping=%v", sawQuery, sawWrite, sawPing)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestInfluxDBClientHTTPErrorPropagation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"code":"invalid","message":"bad request"}`)
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:                 server.URL,
		Token:               "token",
		Org:                 "org",
		Bucket:              "bucket",
		Timeout:             durationpb.New(2 * time.Second),
		MaxIdleConns:        2,
		MaxIdleConnsPerHost: 1,
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	ctx := context.Background()

	if ok, err := db.Ping(&ctx); ok || err == nil {
		t.Fatalf("Ping() ok=%v err=%v", ok, err)
	}
	var rows []map[string]any
	if err := db.QuerySql(&rows, `from(bucket:"bucket")`); err == nil {
		t.Fatal("QuerySql() expected error")
	}
	if err := db.Query(&ctx, &rows, `from(bucket:"bucket")`, map[string]any{"x": 1}); err == nil {
		t.Fatal("Query(params) expected error")
	}
	ts := time.Now()
	if err := db.Write(&ctx, "m", nil, map[string]any{"f": 1}, ts); err == nil {
		t.Fatal("Write() expected error")
	}
	point := write.NewPoint("m", nil, map[string]any{"f": 1}, ts)
	if err := db.WritePoint(&ctx, point); err == nil {
		t.Fatal("WritePoint() expected error")
	}
	if err := db.WritePoints(&ctx, point); err == nil {
		t.Fatal("WritePoints() expected error")
	}
	if err := db.WriteRecord(&ctx, "m f=1"); err == nil {
		t.Fatal("WriteRecord() expected error")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestInfluxDBPublicValidationErrors(t *testing.T) {
	if _, err := dbpls.NewInfluxDBClient(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("nil config error = %v", err)
	}
	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: "http://127.0.0.1:8086", Token: "token", Org: "org", Bucket: "bucket",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	var nilDB *dbpls.InfluxDBClient
	if err := nilDB.QuerySql(&[]map[string]any{}, "from()"); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil receiver error = %v", err)
	}
	if err := db.QuerySql(nil, "from()"); !errors.Is(err, dbpls.ErrNilDestination) {
		t.Fatalf("nil destination error = %v", err)
	}
	ctx := context.Background()
	if err := db.Write(&ctx, "", nil, nil, time.Now()); !errors.Is(err, dbpls.ErrEmptyMeasurement) {
		t.Fatalf("empty measurement error = %v", err)
	}
	if _, err := (&dbpls.InfluxDBClient{}).Ping(&ctx); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil client error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestInfluxDBValidationAndContextErrors(t *testing.T) {
	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: "http://127.0.0.1:8086", Token: "token", Org: "org", Bucket: "bucket",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}()
	ctx := context.Background()
	ts := time.Now()
	if err := db.Write(&ctx, "m", map[string]string{" ": "v"}, map[string]any{"f": 1}, ts); !errors.Is(err, dbpls.ErrEmptyTagKey) {
		t.Fatalf("empty tag key error = %v", err)
	}
	if err := db.Write(&ctx, "m", nil, map[string]any{"f": struct{}{}}, ts); !errors.Is(err, dbpls.ErrInvalidFieldType) || !errors.Is(err, dbpls.ErrInvalidFieldValue) {
		t.Fatalf("invalid field type error = %v", err)
	}
	var nilPtr *int
	if err := db.Write(&ctx, "m", nil, map[string]any{"f": nilPtr}, ts); !errors.Is(err, dbpls.ErrInvalidFieldValue) {
		t.Fatalf("typed nil field error = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("").AddField("f", 1)); !errors.Is(err, dbpls.ErrEmptyMeasurement) {
		t.Fatalf("empty point measurement error = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("m")); !errors.Is(err, dbpls.ErrEmptyFields) {
		t.Fatalf("empty point fields error = %v", err)
	}
	var rows []map[string]any
	if err := db.QueryWithContext(nil, &rows, `from()`); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("QueryWithContext(nil) error = %v", err)
	}
	if err := db.QuerySqlContext(nil, &rows, `from()`); !errors.Is(err, dbpls.ErrNilContext) {
		t.Fatalf("QuerySqlContext(nil) error = %v", err)
	}
	var nilDB *dbpls.InfluxDBClient
	if err := nilDB.QuerySqlContext(ctx, &rows, `from()`); !errors.Is(err, dbpls.ErrNilDB) {
		t.Fatalf("nil QuerySqlContext() error = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("m").AddField("", 1)); !errors.Is(err, dbpls.ErrEmptyFields) {
		t.Fatalf("WritePoint empty field key error = %v", err)
	}
	if err := db.WritePoint(&ctx, write.NewPointWithMeasurement("m").AddField("f", 1).AddTag("", "v")); !errors.Is(err, dbpls.ErrEmptyTagKey) {
		t.Fatalf("WritePoint empty tag key error = %v", err)
	}
	if err := db.WritePointsWithContext(ctx, write.NewPointWithMeasurement("m")); !errors.Is(err, dbpls.ErrEmptyFields) {
		t.Fatalf("WritePoints empty field key error = %v", err)
	}
}

func TestInfluxDBSharedErrorsCrossPackage(t *testing.T) {
	cases := []struct {
		name string
		got  error
		want error
		msg  string
	}{
		{"ErrNilConfig", dbpls.ErrNilConfig, dberr.ErrNilConfig, "dbpls: config is nil"},
		{"ErrNilDB", dbpls.ErrNilDB, dberr.ErrNilDB, "dbpls: db is nil"},
		{"ErrNilContext", dbpls.ErrNilContext, dberr.ErrNilContext, "dbpls: context is nil"},
		{"ErrInvalidPoolConfig", dbpls.ErrInvalidPoolConfig, dberr.ErrInvalidPoolConfig, "dbpls: pool config is invalid: values must not be negative or overflow"},
		{"ErrInvalidTimeout", dbpls.ErrInvalidTimeout, dberr.ErrInvalidTimeout, "dbpls: timeout is invalid: must not be negative or overflow"},
		{"ErrEmptySQL", dbpls.ErrEmptySQL, dberr.ErrEmptySQL, "dbpls: sql is empty"},
		{"ErrNilDestination", dbpls.ErrNilDestination, dberr.ErrNilDestination, "dbpls: destination must be a non-nil pointer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.got, tc.want) || !errors.Is(tc.want, tc.got) {
				t.Fatalf("cross package errors.Is failed: %v vs %v", tc.got, tc.want)
			}
			if tc.got.Error() != tc.msg {
				t.Fatalf("message = %q, want %q", tc.got.Error(), tc.msg)
			}
		})
	}
	if _, err := dbpls.NewInfluxDBClient(nil); !errors.Is(err, dberr.ErrNilConfig) {
		t.Fatalf("NewInfluxDBClient(nil) dberr match error = %v", err)
	}
}

type lineProtocolInt int32
type lineProtocolUint uint16
type lineProtocolFloat float32
type lineProtocolString string
type lineProtocolBool bool
type lineProtocolBytes []byte

func TestInfluxDBWriteLineProtocolFieldTypes(t *testing.T) {
	cap := &captureServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.add(capturedRequest{method: r.Method, path: r.URL.Path, body: string(body)})
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: server.URL, Token: "token", Org: "org", Bucket: "bucket",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()

	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	fields := map[string]any{
		"aint":    lineProtocolInt(42),
		"auint":   lineProtocolUint(7),
		"afloat":  lineProtocolFloat(1.5),
		"abool":   lineProtocolBool(true),
		"astring": lineProtocolString("s"),
		"abytes":  lineProtocolBytes("bytes"),
		"araw":    []byte("raw"),
		"atime":   ts,
	}
	if err := db.WriteWithContext(context.Background(), "lp", nil, fields, ts); err != nil {
		t.Fatalf("WriteWithContext() error = %v", err)
	}
	requests := cap.all()
	if len(requests) != 1 {
		t.Fatalf("write requests = %d", len(requests))
	}
	body := requests[0].body
	for _, want := range []string{
		`aint=42i`, `auint=7u`, `afloat=1.5`, `abool=true`,
		`astring="s"`, `abytes="bytes"`, `araw="raw"`, `atime="2024-01-02T03:04:05Z"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("line protocol body %q missing %q", body, want)
		}
	}

	before := len(cap.all())
	var nilPtr *int
	invalidFields := []map[string]any{
		{"x": math.NaN()},
		{"x": math.Inf(1)},
		{"x": uintptr(1)},
		{"x": struct{}{}},
		{"x": []int{1}},
		{"x": nilPtr},
	}
	for _, invalid := range invalidFields {
		err := db.WriteWithContext(context.Background(), "lp", nil, invalid, ts)
		if !errors.Is(err, dbpls.ErrInvalidFieldValue) {
			t.Fatalf("invalid field %#v error = %v", invalid, err)
		}
	}
	point := write.NewPoint("lp", map[string]string{"host": "h"}, map[string]any{"f": 1}, ts)
	badPoint := write.NewPointWithMeasurement("lp").AddField("f", 1).AddTag("", "v")
	badPoints := []error{
		db.WriteWithContext(context.Background(), "", nil, map[string]any{"f": 1}, ts),
		db.WriteWithContext(context.Background(), "lp", map[string]string{" ": "v"}, map[string]any{"f": 1}, ts),
		db.WritePointWithContext(context.Background(), nil),
		db.WritePointWithContext(context.Background(), write.NewPointWithMeasurement("")),
		db.WritePointWithContext(context.Background(), write.NewPointWithMeasurement("lp")),
		db.WritePointWithContext(context.Background(), badPoint),
		db.WritePointsWithContext(context.Background()),
		db.WritePointsWithContext(context.Background(), point, nil),
	}
	for i, err := range badPoints {
		if err == nil {
			t.Fatalf("bad point case %d expected error", i)
		}
	}
	if len(cap.all()) != before {
		t.Fatalf("invalid writes should not send HTTP requests: before=%d after=%d", before, len(cap.all()))
	}
}

func TestInfluxDBQueryParamsHTTPValidation(t *testing.T) {
	cap := &captureServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.add(capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			body:   string(body),
		})
		w.Header().Set("Content-Type", "text/csv")
		_, _ = io.WriteString(w, queryCSV)
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: server.URL, Token: "token", Org: "org", Bucket: "bucket",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	when := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	var rows []map[string]any

	if err := db.QueryWithContext(ctx, &rows, `from(bucket:"bucket")`, map[string]any{
		"limit": 1,
		"t":     when,
	}); err != nil {
		t.Fatalf("QueryWithContext(map) error = %v", err)
	}
	mapBody := cap.all()[len(cap.all())-1].body
	for _, want := range []string{`"params"`, `"limit":1`, `"t":"2024-01-02T03:04:05Z"`} {
		if !strings.Contains(mapBody, want) {
			t.Fatalf("query map body %q missing %q", mapBody, want)
		}
	}

	ptrValue := 9
	type queryParams struct {
		Limit int       `json:"limit"`
		When  time.Time `json:"when"`
		Ptr   *int      `json:"ptr,omitempty"`
	}
	if err := db.QueryWithContext(ctx, &rows, `from(bucket:"bucket")`, queryParams{
		Limit: 5,
		When:  when,
		Ptr:   &ptrValue,
	}); err != nil {
		t.Fatalf("QueryWithContext(struct) error = %v", err)
	}
	structBody := cap.all()[len(cap.all())-1].body
	for _, want := range []string{`"params"`, `"limit":5`, `"when":"2024-01-02T03:04:05Z"`, `"ptr":9`} {
		if !strings.Contains(structBody, want) {
			t.Fatalf("query struct body %q missing %q", structBody, want)
		}
	}

	type badStruct struct {
		Bad chan int
	}
	type badHidden struct {
		hidden chan int
	}
	type embeddedParams struct {
		Base int
	}
	type embeddedOuter struct {
		embeddedParams
	}
	// 上游 checkParamsType 使用 reflect.VisibleFields，匿名嵌入字段本身是 struct
	// 类型，因此上游不支持匿名嵌入参数，这里在发出 HTTP 请求前统一拒绝。
	badPtr := 1
	badParams := []any{
		map[string]any{"x": &badPtr},
		map[string]any{"x": math.NaN()},
		map[string]any{"x": math.Inf(-1)},
		map[string]any{"x": nil},
		badStruct{Bad: make(chan int)},
		badHidden{hidden: make(chan int)},
		embeddedOuter{embeddedParams: embeddedParams{Base: 1}},
	}
	before := len(cap.all())
	for i, params := range badParams {
		err := db.QueryWithContext(ctx, &rows, `from(bucket:"bucket")`, params)
		if !errors.Is(err, dbpls.ErrInvalidQueryParams) {
			t.Fatalf("bad params case %d error = %v", i, err)
		}
	}
	if len(cap.all()) != before {
		t.Fatalf("invalid params should not send HTTP requests: before=%d after=%d", before, len(cap.all()))
	}
}

func TestInfluxDBStreamingNotTruncatedByConfigTimeout(t *testing.T) {
	const csvHeader = "#datatype,string,string,long\n" +
		"#group,false,false,false\n" +
		"#default,,,\n" +
		",_measurement,_field,_value\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/csv")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, csvHeader+",m,f,1\n")
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(120 * time.Millisecond)
		_, _ = io.WriteString(w, ",m,f,2\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: server.URL, Token: "token", Org: "org", Bucket: "bucket",
		Timeout: durationpb.New(40 * time.Millisecond),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()

	longCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var longValues []int64
	if err := db.QueryWithContext(longCtx, &longValues, `from(bucket:"bucket")`); err != nil {
		t.Fatalf("explicit long deadline QueryWithContext() error = %v", err)
	}
	if len(longValues) != 2 || longValues[0] != 1 || longValues[1] != 2 {
		t.Fatalf("streaming values = %#v", longValues)
	}

	var shortValues []int64
	if err := db.QuerySql(&shortValues, `from(bucket:"bucket")`); err == nil {
		t.Fatalf("QuerySql() should time out by configured context timeout, values=%#v", shortValues)
	}
}

func TestInfluxDBResponseHeaderTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "text/csv")
		_, _ = io.WriteString(w, queryCSV)
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: server.URL, Token: "token", Org: "org", Bucket: "bucket",
		Timeout: durationpb.New(40 * time.Millisecond),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()
	longCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var rows []map[string]any
	if err := db.QueryWithContext(longCtx, &rows, `from(bucket:"bucket")`); err == nil {
		t.Fatal("QueryWithContext() should fail on ResponseHeaderTimeout")
	}
}

func TestInfluxDBConcurrentOperations(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/ping":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/api/v2/query"):
			w.Header().Set("Content-Type", "text/csv")
			_, _ = io.WriteString(w, queryCSV)
		case strings.HasSuffix(r.URL.Path, "/api/v2/write"):
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: server.URL, Token: "token", Org: "org", Bucket: "bucket",
		Timeout: durationpb.New(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	errCh := make(chan error, 64)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				var rows []map[string]any
				if err := db.QuerySql(&rows, `from(bucket:"bucket")`); err != nil {
					errCh <- err
					continue
				}
				if len(rows) != 1 {
					errCh <- errors.New("unexpected query rows")
					continue
				}
				if err := db.WriteWithContext(ctx, "cpu", map[string]string{"host": "h"}, map[string]any{"usage": 1.5}, ts); err != nil {
					errCh <- err
					continue
				}
				if ok, err := db.PingWithContext(ctx); err != nil || !ok {
					errCh <- errors.New("ping failed")
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent operation error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := db.WriteWithContext(ctx, "cpu", nil, map[string]any{"f": 1}, ts); !errors.Is(err, dbpls.ErrClientClosed) {
		t.Fatalf("closed WriteWithContext error = %v", err)
	}
}

func TestInfluxDBWriteOptionsHTTP(t *testing.T) {
	cap := &captureServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.add(capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			auth:   r.Header.Get("Authorization"),
			body:   string(body),
		})
		if strings.HasSuffix(r.URL.Path, "/api/v2/write") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	conf := &dbpls.InfluxDBConfig{
		URL:    server.URL,
		Token:  "token",
		Org:    "org",
		Bucket: "bucket",
		WriteOptions: &dbpls.WriteOptions{
			Precision:        "ms",
			DefaultTags:      map[string]string{"env": "prod"},
			MaxRetries:       2,
			RetryInterval:    15,
			RetryBufferLimit: 1500,
		},
	}
	db, err := dbpls.NewInfluxDBClient(conf)
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()
	if db.Config.WriteOptions == conf.WriteOptions || db.Config.WriteOptions == nil {
		t.Fatal("config write options should be deeply copied")
	}
	wo := db.Client.Options().WriteOptions()
	if wo.Precision() != time.Millisecond || wo.MaxRetries() != 2 || wo.RetryInterval() != 15 ||
		wo.RetryBufferLimit() != 1500 || wo.DefaultTags()["env"] != "prod" {
		t.Fatalf("write options = precision=%v retries=%d interval=%d buffer=%d tags=%v",
			wo.Precision(), wo.MaxRetries(), wo.RetryInterval(), wo.RetryBufferLimit(), wo.DefaultTags())
	}
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := db.WriteWithContext(context.Background(), "cpu", map[string]string{"host": "h1"}, map[string]any{"usage": 1.5}, ts); err != nil {
		t.Fatalf("WriteWithContext() error = %v", err)
	}
	requests := cap.all()
	if len(requests) != 1 {
		t.Fatalf("write requests = %d", len(requests))
	}
	if !strings.Contains(requests[0].query, "precision=ms") {
		t.Fatalf("write query = %q, want precision=ms", requests[0].query)
	}
	body := requests[0].body
	if !strings.Contains(body, "env=prod") || !strings.Contains(body, "1704164645000") {
		t.Fatalf("write body = %q, want default tag and millisecond timestamp", body)
	}

	badPrecision := &dbpls.InfluxDBConfig{
		URL: "http://127.0.0.1:8086", Token: "token", Org: "org", Bucket: "bucket",
		WriteOptions: &dbpls.WriteOptions{Precision: "bad"},
	}
	if _, err := dbpls.NewInfluxDBClient(badPrecision); !errors.Is(err, dbpls.ErrInvalidPrecision) {
		t.Fatalf("invalid precision error = %v", err)
	}
	badRetries := &dbpls.InfluxDBConfig{
		URL: "http://127.0.0.1:8086", Token: "token", Org: "org", Bucket: "bucket",
		WriteOptions: &dbpls.WriteOptions{MaxRetries: -1},
	}
	if _, err := dbpls.NewInfluxDBClient(badRetries); !errors.Is(err, dbpls.ErrInvalidWriteOptions) {
		t.Fatalf("invalid retry options error = %v", err)
	}
}

func TestInfluxDBConcurrentQueriesDoNotSerializeHeaders(t *testing.T) {
	var mu sync.Mutex
	arrived := 0
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAll()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/v2/query") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		arrived++
		if arrived == 2 {
			releaseAll()
		}
		mu.Unlock()
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		w.Header().Set("Content-Type", "text/csv")
		_, _ = io.WriteString(w, queryCSV)
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL: server.URL, Token: "token", Org: "org", Bucket: "bucket",
		Timeout: durationpb.New(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var rows []map[string]any
			errCh <- db.QueryWithContext(ctx, &rows, `from(bucket:"bucket")`)
		}()
	}
	serialized := false
	select {
	case <-release:
	case <-time.After(300 * time.Millisecond):
		serialized = true
		releaseAll()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent query error = %v", err)
		}
	}
	if serialized {
		t.Fatal("concurrent queries serialized while waiting for response headers")
	}
}
func gunzipString(t *testing.T, raw string) string {
	t.Helper()
	zr, err := gzip.NewReader(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v", err)
	}
	defer func() { _ = zr.Close() }()
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip read error = %v", err)
	}
	return string(decoded)
}

func TestInfluxDBHTTPRequestContract(t *testing.T) {
	cap := &captureServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.add(capturedRequest{
			method:          r.Method,
			path:            r.URL.Path,
			query:           r.URL.RawQuery,
			auth:            r.Header.Get("Authorization"),
			ua:              r.Header.Get("User-Agent"),
			contentType:     r.Header.Get("Content-Type"),
			accept:          r.Header.Get("Accept"),
			acceptEncoding:  r.Header.Get("Accept-Encoding"),
			contentEncoding: r.Header.Get("Content-Encoding"),
			body:            string(body),
		})
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/query"):
			w.Header().Set("Content-Type", "text/csv")
			_, _ = io.WriteString(w, queryCSV)
		case strings.HasSuffix(r.URL.Path, "/api/v2/write"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:    server.URL,
		Token:  "token",
		Org:    "org",
		Bucket: "bucket",
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	flux := `from(bucket:"bucket") |> range(start: -1h)`
	var rows []map[string]any
	if err := client.QueryWithContext(ctx, &rows, flux, map[string]any{
		"limit":   5,
		"when":    ts,
		"label":   "cpu",
		"enabled": true,
	}); err != nil {
		t.Fatalf("QueryWithContext() error = %v", err)
	}
	if len(rows) != 1 || rows[0]["_value"] != 12.5 {
		t.Fatalf("query rows = %#v", rows)
	}

	type structParams struct {
		Limit int    `json:"limit"`
		Label string `json:"label"`
	}
	if err := client.QueryWithContext(ctx, &rows, flux, structParams{Limit: 7, Label: "disk"}); err != nil {
		t.Fatalf("QueryWithContext(struct params) error = %v", err)
	}

	if err := client.WriteWithContext(ctx, "cpu", map[string]string{"host": "h1"}, map[string]any{"usage": 12.5}, ts); err != nil {
		t.Fatalf("WriteWithContext() error = %v", err)
	}

	requests := cap.all()
	if len(requests) != 3 {
		t.Fatalf("captured %d requests, want 3: %+v", len(requests), requests)
	}
	queryReq := requests[0]
	if queryReq.method != http.MethodPost || queryReq.path != "/api/v2/query" || queryReq.query != "org=org" {
		t.Fatalf("query method/path/query = %s %s %q", queryReq.method, queryReq.path, queryReq.query)
	}
	if queryReq.contentType != "application/json" || queryReq.acceptEncoding != "gzip" {
		t.Fatalf("query headers content-type=%q accept-encoding=%q", queryReq.contentType, queryReq.acceptEncoding)
	}
	if queryReq.auth != "Token token" || !strings.Contains(queryReq.ua, "kratos-wsx-layout/internal/pkg/database/influxdb") {
		t.Fatalf("query auth/ua = %q / %q", queryReq.auth, queryReq.ua)
	}
	wantQueryBody := `{
		"dialect": {
			"annotations": ["datatype", "group", "default"],
			"delimiter": ",",
			"header": true
		},
		"query": "from(bucket:\"bucket\") |> range(start: -1h)",
		"type": "flux",
		"params": {
			"enabled": true,
			"label": "cpu",
			"limit": 5,
			"when": "2024-01-02T03:04:05Z"
		}
	}`
	var gotQueryJSON, wantQueryJSON any
	if err := json.Unmarshal([]byte(queryReq.body), &gotQueryJSON); err != nil {
		t.Fatalf("query body is not JSON: %v (%q)", err, queryReq.body)
	}
	if err := json.Unmarshal([]byte(wantQueryBody), &wantQueryJSON); err != nil {
		t.Fatalf("expected query JSON invalid: %v", err)
	}
	if !reflect.DeepEqual(gotQueryJSON, wantQueryJSON) {
		t.Fatalf("query JSON = %s, want %s", queryReq.body, wantQueryBody)
	}

	structReq := requests[1]
	var structJSON map[string]any
	if err := json.Unmarshal([]byte(structReq.body), &structJSON); err != nil {
		t.Fatalf("struct query body JSON error = %v", err)
	}
	wantParams := map[string]any{"limit": float64(7), "label": "disk"}
	if !reflect.DeepEqual(structJSON["params"], wantParams) {
		t.Fatalf("struct query params = %#v, want %#v", structJSON["params"], wantParams)
	}

	writeReq := requests[2]
	if writeReq.method != http.MethodPost || writeReq.path != "/api/v2/write" ||
		writeReq.query != "bucket=bucket&org=org&precision=ns" {
		t.Fatalf("write method/path/query = %s %s %q", writeReq.method, writeReq.path, writeReq.query)
	}
	if writeReq.contentEncoding != "" {
		t.Fatalf("write content-encoding without UseGZip = %q, want empty", writeReq.contentEncoding)
	}
	if writeReq.auth != "Token token" || !strings.Contains(writeReq.ua, "kratos-wsx-layout/internal/pkg/database/influxdb") {
		t.Fatalf("write auth/ua = %q / %q", writeReq.auth, writeReq.ua)
	}
	wantLine := "cpu,host=h1 usage=12.5 1704164645000000000"
	if got := strings.TrimSuffix(writeReq.body, "\n"); got != wantLine {
		t.Fatalf("write line protocol = %q, want %q", writeReq.body, wantLine)
	}
	if writeReq.body != wantLine+"\n" {
		t.Fatalf("write body newline contract = %q, want %q", writeReq.body, wantLine+"\n")
	}
}

func TestInfluxDBUseGZipAndRetryBodyConsistency(t *testing.T) {
	cap := &captureServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.add(capturedRequest{
			method:          r.Method,
			path:            r.URL.Path,
			query:           r.URL.RawQuery,
			contentType:     r.Header.Get("Content-Type"),
			acceptEncoding:  r.Header.Get("Accept-Encoding"),
			contentEncoding: r.Header.Get("Content-Encoding"),
			body:            string(body),
		})
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/query"):
			var buf strings.Builder
			zw := gzip.NewWriter(&buf)
			_, _ = io.WriteString(zw, queryCSV)
			_ = zw.Close()
			w.Header().Set("Content-Type", "text/csv")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(w, buf.String())
		case strings.HasSuffix(r.URL.Path, "/api/v2/write"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	client, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:     server.URL,
		Token:   "token",
		Org:     "org",
		Bucket:  "bucket",
		UseGZip: true,
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	ctx := context.Background()
	var rows []map[string]any
	if err := client.QueryWithContext(ctx, &rows, `from(bucket:"bucket")`); err != nil {
		t.Fatalf("gzip QueryWithContext() error = %v", err)
	}
	if len(rows) != 1 || rows[0]["_value"] != 12.5 {
		t.Fatalf("gzip query rows = %#v", rows)
	}
	if err := client.WriteWithContext(ctx, "cpu", map[string]string{"host": "h1"}, map[string]any{"usage": 12.5}, ts); err != nil {
		t.Fatalf("gzip WriteWithContext() error = %v", err)
	}
	requests := cap.all()
	if len(requests) != 2 {
		t.Fatalf("captured %d requests, want 2", len(requests))
	}
	if requests[0].method != http.MethodPost || requests[0].path != "/api/v2/query" ||
		requests[0].contentType != "application/json" || requests[0].acceptEncoding != "gzip" {
		t.Fatalf("gzip query request headers = %+v", requests[0])
	}
	writeReq := requests[1]
	if writeReq.method != http.MethodPost || writeReq.path != "/api/v2/write" ||
		writeReq.query != "bucket=bucket&org=org&precision=ns" {
		t.Fatalf("gzip write request line = %+v", writeReq)
	}
	if writeReq.contentEncoding != "gzip" {
		t.Fatalf("gzip write content-encoding = %q, want gzip", writeReq.contentEncoding)
	}
	wantLine := "cpu,host=h1 usage=12.5 1704164645000000000\n"
	if decoded := gunzipString(t, writeReq.body); decoded != wantLine {
		t.Fatalf("gzip write decoded body = %q, want %q", decoded, wantLine)
	}

	// 重试时每次请求体保持一致。
	var mu sync.Mutex
	var attempts []capturedRequest
	attemptCount := 0
	retryServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		attemptCount++
		attempt := attemptCount
		attempts = append(attempts, capturedRequest{
			method:          r.Method,
			path:            r.URL.Path,
			query:           r.URL.RawQuery,
			contentType:     r.Header.Get("Content-Type"),
			acceptEncoding:  r.Header.Get("Accept-Encoding"),
			contentEncoding: r.Header.Get("Content-Encoding"),
			body:            string(body),
		})
		mu.Unlock()
		if attempt < 3 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"unavailable","message":"retry me"}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer retryServer.Close()
	retryClient, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:     retryServer.URL,
		Token:   "token",
		Org:     "org",
		Bucket:  "bucket",
		UseGZip: true,
		WriteOptions: &dbpls.WriteOptions{
			MaxRetries:    2,
			RetryInterval: 2,
		},
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient(retry) error = %v", err)
	}
	defer func() { _ = retryClient.Close() }()
	if err := retryClient.WriteWithContext(ctx, "cpu", map[string]string{"host": "h1"}, map[string]any{"usage": 12.5}, ts); err != nil {
		t.Fatalf("retry WriteWithContext() error = %v", err)
	}
	mu.Lock()
	retryRequests := append([]capturedRequest(nil), attempts...)
	mu.Unlock()
	if len(retryRequests) != 3 {
		t.Fatalf("retry requests = %d, want 3", len(retryRequests))
	}
	firstBody := gunzipString(t, retryRequests[0].body)
	if firstBody != wantLine {
		t.Fatalf("first retry decoded body = %q, want %q", firstBody, wantLine)
	}
	for i, req := range retryRequests {
		if req.method != http.MethodPost || req.path != "/api/v2/write" ||
			req.query != "bucket=bucket&org=org&precision=ns" || req.contentEncoding != "gzip" {
			t.Fatalf("retry request %d = %+v", i, req)
		}
		if body := gunzipString(t, req.body); body != firstBody {
			t.Fatalf("retry request %d body = %q, want %q", i, body, firstBody)
		}
	}
}

func TestInfluxDBHTTPErrorAsAPIHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/write"):
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"code":"too many requests","message":"rate limited"}`)
		case strings.HasSuffix(r.URL.Path, "/api/v2/query"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"code":"internal","message":"boom"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:          server.URL,
		Token:        "token",
		Org:          "org",
		Bucket:       "bucket",
		WriteOptions: &dbpls.WriteOptions{MaxRetries: 0},
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	err = client.WriteWithContext(ctx, "cpu", nil, map[string]any{"f": 1}, ts)
	var apiErr *apihttp.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("WriteWithContext error = %v (%T), want *apihttp.Error", err, err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != 7 ||
		apiErr.Code != "too many requests" || apiErr.Message != "rate limited" {
		t.Fatalf("write apihttp.Error = %+v", *apiErr)
	}
	if !strings.Contains(err.Error(), "too many requests: rate limited") {
		t.Fatalf("write error text = %q", err.Error())
	}

	var rows []map[string]any
	err = client.QueryWithContext(ctx, &rows, `from(bucket:"bucket")`)
	apiErr = nil
	if !errors.As(err, &apiErr) {
		t.Fatalf("QueryWithContext error = %v (%T), want *apihttp.Error", err, err)
	}
	if apiErr.StatusCode != http.StatusInternalServerError || apiErr.Code != "internal" || apiErr.Message != "boom" {
		t.Fatalf("query apihttp.Error = %+v", *apiErr)
	}
}

func TestInfluxDBRetryHTTPAttemptsAndErrors(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		attempts++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"code":"bad gateway","message":"down"}`)
	}))
	defer server.Close()

	client, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:    server.URL,
		Token:  "token",
		Org:    "org",
		Bucket: "bucket",
		WriteOptions: &dbpls.WriteOptions{
			MaxRetries:    2,
			RetryInterval: 1,
		},
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()
	ctx := context.Background()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	err = client.WriteWithContext(ctx, "cpu", nil, map[string]any{"f": 1}, ts)
	var apiErr *apihttp.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("retry final error = %v, apiErr=%+v", err, apiErr)
	}
	mu.Lock()
	gotAttempts := attempts
	mu.Unlock()
	if gotAttempts != 3 {
		t.Fatalf("HTTP retry attempts = %d, want 3", gotAttempts)
	}
}
func TestInfluxDBCloseCancelsBlockedQueryAndPingHTTP(t *testing.T) {
	const csvHeader = "#datatype,string,string,long\n" +
		"#group,false,false,false\n" +
		"#default,,,\n" +
		",_measurement,_field,_value\n"
	queryArrived := make(chan struct{})
	queryCanceled := make(chan struct{})
	pingArrived := make(chan struct{})
	pingCanceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/query"):
			w.Header().Set("Content-Type", "text/csv")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, csvHeader+",m,f,1\n")
			if flusher != nil {
				flusher.Flush()
			}
			close(queryArrived)
			<-r.Context().Done()
			close(queryCanceled)
		case r.URL.Path == "/ping":
			close(pingArrived)
			<-r.Context().Done()
			close(pingCanceled)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	db, err := dbpls.NewInfluxDBClient(&dbpls.InfluxDBConfig{
		URL:     server.URL,
		Token:   "token",
		Org:     "org",
		Bucket:  "bucket",
		Timeout: durationpb.New(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("NewInfluxDBClient() error = %v", err)
	}

	queryDone := make(chan error, 1)
	go func() {
		var rows []map[string]any
		queryDone <- db.QueryWithContext(context.Background(), &rows, `from(bucket:"bucket")`)
	}()
	select {
	case <-queryArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("query request did not arrive")
	}

	type pingResult struct {
		ok  bool
		err error
	}
	pingDone := make(chan pingResult, 1)
	go func() {
		ok, err := db.PingWithContext(context.Background())
		pingDone <- pingResult{ok, err}
	}()
	select {
	case <-pingArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("ping request did not arrive")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not cancel blocked Query/Ping")
	}
	select {
	case err := <-queryDone:
		if err == nil {
			t.Fatal("blocked Query() returned nil error after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Query() did not return after Close")
	}
	select {
	case res := <-pingDone:
		if res.ok || res.err == nil {
			t.Fatalf("blocked Ping() = (%v, %v), want false/error after Close", res.ok, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Ping() did not return after Close")
	}
	select {
	case <-queryCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("query request context was not canceled")
	}
	select {
	case <-pingCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("ping request context was not canceled")
	}

	var rows []map[string]any
	if err := db.QueryWithContext(context.Background(), &rows, `from(bucket:"bucket")`); !errors.Is(err, dbpls.ErrClientClosed) {
		t.Fatalf("Query after Close error = %v, want ErrClientClosed", err)
	}
}
