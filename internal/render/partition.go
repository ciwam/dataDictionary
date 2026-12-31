// MySQL 同构分表合并（渲染层）：按月分表（如 t_user_stat_dept_202504 ~
// t_user_stat_dept_203612）结构完全相同时合并为一张逻辑表展示，行数合计。
// 调用方须保证只影响渲染副本（mergeDatabasesForRender），采集模型原样保留。
package render

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"datadict/internal/model"
)

// monthSuffixRe 表名 = 非空前缀 + 6 位数字后缀。前缀不贪婪（后缀必须恰好
// 6 位收尾），另在 splitMonthSuffix 里要求前缀不以数字结尾，避免
// t_x_20250404（YYYYMMDD 日期后缀）被误切成 t_x_2025 + 040404。
var monthSuffixRe = regexp.MustCompile(`^(.+?)(\d{6})$`)

// splitMonthSuffix 判断表名是否为「前缀 + YYYYMM 月份」形态。
func splitMonthSuffix(name string) (prefix, suffix string, ok bool) {
	m := monthSuffixRe.FindStringSubmatch(name)
	if m == nil {
		return "", "", false
	}
	prefix, suffix = m[1], m[2]
	if last := prefix[len(prefix)-1]; last >= '0' && last <= '9' {
		return "", "", false
	}
	y, err1 := strconv.Atoi(suffix[:4])
	mo, err2 := strconv.Atoi(suffix[4:])
	if err1 != nil || err2 != nil || y < 2000 || y > 2099 || mo < 1 || mo > 12 {
		return "", "", false
	}
	return prefix, suffix, true
}

// partitionSignature 表结构指纹：引擎 + 列定义 + 索引（索引名不含——分表
// 索引名通常内嵌表名，如 t_x_cid_index vs t_y_cid_index，按列集/唯一性/方法
// 比较）。引擎参与比较：中途 DDL 换存储引擎（InnoDB→MyISAM）属结构漂移，
// 不应被合并掩盖。列级 collation 未入模型（COLUMN_TYPE 不含），此类漂移
// 检测不到，属已知局限。外键不参与：含外键的表直接不参与合并（外键引用名
// 按表各不相同，合并后失真）。
func partitionSignature(t *model.Table) string {
	var b strings.Builder
	fmt.Fprintf(&b, "E|%s\n", t.Engine)
	for _, c := range t.Columns {
		fmt.Fprintf(&b, "C|%s|%s|%v|%v|%s|%v|%s|%s\n",
			c.Name, c.RawType, c.Nullable, c.DefaultSet, c.Default,
			c.PrimaryKey, c.Extra[model.ExtraKey], c.Comment)
	}
	for _, idx := range t.Indexes {
		fmt.Fprintf(&b, "I|%v|%v|%s|%s\n",
			idx.Primary, idx.Unique, idx.Method, strings.Join(idx.Columns, ","))
	}
	return b.String()
}

// mergeDatabasesForRender 渲染前对 catalog 的库做分表合并。在副本上操作：
// Tables 切片浅拷贝（成员表本身不被修改，只从输出序列移除），catalog 原始
// 采集模型保持完整（--dump-model 输出的 model.json 不丢失分表明细）。
func mergeDatabasesForRender(catalog *model.Catalog) {
	for i := range catalog.Databases {
		db := &catalog.Databases[i]
		if db.Type != "mysql" {
			continue
		}
		tables := make([]model.Table, len(db.Tables))
		copy(tables, db.Tables)
		db.Tables = tables
		mergePartitionTables(db)
	}
}

