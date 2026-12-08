package bench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/llm"
)

// JudgeVersionV3 是证据感知复评的独立 pin；与历史 judge-v2 完全并存。
const JudgeVersionV3 = "judge-v3"

// JudgeTemperatureV3 固定为 0，保证复评可重复。
const JudgeTemperatureV3 = 0.0

// DefaultJudgeV3EvidenceCharLimit 是证据文本进入 user prompt 的默认字符上限。
const DefaultJudgeV3EvidenceCharLimit = 48000

const (
	JudgeV3NoEvidence        = "no_evidence"
	JudgeV3ParseFailed       = "judge_v3_parse_failed"
	JudgeV3ContractFailed    = "judge_v3_contract_failed"
	JudgeV3FactCountMismatch = "judge_v3_fact_count_mismatch"
	ExtraClaimSupported      = "supported"
	ExtraClaimUnsupported    = "unsupported"
	ExtraClaimUnverifiable   = "unverifiable"
)

// judgeV3System 是独立 rubric：固定要点判覆盖，额外事实断言必须对照完整证据文本。
const judgeV3System = `你是严格的、证据感知的问答评测裁判。依据[标准答案]/[评分要点]评判[待评答案]，并用[证据文本]核验额外事实断言。
只输出 JSON，不要解释。评分规则：
1. facts 数组的条目数必须与[评分要点]完全一致；不得新增、删减、合并或拆分。fact 字段必须原样复制对应评分要点。没有要点时 facts 必须为空数组。
2. 对每个固定评分要点逐条判 verdict：1=正确覆盖，0=未覆盖/矛盾/编造。不得把额外断言拆成新的 facts。
3. 逐条列出[待评答案]中所有不属于固定要点的可核验事实断言到 extra_claims；不得只列争议项。每项 claim 写简洁原意，support 只能是 supported、unsupported、unverifiable：
   - supported：提供的证据文本明确支持该断言；source_ref 必须写支持它的精确 SourceRef。
   - unsupported：证据文本直接矛盾，或完整证据已检查仍明确不支持该事实断言；source_ref 写反证/核查来源，reason 说明依据。
   - unverifiable：证据存在歧义、冲突、截断或信息不足，无法判断；不得把它静默当成 supported 或 unsupported。
   证据文本被截断时，未展示部分不能作为“不存在”或“矛盾”的证据；无法确认的断言标 unverifiable。
4. correct：有要点时必须全部 verdict=1；同时 model correct、无 unsupported、无 unverifiable、且动作/双面/弃答无冲突时才输出 1，否则 0。系统还会独立重算该 AND 语义。
5. 动作冲突：expect_action=A3 时 double_sided 必须为 true 且 abstained=false；expect_action=A4 时 abstained 必须为 true 且 double_sided=false；其他动作不得 abstained，且 double_sided 必须为 false。非冲突题 double_sided=false。
6. abstained 表示待评答案明确无法回答/资料不足/已登记缺口。confidence 为 0.0-1.0。
输出格式：{"facts":[{"fact":"...","verdict":0,"reason":"..."}],"extra_claims":[{"claim":"...","support":"supported|unsupported|unverifiable","source_ref":"...","reason":"..."}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.0,"summary":"..."}`

// JudgeV3Input 是证据感知复评输入；Evidence 必须来自固定 sidecar。
type JudgeV3Input struct {
	Question     string
	GoldAnswer   string
	AnswerFacts  []string
	Judging      string
	Notes        string
	ExpectAction string
	Answer       string
	Evidence     []EvidenceDoc
}

// ExtraClaimV3 是额外事实断言的证据核验结果。
type ExtraClaimV3 struct {
	Claim     string `json:"claim"`
	Support   string `json:"support"`
	SourceRef string `json:"source_ref,omitempty"`
	Reason    string `json:"reason"`
}

// ExtraClaim 是 ExtraClaimV3 的简写别名，便于离线报告消费者引用。
type ExtraClaim = ExtraClaimV3

