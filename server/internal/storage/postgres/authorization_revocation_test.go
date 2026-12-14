package postgres

import (
	"context"
	"os"
	"testing"

	"gitee.com/warden-platform/warden/server/internal/domain"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 撤销级联把"管理员撤销权限"从派发时刻的拦截前移到撤销时刻的收敛：
// 授权依据消失时，grant / 待审批请求 / 排队任务立即进入终态，而不是静静躺在
// 队列里等 TTL 过期。
//
// 用例分两类，缺一不可：
//   - 撤销类：成员被移除、Integration 被禁用、资源范围收缩；
//   - 豁免类：无变化的写入、放宽范围、非 ACTIVE→ACTIVE 的状态写入、其它项目/
//     其它 Integration 的授权、acting_project_id 为空的历史数据。
//
// 豁免类同样重要：撤销级联是"宁多撤不少撤"的反面，写宽了会直接打断正常在途
// 任务，因此每个撤销类用例都必须带一个"不该被波及"的对照。

type revocationEnv struct {
	tenant      string
	principalID string
	connectorID string
	resourceID  string
	actionID    string
}

type authRecord struct {
	grantID     string
	executionID string
	requestID   string
}

func revocationPool(t *testing.T) (*pgxpool.Pool, context.Context) {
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

func newRevocationTenant(t *testing.T, pool *pgxpool.Pool, slug string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tenants(slug,name,status,settings) VALUES ($1,$1,'ACTIVE','{}') ON CONFLICT (slug) DO NOTHING`, slug); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE slug=$1`, slug)
	})
}

func newRevocationEnv(t *testing.T, pool *pgxpool.Pool, tenant, trace string) revocationEnv {
	t.Helper()
	ctx := context.Background()
	e := revocationEnv{tenant: tenant}

	if err := pool.QueryRow(ctx,
		`INSERT INTO principals(kind,name,status,tenant_id,metadata) VALUES ('user',$1,'ACTIVE',$2,'{}') RETURNING id`,
		"p-"+trace, tenant).Scan(&e.principalID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO connectors(name,connector_type,status,environment,version,capabilities,tenant_id)
		 VALUES ($1,'kubernetes','ACTIVE','testing','1.0.0','[]'::jsonb,$2) RETURNING id`,
		"c-"+trace, tenant).Scan(&e.connectorID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO resources(resource_type,external_id,name,connector_id,status,tenant_id,project_scope_mode)
		 VALUES ('deployment',$1,$2,$3,'ACTIVE',$4,'ALL_PROJECTS') RETURNING id`,
		"ext-"+trace, "r-"+trace, e.connectorID, tenant).Scan(&e.resourceID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM action_definitions WHERE tenant_id='platform' LIMIT 1`).Scan(&e.actionID); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		bg := context.Background()
		// 按依赖顺序做租户级清理。t.Cleanup 是 LIFO，而项目是在 env 之后创建的，
		// 若各自注册清理，项目会先于成员记录被删而触发外键错误。
		for _, stmt := range []string{
			`DELETE FROM access_requests WHERE tenant_id=$1`,
			`DELETE FROM executions WHERE tenant_id=$1`,
			`DELETE FROM access_grants WHERE tenant_id=$1`,
			`DELETE FROM resource_project_bindings WHERE tenant_id=$1`,
			`DELETE FROM project_memberships WHERE tenant_id=$1`,
			`DELETE FROM resources WHERE tenant_id=$1`,
			`DELETE FROM integrations WHERE tenant_id=$1`,
			`DELETE FROM connectors WHERE tenant_id=$1`,
			`DELETE FROM principals WHERE tenant_id=$1`,
			`DELETE FROM projects WHERE tenant_id=$1`,
		} {
			if _, err := pool.Exec(bg, stmt, tenant); err != nil {
				t.Logf("cleanup %q: %v", stmt, err)
			}
		}
	})
	return e
}

func (e revocationEnv) ctx() context.Context {
	return domain.WithTenantID(context.Background(), e.tenant)
}

func (e revocationEnv) addProject(t *testing.T, pool *pgxpool.Pool, trace string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO projects(name,tenant_id) VALUES ($1,$2) RETURNING id`, "proj-"+trace, e.tenant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	// 不单独注册清理：项目由 env 的租户级清理按依赖顺序删除。
	return id
}

func (e revocationEnv) addMembership(t *testing.T, pool *pgxpool.Pool, projectID, role, status string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO project_memberships(tenant_id,project_id,principal_id,role,status) VALUES ($1,$2,$3,$4,$5)`,
		e.tenant, projectID, e.principalID, role, status); err != nil {
		t.Fatal(err)
	}
}

// addAuth 建一条完整授权：grant(ACTIVE) + execution(指定状态) + PENDING 请求。
// projectID 为空表示 acting_project_id 为 NULL 的历史数据。
func (e revocationEnv) addAuth(t *testing.T, pool *pgxpool.Pool, trace, projectID, execStatus string) authRecord {
	t.Helper()
	ctx := context.Background()
	var rec authRecord

	var projectArg any
	if projectID != "" {
		projectArg = projectID
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO access_grants(tenant_id,principal_id,resource_scope,action_scope,parameter_hash,scope_hash,max_uses,expires_at,status,acting_project_id)
		 VALUES ($1,$2,'{}','{}','h','sh',1,now()+interval '1 hour','ACTIVE',$3) RETURNING id`,
		e.tenant, e.principalID, projectArg).Scan(&rec.grantID); err != nil {
		t.Fatal(err)
	}
	// DISPATCHED 任务需要派发令牌，才能验证级联是否把它清掉。
	var tokenArg any
	if execStatus == "DISPATCHED" || execStatus == "RUNNING" {
		tokenArg = "token-" + trace
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO executions(tenant_id,principal_id,resource_id,action_id,parameters,parameter_hash,status,trace_id,connector_id,grant_id,executor_type,expires_at,acting_project_id,dispatch_token_hash)
		 VALUES ($1,$2,$3,$4,'{}'::jsonb,'h',$5,$6,$7,$8,'connector',now()+interval '1 hour',$9,$10) RETURNING id`,
		e.tenant, e.principalID, e.resourceID, e.actionID, execStatus, trace, e.connectorID, rec.grantID, projectArg, tokenArg).Scan(&rec.executionID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO access_requests(tenant_id,principal_id,resource_id,action_id,parameters,parameter_hash,status,acting_project_id)
		 VALUES ($1,$2,$3,$4,'{}'::jsonb,'h','PENDING',$5) RETURNING id`,
		e.tenant, e.principalID, e.resourceID, e.actionID, projectArg).Scan(&rec.requestID); err != nil {
		t.Fatal(err)
	}
	return rec
}

