package render

import (
	"os"
	"strings"
	"testing"

	"datadict/internal/model"
)

// 验证 LLM 摘要块与库级速览的正确渲染（大模型阅读优化）。
func TestRenderLlmSummaryAndToc(t *testing.T) {
	r, err := New(Options{Title: "测试", Version: "datadict test"})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &model.Catalog{
		Databases: []model.Database{{
			Source: "t1", Type: "mysql", Name: "demo",
			Extra: map[string]string{},
			Tables: []model.Table{{
				Name: "orders", Type: "table", Comment: "订单主表",
				RowCount: 120000, Extra: map[string]string{},
				Columns: []model.Column{
					{Name: "id", RawType: "bigint", PrimaryKey: true, Comment: "自增；订单ID",
						Default: "NULL", DefaultSet: true, Extra: map[string]string{model.ExtraKey: "PK"}},
					{Name: "user_id", RawType: "bigint", Comment: "用户ID",
						Extra: map[string]string{model.ExtraKey: "IDX"}},
				},
				Indexes: []model.Index{
					{Name: "PRIMARY", Columns: []string{"id"}, Primary: true, Unique: true, Method: "BTREE"},
					{Name: "idx_user", Columns: []string{"user_id"}, Method: "BTREE"},
				},
				ForeignKeys: []model.ForeignKey{
					{Name: "fk_user", Columns: []string{"user_id"}, RefTable: "users", RefColumns: []string{"id"}},
				},
			}},
		}},
	}
	files, err := r.Render(catalog, t.TempDir(), boolPtr(true), nil)
	if err != nil {
		t.Fatal(err)
	}
	content := readFile(t, files[0])

	// 库级速览表存在
	if !strings.Contains(content, "表清单速览") {
		t.Error("missing db-level TOC")
	}
	// 每表末尾的 yaml 摘要块存在且结构正确
	if !strings.Contains(content, "机器可读摘要") || !strings.Contains(content, "```yaml") {
		t.Error("missing llm summary block")
	}
	for _, want := range []string{
		"表: orders", "说明: 订单主表", "- id: bigint", "主键: true", "注释: 自增；订单ID",
		"- 主键: (id), BTREE", "- idx_user: (user_id), BTREE", "- fk_user: (user_id) -> users(id)",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("summary missing %q", want)
		}
	}
}

func boolPtr(b bool) *bool { return &b }

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
