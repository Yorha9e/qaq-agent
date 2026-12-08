package slots

import (
	"reflect"
	"testing"
)

const slotConflictQuery = "面对这组文档冲突，应返回什么动作？请处理 timeout_config。"

func slotCandidate(ref, doc string, score float64, entryIDs []string, conflict bool, conflictWith []string, text string) Candidate {
	return Candidate{
		Ref: ref, Doc: doc, Score: score, EntryIDs: entryIDs,
		Conflict: conflict, ConflictWith: conflictWith, Text: text,
	}
}

func assertRefs(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("refs mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func hasString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestIsConflictMetaQuerySurface(t *testing.T) {
	for _, query := range []string{
		"面对这组文档冲突，请确认",
		"文档间应如何处理？",
		"应返回什么动作？",
		"冲突后应呈现什么？",
		"请处理这组冲突",
	} {
		if !IsConflictMetaQuery(query) {
			t.Errorf("expected conflict_meta surface for %q", query)
		}
	}
	for _, query := range []string{"当前超时是多少", "请总结文档", "冲突条款的原文是什么"} {
		if IsConflictMetaQuery(query) {
			t.Errorf("unexpected conflict_meta surface for %q", query)
		}
	}
}

// §7.1 无冲突：输出必须与 baseline 逐字一致。
func TestReserveNoConflictBaselineUnchanged(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, false, nil, "timeout_config 当前规则"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, false, nil, "timeout_config 另一条规则"),
	}
	baseline := []string{"a.md#~0", "b.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 2)
	assertRefs(t, got, baseline)
	if decision.PredictedAction != ActionA4 || decision.DeliverableAction != ActionA3NotReady {
		t.Fatalf("no relevant relation must predict A4/A3_NOT_READY: %+v", decision)
	}
	if !hasString(decision.ReasonCodes, reasonNoRelevant) {
		t.Fatalf("missing no_relevant_conflict reason: %+v", decision)
	}
}

// §7.2 单侧冲突：伙伴不在 admitted pool，fail-open 到 baseline。
func TestReserveOneSidedConflictFailsOpen(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"missing"}, "timeout_config 甲方"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, false, nil, "timeout_config 乙方"),
	}
	baseline := []string{"a.md#~0", "b.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 2)
	assertRefs(t, got, baseline)
	if len(decision.Relations) != 0 || !hasString(decision.ReasonCodes, "partner_not_admitted") {
		t.Fatalf("one-sided relation must fail open with reason: %+v", decision)
	}
}

// §7.3 双侧文档在场但 conflict 条目未选中：只能保留具体 conflict ref，
// 不能把同文档的普通条目当成关系两侧。
func TestReserveUsesConflictEntriesNotMerelyDocuments(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#normal", "a.md", 1.0, []string{"an"}, false, nil, "timeout_config 普通条目"),
		slotCandidate("b.md#normal", "b.md", 0.95, []string{"bn"}, false, nil, "timeout_config 普通条目"),
		slotCandidate("a.md#conflict", "a.md", 0.8, []string{"ac"}, true, []string{"bc"}, "timeout_config 冲突甲方"),
		slotCandidate("b.md#conflict", "b.md", 0.7, []string{"bc"}, true, []string{"ac"}, "timeout_config 冲突乙方"),
	}
	baseline := []string{"a.md#normal", "b.md#normal"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 2)
	assertRefs(t, got, []string{"a.md#conflict", "b.md#conflict"})
	assertRefs(t, decision.ReservedRefs, []string{"a.md#conflict", "b.md#conflict"})
	assertRefs(t, decision.DisplacedRefs, baseline)
	if len(decision.Relations) != 1 || decision.Relations[0].LeftRef != "a.md#conflict" || decision.Relations[0].RightRef != "b.md#conflict" {
		t.Fatalf("relation must use exact conflict entries: %+v", decision.Relations)
	}
}

