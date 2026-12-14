package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// pairingRequestSource 递增生成互不相同的来源地址：换发端点按来源 IP 限流
// （10 次/5 分钟），测试之间共用同一个 RemoteAddr 会互相挤占配额。
var pairingRequestSource atomic.Int64

func doPairingRequestFrom(t *testing.T, mux *http.ServeMux, method, path, token, body, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+token)
	req.RemoteAddr = remoteAddr
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	return resp
}

func doPairingRequest(t *testing.T, mux *http.ServeMux, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	source := fmt.Sprintf("10.%d.%d.%d:1234",
		pairingRequestSource.Add(1)%250+1, pairingRequestSource.Add(1)%250+1, pairingRequestSource.Add(1)%250+1)
	return doPairingRequestFrom(t, mux, method, path, token, body, source)
}

func exchangeCredential(t *testing.T, mux *http.ServeMux, pairingID, token string) (int, map[string]any) {
	t.Helper()
	resp := doPairingRequest(t, mux, http.MethodPost, "/api/v1/operator/pairings/"+pairingID+"/credentials", token, "")
	var body map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode exchange response: %v (%s)", err, resp.Body.String())
	}
	return resp.Code, body
}

func TestOperatorCredentialExchangeRetiresBootstrapToken(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	code, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("first exchange returned %d", code)
	}
	credentialToken, _ := issued["credentialToken"].(string)
	if !strings.HasPrefix(credentialToken, operatorCredentialTokenPrefix) {
		t.Fatalf("issued token %q does not carry the credential prefix", credentialToken)
	}
	if key, _ := issued["taskSigningKey"].(string); key == "" {
		t.Fatal("exchange did not return the connector task signing key")
	}

	// The database must not keep the plaintext token.
	var stored string
	if err := pool.QueryRow(context.Background(), `SELECT token_hash FROM operator_credentials WHERE pairing_id=$1`, pairingID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == credentialToken || stored != hashOperatorCredentialToken(credentialToken) {
		t.Fatalf("stored token hash %q is not the sha256 digest of the issued token", stored)
	}

	// 幂等重放：窗口内用同一个 bootstrap token 重试，必须拿回同一张凭证，而不是
	// 403——客户端写盘前崩溃时，这是唯一能救回配对的路径。
	code, replayed := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("replay within the window returned %d", code)
	}
	if replayed["replayed"] != true || replayed["credentialToken"] != credentialToken ||
		replayed["credentialId"] != issued["credentialId"] {
		t.Fatalf("replay did not return the same credential: %+v", replayed)
	}

	// 凭证一旦被使用，重放立刻关闭，bootstrap token 永久退役。
	if resp := doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, credentialToken, ""); resp.Code != http.StatusOK {
		t.Fatalf("credential poll returned %d: %s", resp.Code, resp.Body.String())
	}
	if code, _ := exchangeCredential(t, mux, pairingID, bootstrapToken); code != http.StatusForbidden {
		t.Fatalf("bootstrap exchange after the credential was used returned %d, want 403", code)
	}
}

