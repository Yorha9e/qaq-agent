package pipeline

import (
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// hitQ 造一条带多路召回元数据（matched_by/qualified）的命中。
func hitQ(ref, text string, sim float64, matchedBy []string, qualified bool) model.Hit {
	h := hit(ref, text, sim, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1")
	h.Meta.MatchedBy = matchedBy
	h.Meta.Qualified = qualified
	h.Meta.RRF = 0.02
	return h
}

// TestAssessQualifiedGate 契约 §7.2：sim 0.4 但实体命中 → qualified 保留；
// 全弱命中（无路达标）→ 不 qualified → 剔除 → A4 fail-closed 仍触发。
func TestAssessQualifiedGate(t *testing.T) {
	p := testPipeline() // MinSim=0.55

	// sim 0.4（低于 min_sim）但实体命中 → Qualified=true → 保留，n=1。
	asmtKeep := p.assess(retrieveOf(hitQ("a.md#~0", "规则", 0.4, []string{"entity"}, true)), "proj-alpha", 1)
	if asmtKeep.n != 1 {
		t.Fatalf("实体命中应 qualified 保留，得 n=%d", asmtKeep.n)
	}
	if asmtKeep.droppedMinSim != 0 {
		t.Fatalf("qualified 命中不应计入 dropped，得 %d", asmtKeep.droppedMinSim)
	}

	// 全弱命中（仅 dense、 Qualified=false）→ 剔除 → 零合格 → A4。
	asmtDrop := p.assess(retrieveOf(hitQ("a.md#~0", "无关", 0.4, []string{"dense"}, false)), "proj-alpha", 1)
	if asmtDrop.n != 0 {
		t.Fatalf("全弱命中应剔除，得 n=%d", asmtDrop.n)
	}
	if asmtDrop.droppedMinSim != 1 {
		t.Fatalf("应计入 dropped_by_min_sim=1，得 %d", asmtDrop.droppedMinSim)
	}
	dec := p.calc.Trigger(1, asmtDrop.answerCredit, asmtDrop.conflictFlag, asmtDrop.n)
	if dec.Action != credit.ActionA4 {
		t.Fatalf("零合格证据应 A4 fail-closed，得 %s", dec.Action)
	}
}

// TestAssessTimeKeywordHitNotQualified 契约 §2.3/§4：时间关键词档（matched_by 含 time，
// 但服务端未授予资格）→ 被资格门槛剔除 → 零合格证据 → A4 fail-closed 仍触发。
func TestAssessTimeKeywordHitNotQualified(t *testing.T) {
	p := testPipeline() // MinSim=0.55
	asmt := p.assess(retrieveOf(hitQ("a.md#~0", "灾备 RTO 4h", 0.0, []string{"dense", "time"}, false)), "proj-alpha", 1)
	if asmt.n != 0 {
		t.Fatalf("时间关键词档不应计入证据，得 n=%d", asmt.n)
	}
	if asmt.droppedMinSim != 1 {
		t.Fatalf("应计入 dropped_by_min_sim=1，得 %d", asmt.droppedMinSim)
	}
	dec := p.calc.Trigger(1, asmt.answerCredit, asmt.conflictFlag, asmt.n)
	if dec.Action != credit.ActionA4 {
		t.Fatalf("零合格证据应 A4 fail-closed，得 %s", dec.Action)
	}
}

// TestAssessMatchedByEmptyFallback 向后兼容：MatchedBy 为空（旧快照/旧数据）回退旧 min_sim 判定。
func TestAssessMatchedByEmptyFallback(t *testing.T) {
	p := testPipeline() // MinSim=0.55
	// 旧数据 sim 0.7 ≥ 0.55 → 保留（即便 Qualified 字段为 false 也被忽略）。
	old := hit("a.md#~0", "规则", 0.7, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e1")
	old.Meta.Qualified = false // 旧数据无此字段语义
	asmt := p.assess(retrieveOf(old), "proj-alpha", 1)
	if asmt.n != 1 {
		t.Fatalf("旧数据 sim 0.7 应回退保留，得 n=%d", asmt.n)
	}
	// 旧数据 sim 0.4 < 0.55 → 剔除。
	oldLow := hit("a.md#~0", "无关", 0.4, model.StatusActive, model.SourceFormal, "project:proj-alpha", 1, "e2")
	asmt2 := p.assess(retrieveOf(oldLow), "proj-alpha", 1)
	if asmt2.n != 0 {
		t.Fatalf("旧数据 sim 0.4 应回退剔除，得 n=%d", asmt2.n)
	}
}

// TestAssessUsesServerPoolSize pool_size 取服务端的「融合后、折叠前」PoolSize（不等同折叠后命中数）。
func TestAssessUsesServerPoolSize(t *testing.T) {
	p := testPipeline()
	res := retrieveOf(hitQ("a.md#~0", "规则", 0.9, []string{"dense"}, true))
	res.Resp.PoolSize = 40 // 融合后 40、折叠后仅剩 1 条命中
	asmt := p.assess(res, "proj-alpha", 1)
	if asmt.poolSize != 40 {
		t.Fatalf("pool_size 应优先用服务端 PoolSize=40，得 %d", asmt.poolSize)
	}
}

// TestLogRetrieveChannelCounts trace retrieve 事件含 channel_counts + 每 hit 的 matched_by/qualified。
func TestLogRetrieveChannelCounts(t *testing.T) {
	p := testPipeline()
	res := retrieveOf(
		hitQ("a.md#~0", "规则", 0.9, []string{"dense", "entity"}, true),
		hitQ("b.md#~0", "另一条", 0.8, []string{"bm25"}, true),
	)
	asmt := p.assess(res, "proj-alpha", 1)
	var fields map[string]any
	log := func(kind string, f map[string]any) {
		if kind == "retrieve" {
			fields = f
		}
	}
	logRetrieve(log, asmt, false)
	cc, ok := fields["channel_counts"].(map[string]int)
	if !ok {
		t.Fatalf("channel_counts 缺失: %v", fields["channel_counts"])
	}
	if cc["dense"] != 1 || cc["entity"] != 1 || cc["bm25"] != 1 {
		t.Fatalf("channel_counts 应 dense=1 entity=1 bm25=1，得 %v", cc)
	}
	if fields["pool_size"] != 2 {
		t.Fatalf("pool_size 应为 2，得 %v", fields["pool_size"])
	}
	hits := fields["hits"].([]map[string]any)
	for _, k := range []string{"matched_by", "rrf", "qualified"} {
		if _, ok := hits[0][k]; !ok {
			t.Fatalf("命中记录缺字段 %s: %+v", k, hits[0])
		}
	}
}
