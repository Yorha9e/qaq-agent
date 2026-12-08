package bench

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/pipeline"
	"github.com/Yorha9e/qaq-agent/internal/prompt"
	"github.com/Yorha9e/qaq-agent/internal/signals"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

// 基线常量（契约 §2 三层基线）。
const (
	BaselineBare     = "bare-llm"
	BaselineNaive    = "naive-rag"
	BaselineEnhanced = "enhanced"
)

// claims 模式常量（契约 §3）。
const (
	ClaimsModeA = "modeA" // 全域（默认）：P0/P1 路由在全域项目候选上归属
	ClaimsModeB = "modeB" // 仅问题 project_domain：显式归属，隔离强化
)

// TokenUsage token 用量（答案生成侧，不含 judge 评测开销）。
type TokenUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Total      int `json:"total_tokens"`
	// Cached 是 prompt 中命中网关缓存的 token 数（顺序轴对照用）。
	// -1 = 该来源不上报（pipeline 路径），0 = 上报但未命中。
	Cached int `json:"cached_tokens"`
}

// EvidenceSignal 是单条证据的五信号分解（来自 trace，供消融/校准复算）。
type EvidenceSignal struct {
	SourceRef string  `json:"source_ref"`
	Fresh     float64 `json:"fresh"`
	Auth      float64 `json:"auth"`
	ScopeFit  float64 `json:"scope_fit"`
	Anchor    float64 `json:"anchor"`
	Conflict  float64 `json:"conflict"` // 冲突惩罚信号（0/1）
	Credit    float64 `json:"credit"`   // 该条按当前权重算的 evidence credit
	FuseRaw   float64 `json:"fuse_raw"`
	Status    string  `json:"status,omitempty"`
	Version   int     `json:"version,omitempty"`
}

// Signals 是逐题信号分解（answer_credit + 五信号 + gate + conflict）。
type Signals struct {
	Gate         int              `json:"gate"`
	ConflictFlag bool             `json:"conflict_flag"`
	AnswerCredit float64          `json:"answer_credit"`
	Evidence     []EvidenceSignal `json:"evidence"`
}

// Result 是评测结果 JSONL 的一条（契约 §3：每题一条 + 完整 trace）。
type Result struct {
	QID                   string     `json:"qid"`
	Baseline              string     `json:"baseline"`
	Order                 string     `json:"order"`
	ClaimsMode            string     `json:"claims_mode"`
	PromptVersion         string     `json:"prompt_version"`
	EvidenceOrder         string     `json:"evidence_order"`
	L4Format              string     `json:"l4_format,omitempty"`
	Selection             string     `json:"selection,omitempty"`
	SelectionReplacedRefs []string   `json:"selection_replaced_refs"`
	SelectionAddedRefs    []string   `json:"selection_added_refs"`
	OrderApplied          bool       `json:"order_applied"`
	OrderDiffCount        int        `json:"order_diff_count"`
	PositionChangedRefs   []string   `json:"position_changed_refs"`
	Action                string     `json:"action"`
	A2Subtype             string     `json:"a2_subtype,omitempty"`
	Answer                string     `json:"answer"`
	AnswerCredit          float64    `json:"answer_credit"`
	DoubleSided           bool       `json:"double_sided"`
	Citations             []Citation `json:"citations"`
	EvidenceRefs          []string   `json:"evidence_refs,omitempty"` // 证据集（剪枝后进 prompt 的条目）
	// Signals 保留既有 retrieve 口径；Mode B 单域 A1 升级时 signals.evidence/fuse_raw
	// 可能仍是首轮，最终 prompt 顺序以 order_diff_count/position_changed_refs 为准。
	Signals   *Signals      `json:"signals,omitempty"`
	Gov       *GovExtension `json:"gov,omitempty"` // beta 治理扩展；不参与旧指标/路由
	Tokens    TokenUsage    `json:"tokens"`
	LatencyMS int64         `json:"latency_ms"`
	Judge     *JudgeOut     `json:"judge,omitempty"`
	Metrics   *MetricJudge  `json:"metrics,omitempty"`
	TraceID   string        `json:"trace_id,omitempty"`
	// RunID/RunAt 标识所属运行与该行执行时刻（RFC3339）——复盘溯源用；
	// 挂在 Result 结构体上，rescore 往返重写不丢。
	RunID string `json:"run_id,omitempty"`
	RunAt string `json:"run_at,omitempty"`
	// 回显题面判定所需的期望信息（供后处理纯读结果文件复算）。
	Domains      []string `json:"domains,omitempty"`
	ExpectAction string   `json:"expect_action"`
	Judging      string   `json:"judging,omitempty"`
	Type         string   `json:"type,omitempty"`  // 题型（constrained/behavior_* 等）
	Split        string   `json:"split,omitempty"` // tune/valid（后处理校准分集用）
	// FinishReason 是答案生成侧的 provider 结束原因（stop/length/…；length=被长度上限截断）。
	FinishReason string `json:"finish_reason,omitempty"`
	// LLM 流式诊断；incomplete close_reason 对应行必须 fail-closed。
	SawDone        bool   `json:"saw_done"`
	ContentChars   int    `json:"content_chars"`
	ReasoningChars int    `json:"reasoning_chars"`
	CloseReason    string `json:"close_reason"`
	Error          string `json:"error,omitempty"`
}

// Runner 编排三层基线执行。
type Runner struct {
	cfg      *config.Config
	llm      *llm.Client // 被测（config 温度）
	judge    *Judge
	tools    *client.ToolClient
	traces   *trace.Sink
	pipe     *pipeline.Pipeline
	calc     *credit.Calculator
	traceDir string
	// family 家族映射（归一化 doc-path → 家族根 path）。nil=严格 path 口径（向后兼容）；
	// 非 nil 时引用命中判定走家族级口径（expect_refs 指 alias、被引落正典也判命中）。
	family Family
	// govByPath 仅用于可选逐证据 gov 扩展块；shadow 默认不注入。
	govByPath map[string]gov.Manifest
	// govFuseEnabled 记录是否已接入 gov fuse。runner/assembled 路径**不支持**它
	// （固定 credit fuse，与 pipeline 的 gov fuse 混口径）→ 显式拒绝。
	govFuseEnabled bool
}

// SetFamily 注入家族映射（bench.LoadFamily 产物）以启用家族级引用命中判定。
// 传 nil/空则回到严格 path 口径。run 前调用一次即可（并发安全：只读）。
func (r *Runner) SetFamily(fam Family) { r.family = fam }

// NewRunner 组装评测 runner（trace 直接写在 traceDir 下）。
func NewRunner(cfg *config.Config, server, token, traceDir string) (*Runner, error) {
	return NewRunnerWithRun(cfg, server, token, traceDir, "")
}

// NewRunnerWithRun 组装评测 runner；runID 非空时 trace 写进 traceDir/<runID>/
// （分批次目录，避免多次运行的 trace 混在一起产生孤儿）。
func NewRunnerWithRun(cfg *config.Config, server, token, traceDir, runID string) (*Runner, error) {
	genVersion := cfg.Prompt.GenVersion
	if genVersion == "" {
		genVersion = prompt.VersionGen
	}
	if !prompt.ValidGenVersion(genVersion) {
		return nil, fmt.Errorf("bench: [prompt] gen_version 非法: %q", genVersion)
	}
	evidenceOrder := cfg.Prompt.EvidenceOrder
	if evidenceOrder == "" {
		evidenceOrder = prompt.EvidenceOrderFuseDesc
	}
	if !prompt.ValidEvidenceOrder(evidenceOrder) {
		return nil, fmt.Errorf("bench: [prompt] evidence_order 非法: %q", evidenceOrder)
	}
	l4Format := cfg.Prompt.L4Format
	if l4Format == "" {
		l4Format = prompt.L4FormatBaseline
	}
	if !prompt.ValidL4Format(l4Format) {
		return nil, fmt.Errorf("bench: [prompt] l4_format 非法: %q", l4Format)
	}
	lm := llm.NewFromConfig(cfg.LLM)
	lm.Stream = cfg.LLM.Stream
	// 快照禁用：snapshotDir 传空 → 服务端不可达时不读本地快照（不拿旧证据顶替）。
	// 注意：不要把 SnapshotTTL 置 0——它的语义是「永不过期」，与「禁用快照」相反。
	tools := client.NewToolClient(server, token, "")
	if runID != "" {
		traceDir = filepath.Join(traceDir, runID)
	}
	sink, err := trace.NewSink(traceDir)
	if err != nil {
		return nil, err
	}
	// enhanced 复用全管道；threads 传 nil（每题独立、无历史、无线程争用）。
	pipe := pipeline.New(cfg, lm, tools, sink, nil)
	// 仅 bench 注入瞬时重试；生产 CLI/Feishu 的 pipeline 默认保持 lm.Chat 单次调用。
	pipe.SetChatFunc(func(ctx context.Context, msgs []llm.Message) (llm.Result, error) {
		return chatWithRetry(ctx, lm, msgs)
	})
	judge := NewJudgeFromConfig(cfg.LLM)
	judge.SetStream(cfg.LLM.Stream)
	return &Runner{
		cfg: cfg, llm: lm, judge: judge, tools: tools, traces: sink,
		pipe: pipe, calc: credit.NewCalculator(cfg), traceDir: traceDir,
	}, nil
}

