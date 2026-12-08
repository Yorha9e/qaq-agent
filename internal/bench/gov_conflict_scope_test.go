package bench

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// govScopeHit 造一条可控的 hit（source_ref 原样保留，便于区分 chunk）。
func govScopeHit(ref string, sim float64, sourceType string) model.Hit {
	return model.Hit{
		Sim: sim,
		Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: sourceType, AnchorState: model.AnchorResolved,
			Scope: "project:github", ProjectID: "github", SourceRef: ref,
			MatchedBy: []string{"dense"}, Qualified: true,
		},
	}
}

// conflictScopeFixture 造「文档级 CONFLICT、但只有 1 个 entry 冲突」的语料：
// 同一文档 3 个 chunk，只有第 1 个参与 conflict 关系。
func conflictScopeFixture(t *testing.T) (Question, []model.Hit, []gov.Manifest) {
	t.Helper()
	q := Question{
		ID: "q1", Question: "current behavior",
		ProjectDomain: json.RawMessage(`"github"`),
		ExpectRefs:    []string{"github/doc.md"},
	}
	hits := []model.Hit{
		govScopeHit("github/doc.md#c1~0", 0.90, model.SourceFormal),
		govScopeHit("github/doc.md#c2~1", 0.89, model.SourceFormal),
		govScopeHit("github/doc.md#c3~2", 0.88, model.SourceFormal),
	}
	hits[0].Meta.Conflict = true
	m := gov.NewManifest("project:github", gov.StoreSourceSystem, gov.StoreSourceSystem, "github/doc.md")
	m.Trust = gov.ComputeTrust(gov.TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:github", QueryProject: "github",
		AnchorState: model.AnchorResolved, Conflict: true,
	})
	m.Liveness = gov.Liveness{
		State: gov.StateConflict, MachineState: gov.StateConflict,
		Source: gov.SourceMachine, EvidenceRefs: []string{"conflict:unresolved"},
	}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	return q, hits, []gov.Manifest{m}
}

// TestScanGovFuseConflictScopeEntryVsDoc 覆盖 §P0-1：
// 一篇文档只有 1 个 entry 冲突时——
//   - entry 口径（**条目级硬删对照臂**）：只丢那 1 个 entry，同文档的其它 chunk 保留；
//   - doc 口径（**文档级硬删对照臂**）：整篇文档的 chunk 全丢。
//
// 目标生产语义（A3，preserve 臂）见 TestScanGovFusePreserveKeepsConflictBothSides。
func TestScanGovFuseConflictScopeEntryVsDoc(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q, hits, manifests := conflictScopeFixture(t)

	entryScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	docScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeDoc})
	if err != nil {
		t.Fatal(err)
	}

	if entryScan.ConflictScope != string(ConflictScopeEntry) || docScan.ConflictScope != string(ConflictScopeDoc) {
		t.Fatalf("扫描必须记录 conflict_scope：%q / %q", entryScan.ConflictScope, docScan.ConflictScope)
	}
	// entry 口径：只丢 1 条；doc 口径：3 条全丢。
	if got := entryScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 1 {
		t.Fatalf("entry 口径只应丢冲突的那 1 条，实际 %d：%+v", got, entryScan.GatedBaseline.DropReasons)
	}
	if got := docScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 3 {
		t.Fatalf("doc 口径应丢整篇 3 条，实际 %d：%+v", got, docScan.GatedBaseline.DropReasons)
	}
	// GT 不该被连坐：entry 口径下同文档的其它 GT 仍进终 6（题级指标：该题终 6 命中 GT）。
	if entryScan.GatedBaseline.GTInFinal6.N != 1 || entryScan.GatedBaseline.GTInFinal6.Total != 1 {
		t.Fatalf("entry 口径下非冲突 chunk 的 GT 必须保留：%+v", entryScan.GatedBaseline.GTInFinal6)
	}
	if docScan.GatedBaseline.GTInFinal6.N != 0 {
		t.Fatalf("doc 口径下整篇被丢，GT 应为 0：%+v", docScan.GatedBaseline.GTInFinal6)
	}

	// drop audit：连坐效应必须可见（去重 ref > 去重文档 = 同文档多 chunk 连坐）。
	entryAudit := govDropAuditByReason(entryScan, gov.DropUnresolvedConflict)
	docAudit := govDropAuditByReason(docScan, gov.DropUnresolvedConflict)
	if entryAudit == nil || docAudit == nil {
		t.Fatalf("必须有 drop audit：%+v / %+v", entryScan.DropAudit, docScan.DropAudit)
	}
	if entryAudit.CandidateInstances != 1 || entryAudit.UniqueSourceRefs != 1 || entryAudit.UniqueDocs != 1 {
		t.Fatalf("entry 口径 drop 审计错：%+v", entryAudit)
	}
	if entryAudit.GTDropped != 1 || entryAudit.AffectedQuestions != 1 {
		t.Fatalf("entry 口径 GT/题数审计错：%+v", entryAudit)
	}
	if docAudit.CandidateInstances != 3 || docAudit.UniqueSourceRefs != 3 || docAudit.UniqueDocs != 1 {
		t.Fatalf("doc 口径 drop 审计错（3 ref / 1 doc = 连坐）：%+v", docAudit)
	}
	if docAudit.GTDropped != 3 {
		t.Fatalf("doc 口径应丢 3 条 GT：%+v", docAudit)
	}
}

