package redis

import (
	"testing"
)

func TestIsNumericFieldName(t *testing.T) {
	cases := map[string]bool{
		"":      false,
		"0":     true,
		"12345": true,
		"12a":   false,
		"a12":   false,
		"name":  false,
		"202504": true,
	}
	for s, want := range cases {
		if got := isNumericFieldName(s); got != want {
			t.Errorf("isNumericFieldName(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestBuildRedisFieldCol(t *testing.T) {
	fs := &redisFieldStat{count: 3, types: map[string]int64{"int": 2, "string": 1}}
	col := buildRedisFieldCol("status", fs, 10)
	if col.Name != "status" || col.RawType != "int|string" {
		t.Fatalf("unexpected col: %+v", col)
	}
	if !col.Nullable {
		t.Fatal("3/10 覆盖应为可空")
	}
}

func TestBuildRedisFieldRawType(t *testing.T) {
	got := buildRedisFieldRawType(map[string]int64{"string": 5, "int": 9})
	if got != "int|string" {
		t.Fatalf("types 应按次数降序: %q", got)
	}
}
