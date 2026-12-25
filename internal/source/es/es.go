// Package es 实现 Elasticsearch 7.16 元数据采集（v7 客户端）。
package es

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elastic/go-elasticsearch/v7"
	"github.com/elastic/go-elasticsearch/v7/esapi"

	"datadict/internal/collect"
	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
	"datadict/internal/tlsutil"
)

type collector struct {
	name string
	cfg  config.DataSource
	defs config.EsDefaults
	log  *slog.Logger

	client   *elasticsearch.Client
	endpoint string
	// include/exclude_indices 已编译正则（构造期编译，非法正则让工厂失败，
	// 与 filter.Compile 口径一致；避免非法正则被静默跳过导致过滤失效）
	incRe, excRe []*regexp.Regexp
}

func init() {
	source.Register("es", func(ctx context.Context, cfg config.DataSource, defs *config.Config) (source.DataSource, error) {
		d := config.EsDefaults{}
		if defs != nil {
			d = defs.ES
		}
		return newCollector(ctx, cfg, d, nil)
	})
}

// newCollector 构造 ES 采集器；include/exclude_indices 中的非法正则在此报错
// （source.New 失败 → report("") 整源失败，配置错误不被静默掩盖）。
func newCollector(ctx context.Context, cfg config.DataSource, defs config.EsDefaults, log *slog.Logger) (*collector, error) {
	if log == nil {
		log = slog.Default()
	}
	endpoint := ""
	if len(cfg.Addresses) > 0 {
		endpoint = strings.TrimPrefix(strings.TrimPrefix(cfg.Addresses[0], "https://"), "http://")
	}
	c := &collector{name: cfg.Name, cfg: cfg, defs: defs, log: log, endpoint: endpoint}
	// §7.1：insecure_skip_verify=true 跳过证书校验属安全相关配置，须输出
	// warning 日志供用户与审计方知悉（中间人风险已引入）
	if cfg.InsecureSkipVerify {
		log.Warn("insecure_skip_verify=true：TLS 证书校验将被跳过（存在中间人风险）", "source", cfg.Name, "type", "es")
	}
	var err error
	if c.incRe, err = compileRegexes(cfg.IncludeIndices); err != nil {
		return nil, fmt.Errorf("es 数据源 %s: include_indices: %w", cfg.Name, err)
	}
	if c.excRe, err = compileRegexes(cfg.ExcludeIndices); err != nil {
		return nil, fmt.Errorf("es 数据源 %s: exclude_indices: %w", cfg.Name, err)
	}
	return c, nil
}

