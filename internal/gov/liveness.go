package gov

import (
	"fmt"
	"math"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// 历史/旧版标记：命中即「非当前意图」候选（要再过一遍新版本标记的否决规则）。
//
// 只认「版本」语义的旧标记：历史/旧版/旧版本/老版/以前/过往/最初版本 + 英文旧版本说法。
var historicalMarkers = []string{
	"历史", "旧版", "旧版本", "老版", "老版本", "以前", "过往", "最初版本",
	"legacy", "historical", "old version", "older version", "previous version",
}

// 新/当前**版本**标记：只有它能把「历史标记」否决掉（判成当前意图）。
//
// 必须是**版本名词**（新版本/当前版本/…），不能是时间副词（现在/目前/最新/现状）
// 或泛化比较词（差异/区别/不同/对比/更新后）——否则「旧版本相比现在有什么不同」
// 「对比旧版本的发布流程」「更新后旧版本的数据还在吗」都会被误判成当前意图，
// 从而把本该保留的历史版本证据按 STALE 拦掉。
var newVersionMarkers = []string{
	"新版本", "新版", "最新版", "当前版本", "现行版本", "本版本",
	"new version", "current version", "latest version",
}

// IsCurrentIntent 用显式历史/旧版标记区分当前意图；未标记按当前意图处理。
//
// 否决规则：问题里同时出现「历史标记」与「新/当前版本标记」时判为**当前意图**
// （如「旧版本与新版本差异」）；只有历史标记时判为历史意图。
func IsCurrentIntent(question string) bool {
	q := strings.ToLower(question)
	if !containsAny(q, historicalMarkers) {
		return true
	}
	return containsAny(q, newVersionMarkers)
}

func containsAny(s string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// LivenessInput 是机器状态机的原始输入。Freshness 距离只是风险信号，不自动判 STALE。
type LivenessInput struct {
	Covered        bool
	Conflict       bool
	Deprecated     bool
	Historical     bool
	Active         bool
	AnchorState    string
	CommitDistance *int
}

// EvaluateMachineLiveness 实现 V0 最小状态机；STABLE 只能由人工标签产生。
func EvaluateMachineLiveness(in LivenessInput) Liveness {
	l := Liveness{Source: SourceMachine, EvidenceRefs: []string{}}
	switch {
	case !in.Covered:
		l.State, l.Confidence = StateNotCovered, 0
	case in.Conflict:
		l.State, l.Confidence = StateConflict, 0.99
		l.EvidenceRefs = append(l.EvidenceRefs, "conflict:unresolved")
	case in.Deprecated:
		l.State, l.Confidence = StateStale, 0.95
		l.EvidenceRefs = append(l.EvidenceRefs, "status:deprecated")
	case in.Historical:
		l.State, l.Confidence = StateStale, 0.90
		l.EvidenceRefs = append(l.EvidenceRefs, "status:historical")
	case in.AnchorState == model.AnchorUnresolved:
		l.State, l.Confidence = StateSuspect, 0.85
		l.EvidenceRefs = append(l.EvidenceRefs, "anchor:unresolved")
	case in.AnchorState == model.AnchorDrifted:
		l.State, l.Confidence = StateSuspect, 0.75
		l.EvidenceRefs = append(l.EvidenceRefs, "anchor:drifted")
	case in.Active && in.AnchorState == model.AnchorResolved && in.CommitDistance != nil && *in.CommitDistance == 0:
		l.State, l.Confidence = StateCurrent, 0.80
		l.EvidenceRefs = append(l.EvidenceRefs, "git:head-equals-anchor")
	default:
		l.State, l.Confidence = StateUnknown, 0.40
		l.EvidenceRefs = append(l.EvidenceRefs, "evidence:insufficient")
	}
	l.MachineState = l.State
	return l
}

// EntryLivenessStatus 由**条目 status** 推导 liveness 状态（条目级映射）。
//
// active→CURRENT / pending→SUSPECT / historical|deprecated→STALE / 其它→UNKNOWN。
//
// 这是「条目级」口径：文档级聚合状态不得连坐到同文档的其它条目
// （1 条 entry 级冲突把整篇文档打成 CONFLICT → 同文档的正常证据被连坐剔除）。
func EntryLivenessStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case model.StatusActive:
		return StateCurrent
	case model.StatusPending:
		return StateSuspect
	case model.StatusHistorical, model.StatusDeprecated:
		return StateStale
	default:
		return StateUnknown
	}
}

// EntryLivenessState 决定「某条目」**生效**的 liveness 状态。
//
// 口径（生产管道与离线扫描共用同一份实现，避免两边漂移）：
//   - 文档级 **CONFLICT 绝不连坐** → 用条目 status 映射（见 EntryLivenessStatus）：
//     冲突方保留，交给既有 A3 双面卡片逻辑；
//   - 文档级审计结论（STABLE/STALE）保留 → 资格门以它为准（那是显式的陈旧/稳定判定）；
//   - 文档级 UNKNOWN/NOT_COVERED 保留 → 中性（契约 §7：不加不减分）；
//   - 其余（CURRENT/SUSPECT 等机器判定）用条目 status 映射（更细粒度：文档里有
//     active 条目，不代表每个条目都当前）。
func EntryLivenessState(m Manifest, entryStatus string) string {
	switch m.Liveness.State {
	case StateStable, StateStale, StateUnknown, StateNotCovered:
		return m.Liveness.State
	case StateConflict:
		return EntryLivenessStatus(entryStatus)
	default:
		if s := EntryLivenessStatus(entryStatus); s != StateUnknown {
			return s
		}
		if m.Liveness.State != "" {
			return m.Liveness.State
		}
		return StateUnknown
	}
}

