// Package slots implements deterministic conflict-aware final-slot reservation.
//
// The package is deliberately pure: it only consumes runtime-observable candidate
// metadata and never reads benchmark truth, manifests, labels, or network state.
// Reservation is a shadow calculation; callers must not use its output to mutate
// the baseline evidence set unless a later contract explicitly enables that.
//
// # 口径（计数与比较）
//
// 所有「集合」口径统一为 **distinct ref**（按首次出现顺序去重）：
//
//   - BaselineRefs：baseline top-k 的 distinct ref 列表（比较口径）。
//   - RawBaselineRefs：未去重的原始 top-k 切片（仅记账用）。
//   - SelectedRefs：保留结果，distinct 且不超过 top-k。
//
// 这样「无相关冲突时 SelectedRefs 与 baseline top-k 逐字一致」在去重口径下成立，
// 线上/离线两侧比较时也必须用同一口径（见 gov-bench-v2 slot shadow 报告）。
//
// # 相关性（§4.3 + §8 允许的扩展）
//
// 契约 §4.3 的充分条件（强标识符命中 / 至少 2 个 CJK bigram 命中）仍然成立。
// 契约 §8 允许「降低阈值或增加 text 特征」，本实现追加了三类**纯运行时**特征，
// 它们都不读取题集真值：
//
//  1. 强标识符命中：token 长度 ≥ 8 或含 `_`/`.`/`/`；
//  2. 中文**短语**命中：query 中连续命中的 CJK 二元组游程 ≥ 2（散落的单字重合
//     不算命中，避免「配置/连接」这类通用词把目录清单类条目误判为相关）；
//  3. 标识符前缀命中：query 的短标识符是候选 ref 中强标识符的前缀
//     （例：query 说 "STUB"，候选 ref 是 ".../STUB_AND_MEDIA_AUDIT_REPORT.md"）。
//
// 元问题措辞（§4.1 的模板措辞）本身没有区分度：排除集由**模板短语分词**生成，
// 除模板词外还覆盖模板内部的相邻 bigram（如「文档|冲突」的「档冲」）。只回声模板
// 措辞的候选证据为 0（相关性归零），不会凭更长的「短语命中」压过真实标识符。
//
// 另外，参与可观测冲突关系的冲突条目会**继承其文档的相关性**（文档级相关性上界）：
// 冲突伙伴可能根本没进候选池（未召回），此时同文档内其它参与冲突关系的条目是
// 该文档可观测的冲突面，保留它们才不至于把真冲突的同文档条目挤出槽位。
// 该继承**只影响保留（槽位）决策**，不构成任何关系声明：关系仍然只来自
// ConflictWith（伙伴缺席 → partner_not_admitted → fail-open，不伪造自冲突）。
//
// # 保留口径（无关侧不进保留集）
//
// 与 query 无关的冲突伙伴（关系侧但 effective relevance = 0）**不进入保留集**：
// 既不被关系保留，**也不会**在「剩余槽位按 score 补齐」阶段因分数高被加回来
// （否则该口径只在关系阶段成立、在补齐阶段失效）。这类侧一律记 reason code
// `off_topic_conflict_side` 供报告披露。
package slots

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Yorha9e/qaq-agent/internal/recall"
)

const (
	ActionA3           = "A3"
	ActionA4           = "A4"
	ActionA3NotReady   = "A3_NOT_READY"
	reasonNotMeta      = "not_conflict_meta"
	reasonNoRelevant   = "no_relevant_conflict"
	reasonRelevant     = "relevant_conflict"
	reasonRequiredCap  = "required_exceeds_top_k"
	reasonDualReady    = "conflict_dual_ready"
	reasonNotDualReady = "conflict_not_dual_ready"
	// reasonAmbiguousEntryID：同一 entryID 有多个候选所有者，关系按确定性规则
	// 取首个所有者（score desc / ref asc）并记录该 reason code 供报告披露。
	reasonAmbiguousEntryID = "ambiguous_entry_id"
	// reasonAmbiguousOwnerEntry：所有者候选带多个 entryID，且对侧未指明具体
	// entry，无法确定真实 (owner entry, partner entry) 对 → fail-open。
	reasonAmbiguousOwnerEntry = "ambiguous_owner_entry"
	// reasonOffTopicSide：关系被判定相关，但其中一侧与 query 无关（词面无命中），
	// 该侧不进入保留集——保留它只会把无关条目塞进最终槽位（§6.3 noise 目标）。
	// 该侧在补齐阶段同样被跳过（统一口径：无关侧不进保留集）。
	reasonOffTopicSide = "off_topic_conflict_side"
)

