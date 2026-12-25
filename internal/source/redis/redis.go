// Package redis 实现 Redis 元数据采集（SCAN 键前缀聚类 + 代表性键抽样推断）。
package redis

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
)

// RedisConfig 采集配置（从 config.DataSource + 全局 redis.* 装配）。
type RedisConfig struct {
	Mode            string
	Addrs           []string
	MasterName      string
	Username        string
	Password        string
	DB              int // -1 = 所有 db index
	SentinelUsername string
	SentinelPassword string
	ScanMatch       string
	IncludePrefixes []string
	ExcludePrefixes []string
	Separator       string
	PrefixDepth     int
	SampleSize      int
	ScanCount       int
	FullStats       bool
	ShowSampleValue bool
	TLSConfig       *tls.Config
}

type collector struct {
	name string
	cfg  RedisConfig
	log  *slog.Logger
	endpoint string
}

func init() {
	source.Register("redis", func(ctx context.Context, cfg config.DataSource) (source.DataSource, error) {
		return newCollector(ctx, cfg, nil), nil
	})
}

// SetDefaults 由 cmd 层装配 RedisConfig。
func SetDefaults(cfg config.DataSource, defs config.RedisDefaults) config.DataSource {
	// 填充逻辑在 NewRedisConfig 中，保持 DataSource 原样
	return cfg
}

// NewRedisConfig 从 DataSource + 全局默认装配 RedisConfig（§5.1）。
func NewRedisConfig(cfg config.DataSource, defs config.RedisDefaults) RedisConfig {
	rc := RedisConfig{
		Mode:            cfg.Mode,
		MasterName:      cfg.MasterName,
		Username:        cfg.User,
		Password:        cfg.Password,
		DB:              cfg.DB,
		SentinelUsername: cfg.SentinelUsername,
		SentinelPassword: cfg.SentinelPassword,
		ScanMatch:       cfg.ScanMatch,
		IncludePrefixes: cfg.IncludePrefixes,
		ExcludePrefixes: cfg.ExcludePrefixes,
		Separator:       defs.KeySeparator,
		PrefixDepth:     defs.PrefixDepth,
		SampleSize:      defs.SampleSize,
		ScanCount:       defs.ScanCount,
		FullStats:       defs.FullStats,
		ShowSampleValue: defs.ShowSampleValue,
	}
	if cfg.Port != 0 {
		rc.Addrs = []string{fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)}
	}
	if len(cfg.Addrs) > 0 {
		rc.Addrs = cfg.Addrs
	}
	if rc.Mode == "" {
		rc.Mode = "standalone"
	}
	if cfg.URL != "" {
		parseRedisURL(cfg.URL, &rc)
	}
	// TLS：rediss:// scheme 或显式 tls:true
	if cfg.TLS != nil && *cfg.TLS && rc.TLSConfig == nil {
		rc.TLSConfig = &tls.Config{}
	}
	return rc
}

// parseRedisURL 解析通用 redis:// URL（§7.1 参数映射）。
func parseRedisURL(raw string, rc *RedisConfig) {
	s := raw
	tlsScheme := strings.HasPrefix(s, "rediss://")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "rediss://"), "redis://")
	if tlsScheme {
		rc.TLSConfig = &tls.Config{}
	}
	// creds
	if at := strings.IndexByte(s, '@'); at >= 0 {
		creds := s[:at]
		s = s[at+1:]
		if colon := strings.IndexByte(creds, ':'); colon >= 0 {
			rc.Username = creds[:colon]
			rc.Password = creds[colon+1:]
		} else {
			rc.Password = creds
		}
	}
	// query（先于 path 提取：query 在整串末尾）
	if q := strings.IndexByte(s, '?'); q >= 0 {
		query := s[q+1:]
		s = s[:q]
		for _, kv := range strings.Split(query, "&") {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				continue
			}
			switch parts[0] {
			case "mode":
				rc.Mode = parts[1]
			case "master":
				rc.MasterName = parts[1]
			case "addrs":
				rc.Addrs = strings.Split(parts[1], ",")
			}
		}
	}
	// path -> db
	if slash := strings.IndexByte(s, '/'); slash >= 0 {
		path := s[slash+1:]
		s = s[:slash]
		if path != "" {
			if db, err := strconv.Atoi(path); err == nil {
				rc.DB = db
			}
		}
	}
	if s != "" && len(rc.Addrs) == 0 {
		rc.Addrs = []string{s}
	}
}

func newCollector(ctx context.Context, cfg config.DataSource, log *slog.Logger) *collector {
	if log == nil {
		log = slog.Default()
	}
	rc := NewRedisConfig(cfg, config.RedisDefaults{})
	endpoint := ""
	if len(rc.Addrs) > 0 {
		endpoint = rc.Addrs[0]
	}
	return &collector{name: cfg.Name, cfg: rc, log: log, endpoint: endpoint}
}

// SetRedisDefaults 供 cmd 层注入完整默认值的构造入口。
func NewCollectorWithDefaults(ctx context.Context, cfg config.DataSource, defs config.RedisDefaults, log *slog.Logger) *collector {
	if log == nil {
		log = slog.Default()
	}
	rc := NewRedisConfig(cfg, defs)
	endpoint := ""
	if len(rc.Addrs) > 0 {
		endpoint = rc.Addrs[0]
	}
	return &collector{name: cfg.Name, cfg: rc, log: log, endpoint: endpoint}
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
	dbIdx := c.discoverDBs(ctx, client, report)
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
		out = append(out, *dbModel)
	}
	return out
}

