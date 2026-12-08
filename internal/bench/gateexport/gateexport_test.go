package gateexport

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/feedback"
)

func testRunMeta() RunMeta {
	return RunMeta{
		RunID: "run-test", GeneratedAt: "2026-12-02T10:00:00Z", SourcePath: "results.jsonl",
		PromptVersion: "gen-v2", ConfigHash: "sha256:test", Arm: "test-arm",
	}
}

func testQuestion(id, action, typ string, refs ...string) bench.Question {
	return bench.Question{
		ID: id, Type: typ, Question: "question " + id, ExpectAction: action,
		ExpectRefs: refs, Judging: "machine", ProjectDomain: json.RawMessage(`"github"`),
	}
}

func TestActionMetricsAndConfusionMatrix(t *testing.T) {
	questions := []bench.Question{
		testQuestion("q1", "A0", "basic"),
		testQuestion("q2", "A0", "basic"),
		testQuestion("q3", "A3", "conflicting_info"),
		testQuestion("q4", "A3", "conflicting_info"),
		testQuestion("q5", "A3", "conflicting_info"),
		testQuestion("q6", "A4", "info_not_found"),
		testQuestion("q7", "A4", "info_not_found"),
		testQuestion("q8", "A1", "high_level"),
		testQuestion("q9", "A2", "behavior_attribution"),
		testQuestion("q10", "A2", "behavior_temporal"),
	}
	results := []bench.Result{
		{QID: "q1", Action: "A0"},
		{QID: "q2", Action: "A4", ExpectAction: "A4"}, // question truth must win
		{QID: "q3", Action: "A3", DoubleSided: true},
		{QID: "q4", Action: "A3", DoubleSided: false},
		{QID: "q5", Action: "A0", DoubleSided: true},
		{QID: "q6", Action: "A4"},
		{QID: "q7", Action: "A0"},
		{QID: "q8", Action: "A0"},
		{QID: "q9", Action: "A2", A2Subtype: "scope"},
		{QID: "q10", Action: "A2", A2Subtype: "scope"},
	}
	report, err := Export(results, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.Questions != 10 {
		t.Fatalf("questions=%d, want 10", report.Metrics.Questions)
	}
	want := map[string]feedback.Metric{
		"A0": {Num: 1, Den: 2},
		// F2: A3 is "expected A3 and predicted A3"; double_sided is NOT an
		// extra gate, it is quality evidence reported separately.
		"A3": {Num: 2, Den: 3},
		"A4": {Num: 1, Den: 2},
	}
	got := map[string]feedback.Metric{"A0": report.Metrics.A0, "A3": report.Metrics.A3, "A4": report.Metrics.A4}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("action metrics=%+v, want %+v", got, want)
	}
	cr := report.ClassReport
	if cr.ExpectActionMismatches != 1 {
		t.Fatalf("expect-action mismatches=%d, want 1", cr.ExpectActionMismatches)
	}
	if !cr.DiagonalMatchesMetrics {
		t.Fatal("quality confusion matrix diagonal must equal Metrics Num")
	}
	if cr.ConfusionMatrix[0][0] != report.Metrics.A0.Num ||
		cr.ConfusionMatrix[3][3] != report.Metrics.A3.Num ||
		cr.ConfusionMatrix[4][4] != report.Metrics.A4.Num {
		t.Fatalf("diagonal mismatch: matrix=%v metrics=%+v", cr.ConfusionMatrix, report.Metrics)
	}
	// The raw action matrix keeps the same A3 diagonal; both matrices are
	// published with their own per-class precision/recall (F10).
	if cr.ActionConfusionMatrix[3][3] != 2 {
		t.Fatalf("raw A3 diagonal=%d, want 2", cr.ActionConfusionMatrix[3][3])
	}
	if len(cr.ActionClasses) != len(cr.Classes) {
		t.Fatalf("action classes=%d, want %d", len(cr.ActionClasses), len(cr.Classes))
	}
	if cr.Classes[3].TruePositives != 2 || cr.ActionClasses[3].TruePositives != 2 {
		t.Fatalf("A3 class counts quality=%+v action=%+v", cr.Classes[3], cr.ActionClasses[3])
	}
	// The wrong A2 subtype lands in OTHER in the quality matrix but stays A2 in
	// the raw action matrix.
	if cr.ConfusionMatrix[2][5] != 1 {
		t.Fatalf("wrong A2 subtype must land in OTHER: %v", cr.ConfusionMatrix)
	}
	if cr.ActionConfusionMatrix[2][2] != 2 {
		t.Fatalf("raw A2 column must keep both rows: %v", cr.ActionConfusionMatrix)
	}
	if cr.ConfusionMatrix[1][1] != 1 {
		t.Fatalf("high_level A0 should be an acceptable A1 in the quality matrix: %v", cr.ConfusionMatrix)
	}
	classes := cr.Classes
	if classes[0].TruePositives != 1 || classes[0].FalsePositives != 2 || classes[0].Support != 2 {
		t.Fatalf("A0 class counts=%+v", classes[0])
	}
	if classes[3].TruePositives != 2 || classes[3].Support != 3 || classes[3].Predicted != 2 {
		t.Fatalf("A3 class counts=%+v", classes[3])
	}
	if classes[2].TruePositives != 1 || classes[2].Support != 2 {
		t.Fatalf("A2 class counts=%+v", classes[2])
	}
	// Double-sided quality is reported separately from the gate metric.
	ds := cr.DoubleSided
	if ds.ExpectedA3 != 3 || ds.RowsPresent != 3 || ds.PredictedA3 != 2 {
		t.Fatalf("double-sided report=%+v", ds)
	}
	if ds.ArchivedConfirmed != 2 {
		t.Fatalf("double-sided archived confirmed=%d, want 2", ds.ArchivedConfirmed)
	}
}

