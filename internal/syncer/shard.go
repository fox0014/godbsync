package syncer

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"godbsync/config"
	"godbsync/internal/state"
	"godbsync/internal/types"
)

// maxShards 是分片数硬上限。
// 段数不是越多越快：每段占一个读连接，目标侧还有写入并发，Oracle 的 processes 与
// 目标库连接池都有上限，超过 16 段后调度与连接开销会吃掉并行收益。
const maxShards = 16

// shardSegment 是一段待同步的锚点区间 [lo, hi)。
// lo 为 nil 表示无下界（首段），hi 为 nil 表示无上界（尾段开放，覆盖同步期间新增的行）。
// anchor 非 nil 表示该段有断点，从 anchor 之后续传。
type shardSegment struct {
	id     int
	lo     interface{}
	hi     interface{}
	anchor interface{}
	done   bool
	loStr  string
	hiStr  string
}

// shardsEligible 判断一张表能否走分片路径。
//
// 只有「单列、数值型」锚点可分片：
//   - ROWID 是不透明伪列，不能插值也不能可靠比较大小；
//   - 字符串/日期锚点需要采样边界（后续版本），本期退化为单段更安全；
//   - 多列/无主键本来就不可锚定，沿用现有的无序全量。
func (s *Syncer) shardsEligible(t config.TableConfig, cols []types.Column, anchorIdx int, anchorIsRowID bool) bool {
	if anchorIsRowID || anchorIdx < 0 || anchorIdx >= len(cols) {
		return false
	}
	if s.cfg.ResolveShards(t) <= 1 {
		return false
	}
	return s.reader.IsNumericType(cols[anchorIdx].DBType)
}

// fullSyncSharded 执行分片全量同步。
//
// 与单段路径的唯一语义差别是断点粒度：每段独立记录，全部段完成才写老的单值断点。
// 中断后重跑只补未完成的段；已完成段即使重复执行也是幂等覆盖。
func (s *Syncer) fullSyncSharded(t config.TableConfig, target, srcRef string, cols []types.Column, anchorName string, anchorIdx int, anchorKind string, fresh bool, tracker *progressTracker) (*ValidateBoundary, error) {
	if err := s.state.EnsureShardTable(); err != nil {
		return nil, err
	}
	n := s.cfg.ResolveShards(t)
	if n > maxShards {
		n = maxShards
	}
	col := cols[anchorIdx]

	existing, err := s.state.ListShards(target)
	if err != nil {
		return nil, err
	}

	switch {
	case t.Truncate && (fresh || !hasPendingShard(existing)):
		s.log.Infof("清空目标表 %s 并重置分片断点（%d 段）", target, n)
		if err := s.writer.Truncate(s.targetDB, target); err != nil {
			return nil, err
		}
		if err := s.state.ClearShards(target); err != nil {
			return nil, err
		}
		if err := s.state.ClearCheckpoint(target); err != nil {
			return nil, err
		}
		existing = nil
	case t.Truncate && !fresh:
		s.log.Infof("目标表 %s 存在未完成的分片进度，跳过清空，续传剩余段", target)
	case fresh:
		s.log.Infof("指定 --fresh，重置表 %s 的分片断点", target)
		if err := s.state.ClearShards(target); err != nil {
			return nil, err
		}
		if err := s.state.ClearCheckpoint(target); err != nil {
			return nil, err
		}
		existing = nil
	}

	segs, err := s.planShards(target, srcRef, col, n, existing)
	if err != nil {
		return nil, err
	}
	s.log.Infof("开始分片全量同步 %s -> %s（%d 段）", srcRef, target, len(segs))

	// 限流器必须在各段之间共享：每段各建一个的话，shards=4 时总速率会变成配置值的 4 倍。
	batchSize := t.ResolveBatchSize(s.cfg.ResolveBatchSize())
	lim := newRowLimiter(s.cfg.ResolveLimit(t), batchSize)

	total, lastAnchor, err := s.runShards(t, target, cols, col, anchorName, anchorIdx, segs, tracker, lim)
	if err != nil {
		return nil, err
	}
	s.log.Infof("分片全量完成 %s: 共写入 %d 行", target, total)

	// 全部分片完成后才写单值断点：monitor / validate 仍按「整表已同步到 X」理解，
	// 不会把「某一段的进度」误当成整表状态。
	if lastAnchor != nil {
		anchorStr := s.anchorString(lastAnchor, col.DBType)
		if e := s.state.SetCheckpoint(target, anchorStr, anchorKind); e != nil {
			return nil, fmt.Errorf("写入整表断点失败: %w", e)
		}
		return &ValidateBoundary{Column: anchorName, Value: lastAnchor}, nil
	}
	return nil, nil
}

