package recall

import (
	"reflect"
	"testing"
)

func fullCfg() Config {
	return Config{Dense: true, Bm25: true, Entity: true, Title: true, Time: true,
		PerChannelK: 20, RRFK: 60, PoolCap: 40}
}

func TestQueryFusesDenseAndEntity(t *testing.T) {
	idx := NewIndex(fullCfg())
	idx.Build([]Doc{
		{ChunkID: "c_dense", Project: "mine", Scope: "project:mine", Status: "active", Title: TitleText("a.md", ""), Text: "hello world"},
		{ChunkID: "c_ent", Project: "mine", Scope: "project:mine", Status: "active", Title: TitleText("b.md", ""), Text: "配置 rate-limit 上限"},
	})
	// dense 路只召回 c_dense；query 实体 rate-limit 命中 c_ent。
	qr := idx.Query("rate-limit", []string{"c_dense"}, allVisible())
	poolSet := map[string]bool{}
	for _, cid := range qr.Pool {
		poolSet[cid] = true
	}
	if !poolSet["c_dense"] || !poolSet["c_ent"] {
		t.Fatalf("dense 与实体命中都应入池：%v", qr.Pool)
	}
	if !reflect.DeepEqual(qr.MatchedBy["c_dense"], []string{"dense"}) {
		t.Fatalf("c_dense matched_by=%v，期望 [dense]", qr.MatchedBy["c_dense"])
	}
	// c_ent 正文含 rate-limit：实体路与 BM25 路同时认可（同 token）。
	if !reflect.DeepEqual(qr.MatchedBy["c_ent"], []string{"bm25", "entity"}) {
		t.Fatalf("c_ent matched_by=%v，期望 [bm25 entity]", qr.MatchedBy["c_ent"])
	}
}

// TestQueryPerChannelIsolation 跨项目实体同名 token 不得穿透（每一路都过隔离谓词）。
func TestQueryPerChannelIsolation(t *testing.T) {
	idx := NewIndex(fullCfg())
	idx.Build([]Doc{
		{ChunkID: "c_mine", Project: "mine", Scope: "project:mine", Status: "active", Title: TitleText("a.md", "构建"), Text: "构建 rate-limit"},
		{ChunkID: "c_cross", Project: "other", Scope: "project:other", Status: "active", Title: TitleText("a.md", "构建"), Text: "构建 rate-limit"},
	})
	vis := scopedVisible(func(scope, project string) bool { return project == "mine" })
	// query 同时给实体 + 标题 + bm25 线索；c_cross 同名但跨项目，任何路都不得召回它。
	qr := idx.Query("rate-limit 构建", nil, vis)
	for _, cid := range qr.Pool {
		if cid == "c_cross" {
			t.Fatal("跨项目同名 token 穿透了隔离（多路融合泄漏）")
		}
	}
	if len(qr.Pool) == 0 {
		t.Fatal("本项目文档应被召回")
	}
}

// TestQueryMultiChannelMatchedBy 同一 doc 被多路认可 → matched_by 含多路。
func TestQueryMultiChannelMatchedBy(t *testing.T) {
	idx := NewIndex(fullCfg())
	idx.Build([]Doc{
		{ChunkID: "c_multi", Project: "mine", Scope: "project:mine", Status: "active",
			Title: TitleText("rate-limit.md", ""), Text: "rate-limit rate-limit 配置"},
	})
	// dense 召回它 + 实体(rate-limit) + 标题(rate-limit.md→rate-limit) + bm25。
	qr := idx.Query("rate-limit", []string{"c_multi"}, allVisible())
	got := qr.MatchedBy["c_multi"]
	want := []string{"bm25", "dense", "entity", "title"} // 排序后
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matched_by=%v，期望 %v", got, want)
	}
}

// TestQueryDenseOnlyEquivalence 仅开 dense 时，池=RRF(dense)=dense 原序（单路退化保持次序）。
func TestQueryDenseOnlyEquivalence(t *testing.T) {
	cfg := Config{Dense: true, Bm25: false, Entity: false, Title: false, Time: false,
		PerChannelK: 20, RRFK: 60, PoolCap: 40}
	idx := NewIndex(cfg)
	idx.Build([]Doc{
		{ChunkID: "c1", Project: "p", Scope: "project:p", Status: "active", Text: "构建 rate-limit"},
		{ChunkID: "c2", Project: "p", Scope: "project:p", Status: "active", Text: "rate-limit 无关"},
	})
	denseRanked := []string{"c2", "c1"} // dense 原序（sim 降序）
	qr := idx.Query("rate-limit", denseRanked, allVisible())
	if !reflect.DeepEqual(qr.Pool, denseRanked) {
		t.Fatalf("dense-only 池应保持 dense 原序：%v，期望 %v", qr.Pool, denseRanked)
	}
	for _, cid := range qr.Pool {
		if !reflect.DeepEqual(qr.MatchedBy[cid], []string{"dense"}) {
			t.Fatalf("dense-only matched_by 应仅 [dense]：%v", qr.MatchedBy[cid])
		}
	}
}

// TestAddIdempotentSameChunk 同 chunkID 重入只刷新元数据，不重复倒排。
func TestAddIdempotentSameChunk(t *testing.T) {
	idx := NewIndex(fullCfg())
	d := Doc{ChunkID: "c1", Project: "p", Scope: "project:p", Status: "active", Text: "rate-limit rate-limit"}
	idx.Build([]Doc{d})
	before := len(idx.entityInv["rate-limit"])
	idx.Add(Doc{ChunkID: "c1", Project: "p", Scope: "project:p", Status: "historical", Text: "rate-limit rate-limit"})
	if len(idx.entityInv["rate-limit"]) != before {
		t.Fatalf("同 chunk 重入不应重复倒排：before=%d after=%d", before, len(idx.entityInv["rate-limit"]))
	}
	if idx.docs["c1"].status != "historical" {
		t.Fatal("重入应刷新 status")
	}
	if idx.N != 1 {
		t.Fatalf("N 应仍为 1，得 %d", idx.N)
	}
}