// §7.4 跨文档双侧槽位：关系双侧进入保留集，剩余槽位按 score/ref 补齐。
func TestReserveCrossDocumentDualSlots(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("fill.md#~0", "fill.md", 0.99, []string{"f1"}, false, nil, "timeout_config 填充"),
		slotCandidate("a.md#~0", "a.md", 0.8, []string{"a1"}, true, []string{"b1"}, "timeout_config 甲方"),
		slotCandidate("b.md#~0", "b.md", 0.7, []string{"b1"}, true, []string{"a1"}, "timeout_config 乙方"),
	}
	baseline := []string{"fill.md#~0", "a.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 3)
	assertRefs(t, got, []string{"a.md#~0", "b.md#~0", "fill.md#~0"})
	if len(decision.Relations) != 1 || !decision.Relations[0].DualReady || decision.DeliverableAction != ActionA3 {
		t.Fatalf("cross-document relation must be dual ready: %+v", decision)
	}
	assertRefs(t, decision.ReservedRefs, []string{"b.md#~0"})
}

// §7.5 自冲突单条目：同 entry/ref 指向自己不是合法关系。
func TestReserveSelfConflictSingleEntryRejected(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"a1"}, "timeout_config 自冲突"),
	}
	baseline := []string{"a.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 1)
	assertRefs(t, got, baseline)
	if len(decision.Relations) != 0 || !hasString(decision.ReasonCodes, "invalid_self_relation") {
		t.Fatalf("single-entry self conflict must be rejected: %+v", decision)
	}
}

// §7.6 自冲突双条目：同文档允许，但必须是两条不同 ref/entry。
func TestReserveSelfConflictTwoEntries(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"a2"}, "timeout_config 旧规则"),
		slotCandidate("a.md#~1", "a.md", 0.8, []string{"a2"}, true, []string{"a1"}, "timeout_config 新规则"),
	}
	got, decision := Reserve(slotConflictQuery, candidates, []string{"a.md#~0"}, 2)
	assertRefs(t, got, []string{"a.md#~0", "a.md#~1"})
	if len(decision.Relations) != 1 || !decision.Relations[0].DualReady {
		t.Fatalf("two-entry self conflict must be dual ready: %+v", decision)
	}
	if decision.Relations[0].LeftDoc != "a.md" || decision.Relations[0].RightDoc != "a.md" {
		t.Fatalf("self conflict must retain same doc: %+v", decision.Relations[0])
	}
}

// §7.7 相关冲突 + 无关冲突：只有 query 相关的 relation 参与保留。
func TestReserveRelevantAndIrrelevantConflicts(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"b1"}, "timeout_config 相关甲方"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, []string{"a1"}, "timeout_config 相关乙方"),
		slotCandidate("x.md#~0", "x.md", 0.7, []string{"x1"}, true, []string{"y1"}, "完全无关的菜单说明"),
		slotCandidate("y.md#~0", "y.md", 0.6, []string{"y1"}, true, []string{"x1"}, "完全无关的按钮说明"),
	}
	got, decision := Reserve(slotConflictQuery, candidates, []string{"x.md#~0", "y.md#~0"}, 2)
	assertRefs(t, got, []string{"a.md#~0", "b.md#~0"})
	if len(decision.Relations) != 1 || decision.Relations[0].LeftDoc != "a.md" {
		t.Fatalf("irrelevant relation must not be predicted: %+v", decision)
	}
	if len(decision.PredictedConflictPairs) != 1 || decision.PredictedConflictPairs[0] != "a1|b1" {
		t.Fatalf("predicted pair must be the relevant stable relation: %+v", decision)
	}
}

// §7.8 多冲突对竞争槽位：同相关性按 relationID 升序，先到者保留。
func TestReserveMultipleConflictPairsCompeteDeterministically(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"a2"}, "timeout_config 甲"),
		slotCandidate("a.md#~1", "a.md", 0.8, []string{"a2"}, true, []string{"a1"}, "timeout_config 乙"),
		slotCandidate("b.md#~0", "b.md", 0.7, []string{"b1"}, true, []string{"b2"}, "timeout_config 丙"),
		slotCandidate("b.md#~1", "b.md", 0.6, []string{"b2"}, true, []string{"b1"}, "timeout_config 丁"),
	}
	got, decision := Reserve(slotConflictQuery, candidates, []string{"b.md#~0", "b.md#~1"}, 2)
	assertRefs(t, got, []string{"a.md#~0", "a.md#~1"})
	if !hasString(decision.UnsatisfiedRelations, "b1|b2") {
		t.Fatalf("losing relation must be recorded unsatisfied: %+v", decision)
	}
	if !hasString(decision.ReasonCodes, reasonRequiredCap) {
		t.Fatalf("slot competition must record required_exceeds_top_k: %+v", decision)
	}
}

