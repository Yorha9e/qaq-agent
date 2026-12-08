// Package pipeline 是客户端 harness 的轮次编排（对应设计 §4 问答管道）。
//
//	P0 归属(线程继承>--project) → [P1 路由 route-v1(LLM,可跳)] → attribution gate
//	  → retrieve → credit(客户端算 §5) → fuse 排序 → 剪枝 context_budget
//	  → P2 生成 gen-v2/gen-v3/gen-v4(L1…L6,历史入 L5) → 引用回验(/v1/resolve)
//	  → 触发表 → A0 输出 | A1 补检索一轮+同前缀重生成 | A2/A3/A4 模板(零 LLM)
package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/Yorha9e/qaq-agent/internal/signals"
	"github.com/Yorha9e/qaq-agent/internal/slots"
	"github.com/Yorha9e/qaq-agent/internal/thread"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

// shadowRoundInitial / shadowRoundSupplement：shadow 的来源检索轮。
// 记录在 SlotShadow.Round 与 trace event 里，保证 shadow 与最终证据同轮。
const (
	shadowRoundInitial    = "initial"
	shadowRoundSupplement = "supplement"
)

// Pipeline 编排一轮问答的全部依赖。
//
// cfg **必须非 nil**：管道内所有配置读取（retrieval/credit/budget/shadow）都按
// 「必填」处理，nil 防御只会造成两处口径不一致（详见 govFuseEnabled）。
type Pipeline struct {
	cfg       *config.Config
	llm       *llm.Client
	chatFunc  func(context.Context, []llm.Message) (llm.Result, error)
	calc      *credit.Calculator
	tools     *client.ToolClient
	traces    *trace.Sink
	threads   *thread.Store
	govByPath map[string]gov.Manifest
	govLambda float64
}

// New 建 Pipeline。
func New(cfg *config.Config, lm *llm.Client, tools *client.ToolClient, traces *trace.Sink, threads *thread.Store) *Pipeline {
	return &Pipeline{
		cfg: cfg, llm: lm, chatFunc: lm.Chat, calc: credit.NewCalculator(cfg), tools: tools,
		traces: traces, threads: threads,
	}
}

// SetChatFunc 注入聊天调用函数；nil 恢复为 lm.Chat。
// 生产 CLI/Feishu 使用默认单次 Chat；bench 可注入带一次瞬时重试的包装。
func (p *Pipeline) SetChatFunc(fn func(context.Context, []llm.Message) (llm.Result, error)) {
	if fn == nil {
		fn = p.llm.Chat
	}
	p.chatFunc = fn
}

func (p *Pipeline) chat(ctx context.Context, messages []llm.Message) (llm.Result, error) {
	if p.chatFunc != nil {
		return p.chatFunc(ctx, messages)
	}
	return p.llm.Chat(ctx, messages)
}

// SetGovFuse 注入 beta 命名空间治理 manifest 与离线扫描选定的 λ。
// 即使调用本方法，也只有 [beta] enable=true、fuse_v0=true 且项目精确匹配
// [beta] namespace 时才会改变排序；默认配置下是 no-op。
//
// **fail-closed（R6）**：若 manifest 里没有任何「已治理覆盖」文档
// （文档级 CURRENT/STABLE/SUSPECT/STALE/CONFLICT），Trust 先验恒为 0，排序会**静默**从
// credit-fuse 退化成纯相似度——这种退化必须显式拒绝，而不是悄悄发生。
//
// 注：资格门本身按**条目级**口径判定（见 govEvidenceTrust）：conflict 不是 drop reason
// （冲突双方保留 → A3 双面卡片），liveness 用条目 status 映射，不用文档级 CONFLICT。
func (p *Pipeline) SetGovFuse(manifests []gov.Manifest, lambda float64) error {
	if lambda != 0.1 && lambda != 0.2 && lambda != 0.4 && lambda != 0.8 {
		return fmt.Errorf("pipeline: gov fuse lambda must be one of 0.1/0.2/0.4/0.8")
	}
	byPath := make(map[string]gov.Manifest, len(manifests))
	governed := 0
	for i := range manifests {
		m := manifests[i]
		if err := m.Normalize(); err != nil {
			return err
		}
		if gov.TrustPriorAllowed(m.Liveness.State) {
			governed++
		}
		byPath[m.DocPath] = m
	}
	if governed == 0 {
		return fmt.Errorf("pipeline: [beta] fuse_v0 拒绝启用：%d 份 manifest 中没有任何「已治理覆盖」文档"+
			"（文档级 CURRENT/STABLE/SUSPECT/STALE/CONFLICT），Trust 先验恒为 0 → 排序会静默退化为纯相似度。"+
			"请先补治理覆盖（人工标签或机器判定的 CURRENT/STABLE 等），或保持 fuse_v0=false",
			len(manifests))
	}
	p.govByPath, p.govLambda = byPath, lambda
	return nil
}

func (p *Pipeline) govFuseEnabled(project string) bool {
	return p.cfg.Beta.Enable && p.cfg.Beta.FuseV0 &&
		model.ScopeProjPfx+project == p.cfg.Beta.Namespace && len(p.govByPath) > 0
}

// TurnInput 一轮的输入。
type TurnInput struct {
	ThreadID        string
	Question        string
	ExplicitProject string
	CorrelationID   string
	MaxHistory      int
}

// EvidenceOut 是结果中的一条证据（含分解）。
type EvidenceOut struct {
	SourceRef  string  `json:"source_ref"`
	Status     string  `json:"status"`
	SourceType string  `json:"source_type"`
	Text       string  `json:"text"`
	Sim        float64 `json:"sim"`
	Credit     float64 `json:"credit"`
	Fuse       float64 `json:"fuse"`
	FuseRaw    float64 `json:"fuse_raw"`
	Resolve    string  `json:"resolve_state,omitempty"`
}

// TokenUsage token 用量。
type TokenUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Total      int `json:"total_tokens"`
}

// TurnResult 一轮的输出。
type TurnResult struct {
	TraceID               string            `json:"trace_id"`
	CorrelationID         string            `json:"correlation_id"`
	PromptVersion         string            `json:"prompt_version,omitempty"`
	Action                string            `json:"action"`
	Answer                string            `json:"answer"`
	FinishReason          string            `json:"finish_reason,omitempty"`
	SawDone               bool              `json:"saw_done"`
	ContentChars          int               `json:"content_chars"`
	ReasoningChars        int               `json:"reasoning_chars"`
	CloseReason           string            `json:"close_reason"`
	GenerationError       string            `json:"generation_error,omitempty"`
	Project               string            `json:"project"`
	Gate                  int               `json:"gate"`
	AnswerCredit          float64           `json:"answer_credit"`
	ConflictFlag          bool              `json:"conflict_flag"`
	Degraded              bool              `json:"degraded"`
	SnapshotTs            int64             `json:"snapshot_ts,omitempty"`
	Evidence              []EvidenceOut     `json:"evidence"`
	EvidenceOrder         string            `json:"evidence_order"`
	L4Format              string            `json:"l4_format,omitempty"`
	Selection             string            `json:"selection,omitempty"`
	SelectionReplacedRefs []string          `json:"selection_replaced_refs"`
	SelectionAddedRefs    []string          `json:"selection_added_refs"`
	OrderApplied          bool              `json:"order_applied"`
	OrderDiffCount        int               `json:"order_diff_count"`
	PositionChangedRefs   []string          `json:"position_changed_refs"`
	TokenUsage            TokenUsage        `json:"token_usage"`
	Reason                string            `json:"reason"`
	Citations             []string          `json:"citations,omitempty"`
	Shadow                *slots.SlotShadow `json:"shadow,omitempty"`
}

