package postgres

import (
	"context"
	"os"
	"testing"

	"gitee.com/warden-platform/warden/server/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ClaimTasks 是 Connector 领取排队任务的唯一入口。授权在请求创建与审批时已经校验，
// 但派发时刻必须重新确认授权依据仍然成立：否则管理员撤销权限之后，已经排队的任务
// 仍会被派发出去，撤销动作就不是真正的边界。
//
// 这里的用例分两类，缺一不可：
//   - 拒绝类：Integration 被禁用、项目成员资格被撤销、资源项目范围被收回；
//   - 豁免类：成员强制关闭、tenant_admin、原生资源、acting_project_id 为空。
//
// 豁免类同样重要：这些校验是 fail-closed，条件写错会直接让全站执行派发瘫痪。

type claimAuthFixture struct {
	tenant      string
	principalID string
	connectorID string
	resourceID  string
	grantID     string
	executionID string
}

func claimAuthPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("WARDEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("WARDEN_TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool, context.Background()
}

// newClaimAuthTenant 建立独立租户并注册兜底清理。必须先于 fixture 调用，
// 这样 t.Cleanup 的 LIFO 顺序能保证 fixture 自己的记录先删、租户最后删。
func newClaimAuthTenant(t *testing.T, pool *pgxpool.Pool, slug string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tenants(slug,name,status,settings) VALUES ($1,$1,'ACTIVE','{}') ON CONFLICT (slug) DO NOTHING`, slug); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE slug=$1`, slug)
	})
}

// seedClaimAuthFixture 构造一条可通过 ClaimTasks 的完整链路：
// principal(ACTIVE) → connector(ACTIVE) → resource(ACTIVE) → grant(ACTIVE) → execution(QUEUED)。
// grant 的 max_uses=1，一次领取即消耗，因此每个用例都要用独立 fixture。
//
// 本函数不触碰租户 settings：projectMembershipEnforcement 由测试函数显式控制，
// 否则后创建的 fixture 会把先前开启的强制开关重置掉，让断言在错误前提下通过。
func seedClaimAuthFixture(t *testing.T, pool *pgxpool.Pool, tenant, trace string) claimAuthFixture {
	t.Helper()
	ctx := context.Background()
	f := claimAuthFixture{tenant: tenant}

	if err := pool.QueryRow(ctx,
		`INSERT INTO principals(kind,name,status,tenant_id,metadata) VALUES ('user',$1,'ACTIVE',$2,'{}') RETURNING id`,
		"p-"+trace, tenant).Scan(&f.principalID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO connectors(name,connector_type,status,environment,version,capabilities,tenant_id)
		 VALUES ($1,'kubernetes','ACTIVE','testing','1.0.0','[]'::jsonb,$2) RETURNING id`,
		"c-"+trace, tenant).Scan(&f.connectorID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO resources(resource_type,external_id,name,connector_id,status,tenant_id,project_scope_mode)
		 VALUES ('deployment',$1,$2,$3,'ACTIVE',$4,'ALL_PROJECTS') RETURNING id`,
		"ext-"+trace, "r-"+trace, f.connectorID, tenant).Scan(&f.resourceID); err != nil {
		t.Fatal(err)
	}
	var actionID string
	if err := pool.QueryRow(ctx, `SELECT id FROM action_definitions WHERE tenant_id='platform' LIMIT 1`).Scan(&actionID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO access_grants(tenant_id,principal_id,resource_scope,action_scope,parameter_hash,scope_hash,max_uses,expires_at,status)
		 VALUES ($1,$2,'{}','{}','h','sh',1,now()+interval '1 hour','ACTIVE') RETURNING id`,
		tenant, f.principalID).Scan(&f.grantID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO executions(tenant_id,principal_id,resource_id,action_id,parameters,parameter_hash,status,trace_id,connector_id,grant_id,executor_type,expires_at)
		 VALUES ($1,$2,$3,$4,'{}'::jsonb,'h','QUEUED',$5,$6,$7,'connector',now()+interval '1 hour') RETURNING id`,
		tenant, f.principalID, f.resourceID, actionID, trace, f.connectorID, f.grantID).Scan(&f.executionID); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM executions WHERE id=$1`, f.executionID)
		_, _ = pool.Exec(bg, `DELETE FROM access_grants WHERE id=$1`, f.grantID)
		_, _ = pool.Exec(bg, `DELETE FROM resource_project_bindings WHERE resource_id=$1`, f.resourceID)
		_, _ = pool.Exec(bg, `DELETE FROM project_memberships WHERE principal_id=$1`, f.principalID)
		_, _ = pool.Exec(bg, `DELETE FROM resources WHERE id=$1`, f.resourceID)
		_, _ = pool.Exec(bg, `DELETE FROM integrations WHERE connector_id=$1`, f.connectorID)
		_, _ = pool.Exec(bg, `DELETE FROM connectors WHERE id=$1`, f.connectorID)
		_, _ = pool.Exec(bg, `DELETE FROM principals WHERE id=$1`, f.principalID)
	})
	return f
}

// claim 返回本次领取到的任务数。
func (f claimAuthFixture) claim(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	tasks, err := NewExecutionRepo(pool).ClaimTasks(domain.WithTenantID(context.Background(), f.tenant), f.connectorID, 10)
	if err != nil {
		t.Fatalf("ClaimTasks: %v", err)
	}
	return len(tasks)
}

// attachIntegration 给资源绑定一个指定状态的 Integration。
func (f claimAuthFixture) attachIntegration(t *testing.T, pool *pgxpool.Pool, trace, status string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	if err := pool.QueryRow(ctx,
		`INSERT INTO integrations(connector_id,protocol,name,endpoint,username,credential_ref,scope,status,tenant_id)
		 VALUES ($1,'jenkins',$2,$3,'admin','warden:tok','{}'::jsonb,$4,$5) RETURNING id`,
		f.connectorID, "ig-"+trace, "https://"+trace+".test", status, f.tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE resources SET integration_id=$1 WHERE id=$2`, id, f.resourceID); err != nil {
		t.Fatal(err)
	}
	return id
}

