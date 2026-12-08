package connector

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"gitee.com/warden-platform/warden/server/internal/domain"
)

// compileTableSpec validates a create-table request and returns the DDL
// statement sequence plus its structural fingerprint. It performs no writes.
//
// The fingerprint is returned as a structure rather than a hash so the execute
// path can re-render it with server-resolved table options before comparing it
// against the live definition.
func (r *DatabaseRunner) compileTableSpec(schema string, spec TableCreateSpec) ([]string, tableFingerprint, error) {
	d := r.dialect
	if !d.SupportsDDL() {
		return nil, tableFingerprint{}, unsupportedProtocolActionError(d, "database.table.create")
	}
	if !d.ValidIdentifier(spec.Name) {
		return nil, tableFingerprint{}, fmt.Errorf("table name %q is not a valid %s identifier", spec.Name, d.DisplayName())
	}
	if len(spec.Columns) < 1 {
		return nil, tableFingerprint{}, fmt.Errorf("at least one column is required")
	}
	if !d.SupportsTableOptions() {
		if spec.Engine != "" || spec.CharacterSet != "" || spec.Collation != "" {
			return nil, tableFingerprint{}, fmt.Errorf("%s tables do not accept engine, characterSet or collation", d.DisplayName())
		}
	} else {
		if err := d.ValidateTableOptions(spec); err != nil {
			return nil, tableFingerprint{}, err
		}
		charset := spec.CharacterSet
		if charset == "" {
			charset = d.DefaultSchemaCharset()
		}
		if err := r.checkCharsetCollation(strings.ToLower(charset), spec.Collation); err != nil {
			return nil, tableFingerprint{}, err
		}
	}

	columnNames := make(map[string]bool, len(spec.Columns))
	fingerprint := tableFingerprint{options: d.TableOptionsFingerprint(spec)}
	for _, column := range spec.Columns {
		if !d.ValidIdentifier(column.Name) {
			return nil, tableFingerprint{}, fmt.Errorf("column name %q is not a valid %s identifier", column.Name, d.DisplayName())
		}
		if columnNames[column.Name] {
			return nil, tableFingerprint{}, fmt.Errorf("duplicate column %q", column.Name)
		}
		columnNames[column.Name] = true
		renderedType, err := d.RenderColumnType(column.Type)
		if err != nil {
			return nil, tableFingerprint{}, fmt.Errorf("column %q: %w", column.Name, err)
		}
		if column.AutoIncrement && column.Nullable {
			return nil, tableFingerprint{}, fmt.Errorf("auto-increment column %q must not be nullable", column.Name)
		}
		if column.Default != nil && column.AutoIncrement {
			return nil, tableFingerprint{}, fmt.Errorf("auto-increment column %q must not have a default", column.Name)
		}
		if column.Default != nil {
			if _, err := d.RenderColumnDefault(column.Default); err != nil {
				return nil, tableFingerprint{}, fmt.Errorf("column %q: %w", column.Name, err)
			}
		}
		fingerprint.columns = append(fingerprint.columns, columnSig{
			name:          column.Name,
			typ:           d.NormalizeLiveColumnType(renderedType),
			nullable:      column.Nullable,
			autoIncrement: column.AutoIncrement,
		})
	}
	if len(spec.PrimaryKey) > 0 {
		if err := requireKnownColumns(spec.PrimaryKey, columnNames); err != nil {
			return nil, tableFingerprint{}, fmt.Errorf("primaryKey: %w", err)
		}
		fingerprint.primaryKey = append(fingerprint.primaryKey, spec.PrimaryKey...)
	}
	for _, unique := range spec.UniqueConstraints {
		if !d.ValidIdentifier(unique.Name) {
			return nil, tableFingerprint{}, fmt.Errorf("unique constraint name %q is not a valid identifier", unique.Name)
		}
		if err := requireKnownColumns(unique.Columns, columnNames); err != nil {
			return nil, tableFingerprint{}, fmt.Errorf("unique constraint %q: %w", unique.Name, err)
		}
		fingerprint.indexes = append(fingerprint.indexes, indexSig{name: unique.Name, unique: true, columns: unique.Columns})
	}
	for _, index := range spec.Indexes {
		if !d.ValidIdentifier(index.Name) {
			return nil, tableFingerprint{}, fmt.Errorf("index name %q is not a valid identifier", index.Name)
		}
		cols := make([]string, 0, len(index.Columns))
		for _, ic := range index.Columns {
			if !columnNames[ic.Name] {
				return nil, tableFingerprint{}, fmt.Errorf("index %q references unknown column %q", index.Name, ic.Name)
			}
			if direction := indexDirection(ic.Direction); direction != "ASC" && direction != "DESC" {
				return nil, tableFingerprint{}, fmt.Errorf("index %q column %q has invalid direction", index.Name, ic.Name)
			}
			cols = append(cols, ic.Name)
		}
		fingerprint.indexes = append(fingerprint.indexes, indexSig{name: index.Name, columns: cols})
	}

	statements, err := d.CompileTableDDL(schema, spec)
	if err != nil {
		return nil, tableFingerprint{}, err
	}
	return statements, fingerprint, nil
}

