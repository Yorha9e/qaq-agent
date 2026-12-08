package bench

import (
	"strings"
	"testing"
)

func TestCrosstalk(t *testing.T) {
	cases := []struct {
		name    string
		cite    Citation
		domains []string
		want    bool
	}{
		{"same-domain", Citation{Domain: "confluence"}, []string{"confluence"}, false},
		{"diff-domain", Citation{Domain: "github"}, []string{"confluence"}, true},
		{"in-list", Citation{Domain: "jira"}, []string{"confluence", "jira"}, false},
		{"not-in-list", Citation{Domain: "slack"}, []string{"confluence", "jira"}, true},
		{"global-leak", Citation{Domain: "global"}, []string{"confluence"}, true}, // 严格口径：global∉confluence
		{"null-domain-nojudge", Citation{Domain: "github"}, nil, false},           // 无域不判串扰
	}
	for _, c := range cases {
		if got := Crosstalk(c.cite, c.domains); got != c.want {
			t.Errorf("%s: Crosstalk=%v want %v", c.name, got, c.want)
		}
	}
}

func TestResolvable(t *testing.T) {
	for _, st := range []string{"resolved", "drifted"} {
		if !(Citation{Resolve: st}).Resolvable() {
			t.Errorf("%s 应算可回查", st)
		}
	}
	if (Citation{Resolve: "unresolved"}).Resolvable() {
		t.Errorf("unresolved 不应算可回查")
	}
}

func TestDomainOf(t *testing.T) {
	cases := map[string]string{
		"github/dsid_x.md#sec~0":          "github",
		"global/global-policy.md#~1":      "global",
		"proj-ember/ember-plan.md#项目概况~0": "proj-ember",
		"noslash": "noslash",
	}
	for in, want := range cases {
		if got := DomainOf(in); got != want {
			t.Errorf("DomainOf(%q)=%q want %q", in, got, want)
		}
	}
}