var conflictMetaPattern = regexp.MustCompile(`面对这组文档冲突|文档间应如何处理|应返回什么动作|冲突.*(动作|处理|呈现|确认)|(动作|处理|呈现|确认).*冲突`)

// metaArtifactPhrases 是契约 §4.1 的元问题措辞模板。
//
// 排除集由**模板短语分词**生成：除了模板词本身（文档/冲突/动作/处理/呈现/确认/
// 返回/什么/如何/面对/这组），还包含模板内部的**相邻 bigram**（如「文档|冲突」的
// 「档冲」、「冲突|应返回」的「突应」）。
//
// 为什么必须覆盖相邻 bigram：候选若只回声模板措辞（如正文里写「文档冲突」），
// 它的短语命中长度会盖过真实标识符——强标识符命中才 3+n，回声能到 2+n，
// 于是「回声」排在「真命中」前面。相邻 bigram 计入排除集后，回声的证据为 0，
// 相关性直接归零，不再干扰排序。
var metaArtifactPhrases = []string{
	"面对这组文档冲突",
	"文档间应如何处理",
	"应返回什么动作",
	"冲突应返回",
	"冲突",
	"动作",
	"处理",
	"呈现",
	"确认",
	"返回",
	"什么",
	"如何",
}

var metaArtifactTokens = buildMetaArtifacts()

func buildMetaArtifacts() map[string]bool {
	out := make(map[string]bool, len(metaArtifactPhrases)*8)
	for _, phrase := range metaArtifactPhrases {
		for _, token := range recall.Tokenize(phrase) {
			out[token] = true
		}
	}
	return out
}

// Candidate is the runtime-observable view of one admitted evidence candidate.
// Score is the final baseline ordering score (pipeline fuse score).
type Candidate struct {
	Ref          string
	Doc          string
	EntryIDs     []string
	Conflict     bool
	ConflictWith []string
	Score        float64
	Text         string
}

// Relation is one entry-level conflict relation whose two sides are admitted.
type Relation struct {
	ID        string
	LeftRef   string
	RightRef  string
	LeftDoc   string
	RightDoc  string
	Relevance float64
}

// RelationDecision is the relation-level shadow readiness record.
type RelationDecision struct {
	RelationID string  `json:"relation_id"`
	LeftRef    string  `json:"left_ref"`
	RightRef   string  `json:"right_ref"`
	LeftDoc    string  `json:"left_doc"`
	RightDoc   string  `json:"right_doc"`
	Relevance  float64 `json:"relevance"`
	DualReady  bool    `json:"dual_ready"`
}

// Decision is the shadow decision. It intentionally contains no truth-derived
// identity, precision, or ground-truth fields.
type Decision struct {
	PredictedAction        string             `json:"predicted_action"`
	DeliverableAction      string             `json:"deliverable_action"`
	PredictedConflictPairs []string           `json:"predicted_conflict_pairs"`
	Relations              []RelationDecision `json:"relations"`
	ReservedRefs           []string           `json:"reserved_refs"`
	DisplacedRefs          []string           `json:"displaced_refs"`
	UnsatisfiedRelations   []string           `json:"unsatisfied_relations"`
	RelationLookups        int                `json:"relation_lookups"`
	ReasonCodes            []string           `json:"reason_codes"`
}

