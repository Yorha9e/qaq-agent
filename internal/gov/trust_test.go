package gov

import (
	"math"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TestTrustForEvidenceIsQueryAware 覆盖 §P1-3：
// 查询感知 Trust 的 scope_fit 对照**题目域**，不是「文档自己的项目」。
func TestTrustForEvidenceIsQueryAware(t *testing.T) {
	reg := TrustRegistration{
		SourceType: model.SourceFormal, EntryScope: "project:proj-ember",
		QueryProject: "proj-ember", AnchorState: model.AnchorResolved,
	}
	// 自我比较（= manifest 静态审计值）：scope_fit 恒 1.0。
	self := TrustForEvidence(reg, []string{"proj-ember"}, model.AnchorResolved, false, false)
	if self.ScopeFit != 1.0 {
		t.Fatalf("同域应 1.0，得 %.3f", self.ScopeFit)
	}
	// 查询感知：题目域是 confluence → 邻域 0.4。
	other := TrustForEvidence(reg, []string{"confluence"}, model.AnchorResolved, false, false)
	if other.ScopeFit != 0.4 {
		t.Fatalf("非同域应 0.4，得 %.3f", other.ScopeFit)
	}
	// 多域题：命中任一域即贴合。
	multi := TrustForEvidence(reg, []string{"confluence", "proj-ember"}, model.AnchorResolved, false, false)
	if multi.ScopeFit != 1.0 {
		t.Fatalf("多域命中应 1.0，得 %.3f", multi.ScopeFit)
	}
	// 无域题：不得继承「文档自己的项目」（那等于自我比较）→ 邻域 0.4。
	none := TrustForEvidence(reg, nil, model.AnchorResolved, false, false)
	if none.ScopeFit != 0.4 {
		t.Fatalf("无域题不得自我比较，应 0.4，得 %.3f", none.ScopeFit)
	}
	if none.Registration.QueryProject != "" {
		t.Fatalf("无域题不得继承文档自己的 query_project：%+v", none.Registration)
	}
	// 条目级事实：anchor / alias / conflict 覆盖注册字段。
	drifted := TrustForEvidence(reg, []string{"proj-ember"}, model.AnchorDrifted, false, false)
	if drifted.Anchor != 0.6 {
		t.Fatalf("条目级 anchor 必须覆盖注册字段：%.3f", drifted.Anchor)
	}
	alias := TrustForEvidence(reg, []string{"proj-ember"}, model.AnchorResolved, true, false)
	if alias.Auth >= self.Auth {
		t.Fatalf("条目级 alias 必须降权：%.3f vs %.3f", alias.Auth, self.Auth)
	}
	if !alias.Alias || alias.Conflict {
		t.Fatalf("alias/conflict 标记错：%+v", alias)
	}
	// conflict 独立保存，不进 trust 公式。
	withConflict := TrustForEvidence(reg, []string{"proj-ember"}, model.AnchorResolved, false, true)
	if math.Abs(withConflict.TrustScore-self.TrustScore) > 1e-9 {
		t.Fatalf("conflict 不得影响 trust 分：%v vs %v", withConflict.TrustScore, self.TrustScore)
	}
	if !withConflict.Conflict {
		t.Fatal("conflict 必须独立记录")
	}
}

// TestTrustForEvidenceRegistrationRoundTrip 覆盖 §P1-3：
// TrustForEvidence 产出的注册字段必须能被 Normalize 机械重算出同一个分
// （否则「原始信号 → 派生分」的链路就断了）。
func TestTrustForEvidenceRegistrationRoundTrip(t *testing.T) {
	reg := TrustRegistration{SourceType: model.SourceFormal, EntryScope: "project:alpha"}
	trust := TrustForEvidence(reg, []string{"alpha", "beta"}, model.AnchorResolved, false, false)
	m := NewManifest("project:alpha", "store", "store", "docs/a.md")
	m.Trust = trust
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	if math.Abs(m.Trust.TrustScore-trust.TrustScore) > 1e-9 || m.Trust.ScopeFit != trust.ScopeFit {
		t.Fatalf("Normalize 必须重算出同一个 Trust：%v vs %v", m.Trust.TrustScore, trust.TrustScore)
	}
	if len(m.Trust.Registration.QueryProjects) != 2 {
		t.Fatalf("多域对照项必须留痕：%+v", m.Trust.Registration)
	}
}

// TestTrustScoreClampedAndValidated 覆盖 §P2-1：
// trust_score 必须夹在 [0,1]；越界的注册字段不得产出越界信任分。
func TestTrustScoreClampedAndValidated(t *testing.T) {
	if got := TrustScore(1, 1, 1); got != 1.0 {
		t.Fatalf("满档应 1.0，得 %.4f", got)
	}
	if got := TrustScore(2, 2, 2); got != 1.0 {
		t.Fatalf("越界输入必须夹到 1.0，得 %.4f", got)
	}
	if got := TrustScore(-1, -1, -1); got != 0 {
		t.Fatalf("负值必须夹到 0，得 %.4f", got)
	}
	if got := TrustScore(math.NaN(), 1, 1); got != 0 {
		t.Fatalf("NaN 必须夹到 0，得 %.4f", got)
	}
	// 上传方的越界 trust_score 不得被采信：Normalize 会用注册字段重算覆盖它。
	m := NewManifest("project:beta-gov", "external", "r", "docs/a.md")
	m.Trust = Trust{
		Coverage: CoverageCovered, TrustScore: 1.7,
		Registration: TrustRegistration{
			SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p",
			AnchorState: model.AnchorResolved,
		},
	}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	if m.Trust.TrustScore != 1.0 {
		t.Fatalf("上传方的越界 trust_score 必须被重算覆盖：%v", m.Trust.TrustScore)
	}
}

// TestTrustBasisMarksStaticAudit 覆盖 §P2（manifest 静态 Trust 的 basis 可见化）：
// manifest 里的 Trust 是**文档级静态审计值**（scope_fit 对照文档自己的项目 → 恒 1.0），
// 必须显式登记 trust_basis=static-audit，避免非扫描消费者误用；
// 按条目事实 + 查询对照项重算的 Trust 登记 evidence-recomputed。
func TestTrustBasisMarksStaticAudit(t *testing.T) {
	static := ComputeTrust(TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p",
		AnchorState: model.AnchorResolved,
	})
	if static.TrustBasis != TrustBasisStaticAudit {
		t.Fatalf("ComputeTrust 必须是静态审计值：%q", static.TrustBasis)
	}
	live := TrustForEvidence(TrustRegistration{
		SourceType: model.SourceFormal, EntryScope: "project:p",
	}, []string{"p"}, model.AnchorResolved, false, false)
	if live.TrustBasis != TrustBasisEvidenceRecomputed {
		t.Fatalf("TrustForEvidence 必须是条目级重算值：%q", live.TrustBasis)
	}
	// manifest 落盘后（Normalize）basis 仍是 static-audit。
	m := NewManifest("project:p", "store", "store", "docs/a.md")
	m.Trust = static
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	if m.Trust.TrustBasis != TrustBasisStaticAudit {
		t.Fatalf("manifest 的 Trust basis 必须是 static-audit：%q", m.Trust.TrustBasis)
	}
	// 未覆盖的 manifest 也不得冒充查询级值。
	nc := NewManifest("project:p", "store", "store", "docs/b.md")
	if err := nc.Normalize(); err != nil {
		t.Fatal(err)
	}
	if nc.Trust.TrustBasis != TrustBasisStaticAudit || nc.Trust.Computable() {
		t.Fatalf("未覆盖 manifest 的 Trust 语义错：%+v", nc.Trust)
	}
}

