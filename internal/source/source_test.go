package source_test

// 集成 smoke：四种数据源工厂必须全部注册可用。redis/es 的 init() 通过
// 空白导入（cmd/datadict/main.go）触发；漏导入时 source.New 返回
// "unknown source type"，该测试防止注册图回归。

import (
	"context"
	"strings"
	"testing"

	"datadict/internal/config"
	"datadict/internal/source"

	_ "datadict/internal/source/es"
	_ "datadict/internal/source/mongo"
	_ "datadict/internal/source/mysql"
	_ "datadict/internal/source/redis"
)

func TestNewAllTypesRegistered(t *testing.T) {
	cases := []config.DataSource{
		{Name: "m1", Type: "mysql", Host: "127.0.0.1"},
		{Name: "mo1", Type: "mongo", Host: "127.0.0.1"},
		{Name: "r1", Type: "redis", Host: "127.0.0.1"},
		{Name: "e1", Type: "es", Addresses: []string{"http://127.0.0.1:9200"}},
	}
	for _, sc := range cases {
		ds, err := source.New(context.Background(), sc, &config.Config{})
		if err != nil {
			t.Errorf("source.New(%s): %v", sc.Type, err)
			continue
		}
		if ds.Type() != sc.Type {
			t.Errorf("Type() = %q, want %q", ds.Type(), sc.Type)
		}
		_ = ds.Close()
	}
}

func TestNewUnknownType(t *testing.T) {
	_, err := source.New(context.Background(), config.DataSource{Name: "x", Type: "oracle"}, &config.Config{})
	if err == nil || !strings.Contains(err.Error(), "unknown source type") {
		t.Errorf("want unknown source type error, got %v", err)
	}
}
