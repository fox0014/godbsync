package state

import (
	"path/filepath"
	"testing"
)

// 分片进度要能：空表返回空、按段号有序、upsert 覆盖、按表清除。
func TestSQLiteShards(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shard_test.db")
	st, err := OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite 失败: %v", err)
	}
	defer st.Close()

	if rows, err := st.ListShards("T"); err != nil || len(rows) != 0 {
		t.Fatalf("空表应返回空切片: len=%d err=%v", len(rows), err)
	}

	// 乱序写入，验证读取时按 shard_id 升序。
	for _, i := range []int{2, 0, 1} {
		if err := st.SaveShard(ShardRow{TableName: "T", ShardID: i}); err != nil {
			t.Fatalf("SaveShard(%d) 失败: %v", i, err)
		}
	}
	rows, err := st.ListShards("T")
	if err != nil {
		t.Fatalf("ListShards 失败: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("应有 3 段，实际 %d", len(rows))
	}
	for i, r := range rows {
		if r.ShardID != i {
			t.Fatalf("第 %d 行段号应为 %d，实际 %d", i, i, r.ShardID)
		}
	}

	// upsert：同段再次写入应覆盖 anchor 与 done，而不是插入新行。
	if err := st.SaveShard(ShardRow{
		TableName: "T", ShardID: 1, Lo: "100", Hi: "200", Anchor: "150", Done: true,
	}); err != nil {
		t.Fatalf("更新分片失败: %v", err)
	}
	rows, _ = st.ListShards("T")
	if len(rows) != 3 {
		t.Fatalf("更新后仍应为 3 段，实际 %d", len(rows))
	}
	if !rows[1].Done || rows[1].Anchor != "150" || rows[1].Lo != "100" || rows[1].Hi != "200" {
		t.Fatalf("分片更新未生效: %+v", rows[1])
	}

	// 只清目标表，另一张表的记录须保留。
	_ = st.SaveShard(ShardRow{TableName: "OTHER", ShardID: 0})
	if err := st.ClearShards("T"); err != nil {
		t.Fatalf("ClearShards 失败: %v", err)
	}
	if rows, _ = st.ListShards("T"); len(rows) != 0 {
		t.Fatalf("清除后应为 0 段，实际 %d", len(rows))
	}
	if rows, _ = st.ListShards("OTHER"); len(rows) != 1 {
		t.Fatalf("其它表的记录不应被清除，实际 %d", len(rows))
	}
}
