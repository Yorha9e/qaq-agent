package gov

// 资格门 drop_reason 取值（与 pipeline/bench 共用同一套词汇，便于跨层对照）。
const (
	DropNotQualified       = "not_qualified"
	DropDeprecated         = "deprecated"
	DropAnchorUnresolved   = "anchor_unresolved"
	DropStaleCurrentIntent = "stale_current_intent"
	DropUnresolvedConflict = "unresolved_conflict"
)

// FuseInput 是 Fuse V0 的纯函数输入。BaseSim 必须是已归一化的相关性主分。
type FuseInput struct {
	BaseSim            float64
	Trust              *Trust // nil=未覆盖，中性；不伪造 0 分
	LivenessState      string
	Qualified          bool
	Deprecated         bool
	AnchorResolvable   bool
	CurrentIntent      bool
	UnresolvedConflict bool
	TrustWeight        float64
}

// TrustPriorAllowed 报告该 Liveness 状态是否允许使用 Trust 先验。
//
// 只有「已治理覆盖」状态（CURRENT/STABLE/SUSPECT/STALE/CONFLICT）允许——这些状态
// 说明文档已被治理链路判过（有人工审计或机器证据），Trust 分才有意义。
//
// UNKNOWN（有数据但判不了）与 NOT_COVERED（没数据）**中性**：不加分也不减分
// （契约 §7）。空状态按 NOT_COVERED 处理。
func TrustPriorAllowed(state string) bool {
	switch state {
	case StateCurrent, StateStable, StateSuspect, StateStale, StateConflict:
		return true
	default:
		return false
	}
}

// FuseV0 实现契约 §7：相关性主分 + 有界 Trust 先验；Freshness 不进 Fuse。
//
// 中性规则（契约 §7「UNKNOWN/NOT_COVERED 中性」）：
//   - Liveness 状态为 UNKNOWN / NOT_COVERED / 空 → trust_prior=0，FinalScore=BaseSim；
//     即使 Trust 可计算也不加权（否则未治理文档会被系统性加权/降权）。
//   - 只有已治理覆盖状态才允许 Trust 先验：trust_prior = 2*trust-1（有上界）。
func FuseV0(in FuseInput) Fuse {
	prior := 0.0
	if TrustPriorAllowed(in.LivenessState) && in.Trust != nil && in.Trust.Computable() {
		prior = 2*in.Trust.TrustScore - 1
	}
	f := Fuse{
		BaseSim:     in.BaseSim,
		TrustPrior:  prior,
		TrustWeight: in.TrustWeight,
		FinalScore:  in.BaseSim + in.TrustWeight*prior,
	}
	reason := ""
	switch {
	case !in.Qualified:
		reason = DropNotQualified
	case in.Deprecated:
		reason = DropDeprecated
	case !in.AnchorResolvable:
		reason = DropAnchorUnresolved
	case in.CurrentIntent && in.LivenessState == StateStale:
		reason = DropStaleCurrentIntent
	case in.UnresolvedConflict || in.LivenessState == StateConflict:
		reason = DropUnresolvedConflict
	}
	f.Eligible = reason == ""
	if !f.Eligible {
		f.DropReason = reason
	}
	return f
}