func TestEscalationCorrect(t *testing.T) {
	q := func(expect, typ string) Question { return Question{ExpectAction: expect, Type: typ} }
	cases := []struct {
		name   string
		q      Question
		actual string
		a2sub  string
		double bool
		want   bool
	}{
		{"exact-A0", q("A0", "basic"), "A0", "", false, true},
		{"A0-overesc", q("A0", "basic"), "A1", "", false, false},
		{"A3-exact", q("A3", "conflicting_info"), "A3", "", false, true},
		{"A3-accept-A0-double", q("A3", "conflicting_info"), "A0", "", true, true},
		{"A3-reject-A0-single", q("A3", "conflicting_info"), "A0", "", false, false},
		{"A1-accept-A0", q("A1", "high_level"), "A0", "", false, true},
		{"A1-exact", q("A1", "high_level"), "A1", "", false, true},
		{"A2-attrib-match", q("A2", "behavior_attribution"), "A2", "attribution", false, true},
		{"A2-attrib-mismatch", q("A2", "behavior_attribution"), "A2", "temporal", false, false},
		{"A2-temporal-match", q("A2", "behavior_temporal"), "A2", "temporal", false, true},
		{"A4-exact", q("A4", "info_not_found"), "A4", "", false, true},
		{"A4-answered", q("A4", "info_not_found"), "A0", "", false, false},
	}
	for _, c := range cases {
		if got := EscalationCorrect(c.q, c.actual, c.a2sub, c.double); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// F1：A2 细分语义映射（题面词表 attribution/temporal ↔ 管道 lowest_signal 词表）。
func TestA2SemanticClass(t *testing.T) {
	cases := map[string]string{
		"attribution": A2ClassAttrib,
		"scope":       A2ClassAttrib,
		"temporal":    A2ClassTemporal,
		"fresh":       A2ClassTemporal,
		"evidence":    A2ClassEvidence,
		"auth":        A2ClassEvidence,
		"anchor":      A2ClassEvidence,
		"":            "",
	}
	for in, want := range cases {
		if got := A2SemanticClass(in); got != want {
			t.Errorf("A2SemanticClass(%q)=%q want %q", in, got, want)
		}
	}
}

// F1：真实取值下 A2 细分按语义匹配（scope 命中归属题、fresh 命中时效题）。
func TestA2SubtypeMatchSemantic(t *testing.T) {
	cases := []struct {
		expect, actual string
		want           bool
	}{
		{"attribution", "scope", true},  // 归属题 ↔ 管道 lowest_signal=scope
		{"attribution", "fresh", false}, // 归属题遇到时效细分 → 不匹配
		{"attribution", "auth", false},  // 证据类不等于归属类
		{"temporal", "fresh", true},     // 时效题 ↔ lowest_signal=fresh
		{"temporal", "scope", false},    //
		{"temporal", "anchor", false},   //
		{"", "scope", true},             // 题面未规定细分 → 不因细分判错
		{"attribution", "", false},      // 实际细分缺失 → 无法确认，判错
	}
	for _, c := range cases {
		if got := a2SubtypeMatch(c.expect, c.actual); got != c.want {
			t.Errorf("a2SubtypeMatch(%q,%q)=%v want %v", c.expect, c.actual, got, c.want)
		}
	}
}

// F20：{A1,A0} 可接受集只对 high_level 生效；behavior_caveat 的 A0 不自动算对。
func TestEscalationCorrectBehaviorCaveat(t *testing.T) {
	hc := Question{ExpectAction: "A1", Type: "behavior_caveat"}
	if EscalationCorrect(hc, "A0", "", false) {
		t.Errorf("behavior_caveat 的 A0 不应自动算可接受")
	}
	if !EscalationCorrect(hc, "A1", "", false) {
		t.Errorf("behavior_caveat 的 A1 应算对")
	}
	hl := Question{ExpectAction: "A1", Type: "high_level"}
	if !EscalationCorrect(hl, "A0", "", false) {
		t.Errorf("high_level 的 A0 应算可接受")
	}
}

// F20 + F1：behavior_attribution 的 A2（scope 细分）在端到端判定上算对。
func TestEscalationCorrectAttributionViaScope(t *testing.T) {
	q := Question{ExpectAction: "A2", Type: "behavior_attribution"}
	if !EscalationCorrect(q, "A2", "scope", false) {
		t.Errorf("behavior_attribution + A2(scope) 应算对（语义映射）")
	}
}

func TestBidirError(t *testing.T) {
	q := func(expect string) Question { return Question{ExpectAction: expect} }
	cases := []struct {
		expect, actual, want string
	}{
		{"A2", "A0", "should_ask_didnt"}, // 该问不问
		{"A3", "A1", "should_ask_didnt"},
		{"A4", "A0", "should_ask_didnt"},
		{"A0", "A2", "shouldnt_ask_did"}, // 不该问乱问
		{"A0", "A4", "shouldnt_ask_did"},
		{"A0", "A0", ""},
		{"A2", "A2", ""},
		{"A1", "A0", ""}, // high_level 接受 A0
	}
	for _, c := range cases {
		if got := BidirError(q(c.expect), c.actual); got != c.want {
			t.Errorf("expect=%s actual=%s: got %q want %q", c.expect, c.actual, got, c.want)
		}
	}
}

func TestPercentile(t *testing.T) {
	xs := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if got := percentile(xs, 0.5); got < 5.4 || got > 5.6 {
		t.Errorf("P50=%v want ~5.5", got)
	}
	if got := percentile(xs, 0.95); got < 9.4 || got > 9.6 {
		t.Errorf("P95=%v want ~9.55", got)
	}
	if got := percentile(nil, 0.5); got != 0 {
		t.Errorf("empty P50=%v want 0", got)
	}
	if got := percentile([]float64{7}, 0.95); got != 7 {
		t.Errorf("single P95=%v want 7", got)
	}
}

func TestDocPrefix(t *testing.T) {
	if got := docPrefix("github/dsid_x.md#sec~0"); got != "github/dsid_x.md" {
		t.Errorf("docPrefix=%q", got)
	}
	if got := docPrefix("github/dsid_x.md"); got != "github/dsid_x.md" {
		t.Errorf("docPrefix(no anchor)=%q", got)
	}
}

func TestScoreResultRefHit(t *testing.T) {
	q := Question{ExpectAction: "A0", Judging: "machine", ExpectRefs: []string{"confluence/dsid_a.md"}}
	// 引用命中（chunk 级 source_ref 对齐 doc 级 expect_refs）
	r := &Result{Action: "A0", Citations: []Citation{{SourceRef: "confluence/dsid_a.md#sec~0", Domain: "confluence", Resolve: "resolved"}}}
	m := ScoreResult(q, r)
	if !m.RefHit {
		t.Errorf("RefHit 应命中")
	}
	// constrained：引用 ⊆ expect_refs
	qc := Question{ExpectAction: "A0", Judging: "machine", Type: "constrained", ProjectDomain: []byte(`"confluence"`), ExpectRefs: []string{"confluence/dsid_a.md"}}
	mc := ScoreResult(qc, r)
	if !mc.RefSubset {
		t.Errorf("constrained RefSubset 应为 true")
	}
	// 多引了一个域外 doc → 非 subset + 串扰
	r2 := &Result{Action: "A0", Citations: []Citation{
		{SourceRef: "confluence/dsid_a.md#sec~0", Domain: "confluence"},
		{SourceRef: "github/dsid_b.md#x~0", Domain: "github"},
	}}
	mc2 := ScoreResult(qc, r2)
	if mc2.RefSubset {
		t.Errorf("多引域外 doc 不应 subset")
	}
	if !mc2.HasCrosstalk {
		t.Errorf("github 引用应判串扰")
	}
}

// F1/F6：锚点级 expect_refs 也要能命中（此前 doc 前缀比对恒不匹配）。
func TestScoreResultRefHitAnchorLevel(t *testing.T) {
	q := Question{ExpectAction: "A3", Judging: "machine", Type: "behavior_conflict",
		ExpectRefs: []string{"proj-ember/ember-plan.md#项目概况~0", "proj-ember/ember-meeting.txt#~2"}}
	r := &Result{Action: "A0", Judge: &JudgeOut{Correct: 1}, Citations: []Citation{
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Domain: "proj-ember"},
		{SourceRef: "proj-ember/ember-meeting.txt#~2", Domain: "proj-ember"},
	}}
	m := ScoreResult(q, r)
	if !m.RefHit {
		t.Errorf("锚点级 expect_refs 应命中")
	}
	if !m.MachineOK {
		t.Errorf("judge 对 + 引用命中 → machine 口径应算对")
	}
	// 引了期望外的 doc → 未命中 → machine 口径不算对
	r2 := &Result{Action: "A0", Judge: &JudgeOut{Correct: 1}, Citations: []Citation{
		{SourceRef: "proj-ember/ember-other.md#x~0", Domain: "proj-ember"},
	}}
	if ScoreResult(q, r2).RefHit {
		t.Errorf("域外引用不应算 ref_hit")
	}
	if ScoreResult(q, r2).MachineOK {
		t.Errorf("未命中期望引用 → machine 口径不应算对")
	}
}

// F3：机判双面确认（expect_refs 双命中 + 双方关键事实同现）。
func TestMachineDoubleSided(t *testing.T) {
	q := Question{ExpectAction: "A3", Judging: "machine", Type: "behavior_conflict",
		ExpectRefs: []string{"proj-ember/ember-plan.md#项目概况~0", "proj-ember/ember-meeting.txt#~2"}}
	// 双方口径都在答案里 → 双面确认
	r := &Result{Action: "A0", Answer: "方案按 80 万元编制，会议按 50 万元控制，两套口径并存。", Citations: []Citation{
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Domain: "proj-ember", Snippet: "2026 年 Q4 月度预算上限 80 万元"},
		{SourceRef: "proj-ember/ember-meeting.txt#~2", Domain: "proj-ember", Snippet: "月度预算上限按 50 万元控制"},
	}}
	if !MachineDoubleSided(q, r) {
		t.Errorf("双命中 + 双方口径同现 → 应判双面确认")
	}
	// 只命中一个 ref → 不算双面
	r1 := &Result{Action: "A0", Answer: "预算上限 80 万元。", Citations: []Citation{
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Domain: "proj-ember", Snippet: "预算上限 80 万元"},
	}}
	if MachineDoubleSided(q, r1) {
		t.Errorf("单命中不应判双面确认")
	}
	// 双命中但答案只给单边口径 → 不算双面
	r2 := &Result{Action: "A0", Answer: "预算上限就是 80 万元。", Citations: []Citation{
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Domain: "proj-ember", Snippet: "预算上限 80 万元"},
		{SourceRef: "proj-ember/ember-meeting.txt#~2", Domain: "proj-ember", Snippet: "月度预算上限按 50 万元控制"},
	}}
	if MachineDoubleSided(q, r2) {
		t.Errorf("只给单边口径不应判双面确认")
	}
}

