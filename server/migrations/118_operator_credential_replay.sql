-- 换发端点的幂等重放窗口。
--
-- 修复前：bootstrap token 只能换发一次，客户端在「收到换发响应」与「把凭证写盘」
-- 之间崩溃（或写盘失败）就永久失去凭证——控制面已退役 bootstrap，轮询端点只认
-- Operator Credential，配对只能作废重做。
--
-- 修复后：换发时把 token 明文用控制面密钥加密暂存，并设一个很短的 replay_until。
-- 客户端用同一个 token 在窗口内重试，拿回同一张凭证（同一 credentialId、同一
-- 明文、同一 taskSigningKey），而不是把上一张吊销掉。
--
-- 重放只在凭证「从未被使用过」时开放：
--   * 客户端一旦成功轮询，last_used_at 置位，密文立即清除；
--   * 窗口到期后由换发端点惰性清理密文；
--   * 管理员吊销时同样清除密文。
-- 因此重放不会成为「凭旧 token 反复读取凭证」的后门。
--
-- rotated_from 记录这次轮换吊销掉的上一张凭证：轮换后的重放只认这张凭证，
-- 更早的、已被后续轮换淘汰的凭证不能借重放拿到当前凭证。
--
-- 幂等：发布流水线会重跑清单中的全部迁移。

-- 1) 审计动作新值（与 064/116/117 同 pattern；同一事务内只声明不使用）
ALTER TYPE audit_action ADD VALUE IF NOT EXISTS 'operator_credential.replayed';

-- 2) 重放所需的列。存量行 token_ciphertext 为 NULL，天然不可重放。
ALTER TABLE operator_credentials
    ADD COLUMN IF NOT EXISTS token_ciphertext BYTEA,
    ADD COLUMN IF NOT EXISTS replay_until     TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS issued_by        VARCHAR(20) NOT NULL DEFAULT 'operator_credential',
    ADD COLUMN IF NOT EXISTS rotated_from     UUID REFERENCES operator_credentials(id) ON DELETE SET NULL;

-- 3) 惰性清理用的部分索引：只索引还留着密文的行，体积随窗口滚动保持极小。
CREATE INDEX IF NOT EXISTS idx_operator_credentials_replay
    ON operator_credentials (replay_until) WHERE token_ciphertext IS NOT NULL;
