package gateexport

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/feedback"
)

// ---- R2/R3: label-fixed denominators and honest N/A handling ----

// TestLabelFixedDenominatorsAcrossArms is the R2 regression: two arms of the
// same question set must expose the same label-fixed denominators, and the
// denominators must never be derived from the arm's rows.
func TestLabelFixedDenominatorsAcrossArms(t *testing.T) {
	questions := []bench.Question{
		testQuestion("q1", "A0", "basic", "github/doc.md"),
		testQuestion("q2", "A0", "basic", "github/doc2.md"),
		testQuestion("q3", "A3", "conflicting_info", "github/a.md", "github/b.md"),
	}
	withCitations := []bench.Result{
		{
			QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/doc.md#~0", Domain: "github", Resolve: "resolved"}},
			Judge:     &bench.JudgeOut{Correct: 1},
		},
		{
			QID: "q2", Action: "A0", EvidenceRefs: []string{"github/doc2.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/doc2.md#~0", Domain: "github", Resolve: "resolved"}},
			Judge:     &bench.JudgeOut{Correct: 1},
		},
		{
			QID: "q3", Action: "A3", EvidenceRefs: []string{"github/a.md#~0", "github/b.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/a.md#~0", Domain: "github", Resolve: "resolved"}},
			Judge:     &bench.JudgeOut{Correct: 1},
		},
	}
	// The second arm has no citations at all: the citation-derived metrics
	// cannot be measured, so they are N/A (0/0) and disclosed — they must not
	// be reported as "no violation found".
	withoutCitations := []bench.Result{
		{QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"}, Judge: &bench.JudgeOut{Correct: 1}},
		{QID: "q2", Action: "A0", EvidenceRefs: []string{"github/doc2.md#~0"}, Judge: &bench.JudgeOut{Correct: 1}},
		{QID: "q3", Action: "A3", EvidenceRefs: []string{"github/a.md#~0", "github/b.md#~0"}, Judge: &bench.JudgeOut{Correct: 1}},
	}

	measured, err := Export(withCitations, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	unmeasured, err := Export(withoutCitations, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}

	// The published label-fixed denominators are identical for both arms.
	if !reflect.DeepEqual(measured.ClassReport.LabelMetricDenominators, unmeasured.ClassReport.LabelMetricDenominators) {
		t.Fatalf("label-fixed denominators must not depend on the arm: measured=%v unmeasured=%v",
			measured.ClassReport.LabelMetricDenominators, unmeasured.ClassReport.LabelMetricDenominators)
	}
	want := map[string]int{
		"questions": 3, "gt": 3, "current_recall": 0, "machine_ok": 3,
		"a0": 2, "a3": 1, "a4": 0, "cross_talk": 3, "out_domain": 3,
		"noise": 3, "in_place_unused": 3,
	}
	if !reflect.DeepEqual(measured.ClassReport.LabelMetricDenominators, want) {
		t.Fatalf("label-fixed denominators=%v, want %v", measured.ClassReport.LabelMetricDenominators, want)
	}

	// The arm that records citations reports the label-fixed denominators.
	if measured.Metrics.CrossTalk.Den != 3 || measured.Metrics.InPlaceUnused.Den != 3 {
		t.Fatalf("the citation-derived denominators must be label-fixed: %+v", measured.Metrics)
	}
	// The arm without citations reports N/A=0/0 and discloses it.
	if unmeasured.Metrics.CrossTalk != (feedback.Metric{}) || unmeasured.Metrics.InPlaceUnused != (feedback.Metric{}) {
		t.Fatalf("an archive without citations must report N/A=0/0: %+v", unmeasured.Metrics)
	}
	if !unmeasured.ClassReport.CitationMetricsNA || unmeasured.ClassReport.CitationsRecorded {
		t.Fatalf("the N/A boundary must be disclosed: %+v", unmeasured.ClassReport)
	}
	// The metrics that do not need citations keep the same denominators.
	if unmeasured.Metrics.GT.Den != measured.Metrics.GT.Den ||
		unmeasured.Metrics.A0.Den != measured.Metrics.A0.Den ||
		unmeasured.Metrics.Noise.Den != measured.Metrics.Noise.Den {
		t.Fatalf("the denominators must not depend on the arm: %+v vs %+v", unmeasured.Metrics, measured.Metrics)
	}
}

// TestMachineOKIsNAWithoutJudgeData is the R3 regression: "no judge data" is
// not "0% correct" — the metric is N/A=0/0 and disclosed.
func TestMachineOKIsNAWithoutJudgeData(t *testing.T) {
	questions := []bench.Question{
		testQuestion("q1", "A0", "basic", "github/doc.md"),
		testQuestion("q2", "A0", "basic", "github/doc2.md"),
	}
	withoutJudge := []bench.Result{
		{
			QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/doc.md#~0", Domain: "github", Resolve: "resolved"}},
		},
		{
			QID: "q2", Action: "A0", EvidenceRefs: []string{"github/doc2.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/doc2.md#~0", Domain: "github", Resolve: "resolved"}},
		},
	}
	report, err := Export(withoutJudge, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.MachineOK != (feedback.Metric{}) {
		t.Fatalf("machine_ok=%+v, want N/A 0/0 when no judge data exists", report.Metrics.MachineOK)
	}
	if report.ClassReport.MachineJudgeRecorded {
		t.Fatalf("machine_judge_recorded must be false: %+v", report.ClassReport)
	}
	if report.ClassReport.LabelMetricDenominators["machine_ok"] != 2 {
		t.Fatalf("the label-fixed machine_ok denominator must still be published: %v",
			report.ClassReport.LabelMetricDenominators)
	}
	notes := strings.Join(report.ClassReport.ProvenanceNotes, "\n")
	if !strings.Contains(notes, "machine_ok") {
		t.Fatalf("the N/A boundary must be disclosed: %v", report.ClassReport.ProvenanceNotes)
	}

	// With judge data the metric is measured again.
	withJudge := []bench.Result{
		{
			QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/doc.md#~0", Domain: "github", Resolve: "resolved"}},
			Judge:     &bench.JudgeOut{Correct: 1},
		},
		{
			QID: "q2", Action: "A0", EvidenceRefs: []string{"github/doc2.md#~0"},
			Citations: []bench.Citation{{SourceRef: "github/doc2.md#~0", Domain: "github", Resolve: "resolved"}},
			Judge:     &bench.JudgeOut{Correct: 1},
		},
	}
	measured, err := Export(withJudge, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if measured.Metrics.MachineOK.Den != 2 || measured.Metrics.MachineOK.Num != 2 {
		t.Fatalf("machine_ok=%+v, want 2/2 with judge data", measured.Metrics.MachineOK)
	}
	if !measured.ClassReport.MachineJudgeRecorded || measured.ClassReport.MachineJudgeRows != 2 {
		t.Fatalf("the judge rows must be disclosed: %+v", measured.ClassReport)
	}
}

// TestInPlaceUnusedIgnoresRowsWithoutCitations is the R3 regression: a row
// without a citations field cannot prove that the ground truth was left
// unused, so it must not be counted as a violation (no over-reporting) — and
// it must be listed separately.
func TestInPlaceUnusedIgnoresRowsWithoutCitations(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeTestJSONL(t, questionsPath, []any{
		testQuestion("q1", "A0", "basic", "github/doc.md"),
		testQuestion("q2", "A0", "basic", "github/doc2.md"),
	})
	// q1 records citations (and cites the ground truth), q2 records none.
	writeTestJSONL(t, resultsPath, []any{
		map[string]any{
			"qid": "q1", "action": "A0", "run_id": "run", "run_at": "2026-12-02T12:00:00Z",
			"evidence_refs": []string{"github/doc.md#~0"},
			"citations": []any{
				map[string]any{"source_ref": "github/doc.md#~0", "domain": "github", "resolve": "resolved"},
			},
			"judge": map[string]any{"correct": 1},
		},
		map[string]any{
			"qid": "q2", "action": "A0", "run_id": "run", "run_at": "2026-12-02T12:00:00Z",
			"evidence_refs": []string{"github/doc2.md#~0"},
			"judge":         map[string]any{"correct": 1},
		},
	})
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.InPlaceUnused.Num != 0 {
		t.Fatalf("in_place_unused=%+v, want 0 (a row without citations is not a violation)",
			report.Metrics.InPlaceUnused)
	}
	if report.Metrics.InPlaceUnused.Den != 2 {
		t.Fatalf("in_place_unused denominator=%d, want the label-fixed 2", report.Metrics.InPlaceUnused.Den)
	}
	if report.ClassReport.InPlaceUnusedRowsWithoutCitations != 1 {
		t.Fatalf("the citation-less row must be listed separately: %+v", report.ClassReport)
	}
	if report.ClassReport.RowsWithoutCitations != 1 {
		t.Fatalf("the citation-less row must be counted: %+v", report.ClassReport)
	}
	if !report.ClassReport.CitationsRecorded || report.ClassReport.CitationMetricsNA {
		t.Fatalf("a mixed archive records citations: %+v", report.ClassReport)
	}
	// The citation-less row is also excluded from the cross-talk numerator.
	if report.Metrics.CrossTalk.Num != 0 {
		t.Fatalf("cross_talk=%+v, want 0 (no citation evidence)", report.Metrics.CrossTalk)
	}
	if report.ClassReport.CrossTalkRowsWithoutCitations != 1 {
		t.Fatalf("the cross-talk row must be listed separately: %+v", report.ClassReport)
	}
}

// TestCurrentRecallDenominatorIsLabelFixed is the R2 regression: the
// current-recall denominator comes from the label set only.
func TestCurrentRecallDenominatorIsLabelFixed(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeTestJSONL(t, questionsPath, []any{testQuestion("q1", "A0", "basic", "github/doc.md")})
	// The result row carries a current truth the label set does not have.
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "q1", "action": "A0", "run_id": "run", "run_at": "2026-12-02T12:00:00Z",
		"current_doc_refs": []string{"github/doc.md", "github/other.md"},
		"evidence_refs":    []string{"github/doc.md#~0"},
	}})
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.CurrentRecall != (feedback.Metric{}) {
		t.Fatalf("current_recall=%+v, want 0/0 (the label set has no current truth)",
			report.Metrics.CurrentRecall)
	}
	if report.ClassReport.CurrentRecallRowsIgnored != 1 {
		t.Fatalf("the ignored result-row truth must be disclosed: %+v", report.ClassReport)
	}
	if report.ClassReport.LabelMetricDenominators["current_recall"] != 0 {
		t.Fatalf("the label-fixed current_recall denominator must be published: %v",
			report.ClassReport.LabelMetricDenominators)
	}
}

// TestExportedFileSatisfiesGateContract checks that the exported document is
// accepted by the strict gate loader (R1) — the file IS the gate input.
func TestExportedFileSatisfiesGateContract(t *testing.T) {
	q := testQuestion("q1", "A0", "basic", "github/doc.md")
	r := bench.Result{
		QID: "q1", Action: "A0",
		EvidenceRefs: []string{"github/doc.md#~0"},
		Citations:    []bench.Citation{{SourceRef: "github/doc.md#~0", Domain: "github", Resolve: "resolved"}},
		Judge:        &bench.JudgeOut{Correct: 1},
	}
	report, err := Export([]bench.Result{r}, []bench.Question{q}, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := feedback.ParseGateMetrics(data)
	if err != nil {
		t.Fatalf("the exported file must be a valid gate input: %v", err)
	}
	if metrics != report.Metrics {
		t.Fatalf("the gate must read the exported numbers: %+v vs %+v", metrics, report.Metrics)
	}
	if report.SchemaVersion != feedback.GateMetricsSchemaV3 {
		t.Fatalf("schema_version=%q, want %q", report.SchemaVersion, feedback.GateMetricsSchemaV3)
	}
}
