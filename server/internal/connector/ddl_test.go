package connector

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestMySQLRenderColumnType(t *testing.T) {
	dialect := mysqlDialect{}
	valid := map[ColumnTypeSpec]string{
		{Kind: "BIGINT", Unsigned: true}:           "BIGINT UNSIGNED",
		{Kind: "VARCHAR", Length: 64}:              "VARCHAR(64)",
		{Kind: "DECIMAL", Precision: 18, Scale: 2}: "DECIMAL(18,2)",
		{Kind: "DATETIME", Precision: 3}:           "DATETIME(3)",
		{Kind: "BOOLEAN"}:                          "BOOLEAN",
		{Kind: "JSON"}:                             "JSON",
	}
	for spec, want := range valid {
		got, err := dialect.RenderColumnType(spec)
		if err != nil {
			t.Errorf("render %+v: %v", spec, err)
			continue
		}
		if got != want {
			t.Errorf("render %+v = %q, want %q", spec, got, want)
		}
	}
	invalid := []ColumnTypeSpec{
		{Kind: "VARCHAR"},                           // missing length
		{Kind: "VARCHAR", Length: 0},                // zero length
		{Kind: "DECIMAL", Precision: 0},             // missing precision
		{Kind: "DECIMAL", Precision: 10, Scale: 11}, // scale > precision
		{Kind: "DATETIME", Precision: 9},            // precision out of range
		{Kind: "HACK"},
	}
	for _, spec := range invalid {
		if _, err := dialect.RenderColumnType(spec); err == nil {
			t.Errorf("expected %+v to be rejected", spec)
		}
	}
}

func TestPostgresRenderColumnType(t *testing.T) {
	dialect := postgresDialect{}
	valid := map[ColumnTypeSpec]string{
		{Kind: "TINYINT"}:                          "smallint",
		{Kind: "INT"}:                              "integer",
		{Kind: "INT", Unsigned: true}:              "bigint",
		{Kind: "BIGINT"}:                           "bigint",
		{Kind: "BIGINT", Unsigned: true}:           "numeric(20,0)",
		{Kind: "VARCHAR", Length: 64}:              "varchar(64)",
		{Kind: "CHAR", Length: 8}:                  "char(8)",
		{Kind: "DECIMAL", Precision: 18, Scale: 2}: "numeric(18,2)",
		{Kind: "DATETIME"}:                         "timestamp",
		{Kind: "DATETIME", Precision: 3}:           "timestamp(3)",
		{Kind: "BOOLEAN"}:                          "boolean",
		{Kind: "TEXT"}:                             "text",
		{Kind: "JSON"}:                             "jsonb",
		{Kind: "VARBINARY"}:                        "bytea",
	}
	for spec, want := range valid {
		got, err := dialect.RenderColumnType(spec)
		if err != nil {
			t.Errorf("render %+v: %v", spec, err)
			continue
		}
		if got != want {
			t.Errorf("render %+v = %q, want %q", spec, got, want)
		}
	}
	invalid := []ColumnTypeSpec{
		{Kind: "VARCHAR"},
		{Kind: "DECIMAL", Precision: 0},
		{Kind: "DECIMAL", Precision: 10, Scale: 11},
		{Kind: "DECIMAL", Precision: 10, Unsigned: true},
		{Kind: "DATETIME", Precision: 9},
		{Kind: "VARBINARY", Length: 16},
		{Kind: "HACK"},
	}
	for _, spec := range invalid {
		if _, err := dialect.RenderColumnType(spec); err == nil {
			t.Errorf("expected %+v to be rejected", spec)
		}
	}
}

func TestNormalizeLiveColumnType(t *testing.T) {
	mysql := mysqlDialect{}
	if got := mysql.NormalizeLiveColumnType("BOOLEAN"); got != "TINYINT(1)" {
		t.Errorf("MySQL BOOLEAN -> %q", got)
	}
	if got := mysql.NormalizeLiveColumnType("bigint unsigned"); got != "BIGINT UNSIGNED" {
		t.Errorf("MySQL bigint unsigned -> %q", got)
	}
	if got := mysql.NormalizeLiveColumnType("varchar(64)"); got != "VARCHAR(64)" {
		t.Errorf("MySQL varchar(64) -> %q", got)
	}
	postgres := postgresDialect{}
	if got := postgres.NormalizeLiveColumnType("  VARCHAR(64) "); got != "varchar(64)" {
		t.Errorf("PostgreSQL VARCHAR(64) -> %q", got)
	}
}

