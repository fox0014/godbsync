package syncer

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"godbsync/config"
	"godbsync/internal/dialect"
	"godbsync/internal/types"
)

// 差异类型（用于报告分类）。
const (
	diffInsert = "insert" // 仅源端有，目标端缺失
	diffUpdate = "update" // 两侧都有但内容不同
	diffDelete = "delete" // 仅目标端有，源端已删除
)

// MirrorSample 是一条差异样例。只保留少量用于人工确认，避免报告刷屏。
type MirrorSample struct {
	Kind string
	Key  string
}

// MirrorReport 是单表对账结果。
//
// Precision 单独计数：源 DATETIME(6) 落到目标 DATETIME(0)、DECIMAL(18,4) 落到 (18,2)
// 这类截断，逐行修复永远收敛不了，只能改表结构。把它混进 Updates 会让对账永远"有差异"。
type MirrorReport struct {
	Table       string
	SourceRows  int64
	TargetRows  int64
	Inserts     int64
	Updates     int64
	Deletes     int64
	Precision   int64
	ColumnDiffs map[string]int64
	Samples     []MirrorSample
	AppliedOK   bool   // 是否已执行修复
	AppliedRows int64  // 实际写入（插入 + 更新）行数
	AppliedDel  int64  // 实际删除行数
	Guard       string // 护栏拒绝原因（非空表示未执行任何修复）
	Elapsed     time.Duration
}

// HasDiff 报告是否存在需要修复的差异（精度差异不算）。
func (r *MirrorReport) HasDiff() bool {
	return r.Inserts > 0 || r.Updates > 0 || r.Deletes > 0
}

// Mirror 对一张表做对账：compare 阶段只读，apply=true 时按差异修复目标端。
//
// 算法是「分块 + 源端 map + 目标端逐行探测」，不是两侧有序游标归并：
// 跨库排序语义不可靠（MySQL 的 utf8mb4_general_ci 认为 a 与 A 相邻，Oracle 按二进制排），
// 游标一旦错位，比对结果会错得很隐蔽。只比相等不比大小，就能绕开整个问题。
func (s *Syncer) Mirror(t config.TableConfig, apply bool) (*MirrorReport, error) {
	start := time.Now()
	opts := s.cfg.ResolveMirror(t)
	r := &mirrorRun{
		s:      s,
		t:      t,
		opts:   opts,
		enc:    newCanonicalEncoder(opts.TreatEmptyAsNull, opts.LOBCompare),
		srcRef: t.SourceRef(s.cfg.Source.Schema),
		target: t.TargetName(),
		report: &MirrorReport{Table: t.TargetName(), ColumnDiffs: map[string]int64{}},
		lim:    newRowLimiter(s.cfg.ResolveLimit(t), 0),
	}
	defer func() { r.report.Elapsed = time.Since(start) }()

	if err := r.prepare(); err != nil {
		return r.report, err
	}
	if err := r.checkGuardSourceEmpty(); err != nil {
		return r.report, err
	}

	srcDB, closeSrc, err := s.sourceReadDB(t)
	if err != nil {
		return r.report, err
	}
	defer closeSrc()
	r.srcDB = srcDB

	chunks, err := r.planChunks()
	if err != nil {
		return r.report, err
	}

	var (
		insertKeys [][]interface{}
		updateKeys [][]interface{}
		deleteKeys [][]interface{}
	)
	for _, c := range chunks {
		ins, upd, del, err := r.compareChunk(c)
		if err != nil {
			return r.report, err
		}
		insertKeys = append(insertKeys, ins...)
		updateKeys = append(updateKeys, upd...)
		deleteKeys = append(deleteKeys, del...)
	}

	r.report.Inserts = int64(len(insertKeys))
	r.report.Updates = int64(len(updateKeys))
	r.report.Deletes = int64(len(deleteKeys))

	if !apply {
		return r.report, nil
	}
	return r.report, r.repair(insertKeys, updateKeys, deleteKeys)
}

// mirrorRun 保存一次对账的上下文，避免每个辅助函数都传一长串参数。
type mirrorRun struct {
	s       *Syncer
	t       config.TableConfig
	opts    config.MirrorOptions
	enc     *canonicalEncoder
	srcDB   *sql.DB
	srcRef  string
	target  string
	cols    []types.Column // 源列元数据（两侧共用它判定列语义类别）
	keyIdx  []int          // keys 在 cols 中的下标
	keyCols []string       // 源端 keys 列名（原始大小写）
	cmpIdx  []int          // 参与内容比对的列下标
	dstCols []string       // 目标端列名（已按 column_mapping 映射并引用）
	report  *MirrorReport
	lim     *rowLimiter // 读取限速（两侧共用一个，控总读取量）
}

