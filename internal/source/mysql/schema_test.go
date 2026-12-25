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
	got := groupIndexes(rows)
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

func TestIsAtLeast(t *testing.T) {
	cases := []struct {
		v    string
		maj, min, patch int
		want bool
	}{
		{"8.0.30", 5, 7, 6, true},
		{"5.7.40", 5, 7, 6, true},
		{"5.7.5", 5, 7, 6, false},
		{"5.6.51", 5, 7, 6, false},
	}
	for _, c := range cases {
		if got := isAtLeast(c.v, c.maj, c.min, c.patch); got != c.want {
			t.Errorf("isAtLeast(%q) = %v, want %v", c.v, got, c.want)
		}
	}
}

func strPtr(s string) *string { return &s }
func nullStr(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}