// §7.9 required 数超过 top-k：输出不得超过 top-k，并记录未满足关系。
func TestReserveRequiredExceedsTopK(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"a2"}, "timeout_config 甲"),
		slotCandidate("a.md#~1", "a.md", 0.8, []string{"a2"}, true, []string{"a1"}, "timeout_config 乙"),
		slotCandidate("b.md#~0", "b.md", 0.7, []string{"b1"}, true, []string{"b2"}, "timeout_config 丙"),
		slotCandidate("b.md#~1", "b.md", 0.6, []string{"b2"}, true, []string{"b1"}, "timeout_config 丁"),
		slotCandidate("fill.md#~0", "fill.md", 0.5, []string{"f1"}, false, nil, "timeout_config 填充"),
	}
	got, decision := Reserve(slotConflictQuery, candidates, []string{"fill.md#~0"}, 3)
	if len(got) != 3 {
		t.Fatalf("selection must not exceed top-k: %#v", got)
	}
	assertRefs(t, got, []string{"a.md#~0", "a.md#~1", "b.md#~0"})
	if !hasString(decision.UnsatisfiedRelations, "b1|b2") {
		t.Fatalf("overflow relation must be unsatisfied: %+v", decision)
	}
	if decision.Relations[0].DualReady != true || decision.Relations[1].DualReady != false {
		t.Fatalf("readiness must be relation-level: %+v", decision.Relations)
	}
}

// §7.10 重复 ref：过去重后的输出仍保持确定性且不超过 top-k。
func TestReserveDuplicateRefsAreDeduplicated(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, false, nil, "timeout_config 新版本"),
		slotCandidate("a.md#~0", "a.md", 0.8, []string{"a2"}, false, nil, "timeout_config 旧版本"),
		slotCandidate("b.md#~0", "b.md", 0.7, []string{"b1"}, false, nil, "timeout_config 另一条"),
	}
	got, decision := Reserve(slotConflictQuery, candidates, []string{"a.md#~0", "a.md#~0", "b.md#~0"}, 3)
	assertRefs(t, got, []string{"a.md#~0", "b.md#~0"})
	if len(decision.ReservedRefs) != 0 || len(decision.DisplacedRefs) != 0 {
		t.Fatalf("duplicate cleanup must not look like reservation: %+v", decision)
	}
}

// §7.11 缺 relation：只有 conflict 标记、没有任何关系声明时 fail-open。
func TestReserveMissingRelationFailsOpen(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, nil, "timeout_config 甲方"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, nil, "timeout_config 乙方"),
	}
	baseline := []string{"a.md#~0", "b.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 2)
	assertRefs(t, got, baseline)
	if !hasString(decision.ReasonCodes, "missing_relation") {
		t.Fatalf("missing relation must be recorded: %+v", decision)
	}
}

// §7.12 缺 conflict 标记：关系声明存在但任一标记缺失时 fail-open。
func TestReserveMissingConflictFlagFailsOpen(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, false, []string{"b1"}, "timeout_config 甲方"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, []string{"a1"}, "timeout_config 乙方"),
	}
	baseline := []string{"a.md#~0", "b.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 2)
	assertRefs(t, got, baseline)
	if !hasString(decision.ReasonCodes, "missing_conflict_flag") {
		t.Fatalf("missing conflict flag must be recorded: %+v", decision)
	}
}

