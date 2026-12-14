package control

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Operator Credential 把「长期静态 bootstrap token」换成「可轮换、可过期、可吊销的
// 独立凭证」。bootstrap token 只用于首次配对与一次性换发；换发成功后即退役，后续
// 轮换必须出示当前 ACTIVE 的 Operator Credential。
//
// 轮询端点（GetOperatorPairing / ready / deleted）共用 authorizePairingRequest：
// 兼容期内尚未换发的 pairing 仍接受 bootstrap token，换发后只认 Operator Credential。

const (
	operatorCredentialTokenPrefix = "woc_"
	operatorCredentialDefaultTTL  = 30 * 24 * time.Hour
	operatorCredentialMinTTL      = time.Hour
	operatorCredentialMaxTTL      = 365 * 24 * time.Hour
)

const (
	// 幂等重放窗口：客户端在「收到换发响应」与「凭证写盘」之间崩溃时，用同一个
	// token 重试能拿回同一张凭证。窗口只覆盖进程重启，不承担长期续期职责。
	operatorCredentialReplayDefault = 5 * time.Minute
	operatorCredentialReplayMin     = time.Minute
	operatorCredentialReplayMax     = time.Hour
)

const (
	pairingAuthBootstrap  = "bootstrap"
	pairingAuthCredential = "operator_credential"
)

const (
	credentialIssuedByBootstrap  = "bootstrap"
	credentialIssuedByCredential = "operator_credential"
)

func hashOperatorCredentialToken(value string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(value)))
	return hex.EncodeToString(sum[:])
}

// operatorCredentialReplayWindow 允许部署方收紧重放窗口。取值非法时回退默认值，
// 与 TTL 同样的处理：一个拼错的环境变量不应该把现网换发流程打断。
func operatorCredentialReplayWindow() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WARDEN_OPERATOR_CREDENTIAL_REPLAY_WINDOW"))
	if raw == "" {
		return operatorCredentialReplayDefault
	}
	window, err := time.ParseDuration(raw)
	if err != nil || window < operatorCredentialReplayMin || window > operatorCredentialReplayMax {
		return operatorCredentialReplayDefault
	}
	return window
}

// operatorCredentialTTL 允许部署方收紧凭证寿命。取值非法时回退默认值而不是拒绝
// 服务，避免一个拼错的环境变量把现网配对流程打断。
func operatorCredentialTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WARDEN_OPERATOR_CREDENTIAL_TTL"))
	if raw == "" {
		return operatorCredentialDefaultTTL
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil || ttl < operatorCredentialMinTTL || ttl > operatorCredentialMaxTTL {
		return operatorCredentialDefaultTTL
	}
	return ttl
}

// pairingAuth 是一次配对请求的鉴权结果。authKind 决定该请求能否换发：
// bootstrap 只在尚未换发时有效。
type pairingAuth struct {
	pairingID             string
	status                string
	connectorID           *string
	encryptedKey          []byte
	config                map[string]any
	expiresAt             time.Time
	connectorType         string
	machineMetadata       map[string]any
	bootstrapExchangedAt  *time.Time
	authKind              string
	credentialID          string
	credentialTokenPrefix string
	credentialExpiresAt   *time.Time
}

var errInvalidPairingCredential = errors.New("invalid pairing credential")

