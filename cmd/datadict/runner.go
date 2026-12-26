package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"datadict/internal/collect"
	"datadict/internal/config"
	"datadict/internal/model"
	"datadict/internal/platform"
	"datadict/internal/render"
	"datadict/internal/source"
	"datadict/internal/source/mongo"
	"datadict/internal/source/mysql"
)

// buildPlatformConfig 从内置平台预设构造 Config：地址/库名写死在预设里，
// 密码占位符 ${VAR} 走 LoadBytes 的同一套展开与校验。环境变量缺失在进入
// 展开前一次性列出（Pod 忘了 envFrom 挂 Secret 是最高频事故）。
func buildPlatformConfig(name string, logger *slog.Logger) *config.Config {
	preset, err := platform.Get(name)
	if err != nil {
		logger.Error("platform error", "err", err)
		return nil
	}
	var missing []string
	checked := map[string]bool{}
	for _, sc := range preset.Sources {
		for _, ev := range []string{sc.User, sc.Password} {
			varName := envPlaceholderName(ev)
			if varName == "" || checked[varName] {
				continue
			}
			checked[varName] = true
			if os.Getenv(varName) == "" {
				missing = append(missing, varName)
			}
		}
	}
	if len(missing) > 0 {
		logger.Error("platform 环境变量缺失（k8s 部署时需将 Secret 以 envFrom 注入 Pod）",
			"platform", name, "missing", missing, "hint", "kubectl set env --from=secret/abop-secrets 或 envFrom.secretRef")
		return nil
	}
	cfg := &config.Config{Sources: preset.Sources}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		logger.Error("platform config marshal", "err", err)
		return nil
	}
	loaded, err := config.LoadBytes(data)
	if err != nil {
		logger.Error("platform config invalid", "err", err)
		return nil
	}
	return loaded
}

// envPlaceholderName 判断字符串是否为单个 ${VAR} 占位符，返回变量名。
// 非占位符（如写死的明文）返回空串。
func envPlaceholderName(s string) string {
	if len(s) > 3 && s[0] == '$' && s[1] == '{' && s[len(s)-1] == '}' {
		inner := s[2 : len(s)-1]
		if i := strings.IndexByte(inner, ':'); i >= 0 {
			inner = inner[:i] // ${VAR:-default} 取 VAR 部分
		}
		return inner
	}
	return ""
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