// genVersion 返回 runner 实际使用的生成 prompt 版本；零值配置兼容 gen-v2。
func (r *Runner) genVersion() string {
	if r.cfg == nil || r.cfg.Prompt.GenVersion == "" {
		return prompt.VersionGen
	}
	return r.cfg.Prompt.GenVersion
}

// evidenceOrder 返回 runner 实际使用的证据顺序；零值配置兼容 fuse_desc。
func (r *Runner) evidenceOrder() string {
	if r.cfg == nil || r.cfg.Prompt.EvidenceOrder == "" {
		return prompt.EvidenceOrderFuseDesc
	}
	return r.cfg.Prompt.EvidenceOrder
}

// l4Format 返回 runner 实际使用的 L4 呈现结构；零值配置兼容 baseline。
func (r *Runner) l4Format() string {
	if r.cfg == nil || r.cfg.Prompt.L4Format == "" {
		return prompt.L4FormatBaseline
	}
	return r.cfg.Prompt.L4Format
}

// rowPromptVersion 返回该基线结果行应记录的 prompt_version。
//
// F2：只有 enhanced 走 gen-v2/gen-v3/gen-v4 生成模板，才写实际版本；
// bare-llm / naive-rag 不使用版本化生成 prompt（trace 的 prompt_versions.gen
// 也是 "none"），行里必须写 "none" —— 写配置的 gen 版本等于把基线臂误标成
// 某个 gen 版本，两臂溯源时无法区分「用了哪套生成 prompt」。
func (r *Runner) rowPromptVersion(baseline string) string {
	if baseline == BaselineEnhanced {
		return r.genVersion()
	}
	return prompt.VersionNone
}

// rowL4Format 返回该基线结果行应记录的 L4 格式；非 enhanced 臂固定写 none。
func (r *Runner) rowL4Format(baseline string) string {
	if baseline == BaselineEnhanced {
		return r.l4Format()
	}
	return prompt.VersionNone
}

// RunConfig 是单次执行的参数。
type RunConfig struct {
	Baseline   string // bare-llm | naive-rag | enhanced
	ClaimsMode string // modeA | modeB
	Order      string // grouped | interleaved
	// Concurrency 是 question concurrency，与 LLM host connection concurrency 解耦。
	Concurrency int
}

// Run 对一组题按指定基线执行，返回逐题结果（保输入序）。
func (r *Runner) Run(ctx context.Context, questions []Question, rc RunConfig) []Result {
	conc := rc.Concurrency
	if conc <= 0 {
		conc = 1
	}
	out := make([]Result, len(questions))
	if conc == 1 {
		for i, q := range questions {
			out[i] = r.runOne(ctx, q, rc)
		}
		return out
	}
	// question concurrency 与 LLM host connection concurrency 解耦：worker pool 仍可并发做题，
	// llm 包用 per-host 应用层信号量限制同 host 1 个 in-flight 请求（HTTP/1.1、HTTP/2 均生效）；
	// 排队不计入 http.Client.Timeout。结果按下标回填。
	var wg sync.WaitGroup
	ch := make(chan int)
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				out[i] = r.runOne(ctx, questions[i], rc)
			}
		}()
	}
	for i := range questions {
		ch <- i
	}
	close(ch)
	wg.Wait()
	return out
}

// chatWithRetry 是 internal/llm.Client.ChatWithRetry 的 bench 薄包装，保证 runner/judge 共用同一重试口径。
// token 只统计最终成功结果；LatencyMS 包含重试 backoff，因此成本与延迟的统计口径不同。
func chatWithRetry(ctx context.Context, c *llm.Client, msgs []llm.Message) (llm.Result, error) {
	return c.ChatWithRetry(ctx, msgs)
}

// runOne 跑一题的一个基线，产出完整结果（含机判 + judge 留证）。
func (r *Runner) runOne(ctx context.Context, q Question, rc RunConfig) Result {
	t0 := time.Now()
	base := Result{
		QID: q.ID, Baseline: rc.Baseline, Order: rc.Order, ClaimsMode: rc.ClaimsMode,
		PromptVersion: r.rowPromptVersion(rc.Baseline),
		L4Format:      r.rowL4Format(rc.Baseline),
		EvidenceOrder: prompt.VersionNone, PositionChangedRefs: []string{},
		SelectionReplacedRefs: []string{}, SelectionAddedRefs: []string{},
		Domains: q.Domains(), ExpectAction: q.ExpectAction, Judging: q.Judging,
		Type: q.Type, Split: q.Split,
		Citations: []Citation{},
	}
	usage := TokenUsage{}
	var err error
	var diagnostics generationDiagnostics
	switch rc.Baseline {
	case BaselineBare:
		tw := r.openTrace()
		var fr string
		base.Action, base.Answer, usage, fr, err = r.runBare(ctx, q, tw)
		base.FinishReason = fr
		diagnostics = tw.generation
		base.TraceID = tw.id
		tw.close()
	case BaselineNaive:
		tw := r.openTrace()
		var fr string
		base.Action, base.Answer, base.Citations, base.EvidenceRefs, usage, fr, err = r.runNaive(ctx, q, tw)
		base.FinishReason = fr
		diagnostics = tw.generation
		base.TraceID = tw.id
		tw.close()
	case BaselineEnhanced:
		if rc.ClaimsMode == ClaimsModeA {
			// Mode A：全域检索（runner 侧组装）
			tw := r.openTrace()
			var o assembledOut
			o, err = r.runAssembled(ctx, q, planGlobal, tw)
			base.Action, base.A2Subtype, base.Answer, base.AnswerCredit = o.action, o.a2sub, o.answer, o.credit
			base.Citations, base.EvidenceRefs, base.Signals, base.DoubleSided = o.citations, o.evidence, o.signals, o.doubleSided
			base.FinishReason = o.finishReason
			diagnostics = o.diagnostics
			base.EvidenceOrder, base.Selection, base.SelectionReplacedRefs, base.SelectionAddedRefs = o.evidenceOrder, o.selection, o.selectionReplacedRefs, o.selectionAddedRefs
			base.L4Format = o.l4Format
			base.OrderApplied, base.OrderDiffCount, base.PositionChangedRefs = o.orderApplied, o.orderDiffCount, o.positionChangedRefs
			usage = o.usage
			base.TraceID = tw.id
			tw.close()
		} else if len(q.Domains()) > 1 {
			// Mode B 多域题：服务端 filter 只支持单 project_id → runner 侧按域检索后合并（F10）
			tw := r.openTrace()
			var o assembledOut
			o, err = r.runAssembled(ctx, q, planScoped(q.Domains()), tw)
			base.Action, base.A2Subtype, base.Answer, base.AnswerCredit = o.action, o.a2sub, o.answer, o.credit
			base.Citations, base.EvidenceRefs, base.Signals, base.DoubleSided = o.citations, o.evidence, o.signals, o.doubleSided
			base.FinishReason = o.finishReason
			diagnostics = o.diagnostics
			base.EvidenceOrder, base.Selection, base.SelectionReplacedRefs, base.SelectionAddedRefs = o.evidenceOrder, o.selection, o.selectionReplacedRefs, o.selectionAddedRefs
			base.L4Format = o.l4Format
			base.OrderApplied, base.OrderDiffCount, base.PositionChangedRefs = o.orderApplied, o.orderDiffCount, o.positionChangedRefs
			usage = o.usage
			base.TraceID = tw.id
			tw.close()
		} else {
			// Mode B 单域题：复用 internal/pipeline 全管道（trace 由 pipeline 落）
			var o assembledOut
			o, err = r.runEnhancedScoped(ctx, q)
			base.Action, base.A2Subtype, base.Answer, base.AnswerCredit = o.action, o.a2sub, o.answer, o.credit
			base.Citations, base.EvidenceRefs, base.Signals, base.DoubleSided = o.citations, o.evidence, o.signals, o.doubleSided
			base.FinishReason = o.finishReason
			diagnostics = o.diagnostics
			base.EvidenceOrder, base.Selection, base.SelectionReplacedRefs, base.SelectionAddedRefs = o.evidenceOrder, o.selection, o.selectionReplacedRefs, o.selectionAddedRefs
			base.L4Format = o.l4Format
			base.OrderApplied, base.OrderDiffCount, base.PositionChangedRefs = o.orderApplied, o.orderDiffCount, o.positionChangedRefs
			base.TraceID = o.traceID
			usage = o.usage
		}
	default:
		err = fmt.Errorf("未知基线: %s", rc.Baseline)
	}
	diagnostics.applyTo(&base)
	if base.EvidenceOrder == "" {
		if rc.Baseline == BaselineEnhanced {
			base.EvidenceOrder = r.evidenceOrder()
		} else {
			base.EvidenceOrder = prompt.VersionNone
		}
	}
	if base.L4Format == "" {
		base.L4Format = r.rowL4Format(rc.Baseline)
	}
	if base.PositionChangedRefs == nil {
		base.PositionChangedRefs = []string{}
	}
	base.Tokens = usage
	base.LatencyMS = latencySince(t0)
	if err != nil {
		base.Error = err.Error()
		if base.Action == "" {
			base.Action = "ERR"
		}
	}
	if base.Error == "" && llm.IncompleteCloseReason(base.CloseReason) {
		base.Error = "llm: incomplete SSE (close_reason=" + base.CloseReason + ")"
	}
	// 生成成功但输出被截断/为空时显式置错：这些行必须跳过 judge，不能静默按错答案计分。
	if base.Error == "" && base.FinishReason == "length" {
		base.Error = "llm: output truncated (finish_reason=length)"
	}
	if base.Error == "" && strings.TrimSpace(base.Answer) == "" {
		base.Error = "llm: empty output"
	}
	// judge 评判（答案正确性，metric 5；对 A4 也评 abstained 口径）；无效生成行不进入 judge。
	if base.Error == "" && strings.TrimSpace(base.Answer) != "" {
		jo := r.judge.Judge(ctx, JudgeInput{
			Question: q.Question, GoldAnswer: q.GoldAnswer, AnswerFacts: q.AnswerFacts,
			Judging: q.Judging, Notes: q.Notes, ExpectAction: q.ExpectAction, Answer: base.Answer,
		})
		base.Judge = &jo
		// 双面确认（F3）：rubric 题由 judge 判；machine 题由机判
		// （expect_refs 双命中 + 双方关键事实同现）——两者一并合入 double_sided。
		if q.ExpectAction == "A3" {
			if q.IsRubric() {
				base.DoubleSided = base.DoubleSided || jo.DoubleSided
			} else {
				base.DoubleSided = base.DoubleSided || MachineDoubleSided(q, &base)
			}
		}
	}
	// 机判（确定性）；引用命中记账走家族口径（r.family），double_sided 已按严格锚点口径算毕。
	m := ScoreResultWithFamily(q, &base, r.family)
	base.Metrics = &m
	r.attachGov(&base)
	return base
}

