package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"datadict/internal/model"
)

// --- 中间结构（§3.2.6） ---

type rawTable struct {
	Name       string
	TableType  string
	Engine     sql.NullString
	Rows       sql.NullInt64
	DataLen    sql.NullInt64
	IndexLen   sql.NullInt64
	Collation  sql.NullString
	Comment    sql.NullString
	CreateTime sql.NullString
	UpdateTime sql.NullString
}

type rawColumn struct {
	Table      string
	Name       string
	Position   int
	ColumnType string
	DataType   string
	Nullable   string
	Default    sql.NullString
	Key        string
	Extra      string
	Comment    string
	Charset    sql.NullString
	Collation  sql.NullString
	MaxLength  sql.NullInt64
	NumPrec    sql.NullInt64
	NumScale   sql.NullInt64
}

type rawIndexRow struct {
	Table     string
	IndexName string
	NonUnique int
	Seq       int
	Column    string
	Collation sql.NullString
	IndexType string
}

type rawFkRow struct {
	Table      string
	Column     string
	Constraint string
	Position   int
	RefTable   sql.NullString
	RefColumn  sql.NullString
}

func (c *collector) listTables(ctx context.Context, db *sql.DB, schema string) ([]rawTable, error) {
	rows, err := db.QueryContext(ctx, `
SELECT TABLE_NAME, TABLE_TYPE, ENGINE, TABLE_ROWS, DATA_LENGTH, INDEX_LENGTH,
       TABLE_COLLATION, TABLE_COMMENT, CREATE_TIME, UPDATE_TIME
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = ?
ORDER BY TABLE_NAME`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawTable
	for rows.Next() {
		var t rawTable
		if err := rows.Scan(&t.Name, &t.TableType, &t.Engine, &t.Rows, &t.DataLen, &t.IndexLen,
			&t.Collation, &t.Comment, &t.CreateTime, &t.UpdateTime); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (c *collector) listColumns(ctx context.Context, db *sql.DB, schema string) ([]rawColumn, error) {
	// 5.7 < 5.7.6 无 GENERATION_EXPRESSION；统一不查该列（EXTRA 已标 VIRTUAL/STORED GENERATED）
	rows, err := db.QueryContext(ctx, `
SELECT TABLE_NAME, COLUMN_NAME, ORDINAL_POSITION, COLUMN_TYPE, DATA_TYPE, IS_NULLABLE,
       COLUMN_DEFAULT, COLUMN_KEY, EXTRA, COLUMN_COMMENT, CHARACTER_SET_NAME,
       COLLATION_NAME, CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = ?
ORDER BY TABLE_NAME, ORDINAL_POSITION`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawColumn
	for rows.Next() {
		var col rawColumn
		if err := rows.Scan(&col.Table, &col.Name, &col.Position, &col.ColumnType, &col.DataType, &col.Nullable,
			&col.Default, &col.Key, &col.Extra, &col.Comment, &col.Charset,
			&col.Collation, &col.MaxLength, &col.NumPrec, &col.NumScale); err != nil {
			return nil, err
		}
		out = append(out, col)
	}
	return out, rows.Err()
}

func (c *collector) listIndexes(ctx context.Context, db *sql.DB, schema string) ([]rawIndexRow, error) {
	rows, err := db.QueryContext(ctx, `
SELECT TABLE_NAME, INDEX_NAME, NON_UNIQUE, SEQ_IN_INDEX, COLUMN_NAME,
       COLLATION, INDEX_TYPE
FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA = ?
ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawIndexRow
	for rows.Next() {
		var r rawIndexRow
		if err := rows.Scan(&r.Table, &r.IndexName, &r.NonUnique, &r.Seq, &r.Column,
			&r.Collation, &r.IndexType); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (c *collector) listForeignKeys(ctx context.Context, db *sql.DB, schema string) ([]rawFkRow, error) {
	rows, err := db.QueryContext(ctx, `
SELECT TABLE_NAME, COLUMN_NAME, CONSTRAINT_NAME, ORDINAL_POSITION,
       REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
FROM information_schema.KEY_COLUMN_USAGE
WHERE TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME IS NOT NULL
ORDER BY TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawFkRow
	for rows.Next() {
		var r rawFkRow
		if err := rows.Scan(&r.Table, &r.Column, &r.Constraint, &r.Position,
			&r.RefTable, &r.RefColumn); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- 组装为统一模型 ---

// assembleTables 把四组查询结果按表组装为 model.Table 列表。
// 视图排在普通表之后（§8.4）。
func assembleTables(ctx context.Context, schema string, tables []rawTable, columns []rawColumn,
	indexes []rawIndexRow, fks []rawFkRow, c *collector) []model.Table {

	colsByTable := map[string][]rawColumn{}
	for _, col := range columns {
		colsByTable[col.Table] = append(colsByTable[col.Table], col)
	}
	idxByTable := groupIndexes(indexes, c.isV57)
	fkByTable := groupForeignKeys(fks)

	var base, views []model.Table
	for _, t := range tables {
		tbl := model.Table{
			Name:        t.Name,
			Engine:      t.Engine.String,
			Comment:     t.Comment.String,
			Extra:       map[string]string{},
			Columns:     []model.Column{},
			Indexes:     []model.Index{},
			ForeignKeys: []model.ForeignKey{},
		}
		if t.TableType == "VIEW" {
			tbl.Type = "view"
			tbl.Extra[model.ExtraTypeBadge] = "view"
			tbl.RowCount = -1 // 视图 TABLE_ROWS 为 NULL
		} else {
			tbl.Type = "table"
			if t.Rows.Valid {
				tbl.RowCount = t.Rows.Int64
			} else {
				tbl.RowCount = -1
			}
			tbl.RowCountExact = false
		}
		if t.DataLen.Valid {
			tbl.SizeBytes = t.DataLen.Int64
		}
		if t.Collation.Valid {
			tbl.Extra["collation"] = t.Collation.String
			// 反推字符集：按首个 _ 前缀截取（5.7/8.0 通用，§3.1）
			if i := strings.IndexByte(t.Collation.String, '_'); i > 0 {
				tbl.Extra["charset"] = t.Collation.String[:i]
			}
		}
		if t.CreateTime.Valid {
			tbl.Extra["create_time"] = t.CreateTime.String
		}
		if t.UpdateTime.Valid {
			tbl.Extra["update_time"] = t.UpdateTime.String
		}

		// 列
		rawCols := colsByTable[t.Name]
		primarySet := map[string]bool{}
		for _, rc := range rawCols {
			col := model.Column{
				Name:     rc.Name,
				RawType:  rc.ColumnType,
				DataType: normalizeDataType(rc.DataType),
				Nullable: rc.Nullable == "YES",
				Comment:  rc.Comment,
				Extra:    map[string]string{},
			}
			if rc.Key == "PRI" {
				col.PrimaryKey = true
				primarySet[rc.Name] = true
			}
			// 默认值归一（§3.2.6）：NULL 不可区分，统一按字面 NULL
			if rc.Default.Valid {
				col.Default = normalizeColumnDefault(rc.Default.String)
				col.DefaultSet = true
			} else {
				col.Default = "NULL"
				col.DefaultSet = true
			}
			// 附加属性预拼进注释列前缀（§3.2.3/§8.2）
			comment := buildExtraPrefix(rc.Extra)
			if comment != "" {
				if col.Comment != "" {
					col.Comment = comment + col.Comment
				} else {
					col.Comment = strings.TrimSuffix(comment, "；")
				}
			}
			tbl.Columns = append(tbl.Columns, col)
		}

		// 索引
		idxList := idxByTable[t.Name]
		tbl.Indexes = idxList
		// 键标志推导（§8.2 自定义规则，不透传 COLUMN_KEY）
		keyFlags := deriveKeyFlags(idxList, primarySet)
		for i := range tbl.Columns {
			if flag := keyFlags[tbl.Columns[i].Name]; flag != "" {
				if tbl.Columns[i].Extra == nil {
					tbl.Columns[i].Extra = map[string]string{}
				}
				tbl.Columns[i].Extra[model.ExtraKey] = flag
			}
		}

		// 外键（复合外键已按 ORDINAL_POSITION 排序）
		tbl.ForeignKeys = fkByTable[t.Name]
		if len(tbl.ForeignKeys) > 0 {
			tbl.Extra[model.ExtraFkLines] = buildFkLines(tbl.ForeignKeys)
		}

		// 行数 footer（§8.4：估算标注）
		if tbl.Type == "table" && tbl.RowCount >= 0 {
			mode := c.cfg.RowCountMode
			if mode == "" {
				mode = "estimate"
			}
			if mode == "off" {
				tbl.RowCount = -1
			} else if tbl.RowCountExact {
				tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数（精确）：%d", tbl.RowCount)
			} else if mode == "exact" && tbl.RowCount <= c.cfg.ExactThreshold {
				// exact 模式（§3.5）：小表回表 COUNT(*)，结果为精确值；
				// 失败/超时保留估算并保持估算标注
				if n, err := c.exactRowCount(ctx, schema, t.Name); err == nil {
					tbl.RowCount = n
					tbl.RowCountExact = true
					tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数（精确）：%d（COUNT(*)）", n)
				} else {
					tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数估计：约 %d（information_schema，精确统计失败: %v）", tbl.RowCount, err)
				}
			} else {
				if mode == "exact" {
					tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数估计：约 %d（information_schema，超过 exact_threshold %d，未回表统计）", tbl.RowCount, c.cfg.ExactThreshold)
				} else {
					tbl.Extra[model.ExtraFooterLine] = fmt.Sprintf("> 行数估计：约 %d（information_schema，误差可达 ±40%%）", tbl.RowCount)
				}
			}
		} else if tbl.Type == "table" && c.log.Enabled(context.Background(), slog.LevelDebug) {
			// 诊断：TABLE_ROWS 为 NULL 的场景（无统计信息/权限不足/视图），
			// 只在 debug 日志提示，避免静默丢行数
			c.log.Debug("TABLE_ROWS 为 NULL", "table", t.Name)
		}

		if tbl.Type == "view" {
			views = append(views, tbl)
		} else {
			base = append(base, tbl)
		}
	}
	return append(base, views...)
}

// normalizeColumnDefault 清洗 COLUMN_DEFAULT 原生输出（§3.2.6 归一）：
//   - MySQL 8 表达式默认值形如 _utf8mb4\'{}\'（字符集前缀 + 转义引号包裹，
//     驱动读到的原始值含反斜杠），清洗为字面值 {}——前缀与转义对读者
//     无增量信息
//   - 空串 → ''（字面空串展示）
//   - NULL（大小写不敏感）→ NULL
func normalizeColumnDefault(raw string) string {
	s := raw
	if strings.HasPrefix(s, "_") {
		// 表达式默认值：_charset\'literal\'，以 \' 为定界
		if i := strings.Index(s, `\'`); i > 0 {
			body := s[i+2:]
			body = strings.TrimSuffix(body, `\'`)
			body = strings.ReplaceAll(body, `\'`, `'`) // 内部转义引号还原
			body = strings.ReplaceAll(body, `\\`, `\`)
			s = body
		}
	}
	switch {
	case s == "":
		return "''"
	case strings.EqualFold(s, "NULL"):
		return "NULL"
	default:
		return s
	}
}

// buildExtraPrefix 把 EXTRA 值映射为中文标注前缀（§3.2.3）。
func buildExtraPrefix(extra string) string {
	var parts []string
	e := strings.ToLower(extra)
	if strings.Contains(e, "auto_increment") {
		parts = append(parts, "自增")
	}
	if strings.Contains(e, "on update current_timestamp") {
		parts = append(parts, "自动更新")
	}
	if strings.Contains(e, "virtual generated") {
		parts = append(parts, "虚拟生成列")
	} else if strings.Contains(e, "stored generated") {
		parts = append(parts, "存储生成列")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "；") + "；"
}

// groupIndexes 按 (TABLE_NAME, INDEX_NAME) 聚合索引行。
// isV57：5.7 实例上 COLLATION='D' 仅是 DDL 语法解析标记，索引实际仍按升序
// 存储（§3.1/§3.2.4），标注须加注说明，避免字典把实际升序索引标成降序；
// 8.0 的 'D' 是真降序，直接输出 (DESC)。
func groupIndexes(rows []rawIndexRow, isV57 bool) map[string][]model.Index {
	byTable := map[string][]model.Index{}
	pos := map[string]int{} // (table, indexName) -> 在 byTable[table] 中的位置
	for _, r := range rows {
		col := r.Column
		if r.Collation.Valid && r.Collation.String == "D" {
			if isV57 {
				col += " (DESC?声明降序，5.7 实际升序)"
			} else {
				col += " (DESC)"
			}
		}
		tkey := r.Table + "\x00" + r.IndexName
		if pi, ok := pos[tkey]; ok {
			byTable[r.Table][pi].Columns = append(byTable[r.Table][pi].Columns, col)
			continue
		}
		byTable[r.Table] = append(byTable[r.Table], model.Index{
			Name:    r.IndexName,
			Columns: []string{col},
			Unique:  r.NonUnique == 0,
			Primary: r.IndexName == "PRIMARY",
			Method:  r.IndexType,
			Extra:   map[string]string{},
		})
		pos[tkey] = len(byTable[r.Table]) - 1
	}
	return byTable
}

// groupForeignKeys 按 (TABLE_NAME, CONSTRAINT_NAME) 组装外键（已按 ORDINAL_POSITION 排序）。
func groupForeignKeys(rows []rawFkRow) map[string][]model.ForeignKey {
	byTable := map[string][]model.ForeignKey{}
	byKey := map[string]int{}
	for _, r := range rows {
		tkey := r.Table + "\x00" + r.Constraint
		if pi, ok := byKey[tkey]; ok {
			fk := &byTable[r.Table][pi]
			fk.Columns = append(fk.Columns, r.Column)
			fk.RefColumns = append(fk.RefColumns, r.RefColumn.String)
			continue
		}
		byTable[r.Table] = append(byTable[r.Table], model.ForeignKey{
			Name:       r.Constraint,
			Columns:    []string{r.Column},
			RefTable:   r.RefTable.String,
			RefColumns: []string{r.RefColumn.String},
		})
		byKey[tkey] = len(byTable[r.Table]) - 1
	}
	return byTable
}

// deriveKeyFlags 按 §8.2 自定义规则从索引列表推导键标志。
func deriveKeyFlags(indexes []model.Index, primarySet map[string]bool) map[string]string {
	flags := map[string]string{}
	add := func(col, flag string) {
		if cur, ok := flags[col]; ok {
			flags[col] = cur + "/" + flag
		} else {
			flags[col] = flag
		}
	}
	for _, idx := range indexes {
		if len(idx.Columns) == 0 {
			continue
		}
		if idx.Primary {
			add(idx.Columns[0], "PK")
			for _, col := range idx.Columns[1:] {
				add(col, "PK")
			}
			continue
		}
		if idx.Unique {
			for _, col := range idx.Columns {
				add(col, "UK")
			}
			continue
		}
		add(idx.Columns[0], "IDX")
		for _, col := range idx.Columns[1:] {
			add(col, "MUL")
		}
	}
	return flags
}

// buildFkLines 预拼外键展示行（§8.4）。标识符按 §8.5 行内转义（含 | 时）。
func buildFkLines(fks []model.ForeignKey) string {
	var lines []string
	for _, fk := range fks {
		for i, col := range fk.Columns {
			ref := ""
			if i < len(fk.RefColumns) {
				ref = fk.RefColumns[i]
			}
			lines = append(lines, fmt.Sprintf("- %s: %s → %s.%s",
				fkEscape(fk.Name), fkEscape(col), fkEscape(fk.RefTable), fkEscape(ref)))
		}
	}
	return strings.Join(lines, "\n")
}

// fkEscape 外键小节标识符转义：管道符转义、换行折叠为空格（§8.5 同规则）。
func fkEscape(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

// exactRowCount 对小表执行 SELECT COUNT(*)（§3.5：带 10s 超时）。
// 表名经 quote 转义，schema 名在 SQL 中只能以标识符出现（同样转义）。
func (c *collector) exactRowCount(ctx context.Context, schema, table string) (int64, error) {
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var n int64
	err := c.db.QueryRowContext(ctx2,
		fmt.Sprintf("SELECT COUNT(*) FROM %s.%s", quote(schema), quote(table))).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// normalizeDataType 归一化粗类型（跨源统计用）。
func normalizeDataType(dt string) string {
	switch {
	case strings.Contains(dt, "int"):
		return "int"
	case strings.Contains(dt, "decimal"), strings.Contains(dt, "numeric"):
		return "decimal"
	case strings.Contains(dt, "float"), strings.Contains(dt, "double"):
		return "float"
	case strings.Contains(dt, "char"), strings.Contains(dt, "text"):
		return "string"
	case strings.Contains(dt, "date"), strings.Contains(dt, "time"):
		return "datetime"
	case strings.Contains(dt, "blob"), strings.Contains(dt, "binary"):
		return "binary"
	default:
		return dt
	}
}

func quote(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}