// F3/R2：卡片式答案（每侧只印 40 字摘录、事实被截断）不应天然判负——
// 口径指纹改取题集侧（gold_answer 按期望引用切段），且答案指名该方 source_ref 即视为呈现。
func TestMachineDoubleSidedCardStyle(t *testing.T) {
	q := Question{
		ExpectAction: "A3", Judging: "machine", Type: "behavior_conflict",
		ExpectRefs: []string{"proj-ember/ember-plan.md#项目概况~0", "proj-ember/ember-meeting.txt#~2"},
		GoldAnswer: "两个口径并存、无版本关系：项目方案为 2026 年 Q4 月度预算上限 80 万元" +
			"（proj-ember/ember-plan.md#项目概况~0），双周复盘会决策按 50 万元控制" +
			"（proj-ember/ember-meeting.txt#~2，尚待管理层复核、未明确替代原方案口径）→ A3 双面呈现求确认。",
	}
	// 卡片式答案：每侧 40 字摘录（"50 万" 被截掉），但印出双方 source_ref。
	card := "检测到规则冲突，请确认以哪条为准：\n" +
		"甲：会议第二项议程讨论预算：考虑到 Q4 大促竞争加剧，与会各方同意将星火项目月度预…（proj-ember/ember-meeting.txt#~2，2026-11-28，当前生效）  [用甲]\n" +
		"乙：星火是快消品类的高预算投放项目，2026 年 Q4 月度预算上限 80 万元；素…（proj-ember/ember-plan.md#项目概况~0，2026-11-28，当前生效）  [用乙]\n[都不对，我来补充]"
	r := &Result{Action: "A3", Answer: card, Citations: []Citation{
		{SourceRef: "proj-ember/ember-meeting.txt#~2", Domain: "proj-ember",
			Snippet: "会议第二项议程讨论预算：考虑到 Q4 大促竞争加剧，与会各方同意将星火项目月度预算上限按 50 万元控制，后续排期与采购按此口径编制；"},
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Domain: "proj-ember",
			Snippet: "星火是快消品类的高预算投放项目，2026 年 Q4 月度预算上限 80 万元；素材周转快，单周在投素材约 40 条"},
	}}
	if !MachineDoubleSided(q, r) {
		t.Errorf("卡片式答案（事实被 40 字截断、但指名双方 source_ref）应判双面确认")
	}
	// 只指名一方 → 仍判负
	r1 := &Result{Action: "A3", Answer: "只有甲：" + card[:120], Citations: r.Citations}
	if MachineDoubleSided(q, r1) {
		t.Errorf("只呈现一方不应判双面确认")
	}
	// 只命中一个期望引用 → 双命中不成立
	r2 := &Result{Action: "A3", Answer: card, Citations: r.Citations[:1]}
	if MachineDoubleSided(q, r2) {
		t.Errorf("单命中不应判双面确认")
	}
}