// 目标定义与线上定义必须走同一个规范化器，否则幂等重放会误判为冲突。
func TestFingerprintNormalizesBothSides(t *testing.T) {
	for _, dialect := range []DatabaseDialect{mysqlDialect{}, postgresDialect{}} {
		rendered, err := dialect.RenderColumnType(ColumnTypeSpec{Kind: "VARCHAR", Length: 64})
		if err != nil {
			t.Fatalf("%s render: %v", dialect.Name(), err)
		}
		target := dialect.NormalizeLiveColumnType(rendered)
		live := dialect.NormalizeLiveColumnType(strings.ToLower(rendered))
		if target != live {
			t.Errorf("%s normalized target %q != live %q", dialect.Name(), target, live)
		}
	}
}

func TestCompileSchema(t *testing.T) {
	r := &DatabaseRunner{protocol: "mysql", dialect: mysqlDialect{}, allowCreateSchemas: true}
	statements, fingerprint, err := r.compileSchema(SchemaCreateSpec{Name: "svc_order", CharacterSet: "utf8mb4"})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	ddl := joinDDLStatements(statements)
	if !strings.Contains(ddl, "CREATE DATABASE `svc_order`") {
		t.Errorf("DDL missing name: %s", ddl)
	}
	if !strings.Contains(ddl, "CHARACTER SET utf8mb4") {
		t.Errorf("DDL missing charset: %s", ddl)
	}
	if fingerprint == "" {
		t.Error("empty fingerprint")
	}
}

func TestCompileSchemaPostgres(t *testing.T) {
	r := &DatabaseRunner{protocol: "postgresql", dialect: postgresDialect{}, allowCreateSchemas: true}
	statements, fingerprint, err := r.compileSchema(SchemaCreateSpec{Name: "svc_order"})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if ddl := joinDDLStatements(statements); ddl != `CREATE SCHEMA "svc_order"` {
		t.Errorf("unexpected PostgreSQL schema DDL: %s", ddl)
	}
	if fingerprint == "" {
		t.Error("empty fingerprint")
	}
	if _, _, err := r.compileSchema(SchemaCreateSpec{Name: "svc_order", CharacterSet: "utf8mb4"}); err == nil {
		t.Error("expected PostgreSQL schema charset to be rejected")
	}
}

func TestCompileSchemaRejectsReserved(t *testing.T) {
	for _, test := range []struct {
		protocol string
		dialect  DatabaseDialect
		name     string
	}{
		{"mysql", mysqlDialect{}, "mysql"},
		{"postgresql", postgresDialect{}, "pg_catalog"},
		{"postgresql", postgresDialect{}, "pg_temp_3"},
		{"postgresql", postgresDialect{}, "information_schema"},
	} {
		r := &DatabaseRunner{protocol: test.protocol, dialect: test.dialect, allowCreateSchemas: true}
		if _, _, err := r.compileSchema(SchemaCreateSpec{Name: test.name}); err == nil {
			t.Errorf("%s: expected reserved name %q to be rejected", test.protocol, test.name)
		}
	}
}

func TestCompileSchemaRejectsWithoutPermission(t *testing.T) {
	r := &DatabaseRunner{protocol: "mysql", dialect: mysqlDialect{}}
	if _, _, err := r.compileSchema(SchemaCreateSpec{Name: "svc_order"}); err == nil {
		t.Error("expected disabled create to be rejected")
	}
}

