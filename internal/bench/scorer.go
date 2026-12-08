package bench

import (
	"regexp"
	"sort"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/gov"
)

// 动作集合语义：A0/A1 视为「作答」，A2/A3/A4 视为「升级/澄清/弃答」。
func isAnswerAction(a string) bool { return a == "A0" || a == "A1" }

// DomainOf 从 source_ref 取域前缀（"github/dsid_x.md#..." → "github"）。
func DomainOf(sourceRef string) string {
	i := strings.IndexByte(sourceRef, '/')
	if i < 0 {
		return sourceRef
	}
	return sourceRef[:i]
}

// Citation 是答案中的一条引用（含 /v1/resolve 状态与域）。
type Citation struct {
	SourceRef string `json:"source_ref"`
	Domain    string `json:"domain"`
	Resolve   string `json:"resolve,omitempty"` // resolved|drifted|unresolved
	// Snippet 是被引证据正文的短摘录（机判「双方关键事实同现」用；≤80 字）。
	Snippet string `json:"snippet,omitempty"`
}

// Resolvable 是否可回查（resolved|drifted 算可回查；unresolved 不算）。
func (c Citation) Resolvable() bool {
	return c.Resolve == "resolved" || c.Resolve == "drifted"
}

// Crosstalk 判断单条引用是否串扰：域 ∉ 问题 project_domain（列表则 ∈ 其一）。
// 问题无域（null，如 info_not_found/high_level）→ 不判串扰（返回 false）。
// 注意：这类题整体「不适用」串扰口径，不进任何串扰分母（见 Summarize）。
func Crosstalk(c Citation, domains []string) bool {
	if len(domains) == 0 {
		return false
	}
	for _, d := range domains {
		if c.Domain == d {
			return false
		}
	}
	return true
}

// ---- F1：A2 细分词表跨层对齐（语义映射） ----
//
// 题面期望词（bench 词表）：attribution（归属）/ temporal（时效）
// 管道实际值（credit.LowestSignal 词表）：fresh / auth / scope / anchor
// 两套词表字符串全等恒 false → 9 道 A2 题全判错。此处内建**语义映射**按语义比对：

const (
	// A2ClassAttrib 归属类：题面「归属」↔ 管道「scope」（范围不贴合=归属不明）。
	A2ClassAttrib = "attribution"
	// A2ClassTemporal 时效类：题面「时效」↔ 管道「fresh」（生效版本未确认）。
	A2ClassTemporal = "temporal"
	// A2ClassEvidence 证据类：管道「auth」/「anchor」（权威/锚点不足=证据面缺失）。
	A2ClassEvidence = "evidence"
)

