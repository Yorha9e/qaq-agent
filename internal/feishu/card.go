package feishu

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/pipeline"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

// 卡片 JSON 2.0 结构（interactive 消息）。以 map 构造后 json.Marshal 成字符串，
// 作为 im.v1.message.create/patch 的 content（msg_type=interactive）。
//
// ── 迁移说明（1.0 → 2.0，2026-11-28）────────────────────────────
//
//	骨架   {"schema":"2.0","header":{…},"body":{"elements":[…]}}
//	       2.0 无顶层 "elements"（元素在 body.elements 内）；2.0 默认宽屏，
//	       故 1.0 的 config.wide_screen_mode 去除；config.update_multi 保留
//	       （A2 重答要对同一张消息二次 patch，1.0 语义要求允许多次更新）。
//	正文   {"tag":"markdown","content":"…"}（1.0 的 div+lark_md 等价物）；
//	       换行用 "\n"；支持 <at>/<link>/<font> 等标签。
//	note   2.0 无 note 元素标签，markdown <note> 语法实测**不渲染** →
//	       用 <font color="grey"> 灰字（实测正常）。
//	action 2.0 **不支持** action 元素标签 → 按钮**直接**放进 body.elements。
//	按钮   {"tag":"button","text":{…},"type":"primary",
//	       "behaviors":[{"type":"callback","value":{…}}]}；
//	       回调 value 结构与 1.0 **完全一致** → 后端 card.action.trigger
//	       的解析（act/trace_id/corr/chat_id/thread_key/mid/q/project/side）
//	       **无需改动**。
//	表格   {"tag":"table","page_size":N,"columns":[{name,display_name,
//	       data_type,width}],"rows":[{列名:纯字符串}]}
//	       —— **行对象按列名做键**（不是 cells）；**单元格值是纯字符串**
//	       （元素数组会被吞、渲染为空——联调实证 2026-11-28）。

// cardSchema 卡片 schema 版本（飞书卡片 JSON 2.0）。
const cardSchema = "2.0"

// card 颜色模板（飞书合法值）。
const (
	tplGrey      = "grey"
	tplWathet    = "wathet"
	tplBlue      = "blue"
	tplGreen     = "green"
	tplYellow    = "yellow"
	tplOrange    = "orange"
	tplRed       = "red"
	tplCarmine   = "carmine"
	tplTurquoise = "turquoise"
)

// CardOpts 渲染一轮问答卡片所需的上下文（按钮回调/溯源用）。
type CardOpts struct {
	TraceID        string
	CorrelationID  string
	ChatID         string
	ThreadKey      string
	PatchMessageID string // 思考中卡 message_id（完成后 patch 用它）
	Project        string
	Question       string   // 原始问题（A2 选项回调重跑用）
	Projects       []string // A2 归属澄清的候选项目（按钮选项）
	TitlePrefix    string
}

// ---- 元素构造（JSON 2.0）----

// mdElem 2.0 markdown 元素（1.0 的 div+lark_md 等价物；换行用 \n）。
func mdElem(content string) map[string]any {
	return map[string]any{"tag": "markdown", "content": content}
}

// plainElem 2.0 纯文本段落（2.0 正文只有 markdown 承载文本，故等价于 mdElem）。
func plainElem(content string) map[string]any {
	return mdElem(content)
}

// hrElem 2.0 分隔线。
func hrElem() map[string]any { return map[string]any{"tag": "hr"} }

// noteElem 2.0 辅助说明：markdown <note> 语法实测**不渲染**（联调 2026-11-28），
// 改用 <font color="grey"> 灰字（实测渲染正常）。
func noteElem(content string) map[string]any {
	return mdElem(`<font color="grey">` + content + `</font>`)
}

// button 2.0 按钮：type + behaviors[callback].value。
// 回调 value 结构与 1.0 一致（后端 card.action.trigger 解析不改）。
func button(text string, value map[string]any, btype string) map[string]any {
	return map[string]any{
		"tag":  "button",
		"text": map[string]any{"tag": "plain_text", "content": text},
		"type": btype,
		"behaviors": []map[string]any{
			{"type": "callback", "value": value},
		},
	}
}

