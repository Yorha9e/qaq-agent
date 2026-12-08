package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/config"
)

type rowReport struct {
	QID                  string          `json:"qid"`
	ExpectedFacts        int             `json:"expected_facts"`
	OriginalJudge        *bench.JudgeOut `json:"original_judge,omitempty"`
	RepeatJudge          *bench.JudgeOut `json:"repeat_judge,omitempty"`
	OriginalFormatOK     bool            `json:"original_format_ok"`
	RepeatFormatOK       bool            `json:"repeat_format_ok"`
	Comparable           bool            `json:"comparable"`
	FactCountMatch       bool            `json:"fact_count_match"`
	FactTextMatch        bool            `json:"fact_text_match"`
	VerdictSequenceMatch bool            `json:"verdict_sequence_match"`
	CorrectMatch         bool            `json:"correct_match"`
	DoubleSidedMatch     bool            `json:"double_sided_match"`
	AbstainedMatch       bool            `json:"abstained_match"`
	CitationRefHit       *bool           `json:"citation_ref_hit,omitempty"`
	CitationRefStrict    *bool           `json:"citation_ref_strict,omitempty"`
	CitationMachineOK    *bool           `json:"citation_machine_ok,omitempty"`
	FullyConsistent      bool            `json:"fully_consistent"`
	Error                string          `json:"error,omitempty"`
}

type summary struct {
	SchemaVersion             string         `json:"schema_version"`
	GeneratedAt               string         `json:"generated_at"`
	ResultsPath               string         `json:"results_path"`
	ResultsSHA256             string         `json:"results_sha256"`
	QuestionsPath             string         `json:"questions_path"`
	QuestionsSHA256           string         `json:"questions_sha256"`
	ConfigPath                string         `json:"config_path"`
	ConfigSHA256              string         `json:"config_sha256"`
	GenerationModel           string         `json:"generation_model"`
	GenerationMaxTokens       int            `json:"generation_max_tokens"`
	GenerationTemperature     float64        `json:"generation_temperature"`
	GenerationPromptVersion   string         `json:"generation_prompt_version"`
	GenerationPromptVersions  map[string]int `json:"generation_prompt_versions"`
	JudgeModel                string         `json:"judge_model"`
	JudgePromptVersion        string         `json:"judge_prompt_version"`
	JudgePromptSHA256         string         `json:"judge_prompt_sha256"`
	JudgeTemperature          float64        `json:"judge_temperature"`
	OriginalJudgeVersions     map[string]int `json:"original_judge_versions"`
	OriginalJudgeModels       map[string]int `json:"original_judge_models"`
	OriginalJudgePromptHashes map[string]int `json:"original_judge_prompt_hashes"`
	OriginalJudgeErrors       map[string]int `json:"original_judge_errors"`
	RepeatJudgeErrors         map[string]int `json:"repeat_judge_errors"`
	SelfJudgeRisk             bool           `json:"self_judge_risk"`
	Rows                      int            `json:"rows"`
	ComparableRows            int            `json:"comparable_rows"`
	UncomparableRows          int            `json:"uncomparable_rows"`
	OriginalUsable            int            `json:"original_usable"`
	RepeatUsable              int            `json:"repeat_usable"`
	FullyConsistent           int            `json:"fully_consistent"`
	CorrectAgreement          int            `json:"correct_agreement"`
	VerdictAgreement          int            `json:"verdict_agreement"`
	FactCountAgreement        int            `json:"fact_count_agreement"`
	FactTextAgreement         int            `json:"fact_text_agreement"`
	FallbackRows              int            `json:"fact_alignment_fallback_rows"`
	ZeroFactExtrasRows        int            `json:"zero_fact_extras_discarded_rows"`
	VerdictConflictRows       int            `json:"verdict_correct_conflict_rows"`
	FormatOKRate              float64        `json:"repeat_format_ok_rate"`
	ConsistencyRate           float64        `json:"consistency_rate"`
	CorrectAgreementRate      float64        `json:"correct_agreement_rate"`
	VerdictAgreementRate      float64        `json:"verdict_agreement_rate"`
	FactCountMatchRate        float64        `json:"fact_count_match_rate"`
	FactTextMatchRate         float64        `json:"fact_text_match_rate"`
}