// planShards 复用已有的段边界，或按锚点值域重新规划。
//
// 边界必须持久化：两次运行若各自重算，段划分不同会让续传读到错位的区间。
func (s *Syncer) planShards(target, srcRef string, col types.Column, n int, existing []state.ShardRow) ([]shardSegment, error) {
	if len(existing) == n {
		if segs, err := segmentsFromRows(existing, col); err == nil {
			s.log.Infof("表 %s 复用已有的 %d 段区间", target, n)
			return segs, nil
		} else {
			s.log.Warnf("表 %s 的分片记录无法解析（%v），重新规划区间", target, err)
		}
	}
	if len(existing) > 0 && len(existing) != n {
		s.log.Infof("表 %s 的分片数由 %d 调整为 %d，重新规划区间（已完成段的进度作废）",
			target, len(existing), n)
	}
	if err := s.state.ClearShards(target); err != nil {
		return nil, err
	}

	lo, hi, err := s.shardMinMax(srcRef, s.reader.QuoteIdentifier(col.Name))
	if err != nil {
		return nil, err
	}
	loF, okLo := toFloat64(lo)
	hiF, okHi := toFloat64(hi)

	// 空表、或值域不足以切分、或超出 float64 精确范围：退化为单段（无边界）。
	fallback := ""
	switch {
	case !okLo || !okHi:
		fallback = "锚点取值不是数值"
	case hiF <= loF:
		fallback = "锚点值域为空或只有一个值"
	case math.Abs(loF) > 1<<53 || math.Abs(hiF) > 1<<53:
		fallback = "锚点超出 float64 精确范围，插值会切出错位区间"
	}
	if fallback != "" {
		s.log.Warnf("表 %s 退化为单段同步：%s", target, fallback)
		if e := s.state.SaveShard(state.ShardRow{TableName: target, ShardID: 0}); e != nil {
			return nil, e
		}
		return []shardSegment{{id: 0}}, nil
	}

	bounds := shardBounds(loF, hiF, n)
	segs := make([]shardSegment, n)
	for i := 0; i < n; i++ {
		segs[i].id = i
		segs[i].lo, segs[i].hi = bounds[i][0], bounds[i][1]
		if segs[i].lo != nil {
			segs[i].loStr = formatShardBound(segs[i].lo)
		}
		if segs[i].hi != nil {
			segs[i].hiStr = formatShardBound(segs[i].hi)
		}
		if e := s.state.SaveShard(state.ShardRow{
			TableName: target,
			ShardID:   i,
			Lo:        segs[i].loStr,
			Hi:        segs[i].hiStr,
		}); e != nil {
			return nil, e
		}
	}
	return segs, nil
}

// shardBounds 把 [loF, hiF] 等分成 n 段，返回每段的 [下界, 上界]。
//
// 三条性质必须成立（见 shard_test.go）：
//   - 首段下界为 nil、尾段上界为 nil：用「无界」表达表的真实两端，
//     避免源端在同步期间插入更小/更大的值后，这些行落在所有区间之外；
//   - 相邻段严格衔接：第 i 段的上界等于第 i+1 段的下界（前一区间闭合、后一区间左闭）；
//   - 并集覆盖整个值域且不重叠，否则会重复计数或漏行。
func shardBounds(loF, hiF float64, n int) [][2]interface{} {
	step := (hiF - loF) / float64(n)
	out := make([][2]interface{}, n)
	for i := 0; i < n; i++ {
		if i > 0 {
			out[i][0] = boundaryValue(loF + step*float64(i))
		}
		if i < n-1 {
			out[i][1] = boundaryValue(loF + step*float64(i+1))
		}
	}
	return out
}

