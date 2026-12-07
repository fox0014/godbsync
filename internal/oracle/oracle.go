package oracle

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "github.com/sijms/go-ora/v2"
	"github.com/sirupsen/logrus"

	"godbsync/internal/dialect"
	"godbsync/internal/types"
)

func init() {
	dialect.RegisterReader("oracle", func() dialect.Reader { return &Reader{} })
}

// oracleArrayBinding 控制是否对 Oracle 目标写入使用「数组绑定」(array binding)。
// 默认开启以获得更优的批量写入性能；若所用 go-ora 版本/环境对数组绑定支持异常
// （执行报错或产生异常数据），可经 SetArrayBinding(false) 关闭，回退到已验证的
// UNION ALL 行展开写法。关闭后即便数组绑定报错也不会再尝试，直接走传统路径。
var oracleArrayBinding = true

// oracleLog 为 Oracle 方言包内的日志器，由 cmd 在启动时注入（复用主日志格式）。
var oracleLog = logrus.StandardLogger()

// SetArrayBinding 设置是否启用 Oracle 数组绑定（默认 true）。
func SetArrayBinding(enable bool) { oracleArrayBinding = enable }

// SetLogger 注入日志器，使回退告警与主程序日志格式一致。
func SetLogger(l *logrus.Logger) {
	if l != nil {
		oracleLog = l
	}
}

// Reader 实现 dialect.Reader 接口，封装 Oracle 源数据库的读取操作。
type Reader struct{}

func (r *Reader) Dialect() string { return "oracle" }

func (r *Reader) Open(dsn string) (*sql.DB, error) { return Open(dsn) }

func (r *Reader) TableColumns(db *sql.DB, tableRef string) ([]types.Column, error) {
	return TableColumns(db, tableRef)
}

func (r *Reader) PrimaryKey(db *sql.DB, schema, table string) []string {
	return PrimaryKey(db, schema, table)
}

func (r *Reader) RowCount(db *sql.DB, tableRef, where string, args []interface{}) (int64, error) {
	return RowCount(db, tableRef, where, args)
}

func (r *Reader) ScanRow(rows *sql.Rows, n int) ([]interface{}, error) {
	return ScanRow(rows, n)
}

func (r *Reader) Placeholder(n int) string {
	return fmt.Sprintf(":%d", n)
}

func (r *Reader) QuoteIdentifier(name string) string {
	return `"` + name + `"`
}

// SamplePKQuery 按主键有序抽样：Oracle 用 ROWNUM 伪列分页。
// 必须三层嵌套：最内层 ORDER BY 排序，中层在已排序结果上分配 ROWNUM 并截断上界，最外层按下界过滤。
// 若把 ORDER BY 与 ROWNUM 写在同一层，ROWNUM 会在排序之前分配，导致取到错乱的区间。
// ROWNUM 兼容 9i/10g/11g（OFFSET/FETCH 需 12c+），覆盖面更广。
func (r *Reader) SamplePKQuery(tableRef string, orderCols []string, offset, limit int64) string {
	cols := make([]string, len(orderCols))
	for i, c := range orderCols {
		cols[i] = r.QuoteIdentifier(c)
	}
	sel := strings.Join(cols, ", ")
	return fmt.Sprintf(
		"SELECT %s FROM (SELECT %s, ROWNUM AS RN FROM (SELECT %s FROM %s ORDER BY %s) WHERE ROWNUM <= %d) WHERE RN > %d",
		sel, sel, sel, tableRef, sel, offset+limit, offset)
}

func (r *Reader) SupportsRowID() bool { return true }

func (r *Reader) Normalize(v interface{}, dbType string) interface{} { return normalize(v) }

func (r *Reader) IsTimeType(dbType string) bool { return isTimeType(dbType) }

func (r *Reader) IsNumericType(dbType string) bool { return isNumericType(dbType) }

