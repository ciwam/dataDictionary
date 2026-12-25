package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExpandEnv(t *testing.T) {
	os.Setenv("TEST_VAR_X", "hello")
	defer os.Unsetenv("TEST_VAR_X")

	got, err := ExpandEnv("value: ${TEST_VAR_X}")
	if err != nil || got != "value: hello" {
		t.Errorf("got %q err %v", got, err)
	}
}

func TestExpandEnvDefault(t *testing.T) {
	os.Unsetenv("TEST_MISSING_VAR")
	got, err := ExpandEnv("value: ${TEST_MISSING_VAR:-fallback}")
	if err != nil || got != "value: fallback" {
		t.Errorf("got %q err %v", got, err)
	}
}

func TestExpandEnvMissing(t *testing.T) {
	os.Unsetenv("TEST_MISSING_VAR2")
	if _, err := ExpandEnv("value: ${TEST_MISSING_VAR2}"); err == nil {
		t.Error("missing var without default should error")
	}
}

func TestRedactURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"mongodb://user:secret@10.0.0.3:27017", "mongodb://user:***@10.0.0.3:27017"},
		{"mongodb+srv://user:secret@cluster.example.com/?authSource=admin", "mongodb+srv://user:***@cluster.example.com/?authSource=admin"},
		{"redis://:secret@10.0.0.1:6379/0", "redis://:***@10.0.0.1:6379/0"},
		{"mysql://root:pw@localhost:3306/db", "mysql://root:***@localhost:3306/db"},
		{"http://10.0.0.1:9200", "http://10.0.0.1:9200"},
		{"plain-text", "plain-text"},
	}
	for _, c := range cases {
		if got := RedactURL(c.in); got != c.want {
			t.Errorf("RedactURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestEnvPassword(t *testing.T) {
	if got := EnvPassword(DataSource{Name: "core-db"}, 0); got != "DATADICT_CORE_DB_PASSWORD" {
		t.Errorf("got %q", got)
	}
	if got := EnvPassword(DataSource{Name: "核心业务库"}, 2); got != "DATADICT_SOURCE_3_PASSWORD" {
		t.Errorf("non-ascii name should fall back to index, got %q", got)
	}
}

func TestLoadStrict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")
	// 未知键应在严格模式下报错
	content := `
sources:
  - name: test
    type: mysql
    host: 127.0.0.1
    unknow_key: oops
`
	os.WriteFile(path, []byte(content), 0o644)
	if _, err := Load(path); err == nil {
		t.Error("unknown key should fail in strict mode")
	}
}

func TestLoadValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ok.yaml")
	content := `
concurrency: 2
sources:
  - name: test
    type: mysql
    host: 127.0.0.1
    port: 3306
    user: u
    password: p
`
	os.WriteFile(path, []byte(content), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Concurrency != 2 {
		t.Errorf("concurrency = %d", cfg.Concurrency)
	}
	if cfg.Mysql.RowCountMode != "estimate" {
		t.Errorf("row_count_mode default = %q", cfg.Mysql.RowCountMode)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0].Password != "p" {
		t.Errorf("sources parse wrong: %+v", cfg.Sources)
	}
}

// Load 全链路 ${VAR} 展开（expandNode 须遍历 DocumentNode 根，占位符不能
// 按字面进入字段；§7.1）
func TestLoadEnvExpansion(t *testing.T) {
	os.Setenv("DATADICT_TEST_LOAD_PW", "s3cret")
	defer os.Unsetenv("DATADICT_TEST_LOAD_PW")
	os.Unsetenv("DATADICT_TEST_LOAD_MISSING")

	dir := t.TempDir()
	path := filepath.Join(dir, "env.yaml")
	content := `
sources:
  - name: envsrc
    type: mysql
    host: 127.0.0.1
    password: ${DATADICT_TEST_LOAD_PW}
`
	os.WriteFile(path, []byte(content), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources[0].Password != "s3cret" {
		t.Errorf("password not expanded: %q", cfg.Sources[0].Password)
	}

	// 未设置变量且无默认值 → Load 报错（§7.1 配置校验阶段）
	path2 := filepath.Join(dir, "missing.yaml")
	content2 := `
sources:
  - name: envsrc2
    type: mysql
    host: 127.0.0.1
    password: ${DATADICT_TEST_LOAD_MISSING}
`
	os.WriteFile(path2, []byte(content2), 0o644)
	if _, err := Load(path2); err == nil {
		t.Error("missing env var without default should fail Load")
	}
}

// 未配置 db 时 redis 数据源默认 -1（遍历所有 db，与显式 db: 0 区分）
func TestLoadRedisDBDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "redis.yaml")
	content := `
sources:
  - name: r1
    type: redis
    host: 127.0.0.1
  - name: r2
    type: redis
    host: 127.0.0.1
    db: 0
`
	os.WriteFile(path, []byte(content), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources[0].DB == nil || *cfg.Sources[0].DB != -1 {
		t.Errorf("unconfigured db should default to -1, got %v", cfg.Sources[0].DB)
	}
	if cfg.Sources[1].DB == nil || *cfg.Sources[1].DB != 0 {
		t.Errorf("explicit db: 0 should stay 0, got %v", cfg.Sources[1].DB)
	}
}

// 带引号的 ${VAR} 占位符展开为数字后 Load 必须成功（expandNode 需同时重置
// Style：引号风格残留会让重序列化输出 port: "6380"，严格解码进 int 报错）
func TestLoadEnvExpansionQuotedNumber(t *testing.T) {
	os.Setenv("DATADICT_TEST_PORT", "6380")
	defer os.Unsetenv("DATADICT_TEST_PORT")

	dir := t.TempDir()
	path := filepath.Join(dir, "quoted.yaml")
	content := `
sources:
  - name: q1
    type: redis
    host: 127.0.0.1
    port: "${DATADICT_TEST_PORT}"
`
	os.WriteFile(path, []byte(content), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources[0].Port != 6380 {
		t.Errorf("quoted numeric expansion should decode into int, got %d", cfg.Sources[0].Port)
	}
}

// 环境变量值为 null 形态时按字符串保留（expandNode 需恢复 Tag=!!str）：
// 否则重推为 YAML null 解码成空串，password 丢失后还会错误触发回落
func TestLoadEnvExpansionNullValue(t *testing.T) {
	os.Setenv("DATADICT_TEST_NULL_PW", "null")
	defer os.Unsetenv("DATADICT_TEST_NULL_PW")
	os.Setenv("DATADICT_TEST_NULL_PW2", "s3cret")

	dir := t.TempDir()
	path := filepath.Join(dir, "nullval.yaml")
	content := `
sources:
  - name: n1
    type: mysql
    host: 127.0.0.1
    password: ${DATADICT_TEST_NULL_PW}
  - name: n2
    type: mysql
    host: 127.0.0.1
    password: ${DATADICT_TEST_NULL_PW2}
`
	os.WriteFile(path, []byte(content), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sources[0].Password != "null" {
		t.Errorf("literal null env value should be kept as string, got %q", cfg.Sources[0].Password)
	}
	if cfg.Sources[1].Password != "s3cret" {
		t.Errorf("normal expansion broken: %q", cfg.Sources[1].Password)
	}
}

// 数据源级 row_count_mode 枚举校验：拼写错误应在配置期报错而非静默按
// estimate 处理
func TestValidateDataSourceRowCountMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bogus.yaml")
	content := `
sources:
  - name: m1
    type: mysql
    host: 127.0.0.1
    row_count_mode: estimat
`
	os.WriteFile(path, []byte(content), 0o644)
	if _, err := Load(path); err == nil {
		t.Error("bogus data-source row_count_mode should fail validate")
	}
}

// mongo expand_objects 未配置时默认 true（§7.1：嵌套对象默认展开为点路径列）
func TestExpandObjectsDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mongo.yaml")
	content := `
sources:
  - name: mg
    type: mongo
    host: 127.0.0.1
`
	os.WriteFile(path, []byte(content), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Mongo.ExpandObjectsOrDefault() {
		t.Error("unconfigured expand_objects should default to true")
	}
	falseV := false
	cfg.Mongo.ExpandObjects = &falseV
	if cfg.Mongo.ExpandObjectsOrDefault() {
		t.Error("explicit expand_objects: false should stay false")
	}
}