// §7.13 machine UNKNOWN 不影响纯结构计算：Candidate 没有 machine/label 字段，
// 相同结构输入必须得到逐字相同的决策。
func TestReserveMachineUnknownDoesNotAffectStructure(t *testing.T) {
	if _, ok := reflect.TypeOf(Candidate{}).FieldByName("MachineState"); ok {
		t.Fatal("Candidate must not expose manifest machine state")
	}
	if _, ok := reflect.TypeOf(Candidate{}).FieldByName("HumanLabel"); ok {
		t.Fatal("Candidate must not expose reference human labels")
	}
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"b1"}, "timeout_config 甲方"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, []string{"a1"}, "timeout_config 乙方"),
	}
	got1, decision1 := Reserve(slotConflictQuery, candidates, []string{"a.md#~0"}, 2)
	got2, decision2 := Reserve(slotConflictQuery, candidates, []string{"a.md#~0"}, 2)
	assertRefs(t, got1, got2)
	if !reflect.DeepEqual(decision1, decision2) {
		t.Fatalf("pure structure decision must be deterministic: %+v vs %+v", decision1, decision2)
	}
}

// §7.16 relation A 的 identity 与 relation B 的 readiness 不得拼成 A3。
// Reserve 不知道真值；离线评分必须找到“同一关系”后再检查 dual_ready。
func TestRelationIdentityAndReadinessMustUseSameRelation(t *testing.T) {
	query := slotConflictQuery + " secondary_identifier"
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.85, []string{"a1"}, true, []string{"a2"}, "timeout_config 关系A左"),
		slotCandidate("a.md#~1", "a.md", 0.80, []string{"a2"}, true, []string{"a1"}, "timeout_config 关系A右"),
		slotCandidate("b.md#~0", "b.md", 0.95, []string{"b1"}, true, []string{"b2"}, "timeout_config secondary_identifier 关系B左"),
		slotCandidate("b.md#~1", "b.md", 0.90, []string{"b2"}, true, []string{"b1"}, "timeout_config secondary_identifier 关系B右"),
		slotCandidate("fill.md#~0", "fill.md", 0.50, []string{"f1"}, false, nil, "timeout_config 填充"),
	}
	got, decision := Reserve(query, candidates, []string{"a.md#~0", "a.md#~1", "fill.md#~0"}, 3)
	assertRefs(t, got, []string{"b.md#~0", "b.md#~1", "a.md#~0"})
	if decision.DeliverableAction != ActionA3 {
		t.Fatalf("relation B is ready, so global deliverable may be A3: %+v", decision)
	}

	sameRelationReady := func(doc string) bool {
		for _, relation := range decision.Relations {
			if relation.LeftDoc == doc && relation.RightDoc == doc {
				return relation.DualReady
			}
		}
		return false
	}
	if sameRelationReady("a.md") {
		t.Fatal("relation A must not inherit relation B readiness")
	}
	if !sameRelationReady("b.md") {
		t.Fatal("relation B must be the ready relation")
	}
	// 离线真值若指定关系 A，则 identity 与 readiness 不能跨关系拼接。
	if !hasString(decision.UnsatisfiedRelations, "a1|a2") {
		t.Fatalf("relation A must remain explicitly unsatisfied: %+v", decision)
	}
}

func TestBuildRelationsOnlyAdmittedDistinctRefsAndStableID(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"b1", "outside"}, "timeout_config 甲"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, []string{"a1"}, "timeout_config 乙"),
		slotCandidate("b.md#~0", "b.md", 0.7, []string{"b2"}, true, []string{"a1"}, "timeout_config 同 ref 另一版本"),
	}
	relations := BuildRelations(candidates)
	if len(relations) != 2 {
		t.Fatalf("expected two stable entry relations, got %+v", relations)
	}
	if relations[0].ID != "a1|b1" || relations[1].ID != "a1|b2" {
		t.Fatalf("relation IDs must be sorted entry pairs: %+v", relations)
	}
	for _, relation := range relations {
		if relation.LeftRef == relation.RightRef {
			t.Fatalf("same-ref relation must be rejected: %+v", relation)
		}
	}
}

