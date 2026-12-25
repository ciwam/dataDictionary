// Package mongo 实现 MongoDB 元数据采集（v1 驱动，服务端 3.6+）。
package mongo

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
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
	source.Register("mongo", func(ctx context.Context, cfg config.DataSource) (source.DataSource, error) {
		return newCollector(ctx, cfg, config.MongoDefaults{}, nil), nil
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

func (c *collector) Name() string { return c.name }
func (c *collector) Type() string { return "mongo" }

func (c *collector) uri() string {
	if c.cfg.URL != "" {
		return c.cfg.URL
	}
	uri := fmt.Sprintf("mongodb://%s:%s@%s:%d", c.cfg.User, c.cfg.Password, c.cfg.Host, c.cfg.Port)
	authSource := c.cfg.AuthSource
	if authSource == "" {
		authSource = "admin"
	}
	uri += "/?authSource=" + authSource
	if c.cfg.TLS != nil && *c.cfg.TLS {
		uri += "&tls=true"
	}
	return uri
}

func (c *collector) connect(ctx context.Context) (*mongo.Client, error) {
	if c.client != nil {
		return c.client, nil
	}
	opts := options.Client().ApplyURI(c.uri()).
		SetConnectTimeout(5 * time.Second).
		SetServerSelectionTimeout(5 * time.Second).
		SetAppName("data-dictionary")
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

func (c *collector) Ping(ctx context.Context) error {
	_, err := c.connect(ctx)
	return err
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

	for _, ci := range colls {
		scope := "database=" + name + "/table=" + ci.Name
		tbl, err := c.collectCollection(ctx, db, name, ci.Name, ci.Type, ci.Options)
		if err != nil {
			if ctx.Err() != nil {
				report(scope, err)
				break
			}
			report(scope, err)
			continue
		}
		dbModel.Tables = append(dbModel.Tables, *tbl)
	}
	return dbModel, nil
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
		}
		tbl.Comment = fmt.Sprintf("视图，源集合 %s", viewOn)
		if !c.defs.SampleViews {
			// 视图默认不采样；行数尝试统计
			n := c.countColl(ctx, coll, true)
			tbl.RowCount = n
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

	// 行数
	tbl.RowCount = c.countColl(ctx, coll, false)
	if tbl.RowCount < 0 {
		tbl.RowCount = -1
	}

	// validator（$jsonSchema，§4.6）
	schemaFields := map[string]schemaField{}
	var requiredFields []string
	if v, ok := collOpts["validator"]; ok {
		if vm, ok := v.(bson.M); ok {
			if js, ok := vm["$jsonSchema"].(bson.M); ok {
				parseJSONSchema(js, schemaFields, &requiredFields)
				tbl.Extra["validator"] = "是"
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

	docs, sampled, err := c.sampleDocs(sampleCtx, coll, sampleSize, collType == "view")
	if err != nil {
		return nil, fmt.Errorf("sample: %w", err)
	}
	if sampled == 0 && collType != "view" {
		tbl.Comment = "空集合（无样本，字段未知）"
		return tbl, nil
	}

	stats := map[string]*FieldStat{}
	for _, doc := range docs {
		flatten("", doc, stats, 0, c.defs.MaxDepth, c.defs.ExpandObjects)
	}
	tbl.Columns = statsToColumns(stats, sampled, schemaFields, requiredFields)

	// meta_line（§8.4 统一措辞）
	totalEst := tbl.RowCount
	if totalEst <= 0 {
		tbl.Extra[model.ExtraMetaLine] = fmt.Sprintf("> 文档采样：%d 条，字段结构仅供参考 ｜ 出现率 < 100%% 的字段标记为可空 ｜ 嵌套展开深度：%d", sampled, c.defs.MaxDepth)
	} else {
		tbl.Extra[model.ExtraMetaLine] = fmt.Sprintf("> 文档采样：%d/%d 条，字段结构仅供参考 ｜ 出现率 < 100%% 的字段标记为可空 ｜ 嵌套展开深度：%d", sampled, totalEst, c.defs.MaxDepth)
	}

	// 索引（§4.2）
	tbl.Indexes = c.listIndexes(ctx, coll)

	// footer（§4.5）
	if tbl.RowCount >= 0 {
		if c.exactCount() {
			tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 文档数：%d", tbl.RowCount)
			tbl.RowCountExact = true
		} else {
			tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 文档数：约 %d ｜ 平均文档大小：%s ｜ 存储大小：%s", tbl.RowCount, humanSize(coll), humanSize(coll))
		}
	}
	return tbl, nil
}

func (c *collector) exactCount() bool {
	if c.cfg.ExactCount != nil {
		return *c.cfg.ExactCount
	}
	return c.defs.ExactCount
}

// countColl 行数：默认 estimatedDocumentCount；exact 模式 CountDocuments（>1e7 回退）。
func (c *collector) countColl(ctx context.Context, coll *mongo.Collection, view bool) int64 {
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var n int64
	var err error
	if view {
		n, err = coll.CountDocuments(ctx2, bson.M{})
		if err != nil {
			return -1
		}
		return n
	}
	if c.exactCount() {
		est, estErr := coll.EstimatedDocumentCount(ctx2)
		if estErr == nil && est > 10000000 {
			return est // 过大回退估算
		}
		n, err = coll.CountDocuments(ctx2, bson.M{})
		if err == nil {
			return n
		}
		return est
	}
	n, err = coll.EstimatedDocumentCount(ctx2)
	if err != nil {
		return -1
	}
	return n
}

// sampleDocs 采样文档（§4.3.1）：默认 $sample；视图/超占比回退 find。
func (c *collector) sampleDocs(ctx context.Context, coll *mongo.Collection, size int, isView bool) ([]bson.M, int64, error) {
	var docs []bson.M
	if c.cfg.SampleMode == "aggregate" && !isView {
		pipe := mongo.Pipeline{{{Key: "$sample", Value: bson.M{"size": size}}}}
		cur, err := coll.Aggregate(ctx, pipe, options.Aggregate().SetBatchSize(100))
		if err == nil {
			docs, err = drainCursor(cur, ctx)
			if err == nil && len(docs) > 0 {
				return docs, int64(len(docs)), nil
			}
		}
		// $sample 失败回退 find
	}
	cur, err := coll.Find(ctx, bson.M{}, options.Find().SetLimit(int64(size)).SetBatchSize(100))
	if err != nil {
		return nil, 0, err
	}
	docs, err = drainCursor(cur, ctx)
	if err != nil {
		return nil, 0, err
	}
	return docs, int64(len(docs)), nil
}

func drainCursor(cur *mongo.Cursor, ctx context.Context) ([]bson.M, error) {
	defer cur.Close(ctx)
	var out []bson.M
	for cur.Next(ctx) {
		var doc bson.M
		if err := cur.Decode(&doc); err != nil {
			continue
		}
		out = append(out, doc)
	}
	return out, cur.Err()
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
		var idx bson.M
		if err := cur.Decode(&idx); err != nil {
			continue
		}
		name, _ := idx["name"].(string)
		key, _ := idx["key"].(bson.M)
		mi := model.Index{Name: name, Extra: map[string]string{}, Columns: []string{}}
		if u, ok := idx["unique"].(bool); ok {
			mi.Unique = u
		}
		method := "BTREE"
		if _, ttl := idx["expireAfterSeconds"]; ttl {
			method = "TTL"
		}
		for k := range key {
			if strings.Contains(k, "$**") {
				method = "WILDCARD"
			}
		}
		mi.Method = method
		// key 是 bson.M 无序；按排序后拼方向（稳定输出）
		var fields []string
		for f := range key {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		for _, f := range fields {
			dir := "ASC"
			if v, ok := key[f].(int32); ok && v < 0 {
				dir = "DESC"
			} else if v, ok := key[f].(float64); ok && v < 0 {
				dir = "DESC"
			}
			mi.Columns = append(mi.Columns, fmt.Sprintf("%s (%s)", f, dir))
		}
		if name == "_id_" {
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
	Path       string
	Types      map[BSONType]int64
	Count      int64
	MaxDepth   int
	Extra      map[string]string
	ElemTypes  map[BSONType]int64 // 数组元素类型（数组层路径用）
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
func statsToColumns(stats map[string]*FieldStat, sampled int64, schema map[string]schemaField, required []string) []model.Column {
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
	requiredPrefix := map[string]bool{}
	for r := range requiredSet {
		// required 的顶层字段
		requiredPrefix[r] = true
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
					comment = fmt.Sprintf("（嵌套超过 %d 层，%s 个子字段）", 3, children)
				}
			} else {
				comment = fmt.Sprintf("（嵌套 %s 个子字段）", st.Extra["children"])
			}
			if comment == "（嵌套  个子字段）" {
				comment = "（嵌套子字段）"
			}
		}
		if sf, ok := schema[p]; ok && sf.Description != "" {
			if comment != "" {
				comment += "；" + sf.Description
			} else {
				comment = sf.Description
			}
		}
		col := model.Column{
			Name:     p,
			RawType:  rawType,
			DataType: normalizeBson(rawType),
			Nullable: nullable,
			Comment:  comment,
			Extra: map[string]string{
				model.ExtraOccurrence: fmt.Sprintf("%d/%d", st.Count, sampled),
				model.ExtraKind:       st.Extra[model.ExtraKind],
			},
		}
		if requiredSet[p] {
			col.Nullable = false
			col.Comment = strings.TrimPrefix(col.Comment, "")
			if col.Comment != "" {
				col.Comment += "（schema required）"
			} else {
				col.Comment = "（schema required）"
			}
		}
		if p == "_id" {
			col.PrimaryKey = true
		}
		if st.Extra["folded"] == "true" {
			col.Extra["folded"] = "true"
		}
		_ = requiredPrefix
		out = append(out, col)
	}
	return out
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

func humanSize(coll *mongo.Collection) string {
	// 简化：从 $collStats 获取太重，此处返回占位
	return "—"
}
