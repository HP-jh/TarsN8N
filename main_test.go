package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthHandler(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	withClient(client, healthHandler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "ok" {
		t.Fatalf("expected ok, got %v", resp["status"])
	}
}

func TestToolsHandler(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/tools", nil)
	w := httptest.NewRecorder()
	withClient(client, toolsHandler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	tools, ok := resp["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		t.Fatal("expected tools")
	}
}

func TestInvokeHandler_MethodNotAllowed(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/invoke", nil)
	w := httptest.NewRecorder()
	withClient(client, invokeHandler)(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", w.Code)
	}
}

func TestInvokeHandler_UnknownTool(t *testing.T) {
	client := NewClient("", "")
	body, _ := json.Marshal(map[string]interface{}{"tool": "xxx_unknown", "params": map[string]interface{}{}})
	req := httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(body))
	w := httptest.NewRecorder()
	withClient(client, invokeHandler)(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestClientReq_MockServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClient(srv.URL, "test-key")
	res, err := client.req(context.Background(), "GET", "/health", nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res["status"] != "ok" {
		t.Fatalf("expected ok, got %v", res["status"])
	}
}

func TestInvokeHandler_WorkflowDetail(t *testing.T) {
	client := NewClient("", "")
	body, _ := json.Marshal(map[string]interface{}{"tool": "n8n_workflow_detail", "params": map[string]interface{}{"id": "wf-123"}})
	req := httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(body))
	w := httptest.NewRecorder()
	withClient(client, invokeHandler)(w, req)
	if w.Code != http.StatusBadRequest && w.Code != http.StatusBadGateway {
		t.Fatalf("expected 400 or 502, got %d", w.Code)
	}
}

func TestValidateEndpoint(t *testing.T) {
	if err := validateEndpoint("not-a-url"); err == nil {
		t.Fatal("expected error for invalid endpoint")
	}
	if err := validateEndpoint("https://api.example.com"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWorkflowPathSubstitutionAndCanvas(t *testing.T) {
	var gotPath, gotMethod string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/workflows/wf-123/execute", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		json.NewEncoder(w).Encode(map[string]interface{}{"executionId": "exec-1"})
	})
	mux.HandleFunc("/api/v1/workflows", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		if body["name"] != "画布流程" || len(body["nodes"].([]interface{})) != 2 {
			t.Errorf("unexpected workflow body: %+v", body)
		}
		conns := body["connections"].(map[string]interface{})
		if conns["开始"] == nil {
			t.Errorf("connections 未从画布边生成: %+v", conns)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"id": "new-wf", "name": body["name"]})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "k")
	res, err := handleTool(context.Background(), c, "n8n_execute", map[string]interface{}{"id": "wf-123", "data": map[string]interface{}{"x": 1}})
	if err != nil || res["executionId"] != "exec-1" || gotPath != "/api/v1/workflows/wf-123/execute" || gotMethod != "POST" {
		t.Fatalf("execute 路径未替换: path=%s method=%s res=%v err=%v", gotPath, gotMethod, res, err)
	}
	_, err = handleTool(context.Background(), c, "n8n_workflow_create_from_canvas", map[string]interface{}{
		"name": "画布流程",
		"canvas": map[string]interface{}{
			"nodes": []interface{}{
				map[string]interface{}{"id": "n1", "label": "开始", "type": "n8n-nodes-base.manualTrigger"},
				map[string]interface{}{"id": "n2", "label": "结束"},
			},
			"edges": []interface{}{map[string]interface{}{"from": "n1", "to": "n2"}},
		},
	})
	if err != nil || gotMethod != "POST" {
		t.Fatalf("画布创建工作流失败: %v", err)
	}
	// tools/list 必须包含完整 inputSchema，stdio initialize 必须返回标准协议字段
	specs := toolSpecs()
	if len(specs) < 7 || specs[0].InputSchema == nil {
		t.Fatalf("工具清单不完整: %d", len(specs))
	}
}
