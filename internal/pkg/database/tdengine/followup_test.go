package tdengine_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	dbpls "kratos-wsx-layout/internal/pkg/database/tdengine"
)

func TestTDengineSelectByPageOffsetOverflowAllPublic(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	cases := []struct {
		name string
		run  func(*dbpls.TDengineClient, *dbpls.PageData, *[]int) error
	}{
		{"SelectByPage", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPage(`SELECT id FROM t`, d, p)
		}},
		{"SelectByPageContext", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPageContext(context.Background(), `SELECT id FROM t`, d, p)
		}},
		{"SelectByPageWithCount", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, d, p)
		}},
		{"SelectByPageWithCountContext", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPageWithCountContext(context.Background(), `SELECT id FROM t`, `SELECT COUNT(*) FROM t`, d, p)
		}},
		{"SelectByPageWithCountArgs", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPageWithCountArgs(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, nil, nil, d, p)
		}},
		{"SelectByPageWithCountArgsContext", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPageWithCountArgsContext(context.Background(), `SELECT id FROM t`, `SELECT COUNT(*) FROM t`, nil, nil, d, p)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBehavior{}
			client := newFakeClient(t, b)
			page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: maxInt}
			var dest []int
			err := tc.run(client, page, &dest)
			if !errors.Is(err, dbpls.ErrPageOffsetOverflow) {
				t.Fatalf("%s(offset overflow) error = %v, want ErrPageOffsetOverflow", tc.name, err)
			}
			if page.Count != 77 || page.PageCount != 88 || page.PageSize != 2 || page.PageCurrent != maxInt {
				t.Fatalf("%s(offset overflow) mutated page: %+v", tc.name, page)
			}
			if queries := b.recordedQueries(); len(queries) != 0 {
				t.Fatalf("%s(offset overflow) executed %d queries, want 0", tc.name, len(queries))
			}
		})
	}
}

func TestTDengineSelectByPageZeroCountSuccess(t *testing.T) {
	cases := []struct {
		name string
		run  func(*dbpls.TDengineClient, *dbpls.PageData, *[]int) error
	}{
		{"SelectByPage", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPage(`SELECT id FROM t`, d, p)
		}},
		{"SelectByPageWithCount", func(c *dbpls.TDengineClient, p *dbpls.PageData, d *[]int) error {
			return c.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, d, p)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &fakeBehavior{queryQueue: []fakeResult{
				{columns: []string{"count"}, rows: [][]driver.Value{{int64(0)}}},
				{columns: []string{"id"}},
			}}
			client := newFakeClient(t, b)
			page := &dbpls.PageData{Count: 9, PageCount: 9, PageSize: 2, PageCurrent: 1}
			dest := []int{9}
			if err := tc.run(client, page, &dest); err != nil {
				t.Fatalf("%s(zero count) error = %v", tc.name, err)
			}
			if page.Count != 0 || page.PageCount != 0 || page.PageSize != 2 || page.PageCurrent != 1 {
				t.Fatalf("%s(zero count) page = %+v, want Count=0 PageCount=0", tc.name, page)
			}
			if len(dest) != 0 {
				t.Fatalf("%s(zero count) dest = %v, want empty", tc.name, dest)
			}
			if queries := b.recordedQueries(); len(queries) != 2 {
				t.Fatalf("%s(zero count) queries = %d, want 2", tc.name, len(queries))
			}
		})
	}
}

func TestTDenginePaginationRejectsFetchSlimitSoffset(t *testing.T) {
	clauses := []string{
		`SELECT id FROM t FETCH FIRST 1 ROWS ONLY`,
		`SELECT id FROM t FETCH NEXT 1 ROWS ONLY`,
		`SELECT id FROM t SLIMIT 1`,
		`SELECT id FROM t SOFFSET 1`,
	}
	for _, sqlStr := range clauses {
		t.Run(sqlStr, func(t *testing.T) {
			for _, mode := range []string{"select", "withcount-data", "withcount-count"} {
				b := &fakeBehavior{}
				client := newFakeClient(t, b)
				page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				var dest []int
				var err error
				switch mode {
				case "select":
					err = client.SelectByPage(sqlStr, &dest, page)
				case "withcount-data":
					err = client.SelectByPageWithCount(sqlStr, `SELECT COUNT(*) FROM t`, &dest, page)
				case "withcount-count":
					err = client.SelectByPageWithCount(`SELECT id FROM t`, sqlStr, &dest, page)
				}
				if !errors.Is(err, dbpls.ErrUnsupportedPagination) {
					t.Fatalf("%s(%q) error = %v, want ErrUnsupportedPagination", mode, sqlStr, err)
				}
				if page.Count != 77 || page.PageCount != 88 {
					t.Fatalf("%s(%q) mutated page: %+v", mode, sqlStr, page)
				}
				if queries := b.recordedQueries(); len(queries) != 0 {
					t.Fatalf("%s(%q) executed %d queries, want 0", mode, sqlStr, len(queries))
				}
			}
		})
	}
}

