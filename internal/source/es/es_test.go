package es

import (
	"testing"

	"datadict/internal/model"
)

// 回归：同 dbName 的多个索引必须累积进同一 Database（get-or-create），
// 不能逐索引新建覆盖导致只剩最后一个索引。
func TestGroupDBGetOrCreate(t *testing.T) {
	grouped := map[string]*model.Database{}
	db1 := groupDB(grouped, "orders", "src", "es1:9200")
	db1.Tables = append(db1.Tables, model.Table{Name: "orders-2024"})
	db2 := groupDB(grouped, "orders", "src", "es1:9200")
	if db1 != db2 {
		t.Fatal("same dbName must reuse the same *Database")
	}
	db2.Tables = append(db2.Tables, model.Table{Name: "orders-2025"})

	if len(grouped) != 1 {
		t.Fatalf("want 1 grouped db, got %d", len(grouped))
	}
	got := grouped["orders"]
	if len(got.Tables) != 2 {
		t.Fatalf("want 2 tables accumulated, got %d", len(got.Tables))
	}
	if got.Tables[0].Name != "orders-2024" || got.Tables[1].Name != "orders-2025" {
		t.Errorf("table order wrong: %+v", got.Tables)
	}
}

// 回归：mapping properties 是 map，字段顺序随 Go map 遍历随机化——两次构造
// 的列顺序必须一致（§2.5 产物可 diff）
func TestFieldsToColumnsDeterministicOrder(t *testing.T) {
	props := map[string]any{}
	for _, name := range []string{"zebra", "alpha", "middle", "beta", "user.name", "user.age"} {
		props[name] = map[string]any{"type": "keyword"}
	}
	// 构造时打乱 keys 顺序不必要：Go map range 本身随机，跑两次足以捕捉
	f1 := flattenMappingForTest(props)
	f2 := flattenMappingForTest(props)
	cols1 := fieldsToColumns(f1)
	cols2 := fieldsToColumns(f2)
	if len(cols1) != len(cols2) {
		t.Fatalf("column count mismatch: %d vs %d", len(cols1), len(cols2))
	}
	for i := range cols1 {
		if cols1[i].Name != cols2[i].Name {
			t.Errorf("order not deterministic at %d: %q vs %q", i, cols1[i].Name, cols2[i].Name)
		}
	}
	// 且必须严格按字典序
	for i := 1; i < len(cols1); i++ {
		if cols1[i-1].Name >= cols1[i].Name {
			t.Errorf("columns not sorted: %q >= %q", cols1[i-1].Name, cols1[i].Name)
		}
	}
}

func flattenMappingForTest(props map[string]any) []Field {
	var fields []Field
	flattenMapping("", props, &fields)
	return fields
}

// multi-fields 子字段同样必须按 Name 排序（同上，可 diff）
func TestMultiFieldsSorted(t *testing.T) {
	props := map[string]any{
		"title": map[string]any{
			"type": "text",
			"fields": map[string]any{
				"raw":    map[string]any{"type": "keyword"},
				"en":     map[string]any{"type": "text"},
				"zh":     map[string]any{"type": "text"},
				"alias1": map[string]any{"type": "keyword", "ignore_above": 256},
			},
		},
	}
	var fields []Field
	flattenMapping("", props, &fields)
	cols := fieldsToColumns(fields)
	if len(cols) != 1 {
		t.Fatalf("want 1 column, got %d", len(cols))
	}
	// displayName 内子字段顺序按 Name 字典序：alias1, en, raw, zh
	want := "title [title.alias1, title.en, title.raw, title.zh]"
	if cols[0].Name != want {
		t.Errorf("multi-field order: %q, want %q", cols[0].Name, want)
	}
}