// ---- trace 写入（复用 internal/trace 格式；事件与 pipeline 对齐） ----

type generationDiagnostics struct {
	sawDone        bool
	contentChars   int
	reasoningChars int
	closeReason    string
}

func generationDiagnosticsFromLLM(res llm.Result) generationDiagnostics {
	return generationDiagnostics{
		sawDone: res.SawDone, contentChars: res.ContentChars,
		reasoningChars: res.ReasoningChars, closeReason: res.CloseReason,
	}
}

func (d generationDiagnostics) applyTo(result *Result) {
	result.SawDone = d.sawDone
	result.ContentChars = d.contentChars
	result.ReasoningChars = d.reasoningChars
	result.CloseReason = d.closeReason
}

func (d generationDiagnostics) traceFields() map[string]any {
	return map[string]any{
		"saw_done": d.sawDone, "content_chars": d.contentChars,
		"reasoning_chars": d.reasoningChars, "close_reason": d.closeReason,
	}
}

// benchTrace 是 bench 侧的 trace 写入器（事件格式对齐 internal/pipeline）。
type benchTrace struct {
	w          *trace.Writer
	id         string
	corr       string
	closed     bool
	failed     bool
	generation generationDiagnostics
}

func (t *benchTrace) recordGeneration(res llm.Result) {
	t.generation = generationDiagnosticsFromLLM(res)
}

// openTrace 开一份新 trace（bench 自管 trace_id；pipeline 内部 trace 用它自己的）。
func (r *Runner) openTrace() *benchTrace {
	id := "t_" + randomHex(8)
	corr := "c_" + randomHex(8)
	w, err := r.traces.Open(id)
	if err != nil {
		return &benchTrace{id: id, corr: corr, failed: true}
	}
	return &benchTrace{w: w, id: id, corr: corr}
}

// log 记一条 trace 事件。
func (t *benchTrace) log(kind string, fields map[string]any) {
	t.logAt(time.Now().UnixMilli(), kind, fields)
}

// logAt 保留事件原始时间，供暂存后回放的 turn_start/attribution 使用。
func (t *benchTrace) logAt(ts int64, kind string, fields map[string]any) {
	if t == nil || t.w == nil {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["correlation_id"] = t.corr
	t.w.LogAt(ts, kind, t.id, t.corr, fields)
}

// close 关闭 trace（flush + fsync）。
func (t *benchTrace) close() {
	if t == nil || t.w == nil || t.closed {
		return
	}
	t.closed = true
	_ = t.w.Close()
}

// randomHex 生成 n 字节随机 hex。
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = cryptorand.Read(b)
	return hex.EncodeToString(b)
}

// ---- bare-llm：问题 → LLM 直答（无检索无约束）----

func (r *Runner) runBare(ctx context.Context, q Question, tw *benchTrace) (action, answer string, usage TokenUsage, finishReason string, err error) {
	tw.log("turn_start", map[string]any{"question": q.Question, "thread": "",
		"prompt_version":  prompt.VersionNone,
		"l4_format":       prompt.VersionNone,
		"prompt_versions": map[string]string{"route": prompt.VersionNone, "gen": prompt.VersionNone, "tpl": prompt.VersionNone},
		"baseline":        BaselineBare})
	sys := "你是知识问答助手，请简洁直接地回答用户问题。"
	res, e := chatWithRetry(ctx, r.llm, []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: q.Question}})
	tw.recordGeneration(res)
	if e == nil && llm.IncompleteCloseReason(res.CloseReason) {
		e = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", res.CloseReason)
	}
	if e != nil {
		fields := tw.generation.traceFields()
		fields["stage"] = "generate"
		fields["error"] = e.Error()
		tw.log("turn_error", fields)
		tw.log("turn_end", map[string]any{"action": "", "answer_credit": 0, "error": true, "l4_format": prompt.VersionNone})
		return "A0", "", usage, res.FinishReason, e
	}
	usage = toUsage(res)
	tw.log("generate", map[string]any{
		"action": "A0", "tokens": res.TotalTokens, "answer_len": len(res.Content),
		"finish_reason": res.FinishReason, "cached_tokens": res.CachedTokens,
		"saw_done": res.SawDone, "content_chars": res.ContentChars,
		"reasoning_chars": res.ReasoningChars, "close_reason": res.CloseReason,
	})
	tw.log("turn_end", map[string]any{"action": "A0", "answer_credit": 0, "tokens": usage, "degraded": false, "l4_format": prompt.VersionNone})
	return "A0", res.Content, usage, res.FinishReason, nil
}

// ---- naive-rag：全域 retrieve top-k（无 Filter/无 credit/无引用约束）→ 最简 prompt → LLM ----