// TestExportedFileIsGateInput is the F1 regression: the exported document must
// deserialize straight into feedback.Metrics (top-level fields), otherwise the
// gate reads all-zero metrics and reports a false pass.
func TestExportedFileIsGateInput(t *testing.T) {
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
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"questions", "gt", "current_recall", "machine_ok", "a0", "a3", "a4",
		"cross_talk", "out_domain", "noise", "in_place_unused", "run_meta", "class_report"} {
		if _, ok := top[key]; !ok {
			t.Fatalf("exported file must expose top-level %q: %s", key, data)
		}
	}
	if _, ok := top["metrics"]; ok {
		t.Fatalf("exported file must NOT nest the gate metrics under \"metrics\": %s", data)
	}
	var metrics feedback.Metrics
	if err := json.Unmarshal(data, &metrics); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(metrics, report.Metrics) {
		t.Fatalf("gate input=%+v, want %+v", metrics, report.Metrics)
	}
	if metrics.Questions != 1 || metrics.A0.Num != 1 || metrics.A0.Den != 1 || metrics.GT.Num != 1 {
		t.Fatalf("gate input must carry the real (non-zero) metrics: %+v", metrics)
	}
}

// TestLabelFixedDenominators is the F3 regression: denominators come from the
// labels, so a missing row fails the question instead of shrinking the
// denominator, and two arms share the same denominators.
func TestLabelFixedDenominators(t *testing.T) {
	questions := []bench.Question{
		testQuestion("q1", "A0", "basic", "github/doc.md"),
		testQuestion("q2", "A0", "basic", "github/doc2.md"),
		testQuestion("q3", "A3", "conflicting_info", "github/a.md", "github/b.md"),
	}
	full := []bench.Result{
		{QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"}},
		{QID: "q2", Action: "A0", EvidenceRefs: []string{"github/doc2.md#~0"}},
		{QID: "q3", Action: "A3", EvidenceRefs: []string{"github/a.md#~0", "github/b.md#~0"}},
	}
	partial := []bench.Result{
		{QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"}},
		// q2 has no row at all and q3 failed at runtime.
		{QID: "q3", Action: "A3", Error: "generation failed"},
	}
	fullReport, err := Export(full, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	partialReport, err := Export(partial, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if fullReport.Metrics.A0.Den != 2 || partialReport.Metrics.A0.Den != 2 {
		t.Fatalf("A0 denominators must be label-fixed: full=%+v partial=%+v",
			fullReport.Metrics.A0, partialReport.Metrics.A0)
	}
	if fullReport.Metrics.A3.Den != 1 || partialReport.Metrics.A3.Den != 1 {
		t.Fatalf("A3 denominators must be label-fixed: full=%+v partial=%+v",
			fullReport.Metrics.A3, partialReport.Metrics.A3)
	}
	if fullReport.Metrics.Questions != 3 || partialReport.Metrics.Questions != 3 {
		t.Fatalf("question counts must be label-fixed: full=%d partial=%d",
			fullReport.Metrics.Questions, partialReport.Metrics.Questions)
	}
	if partialReport.Metrics.A0.Num != 1 {
		t.Fatalf("a missing row must fail the question, not vanish: %+v", partialReport.Metrics.A0)
	}
	if partialReport.Metrics.A3.Num != 0 {
		t.Fatalf("a failed row must fail the question: %+v", partialReport.Metrics.A3)
	}
	if partialReport.Metrics.GT.Den != fullReport.Metrics.GT.Den {
		t.Fatalf("GT denominators must be label-fixed: full=%+v partial=%+v",
			fullReport.Metrics.GT, partialReport.Metrics.GT)
	}
	if partialReport.ClassReport.RowsMissing != 1 || partialReport.ClassReport.RowsErrored != 1 {
		t.Fatalf("missing/errored row accounting=%+v", partialReport.ClassReport)
	}
	// Guardrail metrics count an unverifiable question as a violation
	// (fail-closed) instead of quietly shrinking.
	if partialReport.Metrics.Noise.Num <= fullReport.Metrics.Noise.Num {
		t.Fatalf("fail-closed noise: full=%+v partial=%+v",
			fullReport.Metrics.Noise, partialReport.Metrics.Noise)
	}
}

// TestGovBenchDomainPrefixIsNotAProjectDomain is the F4 regression: a corpus
// that stores every document under "docs/" must not turn that prefix into a
// project domain; without domain metadata the metric is N/A (0/0).
func TestGovBenchDomainPrefixIsNotAProjectDomain(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	questionWire := map[string]any{
		"id": "Q1", "type": "current", "question": "q", "project_domain": "golang-im",
		"expect_action": "A0", "expect_refs": []string{"docs/FINAL.md"}, "judging": "machine",
	}
	writeTestJSONL(t, questionsPath, []any{questionWire})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"id": "Q1", "action": "A0", "run_id": "gov-run", "run_at": "2026-12-02T12:00:00Z",
		"evidence_refs": []string{"docs/FINAL.md#~0", "docs/OTHER.md#~0"},
	}})
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.OutDomain != (feedback.Metric{}) {
		t.Fatalf("out_domain=%+v, want N/A 0/0 (docs/ is not a project domain)", report.Metrics.OutDomain)
	}
	if report.ClassReport.DomainPrefixedLayout {
		t.Fatal("a docs/-only corpus must not be reported as domain-prefixed")
	}
	if report.Metrics.CrossTalk != (feedback.Metric{}) {
		t.Fatalf("cross_talk=%+v, want N/A 0/0 (no citations recorded)", report.Metrics.CrossTalk)
	}
	if report.Metrics.InPlaceUnused != (feedback.Metric{}) {
		t.Fatalf("in_place_unused=%+v, want N/A 0/0 (no citations recorded)", report.Metrics.InPlaceUnused)
	}
	if report.ClassReport.CitationsRecorded {
		t.Fatal("citations_recorded must be false when no row records citations")
	}
	// The 205-style corpus (domain-prefixed) keeps the metric alive.
	prefixed := testQuestion("q1", "A0", "basic", "github/doc.md")
	prefixedReport, err := Export(
		[]bench.Result{{QID: "q1", Action: "A0", EvidenceRefs: []string{"jira/other.md#~0"}}},
		[]bench.Question{prefixed}, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if prefixedReport.Metrics.OutDomain.Den != 1 || prefixedReport.Metrics.OutDomain.Num != 0 {
		t.Fatalf("domain-prefixed corpus must keep an applicable denominator: %+v", prefixedReport.Metrics.OutDomain)
	}
	if !prefixedReport.ClassReport.DomainPrefixedLayout {
		t.Fatal("a domain-prefixed corpus must be reported as domain-prefixed")
	}
}

// TestInPlaceUnusedNAWithoutCitations is the F5 regression.
func TestInPlaceUnusedNAWithoutCitations(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeTestJSONL(t, questionsPath, []any{testQuestion("q1", "A0", "basic", "github/doc.md")})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "q1", "action": "A0", "run_id": "run", "run_at": "2026-12-02T12:00:00Z",
		"evidence_refs": []string{"github/doc.md#~0"},
	}})
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.InPlaceUnused != (feedback.Metric{}) {
		t.Fatalf("in_place_unused=%+v, want N/A 0/0", report.Metrics.InPlaceUnused)
	}
	definitions := report.ClassReport.Definitions["in_place_unused"]
	if !strings.Contains(definitions, "N/A=0/0") {
		t.Fatalf("the N/A boundary must be disclosed: %q", definitions)
	}
}

