package server

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// recallService 建一个带显式 [recall] 逐路开关的测试服务（复用 stubEmbedder）。
func recallService(t *testing.T, dense, bm25, entity, title, time bool) (*Service, context.Context) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/recall.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Credit.ContextBudget = 6
	cfg.Embedding.Dimension = 16
	ptr := func(b bool) *bool { return &b }
	cfg.Recall.Dense, cfg.Recall.Bm25 = ptr(dense), ptr(bm25)
	cfg.Recall.Entity, cfg.Recall.Title, cfg.Recall.Time = ptr(entity), ptr(title), ptr(time)
	stub := &stubEmbedder{dim: 16, kw: map[string]int{
		"构建": 0, "超时": 1, "评审": 2, "日志": 3, "发布": 4, "灾备": 5,
	}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(st, stub, vector.New(), cfg, log), context.Background()
}

// TestMultiRecallIsolation 多路下 claims/filter 对每一路分别生效：跨项目同名实体 token 不得穿透。
func TestMultiRecallIsolation(t *testing.T) {
	svc, ctx := recallService(t, true, true, true, true, true)
	cl := testClaims("t", "proj-alpha", "proj-beta")
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "alpha.md", Format: "structured", Content: "规则: rate-limit 配置",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "beta.md", Format: "structured", Content: "规则: rate-limit 限制",
		Scope: "project:proj-beta", ProjectID: "proj-beta", SourceType: "formal",
	})
	_ = svc.LoadIndex()

	alpha := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	res, err := svc.Retrieve(ctx, alpha, model.RetrieveRequest{Query: "rate-limit", Filter: model.BuildFilter("proj-alpha", ""), K: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 {
		t.Fatal("应有命中（实体/BM25 命中 alpha）")
	}
	sawMatchedBy := false
	for _, h := range res.Hits {
		if h.Meta.ProjectID == "proj-beta" {
			t.Fatal("多路召回泄漏了 proj-beta（隔离失败）")
		}
		if len(h.Meta.MatchedBy) > 0 {
			sawMatchedBy = true
		}
	}
	if !sawMatchedBy {
		t.Fatal("多路召回应挂 matched_by")
	}
}

// TestDenseOnlyEquivalence 仅开 dense 时：命中全部 matched_by=[dense]，且按 sim 降序（改造前语义）。
func TestDenseOnlyEquivalence(t *testing.T) {
	svc, ctx := recallService(t, true, false, false, false, false)
	cl := testClaims("t", "proj-alpha")
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "a.md", Format: "structured", Content: "规则: 构建 超时 评审\n规则: 灾备 发布 日志",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_ = svc.LoadIndex()
	viewer := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	res, err := svc.Retrieve(ctx, viewer, model.RetrieveRequest{Query: "构建 超时", Filter: model.BuildFilter("proj-alpha", ""), K: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 {
		t.Fatal("dense-only 应有命中")
	}
	for i, h := range res.Hits {
		if len(h.Meta.MatchedBy) != 1 || h.Meta.MatchedBy[0] != "dense" {
			t.Fatalf("dense-only matched_by 应仅 [dense]，得 %v", h.Meta.MatchedBy)
		}
		if i > 0 && res.Hits[i-1].Sim < h.Sim {
			t.Fatalf("dense-only 应按 sim 降序（改造前语义）：%v", res.Hits)
		}
	}
}

// TestRecallReopenPersistence 重启（新 Service + LoadIndex 从 store 重建）后 recall 索引可用、
// 多路元数据仍在（supersede 语义不变：旧版仍可检索）。
func TestRecallReopenPersistence(t *testing.T) {
	dbPath := t.TempDir() + "/reopen.db"
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Embedding.Dimension = 16
	stub := &stubEmbedder{dim: 16, kw: map[string]int{"构建": 0, "超时": 1}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 进程 1：ingest 两个版本（supersede）。
	svc1 := New(st, stub, vector.New(), cfg, log)
	cl := testClaims("t", "proj-alpha")
	_, _ = svc1.Ingest(context.Background(), cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 60 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_, _ = svc1.Ingest(context.Background(), cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 30 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_ = st.Close()

	// 进程 2：重开，仅 LoadIndex（不重新 ingest）→ recall 从 store 重建。
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	svc2 := New(st2, stub, vector.New(), cfg, log)
	if err := svc2.LoadIndex(); err != nil {
		t.Fatal(err)
	}
	if svc2.recall.Len() == 0 {
		t.Fatal("重启后 recall 索引应为空重建失败")
	}
	viewer := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	res, err := svc2.Retrieve(context.Background(), viewer, model.RetrieveRequest{Query: "超时", Filter: model.BuildFilter("proj-alpha", ""), K: 10})
	if err != nil {
		t.Fatal(err)
	}
	sawMatchedBy := false
	for _, h := range res.Hits {
		if len(h.Meta.MatchedBy) > 0 {
			sawMatchedBy = true
		}
	}
	if !sawMatchedBy {
		t.Fatal("重启重建后多路元数据应仍在")
	}
}
