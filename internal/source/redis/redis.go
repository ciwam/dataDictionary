// Package redis 实现 Redis 元数据采集（SCAN 键前缀聚类 + 代表性键抽样推断）。
package redis

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
	"datadict/internal/tlsutil"
)

// RedisConfig 采集配置（从 config.DataSource + 全局 redis.* 装配）。
type RedisConfig struct {
	Mode             string
	Addrs            []string
	MasterName       string
	Username         string
	Password         string
	DB               int // -1 = 所有 db index
	SentinelUsername string
	SentinelPassword string
	ScanMatch        string
	IncludePrefixes  []string
	ExcludePrefixes  []string
	// 已编译的前缀过滤正则（采集器构造时由 Include/ExcludePrefixes 编译）
	IncludeRegexes []*regexp.Regexp
	ExcludeRegexes []*regexp.Regexp
	Separator      string
	PrefixDepth    int
	SampleSize     int
	ScanCount      int
	// full_stats / show_sample_value 配置透传（§7.1 预留键，当前未实现
	// 对应行为，采集层不读取）
	FullStats       bool
	ShowSampleValue bool
	TLSConfig       *tls.Config
}

type collector struct {
	name     string
	cfg      RedisConfig
	log      *slog.Logger
	endpoint string
}

func init() {
	source.Register("redis", func(ctx context.Context, cfg config.DataSource, defs *config.Config) (source.DataSource, error) {
		d := config.RedisDefaults{}
		if defs != nil {
			d = defs.Redis
		}
		return NewCollectorWithDefaults(ctx, cfg, d, nil)
	})
}

// NewRedisConfig 从 DataSource + 全局默认装配 RedisConfig（§5.1）。
// 注：redis 不走 cmd 层预填默认值，默认值在工厂内经本函数装配（与
// mysql/mongo 的 cmd 层 SetDefaults 预填机制不同）。
func NewRedisConfig(cfg config.DataSource, defs config.RedisDefaults, log *slog.Logger) (RedisConfig, error) {
	rc := RedisConfig{
		Mode:             cfg.Mode,
		MasterName:       cfg.MasterName,
		Username:         cfg.User,
		Password:         cfg.Password,
		SentinelUsername: cfg.SentinelUsername,
		SentinelPassword: cfg.SentinelPassword,
		ScanMatch:        cfg.ScanMatch,
		IncludePrefixes:  cfg.IncludePrefixes,
		ExcludePrefixes:  cfg.ExcludePrefixes,
		Separator:        defs.KeySeparator,
		PrefixDepth:      defs.PrefixDepth,
		SampleSize:       defs.SampleSize,
		ScanCount:        defs.ScanCount,
		FullStats:        defs.FullStats,
		ShowSampleValue:  defs.ShowSampleValue,
	}
	// db：未配置默认 -1（遍历所有 db index，§5.1/§7.1）
	if cfg.DB != nil {
		rc.DB = *cfg.DB
	} else {
		rc.DB = -1
	}
	// host-only 场景（validate 只要求 url/host/addrs 之一非空）也要有地址：
	// port 为 0 回退默认 6379（与 mysql 的 3306 兜底一致）
	if cfg.Host != "" {
		port := cfg.Port
		if port == 0 {
			port = 6379
		}
		rc.Addrs = []string{net.JoinHostPort(cfg.Host, strconv.Itoa(port))}
	}
	if len(cfg.Addrs) > 0 {
		rc.Addrs = cfg.Addrs
	}
	if rc.Mode == "" {
		rc.Mode = "standalone"
	}
	if cfg.URL != "" {
		if err := parseRedisURL(cfg.URL, &rc); err != nil {
			return rc, err
		}
		// §7.1 url 与分字段并存时「以 url 为准，分字段仅作缺省补齐」：URL 未
		// 携带 userinfo 而分字段配置了 user/password 时回填，否则按「url 优先」
		// 拆分配置的用户会得到认证失败
		if rc.Username == "" && rc.Password == "" && (cfg.User != "" || cfg.Password != "") {
			rc.Username = cfg.User
			rc.Password = cfg.Password
		}
	}
	// TLS：rediss:// scheme 或显式 tls:true；ca_cert 装配 RootCAs（§7.1
	// 四源通用），insecure_skip_verify 透传（自签环境可跳过校验）
	// ca_cert 配置了但 TLS 未启用：连接走明文且证书不被加载，属安全相关
	// 静默降级，至少让用户知道证书未被使用
	if cfg.CACert != "" && rc.TLSConfig == nil && (cfg.TLS == nil || !*cfg.TLS) {
		if log != nil {
			log.Warn("ca_cert 已配置但 tls 未启用，证书不会被使用且连接未加密（如需加密请显式配置 tls: true 或使用 rediss://）", "source", cfg.Name)
		}
	}
	if cfg.TLS != nil && *cfg.TLS && rc.TLSConfig == nil {
		rc.TLSConfig = &tls.Config{}
	}
	// §7.1：insecure_skip_verify=true 跳过证书校验属安全相关配置，须输出
	// warning 日志供用户与审计方知悉（中间人风险已引入）
	if cfg.InsecureSkipVerify && log != nil {
		log.Warn("insecure_skip_verify=true：TLS 证书校验将被跳过（存在中间人风险）", "source", cfg.Name, "type", "redis")
	}
	if rc.TLSConfig != nil {
		caCert, err := tlsutil.CACertBytes(cfg.CACert)
		if err != nil {
			return rc, fmt.Errorf("read ca_cert: %w", err)
		}
		if caCert != nil {
			pool, err := tlsutil.BuildCertPool(caCert)
			if err != nil {
				return rc, err
			}
			rc.TLSConfig.RootCAs = pool
		}
		rc.TLSConfig.InsecureSkipVerify = cfg.InsecureSkipVerify
	}
	return rc, nil
}