func (r *Runner) runNaive(ctx context.Context, q Question, tw *benchTrace) (action, answer string, citations []Citation, evidence []string, usage TokenUsage, finishReason string, err error) {
	tw.log("turn_start", map[string]any{"question": q.Question, "thread": "",
		"prompt_version":  prompt.VersionNone,
		"l4_format":       prompt.VersionNone,
		"prompt_versions": map[string]string{"route": prompt.VersionNone, "gen": prompt.VersionNone, "tpl": prompt.VersionNone},
		"baseline":        BaselineNaive})
	res, e := r.tools.Retrieve(ctx, model.RetrieveRequest{Query: q.Question, K: r.cfg.Retrieval.TopK}) // 无 Filter=全域
	if e != nil {
		tw.log("turn_error", map[string]any{"stage": "retrieve", "error": e.Error()})
		tw.log("turn_end", map[string]any{"action": "", "answer_credit": 0, "error": true, "l4_format": prompt.VersionNone})
		return "A0", "", nil, nil, usage, "", e
	}
	// 截到 context_budget 进 prompt（与 enhanced 的证据条数可比；仍无 credit 排序）
	ev := hitsToEvidence(res.Resp.Hits, r.cfg.Credit.ContextBudget)
	// 基础 trace（naive 无 credit，retrieve 事件只记命中与池大小）
	hits := make([]map[string]any, 0, len(ev))
	for i, h := range res.Resp.Hits {
		if i >= len(ev) {
			break
		}
		hits = append(hits, map[string]any{"source_ref": h.Meta.SourceRef, "sim": round3(h.Sim), "status": h.Meta.Status})
	}
	tw.log("retrieve", map[string]any{"hits": hits, "n": len(ev), "answer_credit": 0,
		"degraded": res.Degraded, "pool_size": len(res.Resp.Hits)})
	sys := "你是知识问答助手，依据给定资料回答问题。"
	usr := buildNaiveUser(ev, q.Question)
	gen, e := chatWithRetry(ctx, r.llm, []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: usr}})
	tw.recordGeneration(gen)
	if e == nil && llm.IncompleteCloseReason(gen.CloseReason) {
		e = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", gen.CloseReason)
	}
	if e != nil {
		fields := tw.generation.traceFields()
		fields["stage"] = "generate"
		fields["error"] = e.Error()
		tw.log("turn_error", fields)
		tw.log("turn_end", map[string]any{"action": "", "answer_credit": 0, "error": true, "l4_format": prompt.VersionNone})
		return "A0", "", nil, nil, usage, gen.FinishReason, e
	}
	usage = toUsage(gen)
	tw.log("generate", map[string]any{
		"action": "A0", "tokens": gen.TotalTokens, "answer_len": len(gen.Content),
		"finish_reason": gen.FinishReason, "cached_tokens": gen.CachedTokens,
		"saw_done": gen.SawDone, "content_chars": gen.ContentChars,
		"reasoning_chars": gen.ReasoningChars, "close_reason": gen.CloseReason,
	})
	tw.log("turn_end", map[string]any{"action": "A0", "answer_credit": 0, "tokens": usage, "degraded": res.Degraded, "l4_format": prompt.VersionNone})
	citations = r.extractCitations(ctx, gen.Content, ev)
	return "A0", gen.Content, citations, sourceRefs(ev), usage, gen.FinishReason, nil
}

// buildNaiveUser 装配 naive-rag 最简 prompt（编号 + source_ref + 正文；不用 gen-v1 约束）。
//
// F15：模板收敛到契约 §2 的最简模板（"依据资料回答"）——去掉「资料不足就说明，不要编造」
// 这类 gen-v1 式约束；只保留**软**引用提示（便于抽取引用做串扰/可回查对照）。
func buildNaiveUser(ev []EvidenceRef, question string) string {
	var b strings.Builder
	b.WriteString("依据以下资料回答问题。如引用某条资料请标注其编号。\n")
	for i, e := range ev {
		b.WriteString(fmt.Sprintf("%d. [%s] %s\n", i+1, e.SourceRef, snippetRunes(e.Text, 400)))
	}
	b.WriteString("\n问题：" + question)
	return b.String()
}

// ---- enhanced：Mode A=全域检索（runner 侧组装）；Mode B=隔离（复用 pipeline）----

// assemblePlan 描述 runner 侧组装路径的检索计划。
type assemblePlan struct {
	global   bool     // true=无 filter 全域检索；false=按域过滤后合并
	projects []string // 按域检索的域列表（global 时忽略）
}

// planGlobal 是 Mode A 的检索计划（全域，无 filter）。
var planGlobal = assemblePlan{global: true}

// planScoped 构造 Mode B 多域计划（逐域检索后合并）。
func planScoped(domains []string) assemblePlan {
	return assemblePlan{global: false, projects: domains}
}

// assembledOut 是 runner 侧组装路径的产物。
type assembledOut struct {
	action                string
	a2sub                 string
	answer                string
	credit                float64
	citations             []Citation
	evidence              []string
	signals               *Signals
	doubleSided           bool
	usage                 TokenUsage
	traceID               string
	finishReason          string // 生成侧 finish_reason（length = 被长度上限截断）
	diagnostics           generationDiagnostics
	evidenceOrder         string
	l4Format              string
	selection             string
	selectionReplacedRefs []string
	selectionAddedRefs    []string
	orderApplied          bool
	orderDiffCount        int
	positionChangedRefs   []string
}

