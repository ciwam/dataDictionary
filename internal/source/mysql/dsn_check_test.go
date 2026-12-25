package mysql

import (
	"strings"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"

	"datadict/internal/config"
)

// 特殊字符密码不被破坏（FormatDSN 转义）
func TestBuildDSNSpecialChars(t *testing.T) {
	dsn, err := buildDSN(config.DataSource{Name: "db-src", User: "ad@min", Password: "p@ss:wo/rd", Host: "db1", Port: 3306})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "tcp(db1:3306)") {
		t.Errorf("addr wrong: %s", dsn)
	}
	// go-sql-driver 自身能解析回来即证明转义正确
	_, err = gomysql.ParseDSN(dsn)
	if err != nil {
		t.Errorf("driver parse failed: %v", err)
	}
}

func TestToDriverDSNURL(t *testing.T) {
	dsn, err := toDriverDSN("s1", "mysql://u%40x:p%40ss@db1.example.com:3307/mydb?charset=utf8", nil, "", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "tcp(db1.example.com:3307)") || !strings.Contains(dsn, "/mydb") {
		t.Errorf("dsn wrong: %s", dsn)
	}
	_, err = gomysql.ParseDSN(dsn)
	if err != nil {
		t.Errorf("driver parse failed: %v", err)
	}
}

// URL 形式且配置树 tls:true 时传输加密不被静默丢弃（URL 自带 tls 参数则不覆盖）
func TestToDriverDSNTLS(t *testing.T) {
	tlsOn := true
	dsn, err := toDriverDSN("s1", "mysql://u:p@db1.example.com:3306/mydb", &tlsOn, "", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "tls=skip-verify") {
		t.Errorf("config tls=true should be applied to URL-form DSN: %s", dsn)
	}
	dsn, err = toDriverDSN("s1", "mysql://u:p@db1.example.com:3306/mydb?tls=true", &tlsOn, "", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "tls=true") {
		t.Errorf("URL tls param should be preserved: %s", dsn)
	}
}

// ca_cert 非空且未跳过校验时注册自定义 TLS（RootCAs），不再降级 skip-verify；
// 注册名按数据源唯一化，多源不互相覆盖
func TestToDriverDSNCA(t *testing.T) {
	// 真实 PEM（AppendCertsFromPEM 才会成功）；内容无关紧要，仅要求可解析
	pem := "-----BEGIN CERTIFICATE-----\nMIIC/zCCAeegAwIBAgIUDiPK8wCVoxpEOiwx4S0Z4v5grb4wDQYJKoZIhvcNAQEL\nBQAwDzENMAsGA1UEAwwEdGVzdDAeFw0yNjEyMjUxNTI3MDFaFw0yNjEyMjYxNTI3\nMDFaMA8xDTALBgNVBAMMBHRlc3QwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEK\nAoIBAQCNLZLBvjb03ocLquu0FzKHXKZNvaxg6YIUFkJKpQfsybaeg+JUh0eVo0qA\n3Vv70AZmEU3yxaYS4S93Xrlo4btQjnWBDHyw3CGOP+2S5PY9PIgOwqh4KTJbbDfv\nE4zvE3sKm+1ft0l5JutVy0eOKOffBAcpnO9WvT0Of6KTw33Q+ErrZw+UguVUR1El\n47zBT1SnEk38FMGSFuYMejeno/a5qfwrrm74/5QQBQioIh6/Bu/pR45FKvIcg9ay\nDeXkit6D0Un6JZBiDb2eSdmovp5KIZt+DZZ/YYbpMBgrCAN54i+j+woGgKCBBdSZ\n/+AScUOmNBmplSBV5SJydaJVL9Z3AgMBAAGjUzBRMB0GA1UdDgQWBBS7IvQO7CIY\neF9jkrs1iBgkhqVDrjAfBgNVHSMEGDAWgBS7IvQO7CIYeF9jkrs1iBgkhqVDrjAP\nBgNVHRMBAf8EBTADAQH/MA0GCSqGSIb3DQEBCwUAA4IBAQBO4kUnxhi5l8xWR9OW\nFunCV16I4PZwnss+Tcv/lL7wNjjvnS9OWanrBKkhPV5nli+d+ykAI4YFQFUyjmVF\nmsGl0qxyZ8grFomlQQ31KfjrVl+22+bW7FLVbsOylF37uUOrkH1c8ebzeZ+mtrjo\nkQ05ESYAvQQi88jykumEQyNrLDzFgyffT2XqxQjPet3ZBnpqOM3Z3Z4hp8n4T8rA\n28WJ10tBoGFeEqF+g3QI7qIJknQlVNr29gVNORlJY3mxG74SDLdJXfM28nFPlZQK\nLTO1ovIk3Y+Q60O0ASNr9cm2ZqTogCndtVewKLQ2PKiqticMbUBQQ2W8v9G/XZ1M\nSY7r\n-----END CERTIFICATE-----\n"
	tlsOn := true
	dsn, err := toDriverDSN("core-db", "mysql://u:p@db1.example.com:3306/mydb", &tlsOn, pem, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "tls=datadict-core-db-") {
		t.Errorf("ca_cert should register per-source TLS config: %s", dsn)
	}
	_, err = gomysql.ParseDSN(dsn)
	if err != nil {
		t.Errorf("driver parse failed: %v", err)
	}

	// 不同数据源名的注册键必须不同（进程级注册表不互相覆盖）
	dsn2, err := toDriverDSN("other-db", "mysql://u:p@db2.example.com:3306/mydb", &tlsOn, pem, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn2, "tls=datadict-other-db-") {
		t.Errorf("second source should get its own TLS name: %s", dsn2)
	}
}

