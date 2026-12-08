package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	mysql "github.com/go-sql-driver/mysql"
)

// mysqlDialect 是 MySQL / MariaDB 方言。它承载 Warden 数据库集成最初实现的
// 全部行为；新增引擎不得修改本文件，而应新增一个 dialect_*.go。
type mysqlDialect struct{}

func init() { RegisterDatabaseDialect(mysqlDialect{}) }

func (mysqlDialect) Name() string        { return "mysql" }
func (mysqlDialect) DisplayName() string { return "MySQL" }

func (mysqlDialect) Supports(action string) bool {
	switch action {
	case "database.instance.get", "database.schema.list", "database.schema.get",
		"database.table.list", "database.table.describe", "database.table.rows.query",
		"database.query.preview", "database.query.execute", "database.query_template.execute",
		"database.schema.create.preview", "database.schema.create",
		"database.table.create.preview", "database.table.create":
		return true
	default:
		return false
	}
}

// --- 连接 ---

func (mysqlDialect) ValidateEndpoint(endpoint *url.URL) error {
	if endpoint.Scheme != "mysql" {
		return fmt.Errorf("MySQL endpoint must use mysql://")
	}
	for key := range endpoint.Query() {
		if key != "tls" {
			return fmt.Errorf("unsupported MySQL endpoint query parameter %q", key)
		}
	}
	if tls := endpoint.Query().Get("tls"); tls != "" && tls != "true" && tls != "false" {
		return fmt.Errorf("MySQL tls parameter must be true or false")
	}
	return nil
}

func (mysqlDialect) Open(endpoint *url.URL, database, username, password string) (*sql.DB, error) {
	return sql.Open("mysql", mysqlDSN(endpoint, database, username, password))
}

// mysqlDSN builds a MySQL DSN from a parsed endpoint and an explicit account.
// The endpoint must already have been validated as a mysql:// URL.
func mysqlDSN(endpoint *url.URL, database, username, password string) string {
	address := endpoint.Host
	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(endpoint.Hostname(), "3306")
	}
	cfg := mysql.NewConfig()
	cfg.User = username
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = address
	cfg.DBName = database
	cfg.ParseTime = true
	cfg.Timeout = 10 * time.Second
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	if endpoint.Query().Get("tls") == "true" {
		cfg.TLSConfig = "true"
	}
	return cfg.FormatDSN()
}

// --- SQL 语法 ---

func (mysqlDialect) QuoteIdentifier(value string) string {
	return "`" + strings.ReplaceAll(value, "`", "``") + "`"
}

func (mysqlDialect) Placeholder(int) string { return "?" }

func (mysqlDialect) Literal(value any) string {
	switch number := value.(type) {
	case nil:
		return "NULL"
	case bool:
		if number {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return "'" + escapeMySQLString(number) + "'"
	case int:
		return strconv.Itoa(number)
	case int32:
		return strconv.FormatInt(int64(number), 10)
	case int64:
		return strconv.FormatInt(number, 10)
	case float64:
		return strconv.FormatFloat(number, 'g', -1, 64)
	case json.Number:
		return number.String()
	default:
		return "'" + escapeMySQLString(strings.TrimSpace(toJSONString(value))) + "'"
	}
}

// Interpolate substitutes `?` placeholders with validated scalar literals,
// skipping placeholders inside backtick identifiers and single-quoted strings
// so an unusual column name can never be confused for a binding slot.
func (mysqlDialect) Interpolate(sql string, args []any) string {
	var b strings.Builder
	argIndex := 0
	inBacktick := false
	inString := false
	for i := 0; i < len(sql); i++ {
		ch := sql[i]
		switch {
		case inBacktick:
			b.WriteByte(ch)
			if ch == '`' {
				if i+1 < len(sql) && sql[i+1] == '`' {
					b.WriteByte('`')
					i++
					continue
				}
				inBacktick = false
			}
		case inString:
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(sql) {
				b.WriteByte(sql[i+1])
				i++
				continue
			}
			if ch == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				inString = false
			}
		default:
			switch ch {
			case '`':
				inBacktick = true
				b.WriteByte(ch)
			case '\'':
				inString = true
				b.WriteByte(ch)
			case '?':
				if argIndex < len(args) {
					b.WriteString(mysqlDialect{}.Literal(args[argIndex]))
					argIndex++
				} else {
					b.WriteByte(ch)
				}
			default:
				b.WriteByte(ch)
			}
		}
	}
	return b.String()
}

