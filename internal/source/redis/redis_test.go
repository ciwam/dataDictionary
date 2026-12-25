package redis

import (
	"regexp"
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
	if err := parseRedisURL("redis://user:pass@10.0.0.1:6379/3?mode=cluster&addrs=a:1,b:2", &rc); err != nil {
		t.Fatal(err)
	}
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

// 特殊字符密码经 percent-decoding 还原、URL host 覆盖分字段地址（§7.1 url 优先）
func TestParseRedisURLSpecialChars(t *testing.T) {
	rc := RedisConfig{Addrs: []string{"old:6379"}}
	if err := parseRedisURL("redis://user:p%40ss%3Aw%2Frd@10.0.0.9:6380/1", &rc); err != nil {
		t.Fatal(err)
	}
	if rc.Password != "p@ss:w/rd" {
		t.Errorf("password not percent-decoded: %q", rc.Password)
	}
	if len(rc.Addrs) != 1 || rc.Addrs[0] != "10.0.0.9:6380" {
		t.Errorf("URL host should override field-form addrs: %v", rc.Addrs)
	}
	if rc.TLSConfig != nil {
		t.Error("redis:// should not enable TLS")
	}

	rc2 := RedisConfig{}
	if err := parseRedisURL("rediss://:pw@[::1]:6379", &rc2); err != nil {
		t.Fatal(err)
	}
	if rc2.TLSConfig == nil {
		t.Error("rediss:// should enable TLS")
	}
	if len(rc2.Addrs) != 1 || rc2.Addrs[0] != "[::1]:6379" {
		t.Errorf("IPv6 addr: %v", rc2.Addrs)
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

func TestMatchPrefixes(t *testing.T) {
	inc, err := compileRe([]string{`^app:`})
	if err != nil {
		t.Fatal(err)
	}
	exc, err := compileRe([]string{`^tmp:`})
	if err != nil {
		t.Fatal(err)
	}
	if !matchPrefixes(nil, nil, "anything") {
		t.Error("no filters should pass")
	}
	if !matchPrefixes(inc, exc, "app:user:1") {
		t.Error("include hit should pass")
	}
	if matchPrefixes(inc, exc, "other:key") {
		t.Error("include miss should be filtered")
	}
	// exclude 命中应覆盖 include 命中（include 白名单放行、exclude 黑名单
	// 仍能过滤；两者都命中的关键场景）
	excSub, err := compileRe([]string{`tmp:`}) // 无锚点："app:tmp:1" 也命中
	if err != nil {
		t.Fatal(err)
	}
	if matchPrefixes(inc, excSub, "app:tmp:1") {
		t.Error("exclude should override include hit")
	}
	// 锚定 exclude ^tmp: 不命中 "app:tmp:1"，include 命中者应保留
	if !matchPrefixes(inc, exc, "app:tmp:1") {
		t.Error("include hit not excluded by anchored exclude should pass")
	}
	if matchPrefixes(nil, exc, "tmp:1") {
		t.Error("exclude hit should be filtered")
	}
}

func TestForShardOptsRequired(t *testing.T) {
	agg := newPrefixAgg()
	opts := ScanOptions{Match: "*", Count: 100, Sep: ":", Depth: 2}
	shard := agg.ForShard("s1", opts)
	if shard.opts.Depth != 2 || shard.opts.Count != 100 {
		t.Fatalf("opts not stored: %+v", shard.opts)
	}
	shard.Add("user:1001:profile")
	shard.Add("user:2002:name")
	// depth=2 前缀应为 "user:1001"/"user:2002"
	merged := agg.Merge()
	if len(merged) != 2 {
		t.Errorf("want 2 prefixes at depth 2, got %v", keysOf(merged))
	}
	if _, ok := merged["user:1001"]; !ok {
		t.Errorf("missing user:1001: %v", keysOf(merged))
	}
}

func TestShardAggPrefixFilter(t *testing.T) {
	agg := newPrefixAgg()
	opts := ScanOptions{
		Match: "*", Count: 100, Sep: ":", Depth: 1,
		ExcludeRegexes: mustCompileRe(t, []string{`^tmp:`}),
	}
	shard := agg.ForShard("s", opts)
	shard.Add("user:1")
	shard.Add("tmp:x")
	merged := agg.Merge()
	if _, ok := merged["tmp"]; ok {
		t.Error("excluded prefix should not appear")
	}
	if _, ok := merged["user"]; !ok {
		t.Error("user prefix should appear")
	}
}

func mustCompileRe(t *testing.T, patterns []string) []*regexp.Regexp {
	t.Helper()
	res, err := compileRe(patterns)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func keysOf(m map[string]*PrefixStat) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
