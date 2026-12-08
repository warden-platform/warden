package connector

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
)

// DatabaseDialect 收敛一种数据库引擎的全部协议差异。
//
// 这是数据库集成唯一的扩展点：新增一种数据库（例如 Oracle、SQL Server、
// ClickHouse）只需要实现本接口并在 init 中调用 RegisterDatabaseDialect，
// DatabaseRunner、查询渲染器、成本闸门、DDL 编译器与控制面的协议校验都
// 不需要再出现 `if protocol == "..."` 分支。
//
// 接口按职责分五组：
//
//	标识与能力   Name / DisplayName / Supports
//	连接         ValidateEndpoint / Open
//	SQL 语法     QuoteIdentifier / Placeholder / Literal / Interpolate
//	EXPLAIN      ExplainPrefix / ParseExplain / CostLimits
//	元数据       各类 information_schema / pg_catalog 查询
//	DDL          标识符规则、列类型、CREATE 语句与指纹选项
//
// 约定：
//   - 任何标识符都必须先通过 ValidIdentifier 或来自已校验的 AST 节点，
//     再交给 QuoteIdentifier；QuoteIdentifier 只负责转义，不负责校验。
//   - 任何字面量都必须经 Literal 渲染，禁止拼接原始值。
//   - Supports 返回 false 的动作必须由 runner 显式拒绝（UNSUPPORTED_PROTOCOL），
//     不能把底层语法错误抛给用户。
type DatabaseDialect interface {
	// --- 标识与能力 ---

	// Name 是 integration 协议名（"mysql"、"postgresql"、...），同时是
	// 注册表的键。
	Name() string
	// DisplayName 用于面向用户的错误信息。
	DisplayName() string
	// Supports 报告该引擎是否实现了某个 database.* 动作。控制面据此隐藏
	// 不可用动作，runner 据此在执行前拒绝。
	Supports(action string) bool

	// --- 连接 ---

	// ValidateEndpoint 校验 endpoint URL（scheme、允许的 query 参数、
	// 是否携带凭据）。凭据与 fragment 的通用校验由 runner 统一完成。
	ValidateEndpoint(endpoint *url.URL) error
	// Open 用给定账号打开一个连接池。database 是从 endpoint path 解析出的
	// 默认库名，可能为空。
	Open(endpoint *url.URL, database, username, password string) (*sql.DB, error)

	// --- SQL 语法 ---

	// QuoteIdentifier 按引擎规则引用标识符。
	QuoteIdentifier(value string) string
	// Placeholder 返回第 position（从 1 开始）个绑定占位符。
	Placeholder(position int) string
	// Literal 把已校验的标量渲染成可安全内联的字面量（仅用于 EXPLAIN 与
	// DDL 默认值，查询执行一律走占位符）。
	Literal(value any) string
	// Interpolate 把渲染后的参数化语句还原成字面量语句，供 EXPLAIN 使用。
	// 实现必须跳过标识符与字符串字面量内部的占位符。
	Interpolate(sql string, args []any) string

	// --- EXPLAIN 与成本闸门 ---

	// ExplainPrefix 是拼在待解释语句前的 EXPLAIN 前缀。
	ExplainPrefix() string
	// ParseExplain 从引擎的 EXPLAIN JSON 输出中提取成本信号。
	ParseExplain(payload []byte) (*ExplainResult, error)
	// CostLimits 返回该引擎的成本阈值。不同引擎的 cost 单位不可比，
	// 阈值必须按引擎单独标定。
	CostLimits() ExplainCostLimits

	// --- 元数据（统一列结构的查询以 SQL 字符串表达） ---

	InstanceInfoSQL() string
	ListSchemasSQL() string
	ListTablesSQL() string
	DescribeColumnsSQL() string
	SchemaCurrentSQL() string
	TableExistsSQL() string
	LiveColumnsSQL() string

	// SupportsTableDetail 报告是否能读取索引、约束与表级统计。
	SupportsTableDetail() bool
	// DescribeTableIndexes 返回按列序排列的索引定义。返回的每一项必须包含
	// name / unique / primary / type / columns。
	DescribeTableIndexes(ctx context.Context, db *sql.DB, schema, table string) ([]map[string]any, error)
	// DescribeTableConstraints 返回表约束及其列（外键含被引用表列）。
	DescribeTableConstraints(ctx context.Context, db *sql.DB, schema, table string) ([]map[string]any, error)
	// DescribeTableInfo 返回表级统计（engine / collation / charset /
	// estimatedRows 等），键集合由方言决定。
	DescribeTableInfo(ctx context.Context, db *sql.DB, schema, table string) (map[string]any, error)

	// --- DDL ---

	// SupportsDDL 报告是否支持 schema/table 创建动作。
	SupportsDDL() bool
	// SupportsSchemaCharset 报告 CREATE SCHEMA 是否接受字符集/排序规则。
	SupportsSchemaCharset() bool
	// SupportsTableOptions 报告 CREATE TABLE 是否接受 engine/字符集/排序规则。
	SupportsTableOptions() bool
	// ValidateTableOptions 校验方言级表选项（例如 MySQL 只允许 InnoDB）。
	// 仅在 SupportsTableOptions 为 true 时被调用。
	ValidateTableOptions(spec TableCreateSpec) error
	// ValidIdentifier 校验一个名字是否可以安全地作为标识符使用。
	ValidIdentifier(name string) bool
	// ReservedSchemaName 报告一个名字是否是引擎保留的系统库/系统 schema。
	// 用函数而非集合，是为了让方言可以表达前缀规则（PostgreSQL 保留 pg_ 前缀）。
	ReservedSchemaName(name string) bool
	// DefaultSchemaCharset 是未显式指定时使用的字符集；不支持时返回 ""。
	DefaultSchemaCharset() string
	// RenderColumnType 校验并渲染列类型；非法规格必须返回错误。
	RenderColumnType(spec ColumnTypeSpec) (string, error)
	// RenderColumnDefault 校验并渲染列默认值表达式。
	RenderColumnDefault(def *ColumnDefault) (string, error)
	// RenderColumnDefinition 渲染完整的列定义（类型 + 可空 + 默认值 + 自增）。
	RenderColumnDefinition(column TableColumnSpec) (string, error)
	// CompileSchemaDDL 返回创建 schema 的语句序列。
	CompileSchemaDDL(spec SchemaCreateSpec) ([]string, error)
	// CompileTableDDL 返回在 schema 下创建表的语句序列（PostgreSQL 的
	// 二级索引必须拆成独立语句）。
	CompileTableDDL(schema string, spec TableCreateSpec) ([]string, error)
	// TableOptionsFingerprint 返回参与表定义指纹的方言级选项（规范化文本）。
	TableOptionsFingerprint(spec TableCreateSpec) string
	// SchemaOptionsFingerprint 返回参与 schema 定义指纹的方言级选项。
	SchemaOptionsFingerprint(spec SchemaCreateSpec) string
	// LiveTableOptions 返回线上表的规范化表级选项，必须与
	// TableOptionsFingerprint 的格式一致；不支持时返回 ""。
	LiveTableOptions(ctx context.Context, db *sql.DB, schema, table string) (string, error)

	// ResolveTableOptionsFingerprint 用线上表的实际选项补齐目标定义中未显式
	// 指定的表级选项，返回与 LiveTableOptions 同形的规范化文本。
	//
	// 未显式指定的 engine/字符集/排序规则由服务器默认值决定，预览阶段不查询
	// 服务器就无法预知，因此幂等重放必须用线上值补齐后再比较，否则「未指定
	// collation」的请求会被误判为定义冲突。显式指定的选项必须保持目标值，
	// 由调用方比较后判定冲突。不支持表级选项的方言返回 ""。
	ResolveTableOptionsFingerprint(ctx context.Context, db *sql.DB, spec TableCreateSpec, schema, table string) (string, error)
	// NormalizeLiveColumnType 把线上列类型折叠成与 RenderColumnType 一致的
	// 规范形式，使目标定义与线上定义可以比对指纹。
	NormalizeLiveColumnType(value string) string
}

