package bench

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestScanGovFuseLambdaMetricsAndDropReasons(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "current behavior", ProjectDomain: json.RawMessage(`"github"`), ExpectRefs: []string{"github/gt.md"}}
	hits := []model.Hit{
		govProbeHit("github/gt.md", 0.899, model.SourceChat),
		govProbeHit("github/a.md", 0.900, model.SourceFormal),
		govProbeHit("github/b.md", 0.898, model.SourceFormal),
		govProbeHit("github/c.md", 0.897, model.SourceFormal),
		govProbeHit("github/d.md", 0.896, model.SourceFormal),
		govProbeHit("github/e.md", 0.895, model.SourceFormal),
		govProbeHit("github/f.md", 0.894, model.SourceFormal),
		govProbeHit("github/noise.md", 0.800, model.SourceFormal),
		govProbeHit("github/conflict.md", 0.850, model.SourceFormal),
		govProbeHit("github/stale.md", 0.840, model.SourceFormal),
		govProbeHit("confluence/out.md", 0.930, model.SourceFormal),
	}
	hits[8].Meta.Conflict = true
	manifests := make([]gov.Manifest, 0, len(hits))
	for _, h := range hits {
		path := docPrefix(h.Meta.SourceRef)
		m := gov.NewManifest("project:beta-gov", "bench_corpus", "", path)
		m.Trust = gov.ComputeTrust(gov.TrustInput{SourceType: h.Meta.SourceType, EntryScope: "project:github", QueryProject: "github", AnchorState: model.AnchorResolved})
		if path == "github/stale.md" {
			m.Liveness = gov.Liveness{State: gov.StateStale, MachineState: gov.StateStale, Source: gov.SourceMachine, EvidenceRefs: []string{"test:stale"}}
		}
		if err := m.Normalize(); err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, m)
	}
	// drop_reason 覆盖断言需要「conflict 构成 drop reason」的臂 → 用 **entry 硬删对照臂**
	// （默认的 preserve 臂里 conflict 不是 drop reason，见 TestScanGovFusePreserveKeepsConflict）。
	scan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.1, 0.2, 0.4, 0.8}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	// λ=0 同族对照点 + 4 个 λ 点 = 5 个点；baseline 单独一行（不是 λ=0）。
	if len(scan.Points) != 5 || scan.Baseline.ScoreMode != ScoreModeBaseline {
		t.Fatalf("scan shape/score_mode wrong: %+v", scan)
	}
	if scan.Points[0].Lambda != 0 || scan.Points[0].ScoreMode != ScoreModeGov(0) {
		t.Fatalf("第一个点必须是 λ=0 同族对照点：%+v", scan.Points[0])
	}
	if scan.Baseline.GTInFinal6.Total != 1 || scan.Baseline.GTInFinal6.Rate == nil {
		t.Fatalf("scan rates wrong: %+v", scan)
	}
	if scan.Baseline.EvidenceOutDomainRate.Total != 6 || scan.Baseline.EvidenceOutDomainRate.N != 1 {
		t.Fatalf("out-of-domain denominator must be all selected evidence: %+v", scan.Baseline.EvidenceOutDomainRate)
	}
	if scan.Baseline.CandidateTotal != len(hits) {
		t.Fatalf("candidate coverage wrong: %+v", scan.Baseline)
	}
	for _, p := range scan.Points {
		if p.GTInFinal6.Rate == nil || p.CrosstalkQuestionRate.Rate == nil || p.LowRelNoiseEntryRate.Rate == nil {
			t.Fatalf("applicable metrics must carry n/N: %+v", p)
		}
		if p.EvidenceOutDomainRate.Total > 0 && p.EvidenceOutDomainRate.Rate == nil {
			t.Fatalf("applicable out-of-domain metric must carry n/N: %+v", p)
		}
		if p.DropReasons[gov.DropUnresolvedConflict] < 1 || p.DropReasons[gov.DropStaleCurrentIntent] < 1 {
			t.Fatalf("drop reasons missing: %+v", p.DropReasons)
		}
		if p.CoveredNotCovered.NotCoveredNonzeroPriorRate.N != 0 {
			t.Fatalf("NOT_COVERED must not get any non-zero trust prior: %+v", p.CoveredNotCovered)
		}
		if p.SelectedEvidenceTotal > 6 {
			t.Fatalf("final evidence budget exceeded: %+v", p)
		}
	}
	if _, err := ScanGovFuse(cfg, nil, nil, nil, ClaimsModeB, []float64{0.3}); err == nil {
		t.Fatal("unsupported lambda must fail")
	}
	if _, err := RetrieveGovProbePools(context.Background(), nil, nil, ClaimsModeB, 100, 4); err == nil {
		t.Fatal("concurrency >3 must fail")
	}
}