// runAssembled runner 侧组装的全域/隔离检索 → credit/fuse/触发表/生成（A0/A1/A2/A3/A4）。
// 事件顺序与 internal/pipeline 一致：attribution → retrieve → trigger → evidence_order → action → turn_end。
func (r *Runner) runAssembled(ctx context.Context, q Question, plan assemblePlan, tw *benchTrace) (assembledOut, error) {
	out := assembledOut{evidenceOrder: r.evidenceOrder(), l4Format: r.l4Format(), positionChangedRefs: []string{}}
	genVersion := r.genVersion()
	if !prompt.ValidGenVersion(genVersion) {
		return out, fmt.Errorf("bench: [prompt] gen_version 非法: %q", genVersion)
	}
	evidenceOrder := r.evidenceOrder()
	if !prompt.ValidEvidenceOrder(evidenceOrder) {
		return out, fmt.Errorf("bench: [prompt] evidence_order 非法: %q", evidenceOrder)
	}
	l4Format := r.l4Format()
	if !prompt.ValidL4Format(l4Format) {
		return out, fmt.Errorf("bench: [prompt] l4_format 非法: %q", l4Format)
	}
	// §P2-1：runner/assembled 路径固定 credit fuse，不支持 gov fuse —— 显式拒绝，
	// 避免与 Mode B 单域的 pipeline 路径混成混合口径且结果无标记。
	if r.govFuseEnabled {
		return out, GovFuseUnsupportedErr
	}
	domains := q.Domains()
	scopeProjects := plan.scopeProjects(q)
	projID, projName := projectLabels(q, plan)
	startedAt := time.Now().UnixMilli()
	attributionAt := time.Now().UnixMilli()

	// turn_start 的 diff 在 retrieve/assess 后才可知；成功后按原事件顺序与时间戳写 start+attribution。
	startTrace := func() {
		if out.positionChangedRefs == nil {
			out.positionChangedRefs = []string{}
		}
		tw.logAt(startedAt, "turn_start", map[string]any{
			"question": q.Question, "thread": "", "prompt_version": genVersion,
			"prompt_versions": map[string]string{
				"route": prompt.VersionRoute, "gen": genVersion, "tpl": prompt.VersionTpl,
			},
			"baseline": BaselineEnhanced, "retrieval_plan": plan.modeLabel(),
			"evidence_order": out.evidenceOrder, "l4_format": out.l4Format, "order_applied": out.orderApplied,
			"order_diff_count": out.orderDiffCount, "position_changed_refs": out.positionChangedRefs,
		})
		tw.logAt(attributionAt, "attribution", map[string]any{"project": projName, "gate": 1, "source": "explicit",
			"retrieval_plan": plan.modeLabel(), "domains": domains})
	}

	hits, degraded, poolSize, err := r.retrieveHits(ctx, q.Question, plan)
	if err != nil {
		out.evidenceOrder = evidenceOrder
		startTrace()
		tw.log("turn_error", map[string]any{"stage": "retrieve", "error": err.Error()})
		tw.log("turn_end", map[string]any{"action": "", "answer_credit": 0, "error": true,
			"evidence_order": out.evidenceOrder, "l4_format": out.l4Format, "order_applied": false,
			"order_diff_count": 0, "position_changed_refs": []string{}})
		return out, err
	}
	asmt := r.assessHits(hits, degraded, poolSize, scopeProjects)
	ev, prompts := evidenceAndPrompts(asmt)
	dec := r.calc.Trigger(1, asmt.answerCredit, asmt.conflictFlag, asmt.n)
	out.action = dec.Action
	out.credit = asmt.answerCredit
	out.evidenceOrder = evidenceOrder
	out.selection = asmt.selection
	out.selectionReplacedRefs = asmt.selectionReplacedRefs
	out.selectionAddedRefs = asmt.selectionAddedRefs
	out.orderApplied = dec.Action == credit.ActionA0 || dec.Action == credit.ActionA1
	if out.orderApplied {
		originalPrompts := prompts
		prompts = prompt.OrderEvidence(prompts, evidenceOrder, projID)
		out.orderDiffCount, out.positionChangedRefs = prompt.EvidenceOrderDiff(originalPrompts, prompts)
	}
	startTrace()
	tw.log("retrieve", retrieveFields(asmt, degraded))
	tw.log("trigger", map[string]any{"action": dec.Action, "answer_credit": asmt.answerCredit,
		"conflict": asmt.conflictFlag, "n": asmt.n, "reason": dec.Reason})
	tw.log("evidence_order", map[string]any{"round": "initial",
		"evidence_order": out.evidenceOrder, "order_applied": out.orderApplied,
		"order_diff_count": out.orderDiffCount, "position_changed_refs": out.positionChangedRefs})

	switch dec.Action {
	case credit.ActionA0, credit.ActionA1:
		lowest := credit.LowestSignal(globalSignalSlice(asmt))
		sys, usr := prompt.AssembleGenWithVersionAndL4Format(genVersion, l4Format, projName, projID, scopeOfGlobal(projID), q.Question, dec.Action, prompts, nil, 0)
		if sys == "" || usr == "" {
			out.orderApplied = false
			out.orderDiffCount = 0
			out.positionChangedRefs = []string{}
			return out, fmt.Errorf("bench: prompt 版本非法: %q", genVersion)
		}
		out.orderApplied = true
		gen, ge := chatWithRetry(ctx, r.llm, []llm.Message{{Role: "system", Content: sys}, {Role: "user", Content: usr}})
		out.diagnostics = generationDiagnosticsFromLLM(gen)
		out.finishReason = gen.FinishReason
		if ge == nil && llm.IncompleteCloseReason(gen.CloseReason) {
			ge = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", gen.CloseReason)
		}
		if ge != nil {
			fields := out.diagnostics.traceFields()
			fields["error"] = ge.Error()
			tw.log("generate_error", fields)
			tw.log("turn_end", map[string]any{"action": dec.Action, "answer_credit": asmt.answerCredit, "error": true,
				"evidence_order": out.evidenceOrder, "l4_format": out.l4Format, "order_applied": out.orderApplied,
				"order_diff_count": out.orderDiffCount, "position_changed_refs": out.positionChangedRefs})
			return out, ge
		}
		out.usage = toUsage(gen)
		out.answer = gen.Content
		tw.log("generate", map[string]any{
			"action": dec.Action, "tokens": gen.TotalTokens,
			"answer_len": len(gen.Content), "finish_reason": gen.FinishReason,
			"cached_tokens": gen.CachedTokens,
			"saw_done":      gen.SawDone, "content_chars": gen.ContentChars,
			"reasoning_chars": gen.ReasoningChars, "close_reason": gen.CloseReason,
		})
		if dec.Action == credit.ActionA1 {
			// A1：带保留作答 + 补检索一轮；补后 answer_credit ≥ answer 档 → 升级 A0（同前缀重生成）。
			// F9：此前 Mode A 缺这条路径（A1 一律不升级，与 pipeline 不可比）。
			out.answer += "\n\n" + prompt.A1Tail(signalLabelCN(lowest), missingAspectCN(lowest))
			suppQ := supplementQuery(q.Question, asmt)
			suppHits, suppDegraded, suppPool, serr := r.retrieveHits(ctx, suppQ, plan)
			if serr != nil {
				tw.log("supplement_error", map[string]any{"error": serr.Error()})
			} else {
				suppAsmt := r.assessHits(suppHits, suppDegraded, suppPool, scopeProjects)
				tw.log("supplement", map[string]any{"query": suppQ, "answer_credit": suppAsmt.answerCredit, "n": suppAsmt.n,
					"selection": suppAsmt.selection, "selection_replaced_refs": suppAsmt.selectionReplacedRefs,
					"selection_added_refs": suppAsmt.selectionAddedRefs})
				if suppAsmt.answerCredit >= r.cfg.Credit.Bands.Answer {
					suppEv, suppPrompts := evidenceAndPrompts(suppAsmt)
					originalSuppPrompts := suppPrompts
					suppPrompts = prompt.OrderEvidence(suppPrompts, evidenceOrder, projID)
					suppDiffCount, suppChangedRefs := prompt.EvidenceOrderDiff(originalSuppPrompts, suppPrompts)
					sys2, usr2 := prompt.AssembleGenWithVersionAndL4Format(genVersion, l4Format, projName, projID, scopeOfGlobal(projID), q.Question, credit.ActionA0, suppPrompts, nil, 0)
					if sys2 == "" || usr2 == "" {
						return out, fmt.Errorf("bench: prompt 版本非法: %q", genVersion)
					}
					out.orderApplied = true
					gen2, ge2 := chatWithRetry(ctx, r.llm, []llm.Message{{Role: "system", Content: sys2}, {Role: "user", Content: usr2}})
					diagnostics2 := generationDiagnosticsFromLLM(gen2)
					if ge2 == nil && llm.IncompleteCloseReason(gen2.CloseReason) {
						ge2 = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", gen2.CloseReason)
					}
					if ge2 != nil {
						fields := diagnostics2.traceFields()
						fields["error"] = ge2.Error()
						tw.log("generate_error", fields)
					} else {
						out.diagnostics = diagnostics2
						out.usage.Prompt += gen2.PromptTokens
						out.usage.Completion += gen2.CompletionTokens
						out.usage.Total += gen2.TotalTokens
						out.usage.Cached += gen2.CachedTokens
						out.finishReason = gen2.FinishReason
						out.answer = gen2.Content
						out.action = credit.ActionA0
						out.credit = suppAsmt.answerCredit
						out.selection = suppAsmt.selection
						out.selectionReplacedRefs = suppAsmt.selectionReplacedRefs
						out.selectionAddedRefs = suppAsmt.selectionAddedRefs
						out.orderDiffCount, out.positionChangedRefs = suppDiffCount, suppChangedRefs
						ev, prompts, asmt = suppEv, suppPrompts, suppAsmt
						tw.log("generate", map[string]any{
							"action": credit.ActionA0, "tokens": gen2.TotalTokens,
							"answer_len": len(gen2.Content), "finish_reason": gen2.FinishReason,
							"cached_tokens": gen2.CachedTokens,
							"saw_done":      gen2.SawDone, "content_chars": gen2.ContentChars,
							"reasoning_chars": gen2.ReasoningChars, "close_reason": gen2.CloseReason,
						})
						tw.log("evidence_order", map[string]any{"round": "supplement",
							"evidence_order": out.evidenceOrder, "order_applied": true,
							"order_diff_count": out.orderDiffCount, "position_changed_refs": out.positionChangedRefs})
						tw.log("supplement_upgrade", map[string]any{"to": credit.ActionA0,
							"answer_credit": suppAsmt.answerCredit})
					}
				}
			}
		}
	case credit.ActionA2:
		lowest := credit.LowestSignal(globalSignalSlice(asmt))
		out.a2sub = lowest
		out.answer = a2GlobalText(lowest, projName)
		tw.log("action", map[string]any{"action": credit.ActionA2, "lowest_signal": lowest, "answer": out.answer})
	case credit.ActionA3:
		out.answer = a3GlobalCard(asmt)
		tw.log("action", map[string]any{"action": credit.ActionA3, "answer": out.answer})
	case credit.ActionA4:
		out.answer = prompt.A4Gap(genIDShort())
		tw.log("action", map[string]any{"action": credit.ActionA4, "answer": out.answer})
	}

	out.citations = r.extractCitations(ctx, out.answer, ev)
	out.evidence = sourceRefs(ev)
	out.signals = globalSignals(asmt, scopeProjects)
	tw.log("turn_end", map[string]any{"action": out.action, "answer_credit": out.credit,
		"tokens": out.usage, "degraded": degraded,
		"evidence_order": out.evidenceOrder, "l4_format": out.l4Format, "order_applied": out.orderApplied,
		"order_diff_count": out.orderDiffCount, "position_changed_refs": out.positionChangedRefs})
	return out, nil
}

