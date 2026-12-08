package syncer

import (
	"testing"
	"time"
)

// nil limiter 必须是无条件放行的：未配置限速时调用方不该走任何分支。
func TestRowLimiterDisabled(t *testing.T) {
	var l *rowLimiter
	start := time.Now()
	if !l.wait(nil, 1000) {
		t.Fatal("nil limiter 应直接放行")
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("nil limiter 不应阻塞，实际耗时 %v", d)
	}
}

// 首批用桶内令牌应立即放行，透支部分按 rate 线性等待。
func TestRowLimiterThrottles(t *testing.T) {
	l := newRowLimiter(2000, 2000)
	stop := make(chan struct{})
	start := time.Now()

	if !l.wait(stop, 2000) {
		t.Fatal("首批在桶容量内，不应被阻塞")
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("首批等待过长: %v", d)
	}

	// 桶已空，再要 1000 行应等约 500ms（2000 行/秒）。
	if !l.wait(stop, 1000) {
		t.Fatal("第二批被意外中断")
	}
	elapsed := time.Since(start)
	if elapsed < 400*time.Millisecond || elapsed > 900*time.Millisecond {
		t.Fatalf("限速不准：1000 行耗时 %v，期望约 500ms", elapsed)
	}
}

// 关闭 stop 必须让等待中的申请立刻返回，否则 Ctrl+C 要等一整批。
func TestRowLimiterStop(t *testing.T) {
	l := newRowLimiter(100, 100)
	stop := make(chan struct{})
	l.wait(stop, 100) // 耗尽令牌

	time.AfterFunc(20*time.Millisecond, func() { close(stop) })
	start := time.Now()
	if l.wait(stop, 100) {
		t.Fatal("stop 关闭后应返回 false")
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Fatalf("未及时响应 stop，耗时 %v", d)
	}
}

// 批次大于桶容量时要分批申请，不能因为 n > burst 就直接放行（否则限速形同虚设）。
func TestRowLimiterBatchExceedsBurst(t *testing.T) {
	// rate=100/s 且 batchRows=50：桶被抬到 100，申请 250 行需分 3 次、等约 1.5s。
	l := newRowLimiter(100, 50)
	stop := make(chan struct{})
	start := time.Now()
	if !l.wait(stop, 250) {
		t.Fatal("申请被意外中断")
	}
	elapsed := time.Since(start)
	// 桶初始 100，250 行需补 150 行 ≈ 1.5s；给足调度余量。
	if elapsed < 1200*time.Millisecond || elapsed > 2200*time.Millisecond {
		t.Fatalf("分批申请限速不准：250 行耗时 %v，期望约 1.5s", elapsed)
	}
}
