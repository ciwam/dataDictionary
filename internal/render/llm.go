// Package render 的 LLM 辅助层：在渲染时为统一模型生成机器可读摘要。
// 对四种数据源通用（模型已归一），与人类可读的表格输出并存。
package render

import (
	"fmt"
	"strings"

	"datadict/internal/model"
)

// buildLlmSummary 把一张表的字段/索引/外键预拼为紧凑的 YAML 风格摘要块。
// 设计目标：大模型逐 token 读取效率高、字段间关系（列↔索引↔外键）在
// 同一结构内自包含、无表格转义噪声。人工阅读仍以表格为准。
func buildLlmSummary(tbl *model.Table) string {
	var b strings.Builder
	b.WriteString("**机器可读摘要**（供 LLM 对比，人工以表格为准）：\n")
	fmt.Fprintf(&b, "```yaml\n表: %s\n", tbl.Name)
	if tbl.Comment != "" {
		fmt.Fprintf(&b, "说明: %s\n", tbl.Comment)
	}
	fmt.Fprintf(&b, "类型: %s\n", tbl.Type)
	if tbl.RowCount >= 0 {
		if tbl.RowCountExact {
			fmt.Fprintf(&b, "行数: %d (精确)\n", tbl.RowCount)
		} else {
			fmt.Fprintf(&b, "行数: 约%d\n", tbl.RowCount)
		}
	}
	if tbl.Engine != "" {
		fmt.Fprintf(&b, "引擎: %s\n", tbl.Engine)
	}
	// 字段：单行紧凑定义
	b.WriteString("字段:\n")
	for _, col := range tbl.Columns {
		fmt.Fprintf(&b, "  - %s: %s\n", col.Name, col.RawType)
		if col.Nullable {
			b.WriteString("    可空: true\n")
		}
		if col.DefaultSet {
			fmt.Fprintf(&b, "    默认: %s\n", col.Default)
		}
		if col.PrimaryKey {
			b.WriteString("    主键: true\n")
		}
		if k := col.Extra[model.ExtraKey]; k != "" && !col.PrimaryKey {
			fmt.Fprintf(&b, "    键: %s\n", k)
		}
		if col.Comment != "" {
			fmt.Fprintf(&b, "    注释: %s\n", col.Comment)
		}
	}
	// 索引
	if len(tbl.Indexes) > 0 {
		b.WriteString("索引:\n")
		for _, idx := range tbl.Indexes {
			uniq := ""
			if idx.Unique {
				uniq = ", 唯一"
			}
			if idx.Primary {
				fmt.Fprintf(&b, "  - 主键: (%s), %s\n", strings.Join(idx.Columns, ", "), idx.Method)
			} else {
				fmt.Fprintf(&b, "  - %s: (%s), %s%s\n", idx.Name, strings.Join(idx.Columns, ", "), idx.Method, uniq)
			}
		}
	}
	// 外键
	if len(tbl.ForeignKeys) > 0 {
		b.WriteString("外键:\n")
		for _, fk := range tbl.ForeignKeys {
			fmt.Fprintf(&b, "  - %s: (%s) -> %s(%s)\n", fk.Name, strings.Join(fk.Columns, ", "), fk.RefTable, strings.Join(fk.RefColumns, ", "))
		}
	}
	b.WriteString("```")
	return b.String()
}

// buildDbToc 库级表清单速览（紧凑表格：表名/说明/行数）。
// LLM 先查目录定位表、再读对应明细，避免全量扫描。
func buildDbToc(tables []model.Table) string {
	var b strings.Builder
	b.WriteString("**表清单速览**（表名 ｜ 说明 ｜ 行数）：\n")
	b.WriteString("| 表名 | 说明 | 行数 |\n|------|------|-----:|\n")
	for _, t := range tables {
		rows := "—"
		if t.RowCount >= 0 {
			if t.RowCountExact {
				rows = fmt.Sprintf("%d", t.RowCount)
			} else {
				rows = fmt.Sprintf("约%d", t.RowCount)
			}
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", t.Name, t.Comment, rows)
	}
	return strings.TrimRight(b.String(), "\n")
}

// annotateLlm 渲染前为 Catalog 中每个库/表生成 LLM 辅助块（写入 Extra）。
func annotateLlm(catalog *model.Catalog) {
	for di := range catalog.Databases {
		db := &catalog.Databases[di]
		if db.Extra == nil {
			db.Extra = map[string]string{}
		}
		if len(db.Tables) > 0 {
			db.Extra[model.ExtraLlmToc] = buildDbToc(db.Tables)
		}
		for ti := range db.Tables {
			tbl := &db.Tables[ti]
			if tbl.Extra == nil {
				tbl.Extra = map[string]string{}
			}
			tbl.Extra[model.ExtraLlmSummary] = buildLlmSummary(tbl)
		}
	}
}