// parseRedisURL 解析通用 redis:// URL（§7.1 参数映射）。
// 用 net/url.Parse 拆解：userinfo/主机/query 自动 percent-decoding（密码含
// @ : / 等特殊字符或 %XX 转义序列不会被错位、按字面透传）。
func parseRedisURL(raw string, rc *RedisConfig) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse redis url: %w", err)
	}
	if u.Scheme != "redis" && u.Scheme != "rediss" {
		return fmt.Errorf("parse redis url: 不支持的 scheme %q（redis:// 或 rediss://）", u.Scheme)
	}
	if u.Scheme == "rediss" {
		rc.TLSConfig = &tls.Config{}
	}
	if u.User != nil {
		rc.Username = u.User.Username()
		rc.Password, _ = u.User.Password()
	}
	// query（mode/master/addrs 覆盖分字段配置，§7.1 url 优先）
	q := u.Query()
	if v := q.Get("mode"); v != "" {
		rc.Mode = v
	}
	if v := q.Get("master"); v != "" {
		rc.MasterName = v
	}
	if v := q.Get("addrs"); v != "" {
		rc.Addrs = strings.Split(v, ",")
	}
	// path -> db
	if p := strings.TrimPrefix(u.Path, "/"); p != "" {
		if db, err := strconv.Atoi(p); err == nil {
			rc.DB = db
		}
	}
	// §7.1 url 与分字段并存时以 url 为准：URL 有 host 且 query 未给 addrs 时，
	// host 覆盖分字段派生的地址（避免连接静默指向分字段里的旧地址）
	if u.Host != "" && q.Get("addrs") == "" {
		rc.Addrs = []string{u.Host}
	}
	return nil
}

// NewCollectorWithDefaults 供 cmd 层/工厂注入完整默认值的构造入口。
// 非法正则、无法解析的 URL 在此报错（工厂失败 → report("") 整源失败，
// 与 filter.Compile 口径一致，避免配置错误被静默掩盖）。
func NewCollectorWithDefaults(_ context.Context, cfg config.DataSource, defs config.RedisDefaults, log *slog.Logger) (*collector, error) {
	if log == nil {
		log = slog.Default()
	}
	rc, err := NewRedisConfig(cfg, defs, log)
	if err != nil {
		return nil, fmt.Errorf("redis 数据源 %s: %w", cfg.Name, err)
	}
	// include/exclude 前缀正则在此编译：include 失效会静默漏采、exclude
	// 失效会超范围采集，非法正则必须报错而非跳过
	if rc.IncludeRegexes, err = compileRe(rc.IncludePrefixes); err != nil {
		return nil, fmt.Errorf("redis 数据源 %s: include_prefixes: %w", cfg.Name, err)
	}
	if rc.ExcludeRegexes, err = compileRe(rc.ExcludePrefixes); err != nil {
		return nil, fmt.Errorf("redis 数据源 %s: exclude_prefixes: %w", cfg.Name, err)
	}
	endpoint := ""
	if len(rc.Addrs) > 0 {
		endpoint = rc.Addrs[0]
	}
	return &collector{name: cfg.Name, cfg: rc, log: log, endpoint: endpoint}, nil
}

// compileRe 编译正则列表；非法正则返回错误（不静默跳过）。
func compileRe(patterns []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("正则 %q 非法: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "redis" }

// newClient 按模式构建客户端（§5.1）。
func (c *collector) newClient(db int) (redis.UniversalClient, error) {
	switch c.cfg.Mode {
	case "sentinel":
		return redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName:       c.cfg.MasterName,
			SentinelAddrs:    c.cfg.Addrs,
			Username:         c.cfg.Username,
			Password:         c.cfg.Password,
			SentinelUsername: c.cfg.SentinelUsername,
			SentinelPassword: c.cfg.SentinelPassword,
			TLSConfig:        c.cfg.TLSConfig,
			DB:               max(db, 0),
		}), nil
	case "cluster":
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:     c.cfg.Addrs,
			Username:  c.cfg.Username,
			Password:  c.cfg.Password,
			TLSConfig: c.cfg.TLSConfig,
		}), nil
	default:
		if len(c.cfg.Addrs) == 0 {
			return nil, fmt.Errorf("redis 数据源 %s: standalone 模式缺少地址（需配置 host、addrs 或 url 之一）", c.name)
		}
		addr := c.cfg.Addrs[0]
		return redis.NewClient(&redis.Options{
			Addr:      addr,
			Username:  c.cfg.Username,
			Password:  c.cfg.Password,
			TLSConfig: c.cfg.TLSConfig,
			DB:        max(db, 0),
		}), nil
	}
}

// Close 释放底层 client 连接（Run/Ping 内各自 Close，此处兜底未消费的连接）。
func (c *collector) Close() error { return nil }

