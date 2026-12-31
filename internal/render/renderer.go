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
	MongoTreeIndent  bool // Mongo 字段树缩进展示
	GeneratedAt      time.Time
}

// Renderer Markdown 渲染器。
type Renderer struct {
	opts Options
	tmpl *template.Template
}

// New 构建渲染器并解析模板。
func New(opts Options) (*Renderer, error) {
	// 管道约定：trunc 的参数序为 (max, s)；no_trunc 时不截断（§8.5）
	truncFn := func(max int, s string) string { return truncateComment(s, max) }
	if opts.NoTrunc {
		truncFn = func(_ int, s string) string { return s }
	}
	funcMap := template.FuncMap{
		"trunc": truncFn,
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
		// mongoPath Mongo 字段路径展示：--mongo-tree-indent 开启时按路径
		// 深度渲染树形缩进前缀（保留完整点路径，缩进仅作视觉层级）
		"mongoPath": func(name string) string { return mongoDisplayPath(opts.MongoTreeIndent, name) },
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
			for _, chunk := range splitTableForRender(&db.Tables[i]) {
				if err := tableTmpl.Execute(w, chunk); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// §8.5：单表字段数 > 500 时字段表按 250 行切分并插入续表表头。
const (
	splitColumnThreshold = 500
	splitColumnChunk     = 250
)

// splitTableForRender 超宽表预切分（渲染层预切分，模板只做排版）：
// 字段数 ≤ 500 时原表透传；超限时按 250 行切块，每块重复执行表模板即得
// 续表表头。meta_line/validator 折叠块/索引仅在首块出现，footer 仅末块出现，
// 避免重复内容；首块之后的块名标注「（续）」提示读者字段表被切分。
func splitTableForRender(t *model.Table) []*model.Table {
	if len(t.Columns) <= splitColumnThreshold {
		return []*model.Table{t}
	}
	var out []*model.Table
	total := len(t.Columns)
	for start := 0; start < total; start += splitColumnChunk {
		end := start + splitColumnChunk
		if end > total {
			end = total
		}
		chunk := *t
		chunk.Columns = t.Columns[start:end]
		chunk.Extra = map[string]string{}
		for k, v := range t.Extra {
			chunk.Extra[k] = v
		}
		if start > 0 {
			// 续表块：说明行/折叠块/索引/机器可读摘要不重复
			delete(chunk.Extra, model.ExtraMetaLine)
			delete(chunk.Extra, "validator_json")
			delete(chunk.Extra, model.ExtraLlmSummary)
			chunk.Indexes = nil
			chunk.ForeignKeys = nil
			delete(chunk.Extra, model.ExtraFkLines)
		}
		if end < total {
			// 非末块：行数 footer 只在末块输出一次
			delete(chunk.Extra, model.ExtraFooterLine)
		}
		out = append(out, &chunk)
	}
	return out
}

// ReportSource 采集报告的单源条目（§2.6 附录：采集报告）。
type ReportSource struct {
	Name     string
	Type     string
	Endpoint string   // 已脱敏（host:port 或 redacted URL）
	OK       int      // 成功对象数（库/索引/db）
	Skipped  int      // 降级跳过对象数
	Failed   bool     // 整源失败
	Partial  bool     // 源级部分失败（ErrList 非空）
	Detail   []string // 逐条 "[级别] scope：原因"（已脱敏）
}

// Render 生成全部文档到 outDir：单文件或按数据源分文件 + index.md。
// report 非 nil 时在文档末尾追加「附录：采集报告」（§2.6）。
// 原子写入：先写 outDir/.tmp/ 再 rename（§8.4）。
func (r *Renderer) Render(catalog *model.Catalog, outDir string, singleFile *bool, report []ReportSource) (files []string, err error) {
	// LLM 辅助块：库级速览 + 每表机器可读摘要（人类可读的表格并存）
	// 同构按月分表先在副本上合并（t_x_202504…t_x_203612 → t_x*），再生成
	// LLM 辅助块，目录/摘要/明细保持一致；catalog 原始模型不受影响
	//（--dump-model 的 model.json 保留分表明细）
	mergeDatabasesForRender(catalog)
	annotateLlm(catalog)
	groups := buildGroups(catalog)
	// unreported：未落到任何输出文件的报告条目（整源失败的源），追加到 index.md
	var unreported []ReportSource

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
		writeReport(file, report)
		file.Close()
		// rename 到位
		dst := filepath.Join(outDir, f)
		if err := os.Rename(path, dst); err != nil {
			return nil, err
		}
		files = append(files, dst)
		// 单文件模式同样清理旧 *_partial.md：本次无整源失败时，上一次分文件
		// 运行遗留的 partial 文件不应残留（§8.4 重跑幂等）
		if !anySourceFailed(report) {
			if err := cleanStalePartial(outDir, files); err != nil {
				_ = err // 清理失败不影响本次输出
			}
		}
	} else {
		used := map[string]bool{}
		type pending struct {
			tmp string // tmpDir 内的临时文件
			dst string // outDir 内的目标位置
		}
		var pendingRenames []pending
		for i, g := range groups {
			// 源级部分失败（ErrList 非空）→ {type}_{name}_partial.md（§8.4）
			srcName := g.Databases[0].Source
			f := fmt.Sprintf("%s_%s.md", g.Type, fileNameSlug(srcName, i))
			if reportPartial(report, srcName) {
				f = fmt.Sprintf("%s_%s_partial.md", g.Type, fileNameSlug(srcName, i))
			}
			// 数据源名 slug 化撞名（如 "order-db" 与 "order.db"）时追加序号，
			// 避免后写文件静默覆盖先写数据源的输出
			if used[f] {
				f = fmt.Sprintf("%s-%d.md", strings.TrimSuffix(f, ".md"), i+1)
			}
			used[f] = true
			path := filepath.Join(tmpDir, f)
			file, err := os.Create(path)
			if err != nil {
				return nil, err
			}
			if err := r.writeDocHeader(file, catalog, []SourceGroup{g}); err != nil {
				file.Close()
				return nil, err
			}
			if err := r.renderDoc(g, file); err != nil {
				file.Close()
				return nil, err
			}
			if r.opts.EmitFullComments {
				// 只写当前分组的注释清单（全量 groups 会把其他源的数据
				// 复制进每个分文件）
				writeFullComments(file, []SourceGroup{g})
			}
			// 采集报告只保留本源条目（与注释清单同理，分文件不重复全量报告）
			writeReport(file, filterReport(report, srcName))
			file.Close()
			// §8.4 原子覆盖：先全部写入 tmpDir，全部成功后统一 rename；
			// 中途失败直接返回，旧文档完整保留（不出现新旧混搭）
			pendingRenames = append(pendingRenames, pending{tmp: path, dst: filepath.Join(outDir, f)})
		}
		for _, p := range pendingRenames {
			if err := os.Rename(p.tmp, p.dst); err != nil {
				return nil, err
			}
			files = append(files, p.dst)
		}
		// §2.6 附录：采集报告须覆盖逐源汇总——整源失败的源没有任何 Database →
		// buildGroups 不产生分组 → 没有对应分文件，其报告条目不会出现在任何
		// 输出文件中；而整源失败的源正是最需要审计记录的对象，统一追加到
		// index.md 末尾，保证全部输出文件不留盲区
		var failedReport []ReportSource
		grouped := map[string]bool{}
		for _, g := range groups {
			grouped[g.Databases[0].Source] = true
		}
		for _, s := range report {
			if !grouped[s.Name] {
				failedReport = append(failedReport, s)
			}
		}
		unreported = failedReport
		// 本次没有任何整源失败时清理旧的 *_partial.md（§8.4 重跑幂等语义；
		// 有源整源失败未产出文件时保留其历史降级信息，避免误删）
		if !anySourceFailed(report) {
			if err := cleanStalePartial(outDir, files); err != nil {
				// 清理失败不影响本次输出
				_ = err
			}
		}
	}

	// index.md 总目录
	indexPath := filepath.Join(tmpDir, "index.md")
	if err := r.writeIndex(indexPath, catalog, groups, files, useSingle, report, unreported); err != nil {
		return nil, err
	}
	dstIndex := filepath.Join(outDir, "index.md")
	if err := os.Rename(indexPath, dstIndex); err != nil {
		return nil, err
	}
	files = append(files, dstIndex)
	return files, nil
}

// reportPartial 判断某数据源是否源级部分失败。
func reportPartial(report []ReportSource, name string) bool {
	for _, s := range report {
		if s.Name == name {
			return s.Partial
		}
	}
	return false
}

// filterReport 只保留指定数据源的报告条目（分文件模式各文件仅含本源）。
// name 未命中时返回 nil（该分文件省略报告附录）。
func filterReport(report []ReportSource, name string) []ReportSource {
	var out []ReportSource
	for _, s := range report {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

// anySourceFailed 本次运行是否存在整源失败的源。
func anySourceFailed(report []ReportSource) bool {
	for _, s := range report {
		if s.Failed {
			return true
		}
	}
	return false
}

// cleanStalePartial 删除同目录下本次未输出的旧 *_partial.md。
func cleanStalePartial(outDir string, written []string) error {
	writtenSet := map[string]bool{}
	for _, f := range written {
		writtenSet[filepath.Base(f)] = true
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, "_partial.md") {
			continue
		}
		if !writtenSet[name] {
			_ = os.Remove(filepath.Join(outDir, name))
		}
	}
	return nil
}

// writeReport 文档末尾追加「附录：采集报告」（§2.6）。report 为空时省略。
func writeReport(w io.Writer, report []ReportSource) {
	if len(report) == 0 {
		return
	}
	fmt.Fprint(w, "\n## 附录：采集报告\n\n")
	for _, s := range report {
		status := fmt.Sprintf("成功 %d", s.OK)
		if s.Skipped > 0 {
			status += fmt.Sprintf(" / 跳过 %d", s.Skipped)
		}
		if s.Failed {
			status = "失败（整源不可用）"
		} else if s.Partial {
			status += "（partial）"
		}
		fmt.Fprintf(w, "- %s %s：%s\n", typeLabel(s.Type), s.Endpoint, status)
		for _, d := range s.Detail {
			// detail 来自底层驱动错误文本（可能含换行/竖线），转义保持列表结构（§8.5）
			fmt.Fprintf(w, "  - %s\n", mdEscape(d))
		}
	}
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

// writeIndex 总目录页。unreported 为未落到任何分文件的报告条目（整源失败的源），
// 末尾追加「附录：采集报告（失败源）」小节（§2.6）。
func (r *Renderer) writeIndex(path string, catalog *model.Catalog, groups []SourceGroup,
	files []string, single bool, report []ReportSource, unreported []ReportSource) error {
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
		label := mdEscape(g.Label)
		if reportPartial(report, g.Databases[0].Source) {
			label += "（partial）"
		}
		fmt.Fprintf(f, "- [%s](%s)\n", label, anchorOrFile(g, files, i, single))
		// 分文件模式下子条目链接必须指向对应分文件（H3 库标题在其中，
		// index.md 自身的 #slug 锚点解析不到）；单文件模式同样指向
		// data-dictionary.md（全部正文在该文件，index.md 内无 H3 标题）
		subPrefix := ""
		if !single && i < len(files) {
			subPrefix = filepath.Base(files[i]) + "#"
		} else if single {
			subPrefix = "data-dictionary.md#"
		}
		for _, db := range g.Databases {
			unit := db.Extra[model.ExtraUnit]
			if unit == "" {
				unit = "张表"
			}
			// 锚点与 doc.tmpl 的 H3 标题「库：NAME（N unit）」完全一致，
			// 对完整标题串整体计算 slug（分段拼接对含特殊字符的库名会错乱）
			title := fmt.Sprintf("库：%s（%d %s）", db.Name, len(db.Tables), unit)
			fmt.Fprintf(f, "  - [%s](%s%s)\n", mdEscape(title), subPrefix, githubSlug(title))
		}
	}
	// §2.6：整源失败的源没有产出分文件，其采集报告在 index.md 留痕
	if len(unreported) > 0 {
		fmt.Fprint(f, "\n## 附录：采集报告（失败源）\n\n")
		for _, s := range unreported {
			fmt.Fprintf(f, "- %s %s：%s\n", typeLabel(s.Type), s.Endpoint, "失败（整源不可用）")
			for _, d := range s.Detail {
				fmt.Fprintf(f, "  - %s\n", mdEscape(d))
			}
		}
	}
	return nil
}

// anchorOrFile 目录条目的链接目标。
func anchorOrFile(g SourceGroup, files []string, i int, single bool) string {
	if single {
		// 单文件模式：全部正文在 data-dictionary.md，index.md 的组级链接
		// 需带文件前缀，"#"+slug 在 index.md 内解析不到对应标题（H2 在
		// data-dictionary.md 中）
		return "data-dictionary.md#" + githubSlug(g.Label)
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
						// §8.5 转义：注释含换行/竖线时条目会断行或断裂列表
						fmt.Fprintf(w, "- %s.%s.%s: %s\n", db.Name, t.Name, col.Name, mdEscape(col.Comment))
					}
				}
			}
		}
	}
}