// ListTables 枚举 Oracle 源库（owner）下所有表，用于通配符 * 整库同步展开。
// owner 为空时枚举当前用户拥有的表（user_tables），否则按 all_tables 属主过滤。
func (r *Reader) ListTables(db *sql.DB, schema string) ([]string, error) {
	var q string
	var args []interface{}
	if schema == "" {
		q = `SELECT table_name FROM user_tables ORDER BY table_name`
	} else {
		q = `SELECT table_name FROM all_tables WHERE UPPER(owner) = UPPER(:1) ORDER BY table_name`
		args = []interface{}{schema}
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("枚举 Oracle 源库表失败: %w", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

// Open 打开一个 Oracle 连接。
// go-ora 是纯 Go 实现的 Oracle 驱动，无需安装 Oracle 客户端。
func Open(dsn string) (*sql.DB, error) {
	db, err := sql.Open("oracle", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 Oracle 连接失败: %w", err)
	}
	// go-ora 建议在 Open 后做一次 Ping 以尽早发现连接问题。
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("连接 Oracle 失败(Ping): %w", err)
	}
	return db, nil
}

// normalizeOracleDBType 把 go-ora 驱动上报的内部 TNSType 名归一为 Oracle 标准 SQL 类型名。
//
// go-ora 的 ColumnType.DatabaseTypeName() 返回的是驱动内部枚举名，而非标准类型名，
// 主要出现在两类列上：
//   - 浮点：BINARY_FLOAT/BINARY_DOUBLE 上报为 BFloat/BDouble/IBFloat/IBDouble；
//   - LOB：INLINE 模式下 CLOB/BLOB 被驱动改写成 LongVarChar/LongRaw
//     （见 go-ora command.go 的 writeDefine），非 INLINE 模式则是 OCIClobLocator/OCIBlobLocator。
//
// 若原样透传到 types.Column.DBType，目标方言的 DDL 映射会因不认识该名字而报
// 「未知源类型」。在源端统一翻译一次，oracle 作源的所有方向都受益。
// 非上述名字保持原样，避免误伤 OCIDATE 等其它由上层专门处理的内部名。
func normalizeOracleDBType(dbType string) string {
	base := dbType
	if i := strings.Index(base, "("); i >= 0 {
		base = base[:i]
	}
	switch strings.ToUpper(strings.TrimSpace(base)) {
	case "BFLOAT", "IBFLOAT":
		return "BINARY_FLOAT"
	case "BDOUBLE", "IBDOUBLE":
		return "BINARY_DOUBLE"
	case "LONGVARCHAR", "OCICLOBLOCATOR":
		return "CLOB"
	case "LONGRAW", "LONGVARRAW", "OCIBLOBLOCATOR":
		return "BLOB"
	}
	return dbType
}

// enrichOracleCharTypesFromDict 用数据字典校正源表字符列的类型与长度。
//
// go-ora 在 define 阶段把 Oracle VARCHAR2 也上报为 TNSType CHAR（并给出 MaxCharLen），
// ColumnTypeDatabaseTypeName() 因而返回 "CHAR"。若原样透传，目标方言会把
// VARCHAR2(64) 误建成定长 CHAR(64)（尾空格填充），且 PG 结构预检时目标读回的
// bpchar 又会被反解成 VARCHAR(64)，与源侧的 CHAR(64) 对不上，触发假差异。
//
// all_tab_columns.DATA_TYPE 才是列的真实 SQL 类型，CHAR_LENGTH 是字符数
// （DATA_LENGTH 在 AL32UTF8 下是字节数）。查询失败或无权限时保持驱动原值，
// 行为与修复前一致，避免影响临时表等数据字典不可见的场景。
func enrichOracleCharTypesFromDict(db *sql.DB, tableRef string, cols []types.Column) {
	schema, table := splitOracleTableRef(tableRef)
	if table == "" {
		return
	}
	up := strings.ToUpper(table)
	const qCurrent = `SELECT column_name, data_type, NVL(char_length, 0)
	                  FROM all_tab_columns
	                  WHERE table_name = :1
	                    AND owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')`
	const qByOwner = `SELECT column_name, data_type, NVL(char_length, 0)
	                  FROM all_tab_columns
	                  WHERE table_name = :1 AND owner = :2`
	var (
		rows *sql.Rows
		err  error
	)
	if schema == "" {
		rows, err = db.Query(qCurrent, up)
	} else {
		rows, err = db.Query(qByOwner, up, strings.ToUpper(schema))
	}
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var name, dataType string
		var charLen int64
		if err := rows.Scan(&name, &dataType, &charLen); err != nil {
			return
		}
		dbType, length, ok := oracleDictCharType(dataType, charLen)
		if !ok {
			continue
		}
		for i := range cols {
			if strings.EqualFold(cols[i].Name, name) {
				cols[i].DBType = dbType
				if length > 0 {
					cols[i].Length = length
				}
			}
		}
	}
}

// splitOracleTableRef 拆分 SCHEMA.TABLE / "SCHEMA"."TABLE" / TABLE 三种引用形态。
func splitOracleTableRef(ref string) (schema, table string) {
	ref = strings.TrimSpace(ref)
	if i := strings.LastIndex(ref, "."); i >= 0 {
		return strings.Trim(ref[:i], `"`), strings.Trim(ref[i+1:], `"`)
	}
	return "", strings.Trim(ref, `"`)
}

// oracleDictCharType 把 ALL_TAB_COLUMNS 的字符类型归一成驱动可用的 DBType。
// 非字符列返回 ok=false，保持驱动上报的类型不动（浮动/LOB 已由 normalizeOracleDBType 处理）。
func oracleDictCharType(dataType string, charLen int64) (dbType string, length int64, ok bool) {
	t := strings.ToUpper(strings.TrimSpace(dataType))
	switch t {
	case "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR":
		return t, charLen, true
	}
	return "", 0, false
}

// TableColumns 读取 Oracle 源表的列元数据。
// 通过 "SELECT * FROM <table> WHERE 1=0" 获取列类型，避免依赖 DBA 视图权限。
func TableColumns(db *sql.DB, table string) ([]types.Column, error) {
	rows, err := db.Query(fmt.Sprintf("SELECT * FROM %s WHERE 1=0", table))
	if err != nil {
		return nil, fmt.Errorf("读取表 %s 列元数据失败: %w", table, err)
	}
	defer rows.Close()

	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("获取表 %s 列类型失败: %w", table, err)
	}
	cols := make([]types.Column, 0, len(cts))
	for _, ct := range cts {
		c := types.Column{Name: ct.Name(), DBType: normalizeOracleDBType(ct.DatabaseTypeName())}
		if length, ok := ct.Length(); ok {
			c.Length = length
		}
		if prec, scale, ok := ct.DecimalSize(); ok {
			c.Precision = int(prec)
			c.Scale = int(scale)
		}
		if nullable, ok := ct.Nullable(); ok {
			c.Nullable = nullable
		}
		cols = append(cols, c)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("表 %s 未返回任何列，请确认表名是否正确", table)
	}
	enrichOracleCharTypesFromDict(db, table, cols)
	return cols, nil
}

// PrimaryKey 查询 Oracle 表的主键列（按位置排序）。
// 当 owner 为空时，使用 user_constraints / user_cons_columns（当前用户拥有的表）；
// 当指定 owner 时（表属于其他 schema），改用 all_constraints / all_cons_columns 并按属主过滤，
// 以便在没有 DBA 权限、仅对源表有 SELECT 权限的场景下也能取到主键。
// 若查询失败或表无主键，返回空切片。
func PrimaryKey(db *sql.DB, owner, table string) []string {
	var q string
	var args []interface{}
	if owner == "" {
		q = `SELECT cc.column_name
			FROM user_constraints c
			JOIN user_cons_columns cc ON c.constraint_name = cc.constraint_name
			WHERE c.constraint_type = 'P' AND c.table_name = :1
			ORDER BY cc.position`
		args = []interface{}{table}
	} else {
		q = `SELECT cc.column_name
			FROM all_constraints c
			JOIN all_cons_columns cc ON c.owner = cc.owner AND c.constraint_name = cc.constraint_name
			WHERE c.constraint_type = 'P' AND c.owner = :1 AND c.table_name = :2
			ORDER BY cc.position`
		args = []interface{}{owner, table}
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var pk []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil
		}
		pk = append(pk, col)
	}
	return pk
}

// RowCount 统计 Oracle 表行数，可附带 WHERE 条件与参数（Oracle 占位符 :1/:2）。
// where 为空时不追加 WHERE 子句。
func RowCount(db *sql.DB, tableRef, where string, args []interface{}) (int64, error) {
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s", tableRef)
	if where != "" {
		q += " WHERE " + where
	}
	var n int64
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计表 %s 行数失败: %w", tableRef, err)
	}
	return n, nil
}