func (c *collector) Ping(ctx context.Context) error {
	client, err := c.newClient(0)
	if err != nil {
		return err
	}
	defer client.Close()
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return client.Ping(ctx2).Err()
}

func (c *collector) Run(ctx context.Context, f *filter.Filter, report func(scope string, err error)) []model.Database {
	switch c.cfg.Mode {
	case "cluster":
		return c.runCluster(ctx, report)
	default:
		return c.runStandalone(ctx, report)
	}
}

// runStandalone standalone/sentinel：按 db index 拆分为多个 Database。
func (c *collector) runStandalone(ctx context.Context, report func(scope string, err error)) []model.Database {
	client, err := c.newClient(0)
	if err != nil {
		report("", err)
		return nil
	}
	defer client.Close()

	// db 范围
	dbIdx := c.discoverDBs(ctx, client)
	var out []model.Database
	for _, i := range dbIdx {
		scope := fmt.Sprintf("database=db%d", i)
		var dbClient redis.UniversalClient = client
		closeClient := false
		if i != 0 {
			// 逐 db 建独立连接（§5.1：SELECT 走独立 client 最稳）
			dc, err := c.newClient(i)
			if err != nil {
				report(scope, err)
				continue
			}
			dbClient = dc
			closeClient = true
		}
		dbModel, err := c.collectDB(ctx, dbClient, i)
		if closeClient {
			dbClient.Close()
		}
		if err != nil {
			report(scope, err)
			continue
		}
		dbModel.Extra[model.ExtraUnit] = "个前缀"
		out = append(out, *dbModel)
	}
	// 成功路径返回非 nil 空切片：nil 仅用于 report("") 的整源失败路径
	if out == nil {
		out = []model.Database{}
	}
	return out
}

// discoverDBs 探测 db 列表：db>=0 用单值；-1 用 CONFIG GET databases（缺权限回退 16）。
// CONFIG GET databases 不可用属预期内降级（§5.6）：记 warning 但不写入 ErrList
// ——该场景采集可完整成功，入 ErrList 会把完全成功的采集记成 partial、把退出码
// 误抬为 1。
func (c *collector) discoverDBs(ctx context.Context, client redis.UniversalClient) []int {
	if c.cfg.DB >= 0 {
		return []int{c.cfg.DB}
	}
	var maxDB int64 = 16
	ctx2, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if v, err := client.Do(ctx2, "CONFIG", "GET", "databases").Result(); err == nil {
		if arr, ok := v.([]interface{}); ok && len(arr) == 2 {
			if n, err := strconv.ParseInt(fmt.Sprint(arr[1]), 10, 64); err == nil && n > 0 {
				maxDB = n
			}
		}
	} else {
		c.log.Warn("CONFIG GET databases 不可用，db 上限回退 16", "err", err)
	}
	var out []int
	for i := 0; i < int(maxDB); i++ {
		out = append(out, i)
	}
	return out
}

// collectDB 采集一个 db index 的键空间。
func (c *collector) collectDB(ctx context.Context, client redis.UniversalClient, dbIdx int) (*model.Database, error) {
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	dbModel := &model.Database{
		Source: c.name,
		Type:   "redis",
		Name:   fmt.Sprintf("db%d", dbIdx),
		Extra:  map[string]string{model.ExtraEndpoint: c.endpoint},
	}

	agg := newPrefixAgg()
	match := c.cfg.ScanMatch
	if match == "" {
		match = "*"
	}
	opts := ScanOptions{
		Match: match, Count: c.cfg.ScanCount, Sep: c.cfg.Separator, Depth: c.cfg.PrefixDepth,
		IncludeRegexes: c.cfg.IncludeRegexes, ExcludeRegexes: c.cfg.ExcludeRegexes,
	}
	// §5.6：SCAN 中途失败不丢弃已聚合统计，标记 incomplete 继续输出
	incomplete := ""
	if err := scanAndAggregate(ctx2, client, opts, agg.ForShard(fmt.Sprintf("db%d", dbIdx), opts)); err != nil {
		if ctx2.Err() == nil {
			incomplete = fmt.Sprintf("scan 中断，统计不完整: %v", err)
		} else {
			return nil, fmt.Errorf("scan: %w", err)
		}
	}
	stats := agg.Merge()
	// TYPE 统计（§5.4）：先就绪 TypeDist/KeyTypes，再做字段抽样
	c.populateTypes(ctx2, client, stats)
	if incomplete != "" {
		dbModel.Extra["incomplete"] = incomplete
	}

	// 库级 INFO memory
	if info, err := client.Info(ctx2, "memory").Result(); err == nil {
		for _, line := range strings.Split(info, "\n") {
			if strings.HasPrefix(line, "used_memory:") {
				if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "used_memory:")), 10, 64); err == nil {
					dbModel.Extra["used_memory"] = strconv.FormatInt(n, 10)
				}
			}
		}
	}

	// 前缀 → 逻辑表；单键前缀（如 session:<uuid> 这类每键唯一的键）不构成
	// 可文档化的"逻辑表"，全量合并进一张「其他（低频键）」表兜底，避免
	// 万级伪前缀把字典撑爆。合并表仍按类型抽样推断字段。
	prefixes := make([]string, 0, len(stats))
	var lowFreq []string
	for p := range stats {
		if stats[p].KeyCount < 2 {
			lowFreq = append(lowFreq, p)
		} else {
			prefixes = append(prefixes, p)
		}
	}
	sort.Strings(prefixes)
	sort.Strings(lowFreq)
	for _, p := range prefixes {
		st := stats[p]
		tbl := c.collectPrefix(ctx2, client, p, st)
		dbModel.Tables = append(dbModel.Tables, *tbl)
	}
	if len(lowFreq) > 0 {
		merged := &PrefixStat{Prefix: "其他（低频键，每键唯一或仅出现一次）",
			TypeDist: map[string]int64{}, KeyTypes: map[string]string{}}
		var mergedKeys []string
		for _, p := range lowFreq {
			st := stats[p]
			merged.KeyCount += st.KeyCount
			merged.MemBytes += st.MemBytes
			for t, n := range st.TypeDist {
				merged.TypeDist[t] += n
			}
			// 低频键全部纳入候选样本（截断防止超大）
			for _, k := range st.SampleKeys {
				mergedKeys = append(mergedKeys, k)
			}
		}
		const maxMergedSamples = 200
		if len(mergedKeys) > maxMergedSamples {
			mergedKeys = mergedKeys[:maxMergedSamples]
		}
		merged.SampleKeys = mergedKeys
		tbl := c.collectPrefix(ctx2, client, merged.Prefix, merged)
		tbl.Extra["low_freq_prefixes"] = strconv.Itoa(len(lowFreq))
		dbModel.Tables = append(dbModel.Tables, *tbl)
	}
	return dbModel, nil
}

