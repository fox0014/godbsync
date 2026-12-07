package config

import (
	"strings"
	"testing"
	"time"
)

func boolPtr(b bool) *bool        { return &b }
func ratioPtr(f float64) *float64 { return &f }

// TestValidateMirrorMode mirror 模式只依赖行身份，不应要求 watermark。
func TestValidateMirrorMode(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.Tables[0].Mode = "mirror"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("mirror 模式不应要求 watermark: %v", err)
	}
	// mode 大小写不敏感：写 Mirror 也不该被当成未知模式。
	cfg.Tables[0].Mode = "Mirror"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("mode 应大小写不敏感: %v", err)
	}
	if !cfg.Tables[0].IsMirror() {
		t.Errorf("IsMirror 应对 mode=Mirror 返回 true")
	}
}

func TestValidateRejectsUnknownMode(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.Tables[0].Mode = "diff"
	err := cfg.Validate()
	if err == nil {
		t.Fatal("未知 mode 应被拒绝（diff 不是独立模式，是 mirror 的只读档位）")
	}
	if !strings.Contains(err.Error(), "mirror") {
		t.Errorf("错误信息应列出可用模式，得到: %v", err)
	}
}

// TestValidateMirrorKeys 显式 keys 的每一列都要过标识符白名单。
func TestValidateMirrorKeys(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.Tables[0].Mode = "mirror"
	cfg.Tables[0].Keys = []string{"ORDER_NO", "BIZ_DATE"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("合法的 keys 应通过校验: %v", err)
	}
	cfg.Tables[0].Keys = []string{"ORDER NO"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("keys 含空格应被拒绝")
	}
}

// TestValidateMirrorWildcardKeys 通配符展开后各表列名不同，不能共用一份 keys。
func TestValidateMirrorWildcardKeys(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.Tables = []TableConfig{{Name: "*", Mode: "mirror"}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("整库对账（通配符 + mirror）应允许: %v", err)
	}
	cfg.Tables[0].Keys = []string{"ID"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("通配符条目指定 keys 应被拒绝")
	}
}

// TestValidateMirrorParams 参数越界或拼错要在启动阶段就失败。
func TestValidateMirrorParams(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*MirrorConfig)
	}{
		{"interval 无法解析", func(m *MirrorConfig) { m.Interval = "abc" }},
		{"interval 非正", func(m *MirrorConfig) { m.Interval = "-1h" }},
		{"guard 超过 1", func(m *MirrorConfig) { m.DeleteRatioGuard = ratioPtr(1.5) }},
		{"guard 为负", func(m *MirrorConfig) { m.DeleteRatioGuard = ratioPtr(-0.1) }},
		{"lob_compare 非法", func(m *MirrorConfig) { m.LOBCompare = "md5" }},
		{"chunk_rows 为负", func(m *MirrorConfig) { m.ChunkRows = -1 }},
		{"compare_columns 非法列名", func(m *MirrorConfig) { m.CompareColumns = []string{"a b"} }},
	}
	for _, c := range cases {
		cfg := baselineValidConfig()
		cfg.Tables[0].Mode = "mirror"
		c.mut(&cfg.Tables[0].Mirror)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: 应校验失败", c.name)
		}
	}
}

// TestValidateMirrorDefaults 顶层 mirror_defaults 同样要校验。
func TestValidateMirrorDefaults(t *testing.T) {
	cfg := baselineValidConfig()
	cfg.MirrorDefaults.LOBCompare = "bogus"
	if err := cfg.Validate(); err == nil {
		t.Fatal("顶层 mirror_defaults 的非法参数应被拒绝")
	}
}

// TestResolveMirrorDefaults 未配置时应落到约定的默认值。
func TestResolveMirrorDefaults(t *testing.T) {
	cfg := &Config{}
	opts := cfg.ResolveMirror(TableConfig{})
	if opts.Interval != DefaultMirrorInterval {
		t.Errorf("默认 interval = %v, want %v", opts.Interval, DefaultMirrorInterval)
	}
	if !opts.AutoApply {
		t.Errorf("默认 auto_apply 应为 true")
	}
	if opts.AllowDelete {
		t.Errorf("默认 allow_delete 必须为 false（唯一的删数据闸门）")
	}
	if opts.DeleteRatioGuard != DefaultDeleteRatioGuard {
		t.Errorf("默认 guard = %v, want %v", opts.DeleteRatioGuard, DefaultDeleteRatioGuard)
	}
	if opts.ChunkRows != DefaultMirrorChunkRows {
		t.Errorf("默认 chunk_rows = %d, want %d", opts.ChunkRows, DefaultMirrorChunkRows)
	}
	if opts.LOBCompare != "length" {
		t.Errorf("默认 lob_compare 应为 length，得到 %q", opts.LOBCompare)
	}
	if !opts.TreatEmptyAsNull {
		t.Errorf("默认 treat_empty_as_null 应为 true")
	}
	if opts.BackupDeleted {
		t.Errorf("默认 backup_deleted 应为 false")
	}
}

// TestResolveMirrorOverride 表级必须能用 false 覆盖顶层 true。
// 这是本功能里唯一必须用指针字段的原因：值类型无法区分「未配置」与「显式关闭」。
func TestResolveMirrorOverride(t *testing.T) {
	cfg := &Config{MirrorDefaults: MirrorConfig{
		AllowDelete: boolPtr(true),
		AutoApply:   boolPtr(false),
		Interval:    "2h",
		ChunkRows:   50000,
		LOBCompare:  "skip",
	}}
	opts := cfg.ResolveMirror(TableConfig{Mirror: MirrorConfig{
		AllowDelete: boolPtr(false),
		AutoApply:   boolPtr(true),
	}})
	if opts.AllowDelete {
		t.Errorf("表级 allow_delete=false 必须能覆盖顶层 true")
	}
	if !opts.AutoApply {
		t.Errorf("表级 auto_apply=true 必须能覆盖顶层 false")
	}
	if opts.Interval != 2*time.Hour {
		t.Errorf("表级未配置的 interval 应继承顶层，得到 %v", opts.Interval)
	}
	if opts.ChunkRows != 50000 {
		t.Errorf("表级未配置的 chunk_rows 应继承顶层，得到 %d", opts.ChunkRows)
	}
	if opts.LOBCompare != "skip" {
		t.Errorf("表级未配置的 lob_compare 应继承顶层，得到 %q", opts.LOBCompare)
	}
}