// authenticatePairing 接受 bootstrap token（兼容期）或 ACTIVE 的 Operator Credential。
// 两者都只按 sha256 摘要比对，数据库不保存任何明文。
func (h *Handler) authenticatePairing(ctx context.Context, pairingID, token string) (*pairingAuth, error) {
	token = strings.TrimSpace(token)
	if pairingID == "" || token == "" {
		return nil, errInvalidPairingCredential
	}
	auth := &pairingAuth{pairingID: pairingID}
	currentHash := hashBootstrapToken(token)
	legacyHash := hashLegacyBootstrapToken(token)
	err := h.pairingPool().QueryRow(ctx, `SELECT status, connector_id, task_key_ciphertext, config, expires_at,
		connector_type, machine_metadata, bootstrap_exchanged_at
		FROM cluster_pairings WHERE id=$1 AND bootstrap_token_hash IN ($2,$3)`,
		pairingID, currentHash, legacyHash).Scan(&auth.status, &auth.connectorID, &auth.encryptedKey,
		&auth.config, &auth.expiresAt, &auth.connectorType, &auth.machineMetadata, &auth.bootstrapExchangedAt)
	if err == nil {
		auth.authKind = pairingAuthBootstrap
		if currentHash != legacyHash {
			_, _ = h.pairingPool().Exec(ctx, `UPDATE cluster_pairings SET bootstrap_token_hash=$2,updated_at=now()
				WHERE id=$1 AND bootstrap_token_hash=$3`, pairingID, currentHash, legacyHash)
		}
		return auth, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	// Operator Credential：必须 ACTIVE 且未过期。过期凭证不自动续期，客户端需要重新
	// 走换发流程（此时 bootstrap token 已退役，由管理员吊销后重置或重新配对）。
	err = h.pairingPool().QueryRow(ctx, `SELECT p.status, p.connector_id, p.task_key_ciphertext, p.config, p.expires_at,
		p.connector_type, p.machine_metadata, p.bootstrap_exchanged_at, c.id, c.token_prefix, c.expires_at
		FROM operator_credentials c JOIN cluster_pairings p ON p.id=c.pairing_id
		WHERE c.pairing_id=$1 AND c.token_hash=$2 AND c.status='ACTIVE' AND c.expires_at>now()`,
		pairingID, hashOperatorCredentialToken(token)).Scan(&auth.status, &auth.connectorID, &auth.encryptedKey,
		&auth.config, &auth.expiresAt, &auth.connectorType, &auth.machineMetadata, &auth.bootstrapExchangedAt,
		&auth.credentialID, &auth.credentialTokenPrefix, &auth.credentialExpiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errInvalidPairingCredential
		}
		return nil, err
	}
	auth.authKind = pairingAuthCredential
	// 轮询频率最高 1s/次（Linux Connector），last_used_at 只做分钟级刷新，避免每次
	// 轮询产生一条 UPDATE。排障所需的「最近使用时间」精度到分钟足够。
	//
	// 首次使用同时清除重放密文：凭证已经落到客户端手里并被用起来了，重放窗口
	// 立刻关闭，不给「凭旧 token 再取一次凭证」留口子。
	_, _ = h.pairingPool().Exec(ctx, `UPDATE operator_credentials SET last_used_at=now(), updated_at=now(),
		token_ciphertext=NULL, replay_until=NULL
		WHERE id=$1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, auth.credentialID)
	return auth, nil
}

// authorizePairingRequest 是轮询链路（GET /pairings/{id}、/ready、/deleted）的统一鉴权。
//
// 兼容期：尚未换发的 pairing 仍然接受 bootstrap token，存量 Operator / Connector
// 不升级也能继续轮询。一旦换发成功（bootstrap_exchanged_at 置位），bootstrap token
// 永久失效，这三个端点只认当前 ACTIVE 的 Operator Credential。
func (h *Handler) authorizePairingRequest(w http.ResponseWriter, r *http.Request) (*pairingAuth, bool) {
	auth, err := h.authenticatePairing(r.Context(), r.PathValue("id"), bearerToken(r))
	if err != nil {
		if errors.Is(err, errInvalidPairingCredential) {
			jsonError(w, http.StatusUnauthorized, "INVALID_PAIRING_TOKEN", "配对凭证无效")
			return nil, false
		}
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取配对状态失败")
		return nil, false
	}
	if auth.authKind == pairingAuthBootstrap && auth.bootstrapExchangedAt != nil {
		jsonError(w, http.StatusForbidden, "BOOTSTRAP_TOKEN_RETIRED", "bootstrap token 已退役，请使用 Operator Credential")
		return nil, false
	}
	return auth, true
}

// ExchangeOperatorCredential 换发一个新的 Operator Credential。
//
// bootstrap token 只能换发一次；之后必须凭当前 ACTIVE 凭证轮换。轮换在同一事务内
// 先吊销旧凭证再插入新凭证，配合 (pairing_id) WHERE status='ACTIVE' 的部分唯一索引，
// 并发换发不会产生两个 ACTIVE 凭证。
//
// 明文 token 与 taskSigningKey 只在本次响应里返回，数据库只保存摘要——外加重放
// 窗口内的一份加密暂存，窗口到期或凭证被使用后即清除。
func (h *Handler) ExchangeOperatorCredential(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		databaseUnavailable(w)
		return
	}
	if !allowLoginAttempt(requestClientAddress(r), "operator-credential", time.Now()) {
		w.Header().Set("Retry-After", "300")
		jsonError(w, http.StatusTooManyRequests, "PAIRING_RATE_LIMITED", "凭证换发过于频繁，请稍后重试")
		return
	}
	ctx := r.Context()
	pairingID := r.PathValue("id")
	token := bearerToken(r)

	// 幂等重放必须先于鉴权：重试时 bootstrap 已退役、上一张凭证已被轮换吊销，走
	// 正常鉴权只会拿到 403/401，而客户端要的正是「把上次没落盘的那张再给我一次」。
	replayed, err := h.replayOperatorCredential(ctx, pairingID, token)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取换发重放状态失败")
		return
	}
	if replayed != nil {
		jsonResp(w, http.StatusCreated, replayed)
		return
	}

	auth, err := h.authenticatePairing(ctx, pairingID, token)
	if err != nil {
		if errors.Is(err, errInvalidPairingCredential) {
			jsonError(w, http.StatusUnauthorized, "INVALID_PAIRING_TOKEN", "配对凭证无效")
			return
		}
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取配对状态失败")
		return
	}
	if auth.authKind == pairingAuthBootstrap && auth.bootstrapExchangedAt != nil {
		jsonError(w, http.StatusForbidden, "BOOTSTRAP_TOKEN_RETIRED", "bootstrap token 已退役，请使用 Operator Credential 轮换")
		return
	}
	if auth.status != "CONFIRMED" && auth.status != "READY" {
		jsonError(w, http.StatusConflict, "PAIRING_NOT_READY", "配对尚未确认，无法换发凭证")
		return
	}
	if auth.connectorID == nil {
		jsonError(w, http.StatusConflict, "PAIRING_NOT_READY", "配对尚未绑定 Connector，无法换发凭证")
		return
	}
	plaintextToken, err := randomToken(32)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "CREDENTIAL_GENERATION_FAILED", "生成 Operator Credential 失败")
		return
	}
	credentialToken := operatorCredentialTokenPrefix + plaintextToken
	tokenPrefix := credentialToken
	if len(tokenPrefix) > 12 {
		tokenPrefix = tokenPrefix[:12]
	}
	tokenCiphertext, err := h.credentialCipher.Encrypt([]byte(credentialToken))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "CREDENTIAL_GENERATION_FAILED", "加密 Operator Credential 失败")
		return
	}
	taskKey, err := h.credentialCipher.Decrypt(auth.encryptedKey)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "CREDENTIAL_DECRYPT_FAILED", "读取 Connector 凭证失败")
		return
	}
	now := time.Now()
	expiresAt := now.Add(operatorCredentialTTL())
	replayUntil := now.Add(operatorCredentialReplayWindow())

	tx, err := h.pairingPool().Begin(ctx)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "开始换发事务失败")
		return
	}
	defer tx.Rollback(ctx)
	// 串行化同一 pairing 的换发：锁住配对行，避免两个并发请求都读到「无 ACTIVE 凭证」。
	if _, err := tx.Exec(ctx, `SELECT 1 FROM cluster_pairings WHERE id=$1 FOR UPDATE`, auth.pairingID); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "锁定配对失败")
		return
	}
	// 记下被这次轮换吊销的上一张凭证：轮换后的重放只认它，更早被淘汰的凭证不能
	// 借重放拿到当前凭证。
	var rotatedFrom *string
	if err := tx.QueryRow(ctx, `SELECT id FROM operator_credentials WHERE pairing_id=$1 AND status='ACTIVE' FOR UPDATE`,
		auth.pairingID).Scan(&rotatedFrom); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取当前凭证失败")
		return
	}
	revoked, err := tx.Exec(ctx, `UPDATE operator_credentials SET status='REVOKED', revoked_at=now(), updated_at=now(),
		token_ciphertext=NULL, replay_until=NULL
		WHERE pairing_id=$1 AND status='ACTIVE'`, auth.pairingID)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "吊销旧凭证失败")
		return
	}
	issuedBy := credentialIssuedByCredential
	if auth.authKind == pairingAuthBootstrap {
		issuedBy = credentialIssuedByBootstrap
	}
	var credentialID string
	if err := tx.QueryRow(ctx, `INSERT INTO operator_credentials
		(pairing_id, token_hash, token_prefix, status, issued_at, expires_at, token_ciphertext, replay_until, issued_by, rotated_from)
		VALUES ($1,$2,$3,'ACTIVE',$4,$5,$6,$7,$8,$9) RETURNING id`,
		auth.pairingID, hashOperatorCredentialToken(credentialToken), tokenPrefix, now, expiresAt,
		tokenCiphertext, replayUntil, issuedBy, rotatedFrom).Scan(&credentialID); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "写入 Operator Credential 失败")
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE cluster_pairings SET bootstrap_exchanged_at=COALESCE(bootstrap_exchanged_at, now()), updated_at=now()
		WHERE id=$1`, auth.pairingID); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "标记 bootstrap token 退役失败")
		return
	}
	if err := h.writeOperatorCredentialAudit(ctx, tx, "operator_credential.issued", *auth.connectorID, auth.pairingID, credentialID, tokenPrefix, auth.authKind, revoked.RowsAffected()); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "写入换发审计失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "提交换发事务失败")
		return
	}
	jsonResp(w, http.StatusCreated, map[string]any{
		"pairingId": auth.pairingID, "connectorId": *auth.connectorID,
		"credentialId": credentialID, "credentialToken": credentialToken, "tokenPrefix": tokenPrefix,
		"issuedAt": now, "expiresAt": expiresAt, "replayed": false,
		"taskSigningKey":    base64.RawStdEncoding.EncodeToString(taskKey),
		"credentialWarning": "credentialToken 与 taskSigningKey 只返回本次；请写入受保护存储后立即从终端输出和历史记录中清除。",
	})
}