type scoredEv struct {
	hit      model.Hit
	signal   credit.Signal
	evCredit float64
	normSim  float64
	fuse     float64
	govFuse  *gov.Fuse
}

type assessment struct {
	scored       []scoredEv
	answerCredit float64
	conflictFlag bool
	n            int
	// 机判复算用的池统计（trace 落盘）。
	poolSize              int // 服务端返回的命中池大小（融合后、折叠前）
	droppedMinSim         int // 被资格门槛剔除的条数（原 min_sim 语义，零合格→A4）
	droppedStatus         int // 被状态（已失效/锚点不可引用）剔除的条数
	prunedBudget          int // 被 context_budget 剪枝掉的条数
	selection             string
	selectionReplacedRefs []string
	selectionAddedRefs    []string
	chanCount             map[string]int // 各路命中数（口径=客户端折叠后按 matched_by 计；轴 1）
	govDrops              map[string]int // beta Fuse 资格门 drop_reason 分布
}

// Turn 跑一轮完整管道。
func (p *Pipeline) Turn(ctx context.Context, in TurnInput) (TurnResult, error) {
	genVersion := p.cfg.Prompt.GenVersion
	if genVersion == "" {
		genVersion = prompt.VersionGen
	}
	if !prompt.ValidGenVersion(genVersion) {
		return TurnResult{}, fmt.Errorf("pipeline: [prompt] gen_version 非法: %q", genVersion)
	}
	evidenceOrder := p.evidenceOrder()
	if !prompt.ValidEvidenceOrder(evidenceOrder) {
		return TurnResult{}, fmt.Errorf("pipeline: [prompt] evidence_order 非法: %q", evidenceOrder)
	}
	l4Format := p.l4Format()
	if !prompt.ValidL4Format(l4Format) {
		return TurnResult{}, fmt.Errorf("pipeline: [prompt] l4_format 非法: %q", l4Format)
	}
	traceID := genID("t")
	corr := in.CorrelationID
	if corr == "" {
		corr = genID("c")
	}
	if in.MaxHistory <= 0 {
		in.MaxHistory = 6
	}
	tw, err := p.traces.Open(traceID)
	if err != nil {
		return TurnResult{}, err
	}
	defer func() { _ = tw.Close() }()

	usage := TokenUsage{}
	startedAt := time.Now().UnixMilli()
	type pendingTraceEvent struct {
		ts     int64
		kind   string
		fields map[string]any
	}
	var pending []pendingTraceEvent
	startWritten := false
	log := func(kind string, fields map[string]any) {
		fields["correlation_id"] = corr
		ts := time.Now().UnixMilli()
		if !startWritten {
			pending = append(pending, pendingTraceEvent{ts: ts, kind: kind, fields: fields})
			return
		}
		tw.LogAt(ts, kind, traceID, corr, fields)
	}
	// turn_start 的 diff 要等 retrieve/assess 后才能知道；暂存前置事件，并在写
	// turn_start 后按原顺序回放，保证 trace 事件顺序与阶段耗时与默认路径一致。
	startTrace := func(orderApplied bool, diffCount int, changedRefs []string) {
		if startWritten {
			return
		}
		if changedRefs == nil {
			changedRefs = []string{}
		}
		tw.LogAt(startedAt, "turn_start", traceID, corr, map[string]any{
			"question": in.Question, "thread": in.ThreadID, "prompt_version": genVersion,
			"prompt_versions": map[string]string{
				"route": prompt.VersionRoute, "gen": genVersion, "tpl": prompt.VersionTpl,
			},
			"evidence_order": evidenceOrder, "l4_format": l4Format, "order_applied": orderApplied,
			"order_diff_count": diffCount, "position_changed_refs": changedRefs,
		})
		for _, ev := range pending {
			tw.LogAt(ev.ts, ev.kind, traceID, corr, ev.fields)
		}
		pending = nil
		startWritten = true
	}

	// 项目候选（拿名字供 L2/A2；非 LLM 调用）
	projects, _ := p.tools.Projects(ctx)
	projName := map[string]string{}
	projOrder := []string{}
	for _, pr := range projects {
		projName[pr.ID] = pr.Name
		projOrder = append(projOrder, pr.ID)
	}
	nameOf := func(id string) string {
		if n, ok := projName[id]; ok && n != "" {
			return n
		}
		return id
	}

	history := []prompt.Turn{}
	if p.threads != nil && in.ThreadID != "" {
		history, _ = p.threads.History(in.ThreadID)
	}

	// P0 归属：线程继承 > 显式
	project := ""
	gate := 0
	attribSrc := ""
	if p.threads != nil && in.ThreadID != "" {
		if tp, _ := p.threads.Project(in.ThreadID); tp != "" {
			project, gate, attribSrc = tp, 1, "thread"
		}
	}
	if project == "" && in.ExplicitProject != "" {
		project, gate, attribSrc = in.ExplicitProject, 1, "explicit"
	}

	// P1 路由（仅在无归属时；LLM 调用）
	if gate == 0 {
		list := strings.Join(projOrder, ", ")
		recent := renderRecent(history, 2)
		sys := prompt.RouteSystem()
		usr := prompt.RouteUser(list, recent, in.Question)
		res, err := p.chat(ctx, []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: usr}})
		if err == nil && llm.IncompleteCloseReason(res.CloseReason) {
			err = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", res.CloseReason)
		}
		if err != nil {
			startTrace(false, 0, nil)
			log("route_error", withLLMDiagnostics(map[string]any{"error": err.Error()}, res))
			failTurn(log, usage, "route", err, l4Format)
			return TurnResult{}, fmt.Errorf("P1 路由失败: %w", err)
		}
		addUsage(&usage, res)
		route := parseRoute(res.Content)
		log("route", withLLMDiagnostics(map[string]any{"intent": route.Intent, "project_id": route.ProjectID,
			"confidence": route.Confidence, "ambiguous": route.Ambiguous, "tokens": res.TotalTokens}, res))
		if route.ProjectID != "" && route.Confidence >= p.cfg.Credit.Attribution.InferenceMin {
			project, gate, attribSrc = route.ProjectID, 1, "inferred"
			if p.threads != nil && in.ThreadID != "" {
				_ = p.threads.SetProject(in.ThreadID, project)
			}
		}
	}

	// 硬触发：gate=0 → A2 归属澄清（不进检索）
	if gate == 0 {
		startTrace(false, 0, nil)
		a, b := twoCandidates(projOrder, "")
		answer := prompt.A2Attribution(a, b)
		log("action", map[string]any{"action": credit.ActionA2, "reason": "attribution_gate=0", "candidates": []string{a, b}})
		p.persist(in.ThreadID, in.Question, answer)
		return p.finish(TurnResult{
			TraceID: traceID, CorrelationID: corr, PromptVersion: genVersion,
			Action: credit.ActionA2, Answer: answer,
			Project: project, Gate: 0, Reason: "归属未确认，先澄清项目",
			EvidenceOrder: evidenceOrder, L4Format: l4Format, Selection: p.selectionStrategy(), SelectionReplacedRefs: []string{}, SelectionAddedRefs: []string{},
			OrderApplied: false, OrderDiffCount: 0, PositionChangedRefs: []string{},
			TokenUsage: usage, Evidence: []EvidenceOut{},
		}, log)
	}

	log("attribution", map[string]any{"project": project, "gate": gate, "source": attribSrc})

	// retrieve（查询期 embedding 在服务端；Filter 硬执行）
	filter := model.BuildFilter(project, "")
	res, err := p.tools.Retrieve(ctx, model.RetrieveRequest{Query: in.Question, Filter: filter, K: p.cfg.Retrieval.TopK})
	if err != nil {
		startTrace(false, 0, nil)
		failTurn(log, usage, "retrieve", err, l4Format)
		return TurnResult{}, fmt.Errorf("retrieve 失败: %w", err)
	}
	asmt, shadow := p.assessWithIntentShadow(res, project, gate, in.Question, true, shadowRoundInitial)
	dec := p.calc.Trigger(gate, asmt.answerCredit, asmt.conflictFlag, asmt.n)
	orderApplied := dec.Action == credit.ActionA0 || dec.Action == credit.ActionA1
	orderDiffCount, positionChangedRefs := 0, []string{}
	if orderApplied {
		_, orderDiffCount, positionChangedRefs = p.promptEvidence(asmt, project)
	}
	startTrace(orderApplied, orderDiffCount, positionChangedRefs)
	logRetrieve(log, asmt, res.Degraded)
	if shadow != nil {
		log("slot_shadow", map[string]any{
			"round":         shadow.Round,
			"baseline_refs": shadow.BaselineRefs,
			"selected_refs": shadow.SelectedRefs,
			"decision":      shadow.Decision,
		})
	}

	// 触发表
	log("trigger", map[string]any{"action": dec.Action, "answer_credit": asmt.answerCredit,
		"conflict": asmt.conflictFlag, "n": asmt.n, "reason": dec.Reason})
	if !orderApplied {
		log("evidence_order", map[string]any{"round": shadowRoundInitial,
			"evidence_order": evidenceOrder, "order_applied": false,
			"order_diff_count": 0, "position_changed_refs": []string{}})
	}

	result := TurnResult{
		TraceID: traceID, CorrelationID: corr, PromptVersion: genVersion,
		Project: project, Gate: gate,
		AnswerCredit: asmt.answerCredit, ConflictFlag: asmt.conflictFlag,
		Degraded: res.Degraded, SnapshotTs: res.SnapshotTs, Reason: dec.Reason,
		Evidence: evidenceOut(asmt), EvidenceOrder: evidenceOrder, L4Format: l4Format, OrderApplied: orderApplied,
		Selection: asmt.selection, SelectionReplacedRefs: asmt.selectionReplacedRefs, SelectionAddedRefs: asmt.selectionAddedRefs,
		OrderDiffCount: orderDiffCount, PositionChangedRefs: positionChangedRefs,
		Shadow: shadow,
	}

	switch dec.Action {
	case credit.ActionA0:
		p.doGenerate(ctx, log, &usage, &result, asmt, project, nameOf(project), in.Question, history, in.MaxHistory, credit.ActionA0, genVersion, l4Format, shadowRoundInitial)
	case credit.ActionA1:
		p.doA1(ctx, log, &usage, &result, asmt, project, nameOf(project), in.Question, history, in.MaxHistory, filter, genVersion, l4Format)
	case credit.ActionA2:
		lowest := credit.LowestSignal(signalSlice(asmt))
		result.Action = credit.ActionA2
		result.Answer = a2Clarification(lowest, project, nameOf(project), asmt)
		log("action", map[string]any{"action": credit.ActionA2, "lowest_signal": lowest, "answer": result.Answer})
	case credit.ActionA3:
		result.Action = credit.ActionA3
		result.Answer = a3Card(asmt)
		log("action", map[string]any{"action": credit.ActionA3, "answer": result.Answer})
	case credit.ActionA4:
		result.Action = credit.ActionA4
		gapID := genID("")[:6]
		result.Answer = prompt.A4Gap(gapID)
		// GAP 反馈事件入哈希链
		if _, ferr := p.tools.Feedback(ctx, model.FeedbackRequest{
			TraceID: traceID, Type: "gap", Content: in.Question, CorrelationID: corr,
		}); ferr != nil {
			log("gap_feedback_error", map[string]any{"error": ferr.Error()})
		}
		log("action", map[string]any{"action": credit.ActionA4, "gap_id": gapID, "answer": result.Answer})
	}

	// 降级（服务端不可达、读本地快照）：答案标注「缓存截至 ts」
	if result.Degraded && result.Answer != "" {
		ts := time.UnixMilli(result.SnapshotTs).Format("2006-01-02 15:04:05")
		result.Answer = result.Answer + fmt.Sprintf("\n\n（缓存截至 %s，服务端不可达，已降级读本地快照；credit.fresh 已折半）", ts)
		log("degraded", map[string]any{"snapshot_ts": result.SnapshotTs})
	}
	// token usage 回填（此前只累加在局部变量，trace/出参恒为 0）
	result.TokenUsage = usage
	p.persist(in.ThreadID, in.Question, result.Answer)
	return p.finish(result, log)
}