// ScanRow 将当前行扫描为 []interface{}，保留驱动解码出的原生 Go 值。
// 注意：database/sql 在 Scan 时会拷贝数据，因此返回的值可安全跨行保留。
func ScanRow(rows *sql.Rows, n int) ([]interface{}, error) {
	vals := make([]interface{}, n)
	ptrs := make([]interface{}, n)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	return vals, nil
}

// normalize 将扫描出的驱动原生值规整为目标驱动能可靠绑定的基础类型。
// 对于 go-ora 可能返回的 big.Int/自定义 decimal 等类型，转为其字符串表示，
// 由目标驱动在写入时按列类型完成转换，从而完整保留精度。
func normalize(v interface{}) interface{} {
	switch v.(type) {
	case nil, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
		float32, float64, string, []byte, bool, time.Time:
		return v
	default:
		return fmt.Sprintf("%v", v)
	}
}

func isTimeType(dbType string) bool {
	t := strings.ToUpper(dbType)
	base := t
	if i := strings.Index(t, "("); i >= 0 {
		base = t[:i]
	}
	switch base {
	case "DATE", "TIMESTAMP", "TIMESTAMP_WITH_TZ", "TIMESTAMP_WITH_LOCAL_TZ", "DATETIME",
		"OCIDATE", "TIMESTAMPDTY", "TIMESTAMPTZ_DTY", "TIMESTAMPELTZ",
		"TIMESTAMPLTZ_DTY", "TIMESTAMPTZ", "TIMETZ":
		return true
	}
	return false
}

func isNumericType(dbType string) bool {
	t := strings.ToUpper(dbType)
	base := t
	if i := strings.Index(t, "("); i >= 0 {
		base = t[:i]
	}
	switch base {
	case "NUMBER", "NUMERIC", "FLOAT", "BINARY_FLOAT", "BINARY_DOUBLE", "DOUBLE", "DOUBLE PRECISION", "REAL",
		"BFLOAT", "BDOUBLE", "IBFLOAT", "IBDOUBLE":
		return true
	}
	return false
}

// ----------------------------------------------------------------
// Writer 实现（Oracle 作为同步目标端）
// ----------------------------------------------------------------

func init() {
	// oracle 包同时提供 Reader（作为源端）与 Writer（作为目标端）。
	dialect.RegisterWriter("oracle", func() dialect.Writer { return &Writer{} })
}

// Writer 实现 dialect.Writer 接口，封装 Oracle 目标数据库的写入操作。
type Writer struct{}

func (w *Writer) Dialect() string { return "oracle" }

func (w *Writer) Open(dsn string) (*sql.DB, error) { return Open(dsn) }

func (w *Writer) BulkUpsert(ctx context.Context, db *sql.DB, target string, cols []string, rows [][]interface{}, upsert bool) (int64, error) {
	return oracleBulkUpsert(ctx, db, target, cols, rows, upsert)
}

// oracleDeleteMaxParams 是 Oracle 单条语句的绑定参数上限。
// IN 列表超过 1000 项会报 ORA-01795；多列主键展开成 OR 条件时同样受表达式数量限制，
// 故统一按 1000 折算块大小（单块行数 = 1000 / 主键列数）。
const oracleDeleteMaxParams = 1000

// DeleteByPKs 按主键批量删除目标端行（dialect.RowDeleter 可选扩展，供 mirror 对账修复使用）。
func (w *Writer) DeleteByPKs(ctx context.Context, db *sql.DB, target string, pkCols []string, keys [][]interface{}) (int64, error) {
	return dialect.DeleteByPKsChunked(ctx, db, target, pkCols, keys, quoteID, w.Placeholder, oracleDeleteMaxParams)
}

func (w *Writer) Truncate(db *sql.DB, table string) error { return oracleTruncate(db, table) }

func (w *Writer) TableExists(db *sql.DB, database, table string) (bool, error) {
	return oracleTableExists(db, database, table)
}

func (w *Writer) ExecDDL(db *sql.DB, ddl string) error { return oracleExecDDL(db, ddl) }

func (w *Writer) GenerateCreate(db *sql.DB, table string, cols []types.Column, pk []string) (string, error) {
	return oracleGenerateCreate(db, table, cols, pk)
}

func (w *Writer) RowCount(db *sql.DB, table string) (int64, error) { return oracleRowCount(db, table) }

func (w *Writer) PrimaryKey(db *sql.DB, database, table string) []string {
	owner, name := splitOwnerTable(table)
	if owner == "" {
		owner = database
	}
	return PrimaryKey(db, owner, name)
}

func (w *Writer) QuoteIdentifier(name string) string { return `"` + name + `"` }

func (w *Writer) Placeholder(n int) string { return fmt.Sprintf(":%d", n) }

// oracleTruncate 清空 Oracle 目标表（支持 owner.table 形式）。
func oracleTruncate(db *sql.DB, table string) error {
	q := "TRUNCATE TABLE " + quoteID(table)
	if _, err := db.Exec(q); err != nil {
		return fmt.Errorf("清空表 %s 失败: %w", table, err)
	}
	return nil
}

// oracleTableExists 判断 Oracle 目标表是否存在。
func oracleTableExists(db *sql.DB, database, table string) (bool, error) {
	owner, name := splitOwnerTable(table)
	if owner == "" {
		owner = database
	}
	var n int
	var err error
	if owner == "" {
		q := `SELECT COUNT(*) FROM user_tables WHERE TABLE_NAME = :1`
		err = db.QueryRow(q, strings.ToUpper(name)).Scan(&n)
	} else {
		q := `SELECT COUNT(*) FROM all_tables WHERE OWNER = :1 AND TABLE_NAME = :2`
		err = db.QueryRow(q, strings.ToUpper(owner), strings.ToUpper(name)).Scan(&n)
	}
	if err != nil {
		return false, fmt.Errorf("查询表 %s 是否存在失败: %w", table, err)
	}
	return n > 0, nil
}

// oracleExecDDL 在 Oracle 目标库执行一条 DDL。
func oracleExecDDL(db *sql.DB, ddl string) error {
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("执行 DDL 失败: %w\nDDL: %s", err, ddl)
	}
	return nil
}

