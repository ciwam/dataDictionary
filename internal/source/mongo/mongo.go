// Package mongo 实现 MongoDB 元数据采集（v1 驱动，服务端 3.6+）。
package mongo

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"datadict/internal/config"
	"datadict/internal/filter"
	"datadict/internal/model"
	"datadict/internal/source"
	"datadict/internal/tlsutil"
)

type collector struct {
	name string
	cfg  config.DataSource
	defs config.MongoDefaults
	log  *slog.Logger

	client   *mongo.Client
	endpoint string
}

func init() {
	source.Register("mongo", func(ctx context.Context, cfg config.DataSource, defs *config.Config) (source.DataSource, error) {
		d := config.MongoDefaults{}
		if defs != nil {
			d = defs.Mongo
		}
		return newCollector(ctx, cfg, d, nil), nil
	})
}

// SetDefaults 由 cmd 层注入全局 mongo.* 默认值。
func SetDefaults(cfg config.DataSource, defs config.MongoDefaults) config.DataSource {
	if cfg.SampleMode == "" {
		cfg.SampleMode = defs.SampleMode
	}
	if cfg.SampleSize <= 0 {
		cfg.SampleSize = defs.SampleSize
	}
	return cfg
}

func newCollector(ctx context.Context, cfg config.DataSource, defs config.MongoDefaults, log *slog.Logger) *collector {
	if log == nil {
		log = slog.Default()
	}
	// §7.1：insecure_skip_verify=true 跳过证书校验属安全相关配置，须输出
	// warning 日志供用户与审计方知悉（中间人风险已引入）
	if cfg.InsecureSkipVerify {
		log.Warn("insecure_skip_verify=true：TLS 证书校验将被跳过（存在中间人风险）", "source", cfg.Name, "type", "mongo")
	}
	// §7.1：url 路径库名段非空时等价 database 字段（只采该库）。mongodb://…
	// /mydb 的路径段若不回填，Run 会遍历全部库，url 写法下单库语义静默失效
	if cfg.Database == "" && cfg.URL != "" {
		if db := databaseFromURL(cfg.URL); db != "" {
			cfg.Database = db
		}
	}
	endpoint := cfg.Host
	if cfg.Port != 0 {
		endpoint = fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	}
	if cfg.URL != "" {
		if ep := endpointFromURL(cfg.URL); ep != "" {
			endpoint = ep
		}
	}
	return &collector{name: cfg.Name, cfg: cfg, defs: defs, log: log, endpoint: endpoint}
}

func endpointFromURL(raw string) string {
	s := raw
	for _, p := range []string{"mongodb+srv://", "mongodb://"} {
		if strings.HasPrefix(s, p) {
			s = s[len(p):]
			break
		}
	}
	if at := strings.IndexByte(s, '@'); at >= 0 {
		s = s[at+1:]
	}
	if q := strings.IndexAny(s, "?/,"); q >= 0 {
		s = s[:q]
	}
	return s
}

// databaseFromURL 提取 mongodb://…/db 路径段中的库名（非空且解码后）。
// mongodb+srv 同样按 path 段取（无端口歧义）。
func databaseFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "mongo" }

