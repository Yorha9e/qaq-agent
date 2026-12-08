package gov

import (
	"fmt"
	"math"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/signals"
)

// TrustInput 是 adapter/仓库注册信息提供的原始输入；不接受上传方自报最终分。
type TrustInput struct {
	SourceType   string
	Alias        bool
	EntryScope   string
	QueryProject string
	AnchorState  string
	Conflict     bool
}

// ComputeTrust 复用 internal/signals 的 AuthFor/ScopeFitFor/AnchorFor。
// conflict 独立保存，不进入 trust 公式。
// 同时登记原始注册字段（Registration），使 Normalize 能机械重算而不采信上传方数值。
//
// basis = **static-audit**：这里的 scope_fit 对照项是「文档自己的项目」（自我比较），
// 不是查询感知值——非扫描消费者不得把它当查询级先验。
func ComputeTrust(in TrustInput) Trust {
	auth, scope, anchor := trustComponents(
		signals.AuthFor(in.SourceType, in.Alias),
		signals.ScopeFitFor(in.EntryScope, in.QueryProject),
		signals.AnchorFor(in.AnchorState),
	)
	reg := TrustRegistration{
		SourceType:   in.SourceType,
		Alias:        in.Alias,
		EntryScope:   in.EntryScope,
		QueryProject: in.QueryProject,
		AnchorState:  in.AnchorState,
	}
	return Trust{
		Auth:             auth,
		ScopeFit:         scope,
		Anchor:           anchor,
		Alias:            in.Alias,
		Conflict:         in.Conflict,
		Coverage:         CoverageCovered,
		TrustScore:       TrustScore(auth, scope, anchor),
		TrustExplanation: explainTrustInput(in, auth, scope, anchor),
		Source:           "signals",
		MappingVersion:   TrustMappingVersion,
		TrustBasis:       TrustBasisStaticAudit,
		Registration:     reg,
	}
}

// TrustForEvidence 按**证据条目 + 当前问题**重算 Trust（查询感知 + 条目感知）。
//
// 为什么需要它：manifest 里的 Trust 是**静态审计值**——它的 query_project 取的是
// 「文档自己的项目」，因此 scope_fit 恒为 1.0、anchor 恒为 1.0，Trust 只会落在
// 少数几档上；用它做扫描先验等于拿「自我比较」当信号。
//
// 本函数从**原始注册字段**（source_type / entry_scope 来自 manifest registration）
// 加上**条目级事实**（anchor / alias / conflict 来自 hit.Meta）与**查询级对照**
// （queryProjects 来自题目域）重新机械计算，不接受任何外部自报分数。
//
// 参数：
//   - reg：manifest 的 trust.registration（source_type / entry_scope 的来源）；
//   - queryProjects：当前问题的项目集合（多域题传多个）；
//   - anchorState：条目级锚点状态（hit.Meta.AnchorState）；
//   - alias：条目级 alias 标记（hit.Meta.Alias）；
//   - conflict：条目级 conflict 标记（hit.Meta.Conflict）。
func TrustForEvidence(reg TrustRegistration, queryProjects []string, anchorState string, alias, conflict bool) Trust {
	sourceType := reg.SourceType
	entryScope := reg.EntryScope
	if strings.TrimSpace(sourceType) == "" {
		sourceType = CoverageNotCovered
	}
	if strings.TrimSpace(entryScope) == "" {
		entryScope = CoverageNotCovered
	}
	projects := append([]string(nil), queryProjects...)
	newReg := TrustRegistration{
		SourceType:  sourceType,
		Alias:       alias,
		EntryScope:  entryScope,
		AnchorState: anchorState,
	}
	if len(projects) > 0 {
		newReg.QueryProjects = projects
		newReg.QueryProject = projects[0]
	}
	// 无域题（queryProjects 为空）**不**继承 manifest 的 query_project：
	// 那是「文档自己的项目」，继承等于自我比较（scope_fit 恒 1.0）。
	// 空对照项一律按邻域 0.4 处理。
	auth, scope, anchor := trustComponents(
		signals.AuthFor(sourceType, alias),
		signals.ScopeFitForProjects(entryScope, projects),
		signals.AnchorFor(anchorState),
	)
	in := TrustInput{
		SourceType: sourceType, Alias: alias, EntryScope: entryScope,
		QueryProject: newReg.QueryProject, AnchorState: anchorState, Conflict: conflict,
	}
	return Trust{
		Auth:             auth,
		ScopeFit:         scope,
		Anchor:           anchor,
		Alias:            alias,
		Conflict:         conflict,
		Coverage:         CoverageCovered,
		TrustScore:       TrustScore(auth, scope, anchor),
		TrustExplanation: explainTrustInput(in, auth, scope, anchor),
		Source:           "signals",
		MappingVersion:   TrustMappingVersion,
		TrustBasis:       TrustBasisEvidenceRecomputed,
		Registration:     newReg,
	}
}

