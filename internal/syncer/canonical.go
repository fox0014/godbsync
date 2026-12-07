package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"godbsync/internal/dialect"
	"godbsync/internal/types"
)

// 单元格比对的三种结果。mirror 只关心「是否要改」，
// 故把「仅精度不同」单独拆出来——这类差异逐行修复也修不好，只能改表结构。
const (
	cellEqual     = 0 // 两侧表示相同的值
	cellPrecision = 1 // 仅精度不同（时间被目标端列精度截断），不计入待修复
	cellDiffer    = 2 // 值确实不同
)

// lobLengthThreshold 是「按大字段处理」的字节阈值。
//
// 不按列类型名判定：PostgreSQL 与 SQL Server 的 TEXT 常是普通业务列，
// 全按大字段只比长度会大量漏报；反过来 Oracle 的 VARCHAR2 也可能存得很长。
// 用实际值长度判定，跨方言一致，也贴合「大字段才需要放宽」的本意。
const lobLengthThreshold = 4096

// canonicalEncoder 负责把单元格规范成可比表示。
//
// 与校验用的 valueKey 不同，这里必须区分 NULL 与空串、必须按列类型而非按值猜测类型，
// 否则 `0` 与 `"0"`、`""` 与 `NULL` 会被折叠成同一个键，对账结果就是错的。
type canonicalEncoder struct {
	treatEmptyAsNull bool
	lobCompare       string // length / full / skip
}

func newCanonicalEncoder(treatEmptyAsNull bool, lobCompare string) *canonicalEncoder {
	switch strings.ToLower(lobCompare) {
	case "full":
		return &canonicalEncoder{treatEmptyAsNull: treatEmptyAsNull, lobCompare: "full"}
	case "skip":
		return &canonicalEncoder{treatEmptyAsNull: treatEmptyAsNull, lobCompare: "skip"}
	default:
		return &canonicalEncoder{treatEmptyAsNull: treatEmptyAsNull, lobCompare: "length"}
	}
}

// key 把单元格编码成「类型前缀 + 规范内容」的字符串。
//
// 前缀存在的意义是让指纹与逐列比较都不受"字面相同但类型不同"影响：
// 数值 1 与文本 "1" 的键不同，NULL 与空串的键也不同（除非配置要求视同）。
func (e *canonicalEncoder) key(reader dialect.Reader, v interface{}, col types.Column) string {
	if v == nil {
		return "\x00NULL"
	}
	if e.treatEmptyAsNull {
		if s, ok := valueToString(v); ok && s == "" {
			return "\x00NULL"
		}
	}

	isText := !isBinaryColumn(col.DBType)
	// 大字段按配置放宽：length 只比长度、skip 完全不比、full 仍按内容比。
	switch e.lobCompare {
	case "skip":
		if isLargeValue(v) {
			return "\x05SKIP"
		}
	case "length":
		if isLargeValue(v) {
			n := int64(len(valueBytes(v)))
			if isText {
				if s, ok := valueToString(v); ok {
					n = int64(utf8.RuneCountInString(s))
				}
			}
			return "\x06LEN:" + strconv.FormatInt(n, 10)
		}
	}

	if isBinaryColumn(col.DBType) {
		return "\x04HEX:" + hex.EncodeToString(valueBytes(v))
	}
	// 按列类型决定编码方式：数值列里的 "00123" 与 "123" 必须视为相同，
	// 而文本列里的 "00123" 与 "123" 是不同字符串。
	if reader != nil && reader.IsNumericType(col.DBType) {
		if s, ok := canonicalNumber(v); ok {
			return "\x02NUM:" + s
		}
	}
	if reader != nil && reader.IsTimeType(col.DBType) {
		if tm, ok := valueToTime(v); ok {
			return "\x03TIME:" + tm.UTC().Format(time.RFC3339Nano)
		}
		return "\x01TXT:" + valueToStringOrEmpty(v)
	}
	return "\x01TXT:" + valueToStringOrEmpty(v)
}

// compare 比对两侧单元格，区分「值不同」与「仅精度不同」。
func (e *canonicalEncoder) compare(reader dialect.Reader, a, b interface{}, col types.Column) int {
	if e.key(reader, a, col) == e.key(reader, b, col) {
		return cellEqual
	}
	// 时间精度：源列 DATETIME(6) 落到目标 DATETIME(0) 会丢掉微秒，
	// 这种差异逐行修复永远收敛不了，单列出来提示改表结构。
	ta, aok := valueToTime(a)
	tb, bok := valueToTime(b)
	if aok && bok && ta.Truncate(time.Second).Equal(tb.Truncate(time.Second)) {
		return cellPrecision
	}
	return cellDiffer
}

