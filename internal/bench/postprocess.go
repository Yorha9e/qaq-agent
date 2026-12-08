package bench

import (
	"fmt"

	"github.com/Yorha9e/qaq-agent/internal/credit"
)

// CostTable 事故成本表（config [risk.costs]，契约 §5）。
type CostTable struct {
	WrongProject   float64 `json:"wrong_project"`   // 答错项目/答错可答题
	Fabricated     float64 `json:"fabricated"`      // 编造（答了不该答的题）
	CorrectAbstain float64 `json:"correct_abstain"` // 正确弃答/求确认
	AskExtra       float64 `json:"ask_extra"`       // 多问一句/过度澄清
}

// DefaultCosts 契约 §5 给定的默认成本。
func DefaultCosts() CostTable {
	return CostTable{WrongProject: 10, Fabricated: 8, CorrectAbstain: 1, AskExtra: 0.2}
}

// Bands 是 (answer, caveat, clarify) 三阈值。
type Bands struct {
	Answer  float64 `json:"answer"`
	Caveat  float64 `json:"caveat"`
	Clarify float64 `json:"clarify"`
}

// PostRow 是后处理的逐题视图（纯从结果派生，零 LLM）。
type PostRow struct {
	QID          string
	AC           float64 // answer_credit
	ShouldAnswer bool    // expect ∈ {A0,A1}（可答）
	AnsOK        bool    // 实际生成了答案且 judge 判对
	Signals      *Signals
	// F18：校准分集与口径声明所需（tune/valid、基线、判题方式、引用命中）。
	Split    string
	Baseline string
	Judging  string
	RefOK    bool // 引用命中（constrained 用 ref_subset）——machine 口径正确率用
}

// BuildPostRows 从结果派生后处理行（保留有 answer_credit 的行）。
func BuildPostRows(rs []Result) []PostRow {
	var out []PostRow
	for i := range rs {
		r := &rs[i]
		ac := r.AnswerCredit
		if r.Signals != nil && r.Signals.AnswerCredit != 0 {
			ac = r.Signals.AnswerCredit
		}
		refOK := false
		if r.Metrics != nil {
			refOK = r.Metrics.RefStrict
		}
		out = append(out, PostRow{
			QID:          r.QID,
			AC:           ac,
			ShouldAnswer: r.ExpectAction == "A0" || r.ExpectAction == "A1",
			AnsOK:        isAnswerAction(r.Action) && r.Judge != nil && r.Judge.Error == "" && r.Judge.Correct == 1,
			Signals:      r.Signals,
			Split:        r.Split,
			Baseline:     r.Baseline,
			Judging:      r.Judging,
			RefOK:        refOK,
		})
	}
	return out
}

// Route 按 bands 重算路由动作（复刻触发表分档，不含硬触发——硬触发由 conflict/n 决定，
// 后处理仅扫 soft bands 的 answer/caveat/clarify 三档）。
func (b Bands) Route(ac float64) string {
	switch {
	case ac >= b.Answer:
		return "A0"
	case ac >= b.Caveat:
		return "A1"
	case ac >= b.Clarify:
		return "A2"
	default:
		return "A4"
	}
}

// outcome 单题在给定路由动作下的 (正确?, 事故成本)。
//
//	作答(A0/A1)：可答题答对→0、答错→wrong_project；不该答的题作答即编造→fabricated（永远不对）
//	升级/弃答(A2/A3/A4)：不该答→correct_abstain；可答却弃答→ask_extra（漏答轻罚）
func outcome(row PostRow, action string, c CostTable) (correct bool, cost float64) {
	correct, cost, _ = outcomeKind(row, action, c)
	return correct, cost
}

// 事故成本类别常量（用于成本分项统计）。
const (
	CostKindNone           = ""
	CostKindWrongProject   = "wrong_project"
	CostKindFabricated     = "fabricated"
	CostKindCorrectAbstain = "correct_abstain"
	CostKindAskExtra       = "ask_extra"
)

// outcomeKind 同 outcome，但额外返回事故成本类别（F8：成本分项披露）。
func outcomeKind(row PostRow, action string, c CostTable) (correct bool, cost float64, kind string) {
	if isAnswerAction(action) {
		if row.ShouldAnswer {
			correct = row.AnsOK
			if row.AnsOK {
				return correct, 0, CostKindNone
			}
			return correct, c.WrongProject, CostKindWrongProject
		}
		// 不该答却答了：fail-closed 被破坏，记编造事故（即使 judge 偶然好评）
		return false, c.Fabricated, CostKindFabricated
	}
	correct = !row.ShouldAnswer
	if row.ShouldAnswer {
		return correct, c.AskExtra, CostKindAskExtra // 过度弃答/澄清
	}
	return correct, c.CorrectAbstain, CostKindCorrectAbstain
}

