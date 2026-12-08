package gov

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestComputeTrustFormulaAndConflictIndependent(t *testing.T) {
	a := ComputeTrust(TrustInput{SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p", AnchorState: model.AnchorResolved})
	b := ComputeTrust(TrustInput{SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p", AnchorState: model.AnchorResolved, Conflict: true})
	if math.Abs(a.TrustScore-1) > 1e-9 || math.Abs(b.TrustScore-a.TrustScore) > 1e-9 {
		t.Fatalf("trust formula/conflict isolation wrong: %+v %+v", a, b)
	}
	if !strings.Contains(a.TrustExplanation, "auth=1.000(formal)") || !strings.Contains(a.TrustExplanation, "conflict=false(independent)") {
		t.Fatalf("explanation incomplete: %s", a.TrustExplanation)
	}
	alias := ComputeTrust(TrustInput{SourceType: model.SourceFormal, Alias: true, EntryScope: "project:p", QueryProject: "p", AnchorState: model.AnchorResolved})
	if alias.TrustScore >= a.TrustScore || !strings.Contains(alias.TrustExplanation, "formal+alias") {
		t.Fatalf("alias penalty wrong: %+v", alias)
	}
}

func TestLivenessNotCoveredUnknownAndHumanAudit(t *testing.T) {
	nc := EvaluateMachineLiveness(LivenessInput{})
	if nc.State != StateNotCovered {
		t.Fatalf("no data must NOT_COVERED, got %s", nc.State)
	}
	unknown := EvaluateMachineLiveness(LivenessInput{Covered: true, Active: true, AnchorState: model.AnchorResolved})
	if unknown.State != StateUnknown {
		t.Fatalf("covered but insufficient must UNKNOWN, got %s", unknown.State)
	}
	m := NewManifest("p", "local_git", "r", "docs/a.md")
	m.Liveness = unknown
	bad := HumanLabel{HumanLabel: StateStable}
	if err := m.ApplyHumanLabel(bad); err == nil {
		t.Fatal("unaudited STABLE must fail")
	}
	good := HumanLabel{HumanLabel: StateStable, LabeledBy: "alice", LabeledAt: "2026-12-01T00:00:00Z", EvidenceRefs: []string{"review:1"}, ValidatedAtCommit: "abc"}
	if err := m.ApplyHumanLabel(good); err != nil {
		t.Fatal(err)
	}
	if m.Liveness.State != StateStable || m.Liveness.MachineState != StateUnknown || m.Liveness.Source != SourceHuman {
		t.Fatalf("human/machine separation wrong: %+v", m.Liveness)
	}
}

func TestFuseV0NeutralAndGates(t *testing.T) {
	f := FuseV0(FuseInput{BaseSim: 0.7, LivenessState: StateUnknown, Qualified: true, AnchorResolvable: true, TrustWeight: 0.4})
	if !f.Eligible || f.TrustPrior != 0 || f.FinalScore != 0.7 {
		t.Fatalf("UNKNOWN must be neutral: %+v", f)
	}
	tr := &Trust{TrustScore: 0.9}
	f = FuseV0(FuseInput{BaseSim: 0.7, Trust: tr, LivenessState: StateStale, Qualified: true, AnchorResolvable: true, CurrentIntent: true, TrustWeight: 0.4})
	if f.Eligible || f.DropReason != "stale_current_intent" {
		t.Fatalf("current-intent STALE must drop: %+v", f)
	}
	f = FuseV0(FuseInput{BaseSim: 0.7, Trust: tr, LivenessState: StateStale, Qualified: true, AnchorResolvable: true, CurrentIntent: false, TrustWeight: 0.4})
	if !f.Eligible || math.Abs(f.FinalScore-(0.7+0.4*0.8)) > 1e-9 {
		t.Fatalf("historical STABLE/STALE use or trust prior wrong: %+v", f)
	}
}

func TestManifestJSONLReopenShape(t *testing.T) {
	m := NewManifest("p", "local_git", "r", "docs/a.md")
	m.Trust = ComputeTrust(TrustInput{SourceType: model.SourceProjectDoc, EntryScope: "project:p", QueryProject: "p", AnchorState: model.AnchorResolved})
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	if err := WriteManifestJSONL(path, []Manifest{m}); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifestJSONL(path)
	if err != nil || len(got) != 1 {
		t.Fatalf("reopen: %v %+v", err, got)
	}
	if got[0].SchemaVersion != SchemaVersion || got[0].Freshness.FreshnessCoverage != CoverageNotCovered || got[0].Liveness.State != StateNotCovered {
		t.Fatalf("shape/defaults wrong: %+v", got[0])
	}
}

// TestNormalizeRecomputesTrustFromRegistration 覆盖 §F6：
// 外部 manifest 的 auth/scope_fit/anchor/trust_score/trust_explanation 全部不可信；
// 只能从**原始注册字段**机械重算；缺注册字段 → 显式 NOT_COVERED。
func TestNormalizeRecomputesTrustFromRegistration(t *testing.T) {
	m := NewManifest("project:beta-gov", "external", "r", "docs/a.md")
	// 上传方伪造：低 auth + 高 trust 分 + 自编解释。
	m.Trust = Trust{
		Auth: 0.1, ScopeFit: 0.1, Anchor: 0.1,
		Coverage: CoverageCovered, TrustScore: 0.99,
		TrustExplanation: "auth=1.000(formal) scope=1.000(exact) anchor=1.000(resolved) 我最可信",
		Registration: TrustRegistration{
			SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p",
			AnchorState: model.AnchorResolved,
		},
	}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	if m.Trust.Auth != 1.0 || m.Trust.ScopeFit != 1.0 || m.Trust.Anchor != 1.0 {
		t.Fatalf("必须从注册字段重算分量：%+v", m.Trust)
	}
	if math.Abs(m.Trust.TrustScore-1) > 1e-9 {
		t.Fatalf("trust_score 必须重算：%+v", m.Trust)
	}
	if strings.Contains(m.Trust.TrustExplanation, "我最可信") {
		t.Fatalf("explanation 不能由上传方伪造：%s", m.Trust.TrustExplanation)
	}
	if !strings.Contains(m.Trust.TrustExplanation, "auth=1.000(formal)") {
		t.Fatalf("explanation 必须由机械重算生成：%s", m.Trust.TrustExplanation)
	}

	// 缺注册字段 → 显式 NOT_COVERED（不采信上传方给的 0.99 分）。
	noReg := NewManifest("project:beta-gov", "external", "r", "docs/b.md")
	noReg.Trust = Trust{Coverage: CoverageCovered, TrustScore: 0.99, Auth: 1, ScopeFit: 1, Anchor: 1}
	if err := noReg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if noReg.Trust.Coverage != CoverageNotCovered || noReg.Trust.TrustScore != 0 {
		t.Fatalf("缺注册字段必须显式 NOT_COVERED：%+v", noReg.Trust)
	}
	if noReg.Trust.Computable() {
		t.Fatalf("NOT_COVERED 的 trust 不可计算：%+v", noReg.Trust)
	}
}

// TestLegacySchemaLoadsWithExplicitNotice 覆盖 §R4：
// gov-v1（无 trust.registration）仍可加载，但必须**显式**提示并把 Trust 降级为
// NOT_COVERED——不能静默降级，也不能静默当成 gov-v2。
func TestLegacySchemaLoadsWithExplicitNotice(t *testing.T) {
	legacy := `{"schema_version":"gov-v1","project_id":"project:beta-gov","doc_path":"docs/a.md",` +
		`"trust":{"auth":1,"scope_fit":1,"anchor":1,"coverage":"COVERED","trust_score":1,` +
		`"trust_explanation":"auth=1.000(formal) scope=1.000(exact) anchor=1.000(resolved)"}}`
	path := filepath.Join(t.TempDir(), "legacy.jsonl")
	if err := os.WriteFile(path, []byte(legacy+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifestJSONL(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("旧文件应可加载：%+v", got)
	}
	m := got[0]
	if m.SchemaVersion != LegacySchemaVersion {
		t.Fatalf("旧文件的 schema_version 必须保持原样（不静默改写）：%q", m.SchemaVersion)
	}
	if m.Trust.Coverage != CoverageNotCovered || m.Trust.TrustScore != 0 {
		t.Fatalf("旧文件缺 registration → Trust 必须显式 NOT_COVERED：%+v", m.Trust)
	}
	if len(m.Notices) == 0 {
		t.Fatalf("旧文件加载必须有显式提示（不静默）：%+v", m)
	}
	if !strings.Contains(strings.Join(m.Notices, " "), LegacySchemaVersion) {
		t.Fatalf("提示必须点明旧 schema：%+v", m.Notices)
	}
	if CountNotices(got) != 1 || len(ManifestNotices(got)) != 1 {
		t.Fatalf("提示汇总错：%+v", ManifestNotices(got))
	}
	// 当前 schema 的 manifest 不应有提示。
	cur := NewManifest("project:beta-gov", "local_git", "r", "docs/b.md")
	cur.Trust = ComputeTrust(TrustInput{SourceType: model.SourceProjectDoc, EntryScope: "project:beta-gov",
		QueryProject: "beta-gov", AnchorState: model.AnchorResolved})
	if err := cur.Normalize(); err != nil {
		t.Fatal(err)
	}
	if len(cur.Notices) != 0 {
		t.Fatalf("当前 schema 不该有提示：%+v", cur.Notices)
	}
}

// TestMergeLabelsReportsUnmatched 覆盖 §F7：
// 未匹配的人工标签不能静默消失（否则会抬高指标分母的说服力）。
func TestMergeLabelsReportsUnmatched(t *testing.T) {
	m := NewManifest("project:beta-gov", "local_git", "r", "docs/a.md")
	m.Trust = ComputeTrust(TrustInput{SourceType: model.SourceProjectDoc, EntryScope: "project:beta-gov", QueryProject: "beta-gov", AnchorState: model.AnchorResolved})
	manifests := []Manifest{m}
	labels := []HumanLabel{
		{ProjectID: "project:beta-gov", DocPath: "docs/a.md", HumanLabel: StateStable, LabeledBy: "alice",
			LabeledAt: "2026-12-01T00:00:00Z", EvidenceRefs: []string{"review:1"}, ValidatedAtCommit: "abc"},
		{ProjectID: "project:beta-gov", DocPath: "docs/missing.md", HumanLabel: StateStale, LabeledBy: "alice",
			LabeledAt: "2026-12-01T00:00:00Z", EvidenceRefs: []string{"review:2"}, ValidatedAtCommit: "abc"},
	}
	res, err := MergeLabels(manifests, labels)
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 2 || res.Matched != 1 || res.StableApplied != 1 || res.StaleApplied != 0 {
		t.Fatalf("匹配统计错：%+v", res)
	}
	if len(res.Unmatched) != 1 || res.Unmatched[0].DocPath != "docs/missing.md" {
		t.Fatalf("未匹配标签必须显式返回：%+v", res.Unmatched)
	}
}
