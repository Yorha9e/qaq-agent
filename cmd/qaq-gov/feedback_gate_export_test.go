package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench/gateexport"
	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
)

// TestFeedbackGateReadsExportedMetricsEndToEnd is the F1 regression at the
// CLI level: the file produced by `qaq-bench export-gate-metrics` must be
// readable by `qaq-gov feedback-gate` as-is, with the real (non-zero)
// metrics. A wrapper object would silently produce an all-zero arm and a
// false "pass".
func TestFeedbackGateReadsExportedMetricsEndToEnd(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeGateExportFixture(t, questionsPath, resultsPath)

	report, err := gateexport.ExportFile(resultsPath, questionsPath, "", gateexport.RunMeta{
		PromptVersion: "gen-v2", ConfigHash: "cfg-hash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.Questions != 4 || report.Metrics.A0.Num != 2 || report.Metrics.GT.Num != 4 {
		t.Fatalf("exported metrics look wrong: %+v", report.Metrics)
	}
	baselinePath := filepath.Join(dir, "baseline.json")
	candidatePath := filepath.Join(dir, "candidate.json")
	writeGateExportJSON(t, baselinePath, report)
	writeGateExportJSON(t, candidatePath, report)

	// The gate loader must see the exported numbers, not zeros.
	loaded, err := loadFeedbackMetrics(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded != report.Metrics {
		t.Fatalf("gate loader read %+v, want %+v", loaded, report.Metrics)
	}

	dbPath, scope := seedFeedbackCLIDB(t)
	configPath := writeFeedbackCLIConfig(t, true)
	gatePath := filepath.Join(dir, "gate.json")
	if _, err := captureGovStdout(t, func() error {
		return cmdFeedbackGate([]string{
			"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
			"-scope", scope, "-state-version", "2", "-actor", "alice", "-reason", "export e2e",
			"-config", configPath, "-out", gatePath,
		})
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(gatePath)
	if err != nil {
		t.Fatal(err)
	}
	var gate feedbackGateReport
	if err := json.Unmarshal(data, &gate); err != nil {
		t.Fatal(err)
	}
	if gate.Verdict != fb.VerdictPass || !gate.ShadowValidated || gate.AppliedToRuntime {
		t.Fatalf("gate report wrong: %+v", gate)
	}
	if gate.Baseline != report.Metrics || gate.Candidate != report.Metrics {
		t.Fatalf("the gate must record the exported metrics: baseline=%+v candidate=%+v",
			gate.Baseline, gate.Candidate)
	}
	if gate.Baseline.A0.Num == 0 || gate.Baseline.Questions == 0 {
		t.Fatalf("the gate must not read an all-zero arm: %+v", gate.Baseline)
	}

	// A degraded candidate must fail (the gate really compares the numbers).
	degraded := report
	degraded.Metrics.A0.Num--
	writeGateExportJSON(t, candidatePath, degraded)
	failPath := filepath.Join(dir, "gate-fail.json")
	if _, err := captureGovStdout(t, func() error {
		return cmdFeedbackGate([]string{
			"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
			"-scope", scope, "-state-version", "3", "-actor", "alice", "-reason", "export e2e fail",
			"-config", configPath, "-out", failPath,
		})
	}); err != nil {
		t.Fatal(err)
	}
	failData, err := os.ReadFile(failPath)
	if err != nil {
		t.Fatal(err)
	}
	var failed feedbackGateReport
	if err := json.Unmarshal(failData, &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Verdict != fb.VerdictFail || failed.ShadowValidated || failed.StateVersion != 3 {
		t.Fatalf("a degraded candidate must fail without advancing the shadow: %+v", failed)
	}
}

func writeGateExportJSON(t *testing.T, path string, report gateexport.Report) {
	t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeGateExportFixture writes a mini 205-style question set and one
// (correct) result row per question.
func writeGateExportFixture(t *testing.T, questionsPath, resultsPath string) {
	t.Helper()
	questions := []map[string]any{
		{
			"id": "q1", "type": "basic", "question": "q1", "project_domain": "github",
			"expect_action": "A0", "expect_refs": []string{"github/doc1.md"}, "judging": "machine",
		},
		{
			"id": "q2", "type": "basic", "question": "q2", "project_domain": "github",
			"expect_action": "A0", "expect_refs": []string{"github/doc2.md"}, "judging": "machine",
		},
		{
			"id": "q3", "type": "conflicting_info", "question": "q3", "project_domain": "github",
			"expect_action": "A3", "expect_refs": []string{"github/doc3.md", "github/doc4.md"}, "judging": "machine",
		},
		{
			"id": "q4", "type": "info_not_found", "question": "q4", "project_domain": "github",
			"expect_action": "A4", "expect_refs": []string{"github/doc5.md"}, "judging": "machine",
		},
	}
	results := []map[string]any{
		{
			"qid": "q1", "action": "A0", "run_id": "run-export", "run_at": "2026-12-02T13:00:00Z",
			"evidence_refs": []string{"github/doc1.md#~0"},
			"citations":     []any{map[string]any{"source_ref": "github/doc1.md#~0", "domain": "github", "resolve": "resolved"}},
			"judge":         map[string]any{"correct": 1},
		},
		{
			"qid": "q2", "action": "A0", "run_id": "run-export", "run_at": "2026-12-02T13:00:00Z",
			"evidence_refs": []string{"github/doc2.md#~0"},
			"citations":     []any{map[string]any{"source_ref": "github/doc2.md#~0", "domain": "github", "resolve": "resolved"}},
			"judge":         map[string]any{"correct": 1},
		},
		{
			"qid": "q3", "action": "A3", "run_id": "run-export", "run_at": "2026-12-02T13:00:00Z",
			"evidence_refs": []string{"github/doc3.md#~0", "github/doc4.md#~0"},
			"citations": []any{
				map[string]any{"source_ref": "github/doc3.md#~0", "domain": "github", "resolve": "resolved"},
				map[string]any{"source_ref": "github/doc4.md#~0", "domain": "github", "resolve": "resolved"},
			},
			"judge": map[string]any{"correct": 1},
		},
		{
			"qid": "q4", "action": "A4", "run_id": "run-export", "run_at": "2026-12-02T13:00:00Z",
			"evidence_refs": []string{"github/doc5.md#~0"},
			"citations":     []any{map[string]any{"source_ref": "github/doc5.md#~0", "domain": "github", "resolve": "resolved"}},
			"judge":         map[string]any{"correct": 1},
		},
	}
	writeGateExportJSONL(t, questionsPath, questions)
	writeGateExportJSONL(t, resultsPath, results)
}

func writeGateExportJSONL(t *testing.T, path string, values []map[string]any) {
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