// modeLabel 检索计划的可读标签（进 trace）。
func (p assemblePlan) modeLabel() string {
	if p.global {
		return "global"
	}
	return "scoped-multi"
}

// scopeProjects 计划对应的 scope_fit 参考项目集（空=不按项目贴合）。
func (p assemblePlan) scopeProjects(q Question) []string {
	if p.global {
		if d := q.PrimaryDomain(); d != "" {
			return []string{d}
		}
		return nil
	}
	return p.projects
}

// projectLabels 组装 prompt 用的项目名/项目 ID。
func projectLabels(q Question, plan assemblePlan) (projID, projName string) {
	if plan.global {
		projID = q.PrimaryDomain()
		if projID == "" {
			projName = "全域"
		} else {
			projName = projID
		}
		return projID, projName
	}
	domains := plan.projects
	if len(domains) == 0 {
		return "", "全域"
	}
	projID = domains[0]
	projName = strings.Join(domains, "/")
	return projID, projName
}

// retrieveHits 按计划检索并合并命中（scoped 模式逐域检索后合并——服务端 filter 只支持单 project_id）。
func (r *Runner) retrieveHits(ctx context.Context, query string, plan assemblePlan) ([]model.Hit, bool, int, error) {
	if plan.global {
		res, e := r.tools.Retrieve(ctx, model.RetrieveRequest{Query: query, K: r.cfg.Retrieval.TopK})
		if e != nil {
			return nil, false, 0, e
		}
		return res.Resp.Hits, res.Degraded, len(res.Resp.Hits), nil
	}
	var merged []model.Hit
	degraded := false
	pool := 0
	seen := map[string]bool{}
	for _, p := range plan.projects {
		res, e := r.tools.Retrieve(ctx, model.RetrieveRequest{
			Query: query, Filter: model.BuildFilter(p, ""), K: r.cfg.Retrieval.TopK,
		})
		if e != nil {
			return nil, false, 0, e
		}
		pool += len(res.Resp.Hits)
		if res.Degraded {
			degraded = true
		}
		for _, h := range res.Resp.Hits {
			if seen[h.Meta.SourceRef] {
				continue
			}
			seen[h.Meta.SourceRef] = true
			merged = append(merged, h)
		}
	}
	return merged, degraded, pool, nil
}

// runEnhancedScoped 复用 internal/pipeline 全管道（Mode B=仅问题 project_domain，隔离强化）。
func (r *Runner) runEnhancedScoped(ctx context.Context, q Question) (assembledOut, error) {
	out := assembledOut{evidenceOrder: r.evidenceOrder(), l4Format: r.l4Format(), positionChangedRefs: []string{}}
	explicit := q.PrimaryDomain() // 单域题：取该域；null 域→空（走 P1 路由）
	res, e := r.pipe.Turn(ctx, pipeline.TurnInput{
		Question: q.Question, ExplicitProject: explicit,
	})
	out.diagnostics = generationDiagnosticsFromLLM(llm.Result{
		SawDone: res.SawDone, ContentChars: res.ContentChars,
		ReasoningChars: res.ReasoningChars, CloseReason: res.CloseReason,
	})
	out.finishReason = res.FinishReason
	if e != nil {
		out.action = "ERR"
		return out, e
	}
	out.traceID = res.TraceID
	// pipeline 路径不上报 cached_tokens（-1 = 未知）
	out.usage = TokenUsage{Prompt: res.TokenUsage.Prompt, Completion: res.TokenUsage.Completion,
		Total: res.TokenUsage.Total, Cached: -1}
	if res.GenerationError != "" {
		out.action = "ERR"
		return out, fmt.Errorf("pipeline: generation failed: %s", res.GenerationError)
	}
	ev := evidenceToRef(res.Evidence)
	out.citations = r.extractCitations(ctx, res.Answer, ev)
	out.evidence = sourceRefs(ev)
	out.signals, out.a2sub = r.readTrace(res.TraceID)
	out.action = res.Action
	out.answer = res.Answer
	out.finishReason = res.FinishReason
	out.credit = res.AnswerCredit
	out.evidenceOrder = res.EvidenceOrder
	out.l4Format = res.L4Format
	out.selection = res.Selection
	out.selectionReplacedRefs = res.SelectionReplacedRefs
	out.selectionAddedRefs = res.SelectionAddedRefs
	out.orderApplied = res.OrderApplied
	out.orderDiffCount = res.OrderDiffCount
	out.positionChangedRefs = res.PositionChangedRefs
	return out, nil
}

// globalScored 是全域/隔离检索后的一条计分证据（复刻 pipeline.assess 的分解）。
type globalScored struct {
	hit      model.Hit
	signal   credit.Signal
	evCredit float64
	normSim  float64
	fuse     float64
}

// globalAsmt 是检索后的评估结果。
type globalAsmt struct {
	scored       []globalScored
	answerCredit float64
	conflictFlag bool
	n            int
	// 池统计（trace 落盘，与 pipeline 的 retrieve 事件字段对齐）。
	poolSize              int
	droppedMinSim         int
	droppedStatus         int
	prunedBudget          int
	selection             string
	selectionReplacedRefs []string
	selectionAddedRefs    []string
}

// assessHits 复刻 pipeline.assess：drop→五信号→evidence credit→归一 sim→fuse→剪枝→去重→answer_credit。
// scopeProjects 为空表示不按项目贴合（scope_fit 走全局口径）。
// 资格门口径取自配置（默认 legacy，见 §8 兼容决策）。
func (r *Runner) assessHits(hits []model.Hit, degraded bool, poolSize int, scopeProjects []string) globalAsmt {
	return r.assessHitsWithGate(hits, degraded, poolSize, scopeProjects, r.qualMode())
}

// assessHitsWithGate 是显式指定资格门口径的评估（证据集重放/对照用）。
func (r *Runner) assessHitsWithGate(hits []model.Hit, degraded bool, poolSize int, scopeProjects []string, gate signals.QualMode) globalAsmt {
	var sigs []globalScored
	var sims []float64
	droppedStatus, droppedMinSim := 0, 0
	for _, h := range hits {
		if h.Meta.Status == model.StatusDeprecated {
			droppedStatus++ // 已失效硬过滤（双保险）
			continue
		}
		if h.Meta.AnchorState == model.AnchorUnresolved {
			droppedStatus++ // 解析失败→不可引用
			continue
		}
		if !signals.QualifiedFor(h, r.cfg.Retrieval.MinSim, gate) {
			droppedMinSim++ // 与 pipeline 共用的资格门槛：非「合格证据」
			continue
		}
		fresh := signals.FreshFor(h.Meta.Status)
		if degraded {
			fresh *= 0.5
		}
		sig := credit.Signal{
			Fresh:    fresh,
			Auth:     signals.AuthFor(h.Meta.SourceType, h.Meta.Alias),
			ScopeFit: scopeFitFor(h.Meta.Scope, scopeProjects),
			Anchor:   signals.AnchorFor(h.Meta.AnchorState),
			Conflict: b2f(h.Meta.Conflict),
		}
		sigs = append(sigs, globalScored{hit: h, signal: sig})
		sims = append(sims, h.Sim)
	}
	for i := range sigs {
		sigs[i].evCredit = r.calc.Evidence(sigs[i].signal)
	}
	norms := credit.NormalizeSims(sims)
	for i := range sigs {
		sigs[i].normSim = norms[i]
		sigs[i].fuse = r.calc.Fuse(norms[i], sigs[i].evCredit)
	}
	sortGlobalScored(sigs)
	budget := r.cfg.Credit.ContextBudget
	if budget <= 0 {
		budget = 6
	}
	strategy := r.cfg.Credit.Selection
	if strategy == "" {
		strategy = credit.SelectionFuseDesc
	}
	candidates := make([]credit.EvidenceCandidate, len(sigs))
	for i := range sigs {
		candidates[i] = credit.EvidenceCandidate{SourceRef: sigs[i].hit.Meta.SourceRef, Fuse: sigs[i].fuse}
	}
	selected, replacedRefs, addedRefs := credit.SelectEvidence(candidates, budget, strategy)
	beforeSelection := len(sigs)
	sigs = selectedGlobalScoredEvidence(sigs, selected)
	prunedBudget := beforeSelection - budget
	if prunedBudget < 0 {
		prunedBudget = 0
	}
	credits := dedupGlobalCredits(sigs)
	// 冲突只在双方都进剪枝集时算未消解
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
	return globalAsmt{
		scored: sigs, conflictFlag: conflict, n: len(credits),
		answerCredit: r.calc.Answer(1, credits, conflict),
		poolSize:     poolSize, droppedMinSim: droppedMinSim,
		droppedStatus: droppedStatus, prunedBudget: prunedBudget,
		selection: strategy, selectionReplacedRefs: replacedRefs, selectionAddedRefs: addedRefs,
	}
}