func (e revocationEnv) addIntegration(t *testing.T, pool *pgxpool.Pool, trace, status, projectID string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	var projectArg any
	if projectID != "" {
		projectArg = projectID
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO integrations(connector_id,protocol,name,endpoint,username,credential_ref,scope,status,tenant_id,project_id)
		 VALUES ($1,'jenkins',$2,$3,'admin','warden:tok','{}'::jsonb,$4,$5,$6) RETURNING id`,
		e.connectorID, "ig-"+trace, "https://"+trace+".test", status, e.tenant, projectArg).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE resources SET integration_id=$1 WHERE id=$2`, id, e.resourceID); err != nil {
		t.Fatal(err)
	}
	return id
}

func execStatusOf(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM executions WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func grantStatusOf(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM access_grants WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func requestStatusOf(t *testing.T, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM access_requests WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func dispatchTokenOf(t *testing.T, pool *pgxpool.Pool, id string) *string {
	t.Helper()
	var token *string
	if err := pool.QueryRow(context.Background(), `SELECT dispatch_token_hash FROM executions WHERE id=$1`, id).Scan(&token); err != nil {
		t.Fatal(err)
	}
	return token
}

// --- 路径 A：移除项目成员 ---

func TestDisableProjectMemberRevokesAuthorizations(t *testing.T) {
	pool, _ := revocationPool(t)
	const tenant = "revoke-member"
	newRevocationTenant(t, pool, tenant)
	e := newRevocationEnv(t, pool, tenant, "member")

	target := e.addProject(t, pool, "target")
	other := e.addProject(t, pool, "other")
	e.addMembership(t, pool, target, "OPERATOR", "ACTIVE")

	queued := e.addAuth(t, pool, "queued", target, "QUEUED")
	waiting := e.addAuth(t, pool, "waiting", target, "WAITING_APPROVAL")
	dispatched := e.addAuth(t, pool, "dispatched", target, "DISPATCHED")
	running := e.addAuth(t, pool, "running", target, "RUNNING")
	// 对照：其它项目上的授权、以及 acting_project_id 为空的历史数据都不该被波及。
	keepOther := e.addAuth(t, pool, "keep-other", other, "QUEUED")
	keepNull := e.addAuth(t, pool, "keep-null", "", "QUEUED")

	ok, err := NewProjectMembershipRepo(pool).Disable(e.ctx(), target, e.principalID)
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if !ok {
		t.Fatal("Disable returned false, want true")
	}

	for _, tc := range []struct {
		name string
		rec  authRecord
		want string
	}{
		{"queued", queued, "CANCELLED"},
		{"waiting", waiting, "CANCELLED"},
		{"dispatched", dispatched, "UNKNOWN"},
		{"running", running, "UNKNOWN"},
	} {
		if got := execStatusOf(t, pool, tc.rec.executionID); got != tc.want {
			t.Errorf("%s execution status=%s, want %s", tc.name, got, tc.want)
		}
		if got := grantStatusOf(t, pool, tc.rec.grantID); got != "REVOKED" {
			t.Errorf("%s grant status=%s, want REVOKED", tc.name, got)
		}
		if got := requestStatusOf(t, pool, tc.rec.requestID); got != "CANCELLED" {
			t.Errorf("%s request status=%s, want CANCELLED", tc.name, got)
		}
	}
	// 已派发任务必须清掉派发令牌，否则结果仍可能被回写。
	if token := dispatchTokenOf(t, pool, dispatched.executionID); token != nil {
		t.Errorf("dispatched execution kept dispatch_token_hash=%q, want NULL", *token)
	}

	for _, tc := range []struct {
		name string
		rec  authRecord
	}{
		{"other project", keepOther},
		{"null acting project", keepNull},
	} {
		if got := execStatusOf(t, pool, tc.rec.executionID); got != "QUEUED" {
			t.Errorf("%s execution status=%s, want QUEUED (must not be revoked)", tc.name, got)
		}
		if got := grantStatusOf(t, pool, tc.rec.grantID); got != "ACTIVE" {
			t.Errorf("%s grant status=%s, want ACTIVE (must not be revoked)", tc.name, got)
		}
		if got := requestStatusOf(t, pool, tc.rec.requestID); got != "PENDING" {
			t.Errorf("%s request status=%s, want PENDING (must not be revoked)", tc.name, got)
		}
	}
}

func TestDisableProjectMemberNotFoundRevokesNothing(t *testing.T) {
	pool, _ := revocationPool(t)
	const tenant = "revoke-member-missing"
	newRevocationTenant(t, pool, tenant)
	e := newRevocationEnv(t, pool, tenant, "missing")

	project := e.addProject(t, pool, "target")
	rec := e.addAuth(t, pool, "queued", project, "QUEUED")

	ok, err := NewProjectMembershipRepo(pool).Disable(e.ctx(), project, e.principalID)
	if err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if ok {
		t.Fatal("Disable returned true for a non-existent membership, want false")
	}
	// 成员不存在时绝不能顺手撤销同租户的授权。
	if got := grantStatusOf(t, pool, rec.grantID); got != "ACTIVE" {
		t.Errorf("grant status=%s, want ACTIVE", got)
	}
	if got := execStatusOf(t, pool, rec.executionID); got != "QUEUED" {
		t.Errorf("execution status=%s, want QUEUED", got)
	}
}

// --- 路径 B：禁用 Integration ---

func TestUpdateIntegrationRevokesOnlyOnActiveTransition(t *testing.T) {
	pool, _ := revocationPool(t)
	const tenant = "revoke-integration"
	newRevocationTenant(t, pool, tenant)

	// 1) ACTIVE → ACTIVE（仅改名）不得撤销。
	keep := newRevocationEnv(t, pool, tenant, "ig-keep")
	keepIG := keep.addIntegration(t, pool, "keep", "ACTIVE", "")
	keepRec := keep.addAuth(t, pool, "keep", "", "QUEUED")
	keepIGDomain := &domain.Integration{
		ID: keepIG, ConnectorID: keep.connectorID, Name: "renamed", Endpoint: "https://keep.test",
		Username: "admin", CredentialRef: "warden:tok", Scope: map[string]any{},
		Status: domain.IntegrationActive,
	}
	if err := NewIntegrationRepo(pool).Update(keep.ctx(), keepIGDomain); err != nil {
		t.Fatalf("Update ACTIVE->ACTIVE: %v", err)
	}
	if got := grantStatusOf(t, pool, keepRec.grantID); got != "ACTIVE" {
		t.Errorf("ACTIVE->ACTIVE grant status=%s, want ACTIVE", got)
	}

	// 2) DISABLED → ACTIVE（恢复授权）不得撤销。
	restore := newRevocationEnv(t, pool, tenant, "ig-restore")
	restoreIG := restore.addIntegration(t, pool, "restore", "DISABLED", "")
	restoreRec := restore.addAuth(t, pool, "restore", "", "QUEUED")
	restoreIGDomain := &domain.Integration{
		ID: restoreIG, ConnectorID: restore.connectorID, Name: "restore", Endpoint: "https://restore.test",
		Username: "admin", CredentialRef: "warden:tok", Scope: map[string]any{},
		Status: domain.IntegrationActive,
	}
	if err := NewIntegrationRepo(pool).Update(restore.ctx(), restoreIGDomain); err != nil {
		t.Fatalf("Update DISABLED->ACTIVE: %v", err)
	}
	if got := grantStatusOf(t, pool, restoreRec.grantID); got != "ACTIVE" {
		t.Errorf("DISABLED->ACTIVE grant status=%s, want ACTIVE", got)
	}

	// 3) ACTIVE → DISABLED 必须撤销该 Integration 下资源上的授权。
	disabled := newRevocationEnv(t, pool, tenant, "ig-disable")
	disabledIG := disabled.addIntegration(t, pool, "disable", "ACTIVE", "")
	queued := disabled.addAuth(t, pool, "queued", "", "QUEUED")
	dispatched := disabled.addAuth(t, pool, "dispatched", "", "DISPATCHED")
	disabledIGDomain := &domain.Integration{
		ID: disabledIG, ConnectorID: disabled.connectorID, Name: "disable", Endpoint: "https://disable.test",
		Username: "admin", CredentialRef: "warden:tok", Scope: map[string]any{},
		Status: domain.IntegrationDisabled,
	}
	if err := NewIntegrationRepo(pool).Update(disabled.ctx(), disabledIGDomain); err != nil {
		t.Fatalf("Update ACTIVE->DISABLED: %v", err)
	}
	if got := execStatusOf(t, pool, queued.executionID); got != "CANCELLED" {
		t.Errorf("queued execution status=%s, want CANCELLED", got)
	}
	if got := grantStatusOf(t, pool, queued.grantID); got != "REVOKED" {
		t.Errorf("queued grant status=%s, want REVOKED", got)
	}
	if got := requestStatusOf(t, pool, queued.requestID); got != "CANCELLED" {
		t.Errorf("queued request status=%s, want CANCELLED", got)
	}
	if got := execStatusOf(t, pool, dispatched.executionID); got != "UNKNOWN" {
		t.Errorf("dispatched execution status=%s, want UNKNOWN", got)
	}
	if token := dispatchTokenOf(t, pool, dispatched.executionID); token != nil {
		t.Errorf("dispatched execution kept dispatch_token_hash=%q, want NULL", *token)
	}

	// 4) 其它 Integration 的授权不受影响。
	if got := grantStatusOf(t, pool, keepRec.grantID); got != "ACTIVE" {
		t.Errorf("other integration grant status=%s, want ACTIVE", got)
	}
}

// --- 路径 C：资源项目范围变更 ---

func TestReplaceResourceScopeRevokesOnlyRemovedProjects(t *testing.T) {
	pool, _ := revocationPool(t)
	const tenant = "revoke-scope"
	newRevocationTenant(t, pool, tenant)
	e := newRevocationEnv(t, pool, tenant, "scope")
	repo := NewProjectRepo(pool)

	keepProject := e.addProject(t, pool, "keep")
	dropProject := e.addProject(t, pool, "drop")

	keepRec := e.addAuth(t, pool, "keep", keepProject, "QUEUED")
	dropRec := e.addAuth(t, pool, "drop", dropProject, "QUEUED")
	nullRec := e.addAuth(t, pool, "null", "", "QUEUED")

	if err := repo.ReplaceResourceScope(e.ctx(), e.resourceID, domain.ProjectScopeSelected,
		[]string{keepProject, dropProject}, ""); err != nil {
		t.Fatalf("seed scope: %v", err)
	}

	// 1) 无变化的写入不得撤销任何东西。
	outcome, err := repo.ReplaceResourceScopeWithRevocation(e.ctx(), e.resourceID, domain.ProjectScopeSelected,
		[]string{keepProject, dropProject}, "")
	if err != nil {
		t.Fatalf("no-op scope change: %v", err)
	}
	if outcome != (RevocationOutcome{}) {
		t.Errorf("no-op scope change revoked %+v, want zero outcome", outcome)
	}
	if got := execStatusOf(t, pool, dropRec.executionID); got != "QUEUED" {
		t.Errorf("no-op scope change touched execution: status=%s, want QUEUED", got)
	}

	// 2) 放宽范围（新增项目）不得撤销。
	outcome, err = repo.ReplaceResourceScopeWithRevocation(e.ctx(), e.resourceID, domain.ProjectScopeSelected,
		[]string{keepProject, dropProject, e.addProject(t, pool, "extra")}, "")
	if err != nil {
		t.Fatalf("widening scope change: %v", err)
	}
	if outcome != (RevocationOutcome{}) {
		t.Errorf("widening scope change revoked %+v, want zero outcome", outcome)
	}

	// 3) 收缩范围只撤销被移除项目上的授权。
	outcome, err = repo.ReplaceResourceScopeWithRevocation(e.ctx(), e.resourceID, domain.ProjectScopeSelected,
		[]string{keepProject}, "")
	if err != nil {
		t.Fatalf("shrinking scope change: %v", err)
	}
	if outcome.RevokedGrants != 1 || outcome.CancelledQueued != 1 || outcome.CancelledRequests != 1 {
		t.Errorf("shrinking outcome=%+v, want 1/1/1", outcome)
	}
	if got := execStatusOf(t, pool, dropRec.executionID); got != "CANCELLED" {
		t.Errorf("removed project execution status=%s, want CANCELLED", got)
	}
	if got := grantStatusOf(t, pool, dropRec.grantID); got != "REVOKED" {
		t.Errorf("removed project grant status=%s, want REVOKED", got)
	}
	if got := execStatusOf(t, pool, keepRec.executionID); got != "QUEUED" {
		t.Errorf("still-covered project execution status=%s, want QUEUED", got)
	}
	if got := grantStatusOf(t, pool, keepRec.grantID); got != "ACTIVE" {
		t.Errorf("still-covered project grant status=%s, want ACTIVE", got)
	}
	if got := execStatusOf(t, pool, nullRec.executionID); got != "QUEUED" {
		t.Errorf("null acting project execution status=%s, want QUEUED", got)
	}
}

func TestReplaceResourceScopeRevokesWhenUnassignedOrInherited(t *testing.T) {
	pool, _ := revocationPool(t)
	const tenant = "revoke-scope-mode"
	newRevocationTenant(t, pool, tenant)
	repo := NewProjectRepo(pool)

	// 1) → UNASSIGNED：资源不再开放给任何项目，全部撤销。
	unassigned := newRevocationEnv(t, pool, tenant, "unassigned")
	project := unassigned.addProject(t, pool, "unassigned")
	rec := unassigned.addAuth(t, pool, "unassigned", project, "QUEUED")
	if err := repo.ReplaceResourceScope(unassigned.ctx(), unassigned.resourceID, domain.ProjectScopeSelected,
		[]string{project}, ""); err != nil {
		t.Fatalf("seed scope: %v", err)
	}
	if _, err := repo.ReplaceResourceScopeWithRevocation(unassigned.ctx(), unassigned.resourceID,
		domain.ProjectScopeUnassigned, nil, ""); err != nil {
		t.Fatalf("unassign scope: %v", err)
	}
	if got := execStatusOf(t, pool, rec.executionID); got != "CANCELLED" {
		t.Errorf("unassigned execution status=%s, want CANCELLED", got)
	}
	if got := grantStatusOf(t, pool, rec.grantID); got != "REVOKED" {
		t.Errorf("unassigned grant status=%s, want REVOKED", got)
	}

	// 2) 显式模式 → INHERITED：派发校验对 INHERITED 完全不生效，只能靠这里撤销。
	//    让 Integration 的默认项目与原执行项目不同，覆盖集合因此收缩。
	inherited := newRevocationEnv(t, pool, tenant, "inherited")
	fromProject := inherited.addProject(t, pool, "from")
	toProject := inherited.addProject(t, pool, "to")
	inherited.addIntegration(t, pool, "inherited", "ACTIVE", toProject)
	inhRec := inherited.addAuth(t, pool, "inherited", fromProject, "QUEUED")
	if err := repo.ReplaceResourceScope(inherited.ctx(), inherited.resourceID, domain.ProjectScopeSelected,
		[]string{fromProject}, ""); err != nil {
		t.Fatalf("seed scope: %v", err)
	}
	outcome, err := repo.ReplaceResourceScopeWithRevocation(inherited.ctx(), inherited.resourceID,
		domain.ProjectScopeInherited, nil, "")
	if err != nil {
		t.Fatalf("inherit scope: %v", err)
	}
	if outcome.CancelledQueued != 1 {
		t.Errorf("inherit outcome=%+v, want 1 cancelled queued", outcome)
	}
	if got := execStatusOf(t, pool, inhRec.executionID); got != "CANCELLED" {
		t.Errorf("inherited execution status=%s, want CANCELLED", got)
	}
	if got := grantStatusOf(t, pool, inhRec.grantID); got != "REVOKED" {
		t.Errorf("inherited grant status=%s, want REVOKED", got)
	}
}