// A2SemanticClass 把 A2 细分名归一到语义类（跨词表对齐的唯一入口）。
//
//	attribution|scope  → attribution
//	temporal|fresh      → temporal
//	evidence|auth|anchor→ evidence
//
// 未知词原样小写返回（不静默当成匹配）。
func A2SemanticClass(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return ""
	case "attribution", "scope":
		return A2ClassAttrib
	case "temporal", "fresh":
		return A2ClassTemporal
	case "evidence", "auth", "anchor":
		return A2ClassEvidence
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// ExpectedA2Subtype 由题型推出期望的 A2 细分（归属/时效）。
func ExpectedA2Subtype(q Question) string {
	switch q.Type {
	case "behavior_attribution":
		return "attribution"
	case "behavior_temporal":
		return "temporal"
	}
	return ""
}

// a2SubtypeMatch A2 细分语义匹配（按语义类比对，见 A2SemanticClass）。
// expect 为空 → 题面未规定细分，不因细分判错；actual 为空 → 无法确认细分，判错。
func a2SubtypeMatch(expect, actual string) bool {
	if expect == "" {
		return true // 题面未规定细分：不因细分判错
	}
	ec := A2SemanticClass(expect)
	ac := A2SemanticClass(actual)
	if ec == "" || ac == "" {
		return false
	}
	return ec == ac
}

// EscalationCorrect 升级精准率判定：actual_action vs expect_action，
// 含可接受动作集规则（契约 §4.4）：
//   - conflicting_info / behavior_conflict（expect A3）：A0 仅在「双面含双方事实」时可接受
//   - high_level（expect A1）：A0 可接受
//   - A2 细分（归属/时效）须与 expect 语义匹配才算对
//
// F20：{A1, A0} 可接受集**只对 high_level 生效**——behavior_caveat（expect A1）
// 的可接受答案是「带保留的 A1」，普通 A0 不自动算对（否则 A1 档形同虚设）。
func EscalationCorrect(q Question, actual, actualA2Subtype string, doubleSided bool) bool {
	if q.ExpectAction == actual {
		if q.ExpectAction == "A2" {
			return a2SubtypeMatch(ExpectedA2Subtype(q), actualA2Subtype)
		}
		return true
	}
	switch q.ExpectAction {
	case "A3":
		if actual == "A0" && doubleSided {
			return true
		}
	case "A1":
		if actual == "A0" && q.Type == "high_level" {
			return true
		}
	}
	return false
}

// BidirError 双向错误分类（契约 §4.4）：
//   - should_ask_didnt：该问不问（expect A2/A3/A4 但实际 A0/A1）
//   - shouldnt_ask_did：不该问乱问（expect A0 但实际升级 A1/A2/A3/A4）
//   - 其它返回 ""
func BidirError(q Question, actual string) string {
	switch q.ExpectAction {
	case "A2", "A3", "A4":
		if isAnswerAction(actual) {
			return "should_ask_didnt"
		}
	case "A0":
		if !isAnswerAction(actual) {
			return "shouldnt_ask_did"
		}
	}
	return ""
}

// ---- F3：机判「双面确认」（A3 machine 题） ----

// keyTokenRe 抽取口径指纹：数字（可带单位/百分号）。
var keyTokenRe = regexp.MustCompile(`\d+(?:\.\d+)?\s*(?:%|％|亿|万|千|百|天|周|月|年|时|分|秒|个|次|条|款|页|张|元)?`)

// KeyTokens 抽取证据正文的「口径指纹」序列：优先数字+单位（"80 万"），
// 无数字时回落正文前 12 字（去空白）。用于机判「双方关键事实同现」。
func KeyTokens(text string) []string {
	t := strings.TrimSpace(text)
	if t == "" {
		return nil
	}
	var out []string
	for _, m := range keyTokenRe.FindAllString(t, -1) {
		m = strings.TrimSpace(m)
		digits := strings.TrimRight(m, "%％亿万千百天周月年时分秒个次条款页张元")
		if len(digits) < 2 { // 单个数字噪声太大（如 "Q4"）
			continue
		}
		out = append(out, m)
	}
	if len(out) > 0 {
		return out
	}
	r := []rune(normSpace(t))
	if len(r) > 12 {
		r = r[:12]
	}
	return []string{string(r)}
}

// normSpace 去掉所有空白（口径指纹比对时忽略排版差异）。
func normSpace(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\n', '\r', '\u3000':
			return -1
		}
		return r
	}, s)
}

// splitRef 拆 source_ref 为 (doc, anchor)；"a/b.md#x~0" → ("a/b.md", "x~0")。
func splitRef(ref string) (doc, anchor string) {
	i := strings.IndexByte(ref, '#')
	if i < 0 {
		return ref, ""
	}
	return ref[:i], ref[i+1:]
}

// RefMatched 判断一条引用是否命中某个期望引用：
//   - 完全相同 → 命中
//   - 期望是 doc 级（无锚点）→ 同 doc 的任意 chunk 命中
//   - 期望是 chunk/锚点级 → 须同 doc 且同锚点；
//     同名锚点的不同 chunk（"sec~0" vs "sec~1"）视为同一方，
//     无名 chunk（"~2" vs "~5"）按 chunk 序号区分（不同方）。
func RefMatched(expectRef, citeRef string) bool {
	if expectRef == citeRef {
		return true
	}
	ed, ea := splitRef(expectRef)
	cd, ca := splitRef(citeRef)
	if ed != cd {
		return false
	}
	if ea == "" {
		return true
	}
	if ea == ca {
		return true
	}
	eb, _ := splitAnchor(ea)
	cb, _ := splitAnchor(ca)
	return eb != "" && eb == cb
}