// oracleRowCount 返回 Oracle 目标表当前行数。
func oracleRowCount(db *sql.DB, table string) (int64, error) {
	var n int64
	q := "SELECT COUNT(*) FROM " + quoteID(table)
	if err := db.QueryRow(q).Scan(&n); err != nil {
		return 0, fmt.Errorf("统计目标表 %s 行数失败: %w", table, err)
	}
	return n, nil
}

// oracleVersion 记录目标 Oracle 服务端版本，用于按版本自动降级 DDL（如 9i 无 BINARY_FLOAT/DOUBLE）。
type oracleVersion struct{ major, minor, patch int }

// atLeast 判断版本是否不低于 major.minor.patch。
func (v oracleVersion) atLeast(major, minor, patch int) bool {
	if v.major != major {
		return v.major > major
	}
	if v.minor != minor {
		return v.minor > minor
	}
	return v.patch >= patch
}

// oracleVerCache 按 *sql.DB 缓存探测到的版本，避免每次建表都查版本视图。
var oracleVerCache sync.Map

// detectOracleVersion 探测目标 Oracle 版本（缓存于 db 指针）。
// db 为 nil（如测试）或探测失败时使用现代版本默认值，保证已测的 12c 路径不变。
// product_component_version 为 PUBLIC 可读的目录视图，任意连接用户均可查询。
func detectOracleVersion(db *sql.DB) oracleVersion {
	def := oracleVersion{major: 12, minor: 0, patch: 0}
	if db == nil {
		return def
	}
	if v, ok := oracleVerCache.Load(db); ok {
		return v.(oracleVersion)
	}
	v := def
	var raw string
	if err := db.QueryRow("SELECT version FROM product_component_version WHERE product LIKE 'Oracle Database%'").Scan(&raw); err == nil {
		if parsed, ok := parseOracleVersion(raw); ok {
			v = parsed
		}
	}
	oracleVerCache.Store(db, v)
	return v
}

// parseOracleVersion 解析 Oracle 版本串（如 "19.0.0.0.0"、"11.2.0.4.0"、"9.2.0.8.0"）。
func parseOracleVersion(raw string) (oracleVersion, bool) {
	nums := strings.Split(raw, ".")
	var v oracleVersion
	if len(nums) >= 1 {
		fmt.Sscanf(nums[0], "%d", &v.major)
	}
	if len(nums) >= 2 {
		fmt.Sscanf(nums[1], "%d", &v.minor)
	}
	if len(nums) >= 3 {
		fmt.Sscanf(nums[2], "%d", &v.patch)
	}
	if v.major == 0 {
		return v, false
	}
	return v, true
}

// oracleGenerateCreate 根据源列元数据（MySQL 等来源）生成 Oracle 的 CREATE TABLE 语句。
// db 为目标库连接，用于按版本自动降级类型（9i 无 BINARY_FLOAT/DOUBLE 时改用 NUMBER）。
// Oracle 不支持 IF NOT EXISTS，调用方（ensureTable）会先判定表不存在再执行。
func oracleGenerateCreate(db *sql.DB, table string, cols []types.Column, pk []string) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("表 %s 没有任何列，无法生成建表语句", table)
	}
	ver := detectOracleVersion(db)
	owner, name := splitOwnerTable(table)
	defs := make([]string, 0, len(cols)+1)
	pkSet := make(map[string]bool, len(pk))
	for _, k := range pk {
		pkSet[strings.ToUpper(k)] = true
	}

	for _, c := range cols {
		mt, err := oracleType(c, ver)
		if err != nil {
			return "", err
		}
		line := fmt.Sprintf("  \"%s\" %s", c.Name, mt)
		if !c.Nullable {
			line += " NOT NULL"
		}
		defs = append(defs, line)
	}

	if len(pk) > 0 {
		quoted := make([]string, 0, len(pk))
		for _, k := range pk {
			quoted = append(quoted, fmt.Sprintf("\"%s\"", k))
		}
		defs = append(defs, fmt.Sprintf("  PRIMARY KEY (%s)", strings.Join(quoted, ", ")))
	}

	tableName := name
	if owner != "" {
		tableName = owner + "\".\"" + name
	}
	body := strings.Join(defs, ",\n")
	return fmt.Sprintf("CREATE TABLE \"%s\" (\n%s\n)", tableName, body), nil
}

// GenerateAlter 比对目标表（已存在）现有列与映射后的源列，生成使其一致的 ALTER TABLE 语句。
// 仅处理「目标缺列（ADD）」与「列类型不一致（MODIFY）」两类差异；
// 目标多出而源没有的列不参与（避免误删业务列）。只读目标库、不执行 DDL。
// 返回空字符串表示结构一致。供整库同步前结构预检：发现不一致由调用方打印并退出。
func (w *Writer) GenerateAlter(db *sql.DB, table string, srcCols []types.Column) (string, error) {
	tgtTypes, err := oracleTargetColumnTypes(db, table)
	if err != nil {
		return "", fmt.Errorf("读取目标表 %s 现有列失败: %w", table, err)
	}
	ver := detectOracleVersion(db)
	qT := w.QuoteIdentifier(table)
	var stmts []string
	for _, sc := range srcCols {
		want, e := oracleType(sc, ver)
		if e != nil {
			return "", e
		}
		qC := w.QuoteIdentifier(sc.Name)
		have, ok := tgtTypes[strings.ToUpper(sc.Name)]
		if !ok {
			line := fmt.Sprintf("ALTER TABLE %s ADD (%s %s", qT, qC, want)
			if !sc.Nullable {
				line += " NOT NULL"
			}
			line += ")"
			stmts = append(stmts, line+";")
			continue
		}
		if have != want {
			line := fmt.Sprintf("ALTER TABLE %s MODIFY (%s %s", qT, qC, want)
			if !sc.Nullable {
				line += " NOT NULL"
			}
			line += ")"
			stmts = append(stmts, line+";")
		}
	}
	return strings.Join(stmts, "\n"), nil
}

