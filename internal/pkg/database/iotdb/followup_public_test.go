package iotdb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	dbpls "kratos-wsx-layout/internal/pkg/database/iotdb"
	"kratos-wsx-layout/internal/pkg/database/sqlscan"
)

type followupJSONNested struct {
	Count int  `json:"count"`
	Flag  bool `json:"flag"`
}

type followupJSONRecord struct {
	ID        int                 `json:"id"`
	Tags      []string            `json:"tags"`
	Meta      map[string]any      `json:"meta"`
	Nested    followupJSONNested  `json:"nested"`
	PtrNested *followupJSONNested `json:"ptr_nested"`
	Title     string              `json:"title"`
	Raw       sql.RawBytes        `json:"raw"`
}

type FollowupEmbed struct {
	ID    int    `json:"id"`
	Label string `json:"label"`
}

type FollowupEmbedValue struct {
	FollowupEmbed
	Name string `json:"name"`
}

type FollowupEmbedPtr struct {
	*FollowupEmbed
	Name string `json:"name"`
}

type followupTagRecord struct {
	ID           int    `sql:"identifier" json:"json_id"`
	SQLName      string `sql:"sql_name" json:"json_name"`
	SQLExcluded  string `sql:"-" json:"sql_excluded"`
	JSONExcluded string `json:"-" sql:"json_excluded"`
	DashComma    string `json:"-,"`
}

