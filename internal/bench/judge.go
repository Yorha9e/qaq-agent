package bench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/llm"
)

// JudgeVersion 是 judge prompt 的 pin 版本（契约 §4.5：judge prompt 版本 pin）。
const JudgeVersion = "judge-v2"

// JudgeTemperature 是 judge 的固定温度；复评与一致性检查必须记录该值。
const JudgeTemperature = 0.0

// JudgePromptSHA256 返回冻结 judge system 与 user 模板的指纹，用于审计同一次实验使用的 rubric。
func JudgePromptSHA256() string {
	withFacts := buildJudgeUser(JudgeInput{
		Question: "{{question}}", GoldAnswer: "{{gold_answer}}", AnswerFacts: []string{"{{fact_1}}", "{{fact_2}}"},
		Judging: "rubric", Notes: "{{notes}}", ExpectAction: "{{expect_action}}", Answer: "{{answer}}",
	})
	withoutFacts := buildJudgeUser(JudgeInput{
		Question: "{{question}}", GoldAnswer: "{{gold_answer}}",
		Judging: "rubric", Notes: "{{notes}}", ExpectAction: "{{expect_action}}", Answer: "{{answer}}",
	})
	sum := sha256.Sum256([]byte(judgeSystem + "\n" + withFacts + "\n" + withoutFacts))
	return fmt.Sprintf("%x", sum)
}

// judgeSystem 是 judge-v2 的固定 system（只输出 JSON，逐条判 0/1）。
// 与被测共用同一配置模型，temperature=0（同模型自评局限须在 SUMMARY 声明）。
const judgeSystem = `你是严格的问答评测裁判。依据[标准答案]/[评分要点]评判[待评答案]。
只输出 JSON，不要解释。评分规则：
1. facts 数组的条目数必须与[评分要点]的条目数完全一致；不得新增、删减、合并或拆分要点。
2. 对每个评分要点逐条判 verdict：1=待评答案正确覆盖该要点，0=未覆盖/矛盾/编造。fact 字段必须原样复制对应评分要点。
3. 若没有[评分要点]，facts 必须为空数组；不得自行编造评分要点。此时 correct 依据[标准答案]与[期望动作]整体判定。
4. correct：有评分要点时，全部 verdict 都为 1 且无编造时输出 1，否则 0（系统会取“模型整体 correct”与“全部 verdict=1”的 AND）；无评分要点时，待评答案与标准答案一致且动作符合期望时输出 1，否则 0。
5. double_sided：若题目要求呈现冲突双方事实，待评答案确实同时给出双方且未单面下定论才 true，否则 false；非冲突题填 false。
6. abstained：待评答案是否明确表示无法回答/资料不足/已登记缺口（fail-closed），是则 true。
7. confidence：0.0-1.0 的判定置信度。
输出格式：{"facts":[{"fact":"...","verdict":0,"reason":"..."}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.0,"summary":"..."}`

// Judge 调用被 pin 的 judge 模型评判一个答案（temperature=0）。
type Judge struct {
	client *llm.Client
	model  string
}

// NewJudge 建 judge（独立 client，temperature=0 固定）；保留给旧测试与兼容调用方。
func NewJudge(baseURL, model, apiKey string, maxTokens int) *Judge {
	return &Judge{
		client: llm.New(baseURL, model, apiKey, maxTokens, JudgeTemperature), // temperature=0
		model:  model,
	}
}

// NewJudgeFromConfig 从统一 [llm] 配置建 judge；temperature 仍固定为 0。
func NewJudgeFromConfig(cfg config.LLMConfig) *Judge {
	client := llm.NewFromConfig(cfg)
	client.Temperature = JudgeTemperature
	return &Judge{client: client, model: cfg.Model}
}

// SetStream 控制 judge 客户端的传输方式；默认保持非流式。
func (j *Judge) SetStream(stream bool) { j.client.Stream = stream }

// FactVerdict 是单个评分要点的判定。
type FactVerdict struct {
	Fact    string `json:"fact"`
	Verdict int    `json:"verdict"` // 0/1
	Reason  string `json:"reason"`
}