// actionElem 2.0 的**按钮组**（1.0 `action` 元素在 2.0 已废弃 → 等价物为
// `column_set`：每个按钮一列，横向排布）。
//
// 注意：按 2.0 铁律，**当前六态卡片不套这层**——按钮直接进 body.elements
// （实测 code:0 过审的写法即如此）。本函数保留给需要横向排布按钮的调用方。
func actionElem(buttons ...map[string]any) map[string]any {
	cols := make([]map[string]any, 0, len(buttons))
	for _, b := range buttons {
		cols = append(cols, map[string]any{
			"tag":      "column",
			"width":    "auto",
			"elements": []map[string]any{b},
		})
	}
	return map[string]any{
		"tag":                "column_set",
		"flex_mode":          "none",
		"horizontal_spacing": "8px",
		"columns":            cols,
	}
}

// card 组装完整卡片（schema + config + header + body.elements）。
//
// config.update_multi 保留：思考中卡 → 最终卡 → A2 重答再 patch，同一张消息
// 会被更新多次；1.0 语义下 update_multi=false 时二次 patch 会被拒。
func card(template, title string, elements ...map[string]any) map[string]any {
	return map[string]any{
		"schema": cardSchema,
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"template": template,
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"body": map[string]any{"elements": elements},
	}
}

// ---- 各态卡片 ----

// ThinkingCard 思考中占位卡（发送后拿到 message_id，完成时 patch 成最终卡）。
func ThinkingCard(titlePrefix string) map[string]any {
	title := withPrefix(titlePrefix, "🤔 思考中…")
	return card(tplGrey, title,
		mdElem("正在检索知识库并作答，请稍候（通常几秒内更新）。"),
	)
}

// RenderTurnCard 按 pipeline 动作分发到对应态卡片。
func RenderTurnCard(r pipeline.TurnResult, opts CardOpts) map[string]any {
	switch r.Action {
	case credit.ActionA1:
		return answerCard(r, opts, tplYellow, "📗 带保留作答")
	case credit.ActionA2:
		return clarifyCard(r, opts)
	case credit.ActionA3:
		return conflictCard(r, opts)
	case credit.ActionA4:
		return gapCard(r, opts)
	default: // A0
		return answerCard(r, opts, tplGreen, "✅ 问答")
	}
}

// answerCard A0/A1 答案卡：结论 + 引用锚点 + 信用分解面板 + 状态标注 + 👍/👎。
func answerCard(r pipeline.TurnResult, opts CardOpts, template, title string) map[string]any {
	title = withPrefix(opts.TitlePrefix, title)
	if r.Project != "" {
		title = fmt.Sprintf("%s · %s", title, r.Project)
	}
	elems := []map[string]any{
		mdElem(answerBody(r)),
		hrElem(),
	}
	if refs := refsMD(r); refs != "" {
		elems = append(elems, mdElem(refs))
	}
	elems = append(elems, creditPanelElems(r)...)
	elems = append(elems,
		noteElem(statusNote(r)+" · trace "+shortID(r.TraceID)),
		hrElem(),
		// 2.0 无 action 元素：按钮直接进 body.elements。
		button("👍 有用", feedbackValue(opts, r.TraceID, r.CorrelationID, "up"), "primary"),
		button("👎 待改进", feedbackValue(opts, r.TraceID, r.CorrelationID, "down"), "danger"),
	)
	return card(template, title, elems...)
}

// A2 澄清卡按钮上限（飞书卡片按钮过多会被截断/难用）：
// 最多 maxClarifyButtons 个按钮 = 前 maxClarifyProjects 个项目 + 「其他项目」回落。
const (
	maxClarifyButtons  = 5
	maxClarifyProjects = 4
)