// SlotShadow carries both the baseline and the hypothetical reserved selection.
// Decision.ReservedRefs are refs added by reservation; Decision.DisplacedRefs
// are baseline refs removed by reservation.
//
// BaselineRefs is the distinct-ref counting basis (comparison basis);
// RawBaselineRefs keeps the un-deduplicated top-k slice for bookkeeping only.
// Round records which retrieval round the shadow was computed from
// ("initial" / "supplement"), so the shadow always describes the same pool as
// the evidence the turn finally answers with.
type SlotShadow struct {
	BaselineRefs    []string `json:"baseline_refs"`
	RawBaselineRefs []string `json:"raw_baseline_refs,omitempty"`
	SelectedRefs    []string `json:"selected_refs"`
	Round           string   `json:"round,omitempty"`
	Decision        Decision `json:"decision"`
}

// IsConflictMetaQuery mirrors the deterministic v1/v3 surface rule. It is a
// scope gate for shadow computation only and must not drive the online action.
func IsConflictMetaQuery(query string) bool {
	return conflictMetaPattern.MatchString(query)
}

// UniqueRefs returns the distinct refs of refs, preserving first-appearance
// order. It is the single counting basis shared by the pipeline and the
// offline slot-shadow report.
func UniqueRefs(refs []string) []string {
	out := make([]string, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, ref)
	}
	return out
}

// BuildRelations returns stable, de-duplicated entry-level relations using only
// candidates in the supplied admitted pool. Malformed or one-sided metadata is
// omitted; Reserve records the corresponding fail-open reason codes.
func BuildRelations(candidates []Candidate) []Relation {
	relations, _, _ := buildRelations(candidates)
	return relations
}