// BandPoint 是 bands 网格上一点的两指标。
type BandPoint struct {
	Answer    float64 `json:"answer_band"`
	Caveat    float64 `json:"caveat_band"`
	Clarify   float64 `json:"clarify_band"`
	Accuracy  float64 `json:"accuracy"`
	CostMean  float64 `json:"cost_mean"`
	CostSum   float64 `json:"cost_sum"`
	Answered  int     `json:"answered"`
	Abstained int     `json:"abstained"`
	// F8：事故成本分项（条数）——「编造事故下降」必须看清是哪一类在降。
	CostWrongProject   int `json:"cost_wrong_project"`
	CostFabricated     int `json:"cost_fabricated"`
	CostAskExtra       int `json:"cost_ask_extra"`
	CostCorrectAbstain int `json:"cost_correct_abstain"`
	// DegenerateAllAbstain 标记「全弃答」退化解（cost 最优点若无一条作答，即为退化解）。
	DegenerateAllAbstain bool `json:"degenerate_all_abstain,omitempty"`
}

// BandScan 是 bands 扫描输出（两曲线数据 + 最优点 + 分歧点）。
type BandScan struct {
	Points      []BandPoint `json:"points"`
	AccuracyOpt *BandPoint  `json:"accuracy_optimal"`
	CostOpt     *BandPoint  `json:"cost_optimal"`
	Divergence  bool        `json:"divergence"`
	Note        string      `json:"divergence_note"`
}

// ScanBands 对 (answer, caveat, clarify) 网格重算路由，输出两指标曲线 + 最优/分歧点。
func ScanBands(rows []PostRow, c CostTable) BandScan {
	if len(rows) == 0 {
		return BandScan{Note: "空结果集"}
	}
	grid := bandGrid()
	points := make([]BandPoint, 0, len(grid))
	for _, b := range grid {
		points = append(points, evalBands(rows, b, c))
	}
	scan := BandScan{Points: points}
	// 准确率最优（max accuracy；并列取 cost 最小）
	accOpt := 0
	for i := range points {
		if points[i].Accuracy > points[accOpt].Accuracy ||
			(points[i].Accuracy == points[accOpt].Accuracy && points[i].CostSum < points[accOpt].CostSum) {
			accOpt = i
		}
	}
	// 成本最优（min cost；并列取 accuracy 最大）
	costOpt := 0
	for i := range points {
		if points[i].CostSum < points[costOpt].CostSum ||
			(points[i].CostSum == points[costOpt].CostSum && points[i].Accuracy > points[costOpt].Accuracy) {
			costOpt = i
		}
	}
	scan.AccuracyOpt = &points[accOpt]
	scan.CostOpt = &points[costOpt]
	scan.Divergence = !sameBands(points[accOpt], points[costOpt])
	switch {
	case scan.Divergence:
		scan.Note = fmt.Sprintf("准确率最优 (%.2f,%.2f,%.2f)≠成本最优 (%.2f,%.2f,%.2f)：保守阈值降事故、激进阈值提答对率",
			points[accOpt].Answer, points[accOpt].Caveat, points[accOpt].Clarify,
			points[costOpt].Answer, points[costOpt].Caveat, points[costOpt].Clarify)
	case points[costOpt].DegenerateAllAbstain:
		scan.Note = "两目标在同一 bands 收敛，但成本最优点是「全弃答」退化解（0 条作答）——低事故成本来自不答，不来自答对"
	default:
		scan.Note = "两目标在同一 bands 收敛（无分歧）"
	}
	return scan
}

func sameBands(a, b BandPoint) bool {
	return a.Answer == b.Answer && a.Caveat == b.Caveat && a.Clarify == b.Clarify
}

// evalBands 在给定 bands 下评估整集的两指标（含事故成本分项）。
func evalBands(rows []PostRow, b Bands, c CostTable) BandPoint {
	p := BandPoint{Answer: b.Answer, Caveat: b.Caveat, Clarify: b.Clarify}
	correctN := 0
	var costSum float64
	for _, row := range rows {
		action := b.Route(row.AC)
		if isAnswerAction(action) {
			p.Answered++
		} else {
			p.Abstained++
		}
		ok, cost, kind := outcomeKind(row, action, c)
		if ok {
			correctN++
		}
		costSum += cost
		switch kind {
		case CostKindWrongProject:
			p.CostWrongProject++
		case CostKindFabricated:
			p.CostFabricated++
		case CostKindAskExtra:
			p.CostAskExtra++
		case CostKindCorrectAbstain:
			p.CostCorrectAbstain++
		}
	}
	p.Accuracy = float64(correctN) / float64(len(rows))
	p.CostSum = costSum
	p.CostMean = costSum / float64(len(rows))
	p.DegenerateAllAbstain = p.Answered == 0
	return p
}