// collectPrefix 对单个前缀做代表性键抽样（§5.4）。
func (c *collector) collectPrefix(ctx context.Context, client redis.UniversalClient, prefix string, st *PrefixStat) *model.Table {
	tbl := &model.Table{
		Name:     prefix,
		Type:     "key-prefix",
		RowCount: st.KeyCount,
		Extra:    map[string]string{},
		Columns:  []model.Column{},
	}
	// 主键类型（TypeDist 最高频）
	dominant := ""
	dominantN := int64(0)
	var typeParts []string
	for t, n := range st.TypeDist {
		typeParts = append(typeParts, fmt.Sprintf("%s(%d)", t, n))
		if n > dominantN {
			dominant = t
			dominantN = n
		}
	}
	sort.Strings(typeParts)
	tbl.Engine = dominant
	// 混合类型判断剔除 none（键在 SCAN 与 TYPE 统计之间被删除，TYPE 返回
	// none）：竞态删除不构成「多种键类型」，误标会污染注释语义
	realTypes := 0
	for t := range st.TypeDist {
		if t != "none" {
			realTypes++
		}
	}
	mixed := realTypes > 1
	if strings.HasPrefix(prefix, "其他") {
		// 低频合并表：名称已表达语义，注释避免重复前缀名
		if len(typeParts) > 0 {
			tbl.Comment = fmt.Sprintf("低频键聚合：类型 %s，共 %d 键", strings.Join(typeParts, "/"), st.KeyCount)
		} else {
			tbl.Comment = fmt.Sprintf("低频键聚合：共 %d 键（类型统计不可用）", st.KeyCount)
		}
	} else if len(typeParts) > 0 {
		tbl.Comment = fmt.Sprintf("Redis 键前缀 %s:*，类型 %s，共 %d 键", prefix, strings.Join(typeParts, "/"), st.KeyCount)
	} else {
		tbl.Comment = fmt.Sprintf("Redis 键前缀 %s:*，共 %d 键（类型统计不可用）", prefix, st.KeyCount)
	}
	// 混合类型前缀（如同前缀下 hash 与 string 并存）：字段是跨类型采样的
	// 并集，推断结果仅供参考，须显式标注防误读。写入 meta_line（blockquote
	// 说明行，不走标题的 trunc 100），标题截断不会丢安全提示
	if mixed {
		tbl.Extra[model.ExtraMetaLine] = "> ⚠️ 混合类型前缀：同前缀下存在多种键类型，字段推断仅供参考"
	}
	if st.MemBytes > 0 {
		tbl.SizeBytes = st.MemBytes
	}

	// 代表性键抽样推断字段
	byType := map[string][]string{}
	for _, key := range st.SampleKeys {
		t := "string"
		if v, ok := st.KeyTypes[key]; ok {
			t = v
		}
		byType[t] = append(byType[t], key)
	}
	totalSampled := 0
	for _, keys := range byType {
		totalSampled += len(keys)
	}

	fieldStats := map[string]*redisFieldStat{}
	keysWithNumeric := 0 // 至少含一个数字 field 的采样键数（覆盖率分母口径）
	for typ, keys := range byType {
		sample := keys
		if len(sample) > c.cfg.SampleSize {
			sample = sample[:c.cfg.SampleSize]
		}
		for _, key := range sample {
			fields, err := c.sampleKeyFields(ctx, client, key, typ)
			if err != nil {
				continue
			}
			hasNumeric := false
			for fname, ftype := range fields {
				fs := fieldStats[fname]
				if fs == nil {
					fs = &redisFieldStat{types: map[string]int64{}}
					fieldStats[fname] = fs
				}
				fs.count++
				fs.types[ftype]++
				if isNumericFieldName(fname) {
					hasNumeric = true
				}
			}
			if hasNumeric {
				keysWithNumeric++
			}
		}
	}

	names := make([]string, 0, len(fieldStats))
	for n := range fieldStats {
		names = append(names, n)
	}
	sort.Strings(names)
	// 数字 field（如 hash 里以业务 ID 做 field 的场景：每个键的 field 集合
	// 各不相同）逐个列出会把字典炸成几十行无信息量的行——归并为一行
	// numeric_field (union)。
	var numericNames []string
	var normalCols []model.Column
	for _, n := range names {
		if isNumericFieldName(n) {
			numericNames = append(numericNames, n)
			continue
		}
		normalCols = append(normalCols, buildRedisFieldCol(n, fieldStats[n], totalSampled))
	}
	sort.Strings(numericNames)
	if len(numericNames) > 0 {
		// 类型并集：全部数字 field 的类型分布合并（第一个 field 只能代表
		// 自己，如 field "1" 恒为时间戳而其余为 string 时会误判整组类型）
		union := map[string]int64{}
		for _, n := range numericNames {
			for t, c2 := range fieldStats[n].types {
				union[t] += c2
			}
		}
		show := numericNames
		if len(show) > 10 {
			show = show[:10]
		}
		var comment string
		if len(numericNames) <= 10 {
			// 示例放尾部（超出 trunc 120 时丢的是示例而非覆盖率）
			comment = fmt.Sprintf("数字 field 共 %d 个，归并展示，示例: %s；出现于 %d/%d 采样键",
				len(numericNames), strings.Join(show, ", "), keysWithNumeric, totalSampled)
		} else {
			comment = fmt.Sprintf("数字 field 共 %d 个（业务 ID 类，不逐一列出）；出现于 %d/%d 采样键",
				len(numericNames), keysWithNumeric, totalSampled)
		}
		tbl.Columns = append(tbl.Columns, model.Column{
			Name:     "numeric_field (union)",
			RawType:  buildRedisFieldRawType(union),
			DataType: "string",
			Nullable: true,
			Comment:  comment,
			Extra:    map[string]string{},
		})
	}
	tbl.Columns = append(tbl.Columns, normalCols...)
	// 空字段兜底：全部采样键 field 都推断不出（如空 stream/空 hash/大键占位）
	// 时给占位行，字典不出现空字段表
	if len(tbl.Columns) == 0 {
		tbl.Columns = append(tbl.Columns, model.Column{
			Name:     "（无字段信息）",
			RawType:  "—",
			Nullable: true,
			Comment:  "采样键均未推断出字段（空容器键、大键占位或采样失败）",
			Extra:    map[string]string{},
		})
	}
	return tbl
}

