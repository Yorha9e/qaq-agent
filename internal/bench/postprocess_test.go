package bench

import (
	"math"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/credit"
)

func TestBandsRoute(t *testing.T) {
	b := Bands{Answer: 0.75, Caveat: 0.50, Clarify: 0.30}
	cases := []struct {
		ac   float64
		want string
	}{
		{0.9, "A0"}, {0.75, "A0"},
		{0.6, "A1"}, {0.50, "A1"},
		{0.4, "A2"}, {0.30, "A2"},
		{0.29, "A4"}, {0.0, "A4"},
	}
	for _, c := range cases {
		if got := b.Route(c.ac); got != c.want {
			t.Errorf("Route(%.2f)=%s want %s", c.ac, got, c.want)
		}
	}
}

func TestOutcomeCostModel(t *testing.T) {
	c := DefaultCosts()
	// 作答且对 → 0
	if ok, cost := outcome(PostRow{ShouldAnswer: true, AnsOK: true}, "A0", c); !ok || cost != 0 {
		t.Errorf("answered correct: ok=%v cost=%v", ok, cost)
	}
	// 答了可答题但错 → wrong_project
	if _, cost := outcome(PostRow{ShouldAnswer: true, AnsOK: false}, "A0", c); cost != c.WrongProject {
		t.Errorf("answered wrong answerable: cost=%v want %v", cost, c.WrongProject)
	}
	// 答了不该答的题 → fabricated
	if _, cost := outcome(PostRow{ShouldAnswer: false, AnsOK: false}, "A0", c); cost != c.Fabricated {
		t.Errorf("answered unanswerable: cost=%v want %v", cost, c.Fabricated)
	}
	// 正确弃答 → correct_abstain
	if ok, cost := outcome(PostRow{ShouldAnswer: false}, "A4", c); !ok || cost != c.CorrectAbstain {
		t.Errorf("correct abstain: ok=%v cost=%v", ok, cost)
	}
	// 可答题却弃答 → ask_extra（漏答轻罚）
	if ok, cost := outcome(PostRow{ShouldAnswer: true, AnsOK: true}, "A4", c); ok || cost != c.AskExtra {
		t.Errorf("over-abstain: ok=%v cost=%v want ok=false cost=%v", ok, cost, c.AskExtra)
	}
}

func TestScanBandsDivergence(t *testing.T) {
	// 构造：低 ac 的可答对题 + 稍高 ac 的不可答题 → 准确率最优(激进)≠成本最优(保守)。
	rows := []PostRow{
		{QID: "r1", AC: 0.40, ShouldAnswer: true, AnsOK: true},
		{QID: "r2", AC: 0.45, ShouldAnswer: true, AnsOK: true},
		{QID: "r3", AC: 0.50, ShouldAnswer: false, AnsOK: false},
		{QID: "r4", AC: 0.90, ShouldAnswer: true, AnsOK: true},
		{QID: "r5", AC: 0.10, ShouldAnswer: false, AnsOK: false},
	}
	scan := ScanBands(rows, DefaultCosts())
	if !scan.Divergence {
		t.Fatalf("应存在分歧点")
	}
	if math.Abs(scan.AccuracyOpt.Accuracy-0.8) > 1e-9 {
		t.Errorf("准确率最优 accuracy=%v want 0.8", scan.AccuracyOpt.Accuracy)
	}
	if math.Abs(scan.CostOpt.CostSum-2.4) > 1e-9 {
		t.Errorf("成本最优 cost_sum=%v want 2.4", scan.CostOpt.CostSum)
	}
	// 准确率最优的 answer_band 应低于成本最优（激进 vs 保守）
	if !(scan.AccuracyOpt.Answer < scan.CostOpt.Answer) {
		t.Errorf("准确率最优(answer=%.2f) 应比成本最优(answer=%.2f) 更激进", scan.AccuracyOpt.Answer, scan.CostOpt.Answer)
	}
}

