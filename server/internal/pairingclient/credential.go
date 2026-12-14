// Package pairingclient 封装目标端（K8s Operator / Linux Connector / Host Connector）
// 与控制面配对链路的 Operator Credential 换发与轮换。
//
// bootstrap token 只能换发一次：换发成功后控制面把它永久退役，之后所有轮询端点
// 只认 Operator Credential。因此目标端必须在首次拿到 CONFIRMED/READY 状态时立刻
// 换发并把新凭证落盘——落盘失败等于凭证丢失，只能重新配对。
package pairingclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// rotateWindowMax 是过期前提前轮换的最大窗口。
	rotateWindowMax = 24 * time.Hour
	// rotateWindowDivisor 把窗口限制在凭证寿命的 1/5，避免短 TTL（最小 1 小时）
	// 部署下一上线就进入「每次轮询都换发」的循环。
	rotateWindowDivisor = 5
	// rotateWindowMin 保证窗口不会小到失去提前轮换的意义。
	rotateWindowMin = time.Minute
)

// Credential 是目标端当前持有的配对凭证。Token 为空表示还停在兼容期的
// bootstrap token（此时 IssuedAt / ExpiresAt 都没有意义）。
type Credential struct {
	Token     string    `json:"credentialToken"`
	IssuedAt  time.Time `json:"credentialIssuedAt"`
	ExpiresAt time.Time `json:"credentialExpiresAt"`
}

// ExchangeResult 是 POST /operator/pairings/{id}/credentials 的成功响应。
// CredentialToken 与 TaskSigningKey 只在这一次响应里出现。
type ExchangeResult struct {
	CredentialID    string    `json:"credentialId"`
	CredentialToken string    `json:"credentialToken"`
	TokenPrefix     string    `json:"tokenPrefix"`
	TaskSigningKey  string    `json:"taskSigningKey"`
	IssuedAt        time.Time `json:"issuedAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

// Credential 把换发结果收敛成需要持久化的部分。
func (r *ExchangeResult) Credential() Credential {
	return Credential{Token: r.CredentialToken, IssuedAt: r.IssuedAt, ExpiresAt: r.ExpiresAt}
}

// StatusError 携带控制面返回的状态码与业务错误码，让调用方区分
// 「控制面不支持换发」「bootstrap 已退役」「凭证无效」和「被限流」。
type StatusError struct {
	Status  int
	Code    string
	Message string
}

func (e *StatusError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("control plane returned %d", e.Status)
	}
	return fmt.Sprintf("control plane returned %d %s: %s", e.Status, e.Code, e.Message)
}

// Unsupported 表示控制面还没有换发端点（滚动升级期间新客户端连旧控制面）。
// 调用方应继续用 bootstrap token 轮询，而不是把它当成致命错误。
func (e *StatusError) Unsupported() bool {
	return e.Status == http.StatusNotFound || e.Status == http.StatusMethodNotAllowed
}

// Retired 表示 bootstrap token 已退役：换发已经发生过，当前凭证不可用。
func (e *StatusError) Retired() bool {
	return e.Status == http.StatusForbidden && e.Code == "BOOTSTRAP_TOKEN_RETIRED"
}

// Unauthorized 表示凭证未知、已过期或已被管理员吊销。
func (e *StatusError) Unauthorized() bool { return e.Status == http.StatusUnauthorized }

// RateLimited 表示换发过于频繁。
func (e *StatusError) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

// NeedsRotation 判断是否该换发新凭证。
//
// Token 为空 → 需要首次换发；ExpiresAt 为零 → 仍在兼容期用 bootstrap token，
// 不主动换发（由调用方在合适的时机发起首次换发）；剩余寿命进入窗口 → 提前轮换。
func NeedsRotation(c Credential, now time.Time) bool {
	if c.Token == "" {
		return true
	}
	if c.ExpiresAt.IsZero() {
		return false
	}
	remaining := c.ExpiresAt.Sub(now)
	if remaining <= 0 {
		return true
	}
	window := rotateWindowMax
	if !c.IssuedAt.IsZero() {
		if fraction := c.ExpiresAt.Sub(c.IssuedAt) / rotateWindowDivisor; fraction < window {
			window = fraction
		}
	}
	if window < rotateWindowMin {
		window = rotateWindowMin
	}
	return remaining <= window
}

// Exchange 用当前 token（首次为 bootstrap token，之后为 ACTIVE 的 Operator
// Credential）换发一个新凭证。client 为空时使用 15 秒超时的默认客户端。
func Exchange(ctx context.Context, client *http.Client, controlURL, pairingID, token string) (*ExchangeResult, error) {
	if strings.TrimSpace(pairingID) == "" || strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("pairing id and token are required")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	url := strings.TrimRight(controlURL, "/") + "/api/v1/operator/pairings/" + pairingID + "/credentials"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(nil))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseStatusError(resp)
	}
	var result ExchangeResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode credential exchange response: %w", err)
	}
	if result.CredentialToken == "" {
		return nil, fmt.Errorf("credential exchange response carried no token")
	}
	return &result, nil
}

func parseStatusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return NewStatusError(resp.StatusCode, body)
}

// NewStatusError 从控制面的错误响应体构造 StatusError，供各客户端自己的
// request 助手复用，保证 401/403/404/429 的分类判断只有一份实现。
func NewStatusError(status int, body []byte) *StatusError {
	statusErr := &StatusError{Status: status}
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &payload) == nil {
		statusErr.Code = payload.Error
		statusErr.Message = payload.Message
	}
	if statusErr.Message == "" {
		statusErr.Message = strings.TrimSpace(string(body))
	}
	return statusErr
}

// Tokens 是目标端持有的两张凭证：Operator Credential 与 bootstrap token。
//
// 换发后控制面把 bootstrap token 永久退役，但客户端仍然保留它，只用于一种情况：
// 控制面被回滚到「不认识 Operator Credential」的版本。那种版本只认 bootstrap
// token，客户端手里又只剩一张它不认识的凭证，轮询会直接 401。
//
// 回退不会掩盖管理员吊销：当前控制面认识 Operator Credential，bootstrap 会返回
// 403 BOOTSTRAP_TOKEN_RETIRED，回退必然失败；只有回滚后的旧控制面才会放行。
type Tokens struct {
	Credential string
	Bootstrap  string
}

// Primary 是优先使用的凭证。
func (t Tokens) Primary() string {
	if t.Credential != "" {
		return t.Credential
	}
	return t.Bootstrap
}

// Attempt 用主凭证发起请求；主凭证被拒绝（401/403）时用 bootstrap 再试一次。
//
// 返回是否用了回退凭证。回退也失败时返回主凭证的错误，避免把「凭证被吊销」误报
// 成「bootstrap 失效」。只对鉴权类失败重试：网络错误和 5xx 重试另一张凭证没有意义。
func (t Tokens) Attempt(attempt func(token string) error) (bool, error) {
	primary := t.Primary()
	err := attempt(primary)
	if err == nil || t.Bootstrap == "" || primary == t.Bootstrap {
		return false, err
	}
	statusErr, ok := AsStatusError(err)
	if !ok || (!statusErr.Unauthorized() && !statusErr.Retired()) {
		return false, err
	}
	if fallbackErr := attempt(t.Bootstrap); fallbackErr != nil {
		return false, err
	}
	return true, nil
}

// AsStatusError 把 error 还原成 *StatusError，便于调用方分类处理。
func AsStatusError(err error) (*StatusError, bool) {
	var statusErr *StatusError
	if errors.As(err, &statusErr) {
		return statusErr, true
	}
	return nil, false
}
