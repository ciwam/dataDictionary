// Package model 定义统一元数据模型：四种数据源的采集结果都归一到这里。
package model

import "time"

// Catalog 是一次采集的顶层结果：所有数据源的快照。
type Catalog struct {
	GeneratedAt time.Time  `json:"generatedAt"`
	Databases   []Database `json:"databases"`
}

// Database 统一表示一个"库"：
//   - MySQL -> database/schema
//   - Mongo -> database
//   - Redis -> 逻辑实例按 db index 拆分（db0/db1…）
//   - ES    -> 集群（或按分组策略拆分）
type Database struct {
	Source  string // 数据源名称（对应 config 里的 name）
	Type    string // "mysql" | "mongo" | "redis" | "es"
	Name    string // 库名 / 实例名 / 集群名
	Charset string // MySQL: utf8mb4；其他类型为空
	Comment string // MySQL: 无（SCHEMATA 无 schema 级注释）；ES: 集群描述
	Extra   map[string]string
	Tables  []Table
}

// Table 统一表示"表"：MySQL=table、Mongo=collection、ES=index、Redis=键前缀逻辑表。
type Table struct {
	Name          string
	Type          string // "table" | "view" | "collection" | "index" | "key-prefix"
	Engine        string // MySQL: InnoDB；Redis: 主键类型如 "hash (encoding: listpack)"
	RowCount      int64  // 行数估计（-1 表示未知/不可估计）
	RowCountExact bool   // true=精确值（如 ES doc count），false=估算
	SizeBytes     int64
	Comment       string
	Extra         map[string]string
	Columns       []Column
	Indexes       []Index
	ForeignKeys   []ForeignKey // MySQL 外键；其他数据源为空
}

// ForeignKey 表示一条外键约束（MySQL KEY_COLUMN_USAGE 映射）。
// 复合外键时 Columns / RefColumns 按 ORDINAL_POSITION 排序对齐。
type ForeignKey struct {
	Name       string
	Columns    []string
	RefTable   string
	RefColumns []string
}

// Column 统一"字段"：MySQL=列、Mongo=扁平点路径字段、ES=mapping 字段、Redis=推断字段。
type Column struct {
	Name       string // 列名 / 扁平字段路径，如 "address.city"
	DataType   string // 归一化粗类型（跨源统计用）
	RawType    string // 「类型」列展示串（模板直接渲染）
	Nullable   bool
	Default    string // 默认值文本；与 DefaultSet 配合三态区分
	DefaultSet bool
	PrimaryKey bool
	Comment    string
	Extra      map[string]string
}

// Index 统一索引记录；ES 不产出（倒排结构不映射到本模型）。
type Index struct {
	Name    string
	Columns []string // 参与索引的列/字段（可含方向后缀如 "col (DESC)"）
	Unique  bool
	Primary bool
	Method  string // MySQL: BTREE/HASH/FULLTEXT/RTREE；Mongo: BTREE/TTL/WILDCARD
	Extra   map[string]string
}

// ExtraKey 常量：跨包使用的 Extra 键名约定。
const (
	ExtraTypeBadge       = "type_badge"        // 表标题后的类型徽标（view/timeseries）
	ExtraMetaLine        = "meta_line"         // 标题下的说明引用行（blockquote）
	ExtraFooterLine      = "footer_line"       // 表尾引用行（行数估计等）
	ExtraFkLines         = "fk_lines"          // MySQL 外键小节预拼行
	ExtraLlmSummary      = "llm_summary"       // 表末机器可读摘要（LLM 对比用，人工读表格）
	ExtraLlmToc          = "llm_toc"           // 库级表清单速览（LLM 导航用）
	ExtraUnit            = "unit"              // 库标题量词（"张表"/"个集合"）
	ExtraEndpoint        = "endpoint"          // 数据源连接标识 host:port
	ExtraKey             = "key"               // 列键标志（PK/UK/IDX/MUL）
	ExtraNullableCell    = "nullable_cell"     // 可空列预置占位（ES 置 "—"）
	ExtraMultiFieldsNote = "multi_fields_note" // ES multi-fields 备注
	ExtraEsType          = "es_type"           // ES 原始 type
	ExtraPath            = "path"              // ES 字段原始路径
	ExtraNote            = "note"              // Mongo _id_ 默认索引标注
	ExtraKind            = "kind"              // Mongo object/array 节点标记
	ExtraOccurrence      = "occurrence"        // Mongo 字段出现频率 "152/200"
	ExtraClusterNodes    = "cluster_nodes"     // Redis cluster 拓扑
	ExtraDynamic         = "dynamic"           // ES 动态映射标注
	ExtraAliases         = "aliases"           // ES 索引别名
	ExtraTemplate        = "template"          // ES 命中模板
	ExtraPipeline        = "pipeline"          // Mongo 视图 pipeline 折叠块
	ExtraPartitionNote   = "partition_note"    // MySQL 同构分表合并说明
)