// Reserve computes a hypothetical final top-k selection without mutating its
// inputs. baselineRefs is the baseline top-k in its original order (duplicates
// are removed on the distinct-ref basis). The returned selection is
// de-duplicated and never exceeds topK.
func Reserve(query string, candidates []Candidate, baselineRefs []string, topK int) ([]string, Decision) {
	if topK < 0 {
		topK = 0
	}
	baseline := UniqueRefs(baselineRefs)
	if len(baseline) > topK {
		baseline = baseline[:topK]
	}
	decision := emptyDecision()
	if !IsConflictMetaQuery(query) {
		decision.ReasonCodes = []string{reasonNotMeta}
		return baseline, decision
	}

	relations, lookups, reasons := buildRelations(candidates)
	decision.RelationLookups = lookups
	for _, reason := range reasons {
		addReason(&decision, reason)
	}

	// 候选自身相关性（词面）。同一 ref 可能有多个版本，取最大值。
	selfRelevance := make(map[string]float64, len(candidates))
	// 文档级相关性上界：文档里任一条目与 query 相关 → 该文档被本题指向。
	docRelevance := make(map[string]float64, len(candidates))
	for _, candidate := range candidates {
		relevance := candidateRelevance(query, candidate)
		if relevance > selfRelevance[candidate.Ref] {
			selfRelevance[candidate.Ref] = relevance
		}
		doc := candidateDoc(candidate)
		if relevance > docRelevance[doc] {
			docRelevance[doc] = relevance
		}
	}
	// 只有「参与了可观测冲突关系」的冲突条目才继承文档级相关性：
	// 冲突伙伴可能根本没进候选池（伙伴未召回），此时同文档内其它**参与冲突关系**的
	// 条目就是该文档可观测的冲突面，保留它们才不至于把真冲突的同文档条目挤出槽位。
	// 不参与任何可观测关系的条目不继承（避免把顺带提到的文档里的无关条目拉进来）。
	// 注意：该继承只影响**保留**，不构成关系声明（关系只来自 ConflictWith）。
	inRelation := make(map[string]bool, len(relations)*2)
	for _, relation := range relations {
		inRelation[relation.LeftRef] = true
		inRelation[relation.RightRef] = true
	}
	effective := make(map[string]float64, len(candidates))
	for _, candidate := range candidates {
		relevance := selfRelevance[candidate.Ref]
		if candidate.Conflict && inRelation[candidate.Ref] {
			if docRelevance[candidateDoc(candidate)] > relevance {
				relevance = docRelevance[candidateDoc(candidate)]
			}
		}
		if relevance > effective[candidate.Ref] {
			effective[candidate.Ref] = relevance
		}
	}

	relevant := make([]Relation, 0, len(relations))
	for _, relation := range relations {
		relation.Relevance = max(effective[relation.LeftRef], effective[relation.RightRef])
		if relation.Relevance > 0 {
			relevant = append(relevant, relation)
		}
	}
	// 关系**只**来自 ConflictWith 声明（伙伴必须在 admitted pool 内）。
	// 伙伴缺席时记 partner_not_admitted 并 fail-open，**不伪造任何关系**：
	// 同文档内两条各自与别的文档冲突的条目，并不互相冲突——把它们配成「自冲突」
	// 会让 relation 级 readiness / pair identity 变成假信号（例如 Q14 的真冲突
	// 伙伴未进池时，本该是 A3_NOT_READY）。
	sort.SliceStable(relevant, func(i, j int) bool {
		if relevant[i].Relevance != relevant[j].Relevance {
			return relevant[i].Relevance > relevant[j].Relevance
		}
		return relevant[i].ID < relevant[j].ID
	})

	if len(relevant) == 0 {
		decision.PredictedAction = ActionA4
		decision.DeliverableAction = ActionA3NotReady
		addReason(&decision, reasonNoRelevant)
		return baseline, decision
	}

	decision.PredictedAction = ActionA3
	addReason(&decision, reasonRelevant)
	decision.PredictedConflictPairs = make([]string, 0, len(relevant))
	for _, relation := range relevant {
		decision.PredictedConflictPairs = append(decision.PredictedConflictPairs, relation.ID)
	}

	required := make([]string, 0, topK)
	requiredSet := make(map[string]bool, topK)
	unsatisfied := make(map[string]bool)
	for _, relation := range relevant {
		// 只保留与 query 相关的一侧：把与 query 无关的伙伴条目塞进最终槽位
		// 只会引入噪声（契约 §6.3 的 noise 目标），且它并不改变冲突面的判定。
		sides := make([]string, 0, 2)
		for _, ref := range []string{relation.LeftRef, relation.RightRef} {
			if effective[ref] <= 0 {
				addReason(&decision, reasonOffTopicSide)
				continue
			}
			if requiredSet[ref] {
				continue
			}
			sides = append(sides, ref)
		}
		if len(sides) == 0 {
			continue
		}
		if len(required)+len(sides) > topK {
			unsatisfied[relation.ID] = true
			continue
		}
		for _, ref := range sides {
			requiredSet[ref] = true
			required = append(required, ref)
		}
	}
	if len(unsatisfied) > 0 {
		addReason(&decision, reasonRequiredCap)
	}

	// 无关的冲突伙伴（关系侧但与 query 无关）**不进入保留集**：
	// 既不被关系保留，也不会在补齐阶段因分数高被加回来——否则「无关侧不进保留集」
	// 这条口径只在关系阶段成立、在补齐阶段失效（自相矛盾）。
	offTopic := make(map[string]bool)
	for _, relation := range relations {
		for _, ref := range []string{relation.LeftRef, relation.RightRef} {
			if effective[ref] <= 0 {
				offTopic[ref] = true
			}
		}
	}

	// Required refs retain relation priority. Remaining slots use the contract's
	// deterministic score/ref order. Baseline refs absent from the candidate
	// slice are retained as a final compatibility fallback.
	ordered := append([]Candidate(nil), candidates...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Score != ordered[j].Score {
			return ordered[i].Score > ordered[j].Score
		}
		return ordered[i].Ref < ordered[j].Ref
	})
	selected := append([]string(nil), required...)
	selectedSet := make(map[string]bool, len(selected))
	for _, ref := range selected {
		selectedSet[ref] = true
	}
	for _, candidate := range ordered {
		if len(selected) >= topK {
			break
		}
		if candidate.Ref == "" || selectedSet[candidate.Ref] || offTopic[candidate.Ref] {
			continue
		}
		selectedSet[candidate.Ref] = true
		selected = append(selected, candidate.Ref)
	}
	for _, ref := range baseline {
		if len(selected) >= topK {
			break
		}
		if ref == "" || selectedSet[ref] || offTopic[ref] {
			continue
		}
		selectedSet[ref] = true
		selected = append(selected, ref)
	}

	baselineSet := make(map[string]bool, len(baseline))
	for _, ref := range baseline {
		baselineSet[ref] = true
	}
	for _, ref := range selected {
		if !baselineSet[ref] {
			decision.ReservedRefs = append(decision.ReservedRefs, ref)
		}
	}
	for _, ref := range baseline {
		if !selectedSet[ref] {
			decision.DisplacedRefs = append(decision.DisplacedRefs, ref)
		}
	}

	decision.Relations = make([]RelationDecision, 0, len(relevant))
	anyDual := false
	for _, relation := range relevant {
		dual := selectedSet[relation.LeftRef] && selectedSet[relation.RightRef]
		anyDual = anyDual || dual
		decision.Relations = append(decision.Relations, RelationDecision{
			RelationID: relation.ID,
			LeftRef:    relation.LeftRef,
			RightRef:   relation.RightRef,
			LeftDoc:    relation.LeftDoc,
			RightDoc:   relation.RightDoc,
			Relevance:  relation.Relevance,
			DualReady:  dual,
		})
		if unsatisfied[relation.ID] {
			decision.UnsatisfiedRelations = append(decision.UnsatisfiedRelations, relation.ID)
		}
	}
	if anyDual {
		decision.DeliverableAction = ActionA3
		addReason(&decision, reasonDualReady)
	} else {
		decision.DeliverableAction = ActionA3NotReady
		addReason(&decision, reasonNotDualReady)
	}
	return selected, decision
}

