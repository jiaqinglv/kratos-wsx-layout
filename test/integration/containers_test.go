//go:build integration && containers

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data"
	"kratos-wsx-layout/internal/pkg/cache"
	"kratos-wsx-layout/internal/pkg/lock"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func startContainer(t *testing.T, image string, exposed string, env map[string]string, port string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			ExposedPorts: []string{exposed},
			Env:          env,
			WaitingFor:   wait.ForListeningPort(natPort(port)).WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	}
	container, err := testcontainers.GenericContainer(ctx, req)
	if err != nil {
		t.Skipf("skipping container test: docker/testcontainers unavailable: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := container.Terminate(cleanupCtx); err != nil {
			t.Errorf("terminate container %s: %v", image, err)
		}
	})
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("container host: %v", err)
	}
	mapped, err := container.MappedPort(ctx, natPort(port))
	if err != nil {
		t.Fatalf("container port: %v", err)
	}
	return host, int(mapped.Num())
}

func natPort(port string) (p string) {
	return port
}

func TestPostgresManualSchema(t *testing.T) {
	host, port := startContainer(t, "postgres:16-alpine", "5432/tcp", map[string]string{
		"POSTGRES_PASSWORD": "postgres",
		"POSTGRES_DB":       "test",
	}, "5432/tcp")
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%d/test?sslmode=disable", host, port)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d, cleanup, err := data.NewData(&conf.Data{
		Database: &conf.Data_Database{Driver: "postgres", Source: dsn},
	}, nil)
	if err != nil {
		t.Fatalf("data.NewData() error = %v", err)
	}
	defer cleanup()
	if err := applyTodoDDL(ctx, d.DB(), "postgres"); err != nil {
		t.Fatalf("create todos schema: %v", err)
	}
	assertPostgresTodoSchema(t, ctx, d)
	if err := d.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	var count int
	if err := d.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM todos").Scan(&count); err != nil {
		t.Fatalf("query todos: %v", err)
	}
	runTodoRepoContract(t, data.NewTodoRepo(d))
	runTodoTxContract(t, d)
}

func assertPostgresTodoSchema(t *testing.T, ctx context.Context, d *data.Data) {
	t.Helper()
	rows, err := d.DB().QueryContext(ctx, `
SELECT column_name, data_type, character_maximum_length, is_nullable
FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name = 'todos'`)
	if err != nil {
		t.Fatalf("query information_schema.columns: %v", err)
	}
	defer rows.Close()
	type columnInfo struct {
		dataType string
		maxLen   *int64
		nullable string
	}
	columns := make(map[string]columnInfo)
	for rows.Next() {
		var name, dataType, nullable string
		var maxLen sql.NullInt64
		if err := rows.Scan(&name, &dataType, &maxLen, &nullable); err != nil {
			t.Fatalf("scan column metadata: %v", err)
		}
		info := columnInfo{dataType: dataType, nullable: nullable}
		if maxLen.Valid {
			value := maxLen.Int64
			info.maxLen = &value
		}
		columns[name] = info
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate column metadata: %v", err)
	}
	for _, name := range []string{"id", "created_at", "updated_at", "title", "content", "completed", "status"} {
		if _, ok := columns[name]; !ok {
			t.Fatalf("todos missing column %q: %+v", name, columns)
		}
	}
	if info := columns["title"]; info.maxLen == nil || *info.maxLen != todoTitleMaxLen {
		t.Fatalf("todos.title max length = %v, want %d", info.maxLen, todoTitleMaxLen)
	}
	if info := columns["content"]; info.maxLen == nil || *info.maxLen != todoContentMaxLen {
		t.Fatalf("todos.content max length = %v, want %d", info.maxLen, todoContentMaxLen)
	}
	for _, name := range []string{"id", "created_at", "updated_at", "title", "content", "completed", "status"} {
		if columns[name].nullable != "NO" {
			t.Fatalf("todos.%s nullable = %q, want NO", name, columns[name].nullable)
		}
	}

	indexRows, err := d.DB().QueryContext(ctx, `
SELECT indexname
FROM pg_indexes
WHERE schemaname = current_schema() AND tablename = 'todos'`)
	if err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	defer indexRows.Close()
	indexes := make(map[string]bool)
	for indexRows.Next() {
		var name string
		if err := indexRows.Scan(&name); err != nil {
			t.Fatalf("scan index metadata: %v", err)
		}
		indexes[name] = true
	}
	if err := indexRows.Err(); err != nil {
		t.Fatalf("iterate index metadata: %v", err)
	}
	for _, name := range []string{"todo_status", "todo_updated_at"} {
		if !indexes[name] {
			t.Fatalf("todos missing index %q: %v", name, indexes)
		}
	}
}

func TestRedisCacheAndLock(t *testing.T) {
	host, port := startContainer(t, "redis:7-alpine", "6379/tcp", nil, "6379/tcp")
	client := redis.NewClient(&redis.Options{Addr: fmt.Sprintf("%s:%d", host, port)})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close redis client: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("redis ping: %v", err)
	}
	store := cache.NewRedisStore(client)
	c := cache.New[string](store, cache.Options{Namespace: "it", TTL: time.Minute})
	value, err := c.GetOrLoad(ctx, "k", func(context.Context) (string, error) { return "v", nil })
	if err != nil || value != "v" {
		t.Fatalf("cache GetOrLoad() = %q, %v", value, err)
	}
	if cached, err := c.GetOrLoad(ctx, "k", func(context.Context) (string, error) { return "other", nil }); err != nil || cached != "v" {
		t.Fatalf("cached value = %q, %v", cached, err)
	}
	locker := lock.NewRedisLocker(client)
	release, ok, err := locker.Acquire(ctx, "job", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Acquire() ok=%v err=%v", ok, err)
	}
	if _, ok, _ := locker.Acquire(ctx, "job", time.Minute); ok {
		t.Fatal("lock acquired twice")
	}
	if err := release(ctx); err != nil {
		t.Fatalf("release error = %v", err)
	}
}
