package filter

import "testing"

func TestMatchDatabase(t *testing.T) {
	f, err := Compile(
		nil,
		[]string{`^legacy_`},
		nil, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		want bool
	}{
		{"biz_order", true},
		{"mysql", false},
		{"information_schema", false},
		{"admin", false},
		{"legacy_old", false},
	}
	for _, c := range cases {
		if got := f.MatchDatabase(c.name); got != c.want {
			t.Errorf("MatchDatabase(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestMatchDatabaseIncludeWhitelist(t *testing.T) {
	f, err := Compile([]string{`^mysql$`}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 显式 include 命中优先于内置系统库跳过（§3.3）
	if !f.MatchDatabase("mysql") {
		t.Error("explicit include mysql should be collected")
	}
	if f.MatchDatabase("information_schema") {
		t.Error("information_schema not in include should be skipped")
	}
}

func TestMatchTable(t *testing.T) {
	f, err := Compile(nil, nil, nil, []string{`^tmp_`, `_bak$`})
	if err != nil {
		t.Fatal(err)
	}
	if f.MatchTable("db", "tmp_x") {
		t.Error("tmp_x should be excluded")
	}
	if f.MatchTable("db", "orders_bak") {
		t.Error("orders_bak should be excluded")
	}
	if !f.MatchTable("db", "orders") {
		t.Error("orders should pass")
	}
}

func TestCompileInvalidRegex(t *testing.T) {
	if _, err := Compile([]string{"[invalid"}, nil, nil, nil); err == nil {
		t.Error("invalid regex should error at compile time")
	}
}