func TestOperatorCredentialRotationRevokesPreviousCredential(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	code, first := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("first exchange returned %d", code)
	}
	firstToken := first["credentialToken"].(string)

	code, second := exchangeCredential(t, mux, pairingID, firstToken)
	if code != http.StatusCreated {
		t.Fatalf("rotation returned %d", code)
	}
	secondToken := second["credentialToken"].(string)
	if secondToken == firstToken {
		t.Fatal("rotation reused the previous token")
	}

	var active, revoked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE status='ACTIVE'),
		count(*) FILTER (WHERE status='REVOKED') FROM operator_credentials WHERE pairing_id=$1`, pairingID).Scan(&active, &revoked); err != nil {
		t.Fatal(err)
	}
	if active != 1 || revoked != 1 {
		t.Fatalf("after rotation active=%d revoked=%d, want 1/1", active, revoked)
	}

	// 轮换后的重放：被吊销的上一张凭证在窗口内能取回新凭证，客户端写盘失败时
	// 不至于把配对作废。
	code, replay := exchangeCredential(t, mux, pairingID, firstToken)
	if code != http.StatusCreated || replay["replayed"] != true || replay["credentialToken"] != secondToken {
		t.Fatalf("rotation replay returned %d %+v", code, replay)
	}
	// 新凭证被使用后重放关闭，被轮换掉的旧凭证彻底失效。
	if resp := doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, secondToken, ""); resp.Code != http.StatusOK {
		t.Fatalf("credential poll returned %d: %s", resp.Code, resp.Body.String())
	}
	if code, _ := exchangeCredential(t, mux, pairingID, firstToken); code != http.StatusUnauthorized {
		t.Fatalf("revoked credential exchange returned %d, want 401", code)
	}
	// The current token still works.
	if code, _ := exchangeCredential(t, mux, pairingID, secondToken); code != http.StatusCreated {
		t.Fatalf("current credential exchange returned %d", code)
	}
}

func TestOperatorCredentialRejectsUnknownAndExpiredTokens(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	if code, _ := exchangeCredential(t, mux, pairingID, "woc_not-a-real-token"); code != http.StatusUnauthorized {
		t.Fatalf("unknown token exchange returned %d, want 401", code)
	}

	code, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("exchange returned %d", code)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE operator_credentials SET expires_at=now()-interval '1 minute' WHERE pairing_id=$1`, pairingID); err != nil {
		t.Fatal(err)
	}
	if code, _ := exchangeCredential(t, mux, pairingID, issued["credentialToken"].(string)); code != http.StatusUnauthorized {
		t.Fatalf("expired credential exchange returned %d, want 401", code)
	}
}

func TestOperatorCredentialExchangeRequiresConfirmedPairing(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")
	if _, err := pool.Exec(context.Background(), `UPDATE cluster_pairings SET status='PENDING' WHERE id=$1`, pairingID); err != nil {
		t.Fatal(err)
	}
	if code, _ := exchangeCredential(t, mux, pairingID, bootstrapToken); code != http.StatusConflict {
		t.Fatalf("pending pairing exchange returned %d, want 409", code)
	}
}

func TestOperatorCredentialListHidesSecretsAndReportsRetirement(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	_, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	credentialToken := issued["credentialToken"].(string)

	resp := doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID+"/credentials", credentialToken, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("list returned %d: %s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, credentialToken) || strings.Contains(body, hashOperatorCredentialToken(credentialToken)) {
		t.Fatalf("list response leaked credential material: %s", body)
	}
	var parsed struct {
		AuthenticatedBy  string           `json:"authenticatedBy"`
		BootstrapRetired bool             `json:"bootstrapRetired"`
		Credentials      []map[string]any `json:"credentials"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.AuthenticatedBy != pairingAuthCredential || !parsed.BootstrapRetired {
		t.Fatalf("unexpected list metadata: %+v", parsed)
	}
	if len(parsed.Credentials) != 1 {
		t.Fatalf("list returned %d credentials, want 1", len(parsed.Credentials))
	}
}

func TestTenantAdminCanRevokeOperatorCredential(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")
	_, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	credentialToken := issued["credentialToken"].(string)
	credentialID := issued["credentialId"].(string)

	var connectorID string
	if err := pool.QueryRow(context.Background(), `SELECT connector_id FROM cluster_pairings WHERE id=$1`, pairingID).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	resp := doAdminRequest(t, mux, http.MethodDelete, "/api/v1/connectors/"+connectorID+"/operator-credentials/"+credentialID, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("revoke returned %d: %s", resp.Code, resp.Body.String())
	}
	if code, _ := exchangeCredential(t, mux, pairingID, credentialToken); code != http.StatusUnauthorized {
		t.Fatalf("revoked credential exchange returned %d, want 401", code)
	}
	// Revocation must not silently fall back to the retired bootstrap token.
	if code, _ := exchangeCredential(t, mux, pairingID, bootstrapToken); code != http.StatusForbidden {
		t.Fatalf("bootstrap exchange after revoke returned %d, want 403", code)
	}

	var auditCount int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE action IN ('operator_credential.issued','operator_credential.revoked')`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount < 2 {
		t.Fatalf("expected issue and revoke audit events, got %d", auditCount)
	}
}

func TestOperatorCredentialExchangeIsRateLimitedPerSource(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	const source = "203.0.113.7:1234"
	for attempt := 1; attempt <= 10; attempt++ {
		resp := doPairingRequestFrom(t, mux, http.MethodPost,
			"/api/v1/operator/pairings/"+pairingID+"/credentials", bootstrapToken, "", source)
		if resp.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d was rate limited too early", attempt)
		}
	}
	resp := doPairingRequestFrom(t, mux, http.MethodPost,
		"/api/v1/operator/pairings/"+pairingID+"/credentials", bootstrapToken, "", source)
	if resp.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt from the same source returned %d, want 429", resp.Code)
	}
	if resp.Header().Get("Retry-After") == "" {
		t.Fatal("rate limited response did not carry Retry-After")
	}
}