func TestTDengineOrderByPlaceholderArgTrimming(t *testing.T) {
	t.Run("only order by placeholder", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		var ids []int
		if err := client.SelectByPage(
			`SELECT id FROM t ORDER BY CASE WHEN ? = 1 THEN id ELSE 0 END`,
			&ids, page, 1,
		); err != nil {
			t.Fatalf("SelectByPage(order-only placeholder) error = %v", err)
		}
		if page.Count != 2 || page.PageCount != 1 || len(ids) != 2 {
			t.Fatalf("page=%+v ids=%v", page, ids)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if want := "SELECT COUNT(*) FROM (SELECT id FROM t\n) x"; queries[0].query != want {
			t.Fatalf("count query = %q, want %q", queries[0].query, want)
		}
		if want := "SELECT id FROM t ORDER BY CASE WHEN 1 = 1 THEN id ELSE 0 END\nLIMIT 2 OFFSET 0"; queries[1].query != want {
			t.Fatalf("data query = %q, want %q", queries[1].query, want)
		}
	})

	t.Run("multiple order by placeholders", func(t *testing.T) {
		b := &fakeBehavior{queryQueue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(5)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(3)}, {int64(4)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 2}
		var ids []int
		if err := client.SelectByPage(
			`SELECT id FROM t WHERE age >= ? ORDER BY CASE WHEN name = ? THEN ? ELSE ? END`,
			&ids, page, 18, "a", 0, 1,
		); err != nil {
			t.Fatalf("SelectByPage(multi order placeholders) error = %v", err)
		}
		if page.Count != 5 || page.PageCount != 3 || len(ids) != 2 {
			t.Fatalf("page=%+v ids=%v", page, ids)
		}
		queries := b.recordedQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if want := "SELECT COUNT(*) FROM (SELECT id FROM t WHERE age >= 18\n) x"; queries[0].query != want {
			t.Fatalf("count query = %q, want %q", queries[0].query, want)
		}
		if want := `SELECT id FROM t WHERE age >= 18 ORDER BY CASE WHEN name = 'a' THEN 0 ELSE 1 END` + "\nLIMIT 2 OFFSET 2"; queries[1].query != want {
			t.Fatalf("data query = %q, want %q", queries[1].query, want)
		}
	})
}

func TestTDengineCountErrorChainsAndAtomicPage(t *testing.T) {
	cases := []struct {
		name      string
		rows      [][]driver.Value
		wantCount bool
		wantSub   string
	}{
		{name: "multiple rows", rows: [][]driver.Value{{int64(1)}, {int64(2)}}, wantCount: true, wantSub: "multiple rows"},
		{name: "negative value", rows: [][]driver.Value{{int64(-3)}}, wantCount: true, wantSub: "negative"},
		{name: "zero rows", rows: nil, wantCount: false, wantSub: "no rows"},
	}
	for _, tc := range cases {
		for _, mode := range []string{"select", "withcount"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				b := &fakeBehavior{queryQueue: []fakeResult{{columns: []string{"count"}, rows: tc.rows}}}
				client := newFakeClient(t, b)
				page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				var dest []int
				var err error
				if mode == "select" {
					err = client.SelectByPage(`SELECT id FROM t`, &dest, page)
				} else {
					err = client.SelectByPageWithCount(`SELECT id FROM t`, `SELECT COUNT(*) FROM t`, &dest, page)
				}
				if !errors.Is(err, dbpls.ErrInvalidCountResult) || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error = %v, want ErrInvalidCountResult containing %q", err, tc.wantSub)
				}
				if got := errors.Is(err, dbpls.ErrInvalidCount); got != tc.wantCount {
					t.Fatalf("errors.Is(err, ErrInvalidCount) = %v, want %v (err=%v)", got, tc.wantCount, err)
				}
				if page.Count != 77 || page.PageCount != 88 {
					t.Fatalf("page mutated: %+v", page)
				}
				if queries := b.recordedQueries(); len(queries) != 1 {
					t.Fatalf("queries = %d, want only count query", len(queries))
				}
			})
		}
	}
}

func TestTDengineConcurrentCloseAndBlockingQueryCancel(t *testing.T) {
	started := make(chan struct{})
	block := make(chan struct{})
	b := &fakeBehavior{queryQueue: []fakeResult{{started: started, block: block}}}
	dsn := registerFake(t, b)
	client, err := dbpls.NewTDengineClient(&dbpls.ConnectConfig{
		DataBaseType: string(dbpls.DB_TDengine),
		DeviceName:   fakeTDengineDriverName,
		DSN:          dsn,
		SkipPing:     true,
	})
	if err != nil {
		t.Fatalf("NewTDengineClient() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		var id int
		errCh <- client.QuerySqlContext(ctx, &id, `SELECT id FROM t`)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocking query did not start")
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.Close()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		cancel()
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Close/cancel blocked")
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("QuerySqlContext(canceled while closing) error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocking query did not return after cancel")
	}
}
