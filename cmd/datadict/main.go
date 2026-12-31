// datadict 数据字典生成工具入口。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"
	"unicode"

	"datadict/internal/collect"
	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/logging"
	"datadict/internal/platform"
	"datadict/internal/render"

	// 数据源工厂通过 init() 注册进 source registry；未被导入的包不会执行
	// init()，漏导入会导致运行期 "unknown source type"（redis/es 数据源整源失败）
	_ "datadict/internal/source/es"
	_ "datadict/internal/source/redis"

	"github.com/spf13/cobra"
)

// Version 编译期注入（-ldflags "-X main.Version=..."）。
var Version = "dev"

// BuildTime 编译期注入（-ldflags "-X main.BuildTime=..."），格式 2026-12-26 13:40:38。
var BuildTime = "unknown"

// zhFlagRe 匹配 pflag 帮助行尾的 "(default xxx)" 标注（逐行，?m 模式）。
var zhFlagRe = regexp.MustCompile(`(?m)\(default (.+?)\)( string| strings| duration| int)?$`)

// zhFlagUsages 把 pflag FlagUsages 输出中的英文标注替换为中文：
// "(default ./x)" → "（默认 ./x）"；类型名 strings/duration/int 的展示保留，
// 仅当默认值与类型标注同时出现时去掉冗余英文括号。
func zhFlagUsages(s string) string {
	return zhFlagRe.ReplaceAllString(s, "（默认 $1$2）")
}

func main() {
	rootCmd := &cobra.Command{
		Use:   "datadict",
		Short: "数据字典生成工具",
		Long:  "datadict 连接 MySQL、MongoDB、Redis、Elasticsearch 数据源，采集元数据并生成 Markdown 格式的数据字典文档。\n\n使用 datadict <命令> --help 查看具体命令的说明。",
		// 自定义帮助模板：全中文输出（cobra 默认模板的 Usage/Available
		// Commands/Flags 等标签是英文，与全中文要求不符）
		Example: `  datadict run --platform seaf              一键采集 seaf 平台（内置数据源，无需配置文件）
  datadict run --platform im                一键采集 im 平台（内置数据源，自动发现地址与凭据）
  datadict run --platform seaf --platform-check
                                            仅检查平台各数据源连通性与账号密码，不采集
  datadict run -c ./datadict.yaml           按配置文件采集
  datadict validate -c ./datadict.yaml      校验配置与连通性
  datadict version                          查看版本`,
	}
	rootCmd.SetUsageTemplate(`用法{{if .Runnable}}:
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [命令]{{end}}{{if gt (len .Aliases) 0}}

别名:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

示例:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

可用命令:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

其他命令:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

参数:
{{.LocalFlags.FlagUsages | zhFlag | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

全局参数:
{{.InheritedFlags.FlagUsages | zhFlag | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

更多帮助主题:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

使用 "{{.CommandPath}} [命令] --help" 查看某个命令的详细说明。{{end}}
`)
	rootCmd.SetHelpTemplate(`{{with (or .Long .Short)}}{{. | trimTrailingWhitespaces}}

{{end}}{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}`)
	// zhFlag：pflag 硬编码英文标注的中文替换（注册进模板 FuncMap）。
	// UsageFunc 不被子命令继承，需对 root 与每个子命令分别设置。
	zhUsageFunc := func(c *cobra.Command) error {
		tmpl := template.New("usage").Funcs(template.FuncMap{
			"trimTrailingWhitespaces": func(s string) string {
				return strings.TrimRightFunc(s, unicode.IsSpace)
			},
			"rpad": func(s string, padding int) string {
				return fmt.Sprintf("%-*s", padding, s)
			},
			"zhFlag": zhFlagUsages,
		})
		t, err := tmpl.Parse(c.UsageTemplate())
		if err != nil {
			return err
		}
		return t.Execute(c.OutOrStderr(), c)
	}
	// 隐藏 completion 命令（纯英文且非目标功能；保留 help 子命令供查询）
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.AddCommand(newRunCmd(), newValidateCmd(), newVersionCmd(), newInitCmd())
	rootCmd.PersistentFlags().BoolP("help", "h", false, "显示帮助信息")
	rootCmd.InitDefaultHelpFlag()
	rootCmd.InitDefaultHelpCmd()
	// help 子命令的描述中文化（必须在 InitDefaultHelpCmd 之后，否则被默认描述覆盖）
	for _, c := range rootCmd.Commands() {
		c.SetUsageFunc(zhUsageFunc)
		if c.Name() == "help" {
			c.Short = "查看某个命令的帮助信息"
			c.Long = "查看某个命令的详细帮助信息，如 datadict help run"
		}
	}
	rootCmd.SetUsageFunc(zhUsageFunc)
	if err := rootCmd.Execute(); err != nil {
		os.Exit(2)
	}
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "打印版本",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("datadict %s\n构建时间: %s\n", Version, BuildTime)
		},
	}
}

