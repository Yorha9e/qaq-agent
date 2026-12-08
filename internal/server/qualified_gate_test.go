package server

import (
	"context"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// gateEmbedder 确定性桩：把「查询侧」与「文档侧」映到互不重叠的维度 → sim≈0，
// 用于构造「只有词法路命中、向量路无关」的候选（否则会被 sim≥min_sim 直接判合格）。
type gateEmbedder struct{ dim int }

func (e *gateEmbedder) vec(text string) []float32 {
	v := make([]float32, e.dim)
	switch {
	case strings.Contains(text, "?"): // 查询侧标记
		v[0] = 1
	case strings.Contains(text, "zebra"): // 文档侧标记
		v[1] = 1
	default:
		v[2] = 1
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		v[0] = 0.001
		norm = 1e-6
	}
	norm = math.Sqrt(norm)
	for i := range v {
		v[i] = float32(float64(v[i]) / norm)
	}
	return v
}

func (e *gateEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	return e.vec(text), nil
}

func (e *gateEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = e.vec(t)
	}
	return out, nil
}

// gateService 建一个「向量与查询正交」的服务（bm25_theta 可配）。
func gateService(t *testing.T, theta float64) *Service {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/gate.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	cfg.Embedding.Dimension = 8
	cfg.Recall.Bm25Theta = theta
	cfg.Recall.Bm25QualifiedRank = 5
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(st, &gateEmbedder{dim: 8}, vector.New(), cfg, log)
}

// TestQualifiedBM25GateExclusive 契约 §4/§6：BM25 合格门槛**二选一**——
// theta>0 只用分数门槛（排名达标但分数不达线 → 不合格）；theta≤0 只用排名门槛。
func TestQualifiedBM25GateExclusive(t *testing.T) {
	base := func(theta float64) fusedPool {
		return fusedPool{
			bm25:      map[string]float64{"c1": 1.5},
			bm25Rank:  map[string]int{"c1": 1},
			bm25Theta: theta,
			bm25QRank: 5,
			matchedBy: map[string][]string{"c1": {"bm25"}},
			timeQual:  map[string]bool{},
		}
	}
	// theta>0：排名 ≤ bm25_qualified_rank 但分数不达线 → 必须不合格（排名门槛不得并行生效）。
	fp := base(5.0)
	if fp.qualified(0.1, 0.55, "c1") {
		t.Fatal("theta>0 时排名门槛不得生效：分数不达线应不合格")
	}
	// theta>0：分数达线 → 合格。
	fp.bm25["c1"] = 6.0
	if !fp.qualified(0.1, 0.55, "c1") {
		t.Fatal("theta>0 时分数达线应合格")
	}
	// theta=0：排名门槛照常生效（现有行为不回退）。
	fp0 := base(0)
	if !fp0.qualified(0.1, 0.55, "c1") {
		t.Fatal("theta=0 时排名门槛应生效（rank=1 ≤ 5）")
	}
	// theta=0 且排名超限 → 不合格。
	fp0.bm25Rank["c1"] = 6
	if fp0.qualified(0.1, 0.55, "c1") {
		t.Fatal("theta=0 时排名超限应不合格")
	}
	// theta<0（非法值按「无分数门槛」处理）→ 走排名门槛。
	fpNeg := base(-1)
	if !fpNeg.qualified(0.1, 0.55, "c1") {
		t.Fatal("theta<0 应回落到排名门槛")
	}
}

// TestRetrieveBM25ThetaGate 端到端：BM25 排名 1 但分数低于 theta 的候选，
// theta>0 → 不合格；theta=0 → 合格（排名门槛）。
func TestRetrieveBM25ThetaGate(t *testing.T) {
	run := func(theta float64) model.Hit {
		t.Helper()
		svc := gateService(t, theta)
		cl := testClaims("t", "proj-alpha")
		if _, err := svc.Ingest(context.Background(), cl, model.IngestRequest{
			Path: "doc.md", Format: "structured", Content: "规则: zebra",
			Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
		}); err != nil {
			t.Fatal(err)
		}
		if err := svc.LoadIndex(); err != nil {
			t.Fatal(err)
		}
		viewer := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
		res, err := svc.Retrieve(context.Background(), viewer, model.RetrieveRequest{
			Query: "zebra ?", Filter: model.BuildFilter("proj-alpha", ""), K: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range res.Hits {
			if strings.Contains(h.Text, "zebra") {
				if h.Sim >= 0.55 {
					t.Fatalf("前提失效：sim=%.4f 应 < min_sim", h.Sim)
				}
				return h
			}
		}
		t.Fatalf("目标文档不在命中集：hits=%d", len(res.Hits))
		return model.Hit{}
	}
	// theta>0：分数门槛生效 → BM25 排名 1 也不合格。
	h := run(1000)
	if h.Meta.Qualified {
		t.Fatalf("theta>0 时分数不达线应不合格（bm25=%.4f rank 达标但门槛不适用）", h.Meta.Bm25)
	}
	// theta=0：排名门槛生效 → 合格。
	h0 := run(0)
	if !h0.Meta.Qualified {
		t.Fatalf("theta=0 时排名门槛应判合格（bm25=%.4f）", h0.Meta.Bm25)
	}
}

// TestRetrieveTimeKeywordNoQualify 契约 §2.3/§4：时间关键词（最新）只做**召回**，
// 不授予「合格证据」资格——否则全部 active 的无关文档都会被洗成合格证据、零合格→A4 失效。
func TestRetrieveTimeKeywordNoQualify(t *testing.T) {
	svc := gateService(t, 0)
	cl := testClaims("t", "proj-alpha")
	for i, content := range []string{"规则: 灾备 RTO 4h", "规则: 灾备 切换演练", "规则: 灾备 联系人"} {
		if _, err := svc.Ingest(context.Background(), cl, model.IngestRequest{
			Path: "doc" + string(rune('a'+i)) + ".md", Format: "structured", Content: content,
			Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.LoadIndex(); err != nil {
		t.Fatal(err)
	}
	viewer := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	// query 带时间关键词、无日期/版本线索 → 时间路只走 tier3（关键词+active）。
	res, err := svc.Retrieve(context.Background(), viewer, model.RetrieveRequest{
		Query: "最新 ?", Filter: model.BuildFilter("proj-alpha", ""), K: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 {
		t.Fatal("候选池不应为空（召回价值保留）")
	}
	sawTimeHit := false
	for _, h := range res.Hits {
		if h.Meta.Qualified {
			t.Fatalf("时间关键词档不得授予资格：%+v", h.Meta)
		}
		for _, ch := range h.Meta.MatchedBy {
			if ch == "time" {
				sawTimeHit = true
			}
		}
	}
	if !sawTimeHit {
		t.Fatalf("候选池应保留 time 路命中（召回价值）：%+v", res.Hits[0].Meta)
	}
}