func (c *collector) uri() string {
	if c.cfg.URL != "" {
		// URL 形式：配置树的 tls / auth_source 在 URL 未携带时回补（§7.1
		// url 未带参数时以配置值为准），避免开关被静默丢弃
		if u, err := url.Parse(c.cfg.URL); err == nil {
			q := u.Query()
			if c.cfg.TLS != nil && *c.cfg.TLS && q.Get("tls") == "" && q.Get("ssl") == "" {
				q.Set("tls", "true")
			}
			if c.cfg.AuthSource != "" && q.Get("authSource") == "" {
				q.Set("authSource", c.cfg.AuthSource)
			}
			u.RawQuery = q.Encode()
			// §7.1 url 与分字段并存时「以 url 为准，分字段仅作缺省补齐」：
			// URL 未携带 userinfo 而分字段配置了 user/password 时回填，
			// 否则按「url 优先」拆分配置的用户会得到认证失败
			if u.User == nil && (c.cfg.User != "" || c.cfg.Password != "") {
				u.User = url.UserPassword(c.cfg.User, c.cfg.Password)
			}
			return u.String()
		}
		return c.cfg.URL
	}
	// userinfo 用 url.UserPassword（RFC 3986 percent-encoding）：QueryEscape
	// 会把空格编成 '+'，而 userinfo 按字面解析 '+'，密码含空格时认证必失败
	host := c.cfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := c.cfg.Port
	if port == 0 {
		port = 27017
	}
	u := url.URL{
		Scheme: "mongodb",
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
		Path:   "/",
	}
	// 仅在确有凭据时携带 userinfo：两者皆空时 UserPassword("", "") 生成
	// "mongodb://:@host/…，驱动 ApplyURI 报 "username required if URI
	// contains user info"，免认证数据源 100% 连接失败
	if c.cfg.User != "" || c.cfg.Password != "" {
		u.User = url.UserPassword(c.cfg.User, c.cfg.Password)
	}
	authSource := c.cfg.AuthSource
	if authSource == "" {
		authSource = "admin"
	}
	q := url.Values{}
	q.Set("authSource", authSource)
	if c.cfg.TLS != nil && *c.cfg.TLS {
		q.Set("tls", "true")
	}
	// 附加连接参数（url_params，§7.1）：副本集直连 ?connect=direct 等
	for k, v := range c.cfg.URLParams {
		if q.Get(k) == "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (c *collector) connect(ctx context.Context) (*mongo.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	opts := options.Client().ApplyURI(c.uri()).
		SetConnectTimeout(5 * time.Second).
		SetServerSelectionTimeout(5 * time.Second).
		SetAppName("data-dictionary")
	// §7.1 ca_cert 四源通用：非空时装配 RootCAs（自签 CA 可校验服务端身份），
	// 覆盖 URI 驱动的默认 TLS 配置
	if c.cfg.CACert != "" {
		tlsCfg, err := buildMongoTLS(c.cfg.CACert, c.cfg.InsecureSkipVerify)
		if err != nil {
			return nil, err
		}
		if tlsCfg != nil {
			opts.SetTLSConfig(tlsCfg)
		}
	}
	client, err := mongo.Connect(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("mongo connect: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, readpref.Primary()); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("mongo ping %s: %w", config.RedactURL(c.uri()), err)
	}
	c.client = client
	return client, nil
}

// buildMongoTLS 依据 ca_cert（PEM 路径或 PEM 内容，§7.1 同 es 口径）构造
// 驱动 TLS 配置：RootCAs 装自签 CA，insecure_skip_verify 透传。
func buildMongoTLS(caCert string, insecureSkipVerify bool) (*tls.Config, error) {
	if caCert == "" {
		return nil, nil
	}
	pem, err := tlsutil.CACertBytes(caCert)
	if err != nil {
		return nil, fmt.Errorf("read ca_cert: %w", err)
	}
	pool, err := tlsutil.BuildCertPool(pem)
	if err != nil {
		return nil, fmt.Errorf("mongo ca_cert: %w", err)
	}
	return &tls.Config{RootCAs: pool, InsecureSkipVerify: insecureSkipVerify}, nil
}

func (c *collector) Ping(ctx context.Context) error {
	_, err := c.connect(ctx)
	return err
}

// Close 断开 mongo client（驱动监控 goroutine 随之退出）。
func (c *collector) Close() error {
	if c.client != nil {
		err := c.client.Disconnect(context.Background())
		c.client = nil
		return err
	}
	return nil
}

func (c *collector) Run(ctx context.Context, f *filter.Filter, report func(scope string, err error)) []model.Database {
	client, err := c.connect(ctx)
	if err != nil {
		report("", err)
		return nil
	}

	// 库清单（排除 admin/local/config 由 filter 的内置规则承担）
	res, err := client.ListDatabases(ctx, bson.M{})
	if err != nil {
		report("", fmt.Errorf("listDatabases: %w", err))
		return nil
	}

	var out []model.Database
	for _, dbInfo := range res.Databases {
		name := dbInfo.Name
		// cfg.Database 非空时只采该库（§7.1：url 路径/库名段等价 database 字段）
		if c.cfg.Database != "" && name != c.cfg.Database {
			continue
		}
		if !f.MatchDatabase(name) {
			continue
		}
		scope := "database=" + name
		dbModel, err := c.collectDatabase(ctx, client, name, f, report)
		if err != nil {
			report(scope, err)
			continue
		}
		out = append(out, *dbModel)
	}
	// 成功路径返回非 nil 空切片：nil 仅用于 report("") 的整源失败路径，
	// 便于调用方区分「无匹配对象」与「整源失败」（§2.6）
	if out == nil {
		out = []model.Database{}
	}
	return out
}

func (c *collector) collectDatabase(ctx context.Context, client *mongo.Client, name string, f *filter.Filter, report func(scope string, err error)) (*model.Database, error) {
	db := client.Database(name)
	dbModel := &model.Database{
		Source: c.name,
		Type:   "mongo",
		Name:   name,
		Extra:  map[string]string{model.ExtraEndpoint: c.endpoint, model.ExtraUnit: "个集合"},
	}

	cur, err := db.ListCollections(ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("listCollections: %w", err)
	}
	defer cur.Close(ctx)

	type collInfo struct {
		Name    string
		Type    string
		Options bson.M
	}
	var colls []collInfo
	for cur.Next(ctx) {
		var ci struct {
			Name    string `bson:"name"`
			Type    string `bson:"type"`
			Options bson.M `bson:"options"`
			Info    struct {
				ReadOnly bool `bson:"readOnly"`
			} `bson:"info"`
		}
		if err := cur.Decode(&ci); err != nil {
			return nil, fmt.Errorf("decode collection info: %w", err)
		}
		if strings.HasPrefix(ci.Name, "system.") {
			continue
		}
		if !f.MatchTable(name, ci.Name) {
			continue
		}
		if ci.Type == "" {
			ci.Type = "collection"
		}
		colls = append(colls, collInfo{Name: ci.Name, Type: ci.Type, Options: ci.Options})
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}

	// §2.5 二级并发：集合级并发采样（默认 4），结果按原顺序回填保证输出
	// 稳定可 diff；大实例（数千集合）上串行逐个采集会成倍放大耗时
	workers := 4
	results := make([]*model.Table, len(colls))
	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	for i, ci := range colls {
		wg.Add(1)
		go func(i int, ci collInfo) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				report("database="+name+"/table="+ci.Name, ctx.Err())
				return
			}
			scope := "database=" + name + "/table=" + ci.Name
			tbl, err := c.collectCollection(ctx, db, name, ci.Name, ci.Type, ci.Options)
			if err != nil {
				report(scope, err)
				if ctx.Err() != nil {
					return
				}
				// §2.6 错误隔离：单集合失败保留占位表，读者能从文档中
				// 得知该集合存在但采集失败（而非集合凭空消失）
				results[i] = &model.Table{
					Name:    ci.Name,
					Type:    ci.Type,
					Comment: "采集失败：" + sanitizeErr(err),
					Extra:   map[string]string{},
					Columns: []model.Column{},
					Indexes: []model.Index{},
				}
				return
			}
			results[i] = tbl
		}(i, ci)
	}
	wg.Wait()
	for _, tbl := range results {
		if tbl != nil {
			dbModel.Tables = append(dbModel.Tables, *tbl)
		}
	}
	return dbModel, nil
}