// compileTable 校验建表请求并返回 DDL 语句序列与结构指纹哈希。
func (r *DatabaseRunner) compileTable(schema string, spec TableCreateSpec) ([]string, string, error) {
	statements, fingerprint, err := r.compileTableSpec(schema, spec)
	if err != nil {
		return nil, "", err
	}
	return statements, fingerprintString(fingerprint.canonical()), nil
}

// tablePreview is the dry-run for create-table.
func (r *DatabaseRunner) tablePreview(ctx context.Context, task domain.TaskEnvelope) (map[string]any, Lease, error) {
	lease := r.leaseForDDL(task.Parameters)
	schema, err := databaseSchemaID(task.Resource.ExternalID)
	if err != nil || !r.schemaAllowed(schema) {
		return nil, lease, fmt.Errorf("database schema is outside the integration scope")
	}
	var spec TableCreateSpec
	if err := decodeDDLSpec(task.Parameters, &spec); err != nil {
		return nil, lease, err
	}
	statements, fingerprint, err := r.compileTable(schema, spec)
	if err != nil {
		return nil, lease, err
	}
	exists, err := r.tableExists(ctx, schema, spec.Name)
	if err != nil {
		return nil, lease, err
	}
	return map[string]any{
		"schema":      schema,
		"name":        spec.Name,
		"ddl":         joinDDLStatements(statements),
		"exists":      exists,
		"previewHash": fingerprint,
	}, lease, nil
}