// orNone 空切片显示为 [-]（日志可读性）。
func orNone(v []string) []string {
	if len(v) == 0 {
		return []string{"-"}
	}
	return v
}

// staticDatabases dry-run 的库名级过滤静态求值：按内置系统库名单与
// include/exclude 正则（编译失败打印错误，不静默失效）说明哪些库会被采/跳过。
func staticDatabases(sc config.DataSource) []string {
	f, err := filter.Compile(sc.IncludeDatabases, sc.ExcludeDatabases, sc.IncludeTables, sc.ExcludeTables)
	if err != nil {
		return []string{"<include/exclude 正则编译失败: " + err.Error() + ">"}
	}
	switch sc.Type {
	case "mysql":
		return evalFilter(f, sc, []string{"information_schema", "mysql", "performance_schema", "sys"})
	case "mongo":
		return evalFilter(f, sc, []string{"admin", "local", "config"})
	default: // redis/es 无库名级正则（ES 走索引级、Redis 走前缀级）
		return nil
	}
}

func evalFilter(f *filter.Filter, sc config.DataSource, builtin []string) []string {
	// 配置了 include_databases 白名单时，系统库未命中的真实原因是「未命中
	// include 正则」而非内置系统库跳过——dry-run 的用途就是核对过滤正则，
	// 错误的原因标注会误导运维
	skipReason := "内置系统库"
	if len(sc.IncludeDatabases) > 0 {
		skipReason = "未命中 include 正则"
	}
	var out []string
	for _, db := range builtin {
		if f.MatchDatabase(db) {
			out = append(out, db+"（采集）")
		} else {
			out = append(out, db+"（跳过："+skipReason+"）")
		}
	}
	return out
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
			// 先收集全部结果再统一退出（一次性校验所有数据源）
			failures := 0
			for _, sc := range cfg.Sources {
				if err := pingOne(context.Background(), sc, cfg); err != nil {
					logger.Error("source unreachable", "source", sc.Name, "err", err)
					failures++
					continue
				}
				logger.Info("source ok", "source", sc.Name)
			}
			if failures > 0 {
				os.Exit(2)
			}
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "./datadict.yaml", "配置文件路径")
	return cmd
}