// isNumericFieldName field 名是否纯数字（业务 ID 做 field 的典型形态）。
func isNumericFieldName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

type redisFieldStat struct {
	count int64
	types map[string]int64
}

// buildRedisFieldCol 单个 field 的统计 → 字段列。
func buildRedisFieldCol(name string, fs *redisFieldStat, totalSampled int) model.Column {
	type sortedT []struct {
		name string
		n    int64
	}
	var st2 sortedT
	for t, c2 := range fs.types {
		st2 = append(st2, struct {
			name string
			n    int64
		}{t, c2})
	}
	sort.Slice(st2, func(i, j int) bool {
		if st2[i].n != st2[j].n {
			return st2[i].n > st2[j].n
		}
		return st2[i].name < st2[j].name
	})
	var typeStrs []string
	for _, t := range st2 {
		typeStrs = append(typeStrs, t.name)
	}
	cover := fs.count
	if totalSampled > 0 && int64(totalSampled) < fs.count {
		cover = int64(totalSampled)
	}
	return model.Column{
		Name:     name,
		RawType:  strings.Join(typeStrs, "|"),
		DataType: normalizeRedisType(typeStrs[0]),
		Nullable: int64(totalSampled) > 0 && cover < int64(totalSampled),
		Comment:  fmt.Sprintf("出现于 %d/%d 采样键", fs.count, totalSampled),
		Extra:    map[string]string{},
	}
}

// buildRedisFieldRawType 多个 field 的类型并集（降序）→ RawType。
func buildRedisFieldRawType(types map[string]int64) string {
	type sortedT []struct {
		name string
		n    int64
	}
	var st2 sortedT
	for t, c2 := range types {
		st2 = append(st2, struct {
			name string
			n    int64
		}{t, c2})
	}
	sort.Slice(st2, func(i, j int) bool {
		if st2[i].n != st2[j].n {
			return st2[i].n > st2[j].n
		}
		return st2[i].name < st2[j].name
	})
	var parts []string
	for _, t := range st2 {
		parts = append(parts, t.name)
	}
	return strings.Join(parts, "|")
}

func normalizeRedisType(t string) string {
	switch t {
	case "int", "int(unix_ts)":
		return "int"
	case "float":
		return "float"
	case "json":
		return "object"
	default:
		return "string"
	}
}

// sampleKeyMemLimit 非 string 类型键的内容拉取门槛：先 MEMORY USAGE 估算，
// 超阈值（单值上限 512MB，全量 HScan/LRange 会造成内存尖峰）只记录占位。
const sampleKeyMemLimit = 65536 // 64KB，与 string 分支口径一致

// sampleKeyFields 对单个键采样推断字段集合（§5.4）。
// fieldFieldLimit：容器内 field 取样上限，与「每前缀抽几个键」（sample_size）
// 解耦——真实键的 field 数与键分布无关（如 seaf 链式调用日志单键 22 个
// field，10 上限会漏采一半以上），固定 50 覆盖绝大多数业务 hash/stream，
// HSCAN 有界读开销可控。
const fieldSampleLimit = 50

