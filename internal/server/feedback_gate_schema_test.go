package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/feedback"
)

// ---- R1: the gate input contract is enforced at the API boundary ----
//
// A gate arm without the explicit contract marker, without the metric fields
// or with an empty question set must be rejected (400). Without that check the
// endpoint would read an all-zero arm and two zero arms compare equal → a
// false "pass".

// gateMetricsBody builds a valid gate-metrics arm body.
func gateMetricsBody(schema string) map[string]any {
	metric := func(num, den int) map[string]any { return map[string]any{"num": num, "den": den} }
	return map[string]any{
		"schema_version":  schema,
		"questions":       10,
		"gt":              metric(8, 10),
		"current_recall":  metric(8, 10),
		"machine_ok":      metric(8, 10),
		"a0":              metric(8, 10),
		"a3":              metric(8, 10),
		"a4":              metric(8, 10),
		"cross_talk":      metric(1, 10),
		"out_domain":      metric(1, 10),
		"noise":           metric(1, 10),
		"in_place_unused": metric(1, 10),
	}
}

// TestFeedbackRegressionRejectsInvalidGateInput is the R1 regression at the
// HTTP boundary.
func TestFeedbackRegressionRejectsInvalidGateInput(t *testing.T) {
	svc := newFeedbackTestService(t)
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	scope := entry.Scope

	withoutMarker := gateMetricsBody("")
	delete(withoutMarker, "schema_version")

	missingField := gateMetricsBody(feedback.GateMetricsSchemaV2)
	delete(missingField, "a0")

	zeroQuestions := gateMetricsBody(feedback.GateMetricsSchemaV2)
	zeroQuestions["questions"] = 0

	allZero := gateMetricsBody(feedback.GateMetricsSchemaV2)
	for _, field := range []string{"gt", "current_recall", "machine_ok", "a0", "a3", "a4",
		"cross_talk", "out_domain", "noise", "in_place_unused"} {
		allZero[field] = map[string]any{"num": 0, "den": 0}
	}

	cases := []struct {
		name     string
		baseline any
		want     string
	}{
		{"without_marker", withoutMarker, "schema_version"},
		{"unknown_marker", gateMetricsBody("qaq-gate-metrics-v1"), "schema_version"},
		{"missing_field", missingField, "missing field"},
		{"zero_questions", zeroQuestions, "questions"},
		{"all_zero", allZero, "all-zero"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback/regression", "alpha", map[string]any{
				"scope": scope, "state_version": 0,
				"baseline": testCase.baseline, "candidate": testCase.baseline,
			})
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s must be rejected with 400: status=%d body=%s", testCase.name, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), testCase.want) {
				t.Fatalf("%s: the error must mention %q: %s", testCase.name, testCase.want, rec.Body.String())
			}
		})
	}

	// A rejected request must not append an event.
	rows, err := svc.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if strings.Contains(row.Payload, `"op":"feedback_regression"`) {
			t.Fatalf("a rejected regression must not reach the chain: %s", row.Payload)
		}
	}
}

// TestFeedbackRegressionAcceptsMarkedGateInput is the positive half: a marked
// arm passes the gate and only validates the shadow.
func TestFeedbackRegressionAcceptsMarkedGateInput(t *testing.T) {
	svc := newFeedbackTestService(t)
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	for _, schema := range feedback.GateMetricsSchemas {
		t.Run(schema, func(t *testing.T) {
			stateAny, err := svc.FeedbackState(claims, entry.Scope, "", "")
			if err != nil {
				t.Fatal(err)
			}
			state := feedbackStateOf(t, stateAny)
			arm := gateMetricsBody(schema)
			rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback/regression", "alpha", map[string]any{
				"scope": entry.Scope, "state_version": state.StateVersion, "baseline": arm, "candidate": arm,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: a marked arm must be accepted: status=%d body=%s", schema, rec.Code, rec.Body.String())
			}
			var resp struct {
				Verdict         string `json:"verdict"`
				ShadowValidated bool   `json:"shadow_validated"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Verdict != feedback.VerdictPass || !resp.ShadowValidated {
				t.Fatalf("%s: unexpected response %+v", schema, resp)
			}
		})
	}
}

// TestFeedbackRegressionAcceptsRequestLevelMarker covers the fallback: a
// client may keep the contract marker at the request level instead of inside
// each arm.
func TestFeedbackRegressionAcceptsRequestLevelMarker(t *testing.T) {
	svc := newFeedbackTestService(t)
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")
	claims := Claims{Identity: "alice", Projects: []string{"proj-alpha"}}

	arm := gateMetricsBody(feedback.GateMetricsSchemaV2)
	delete(arm, "schema_version")
	stateAny, err := svc.FeedbackState(claims, entry.Scope, "", "")
	if err != nil {
		t.Fatal(err)
	}
	state := feedbackStateOf(t, stateAny)
	rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback/regression", "alpha", map[string]any{
		"scope": entry.Scope, "state_version": state.StateVersion,
		"schema_version": feedback.GateMetricsSchemaV2,
		"baseline":       arm, "candidate": arm,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("the request-level marker must be accepted: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Verdict string `json:"verdict"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Verdict != feedback.VerdictPass {
		t.Fatalf("unexpected response %+v", resp)
	}
}

// TestFeedbackRegressionDegradedCandidateFails keeps the gate honest: a
// degraded candidate fails and does not advance the shadow state.
func TestFeedbackRegressionDegradedCandidateFails(t *testing.T) {
	svc := newFeedbackTestService(t)
	handler := NewServer(svc, feedbackTestTokens(), svc.log)
	entry := ingestFeedbackEntry(t, svc, "proj-alpha", "alpha.md", "规则: 超时 = 60 秒")

	baseline := gateMetricsBody(feedback.GateMetricsSchemaV3)
	candidate := gateMetricsBody(feedback.GateMetricsSchemaV3)
	candidate["a0"] = map[string]any{"num": 7, "den": 10}
	rec := feedbackHTTPRequest(t, handler, http.MethodPost, "/v1/feedback/regression", "alpha", map[string]any{
		"scope": entry.Scope, "state_version": 0, "baseline": baseline, "candidate": candidate,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("a degraded candidate must be evaluated, not rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Verdict         string   `json:"verdict"`
		ShadowValidated bool     `json:"shadow_validated"`
		Reasons         []string `json:"reasons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Verdict != feedback.VerdictFail || resp.ShadowValidated {
		t.Fatalf("a degraded candidate must fail the gate: %+v", resp)
	}
	if len(resp.Reasons) == 0 {
		t.Fatalf("a failed gate must disclose its reasons: %+v", resp)
	}
}
