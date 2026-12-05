package syncer

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"strconv"
	"time"
)

// valuesEqual 比较两侧单元格是否表示相同值：先比规范化字符串，
// 再回退到数值比较（处理 NUMBER/DECIMAL 表示差异，如 1.5 vs 1.50）。
func valuesEqual(a, b interface{}) bool {
	if valueKey(a) == valueKey(b) {
		return true
	}
	af, aok := toFloat64(a)
	bf, bok := toFloat64(b)
	return aok && bok && af == bf
}

// valueKey 将单元格值规范为可比的字符串表示。
func valueKey(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case *big.Int:
		return x.String()
	case *big.Rat:
		f, _ := x.Float64()
		return strconv.FormatFloat(f, 'g', -1, 64)
	case string:
		return x
	case bool:
		// 布尔列在跨库同步里常被映射成数值列（SQL Server BIT / PG BOOLEAN → Oracle NUMBER、
		// MySQL TINYINT(1)），目标端读回来是 1/0。若这里用 "true"/"false"，既会让逐列比对
		// 误报，也会让抽样校验和恒不相等（xorSum 不同即判一次不一致）。统一按 1/0 归一。
		if x {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// toFloat64 将数值型单元格解析为 float64（用于跨库数值比较）。
func toFloat64(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return x, true
	case *big.Int:
		f, _ := new(big.Rat).SetFrac(x, big.NewInt(1)).Float64()
		return f, true
	case *big.Rat:
		f, _ := x.Float64()
		return f, true
	case []byte:
		f, err := strconv.ParseFloat(string(x), 64)
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	}
	return 0, false
}

// canonicalValueKey 在 valueKey 基础上把「数值形态」的值规范为统一表示，专供 rowChecksum 使用。
//
// 背景：valuesEqual 在 valueKey 不等时会回退到 toFloat64 做数值比较（1234.5000 vs 1234.5），
// 而 rowChecksum 直接拼接 valueKey 的严格字符串。若校验和也用原始 valueKey，就会出现
// 「逐列比对通过、校验和却不等」的误报——例如 MySQL DECIMAL 读回 []byte("1234.5000")、
// Oracle NUMBER 读回 float64(1234.5)：数值相同，字符串不同，用户侧看到的只是「1 行不匹配」。
//
// 这里按 float64 再格式化，与 valuesEqual 的数值兜底走同一语义，保证凡 valuesEqual 判等的
// 数值在校验和里也相等。非数值（时间、二进制、中文文本）保持 valueKey 原样，
// 避免把二进制字节误当数字或把不同字符串折叠成同一个键。
func canonicalValueKey(v interface{}) string {
	k := valueKey(v)
	if f, err := strconv.ParseFloat(k, 64); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return k
}

// rowChecksum 计算单行（主键 + 各列）的 SHA256 指纹。
func rowChecksum(key, vals []interface{}) [32]byte {
	h := sha256.New()
	for _, k := range key {
		h.Write([]byte(canonicalValueKey(k)))
		h.Write([]byte{0})
	}
	h.Write([]byte{1})
	for _, v := range vals {
		h.Write([]byte(canonicalValueKey(v)))
		h.Write([]byte{0})
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// xorSum 合并两个 SHA256 指纹（逐字节异或），用于聚合整批采样校验和。
func xorSum(a, b [32]byte) [32]byte {
	var r [32]byte
	for i := range a {
		r[i] = a[i] ^ b[i]
	}
	return r
}
