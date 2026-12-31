// Package config 负责 YAML 配置加载、${VAR} 环境变量展开、默认值填充与严格校验。
package config

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 顶层配置。
type Config struct {
	Output              OutputConfig  `yaml:"output"`
	EstimateRowCount    bool          `yaml:"estimate_row_count"` // deprecated 旧键，等价 row_count_mode=off（false 时）
	EstimateRowCountSet bool          `yaml:"-"`                  // estimate_row_count 键是否显式出现
	Concurrency         int           `yaml:"concurrency"`
	Mysql               MysqlDefaults `yaml:"mysql"`
	Mongo               MongoDefaults `yaml:"mongo"`
	Redis               RedisDefaults `yaml:"redis"`
	ES                  EsDefaults    `yaml:"es"`
	Sources             []DataSource  `yaml:"sources"`
}

type OutputConfig struct {
	Dir              string `yaml:"dir"`
	SingleFile       *bool  `yaml:"single_file"` // nil=未显式配置（启用自动切换）
	Title            string `yaml:"title"`
	NoTrunc          bool   `yaml:"no_trunc"`
	EmitFullComments bool   `yaml:"emit_full_comments"`
}

type MysqlDefaults struct {
	RowCountMode   string `yaml:"row_count_mode"` // estimate | exact | off
	ExactThreshold int64  `yaml:"exact_threshold"`
	Workers        int    `yaml:"workers"`
	QueryTimeout   int    `yaml:"query_timeout"`
	MaxOpenConns   int    `yaml:"max_open_conns"`
	MaxIdleConns   int    `yaml:"max_idle_conns"`
}

type MongoDefaults struct {
	SampleMode    string `yaml:"sample_mode"`
	SampleSize    int    `yaml:"sample_size"`
	SampleTimeout int    `yaml:"sample_timeout"`
	// 指针区分「未配置」（nil → 默认 true，§7.1：expand_objects 默认展开，
	// object 节点展开为点路径列）与「显式 expand_objects: false」——普通 bool
	// 零值为 false，会让最小配置静默丢失全部嵌套子字段
	ExpandObjects *bool `yaml:"expand_objects"`
	MaxDepth      int   `yaml:"max_depth"`
	SampleViews   bool  `yaml:"sample_views"`
	ExactCount    bool  `yaml:"exact_count"`
}

// ExpandObjectsOrDefault 嵌套对象展开开关；未配置时默认 true（§7.1）。
func (m MongoDefaults) ExpandObjectsOrDefault() bool {
	if m.ExpandObjects == nil {
		return true
	}
	return *m.ExpandObjects
}

type RedisDefaults struct {
	ScanCount    int    `yaml:"scan_count"`
	KeySeparator string `yaml:"key_separator"`
	PrefixDepth  int    `yaml:"prefix_depth"`
	SampleSize   int    `yaml:"sample_size"`
	// full_stats / show_sample_value：§7.1 预留键，当前未实现对应行为
	// （采集层不读取）；保留键名以维持配置兼容，启用前无任何效果
	FullStats       bool `yaml:"full_stats"`
	ShowSampleValue bool `yaml:"show_sample_value"`
}

type EsDefaults struct {
	Grouping    string `yaml:"grouping"`
	Concurrency int    `yaml:"concurrency"`
	// with_templates / qps：§7.1 预留键，当前未实现对应行为
	// （采集层不读取）；保留键名以维持配置兼容，启用前无任何效果
	WithTemplates  bool    `yaml:"with_templates"`
	QPS            float64 `yaml:"qps"`
	RequestTimeout int     `yaml:"request_timeout"`
	IncludeSystem  bool    `yaml:"include_system"`
}