// doGenerate A0 直出：按所选 gen 版本生成 + 引用回验。
func (p *Pipeline) doGenerate(ctx context.Context, log func(string, map[string]any), usage *TokenUsage,
	result *TurnResult, asmt assessment, project, projectName, question string, history []prompt.Turn, maxHistory int, action, genVersion, l4Format, round string) {
	ev, diffCount, changedRefs := p.promptEvidence(asmt, project)
	result.EvidenceOrder = p.evidenceOrder()
	result.L4Format = l4Format
	generationError := ""
	failureAnswer := "（生成失败：prompt 版本非法）"
	switch {
	case !prompt.ValidGenVersion(genVersion):
		generationError = "unsupported prompt version: " + genVersion
	case !prompt.ValidL4Format(l4Format):
		generationError = "unsupported l4_format: " + l4Format
		failureAnswer = "（生成失败：L4 格式非法）"
	}
	sys, usr := prompt.AssembleGenWithVersionAndL4Format(genVersion, l4Format, projectName, project, scopeOf(project), question, action, ev, history, maxHistory)
	if generationError != "" || sys == "" || usr == "" {
		result.OrderApplied = false
		result.OrderDiffCount = 0
		result.PositionChangedRefs = []string{}
		log("evidence_order", map[string]any{"round": round,
			"evidence_order": result.EvidenceOrder, "order_applied": false,
			"order_diff_count": 0, "position_changed_refs": []string{}})
		if generationError == "" {
			generationError = "unsupported prompt version or l4_format"
		}
		log("generate_error", map[string]any{"error": generationError})
		result.Action = action
		result.GenerationError = generationError
		result.Answer = failureAnswer
		return
	}
	result.OrderApplied = true
	result.OrderDiffCount = diffCount
	result.PositionChangedRefs = changedRefs
	log("evidence_order", map[string]any{"round": round,
		"evidence_order": result.EvidenceOrder, "order_applied": true,
		"order_diff_count": diffCount, "position_changed_refs": changedRefs})
	res, err := p.chat(ctx, []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: usr}})
	if err == nil && llm.IncompleteCloseReason(res.CloseReason) {
		err = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", res.CloseReason)
	}
	result.SawDone = res.SawDone
	result.ContentChars = res.ContentChars
	result.ReasoningChars = res.ReasoningChars
	result.CloseReason = res.CloseReason
	result.FinishReason = res.FinishReason
	if err != nil {
		log("generate_error", withLLMDiagnostics(map[string]any{"error": err.Error()}, res))
		result.Action = action
		result.GenerationError = err.Error()
		result.Answer = "（生成失败：LLM 不可达）"
		return
	}
	addUsage(usage, res)
	result.Action = action
	result.Answer = res.Content
	// 引用回验（确定性 /v1/resolve）：只回验答案文本中实际出现的 source_ref
	p.recheckCitations(ctx, log, result, res.Content)
	log("generate", withLLMDiagnostics(map[string]any{
		"action": action, "tokens": res.TotalTokens, "answer_len": len(res.Content),
	}, res))
}