func TestIoTDBQuerySqlWithOptionsDecodeJSONRawBytesTagsAndStrictClose(t *testing.T) {
	t.Run("DecodeJSON fields null and invalid", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id", "tags", "meta", "nested", "ptr_nested", "title", "raw"},
			rows: [][]driver.Value{
				{int64(1), []byte(`["a","b"]`), []byte(`{"k":"v","n":2}`), []byte(`{"count":2,"flag":true}`), []byte(`{"count":3}`), "hello", []byte("raw1")},
				{int64(2), nil, nil, nil, nil, "only", nil},
			},
		}}}
		client := newFakeClient(t, b)
		var records []followupJSONRecord
		if err := client.QuerySqlWithOptions(&records, `SELECT id, tags, meta, nested, ptr_nested, title, raw FROM root.u`, sqlscan.ScanOptions{DecodeJSON: true}); err != nil {
			t.Fatalf("QuerySqlWithOptions(DecodeJSON) error = %v", err)
		}
		if len(records) != 2 {
			t.Fatalf("records len = %d, want 2", len(records))
		}
		r := records[0]
		if r.ID != 1 || !reflect.DeepEqual(r.Tags, []string{"a", "b"}) || r.Meta["k"] != "v" {
			t.Fatalf("records[0] = %#v", r)
		}
		if r.Meta["n"] != float64(2) {
			t.Fatalf("records[0].Meta[n] = %#v, want float64(2)", r.Meta["n"])
		}
		if r.Nested.Count != 2 || !r.Nested.Flag || r.PtrNested == nil || r.PtrNested.Count != 3 || r.Title != "hello" || string(r.Raw) != "raw1" {
			t.Fatalf("records[0] = %#v", r)
		}
		r2 := records[1]
		if r2.ID != 2 || len(r2.Tags) != 0 || r2.Meta != nil || r2.Nested != (followupJSONNested{}) || r2.PtrNested != nil || r2.Title != "only" || r2.Raw != nil {
			t.Fatalf("records[1] = %#v", r2)
		}

		bBad := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"tags"},
			rows:    [][]driver.Value{{[]byte("not-json")}},
		}}}
		clientBad := newFakeClient(t, bBad)
		var bad []followupJSONRecord
		err := clientBad.QuerySqlWithOptions(&bad, `SELECT tags FROM root.u`, sqlscan.ScanOptions{DecodeJSON: true})
		if err == nil || !strings.Contains(err.Error(), "decode json column") || !strings.Contains(err.Error(), "tags") {
			t.Fatalf("QuerySqlWithOptions(invalid JSON) error = %v, want decode error with column", err)
		}
		if bBad.closedRows() == 0 {
			t.Fatal("QuerySqlWithOptions(invalid JSON) did not close rows")
		}
	})

	t.Run("RawBytes copy isolation", func(t *testing.T) {
		buf := []byte("raw")
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"raw"}, rows: [][]driver.Value{{buf}}},
			{columns: []string{"raw"}, rows: [][]driver.Value{{buf}}},
		}}
		client := newFakeClient(t, b)
		var record struct {
			Raw sql.RawBytes `json:"raw"`
		}
		if err := client.QuerySql(&record, `SELECT raw FROM root.u`); err != nil {
			t.Fatalf("QuerySql(struct RawBytes) error = %v", err)
		}
		buf[0] = 'X'
		if string(record.Raw) != "raw" {
			t.Fatalf("struct RawBytes aliased driver buffer: %q", record.Raw)
		}
		buf[0] = 'r'
		var raw sql.RawBytes
		if err := client.QuerySql(&raw, `SELECT raw FROM root.u`); err != nil {
			t.Fatalf("QuerySql(RawBytes) error = %v", err)
		}
		buf[0] = 'Y'
		if string(raw) != "raw" {
			t.Fatalf("RawBytes aliased driver buffer: %q", raw)
		}
	})

	t.Run("embedded struct and pointer", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"id", "label", "name"}, rows: [][]driver.Value{{int64(1), "l1", "n1"}}},
			{columns: []string{"id", "label", "name"}, rows: [][]driver.Value{{int64(2), "l2", "n2"}}},
		}}
		client := newFakeClient(t, b)
		var value FollowupEmbedValue
		if err := client.QuerySql(&value, `SELECT id, label, name FROM root.u`); err != nil {
			t.Fatalf("QuerySql(embedded value) error = %v", err)
		}
		if value.ID != 1 || value.Label != "l1" || value.Name != "n1" {
			t.Fatalf("embedded value = %#v", value)
		}
		var ptr FollowupEmbedPtr
		if err := client.QuerySql(&ptr, `SELECT id, label, name FROM root.u`); err != nil {
			t.Fatalf("QuerySql(embedded pointer) error = %v", err)
		}
		if ptr.FollowupEmbed == nil || ptr.ID != 2 || ptr.Label != "l2" || ptr.Name != "n2" {
			t.Fatalf("embedded pointer = %#v", ptr)
		}
	})

	t.Run("tag priority and exclusion", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"identifier", "json_id", "sql_name", "json_name", "sql_excluded", "json_excluded", "-"},
			rows:    [][]driver.Value{{int64(1), int64(99), "s", "j", "x", "y", "dash"}},
		}}}
		client := newFakeClient(t, b)
		var record followupTagRecord
		if err := client.QuerySql(&record, `SELECT identifier, json_id, sql_name, json_name, sql_excluded, json_excluded, "-" FROM root.u`); err != nil {
			t.Fatalf("QuerySql(tags) error = %v", err)
		}
		if record.ID != 1 || record.SQLName != "s" || record.SQLExcluded != "" || record.JSONExcluded != "" || record.DashComma != "dash" {
			t.Fatalf("tag record = %#v", record)
		}
	})

	t.Run("strict columns failure closes rows", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id", "extra"},
			rows:    [][]driver.Value{{int64(1), "x"}},
		}}}
		client := newFakeClient(t, b)
		var users []iotdbUser
		err := client.QuerySqlWithOptions(&users, `SELECT id, extra FROM root.u`, sqlscan.ScanOptions{StrictColumns: true})
		if err == nil || !strings.Contains(err.Error(), "unknown column") {
			t.Fatalf("QuerySqlWithOptions(strict) error = %v, want unknown column", err)
		}
		if b.closedRows() == 0 {
			t.Fatal("QuerySqlWithOptions(strict failure) did not close rows")
		}
	})
}

