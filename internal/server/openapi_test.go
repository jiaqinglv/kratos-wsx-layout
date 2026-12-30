package server

import (
	"context"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestOpenAPISpec(t *testing.T) {
	if len(openAPISpec) == 0 {
		t.Fatal("embedded OpenAPI spec is empty")
	}
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openAPISpec)
	if err != nil {
		t.Fatalf("LoadFromData() error = %v", err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("OpenAPI validate error = %v", err)
	}
}

func TestOpenAPIEnvelopeSchemas(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openAPISpec)
	if err != nil {
		t.Fatalf("LoadFromData() error = %v", err)
	}
	if doc.Components.Schemas["response.Envelope"] == nil || doc.Components.Schemas["response.Error"] == nil {
		t.Fatal("missing response envelope component schemas")
	}
	for _, tc := range []struct {
		path, method, dataRef string
	}{
		{"/v1/todos/create", "POST", "#/components/schemas/todo.v1.Todo"},
		{"/v1/todos/list", "GET", "#/components/schemas/todo.v1.TodoSet"},
		{"/v1/todos/update", "PUT", "#/components/schemas/todo.v1.Todo"},
		{"/v1/todos/{id}", "GET", "#/components/schemas/todo.v1.Todo"},
	} {
		item := doc.Paths.Find(tc.path)
		if item == nil {
			t.Fatalf("missing path %s", tc.path)
		}
		op := item.GetOperation(tc.method)
		if op == nil {
			t.Fatalf("missing operation %s %s", tc.method, tc.path)
		}
		resp := op.Responses.Status(200)
		if resp == nil || resp.Value == nil {
			t.Fatalf("%s %s missing 200 response", tc.method, tc.path)
		}
		mt := resp.Value.Content.Get("application/json")
		if mt == nil || mt.Schema == nil || mt.Schema.Value == nil || len(mt.Schema.Value.AllOf) != 2 {
			t.Fatalf("%s %s response schema not wrapped", tc.method, tc.path)
		}
		if mt.Schema.Value.AllOf[0].Ref != "#/components/schemas/response.Envelope" {
			t.Fatalf("%s %s envelope ref = %q", tc.method, tc.path, mt.Schema.Value.AllOf[0].Ref)
		}
		data := mt.Schema.Value.AllOf[1].Value.Properties["data"]
		if data == nil || data.Ref != tc.dataRef {
			t.Fatalf("%s %s data ref = %v, want %s", tc.method, tc.path, data, tc.dataRef)
		}
		if op.Responses.Default() == nil {
			t.Fatalf("%s %s missing default error response", tc.method, tc.path)
		}
	}
	// DELETE returns Empty, wrapped as object data
	deleteOp := doc.Paths.Find("/v1/todos/{id}").Delete
	deleteSchema := deleteOp.Responses.Status(200).Value.Content.Get("application/json").Schema.Value
	data := deleteSchema.AllOf[1].Value.Properties["data"]
	if data == nil || data.Value == nil || data.Value.Type == nil || !data.Value.Type.Is("object") {
		t.Fatalf("delete data schema = %+v", data)
	}
	// server-streaming endpoint uses SSE media type and is not wrapped
	watch := doc.Paths.Find("/v1/todos/watch").GetOperation("GET")
	if watch == nil {
		t.Fatal("watch should be documented as GET SSE endpoint")
	}
	if !strings.Contains(watch.Description, "快照") || !strings.Contains(watch.Description, "snapshot") {
		t.Fatalf("watch description should state snapshot semantics: %q", watch.Description)
	}
	if watch.RequestBody != nil {
		t.Fatal("watch GET should not declare a request body")
	}
	watchResp := watch.Responses.Status(200)
	if watchResp == nil || watchResp.Value.Content.Get("text/event-stream") == nil {
		t.Fatal("watch should expose text/event-stream response")
	}
	watchSchema := watchResp.Value.Content.Get("text/event-stream").Schema
	if watchSchema == nil || watchSchema.Ref != "#/components/schemas/todo.v1.TodoEvent" {
		t.Fatalf("watch SSE schema = %+v, want TodoEvent", watchSchema)
	}
	if watchResp.Value.Content.Get("application/json") != nil {
		t.Fatal("watch should not expose application/json response")
	}
	if watch.Responses.Default() == nil {
		t.Fatal("watch missing default error response")
	}
	// bidirectional streaming endpoint is documented as the actual GET WebSocket
	// handshake, with frame schemas carried by the x-websocket extension.
	syncItem := doc.Paths.Find("/v1/todos/sync")
	if syncItem == nil {
		t.Fatal("missing /v1/todos/sync path")
	}
	syncOp := syncItem.GetOperation("GET")
	if syncOp == nil {
		t.Fatal("sync should be documented as GET WebSocket handshake")
	}
	if syncItem.GetOperation("POST") != nil {
		t.Fatal("sync should not expose POST operation")
	}
	if syncOp.RequestBody != nil || len(syncOp.Parameters) != 0 {
		t.Fatal("sync GET handshake should not declare requestBody or parameters")
	}
	if syncOp.Responses.Status(101) == nil || syncOp.Responses.Default() == nil {
		t.Fatal("sync should expose 101 upgrade and default error response")
	}
	frames, ok := syncOp.Extensions["x-websocket"].(map[string]any)
	if !ok {
		t.Fatalf("sync x-websocket extension = %#v", syncOp.Extensions["x-websocket"])
	}
	requestFrame, _ := frames["request"].(map[string]any)
	if requestFrame["$ref"] != "#/components/schemas/todo.v1.SyncTodoRequest" {
		t.Fatalf("sync x-websocket request = %#v", frames["request"])
	}
	responseFrame, _ := frames["response"].(map[string]any)
	if responseFrame["$ref"] != "#/components/schemas/todo.v1.TodoEvent" {
		t.Fatalf("sync x-websocket response = %#v", frames["response"])
	}
}