// mergePartitionTables 对库内满足「前缀+YYYYMM 命名、结构签名一致、无外键、
// ≥2 张」的分组表合并为一张逻辑表（名称 前缀*），放在首个成员的位置。
// 同前缀但结构签名不同的分组各自独立判断（结构漂移不被合并掩盖）。
// 前置条件：db.Tables 已是可改写的副本。
func mergePartitionTables(db *model.Database) {
	type gk struct{ prefix, sig string }
	groups := map[gk][]int{}
	for i := range db.Tables {
		t := &db.Tables[i]
		if t.Type != "table" || len(t.ForeignKeys) > 0 || len(t.Columns) == 0 {
			continue
		}
		prefix, _, ok := splitMonthSuffix(t.Name)
		if !ok {
			continue
		}
		sig := partitionSignature(t)
		k := gk{prefix, sig}
		groups[k] = append(groups[k], i)
	}
	if len(groups) == 0 {
		return
	}
	// 库名下真实存在与逻辑表同名的表（前缀*，MySQL 反引号标识符合法含 *）
	// 时该逻辑表放弃合并，避免输出重名（目录与锚点重复）
	logical := map[string]bool{}
	for k := range groups {
		if len(groups[k]) >= 2 {
			logical[k.prefix+"*"] = true
		}
	}
	groupOf := map[int]gk{}
	for k, idxs := range groups {
		for _, i := range idxs {
			groupOf[i] = k
		}
	}
	blocked := map[string]bool{}
	for i := range db.Tables {
		if _, isMember := groupOf[i]; isMember {
			continue
		}
		if logical[db.Tables[i].Name] {
			blocked[db.Tables[i].Name] = true
		}
	}
	// 同前缀的结构分组数（用于漂移提示）
	groupsPerPrefix := map[string]int{}
	for k := range groups {
		groupsPerPrefix[k.prefix]++
	}

	emitted := map[string]bool{} // 已输出的逻辑表名（含未合并的原表名），防重名覆盖
	merged := map[gk]bool{}      // 该分组已输出合并表，后续成员直接跳过
	out := make([]model.Table, 0, len(db.Tables))
	for i := range db.Tables {
		k, isMember := groupOf[i]
		if !isMember || len(groups[k]) < 2 || blocked[k.prefix+"*"] {
			emitted[db.Tables[i].Name] = true
			out = append(out, db.Tables[i])
			continue
		}
		if merged[k] {
			continue
		}
		if emitted[k.prefix+"*"] {
			// 同前缀出现两个结构分组且都满足合并条件：第二个分组放弃合并，
			// 成员表原样输出（重名逻辑表会让目录与锚点错乱）
			emitted[db.Tables[i].Name] = true
			out = append(out, db.Tables[i])
			continue
		}
		emitted[k.prefix+"*"] = true
		merged[k] = true
		out = append(out, buildMergedPartitionTable(db, k.prefix, groups[k], groupsPerPrefix[k.prefix]))
	}
	db.Tables = out
}

// buildMergedPartitionTable 以首个成员为模板构建合并逻辑表。
// driftedGroups：同前缀的结构分组总数（>1 时说明还有同前缀分表因结构不同
// 未合并，须在说明行明示，避免读者把标注范围误读为全部同前缀表）。
func buildMergedPartitionTable(db *model.Database, prefix string, idxs []int, driftedGroups int) model.Table {
	first := &db.Tables[idxs[0]]
	m := model.Table{
		Name:    prefix + "*",
		Type:    "table",
		Engine:  first.Engine,
		Comment: first.Comment,
		Columns: make([]model.Column, len(first.Columns)),
		Indexes: make([]model.Index, len(first.Indexes)),
		Extra:   map[string]string{},
	}
	for i, c := range first.Columns {
		c.Extra = map[string]string{}
		for kk, vv := range first.Columns[i].Extra {
			c.Extra[kk] = vv
		}
		m.Columns[i] = c
	}
	copy(m.Indexes, first.Indexes)

	var rows int64
	unknown := 0
	allExact := true
	minSuf, maxSuf := "", ""
	for n, i := range idxs {
		t := &db.Tables[i]
		suf := t.Name[len(prefix):]
		if n == 0 || suf < minSuf {
			minSuf = suf
		}
		if n == 0 || suf > maxSuf {
			maxSuf = suf
		}
		if t.RowCount < 0 {
			unknown++
		} else {
			rows += t.RowCount
		}
		if !t.RowCountExact {
			allExact = false
		}
		m.SizeBytes += t.SizeBytes
	}
	n := len(idxs)
	if unknown == n {
		// 全部成员无统计信息：行数未知而非 0（未知≠0，TOC 与摘要按 —/缺失呈现）
		m.RowCount = -1
		m.RowCountExact = false
	} else {
		m.RowCount = rows
		// 估算值合计仍是估算；仅当全部成员为精确值（COUNT(*)）时合计才精确
		m.RowCountExact = allExact
	}

	var note strings.Builder
	fmt.Fprintf(&note, "> 按月分表：命名模式 `%sYYYYMM`（%s–%s），共 %d 张分表，结构完全相同；行数为各分表合计", prefix, minSuf, maxSuf, n)
	if driftedGroups > 1 {
		fmt.Fprintf(&note, "。注意：另有同前缀分表结构不同（如版本升级加列），未合并、单独列出，注意区分")
	}
	m.Extra[model.ExtraMetaLine] = note.String()
	if unknown == n {
		m.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数：未知（%d 张分表均无统计信息；information_schema 估算不可得）", n)
	} else if unknown > 0 {
		m.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数合计：约 %d（%d 张分表求和，另有 %d 张无统计信息未计入；information_schema 误差可达 ±40%%）", rows, n-unknown, unknown)
	} else {
		exact := ""
		if m.RowCountExact {
			exact = "（COUNT 合计，精确）"
		}
		m.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数合计：约 %d%s（%d 张分表求和，information_schema 误差可达 ±40%%）", rows, exact, n)
	}
	return m
}
