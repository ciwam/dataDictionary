package redis

import (
	"testing"
)

func TestParseScalar(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"1001", "int"},
		{"1735000000", "int(unix_ts)"},
		{"3.14", "float"},
		{`{"a":1}`, "json"},
		{"[1,2]", "json"},
		{"2026-01-01", "date"},
		{"hello world", "string"},
		{"", "string"},
	}
	for _, c := range cases {
		if got := parseScalar(c.in); got != c.want {
			t.Errorf("parseScalar(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestKeyPrefix(t *testing.T) {
	cases := []struct {
		key   string
		depth int
		want  string
	}{
		{"user:1001:profile", 1, "user"},
		{"user:1001:profile", 2, "user:1001"},
		{"simple", 1, "simple"},
		{"a:b:c", 3, "a:b:c"},
	}
	for _, c := range cases {
		if got := keyPrefix(c.key, ":", c.depth); got != c.want {
			t.Errorf("keyPrefix(%q, %d) = %q, want %q", c.key, c.depth, got, c.want)
		}
	}
}

func TestParseRedisURL(t *testing.T) {
	rc := RedisConfig{}
	parseRedisURL("redis://user:pass@10.0.0.1:6379/3?mode=cluster&addrs=a:1,b:2", &rc)
	if rc.Username != "user" || rc.Password != "pass" {
		t.Errorf("creds: %q %q", rc.Username, rc.Password)
	}
	if rc.DB != 3 {
		t.Errorf("db: %d", rc.DB)
	}
	if rc.Mode != "cluster" {
		t.Errorf("mode: %q", rc.Mode)
	}
	if len(rc.Addrs) != 2 {
		t.Errorf("addrs: %v", rc.Addrs)
	}
}

func TestLooksLikeDate(t *testing.T) {
	if !looksLikeDate("2026-01-01") {
		t.Error("should be date")
	}
	if looksLikeDate("12345678") {
		t.Error("short string not date")
	}
	if looksLikeDate("202a-01-01") {
		t.Error("non-digit not date")
	}
}
