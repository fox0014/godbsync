package oracle

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"godbsync/internal/dialect"
	"godbsync/internal/types"
)

func TestNormalize_BasicTypes(t *testing.T) {
	tests := []struct {
		name  string
		input interface{}
	}{
		{"nil", nil},
		{"int", int(1)},
		{"int64", int64(1)},
		{"float64", float64(1.5)},
		{"string", "hello"},
		{"[]byte", []byte("hello")},
		{"bool", true},
		{"time", time.Now()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalize(tt.input)
			if !reflect.DeepEqual(got, tt.input) {
				t.Errorf("normalize(%v) = %v (%T), want equal", tt.input, got, got)
			}
		})
	}
}

func TestNormalize_BigIntToString(t *testing.T) {
	bigVal := big.NewInt(1234567890123456789)
	got := normalize(bigVal)
	want := "1234567890123456789"
	if got != want {
		t.Errorf("normalize(big.Int) = %v (%T), want %v", got, got, want)
	}
}

func TestNormalize_CustomTypeToString(t *testing.T) {
	type customType struct{}
	got := normalize(customType{})
	s, ok := got.(string)
	if !ok {
		t.Fatalf("未知类型应转为 string, got %T", got)
	}
	if s == "" {
		t.Error("字符串表示不应为空")
	}
}

func TestIsTimeType(t *testing.T) {
	for _, typ := range []string{"DATE", "TIMESTAMP", "TIMESTAMP(6)", "TIMESTAMP_WITH_TZ", "TIMESTAMP_WITH_LOCAL_TZ", "DATETIME", "OCIDATE", "TIMESTAMPDTY"} {
		if !isTimeType(typ) {
			t.Errorf("%s 应被识别为时间类型", typ)
		}
	}
	for _, typ := range []string{"VARCHAR2", "NUMBER", "CLOB"} {
		if isTimeType(typ) {
			t.Errorf("%s 不应被识别为时间类型", typ)
		}
	}
}

func TestIsNumericType(t *testing.T) {
	for _, typ := range []string{"NUMBER", "NUMERIC", "FLOAT", "BINARY_FLOAT", "BINARY_DOUBLE", "DOUBLE", "DOUBLE PRECISION", "REAL", "BFLOAT", "BDOUBLE"} {
		if !isNumericType(typ) {
			t.Errorf("%s 应被识别为数值类型", typ)
		}
	}
	for _, typ := range []string{"VARCHAR2", "DATE", "CLOB"} {
		if isNumericType(typ) {
			t.Errorf("%s 不应被识别为数值类型", typ)
		}
	}
}

func TestReader_Dialect(t *testing.T) {
	var r dialect.Reader = &Reader{}
	if r.Dialect() != "oracle" {
		t.Errorf("Dialect 应为 oracle, got %q", r.Dialect())
	}
}

func TestReader_Placeholder(t *testing.T) {
	r := &Reader{}
	if got := r.Placeholder(1); got != ":1" {
		t.Errorf("Placeholder(1) = %q, want :1", got)
	}
	if got := r.Placeholder(2); got != ":2" {
		t.Errorf("Placeholder(2) = %q, want :2", got)
	}
}

func TestReader_QuoteIdentifier(t *testing.T) {
	r := &Reader{}
	if got := r.QuoteIdentifier("col"); got != `"col"` {
		t.Errorf("QuoteIdentifier = %q, want \"col\"", got)
	}
}

func TestReader_SupportsRowID(t *testing.T) {
	r := &Reader{}
	if !r.SupportsRowID() {
		t.Error("Oracle 应支持 ROWID")
	}
}

// ---- Oracle 作为同步目标端（Writer）的单元测试 ----

func TestOracleWriter_Dialect(t *testing.T) {
	var w dialect.Writer = &Writer{}
	if w.Dialect() != "oracle" {
		t.Errorf("Dialect 应为 oracle, got %q", w.Dialect())
	}
}

func TestOracleWriter_Registered(t *testing.T) {
	w, err := dialect.NewWriter("oracle")
	if err != nil {
		t.Fatalf("NewWriter(oracle) 应成功注册, got %v", err)
	}
	if w.Dialect() != "oracle" {
		t.Errorf("注册实例 Dialect 应为 oracle, got %q", w.Dialect())
	}
}

