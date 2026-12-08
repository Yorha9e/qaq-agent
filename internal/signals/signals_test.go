package signals

import (
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

func TestAuthFor(t *testing.T) {
	cases := []struct {
		src   string
		alias bool
		want  float64
	}{
		{model.SourceFormal, false, 1.0},
		{model.SourceProjectDoc, false, 0.9},
		{model.SourceMeeting, false, 0.7},
		{model.SourceChat, false, 0.5},
		{model.SourceMeeting, true, 0.63}, // alias = 自身正典位 × 0.9
		{"unknown", false, 0.5},           // 未知按最低
	}
	for _, c := range cases {
		if got := AuthFor(c.src, c.alias); got != c.want {
			t.Errorf("AuthFor(%q,%v) 期望 %.2f，得 %.2f", c.src, c.alias, c.want, got)
		}
	}
}

func TestFreshFor(t *testing.T) {
	if FreshFor(model.StatusActive) != 1.0 || FreshFor(model.StatusPending) != 0.6 ||
		FreshFor(model.StatusHistorical) != 0.25 || FreshFor(model.StatusDeprecated) != 0 {
		t.Error("fresh 映射错")
	}
}

func TestAnchorFor(t *testing.T) {
	if AnchorFor(model.AnchorResolved) != 1.0 || AnchorFor(model.AnchorDrifted) != 0.6 || AnchorFor(model.AnchorUnresolved) != 0 {
		t.Error("anchor 映射错")
	}
}

func TestQualifiedForSharedGate(t *testing.T) {
	// 服务端逐路资格（matched_by + qualified）：只有 beta 语义认它。
	newHit := model.Hit{Sim: 0.4, Meta: model.HitMeta{MatchedBy: []string{"entity"}, Qualified: true}}
	if !QualifiedFor(newHit, 0.55, QualModeBeta) {
		t.Fatal("beta 模式：service Qualified 必须覆盖 raw sim")
	}
	if QualifiedFor(newHit, 0.55, QualModeLegacy) {
		t.Fatal("legacy 模式：必须逐字保持旧 benchmark 口径（raw sim>=min_sim）")
	}
	// 旧快照/旧数据没有 matched_by → 两种语义都回退 raw min_sim。
	oldHit := model.Hit{Sim: 0.4}
	if QualifiedFor(oldHit, 0.55, QualModeBeta) || QualifiedFor(oldHit, 0.55, QualModeLegacy) {
		t.Fatal("legacy hit 必须回退 min_sim")
	}
	oldHit.Sim = 0.55
	if !QualifiedFor(oldHit, 0.55, QualModeLegacy) || !QualifiedFor(oldHit, 0.55, QualModeBeta) {
		t.Fatal("legacy 边界必须含等号")
	}
	// 服务端明确判不合格 → 两种语义都不放行（beta 认服务端，legacy 靠 sim 门槛）。
	rejected := model.Hit{Sim: 0.9, Meta: model.HitMeta{MatchedBy: []string{"dense"}, Qualified: false}}
	if QualifiedFor(rejected, 0.55, QualModeBeta) {
		t.Fatal("beta 模式必须尊重服务端 Qualified=false")
	}
	if !QualifiedFor(rejected, 0.55, QualModeLegacy) {
		t.Fatal("legacy 模式只看 raw sim（保持旧口径）")
	}
}

func TestParseQualMode(t *testing.T) {
	if m, err := ParseQualMode(""); err != nil || m != QualModeLegacy {
		t.Fatalf("缺省必须是 legacy（冻结面优先）：%v %v", m, err)
	}
	if m, err := ParseQualMode("BETA"); err != nil || m != QualModeBeta {
		t.Fatalf("beta 解析失败：%v %v", m, err)
	}
	if _, err := ParseQualMode("weird"); err == nil {
		t.Fatal("未知模式必须报错")
	}
}

func TestScopeFitFor(t *testing.T) {
	if ScopeFitFor("project:proj-alpha", "proj-alpha") != 1.0 {
		t.Error("精确项目域应 1.0")
	}
	if ScopeFitFor("global", "proj-alpha") != 0.7 {
		t.Error("通用应 0.7")
	}
	if ScopeFitFor("org:platform", "proj-alpha") != 0.4 {
		t.Error("邻域应 0.4")
	}
}

// TestScopeFitForProjectsMultiDomain 覆盖 §P1-3：
// 多域题按「命中任一域即贴合」；空对照项一律邻域（不因缺对照项就判 1.0）。
func TestScopeFitForProjectsMultiDomain(t *testing.T) {
	if got := ScopeFitForProjects("project:jira", []string{"github", "jira"}); got != 1.0 {
		t.Errorf("命中任一域应 1.0，得 %.2f", got)
	}
	if got := ScopeFitForProjects("project:linear", []string{"github", "jira"}); got != 0.4 {
		t.Errorf("非同域应 0.4，得 %.2f", got)
	}
	if got := ScopeFitForProjects("global", []string{"github"}); got != 0.7 {
		t.Errorf("global 应 0.7，得 %.2f", got)
	}
	if got := ScopeFitForProjects("project:jira", nil); got != 0.4 {
		t.Errorf("空对照项必须按邻域 0.4（不得判 1.0），得 %.2f", got)
	}
	// 单项目口径必须与 ScopeFitFor 逐字一致（冻结面）。
	for _, scope := range []string{"global", "project:alpha", "org:x", "project:"} {
		for _, q := range []string{"alpha", "", "beta"} {
			if ScopeFitFor(scope, q) != ScopeFitForProjects(scope, []string{q}) {
				t.Fatalf("ScopeFitFor 与 ScopeFitForProjects 口径不一致：scope=%q q=%q", scope, q)
			}
		}
	}
}