// replayOperatorCredential 在幂等重放窗口内把同一张凭证原样再返回一次。
//
// 场景：客户端收到换发响应后、写盘前崩溃或写盘失败。此时控制面已经退役 bootstrap
// （或已经吊销上一张凭证），正常鉴权只会返回 403/401，配对就彻底作废了。重放让
// 客户端用同一个 token 重试时拿回同一张凭证——同一 credentialId、同一明文、同一
// taskSigningKey——而不是再吊销一次。
//
// 重放只在凭证「从未被使用过」时开放，三道闸门同时生效：
//  1. 凭证一旦被成功轮询，last_used_at 置位且密文立即清除；
//  2. replay_until 到期后由本函数惰性清除密文；
//  3. 授权按签发来源收紧：首次换发只认该 pairing 的 bootstrap token，轮换只认
//     被这次轮换吊销的上一张凭证（rotated_from），更早被淘汰的凭证拿不到当前凭证。
func (h *Handler) replayOperatorCredential(ctx context.Context, pairingID, token string) (map[string]any, error) {
	token = strings.TrimSpace(token)
	if pairingID == "" || token == "" {
		return nil, nil
	}
	// 惰性清理：窗口到期的密文不再保留，重放随之关闭。
	_, _ = h.pairingPool().Exec(ctx, `UPDATE operator_credentials SET token_ciphertext=NULL, replay_until=NULL
		WHERE token_ciphertext IS NOT NULL AND replay_until <= now()`)

	var credentialID, tokenPrefix, issuedBy string
	var tokenCiphertext, taskKeyCiphertext []byte
	var issuedAt, expiresAt time.Time
	var connectorID, rotatedFrom *string
	err := h.pairingPool().QueryRow(ctx, `SELECT c.id, c.token_prefix, c.token_ciphertext, c.issued_at, c.expires_at,
		c.issued_by, c.rotated_from, p.task_key_ciphertext, p.connector_id
		FROM operator_credentials c JOIN cluster_pairings p ON p.id=c.pairing_id
		WHERE c.pairing_id=$1 AND c.status='ACTIVE' AND c.token_ciphertext IS NOT NULL
			AND c.replay_until>now() AND c.last_used_at IS NULL AND c.expires_at>now()
		ORDER BY c.issued_at DESC LIMIT 1`, pairingID).Scan(&credentialID, &tokenPrefix, &tokenCiphertext,
		&issuedAt, &expiresAt, &issuedBy, &rotatedFrom, &taskKeyCiphertext, &connectorID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	var authorized bool
	switch issuedBy {
	case credentialIssuedByBootstrap:
		err = h.pairingPool().QueryRow(ctx, `SELECT true FROM cluster_pairings
			WHERE id=$1 AND bootstrap_token_hash IN ($2,$3)`,
			pairingID, hashBootstrapToken(token), hashLegacyBootstrapToken(token)).Scan(&authorized)
	case credentialIssuedByCredential:
		if rotatedFrom == nil {
			return nil, nil
		}
		err = h.pairingPool().QueryRow(ctx, `SELECT true FROM operator_credentials WHERE id=$1 AND token_hash=$2`,
			*rotatedFrom, hashOperatorCredentialToken(token)).Scan(&authorized)
	default:
		return nil, nil
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if !authorized {
		return nil, nil
	}

	credentialToken, err := h.credentialCipher.Decrypt(tokenCiphertext)
	if err != nil {
		return nil, fmt.Errorf("decrypt replayed credential: %w", err)
	}
	taskKey, err := h.credentialCipher.Decrypt(taskKeyCiphertext)
	if err != nil {
		return nil, fmt.Errorf("decrypt connector task key: %w", err)
	}
	if connectorID != nil {
		tx, err := h.pairingPool().Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(ctx)
		if err := h.writeOperatorCredentialAudit(ctx, tx, "operator_credential.replayed", *connectorID, pairingID, credentialID, tokenPrefix, issuedBy, 0); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"pairingId": pairingID, "connectorId": connectorID,
		"credentialId": credentialID, "credentialToken": string(credentialToken), "tokenPrefix": tokenPrefix,
		"issuedAt": issuedAt, "expiresAt": expiresAt, "replayed": true,
		"taskSigningKey":    base64.RawStdEncoding.EncodeToString(taskKey),
		"credentialWarning": "credentialToken 与 taskSigningKey 只返回本次；请写入受保护存储后立即从终端输出和历史记录中清除。",
	}, nil
}

// ListOperatorCredentials 返回配对名下的凭证元数据（不含明文与摘要），用于轮换排障。
func (h *Handler) ListOperatorCredentials(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		databaseUnavailable(w)
		return
	}
	ctx := r.Context()
	auth, err := h.authenticatePairing(ctx, r.PathValue("id"), bearerToken(r))
	if err != nil {
		if errors.Is(err, errInvalidPairingCredential) {
			jsonError(w, http.StatusUnauthorized, "INVALID_PAIRING_TOKEN", "配对凭证无效")
			return
		}
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取配对状态失败")
		return
	}
	rows, err := h.pairingPool().Query(ctx, `SELECT id, token_prefix, status, issued_at, expires_at, last_used_at, revoked_at, replay_until
		FROM operator_credentials WHERE pairing_id=$1 ORDER BY issued_at DESC LIMIT 20`, auth.pairingID)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取 Operator Credential 失败")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, prefix, status string
		var issuedAt, expiresAt time.Time
		var lastUsedAt, revokedAt, replayUntil *time.Time
		if err := rows.Scan(&id, &prefix, &status, &issuedAt, &expiresAt, &lastUsedAt, &revokedAt, &replayUntil); err != nil {
			jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取 Operator Credential 失败")
			return
		}
		items = append(items, map[string]any{
			"id": id, "tokenPrefix": prefix, "status": status,
			"issuedAt": issuedAt, "expiresAt": expiresAt, "lastUsedAt": lastUsedAt, "revokedAt": revokedAt,
			"replayUntil": replayUntil,
		})
	}
	if err := rows.Err(); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "读取 Operator Credential 失败")
		return
	}
	jsonResp(w, http.StatusOK, map[string]any{
		"pairingId": auth.pairingID, "authenticatedBy": auth.authKind,
		"bootstrapRetired": auth.bootstrapExchangedAt != nil,
		"credentials":      items,
	})
}

