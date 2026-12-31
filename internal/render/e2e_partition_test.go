package render

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"datadict/internal/model"
)

// 端到端冒烟：150 张同构月分表 + Redis 混合前缀 → 渲染 → 校验输出形态。
func TestEndToEndPartitionAndMixedRedis(t *testing.T) {
	var tables []model.Table
	for i := 0; i < 150; i++ {
		tbl := mysqlTable("t_user_stat_dept_202504", statCols())
		tbl.Name = monthName(i)
		tbl.RowCount = int64(i * 100)
		tables = append(tables, tbl)
	}
	mysqlDB := model.Database{Name: "db_stat", Type: "mysql", Tables: tables}

	redisTbl := model.Table{
		Name: "group_topic", Type: "key-prefix", RowCount: 50,
		Extra: map[string]string{},
	}
	for i := 0; i < 50; i++ {
		redisTbl.Columns = append(redisTbl.Columns, model.Column{
			Name:    itoa(i),
			RawType: "int",
			Comment: "出现于 1/50 采样键",
		})
	}
	redisDB := model.Database{Name: "db0", Type: "redis", Tables: []model.Table{redisTbl}}

	catalog := &model.Catalog{Databases: []model.Database{mysqlDB, redisDB}}
	out := t.TempDir()
	r, err := New(Options{Title: "t", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.Render(catalog, out, newBool(true), nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "data-dictionary.md"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)

	if strings.Count(s, "#### t_user_stat_dept_*") != 1 {
		t.Fatal("150 张分表应合并为一张逻辑表")
	}
	if strings.Contains(s, "#### t_user_stat_dept_2025") {
		t.Fatal("分表成员不应再单独出现")
	}
	if !strings.Contains(s, "共 150 张分表") {
		t.Fatal("缺分表数量标注")
	}
	if !strings.Contains(s, "约1117500") {
		t.Fatal("行数合计错误（0..149 × 100 = 1117500）")
	}
	if !strings.Contains(s, "#### group_topic") {
		t.Fatal("redis 前缀表应存在")
	}

	_ = files
}

// monthName 第 i 个测试用月分表名（202504 起按月递增）。
func monthName(i int) string {
	y, m := 2025+(4+i)/12, (4+i)%12+1
	return fmt.Sprintf("t_user_stat_dept_%04d%02d", y, m)
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

func newBool(b bool) *bool { return &b }
