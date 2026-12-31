package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"datadict/internal/collect"
	"datadict/internal/config"
	"datadict/internal/model"
	"datadict/internal/platform"
	"datadict/internal/render"
	"datadict/internal/source"
	"datadict/internal/source/mongo"
	"datadict/internal/source/mysql"
)

// buildPlatformConfig 从内置平台预设构造 Config。凭据解析顺序：
// 环境变量（Pod envFrom 注入）→ kubectl 从集群 Secret 兜底读取（宿主机
// 场景；临时 Secret 缺失时自动创建）。返回 cleanup 供调用方在进程结束
// 前删除临时创建的 Secret（凭据不在集群 etcd 持久留存）。
func buildPlatformConfig(name string, logger *slog.Logger) (*config.Config, func()) {
	preset, err := platform.Get(name)
	if err != nil {
		logger.Error("platform error", "err", err)
		return nil, nil
	}
	if err := preset.ResolveServiceDNS(); err != nil {
		logger.Error("platform 地址发现失败", "platform", name, "err", err)
		return nil, nil
	}
	cleanup, err := preset.ResolveEnv()
	if err != nil {
		logger.Error("platform 凭据解析失败", "platform", name, "err", err)
		return nil, nil
	}
	// ${VAR} 占位符 → 环境变量值（ResolveEnv 已保证全部可解析）
	for i := range preset.Sources {
		sc := &preset.Sources[i]
		sc.User = os.ExpandEnv(sc.User)
		sc.Password = os.ExpandEnv(sc.Password)
		// 地址同样经 ${VAR} 展开（IM_*_HOST 由 ResolveServiceDNS 写入）
		sc.Host = os.ExpandEnv(sc.Host)
		for j := range sc.Addresses {
			sc.Addresses[j] = os.ExpandEnv(sc.Addresses[j])
		}
	}
	cfg := &config.Config{Sources: preset.Sources}
	// 与 config.LoadBytes 同款默认值填充与校验（不含 ${VAR} 展开与
	// deprecated 键检测——两者对预设场景均不适用）
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		logger.Error("platform config invalid", "err", err)
		cleanup()
		return nil, nil
	}
	// 全局 mysql/mongo 默认值注入各源（与配置文件路径的 applyDefaults 同口径）
	for i := range cfg.Sources {
		sc := &cfg.Sources[i]
		switch sc.Type {
		case "mysql":
			*sc = mysql.SetDefaults(*sc, cfg.Mysql)
		case "mongo":
			*sc = mongo.SetDefaults(*sc, cfg.Mongo)
		}
	}
	return cfg, cleanup
}

// applyDefaults 把全局默认值注入各数据源配置。
// 注：mysql/mongo 走 cmd 层预填（SetDefaults）；redis/es 的默认值在
// source 工厂内部装配（NewRedisConfig / es newCollector），此处无需处理。
func applyDefaults(cfg *config.Config) {
	for i := range cfg.Sources {
		sc := &cfg.Sources[i]
		switch sc.Type {
		case "mysql":
			*sc = mysql.SetDefaults(*sc, cfg.Mysql)
		case "mongo":
			*sc = mongo.SetDefaults(*sc, cfg.Mongo)
		}
	}
}

// pingOne 单源连通性测试（validate 子命令）。
func pingOne(ctx context.Context, sc config.DataSource, defs *config.Config) error {
	ds, err := source.New(ctx, sc, defs)
	if err != nil {
		return err
	}
	defer ds.Close()
	return ds.Ping(ctx)
}

// checkPlatform 平台模式连通预检：逐源 Ping 并打印「通过/失败+原因」。
// 返回 false 表示有任一源不可连（调用方退出码 2，不进入采集）。
func checkPlatform(cfg *config.Config, platformName string, logger *slog.Logger) bool {
	logger.Info("平台连通预检", "platform", platformName, "sources", len(cfg.Sources))
	allOK := true
	for _, sc := range cfg.Sources {
		start := time.Now()
		err := pingOne(context.Background(), sc, cfg)
		elapsed := time.Since(start).Round(100 * time.Millisecond)
		if err != nil {
			allOK = false
			logger.Error("连通失败",
				"source", sc.Name, "type", sc.Type, "endpoint", sc.Redact(),
				"elapsed", elapsed, "err", redactErr(err),
				"hint", "检查账号密码是否正确、网络是否可达（需在集群内 Pod 执行）")
		} else {
			logger.Info("连通成功", "source", sc.Name, "type", sc.Type,
				"endpoint", sc.Redact(), "elapsed", elapsed)
		}
	}
	if !allOK {
		logger.Error("预检未全部通过，终止采集；仅查看连通结果请加 --platform-check")
	} else {
		logger.Info("预检全部通过")
	}
	return allOK
}

// writeModelJSON 输出 model.json（--dump-model）。
func writeModelJSON(catalog model.Catalog, outDir string, logger *slog.Logger) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		logger.Warn("mkdir for model.json failed", "err", err)
		return
	}
	path := filepath.Join(outDir, "model.json")
	data, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		logger.Warn("marshal model.json failed", "err", err)
		return
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		logger.Warn("write model.json failed", "err", err)
		return
	}
	logger.Info("model.json written", "file", path)
}

// buildReport 从采集结果构造「附录：采集报告」输入（§2.6）。
// 每源一行汇总 + 逐条降级明细；连接串取脱敏后的 Redact()。
func buildReport(result *collect.Result) []render.ReportSource {
	if result == nil {
		return nil
	}
	errsBySource := result.ErrList.BySource()
	out := make([]render.ReportSource, 0, len(result.Sources))
	for _, s := range result.Sources {
		rs := render.ReportSource{
			Name:     s.Config.Name,
			Type:     s.Config.Type,
			Endpoint: s.Config.Redact(),
			Failed:   s.Failed,
		}
		// 成功对象数：库级（databases）
		if !s.Failed {
			rs.OK = len(s.Databases)
		}
		var detail []string
		for _, e := range errsBySource[s.Config.Name] {
			if e.Scope == "" && s.Failed {
				// 整源失败已在汇总行体现，明细保留原因
				detail = append(detail, fmt.Sprintf("[错误] %s", redactErr(e.Err)))
				continue
			}
			detail = append(detail, fmt.Sprintf("[降级] %s：%s", e.Scope, redactErr(e.Err)))
			rs.Skipped++
		}
		// 源级部分失败：该源采集完成但 ErrList 中有该源的降级记录
		if !s.Failed && len(errsBySource[s.Config.Name]) > 0 {
			rs.Partial = true
		}
		rs.Detail = detail
		out = append(out, rs)
	}
	return out
}

// redactErr 错误信息脱敏（错误文本可能含连接串）。
func redactErr(err error) string {
	return config.RedactURL(err.Error())
}