// 归一化碰撞消歧：不同数据源名（"a.b" 与 "a-b"）归一化后同名，但 fnv 哈希
// 后缀保证注册键不同（进程级注册表不互相覆盖）
func TestTLSConfigNameCollision(t *testing.T) {
	n1 := tlsConfigName("a.b")
	n2 := tlsConfigName("a-b")
	if n1 == n2 {
		t.Errorf("collision: %q and %q both map to %q", "a.b", "a-b", n1)
	}
	if n1 != tlsConfigName("a.b") {
		t.Error("tlsConfigName should be deterministic")
	}
}

// §7.1 url 与分字段并存时「以 url 为准，分字段仅作缺省补齐」：URL 未携带
// userinfo 而分字段配置了 user/password 时回填
func TestToDriverDSNUserinfoBackfill(t *testing.T) {
	dsn, err := toDriverDSN("s1", "mysql://db1.example.com:3306/mydb", nil, "", false, "u2", "p2")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.User != "u2" || parsed.Passwd != "p2" {
		t.Errorf("field-form creds should backfill URL without userinfo: user=%q passwd=%q", parsed.User, parsed.Passwd)
	}
	// URL 自带 userinfo 时以 url 为准，分字段不覆盖
	dsn, err = toDriverDSN("s1", "mysql://u1:p1@db1.example.com:3306/mydb", nil, "", false, "u2", "p2")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err = gomysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.User != "u1" || parsed.Passwd != "p1" {
		t.Errorf("URL userinfo should win: user=%q passwd=%q", parsed.User, parsed.Passwd)
	}
}

// ca_cert 读取/解析失败必须报错，不得静默降级 skip-verify（中间人风险不可见）
func TestBuildDSNCAError(t *testing.T) {
	dsn, err := buildDSN(config.DataSource{Name: "s1", Host: "db1", Port: 3306, CACert: "/nonexistent/ca.pem", TLS: boolPtr(true)})
	if err == nil {
		t.Fatalf("invalid ca_cert should fail, got dsn %s", dsn)
	}
	if strings.Contains(err.Error(), "skip-verify") {
		t.Errorf("should not silently fall back: %v", err)
	}
}

// url 路径库名段等价 database 字段（§7.1 单库语义）
func TestDatabaseFromURL(t *testing.T) {
	if got := databaseFromURL("mysql://u:p@db1:3306/orders?charset=utf8"); got != "orders" {
		t.Errorf("got %q", got)
	}
	if got := databaseFromURL("mysql://u:p@db1:3306"); got != "" {
		t.Errorf("no path should be empty, got %q", got)
	}
}

func boolPtr(b bool) *bool { return &b }
