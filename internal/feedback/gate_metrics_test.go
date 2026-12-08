package feedback

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// gateMetricsDocumentJSON builds a valid gate-metrics document.
func gateMetricsDocumentJSON(t *testing.T, schema string) []byte {
	t.Helper()
	document := map[string]any{
		"schema_version":  schema,
		"questions":       10,
		"gt":              map[string]any{"num": 8, "den": 10},
		"current_recall":  map[string]any{"num": 4, "den": 5},
		"machine_ok":      map[string]any{"num": 7, "den": 10},
		"a0":              map[string]any{"num": 6, "den": 6},
		"a3":              map[string]any{"num": 1, "den": 2},
		"a4":              map[string]any{"num": 1, "den": 2},
		"cross_talk":      map[string]any{"num": 1, "den": 10},
		"out_domain":      map[string]any{"num": 2, "den": 10},
		"noise":           map[string]any{"num": 3, "den": 10},
		"in_place_unused": map[string]any{"num": 0, "den": 10},
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestParseGateMetricsAcceptsKnownSchemas is the R1 contract: a gate-metrics
// document with a known schema marker is accepted and read with its numbers.
func TestParseGateMetricsAcceptsKnownSchemas(t *testing.T) {
	for _, schema := range GateMetricsSchemas {
		metrics, err := ParseGateMetrics(gateMetricsDocumentJSON(t, schema))
		if err != nil {
			t.Fatalf("schema %q must be accepted: %v", schema, err)
		}
		if metrics.Questions != 10 || metrics.GT.Num != 8 || metrics.GT.Den != 10 {
			t.Fatalf("schema %q: metrics=%+v", schema, metrics)
		}
	}
}

// TestParseGateMetricsRejectsUnmarkedDocument is the R1 regression: a document
// without the contract marker (for example the stale v1 wrapper
// {run_meta,metrics,class_report}) must be rejected instead of being read as
// an all-zero arm.
func TestParseGateMetricsRejectsUnmarkedDocument(t *testing.T) {
	legacy := []byte(`{"run_meta":{"run_id":"r"},"metrics":{"questions":205,"gt":{"num":135,"den":164}},` +
		`"class_report":{"schema_version":"qaq-gate-class-report-v1"}}`)
	if _, err := ParseGateMetrics(legacy); err == nil {
		t.Fatal("a document without schema_version must be rejected")
	} else if !errors.Is(err, ErrInvalidGateMetrics) {
		t.Fatalf("error must be an invalid-metrics error: %v", err)
	}
	// An unknown marker is rejected as well.
	if _, err := ParseGateMetrics(gateMetricsDocumentJSON(t, "qaq-gate-metrics-v1")); err == nil {
		t.Fatal("an unknown schema_version must be rejected")
	}
}

// TestParseGateMetricsRejectsMissingFields is the R1 regression: a missing
// metric field is not a zero, it is a broken document.
func TestParseGateMetricsRejectsMissingFields(t *testing.T) {
	for _, field := range append([]string{"questions"}, GateMetricFields...) {
		document := map[string]any{}
		if err := json.Unmarshal(gateMetricsDocumentJSON(t, GateMetricsSchemaV3), &document); err != nil {
			t.Fatal(err)
		}
		delete(document, field)
		data, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseGateMetrics(data); err == nil {
			t.Fatalf("a document without %q must be rejected", field)
		} else if !strings.Contains(err.Error(), field) {
			t.Fatalf("the error must name the missing field %q: %v", field, err)
		}
	}
	// A metric object without num/den is broken as well.
	document := map[string]any{}
	if err := json.Unmarshal(gateMetricsDocumentJSON(t, GateMetricsSchemaV3), &document); err != nil {
		t.Fatal(err)
	}
	document["a0"] = map[string]any{"num": 1}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseGateMetrics(data); err == nil {
		t.Fatal("a metric without num/den must be rejected")
	}
}

// TestParseGateMetricsRejectsAllZeroArm is the R1 regression: two all-zero arms
// compare equal, so an all-zero arm must never reach the gate.
func TestParseGateMetricsRejectsAllZeroArm(t *testing.T) {
	document := map[string]any{
		"schema_version": GateMetricsSchemaV3,
		"questions":      0,
	}
	for _, field := range GateMetricFields {
		document[field] = map[string]any{"num": 0, "den": 0}
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseGateMetrics(data); err == nil {
		t.Fatal("an all-zero arm must be rejected")
	}
	// questions must be positive even when the metrics are not zero.
	document["questions"] = 0
	document["gt"] = map[string]any{"num": 1, "den": 2}
	data, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseGateMetrics(data); err == nil {
		t.Fatal("questions=0 must be rejected")
	} else if !strings.Contains(err.Error(), "questions") {
		t.Fatalf("the error must name the question count: %v", err)
	}
}

// TestParseGateMetricsRejectsImpossibleCounts keeps the count contract.
func TestParseGateMetricsRejectsImpossibleCounts(t *testing.T) {
	document := map[string]any{}
	if err := json.Unmarshal(gateMetricsDocumentJSON(t, GateMetricsSchemaV3), &document); err != nil {
		t.Fatal(err)
	}
	document["a0"] = map[string]any{"num": 9, "den": 2}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseGateMetrics(data); err == nil {
		t.Fatal("num > den must be rejected")
	}
	document["a0"] = map[string]any{"num": -1, "den": 2}
	data, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseGateMetrics(data); err == nil {
		t.Fatal("a negative count must be rejected")
	}
}

// TestValidateGateMetricsArm covers the decoded-arm validation used by the
// server (where the field presence was already checked on the raw body).
func TestValidateGateMetricsArm(t *testing.T) {
	metrics := Metrics{
		Questions: 10, GT: Metric{Num: 8, Den: 10}, CurrentRecall: Metric{Num: 4, Den: 5},
		MachineOK: Metric{Num: 7, Den: 10}, A0: Metric{Num: 6, Den: 6}, A3: Metric{Num: 1, Den: 2},
		A4: Metric{Num: 1, Den: 2}, CrossTalk: Metric{Num: 1, Den: 10}, OutDomain: Metric{Num: 2, Den: 10},
		Noise: Metric{Num: 3, Den: 10}, InPlaceUnused: Metric{Num: 0, Den: 10},
	}
	if err := ValidateGateMetrics(GateMetricsSchemaV2, metrics); err != nil {
		t.Fatalf("a valid arm must be accepted: %v", err)
	}
	if err := ValidateGateMetrics("", metrics); err == nil {
		t.Fatal("an unmarked arm must be rejected")
	}
	zero := metrics
	zero.Questions = 0
	if err := ValidateGateMetrics(GateMetricsSchemaV2, zero); err == nil {
		t.Fatal("questions must be > 0")
	}
	allZero := Metrics{Questions: 10}
	if err := ValidateGateMetrics(GateMetricsSchemaV2, allZero); err == nil {
		t.Fatal("an all-zero arm must be rejected")
	}
}
