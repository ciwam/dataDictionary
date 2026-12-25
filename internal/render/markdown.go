// Package render 将 model.Catalog 渲染为 Markdown 文档。
package render

import (
	"fmt"
	"strings"
	"unicode"

	"datadict/internal/model"
)

// mdEscape Markdown 表格单元格转义（§8.5）：管道符转义、换行替换为空格。
func mdEscape(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

// truncateComment 按 rune 截断（§8.5），追加 … 且不超上限。
func truncateComment(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	return string(runes[:max-1]) + "…"
}

// githubSlug GitHub 锚点 slug（github-slugger 语义）。
// 小写、空格转 -、剔除标点符号（含全角标点）。
func githubSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r == ' ' || r == '\t':
			b.WriteByte('-')
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			// 标点剔除（全角括号 FF08/FF09、全角冒号 FF1A 等均落在 IsPunct 或被跳过）
			if !isRemovedRune(r) {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// isRemovedRune github-slugger 正则定义内被剔除的字符（含全角标点区间）。
func isRemovedRune(r rune) bool {
	if unicode.IsPunct(r) || unicode.IsSymbol(r) {
		return true
	}
	// 全角标点区间（github-slugger 的 \u2000-\u206F 与 \u2C00-\u2FEF 等价近似：
	// 核心是全角括号 FF08-FF09、全角冒号 FF1A 等常见中文标点）
	switch {
	case r >= 0xFF01 && r <= 0xFF0F, // ！＂＃＄％＆＇（）＊＋，－．／
		r >= 0xFF1A && r <= 0xFF20,                // ：；＜＝＞？＠
		r >= 0xFF3B && r <= 0xFF40,                // ［＼］＾＿｀
		r >= 0xFF5B && r <= 0xFF65,                // ｛｜｝～
		r == 0x3000 || r == 0x3001 || r == 0x3002, // 全角空格、、。
		r >= 0x3008 && r <= 0x3011,                // 《〉〈〉【】
		r >= 0x2018 && r <= 0x201F,                // 引号
		r == 0x00B7 || r == 0x2026 || r == 0x2014 || r == 0x2013:
		return true
	}
	return false
}

// SourceGroup 按数据源聚合的分组（渲染输入）。
type SourceGroup struct {
	Label     string
	Type      string
	Databases []model.Database
}

// buildGroups 把 Catalog.Databases 按 Source 聚合。
func buildGroups(catalog *model.Catalog) []SourceGroup {
	bySource := map[string]*SourceGroup{}
	var order []string
	for _, db := range catalog.Databases {
		g, ok := bySource[db.Source]
		if !ok {
			endpoint := db.Extra[model.ExtraEndpoint]
			g = &SourceGroup{
				Label: typeLabel(db.Type) + " · " + db.Source,
				Type:  db.Type,
			}
			if endpoint != "" {
				g.Label += "（" + endpoint + "）"
			}
			bySource[db.Source] = g
			order = append(order, db.Source)
		}
		g.Databases = append(g.Databases, db)
	}
	var out []SourceGroup
	for _, s := range order {
		out = append(out, *bySource[s])
	}
	return out
}

func typeLabel(t string) string {
	switch t {
	case "mysql":
		return "MySQL"
	case "mongo":
		return "MongoDB"
	case "redis":
		return "Redis"
	case "es":
		return "Elasticsearch"
	default:
		return strings.ToUpper(t)
	}
}

// fileNameSlug 数据源名 → 文件名 slug：小写、[a-z0-9_-] 白名单；非 ASCII 兜底 source-<n>。
func fileNameSlug(name string, index int) string {
	var b strings.Builder
	valid := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			valid = true
		case r == '-' || r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '.':
			b.WriteByte('-')
		default:
			// 非 ASCII（中文等）不写入
		}
	}
	s := b.String()
	if !valid {
		return fmt.Sprintf("source-%d", index+1)
	}
	return strings.Trim(s, "-")
}

// mongoDisplayPath Mongo 字段路径展示：indent=true 时按路径深度（以 '.' 与
// 数组层 [] 计）渲染树形缩进前缀，保留完整路径便于检索。
func mongoDisplayPath(indent bool, name string) string {
	if !indent {
		return name
	}
	depth := strings.Count(name, ".") + strings.Count(name, "[]")
	if depth == 0 {
		return name
	}
	return strings.Repeat("　", depth) + "└ " + name
}
