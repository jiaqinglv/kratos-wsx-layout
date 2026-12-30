//go:build integration

package integration

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestHTTPFeatureEndpoints(t *testing.T) {
	env := newTestEnv(t)

	// health/readiness/docs/openapi
	for _, tc := range []struct {
		path     string
		contains string
	}{
		{"/healthz", `"status":"ok"`},
		{"/readyz", `"database"`},
		{"/docs", "SwaggerUIBundle"},
		{"/openapi.yaml", "openapi:"},
	} {
		resp, err := env.client.Get(env.httpBaseURL + tc.path)
		if err != nil {
			t.Fatalf("GET %s error = %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, body=%s", tc.path, resp.StatusCode, body)
		}
		if !strings.Contains(string(body), tc.contains) {
			t.Fatalf("GET %s body missing %q: %s", tc.path, tc.contains, body)
		}
	}

	// request id header propagation
	resp, err := env.client.Get(env.httpBaseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz error = %v", err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Request-ID") == "" {
		t.Fatal("response missing X-Request-ID")
	}

	// CORS preflight
	req, _ := http.NewRequest(http.MethodOptions, env.httpBaseURL+"/v1/todos/list", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	resp, err = env.client.Do(req)
	if err != nil {
		t.Fatalf("OPTIONS error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight status = %d", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("allow origin = %q", resp.Header.Get("Access-Control-Allow-Origin"))
	}
}

func TestHTTPResponseEnvelope(t *testing.T) {
	env := newTestEnv(t)
	status, body := env.doJSON(t, http.MethodPost, "/v1/todos/create", map[string]any{"title": "envelope"}, nil)
	if status != http.StatusOK {
		t.Fatalf("create status = %d, body=%s", status, body)
	}
	var envelope responseEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode success envelope: %v", err)
	}
	if envelope.Code != 200 || !envelope.Status || envelope.Meta == nil || len(envelope.Data) == 0 {
		t.Fatalf("success envelope = %+v", envelope)
	}
	if envelope.Meta["request_id"] == "" {
		t.Fatalf("success envelope missing request_id: %+v", envelope.Meta)
	}
	var todo map[string]any
	if err := json.Unmarshal(envelope.Data, &todo); err != nil || todo["id"] == "" {
		t.Fatalf("success data = %s, %v", envelope.Data, err)
	}

	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/not-a-uuid", nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid uuid status = %d, body=%s", status, body)
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	if envelope.Code != http.StatusBadRequest || envelope.Status {
		t.Fatalf("error envelope = %+v", envelope)
	}
	var errData struct {
		Reason   string            `json:"reason"`
		Message  string            `json:"message"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(envelope.Data, &errData); err != nil {
		t.Fatalf("error data = %s: %v", envelope.Data, err)
	}
	if errData.Reason != "VALIDATOR" || errData.Message == "" {
		t.Fatalf("error data = %+v", errData)
	}
	if envelope.Meta["request_id"] == "" {
		t.Fatalf("error envelope missing request_id: %+v", envelope.Meta)
	}
}

func TestHTTPValidationAndIdempotency(t *testing.T) {
	env := newTestEnv(t)

	// protovalidate max_len rule
	status, body := env.doJSON(t, http.MethodPost, "/v1/todos/create", map[string]any{
		"title": strings.Repeat("a", 201),
	}, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("long title status = %d, body=%s", status, body)
	}

	// invalid uuid on get returns bad request
	status, body = env.doJSON(t, http.MethodGet, "/v1/todos/not-a-uuid", nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid uuid status = %d, body=%s", status, body)
	}

	// idempotency key replays the first response
	doCreate := func() map[string]any {
		payload, _ := json.Marshal(map[string]any{"title": "idem"})
		req, _ := http.NewRequest(http.MethodPost, env.httpBaseURL+"/v1/todos/create", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-key-1")
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("create error = %v", err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create status = %d, body=%s", resp.StatusCode, data)
		}
		var envelope responseEnvelope
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatalf("decode create envelope: %v", err)
		}
		if envelope.Code != http.StatusOK || !envelope.Status || envelope.Meta == nil || len(envelope.Data) == 0 {
			t.Fatalf("unexpected success envelope: %+v", envelope)
		}
		var out map[string]any
		if err := json.Unmarshal(envelope.Data, &out); err != nil {
			t.Fatalf("decode create data: %v", err)
		}
		return out
	}
	first := doCreate()
	second := doCreate()
	if first["id"] == "" || first["id"] != second["id"] {
		t.Fatalf("idempotency replay ids: first=%v second=%v", first["id"], second["id"])
	}
}
