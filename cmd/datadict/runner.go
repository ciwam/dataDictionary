package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"

	"datadict/internal/config"
	"datadict/internal/model"
	"datadict/internal/source"
	"datadict/internal/source/es"
	"datadict/internal/source/mongo"
	"datadict/internal/source/mysql"
	"datadict/internal/source/redis"
)

// applyDefaults 把全局默认值注入各数据源配置。
func applyDefaults(cfg *config.Config) {
	for i := range cfg.Sources {
		sc := &cfg.Sources[i]
		switch sc.Type {
		case "mysql":
			*sc = mysql.SetDefaults(*sc, cfg.Mysql)
		case "mongo":
			*sc = mongo.SetDefaults(*sc, cfg.Mongo)
		case "redis":
			*sc = redis.SetDefaults(*sc, cfg.Redis)
		case "es":
			*sc = es.SetDefaults(*sc, cfg.ES)
		}
	}
}

// pingOne 单源连通性测试（validate 子命令）。
func pingOne(ctx context.Context, sc config.DataSource) error {
	ds, err := source.New(ctx, sc)
	if err != nil {
		return err
	}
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
