package syncer

import (
	"strings"
	"testing"
)

// TestJoinKeyParts_NoAmbiguity 长度前缀必须消除拼接歧义：
// ["ab","c"] 与 ["a","bc"] 不能得到同一个键，否则两行会被当成同一行。
func TestJoinKeyParts_NoAmbiguity(t *testing.T) {
	a := joinKeyParts([]string{"ab", "c"})
	b := joinKeyParts([]string{"a", "bc"})
	if a == b {
		t.Errorf("不同分量组合不应拼出相同键: %q", a)
	}
	if joinKeyParts([]string{"x"}) == joinKeyParts([]string{"x", ""}) {
		t.Errorf("单分量与「分量+空串」不应相同")
	}
}

// TestBoundaryValue 整数边界应还原为 int64（便于走索引、避免隐式转换）。
func TestBoundaryValue(t *testing.T) {
	if got, ok := boundaryValue(3.0).(int64); !ok || got != 3 {
		t.Errorf("整数值应还原为 int64(3)，得到 %#v", boundaryValue(3.0))
	}
	if _, ok := boundaryValue(3.5).(float64); !ok {
		t.Errorf("非整数应保持 float64，得到 %#v", boundaryValue(3.5))
	}
}

// TestRangeWhere 分块区间谓词：首块无下界、末块无上界、中间两边界都有。
func TestRangeWhere(t *testing.T) {
	quote := func(s string) string { return "`" + s + "`" }
	ph := func(n int) string { return "?" }

	where, args := rangeWhere(quote, ph, "id", mirrorChunk{})
	if where != "" || len(args) != 0 {
		t.Errorf("整表一块不应生成谓词，得到 %q / %v", where, args)
	}

	where, args = rangeWhere(quote, ph, "id", mirrorChunk{hi: int64(100)})
	if where != " WHERE `id` < ?" || len(args) != 1 {
		t.Errorf("首块只应有上界，得到 %q / %v", where, args)
	}

	where, args = rangeWhere(quote, ph, "id", mirrorChunk{lo: int64(100)})
	if where != " WHERE `id` >= ?" || len(args) != 1 {
		t.Errorf("末块只应有下界，得到 %q / %v", where, args)
	}

	where, args = rangeWhere(quote, ph, "id", mirrorChunk{lo: int64(100), hi: int64(200)})
	if where != " WHERE `id` >= ? AND `id` < ?" || len(args) != 2 {
		t.Errorf("中间块应有双边界，得到 %q / %v", where, args)
	}
}

// TestIsBinaryColumn 二进制列判定要覆盖四方言的类型名。
func TestIsBinaryColumn(t *testing.T) {
	binary := []string{"BLOB", "LONGBLOB", "RAW", "VARBINARY(64)", "IMAGE", "BYTEA"}
	for _, s := range binary {
		if !isBinaryColumn(s) {
			t.Errorf("%s 应判定为二进制列", s)
		}
	}
	text := []string{"VARCHAR2", "CLOB", "TEXT", "NVARCHAR(50)"}
	for _, s := range text {
		if isBinaryColumn(s) {
			t.Errorf("%s 不应判定为二进制列", s)
		}
	}
}

// TestSanitizeFilePart 备份文件名只保留安全字符，避免表带点号或特殊符号时写失败。
func TestSanitizeFilePart(t *testing.T) {
	if got := sanitizeFilePart("T_ORDER-1"); got != "T_ORDER-1" {
		t.Errorf("合法字符不应被替换，得到 %q", got)
	}
	if got := sanitizeFilePart("schema.table"); strings.Contains(got, ".") {
		t.Errorf("点号应被替换，得到 %q", got)
	}
	if got := sanitizeFilePart(""); got == "" {
		t.Errorf("空输入应回退默认名")
	}
}
