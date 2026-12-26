package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// 示例配置：四源模板 + 常用配置项注释，init 后按实际连接信息修改。
const exampleConfig = `# datadict 配置文件示例（datadict init 生成）
# 使用：修改 sources 里的连接信息后，执行 datadict run -c datadict.yaml

# 全局设置
output:
  dir: ./out              # 输出目录（-o 可覆盖）
  single_file: false      # true=所有数据源合并为一个 data-dictionary.md
  title: 数据资产数据字典   # 文档标题

# 采集并发度：同时采集的数据源个数
concurrency: 4

mysql:
  row_count_mode: estimate   # estimate=估算(默认) | exact=小表精确统计 | off=跳过
  exact_threshold: 1000000   # exact 模式下超过此行数的表仍用估算
  workers: 4                 # 库级并发

mongo:
  sample_mode: aggregate     # aggregate=$sample 随机采样 | find=限量读
  sample_size: 200           # 无 $jsonSchema 时的文档采样数
  sample_timeout: 30         # 单集合采样超时（秒）
  expand_objects: true       # 嵌套对象展开为点路径列
  max_depth: 3               # 字段树展开最大深度

redis:
  scan_count: 500            # SCAN 每批大小
  key_separator: ":"         # 键前缀分隔符
  prefix_depth: 1            # 前缀取首段还是前两段
  sample_size: 10            # 每前缀按类型抽样的代表性键数量

es:
  grouping: none             # none | alias | prefix（索引分组成"库"）
  concurrency: 8
  request_timeout: 30
  include_system: false      # 是否采集 . 开头的系统索引

# 数据源列表（type: mysql | mongo | redis | es）
sources:
  - name: 核心业务库
    type: mysql
    host: 127.0.0.1
    port: 3306
    user: readonly
    password: ${MYSQL_PASSWORD}      # 密码走环境变量，不落盘
    include_databases: []            # 库名正则白名单，空=全部
    exclude_databases: []            # 库名正则黑名单，优先于 include
    exclude_tables: ["^tmp_", "_bak$"]

  # - name: 订单库
  #   type: mysql
  #   url: mysql://readonly:${MYSQL_ORDER_PASSWORD}@10.0.0.12:3306/orders?charset=utf8mb4

  - name: 用户中心 MongoDB
    type: mongo
    url: mongodb://user:${MONGO_PASSWORD}@127.0.0.1:27017
    auth_source: admin
    exclude_databases: ["^(admin|local|config)$"]

  - name: 缓存集群
    type: redis
    mode: standalone         # standalone | sentinel | cluster
    host: 127.0.0.1
    port: 6379
    password: ${REDIS_PASSWORD}
    db: -1                   # -1=遍历所有 db

  - name: 搜索集群
    type: es
    addresses: ["http://127.0.0.1:9200"]
    user: elastic
    password: ${ES_PASSWORD}
    exclude_indices: ["^\\..*"]      # 排除系统索引
`

func newInitCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "生成示例配置文件 datadict.yaml",
		Long: `在当前目录生成示例配置文件 datadict.yaml（已含四类数据源模板与注释）。
按实际连接信息修改后，用 datadict run -c datadict.yaml 采集。
文件已存在时默认跳过（不覆盖），加 --force 强制覆盖。`,
		Run: func(cmd *cobra.Command, args []string) {
			const path = "datadict.yaml"
			if _, err := os.Stat(path); err == nil && !force {
				fmt.Printf("已存在 %s（不覆盖；如需重建加 --force）\n", path)
				return
			}
			if err := os.WriteFile(path, []byte(exampleConfig), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "写入失败: %v\n", err)
				os.Exit(2)
			}
			fmt.Printf("已生成 %s\n下一步：\n", path)
			fmt.Println("  1. 编辑 sources 里的连接信息（密码建议用 ${环境变量} 占位）")
			fmt.Println("  2. datadict validate -c datadict.yaml   校验连通性")
			fmt.Println("  3. datadict run -c datadict.yaml        采集并生成字典")
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "覆盖已存在的配置文件")
	return cmd
}
