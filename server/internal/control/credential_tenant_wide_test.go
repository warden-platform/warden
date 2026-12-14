package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitee.com/warden-platform/warden/server/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 空绑定 Credential 的释放边界：默认拒绝，显式 tenant_wide 标记才放行。
//
// 修复前 bindings 为空即等价于「同租户任意 Connector 可读」，一个 Connector
// 失陷即可遍历整租户未绑定凭据。这里覆盖三条拒绝测试（未标记、标记非布尔、
// 标记不能绕过绑定）以及显式共享的放行与审计。

const tenantWideSecret = "tenant-wide-secret-value"

type resolveFixture struct {
	pool         *pgxpool.Pool
	handler      *Handler
	mux          *http.ServeMux
	connectorID  string
	connectorKey []byte
	nonce        int
}

func newResolveFixture(t *testing.T) *resolveFixture {
	t.Helper()
	pool := newTestDatabasePool(t)
	h, mux := newTestDatabaseHandler(t, pool)
	ctx := context.Background()

	connectorKey := []byte("connector-task-key-0123456789abcdef0123456789")
	encryptedKey, err := h.credentialCipher.Encrypt(connectorKey)
	if err != nil {
		t.Fatal(err)
	}
	var connectorID string
	if err := pool.QueryRow(ctx, `INSERT INTO connectors (name, connector_type, status, environment, version, capabilities, task_key_ciphertext, tenant_id)
		VALUES ('tenant-wide-connector', 'kubernetes', 'ACTIVE', 'testing', '1.0.0', '["deployment.get@v1"]'::jsonb, $1, 'platform') RETURNING id`, encryptedKey).Scan(&connectorID); err != nil {
		t.Fatalf("insert connector: %v", err)
	}
	return &resolveFixture{pool: pool, handler: h, mux: mux, connectorID: connectorID, connectorKey: connectorKey}
}

// insertCredential writes an ACTIVE credential plus its control-plane catalog
// resource so control-plane actions (share / unshare / bind) can target it.
func (f *resolveFixture) insertCredential(t *testing.T, name, scope string) string {
	t.Helper()
	ctx := context.Background()
	encrypted, err := f.handler.credentialCipher.Encrypt([]byte(tenantWideSecret))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO credentials (name, kind, encrypted_value, value_preview, scope, status, version, tenant_id)
		VALUES ($1, 'token', $2, 'te****alue', $3::jsonb, 'ACTIVE', 1, 'platform')`, name, encrypted, scope); err != nil {
		t.Fatalf("insert credential %s: %v", name, err)
	}
	var resourceID string
	if err := f.pool.QueryRow(ctx, `INSERT INTO resources
		(resource_type, external_id, name, namespace, connector_id, management_type, environment, status, metadata, tenant_id)
		VALUES ('credential', $1, $2, '', NULL, 'control_plane', 'testing', 'ACTIVE', '{"managedBy":"control_plane"}'::jsonb, 'platform')
		RETURNING id`, "warden/credential/"+name, name).Scan(&resourceID); err != nil {
		t.Fatalf("insert credential catalog resource: %v", err)
	}
	return resourceID
}

func (f *resolveFixture) setScope(t *testing.T, name, scope string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE credentials SET scope=$2::jsonb WHERE name=$1`, name, scope); err != nil {
		t.Fatalf("set scope: %v", err)
	}
}

func (f *resolveFixture) resolve(t *testing.T, connectorID string, key []byte, integrationID, name string) *httptest.ResponseRecorder {
	t.Helper()
	f.nonce++
	payload, err := json.Marshal(map[string]any{"connectorId": connectorID, "integrationId": integrationID, "name": name})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/connectors/credentials/resolve", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if err := domain.SignConnectorRequest(req, payload, key, time.Now(), fmt.Sprintf("tenant-wide-nonce-%d", f.nonce)); err != nil {
		t.Fatal(err)
	}
	resp := httptest.NewRecorder()
	f.mux.ServeHTTP(resp, req)
	return resp
}