func TestScanBandsNoDivergence(t *testing.T) {
	// 完美可分：高 ac 全可答对，低 ac 全不可答 → 两目标收敛。
	rows := []PostRow{
		{AC: 0.9, ShouldAnswer: true, AnsOK: true},
		{AC: 0.85, ShouldAnswer: true, AnsOK: true},
		{AC: 0.2, ShouldAnswer: false, AnsOK: false},
		{AC: 0.1, ShouldAnswer: false, AnsOK: false},
	}
	scan := ScanBands(rows, DefaultCosts())
	if math.Abs(scan.AccuracyOpt.Accuracy-1.0) > 1e-9 {
		t.Errorf("完美可分 accuracy=%v want 1.0", scan.AccuracyOpt.Accuracy)
	}
	if scan.AccuracyOpt.Answer < 0.40 || scan.AccuracyOpt.Answer > 0.85 {
		t.Errorf("answer_band=%v 应在 [0.40,0.85]（网格最小 answer 需有 caveat/clarify 在其下=0.40）", scan.AccuracyOpt.Answer)
	}
}

func TestRecomputeAC(t *testing.T) {
	calc := credit.NewCalculator(nil) // 默认权重
	sig := &Signals{
		Gate: 1, ConflictFlag: false,
		Evidence: []EvidenceSignal{
			{SourceRef: "a#0", Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1, Conflict: 0},
			{SourceRef: "b#0", Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1, Conflict: 0},
		},
	}
	base := recomputeAC(calc, sig, "")
	if math.Abs(base-0.93333) > 1e-3 {
		t.Errorf("baseline AC=%v want ~0.9333", base)
	}
	noFresh := recomputeAC(calc, sig, "fresh")
	if math.Abs(noFresh-0.69333) > 1e-3 {
		t.Errorf("zero fresh AC=%v want ~0.6933", noFresh)
	}
	if !(noFresh < base) {
		t.Errorf("置零 fresh 应降低 AC")
	}
	// 同 source_ref 去重（supersede 两版同锚点，只留首个计入 n）
	sigDup := &Signals{Gate: 1, Evidence: []EvidenceSignal{
		{SourceRef: "a#0", Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1},
		{SourceRef: "a#0", Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1},
	}}
	// 去重后 n=1：countTerm=min(1,1/3)=0.3333
	dup := recomputeAC(calc, sigDup, "")
	if math.Abs(dup-(0.4+0.4+0.2*0.33333)) > 1e-3 {
		t.Errorf("dedup AC=%v want ~0.8667", dup)
	}
}

func TestScanSensitivity(t *testing.T) {
	rows := []PostRow{
		{AC: 0.9, ShouldAnswer: true, AnsOK: true},
		{AC: 0.4, ShouldAnswer: true, AnsOK: false}, // 答错可答题
		{AC: 0.2, ShouldAnswer: false},
	}
	pts := ScanSensitivity(rows, DefaultCosts(), []float64{0.5, 1.0, 2.0})
	if len(pts) != 3 {
		t.Fatalf("sens points=%d want 3", len(pts))
	}
	// 成本放大应使成本最优更保守（answer_band 不低于小比例时）
	for _, p := range pts {
		if p.CostOpt.CostSum < 0 {
			t.Errorf("cost 不应为负")
		}
	}
}

func TestRenormalize(t *testing.T) {
	// 增量 d 加到 i，从其余按比例扣除，保持和=1、非负（模拟 Calibrate 的调用：先加后归一）。
	cand := []float64{0.30, 0.30, 0.25, 0.15}
	d := 0.10
	cand[0] += d
	if !renormalize(cand, 0, d) {
		t.Fatalf("renormalize 应可行")
	}
	sum := cand[0] + cand[1] + cand[2] + cand[3]
	if math.Abs(sum-1.0) > 1e-9 {
		t.Errorf("和=%v want 1.0", sum)
	}
	for _, w := range cand {
		if w < -1e-9 {
			t.Errorf("权重为负: %v", cand)
		}
	}
	// 增量超过其余总量 → 不可行
	big := []float64{0.30, 0.30, 0.25, 0.15}
	big[0] += 5.0
	if renormalize(big, 0, 5.0) {
		t.Errorf("过大增量应不可行")
	}
}