// RecomputeTrust 从原始注册字段机械重算 Trust 的三个分量与解释。
// 上传方给的 auth/scope_fit/anchor/trust_score/trust_explanation 全部忽略。
func RecomputeTrust(reg TrustRegistration, conflict bool) (auth, scope, anchor float64, explanation string) {
	auth, scope, anchor = trustComponents(
		signals.AuthFor(reg.SourceType, reg.Alias),
		signals.ScopeFitForProjects(reg.EntryScope, reg.QueryProjectList()),
		signals.AnchorFor(reg.AnchorState),
	)
	in := TrustInput{
		SourceType:   reg.SourceType,
		Alias:        reg.Alias,
		EntryScope:   reg.EntryScope,
		QueryProject: reg.QueryProject,
		AnchorState:  reg.AnchorState,
		Conflict:     conflict,
	}
	return auth, scope, anchor, explainTrustInput(in, auth, scope, anchor)
}

// TrustScore 是 Beta 派生分：(0.30*auth + 0.25*scope + 0.15*anchor) / 0.70。
// 原 credit 的 0.30*fresh 与 conflict 惩罚不在此公式中。
//
// 结果**夹到 [0,1]**：分量越界（脏注册字段）或 NaN 时不得产出越界信任分
// （越界分会让 trust_prior=2*trust-1 突破 [-1,1] 的先验上界）。
//
// 分量各自夹到 [0,1] 后再合成——**解释与分数必须同源**：
// trust_explanation 里列出的分量就是参与本公式的分量（读者可按解释复算分数）。
//
// 分量本身 NaN/Inf → 整体 fail-closed 记 0（不可信的输入不得产出半可信的信任分）。
func TrustScore(auth, scope, anchor float64) float64 {
	if math.IsNaN(auth) || math.IsNaN(scope) || math.IsNaN(anchor) ||
		math.IsInf(auth, 0) || math.IsInf(scope, 0) || math.IsInf(anchor, 0) {
		return 0
	}
	a, s, n := trustComponents(auth, scope, anchor)
	v := (0.30*a + 0.25*s + 0.15*n) / 0.70
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ClampTrustComponent 把单个 Trust 分量夹到 [0,1]（NaN/Inf → 0）。
//
// 分量是外部可写的（注册字段、映射表扩展），越界值不得进入分数与解释。
func ClampTrustComponent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// trustComponents 返回**夹取后**的三个分量（分数与解释共用同一组值）。
func trustComponents(auth, scope, anchor float64) (float64, float64, float64) {
	return ClampTrustComponent(auth), ClampTrustComponent(scope), ClampTrustComponent(anchor)
}

// ExplainTrust 生成可审计分量说明；未知输入按数值档位诚实标注。
// 分量按夹取后的值展示（与 TrustScore 同源，解释可复算分数）。
func ExplainTrust(t Trust) string {
	auth, scope, anchor := trustComponents(t.Auth, t.ScopeFit, t.Anchor)
	return fmt.Sprintf("auth=%.3f(mapped) scope=%.3f(%s) anchor=%.3f(%s); conflict=%t(independent)",
		auth, scope, scopeReason(scope), anchor, anchorReason(anchor), t.Conflict)
}

func explainTrustInput(in TrustInput, auth, scope, anchor float64) string {
	return fmt.Sprintf("auth=%.3f(%s) scope=%.3f(%s) anchor=%.3f(%s); conflict=%t(independent)",
		auth, authReason(in.SourceType, in.Alias), scope, scopeReason(scope), anchor, anchorReasonForState(in.AnchorState), in.Conflict)
}

func authReason(sourceType string, alias bool) string {
	base := strings.TrimSpace(sourceType)
	if base == "" {
		base = "unknown"
	}
	if alias {
		base += "+alias"
	}
	return base
}

func scopeReason(scope float64) string {
	switch {
	case math.Abs(scope-1.0) < 1e-9:
		return "exact"
	case math.Abs(scope-0.7) < 1e-9:
		return "global"
	case math.Abs(scope-0.4) < 1e-9:
		return "adjacent"
	default:
		return "mapped"
	}
}

func anchorReason(anchor float64) string {
	switch {
	case math.Abs(anchor-1.0) < 1e-9:
		return model.AnchorResolved
	case math.Abs(anchor-0.6) < 1e-9:
		return model.AnchorDrifted
	case anchor == 0:
		return model.AnchorUnresolved
	default:
		return "mapped"
	}
}

func anchorReasonForState(state string) string {
	if strings.TrimSpace(state) == "" {
		return model.AnchorUnknown
	}
	return state
}
