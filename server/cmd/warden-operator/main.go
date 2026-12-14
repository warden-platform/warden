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
	"sort"
	"strings"
	"syscall"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"gitee.com/warden-platform/warden/server/internal/pairingclient"
)

type operator struct {
	client          kubernetes.Interface
	http            *http.Client
	controlURL      string
	namespace       string
	operatorID      string
	connectorImage  string
	imagePullSecret string
}

type pairingBootstrap struct {
	PairingID      string    `json:"pairingId"`
	Code           string    `json:"code"`
	BootstrapToken string    `json:"bootstrapToken"`
	ExpiresAt      time.Time `json:"expiresAt"`
	// Operator Credential：换发成功后 bootstrap token 被控制面永久退役，轮询只认
	// 这张凭证。BootstrapToken 仍然保留在 Secret 里，只用于控制面被回滚到不认识
	// Operator Credential 的版本时回退——那种版本只认 bootstrap token。
	CredentialToken     string    `json:"credentialToken"`
	CredentialIssuedAt  time.Time `json:"credentialIssuedAt"`
	CredentialExpiresAt time.Time `json:"credentialExpiresAt"`
}

func (b pairingBootstrap) credential() pairingclient.Credential {
	return pairingclient.Credential{Token: b.CredentialToken, IssuedAt: b.CredentialIssuedAt, ExpiresAt: b.CredentialExpiresAt}
}

func (b pairingBootstrap) tokens() pairingclient.Tokens {
	return pairingclient.Tokens{Credential: b.CredentialToken, Bootstrap: b.BootstrapToken}
}

// pollToken 返回换发端点使用的 token：换发后是 Operator Credential，兼容期
// （控制面还没有换发端点）回落到 bootstrap token。
func (b pairingBootstrap) pollToken() string {
	if b.CredentialToken != "" {
		return b.CredentialToken
	}
	return b.BootstrapToken
}

