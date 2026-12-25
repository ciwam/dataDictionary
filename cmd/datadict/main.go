// datadict 数据字典生成工具入口。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"datadict/internal/collect"
	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/logging"
	"datadict/internal/render"

	"github.com/spf13/cobra"
)

// Version 编译期注入（-ldflags "-X main.Version=..."）。
var Version = "dev"

func main() {
	rootCmd := &cobra.Command{Use: "datadict", Short: "数据字典生成工具"}
	rootCmd.AddCommand(newRunCmd(), newValidateCmd(), newVersionCmd())
	if err := rootCmd.Execute(); err != nil {
		os.Exit(2)
	}
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "打印版本",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("datadict %s\n", Version)
		},
	}
}

func newValidateCmd() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "校验配置并测试数据源连通性",
		Run: func(cmd *cobra.Command, args []string) {
			logger := logging.New("text", false)
			cfg, err := config.Load(configPath)
			if err != nil {
				logger.Error("config error", "err", err)
				os.Exit(2)
			}
			applyDefaults(cfg)
			logger.Info("config ok", "sources", len(cfg.Sources))
			for _, sc := range cfg.Sources {
				if err := pingOne(context.Background(), sc); err != nil {
					logger.Error("source unreachable", "source", sc.Name, "err", err)
					os.Exit(2)
				}
				logger.Info("source ok", "source", sc.Name)
			}
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "./datadict.yaml", "配置文件路径")
	return cmd
}

func newRunCmd() *cobra.Command {
	var (
		configPath    string
		output        string
		singleFile    bool
		timeout       time.Duration
		rowCountMode  string
		noRowCount    bool
		mongoMaxDepth int
		noTrunc       bool
		emitFull      bool
		dumpModel     bool
		verbose       bool
		dryRun        bool
		logFormat     string
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "连接数据源，采集元数据并生成 Markdown 数据字典",
		Run: func(cmd *cobra.Command, args []string) {
			logger := logging.New(logFormat, verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				logger.Error("config error", "err", err)
				os.Exit(2)
			}
			applyDefaults(cfg)

			// flag 三态判定：仅显式传入时覆盖配置（§7.2）
			flags := cmd.Flags()
			if flags.Changed("output") {
				cfg.Output.Dir = output
			}
			if flags.Changed("row-count-mode") {
				cfg.Mysql.RowCountMode = rowCountMode
			} else if noRowCount {
				cfg.Mysql.RowCountMode = "off"
			}
			if flags.Changed("mongo-max-depth") {
				cfg.Mongo.MaxDepth = mongoMaxDepth
			}
			if flags.Changed("no-trunc") {
				cfg.Output.NoTrunc = noTrunc
			}
			if flags.Changed("emit-full-comments") {
				cfg.Output.EmitFullComments = emitFull
			}

			if dryRun {
				logger.Info("dry-run", "sources", len(cfg.Sources), "output", cfg.Output.Dir, "single_file", cfg.Output.SingleFile)
				for _, s := range cfg.Sources {
					logger.Info("source", "name", s.Name, "type", s.Type, "endpoint", s.Redact())
				}
				return
			}

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}

			// 编译 filter
			var incDB, excDB, incTB, excTB []string
			f, err := filter.Compile(incDB, excDB, incTB, excTB)
			if err != nil {
				logger.Error("filter compile failed", "err", err)
				os.Exit(2)
			}

			runner := &collect.Runner{Cfg: cfg, Logger: logger}
			result, err := runner.Run(ctx, f)
			if err != nil {
				logger.Error("collect failed", "err", err)
				os.Exit(2)
			}

			// 渲染
			r, err := render.New(render.Options{
				Title:            cfg.Output.Title,
				Version:          "datadict " + Version,
				NoTrunc:          cfg.Output.NoTrunc,
				EmitFullComments: cfg.Output.EmitFullComments,
				GeneratedAt:      result.Catalog.GeneratedAt,
			})
			if err != nil {
				logger.Error("render init failed", "err", err)
				os.Exit(2)
			}
			files, err := r.Render(&result.Catalog, cfg.Output.Dir, cfg.Output.SingleFile)
			if err != nil {
				logger.Error("render failed", "err", err)
				os.Exit(2)
			}
			for _, file := range files {
				logger.Info("output written", "file", file)
			}
			if dumpModel {
				writeModelJSON(result.Catalog, cfg.Output.Dir, logger)
			}

			// 退出码（§2.6）：全部源失败→2；部分失败→1；成功→0
			allFailed := true
			for _, s := range result.Sources {
				if !s.Failed {
					allFailed = false
					break
				}
			}
			if allFailed {
				os.Exit(2)
			}
			if result.ErrList.Len() > 0 {
				os.Exit(1)
			}
		},
	}
	fl := cmd.Flags()
	fl.StringVarP(&configPath, "config", "c", "./datadict.yaml", "配置文件路径")
	fl.StringVarP(&output, "output", "o", "", "输出目录（默认取配置 output.dir）")
	fl.BoolVar(&singleFile, "single-file", false, "所有数据源合并输出为单个 Markdown 文件")
	fl.DurationVar(&timeout, "timeout", 10*time.Minute, "采集总时长上限")
	fl.StringVar(&rowCountMode, "row-count-mode", "", "行数模式: estimate | exact | off（覆盖配置）")
	fl.BoolVar(&noRowCount, "no-row-count", false, "跳过 MySQL 行数估算（等价 --row-count-mode=off）")
	fl.IntVar(&mongoMaxDepth, "mongo-max-depth", 0, "Mongo 字段树展开最大深度（覆盖配置）")
	fl.BoolVar(&noTrunc, "no-trunc", false, "关闭注释截断（覆盖配置）")
	fl.BoolVar(&emitFull, "emit-full-comments", false, "文档尾部追加完整注释清单（覆盖配置）")
	fl.BoolVar(&dumpModel, "dump-model", false, "额外输出归一化模型 model.json")
	fl.BoolVar(&dryRun, "dry-run", false, "仅解析校验配置并打印数据源清单，不连库")
	fl.BoolVarP(&verbose, "verbose", "v", false, "输出调试日志")
	fl.StringVar(&logFormat, "log-format", "text", "日志格式: text | json")
	return cmd
}