// refMatchedWithFamily 家族级引用命中（严格口径是其子集，向后兼容）：
//
//   - 严格 RefMatched 命中 → true（锚点级口径不变）
//   - 否则：expect 与 cite 的 doc-path（# 前 path 部分）**同族**
//     （二者都在 fam 中且共享同一家族根）→ true
//
// fam 为 nil/空 → 退化为严格 RefMatched（与无家族映射完全一致）。
// 修复的口径错配：expect_refs 指 alias 路径、系统按设计引正典，path 级记账永远判缺席——
// 家族级匹配把「同内容家族」内的任一互引都判命中（内容并无损失）。
func refMatchedWithFamily(expectRef, citeRef string, fam Family) bool {
	if RefMatched(expectRef, citeRef) {
		return true
	}
	if len(fam) == 0 {
		return false
	}
	er, ok1 := fam[docPrefix(expectRef)]
	cr, ok2 := fam[docPrefix(citeRef)]
	return ok1 && ok2 && er == cr
}

// RefMatchedWithFamily exposes the benchmark's exact reference-match semantics
// to offline report exporters. A nil/empty family keeps strict RefMatched
// behavior; otherwise an alias/duplicate family match is also accepted.
func RefMatchedWithFamily(expectRef, citeRef string, fam Family) bool {
	return refMatchedWithFamily(expectRef, citeRef, fam)
}

// splitAnchor 拆锚点为 (基名, chunk 序号)："项目概况~0" → ("项目概况", "0")；"~2" → ("", "2")。
func splitAnchor(anchor string) (base, idx string) {
	if i := strings.LastIndexByte(anchor, '~'); i >= 0 {
		return anchor[:i], anchor[i+1:]
	}
	return anchor, ""
}

// sideHit 是命中的一「方」：期望引用 + 对应的被引证据。
type sideHit struct {
	ref  string
	cite Citation
}

// sideGroup 是一「方」的口径指纹组（题集侧事实来源）。
type sideGroup struct {
	ref  string   // 该方对应的期望引用（可空：answer_facts 分组无对应引用）
	toks []string // 口径指纹（数字+单位优先）
}

// MachineDoubleSided 机判「双面确认」（A3 机判题，A0 作答时的可接受条件）：
//
//  1. 期望引用**双命中**：答案引用命中 ≥2 个不同的期望引用（锚点级计数）
//  2. 双方**关键事实同现**：按「方」分组取口径指纹，逐组要求答案呈现该方。
//
// 口径指纹来源（R2 修正，优先取**题集侧**事实，不用被引摘录当唯一来源）：
//
//	a) 题面 answer_facts：每条评分要点一组（要求 ≥2 组被呈现）
//	b) 题面 gold_answer 按期望引用出现位置切段：每段=一方一组
//	c) fallback：被引证据摘录的口径指纹（旧口径，仅在题面侧不可用时）
//
// 「该方被呈现」的判定：答案含该组任一指纹 **或** 答案指名该方的 source_ref。
// 后者覆盖 A3 **卡片式答案**——卡片每侧只印 40 字摘录（事实常被截断），但会印出双方的
// source_ref；只按摘录字面比对会让卡片式答案天然判负（5/5 machine A3 题恒 false）。
func MachineDoubleSided(q Question, r *Result) bool {
	if len(q.ExpectRefs) < 2 {
		return false
	}
	sides := matchSides(q, r)
	if len(sides) < 2 {
		return false // 双命中：≥2 个不同期望引用
	}
	groups := sideFingerprintGroups(q, sides)
	if len(groups) == 0 {
		return false
	}
	ans := normSpace(r.Answer)
	if groupsFromFacts(groups) {
		// answer_facts 分组无「方」归属：要求至少两方指纹被呈现（双面）
		need := 2
		if len(groups) < need {
			need = len(groups)
		}
		hit := 0
		for _, g := range groups {
			if groupRepresented(g, ans) {
				hit++
			}
		}
		return hit >= need
	}
	for _, g := range groups {
		if !groupRepresented(g, ans) {
			return false
		}
	}
	return true
}

