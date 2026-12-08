// Package prompt 承载 prompt-suite-v1 的版本化模板（route-v1 / gen-v2 / gen-v3 / gen-v4 / tpl-v1）。
// 硬约束：代码内模板与 prompts/prompt-suite-v1.md 逐字一致（占位符 {..}）；
// golden test 锁定装配结果，改模板必须升版本号并重跑 golden。
package prompt

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// 版本号（改任何 prompt 必须升版本并重跑 golden test）。
const (
	VersionRoute = "route-v1"
	VersionGen   = "gen-v2"
	VersionGenV3 = "gen-v3"
	VersionGenV4 = "gen-v4"
	VersionTpl   = "tpl-v1"
	// VersionNone 是「本轮未使用版本化 prompt」的显式标记（bare-llm / naive-rag
	// 基线不走 gen-v2/gen-v3/gen-v4 生成模板；trace 的 prompt_versions 也用 "none"）。
	// 结果行写 "none" 而不是配置里的 gen 版本，避免把基线臂误标成 gen-v2/gen-v3/gen-v4。
	VersionNone = "none"
)

// ---- route-v1 ----

// routeSystem 是 P1 路由的固定 system（全文固定）。
const routeSystem = `你是知识问答系统的路由组件。只输出 JSON，不要解释。
判断四项：①意图类型 factual|rule|status|compare|other
②所属项目：从[候选项目]中选 project_id，判断不了输出 null
③置信度 confidence（0.0-1.0）④歧义词 ambiguous_terms
输出格式：{"intent":"...","project_id":"...|null","confidence":0.0,"ambiguous_terms":[]}`

// routeUserTail 是 P1 路由 user 尾部模板。
const routeUserTail = `[候选项目] {project_list}
[对话历史] {recent_history_or_无}
[问题] {q}`

// RouteSystem 返回 route-v1 system。
func RouteSystem() string { return routeSystem }

// RouteUser 装配 route-v1 user。
func RouteUser(projectList, recentHistory, q string) string {
	return fill(routeUserTail, map[string]string{
		"project_list":        projectList,
		"recent_history_or_无": recentHistory,
		"q":                   q,
	})
}

// ---- gen-v2（当前生效）----
// 变更史：v1 把 [SourceRef] 当格式示范被照抄字面量（2026-11-28 根治为 v2"照抄证据行引用串"）。
// v3 beta（2026-11-30，实验二）曾追加"要点逐项覆盖/限定条件保留/逐字转写/证据使用纪律"四条硬约束，
// 配对回归判负（同题 183 行：judge 赢 4 输 33、facts 覆盖赢 5 输 39）——逐项重构挤丢次要点、
// 约束互相抢注意力，净退化。已回滚 v2；负结果留档 bench-results/full-enhanced-modeB-gen-v3-beta.jsonl。

// genL1 是 gen-v2 P2 生成的固定 system（全文固定）。
const genL1 = `你是知识问答 harness 的答题组件。硬约束：
1. 只依据[证据包]作答；证据不足就按[作答要求]保留或说明缺口，绝不编造。
2. 每个事实性断言句末必须标注引用：方括号内**照抄[证据包]证据行的 SourceRef 原值**（即证据行 "|" 分隔的第一段引用串，如 [proj-x/rules.structured#规则~0]）。"SourceRef"只是字段名；答案中禁止出现任何未替换的占位文本，引用必须是证据包里真实存在的引用串。引用内容必须能在证据原文中找到。
3. 证据标"⚠️历史结论"的，回答中必须提示时效风险。
4. 项目规则与通用规则冲突时按"项目优先"裁决，并注明覆盖了哪条。
输出：先结论后依据；引用按第 2 条（方括号包裹真实引用串）；末行输出 credit_notes: 列出实际使用的证据条目与存疑点。`