// TestScanGovFusePartialConflictKeepsSiblingChunks 覆盖 §P0-1 的「部分冲突」：
// 冲突条目与同文档的非冲突条目必须分开判定——非冲突条目不因同文档有冲突而被丢。
func TestScanGovFusePartialConflictKeepsSiblingChunks(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q, hits, manifests := conflictScopeFixture(t)
	scan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	audit := govDropAuditByReason(scan, gov.DropUnresolvedConflict)
	if audit == nil || audit.CandidateInstances != 1 {
		t.Fatalf("部分冲突只能丢 1 条：%+v", audit)
	}
	if len(audit.SampleRefs) != 1 || !strings.Contains(audit.SampleRefs[0], "#c1") {
		t.Fatalf("被丢的必须是冲突的那条 chunk：%v", audit.SampleRefs)
	}
	// 同文档的非冲突 chunk 必须还能进终 6。
	if scan.GatedBaseline.SelectedEvidenceTotal != 2 {
		t.Fatalf("同文档非冲突 chunk 必须保留 2 条：%+v", scan.GatedBaseline)
	}
}

// TestScanGovFusePreserveKeepsConflictBothSides 覆盖 §P1-new（目标生产语义 = A3）：
//
// preserve 臂里 conflict **不是** drop reason——冲突方**保留**在证据集里，
// 交给既有 A3 双面卡片逻辑（conflictFlag → A3）。
// entry / doc 臂是**硬删对照**（把冲突方抹掉 → conflictFlag=false → A3 被抑制）。
func TestScanGovFusePreserveKeepsConflictBothSides(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q, hits, manifests := conflictScopeFixture(t)

	preserve, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopePreserve})
	if err != nil {
		t.Fatal(err)
	}
	if preserve.ConflictScope != string(ConflictScopePreserve) {
		t.Fatalf("扫描必须记录 conflict_scope：%q", preserve.ConflictScope)
	}
	// conflict 不得成为 drop reason。
	if got := preserve.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 0 {
		t.Fatalf("preserve 臂不得因 conflict 剔除候选，实际 %d：%+v", got, preserve.GatedBaseline.DropReasons)
	}
	for _, p := range preserve.Points {
		if p.DropReasons[gov.DropUnresolvedConflict] != 0 {
			t.Fatalf("preserve 臂 λ 点不得因 conflict 剔除候选：%+v", p.DropReasons)
		}
	}
	// 冲突条目 + 同文档的另外两条都要留下（冲突真正暴露给用户 → A3）。
	if preserve.GatedBaseline.SelectedEvidenceTotal != 3 {
		t.Fatalf("preserve 臂必须保留全部 3 条（含冲突条目）：%+v", preserve.GatedBaseline)
	}
	if preserve.GatedBaseline.GTInFinal6.N != 1 {
		t.Fatalf("preserve 臂 GT 必须保留：%+v", preserve.GatedBaseline.GTInFinal6)
	}
	// 文档级 CONFLICT 不得连坐：liveness 走条目 status 映射（active→CURRENT）。
	if preserve.Coverage.LivenessStateCounts[gov.StateCurrent] != 3 {
		t.Fatalf("条目级 liveness 映射（active→CURRENT）不生效：%+v", preserve.Coverage.LivenessStateCounts)
	}
	if preserve.Coverage.LivenessStateCounts[gov.StateConflict] != 0 {
		t.Fatalf("文档级 CONFLICT 不得连坐到条目：%+v", preserve.Coverage.LivenessStateCounts)
	}
	// 硬删对照臂：entry 臂仍丢那 1 条、doc 臂丢整篇（口径未变）。
	entryScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 1 {
		t.Fatalf("entry 硬删对照臂只应丢冲突的那 1 条，实际 %d", got)
	}
	docScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeDoc})
	if err != nil {
		t.Fatal(err)
	}
	if got := docScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 3 {
		t.Fatalf("doc 硬删对照臂应丢整篇 3 条，实际 %d", got)
	}
}

