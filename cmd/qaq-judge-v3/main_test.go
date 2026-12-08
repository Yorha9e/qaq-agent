package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/config"
)

type judgeV3Fixture struct {
	configPath    string
	resultsPath   string
	questionsPath string
	dbPath        string
	evidencePath  string
	manifestPath  string
}

func writeJudgeV3Fixture(t *testing.T, dir string) (judgeV3Fixture, *int32, <-chan string) {
	t.Helper()
	var calls int32
	requests := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, message := range body.Messages {
			if message.Role == "user" {
				requests <- message.Content
			}
		}
		content := `{"facts":[{"fact":"f1","verdict":1,"reason":"ok"}],"extra_claims":[{"claim":"extra","support":"supported","source_ref":"docs/a.md#章节~0","reason":"明确支持"}],"correct":1,"double_sided":false,"abstained":false,"confidence":0.9,"summary":"ok"}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	t.Cleanup(srv.Close)

	fixture := judgeV3Fixture{
		configPath:    filepath.Join(dir, "config.toml"),
		resultsPath:   filepath.Join(dir, "results.jsonl"),
		questionsPath: filepath.Join(dir, "questions.jsonl"),
		dbPath:        filepath.Join(dir, "bench.db"),
		evidencePath:  filepath.Join(dir, "modeA.evidence.jsonl"),
		manifestPath:  filepath.Join(dir, "modeA.evidence-manifest.json"),
	}
	cfg := fmt.Sprintf(`[llm]
base_url=%q
model="test-model"
api_key=""
max_tokens=1024
temperature=0.2
[embedding]
base_url="http://embed"
model="embed"
dimension=8
[bench]
judge_v3_evidence_char_limit=48000
`, srv.URL)
	if err := os.WriteFile(fixture.configPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	resultData, err := json.Marshal(bench.Result{QID: "q1", Baseline: bench.BaselineEnhanced, ClaimsMode: bench.ClaimsModeA, Order: "grouped", Action: "A0", Answer: "answer", EvidenceRefs: []string{"docs/a.md#章节~0"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.resultsPath, append(resultData, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	questionData, err := json.Marshal(bench.Question{ID: "q1", Question: "question", GoldAnswer: "gold", AnswerFacts: []string{"f1"}, ExpectAction: "A0", Judging: "machine"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.questionsPath, append(questionData, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", fixture.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT, section TEXT, block_idx INTEGER, text TEXT, status TEXT, version INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entries VALUES('e1','docs/a.md','章节',0,'证据原文','active',1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	docs, err := bench.LoadEvidenceFromDB(fixture.dbPath, map[string][]string{"q1": {"docs/a.md#章节~0"}})
	if err != nil {
		t.Fatal(err)
	}
	sidecar, err := os.Create(fixture.evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(sidecar).Encode(bench.EvidenceRow{QID: "q1", Docs: docs["q1"]}); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.Close(); err != nil {
		t.Fatal(err)
	}
	resultsHash, _ := bench.FileSHA256(fixture.resultsPath)
	questionsHash, _ := bench.FileSHA256(fixture.questionsPath)
	dbHash, err := bench.EvidenceDBEntriesSHA256(fixture.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	evidenceHash, err := bench.FileSHA256(fixture.evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	manifest := bench.EvidenceManifest{
		SchemaVersion: bench.EvidenceSchemaVersion,
		ResultsPath:   fixture.resultsPath, ResultsSHA256: resultsHash,
		QuestionsPath: fixture.questionsPath, QuestionsSHA256: questionsHash,
		DBPath: fixture.dbPath, DBEntriesSHA256: dbHash,
		EvidenceSHA256: evidenceHash,
		Rows:           1, Docs: 1, Missing: 0, GeneratedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.manifestPath, manifestData, 0o644); err != nil {
		t.Fatal(err)
	}
	return fixture, &calls, requests
}

func TestRunJudgeV3HTTPIntegration(t *testing.T) {
	dir := t.TempDir()
	fixture, calls, requests := writeJudgeV3Fixture(t, dir)
	outPath := filepath.Join(dir, "report", "judge-v3-modeA.jsonl")
	outMDPath := filepath.Join(dir, "report", "judge-v3-modeA.md")
	args := []string{
		"-config", fixture.configPath, "-results", fixture.resultsPath, "-questions", fixture.questionsPath,
		"-evidence", fixture.evidencePath, "-out", outPath, "-out-md", outMDPath,
		"-concurrency", "2", "-generated-at", "2026-12-04T01:02:03Z",
	}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(calls) != 1 {
		t.Fatalf("LLM calls=%d want 1", atomic.LoadInt32(calls))
	}
	select {
	case prompt := <-requests:
		if !strings.Contains(prompt, "证据原文") || !strings.Contains(prompt, "docs/a.md#章节~0") {
			t.Fatalf("judge request missing evidence: %s", prompt)
		}
	default:
		t.Fatal("judge request was not captured")
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	if !sc.Scan() {
		t.Fatal("empty JSONL output")
	}
	var row JudgeV3ReportRow
	if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
		t.Fatal(err)
	}
	if row.QID != "q1" || row.JudgeV3 == nil || !row.JudgeV3.Judged || row.JudgeV3.Version != bench.JudgeVersionV3 || row.JudgeV3.Correct != 1 || len(row.JudgeV3.SupportedExtra) != 1 {
		t.Fatalf("unexpected report row: %+v", row)
	}
	summaryData, err := os.ReadFile(summaryPath(outPath))
	if err != nil {
		t.Fatal(err)
	}
	var summary JudgeV3Summary
	if err := json.Unmarshal(summaryData, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.TotalRows != 1 || summary.AutomaticDenominator != 1 || summary.AutomaticCorrect != 1 || summary.SupportedExtraClaims != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if summary.SelfJudgeRisk == "" || summary.GeneratedAt != "2026-12-04T01:02:03Z" {
		t.Fatalf("summary disclosures missing: %+v", summary)
	}
	markdown, err := os.ReadFile(outMDPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"self-judge risk", "supported extra", "unsupported extra", "unverifiable extra", "evidence truncated", "arbitration"} {
		if !strings.Contains(string(markdown), want) {
			t.Fatalf("markdown missing %q: %s", want, markdown)
		}
	}
	if err := run(args); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("rerun should refuse overwrite, got %v", err)
	}
	if atomic.LoadInt32(calls) != 1 {
		t.Fatalf("overwrite refusal must happen before LLM, calls=%d", atomic.LoadInt32(calls))
	}
}

func TestRunJudgeV3RejectsManifestHashMismatch(t *testing.T) {
	dir := t.TempDir()
	fixture, calls, _ := writeJudgeV3Fixture(t, dir)
	f, err := os.OpenFile(fixture.resultsPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "bad", "judge-v3.jsonl")
	outMDPath := filepath.Join(dir, "bad", "judge-v3.md")
	err = run([]string{
		"-config", fixture.configPath, "-results", fixture.resultsPath, "-questions", fixture.questionsPath,
		"-evidence", fixture.evidencePath, "-out", outPath, "-out-md", outMDPath,
	})
	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected manifest hash mismatch, got %v", err)
	}
	if atomic.LoadInt32(calls) != 0 {
		t.Fatalf("hash mismatch must fail before LLM, calls=%d", atomic.LoadInt32(calls))
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("failed run must not create output, stat err=%v", err)
	}
}

func TestRunJudgeV3RejectsSidecarTamperBeforeLLM(t *testing.T) {
	dir := t.TempDir()
	fixture, calls, _ := writeJudgeV3Fixture(t, dir)
	f, err := os.OpenFile(fixture.evidencePath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "tampered", "judge-v3.jsonl")
	outMDPath := filepath.Join(dir, "tampered", "judge-v3.md")
	err = run([]string{
		"-config", fixture.configPath, "-results", fixture.resultsPath, "-questions", fixture.questionsPath,
		"-evidence", fixture.evidencePath, "-out", outPath, "-out-md", outMDPath,
	})
	if err == nil || !strings.Contains(err.Error(), "sidecar SHA-256 mismatch") {
		t.Fatalf("expected sidecar hash mismatch, got %v", err)
	}
	if atomic.LoadInt32(calls) != 0 {
		t.Fatalf("sidecar tamper must fail before LLM, calls=%d", atomic.LoadInt32(calls))
	}
}

func TestLoadVerifiedJudgeV3EvidenceChecksHashAfterLoad(t *testing.T) {
	dir := t.TempDir()
	fixture, _, _ := writeJudgeV3Fixture(t, dir)
	manifest, err := bench.LoadEvidenceManifest(fixture.manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(fixture.evidencePath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadVerifiedJudgeV3Evidence(manifest, fixture.evidencePath); err == nil || !strings.Contains(err.Error(), "after load") {
		t.Fatalf("expected post-load sidecar hash mismatch, got %v", err)
	}
}

func TestValidateJudgeV3InputsRejectsEvidenceRefMismatch(t *testing.T) {
	questions := []bench.Question{{ID: "q1"}}
	results := []bench.Result{{QID: "q1", EvidenceRefs: []string{"docs/a.md#章节~0"}}}
	evidence := map[string][]bench.EvidenceDoc{
		"q1": {{SourceRef: "docs/b.md#章节~0", Path: "docs/b.md", Section: "章节", BlockIdx: 0, Text: "other"}},
	}
	if _, err := validateJudgeV3Inputs(results, questions, evidence); err == nil || !strings.Contains(err.Error(), "refs disagree") {
		t.Fatalf("expected evidence ref mismatch, got %v", err)
	}
}

func writeJudgeV3ScenarioFixture(t *testing.T, dir string) (judgeV3Fixture, *int32, *int32) {
	t.Helper()
	var calls, active, maxActive int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		current := atomic.AddInt32(&active, 1)
		defer atomic.AddInt32(&active, -1)
		for {
			old := atomic.LoadInt32(&maxActive)
			if current <= old || atomic.CompareAndSwapInt32(&maxActive, old, current) {
				break
			}
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		user := ""
		for _, message := range body.Messages {
			if message.Role == "user" {
				user = message.Content
			}
		}
		qid := "q1"
		for _, candidate := range []string{"q1", "q2", "q3", "q4", "q5"} {
			if strings.Contains(user, "[问题] "+candidate+"\n") {
				qid = candidate
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		content := scenarioJudgeResponse(qid)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}},
		})
	}))
	t.Cleanup(srv.Close)

	fixture := judgeV3Fixture{
		configPath:    filepath.Join(dir, "config.toml"),
		resultsPath:   filepath.Join(dir, "results.jsonl"),
		questionsPath: filepath.Join(dir, "questions.jsonl"),
		dbPath:        filepath.Join(dir, "bench.db"),
		evidencePath:  filepath.Join(dir, "scenario.evidence.jsonl"),
		manifestPath:  filepath.Join(dir, "scenario.evidence-manifest.json"),
	}
	cfg := fmt.Sprintf(`[llm]
base_url=%q
model="test-model"
max_tokens=1024
[embedding]
base_url="http://embed"
model="embed"
dimension=8
[bench]
judge_v3_evidence_char_limit=120
`, srv.URL)
	if err := os.WriteFile(fixture.configPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	qids := []string{"q1", "q2", "q3", "q4", "q5"}
	results := make([]bench.Result, 0, len(qids))
	questions := make([]bench.Question, 0, len(qids))
	refsByQID := make(map[string][]string)
	for _, qid := range qids {
		ref := fmt.Sprintf("docs/%s.md#章节~0", qid)
		answer := "answer"
		if qid == "q5" {
			answer = ""
		}
		results = append(results, bench.Result{QID: qid, Baseline: bench.BaselineEnhanced, ClaimsMode: bench.ClaimsModeA, Order: "grouped", Action: "A0", Answer: answer, EvidenceRefs: []string{ref}})
		facts := []string{"f1"}
		if qid == "q4" {
			facts = nil
		}
		questions = append(questions, bench.Question{ID: qid, Question: qid, GoldAnswer: "gold", AnswerFacts: facts, ExpectAction: "A0", Judging: "machine"})
		refsByQID[qid] = []string{ref}
	}
	writeJudgeV3JSONL(t, fixture.resultsPath, results)
	writeJudgeV3JSONL(t, fixture.questionsPath, questions)
	db, err := sql.Open("sqlite", fixture.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE entries(id TEXT PRIMARY KEY, path TEXT, section TEXT, block_idx INTEGER, text TEXT, status TEXT, version INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for _, qid := range qids {
		text := strings.Repeat("evidence-"+qid+"-", 40)
		if _, err := db.Exec(`INSERT INTO entries VALUES(?,?,?,?,?,?,?)`, "e-"+qid, "docs/"+qid+".md", "章节", 0, text, "active", 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	docs, err := bench.LoadEvidenceFromDB(fixture.dbPath, refsByQID)
	if err != nil {
		t.Fatal(err)
	}
	sidecar, err := os.Create(fixture.evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(sidecar)
	for _, qid := range qids {
		if err := enc.Encode(bench.EvidenceRow{QID: qid, Docs: docs[qid]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sidecar.Close(); err != nil {
		t.Fatal(err)
	}
	resultsHash, _ := bench.FileSHA256(fixture.resultsPath)
	questionsHash, _ := bench.FileSHA256(fixture.questionsPath)
	dbHash, err := bench.EvidenceDBEntriesSHA256(fixture.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	evidenceHash, err := bench.FileSHA256(fixture.evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	manifest := bench.EvidenceManifest{
		SchemaVersion: bench.EvidenceSchemaVersion,
		ResultsPath:   fixture.resultsPath, ResultsSHA256: resultsHash,
		QuestionsPath: fixture.questionsPath, QuestionsSHA256: questionsHash,
		DBPath: fixture.dbPath, DBEntriesSHA256: dbHash, EvidenceSHA256: evidenceHash,
		Rows: len(qids), Docs: len(qids), GeneratedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.manifestPath, manifestData, 0o644); err != nil {
		t.Fatal(err)
	}
	return fixture, &calls, &maxActive
}

func scenarioJudgeResponse(qid string) string {
	facts := `[{"fact":"f1","verdict":1,"reason":"ok"}]`
	extras := `[{"claim":"extra","support":"supported","source_ref":"docs/q1.md#章节~0","reason":"ok"}]`
	switch qid {
	case "q2":
		extras = `[{"claim":"extra","support":"unsupported","source_ref":"docs/q2.md#章节~0","reason":"contradicted"}]`
	case "q3":
		extras = `[{"claim":"extra","support":"unverifiable","source_ref":"","reason":"ambiguous"}]`
	case "q4":
		facts = `[{"fact":"invented","verdict":1,"reason":"invented"}]`
		extras = `[]`
	}
	return fmt.Sprintf(`{"facts":%s,"extra_claims":%s,"correct":1,"double_sided":false,"abstained":false,"confidence":0.9,"summary":"ok"}`, facts, extras)
}

func writeJudgeV3JSONL[T any](t *testing.T, path string, rows []T) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for i := range rows {
		if err := enc.Encode(&rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readJudgeV3Rows(t *testing.T, path string) []JudgeV3ReportRow {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []JudgeV3ReportRow
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var row JudgeV3ReportRow
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRunJudgeV3MultiRowConcurrencyAndAccounting(t *testing.T) {
	dir := t.TempDir()
	fixture, calls, maxActive := writeJudgeV3ScenarioFixture(t, dir)
	outPath := filepath.Join(dir, "report", "all.jsonl")
	outMDPath := filepath.Join(dir, "report", "all.md")
	if err := run([]string{
		"-config", fixture.configPath, "-results", fixture.resultsPath, "-questions", fixture.questionsPath,
		"-evidence", fixture.evidencePath, "-out", outPath, "-out-md", outMDPath, "-concurrency", "3",
	}); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(calls) != 4 {
		t.Fatalf("LLM calls=%d want 4 (generation-error row skipped)", atomic.LoadInt32(calls))
	}
	// question concurrency 与 LLM host connection concurrency 解耦：-concurrency=3 仍并发处理题目，
	// 但 llm 包的 per-host 应用层信号量让同 host judge 调用串行（HTTP/1.1、HTTP/2 均生效）。
	if got := atomic.LoadInt32(maxActive); got != 1 {
		t.Fatalf("max concurrent LLM calls=%d want 1", got)
	}
	rows := readJudgeV3Rows(t, outPath)
	if len(rows) != 5 {
		t.Fatalf("rows=%d want 5", len(rows))
	}
	for i, qid := range []string{"q1", "q2", "q3", "q4", "q5"} {
		if rows[i].QID != qid {
			t.Fatalf("row order not preserved: index=%d qid=%s", i, rows[i].QID)
		}
	}
	if rows[4].GenerationError != "empty_answer" || rows[4].JudgeV3 != nil {
		t.Fatalf("generation-error row must skip judge: %+v", rows[4])
	}
	if rows[3].JudgeV3 == nil || !rows[3].JudgeV3.ZeroFactExtrasDiscarded || !rows[3].JudgeV3.Judged {
		t.Fatalf("zero-fact row not normalized: %+v", rows[3])
	}
	summaryData, err := os.ReadFile(summaryPath(outPath))
	if err != nil {
		t.Fatal(err)
	}
	var summary JudgeV3Summary
	if err := json.Unmarshal(summaryData, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.TotalRows != 5 || summary.GenerationErrorRows != 1 || summary.JudgedRows != 4 ||
		summary.ArbitrationRows != 1 || summary.UnsupportedExtraClaims != 1 || summary.UnverifiableExtraClaims != 1 ||
		summary.EvidenceTruncatedRows != 4 || summary.AutomaticDenominator != 3 || summary.AutomaticCorrect != 2 ||
		summary.V2EligibleRows != 4 || summary.V3GenerationErrorRows != 1 ||
		summary.V3GenerationErrorRowsByReason["empty_answer"] != 1 || summary.V3NoEvidenceRows != 0 ||
		summary.V3ArbitrationRows != 1 || summary.V3AutomaticDenominator != 3 {
		t.Fatalf("unexpected scenario summary: %+v", summary)
	}
	if summary.AutomaticAccuracy != 2.0/3.0 {
		t.Fatalf("automatic accuracy=%v want 2/3", summary.AutomaticAccuracy)
	}
	markdown, err := os.ReadFile(outMDPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(markdown), "generation error rows") {
		t.Fatalf("markdown missing generation-error disclosure: %s", markdown)
	}
}

func TestRunJudgeV3QIDsAndLimit(t *testing.T) {
	dir := t.TempDir()
	fixture, calls, _ := writeJudgeV3ScenarioFixture(t, dir)
	outPath := filepath.Join(dir, "report", "filtered.jsonl")
	outMDPath := filepath.Join(dir, "report", "filtered.md")
	if err := run([]string{
		"-config", fixture.configPath, "-results", fixture.resultsPath, "-questions", fixture.questionsPath,
		"-evidence", fixture.evidencePath, "-out", outPath, "-out-md", outMDPath,
		"-concurrency", "2", "-qids", "q2,q3,q4", "-limit", "2",
	}); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(calls) != 2 {
		t.Fatalf("filtered LLM calls=%d want 2", atomic.LoadInt32(calls))
	}
	rows := readJudgeV3Rows(t, outPath)
	if len(rows) != 2 || rows[0].QID != "q2" || rows[1].QID != "q3" {
		t.Fatalf("qids/limit selection wrong: %+v", rows)
	}
	summaryData, err := os.ReadFile(summaryPath(outPath))
	if err != nil {
		t.Fatal(err)
	}
	var summary JudgeV3Summary
	if err := json.Unmarshal(summaryData, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.TotalRows != 2 || summary.JudgedRows != 2 || summary.ArbitrationRows != 1 ||
		summary.AutomaticDenominator != 1 || summary.AutomaticCorrect != 0 || summary.UnsupportedExtraClaims != 1 {
		t.Fatalf("filtered summary denominators wrong: %+v", summary)
	}
}

func TestGenerationErrorReason(t *testing.T) {
	cases := []struct {
		result bench.Result
		want   string
	}{
		{bench.Result{Error: "provider failed", Answer: "partial"}, "result_error: provider failed"},
		{bench.Result{Answer: "partial", FinishReason: "length"}, "finish_reason=length"},
		{bench.Result{Answer: "", FinishReason: "length"}, "empty_answer"},
		{bench.Result{Answer: "  "}, "empty_answer"},
		{bench.Result{Answer: "ok"}, ""},
	}
	for _, tc := range cases {
		if got := generationErrorReason(tc.result); got != tc.want {
			t.Fatalf("generationErrorReason(%+v)=%q want %q", tc.result, got, tc.want)
		}
	}
}

func TestSummarizeJudgeV3LengthRowDenominatorReconciliation(t *testing.T) {
	rows := []JudgeV3ReportRow{{
		QID: "q-length", Answer: "partial", FinishReason: "length", GenerationError: "finish_reason=length",
	}}
	summary := summarizeJudgeV3(rows, time.Unix(0, 0).UTC(), &config.Config{LLM: config.LLMConfig{Model: "m"}},
		bench.EvidenceManifest{}, "", "", "", "", "", "", "")
	if summary.V2EligibleRows != 1 || summary.V3GenerationErrorRows != 1 ||
		summary.V3GenerationErrorRowsByReason["finish_reason=length"] != 1 ||
		summary.V3NoEvidenceRows != 0 || summary.V3ArbitrationRows != 0 || summary.V3AutomaticDenominator != 0 {
		t.Fatalf("length-row reconciliation wrong: %+v", summary)
	}
	markdown := renderJudgeV3Markdown(summary, rows)
	for _, want := range []string{"v2_eligible_rows", "v3_generation_error_rows_by_reason", "finish_reason=length=1", "v3_automatic_denominator"} {
		if !strings.Contains(markdown, want) {
			t.Fatalf("markdown reconciliation missing %q: %s", want, markdown)
		}
	}
}