// genL1V3 是 gen-v3 单轴实验的固定 system。仅替换 gen-v2 的最后一段输出契约；
// 前 4 条硬约束与 gen-v2 逐字一致，不恢复旧 gen-v3 beta 的四约束堆叠。
//
// F1：证据核对段（①）只写**证据序号**（证据包行首编号），不写 SourceRef。
// 理由：引用抽取器按「答案文本里出现该 source_ref」判定引用，ledger 行若带
// SourceRef，「不用 N」的行会被计成真实引用（凭空多出引用 → 串扰/在场未用口径失真）。
// 答案段（②）仍按第 2 条照抄 SourceRef 原值，引用口径不变。
const genL1V3 = `你是知识问答 harness 的答题组件。硬约束：
1. 只依据[证据包]作答；证据不足就按[作答要求]保留或说明缺口，绝不编造。
2. 每个事实性断言句末必须标注引用：方括号内**照抄[证据包]证据行的 SourceRef 原值**（即证据行 "|" 分隔的第一段引用串，如 [proj-x/rules.structured#规则~0]）。"SourceRef"只是字段名；答案中禁止出现任何未替换的占位文本，引用必须是证据包里真实存在的引用串。引用内容必须能在证据原文中找到。
3. 证据标"⚠️历史结论"的，回答中必须提示时效风险。
4. 项目规则与通用规则冲突时按"项目优先"裁决，并注明覆盖了哪条。
输出格式（严格三段，不得增删段落）：
①证据核对：对[证据包]每条证据各输出一行「用 <证据序号>：<支撑了什么>」或「不用 <证据序号>：<原因>」，行数必须与证据包条数一致。
②结论与依据：先结论后依据；每个事实性断言句末标注引用（按第 2 条，方括号内照抄证据行 SourceRef 原值）。
③credit_notes: 列出实际使用的证据条目与存疑点。`

// genL1V4Rule 是 G1 唯一追加的“断言—证据边界”规则；gen-v4 不修改 gen-v2 正文。
const genL1V4Rule = `断言—证据边界：
1. 每个事实性断言、数字、日期、人名、版本、因果与来源归属都必须由当前证据直接支持；不得补充证据未给出的具体细节。
2. 引用只用于直接支撑当前断言；否定、弃答、背景说明不得堆叠不相关证据。
3. 证据支持的额外细节可以保留，但必须与断言一起引用；不得为了简短删除正确细节。
4. 解释项目例外或覆盖关系时可以引用 global 规则，但必须明确其与项目规则的关系。
5. 无法核验的断言应删除或明确标记“证据未说明/无法确认”，不得当作事实陈述。`

// genL1V4 在 gen-v2 system 末尾以单个换行追加唯一规则；user(L2-L6) 共用 gen-v2 装配。
const genL1V4 = genL1 + "\n" + genL1V4Rule

// genL2 项目块模板。
const genL2 = `[当前项目] {project_name}(id={project_id})｜范围 {scope}｜优先级：项目规则>部门>集团`

// genL3 few-shot 冻结位（评测期填 1–2 例后锁定）。
const genL3 = `[few-shot 示例位 · eval-freeze]`

// genL4Header 证据包头。
const genL4Header = `[证据包] 共 {n} 条（SourceRef｜状态｜来源｜正文）`

// genL4Line 证据包行模板。
const genL4Line = `{idx}. {source_ref} | {status} | {source_type} | {text}`

// genL5Header 对话历史头（客户端注入）。
const genL5Header = `[对话历史]（仅作语境参考，证据以上方[证据包]为准）`

// genL6 问题 + 动作指令（A0/A1 两态）。
const genL6 = `[问题] {q}
[作答要求] {directive}`

// 动作指令措辞（A0 / A1）。
const (
	directiveA0 = "直接作答。"
	directiveA1 = "作答，但必须明确标注保留与不确定来源。"
)

// L4Format 选择 L4 证据包呈现结构；只影响 prompt 副本，不改变证据集合或顺序。
const (
	L4FormatBaseline   = "baseline"
	L4FormatMetaHeader = "meta_header"
	L4FormatMetaRole   = "meta_role"
)

// EvidenceOrder 选择 L4 证据包顺序；只影响 prompt 副本，不改变证据集合。
const (
	EvidenceOrderFuseDesc      = "fuse_desc"
	EvidenceOrderStatusGrouped = "status_grouped"
	EvidenceOrderDomainGrouped = "domain_grouped"
)

// Evidence 是 L4 证据包中的一条。ProjectID/Conflict/Fuse/OriginalIndex 是可选元数据；
// baseline 不渲染 ProjectID/Conflict，meta_header/meta_role 按 L4Format 渲染。
type Evidence struct {
	SourceRef     string
	Status        string // 原始 status（内部）
	SourceType    string
	Text          string
	ProjectID     string
	Conflict      bool
	Fuse          float64
	OriginalIndex int
}

// ValidEvidenceOrder 判定 G2 证据顺序策略是否受支持。空值由配置层兜底为 fuse_desc。
func ValidEvidenceOrder(order string) bool {
	switch order {
	case EvidenceOrderFuseDesc, EvidenceOrderStatusGrouped, EvidenceOrderDomainGrouped:
		return true
	default:
		return false
	}
}