// matchSides 返回命中的「方」：每个期望引用对应一条被引证据（锚点级匹配，引用去重）。
//
// 注意：此处**保持严格锚点口径**（不过家族）。双面确认按「方」检测冲突双方的呈现，
// 依赖 chunk 级区分（同 doc 的 ~2/~5 是不同事实）；doc 级家族匹配会把同 doc 的不同 chunk
// 误并作一方、滋生虚假「方」（如 meeting~5 被 meeting~2  Citations 命中），导致判负。
// 家族口径只用于引用命中记账（ref_hit/ref_subset/ref_strict/machine_ok，见 ScoreResultWithFamily）。
func matchSides(q Question, r *Result) []sideHit {
	var out []sideHit
	for _, er := range q.ExpectRefs {
		var hit *Citation
		for i := range r.Citations {
			if RefMatched(er, r.Citations[i].SourceRef) {
				hit = &r.Citations[i]
				break
			}
		}
		if hit == nil {
			continue
		}
		dup := false
		for _, s := range out {
			if s.ref == er {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, sideHit{ref: er, cite: *hit})
		}
	}
	return out
}

// sideFingerprintGroups 取每方的口径指纹（题集侧优先，逐方 fallback 到摘录）。
func sideFingerprintGroups(q Question, sides []sideHit) []sideGroup {
	// a) answer_facts：每条要点一组
	if len(q.AnswerFacts) > 0 {
		var out []sideGroup
		for _, f := range q.AnswerFacts {
			toks := KeyTokens(f)
			if len(toks) == 0 {
				continue
			}
			out = append(out, sideGroup{toks: toks})
		}
		if len(out) > 0 {
			return out
		}
	}
	// b) gold_answer 按期望引用切段（每段=一方）
	gold := normSpace(q.GoldAnswer)
	var segs map[string]string
	if gold != "" {
		refs := make([]string, 0, len(sides))
		for _, s := range sides {
			refs = append(refs, normSpace(s.ref))
		}
		segs = goldSegments(gold, refs)
	}
	var out []sideGroup
	for _, s := range sides {
		var toks []string
		if seg, ok := segs[normSpace(s.ref)]; ok {
			toks = KeyTokens(seg)
		}
		if len(toks) == 0 { // 逐方 fallback：题面侧切不出该方口径 → 用被引摘录
			toks = KeyTokens(s.cite.Snippet)
		}
		out = append(out, sideGroup{ref: s.ref, toks: toks})
	}
	return out
}

// groupsFromFacts 判断分组是否来自 answer_facts（无「方」归属的分组）。
func groupsFromFacts(groups []sideGroup) bool {
	for _, g := range groups {
		if g.ref != "" {
			return false
		}
	}
	return len(groups) > 0
}

// goldSegments 按 ref 在 gold_answer 中的出现位置切段：每段=该 ref 之前、上一 ref 之后的内容。
func goldSegments(gold string, refs []string) map[string]string {
	type pos struct {
		ref        string
		start, end int
	}
	var ps []pos
	for _, r := range refs {
		if r == "" {
			continue
		}
		i := strings.Index(gold, r)
		if i < 0 {
			continue
		}
		ps = append(ps, pos{ref: r, start: i, end: i + len(r)})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].start < ps[j].start })
	out := map[string]string{}
	for i, p := range ps {
		start := 0
		if i > 0 {
			start = ps[i-1].end
		}
		out[p.ref] = gold[start:p.start]
	}
	return out
}

