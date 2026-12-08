package connector

import (
	"context"
	"encoding/json"
	"strconv"
)

// ExplainResult is the cost summary extracted from a dialect's EXPLAIN JSON.
// It feeds the cost gate (§12.2) and the preview artifact (estimatedRows /
// estimatedCost). 各字段的语义由方言的 ParseExplain 决定，但闸门只依赖
// 「估算行数 / 估算成本 / 是否全表扫描 / 是否需要额外缓冲」这四个信号。
type ExplainResult struct {
	EstimatedRows  float64
	EstimatedCost  float64
	FullScan       bool
	UsingTempTable bool
	UsingFilesort  bool
	AccessTypes    []string
}

// CostVerdict is the outcome of the cost gate.
type CostVerdict string

const (
	CostAllow           CostVerdict = "allow"
	CostRequireApproval CostVerdict = "require_approval"
	CostReject          CostVerdict = "reject"
)

// ExplainCostLimits is the policy thresholds for the cost gate. Production
// defaults are conservative; a deployment may tighten them further.
//
// cost 阈值与引擎绑定：MySQL 的 query_cost 与 PostgreSQL 的 Total Cost 单位
// 完全不同，必须由方言通过 CostLimits() 分别标定，不能共用同一组常量。
type ExplainCostLimits struct {
	HardRows           float64
	SoftRows           float64
	HardCost           float64
	SoftCost           float64
	StructuralRows     float64
	StructuralCost     float64
	BoundedSimpleRows  float64
	BoundedSimpleCost  float64
	BoundedSimpleLimit int
	AllowFullScan      bool
}

// QueryCostAssessment records both the enforcement outcome and stable reason
// codes. The reasons are returned by previews and persisted by the control
// plane, so an approval request explains exactly which signals escalated it.
type QueryCostAssessment struct {
	Verdict CostVerdict
	Reasons []string
}

// DefaultExplainCostLimits returns the MySQL production-default thresholds.
// 它同时是 MySQL 方言 CostLimits() 的返回值；其他引擎必须提供自己的标定值。
func DefaultExplainCostLimits() ExplainCostLimits {
	return ExplainCostLimits{
		HardRows:           100000,
		SoftRows:           10000,
		HardCost:           5000,
		SoftCost:           500,
		StructuralRows:     1000,
		StructuralCost:     250,
		BoundedSimpleRows:  10000,
		BoundedSimpleCost:  1000,
		BoundedSimpleLimit: 100,
		AllowFullScan:      false,
	}
}

// EvaluateQueryCost combines optimizer estimates with the shape and output
// bound of the canonical query. LIMIT reduces result and transport risk, but it
// only reduces scan work for a simple single-table query without a blocking
// join, aggregate, grouping, temporary table or sort. That narrow shape gets a
// bounded exception below the soft thresholds; hard thresholds are never
// bypassed by LIMIT.
func EvaluateQueryCost(res *ExplainResult, plan *QueryAST, limits ExplainCostLimits) QueryCostAssessment {
	reasons := make([]string, 0, 5)
	if res.EstimatedRows > limits.HardRows || res.EstimatedCost > limits.HardCost {
		if res.EstimatedRows > limits.HardRows {
			reasons = append(reasons, "HARD_ROWS_EXCEEDED")
		}
		if res.EstimatedCost > limits.HardCost {
			reasons = append(reasons, "HARD_COST_EXCEEDED")
		}
		return QueryCostAssessment{Verdict: CostReject, Reasons: reasons}
	}

	if isBoundedSimpleQuery(res, plan, limits) {
		return QueryCostAssessment{Verdict: CostAllow}
	}
	if res.EstimatedRows > limits.SoftRows {
		reasons = append(reasons, "SOFT_ROWS_EXCEEDED")
	}
	if res.EstimatedCost > limits.SoftCost {
		reasons = append(reasons, "SOFT_COST_EXCEEDED")
	}
	// Optimizer flags are not dangerous by themselves on tiny inputs. Escalate
	// them only when the work is material or the optimizer failed to provide a
	// usable row estimate; this avoids approving harmless sorts/full scans of
	// small tables while remaining fail-closed for unknown plans.
	materialStructure := res.EstimatedRows <= 0 || res.EstimatedRows > limits.StructuralRows || res.EstimatedCost > limits.StructuralCost
	if materialStructure {
		if res.FullScan && !limits.AllowFullScan {
			reasons = append(reasons, "FULL_SCAN")
		}
		if res.UsingTempTable {
			reasons = append(reasons, "USING_TEMPORARY")
		}
		if res.UsingFilesort {
			reasons = append(reasons, "USING_FILESORT")
		}
	}
	if len(reasons) > 0 {
		return QueryCostAssessment{Verdict: CostRequireApproval, Reasons: reasons}
	}
	return QueryCostAssessment{Verdict: CostAllow}
}

// EvaluateExplainCost keeps callers without an AST conservative. Production
// query execution uses EvaluateQueryCost with the canonical plan.
func EvaluateExplainCost(res *ExplainResult, limits ExplainCostLimits) CostVerdict {
	return EvaluateQueryCost(res, nil, limits).Verdict
}

func isBoundedSimpleQuery(res *ExplainResult, plan *QueryAST, limits ExplainCostLimits) bool {
	if plan == nil || plan.Limit == nil || *plan.Limit > limits.BoundedSimpleLimit || *plan.Limit < 1 {
		return false
	}
	if len(plan.Sources) != 1 || len(plan.Joins) != 0 || len(plan.GroupBy) != 0 || len(plan.Having) != 0 || len(plan.OrderBy) != 0 {
		return false
	}
	for _, item := range plan.Select {
		if item.Aggregate != "" || item.Distinct {
			return false
		}
	}
	if res.UsingTempTable || res.UsingFilesort || res.EstimatedRows <= 0 ||
		res.EstimatedRows > limits.BoundedSimpleRows || res.EstimatedCost > limits.BoundedSimpleCost {
		return false
	}
	return true
}

// explainQuery runs the dialect's EXPLAIN over a rendered query. The rendered
// SQL is interpolated to literals first: EXPLAIN over a server-side prepared
// statement is unreliable across MySQL versions, and the values are validated
// scalars from bindings, never raw SQL.
func (r *DatabaseRunner) explainQuery(ctx context.Context, rendered *RenderedQuery) (*ExplainResult, error) {
	explainSQL := r.dialect.ExplainPrefix() + r.dialect.Interpolate(rendered.SQL, rendered.Args)
	var out []byte
	if err := r.db.QueryRowContext(ctx, explainSQL).Scan(&out); err != nil {
		return nil, err
	}
	return r.dialect.ParseExplain(out)
}

func parseExplainFloat(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case json.Number:
		f, err := number.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(number, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func toJSONString(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}