// 两个 ACTIVE 凭证共存必须由数据库拒绝，而不是只靠应用层的先吊销后插入顺序。
func TestOperatorCredentialAllowsOnlyOneActivePerPairing(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, _ := newTestDatabaseHandler(t, pool)
	pairingID, _ := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")
	ctx := context.Background()
	insert := func(hash string) error {
		_, err := pool.Exec(ctx, `INSERT INTO operator_credentials (pairing_id, token_hash, token_prefix, status, expires_at)
			VALUES ($1,$2,'woc_test','ACTIVE',now()+interval '1 day')`, pairingID, hash)
		return err
	}
	if err := insert(strings.Repeat("a", 64)); err != nil {
		t.Fatalf("first active credential was rejected: %v", err)
	}
	if err := insert(strings.Repeat("b", 64)); err == nil {
		t.Fatal("a second ACTIVE credential for the same pairing was accepted")
	}
}

func TestOperatorCredentialTTLIsBounded(t *testing.T) {
	t.Setenv("WARDEN_OPERATOR_CREDENTIAL_TTL", "")
	if ttl := operatorCredentialTTL(); ttl != operatorCredentialDefaultTTL {
		t.Fatalf("unset TTL resolved to %s", ttl)
	}
	for _, raw := range []string{"not-a-duration", "1m", "10000h"} {
		t.Setenv("WARDEN_OPERATOR_CREDENTIAL_TTL", raw)
		if ttl := operatorCredentialTTL(); ttl != operatorCredentialDefaultTTL {
			t.Fatalf("invalid TTL %q resolved to %s instead of the default", raw, ttl)
		}
	}
	t.Setenv("WARDEN_OPERATOR_CREDENTIAL_TTL", "48h")
	if ttl := operatorCredentialTTL(); ttl != 48*time.Hour {
		t.Fatalf("valid TTL resolved to %s", ttl)
	}
}