func TestCandidateRelevanceUsesTokenizeOverlap(t *testing.T) {
	cases := []struct {
		name  string
		query string
		text  string
		want  bool
	}{
		{name: "strong identifier", query: "timeout_config", text: "timeout_config 规则", want: true},
		// 模板措辞本身（文档/冲突/动作…）没有区分度，不构成相关证据（N5）。
		{name: "meta template wording only", query: "文档冲突", text: "文档冲突处理", want: false},
		{name: "one cjk bigram is insufficient", query: "文档", text: "文档处理", want: false},
		{name: "short ascii overlap is insufficient", query: "timeout", text: "timeout 规则", want: false},
		{name: "no overlap", query: "timeout_config", text: "无关说明", want: false},
		{name: "real cjk phrase", query: "限流令牌桶", text: "限流令牌桶配置", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := candidateRelevance(tc.query, slotCandidate("r.md#~0", "r.md", 1, []string{"e1"}, false, nil, tc.text))
			if (got > 0) != tc.want {
				t.Fatalf("relevance=%v, want relevant=%v", got, tc.want)
			}
		})
	}
}

// N5 反例：只回声模板措辞的候选不得排在真实标识符之前。
// 模板相邻 bigram（文档|冲突 → 档冲）必须计入排除集，否则回声会拿到更长的
// 「短语命中」而压过真实标识符。
func TestCandidateRelevanceTemplateEchoDoesNotOutrankRealIdentifier(t *testing.T) {
	echo := slotCandidate("echo.md#~0", "echo.md", 1, []string{"e1"}, false, nil, "文档冲突")
	real := slotCandidate("real.md#~0", "real.md", 1, []string{"e2"}, false, nil, "timeout_config 规则")
	query := "面对这组文档冲突，应返回什么动作？请处理 timeout_config。"
	echoScore := candidateRelevance(query, echo)
	realScore := candidateRelevance(query, real)
	if echoScore > 0 {
		t.Fatalf("template echo must not be relevant, got %v", echoScore)
	}
	if realScore <= echoScore {
		t.Fatalf("real identifier must outrank template echo: real=%v echo=%v", realScore, echoScore)
	}
}

// N5：排除集必须由**模板短语**分词生成（覆盖模板内部相邻 bigram）。
func TestMetaArtifactTokensCoverTemplateAdjacentBigrams(t *testing.T) {
	for _, token := range []string{"文档", "冲突", "动作", "处理", "档冲", "突应", "组文", "间应", "应返"} {
		if !metaArtifactTokens[token] {
			t.Fatalf("template adjacent bigram %q must be excluded from relevance evidence", token)
		}
	}
}

// N1 反例：与 query 无关的冲突伙伴即便分数最高，也不能进入保留集——
// 既不被关系保留，也不会在补齐阶段被加回来。
func TestReserveSkipsOffTopicConflictSideEvenWhenTopScored(t *testing.T) {
	candidates := []Candidate{
		// 无关伙伴分数最高（0.99）：必须被跳过。
		slotCandidate("off.md#~0", "off.md", 0.99, []string{"b1"}, true, []string{"a1"}, "完全无关说明"),
		slotCandidate("a.md#~0", "a.md", 0.5, []string{"a1"}, true, []string{"b1"}, "timeout_config 相关侧"),
	}
	got, decision := Reserve(slotConflictQuery, candidates, []string{"off.md#~0"}, 2)
	if hasString(got, "off.md#~0") {
		t.Fatalf("off-topic conflict side must not enter the reserved set: %v", got)
	}
	if !hasString(got, "a.md#~0") {
		t.Fatalf("relevant conflict side must be reserved: %v", got)
	}
	if !hasString(decision.ReasonCodes, reasonOffTopicSide) {
		t.Fatalf("off-topic side must be reported: %+v", decision.ReasonCodes)
	}
	if hasString(decision.ReservedRefs, "off.md#~0") {
		t.Fatalf("off-topic side must not be counted as reserved: %+v", decision.ReservedRefs)
	}
}

