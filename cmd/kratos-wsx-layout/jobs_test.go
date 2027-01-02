package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/job"
	"kratos-wsx-layout/internal/pkg/pool"

	"github.com/google/uuid"
)

func discardJobLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type stubTodoRepo struct {
	mu     sync.Mutex
	todos  []*biz.Todo
	listFn func(context.Context) ([]*biz.Todo, error)
}

func (r *stubTodoRepo) FindByID(context.Context, uuid.UUID) (*biz.Todo, error) {
	return nil, biz.ErrTodoNotFound
}
func (r *stubTodoRepo) ListTodos(ctx context.Context, _ ...biz.ListOption) ([]*biz.Todo, error) {
	if r.listFn != nil {
		return r.listFn(ctx)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.todos, nil
}
func (r *stubTodoRepo) CreateTodo(context.Context, *biz.Todo) (*biz.Todo, error) {
	return nil, errors.New("not implemented")
}
func (r *stubTodoRepo) UpdateTodo(context.Context, uuid.UUID, biz.TodoPatch) (*biz.Todo, error) {
	return nil, errors.New("not implemented")
}
func (r *stubTodoRepo) DeleteTodo(context.Context, uuid.UUID) error {
	return errors.New("not implemented")
}

func TestRegisterTodoJobs(t *testing.T) {
	s, err := job.NewScheduler(job.SchedulerOptions{Logger: discardJobLogger()})
	if err != nil {
		t.Fatalf("NewScheduler() error = %v", err)
	}
	if err := registerTodoJobs(s, nil, nil, discardJobLogger()); err != nil {
		t.Fatalf("registerTodoJobs() error = %v", err)
	}
}

func TestRegisterTodoJobsBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success", err: nil},
		{name: "list error", err: errors.New("list failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{}, 1)
			repo := &stubTodoRepo{
				todos: []*biz.Todo{{Title: "x"}},
				listFn: func(context.Context) ([]*biz.Todo, error) {
					done <- struct{}{}
					if tc.err != nil {
						return nil, tc.err
					}
					return []*biz.Todo{{Title: "x"}}, nil
				},
			}
			p, err := pool.New(pool.Options{Size: 1, Logger: discardJobLogger()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.ReleaseTimeout(time.Second) }()
			s, err := job.NewScheduler(job.SchedulerOptions{Logger: discardJobLogger()})
			if err != nil {
				t.Fatal(err)
			}
			if err := registerTodoJobs(s, biz.NewTodoUsecase(repo), p, discardJobLogger()); err != nil {
				t.Fatalf("registerTodoJobs() error = %v", err)
			}
			err = s.Trigger(context.Background(), "todo-snapshot")
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("Trigger() error = %v, want %v", err, tc.err)
				}
			} else if err != nil {
				t.Fatalf("Trigger() error = %v", err)
			}
			select {
			case <-done:
			default:
				t.Fatal("snapshot job did not run")
			}
		})
	}
}