// TestNoiseQuestionLevelDenominator is the F8 regression.
func TestNoiseQuestionLevelDenominator(t *testing.T) {
	questions := []bench.Question{
		testQuestion("q1", "A0", "basic", "github/doc.md"),
		testQuestion("q2", "A0", "basic", "github/doc2.md"),
		testQuestion("q3", "A0", "high_level"),
	}
	results := []bench.Result{
		{QID: "q1", Action: "A0", EvidenceRefs: []string{"github/doc.md#~0"}},
		{QID: "q2", Action: "A0", EvidenceRefs: []string{"jira/noise.md#~0"}},
		{QID: "q3", Action: "A0", EvidenceRefs: []string{"jira/noise.md#~0"}},
	}
	report, err := Export(results, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.Noise.Den != 3 {
		t.Fatalf("noise denominator=%d, want the question-set size 3", report.Metrics.Noise.Den)
	}
	// q2 carries non-GT evidence; q3 has no ground truth at all so its evidence
	// cannot be certified (counted and disclosed separately).
	if report.Metrics.Noise.Num != 2 {
		t.Fatalf("noise numerator=%d, want 2", report.Metrics.Noise.Num)
	}
	if report.ClassReport.NoiseQuestionsWithoutExpectRefs != 1 {
		t.Fatalf("questions without expect_refs must be disclosed: %+v", report.ClassReport)
	}
}

func TestGTFamilyAndStrictMatching(t *testing.T) {
	q := testQuestion("q1", "A0", "basic", "alias/plan.md#sec~0")
	r := bench.Result{
		QID: "q1", Action: "A0",
		EvidenceRefs: []string{"canonical/plan.md#other~1"},
		Citations:    []bench.Citation{{SourceRef: "canonical/plan.md#other~1", Domain: "github", Resolve: "resolved"}},
	}
	family := bench.Family{"alias/plan.md": "canonical/plan.md", "canonical/plan.md": "canonical/plan.md"}
	withFamily, err := Export([]bench.Result{r}, []bench.Question{q}, Options{RunMeta: testRunMeta(), Family: family})
	if err != nil {
		t.Fatal(err)
	}
	if withFamily.Metrics.GT != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("family GT=%+v, want 1/1", withFamily.Metrics.GT)
	}
	if withFamily.Metrics.Noise != (feedback.Metric{Num: 0, Den: 1}) {
		t.Fatalf("family noise=%+v, want 0/1", withFamily.Metrics.Noise)
	}
	if withFamily.Metrics.InPlaceUnused != (feedback.Metric{Num: 0, Den: 1}) {
		t.Fatalf("family in-place-unused=%+v, want 0/1", withFamily.Metrics.InPlaceUnused)
	}

	strict, err := Export([]bench.Result{r}, []bench.Question{q}, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if strict.Metrics.GT != (feedback.Metric{Num: 0, Den: 1}) {
		t.Fatalf("strict GT=%+v, want 0/1", strict.Metrics.GT)
	}
	if strict.Metrics.Noise != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("strict noise=%+v, want 1/1", strict.Metrics.Noise)
	}
	// The denominator is label-fixed: the GT is not in the evidence, so the
	// question is not an "unused in place" case, but the denominator stays.
	if strict.Metrics.InPlaceUnused != (feedback.Metric{Num: 0, Den: 1}) {
		t.Fatalf("strict in-place-unused=%+v, want 0/1", strict.Metrics.InPlaceUnused)
	}

	cases := []struct {
		name, expect, evidence string
		want                   bool
	}{
		{"named-anchor-across-chunks", "docs/a.md#sec~0", "docs/a.md#sec~1", true},
		{"anonymous-chunks-distinct", "docs/a.md#~2", "docs/a.md#~5", false},
		{"doc-level", "docs/a.md", "docs/a.md#anything~9", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report, err := Export(
				[]bench.Result{{QID: "q1", Action: "A0", EvidenceRefs: []string{tc.evidence}}},
				[]bench.Question{testQuestion("q1", "A0", "basic", tc.expect)},
				Options{RunMeta: testRunMeta()},
			)
			if err != nil {
				t.Fatal(err)
			}
			if (report.Metrics.GT.Num == 1) != tc.want {
				t.Fatalf("GT=%+v, want hit=%v", report.Metrics.GT, tc.want)
			}
		})
	}
}