// segmentsFromRows 把持久化的段记录还原成内存结构。任一字段解析失败即整体重规划。
func segmentsFromRows(rows []state.ShardRow, col types.Column) ([]shardSegment, error) {
	out := make([]shardSegment, len(rows))
	for i, r := range rows {
		seg := shardSegment{id: r.ShardID, done: r.Done, loStr: r.Lo, hiStr: r.Hi}
		if r.Lo != "" {
			v, err := parseShardBound(col, r.Lo)
			if err != nil {
				return nil, fmt.Errorf("段 %d 下界 %q 无法解析: %w", r.ShardID, r.Lo, err)
			}
			seg.lo = v
		}
		if r.Hi != "" {
			v, err := parseShardBound(col, r.Hi)
			if err != nil {
				return nil, fmt.Errorf("段 %d 上界 %q 无法解析: %w", r.ShardID, r.Hi, err)
			}
			seg.hi = v
		}
		// 断点无论该段是否完成都要解析：已完成段不再查询，但它的终点要参与
		// 「整表断点」的计算，否则全段完成后续跑会算出 nil 进度。
		if r.Anchor != "" {
			v, err := parseShardBound(col, r.Anchor)
			if err != nil {
				return nil, fmt.Errorf("段 %d 断点 %q 无法解析: %w", r.ShardID, r.Anchor, err)
			}
			seg.anchor = v
		}
		out[i] = seg
	}
	return out, nil
}

// hasPendingShard 报告是否还有未完成的段（决定 truncate 能否跳过）。
func hasPendingShard(rows []state.ShardRow) bool {
	for _, r := range rows {
		if !r.Done {
			return true
		}
	}
	return false
}

func (s *Syncer) shardMinMax(ref, quotedCol string) (interface{}, interface{}, error) {
	q := fmt.Sprintf("SELECT MIN(%s), MAX(%s) FROM %s", quotedCol, quotedCol, ref)
	var lo, hi interface{}
	if err := s.sourceDB.QueryRow(q).Scan(&lo, &hi); err != nil {
		return nil, nil, fmt.Errorf("统计 %s 的 %s 取值范围失败: %w", ref, quotedCol, err)
	}
	return lo, hi, nil
}