// prepare 解析行身份（keys）、比对列与行数，并做那些只能运行时才知道的校验。
func (r *mirrorRun) prepare() error {
	s := r.s
	cols, err := s.reader.TableColumns(s.sourceDB, r.srcRef)
	if err != nil {
		return fmt.Errorf("读取源表 %s 列信息失败: %w", r.srcRef, err)
	}
	if len(cols) == 0 {
		return fmt.Errorf("源表 %s 没有任何列", r.srcRef)
	}
	r.cols = cols

	// 行身份：显式 keys > 源端主键 > 目标端主键。三者都没有时拒绝——
	// 无行身份就无法判断谁该删、谁该改，硬跑只会写出重复行。
	explicit := len(r.t.Keys) > 0
	keyNames := r.t.Keys
	if len(keyNames) == 0 {
		keyNames = s.reader.PrimaryKey(s.sourceDB, s.sourceNamespace(r.t), strings.ToUpper(r.t.Name))
		if len(keyNames) == 0 {
			if tpk := s.writer.PrimaryKey(s.targetDB, s.cfg.Target.Database, r.target); len(tpk) > 0 {
				keyNames = make([]string, len(tpk))
				for i, k := range tpk {
					keyNames[i] = r.t.SourceColName(k)
				}
				s.log.Warnf("表 %s 源端查不到主键，改用目标端主键 %v 对应的源列 %v", r.target, tpk, keyNames)
			}
		}
	}
	if len(keyNames) == 0 {
		// 注意：Reader.PrimaryKey 无 error 返回，「查不到」与「查询失败」不可区分。
		return fmt.Errorf("表 %s 两侧均未取到主键，无法确定行身份：请检查源库连接与权限，或在 tables[].keys 显式指定唯一且非空的列组合", r.t.Name)
	}

	r.keyCols = make([]string, len(keyNames))
	r.keyIdx = make([]int, len(keyNames))
	for i, k := range keyNames {
		idx := findColumnFold(cols, k)
		if idx < 0 {
			return fmt.Errorf("表 %s 的 keys 列 %q 不在源表列中", r.t.Name, k)
		}
		// 「keys 不许含可空列」只对显式配置生效：主键由数据库保证非空，
		// 目标端字典对可空性的描述偶尔失真，不该因此拒绝一张正常的表。
		if explicit && cols[idx].Nullable {
			return fmt.Errorf("表 %s 的 keys 列 %q 允许为空，NULL 无法作为行身份（WHERE col = NULL 永不成立），请改用非空列组合", r.t.Name, k)
		}
		r.keyCols[i] = cols[idx].Name
		r.keyIdx[i] = idx
	}

	// 目标端必须能按 keys 唯一定位：keys 须为目标主键的左前缀。
	tpk := s.writer.PrimaryKey(s.targetDB, s.cfg.Target.Database, r.target)
	if len(tpk) == 0 {
		return fmt.Errorf("目标表 %s 没有主键，mirror 无法定位要修改或删除的行（upsert 会退化成普通 INSERT，写出重复行）", r.target)
	}
	if len(r.keyCols) > len(tpk) {
		return fmt.Errorf("表 %s 的 keys（%d 列）多于目标主键（%d 列），目标端无法唯一定位", r.target, len(r.keyCols), len(tpk))
	}
	for i := range r.keyCols {
		if !strings.EqualFold(r.t.TargetColName(r.keyCols[i]), tpk[i]) {
			return fmt.Errorf("表 %s 的 keys %v 必须是目标主键 %v 的左前缀（第 %d 列为 %q，目标主键对应位置为 %q）",
				r.target, r.keyCols, tpk, i+1, r.t.TargetColName(r.keyCols[i]), tpk[i])
		}
	}

	// 比对列：默认全列（排除 keys 自身），compare_columns 非空时只比这些列。
	if len(r.opts.CompareColumns) > 0 {
		want := make(map[string]bool, len(r.opts.CompareColumns))
		for _, c := range r.opts.CompareColumns {
			want[strings.ToUpper(c)] = true
		}
		for _, c := range r.opts.CompareColumns {
			if findColumnFold(cols, c) < 0 {
				return fmt.Errorf("表 %s 的 compare_columns 含不存在的列 %q（拼错会静默少比一列）", r.t.Name, c)
			}
		}
		for i, c := range cols {
			if isKeyIndex(r.keyIdx, i) || !want[strings.ToUpper(c.Name)] {
				continue
			}
			r.cmpIdx = append(r.cmpIdx, i)
		}
	} else {
		for i := range cols {
			if isKeyIndex(r.keyIdx, i) {
				continue
			}
			r.cmpIdx = append(r.cmpIdx, i)
		}
	}

	r.dstCols = make([]string, len(cols))
	for i, c := range cols {
		r.dstCols[i] = s.writer.QuoteIdentifier(r.t.TargetColName(c.Name))
	}

	// 行数：既用于报告，也是「源端读到空表就别动目标库」护栏的依据。
	srcRows, err := s.reader.RowCount(s.sourceDB, r.srcRef, "", nil)
	if err != nil {
		return fmt.Errorf("统计源表 %s 行数失败: %w", r.srcRef, err)
	}
	dstRows, err := s.writer.RowCount(s.targetDB, r.target)
	if err != nil {
		return fmt.Errorf("统计目标表 %s 行数失败: %w", r.target, err)
	}
	r.report.SourceRows = srcRows
	r.report.TargetRows = dstRows
	s.log.Infof("对账 %s -> %s：源端 %d 行，目标端 %d 行，keys=%v，比对列 %d 个",
		r.srcRef, r.target, srcRows, dstRows, r.keyCols, len(r.cmpIdx))
	return nil
}