// 轮询端点收敛：换发前 bootstrap token 仍可用（兼容期），换发后只认 Operator
// Credential，且 taskSigningKey 不再随轮询下发。
func TestPairingPollSwitchesToOperatorCredentialAfterExchange(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	// 兼容期：未换发的 pairing 仍然返回 taskSigningKey，存量客户端不受影响。
	resp := doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, bootstrapToken, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("bootstrap poll returned %d: %s", resp.Code, resp.Body.String())
	}
	var legacy map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &legacy); err != nil {
		t.Fatal(err)
	}
	if key, _ := legacy["taskSigningKey"].(string); key == "" {
		t.Fatal("bootstrap poll stopped returning the task signing key before any exchange")
	}
	if legacy["authenticatedBy"] != pairingAuthBootstrap || legacy["bootstrapRetired"] != false {
		t.Fatalf("unexpected compat metadata: %+v", legacy)
	}
	if _, ok := legacy["credentialExpiresAt"]; ok {
		t.Fatal("bootstrap poll reported a credential expiry it does not have")
	}

	code, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("exchange returned %d", code)
	}
	credentialToken := issued["credentialToken"].(string)

	// 换发后 bootstrap token 在轮询链路上永久失效。
	resp = doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, bootstrapToken, "")
	if resp.Code != http.StatusForbidden {
		t.Fatalf("retired bootstrap poll returned %d, want 403: %s", resp.Code, resp.Body.String())
	}

	resp = doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, credentialToken, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("credential poll returned %d: %s", resp.Code, resp.Body.String())
	}
	var current map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &current); err != nil {
		t.Fatal(err)
	}
	if _, ok := current["taskSigningKey"]; ok {
		t.Fatal("credential poll still returns the task signing key")
	}
	if current["authenticatedBy"] != pairingAuthCredential || current["bootstrapRetired"] != true {
		t.Fatalf("unexpected poll metadata: %+v", current)
	}
	if expiry, _ := current["credentialExpiresAt"].(string); expiry == "" {
		t.Fatal("credential poll did not report the credential expiry")
	}
	if _, ok := current["config"]; !ok {
		t.Fatal("credential poll dropped the pairing config")
	}

	// 吊销后轮询必须 401，且不得回退到已退役的 bootstrap token。
	credentialID := issued["credentialId"].(string)
	var connectorID string
	if err := pool.QueryRow(context.Background(), `SELECT connector_id FROM cluster_pairings WHERE id=$1`, pairingID).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if resp := doAdminRequest(t, mux, http.MethodDelete, "/api/v1/connectors/"+connectorID+"/operator-credentials/"+credentialID, ""); resp.Code != http.StatusOK {
		t.Fatalf("revoke returned %d", resp.Code)
	}
	if resp := doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, credentialToken, ""); resp.Code != http.StatusUnauthorized {
		t.Fatalf("revoked credential poll returned %d, want 401", resp.Code)
	}
	if resp := doPairingRequest(t, mux, http.MethodGet, "/api/v1/operator/pairings/"+pairingID, bootstrapToken, ""); resp.Code != http.StatusForbidden {
		t.Fatalf("bootstrap poll after revoke returned %d, want 403", resp.Code)
	}
}

func TestMarkPairingReadyAcceptsOperatorCredential(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")
	readyPath := "/api/v1/operator/pairings/" + pairingID + "/ready"

	if resp := doPairingRequest(t, mux, http.MethodPost, readyPath, bootstrapToken, ""); resp.Code != http.StatusOK {
		t.Fatalf("compat bootstrap ready returned %d: %s", resp.Code, resp.Body.String())
	}
	if resp := doPairingRequest(t, mux, http.MethodPost, readyPath, "woc_unknown", ""); resp.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token ready returned %d, want 401", resp.Code)
	}

	code, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("exchange returned %d", code)
	}
	if resp := doPairingRequest(t, mux, http.MethodPost, readyPath, bootstrapToken, ""); resp.Code != http.StatusForbidden {
		t.Fatalf("retired bootstrap ready returned %d, want 403", resp.Code)
	}
	if resp := doPairingRequest(t, mux, http.MethodPost, readyPath, issued["credentialToken"].(string), ""); resp.Code != http.StatusOK {
		t.Fatalf("credential ready returned %d: %s", resp.Code, resp.Body.String())
	}
}

