package feishu

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/pipeline"
)

func baseOpts() CardOpts {
	return CardOpts{
		TraceID: "t_abc123", CorrelationID: "c_abc", ChatID: "oc_chat",
		ThreadKey: "feishu:oc_chat", PatchMessageID: "om_msg", Project: "proj-alpha",
		Question: "测试问题", Projects: []string{"proj-alpha", "proj-beta"},
		TitlePrefix: "QAQ",
	}
}

// cardElems 取 2.0 卡片的 body.elements（2.0 元素在 body 内，无顶层 elements）。
func cardElems(c map[string]any) []map[string]any {
	body, _ := c["body"].(map[string]any)
	elems, _ := body["elements"].([]map[string]any)
	return elems
}

// walkElems 遍历 2.0 卡片的 body.elements。
func walkElems(c map[string]any, fn func(map[string]any)) {
	for _, e := range cardElems(c) {
		fn(e)
	}
}

// findButtons 收集卡片中所有 button 元素（2.0：无 action 包裹，按钮直接进 body.elements）。
func findButtons(c map[string]any) []map[string]any {
	var out []map[string]any
	walkElems(c, func(e map[string]any) {
		if tag, _ := e["tag"].(string); tag == "button" {
			out = append(out, e)
		}
	})
	return out
}

// buttonValue 取 2.0 按钮的回调 value（behaviors[].type=callback → value）。
// 1.0 是 button.value；2.0 改为 behaviors 数组，回调载荷结构保持不变。
func buttonValue(b map[string]any) map[string]any {
	behaviors, _ := b["behaviors"].([]map[string]any)
	for _, beh := range behaviors {
		if t, _ := beh["type"].(string); t != "callback" {
			continue
		}
		v, _ := beh["value"].(map[string]any)
		return v
	}
	return nil
}

// cardText 拼接卡片所有文本（header 标题 + markdown 正文 + 表格单元格）。
func cardText(c map[string]any) string {
	var b strings.Builder
	if h, ok := c["header"].(map[string]any); ok {
		if title, ok := h["title"].(map[string]any); ok {
			if s, ok := title["content"].(string); ok {
				b.WriteString(s)
				b.WriteString("\n")
			}
		}
	}
	walkElems(c, func(e map[string]any) {
		if s, ok := e["content"].(string); ok {
			b.WriteString(s)
			b.WriteString("\n")
		}
		if rows, ok := e["rows"].([]map[string]any); ok {
			for _, row := range rows {
				for _, cells := range row {
					list, _ := cells.([]map[string]any)
					for _, cell := range list {
						if s, ok := cell["content"].(string); ok {
							b.WriteString(s)
							b.WriteString("\n")
						}
					}
				}
			}
		}
	})
	return b.String()
}

func headerTemplate(c map[string]any) string {
	h, _ := c["header"].(map[string]any)
	t, _ := h["template"].(string)
	return t
}

// findTable 取卡片中的原生表格元素（2.0 tag=table）。
func findTable(c map[string]any) map[string]any {
	var out map[string]any
	walkElems(c, func(e map[string]any) {
		if tag, _ := e["tag"].(string); tag == "table" && out == nil {
			out = e
		}
	})
	return out
}

func TestThinkingCard(t *testing.T) {
	c := ThinkingCard("QAQ")
	if headerTemplate(c) != tplGrey {
		t.Errorf("thinking 卡应为灰色模板, got %s", headerTemplate(c))
	}
	if !strings.Contains(cardText(c), "思考") {
		t.Errorf("thinking 卡应含『思考』")
	}
	if _, err := MarshalCard(c); err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
}

func TestA0AnswerCard(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA0, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.82,
		Answer: "报销需在 25 日前提交 [SourceRef]。", TraceID: "t_x",
		Citations: []string{"finance/policy.md#expense~b3"},
		Evidence: []pipeline.EvidenceOut{
			{SourceRef: "finance/policy.md#expense~b3", Status: model.StatusActive, SourceType: model.SourceFormal, Sim: 0.9, Credit: 0.9, Fuse: 0.88, Resolve: model.AnchorResolved},
		},
	}
	c := RenderTurnCard(r, baseOpts())
	if headerTemplate(c) != tplGreen {
		t.Errorf("A0 应为绿色模板, got %s", headerTemplate(c))
	}
	txt := cardText(c)
	for _, want := range []string{"25 日前提交", "finance/policy.md#expense~b3", "answer_credit", "信用面板"} {
		if !strings.Contains(txt, want) {
			t.Errorf("A0 卡应含 %q，实际文本:\n%s", want, txt)
		}
	}
	// 👍/👎 反馈按钮
	btns := findButtons(c)
	if len(btns) != 2 {
		t.Fatalf("A0 应有 2 个反馈按钮, got %d", len(btns))
	}
	if v := buttonValue(btns[0]); v["act"] != "fb_up" {
		t.Errorf("首个按钮 act 应为 fb_up, got %v", v)
	}
}