// TestScanGovFuseZeroLambdaControlIsSameFamily 验证 λ=0 对照点与 λ 点同族：
// 同一资格门（同样的 eligible 集合）、同样 drop_reason 分布，只是分数公式不同。
func TestScanGovFuseZeroLambdaControlIsSameFamily(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "current behavior", ProjectDomain: json.RawMessage(`"github"`), ExpectRefs: []string{"github/gt.md"}}
	hits := []model.Hit{
		govProbeHit("github/gt.md", 0.899, model.SourceChat),
		govProbeHit("github/stale.md", 0.840, model.SourceFormal),
		govProbeHit("github/conflict.md", 0.850, model.SourceFormal),
	}
	hits[2].Meta.Conflict = true
	manifests := make([]gov.Manifest, 0, len(hits))
	for _, h := range hits {
		path := docPrefix(h.Meta.SourceRef)
		m := gov.NewManifest("project:beta-gov", "bench_corpus", "", path)
		m.Trust = gov.ComputeTrust(gov.TrustInput{SourceType: h.Meta.SourceType, EntryScope: "project:github", QueryProject: "github", AnchorState: model.AnchorResolved})
		if path == "github/stale.md" {
			m.Liveness = gov.Liveness{State: gov.StateStale, MachineState: gov.StateStale, Source: gov.SourceMachine, EvidenceRefs: []string{"test:stale"}}
		}
		if err := m.Normalize(); err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, m)
	}
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Points) != 2 {
		t.Fatalf("应有 λ=0 对照点 + 1 个 λ 点：%+v", scan.Points)
	}
	zero, lambda := scan.Points[0], scan.Points[1]
	if zero.Lambda != 0 || lambda.Lambda != 0.4 {
		t.Fatalf("点顺序/λ 错：%+v", scan.Points)
	}
	if zero.GTInFinal6.N != lambda.GTInFinal6.N ||
		zero.CrosstalkQuestionRate.N != lambda.CrosstalkQuestionRate.N ||
		zero.EvidenceOutDomainRate.N != lambda.EvidenceOutDomainRate.N {
		t.Fatalf("λ=0 与 λ 点的资格门/结果不一致：%+v vs %+v", zero, lambda)
	}
	for reason, n := range lambda.DropReasons {
		if zero.DropReasons[reason] != n {
			t.Fatalf("λ=0 与 λ 点的 drop_reason 分布不一致：%s %d vs %d", reason, zero.DropReasons[reason], n)
		}
	}
}

