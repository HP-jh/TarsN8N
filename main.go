package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var Version = "1.2.0"

const RepoName = "TarsN8N"

type Client struct {
	Endpoint string
	APIKey   string
	Client   *http.Client
}

func NewClient(endpoint, apiKey string) *Client {
	if endpoint == "" {
		endpoint = "http://127.0.0.1:5678"
	}
	return &Client{
		Endpoint: strings.TrimRight(endpoint, "/"),
		APIKey:   apiKey,
		Client:   &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) req(ctx context.Context, method, path string, body interface{}) (map[string]interface{}, error) {
	var bodyR io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyR = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Endpoint+path, bodyR)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}
	if resp.StatusCode == http.StatusNoContent {
		return map[string]interface{}{"ok": true}, nil
	}
	var result map[string]interface{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&result); err != nil {
		return map[string]interface{}{"raw": "non-JSON response"}, nil
	}
	return result, nil
}

func validateEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("endpoint 格式错误: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("endpoint 必须使用 http 或 https 协议")
	}
	return nil
}

func loadConfig() map[string]string {
	return map[string]string{
		"endpoint": os.Getenv("TARS_MCP_ENDPOINT"),
		"api_key":  os.Getenv("TARS_MCP_API_KEY"),
	}
}

func main() {
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Printf("%s v%s\n", RepoName, Version)
		return
	}
	cfg := loadConfig()
	if err := validateEndpoint(cfg["endpoint"]); err != nil {
		log.Fatalf("[%s] 配置错误: %v", RepoName, err)
	}
	client := NewClient(cfg["endpoint"], cfg["api_key"])
	log.Printf("[%s] starting v%s endpoint=%s", RepoName, Version, client.Endpoint)
	mode := os.Getenv("TARS_MCP_MODE")
	if mode == "" {
		mode = "stdio"
	}
	if mode == "stdio" {
		runStdioServer(client)
		return
	}
	srv := &http.Server{Addr: ":8080", ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second}
	http.HandleFunc("/health", withLogging(func(w http.ResponseWriter, r *http.Request) { withClient(client, healthHandler)(w, r) }))
	http.HandleFunc("/tools", withLogging(func(w http.ResponseWriter, r *http.Request) { withClient(client, toolsHandler)(w, r) }))
	http.HandleFunc("/invoke", withLogging(func(w http.ResponseWriter, r *http.Request) { withClient(client, invokeHandler)(w, r) }))
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Printf("[%s] shutting down", RepoName)
		_ = srv.Close()
	}()
	log.Printf("[%s] HTTP listening on %s", RepoName, srv.Addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}

func withLogging(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next(w, r)
		log.Printf("[%s] %s %s %s", RepoName, r.Method, r.URL.Path, time.Since(start))
	}
}

func withClient(client *Client, fn func(http.ResponseWriter, *http.Request, *Client)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		fn(w, r, client)
	}
}

func healthHandler(w http.ResponseWriter, r *http.Request, client *Client) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	up := map[string]interface{}{"healthy": false}
	if _, err := client.req(ctx, "GET", "/healthz", nil); err != nil {
		// n8n 部分版本使用 /healthz，无此路由则回退接口探测
		if _, err2 := client.req(ctx, "GET", "/rest/settings", nil); err2 == nil {
			up["healthy"] = true
		}
	} else {
		up["healthy"] = true
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok", "version": Version, "name": RepoName, "upstream": up,
		"time": time.Now().UTC().Format(time.RFC3339),
	})
}

type toolDef struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	InputSchema map[string]interface{} `json:"inputSchema"`
}

func toolSpecs() []toolDef {
	obj := func(props map[string]interface{}, required ...string) map[string]interface{} {
		s := map[string]interface{}{"type": "object", "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	prop := func(t, desc string) map[string]interface{} {
		return map[string]interface{}{"type": t, "description": desc}
	}
	return []toolDef{
		{"n8n_workflows", "列出 n8n 工作流（支持 active/limit 过滤）", obj(map[string]interface{}{
			"active": prop("boolean", "仅返回启/停用状态的工作流"),
			"limit":  prop("number", "返回数量上限"),
		})},
		{"n8n_execute", "按工作流 ID 执行 n8n 工作流", obj(map[string]interface{}{
			"id":   prop("string", "工作流 ID"),
			"data": prop("object", "传入工作流的数据"),
		}, "id")},
		{"n8n_workflow_detail", "获取指定工作流详情", obj(map[string]interface{}{
			"id": prop("string", "工作流 ID"),
		}, "id")},
		{"n8n_workflow_create", "创建工作流（nodes 为 n8n 节点数组，connections 为连接图）", obj(map[string]interface{}{
			"name":        prop("string", "工作流名称"),
			"nodes":       prop("array", "n8n 节点数组"),
			"connections": prop("object", "n8n 连接对象"),
			"settings":    prop("object", "工作流设置（可选）"),
		}, "name", "nodes")},
		{"n8n_workflow_update", "更新指定工作流（仅更新传入字段）", obj(map[string]interface{}{
			"id":          prop("string", "工作流 ID"),
			"name":        prop("string", "新名称"),
			"nodes":       prop("array", "新节点数组"),
			"connections": prop("object", "新连接对象"),
			"settings":    prop("object", "新的工作流设置"),
		}, "id")},
		{"n8n_workflow_set_active", "启用或停用工作流", obj(map[string]interface{}{
			"id":     prop("string", "工作流 ID"),
			"active": prop("boolean", "true=启用，false=停用"),
		}, "id", "active")},
		{"n8n_workflow_create_from_canvas", "从画布节点/边描述创建工作流（画布式工作流与多设备组网入口）", obj(map[string]interface{}{
			"name": prop("string", "工作流名称"),
			"canvas": map[string]interface{}{
				"type":        "object",
				"description": "画布定义：nodes[{id,label,type,params,position{x,y} }] 与 edges[{from,to,output}]",
			},
		}, "name", "canvas")},
	}
}

func toolsHandler(w http.ResponseWriter, r *http.Request, client *Client) {
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"tools": toolSpecs()})
}