func assertFollowupPageUnchanged(t *testing.T, page *dbpls.PageData) {
	t.Helper()
	if page.Count != 77 || page.PageCount != 88 {
		t.Fatalf("page mutated: %+v, want Count=77 PageCount=88", page)
	}
}

func TestIoTDBSelectByPageErrorsPreservePage(t *testing.T) {
	var dest []iotdbUser
	maxInt := int(^uint(0) >> 1)

	t.Run("SelectByPage validation and count/data errors", func(t *testing.T) {
		page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
		b := &fakeBehavior{}
		client := newFakeClient(t, b)

		cases := []struct {
			name string
			run  func() error
			want error
			pref string
		}{
			{"nil dest", func() error { return client.SelectByPage(`SELECT id FROM root.u`, nil, page) }, dbpls.ErrNilDestination, ""},
			{"empty sql", func() error { return client.SelectByPage(" ; -- x", &dest, page) }, dbpls.ErrEmptySQL, ""},
			{"unsupported", func() error { return client.SelectByPage(`SELECT id FROM root.u LIMIT 1`, &dest, page) }, dbpls.ErrUnsupportedPagination, "dbpls: data query: "},
			{"placeholder mismatch", func() error {
				return client.SelectByPage(`SELECT id FROM root.u WHERE age >= ?`, &dest, page)
			}, dbpls.ErrPlaceholderMismatch, "dbpls: data query: "},
			{"unsupported param", func() error {
				return client.SelectByPage(`SELECT id FROM root.u WHERE age >= ?`, &dest, page, struct{}{})
			}, dbpls.ErrUnsupportedParamType, "dbpls: data query: "},
		}
		for _, tc := range cases {
			err := tc.run()
			if !errors.Is(err, tc.want) || (tc.pref != "" && !strings.HasPrefix(err.Error(), tc.pref)) {
				t.Fatalf("%s error = %v, want %v prefix %q", tc.name, err, tc.want, tc.pref)
			}
			assertFollowupPageUnchanged(t, page)
		}

		pageOverflow := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: maxInt}
		bOverflow := &fakeBehavior{}
		clientOverflow := newFakeClient(t, bOverflow)
		err := clientOverflow.SelectByPage(`SELECT id FROM root.u`, &dest, pageOverflow)
		if !errors.Is(err, dbpls.ErrPageOffsetOverflow) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("SelectByPage(overflow) error = %v, want ErrPageOffsetOverflow data prefix", err)
		}
		assertFollowupPageUnchanged(t, pageOverflow)
		if len(bOverflow.getQueries()) != 0 {
			t.Fatalf("overflow executed %d queries, want 0", len(bOverflow.getQueries()))
		}

		countErr := errors.New("followup count err")
		page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
		b = &fakeBehavior{queue: []fakeResult{{queryErr: countErr}}}
		client = newFakeClient(t, b)
		err = client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
		if !errors.Is(err, countErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
			t.Fatalf("count query error = %v", err)
		}
		assertFollowupPageUnchanged(t, page)

		rowsErr := errors.New("followup stream rows err")
		page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
		b = &fakeBehavior{queue: []fakeResult{{
			columns: []string{"id"},
			rows:    [][]driver.Value{{int64(1)}},
			rowErr:  rowsErr,
		}}}
		client = newFakeClient(t, b)
		err = client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
		if !errors.Is(err, rowsErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
			t.Fatalf("stream rows error = %v", err)
		}
		assertFollowupPageUnchanged(t, page)
		if b.closedRows() == 0 {
			t.Fatal("stream rows error did not close rows")
		}

		dataErr := errors.New("followup data err")
		page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
		b = &fakeBehavior{queue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
			{queryErr: dataErr},
		}}
		client = newFakeClient(t, b)
		err = client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
		if !errors.Is(err, dataErr) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("data query error = %v", err)
		}
		assertFollowupPageUnchanged(t, page)

		dataRowsErr := errors.New("followup data rows err")
		page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
		b = &fakeBehavior{queue: []fakeResult{
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, rowErr: dataRowsErr},
		}}
		client = newFakeClient(t, b)
		err = client.SelectByPage(`SELECT id FROM root.u`, &dest, page)
		if !errors.Is(err, dataRowsErr) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
			t.Fatalf("data rows error = %v", err)
		}
		assertFollowupPageUnchanged(t, page)
	})

	t.Run("WithCount and WithCountArgs error branches", func(t *testing.T) {
		modes := []struct {
			name string
			run  func(*dbpls.IoTDBClient, string, string, []any, []any, any, *dbpls.PageData) error
		}{
			{"WithCount", func(c *dbpls.IoTDBClient, dataSQL, countSQL string, countArgs, dataArgs []any, dest any, page *dbpls.PageData) error {
				var where []any
				if len(dataArgs) > 0 {
					where = dataArgs
				} else {
					where = countArgs
				}
				return c.SelectByPageWithCount(dataSQL, countSQL, dest, page, where...)
			}},
			{"WithCountArgs", func(c *dbpls.IoTDBClient, dataSQL, countSQL string, countArgs, dataArgs []any, dest any, page *dbpls.PageData) error {
				return c.SelectByPageWithCountArgs(dataSQL, countSQL, countArgs, dataArgs, dest, page)
			}},
		}

		for _, mode := range modes {
			t.Run(mode.name+"/count scan error", func(t *testing.T) {
				page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				b := &fakeBehavior{queue: []fakeResult{{columns: []string{"count"}, rows: [][]driver.Value{{"bad"}}}}}
				client := newFakeClient(t, b)
				err := mode.run(client, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page)
				if err == nil || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
					t.Fatalf("%s count scan error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, page)
			})

			t.Run(mode.name+"/count rows errors", func(t *testing.T) {
				for _, tc := range []struct {
					name   string
					rows   [][]driver.Value
					rowErr error
				}{
					{name: "zero rows err", rowErr: errors.New("count zero rows err")},
					{name: "after row err", rows: [][]driver.Value{{int64(1)}}, rowErr: errors.New("count after row err")},
				} {
					page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
					b := &fakeBehavior{queue: []fakeResult{{columns: []string{"count"}, rows: tc.rows, rowErr: tc.rowErr}}}
					client := newFakeClient(t, b)
					err := mode.run(client, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page)
					if !errors.Is(err, tc.rowErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
						t.Fatalf("%s/%s error = %v, want wrapped %v", mode.name, tc.name, err, tc.rowErr)
					}
					assertFollowupPageUnchanged(t, page)
					if b.closedRows() == 0 {
						t.Fatalf("%s/%s did not close rows", mode.name, tc.name)
					}
				}
			})

			t.Run(mode.name+"/count multi negative overflow", func(t *testing.T) {
				multiErr := mode.run(newFakeClient(t, &fakeBehavior{queue: []fakeResult{{
					columns: []string{"count"},
					rows:    [][]driver.Value{{int64(1)}, {int64(2)}},
				}}}), `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1})
				if !errors.Is(multiErr, dbpls.ErrInvalidCountResult) || !strings.HasPrefix(multiErr.Error(), "dbpls: count query: ") {
					t.Fatalf("%s multi rows error = %v", mode.name, multiErr)
				}

				page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				negErr := mode.run(newFakeClient(t, &fakeBehavior{queue: []fakeResult{{
					columns: []string{"count"},
					rows:    [][]driver.Value{{int64(-1)}},
				}}}), `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page)
				if !errors.Is(negErr, dbpls.ErrInvalidCountResult) || !errors.Is(negErr, dbpls.ErrInvalidCount) {
					t.Fatalf("%s negative error = %v, want both count sentinels", mode.name, negErr)
				}
				assertFollowupPageUnchanged(t, page)
			})

			t.Run(mode.name+"/count validation and query errors", func(t *testing.T) {
				page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				b := &fakeBehavior{}
				client := newFakeClient(t, b)
				err := mode.run(client, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u WHERE age >= ?`, nil, nil, &dest, page)
				if !errors.Is(err, dbpls.ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
					t.Fatalf("%s count placeholder mismatch error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, page)
				if len(b.getQueries()) != 0 {
					t.Fatalf("%s validation error executed %d queries", mode.name, len(b.getQueries()))
				}

				countErr := errors.New("followup count query err")
				page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				b = &fakeBehavior{queue: []fakeResult{{queryErr: countErr}}}
				client = newFakeClient(t, b)
				err = mode.run(client, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page)
				if !errors.Is(err, countErr) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
					t.Fatalf("%s count query error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, page)
			})

			t.Run(mode.name+"/data errors and overflow", func(t *testing.T) {
				dataErr := errors.New("followup data query err")
				page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				b := &fakeBehavior{queue: []fakeResult{
					{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
					{queryErr: dataErr},
				}}
				client := newFakeClient(t, b)
				err := mode.run(client, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page)
				if !errors.Is(err, dataErr) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
					t.Fatalf("%s data query error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, page)

				page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				b = &fakeBehavior{queue: []fakeResult{
					{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
					{columns: []string{"a", "b"}, rows: [][]driver.Value{{int64(1), int64(2)}}},
				}}
				client = newFakeClient(t, b)
				var n int
				err = mode.run(client, `SELECT a, b FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &n, page)
				if err == nil || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
					t.Fatalf("%s data scan error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, page)

				page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
				b = &fakeBehavior{queue: []fakeResult{
					{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
					{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}, rowErr: errors.New("followup data rows err")},
				}}
				client = newFakeClient(t, b)
				err = mode.run(client, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, page)
				if err == nil || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
					t.Fatalf("%s data rows error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, page)

				pageOverflow := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: maxInt}
				bOverflow := &fakeBehavior{}
				clientOverflow := newFakeClient(t, bOverflow)
				err = mode.run(clientOverflow, `SELECT id FROM root.u`, `SELECT count(*) FROM root.u`, nil, nil, &dest, pageOverflow)
				if !errors.Is(err, dbpls.ErrPageOffsetOverflow) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
					t.Fatalf("%s overflow error = %v", mode.name, err)
				}
				assertFollowupPageUnchanged(t, pageOverflow)
				if len(bOverflow.getQueries()) != 0 {
					t.Fatalf("%s overflow executed %d queries", mode.name, len(bOverflow.getQueries()))
				}
			})
		}
	})
}

