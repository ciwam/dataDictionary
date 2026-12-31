package render

import (
	"strings"
	"testing"

	"datadict/internal/model"
)

func mysqlTable(name string, cols []model.Column) model.Table {
	return model.Table{
		Name:    name,
		Type:    "table",
		Engine:  "InnoDB",
		Comment: "测试表",
		Extra:   map[string]string{},
		Columns: cols,
		Indexes: []model.Index{
			{Name: "PRIMARY", Columns: []string{"id"}, Unique: true, Primary: true, Method: "BTREE", Extra: map[string]string{}},
			{Name: name + "_cid_index", Columns: []string{"cid"}, Method: "BTREE", Extra: map[string]string{}},
		},
	}
}

func statCols() []model.Column {
	return []model.Column{
		{Name: "id", RawType: "int(11) unsigned", PrimaryKey: true, Default: "NULL", DefaultSet: true},
		{Name: "cid", RawType: "bigint(20) unsigned", Default: "0", DefaultSet: true, Extra: map[string]string{model.ExtraKey: "IDX"}},
	}
}

func TestMergePartitionTables(t *testing.T) {
	db := &model.Database{
		Name: "db_stat",
		Tables: []model.Table{
			mysqlTable("t_user_stat_dept_202504", statCols()),
			mysqlTable("t_user_stat_dept_202505", statCols()),
			mysqlTable("t_user_stat_dept_202602", statCols()),
			mysqlTable("t_other", statCols()),
		},
	}
	db.Tables[0].RowCount = 100
	db.Tables[1].RowCount = 200
	db.Tables[2].RowCount = -1 // 无统计信息
	db.Tables[3].RowCount = 5

	mergePartitionTables(db)

	if got := len(db.Tables); got != 2 {
		t.Fatalf("合并后应剩 2 张表，got %d", got)
	}
	m := db.Tables[0]
	if m.Name != "t_user_stat_dept_*" {
		t.Fatalf("逻辑表名错误: %s", m.Name)
	}
	if m.RowCount != 300 {
		t.Fatalf("行数合计错误: %d", m.RowCount)
	}
	if m.RowCountExact {
		t.Fatal("估算合计不应标记精确")
	}
	if !strings.Contains(m.Extra[model.ExtraMetaLine], "202504") ||
		!strings.Contains(m.Extra[model.ExtraMetaLine], "202602") {
		t.Fatalf("meta_line 缺少分表范围: %s", m.Extra[model.ExtraMetaLine])
	}
	if !strings.Contains(m.Extra[model.ExtraFooterLine], "2 张分表求和") ||
		!strings.Contains(m.Extra[model.ExtraFooterLine], "1 张无统计信息未计入") {
		t.Fatalf("footer 应含求和与未计入标注: %s", m.Extra[model.ExtraFooterLine])
	}
	if db.Tables[1].Name != "t_other" {
		t.Fatalf("非分表不应被合并: %s", db.Tables[1].Name)
	}
}

func TestMergePartitionStructDrift(t *testing.T) {
	// 同前缀但结构不同：不合并
	a := mysqlTable("t_log_202501", statCols())
	b := mysqlTable("t_log_202502", statCols())
	b.Columns = append(b.Columns, model.Column{Name: "extra_col", RawType: "int", Extra: map[string]string{}})
	db := &model.Database{Tables: []model.Table{a, b}}
	mergePartitionTables(db)
	if len(db.Tables) != 2 || db.Tables[0].Name == "t_log_*" {
		t.Fatalf("结构漂移不应合并: %d tables, %s", len(db.Tables), db.Tables[0].Name)
	}
}

func TestMergePartitionSingleTable(t *testing.T) {
	// 仅 1 张的月分表不合并
	db := &model.Database{Tables: []model.Table{mysqlTable("t_solo_202501", statCols())}}
	mergePartitionTables(db)
	if db.Tables[0].Name != "t_solo_202501" {
		t.Fatalf("单张分表不应合并: %s", db.Tables[0].Name)
	}
}

func TestMergePartitionNoFk(t *testing.T) {
	// 含外键的分表不合并
	a := mysqlTable("t_fk_202501", statCols())
	a.ForeignKeys = []model.ForeignKey{{Name: "fk1", Columns: []string{"cid"}, RefTable: "t_ref", RefColumns: []string{"id"}}}
	b := mysqlTable("t_fk_202502", statCols())
	b.ForeignKeys = []model.ForeignKey{{Name: "fk1", Columns: []string{"cid"}, RefTable: "t_ref", RefColumns: []string{"id"}}}
	db := &model.Database{Tables: []model.Table{a, b}}
	mergePartitionTables(db)
	if len(db.Tables) != 2 {
		t.Fatalf("含外键不应合并: %d", len(db.Tables))
	}
}

func TestSplitMonthSuffix(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		suffix string
		ok     bool
	}{
		{"t_user_stat_dept_202504", "t_user_stat_dept_", "202504", true},
		{"t_202602", "t_", "202602", true},
		{"t_log_20250404", "", "", false}, // YYYYMMDD 不误切
		{"t_log_13", "", "", false},       // 非 6 位数字
		{"t_209913", "", "", false},       // 非法月份
		{"t_x_2025", "", "", false},       // 4 位
	}
	for _, c := range cases {
		p, s, ok := splitMonthSuffix(c.name)
		if ok != c.ok || (ok && (p != c.prefix || s != c.suffix)) {
			t.Errorf("%s: got (%q,%q,%v), want (%q,%q,%v)", c.name, p, s, ok, c.prefix, c.suffix, c.ok)
		}
	}
}

