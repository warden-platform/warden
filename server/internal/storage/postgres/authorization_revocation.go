package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// queryer 抽象 *pgxpool.Pool 与 pgx.Tx 的公共只读查询能力。
//
// 资源范围变更的撤销级联需要在同一个事务里"读变更前的覆盖集合 → 写范围 →
// 读变更后的覆盖集合 → 撤销失去依据的授权"，因此覆盖集合的读取必须能在事务内
// 执行，不能固定走连接池。
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// revocationPredicates 描述"哪些授权失去了依据"。
//
// 三个谓词分别作用在 access_grants(g) / executions(e) / access_requests(ar) 上，
// 必须是编译期常量、只能引用各自的别名。模板里的 %[1]d、%[2]d … 是参数序号，
// 由 buildRevocationPredicate 按所在语句的起始序号展开——grant 与 request 语句
// 只带 $1=租户，execution 语句带 $1=租户、$2=错误码、$3=错误信息，三者起始序号
// 不同，不能写死。
//
// 谓词内出现的子查询必须自带 tenant_id 过滤，不能依赖外层语句的租户条件。
type revocationPredicates struct {
	grant     string
	execution string
	request   string
}

// buildRevocationPredicate 展开谓词模板。base 是第一个业务参数的序号，
// 模板最多可引用 base..base+3，多余的占位不会被格式化输出。
func buildRevocationPredicate(tmpl string, base int) string {
	return fmt.Sprintf(tmpl, base, base+1, base+2, base+3)
}

// RevocationOutcome 记录一次撤销级联实际收敛掉的记录数，供调用方写审计。
type RevocationOutcome struct {
	RevokedGrants     int64
	CancelledRequests int64
	CancelledQueued   int64
	MarkedUnknown     int64
}

// revokeAuthorizations 在同一事务内把失去授权依据的授权收敛到终态。
//
// 四段语义与"停用 principal"的既有级联（PrincipalRepo.Delete）保持一致：
//   - ACTIVE grant → REVOKED
//   - PENDING access_request → CANCELLED（避免审批人在依据消失后仍批准出新的 grant）
//   - WAITING_APPROVAL / QUEUED execution → CANCELLED（尚未派发，可安全取消）
//   - DISPATCHED / RUNNING execution → UNKNOWN（目标系统可能已经产生副作用，
//     不能当作未执行；同时清掉派发令牌，防止结果被回写）
//
// 谓词只决定"哪些记录受影响"，状态迁移语义集中在这里，避免三条撤销路径各写
// 一遍而出现不一致。
func revokeAuthorizations(ctx context.Context, tx pgx.Tx, tenantID, errorCode, errorMessage string, p revocationPredicates, args ...any) (RevocationOutcome, error) {
	var out RevocationOutcome

	// grant 与 request 语句只带 $1=租户，业务参数从 $2 开始。
	plainArgs := append([]any{tenantID}, args...)

	grantSQL := `UPDATE access_grants g SET status='REVOKED'
		WHERE g.tenant_id=$1 AND g.status='ACTIVE' AND (` + buildRevocationPredicate(p.grant, 2) + `)`
	grantCmd, err := tx.Exec(ctx, grantSQL, plainArgs...)
	if err != nil {
		return out, err
	}
	out.RevokedGrants = grantCmd.RowsAffected()

	requestSQL := `UPDATE access_requests ar SET status='CANCELLED', updated_at=now()
		WHERE ar.tenant_id=$1 AND ar.status='PENDING' AND (` + buildRevocationPredicate(p.request, 2) + `)`
	requestCmd, err := tx.Exec(ctx, requestSQL, plainArgs...)
	if err != nil {
		return out, err
	}
	out.CancelledRequests = requestCmd.RowsAffected()

	// execution 语句带 $1=租户、$2=错误码、$3=错误信息，业务参数从 $4 开始。
	execArgs := append([]any{tenantID, errorCode, errorMessage}, args...)
	execPredicate := buildRevocationPredicate(p.execution, 4)

	cancelSQL := `UPDATE executions e SET status='CANCELLED', error_code=$2, error_message=$3, updated_at=now()
		WHERE e.tenant_id=$1 AND e.status IN ('WAITING_APPROVAL','QUEUED') AND (` + execPredicate + `)`
	cancelCmd, err := tx.Exec(ctx, cancelSQL, execArgs...)
	if err != nil {
		return out, err
	}
	out.CancelledQueued = cancelCmd.RowsAffected()

	unknownSQL := `UPDATE executions e SET status='UNKNOWN', error_code=$2, error_message=$3,
		dispatch_token_hash=NULL, dispatch_expires_at=NULL, updated_at=now()
		WHERE e.tenant_id=$1 AND e.status IN ('DISPATCHED','RUNNING') AND (` + execPredicate + `)`
	unknownCmd, err := tx.Exec(ctx, unknownSQL, execArgs...)
	if err != nil {
		return out, err
	}
	out.MarkedUnknown = unknownCmd.RowsAffected()

	return out, nil
}