func TestA1CaveatCardHasHistoricalWarning(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA1, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.63,
		Answer: "可能可以，以上答案存在保留：时效信号不足。", TraceID: "t_x",
		Evidence: []pipeline.EvidenceOut{
			{SourceRef: "old.md#a~b1", Status: model.StatusHistorical, SourceType: model.SourceChat, Sim: 0.7, Credit: 0.5},
		},
	}
	c := RenderTurnCard(r, baseOpts())
	if headerTemplate(c) != tplYellow {
		t.Errorf("A1 应为黄色模板, got %s", headerTemplate(c))
	}
	if !strings.Contains(cardText(c), "历史结论") {
		t.Errorf("A1 含历史证据应标注⚠️历史结论")
	}
}

func TestA2ClarifyCardHasOptionButtons(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA2, Gate: 0, AnswerCredit: 0,
		Answer: "这个问题是关于「proj-alpha」还是「proj-beta」的？还是其他项目？", TraceID: "t_x",
	}
	c := RenderTurnCard(r, baseOpts())
	if headerTemplate(c) != tplOrange {
		t.Errorf("A2 应为橙色模板, got %s", headerTemplate(c))
	}
	btns := findButtons(c)
	if len(btns) != 3 {
		t.Fatalf("A2 归属澄清应有 2 个项目按钮 + 1 个「其他项目」回落, got %d", len(btns))
	}
	v0 := buttonValue(btns[0])
	if v0["act"] != "a2_pick" || v0["project"] != "proj-alpha" || v0["q"] != "测试问题" {
		t.Errorf("A2 按钮 value 不正确: %v", v0)
	}
	// 最后一个是「其他项目」回落按钮（手工澄清入口）
	vLast := buttonValue(btns[len(btns)-1])
	if vLast["act"] != "a2_other" {
		t.Errorf("末位应为「其他项目」回落按钮, got %v", vLast)
	}
}

// F5：A2 澄清卡按钮上限——13 个项目时按钮 ≤5（前 4 项目 + 「其他项目」）。
func TestA2ClarifyCardCapsButtons(t *testing.T) {
	projects := make([]string, 0, 13)
	for i := 0; i < 13; i++ {
		projects = append(projects, fmt.Sprintf("proj-%02d", i))
	}
	opts := baseOpts()
	opts.Projects = projects
	r := pipeline.TurnResult{
		Action: credit.ActionA2, Gate: 0, AnswerCredit: 0,
		Answer: "这个问题是关于哪个项目？", TraceID: "t_x",
	}
	c := RenderTurnCard(r, opts)
	btns := findButtons(c)
	if len(btns) > maxClarifyButtons {
		t.Fatalf("13 项目时按钮数应 ≤%d, got %d", maxClarifyButtons, len(btns))
	}
	if len(btns) != maxClarifyButtons {
		t.Errorf("应恰好 %d 个按钮（4 项目 + 其他项目）, got %d", maxClarifyButtons, len(btns))
	}
	picks := 0
	others := 0
	for _, b := range btns {
		v := buttonValue(b)
		switch v["act"] {
		case "a2_pick":
			picks++
		case "a2_other":
			others++
		}
	}
	if picks != maxClarifyProjects {
		t.Errorf("应只列前 %d 个项目, got %d", maxClarifyProjects, picks)
	}
	if others != 1 {
		t.Errorf("应有 1 个「其他项目」回落, got %d", others)
	}
	if !strings.Contains(cardText(c), "候选项目共 13 个") {
		t.Errorf("按钮被折叠时应提示候选总数")
	}
}

