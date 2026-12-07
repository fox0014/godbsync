package dialect

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RowDeleter 是 Writer 的可选扩展：按主键批量删除目标端的行。
//
// mirror（对账）模式用它清掉「源端已删除、目标端还留着」的行。按可选接口的惯例
// （与 TableMetaReader / TableMetaWriter 一致），syncer 通过接口断言启用，
// 未实现该接口的目标方言在需要删除时会明确报错，而不是静默跳过。
type RowDeleter interface {
	// DeleteByPKs 删除 pkCols 指定的行；keys 中每行的元素顺序须与 pkCols 一致。
	// 返回实际删除行数。调用方负责控制单批 keys 规模，实现内部会再按方言参数上限分块。
	DeleteByPKs(ctx context.Context, db *sql.DB, table string, pkCols []string, keys [][]interface{}) (int64, error)
}

// DeleteByPKsChunked 是四方言共用的删除实现。
//
// 两个取舍：
//
//  1. 单列主键用 `col IN (?,?,...)`；多列主键展开成 `(a=? AND b=?) OR (...)`。
//     不用元组 IN `(a,b) IN ((1,2))` —— Oracle 与 SQL Server 都不支持该语法，
//     而展开成 OR 后四方言完全一致，且每段都是主键等值条件，仍能走主键索引。
//
//  2. 整批放在一个事务里。删除不可逆，一部分成功一部分失败会让「差异报告」
//     与实际数据对不上；要么全删，要么全不删，失败重跑自然收敛（对账是幂等的）。
//
// maxParams 是单条语句允许的最大绑定参数数（Oracle 的 IN 列表上限 1000、
// SQL Server 2100、MySQL 65535、PostgreSQL 65535），按主键列数折算成单块行数。
func DeleteByPKsChunked(ctx context.Context, db *sql.DB, table string,
	pkCols []string, keys [][]interface{},
	quote func(string) string, placeholder func(int) string, maxParams int) (int64, error) {
	if len(pkCols) == 0 {
		return 0, fmt.Errorf("删除 %s 失败：未指定主键列", table)
	}
	if len(keys) == 0 {
		return 0, nil
	}
	if maxParams < len(pkCols) {
		maxParams = len(pkCols)
	}
	perChunk := maxParams / len(pkCols)
	if perChunk < 1 {
		perChunk = 1
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("删除 %s 开启事务失败: %w", table, err)
	}
	var total int64
	for start := 0; start < len(keys); start += perChunk {
		end := start + perChunk
		if end > len(keys) {
			end = len(keys)
		}
		chunk := keys[start:end]
		q, args, qerr := buildDeleteByPKsSQL(table, pkCols, chunk, quote, placeholder)
		if qerr != nil {
			_ = tx.Rollback()
			return total, qerr
		}
		res, xerr := tx.ExecContext(ctx, q, args...)
		if xerr != nil {
			_ = tx.Rollback()
			return total, fmt.Errorf("删除 %s 失败（块 %d..%d）: %w", table, start, end, xerr)
		}
		if n, aerr := res.RowsAffected(); aerr == nil && n > 0 {
			total += n
		}
	}
	if err := tx.Commit(); err != nil {
		return total, fmt.Errorf("删除 %s 提交事务失败: %w", table, err)
	}
	return total, nil
}

// buildDeleteByPKsSQL 生成一条按主键删除的语句及其参数。
// 占位符编号从 1 开始、跨 OR 条件连续递增（PostgreSQL 的 $n 要求连续）。
func buildDeleteByPKsSQL(table string, pkCols []string, keys [][]interface{},
	quote func(string) string, placeholder func(int) string) (string, []interface{}, error) {
	for i, k := range keys {
		if len(k) != len(pkCols) {
			return "", nil, fmt.Errorf("删除 %s 失败：第 %d 行主键有 %d 列，期望 %d 列", table, i, len(k), len(pkCols))
		}
	}

	if len(pkCols) == 1 {
		phs := make([]string, len(keys))
		args := make([]interface{}, 0, len(keys))
		for i, k := range keys {
			phs[i] = placeholder(i + 1)
			args = append(args, k[0])
		}
		q := fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s)",
			quote(table), quote(pkCols[0]), strings.Join(phs, ", "))
		return q, args, nil
	}

	conds := make([]string, 0, len(keys))
	args := make([]interface{}, 0, len(keys)*len(pkCols))
	n := 0
	for _, k := range keys {
		parts := make([]string, len(pkCols))
		for j, col := range pkCols {
			n++
			parts[j] = quote(col) + " = " + placeholder(n)
			args = append(args, k[j])
		}
		conds = append(conds, "("+strings.Join(parts, " AND ")+")")
	}
	q := fmt.Sprintf("DELETE FROM %s WHERE %s", quote(table), strings.Join(conds, " OR "))
	return q, args, nil
}