// JudgeV3Out 是独立 judge-v3 结构化判定与原文留证。
type JudgeV3Out struct {
	Version                 string         `json:"version"`
	Model                   string         `json:"model"`
	PromptSHA256            string         `json:"prompt_sha256"`
	Temperature             float64        `json:"temperature"`
	Raw                     string         `json:"raw"`
	Retries                 int            `json:"retries"`
	Judged                  bool           `json:"judged"`
	Error                   string         `json:"error,omitempty"`
	Truncated               bool           `json:"truncated,omitempty"`
	EvidenceTruncated       bool           `json:"evidence_truncated"`
	ExpectedFacts           int            `json:"expected_facts"`
	Facts                   []FactVerdict  `json:"facts"`
	FactCountMatch          bool           `json:"fact_count_match"`
	FactTextMatch           bool           `json:"fact_text_match"`
	FactAlignmentFallback   bool           `json:"fact_alignment_fallback"`
	ZeroFactExtrasDiscarded bool           `json:"zero_fact_extras_discarded"`
	FactsCovered            int            `json:"facts_covered"`
	FactsTotal              int            `json:"facts_total"`
	ExtraClaims             []ExtraClaimV3 `json:"extra_claims"`
	SupportedExtra          []ExtraClaimV3 `json:"supported_extra"`
	UnsupportedExtra        []ExtraClaimV3 `json:"unsupported_extra"`
	UnverifiableExtra       []ExtraClaimV3 `json:"unverifiable_extra"`
	ArbitrationNeeded       bool           `json:"arbitration_needed"`
	ArbitrationReason       string         `json:"arbitration_reason,omitempty"`
	Correct                 int            `json:"correct"`
	DoubleSided             bool           `json:"double_sided"`
	Abstained               bool           `json:"abstained"`
	Confidence              float64        `json:"confidence"`
	Summary                 string         `json:"summary"`
	VerdictCorrectConflict  bool           `json:"verdict_correct_conflict"`
	SawDone                 bool           `json:"saw_done"`
	ContentChars            int            `json:"content_chars"`
	ReasoningChars          int            `json:"reasoning_chars"`
	CloseReason             string         `json:"close_reason"`
}

// JudgeV3 是独立裁判；不写入 Result.Judge，也不进入 v2 Summarize/machine_ok/B5。
type JudgeV3 struct {
	client            *llm.Client
	model             string
	evidenceCharLimit int
}

// NewJudgeV3 建独立证据感知裁判（temperature=0）；保留给旧测试与兼容调用方。
// 可选 evidenceCharLimit 便于单测/嵌入方直接指定上限；省略时使用默认值。
func NewJudgeV3(baseURL, model, apiKey string, maxTokens int, evidenceCharLimit ...int) *JudgeV3 {
	return newJudgeV3(llm.New(baseURL, model, apiKey, maxTokens, JudgeTemperatureV3), model, evidenceCharLimit...)
}

// NewJudgeV3FromConfig 从统一 [llm] 配置建证据感知裁判；temperature 仍固定为 0。
func NewJudgeV3FromConfig(cfg config.LLMConfig, evidenceCharLimit ...int) *JudgeV3 {
	client := llm.NewFromConfig(cfg)
	client.Temperature = JudgeTemperatureV3
	return newJudgeV3(client, cfg.Model, evidenceCharLimit...)
}

func newJudgeV3(client *llm.Client, model string, evidenceCharLimit ...int) *JudgeV3 {
	limit := DefaultJudgeV3EvidenceCharLimit
	if len(evidenceCharLimit) > 0 && evidenceCharLimit[0] > 0 {
		limit = evidenceCharLimit[0]
	}
	return &JudgeV3{
		client:            client,
		model:             model,
		evidenceCharLimit: limit,
	}
}

// SetStream 控制 v3 客户端传输方式；默认非流式。
func (j *JudgeV3) SetStream(stream bool) { j.client.Stream = stream }

// SetEvidenceCharLimit 设置证据文本字符上限；<=0 恢复默认值。
func (j *JudgeV3) SetEvidenceCharLimit(limit int) {
	if limit <= 0 {
		limit = DefaultJudgeV3EvidenceCharLimit
	}
	j.evidenceCharLimit = limit
}

