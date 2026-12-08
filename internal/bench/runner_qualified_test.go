package bench

import (
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// lexHit 造一条「词法路命中但 raw sim 低于门槛」的证据：
// 服务端判它合格（matched_by + qualified），但 sim < min_sim。
//
// 这正是 §8 统一资格门会改变旧 benchmark 证据集的那一类命中：
// legacy 口径（raw sim>=min_sim）把它挡掉，beta 口径（服务端逐路资格）放它进来。
func lexHit(ref string, sim float64) model.Hit {
	return model.Hit{Sim: sim, Meta: model.HitMeta{
		Status: model.StatusActive, SourceType: model.SourceProjectDoc,
		AnchorState: model.AnchorResolved, Scope: "project:p", SourceRef: ref,
		MatchedBy: []string{"bm25"}, Qualified: true,
	}}
}

func TestAssessHitsLegacyModeReproducesFrozenBenchmark(t *testing.T) {
	r := &Runner{cfg: &config.Config{}}
	r.cfg.Retrieval.MinSim = 0.55
	r.cfg.Bench.QualificationMode = "legacy"
	r.calc = credit.NewCalculator(r.cfg)

	hits := []model.Hit{lexHit("p/a.md#x", 0.40), lexHit("p/b.md#y", 0.90)}
	got := r.assessHits(hits, false, len(hits), []string{"p"})
	if got.n != 1 || got.droppedMinSim != 1 {
		t.Fatalf("legacy 口径必须只保留 raw sim>=min_sim 的证据：%+v", got)
	}
	if len(got.scored) != 1 || got.scored[0].hit.Meta.SourceRef != "p/b.md#y" {
		t.Fatalf("legacy 证据集不对：%+v", got.scored)
	}
}

func TestAssessHitsBetaModeUsesServerQualification(t *testing.T) {
	r := &Runner{cfg: &config.Config{}}
	r.cfg.Retrieval.MinSim = 0.55
	r.cfg.Bench.QualificationMode = "beta"
	r.calc = credit.NewCalculator(r.cfg)

	hits := []model.Hit{lexHit("p/a.md#x", 0.40), lexHit("p/b.md#y", 0.90)}
	got := r.assessHits(hits, false, len(hits), []string{"p"})
	if got.n != 2 || got.droppedMinSim != 0 {
		t.Fatalf("beta 口径必须认服务端逐路资格：%+v", got)
	}
}

// TestAssessHitsGateModesProduceDifferentEvidenceSets 是真正的「新旧门候选池对照」：
// 同一批命中，两种口径给出**不同**的证据集——证明 §8 统一会改变旧 benchmark 的
// evidence/answer_credit/citations 输入（因此必须默认 legacy 冻结归档）。
func TestAssessHitsGateModesProduceDifferentEvidenceSets(t *testing.T) {
	hits := []model.Hit{lexHit("p/a.md#x", 0.40), lexHit("p/b.md#y", 0.90)}

	legacy := &Runner{cfg: &config.Config{}}
	legacy.cfg.Retrieval.MinSim = 0.55
	legacy.cfg.Bench.QualificationMode = "legacy"
	legacy.calc = credit.NewCalculator(legacy.cfg)
	lg := legacy.assessHits(hits, false, len(hits), []string{"p"})

	beta := &Runner{cfg: &config.Config{}}
	beta.cfg.Retrieval.MinSim = 0.55
	beta.cfg.Bench.QualificationMode = "beta"
	beta.calc = credit.NewCalculator(beta.cfg)
	bt := beta.assessHits(hits, false, len(hits), []string{"p"})

	if lg.n == bt.n {
		t.Fatalf("对照失效：两种口径给出同样多的证据（n=%d）", lg.n)
	}
	if lg.n >= bt.n {
		t.Fatalf("legacy 证据数必须不多于 beta：legacy=%d beta=%d", lg.n, bt.n)
	}
	if lg.answerCredit == bt.answerCredit {
		t.Fatalf("证据集不同则 answer_credit 必须不同：legacy=%v beta=%v", lg.answerCredit, bt.answerCredit)
	}
}