// qualMode 决定 benchmark runner 的资格门语义。
//
// 默认 legacy（raw sim>=min_sim）：与 bench-results/full-*.jsonl 归档逐字一致，
// 保证旧结果可复现（§8 兼容决策：冻结面优先）。配置 [bench].qualification_mode=beta
// 时切到与生产管道（internal/pipeline）完全同口径的语义。
//
// 注意：本键**只**作用于 bench runner；生产管道固定 beta 语义（线上既有口径）。
func (r *Runner) qualMode() signals.QualMode {
	if r.cfg == nil {
		return signals.QualModeLegacy
	}
	mode, err := signals.ParseQualMode(r.cfg.Bench.QualificationMode)
	if err != nil {
		return signals.QualModeLegacy
	}
	return mode
}

// scopeFitFor 按项目集合算 scope_fit（多域题：命中任一域即视为贴合）。
func scopeFitFor(entryScope string, projects []string) float64 {
	if len(projects) == 0 {
		return signals.ScopeFitFor(entryScope, "")
	}
	best := 0.0
	for _, p := range projects {
		v := signals.ScopeFitFor(entryScope, p)
		if v > best {
			best = v
		}
	}
	return best
}

// assessGlobal 保留：全域检索的评估（历史调用点）。
func (r *Runner) assessGlobal(res client.RetrieveResult, queryProject string) globalAsmt {
	var projects []string
	if queryProject != "" {
		projects = []string{queryProject}
	}
	return r.assessHits(res.Resp.Hits, res.Degraded, len(res.Resp.Hits), projects)
}

func selectedGlobalScoredEvidence(sigs []globalScored, selected []credit.EvidenceCandidate) []globalScored {
	// SourceRef 在服务端折叠后按条目唯一；只用 ref 计数，避免 NaN fuse 作为 map key 时永远匹配不上。
	counts := make(map[string]int, len(selected))
	for _, candidate := range selected {
		counts[candidate.SourceRef]++
	}
	out := make([]globalScored, 0, len(selected))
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

func sortGlobalScored(sigs []globalScored) {
	sort.SliceStable(sigs, func(i, j int) bool {
		if sigs[i].fuse != sigs[j].fuse {
			return sigs[i].fuse > sigs[j].fuse
		}
		return sigs[i].hit.Meta.SourceRef < sigs[j].hit.Meta.SourceRef
	})
}

// dedupGlobalCredits 按 source_ref 去重（与 pipeline 同规则：保留**当前生效版**计入 n/mean/max）。
//
// F14：此前取「首现」，与 pipeline 的 preferCurrent（生效 > 待确认 > 历史）不一致——
// supersede 后新旧两版并存时 credit 会算到历史版上。
func dedupGlobalCredits(sigs []globalScored) []float64 {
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
		if preferCurrentHit(&sigs[i], &sigs[j]) {
			out[slot[ref]] = sigs[i].evCredit
			primary[ref] = i
		}
	}
	return out
}

// preferCurrentHit 同 pipeline.preferCurrent：生效 > 待确认 > 历史；同档版本号大者更新。
func preferCurrentHit(a, b *globalScored) bool {
	ra, rb := statusRank(a.hit.Meta.Status), statusRank(b.hit.Meta.Status)
	if ra != rb {
		return ra < rb
	}
	return a.hit.Meta.Version > b.hit.Meta.Version
}

// statusRank 时效状态排序位（越小越新；与 pipeline 同口径）。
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

func globalSignalSlice(asmt globalAsmt) []credit.Signal {
	out := make([]credit.Signal, 0, len(asmt.scored))
	for _, s := range asmt.scored {
		out = append(out, s.signal)
	}
	return out
}

func globalSignals(asmt globalAsmt, _ []string) *Signals {
	sig := &Signals{Gate: 1, ConflictFlag: asmt.conflictFlag, AnswerCredit: asmt.answerCredit}
	for _, s := range asmt.scored {
		sig.Evidence = append(sig.Evidence, EvidenceSignal{
			SourceRef: s.hit.Meta.SourceRef,
			Fresh:     s.signal.Fresh, Auth: s.signal.Auth, ScopeFit: s.signal.ScopeFit,
			Anchor: s.signal.Anchor, Conflict: s.signal.Conflict, Credit: s.evCredit,
			FuseRaw: s.fuse, Status: s.hit.Meta.Status, Version: s.hit.Meta.Version,
		})
	}
	return sig
}

// evidenceAndPrompts 由评估结果生成引用抽取视图与 prompt 证据视图。
func evidenceAndPrompts(asmt globalAsmt) ([]EvidenceRef, []prompt.Evidence) {
	ev := make([]EvidenceRef, 0, len(asmt.scored))
	prompts := make([]prompt.Evidence, 0, len(asmt.scored))
	for i, s := range asmt.scored {
		ev = append(ev, EvidenceRef{SourceRef: s.hit.Meta.SourceRef, Text: s.hit.Text})
		projectID := s.hit.Meta.ProjectID
		if projectID == "" && strings.HasPrefix(s.hit.Meta.Scope, model.ScopeProjPfx) {
			projectID = strings.TrimPrefix(s.hit.Meta.Scope, model.ScopeProjPfx)
		}
		prompts = append(prompts, prompt.Evidence{
			SourceRef: s.hit.Meta.SourceRef, Status: s.hit.Meta.Status,
			SourceType: s.hit.Meta.SourceType, Text: s.hit.Text,
			ProjectID: projectID, Conflict: s.hit.Meta.Conflict,
			Fuse: s.fuse, OriginalIndex: i,
		})
	}
	return ev, prompts
}

// retrieveFields 组装 retrieve 事件字段（与 pipeline.logRetrieve 字段对齐）。
func retrieveFields(asmt globalAsmt, degraded bool) map[string]any {
	hits := make([]map[string]any, 0, len(asmt.scored))
	for _, s := range asmt.scored {
		hits = append(hits, map[string]any{
			"source_ref": s.hit.Meta.SourceRef, "sim": round3(s.hit.Sim),
			"norm_sim": round3(s.normSim), "credit": round3(s.evCredit), "fuse": round3(s.fuse), "fuse_raw": s.fuse,
			"status": s.hit.Meta.Status, "conflict": s.hit.Meta.Conflict,
			"fresh": round3(s.signal.Fresh), "auth": round3(s.signal.Auth),
			"scope_fit": round3(s.signal.ScopeFit), "anchor": round3(s.signal.Anchor),
			"conflict_signal": round3(s.signal.Conflict),
			"anchor_state":    s.hit.Meta.AnchorState, "version": s.hit.Meta.Version,
		})
	}
	return map[string]any{
		"hits": hits, "n": asmt.n, "answer_credit": round3(asmt.answerCredit), "degraded": degraded,
		"pool_size": asmt.poolSize, "dropped_by_min_sim": asmt.droppedMinSim,
		"dropped_by_status": asmt.droppedStatus, "pruned_by_budget": asmt.prunedBudget,
		"selection": asmt.selection, "selection_replaced_refs": asmt.selectionReplacedRefs,
		"selection_added_refs": asmt.selectionAddedRefs,
	}
}

func scopeOfGlobal(project string) string {
	if project == "" {
		return model.ScopeGlobal
	}
	return model.ScopeProjPfx + project
}

func a2GlobalText(lowest, project string) string {
	switch lowest {
	case "fresh":
		return prompt.A2Temporal("旧版本", "新版本")
	case "scope":
		return prompt.A2Scope(project)
	case "auth":
		return prompt.A2Evidence("权威来源")
	case "anchor":
		return prompt.A2Evidence("可定位的原文")
	default:
		return prompt.A2Evidence("相关证据")
	}
}