func getString(args map[string]interface{}, key string) string {
	switch v := args[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func requireWorkflowID(args map[string]interface{}) (string, error) {
	id := getString(args, "id")
	if id == "" {
		return "", fmt.Errorf("缺少参数：id")
	}
	if strings.ContainsAny(id, "/\\?#%") {
		return "", fmt.Errorf("id 含非法路径字符")
	}
	return id, nil
}

func listWorkflows(ctx context.Context, c *Client, args map[string]interface{}) (map[string]interface{}, error) {
	q := url.Values{}
	if v, ok := args["active"].(bool); ok {
		q.Set("active", strconv.FormatBool(v))
	}
	if lim := getString(args, "limit"); lim != "" {
		q.Set("limit", lim)
	}
	path := "/api/v1/workflows"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return c.req(ctx, http.MethodGet, path, nil)
}

func createWorkflow(ctx context.Context, c *Client, args map[string]interface{}) (map[string]interface{}, error) {
	name := getString(args, "name")
	nodes, ok := args["nodes"].([]interface{})
	if name == "" || !ok {
		return nil, fmt.Errorf("缺少参数：name 或 nodes")
	}
	body := map[string]interface{}{"name": name, "nodes": nodes}
	if conn, ok := args["connections"].(map[string]interface{}); ok {
		body["connections"] = conn
	} else {
		body["connections"] = map[string]interface{}{}
	}
	if settings, ok := args["settings"].(map[string]interface{}); ok {
		body["settings"] = settings
	}
	return c.req(ctx, http.MethodPost, "/api/v1/workflows", body)
}

func createFromCanvas(args map[string]interface{}) (map[string]interface{}, error) {
	name := getString(args, "name")
	canvas, ok := args["canvas"].(map[string]interface{})
	if name == "" || !ok {
		return nil, fmt.Errorf("缺少参数：name 或 canvas")
	}
	if nodes, ok := canvas["nodes"].([]interface{}); ok && len(nodes) > 0 {
		// 允许直接传 n8n 原生 nodes/connections（扁平画布模式）
		if conn, ok := canvas["connections"].(map[string]interface{}); ok {
			return map[string]interface{}{"name": name, "nodes": nodes, "connections": conn}, nil
		}
	}
	nodesRaw, ok := canvas["nodes"].([]interface{})
	if !ok || len(nodesRaw) == 0 {
		return nil, fmt.Errorf("canvas.nodes 不能为空")
	}
	n8nNodes := make([]interface{}, 0, len(nodesRaw))
	idToName := map[string]string{}
	for i, raw := range nodesRaw {
		n, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		id := getString(n, "id")
		if id == "" {
			id = fmt.Sprintf("node-%d", i+1)
		}
		label := getString(n, "label")
		if label == "" {
			label = getString(n, "name")
		}
		if label == "" {
			label = id
		}
		idToName[id] = label
		nodeType := getString(n, "type")
		if nodeType == "" {
			nodeType = "n8n-nodes-base.noOp"
		}
		params, _ := n["parameters"].(map[string]interface{})
		if params == nil {
			params, _ = n["params"].(map[string]interface{})
		}
		if params == nil {
			params = map[string]interface{}{}
		}
		pos := map[string]interface{}{"x": 240 * i, "y": 200}
		if p, ok := n["position"].(map[string]interface{}); ok {
			if x, ok := p["x"].(float64); ok {
				pos["x"] = x
			}
			if y, ok := p["y"].(float64); ok {
				pos["y"] = y
			}
		}
		n8nNodes = append(n8nNodes, map[string]interface{}{
			"parameters": params, "id": id, "name": label, "type": nodeType, "typeVersion": 1, "position": pos,
		})
	}
	connections := map[string]interface{}{}
	if edges, ok := canvas["edges"].([]interface{}); ok {
		for _, eraw := range edges {
			e, ok := eraw.(map[string]interface{})
			if !ok {
				continue
			}
			from := getString(e, "from")
			if from == "" {
				from = getString(e, "source")
			}
			to := getString(e, "to")
			if to == "" {
				to = getString(e, "target")
			}
			fromName, ok1 := idToName[from]
			toName, ok2 := idToName[to]
			if !ok1 || !ok2 {
				continue
			}
			port := 0
			if p := getString(e, "output"); p != "" {
				if n, err := strconv.Atoi(p); err == nil && n >= 0 {
					port = n
				}
			}
			byNode, _ := connections[fromName].(map[string]interface{})
			if byNode == nil {
				byNode = map[string]interface{}{}
			}
			mainList, _ := byNode["main"].([]interface{})
			for len(mainList) <= port {
				mainList = append(mainList, []interface{}{})
			}
			slot, _ := mainList[port].([]interface{})
			slot = append(slot, map[string]interface{}{"node": toName, "type": "main", "index": 0})
			mainList[port] = slot
			byNode["main"] = mainList
			connections[fromName] = byNode
		}
	}
	return map[string]interface{}{"name": name, "nodes": n8nNodes, "connections": connections}, nil
}

func handleTool(ctx context.Context, c *Client, tool string, args map[string]interface{}) (map[string]interface{}, error) {
	if args == nil {
		args = map[string]interface{}{}
	}
	switch tool {
	case "n8n_workflows":
		return listWorkflows(ctx, c, args)
	case "n8n_execute":
		id, err := requireWorkflowID(args)
		if err != nil {
			return nil, err
		}
		body := map[string]interface{}{}
		if data, ok := args["data"]; ok && data != nil {
			body["data"] = data
		}
		return c.req(ctx, http.MethodPost, "/api/v1/workflows/"+url.PathEscape(id)+"/execute", body)
	case "n8n_workflow_detail":
		id, err := requireWorkflowID(args)
		if err != nil {
			return nil, err
		}
		return c.req(ctx, http.MethodGet, "/api/v1/workflows/"+url.PathEscape(id), nil)
	case "n8n_workflow_create":
		return createWorkflow(ctx, c, args)
	case "n8n_workflow_update":
		id, err := requireWorkflowID(args)
		if err != nil {
			return nil, err
		}
		body := map[string]interface{}{}
		for _, k := range []string{"name", "nodes", "connections", "settings"} {
			if v, ok := args[k]; ok {
				body[k] = v
			}
		}
		if len(body) == 0 {
			return nil, fmt.Errorf("至少提供 name/nodes/connections/settings 之一")
		}
		return c.req(ctx, http.MethodPut, "/api/v1/workflows/"+url.PathEscape(id), body)
	case "n8n_workflow_set_active":
		id, err := requireWorkflowID(args)
		if err != nil {
			return nil, err
		}
		active, ok := args["active"].(bool)
		if !ok {
			return nil, fmt.Errorf("缺少布尔参数：active")
		}
		action := "activate"
		if !active {
			action = "deactivate"
		}
		return c.req(ctx, http.MethodPost, "/api/v1/workflows/"+url.PathEscape(id)+"/"+action, map[string]interface{}{})
	case "n8n_workflow_create_from_canvas":
		wf, err := createFromCanvas(args)
		if err != nil {
			return nil, err
		}
		return c.req(ctx, http.MethodPost, "/api/v1/workflows", wf)
	default:
		return nil, fmt.Errorf("不认识工具：%s", tool)
	}
}

func invokeHandler(w http.ResponseWriter, r *http.Request, client *Client) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "只接受 POST 请求"})
		return
	}
	var req struct {
		Tool   string                 `json:"tool"`
		Params map[string]interface{} `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": fmt.Sprintf("解析失败：%v", err)})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	result, err := handleTool(ctx, client, req.Tool, req.Params)
	if err != nil {
		msg := err.Error()
		if strings.HasPrefix(msg, "缺少参数") || strings.HasPrefix(msg, "不认识工具") || strings.HasPrefix(msg, "至少提供") || strings.Contains(msg, "非法路径") {
			w.WriteHeader(http.StatusBadRequest)
		} else {
			w.WriteHeader(http.StatusBadGateway)
			msg = "调用失败：" + msg
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": msg})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"result": result})
}

func runStdioServer(client *Client) {
	log.Printf("[%s] stdio mode", RepoName)
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var msg map[string]interface{}
		if err := dec.Decode(&msg); err != nil {
			return
		}
		id, hasID := msg["id"]
		method, _ := msg["method"].(string)
		if !hasID {
			// notifications/initialized 等通知无需响应
			continue
		}
		switch method {
		case "initialize":
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]interface{}{"tools": map[string]interface{}{"listChanged": false}},
				"serverInfo":      map[string]interface{}{"name": RepoName, "version": Version},
			}})
		case "ping":
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{}})
		case "tools/list":
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{"tools": toolSpecs()}})
		case "tools/call":
			params, _ := msg["params"].(map[string]interface{})
			toolName, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]interface{})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			out, err := handleTool(ctx, client, toolName, args)
			cancel()
			if err != nil {
				_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": err.Error()}},
					"isError": true,
				}})
				continue
			}
			data, _ := json.Marshal(out)
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": map[string]interface{}{
				"content": []map[string]interface{}{{"type": "text", "text": string(data)}},
			}})
		default:
			_ = enc.Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": -32601, "message": "Method not found"}})
		}
	}
}
