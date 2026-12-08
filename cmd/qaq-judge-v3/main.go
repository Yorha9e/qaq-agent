// Command qaq-judge-v3 离线执行证据感知复评；与 judge-v2、Result.Judge、Summarize/machine_ok/B5 完全隔离。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/config"
)

const judgeV3ReportSchemaVersion = "qaq-judge-v3-report-v1"

// JudgeV3ReportRow 是离线报告的一行；v3 判定只出现在 judge_v3 字段。
// generation_error 行没有 judge_v3，表示在调用 LLM 前按生成失败/空答案跳过。
type JudgeV3ReportRow struct {
	QID             string            `json:"qid"`
	Baseline        string            `json:"baseline"`
	ClaimsMode      string            `json:"claims_mode"`
	Order           string            `json:"order"`
	Action          string            `json:"action"`
	Answer          string            `json:"answer"`
	EvidenceRefs    []string          `json:"evidence_refs"`
	ResultError     string            `json:"result_error,omitempty"`
	FinishReason    string            `json:"finish_reason,omitempty"`
	GenerationError string            `json:"generation_error,omitempty"`
	JudgeV3         *bench.JudgeV3Out `json:"judge_v3,omitempty"`
}

// JudgeV3Summary 是独立 v3 报告汇总；自动正确率分母排除 generation/error 与 arbitration。
type JudgeV3Summary struct {
	SchemaVersion                 string         `json:"schema_version"`
	GeneratedAt                   string         `json:"generated_at"`
	JudgeVersion                  string         `json:"judge_version"`
	PromptSHA256                  string         `json:"prompt_sha256"`
	Model                         string         `json:"model"`
	Temperature                   float64        `json:"temperature"`
	ConfigPath                    string         `json:"config_path"`
	ConfigSHA256                  string         `json:"config_sha256"`
	ResultsPath                   string         `json:"results_path"`
	ResultsSHA256                 string         `json:"results_sha256"`
	QuestionsPath                 string         `json:"questions_path"`
	QuestionsSHA256               string         `json:"questions_sha256"`
	EvidencePath                  string         `json:"evidence_path"`
	EvidenceSHA256                string         `json:"evidence_sha256"`
	EvidenceManifestPath          string         `json:"evidence_manifest_path"`
	DBPath                        string         `json:"db_path"`
	DBEntriesSHA256               string         `json:"db_entries_sha256"`
	TotalRows                     int            `json:"total_rows"`
	V2EligibleRows                int            `json:"v2_eligible_rows"`
	V3GenerationErrorRows         int            `json:"v3_generation_error_rows"`
	V3GenerationErrorRowsByReason map[string]int `json:"v3_generation_error_rows_by_reason"`
	V3NoEvidenceRows              int            `json:"v3_no_evidence_rows"`
	V3ArbitrationRows             int            `json:"v3_arbitration_rows"`
	V3AutomaticDenominator        int            `json:"v3_automatic_denominator"`
	JudgedRows                    int            `json:"judged_rows"`
	CorrectRows                   int            `json:"correct_rows"`
	IncorrectRows                 int            `json:"incorrect_rows"`
	ArbitrationRows               int            `json:"arbitration_rows"`
	GenerationErrorRows           int            `json:"generation_error_rows"`
	ErrorRows                     int            `json:"error_rows"`
	NoEvidenceRows                int            `json:"no_evidence_rows"`
	EvidenceTruncatedRows         int            `json:"evidence_truncated_rows"`
	SupportedExtraClaims          int            `json:"supported_extra_claims"`
	UnsupportedExtraClaims        int            `json:"unsupported_extra_claims"`
	UnverifiableExtraClaims       int            `json:"unverifiable_extra_claims"`
	RowsWithSupportedExtra        int            `json:"rows_with_supported_extra"`
	RowsWithUnsupportedExtra      int            `json:"rows_with_unsupported_extra"`
	RowsWithUnverifiableExtra     int            `json:"rows_with_unverifiable_extra"`
	AutomaticDenominator          int            `json:"automatic_denominator"`
	AutomaticCorrect              int            `json:"automatic_correct"`
	AutomaticAccuracy             float64        `json:"automatic_accuracy"`
	SelfJudgeRisk                 string         `json:"self_judge_risk"`
	Notes                         []string       `json:"notes"`
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		emitErr(err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("qaq-judge-v3", flag.ContinueOnError)
	var (
		configPath     = fs.String("config", "", "配置 TOML（judge 模型/端点；[bench] 可配证据字符上限）")
		resultsPath    = fs.String("results", "", "归档结果 JSONL")
		questionsPath  = fs.String("questions", "", "题集 JSONL")
		evidencePath   = fs.String("evidence", "", "<out>.evidence.jsonl")
		outPath        = fs.String("out", "", "输出 JSONL")
		outMDPath      = fs.String("out-md", "", "输出 Markdown")
		concurrency    = fs.Int("concurrency", 4, "并发度")
		limit          = fs.Int("limit", 0, "过滤后最多评测行数（0=全部）")
		qidsRaw        = fs.String("qids", "", "逗号分隔 qid 过滤；空=全部")
		generatedAtRaw = fs.String("generated-at", "", "报告时间 RFC3339；空=当前 UTC")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("qaq-judge-v3: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	for name, value := range map[string]string{
		"config": *configPath, "results": *resultsPath, "questions": *questionsPath,
		"evidence": *evidencePath, "out": *outPath, "out-md": *outMDPath,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("qaq-judge-v3: -%s required", name)
		}
	}
	if *concurrency <= 0 {
		return fmt.Errorf("qaq-judge-v3: -concurrency must be > 0")
	}
	if *limit < 0 {
		return fmt.Errorf("qaq-judge-v3: -limit must be >= 0")
	}
	generatedAt, err := parseGeneratedAt(*generatedAtRaw)
	if err != nil {
		return err
	}
	manifestPath := evidenceManifestPath(*evidencePath)
	reportSummaryPath := summaryPath(*outPath)
	if err := ensureJudgeV3OutputsDistinct([]string{*configPath, *resultsPath, *questionsPath, *evidencePath, manifestPath},
		*outPath, *outMDPath, reportSummaryPath); err != nil {
		return err
	}
	if err := refuseExistingJudgeV3Outputs(*outPath, *outMDPath, reportSummaryPath); err != nil {
		return err
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	configHash, err := bench.FileSHA256(*configPath)
	if err != nil {
		return err
	}
	manifest, err := bench.LoadEvidenceManifest(manifestPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(manifest.DBPath) == "" {
		return fmt.Errorf("qaq-judge-v3: evidence manifest missing db_path")
	}
	if err := ensureJudgeV3OutputsDistinct([]string{manifest.DBPath}, *outPath, *outMDPath, reportSummaryPath); err != nil {
		return err
	}
	if err := bench.VerifyEvidenceManifest(manifest, *resultsPath, *questionsPath, manifest.DBPath); err != nil {
		return err
	}
	if err := bench.VerifyEvidenceSidecarHash(manifest, *evidencePath); err != nil {
		return err
	}
	evidence, evidenceHash, err := loadVerifiedJudgeV3Evidence(manifest, *evidencePath)
	if err != nil {
		return err
	}
	if err := bench.VerifyEvidenceSidecarCounts(manifest, evidence); err != nil {
		return err
	}
	results, err := loadJudgeV3Results(*resultsPath)
	if err != nil {
		return err
	}
	questions, err := bench.LoadQuestions(*questionsPath)
	if err != nil {
		return err
	}
	questionByID, err := validateJudgeV3Inputs(results, questions, evidence)
	if err != nil {
		return err
	}
	selected, err := selectJudgeV3Rows(results, questionByID, *qidsRaw, *limit)
	if err != nil {
		return err
	}

	judge := bench.NewJudgeV3FromConfig(cfg.LLM)
	judge.SetStream(cfg.LLM.Stream)
	if cfg.Bench.JudgeV3EvidenceCharLimit > 0 {
		judge.SetEvidenceCharLimit(cfg.Bench.JudgeV3EvidenceCharLimit)
	}
	rows := runJudgeV3(context.Background(), judge, selected, questionByID, evidence, *concurrency)
	summary := summarizeJudgeV3(rows, generatedAt, cfg, manifest, configHash, evidenceHash,
		*configPath, *resultsPath, *questionsPath, *evidencePath, manifestPath)
	jsonlData, err := marshalJudgeV3JSONL(rows)
	if err != nil {
		return err
	}
	summaryData, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	summaryData = append(summaryData, '\n')
	markdown := renderJudgeV3Markdown(summary, rows)
	if err := writeNewJudgeV3Files([]judgeV3NewFile{
		{path: *outPath, data: jsonlData},
		{path: *outMDPath, data: []byte(markdown)},
		{path: summaryPath(*outPath), data: summaryData},
	}); err != nil {
		return err
	}
	emit(summary)
	return nil
}

func parseGeneratedAt(raw string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return time.Now().UTC(), nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("qaq-judge-v3: invalid -generated-at: %w", err)
	}
	return t, nil
}

func evidenceManifestPath(evidencePath string) string {
	if strings.HasSuffix(evidencePath, ".evidence.jsonl") {
		return strings.TrimSuffix(evidencePath, ".evidence.jsonl") + ".evidence-manifest.json"
	}
	return evidencePath + ".evidence-manifest.json"
}

func summaryPath(outPath string) string {
	if strings.HasSuffix(outPath, ".jsonl") {
		return strings.TrimSuffix(outPath, ".jsonl") + ".json"
	}
	return outPath + ".json"
}

func loadJudgeV3Results(path string) ([]bench.Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []bench.Result
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var result bench.Result
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			return nil, fmt.Errorf("qaq-judge-v3: parse results line %d: %w", line, err)
		}
		out = append(out, result)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// loadVerifiedJudgeV3Evidence 在读取 sidecar 后再次计算并比对哈希，关闭“校验/重读”之间的 TOCTOU 窗口。
func loadVerifiedJudgeV3Evidence(manifest bench.EvidenceManifest, path string) (map[string][]bench.EvidenceDoc, string, error) {
	evidence, err := bench.LoadEvidenceSidecar(path)
	if err != nil {
		return nil, "", err
	}
	hash, err := bench.FileSHA256(path)
	if err != nil {
		return nil, "", err
	}
	if manifest.EvidenceSHA256 == "" || hash != manifest.EvidenceSHA256 {
		return nil, "", fmt.Errorf("evidence: sidecar SHA-256 mismatch after load: manifest=%s current=%s", manifest.EvidenceSHA256, hash)
	}
	return evidence, hash, nil
}

func validateJudgeV3Inputs(results []bench.Result, questions []bench.Question, evidence map[string][]bench.EvidenceDoc) (map[string]bench.Question, error) {
	questionByID := make(map[string]bench.Question, len(questions))
	for _, q := range questions {
		if strings.TrimSpace(q.ID) == "" {
			return nil, fmt.Errorf("qaq-judge-v3: question has empty id")
		}
		if _, exists := questionByID[q.ID]; exists {
			return nil, fmt.Errorf("qaq-judge-v3: duplicate question id %q", q.ID)
		}
		questionByID[q.ID] = q
	}
	resultIDs := make(map[string]bool)
	for _, result := range results {
		if _, ok := questionByID[result.QID]; !ok {
			return nil, fmt.Errorf("qaq-judge-v3: result qid %q missing from questions", result.QID)
		}
		docs, ok := evidence[result.QID]
		if !ok {
			return nil, fmt.Errorf("qaq-judge-v3: result qid %q missing from evidence sidecar", result.QID)
		}
		docRefs := make([]string, 0, len(docs))
		for _, doc := range docs {
			docRefs = append(docRefs, doc.SourceRef)
		}
		if !sameJudgeV3StringSet(result.EvidenceRefs, docRefs) {
			return nil, fmt.Errorf("qaq-judge-v3: evidence sidecar refs disagree with result qid %q", result.QID)
		}
		resultIDs[result.QID] = true
	}
	if len(resultIDs) != len(questionByID) {
		missing := make([]string, 0)
		for qid := range questionByID {
			if !resultIDs[qid] {
				missing = append(missing, qid)
			}
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("qaq-judge-v3: results/questions qid mismatch; missing result qids: %s", strings.Join(missing, ", "))
	}
	if len(evidence) != len(questionByID) {
		return nil, fmt.Errorf("qaq-judge-v3: evidence/questions qid count mismatch: evidence=%d questions=%d", len(evidence), len(questionByID))
	}
	for qid := range questionByID {
		if _, ok := evidence[qid]; !ok {
			return nil, fmt.Errorf("qaq-judge-v3: evidence sidecar missing qid %q", qid)
		}
	}
	return questionByID, nil
}

func sameJudgeV3StringSet(a, b []string) bool {
	setA := make(map[string]bool, len(a))
	setB := make(map[string]bool, len(b))
	for _, value := range a {
		setA[value] = true
	}
	for _, value := range b {
		setB[value] = true
	}
	if len(setA) != len(setB) {
		return false
	}
	for value := range setA {
		if !setB[value] {
			return false
		}
	}
	return true
}

func selectJudgeV3Rows(results []bench.Result, questions map[string]bench.Question, qidsRaw string, limit int) ([]bench.Result, error) {
	selected := results
	if strings.TrimSpace(qidsRaw) != "" {
		filter := make(map[string]bool)
		for _, qid := range strings.Split(qidsRaw, ",") {
			qid = strings.TrimSpace(qid)
			if qid == "" {
				continue
			}
			if _, ok := questions[qid]; !ok {
				return nil, fmt.Errorf("qaq-judge-v3: -qids contains unknown qid %q", qid)
			}
			filter[qid] = true
		}
		if len(filter) == 0 {
			return nil, fmt.Errorf("qaq-judge-v3: -qids contains no qid")
		}
		selected = nil
		for _, result := range results {
			if filter[result.QID] {
				selected = append(selected, result)
			}
		}
	}
	if limit > 0 && len(selected) > limit {
		selected = selected[:limit]
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("qaq-judge-v3: no rows selected")
	}
	return selected, nil
}

func runJudgeV3(ctx context.Context, judge *bench.JudgeV3, results []bench.Result, questions map[string]bench.Question,
	evidence map[string][]bench.EvidenceDoc, concurrency int) []JudgeV3ReportRow {
	workers := concurrency
	if workers > len(results) {
		workers = len(results)
	}
	out := make([]JudgeV3ReportRow, len(results))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				result := results[i]
				question := questions[result.QID]
				docs := evidence[result.QID]
				refs := make([]string, 0, len(docs))
				for _, doc := range docs {
					refs = append(refs, doc.SourceRef)
				}
				row := JudgeV3ReportRow{
					QID: result.QID, Baseline: result.Baseline, ClaimsMode: result.ClaimsMode, Order: result.Order,
					Action: result.Action, Answer: result.Answer, EvidenceRefs: refs,
					ResultError: result.Error, FinishReason: result.FinishReason,
				}
				if reason := generationErrorReason(result); reason != "" {
					row.GenerationError = reason
					out[i] = row
					continue
				}
				judged := judge.Judge(ctx, bench.JudgeV3Input{
					Question: question.Question, GoldAnswer: question.GoldAnswer, AnswerFacts: question.AnswerFacts,
					Judging: question.Judging, Notes: question.Notes, ExpectAction: question.ExpectAction,
					Answer: result.Answer, Evidence: docs,
				})
				row.JudgeV3 = &judged
				out[i] = row
			}
		}()
	}
	for i := range results {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return out
}

func generationErrorReason(result bench.Result) string {
	if strings.TrimSpace(result.Error) != "" {
		return "result_error: " + result.Error
	}
	if strings.TrimSpace(result.Answer) == "" {
		return "empty_answer"
	}
	if result.FinishReason == "length" {
		return "finish_reason=length"
	}
	return ""
}

func summarizeJudgeV3(rows []JudgeV3ReportRow, generatedAt time.Time, cfg *config.Config, manifest bench.EvidenceManifest,
	configHash, evidenceHash string, configPath, resultsPath, questionsPath, evidencePath, manifestPath string) JudgeV3Summary {
	summary := JudgeV3Summary{
		SchemaVersion: judgeV3ReportSchemaVersion, GeneratedAt: generatedAt.UTC().Format(time.RFC3339Nano),
		JudgeVersion: bench.JudgeVersionV3, PromptSHA256: bench.JudgePromptSHA256V3(),
		Model: cfg.LLM.Model, Temperature: bench.JudgeTemperatureV3,
		ConfigPath: configPath, ConfigSHA256: configHash,
		ResultsPath: resultsPath, ResultsSHA256: manifest.ResultsSHA256,
		QuestionsPath: questionsPath, QuestionsSHA256: manifest.QuestionsSHA256,
		EvidencePath: evidencePath, EvidenceSHA256: evidenceHash, EvidenceManifestPath: manifestPath,
		DBPath: manifest.DBPath, DBEntriesSHA256: manifest.DBEntriesSHA256,
		TotalRows:                     len(rows),
		V3GenerationErrorRowsByReason: make(map[string]int),
		SelfJudgeRisk:                 "judge-v3 使用配置模型 " + cfg.LLM.Model + "，与被测模型可能相同；同模型自评存在偏差，正确率仅作相对比较信号，不替代人工仲裁。",
		Notes: []string{
			"judge-v3 是独立 pin/独立报告；不写入 Result.Judge，不进入 v2 Summarize/machine_ok/B5。",
			"v2_eligible_rows 按 result.Error==\"\" && answer!=\"\" 计算；v3 额外排除 generation error、no_evidence、其他 judge error 与 arbitration，二者差异在对账字段中显式披露。",
			"自动正确率分母 = judged=true 且无 arbitration_needed 的行；generation error、judge error 与 unverifiable 仲裁均排除分母。",
			"unsupported 额外断言判错并保留在自动分母；no_evidence 与其他 error 行排除分母。",
			"evidence_truncated 表示进入 prompt 的证据文本被字符上限截断，未展示部分不得视为不存在或矛盾。",
		},
	}
	for _, row := range rows {
		if row.ResultError == "" && row.Answer != "" {
			summary.V2EligibleRows++
		}
		if row.GenerationError != "" {
			summary.GenerationErrorRows++
			summary.V3GenerationErrorRows++
			summary.V3GenerationErrorRowsByReason[row.GenerationError]++
			continue
		}
		if row.JudgeV3 == nil {
			summary.ErrorRows++
			continue
		}
		judged := *row.JudgeV3
		if judged.EvidenceTruncated {
			summary.EvidenceTruncatedRows++
		}
		if !judged.Judged || judged.Error != "" {
			summary.ErrorRows++
			if judged.Error == bench.JudgeV3NoEvidence {
				summary.NoEvidenceRows++
				summary.V3NoEvidenceRows++
			}
			continue
		}
		summary.JudgedRows++
		if judged.Correct == 1 {
			summary.CorrectRows++
		}
		if judged.ArbitrationNeeded {
			summary.ArbitrationRows++
			summary.V3ArbitrationRows++
		} else {
			summary.AutomaticDenominator++
			if judged.Correct == 1 {
				summary.AutomaticCorrect++
			}
		}
		summary.SupportedExtraClaims += len(judged.SupportedExtra)
		summary.UnsupportedExtraClaims += len(judged.UnsupportedExtra)
		summary.UnverifiableExtraClaims += len(judged.UnverifiableExtra)
		if len(judged.SupportedExtra) > 0 {
			summary.RowsWithSupportedExtra++
		}
		if len(judged.UnsupportedExtra) > 0 {
			summary.RowsWithUnsupportedExtra++
		}
		if len(judged.UnverifiableExtra) > 0 {
			summary.RowsWithUnverifiableExtra++
		}
	}
	summary.V3AutomaticDenominator = summary.AutomaticDenominator
	// 仲裁行是“不可自动判”，不计入 incorrect；incorrect 只统计自动分母内的判错行。
	summary.IncorrectRows = summary.AutomaticDenominator - summary.AutomaticCorrect
	if summary.AutomaticDenominator > 0 {
		summary.AutomaticAccuracy = float64(summary.AutomaticCorrect) / float64(summary.AutomaticDenominator)
	}
	return summary
}

func marshalJudgeV3JSONL(rows []JudgeV3ReportRow) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := range rows {
		if err := enc.Encode(&rows[i]); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func renderJudgeV3Markdown(summary JudgeV3Summary, rows []JudgeV3ReportRow) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# judge-v3 证据感知复评报告")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- generated_at: %s\n", summary.GeneratedAt)
	fmt.Fprintf(&b, "- schema_version: %s\n", summary.SchemaVersion)
	fmt.Fprintf(&b, "- judge pin: %s / %s / temperature=%v\n", summary.JudgeVersion, summary.PromptSHA256, summary.Temperature)
	fmt.Fprintf(&b, "- model: %s\n", summary.Model)
	fmt.Fprintf(&b, "- self-judge risk: %s\n", summary.SelfJudgeRisk)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 汇总")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| 指标 | 值 |")
	fmt.Fprintln(&b, "|---|---:|")
	fmt.Fprintf(&b, "| total rows | %d |\n", summary.TotalRows)
	fmt.Fprintf(&b, "| judged rows | %d |\n", summary.JudgedRows)
	fmt.Fprintf(&b, "| correct / incorrect | %d / %d |\n", summary.CorrectRows, summary.IncorrectRows)
	fmt.Fprintf(&b, "| automatic denominator / correct / accuracy | %d / %d / %.4f |\n",
		summary.AutomaticDenominator, summary.AutomaticCorrect, summary.AutomaticAccuracy)
	fmt.Fprintf(&b, "| arbitration rows（排除自动分母） | %d |\n", summary.ArbitrationRows)
	fmt.Fprintf(&b, "| generation error rows（跳过 LLM，排除自动分母） | %d |\n", summary.GenerationErrorRows)
	fmt.Fprintf(&b, "| error rows（排除自动分母） | %d |\n", summary.ErrorRows)
	fmt.Fprintf(&b, "| no_evidence rows | %d |\n", summary.NoEvidenceRows)
	fmt.Fprintf(&b, "| evidence truncated rows | %d |\n", summary.EvidenceTruncatedRows)
	fmt.Fprintf(&b, "| supported extra claims / rows | %d / %d |\n", summary.SupportedExtraClaims, summary.RowsWithSupportedExtra)
	fmt.Fprintf(&b, "| unsupported extra claims / rows | %d / %d |\n", summary.UnsupportedExtraClaims, summary.RowsWithUnsupportedExtra)
	fmt.Fprintf(&b, "| unverifiable extra claims / rows | %d / %d |\n", summary.UnverifiableExtraClaims, summary.RowsWithUnverifiableExtra)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## v2/v3 分母对账")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| 指标 | 值 |")
	fmt.Fprintln(&b, "|---|---:|")
	fmt.Fprintf(&b, "| v2_eligible_rows | %d |\n", summary.V2EligibleRows)
	fmt.Fprintf(&b, "| v3_generation_error_rows | %d |\n", summary.V3GenerationErrorRows)
	fmt.Fprintf(&b, "| v3_generation_error_rows_by_reason | %s |\n", markdownCell(judgeV3ReasonSummary(summary.V3GenerationErrorRowsByReason)))
	fmt.Fprintf(&b, "| v3_no_evidence_rows | %d |\n", summary.V3NoEvidenceRows)
	fmt.Fprintf(&b, "| v3_arbitration_rows | %d |\n", summary.V3ArbitrationRows)
	fmt.Fprintf(&b, "| v3_automatic_denominator | %d |\n", summary.V3AutomaticDenominator)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 口径与风险披露")
	fmt.Fprintln(&b)
	for _, note := range summary.Notes {
		fmt.Fprintf(&b, "- %s\n", note)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 需关注行")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| qid | baseline | correct | arbitration | error | evidence_truncated | extras S/U/V |")
	fmt.Fprintln(&b, "|---|---|---:|---|---|---|---:|")
	for _, row := range rows {
		if row.JudgeV3 == nil {
			if row.GenerationError == "" {
				continue
			}
			fmt.Fprintf(&b, "| %s | %s | - | false | %s | false | 0/0/0 |\n",
				markdownCell(row.QID), markdownCell(row.Baseline), markdownCell(row.GenerationError))
			continue
		}
		judged := *row.JudgeV3
		if !judged.ArbitrationNeeded && judged.Error == "" && !judged.EvidenceTruncated &&
			len(judged.UnsupportedExtra) == 0 && len(judged.UnverifiableExtra) == 0 {
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %t | %s | %t | %d/%d/%d |\n",
			markdownCell(row.QID), markdownCell(row.Baseline), judged.Correct, judged.ArbitrationNeeded,
			markdownCell(judged.Error), judged.EvidenceTruncated,
			len(judged.SupportedExtra), len(judged.UnsupportedExtra), len(judged.UnverifiableExtra))
	}
	return b.String()
}

func markdownCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func judgeV3ReasonSummary(reasons map[string]int) string {
	if len(reasons) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(reasons))
	for reason := range reasons {
		keys = append(keys, reason)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, reason := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, reasons[reason]))
	}
	return strings.Join(parts, ", ")
}

func ensureJudgeV3OutputsDistinct(inputs []string, outputs ...string) error {
	outputAbs := make([]string, 0, len(outputs))
	for _, out := range outputs {
		abs, err := filepath.Abs(out)
		if err != nil {
			return err
		}
		outputAbs = append(outputAbs, filepath.Clean(abs))
	}
	for i := range outputAbs {
		for j := i + 1; j < len(outputAbs); j++ {
			if outputAbs[i] == outputAbs[j] {
				return fmt.Errorf("qaq-judge-v3: output paths must differ")
			}
		}
	}
	for _, input := range inputs {
		if strings.TrimSpace(input) == "" {
			continue
		}
		abs, err := filepath.Abs(input)
		if err != nil {
			return err
		}
		abs = filepath.Clean(abs)
		for _, out := range outputAbs {
			if abs == out {
				return fmt.Errorf("qaq-judge-v3: output must differ from input %s", input)
			}
		}
	}
	return nil
}

func refuseExistingJudgeV3Outputs(paths ...string) error {
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("qaq-judge-v3: refusing to overwrite existing output %s", path)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

type judgeV3NewFile struct {
	path string
	data []byte
}

func writeNewJudgeV3Files(files []judgeV3NewFile) (err error) {
	if err := refuseExistingJudgeV3Outputs(summaryPath(files[0].path)); err != nil {
		return err
	}
	created := make([]string, 0, len(files))
	defer func() {
		if err != nil {
			for _, path := range created {
				_ = os.Remove(path)
			}
		}
	}()
	for _, file := range files {
		if err := os.MkdirAll(filepath.Dir(file.path), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(file.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("qaq-judge-v3: refusing to overwrite existing output %s", file.path)
			}
			return err
		}
		created = append(created, file.path)
		if _, err := f.Write(file.data); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func emit(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
	fmt.Println(string(data))
}

func emitErr(err error) {
	data, _ := json.Marshal(map[string]any{"error": map[string]any{"code": "error", "message": err.Error()}})
	fmt.Fprintf(os.Stderr, "%s\n", data)
}