func emptyDecision() Decision {
	return Decision{
		PredictedConflictPairs: []string{},
		Relations:              []RelationDecision{},
		ReservedRefs:           []string{},
		DisplacedRefs:          []string{},
		UnsatisfiedRelations:   []string{},
		ReasonCodes:            []string{},
	}
}

// buildRelations builds entry-level conflict relations from the admitted pool.
//
// 一个候选可能带多个 entryID；此时「哪一条 entry 才是与伙伴冲突的那一条」不能靠
// 取首个 entry 猜——必须按真实 (owner entry, partner entry) 匹配对来建关系：
//
//   - 伙伴候选反向声明了本候选的某个 entryID → 该 entry 即 owner entry（互认）；
//   - 否则本候选只带一个 entryID → 该 entry 即 owner entry（无歧义）；
//   - 否则无法确定 → fail-open，记录 ambiguous_owner_entry。
//
// entryID 有多个候选所有者时按 score desc / ref asc 取首个所有者（确定性），
// 并记录 ambiguous_entry_id 供报告披露。
func buildRelations(candidates []Candidate) ([]Relation, int, []string) {
	entryOwners := make(map[string][]int)
	for i, candidate := range candidates {
		for _, entryID := range uniqueSortedStrings(candidate.EntryIDs) {
			if entryID != "" {
				entryOwners[entryID] = append(entryOwners[entryID], i)
			}
		}
	}

	relations := make([]Relation, 0)
	seen := make(map[string]bool)
	reasons := make(map[string]bool)
	referenced := make(map[string]bool)
	lookups := 0
	for i, candidate := range candidates {
		ownEntryIDs := uniqueSortedStrings(candidate.EntryIDs)
		for _, partnerID := range candidate.ConflictWith {
			if partnerID == "" {
				reasons["missing_relation"] = true
				continue
			}
			lookups++
			referenced[partnerID] = true
			owners, ok := entryOwners[partnerID]
			if !ok {
				reasons["partner_not_admitted"] = true
				continue
			}
			if len(owners) > 1 {
				reasons[reasonAmbiguousEntryID] = true
			}
			j := pickOwner(owners, candidates)
			other := candidates[j]
			if i == j || candidate.Ref == "" || other.Ref == "" || candidate.Ref == other.Ref {
				reasons["invalid_self_relation"] = true
				continue
			}
			if !candidate.Conflict || !other.Conflict {
				reasons["missing_conflict_flag"] = true
				continue
			}
			if len(ownEntryIDs) == 0 {
				reasons["missing_entry_id"] = true
				continue
			}
			ownerID, ok := ownerEntryID(ownEntryIDs, other.ConflictWith)
			if !ok {
				reasons[reasonAmbiguousOwnerEntry] = true
				continue
			}
			if ownerID == partnerID {
				reasons["invalid_self_relation"] = true
				continue
			}

			leftID, rightID := ownerID, partnerID
			left, right := candidate, other
			if rightID < leftID {
				leftID, rightID = rightID, leftID
				left, right = right, left
			}
			id := leftID + "|" + rightID
			if seen[id] {
				continue
			}
			seen[id] = true
			relations = append(relations, Relation{
				ID: id, LeftRef: left.Ref, RightRef: right.Ref,
				LeftDoc: left.Doc, RightDoc: right.Doc,
			})
		}
	}
	for _, candidate := range candidates {
		if !candidate.Conflict || len(candidate.ConflictWith) != 0 {
			continue
		}
		hasIncoming := false
		for _, entryID := range candidate.EntryIDs {
			if referenced[entryID] {
				hasIncoming = true
				break
			}
		}
		if !hasIncoming {
			reasons["missing_relation"] = true
		}
	}
	sort.SliceStable(relations, func(i, j int) bool { return relations[i].ID < relations[j].ID })
	outReasons := make([]string, 0, len(reasons))
	for reason := range reasons {
		outReasons = append(outReasons, reason)
	}
	sort.Strings(outReasons)
	return relations, lookups, outReasons
}