// oracleTargetColumnTypes 从数据字典读取目标表已有列，返回「列名(大写) → 规范类型定义」。
//
// 不能用 oracleType 反向解析目标列：那个函数是「源方言类型名 → Oracle 定义」的单向映射，
// NUMBER / CLOB / BINARY_DOUBLE 等 Oracle 自身类型名落进 default 分支会返回 error，
// 调用方只会得到空串，于是每一列都被判成「不一致」并生成全表 MODIFY（结构预检恒失败）。
//
// 另外 all_tab_columns 的 CHAR_LENGTH 才是字符数，DATA_LENGTH 在 AL32UTF8 下是字节数
// （VARCHAR2(4000) 会变成 16000），用后者会被 oracleType 误判成 CLOB。
func oracleTargetColumnTypes(db *sql.DB, table string) (map[string]string, error) {
	const q = `SELECT column_name, data_type, NVL(char_length, 0),
	                  NVL(data_precision, 0), NVL(data_scale, 0)
	           FROM all_tab_columns
	           WHERE table_name = :1
	             AND owner = COALESCE(
	                   (SELECT owner FROM all_tab_columns
	                     WHERE table_name = :2
	                       AND owner = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')
	                       AND ROWNUM = 1),
	                   (SELECT MIN(owner) FROM all_tab_columns WHERE table_name = :2))
	           ORDER BY column_id`
	up := strings.ToUpper(table)
	rows, err := db.Query(q, up, up)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var (
			name, dataType   string
			charLen          int64
			precision, scale int
		)
		if err := rows.Scan(&name, &dataType, &charLen, &precision, &scale); err != nil {
			return nil, err
		}
		out[strings.ToUpper(name)] = describeOracleColumn(dataType, charLen, precision, scale)
	}
	return out, rows.Err()
}

// describeOracleColumn 把数据字典的类型信息还原成与 oracleType 输出可比的规范定义。
// 只需覆盖 oracleType 可能产出的形态，其余按数据字典原文返回（CLOB/BLOB/BINARY_DOUBLE…）。
func describeOracleColumn(dataType string, charLen int64, precision, scale int) string {
	t := strings.ToUpper(strings.TrimSpace(dataType))
	switch t {
	case "VARCHAR2", "NVARCHAR2", "CHAR", "NCHAR":
		if charLen > 0 {
			return fmt.Sprintf("%s(%d)", t, charLen)
		}
		return t
	case "NUMBER":
		if precision > 0 {
			if scale > 0 {
				return fmt.Sprintf("NUMBER(%d,%d)", precision, scale)
			}
			return fmt.Sprintf("NUMBER(%d,0)", precision)
		}
		return "NUMBER"
	case "TIMESTAMP":
		// oracleType 建表统一用不带精度的 TIMESTAMP，比较时也按同一形态。
		return "TIMESTAMP"
	default:
		// Oracle 的 ALL_TAB_COLUMNS.DATA_TYPE 会把 TIMESTAMP 的默认精度写进类型名
		// （TIMESTAMP(6)），而 oracleType 建表输出的是不带精度的 TIMESTAMP。
		// 两者语义相同，必须归一化，否则结构预检会把每个时间列都判成不一致。
		// 注意只归一「纯 TIMESTAMP(n)」：TIMESTAMP(6) WITH TIME ZONE 等带时区的
		// 形态与 TIMESTAMP 并不等价，保持原文以便预检如实报差异。
		if strings.HasPrefix(t, "TIMESTAMP(") && strings.HasSuffix(t, ")") {
			return "TIMESTAMP"
		}
		return t
	}
}

// oracleType 将源数据库列类型（典型为 MySQL 类型名）映射为 Oracle 列类型定义。
// ver 为目标 Oracle 版本：10g+ 用 BINARY_FLOAT/BINARY_DOUBLE，更早版本（如 9i）退化为 NUMBER。
func oracleType(c types.Column, ver oracleVersion) (string, error) {
	t := strings.ToUpper(strings.TrimSpace(c.DBType))
	base := t
	if i := strings.Index(t, "("); i >= 0 {
		base = t[:i]
	}
	switch base {
	case "VARCHAR", "NVARCHAR", "VARCHAR2", "NVARCHAR2", "BPCHAR":
		n := c.Length
		if n <= 0 {
			return "VARCHAR2(4000)", nil
		}
		if n > 4000 {
			return "CLOB", nil
		}
		return fmt.Sprintf("VARCHAR2(%d)", n), nil
	case "CHAR", "NCHAR":
		n := c.Length
		if n <= 0 {
			n = 1
		}
		if n > 2000 {
			n = 2000
		}
		return fmt.Sprintf("CHAR(%d)", n), nil
	case "INT", "INTEGER", "MEDIUMINT", "INT4", "SERIAL", "SMALLSERIAL":
		return "NUMBER(10,0)", nil
	case "BIGINT", "INT8", "BIGSERIAL":
		return "NUMBER(19,0)", nil
	case "SMALLINT", "INT2":
		return "NUMBER(5,0)", nil
	case "TINYINT", "BOOLEAN", "BOOL", "BIT":
		// TINYINT(1) 常用于布尔语义
		if base == "TINYINT" && c.Length == 1 {
			return "NUMBER(1,0)", nil
		}
		return "NUMBER(3,0)", nil
	case "DECIMAL", "NUMERIC":
		return oracleNumberType(c.Precision, c.Scale), nil
	case "FLOAT", "FLOAT4":
		// BINARY_FLOAT 自 10g 引入；9i 及更早退化为 NUMBER（精度足够，仅损失二进制浮点存储）。
		if ver.atLeast(10, 0, 0) {
			return "BINARY_FLOAT", nil
		}
		return "NUMBER(38,10)", nil
	case "DOUBLE", "DOUBLE PRECISION", "REAL", "FLOAT8":
		if ver.atLeast(10, 0, 0) {
			return "BINARY_DOUBLE", nil
		}
		return "NUMBER(38,15)", nil
	case "DATE", "DATETIME", "DATETIME2", "SMALLDATETIME", "DATETIMEOFFSET",
		"TIMESTAMP", "TIME", "TIMESTAMPTZ":
		// SQL Server 的 DATETIME2 / SMALLDATETIME / DATETIMEOFFSET 与 MySQL、PG 的时间类型
		// 一并落 TIMESTAMP：Oracle 没有独立的 TIME 类型，也没有与 TIMESTAMP 等价的
		// 「带时区偏移」列类型，故与本函数对 TIMESTAMPTZ 的既有处理保持一致。
		// DATETIME2 的微秒精度由 Oracle TIMESTAMP 默认的 6 位小数承载，不丢精度。
		return "TIMESTAMP", nil
	case "YEAR":
		return "NUMBER(4,0)", nil
	case "TEXT", "TINYTEXT", "MEDIUMTEXT", "LONGTEXT", "NTEXT", "CITEXT", "NAME", "XML":
		// NTEXT / XML 是 SQL Server 源的类型名；Oracle 的 XMLTYPE 需要额外的对象类型支持，
		// 统一按字符大对象落 CLOB，保证内容不截断。
		return "CLOB", nil
	case "BLOB", "TINYBLOB", "MEDIUMBLOB", "LONGBLOB", "BYTEA",
		"BINARY", "VARBINARY", "IMAGE":
		// BINARY/VARBINARY/IMAGE 为 SQL Server 源的二进制类型；
		// 驱动把 []byte 参数按 RAW 绑定，Oracle 会隐式转成 BLOB 写入（MySQL LONGBLOB→BLOB 已验证）。
		return "BLOB", nil
	case "JSON", "JSONB":
		return "CLOB", nil
	case "UUID", "UNIQUEIDENTIFIER":
		// SQL Server 的 uniqueidentifier 由 Normalize 转成 36 位规范 GUID 字符串。
		return "VARCHAR2(36)", nil
	case "MONEY":
		// SQL Server money：4 位小数的定点数，范围 ±922337203685477.5808。
		return "NUMBER(19,4)", nil
	case "SMALLMONEY":
		return "NUMBER(10,4)", nil
	case "ENUM", "SET":
		return "VARCHAR2(255)", nil
	default:
		return "", fmt.Errorf("未知源类型: %s（列 %s）", c.DBType, c.Name)
	}
}

