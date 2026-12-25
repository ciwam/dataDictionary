package render

import (
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"datadict/internal/model"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

// Options 渲染选项。
type Options struct {
	Title            string
	Version          string
	NoTrunc          bool
	EmitFullComments bool
	GeneratedAt      time.Time
}

// Renderer Markdown 渲染器。
type Renderer struct {
	opts Options
	tmpl *template.Template
}

// New 构建渲染器并解析模板。
func New(opts Options) (*Renderer, error) {
	funcMap := template.FuncMap{
		// 管道约定：trunc 的参数序为 (max, s)
		"trunc": func(max int, s string) string { return truncateComment(s, max) },
		"slug":  githubSlug,
		"yesno": func(b bool) string {
			if b {
				return "是"
			}
			return "否"
		},
		"esc": mdEscape,
		"nullableCell": func(c model.Column) string {
			if v, ok := c.Extra[model.ExtraNullableCell]; ok {
				return v
			}
			if c.Nullable {
				return "是"
			}
			return "否"
		},
		"defaultCell": func(c model.Column) string {
			if !c.DefaultSet {
				return "无"
			}
			if c.Default == "" {
				return "''"
			}
			return c.Default
		},
		"keyFlag": func(c model.Column) string { return c.Extra[model.ExtraKey] },
		"joinKey": func(sep string, keys []string) string { return strings.Join(keys, sep) },
		"default": func(def, s string) string {
			if s == "" {
				return def
			}
			return s
		},
	}
	tmpl, err := template.New("root").Funcs(funcMap).ParseFS(templateFS, "templates/*.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	// 为无独立模板的类型补 define 薄别名
	for _, typ := range []string{"mysql", "es"} {
		if tmpl.Lookup("table_"+typ) == nil {
			def := fmt.Sprintf(`{{define "table_%s"}}{{template "table" .}}{{end}}`, typ)
			if _, err := tmpl.New("alias_" + typ).Parse(def); err != nil {
				return nil, err
			}
		}
	}
	return &Renderer{opts: opts, tmpl: tmpl}, nil
}

// tableTemplate 按数据源类型选定分节模板，缺失回退默认 "table"。
func tableTemplate(t *template.Template, dsType string) *template.Template {
	if tt := t.Lookup("table_" + dsType); tt != nil {
		return tt
	}
	return t.Lookup("table")
}

// renderDoc 渲染一个数据源分组（H2 → H3 → H4 表小节）。
func (r *Renderer) renderDoc(g SourceGroup, w io.Writer) error {
	if err := r.tmpl.ExecuteTemplate(w, "group_head", g); err != nil {
		return err
	}
	for _, db := range g.Databases {
		if err := r.tmpl.ExecuteTemplate(w, "db_head", db); err != nil {
			return err
		}
		tableTmpl := tableTemplate(r.tmpl, g.Type)
		for i := range db.Tables {
			if err := tableTmpl.Execute(w, &db.Tables[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Render 生成全部文档到 outDir：单文件或按数据源分文件 + index.md。
// 原子写入：先写 outDir/.tmp/ 再 rename（§8.4）。
func (r *Renderer) Render(catalog *model.Catalog, outDir string, singleFile *bool) (files []string, err error) {
	groups := buildGroups(catalog)

	// 自动切换：未显式配置 single_file 时按阈值判定（表数 ≥200 或预估行数 >2 万）
	useSingle := false
	if singleFile != nil {
		useSingle = *singleFile
	} else {
		totalTables := 0
		totalRows := int64(0)
		for _, g := range groups {
			for _, db := range g.Databases {
				totalTables += len(db.Tables)
				for _, t := range db.Tables {
					if t.RowCount > 0 {
						totalRows += t.RowCount
					}
				}
			}
		}
		useSingle = totalTables < 200 && totalRows <= 20000
	}

	tmpDir := filepath.Join(outDir, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	if useSingle {
		f := "data-dictionary.md"
		path := filepath.Join(tmpDir, f)
		file, err := os.Create(path)
		if err != nil {
			return nil, err
		}
		if err := r.writeDocHeader(file, catalog, groups); err != nil {
			file.Close()
			return nil, err
		}
		for _, g := range groups {
			if err := r.renderDoc(g, file); err != nil {
				file.Close()
				return nil, err
			}
		}
		if r.opts.EmitFullComments {
			writeFullComments(file, groups)
		}
		file.Close()
		// rename 到位
		dst := filepath.Join(outDir, f)
		if err := os.Rename(path, dst); err != nil {
			return nil, err
		}
		files = append(files, dst)
	} else {
		for i, g := range groups {
			f := fmt.Sprintf("%s_%s.md", g.Type, fileNameSlug(g.Databases[0].Source, i))
			path := filepath.Join(tmpDir, f)
			file, err := os.Create(path)
			if err != nil {
				return nil, err
			}
			if err := r.writeDocHeader(file, catalog, groups); err != nil {
				file.Close()
				return nil, err
			}
			if err := r.renderDoc(g, file); err != nil {
				file.Close()
				return nil, err
			}
			if r.opts.EmitFullComments {
				writeFullComments(file, groups)
			}
			file.Close()
			dst := filepath.Join(outDir, f)
			if err := os.Rename(path, dst); err != nil {
				return nil, err
			}
			files = append(files, dst)
		}
	}

	// index.md 总目录
	indexPath := filepath.Join(tmpDir, "index.md")
	if err := r.writeIndex(indexPath, catalog, groups, files, useSingle); err != nil {
		return nil, err
	}
	dstIndex := filepath.Join(outDir, "index.md")
	if err := os.Rename(indexPath, dstIndex); err != nil {
		return nil, err
	}
	files = append(files, dstIndex)
	return files, nil
}

// writeDocHeader 文档头（H1 + 生成时间/版本/数据源概览）。
func (r *Renderer) writeDocHeader(w io.Writer, catalog *model.Catalog, groups []SourceGroup) error {
	title := r.opts.Title
	if title == "" {
		title = "数据字典（Data Dictionary）"
	}
	counts := map[string]int{}
	for _, g := range groups {
		counts[g.Type]++
	}
	var parts []string
	for _, t := range []string{"mysql", "mongo", "redis", "es"} {
		if n := counts[t]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s ×%d", typeLabel(t), n))
		}
	}
	at := r.opts.GeneratedAt
	if at.IsZero() {
		at = catalog.GeneratedAt
	}
	_, err := fmt.Fprintf(w, "# %s\n\n> 生成时间：%s ｜ 工具版本：%s\n> 数据源概览：%s\n\n",
		title, at.Format("2006-01-02 15:04:05 MST"), r.opts.Version, strings.Join(parts, " ｜ "))
	return err
}

// writeIndex 总目录页。
func (r *Renderer) writeIndex(path string, catalog *model.Catalog, groups []SourceGroup, files []string, single bool) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := r.writeDocHeader(f, catalog, groups); err != nil {
		return err
	}
	fmt.Fprint(f, "## 目录\n\n")
	for i, g := range groups {
		fmt.Fprintf(f, "- [%s](%s)\n", g.Label, anchorOrFile(g, files, i, single))
		for _, db := range g.Databases {
			unit := db.Extra[model.ExtraUnit]
			if unit == "" {
				unit = "张表"
			}
			fmt.Fprintf(f, "  - [库：%s（%d %s）](#库%s%d-%s)\n", db.Name, len(db.Tables), unit, githubSlug(db.Name), len(db.Tables), githubSlug(unit))
		}
	}
	return nil
}

// anchorOrFile 目录条目的链接目标。
func anchorOrFile(g SourceGroup, files []string, i int, single bool) string {
	if single {
		return "#" + githubSlug(g.Label)
	}
	if i < len(files) {
		return filepath.Base(files[i])
	}
	return githubSlug(g.Label)
}

// writeFullComments 尾部完整注释清单（§8.5 --emit-full-comments）。
func writeFullComments(w io.Writer, groups []SourceGroup) {
	fmt.Fprint(w, "\n## 附录：完整注释清单\n\n")
	for _, g := range groups {
		for _, db := range g.Databases {
			for _, t := range db.Tables {
				for _, col := range t.Columns {
					if col.Comment != "" {
						fmt.Fprintf(w, "- %s.%s.%s: %s\n", db.Name, t.Name, col.Name, col.Comment)
					}
				}
			}
		}
	}
}
