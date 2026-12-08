package feedback

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Gate-metrics input contract.
//
// A gate-metrics document is the **frozen input** of the feedback regression
// gate (BUILD-CONTRACT-FEEDBACK-SHADOW §8.1). It is produced offline by
// `qaq-bench export-gate-metrics` and consumed by `qaq-gov feedback-gate` and
// by POST /v1/feedback/regression.
//
// The schema marker is what makes the contract explicit. Without it a stale
// document (for example the v1 wrapper {run_meta,metrics,class_report}) is
// deserialized into an **all-zero** arm, and an all-zero arm compares equal to
// another all-zero arm → the gate reports a false "pass". Therefore:
//
//   - the document MUST carry a known schema marker;
//   - every metric field MUST be present (an absent field is not a zero);
//   - questions MUST be > 0 (an empty question set cannot gate anything);
//   - the counts MUST be sane (0 <= num <= den).
//
// A rejected document is a client error (HTTP 400), never a silent zero arm.
const (
	// GateMetricsSchemaV2 is the v2 contract: flattened metric fields with
	// label-fixed denominators.
	GateMetricsSchemaV2 = "qaq-gate-metrics-v2"
	// GateMetricsSchemaV3 is the v3 contract: v2 plus label-fixed
	// citation-derived denominators (current_recall / cross_talk /
	// in_place_unused) and an explicit N/A disclosure for the metrics an
	// archive cannot support (no judge data, no citations).
	GateMetricsSchemaV3 = "qaq-gate-metrics-v3"
)

// GateMetricsSchemas lists every accepted schema marker, oldest first.
var GateMetricsSchemas = []string{GateMetricsSchemaV2, GateMetricsSchemaV3}

// ErrInvalidGateMetrics marks a rejected gate-metrics payload. Callers map it
// to a client error (HTTP 400 / CLI failure); it must never degrade into a
// zero-valued arm.
var ErrInvalidGateMetrics = errors.New("invalid gate metrics")

// GateMetricFields lists the required metric fields in contract order.
var GateMetricFields = []string{
	"gt", "current_recall", "machine_ok", "a0", "a3", "a4",
	"cross_talk", "out_domain", "noise", "in_place_unused",
}

// gateMetricsDocument is the strict wire shape of a gate-metrics document.
//
// Every metric is a pointer so that "field absent" can be told apart from
// "field present with value 0" (0/0 is a legitimate N/A encoding).
type gateMetricsDocument struct {
	SchemaVersion string            `json:"schema_version"`
	Questions     *int              `json:"questions"`
	GT            *gateMetricFields `json:"gt"`
	CurrentRecall *gateMetricFields `json:"current_recall"`
	MachineOK     *gateMetricFields `json:"machine_ok"`
	A0            *gateMetricFields `json:"a0"`
	A3            *gateMetricFields `json:"a3"`
	A4            *gateMetricFields `json:"a4"`
	CrossTalk     *gateMetricFields `json:"cross_talk"`
	OutDomain     *gateMetricFields `json:"out_domain"`
	Noise         *gateMetricFields `json:"noise"`
	InPlaceUnused *gateMetricFields `json:"in_place_unused"`
}

type gateMetricFields struct {
	Num *int `json:"num"`
	Den *int `json:"den"`
}