func a3GlobalCard(asmt globalAsmt) string {
	byEntry := map[string]*globalScored{}
	for i := range asmt.scored {
		for _, id := range asmt.scored[i].hit.EntryIDs {
			byEntry[id] = &asmt.scored[i]
		}
	}
	var a, b *globalScored
	for i := range asmt.scored {
		for _, partner := range asmt.scored[i].hit.Meta.ConflictWith {
			if p, ok := byEntry[partner]; ok && p != &asmt.scored[i] {
				a, b = &asmt.scored[i], p
				break
			}
		}
		if a != nil {
			break
		}
	}
	var sb strings.Builder
	sb.WriteString(prompt.TplA3Header)
	if a != nil {
		sb.WriteString("\n" + prompt.A3Side("甲", globalSnippet(a.hit.Text), a.hit.Meta.SourceRef, a.hit.Meta.Date, prompt.StatusLabel(a.hit.Meta.Status)))
	}
	if b != nil {
		sb.WriteString("\n" + prompt.A3Side("乙", globalSnippet(b.hit.Text), b.hit.Meta.SourceRef, b.hit.Meta.Date, prompt.StatusLabel(b.hit.Meta.Status)))
	}
	sb.WriteString("\n" + prompt.TplA3Footer)
	return sb.String()
}

func globalSnippet(text string) string {
	runes := []rune(text)
	if len(runes) <= 40 {
		return text
	}
	return string(runes[:40]) + "…"
}

func genIDShort() string {
	b := make([]byte, 3)
	_, _ = cryptorand.Read(b)
	return hex.EncodeToString(b)
}

// ---- 引用抽取与回验 ----

// EvidenceRef 是供引用抽取的最小证据视图。
type EvidenceRef struct {
	SourceRef string
	Text      string
}

// extractCitations 抽取答案实际引用的证据（字面 source_ref 或编号 [n]），逐个 /v1/resolve。
//
// F1：扫描前先剥离 gen-v3 的 ① 证据核对段（答案没有 ①② 段标记时，兜底剔除
// 「不用 <标识>」条目）——明确弃用的证据不得被计为引用（ledger 行若带引用串会凭空
// 多出引用；模型把 SourceRef 写进「不用」的序号位时，按段边界整段剥离比窄正则更稳）。
// gen-v2 答案没有 ledger 段，行为不变。
//
// 复审 F1-P3：段边界护栏收紧为「区间含『证据核对』表头或含严格形态的 ledger
// 条目行」——gen-v2 正文里的 ①② 序号区间（如「用 30秒」「用 [ref]」「不用2个步骤」）
// 不剥离，区间里的唯一引用照旧计为引用；兜底 B3 放宽到含 # 的 path#anchor。
func (r *Runner) extractCitations(ctx context.Context, answer string, ev []EvidenceRef) []Citation {
	citations := []Citation{}
	scanned := prompt.StripUnusedLedger(answer)
	for i, e := range ev {
		numbered := strings.Contains(scanned, fmt.Sprintf("[%d]", i+1))
		literal := strings.Contains(scanned, e.SourceRef)
		if !numbered && !literal {
			continue
		}
		state := model.AnchorUnresolved
		rr, rerr := r.tools.Resolve(ctx, model.ResolveRequest{SourceRef: e.SourceRef, Quote: quoteFingerprint(e.Text)})
		if rerr == nil {
			state = rr.State
		}
		citations = append(citations, Citation{
			SourceRef: e.SourceRef, Domain: DomainOf(e.SourceRef), Resolve: state,
			Snippet: snippetRunes(e.Text, 80),
		})
	}
	return citations
}

func hitsToEvidence(hits []model.Hit, budget int) []EvidenceRef {
	if budget <= 0 {
		budget = 6
	}
	out := make([]EvidenceRef, 0, budget)
	for i, h := range hits {
		if i >= budget {
			break
		}
		out = append(out, EvidenceRef{SourceRef: h.Meta.SourceRef, Text: h.Text})
	}
	return out
}

func evidenceToRef(ev []pipeline.EvidenceOut) []EvidenceRef {
	out := make([]EvidenceRef, 0, len(ev))
	for _, e := range ev {
		out = append(out, EvidenceRef{SourceRef: e.SourceRef, Text: e.Text})
	}
	return out
}

// sourceRefs 取证据集的 source_ref 列表（F11：证据集外域占比的分母）。
func sourceRefs(ev []EvidenceRef) []string {
	out := make([]string, 0, len(ev))
	for _, e := range ev {
		out = append(out, e.SourceRef)
	}
	return out
}

func toUsage(res llm.Result) TokenUsage {
	return TokenUsage{Prompt: res.PromptTokens, Completion: res.CompletionTokens, Total: res.TotalTokens, Cached: res.CachedTokens}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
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

func quoteFingerprint(text string) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > 16 {
		runes = runes[:16]
	}
	return string(runes)
}

func snippetRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// supplementQuery 补检索查询：原问题 + 上轮前 3 条证据正文前 8 字（与 pipeline 同口径）。
func supplementQuery(question string, asmt globalAsmt) string {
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

func round3(x float64) float64 {
	return float64(int64(x*1000+0.5)) / 1000
}

// ---- trace 读取：五信号分解 + A2 细分 ----

type traceLine struct {
	Kind   string         `json:"kind"`
	Fields map[string]any `json:"fields"`
}

// readTrace 读某轮 trace，抽取五信号分解与 A2 最低信号（lowest_signal）。
func (r *Runner) readTrace(traceID string) (*Signals, string) {
	if traceID == "" {
		return nil, ""
	}
	path := filepath.Join(r.traceDir, traceID+".jsonl")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ""
	}
	var sig *Signals
	a2sub := ""
	gate := 0
	gateSet := false
	conflict := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var tl traceLine
		if err := json.Unmarshal([]byte(line), &tl); err != nil {
			continue
		}
		switch tl.Kind {
		case "attribution":
			if g, ok := tl.Fields["gate"].(float64); ok {
				gate = int(g)
				gateSet = true
			}
		case "retrieve":
			sig = parseRetrieveSignals(tl.Fields)
		case "trigger":
			if c, ok := tl.Fields["conflict"].(bool); ok {
				conflict = c
			}
		case "action":
			if a, _ := tl.Fields["action"].(string); a == "A2" {
				if ls, _ := tl.Fields["lowest_signal"].(string); ls != "" {
					a2sub = ls
				}
			}
		}
	}
	if sig != nil {
		if gateSet {
			sig.Gate = gate
		} else {
			sig.Gate = 1 // 有 retrieve 即已归属（默认 gate=1）
		}
		sig.ConflictFlag = conflict
	}
	// attribution A2：reason 含 attribution_gate=0（无 lowest_signal）
	if a2sub == "" {
		a2sub = r.readTraceA2Attribution(path)
	}
	return sig, a2sub
}

// readTraceA2Attribution 兜底识别归属澄清 A2（action 事件无 lowest_signal 时）。
func (r *Runner) readTraceA2Attribution(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, "attribution_gate=0") {
			continue
		}
		var tl traceLine
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &tl) == nil && tl.Kind == "action" {
			return "attribution"
		}
	}
	return ""
}

// parseRetrieveSignals 从 trace 的 retrieve 事件解析五信号分解。
func parseRetrieveSignals(fields map[string]any) *Signals {
	sig := &Signals{}
	if ac, ok := fields["answer_credit"].(float64); ok {
		sig.AnswerCredit = ac
	}
	hits, _ := fields["hits"].([]any)
	for _, h := range hits {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		es := EvidenceSignal{
			SourceRef: asString(hm["source_ref"]),
			Fresh:     asFloat(hm["fresh"]),
			Auth:      asFloat(hm["auth"]),
			ScopeFit:  asFloat(hm["scope_fit"]),
			Anchor:    asFloat(hm["anchor"]),
			Conflict:  asFloat(hm["conflict_signal"]),
			Credit:    asFloat(hm["credit"]),
			FuseRaw:   asFloat(hm["fuse_raw"]),
			Status:    asString(hm["status"]),
		}
		if v, ok := hm["version"].(float64); ok {
			es.Version = int(v)
		}
		sig.Evidence = append(sig.Evidence, es)
	}
	return sig
}

func asFloat(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
