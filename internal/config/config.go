// Package config 负责 YAML 配置加载、${VAR} 环境变量展开、默认值填充与严格校验。
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 顶层配置。
type Config struct {
	Output           OutputConfig  `yaml:"output"`
	EstimateRowCount bool          `yaml:"estimate_row_count"` // deprecated 旧键，等价 row_count_mode=off（false 时）
	EstimateRowCountSet bool       `yaml:"-"` // estimate_row_count 键是否显式出现
	Concurrency      int           `yaml:"concurrency"`
	Mysql            MysqlDefaults `yaml:"mysql"`
	Mongo            MongoDefaults `yaml:"mongo"`
	Redis            RedisDefaults `yaml:"redis"`
	ES               EsDefaults    `yaml:"es"`
	Sources          []DataSource  `yaml:"sources"`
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
	ExpandObjects bool   `yaml:"expand_objects"`
	MaxDepth      int    `yaml:"max_depth"`
	SampleViews   bool   `yaml:"sample_views"`
	ExactCount    bool   `yaml:"exact_count"`
}

type RedisDefaults struct {
	ScanCount       int    `yaml:"scan_count"`
	KeySeparator    string `yaml:"key_separator"`
	PrefixDepth     int    `yaml:"prefix_depth"`
	SampleSize      int    `yaml:"sample_size"`
	FullStats       bool   `yaml:"full_stats"`
	ShowSampleValue bool   `yaml:"show_sample_value"`
}

type EsDefaults struct {
	Grouping       string  `yaml:"grouping"`
	WithTemplates  bool    `yaml:"with_templates"`
	Concurrency    int     `yaml:"concurrency"`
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
	DB               int      `yaml:"db"`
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

// Load 读取 YAML 配置文件：解析 → ${VAR} 展开 → 默认值填充 → 校验 → 密码回落。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	expanded, err := ExpandEnv(string(data))
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(strings.NewReader(expanded))
	dec.KnownFields(true)
	cfg := &Config{}
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	// 检测 estimate_row_count 键是否显式出现（deprecated 键的三态处理）
	for _, line := range strings.Split(expanded, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "estimate_row_count:") {
			cfg.EstimateRowCountSet = true
			break
		}
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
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
	if m.RowCountMode != "estimate" && m.RowCountMode != "exact" && m.RowCountMode != "off" {
		m.RowCountMode = "estimate"
	}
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
			if ds.Mode == "sentinel" && ds.MasterName == "" {
				return fmt.Errorf("config: redis 数据源 %q sentinel 模式必须配置 master_name", ds.Name)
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
