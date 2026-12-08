package bench

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TestReplayPlanMatchesProductionRetrieval 覆盖 §R1：
// Mode B（含**单域**）必须按题面域过滤——生产单域 Mode B 走 pipeline 的 project filter，
// 用 global 计划会造成系统性假失配；无域 Mode B 依赖 LLM 路由 → 离线不可复现（跳过）。
func TestReplayPlanMatchesProductionRetrieval(t *testing.T) {
	single := Question{ID: "q1", Question: "x", ProjectDomain: json.RawMessage(`"github"`)}
	multi := Question{ID: "q2", Question: "x", ProjectDomain: json.RawMessage(`["github","jira"]`)}
	none := Question{ID: "q3", Question: "x", ProjectDomain: json.RawMessage(`null`)}

	plan, ok := replayPlan(single, ClaimsModeB)
	if !ok {
		t.Fatal("Mode B 单域题必须可重放")
	}
	if plan.global {
		t.Fatal("Mode B 单域题必须按域过滤，不能用 global 计划（§R1）")
	}
	if len(plan.projects) != 1 || plan.projects[0] != "github" {
		t.Fatalf("Mode B 单域过滤集错：%+v", plan.projects)
	}

	plan, ok = replayPlan(multi, ClaimsModeB)
	if !ok || plan.global || len(plan.projects) != 2 {
		t.Fatalf("Mode B 多域计划错：%+v ok=%v", plan, ok)
	}

	plan, ok = replayPlan(single, ClaimsModeA)
	if !ok || !plan.global {
		t.Fatalf("Mode A 必须是全域计划：%+v ok=%v", plan, ok)
	}

	if _, ok := replayPlan(none, ClaimsModeB); ok {
		t.Fatal("无域 Mode B 题依赖 LLM 路由 → 必须跳过（离线不可复现）")
	}
}

// TestScanGovFuseQualificationModeSource 覆盖 §R5：
// 探针的资格门口径**只**来自 [bench].gov_probe_qualification_mode；
// 未配置 → 探针默认 beta；bench runner 的键不得影响探针。
func TestScanGovFuseQualificationModeSource(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "current behavior", ProjectDomain: json.RawMessage(`"github"`)}
	hits := []model.Hit{govProbeHit("github/a.md", 0.9, model.SourceFormal)}
	manifests := []gov.Manifest{govProbeManifest(t, "github/a.md")}

	// 未配置 → 探针默认 beta。
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if scan.QualificationMode != "beta" {
		t.Fatalf("未配置时探针默认必须是 beta：%q", scan.QualificationMode)
	}
	if scan.Scope != "bench_corpus" {
		t.Fatalf("扫描 scope 应从 manifest 推断，不得硬编码 local_git：%q", scan.Scope)
	}

	// runner 的键（legacy）不得影响探针。
	cfg.Bench.QualificationMode = "legacy"
	scan, err = ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if scan.QualificationMode != "beta" {
		t.Fatalf("bench runner 的键不得影响探针：%q", scan.QualificationMode)
	}

	// 显式配置 → 探针遵循配置。
	cfg.Bench.GovProbeQualificationMode = "legacy"
	scan, err = ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if scan.QualificationMode != "legacy" {
		t.Fatalf("探针必须遵循显式配置：%q", scan.QualificationMode)
	}
}

