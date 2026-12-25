package mysql

import (
	"database/sql"
	"testing"

	"datadict/internal/model"
)

func TestBuildExtraPrefix(t *testing.T) {
	cases := []struct {
		extra string
		want  string
	}{
		{"auto_increment", "自增；"},
		{"on update CURRENT_TIMESTAMP", "自动更新；"},
		{"STORED GENERATED", "存储生成列；"},
		{"VIRTUAL GENERATED", "虚拟生成列；"},
		{"auto_increment,on update CURRENT_TIMESTAMP", "自增；自动更新；"},
		{"", ""},
	}
	for _, c := range cases {
		if got := buildExtraPrefix(c.extra); got != c.want {
			t.Errorf("buildExtraPrefix(%q) = %q, want %q", c.extra, got, c.want)
		}
	}
}

func TestGroupIndexes(t *testing.T) {
	rows := []rawIndexRow{
		{Table: "orders", IndexName: "PRIMARY", NonUnique: 0, Seq: 1, Column: "id", IndexType: "BTREE"},
		{Table: "orders", IndexName: "idx_a_b", NonUnique: 1, Seq: 1, Column: "a", IndexType: "BTREE"},
		{Table: "orders", IndexName: "idx_a_b", NonUnique: 1, Seq: 2, Column: "b", IndexType: "BTREE"},
		{Table: "orders", IndexName: "idx_desc", NonUnique: 1, Seq: 1, Column: "c", Collation: nullStr("D"), IndexType: "BTREE"},
	}
	got := groupIndexes(rows, false)
	idxs := got["orders"]
	if len(idxs) != 3 {
		t.Fatalf("want 3 indexes, got %d", len(idxs))
	}
	if !idxs[0].Primary || !idxs[0].Unique || idxs[0].Columns[0] != "id" {
		t.Errorf("PRIMARY wrong: %+v", idxs[0])
	}
	if len(idxs[1].Columns) != 2 || idxs[1].Columns[1] != "b" {
		t.Errorf("composite index wrong: %+v", idxs[1])
	}
	if idxs[2].Columns[0] != "c (DESC)" {
		t.Errorf("desc index wrong: %+v", idxs[2])
	}
}

// 5.7 实例上 COLLATION='D' 仅是 DDL 标记（实际仍升序），标注须加注说明（§3.1）
func TestGroupIndexesV57(t *testing.T) {
	rows := []rawIndexRow{
		{Table: "orders", IndexName: "idx_desc", NonUnique: 1, Seq: 1, Column: "c", Collation: nullStr("D"), IndexType: "BTREE"},
	}
	got := groupIndexes(rows, true)
	if got["orders"][0].Columns[0] != "c (DESC?声明降序，5.7 实际升序)" {
		t.Errorf("5.7 desc annotation wrong: %+v", got["orders"][0].Columns)
	}
}

func TestGroupForeignKeys(t *testing.T) {
	rows := []rawFkRow{
		{Table: "orders", Column: "a", Constraint: "fk1", Position: 1, RefTable: nullStr("parent"), RefColumn: nullStr("x")},
		{Table: "orders", Column: "b", Constraint: "fk1", Position: 2, RefTable: nullStr("parent"), RefColumn: nullStr("y")},
		{Table: "orders", Column: "c", Constraint: "fk2", Position: 1, RefTable: nullStr("other"), RefColumn: nullStr("z")},
	}
	got := groupForeignKeys(rows)
	fks := got["orders"]
	if len(fks) != 2 {
		t.Fatalf("want 2 fks, got %d", len(fks))
	}
	if len(fks[0].Columns) != 2 || fks[0].Columns[1] != "b" || fks[0].RefColumns[1] != "y" {
		t.Errorf("composite fk wrong: %+v", fks[0])
	}
}

func TestDeriveKeyFlags(t *testing.T) {
	primarySet := map[string]bool{"id": true}
	indexes := []model.Index{
		{Name: "PRIMARY", Columns: []string{"id"}, Primary: true},
		{Name: "uk_no", Columns: []string{"order_no"}, Unique: true},
		{Name: "idx_ab", Columns: []string{"a", "b"}},
	}
	flags := deriveKeyFlags(indexes, primarySet)
	if flags["id"] != "PK" {
		t.Errorf("id = %q", flags["id"])
	}
	if flags["order_no"] != "UK" {
		t.Errorf("order_no = %q", flags["order_no"])
	}
	if flags["a"] != "IDX" || flags["b"] != "MUL" {
		t.Errorf("a=%q b=%q", flags["a"], flags["b"])
	}
}

func nullStr(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}