// F6：「换个问法」按钮须带原问题与 trace_id（供落 correction feedback）。
func TestNoopButtonCarriesQuestion(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA2, Gate: 1, AnswerCredit: 0.4,
		Answer: "该规则属于哪个项目？", TraceID: "t_x",
	}
	c := RenderTurnCard(r, baseOpts())
	btns := findButtons(c)
	if len(btns) != 1 {
		t.Fatalf("非归属澄清分支应有 1 个「换个问法」按钮, got %d", len(btns))
	}
	v := buttonValue(btns[0])
	if v["act"] != "noop" {
		t.Errorf("按钮 act 应为 noop, got %v", v["act"])
	}
	if v["q"] != "测试问题" {
		t.Errorf("noop 按钮应带原问题, got %v", v["q"])
	}
	if v["trace_id"] != "t_abc123" {
		t.Errorf("noop 按钮应带 trace_id, got %v", v["trace_id"])
	}
}

// F6：noop 反馈内容 = "换问法" + 原问题。
func TestNoopFeedbackContent(t *testing.T) {
	got := NoopFeedbackContent("报销截止后还能提交吗？")
	if got != "换问法:报销截止后还能提交吗？" {
		t.Errorf("noop 反馈内容错: %q", got)
	}
}

// F9：A3 侧标签可读化（甲/乙/都不对）。
func TestSideLabel(t *testing.T) {
	cases := map[string]string{"jia": "甲", "yi": "乙", "neither": "都不对"}
	for in, want := range cases {
		if got := SideLabel(in); got != want {
			t.Errorf("SideLabel(%q)=%q want %q", in, got, want)
		}
	}
}

func TestA3ConflictCardHasThreeButtons(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA3, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.4, ConflictFlag: true,
		Answer: "检测到规则冲突，请确认以哪条为准：\n甲：A\n乙：B", TraceID: "t_x",
	}
	c := RenderTurnCard(r, baseOpts())
	if headerTemplate(c) != tplRed {
		t.Errorf("A3 应为红色模板, got %s", headerTemplate(c))
	}
	btns := findButtons(c)
	if len(btns) != 3 {
		t.Fatalf("A3 应有 3 个按钮(用甲/用乙/都不对), got %d", len(btns))
	}
	sides := map[string]bool{}
	for _, b := range btns {
		if v := buttonValue(b); v["act"] == "a3_pick" {
			sides[v["side"].(string)] = true
		}
	}
	for _, want := range []string{"jia", "yi", "neither"} {
		if !sides[want] {
			t.Errorf("A3 应含 side=%s 按钮", want)
		}
	}
}

func TestA4GapCard(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA4, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.1,
		Answer: "知识库中无可靠依据回答该问题（未编造）。已登记知识缺口 #GAP-a1b2c3。", TraceID: "t_x",
	}
	c := RenderTurnCard(r, baseOpts())
	txt := cardText(c)
	if !strings.Contains(txt, "GAP-a1b2c3") {
		t.Errorf("A4 卡应含 GAP 编号")
	}
	if len(findButtons(c)) != 0 {
		t.Errorf("A4 不应有按钮")
	}
}

func TestNotificationCards(t *testing.T) {
	cases := []struct {
		kind NotificationKind
		tpl  string
	}{
		{NotifyRegression, tplBlue},
		{NotifyUpdate, tplTurquoise},
		{NotifyGap, tplCarmine},
	}
	for _, c := range cases {
		card := NotificationCard(c.kind, "标题", "正文")
		if headerTemplate(card) != c.tpl {
			t.Errorf("%s 通知卡模板应为 %s, got %s", c.kind, c.tpl, headerTemplate(card))
		}
		if _, err := MarshalCard(card); err != nil {
			t.Errorf("通知卡序列化失败: %v", err)
		}
	}
}

// TestAllSampleCardsMarshal 保证样张全部可序列化（供 run-evidence 落盘）。
func TestAllSampleCardsMarshal(t *testing.T) {
	for name, c := range SampleCards("QAQ") {
		b, err := json.Marshal(c)
		if err != nil {
			t.Errorf("样张 %s 序列化失败: %v", name, err)
		}
		if len(b) == 0 {
			t.Errorf("样张 %s 为空", name)
		}
	}
}

// ---- 卡片 JSON 2.0 迁移断言 ----