func assertRefused(t *testing.T, resp *httptest.ResponseRecorder, code string) {
	t.Helper()
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), code) {
		t.Fatalf("resolve returned %d (%s), want 403 %s", resp.Code, resp.Body.String(), code)
	}
	if strings.Contains(resp.Body.String(), tenantWideSecret) {
		t.Fatalf("refused resolve leaked plaintext: %s", resp.Body.String())
	}
}

func assertResolved(t *testing.T, resp *httptest.ResponseRecorder) {
	t.Helper()
	if resp.Code != http.StatusOK {
		t.Fatalf("resolve returned %d: %s", resp.Code, resp.Body.String())
	}
	var result struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.Value != tenantWideSecret {
		t.Fatalf("resolved value = %q (err=%v)", result.Value, err)
	}
}

func (f *resolveFixture) assertNotUsed(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	var lastUsed bool
	if err := f.pool.QueryRow(ctx, `SELECT last_used_at IS NOT NULL FROM credentials WHERE name=$1`, name).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if lastUsed {
		t.Fatal("a refused resolution must not stamp last_used_at")
	}
	var used int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action='credential.used' AND target_id=$1`, name).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != 0 {
		t.Fatalf("a refused resolution wrote %d credential.used audit events", used)
	}
}

// 拒绝测试 1：既无用途绑定也无共享标记的空绑定凭据，一律拒绝。
func TestUnboundCredentialResolutionIsRefused(t *testing.T) {
	f := newResolveFixture(t)
	f.insertCredential(t, "unbound-token", `{}`)

	resp := f.resolve(t, f.connectorID, f.connectorKey, "", "unbound-token")
	assertRefused(t, resp, "CREDENTIAL_UNBOUND")
	f.assertNotUsed(t, "unbound-token")

	// 空数组与缺失 bindings 键等价，同样拒绝。
	f.setScope(t, "unbound-token", `{"bindings":[]}`)
	resp = f.resolve(t, f.connectorID, f.connectorKey, "", "unbound-token")
	assertRefused(t, resp, "CREDENTIAL_UNBOUND")

	// 携带 integrationId 也不能让空绑定凭据放行：没有绑定关系可校验。
	var integrationID string
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO integrations (connector_id, protocol, name, endpoint, username, credential_ref, scope, status, tenant_id)
		VALUES ($1, 'jenkins', 'unbound-integration', 'https://jenkins.example.test', 'admin', 'warden:unbound-token', '{}'::jsonb, 'ACTIVE', 'platform') RETURNING id`, f.connectorID).Scan(&integrationID); err != nil {
		t.Fatalf("insert integration: %v", err)
	}
	resp = f.resolve(t, f.connectorID, f.connectorKey, integrationID, "unbound-token")
	assertRefused(t, resp, "CREDENTIAL_UNBOUND")
	f.assertNotUsed(t, "unbound-token")
}

// 拒绝测试 2：只有 JSON 布尔 true 算显式共享，字符串/数字/false/null 一律拒绝。
func TestTenantWideMarkerMustBeBooleanTrue(t *testing.T) {
	f := newResolveFixture(t)
	f.insertCredential(t, "marker-token", `{}`)

	for _, scope := range []string{
		`{"tenant_wide":"true"}`,
		`{"tenant_wide":1}`,
		`{"tenant_wide":false}`,
		`{"tenant_wide":null}`,
		`{"bindings":[],"tenant_wide":"true"}`,
	} {
		f.setScope(t, "marker-token", scope)
		resp := f.resolve(t, f.connectorID, f.connectorKey, "", "marker-token")
		if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "CREDENTIAL_UNBOUND") {
			t.Fatalf("scope %s resolved with %d: %s", scope, resp.Code, resp.Body.String())
		}
		if strings.Contains(resp.Body.String(), tenantWideSecret) {
			t.Fatalf("scope %s leaked plaintext", scope)
		}
	}
	f.assertNotUsed(t, "marker-token")
}