// TestResolveGovEntryScopeDoesNotFallbackToDocScope 覆盖 §P2：
// 条目 scope 是**条目事实**；缺失时**不**回落文档级 registration.entry_scope，
// 而是显式 NOT_COVERED（宁可未知，也不假装知道）。
func TestResolveGovEntryScopeDoesNotFallbackToDocScope(t *testing.T) {
	m := gov.NewManifest("project:github", gov.StoreSourceSystem, gov.StoreSourceSystem, "github/a.md")
	m.Trust = gov.ComputeTrust(gov.TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:github", QueryProject: "github",
		AnchorState: model.AnchorResolved,
	})
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	// 命中条目没有 scope → 不得回落文档级 scope。
	h := govScopeHit("github/a.md#s~0", 0.9, model.SourceFormal)
	h.Meta.Scope = ""
	if got := resolveGovEntryScope(m, h); got != gov.CoverageNotCovered {
		t.Fatalf("缺条目 scope 时必须记 NOT_COVERED（不得回落文档级 scope），得 %q", got)
	}
	// 有条目 scope → 用条目事实。
	h.Meta.Scope = "project:github"
	if got := resolveGovEntryScope(m, h); got != "project:github" {
		t.Fatalf("条目 scope 必须优先：%q", got)
	}
}

// TestScanGovFuseNilConfigFailsClosed 覆盖 §P2-5：nil config 必须显式报错，不 panic。
func TestScanGovFuseNilConfigFailsClosed(t *testing.T) {
	if _, err := ScanGovFuse(nil, nil, nil, nil, ClaimsModeB, []float64{0.4}); err == nil {
		t.Fatal("nil config 必须显式报错，不得 panic")
	}
}

// TestParseConflictScopeDefaultAndErrors 覆盖 CLI flag 的解析口径。
//
// 默认保持 **entry**（条目级硬删对照臂，不静默改既有默认）；
// **preserve**（目标生产语义 A3）必须显式指定。
func TestParseConflictScopeDefaultAndErrors(t *testing.T) {
	if s, err := ParseConflictScope(""); err != nil || s != ConflictScopeEntry {
		t.Fatalf("默认必须是 entry（硬删对照臂）：%v %v", s, err)
	}
	if s, err := ParseConflictScope("PRESERVE"); err != nil || s != ConflictScopePreserve {
		t.Fatalf("preserve 必须可解析（大小写不敏感）：%v %v", s, err)
	}
	if s, err := ParseConflictScope("entry"); err != nil || s != ConflictScopeEntry {
		t.Fatalf("entry 必须可解析：%v %v", s, err)
	}
	if s, err := ParseConflictScope("DOC"); err != nil || s != ConflictScopeDoc {
		t.Fatalf("doc 必须可解析（大小写不敏感）：%v %v", s, err)
	}
	if _, err := ParseConflictScope("chapter"); err == nil {
		t.Fatal("未知 conflict scope 必须报错")
	}
}