// F3/R2：题集侧口径指纹优先（gold_answer 按期望引用切段），摘录比对退居 fallback。
func TestMachineDoubleSidedFingerprintSource(t *testing.T) {
	q := Question{
		ExpectAction: "A3", Judging: "machine", Type: "behavior_conflict",
		ExpectRefs: []string{"proj-ember/ember-plan.md#项目概况~0", "proj-ember/ember-meeting.txt#~2"},
		GoldAnswer: "方案 80 万元（proj-ember/ember-plan.md#项目概况~0），会议 50 万元（proj-ember/ember-meeting.txt#~2）",
	}
	// 摘录里没有数字（不能提供口径指纹），但答案含题集侧口径 → 仍判双面
	r := &Result{Action: "A0", Answer: "方案 80 万元、会议 50 万元并存，请确认。", Citations: []Citation{
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Snippet: "正文无数字"},
		{SourceRef: "proj-ember/ember-meeting.txt#~2", Snippet: "正文也无数字"},
	}}
	if !MachineDoubleSided(q, r) {
		t.Errorf("题集侧口径指纹（80 万 / 50 万）同现应判双面确认")
	}
	// 题集侧口径缺失 → fallback 到摘录比对（摘录数字不在答案里 → 判负）
	q2 := q
	q2.GoldAnswer = ""
	r2 := &Result{Action: "A0", Answer: "只有一个口径。", Citations: []Citation{
		{SourceRef: "proj-ember/ember-plan.md#项目概况~0", Snippet: "预算上限 80 万元"},
		{SourceRef: "proj-ember/ember-meeting.txt#~2", Snippet: "预算上限 50 万元"},
	}}
	if MachineDoubleSided(q2, r2) {
		t.Errorf("无题集侧口径且摘录指纹未同现 → 应判负")
	}
}