// sanitizeErr 错误文本单行化（含换行的驱动错误不破坏文档行结构）。
func sanitizeErr(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

func (c *collector) collectCollection(ctx context.Context, db *mongo.Database, dbName, collName, collType string, collOpts bson.M) (*model.Table, error) {
	coll := db.Collection(collName)
	tbl := &model.Table{
		Name:    collName,
		Type:    "collection",
		Comment: "",
		Extra:   map[string]string{},
		Columns: []model.Column{},
		Indexes: []model.Index{},
	}

	switch collType {
	case "view":
		tbl.Extra[model.ExtraTypeBadge] = "view"
		viewOn, _ := collOpts["viewOn"].(string)
		tbl.Extra["view_on"] = viewOn
		if pipeline, ok := collOpts["pipeline"].(bson.A); ok {
			tbl.Extra["pipeline_summary"] = pipelineSummary(pipeline)
			tbl.Extra[model.ExtraPipeline] = pipelineDetails(pipeline)
			// §8.4：视图元信息以预拼 meta_line 输出（含 pipeline 折叠块）
			meta := fmt.Sprintf("> 源集合: %s ｜ pipeline 摘要: %s", viewOn, pipelineSummary(pipeline))
			if details := pipelineDetails(pipeline); details != "" {
				meta += "\n> <details><summary>pipeline 定义</summary>\n>\n> ```json\n> " + details + "\n> ```\n> </details>"
			}
			tbl.Extra[model.ExtraMetaLine] = meta
		} else {
			tbl.Extra[model.ExtraMetaLine] = fmt.Sprintf("> 源集合: %s", viewOn)
		}
		tbl.Comment = fmt.Sprintf("视图，源集合 %s", viewOn)
		if !c.defs.SampleViews {
			// 视图默认不采样；行数尝试统计
			n, exact, _ := c.countColl(ctx, coll, true)
			tbl.RowCount = n
			tbl.RowCountExact = exact && n >= 0
			return tbl, nil
		}
	case "timeseries":
		// 5.0+ 前瞻路径；3.6 不可达
		tbl.Extra[model.ExtraTypeBadge] = "timeseries"
		if ts, ok := collOpts["timeseries"].(bson.M); ok {
			tbl.Extra["timeField"], _ = ts["timeField"].(string)
			tbl.Extra["metaField"], _ = ts["metaField"].(string)
			tbl.Extra["granularity"], _ = ts["granularity"].(string)
		}
	}

	// 行数（视图走 CountDocuments：EstimatedDocumentCount 底层 count 命令对
	// 视图会报错，恒返回 -1；普通集合按 exact_count 配置走估算/精确）
	var countFallback string
	tbl.RowCount, tbl.RowCountExact, countFallback = c.countColl(ctx, coll, collType == "view")
	if tbl.RowCount < 0 {
		tbl.RowCount = -1
		tbl.RowCountExact = false
	}

	// validator（$jsonSchema，§4.6）
	schemaFields := map[string]schemaField{}
	var requiredFields []string
	if v, ok := collOpts["validator"]; ok {
		if vm, ok := v.(bson.M); ok {
			if js, ok := vm["$jsonSchema"].(bson.M); ok {
				parseJSONSchema(js, schemaFields, &requiredFields)
				tbl.Extra["validator"] = "是"
				// §4.6：完整 validator JSON 放折叠块原样输出（渲染层
				// table_mongo 直接展示 validator_json）
				if b, err := bson.MarshalExtJSON(vm, false, false); err == nil {
					tbl.Extra["validator_json"] = "> <details><summary>validator 定义</summary>\n>\n> ```json\n> " + strings.Join(strings.Fields(string(b)), " ") + "\n> ```\n> </details>"
				}
				if lvl, ok := collOpts["validationLevel"].(string); ok {
					tbl.Extra["validation_level"] = lvl
				}
				if act, ok := collOpts["validationAction"].(string); ok {
					tbl.Extra["validation_action"] = act
				}
			}
		}
	}

	// 采样推断（§4.3）
	sampleSize := c.cfg.SampleSize
	if sampleSize <= 0 {
		sampleSize = 200
	}
	sampleCtx, cancel := context.WithTimeout(ctx, time.Duration(c.defs.SampleTimeout)*time.Second)
	defer cancel()

	docs, sampled, fetched, err := c.sampleDocs(sampleCtx, coll, sampleSize, collType == "view", tbl.RowCount)
	if err != nil {
		return nil, fmt.Errorf("sample: %w", err)
	}
	if sampled == 0 && collType != "view" {
		if fetched > 0 {
			// 集合非空但所有采样文档超过单文档上限被跳过：不能误报「空集合」
			tbl.Comment = fmt.Sprintf("采样文档超过 %d 字节上限被跳过，字段结构未知", maxSampleDocBytes)
		} else {
			tbl.Comment = "空集合（无样本，字段未知）"
		}
		return tbl, nil
	}

	stats := map[string]*FieldStat{}
	for _, doc := range docs {
		flatten("", doc, stats, 0, c.defs.MaxDepth, c.defs.ExpandObjectsOrDefault())
	}
	// 索引需先于 statsToColumns 采集：uniqueFirstFields 基于 tbl.Indexes
	// 推导 UK 标志（索引后置会导致 UK 推导永远拿到空集合）
	tbl.Indexes = c.listIndexes(ctx, coll)
	tbl.Columns = statsToColumns(stats, sampled, schemaFields, requiredFields, c.defs.MaxDepth, c.uniqueFirstFields(tbl))

	// meta_line（§8.4 统一措辞）。视图在 sample_views=true 时已在 case "view"
	// 拼好含源集合与 pipeline 定义的 meta_line（§4.4 核心视图元信息），
	// 不能被这里的文档采样行覆盖
	if _, isView := tbl.Extra[model.ExtraMetaLine]; !isView {
		totalEst := tbl.RowCount
		if totalEst <= 0 {
			tbl.Extra[model.ExtraMetaLine] = fmt.Sprintf("> 文档采样：%d 条，字段结构仅供参考 ｜ 出现率 < 100%% 的字段标记为可空 ｜ 嵌套展开深度：%d", sampled, c.defs.MaxDepth)
		} else {
			tbl.Extra[model.ExtraMetaLine] = fmt.Sprintf("> 文档采样：%d/%d 条，字段结构仅供参考 ｜ 出现率 < 100%% 的字段标记为可空 ｜ 嵌套展开深度：%d", sampled, totalEst, c.defs.MaxDepth)
		}
	}

	// footer（§4.5）；RowCountExact 已由 countColl 按回退情况置位，
	// exact 模式因行数过大回退估算时按 §4.5 附可追溯标注
	if tbl.RowCount >= 0 {
		if tbl.RowCountExact {
			tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 文档数：%d", tbl.RowCount)
		} else {
			if size, avg, ok := collStats(ctx, coll); ok {
				tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 文档数：约 %d ｜ 平均文档大小：%s ｜ 存储大小：%s", tbl.RowCount, humanBytes(avg), humanBytes(size))
			} else {
				// $collStats 不可用（权限/版本）时省略两段，不输出占位符
				tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 文档数：约 %d", tbl.RowCount)
			}
			if countFallback != "" {
				tbl.Extra[model.ExtraFooterLine] += fmt.Sprintf("（%s）", countFallback)
			}
		}
	}
	return tbl, nil
}

// uniqueFirstFields 依据索引表推导 UK 标志字段（§8.2：唯一索引为 UK；
// _id 为 PK 单独处理）。首字段持有 UK 标志。
func (c *collector) uniqueFirstFields(tbl *model.Table) map[string]bool {
	out := map[string]bool{}
	for _, idx := range tbl.Indexes {
		if idx.Primary || !idx.Unique || len(idx.Columns) == 0 {
			continue
		}
		// Columns 元素形如 "field (ASC)"；取字段名部分
		first := idx.Columns[0]
		if i := strings.IndexByte(first, ' '); i > 0 {
			first = first[:i]
		}
		out[first] = true
	}
	return out
}

// collStats 用 $collStats 获取存储统计（低开销聚合）；失败返回 ok=false。
func collStats(ctx context.Context, coll *mongo.Collection) (size, avgObj int64, ok bool) {
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pipe := mongo.Pipeline{{{Key: "$collStats", Value: bson.M{"storageStats": bson.M{}}}}}
	cur, err := coll.Aggregate(ctx2, pipe)
	if err != nil {
		return 0, 0, false
	}
	defer cur.Close(ctx2)
	if !cur.Next(ctx2) {
		return 0, 0, false
	}
	var res struct {
		StorageStats struct {
			Size        int64 `bson:"size"`
			StorageSize int64 `bson:"storageSize"`
			AvgObjSize  int64 `bson:"avgObjSize"`
		} `bson:"storageStats"`
	}
	if err := cur.Decode(&res); err != nil {
		return 0, 0, false
	}
	size = res.StorageStats.StorageSize
	if size == 0 {
		size = res.StorageStats.Size
	}
	avgObj = res.StorageStats.AvgObjSize
	return size, avgObj, true
}

// humanBytes 字节数 → 可读大小（KB/MB/GB），<=0 返回空串。
func humanBytes(n int64) string {
	if n <= 0 {
		return ""
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func (c *collector) exactCount() bool {
	if c.cfg.ExactCount != nil {
		return *c.cfg.ExactCount
	}
	return c.defs.ExactCount
}

// countColl 行数：默认 estimatedDocumentCount；exact 模式 CountDocuments
// （估算 >1e7 回退估算并置 exact=false，§4.5 要求标注回退）。
// 返回 (n, exact, fallbackReason)；exact=false 表示回退估算或统计失败，
// fallbackReason 非空时说明 exact 模式因行数过大被回退（§4.5 可追溯标注）。
func (c *collector) countColl(ctx context.Context, coll *mongo.Collection, view bool) (int64, bool, string) {
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if view {
		n, err := coll.CountDocuments(ctx2, bson.M{})
		if err != nil {
			return -1, false, ""
		}
		return n, true, ""
	}
	if c.exactCount() {
		est, estErr := coll.EstimatedDocumentCount(ctx2)
		if estErr == nil && est > 10000000 {
			return est, false, countFallbackTooLarge // 过大回退估算（§4.5 标注）
		}
		n, err := coll.CountDocuments(ctx2, bson.M{})
		if err == nil {
			return n, true, ""
		}
		if estErr == nil {
			return est, false, ""
		}
		return -1, false, ""
	}
	n, err := coll.EstimatedDocumentCount(ctx2)
	if err != nil {
		return -1, false, ""
	}
	return n, false, ""
}

// countFallbackTooLarge countColl 回退原因：exact 模式下估算行数过大（§4.5）。
const countFallbackTooLarge = "行数过大，已回退为估算值"

// sampleDocs 采样文档（§4.3.1）：默认 $sample；视图/大集合超占比回退 find。
// est 为集合估算文档数（§4.3.1 大集合保护）：sample 占比 > 5% 时 $sample 退化
// 为全集合扫描 + 随机排序，此时直接走 find 限量采样，避免对生产库造成扫描开销。
// 返回 (docs, kept, fetched, err)：kept 为保留进统计的文档数（超限文档被跳过），
// fetched 为拉取到的文档总数——两者区分「集合为空」与「文档超限全被跳过」。
func (c *collector) sampleDocs(ctx context.Context, coll *mongo.Collection, size int, isView bool, est int64) ([]bson.M, int64, int64, error) {
	var docs []bson.M
	var fetched int64
	// 大集合保护：估算行数已知且采样占比超过 5% 时 $sample 退化为全集合扫描，
	// 直接回退 find 限量采样（§4.3.1）
	bigSet := !isView && est > 0 && float64(size)/float64(est) > 0.05
	if c.cfg.SampleMode == "aggregate" && !isView && !bigSet {
		pipe := mongo.Pipeline{{{Key: "$sample", Value: bson.M{"size": size}}}}
		cur, err := coll.Aggregate(ctx, pipe, options.Aggregate().SetBatchSize(100))
		if err == nil {
			docs, fetched, err = drainCursor(cur, ctx)
			if err == nil && len(docs) > 0 {
				return docs, int64(len(docs)), fetched, nil
			}
		}
		// $sample 失败回退 find
	}
	cur, err := coll.Find(ctx, bson.M{}, options.Find().SetLimit(int64(size)).SetBatchSize(100))
	if err != nil {
		return nil, 0, 0, err
	}
	docs, fetched, err = drainCursor(cur, ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	return docs, int64(len(docs)), fetched, nil
}

// maxSampleDocBytes 单文档采样上限（BSON 文档上限 16MB，超限文档跳过不计入
// 结构统计——全字段拉入数 GB 内嵌二进制/大 JSON 会造成内存尖峰）。
const maxSampleDocBytes = 1 << 20 // 1MB

// drainCursor 逐条拉取采样文档。用 bson.Raw 先看原始长度：超过阈值的文档
// 直接跳过（解码进 bson.M 需先完整物化，防护必须发生在解码前）。
// 返回 (docs, fetched, err)：fetched 为游标拉到的文档总数（含被跳过的）。
func drainCursor(cur *mongo.Cursor, ctx context.Context) ([]bson.M, int64, error) {
	defer cur.Close(ctx)
	var out []bson.M
	var fetched int64
	for cur.Next(ctx) {
		fetched++
		raw := &bson.Raw{}
		if err := cur.Decode(raw); err != nil {
			continue
		}
		if len(*raw) > maxSampleDocBytes {
			continue
		}
		var doc bson.M
		if err := bson.Unmarshal(*raw, &doc); err != nil {
			continue
		}
		out = append(out, doc)
	}
	return out, fetched, cur.Err()
}

// listIndexes 采集索引（§4.2）。
func (c *collector) listIndexes(ctx context.Context, coll *mongo.Collection) []model.Index {
	cur, err := coll.Indexes().List(ctx)
	if err != nil {
		return nil
	}
	defer cur.Close(ctx)
	var out []model.Index
	for cur.Next(ctx) {
		// 结构化解码而非 bson.M：key 必须保持文档顺序（复合索引列序 +
		// 方向判定都依赖它，bson.M 的 map 无序会打乱顺序）
		var idx struct {
			Name                   string      `bson:"name"`
			Unique                 bool        `bson:"unique"`
			Key                    primitive.D `bson:"key"`
			ExpireAfterSeconds     *int64      `bson:"expireAfterSeconds"`
			PartialFilterExpression bson.M     `bson:"partialFilterExpression"`
			Sparse                 bool        `bson:"sparse"`
		}
		if err := cur.Decode(&idx); err != nil {
			continue
		}
		mi := model.Index{Name: idx.Name, Extra: map[string]string{}, Columns: []string{}}
		mi.Unique = idx.Unique
		method := "BTREE"
		if idx.ExpireAfterSeconds != nil {
			method = "TTL"
		}
		for _, e := range idx.Key {
			if strings.Contains(e.Key, "$**") {
				method = "WILDCARD"
			}
		}
		mi.Method = method
		// §4.2：稀疏索引与部分索引（partialFilterExpression）须与普通索引区分，
		// 过滤条件 JSON 原样附上（读者会误对其语义）
		if idx.Sparse {
			mi.Extra[model.ExtraNote] = "稀疏索引（sparse）"
		}
		if len(idx.PartialFilterExpression) > 0 {
			if b, err := bson.MarshalExtJSON(idx.PartialFilterExpression, false, false); err == nil {
				partial := strings.Join(strings.Fields(string(b)), " ")
				if mi.Extra[model.ExtraNote] != "" {
					mi.Extra[model.ExtraNote] += "；"
				}
				mi.Extra[model.ExtraNote] += "部分索引，过滤条件: " + partial
			}
		}
		for _, e := range idx.Key {
			dir := "ASC"
			if v, ok := e.Value.(int32); ok && v < 0 {
				dir = "DESC"
			} else if v, ok := e.Value.(float64); ok && v < 0 {
				dir = "DESC"
			} else if s, ok := e.Value.(string); ok {
				// 特殊索引类型（2dsphere/text 等）直接展示类型而非 ASC/DESC
				dir = s
			}
			mi.Columns = append(mi.Columns, fmt.Sprintf("%s (%s)", e.Key, dir))
		}
		if idx.Name == "_id_" {
			mi.Primary = true
			mi.Extra[model.ExtraNote] = "默认索引（自动创建）"
		}
		out = append(out, mi)
	}
	return out
}

// --- 字段树推断（§4.3.2） ---

// BSONType 内部类型标识。
type BSONType int

const (
	bsonUnknown BSONType = iota
	bsonString
	bsonInt32
	bsonInt64
	bsonDouble
	bsonDecimal
	bsonBool
	bsonDate
	bsonTimestamp
	bsonOID
	bsonNull
	bsonBinary
	bsonArray
	bsonObject
)

var bsonTypeNames = map[BSONType]string{
	bsonString:    "string",
	bsonInt32:     "int32",
	bsonInt64:     "int64",
	bsonDouble:    "double",
	bsonDecimal:   "decimal",
	bsonBool:      "boolean",
	bsonDate:      "date",
	bsonTimestamp: "date",
	bsonOID:       "objectId",
	bsonBinary:    "binary",
	bsonArray:     "array",
	bsonObject:    "object",
}

// FieldStat 单路径聚合统计。
type FieldStat struct {
	Path      string
	Types     map[BSONType]int64
	Count     int64
	MaxDepth  int
	Extra     map[string]string
	ElemTypes map[BSONType]int64 // 数组元素类型（数组层路径用）
}

// flatten 递归展开文档为字段路径统计。
func flatten(prefix string, doc bson.M, stats map[string]*FieldStat, depth, maxDepth int, expandObjects bool) {
	for k, v := range doc {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		// 数字键归并：a.0.b -> a[].b
		if isAllDigits(k) && prefix != "" {
			path = mergeDigitSegment(prefix)
		}
		st := stats[path]
		if st == nil {
			st = &FieldStat{Path: path, Types: map[BSONType]int64{}, Extra: map[string]string{}}
			stats[path] = st
		}
		if depth > st.MaxDepth {
			st.MaxDepth = depth
		}
		st.Count++
		switch val := v.(type) {
		case bson.M:
			st.Extra[model.ExtraKind] = "object"
			st.Types[bsonObject]++
			if !expandObjects {
				continue
			}
			if depth+1 > maxDepth {
				st.Extra["folded"] = "true"
				st.Extra["children"] = fmt.Sprint(len(val))
				continue
			}
			flatten(path, val, stats, depth+1, maxDepth, expandObjects)
		case bson.D:
			st.Extra[model.ExtraKind] = "object"
			st.Types[bsonObject]++
			if !expandObjects {
				continue
			}
			if depth+1 > maxDepth {
				st.Extra["folded"] = "true"
				st.Extra["children"] = fmt.Sprint(len(val))
				continue
			}
			flatten(path, toM(val), stats, depth+1, maxDepth, expandObjects)
		case primitive.A:
			st.Extra[model.ExtraKind] = "array"
			st.Types[bsonArray]++
			for _, e := range val {
				recordElem(stats, path, e, depth+1, maxDepth, expandObjects)
			}
		case primitive.DateTime:
			st.Types[bsonDate]++
		case primitive.Timestamp:
			st.Types[bsonDate]++ // 展示层归并为 date（§4.3.3）
		case int32:
			st.Types[bsonInt32]++
		case int64:
			st.Types[bsonInt64]++
		case float64:
			st.Types[bsonDouble]++
		case primitive.Decimal128:
			st.Types[bsonDecimal]++
		case string:
			st.Types[bsonString]++
		case bool:
			st.Types[bsonBool]++
		case primitive.ObjectID:
			st.Types[bsonOID]++
		case nil:
			st.Types[bsonNull]++
		case primitive.Binary:
			st.Types[bsonBinary]++
		default:
			st.Types[bsonUnknown]++
		}
	}
}

func recordElem(stats map[string]*FieldStat, path string, e interface{}, depth, maxDepth int, expandObjects bool) {
	elemPath := path + "[]"
	st := stats[elemPath]
	if st == nil {
		st = &FieldStat{Path: elemPath, Types: map[BSONType]int64{}, Extra: map[string]string{}}
		stats[elemPath] = st
	}
	st.Count++
	switch em := e.(type) {
	case bson.M:
		st.Types[bsonObject]++
		if expandObjects && depth+1 <= maxDepth {
			flatten(elemPath, em, stats, depth+1, maxDepth, expandObjects)
		}
	case bson.D:
		st.Types[bsonObject]++
		if expandObjects && depth+1 <= maxDepth {
			flatten(elemPath, toM(em), stats, depth+1, maxDepth, expandObjects)
		}
	default:
		t := scalarType(e)
		st.Types[t]++
	}
}

func scalarType(v interface{}) BSONType {
	switch v.(type) {
	case string:
		return bsonString
	case int32:
		return bsonInt32
	case int64:
		return bsonInt64
	case float64:
		return bsonDouble
	case primitive.Decimal128:
		return bsonDecimal
	case bool:
		return bsonBool
	case primitive.DateTime:
		return bsonDate
	case primitive.ObjectID:
		return bsonOID
	case primitive.Binary:
		return bsonBinary
	case nil:
		return bsonNull
	default:
		return bsonUnknown
	}
}

func toM(d bson.D) bson.M {
	m := bson.M{}
	for _, e := range d {
		m[e.Key] = e.Value
	}
	return m
}

func isAllDigits(s string) bool {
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

// mergeDigitSegment 把 prefix 的最后一段（若为数字键归并目标）追加 [] 标记。
// a.0.b 场景：prefix="a", k="0" -> 返回 "a[]"；非数组层前缀则追加为 "a[]"。
func mergeDigitSegment(prefix string) string {
	// prefix 的数字子路径已在前层建立（elemPath = path+"[]"）；此处直接给 prefix 加 [] 标记
	if strings.HasSuffix(prefix, "[]") {
		return prefix
	}
	return prefix + "[]"
}

// statsToColumns 把 FieldStat 聚合转为有序 Column 列表。
// uniqueFirstFields：唯一索引首字段集合（推导 UK 标志）。
func statsToColumns(stats map[string]*FieldStat, sampled int64, schema map[string]schemaField,
	required []string, maxDepth int, uniqueFirstFields map[string]bool) []model.Column {
	paths := make([]string, 0, len(stats))
	for p := range stats {
		// 数组元素路径合并进父字段展示（[] 后缀的不再单列）
		if strings.HasSuffix(p, "[]") {
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)

	requiredSet := map[string]bool{}
	for _, r := range required {
		requiredSet[r] = true
	}
	if uniqueFirstFields == nil {
		uniqueFirstFields = map[string]bool{}
	}

	out := make([]model.Column, 0, len(paths))
	for _, p := range paths {
		st := stats[p]
		// 类型合并（null 除外）
		typeNames := map[string]int64{}
		var hasNull bool
		isArray := false
		for t, n := range st.Types {
			if t == bsonNull {
				hasNull = true
				continue
			}
			if t == bsonArray {
				isArray = true
				continue // array 的展示由元素类型决定，不进 union 串
			}
			name := bsonTypeNames[t]
			if name == "" {
				name = "unknown"
			}
			typeNames[name] += n
		}
		// 数组元素类型并入展示：array (T)
		elemPath := p + "[]"
		if es, ok := stats[elemPath]; ok {
			isArray = true
			_ = es
		}
		if isArray {
			// 收集元素类型
			var elemNames []string
			if es, ok := stats[elemPath]; ok {
				for t := range es.Types {
					if t == bsonNull {
						continue
					}
					elemNames = append(elemNames, bsonTypeName(t))
				}
			}
			sort.Strings(elemNames)
			if len(elemNames) == 1 {
				typeNames["array ("+elemNames[0]+")"] = 1
			} else if len(elemNames) > 1 {
				typeNames["array (union)"] = 1
			} else {
				typeNames["array"] = 1
			}
		}

		// 排序类型名（按出现次数降序）
		// 字段在所有样本中均以 null/空出现时无任何非空类型可推——
		// 标注 unknown 而非留空（可空列已标「是」，读者可据此区分
		// 「类型未知」与「有类型但可空」）
		if len(typeNames) == 0 {
			typeNames["unknown"] = 1
		}
		type names []struct {
			name string
			n    int64
		}
		var sorted names
		for n, c := range typeNames {
			sorted = append(sorted, struct {
				name string
				n    int64
			}{n, c})
		}
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].n != sorted[j].n {
				return sorted[i].n > sorted[j].n
			}
			return sorted[i].name < sorted[j].name
		})
		var typeStrs []string
		for _, s := range sorted {
			typeStrs = append(typeStrs, s.name)
		}
		rawType := strings.Join(typeStrs, "|")

		nullable := hasNull || st.Count < sampled
		comment := ""
		if kind, ok := st.Extra[model.ExtraKind]; ok && kind == "object" {
			if folded, ok := st.Extra["folded"]; ok && folded == "true" {
				rawType = rawType + "（已折叠）"
				if children, ok := st.Extra["children"]; ok {
					comment = fmt.Sprintf("（嵌套超过 %d 层，%s 个子字段）", maxDepth, children)
				}
			} else {
				// 非折叠 object：统计直接子字段数（§8.3「嵌套 N 个子字段」）
				var n int
				pq := p + "."
				for q := range stats {
					if strings.HasPrefix(q, pq) && !strings.Contains(strings.TrimPrefix(q, pq), ".") {
						n++
					}
				}
				comment = fmt.Sprintf("（嵌套 %d 个子字段）", n)
			}
		}
		if sf, ok := schema[p]; ok && sf.Description != "" {
			if comment != "" {
				comment += "；" + sf.Description
			} else {
				comment = sf.Description
			}
		}
		// §4.6：schema 与采样结论冲突（如 schema 说 string、采样见 number）
		// 时保留两者并加 ⚠ 标注，历史遗留的类型漂移在字典中可见
		if sf, ok := schema[p]; ok && sf.BsonType != "" && rawType != "" && !typeMatches(sf.BsonType, rawType) {
			conflict := fmt.Sprintf("⚠ schema 与采样不一致（schema: %s）", sf.BsonType)
			if comment != "" {
				comment += "；" + conflict
			} else {
				comment = conflict
			}
		}
		col := model.Column{
			Name:     p,
			RawType:  rawType,
			DataType: normalizeBson(rawType),
			Nullable: nullable,
			Comment:  comment,
			Extra: map[string]string{
				model.ExtraKind: st.Extra[model.ExtraKind],
			},
		}
		// 仅非 100% 覆盖率才标注出现率（§4.3.4；100% 是常态，标注是噪音）
		if st.Count < sampled {
			col.Extra[model.ExtraOccurrence] = fmt.Sprintf("%d/%d", st.Count, sampled)
		}
		if requiredSet[p] {
			col.Nullable = false
			if col.Comment != "" {
				col.Comment += "（schema required）"
			} else {
				col.Comment = "（schema required）"
			}
		}
		if p == "_id" {
			col.PrimaryKey = true
			col.Extra[model.ExtraKey] = "PK"
		}
		if uniqueFirstFields[p] && p != "_id" {
			col.Extra[model.ExtraKey] = "UK"
		}
		if st.Extra["folded"] == "true" {
			col.Extra["folded"] = "true"
		}
		out = append(out, col)
	}
	return out
}

// typeMatches 判断 schema 声明的 bsonType 是否与采样主类型一致（§4.6 冲突检测）。
// schemaType 可为 "string" 或管道串 "string|int"；rawType 为采样类型展示串
// （如 "string" / "int32|int64" / "array (string)"）。
func typeMatches(schemaType, rawType string) bool {
	for _, st := range strings.Split(schemaType, "|") {
		switch normalizeBson(strings.ToLower(strings.TrimSpace(st))) {
		case "string":
			if strings.HasPrefix(rawType, "string") {
				return true
			}
		case "int":
			if strings.HasPrefix(rawType, "int32") || strings.HasPrefix(rawType, "int64") || strings.HasPrefix(rawType, "objectId") {
				return true
			}
		case "long":
			if strings.HasPrefix(rawType, "int64") {
				return true
			}
		case "double", "decimal":
			if strings.HasPrefix(rawType, "double") || strings.HasPrefix(rawType, "decimal") {
				return true
			}
		case "bool":
			if strings.HasPrefix(rawType, "bool") {
				return true
			}
		case "date":
			if strings.HasPrefix(rawType, "date") {
				return true
			}
		case "object":
			if strings.HasPrefix(rawType, "object") || strings.Contains(rawType, "已折叠") {
				return true
			}
		case "array":
			if strings.HasPrefix(rawType, "array") {
				return true
			}
		}
	}
	return false
}

func bsonTypeName(t BSONType) string {
	if n, ok := bsonTypeNames[t]; ok {
		return n
	}
	return "unknown"
}

// normalizeBson 归一化粗类型（跨源统计）。
func normalizeBson(raw string) string {
	switch {
	case strings.HasPrefix(raw, "objectId"):
		return "id"
	case strings.HasPrefix(raw, "string"):
		return "string"
	case strings.HasPrefix(raw, "int"), strings.HasPrefix(raw, "long"):
		return "int"
	case strings.HasPrefix(raw, "double"), strings.HasPrefix(raw, "decimal"):
		return "float"
	case strings.HasPrefix(raw, "date"):
		return "datetime"
	case strings.HasPrefix(raw, "bool"):
		return "bool"
	default:
		return raw
	}
}

// --- validator（§4.6） ---

type schemaField struct {
	BsonType    string
	Description string
}

func parseJSONSchema(js bson.M, out map[string]schemaField, required *[]string) {
	if req, ok := js["required"].(bson.A); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				*required = append(*required, s)
			}
		}
	}
	props, _ := js["properties"].(bson.M)
	parseSchemaProps("", props, out)
}

func parseSchemaProps(prefix string, props bson.M, out map[string]schemaField) {
	for name, raw := range props {
		p, ok := raw.(bson.M)
		if !ok {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		bt, _ := p["bsonType"]
		desc, _ := p["description"].(string)
		sf := schemaField{Description: desc}
		switch t := bt.(type) {
		case string:
			sf.BsonType = t
		case bson.A:
			var parts []string
			for _, e := range t {
				if s, ok := e.(string); ok {
					parts = append(parts, s)
				}
			}
			sf.BsonType = strings.Join(parts, "|")
		}
		out[path] = sf
		if sub, ok := p["properties"].(bson.M); ok {
			parseSchemaProps(path, sub, out)
		}
	}
}

// --- 视图 pipeline（§4.4） ---

func pipelineSummary(pipeline bson.A) string {
	var stages []string
	for _, s := range pipeline {
		if m, ok := s.(bson.M); ok {
			for k := range m {
				stages = append(stages, "["+k+"]")
			}
		}
	}
	return strings.Join(stages, " → ")
}

func pipelineDetails(pipeline bson.A) string {
	b, _ := bson.MarshalExtJSON(pipeline, false, false)
	return string(b)
}
