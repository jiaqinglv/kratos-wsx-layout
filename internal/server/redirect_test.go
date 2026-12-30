package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/redirect"
	"kratos-wsx-layout/internal/service"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace/noop"
)

type redirectRepo struct {
	err error
}

func (r redirectRepo) FindByID(context.Context, uuid.UUID) (*biz.Todo, error) {
	return nil, r.err
}

func (r redirectRepo) ListTodos(context.Context, ...biz.ListOption) ([]*biz.Todo, error) {
	return nil, r.err
}

func (r redirectRepo) CreateTodo(context.Context, *biz.Todo) (*biz.Todo, error) {
	return nil, r.err
}

func (r redirectRepo) UpdateTodo(context.Context, uuid.UUID, biz.TodoPatch) (*biz.Todo, error) {
	return nil, r.err
}

func (r redirectRepo) DeleteTodo(context.Context, uuid.UUID) error {
	return r.err
}

func TestHTTPRedirectFromHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cases := []struct {
		name     string
		err      error
		status   int
		location string
	}{
		{"301", redirect.MovedPermanently("/v2/todos"), http.StatusMovedPermanently, "/v2/todos"},
		{"307", redirect.TemporaryRedirect("/v2/todos"), http.StatusTemporaryRedirect, "/v2/todos"},
		{"308", redirect.PermanentRedirect("/v2/todos"), http.StatusPermanentRedirect, "/v2/todos"},
		{"wrapped", fmt.Errorf("wrapped: %w", redirect.Found("/v2/todos")), http.StatusFound, "/v2/todos"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bc := &conf.Bootstrap{
				Server: &conf.Server{Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"}},
			}
			svc := service.NewTodoService(biz.NewTodoUsecase(redirectRepo{err: tc.err}))
			srv := NewHTTPServer(bc, svc, logger, noop.NewTracerProvider(), nil, nil, nil)

			req := httptest.NewRequest(http.MethodPost, "/v1/todos/create", strings.NewReader(`{"title":"moved"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if got := rec.Header().Get("Location"); got != tc.location {
				t.Fatalf("Location = %q, want %q", got, tc.location)
			}
			if strings.Contains(rec.Body.String(), `"status":false`) {
				t.Fatalf("redirect response unexpectedly wrapped in error envelope: %s", rec.Body.String())
			}
		})
	}
}