// TestScanGovFuseQueryAwareTrustUsesQuestionDomains 覆盖 §P1-3：
// scope_fit 必须对照**题目域**，不能拿文档自己的项目自我比较（那会让 scope_fit 恒 1.0）。
func TestScanGovFuseQueryAwareTrustUsesQuestionDomains(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	// 题目域 = jira；证据条目 scope = project:github（邻域 → scope_fit 0.4）。
	q := Question{ID: "q1", Question: "x", ProjectDomain: json.RawMessage(`"jira"`)}
	hits := []model.Hit{govScopeHit("github/a.md#s~0", 0.9, model.SourceFormal)}
	m := gov.NewManifest("project:github", gov.StoreSourceSystem, gov.StoreSourceSystem, "github/a.md")
	m.Trust = gov.ComputeTrust(gov.TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:github", QueryProject: "github",
		AnchorState: model.AnchorResolved,
	})
	m.Liveness = gov.Liveness{State: gov.StateCurrent, MachineState: gov.StateCurrent, Source: gov.SourceMachine, EvidenceRefs: []string{"status:active"}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	scan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, []gov.Manifest{m}, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	// manifest 的静态 Trust 是自我比较（scope_fit=1.0）；扫描用的必须是查询级（0.4）。
	if m.Trust.ScopeFit != 1.0 {
		t.Fatalf("manifest 静态审计值应仍是自我比较 1.0：%+v", m.Trust)
	}
	if scan.Coverage.QueryAwareTrustCount != 1 {
		t.Fatalf("entry 口径下所有候选都应使用查询级 Trust：%+v", scan.Coverage)
	}
	// 邻域 → scope_fit 0.4 → trust = (0.3*1 + 0.25*0.4 + 0.15*1)/0.7 ≈ 0.7857 < 1
	if scan.Points[0].CoveredNotCovered.CoveredMeanScore == nil {
		t.Fatalf("应有治理覆盖组均分：%+v", scan.Points[0].CoveredNotCovered)
	}
}

// TestScanGovFuseRankingSplitSetVsOrder 覆盖 §P2-2：
// 「集合变化」与「仅顺序变化」必须分开报。
//
// 构造：chat 来源（低 Trust）与 formal 来源（高 Trust）两条证据，sim 接近——
// baseline（credit fuse）与 λ 点（norm_sim + λ*(2*trust-1)）给出**同一集合、不同顺序**。
func TestScanGovFuseRankingSplitSetVsOrder(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "x", ProjectDomain: json.RawMessage(`"github"`)}
	hits := []model.Hit{
		govScopeHit("github/chat.md#s~0", 0.90, model.SourceChat),
		govScopeHit("github/formal.md#s~0", 0.85, model.SourceFormal),
		govScopeHit("github/low.md#s~0", 0.50, model.SourceFormal),
	}
	manifests := []gov.Manifest{
		governedManifest(t, "github/chat.md", model.SourceChat),
		governedManifest(t, "github/formal.md", model.SourceFormal),
		governedManifest(t, "github/low.md", model.SourceFormal),
	}
	scan, err := ScanGovFuse(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil, ClaimsModeB, []float64{0.8})
	if err != nil {
		t.Fatal(err)
	}
	p := scan.Points[1]
	if p.RankingChangedQuestions != p.RankingSetChangedQuestions+p.RankingOrderOnlyQuestions {
		t.Fatalf("排序变化题数必须等于集合变化 + 仅顺序变化：%+v", p)
	}
	if p.RankingSetChangedQuestions != 0 {
		t.Fatalf("本例只应发生顺序变化：%+v", p)
	}
	if p.RankingOrderOnlyQuestions != 1 {
		t.Fatalf("应有 1 题仅顺序变化：%+v", p)
	}
	if p.RankingChangedQuestions != 1 {
		t.Fatalf("总排序变化题数应为 1：%+v", p)
	}
}