// clarifyCard A2 目标式澄清卡：问题 + 选项按钮。
func clarifyCard(r pipeline.TurnResult, opts CardOpts) map[string]any {
	title := withPrefix(opts.TitlePrefix, "❓ 需要澄清")
	elems := []map[string]any{
		mdElem(r.Answer),
		hrElem(),
	}
	// 归属澄清（gate=0）时给候选项目按钮；其余分支给"重新提问"按钮。
	if r.Gate == 0 && len(opts.Projects) > 0 {
		btns := make([]map[string]any, 0, maxClarifyButtons)
		projects := opts.Projects
		truncated := false
		if len(projects) > maxClarifyProjects {
			projects = projects[:maxClarifyProjects]
			truncated = true
		}
		for _, p := range projects {
			btns = append(btns, button(p, map[string]any{
				"act": "a2_pick", "project": p, "chat_id": opts.ChatID,
				"thread_key": opts.ThreadKey, "mid": opts.PatchMessageID,
				"q": truncate(opts.Question, 300),
			}, "primary"))
		}
		// 「其他项目」回落：项目过多时补一个手工澄清入口（不在按钮列表内的项目由用户直接说明）。
		btns = append(btns, button("其他项目", map[string]any{
			"act": "a2_other", "chat_id": opts.ChatID, "thread_key": opts.ThreadKey,
			"mid": opts.PatchMessageID, "q": truncate(opts.Question, 300),
		}, "default"))
		elems = append(elems, btns...)
		if truncated {
			elems = append(elems, noteElem(fmt.Sprintf(
				"候选项目共 %d 个，按钮只列前 %d 个；选「其他项目」并直接说明所属项目即可。",
				len(opts.Projects), maxClarifyProjects)))
		}
	} else {
		elems = append(elems,
			button("换个问法", map[string]any{"act": "noop", "chat_id": opts.ChatID,
				"thread_key": opts.ThreadKey, "mid": opts.PatchMessageID,
				"q":        truncate(opts.Question, 300),
				"trace_id": opts.TraceID, "corr": opts.CorrelationID}, "default"),
		)
	}
	elems = append(elems, noteElem(fmt.Sprintf("trace=%s", shortID(r.TraceID))))
	return card(tplOrange, title, elems...)
}

// conflictCard A3 双面卡：甲/乙摘录+溯源 + [用甲][用乙][都不对]。
func conflictCard(r pipeline.TurnResult, opts CardOpts) map[string]any {
	title := withPrefix(opts.TitlePrefix, "⚔️ 检测到规则冲突")
	if r.Project != "" {
		title = fmt.Sprintf("%s · %s", title, r.Project)
	}
	elems := []map[string]any{
		mdElem(r.Answer), // 已含甲/乙摘录与溯源（pipeline a3Card 预排版）
		hrElem(),
		button("用甲", pickValue(opts, r.TraceID, r.CorrelationID, "jia"), "primary"),
		button("用乙", pickValue(opts, r.TraceID, r.CorrelationID, "yi"), "primary"),
		button("都不对，我来补充", pickValue(opts, r.TraceID, r.CorrelationID, "neither"), "danger"),
		noteElem(fmt.Sprintf("选择将写入反馈事件（哈希链）· trace=%s", shortID(r.TraceID))),
	}
	return card(tplRed, title, elems...)
}

// gapCard A4 缺口卡：GAP 编号。
func gapCard(r pipeline.TurnResult, opts CardOpts) map[string]any {
	title := withPrefix(opts.TitlePrefix, "🕳️ 知识缺口")
	elems := []map[string]any{
		mdElem(r.Answer),
		noteElem(fmt.Sprintf("未编造答案；已登记缺口，补充材料后可重新提问 · trace=%s", shortID(r.TraceID))),
	}
	return card(tplGrey, title, elems...)
}

// NotificationKind 通知卡类型。
type NotificationKind string

const (
	NotifyRegression NotificationKind = "regression" // 回归完成
	NotifyUpdate     NotificationKind = "update"     // 知识更新
	NotifyGap        NotificationKind = "gap"        // GAP 登记
)

// ErrorCard pipeline/发送失败时的降级卡（把思考中卡 patch 成它）。
func ErrorCard(err error) map[string]any {
	msg := "处理失败，请稍后重试。"
	if err != nil {
		msg = "处理失败：" + sanitizeErr(err.Error())
	}
	return card(tplGrey, "⚠️ 处理失败",
		mdElem(msg),
		noteElem("QAQ · 详见服务端日志"),
	)
}

// sanitizeErr 截断过长的错误信息，避免卡片超限（不涉密钥，仅长度保护）。
func sanitizeErr(s string) string {
	r := []rune(s)
	if len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return s
}

