package syncer

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"godbsync/internal/types"
)

// TestCanonicalKey_NullVsEmpty 验证 NULL 与空串的区分。
// Oracle 里 ” 就是 NULL，跨库对账时若不区分，会让「源空串 vs 目标 NULL」永远不等。
func TestCanonicalKey_NullVsEmpty(t *testing.T) {
	col := types.Column{Name: "C", DBType: "VARCHAR2"}
	merged := newCanonicalEncoder(true, "length")
	if merged.key(testReader, nil, col) != merged.key(testReader, "", col) {
		t.Errorf("treat_empty_as_null=true 时 NULL 与空串应编码相同")
	}
	strict := newCanonicalEncoder(false, "length")
	if strict.key(testReader, nil, col) == strict.key(testReader, "", col) {
		t.Errorf("treat_empty_as_null=false 时 NULL 与空串必须编码不同")
	}
}

// TestCanonicalKey_NumericFormats 验证数值的不同字面表示归一到同一个键。
func TestCanonicalKey_NumericFormats(t *testing.T) {
	enc := newCanonicalEncoder(true, "length")
	col := types.Column{Name: "N", DBType: "NUMBER"}

	cases := []struct {
		name string
		a    interface{}
		b    interface{}
	}{
		{"尾零", []byte("1234.5000"), float64(1234.5)},
		{"前导零", "00123", int64(123)},
		{"指数", "1e3", int64(1000)},
		{"十进制 vs float", "0.10", float64(0.1)},
		{"大整数保精度", new(big.Int).SetUint64(18446744073709551615), "18446744073709551615"},
		{"负零", "-0", int64(0)},
	}
	for _, c := range cases {
		if a, b := enc.key(testReader, c.a, col), enc.key(testReader, c.b, col); a != b {
			t.Errorf("%s: 应编码相同，得到 %q vs %q", c.name, a, b)
		}
	}
}

// TestCanonicalKey_TextKeepsLeadingZeros 验证文本列不按数值归一。
// 文本 "00123" 与 "123" 是两个不同的值，若按数值折叠就是错报漏报。
func TestCanonicalKey_TextKeepsLeadingZeros(t *testing.T) {
	enc := newCanonicalEncoder(true, "length")
	col := types.Column{Name: "C", DBType: "VARCHAR2"}
	if enc.key(testReader, "00123", col) == enc.key(testReader, "123", col) {
		t.Errorf("文本列不应把 00123 与 123 视为相同")
	}
}

// TestCanonicalCompare_TimePrecision 验证时间精度差异被单独归类。
// 源 DATETIME(6) 落到目标 DATETIME(0) 会丢微秒，这类差异逐行修复永远收敛不了。
func TestCanonicalCompare_TimePrecision(t *testing.T) {
	enc := newCanonicalEncoder(true, "length")
	col := types.Column{Name: "T", DBType: "DATE"}
	withMicro := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	truncated := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	if got := enc.compare(testReader, withMicro, truncated, col); got != cellPrecision {
		t.Errorf("秒内截断应判为精度差异，得到 %d", got)
	}
	if got := enc.compare(testReader, withMicro, withMicro, col); got != cellEqual {
		t.Errorf("同值应判为相等，得到 %d", got)
	}
	// 跨秒是真实差异，不能被当成精度问题放过。
	other := time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)
	if got := enc.compare(testReader, withMicro, other, col); got != cellDiffer {
		t.Errorf("跨秒应判为内容不同，得到 %d", got)
	}
}

// TestCanonicalKey_BinaryAsHex 验证二进制按 hex 比较，文本形态的相同字节不被误判。
func TestCanonicalKey_BinaryAsHex(t *testing.T) {
	enc := newCanonicalEncoder(true, "length")
	col := types.Column{Name: "B", DBType: "RAW"}
	a := enc.key(testReader, []byte{0x01, 0x02}, col)
	b := enc.key(testReader, "\x01\x02", col)
	if a != b {
		t.Errorf("二进制列的 []byte 与 string 应编码相同，得到 %q vs %q", a, b)
	}
	c := enc.key(testReader, []byte{0x03}, col)
	if a == c {
		t.Errorf("不同字节不应编码相同")
	}
}

// TestCanonicalKey_LargeValuePolicy 验证大字段策略：length 只比长度、skip 恒等、full 比内容。
func TestCanonicalKey_LargeValuePolicy(t *testing.T) {
	col := types.Column{Name: "C", DBType: "CLOB"}
	long1 := strings.Repeat("a", 5000)
	long2 := strings.Repeat("b", 5000)
	short := "abc"

	byLen := newCanonicalEncoder(true, "length")
	if byLen.key(testReader, long1, col) != byLen.key(testReader, long2, col) {
		t.Errorf("length 模式同长度不同内容应按长度视为相同")
	}
	if byLen.key(testReader, long1, col) == byLen.key(testReader, short, col) {
		t.Errorf("length 模式不同长度应可区分")
	}

	byFull := newCanonicalEncoder(true, "full")
	if byFull.key(testReader, long1, col) == byFull.key(testReader, long2, col) {
		t.Errorf("full 模式不同内容必须可区分")
	}

	bySkip := newCanonicalEncoder(true, "skip")
	if bySkip.key(testReader, long1, col) != bySkip.key(testReader, long2, col) {
		t.Errorf("skip 模式大字段应恒等")
	}
}

// TestRowFingerprint_OrderMatters 验证指纹对列顺序敏感、对不同长度内容不串位。
func TestRowFingerprint_OrderMatters(t *testing.T) {
	a := rowFingerprint([]string{"1", "2"})
	b := rowFingerprint([]string{"2", "1"})
	if a == b {
		t.Errorf("列顺序不同应产生不同指纹")
	}
	c := rowFingerprint([]string{"12"})
	d := rowFingerprint([]string{"1", "2"})
	if c == d {
		t.Errorf("长度前缀分隔后，12 与 1,2 不应产生相同指纹")
	}
}
