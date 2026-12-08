package syncer

import (
	"math"
	"sync"
	"time"
)

// mirrorScanBatch 是 mirror 读取侧触发限速检查的行间隔：每读这么多行申请一次令牌。
// 取值兼顾精度与开销——太小则每行都要加锁，太大则低速配置下响应停止信号会变慢。
const mirrorScanBatch = 1000

// rowLimiter 是「按行」限速的令牌桶，给源端读取装一个总闸。
//
// 为什么不用 golang.org/x/time/rate：引入它会顺带把 go.mod 的 go 指令抬到 1.26，
// 与 CI 的 Go 版本不一致；而读取侧只需要「按行补充令牌」这一种语义，自实现即可。
//
// 并发安全：分片并行读时多个 reader 共享同一个 limiter，故内部加锁。
// 令牌是「预扣」的——先减后等，多个 reader 同时申请时按加锁顺序排队，
// 总吞吐不会因为并发而超过 rate。
type rowLimiter struct {
	mu     sync.Mutex
	rate   float64 // 每秒补充的行数
	burst  float64 // 桶容量（最多可积攒的行数）
	tokens float64
	last   time.Time
}

// newRowLimiter 构造限速器；rowsPerSec<=0 返回 nil（不限速，调用方无需判空）。
// burst 至少取一个批次的行数：桶容量小于批次时，一批永远等不到足够令牌。
func newRowLimiter(rowsPerSec, batchRows int) *rowLimiter {
	if rowsPerSec <= 0 {
		return nil
	}
	burst := rowsPerSec
	if batchRows > burst {
		burst = batchRows
	}
	return &rowLimiter{
		rate:   float64(rowsPerSec),
		burst:  float64(burst),
		tokens: float64(burst), // 起跑给满一桶，避免第一秒被无谓拖慢
		last:   time.Now(),
	}
}

// wait 阻塞到攒够 n 个令牌为止；stop 关闭时立即返回 false。
// n 超过桶容量时按桶容量分批申请，保证不会死等。
func (l *rowLimiter) wait(stop <-chan struct{}, n int) bool {
	if l == nil || n <= 0 {
		return true
	}
	for remaining := n; remaining > 0; {
		step := remaining
		if float64(step) > l.burst {
			step = int(l.burst)
		}
		if !l.take(stop, step) {
			return false
		}
		remaining -= step
	}
	return true
}

// take 申请 step 个令牌（step <= burst），不足时等待。
func (l *rowLimiter) take(stop <-chan struct{}, step int) bool {
	l.mu.Lock()
	now := time.Now()
	// 按流逝时间线性补充，桶顶封顶。
	l.tokens = math.Min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	l.last = now
	l.tokens -= float64(step)
	var wait time.Duration
	if l.tokens < 0 {
		wait = time.Duration(-l.tokens / l.rate * float64(time.Second))
	}
	l.mu.Unlock()

	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-stop:
		return false
	}
}
