package config

import "testing"

func TestResolveShards(t *testing.T) {
	cfg := baselineValidConfig()
	// 未配置：1 段（与旧行为完全一致）。
	if got := cfg.ResolveShards(cfg.Tables[0]); got != 1 {
		t.Fatalf("默认分片数应为 1，实际 %d", got)
	}
	cfg.Shards = 4
	if got := cfg.ResolveShards(cfg.Tables[0]); got != 4 {
		t.Fatalf("顶层 shards 应为 4，实际 %d", got)
	}
	// 表级覆盖顶层。
	cfg.Tables[0].Shards = 2
	if got := cfg.ResolveShards(cfg.Tables[0]); got != 2 {
		t.Fatalf("表级 shards 应覆盖为 2，实际 %d", got)
	}
	// 超过上限时钳制到 16（段数过多会打爆连接池）。
	cfg.Tables[0].Shards = 100
	if got := cfg.ResolveShards(cfg.Tables[0]); got != 16 {
		t.Fatalf("分片数应钳制到 16，实际 %d", got)
	}
}

func TestResolveLimit(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.Limit.MaxRowsPerSec = 1000
	if got := cfg.ResolveLimit(cfg.Tables[0]); got != 1000 {
		t.Fatalf("应沿用顶层限速 1000，实际 %d", got)
	}
	// 表级显式 0 表示该表不限速，必须能覆盖顶层的 1000。
	cfg.Tables[0].Limit = &LimitConfig{MaxRowsPerSec: 0}
	if got := cfg.ResolveLimit(cfg.Tables[0]); got != 0 {
		t.Fatalf("表级 0 应覆盖为不限速，实际 %d", got)
	}
	cfg.Tables[0].Limit = &LimitConfig{MaxRowsPerSec: 500}
	if got := cfg.ResolveLimit(cfg.Tables[0]); got != 500 {
		t.Fatalf("表级限速应为 500，实际 %d", got)
	}
}

func TestValidateRejectsNegativeShardsAndLimit(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.Shards = -1
	if err := cfg.Validate(); err == nil {
		t.Fatal("顶层 shards 为负应报错")
	}

	cfg = baselineValidConfig()
	cfg.Tables[0].Shards = -2
	if err := cfg.Validate(); err == nil {
		t.Fatal("表级 shards 为负应报错")
	}

	cfg = baselineValidConfig()
	cfg.Limit.MaxRowsPerSec = -1
	if err := cfg.Validate(); err == nil {
		t.Fatal("顶层限速为负应报错")
	}

	cfg = baselineValidConfig()
	cfg.Tables[0].Limit = &LimitConfig{MaxRowsPerSec: -5}
	if err := cfg.Validate(); err == nil {
		t.Fatal("表级限速为负应报错")
	}
}