func TestIoTDBCountPaginationPlaceholdersAndArgSeparation(t *testing.T) {
	var dest []int

	t.Run("numeric out of order and reused", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 2, PageCurrent: 1}
		if err := client.SelectByPageWithCountArgs(
			`SELECT id FROM root.u WHERE age >= ?`,
			`SELECT count(*) FROM root.u WHERE a = $2 AND b = $1 AND c = $2`,
			[]any{10, 20}, []any{20},
			&dest, page,
		); err != nil {
			t.Fatalf("SelectByPageWithCountArgs(numeric) error = %v", err)
		}
		if page.Count != 2 || page.PageCount != 1 || len(dest) != 1 {
			t.Fatalf("page=%+v dest=%v", page, dest)
		}
		queries := b.getQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if queries[0].query != `SELECT count(*) FROM root.u WHERE a = $2 AND b = $1 AND c = $2` || !reflect.DeepEqual(queries[0].args, []any{int64(10), int64(20)}) {
			t.Fatalf("count query = %q args=%#v", queries[0].query, queries[0].args)
		}
		if !reflect.DeepEqual(queries[1].args, []any{int64(20), int64(2), int64(0)}) {
			t.Fatalf("data args = %#v", queries[1].args)
		}
	})

	t.Run("named placeholders", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(1)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		if err := client.SelectByPageWithCountArgs(
			`SELECT id FROM root.u WHERE age >= ?`,
			`SELECT count(*) FROM root.u WHERE name = @name AND age >= @age`,
			[]any{sql.Named("name", "x"), sql.Named("age", 20)}, []any{20},
			&dest, page,
		); err != nil {
			t.Fatalf("SelectByPageWithCountArgs(named) error = %v", err)
		}
		queries := b.getQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if !reflect.DeepEqual(queries[0].args, []any{"x", int64(20)}) || !reflect.DeepEqual(queries[0].argNames, []string{"name", "age"}) {
			t.Fatalf("count args=%#v names=%#v", queries[0].args, queries[0].argNames)
		}
	})

	t.Run("mixed placeholders rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			countSQL  string
			countArgs []any
		}{
			{"numeric and positional", `SELECT count(*) FROM root.u WHERE a = $1 AND b = ?`, []any{1, 2}},
			{"named and positional", `SELECT count(*) FROM root.u WHERE a = @a AND b = ?`, []any{sql.Named("a", 1), 2}},
		} {
			page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
			b := &fakeBehavior{}
			client := newFakeClient(t, b)
			err := client.SelectByPageWithCountArgs(`SELECT id FROM root.u`, tc.countSQL, tc.countArgs, nil, &dest, page)
			if !errors.Is(err, dbpls.ErrMixedPlaceholders) || !errors.Is(err, dbpls.ErrPlaceholderMismatch) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
				t.Fatalf("%s error = %v, want mixed count error", tc.name, err)
			}
			assertFollowupPageUnchanged(t, page)
			if len(b.getQueries()) != 0 {
				t.Fatalf("%s executed %d queries, want 0", tc.name, len(b.getQueries()))
			}
		}
	})

	t.Run("count and data args separated", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(3)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		if err := client.SelectByPageWithCountArgs(
			`SELECT id FROM root.u WHERE age >= ? AND status = ?`,
			`SELECT count(*) FROM root.u WHERE age >= ?`,
			[]any{10}, []any{20, "ok"},
			&dest, page,
		); err != nil {
			t.Fatalf("SelectByPageWithCountArgs(separated) error = %v", err)
		}
		queries := b.getQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if !reflect.DeepEqual(queries[0].args, []any{int64(10)}) {
			t.Fatalf("count args = %#v, want [10]", queries[0].args)
		}
		if !reflect.DeepEqual(queries[1].args, []any{int64(20), "ok", int64(1), int64(0)}) {
			t.Fatalf("data args = %#v", queries[1].args)
		}
	})

	t.Run("order by args only for data query", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
			{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
		if err := client.SelectByPageWithCountArgs(
			`SELECT id FROM root.u WHERE age >= ? ORDER BY CASE WHEN ? = 1 THEN id ELSE name END`,
			`SELECT count(*) FROM root.u`,
			nil, []any{20, "x"},
			&dest, page,
		); err != nil {
			t.Fatalf("SelectByPageWithCountArgs(order by data args) error = %v", err)
		}
		queries := b.getQueries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if len(queries[0].args) != 0 {
			t.Fatalf("count args = %#v, want empty", queries[0].args)
		}
		if !reflect.DeepEqual(queries[1].args, []any{int64(20), "x", int64(1), int64(0)}) {
			t.Fatalf("data args = %#v", queries[1].args)
		}
	})
}