func TestOracleWriter_Placeholder(t *testing.T) {
	w := &Writer{}
	if got := w.Placeholder(1); got != ":1" {
		t.Errorf("Placeholder(1) = %q, want :1", got)
	}
	if got := w.Placeholder(3); got != ":3" {
		t.Errorf("Placeholder(3) = %q, want :3", got)
	}
}

func TestOracleWriter_QuoteIdentifier(t *testing.T) {
	w := &Writer{}
	if got := w.QuoteIdentifier("col"); got != `"col"` {
		t.Errorf("QuoteIdentifier = %q, want \"col\"", got)
	}
}

func TestOracleType_Mapping(t *testing.T) {
	tests := []struct {
		col  types.Column
		want string
	}{
		{types.Column{DBType: "VARCHAR", Length: 100}, "VARCHAR2(100)"},
		{types.Column{DBType: "VARCHAR", Length: 5000}, "CLOB"},
		{types.Column{DBType: "INT"}, "NUMBER(10,0)"},
		{types.Column{DBType: "BIGINT"}, "NUMBER(19,0)"},
		{types.Column{DBType: "TINYINT", Length: 1}, "NUMBER(1,0)"},
		{types.Column{DBType: "DECIMAL", Precision: 10, Scale: 2}, "NUMBER(10,2)"},
		{types.Column{DBType: "DOUBLE"}, "BINARY_DOUBLE"},
		{types.Column{DBType: "FLOAT"}, "BINARY_FLOAT"},
		{types.Column{DBType: "DATETIME"}, "TIMESTAMP"},
		{types.Column{DBType: "TEXT"}, "CLOB"},
		{types.Column{DBType: "BLOB"}, "BLOB"},
		{types.Column{DBType: "JSON"}, "CLOB"},
	}
	for _, tt := range tests {
		got, err := oracleType(tt.col, oracleVersion{major: 12})
		if err != nil {
			t.Fatalf("oracleType(%+v) error: %v", tt.col, err)
		}
		if got != tt.want {
			t.Errorf("oracleType(%s) = %q, want %q", tt.col.DBType, got, tt.want)
		}
	}
}

// SQL Server 作为源端时，go-mssqldb 的 ColumnTypeDatabaseTypeName 返回的类型名
// （见 go-mssqldb types.go 的 makeGoLangTypeName）必须全部能映射，否则 init 直接失败：
//   - DATETIME2：CI 的 sqlserver2oracle 报「未知源类型: DATETIME2（列 UPDATED_AT）」。
//   - VARBINARY：同一次运行里紧跟在后面的未知类型（T_TYPES.C_BIN）。
//
// Length 取驱动实际返回值（NVARCHAR 为字符数，MAX 类型为 2147483645 量级）。
func TestOracleType_SQLServerSource(t *testing.T) {
	const maxLen = 2147483645 // VARBINARY(MAX)/VARCHAR(MAX) 由驱动上报的长度
	tests := []struct {
		col  types.Column
		want string
	}{
		// 时间类型
		{types.Column{DBType: "DATETIME2"}, "TIMESTAMP"},
		{types.Column{DBType: "SMALLDATETIME"}, "TIMESTAMP"},
		{types.Column{DBType: "DATETIMEOFFSET"}, "TIMESTAMP"},
		{types.Column{DBType: "DATE"}, "TIMESTAMP"},
		{types.Column{DBType: "TIME"}, "TIMESTAMP"},
		// 字符串 / 大对象
		{types.Column{DBType: "NVARCHAR", Length: 64}, "VARCHAR2(64)"},
		{types.Column{DBType: "NVARCHAR", Length: 1073741822}, "CLOB"}, // NVARCHAR(MAX)
		{types.Column{DBType: "VARCHAR", Length: 255}, "VARCHAR2(255)"},
		{types.Column{DBType: "VARCHAR", Length: maxLen}, "CLOB"}, // VARCHAR(MAX)
		{types.Column{DBType: "NCHAR", Length: 8}, "CHAR(8)"},
		{types.Column{DBType: "NTEXT"}, "CLOB"},
		{types.Column{DBType: "TEXT"}, "CLOB"},
		{types.Column{DBType: "XML"}, "CLOB"},
		// 二进制
		{types.Column{DBType: "VARBINARY", Length: maxLen}, "BLOB"},
		{types.Column{DBType: "BINARY", Length: 16}, "BLOB"},
		{types.Column{DBType: "IMAGE"}, "BLOB"},
		// 数值
		{types.Column{DBType: "INT"}, "NUMBER(10,0)"},
		{types.Column{DBType: "BIGINT"}, "NUMBER(19,0)"},
		{types.Column{DBType: "SMALLINT"}, "NUMBER(5,0)"},
		{types.Column{DBType: "TINYINT"}, "NUMBER(3,0)"},
		{types.Column{DBType: "BIT"}, "NUMBER(3,0)"},
		{types.Column{DBType: "DECIMAL", Precision: 38, Scale: 10}, "NUMBER(38,10)"},
		{types.Column{DBType: "FLOAT"}, "BINARY_FLOAT"},
		{types.Column{DBType: "REAL"}, "BINARY_DOUBLE"},
		{types.Column{DBType: "MONEY"}, "NUMBER(19,4)"},
		{types.Column{DBType: "SMALLMONEY"}, "NUMBER(10,4)"},
		// 其他
		{types.Column{DBType: "UNIQUEIDENTIFIER"}, "VARCHAR2(36)"},
	}
	for _, tt := range tests {
		got, err := oracleType(tt.col, oracleVersion{major: 12})
		if err != nil {
			t.Fatalf("oracleType(%s, len=%d) error: %v", tt.col.DBType, tt.col.Length, err)
		}
		if got != tt.want {
			t.Errorf("oracleType(%s, len=%d) = %q, want %q", tt.col.DBType, tt.col.Length, got, tt.want)
		}
	}
}