// formatShardBound 把边界值序列化成可用于配置/进度库的字符串。
// 整数用十进制、浮点用最短往返表示，避免 %v 的科学计数法影响可读性与回读。
func formatShardBound(v interface{}) string {
	switch x := v.(type) {
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case []byte:
		return string(x)
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// parseShardBound 按锚点列类型把字符串还原成可绑定的值。
func parseShardBound(col types.Column, s string) (interface{}, error) {
	if strings.EqualFold(s, "NULL") {
		return nil, nil
	}
	// 时间列优先按时间解析，避免 "20261207" 这类值被误判成整数。
	up := strings.ToUpper(col.DBType)
	if strings.Contains(up, "DATE") || strings.Contains(up, "TIME") {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, nil
		}
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, nil
	}
	// 非数值列（本期不会分片，复用时容错）按字符串返回。
	return s, nil
}

// runShards 并行执行各段，返回总写入行数与所有段中最大的锚点。
// 单段失败不中止其他段（它们各自有断点），但会汇总错误让调用方感知。
func (s *Syncer) runShards(t config.TableConfig, target string, cols []types.Column, col types.Column, anchorName string, anchorIdx int, segs []shardSegment, tracker *progressTracker, lim *rowLimiter) (int64, interface{}, error) {
	// 每段 worker 数 = 总并发 / 段数，保证「段内并发 × 段数」不超过配置总并发。
	segWorkers := s.cfg.Workers / len(segs)
	if segWorkers < 1 {
		segWorkers = 1
	}

	var (
		wg       sync.WaitGroup
		total    atomic.Int64
		mu       sync.Mutex
		firstErr error
		anchors  = make([]interface{}, len(segs))
	)

	for _, seg := range segs {
		seg := seg
		if seg.done {
			// 已完成段不重跑，但它的断点参与整表进度计算。
			if seg.anchor != nil {
				anchors[seg.id] = seg.anchor
			}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, anchor, err := s.syncShard(t, target, cols, col, anchorName, anchorIdx, seg, segWorkers, tracker, lim)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			total.Add(n)
			mu.Lock()
			anchors[seg.id] = anchor
			mu.Unlock()
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return total.Load(), nil, firstErr
	}

	var last interface{}
	for _, a := range anchors {
		if a == nil {
			continue
		}
		if last == nil || anchorGreater(a, last) {
			last = a
		}
	}
	return total.Load(), last, nil
}

// syncShard 同步单段：构造带区间的查询，走并发管道，周期把该段进度写入分片表。
func (s *Syncer) syncShard(t config.TableConfig, target string, cols []types.Column, col types.Column, anchorName string, anchorIdx int, seg shardSegment, segWorkers int, tracker *progressTracker, lim *rowLimiter) (int64, interface{}, error) {
	colNames := make([]string, len(cols))
	for i, c := range cols {
		colNames[i] = t.TargetColName(c.Name)
	}
	batchSize := t.ResolveBatchSize(s.cfg.ResolveBatchSize())
	anchorSQL := s.reader.QuoteIdentifier(anchorName)

	// 续传时用 anchor 替代下界（anchor 必然 >= lo，等价且区间更窄）。
	var (
		conds []string
		args  []interface{}
	)
	add := func(op string, v interface{}) {
		conds = append(conds, fmt.Sprintf("%s %s %s", anchorSQL, op, s.reader.Placeholder(len(args)+1)))
		args = append(args, v)
	}
	if seg.anchor != nil {
		add(">", seg.anchor)
	} else if seg.lo != nil {
		add(">=", seg.lo)
	}
	if seg.hi != nil {
		add("<", seg.hi)
	}

	query := fmt.Sprintf("SELECT * FROM %s", t.SourceRef(s.cfg.Source.Schema))
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += fmt.Sprintf(" ORDER BY %s ASC", anchorSQL)

	srcDB, closeSrc, err := s.sourceReadDB(t)
	if err != nil {
		return 0, nil, err
	}
	defer closeSrc()

	var lastRaw interface{}
	reader := func(jobs chan<- pipelineJob, stop <-chan struct{}) error {
		rows, err := srcDB.Query(query, args...)
		if err != nil {
			return fmt.Errorf("查询源表 %s 分片 %d 失败: %w", t.Name, seg.id, err)
		}
		defer rows.Close()

		var (
			seq   int64
			batch = make([][]interface{}, 0, batchSize)
			bwm   string
		)
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			if !lim.wait(stop, len(batch)) {
				return nil
			}
			select {
			case jobs <- pipelineJob{seq: seq, anchor: bwm, rows: batch}:
			case <-stop:
				return nil
			}
			seq++
			batch = make([][]interface{}, 0, batchSize)
			return nil
		}
		for rows.Next() {
			select {
			case <-stop:
				return nil
			default:
			}
			vals, e := s.reader.ScanRow(rows, len(cols))
			if e != nil {
				return fmt.Errorf("扫描源表 %s 分片 %d 失败: %w", t.Name, seg.id, e)
			}
			if anchorIdx >= 0 && anchorIdx < len(vals) {
				bwm = s.anchorString(vals[anchorIdx], col.DBType)
				lastRaw = vals[anchorIdx]
			}
			norm := make([]interface{}, len(vals))
			for i, v := range vals {
				norm[i] = s.reader.Normalize(v, cols[i].DBType)
			}
			batch = append(batch, norm)
			if len(batch) == batchSize {
				if e := flush(); e != nil {
					return e
				}
			}
		}
		if e := rows.Err(); e != nil {
			return fmt.Errorf("扫描源表 %s 分片 %d 出错: %w", t.Name, seg.id, e)
		}
		return flush()
	}

	persist := func(wm interface{}) error {
		anchorStr, ok := wm.(string)
		if !ok {
			return fmt.Errorf("分片断点类型不匹配：期望 string，实际 %T", wm)
		}
		return s.state.SaveShard(state.ShardRow{
			TableName: target,
			ShardID:   seg.id,
			Lo:        seg.loStr,
			Hi:        seg.hiStr,
			Anchor:    anchorStr,
		})
	}

	n, finalAnchor, err := s.runConcurrentPipeline(target, colNames, batchSize, segWorkers, t.IgnoreErrors, true, reader, persist, tracker)
	if err != nil {
		return n, nil, err
	}

	// 标记完成：重跑时直接跳过。断点取管道返回的安全点，缺失时退回最后读到的值。
	doneAnchor := ""
	if lastRaw != nil {
		doneAnchor = formatShardBound(lastRaw)
	}
	if a, ok := finalAnchor.(string); ok && a != "" {
		doneAnchor = a
	}
	if e := s.state.SaveShard(state.ShardRow{
		TableName: target,
		ShardID:   seg.id,
		Lo:        seg.loStr,
		Hi:        seg.hiStr,
		Anchor:    doneAnchor,
		Done:      true,
	}); e != nil {
		return n, nil, e
	}
	return n, lastRaw, nil
}

// anchorGreater 比较两个锚点值（分片只用于数值列，统一按 float64 比大小）。
func anchorGreater(a, b interface{}) bool {
	af, aok := toFloat64(a)
	bf, bok := toFloat64(b)
	if aok && bok {
		return af > bf
	}
	return formatShardBound(a) > formatShardBound(b)
}
