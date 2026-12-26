package mysql

import (
	"context"
	"log/slog"
	"testing"

	"datadict/internal/config"
)

// 回归测试：列必须按 TABLE_NAME 分组（曾误用 COLUMN_NAME 作键，
// 导致生成的字典字段表全空）。
func TestAssembleTablesColumnsByTable(t *testing.T) {
	tables := []rawTable{
		{Name: "orders", TableType: "BASE TABLE", Comment: nullStr("订单主表")},
		{Name: "users", TableType: "BASE TABLE"},
	}
	columns := []rawColumn{
		{Table: "orders", Name: "id", ColumnType: "bigint", DataType: "bigint", Nullable: "NO", Key: "PRI"},
		{Table: "orders", Name: "amount", ColumnType: "decimal(10,2)", DataType: "decimal", Nullable: "YES"},
		{Table: "users", Name: "uid", ColumnType: "int", DataType: "int", Nullable: "NO", Key: "PRI"},
	}
	c := &collector{cfg: config.DataSource{Name: "t", RowCountMode: "estimate"}, log: slog.Default()}
	got := assembleTables(context.Background(), "agent2_prd", tables, columns, nil, nil, c)
	if len(got) != 2 {
		t.Fatalf("want 2 tables, got %d", len(got))
	}
	byName := map[string]int{}
	for i, tbl := range got {
		byName[tbl.Name] = i
	}
	if len(got[byName["orders"]].Columns) != 2 {
		t.Errorf("orders should have 2 columns, got %d", len(got[byName["orders"]].Columns))
	}
	if len(got[byName["users"]].Columns) != 1 {
		t.Errorf("users should have 1 column, got %d", len(got[byName["users"]].Columns))
	}
}
