// Package credit 逐字实现 BUILD-CONTRACT §5 的信用公式与触发表（策略=客户端）。
//
//	credit(e) = clip(0.30·fresh + 0.30·auth + 0.25·scope_fit + 0.15·anchor − 0.30·conflict, 0, 1)
//	answer_credit = attribution_gate × (0.4·max + 0.4·mean + 0.2·min(1,n/3)) − 0.3·conflict_flag
//	fuse(e) = 0.60·norm(sim) + 0.40·credit(e)      # sim 不进 credit（正交铁律）
//
// 权重/档位全部来自 config（单一入口），此处只放公式骨架。
package credit

import (
	"fmt"
	"math"

	"github.com/Yorha9e/qaq-agent/internal/config"
)

// Signal 是一条证据的归一化信号（调用方用 internal/signals 从元数据映射而来）。
type Signal struct {
	Fresh    float64 // 时效
	Auth     float64 // 来源权威
	ScopeFit float64 // 范围贴合
	Anchor   float64 // 锚点完整
	Conflict float64 // 冲突惩罚（0/1）
}

// Calculator 持有信用系统全部可调参数（公式系数）。
type Calculator struct {
	WFresh, WAuth, WScope, WAnchor        float64
	PenaltyConflict                       float64
	AlphaSim, BetaCredit                  float64
	BandAnswer, BandCaveat, BandClarify   float64
	AnswerWMax, AnswerWMean, AnswerWCount float64
	AnswerPenaltyConflict                 float64
}

// NewCalculator 从 config 构建（默认值兜底）。
func NewCalculator(cfg *config.Config) *Calculator {
	c := &Calculator{}
	if cfg != nil {
		c.WFresh = cfg.Credit.Weights.Fresh
		c.WAuth = cfg.Credit.Weights.Auth
		c.WScope = cfg.Credit.Weights.Scope
		c.WAnchor = cfg.Credit.Weights.Anchor
		c.PenaltyConflict = cfg.Credit.Penalty.Conflict
		c.AlphaSim = cfg.Credit.Fusion.AlphaSim
		c.BetaCredit = cfg.Credit.Fusion.BetaCredit
		c.BandAnswer = cfg.Credit.Bands.Answer
		c.BandCaveat = cfg.Credit.Bands.Caveat
		c.BandClarify = cfg.Credit.Bands.Clarify
		c.AnswerWMax = cfg.Credit.Answer.WMax
		c.AnswerWMean = cfg.Credit.Answer.WMean
		c.AnswerWCount = cfg.Credit.Answer.WCount
		c.AnswerPenaltyConflict = cfg.Credit.Penalty.AnswerConflict
	}
	c.withDefaults()
	return c
}

func (c *Calculator) withDefaults() {
	if c.WFresh == 0 {
		c.WFresh = 0.30
	}
	if c.WAuth == 0 {
		c.WAuth = 0.30
	}
	if c.WScope == 0 {
		c.WScope = 0.25
	}
	if c.WAnchor == 0 {
		c.WAnchor = 0.15
	}
	if c.PenaltyConflict == 0 {
		c.PenaltyConflict = 0.30
	}
	if c.AlphaSim == 0 {
		c.AlphaSim = 0.60
	}
	if c.BetaCredit == 0 {
		c.BetaCredit = 0.40
	}
	if c.BandAnswer == 0 {
		c.BandAnswer = 0.75
	}
	if c.BandCaveat == 0 {
		c.BandCaveat = 0.50
	}
	if c.BandClarify == 0 {
		c.BandClarify = 0.30
	}
	if c.AnswerWMax == 0 {
		c.AnswerWMax = 0.40
	}
	if c.AnswerWMean == 0 {
		c.AnswerWMean = 0.40
	}
	if c.AnswerWCount == 0 {
		c.AnswerWCount = 0.20
	}
	if c.AnswerPenaltyConflict == 0 {
		c.AnswerPenaltyConflict = 0.30
	}
}

func clip(x, lo, hi float64) float64 {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}

// Evidence 证据级信用：clip(Σ wᵢ·signalᵢ − penalty·conflict, 0, 1)。
func (c *Calculator) Evidence(s Signal) float64 {
	raw := c.WFresh*s.Fresh + c.WAuth*s.Auth + c.WScope*s.ScopeFit + c.WAnchor*s.Anchor -
		c.PenaltyConflict*s.Conflict
	return clip(raw, 0, 1)
}