// DataSource 单个数据源配置。
type DataSource struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"` // mysql | mongo | redis | es

	URL  string `yaml:"url"`
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	User string `yaml:"user"`
	// 明文密码为空时回落 DATADICT_<NAME>_PASSWORD 环境变量
	Password string `yaml:"password"`

	// MySQL / Mongo
	Database         string   `yaml:"database"`
	AuthSource       string   `yaml:"auth_source"`
	// URLParams 附加连接参数（mongo 副本集直连 ?connect=direct 等场景；
	// 装配进 URI query。值为明文——不含密码，密码走 Password 字段）
	URLParams        map[string]string `yaml:"url_params,omitempty"`
	IncludeDatabases []string `yaml:"include_databases"`
	ExcludeDatabases []string `yaml:"exclude_databases"`
	IncludeTables    []string `yaml:"include_tables"`
	ExcludeTables    []string `yaml:"exclude_tables"`
	RowCountMode     string   `yaml:"row_count_mode"` // estimate | exact | off | ""
	ExactThreshold   int64    `yaml:"exact_threshold"`
	// Mongo（数据源级覆盖）
	ExactCount *bool  `yaml:"exact_count"`
	SampleMode string `yaml:"sample_mode"`
	SampleSize int    `yaml:"sample_size"`
	// Redis
	Mode             string   `yaml:"mode"`
	MasterName       string   `yaml:"master_name"`
	SentinelUsername string   `yaml:"sentinel_username"`
	SentinelPassword string   `yaml:"sentinel_password"`
	Addrs            []string `yaml:"addrs"`
	// DB 指针区分「未配置」（nil → 默认 -1 遍历所有 db，§5.1/§7.1）与
	// 「显式 db: 0」（只采 db0）
	DB               *int     `yaml:"db"`
	ScanMatch        string   `yaml:"scan_match"`
	IncludePrefixes  []string `yaml:"include_prefixes"`
	ExcludePrefixes  []string `yaml:"exclude_prefixes"`
	// ES
	Addresses          []string `yaml:"addresses"`
	APIKey             string   `yaml:"api_key"`
	CACert             string   `yaml:"ca_cert"`
	InsecureSkipVerify bool     `yaml:"insecure_skip_verify"`
	IncludeIndices     []string `yaml:"include_indices"`
	ExcludeIndices     []string `yaml:"exclude_indices"`
	// 传输加密
	TLS *bool `yaml:"tls"`
}

// EnvPassword 为数据源派生 DATADICT_<NAME>_PASSWORD 环境变量名。
// NAME 归一化：字母数字保留（大写）、'-'/./空格转 '_'；无法构成合法变量名时按序号回退。
func EnvPassword(ds DataSource, index int) string {
	var b strings.Builder
	b.WriteString("DATADICT_")
	valid := true
	for _, r := range ds.Name {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '.' || r == ' ':
			b.WriteByte('_')
		default:
			valid = false
		}
	}
	if !valid || ds.Name == "" {
		return fmt.Sprintf("DATADICT_SOURCE_%d_PASSWORD", index+1)
	}
	b.WriteString("_PASSWORD")
	return b.String()
}

// Load 读取 YAML 配置文件：解析 → 配置树 ${VAR} 展开 → 默认值填充 → 校验 → 密码回落。
// ${VAR} 展开在 YAML 解析后对配置树统一遍历执行（§7.1）：值中含 YAML 结构
// 字符（# 开头、': '、引号、换行）时不会破坏文档结构，注释中的占位符不展开。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return LoadBytes(data)
}

// LoadBytes 从字节流加载配置（Load 的核心逻辑；--platform 内置预设复用）。
func LoadBytes(data []byte) (*Config, error) {
	// 先解析原始文本：记录顶层键是否显式出现，并对配置树做 ${VAR} 展开
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	estimateSet := topLevelKeyPresent(&root, "estimate_row_count")
	if err := expandNode(&root); err != nil {
		return nil, err
	}
	// 展开后重新序列化，严格模式解码进 Config（未知键仍报错）
	d, err := yaml.Marshal(&root)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(d))
	dec.KnownFields(true)
	cfg := &Config{}
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.EstimateRowCountSet = estimateSet
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	for i := range cfg.Sources {
		ds := &cfg.Sources[i]
		if ds.Password == "" {
			if v := os.Getenv(EnvPassword(*ds, i)); v != "" {
				ds.Password = v
			}
		}
	}
	return cfg, nil
}

// ApplyDefaultsAndValidate 填充默认值并校验（LoadBytes 的后半段；
// --platform 内置预设不经 YAML 往返，直接调用本方法）。
func (c *Config) ApplyDefaultsAndValidate() error {
	c.applyDefaults()
	return c.validate()
}