// TestScanGovFuseDropDenominatorsAndGatedControl 覆盖 §R3/§R9：
//   - 预筛 drop 与 Fuse 门 drop 分开统计，分母各自明确（池总量 vs 进入评分的候选）；
//   - 有 `credit_fuse_gated` 对照点（隔离资格门影响与公式影响）。
func TestScanGovFuseDropDenominatorsAndGatedControl(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "current behavior", ProjectDomain: json.RawMessage(`"github"`)}
	hits := []model.Hit{
		govProbeHit("github/a.md", 0.900, model.SourceFormal),
		govProbeHit("github/b.md", 0.895, model.SourceFormal),
		// 服务端判合格但 raw sim < min_sim → 只在 beta 门下进入候选池（legacy 门会挡掉）。
		govProbeHit("github/lowsim.md", 0.300, model.SourceFormal),
		// 服务端判不合格 → beta 门也挡掉（计入预筛剔除 not_qualified）。
		govProbeHit("github/rejected.md", 0.880, model.SourceFormal),
	}
	hits[2].Meta.MatchedBy = []string{"bm25"}
	hits[2].Meta.Qualified = true
	hits[3].Meta.MatchedBy = []string{"bm25"}
	hits[3].Meta.Qualified = false
	manifests := make([]gov.Manifest, 0, len(hits))
	for _, h := range hits {
		manifests = append(manifests, govProbeManifest(t, docPrefix(h.Meta.SourceRef)))
	}
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if scan.PoolTotal != scan.PrefilterDroppedTotal+scan.AdmittedTotal {
		t.Fatalf("池总量必须 = 预筛剔除 + 进入评分的候选：%d != %d+%d",
			scan.PoolTotal, scan.PrefilterDroppedTotal, scan.AdmittedTotal)
	}
	if scan.PrefilterDrops[gov.DropNotQualified] != 1 {
		t.Fatalf("预筛剔除计数错：%+v", scan.PrefilterDrops)
	}
	// 预筛 drop 不得混进 per-point 的 drop_reason（分母不同）。
	for _, p := range scan.Points {
		if p.DropReasons[gov.DropNotQualified] != 0 {
			t.Fatalf("预筛 drop 不得计入 per-point drop_reason（分母不同）：%+v", p.DropReasons)
		}
	}
	// 对照点存在且层次可分。
	if scan.GatedBaseline.ScoreMode != ScoreModeCreditFuseGated {
		t.Fatalf("缺少 credit_fuse+新资格门 对照点：%q", scan.GatedBaseline.ScoreMode)
	}
	if len(scan.Points) != 2 || scan.Points[0].Lambda != 0 {
		t.Fatalf("点集合错：%+v", scan.Points)
	}
	// 渲染出来的报告必须写清两个分母。
	report := RenderGovFuseReport(scan)
	for _, want := range []string{"预筛剔除", "Fuse 资格门", "检索池总量", "进入评分的候选", ScoreModeCreditFuseGated} {
		if !strings.Contains(report, want) {
			t.Fatalf("报告缺少 %q：\n%s", want, report)
		}
	}
}

func govProbeManifest(t *testing.T, path string) gov.Manifest {
	t.Helper()
	m := gov.NewManifest("project:beta-gov", "bench_corpus", "", path)
	m.Trust = gov.ComputeTrust(gov.TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:github", QueryProject: "github",
		AnchorState: model.AnchorResolved,
	})
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestRunAssembledRejectsGovFuse 覆盖 §P2-1：
// bench runner/assembled 路径固定 credit fuse，不支持 gov fuse —— 显式报错，
// 不能让 Mode A/多域（credit fuse）与 Mode B 单域（gov fuse）混成混合口径。
func TestRunAssembledRejectsGovFuse(t *testing.T) {
	r := &Runner{cfg: &config.Config{}, govFuseEnabled: true}
	_, err := r.runAssembled(context.Background(), Question{ID: "q1", Question: "x"}, planGlobal, &benchTrace{})
	if err == nil {
		t.Fatal("runner 路径必须显式拒绝 gov fuse")
	}
	if !errors.Is(err, GovFuseUnsupportedErr) {
		t.Fatalf("错误必须是 GovFuseUnsupportedErr：%v", err)
	}
	if !strings.Contains(err.Error(), "gov-metrics") {
		t.Fatalf("错误信息必须指向离线扫描入口：%v", err)
	}
}

// TestScanGovFuseGatedBaselineHasCoverageAudit 覆盖 §P2-3：
// credit_fuse_gated 对照点必须与 λ 点一样带 observations —— covered_not_covered
// 块不能是空的（否则对照点无法审计中性）。
func TestScanGovFuseGatedBaselineHasCoverageAudit(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "current behavior", ProjectDomain: json.RawMessage(`"github"`)}
	hits := []model.Hit{
		govProbeHit("github/a.md", 0.900, model.SourceFormal),
		govProbeHit("github/b.md", 0.895, model.SourceFormal),
	}
	manifests := []gov.Manifest{govProbeManifest(t, "github/a.md"), govProbeManifest(t, "github/b.md")}
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	gated := scan.GatedBaseline.CoveredNotCovered
	if gated.NotCoveredNonzeroPriorRate.Total == 0 {
		t.Fatalf("对照点的 covered_not_covered 块不能是空的：%+v", gated)
	}
	if gated.NotCoveredMeanScore == nil {
		t.Fatalf("对照点应有 not_covered 均分：%+v", gated)
	}
	// 与 λ=0 点对称（同一道门、同一候选集）。
	zero := scan.Points[0].CoveredNotCovered
	if zero.NotCoveredNonzeroPriorRate.N != gated.NotCoveredNonzeroPriorRate.N ||
		zero.NotCoveredNonzeroPriorRate.Total != gated.NotCoveredNonzeroPriorRate.Total {
		t.Fatalf("对照点与 λ=0 点的中性审计不对称：%+v vs %+v", gated, zero)
	}
	if zero.NotCoveredMeanScore == nil || gated.NotCoveredMeanScore == nil ||
		*zero.NotCoveredMeanScore != *gated.NotCoveredMeanScore {
		t.Fatalf("对照点与 λ=0 点的 not_covered 均分应一致：%+v vs %+v", gated, zero)
	}
}