func TestIoTDBSlimitSoffsetLockOptionStagePrefixes(t *testing.T) {
	var dest []int
	clauses := []string{
		`SELECT id FROM root.u SLIMIT 1`,
		`SELECT id FROM root.u SOFFSET 1`,
		`SELECT id FROM root.u LOCK IN SHARE MODE`,
		`SELECT id FROM root.u OPTION (MAXDOP 1)`,
	}
	for _, sqlStr := range clauses {
		t.Run(sqlStr, func(t *testing.T) {
			page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
			b := &fakeBehavior{}
			client := newFakeClient(t, b)
			err := client.SelectByPage(sqlStr, &dest, page)
			if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
				t.Fatalf("SelectByPage(%q) error = %v, want data prefix", sqlStr, err)
			}
			assertFollowupPageUnchanged(t, page)
			if len(b.getQueries()) != 0 {
				t.Fatalf("SelectByPage(%q) executed %d queries", sqlStr, len(b.getQueries()))
			}

			page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
			b = &fakeBehavior{}
			client = newFakeClient(t, b)
			err = client.SelectByPageWithCount(sqlStr, `SELECT count(*) FROM root.u`, &dest, page)
			if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), "dbpls: data query: ") {
				t.Fatalf("WithCount data(%q) error = %v, want data prefix", sqlStr, err)
			}
			assertFollowupPageUnchanged(t, page)
			if len(b.getQueries()) != 0 {
				t.Fatalf("WithCount data(%q) executed %d queries", sqlStr, len(b.getQueries()))
			}

			page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
			b = &fakeBehavior{}
			client = newFakeClient(t, b)
			err = client.SelectByPageWithCount(`SELECT id FROM root.u`, sqlStr, &dest, page)
			if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
				t.Fatalf("WithCount count(%q) error = %v, want count prefix", sqlStr, err)
			}
			assertFollowupPageUnchanged(t, page)
			if len(b.getQueries()) != 0 {
				t.Fatalf("WithCount count(%q) executed %d queries", sqlStr, len(b.getQueries()))
			}

			page = &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
			b = &fakeBehavior{}
			client = newFakeClient(t, b)
			err = client.SelectByPageWithCountArgs(`SELECT id FROM root.u`, sqlStr, nil, nil, &dest, page)
			if !errors.Is(err, dbpls.ErrUnsupportedPagination) || !strings.HasPrefix(err.Error(), "dbpls: count query: ") {
				t.Fatalf("WithCountArgs count(%q) error = %v, want count prefix", sqlStr, err)
			}
			assertFollowupPageUnchanged(t, page)
			if len(b.getQueries()) != 0 {
				t.Fatalf("WithCountArgs count(%q) executed %d queries", sqlStr, len(b.getQueries()))
			}
		})
	}
}

