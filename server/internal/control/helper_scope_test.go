package control

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitee.com/warden-platform/warden/server/internal/connector"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLoadHelperSigningKeyRejectsMalformedSeeds(t *testing.T) {
	for name, value := range map[string]string{
		"notBase64": "!!!not-base64!!!",
		"tooShort":  base64.RawStdEncoding.EncodeToString([]byte("short")),
		"tooLong":   base64.RawStdEncoding.EncodeToString(make([]byte, 64)),
	} {
		t.Setenv("WARDEN_LINUX_HELPER_SIGNING_KEY", value)
		if _, err := loadHelperSigningKey(); err == nil {
			t.Fatalf("%s seed was accepted", name)
		}
	}
	t.Setenv("WARDEN_LINUX_HELPER_SIGNING_KEY", "")
	key, err := loadHelperSigningKey()
	if err != nil || key != nil {
		t.Fatalf("unset seed must resolve to no key: key=%v err=%v", key, err)
	}
}

// seedLinuxPairing inserts a confirmed Linux pairing and returns its id and
// bootstrap token.
func seedLinuxPairing(t *testing.T, h *Handler, pool *pgxpool.Pool, services, containers []string, machineID string) (string, string) {
	t.Helper()
	ctx := context.Background()
	if services == nil {
		services = []string{}
	}
	if containers == nil {
		containers = []string{}
	}
	bootstrapToken, err := randomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	encryptedKey, err := h.credentialCipher.Encrypt([]byte("task-signing-key-for-linux-pairing"))
	if err != nil {
		t.Fatal(err)
	}
	var connectorID string
	if err := pool.QueryRow(ctx, `INSERT INTO connectors (name, connector_type, environment, version, capabilities, config, status, tenant_id)
		VALUES ('linux-a','linux','prod','0.1.0','[]'::jsonb,'{}'::jsonb,'ACTIVE','platform') RETURNING id`).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	config := map[string]any{"allowedServices": services, "allowedContainers": containers,
		"connectorName": "linux-a", "environment": "prod"}
	var pairingID string
	if err := pool.QueryRow(ctx, `INSERT INTO cluster_pairings
		(code_hash, bootstrap_token_hash, operator_id, cluster_uid, connector_type, connector_id,
		 available_services, available_containers, machine_metadata, task_key_ciphertext, config, status, expires_at)
		VALUES ($1,$2,'host-a','machine-a','linux',$3,$4,$5,$6,$7,$8,'READY',now()+interval '1 day') RETURNING id`,
		hashPairingCode("ABCD-EFGH"), hashBootstrapToken(bootstrapToken), connectorID,
		services, containers, map[string]any{"machineId": machineID, "hostname": "host-a"},
		encryptedKey, config).Scan(&pairingID); err != nil {
		t.Fatal(err)
	}
	return pairingID, bootstrapToken
}

func pollPairing(t *testing.T, mux *http.ServeMux, pairingID, token string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/operator/pairings/"+pairingID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("poll pairing returned %d: %s", resp.Code, resp.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestLinuxPairingPollIssuesSignedScopeBoundToHostAndAllowlist(t *testing.T) {
	pool := newTestDatabasePool(t)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARDEN_LINUX_HELPER_SIGNING_KEY", base64.RawStdEncoding.EncodeToString(private.Seed()))
	handler, mux := newTestDatabaseHandler(t, pool)

	containerID := strings.Repeat("a", 64)
	pairingID, token := seedLinuxPairing(t, handler, pool, []string{"api.service"}, []string{containerID}, "machine-a")
	body := pollPairing(t, mux, pairingID, token)

	raw, ok := body["helperScope"]
	if !ok {
		t.Fatal("Linux pairing poll did not carry a signed helper scope")
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var signed connector.SignedHelperScope
	if err := json.Unmarshal(encoded, &signed); err != nil {
		t.Fatal(err)
	}
	scope, err := connector.VerifyHelperScope(private.Public().(ed25519.PublicKey), signed, "machine-a", time.Now())
	if err != nil {
		t.Fatalf("issued scope does not verify: %v", err)
	}
	if !scope.AllowsService("api.service") || !scope.AllowsContainer(containerID) {
		t.Fatalf("issued scope does not carry the pairing allowlist: %#v", scope)
	}
	if scope.AllowsService("other.service") || scope.AllowsContainer(strings.Repeat("b", 64)) {
		t.Fatalf("issued scope is wider than the pairing allowlist: %#v", scope)
	}
	if _, err := connector.VerifyHelperScope(private.Public().(ed25519.PublicKey), signed, "machine-b", time.Now()); err == nil {
		t.Fatal("issued scope verified for a different host")
	}
}

func TestLinuxPairingPollIssuesNoScopeWhenSigningIsNotConfigured(t *testing.T) {
	pool := newTestDatabasePool(t)
	t.Setenv("WARDEN_LINUX_HELPER_SIGNING_KEY", "")
	handler, mux := newTestDatabaseHandler(t, pool)

	pairingID, token := seedLinuxPairing(t, handler, pool, []string{"api.service"}, nil, "machine-a")
	body := pollPairing(t, mux, pairingID, token)
	if _, ok := body["helperScope"]; ok {
		t.Fatal("a scope was issued without a configured signing key")
	}
}

func TestHelperPublicKeyEndpointReflectsConfiguration(t *testing.T) {
	pool := newTestDatabasePool(t)
	t.Setenv("WARDEN_LINUX_HELPER_SIGNING_KEY", "")
	_, mux := newTestDatabaseHandler(t, pool)
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/downloads/linux-helper-public-key", nil))
	if resp.Code != http.StatusNotFound {
		t.Fatalf("unconfigured public key endpoint returned %d", resp.Code)
	}

	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WARDEN_LINUX_HELPER_SIGNING_KEY", base64.RawStdEncoding.EncodeToString(private.Seed()))
	handler, mux := newTestDatabaseHandler(t, pool)
	resp = httptest.NewRecorder()
	mux.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/downloads/linux-helper-public-key", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("configured public key endpoint returned %d: %s", resp.Code, resp.Body.String())
	}
	served := strings.TrimSpace(resp.Body.String())
	if served != base64.RawStdEncoding.EncodeToString(handler.helperSigningKey.Public().(ed25519.PublicKey)) {
		t.Fatalf("served public key %q does not match the signing key", served)
	}
	loaded, err := connector.LoadHelperPublicKeyFromString(served)
	if err != nil {
		t.Fatalf("served key is not loadable by the helper: %v", err)
	}
	if !loaded.Equal(private.Public().(ed25519.PublicKey)) {
		t.Fatal("served key does not match the private key")
	}
}
