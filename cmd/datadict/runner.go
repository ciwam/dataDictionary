package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"datadict/internal/collect"
	"datadict/internal/config"
	"datadict/internal/model"
	"datadict/internal/render"
	"datadict/internal/source"
	"datadict/internal/source/mongo"
	"datadict/internal/source/mysql"
)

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
