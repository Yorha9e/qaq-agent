package recall

import "testing"

// TestBM25TermFrequencyMonotonicity 同长度下，query 词频越高分越高（BM25 tf 饱和单调）。
func TestBM25TermFrequencyMonotonicity(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_hi", Text: "alpha alpha alpha"}, // tf=3
		{ChunkID: "c_lo", Text: "alpha beta gamma"},  // tf=1
	})
	_, scores := idx.bm25Channel("alpha", allVisible())
	if scores["c_hi"] <= scores["c_lo"] {
		t.Fatalf("词频高应分高：hi=%.4f lo=%.4f", scores["c_hi"], scores["c_lo"])
	}
}

// TestBM25LengthNormalization 同 tf 下，短文档分高于长文档（b=0.75 长度归一）。
func TestBM25LengthNormalization(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_short", Text: "alpha beta"},                         // |d|=2
		{ChunkID: "c_long", Text: "alpha beta gamma delta epsilon zeta"}, // |d|=6
	})
	_, scores := idx.bm25Channel("alpha", allVisible())
	if scores["c_short"] <= scores["c_long"] {
		t.Fatalf("短文档应分高：short=%.4f long=%.4f", scores["c_short"], scores["c_long"])
	}
}

// TestBM25IDFPositive IDF 恒正（ln(...+1) 形式），常见词 IDF 低于罕见词。
func TestBM25IDFPositive(t *testing.T) {
	idx := NewIndex(Config{})
	idx.Build([]Doc{
		{ChunkID: "c1", Text: "common rare"},
		{ChunkID: "c2", Text: "common"},
		{ChunkID: "c3", Text: "common"},
	})
	if idx.idf(1) <= 0 {
		t.Fatal("IDF 应恒正")
	}
	// rare: df=1；common: df=3。罕见词 IDF 应更高。
	if !(idx.idf(idx.df["rare"]) > idx.idf(idx.df["common"])) {
		t.Fatalf("罕见词 IDF 应更高：rare=%.4f common=%.4f", idx.idf(idx.df["rare"]), idx.idf(idx.df["common"]))
	}
}

// TestBM25ChannelOrdersByScore BM25 路按分数降序返回，并列按 chunk_id。
func TestBM25ChannelOrdersByScore(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_b", Text: "target target target"}, // 最高分
		{ChunkID: "c_a", Text: "target target"},        // 次高
		{ChunkID: "c_c", Text: "noise"},                // 0 分（不入列）
	})
	ranked, _ := idx.bm25Channel("target", allVisible())
	if len(ranked) != 2 || ranked[0] != "c_b" || ranked[1] != "c_a" {
		t.Fatalf("应按分数降序：%v", ranked)
	}
}

// TestBM25IsolationPerChannel BM25 路必须过隔离谓词（跨项目不得穿透）。
func TestBM25IsolationPerChannel(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_mine", Project: "mine", Scope: "project:mine", Status: "active", Text: "secret token"},
		{ChunkID: "c_other", Project: "other", Scope: "project:other", Status: "active", Text: "secret token"},
	})
	vis := scopedVisible(func(scope, project string) bool { return project == "mine" })
	ranked, _ := idx.bm25Channel("secret token", vis)
	for _, cid := range ranked {
		if cid == "c_other" {
			t.Fatal("BM25 路泄漏了他项目文档（隔离失败）")
		}
	}
	if len(ranked) != 1 || ranked[0] != "c_mine" {
		t.Fatalf("应只返回可见文档：%v", ranked)
	}
}
