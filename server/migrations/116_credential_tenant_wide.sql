-- 空绑定 Credential 不再等价于「同租户任意 Connector 可读」。
--
-- 修复前：ResolveCredentialValue 只在 bindings 非空时才校验绑定关系，bindings
-- 为空的凭据会被同租户内任意 ACTIVE Connector 用「凭据名」直接读走明文，一个
-- Connector 失陷即可遍历整租户的未绑定凭据集合。
--
-- 修复后：空绑定默认拒绝（CREDENTIAL_UNBOUND）。要恢复租户级共享，必须由管理员
-- 通过需要审批的 credential.share 动作显式写入 scope.tenant_wide=true；该标记与
-- 用途绑定互斥，并单独审计（credential.shared / credential.unshared，解析审计里
-- 带 binding_mode=tenant_wide）。
--
-- 幂等：发布流水线会重跑清单中的全部迁移。

-- 1) 审计动作新值（与 064 同 pattern；同一事务内只声明不使用）
ALTER TYPE audit_action ADD VALUE IF NOT EXISTS 'credential.shared';
ALTER TYPE audit_action ADD VALUE IF NOT EXISTS 'credential.unshared';

-- 2) 显式共享开关动作。share 放大暴露面，定为 critical；unshare 收回权限，high。
--    executor_type 必须显式为 control_plane：067 只对当时已存在的 credential.*
--    做过一次 UPDATE，新动作不会再被它覆盖。
--    tenant_id 必须是 platform：动作查询按 (tenant_id='platform' OR tenant_id=$当前租户)
--    过滤，088 的归一化发生在本迁移之前，不会再修正这里插入的行。
INSERT INTO action_definitions
    (name, version, display_name, description, resource_type, risk_level, execution_mode, executor_type, parameter_schema, timeout_seconds, tenant_id)
VALUES
    ('credential.share', 1, '开启租户级共享', '显式标记凭据为租户级共享：同租户内任意 ACTIVE Connector 均可解析该凭据。凭据必须没有任何用途绑定，且需输入与凭据名完全一致的 confirmName。', 'credential', 'critical', 'SYNCHRONOUS', 'control_plane',
     '{"type":"object","required":["confirmName"],"properties":{"confirmName":{"type":"string","minLength":1,"maxLength":253}},"additionalProperties":false}', 60, 'platform'),
    ('credential.unshare', 1, '关闭租户级共享', '撤销凭据的租户级共享标记。撤销后，未绑定任何集成的凭据将拒绝一切 Connector 解析。', 'credential', 'high', 'SYNCHRONOUS', 'control_plane',
     '{"type":"object","required":["confirmName"],"properties":{"confirmName":{"type":"string","minLength":1,"maxLength":253}},"additionalProperties":false}', 60, 'platform')
ON CONFLICT (name, version) DO UPDATE SET
    display_name=EXCLUDED.display_name,
    description=EXCLUDED.description,
    resource_type=EXCLUDED.resource_type,
    risk_level=EXCLUDED.risk_level,
    execution_mode=EXCLUDED.execution_mode,
    executor_type=EXCLUDED.executor_type,
    parameter_schema=EXCLUDED.parameter_schema,
    timeout_seconds=EXCLUDED.timeout_seconds,
    tenant_id=EXCLUDED.tenant_id;
