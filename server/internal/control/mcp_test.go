package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gitee.com/warden-platform/warden/server/internal/domain"
	"gitee.com/warden-platform/warden/server/internal/mcp"
)

func TestNewMCPEndpointConfiguration(t *testing.T) {
	t.Setenv("WARDEN_MCP_ENABLED", "false")
	if endpoint := newMCPEndpoint(); endpoint != nil {
		t.Fatal("disabled MCP endpoint should be nil")
	}

	t.Setenv("WARDEN_MCP_ENABLED", "true")
	t.Setenv("WARDEN_PUBLIC_CONTROL_URL", "https://warden.example.com/")
	t.Setenv("WARDEN_MCP_ALLOW_WRITES", "true")
	endpoint := newMCPEndpoint()
	if endpoint == nil {
		t.Fatal("enabled MCP endpoint is nil")
	}
	if endpoint.apiBaseURL != "https://warden.example.com/api/v1" {
		t.Fatalf("apiBaseURL = %q", endpoint.apiBaseURL)
	}
	if endpoint.webURL != "https://warden.example.com" {
		t.Fatalf("webURL = %q", endpoint.webURL)
	}
	if !endpoint.allowWrites {
		t.Fatal("allowWrites should be true")
	}
}

func TestMCPHTTPInitializeAndToolVisibility(t *testing.T) {
	endpoint, _ := newTestMCPEndpoint(t, false, nil)
	response := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("initialize status = %d: %s", response.Code, response.Body.String())
	}
	payload := decodeMCPHTTPResponse(t, response)
	result := payload["result"].(map[string]any)
	if result["protocolVersion"] != "2025-06-18" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}

	list := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, nil)
	tools := decodeMCPHTTPResponse(t, list)["result"].(map[string]any)["tools"].([]any)
	names := mcpToolNames(tools)
	if len(names) != 4 || names["warden_request_action"] || names["warden_cancel_execution"] {
		t.Fatalf("write-disabled tools = %v", names)
	}

	writeEndpoint, _ := newTestMCPEndpoint(t, true, nil)
	writeList := doMCPRequest(t, writeEndpoint, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, nil)
	writeTools := decodeMCPHTTPResponse(t, writeList)["result"].(map[string]any)["tools"].([]any)
	writeNames := mcpToolNames(writeTools)
	if len(writeNames) != 6 || !writeNames["warden_request_action"] || !writeNames["warden_cancel_execution"] {
		t.Fatalf("write-enabled tools = %v", writeNames)
	}
}

func TestMCPHTTPReadAndWriteTools(t *testing.T) {
	endpoint, fake := newTestMCPEndpoint(t, true, nil)

	list := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"warden_list_resources","arguments":{"query":"alpha","limit":5}}}`, nil)
	if list.Code != http.StatusOK {
		t.Fatalf("list resources status = %d: %s", list.Code, list.Body.String())
	}
	listPayload := decodeMCPHTTPResponse(t, list)
	text := mcpToolText(t, listPayload)
	if strings.Contains(text, "top-secret") || strings.Contains(text, "metadata") {
		t.Fatalf("resource metadata leaked: %s", text)
	}
	if !strings.Contains(text, "alpha-deployment") {
		t.Fatalf("missing resource: %s", text)
	}

	write := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"warden_request_action","arguments":{"resource_id":"res-1","action":"deployment.update_image","action_version":2,"parameters":{"image":"registry.example.com/checkout:1.8.3"},"reason":"release","idempotency_key":"idem-1"}}}`, nil)
	if write.Code != http.StatusOK {
		t.Fatalf("request action status = %d: %s", write.Code, write.Body.String())
	}
	writePayload := decodeMCPHTTPResponse(t, write)
	writeText := mcpToolText(t, writePayload)
	if !strings.Contains(writeText, `"status":"WAITING_APPROVAL"`) {
		t.Fatalf("request action result = %s", writeText)
	}
	if !strings.Contains(writeText, `"approval_url":"https://warden.example.com/approvals"`) {
		t.Fatalf("approval URL missing: %s", writeText)
	}

	lastCreate := fake.lastCreate()
	if lastCreate.idempotencyKey != "idem-1" {
		t.Fatalf("Idempotency-Key = %q", lastCreate.idempotencyKey)
	}
	externalContext, ok := lastCreate.body["externalContext"].(map[string]any)
	if !ok || externalContext["source"] != "mcp" || externalContext["taskId"] == "" || lastCreate.body["traceId"] == "" {
		t.Fatalf("MCP audit context missing: %v", lastCreate.body)
	}
}