// attachProject 建立项目、把 execution 与 grant 的 acting_project_id 指向它，
// 并按给定角色与状态写入成员记录。
func (f claimAuthFixture) attachProject(t *testing.T, pool *pgxpool.Pool, trace, role, status string) string {
	t.Helper()
	ctx := context.Background()
	var projectID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO projects(name,tenant_id) VALUES ($1,$2) RETURNING id`, "proj-"+trace, f.tenant).Scan(&projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_memberships(tenant_id,project_id,principal_id,role,status) VALUES ($1,$2,$3,$4,$5)`,
		f.tenant, projectID, f.principalID, role, status); err != nil {
		t.Fatal(err)
	}
	// grant 与 execution 的 acting_project_id 必须一致，ClaimTasks 用
	// IS NOT DISTINCT FROM 比对两者。
	if _, err := pool.Exec(ctx, `UPDATE executions SET acting_project_id=$1 WHERE id=$2`, projectID, f.executionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE access_grants SET acting_project_id=$1 WHERE id=$2`, projectID, f.grantID); err != nil {
		t.Fatal(err)
	}
	return projectID
}

func enableMembershipEnforcement(t *testing.T, pool *pgxpool.Pool, tenant string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE tenants SET settings=jsonb_set(settings,'{projectMembershipEnforcement}','true'::jsonb,true) WHERE slug=$1`, tenant); err != nil {
		t.Fatal(err)
	}
}

