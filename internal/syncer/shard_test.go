package syncer

import (
	"testing"

	"godbsync/internal/state"
	"godbsync/internal/types"
)

// 分段的三个性质：首段无下界、尾段无上界、相邻段严格衔接且不重叠。
func TestShardBoundsCoverage(t *testing.T) {
	cases := []struct {
		lo, hi float64
		n      int
	}{
		{0, 100, 4},
		{1, 10, 3},
		{-50, 50, 5},
		{0, 1, 2},
		{100, 101, 8},
	}
	for _, c := range cases {
		b := shardBounds(c.lo, c.hi, c.n)
		if len(b) != c.n {
			t.Fatalf("lo=%v hi=%v n=%d：段数 %d，期望 %d", c.lo, c.hi, c.n, len(b), c.n)
		}
		if b[0][0] != nil {
			t.Fatalf("首段下界应为 nil，实际 %v", b[0][0])
		}
		if b[c.n-1][1] != nil {
			t.Fatalf("尾段上界应为 nil（开放），实际 %v", b[c.n-1][1])
		}
		for i := 1; i < c.n; i++ {
			if b[i][0] == nil {
				t.Fatalf("第 %d 段缺下界", i)
			}
			if b[i-1][1] == nil {
				t.Fatalf("第 %d 段缺上界", i-1)
			}
			if got, want := formatShardBound(b[i][0]), formatShardBound(b[i-1][1]); got != want {
				t.Fatalf("段 %d 与 %d 未衔接：上界 %s，下界 %s", i-1, i, want, got)
			}
		}
	}
}

func TestShardBoundsIntegers(t *testing.T) {
	b := shardBounds(0, 100, 4)
	want := []string{"25", "50", "75"}
	for i := 1; i < 4; i++ {
		if got := formatShardBound(b[i][0]); got != want[i-1] {
			t.Fatalf("段 %d 下界 = %s，期望 %s", i, got, want[i-1])
		}
		// 整数边界必须还原成 int64：SQL Server 对 BIGINT 列绑定 float 会走隐式转换。
		if _, ok := b[i][0].(int64); !ok {
			t.Fatalf("段 %d 边界应为 int64，实际 %T", i, b[i][0])
		}
	}
}

// 边界字符串要能原样往返：续传依赖它从进度库还原成可绑定的值。
func TestShardBoundRoundTrip(t *testing.T) {
	col := types.Column{DBType: "BIGINT"}
	for _, s := range []string{"0", "-1", "1234567890"} {
		v, err := parseShardBound(col, s)
		if err != nil {
			t.Fatalf("解析 %q 失败: %v", s, err)
		}
		if got := formatShardBound(v); got != s {
			t.Fatalf("往返不一致：%q -> %v -> %q", s, v, got)
		}
	}

	fcol := types.Column{DBType: "DECIMAL"}
	if v, err := parseShardBound(fcol, "1234.5"); err != nil {
		t.Fatalf("解析浮点失败: %v", err)
	} else if got := formatShardBound(v); got != "1234.5" {
		t.Fatalf("浮点往返不一致：%q", got)
	}
}

func TestSegmentsFromRows(t *testing.T) {
	col := types.Column{DBType: "BIGINT"}
	rows := []state.ShardRow{
		{ShardID: 0, Hi: "100", Done: true, Anchor: "99"},
		{ShardID: 1, Lo: "100", Done: false, Anchor: "150"},
		{ShardID: 2, Lo: "200"},
	}
	segs, err := segmentsFromRows(rows, col)
	if err != nil {
		t.Fatalf("还原分片失败: %v", err)
	}
	if len(segs) != 3 {
		t.Fatalf("段数 %d，期望 3", len(segs))
	}
	// 已完成段也要保留 anchor：它参与整表断点的计算。
	if segs[0].anchor != int64(99) {
		t.Fatalf("已完成段 anchor = %v，期望 99", segs[0].anchor)
	}
	if segs[0].lo != nil {
		t.Fatalf("首段下界应为 nil，实际 %v", segs[0].lo)
	}
	if segs[2].hi != nil {
		t.Fatalf("尾段上界应为 nil，实际 %v", segs[2].hi)
	}
	if segs[1].anchor != int64(150) {
		t.Fatalf("未完成段 anchor = %v，期望 150", segs[1].anchor)
	}
}

func TestHasPendingShard(t *testing.T) {
	if hasPendingShard(nil) {
		t.Fatal("无记录不应判为有待完成段")
	}
	if !hasPendingShard([]state.ShardRow{{ShardID: 0, Done: false}}) {
		t.Fatal("未完成段应被识别")
	}
	if hasPendingShard([]state.ShardRow{{ShardID: 0, Done: true}, {ShardID: 1, Done: true}}) {
		t.Fatal("全部完成不应判为有待完成段")
	}
}

func TestAnchorGreater(t *testing.T) {
	if !anchorGreater(int64(10), int64(9)) {
		t.Fatal("10 应大于 9")
	}
	if anchorGreater(int64(9), int64(10)) {
		t.Fatal("9 不应大于 10")
	}
	if anchorGreater(int64(5), int64(5)) {
		t.Fatal("相等不应判为更大")
	}
	if !anchorGreater(float64(1.5), int64(1)) {
		t.Fatal("1.5 应大于 1")
	}
}