// ParseGateMetrics decodes a gate-metrics document and validates it strictly.
//
// It returns ErrInvalidGateMetrics (wrapped) for every rejected document:
// unknown/absent schema marker, missing metric field, questions <= 0, an
// all-zero arm, or an impossible count.
func ParseGateMetrics(data []byte) (Metrics, error) {
	var doc gateMetricsDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return Metrics{}, fmt.Errorf("%w: parse: %v", ErrInvalidGateMetrics, err)
	}
	if err := ValidateGateMetricsSchema(doc.SchemaVersion); err != nil {
		return Metrics{}, err
	}
	if doc.Questions == nil {
		return Metrics{}, fmt.Errorf("%w: missing field %q", ErrInvalidGateMetrics, "questions")
	}
	if *doc.Questions <= 0 {
		return Metrics{}, fmt.Errorf("%w: questions must be > 0 (got %d)", ErrInvalidGateMetrics, *doc.Questions)
	}
	fields := map[string]*gateMetricFields{
		"gt": doc.GT, "current_recall": doc.CurrentRecall, "machine_ok": doc.MachineOK,
		"a0": doc.A0, "a3": doc.A3, "a4": doc.A4, "cross_talk": doc.CrossTalk,
		"out_domain": doc.OutDomain, "noise": doc.Noise, "in_place_unused": doc.InPlaceUnused,
	}
	metrics := Metrics{Questions: *doc.Questions}
	targets := map[string]*Metric{
		"gt": &metrics.GT, "current_recall": &metrics.CurrentRecall, "machine_ok": &metrics.MachineOK,
		"a0": &metrics.A0, "a3": &metrics.A3, "a4": &metrics.A4, "cross_talk": &metrics.CrossTalk,
		"out_domain": &metrics.OutDomain, "noise": &metrics.Noise, "in_place_unused": &metrics.InPlaceUnused,
	}
	for _, name := range GateMetricFields {
		raw := fields[name]
		if raw == nil {
			return Metrics{}, fmt.Errorf("%w: missing field %q", ErrInvalidGateMetrics, name)
		}
		if raw.Num == nil || raw.Den == nil {
			return Metrics{}, fmt.Errorf("%w: missing field %q (num/den)", ErrInvalidGateMetrics, name)
		}
		*targets[name] = Metric{Num: *raw.Num, Den: *raw.Den}
	}
	if err := ValidateGateMetricsCounts(metrics); err != nil {
		return Metrics{}, err
	}
	return metrics, nil
}

// ValidateGateMetricsSchema rejects an absent or unknown schema marker.
func ValidateGateMetricsSchema(schemaVersion string) error {
	version := strings.TrimSpace(schemaVersion)
	if version == "" {
		return fmt.Errorf("%w: schema_version is required (want one of %s)",
			ErrInvalidGateMetrics, strings.Join(GateMetricsSchemas, ", "))
	}
	for _, known := range GateMetricsSchemas {
		if version == known {
			return nil
		}
	}
	return fmt.Errorf("%w: unsupported schema_version %q (want one of %s)",
		ErrInvalidGateMetrics, version, strings.Join(GateMetricsSchemas, ", "))
}

// ValidateGateMetrics validates a decoded arm: known schema marker,
// questions > 0, sane counts, and no all-zero arm.
//
// The field-presence contract can only be checked on the raw document
// (see ParseGateMetrics); this function covers the decoded arm.
func ValidateGateMetrics(schemaVersion string, metrics Metrics) error {
	if err := ValidateGateMetricsSchema(schemaVersion); err != nil {
		return err
	}
	if metrics.Questions <= 0 {
		return fmt.Errorf("%w: questions must be > 0 (got %d)", ErrInvalidGateMetrics, metrics.Questions)
	}
	return ValidateGateMetricsCounts(metrics)
}

// ValidateGateMetricsCounts rejects impossible counts and all-zero arms.
func ValidateGateMetricsCounts(metrics Metrics) error {
	for _, item := range []struct {
		name   string
		metric Metric
	}{
		{"gt", metrics.GT}, {"current_recall", metrics.CurrentRecall}, {"machine_ok", metrics.MachineOK},
		{"a0", metrics.A0}, {"a3", metrics.A3}, {"a4", metrics.A4}, {"cross_talk", metrics.CrossTalk},
		{"out_domain", metrics.OutDomain}, {"noise", metrics.Noise}, {"in_place_unused", metrics.InPlaceUnused},
	} {
		if item.metric.Num < 0 || item.metric.Den < 0 {
			return fmt.Errorf("%w: metric %q has a negative count (%d/%d)",
				ErrInvalidGateMetrics, item.name, item.metric.Num, item.metric.Den)
		}
		if item.metric.Num > item.metric.Den {
			return fmt.Errorf("%w: metric %q has num > den (%d/%d)",
				ErrInvalidGateMetrics, item.name, item.metric.Num, item.metric.Den)
		}
	}
	// An all-zero arm carries no information: comparing it with another
	// all-zero arm would report a false "pass".
	allZero := true
	for _, item := range []Metric{
		metrics.GT, metrics.CurrentRecall, metrics.MachineOK, metrics.A0, metrics.A3, metrics.A4,
		metrics.CrossTalk, metrics.OutDomain, metrics.Noise, metrics.InPlaceUnused,
	} {
		if item.Den != 0 || item.Num != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return fmt.Errorf("%w: all-zero arm carries no information", ErrInvalidGateMetrics)
	}
	return nil
}