// assertMembershipEnforcement 确认用例的前提确实成立。派发校验的成员资格分支
// 依赖这个开关，一旦前提被意外重置，断言会在错误条件下通过而掩盖真实缺陷。
func assertMembershipEnforcement(t *testing.T, pool *pgxpool.Pool, tenant string, want bool) {
	t.Helper()
	var got bool
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE((settings->>'projectMembershipEnforcement')::boolean,false) FROM tenants WHERE slug=$1`, tenant).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("projectMembershipEnforcement=%v, want %v", got, want)
	}
}

// --- 拒绝类 ---

func TestClaimTasksRejectsDisabledIntegration(t *testing.T) {
	pool, _ := claimAuthPool(t)
	const tenant = "claim-auth-ig"
	newClaimAuthTenant(t, pool, tenant)

	// 基线：Integration 处于 ACTIVE 时任务可以正常派发。
	ok := seedClaimAuthFixture(t, pool, tenant, "ig-ok")
	ok.attachIntegration(t, pool, "ig-ok", "ACTIVE")
	if got := ok.claim(t, pool); got != 1 {
		t.Fatalf("ACTIVE integration claim=%d, want 1", got)
	}

	// Integration 被禁用后，同一条链路不得再派发。
	revoked := seedClaimAuthFixture(t, pool, tenant, "ig-disabled")
	integrationID := revoked.attachIntegration(t, pool, "ig-disabled", "ACTIVE")
	if _, err := pool.Exec(context.Background(), `UPDATE integrations SET status='DISABLED' WHERE id=$1`, integrationID); err != nil {
		t.Fatal(err)
	}
	if got := revoked.claim(t, pool); got != 0 {
		t.Fatalf("DISABLED integration claim=%d, want 0", got)
	}
}

func TestClaimTasksRejectsRevokedProjectMembership(t *testing.T) {
	pool, _ := claimAuthPool(t)
	const tenant = "claim-auth-pm"
	newClaimAuthTenant(t, pool, tenant)
	enableMembershipEnforcement(t, pool, tenant)
	assertMembershipEnforcement(t, pool, tenant, true)

	// 基线：有效 OPERATOR 成员可以派发。
	ok := seedClaimAuthFixture(t, pool, tenant, "pm-ok")
	ok.attachProject(t, pool, "pm-ok", "OPERATOR", "ACTIVE")
	if got := ok.claim(t, pool); got != 1 {
		t.Fatalf("ACTIVE membership claim=%d, want 1", got)
	}

	// 成员资格被停用后不得派发。
	revoked := seedClaimAuthFixture(t, pool, tenant, "pm-disabled")
	revoked.attachProject(t, pool, "pm-disabled", "OPERATOR", "DISABLED")
	if got := revoked.claim(t, pool); got != 0 {
		t.Fatalf("DISABLED membership claim=%d, want 0", got)
	}

	// VIEWER 角色不能发起执行，与 principalProjectAccess(execute=true) 一致。
	viewer := seedClaimAuthFixture(t, pool, tenant, "pm-viewer")
	viewer.attachProject(t, pool, "pm-viewer", "VIEWER", "ACTIVE")
	if got := viewer.claim(t, pool); got != 0 {
		t.Fatalf("VIEWER membership claim=%d, want 0", got)
	}

	// 完全没有成员记录同样不得派发。
	none := seedClaimAuthFixture(t, pool, tenant, "pm-none")
	none.attachProject(t, pool, "pm-none", "OPERATOR", "ACTIVE")
	if _, err := pool.Exec(context.Background(), `DELETE FROM project_memberships WHERE principal_id=$1`, none.principalID); err != nil {
		t.Fatal(err)
	}
	if got := none.claim(t, pool); got != 0 {
		t.Fatalf("missing membership claim=%d, want 0", got)
	}
}

func TestClaimTasksRejectsChangedResourceProjectScope(t *testing.T) {
	pool, ctx := claimAuthPool(t)
	const tenant = "claim-auth-scope"
	newClaimAuthTenant(t, pool, tenant)

	// 基线：资源显式开放给执行项目时可以派发。
	ok := seedClaimAuthFixture(t, pool, tenant, "scope-ok")
	okProject := ok.attachProject(t, pool, "scope-ok", "OPERATOR", "ACTIVE")
	if _, err := pool.Exec(ctx, `UPDATE resources SET project_scope_mode='SELECTED_PROJECTS' WHERE id=$1`, ok.resourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO resource_project_bindings(tenant_id,resource_id,project_id) VALUES ($1,$2,$3)`,
		tenant, ok.resourceID, okProject); err != nil {
		t.Fatal(err)
	}
	if got := ok.claim(t, pool); got != 1 {
		t.Fatalf("SELECTED_PROJECTS bound claim=%d, want 1", got)
	}

	// 资源改为 UNASSIGNED（不再开放给任何项目）后不得派发。
	unassigned := seedClaimAuthFixture(t, pool, tenant, "scope-unassigned")
	unassigned.attachProject(t, pool, "scope-unassigned", "OPERATOR", "ACTIVE")
	if _, err := pool.Exec(ctx, `UPDATE resources SET project_scope_mode='UNASSIGNED' WHERE id=$1`, unassigned.resourceID); err != nil {
		t.Fatal(err)
	}
	if got := unassigned.claim(t, pool); got != 0 {
		t.Fatalf("UNASSIGNED scope claim=%d, want 0", got)
	}

	// 资源仍为 SELECTED_PROJECTS，但执行项目已从绑定中移除后不得派发。
	removed := seedClaimAuthFixture(t, pool, tenant, "scope-removed")
	removedProject := removed.attachProject(t, pool, "scope-removed", "OPERATOR", "ACTIVE")
	if _, err := pool.Exec(ctx, `UPDATE resources SET project_scope_mode='SELECTED_PROJECTS' WHERE id=$1`, removed.resourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO resource_project_bindings(tenant_id,resource_id,project_id) VALUES ($1,$2,$3)`,
		tenant, removed.resourceID, removedProject); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM resource_project_bindings WHERE resource_id=$1 AND project_id=$2`,
		removed.resourceID, removedProject); err != nil {
		t.Fatal(err)
	}
	if got := removed.claim(t, pool); got != 0 {
		t.Fatalf("removed binding claim=%d, want 0", got)
	}
}