type pairingStatus struct {
	Status         string         `json:"status"`
	ConnectorID    string         `json:"connectorId"`
	TaskSigningKey string         `json:"taskSigningKey"`
	Config         map[string]any `json:"config"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	config, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	namespace := envOr("WARDEN_OPERATOR_NAMESPACE", "warden-system")
	op := &operator{
		client: client, http: &http.Client{Timeout: 15 * time.Second},
		controlURL: strings.TrimRight(requiredEnv("WARDEN_CONTROL_URL"), "/"), namespace: namespace,
		operatorID:      envOr("WARDEN_OPERATOR_ID", "warden-operator-"+namespace),
		connectorImage:  requiredEnv("WARDEN_CONNECTOR_IMAGE"),
		imagePullSecret: envOr("WARDEN_IMAGE_PULL_SECRET", ""),
	}
	if err := op.run(ctx); err != nil {
		log.Fatal(err)
	}
}

func (o *operator) run(ctx context.Context) error {
	ns, err := o.client.CoreV1().Namespaces().Get(ctx, o.namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read operator namespace: %w", err)
	}
	version, err := o.client.Discovery().ServerVersion()
	if err != nil {
		return fmt.Errorf("detect kubernetes version: %w", err)
	}
	audience := tokenAudienceForVersion(version.GitVersion)
	namespaceList, err := o.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list kubernetes namespaces: %w", err)
	}
	availableNamespaces := make([]string, 0, len(namespaceList.Items))
	for _, item := range namespaceList.Items {
		if item.Name != o.namespace && !strings.HasPrefix(item.Name, "kube-") {
			availableNamespaces = append(availableNamespaces, item.Name)
		}
	}
	sort.Strings(availableNamespaces)
	bootstrap, created, err := o.loadOrCreatePairing(ctx, string(ns.UID), version.GitVersion, audience, availableNamespaces)
	if err != nil {
		return err
	}
	if created || (bootstrap.Code != "" && time.Now().Before(bootstrap.ExpiresAt)) {
		log.Printf("Warden pairing code: %s (expires %s)", bootstrap.Code, bootstrap.ExpiresAt.Format(time.RFC3339))
	} else {
		log.Printf("resuming Warden pairing %s", bootstrap.PairingID)
	}
	unsupported := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(3 * time.Second):
			var status pairingStatus
			_, err := bootstrap.tokens().Attempt(func(token string) error {
				return o.get(ctx, "/api/v1/operator/pairings/"+bootstrap.PairingID, token, &status)
			})
			if err != nil {
				// bootstrap 已退役而本地没有凭证：换发响应很可能在写 Secret 前丢失。
				// 控制面的重放窗口内还能把同一张凭证取回来，窗口外只能重新配对。
				if statusErr, ok := pairingclient.AsStatusError(err); ok && statusErr.Retired() && bootstrap.CredentialToken == "" {
					if _, exchangeErr := o.exchangeCredential(ctx, &bootstrap, &unsupported); exchangeErr == nil {
						continue
					}
				}
				logPairingAuthFailure("pairing status", err)
				continue
			}
			switch status.Status {
			case "PENDING":
				continue
			case "EXPIRED", "DELETED":
				if err := o.client.CoreV1().Secrets(o.namespace).Delete(ctx, "warden-operator-state", metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return fmt.Errorf("reset completed pairing state: %w", err)
				}
				bootstrap, _, err = o.loadOrCreatePairing(ctx, string(ns.UID), version.GitVersion, audience, availableNamespaces)
				if err != nil {
					return fmt.Errorf("create replacement pairing: %w", err)
				}
				log.Printf("Warden pairing code: %s (expires %s)", bootstrap.Code, bootstrap.ExpiresAt.Format(time.RFC3339))
				continue
			case "CONFIRMED", "READY", "DELETE_REQUESTED":
				// 首次换发：此后 bootstrap token 永久退役，轮询只认 Operator Credential。
				if _, err := o.ensureCredential(ctx, &bootstrap, &unsupported); err != nil {
					logPairingAuthFailure("operator credential", err)
				}
				return o.reconcileLoop(ctx, bootstrap, status, audience, &unsupported)
			default:
				return fmt.Errorf("unexpected pairing status %q", status.Status)
			}
		}
	}
}

// logPairingAuthFailure 对鉴权类失败做节流。凭证被吊销或过期后只能由管理员重新
// 配对，日志必须说清楚这一点，而不是刷一条无意义的 HTTP 错误。
func logPairingAuthFailure(what string, err error) {
	statusErr, ok := pairingclient.AsStatusError(err)
	if !ok {
		log.Printf("%s: %v", what, err)
		return
	}
	if statusErr.Unauthorized() || statusErr.Retired() {
		log.Printf("%s: %v; the pairing credential is no longer usable — re-pair this cluster from the Warden console", what, err)
		return
	}
	log.Printf("%s: %v", what, err)
}

// ensureCredential 首次换发或按需轮换。unsupported 记录控制面是否还没有换发端点：
// 滚动升级期间新 Operator 连旧控制面会拿到 404/405，此时继续用 bootstrap token。
func (o *operator) ensureCredential(ctx context.Context, bootstrap *pairingBootstrap, unsupported *bool) (*pairingclient.ExchangeResult, error) {
	if *unsupported || !pairingclient.NeedsRotation(bootstrap.credential(), time.Now()) {
		return nil, nil
	}
	return o.exchangeCredential(ctx, bootstrap, unsupported)
}

func (o *operator) exchangeCredential(ctx context.Context, bootstrap *pairingBootstrap, unsupported *bool) (*pairingclient.ExchangeResult, error) {
	result, err := pairingclient.Exchange(ctx, o.http, o.controlURL, bootstrap.PairingID, bootstrap.pollToken())
	if err != nil {
		if statusErr, ok := pairingclient.AsStatusError(err); ok && statusErr.Unsupported() {
			*unsupported = true
			log.Printf("control plane has no Operator Credential endpoint; continuing with the bootstrap token")
			return nil, nil
		}
		return nil, err
	}
	bootstrap.CredentialToken = result.CredentialToken
	bootstrap.CredentialIssuedAt = result.IssuedAt
	bootstrap.CredentialExpiresAt = result.ExpiresAt
	if err := o.persistPairingState(ctx, *bootstrap); err != nil {
		// 控制面已经退役 bootstrap token，凭证没落盘等于丢失：Pod 重启后只能重新配对。
		return nil, fmt.Errorf("persist operator credential: %w", err)
	}
	log.Printf("operator credential %s issued, expires %s", result.TokenPrefix, result.ExpiresAt.Format(time.RFC3339))
	return result, nil
}

func (o *operator) persistPairingState(ctx context.Context, bootstrap pairingBootstrap) error {
	state := map[string][]byte{
		"pairingId": []byte(bootstrap.PairingID), "bootstrapToken": []byte(bootstrap.BootstrapToken),
		"code": []byte(bootstrap.Code), "expiresAt": []byte(bootstrap.ExpiresAt.Format(time.RFC3339Nano)),
		"credentialToken": []byte(bootstrap.CredentialToken),
	}
	if !bootstrap.CredentialIssuedAt.IsZero() {
		state["credentialIssuedAt"] = []byte(bootstrap.CredentialIssuedAt.Format(time.RFC3339Nano))
	}
	if !bootstrap.CredentialExpiresAt.IsZero() {
		state["credentialExpiresAt"] = []byte(bootstrap.CredentialExpiresAt.Format(time.RFC3339Nano))
	}
	return upsertSecret(ctx, o.client, o.namespace, "warden-operator-state", state)
}

func tokenAudienceForVersion(gitVersion string) string {
	return "https://kubernetes.default.svc.cluster.local"
}

func resolvedTokenAudience(configured, fallback string) string {
	configured = strings.TrimSpace(configured)
	// Older operators persisted this invalid generic audience into existing
	// managed-cluster pairings. Migrate that generated default while preserving
	// explicitly configured custom audiences.
	if configured == "https://kubernetes.default.svc" {
		return fallback
	}
	return configured
}

func (o *operator) loadOrCreatePairing(ctx context.Context, clusterUID, clusterVersion, audience string, namespaces []string) (pairingBootstrap, bool, error) {
	secret, err := o.client.CoreV1().Secrets(o.namespace).Get(ctx, "warden-operator-state", metav1.GetOptions{})
	if err == nil && len(secret.Data["pairingId"]) > 0 && (len(secret.Data["bootstrapToken"]) > 0 || len(secret.Data["credentialToken"]) > 0) {
		bootstrap := pairingBootstrap{PairingID: string(secret.Data["pairingId"]), BootstrapToken: string(secret.Data["bootstrapToken"]),
			Code: string(secret.Data["code"]), CredentialToken: string(secret.Data["credentialToken"])}
		if value := string(secret.Data["expiresAt"]); value != "" {
			bootstrap.ExpiresAt, _ = time.Parse(time.RFC3339Nano, value)
		}
		if value := string(secret.Data["credentialIssuedAt"]); value != "" {
			bootstrap.CredentialIssuedAt, _ = time.Parse(time.RFC3339Nano, value)
		}
		if value := string(secret.Data["credentialExpiresAt"]); value != "" {
			bootstrap.CredentialExpiresAt, _ = time.Parse(time.RFC3339Nano, value)
		}
		return bootstrap, false, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return pairingBootstrap{}, false, err
	}
	var bootstrap pairingBootstrap
	err = o.post(ctx, "/api/v1/operator/pairings", "", map[string]any{
		"operatorId": o.operatorID, "clusterUid": clusterUID, "clusterVersion": clusterVersion,
		"suggestedAudience": audience, "availableNamespaces": namespaces,
		"suggestedImagePrefix": imageRepositoryPrefix(o.connectorImage),
	}, &bootstrap)
	if err != nil {
		return pairingBootstrap{}, false, fmt.Errorf("create pairing: %w", err)
	}
	if err := o.persistPairingState(ctx, bootstrap); err != nil {
		return pairingBootstrap{}, false, fmt.Errorf("persist pairing state: %w", err)
	}
	return bootstrap, true, nil
}

func (o *operator) reconcileLoop(ctx context.Context, bootstrap pairingBootstrap, status pairingStatus, audience string, unsupported *bool) error {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	readyReported := status.Status == "READY"
	// 换发后轮询不再下发 taskSigningKey：优先用内存缓存，其次读集群里已存在的
	// Secret，最后强制轮换一次凭证换取密钥。
	taskSigningKey := status.TaskSigningKey
	fallbackLogged := false
	path := "/api/v1/operator/pairings/" + bootstrap.PairingID
	for {
		if _, err := o.ensureCredential(ctx, &bootstrap, unsupported); err != nil {
			logPairingAuthFailure("rotate operator credential", err)
		}
		var polled pairingStatus
		usedFallback, err := bootstrap.tokens().Attempt(func(token string) error {
			return o.get(ctx, path, token, &polled)
		})
		if err != nil {
			logPairingAuthFailure("pairing status", err)
		} else {
			if usedFallback && !fallbackLogged {
				fallbackLogged = true
				log.Printf("control plane rejected the Operator Credential but accepted the bootstrap token; it looks rolled back")
			}
			status = polled
			if status.TaskSigningKey != "" {
				taskSigningKey = status.TaskSigningKey
			}
		}
		switch status.Status {
		case "DELETE_REQUESTED":
			if err := o.cleanup(ctx, status); err != nil {
				log.Printf("cleanup connector: %v", err)
			} else if _, err := bootstrap.tokens().Attempt(func(token string) error {
				return o.post(ctx, path+"/deleted", token, nil, nil)
			}); err != nil {
				log.Printf("mark pairing deleted: %v", err)
			} else {
				log.Printf("connector %s removed", status.ConnectorID)
				status.Status = "DELETED"
			}
		case "DELETED":
			// 等待控制面把配对归档，不再 reconcile。
		default:
			if taskSigningKey == "" {
				resolved, err := o.resolveTaskSigningKey(ctx, &bootstrap, status, unsupported)
				if err != nil {
					log.Printf("resolve connector task key: %v", err)
				} else {
					taskSigningKey = resolved
				}
			}
			status.TaskSigningKey = taskSigningKey
			if err := o.reconcile(ctx, status, audience); err != nil {
				log.Printf("reconcile connector: %v", err)
			} else if !readyReported {
				if _, err := bootstrap.tokens().Attempt(func(token string) error {
					return o.post(ctx, path+"/ready", token, nil, nil)
				}); err != nil {
					log.Printf("mark pairing ready: %v", err)
				} else {
					readyReported = true
					log.Printf("cluster paired; connector %s installed", status.ConnectorID)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// resolveTaskSigningKey 在轮询不再下发密钥时找回 Connector 任务签名密钥。
func (o *operator) resolveTaskSigningKey(ctx context.Context, bootstrap *pairingBootstrap, status pairingStatus, unsupported *bool) (string, error) {
	if len(status.ConnectorID) >= 8 {
		secret, err := o.client.CoreV1().Secrets(o.namespace).Get(ctx, "warden-task-signing-"+status.ConnectorID[:8], metav1.GetOptions{})
		if err == nil && len(secret.Data["key"]) > 0 {
			return base64.RawStdEncoding.EncodeToString(secret.Data["key"]), nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
	}
	// 集群里也没有：强制轮换一次凭证，换发响应会重新下发密钥。
	result, err := o.exchangeCredential(ctx, bootstrap, unsupported)
	if err != nil {
		return "", err
	}
	if result == nil || result.TaskSigningKey == "" {
		return "", fmt.Errorf("task signing key unavailable")
	}
	return result.TaskSigningKey, nil
}

func (o *operator) cleanup(ctx context.Context, pairing pairingStatus) error {
	if len(pairing.ConnectorID) < 8 {
		return fmt.Errorf("invalid connector id")
	}
	suffix := pairing.ConnectorID[:8]
	namespaces := stringsFromConfig(pairing.Config, "allowedNamespaces")
	for _, namespace := range namespaces {
		for _, name := range []string{"warden-token-issuer-" + suffix, "warden-executor-" + suffix, "warden-resource-discoverer-" + suffix} {
			if err := o.client.RbacV1().RoleBindings(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		if err := o.client.RbacV1().ClusterRoleBindings().Delete(ctx, "warden-cluster-reader-executor-"+namespace+"-"+suffix, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if err := o.client.RbacV1().ClusterRoleBindings().Delete(ctx, "warden-cluster-reader-discoverer-"+suffix, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	for _, deleteResource := range []func() error{
		func() error {
			return o.client.AppsV1().Deployments(o.namespace).Delete(ctx, "warden-connector-"+suffix, metav1.DeleteOptions{})
		},
		func() error {
			return o.client.CoreV1().Secrets(o.namespace).Delete(ctx, "warden-task-signing-"+suffix, metav1.DeleteOptions{})
		},
		func() error {
			return o.client.CoreV1().ServiceAccounts(o.namespace).Delete(ctx, "warden-connector-"+suffix, metav1.DeleteOptions{})
		},
		func() error {
			return o.client.RbacV1().RoleBindings(o.namespace).Delete(ctx, "warden-secret-reader-"+suffix, metav1.DeleteOptions{})
		},
		func() error {
			return o.client.RbacV1().Roles(o.namespace).Delete(ctx, "warden-secret-reader-"+suffix, metav1.DeleteOptions{})
		},
	} {
		if err := deleteResource(); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

func (o *operator) reconcile(ctx context.Context, pairing pairingStatus, fallbackAudience string) error {
	taskKey, err := base64.RawStdEncoding.DecodeString(pairing.TaskSigningKey)
	if err != nil || len(taskKey) < 32 {
		return fmt.Errorf("invalid connector task key")
	}
	namespaces := stringsFromConfig(pairing.Config, "allowedNamespaces")
	registries := stringsFromConfig(pairing.Config, "allowedImagePrefixes")
	if len(namespaces) == 0 {
		return fmt.Errorf("pairing has no allowed namespaces")
	}
	audience := resolvedTokenAudience(stringFromConfig(pairing.Config, "tokenAudience", fallbackAudience), fallbackAudience)
	executorSA := stringFromConfig(pairing.Config, "executionServiceAccount", "warden-executor")
	connectorName := "warden-connector-" + pairing.ConnectorID[:8]
	// Each connector gets an isolated runtime identity. Its Secret Role below
	// contains resourceNames for only this connector's Integration credentials.
	bootstrapSA := connectorName
	tokenIssuerRole := "warden-token-issuer-" + o.namespace
	executorRole := "warden-executor-" + o.namespace
	discovererRole := "warden-resource-discoverer-" + o.namespace
	clusterReaderRole := "warden-cluster-reader-" + o.namespace
	allowedSet := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		allowedSet[namespace] = struct{}{}
	}
	allNamespaces, err := o.client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, namespace := range allNamespaces.Items {
		if _, allowed := allowedSet[namespace.Name]; allowed {
			continue
		}
		for _, name := range []string{"warden-token-issuer-" + pairing.ConnectorID[:8], "warden-executor-" + pairing.ConnectorID[:8], "warden-resource-discoverer-" + pairing.ConnectorID[:8]} {
			if err := o.client.RbacV1().RoleBindings(namespace.Name).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		if err := o.client.RbacV1().ClusterRoleBindings().Delete(ctx, "warden-cluster-reader-executor-"+namespace.Name+"-"+pairing.ConnectorID[:8], metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	if err := upsertSecret(ctx, o.client, o.namespace, "warden-task-signing-"+pairing.ConnectorID[:8], map[string][]byte{"key": taskKey}); err != nil {
		return err
	}
	if err := upsertServiceAccount(ctx, o.client, o.namespace, bootstrapSA); err != nil {
		return err
	}
	credentialRefs := stringsFromConfig(pairing.Config, "credentialRefs")
	sort.Strings(credentialRefs)
	secretRules := []rbacv1.PolicyRule{}
	if len(credentialRefs) > 0 {
		secretRules = append(secretRules, rbacv1.PolicyRule{
			APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: credentialRefs, Verbs: []string{"get"},
		})
	}
	secretRole := "warden-secret-reader-" + pairing.ConnectorID[:8]
	if err := upsertRole(ctx, o.client, o.namespace, secretRole, secretRules); err != nil {
		return err
	}
	if err := upsertRoleBinding(ctx, o.client, o.namespace, secretRole, secretRole, o.namespace, bootstrapSA); err != nil {
		return err
	}
	// Cluster-scoped read access (nodes, namespaces) for discovery + execution.
	// The ClusterRole is fixed and installed by the chart.
	if err := upsertClusterRoleBinding(ctx, o.client, "warden-cluster-reader-discoverer-"+pairing.ConnectorID[:8], clusterReaderRole, o.namespace, bootstrapSA); err != nil {
		return err
	}
	for _, namespace := range namespaces {
		if _, err := o.client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{}); err != nil {
			return fmt.Errorf("allowed namespace %s: %w", namespace, err)
		}
		if err := upsertServiceAccount(ctx, o.client, namespace, executorSA); err != nil {
			return err
		}
		// warden-token-issuer is a fixed ClusterRole installed by the chart. A
		// namespaced binding keeps token issuance limited to warden-executor in the
		// selected namespace without asking the operator to escalate a Role.
		if err := upsertRoleBindingToClusterRole(ctx, o.client, namespace, "warden-token-issuer-"+pairing.ConnectorID[:8], tokenIssuerRole, o.namespace, bootstrapSA); err != nil {
			return err
		}
		if err := upsertRoleBindingToClusterRole(ctx, o.client, namespace, "warden-executor-"+pairing.ConnectorID[:8], executorRole, namespace, executorSA); err != nil {
			return err
		}
		if err := upsertClusterRoleBinding(ctx, o.client, "warden-cluster-reader-executor-"+namespace+"-"+pairing.ConnectorID[:8], clusterReaderRole, namespace, executorSA); err != nil {
			return err
		}
		if err := upsertRoleBindingToClusterRole(ctx, o.client, namespace, "warden-resource-discoverer-"+pairing.ConnectorID[:8], discovererRole, o.namespace, bootstrapSA); err != nil {
			return err
		}
	}
	environment := map[string]string{
		"WARDEN_KUBERNETES_ENABLED": "true", "WARDEN_CONTROL_URL": o.controlURL,
		"WARDEN_CONNECTOR_NAME":        stringFromConfig(pairing.Config, "connectorName", connectorName),
		"WARDEN_CONNECTOR_ENVIRONMENT": stringFromConfig(pairing.Config, "environment", "testing"),
		"WARDEN_ALLOWED_NAMESPACES":    strings.Join(namespaces, ","), "WARDEN_ALLOWED_IMAGE_PREFIXES": strings.Join(registries, ","),
		"WARDEN_EXECUTION_SERVICE_ACCOUNT": executorSA, "WARDEN_KUBERNETES_TOKEN_AUDIENCE": audience,
		"WARDEN_CONNECTOR_NAMESPACE": o.namespace,
	}

	return upsertDeployment(ctx, o.client, o.namespace, connectorName, bootstrapSA, o.connectorImage, environment,
		nil, "warden-task-signing-"+pairing.ConnectorID[:8], o.imagePullSecret)
}

func (o *operator) get(ctx context.Context, path, token string, output any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.controlURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return o.do(req, output)
}

func (o *operator) post(ctx context.Context, path, token string, input, output any) error {
	var body io.Reader
	if input != nil {
		payload, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.controlURL+path, body)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return o.do(req, output)
}

func (o *operator) do(req *http.Request, output any) error {
	resp, err := o.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return pairingclient.NewStatusError(resp.StatusCode, body)
	}
	if output != nil {
		return json.NewDecoder(resp.Body).Decode(output)
	}
	return nil
}

func upsertSecret(ctx context.Context, client kubernetes.Interface, namespace, name string, data map[string][]byte) error {
	api := client.CoreV1().Secrets(namespace)
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: data}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	current.Data = data
	_, err = api.Update(ctx, current, metav1.UpdateOptions{})
	return err
}
func upsertServiceAccount(ctx context.Context, client kubernetes.Interface, namespace, name string) error {
	api := client.CoreV1().ServiceAccounts(namespace)
	_, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, AutomountServiceAccountToken: boolPtr(false)}, metav1.CreateOptions{})
	}
	return err
}
func upsertRole(ctx context.Context, client kubernetes.Interface, namespace, name string, rules []rbacv1.PolicyRule) error {
	api := client.RbacV1().Roles(namespace)
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Rules: rules}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	current.Rules = rules
	_, err = api.Update(ctx, current, metav1.UpdateOptions{})
	return err
}
func upsertRoleBinding(ctx context.Context, client kubernetes.Interface, namespace, name, role, subjectNamespace, subject string) error {
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: role}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: subject, Namespace: subjectNamespace}}}
	api := client.RbacV1().RoleBindings(namespace)
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, binding, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if current.RoleRef != binding.RoleRef {
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			return err
		}
		_, err = api.Create(ctx, binding, metav1.CreateOptions{})
		return err
	}
	current.RoleRef = binding.RoleRef
	current.Subjects = binding.Subjects
	_, err = api.Update(ctx, current, metav1.UpdateOptions{})
	return err
}
func upsertRoleBindingToClusterRole(ctx context.Context, client kubernetes.Interface, namespace, name, role, subjectNamespace, subject string) error {
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: subject, Namespace: subjectNamespace}}}
	api := client.RbacV1().RoleBindings(namespace)
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, binding, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if current.RoleRef != binding.RoleRef {
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			return err
		}
		_, err = api.Create(ctx, binding, metav1.CreateOptions{})
		return err
	}
	current.RoleRef = binding.RoleRef
	current.Subjects = binding.Subjects
	_, err = api.Update(ctx, current, metav1.UpdateOptions{})
	return err
}
func upsertClusterRoleBinding(ctx context.Context, client kubernetes.Interface, name, role, subjectNamespace, subject string) error {
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: subject, Namespace: subjectNamespace}}}
	api := client.RbacV1().ClusterRoleBindings()
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, binding, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if current.RoleRef != binding.RoleRef {
		if err := api.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			return err
		}
		_, err = api.Create(ctx, binding, metav1.CreateOptions{})
		return err
	}
	current.RoleRef = binding.RoleRef
	current.Subjects = binding.Subjects
	_, err = api.Update(ctx, current, metav1.UpdateOptions{})
	return err
}
func upsertDeployment(ctx context.Context, client kubernetes.Interface, namespace, name, sa, image string, env map[string]string,
	extraEnv []corev1.EnvVar, secret, imagePullSecret string) error {
	labels := map[string]string{"app.kubernetes.io/name": "warden-connector", "warden.io/managed-by": "warden-operator"}
	values := make([]corev1.EnvVar, 0, len(env)+1)
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := env[key]
		values = append(values, corev1.EnvVar{Name: key, Value: value})
	}
	values = append(values, extraEnv...)
	values = append(values, corev1.EnvVar{Name: "WARDEN_TASK_SIGNING_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "key"}}})
	replicas := int32(1)
	// Release jobs may republish a connector tag before the chart version is
	// bumped. Always resolve the tag when a Pod is created so a rollout cannot
	// silently reuse a stale node-local image with an obsolete capability set.
	podSpec := corev1.PodSpec{ServiceAccountName: sa, AutomountServiceAccountToken: boolPtr(true), Containers: []corev1.Container{{Name: "connector", Image: image, ImagePullPolicy: corev1.PullAlways, Env: values, SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: boolPtr(false), ReadOnlyRootFilesystem: boolPtr(true), RunAsNonRoot: boolPtr(true)}}}}
	if imagePullSecret != "" {
		podSpec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: imagePullSecret}}
	}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels}, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: podSpec}}}
	api := client.AppsV1().Deployments(namespace)
	current, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, dep, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	current.Spec = dep.Spec
	_, err = api.Update(ctx, current, metav1.UpdateOptions{})
	return err
}
func stringsFromConfig(config map[string]any, key string) []string {
	switch raw := config[key].(type) {
	case []any:
		result := make([]string, 0, len(raw))
		for _, value := range raw {
			if text, ok := value.(string); ok && text != "" {
				result = append(result, text)
			}
		}
		return result
	case []string:
		result := make([]string, 0, len(raw))
		for _, value := range raw {
			if value != "" {
				result = append(result, value)
			}
		}
		return result
	default:
		return nil
	}
}
func stringFromConfig(config map[string]any, key, fallback string) string {
	if value, ok := config[key].(string); ok && value != "" {
		return value
	}
	return fallback
}
func boolPtr(value bool) *bool { return &value }
func imageRepositoryPrefix(image string) string {
	if at := strings.IndexByte(image, '@'); at >= 0 {
		image = image[:at]
	}
	if slash := strings.LastIndexByte(image, '/'); slash >= 0 {
		return image[:slash+1]
	}
	return ""
}
func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
func requiredEnv(key string) string {
	value := os.Getenv(key)
	if value == "" {
		log.Fatalf("%s is required", key)
	}
	return value
}