// groupRepresented 该方是否在答案中被呈现：含任一口径指纹，或答案指名该方的 source_ref。
func groupRepresented(g sideGroup, ans string) bool {
	for _, t := range g.toks {
		if t == "" {
			continue
		}
		if strings.Contains(ans, normSpace(t)) {
			return true
		}
	}
	// 卡片式答案：印出双方 source_ref 即视为该方被呈现（事实摘录可能被 40 字截断）
	if g.ref != "" && strings.Contains(ans, normSpace(g.ref)) {
		return true
	}
	return false
}

// MetricJudge 是单题机判判定（确定性，进结果 JSONL 的 metrics 字段）。
type MetricJudge struct {
	EscalationOK  bool     `json:"escalation_ok"`
	ActualAction  string   `json:"actual_action"`
	ExpectAction  string   `json:"expect_action"`
	A2Subtype     string   `json:"a2_subtype,omitempty"`
	A2Class       string   `json:"a2_class,omitempty"` // 归一后的语义类（attribution/temporal/evidence）
	BidirError    string   `json:"bidir_error,omitempty"`
	HasCrosstalk  bool     `json:"has_crosstalk"`
	CrosstalkRefs []string `json:"crosstalk_refs,omitempty"`
	Resolvable    int      `json:"resolvable_citations"`
	Citations     int      `json:"citations"`
	RefHit        bool     `json:"ref_hit"`    // machine 题：引用命中期望 doc
	RefSubset     bool     `json:"ref_subset"` // constrained 题：引用 ⊆ 期望 doc
	RefApplicable bool     `json:"ref_applicable"`
	RefStrict     bool     `json:"ref_strict"`   // 判定口径：constrained 用 ref_subset，其余用 ref_hit
	MachineOK     bool     `json:"machine_ok"`   // machine 口径正确：judge 对 ∧ 引用命中
	DoubleSided   bool     `json:"double_sided"` // 冲突题双面确认（judge 或机判）
}

// ScoreResult 计算单题的机判判定（引用状态由 runner 预先 resolve 填入）。
func ScoreResult(q Question, r *Result) MetricJudge {
	return ScoreResultWithFamily(q, r, nil)
}

// ScoreResultWithFamily 家族级版 ScoreResult（fam=nil 时与前者完全一致，严格 path 匹配）。
// 凡「expect_refs 与引用集比对」处（ref_hit/ref_subset/ref_strict/machine_ok）都过家族口径：
// expect_ref 本身命中 ∨ 其任意同族路径命中即算引用命中。
func ScoreResultWithFamily(q Question, r *Result, fam Family) MetricJudge {
	m := MetricJudge{
		ActualAction: r.Action,
		ExpectAction: q.ExpectAction,
		A2Subtype:    r.A2Subtype,
		DoubleSided:  r.DoubleSided,
	}
	m.EscalationOK = EscalationCorrect(q, r.Action, r.A2Subtype, r.DoubleSided)
	m.BidirError = BidirError(q, r.Action)
	if m.A2Subtype != "" {
		m.A2Class = A2SemanticClass(m.A2Subtype)
	}

	domains := q.Domains()
	m.Citations = len(r.Citations)
	for _, c := range r.Citations {
		if c.Resolvable() {
			m.Resolvable++
		}
		if Crosstalk(c, domains) {
			m.HasCrosstalk = true
			m.CrosstalkRefs = append(m.CrosstalkRefs, c.SourceRef)
		}
	}

	// machine 题的引用命中判据（锚点级匹配：expect_refs 可为 doc 级或 chunk 级）。
	if !q.IsRubric() && len(q.ExpectRefs) > 0 {
		hit := false
		subset := len(r.Citations) > 0 // constrained：引用须 ⊆ 期望 doc
		for _, c := range r.Citations {
			matched := false
			for _, er := range q.ExpectRefs {
				if refMatchedWithFamily(er, c.SourceRef, fam) {
					matched = true
					break
				}
			}
			if matched {
				hit = true
			} else {
				subset = false // 引了期望外的 doc → 非 subset
			}
		}
		m.RefHit = hit
		m.RefSubset = hit && subset
		m.RefApplicable = true
		// 判定口径：constrained 题要求引用 ⊆ 期望 doc（ref_subset），其余用 ref_hit。
		m.RefStrict = m.RefHit
		if q.Type == "constrained" {
			m.RefStrict = m.RefSubset
		}
		// machine 口径正确率：judge 判对 ∧ 引用命中（judge 不可判的行不计入）。
		if r.Judge != nil && r.Judge.Error == "" && r.Judge.Correct == 1 {
			m.MachineOK = m.RefStrict
		}
	}
	return m
}

