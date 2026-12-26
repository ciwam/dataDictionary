package mysql

import "testing"

// 回归测试：MySQL 8 表达式默认值的字符集前缀清洗（线上 agent2_prd
// 的 draft_json 默认值曾原样输出 _utf8mb4\'{}\'）。
func TestNormalizeColumnDefault(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`_utf8mb4\'{}\'`, `{}`},
		{`_utf8mb4\'\'`, `''`},           // charset 包裹的空串字面量 → 字面空串
		{`_binary\'abc\'`, `abc`},
		{"", "''"},                        // 空串默认值 → ''
		{"NULL", "NULL"},
		{"null", "NULL"},
		{"0", "0"},
		{"CURRENT_TIMESTAMP", "CURRENT_TIMESTAMP"},
		{"now()", "now()"},
		{"v1", "v1"},
	}
	for _, c := range cases {
		if got := normalizeColumnDefault(c.in); got != c.want {
			t.Errorf("normalizeColumnDefault(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