func (c *collector) sampleKeyFields(ctx context.Context, client redis.UniversalClient, key, typ string) (map[string]string, error) {
	ctx2, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n := int64(fieldSampleLimit)
	fields := map[string]string{}
	if typ != "string" {
		// 内存保护：非 string 分支同样先估算键内存，超大键只记录类型占位
		//（hash/zset/set/list/stream 的单个 value 上限 512MB）
		if mem, err := client.Do(ctx2, "MEMORY", "USAGE", key).Int64(); err == nil && mem > sampleKeyMemLimit {
			fields["value"] = "binary/oversized"
			return fields, nil
		}
	}
	switch typ {
	case "hash":
		iter := client.HScan(ctx2, key, 0, "", n).Iterator()
		for iter.Next(ctx2) && len(fields) < int(n) {
			field := iter.Val()
			if !iter.Next(ctx2) {
				break
			}
			fields[field] = parseScalar(iter.Val())
		}
		if err := iter.Err(); err != nil {
			return nil, err
		}
	case "zset":
		res, err := client.ZRangeWithScores(ctx2, key, 0, n-1).Result()
		if err != nil {
			return nil, err
		}
		for _, z := range res {
			fields["member"] = parseScalar(z.Member.(string))
			fields["score"] = "double"
		}
	case "set":
		iter := client.SScan(ctx2, key, 0, "", n).Iterator()
		for iter.Next(ctx2) && len(fields) < int(n) {
			fields["member"] = parseScalar(iter.Val())
		}
		if err := iter.Err(); err != nil {
			return nil, err
		}
	case "list":
		res, err := client.LRange(ctx2, key, 0, n-1).Result()
		if err != nil {
			return nil, err
		}
		for _, e := range res {
			fields["element"] = parseScalar(e)
		}
	case "stream":
		res, err := client.XRangeN(ctx2, key, "-", "+", n).Result()
		if err != nil {
			return nil, err
		}
		for _, msg := range res {
			fields["id"] = "stream_id"
			for f, v := range msg.Values {
				fields[f] = parseScalar(fmt.Sprint(v))
			}
		}
	case "string":
		// 内存保护：先 MEMORY USAGE
		mem, err := client.Do(ctx2, "MEMORY", "USAGE", key).Int64()
		if err == nil && mem > 65536 {
			fields["value"] = "binary/oversized"
			return fields, nil
		}
		val, err := client.Get(ctx2, key).Result()
		if err != nil {
			return nil, err
		}
		fields["value"] = parseScalar(val)
	}
	return fields, nil
}

// parseScalar 字符串值 → 标量类型推断（int/float/json/date/binary/string）。
func parseScalar(s string) string {
	if s == "" {
		return "string"
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		// unix 时间戳区间特例（§5.4）
		if n >= 1_000_000_000 && n <= 20_000_000_000 {
			return "int(unix_ts)"
		}
		return "int"
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return "float"
	}
	trimmed := strings.TrimSpace(s)
	if (strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}")) ||
		(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
		return "json"
	}
	if looksLikeDate(trimmed) {
		return "date"
	}
	return "string"
}

