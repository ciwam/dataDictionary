package render

import (
	"testing"
)

func TestGithubSlug(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"MySQL · order-center（mysql-prod-01）", "mysql--order-centermysql-prod-01"},
		{"库：order_db（12 张表）", "库order_db12-张表"},
		{"orders（订单主表）", "orders订单主表"},
		{"Hello World", "hello-world"},
		{"access_log", "access_log"},
	}
	for _, c := range cases {
		if got := githubSlug(c.in); got != c.want {
			t.Errorf("githubSlug(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMdEscape(t *testing.T) {
	if got := mdEscape("a|b"); got != `a\|b` {
		t.Errorf("pipe escape: %q", got)
	}
	if got := mdEscape("a\nb"); got != "a b" {
		t.Errorf("newline: %q", got)
	}
	if got := mdEscape("int32|double"); got != `int32\|double` {
		t.Errorf("union escape: %q", got)
	}
}

func TestTruncateComment(t *testing.T) {
	// 按 rune 截断，追加 … 且不超上限
	in := "这是一段很长的注释内容"
	got := truncateComment(in, 5)
	if len([]rune(got)) > 5 {
		t.Errorf("trunc length = %d", len([]rune(got)))
	}
	if truncateComment("short", 10) != "short" {
		t.Error("short string unchanged")
	}
}

func TestFileNameSlug(t *testing.T) {
	if got := fileNameSlug("core-db", 0); got != "core-db" {
		t.Errorf("got %q", got)
	}
	if got := fileNameSlug("核心业务库", 2); got != "source-3" {
		t.Errorf("non-ascii fallback: %q", got)
	}
}

func TestMongoDisplayPath(t *testing.T) {
	if got := mongoDisplayPath(false, "a.b[].c"); got != "a.b[].c" {
		t.Errorf("indent off should be unchanged: %q", got)
	}
	got := mongoDisplayPath(true, "a.b")
	if got != "　└ a.b" {
		t.Errorf("depth 1 indent: %q", got)
	}
	got = mongoDisplayPath(true, "a.b[].c")
	if got != "　　　└ a.b[].c" {
		t.Errorf("depth 3 indent: %q", got)
	}
	if mongoDisplayPath(true, "top") != "top" {
		t.Error("top-level path unchanged")
	}
}