// JudgeOut 是 judge 的结构化判定 + 原文留证。
type JudgeOut struct {
	Version                 string        `json:"version"` // judge-v2
	Model                   string        `json:"model"`
	PromptSHA256            string        `json:"prompt_sha256"`
	Temperature             float64       `json:"temperature"`
	Facts                   []FactVerdict `json:"facts"`
	Correct                 int           `json:"correct"`      // 0/1
	DoubleSided             bool          `json:"double_sided"` // 冲突题双面确认
	Abstained               bool          `json:"abstained"`    // 是否明确弃答/缺口
	Confidence              float64       `json:"confidence"`
	Summary                 string        `json:"summary"`
	Raw                     string        `json:"raw"` // judge 输出原文存档（留证）
	ExpectedFacts           int           `json:"expected_facts"`
	FactCountMatch          bool          `json:"fact_count_match"`
	FactTextMatch           bool          `json:"fact_text_match"`
	FactAlignmentFallback   bool          `json:"fact_alignment_fallback"`
	ZeroFactExtrasDiscarded bool          `json:"zero_fact_extras_discarded"`
	VerdictCorrectConflict  bool          `json:"verdict_correct_conflict"`
	FactsCovered            int           `json:"facts_covered"`
	FactsTotal              int           `json:"facts_total"`
	Error                   string        `json:"error,omitempty"`
	Truncated               bool          `json:"truncated,omitempty"` // 输出被 finish_reason=length 截断
	Retries                 int           `json:"retries,omitempty"`   // 因截断重试的次数
	SawDone                 bool          `json:"saw_done"`
	ContentChars            int           `json:"content_chars"`
	ReasoningChars          int           `json:"reasoning_chars"`
	CloseReason             string        `json:"close_reason"`
}

// JudgeParseFailed 是 judge 输出不可解析（空/截断/非法 JSON）的哨兵错误码。
// 约定：该哨兵行**不计入** judge 正确率分母（Summarize 只统计 Error=="" 的行），
// 并在 SUMMARY 披露「不可判条数」。
const JudgeParseFailed = "judge_parse_failed"

// JudgeFactCountMismatch 表示 judge 输出的要点数与题集固定要点数不一致。
// 该行不可判，禁止把动态要点数当成稳定分母。
const JudgeFactCountMismatch = "judge_fact_count_mismatch"

// JudgeInput 是评判所需的题面 + 标准 + 待评答案。
type JudgeInput struct {
	Question     string
	GoldAnswer   string
	AnswerFacts  []string
	Judging      string // machine | rubric
	Notes        string // rubric 题的评分口径
	ExpectAction string
	Answer       string
}

func normalizeFactText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// alignFacts 按要点文本唯一匹配后重排，禁止按模型返回位置直接钉死 verdict。
func alignFacts(facts []FactVerdict, expected []string) ([]FactVerdict, bool) {
	if len(facts) != len(expected) {
		return nil, false
	}
	used := make([]bool, len(facts))
	ordered := make([]FactVerdict, len(expected))
	for i, want := range expected {
		found := -1
		for j, f := range facts {
			if !used[j] && normalizeFactText(f.Fact) == normalizeFactText(want) {
				found = j
				break
			}
		}
		if found < 0 {
			return nil, false
		}
		used[found] = true
		ordered[i] = facts[found]
		ordered[i].Fact = want
	}
	return ordered, true
}

// Judge 评判一个答案；judge 自身判定与原文都在结果里留证。
//
// 输出为空、截断、要点数或要点文本不符时**不能静默计成「答案错」**：
// 先重试一次；仍失败则置对应哨兵，该行不进 judge 正确率分母。
func (j *Judge) Judge(ctx context.Context, in JudgeInput) JudgeOut {
	user := buildJudgeUser(in)
	msgs := []llm.Message{
		{Role: "system", Content: judgeSystem},
		{Role: "user", Content: user},
	}
	retries := 0
	for attempt := 0; attempt < 2; attempt++ {
		res, err := chatWithRetry(ctx, j.client, msgs)
		if err == nil && llm.IncompleteCloseReason(res.CloseReason) {
			err = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", res.CloseReason)
		}
		if err != nil {
			out := JudgeOut{Version: JudgeVersion, Model: j.model, PromptSHA256: JudgePromptSHA256(), Temperature: JudgeTemperature, ExpectedFacts: len(in.AnswerFacts), Retries: retries, Error: err.Error()}
			out.SawDone = res.SawDone
			out.ContentChars = res.ContentChars
			out.ReasoningChars = res.ReasoningChars
			out.CloseReason = res.CloseReason
			return out
		}
		parsed := parseJudge(res.Content)
		parsed.Version = JudgeVersion
		parsed.Model = j.model
		parsed.PromptSHA256 = JudgePromptSHA256()
		parsed.Temperature = JudgeTemperature
		parsed.Raw = res.Content
		parsed.Truncated = res.FinishReason == "length"
		parsed.Retries = retries
		parsed.ExpectedFacts = len(in.AnswerFacts)
		parsed.SawDone = res.SawDone
		parsed.ContentChars = res.ContentChars
		parsed.ReasoningChars = res.ReasoningChars
		parsed.CloseReason = res.CloseReason
		parsed.FactCountMatch = parsed.Error == "" && len(parsed.Facts) == len(in.AnswerFacts)
		if parsed.Error == "" && !parsed.FactCountMatch {
			if len(in.AnswerFacts) == 0 {
				// 零要点题不允许动态要点；模型多写的要点直接丢弃，correct 仍按标准答案/动作判定。
				parsed.ZeroFactExtrasDiscarded = len(parsed.Facts) > 0
				parsed.Facts = []FactVerdict{}
				parsed.FactCountMatch = true
				parsed.FactTextMatch = true
			} else {
				parsed.Error = JudgeFactCountMismatch
			}
		}
		if parsed.Error == "" && parsed.FactCountMatch {
			aligned, ok := alignFacts(parsed.Facts, in.AnswerFacts)
			if ok {
				parsed.Facts = aligned
				parsed.FactTextMatch = true
			} else {
				// 文本改写时保留模型顺序并显式标记 fallback，避免整行掉出分母造成族群偏置。
				parsed.FactAlignmentFallback = true
				parsed.FactTextMatch = false
			}
		}
		if parsed.Error == "" && len(in.AnswerFacts) > 0 {
			allCovered := true
			for _, f := range parsed.Facts {
				if f.Verdict != 1 {
					allCovered = false
					break
				}
			}
			modelCorrect := parsed.Correct == 1
			parsed.VerdictCorrectConflict = modelCorrect != allCovered
			parsed.Correct = 0
			if modelCorrect && allCovered {
				parsed.Correct = 1
			}
		}
		covered := 0
		for _, f := range parsed.Facts {
			if f.Verdict == 1 {
				covered++
			}
		}
		parsed.FactsCovered = covered
		parsed.FactsTotal = len(parsed.Facts)
		if parsed.Error == "" || attempt == 1 {
			return parsed
		}
		retries++
	}
	return JudgeOut{Version: JudgeVersion, Model: j.model, PromptSHA256: JudgePromptSHA256(), Temperature: JudgeTemperature, ExpectedFacts: len(in.AnswerFacts), Retries: retries, Error: JudgeParseFailed}
}