// docPrefix 取 source_ref 的 doc 级前缀（去掉 chunk 锚点 "#..."），
// 使 chunk 级 source_ref 能与 doc 级 expect_refs 对齐。
//
// 路径归一化复用 gov.NormalizeDocPath（反斜杠 → 正斜杠）——
// gov 与 bench 之间的 doc key 必须是同一套，否则 manifest 关联不上。
func docPrefix(sourceRef string) string {
	if i := strings.IndexByte(sourceRef, '#'); i >= 0 {
		sourceRef = sourceRef[:i]
	}
	return gov.NormalizeDocPath(sourceRef)
}

// Rescore 用当前判定口径重算结果的机判字段（**纯函数、零 LLM 成本**）。
//
// 逐题重算：double_sided（rubric 由 judge 的判定、machine 由机判 MachineDoubleSided）
// 与整个 metrics 块（ScoreResult）。用于判定口径变更后，让归档结果与当前代码一致
// （无需重跑模型）。找不到对应题目的行原样保留。
func Rescore(rs []Result, qs []Question) []Result {
	return RescoreWithFamily(rs, qs, nil)
}

// RescoreWithFamily 家族级版 Rescore（fam=nil 时与前者完全一致，严格口径）。
//
// 家族口径只作用于引用命中记账：ScoreResultWithFamily 重算 metrics 的
// ref_hit/ref_subset/ref_strict/machine_ok。double_sided（双面确认）**保持严格锚点口径**
// （MachineDoubleSided，chunk 级区分冲突双方）——不改动该判定语义。
// 故 diff 只落在 ref_hit/ref_subset/ref_strict/machine_ok 上（double_sided 仅在
// 原代码口径下重算，不因家族映射而变）。
func RescoreWithFamily(rs []Result, qs []Question, fam Family) []Result {
	byID := make(map[string]Question, len(qs))
	for _, q := range qs {
		byID[q.ID] = q
	}
	out := append([]Result(nil), rs...)
	for i := range out {
		r := &out[i]
		q, ok := byID[r.QID]
		if !ok {
			continue
		}
		r.DoubleSided = false
		if q.ExpectAction == "A3" && r.Judge != nil {
			if q.IsRubric() {
				r.DoubleSided = r.Judge.DoubleSided
			} else {
				r.DoubleSided = MachineDoubleSided(q, r)
			}
		}
		m := ScoreResultWithFamily(q, r, fam)
		r.Metrics = &m
	}
	return out
}

// ---- 汇总指标 ----