// 拒绝测试 3：tenant_wide 标记不能绕过用途绑定校验。
func TestTenantWideMarkerDoesNotBypassBindings(t *testing.T) {
	f := newResolveFixture(t)
	f.insertCredential(t, "bound-token", `{"bindings":[],"tenant_wide":true}`)
	ctx := context.Background()

	var integrationID string
	if err := f.pool.QueryRow(ctx, `INSERT INTO integrations (connector_id, protocol, name, endpoint, username, credential_ref, scope, status, tenant_id)
		VALUES ($1, 'jenkins', 'bound-integration', 'https://jenkins.example.test', 'admin', 'warden:bound-token', '{}'::jsonb, 'ACTIVE', 'platform') RETURNING id`, f.connectorID).Scan(&integrationID); err != nil {
		t.Fatalf("insert integration: %v", err)
	}
	f.setScope(t, "bound-token", `{"tenant_wide":true,"bindings":[{"target_type":"integration","target_name":"bound-integration"}]}`)

	// 缺少 integrationId：即使带共享标记也必须拒绝。
	resp := f.resolve(t, f.connectorID, f.connectorKey, "", "bound-token")
	assertRefused(t, resp, "CREDENTIAL_BINDING_REQUIRED")

	// 未绑定的集成：拒绝。
	resp = f.resolve(t, f.connectorID, f.connectorKey, "00000000-0000-0000-0000-0000000000ff", "bound-token")
	assertRefused(t, resp, "CREDENTIAL_NOT_BOUND")
	f.assertNotUsed(t, "bound-token")

	// 绑定命中的集成：放行，审计里必须是 bound 而不是 tenant_wide。
	resp = f.resolve(t, f.connectorID, f.connectorKey, integrationID, "bound-token")
	assertResolved(t, resp)
	var mode string
	if err := f.pool.QueryRow(ctx, `SELECT metadata->>'binding_mode' FROM audit_events WHERE action='credential.used' AND target_id='bound-token' ORDER BY created_at DESC LIMIT 1`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != domain.CredentialBindingModeBound {
		t.Fatalf("binding_mode = %q, want %q", mode, domain.CredentialBindingModeBound)
	}
}

// 显式共享：tenant_wide=true 放行，审计单独标记 binding_mode=tenant_wide。
func TestTenantWideCredentialResolvesAndIsAuditedSeparately(t *testing.T) {
	f := newResolveFixture(t)
	f.insertCredential(t, "shared-token", `{"bindings":[],"tenant_wide":true}`)
	ctx := context.Background()

	resp := f.resolve(t, f.connectorID, f.connectorKey, "", "shared-token")
	assertResolved(t, resp)

	var lastUsed bool
	if err := f.pool.QueryRow(ctx, `SELECT last_used_at IS NOT NULL FROM credentials WHERE name='shared-token'`).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if !lastUsed {
		t.Fatal("tenant-wide resolution did not stamp last_used_at")
	}
	var mode, connectorID string
	if err := f.pool.QueryRow(ctx, `SELECT metadata->>'binding_mode', metadata->>'connector_id' FROM audit_events
		WHERE action='credential.used' AND target_id='shared-token' ORDER BY created_at DESC LIMIT 1`).Scan(&mode, &connectorID); err != nil {
		t.Fatal(err)
	}
	if mode != domain.CredentialBindingModeTenantWide {
		t.Fatalf("binding_mode = %q, want %q", mode, domain.CredentialBindingModeTenantWide)
	}
	if connectorID != f.connectorID {
		t.Fatalf("audit connector_id = %q, want %q", connectorID, f.connectorID)
	}

	// 撤销标记后立即回到拒绝，证明标记是唯一放行条件。
	f.setScope(t, "shared-token", `{"bindings":[]}`)
	resp = f.resolve(t, f.connectorID, f.connectorKey, "", "shared-token")
	assertRefused(t, resp, "CREDENTIAL_UNBOUND")
}

// 共享开关必须走审批，且与用途绑定互斥。
func TestCredentialShareActionRequiresApproval(t *testing.T) {
	f := newResolveFixture(t)
	resourceID := f.insertCredential(t, "share-token", `{"bindings":[]}`)
	ctx := context.Background()

	scopeOf := func() string {
		t.Helper()
		var scope string
		if err := f.pool.QueryRow(ctx, `SELECT scope::text FROM credentials WHERE name='share-token'`).Scan(&scope); err != nil {
			t.Fatal(err)
		}
		return scope
	}

	// 1) confirmName 不匹配：执行必须失败，scope 不变。
	resp := createExecutionForResource(t, f.mux, resourceID, "credential.share", map[string]any{"confirmName": "wrong-name"})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("share with wrong confirmName returned %d: %s", resp.Code, resp.Body.String())
	}
	wrong := parseExecutionResponse(t, resp)
	approvePendingExecution(t, f.mux, f.pool, wrong.ID)
	if status := executionStatus(t, f.pool, wrong.ID); status != string(domain.ExecFailed) {
		t.Fatalf("share with wrong confirmName status = %q, want FAILED", status)
	}
	if strings.Contains(scopeOf(), "tenant_wide") {
		t.Fatalf("failed share wrote tenant_wide: %s", scopeOf())
	}

	// 2) 正常 share：审批前不生效，审批后写入标记并单独审计。
	resp = createExecutionForResource(t, f.mux, resourceID, "credential.share", map[string]any{"confirmName": "share-token"})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("share returned %d: %s", resp.Code, resp.Body.String())
	}
	share := parseExecutionResponse(t, resp)
	if share.Status != string(domain.ExecWaitingApproval) {
		t.Fatalf("share execution status = %q, want WAITING_APPROVAL", share.Status)
	}
	if strings.Contains(scopeOf(), "tenant_wide") {
		t.Fatalf("share took effect before approval: %s", scopeOf())
	}
	approvePendingExecution(t, f.mux, f.pool, share.ID)
	if status := executionStatus(t, f.pool, share.ID); status != string(domain.ExecSucceeded) {
		t.Fatalf("approved share status = %q, want SUCCEEDED", status)
	}
	if !strings.Contains(scopeOf(), `"tenant_wide": true`) && !strings.Contains(scopeOf(), `"tenant_wide":true`) {
		t.Fatalf("approved share scope = %s", scopeOf())
	}
	var sharedAudit int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action='credential.shared' AND target_id='share-token'`).Scan(&sharedAudit); err != nil {
		t.Fatal(err)
	}
	if sharedAudit != 1 {
		t.Fatalf("credential.shared audit events = %d, want 1", sharedAudit)
	}
	// 目录资源的 metadata 必须显式标出释放范围。
	var catalogMode string
	if err := f.pool.QueryRow(ctx, `SELECT metadata->>'bindingMode' FROM resources WHERE external_id='warden/credential/share-token'`).Scan(&catalogMode); err != nil {
		t.Fatal(err)
	}
	if catalogMode != domain.CredentialBindingModeTenantWide {
		t.Fatalf("catalog bindingMode = %q, want %q", catalogMode, domain.CredentialBindingModeTenantWide)
	}
	assertResolved(t, f.resolve(t, f.connectorID, f.connectorKey, "", "share-token"))

	// 3) unshare：审批后标记消失，解析回到拒绝。
	resp = createExecutionForResource(t, f.mux, resourceID, "credential.unshare", map[string]any{"confirmName": "share-token"})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("unshare returned %d: %s", resp.Code, resp.Body.String())
	}
	unshare := parseExecutionResponse(t, resp)
	approvePendingExecution(t, f.mux, f.pool, unshare.ID)
	if status := executionStatus(t, f.pool, unshare.ID); status != string(domain.ExecSucceeded) {
		t.Fatalf("approved unshare status = %q, want SUCCEEDED", status)
	}
	if strings.Contains(scopeOf(), "tenant_wide") {
		t.Fatalf("unshare left tenant_wide in scope: %s", scopeOf())
	}
	assertRefused(t, f.resolve(t, f.connectorID, f.connectorKey, "", "share-token"), "CREDENTIAL_UNBOUND")

	// 4) 仍有用途绑定时禁止开启共享。
	f.setScope(t, "share-token", `{"bindings":[{"target_type":"integration","target_name":"bound-integration"}]}`)
	resp = createExecutionForResource(t, f.mux, resourceID, "credential.share", map[string]any{"confirmName": "share-token"})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("share with bindings returned %d: %s", resp.Code, resp.Body.String())
	}
	blocked := parseExecutionResponse(t, resp)
	approvePendingExecution(t, f.mux, f.pool, blocked.ID)
	if status := executionStatus(t, f.pool, blocked.ID); status != string(domain.ExecFailed) {
		t.Fatalf("share with bindings status = %q, want FAILED", status)
	}
	if strings.Contains(scopeOf(), "tenant_wide") {
		t.Fatalf("share with bindings wrote tenant_wide: %s", scopeOf())
	}
}

// 重新绑定会清除遗留的共享标记，避免解除全部绑定后静默退回全租户可读。
func TestCredentialBindClearsTenantWideMarker(t *testing.T) {
	f := newResolveFixture(t)
	resourceID := f.insertCredential(t, "rebind-token", `{"bindings":[],"tenant_wide":true}`)
	ctx := context.Background()

	assertResolved(t, f.resolve(t, f.connectorID, f.connectorKey, "", "rebind-token"))

	resp := createExecutionForResource(t, f.mux, resourceID, "credential.bind", map[string]any{
		"targetType": "integration", "targetName": "rebind-integration",
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("bind returned %d: %s", resp.Code, resp.Body.String())
	}
	bind := parseExecutionResponse(t, resp)
	approvePendingExecution(t, f.mux, f.pool, bind.ID)
	if status := executionStatus(t, f.pool, bind.ID); status != string(domain.ExecSucceeded) {
		t.Fatalf("approved bind status = %q, want SUCCEEDED", status)
	}
	var scope string
	if err := f.pool.QueryRow(ctx, `SELECT scope::text FROM credentials WHERE name='rebind-token'`).Scan(&scope); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scope, "tenant_wide") {
		t.Fatalf("bind left tenant_wide in scope: %s", scope)
	}
	// 现在是 bound：缺少 integrationId 必须拒绝。
	assertRefused(t, f.resolve(t, f.connectorID, f.connectorKey, "", "rebind-token"), "CREDENTIAL_BINDING_REQUIRED")

	// 解除绑定后回落为 unbound，而不是回到共享。
	resp = createExecutionForResource(t, f.mux, resourceID, "credential.unbind", map[string]any{
		"targetType": "integration", "targetName": "rebind-integration",
	})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("unbind returned %d: %s", resp.Code, resp.Body.String())
	}
	unbind := parseExecutionResponse(t, resp)
	approvePendingExecution(t, f.mux, f.pool, unbind.ID)
	if status := executionStatus(t, f.pool, unbind.ID); status != string(domain.ExecSucceeded) {
		t.Fatalf("approved unbind status = %q, want SUCCEEDED", status)
	}
	assertRefused(t, f.resolve(t, f.connectorID, f.connectorKey, "", "rebind-token"), "CREDENTIAL_UNBOUND")
}

func executionStatus(t *testing.T, pool *pgxpool.Pool, executionID string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM executions WHERE id=$1`, executionID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}
