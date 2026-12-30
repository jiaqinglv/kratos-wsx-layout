package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"gopkg.in/yaml.v3"
)

func ptr[T any](v T) *T { return &v }

func writeDescriptor(t *testing.T) string {
	t.Helper()
	set := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{
		Name:    ptr("test/v1/test.proto"),
		Package: ptr("test.v1"),
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: ptr("TestService"),
			Method: []*descriptorpb.MethodDescriptorProto{
				{Name: ptr("GetItem")},
				{Name: ptr("StreamItems"), ServerStreaming: ptr(true), OutputType: ptr(".test.v1.StreamEvent")},
				{Name: ptr("Bidi"), ClientStreaming: ptr(true), ServerStreaming: ptr(true), OutputType: ptr(".test.v1.StreamEvent")},
			},
		}},
	}}}
	data, err := proto.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "api.desc")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const sampleOpenAPI = `openapi: 3.0.3
paths:
  /get:
    get:
      operationId: TestService_GetItem
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Test.Item'
  /empty:
    get:
      operationId: TestService_Empty
      parameters:
        - name: q
          in: query
          schema:
            type: string
      responses:
        "200":
          description: OK
          content: {}
  /stream:
    get:
      operationId: TestService_StreamItems
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Test.Item'
  /bidi:
    post:
      operationId: TestService_Bidi
      requestBody:
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/Test.BidiRequest'
        required: true
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Test.Item'
components:
  schemas:
    Test.Item:
      type: object
    Test.BidiRequest:
      type: object
`

func TestRunWrapsUnaryAndStreaming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "openapi.yaml")
	if err := os.WriteFile(path, []byte(sampleOpenAPI), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(path, writeDescriptor(t)); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	root := doc.Content[0]
	paths := mappingValue(root, "paths")

	unary := mappingValue(mappingValue(mappingValue(mappingValue(paths, "/get"), "get"), "responses"), "200")
	unarySchema := mappingValue(mappingValue(mappingValue(unary, "content"), "application/json"), "schema")
	if allOf := mappingValue(unarySchema, "allOf"); allOf == nil || len(allOf.Content) != 2 {
		t.Fatalf("unary schema not wrapped: %+v", unarySchema)
	}
	if mappingValue(mappingValue(paths, "/get"), "get") == nil {
		t.Fatal("missing unary operation")
	}
	emptySchema := mappingValue(mappingValue(mappingValue(mappingValue(mappingValue(mappingValue(paths, "/empty"), "get"), "responses"), "200"), "content"), "application/json")
	if emptySchema == nil {
		t.Fatal("empty content operation not wrapped")
	}

	streamOK := mappingValue(mappingValue(mappingValue(mappingValue(paths, "/stream"), "get"), "responses"), "200")
	streamContent := mappingValue(streamOK, "content")
	if mappingValue(streamContent, "text/event-stream") == nil || mappingValue(streamContent, "application/json") != nil {
		t.Fatalf("stream content = %+v", streamContent)
	}
	if desc := scalarValue(mappingValue(streamOK, "description")); !strings.Contains(desc, "StreamEvent") {
		t.Fatalf("stream description should derive payload type from descriptor: %q", desc)
	}

	bidiPath := mappingValue(paths, "/bidi")
	bidiOp := mappingValue(bidiPath, "get")
	if bidiOp == nil {
		t.Fatalf("bidi operation not normalized to GET: %+v", bidiPath)
	}
	if mappingValue(bidiPath, "post") != nil {
		t.Fatal("bidi path still exposes POST")
	}
	if mappingValue(bidiOp, "requestBody") != nil {
		t.Fatal("bidi GET handshake still declares requestBody")
	}
	frames := mappingValue(bidiOp, "x-websocket")
	if frames == nil {
		t.Fatal("bidi missing x-websocket frame schema")
	}
	reqRef := mappingValue(mappingValue(frames, "request"), "$ref")
	if scalarValue(reqRef) != "#/components/schemas/Test.BidiRequest" {
		t.Fatalf("bidi x-websocket request ref = %q", scalarValue(reqRef))
	}
	respRef := mappingValue(mappingValue(frames, "response"), "$ref")
	if scalarValue(respRef) != "#/components/schemas/Test.Item" {
		t.Fatalf("bidi x-websocket response ref = %q", scalarValue(respRef))
	}
	bidiResp := mappingValue(bidiOp, "responses")
	if mappingValue(bidiResp, "101") == nil || mappingValue(bidiResp, "default") == nil || mappingValue(bidiResp, "200") != nil {
		t.Fatalf("bidi responses = %+v", bidiResp)
	}

	schemas := mappingValue(mappingValue(root, "components"), "schemas")
	if mappingValue(schemas, "response.Envelope") == nil || mappingValue(schemas, "response.Error") == nil {
		t.Fatal("missing response component schemas")
	}
}