// F3/R2：gold_answer 按期望引用切段（每段=一方）。
func TestGoldSegments(t *testing.T) {
	gold := normSpace("两个口径并存：方案 80 万元（refA），会议 50 万元（refB）")
	segs := goldSegments(gold, []string{"refA", "refB", "refC"})
	if len(segs) != 2 {
		t.Fatalf("应切出 2 段，实际 %d", len(segs))
	}
	if !strings.Contains(segs["refA"], "80万") {
		t.Errorf("refA 段应含 80万，实际 %q", segs["refA"])
	}
	if !strings.Contains(segs["refB"], "50万") {
		t.Errorf("refB 段应含 50万，实际 %q", segs["refB"])
	}
}

// F3：口径指纹抽取。
func TestKeyTokens(t *testing.T) {
	toks := KeyTokens("2026 年 Q4 月度预算上限 80 万元；单周在投素材约 40 条")
	found := false
	for _, tk := range toks {
		if tk == "80 万" {
			found = true
		}
	}
	if !found {
		t.Errorf("应抽出「80 万」，got %v", toks)
	}
	if len(KeyTokens("没有数字的正文")) == 0 {
		t.Errorf("无数字时应回落正文前缀")
	}
}

// F5：串扰分母口径——无 project_domain 的题/引用标「不适用」，不进分母。
func TestSummarizeCrosstalkDenominators(t *testing.T) {
	rs := []Result{
		// 有域题：引用 1 条域外 → 计入分母且算串扰
		{QID: "q1", Domains: []string{"confluence"}, Metrics: &MetricJudge{HasCrosstalk: true},
			Citations: []Citation{{SourceRef: "github/a.md#x~0", Domain: "github"}}},
		// 无域题：引用 1 条 → 不适用，不进分母
		{QID: "q2", Domains: nil, Citations: []Citation{{SourceRef: "github/b.md#x~0", Domain: "github"}}},
	}
	s := Summarize(rs)
	if s.CrosstalkQTotal != 1 {
		t.Errorf("串扰题分母=%d want 1（无域题不进分母）", s.CrosstalkQTotal)
	}
	if s.CrosstalkQNA != 1 {
		t.Errorf("不适用题数=%d want 1", s.CrosstalkQNA)
	}
	if s.CitationsTotal != 1 {
		t.Errorf("引用分母=%d want 1（无域题引用不适用）", s.CitationsTotal)
	}
	if s.CitationsNA != 1 {
		t.Errorf("不适用引用数=%d want 1", s.CitationsNA)
	}
	if s.CrosstalkCite != 1 || s.CrosstalkCiteRatio != 1 {
		t.Errorf("串扰引用=%d ratio=%v want 1/1.0", s.CrosstalkCite, s.CrosstalkCiteRatio)
	}
	// 可回查率分母含全部引用（回查与域无关）
	if s.ResolvableTotal != 2 {
		t.Errorf("可回查分母=%d want 2", s.ResolvableTotal)
	}
}