// compileRegexes 编译正则列表；非法正则返回错误（不静默跳过）。
func compileRegexes(patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("正则 %q 非法: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// 注：es 不走 cmd 层预填默认值，默认值在工厂/newCollector 装配时读取
// （与 mysql/mongo 的 cmd 层 SetDefaults 预填机制不同）。

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "es" }

// Close 释放底层资源（go-elasticsearch 客户端基于 http.Client，无长驻
// goroutine，此处无操作，接口一致性保留）。
func (c *collector) Close() error { return nil }

func (c *collector) connect(ctx context.Context) (*elasticsearch.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	tlsCfg := &tls.Config{InsecureSkipVerify: c.cfg.InsecureSkipVerify}
	caCert, err := tlsutil.CACertBytes(c.cfg.CACert)
	if err != nil {
		return nil, fmt.Errorf("read ca_cert: %w", err)
	}
	esCfg := elasticsearch.Config{
		Addresses:         c.cfg.Addresses,
		Username:          c.cfg.User,
		Password:          c.cfg.Password,
		APIKey:            c.cfg.APIKey,
		CACert:            caCert,
		RetryOnStatus:     []int{502, 503, 504, 429},
		MaxRetries:        3,
		DisableMetaHeader: false,
	}
	if tlsCfg.InsecureSkipVerify || caCert != nil {
		esCfg.Transport = &http.Transport{TLSClientConfig: tlsCfg}
	}
	client, err := elasticsearch.NewClient(esCfg)
	if err != nil {
		return nil, fmt.Errorf("es client: %w", err)
	}
	c.client = client
	return client, nil
}

func (c *collector) Ping(ctx context.Context) error {
	client, err := c.connect(ctx)
	if err != nil {
		return err
	}
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := client.Ping(client.Ping.WithContext(ctx2))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.IsError() {
		return fmt.Errorf("es ping: %s", res.Status())
	}
	return nil
}

func (c *collector) do(ctx context.Context, req esapi.Request) ([]byte, error) {
	timeout := time.Duration(c.defs.RequestTimeout) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := req.Do(ctx2, c.client)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.IsError() {
		// 结构化状态码错误：连接重试判定（collect.isRetryableConnErr）按
		// 整数比较 502/503/504，避免对错误文本做子串匹配误判
		return nil, &collect.HTTPStatusError{Code: res.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	return body, nil
}

func (c *collector) Run(ctx context.Context, f *filter.Filter, report func(scope string, err error)) []model.Database {
	client, err := c.connect(ctx)
	if err != nil {
		report("", err)
		return nil
	}

	// (1) 索引清单（§6.3）
	catBody, err := c.do(ctx, esapi.CatIndicesRequest{
		Format: "json",
		Bytes:  "b",
		S:      []string{"index"},
		H:      []string{"index", "health", "status", "pri", "rep", "docs.count", "store.size", "pri.store.size", "creation.date.string"},
	})
	if err != nil {
		report("", fmt.Errorf("_cat/indices: %w", err))
		return nil
	}
	var indices []catIndex
	if err := json.Unmarshal(catBody, &indices); err != nil {
		report("", fmt.Errorf("parse _cat/indices: %w", err))
		return nil
	}

	// (2) 别名
	aliasMap := c.fetchAliases(ctx, report)

	// (3) 过滤（§6.2：专属正则 + 系统索引排除）
	var targets []catIndex
	for _, idx := range indices {
		if idx.Status == "close" {
			continue
		}
		if !c.defs.IncludeSystem && strings.HasPrefix(idx.Index, ".") {
			continue
		}
		if !matchIndices(c.incRe, c.excRe, idx.Index) {
			continue
		}
		targets = append(targets, idx)
	}

	// (4) 分组（§6.2 grouping）
	dbs := c.group(ctx, client, targets, aliasMap, report)

	// (5) 逐索引并发拉取 mapping/settings
	workers := c.defs.Concurrency
	if workers <= 0 {
		workers = 8
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	for di := range dbs {
		dbName := dbs[di].Name
		for i := range dbs[di].Tables {
			wg.Add(1)
			go func(db *model.Database, dbName string, i int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					// 总超时触发时被跳过的索引在采集报告可追溯（§2.6）
					report(fmt.Sprintf("database=%s/table=%s", dbName, db.Tables[i].Name), ctx.Err())
					// §2.6 错误隔离第 3 级：文档中输出占位标注——空字段表无标注
					// 会让读者把超时截断的索引误读为「无字段的空索引」
					tbl := &db.Tables[i]
					tbl.Comment = "采集失败：总超时中断"
					delete(tbl.Extra, model.ExtraFooterLine)
					tbl.Columns = []model.Column{}
					return
				}
				tbl := &db.Tables[i]
				if err := c.collectIndex(ctx, tbl); err != nil {
					// scope 按 "database=x/table=y" 约定带上库名（source.go）
					report(fmt.Sprintf("database=%s/table=%s", dbName, tbl.Name), err)
					// §2.6 错误隔离：索引仍在文档中，但须标注采集失败——
					// 空字段表无标注会让读者误以为该索引没有 mapping 字段
					tbl.Comment = "采集失败：" + sanitizeErr(err)
					delete(tbl.Extra, model.ExtraFooterLine)
					tbl.Columns = []model.Column{}
				} else if ctx.Err() != nil {
					// collectIndex 内部吞掉了 ctx 取消（settings 拉取失败静默），
					// 中断对象的缺席需在采集报告可追溯（§2.6）
					report(fmt.Sprintf("database=%s/table=%s", dbName, tbl.Name), ctx.Err())
				}
			}(&dbs[di], dbName, i)
		}
	}
	wg.Wait()

	return dbs
}

// catIndex _cat/indices 一行。
type catIndex struct {
	Index        string `json:"index"`
	Health       string `json:"health"`
	Status       string `json:"status"`
	Pri          string `json:"pri"`
	Rep          string `json:"rep"`
	DocsCount    string `json:"docs.count"`
	StoreSize    string `json:"store.size"`
	PriStoreSize string `json:"pri.store.size"`
	CreationDate string `json:"creation.date.string"`
}

// matchIndices 索引过滤：include 非空为白名单（命中其一才保留），再过 exclude。
func matchIndices(include, exclude []*regexp.Regexp, name string) bool {
	if len(include) > 0 {
		if !matchAnyRe(include, name) {
			return false
		}
		return !matchAnyRe(exclude, name)
	}
	return !matchAnyRe(exclude, name)
}

// matchAnyRe 使用预编译正则匹配（构造期已编译，非法正则已在工厂报错）。
func matchAnyRe(patterns []*regexp.Regexp, s string) bool {
	for _, re := range patterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func (c *collector) fetchAliases(ctx context.Context, report func(scope string, err error)) map[string][]string {
	body, err := c.do(ctx, esapi.CatAliasesRequest{Format: "json", H: []string{"alias", "index", "is_write_index"}})
	if err != nil {
		// 降级可见性按 grouping 区分（§2.6）：alias 分组下别名决定分组结构，
		// 缺失须入 ErrList；grouping=none/prefix 下别名仅是文档补充列，缺失属
		// 轻量降级——入 ErrList 会把完全成功的采集记成 partial、把退出码误抬
		// 为 1（与 redis CONFIG GET databases 不可用只 Warn 的口径一致）
		if c.defs.Grouping == "alias" {
			report("database=aliases", fmt.Errorf("_cat/aliases 不可用，alias 分组降级为集群名: %w", err))
		} else {
			c.log.Warn("_cat/aliases 不可用，别名信息缺失（不影响分组）", "err", err)
		}
		return nil
	}
	var entries []struct {
		Alias        string `json:"alias"`
		Index        string `json:"index"`
		IsWriteIndex string `json:"is_write_index"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		if c.defs.Grouping == "alias" {
			report("database=aliases", fmt.Errorf("parse _cat/aliases，alias 分组降级为集群名: %w", err))
		} else {
			c.log.Warn("parse _cat/aliases 失败，别名信息缺失（不影响分组）", "err", err)
		}
		return nil
	}
	out := map[string][]string{}
	for _, e := range entries {
		out[e.Index] = append(out[e.Index], e.Alias)
	}
	// 别名列表排序：grouping=alias 时 dbName 取列表首元素，不排序则归属
	// 哪个「库」取决于服务端返回顺序，两次运行产物可能不同（§2.5 可 diff）
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// group 按分组策略把索引归到 Database（§6.2）。
func (c *collector) group(ctx context.Context, client *elasticsearch.Client, indices []catIndex, aliasMap map[string][]string, report func(scope string, err error)) []model.Database {

	db := &model.Database{
		Source: c.name,
		Type:   "es",
		Name:   "cluster",
		Extra:  map[string]string{model.ExtraEndpoint: c.endpoint, model.ExtraUnit: "个索引"},
	}
	grouped := map[string]*model.Database{db.Name: db}

	// 集群信息
	if body, err := c.do(ctx, esapi.InfoRequest{}); err == nil {
		var info struct {
			ClusterName string `json:"cluster_name"`
			Version     struct {
				Number string `json:"number"`
			} `json:"version"`
			Tagline string `json:"tagline"`
		}
		if json.Unmarshal(body, &info) == nil {
			if c.defs.Grouping == "none" {
				// 改名后删除旧键，避免同一 *Database 以两个键出现（重复渲染 + 并发写竞争）
				delete(grouped, "cluster")
				db.Name = info.ClusterName
				grouped[db.Name] = db
			}
			db.Comment = info.Tagline
			db.Extra["es_version"] = info.Version.Number
		}
	}

	for _, idx := range indices {
		name := idx.Index
		// 分组策略
		dbName := db.Name
		switch c.defs.Grouping {
		case "prefix":
			if i := strings.IndexByte(name, '-'); i > 0 {
				dbName = name[:i]
			}
		case "alias":
			if aliases, ok := aliasMap[name]; ok && len(aliases) > 0 {
				dbName = aliases[0]
			}
		}
		// get-or-create：同名的 Database 复用同一对象，避免逐索引覆盖
		// 导致每个分组只剩最后一个索引（grouping=none 时只剩 1 个索引）
		dbModel := groupDB(grouped, dbName, c.name, c.endpoint)
		tbl := model.Table{
			Name:    name,
			Type:    "index",
			Extra:   map[string]string{model.ExtraEndpoint: c.endpoint},
			Columns: []model.Column{},
			Indexes: []model.Index{},
		}
		if n, err := strconv.ParseInt(idx.DocsCount, 10, 64); err == nil {
			tbl.RowCount = n
			tbl.RowCountExact = true
		} else {
			tbl.RowCount = -1
		}
		if n, err := strconv.ParseInt(idx.PriStoreSize, 10, 64); err == nil {
			tbl.SizeBytes = n
		}
		tbl.Extra["health"] = idx.Health
		tbl.Extra["status"] = idx.Status
		tbl.Extra["shards"] = idx.Pri
		tbl.Extra["replicas"] = idx.Rep
		if aliases, ok := aliasMap[name]; ok && len(aliases) > 0 {
			sort.Strings(aliases)
			tbl.Extra[model.ExtraAliases] = strings.Join(aliases, ", ")
		}
		if idx.CreationDate != "" {
			tbl.Extra["creation_date"] = idx.CreationDate
		}
		dbModel.Tables = append(dbModel.Tables, tbl)
	}
	// 按 dbName 排序输出（map 遍历无序，保证产物可 diff；§2.5）
	names := make([]string, 0, len(grouped))
	for n := range grouped {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]model.Database, 0, len(names))
	for _, n := range names {
		out = append(out, *grouped[n])
	}
	return out
}

// groupDB 分组 get-or-create：同名 Database 只创建一次，后续索引追加进
// 同一对象（否则逐索引新建覆盖会丢弃先前累积的 Tables）。
func groupDB(grouped map[string]*model.Database, dbName, sourceName, endpoint string) *model.Database {
	if existing, ok := grouped[dbName]; ok {
		return existing
	}
	dbModel := &model.Database{
		Source: sourceName,
		Type:   "es",
		Name:   dbName,
		Extra:  map[string]string{model.ExtraEndpoint: endpoint, model.ExtraUnit: "个索引"},
	}
	grouped[dbName] = dbModel
	return dbModel
}

// collectIndex 单索引的 mapping + settings（§6.3/§6.4）。
func (c *collector) collectIndex(ctx context.Context, tbl *model.Table) error {
	// mapping
	mapBody, err := c.do(ctx, &esapi.IndicesGetMappingRequest{
		Index:      []string{tbl.Name},
		FilterPath: []string{"*.mappings.properties", "*.mappings.dynamic"},
	})
	if err != nil {
		return fmt.Errorf("_mapping: %w", err)
	}
	var mappingResp map[string]struct {
		Mappings struct {
			Dynamic    json.RawMessage `json:"dynamic"`
			Properties map[string]any  `json:"properties"`
		} `json:"mappings"`
	}
	if err := json.Unmarshal(mapBody, &mappingResp); err != nil {
		return fmt.Errorf("parse _mapping: %w", err)
	}
	if idxData, ok := mappingResp[tbl.Name]; ok {
		if len(idxData.Mappings.Dynamic) > 0 {
			var dyn string
			if json.Unmarshal(idxData.Mappings.Dynamic, &dyn) == nil {
				tbl.Extra[model.ExtraDynamic] = dyn
			}
		}
		var fields []Field
		flattenMapping("", idxData.Mappings.Properties, &fields)
		tbl.Columns = fieldsToColumns(fields)
	}

	// settings
	setBody, err := c.do(ctx, &esapi.IndicesGetSettingsRequest{
		Index:      []string{tbl.Name},
		FilterPath: []string{"*.settings.index.number_of_shards", "*.settings.index.number_of_replicas", "*.settings.index.analysis", "*.settings.index.codec", "*.settings.index.refresh_interval"},
	})
	if err != nil {
		// 降级可见：settings 拉取失败时 shards/replicas/codec 缺失，footer
		// 排版为空值，需与「索引确实无配置」区分（§2.6）
		c.log.Warn("settings 拉取失败，分片/副本/codec 信息缺失", "index", tbl.Name, "err", err)
	} else {
		var settingsResp map[string]struct {
			Settings struct {
				Index map[string]any `json:"index"`
			} `json:"settings"`
		}
		if json.Unmarshal(setBody, &settingsResp) == nil {
			if idxData, ok := settingsResp[tbl.Name]; ok {
				if v, ok := idxData.Settings.Index["number_of_shards"]; ok {
					tbl.Extra["shards"] = fmt.Sprint(v)
				}
				if v, ok := idxData.Settings.Index["number_of_replicas"]; ok {
					tbl.Extra["replicas"] = fmt.Sprint(v)
				}
				if v, ok := idxData.Settings.Index["codec"]; ok {
					tbl.Extra["codec"] = fmt.Sprint(v)
				}
			}
		}
	}

	// footer（§8.4：ES docs.count 为精确值）
	if tbl.RowCount >= 0 {
		tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 文档数：%d ｜ 分片 %s ｜ 副本 %s ｜ 存储大小 %d 字节",
			tbl.RowCount, tbl.Extra["shards"], tbl.Extra["replicas"], tbl.SizeBytes)
	}
	return nil
}

// sanitizeErr 错误文本单行化（含换行的驱动错误不破坏文档行结构）。
func sanitizeErr(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// --- mapping 展开（§6.4） ---

// Field mapping 展开后的字段。
type Field struct {
	Path        string
	Type        string // ES 原始 type
	MultiFields []MultiField
}

// MultiField multi-fields 子字段。
type MultiField struct {
	Name string
	Type string
	Opts string
}

// flattenMapping 递归展开 properties 为字段列表。
func flattenMapping(prefix string, props map[string]any, out *[]Field) {
	for name, raw := range props {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		t, _ := p["type"].(string)
		if t == "" {
			if _, hasProps := p["properties"]; hasProps {
				t = "object"
			} else {
				t = "runtime"
			}
		}
		f := Field{Path: path, Type: t}
		if sub, ok := p["fields"].(map[string]any); ok {
			for fname, fr := range sub {
				fm, ok := fr.(map[string]any)
				if !ok {
					continue
				}
				ft, _ := fm["type"].(string)
				opts := ""
				if ia, ok := fm["ignore_above"]; ok {
					opts = fmt.Sprintf("ignore_above=%v", ia)
				}
				f.MultiFields = append(f.MultiFields, MultiField{Name: fname, Type: ft, Opts: opts})
			}
		}
		*out = append(*out, f)
		if sub, ok := p["properties"].(map[string]any); ok {
			flattenMapping(path, sub, out)
		}
	}
}

// fieldsToColumns Field → model.Column（§6.4 预拼约定）。
// 字段按 Path 排序：properties 是 map[string]any，直接 range 展开顺序随机，
// 同一索引两次运行的字典字段顺序不同，产物不可 diff（§2.5）。
func fieldsToColumns(fields []Field) []model.Column {
	sort.Slice(fields, func(i, j int) bool { return fields[i].Path < fields[j].Path })
	out := make([]model.Column, 0, len(fields))
	for _, f := range fields {
		// multi-fields 子字段同样按 Name 排序（map 遍历顺序随机，§2.5 可 diff）
		sort.Slice(f.MultiFields, func(i, j int) bool { return f.MultiFields[i].Name < f.MultiFields[j].Name })
		displayName := f.Path
		var note string
		if len(f.MultiFields) > 0 {
			var parts []string
			var subNames []string
			for _, mf := range f.MultiFields {
				subNames = append(subNames, f.Path+"."+mf.Name)
				s := mf.Type
				if mf.Opts != "" {
					s += " (" + mf.Opts + ")"
				}
				parts = append(parts, s)
			}
			displayName = f.Path + " [" + strings.Join(subNames, ", ") + "]"
			note = "子字段: " + strings.Join(parts, ", ")
		}
		col := model.Column{
			Name:       displayName,
			RawType:    translateType(f.Type),
			DataType:   normalizeEsType(f.Type),
			Nullable:   true,
			Default:    "—",
			DefaultSet: true,
			Extra: map[string]string{
				model.ExtraEsType:       f.Type,
				model.ExtraPath:         f.Path,
				model.ExtraNullableCell: "—",
			},
		}
		if note != "" {
			col.Extra[model.ExtraMultiFieldsNote] = note
		}
		if f.Type == "nested" {
			col.Comment = "独立文档，需 nested query"
		}
		out = append(out, col)
	}
	return out
}

// translateType ES type → 可读类型（§6.4 翻译表）。
func translateType(t string) string {
	switch t {
	case "text", "match_only_text":
		return "文本（分词）"
	case "keyword", "constant_keyword", "wildcard":
		return "关键字（不分词）"
	case "long", "integer", "short", "byte", "unsigned_long":
		return "整数"
	case "double", "float", "half_float", "scaled_float":
		return "浮点数"
	case "date", "date_nanos":
		return "日期时间"
	case "boolean":
		return "布尔"
	case "object":
		return "对象"
	case "nested":
		return "嵌套对象（独立文档）"
	case "join":
		return "父子关系"
	case "geo_point", "geo_shape":
		return "地理位置"
	case "ip":
		return "IP 地址"
	case "binary":
		return "二进制"
	case "dense_vector", "sparse_vector":
		return "向量"
	default:
		return t // flattened/percolator/rank_feature/search_as_you_type 原样
	}
}

func normalizeEsType(t string) string {
	switch t {
	case "text", "keyword", "match_only_text", "constant_keyword", "wildcard":
		return "string"
	case "long", "integer", "short", "byte", "unsigned_long":
		return "int"
	case "double", "float", "half_float", "scaled_float":
		return "float"
	case "date", "date_nanos":
		return "datetime"
	case "boolean":
		return "bool"
	case "object", "nested", "join", "flattened":
		return "object"
	default:
		return t
	}
}
