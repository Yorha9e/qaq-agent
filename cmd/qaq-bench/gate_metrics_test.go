package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/bench/gateexport"
	"github.com/Yorha9e/qaq-agent/internal/feedback"
)

func TestCmdExportGateMetrics(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	outPath := filepath.Join(dir, "nested", "metrics.json")
	writeGateCLIFixture(t, questionsPath, resultsPath, true)

	args := []string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
		"-out", outPath,
	}
	if err := cmdExportGateMetrics(args); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	// The exported file IS the gate input: the metric fields live at the top
	// level, next to run_meta/class_report.
	for _, key := range []string{"questions", "gt", "current_recall", "machine_ok", "a0", "a3", "a4",
		"cross_talk", "out_domain", "noise", "in_place_unused", "run_meta", "class_report"} {
		if _, ok := top[key]; !ok {
			t.Fatalf("output must contain top-level %q: %s", key, data)
		}
	}
	if _, ok := top["metrics"]; ok {
		t.Fatalf("output must not nest the gate metrics under \"metrics\": %s", data)
	}
	var report gateexport.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.RunMeta.RunID != "run-cli" || report.RunMeta.Arm != "baseline-test" || report.RunMeta.SourcePath != resultsPath {
		t.Fatalf("run meta=%+v", report.RunMeta)
	}
	if report.Metrics.A0 != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("metrics=%+v", report.Metrics)
	}
	// The gate reads the very same file into feedback.Metrics.
	var gateInput feedback.Metrics
	if err := json.Unmarshal(data, &gateInput); err != nil {
		t.Fatal(err)
	}
	if gateInput != report.Metrics {
		t.Fatalf("gate input=%+v, want %+v", gateInput, report.Metrics)
	}
	if gateInput.Questions != 1 || gateInput.A0.Num != 1 || gateInput.GT.Num != 1 {
		t.Fatalf("gate input must carry the real metrics: %+v", gateInput)
	}
	if !report.ClassReport.DiagonalMatchesMetrics || report.ClassReport.RowsUsed != 1 {
		t.Fatalf("class report=%+v", report.ClassReport)
	}
}

func TestCmdExportGateMetricsRecordsProvenance(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	configPath := filepath.Join(dir, "config.toml")
	outPath := filepath.Join(dir, "metrics.json")
	writeGateCLIFixture(t, questionsPath, resultsPath, true)
	if err := os.WriteFile(configPath, []byte("[bench]\nprompt = \"gen-v2\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config", configPath,
		"-out", outPath,
	}
	if err := cmdExportGateMetrics(args); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var report gateexport.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	meta := report.RunMeta
	if meta.ConfigPath != configPath || meta.ConfigHash == "" {
		t.Fatalf("config provenance=%+v", meta)
	}
	if meta.ConfigHashBasis != gateexport.ConfigHashBasisCurrent {
		t.Fatalf("config_hash_basis=%q, want %q", meta.ConfigHashBasis, gateexport.ConfigHashBasisCurrent)
	}
	if meta.QuestionsPath != questionsPath || meta.QuestionsHash == "" {
		t.Fatalf("questions provenance=%+v", meta)
	}
	// A config hash that contradicts the config file must be rejected.
	badOut := filepath.Join(dir, "metrics-bad.json")
	badArgs := []string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2",
		"-config", configPath, "-config-hash", "deadbeef", "-out", badOut,
	}
	if err := cmdExportGateMetrics(badArgs); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("contradicting config hash error=%v", err)
	}
	if _, err := os.Stat(badOut); !os.IsNotExist(err) {
		t.Fatalf("failed export must not create output: %v", err)
	}
}

func TestCmdExportGateMetricsRefusesOverwriteAndInputCollision(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeGateCLIFixture(t, questionsPath, resultsPath, true)
	original, err := os.ReadFile(resultsPath)
	if err != nil {
		t.Fatal(err)
	}
	baseArgs := []string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
	}
	if err := cmdExportGateMetrics(append(append([]string(nil), baseArgs...), "-out", resultsPath)); err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("input collision error=%v", err)
	}
	after, err := os.ReadFile(resultsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatal("input collision modified the published result")
	}

	publishedPath := filepath.Join(dir, "published.json")
	if err := os.WriteFile(publishedPath, []byte("published\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdExportGateMetrics(append(append([]string(nil), baseArgs...), "-out", publishedPath)); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("overwrite error=%v", err)
	}
	published, err := os.ReadFile(publishedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(published) != "published\n" {
		t.Fatal("existing output was modified")
	}
}

func TestCmdExportGateMetricsSyntheticProvenance(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	outPath := filepath.Join(dir, "metrics.json")
	writeGateCLIFixture(t, questionsPath, resultsPath, true)
	args := []string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "negative-control", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
		"-out", outPath, "-synthetic",
	}
	if err := cmdExportGateMetrics(args); err == nil || !strings.Contains(err.Error(), "derived-from") {
		t.Fatalf("synthetic provenance error=%v", err)
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("failed export must not create output: %v", err)
	}

	args = append(args, "-derived-from", "baseline.metrics.json", "-mutation", "A4.Num=0")
	// Use a fresh output path because the first call correctly created nothing,
	// but this also proves a fully attributed synthetic export is accepted.
	if err := cmdExportGateMetrics(args); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var report gateexport.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if !report.RunMeta.Synthetic || report.RunMeta.DerivedFrom != "baseline.metrics.json" || report.RunMeta.Mutation != "A4.Num=0" {
		t.Fatalf("synthetic meta=%+v", report.RunMeta)
	}
}

func TestCmdExportGateMetricsRejectsMissingRunProvenance(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	outPath := filepath.Join(dir, "metrics.json")
	writeGateCLIFixture(t, questionsPath, resultsPath, false)
	err := cmdExportGateMetrics([]string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-config-hash", "cfg-hash",
		"-out", outPath,
	})
	if err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Fatalf("missing provenance error=%v", err)
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("failed export must not create output: %v", err)
	}
}

func TestCmdExportGateMetricsRequiresConfigProvenance(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	outPath := filepath.Join(dir, "metrics.json")
	writeGateCLIFixture(t, questionsPath, resultsPath, true)
	err := cmdExportGateMetrics([]string{
		"-results", resultsPath, "-questions", questionsPath,
		"-arm", "baseline-test", "-prompt-version", "gen-v2", "-out", outPath,
	})
	if err == nil || !strings.Contains(err.Error(), "-config") {
		t.Fatalf("missing config provenance error=%v", err)
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatalf("failed export must not create output: %v", err)
	}
}

func writeGateCLIFixture(t *testing.T, questionsPath, resultsPath string, withProvenance bool) {
	t.Helper()
	q := bench.Question{
		ID: "q1", Type: "basic", Question: "question", ExpectAction: "A0",
		ExpectRefs: []string{"github/doc.md"}, Judging: "machine", ProjectDomain: json.RawMessage(`"github"`),
	}
	writeGateCLIJSONL(t, questionsPath, []any{q})
	r := map[string]any{
		"qid": "q1", "action": "A0", "expect_action": "A0",
		"evidence_refs": []string{"github/doc.md#~0"}, "citations": []any{},
	}
	if withProvenance {
		r["run_id"] = "run-cli"
		r["run_at"] = "2026-12-02T13:00:00Z"
	}
	writeGateCLIJSONL(t, resultsPath, []any{r})
}

func writeGateCLIJSONL(t *testing.T, path string, values []any) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, value := range values {
		if err := enc.Encode(value); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