// ValidL4Format 判定 L4 呈现结构是否受支持。空值由配置层兜底为 baseline。
func ValidL4Format(format string) bool {
	switch format {
	case L4FormatBaseline, L4FormatMetaHeader, L4FormatMetaRole:
		return true
	default:
		return false
	}
}

// OrderEvidence 返回排序后的证据副本，不修改入参。空策略保持原始顺序；非法策略
// 按 fuse_desc 处理，避免静默改变证据集合。所有策略最终以 SourceRef/OriginalIndex
// 稳定决胜，确保同分可复现。
func OrderEvidence(evidence []Evidence, order, primaryProject string) []Evidence {
	ordered := append([]Evidence(nil), evidence...)
	switch order {
	case "":
		return ordered
	case EvidenceOrderStatusGrouped:
		sort.SliceStable(ordered, func(i, j int) bool {
			a, b := ordered[i], ordered[j]
			if bandA, bandB := evidenceBand(a.Fuse), evidenceBand(b.Fuse); bandA != bandB {
				return bandA > bandB
			}
			if rankA, rankB := evidenceStatusRank(a.Status), evidenceStatusRank(b.Status); rankA != rankB {
				return rankA < rankB
			}
			return evidenceLess(a, b)
		})
	case EvidenceOrderDomainGrouped:
		groups := make(map[string][]Evidence)
		maxFuse := make(map[string]float64)
		for _, e := range ordered {
			key := evidenceGroupKey(e)
			groups[key] = append(groups[key], e)
			if current, ok := maxFuse[key]; !ok || e.Fuse > current {
				maxFuse[key] = e.Fuse
			}
		}
		keys := make([]string, 0, len(groups))
		for key := range groups {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			a, b := keys[i], keys[j]
			if primaryProject != "" {
				if a == primaryProject && b != primaryProject {
					return true
				}
				if b == primaryProject && a != primaryProject {
					return false
				}
			}
			if maxFuse[a] != maxFuse[b] {
				return maxFuse[a] > maxFuse[b]
			}
			return a < b
		})
		ordered = ordered[:0]
		for _, key := range keys {
			group := groups[key]
			sort.SliceStable(group, func(i, j int) bool { return evidenceLess(group[i], group[j]) })
			ordered = append(ordered, group...)
		}
	default:
		sort.SliceStable(ordered, func(i, j int) bool { return evidenceLess(ordered[i], ordered[j]) })
	}
	return ordered
}

// EvidenceOrderDiff 比较原始 fuse 顺序与 prompt 顺序，返回位置发生变化的数量及
// 按 prompt 顺序排列的 SourceRef。OriginalIndex 由调用方填充，用于识别同 SourceRef 的多版本。
func EvidenceOrderDiff(original, ordered []Evidence) (int, []string) {
	changed := make([]string, 0)
	for i := range ordered {
		if i >= len(original) || ordered[i] != original[i] {
			changed = append(changed, ordered[i].SourceRef)
		}
	}
	if len(original) > len(ordered) {
		for _, e := range original[len(ordered):] {
			changed = append(changed, e.SourceRef)
		}
	}
	return len(changed), changed
}

func evidenceLess(a, b Evidence) bool {
	if a.Fuse != b.Fuse {
		return a.Fuse > b.Fuse
	}
	if a.SourceRef != b.SourceRef {
		return a.SourceRef < b.SourceRef
	}
	return a.OriginalIndex < b.OriginalIndex
}

func evidenceBand(fuse float64) float64 {
	return math.Floor(fuse*20) / 20
}

func evidenceStatusRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case model.StatusActive, "current":
		return 0
	case model.StatusPending:
		return 1
	case model.StatusHistorical, model.StatusDeprecated:
		return 2
	default:
		return 3
	}
}

func evidenceGroupKey(e Evidence) string {
	if e.ProjectID != "" {
		return e.ProjectID
	}
	if i := strings.IndexByte(e.SourceRef, '/'); i >= 0 {
		return e.SourceRef[:i]
	}
	return e.SourceRef
}

// Turn 是 L5 对话历史中的一轮。
type Turn struct {
	Q string
	A string
}

// StatusLabel 把内部 status 映射为 L4 展示标签（⚠️历史结论 触发 gen L1 规则 3）。
func StatusLabel(status string) string {
	switch status {
	case model.StatusActive:
		return "当前生效"
	case model.StatusPending:
		return "待确认"
	case model.StatusHistorical:
		return "⚠️历史结论"
	case model.StatusDeprecated:
		return "已失效"
	default:
		return status
	}
}