// doA1 带保留作答 + 补检索一轮；补后≥0.75 升级 A0（同前缀重生成）。
func (p *Pipeline) doA1(ctx context.Context, log func(string, map[string]any), usage *TokenUsage,
	result *TurnResult, asmt assessment, project, projectName, question string, history []prompt.Turn, maxHistory int, filter json.RawMessage, genVersion, l4Format string) {
	// 先按 A1 措辞生成
	p.doGenerate(ctx, log, usage, result, asmt, project, projectName, question, history, maxHistory, credit.ActionA1, genVersion, l4Format, shadowRoundInitial)
	if result.GenerationError != "" {
		return
	}
	lowest := credit.LowestSignal(signalSlice(asmt))
	result.Answer = result.Answer + "\n\n" + prompt.A1Tail(signalLabelCN(lowest), missingAspectCN(lowest))
	// A1 轮的引用单独留档（升级后最终答案换证据集，A1 引用可能不在最终证据内）
	a1Citations := append([]string{}, result.Citations...)

	// 补检索一轮：原问题关键词 + 上轮证据标题词，同项目域
	suppQ := supplementQuery(question, asmt)
	supp, err := p.tools.Retrieve(ctx, model.RetrieveRequest{Query: suppQ, Filter: filter, K: p.cfg.Retrieval.TopK})
	if err != nil {
		log("supplement_error", map[string]any{"error": err.Error()})
		return
	}
	// 补检索轮同样计算 shadow：若本轮升级 A0，最终证据来自补检索轮，
	// shadow 必须随之覆盖，否则 TurnResult.Shadow 描述的是首轮池（与最终证据不一致）。
	suppAsmt, suppShadow := p.assessWithIntentShadow(supp, project, result.Gate, question, true, shadowRoundSupplement)
	log("supplement", map[string]any{"query": suppQ, "answer_credit": suppAsmt.answerCredit, "n": suppAsmt.n,
		"selection": suppAsmt.selection, "selection_replaced_refs": suppAsmt.selectionReplacedRefs,
		"selection_added_refs": suppAsmt.selectionAddedRefs})
	if suppShadow != nil {
		log("slot_shadow", map[string]any{
			"round":         suppShadow.Round,
			"baseline_refs": suppShadow.BaselineRefs,
			"selected_refs": suppShadow.SelectedRefs,
			"decision":      suppShadow.Decision,
		})
	}
	if suppAsmt.answerCredit >= p.cfg.Credit.Bands.Answer {
		// 升级 A0：同前缀（L1-L5）重生成，证据换成补检索结果
		log("supplement_upgrade", map[string]any{"to": credit.ActionA0, "answer_credit": suppAsmt.answerCredit,
			"a1_citations": a1Citations})
		// 证据必须先带入 upgraded：否则引用回验遍历不到证据 → citations 恒空
		upgraded := TurnResult{
			Action: credit.ActionA0, Project: project, Gate: result.Gate,
			PromptVersion: genVersion, L4Format: l4Format, Evidence: evidenceOut(suppAsmt),
			Selection: suppAsmt.selection, SelectionReplacedRefs: suppAsmt.selectionReplacedRefs, SelectionAddedRefs: suppAsmt.selectionAddedRefs,
		}
		p.doGenerate(ctx, log, usage, &upgraded, suppAsmt, project, projectName, question, history, maxHistory, credit.ActionA0, genVersion, l4Format, shadowRoundSupplement)
		if upgraded.GenerationError != "" {
			// 可选 A0 升级失败不覆盖已有效交付的 A1；记录后保留原答案/动作/证据。
			log("supplement_error", withLLMDiagnostics(map[string]any{"stage": "upgrade_generate", "error": upgraded.GenerationError}, llm.Result{
				SawDone: upgraded.SawDone, ContentChars: upgraded.ContentChars,
				ReasoningChars: upgraded.ReasoningChars, CloseReason: upgraded.CloseReason,
			}))
			return
		}
		result.Action = credit.ActionA0
		result.Answer = upgraded.Answer
		result.FinishReason = upgraded.FinishReason
		result.SawDone = upgraded.SawDone
		result.ContentChars = upgraded.ContentChars
		result.ReasoningChars = upgraded.ReasoningChars
		result.CloseReason = upgraded.CloseReason
		result.Selection = upgraded.Selection
		result.SelectionReplacedRefs = upgraded.SelectionReplacedRefs
		result.SelectionAddedRefs = upgraded.SelectionAddedRefs
		result.AnswerCredit = suppAsmt.answerCredit
		result.Evidence = upgraded.Evidence
		result.EvidenceOrder = upgraded.EvidenceOrder
		result.L4Format = upgraded.L4Format
		result.OrderApplied = upgraded.OrderApplied
		result.OrderDiffCount = upgraded.OrderDiffCount
		result.PositionChangedRefs = upgraded.PositionChangedRefs
		// shadow 跟随最终证据：升级后最终证据 = 补检索轮证据 → shadow 也换成补检索轮。
		if suppShadow != nil {
			result.Shadow = suppShadow
		}
		// citations 只取最终答案（A0）的引用：A1 轮的引用已在 trace 的 a1_citations 留档，
		// 合并会让 citations ⊄ 最终证据集（语义不成立）。
		result.Citations = upgraded.Citations
		result.Reason = fmt.Sprintf("补检索后 answer_credit=%.3f≥%.2f，升级 A0", suppAsmt.answerCredit, p.cfg.Credit.Bands.Answer)
	}
}