// NotificationCard webhook 通知面卡片（回归/更新/GAP）。
func NotificationCard(kind NotificationKind, title, body string) map[string]any {
	template, emoji := tplBlue, "📣"
	switch kind {
	case NotifyRegression:
		template, emoji = tplBlue, "🧪"
	case NotifyUpdate:
		template, emoji = tplTurquoise, "📚"
	case NotifyGap:
		template, emoji = tplCarmine, "🕳️"
	}
	return card(template, fmt.Sprintf("%s %s", emoji, title),
		mdElem(body),
		noteElem("QAQ · 自动通知"),
	)
}

// ---- 内容辅助 ----

// answerBody 答案正文（渲染层净化）：step-5-preview 常把 prompt 的引用格式占位符
// `[SourceRef]` 原样抄进答案（真实引用落在 credit_notes/引用区）——字面占位符剥掉，
// 真实锚点保留（trace 里仍是原始答案，净化只在展示面）。
func answerBody(r pipeline.TurnResult) string {
	body := strings.TrimSpace(r.Answer)
	body = strings.ReplaceAll(body, " [SourceRef]", "")
	body = strings.ReplaceAll(body, "[SourceRef]", "")
	body = strings.TrimSpace(body)
	if body == "" {
		body = "（无答案文本）"
	}
	return body
}

// refsMD 引用锚点（SourceRef）：优先 citations（已回验 resolved），否则列证据 ref。
func refsMD(r pipeline.TurnResult) string {
	refs := r.Citations
	if len(refs) == 0 {
		for _, e := range r.Evidence {
			refs = append(refs, e.SourceRef)
		}
	}
	if len(refs) == 0 {
		return ""
	}
	return "**引用锚点**: " + strings.Join(refs, " · ")
}

// 信用面板（2.0 **原生表格**）：1.0 的 lark_md 文本面板在飞书客户端永远显示为
// 裸 md（用户实证），故改为 table 元素——列 = 引用/状态/credit/sim/回验，
// 行 = 逐条证据（行对象按**列名**做键）。
//
// 说明：五信号（fresh/auth/scope/anchor/conflict）的逐证据分解在 pipeline 内计算并落
// trace JSONL；TurnResult 仅暴露聚合 answer_credit 与逐证据 credit/sim/fuse，故表格呈现
// 这些可得字段并指向 trace_id（详见契约偏离声明）。
const (
	// creditTablePageSize 原生表格每页行数（2.0 table 自带分页）。
	creditTablePageSize = 5
	// creditTableMaxRows 面板最多呈现的证据条数（超出折叠，避免表格过长）。
	creditTableMaxRows = 6
)

// creditTableColumns 信用面板表格列定义（列名 = 行对象的键）。
func creditTableColumns() []map[string]any {
	return []map[string]any{
		{"name": "ref", "display_name": "引用", "data_type": "text", "width": "auto"},
		{"name": "status", "display_name": "状态", "data_type": "text", "width": "auto"},
		{"name": "credit", "display_name": "credit", "data_type": "text", "width": "auto"},
		{"name": "sim", "display_name": "sim", "data_type": "text", "width": "auto"},
		{"name": "resolve", "display_name": "回验", "data_type": "text", "width": "auto"},
	}
}

// creditTableRows 信用面板表格行（每行一个证据；键必须与列名一致）。
func creditTableRows(r pipeline.TurnResult) []map[string]any {
	rows := make([]map[string]any, 0, len(r.Evidence))
	for i, e := range r.Evidence {
		if i >= creditTableMaxRows {
			break
		}
		rows = append(rows, map[string]any{
			"ref":     panelSafeRef(shortRef(e.SourceRef)),
			"status":  prompt.StatusLabel(e.Status),
			"credit":  fmt.Sprintf("%.2f", e.Credit),
			"sim":     fmt.Sprintf("%.2f", e.Sim),
			"resolve": resolveLabel(e.Resolve),
		})
	}
	return rows
}