func TestMCPHTTPTransportRules(t *testing.T) {
	endpoint, _ := newTestMCPEndpoint(t, true, nil)

	notification := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil)
	if notification.Code != http.StatusAccepted || strings.TrimSpace(notification.Body.String()) != "" {
		t.Fatalf("notification status = %d body=%q", notification.Code, notification.Body.String())
	}

	getRequest := httptest.NewRequest(http.MethodGet, "/api/v1/mcp", nil)
	getResponse := httptest.NewRecorder()
	endpoint.Handle(getResponse, getRequest)
	if getResponse.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", getResponse.Code)
	}

	batch := doMCPRequest(t, endpoint, `[{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}},{"jsonrpc":"2.0","id":2,"method":"tools/list"}]`, nil)
	if batch.Code != http.StatusOK {
		t.Fatalf("batch status = %d: %s", batch.Code, batch.Body.String())
	}
	var batchPayload []map[string]any
	if err := json.Unmarshal(batch.Body.Bytes(), &batchPayload); err != nil || len(batchPayload) != 2 {
		t.Fatalf("batch response = %s (%v)", batch.Body.String(), err)
	}

	badAccept := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, func(r *http.Request) {
		r.Header.Set("Accept", "text/event-stream")
	})
	if badAccept.Code != http.StatusNotAcceptable {
		t.Fatalf("bad Accept status = %d", badAccept.Code)
	}

	badContentType := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, func(r *http.Request) {
		r.Header.Set("Content-Type", "text/plain")
	})
	if badContentType.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad Content-Type status = %d", badContentType.Code)
	}

	badVersion := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, func(r *http.Request) {
		r.Header.Set("MCP-Protocol-Version", "1999-01-01")
	})
	if badVersion.Code != http.StatusBadRequest {
		t.Fatalf("bad protocol version status = %d", badVersion.Code)
	}

	noBearer := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, func(r *http.Request) {
		r.Header.Del("Authorization")
	})
	if noBearer.Code != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d", noBearer.Code)
	}
}

func TestMCPHTTPRateLimit(t *testing.T) {
	endpoint, _ := newTestMCPEndpoint(t, false, newMCPRateLimiter(1, 1))
	first := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first request status = %d", first.Code)
	}
	second := doMCPRequest(t, endpoint, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, nil)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status = %d: %s", second.Code, second.Body.String())
	}
	if second.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