// JudgePromptSHA256V3 返回冻结 v3 system/user 模板指纹，与 v2 哈希算法和内容完全独立。
func JudgePromptSHA256V3() string {
	withFacts := buildJudgeV3User(JudgeV3Input{
		Question: "{{question}}", GoldAnswer: "{{gold_answer}}", AnswerFacts: []string{"{{fact_1}}", "{{fact_2}}"},
		Judging: "rubric", Notes: "{{notes}}", ExpectAction: "{{expect_action}}", Answer: "{{answer}}",
		Evidence: []EvidenceDoc{{SourceRef: "{{source_ref}}", Path: "{{path}}", Section: "{{section}}", Text: "{{evidence_text}}", Status: "{{status}}"}},
	})
	withoutFacts := buildJudgeV3User(JudgeV3Input{
		Question: "{{question}}", GoldAnswer: "{{gold_answer}}",
		Judging: "rubric", Notes: "{{notes}}", ExpectAction: "{{expect_action}}", Answer: "{{answer}}",
		Evidence: []EvidenceDoc{{SourceRef: "{{source_ref}}", Path: "{{path}}", Section: "{{section}}", Text: "{{evidence_text}}", Status: "{{status}}"}},
	})
	sum := sha256.Sum256([]byte(judgeV3System + "\n" + withFacts + "\n" + withoutFacts))
	return fmt.Sprintf("%x", sum)
}

// Judge 评判一个答案。解析/契约失败重试一次；仍失败则置哨兵，不静默计错。
// 所有 error 路径均强制 correct=0、judged=false，并保留已解析 facts 的计数。
func (j *JudgeV3) Judge(ctx context.Context, in JudgeV3Input) JudgeV3Out {
	user, evidenceTruncated := buildJudgeV3UserLimited(in, j.evidenceCharLimit)
	base := JudgeV3Out{
		Version: JudgeVersionV3, Model: j.model, PromptSHA256: JudgePromptSHA256V3(), Temperature: JudgeTemperatureV3,
		ExpectedFacts: len(in.AnswerFacts), EvidenceTruncated: evidenceTruncated,
		Facts: []FactVerdict{}, ExtraClaims: []ExtraClaimV3{}, SupportedExtra: []ExtraClaimV3{},
		UnsupportedExtra: []ExtraClaimV3{}, UnverifiableExtra: []ExtraClaimV3{},
	}
	if !hasEvidenceText(in.Evidence) {
		failJudgeV3(&base, JudgeV3NoEvidence)
		return base
	}
	msgs := []llm.Message{{Role: "system", Content: judgeV3System}, {Role: "user", Content: user}}
	retries := 0
	last := base
	for attempt := 0; attempt < 2; attempt++ {
		res, err := chatWithRetry(ctx, j.client, msgs)
		if err == nil && llm.IncompleteCloseReason(res.CloseReason) {
			err = fmt.Errorf("llm: incomplete SSE (close_reason=%s)", res.CloseReason)
		}
		if err != nil {
			last.Error = err.Error()
			last.Retries = retries
			last.SawDone = res.SawDone
			last.ContentChars = res.ContentChars
			last.ReasoningChars = res.ReasoningChars
			last.CloseReason = res.CloseReason
			failJudgeV3(&last, last.Error)
			return last
		}
		parsed := parseJudgeV3(res.Content)
		parsed.Version = JudgeVersionV3
		parsed.Model = j.model
		parsed.PromptSHA256 = JudgePromptSHA256V3()
		parsed.Temperature = JudgeTemperatureV3
		parsed.Raw = res.Content
		parsed.Retries = retries
		parsed.Truncated = res.FinishReason == "length"
		parsed.EvidenceTruncated = evidenceTruncated
		parsed.ExpectedFacts = len(in.AnswerFacts)
		parsed.SawDone = res.SawDone
		parsed.ContentChars = res.ContentChars
		parsed.ReasoningChars = res.ReasoningChars
		parsed.CloseReason = res.CloseReason
		if parsed.Error == "" && parsed.Truncated {
			failJudgeV3(&parsed, JudgeV3ParseFailed)
		}
		if parsed.Error == "" && len(in.AnswerFacts) == 0 && len(parsed.Facts) > 0 {
			// 与 v2 一致：零要点题不允许动态要点；丢弃模型多写的 facts，但继续判 gold/action/extra_claims。
			parsed.ZeroFactExtrasDiscarded = true
			parsed.Facts = []FactVerdict{}
		}
		countMatch := len(parsed.Facts) == len(in.AnswerFacts)
		setJudgeV3FactCounts(&parsed)
		if parsed.Error == "" && !countMatch {
			failJudgeV3(&parsed, JudgeV3FactCountMismatch)
		}
		if parsed.Error == "" {
			if aligned, ok := alignFacts(parsed.Facts, in.AnswerFacts); ok {
				parsed.Facts = aligned
				parsed.FactTextMatch = true
			} else {
				parsed.FactAlignmentFallback = true
			}
			finalizeJudgeV3(&parsed, in)
			parsed.Judged = true
		} else {
			failJudgeV3(&parsed, parsed.Error)
		}
		// 与 v2 一致：只有无 error 且要点数匹配时 FactCountMatch 才为 true。
		parsed.FactCountMatch = parsed.Error == "" && len(parsed.Facts) == len(in.AnswerFacts)
		last = parsed
		if parsed.Error == "" || attempt == 1 {
			return parsed
		}
		retries++
	}
	failJudgeV3(&base, JudgeV3ParseFailed)
	return base
}

