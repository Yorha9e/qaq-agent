// Package signals 是信用系统的离散信号取值表（对应设计 §5.1）。
// 这是「领域词汇」：服务端用它回填 meta 的便利值，客户端 credit 用它算公式。
// 取值表是共享数据；权重/公式/触发表只在客户端 internal/credit（策略=客户端）。
package signals

import (
	"fmt"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// AuthFor 来源权威：正式规则 1.0 / 项目文档 0.9 / 会议决策 0.7 / 群聊 0.5；
// alias = 自身正典位权重 × 0.9（非正典指针降级）。
func AuthFor(sourceType string, alias bool) float64 {
	var base float64
	switch sourceType {
	case model.SourceFormal:
		base = 1.0
	case model.SourceProjectDoc:
		base = 0.9
	case model.SourceMeeting:
		base = 0.7
	case model.SourceChat:
		base = 0.5
	default:
		base = 0.5 // 未知来源按最低权威处理（fail-closed 倾向）
	}
	if alias {
		base *= 0.9
	}
	return base
}

// FreshFor 时效：当前生效 1.0 / 待确认 0.6 / 历史结论 0.25；
// 已失效返回 0（本就不应出现在 hits，双保险）。
func FreshFor(status string) float64 {
	switch status {
	case model.StatusActive:
		return 1.0
	case model.StatusPending:
		return 0.6
	case model.StatusHistorical:
		return 0.25
	case model.StatusDeprecated:
		return 0.0
	default:
		return 0.6
	}
}

// AnchorFor 锚点完整：干净 1.0 / 漂移重定位 0.6 / 解析失败 0（不可引用）。
// unknown（无可比源，无法判定锚点完整性）按漂移档 0.6 计——不判 0 也不冒充干净。
func AnchorFor(state string) float64 {
	switch state {
	case model.AnchorResolved:
		return 1.0
	case model.AnchorDrifted, model.AnchorUnknown:
		return 0.6
	case model.AnchorUnresolved:
		return 0.0
	default:
		return 0.0
	}
}

// ScopeFitFor 范围贴合（需知问题所属项目）：
// 精确项目域 1.0 / 通用(global) 0.7 / 邻域(org 或其他) 0.4。≠ 权限（权限是 Filter 的事）。
//
// 单项目口径；多项目（多域题）用 ScopeFitForProjects——两者共用同一套判定，
// 避免「单域 1.0 / 多域 0.4」这种口径漂移。
func ScopeFitFor(entryScope, queryProject string) float64 {
	return ScopeFitForProjects(entryScope, []string{queryProject})
}

// ScopeFitForProjects 按**问题所属项目集合**算范围贴合（多域题：命中任一域即视为贴合）。
//
// 语义与 ScopeFitFor 完全一致：
//   - entry scope = global → 0.7（通用文档对任何域都算贴合）；
//   - entry scope = project:<p> 且 p ∈ projects → 1.0（精确项目域）；
//   - 其余（org 层 / 非同项目 / 空项目集）→ 0.4（邻域）。
//
// 空项目集（无域题）一律按邻域 0.4 处理——**不**因为「没有对照项」就判 1.0。
func ScopeFitForProjects(entryScope string, projects []string) float64 {
	if entryScope == model.ScopeGlobal {
		return 0.7
	}
	for _, p := range projects {
		if entryScope == model.ScopeProjPfx+p {
			return 1.0
		}
	}
	return 0.4 // 邻域（org 层或非同项目）
}

// QualMode 是资格门语义开关（§8 兼容决策）。
//
//	QualModeLegacy —— 旧 benchmark 归档冻结口径：raw `sim >= min_sim`。
//	                  默认值；保证 bench-results/full-*.jsonl 逐字可复现。
//	QualModeBeta   —— 新统一口径：新数据信任服务端任一路 Qualified；
//	                  旧快照/旧数据没有 matched_by 时回退 raw min_sim。
//
// 两种语义都走同一个 helper（不复制公式），调用方只切换 mode。
type QualMode string

const (
	QualModeLegacy QualMode = "legacy"
	QualModeBeta   QualMode = "beta"
)

// ParseQualMode 解析配置里的资格门模式；空值返回 legacy（冻结面优先）。
func ParseQualMode(s string) (QualMode, error) {
	switch QualMode(strings.ToLower(strings.TrimSpace(s))) {
	case "":
		return QualModeLegacy, nil
	case QualModeLegacy:
		return QualModeLegacy, nil
	case QualModeBeta:
		return QualModeBeta, nil
	default:
		return "", fmt.Errorf("signals: unknown qualification mode %q (want legacy|beta)", s)
	}
}

// QualifiedFor 是 pipeline 与 benchmark 共用的唯一资格判定。
//
// legacy 模式逐字保持旧 benchmark 行为（raw sim >= min_sim），冻结归档可复现；
// beta 模式与生产管道同口径（新数据信任服务端逐路 Qualified）。详见 §8 兼容决策。
func QualifiedFor(h model.Hit, minSim float64, mode QualMode) bool {
	if mode == QualModeBeta && len(h.Meta.MatchedBy) > 0 {
		return h.Meta.Qualified
	}
	return h.Sim >= minSim
}