// HumanLabel 是 gov-labels.jsonl 的一条人工审计记录。
type HumanLabel struct {
	ProjectID         string   `json:"project_id"`
	DocPath           string   `json:"doc_path"`
	HumanLabel        string   `json:"human_label"`
	LabeledBy         string   `json:"labeled_by"`
	LabeledAt         string   `json:"labeled_at"`
	EvidenceRefs      []string `json:"evidence_refs"`
	ValidatedAtCommit string   `json:"validated_at_commit"`
	SupersededBy      string   `json:"superseded_by,omitempty"`
}

// ApplyHumanLabel 把人工标签叠加到 manifest；机器状态保留在 machine_state。
func (m *Manifest) ApplyHumanLabel(label HumanLabel) error {
	if m == nil {
		return fmt.Errorf("gov: nil manifest")
	}
	if label.HumanLabel != StateStable && label.HumanLabel != StateStale {
		return fmt.Errorf("gov: human_label must be STABLE or STALE, got %q", label.HumanLabel)
	}
	if strings.TrimSpace(label.LabeledBy) == "" || strings.TrimSpace(label.LabeledAt) == "" ||
		strings.TrimSpace(label.ValidatedAtCommit) == "" || len(label.EvidenceRefs) == 0 {
		return fmt.Errorf("gov: STABLE/STALE label requires labeled_by, labeled_at, evidence_refs, validated_at_commit")
	}
	if m.Liveness.MachineState == "" {
		m.Liveness.MachineState = m.Liveness.State
	}
	if m.Liveness.State != "" && m.Liveness.State != label.HumanLabel {
		if err := ValidateTransition(m.Liveness.State, label.HumanLabel); err != nil {
			return err
		}
	}
	m.Liveness.State = label.HumanLabel
	m.Liveness.Source = SourceHuman
	m.Liveness.Confidence = 1.0
	m.Liveness.HumanLabel = label.HumanLabel
	m.Liveness.LabeledBy = label.LabeledBy
	m.Liveness.LabeledAt = label.LabeledAt
	m.Liveness.EvidenceRefs = append([]string(nil), label.EvidenceRefs...)
	m.Liveness.ValidatedAtCommit = label.ValidatedAtCommit
	m.Liveness.SupersededBy = label.SupersededBy
	return m.Normalize()
}

// ValidateLiveness 校验状态、来源和 STABLE/STALE 审计要求。
func ValidateLiveness(l Liveness) error {
	switch l.State {
	case StateNotCovered, StateUnknown, StateCurrent, StateStable, StateSuspect, StateStale, StateConflict:
	default:
		return fmt.Errorf("gov: invalid liveness state %q", l.State)
	}
	if l.Source != SourceMachine && l.Source != SourceHuman {
		return fmt.Errorf("gov: invalid liveness source %q", l.Source)
	}
	if math.IsNaN(l.Confidence) || math.IsInf(l.Confidence, 0) || l.Confidence < 0 || l.Confidence > 1 {
		return fmt.Errorf("gov: liveness confidence out of range")
	}
	if l.State == StateStable {
		if l.Source != SourceHuman || l.LabeledBy == "" || l.LabeledAt == "" || l.ValidatedAtCommit == "" || len(l.EvidenceRefs) == 0 {
			return fmt.Errorf("gov: STABLE requires audited human label")
		}
	}
	if l.State == StateStale && l.Source == SourceHuman {
		if l.LabeledBy == "" || l.LabeledAt == "" || l.ValidatedAtCommit == "" || len(l.EvidenceRefs) == 0 {
			return fmt.Errorf("gov: human STALE requires audited label")
		}
	}
	if l.State == StateStale && l.Source == SourceMachine && len(l.EvidenceRefs) == 0 {
		return fmt.Errorf("gov: machine STALE requires evidence_refs")
	}
	return nil
}

var allowedTransitions = map[string]map[string]bool{
	StateNotCovered: {StateUnknown: true, StateCurrent: true, StateStable: true, StateSuspect: true, StateStale: true, StateConflict: true},
	StateUnknown:    {StateNotCovered: true, StateCurrent: true, StateStable: true, StateSuspect: true, StateStale: true, StateConflict: true},
	StateCurrent:    {StateUnknown: true, StateStable: true, StateSuspect: true, StateStale: true, StateConflict: true},
	StateStable:     {StateUnknown: true, StateCurrent: true, StateSuspect: true, StateStale: true, StateConflict: true},
	StateSuspect:    {StateUnknown: true, StateCurrent: true, StateStable: true, StateStale: true, StateConflict: true},
	StateStale:      {StateUnknown: true, StateCurrent: true, StateStable: true, StateConflict: true},
	StateConflict:   {StateUnknown: true, StateCurrent: true, StateStable: true, StateSuspect: true, StateStale: true},
}

// ValidateTransition 校验状态迁移；同状态幂等允许。
func ValidateTransition(from, to string) error {
	if from == to {
		return nil
	}
	if !allowedTransitions[from][to] {
		return fmt.Errorf("gov: invalid liveness transition %s -> %s", from, to)
	}
	return nil
}
