package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitee.com/warden-platform/warden/server/internal/mcp"
)

const (
	mcpServerVersion = "0.3.0"
	mcpMaxBodyBytes  = 2 << 20
	// mcpMaxBatchMessages caps a JSON-RPC batch. Without a cap a single POST can
	// carry an unbounded number of tool calls, which used to consume one rate
	// limit token in total.
	mcpMaxBatchMessages = 20
)

// mcpEndpoint is the opt-in Remote MCP (Streamable HTTP) endpoint. It is
// stateless: every POST re-authenticates via the existing bearer middleware and
// rebuilds the capability-filtered tool list. It does not provide an SSE stream.
type mcpEndpoint struct {
	apiBaseURL     string
	webURL         string
	allowWrites    bool
	maxWait        time.Duration
	requestTimeout time.Duration
	limiter        *mcpRateLimiter
}

func newMCPEndpoint() *mcpEndpoint {
	if !mcpEnvBool("WARDEN_MCP_ENABLED", false) {
		return nil
	}

	publicURL := strings.TrimRight(strings.TrimSpace(os.Getenv("WARDEN_PUBLIC_CONTROL_URL")), "/")
	// The approval URL handed to agents must not be derived from the request
	// Host / X-Forwarded-Proto: a caller could then steer humans to an
	// attacker-controlled origin. Require an explicit public URL instead of
	// silently falling back, so a misconfigured deployment fails at startup.
	if publicURL == "" {
		log.Fatalf("WARDEN_MCP_ENABLED=true 需要同时设置 WARDEN_PUBLIC_CONTROL_URL（审批链接不能从请求 Host 推导）")
	}
	apiBaseURL := publicURL + "/api/v1"
	webURL := publicURL

	endpoint := &mcpEndpoint{
		apiBaseURL:     apiBaseURL,
		webURL:         webURL,
		allowWrites:    mcpEnvBool("WARDEN_MCP_ALLOW_WRITES", false),
		maxWait:        time.Duration(mcpEnvInt("WARDEN_MCP_MAX_WAIT_SECONDS", 60)) * time.Second,
		requestTimeout: time.Duration(mcpEnvInt("WARDEN_MCP_TIMEOUT_SECONDS", 30)) * time.Second,
		limiter:        newMCPRateLimiter(mcpEnvInt("WARDEN_MCP_RATE_LIMIT_READ", 60), mcpEnvInt("WARDEN_MCP_RATE_LIMIT_WRITE", 10)),
	}
	log.Printf("Remote MCP enabled: writes=%v apiBase=%s rateLimitRead=%s rateLimitWrite=%s",
		endpoint.allowWrites, endpoint.apiBaseURL,
		os.Getenv("WARDEN_MCP_RATE_LIMIT_READ"), os.Getenv("WARDEN_MCP_RATE_LIMIT_WRITE"))
	return endpoint
}

func (e *mcpEndpoint) MethodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", http.MethodPost)
	jsonError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "远程 MCP 仅支持 POST（无 SSE 流）")
}

func (e *mcpEndpoint) Handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		e.MethodNotAllowed(w, r)
		return
	}

	identity := identityFromContext(r.Context())
	if identity == nil || identity.Principal == nil {
		jsonError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未认证")
		return
	}
	token := mcpBearerToken(r)
	if token == "" {
		jsonError(w, http.StatusUnauthorized, "UNAUTHORIZED", "远程 MCP 需要 Authorization: Bearer <agent-api-key>")
		return
	}

	if version := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version")); version != "" && !mcp.IsSupportedProtocolVersion(version) {
		jsonError(w, http.StatusBadRequest, "UNSUPPORTED_PROTOCOL_VERSION", "不支持的 MCP-Protocol-Version")
		return
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	if accept != "" && !strings.Contains(accept, "application/json") && !strings.Contains(accept, "*/*") {
		jsonError(w, http.StatusNotAcceptable, "NOT_ACCEPTABLE", "MCP 需要 Accept: application/json, text/event-stream")
		return
	}
	if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		jsonError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "MCP 请求必须使用 application/json")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBodyBytes))
	if err != nil {
		jsonError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "MCP 请求体过大")
		return
	}
	messages, batch, err := decodeMCPMessages(body)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "INVALID_REQUEST_BODY", err.Error())
		return
	}

	client, err := mcp.NewClient(e.apiBaseURL, token, e.requestTimeout)
	if err != nil {
		log.Printf("remote MCP client configuration failed: %v", err)
		jsonError(w, http.StatusServiceUnavailable, "MCP_UNAVAILABLE", "MCP 适配器配置无效")
		return
	}

	tools := mcp.Tools(client, Capabilities(identity.Scopes), e.maxWait, e.allowWrites, e.webURL)
	instructions := mcp.ReadOnlyInstructions
	if e.allowWrites {
		instructions = mcp.WriteInstructions
	}
	server := mcp.NewServer("warden-control-mcp", mcpServerVersion, instructions, tools, nil, nil, nil)

	// Charge the limiter per tool call, not per HTTP request: a batch carrying N
	// write calls must consume N write tokens.
	reads, writes := mcpCountToolCalls(tools, messages)
	if allowed, retryAfter := e.limiter.allowN(identity.Principal.ID, false, reads); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		jsonError(w, http.StatusTooManyRequests, "RATE_LIMITED", "MCP 请求过于频繁")
		return
	}
	if allowed, retryAfter := e.limiter.allowN(identity.Principal.ID, true, writes); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		jsonError(w, http.StatusTooManyRequests, "RATE_LIMITED", "MCP 写请求过于频繁")
		return
	}

	responses := make([]json.RawMessage, 0, len(messages))
	for _, message := range messages {
		payload, processErr := server.Process(r.Context(), message)
		if processErr != nil {
			log.Printf("remote MCP process failed: %v", processErr)
			jsonError(w, http.StatusInternalServerError, "MCP_INTERNAL_ERROR", "MCP 请求处理失败")
			return
		}
		if len(payload) > 0 {
			responses = append(responses, json.RawMessage(payload))
		}
	}
	if len(responses) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if batch {
		_ = json.NewEncoder(w).Encode(responses)
		return
	}
	_, _ = w.Write(responses[0])
}

