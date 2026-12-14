# 变更记录

> 本文件记录值得让部署者知道的阶段性变更，格式参考 [Keep a Changelog](https://keepachangelog.com/)。
> 具体部署版本请以镜像 tag、`deploy/release/migrations.txt` 与提交历史为准，更细的提交粒度用 `git log` 查看。

## [未发布]

（暂无）

## [0.4.5] - 2026-12-14

安全加固：空绑定凭证默认拒绝解析、Linux Helper 双重边界、Bootstrap Token 换发为可轮换的
Operator Credential；以及 MCP/CI 加固、UI 权限门槛与审计分页修复。本版本新增数据库迁移
116 / 117 / 118。

### 变更

- **空绑定 Credential 默认拒绝解析（安全）**：`ResolveCredentialValue` 现在只接受两类凭证——`bound`（`bindings` 非空，并校验 Integration 绑定、Connector、租户与 ACTIVE 状态）与 `tenant_wide`（`scope.tenant_wide` 必须是 JSON 布尔 `true`），两者皆无返回 `403 CREDENTIAL_UNBOUND`。新增需审批的 `credential.share` / `credential.unshare` 动作，共享与绑定互斥；`credential.bind` 重写 scope 时清除共享标记。迁移 `116_credential_tenant_wide.sql`。
- **Linux Helper 双重边界（安全）**：Helper 新增 `SO_PEERCRED` 校验（调用方 uid 必须是 `warden-linux`）与控制面 Ed25519 签名范围校验（签名、machine-id、10 分钟 TTL、目标 allowlist）。Connector 只转发签名清单，没有私钥，无法自行扩大范围。新增 `GET /downloads/linux-helper-public-key`，`install.sh` 把公钥固定到 root 只读的 `/etc/warden-linux/helper.pub`；Helper 缺公钥、账号或主机标识时拒绝启动。
- **Bootstrap Token 换发为可轮换的 Operator Credential（安全）**：新增 `operator_credentials` 表（迁移 117），token 只存 sha256 摘要，partial unique index 保证每个 pairing 同时最多一个 `ACTIVE` 凭证。`POST /api/v1/operator/pairings/{id}/credentials` 换发，bootstrap token 只能换发一次、之后永久退役；`DELETE /api/v1/connectors/{id}/operator-credentials/{credentialId}` 供租户管理员吊销，吊销后不恢复 bootstrap token。轮询端点 `GET /pairings/{id}`、`/ready`、`/deleted` 统一鉴权：`taskSigningKey` 只在兼容期随 bootstrap token 下发，换发后仅在换发响应里返回一次；轮询响应新增 `authenticatedBy` / `bootstrapRetired` / `credentialExpiresAt`；`/ready` 与 `/deleted` 状态不匹配返回 `409`。默认 TTL 30 天（`WARDEN_OPERATOR_CREDENTIAL_TTL`，1 小时～365 天）。
- **换发幂等重放窗口**：迁移 118。bootstrap 只能换发一次，客户端在收到响应后、写盘前崩溃会永久丢失凭证。换发时用控制面密钥加密暂存 token 明文，窗口默认 5 分钟（`WARDEN_OPERATOR_CREDENTIAL_REPLAY_WINDOW`，1 分钟～1 小时）；窗口内重试拿回同一张凭证（同一 `credentialId`、同一明文、同一 `taskSigningKey`，响应带 `replayed: true`）。三道闸门：凭证一旦被成功轮询即清除密文；窗口到期由换发端点惰性清除；首次换发只认该 pairing 的 bootstrap token，轮换只认 `rotated_from` 指向的那一张，更早被淘汰的凭证拿不到当前凭证。管理员吊销同样清除密文。
- **三端客户端接入换发**：新增 `server/internal/pairingclient` 收敛换发逻辑。Operator / Linux Connector / Host Connector 换发后持久化 `credentialToken`，并保留 bootstrap token 作为控制面回滚兜底；旧控制面返回 404/405 时继续用 bootstrap 轮询，不阻断滚动升级；主凭证遇 401/403 时用 bootstrap 回退一次（当前控制面下回退必然返回 `403 BOOTSTRAP_TOKEN_RETIRED`，不会掩盖管理员吊销）。Operator 侧 reconcile 所需密钥按「内存缓存 → 集群已有 Secret → 强制轮换换取」顺序找回。
- **发布流水线补齐 Gitee 发行版**：`publish.yml` 在创建 GitHub Release 后直接推送 tag 并创建 Gitee 发行版（复用 `scripts/publish-gitee-release.sh`），不再依赖 `GITHUB_TOKEN` 创建 Release 时不会触发的 `release` 事件；Gitee 同步失败不阻塞生产部署。
- **部署 workflow 修复模板注入**：`deploy.yml` / `publish.yml` 的版本号改为严格 `^vX.Y.Z$` 校验，并通过环境变量传给 shell，不再把 `workflow_dispatch` 输入插值进脚本正文。
- **部署迁移改为单事务**：`scripts/deploy-compose.sh` 对每个迁移文件使用 `psql -1`，失败整体回滚（自带 `BEGIN/COMMIT` 的迁移文件保持原样执行）；`MIGRATION_MODE=auto` 读不到上一版本发布清单时**中止**而非静默回退全量重放，避免误触发 106 撤销全部会话。
- **Remote MCP 限流按工具调用计数**：批量请求内每个写调用各消耗一个写配额（此前一个 POST 只计一次，可绕过写限流）；JSON-RPC batch 上限 20 条。
- **Remote MCP 写工具分类取自注册表**：改用工具 `readOnlyHint` 注解判定读写，未注册工具按写处理，新增写工具不会再被误判为读。
- **Remote MCP 强制要求公开 URL**：开启 `WARDEN_MCP_ENABLED=true` 时必须设置 `WARDEN_PUBLIC_CONTROL_URL`，否则控制面启动失败；审批链接不再从请求 `Host` / `X-Forwarded-Proto` 推导。
- **拓扑接口权限门槛收紧**：`GET /api/v1/topology` 由 `warden:resources:read` 提升为租户管理员（`RequireTenantAdmin`），与 `/connectors`、`/policy-rules` 及前端导航声明一致。此前普通项目成员可拿到全租户连接器与中间件清单（含 endpoint）。
- **弹窗统一走 portal**：新增 `ModalLayer` 组件，`createPortal` 到 `document.body`，统一处理 Esc 关闭、初始焦点移入与 Tab 焦点环绕；修复弹窗被侧边栏遮挡、遮罩点击无效、修改密码弹窗无法按 Esc 关闭的问题。
- **审计页支持加载更早**：`AuditPage` 由固定取前 200 条改为 offset 追加式分页，标题显示已加载条数；切换筛选条件时重置回第一页。
- **前端路由守卫与导航声明对齐**：路由按侧边栏同一份能力表动态校验，被隐藏的菜单项无法通过直接输入 URL 访问（详情路由继承列表页门槛）。
- **移除反向同步脚本**：删除 `scripts/sync-github.sh` 与 `make sync-github`。GitHub `master` 是受保护分支（要求 `server` / `web` 检查且对管理员强制），直推快照必然被拒；合入统一走 GitHub PR，Gitee 由 `sync-gitee.yml` 自动镜像。反向同步如确需人工处理，按 CONTRIBUTING 的说明手工推分支开 PR。

### 升级注意

- 本版本包含迁移 116 / 117 / 118（已登记在 `deploy/release/migrations.txt`）。117 / 118 只建表加列，**不改变现网行为**；未换发的 pairing 仍走 bootstrap token 轮询、`taskSigningKey` 照旧下发。
- 换发只会在**客户端升级之后**发生：控制面升级并跑完迁移后，目标端升级到本版本客户端并重启才会首次换发。一旦某个 pairing 完成换发，其 bootstrap token 永久退役，旧客户端轮询会收到 `403 BOOTSTRAP_TOKEN_RETIRED`。发布顺序必须是「控制面 → 客户端」。
- 回滚控制面到无换发端点的版本时，客户端靠保留的 bootstrap token 自动回退继续工作，但完整恢复需要重新配对。
- Linux Helper 升级后必须重新执行 `install.sh`（或手动安装 `/etc/warden-linux/helper.pub`），否则 Helper 因缺公钥拒绝启动。
- 吊销 Operator Credential 后目标端没有可用凭证确认删除清理，需由管理员走 `ForceArchiveConnector` 兜底。
- 升级本版本前，若生产已开启 Remote MCP（`WARDEN_MCP_ENABLED=true`），必须确认 `WARDEN_PUBLIC_CONTROL_URL` 已配置，否则控制面会在启动时退出。
- 部署脚本变更需重新安装到部署机（`sudo install -m 755 scripts/deploy-compose.sh /usr/local/bin/warden-deploy`），或依赖部署脚本自更新逻辑从新版本镜像获取。
- 拓扑接口门槛提升后，非租户管理员的自动化调用会收到 403；如确需读取拓扑，请改用租户管理员身份。

### 已知限制

- 轮换由客户端本地持久化的 `credentialExpiresAt` 驱动，不读取轮询响应里的 `credentialExpiresAt`；在服务端侧缩短某个凭证的 `expires_at` 不会触发目标端提前轮换。
- 重放窗口默认 5 分钟：客户端崩溃后超过窗口才重启，凭证仍会丢失、只能重新配对。窗口只覆盖进程重启，不承担长期续期。
- Nonce 去重仍是进程内实现，多副本部署前需要补跨实例去重。

## [0.4.4] - 2026-12-02

Agent 标准协议接入：MCP stdio 适配器（P1 只读 + P2 写闭环）与 Remote MCP（P3）；
发布/部署脚本自更新与 Gitee tag/发行版自动同步。本版本无新增数据库迁移。

### 变更

- **MCP stdio 适配器（P1+P2）**：新增 `server/cmd/warden-mcp` 与 `server/internal/mcp`，提供资源/动作发现、执行查询/有界等待，以及 **默认关闭** 的可选写工具 `request_action` / `cancel_execution`；写工具仍受 Scope、策略与人工审批约束，返回 Admin Web 审批链接；写请求带幂等键与 `externalContext.source=mcp`，无 approve/reject 工具。`make server-build` 产出 `server/bin/warden-mcp`。
- **Remote MCP（P3）**：控制面新增可选 `POST /api/v1/mcp`（Streamable HTTP，JSON 单请求/batch），Bearer Agent Key、无状态、按 Principal 限流、复用同一套工具与 Scope 校验；`WARDEN_MCP_ENABLED=true` 才注册，默认关闭；当前无 OAuth/SSE/notifications。
- **部署脚本自更新**：维护者发布流水线新增内部 `warden-deploy` 小镜像（`scripts/Dockerfile.deployer`），只承载部署脚本，**不进入服务镜像、不影响自行构建镜像的开源使用者**；`warden-deploy` 拉取该版本镜像后校验并原子替换宿主安装副本、重载执行，后续脚本变更不再需要人工 SSH 安装（首次引导版本仍需人工安装一次）。
- **Gitee 自动同步**：master 前进后由 `sync-gitee.yml` 自动快进同步；GitHub Release 发布后推送对应 tag 并创建 Gitee 发行版（正文一致，不搬附件）；只做普通 push、绝不 force；仅上游仓库执行，fork 跳过；需要 `GITEE_USERNAME` / `GITEE_TOKEN` Secrets。

### 部署注意

- 本版本无新增数据库迁移；发布迁移清单仍覆盖至 `114_audit_events_append_only.sql`。
- 自更新只在通过 `/usr/local/bin/warden-deploy` 以 root 调用时生效；首次启用自更新需人工安装一次引导版本，之后脚本随内部 `warden-deploy` 镜像更新。
- MCP stdio 是本地二进制，不进入控制面镜像；按 [docs/mcp.md](docs/mcp.md) §9.1 构建。Remote MCP 需显式 `WARDEN_MCP_ENABLED=true`，生产建议配置 `WARDEN_PUBLIC_CONTROL_URL` 以保证回环 API 与审批链接正确；写工具统一默认关闭，需 `WARDEN_MCP_ALLOW_WRITES=true` 且 Key 具备写 Scope。
- 未配置 Gitee Secrets 时同步 workflow 打印 warning 并跳过；配置后可用 `workflow_dispatch` 手动验证。镜像发布与生产部署 workflow 也只在上游仓库执行。

## [0.4.3] - 2026-11-25

组织拓扑重构为「执行通道 → 中间件 → 资源分组 → 动作」三层图；策略时长上限与审计
append-only 下沉到数据库层；镜像发布与生产部署迁移到 GitHub Actions，并补齐自动迁移、
GitHub Release 与前端静态产物发布。

### 安全

- **策略时长上限真正生效**：Rego/OPA 决策中的 `max_duration_seconds` 此前只被校验、未被消费，Grant 有效期实际只取动作目录的 `timeout_seconds`，导致策略给出的更短上限被静默忽略。现在创建执行与审批通过两条签发路径均取两者较小值，并把生效上限写入 `policy_decisions.opa_output.effective_grant_ttl_seconds` 便于审计。
- **审计事件 append-only 下沉到数据库层**：迁移 `114_audit_events_append_only.sql` 撤销 `warden_app` / `warden_privileged` 对 `audit_events` 的 UPDATE/DELETE 权限（owner/superuser 保留，历史迁移仍可重放）；`deploy/db/roles.sql` 同步收紧，重放授权脚本不会把权限加回来。

### 变更

- **组织拓扑重构**：拓扑页改为「执行通道 → 中间件 → 资源分组 → 动作」分层图，后端新增 `GET /api/v1/topology` 嵌套树接口（按 connector / integration / resource type 聚合，附资源样本与可用动作），替换原一层平铺画布；节点附实体徽章与执行信号。
- **镜像发布迁移到 GitHub Actions**：tag 触发构建 control / web / operator / connector 四镜像并推 ACR（version + latest），镜像全部成功后在 `publish.yml` 内自动创建 GitHub Release，正文取本文件对应版本小节。
- **生产部署流水线**：tag 发布成功后自动触发自托管 runner 部署（`production` 环境人工审批），切换 `WARDEN_VERSION`、探活、从 `warden-web` 镜像同步宿主机前端静态产物，失败自动回滚；手动重发/回滚用 `workflow_dispatch`。
- **自动部署补齐数据库迁移**：`scripts/deploy-compose.sh` 在切换镜像前从新版本控制面镜像读取发布迁移清单，与上一版本做差量，先 `pg_dump -Fc` 备份再逐条应用（`ON_ERROR_STOP=1`，失败即终止且不切镜像）。默认 `MIGRATION_MODE=auto`；可设 `all` 全量重放或 `skip` 交给外部系统。已应用迁移不会随镜像自动回滚，回滚需按 `BACKUP_DIR/db-*.dump` 人工恢复。

### 修复

- 组织切换器只展示 ACTIVE 组织，并清理残留的 observed tenant，避免 `/auth/me` 被 `TENANT_DISABLED` 卡住。
- `sync-gitee` 识别 Gitee 保护分支拦截，复核远程分支未前进后明确报错，避免误报同步成功。

### 文档

- 修正 `SECURITY.md` 的发布状态与 RLS 现状描述；`docs/architecture.md` 同步移除「尚无统一 RLS」的过期表述；补充 `GET /api/v1/topology` 接口与发布/部署流程说明。
- 新增 [MCP 接入设计](docs/mcp.md)：首期 stdio 只读适配器、写工具默认关闭、审批仍由 Admin Web 完成；MCP 尚未实现。

### 部署注意

- 存量库升级需按 `deploy/release/migrations.txt` 执行新增的 `114_audit_events_append_only.sql`（自动部署会差量执行）；执行后应用角色不能再改写审计历史，owner 迁移角色不受影响。
- 拓扑重构同时改动后端与前端：必须使用同一版本的 `warden` / `warden-web` 镜像，单独替换前端会因缺少 `GET /api/v1/topology` 路由而 404。
- 部署机的 `/usr/local/bin/warden-deploy` 是脚本副本，须重新执行 `sudo install -m 755 scripts/deploy-compose.sh /usr/local/bin/warden-deploy` 才能用上自动迁移；数据库目标可用 `PG_SERVICE` / `PG_USER` / `PG_DB` 覆盖。
- Compose 示例、Helm Chart 与演示镜像默认版本已升到 `v0.4.3`；Chart 版本为 `0.7.2`。

## [0.4.2] - 2026-11-23

生产加固版本：数据库行级安全（RLS）落地、任务分发令牌哈希化、可观测性与错误语义修复、
钉钉审批链路自愈，以及 ACR 免构建部署与一键演示。

### 安全

- **RLS 行级安全落地**：数据库角色拆分 `warden_app`（运行时，受 RLS 约束）/ `warden_privileged`
  （合法跨租户旁路，BYPASSRLS）；连接池按上下文注入 `app.tenant_id`，首批高风险表与其余租户表
  全部启用行级安全（迁移 `109_rls_first_batch.sql`、`110_rls_second_batch.sql`），
  空租户 fail-closed；同步修复应用层跨租户写漏洞与租户默认值缺失。
- **dispatch_token 哈希落库**：任务分发令牌明文仅一次性下发给 Connector，数据库只存
  sha256 哈希（迁移 `112_dispatch_token_hash.sql`），防止库只读者回放令牌伪造执行结果；
  同步移除 `WARDEN_ENABLE_LEGACY_DISPATCH_RESULT` 旧兼容路径。
- **RLS 运行时探针**：启动断言主池角色受 RLS 约束且特权 DSN 已配，配置漂移即拒绝启动
  （不再静默失效）。
- **admin API key 审计溯源**：break-glass key 认证标记 `auth_source=admin_api_key`、
  登录会话标 `admin_session`，审计可区分来源。

### 修复

- 执行取消诚实语义：对已派发/终态执行返回 409，不再伪成功；同时移除死表
  `execution_attempts` 与无消费者的 Outbox（迁移 `111_drop_execution_attempts_outbox.sql`）。
- Heartbeat 不再把停用/隔离态自动复活为 `ACTIVE`。
- 幂等键并发冲突由 500 改为幂等返回 200。
- 审批通知并发限流，避免批次风暴派生无界 goroutine。
- 任务签名密钥在 claim 前取齐校验，避免签名失败留下孤儿任务。
- 资源同步部分失败时跳过 orphan，避免误删仍在的资源。
- 请求日志补状态码与 `X-Request-ID`，多租户排障可串联。
- 前端 4 处数据加载失败不再静默吞成空态。
- 审计动作枚举漏配：补 `network_connector.provisioned`（迁移 `113_network_connector_provisioned_audit.sql`），
  并加静态校验测试确保新增审计动作都在枚举内。
- 钉钉卡片流连接失败 5 秒退避自动重连，避免一次网络抖动后审批回调永久失联。
- 删除死方法 `ExecutionRepo.UpdateStatus`，死枚举加预留标注。

### 变更

- 前端公示卫生：执行状态改 union 枚举、终态时长口径统一、移除中文控制流键、心跳魔数命名化。
- **部署免构建**：镜像改由 Gitee Go「镜像发布（ACR）」流水线构建控制面 / 管理端 / operator /
  connector 四个镜像并推阿里云 ACR 公开仓库；生产 Compose 与 Helm 默认从 ACR 拉取，
  服务器不再 `docker build`。
- 新增 `make demo` 一键本地演示（ACR 公开镜像 + 预置数据，免构建）、
  `make sync-github` 快照同步与 `make init-prod-secrets` 生产密钥初始化。
- README 首屏重写：禁令置顶、快速体验、curl 示例与方案对比表。

### 已知限制

- 登录限流为单实例内存态，多副本需共享存储。
- child / 绑定表无 `tenant_id`，RLS 未覆盖，依赖应用层鉴权与父表隔离。
- 在途配额校验存在 TOCTOU（护栏非精确）。
- 迁移 `106` 第 8 步无条件撤销会话，`migrate-release` 每次重放都会全站登出。
- 执行列表项目过滤仍在 Go 层分块扫描（SQL 下推列入后续设计）。

### 部署注意

- 发布迁移清单覆盖至 `113_network_connector_provisioned_audit.sql`；从 0.4.0 升级必须按
  `deploy/release/migrations.txt` 执行（`make migrate-release`），不要重放 001–034（不幂等，仅限全新空库）。
- RLS 依赖数据库角色拆分：升级前执行 `make init-prod-secrets` / `make init-db-roles`，
  并配置 `WARDEN_PRIVILEGED_DATABASE_URL_FILE`（特权旁路），否则启动探针会拒绝启动。
- 镜像统一指向 `registry.cn-hangzhou.aliyuncs.com/warden-stable/*:v0.4.2`（公开、匿名可拉取）。

## [0.4.0] - 2026-11-19

首个正式版本：多租户身份与授权闭环、钉钉租户级群隔离、
工程化护栏（CI / 测试 / 迁移工具）与一轮全面的质量加固。

### 新增

- **企业 OIDC / SSO**：授权码流 + PKCE S256、state/nonce 校验、联邦身份自动建档（稳定内部标识 + IdP 展示名 / 邮箱 / 头像）、RP-initiated logout。未配置 `WARDEN_OIDC_ISSUER` 时行为与旧版完全一致。
- **账号与权限**：`GET /api/v1/accounts`、`PUT /api/v1/accounts/{id}/role`；普通账号管理入口只能指派 `user` / `tenant_admin`，内置应急超管不可改，每个租户至少保留一个租户管理员。变更与审计同事务，立即撤销目标会话；非内置 `platform_admin` 的 JWT 兼容识别仍作为已知限制保留。
- **身份与组织闭环**：SSO 邮箱域名路由、`unaffiliated` 待分配状态、管理员分配、邀请与接受、账号移出/恢复及组织视野切换。
- **AI 只读助手**：`POST /api/v1/ai/chat` 使用 OpenAI 兼容模型和 SSE 流式回答；资源、执行、审计三个只读工具继承当前身份的权限与数据范围，不创建业务 Execution 或变更资源。
- **统一权限模型**：角色 / Scope / `capabilities` 集中在 `server/internal/control/authorization.go`；`/auth/me` 下发能力清单，后端守卫与前端菜单读同一份名单；平台级接口增加 `RequirePlatformTenant`。
- **文档体系**：按教程 / 操作指南 / 参考 / 解释四类重构，根 `README.md` 改为门户，新增 [docs/README.md](docs/README.md) 文档地图及 8 篇专题文档。
- **工程化护栏**：最小 CI（`.github/workflows/ci.yml`，含 PostgreSQL service 常跑 DB 门控集成测试）；前端 vitest 纯逻辑单测进 `make verify` 与 CI；`make migrate` / `make migrate-release` 收敛手工 psql 循环；生产编排脱敏示例 `deploy/docker-compose.prod.example.yaml` + `deploy/nginx.prod.example.conf`。
- **演示数据工具**：`scripts/demo/seed_demo_data.py` 加 `--confirm-demo-environment` 生产护栏，`--reset` 按外键依赖完整清灌；演示通道能力名对齐真实连接器注册清单（可用动作 0 → 47）；`keepalive.sh` 心跳保活（生产建议托管为 systemd 服务）。

### 修复

- 首次 SSO 登录建档 500：`ProvisionIdentity` 中 `json.Marshal` 覆盖 `pgx.ErrNoRows` 导致空 UUID。
- IdP 的 userinfo 空实现把 id_token 的 `sub` 覆盖为空：Warden 侧对空 subject 返回 `OIDC_INVALID_SUBJECT`，避免所有用户被合并成同一身份。
- `localhost` / `127.0.0.1` 混用导致 state Cookie 丢失：登录与登出改用服务端下发的规范绝对 URL；失败回调不再提前清除 Cookie，可重试。
- 顶栏显示 `federated:<hash>`：改为优先展示 `display_name` / 邮箱 / 头像，内部标识仅用于登录与审计。
- 角色变更审计静默丢失：`audit_events.action` 是 PostgreSQL 枚举，补 `097_account_role_audit.sql` 迁移并登记发布清单。
- 钉钉审批多租户断裂与跨租户泄漏：钉钉链路原先使用空租户上下文，多租户化后免登/列表/决策全部失效、审计落空租户。现改为租户级群隔离——应用凭据部署级共享（与 OIDC 单 IdP 同构），每租户在渠道设置绑定自己的审批群（迁移 `107_dingtalk_tenant_group.sql`，一群一租户部分唯一索引）；酷应用按群解析租户并冻结进会话，卡片回调按请求锚定租户且校验回调群匹配，卡片投递只进请求租户的群，legacy Webhook 仅承载 platform 租户内容。未绑群租户明确返回 `DINGTALK_GROUP_NOT_BOUND`；无租户 claim 的旧钉钉会话失效需重登。
- env-only 部署未设置 `WARDEN_ADMIN_USERNAME` 时回退内置 `admin`，避免旧部署升级后因新增必填项无法启动；管理员密码仍为必需项。
- 列表完整性与错误语义：7 处 List 补齐 `rows.Err()`（审计/审批列表不再静默截断）；GetExecution/CancelExecution 区分 DB 错误（500）与不存在（404）并对齐执行视野三级阶梯；过期审批 worker 区分竞态与真实错误并记日志；内部错误（pgx/文件系统路径）不再直返客户端；OIDC 回调 error 参数截断清洗。
- 前端健壮性：ErrorBoundary（chunk 加载失败/渲染异常不再整站白屏）；Toast 错误不再显示成功图标（aria-live 播报）；字体自托管（私有化部署不依赖 Google Fonts，CSP 同步收紧）；执行状态逻辑改键原始枚举（未知状态可见，不再伪装排队中）。
- 内部品牌 Multica 残留清零（外部身份元数据改 `external_*` 通用键，旧键回退兼容）。

### 变更

- **破坏性：内部标识符统一为 warden 体系（迁移 106）**。权限 scope、API Key 前缀、Connector capability、资源标签、Cookie 与 Rego 包名统一为 warden 命名。旧格式明文 Key 解析层不再接受，存量旧 Key 统一吊销需重新签发；全部会话撤销，所有用户需重新登录。全新安装经 002–105 已直接产出 warden 标识符，106 为空操作。
- 生产 `WARDEN_OIDC_DEFAULT_ROLE` 保持 `user`；配置 `platform_admin` 会让服务启动失败。普通账号管理入口只开放 `user` / `tenant_admin` 指派；非内置 `platform_admin` 的 JWT 兼容识别尚需后续收敛。
- 未唯一匹配邮箱域名的新 SSO 身份默认进入 `unaffiliated`，不再自动落入 `platform`；只有显式配置 `WARDEN_OIDC_DEFAULT_TENANT_ID` 才启用默认租户兜底。
- 普通配置、外部凭据与内部密钥分三层管理：`config.yaml` + `.env` + `var/warden/secrets.json`，内部密钥由显式初始化命令生成。
- 前端菜单、路由守卫与顶栏不再按 `is_platform_admin` / 角色名判断，统一使用 `canUser(user, scope)` 消费 `capabilities`。
- 生产部署的 IdP 升级为支持 OIDC 发现、JWKS 与 RP client 注册的版本；RP 回调与登出回跳地址改为规范 HTTPS 绝对地址。
- 前端数据加载全站迁移 `useApiQuery`（防抖 / 请求序号守卫 / 稳定空引用），react-hooks 五条规则升为 error 门禁；列表 enrichment 与项目过滤 N+1 批量化；列表分页统一 limit/offset（执行列表过滤后分页不再缩水）；Outbox 死代码清除（写入钩子保留，投递未实现）。
- 迁移 `108_foreign_key_indexes.sql` 补齐 11 个外键列索引；依赖卫生（移除未用 clsx、vite 归 devDependencies、删 bun.lock、babel 7/8 peer 冲突根修）。

### 已知限制

- 执行列表的项目过滤在 Go 层分块扫描（分页语义正确，大偏移量会重复扫描）；SQL 下推属授权可见性语义重写，列入后续设计项。
- 静态 Admin API Key 不支持在线轮换；无行级安全（RLS）；非内置 `platform_admin` 的 JWT 兼容识别待收敛。详见 [SECURITY.md](SECURITY.md)。
- Outbox 仅有事务写入钩子，Publisher/消费者未实现（默认关闭）。

### 部署注意

- 发布迁移清单当前覆盖至 `108_foreign_key_indexes.sql`。从旧版升级必须按 `deploy/release/migrations.txt` 执行发布迁移（或 `make migrate-release`），包括账号角色审计、单超管数据迁移、待分配身份、邀请、AI 会话表、内部标识符统一（106）、钉钉租户群绑定列与外键补索引；不要绕过发布流程直接在已有数据库上重放全部历史迁移（001–034 不幂等，仅限全新空库 `make migrate`）。执行 106 前务必备份：旧 Key 吊销与会话撤销不可逆，Agent 需换发新 Key。启用钉钉审批的部署升级后需为各业务租户绑定审批群（platform 租户沿用部署级群配置）。
- 角色变更后目标账号被强制重新登录；JWT 里的 scopes 是登录时冻结的，刷新页面不会生效。
- 升级前先做数据库备份，并保留上一版镜像 ID、前端 `dist` 与 IdP 侧密钥。流程见 [日常运维](docs/guides.md#operations)。
- Helm Chart 默认镜像为占位值（`ghcr.io/your-org/...`），部署前必须 `--set` 为自建镜像或按 [接入指南](docs/guides.md#onboarding) 构建；`controlPlaneURL` 与镜像仓库均有必填校验。