func looksLikeDate(s string) bool {
	// 简单匹配 YYYY-MM-DD... 形态
	if len(s) < 10 {
		return false
	}
	for i, r := range s[:10] {
		if i == 4 || i == 7 {
			if r != '-' {
				return false
			}
		} else if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// runCluster cluster 模式：ForEachMaster 逐分片 SCAN（§5.6）。
func (c *collector) runCluster(ctx context.Context, report func(scope string, err error)) []model.Database {
	client, err := c.newClient(0)
	if err != nil {
		report("", err)
		return nil
	}
	defer client.Close()
	cc, ok := client.(*redis.ClusterClient)
	if !ok {
		report("", fmt.Errorf("cluster mode but not a cluster client"))
		return nil
	}

	ctx2, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	agg := newPrefixAgg()
	match := c.cfg.ScanMatch
	if match == "" {
		match = "*"
	}
	opts := ScanOptions{
		Match: match, Count: c.cfg.ScanCount, Sep: c.cfg.Separator, Depth: c.cfg.PrefixDepth,
		IncludeRegexes: c.cfg.IncludeRegexes, ExcludeRegexes: c.cfg.ExcludeRegexes,
	}
	// §5.6：SCAN 中途失败保留已聚合统计，标记 incomplete 继续输出（不整源失败）
	// ForEachMaster 为每个 master 起独立 goroutine 并发回调，共享 append 必须
	// 加锁（否则多分片同时 SCAN 失败时丢错误条目甚至并发写崩溃）
	var scanErrs []error
	var scanErrMu sync.Mutex
	err = cc.ForEachMaster(ctx2, func(ctx context.Context, master *redis.Client) error {
		shardID := master.Options().Addr
		if serr := scanAndAggregate(ctx, master, opts, agg.ForShard(shardID, opts)); serr != nil {
			scanErrMu.Lock()
			scanErrs = append(scanErrs, fmt.Errorf("shard %s: %w", shardID, serr))
			scanErrMu.Unlock()
		}
		return nil
	})
	incomplete := ""
	if err != nil && ctx2.Err() != nil {
		// 全局超时/取消：整源失败路径（nil + report("")）
		report("", fmt.Errorf("cluster scan: %w", err))
		return nil
	}
	if err != nil || len(scanErrs) > 0 {
		var all []error
		all = append(all, scanErrs...)
		if err != nil {
			all = append(all, err)
		}
		incomplete = fmt.Sprintf("cluster scan 中断，统计不完整: %v", all)
		for _, e := range all {
			report("database=cluster", e)
		}
	}
	// TYPE 统计（§5.4）：按分片进行——每个 master 只 TYPE 本分片扫描到的
	// 样本键，避免跨分片键返回 none 污染 KeyTypes/TypeDist；ForEachMaster
	// 并发回调，各分片只写自己的 ShardAgg.stats（无共享 map，无并发写竞争）
	err = cc.ForEachMaster(ctx2, func(ctx context.Context, master *redis.Client) error {
		shardID := master.Options().Addr
		if shard, ok := agg.shardView(shardID); ok {
			c.populateTypes(ctx, master, shard.stats)
		}
		return nil
	})
	if err != nil && ctx2.Err() == nil {
		report("database=cluster", fmt.Errorf("cluster type stats: %w", err))
		if incomplete != "" {
			incomplete += "；"
		}
		incomplete += fmt.Sprintf("type 统计部分失败: %v", err)
	}
	stats := agg.Merge()

	dbModel := &model.Database{
		Source: c.name,
		Type:   "redis",
		Name:   "cluster",
		Extra:  map[string]string{model.ExtraEndpoint: c.endpoint},
	}
	if incomplete != "" {
		dbModel.Extra["incomplete"] = incomplete
	}
	// 库级信息：分片数（agg.shards 即 SCAN 阶段的各 master 分片视图）
	dbModel.Extra[model.ExtraClusterNodes] = fmt.Sprintf("%d masters", len(agg.shards))
	dbModel.Extra[model.ExtraUnit] = "个前缀"

	// §5.6：库级 INFO memory 对每个 master 执行后求和；失败静默跳过（降级策略）
	// ForEachMaster 为每个 master 起独立 goroutine 并发回调（同 scanErrs 段），
	// 累加必须原子，否则多分片并发时丢数据/数据竞争
	var memTotal atomic.Int64
	err = cc.ForEachMaster(ctx2, func(ctx context.Context, master *redis.Client) error {
		if info, err := master.Info(ctx, "memory").Result(); err == nil {
			for _, line := range strings.Split(info, "\n") {
				if strings.HasPrefix(line, "used_memory:") {
					if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "used_memory:")), 10, 64); err == nil {
						memTotal.Add(n)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		c.log.Warn("cluster INFO memory 部分失败", "err", err)
	}
	if v := memTotal.Load(); v > 0 {
		dbModel.Extra["used_memory"] = strconv.FormatInt(v, 10)
	}

	// 前缀 → 逻辑表；单键前缀合并进「其他（低频键）」表（与 standalone 路径同口径）
	prefixes := make([]string, 0, len(stats))
	var lowFreq []string
	for p := range stats {
		if stats[p].KeyCount < 2 {
			lowFreq = append(lowFreq, p)
		} else {
			prefixes = append(prefixes, p)
		}
	}
	sort.Strings(prefixes)
	sort.Strings(lowFreq)
	for _, p := range prefixes {
		st := stats[p]
		tbl := c.collectPrefix(ctx2, client, p, st)
		dbModel.Tables = append(dbModel.Tables, *tbl)
	}
	if len(lowFreq) > 0 {
		merged := &PrefixStat{Prefix: "其他（低频键，每键唯一或仅出现一次）",
			TypeDist: map[string]int64{}, KeyTypes: map[string]string{}}
		var mergedKeys []string
		for _, p := range lowFreq {
			st := stats[p]
			merged.KeyCount += st.KeyCount
			merged.MemBytes += st.MemBytes
			for t, n := range st.TypeDist {
				merged.TypeDist[t] += n
			}
			mergedKeys = append(mergedKeys, st.SampleKeys...)
		}
		const maxMergedSamples = 200
		if len(mergedKeys) > maxMergedSamples {
			mergedKeys = mergedKeys[:maxMergedSamples]
		}
		merged.SampleKeys = mergedKeys
		tbl := c.collectPrefix(ctx2, client, merged.Prefix, merged)
		tbl.Extra["low_freq_prefixes"] = strconv.Itoa(len(lowFreq))
		dbModel.Tables = append(dbModel.Tables, *tbl)
	}
	return []model.Database{*dbModel}
}

// --- SCAN 聚合（§5.3） ---

// ScanOptions SCAN 参数。
type ScanOptions struct {
	Match string
	Count int
	Sep   string
	Depth int
	// 前缀过滤正则（客户端侧，§7.1）
	IncludeRegexes []*regexp.Regexp
	ExcludeRegexes []*regexp.Regexp
}

// PrefixStat 单前缀统计。
type PrefixStat struct {
	Prefix     string
	KeyCount   int64
	TypeDist   map[string]int64
	MemBytes   int64
	SampleKeys []string
	KeyTypes   map[string]string
}

// ShardAgg 分片写视图。
type ShardAgg struct {
	stats map[string]*PrefixStat
	opts  ScanOptions
}

// matchPrefixes 前缀过滤：include 非空为白名单（命中其一才保留），再过 exclude。
func matchPrefixes(include, exclude []*regexp.Regexp, key string) bool {
	if len(include) > 0 {
		hit := false
		for _, re := range include {
			if re.MatchString(key) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	for _, re := range exclude {
		if re.MatchString(key) {
			return false
		}
	}
	return true
}

func (s *ShardAgg) Add(key string) {
	// 客户端侧前缀过滤（§7.1：SCAN MATCH 服务端过滤之上的正则过滤）
	if !matchPrefixes(s.opts.IncludeRegexes, s.opts.ExcludeRegexes, key) {
		return
	}
	prefix := keyPrefix(key, s.opts.Sep, s.opts.Depth)
	st := s.stats[prefix]
	if st == nil {
		st = &PrefixStat{Prefix: prefix, TypeDist: map[string]int64{}, KeyTypes: map[string]string{}}
		s.stats[prefix] = st
	}
	st.KeyCount++
	if len(st.SampleKeys) < 64 { // 每前缀最多保留 64 个候选样本
		st.SampleKeys = append(st.SampleKeys, key)
	}
}

// PrefixAgg 聚合器。
type PrefixAgg struct {
	mu     sync.Mutex
	shards map[string]*ShardAgg
}

func newPrefixAgg() *PrefixAgg {
	return &PrefixAgg{shards: map[string]*ShardAgg{}}
}

// ForShard 返回分片写视图；opts 必填（SCAN 参数与前缀过滤随分片下发）。
func (a *PrefixAgg) ForShard(shardID string, opts ScanOptions) *ShardAgg {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.shards[shardID]; ok {
		return s
	}
	s := &ShardAgg{stats: map[string]*PrefixStat{}, opts: opts}
	a.shards[shardID] = s
	return s
}

// shardView 按 shardID 读取已注册的分片写视图（cluster 模式下每个
// master 只 TYPE 本分片的样本键，避免跨分片键拿到 none 污染统计）。
func (a *PrefixAgg) shardView(shardID string) (*ShardAgg, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.shards[shardID]
	return s, ok
}

// Merge 按前缀合并各分片统计。
func (a *PrefixAgg) Merge() map[string]*PrefixStat {
	out := map[string]*PrefixStat{}
	for _, shard := range a.shards {
		for p, st := range shard.stats {
			dst, ok := out[p]
			if !ok {
				cp := *st
				cp.SampleKeys = append([]string(nil), st.SampleKeys...)
				cp.TypeDist = map[string]int64{}
				for t, n := range st.TypeDist {
					cp.TypeDist[t] = n
				}
				cp.KeyTypes = map[string]string{}
				for k, v := range st.KeyTypes {
					cp.KeyTypes[k] = v
				}
				out[p] = &cp
				continue
			}
			dst.KeyCount += st.KeyCount
			for t, n := range st.TypeDist {
				dst.TypeDist[t] += n
			}
			dst.MemBytes += st.MemBytes
			dst.SampleKeys = append(dst.SampleKeys, st.SampleKeys...)
			// KeyTypes 以先到为准去重合并（同名键跨分片类型一致）
			for k, v := range st.KeyTypes {
				if _, ok := dst.KeyTypes[k]; !ok {
					dst.KeyTypes[k] = v
				}
			}
		}
	}
	return out
}

// scanAndAggregate SCAN 并聚合（单 client / 单节点版，§5.3）。
func scanAndAggregate(ctx context.Context, rdb redis.Cmdable, opts ScanOptions, agg *ShardAgg) error {
	iter := rdb.Scan(ctx, 0, opts.Match, int64(opts.Count)).Iterator()
	for iter.Next(ctx) {
		agg.Add(iter.Val())
	}
	return iter.Err()
}

// keyPrefix 提取逻辑表前缀（§5.2）。
func keyPrefix(key, sep string, depth int) string {
	parts := strings.SplitN(key, sep, depth+1)
	if len(parts) <= depth {
		return key
	}
	return strings.Join(parts[:depth], sep)
}

// populateTypes TYPE 统计（对样本键批量 TYPE）。
func (c *collector) populateTypes(ctx context.Context, client redis.UniversalClient, stats map[string]*PrefixStat) {
	// 收集所有样本键
	var all []string
	keyPrefixMap := map[string]string{}
	for _, st := range stats {
		for _, k := range st.SampleKeys {
			all = append(all, k)
			keyPrefixMap[k] = st.Prefix
		}
	}
	// pipeline 批量 TYPE（每批 32，§5.4）
	for i := 0; i < len(all); i += 32 {
		end := i + 32
		if end > len(all) {
			end = len(all)
		}
		batch := all[i:end]
		pipe := client.Pipeline()
		cmds := make([]*redis.StatusCmd, len(batch))
		for j, k := range batch {
			cmds[j] = pipe.Type(ctx, k)
		}
		// Exec 出错（如 cluster 下个别键 MOVED）不整批跳过：逐命令
		// Result() 判空已能正确区分成功/失败命令
		_, _ = pipe.Exec(ctx)
		for j, cmd := range cmds {
			if t, err := cmd.Result(); err == nil {
				prefix := keyPrefixMap[batch[j]]
				if st, ok := stats[prefix]; ok {
					st.TypeDist[t]++
					st.KeyTypes[batch[j]] = t
				}
			}
		}
	}
}
