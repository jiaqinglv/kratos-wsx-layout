//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/data"
	"kratos-wsx-layout/internal/service"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// contractContext 为共享契约测试提供比单次 RPC 更宽松的上下文超时。
func contractContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestTodoRepoContractSQLite(t *testing.T) {
	d := newSQLiteData(t)
	runTodoRepoContract(t, data.NewTodoRepo(d))
}

func TestTodoTxContractSQLite(t *testing.T) {
	d := newSQLiteData(t)
	runTodoTxContract(t, d)
}

// runTodoRepoContract 校验真实仓库的 CRUD、过滤树、排序、分页、更新补丁与
// 软删除契约；SQLite 集成与 PostgreSQL 容器测试共享同一套用例。
func runTodoRepoContract(t *testing.T, repo biz.TodoRepo) {
	t.Helper()
	ctx := contractContext(t)

	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	idAlpha := uuid.MustParse("0190f5f0-0000-7000-8000-000000000003")
	idBravo := uuid.MustParse("0190f5f0-0000-7000-8000-000000000001")
	idCharlie := uuid.MustParse("0190f5f0-0000-7000-8000-000000000002")

	alpha, err := repo.CreateTodo(ctx, &biz.Todo{
		ID:        idAlpha,
		Title:     "alpha",
		Content:   "shared",
		Completed: true,
		Status:    biz.TodoStatusDeleted,
		CreatedAt: base,
		UpdatedAt: base.Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateTodo(alpha) error = %v", err)
	}
	if alpha.ID != idAlpha || alpha.Title != "alpha" || !alpha.Completed ||
		alpha.Status != biz.TodoStatusActive || !alpha.CreatedAt.Equal(base) {
		t.Fatalf("CreateTodo(alpha) = %+v", alpha)
	}
	if _, err := repo.CreateTodo(ctx, &biz.Todo{
		ID:        idBravo,
		Title:     "bravo",
		Content:   "other",
		Completed: false,
		CreatedAt: base.Add(time.Hour),
		UpdatedAt: base,
	}); err != nil {
		t.Fatalf("CreateTodo(bravo) error = %v", err)
	}
	if _, err := repo.CreateTodo(ctx, &biz.Todo{
		ID:        idCharlie,
		Title:     "charlie",
		Content:   "shared",
		Completed: false,
		CreatedAt: base.Add(2 * time.Hour),
		UpdatedAt: base.Add(3 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateTodo(charlie) error = %v", err)
	}

	got, err := repo.FindByID(ctx, idBravo)
	if err != nil || got.ID != idBravo || got.Title != "bravo" {
		t.Fatalf("FindByID(bravo) = %+v, %v", got, err)
	}
	if _, err := repo.FindByID(ctx, uuid.Must(uuid.NewV7())); !kratoserrors.IsNotFound(err) {
		t.Fatalf("FindByID(missing) error = %v, want not found", err)
	}
	if _, err := repo.CreateTodo(ctx, nil); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("CreateTodo(nil) error = %v, want bad request", err)
	}

	complexFilter := biz.TodoFilter{
		Kind: biz.FilterAnd,
		Children: []biz.TodoFilter{
			{
				Kind: biz.FilterOr,
				Children: []biz.TodoFilter{
					{Kind: biz.FilterCompare, Field: biz.TodoFieldTitle, Op: biz.OpEqual, Value: "alpha"},
					{Kind: biz.FilterCompare, Field: biz.TodoFieldContent, Op: biz.OpEqual, Value: "shared"},
				},
			},
			{
				Kind: biz.FilterNot,
				Child: &biz.TodoFilter{
					Kind:  biz.FilterCompare,
					Field: biz.TodoFieldCompleted,
					Op:    biz.OpEqual,
					Value: true,
				},
			},
		},
	}
	filterCases := []struct {
		name   string
		filter biz.TodoFilter
		want   []string
	}{
		{
			name:   "and-or-not",
			filter: complexFilter,
			want:   []string{"charlie"},
		},
		{
			name: "completed-true",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldCompleted, Op: biz.OpEqual, Value: true,
			},
			want: []string{"alpha"},
		},
		{
			name: "completed-false",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldCompleted, Op: biz.OpEqual, Value: false,
			},
			want: []string{"bravo", "charlie"},
		},
		{
			name: "not-completed",
			filter: biz.TodoFilter{
				Kind: biz.FilterNot,
				Child: &biz.TodoFilter{
					Kind: biz.FilterCompare, Field: biz.TodoFieldCompleted, Op: biz.OpEqual, Value: true,
				},
			},
			want: []string{"bravo", "charlie"},
		},
		{
			name: "content-equal",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldContent, Op: biz.OpEqual, Value: "shared",
			},
			want: []string{"alpha", "charlie"},
		},
		{
			name: "title-gte",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldTitle, Op: biz.OpGreaterThanOrEqual, Value: "beta",
			},
			want: []string{"bravo", "charlie"},
		},
		{
			name: "id-equal",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldID, Op: biz.OpEqual, Value: idBravo.String(),
			},
			want: []string{"bravo"},
		},
		{
			name: "id-not-equal",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldID, Op: biz.OpNotEqual, Value: idBravo.String(),
			},
			want: []string{"alpha", "charlie"},
		},
		{
			name: "created-at-gte",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldCreatedAt, Op: biz.OpGreaterThanOrEqual, Value: base.Add(90 * time.Minute),
			},
			want: []string{"charlie"},
		},
		{
			name: "updated-at-gt",
			filter: biz.TodoFilter{
				Kind: biz.FilterCompare, Field: biz.TodoFieldUpdatedAt, Op: biz.OpGreaterThan, Value: base.Add(90 * time.Minute),
			},
			want: []string{"alpha", "charlie"},
		},
		{
			name:   "empty-and",
			filter: biz.TodoFilter{Kind: biz.FilterAnd},
			want:   []string{"alpha", "bravo", "charlie"},
		},
		{
			name:   "empty-or",
			filter: biz.TodoFilter{Kind: biz.FilterOr},
			want:   nil,
		},
		{
			name:   "nil-not-child",
			filter: biz.TodoFilter{Kind: biz.FilterNot},
			want:   nil,
		},
	}
	titleOrder := biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldTitle})
	for _, tc := range filterCases {
		todos, err := repo.ListTodos(ctx, biz.ListFilter(tc.filter), titleOrder, biz.ListLimit(10))
		if err != nil {
			t.Fatalf("ListTodos(%s) error = %v", tc.name, err)
		}
		assertTodoTitles(t, "ListTodos("+tc.name+")", todos, tc.want)
	}

	orderCases := []struct {
		name string
		desc bool
		want []string
	}{
		{name: "title-asc", desc: false, want: []string{"alpha", "bravo", "charlie"}},
		{name: "title-desc", desc: true, want: []string{"charlie", "bravo", "alpha"}},
	}
	for _, tc := range orderCases {
		todos, err := repo.ListTodos(ctx,
			biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldTitle, Desc: tc.desc}),
			biz.ListLimit(10),
		)
		if err != nil {
			t.Fatalf("ListTodos(%s) error = %v", tc.name, err)
		}
		assertTodoTitles(t, "ListTodos("+tc.name+")", todos, tc.want)
	}
	byUpdated, err := repo.ListTodos(ctx,
		biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldUpdatedAt, Desc: true}),
		biz.ListLimit(10),
	)
	if err != nil {
		t.Fatalf("ListTodos(updated_at desc) error = %v", err)
	}
	assertTodoTitles(t, "ListTodos(updated_at desc)", byUpdated, []string{"charlie", "alpha", "bravo"})

	firstPage, err := repo.ListTodos(ctx, titleOrder, biz.ListLimit(2), biz.ListOffset(0))
	if err != nil {
		t.Fatalf("ListTodos(page 1) error = %v", err)
	}
	assertTodoTitles(t, "ListTodos(page 1)", firstPage, []string{"alpha", "bravo"})
	secondPage, err := repo.ListTodos(ctx, titleOrder, biz.ListLimit(2), biz.ListOffset(2))
	if err != nil {
		t.Fatalf("ListTodos(page 2) error = %v", err)
	}
	assertTodoTitles(t, "ListTodos(page 2)", secondPage, []string{"charlie"})

	invalidListOptions := []struct {
		name string
		opt  biz.ListOption
	}{
		{name: "negative-offset", opt: biz.ListOffset(-1)},
		{name: "zero-limit", opt: biz.ListLimit(0)},
		{name: "over-max-limit", opt: biz.ListLimit(biz.MaxListLimit + 1)},
		{name: "unknown-filter-field", opt: biz.ListFilter(biz.TodoFilter{Kind: biz.FilterCompare, Field: "unknown", Op: biz.OpEqual, Value: "x"})},
		{name: "wrong-filter-type", opt: biz.ListFilter(biz.TodoFilter{Kind: biz.FilterCompare, Field: biz.TodoFieldTitle, Op: biz.OpEqual, Value: 1})},
		{name: "invalid-id-filter", opt: biz.ListFilter(biz.TodoFilter{Kind: biz.FilterCompare, Field: biz.TodoFieldID, Op: biz.OpEqual, Value: "bad"})},
		{name: "invalid-completed-op", opt: biz.ListFilter(biz.TodoFilter{Kind: biz.FilterCompare, Field: biz.TodoFieldCompleted, Op: biz.OpLessThan, Value: true})},
		{name: "invalid-filter-kind", opt: biz.ListFilter(biz.TodoFilter{Kind: biz.FilterKind(99)})},
		{name: "invalid-filter-tree", opt: biz.ListFilter(biz.TodoFilter{
			Kind:     biz.FilterAnd,
			Children: []biz.TodoFilter{{Kind: biz.FilterCompare, Field: "unknown"}},
		})},
		{name: "invalid-order-field", opt: biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldCompleted})},
	}
	for _, tc := range invalidListOptions {
		if _, err := repo.ListTodos(ctx, tc.opt); !kratoserrors.IsBadRequest(err) {
			t.Fatalf("ListTodos(%s) error = %v, want bad request", tc.name, err)
		}
	}

	empty := ""
	completed := false
	updated, err := repo.UpdateTodo(ctx, idAlpha, biz.TodoPatch{Content: &empty, Completed: &completed})
	if err != nil {
		t.Fatalf("UpdateTodo(zero values) error = %v", err)
	}
	if updated.Title != "alpha" || updated.Content != "" || updated.Completed {
		t.Fatalf("UpdateTodo(zero values) = %+v, want title preserved and zero values applied", updated)
	}
	newTitle := "bravo-updated"
	updated, err = repo.UpdateTodo(ctx, idBravo, biz.TodoPatch{Title: &newTitle})
	if err != nil {
		t.Fatalf("UpdateTodo(title) error = %v", err)
	}
	if updated.Title != newTitle || updated.Content != "other" || updated.Completed {
		t.Fatalf("UpdateTodo(title) = %+v, want only title changed", updated)
	}
	if _, err := repo.UpdateTodo(ctx, uuid.Nil, biz.TodoPatch{Title: &newTitle}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(nil id) error = %v, want bad request", err)
	}
	if _, err := repo.UpdateTodo(ctx, idAlpha, biz.TodoPatch{}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(empty patch) error = %v, want bad request", err)
	}
	if _, err := repo.UpdateTodo(ctx, uuid.Must(uuid.NewV7()), biz.TodoPatch{Title: &newTitle}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo(missing) error = %v, want not found", err)
	}

	if err := repo.DeleteTodo(ctx, idCharlie); err != nil {
		t.Fatalf("DeleteTodo(charlie) error = %v", err)
	}
	if _, err := repo.FindByID(ctx, idCharlie); !kratoserrors.IsNotFound(err) {
		t.Fatalf("FindByID(deleted) error = %v, want not found", err)
	}
	if _, err := repo.UpdateTodo(ctx, idCharlie, biz.TodoPatch{Title: &newTitle}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo(deleted) error = %v, want not found", err)
	}
	if err := repo.DeleteTodo(ctx, idCharlie); !kratoserrors.IsNotFound(err) {
		t.Fatalf("DeleteTodo(deleted) error = %v, want not found", err)
	}
	afterDelete, err := repo.ListTodos(ctx, titleOrder, biz.ListLimit(10))
	if err != nil {
		t.Fatalf("ListTodos(after delete) error = %v", err)
	}
	assertTodoTitles(t, "ListTodos(after delete)", afterDelete, []string{"alpha", "bravo-updated"})

	// 排序键并列时按 id 升序兜底，确保分页稳定。
	tieIDs := []uuid.UUID{
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000013"),
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000011"),
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000012"),
	}
	for _, id := range tieIDs {
		if _, err := repo.CreateTodo(ctx, &biz.Todo{ID: id, Title: "same", CreatedAt: base, UpdatedAt: base}); err != nil {
			t.Fatalf("CreateTodo(tie %s) error = %v", id, err)
		}
	}
	tied, err := repo.ListTodos(ctx,
		biz.ListFilter(biz.TodoFilter{Kind: biz.FilterCompare, Field: biz.TodoFieldTitle, Op: biz.OpEqual, Value: "same"}),
		titleOrder,
		biz.ListLimit(10),
	)
	if err != nil {
		t.Fatalf("ListTodos(tie-break) error = %v", err)
	}
	if len(tied) != 3 {
		t.Fatalf("ListTodos(tie-break) len = %d, want 3", len(tied))
	}
	wantTie := []uuid.UUID{
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000011"),
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000012"),
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000013"),
	}
	for i, want := range wantTie {
		if tied[i].ID != want {
			t.Fatalf("ListTodos(tie-break)[%d] id = %s, want %s", i, tied[i].ID, want)
		}
	}
}

