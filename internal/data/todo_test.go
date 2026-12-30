package data

import (
	"context"
	stdsql "database/sql"
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/data/ent"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

const todoSchemaSQL = `
CREATE TABLE IF NOT EXISTS todos (
  id CHAR(36) NOT NULL PRIMARY KEY,
  created_at TIMESTAMP NOT NULL,
  updated_at TIMESTAMP NOT NULL,
  title VARCHAR(200) NOT NULL DEFAULT '',
  content VARCHAR(4000) NOT NULL DEFAULT '',
  completed BOOLEAN NOT NULL DEFAULT FALSE,
  status INTEGER NOT NULL DEFAULT 1
)`

func createTodoSchema(t *testing.T, db *stdsql.DB) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), todoSchemaSQL); err != nil {
		t.Fatalf("create todos table: %v", err)
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS todo_status ON todos (status)`,
		`CREATE INDEX IF NOT EXISTS todo_updated_at ON todos (updated_at)`,
	} {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("create todos index: %v", err)
		}
	}
}

// newTestRepo 打开内存 SQLite 数据库并手工建表，使仓库测试在存储边界
// 执行真实 ent 查询。模板不提供 migrations 或自动建表。
func newTestRepo(t *testing.T) (biz.TodoRepo, *ent.Client) {
	t.Helper()
	db, err := stdsql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	createTodoSchema(t, db)
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	t.Cleanup(func() {
		client.Close()
	})
	return NewTodoRepo(&Data{db: client}), client
}

func stringPtr(value string) *string { return &value }
func boolPtr(value bool) *bool       { return &value }

// orderByCreatedAt 让列表断言保持确定性。
func orderByCreatedAt() biz.ListOption {
	return biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldCreatedAt})
}

func TestTodoRepoCRUD(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)

	created, err := repo.CreateTodo(ctx, &biz.Todo{
		Title:   "write tests",
		Content: "cover repo CRUD",
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.ID == uuid.Nil {
		t.Fatal("CreateTodo() did not assign an id")
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Fatal("CreateTodo() did not set timestamps")
	}
	if created.Status != biz.TodoStatusActive {
		t.Fatalf("CreateTodo() status = %v, want active", created.Status)
	}

	got, err := repo.FindByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("FindByID() error = %v", err)
	}
	if got.Title != "write tests" || got.Content != "cover repo CRUD" {
		t.Fatalf("FindByID() = %+v, want created todo", got)
	}

	updated, err := repo.UpdateTodo(ctx, created.ID, biz.TodoPatch{
		Title:     stringPtr("write repo tests"),
		Completed: boolPtr(true),
	})
	if err != nil {
		t.Fatalf("UpdateTodo() error = %v", err)
	}
	if updated.Title != "write repo tests" || !updated.Completed {
		t.Fatalf("UpdateTodo() = %+v, want updated title and completed", updated)
	}
	if updated.Content != "cover repo CRUD" {
		t.Fatalf("UpdateTodo() content = %q, want preserved content", updated.Content)
	}
	if updated.ID != created.ID {
		t.Fatalf("UpdateTodo() id = %v, want %v", updated.ID, created.ID)
	}

	if _, err := repo.FindByID(ctx, uuid.Must(uuid.NewV7())); !kratoserrors.IsNotFound(err) {
		t.Fatalf("FindByID(missing) error = %v, want not found", err)
	}
}

func TestTodoRepoUpdatePatchPartialAndInvalid(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)

	created, err := repo.CreateTodo(ctx, &biz.Todo{Title: "partial", Content: "keep me", Completed: true})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}

	// 仅更新 content，不覆盖 title/completed。
	updated, err := repo.UpdateTodo(ctx, created.ID, biz.TodoPatch{Content: stringPtr("changed")})
	if err != nil {
		t.Fatalf("UpdateTodo(content) error = %v", err)
	}
	if updated.Content != "changed" || updated.Title != "partial" || !updated.Completed {
		t.Fatalf("UpdateTodo(content) = %+v", updated)
	}

	// 仅更新 completed。
	updated, err = repo.UpdateTodo(ctx, created.ID, biz.TodoPatch{Completed: boolPtr(false)})
	if err != nil {
		t.Fatalf("UpdateTodo(completed) error = %v", err)
	}
	if updated.Completed || updated.Content != "changed" {
		t.Fatalf("UpdateTodo(completed) = %+v", updated)
	}

	if _, err := repo.UpdateTodo(ctx, uuid.Nil, biz.TodoPatch{Title: stringPtr("x")}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(nil id) error = %v, want bad request", err)
	}
	if _, err := repo.UpdateTodo(ctx, created.ID, biz.TodoPatch{}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(empty patch) error = %v, want bad request", err)
	}
	if _, err := repo.UpdateTodo(ctx, uuid.Must(uuid.NewV7()), biz.TodoPatch{Title: stringPtr("x")}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo(missing) error = %v, want not found", err)
	}
}

func TestTodoRepoCreateNil(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)
	if _, err := repo.CreateTodo(ctx, nil); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("CreateTodo(nil) error = %v, want bad request", err)
	}
}

func TestTodoRepoDeleteIsSoft(t *testing.T) {
	ctx := context.Background()
	repo, client := newTestRepo(t)

	created, err := repo.CreateTodo(ctx, &biz.Todo{Title: "soft delete me"})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}

	if err := repo.DeleteTodo(ctx, created.ID); err != nil {
		t.Fatalf("DeleteTodo() error = %v", err)
	}

	// 记录仍然存在，status 已变为 deleted。
	po, err := client.Todo.Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("ent Get() after delete error = %v", err)
	}
	if po.Status != todoStatusDeleted {
		t.Fatalf("status after delete = %d, want %d", po.Status, todoStatusDeleted)
	}

	// 所有读写路径都会隐藏该记录。
	if _, err := repo.FindByID(ctx, created.ID); !kratoserrors.IsNotFound(err) {
		t.Fatalf("FindByID() after delete error = %v, want not found", err)
	}
	todos, err := repo.ListTodos(ctx, biz.ListLimit(10))
	if err != nil {
		t.Fatalf("ListTodos() error = %v", err)
	}
	if len(todos) != 0 {
		t.Fatalf("ListTodos() len = %d, want 0", len(todos))
	}
	if _, err := repo.UpdateTodo(ctx, created.ID, biz.TodoPatch{Title: stringPtr("revive")}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo() after delete error = %v, want not found", err)
	}
	if err := repo.DeleteTodo(ctx, created.ID); !kratoserrors.IsNotFound(err) {
		t.Fatalf("DeleteTodo() twice error = %v, want not found", err)
	}
}

func TestTodoRepoListPagination(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)

	for _, title := range []string{"first", "second", "third"} {
		if _, err := repo.CreateTodo(ctx, &biz.Todo{Title: title}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", title, err)
		}
	}

	firstPage, err := repo.ListTodos(ctx, orderByCreatedAt(), biz.ListLimit(2))
	if err != nil {
		t.Fatalf("ListTodos(first page) error = %v", err)
	}
	if len(firstPage) != 2 {
		t.Fatalf("ListTodos(first page) len = %d, want 2", len(firstPage))
	}
	if firstPage[0].Title != "first" {
		t.Fatalf("ListTodos(first page) title = %q, want first", firstPage[0].Title)
	}

	secondPage, err := repo.ListTodos(ctx, orderByCreatedAt(), biz.ListLimit(2), biz.ListOffset(2))
	if err != nil {
		t.Fatalf("ListTodos(second page) error = %v", err)
	}
	if len(secondPage) != 1 {
		t.Fatalf("ListTodos(second page) len = %d, want 1", len(secondPage))
	}
	if secondPage[0].Title != "third" {
		t.Fatalf("ListTodos(second page) title = %q, want third", secondPage[0].Title)
	}

	if _, err := repo.ListTodos(ctx, biz.ListLimit(0)); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(zero limit) error = %v, want bad request", err)
	}
}

// Offset 分页只有在全序下才正确。未指定 order_by 时仓库回退到 id，而 id 是
// UUIDv7 且按时间有序，因此分页会恰好覆盖每一行一次。
func TestTodoRepoListDefaultOrderIsStable(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)

	const total = 6
	titles := make([]string, 0, total)
	for i := range total {
		title := string(rune('a' + i))
		if _, err := repo.CreateTodo(ctx, &biz.Todo{Title: title}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", title, err)
		}
		titles = append(titles, title)
	}

	// 不请求任何排序进行翻页。
	var paged []string
	for offset := 0; offset < total; offset += 2 {
		page, err := repo.ListTodos(ctx, biz.ListLimit(2), biz.ListOffset(offset))
		if err != nil {
			t.Fatalf("ListTodos(offset=%d) error = %v", offset, err)
		}
		for _, todo := range page {
			paged = append(paged, todo.Title)
		}
	}

	if len(paged) != total {
		t.Fatalf("paged through %d rows, want %d (duplicated or skipped)", len(paged), total)
	}
	for i, want := range titles {
		if paged[i] != want {
			t.Fatalf("paged = %v, want creation order %v", paged, titles)
		}
	}
}

// 调用方提供的排序键优先生效，id 用于打破并列值，确保相同排序键也能确定性
// 翻页。
func TestTodoRepoListOrderByTiesBrokenByID(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)

	// 所有行标题相同，因此请求的排序键无法区分它们。
	var ids []uuid.UUID
	for range 4 {
		created, err := repo.CreateTodo(ctx, &biz.Todo{Title: "same"})
		if err != nil {
			t.Fatalf("CreateTodo() error = %v", err)
		}
		ids = append(ids, created.ID)
	}

	got, err := repo.ListTodos(ctx,
		biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldTitle}),
		biz.ListLimit(10),
	)
	if err != nil {
		t.Fatalf("ListTodos() error = %v", err)
	}
	if len(got) != len(ids) {
		t.Fatalf("ListTodos() len = %d, want %d", len(got), len(ids))
	}
	for i, want := range ids {
		if got[i].ID != want {
			t.Fatalf("row %d id = %v, want %v (ties must fall back to id)", i, got[i].ID, want)
		}
	}
}

func TestTodoRepoListOrderByDesc(t *testing.T) {
	ctx := context.Background()
	repo, _ := newTestRepo(t)

	for _, title := range []string{"alpha", "beta", "gamma"} {
		if _, err := repo.CreateTodo(ctx, &biz.Todo{Title: title}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", title, err)
		}
	}

	todos, err := repo.ListTodos(ctx,
		biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldTitle, Desc: true}),
		biz.ListLimit(10),
	)
	if err != nil {
		t.Fatalf("ListTodos(order desc) error = %v", err)
	}
	if len(todos) != 3 {
		t.Fatalf("ListTodos(order desc) len = %d, want 3", len(todos))
	}
	if todos[0].Title != "gamma" || todos[2].Title != "alpha" {
		t.Fatalf("ListTodos(order desc) = %q..%q, want gamma..alpha", todos[0].Title, todos[2].Title)
	}
}

func TestTodoConversionsAndStatusMapping(t *testing.T) {
	if newTodo(nil) != nil {
		t.Fatal("newTodo(nil) != nil")
	}
	if toBiz(nil) != nil {
		t.Fatal("toBiz(nil) != nil")
	}
	now := time.Now()
	po := newTodo(&biz.Todo{
		ID:        uuid.New(),
		Title:     "title",
		Content:   "content",
		Completed: true,
		Status:    biz.TodoStatusDeleted,
		CreatedAt: now,
		UpdatedAt: now,
	})
	if po == nil || po.Status != todoStatusDeleted || po.Title != "title" || po.Content != "content" || !po.Completed {
		t.Fatalf("newTodo() = %+v", po)
	}
	if got := newTodo(&biz.Todo{Status: biz.TodoStatusActive}); got.Status != todoStatusActive {
		t.Fatalf("newTodo(active) status = %d", got.Status)
	}
	if got := newTodo(&biz.Todo{Status: biz.TodoStatusUnspecified}); got.Status != 0 {
		t.Fatalf("newTodo(unspecified) status = %d", got.Status)
	}

	do := toBiz(&ent.Todo{
		ID:        po.ID,
		Title:     po.Title,
		Content:   po.Content,
		Completed: po.Completed,
		Status:    todoStatusActive,
		CreatedAt: po.CreatedAt,
		UpdatedAt: po.UpdatedAt,
	})
	if do == nil || do.Status != biz.TodoStatusActive || do.Title != "title" {
		t.Fatalf("toBiz(active) = %+v", do)
	}
	if got := toBiz(&ent.Todo{Status: todoStatusDeleted}); got.Status != biz.TodoStatusDeleted {
		t.Fatalf("toBiz(deleted) status = %v", got.Status)
	}
	if got := toBiz(&ent.Todo{Status: 99}); got.Status != biz.TodoStatusUnspecified {
		t.Fatalf("toBiz(unknown) status = %v", got.Status)
	}
}