// checkGuardSourceEmpty 是第 3 道护栏：源端 0 行而目标端有数据时直接拒绝。
// 最常见的成因是连错库、账号权限不全读不到数据——此时若放行，
// 目标库会被判成「全是多余的」然后删光。
func (r *mirrorRun) checkGuardSourceEmpty() error {
	if r.report.TargetRows > 0 && r.report.SourceRows == 0 {
		msg := fmt.Sprintf("表 %s 源端读到 0 行但目标端有 %d 行，疑似源端连接或权限问题，已拒绝执行（未做任何修改）",
			r.target, r.report.TargetRows)
		r.report.Guard = msg
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// mirrorChunk 是一个比对区间 [lo, hi)：lo 为 nil 表示无下界，hi 为 nil 表示无上界。
type mirrorChunk struct {
	lo interface{}
	hi interface{}
}

// planChunks 规划比对区间。
//
// 分块列取 keys 的第一列（数值型）：同一行的完整 keys 必然落在同一块内，
// 因此「跨块重复检测不到」的问题不会出现，同时让每块都是短查询，
// 避免一条千万行的 SELECT 把源库 undo 挂住几十分钟。
// 值域取两侧 MIN/MAX 的并集——只按源端值域切分，会漏掉目标端独有的边界行（永远删不掉）。
func (r *mirrorRun) planChunks() ([]mirrorChunk, error) {
	whole := []mirrorChunk{{}}
	col := r.cols[r.keyIdx[0]]
	if !r.s.reader.IsNumericType(col.DBType) {
		r.s.log.Warnf("表 %s 的 keys 首列 %s 非数值类型（%s），整表一块比对；大表可能占用较多内存（可用 compare_columns 排除宽列）",
			r.target, col.Name, col.DBType)
		return whole, nil
	}

	srcMin, srcMax, err := r.minMax(r.srcDB, r.srcRef, r.s.reader.QuoteIdentifier(col.Name))
	if err != nil {
		return nil, err
	}
	dstMin, dstMax, err := r.minMax(r.s.targetDB, r.target, r.s.writer.QuoteIdentifier(r.t.TargetColName(col.Name)))
	if err != nil {
		return nil, err
	}
	lo, lok := minOf(srcMin, dstMin)
	hi, hok := maxOf(srcMax, dstMax)
	if !lok || !hok || hi <= lo {
		return whole, nil
	}
	// float64 在 2^53 之外不再精确，用它插值会切出错位区间，直接退化为整表一块。
	const exact = float64(1 << 53)
	if math.Abs(lo) > exact || math.Abs(hi) > exact {
		r.s.log.Warnf("表 %s 的 keys 首列 %s 超出 float64 精确范围，整表一块比对", r.target, col.Name)
		return whole, nil
	}

	total := r.report.SourceRows + r.report.TargetRows
	n := int(math.Ceil(float64(total) / float64(r.opts.ChunkRows)))
	if n < 1 {
		n = 1
	}
	// 块数上限：分块是为了缩短单次查询，不是越多越好；超过后收益被连接与调度开销吃掉。
	if n > 64 {
		n = 64
	}
	if n == 1 {
		return whole, nil
	}

	step := (hi - lo) / float64(n)
	if step <= 0 {
		return whole, nil
	}
	chunks := make([]mirrorChunk, 0, n)
	for i := 0; i < n; i++ {
		c := mirrorChunk{}
		if i > 0 {
			c.lo = boundaryValue(lo + step*float64(i))
		}
		if i < n-1 {
			c.hi = boundaryValue(lo + step*float64(i+1))
		}
		chunks = append(chunks, c)
	}
	return chunks, nil
}

func (r *mirrorRun) minMax(db *sql.DB, ref, quotedCol string) (interface{}, interface{}, error) {
	q := fmt.Sprintf("SELECT MIN(%s), MAX(%s) FROM %s", quotedCol, quotedCol, ref)
	var lo, hi interface{}
	if err := db.QueryRow(q).Scan(&lo, &hi); err != nil {
		return nil, nil, fmt.Errorf("统计 %s 的 %s 取值范围失败: %w", ref, quotedCol, err)
	}
	return lo, hi, nil
}

// boundaryValue 把插值得到的 float64 还原成整型（整数边界更容易命中索引，
// 也避免 SQL Server 对 BIGINT 列绑定 float 时的隐式转换开销）。
func boundaryValue(f float64) interface{} {
	if f == math.Trunc(f) && math.Abs(f) < 9.0e18 {
		return int64(f)
	}
	return f
}

// rangeWhere 生成区间谓词。源/目标各自传本方言的引用与占位符函数。
func rangeWhere(quote func(string) string, ph func(int) string, col string, c mirrorChunk) (string, []interface{}) {
	var conds []string
	var args []interface{}
	n := 0
	if c.lo != nil {
		n++
		conds = append(conds, fmt.Sprintf("%s >= %s", quote(col), ph(n)))
		args = append(args, c.lo)
	}
	if c.hi != nil {
		n++
		conds = append(conds, fmt.Sprintf("%s < %s", quote(col), ph(n)))
		args = append(args, c.hi)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// compareChunk 比对一块，返回该块内的 仅源有 / 内容不同 / 仅目标有 主键。
func (r *mirrorRun) compareChunk(c mirrorChunk) ([][]interface{}, [][]interface{}, [][]interface{}, error) {
	s := r.s

	// ① 源端读入 map：只留「行身份 + 内容指纹」，整行不驻留，内存与 chunk_rows 成正比。
	srcWhere, srcArgs := rangeWhere(s.reader.QuoteIdentifier, s.reader.Placeholder, r.keyCols[0], c)
	srcCols := make([]string, len(r.cols))
	for i, col := range r.cols {
		srcCols[i] = s.reader.QuoteIdentifier(col.Name)
	}
	srcQ := fmt.Sprintf("SELECT %s FROM %s%s", strings.Join(srcCols, ", "), r.srcRef, srcWhere)
	srcRows, err := r.srcDB.Query(srcQ, srcArgs...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("查询源表 %s 失败: %w", r.srcRef, err)
	}

	type entry struct {
		fp [32]byte
	}
	byKey := make(map[string]entry, 1<<10)
	keyVals := make(map[string][]interface{}, 1<<10)
	scanned := 0
	for srcRows.Next() {
		// 限速在读取侧：对账要全表读两侧，没有令牌闸门时大表会把源库 IO 顶满。
		// stop 传 nil —— 对账是同步调用、没有取消通道，nil channel 在 select 中永不就绪，
		// 等价于「只等计时器」。
		scanned++
		if scanned >= mirrorScanBatch {
			r.lim.wait(nil, scanned)
			scanned = 0
		}
		vals, e := s.reader.ScanRow(srcRows, len(r.cols))
		if e != nil {
			srcRows.Close()
			return nil, nil, nil, fmt.Errorf("扫描源表 %s 失败: %w", r.srcRef, e)
		}
		key, kv, e := r.rowKey(vals)
		if e != nil {
			srcRows.Close()
			return nil, nil, nil, e
		}
		if _, dup := byKey[key]; dup {
			srcRows.Close()
			return nil, nil, nil, fmt.Errorf("表 %s 的 keys %v 在源端不唯一（重复值 %v），对账已中止：请改用真正唯一的列组合",
				r.target, r.keyCols, keyDisplayOf(kv))
		}
		byKey[key] = entry{fp: r.fingerprint(vals)}
		keyVals[key] = kv
	}
	closeErr := srcRows.Err()
	srcRows.Close()
	if closeErr != nil {
		return nil, nil, nil, fmt.Errorf("扫描源表 %s 出错: %w", r.srcRef, closeErr)
	}
	r.lim.wait(nil, scanned)

	// ② 目标端逐行探测：命中则从 map 移除，未能命中的自然只剩「仅源端有」。
	dstWhere, dstArgs := rangeWhere(s.writer.QuoteIdentifier, s.writer.Placeholder, r.t.TargetColName(r.keyCols[0]), c)
	dstQ := fmt.Sprintf("SELECT %s FROM %s%s", strings.Join(r.dstCols, ", "), s.writer.QuoteIdentifier(r.target), dstWhere)
	dstRows, err := s.targetDB.Query(dstQ, dstArgs...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("查询目标表 %s 失败: %w", r.target, err)
	}

	var deleteVals [][]interface{}
	suspects := make(map[string][]interface{}, 16)
	scanned = 0
	for dstRows.Next() {
		scanned++
		if scanned >= mirrorScanBatch {
			r.lim.wait(nil, scanned)
			scanned = 0
		}
		vals, e := s.reader.ScanRow(dstRows, len(r.cols))
		if e != nil {
			dstRows.Close()
			return nil, nil, nil, fmt.Errorf("扫描目标表 %s 失败: %w", r.target, e)
		}
		key, kv, e := r.rowKey(vals)
		if e != nil {
			dstRows.Close()
			return nil, nil, nil, e
		}
		fp, hit := byKey[key]
		if !hit {
			// 目标端主键列出现 NULL 时无法生成删除条件（WHERE col = NULL 永不成立），
			// 只能记录告警跳过，交由人工处理。
			if r.hasNullKeyVals(kv) {
				s.log.Warnf("目标表 %s 存在 keys 为 NULL 的行，无法定位删除，已跳过：%v", r.target, keyDisplayOf(kv))
				continue
			}
			deleteVals = append(deleteVals, kv)
			r.addSample(diffDelete, kv)
			continue
		}
		delete(byKey, key)
		if fp.fp != r.fingerprint(vals) {
			suspects[key] = vals
		}
	}
	closeErr = dstRows.Err()
	dstRows.Close()
	if closeErr != nil {
		return nil, nil, nil, fmt.Errorf("扫描目标表 %s 出错: %w", r.target, closeErr)
	}
	r.lim.wait(nil, scanned)

	// ③ map 剩余 = 仅源端有。
	inserts := make([][]interface{}, 0, len(byKey))
	for key := range byKey {
		kv := keyVals[key]
		if r.hasNullKeyVals(kv) {
			return nil, nil, nil, fmt.Errorf("表 %s 源端 keys %v 出现 NULL，无法作为行身份", r.target, r.keyCols)
		}
		inserts = append(inserts, kv)
		r.addSample(diffInsert, kv)
	}

	// ④ 指纹不同的行：重读源端整行，逐列定位到底是哪几列不一致。
	// 差异量通常极小，多读一次不心疼；换来的是「哪些列不同」这种真正有用的报告。
	updates, err := r.resolveSuspects(suspects, keyVals)
	if err != nil {
		return nil, nil, nil, err
	}

	return inserts, updates, deleteVals, nil
}

// resolveSuspects 对指纹不同的行做逐列定位，并区分「内容不同」与「仅精度不同」。
func (r *mirrorRun) resolveSuspects(suspects map[string][]interface{}, keyVals map[string][]interface{}) ([][]interface{}, error) {
	if len(suspects) == 0 {
		return nil, nil
	}
	// 按主键批量重读源端，避免逐行查询。
	want := make([][]interface{}, 0, len(suspects))
	for key := range suspects {
		want = append(want, keyVals[key])
	}
	srcRows, err := r.fetchSourceRows(want)
	if err != nil {
		return nil, err
	}

	updates := make([][]interface{}, 0, len(suspects))
	for key, dstVals := range suspects {
		srcVals, ok := srcRows[key]
		if !ok {
			// 读源端与读目标端之间源端删了这一行，属正常并发；下次对账会收敛。
			r.s.log.Debugf("表 %s 主键 %v 在比对期间已从源端删除，跳过", r.target, key)
			continue
		}
		var diffCols []string
		precOnly := false
		for _, idx := range r.cmpIdx {
			switch r.enc.compare(r.s.reader, srcVals[idx], dstVals[idx], r.cols[idx]) {
			case cellDiffer:
				diffCols = append(diffCols, r.cols[idx].Name)
			case cellPrecision:
				precOnly = true
			}
		}
		if len(diffCols) == 0 {
			if precOnly {
				r.report.Precision++
			}
			continue
		}
		for _, c := range diffCols {
			r.report.ColumnDiffs[c]++
		}
		updates = append(updates, keyVals[key])
		r.addSample(diffUpdate, keyVals[key])
	}
	return updates, nil
}

// fetchSourceRows 按主键批量读取源端整行，返回 编码键 → 行值。
func (r *mirrorRun) fetchSourceRows(keys [][]interface{}) (map[string][]interface{}, error) {
	out := make(map[string][]interface{}, len(keys))
	srcCols := make([]string, len(r.cols))
	for i, col := range r.cols {
		srcCols[i] = r.s.reader.QuoteIdentifier(col.Name)
	}
	const chunk = 400
	for start := 0; start < len(keys); start += chunk {
		end := start + chunk
		if end > len(keys) {
			end = len(keys)
		}
		where, args := r.keyTupleWhere(r.s.reader.QuoteIdentifier, r.s.reader.Placeholder, r.keyCols, keys[start:end])
		if where == "" {
			continue
		}
		q := fmt.Sprintf("SELECT %s FROM %s WHERE %s", strings.Join(srcCols, ", "), r.srcRef, where)
		rows, err := r.srcDB.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("按主键重读源表 %s 失败: %w", r.srcRef, err)
		}
		for rows.Next() {
			vals, e := r.s.reader.ScanRow(rows, len(r.cols))
			if e != nil {
				rows.Close()
				return nil, fmt.Errorf("扫描源表 %s 失败: %w", r.srcRef, e)
			}
			key, _, e := r.rowKey(vals)
			if e != nil {
				rows.Close()
				return nil, e
			}
			out[key] = vals
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("按主键重读源表 %s 出错: %w", r.srcRef, err)
		}
	}
	return out, nil
}

// fetchTargetRows 按主键从目标端读取整行，供删除前备份使用。
func (r *mirrorRun) fetchTargetRows(keys [][]interface{}) ([][]interface{}, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	dstPK := make([]string, len(r.keyCols))
	for i, k := range r.keyCols {
		dstPK[i] = r.t.TargetColName(k)
	}
	out := make([][]interface{}, 0, len(keys))
	const chunk = 400
	for start := 0; start < len(keys); start += chunk {
		end := start + chunk
		if end > len(keys) {
			end = len(keys)
		}
		where, args := r.keyTupleWhere(r.s.writer.QuoteIdentifier, r.s.writer.Placeholder, dstPK, keys[start:end])
		if where == "" {
			continue
		}
		q := fmt.Sprintf("SELECT %s FROM %s WHERE %s",
			strings.Join(r.dstCols, ", "), r.s.writer.QuoteIdentifier(r.target), where)
		rows, err := r.s.targetDB.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("按主键读取目标表 %s 失败: %w", r.target, err)
		}
		for rows.Next() {
			vals, e := r.s.reader.ScanRow(rows, len(r.cols))
			if e != nil {
				rows.Close()
				return nil, fmt.Errorf("扫描目标表 %s 失败: %w", r.target, e)
			}
			out = append(out, vals)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("按主键读取目标表 %s 出错: %w", r.target, err)
		}
	}
	return out, nil
}

// keyTupleWhere 生成「(a=? AND b=?) OR (...)」形式的键条件。
// 不用元组 IN：Oracle 与 SQL Server 都不支持该语法。
func (r *mirrorRun) keyTupleWhere(quote func(string) string, ph func(int) string, keyCols []string, keys [][]interface{}) (string, []interface{}) {
	if len(keys) == 0 {
		return "", nil
	}
	if len(keyCols) == 1 {
		phs := make([]string, len(keys))
		args := make([]interface{}, 0, len(keys))
		for i, k := range keys {
			phs[i] = ph(i + 1)
			args = append(args, k[0])
		}
		return fmt.Sprintf("%s IN (%s)", quote(keyCols[0]), strings.Join(phs, ", ")), args
	}
	conds := make([]string, 0, len(keys))
	args := make([]interface{}, 0, len(keys)*len(keyCols))
	n := 0
	for _, k := range keys {
		parts := make([]string, len(keyCols))
		for j, c := range keyCols {
			n++
			parts[j] = quote(c) + " = " + ph(n)
			args = append(args, k[j])
		}
		conds = append(conds, "("+strings.Join(parts, " AND ")+")")
	}
	return strings.Join(conds, " OR "), args
}

// rowKey 计算行身份的编码键，并返回用于回查的原始键值。
func (r *mirrorRun) rowKey(vals []interface{}) (string, []interface{}, error) {
	parts := make([]string, len(r.keyIdx))
	kv := make([]interface{}, len(r.keyIdx))
	for i, idx := range r.keyIdx {
		if idx >= len(vals) {
			return "", nil, fmt.Errorf("表 %s 扫描结果列数不足（期望 %d，得到 %d）", r.target, len(r.cols), len(vals))
		}
		parts[i] = r.enc.key(r.s.reader, vals[idx], r.cols[idx])
		kv[i] = vals[idx]
	}
	return joinKeyParts(parts), kv, nil
}

func (r *mirrorRun) fingerprint(vals []interface{}) [32]byte {
	cells := make([]string, len(r.cmpIdx))
	for i, idx := range r.cmpIdx {
		cells[i] = r.enc.key(r.s.reader, vals[idx], r.cols[idx])
	}
	return rowFingerprint(cells)
}

func (r *mirrorRun) hasNullKeyVals(kv []interface{}) bool {
	for _, v := range kv {
		if v == nil {
			return true
		}
	}
	return false
}

func (r *mirrorRun) addSample(kind string, kv []interface{}) {
	const maxSamples = 20
	if len(r.report.Samples) >= maxSamples {
		return
	}
	r.report.Samples = append(r.report.Samples, MirrorSample{Kind: kind, Key: keyDisplayOf(kv)})
}

// repair 执行修复：先删后写。
// 顺序很重要——先 DELETE 腾出唯一键，避免「主键被改过」的行在 upsert 时撞上旧行。
func (r *mirrorRun) repair(insertKeys, updateKeys, deleteKeys [][]interface{}) error {
	s := r.s

	// 第 4 道护栏：待删比例超过阈值时整体拒绝。
	// 这种情况通常意味着源端数据本身不对（连错库、被误清空），此时任何修复都不可信。
	if len(deleteKeys) > 0 {
		ratio := 0.0
		if r.report.TargetRows > 0 {
			ratio = float64(len(deleteKeys)) / float64(r.report.TargetRows)
		}
		if ratio > r.opts.DeleteRatioGuard {
			msg := fmt.Sprintf("表 %s 待删除 %d 行，占目标端 %d 行的 %.1f%%，超过 delete_ratio_guard=%.0f%%，已拒绝执行（未做任何修改）；"+
				"确认无误后可调高该阈值或用 -table 单独处理",
				r.target, len(deleteKeys), r.report.TargetRows, ratio*100, r.opts.DeleteRatioGuard*100)
			r.report.Guard = msg
			return fmt.Errorf("%s", msg)
		}
	}

	// 删除：受 allow_delete 总闸与 RowDeleter 能力双重约束。
	if len(deleteKeys) > 0 && r.opts.AllowDelete {
		rd, ok := s.writer.(dialect.RowDeleter)
		if !ok {
			return fmt.Errorf("目标方言 %s 未实现按主键删除（dialect.RowDeleter），无法执行删除，请在配置中关闭 allow_delete 仅做对账",
				s.cfg.Target.Dialect)
		}
		if r.opts.BackupDeleted {
			if err := r.backupDeleted(deleteKeys); err != nil {
				return err
			}
		}
		dstPK := make([]string, len(r.keyCols))
		for i, k := range r.keyCols {
			dstPK[i] = r.t.TargetColName(k)
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ResolveBatchTimeout())
		n, err := rd.DeleteByPKs(ctx, s.targetDB, r.target, dstPK, deleteKeys)
		cancel()
		if err != nil {
			return err
		}
		r.report.AppliedDel = n
		s.log.Infof("表 %s 已删除 %d 行", r.target, n)
	} else if len(deleteKeys) > 0 {
		s.log.Warnf("表 %s 有 %d 行仅存在于目标端，但 allow_delete=false，未执行删除", r.target, len(deleteKeys))
	}

	// 插入与更新都走同一条路：从源端重读整行，再幂等 upsert。
	// ON DUPLICATE KEY UPDATE / MERGE / ON CONFLICT 本来就是「有则更新、无则插入」，语义完全吻合。
	fixKeys := append(append([][]interface{}{}, insertKeys...), updateKeys...)
	if len(fixKeys) == 0 {
		r.report.AppliedOK = true
		return nil
	}

	colNames := make([]string, len(r.cols))
	for i, c := range r.cols {
		colNames[i] = r.t.TargetColName(c.Name)
	}
	batchSize := r.t.ResolveBatchSize(s.cfg.ResolveBatchSize())
	if batchSize < 1 {
		batchSize = 1000
	}

	var written int64
	for start := 0; start < len(fixKeys); start += batchSize {
		end := start + batchSize
		if end > len(fixKeys) {
			end = len(fixKeys)
		}
		rows, err := r.readSourceBatch(fixKeys[start:end])
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ResolveBatchTimeout())
		n, err := s.writer.BulkUpsert(ctx, s.targetDB, r.target, colNames, rows, true)
		cancel()
		if err != nil {
			return fmt.Errorf("表 %s 修复写入失败: %w", r.target, err)
		}
		written += n
	}
	r.report.AppliedOK = true
	r.report.AppliedRows = written
	s.log.Infof("表 %s 已写入 %d 行（插入 %d、更新 %d）", r.target, written, len(insertKeys), len(updateKeys))
	return nil
}

// readSourceBatch 按主键读取源端整行并归一化，顺序不保证，但 upsert 不关心顺序。
func (r *mirrorRun) readSourceBatch(keys [][]interface{}) ([][]interface{}, error) {
	rows, err := r.fetchSourceRows(keys)
	if err != nil {
		return nil, err
	}
	out := make([][]interface{}, 0, len(rows))
	for _, vals := range rows {
		norm := make([]interface{}, len(vals))
		for i, v := range vals {
			norm[i] = r.s.reader.Normalize(v, r.cols[i].DBType)
		}
		out = append(out, norm)
	}
	return out, nil
}

// backupDeleted 把待删整行导出到本地文件。
//
// 必须从目标端读：这些行在源端已经不存在了，去源端查只会得到空结果。
// 没有写进目标库的 godbsync_deleted 表：那需要跨方言建表 + DDL 权限，
// 而删除是低频操作，落成本地文件同样可查、可导入，且不会因为备份表本身写失败而阻塞删除。
func (r *mirrorRun) backupDeleted(keys [][]interface{}) error {
	rows, err := r.fetchTargetRows(keys)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	dir := "godbsync_deleted"
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("创建删除备份目录失败: %w", err)
	}
	name := fmt.Sprintf("%s_%s.tsv", sanitizeFilePart(r.target), time.Now().Format("20060102_150405"))
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("创建删除备份文件失败: %w", err)
	}
	defer f.Close()

	header := make([]string, len(r.cols))
	for i, c := range r.cols {
		header[i] = c.Name
	}
	if _, err := fmt.Fprintln(f, strings.Join(header, "\t")); err != nil {
		return err
	}
	for _, vals := range rows {
		cells := make([]string, len(vals))
		for i, v := range vals {
			cells[i] = strings.ReplaceAll(valueToStringOrEmpty(v), "\t", " ")
		}
		if _, err := fmt.Fprintln(f, strings.Join(cells, "\t")); err != nil {
			return err
		}
	}
	r.s.log.Warnf("表 %s 待删行已备份到 %s（%d 行）", r.target, path, len(rows))
	return nil
}