// topLevelKeyPresent 判断顶层 mapping 是否显式出现某键（基于原始文档，
// 不受展开影响）。
func topLevelKeyPresent(root *yaml.Node, key string) bool {
	if root == nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return false
	}
	m := root.Content[0]
	if m.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return true
		}
	}
	return false
}

// expandNode 递归遍历配置树，对每个字符串标量执行 ${VAR} 展开。
func expandNode(n *yaml.Node) error {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		// yaml.Unmarshal 进 yaml.Node 得到的根是 DocumentNode，配置 mapping
		// 挂在 Content[0]；缺此分支时整棵树从未被遍历，${VAR} 展开静默失效
		if len(n.Content) == 0 {
			return nil
		}
		return expandNode(n.Content[0])
	case yaml.ScalarNode:
		if n.Tag == "!!str" && strings.Contains(n.Value, "${") {
			v, err := ExpandEnv(n.Value)
			if err != nil {
				return err
			}
			n.Value = v
			// 清除 Tag 与引号样式：展开值可能是数字/布尔（如 port: ${PORT}）。
			// 只清 Tag 不够——带引号的占位符（port: "${PORT}"）解析后 Style 仍是
			// DoubleQuoted/SingleQuotedStyle，重序列化按引号输出 port: "6380"，
			// 严格解码进 int 字段报 "cannot unmarshal !!str `6380` into int"；
			// 两者都清空后 yaml 按 YAML 1.2 重推类型（含结构字符的字符串值会被
			// 自动加引号，字符串字段不受影响）
			n.Tag = ""
			n.Style = 0
			// 展开结果为 null 形态（空串/字面 null/~）时按字符串保留：否则重推为
			// YAML null 标量，解码进 string 字段得到空串、配置值被静默丢弃（如
			// password 丢失后还会错误触发 DATADICT_<NAME>_PASSWORD 回落）
			switch v {
			case "", "null", "Null", "NULL", "~":
				n.Tag = "!!str"
			}
		}
	case yaml.MappingNode:
		for _, c := range n.Content {
			if err := expandNode(c); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for _, c := range n.Content {
			if err := expandNode(c); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Config) applyDefaults() {
	if c.Output.Dir == "" {
		c.Output.Dir = "./out"
	}
	if c.Concurrency <= 0 {
		c.Concurrency = 4
	}
	m := &c.Mysql
	if m.RowCountMode == "" {
		m.RowCountMode = "estimate"
	}
	// deprecated 旧键：estimate_row_count=false 等价 row_count_mode=off（§7.2 优先级）
	if c.EstimateRowCountSet && !c.EstimateRowCount {
		m.RowCountMode = "off"
	}
	// 非法的非空值留给 validate() 报错，不在此静默改写（否则配置错误被吞掉）
	if m.ExactThreshold <= 0 {
		m.ExactThreshold = 1000000
	}
	if m.Workers <= 0 {
		m.Workers = 4
	}
	if m.QueryTimeout <= 0 {
		m.QueryTimeout = 60
	}
	mg := &c.Mongo
	if mg.SampleMode == "" {
		mg.SampleMode = "aggregate"
	}
	if mg.SampleSize <= 0 {
		mg.SampleSize = 200
	}
	if mg.SampleTimeout <= 0 {
		mg.SampleTimeout = 30
	}
	if mg.MaxDepth <= 0 {
		mg.MaxDepth = 3
	}
	r := &c.Redis
	// §5.1/§7.1：db 未配置默认 -1（遍历所有 db index），与显式 db: 0 区分
	for i := range c.Sources {
		if c.Sources[i].Type == "redis" && c.Sources[i].DB == nil {
			v := -1
			c.Sources[i].DB = &v
		}
	}
	if r.ScanCount <= 0 {
		r.ScanCount = 500
	}
	if r.KeySeparator == "" {
		r.KeySeparator = ":"
	}
	if r.PrefixDepth <= 0 {
		r.PrefixDepth = 1
	}
	if r.SampleSize <= 0 {
		r.SampleSize = 10
	}
	e := &c.ES
	if e.Grouping == "" {
		e.Grouping = "none"
	}
	if e.Concurrency <= 0 {
		e.Concurrency = 8
	}
	if e.RequestTimeout <= 0 {
		e.RequestTimeout = 30
	}
}

func (c *Config) validate() error {
	if len(c.Sources) == 0 {
		return fmt.Errorf("config: sources 为空，至少配置一个数据源")
	}
	seen := map[string]bool{}
	for i := range c.Sources {
		ds := &c.Sources[i]
		if ds.Name == "" {
			return fmt.Errorf("config: sources[%d] 缺少 name", i)
		}
		if seen[ds.Name] {
			return fmt.Errorf("config: 数据源名 %q 重复", ds.Name)
		}
		seen[ds.Name] = true
		switch ds.Type {
		case "mysql":
			if ds.URL == "" && ds.Host == "" {
				return fmt.Errorf("config: 数据源 %q 需要配置 url 或 host", ds.Name)
			}
		case "mongo":
			if ds.URL == "" && ds.Host == "" {
				return fmt.Errorf("config: 数据源 %q 需要配置 url 或 host", ds.Name)
			}
		case "redis":
			if ds.Mode == "" {
				ds.Mode = "standalone"
			}
			if ds.Mode == "sentinel" {
				if ds.MasterName == "" {
					return fmt.Errorf("config: redis 数据源 %q sentinel 模式必须配置 master_name", ds.Name)
				}
				// sentinel 节点地址缺失时 go-redis 不报错、运行期才逐操作失败，
				// 与 standalone 空地址同口径在配置期拦截
				if ds.URL == "" && ds.Host == "" && len(ds.Addrs) == 0 {
					return fmt.Errorf("config: redis 数据源 %q sentinel 模式需要配置 addrs（sentinel 地址列表）", ds.Name)
				}
			}
			// standalone/cluster 必须有地址：url / host / addrs 至少一项
			// （否则 newClient 越界；配置期报错优于运行期 panic）
			if ds.URL == "" && ds.Host == "" && len(ds.Addrs) == 0 {
				return fmt.Errorf("config: redis 数据源 %q 需要配置 url、host 或 addrs 之一", ds.Name)
			}
		case "es":
			if len(ds.Addresses) == 0 {
				return fmt.Errorf("config: es 数据源 %q 需要配置 addresses", ds.Name)
			}
		default:
			return fmt.Errorf("config: 数据源 %q 的 type %q 不支持（mysql/mongo/redis/es）", ds.Name, ds.Type)
		}
	}
	if c.Mysql.RowCountMode != "estimate" && c.Mysql.RowCountMode != "exact" && c.Mysql.RowCountMode != "off" {
		return fmt.Errorf("config: mysql.row_count_mode %q 非法（estimate|exact|off）", c.Mysql.RowCountMode)
	}
	if v := c.Mongo.SampleMode; v != "aggregate" && v != "find" {
		return fmt.Errorf("config: mongo.sample_mode %q 非法（aggregate|find）", v)
	}
	// 数据源级覆盖键同样校验：拼写错误不应静默落入 find 分支采样，
	// row_count_mode 拼写错误也不应静默按 estimate 处理
	for i := range c.Sources {
		ds := &c.Sources[i]
		if v := ds.SampleMode; v != "" && v != "aggregate" && v != "find" {
			return fmt.Errorf("config: 数据源 %q 的 sample_mode %q 非法（aggregate|find）", ds.Name, v)
		}
		if v := ds.RowCountMode; v != "" && v != "estimate" && v != "exact" && v != "off" {
			return fmt.Errorf("config: 数据源 %q 的 row_count_mode %q 非法（estimate|exact|off）", ds.Name, v)
		}
	}
	if g := c.ES.Grouping; g != "none" && g != "alias" && g != "prefix" {
		return fmt.Errorf("config: es.grouping %q 非法（none|alias|prefix）", g)
	}
	return nil
}

// Redact 返回脱敏后的数据源标识（用于日志与文档）。
func (ds *DataSource) Redact() string {
	if ds.URL != "" {
		return RedactURL(ds.URL)
	}
	host := ds.Host
	if host == "" && len(ds.Addrs) > 0 {
		host = ds.Addrs[0]
	} else if host == "" && len(ds.Addresses) > 0 {
		return RedactURL(ds.Addresses[0])
	}
	if ds.Port != 0 {
		return host + ":" + strconv.Itoa(ds.Port)
	}
	return host
}