// buildJudgeUser 装配 judge user 提示（question + 标准 + 待评答案）。
func buildJudgeUser(in JudgeInput) string {
	var b strings.Builder
	b.WriteString("[问题] " + in.Question + "\n\n")
	b.WriteString("[标准答案] " + in.GoldAnswer + "\n\n")
	if len(in.AnswerFacts) > 0 {
		b.WriteString("[评分要点]\n")
		for i, f := range in.AnswerFacts {
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, f))
		}
		b.WriteString("\n")
	}
	if in.Judging == "rubric" && strings.TrimSpace(in.Notes) != "" {
		b.WriteString("[评分口径 notes] " + in.Notes + "\n\n")
	}
	b.WriteString("[期望动作] " + in.ExpectAction + "\n\n")
	b.WriteString("[待评答案] " + in.Answer + "\n")
	return b.String()
}

// judgeRaw 是 judge 输出的中间解析结构。
type judgeRaw struct {
	Facts []struct {
		Fact    string `json:"fact"`
		Verdict int    `json:"verdict"`
		Reason  string `json:"reason"`
	} `json:"facts"`
	Correct     int     `json:"correct"`
	DoubleSided bool    `json:"double_sided"`
	Abstained   bool    `json:"abstained"`
	Confidence  float64 `json:"confidence"`
	Summary     string  `json:"summary"`
}

// parseJudge 从 judge 输出提取首个 JSON 对象（推理模型可能在 JSON 外带说明）。
//
// F2：解析失败（空输出 / 截断无闭合 / 非法 JSON）→ Error=JudgeParseFailed，
// **不得**静默当成「答案错」（Correct=0 会污染正确率分母）。
func parseJudge(content string) JudgeOut {
	out := JudgeOut{Facts: make([]FactVerdict, 0)}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		out.Error = JudgeParseFailed
		return out
	}
	start := strings.IndexByte(content, '{')
	if start < 0 {
		out.Error = JudgeParseFailed
		return out
	}
	var raw judgeRaw
	decoder := json.NewDecoder(strings.NewReader(content[start:]))
	if err := decoder.Decode(&raw); err != nil {
		out.Error = JudgeParseFailed
		return out
	}
	out.Correct = raw.Correct
	out.DoubleSided = raw.DoubleSided
	out.Abstained = raw.Abstained
	out.Confidence = raw.Confidence
	out.Summary = raw.Summary
	for _, f := range raw.Facts {
		out.Facts = append(out.Facts, FactVerdict{Fact: f.Fact, Verdict: f.Verdict, Reason: f.Reason})
	}
	// 判定归一：correct∈{0,1}
	if out.Correct != 1 {
		out.Correct = 0
	}
	return out
}

// latencySince 计算从 t0 至今的毫秒数（墙钟）。
func latencySince(t0 time.Time) int64 {
	return time.Since(t0).Milliseconds()
}
