// Command openapienvelope 在 protoc-gen-openapi 生成 openapi.yaml 后，
// 为一元 HTTP RPC 的响应包裹统一响应 schema，并补充默认错误响应 schema。
// 流式 RPC 根据 FileDescriptorSet 自动识别，不套用统一 JSON 响应。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"gopkg.in/yaml.v3"
)

type streamKind int

const (
	_ streamKind = iota
	streamSSE
	streamWebSocket
)

// streamSpec 描述流式 RPC 的传输形态与响应消息类型。
type streamSpec struct {
	kind       streamKind
	outputType string
}

func main() {
	input := flag.String("input", "openapi.yaml", "OpenAPI 文件路径")
	descriptor := flag.String("descriptor", "", "FileDescriptorSet 路径，用于识别流式 RPC")
	flag.Parse()

	if err := run(*input, *descriptor); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(path, descriptorPath string) error {
	streaming, err := loadStreamSpecs(descriptorPath)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 {
		return fmt.Errorf("openapienvelope: empty document %q", path)
	}
	root := doc.Content[0]
	if descriptorPath == "" {
		if err := rejectStreamingWithoutDescriptor(root); err != nil {
			return err
		}
	}
	wrapPathsWithSpecs(root, streaming)
	if err := ensureComponents(root); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return writeFileAtomic(path, buf.Bytes())
}

// rejectStreamingWithoutDescriptor 在没有 FileDescriptorSet 时保守识别流式 RPC，
// 避免静默把流式接口按一元统一响应包裹生成错误文档。
func rejectStreamingWithoutDescriptor(root *yaml.Node) error {
	paths := mappingValue(root, "paths")
	if paths == nil {
		return nil
	}
	for i := 0; i+1 < len(paths.Content); i += 2 {
		pathName := scalarValue(paths.Content[i])
		pathItem := paths.Content[i+1]
		if pathItem.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(pathItem.Content); j += 2 {
			method := pathItem.Content[j].Value
			if !isHTTPMethod(method) {
				continue
			}
			op := pathItem.Content[j+1]
			opID := scalarValue(mappingValue(op, "operationId"))
			if looksStreamingOperation(pathName, opID, op) {
				return fmt.Errorf("openapienvelope: streaming RPC %q detected but descriptor is required", opID)
			}
		}
	}
	return nil
}

func isHTTPMethod(method string) bool {
	switch method {
	case "get", "post", "put", "patch", "delete":
		return true
	default:
		return false
	}
}

func looksStreamingOperation(pathName, opID string, op *yaml.Node) bool {
	if hasStreamingMarkers(op) {
		return true
	}
	lowerPath := strings.ToLower(pathName)
	lowerID := strings.ToLower(opID)
	for _, token := range []string{"stream", "bidi", "watch", "sync"} {
		if strings.Contains(lowerPath, token) || strings.Contains(lowerID, token) {
			return true
		}
	}
	desc := scalarValue(mappingValue(op, "description"))
	lowerDesc := strings.ToLower(desc)
	return strings.Contains(desc, "流式") || strings.Contains(desc, "双向流") ||
		strings.Contains(lowerDesc, "streaming") || strings.Contains(lowerDesc, "bidirectional")
}

func hasStreamingMarkers(op *yaml.Node) bool {
	if op == nil || op.Kind != yaml.MappingNode {
		return false
	}
	if mappingValue(op, "x-websocket") != nil {
		return true
	}
	responses := mappingValue(op, "responses")
	if responses == nil {
		return false
	}
	for i := 0; i+1 < len(responses.Content); i += 2 {
		resp := responses.Content[i+1]
		content := mappingValue(resp, "content")
		if content == nil {
			continue
		}
		if mappingValue(content, "text/event-stream") != nil {
			return true
		}
	}
	return false
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".openapi-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func loadStreamSpecs(path string) (map[string]streamSpec, error) {
	specs := make(map[string]streamSpec)
	if path == "" {
		return specs, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(data, &set); err != nil {
		return nil, err
	}
	for _, file := range set.File {
		for _, service := range file.Service {
			for _, method := range service.Method {
				if !method.GetClientStreaming() && !method.GetServerStreaming() {
					continue
				}
				opID := service.GetName() + "_" + method.GetName()
				spec := streamSpec{outputType: method.GetOutputType()}
				if method.GetClientStreaming() {
					spec.kind = streamWebSocket
				} else {
					spec.kind = streamSSE
				}
				specs[opID] = spec
			}
		}
	}
	return specs, nil
}

func loadStreaming(path string) (map[string]streamKind, error) {
	specs, err := loadStreamSpecs(path)
	if err != nil {
		return nil, err
	}
	modes := make(map[string]streamKind, len(specs))
	for opID, spec := range specs {
		modes[opID] = spec.kind
	}
	return modes, nil
}

func wrapPaths(root *yaml.Node, streaming map[string]streamKind) {
	specs := make(map[string]streamSpec, len(streaming))
	for opID, kind := range streaming {
		specs[opID] = streamSpec{kind: kind}
	}
	wrapPathsWithSpecs(root, specs)
}

func wrapPathsWithSpecs(root *yaml.Node, streaming map[string]streamSpec) {
	paths := mappingValue(root, "paths")
	if paths == nil {
		return
	}
	for i := 0; i+1 < len(paths.Content); i += 2 {
		pathItem := paths.Content[i+1]
		if pathItem.Kind != yaml.MappingNode {
			continue
		}
		for j := 0; j+1 < len(pathItem.Content); j += 2 {
			methodNode := pathItem.Content[j]
			method := methodNode.Value
			if method != "get" && method != "post" && method != "put" && method != "patch" && method != "delete" {
				continue
			}
			op := pathItem.Content[j+1]
			opID := scalarValue(mappingValue(op, "operationId"))
			spec, ok := streaming[opID]
			if !ok {
				wrapOperation(op)
				continue
			}
			switch spec.kind {
			case streamSSE:
				markSSEWithPayload(op, spec.outputType)
			case streamWebSocket:
				// Kratos HTTP 传输对双向流始终注册 GET WebSocket 路由，与 proto
				// 中用于提取帧 payload schema 的 HTTP rule 方法无关。
				if method != "get" {
					methodNode.Value = "get"
				}
				markWebSocket(op)
			default:
				wrapOperation(op)
			}
		}
	}
}

func wrapOperation(op *yaml.Node) {
	responses := mappingValue(op, "responses")
	if responses == nil {
		return
	}
	ok := mappingValue(responses, "200")
	if ok == nil {
		return
	}
	var existing *yaml.Node
	if content := mappingValue(ok, "content"); content != nil {
		if app := mappingValue(content, "application/json"); app != nil {
			existing = mappingValue(app, "schema")
		}
	}
	app := newMap()
	addPair(app, "schema", wrapSchema(existing))
	content := newMap()
	addPair(content, "application/json", app)
	setPair(ok, "content", content)
	setPair(responses, "default", errorResponse())
}

func markSSE(op *yaml.Node) {
	markSSEWithPayload(op, "")
}

func markSSEWithPayload(op *yaml.Node, outputType string) {
	responses := mappingValue(op, "responses")
	if responses == nil {
		return
	}
	ok := mappingValue(responses, "200")
	if ok == nil {
		return
	}
	var existing *yaml.Node
	if content := mappingValue(ok, "content"); content != nil {
		if app := mappingValue(content, "application/json"); app != nil {
			existing = mappingValue(app, "schema")
		}
	}
	event := newMap()
	if existing != nil {
		addPair(event, "schema", existing)
	}
	content := newMap()
	addPair(content, "text/event-stream", event)
	description := "SSE 事件流；流内错误以 SSE error 事件发送。"
	if payload := sseEventName(existing, outputType); payload != "" {
		description = "SSE 事件流；事件负载为 " + payload + "，流内错误以 SSE error 事件发送。"
	}
	setPair(ok, "description", scalar(description))
	setPair(ok, "content", content)
	setPair(responses, "default", errorResponse())
}

// sseEventName 优先从 descriptor 的响应消息类型推导事件名，缺失时回退到
// OpenAPI 已有响应 schema 的引用名，避免硬编码特定业务消息。
func sseEventName(existing *yaml.Node, outputType string) string {
	if name := protoMessageName(outputType); name != "" {
		return name
	}
	if existing == nil {
		return ""
	}
	ref := scalarValue(mappingValue(existing, "$ref"))
	if ref == "" {
		return ""
	}
	if idx := strings.LastIndex(ref, "/"); idx >= 0 {
		ref = ref[idx+1:]
	}
	if idx := strings.LastIndex(ref, "."); idx >= 0 {
		ref = ref[idx+1:]
	}
	return ref
}

func protoMessageName(fullName string) string {
	if fullName == "" {
		return ""
	}
	if idx := strings.LastIndex(fullName, "."); idx >= 0 {
		return fullName[idx+1:]
	}
	return fullName
}

func markWebSocket(op *yaml.Node) {
	requestSchema := requestBodySchema(op)
	var responseSchema *yaml.Node
	responses := mappingValue(op, "responses")
	if responses != nil {
		if ok := mappingValue(responses, "200"); ok != nil {
			responseSchema = jsonResponseSchema(ok)
		}
	}
	// GET WebSocket 握手不携带请求体；帧负载 schema 通过扩展保留。
	deletePair(op, "requestBody")
	if requestSchema != nil || responseSchema != nil {
		frames := newMap()
		addPair(frames, "description", scalar("WebSocket 握手后的帧负载 schema；握手使用 GET，消息以 application/protojson 文本帧双向交换。"))
		if requestSchema != nil {
			addPair(frames, "request", requestSchema)
		}
		if responseSchema != nil {
			addPair(frames, "response", responseSchema)
		}
		setPair(op, "x-websocket", frames)
	}
	if responses == nil {
		return
	}
	upgrade := newMap()
	addPair(upgrade, "description", scalar("WebSocket 升级响应；握手为 GET，升级后通过 WebSocket 帧交换流式消息，帧负载 schema 见 x-websocket。"))
	responses.Content = nil
	addPair(responses, "101", upgrade)
	setPair(responses, "default", errorResponse())
}

func requestBodySchema(op *yaml.Node) *yaml.Node {
	body := mappingValue(op, "requestBody")
	if body == nil {
		return nil
	}
	content := mappingValue(body, "content")
	if content == nil {
		return nil
	}
	for _, mediaType := range []string{"application/json", "application/protojson"} {
		if media := mappingValue(content, mediaType); media != nil {
			return mappingValue(media, "schema")
		}
	}
	return nil
}

func jsonResponseSchema(resp *yaml.Node) *yaml.Node {
	content := mappingValue(resp, "content")
	if content == nil {
		return nil
	}
	if app := mappingValue(content, "application/json"); app != nil {
		return mappingValue(app, "schema")
	}
	return nil
}

func errorResponse() *yaml.Node {
	content := newMap()
	app := newMap()
	addPair(app, "schema", refSchema("#/components/schemas/response.Error"))
	addPair(content, "application/json", app)
	resp := newMap()
	addPair(resp, "description", scalar("统一错误响应，data 包含 reason/message 及错误 metadata，meta 仅保留请求级元数据。"))
	addPair(resp, "content", content)
	return resp
}

func wrapSchema(existing *yaml.Node) *yaml.Node {
	if existing == nil {
		existing = newMap()
		addPair(existing, "type", scalar("object"))
	}
	dataSchema := newMap()
	addPair(dataSchema, "type", scalar("object"))
	props := newMap()
	addPair(props, "data", existing)
	addPair(dataSchema, "properties", props)

	result := newMap()
	addPair(result, "allOf", &yaml.Node{
		Kind: yaml.SequenceNode,
		Content: []*yaml.Node{
			refSchema("#/components/schemas/response.Envelope"),
			dataSchema,
		},
	})
	return result
}

func ensureComponents(root *yaml.Node) error {
	components := mappingValue(root, "components")
	if components == nil {
		return fmt.Errorf("openapienvelope: missing components")
	}
	schemas := mappingValue(components, "schemas")
	if schemas == nil {
		return fmt.Errorf("openapienvelope: missing components.schemas")
	}
	setPair(schemas, "response.Envelope", envelopeSchema())
	setPair(schemas, "response.Error", errorBodySchema())
	return nil
}

func envelopeSchema() *yaml.Node {
	m := newMap()
	addPair(m, "type", scalar("object"))
	addPair(m, "description", scalar("统一 HTTP 响应封装。成功时 status 为 true；错误时 status 为 false，data 为错误对象。"))
	addPair(m, "required", stringSequence("code", "status", "meta", "data"))
	props := newMap()
	code := newMap()
	addPair(code, "type", scalar("integer"))
	addPair(code, "format", scalar("int32"))
	addPair(code, "description", scalar("状态码，与 HTTP 状态码一致。"))
	addPair(props, "code", code)
	status := newMap()
	addPair(status, "type", scalar("boolean"))
	addPair(status, "description", scalar("请求是否成功。"))
	addPair(props, "status", status)
	meta := newMap()
	addPair(meta, "type", scalar("object"))
	addPair(meta, "additionalProperties", scalar("true"))
	addPair(meta, "description", scalar("请求级元数据；成功/错误时均可包含可用的 request_id、trace_id。"))
	addPair(props, "meta", meta)
	data := newMap()
	addPair(data, "description", scalar("业务数据；错误时为 data 错误对象。"))
	addPair(data, "nullable", scalar("true"))
	addPair(props, "data", data)
	addPair(m, "properties", props)
	return m
}

func errorBodySchema() *yaml.Node {
	m := newMap()
	addPair(m, "type", scalar("object"))
	addPair(m, "description", scalar("统一 HTTP 错误响应。"))
	addPair(m, "required", stringSequence("code", "status", "meta", "data"))
	props := newMap()
	code := newMap()
	addPair(code, "type", scalar("integer"))
	addPair(code, "format", scalar("int32"))
	addPair(props, "code", code)
	status := newMap()
	addPair(status, "type", scalar("boolean"))
	addPair(props, "status", status)
	meta := newMap()
	addPair(meta, "type", scalar("object"))
	addPair(meta, "description", scalar("请求级元数据（request_id、trace_id 等），不包含错误信息。"))
	addPair(meta, "additionalProperties", scalar("true"))
	addPair(props, "meta", meta)
	data := newMap()
	addPair(data, "type", scalar("object"))
	addPair(data, "description", scalar("错误信息；reason 为稳定机器码，message 可本地化。"))
	addPair(data, "required", stringSequence("reason", "message"))
	dataProps := newMap()
	addPair(dataProps, "reason", stringSchema("机器可读的稳定错误原因。"))
	addPair(dataProps, "message", stringSchema("可读错误消息，可由服务端/网关按语言本地化。"))
	metadata := newMap()
	addPair(metadata, "type", scalar("object"))
	addPair(metadata, "additionalProperties", stringSchema(""))
	addPair(metadata, "description", scalar("可选结构化错误元数据（如 field、rule、retry_after）。"))
	addPair(dataProps, "metadata", metadata)
	addPair(data, "properties", dataProps)
	addPair(props, "data", data)
	addPair(m, "properties", props)
	return m
}

func stringSchema(description string) *yaml.Node {
	m := newMap()
	addPair(m, "type", scalar("string"))
	addPair(m, "description", scalar(description))
	return m
}

func stringSequence(values ...string) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode}
	for _, v := range values {
		seq.Content = append(seq.Content, scalar(v))
	}
	return seq
}

func refSchema(ref string) *yaml.Node {
	m := newMap()
	addPair(m, "$ref", &yaml.Node{Kind: yaml.ScalarNode, Value: ref, Style: yaml.SingleQuotedStyle})
	return m
}

func newMap() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode}
}

func addPair(m *yaml.Node, key string, value *yaml.Node) {
	m.Content = append(m.Content, scalar(key), value)
}

func setPair(m *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1] = value
			return
		}
	}
	addPair(m, key, value)
}

func deletePair(m *yaml.Node, key string) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}

func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalarValue(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func scalar(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Value: value}
}