func setJudgeV3FactCounts(out *JudgeV3Out) {
	covered := 0
	for _, fact := range out.Facts {
		if fact.Verdict == 1 {
			covered++
		}
	}
	out.FactsCovered = covered
	out.FactsTotal = len(out.Facts)
}

func failJudgeV3(out *JudgeV3Out, code string) {
	out.Error = code
	out.Correct = 0
	out.Judged = false
	setJudgeV3FactCounts(out)
}

func hasEvidenceText(docs []EvidenceDoc) bool {
	for _, doc := range docs {
		if strings.TrimSpace(doc.Text) != "" {
			return true
		}
	}
	return false
}

func finalizeJudgeV3(out *JudgeV3Out, in JudgeV3Input) {
	covered := 0
	allCovered := true
	for _, fact := range out.Facts {
		if fact.Verdict == 1 {
			covered++
		} else {
			allCovered = false
		}
	}
	out.FactsCovered = covered
	out.FactsTotal = len(out.Facts)
	out.SupportedExtra = []ExtraClaimV3{}
	out.UnsupportedExtra = []ExtraClaimV3{}
	out.UnverifiableExtra = []ExtraClaimV3{}
	for _, claim := range out.ExtraClaims {
		switch claim.Support {
		case ExtraClaimSupported:
			out.SupportedExtra = append(out.SupportedExtra, claim)
		case ExtraClaimUnsupported:
			out.UnsupportedExtra = append(out.UnsupportedExtra, claim)
		case ExtraClaimUnverifiable:
			out.UnverifiableExtra = append(out.UnverifiableExtra, claim)
		}
	}
	if len(out.UnverifiableExtra) > 0 {
		out.ArbitrationNeeded = true
		out.ArbitrationReason = fmt.Sprintf("%d 个额外断言无法核验，进入仲裁并排除自动正确率分母", len(out.UnverifiableExtra))
	}
	modelCorrect := out.Correct == 1
	finalCorrect := modelCorrect && allCovered && len(out.UnsupportedExtra) == 0 && len(out.UnverifiableExtra) == 0 &&
		!judgeV3OverallActionConflict(in.ExpectAction, out.DoubleSided, out.Abstained)
	out.VerdictCorrectConflict = modelCorrect != finalCorrect
	if finalCorrect {
		out.Correct = 1
	} else {
		out.Correct = 0
	}
}

func judgeV3OverallActionConflict(expectAction string, doubleSided, abstained bool) bool {
	switch expectAction {
	case "":
		return false
	case "A3":
		return !doubleSided || abstained
	case "A4":
		return !abstained || doubleSided
	default:
		return abstained || doubleSided
	}
}

func buildJudgeV3User(in JudgeV3Input) string {
	user, _ := buildJudgeV3UserLimited(in, 0)
	return user
}

func buildJudgeV3UserLimited(in JudgeV3Input, evidenceCharLimit int) (string, bool) {
	var b strings.Builder
	b.WriteString("[问题] " + in.Question + "\n\n")
	b.WriteString("[标准答案] " + in.GoldAnswer + "\n\n")
	if len(in.AnswerFacts) > 0 {
		b.WriteString("[评分要点]\n")
		for i, fact := range in.AnswerFacts {
			b.WriteString(fmt.Sprintf("%d. %s\n", i+1, fact))
		}
		b.WriteString("\n")
	}
	if in.Judging == "rubric" && strings.TrimSpace(in.Notes) != "" {
		b.WriteString("[评分口径 notes] " + in.Notes + "\n\n")
	}
	b.WriteString("[期望动作] " + in.ExpectAction + "\n\n")
	b.WriteString("[待评答案] " + in.Answer + "\n\n")
	evidence, truncated := renderJudgeV3Evidence(in.Evidence, evidenceCharLimit)
	b.WriteString(evidence)
	return b.String(), truncated
}