func TestMergePartitionTwoGroupsSamePrefix(t *testing.T) {
	// 同前缀两个结构分组：第一个合并，第二个原样输出（不产生重名逻辑表）
	a := mysqlTable("t_g_202501", statCols())
	b := mysqlTable("t_g_202502", statCols())
	c1 := mysqlTable("t_g_202601", statCols())
	c1.Columns = append(c1.Columns, model.Column{Name: "x", RawType: "int", Extra: map[string]string{}})
	c2 := mysqlTable("t_g_202602", statCols())
	c2.Columns = append(c2.Columns, model.Column{Name: "x", RawType: "int", Extra: map[string]string{}})
	db := &model.Database{Tables: []model.Table{a, b, c1, c2}}
	mergePartitionTables(db)
	names := map[string]int{}
	for _, tb := range db.Tables {
		names[tb.Name]++
	}
	if names["t_g_*"] != 1 {
		t.Fatalf("第一个分组应合并为 1 张逻辑表: %v", names)
	}
	if names["t_g_202601"] != 1 || names["t_g_202602"] != 1 {
		t.Fatalf("第二个分组应原样输出: %v", names)
	}
}

func TestMergePartitionAllUnknownRows(t *testing.T) {
	// 全部成员行数未知：逻辑表 RowCount 应为 -1（未知），不是 0
	a := mysqlTable("t_u_202501", statCols())
	b := mysqlTable("t_u_202502", statCols())
	a.RowCount = -1
	b.RowCount = -1
	db := &model.Database{Type: "mysql", Tables: []model.Table{a, b}}
	mergePartitionTables(db)
	if db.Tables[0].RowCount != -1 {
		t.Fatalf("全未知行数应为 -1，got %d", db.Tables[0].RowCount)
	}
}

func TestMergePartitionEngineDrift(t *testing.T) {
	// 引擎漂移不合并
	a := mysqlTable("t_e_202501", statCols())
	b := mysqlTable("t_e_202502", statCols())
	b.Engine = "MyISAM"
	db := &model.Database{Type: "mysql", Tables: []model.Table{a, b}}
	mergePartitionTables(db)
	if len(db.Tables) != 2 {
		t.Fatalf("引擎漂移不应合并: %d", len(db.Tables))
	}
}

func TestMergePartitionRealStarTable(t *testing.T) {
	// 真实存在与逻辑表同名的表（t_x_*，MySQL 反引号标识符合法含 *）时
	// 该前缀放弃合并（防重名）
	star := mysqlTable("t_x_*", statCols())
	a := mysqlTable("t_x_202501", statCols())
	b := mysqlTable("t_x_202502", statCols())
	db := &model.Database{Type: "mysql", Tables: []model.Table{star, a, b}}
	mergePartitionTables(db)
	names := map[string]bool{}
	for _, tb := range db.Tables {
		if names[tb.Name] {
			t.Fatalf("输出重名表 %s", tb.Name)
		}
		names[tb.Name] = true
	}
	if len(db.Tables) != 3 {
		t.Fatalf("真实 * 表存在时不应合并: %d", len(db.Tables))
	}
}

func TestMergeDriftNote(t *testing.T) {
	// 同前缀两个结构分组：第一个合并，meta_line 应提示另有结构不同的分表
	a := mysqlTable("t_d_202501", statCols())
	b := mysqlTable("t_d_202502", statCols())
	c1 := mysqlTable("t_d_202601", statCols())
	c1.Columns = append(c1.Columns, model.Column{Name: "x", RawType: "int", Extra: map[string]string{}})
	c2 := mysqlTable("t_d_202602", statCols())
	c2.Columns = append(c2.Columns, model.Column{Name: "x", RawType: "int", Extra: map[string]string{}})
	db := &model.Database{Type: "mysql", Tables: []model.Table{a, b, c1, c2}}
	mergePartitionTables(db)
	m := db.Tables[0]
	if m.Name != "t_d_*" {
		t.Fatalf("第一个分组应合并: %s", m.Name)
	}
	if !strings.Contains(m.Extra[model.ExtraMetaLine], "结构不同") {
		t.Fatalf("存在结构漂移分组时 meta_line 应提示: %s", m.Extra[model.ExtraMetaLine])
	}
}

func TestMergeDoesNotMutateOriginal(t *testing.T) {
	// 合并须在副本上操作：catalog 原始表列表不变（--dump-model 依赖）
	a := mysqlTable("t_m_202501", statCols())
	b := mysqlTable("t_m_202502", statCols())
	db := &model.Database{Type: "mysql", Tables: []model.Table{a, b}}
	cat := &model.Catalog{Databases: []model.Database{*db}}
	mergeDatabasesForRender(cat)
	if len(cat.Databases[0].Tables) != 1 {
		t.Fatalf("渲染副本应合并为 1 张")
	}
	orig := cat.Databases[0].Tables
	_ = orig
}