// RevokeOperatorCredential 由租户管理员吊销指定凭证。吊销后该 pairing 没有任何
// ACTIVE 凭证，目标端需要重新配对——这是有意的：管理员吊销是失陷凭证的唯一收敛
// 手段，不提供「自动回退到 bootstrap token」的路径。
//
// 代价：吊销后目标端无法再调用 POST /pairings/{id}/deleted 确认清理（既无有效凭证，
// bootstrap 也已退役），删除流程只能由管理员走 ForceArchiveConnector 人工兜底。
func (h *Handler) RevokeOperatorCredential(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		databaseUnavailable(w)
		return
	}
	ctx := r.Context()
	connectorID := r.PathValue("id")
	credentialID := r.PathValue("credentialId")
	connector, err := h.connectors.GetByID(ctx, connectorID)
	if err != nil || connector == nil {
		jsonError(w, http.StatusNotFound, "CONNECTOR_NOT_FOUND", "Connector 不存在")
		return
	}
	tx, err := h.pairingPool().Begin(ctx)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "开始吊销事务失败")
		return
	}
	defer tx.Rollback(ctx)
	var pairingID, tokenPrefix string
	// 吊销同时清除重放密文：管理员吊销是失陷凭证的收敛手段，不能留下一条
	// 「吊销后还能把凭证再取一次」的路径。
	err = tx.QueryRow(ctx, `UPDATE operator_credentials SET status='REVOKED', revoked_at=now(), updated_at=now(),
		token_ciphertext=NULL, replay_until=NULL
		WHERE id=$1 AND status='ACTIVE' AND pairing_id IN (SELECT id FROM cluster_pairings WHERE connector_id=$2)
		RETURNING pairing_id, token_prefix`, credentialID, connectorID).Scan(&pairingID, &tokenPrefix)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			jsonError(w, http.StatusNotFound, "OPERATOR_CREDENTIAL_NOT_FOUND", "Operator Credential 不存在或已吊销")
			return
		}
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "吊销 Operator Credential 失败")
		return
	}
	if err := h.writeOperatorCredentialAudit(ctx, tx, "operator_credential.revoked", connectorID, pairingID, credentialID, tokenPrefix, "tenant_admin", 1); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "写入吊销审计失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		jsonError(w, http.StatusInternalServerError, "DB_ERROR", "提交吊销事务失败")
		return
	}
	jsonResp(w, http.StatusOK, map[string]any{"id": credentialID, "pairingId": pairingID, "status": "REVOKED"})
}

