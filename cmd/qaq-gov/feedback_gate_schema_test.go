package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
)

// ---- R1: the gate input contract is enforced end to end ----
//
// The gate must never read a stale or partial document as an all-zero arm:
// two all-zero arms compare equal, which is a **false pass**. Therefore a
// document without the explicit contract marker, without the metric fields or
// with an empty question set is rejected before the gate runs.

// writeGateMetricsDocument writes a gate-metrics document with an explicit
// schema marker.
func writeGateMetricsDocument(t *testing.T, path, schema string, metrics fb.Metrics) {
	t.Helper()
	document := map[string]any{
		"schema_version":  schema,
		"questions":       metrics.Questions,
		"gt":              metrics.GT,
		"current_recall":  metrics.CurrentRecall,
		"machine_ok":      metrics.MachineOK,
		"a0":              metrics.A0,
		"a3":              metrics.A3,
		"a4":              metrics.A4,
		"cross_talk":      metrics.CrossTalk,
		"out_domain":      metrics.OutDomain,
		"noise":           metrics.Noise,
		"in_place_unused": metrics.InPlaceUnused,
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeRawJSON writes an arbitrary JSON document.
func writeRawJSON(t *testing.T, path string, document any) {
	t.Helper()
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFeedbackGateRejectsStaleV1Metrics is the R1 regression: the published v1
// document (nested {run_meta,metrics,class_report}) must not pass the gate.
func TestFeedbackGateRejectsStaleV1Metrics(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	configPath := writeFeedbackCLIConfig(t, true)
	dir := t.TempDir()
	baselinePath := filepath.Join(dir, "baseline-v1.json")
	candidatePath := filepath.Join(dir, "candidate-v1.json")
	gatePath := filepath.Join(dir, "gate.json")

	// The v1 shape: the gate metrics are nested under "metrics", so the gate
	// used to read an all-zero arm and report a false pass.
	v1 := map[string]any{
		"run_meta": map[string]any{"run_id": "run-v1"},
		"metrics": map[string]any{
			"questions": 205, "gt": map[string]any{"num": 135, "den": 164},
			"a0": map[string]any{"num": 130, "den": 133},
		},
		"class_report": map[string]any{"schema_version": "qaq-gate-class-report-v1"},
	}
	writeRawJSON(t, baselinePath, v1)
	writeRawJSON(t, candidatePath, v1)

	_, err := captureGovStdout(t, func() error {
		return cmdFeedbackGate([]string{
			"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
			"-scope", scope, "-state-version", "2", "-actor", "alice", "-reason", "v1 must not pass",
			"-config", configPath, "-out", gatePath,
		})
	})
	if err == nil {
		t.Fatal("a v1 metrics document must be rejected by the gate")
	}
	if !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("the error must name the missing contract marker: %v", err)
	}
	if _, statErr := os.Stat(gatePath); statErr == nil {
		t.Fatal("a rejected gate run must not write a pass report")
	}
}

// TestFeedbackGateRejectsIncompleteMetrics is the R1 regression: a document
// with the marker but a missing metric field (or an empty question set) must
// be rejected instead of being read as zeros.
func TestFeedbackGateRejectsIncompleteMetrics(t *testing.T) {
	dbPath, scope := seedFeedbackCLIDB(t)
	configPath := writeFeedbackCLIConfig(t, true)
	dir := t.TempDir()
	metrics := feedbackCLIMetrics()

	cases := []struct {
		name     string
		document map[string]any
		want     string
	}{
		{
			name: "missing_metric_field",
			document: map[string]any{
				"schema_version": fb.GateMetricsSchemaV2,
				"questions":      10,
				"gt":             metrics.GT,
			},
			want: "missing field",
		},
		{
			name: "zero_questions",
			document: map[string]any{
				"schema_version":  fb.GateMetricsSchemaV2,
				"questions":       0,
				"gt":              metrics.GT,
				"current_recall":  metrics.CurrentRecall,
				"machine_ok":      metrics.MachineOK,
				"a0":              metrics.A0,
				"a3":              metrics.A3,
				"a4":              metrics.A4,
				"cross_talk":      metrics.CrossTalk,
				"out_domain":      metrics.OutDomain,
				"noise":           metrics.Noise,
				"in_place_unused": metrics.InPlaceUnused,
			},
			want: "questions",
		},
		{
			name: "all_zero_arm",
			document: map[string]any{
				"schema_version":  fb.GateMetricsSchemaV2,
				"questions":       10,
				"gt":              map[string]any{"num": 0, "den": 0},
				"current_recall":  map[string]any{"num": 0, "den": 0},
				"machine_ok":      map[string]any{"num": 0, "den": 0},
				"a0":              map[string]any{"num": 0, "den": 0},
				"a3":              map[string]any{"num": 0, "den": 0},
				"a4":              map[string]any{"num": 0, "den": 0},
				"cross_talk":      map[string]any{"num": 0, "den": 0},
				"out_domain":      map[string]any{"num": 0, "den": 0},
				"noise":           map[string]any{"num": 0, "den": 0},
				"in_place_unused": map[string]any{"num": 0, "den": 0},
			},
			want: "all-zero",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			baselinePath := filepath.Join(dir, "baseline-"+testCase.name+".json")
			candidatePath := filepath.Join(dir, "candidate-"+testCase.name+".json")
			gatePath := filepath.Join(dir, "gate-"+testCase.name+".json")
			writeRawJSON(t, baselinePath, testCase.document)
			writeRawJSON(t, candidatePath, testCase.document)
			_, err := captureGovStdout(t, func() error {
				return cmdFeedbackGate([]string{
					"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
					"-scope", scope, "-state-version", "2", "-actor", "alice", "-reason", testCase.name,
					"-config", configPath, "-out", gatePath,
				})
			})
			if err == nil {
				t.Fatalf("%s must be rejected by the gate", testCase.name)
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("%s: the error must mention %q: %v", testCase.name, testCase.want, err)
			}
			if _, statErr := os.Stat(gatePath); statErr == nil {
				t.Fatalf("%s: a rejected gate run must not write a report", testCase.name)
			}
		})
	}
}

// TestFeedbackGateAcceptsMarkedMetricsAndFailsDegraded is the R1 end-to-end
// contract: a marked (v2/v3) document passes, a degraded candidate fails and
// does not advance the shadow state.
func TestFeedbackGateAcceptsMarkedMetricsAndFailsDegraded(t *testing.T) {
	for _, schema := range fb.GateMetricsSchemas {
		t.Run(schema, func(t *testing.T) {
			dbPath, scope := seedFeedbackCLIDB(t)
			configPath := writeFeedbackCLIConfig(t, true)
			dir := t.TempDir()
			baselinePath := filepath.Join(dir, "baseline.json")
			candidatePath := filepath.Join(dir, "candidate.json")
			gatePath := filepath.Join(dir, "gate.json")
			metrics := feedbackCLIMetrics()
			writeGateMetricsDocument(t, baselinePath, schema, metrics)
			writeGateMetricsDocument(t, candidatePath, schema, metrics)

			if _, err := captureGovStdout(t, func() error {
				return cmdFeedbackGate([]string{
					"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
					"-scope", scope, "-state-version", "2", "-actor", "alice", "-reason", "marked metrics",
					"-config", configPath, "-out", gatePath,
				})
			}); err != nil {
				t.Fatalf("%s: a marked document must pass the gate: %v", schema, err)
			}
			data, err := os.ReadFile(gatePath)
			if err != nil {
				t.Fatal(err)
			}
			var gate feedbackGateReport
			if err := json.Unmarshal(data, &gate); err != nil {
				t.Fatal(err)
			}
			if gate.Verdict != fb.VerdictPass || !gate.ShadowValidated {
				t.Fatalf("%s: gate report wrong: %+v", schema, gate)
			}
			if gate.BaselineSchema != schema || gate.CandidateSchema != schema {
				t.Fatalf("%s: the gate must record the contract marker: %+v", schema, gate)
			}
			if gate.Baseline.Questions != metrics.Questions || gate.Baseline.A0.Num != metrics.A0.Num {
				t.Fatalf("%s: the gate must read the real numbers: %+v", schema, gate.Baseline)
			}

			// A degraded candidate fails and does not advance the shadow state.
			degraded := metrics
			degraded.A0.Num--
			writeGateMetricsDocument(t, candidatePath, schema, degraded)
			failPath := filepath.Join(dir, "gate-fail.json")
			if _, err := captureGovStdout(t, func() error {
				return cmdFeedbackGate([]string{
					"-db", dbPath, "-baseline", baselinePath, "-candidate", candidatePath,
					"-scope", scope, "-state-version", "3", "-actor", "alice", "-reason", "degraded",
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
				t.Fatalf("%s: a degraded candidate must fail without advancing the shadow: %+v", schema, failed)
			}
		})
	}
}