func TestRunWithoutDescriptorAndErrors(t *testing.T) {
	dir := t.TempDir()
	// streaming document without descriptor must fail and keep original file intact
	path := filepath.Join(dir, "openapi.yaml")
	if err := os.WriteFile(path, []byte(sampleOpenAPI), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(path, ""); err == nil {
		t.Fatal("run(streaming without descriptor) error = nil")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != sampleOpenAPI {
		t.Fatal("failed run modified original file")
	}
	// unary-only document still works without descriptor
	unaryPath := filepath.Join(dir, "unary.yaml")
	unaryDoc := `openapi: 3.0.3
paths:
  /get:
    get:
      operationId: TestService_GetItem
      responses:
        "200":
          description: OK
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/Test.Item'
components:
  schemas:
    Test.Item:
      type: object
`
	if err := os.WriteFile(unaryPath, []byte(unaryDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(unaryPath, ""); err != nil {
		t.Fatalf("run(unary without descriptor) error = %v", err)
	}
	// explicit streaming markers and descriptions are also rejected without descriptor
	for name, doc := range map[string]string{
		"sse": `openapi: 3.0.3
paths:
  /items:
    get:
      operationId: TestService_GetItem
      responses:
        "200":
          description: OK
          content:
            text/event-stream: {}
components:
  schemas: {}
`,
		"websocket": `openapi: 3.0.3
paths:
  /items:
    get:
      operationId: TestService_GetItem
      x-websocket: {}
      responses:
        "200":
          description: OK
components:
  schemas: {}
`,
		"description": `openapi: 3.0.3
paths:
  /items:
    get:
      operationId: TestService_GetItem
      description: 双向流接口
      responses:
        "200":
          description: OK
components:
  schemas: {}
`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, "marker-"+name+".yaml")
			if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := run(p, ""); err == nil {
				t.Fatalf("run(%s without descriptor) error = nil", name)
			}
		})
	}
	if err := writeFileAtomic(filepath.Join(dir, "missing", "x.yaml"), []byte("x")); err == nil {
		t.Fatal("writeFileAtomic(missing dir) error = nil")
	}
	// rename 到目录失败时清理临时文件
	destDir := filepath.Join(dir, "dest-dir")
	if err := os.Mkdir(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(destDir, []byte("x")); err == nil {
		t.Fatal("writeFileAtomic(directory) error = nil")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".openapi-") {
			t.Fatalf("unexpected leftover temp file %q", entry.Name())
		}
	}
	// hasStreamingMarkers 边界
	if hasStreamingMarkers(nil) || hasStreamingMarkers(newMap()) || hasStreamingMarkers(func() *yaml.Node {
		n := newMap()
		addPair(n, "operationId", scalar("x"))
		return n
	}()) {
		t.Fatal("hasStreamingMarkers() = true for non-streaming node")
	}
	badDescRun := filepath.Join(dir, "bad-desc-run.yaml")
	if err := os.WriteFile(badDescRun, []byte(unaryDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(badDescRun, filepath.Join(dir, "bad.desc")); err == nil {
		t.Fatal("run(invalid descriptor) error = nil")
	}

	cases := []struct {
		name    string
		content string
		desc    string
	}{
		{"empty document", "", ""},
		{"invalid yaml", "paths: [", ""},
		{"missing components", "openapi: 3.0.3\n", ""},
		{"missing schemas", "openapi: 3.0.3\ncomponents: {}\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".yaml")
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := run(p, tc.desc); err == nil {
				t.Fatal("run() error = nil")
			}
		})
	}
	if err := run(filepath.Join(dir, "missing.yaml"), ""); err == nil {
		t.Fatal("run(missing input) error = nil")
	}
	if _, err := loadStreaming(filepath.Join(dir, "missing.desc")); err == nil {
		t.Fatal("loadStreaming(missing) error = nil")
	}
	badDesc := filepath.Join(dir, "bad.desc")
	if err := os.WriteFile(badDesc, []byte("not-proto"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadStreaming(badDesc); err == nil {
		t.Fatal("loadStreaming(invalid) error = nil")
	}
	// paths without HTTP methods / non-mapping path item / streaming without responses
	noPaths := filepath.Join(dir, "no-paths.yaml")
	if err := os.WriteFile(noPaths, []byte("openapi: 3.0.3\npaths:\n  /scalar: value\n  /params:\n    parameters: []\ncomponents:\n  schemas: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(noPaths, ""); err != nil {
		t.Fatalf("run(no paths/methods) error = %v", err)
	}
	markSSE(newMap())
	markWebSocket(newMap())
	responsesOnly := newMap()
	addPair(responsesOnly, "responses", newMap())
	markSSE(responsesOnly)
	markWebSocket(responsesOnly)
	wrapOperation(newMap())
	deletePair(nil, "requestBody")
	deletePair(newMap(), "missing")
	requestBodySchema(nil)
	requestBodySchema(newMap())
	bodyNoContent := newMap()
	addPair(bodyNoContent, "requestBody", newMap())
	requestBodySchema(bodyNoContent)
	jsonResponseSchema(nil)
	jsonResponseSchema(newMap())

	// SSE 描述在没有 descriptor 输出类型时回退到已有 schema 引用名；无 schema 使用通用描述
	fallbackOp := newMap()
	fallbackResp := newMap()
	fallbackOK := newMap()
	fallbackApp := newMap()
	fallbackSchema := newMap()
	addPair(fallbackSchema, "$ref", scalar("#/components/schemas/demo.v1.WidgetEvent"))
	addPair(fallbackApp, "schema", fallbackSchema)
	addPair(fallbackOK, "content", func() *yaml.Node {
		content := newMap()
		addPair(content, "application/json", fallbackApp)
		return content
	}())
	addPair(fallbackResp, "200", fallbackOK)
	addPair(fallbackOp, "responses", fallbackResp)
	markSSE(fallbackOp)
	if desc := scalarValue(mappingValue(fallbackOK, "description")); !strings.Contains(desc, "WidgetEvent") {
		t.Fatalf("SSE fallback description = %q", desc)
	}
	genericOp := newMap()
	genericOK := newMap()
	genericResp := newMap()
	addPair(genericResp, "200", genericOK)
	addPair(genericOp, "responses", genericResp)
	markSSE(genericOp)
	if desc := scalarValue(mappingValue(genericOK, "description")); strings.Contains(desc, "事件负载为") {
		t.Fatalf("generic SSE description should not name payload: %q", desc)
	}
	if got := protoMessageName(".pkg.Msg"); got != "Msg" {
		t.Fatalf("protoMessageName(full) = %q", got)
	}
	if got := protoMessageName("Msg"); got != "Msg" {
		t.Fatalf("protoMessageName(short) = %q", got)
	}
	if got := protoMessageName(""); got != "" {
		t.Fatalf("protoMessageName(empty) = %q", got)
	}
	if _, err := loadStreaming(writeDescriptor(t)); err != nil {
		t.Fatalf("loadStreaming() error = %v", err)
	}
}