func TestCompileTable(t *testing.T) {
	r := &DatabaseRunner{protocol: "mysql", dialect: mysqlDialect{}, allowCreateSchemas: true}
	spec := TableCreateSpec{
		Name: "orders",
		Columns: []TableColumnSpec{
			{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT", Unsigned: true}, AutoIncrement: true},
			{Name: "order_no", Type: ColumnTypeSpec{Kind: "VARCHAR", Length: 64}},
			{Name: "amount", Type: ColumnTypeSpec{Kind: "DECIMAL", Precision: 18, Scale: 2}},
			{Name: "created_at", Type: ColumnTypeSpec{Kind: "DATETIME", Precision: 3}, Default: &ColumnDefault{Kind: "CURRENT_TIMESTAMP"}},
		},
		PrimaryKey:        []string{"id"},
		UniqueConstraints: []UniqueConstraint{{Name: "uk_orders_order_no", Columns: []string{"order_no"}}},
		Indexes:           []IndexSpec{{Name: "idx_orders_created_at", Columns: []IndexColumn{{Name: "created_at", Direction: "DESC"}}}},
		Engine:            "InnoDB",
		CharacterSet:      "utf8mb4",
	}
	statements, fingerprint, err := r.compileTable("business", spec)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	ddl := joinDDLStatements(statements)
	for _, want := range []string{
		"CREATE TABLE `business`.`orders`",
		"`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT",
		"`order_no` VARCHAR(64) NOT NULL",
		"`amount` DECIMAL(18,2) NOT NULL",
		"`created_at` DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP",
		"PRIMARY KEY (`id`)",
		"UNIQUE KEY `uk_orders_order_no` (`order_no`)",
		"KEY `idx_orders_created_at` (`created_at` DESC)",
		"ENGINE=InnoDB",
	} {
		if !strings.Contains(ddl, want) {
			t.Errorf("DDL missing %q:\n%s", want, ddl)
		}
	}
	if fingerprint == "" {
		t.Error("empty fingerprint")
	}
}

func TestCompileTablePostgresSplitsSecondaryIndexes(t *testing.T) {
	r := &DatabaseRunner{protocol: "postgresql", dialect: postgresDialect{}, allowCreateSchemas: true}
	spec := TableCreateSpec{
		Name: "orders",
		Columns: []TableColumnSpec{
			{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT"}, AutoIncrement: true},
			{Name: "order_no", Type: ColumnTypeSpec{Kind: "VARCHAR", Length: 64}},
			{Name: "created_at", Type: ColumnTypeSpec{Kind: "DATETIME"}},
		},
		PrimaryKey:        []string{"id"},
		UniqueConstraints: []UniqueConstraint{{Name: "uk_orders_order_no", Columns: []string{"order_no"}}},
		Indexes:           []IndexSpec{{Name: "idx_orders_created_at", Columns: []IndexColumn{{Name: "created_at", Direction: "DESC"}}}},
	}
	statements, fingerprint, err := r.compileTable("business", spec)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if len(statements) != 2 {
		t.Fatalf("expected CREATE TABLE + CREATE INDEX, got %d statements: %#v", len(statements), statements)
	}
	create := statements[0]
	for _, want := range []string{
		`CREATE TABLE "business"."orders"`,
		`"id" bigint NOT NULL GENERATED BY DEFAULT AS IDENTITY`,
		`"order_no" varchar(64) NOT NULL`,
		`"created_at" timestamp NOT NULL`,
		`PRIMARY KEY ("id")`,
		`CONSTRAINT "uk_orders_order_no" UNIQUE ("order_no")`,
	} {
		if !strings.Contains(create, want) {
			t.Errorf("PostgreSQL DDL missing %q:\n%s", want, create)
		}
	}
	if !strings.Contains(statements[1], `CREATE INDEX "idx_orders_created_at" ON "business"."orders" ("created_at" DESC)`) {
		t.Errorf("unexpected PostgreSQL index statement: %s", statements[1])
	}
	if fingerprint == "" {
		t.Error("empty fingerprint")
	}
}

func TestCompileTablePostgresRejectsTableOptions(t *testing.T) {
	r := &DatabaseRunner{protocol: "postgresql", dialect: postgresDialect{}, allowCreateSchemas: true}
	spec := TableCreateSpec{
		Name:    "orders",
		Columns: []TableColumnSpec{{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT"}}},
		Engine:  "InnoDB",
	}
	if _, _, err := r.compileTable("business", spec); err == nil {
		t.Error("expected PostgreSQL table options to be rejected")
	}
}

func TestCompileTableRejectsUnknownColumn(t *testing.T) {
	r := &DatabaseRunner{protocol: "mysql", dialect: mysqlDialect{}, allowCreateSchemas: true}
	spec := TableCreateSpec{
		Name:       "orders",
		Columns:    []TableColumnSpec{{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT"}}},
		PrimaryKey: []string{"ghost"},
	}
	if _, _, err := r.compileTable("business", spec); err == nil {
		t.Error("expected unknown primary-key column to be rejected")
	}
}

func TestCompileTableRejectsDuplicateColumn(t *testing.T) {
	r := &DatabaseRunner{protocol: "mysql", dialect: mysqlDialect{}, allowCreateSchemas: true}
	spec := TableCreateSpec{
		Name: "orders",
		Columns: []TableColumnSpec{
			{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT"}},
			{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT"}},
		},
	}
	if _, _, err := r.compileTable("business", spec); err == nil {
		t.Error("expected duplicate column to be rejected")
	}
}

func TestCompileTableRejectsNonInnoDB(t *testing.T) {
	r := &DatabaseRunner{protocol: "mysql", dialect: mysqlDialect{}, allowCreateSchemas: true}
	spec := TableCreateSpec{
		Name:    "orders",
		Columns: []TableColumnSpec{{Name: "id", Type: ColumnTypeSpec{Kind: "BIGINT"}}},
		Engine:  "MyISAM",
	}
	if _, _, err := r.compileTable("business", spec); err == nil {
		t.Error("expected non-InnoDB engine to be rejected")
	}
}

func TestRenderColumnDefault(t *testing.T) {
	dialect := mysqlDialect{}
	if got, err := dialect.RenderColumnDefault(&ColumnDefault{Kind: "CURRENT_TIMESTAMP"}); err != nil || got != "CURRENT_TIMESTAMP" {
		t.Errorf("CURRENT_TIMESTAMP -> %q, %v", got, err)
	}
	if got, err := dialect.RenderColumnDefault(&ColumnDefault{Kind: "LITERAL", Value: "abc"}); err != nil || got != "'abc'" {
		t.Errorf("literal abc -> %q, %v", got, err)
	}
	if got, err := dialect.RenderColumnDefault(&ColumnDefault{Kind: "LITERAL", Value: 0}); err != nil || got != "0" {
		t.Errorf("literal 0 -> %q, %v", got, err)
	}
	if _, err := dialect.RenderColumnDefault(&ColumnDefault{Kind: "BOGUS"}); err == nil {
		t.Error("expected unknown default kind to be rejected")
	}
}

func TestPostgresRenderColumnDefaultEscapesQuotes(t *testing.T) {
	dialect := postgresDialect{}
	got, err := dialect.RenderColumnDefault(&ColumnDefault{Kind: "LITERAL", Value: "o'clock"})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if got != "'o''clock'" {
		t.Errorf("PostgreSQL literal = %q, want %q", got, "'o''clock'")
	}
}

// 未显式指定的表级选项由服务器默认值决定，重放比较必须用线上值补齐，
// 否则「未指定 collation」的请求会被误判为 TABLE_DEFINITION_CONFLICT。
func TestMySQLResolveTableOptionsAdoptsLiveDefaults(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	expectLive := func() {
		mock.ExpectQuery(regexp.QuoteMeta("FROM information_schema.tables WHERE table_schema=? AND table_name=?")).
			WithArgs("demo", "orders").
			WillReturnRows(sqlmock.NewRows([]string{"engine", "table_collation", "table_rows", "data_length", "update_time"}).
				AddRow("InnoDB", "utf8mb4_0900_ai_ci", 3, 16384, nil))
	}

	expectLive()
	got, err := (mysqlDialect{}).ResolveTableOptionsFingerprint(context.Background(), db, TableCreateSpec{}, "demo", "orders")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if want := "e:innodb\ncs:utf8mb4\nco:utf8mb4_0900_ai_ci\n"; got != want {
		t.Errorf("unspecified options must adopt live values:\n got: %q\nwant: %q", got, want)
	}

	// 显式指定的选项必须保持目标值，由调用方比较后判定冲突。
	expectLive()
	got, err = (mysqlDialect{}).ResolveTableOptionsFingerprint(context.Background(), db,
		TableCreateSpec{Engine: "MyISAM", CharacterSet: "latin1", Collation: "latin1_bin"}, "demo", "orders")
	if err != nil {
		t.Fatalf("resolve explicit: %v", err)
	}
	if want := "e:myisam\ncs:latin1\nco:latin1_bin\n"; got != want {
		t.Errorf("explicit options must win:\n got: %q\nwant: %q", got, want)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// 目标侧与线上侧必须走同一个选项文本函数，格式漂移会让幂等比较永远失败。
func TestMySQLTableOptionsTextRoundTrip(t *testing.T) {
	text := mysqlTableOptionsText("InnoDB", "utf8mb4", "utf8mb4_0900_ai_ci")
	engine, charset, collation := parseMySQLTableOptionsText(text)
	if engine != "innodb" || charset != "utf8mb4" || collation != "utf8mb4_0900_ai_ci" {
		t.Fatalf("round trip = (%q,%q,%q)", engine, charset, collation)
	}
	spec := TableCreateSpec{Engine: "InnoDB", CharacterSet: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"}
	if (mysqlDialect{}).TableOptionsFingerprint(spec) != text {
		t.Errorf("target fingerprint text drifted from live text:\n got: %q\nwant: %q",
			mysqlDialect{}.TableOptionsFingerprint(spec), text)
	}
}

// PostgreSQL 没有表级选项，两侧都必须是空串。
func TestPostgresTableOptionsAlwaysEmpty(t *testing.T) {
	got, err := (postgresDialect{}).ResolveTableOptionsFingerprint(context.Background(), nil, TableCreateSpec{}, "demo", "orders")
	if err != nil || got != "" {
		t.Fatalf("postgres options = %q, err = %v", got, err)
	}
	if (postgresDialect{}).TableOptionsFingerprint(TableCreateSpec{}) != "" {
		t.Error("postgres target options must be empty")
	}
}