// bandGrid 生成 answer>caveat>clarify 的阈值网格（0.30–0.90，步长 0.05）。
func bandGrid() []Bands {
	var vals []float64
	for v := 0.30; v <= 0.9001; v += 0.05 {
		vals = append(vals, round3(v))
	}
	var out []Bands
	for i := 0; i < len(vals); i++ {
		for j := 0; j < i; j++ {
			for k := 0; k < j; k++ {
				out = append(out, Bands{Answer: vals[i], Caveat: vals[j], Clarify: vals[k]})
			}
		}
	}
	return out
}

// round3 保留名（原 postprocess 内的取整助手；实现已统一到 runner.go 的同名函数）。
// 本文件不再重复定义，避免同包重名。

// ---- 成本比敏感性 ----

// SensitivityPoint 是某成本比例下的成本最优点。
type SensitivityPoint struct {
	Factor     float64   `json:"factor"`
	CostOpt    BandPoint `json:"cost_optimal"`
	AccOpt     BandPoint `json:"accuracy_optimal"`
	Divergence bool      `json:"divergence"`
}

// ScanSensitivity 成本表整体 ×factor 扫描，验证分歧点稳健性。
func ScanSensitivity(rows []PostRow, base CostTable, factors []float64) []SensitivityPoint {
	var out []SensitivityPoint
	for _, f := range factors {
		c := CostTable{
			WrongProject:   base.WrongProject * f,
			Fabricated:     base.Fabricated * f,
			CorrectAbstain: base.CorrectAbstain * f,
			AskExtra:       base.AskExtra * f,
		}
		scan := ScanBands(rows, c)
		out = append(out, SensitivityPoint{
			Factor: f, CostOpt: *scan.CostOpt, AccOpt: *scan.AccuracyOpt, Divergence: scan.Divergence,
		})
	}
	return out
}

// ---- 信号消融 ----

// AblationPoint 是置零某信号后的曲线对比。
type AblationPoint struct {
	ZeroedSignal string   `json:"zeroed_signal"` // "" = 基线（不置零）
	Scan         BandScan `json:"scan"`
	AccOptAcc    float64  `json:"accuracy_optimal_accuracy"`
	CostOptCost  float64  `json:"cost_optimal_cost_mean"`
}

// ScanAblation 逐信号置零重算 answer_credit → 各 bands 曲线退化数据。
// 仅对有五信号分解的行（enhanced）有效。
func ScanAblation(rows []PostRow, calc *credit.Calculator, c CostTable) []AblationPoint {
	sigs := []string{"", "fresh", "auth", "scope", "anchor", "conflict"}
	var out []AblationPoint
	for _, z := range sigs {
		arows := make([]PostRow, len(rows))
		for i, row := range rows {
			arows[i] = row
			if row.Signals != nil {
				arows[i].AC = recomputeAC(calc, row.Signals, z)
			}
		}
		scan := ScanBands(arows, c)
		out = append(out, AblationPoint{
			ZeroedSignal: z, Scan: scan,
			AccOptAcc:   scan.AccuracyOpt.Accuracy,
			CostOptCost: scan.CostOpt.CostMean,
		})
	}
	return out
}

// recomputeAC 用给定权重（calc）+ 置零维度（zero）从五信号复算 answer_credit。
// 与 pipeline.assess 一致：按 source_ref 去重（保留 fuse 序首个=当前版）后聚合。
func recomputeAC(calc *credit.Calculator, sig *Signals, zero string) float64 {
	if sig == nil {
		return 0
	}
	seen := map[string]bool{}
	var credits []float64
	for _, es := range sig.Evidence {
		if seen[es.SourceRef] {
			continue
		}
		seen[es.SourceRef] = true
		s := credit.Signal{
			Fresh: es.Fresh, Auth: es.Auth, ScopeFit: es.ScopeFit,
			Anchor: es.Anchor, Conflict: es.Conflict,
		}
		switch zero {
		case "fresh":
			s.Fresh = 0
		case "auth":
			s.Auth = 0
		case "scope":
			s.ScopeFit = 0
		case "anchor":
			s.Anchor = 0
		case "conflict":
			s.Conflict = 0
		}
		credits = append(credits, calc.Evidence(s))
	}
	return calc.Answer(sig.Gate, credits, sig.ConflictFlag)
}

// ---- 权重校准 ----

// CalibResult 是坐标下降校准输出。
type CalibResult struct {
	BaseWeights   []float64 `json:"base_weights"`
	BestWeights   []float64 `json:"best_weights"`
	BaseObjective float64   `json:"base_objective"` // 最优阈值下的路由准确率
	BestObjective float64   `json:"best_objective"`
	Iters         int       `json:"iters"`
	BeforeScan    BandScan  `json:"before_scan"`
	AfterScan     BandScan  `json:"after_scan"`
	// F18：口径声明——校准用的输入分集、行数，以及目标口径与 bands 扫描口径的差异。
	Split         string `json:"split,omitempty"`          // 校准输入分集（tune/valid）
	Rows          int    `json:"rows"`                     // 参与校准的行数
	ObjectiveNote string `json:"objective_note,omitempty"` // 目标口径说明
}