// --- 豁免类：防止 fail-closed 误杀正常任务 ---

func TestClaimTasksPreservesAuthorizedDispatch(t *testing.T) {
	pool, ctx := claimAuthPool(t)
	const tenant = "claim-auth-exempt"
	newClaimAuthTenant(t, pool, tenant)

	// 原生资源（无 Integration）不受 Integration 状态校验影响。
	native := seedClaimAuthFixture(t, pool, tenant, "exempt-native")
	if got := native.claim(t, pool); got != 1 {
		t.Fatalf("native resource claim=%d, want 1", got)
	}

	// 成员强制关闭时，不存在成员记录也不应阻止派发。
	assertMembershipEnforcement(t, pool, tenant, false)
	unenforced := seedClaimAuthFixture(t, pool, tenant, "exempt-unenforced")
	unenforced.attachProject(t, pool, "exempt-unenforced", "OPERATOR", "DISABLED")
	if got := unenforced.claim(t, pool); got != 1 {
		t.Fatalf("unenforced membership claim=%d, want 1", got)
	}

	// 开启成员强制后，tenant_admin 不需要成员记录即可派发。
	enableMembershipEnforcement(t, pool, tenant)
	assertMembershipEnforcement(t, pool, tenant, true)
	admin := seedClaimAuthFixture(t, pool, tenant, "exempt-admin")
	admin.attachProject(t, pool, "exempt-admin", "OPERATOR", "DISABLED")
	if _, err := pool.Exec(ctx, `UPDATE principals SET metadata='{"role":"tenant_admin"}'::jsonb WHERE id=$1`, admin.principalID); err != nil {
		t.Fatal(err)
	}
	if got := admin.claim(t, pool); got != 1 {
		t.Fatalf("tenant_admin claim=%d, want 1", got)
	}

	// acting_project_id 为空的历史数据不参与范围校验。
	legacy := seedClaimAuthFixture(t, pool, tenant, "exempt-legacy")
	if _, err := pool.Exec(ctx, `UPDATE resources SET project_scope_mode='UNASSIGNED' WHERE id=$1`, legacy.resourceID); err != nil {
		t.Fatal(err)
	}
	if got := legacy.claim(t, pool); got != 1 {
		t.Fatalf("legacy execution without acting_project_id claim=%d, want 1", got)
	}

	// ALL_PROJECTS 模式下，资源对租户内所有项目开放。
	all := seedClaimAuthFixture(t, pool, tenant, "exempt-all")
	all.attachProject(t, pool, "exempt-all", "OPERATOR", "ACTIVE")
	if got := all.claim(t, pool); got != 1 {
		t.Fatalf("ALL_PROJECTS claim=%d, want 1", got)
	}
}