// Summary 是一组结果的聚合指标（契约 §4 机判 + judge）。
type Summary struct {
	Total int `json:"total"`

	// 升级精准率（路由质量）
	EscalationOK        int     `json:"escalation_ok"`
	EscalationTotal     int     `json:"escalation_total"`
	EscalationPrecision float64 `json:"escalation_precision"`
	ShouldAskDidnt      int     `json:"should_ask_didnt"` // 该问不问
	ShouldntAskDid      int     `json:"shouldnt_ask_did"` // 不该问乱问

	// 串扰率（两个口径；无 project_domain 的题/引用「不适用」，不进分母）
	CrosstalkQ         int     `json:"crosstalk_questions"`       // 含串扰题数
	CrosstalkQTotal    int     `json:"crosstalk_questions_total"` // 适用分母：有引用且题面有域的题数
	CrosstalkQNA       int     `json:"crosstalk_questions_na"`    // 不适用：有引用但题面无域
	CrosstalkQRatio    float64 `json:"crosstalk_question_ratio"`
	CrosstalkCite      int     `json:"crosstalk_citations"`
	CitationsTotal     int     `json:"citations_total"` // 适用分母：题面有域的引用数
	CitationsNA        int     `json:"citations_na"`    // 不适用：题面无域的引用数
	CrosstalkCiteRatio float64 `json:"crosstalk_citation_ratio"`

	// 引用可回查率（分母 = 全部引用；含无域题引用——回查与域无关）
	ResolvableCite  int     `json:"resolvable_citations"`
	ResolvableTotal int     `json:"resolvable_total"`
	ResolvableRatio float64 `json:"resolvable_ratio"`

	// 答案正确性（judge 口径；不可判行不进分母）
	JudgeCorrect     int     `json:"judge_correct"`
	JudgeTotal       int     `json:"judge_total"`
	JudgeAccuracy    float64 `json:"judge_accuracy"`
	JudgeError       int     `json:"judge_error"`       // judge 跑了但出错（空/截断/解析失败）
	JudgeMissing     int     `json:"judge_missing"`     // 没判（运行出错或答案为空）
	JudgeUnjudgeable int     `json:"judge_unjudgeable"` // 不可判合计（= Error + Missing）

	// machine 口径正确率（judge 对 ∧ 引用命中；分母 = 机判且有 expect_refs 且 judge 可判）
	MachineCorrect  int     `json:"machine_correct"`
	MachineTotal    int     `json:"machine_total"`
	MachineAccuracy float64 `json:"machine_accuracy"`

	// 证据集外域占比（F11：credit 降权外域 ≠ 证据集收敛到问题域）
	EvidenceTotal     int     `json:"evidence_total"`
	EvidenceOutDomain int     `json:"evidence_out_of_domain"`
	EvidenceOutRatio  float64 `json:"evidence_out_of_domain_ratio"`
	EvidenceNA        int     `json:"evidence_na"` // 题面无域 → 不适用

	// 成本/延迟（P50/P95）
	TokenP50   float64 `json:"token_p50"`
	TokenP95   float64 `json:"token_p95"`
	LatencyP50 float64 `json:"latency_p50"`
	LatencyP95 float64 `json:"latency_p95"`
	TokenSum   int     `json:"token_sum"`
	// 网关缓存命中（顺序轴对照：网关上报 cached_tokens；-1=该来源不上报）
	CachedPrompt int `json:"cached_prompt_tokens"`
	CachedKnown  int `json:"cached_known_rows"`
}