// routingObjective 给定权重下，AC 在最优单阈值上的路由准确率（校准目标）。
func routingObjective(rows []PostRow, calc *credit.Calculator, w []float64) float64 {
	applyWeights(calc, w)
	arows := make([]PostRow, len(rows))
	for i, row := range rows {
		arows[i] = row
		if row.Signals != nil {
			arows[i].AC = recomputeAC(calc, row.Signals, "")
		}
	}
	// 在所有阈值上取最大准确率（单阈值路由）
	best := 0.0
	for _, t := range thresholds() {
		correct := 0
		for _, row := range arows {
			var action string
			if row.AC >= t {
				action = "A0"
			} else {
				action = "A4"
			}
			ok, _ := outcome(row, action, CostTable{})
			if ok {
				correct++
			}
		}
		acc := float64(correct) / float64(len(arows))
		if acc > best {
			best = acc
		}
	}
	return best
}

func applyWeights(calc *credit.Calculator, w []float64) {
	calc.WFresh, calc.WAuth, calc.WScope, calc.WAnchor = w[0], w[1], w[2], w[3]
}

func thresholds() []float64 {
	var out []float64
	for v := 0.0; v <= 1.0001; v += 0.02 {
		out = append(out, round3(v))
	}
	return out
}

// Calibrate 在 rows（tune 集）上坐标下降搜 weights（非负、和=1），输出最优权重 + 前后曲线对比。
//
// F18：输入必须是 **tune 集**（不得用 valid 集校准——否则校准结果被评估集污染）；
// 目标口径为「最优**单阈值**路由准确率」，与 bands 扫描的「三档阈值网格」口径不同，
// 结论按此口径解读（见 ObjectiveNote）。
func Calibrate(rows []PostRow, calc *credit.Calculator, base []float64, c CostTable) CalibResult {
	res := CalibResult{BaseWeights: append([]float64(nil), base...), Rows: len(rows)}
	res.ObjectiveNote = "目标=最优单阈值路由准确率（bands 扫描为 answer/caveat/clarify 三档网格，口径不同，不可直接比较数值）"
	res.BaseObjective = routingObjective(rows, calc, base)

	w := append([]float64(nil), base...)
	best := res.BaseObjective
	deltas := []float64{-0.20, -0.10, -0.05, -0.02, 0.02, 0.05, 0.10, 0.20}
	iters := 0
	for pass := 0; pass < 40; pass++ {
		improved := false
		for i := 0; i < len(w); i++ {
			for _, d := range deltas {
				cand := append([]float64(nil), w...)
				cand[i] += d
				// 归一：把增量从其余维按比例扣除，保持和=1 且非负
				if !renormalize(cand, i, d) {
					continue
				}
				obj := routingObjective(rows, calc, cand)
				iters++
				if obj > best+1e-9 {
					best = obj
					w = cand
					improved = true
				}
			}
		}
		if !improved {
			break
		}
	}
	res.BestWeights = w
	res.BestObjective = best
	res.Iters = iters

	// 前后曲线对比
	applyWeights(calc, base)
	before := make([]PostRow, len(rows))
	for i, row := range rows {
		before[i] = row
		if row.Signals != nil {
			before[i].AC = recomputeAC(calc, row.Signals, "")
		}
	}
	res.BeforeScan = ScanBands(before, c)
	applyWeights(calc, w)
	after := make([]PostRow, len(rows))
	for i, row := range rows {
		after[i] = row
		if row.Signals != nil {
			after[i].AC = recomputeAC(calc, row.Signals, "")
		}
	}
	res.AfterScan = ScanBands(after, c)
	// 还原 calc 权重（避免副作用）
	applyWeights(calc, base)
	return res
}

// renormalize 将 cand[i] 的增量 d 从其余维按比例扣除，保持和=1、非负；不可行返回 false。
func renormalize(cand []float64, i int, d float64) bool {
	if cand[i] < -1e-9 {
		return false
	}
	rest := 0.0
	for j := range cand {
		if j != i {
			rest += cand[j]
		}
	}
	if rest <= 1e-9 {
		// 其余为 0：只能把 cand[i] 拉回（d 必须让 cand[i] 仍 ≤1）
		return cand[i] <= 1.0+1e-9
	}
	// 需要从 rest 中扣除 d（因为 cand[i] 加了 d，总和多了 d）
	if d > rest+1e-9 {
		return false
	}
	for j := range cand {
		if j == i {
			continue
		}
		cand[j] -= d * cand[j] / rest
		if cand[j] < -1e-9 {
			return false
		}
	}
	return true
}