func TestMarkPairingDeletedAcceptsOperatorCredential(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")
	deletedPath := "/api/v1/operator/pairings/" + pairingID + "/deleted"

	code, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("exchange returned %d", code)
	}
	credentialToken := issued["credentialToken"].(string)

	// 状态不匹配时返回 409，而不是像旧实现那样混用 401。
	if resp := doPairingRequest(t, mux, http.MethodPost, deletedPath, credentialToken, ""); resp.Code != http.StatusConflict {
		t.Fatalf("delete confirm on a READY pairing returned %d, want 409", resp.Code)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE cluster_pairings SET status='DELETE_REQUESTED' WHERE id=$1`, pairingID); err != nil {
		t.Fatal(err)
	}
	if resp := doPairingRequest(t, mux, http.MethodPost, deletedPath, bootstrapToken, ""); resp.Code != http.StatusForbidden {
		t.Fatalf("retired bootstrap delete confirm returned %d, want 403", resp.Code)
	}
	if resp := doPairingRequest(t, mux, http.MethodPost, deletedPath, credentialToken, ""); resp.Code != http.StatusOK {
		t.Fatalf("credential delete confirm returned %d: %s", resp.Code, resp.Body.String())
	}

	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM cluster_pairings WHERE id=$1`, pairingID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "DELETED" {
		t.Fatalf("pairing status is %q, want DELETED", status)
	}
	var connectorStatus string
	if err := pool.QueryRow(context.Background(), `SELECT c.status FROM connectors c JOIN cluster_pairings p ON p.connector_id=c.id WHERE p.id=$1`, pairingID).Scan(&connectorStatus); err != nil {
		t.Fatal(err)
	}
	if connectorStatus != "DISABLED" {
		t.Fatalf("connector status is %q, want DISABLED", connectorStatus)
	}

	// 凭 Operator Credential 确认清理不得改写 bootstrap 摘要。
	var bootstrapHash string
	if err := pool.QueryRow(context.Background(), `SELECT bootstrap_token_hash FROM cluster_pairings WHERE id=$1`, pairingID).Scan(&bootstrapHash); err != nil {
		t.Fatal(err)
	}
	if bootstrapHash != hashBootstrapToken(bootstrapToken) {
		t.Fatal("delete confirm rewrote the bootstrap token hash")
	}
}