// creditPanelElems 信用分解面板（2.0）：markdown 摘要 + **原生表格**。
// （trace 指针并入卡底灰字 footer，见 answerCard——实测 <note> 不渲染，灰字为准。）
func creditPanelElems(r pipeline.TurnResult) []map[string]any {
	header := fmt.Sprintf("**信用面板** | answer_credit **%.3f** | 证据 %d 条", r.AnswerCredit, len(r.Evidence))
	flags := []string{}
	if r.ConflictFlag {
		flags = append(flags, "冲突")
	}
	if r.Degraded {
		flags = append(flags, "降级")
	}
	if len(flags) > 0 {
		header += " | " + strings.Join(flags, " ")
	}
	elems := []map[string]any{mdElem(header)}
	if rows := creditTableRows(r); len(rows) > 0 {
		elems = append(elems, map[string]any{
			"tag":       "table",
			"page_size": creditTablePageSize,
			"columns":   creditTableColumns(),
			"rows":      rows,
		})
	}
	return elems
}

// panelSafeRef 面板文本净化：# 在 md 语境被当标题符（不支持且致渲染异常），
// 统一替换为中点；表格单元格虽为纯文本，仍保持净化（口径一致）。
func panelSafeRef(s string) string {
	s = strings.ReplaceAll(s, "#", "·")
	return strings.TrimSpace(s)
}

// resolveLabel 回验状态标签（保留原始英文 token，便于与 trace/服务端对齐）。
func resolveLabel(state string) string {
	switch state {
	case "":
		return "—"
	case model.AnchorResolved:
		return "✓ resolved"
	case model.AnchorDrifted:
		return "⚠️ drifted"
	case model.AnchorUnresolved:
		return "✗ unresolved"
	default:
		return state
	}
}

// statusNote 状态标注：⚠️历史结论 / 缓存截至。
func statusNote(r pipeline.TurnResult) string {
	var parts []string
	for _, e := range r.Evidence {
		if e.Status == model.StatusHistorical {
			parts = append(parts, "⚠️含历史结论，注意时效风险")
			break
		}
	}
	if r.Degraded {
		ts := fmt.Sprintf("%d", r.SnapshotTs)
		parts = append(parts, "缓存截至 "+ts+"，服务端不可达，已降级读本地快照")
	}
	if len(parts) == 0 {
		return "QAQ · 答案经引用回验与信用门禁"
	}
	return strings.Join(parts, "；")
}

func feedbackValue(opts CardOpts, traceID, corr, kind string) map[string]any {
	return map[string]any{
		"act": "fb_" + kind, "trace_id": traceID, "corr": corr,
		"chat_id": opts.ChatID, "thread_key": opts.ThreadKey,
	}
}

// SideLabel 把 A3 按钮的内部 side 值映射为可读标签（与 prompt-suite 的
// 「甲/乙/都不对」一致），便于反馈事件内容可读。
func SideLabel(side string) string {
	switch side {
	case "jia":
		return "甲"
	case "yi":
		return "乙"
	case "neither":
		return "都不对"
	}
	return side
}

// NoopFeedbackContent 「换个问法」按钮落 feedback 的内容（type=correction）：
// 固定前缀 + 原问题（便于后续按原问题重答或补背景）。
func NoopFeedbackContent(question string) string {
	return "换问法:" + strings.TrimSpace(question)
}

func pickValue(opts CardOpts, traceID, corr, side string) map[string]any {
	return map[string]any{
		"act": "a3_pick", "side": side, "trace_id": traceID, "corr": corr,
		"chat_id": opts.ChatID, "thread_key": opts.ThreadKey,
	}
}

func withPrefix(prefix, title string) string {
	if strings.TrimSpace(prefix) == "" {
		return title
	}
	return prefix + " " + title
}

func shortID(id string) string {
	if len(id) > 14 {
		return id[:14]
	}
	return id
}

func shortRef(ref string) string {
	if len(ref) > 28 {
		return "…" + ref[len(ref)-27:]
	}
	return ref
}

