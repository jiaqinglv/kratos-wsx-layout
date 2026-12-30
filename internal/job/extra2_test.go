package job

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/pkg/lock"
	"kratos-wsx-layout/internal/pkg/pool"
	"github.com/google/uuid"
)

type failingLocker struct{ err error }

func (l failingLocker) Acquire(context.Context, string, time.Duration) (lock.ReleaseFunc, bool, error) {
	return nil, false, l.err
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

func TestSchedulerExtraBranches(t *testing.T) {
	// default logger path
	s, err := NewScheduler(SchedulerOptions{})
	if err != nil {
		t.Fatalf("NewScheduler(default) error = %v", err)
	}
	if err := s.AddJob("j", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// Trigger with nil context
	if err := s.Trigger(nil, "j"); err != nil { //nolint:staticcheck
		t.Fatalf("Trigger(nil ctx) error = %v", err)
	}

	// lock acquisition error
	lockErr := errors.New("lock backend down")
	ls, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Locker: failingLocker{err: lockErr}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ls.AddJob("locked", "* * * * *", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := ls.Trigger(context.Background(), "locked"); !errors.Is(err, lockErr) {
		t.Fatalf("Trigger(lock error) = %v", err)
	}

	// Start(nil) then Stop(nil)
	ns, _ := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	done := make(chan error, 1)
	go func() { done <- ns.Start(nil) }() //nolint:staticcheck
	time.Sleep(10 * time.Millisecond)
	if err := ns.Stop(nil); err != nil { //nolint:staticcheck
		t.Fatalf("Stop(nil) error = %v", err)
	}
	<-done

	// Start with already canceled context hits ctx.Done branch
	cs, _ := NewScheduler(SchedulerOptions{Logger: discardLogger()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cs.Start(ctx); err != nil {
		t.Fatalf("Start(canceled) error = %v", err)
	}
}

func TestSchedulerStopTimeout(t *testing.T) {
	s, err := NewScheduler(SchedulerOptions{Logger: discardLogger(), Seconds: true})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	unblock := make(chan struct{})
	if err := s.AddJob("block", "* * * * * *", func(context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-unblock
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Start(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not start")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Stop(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop(canceled ctx) = %v", err)
	}
	close(unblock)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	_ = s.Stop(stopCtx)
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
			p, err := pool.New(pool.Options{Size: 1, Logger: discardLogger()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.ReleaseTimeout(time.Second) }()
			s, err := NewScheduler(SchedulerOptions{Logger: discardLogger()})
			if err != nil {
				t.Fatal(err)
			}
			if err := RegisterTodoJobs(s, biz.NewTodoUsecase(repo), p, discardLogger()); err != nil {
				t.Fatalf("RegisterTodoJobs() error = %v", err)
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
