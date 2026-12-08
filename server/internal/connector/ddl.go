package connector

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// DDL specs are the structured inputs to the create-database / create-table
// actions. They are decoded strictly (unknown fields rejected) and every
// identifier/type/option is validated before any DDL string is assembled
// (§7, §8). Free-form DDL fragments are never accepted.
//
// 本文件只承载与引擎无关的部分：规格定义、结构校验、指纹。标识符规则、列类型
// 映射与 CREATE 语句的拼装全部由 DatabaseDialect 提供。

type ColumnTypeSpec struct {
	Kind      string `json:"kind"`
	Unsigned  bool   `json:"unsigned,omitempty"`
	Length    int    `json:"length,omitempty"`
	Precision int    `json:"precision,omitempty"`
	Scale     int    `json:"scale,omitempty"`
}

type ColumnDefault struct {
	Kind  string `json:"kind"`
	Value any    `json:"value,omitempty"`
}

type TableColumnSpec struct {
	Name          string         `json:"name"`
	Type          ColumnTypeSpec `json:"type"`
	Nullable      bool           `json:"nullable,omitempty"`
	AutoIncrement bool           `json:"autoIncrement,omitempty"`
	Default       *ColumnDefault `json:"default,omitempty"`
}

type UniqueConstraint struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
}

type IndexColumn struct {
	Name      string `json:"name"`
	Direction string `json:"direction,omitempty"`
}

type IndexSpec struct {
	Name    string        `json:"name"`
	Columns []IndexColumn `json:"columns"`
}

type TableCreateSpec struct {
	Name              string             `json:"name"`
	Columns           []TableColumnSpec  `json:"columns"`
	PrimaryKey        []string           `json:"primaryKey,omitempty"`
	UniqueConstraints []UniqueConstraint `json:"uniqueConstraints,omitempty"`
	Indexes           []IndexSpec        `json:"indexes,omitempty"`
	Engine            string             `json:"engine,omitempty"`
	CharacterSet      string             `json:"characterSet,omitempty"`
	Collation         string             `json:"collation,omitempty"`
	PreviewHash       string             `json:"previewHash,omitempty"`
	PreviewExecution  string             `json:"previewExecutionId,omitempty"`
}

type SchemaCreateSpec struct {
	Name             string `json:"name"`
	CharacterSet     string `json:"characterSet,omitempty"`
	Collation        string `json:"collation,omitempty"`
	PreviewHash      string `json:"previewHash,omitempty"`
	PreviewExecution string `json:"previewExecutionId,omitempty"`
}

func decodeDDLSpec(parameters map[string]any, target any) error {
	data, err := json.Marshal(parameters)
	if err != nil {
		return fmt.Errorf("encode DDL parameters: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fmt.Errorf("decode DDL spec: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("decode DDL spec: unexpected trailing data")
	}
	return nil
}

// indexDirection normalizes an index column direction. 空值默认 ASC。
func indexDirection(direction string) string {
	normalized := strings.ToUpper(strings.TrimSpace(direction))
	if normalized == "" {
		return "ASC"
	}
	return normalized
}

func requireKnownColumns(columns []string, known map[string]bool) error {
	if len(columns) < 1 {
		return fmt.Errorf("must reference at least one column")
	}
	for _, column := range columns {
		if !known[column] {
			return fmt.Errorf("references unknown column %q", column)
		}
	}
	return nil
}

// tableFingerprint 是目标定义与线上定义共用的规范化结构。options 由方言提供，
// 因此 MySQL 的 engine/charset/collation 与 PostgreSQL 的「无选项」可以走同一套
// 比较逻辑。
type tableFingerprint struct {
	columns    []columnSig
	primaryKey []string
	indexes    []indexSig
	options    string
}

type columnSig struct {
	name          string
	typ           string
	nullable      bool
	autoIncrement bool
}

type indexSig struct {
	name    string
	unique  bool
	columns []string
}

func (f tableFingerprint) canonical() string {
	var b strings.Builder
	for _, column := range f.columns {
		b.WriteString("c:")
		b.WriteString(column.name)
		b.WriteString("=")
		b.WriteString(column.typ)
		b.WriteString(":")
		b.WriteString(boolToken(column.nullable))
		b.WriteString(":")
		b.WriteString(boolToken(column.autoIncrement))
		b.WriteString("\n")
	}
	b.WriteString("pk:")
	b.WriteString(strings.Join(f.primaryKey, ","))
	b.WriteString("\n")
	sort.Slice(f.indexes, func(i, j int) bool { return f.indexes[i].name < f.indexes[j].name })
	for _, index := range f.indexes {
		b.WriteString("i:")
		b.WriteString(index.name)
		b.WriteString("=")
		b.WriteString(boolToken(index.unique))
		b.WriteString(":")
		b.WriteString(strings.Join(index.columns, ","))
		b.WriteString("\n")
	}
	b.WriteString("o:")
	b.WriteString(f.options)
	return b.String()
}

func boolToken(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

func stringSlice(value any) []string {
	switch items := value.(type) {
	case []string:
		return items
	case []any:
		result := make([]string, 0, len(items))
		for _, item := range items {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func fingerprintString(canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func requirePreviewHash(parameters map[string]any, key string) error {
	_, err := requiredString(parameters, key)
	if err != nil {
		return fmt.Errorf("a preview is required before this change")
	}
	return nil
}
