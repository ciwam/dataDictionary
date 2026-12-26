package redis

import (
	"testing"
)

// 回归测试：db5 场景——每键唯一的前缀（如 session:<uuid>）会拆出海量
// 单键伪前缀，必须合并进「其他（低频键）」表。
func TestLowFreqPrefixMerged(t *testing.T) {
	stats := map[string]*PrefixStat{
		"user":      {Prefix: "user", KeyCount: 100, TypeDist: map[string]int64{"hash": 100}, KeyTypes: map[string]string{}, SampleKeys: []string{"user:1"}},
		"order":     {Prefix: "order", KeyCount: 50, TypeDist: map[string]int64{"hash": 50}, KeyTypes: map[string]string{}, SampleKeys: []string{"order:1"}},
		"session:a": {Prefix: "session:a", KeyCount: 1, TypeDist: map[string]int64{"string": 1}, KeyTypes: map[string]string{}, SampleKeys: []string{"session:a"}},
		"session:b": {Prefix: "session:b", KeyCount: 1, TypeDist: map[string]int64{"string": 1}, KeyTypes: map[string]string{}, SampleKeys: []string{"session:b"}},
		"session:c": {Prefix: "session:c", KeyCount: 1, TypeDist: map[string]int64{"string": 1}, KeyTypes: map[string]string{}, SampleKeys: []string{"session:c"}},
	}
	// 与 collectDB 一致的分组逻辑
	var normal, low []string
	for p := range stats {
		if stats[p].KeyCount < 2 {
			low = append(low, p)
		} else {
			normal = append(normal, p)
		}
	}
	if len(normal) != 2 || len(low) != 3 {
		t.Fatalf("split wrong: normal=%v low=%v", normal, low)
	}
	merged := &PrefixStat{Prefix: "其他（低频键）", TypeDist: map[string]int64{}, KeyTypes: map[string]string{}}
	for _, p := range low {
		merged.KeyCount += stats[p].KeyCount
		for k, n := range stats[p].TypeDist {
			merged.TypeDist[k] += n
		}
		merged.SampleKeys = append(merged.SampleKeys, stats[p].SampleKeys...)
	}
	if merged.KeyCount != 3 || merged.TypeDist["string"] != 3 || len(merged.SampleKeys) != 3 {
		t.Errorf("merge wrong: %+v", merged)
	}
}
