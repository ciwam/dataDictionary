package mongo

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson"

	"datadict/internal/model"
)

func TestFlattenBasic(t *testing.T) {
	doc := bson.M{
		"_id":   "x",
		"name":  "tom",
		"age":   int32(18),
		"score": float64(95.5),
		"ok":    true,
		"tags":  bson.A{"a", "b"},
		"address": bson.M{
			"city": "SH",
			"geo":  bson.M{"lat": float64(1), "lng": float64(2)},
		},
		"items": bson.A{bson.M{"sku": "s1", "qty": int32(1)}},
	}
	stats := map[string]*FieldStat{}
	flatten("", doc, stats, 0, 3, true)

	mustHave := []string{"_id", "name", "age", "score", "ok", "tags", "address", "address.city", "address.geo", "address.geo.lat", "items", "items[].sku", "items[].qty"}
	for _, p := range mustHave {
		if _, ok := stats[p]; !ok {
			t.Errorf("missing path %q; got %v", p, keys(stats))
		}
	}
	if stats["name"].Types[bsonString] != 1 {
		t.Error("name should be string")
	}
	if stats["tags"].Extra["kind"] != "array" {
		t.Error("tags should be array kind")
	}
	if stats["address"].Extra["kind"] != "object" {
		t.Error("address should be object kind")
	}
}

func TestFlattenDigitMerge(t *testing.T) {
	doc := bson.M{"a": bson.A{bson.M{"b": "x"}, bson.M{"b": "y"}}}
	stats := map[string]*FieldStat{}
	flatten("", doc, stats, 0, 3, true)
	// a.0.b 归并为 a[].b
	if _, ok := stats["a[].b"]; !ok {
		t.Errorf("digit segment should merge to a[].b; got %v", keys(stats))
	}
	if _, ok := stats["a.0.b"]; ok {
		t.Error("a.0.b should not exist")
	}
}

func TestFlattenMaxDepth(t *testing.T) {
	doc := bson.M{"l1": bson.M{"l2": bson.M{"l3": bson.M{"l4": "deep"}}}}
	stats := map[string]*FieldStat{}
	flatten("", doc, stats, 0, 2, true)
	// l3 折叠（depth+1=3 > maxDepth=2），l4 不展开
	if _, ok := stats["l1.l2.l3.l4"]; ok {
		t.Error("l4 should be folded away")
	}
	if stats["l1.l2.l3"].Extra["folded"] != "true" {
		t.Errorf("l3 should be folded: %+v", stats["l1.l2.l3"].Extra)
	}
}

func TestStatsToColumns(t *testing.T) {
	stats := map[string]*FieldStat{
		"_id":      {Path: "_id", Types: map[BSONType]int64{bsonOID: 2}, Count: 2, Extra: map[string]string{}},
		"name":     {Path: "name", Types: map[BSONType]int64{bsonString: 2}, Count: 2, Extra: map[string]string{}},
		"age":      {Path: "age", Types: map[BSONType]int64{bsonInt32: 1, bsonInt64: 1}, Count: 2, Extra: map[string]string{}},
		"optional": {Path: "optional", Types: map[BSONType]int64{bsonString: 1}, Count: 1, Extra: map[string]string{}},
		"tags":     {Path: "tags", Types: map[BSONType]int64{bsonArray: 2}, Count: 2, Extra: map[string]string{"kind": "array"}},
		"tags[]":   {Path: "tags[]", Types: map[BSONType]int64{bsonString: 3}, Count: 3, Extra: map[string]string{}},
	}
	cols := statsToColumns(stats, 2, map[string]schemaField{}, nil, 3, nil)
	byName := map[string]Col{}
	for _, c := range cols {
		byName[c.Name] = Col{RawType: c.RawType, Nullable: c.Nullable, PK: c.PrimaryKey}
	}
	if byName["_id"].RawType != "objectId" || !byName["_id"].PK {
		t.Errorf("_id wrong: %+v", byName["_id"])
	}
	if byName["age"].RawType != "int32|int64" {
		t.Errorf("age union: %q", byName["age"].RawType)
	}
	if !byName["optional"].Nullable {
		t.Error("optional should be nullable (count < sampled)")
	}
	if byName["tags"].RawType != "array (string)" {
		t.Errorf("tags array element type: %q", byName["tags"].RawType)
	}
}

type Col struct {
	RawType  string
	Nullable bool
	PK       bool
}

func keys(m map[string]*FieldStat) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestStatsToColumnsKeyFlags(t *testing.T) {
	stats := map[string]*FieldStat{
		"_id":   {Path: "_id", Types: map[BSONType]int64{bsonOID: 1}, Count: 1, Extra: map[string]string{}},
		"email": {Path: "email", Types: map[BSONType]int64{bsonString: 1}, Count: 1, Extra: map[string]string{}},
	}
	cols := statsToColumns(stats, 1, map[string]schemaField{}, nil, 3, map[string]bool{"email": true})
	byName := map[string]string{}
	for _, c := range cols {
		byName[c.Name] = c.Extra[model.ExtraKey]
	}
	if byName["_id"] != "PK" {
		t.Errorf("_id key flag = %q, want PK", byName["_id"])
	}
	if byName["email"] != "UK" {
		t.Errorf("email key flag = %q, want UK", byName["email"])
	}
}

func TestFlattenFoldCommentDepth(t *testing.T) {
	doc := bson.M{"l1": bson.M{"l2": bson.M{"l3": bson.M{"l4": "deep"}}}}
	stats := map[string]*FieldStat{}
	flatten("", doc, stats, 0, 5, true)
	// maxDepth=5 时 l2 展开到 l3/l4，无折叠；用 maxDepth=1 验证折叠注释引用真实深度
	stats2 := map[string]*FieldStat{}
	flatten("", doc, stats2, 0, 1, true)
	cols := statsToColumns(stats2, 1, map[string]schemaField{}, nil, 1, nil)
	found := false
	for _, c := range cols {
		if c.Name == "l1.l2" {
			found = true
			if !strings.Contains(c.Comment, "嵌套超过 1 层") {
				t.Errorf("fold comment should reference maxDepth=1: %q", c.Comment)
			}
		}
	}
	if !found {
		t.Errorf("l1.l2 not folded: %v", cols)
	}
}