func escapeMySQLString(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "'", "\\'")
	return value
}

// --- EXPLAIN ---

func (mysqlDialect) ExplainPrefix() string { return "EXPLAIN FORMAT=JSON " }

func (mysqlDialect) CostLimits() ExplainCostLimits { return DefaultExplainCostLimits() }

// ParseExplain extracts the cost signals that matter for the gate. It walks
// the nested tree rather than pinning to a fixed shape, so it tolerates the
// MySQL 5.7 / 8.0 layout differences.
func (mysqlDialect) ParseExplain(data []byte) (*ExplainResult, error) {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	res := &ExplainResult{}
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			if cost, ok := parseExplainFloat(value["query_cost"]); ok && cost > res.EstimatedCost {
				res.EstimatedCost = cost
			}
			if access, ok := value["access_type"].(string); ok && access != "" {
				res.AccessTypes = append(res.AccessTypes, access)
				if access == "ALL" {
					res.FullScan = true
				}
			}
			if rows, ok := parseExplainFloat(value["rows_examined_per_scan"]); ok && rows > res.EstimatedRows {
				res.EstimatedRows = rows
			}
			if flag, ok := value["using_filesort"].(bool); ok && flag {
				res.UsingFilesort = true
			}
			if flag, ok := value["using_temporary"].(bool); ok && flag {
				res.UsingTempTable = true
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(root)
	return res, nil
}

// --- 元数据 ---

func (mysqlDialect) InstanceInfoSQL() string {
	return "SELECT COALESCE(DATABASE(), ''), VERSION()"
}

func (mysqlDialect) ListSchemasSQL() string {
	return `SELECT schema_name FROM information_schema.schemata
		WHERE schema_name NOT IN ('information_schema','mysql','performance_schema','sys') ORDER BY schema_name`
}

func (mysqlDialect) ListTablesSQL() string {
	return `SELECT table_schema, table_name, table_type FROM information_schema.tables
		WHERE table_schema NOT IN ('information_schema','mysql','performance_schema','sys') ORDER BY table_schema, table_name`
}

func (mysqlDialect) DescribeColumnsSQL() string {
	return `SELECT column_name, data_type, is_nullable, COALESCE(column_default,''), ordinal_position
		FROM information_schema.columns WHERE table_schema=? AND table_name=? ORDER BY ordinal_position`
}

func (mysqlDialect) SchemaCurrentSQL() string {
	return `SELECT COALESCE(DEFAULT_CHARACTER_SET_NAME,''), COALESCE(DEFAULT_COLLATION_NAME,'')
		FROM information_schema.schemata WHERE schema_name=?`
}

func (mysqlDialect) TableExistsSQL() string {
	return `SELECT 1 FROM information_schema.tables WHERE table_schema=? AND table_name=?`
}

func (mysqlDialect) LiveColumnsSQL() string {
	return `SELECT column_name, column_type, is_nullable, COALESCE(extra,'')
		FROM information_schema.columns WHERE table_schema=? AND table_name=? ORDER BY ordinal_position`
}

func (mysqlDialect) SupportsTableDetail() bool { return true }

// DescribeTableIndexes reports secondary/primary indexes in column order. It
// feeds DDL fingerprinting and the EXPLAIN cost gate.
func (d mysqlDialect) DescribeTableIndexes(ctx context.Context, db *sql.DB, schema, table string) ([]map[string]any, error) {
	query := `SELECT index_name, non_unique, column_name, index_type
		FROM information_schema.statistics
		WHERE table_schema=? AND table_name=? ORDER BY index_name, seq_in_index`
	rows, err := db.QueryContext(ctx, query, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type indexAccumulator struct {
		unique  bool
		primary bool
		kind    string
		columns []string
	}
	order := make([]string, 0)
	byName := make(map[string]*indexAccumulator)
	for rows.Next() {
		var name, column, kind string
		var nonUnique int
		if err := rows.Scan(&name, &nonUnique, &column, &kind); err != nil {
			return nil, err
		}
		acc, ok := byName[name]
		if !ok {
			acc = &indexAccumulator{unique: nonUnique == 0, primary: strings.EqualFold(name, "PRIMARY"), kind: kind}
			byName[name] = acc
			order = append(order, name)
		}
		acc.columns = append(acc.columns, column)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	indexes := make([]map[string]any, 0, len(order))
	for _, name := range order {
		acc := byName[name]
		indexes = append(indexes, map[string]any{"name": name, "unique": acc.unique, "primary": acc.primary,
			"type": acc.kind, "columns": acc.columns})
	}
	return indexes, nil
}

// DescribeTableConstraints reports table constraints (PRIMARY KEY, UNIQUE,
// FOREIGN KEY, CHECK) with their column lists and, for foreign keys, the
// referenced table/columns. It feeds DDL fingerprinting and the validator.
func (mysqlDialect) DescribeTableConstraints(ctx context.Context, db *sql.DB, schema, table string) ([]map[string]any, error) {
	query := `SELECT tc.constraint_name, tc.constraint_type, kcu.column_name,
			kcu.referenced_table_schema, kcu.referenced_table_name, kcu.referenced_column_name
		FROM information_schema.table_constraints tc
		LEFT JOIN information_schema.key_column_usage kcu
			ON kcu.constraint_schema=tc.constraint_schema AND kcu.constraint_name=tc.constraint_name
			AND kcu.table_schema=tc.table_schema AND kcu.table_name=tc.table_name
		WHERE tc.table_schema=? AND tc.table_name=?
		ORDER BY tc.constraint_name, kcu.ordinal_position`
	rows, err := db.QueryContext(ctx, query, schema, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type constraintAccumulator struct {
		kind       string
		columns    []string
		refSchema  string
		refTable   string
		refColumns []string
	}
	order := make([]string, 0)
	byName := make(map[string]*constraintAccumulator)
	for rows.Next() {
		var name, kind string
		var column, refSchema, refTable, refColumn sql.NullString
		if err := rows.Scan(&name, &kind, &column, &refSchema, &refTable, &refColumn); err != nil {
			return nil, err
		}
		acc, ok := byName[name]
		if !ok {
			acc = &constraintAccumulator{kind: kind}
			byName[name] = acc
			order = append(order, name)
		}
		if column.Valid {
			acc.columns = append(acc.columns, column.String)
		}
		if refTable.Valid {
			acc.refSchema = refSchema.String
			acc.refTable = refTable.String
		}
		if refColumn.Valid {
			acc.refColumns = append(acc.refColumns, refColumn.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	constraints := make([]map[string]any, 0, len(order))
	for _, name := range order {
		acc := byName[name]
		constraint := map[string]any{"name": name, "type": acc.kind, "columns": acc.columns}
		if acc.refTable != "" {
			constraint["referencedSchema"] = acc.refSchema
			constraint["referencedTable"] = acc.refTable
			constraint["referencedColumns"] = acc.refColumns
		}
		constraints = append(constraints, constraint)
	}
	return constraints, nil
}

// DescribeTableInfo reports the storage engine, collation, (derived) character
// set and row-count statistics for a MySQL table. TABLE_ROWS is an
// INFORMATION_SCHEMA estimate for InnoDB, so callers must surface it as an
// estimate rather than an exact count.
func (mysqlDialect) DescribeTableInfo(ctx context.Context, db *sql.DB, schema, table string) (map[string]any, error) {
	var engine, collation string
	var estimatedRows, dataLength uint64
	var statsUpdatedAt sql.NullTime
	query := `SELECT COALESCE(engine,''), COALESCE(table_collation,''),
		COALESCE(table_rows,0), COALESCE(data_length,0),
		COALESCE(update_time, create_time)
		FROM information_schema.tables WHERE table_schema=? AND table_name=?`
	if err := db.QueryRowContext(ctx, query, schema, table).Scan(&engine, &collation, &estimatedRows, &dataLength, &statsUpdatedAt); err != nil {
		return nil, err
	}
	charset := collation
	if idx := strings.IndexByte(collation, '_'); idx > 0 {
		charset = collation[:idx]
	}
	info := map[string]any{
		"engine": engine, "collation": collation, "charset": charset,
		"estimatedRows": estimatedRows, "dataLength": dataLength,
	}
	if statsUpdatedAt.Valid {
		info["statsUpdatedAt"] = statsUpdatedAt.Time.UTC().Format(time.RFC3339)
	}
	return info, nil
}

// --- DDL ---

const defaultTableEngine = "InnoDB"

var mysqlIdentifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]{0,63}$`)

func (mysqlDialect) SupportsDDL() bool           { return true }
func (mysqlDialect) SupportsSchemaCharset() bool { return true }
func (mysqlDialect) SupportsTableOptions() bool  { return true }

func (mysqlDialect) ValidateTableOptions(spec TableCreateSpec) error {
	if spec.Engine != "" && strings.ToLower(spec.Engine) != strings.ToLower(defaultTableEngine) {
		return fmt.Errorf("only %s is supported", defaultTableEngine)
	}
	return nil
}

// ValidIdentifier rejects names that are not safe to use as an identifier even
// when backtick-quoted, matching MySQL/Warden naming rules (§7).
func (mysqlDialect) ValidIdentifier(name string) bool {
	return mysqlIdentifierPattern.MatchString(name)
}

func (mysqlDialect) ReservedSchemaName(name string) bool {
	switch strings.ToLower(name) {
	case "information_schema", "mysql", "performance_schema", "sys":
		return true
	}
	return false
}

func (mysqlDialect) DefaultSchemaCharset() string { return "utf8mb4" }

func (mysqlDialect) RenderColumnType(t ColumnTypeSpec) (string, error) {
	if err := validateMySQLColumnType(t); err != nil {
		return "", err
	}
	switch t.Kind {
	case "TINYINT", "SMALLINT", "INT", "BIGINT":
		if t.Unsigned {
			return t.Kind + " UNSIGNED", nil
		}
		return t.Kind, nil
	case "DECIMAL":
		if t.Scale > 0 {
			return fmt.Sprintf("DECIMAL(%d,%d)", t.Precision, t.Scale), nil
		}
		return fmt.Sprintf("DECIMAL(%d)", t.Precision), nil
	case "CHAR", "VARCHAR", "BINARY", "VARBINARY":
		return fmt.Sprintf("%s(%d)", t.Kind, t.Length), nil
	case "DATETIME", "TIMESTAMP":
		if t.Precision > 0 {
			return fmt.Sprintf("%s(%d)", t.Kind, t.Precision), nil
		}
		return t.Kind, nil
	default:
		return t.Kind, nil
	}
}

func validateMySQLColumnType(t ColumnTypeSpec) error {
	switch t.Kind {
	case "TINYINT", "SMALLINT", "INT", "BIGINT":
		if t.Length != 0 || t.Precision != 0 || t.Scale != 0 {
			return fmt.Errorf("type %s does not accept length/precision/scale", t.Kind)
		}
	case "DECIMAL":
		if t.Precision < 1 || t.Precision > 65 {
			return fmt.Errorf("DECIMAL precision must be between 1 and 65")
		}
		if t.Scale < 0 || t.Scale > 30 || t.Scale > t.Precision {
			return fmt.Errorf("DECIMAL scale must be between 0 and 30 and not exceed precision")
		}
		if t.Unsigned {
			return fmt.Errorf("DECIMAL does not accept unsigned")
		}
	case "CHAR":
		if t.Length < 1 || t.Length > 255 {
			return fmt.Errorf("CHAR length must be between 1 and 255")
		}
	case "VARCHAR":
		if t.Length < 1 || t.Length > 16383 {
			return fmt.Errorf("VARCHAR length must be between 1 and 16383")
		}
	case "BINARY", "VARBINARY":
		if t.Length < 1 || t.Length > 16383 {
			return fmt.Errorf("%s length must be between 1 and 16383", t.Kind)
		}
	case "TEXT", "DATE", "BOOLEAN", "JSON":
		if t.Length != 0 || t.Precision != 0 || t.Scale != 0 || t.Unsigned {
			return fmt.Errorf("type %s does not accept modifiers", t.Kind)
		}
	case "DATETIME", "TIMESTAMP":
		if t.Precision < 0 || t.Precision > 6 {
			return fmt.Errorf("%s precision must be between 0 and 6", t.Kind)
		}
		if t.Unsigned || t.Length != 0 || t.Scale != 0 {
			return fmt.Errorf("type %s does not accept these modifiers", t.Kind)
		}
	default:
		return fmt.Errorf("unsupported column type %q", t.Kind)
	}
	return nil
}

func (d mysqlDialect) RenderColumnDefault(def *ColumnDefault) (string, error) {
	switch def.Kind {
	case "CURRENT_TIMESTAMP":
		return "CURRENT_TIMESTAMP", nil
	case "LITERAL":
		if !queryScalar(def.Value) {
			return "", fmt.Errorf("literal default must be a string, number or boolean")
		}
		switch value := def.Value.(type) {
		case string:
			return "'" + escapeMySQLString(value) + "'", nil
		case bool:
			if value {
				return "TRUE", nil
			}
			return "FALSE", nil
		default:
			return d.Literal(def.Value), nil
		}
	default:
		return "", fmt.Errorf("unsupported default kind %q", def.Kind)
	}
}

func (d mysqlDialect) RenderColumnDefinition(column TableColumnSpec) (string, error) {
	typeSQL, err := d.RenderColumnType(column.Type)
	if err != nil {
		return "", err
	}
	line := d.QuoteIdentifier(column.Name) + " " + typeSQL
	if column.Nullable {
		line += " NULL"
	} else {
		line += " NOT NULL"
	}
	if column.Default != nil {
		def, err := d.RenderColumnDefault(column.Default)
		if err != nil {
			return "", err
		}
		line += " DEFAULT " + def
	}
	if column.AutoIncrement {
		line += " AUTO_INCREMENT"
	}
	return line, nil
}

func (d mysqlDialect) CompileSchemaDDL(spec SchemaCreateSpec) ([]string, error) {
	charset := spec.CharacterSet
	if charset == "" {
		charset = d.DefaultSchemaCharset()
	}
	ddl := "CREATE DATABASE " + d.QuoteIdentifier(spec.Name) + " CHARACTER SET " + strings.ToLower(charset)
	if spec.Collation != "" {
		ddl += " COLLATE " + spec.Collation
	}
	return []string{ddl}, nil
}

func (d mysqlDialect) CompileTableDDL(schema string, spec TableCreateSpec) ([]string, error) {
	lines := make([]string, 0, len(spec.Columns)+1+len(spec.UniqueConstraints)+len(spec.Indexes))
	for _, column := range spec.Columns {
		line, err := d.RenderColumnDefinition(column)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", column.Name, err)
		}
		lines = append(lines, "  "+line)
	}
	if len(spec.PrimaryKey) > 0 {
		lines = append(lines, "  PRIMARY KEY ("+d.quoteColumnList(spec.PrimaryKey)+")")
	}
	for _, unique := range spec.UniqueConstraints {
		lines = append(lines, "  UNIQUE KEY "+d.QuoteIdentifier(unique.Name)+" ("+d.quoteColumnList(unique.Columns)+")")
	}
	for _, index := range spec.Indexes {
		cols := make([]string, 0, len(index.Columns))
		dirs := make([]string, 0, len(index.Columns))
		for _, ic := range index.Columns {
			cols = append(cols, ic.Name)
			dirs = append(dirs, indexDirection(ic.Direction))
		}
		lines = append(lines, "  KEY "+d.QuoteIdentifier(index.Name)+" ("+d.quoteColumnListWithDirs(cols, dirs)+")")
	}
	ddl := "CREATE TABLE " + d.QuoteIdentifier(schema) + "." + d.QuoteIdentifier(spec.Name) + " (\n" +
		strings.Join(lines, ",\n") + "\n)"
	engine := spec.Engine
	if engine == "" {
		engine = defaultTableEngine
	}
	ddl += " ENGINE=" + engine
	charset := spec.CharacterSet
	if charset == "" {
		charset = d.DefaultSchemaCharset()
	}
	ddl += " DEFAULT CHARSET=" + strings.ToLower(charset)
	if spec.Collation != "" {
		ddl += " COLLATE=" + spec.Collation
	}
	return []string{ddl}, nil
}

func (d mysqlDialect) quoteColumnList(columns []string) string {
	quoted := make([]string, 0, len(columns))
	for _, column := range columns {
		quoted = append(quoted, d.QuoteIdentifier(column))
	}
	return strings.Join(quoted, ",")
}

func (d mysqlDialect) quoteColumnListWithDirs(columns, dirs []string) string {
	quoted := make([]string, 0, len(columns))
	for i := range columns {
		quoted = append(quoted, d.QuoteIdentifier(columns[i])+" "+dirs[i])
	}
	return strings.Join(quoted, ",")
}

func (d mysqlDialect) TableOptionsFingerprint(spec TableCreateSpec) string {
	engine := defaultTableEngine
	if spec.Engine != "" {
		engine = spec.Engine
	}
	charset := d.DefaultSchemaCharset()
	if spec.CharacterSet != "" {
		charset = spec.CharacterSet
	}
	return mysqlTableOptionsText(engine, charset, spec.Collation)
}

func (d mysqlDialect) SchemaOptionsFingerprint(spec SchemaCreateSpec) string {
	charset := spec.CharacterSet
	if charset == "" {
		charset = d.DefaultSchemaCharset()
	}
	return strings.ToLower(charset) + "\x00" + strings.ToLower(spec.Collation)
}

func (mysqlDialect) LiveTableOptions(ctx context.Context, db *sql.DB, schema, table string) (string, error) {
	info, err := mysqlDialect{}.DescribeTableInfo(ctx, db, schema, table)
	if err != nil {
		return "", err
	}
	engine, _ := info["engine"].(string)
	charset, _ := info["charset"].(string)
	collation, _ := info["collation"].(string)
	return mysqlTableOptionsText(engine, charset, collation), nil
}

// mysqlTableOptionsText 是 MySQL 表级选项指纹的统一文本形式，目标侧与线上侧
// 必须走同一个函数，否则幂等比较会因格式差异误判。
func mysqlTableOptionsText(engine, charset, collation string) string {
	return "e:" + strings.ToLower(engine) + "\ncs:" + strings.ToLower(charset) +
		"\nco:" + strings.ToLower(collation) + "\n"
}

// parseMySQLTableOptionsText 还原 mysqlTableOptionsText 的三段值。
func parseMySQLTableOptionsText(text string) (engine, charset, collation string) {
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "e:"):
			engine = strings.TrimPrefix(line, "e:")
		case strings.HasPrefix(line, "cs:"):
			charset = strings.TrimPrefix(line, "cs:")
		case strings.HasPrefix(line, "co:"):
			collation = strings.TrimPrefix(line, "co:")
		}
	}
	return engine, charset, collation
}

// ResolveTableOptionsFingerprint 用线上值补齐未显式指定的表级选项。
// MySQL 在 CREATE TABLE 未指定 collation 时采用字符集的默认排序规则，
// 该默认值只能从服务器读取，因此重放比较必须以线上值为准。
func (d mysqlDialect) ResolveTableOptionsFingerprint(ctx context.Context, db *sql.DB, spec TableCreateSpec, schema, table string) (string, error) {
	live, err := d.LiveTableOptions(ctx, db, schema, table)
	if err != nil {
		return "", err
	}
	engine, charset, collation := parseMySQLTableOptionsText(live)
	if spec.Engine != "" {
		engine = spec.Engine
	}
	if spec.CharacterSet != "" {
		charset = spec.CharacterSet
	}
	if spec.Collation != "" {
		collation = spec.Collation
	}
	return mysqlTableOptionsText(engine, charset, collation), nil
}

// NormalizeLiveColumnType folds a stored information_schema COLUMN_TYPE into the
// same canonical form RenderColumnType produces, so target and live definitions
// can be compared for fingerprinting.
func (mysqlDialect) NormalizeLiveColumnType(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	value = strings.Join(strings.Fields(value), " ")
	// BOOLEAN is stored by MySQL as tinyint(1).
	if value == "BOOLEAN" {
		return "TINYINT(1)"
	}
	// MySQL reports unsigned ints as "bigint unsigned" already; ensure parens.
	return value
}