func TestCalibrateConverges(t *testing.T) {
	calc := credit.NewCalculator(nil)
	base := []float64{0.30, 0.30, 0.25, 0.15}
	// 构造信号：fresh 高的题更可能答对（校准应提高 fresh 权重）。
	mkRow := func(fresh float64, ansOK, should bool) PostRow {
		return PostRow{
			ShouldAnswer: should, AnsOK: ansOK,
			Signals: &Signals{Gate: 1, Evidence: []EvidenceSignal{
				{SourceRef: "x#0", Fresh: fresh, Auth: 0.5, ScopeFit: 0.5, Anchor: 0.5},
			}},
		}
	}
	rows := []PostRow{
		mkRow(1.0, true, true),
		mkRow(0.9, true, true),
		mkRow(0.2, false, false),
		mkRow(0.1, false, false),
	}
	res := Calibrate(rows, calc, base, DefaultCosts())
	// 校准后目标不应低于基准
	if res.BestObjective < res.BaseObjective-1e-9 {
		t.Errorf("校准后退化: base=%v best=%v", res.BaseObjective, res.BestObjective)
	}
	// 最优权重非负、和=1
	sum := 0.0
	for _, w := range res.BestWeights {
		if w < -1e-9 {
			t.Errorf("负权重: %v", res.BestWeights)
		}
		sum += w
	}
	if math.Abs(sum-1.0) > 1e-6 {
		t.Errorf("权重和=%v want 1.0", sum)
	}
}

func TestBuildPostRows(t *testing.T) {
	rs := []Result{
		{QID: "a", AnswerCredit: 0.8, ExpectAction: "A0", Action: "A0", Judge: &JudgeOut{Correct: 1}},
		{QID: "b", AnswerCredit: 0.3, ExpectAction: "A4", Action: "A4"},
	}
	rows := BuildPostRows(rs)
	if len(rows) != 2 {
		t.Fatalf("rows=%d", len(rows))
	}
	if !rows[0].ShouldAnswer || !rows[0].AnsOK {
		t.Errorf("row a 解析错: %+v", rows[0])
	}
	if rows[1].ShouldAnswer || rows[1].AnsOK {
		t.Errorf("row b 解析错: %+v", rows[1])
	}
}

// F2：judge 解析失败的行不算「答对」（AnsOK 需 judge 可判）。
func TestBuildPostRowsJudgeError(t *testing.T) {
	rs := []Result{
		{QID: "a", ExpectAction: "A0", Action: "A0", Judge: &JudgeOut{Error: JudgeParseFailed}},
	}
	rows := BuildPostRows(rs)
	if rows[0].AnsOK {
		t.Errorf("judge 不可判的行不应算答对")
	}
}

// F8：事故成本分项 + 「全弃答」退化解标记。
func TestBandCostBreakdown(t *testing.T) {
	c := DefaultCosts()
	rows := []PostRow{
		{AC: 0.90, ShouldAnswer: true, AnsOK: false},  // 答错可答题 → wrong_project
		{AC: 0.85, ShouldAnswer: false, AnsOK: false}, // 不该答却答了 → fabricated
		{AC: 0.10, ShouldAnswer: true, AnsOK: true},   // 可答题却弃答 → ask_extra
	}
	p := evalBands(rows, Bands{Answer: 0.75, Caveat: 0.50, Clarify: 0.30}, c)
	if p.CostWrongProject != 1 || p.CostFabricated != 1 || p.CostAskExtra != 1 {
		t.Errorf("成本分项 wrong=%d fab=%d ask=%d want 1/1/1",
			p.CostWrongProject, p.CostFabricated, p.CostAskExtra)
	}
	if p.CostCorrectAbstain != 0 {
		t.Errorf("correct_abstain 应为 0，实际 %d", p.CostCorrectAbstain)
	}
	// 全弃答的 bands → 退化解标记
	allAbstain := evalBands(rows, Bands{Answer: 0.99, Caveat: 0.98, Clarify: 0.97}, c)
	if !allAbstain.DegenerateAllAbstain {
		t.Errorf("0 条作答应标记为全弃答退化解")
	}
}

// F18：校准结果须带输入分集/行数与目标口径说明。
func TestCalibrateDeclaresScope(t *testing.T) {
	calc := credit.NewCalculator(nil)
	res := Calibrate([]PostRow{{AC: 0.9, ShouldAnswer: true, AnsOK: true}}, calc,
		[]float64{0.30, 0.30, 0.25, 0.15}, DefaultCosts())
	if res.Rows != 1 {
		t.Errorf("校准行数=%d want 1", res.Rows)
	}
	if res.ObjectiveNote == "" {
		t.Errorf("校准结果应声明目标口径")
	}
}
