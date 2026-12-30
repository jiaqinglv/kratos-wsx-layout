//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data"
	"kratos-wsx-layout/internal/pkg/health"
	"kratos-wsx-layout/internal/server"
	"kratos-wsx-layout/internal/service"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
	sqlite "modernc.org/sqlite"
)

const testTimeout = 5 * time.Second

func init() {
	// ent 客户端根据驱动名称选择 dialect，并期望 sqlite 注册为 "sqlite3"；
	// modernc 注册的名称是 "sqlite"。
	sql.Register("sqlite3", &sqlite.Driver{})
}

type responseEnvelope struct {
	Code   int             `json:"code"`
	Status bool            `json:"status"`
	Meta   map[string]any  `json:"meta"`
	Data   json.RawMessage `json:"data"`
}

type testEnv struct {
	httpBaseURL string
	grpcAddr    string
	client      *http.Client
	data        *data.Data
}

// newSQLiteData 创建内存共享缓存 SQLite 的 Data，并使用共享 DDL helper 建表。
func newSQLiteData(t *testing.T) *data.Data {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dataConf := &conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", uuid.NewString()),
		},
	}
	d, cleanupData, err := data.NewData(dataConf, logger)
	if err != nil {
		t.Fatalf("data.NewData() error = %v", err)
	}
	t.Cleanup(cleanupData)
	createTodoSchema(t, d.DB(), "sqlite3")
	return d
}

// newTestEnv 使用内存 SQLite 数据库装配真实的 data、biz、service 和 server
// 层，并在临时端口启动两种传输。
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := newSQLiteData(t)

	usecase := biz.NewTodoUsecase(data.NewTodoRepo(d))
	svc := service.NewTodoService(usecase)

	serverConf := &conf.Server{
		Http: &conf.Server_HTTP{
			Addr:    "127.0.0.1:0",
			Timeout: durationpb.New(testTimeout),
		},
		Grpc: &conf.Server_GRPC{
			Addr:    "127.0.0.1:0",
			Timeout: durationpb.New(testTimeout),
		},
	}
	bc := &conf.Bootstrap{
		Server: serverConf,
		Security: &conf.Security{
			Cors: &conf.Security_Cors{
				Enabled:        true,
				AllowedOrigins: []string{"https://app.example"},
			},
			RequestId: &conf.Security_RequestId{Enabled: true, Header: "X-Request-ID"},
		},
		Idempotency: &conf.Idempotency{Enabled: true, Required: false, Ttl: durationpb.New(time.Minute)},
	}
	checker := health.New(health.Probe{Name: "database", Check: d.PingDatabase})
	httpSrv := server.NewHTTPServer(bc, svc, logger, noop.NewTracerProvider(), nil, checker, nil)
	grpcSrv := server.NewGRPCServer(bc, svc, logger, noop.NewTracerProvider(), nil, checker, nil)

	httpEndpoint, err := httpSrv.Endpoint()
	if err != nil {
		t.Fatalf("http server Endpoint() error = %v", err)
	}
	grpcEndpoint, err := grpcSrv.Endpoint()
	if err != nil {
		t.Fatalf("grpc server Endpoint() error = %v", err)
	}

	httpErr := make(chan error, 1)
	go func() { httpErr <- httpSrv.Start(context.Background()) }()
	grpcErr := make(chan error, 1)
	go func() { grpcErr <- grpcSrv.Start(context.Background()) }()

	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		if err := httpSrv.Stop(stopCtx); err != nil {
			t.Errorf("http server Stop() error = %v", err)
		}
		if err := grpcSrv.Stop(stopCtx); err != nil {
			t.Errorf("grpc server Stop() error = %v", err)
		}
		select {
		case err := <-httpErr:
			if err != nil {
				t.Errorf("http server Start() error = %v", err)
			}
		case <-time.After(testTimeout):
			t.Error("http server did not stop")
		}
		select {
		case err := <-grpcErr:
			if err != nil {
				t.Errorf("grpc server Start() error = %v", err)
			}
		case <-time.After(testTimeout):
			t.Error("grpc server did not stop")
		}
	})

	env := &testEnv{
		httpBaseURL: httpEndpoint.String(),
		grpcAddr:    grpcEndpoint.Host,
		client:      &http.Client{Timeout: testTimeout},
		data:        d,
	}
	env.waitReady(t)
	return env
}

// testContext 返回带统一测试超时的 context，并在测试结束时自动取消。
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// waitReady 阻塞直到 HTTP 传输可以接受请求。
func (e *testEnv) waitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		resp, err := e.client.Get(e.httpBaseURL + "/v1/todos/list")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("HTTP server not ready at %s: %v", e.httpBaseURL, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// doJSON 发送 JSON 请求，并可选将 JSON 响应解码到 out。返回状态码和原始
// body 供断言使用。
func (e *testEnv) doJSON(t *testing.T, method, path string, body, out any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, e.httpBaseURL+path, reader)
	if err != nil {
		t.Fatalf("http.NewRequest() error = %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s error = %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if out != nil && len(data) > 0 {
		var envelope responseEnvelope
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatalf("unmarshal response envelope %q: %v", data, err)
		}
		if len(envelope.Data) > 0 && string(envelope.Data) != "null" {
			if err := json.Unmarshal(envelope.Data, out); err != nil {
				t.Fatalf("unmarshal response data %q: %v", envelope.Data, err)
			}
		}
	}
	return resp.StatusCode, data
}
