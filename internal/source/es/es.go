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
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/elastic/go-elasticsearch/v7"
	"github.com/elastic/go-elasticsearch/v7/esapi"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
)

type collector struct {
	name string
	cfg  config.DataSource
	defs config.EsDefaults
	log  *slog.Logger

	client   *elasticsearch.Client
	endpoint string
}

func init() {
	source.Register("es", func(ctx context.Context, cfg config.DataSource) (source.DataSource, error) {
		return newCollector(ctx, cfg, config.EsDefaults{}, nil), nil
	})
}

func newCollector(ctx context.Context, cfg config.DataSource, defs config.EsDefaults, log *slog.Logger) *collector {
	if log == nil {
		log = slog.Default()
	}
	endpoint := ""
	if len(cfg.Addresses) > 0 {
		endpoint = strings.TrimPrefix(strings.TrimPrefix(cfg.Addresses[0], "https://"), "http://")
	}
	return &collector{name: cfg.Name, cfg: cfg, defs: defs, log: log, endpoint: endpoint}
}

// SetDefaults 由 cmd 层注入全局 es.* 默认值（此处 cfg 原样返回，defaults 在 client 构建时读）。
func SetDefaults(cfg config.DataSource, defs config.EsDefaults) config.DataSource {
	return cfg
}

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "es" }

// caCertBytes ca_cert 支持「PEM 文件路径或 PEM 内容」二义写法（§6.1）。
func caCertBytes(s string) ([]byte, error) {
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "-----BEGIN") {
		return []byte(s), nil
	}
	return os.ReadFile(s)
}

func (c *collector) connect(ctx context.Context) (*elasticsearch.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	tlsCfg := &tls.Config{InsecureSkipVerify: c.cfg.InsecureSkipVerify}
	caCert, err := caCertBytes(c.cfg.CACert)
	if err != nil {
		return nil, fmt.Errorf("read ca_cert: %w", err)
	}
	esCfg := elasticsearch.Config{
		Addresses:      c.cfg.Addresses,
		Username:       c.cfg.User,
		Password:       c.cfg.Password,
		APIKey:         c.cfg.APIKey,
		CACert:         caCert,
		RetryOnStatus:  []int{502, 503, 504, 429},
		MaxRetries:     3,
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
		return nil, fmt.Errorf("es %s: %s", res.Status(), strings.TrimSpace(string(body)))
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
		if !matchIndices(c.cfg.IncludeIndices, c.cfg.ExcludeIndices, idx.Index) {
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
		for i := range dbs[di].Tables {
			wg.Add(1)
			go func(db *model.Database, i int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				tbl := &db.Tables[i]
				if err := c.collectIndex(ctx, tbl); err != nil {
					report(fmt.Sprintf("table=%s", tbl.Name), err)
				}
			}(&dbs[di], i)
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

func matchIndices(include, exclude []string, name string) bool {
	if len(include) > 0 {
		if !matchAnyRe(include, name) {
			return false
		}
		return !matchAnyRe(exclude, name)
	}
	return !matchAnyRe(exclude, name)
}

func matchAnyRe(patterns []string, s string) bool {
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			continue
		}
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func (c *collector) fetchAliases(ctx context.Context, report func(scope string, err error)) map[string][]string {
	body, err := c.do(ctx, esapi.CatAliasesRequest{Format: "json", H: []string{"alias", "index", "is_write_index"}})
	if err != nil {
		return nil
	}
	var entries []struct {
		Alias       string `json:"alias"`
		Index       string `json:"index"`
		IsWriteIndex string `json:"is_write_index"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil
	}
	out := map[string][]string{}
	for _, e := range entries {
		out[e.Index] = append(out[e.Index], e.Alias)
	}
	return out
}

// group 按分组策略把索引归到 Database（§6.2）。
func (c *collector) group(ctx context.Context, client *elasticsearch.Client, indices []catIndex, aliasMap map[string][]string, report func(scope string, err error)) []model.Database {

	db := &model.Database{
		Source: c.name,
		Type:   "es",
		Name:   "cluster",
		Extra:  map[string]string{model.ExtraEndpoint: c.endpoint},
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
		tgt, ok := grouped[dbName]
		if !ok {
			tgt = &model.Database{
				Source: c.name,
				Type:   "es",
				Name:   dbName,
				Extra:  map[string]string{model.ExtraEndpoint: c.endpoint},
			}
			grouped[dbName] = tgt
		}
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
		tgt.Tables = append(tgt.Tables, tbl)
	}
	var out []model.Database
	for _, g := range grouped {
		out = append(out, *g)
	}
	return out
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
			Dynamic     json.RawMessage `json:"dynamic"`
			Properties  map[string]any  `json:"properties"`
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
	if err == nil {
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
func fieldsToColumns(fields []Field) []model.Column {
	out := make([]model.Column, 0, len(fields))
	for _, f := range fields {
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
				model.ExtraEsType: f.Type,
				model.ExtraPath:   f.Path,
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