func TestSyntheticProvenance(t *testing.T) {
	q := testQuestion("q1", "A0", "basic")
	results := []bench.Result{{QID: "q1", Action: "A0"}}
	cases := []struct {
		name   string
		mutate func(*RunMeta)
	}{
		{"missing-run-id", func(m *RunMeta) { m.RunID = "" }},
		{"missing-generated-at", func(m *RunMeta) { m.GeneratedAt = "" }},
		{"missing-source", func(m *RunMeta) { m.SourcePath = "" }},
		{"missing-prompt", func(m *RunMeta) { m.PromptVersion = "" }},
		{"missing-config", func(m *RunMeta) { m.ConfigHash = "" }},
		{"bad-timestamp", func(m *RunMeta) { m.GeneratedAt = "yesterday" }},
		{"synthetic-missing-both", func(m *RunMeta) { m.Synthetic = true }},
		{"synthetic-missing-mutation", func(m *RunMeta) { m.Synthetic = true; m.DerivedFrom = "base.json" }},
		{"synthetic-missing-derived", func(m *RunMeta) { m.Synthetic = true; m.Mutation = "degrade A4" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := testRunMeta()
			tc.mutate(&meta)
			if _, err := Export(results, []bench.Question{q}, Options{RunMeta: meta}); err == nil {
				t.Fatal("expected provenance rejection")
			}
		})
	}
	meta := testRunMeta()
	meta.Synthetic = true
	meta.DerivedFrom = "baseline.metrics.json"
	meta.Mutation = "A4.Num=0 negative control"
	if _, err := Export(results, []bench.Question{q}, Options{RunMeta: meta}); err != nil {
		t.Fatalf("valid synthetic provenance rejected: %v", err)
	}
}