// EvidenceRole 返回确定性的展示角色；只用于 L4 展示，不参与排序、credit 或动作。
func EvidenceRole(e Evidence) string {
	if e.Conflict {
		return "CONFLICT_SIDE"
	}
	switch strings.ToLower(strings.TrimSpace(e.Status)) {
	case model.StatusActive:
		return "CURRENT"
	case model.StatusHistorical, model.StatusDeprecated:
		return "HISTORICAL"
	default:
		return "BACKGROUND"
	}
}

// ValidGenVersion 判定生成 prompt 版本是否受支持。
func ValidGenVersion(version string) bool {
	return version == VersionGen || version == VersionGenV3 || version == VersionGenV4
}

// GenL1 返回 gen-v2 system（L1）。
func GenL1() string { return genL1 }

// GenL2 装配 L2 项目块。
func GenL2(projectName, projectID, scope string) string {
	return fill(genL2, map[string]string{
		"project_name": projectName, "project_id": projectID, "scope": scope,
	})
}

// GenL3 返回 L3 few-shot 冻结位。
func GenL3() string { return genL3 }

// GenL4 装配 baseline L4 证据包（含编号列表），保持历史调用方字节不变。
func GenL4(evidence []Evidence) string {
	return GenL4WithFormat(evidence, L4FormatBaseline)
}

// GenL4WithFormat 按 baseline/meta_header/meta_role 装配 L4；非法格式 fail-closed 返回空串。
func GenL4WithFormat(evidence []Evidence, format string) string {
	if format == "" {
		format = L4FormatBaseline
	}
	if !ValidL4Format(format) {
		return ""
	}
	var b strings.Builder
	b.WriteString(fill(genL4Header, map[string]string{"n": fmt.Sprintf("%d", len(evidence))}))
	for i, e := range evidence {
		b.WriteString("\n")
		if format == L4FormatBaseline {
			b.WriteString(fill(genL4Line, map[string]string{
				"idx":         fmt.Sprintf("%d", i+1),
				"source_ref":  e.SourceRef,
				"status":      StatusLabel(e.Status),
				"source_type": e.SourceType,
				"text":        e.Text,
			}))
			continue
		}
		projectID := e.ProjectID
		if projectID == "" {
			projectID = "-"
		}
		fmt.Fprintf(&b, "%d. SourceRef: %s\n   ", i+1, e.SourceRef)
		if format == L4FormatMetaRole {
			fmt.Fprintf(&b, "role: %s | ", EvidenceRole(e))
		}
		fmt.Fprintf(&b, "status: %s | source_type: %s | project_id: %s | conflict: %t\n   %s",
			StatusLabel(e.Status), e.SourceType, projectID, e.Conflict, e.Text)
	}
	return b.String()
}

// GenL5 装配 L5 对话历史。超长时保留首轮与末两轮，中间标 […已省略…]。
func GenL5(history []Turn, maxTurns int) string {
	var b strings.Builder
	b.WriteString(genL5Header)
	writeTurn := func(t Turn) {
		b.WriteString(fmt.Sprintf("\n用户: %s\n助手: %s", t.Q, t.A))
	}
	if len(history) == 0 {
		b.WriteString("\n用户: 无\n助手: 无")
		return b.String()
	}
	if maxTurns <= 0 {
		maxTurns = 4
	}
	if len(history) <= maxTurns {
		for _, t := range history {
			writeTurn(t)
		}
		return b.String()
	}
	// 保留首轮 + 末两轮，中间插省略标记
	writeTurn(history[0])
	b.WriteString("\n[…已省略…]")
	for _, t := range history[len(history)-2:] {
		writeTurn(t)
	}
	return b.String()
}

// GenL6 装配 L6（A0/A1 两态）。
func GenL6(q string, action string) string {
	directive := directiveA0
	if action == "A1" {
		directive = directiveA1
	}
	return fill(genL6, map[string]string{"q": q, "directive": directive})
}

// AssembleGen 装配完整 gen-v2 P2 消息：system=L1，user=L2+L3+L4+L5+L6。
// 保留为 gen-v2 兼容入口；新调用应显式使用 AssembleGenWithVersion。
func AssembleGen(projectName, projectID, scope, q, action string, evidence []Evidence, history []Turn, maxHistory int) (system, user string) {
	return AssembleGenWithVersion(VersionGen, projectName, projectID, scope, q, action, evidence, history, maxHistory)
}

