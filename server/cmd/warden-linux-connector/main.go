package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitee.com/warden-platform/warden/server/internal/connector"
	"gitee.com/warden-platform/warden/server/internal/domain"
	"gitee.com/warden-platform/warden/server/internal/pairingclient"
)

var version = "0.2.9"

type state struct {
	PairingID      string   `json:"pairingId"`
	BootstrapToken string   `json:"bootstrapToken"`
	ConnectorID    string   `json:"connectorId"`
	Name           string   `json:"name"`
	Environment    string   `json:"environment"`
	SigningKey     string   `json:"signingKey"`
	Services       []string `json:"services"`
	Containers     []string `json:"containers"`
	// Operator Credential：换发成功后 bootstrap token 被控制面永久退役，轮询只认
	// 这张凭证。BootstrapToken 仍然保留在磁盘上，只用于控制面被回滚到不认识
	// Operator Credential 的版本时回退——那种版本只认 bootstrap token。
	CredentialToken     string    `json:"credentialToken,omitempty"`
	CredentialIssuedAt  time.Time `json:"credentialIssuedAt,omitempty"`
	CredentialExpiresAt time.Time `json:"credentialExpiresAt,omitempty"`
	// HelperScope is the control-plane signed manifest the privileged helper
	// verifies. It is persisted so a restart does not briefly fall back to an
	// unsigned scope; the helper rejects it once it expires.
	HelperScope *connector.SignedHelperScope `json:"helperScope,omitempty"`
}

func (s *state) credential() pairingclient.Credential {
	return pairingclient.Credential{Token: s.CredentialToken, IssuedAt: s.CredentialIssuedAt, ExpiresAt: s.CredentialExpiresAt}
}

func (s *state) tokens() pairingclient.Tokens {
	return pairingclient.Tokens{Credential: s.CredentialToken, Bootstrap: s.BootstrapToken}
}

// pollToken 返回换发端点使用的 token：换发后是 Operator Credential，兼容期
// （控制面还没有换发端点）回落到 bootstrap token。
func (s *state) pollToken() string {
	if s.CredentialToken != "" {
		return s.CredentialToken
	}
	return s.BootstrapToken
}

// ensureCredential 首次换发或按需轮换 Operator Credential，并把新凭证落盘。
//
// unsupported 记录控制面是否还没有换发端点：滚动升级期间新客户端连旧控制面会
// 拿到 404/405，此时继续用 bootstrap token 轮询，而不是把它当成致命错误。
func ensureCredential(ctx context.Context, controlURL, statePath string, current *state, unsupported *bool) error {
	if *unsupported || !pairingclient.NeedsRotation(current.credential(), time.Now()) {
		return nil
	}
	result, err := pairingclient.Exchange(ctx, nil, controlURL, current.PairingID, current.pollToken())
	if err != nil {
		if statusErr, ok := pairingclient.AsStatusError(err); ok && statusErr.Unsupported() {
			*unsupported = true
			log.Printf("control plane has no Operator Credential endpoint; continuing with the bootstrap token")
			return nil
		}
		return err
	}
	current.CredentialToken = result.CredentialToken
	current.CredentialIssuedAt = result.IssuedAt
	current.CredentialExpiresAt = result.ExpiresAt
	if result.TaskSigningKey != "" {
		current.SigningKey = result.TaskSigningKey
	}
	if err := saveState(statePath, current); err != nil {
		// 控制面已经退役 bootstrap token，凭证没落盘等于丢失：重启后只能重新配对。
		return fmt.Errorf("persist operator credential: %w", err)
	}
	log.Printf("operator credential %s issued, expires %s", result.TokenPrefix, result.ExpiresAt.Format(time.RFC3339))
	return nil
}