func fileSHA(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func loadResults(path string) ([]bench.Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var out []bench.Result
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r bench.Result
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

func formatOK(j *bench.JudgeOut) bool {
	if j == nil || j.Error != "" {
		return false
	}
	if j.Version == "judge-v2" {
		return j.FactCountMatch
	}
	// judge-v1 归档没有 fact_count_match/fact_text_match 字段；按旧口径保留可用性。
	return len(j.Facts) > 0
}

func verdicts(j *bench.JudgeOut) []int {
	if j == nil {
		return nil
	}
	out := make([]int, len(j.Facts))
	for i, f := range j.Facts {
		out[i] = f.Verdict
	}
	return out
}

func sameVerdicts(a, b *bench.JudgeOut) bool {
	if a == nil || b == nil || len(a.Facts) != len(b.Facts) {
		return false
	}
	for i := range a.Facts {
		if a.Facts[i].Verdict != b.Facts[i].Verdict {
			return false
		}
	}
	return true
}

func boolPtr(v bool) *bool { return &v }

func main() {
	fs := flag.NewFlagSet("qaq-judge-consistency", flag.ContinueOnError)
	configPath := fs.String("config", "config-mimo-v2.6-flash.toml", "candidate config")
	resultsPath := fs.String("results", "", "bench result JSONL")
	questionsPath := fs.String("questions", "bench-questions/bench-questions-v0.jsonl", "question JSONL")
	out := fs.String("out", "", "output JSON")
	outMD := fs.String("out-md", "", "output Markdown")
	concurrency := fs.Int("concurrency", 3, "1..3")
	limit := fs.Int("limit", 0, "limit rows for smoke; 0=all")
	generatedAt := fs.String("generated-at", "", "optional RFC3339 timestamp")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if *resultsPath == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "-results and -out are required")
		os.Exit(2)
	}
	if *concurrency < 1 || *concurrency > 3 {
		fmt.Fprintln(os.Stderr, "-concurrency must be 1..3")
		os.Exit(2)
	}
	if _, err := os.Stat(*out); err == nil {
		fmt.Fprintln(os.Stderr, "refusing to overwrite", *out)
		os.Exit(1)
	}
	if *outMD != "" {
		if _, err := os.Stat(*outMD); err == nil {
			fmt.Fprintln(os.Stderr, "refusing to overwrite", *outMD)
			os.Exit(1)
		}
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	questions, err := bench.LoadQuestions(*questionsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	results, err := loadResults(*resultsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	resultsSHA, err := fileSHA(*resultsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	questionsSHA, err := fileSHA(*questionsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	configSHA, err := fileSHA(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	qByID := make(map[string]bench.Question, len(questions))
	for _, q := range questions {
		qByID[q.ID] = q
	}
	if *limit > 0 && len(results) > *limit {
		results = results[:*limit]
	}
	rows := make([]rowReport, len(results))
	judge := bench.NewJudgeFromConfig(cfg.LLM)
	judge.SetStream(cfg.LLM.Stream)
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < *concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				r := results[i]
				q, ok := qByID[r.QID]
				if !ok {
					rows[i] = rowReport{QID: r.QID, Error: "question not found"}
					continue
				}
				rep := rowReport{QID: r.QID, ExpectedFacts: len(q.AnswerFacts), OriginalJudge: r.Judge}
				if r.Metrics != nil {
					rep.CitationRefHit = boolPtr(r.Metrics.RefHit)
					rep.CitationRefStrict = boolPtr(r.Metrics.RefStrict)
					rep.CitationMachineOK = boolPtr(r.Metrics.MachineOK)
				}
				repeat := judge.Judge(context.Background(), bench.JudgeInput{
					Question: q.Question, GoldAnswer: q.GoldAnswer, AnswerFacts: q.AnswerFacts,
					Judging: q.Judging, Notes: q.Notes, ExpectAction: q.ExpectAction, Answer: r.Answer,
				})
				rep.RepeatJudge = &repeat
				rep.OriginalFormatOK = formatOK(r.Judge)
				rep.RepeatFormatOK = formatOK(&repeat)
				rep.Comparable = rep.OriginalFormatOK && rep.RepeatFormatOK
				if rep.Comparable {
					rep.FactCountMatch = len(r.Judge.Facts) == len(q.AnswerFacts) && len(repeat.Facts) == len(q.AnswerFacts)
					rep.FactTextMatch = r.Judge.Version == "judge-v2" && repeat.Version == "judge-v2" && r.Judge.FactTextMatch && repeat.FactTextMatch
					rep.VerdictSequenceMatch = sameVerdicts(r.Judge, &repeat)
					rep.CorrectMatch = r.Judge.Correct == repeat.Correct
					rep.DoubleSidedMatch = r.Judge.DoubleSided == repeat.DoubleSided
					rep.AbstainedMatch = r.Judge.Abstained == repeat.Abstained
					rep.FullyConsistent = rep.FactCountMatch && rep.VerdictSequenceMatch && rep.CorrectMatch && rep.DoubleSidedMatch && rep.AbstainedMatch
				}
				rows[i] = rep
			}
		}()
	}
	for i := range results {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	generationPromptVersion := ""
	generationPromptVersions := map[string]int{}
	if len(results) > 0 {
		generationPromptVersion = results[0].PromptVersion
	}
	for _, r := range results {
		generationPromptVersions[r.PromptVersion]++
	}
	sum := summary{
		SchemaVersion: "qaq-judge-consistency-v3", ResultsPath: *resultsPath, ResultsSHA256: resultsSHA,
		QuestionsPath: *questionsPath, QuestionsSHA256: questionsSHA, ConfigPath: *configPath, ConfigSHA256: configSHA,
		GenerationModel: cfg.LLM.Model, GenerationMaxTokens: cfg.LLM.EffectiveMaxTokens(), GenerationTemperature: cfg.LLM.Temperature, GenerationPromptVersion: generationPromptVersion,
		GenerationPromptVersions: generationPromptVersions,
		JudgeModel:               cfg.LLM.Model, JudgePromptVersion: bench.JudgeVersion,
		JudgePromptSHA256: bench.JudgePromptSHA256(), JudgeTemperature: bench.JudgeTemperature,
		OriginalJudgeVersions: map[string]int{}, OriginalJudgeModels: map[string]int{}, OriginalJudgePromptHashes: map[string]int{},
		OriginalJudgeErrors: map[string]int{}, RepeatJudgeErrors: map[string]int{},
		SelfJudgeRisk: true, Rows: len(rows),
	}
	if sum.GeneratedAt = *generatedAt; sum.GeneratedAt == "" {
		sum.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	}
	for _, r := range rows {
		if formatOK(r.OriginalJudge) {
			sum.OriginalUsable++
		}
		if formatOK(r.RepeatJudge) {
			sum.RepeatUsable++
		}
		if r.Comparable {
			sum.ComparableRows++
		}
		if r.FullyConsistent {
			sum.FullyConsistent++
		}
		if r.Comparable && r.CorrectMatch {
			sum.CorrectAgreement++
		}
		if r.Comparable && r.VerdictSequenceMatch {
			sum.VerdictAgreement++
		}
		if r.Comparable && r.FactCountMatch {
			sum.FactCountAgreement++
		}
		if r.Comparable && r.FactTextMatch {
			sum.FactTextAgreement++
		}
		if r.OriginalJudge != nil {
			sum.OriginalJudgeVersions[r.OriginalJudge.Version]++
			sum.OriginalJudgeModels[r.OriginalJudge.Model]++
			sum.OriginalJudgePromptHashes[r.OriginalJudge.PromptSHA256]++
			if r.OriginalJudge.Error != "" {
				sum.OriginalJudgeErrors[r.OriginalJudge.Error]++
			}
			if r.OriginalJudge.FactAlignmentFallback {
				sum.FallbackRows++
			}
			if r.OriginalJudge.ZeroFactExtrasDiscarded {
				sum.ZeroFactExtrasRows++
			}
			if r.OriginalJudge.VerdictCorrectConflict {
				sum.VerdictConflictRows++
			}
		}
		if r.RepeatJudge != nil && r.RepeatJudge.Error != "" {
			sum.RepeatJudgeErrors[r.RepeatJudge.Error]++
		}
	}
	sum.UncomparableRows = sum.Rows - sum.ComparableRows
	if sum.Rows > 0 {
		sum.FormatOKRate = float64(sum.RepeatUsable) / float64(sum.Rows)
	}
	if sum.ComparableRows > 0 {
		sum.ConsistencyRate = float64(sum.FullyConsistent) / float64(sum.ComparableRows)
		sum.CorrectAgreementRate = float64(sum.CorrectAgreement) / float64(sum.ComparableRows)
		sum.VerdictAgreementRate = float64(sum.VerdictAgreement) / float64(sum.ComparableRows)
		sum.FactCountMatchRate = float64(sum.FactCountAgreement) / float64(sum.ComparableRows)
		sum.FactTextMatchRate = float64(sum.FactTextAgreement) / float64(sum.ComparableRows)
	}
	payload := struct {
		Summary summary     `json:"summary"`
		Rows    []rowReport `json:"rows"`
	}{sum, rows}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, append(data, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *outMD != "" {
		md := fmt.Sprintf("# Judge consistency\n\n- generated_at: %s\n- results_sha256: %s\n- questions_sha256: %s\n- config_sha256: %s\n- generation_model: %s\n- generation_max_tokens: %d\n- generation_temperature: %.1f\n- generation_prompt_versions: %v\n- judge_model: %s\n- judge_prompt_version: %s\n- judge_prompt_sha256: %s\n- judge_temperature: %.1f\n- original_judge_versions: %v\n- original_judge_models: %v\n- original_judge_prompt_hashes: %v\n- original_judge_errors: %v\n- repeat_judge_errors: %v\n- self_judge_risk: %t\n- rows: %d\n- comparable_rows: %d\n- uncomparable_rows: %d\n- original_usable: %d\n- repeat_usable: %d\n- fully_consistent: %d (%.2f%% of comparable)\n- correct_agreement: %d (%.2f%%)\n- verdict_agreement: %d (%.2f%%)\n- fact_count_agreement: %d (%.2f%%)\n- fact_text_agreement: %d (%.2f%%)\n- fact_alignment_fallback_rows: %d\n- zero_fact_extras_discarded_rows: %d\n- verdict_correct_conflict_rows: %d\n",
			sum.GeneratedAt, sum.ResultsSHA256, sum.QuestionsSHA256, sum.ConfigSHA256,
			sum.GenerationModel, sum.GenerationMaxTokens, sum.GenerationTemperature, sum.GenerationPromptVersions,
			sum.JudgeModel, sum.JudgePromptVersion, sum.JudgePromptSHA256, sum.JudgeTemperature,
			sum.OriginalJudgeVersions, sum.OriginalJudgeModels, sum.OriginalJudgePromptHashes, sum.OriginalJudgeErrors, sum.RepeatJudgeErrors, sum.SelfJudgeRisk,
			sum.Rows, sum.ComparableRows, sum.UncomparableRows, sum.OriginalUsable, sum.RepeatUsable,
			sum.FullyConsistent, sum.ConsistencyRate*100, sum.CorrectAgreement, sum.CorrectAgreementRate*100,
			sum.VerdictAgreement, sum.VerdictAgreementRate*100, sum.FactCountAgreement, sum.FactCountMatchRate*100,
			sum.FactTextAgreement, sum.FactTextMatchRate*100, sum.FallbackRows, sum.ZeroFactExtrasRows, sum.VerdictConflictRows)
		_ = os.MkdirAll(filepath.Dir(*outMD), 0o755)
		_ = os.WriteFile(*outMD, []byte(md), 0o644)
	}
	fmt.Printf("{\"ok\":true,\"rows\":%d,\"fully_consistent\":%d,\"consistency_rate\":%.6f,\"out\":%q}\n", sum.Rows, sum.FullyConsistent, sum.ConsistencyRate, *out)
}
