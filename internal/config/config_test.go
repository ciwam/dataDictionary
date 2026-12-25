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