// TestRunMetaProvenance covers F6/F7: the export pins the question set, the
// family mapping and the configuration, and states that the config hash is
// the CURRENT configuration rather than the archived run's own config.
func TestRunMetaProvenance(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	configPath := filepath.Join(dir, "config.toml")
	familyPath := filepath.Join(dir, "family.db")
	writeTestJSONL(t, questionsPath, []any{testQuestion("q1", "A0", "basic", "alias/plan.md")})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "q1", "action": "A0", "run_id": "run-prov", "run_at": "2026-12-02T12:00:00Z",
		"evidence_refs": []string{"canonical/plan.md#~0"},
	}})
	if err := os.WriteFile(configPath, []byte("[bench]\nprompt = \"gen-v2\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFamilyDB(t, familyPath)

	report, err := ExportFile(resultsPath, questionsPath, familyPath, RunMeta{
		PromptVersion: "gen-v2", ConfigPath: configPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := report.RunMeta
	if meta.QuestionsPath != questionsPath || meta.QuestionsHash == "" {
		t.Fatalf("questions provenance=%+v", meta)
	}
	if meta.FamilyDBPath != familyPath || meta.FamilyDBHash == "" {
		t.Fatalf("family-db provenance=%+v", meta)
	}
	if meta.ConfigPath != configPath || meta.ConfigHash == "" {
		t.Fatalf("config provenance=%+v", meta)
	}
	if meta.ConfigHashBasis != ConfigHashBasisCurrent {
		t.Fatalf("config_hash_basis=%q, want %q", meta.ConfigHashBasis, ConfigHashBasisCurrent)
	}
	notes := strings.Join(report.ClassReport.ProvenanceNotes, "\n")
	if !strings.Contains(notes, "当前") {
		t.Fatalf("the current-config basis must be disclosed: %q", notes)
	}
	// The computed hash must match the file on disk.
	hash, err := fileSHA256(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ConfigHash != hash {
		t.Fatalf("config hash=%q, want %q", meta.ConfigHash, hash)
	}
	// A conflicting explicit hash must be rejected.
	if _, err := ExportFile(resultsPath, questionsPath, familyPath, RunMeta{
		PromptVersion: "gen-v2", ConfigPath: configPath, ConfigHash: "deadbeef",
	}); err == nil {
		t.Fatal("a config hash that contradicts the config file must be rejected")
	}
	// Without a config file the basis is an unverified explicit string.
	explicit, err := ExportFile(resultsPath, questionsPath, "", RunMeta{
		PromptVersion: "gen-v2", ConfigHash: "cfg",
	})
	if err != nil {
		t.Fatal(err)
	}
	if explicit.RunMeta.ConfigHashBasis != ConfigHashBasisExplicit {
		t.Fatalf("config_hash_basis=%q, want %q", explicit.RunMeta.ConfigHashBasis, ConfigHashBasisExplicit)
	}
	if explicit.RunMeta.FamilyDBPath != "" || explicit.RunMeta.FamilyDBHash != "" {
		t.Fatalf("no family db must be recorded: %+v", explicit.RunMeta)
	}
}

func TestDroppedRowsCounted(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	writeTestJSONL(t, questionsPath, []any{testQuestion("q1", "A0", "basic")})
	lines := []string{
		`{"qid":"q1","action":"A0","expect_action":"A0","evidence_refs":[],"citations":[]}`,
		`{not-json`,
		`{"qid":"unknown","action":"A0"}`,
		`{"qid":"q1","action":"A4"}`,
		`{"action":"A0"}`,
	}
	if err := os.WriteFile(resultsPath, []byte(strings.Join(lines, "\n")+"\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sidecar := map[string]any{"run_id": "run-sidecar", "started_at": "2026-12-02T11:00:00Z"}
	if err := os.WriteFile(resultsPath+".meta.json", mustJSON(t, sidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	cr := report.ClassReport
	if cr.RowsRead != 5 || cr.RowsUsed != 1 || cr.RowsDropped != 4 {
		t.Fatalf("rows read/used/dropped=%d/%d/%d, want 5/1/4", cr.RowsRead, cr.RowsUsed, cr.RowsDropped)
	}
	wantReasons := map[string]int{"invalid_json": 1, "unknown_qid": 1, "duplicate_qid": 1, "missing_qid": 1}
	if !reflect.DeepEqual(cr.DropReasons, wantReasons) {
		t.Fatalf("drop reasons=%v, want %v", cr.DropReasons, wantReasons)
	}
	wantLines := []DroppedRow{{Line: 2, Reason: "invalid_json"}, {Line: 3, Reason: "unknown_qid"}, {Line: 4, Reason: "duplicate_qid"}, {Line: 5, Reason: "missing_qid"}}
	if !reflect.DeepEqual(cr.DroppedRows, wantLines) {
		t.Fatalf("dropped rows=%+v, want %+v", cr.DroppedRows, wantLines)
	}
	if report.RunMeta.RunID != "run-sidecar" || report.RunMeta.GeneratedAt != "2026-12-02T11:00:00Z" {
		t.Fatalf("sidecar provenance not used: %+v", report.RunMeta)
	}
}

func TestCurrentRecallGovAnd205(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	q := testQuestion("Q1", "A0", "current", "docs/current.md")
	q.ProjectDomain = json.RawMessage(`"golang-im"`)
	questionWire := map[string]any{
		"id": q.ID, "type": q.Type, "question": q.Question, "project_domain": "golang-im",
		"expect_action": q.ExpectAction, "expect_refs": q.ExpectRefs, "judging": "machine",
		"gov": map[string]any{"current_doc_refs": []string{"docs/current.md", "docs/current2.md"}},
	}
	writeTestJSONL(t, questionsPath, []any{questionWire})
	result := map[string]any{
		"id": "Q1", "action": "A0", "run_id": "gov-run", "run_at": "2026-12-02T12:00:00Z",
		"evidence_refs": []string{"docs/current.md#sec~0", "docs/other.md#~0"},
	}
	writeTestJSONL(t, resultsPath, []any{result})
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.CurrentRecall != (feedback.Metric{Num: 1, Den: 2}) {
		t.Fatalf("gov current recall=%+v, want ref-micro 1/2", report.Metrics.CurrentRecall)
	}
	if report.Metrics.GT != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("gov GT=%+v, want 1/1", report.Metrics.GT)
	}

	// A 205-style question has no gov/current truth and must stay 0/0.
	writeTestJSONL(t, questionsPath, []any{testQuestion("Q1", "A0", "basic", "docs/current.md")})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "Q1", "action": "A0", "run_id": "run-205", "run_at": "2026-12-02T12:00:00Z",
		"evidence_refs": []string{"docs/current.md#sec~0"},
	}})
	report, err = ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.CurrentRecall != (feedback.Metric{}) {
		t.Fatalf("205 current recall=%+v, want 0/0", report.Metrics.CurrentRecall)
	}

	// R2: the current-recall truth comes from the label set only. A result row
	// that carries current_doc_refs must NOT enlarge the denominator (the
	// denominator has to stay label-fixed, otherwise two arms of the same
	// question set are not comparable).
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "Q1", "action": "A0", "run_id": "run-205", "run_at": "2026-12-02T12:00:00Z",
		"current_doc_refs": []string{"docs/current.md", "docs/current.md", "docs/missing.md"},
		"evidence_refs":    []string{"docs/current.md#sec~0"},
	}})
	report, err = ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.CurrentRecall != (feedback.Metric{}) {
		t.Fatalf("current recall=%+v, want 0/0 (the truth must come from the labels only)", report.Metrics.CurrentRecall)
	}
	if report.ClassReport.CurrentRecallSource != "none" {
		t.Fatalf("current recall source=%q, want none (no label truth)", report.ClassReport.CurrentRecallSource)
	}
	if report.ClassReport.CurrentRecallRowsIgnored != 1 {
		t.Fatalf("ignored result-row truth must be disclosed: %+v", report.ClassReport)
	}
}

func TestBenchSummaryMetricsAndInPlaceUnused(t *testing.T) {
	q := testQuestion("q1", "A0", "basic", "github/doc.md")
	r := bench.Result{
		QID: "q1", Action: "A0",
		Citations:    []bench.Citation{{SourceRef: "other/noise.md#~0", Domain: "other", Resolve: "resolved"}},
		EvidenceRefs: []string{"github/doc.md#~0", "other/noise.md#~0"},
		Judge:        &bench.JudgeOut{Correct: 1},
	}
	report, err := Export([]bench.Result{r}, []bench.Question{q}, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.MachineOK != (feedback.Metric{Num: 0, Den: 1}) {
		t.Fatalf("machine_ok=%+v, want 0/1", report.Metrics.MachineOK)
	}
	if report.Metrics.CrossTalk != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("cross_talk=%+v, want 1/1", report.Metrics.CrossTalk)
	}
	// Out-domain is question level with a label-fixed denominator; "other/" is
	// not a declared project domain of this question set, so it is not
	// countable as an out-of-domain document.
	if report.Metrics.OutDomain != (feedback.Metric{Num: 0, Den: 1}) {
		t.Fatalf("out_domain=%+v, want 0/1", report.Metrics.OutDomain)
	}
	if report.Metrics.GT != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("gt=%+v, want 1/1", report.Metrics.GT)
	}
	if report.Metrics.Noise != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("noise=%+v, want 1/1 (question level)", report.Metrics.Noise)
	}
	if report.Metrics.InPlaceUnused != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("in_place_unused=%+v, want 1/1", report.Metrics.InPlaceUnused)
	}
}