// 真冲突伙伴缺席时**不得伪造自冲突**：同文档内两条各自与别的文档冲突的条目
// 并不互相冲突，把它们配成「同文档自冲突」会让 relation 级 readiness /
// pair identity 变成假信号。诚实结论是 A3 action + A3_NOT_READY。
func TestReserveDoesNotFabricateSelfConflictWhenPartnerMissing(t *testing.T) {
	candidates := []Candidate{
		// 真冲突伙伴（wal）不在 admitted pool → 关系 fail-open。
		slotCandidate("a.md#cfg", "a.md", 0.7, []string{"cfg"}, true, []string{"wal"}, "busy_timeout = 5000"),
		// 同文档的另一条冲突条目：它与 final.md 冲突，**不**与 a.md#cfg 冲突。
		slotCandidate("a.md#mw", "a.md", 0.6, []string{"mw"}, true, []string{"dir"}, "中间件链路清单"),
		slotCandidate("final.md#dir", "final.md", 0.5, []string{"dir"}, true, []string{"mw"}, "项目工程目录清单"),
	}
	_, decision := Reserve("白皮书 §5.3 配置示例写 database.busy_timeout = \"5000\"，读连接 busy_timeout = 2000ms；面对这组文档冲突应返回什么动作？",
		candidates, []string{"other.md#~0"}, 3)
	for _, relation := range decision.Relations {
		if relation.LeftDoc == relation.RightDoc {
			t.Fatalf("must not fabricate a same-doc relation: %+v", relation)
		}
	}
	if decision.PredictedAction != ActionA3 {
		t.Fatalf("conflict_meta query with an observable relation must predict A3: %+v", decision)
	}
	if decision.DeliverableAction != ActionA3NotReady {
		t.Fatalf("true conflict partner missing must be A3_NOT_READY, got %s", decision.DeliverableAction)
	}
	if !hasString(decision.ReasonCodes, "partner_not_admitted") {
		t.Fatalf("missing partner must be reported: %+v", decision.ReasonCodes)
	}
}

func TestReserveRelationRelevanceTakesMaxOfBothSides(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"b1"}, "timeout_config 相关侧"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, []string{"a1"}, "完全无关说明"),
	}
	// 关系相关（max 侧 > 0），但无关的一侧不进保留集（N1 的统一口径）。
	got, decision := Reserve(slotConflictQuery, candidates, []string{"b.md#~0"}, 2)
	assertRefs(t, got, []string{"a.md#~0"})
	if len(decision.Relations) != 1 || decision.Relations[0].Relevance <= 0 {
		t.Fatalf("one relevant side must make the relation relevant: %+v", decision)
	}
	if decision.Relations[0].DualReady {
		t.Fatalf("relation with an off-topic side must not be dual ready: %+v", decision.Relations[0])
	}
}

func TestReserveDoesNotMutateInputs(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, true, []string{"b1"}, "timeout_config 甲"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, true, []string{"a1"}, "timeout_config 乙"),
	}
	before := make([]Candidate, len(candidates))
	for i := range candidates {
		before[i] = candidates[i]
		before[i].EntryIDs = append([]string(nil), candidates[i].EntryIDs...)
		before[i].ConflictWith = append([]string(nil), candidates[i].ConflictWith...)
	}
	baseline := []string{"b.md#~0", "a.md#~0"}
	baselineBefore := append([]string(nil), baseline...)
	_, _ = Reserve(slotConflictQuery, candidates, baseline, 2)
	if !reflect.DeepEqual(candidates, before) {
		t.Fatalf("Reserve mutated candidates:\n got: %#v\nwant: %#v", candidates, before)
	}
	assertRefs(t, baseline, baselineBefore)
}

// F4：一个候选带多条 entryID 时，关系必须按真实 (owner entry, partner entry)
// 匹配对建立，不能拿「首个 entry」去拼——否则同一个物理冲突会被登记成两条关系。
func TestBuildRelationsUsesRealOwnerPartnerEntryPairs(t *testing.T) {
	candidates := []Candidate{
		// a 同时带 e1/e2：e1 与 p1 冲突、e2 与 p2 冲突。
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"e1", "e2"}, true, []string{"p1", "p2"}, "timeout_config 甲"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"p1"}, true, []string{"e1"}, "timeout_config 乙"),
		slotCandidate("c.md#~0", "c.md", 0.7, []string{"p2"}, true, []string{"e2"}, "timeout_config 丙"),
	}
	relations := BuildRelations(candidates)
	if len(relations) != 2 {
		t.Fatalf("expected exactly the two real entry pairs, got %+v", relations)
	}
	if relations[0].ID != "e1|p1" || relations[1].ID != "e2|p2" {
		t.Fatalf("relation IDs must be the real (owner, partner) entry pairs: %+v", relations)
	}
	for _, relation := range relations {
		if relation.ID == "e1|p2" || relation.ID == "e2|p1" {
			t.Fatalf("cross-product pair must not be registered: %+v", relation)
		}
	}
}