// recheckCitations 对答案中实际引用（source_ref 出现在答案文本）的证据逐个 resolve。
// 回验带摘录指纹（取引用条目正文前 16 字）：同锚点新旧两版并存时，
// 靠摘录判定引用的是哪一版——引用旧版 → drifted（时效风险显式化）。
//
// F1：扫描前剥离 gen-v3 的 ① 证据核对段（答案没有 ①② 段标记时，兜底剔除
// 「不用 <标识>」条目）——明确弃用的证据不得被回验成引用（ledger 行若带引用串会凭空
// 多出引用；模型把 SourceRef 写进「不用」的序号位时，按段边界整段剥离比窄正则更稳）。
// gen-v2 答案没有 ledger 段，行为不变。
//
// 复审 F1-P3：段边界护栏收紧为「区间含『证据核对』表头或含严格形态的 ledger
// 条目行」——gen-v2 正文里的 ①② 序号区间（如「用 30秒」「用 [ref]」「不用2个步骤」）
// 不剥离，区间里的唯一引用照旧被回验成引用；兜底 B3 放宽到含 # 的 path#anchor。
func (p *Pipeline) recheckCitations(ctx context.Context, log func(string, map[string]any), result *TurnResult, answerText string) {
	result.Citations = nil
	scanned := prompt.StripUnusedLedger(answerText)
	for i := range result.Evidence {
		e := &result.Evidence[i]
		if !strings.Contains(scanned, e.SourceRef) {
			continue // 未被答案实际引用，不回验
		}
		rr, err := p.tools.Resolve(ctx, model.ResolveRequest{
			SourceRef: e.SourceRef, Quote: quoteFingerprint(e.Text),
		})
		if err != nil {
			e.Resolve = model.AnchorUnresolved
			continue
		}
		e.Resolve = rr.State
		if rr.State == model.AnchorResolved {
			result.Citations = append(result.Citations, e.SourceRef)
		}
	}
	if len(result.Citations) > 0 {
		log("citation_recheck", map[string]any{"resolved": result.Citations})
	}
}

// quoteFingerprint 取条目正文前 16 字作摘录指纹（与 adapter 的 quoteLen 一致）。
func quoteFingerprint(text string) string {
	r := []rune(strings.TrimSpace(text))
	if len(r) > 16 {
		r = r[:16]
	}
	return string(r)
}

// assess retrieve→credit→fuse→剪枝→answer_credit。
//
// 同 source_ref 去重：supersede 后新旧两版同锚点并存，只保留当前生效版计入 n/mean/max
// （否则 answer_credit 被同一事实的两版虚高）；历史版仅展示并由状态标签标 ⚠️。
func (p *Pipeline) assess(res client.RetrieveResult, project string, gate int) assessment {
	return p.assessWithIntent(res, project, gate, "")
}

func (p *Pipeline) assessWithIntent(res client.RetrieveResult, project string, gate int, question string) assessment {
	asmt, _ := p.assessWithIntentShadow(res, project, gate, question, false, "")
	return asmt
}

// assessWithIntentShadow keeps the baseline path byte-for-byte unchanged. When
// observeShadow is true it computes a pure shadow from the complete sorted pool
// immediately before budget pruning and returns it out-of-band. round records
// which retrieval round the shadow came from so the shadow always describes the
// same pool as the evidence the turn finally answers with.
func (p *Pipeline) assessWithIntentShadow(res client.RetrieveResult, project string, gate int, question string, observeShadow bool, round string) (assessment, *slots.SlotShadow) {
	var sigs []scoredEv
	var sims []float64
	// pool_size = 融合后、折叠前（服务端 PoolSize）；旧快照无该字段时回退命中数。
	poolSize := res.Resp.PoolSize
	if poolSize <= 0 {
		poolSize = len(res.Resp.Hits)
	}
	asmt := assessment{poolSize: poolSize, chanCount: map[string]int{}, govDrops: map[string]int{}}
	// 各路命中数（口径=客户端折叠后：按返回命中的 matched_by 计；服务端池级口径已删除，
	// 两者口径不同——折叠掉的 alias 不计入此处，pool_size 才是池级）。
	for _, h := range res.Resp.Hits {
		for _, ch := range h.Meta.MatchedBy {
			asmt.chanCount[ch]++
		}
	}
	for _, h := range res.Resp.Hits {
		if h.Meta.Status == model.StatusDeprecated {
			asmt.droppedStatus++ // 已失效硬过滤（双保险）
			continue
		}
		if h.Meta.AnchorState == model.AnchorUnresolved {
			asmt.droppedStatus++ // 解析失败→不可引用
			continue
		}
		// 资格门槛：与 benchmark 共用 signals.QualifiedFor（唯一 helper，两种语义）。
		// 管道固定用 beta 语义（服务端逐路资格）：这是**线上管道既有口径**，
		// 改动会改变真实答案与 Mode B 归档行。旧 benchmark 归档用 legacy 语义，
		// 由 [retrieval].qualification_mode 显式切换（见 §8 兼容决策）。
		if !signals.QualifiedFor(h, p.cfg.Retrieval.MinSim, signals.QualModeBeta) {
			asmt.droppedMinSim++ // 被资格门槛剔除：非「合格证据」（零合格→A4）
			continue
		}
		fresh := signals.FreshFor(h.Meta.Status)
		if res.Degraded {
			fresh *= 0.5 // 降级：缓存数据 fresh 折半
		}
		sig := credit.Signal{
			Fresh:    fresh,
			Auth:     signals.AuthFor(h.Meta.SourceType, h.Meta.Alias),
			ScopeFit: signals.ScopeFitFor(h.Meta.Scope, project),
			Anchor:   signals.AnchorFor(h.Meta.AnchorState),
			Conflict: b2f(h.Meta.Conflict),
		}
		sigs = append(sigs, scoredEv{hit: h, signal: sig})
		sims = append(sims, h.Sim)
	}
	for i := range sigs {
		sigs[i].evCredit = p.calc.Evidence(sigs[i].signal)
	}
	norms := credit.NormalizeSims(sims)
	for i := range sigs {
		sigs[i].normSim = norms[i]
		sigs[i].fuse = p.calc.Fuse(norms[i], sigs[i].evCredit)
	}
	if p.govFuseEnabled(project) {
		kept := sigs[:0]
		for i := range sigs {
			s := &sigs[i]
			trust, state := p.govEvidenceTrust(s.hit, project)
			f := gov.FuseV0(gov.FuseInput{
				BaseSim: s.normSim, Trust: trust, LivenessState: state,
				Qualified: true, Deprecated: false, AnchorResolvable: true,
				CurrentIntent: gov.IsCurrentIntent(question),
				// **preserve 语义**：conflict **不是** drop reason——冲突双方都保留，
				// 交给既有 A3 逻辑（conflictFlag=true → A3 双面卡片）。
				// 硬删冲突方会把冲突从证据集里抹掉 → conflictFlag=false → A3 被抑制。
				UnresolvedConflict: false,
				TrustWeight:        p.govLambda,
			})
			if !f.Eligible {
				asmt.govDrops[f.DropReason]++
				continue
			}
			s.fuse, s.govFuse = f.FinalScore, &f
			kept = append(kept, *s)
		}
		sigs = kept
	}
	sort.SliceStable(sigs, func(i, j int) bool {
		if sigs[i].fuse != sigs[j].fuse {
			return sigs[i].fuse > sigs[j].fuse
		}
		return sigs[i].hit.Meta.SourceRef < sigs[j].hit.Meta.SourceRef
	})
	budget := p.cfg.Credit.ContextBudget
	if budget <= 0 {
		budget = 6
	}
	var shadow *slots.SlotShadow
	if observeShadow && p.cfg.Shadow.Enable {
		// The shadow sees the complete sorted admitted pool. Work on a copy and
		// return the result out-of-band; sigs and every baseline field below
		// remain exactly the same as when shadow is disabled.
		pool := append([]scoredEv(nil), sigs...)
		baselineCount := len(pool)
		if baselineCount > budget {
			baselineCount = budget
		}
		rawBaselineRefs := make([]string, 0, baselineCount)
		for _, s := range pool[:baselineCount] {
			rawBaselineRefs = append(rawBaselineRefs, s.hit.Meta.SourceRef)
		}
		// 比较口径统一为 distinct ref（与 slots.Reserve / 离线报告一致）。
		baselineRefs := slots.UniqueRefs(rawBaselineRefs)
		selectedRefs, decision := slots.Reserve(question, slotCandidates(pool), baselineRefs, budget)
		shadow = &slots.SlotShadow{
			BaselineRefs:    baselineRefs,
			RawBaselineRefs: rawBaselineRefs,
			SelectedRefs:    selectedRefs,
			Round:           round,
			Decision:        decision,
		}
	}
	strategy := p.selectionStrategy()
	candidates := make([]credit.EvidenceCandidate, len(sigs))
	for i := range sigs {
		candidates[i] = credit.EvidenceCandidate{SourceRef: sigs[i].hit.Meta.SourceRef, Fuse: sigs[i].fuse}
	}
	selected, replacedRefs, addedRefs := credit.SelectEvidence(candidates, budget, strategy)
	beforeSelection := len(sigs)
	sigs = selectedScoredEvidence(sigs, selected)
	asmt.prunedBudget = beforeSelection - budget
	if asmt.prunedBudget < 0 {
		asmt.prunedBudget = 0
	}
	asmt.selection = strategy
	asmt.selectionReplacedRefs = replacedRefs
	asmt.selectionAddedRefs = addedRefs
	// 同 source_ref 去重：只保留当前生效版计入 n/mean/max
	credits := dedupCredits(sigs)
	// 冲突只在"双方都进入剪枝集"（冲突真正暴露给用户）时才算未消解冲突
	prunedIDs := map[string]bool{}
	for _, s := range sigs {
		for _, id := range s.hit.EntryIDs {
			prunedIDs[id] = true
		}
	}
	conflict := false
	for _, s := range sigs {
		for _, partner := range s.hit.Meta.ConflictWith {
			if prunedIDs[partner] {
				conflict = true
			}
		}
	}
	asmt.scored = sigs
	asmt.conflictFlag = conflict
	asmt.n = len(credits)
	asmt.answerCredit = p.calc.Answer(gate, credits, conflict)
	return asmt, shadow
}