func truncate(s string, n int) string {
	if n <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// MarshalCard 将卡片 map 序列化为 JSON 字符串（im 消息 content / webhook card 字段）。
func MarshalCard(c map[string]any) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// SampleCards 生成六态 + 思考中 + 通知卡样张（供 run-evidence 落盘 / 目检）。
// 用构造的 pipeline.TurnResult 驱动真实渲染路径，保证样张与线上同形。
func SampleCards(titlePrefix string) map[string]map[string]any {
	opts := CardOpts{
		TraceID: "t_sample00000000", CorrelationID: "c_sample", ChatID: "oc_demo_chat",
		ThreadKey: "feishu:oc_demo_chat", PatchMessageID: "om_demo_msg",
		Project: "proj-alpha", TitlePrefix: titlePrefix,
		Projects: []string{"proj-alpha", "proj-beta", "proj-gamma"},
		Question: "报销截止后还能提交吗？",
	}
	a0 := pipeline.TurnResult{
		TraceID: opts.TraceID, CorrelationID: opts.CorrelationID, Action: credit.ActionA0,
		Project: "proj-alpha", Gate: 1, AnswerCredit: 0.82, ConflictFlag: false,
		Answer:    "报销需在每月 25 日前提交，逾期转入次月批次 [SourceRef]。\n\ncredit_notes: 使用 finance/policy.md#expense~b3。",
		Citations: []string{"finance/policy.md#expense~b3"},
		Evidence: []pipeline.EvidenceOut{
			{SourceRef: "finance/policy.md#expense~b3", Status: model.StatusActive, SourceType: model.SourceFormal, Text: "报销每月25日前提交", Sim: 0.88, Credit: 0.9, Fuse: 0.86, Resolve: model.AnchorResolved},
			{SourceRef: "finance/faq.md#late~b1", Status: model.StatusHistorical, SourceType: model.SourceChat, Text: "旧：可延至月底", Sim: 0.71, Credit: 0.55, Fuse: 0.6},
		},
		Reason: "answer_credit=0.820≥0.75：直接作答",
	}
	a1 := a0
	a1.Action = credit.ActionA1
	a1.AnswerCredit = 0.63
	a1.Answer = a1.Answer + "\n\n以上答案存在保留：时效信号不足，建议核实生效版本确认。"
	a1.Reason = "answer_credit=0.630∈[0.50,0.75)：带保留+补检索"
	a2 := pipeline.TurnResult{
		TraceID: opts.TraceID, CorrelationID: opts.CorrelationID, Action: credit.ActionA2,
		Gate: 0, AnswerCredit: 0, Answer: "这个问题是关于「proj-alpha」还是「proj-beta」的？还是其他项目？",
		Reason: "归属未确认，先澄清项目",
	}
	a3 := pipeline.TurnResult{
		TraceID: opts.TraceID, CorrelationID: opts.CorrelationID, Action: credit.ActionA3,
		Project: "proj-alpha", Gate: 1, AnswerCredit: 0.4, ConflictFlag: true,
		Answer: "检测到规则冲突，请确认以哪条为准：\n甲：报销25日截止（finance/policy.md#expense~b3，2026-01-10，当前生效）\n乙：报销延至月底（finance/faq.md#late~b1，2025-06-01，⚠️历史结论）\n[都不对，我来补充]",
		Reason: "引用证据间存在未消解冲突：双面呈现求确认",
	}
	a4 := pipeline.TurnResult{
		TraceID: opts.TraceID, CorrelationID: opts.CorrelationID, Action: credit.ActionA4,
		Project: "proj-alpha", Gate: 1, AnswerCredit: 0.1,
		Answer: "知识库中无可靠依据回答该问题（未编造）。已登记知识缺口 #GAP-a1b2c3，补充材料后可重新提问。",
		Reason: "零合格证据：fail-closed",
	}
	return map[string]map[string]any{
		"00-thinking":       ThinkingCard(titlePrefix),
		"01-A0-answer":      RenderTurnCard(a0, opts),
		"02-A1-caveat":      RenderTurnCard(a1, opts),
		"03-A2-clarify":     RenderTurnCard(a2, opts),
		"04-A3-conflict":    RenderTurnCard(a3, opts),
		"05-A4-gap":         RenderTurnCard(a4, opts),
		"06-notify-regress": NotificationCard(NotifyRegression, "回归完成", "smoke 8/8 通过，0 处答案漂移。"),
		"07-notify-update":  NotificationCard(NotifyUpdate, "知识更新", "finance/policy.md 新增 v3，旧版降级为历史结论。"),
		"08-notify-gap":     NotificationCard(NotifyGap, "GAP 登记", "#GAP-a1b2c3：缺「跨项目报销」依据。"),
	}
}