// rowFingerprint 计算一行（按给定顺序的编码）的 SHA256 指纹。
// 用长度前缀分隔，避免不同列的分隔歧义（文本里含有分隔符时不会串位）。
func rowFingerprint(cells []string) [32]byte {
	h := sha256.New()
	for _, c := range cells {
		h.Write([]byte(strconv.Itoa(len(c))))
		h.Write([]byte{':'})
		h.Write([]byte(c))
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// canonicalNumber 把各种数值表示归一为最简有理数串。
//
// 用 big.Rat 而不是 float64：DECIMAL(38,x) 与 big.Int 主键超出 float64 精度，
// 转 float64 会把不同的值折叠成同一个键。
// float64 先格式化成最短十进制再解析，使 0.1 与 DECIMAL 的 "0.10" 得到同一个结果
// （直接把 float64 转 big.Rat 会得到精确二进制分数，与十进制永远不等）。
func canonicalNumber(v interface{}) (string, bool) {
	var s string
	switch x := v.(type) {
	case int:
		s = strconv.FormatInt(int64(x), 10)
	case int8:
		s = strconv.FormatInt(int64(x), 10)
	case int16:
		s = strconv.FormatInt(int64(x), 10)
	case int32:
		s = strconv.FormatInt(int64(x), 10)
	case int64:
		s = strconv.FormatInt(x, 10)
	case uint:
		s = strconv.FormatUint(uint64(x), 10)
	case uint8:
		s = strconv.FormatUint(uint64(x), 10)
	case uint16:
		s = strconv.FormatUint(uint64(x), 10)
	case uint32:
		s = strconv.FormatUint(uint64(x), 10)
	case uint64:
		s = strconv.FormatUint(x, 10)
	case float32:
		s = strconv.FormatFloat(float64(x), 'g', -1, 32)
	case float64:
		s = strconv.FormatFloat(x, 'g', -1, 64)
	case *big.Int:
		if x == nil {
			return "", false
		}
		s = x.String()
	case *big.Rat:
		if x == nil {
			return "", false
		}
		return x.RatString(), true
	case []byte:
		s = string(x)
	case string:
		s = x
	case bool:
		// 布尔在跨库同步里常被映射成数值列（SQL Server BIT / PG BOOLEAN → TINYINT），
		// 目标端读回 1/0，故按数值归一。
		if x {
			return "1", true
		}
		return "0", true
	default:
		return "", false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return "", false
	}
	return r.RatString(), true
}

// valueToTime 尝试把单元格值解析为时间。
// MySQL 驱动在 parseTime=true 时返回 time.Time；个别方言或老配置返回字符串，
// 故按常见布局兜底解析。
func valueToTime(v interface{}) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, true
	case []byte:
		return parseTimeLoose(string(x))
	case string:
		return parseTimeLoose(x)
	}
	return time.Time{}, false
}

func parseTimeLoose(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, l := range layouts {
		if tm, err := time.Parse(l, s); err == nil {
			return tm, true
		}
	}
	return time.Time{}, false
}

func valueToString(v interface{}) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	}
	return "", false
}

func valueToStringOrEmpty(v interface{}) string {
	if s, ok := valueToString(v); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

func valueBytes(v interface{}) []byte {
	switch x := v.(type) {
	case []byte:
		return x
	case string:
		return []byte(x)
	}
	return []byte(valueToStringOrEmpty(v))
}

// isLargeValue 判断值是否达到大字段阈值（按字节）。
func isLargeValue(v interface{}) bool {
	switch x := v.(type) {
	case []byte:
		return len(x) >= lobLengthThreshold
	case string:
		return len(x) >= lobLengthThreshold
	}
	return false
}

// isBinaryColumn 判断列是否为二进制类型（决定按 hex 还是按文本比较）。
func isBinaryColumn(dbType string) bool {
	t := strings.ToUpper(strings.TrimSpace(dbType))
	if i := strings.IndexByte(t, '('); i > 0 {
		t = t[:i]
	}
	switch t {
	case "BLOB", "MEDIUMBLOB", "LONGBLOB", "TINYBLOB",
		"RAW", "LONG RAW", "BINARY", "VARBINARY", "IMAGE", "BYTEA":
		return true
	}
	return false
}