func TestIoTDBStreamCountZeroRowsPingCancelAndConcurrentClose(t *testing.T) {
	t.Run("stream count zero rows", func(t *testing.T) {
		b := &fakeBehavior{queue: []fakeResult{
			{columns: []string{"id"}},
			{columns: []string{"id"}},
		}}
		client := newFakeClient(t, b)
		page := &dbpls.PageData{Count: 77, PageCount: 88, PageSize: 2, PageCurrent: 1}
		var dest []int
		if err := client.SelectByPage(`SELECT id FROM root.u`, &dest, page); err != nil {
			t.Fatalf("SelectByPage(zero stream count) error = %v", err)
		}
		if page.Count != 0 || page.PageCount != 0 {
			t.Fatalf("page = %+v, want Count=0 PageCount=0", page)
		}
		if len(dest) != 0 {
			t.Fatalf("dest = %v, want empty", dest)
		}
		if len(b.getQueries()) != 2 {
			t.Fatalf("queries = %d, want 2", len(b.getQueries()))
		}
		if b.closedRows() < 2 {
			t.Fatalf("closedRows = %d, want >= 2", b.closedRows())
		}
	})

	t.Run("ping canceled context", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := client.PingContext(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("PingContext(canceled) error = %v, want context.Canceled", err)
		}
	})

	t.Run("concurrent ping close", func(t *testing.T) {
		client := newFakeClient(t, &fakeBehavior{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = client.PingContext(context.Background())
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.Close()
		}()
		wg.Wait()
	})

	t.Run("blocking query cancel with concurrent close", func(t *testing.T) {
		started := make(chan struct{})
		block := make(chan struct{})
		b := &fakeBehavior{queue: []fakeResult{{started: started, block: block}}}
		client := newFakeClient(t, b)
		ctx, cancel := context.WithCancel(context.Background())
		var dest []int
		errCh := make(chan error, 1)
		go func() {
			errCh <- client.QuerySqlContext(ctx, &dest, `SELECT id FROM root.u`)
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
			t.Fatal("blocking query did not return")
		}
	})
}