// AssembleGenWithVersion 按受支持的版本装配完整 P2 消息，L4 固定为 baseline。
// version 为空时兼容默认 gen-v2；非法版本 fail-closed 返回空消息，调用方不得继续生成。
func AssembleGenWithVersion(version, projectName, projectID, scope, q, action string, evidence []Evidence, history []Turn, maxHistory int) (system, user string) {
	return AssembleGenWithVersionAndL4Format(version, L4FormatBaseline, projectName, projectID, scope, q, action, evidence, history, maxHistory)
}

// AssembleGenWithVersionAndL4Format 按受支持的版本与 L4 格式装配完整 P2 消息。
// version/l4Format 为空时分别兼容默认 gen-v2/baseline；任一非法值 fail-closed 返回空消息。
func AssembleGenWithVersionAndL4Format(version, l4Format, projectName, projectID, scope, q, action string, evidence []Evidence, history []Turn, maxHistory int) (system, user string) {
	if version == "" {
		version = VersionGen
	}
	if l4Format == "" {
		l4Format = L4FormatBaseline
	}
	if !ValidGenVersion(version) || !ValidL4Format(l4Format) {
		return "", ""
	}
	if version == VersionGenV3 {
		system = genL1V3
	} else if version == VersionGenV4 {
		system = genL1V4
	} else {
		system = genL1
	}
	parts := []string{
		GenL2(projectName, projectID, scope),
		genL3,
		GenL4WithFormat(evidence, l4Format),
		GenL5(history, maxHistory),
		GenL6(q, action),
	}
	user = strings.Join(parts, "\n")
	return system, user
}

// fill 用给定键值单次替换模板中的 {key} 占位符；替换值不再参与后续替换。
func fill(tmpl string, kv map[string]string) string {
	if len(kv) == 0 {
		return tmpl
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, "{"+k+"}", kv[k])
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

// ---- tpl-v1（全部零 LLM 升级模板）----

// TplA1Tail A1 答案尾部保留措辞。
const TplA1Tail = `以上答案存在保留：{lowest_signal}信号不足，建议核实{missing_aspect}。`

// A1Tail 装配 A1 尾部。
func A1Tail(lowestSignal, missingAspect string) string {
	return fill(TplA1Tail, map[string]string{"lowest_signal": lowestSignal, "missing_aspect": missingAspect})
}

// TplA2Attribution A2 归属低分支。
const TplA2Attribution = `这个问题是关于「{project_a}」还是「{project_b}」的？还是其他项目？`

// A2Attribution 装配归属澄清。
func A2Attribution(projectA, projectB string) string {
	return fill(TplA2Attribution, map[string]string{"project_a": projectA, "project_b": projectB})
}

// TplA2Temporal A2 时效低分支。
const TplA2Temporal = `该规则有 {旧版}(已过期) 与 {新版}(待确认) 两版，以哪版为准？`

// A2Temporal 装配时效澄清。
func A2Temporal(oldV, newV string) string {
	return fill(TplA2Temporal, map[string]string{"旧版": oldV, "新版": newV})
}

// TplA2Scope A2 范围低分支。
const TplA2Scope = `只查到通用规则，「{project}」内有无专属约定？`

// A2Scope 装配范围澄清。
func A2Scope(project string) string {
	return fill(TplA2Scope, map[string]string{"project": project})
}

// TplA2Evidence A2 证据缺分支。
const TplA2Evidence = `关于该问题，知识库缺 {缺失面}，能否补充背景或换种问法？`

// A2Evidence 装配证据缺澄清。
func A2Evidence(missing string) string {
	return fill(TplA2Evidence, map[string]string{"缺失面": missing})
}

// TplA3Header A3 冲突卡片头。
const TplA3Header = `检测到规则冲突，请确认以哪条为准：`

// TplA3Side A3 单边行。
const TplA3Side = `{side}：{摘录}（{来源}，{日期}，{状态}）  [用{side}]`

// TplA3Footer A3 尾。
const TplA3Footer = `[都不对，我来补充]`

// A3Side 装配 A3 一边（side=甲/乙）。
func A3Side(side, quote, source, date, status string) string {
	return fill(TplA3Side, map[string]string{
		"side": side, "摘录": quote, "来源": source, "日期": date, "状态": status,
	})
}

// TplA4 A4 缺口登记模板。
const TplA4 = `知识库中无可靠依据回答该问题（未编造）。已登记知识缺口 #GAP-{id}，补充材料后可重新提问。`

// A4Gap 装配 A4 缺口（id 为缺口编号）。
func A4Gap(id string) string {
	return fill(TplA4, map[string]string{"id": id})
}