// ----------------------------------------------------------------
// 小工具
// ----------------------------------------------------------------

// keyDisplayOf 把原始键值拼成可读形式（报告与日志用）。
func keyDisplayOf(kv []interface{}) string {
	parts := make([]string, len(kv))
	for i, v := range kv {
		parts[i] = valueToStringOrEmpty(v)
	}
	return strings.Join(parts, ",")
}

// joinKeyParts 用长度前缀拼接键分量，避免文本里含分隔符时串位。
func joinKeyParts(parts []string) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(strconv.Itoa(len(p)))
		b.WriteByte(':')
		b.WriteString(p)
	}
	return b.String()
}

func findColumnFold(cols []types.Column, name string) int {
	for i, c := range cols {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

func isKeyIndex(idxs []int, i int) bool {
	for _, k := range idxs {
		if k == i {
			return true
		}
	}
	return false
}

func minOf(a, b interface{}) (float64, bool) {
	af, aok := toFloat64(a)
	bf, bok := toFloat64(b)
	switch {
	case aok && bok:
		return math.Min(af, bf), true
	case aok:
		return af, true
	case bok:
		return bf, true
	}
	return 0, false
}

func maxOf(a, b interface{}) (float64, bool) {
	af, aok := toFloat64(a)
	bf, bok := toFloat64(b)
	switch {
	case aok && bok:
		return math.Max(af, bf), true
	case aok:
		return af, true
	case bok:
		return bf, true
	}
	return 0, false
}

func sanitizeFilePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "table"
	}
	return b.String()
}