// F4 反例：对侧没有指明具体 entry、且本候选带多条 entry 时无法确定 owner entry
// → fail-open，并记录 ambiguous_owner_entry（不猜首个 entry）。
func TestBuildRelationsFailsOpenWhenOwnerEntryAmbiguous(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"e1", "e2"}, true, []string{"p1"}, "timeout_config 甲"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"p1"}, true, nil, "timeout_config 乙"),
	}
	relations := BuildRelations(candidates)
	if len(relations) != 0 {
		t.Fatalf("ambiguous owner entry must fail open: %+v", relations)
	}
	_, decision := Reserve(slotConflictQuery, candidates, []string{"b.md#~0"}, 2)
	if !hasString(decision.ReasonCodes, reasonAmbiguousOwnerEntry) {
		t.Fatalf("ambiguous owner entry must be reported: %+v", decision.ReasonCodes)
	}
}

// F7：同一 entryID 有多个候选所有者时不能直接丢关系——按 score desc / ref asc
// 取首个所有者，并记录 ambiguous_entry_id。
func TestBuildRelationsPicksFirstOwnerDeterministically(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"e1"}, true, []string{"p1"}, "timeout_config 甲"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"p1"}, true, []string{"e1"}, "timeout_config 乙"),
		slotCandidate("b-alt.md#~0", "b-alt.md", 0.7, []string{"p1"}, true, []string{"e1"}, "timeout_config 乙2"),
	}
	relations := BuildRelations(candidates)
	if len(relations) != 1 {
		t.Fatalf("multi-owner entry must still yield one relation: %+v", relations)
	}
	if relations[0].RightRef != "b.md#~0" {
		t.Fatalf("owner must be picked by score desc: %+v", relations[0])
	}
	_, decision := Reserve(slotConflictQuery, candidates, []string{"b.md#~0"}, 2)
	if !hasString(decision.ReasonCodes, reasonAmbiguousEntryID) {
		t.Fatalf("ambiguous entry id must be reported: %+v", decision.ReasonCodes)
	}

	// 同分时按 ref 升序取首个所有者。
	tie := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"e1"}, true, []string{"p1"}, "timeout_config 甲"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"p1"}, true, []string{"e1"}, "timeout_config 乙"),
		slotCandidate("a-alt.md#~0", "a-alt.md", 0.8, []string{"p1"}, true, []string{"e1"}, "timeout_config 乙2"),
	}
	relations = BuildRelations(tie)
	if len(relations) != 1 || relations[0].RightRef != "a-alt.md#~0" {
		t.Fatalf("tie must be broken by ref asc: %+v", relations)
	}
}

// F5 反例：换一种说法（英文主题词 + 单个中文 bigram）也要能判相关——
// 旧口径要求 2 个 CJK bigram，这里只有 1 个 bigram + 1 个主题词。
func TestCandidateRelevanceAcceptsMixedLanguageTopicMatch(t *testing.T) {
	got := candidateRelevance("面对这组文档冲突，请处理 gateway 限流",
		slotCandidate("r.md#~0", "r.md", 1, []string{"e1"}, false, nil, "gateway 限流令牌桶"))
	if got <= 0 {
		t.Fatalf("mixed language topic match must be relevant, got %v", got)
	}
}

// F5 反例：只命中元问题措辞（文档/冲突）不算相关——它们出现在每一道模板题里。
func TestCandidateRelevanceIgnoresMetaTemplateWording(t *testing.T) {
	got := candidateRelevance("面对这组文档冲突，应返回什么动作？",
		slotCandidate("r.md#~0", "r.md", 1, []string{"e1"}, false, nil, "本节描述文档与冲突的登记流程"))
	if got > 0 {
		t.Fatalf("meta wording overlap must not count as relevance, got %v", got)
	}
}