// runTodoTxContract 校验 WithTx 的提交与回滚边界。
func runTodoTxContract(t *testing.T, d *data.Data) {
	t.Helper()
	ctx := contractContext(t)
	repo := data.NewTodoRepo(d)

	rollbackID := uuid.Must(uuid.NewV7())
	errAbort := errors.New("abort tx")
	err := d.WithTx(ctx, func(ctx context.Context, tx *data.Data) error {
		if tx.DB() != nil {
			return errors.New("tx.DB() must be nil inside transaction")
		}
		if _, err := data.NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{ID: rollbackID, Title: "rolled back"}); err != nil {
			return err
		}
		return errAbort
	})
	if !errors.Is(err, errAbort) {
		t.Fatalf("WithTx(rollback) error = %v, want abort error", err)
	}
	if _, err := repo.FindByID(ctx, rollbackID); !kratoserrors.IsNotFound(err) {
		t.Fatalf("FindByID(rolled back) error = %v, want not found", err)
	}

	commitID := uuid.Must(uuid.NewV7())
	if err := d.WithTx(ctx, func(ctx context.Context, tx *data.Data) error {
		if tx.DB() != nil {
			return errors.New("tx.DB() must be nil inside transaction")
		}
		_, err := data.NewTodoRepo(tx).CreateTodo(ctx, &biz.Todo{ID: commitID, Title: "committed"})
		return err
	}); err != nil {
		t.Fatalf("WithTx(commit) error = %v", err)
	}
	committed, err := repo.FindByID(ctx, commitID)
	if err != nil || committed.Title != "committed" {
		t.Fatalf("FindByID(committed) = %+v, %v", committed, err)
	}
}