// logAuthFailure 对鉴权类失败做节流：Linux Connector 每秒轮询一次，不节流会把
// journal 刷满。凭证被吊销后只能由管理员重新配对，日志必须说清楚这一点。
func logAuthFailure(last *time.Time, what string, err error) {
	statusErr, ok := pairingclient.AsStatusError(err)
	if !ok || (!statusErr.Unauthorized() && !statusErr.Retired()) {
		return
	}
	if time.Since(*last) < time.Minute {
		return
	}
	*last = time.Now()
	log.Printf("%s: %v; the pairing credential is no longer usable — re-pair this host from the Warden console", what, err)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	controlURL := strings.TrimRight(envOr("WARDEN_CONTROL_URL", "http://127.0.0.1:8080"), "/")
	statePath := envOr("WARDEN_LINUX_STATE_FILE", "/var/lib/warden-linux/state.json")
	current, err := loadState(statePath)
	if os.IsNotExist(err) {
		current, err = pair(ctx, controlURL, statePath)
	}
	if err != nil {
		log.Fatal(err)
	}
	// 升级路径：旧版本留下的 state 只有 bootstrap token，启动时补做一次换发。
	// 必须早于签名密钥解码——换发响应是换发后唯一一次下发 taskSigningKey 的地方。
	unsupported := false
	if err := ensureCredential(ctx, controlURL, statePath, current, &unsupported); err != nil {
		log.Printf("operator credential: %v", err)
	}
	hostname, _ := os.Hostname()
	machineID := readMachineID(hostname)
	key, err := base64.RawStdEncoding.DecodeString(current.SigningKey)
	if err != nil || len(key) < 32 {
		log.Fatal("invalid task signing key in state")
	}
	linuxRunner := connector.NewLinuxRunner(hostname, machineID, current.Services, current.Containers...)
	scopeHolder := &helperScopeHolder{scope: current.HelperScope}
	linuxRunner.SetHelperScopeSource(scopeHolder.get)
	runner := connector.NewMultiRunner(linuxRunner, "linux_host", "systemd_service", "docker_container")
	capabilities := []string{domain.ChangeSafetyCapability, "linux.host.info@v1", "linux.process.list@v1", "linux.disk.usage@v1",
		"systemd.service.status@v1", "systemd.service.logs@v1", "systemd.service.start@v1", "systemd.service.stop@v1", "systemd.service.restart@v1",
		"docker.container.list@v1", "docker.container.inspect@v1", "docker.container.logs@v1", "docker.container.start@v1", "docker.container.stop@v1", "docker.container.restart@v1"}
	capabilities = append(capabilities, connector.JenkinsCapabilities...)
	capabilities = append(capabilities, connector.GrafanaCapabilities...)
	capabilities = append(capabilities, connector.DatabaseCapabilities...)
	capabilities = append(capabilities, connector.HuaweiCloudCapabilities...)
	capabilities = append(capabilities, connector.AliyunSLSCapabilities...)
	capabilities = append(capabilities, "provider.request@v1")
	capabilities = append(capabilities, "provider.write@v1")
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go monitorPairing(runCtx, cancel, controlURL, statePath, current, linuxRunner, scopeHolder, &unsupported)
	runtime := connector.NewTypedRuntime(controlURL, current.Name, current.Environment, version, "linux", key,
		capabilities, runner)
	// Integrations (e.g. Jenkins) are pulled from the control plane and
	// materialized as runners on the shared MultiRunner. Credentials are read
	// from files under the Linux credential directory.
	runtime.SetIntegrationReconciler(connector.NewIntegrationReconciler(runner, readCredentialFile(), runtime.ReportIntegrationHealth))
	if err := runtime.Run(runCtx); err != nil && runCtx.Err() == nil {
		log.Fatal(err)
	}
}

// helperScopeHolder publishes the latest signed manifest to the helper client.
// The helper re-verifies it on every call, so this holder only needs to hand
// over the freshest bytes.
type helperScopeHolder struct {
	mu    sync.RWMutex
	scope *connector.SignedHelperScope
}

func (h *helperScopeHolder) get() *connector.SignedHelperScope {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.scope
}

func (h *helperScopeHolder) set(scope *connector.SignedHelperScope) {
	h.mu.Lock()
	h.scope = scope
	h.mu.Unlock()
}

func monitorPairing(ctx context.Context, cancel context.CancelFunc, controlURL, statePath string, current *state,
	linuxRunner *connector.LinuxRunner, scopeHolder *helperScopeHolder, unsupported *bool) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var lastAuthLog time.Time
	fallbackLogged := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := ensureCredential(ctx, controlURL, statePath, current, unsupported); err != nil {
				logAuthFailure(&lastAuthLog, "rotate operator credential", err)
			}
			var response struct {
				Status      string                       `json:"status"`
				Config      map[string]any               `json:"config"`
				HelperScope *connector.SignedHelperScope `json:"helperScope"`
			}
			usedFallback, err := current.tokens().Attempt(func(token string) error {
				return request(ctx, http.MethodGet, controlURL+"/api/v1/operator/pairings/"+current.PairingID,
					token, nil, &response)
			})
			if err != nil {
				logAuthFailure(&lastAuthLog, "pairing status", err)
				continue
			}
			if usedFallback && !fallbackLogged {
				fallbackLogged = true
				log.Printf("control plane rejected the Operator Credential but accepted the bootstrap token; it looks rolled back")
			}
			if response.Status != "DELETE_REQUESTED" {
				services := stringSlice(response.Config["allowedServices"])
				containers := stringSlice(response.Config["allowedContainers"])
				changed := !sameStrings(current.Services, services) || !sameStrings(current.Containers, containers)
				if response.HelperScope != nil && !sameScope(current.HelperScope, response.HelperScope) {
					current.HelperScope = response.HelperScope
					scopeHolder.set(response.HelperScope)
					changed = true
				}
				if changed {
					current.Services = services
					current.Containers = containers
					linuxRunner.SetScope(services, containers)
					_ = saveState(statePath, current)
				}
				continue
			}
			if err := os.Remove(statePath); err != nil && !os.IsNotExist(err) {
				continue
			}
			if _, err := current.tokens().Attempt(func(token string) error {
				return request(ctx, http.MethodPost, controlURL+"/api/v1/operator/pairings/"+current.PairingID+"/deleted",
					token, nil, nil)
			}); err != nil {
				logAuthFailure(&lastAuthLog, "confirm pairing deletion", err)
				continue
			}
			log.Printf("Warden Linux connector credentials removed; run sudo warden-linux-uninstall")
			cancel()
			return
		}
	}
}