// govEvidenceTrust 解析本条证据生效的 Trust 与 liveness 状态（beta gov fuse 口径）。
//
// **查询感知 + 条目感知**（与离线扫描的 preserve 臂同口径）：
//   - Trust 用 gov.TrustForEvidence 从**原始注册字段**重算：scope_fit 的对照项是
//     **当前问题所属项目**（不是「文档自己的项目」——那是自我比较，scope_fit 会恒为 1.0）；
//     anchor / alias / conflict 用**条目级事实**（hit.Meta）。
//   - liveness 用**条目 status 映射**（active→CURRENT / pending→SUSPECT /
//     historical|deprecated→STALE / 其它→UNKNOWN）：manifest 的**文档级** CONFLICT
//     不得连坐到同文档的正常条目（那会把整篇证据打成不可用，并吞掉 A3 冲突卡片）。
//   - manifest 带显式审计结论（STABLE/STALE，含人工标签）时以该结论为准——
//     那是显式的稳定/陈旧判定，优先于机器状态映射。
//
// 未被 manifest 覆盖 / 缺原始注册事实 / 条目 scope 不可知 → Trust 不覆盖（nil）：
// 按契约 §7 中性（不加不减分），不拿 manifest 的静态审计值冒充条目级 Trust。
func (p *Pipeline) govEvidenceTrust(h model.Hit, project string) (*gov.Trust, string) {
	m, ok := p.govByPath[docPath(h.Meta.SourceRef)]
	if !ok {
		return nil, gov.StateNotCovered
	}
	state := p.govEntryLivenessState(m, h)
	reg := m.Trust.Registration
	if !reg.Complete() {
		return nil, state
	}
	// source_type：**条目事实优先**（hit.Meta），注册字段兜底。
	sourceType := strings.TrimSpace(h.Meta.SourceType)
	if sourceType == "" {
		sourceType = reg.SourceType
	}
	// entry scope：**条目事实**（hit.Meta）。命中条目没有 scope 时**不**回落文档级
	// registration.entry_scope（那是文档级注册事实）——宁可未知，也不假装知道。
	entryScope := strings.TrimSpace(h.Meta.Scope)
	if entryScope == "" {
		return nil, state
	}
	t := gov.TrustForEvidence(gov.TrustRegistration{
		SourceType: sourceType, EntryScope: entryScope,
	}, []string{project}, h.Meta.AnchorState, h.Meta.Alias, h.Meta.Conflict)
	return &t, state
}

// govEntryLivenessState 决定本条证据生效的 liveness 状态（条目级）。
//
// 口径与离线扫描一致（gov.EntryLivenessState 是唯一实现）：文档级 CONFLICT **不连坐**
// （用条目 status 映射）；文档级审计结论（STABLE/STALE）与 UNKNOWN/NOT_COVERED 保留。
func (p *Pipeline) govEntryLivenessState(m gov.Manifest, h model.Hit) string {
	return gov.EntryLivenessState(m, h.Meta.Status)
}

// dedupCredits 按 source_ref 去重后取各条目的 credit（当前生效版优先）。
//
// slot 记录 source_ref → out 下标：同 ref 的新版本可能排在 fuse 序非末位，
// 其后还可能有别的 ref，直接写 out[len(out)-1] 会把 credit 写进别人的槽位
// （历史版 credit 残留 + 另一 ref 的 credit 被覆盖 → answer_credit 算错）。
func dedupCredits(sigs []scoredEv) []float64 {
	primary := map[string]int{} // source_ref → sigs 下标（当前占位版本）
	slot := map[string]int{}    // source_ref → out 下标
	var out []float64
	for i := range sigs {
		ref := sigs[i].hit.Meta.SourceRef
		j, ok := primary[ref]
		if !ok {
			primary[ref] = i
			slot[ref] = len(out)
			out = append(out, sigs[i].evCredit)
			continue
		}
		if preferCurrent(&sigs[i], &sigs[j]) {
			out[slot[ref]] = sigs[i].evCredit
			primary[ref] = i
		}
	}
	return out
}

// preferCurrent 比较同 source_ref 的两个版本谁更「当前」（生效 > 待确认 > 历史；同档版本号大者）。
func preferCurrent(a, b *scoredEv) bool {
	ra, rb := statusRank(a.hit.Meta.Status), statusRank(b.hit.Meta.Status)
	if ra != rb {
		return ra < rb
	}
	return a.hit.Meta.Version > b.hit.Meta.Version
}

// statusRank 时效状态排序位（越小越新）。
func statusRank(status string) int {
	switch status {
	case model.StatusActive:
		return 0
	case model.StatusPending:
		return 1
	case model.StatusHistorical:
		return 2
	default:
		return 3
	}
}

func (p *Pipeline) persist(threadID, q, a string) {
	if p.threads != nil && threadID != "" {
		_ = p.threads.AppendTurn(threadID, q, a)
	}
}

