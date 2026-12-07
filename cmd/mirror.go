package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/sirupsen/logrus"

	"godbsync/config"
	"godbsync/internal/syncer"
)

// runMirror 实现 mirror 子命令：对账（默认只读）与修复（--apply）。
//
// 退出码刻意区分三种结果，否则没法用它做告警：
//
//	0 一致（或 apply 后已修复收敛）
//	1 存在差异（compare 模式）
//	2 执行出错（连不上库、护栏拒绝、配置不支持）
//
// 与其它命令「错误=1」的约定不同，这是有意为之：不一致与跑挂了必须能分开。
func runMirror(s *syncer.Syncer, cfg *config.Config, filter []string, apply bool, reportFmt string, log *logrus.Logger) int {
	tables := s.Tables(filter)
	targets := make([]config.TableConfig, 0, len(tables))
	for _, t := range tables {
		if !t.IsMirror() {
			log.Warnf("表 %s 非 mirror 模式（mode=%s），跳过；如需对账请改为 mode: mirror", t.Name, t.ResolveMode())
			continue
		}
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		log.Errorf("没有可对账的表（需要 mode: mirror）")
		return 2
	}

	var (
		reports []*syncer.MirrorReport
		failed  bool
		diff    bool
	)
	for _, t := range targets {
		rep, err := s.Mirror(t, apply)
		if rep != nil {
			reports = append(reports, rep)
		}
		if err != nil {
			log.Errorf("对账 %s 失败: %v", t.Name, err)
			failed = true
			continue
		}
		if apply {
			// apply 后仍残留待删行（allow_delete=false 挡住了），说明差异并没有真正收敛。
			if rep.Deletes > rep.AppliedDel {
				diff = true
			}
		} else if rep.HasDiff() {
			diff = true
		}
	}

	if strings.EqualFold(reportFmt, "json") {
		if err := printMirrorJSON(reports); err != nil {
			log.Errorf("输出 JSON 报告失败: %v", err)
			return 2
		}
	} else {
		for _, rep := range reports {
			printMirrorReport(rep)
		}
	}

	switch {
	case failed:
		return 2
	case diff:
		return 1
	}
	return 0
}