func sameScope(left, right *connector.SignedHelperScope) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Payload == right.Payload && left.Signature == right.Signature
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	seen := make(map[string]int, len(left))
	for _, item := range left {
		seen[item]++
	}
	for _, item := range right {
		seen[item]--
		if seen[item] < 0 {
			return false
		}
	}
	return true
}

func pair(ctx context.Context, controlURL, statePath string) (*state, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	machineID := readMachineID(hostname)
	services := connector.DiscoverSystemdServices(ctx)
	containers := connector.DiscoverDockerContainers(ctx)
	payload := map[string]any{"machineId": machineID, "hostname": hostname, "services": services,
		"containers": containers, "metadata": connector.LinuxMachineMetadata(hostname, machineID)}
	var created struct {
		PairingID      string `json:"pairingId"`
		Code           string `json:"code"`
		BootstrapToken string `json:"bootstrapToken"`
	}
	if err := request(ctx, http.MethodPost, controlURL+"/api/v1/linux/pairings", "", payload, &created); err != nil {
		return nil, err
	}
	log.Printf("Warden Linux pairing code: %s", created.Code)
	log.Printf("Open Warden and choose Linux host onboarding; this code expires in 10 minutes")
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			var status struct {
				Status         string                       `json:"status"`
				ConnectorID    string                       `json:"connectorId"`
				TaskSigningKey string                       `json:"taskSigningKey"`
				Config         map[string]any               `json:"config"`
				HelperScope    *connector.SignedHelperScope `json:"helperScope"`
			}
			if err := request(ctx, http.MethodGet, controlURL+"/api/v1/operator/pairings/"+created.PairingID, created.BootstrapToken, nil, &status); err != nil {
				continue
			}
			if status.Status == "EXPIRED" || status.Status == "DELETED" {
				return nil, fmt.Errorf("pairing ended with status %s", status.Status)
			}
			if status.Status != "CONFIRMED" && status.Status != "READY" {
				continue
			}
			name, _ := status.Config["connectorName"].(string)
			environment, _ := status.Config["environment"].(string)
			selected := stringSlice(status.Config["allowedServices"])
			selectedContainers := stringSlice(status.Config["allowedContainers"])
			current := &state{PairingID: created.PairingID, BootstrapToken: created.BootstrapToken,
				ConnectorID: status.ConnectorID, Name: name, Environment: environment,
				SigningKey: status.TaskSigningKey, Services: selected, Containers: selectedContainers,
				HelperScope: status.HelperScope}
			if err := saveState(statePath, current); err != nil {
				return nil, err
			}
			// 换发失败不阻断启动：state 已落盘，monitorPairing 会按 NeedsRotation
			// 继续重试，控制面不支持换发时则停留在 bootstrap token 兼容期。
			unsupported := false
			if err := ensureCredential(ctx, controlURL, statePath, current, &unsupported); err != nil {
				log.Printf("operator credential: %v", err)
			}
			_, _ = current.tokens().Attempt(func(token string) error {
				return request(ctx, http.MethodPost, controlURL+"/api/v1/operator/pairings/"+created.PairingID+"/ready", token, nil, nil)
			})
			return current, nil
		}
	}
}

// readCredentialFile returns a CredentialResolver that reads the API token
// from a file under the Linux credential directory, named by each integration's
// credential_ref.
func readCredentialFile() connector.CredentialResolver {
	credentialDir := envOr("WARDEN_LINUX_CREDENTIAL_DIR", "/etc/warden-linux/credentials")
	return func(ctx context.Context, credentialRef, _ string) (string, error) {
		if credentialRef == "" || filepath.Base(credentialRef) != credentialRef || strings.ContainsAny(credentialRef, `/\`) {
			return "", fmt.Errorf("invalid integration credential reference")
		}
		token, err := os.ReadFile(filepath.Join(credentialDir, credentialRef))
		if err != nil {
			return "", fmt.Errorf("read integration credential reference: %w", err)
		}
		return string(token), nil
	}
}

func request(ctx context.Context, method, url, token string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return pairingclient.NewStatusError(resp.StatusCode, data)
	}
	if output != nil {
		return json.NewDecoder(resp.Body).Decode(output)
	}
	return nil
}

func loadState(path string) (*state, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var value state
	err = json.Unmarshal(data, &value)
	return &value, err
}
func saveState(path string, value *state) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}
func readMachineID(fallback string) string {
	data, err := os.ReadFile("/etc/machine-id")
	if err == nil && strings.TrimSpace(string(data)) != "" {
		return strings.TrimSpace(string(data))
	}
	return fallback
}
func stringSlice(value any) []string {
	raw, _ := value.([]any)
	result := make([]string, 0, len(raw))
	for _, item := range raw {
		if text, ok := item.(string); ok {
			result = append(result, text)
		}
	}
	return result
}
func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