// membershipRevocationPredicates：项目成员被移除。
// 参数：principalID、projectID。
//
// 按 principal + acting_project 精确定位，不会波及该 principal 在其它项目的授权。
// acting_project_id 为空的历史数据不在此列——ClaimTasks 同样豁免空值，两者保持一致。
var membershipRevocationPredicates = revocationPredicates{
	grant:     `g.principal_id=$%[1]d::uuid AND g.acting_project_id=$%[2]d::uuid`,
	execution: `e.principal_id=$%[1]d::uuid AND e.acting_project_id=$%[2]d::uuid`,
	request:   `ar.principal_id=$%[1]d::uuid AND ar.acting_project_id=$%[2]d::uuid`,
}

// integrationRevocationPredicates：Integration 被禁用。
// 参数：integrationID。
//
// access_grants 没有 integration_id，只能经 executions → resources 反查。
// 这也意味着撤销范围是"该 Integration 下所有资源上的授权"，粒度比成员移除粗，
// 但禁用 Integration 本来就是整集成级别的撤销。
var integrationRevocationPredicates = revocationPredicates{
	grant: `g.id IN (SELECT e2.grant_id FROM executions e2
		JOIN resources r2 ON r2.id=e2.resource_id
		WHERE e2.tenant_id=$1 AND r2.tenant_id=$1
			AND r2.integration_id=$%[1]d::uuid AND e2.grant_id IS NOT NULL)`,
	execution: `e.resource_id IN (SELECT r2.id FROM resources r2
		WHERE r2.tenant_id=$1 AND r2.integration_id=$%[1]d::uuid)`,
	request: `ar.resource_id IN (SELECT r2.id FROM resources r2
		WHERE r2.tenant_id=$1 AND r2.integration_id=$%[1]d::uuid)`,
}

// scopeRevocationPredicates：资源项目范围收缩。
// 参数：resourceID、removedProjectIDs（变更后不再被覆盖的项目）。
//
// grant 侧同时要求"自身 acting_project_id 在被移除集合内"与"被该资源上的 execution
// 引用"，避免误撤销其它资源上恰好同项目的 grant。
// 项目 ID 以 text[] 传入再比对，避免 pgx 对 uuid[] 的编码差异。
var scopeRevocationPredicates = revocationPredicates{
	grant: `g.acting_project_id::text = ANY($%[2]d::text[])
		AND g.id IN (SELECT e2.grant_id FROM executions e2
			WHERE e2.tenant_id=$1 AND e2.resource_id=$%[1]d::uuid AND e2.grant_id IS NOT NULL)`,
	execution: `e.resource_id=$%[1]d::uuid AND e.acting_project_id::text = ANY($%[2]d::text[])`,
	request:   `ar.resource_id=$%[1]d::uuid AND ar.acting_project_id::text = ANY($%[2]d::text[])`,
}