func TestIoTDBDSNErrorChainsExternal(t *testing.T) {
	if _, err := dbpls.NewIoTDBDb(nil); !errors.Is(err, dbpls.ErrNilConfig) {
		t.Fatalf("NewIoTDBDb(nil) error = %v, want ErrNilConfig", err)
	}
	if _, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{DSN: ""}); !errors.Is(err, dbpls.ErrEmptyDSN) {
		t.Fatalf("NewIoTDBDb(empty dsn) error = %v, want ErrEmptyDSN", err)
	}
	if _, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{DSN: "iotdb://127.0.0.1:6667", DataBaseType: "other"}); !errors.Is(err, dbpls.ErrUnsupportedDBType) {
		t.Fatalf("NewIoTDBDb(unsupported type) error = %v, want ErrUnsupportedDBType", err)
	}
	_, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{DSN: "://"})
	if !errors.Is(err, dbpls.ErrInvalidDSN) {
		t.Fatalf("NewIoTDBDb(://) error = %v, want ErrInvalidDSN", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("NewIoTDBDb(://) error = %v, want wrapped *url.Error", err)
	}
	pingErr := errors.New("followup ping sentinel")
	b := &fakeBehavior{pingErr: pingErr}
	if _, err := dbpls.NewIoTDBDb(&dbpls.ConnectConfig{DeviceName: fakeDriverName, DSN: registerFakeBehavior(t, b)}); !errors.Is(err, pingErr) || !strings.HasPrefix(err.Error(), "ping iotdb: ") {
		t.Fatalf("NewIoTDBDb(ping error) error = %v, want wrapped %v", err, pingErr)
	}
}

