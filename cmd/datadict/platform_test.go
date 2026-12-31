package main

import (
	"log/slog"
	"testing"
)

// 回归测试：--platform 路径曾把预设 Sources marshal 成 YAML 再 LoadBytes
// 解析，零值字段 estimate_row_count: false 被 deprecated 键检测判为
// 「显式关闭」，row_count_mode 被强制置 off，所有行数丢失（线上
// agent2_prd 260 张表速览行数全是 —）。修复后不经 YAML 往返。
func TestPlatformRowCountModeNotOff(t *testing.T) {
	// 注入测试凭据（避免走 kubectl 兜底路径）
	envs := map[string]string{
		"MYSQL_USER": "u", "MYSQL_PASSWORD": "p",
		"MONGODB_USERNAME": "u", "MONGODB_PASSWORD": "p",
		"REDIS_PASSWORD": "p", "ELASTIC_PASSWORD": "p",
	}
	for k, v := range envs {
		t.Setenv(k, v)
	}
	cfg, cleanup := buildPlatformConfig("seaf", slog.New(slog.DiscardHandler))
	defer cleanup()
	if cfg == nil {
		t.Fatal("buildPlatformConfig failed")
	}
	if len(cfg.Sources) == 0 {
		t.Fatal("no sources")
	}
	for _, sc := range cfg.Sources {
		if sc.Type != "mysql" {
			continue
		}
		if sc.RowCountMode == "off" {
			t.Errorf("mysql source row_count_mode should not be off, got %q", sc.RowCountMode)
		}
		if sc.RowCountMode == "" {
			t.Error("mysql source row_count_mode should be filled by defaults")
		}
	}
}