func oracleNumberType(precision, scale int) string {
	if scale > 0 {
		p := precision
		if p <= 0 {
			p = 38
		}
		if p > 38 {
			p = 38
		}
		s := scale
		if s > p {
			s = p
		}
		return fmt.Sprintf("NUMBER(%d,%d)", p, s)
	}
	switch {
	case precision <= 0:
		return "NUMBER(38,0)"
	case precision <= 2:
		return "NUMBER(3,0)"
	case precision <= 4:
		return "NUMBER(5,0)"
	case precision <= 9:
		return "NUMBER(10,0)"
	case precision <= 18:
		return "NUMBER(19,0)"
	default:
		return fmt.Sprintf("NUMBER(%d,0)", precision)
	}
}

// oracleBulkUpsert 批量写入 Oracle。优先使用 go-ora 的「数组绑定」(array binding)：
// 把整批行按列转置为若干 []interface{} 数组，一条 INSERT/MERGE 语句中每个占位符绑定
// 一个列数组，由驱动在单次网络往返内完成整批写入，语句长度与占位符数从
// 「行数×列数」降为常数（=列数），彻底消除巨型 SQL 的硬解析开销。
// 若数组绑定执行失败（个别 go-ora 版本/环境不支持），整体回退到已验证的
// UNION ALL 行展开写法（见 oracleBulkUpsertImpl 的 useArray=false 分支），保证写入正确性。
// upsert=false 时强制普通 INSERT（全量首跑，所有行均为新行，且避免 MERGE 的匹配开销）；
// upsert=true 且有主键时按主键构建 MERGE（命中更新非主键列、未命中插入）。
// ctx 为 nil 时不限制超时。
func oracleBulkUpsert(ctx context.Context, db *sql.DB, target string, cols []string, rows [][]interface{}, upsert bool) (int64, error) {
	n := len(rows)
	if n == 0 {
		return 0, nil
	}
	rows = coerceBoolToInt(rows)
	rows = coerceBinaryForOracle(db, target, cols, rows)
	perRow := len(cols)
	if perRow == 0 {
		return 0, fmt.Errorf("批量写入 %s 失败: 列数为空", target)
	}
	if oracleArrayBinding {
		total, err := oracleBulkUpsertImpl(ctx, db, target, cols, rows, upsert, true)
		if err == nil {
			return total, nil
		}
		// 数组绑定执行失败：整体回退到已验证的 UNION ALL 行展开写法，保证写入正确。
		oracleLog.Warnf("Oracle 数组绑定写入失败，回退到传统行展开写法: %v", err)
	}
	return oracleBulkUpsertImpl(ctx, db, target, cols, rows, upsert, false)
}