var (
	dialectMu sync.RWMutex
	dialects  = map[string]DatabaseDialect{}
)

// RegisterDatabaseDialect 注册一个数据库方言。重复注册同名方言会 panic，
// 因为这意味着两个实现争夺同一个协议名，属于构建期错误。
func RegisterDatabaseDialect(dialect DatabaseDialect) {
	if dialect == nil {
		panic("connector: RegisterDatabaseDialect called with nil dialect")
	}
	name := strings.ToLower(strings.TrimSpace(dialect.Name()))
	if name == "" {
		panic("connector: database dialect name must not be empty")
	}
	dialectMu.Lock()
	defer dialectMu.Unlock()
	if _, exists := dialects[name]; exists {
		panic("connector: database dialect already registered: " + name)
	}
	dialects[name] = dialect
}

// LookupDatabaseDialect 按协议名取方言。协议名大小写与空白不敏感。
func LookupDatabaseDialect(protocol string) (DatabaseDialect, bool) {
	dialectMu.RLock()
	defer dialectMu.RUnlock()
	dialect, ok := dialects[strings.ToLower(strings.TrimSpace(protocol))]
	return dialect, ok
}

// DatabaseProtocols 返回已注册的数据库协议名（升序）。
func DatabaseProtocols() []string {
	dialectMu.RLock()
	defer dialectMu.RUnlock()
	result := make([]string, 0, len(dialects))
	for name := range dialects {
		result = append(result, name)
	}
	sort.Strings(result)
	return result
}

// DatabaseProtocolSupportsAction 报告某个协议是否实现了某个 database.* 动作。
// 未知协议一律返回 false（fail-closed）。
func DatabaseProtocolSupportsAction(protocol, action string) bool {
	dialect, ok := LookupDatabaseDialect(protocol)
	if !ok {
		return false
	}
	return dialect.Supports(action)
}

// unsupportedProtocolActionError 是 runner 在执行前拒绝未实现动作时返回的错误。
// 错误文案必须点名协议与动作，避免用户看到底层引擎的语法错误。
func unsupportedProtocolActionError(dialect DatabaseDialect, action string) error {
	return fmt.Errorf("UNSUPPORTED_PROTOCOL: action %q is not implemented for %s integrations", action, dialect.DisplayName())
}
