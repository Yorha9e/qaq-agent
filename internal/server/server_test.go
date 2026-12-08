package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/embed"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// stubEmbedder 关键词→维度的确定性桩，令相似文本有高余弦，免打真实端点。
type stubEmbedder struct {
	dim int
	kw  map[string]int
}

func (s *stubEmbedder) vec(text string) []float32 {
	v := make([]float32, s.dim)
	for kw, d := range s.kw {
		if strings.Contains(text, kw) {
			v[d] += 1.0
		}
	}
	// 归一点噪声，避免零向量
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

func (s *stubEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	return s.vec(text), nil
}
func (s *stubEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = s.vec(t)
	}
	return out, nil
}

var _ embed.Embedder = (*stubEmbedder)(nil)

func newTestService(t *testing.T) *Service {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/srv.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{}
	cfg.Retrieval.TopK = 20
	cfg.Credit.ContextBudget = 6
	cfg.Embedding.Dimension = 16
	stub := &stubEmbedder{dim: 16, kw: map[string]int{
		"构建": 0, "超时": 1, "评审": 2, "日志": 3, "发布": 4, "灾备": 5,
	}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(st, stub, vector.New(), cfg, log)
}

// testClaims 造一个可写指定项目的 claims（演示期读写同门槛）。
func testClaims(identity string, projects ...string) Claims {
	return Claims{Identity: identity, Projects: projects, Global: true}
}

func TestIngestRetrieveIsolation(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	_, _ = svc.Ingest(ctx, testClaims("t", "proj-alpha", "proj-beta"), model.IngestRequest{
		Path: "alpha.md", Format: "structured", Content: "规则: 构建命令 make build\n规则: 评审两人",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_, _ = svc.Ingest(ctx, testClaims("t", "proj-alpha", "proj-beta"), model.IngestRequest{
		Path: "beta.md", Format: "structured", Content: "规则: 构建命令 gradle\n规则: 灾备 RTO 4h",
		Scope: "project:proj-beta", ProjectID: "proj-beta", SourceType: "formal",
	})
	_ = svc.LoadIndex()

	alpha := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	beta := Claims{Identity: "b", Projects: []string{"proj-beta"}}

	// alpha 检索构建 → 只见 alpha 的 make build
	res, err := svc.Retrieve(ctx, alpha, model.RetrieveRequest{Query: "构建命令", Filter: model.BuildFilter("proj-alpha", ""), K: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 {
		t.Fatal("应有命中")
	}
	for _, h := range res.Hits {
		if h.Meta.ProjectID == "proj-beta" {
			t.Fatal("alpha 不应见 proj-beta（隔离失败）")
		}
	}
	found := false
	for _, h := range res.Hits {
		if strings.Contains(h.Text, "make build") {
			found = true
		}
	}
	if !found {
		t.Fatal("应命中 alpha 的 make build")
	}

	// beta token 请求 proj-alpha 域 → 不得见任何 proj-alpha 内容
	res2, _ := svc.Retrieve(ctx, beta, model.RetrieveRequest{Query: "构建 评审", Filter: model.BuildFilter("proj-alpha", ""), K: 5})
	for _, h := range res2.Hits {
		if h.Meta.ProjectID == "proj-alpha" {
			t.Fatal("beta 越权见了 proj-alpha（隔离失败）")
		}
	}
}

func TestRetrieveUnsupportedFilter(t *testing.T) {
	svc := newTestService(t)
	cl := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	_, err := svc.Retrieve(context.Background(), cl, model.RetrieveRequest{
		Query: "x", Filter: []byte(`{"owner":"evil"}`), K: 3,
	})
	if !errors.Is(err, vector.ErrUnsupported) {
		t.Fatalf("期望 ErrUnsupported，得 %v", err)
	}
}

func TestIngestSupersede(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	cl := testClaims("t", "proj-alpha")
	// 第一版
	_, err := svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 60 秒\n规则: 连接池 = 200",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 同内容再 ingest → 幂等
	r2, _ := svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 60 秒\n规则: 连接池 = 200",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	if !r2.Idempotent {
		t.Fatal("同内容应幂等")
	}
	// 改一行再 ingest → 旧版 supersede，未变行保留
	r3, _ := svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 30 秒\n规则: 连接池 = 200",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	if len(r3.Superseded) != 1 {
		t.Fatalf("应 supersede 1 条旧的超时规则，得 %v", r3.Superseded)
	}
	_ = svc.LoadIndex()
	// 连接池（未变）仍生效
	rows, _ := svc.store.ActiveEntriesByPath("r.md")
	var pool, timeout int
	for _, e := range rows {
		if strings.Contains(e.Text, "连接池") {
			pool++
		}
		if strings.Contains(e.Text, "超时 = 30") {
			timeout++
		}
		if strings.Contains(e.Text, "超时 = 60") && e.Status == model.StatusActive {
			t.Fatal("旧版 60 秒不应仍生效")
		}
	}
	if pool != 1 || timeout != 1 {
		t.Fatalf("连接池应保留生效、新超时30应生效：pool=%d timeout=%d", pool, timeout)
	}
	// 新版不应被误判为旧版(历史结论)的 alias——supersede 与 alias 是两种关系
	var newID string
	for _, e := range rows {
		if strings.Contains(e.Text, "超时 = 30") {
			newID = e.ID
		}
	}
	if canon, _, _ := svc.store.CanonicalOf(newID); canon != "" {
		t.Fatalf("新版不应 alias 到旧版，得 canonical=%s", canon)
	}
	// 检索应能召回新版（而非只返回被抹向量的旧版）
	viewer := Claims{Identity: "a", Projects: []string{"proj-alpha"}}
	res, _ := svc.Retrieve(ctx, viewer, model.RetrieveRequest{Query: "超时", Filter: model.BuildFilter("proj-alpha", ""), K: 5})
	sawNew := false
	for _, h := range res.Hits {
		if strings.Contains(h.Text, "超时 = 30") {
			sawNew = true
		}
	}
	if !sawNew {
		t.Fatal("检索应召回新版（30 秒）")
	}
}

func TestResolve(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	cl := testClaims("t", "proj-alpha")
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 60 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	res, err := svc.Resolve(ctx, cl, model.ResolveRequest{SourceRef: "r.md#~0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != model.AnchorResolved {
		t.Fatalf("应 resolved，得 %s (entry=%+v)", res.State, res.Entry)
	}
	// 不存在路径 → unresolved
	res2, _ := svc.Resolve(ctx, cl, model.ResolveRequest{SourceRef: "nope.md#~0"})
	if res2.State != model.AnchorUnresolved {
		t.Fatalf("应 unresolved，得 %s", res2.State)
	}
}

// TestResolveClaimsGate 越权解析他项目条目 → 403（不泄露正文）。
func TestResolveClaimsGate(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	owner := testClaims("a", "proj-alpha")
	_, _ = svc.Ingest(ctx, owner, model.IngestRequest{
		Path: "alpha.md", Format: "structured", Content: "规则: 构建命令 make build",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	// beta 身份解析 alpha 条目 → 403
	beta := Claims{Identity: "b", Projects: []string{"proj-beta"}}
	_, err := svc.Resolve(ctx, beta, model.ResolveRequest{SourceRef: "alpha.md#~0"})
	if err == nil {
		t.Fatal("越权 resolve 应报错")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.code != "forbidden" {
		t.Fatalf("应 forbidden(403)，得 %v", err)
	}
	// 路径不存在 → unresolved（不误报 403）
	res, err := svc.Resolve(ctx, beta, model.ResolveRequest{SourceRef: "nope.md#~0"})
	if err != nil {
		t.Fatalf("不存在路径不应 403: %v", err)
	}
	if res.State != model.AnchorUnresolved {
		t.Fatalf("应 unresolved，得 %s", res.State)
	}
}

// TestIngestClaimsGate 越权写入他项目 → 403。
func TestIngestClaimsGate(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	beta := Claims{Identity: "b", Projects: []string{"proj-beta"}}
	_, err := svc.Ingest(ctx, beta, model.IngestRequest{
		Path: "alpha.md", Format: "structured", Content: "规则: 越权注入",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	if err == nil {
		t.Fatal("beta 向 proj-alpha 注入应被拒")
	}
	var ae *apiError
	if !errors.As(err, &ae) || ae.code != "forbidden" {
		t.Fatalf("应 forbidden(403)，得 %v", err)
	}
	// global 层需显式授权
	_, err = svc.Ingest(ctx, beta, model.IngestRequest{
		Path: "g.md", Format: "structured", Content: "规则: 全局注入",
		Scope: "global", SourceType: "formal",
	})
	if err == nil {
		t.Fatal("beta 写 global 应被拒（需显式授权）")
	}
	// 显式授权后可写
	ok := Claims{Identity: "g", Global: true}
	if _, err := svc.Ingest(ctx, ok, model.IngestRequest{
		Path: "g.md", Format: "structured", Content: "规则: 全局注入",
		Scope: "global", SourceType: "formal",
	}); err != nil {
		t.Fatalf("显式授权后应可写 global: %v", err)
	}
}

// TestResolveVersionDisambiguation supersede 后同 ref 新旧并存：
// 无摘录→优先当前生效版；旧版摘录→drifted。
func TestResolveVersionDisambiguation(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	cl := testClaims("t", "proj-alpha")
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 60 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 30 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	// 无摘录：应命中当前生效版（30 秒）
	res, err := svc.Resolve(ctx, cl, model.ResolveRequest{SourceRef: "r.md#~0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != model.AnchorResolved {
		t.Fatalf("应 resolved，得 %s", res.State)
	}
	if res.Entry == nil || !strings.Contains(res.Entry.Text, "30 秒") {
		t.Fatalf("应命中当前生效版(30 秒)，得 %+v", res.Entry)
	}
	// 旧版摘录 → drifted（引用指向已被 supersede 的旧结论）
	res2, err := svc.Resolve(ctx, cl, model.ResolveRequest{SourceRef: "r.md#~0", Quote: "规则: 超时 = 60 秒"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.State != model.AnchorDrifted {
		t.Fatalf("旧版摘录应 drifted，得 %s (entry=%+v)", res2.State, res2.Entry)
	}
	// 新版摘录 → resolved
	res3, err := svc.Resolve(ctx, cl, model.ResolveRequest{SourceRef: "r.md#~0", Quote: "规则: 超时 = 30 秒"})
	if err != nil {
		t.Fatal(err)
	}
	if res3.State != model.AnchorResolved {
		t.Fatalf("新版摘录应 resolved，得 %s", res3.State)
	}
}

// TestRetrieveAnchorState 锚点状态不再恒为 resolved：历史版→drifted。
func TestRetrieveAnchorState(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	cl := testClaims("t", "proj-alpha")
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 60 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_, _ = svc.Ingest(ctx, cl, model.IngestRequest{
		Path: "r.md", Format: "structured", Content: "规则: 超时 = 30 秒",
		Scope: "project:proj-alpha", ProjectID: "proj-alpha", SourceType: "formal",
	})
	_ = svc.LoadIndex()
	res, err := svc.Retrieve(ctx, Claims{Identity: "a", Projects: []string{"proj-alpha"}},
		model.RetrieveRequest{Query: "超时", Filter: model.BuildFilter("proj-alpha", ""), K: 10})
	if err != nil {
		t.Fatal(err)
	}
	sawActive, sawHistorical := false, false
	for _, h := range res.Hits {
		switch h.Meta.Status {
		case model.StatusActive:
			sawActive = true
			if h.Meta.AnchorState != model.AnchorResolved {
				t.Fatalf("生效版锚点应 resolved，得 %s", h.Meta.AnchorState)
			}
		case model.StatusHistorical:
			sawHistorical = true
			if h.Meta.AnchorState != model.AnchorDrifted {
				t.Fatalf("历史版锚点应 drifted，得 %s", h.Meta.AnchorState)
			}
		}
	}
	if !sawActive || !sawHistorical {
		t.Fatalf("应同时召回生效版与历史版：active=%v historical=%v", sawActive, sawHistorical)
	}
}

func TestClaimsCanSee(t *testing.T) {
	c := Claims{Identity: "x", Projects: []string{"proj-alpha"}, Orgs: []string{"org-platform"}}
	if !c.CanSee("global", "") {
		t.Error("global 应可见")
	}
	if !c.CanSee("project:proj-alpha", "proj-alpha") {
		t.Error("本项目应可见")
	}
	if c.CanSee("project:proj-beta", "proj-beta") {
		t.Error("他项目不应可见")
	}
	if !c.CanSee("org:org-platform", "") {
		t.Error("本 org 应可见")
	}
	if c.CanSee("org:other", "") {
		t.Error("他 org 不应可见")
	}
}