// pickOwner 在同一 entryID 的多个候选所有者中按 score desc / ref asc 取首个。
func pickOwner(owners []int, candidates []Candidate) int {
	best := owners[0]
	for _, idx := range owners[1:] {
		a, b := candidates[idx], candidates[best]
		if a.Score > b.Score {
			best = idx
			continue
		}
		if a.Score == b.Score && a.Ref < b.Ref {
			best = idx
		}
	}
	return best
}

// ownerEntryID 确定冲突关系里「属于本候选」的那一条 entryID。
// partnerDeclares 是对侧候选声明的伙伴 entryID 列表（可能为空）。
func ownerEntryID(ownEntryIDs []string, partnerDeclares []string) (string, bool) {
	mutual := make([]string, 0, 2)
	for _, own := range ownEntryIDs {
		for _, declared := range partnerDeclares {
			if own == declared {
				mutual = append(mutual, own)
				break
			}
		}
	}
	switch len(mutual) {
	case 1:
		return mutual[0], true
	case 0:
		if len(ownEntryIDs) == 1 {
			return ownEntryIDs[0], true
		}
		return "", false
	default:
		return "", false
	}
}

// candidateDoc 返回候选所属文档：优先用显式 Doc，否则取 ref 的文档前缀。
func candidateDoc(candidate Candidate) string {
	if candidate.Doc != "" {
		return candidate.Doc
	}
	if i := strings.IndexByte(candidate.Ref, '#'); i >= 0 {
		return candidate.Ref[:i]
	}
	return candidate.Ref
}

