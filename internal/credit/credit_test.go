package credit

import (
	"math"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
)

func stdCalc() *Calculator {
	return NewCalculator(&config.Config{})
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestEvidenceFormula(t *testing.T) {
	c := stdCalc()
	// 全优：0.30·1 + 0.30·1 + 0.25·1 + 0.15·1 = 1.00
	if got := c.Evidence(Signal{Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1}); !approx(got, 1.0) {
		t.Fatalf("全优 credit 期望 1.0，得 %.4f", got)
	}
	// 冲突惩罚：1.0 − 0.30 = 0.70
	if got := c.Evidence(Signal{Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1, Conflict: 1}); !approx(got, 0.70) {
		t.Fatalf("冲突 credit 期望 0.70，得 %.4f", got)
	}
	// 具体值：fresh=0.6, auth=0.9, scope=1, anchor=1 → 0.18+0.27+0.25+0.15 = 0.85
	if got := c.Evidence(Signal{Fresh: 0.6, Auth: 0.9, ScopeFit: 1, Anchor: 1}); !approx(got, 0.85) {
		t.Fatalf("期望 0.85，得 %.4f", got)
	}
	// 历史结论+群聊+邻域+漂移：0.30·0.25+0.30·0.5+0.25·0.4+0.15·0.6 = 0.075+0.15+0.10+0.09 = 0.415
	if got := c.Evidence(Signal{Fresh: 0.25, Auth: 0.5, ScopeFit: 0.4, Anchor: 0.6}); !approx(got, 0.415) {
		t.Fatalf("期望 0.415，得 %.4f", got)
	}
	// clip 下界：大冲突惩罚 → 0
	if got := c.Evidence(Signal{Fresh: 0, Auth: 0, ScopeFit: 0, Anchor: 0, Conflict: 1}); got != 0 {
		t.Fatalf("期望 clip 到 0，得 %.4f", got)
	}
}

func TestAnswerFormula(t *testing.T) {
	c := stdCalc()
	// gate=1, credits=[1,1,1], n=3 → 0.4·1+0.4·1+0.2·1 = 1.0
	if got := c.Answer(1, []float64{1, 1, 1}, false); !approx(got, 1.0) {
		t.Fatalf("期望 1.0，得 %.4f", got)
	}
	// gate=0 → 0
	if got := c.Answer(0, []float64{1, 1, 1}, false); got != 0 {
		t.Fatalf("gate=0 期望 0，得 %.4f", got)
	}
	// gate=1, credits=[0.5], n=1 → 0.4·0.5+0.4·0.5+0.2·(1/3) = 0.4666...
	want := 0.4*0.5 + 0.4*0.5 + 0.2*(1.0/3.0)
	if got := c.Answer(1, []float64{0.5}, false); !approx(got, want) {
		t.Fatalf("期望 %.4f，得 %.4f", want, got)
	}
	// conflict_flag → 减 0.3
	if got := c.Answer(1, []float64{1, 1, 1}, true); !approx(got, 0.7) {
		t.Fatalf("冲突 flag 期望 0.7，得 %.4f", got)
	}
	// 零证据 → 0
	if got := c.Answer(1, nil, false); got != 0 {
		t.Fatalf("零证据期望 0，得 %.4f", got)
	}
}

func TestFuseAndNormalize(t *testing.T) {
	c := stdCalc()
	// fuse = 0.6·norm + 0.4·credit
	if got := c.Fuse(0.5, 0.8); !approx(got, 0.6*0.5+0.4*0.8) {
		t.Fatalf("fuse 错: %.4f", got)
	}
	// min-max 归一化
	n := NormalizeSims([]float64{0.2, 0.5, 0.8})
	if !approx(n[0], 0) || !approx(n[1], 0.5) || !approx(n[2], 1) {
		t.Fatalf("归一化错: %v", n)
	}
	// 退化（全相等）→ 0.5
	d := NormalizeSims([]float64{0.7, 0.7, 0.7})
	for _, v := range d {
		if !approx(v, 0.5) {
			t.Fatalf("退化归一化应 0.5，得 %v", d)
		}
	}
}

func TestTriggerBands(t *testing.T) {
	c := stdCalc()
	cases := []struct {
		gate     int
		ac       float64
		conflict bool
		n        int
		want     string
	}{
		{0, 0.9, false, 3, ActionA2},  // gate=0 → A2 归属澄清
		{1, 0.9, true, 3, ActionA3},   // 未消解冲突 → A3（硬触发优先）
		{1, 0.9, false, 0, ActionA4},  // 零证据 → A4
		{1, 0.80, false, 3, ActionA0}, // ≥0.75 → A0
		{1, 0.75, false, 3, ActionA0}, // 边界 0.75 → A0
		{1, 0.60, false, 3, ActionA1}, // [0.5,0.75) → A1
		{1, 0.50, false, 3, ActionA1}, // 边界 0.5 → A1
		{1, 0.40, false, 2, ActionA2}, // [0.3,0.5) → A2
		{1, 0.30, false, 2, ActionA2}, // 边界 0.3 → A2
		{1, 0.20, false, 2, ActionA4}, // <0.3 → A4
	}
	for i, tc := range cases {
		got := c.Trigger(tc.gate, tc.ac, tc.conflict, tc.n).Action
		if got != tc.want {
			t.Errorf("case %d: gate=%d ac=%.2f conflict=%v n=%d 期望 %s，得 %s", i, tc.gate, tc.ac, tc.conflict, tc.n, tc.want, got)
		}
	}
}

func TestLowestSignal(t *testing.T) {
	sigs := []Signal{
		{Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 1},
		{Fresh: 1, Auth: 1, ScopeFit: 1, Anchor: 0.2}, // anchor 最低
	}
	if got := LowestSignal(sigs); got != "anchor" {
		t.Fatalf("期望 anchor，得 %s", got)
	}
}