// coerceBoolToInt 把驱动扫描出的 bool 单元格转成 int64 的 1/0。
//
// Oracle 目标端不会生成 BOOLEAN 列（bool 源列在 oracleType 里一律映射为 NUMBER），
// 所以 bool 值在 Oracle 侧只可能是「1/0 的数值」语义。而 go-ora 对 bool 参数走的是
// EncodeBool 的二进制编码（[]byte{1,1}），把它当 NUMBER 绑定依赖驱动内部格式，跨版本
// 行为不确定；统一改成 int64 后走「数值绑定」这条已被 MySQL/PostgreSQL → Oracle
// 充分验证过的路径，避免 SQL Server BIT / PostgreSQL BOOLEAN 源列写入时报错。
//
// 只有确实存在 bool 时才复制行切片，不对大批量同步增加无谓分配。
func coerceBoolToInt(rows [][]interface{}) [][]interface{} {
	found := false
	for _, r := range rows {
		for _, v := range r {
			if _, ok := v.(bool); ok {
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		return rows
	}
	out := make([][]interface{}, len(rows))
	for i, r := range rows {
		nr := make([]interface{}, len(r))
		for j, v := range r {
			if b, ok := v.(bool); ok {
				if b {
					nr[j] = int64(1)
				} else {
					nr[j] = int64(0)
				}
				continue
			}
			nr[j] = v
		}
		out[i] = nr
	}
	return out
}

// coerceBinaryForOracle 把绑定到二进制目标列（BLOB/RAW/LONG RAW）的 string 值转回 []byte。
//
// 背景：MySQL/SQLServer/PostgreSQL 源的 Normalize 会把驱动返回的 []byte 统一转成 string
// （避免绑到文本列时被 go-ora 当 RAW），但 go-ora 对 BLOB/RAW 列绑定 string 时按 hex
// 解析，二进制内容含非 hex 字节即报 ORA-01465 invalid hex number；数组绑定回退到
// UNION ALL 行展开写法后，同一列绑定类型不一致还会报 ORA-01790。
//
// 用 oracleTargetColumnTypes 读目标表列类型精确识别二进制列，只转这些列；
// 读不到列类型时保持原行为，不阻塞同步。cols 已是目标列名（syncer 侧经 TargetColName 映射）。
func coerceBinaryForOracle(db *sql.DB, target string, cols []string, rows [][]interface{}) [][]interface{} {
	if db == nil || len(rows) == 0 || len(cols) == 0 {
		return rows
	}
	colTypes, err := oracleTargetColumnTypes(db, target)
	if err != nil {
		return rows
	}
	binaryIdx := make(map[int]bool)
	for i, c := range cols {
		t := strings.ToUpper(strings.TrimSpace(colTypes[strings.ToUpper(c)]))
		if t == "BLOB" || t == "LONG RAW" || t == "RAW" || strings.HasPrefix(t, "RAW(") {
			binaryIdx[i] = true
		}
	}
	return coerceBinaryColumns(rows, binaryIdx)
}

// coerceBinaryColumns 按列索引集合把 string 转成 []byte，供 coerceBinaryForOracle 与单测使用。
// 已是 []byte 或 nil 的值保持原样；不含二进制列时不复制行切片。
func coerceBinaryColumns(rows [][]interface{}, binaryIdx map[int]bool) [][]interface{} {
	if len(binaryIdx) == 0 {
		return rows
	}
	out := make([][]interface{}, len(rows))
	for i, r := range rows {
		nr := make([]interface{}, len(r))
		copy(nr, r)
		for j := range binaryIdx {
			if j < len(nr) {
				if s, ok := nr[j].(string); ok {
					nr[j] = []byte(s)
				}
			}
		}
		out[i] = nr
	}
	return out
}

// oracleBulkUpsertImpl 批量写入 Oracle 的实际实现。
// useArray=true 时使用 go-ora 数组绑定（每个占位符绑定一列数组，单条语句展开整批）；
// useArray=false 时回退到 UNION ALL 行展开写法（每行一组 SELECT ... FROM dual），
// 语句更长但已被充分验证。
// upsert=false 强制普通 INSERT；upsert=true 且目标表有主键时按主键构建 MERGE。
// 整批共用一个事务，失败即整体回滚，调用方据此决定是否回退到另一种写法。ctx 为 nil 时不限制超时。
func oracleBulkUpsertImpl(ctx context.Context, db *sql.DB, target string, cols []string, rows [][]interface{}, upsert, useArray bool) (int64, error) {
	n := len(rows)
	perRow := len(cols)

	var tx *sql.Tx
	var err error
	if ctx != nil {
		tx, err = db.BeginTx(ctx, nil)
	} else {
		tx, err = db.Begin()
	}
	if err != nil {
		return 0, fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// 仅当 upsert 且目标表有主键时才走 MERGE；否则普通 INSERT。
	var pk []string
	useMerge := upsert
	if useMerge {
		pk = oraclePrimaryKey(db, target)
		useMerge = len(pk) > 0
	}

	// 数组绑定：一次转置整批，每个占位符绑定一个列数组。
	var colVals [][]interface{}
	if useArray {
		colVals = make([][]interface{}, perRow)
		for c := range colVals {
			colVals[c] = make([]interface{}, n)
		}
		for r := 0; r < n; r++ {
			row := rows[r]
			for c := 0; c < perRow; c++ {
				colVals[c][r] = row[c]
			}
		}
	}

	// 分批大小：数组绑定按内存/网络包上限取 5000；传统行展开按占位符上限（~65535）折算。
	maxRows := 5000
	if !useArray {
		const maxPlaceholders = 60000
		maxRows = maxPlaceholders / perRow
		if maxRows < 1 {
			maxRows = 1
		}
	}

	var total int64
	for start := 0; start < n; start += maxRows {
		end := start + maxRows
		if end > n {
			end = n
		}
		chunk := rows[start:end]

		var sqlStr string
		var args []interface{}
		if useArray {
			if useMerge {
				sqlStr = buildMergeSQLArray(target, cols, pk)
			} else {
				sqlStr = buildInsertSQLArray(target, cols)
			}
			// 每个列取本子块切片，触发 go-ora 数组绑定（一次性写入该子块）。
			args = make([]interface{}, perRow)
			for c := 0; c < perRow; c++ {
				args[c] = colVals[c][start:end]
			}
		} else {
			if useMerge {
				sqlStr = buildMergeSQL(target, cols, pk, len(chunk))
			} else {
				sqlStr = buildInsertSQL(target, cols, len(chunk))
			}
			args = make([]interface{}, 0, len(chunk)*perRow)
			for _, r := range chunk {
				args = append(args, r...)
			}
		}

		if ctx != nil {
			_, err = tx.ExecContext(ctx, sqlStr, args...)
		} else {
			_, err = tx.Exec(sqlStr, args...)
		}
		if err != nil {
			return total, fmt.Errorf("批量写入 %s 失败: %w", target, err)
		}
		total += int64(end - start)
	}

	if err = tx.Commit(); err != nil {
		return total, fmt.Errorf("提交事务失败: %w", err)
	}
	return total, nil
}

// buildInsertSQLArray 生成数组绑定版的单行多列 INSERT：
// 每个占位符 :n 绑定一个列数组（由 go-ora 在单次执行中展开为整批行）。
func buildInsertSQLArray(target string, cols []string) string {
	ph := make([]string, len(cols))
	qcols := make([]string, len(cols))
	for i := range cols {
		ph[i] = fmt.Sprintf(":%d", i+1)
		qcols[i] = quoteCol(cols[i])
	}
	return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		quoteID(target), strings.Join(qcols, ", "), strings.Join(ph, ", "))
}

// buildMergeSQLArray 生成数组绑定版 MERGE：USING 仅一个 SELECT，
// 每个占位符 :n 绑定一列数组（由 go-ora 在单次执行中展开为整批行）。
func buildMergeSQLArray(target string, cols []string, pk []string) string {
	pkSet := make(map[string]bool, len(pk))
	for _, k := range pk {
		pkSet[strings.ToUpper(k)] = true
	}
	selects := make([]string, len(cols))
	for i := range cols {
		selects[i] = fmt.Sprintf(":%d c%d", i+1, i)
	}
	using := "SELECT " + strings.Join(selects, ", ") + " FROM dual"

	onParts := make([]string, 0, len(pk))
	for i, c := range cols {
		if pkSet[strings.ToUpper(c)] {
			onParts = append(onParts, fmt.Sprintf("t.%s = s.c%d", quoteCol(c), i))
		}
	}
	onClause := strings.Join(onParts, " AND ")

	var updateClause string
	var updates []string
	for i, c := range cols {
		if pkSet[strings.ToUpper(c)] {
			continue
		}
		updates = append(updates, fmt.Sprintf("t.%s = s.c%d", quoteCol(c), i))
	}
	if len(updates) > 0 {
		updateClause = " WHEN MATCHED THEN UPDATE SET " + strings.Join(updates, ", ")
	}

	insertCols := make([]string, len(cols))
	insertVals := make([]string, len(cols))
	for i, c := range cols {
		insertCols[i] = quoteCol(c)
		insertVals[i] = fmt.Sprintf("s.c%d", i)
	}
	insertClause := fmt.Sprintf(" WHEN NOT MATCHED THEN INSERT (%s) VALUES (%s)",
		strings.Join(insertCols, ", "), strings.Join(insertVals, ", "))

	return fmt.Sprintf("MERGE INTO %s t USING (%s) s ON (%s)%s %s",
		quoteID(target), using, onClause, updateClause, insertClause)
}

// buildInsertSQL 生成无主键时的普通多行 INSERT（非幂等），用 UNION ALL 把每行展开为
// 一组 SELECT ... FROM dual。作为数组绑定的回退路径，已被充分验证。
func buildInsertSQL(target string, cols []string, rowCount int) string {
	ph := 0
	nextPH := func() string {
		ph++
		return fmt.Sprintf(":%d", ph)
	}
	selectRow := func() string {
		parts := make([]string, len(cols))
		for i := range cols {
			parts[i] = nextPH()
		}
		return "SELECT " + strings.Join(parts, ", ") + " FROM dual"
	}
	selects := make([]string, 0, rowCount)
	for i := 0; i < rowCount; i++ {
		selects = append(selects, selectRow())
	}
	insertCols := make([]string, len(cols))
	for i, c := range cols {
		insertCols[i] = quoteCol(c)
	}
	return fmt.Sprintf("INSERT INTO %s (%s) %s",
		quoteID(target), strings.Join(insertCols, ", "), strings.Join(selects, " UNION ALL "))
}

// buildMergeSQL 生成 Oracle MERGE 语句（数组绑定的回退路径）：把 chunk 行按序展开为
// USING 子查询，以主键列做 ON 匹配，命中更新非主键列、未命中插入整行。占位符 :1.. 跨所有行
// 顺序编号，与 args 扁平化顺序一致。已被充分验证。
func buildMergeSQL(target string, cols []string, pk []string, rowCount int) string {
	pkSet := make(map[string]bool, len(pk))
	for _, k := range pk {
		pkSet[strings.ToUpper(k)] = true
	}
	ph := 0
	nextPH := func() string {
		ph++
		return fmt.Sprintf(":%d", ph)
	}

	selectRow := func() string {
		parts := make([]string, len(cols))
		for i := range cols {
			parts[i] = fmt.Sprintf("%s c%d", nextPH(), i)
		}
		return "SELECT " + strings.Join(parts, ", ") + " FROM dual"
	}
	selects := make([]string, 0, rowCount)
	for i := 0; i < rowCount; i++ {
		selects = append(selects, selectRow())
	}
	using := strings.Join(selects, " UNION ALL ")

	onParts := make([]string, 0, len(pk))
	for i, c := range cols {
		if pkSet[strings.ToUpper(c)] {
			onParts = append(onParts, fmt.Sprintf("t.%s = s.c%d", quoteCol(c), i))
		}
	}
	onClause := strings.Join(onParts, " AND ")

	var updateClause string
	var updates []string
	for i, c := range cols {
		if pkSet[strings.ToUpper(c)] {
			continue
		}
		updates = append(updates, fmt.Sprintf("t.%s = s.c%d", quoteCol(c), i))
	}
	if len(updates) > 0 {
		updateClause = " WHEN MATCHED THEN UPDATE SET " + strings.Join(updates, ", ")
	}

	insertCols := make([]string, len(cols))
	insertVals := make([]string, len(cols))
	for i, c := range cols {
		insertCols[i] = quoteCol(c)
		insertVals[i] = fmt.Sprintf("s.c%d", i)
	}
	insertClause := fmt.Sprintf(" WHEN NOT MATCHED THEN INSERT (%s) VALUES (%s)",
		strings.Join(insertCols, ", "), strings.Join(insertVals, ", "))

	return fmt.Sprintf("MERGE INTO %s t USING (%s) s ON (%s)%s %s",
		quoteID(target), using, onClause, updateClause, insertClause)
}

// oraclePrimaryKey 查询目标表主键列，按 *sql.DB+表名 缓存（建表后首次写入时填充）。
func oraclePrimaryKey(db *sql.DB, target string) []string {
	key := fmt.Sprintf("%p|%s", db, target)
	if v, ok := pkCache.Load(key); ok {
		return v.([]string)
	}
	owner, name := splitOwnerTable(target)
	pk := PrimaryKey(db, owner, name)
	pkCache.Store(key, pk)
	return pk
}

var pkCache sync.Map

// splitOwnerTable 将 "owner.table" 拆分为 (owner, table)；无点时返回 ("", table)。
func splitOwnerTable(table string) (owner, name string) {
	if i := strings.LastIndex(table, "."); i >= 0 {
		return table[:i], table[i+1:]
	}
	return "", table
}

// quoteID 用 Oracle 双引号包裹标识符，支持 owner.table 形式。
func quoteID(table string) string {
	if i := strings.LastIndex(table, "."); i >= 0 {
		return `"` + table[:i] + `"."` + table[i+1:] + `"`
	}
	return `"` + table + `"`
}

// quoteCol 用 Oracle 双引号包裹列名。
func quoteCol(col string) string { return `"` + col + `"` }