// candidateRelevance 计算 query 与候选条目的确定性相关性（0 = 不相关）。
//
// 特征（全部只依赖运行时可观测字段）：
//   - 强标识符命中：token 长度 ≥ 8 或含 `_`/`.`/`/`；
//   - 中文短语命中：query 中连续命中的 CJK 二元组游程 ≥ 2；
//   - 主题词命中：至少 2 个长度 ≥ 4 的非中文 token；
//   - 标识符前缀命中：query 的短标识符是候选强标识符的前缀。
func candidateRelevance(query string, candidate Candidate) float64 {
	queryTokens := recall.Tokenize(query)
	if len(queryTokens) == 0 {
		return 0
	}
	querySet := tokenSet(queryTokens)
	candidateSet := tokenSet(recall.Tokenize(candidate.Ref + "\n" + candidate.Text))
	if len(candidateSet) == 0 {
		return 0
	}
	strong, words := 0, 0
	for token := range querySet {
		if _, ok := candidateSet[token]; !ok {
			continue
		}
		if isStrongIdentifier(token) {
			strong++
			continue
		}
		if isTopicalWord(token) {
			words++
		}
	}
	phrase := matchedPhraseRun(queryTokens, candidateSet)
	switch {
	case strong > 0:
		return 3 + float64(strong)
	case phrase >= 2:
		return 2 + float64(phrase)
	case words >= 2:
		return 1 + float64(words)
	case words >= 1 && phrase >= 1:
		return 1 + float64(words) + float64(phrase)
	}
	if hasIdentifierPrefixMatch(querySet, candidateSet) {
		return 2.5
	}
	return 0
}

// matchedPhraseRun 返回 query 中「连续命中候选」的 CJK 二元组最长游程长度。
// 散落的单字重合不算命中；元问题措辞（含模板相邻 bigram）不计入证据——
// 只有**含非模板证据**的游程才计数（纯回声游程证据为 0，直接不计）。
func matchedPhraseRun(queryTokens []string, candidateSet map[string]struct{}) int {
	best, run, evidence := 0, 0, 0
	for _, token := range queryTokens {
		if isCJKBigram(token) {
			if _, ok := candidateSet[token]; ok {
				run++
				if !metaArtifactTokens[token] {
					evidence++
				}
				if evidence > 0 && run > best {
					best = run
				}
				continue
			}
		}
		run, evidence = 0, 0
	}
	return best
}

// hasIdentifierPrefixMatch 判断 query 的短标识符是否是候选强标识符的前缀。
func hasIdentifierPrefixMatch(querySet, candidateSet map[string]struct{}) bool {
	for token := range querySet {
		if utf8.RuneCountInString(token) < 4 || isCJKBigram(token) || isNumericToken(token) {
			continue
		}
		for candidateToken := range candidateSet {
			if !isStrongIdentifier(candidateToken) {
				continue
			}
			if strings.HasPrefix(candidateToken, token) {
				return true
			}
		}
	}
	return false
}

func tokenSet(tokens []string) map[string]struct{} {
	out := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		if token != "" {
			out[token] = struct{}{}
		}
	}
	return out
}

func isStrongIdentifier(token string) bool {
	return utf8.RuneCountInString(token) >= 8 || strings.ContainsAny(token, "_./")
}

// isTopicalWord 判断 token 是否是有区分度的主题词：非中文二元组、非纯数字、
// 长度 ≥ 4、且不是元问题措辞。
func isTopicalWord(token string) bool {
	if isCJKBigram(token) || isNumericToken(token) {
		return false
	}
	if utf8.RuneCountInString(token) < 4 {
		return false
	}
	return !metaArtifactTokens[token]
}

func isNumericToken(token string) bool {
	if token == "" {
		return false
	}
	for _, r := range token {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isCJKBigram(token string) bool {
	runes := []rune(token)
	if len(runes) != 2 {
		return false
	}
	return unicode.Is(unicode.Han, runes[0]) && unicode.Is(unicode.Han, runes[1])
}

func uniqueSortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	n := 0
	for _, value := range out {
		if value == "" || (n > 0 && out[n-1] == value) {
			continue
		}
		out[n] = value
		n++
	}
	return out[:n]
}

func addReason(decision *Decision, reason string) {
	for _, existing := range decision.ReasonCodes {
		if existing == reason {
			return
		}
	}
	decision.ReasonCodes = append(decision.ReasonCodes, reason)
	sort.Strings(decision.ReasonCodes)
}