// discoverDBs 探测 db 列表：db>=0 用单值；-1 用 CONFIG GET databases（缺权限回退 16）。
func (c *collector) discoverDBs(ctx context.Context, client redis.UniversalClient, report func(scope string, err error)) []int {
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
		report("", fmt.Errorf("CONFIG GET databases 不可用，db 上限回退 16: %v", err))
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
	opts := ScanOptions{Match: match, Count: c.cfg.ScanCount, Sep: c.cfg.Separator, Depth: c.cfg.PrefixDepth}
	if err := scanAndAggregate(ctx2, client, opts, agg.ForShard(fmt.Sprintf("db%d", dbIdx))); err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}
	stats := agg.Merge()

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

	// 前缀 → 逻辑表
	prefixes := make([]string, 0, len(stats))
	for p := range stats {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	for _, p := range prefixes {
		st := stats[p]
		tbl := c.collectPrefix(ctx2, client, p, st)
		dbModel.Tables = append(dbModel.Tables, *tbl)
	}
	return dbModel, nil
}

// collectPrefix 对单个前缀做代表性键抽样（§5.4）。
func (c *collector) collectPrefix(ctx context.Context, client redis.UniversalClient, prefix string, st *PrefixStat) *model.Table {
	tbl := &model.Table{
		Name:    prefix,
		Type:    "key-prefix",
		RowCount: st.KeyCount,
		Extra:   map[string]string{},
		Columns: []model.Column{},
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
	tbl.Comment = fmt.Sprintf("Redis 键前缀 %s:*，类型 %s，共 %d 键", prefix, strings.Join(typeParts, "/"), st.KeyCount)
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
			for fname, ftype := range fields {
				fs := fieldStats[fname]
				if fs == nil {
					fs = &redisFieldStat{types: map[string]int64{}}
					fieldStats[fname] = fs
				}
				fs.count++
				fs.types[ftype]++
			}
		}
	}

	names := make([]string, 0, len(fieldStats))
	for n := range fieldStats {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fs := fieldStats[n]
		// 排序类型（按出现次数降序）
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
		comment := fmt.Sprintf("出现于 %d/%d 采样键", fs.count, totalSampled)
		tbl.Columns = append(tbl.Columns, model.Column{
			Name:     n,
			RawType:  strings.Join(typeStrs, "|"),
			DataType: normalizeRedisType(typeStrs[0]),
			Nullable: int64(totalSampled) > 0 && cover < int64(totalSampled),
			Comment:  comment,
			Extra:    map[string]string{},
		})
	}
	return tbl
}

type redisFieldStat struct {
	count int64
	types map[string]int64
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

// sampleKeyFields 对单个键采样推断字段集合（§5.4）。
func (c *collector) sampleKeyFields(ctx context.Context, client redis.UniversalClient, key, typ string) (map[string]string, error) {
	ctx2, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	n := int64(c.cfg.SampleSize)
	fields := map[string]string{}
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
	opts := ScanOptions{Match: match, Count: c.cfg.ScanCount, Sep: c.cfg.Separator, Depth: c.cfg.PrefixDepth}
	err = cc.ForEachMaster(ctx2, func(ctx context.Context, master *redis.Client) error {
		shardID := master.Options().Addr
		return scanAndAggregate(ctx, master, opts, agg.ForShard(shardID))
	})
	if err != nil {
		report("", fmt.Errorf("cluster scan: %w", err))
		return nil
	}
	stats := agg.Merge()

	dbModel := &model.Database{
		Source: c.name,
		Type:   "redis",
		Name:   "cluster",
		Extra:  map[string]string{model.ExtraEndpoint: c.endpoint},
	}
	// 库级信息：分片数
	shards := map[string]bool{}
	for _, st := range stats {
		for _, k := range st.SampleKeys {
			_ = k
		}
	}
	for sid := range agg.shards {
		shards[sid] = true
	}
	dbModel.Extra[model.ExtraClusterNodes] = fmt.Sprintf("%d masters", len(shards))

	prefixes := make([]string, 0, len(stats))
	for p := range stats {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	for _, p := range prefixes {
		st := stats[p]
		tbl := c.collectPrefix(ctx2, client, p, st)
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
	keys  map[string]struct{}
	stats map[string]*PrefixStat
	opts  ScanOptions
}

func (s *ShardAgg) Add(key string) {
	if _, dup := s.keys[key]; dup {
		return
	}
	s.keys[key] = struct{}{}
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
	opts   ScanOptions
}

func newPrefixAgg() *PrefixAgg {
	return &PrefixAgg{shards: map[string]*ShardAgg{}}
}

func (a *PrefixAgg) ForShard(shardID string, opts ...ScanOptions) *ShardAgg {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.shards[shardID]; ok {
		return s
	}
	o := ScanOptions{Match: "*", Count: 500, Sep: ":", Depth: 1}
	if len(opts) > 0 {
		o = opts[0]
	}
	s := &ShardAgg{keys: map[string]struct{}{}, stats: map[string]*PrefixStat{}, opts: o}
	a.shards[shardID] = s
	return s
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
				out[p] = &cp
				continue
			}
			dst.KeyCount += st.KeyCount
			for t, n := range st.TypeDist {
				dst.TypeDist[t] += n
			}
			dst.MemBytes += st.MemBytes
			dst.SampleKeys = append(dst.SampleKeys, st.SampleKeys...)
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
		if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
			continue
		}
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