// TestScanGovFuseGovernedPoolTrustPriorMoves 验证「已治理覆盖」文档才会吃到 Trust 先验：
// 同一批候选分别标 CURRENT（受治理）与 NOT_COVERED（未治理）。
// 未治理时 λ>0 与 λ=0 的排序**完全一致**（中性）；受治理时先验会改变排序。
func TestScanGovFuseGovernedPoolTrustPriorMoves(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "current behavior", ProjectDomain: json.RawMessage(`"github"`)}
	// norm_sim（A/B/C）= 1.00 / 0.95 / 0.00；A 是低 Trust（chat），B/C 是高 Trust（formal）。
	hits := []model.Hit{
		govProbeHit("github/lowtrust.md", 0.900, model.SourceChat),
		govProbeHit("github/hightrust.md", 0.895, model.SourceFormal),
		govProbeHit("github/other.md", 0.800, model.SourceFormal),
	}
	build := func(state string) []gov.Manifest {
		manifests := make([]gov.Manifest, 0, len(hits))
		for _, h := range hits {
			path := docPrefix(h.Meta.SourceRef)
			m := gov.NewManifest("project:beta-gov", "bench_corpus", "", path)
			m.Trust = gov.ComputeTrust(gov.TrustInput{SourceType: h.Meta.SourceType, EntryScope: "project:github", QueryProject: "github", AnchorState: model.AnchorResolved})
			if state != "" {
				m.Liveness = gov.Liveness{State: state, MachineState: state, Source: gov.SourceMachine, EvidenceRefs: []string{"test:" + state}}
			}
			if err := m.Normalize(); err != nil {
				t.Fatal(err)
			}
			manifests = append(manifests, m)
		}
		return manifests
	}
	// 未治理（NOT_COVERED）→ λ=0.4 与 λ=0 的排序差异数必须相同（先验无效）。
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, build(""), nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Points) != 2 {
		t.Fatalf("应有 λ=0 对照点 + 1 个 λ 点：%+v", scan.Points)
	}
	if scan.Points[0].RankingChangedQuestions != scan.Points[1].RankingChangedQuestions {
		t.Fatalf("未治理候选不应被 Trust 先验影响：%+v", scan.Points)
	}
	// 已治理覆盖（CURRENT）→ 先验生效，λ=0.4 与 λ=0 的排序差异数必须不同。
	scan, err = ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, build(gov.StateCurrent), nil, ClaimsModeB, []float64{0.4})
	if err != nil {
		t.Fatal(err)
	}
	if scan.Points[0].RankingChangedQuestions == scan.Points[1].RankingChangedQuestions {
		t.Fatalf("已治理候选应被 Trust 先验影响（排序变化）：%+v", scan.Points)
	}
}

func TestAttachGovExtensionDoesNotChangeOldFields(t *testing.T) {
	r := &Runner{}
	m := gov.NewManifest("project:beta-gov", "bench_corpus", "", "github/a.md")
	m.Trust = gov.ComputeTrust(gov.TrustInput{SourceType: model.SourceFormal, EntryScope: "project:github", QueryProject: "github", AnchorState: model.AnchorResolved})
	r.SetGovManifests([]gov.Manifest{m})
	result := Result{QID: "q", EvidenceRefs: []string{"github/a.md#x", "github/missing.md#y"}, Metrics: &MetricJudge{RefHit: true}}
	r.attachGov(&result)
	if result.Gov == nil || len(result.Gov.Evidence) != 2 || result.Gov.Evidence[1].Freshness.FreshnessCoverage != gov.CoverageNotCovered {
		t.Fatalf("gov extension missing explicit coverage: %+v", result.Gov)
	}
	if !result.Metrics.RefHit || result.QID != "q" || result.EvidenceRefs[0] != "github/a.md#x" {
		t.Fatalf("old fields changed: %+v", result)
	}
	if math.Abs(result.Gov.Evidence[0].Trust.TrustScore-m.Trust.TrustScore) > 1e-9 {
		t.Fatalf("trust join wrong: %+v", result.Gov.Evidence[0])
	}
}

func govProbeHit(ref string, sim float64, sourceType string) model.Hit {
	return model.Hit{
		Sim: sim,
		Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: sourceType, AnchorState: model.AnchorResolved,
			Scope: "project:github", ProjectID: "github", SourceRef: ref + "#sec~0",
			MatchedBy: []string{"dense"}, Qualified: true,
		},
	}
}