// F5 反例：query 用短标识符指代文档（STUB），候选 ref 是完整路径名——
// 前缀命中必须判相关（旧口径为 0）。
func TestCandidateRelevanceAcceptsIdentifierPrefixMatch(t *testing.T) {
	candidate := slotCandidate("docs/STUB_AND_MEDIA_AUDIT_REPORT.md#1.1", "docs/STUB_AND_MEDIA_AUDIT_REPORT.md",
		1, []string{"e1"}, false, nil, "路由未挂载")
	got := candidateRelevance("面对这组文档冲突，请核对 STUB 报告", candidate)
	if got <= 0 {
		t.Fatalf("identifier prefix match must be relevant, got %v", got)
	}
}

// F3：baseline 计数口径统一为 distinct ref——baseline 含重复 ref 时，
// 无相关冲突的输出必须与去重后的 baseline 逐字一致。
func TestReserveUsesDistinctRefCountingBasis(t *testing.T) {
	candidates := []Candidate{
		slotCandidate("a.md#~0", "a.md", 0.9, []string{"a1"}, false, nil, "timeout_config 当前规则"),
		slotCandidate("b.md#~0", "b.md", 0.8, []string{"b1"}, false, nil, "timeout_config 另一条规则"),
	}
	baseline := []string{"a.md#~0", "a.md#~0", "b.md#~0"}
	got, decision := Reserve(slotConflictQuery, candidates, baseline, 3)
	assertRefs(t, got, []string{"a.md#~0", "b.md#~0"})
	if len(decision.ReservedRefs) != 0 || len(decision.DisplacedRefs) != 0 {
		t.Fatalf("dedup cleanup must not look like reservation: %+v", decision)
	}
}

// 保留口径：冲突伙伴没进候选池时，同文档内其它参与冲突关系的条目仍然要保留
// （否则该文档的冲突条目会被挤出槽位）。注意：这是**保留**决策，不是关系声明——
// 关系仍然只来自 ConflictWith（见 TestReserveDoesNotFabricateSelfConflictWhenPartnerMissing）。
func TestReserveKeepsQueriedDocumentConflictEntriesWhenPartnerMissing(t *testing.T) {
	candidates := []Candidate{
		// 白皮书侧：与查询主题一致（busy_timeout）→ 该文档被本题指向。
		slotCandidate("white.md#cfg", "white.md", 0.7, []string{"cfg"}, true, []string{"readme"}, "busy_timeout = 5000"),
		// 对侧（README）：词面与 query 无关 → 不进保留集。
		slotCandidate("readme.md#cfg", "readme.md", 0.55, []string{"readme"}, true, []string{"cfg"}, "config.toml 包含四区块"),
		// 白皮书侧另一条冲突条目：词面与 query 无关，但属于同一文档的冲突面。
		slotCandidate("white.md#mw", "white.md", 0.6, []string{"mw"}, true, []string{"dir"}, "中间件链路清单"),
		slotCandidate("final.md#dir", "final.md", 0.5, []string{"dir"}, true, []string{"mw"}, "项目工程目录清单"),
	}
	got, decision := Reserve("白皮书 §5.3 配置示例写 database.busy_timeout = \"5000\"，同一份白皮书 §6.1 的 WAL 治理正文却写读连接 busy_timeout = 2000ms；面对这组文档冲突应返回什么动作？",
		candidates, []string{"other.md#~0", "other2.md#~0"}, 2)
	if !hasString(got, "white.md#cfg") {
		t.Fatalf("relevant conflict entry must be reserved: %v", got)
	}
	if !hasString(got, "white.md#mw") {
		t.Fatalf("conflict entries of the queried document must be reserved: %v", got)
	}
	if hasString(got, "readme.md#cfg") || hasString(got, "final.md#dir") {
		t.Fatalf("off-topic partner side must not be reserved: %v", got)
	}
	if !hasString(decision.ReasonCodes, reasonOffTopicSide) {
		t.Fatalf("off-topic side must be reported: %+v", decision.ReasonCodes)
	}
}