// 全部样张都是 schema 2.0 骨架（schema/header/body.elements，无 1.0 顶层 elements）。
func TestCardsUseSchema20(t *testing.T) {
	for name, c := range SampleCards("QAQ") {
		if s, _ := c["schema"].(string); s != "2.0" {
			t.Errorf("样张 %s 的 schema 应为 2.0, got %q", name, s)
		}
		if _, ok := c["elements"]; ok {
			t.Errorf("样张 %s 不应有 1.0 顶层 elements 字段", name)
		}
		body, ok := c["body"].(map[string]any)
		if !ok {
			t.Fatalf("样张 %s 缺少 body", name)
		}
		if _, ok := body["elements"].([]map[string]any); !ok {
			t.Errorf("样张 %s 的 body.elements 缺失", name)
		}
		h, ok := c["header"].(map[string]any)
		if !ok {
			t.Fatalf("样张 %s 缺少 header", name)
		}
		title, ok := h["title"].(map[string]any)
		if !ok {
			t.Fatalf("样张 %s 缺少 header.title", name)
		}
		if tag, _ := title["tag"].(string); tag != "plain_text" {
			t.Errorf("样张 %s 的 header.title.tag 应为 plain_text, got %q", name, tag)
		}
	}
}

// 2.0 不支持 1.0 的 div/lark_md/note/action 标签。
func TestCardsHaveNoLegacyTags(t *testing.T) {
	legacy := map[string]bool{"div": true, "note": true, "action": true, "plain_text": true}
	for name, c := range SampleCards("QAQ") {
		walkElems(c, func(e map[string]any) {
			tag, _ := e["tag"].(string)
			if legacy[tag] {
				t.Errorf("样张 %s 含 2.0 不支持的标签 %q", name, tag)
			}
			// 按钮的 text（plain_text）是 2.0 合法字段；其余元素的 text 包装是 1.0 结构。
			if tag != "button" {
				if _, ok := e["text"].(map[string]any); ok {
					t.Errorf("样张 %s 含 1.0 的 text 元素结构", name)
				}
			}
		})
	}
}

// 信用面板必须是 2.0 原生表格：列 = 引用/状态/credit/sim/回验，行按列名做键。
func TestCreditPanelIsNativeTable(t *testing.T) {
	r := pipeline.TurnResult{
		Action: credit.ActionA0, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.82,
		Answer: "结论。", TraceID: "t_x",
		Evidence: []pipeline.EvidenceOut{
			{SourceRef: "finance/policy.md#expense~b3", Status: model.StatusActive, Sim: 0.88, Credit: 0.9, Resolve: model.AnchorResolved},
			{SourceRef: "finance/faq.md#late~b1", Status: model.StatusHistorical, Sim: 0.71, Credit: 0.55},
		},
	}
	c := RenderTurnCard(r, baseOpts())
	tbl := findTable(c)
	if tbl == nil {
		t.Fatalf("信用面板应为 2.0 原生表格（tag=table），实际元素: %v", cardElems(c))
	}
	cols, _ := tbl["columns"].([]map[string]any)
	wantCols := []string{"ref", "status", "credit", "sim", "resolve"}
	if len(cols) != len(wantCols) {
		t.Fatalf("表格列数应为 %d, got %d", len(wantCols), len(cols))
	}
	for i, want := range wantCols {
		name, _ := cols[i]["name"].(string)
		if name != want {
			t.Errorf("第 %d 列 name 应为 %q, got %q", i, want, name)
		}
		if dn, _ := cols[i]["display_name"].(string); dn == "" {
			t.Errorf("第 %d 列缺 display_name", i)
		}
		if dt, _ := cols[i]["data_type"].(string); dt != "text" {
			t.Errorf("第 %d 列 data_type 应为 text, got %q", i, dt)
		}
	}
	rows, _ := tbl["rows"].([]map[string]any)
	if len(rows) != 2 {
		t.Fatalf("表格行数应为 2（逐证据）, got %d", len(rows))
	}
	for i, row := range rows {
		for _, name := range wantCols {
			cell, ok := row[name]
			if !ok {
				t.Fatalf("第 %d 行缺列 %q 的键（行对象须按列名做键）", i, name)
			}
			if s, ok := cell.(string); !ok || s == "" {
				t.Fatalf("第 %d 行 %q 列的单元格应为非空纯字符串（元素数组会被渲染为空）", i, name)
			}
		}
		if _, ok := row["cells"]; ok {
			t.Errorf("行对象不应含 cells 键")
		}
	}
	// 引用列的 # 净化（面板不把 # 当标题符）
	if s, _ := rows[0]["ref"].(string); strings.Contains(s, "#") {
		t.Errorf("引用列应净化 # 字符, got %q", s)
	}
}