// governedManifest 造一个「已治理覆盖（CURRENT）」的 manifest（Trust 可计算）。
func governedManifest(t *testing.T, path, sourceType string) gov.Manifest {
	t.Helper()
	m := gov.NewManifest("project:github", gov.StoreSourceSystem, gov.StoreSourceSystem, path)
	m.Trust = gov.ComputeTrust(gov.TrustInput{
		SourceType: sourceType, EntryScope: "project:github", QueryProject: "github",
		AnchorState: model.AnchorResolved,
	})
	m.Liveness = gov.Liveness{
		State: gov.StateCurrent, MachineState: gov.StateCurrent,
		Source: gov.SourceMachine, EvidenceRefs: []string{"status:active"},
	}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestStoreManifestToScanEndToEndConflictScope 覆盖 §P2-4 的端到端：
// store → collect-store manifest → 探针扫描，entry/doc 两种口径都要正确。
func TestStoreManifestToScanEndToEndConflictScope(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "e2e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	for _, id := range []string{"e1", "e2", "e3"} {
		entry := store.EntryRow{
			ID: id, ContentHash: store.ContentHash("project:proj-x", "proj-x", "proj-x/doc.md", id, 0, id),
			Path: "proj-x/doc.md", Section: id, BlockIdx: 0, Text: id,
			Scope: "project:proj-x", ProjectID: "proj-x", Status: model.StatusActive,
			SourceType: model.SourceFormal, Version: 1,
		}
		if _, err := st.InsertEntry(entry); err != nil {
			t.Fatal(err)
		}
	}
	// 只有 e1 参与 conflict（e2 是同文档的另一方）。
	if err := st.AddRelation("e1", model.RelConflict, "e2"); err != nil {
		t.Fatal(err)
	}
	manifests, stats, err := gov.CollectStoreWithStats(st)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Entries != 3 || stats.Relations != 1 || stats.DistinctPaths != 1 || stats.Documents != 1 {
		t.Fatalf("快照统计错：%+v", stats)
	}
	m := manifests[0]
	if m.Liveness.State != gov.StateConflict {
		t.Fatalf("文档级 manifest 应为 CONFLICT：%+v", m.Liveness)
	}
	if m.Provenance.Raw["conflict_entry_ids"] == "" || m.Provenance.Raw["conflict_entry_count"] != "2" {
		t.Fatalf("manifest 必须留痕冲突 entry ID：%+v", m.Provenance.Raw)
	}

	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q := Question{ID: "q1", Question: "x", ProjectDomain: json.RawMessage(`"proj-x"`)}
	hits := []model.Hit{
		{Sim: 0.90, Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: model.SourceFormal, AnchorState: model.AnchorResolved,
			Scope: "project:proj-x", ProjectID: "proj-x", SourceRef: "proj-x/doc.md#e1~0",
			MatchedBy: []string{"dense"}, Qualified: true, Conflict: true,
		}},
		{Sim: 0.89, Meta: model.HitMeta{
			Status: model.StatusActive, SourceType: model.SourceFormal, AnchorState: model.AnchorResolved,
			Scope: "project:proj-x", ProjectID: "proj-x", SourceRef: "proj-x/doc.md#e3~0",
			MatchedBy: []string{"dense"}, Qualified: true,
		}},
	}
	entryScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeEntry})
	if err != nil {
		t.Fatal(err)
	}
	docScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeDoc})
	if err != nil {
		t.Fatal(err)
	}
	if got := entryScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 1 {
		t.Fatalf("entry 口径只丢 1 条：%+v", entryScan.GatedBaseline.DropReasons)
	}
	if got := docScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 2 {
		t.Fatalf("doc 口径丢整篇 2 条：%+v", docScan.GatedBaseline.DropReasons)
	}
}

// govDropAuditByReason 取某个 drop_reason 的审计明细（找不到返回 nil）。
func govDropAuditByReason(scan GovFuseScan, reason string) *GovDropAudit {
	for i := range scan.DropAudit {
		if scan.DropAudit[i].Reason == reason {
			return &scan.DropAudit[i]
		}
	}
	return nil
}

// TestScanGovFuseDocScopeKeepsLegacyBehavior 覆盖 §P0-1 的「doc 模式 = 敏感性对照臂」：
// doc 口径必须**逐字**保留旧行为——Trust 用 manifest 静态审计值、liveness 用 manifest 状态、
// 文档级 CONFLICT 连坐整篇。这样 doc 臂才能当「修正前」的对照基线。
func TestScanGovFuseDocScopeKeepsLegacyBehavior(t *testing.T) {
	cfg := &config.Config{}
	cfg.Retrieval.MinSim = 0.55
	cfg.Credit.ContextBudget = 6
	q, hits, manifests := conflictScopeFixture(t)
	docScan, err := ScanGovFuseWithOptions(cfg, []GovProbeQuestion{{Question: q, Hits: hits}}, manifests, nil,
		ClaimsModeB, []float64{0.4}, GovProbeOptions{ConflictScope: ConflictScopeDoc})
	if err != nil {
		t.Fatal(err)
	}
	if docScan.Coverage.QueryAwareTrustCount != 0 {
		t.Fatalf("doc 口径不得使用查询级 Trust：%+v", docScan.Coverage)
	}
	// 文档级 CONFLICT → 整篇连坐（3 条全丢）。
	if got := docScan.GatedBaseline.DropReasons[gov.DropUnresolvedConflict]; got != 3 {
		t.Fatalf("doc 口径应连坐整篇：%+v", docScan.GatedBaseline.DropReasons)
	}
	// 中性审计里所有候选都按 manifest 的 liveness/Trust 走（未治理覆盖组为空集时如实为空）。
	if docScan.GatedBaseline.CoveredNotCovered.NotCoveredNonzeroPriorRate.N != 0 {
		t.Fatalf("doc 口径的中性审计应保持 0：%+v", docScan.GatedBaseline.CoveredNotCovered)
	}
}