// printMirrorReport 输出单表对账结论。
//
// 刻意不逐行打印差异：一个 1400 万行的表差 3000 行，刷 3000 行日志没人看。
// 按「类型 + 列分布 + 样例」给出结论，并把「某列大面积不同」单独提示——
// 这类通常是类型/精度没对齐，逐行修反而越修越乱。
func printMirrorReport(rep *syncer.MirrorReport) {
	fmt.Printf("\n表 %s   源 %s 行   目标 %s 行   耗时 %s\n",
		rep.Table, formatCount(rep.SourceRows), formatCount(rep.TargetRows), rep.Elapsed.Round(1e6))

	if rep.Guard != "" {
		fmt.Printf("  ⛔ 已拒绝执行：%s\n", rep.Guard)
		return
	}

	fmt.Printf("  仅源端有(INSERT)   %s\n", formatCount(rep.Inserts))
	fmt.Printf("  仅目标端有(DELETE) %s\n", formatCount(rep.Deletes))
	fmt.Printf("  内容不一致(UPDATE) %s\n", formatCount(rep.Updates))
	if rep.Precision > 0 {
		fmt.Printf("  仅精度差异          %s   （列精度不一致，逐行修复无法收敛，建议先对齐表结构）\n", formatCount(rep.Precision))
	}

	if len(rep.ColumnDiffs) > 0 {
		type colCount struct {
			name string
			n    int64
		}
		list := make([]colCount, 0, len(rep.ColumnDiffs))
		for k, v := range rep.ColumnDiffs {
			list = append(list, colCount{k, v})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].n != list[j].n {
				return list[i].n > list[j].n
			}
			return list[i].name < list[j].name
		})
		parts := make([]string, 0, len(list))
		for _, c := range list {
			parts = append(parts, fmt.Sprintf("%s(%s)", c.name, formatCount(c.n)))
		}
		fmt.Printf("  差异列分布          %s\n", strings.Join(parts, ", "))

		// 某列占了绝大多数行差异 → 大概率是类型/精度/编码问题，而不是数据问题。
		if rep.Updates > 0 && list[0].n*10 >= rep.Updates*9 {
			fmt.Printf("  ⚠ 提示：%s 列在 %s/%s 的差异行中都不一致，疑似系统性差异（类型或字符集未对齐），建议先改表结构而非逐行修复\n",
				list[0].name, formatCount(list[0].n), formatCount(rep.Updates))
		}
	}

	if len(rep.Samples) > 0 {
		var ins, upd, del []string
		for _, s := range rep.Samples {
			switch s.Kind {
			case "insert":
				ins = append(ins, s.Key)
			case "update":
				upd = append(upd, s.Key)
			case "delete":
				del = append(del, s.Key)
			}
		}
		if len(ins) > 0 {
			fmt.Printf("  INSERT 样例         %s\n", sampleList(ins))
		}
		if len(upd) > 0 {
			fmt.Printf("  UPDATE 样例         %s\n", sampleList(upd))
		}
		if len(del) > 0 {
			fmt.Printf("  DELETE 样例         %s\n", sampleList(del))
		}
	}

	switch {
	case rep.AppliedOK:
		fmt.Printf("  ✓ 已修复：写入 %s 行，删除 %s 行\n", formatCount(rep.AppliedRows), formatCount(rep.AppliedDel))
		if rep.Deletes > rep.AppliedDel {
			fmt.Printf("  ⚠ 仍有 %s 行仅存在于目标端未删除（allow_delete=false）\n", formatCount(rep.Deletes-rep.AppliedDel))
		}
	case !rep.HasDiff():
		fmt.Printf("  ✓ 两侧一致\n")
	}
}

func sampleList(keys []string) string {
	const max = 5
	if len(keys) > max {
		return strings.Join(keys[:max], ", ") + fmt.Sprintf(" …（共 %d 条）", len(keys))
	}
	return strings.Join(keys, ", ")
}

func printMirrorJSON(reports []*syncer.MirrorReport) error {
	type jsonReport struct {
		Table       string                `json:"table"`
		SourceRows  int64                 `json:"source_rows"`
		TargetRows  int64                 `json:"target_rows"`
		Inserts     int64                 `json:"inserts"`
		Updates     int64                 `json:"updates"`
		Deletes     int64                 `json:"deletes"`
		Precision   int64                 `json:"precision_diffs"`
		ColumnDiffs map[string]int64      `json:"column_diffs,omitempty"`
		Samples     []syncer.MirrorSample `json:"samples,omitempty"`
		Applied     bool                  `json:"applied"`
		AppliedRows int64                 `json:"applied_rows"`
		AppliedDel  int64                 `json:"applied_deletes"`
		Guard       string                `json:"guard,omitempty"`
		ElapsedMS   int64                 `json:"elapsed_ms"`
	}
	out := make([]jsonReport, 0, len(reports))
	for _, r := range reports {
		out = append(out, jsonReport{
			Table:       r.Table,
			SourceRows:  r.SourceRows,
			TargetRows:  r.TargetRows,
			Inserts:     r.Inserts,
			Updates:     r.Updates,
			Deletes:     r.Deletes,
			Precision:   r.Precision,
			ColumnDiffs: r.ColumnDiffs,
			Samples:     r.Samples,
			Applied:     r.AppliedOK,
			AppliedRows: r.AppliedRows,
			AppliedDel:  r.AppliedDel,
			Guard:       r.Guard,
			ElapsedMS:   r.Elapsed.Milliseconds(),
		})
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// formatCount 输出带千分位的计数，便于一眼看出量级。
func formatCount(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, ch := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}