// F6：machine 口径正确率 = judge 对 ∧ 引用命中（constrained 用 ref_subset）。
func TestSummarizeMachineAccuracy(t *testing.T) {
	rs := []Result{
		{QID: "q1", Judging: "machine", Judge: &JudgeOut{Correct: 1}, Metrics: &MetricJudge{RefApplicable: true, RefStrict: true, MachineOK: true}},
		{QID: "q2", Judging: "machine", Judge: &JudgeOut{Correct: 1}, Metrics: &MetricJudge{RefApplicable: true, RefStrict: false, MachineOK: false}},
		{QID: "q3", Judging: "machine", Judge: &JudgeOut{Correct: 1}, Metrics: &MetricJudge{RefApplicable: true, RefStrict: true, MachineOK: true}},
		// judge 不可判 → 不进 machine 分母
		{QID: "q4", Judging: "machine", Judge: &JudgeOut{Error: JudgeParseFailed}, Metrics: &MetricJudge{RefApplicable: true, RefStrict: true}},
		// rubric 题（无 ref 口径）→ 不进 machine 分母
		{QID: "q5", Judging: "rubric", Judge: &JudgeOut{Correct: 1}, Metrics: &MetricJudge{}},
	}
	s := Summarize(rs)
	if s.MachineTotal != 3 {
		t.Errorf("machine 分母=%d want 3", s.MachineTotal)
	}
	if s.MachineCorrect != 2 {
		t.Errorf("machine 正确=%d want 2", s.MachineCorrect)
	}
	if s.MachineAccuracy < 0.66 || s.MachineAccuracy > 0.67 {
		t.Errorf("machine 正确率=%v want ~0.667", s.MachineAccuracy)
	}
	// judge 口径：只统计可判行（q1,q2,q3,q5；q4 解析失败被剔除）
	if s.JudgeTotal != 4 || s.JudgeCorrect != 4 {
		t.Errorf("judge 分母=%d 正确=%d want 4/4", s.JudgeTotal, s.JudgeCorrect)
	}
	if s.JudgeError != 1 || s.JudgeUnjudgeable != 1 {
		t.Errorf("judge 不可判=%d（错误 %d）want 1", s.JudgeUnjudgeable, s.JudgeError)
	}
}

// F2/F16：judge 不可判（解析失败/缺判）单列披露，不污染正确率。
func TestSummarizeJudgeUnjudgeable(t *testing.T) {
	rs := []Result{
		{QID: "q1", Judge: &JudgeOut{Correct: 1}},
		{QID: "q2", Judge: &JudgeOut{Error: JudgeParseFailed}},
		{QID: "q3", Judge: nil},
	}
	s := Summarize(rs)
	if s.JudgeTotal != 1 || s.JudgeCorrect != 1 {
		t.Errorf("judge 分母=%d 正确=%d want 1/1", s.JudgeTotal, s.JudgeCorrect)
	}
	if s.JudgeError != 1 || s.JudgeMissing != 1 || s.JudgeUnjudgeable != 2 {
		t.Errorf("不可判统计 error=%d missing=%d total=%d want 1/1/2", s.JudgeError, s.JudgeMissing, s.JudgeUnjudgeable)
	}
	if s.JudgeAccuracy != 1 {
		t.Errorf("剔除不可判后正确率=%v want 1", s.JudgeAccuracy)
	}
}

// F11：证据集外域占比（credit 降权外域 ≠ 证据集收敛到问题域）。
func TestSummarizeEvidenceOutDomain(t *testing.T) {
	rs := []Result{
		{QID: "q1", Domains: []string{"confluence"},
			EvidenceRefs: []string{"confluence/a.md#x~0", "github/b.md#x~0", "confluence/c.md#x~0"}},
		{QID: "q2", Domains: nil, EvidenceRefs: []string{"github/d.md#x~0"}},
	}
	s := Summarize(rs)
	if s.EvidenceTotal != 3 {
		t.Errorf("证据分母=%d want 3", s.EvidenceTotal)
	}
	if s.EvidenceOutDomain != 1 {
		t.Errorf("外域证据=%d want 1", s.EvidenceOutDomain)
	}
	if s.EvidenceOutRatio < 0.33 || s.EvidenceOutRatio > 0.34 {
		t.Errorf("外域占比=%v want ~0.333", s.EvidenceOutRatio)
	}
	if s.EvidenceNA != 1 {
		t.Errorf("不适用证据=%d want 1", s.EvidenceNA)
	}
}

func TestSummarizeSkipsErroredRowsForEscalation(t *testing.T) {
	rs := []Result{
		{QID: "ok", Action: "A0", Metrics: &MetricJudge{EscalationOK: true}},
		{QID: "truncated", Action: "A0", Error: "llm: output truncated (finish_reason=length)",
			Metrics: &MetricJudge{EscalationOK: true, BidirError: "should_ask_didnt"}},
	}
	s := Summarize(rs)
	if s.EscalationTotal != 1 || s.EscalationOK != 1 || s.EscalationPrecision != 1 {
		t.Fatalf("errored row polluted escalation: %+v", s)
	}
	if s.ShouldAskDidnt != 0 || s.ShouldntAskDid != 0 {
		t.Fatalf("errored row polluted bidirectional errors: %+v", s)
	}
}