func newRunCmd() *cobra.Command {
	var (
		configPath      string
		output          string
		singleFile      bool
		timeout         time.Duration
		rowCountMode    string
		noRowCount      bool
		mongoMaxDepth   int
		mongoExactCount bool
		mongoTreeIndent bool
		sourceFilter    []string
		noTrunc         bool
		emitFull        bool
		dumpModel       bool
		verbose         bool
		dryRun          bool
		logFormat       string
		platformName    string
		platformCheck   bool
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "连接数据源，采集元数据并生成 Markdown 数据字典",
		Run: func(cmd *cobra.Command, args []string) {
			logger := logging.New(logFormat, verbose)
			// --platform：使用内置平台数据源（一条命令自动跑，无需配置文件）。
			// 密码从 Pod 环境变量取（k8s Secret envFrom 注入）；缺失的环境变量
			// 在此处一次性列出，避免 ${VAR} 展开阶段只报第一个
			var cfg *config.Config
			var platformCleanup func()
			if platformName != "" {
				var pc func()
				cfg, pc = buildPlatformConfig(platformName, logger)
				if cfg == nil {
					os.Exit(2)
				}
				// 连通预检：跑采集前先验证各源账号密码可连（--platform-check
				// 单独用则只检查不采集）。
				if ok := checkPlatform(cfg, platformName, logger); !ok {
					// im 平台预检失败自动回退 im2 命名重试（另一套环境的字典
					// 文件名不互相覆盖；预检再次失败则终止）
					if platformName == "im" && !platformCheck {
						logger.Warn("im 预检未通过，回退 im2 命名重试", "from", "im", "to", "im2")
						platformName = "im2"
						cfg, pc = buildPlatformConfig(platformName, logger)
						if cfg == nil {
							pc()
							os.Exit(2)
						}
						if ok := checkPlatform(cfg, platformName, logger); !ok {
							pc()
							os.Exit(2)
						}
					} else {
						pc()
						os.Exit(2)
					}
				}
				if platformCheck {
					pc() // 检查模式：完即清理临时凭据 Secret
					return
				}
				platformCleanup = pc // 采集模式：进程结束前清理
			} else {
				var err error
				cfg, err = config.Load(configPath)
				if err != nil {
					logger.Error("config error", "err", err)
					os.Exit(2)
				}
			}

			// flag 三态判定：仅显式传入时覆盖配置（§7.2）。
			// row-count 覆盖必须在 applyDefaults 之前：applyDefaults 会把
			// cfg.Mysql.RowCountMode 复制进每个数据源，之后只改全局值无效
			flags := cmd.Flags()
			if flags.Changed("row-count-mode") {
				cfg.Mysql.RowCountMode = rowCountMode
			} else if flags.Changed("no-row-count") && noRowCount {
				cfg.Mysql.RowCountMode = "off"
			}
			if flags.Changed("mongo-max-depth") {
				cfg.Mongo.MaxDepth = mongoMaxDepth
			}
			applyDefaults(cfg)

			// §7.2 优先级：--row-count-mode（CLI 显式指定）> 数据源级 > 全局。
			// applyDefaults 会把全局值填进 RowCountMode 为空的源，而源级显式
			// 配置会保留——CLI 显式覆盖必须在 applyDefaults 之后强制压到各源
			if flags.Changed("row-count-mode") || (flags.Changed("no-row-count") && noRowCount) {
				forced := rowCountMode
				if !flags.Changed("row-count-mode") {
					forced = "off"
				}
				for i := range cfg.Sources {
					if cfg.Sources[i].Type == "mysql" {
						cfg.Sources[i].RowCountMode = forced
					}
				}
			}

			// flag 覆盖后的取值校验（与 config.validate 口径统一）
			if flags.Changed("row-count-mode") || flags.Changed("no-row-count") {
				switch cfg.Mysql.RowCountMode {
				case "estimate", "exact", "off":
				default:
					logger.Error("invalid --row-count-mode", "value", cfg.Mysql.RowCountMode, "allowed", "estimate|exact|off")
					os.Exit(2)
				}
			}
			if flags.Changed("mongo-max-depth") && cfg.Mongo.MaxDepth <= 0 {
				logger.Error("invalid --mongo-max-depth", "value", cfg.Mongo.MaxDepth, "hint", "must be > 0")
				os.Exit(2)
			}
			if flags.Changed("output") {
				cfg.Output.Dir = output
			}
			if flags.Changed("single-file") {
				v := singleFile
				cfg.Output.SingleFile = &v
			}
			if flags.Changed("mongo-exact-count") {
				for i := range cfg.Sources {
					if cfg.Sources[i].Type == "mongo" {
						v := mongoExactCount
						cfg.Sources[i].ExactCount = &v
					}
				}
			}
			if flags.Changed("no-trunc") {
				cfg.Output.NoTrunc = noTrunc
			}
			if flags.Changed("emit-full-comments") {
				cfg.Output.EmitFullComments = emitFull
			}
			// --source：只采集指定 name 的数据源（逗号分隔）
			if len(sourceFilter) > 0 {
				want := map[string]bool{}
				for _, n := range sourceFilter {
					for _, part := range strings.Split(n, ",") {
						if p := strings.TrimSpace(part); p != "" {
							want[p] = true
						}
					}
				}
				var kept []config.DataSource
				for _, sc := range cfg.Sources {
					if want[sc.Name] {
						kept = append(kept, sc)
					}
				}
				if len(kept) == 0 {
					logger.Error("no source matched --source", "wanted", sourceFilter)
					os.Exit(2)
				}
				cfg.Sources = kept
			}

			if dryRun {
				// single_file 是 *bool（nil=未配置，启用自动切换），不解引用
				// 的话日志打印的是内存地址而非三态语义
				singleFileDesc := "auto"
				if cfg.Output.SingleFile != nil {
					singleFileDesc = strconv.FormatBool(*cfg.Output.SingleFile)
				}
				logger.Info("dry-run", "sources", len(cfg.Sources), "output", cfg.Output.Dir, "single_file", singleFileDesc)
				for _, s := range cfg.Sources {
					logger.Info("source", "name", s.Name, "type", s.Type, "endpoint", s.Redact())
					// §7.2：打印库名级 include/exclude 过滤的静态结果，供
					// 连库前核对正则（误配静默全量采集的高发点）
					logger.Info("filter", "source", s.Name,
						"include_databases", orNone(s.IncludeDatabases),
						"exclude_databases", orNone(s.ExcludeDatabases),
						"database", orNone([]string{s.Database}))
					for _, db := range staticDatabases(s) {
						logger.Info("database", "source", s.Name, "db", db)
					}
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

			// filter 编译已下沉到 collect.Runner.runOne：按每个数据源自身的
			// include/exclude 配置单独编译（见 internal/collect/runner.go）

			runner := &collect.Runner{Cfg: cfg, Logger: logger}
			result, err := runner.Run(ctx, nil)
			if err != nil {
				logger.Error("collect failed", "err", err)
				if platformCleanup != nil {
					platformCleanup()
				}
				os.Exit(2)
			}

			// 渲染
			r, err := render.New(render.Options{
				Title:            cfg.Output.Title,
				Version:          "datadict " + Version,
				NoTrunc:          cfg.Output.NoTrunc,
				EmitFullComments: cfg.Output.EmitFullComments,
				MongoTreeIndent:  mongoTreeIndent,
				GeneratedAt:      result.Catalog.GeneratedAt,
			})
			if err != nil {
				logger.Error("render init failed", "err", err)
				if platformCleanup != nil {
					platformCleanup()
				}
				os.Exit(2)
			}
			report := buildReport(result)
			files, err := r.Render(&result.Catalog, cfg.Output.Dir, cfg.Output.SingleFile, report)
			if err != nil {
				logger.Error("render failed", "err", err)
				if platformCleanup != nil {
					platformCleanup()
				}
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
			if platformCleanup != nil {
				platformCleanup() // 清理临时凭据 Secret（凭据不在 etcd 持久留存）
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
	fl.BoolVar(&mongoExactCount, "mongo-exact-count", false, "Mongo 使用精确文档计数（覆盖配置）")
	fl.BoolVar(&mongoTreeIndent, "mongo-tree-indent", false, "Mongo 字段树缩进展示")
	fl.StringSliceVar(&sourceFilter, "source", nil, "只采集指定 name 的数据源（逗号分隔）")
	fl.BoolVar(&noTrunc, "no-trunc", false, "关闭注释截断（覆盖配置）")
	fl.BoolVar(&emitFull, "emit-full-comments", false, "文档尾部追加完整注释清单（覆盖配置）")
	fl.BoolVar(&dumpModel, "dump-model", false, "额外输出归一化模型 model.json")
	fl.BoolVar(&dryRun, "dry-run", false, "仅解析校验配置并打印数据源清单，不连库")
	fl.StringVar(&platformName, "platform", "", "内置平台数据源预设（"+strings.Join(platform.Names(), "/")+"），无需配置文件")
	fl.BoolVar(&platformCheck, "platform-check", false, "仅检查内置平台各数据源的连通性与账号密码，不采集（需配合 --platform）")
	fl.BoolVarP(&verbose, "verbose", "v", false, "输出调试日志")
	fl.StringVar(&logFormat, "log-format", "text", "日志格式: text | json")
	return cmd
}