// 一个 POST 里塞 N 个写调用必须消耗 N 个写配额，否则批量请求可以绕过写限流。
func TestMCPBatchWriteCallsConsumeOneTokenEach(t *testing.T) {
	endpoint, _ := newTestMCPEndpoint(t, true, newMCPRateLimiter(60, 2))
	body := `[` +
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"warden_request_action","arguments":{"resource_id":"res-1","action":"deployment.update_image","action_version":2,"parameters":{"image":"registry.example.com/checkout:1.8.3"},"reason":"release","idempotency_key":"idem-b1"}}},` +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"warden_request_action","arguments":{"resource_id":"res-1","action":"deployment.update_image","action_version":2,"parameters":{"image":"registry.example.com/checkout:1.8.4"},"reason":"release","idempotency_key":"idem-b2"}}},` +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"warden_request_action","arguments":{"resource_id":"res-1","action":"deployment.update_image","action_version":2,"parameters":{"image":"registry.example.com/checkout:1.8.5"},"reason":"release","idempotency_key":"idem-b3"}}}` +
		`]`
	response := doMCPRequest(t, endpoint, body, nil)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("3 write calls against write limit 2 status = %d: %s", response.Code, response.Body.String())
	}
	if response.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

// 批量条数必须有上限，避免单个 POST 携带无界数量的工具调用。
func TestMCPBatchSizeIsCapped(t *testing.T) {
	endpoint, _ := newTestMCPEndpoint(t, false, nil)
	items := make([]string, 0, mcpMaxBatchMessages+1)
	for i := 0; i <= mcpMaxBatchMessages; i++ {
		items = append(items, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	}
	response := doMCPRequest(t, endpoint, "["+strings.Join(items, ",")+"]", nil)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("oversized batch status = %d: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "INVALID_REQUEST_BODY") {
		t.Fatalf("oversized batch body = %s", response.Body.String())
	}
}

// 写工具分类必须来自注册表的 readOnlyHint，而不是硬编码工具名。
func TestMCPCountToolCallsUsesReadOnlyHint(t *testing.T) {
	tools := []mcp.Tool{
		{Name: "warden_list_resources", Annotations: map[string]any{"readOnlyHint": true}},
		{Name: "warden_request_action", Annotations: map[string]any{"readOnlyHint": false}},
		{Name: "warden_future_write_tool", Annotations: map[string]any{"readOnlyHint": false}},
	}
	messages := []json.RawMessage{
		json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"warden_list_resources"}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"warden_request_action"}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"warden_future_write_tool"}}`),
		json.RawMessage(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`),
	}
	reads, writes := mcpCountToolCalls(tools, messages)
	if writes != 2 {
		t.Fatalf("writes = %d, want 2（含未硬编码的新写工具）", writes)
	}
	if reads != 2 {
		t.Fatalf("reads = %d, want 2", reads)
	}
}

// 未知工具按写处理，避免新增工具被当作读而绕过写限流。
func TestMCPUnknownToolCountsAsWrite(t *testing.T) {
	tools := []mcp.Tool{{Name: "warden_list_resources", Annotations: map[string]any{"readOnlyHint": true}}}
	if !mcp.IsWriteTool(tools, "warden_not_registered") {
		t.Fatal("unknown tool should be classified as write")
	}
	if mcp.IsWriteTool(tools, "warden_list_resources") {
		t.Fatal("readOnlyHint=true tool should not be classified as write")
	}
	if !mcp.IsWriteTool(nil, "warden_request_action") {
		t.Fatal("empty registry should classify as write")
	}
}

// allowN 必须一次性扣减 n 个配额，且 n<=0 不消耗任何窗口。
func TestMCPRateLimiterAllowN(t *testing.T) {
	limiter := newMCPRateLimiter(10, 3)
	if allowed, _ := limiter.allowN("agent-a", true, 0); !allowed {
		t.Fatal("n=0 should be allowed without charging")
	}
	if allowed, _ := limiter.allowN("agent-a", true, 2); !allowed {
		t.Fatal("2 of 3 write tokens should be allowed")
	}
	if allowed, _ := limiter.allowN("agent-a", true, 2); allowed {
		t.Fatal("4 of 3 write tokens should be rejected")
	}
	if allowed, _ := limiter.allowN("agent-a", false, 5); !allowed {
		t.Fatal("read window must be independent of write window")
	}
}

type mcpCreateCapture struct {
	body           map[string]any
	idempotencyKey string
}

type fakeMCPWarden struct {
	server    *httptest.Server
	createMu  sync.Mutex
	createRec mcpCreateCapture
}

func (f *fakeMCPWarden) lastCreate() mcpCreateCapture {
	f.createMu.Lock()
	defer f.createMu.Unlock()
	return f.createRec
}

func newTestMCPEndpoint(t *testing.T, allowWrites bool, limiter *mcpRateLimiter) (*mcpEndpoint, *fakeMCPWarden) {
	t.Helper()
	fake := newFakeMCPWarden(t)
	return &mcpEndpoint{
		apiBaseURL:     fake.server.URL,
		webURL:         "https://warden.example.com",
		allowWrites:    allowWrites,
		maxWait:        5 * time.Second,
		requestTimeout: 2 * time.Second,
		limiter:        limiter,
	}, fake
}

func newFakeMCPWarden(t *testing.T) *fakeMCPWarden {
	t.Helper()
	fake := &fakeMCPWarden{}
	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer test-key" {
				writeMCPJSON(w, http.StatusUnauthorized, map[string]any{"error": "UNAUTHORIZED", "message": "bad key"})
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("/resources", auth(func(w http.ResponseWriter, r *http.Request) {
		writeMCPJSON(w, http.StatusOK, []map[string]any{{
			"id": "res-1", "name": "alpha-deployment", "resource_type": "kubernetes.deployment",
			"environment": "production", "status": "ACTIVE", "available_action_count": 3,
			"metadata": map[string]any{"secret": "top-secret"},
		}})
	}))
	mux.HandleFunc("/resources/res-1/actions", auth(func(w http.ResponseWriter, r *http.Request) {
		writeMCPJSON(w, http.StatusOK, []map[string]any{{
			"name": "deployment.update_image", "version": 2, "display_name": "Update image",
			"risk_level": "medium", "execution_mode": "async", "timeout_seconds": 120,
			"parameter_schema": map[string]any{"type": "object"}, "available": true,
		}})
	}))
	mux.HandleFunc("/executions", auth(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		fake.createMu.Lock()
		fake.createRec.body = body
		fake.createRec.idempotencyKey = r.Header.Get("Idempotency-Key")
		fake.createMu.Unlock()
		writeMCPJSON(w, http.StatusAccepted, map[string]any{
			"id": "exec-write-1", "status": "WAITING_APPROVAL", "actionName": "deployment.update_image",
			"resourceId": "res-1", "resourceName": "alpha-deployment", "resourceType": "kubernetes.deployment",
			"traceId": body["traceId"], "createdAt": "2026-11-26T00:00:00Z", "updatedAt": "2026-11-26T00:00:00Z",
		})
	}))
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

func doMCPRequest(t *testing.T, endpoint *mcpEndpoint, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if mutate != nil {
		mutate(req)
	}
	identity := &AuthenticatedIdentity{
		Principal: &domain.Principal{ID: "agent-a", Name: "agent-a"},
		Scopes: []string{
			"warden:resources:read", "warden:executions:read:self",
			"warden:executions:create", "warden:executions:cancel:self",
		},
	}
	req = req.WithContext(context.WithValue(req.Context(), identityContextKey{}, identity))
	recorder := httptest.NewRecorder()
	endpoint.Handle(recorder, req)
	return recorder
}

func decodeMCPHTTPResponse(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode MCP response %q: %v", response.Body.String(), err)
	}
	return payload
}

func mcpToolNames(tools []any) map[string]bool {
	names := make(map[string]bool, len(tools))
	for _, item := range tools {
		tool := item.(map[string]any)
		names[tool["name"].(string)] = true
	}
	return names
}

func mcpToolText(t *testing.T, payload map[string]any) string {
	t.Helper()
	result := payload["result"].(map[string]any)
	content := result["content"].([]any)
	if len(content) == 0 {
		t.Fatal("empty MCP tool content")
	}
	return content[0].(map[string]any)["text"].(string)
}

func writeMCPJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