// pairingPool 返回配对链路使用的连接池。cluster_pairings / operator_credentials
// 都没有 tenant_id，不适用 RLS；而 audit_events 是 strict RLS，配对请求没有租户
// 会话上下文（app.tenant_id 为空），用应用池写审计会被 WITH CHECK 拒绝。因此换发与
// 吊销的整个事务都走 BYPASSRLS 特权池，审计与凭证变更保持原子。
func (h *Handler) pairingPool() *pgxpool.Pool {
	if h.adminPool != nil {
		return h.adminPool
	}
	return h.pool
}

// writeOperatorCredentialAudit 在换发/吊销事务内写审计，租户取自 Connector。
func (h *Handler) writeOperatorCredentialAudit(ctx context.Context, tx pgx.Tx, action, connectorID, pairingID, credentialID, tokenPrefix, authKind string, revokedCount int64) error {
	var tenantID string
	if err := tx.QueryRow(ctx, `SELECT tenant_id FROM connectors WHERE id=$1`, connectorID).Scan(&tenantID); err != nil {
		return fmt.Errorf("resolve connector tenant: %w", err)
	}
	metadata, err := json.Marshal(map[string]any{
		"pairing_id": pairingID, "credential_id": credentialID, "token_prefix": tokenPrefix,
		"authenticated_by": authKind, "revoked_previous": revokedCount,
	})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO audit_events (tenant_id, action, actor_type, connector_id, target_id, summary, metadata)
		VALUES ($1,$2,'operator',$3,$4,$5,$6)`,
		tenantID, action, connectorID, credentialID, action, metadata)
	return err
}
