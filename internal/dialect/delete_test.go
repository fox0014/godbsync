package dialect

import (
	"strconv"
	"testing"
)

func testQuote(s string) string { return "`" + s + "`" }

func testPlaceholder(n int) string { return strconv.Itoa(n) }

// TestBuildDeleteByPKsSQL_SingleColumn 单列主键用 IN 列表。
func TestBuildDeleteByPKsSQL_SingleColumn(t *testing.T) {
	q, args, err := buildDeleteByPKsSQL("t", []string{"id"},
		[][]interface{}{{1}, {2}, {3}}, testQuote, testPlaceholder)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "DELETE FROM `t` WHERE `id` IN (1, 2, 3)"
	if q != want {
		t.Errorf("SQL 不符\n got: %s\nwant: %s", q, want)
	}
	if len(args) != 3 {
		t.Errorf("参数个数 = %d, want 3", len(args))
	}
}

// TestBuildDeleteByPKsSQL_Composite 多列主键展开成 OR 条件（Oracle/SQL Server 不支持元组 IN）。
func TestBuildDeleteByPKsSQL_Composite(t *testing.T) {
	q, args, err := buildDeleteByPKsSQL("t", []string{"a", "b"},
		[][]interface{}{{1, 2}, {3, 4}}, testQuote, testPlaceholder)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "DELETE FROM `t` WHERE (`a` = 1 AND `b` = 2) OR (`a` = 3 AND `b` = 4)"
	if q != want {
		t.Errorf("SQL 不符\n got: %s\nwant: %s", q, want)
	}
	if len(args) != 4 {
		t.Errorf("参数个数 = %d, want 4", len(args))
	}
}

// TestBuildDeleteByPKsSQL_PlaceholderNumbering 占位符必须跨 OR 连续递增。
// PostgreSQL 的 $n 若不连续会直接报错。
func TestBuildDeleteByPKsSQL_PlaceholderNumbering(t *testing.T) {
	ph := func(n int) string { return "$" + strconv.Itoa(n) }
	q, args, err := buildDeleteByPKsSQL("t", []string{"a", "b"},
		[][]interface{}{{1, 2}, {3, 4}}, testQuote, ph)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "DELETE FROM `t` WHERE (`a` = $1 AND `b` = $2) OR (`a` = $3 AND `b` = $4)"
	if q != want {
		t.Errorf("占位符编号不符\n got: %s\nwant: %s", q, want)
	}
	if len(args) != 4 {
		t.Errorf("参数个数 = %d, want 4", len(args))
	}
}

// TestBuildDeleteByPKsSQL_KeyWidthMismatch 键列数与主键列数不一致时必须报错，
// 否则会把少一列的键拼进 SQL，删错行。
func TestBuildDeleteByPKsSQL_KeyWidthMismatch(t *testing.T) {
	if _, _, err := buildDeleteByPKsSQL("t", []string{"a", "b"},
		[][]interface{}{{1}}, testQuote, testPlaceholder); err == nil {
		t.Fatal("键宽度不匹配应返回错误")
	}
}

// TestBuildDeleteByPKsSQL_EmptyKeys 空键集合不应生成语句。
func TestBuildDeleteByPKsSQL_EmptyKeys(t *testing.T) {
	if _, _, err := buildDeleteByPKsSQL("t", []string{"a"}, nil, testQuote, testPlaceholder); err != nil {
		t.Fatalf("空键集合不应报错: %v", err)
	}
}
