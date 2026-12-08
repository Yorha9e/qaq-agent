package pipeline

import (
	"math"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestGovFuseDefaultOffAndNamespaceGuard(t *testing.T) {
	p := testPipeline()
	manifests := []gov.Manifest{
		govFuseManifest(t, "a.md", gov.StateCurrent),
		govFuseManifest(t, "b.md", gov.StateStale),
	}
	if err := p.SetGovFuse(manifests, 0.4); err != nil {
		t.Fatal(err)
	}
	hits := []model.Hit{
		hit("a.md#~0", "current", 0.9, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "a"),
		hit("b.md#~0", "stale", 0.8, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "b"),
	}
	off := p.assessWithIntent(retrieveOf(hits...), "beta-gov", 1, "current question")
	if off.n != 2 || off.scored[0].govFuse != nil || len(off.govDrops) != 0 {
		t.Fatalf("default fuse_v0=false must be no-op: %+v", off)
	}

	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	on := p.assessWithIntent(retrieveOf(hits...), "beta-gov", 1, "current question")
	if on.n != 1 || on.govDrops["stale_current_intent"] != 1 || on.scored[0].govFuse == nil {
		t.Fatalf("enabled beta fuse must gate current-intent STALE: %+v", on)
	}
	other := p.assessWithIntent(retrieveOf(hits...), "other", 1, "current question")
	if other.n != 2 || other.scored[0].govFuse != nil || len(other.govDrops) != 0 {
		t.Fatalf("fuse must not affect non-beta namespace: %+v", other)
	}
}

func TestGovFuseNotCoveredNeutralAndLambdaValidation(t *testing.T) {
	p := testPipeline()
	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	// R6 fail-closed：manifest 全是 NOT_COVERED → 没有「已治理覆盖」文档 →
	// Trust 先验恒为 0 → 排序会静默退化成纯相似度 → 必须拒绝启用。
	m := gov.NewManifest("project:beta-gov", "uncovered", "", "a.md")
	err := p.SetGovFuse([]gov.Manifest{m}, 0.4)
	if err == nil {
		t.Fatal("无治理覆盖文档时必须拒绝启用 fuse_v0（不能静默退化）")
	}
	if !strings.Contains(err.Error(), "拒绝启用") {
		t.Fatalf("错误信息必须说清拒绝原因：%v", err)
	}
	if err := p.SetGovFuse(nil, 0.3); err == nil {
		t.Fatal("unsupported lambda must fail")
	}
}

// TestGovFuseUnknownStateIgnoresTrustPrior 是生产形态的中性测试：
// manifest 的 Trust **可计算**，但 Liveness=UNKNOWN（有数据但判不了）——
// 按契约 §7 必须中性：trust_prior=0、FinalScore=norm_sim。
func TestGovFuseUnknownStateIgnoresTrustPrior(t *testing.T) {
	p := testPipeline()
	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	m := govFuseManifest(t, "a.md", gov.StateUnknown)
	if !m.Trust.Computable() {
		t.Fatalf("测试前提失败：trust 应可计算：%+v", m.Trust)
	}
	// R6：至少要有一份「已治理覆盖」文档才允许启用 fuse（否则先验恒 0 → 静默退化）。
	governed := govFuseManifest(t, "b.md", gov.StateCurrent)
	if err := p.SetGovFuse([]gov.Manifest{m, governed}, 0.4); err != nil {
		t.Fatal(err)
	}
	hits := []model.Hit{
		hit("a.md#~0", "unknown", 0.7, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "a"),
		hit("b.md#~0", "current", 0.9, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "b"),
	}
	got := p.assessWithIntent(retrieveOf(hits...), "beta-gov", 1, "current question")
	if got.n != 2 {
		t.Fatalf("证据应保留：%+v", got.scored)
	}
	var unknown *scoredEv
	for i := range got.scored {
		if got.scored[i].hit.Meta.SourceRef == "a.md#~0" {
			unknown = &got.scored[i]
		}
	}
	if unknown == nil || unknown.govFuse == nil {
		t.Fatalf("未治理证据应保留且带 gov_fuse：%+v", got.scored)
	}
	if unknown.govFuse.TrustPrior != 0 {
		t.Fatalf("UNKNOWN 状态必须中性（trust_prior=0）：%+v", unknown.govFuse)
	}
	if math.Abs(unknown.fuse-unknown.normSim) > 1e-9 {
		t.Fatalf("UNKNOWN 状态的最终分必须等于 norm_sim：%+v", unknown)
	}
}

// TestGovFuseGovernedStateAppliesTrustPrior：已治理覆盖（CURRENT）才允许 Trust 先验。
func TestGovFuseGovernedStateAppliesTrustPrior(t *testing.T) {
	p := testPipeline()
	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	m := govFuseManifest(t, "a.md", gov.StateCurrent)
	if err := p.SetGovFuse([]gov.Manifest{m}, 0.4); err != nil {
		t.Fatal(err)
	}
	h := hit("a.md#~0", "current", 0.7, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "a")
	got := p.assessWithIntent(retrieveOf(h), "beta-gov", 1, "current question")
	if got.n != 1 || got.scored[0].govFuse == nil {
		t.Fatalf("证据应保留：%+v", got.scored)
	}
	f := got.scored[0].govFuse
	want := 2*m.Trust.TrustScore - 1
	if math.Abs(f.TrustPrior-want) > 1e-9 {
		t.Fatalf("已治理状态必须使用 Trust 先验：%+v", f)
	}
	if math.Abs(got.scored[0].fuse-(0.5+0.4*want)) > 1e-9 {
		t.Fatalf("最终分公式错：%+v", got.scored[0])
	}
}

// TestGovFusePreservesConflictForA3 覆盖 §P1-new（生产语义）：
//
// gov fuse 开启后，**冲突双方都必须留在证据集里**——
//   - conflict **不是** drop reason（UnresolvedConflict=false）；
//   - liveness 用**条目 status** 映射，不得用 manifest 的文档级 CONFLICT
//     （否则整篇连坐 → 冲突方被删 → conflictFlag=false → A3 双面卡片被抑制）。
//
// 冲突双方都在剪枝集 → conflictFlag=true → 触发表走 A3。
func TestGovFusePreservesConflictForA3(t *testing.T) {
	p := testPipeline()
	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	// 文档级 CONFLICT（1 条 entry 级冲突把整篇标成 CONFLICT）。
	manifests := []gov.Manifest{
		govFuseManifest(t, "a.md", gov.StateConflict),
		govFuseManifest(t, "b.md", gov.StateConflict),
	}
	if err := p.SetGovFuse(manifests, 0.4); err != nil {
		t.Fatal(err)
	}
	h1 := hit("a.md#~0", "甲方规则：超时 60 秒", 0.9, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "e1")
	h2 := hit("b.md#~0", "乙方规则：超时 30 秒", 0.88, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "e2")
	h1.Meta.Conflict, h1.Meta.ConflictWith = true, []string{"e2"}
	h2.Meta.Conflict, h2.Meta.ConflictWith = true, []string{"e1"}

	got := p.assessWithIntent(retrieveOf(h1, h2), "beta-gov", 1, "current question")
	if got.n != 2 || len(got.scored) != 2 {
		t.Fatalf("冲突双方都必须保留（gov fuse 不得吞冲突）：n=%d scored=%d", got.n, len(got.scored))
	}
	if got.govDrops[gov.DropUnresolvedConflict] != 0 {
		t.Fatalf("conflict 不得成为 drop reason：%+v", got.govDrops)
	}
	if !got.conflictFlag {
		t.Fatalf("双方都在剪枝集 → conflictFlag 必须为 true：%+v", got)
	}
	dec := p.calc.Trigger(1, got.answerCredit, got.conflictFlag, got.n)
	if dec.Action != credit.ActionA3 {
		t.Fatalf("未消解冲突必须走 A3，得 %s", dec.Action)
	}
	card := a3Card(got)
	if !strings.Contains(card, "甲方规则：超时 60 秒") || !strings.Contains(card, "乙方规则：超时 30 秒") {
		t.Fatalf("A3 卡片必须渲染真实冲突对甲/乙：\n%s", card)
	}
	// 文档级 CONFLICT 不得连坐到同文档的**非冲突**条目。
	other := hit("a.md#~1", "同文档的正常条目", 0.87, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "e3")
	got2 := p.assessWithIntent(retrieveOf(h1, other), "beta-gov", 1, "current question")
	if got2.n != 2 {
		t.Fatalf("同文档非冲突条目不得被文档级 CONFLICT 连坐剔除：n=%d", got2.n)
	}
}

// TestGovFuseUsesQueryAwareTrust 覆盖 §P1-new：
// gov fuse 的 Trust 必须是**查询感知**的——scope_fit 的对照项是**当前问题所属项目**，
// 不是 manifest 里「文档自己的项目」（那是自我比较 → scope_fit 恒 1.0）。
func TestGovFuseUsesQueryAwareTrust(t *testing.T) {
	p := testPipeline()
	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	m := govFuseManifest(t, "a.md", gov.StateCurrent)
	if err := p.SetGovFuse([]gov.Manifest{m}, 0.4); err != nil {
		t.Fatal(err)
	}
	// 命中条目的 scope 与**问题项目**不同（邻域 → scope_fit 0.4）。
	h := hit("a.md#~0", "证据", 0.9, model.StatusActive, model.SourceFormal, "project:other", 1, "e1")
	got := p.assessWithIntent(retrieveOf(h), "beta-gov", 1, "current question")
	if got.n != 1 || got.scored[0].govFuse == nil {
		t.Fatalf("证据应保留且带 gov_fuse：%+v", got.scored)
	}
	// 先验按**条目事实 + 查询对照项**重算：条目 scope=project:other、问题项目=beta-gov
	// → scope_fit 0.4（邻域）→ trust=(0.30*1+0.25*0.4+0.15*1)/0.70。
	want := gov.TrustForEvidence(gov.TrustRegistration{
		SourceType: h.Meta.SourceType, EntryScope: h.Meta.Scope,
	}, []string{"beta-gov"}, h.Meta.AnchorState, h.Meta.Alias, h.Meta.Conflict)
	if want.ScopeFit != 0.4 {
		t.Fatalf("前提失败：邻域 scope_fit 应为 0.4：%+v", want)
	}
	if math.Abs(got.scored[0].govFuse.TrustPrior-(2*want.TrustScore-1)) > 1e-9 {
		t.Fatalf("先验必须用查询级 Trust：%+v vs %+v", got.scored[0].govFuse, want)
	}
	// manifest 的静态审计值是自我比较（scope_fit=1.0）→ 先验恒 1.0；不得被拿来当查询级先验。
	if m.Trust.ScopeFit != 1.0 {
		t.Fatalf("前提失败：manifest 静态值应是自我比较 1.0：%+v", m.Trust)
	}
	if math.Abs(got.scored[0].govFuse.TrustPrior-1.0) < 1e-9 {
		t.Fatalf("不得使用 manifest 的静态（自我比较）Trust 当先验：%+v", got.scored[0].govFuse)
	}
	if m.Trust.TrustBasis != gov.TrustBasisStaticAudit {
		t.Fatalf("manifest 静态 Trust 必须登记 trust_basis=static-audit：%+v", m.Trust)
	}
}

// TestGovFuseEntryStatusLivenessNotDocConflict 覆盖 §P1-new：
// liveness 用**条目 status** 映射（active→CURRENT / pending→SUSPECT /
// historical|deprecated→STALE），不用 manifest 的文档级 CONFLICT；
// 但 deprecated / 锚点不可引用 / 当前意图下的 STALE 等资格门仍然保留。
func TestGovFuseEntryStatusLivenessNotDocConflict(t *testing.T) {
	p := testPipeline()
	p.cfg.Beta.Enable, p.cfg.Beta.FuseV0, p.cfg.Beta.Namespace = true, true, "project:beta-gov"
	manifests := []gov.Manifest{
		govFuseManifest(t, "conflict.md", gov.StateConflict),
		govFuseManifest(t, "current.md", gov.StateCurrent),
	}
	if err := p.SetGovFuse(manifests, 0.4); err != nil {
		t.Fatal(err)
	}
	hits := []model.Hit{
		hit("conflict.md#~0", "冲突条目", 0.9, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "e1"),
		hit("current.md#~0", "当前条目", 0.88, model.StatusActive, model.SourceFormal, "project:beta-gov", 1, "e2"),
		hit("current.md#~1", "历史条目", 0.87, model.StatusHistorical, model.SourceFormal, "project:beta-gov", 1, "e3"),
	}
	got := p.assessWithIntent(retrieveOf(hits...), "beta-gov", 1, "current question")
	// 冲突条目与当前条目都保留；历史条目在「当前意图」下按 STALE 门被剔除。
	if got.govDrops[gov.DropUnresolvedConflict] != 0 {
		t.Fatalf("conflict 不得成为 drop reason：%+v", got.govDrops)
	}
	if got.govDrops[gov.DropStaleCurrentIntent] != 1 {
		t.Fatalf("当前意图下的 STALE 门必须保留：%+v", got.govDrops)
	}
	if got.n != 2 {
		t.Fatalf("应保留冲突条目 + 当前条目两条：n=%d", got.n)
	}
}

func govFuseManifest(t *testing.T, path, state string) gov.Manifest {
	t.Helper()
	m := gov.NewManifest("project:beta-gov", "local_git", "r", path)
	m.Trust = gov.ComputeTrust(gov.TrustInput{SourceType: model.SourceFormal, EntryScope: "project:beta-gov", QueryProject: "beta-gov", AnchorState: model.AnchorResolved})
	m.Liveness = gov.Liveness{State: state, MachineState: state, Source: gov.SourceMachine, EvidenceRefs: []string{"test:" + state}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	return m
}
