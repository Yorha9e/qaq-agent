package bench

import (
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TestRenderGovFuseReportBaselineLabeling 覆盖 §P0-2：
// baseline 必须明确标注「beta 准入门、无 Gov 资格门」，且**不得**被写成 legacy 归档 baseline。
func TestRenderGovFuseReportBaselineLabeling(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "x", ProjectDomain: []byte(`"github"`)}
	hits := []model.Hit{govScopeHit("github/a.md#s~0", 0.9, model.SourceFormal)}
	manifests := []gov.Manifest{governedManifest(t, "github/a.md", model.SourceFormal)}
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	report := RenderGovFuseReport(scan)
	for _, want := range []string{
		"beta 准入门", "无 Gov 资格门", "conflict_scope",
		"不是** legacy", // baseline ≠ legacy 归档 baseline 的显式声明
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("报告缺少 %q：\n%s", want, report)
		}
	}
	if strings.Contains(report, "baseline: 原 `0.6*norm_sim + 0.4*credit`（score_mode=`baseline_credit_fuse`）。") {
		t.Fatalf("baseline 旧文案（会被读成 legacy 归档 baseline）必须改掉：\n%s", report)
	}
}

// TestRenderGovFuseReportConflictScopeWording 覆盖 §P1-new：
// entry / doc 必须改称「**硬删对照**」，preserve 才是「目标生产语义（A3）」；
// 报告不得再把 entry 写成生产语义。
func TestRenderGovFuseReportConflictScopeWording(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "x", ProjectDomain: []byte(`"github"`)}
	hits := []model.Hit{govScopeHit("github/a.md#s~0", 0.9, model.SourceFormal)}
	manifests := []gov.Manifest{governedManifest(t, "github/a.md", model.SourceFormal)}

	preserve, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopePreserve})
	if err != nil {
		t.Fatal(err)
	}
	report := RenderGovFuseReport(preserve)
	if !strings.Contains(report, "目标生产语义（A3）") {
		t.Fatalf("preserve 必须标成「目标生产语义（A3）」：\n%s", report)
	}
	if strings.Contains(report, "= 生产语义") && !strings.Contains(report, "硬删对照") {
		t.Fatalf("报告不得把 entry/doc 写成生产语义：\n%s", report)
	}
	// 边界披露：冲突证据基 / anchor 零方差 / λ 结论口径。
	for _, want := range []string{"冲突证据基", "anchor 分量零方差", "无可测增量（≠无作用）"} {
		if !strings.Contains(report, want) {
			t.Fatalf("报告缺少边界披露 %q：\n%s", want, report)
		}
	}

	entry, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	entryReport := RenderGovFuseReport(entry)
	if !strings.Contains(entryReport, "条目级**硬删对照**") {
		t.Fatalf("entry 必须改称「条目级硬删对照」：\n%s", entryReport)
	}
	if strings.Contains(entryReport, "= 生产语义") {
		t.Fatalf("entry 不得再被写成生产语义：\n%s", entryReport)
	}
}

// TestRenderGovBenchReportZeroResultCoverageNote 覆盖 §P2：
// 没注入 -results 时，结果级覆盖度全是 0/0 → 报告必须写明「本轮未注入 -results」。
func TestRenderGovBenchReportZeroResultCoverageNote(t *testing.T) {
	m := GovBenchMetrics{
		SchemaVersion: gov.SchemaVersion, Scope: "store",
		Summary: gov.SummarizeManifests(nil, nil),
	}
	report := RenderGovBenchReport(m)
	if !strings.Contains(report, "本轮未注入 -results") {
		t.Fatalf("0/0 行必须注明「本轮未注入 -results」：\n%s", report)
	}
}

// TestRenderGovFuseReportBoundarySection 覆盖 §P0-3：
// 「效应集中度 / 未覆盖分支」小节必须存在，并把未检验的分支显式写出来。
func TestRenderGovFuseReportBoundarySection(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "x", ProjectDomain: []byte(`"github"`)}
	hits := []model.Hit{govScopeHit("github/a.md#s~0", 0.9, model.SourceFormal)}
	manifests := []gov.Manifest{governedManifest(t, "github/a.md", model.SourceFormal)}
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	report := RenderGovFuseReport(scan)
	for _, want := range []string{
		"效应集中度 / 未覆盖分支",
		"Freshness",   // Freshness 覆盖说明
		"未检验",         // 未覆盖分支
		"资格门 drop 审计", // drop 审计小节
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("报告缺少 %q：\n%s", want, report)
		}
	}
	// store 语料：Freshness 全 NOT_COVERED → 必须写「本轮不测 Freshness」。
	if !strings.Contains(report, "本轮不测 Freshness") {
		t.Fatalf("Freshness 未覆盖时必须显式说明不测：\n%s", report)
	}
	// 人工标签不适用提示（bench metrics 报告层）。
	m := GovBenchMetrics{
		SchemaVersion: gov.SchemaVersion, Scope: "store",
		Summary:  gov.SummarizeManifests(manifests, nil),
		FuseScan: &scan,
	}
	benchReport := RenderGovBenchReport(m)
	if !strings.Contains(benchReport, "不适用") {
		t.Fatalf("matched=0 时必须写「不适用（标签属 git 语料）」：\n%s", benchReport)
	}
	if !strings.Contains(benchReport, "真实 project_id") {
		t.Fatalf("必须说明 store manifest 用真实 project_id（beta namespace 闸不会直接启用）：\n%s", benchReport)
	}
}