// createTable executes the create-table DDL with idempotency (§14.2).
func (r *DatabaseRunner) createTable(ctx context.Context, task domain.TaskEnvelope) (map[string]any, Lease, error) {
	lease := r.leaseForDDL(task.Parameters)
	schema, err := databaseSchemaID(task.Resource.ExternalID)
	if err != nil || !r.schemaAllowed(schema) {
		return nil, lease, fmt.Errorf("database schema is outside the integration scope")
	}
	var spec TableCreateSpec
	if err := decodeDDLSpec(task.Parameters, &spec); err != nil {
		return nil, lease, err
	}
	if err := requirePreviewHash(task.Parameters, "previewHash"); err != nil {
		return nil, lease, err
	}
	statements, target, err := r.compileTableSpec(schema, spec)
	if err != nil {
		return nil, lease, err
	}
	fingerprint := fingerprintString(target.canonical())
	if task.Parameters["previewHash"] != fingerprint {
		return nil, lease, fmt.Errorf("PREVIEW_CONFLICT: table spec changed after preview")
	}
	exists, err := r.tableExists(ctx, schema, spec.Name)
	if err != nil {
		return nil, lease, err
	}
	if exists {
		live, err := r.liveTableFingerprint(ctx, schema, spec.Name)
		if err != nil {
			return nil, lease, err
		}
		if live == fingerprint {
			return map[string]any{"schema": schema, "name": spec.Name, "idempotentReplay": true,
				"ddl": joinDDLStatements(statements)}, lease, nil
		}
		// 未显式指定的表级选项（engine/字符集/排序规则）由服务器默认值决定，
		// 预览阶段不查询服务器就无法预知。用线上值补齐后再比一次，否则
		// 「未指定 collation」的请求在重放时必然被误判为定义冲突。
		resolved := target
		options, err := r.dialect.ResolveTableOptionsFingerprint(ctx,
			r.poolFor("database.table.create"), spec, schema, spec.Name)
		if err != nil {
			return nil, lease, err
		}
		resolved.options = options
		if fingerprintString(resolved.canonical()) == live {
			return map[string]any{"schema": schema, "name": spec.Name, "idempotentReplay": true,
				"ddl": joinDDLStatements(statements)}, lease, nil
		}
		return nil, lease, fmt.Errorf("TABLE_DEFINITION_CONFLICT: table %s.%s exists with a different definition", schema, spec.Name)
	}
	if err := r.execDDL(ctx, "database.table.create", statements); err != nil {
		return nil, lease, err
	}
	return map[string]any{"schema": schema, "name": spec.Name, "ddl": joinDDLStatements(statements), "created": true}, lease, nil
}

func (r *DatabaseRunner) tableExists(ctx context.Context, schema, table string) (bool, error) {
	var one int
	err := r.poolFor("database.table.create").QueryRowContext(ctx, r.dialect.TableExistsSQL(), schema, table).Scan(&one)
	if err != nil {
		if isNoRows(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// liveTableFingerprint reconstructs the live definition into the same canonical
// shape as compileTable so idempotency can compare the two. Column defaults are
// intentionally excluded for the first release (normalizing server-side default
// rendering is fragile); a default-only drift therefore still replays idempotently.
func (r *DatabaseRunner) liveTableFingerprint(ctx context.Context, schema, table string) (string, error) {
	db := r.poolFor("database.table.create")
	rows, err := db.QueryContext(ctx, r.dialect.LiveColumnsSQL(), schema, table)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	fingerprint := tableFingerprint{}
	for rows.Next() {
		var name, columnType, nullable, extra string
		if err := rows.Scan(&name, &columnType, &nullable, &extra); err != nil {
			return "", err
		}
		fingerprint.columns = append(fingerprint.columns, columnSig{
			name:          name,
			typ:           r.dialect.NormalizeLiveColumnType(columnType),
			nullable:      nullable == "YES",
			autoIncrement: strings.Contains(strings.ToLower(extra), "auto_increment"),
		})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if r.dialect.SupportsTableDetail() {
		indexes, err := r.dialect.DescribeTableIndexes(ctx, db, schema, table)
		if err != nil {
			return "", err
		}
		for _, index := range indexes {
			name, _ := index["name"].(string)
			unique, _ := index["unique"].(bool)
			primary, _ := index["primary"].(bool)
			columns := stringSlice(index["columns"])
			if primary {
				fingerprint.primaryKey = append(fingerprint.primaryKey, columns...)
				continue
			}
			fingerprint.indexes = append(fingerprint.indexes, indexSig{name: name, unique: unique, columns: columns})
		}
	}
	options, err := r.dialect.LiveTableOptions(ctx, db, schema, table)
	if err != nil {
		return "", err
	}
	fingerprint.options = options
	return fingerprintString(fingerprint.canonical()), nil
}

// execDDL runs a DDL statement sequence on the action's purpose-bound pool.
// PostgreSQL 的二级索引是独立语句，因此必须逐条执行。
func (r *DatabaseRunner) execDDL(ctx context.Context, action string, statements []string) error {
	db := r.poolFor(action)
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func joinDDLStatements(statements []string) string {
	return strings.Join(statements, ";\n")
}

func isNoRows(err error) bool {
	return err == sql.ErrNoRows
}
