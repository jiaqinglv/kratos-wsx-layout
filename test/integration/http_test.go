//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/data"
	"github.com/google/uuid"
)

func TestHTTPTodoLifecycle(t *testing.T) {
	env := newTestEnv(t)

	var created v1.Todo
	status, body := env.doJSON(t, http.MethodPost, "/v1/todos/create", map[string]any{
		"title":   "integration",
		"content": "http",
	}, &created)
	if status != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", status, body)
	}
	if created.GetId() == "" || created.GetTitle() != "integration" {
		t.Fatalf("created todo id=%q title=%q", created.GetId(), created.GetTitle())
	}

	var got v1.Todo
	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/"+created.GetId(), nil, &got)
	if status != http.StatusOK {
		t.Fatalf("get status = %d, body = %s", status, body)
	}
	if got.GetId() != created.GetId() || got.GetContent() != "http" {
		t.Fatalf("got todo id=%q content=%q", got.GetId(), got.GetContent())
	}

	var set v1.TodoSet
	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/list?page_size=10", nil, &set)
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", status, body)
	}
	if len(set.GetTodos()) != 1 || set.GetTodos()[0].GetId() != created.GetId() {
		t.Fatalf("listed todos = %+v", set.GetTodos())
	}

	missingID := uuid.NewString()
	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/"+missingID, nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("missing get status = %d, want 404, body = %s", status, body)
	}
	var errEnvelope responseEnvelope
	if err := json.Unmarshal(body, &errEnvelope); err != nil {
		t.Fatalf("unmarshal error envelope %q: %v", body, err)
	}
	if errEnvelope.Code != http.StatusNotFound || errEnvelope.Status {
		t.Fatalf("error envelope = %+v", errEnvelope)
	}
	var errData struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(errEnvelope.Data, &errData); err != nil {
		t.Fatalf("error data = %s: %v", errEnvelope.Data, err)
	}
	if errData.Reason != "TODO_NOT_FOUND" {
		t.Fatalf("error reason = %v, want TODO_NOT_FOUND", errData.Reason)
	}

	status, body = env.doJSON(t, http.MethodDelete, "/v1/todos/"+created.GetId(), nil, nil)
	if status != http.StatusOK {
		t.Fatalf("delete status = %d, body = %s", status, body)
	}
	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/"+created.GetId(), nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("get after delete status = %d, want 404, body = %s", status, body)
	}
}

func TestHTTPListFilterOrderPaginationAndZeroMaskUpdate(t *testing.T) {
	env := newTestEnv(t)
	for _, title := range []string{"alpha", "bravo", "charlie"} {
		status, body := env.doJSON(t, http.MethodPost, "/v1/todos/create", map[string]any{
			"title":     title,
			"content":   "content " + title,
			"completed": true,
		}, nil)
		if status != http.StatusOK {
			t.Fatalf("create %s status = %d, body = %s", title, status, body)
		}
	}

	query := "/v1/todos/list?page_size=1&order_by=" + url.QueryEscape("title desc") +
		"&filter=" + url.QueryEscape(`title >= "bravo"`)
	var first v1.TodoSet
	status, body := env.doJSON(t, http.MethodGet, query, nil, &first)
	if status != http.StatusOK {
		t.Fatalf("list first page status = %d, body = %s", status, body)
	}
	if len(first.GetTodos()) != 1 || first.GetTodos()[0].GetTitle() != "charlie" {
		t.Fatalf("first page todos = %+v", first.GetTodos())
	}
	if first.GetNextPageToken() == "" {
		t.Fatal("first page missing next_page_token")
	}

	secondQuery := "/v1/todos/list?page_size=1&order_by=" + url.QueryEscape("title desc") +
		"&filter=" + url.QueryEscape(`title >= "bravo"`) +
		"&page_token=" + url.QueryEscape(first.GetNextPageToken())
	var second v1.TodoSet
	status, body = env.doJSON(t, http.MethodGet, secondQuery, nil, &second)
	if status != http.StatusOK {
		t.Fatalf("list second page status = %d, body = %s", status, body)
	}
	if len(second.GetTodos()) != 1 || second.GetTodos()[0].GetTitle() != "bravo" {
		t.Fatalf("second page todos = %+v", second.GetTodos())
	}
	if second.GetNextPageToken() != "" {
		t.Fatalf("second page next_page_token = %q, want empty", second.GetNextPageToken())
	}

	// 超过上限的 page_size 被归一化为最大页大小而不是报错。
	var capped v1.TodoSet
	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/list?page_size=5000", nil, &capped)
	if status != http.StatusOK || len(capped.GetTodos()) != 3 {
		t.Fatalf("capped list status = %d len = %d, body = %s", status, len(capped.GetTodos()), body)
	}

	// 带 mask 的零值字段更新：仅清空 content 并置 completed=false，title 保持不变。
	target := first.GetTodos()[0]
	var updated v1.Todo
	status, body = env.doJSON(t, http.MethodPut,
		"/v1/todos/update?update_mask=content,completed", map[string]any{
			"id":        target.GetId(),
			"title":     "must-not-apply",
			"content":   "",
			"completed": false,
		}, &updated)
	if status != http.StatusOK {
		t.Fatalf("mask update status = %d, body = %s", status, body)
	}
	if updated.GetTitle() != "charlie" || updated.GetContent() != "" || updated.GetCompleted() {
		t.Fatalf("updated todo = %+v, want title preserved and zero values applied", &updated)
	}
}

func TestHTTPWithTxRollback(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	errAbort := errors.New("abort tx")
	err := env.data.WithTx(ctx, func(ctx context.Context, tx *data.Data) error {
		if _, err := data.NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{Title: "rolled back"}); err != nil {
			return err
		}
		return errAbort
	})
	if !errors.Is(err, errAbort) {
		t.Fatalf("WithTx() error = %v, want abort error", err)
	}
	var set v1.TodoSet
	status, body := env.doJSON(t, http.MethodGet, "/v1/todos/list?page_size=10", nil, &set)
	if status != http.StatusOK || len(set.GetTodos()) != 0 {
		t.Fatalf("list after rollback status=%d todos=%+v body=%s", status, set.GetTodos(), body)
	}
}