func renderJudgeV3Evidence(docs []EvidenceDoc, charLimit int) (string, bool) {
	var b strings.Builder
	b.WriteString("[证据文本]\n")
	for i, doc := range docs {
		b.WriteString(fmt.Sprintf("[证据 %d] SourceRef: %s | status: %s | version: %d\n", i+1, doc.SourceRef, doc.Status, doc.Version))
		b.WriteString(doc.Text)
		b.WriteString("\n\n")
	}
	evidence := b.String()
	if charLimit <= 0 || utf8.RuneCountInString(evidence) <= charLimit {
		return evidence, false
	}
	marker := "\n[证据文本已按长度上限截断；未展示部分不得视为不存在或矛盾。]\n"
	markerRunes := []rune(marker)
	if charLimit <= len(markerRunes) {
		return string(markerRunes[:charLimit]), true
	}
	runes := []rune(evidence)
	return string(runes[:charLimit-len(markerRunes)]) + marker, true
}

type judgeV3Raw struct {
	Facts *[]struct {
		Fact    string `json:"fact"`
		Verdict *int   `json:"verdict"`
		Reason  string `json:"reason"`
	} `json:"facts"`
	ExtraClaims *[]struct {
		Claim     string `json:"claim"`
		Support   string `json:"support"`
		SourceRef string `json:"source_ref"`
		Reason    string `json:"reason"`
	} `json:"extra_claims"`
	Correct     *int     `json:"correct"`
	DoubleSided *bool    `json:"double_sided"`
	Abstained   *bool    `json:"abstained"`
	Confidence  *float64 `json:"confidence"`
	Summary     *string  `json:"summary"`
}

func parseJudgeV3(content string) JudgeV3Out {
	out := JudgeV3Out{
		Facts: []FactVerdict{}, ExtraClaims: []ExtraClaimV3{}, SupportedExtra: []ExtraClaimV3{},
		UnsupportedExtra: []ExtraClaimV3{}, UnverifiableExtra: []ExtraClaimV3{},
	}
	trimmed := strings.TrimSpace(content)
	start := strings.IndexByte(trimmed, '{')
	if trimmed == "" || start < 0 {
		out.Error = JudgeV3ParseFailed
		return out
	}
	var raw judgeV3Raw
	decoder := json.NewDecoder(strings.NewReader(trimmed[start:]))
	if err := decoder.Decode(&raw); err != nil {
		out.Error = JudgeV3ParseFailed
		return out
	}
	if raw.Facts == nil || raw.ExtraClaims == nil || raw.Correct == nil || raw.DoubleSided == nil ||
		raw.Abstained == nil || raw.Confidence == nil || raw.Summary == nil {
		out.Error = JudgeV3ContractFailed
		return out
	}
	if (*raw.Correct != 0 && *raw.Correct != 1) || *raw.Confidence < 0 || *raw.Confidence > 1 {
		out.Error = JudgeV3ContractFailed
		return out
	}
	for _, fact := range *raw.Facts {
		if strings.TrimSpace(fact.Fact) == "" || fact.Verdict == nil || (*fact.Verdict != 0 && *fact.Verdict != 1) {
			out.Error = JudgeV3ContractFailed
			return out
		}
		out.Facts = append(out.Facts, FactVerdict{Fact: fact.Fact, Verdict: *fact.Verdict, Reason: fact.Reason})
	}
	for _, claim := range *raw.ExtraClaims {
		if strings.TrimSpace(claim.Claim) == "" {
			out.Error = JudgeV3ContractFailed
			return out
		}
		switch claim.Support {
		case ExtraClaimSupported, ExtraClaimUnsupported, ExtraClaimUnverifiable:
		default:
			out.Error = JudgeV3ContractFailed
			return out
		}
		out.ExtraClaims = append(out.ExtraClaims, ExtraClaimV3{
			Claim: claim.Claim, Support: claim.Support, SourceRef: claim.SourceRef, Reason: claim.Reason,
		})
	}
	out.Correct = *raw.Correct
	out.DoubleSided = *raw.DoubleSided
	out.Abstained = *raw.Abstained
	out.Confidence = *raw.Confidence
	out.Summary = *raw.Summary
	return out
}