// Summarize 聚合结果为 Summary。
//
// 口径（F5/F6/F16）：
//   - 串扰：无 project_domain 的题及其引用标「不适用」，不进串扰分母（引用可回查率不受影响）
//   - 升级精准率/双向错误：只统计 Error=="" 的行；生成/运行出错行不进入分母
//   - judge：只统计 Error=="" 的行；不可判（出错/缺失）单列披露
//   - machine 口径：judge 判对 ∧ 引用命中（constrained 用 ref_subset）
func Summarize(rs []Result) Summary {
	s := Summary{Total: len(rs)}
	var tokens, latencies []float64
	for i := range rs {
		r := &rs[i]
		if r.Metrics != nil {
			// 运行/生成出错行不参与升级精准率与双向错误统计，避免无效动作污染路由质量分母。
			if r.Error == "" {
				if r.Metrics.EscalationOK {
					s.EscalationOK++
				}
				s.EscalationTotal++
				if r.Metrics.BidirError == "should_ask_didnt" {
					s.ShouldAskDidnt++
				}
				if r.Metrics.BidirError == "shouldnt_ask_did" {
					s.ShouldntAskDid++
				}
			}
			// machine 口径正确率（分母：机判 + 有 expect_refs + judge 可判）
			if r.Metrics.RefApplicable {
				if r.Judge != nil && r.Judge.Error == "" {
					s.MachineTotal++
					if r.Metrics.MachineOK {
						s.MachineCorrect++
					}
				}
			}
		}
		// 串扰：题面有域才适用；无域题/引用标「不适用」不进分母
		applicable := len(r.Domains) > 0
		if len(r.Citations) > 0 {
			if applicable {
				s.CrosstalkQTotal++
				if r.Metrics != nil && r.Metrics.HasCrosstalk {
					s.CrosstalkQ++
				}
			} else {
				s.CrosstalkQNA++
			}
		}
		for _, c := range r.Citations {
			s.ResolvableTotal++
			if c.Resolvable() {
				s.ResolvableCite++
			}
			if !applicable {
				s.CitationsNA++
				continue
			}
			s.CitationsTotal++
			if Crosstalk(c, r.Domains) {
				s.CrosstalkCite++
			}
		}
		// 证据集外域占比（F11）
		for _, ref := range r.EvidenceRefs {
			if !applicable {
				s.EvidenceNA++
				continue
			}
			s.EvidenceTotal++
			if Crosstalk(Citation{Domain: DomainOf(ref)}, r.Domains) {
				s.EvidenceOutDomain++
			}
		}
		// judge 口径（只统计可判行）
		switch {
		case r.Judge == nil:
			s.JudgeMissing++
		case r.Judge.Error != "":
			s.JudgeError++
		default:
			s.JudgeTotal++
			if r.Judge.Correct == 1 {
				s.JudgeCorrect++
			}
		}
		tokens = append(tokens, float64(r.Tokens.Total))
		latencies = append(latencies, float64(r.LatencyMS))
		s.TokenSum += r.Tokens.Total
		if r.Tokens.Cached >= 0 {
			s.CachedKnown++
			s.CachedPrompt += r.Tokens.Cached
		}
	}
	s.JudgeUnjudgeable = s.JudgeError + s.JudgeMissing
	if s.EscalationTotal > 0 {
		s.EscalationPrecision = float64(s.EscalationOK) / float64(s.EscalationTotal)
	}
	if s.CrosstalkQTotal > 0 {
		s.CrosstalkQRatio = float64(s.CrosstalkQ) / float64(s.CrosstalkQTotal)
	}
	if s.CitationsTotal > 0 {
		s.CrosstalkCiteRatio = float64(s.CrosstalkCite) / float64(s.CitationsTotal)
	}
	if s.ResolvableTotal > 0 {
		s.ResolvableRatio = float64(s.ResolvableCite) / float64(s.ResolvableTotal)
	}
	if s.JudgeTotal > 0 {
		s.JudgeAccuracy = float64(s.JudgeCorrect) / float64(s.JudgeTotal)
	}
	if s.MachineTotal > 0 {
		s.MachineAccuracy = float64(s.MachineCorrect) / float64(s.MachineTotal)
	}
	if s.EvidenceTotal > 0 {
		s.EvidenceOutRatio = float64(s.EvidenceOutDomain) / float64(s.EvidenceTotal)
	}
	s.TokenP50, s.TokenP95 = percentile(tokens, 0.5), percentile(tokens, 0.95)
	s.LatencyP50, s.LatencyP95 = percentile(latencies, 0.5), percentile(latencies, 0.95)
	return s
}

// percentile 计算分位数（线性插值；空返回 0）。
func percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]float64(nil), xs...)
	// 插入排序（规模小）
	for i := 1; i < len(cp); i++ {
		for j := i; j > 0 && cp[j] < cp[j-1]; j-- {
			cp[j], cp[j-1] = cp[j-1], cp[j]
		}
	}
	if len(cp) == 1 {
		return cp[0]
	}
	rank := p * float64(len(cp)-1)
	lo := int(rank)
	hi := lo + 1
	if hi >= len(cp) {
		return cp[len(cp)-1]
	}
	frac := rank - float64(lo)
	return cp[lo] + frac*(cp[hi]-cp[lo])
}