func assertTodoTitles(t *testing.T, label string, todos []*biz.Todo, want []string) {
	t.Helper()
	if len(todos) != len(want) {
		t.Fatalf("%s len = %d, want %d (%+v)", label, len(todos), len(want), todos)
	}
	for i, title := range want {
		if todos[i].Title != title {
			t.Fatalf("%s[%d] title = %q, want %q", label, i, todos[i].Title, title)
		}
	}
}

// TestTodoServiceContractFilterOrderPaginationAndUpdateMask 直接在真实
// data/biz/service 分层上验证 AIP filter/order/page_token/hasMore 与更新掩码
// 零值语义，避免只依赖各层手写 fake 的契约。
func TestTodoServiceContractFilterOrderPaginationAndUpdateMask(t *testing.T) {
	d := newSQLiteData(t)
	repo := data.NewTodoRepo(d)
	svc := service.NewTodoService(biz.NewTodoUsecase(repo))
	ctx := contractContext(t)

	base := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	seeds := []*biz.Todo{
		{
			ID:    uuid.MustParse("0190f5f0-0000-7000-8000-000000000004"),
			Title: "alpha", Content: "common", Completed: false,
			CreatedAt: base, UpdatedAt: base.Add(3 * time.Hour),
		},
		{
			ID:    uuid.MustParse("0190f5f0-0000-7000-8000-000000000002"),
			Title: "bravo", Content: "common", Completed: true,
			CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(2 * time.Hour),
		},
		{
			ID:    uuid.MustParse("0190f5f0-0000-7000-8000-000000000001"),
			Title: "charlie", Content: "unique", Completed: false,
			CreatedAt: base.Add(2 * time.Hour), UpdatedAt: base.Add(time.Hour),
		},
		{
			ID:    uuid.MustParse("0190f5f0-0000-7000-8000-000000000003"),
			Title: "delta", Content: "common", Completed: true,
			CreatedAt: base.Add(3 * time.Hour), UpdatedAt: base,
		},
	}
	for _, todo := range seeds {
		if _, err := repo.CreateTodo(ctx, todo); err != nil {
			t.Fatalf("seed CreateTodo(%s) error = %v", todo.Title, err)
		}
	}

	listCases := []struct {
		name string
		req  *v1.ListTodosRequest
		want []string
	}{
		{
			name: "completed-bare",
			req:  &v1.ListTodosRequest{Filter: "completed", OrderBy: "title"},
			want: []string{"bravo", "delta"},
		},
		{
			name: "not-completed",
			req:  &v1.ListTodosRequest{Filter: "NOT completed", OrderBy: "title"},
			want: []string{"alpha", "charlie"},
		},
		{
			name: "and-not",
			req:  &v1.ListTodosRequest{Filter: `content:"common" AND NOT completed`, OrderBy: "title"},
			want: []string{"alpha"},
		},
		{
			name: "or-filter",
			req:  &v1.ListTodosRequest{Filter: `title:"alpha" OR title:"delta"`, OrderBy: "title"},
			want: []string{"alpha", "delta"},
		},
		{
			name: "id-normalized",
			req: &v1.ListTodosRequest{
				Filter: `id = "` + "0190F5F0-0000-7000-8000-000000000004" + `"`,
			},
			want: []string{"alpha"},
		},
		{
			name: "created-at-filter",
			req:  &v1.ListTodosRequest{Filter: `created_at >= "2026-04-01T11:00:00Z"`, OrderBy: "title"},
			want: []string{"charlie", "delta"},
		},
		{
			name: "updated-at-desc",
			req:  &v1.ListTodosRequest{OrderBy: "updated_at desc"},
			want: []string{"alpha", "bravo", "charlie", "delta"},
		},
	}
	for _, tc := range listCases {
		set, err := svc.ListTodos(ctx, tc.req)
		if err != nil {
			t.Fatalf("ListTodos(%s) error = %v", tc.name, err)
		}
		assertDTOTitles(t, "ListTodos("+tc.name+")", set, tc.want)
		if set.GetNextPageToken() != "" {
			t.Fatalf("ListTodos(%s) next_page_token = %q, want empty", tc.name, set.GetNextPageToken())
		}
	}

	first, err := svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 2,
		Filter:   `title >= "bravo"`,
		OrderBy:  "title desc",
	})
	if err != nil {
		t.Fatalf("ListTodos(page 1) error = %v", err)
	}
	assertDTOTitles(t, "ListTodos(page 1)", first, []string{"delta", "charlie"})
	if first.GetNextPageToken() == "" {
		t.Fatal("ListTodos(page 1) missing next_page_token")
	}
	second, err := svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize:  2,
		Filter:    `title >= "bravo"`,
		OrderBy:   "title desc",
		PageToken: first.GetNextPageToken(),
	})
	if err != nil {
		t.Fatalf("ListTodos(page 2) error = %v", err)
	}
	assertDTOTitles(t, "ListTodos(page 2)", second, []string{"bravo"})
	if second.GetNextPageToken() != "" {
		t.Fatalf("ListTodos(page 2) next_page_token = %q, want empty", second.GetNextPageToken())
	}

	// 结果数量恰好等于 page_size 时不应生成多余 next_page_token。
	exact, err := svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 2,
		Filter:   `title >= "charlie"`,
		OrderBy:  "title",
	})
	if err != nil {
		t.Fatalf("ListTodos(exact page) error = %v", err)
	}
	assertDTOTitles(t, "ListTodos(exact page)", exact, []string{"charlie", "delta"})
	if exact.GetNextPageToken() != "" {
		t.Fatalf("ListTodos(exact page) next_page_token = %q, want empty", exact.GetNextPageToken())
	}

	for _, tc := range []struct {
		name string
		req  *v1.ListTodosRequest
	}{
		{name: "invalid-filter", req: &v1.ListTodosRequest{Filter: "title =="}},
		{name: "unknown-filter-field", req: &v1.ListTodosRequest{Filter: `unknown:"x"`}},
		{name: "invalid-id-filter", req: &v1.ListTodosRequest{Filter: `id:"not-a-uuid"`}},
		{name: "invalid-order", req: &v1.ListTodosRequest{OrderBy: "content"}},
		{name: "invalid-page-token", req: &v1.ListTodosRequest{PageToken: "not-a-page-token"}},
	} {
		if _, err := svc.ListTodos(ctx, tc.req); !kratoserrors.IsBadRequest(err) {
			t.Fatalf("ListTodos(%s) error = %v, want bad request", tc.name, err)
		}
	}

	bravoID := seeds[1].ID.String()
	updated, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo: &v1.Todo{
			Id:        bravoID,
			Title:     "must-not-apply",
			Content:   "",
			Completed: false,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content", "completed"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo(zero mask) error = %v", err)
	}
	if updated.GetTitle() != "bravo" || updated.GetContent() != "" || updated.GetCompleted() {
		t.Fatalf("UpdateTodo(zero mask) = %+v, want title preserved and zero values applied", updated)
	}

	starred, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo: &v1.Todo{
			Id:        bravoID,
			Title:     "bravo-star",
			Content:   "",
			Completed: false,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"*"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo(star mask) error = %v", err)
	}
	if starred.GetTitle() != "bravo-star" || starred.GetContent() != "" || starred.GetCompleted() {
		t.Fatalf("UpdateTodo(star mask) = %+v", starred)
	}

	for _, tc := range []struct {
		name string
		req  *v1.UpdateTodoRequest
	}{
		{
			name: "empty-mask",
			req:  &v1.UpdateTodoRequest{Todo: &v1.Todo{Id: bravoID, Title: "x"}},
		},
		{
			name: "readonly-mask",
			req: &v1.UpdateTodoRequest{
				Todo:       &v1.Todo{Id: bravoID},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"id"}},
			},
		},
		{
			name: "unknown-mask",
			req: &v1.UpdateTodoRequest{
				Todo:       &v1.Todo{Id: bravoID},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"unknown"}},
			},
		},
		{
			name: "star-with-field",
			req: &v1.UpdateTodoRequest{
				Todo:       &v1.Todo{Id: bravoID, Title: "x"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"*", "title"}},
			},
		},
		{
			name: "blank-title",
			req: &v1.UpdateTodoRequest{
				Todo:       &v1.Todo{Id: bravoID, Title: ""},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
			},
		},
	} {
		if _, err := svc.UpdateTodo(ctx, tc.req); !kratoserrors.IsBadRequest(err) {
			t.Fatalf("UpdateTodo(%s) error = %v, want bad request", tc.name, err)
		}
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: uuid.Must(uuid.NewV7()).String(), Title: "missing"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo(missing) error = %v, want not found", err)
	}
}

func assertDTOTitles(t *testing.T, label string, set *v1.TodoSet, want []string) {
	t.Helper()
	if len(set.GetTodos()) != len(want) {
		t.Fatalf("%s len = %d, want %d (%+v)", label, len(set.GetTodos()), len(want), set.GetTodos())
	}
	for i, title := range want {
		if set.GetTodos()[i].GetTitle() != title {
			t.Fatalf("%s[%d] title = %q, want %q", label, i, set.GetTodos()[i].GetTitle(), title)
		}
	}
}