// 重放窗口到期后密文必须被清除，bootstrap token 回到 403。
func TestOperatorCredentialReplayStopsAfterWindowExpires(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	code, _ := exchangeCredential(t, mux, pairingID, bootstrapToken)
	if code != http.StatusCreated {
		t.Fatalf("exchange returned %d", code)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE operator_credentials SET replay_until=now()-interval '1 second' WHERE pairing_id=$1`, pairingID); err != nil {
		t.Fatal(err)
	}
	if code, _ := exchangeCredential(t, mux, pairingID, bootstrapToken); code != http.StatusForbidden {
		t.Fatalf("replay after the window expired returned %d, want 403", code)
	}
	var ciphertext []byte
	if err := pool.QueryRow(context.Background(), `SELECT token_ciphertext FROM operator_credentials WHERE pairing_id=$1 AND status='ACTIVE'`, pairingID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if ciphertext != nil {
		t.Fatal("expired replay material was not cleared")
	}
}

// 更早被轮换淘汰的凭证不能借重放拿到当前凭证：只有 rotated_from 指向的那一张可以。
func TestOperatorCredentialReplayRejectsSupersededCredential(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	_, first := exchangeCredential(t, mux, pairingID, bootstrapToken)
	firstToken := first["credentialToken"].(string)
	_, second := exchangeCredential(t, mux, pairingID, firstToken)
	secondToken := second["credentialToken"].(string)
	_, third := exchangeCredential(t, mux, pairingID, secondToken)
	thirdToken := third["credentialToken"].(string)

	if code, _ := exchangeCredential(t, mux, pairingID, firstToken); code != http.StatusUnauthorized {
		t.Fatalf("superseded credential replay returned %d, want 401", code)
	}
	code, replay := exchangeCredential(t, mux, pairingID, secondToken)
	if code != http.StatusCreated || replay["replayed"] != true || replay["credentialToken"] != thirdToken {
		t.Fatalf("immediately previous credential replay returned %d %+v", code, replay)
	}
}

// 重放暂存的是密文，不是明文；且必须能被控制面密钥解回原 token。
func TestOperatorCredentialReplayStoresEncryptedTokenOnly(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	_, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	credentialToken := issued["credentialToken"].(string)

	var ciphertext []byte
	var issuedBy string
	if err := pool.QueryRow(context.Background(), `SELECT token_ciphertext, issued_by FROM operator_credentials
		WHERE pairing_id=$1 AND status='ACTIVE'`, pairingID).Scan(&ciphertext, &issuedBy); err != nil {
		t.Fatal(err)
	}
	if len(ciphertext) == 0 {
		t.Fatal("replay material was not stored")
	}
	if strings.Contains(string(ciphertext), credentialToken) {
		t.Fatal("replay material contains the plaintext token")
	}
	plaintext, err := handler.credentialCipher.Decrypt(ciphertext)
	if err != nil {
		t.Fatalf("replay material does not decrypt: %v", err)
	}
	if string(plaintext) != credentialToken {
		t.Fatal("replay material does not decrypt to the issued token")
	}
	if issuedBy != credentialIssuedByBootstrap {
		t.Fatalf("issued_by = %q, want %q", issuedBy, credentialIssuedByBootstrap)
	}
}

// 管理员吊销必须同时清掉重放材料：吊销是失陷凭证的收敛手段，不能留后门。
func TestOperatorCredentialRevokeClearsReplayMaterial(t *testing.T) {
	pool := newTestDatabasePool(t)
	handler, mux := newTestDatabaseHandler(t, pool)
	pairingID, bootstrapToken := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")

	_, issued := exchangeCredential(t, mux, pairingID, bootstrapToken)
	credentialID := issued["credentialId"].(string)
	var connectorID string
	if err := pool.QueryRow(context.Background(), `SELECT connector_id FROM cluster_pairings WHERE id=$1`, pairingID).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if resp := doAdminRequest(t, mux, http.MethodDelete, "/api/v1/connectors/"+connectorID+"/operator-credentials/"+credentialID, ""); resp.Code != http.StatusOK {
		t.Fatalf("revoke returned %d", resp.Code)
	}
	var ciphertext []byte
	var replayUntil *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT token_ciphertext, replay_until FROM operator_credentials WHERE id=$1`,
		credentialID).Scan(&ciphertext, &replayUntil); err != nil {
		t.Fatal(err)
	}
	if ciphertext != nil || replayUntil != nil {
		t.Fatal("revocation left replay material behind")
	}
	// 吊销后重放与换发都必须失败，且不得回退到已退役的 bootstrap token。
	if code, _ := exchangeCredential(t, mux, pairingID, bootstrapToken); code != http.StatusForbidden {
		t.Fatalf("bootstrap exchange after revoke returned %d, want 403", code)
	}
}

func TestOperatorCredentialReplayWindowIsBounded(t *testing.T) {
	t.Setenv("WARDEN_OPERATOR_CREDENTIAL_REPLAY_WINDOW", "")
	if window := operatorCredentialReplayWindow(); window != operatorCredentialReplayDefault {
		t.Fatalf("unset window resolved to %s", window)
	}
	for _, raw := range []string{"not-a-duration", "10s", "48h"} {
		t.Setenv("WARDEN_OPERATOR_CREDENTIAL_REPLAY_WINDOW", raw)
		if window := operatorCredentialReplayWindow(); window != operatorCredentialReplayDefault {
			t.Fatalf("invalid window %q resolved to %s instead of the default", raw, window)
		}
	}
	t.Setenv("WARDEN_OPERATOR_CREDENTIAL_REPLAY_WINDOW", "90s")
	if window := operatorCredentialReplayWindow(); window != 90*time.Second {
		t.Fatalf("valid window resolved to %s", window)
	}
}