// TestTrustExplanationMatchesClampedScore 覆盖 §P2：
// trust_score 夹取后，**解释里的分量必须与参与公式的分量一致**（读者可按解释复算分数）。
func TestTrustExplanationMatchesClampedScore(t *testing.T) {
	// 越界分量 → 分数夹到 1.0；解释必须显示夹取后的 1.000（不是原始的 2.000）。
	tr := Trust{Auth: 2, ScopeFit: 2, Anchor: 2, Coverage: CoverageCovered}
	tr.TrustScore = TrustScore(tr.Auth, tr.ScopeFit, tr.Anchor)
	if tr.TrustScore != 1.0 {
		t.Fatalf("越界分量必须夹到 1.0：%v", tr.TrustScore)
	}
	explain := ExplainTrust(tr)
	for _, want := range []string{"auth=1.000", "scope=1.000", "anchor=1.000"} {
		if !strings.Contains(explain, want) {
			t.Fatalf("解释必须显示夹取后的分量 %q：%s", want, explain)
		}
	}
	if strings.Contains(explain, "2.000") {
		t.Fatalf("解释不得显示未夹取的分量：%s", explain)
	}
	// 负分量同理。
	neg := Trust{Auth: -1, ScopeFit: -1, Anchor: -1, Coverage: CoverageCovered}
	neg.TrustScore = TrustScore(neg.Auth, neg.ScopeFit, neg.Anchor)
	if neg.TrustScore != 0 {
		t.Fatalf("负分量必须夹到 0：%v", neg.TrustScore)
	}
	if !strings.Contains(ExplainTrust(neg), "auth=0.000") {
		t.Fatalf("负分量夹取后的解释错：%s", ExplainTrust(neg))
	}
	// 正常值：解释里的分量按公式复算 == trust_score。
	ok := ComputeTrust(TrustInput{
		SourceType: model.SourceFormal, EntryScope: "project:p", QueryProject: "p",
		AnchorState: model.AnchorResolved,
	})
	want := (0.30*ok.Auth + 0.25*ok.ScopeFit + 0.15*ok.Anchor) / 0.70
	if math.Abs(ok.TrustScore-want) > 1e-9 {
		t.Fatalf("解释里的分量复算必须等于 trust_score：%v vs %v", ok.TrustScore, want)
	}
}

// TestNormalizeDocPathUnifiesSlash 覆盖 §P2-7：路径归一化唯一入口。
func TestNormalizeDocPathUnifiesSlash(t *testing.T) {
	if got := NormalizeDocPath(`docs\a\b.md`); got != "docs/a/b.md" {
		t.Fatalf("反斜杠必须转正斜杠：%q", got)
	}
	if got := NormalizeDocPath("  docs/a.md  "); got != "docs/a.md" {
		t.Fatalf("必须去首尾空白：%q", got)
	}
	m := NewManifest("project:beta-gov", "local_git", "r", `docs\a.md`)
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	if m.DocPath != "docs/a.md" {
		t.Fatalf("manifest 路径必须归一化：%q", m.DocPath)
	}
}