// Answer 答案级信用：gate × (w_max·max + w_mean·mean + w_count·min(1,n/3)) − penalty·conflict_flag。
// n = len(credits)（去重折叠后独立证据数）；不 clip（负分交由触发表<0.3→A4，冲突另走硬触发 A3）。
func (c *Calculator) Answer(gate int, credits []float64, conflictFlag bool) float64 {
	n := len(credits)
	if n == 0 {
		// 零证据：聚合项记 0，仅留冲突惩罚项
		if conflictFlag {
			return -c.AnswerPenaltyConflict
		}
		return 0
	}
	maxC := credits[0]
	sum := 0.0
	for _, x := range credits {
		if x > maxC {
			maxC = x
		}
		sum += x
	}
	mean := sum / float64(n)
	countTerm := math.Min(1.0, float64(n)/3.0)
	agg := c.AnswerWMax*maxC + c.AnswerWMean*mean + c.AnswerWCount*countTerm
	out := float64(gate) * agg
	if conflictFlag {
		out -= c.AnswerPenaltyConflict
	}
	return out
}

// NormalizeSims 对候选池的原始余弦做 min-max 归一化到 [0,1]；
// 退化（全相等/空）返回 0.5（次序交予 credit）。
func NormalizeSims(sims []float64) []float64 {
	if len(sims) == 0 {
		return nil
	}
	min, max := sims[0], sims[0]
	for _, s := range sims[1:] {
		if s < min {
			min = s
		}
		if s > max {
			max = s
		}
	}
	out := make([]float64, len(sims))
	if max-min < 1e-12 {
		for i := range out {
			out[i] = 0.5
		}
		return out
	}
	for i, s := range sims {
		out[i] = (s - min) / (max - min)
	}
	return out
}

// Fuse 融合分：alpha·norm(sim) + beta·credit。
func (c *Calculator) Fuse(normSim, evCredit float64) float64 {
	return c.AlphaSim*normSim + c.BetaCredit*evCredit
}

// 动作常量。
const (
	ActionA0 = "A0" // 直接作答
	ActionA1 = "A1" // 带保留作答 + 补检索一轮
	ActionA2 = "A2" // 目标式澄清
	ActionA3 = "A3" // 冲突卡片
	ActionA4 = "A4" // fail-closed + GAP
)

// Decision 是触发表判定结果。
type Decision struct {
	Action string
	Reason string
	// LowestSignal 供 A2 分支选择（fresh/auth/scope/anchor/evidence）。
	LowestSignal string
}

// Trigger 触发表：硬触发优先，再分档。
//
//	gate=0 → A2 归属澄清（不进检索）
//	未消解冲突 → A3 双面呈现
//	零证据 → A4
//	answer_credit ≥0.75→A0；[0.5,0.75)→A1；[0.3,0.5)→A2；<0.3→A4
func (c *Calculator) Trigger(gate int, answerCredit float64, conflictFlag bool, numEvidence int) Decision {
	if gate == 0 {
		return Decision{Action: ActionA2, Reason: "attribution_gate=0：归属未确认，先澄清项目"}
	}
	if conflictFlag {
		return Decision{Action: ActionA3, Reason: "引用证据间存在未消解冲突：双面呈现求确认"}
	}
	if numEvidence == 0 || answerCredit < c.BandClarify {
		return Decision{Action: ActionA4, Reason: fmt.Sprintf("零合格证据或 answer_credit=%.3f<%.2f：fail-closed", answerCredit, c.BandClarify)}
	}
	switch {
	case answerCredit >= c.BandAnswer:
		return Decision{Action: ActionA0, Reason: fmt.Sprintf("answer_credit=%.3f≥%.2f：直接作答", answerCredit, c.BandAnswer)}
	case answerCredit >= c.BandCaveat:
		return Decision{Action: ActionA1, Reason: fmt.Sprintf("answer_credit=%.3f∈[%.2f,%.2f)：带保留+补检索", answerCredit, c.BandCaveat, c.BandAnswer)}
	default:
		return Decision{Action: ActionA2, Reason: fmt.Sprintf("answer_credit=%.3f∈[%.2f,%.2f)：目标式澄清", answerCredit, c.BandClarify, c.BandCaveat)}
	}
}

// LowestSignal 返回证据池中均值最低的信号维度（供 A2 定向澄清）。
func LowestSignal(sigs []Signal) string {
	if len(sigs) == 0 {
		return "evidence"
	}
	dims := []struct {
		name string
		get  func(Signal) float64
	}{
		{"fresh", func(s Signal) float64 { return s.Fresh }},
		{"auth", func(s Signal) float64 { return s.Auth }},
		{"scope", func(s Signal) float64 { return s.ScopeFit }},
		{"anchor", func(s Signal) float64 { return s.Anchor }},
	}
	lowest := ""
	lowestVal := 2.0
	for _, d := range dims {
		sum := 0.0
		for _, s := range sigs {
			sum += d.get(s)
		}
		avg := sum / float64(len(sigs))
		if avg < lowestVal {
			lowestVal = avg
			lowest = d.name
		}
	}
	return lowest
}