func (p *Pipeline) finish(r TurnResult, log func(string, map[string]any)) (TurnResult, error) {
	if r.SelectionReplacedRefs == nil {
		r.SelectionReplacedRefs = []string{}
	}
	if r.SelectionAddedRefs == nil {
		r.SelectionAddedRefs = []string{}
	}
	log("turn_end", map[string]any{"action": r.Action, "answer_credit": r.AnswerCredit,
		"tokens": r.TokenUsage, "degraded": r.Degraded,
		"evidence_order": r.EvidenceOrder, "l4_format": r.L4Format, "order_applied": r.OrderApplied,
		"order_diff_count": r.OrderDiffCount, "position_changed_refs": r.PositionChangedRefs})
	return r, nil
}

// failTurn 错误路径收尾：落 turn_error（含 error 字段）与 turn_end（action 空），
// 保证每轮 trace 都有终结行（否则失败轮次只留 turn_start/attribution，成为孤儿 trace）。
func failTurn(log func(string, map[string]any), usage TokenUsage, stage string, err error, l4Format string) {
	log("turn_error", map[string]any{"stage": stage, "error": err.Error()})
	log("turn_end", map[string]any{"action": "", "answer_credit": 0,
		"tokens": usage, "degraded": false, "error": true, "l4_format": l4Format})
}

// ---- 辅助 ----

func withLLMDiagnostics(fields map[string]any, res llm.Result) map[string]any {
	if fields == nil {
		fields = map[string]any{}
	}
	fields["saw_done"] = res.SawDone
	fields["content_chars"] = res.ContentChars
	fields["reasoning_chars"] = res.ReasoningChars
	fields["close_reason"] = res.CloseReason
	return fields
}

// logRetrieve 落检索与信用分解：逐命中记五信号 + 归一化前后 sim + 池统计（便于机判复算）。
func logRetrieve(log func(string, map[string]any), asmt assessment, degraded bool) {
	hits := make([]map[string]any, 0, len(asmt.scored))
	for _, s := range asmt.scored {
		fields := map[string]any{
			"source_ref": s.hit.Meta.SourceRef, "sim": round(s.hit.Sim),
			"norm_sim": round(s.normSim),
			"credit":   round(s.evCredit), "fuse": round(s.fuse), "fuse_raw": s.fuse,
			"status": s.hit.Meta.Status, "conflict": s.hit.Meta.Conflict,
			// 五信号分解（契约 §5 的 credit 输入）
			"fresh": round(s.signal.Fresh), "auth": round(s.signal.Auth),
			"scope_fit": round(s.signal.ScopeFit), "anchor": round(s.signal.Anchor),
			"conflict_signal": round(s.signal.Conflict),
			"anchor_state":    s.hit.Meta.AnchorState,
			"version":         s.hit.Meta.Version,
			// 多路召回元数据（轴 1）
			"matched_by": s.hit.Meta.MatchedBy, "rrf": round(s.hit.Meta.RRF),
			"qualified": s.hit.Meta.Qualified,
		}
		if s.govFuse != nil {
			fields["gov_fuse"] = *s.govFuse
		}
		hits = append(hits, fields)
	}
	fields := map[string]any{
		"hits": hits, "n": asmt.n, "answer_credit": round(asmt.answerCredit), "degraded": degraded,
		"pool_size": asmt.poolSize, "dropped_by_min_sim": asmt.droppedMinSim,
		"dropped_by_status": asmt.droppedStatus, "pruned_by_budget": asmt.prunedBudget,
		"selection": asmt.selection, "selection_replaced_refs": asmt.selectionReplacedRefs,
		"selection_added_refs": asmt.selectionAddedRefs,
		"channel_counts":       asmt.chanCount,
	}
	if len(asmt.govDrops) > 0 {
		fields["gov_drop_reasons"] = asmt.govDrops
	}
	log("retrieve", fields)
}

func selectedScoredEvidence(sigs []scoredEv, selected []credit.EvidenceCandidate) []scoredEv {
	// SourceRef 在服务端折叠后按条目唯一；只用 ref 计数，避免 NaN fuse 作为 map key 时永远匹配不上。
	counts := make(map[string]int, len(selected))
	for _, candidate := range selected {
		counts[candidate.SourceRef]++
	}
	out := make([]scoredEv, 0, len(selected))
	for _, s := range sigs {
		ref := s.hit.Meta.SourceRef
		if counts[ref] == 0 {
			continue
		}
		counts[ref]--
		out = append(out, s)
	}
	return out
}

func slotCandidates(sigs []scoredEv) []slots.Candidate {
	out := make([]slots.Candidate, 0, len(sigs))
	for _, s := range sigs {
		out = append(out, slots.Candidate{
			Ref:          s.hit.Meta.SourceRef,
			Doc:          docPath(s.hit.Meta.SourceRef),
			EntryIDs:     append([]string(nil), s.hit.EntryIDs...),
			Conflict:     s.hit.Meta.Conflict,
			ConflictWith: append([]string(nil), s.hit.Meta.ConflictWith...),
			Score:        s.fuse,
			Text:         s.hit.Text,
		})
	}
	return out
}

func evidenceOut(asmt assessment) []EvidenceOut {
	out := make([]EvidenceOut, 0, len(asmt.scored))
	for _, s := range asmt.scored {
		out = append(out, EvidenceOut{
			SourceRef: s.hit.Meta.SourceRef, Status: s.hit.Meta.Status,
			SourceType: s.hit.Meta.SourceType, Text: s.hit.Text,
			Sim: round(s.hit.Sim), Credit: round(s.evCredit), Fuse: round(s.fuse), FuseRaw: s.fuse,
		})
	}
	return out
}

func (p *Pipeline) evidenceOrder() string {
	if p.cfg == nil || p.cfg.Prompt.EvidenceOrder == "" {
		return prompt.EvidenceOrderFuseDesc
	}
	return p.cfg.Prompt.EvidenceOrder
}

func (p *Pipeline) l4Format() string {
	if p.cfg == nil || p.cfg.Prompt.L4Format == "" {
		return prompt.L4FormatBaseline
	}
	return p.cfg.Prompt.L4Format
}

func (p *Pipeline) selectionStrategy() string {
	if p.cfg == nil || p.cfg.Credit.Selection == "" {
		return credit.SelectionFuseDesc
	}
	return p.cfg.Credit.Selection
}

func (p *Pipeline) promptEvidence(asmt assessment, project string) ([]prompt.Evidence, int, []string) {
	original := toPromptEvidence(asmt)
	ordered := prompt.OrderEvidence(original, p.evidenceOrder(), project)
	diffCount, changedRefs := prompt.EvidenceOrderDiff(original, ordered)
	return ordered, diffCount, changedRefs
}

func toPromptEvidence(asmt assessment) []prompt.Evidence {
	out := make([]prompt.Evidence, 0, len(asmt.scored))
	for i, s := range asmt.scored {
		projectID := s.hit.Meta.ProjectID
		if projectID == "" && strings.HasPrefix(s.hit.Meta.Scope, model.ScopeProjPfx) {
			projectID = strings.TrimPrefix(s.hit.Meta.Scope, model.ScopeProjPfx)
		}
		out = append(out, prompt.Evidence{
			SourceRef: s.hit.Meta.SourceRef, Status: s.hit.Meta.Status,
			SourceType: s.hit.Meta.SourceType, Text: s.hit.Text,
			ProjectID: projectID, Conflict: s.hit.Meta.Conflict,
			Fuse: s.fuse, OriginalIndex: i,
		})
	}
	return out
}