type followupCountingValuer struct {
	calls int
	value driver.Value
}

func (v *followupCountingValuer) Value() (driver.Value, error) {
	v.calls++
	return v.value, nil
}

func TestIoTDBStreamCountUsesNormalizedDataArgs(t *testing.T) {
	b := &fakeBehavior{queue: []fakeResult{
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
	}}
	client := newFakeClient(t, b)
	var ids []int
	page := &dbpls.PageData{PageSize: 1, PageCurrent: 1}
	valuer := &followupCountingValuer{value: int64(20)}
	sqlStr := `SELECT id FROM root.u WHERE age >= ? ORDER BY CASE WHEN ? = 1 THEN id ELSE name END`
	if err := client.SelectByPage(sqlStr, &ids, page, valuer, "x"); err != nil {
		t.Fatalf("SelectByPage() error = %v", err)
	}
	if valuer.calls != 1 {
		t.Fatalf("Valuer.Value calls = %d, want 1 (same normalized args reused)", valuer.calls)
	}
	queries := b.getQueries()
	if len(queries) != 2 {
		t.Fatalf("queries = %d, want 2", len(queries))
	}
	if !reflect.DeepEqual(queries[0].args, []any{int64(20)}) {
		t.Fatalf("count stream args = %#v, want normalized [20]", queries[0].args)
	}
	if !reflect.DeepEqual(queries[1].args, []any{int64(20), "x", int64(1), int64(0)}) {
		t.Fatalf("data args = %#v", queries[1].args)
	}
}

func registerFakeBehavior(t *testing.T, b *fakeBehavior) string {
	t.Helper()
	dsn := fmt.Sprintf("followup-fake-%d", fakeSeq.Add(1))
	fakeRegistry.Store(dsn, b)
	t.Cleanup(func() { fakeRegistry.Delete(dsn) })
	return dsn
}