// 按钮用 behaviors[callback].value（2.0），value 结构与 1.0 一致。
func TestButtonsUseCallbackBehaviors(t *testing.T) {
	c := RenderTurnCard(pipeline.TurnResult{
		Action: credit.ActionA0, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.82,
		Answer: "结论。", TraceID: "t_x",
	}, baseOpts())
	btns := findButtons(c)
	if len(btns) == 0 {
		t.Fatalf("答案卡应有反馈按钮")
	}
	for _, b := range btns {
		if _, ok := b["value"]; ok {
			t.Errorf("2.0 按钮不应再有 1.0 的 value 字段")
		}
		if typ, _ := b["type"].(string); typ == "" {
			t.Errorf("2.0 按钮应用 type 字段")
		}
		behaviors, _ := b["behaviors"].([]map[string]any)
		if len(behaviors) != 1 {
			t.Fatalf("按钮 behaviors 应有 1 项, got %d", len(behaviors))
		}
		if bt, _ := behaviors[0]["type"].(string); bt != "callback" {
			t.Errorf("behaviors[0].type 应为 callback, got %q", bt)
		}
		v, _ := behaviors[0]["value"].(map[string]any)
		if v["act"] == nil {
			t.Errorf("回调 value 应保留 act 字段: %v", v)
		}
	}
}

// footer 辅助说明用灰字（markdown <note> 语法实测不渲染，2026-11-28 联调实证）。
func TestFooterUsesGreyFont(t *testing.T) {
	c := RenderTurnCard(pipeline.TurnResult{
		Action: credit.ActionA0, Project: "proj-alpha", Gate: 1, AnswerCredit: 0.82,
		Answer: "结论。", TraceID: "t_x",
	}, baseOpts())
	found := false
	walkElems(c, func(e map[string]any) {
		if tag, _ := e["tag"].(string); tag != "markdown" {
			return
		}
		if s, _ := e["content"].(string); strings.Contains(s, `<font color="grey">`) {
			found = true
		}
	})
	if !found {
		t.Errorf("卡片应含灰字 footer 辅助说明（<font color=grey>）")
	}
}

// 2.0 无 action 元素：按钮组等价物是 column_set（每按钮一列）。
func TestActionElemIsColumnSet(t *testing.T) {
	g := actionElem(
		button("甲", map[string]any{"act": "a3_pick", "side": "jia"}, "primary"),
		button("乙", map[string]any{"act": "a3_pick", "side": "yi"}, "primary"),
	)
	if tag, _ := g["tag"].(string); tag != "column_set" {
		t.Fatalf("actionElem 应返回 column_set（2.0 无 action 元素）, got %q", tag)
	}
	cols, _ := g["columns"].([]map[string]any)
	if len(cols) != 2 {
		t.Fatalf("按钮组应有 2 列, got %d", len(cols))
	}
	for i, col := range cols {
		elems, _ := col["elements"].([]map[string]any)
		if len(elems) != 1 {
			t.Fatalf("第 %d 列应含 1 个按钮, got %d", i, len(elems))
		}
		if tag, _ := elems[0]["tag"].(string); tag != "button" {
			t.Errorf("第 %d 列元素应为 button, got %q", i, tag)
		}
	}
}

// 信用面板表格行数封顶（超过折叠），且回验列给出可读标签。
func TestCreditTableCapsRowsAndLabelsResolve(t *testing.T) {
	ev := make([]pipeline.EvidenceOut, 0, 9)
	for i := 0; i < 9; i++ {
		ev = append(ev, pipeline.EvidenceOut{
			SourceRef: fmt.Sprintf("doc%d.md#a~b%d", i, i),
			Status:    model.StatusActive, Credit: 0.5, Sim: 0.5,
			Resolve: model.AnchorDrifted,
		})
	}
	rows := creditTableRows(pipeline.TurnResult{Evidence: ev})
	if len(rows) != creditTableMaxRows {
		t.Fatalf("表格行数应封顶 %d, got %d", creditTableMaxRows, len(rows))
	}
	cell, _ := rows[0]["resolve"].(string)
	if !strings.Contains(cell, "drifted") {
		t.Errorf("回验列应保留原始状态 token, got %q", cell)
	}
	if got := resolveLabel(""); got != "—" {
		t.Errorf("空回验状态应为占位符, got %q", got)
	}
	if got := resolveLabel(model.AnchorResolved); !strings.Contains(got, "resolved") {
		t.Errorf("resolved 回验标签错: %q", got)
	}
}