func signalSlice(asmt assessment) []credit.Signal {
	out := make([]credit.Signal, 0, len(asmt.scored))
	for _, s := range asmt.scored {
		out = append(out, s.signal)
	}
	return out
}

func docPath(ref string) string {
	if i := strings.IndexByte(ref, '#'); i >= 0 {
		return ref[:i]
	}
	return ref
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func addUsage(u *TokenUsage, r llm.Result) {
	u.Prompt += r.PromptTokens
	u.Completion += r.CompletionTokens
	u.Total += r.TotalTokens
}

func scopeOf(project string) string {
	if project == "" {
		return model.ScopeGlobal
	}
	return model.ScopeProjPfx + project
}

func round(x float64) float64 {
	return float64(int64(x*1000+0.5)) / 1000
}

type routeOut struct {
	Intent     string   `json:"intent"`
	ProjectID  string   `json:"project_id"`
	Confidence float64  `json:"confidence"`
	Ambiguous  []string `json:"ambiguous_terms"`
}

func parseRoute(content string) routeOut {
	var r routeOut
	// 提取首个 JSON 对象（推理模型可能在 content 外带说明）
	start := strings.IndexByte(content, '{')
	end := strings.LastIndexByte(content, '}')
	if start >= 0 && end > start {
		_ = json.Unmarshal([]byte(content[start:end+1]), &r)
	}
	if r.ProjectID == "null" {
		r.ProjectID = ""
	}
	return r
}

func renderRecent(history []prompt.Turn, n int) string {
	if len(history) == 0 {
		return "无"
	}
	if len(history) > n {
		history = history[len(history)-n:]
	}
	var b strings.Builder
	for _, t := range history {
		b.WriteString("用户: " + t.Q + "\n助手: " + t.A + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func twoCandidates(projects []string, prefer string) (string, string) {
	a, b := prefer, ""
	if a == "" && len(projects) > 0 {
		a = projects[0]
	}
	for _, p := range projects {
		if p != a {
			b = p
			break
		}
	}
	if a == "" {
		a = "某项目"
	}
	if b == "" {
		b = "其他项目"
	}
	return a, b
}

func signalLabelCN(sig string) string {
	switch sig {
	case "fresh":
		return "时效"
	case "auth":
		return "来源权威"
	case "scope":
		return "范围"
	case "anchor":
		return "锚点"
	default:
		return "证据"
	}
}

func a2Clarification(lowest, project, projectName string, asmt assessment) string {
	switch lowest {
	case "fresh":
		oldV, newV := temporalVersions(asmt)
		return prompt.A2Temporal(oldV, newV)
	case "scope":
		return prompt.A2Scope(projectName)
	case "auth":
		return prompt.A2Evidence("权威来源")
	case "anchor":
		return prompt.A2Evidence("可定位的原文")
	default:
		return prompt.A2Evidence("相关证据")
	}
}

// temporalVersions 从证据池取真实的历史版/生效版（source_ref + 版本号）；
// 取不到才回落字面量（不编造版本号）。
func temporalVersions(asmt assessment) (string, string) {
	const (
		fallbackOld = "旧版本"
		fallbackNew = "新版本"
	)
	// 优先同 source_ref 的历史版/生效版配对
	for i := range asmt.scored {
		h := &asmt.scored[i]
		if h.hit.Meta.Status != model.StatusHistorical {
			continue
		}
		for j := range asmt.scored {
			c := &asmt.scored[j]
			if c.hit.Meta.SourceRef != h.hit.Meta.SourceRef {
				continue
			}
			if c.hit.Meta.Status == model.StatusActive || c.hit.Meta.Status == model.StatusPending {
				return versionLabel(h), versionLabel(c)
			}
		}
	}
	// 回落：任意历史版 + 任意生效版
	oldLabel, newLabel := fallbackOld, fallbackNew
	for i := range asmt.scored {
		s := &asmt.scored[i]
		switch s.hit.Meta.Status {
		case model.StatusHistorical:
			if oldLabel == fallbackOld {
				oldLabel = versionLabel(s)
			}
		case model.StatusActive, model.StatusPending:
			if newLabel == fallbackNew {
				newLabel = versionLabel(s)
			}
		}
	}
	return oldLabel, newLabel
}

// versionLabel 版本标签：source_ref + 版本号。
func versionLabel(s *scoredEv) string {
	return fmt.Sprintf("%s v%d", s.hit.Meta.SourceRef, s.hit.Meta.Version)
}

// a3Card 冲突卡片：用 Meta.ConflictWith 建伙伴映射，取「伙伴也在剪枝集」的真实冲突对渲染甲/乙。
func a3Card(asmt assessment) string {
	byEntry := map[string]*scoredEv{}
	for i := range asmt.scored {
		s := &asmt.scored[i]
		for _, id := range s.hit.EntryIDs {
			byEntry[id] = &asmt.scored[i]
		}
	}
	var sideA, sideB *scoredEv
	for i := range asmt.scored {
		s := &asmt.scored[i]
		for _, partner := range s.hit.Meta.ConflictWith {
			p, ok := byEntry[partner]
			if !ok || p == s {
				continue // 伙伴不在剪枝集：冲突未真正暴露给用户
			}
			sideA, sideB = s, p
			break
		}
		if sideA != nil {
			break
		}
	}
	var b strings.Builder
	b.WriteString(prompt.TplA3Header)
	if sideA != nil {
		b.WriteString("\n" + prompt.A3Side("甲", snippet(sideA.hit.Text), sideA.hit.Meta.SourceRef,
			dateOf(sideA), prompt.StatusLabel(sideA.hit.Meta.Status)))
	}
	if sideB != nil {
		b.WriteString("\n" + prompt.A3Side("乙", snippet(sideB.hit.Text), sideB.hit.Meta.SourceRef,
			dateOf(sideB), prompt.StatusLabel(sideB.hit.Meta.Status)))
	}
	b.WriteString("\n" + prompt.TplA3Footer)
	return b.String()
}

// dateOf 条目时间戳（缺失回落到"时间未标注"，不拿版本号冒充日期）。
func dateOf(s *scoredEv) string {
	if s.hit.Meta.Date != "" {
		return s.hit.Meta.Date
	}
	return "时间未标注"
}

func snippet(text string) string {
	r := []rune(text)
	if len(r) <= 40 {
		return text
	}
	return string(r[:40]) + "…"
}

// missingAspectCN A1 尾部「建议核实什么」——按最低信号分支给对应说法。
func missingAspectCN(lowest string) string {
	switch lowest {
	case "fresh":
		return "生效版本确认"
	case "scope":
		return "项目内专属约定"
	case "auth":
		return "权威来源"
	case "anchor":
		return "可定位的原文"
	default:
		return "缺失规则面"
	}
}

func supplementQuery(question string, asmt assessment) string {
	words := []string{question}
	for i, s := range asmt.scored {
		if i >= 3 {
			break
		}
		r := []rune(strings.TrimSpace(s.hit.Text))
		if len(r) > 8 {
			r = r[:8]
		}
		words = append(words, string(r))
	}
	return strings.Join(words, " ")
}

func genID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	s := hex.EncodeToString(b)
	if prefix != "" {
		return prefix + "_" + s
	}
	return s
}
