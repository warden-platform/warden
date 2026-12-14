-- Bootstrap Token 不再是长期凭证：换发为独立、可轮换、可过期的 Operator Credential。
--
-- 修复前：GetOperatorPairing 在 CONFIRMED/READY/DELETE_REQUESTED 下每次轮询都返回
-- taskSigningKey 明文。K8s Operator 每 30s 轮询、Linux Connector 每 1s 轮询，token
-- 分别长期存放在 K8s Secret 与 /var/lib/warden-linux/state.json，且配对的 expires_at
-- 早已过期仍持续返回密钥——一个长期静态凭证即可反复读取 Connector 任务签名密钥。
--
-- 修复后：bootstrap token 只用于「首次配对 + 一次性换发」。换发成功后
-- cluster_pairings.bootstrap_exchanged_at 置位，bootstrap token 不能再换发或吊销，
-- 后续轮换必须出示当前 ACTIVE 的 Operator Credential。
--
-- 本迁移只建表与标记列，不改变轮询行为（poll 仍在兼容期继续接受 bootstrap token，
-- 由后续改动收敛），因此对现网 READY 配对零影响。
--
-- 无 tenant_id：与 cluster_pairings 一致，不适用 RLS（见 110 的豁免说明），
-- 隔离靠 pairing_id 外键与 pairing 自身的 token 鉴权。
--
-- 幂等：发布流水线会重跑清单中的全部迁移。

-- 1) 审计动作新值（与 064/116 同 pattern；同一事务内只声明不使用）
ALTER TYPE audit_action ADD VALUE IF NOT EXISTS 'operator_credential.issued';
ALTER TYPE audit_action ADD VALUE IF NOT EXISTS 'operator_credential.revoked';

-- 2) 换发标记。置位后 bootstrap token 退役，换发/轮换只能凭 Operator Credential。
ALTER TABLE cluster_pairings
    ADD COLUMN IF NOT EXISTS bootstrap_exchanged_at TIMESTAMPTZ;

-- 3) Operator Credential 本体。
--    token 只存 sha256 十六进制摘要，明文仅在换发响应里返回一次。
--    token_prefix 仅用于审计与界面展示，不可用于认证。
CREATE TABLE IF NOT EXISTS operator_credentials (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    pairing_id    UUID NOT NULL REFERENCES cluster_pairings(id) ON DELETE CASCADE,
    token_hash    VARCHAR(64) NOT NULL UNIQUE,
    token_prefix  VARCHAR(32) NOT NULL DEFAULT '',
    status        VARCHAR(20) NOT NULL DEFAULT 'ACTIVE'
                  CHECK (status IN ('ACTIVE', 'REVOKED')),
    issued_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    last_used_at  TIMESTAMPTZ,
    revoked_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 同一 pairing 同时只允许一个 ACTIVE 凭证：轮换在同一事务内先吊销旧的再插入新的，
-- 部分唯一索引把「并发换发产生两个 ACTIVE」挡在数据库层。
CREATE UNIQUE INDEX IF NOT EXISTS idx_operator_credentials_active
    ON operator_credentials (pairing_id) WHERE status = 'ACTIVE';

CREATE INDEX IF NOT EXISTS idx_operator_credentials_pairing
    ON operator_credentials (pairing_id, issued_at DESC);