func TestRuntimeErrorsRemainERR(t *testing.T) {
	questions := []bench.Question{testQuestion("q1", "A0", "basic"), testQuestion("q2", "A0", "basic")}
	results := []bench.Result{
		{QID: "q1", Action: "A0"},
		{QID: "q2", Action: "A0", Error: "generation failed"},
	}
	report, err := Export(results, questions, Options{RunMeta: testRunMeta()})
	if err != nil {
		t.Fatal(err)
	}
	if report.Metrics.A0 != (feedback.Metric{Num: 1, Den: 2}) {
		t.Fatalf("A0=%+v, want 1/2; runtime failures must not inflate accuracy", report.Metrics.A0)
	}
	if report.ClassReport.RuntimeErrorRows != 1 || report.ClassReport.RowsDropped != 0 {
		t.Fatalf("runtime error accounting=%+v", report.ClassReport)
	}
	if report.ClassReport.ActualClassCounts["ERR"] != 1 {
		t.Fatalf("actual class counts=%v", report.ClassReport.ActualClassCounts)
	}
}

// TestDoubleSidedRecomputedOrLabelled covers F9: the double-sided flag is
// recomputed offline when the row supports it, otherwise the archived value is
// used and labelled.
func TestDoubleSidedRecomputedOrLabelled(t *testing.T) {
	dir := t.TempDir()
	questionsPath := filepath.Join(dir, "questions.jsonl")
	resultsPath := filepath.Join(dir, "results.jsonl")
	questionWire := map[string]any{
		"id": "q1", "type": "conflicting_info", "question": "q", "project_domain": "github",
		"expect_action": "A3", "expect_refs": []string{"github/a.md", "github/b.md"},
		"answer_facts": []string{"alpha fact 10", "beta fact 20"}, "judging": "machine",
	}
	writeTestJSONL(t, questionsPath, []any{questionWire})
	writeTestJSONL(t, resultsPath, []any{map[string]any{
		"qid": "q1", "action": "A3", "run_id": "run-ds", "run_at": "2026-12-02T12:00:00Z",
		"double_sided": false, "answer": "alpha fact 10 and beta fact 20",
		"evidence_refs": []string{"github/a.md#~0", "github/b.md#~0"},
		"citations": []any{
			map[string]any{"source_ref": "github/a.md#~0", "domain": "github", "resolve": "resolved"},
			map[string]any{"source_ref": "github/b.md#~0", "domain": "github", "resolve": "resolved"},
		},
	}})
	report, err := ExportFile(resultsPath, questionsPath, "", RunMeta{PromptVersion: "gen-v2", ConfigHash: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	ds := report.ClassReport.DoubleSided
	if ds.ExpectedA3 != 1 || ds.RowsPresent != 1 || ds.PredictedA3 != 1 {
		t.Fatalf("double-sided report=%+v", ds)
	}
	if ds.Source != "recomputed" {
		t.Fatalf("double-sided source=%q, want recomputed", ds.Source)
	}
	if ds.RecomputedRows != 1 || ds.ArchivedOnlyRows != 0 {
		t.Fatalf("double-sided sources=%+v", ds)
	}
	if ds.ArchivedVsRecomputedMismatch != 1 {
		t.Fatalf("the archived/recomputed mismatch must be counted: %+v", ds)
	}
	// The gate metric itself only counts "expected A3 and predicted A3".
	if report.Metrics.A3 != (feedback.Metric{Num: 1, Den: 1}) {
		t.Fatalf("A3=%+v, want 1/1 (no double-sided gate)", report.Metrics.A3)
	}
}

func writeTestJSONL(t *testing.T, path string, values []any) {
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

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// writeFamilyDB creates a minimal bench.db-shaped SQLite file with one alias
// relation so the family mapping (and its hash) can be exercised offline.
func writeFamilyDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE entries (id TEXT, path TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE relations (from_id TEXT, to_id TEXT, relation TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO entries (id, path) VALUES ('e1','alias/plan.md'), ('e2','canonical/plan.md')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO relations (from_id, to_id, relation) VALUES ('e1','e2','alias')`); err != nil {
		t.Fatal(err)
	}
}