func TestOracleType_9iDegrade(t *testing.T) {
	// 9i 无 BINARY_FLOAT/DOUBLE，FLOAT/DOUBLE 源列应自动降级为 NUMBER。
	gotF, err := oracleType(types.Column{DBType: "FLOAT"}, oracleVersion{major: 9})
	if err != nil {
		t.Fatal(err)
	}
	if gotF != "NUMBER(38,10)" {
		t.Errorf("9i FLOAT 应降级为 NUMBER(38,10), got %q", gotF)
	}
	gotD, err := oracleType(types.Column{DBType: "DOUBLE"}, oracleVersion{major: 9})
	if err != nil {
		t.Fatal(err)
	}
	if gotD != "NUMBER(38,15)" {
		t.Errorf("9i DOUBLE 应降级为 NUMBER(38,15), got %q", gotD)
	}
	// 10g+ 仍用 BINARY_FLOAT/DOUBLE。
	gotModern, _ := oracleType(types.Column{DBType: "DOUBLE"}, oracleVersion{major: 11})
	if gotModern != "BINARY_DOUBLE" {
		t.Errorf("11g DOUBLE 应保留 BINARY_DOUBLE, got %q", gotModern)
	}
}

func TestOracleGenerateCreate_Basic(t *testing.T) {
	cols := []types.Column{
		{Name: "ID", DBType: "BIGINT", Nullable: false},
		{Name: "NAME", DBType: "VARCHAR", Length: 100, Nullable: true},
	}
	ddl, err := oracleGenerateCreate(nil, "users", cols, []string{"ID"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, `CREATE TABLE "users"`) {
		t.Errorf("应创建 users 表, got %s", ddl)
	}
	if !strings.Contains(ddl, `"ID" NUMBER(19,0)`) {
		t.Errorf("应包含 ID 列定义, got %s", ddl)
	}
	if !strings.Contains(ddl, "NOT NULL") {
		t.Error("ID 列应包含 NOT NULL")
	}
	if !strings.Contains(ddl, `PRIMARY KEY ("ID")`) {
		t.Errorf("应包含主键约束, got %s", ddl)
	}
	if strings.Contains(ddl, "IF NOT EXISTS") {
		t.Error("Oracle 不支持 IF NOT EXISTS")
	}
}

func TestOracleGenerateCreate_WithOwner(t *testing.T) {
	cols := []types.Column{{Name: "ID", DBType: "INT", Nullable: false}}
	ddl, err := oracleGenerateCreate(nil, "SCOTT.EMP", cols, []string{"ID"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, `CREATE TABLE "SCOTT"."EMP"`) {
		t.Errorf("应带 owner 限定, got %s", ddl)
	}
}

func TestBuildMergeSQL_WithPK(t *testing.T) {
	cols := []string{"ID", "NAME", "AGE"}
	pk := []string{"ID"}
	sql := buildMergeSQLArray("users", cols, pk)
	// 数组绑定：占位符数 = 列数，每个 :n 绑定一列数组。
	if !strings.Contains(sql, ":1") || !strings.Contains(sql, ":3") {
		t.Errorf("占位符应覆盖 1..3, got %s", sql)
	}
	if strings.Contains(sql, ":4") {
		t.Errorf("数组绑定不应有第 4 个占位符, got %s", sql)
	}
	if !strings.Contains(sql, "MERGE INTO \"users\" t") {
		t.Errorf("应包含 MERGE INTO, got %s", sql)
	}
	if !strings.Contains(sql, "USING (SELECT :1 c0, :2 c1, :3 c2 FROM dual) s") {
		t.Errorf("USING 应为单个 SELECT（数组绑定）, got %s", sql)
	}
	if !strings.Contains(sql, "ON (t.\"ID\" = s.c0)") {
		t.Errorf("ON 子句应匹配主键 ID, got %s", sql)
	}
	if !strings.Contains(sql, "WHEN MATCHED THEN UPDATE SET t.\"NAME\" = s.c1, t.\"AGE\" = s.c2") {
		t.Errorf("更新子句应排除主键列, got %s", sql)
	}
	if !strings.Contains(sql, "WHEN NOT MATCHED THEN INSERT (\"ID\", \"NAME\", \"AGE\") VALUES (s.c0, s.c1, s.c2)") {
		t.Errorf("插入子句应包含所有列, got %s", sql)
	}
}

func TestBuildMergeSQL_OnlyPKColumns(t *testing.T) {
	// 表仅有主键列时不应生成 UPDATE 子句（避免更新 ON 列）。
	cols := []string{"A", "B"}
	pk := []string{"A", "B"}
	sql := buildMergeSQLArray("t", cols, pk)
	if strings.Contains(sql, "WHEN MATCHED THEN UPDATE") {
		t.Errorf("全主键表不应有 UPDATE 子句, got %s", sql)
	}
	if !strings.Contains(sql, "WHEN NOT MATCHED THEN INSERT") {
		t.Errorf("应保留 INSERT 子句, got %s", sql)
	}
}

func TestBuildInsertSQL_NoPK(t *testing.T) {
	cols := []string{"ID", "NAME"}
	sql := buildInsertSQLArray("users", cols)
	if !strings.Contains(sql, "INSERT INTO \"users\"") {
		t.Errorf("应为 INSERT 语句, got %s", sql)
	}
	if !strings.Contains(sql, "INSERT INTO \"users\" (\"ID\", \"NAME\") VALUES (:1, :2)") {
		t.Errorf("应为数组绑定版 INSERT（占位符绑定列数组）, got %s", sql)
	}
}

func TestSplitOwnerTable(t *testing.T) {
	if o, n := splitOwnerTable("SCOTT.EMP"); o != "SCOTT" || n != "EMP" {
		t.Errorf("拆分失败: %q / %q", o, n)
	}
	if o, n := splitOwnerTable("EMP"); o != "" || n != "EMP" {
		t.Errorf("无 owner 时应为空, got %q / %q", o, n)
	}
}

// 建表（oracleType）与结构预检（describeOracleColumn 读数据字典）必须产出同一份定义。
// 一旦不一致，GenerateAlter 会把目标表所有列都判为「需 MODIFY」，整库同步前预检恒失败。
// 这是 mysql2oracle CI 报「5 张表全部结构不一致」的回归测试。
func TestDescribeOracleColumn_MatchesGenerateCreate(t *testing.T) {
	tests := []struct {
		src       types.Column
		dictType  string // all_tab_columns.data_type
		charLen   int64  // all_tab_columns.char_length（字符数，非 DATA_LENGTH 字节数）
		precision int    // all_tab_columns.data_precision
		scale     int    // all_tab_columns.data_scale
	}{
		{types.Column{DBType: "BIGINT"}, "NUMBER", 0, 19, 0},
		{types.Column{DBType: "INT"}, "NUMBER", 0, 10, 0},
		{types.Column{DBType: "TINYINT", Length: 1}, "NUMBER", 0, 1, 0},
		{types.Column{DBType: "DECIMAL", Precision: 18, Scale: 4}, "NUMBER", 0, 18, 4},
		{types.Column{DBType: "VARCHAR", Length: 100}, "VARCHAR2", 100, 0, 0},
		// MySQL 源端 Length 恒为 0（go-sql-driver 未实现 Length），建表退化为 VARCHAR2(4000)
		{types.Column{DBType: "VARCHAR"}, "VARCHAR2", 4000, 0, 0},
		{types.Column{DBType: "CHAR", Length: 8}, "CHAR", 8, 0, 0},
		{types.Column{DBType: "TEXT"}, "CLOB", 0, 0, 0},
		{types.Column{DBType: "BLOB"}, "BLOB", 0, 0, 0},
		{types.Column{DBType: "DOUBLE"}, "BINARY_DOUBLE", 0, 0, 0},
		{types.Column{DBType: "FLOAT"}, "BINARY_FLOAT", 0, 0, 0},
		{types.Column{DBType: "DATETIME"}, "TIMESTAMP", 0, 0, 0},
		// Oracle 数据字典对 TIMESTAMP 列返回带默认精度的 TIMESTAMP(6)，
		// 若不做归一化，结构预检会把每个时间列都误判成不一致。
		{types.Column{DBType: "DATETIME"}, "TIMESTAMP(6)", 0, 0, 0},
		{types.Column{DBType: "DATE"}, "TIMESTAMP(9)", 0, 0, 0},
		// SQL Server 源端新增映射的类型：字典形态必须与建表定义一致。
		{types.Column{DBType: "DATETIME2"}, "TIMESTAMP(6)", 0, 0, 0},
		{types.Column{DBType: "DATETIMEOFFSET"}, "TIMESTAMP(6)", 0, 0, 0},
		{types.Column{DBType: "NVARCHAR", Length: 64}, "VARCHAR2", 64, 0, 0},
		{types.Column{DBType: "NTEXT"}, "CLOB", 0, 0, 0},
		{types.Column{DBType: "XML"}, "CLOB", 0, 0, 0},
		{types.Column{DBType: "VARBINARY", Length: 2147483645}, "BLOB", 0, 0, 0},
		{types.Column{DBType: "MONEY"}, "NUMBER", 0, 19, 4},
		{types.Column{DBType: "SMALLMONEY"}, "NUMBER", 0, 10, 4},
		{types.Column{DBType: "UNIQUEIDENTIFIER"}, "VARCHAR2", 36, 0, 0},
	}
	ver := oracleVersion{major: 12}
	for _, tt := range tests {
		created, err := oracleType(tt.src, ver)
		if err != nil {
			t.Fatalf("oracleType(%s) error: %v", tt.src.DBType, err)
		}
		readBack := describeOracleColumn(tt.dictType, tt.charLen, tt.precision, tt.scale)
		if readBack != created {
			t.Errorf("%s: 建表定义=%q，数据字典反解=%q（两者必须一致，否则预检误报）",
				tt.src.DBType, created, readBack)
		}
	}
}

// 目标端独有的类型必须能被描述出非空定义，而不是空串。
// 空串会让 GenerateAlter 无条件进入 MODIFY 分支（原 bug 的表现）。
func TestDescribeOracleColumn_NativeTypesNeverEmpty(t *testing.T) {
	cases := []string{"NUMBER", "CLOB", "NCLOB", "BLOB", "BINARY_DOUBLE",
		"BINARY_FLOAT", "DATE", "TIMESTAMP", "RAW", "LONG"}
	for _, c := range cases {
		if got := describeOracleColumn(c, 0, 0, 0); got == "" {
			t.Errorf("describeOracleColumn(%s) 返回空串，会使结构预检误报", c)
		}
	}
}

// 带时区的 TIMESTAMP 与不带时区的 TIMESTAMP 并不等价，不能被归一化掉，
// 否则真实的结构差异会被预检静默放过。
func TestDescribeOracleColumn_KeepsTimeZoneTypes(t *testing.T) {
	cases := map[string]string{
		"TIMESTAMP(6) WITH TIME ZONE":       "TIMESTAMP(6) WITH TIME ZONE",
		"TIMESTAMP(6) WITH LOCAL TIME ZONE": "TIMESTAMP(6) WITH LOCAL TIME ZONE",
	}
	for in, want := range cases {
		if got := describeOracleColumn(in, 0, 0, 0); got != want {
			t.Errorf("describeOracleColumn(%q) = %q, want %q", in, got, want)
		}
	}
	// 纯 TIMESTAMP(n) 归一为 TIMESTAMP
	for _, in := range []string{"TIMESTAMP(6)", "TIMESTAMP(9)", "TIMESTAMP"} {
		if got := describeOracleColumn(in, 0, 0, 0); got != "TIMESTAMP" {
			t.Errorf("describeOracleColumn(%q) = %q, want TIMESTAMP", in, got)
		}
	}
}

// Oracle 目标端不生成 BOOLEAN 列，bool 源值（SQL Server BIT / PG BOOLEAN）必须在写入前
// 转成 1/0，避免 go-ora 用 EncodeBool 的二进制格式绑定 NUMBER 列。
func TestCoerceBoolToInt(t *testing.T) {
	rows := [][]interface{}{
		{int64(1), true, "x"},
		{int64(2), false, nil},
	}
	got := coerceBoolToInt(rows)
	if v, ok := got[0][1].(int64); !ok || v != 1 {
		t.Errorf("true 应转为 int64(1), got %#v", got[0][1])
	}
	if v, ok := got[1][1].(int64); !ok || v != 0 {
		t.Errorf("false 应转为 int64(0), got %#v", got[1][1])
	}
	// 非 bool 单元格保持原样（含 nil）
	if got[0][0] != int64(1) || got[0][2] != "x" || got[1][2] != nil {
		t.Errorf("非 bool 单元格被改动: %#v", got)
	}
	// 原入参不能被就地修改
	if _, ok := rows[0][1].(bool); !ok {
		t.Errorf("入参被就地修改，应复制后转换")
	}
}

// 没有 bool 时不应复制行切片（大批量同步的热路径）。
func TestCoerceBoolToInt_NoCopyWithoutBool(t *testing.T) {
	rows := [][]interface{}{{int64(1), "a"}, {int64(2), nil}}
	got := coerceBoolToInt(rows)
	if len(got) != len(rows) || &got[0][0] != &rows[0][0] {
		t.Errorf("无 bool 时应原样返回同一份切片，避免无谓分配")
	}
}

// 复现 mysql→oracle 的 T_TYPES：C_BIN 被 normalizeMySQL 转成 string，
// go-ora 绑到 BLOB 列时按 hex 解析报 ORA-01465。按目标列类型转回 []byte 后二进制无损。
func TestCoerceBinaryColumns(t *testing.T) {
	raw := "\x00\x01\x02\xff\xfe\x07"
	rows := [][]interface{}{
		{int64(1), raw, "raw-str", "text", "vc"},
		{int64(2), nil, nil, "text2", "vc2"},
	}
	// 列 0=ID(NUMBER) 1=C_BIN(BLOB) 2=C_RAW(RAW(16)) 3=C_TXT(CLOB) 4=C_VC(VARCHAR2)
	got := coerceBinaryColumns(rows, map[int]bool{1: true, 2: true})

	b, ok := got[0][1].([]byte)
	if !ok || !bytes.Equal(b, []byte(raw)) {
		t.Errorf("BLOB 列 string 应无损转为 []byte, got %#v", got[0][1])
	}
	b2, ok := got[0][2].([]byte)
	if !ok || !bytes.Equal(b2, []byte("raw-str")) {
		t.Errorf("RAW 列 string 应无损转为 []byte, got %#v", got[0][2])
	}
	if got[0][3] != "text" || got[0][4] != "vc" {
		t.Errorf("非二进制列不应被改动: %#v", got[0])
	}
	if got[1][1] != nil || got[1][2] != nil {
		t.Errorf("nil 应保持 nil: %#v", got[1])
	}
	if rows[0][1] != raw {
		t.Errorf("入参被就地修改，应复制后转换")
	}
}

func TestCoerceBinaryColumns_NoBinaryColumns(t *testing.T) {
	rows := [][]interface{}{{int64(1), "a"}}
	got := coerceBinaryColumns(rows, nil)
	if len(got) != len(rows) || &got[0][0] != &rows[0][0] {
		t.Errorf("无二进制列时应原样返回同一份切片，避免无谓分配")
	}
}

// 已是 []byte 的值不应被重复包装，否则会破坏内容。
func TestCoerceBinaryColumns_AlreadyBytes(t *testing.T) {
	want := []byte{0xde, 0xad}
	got := coerceBinaryColumns([][]interface{}{{want}}, map[int]bool{0: true})
	if b, ok := got[0][0].([]byte); !ok || !bytes.Equal(b, want) {
		t.Errorf("已是 []byte 的值应保持原样, got %#v", got[0][0])
	}
}

// go-ora 把 BINARY_FLOAT/BINARY_DOUBLE 与 CLOB/BLOB 上报为内部 TNSType 名，
// 必须在源端归一，否则目标方言生成 DDL 时会报「未知源类型」（init 阶段失败）。
func TestNormalizeOracleDBType(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		// 浮点内部名
		{"IBDouble", "BINARY_DOUBLE"},
		{"IBFloat", "BINARY_FLOAT"},
		{"BDouble", "BINARY_DOUBLE"},
		{"BFloat", "BINARY_FLOAT"},
		// LOB 内部名：INLINE 模式下 CLOB/BLOB 被驱动改写成这两个
		{"LongVarChar", "CLOB"},
		{"LongRaw", "BLOB"},
		{"LongVarRaw", "BLOB"},
		// 非 INLINE 模式的 Locator 名
		{"OCIClobLocator", "CLOB"},
		{"OCIBlobLocator", "BLOB"},
		// 大小写与括号形态也应命中
		{"ibdouble", "BINARY_DOUBLE"},
		{"IBDOUBLE(53)", "BINARY_DOUBLE"},
		{"longvarchar", "CLOB"},
		// 标准名与其它内部名保持原样，避免误伤
		{"NUMBER", "NUMBER"},
		{"OCIDATE", "OCIDATE"},
		{"VARCHAR2", "VARCHAR2"},
		{"LONG", "LONG"},
		// 带空格的 LONG RAW 是标准名，不能与内部名 LongRaw 混为一谈
		{"LONG RAW", "LONG RAW"},
	}
	for _, c := range cases {
		if got := normalizeOracleDBType(c.in); got != c.want {
			t.Errorf("normalizeOracleDBType(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// go-ora 把 VARCHAR2 也上报为 TNSType CHAR，必须用数据字典的 DATA_TYPE 纠正，
// 否则 oracle2pg 的 init 会把 VARCHAR2(n) 建成定长 CHAR(n)，
// 且 full 的结构预检会把源侧 CHAR(n) 与目标读回的 bpchar→VARCHAR(n) 判成不一致。
func TestOracleDictCharType(t *testing.T) {
	cases := []struct {
		dataType string
		charLen  int64
		wantType string
		wantLen  int64
		wantOK   bool
	}{
		{"VARCHAR2", 64, "VARCHAR2", 64, true},
		{"NVARCHAR2", 32, "NVARCHAR2", 32, true},
		{"CHAR", 10, "CHAR", 10, true},
		{"NCHAR", 5, "NCHAR", 5, true},
		{"varchar2", 255, "VARCHAR2", 255, true},
		{"NUMBER", 0, "", 0, false},
		{"TIMESTAMP(6)", 0, "", 0, false},
		{"CLOB", 0, "", 0, false},
	}
	for _, c := range cases {
		dbType, length, ok := oracleDictCharType(c.dataType, c.charLen)
		if ok != c.wantOK || dbType != c.wantType || length != c.wantLen {
			t.Errorf("oracleDictCharType(%q, %d) = (%q, %d, %v), want (%q, %d, %v)",
				c.dataType, c.charLen, dbType, length, ok, c.wantType, c.wantLen, c.wantOK)
		}
	}
}

func TestSplitOracleTableRef(t *testing.T) {
	cases := []struct {
		ref        string
		wantSchema string
		wantTable  string
	}{
		{"T_ANCHOR", "", "T_ANCHOR"},
		{"GODBSYNC.T_ANCHOR", "GODBSYNC", "T_ANCHOR"},
		{`"GODBSYNC"."T_ANCHOR"`, "GODBSYNC", "T_ANCHOR"},
	}
	for _, c := range cases {
		schema, table := splitOracleTableRef(c.ref)
		if schema != c.wantSchema || table != c.wantTable {
			t.Errorf("splitOracleTableRef(%q) = (%q, %q), want (%q, %q)",
				c.ref, schema, table, c.wantSchema, c.wantTable)
		}
	}
}

// oracleDictTestDriver 是单测专用的 database/sql 驱动，避免为测 DB 路径新增 sqlmock 依赖。
// DSN 决定场景：ok / nocase 返回数据字典结果，dict-error 让字典查询失败（验证回退）。
type oracleDictTestDriver struct{}

func init() {
	sql.Register("godbsync-oracle-dict-test", &oracleDictTestDriver{})
}

func (d *oracleDictTestDriver) Open(dsn string) (driver.Conn, error) {
	return &oracleDictTestConn{scenario: dsn}, nil
}

type oracleDictTestConn struct{ scenario string }

func (c *oracleDictTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}
func (c *oracleDictTestConn) Close() error { return nil }
func (c *oracleDictTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("not supported")
}

func (c *oracleDictTestConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "all_tab_columns") {
		if c.scenario == "dict-error" {
			return nil, errors.New("ORA-00942: table or view does not exist")
		}
		return &oracleDictTestRows{
			cols:    []string{"COLUMN_NAME", "DATA_TYPE", "CHAR_LENGTH"},
			dbTypes: []string{"VARCHAR2", "VARCHAR2", "NUMBER"},
			lengths: []int64{32, 32, 22},
			data:    oracleDictTestData(c.scenario),
		}, nil
	}
	// TableColumns 的 "SELECT * FROM <table> WHERE 1=0"：
	// 模拟 go-ora 把 VARCHAR2 也上报成 CHAR（长度取 MaxCharLen）。
	return &oracleDictTestRows{
		cols:    []string{"NAME", "K2"},
		dbTypes: []string{"CHAR", "CHAR"},
		lengths: []int64{256, 64},
		data:    nil, // WHERE 1=0 不返回行
	}, nil
}

func oracleDictTestData(scenario string) [][]driver.Value {
	if scenario == "nocase" {
		return [][]driver.Value{{"name", "varchar2", int64(10)}, {"K2", "CHAR", int64(32)}}
	}
	return [][]driver.Value{{"NAME", "VARCHAR2", int64(64)}, {"K2", "CHAR", int64(32)}}
}

type oracleDictTestRows struct {
	cols    []string
	dbTypes []string
	lengths []int64
	data    [][]driver.Value
	pos     int
}

func (r *oracleDictTestRows) Columns() []string { return r.cols }
func (r *oracleDictTestRows) Close() error      { return nil }
func (r *oracleDictTestRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.pos])
	r.pos++
	return nil
}
func (r *oracleDictTestRows) ColumnTypeDatabaseTypeName(i int) string { return r.dbTypes[i] }
func (r *oracleDictTestRows) ColumnTypeLength(i int) (int64, bool)    { return r.lengths[i], true }

// TestTableColumnsEnrichedFromDict 覆盖「驱动上报 → 数据字典校正」的完整路径：
// 成功时 NAME 从 CHAR(256) 纠正为 VARCHAR2(64)；列名/类型大小写不敏感；
// 字典不可见时保留驱动原值；schema 限定表名也能取到字典结果。
func TestTableColumnsEnrichedFromDict(t *testing.T) {
	cases := []struct {
		name, dsn, table string
		wantType         map[string]string
		wantLen          map[string]int64
	}{
		{
			name:     "校正 VARCHAR2 并保留真 CHAR",
			dsn:      "ok",
			table:    "T_ANCHOR",
			wantType: map[string]string{"NAME": "VARCHAR2", "K2": "CHAR"},
			wantLen:  map[string]int64{"NAME": 64, "K2": 32},
		},
		{
			name:     "字典返回小写列名与类型",
			dsn:      "nocase",
			table:    "GODBSYNC.T_ANCHOR",
			wantType: map[string]string{"NAME": "VARCHAR2", "K2": "CHAR"},
			wantLen:  map[string]int64{"NAME": 10, "K2": 32},
		},
		{
			name:     "字典查询失败回退驱动值",
			dsn:      "dict-error",
			table:    "T_ANCHOR",
			wantType: map[string]string{"NAME": "CHAR", "K2": "CHAR"},
			wantLen:  map[string]int64{"NAME": 256, "K2": 64},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, err := sql.Open("godbsync-oracle-dict-test", c.dsn)
			if err != nil {
				t.Fatalf("sql.Open 失败: %v", err)
			}
			defer db.Close()
			cols, err := TableColumns(db, c.table)
			if err != nil {
				t.Fatalf("TableColumns 失败: %v", err)
			}
			if len(cols) != 2 {
				t.Fatalf("列数 = %d, want 2", len(cols))
			}
			for _, col := range cols {
				if got := col.DBType; got != c.wantType[col.Name] {
					t.Errorf("列 %s DBType = %q, want %q", col.Name, got, c.wantType[col.Name])
				}
				if got := col.Length; got != c.wantLen[col.Name] {
					t.Errorf("列 %s Length = %d, want %d", col.Name, got, c.wantLen[col.Name])
				}
			}
		})
	}
}