func decodeMCPMessages(body []byte) ([]json.RawMessage, bool, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, false, errors.New("MCP 请求体不能为空")
	}
	if body[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, false, errors.New("MCP 批量请求不是合法 JSON 数组")
		}
		if len(batch) == 0 {
			return nil, false, errors.New("MCP 批量请求不能为空")
		}
		if len(batch) > mcpMaxBatchMessages {
			return nil, false, fmt.Errorf("MCP 批量请求最多 %d 条，实际 %d 条", mcpMaxBatchMessages, len(batch))
		}
		return batch, true, nil
	}
	var single json.RawMessage
	if err := json.Unmarshal(body, &single); err != nil {
		return nil, false, errors.New("MCP 请求不是合法 JSON")
	}
	return []json.RawMessage{single}, false, nil
}

// mcpCountToolCalls counts tools/call invocations in a request, split by
// read/write. Write classification comes from the tool registry's readOnlyHint
// annotation, so a newly added write tool is classified correctly without
// touching this file. Non tools/call messages count as one read each so that
// initialize/tools/list traffic is still bounded.
func mcpCountToolCalls(tools []mcp.Tool, messages []json.RawMessage) (reads, writes int) {
	for _, message := range messages {
		var request struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.Unmarshal(message, &request); err != nil {
			reads++
			continue
		}
		if request.Method != "tools/call" {
			reads++
			continue
		}
		if mcp.IsWriteTool(tools, request.Params.Name) {
			writes++
			continue
		}
		reads++
	}
	return reads, writes
}

func mcpBearerToken(r *http.Request) string {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

type mcpRateWindow struct {
	used  int
	reset time.Time
}

type mcpRateLimiter struct {
	mu          sync.Mutex
	readLimit   int
	writeLimit  int
	windows     map[string]*mcpRateWindow
	lastCleanup time.Time
}

func newMCPRateLimiter(readLimit, writeLimit int) *mcpRateLimiter {
	return &mcpRateLimiter{
		readLimit:  readLimit,
		writeLimit: writeLimit,
		windows:    make(map[string]*mcpRateWindow),
	}
}

// allow charges one token for a single request of the given class.
func (l *mcpRateLimiter) allow(principalID string, write bool) (bool, int) {
	return l.allowN(principalID, write, 1)
}

// allowN charges n tokens at once. n <= 0 is a no-op that always allows, so a
// request containing only reads never touches the write window and vice versa.
func (l *mcpRateLimiter) allowN(principalID string, write bool, n int) (bool, int) {
	if l == nil || n <= 0 {
		return true, 0
	}
	limit := l.readLimit
	class := "read"
	if write {
		limit = l.writeLimit
		class = "write"
	}
	if limit <= 0 {
		return true, 0
	}

	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastCleanup) >= time.Minute {
		for key, window := range l.windows {
			if now.After(window.reset) {
				delete(l.windows, key)
			}
		}
		l.lastCleanup = now
	}

	key := principalID + "|" + class
	window := l.windows[key]
	if window == nil || !now.Before(window.reset) {
		window = &mcpRateWindow{reset: now.Add(time.Minute)}
		l.windows[key] = window
	}
	if window.used+n > limit {
		retryAfter := int(time.Until(window.reset).Seconds())
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, retryAfter
	}
	window.used += n
	return true, 0
}

func mcpEnvBool(name string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	switch raw {
	case "":
		return fallback
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func mcpEnvInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}
