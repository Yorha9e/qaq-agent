package feedback

import "fmt"

// GateInput is the complete, frozen input to the regression gate.
type GateInput struct {
	Baseline      Metrics
	Candidate     Metrics
	CoreDiffCount int
	StaleBinding  bool
}

// MetricCheck explains one metric comparison in deterministic contract order.
type MetricCheck struct {
	Name      string `json:"name"`
	Baseline  Metric `json:"baseline"`
	Candidate Metric `json:"candidate"`
	Rule      string `json:"rule"`
	Passed    bool   `json:"passed"`
	Reason    string `json:"reason,omitempty"`
}

// GateResult is recalculated by the server/CLI; client-provided verdicts are
// never trusted.
type GateResult struct {
	Verdict          string        `json:"verdict"`
	Reasons          []string      `json:"reasons"`
	Checks           []MetricCheck `json:"checks"`
	ShadowValidated  bool          `json:"shadow_validated"`
	AppliedToRuntime bool          `json:"applied_to_runtime"`
}

// RegressionGate is an explicit alias for EvaluateGate.
func RegressionGate(input GateInput) GateResult { return EvaluateGate(input) }

// EvaluateGate applies BUILD-CONTRACT §8 without floating-point division.
func EvaluateGate(input GateInput) GateResult {
	result := GateResult{Verdict: VerdictPass, Reasons: []string{}, Checks: []MetricCheck{}}
	fail := func(reason string) {
		result.Verdict = VerdictFail
		result.Reasons = append(result.Reasons, reason)
	}

	if input.CoreDiffCount != 0 {
		fail(fmt.Sprintf("core_diff_count_nonzero:%d", input.CoreDiffCount))
	}
	if input.StaleBinding {
		fail(ReasonStaleBinding)
	}
	if input.Baseline.Questions != input.Candidate.Questions {
		fail(fmt.Sprintf("questions_mismatch:%d!=%d", input.Baseline.Questions, input.Candidate.Questions))
	}
	if input.Baseline.Questions < 0 || input.Candidate.Questions < 0 {
		fail("questions_negative")
	}

	checks := []struct {
		name string
		base Metric
		cand Metric
		rule string
	}{
		{"GT", input.Baseline.GT, input.Candidate.GT, "not_decrease"},
		{"CurrentRecall", input.Baseline.CurrentRecall, input.Candidate.CurrentRecall, "not_decrease"},
		{"MachineOK", input.Baseline.MachineOK, input.Candidate.MachineOK, "not_decrease"},
		{"A0", input.Baseline.A0, input.Candidate.A0, "not_decrease"},
		{"A3", input.Baseline.A3, input.Candidate.A3, "not_decrease"},
		{"A4", input.Baseline.A4, input.Candidate.A4, "not_decrease"},
		{"CrossTalk", input.Baseline.CrossTalk, input.Candidate.CrossTalk, "not_increase"},
		{"OutDomain", input.Baseline.OutDomain, input.Candidate.OutDomain, "not_increase"},
		{"Noise", input.Baseline.Noise, input.Candidate.Noise, "not_increase"},
		{"InPlaceUnused", input.Baseline.InPlaceUnused, input.Candidate.InPlaceUnused, "not_increase"},
	}
	for _, check := range checks {
		item, reason := checkMetric(check.name, check.base, check.cand, check.rule)
		result.Checks = append(result.Checks, item)
		if reason != "" {
			fail(reason)
		}
	}
	if result.Verdict == VerdictPass {
		result.ShadowValidated = true
	}
	result.AppliedToRuntime = false
	return result
}

func checkMetric(name string, baseline, candidate Metric, rule string) (MetricCheck, string) {
	item := MetricCheck{Name: name, Baseline: baseline, Candidate: candidate, Rule: rule, Passed: true}
	if baseline.Den < 0 || candidate.Den < 0 || baseline.Num < 0 || candidate.Num < 0 {
		item.Passed = false
		item.Reason = "invalid_count"
		return item, fmt.Sprintf("metric_invalid:%s", name)
	}
	if baseline.Den != candidate.Den {
		item.Passed = false
		item.Reason = "denominator_mismatch"
		if baseline.Den == 0 || candidate.Den == 0 {
			// One arm reports the metric as N/A (0/0) while the other reports
			// a real denominator: the two arms are not comparable for this
			// metric (e.g. one archive records citations and the other does
			// not). The gate fails closed; the detail says why.
			item.Reason = "denominator_availability_mismatch"
		}
		return item, fmt.Sprintf("metric_denominator_mismatch:%s", name)
	}
	if baseline.Den == 0 {
		// A zero denominator is only valid when BOTH arms report zero
		// (BUILD-CONTRACT §8.2). The rule is checked before the num>den rule
		// so the zero-denominator contract stays reachable: with den=0 every
		// num>0 would otherwise be reported as an invalid count.
		if baseline.Num != 0 || candidate.Num != 0 {
			item.Passed = false
			item.Reason = "zero_denominator_nonzero"
			return item, fmt.Sprintf("metric_zero_denominator_nonzero:%s", name)
		}
		return item, ""
	}
	if baseline.Num > baseline.Den || candidate.Num > candidate.Den {
		item.Passed = false
		item.Reason = "invalid_count"
		return item, fmt.Sprintf("metric_invalid:%s", name)
	}
	// Denominators are equal by this point, so integer numerator comparison is
	// an exact rate comparison and cannot overflow.
	if rule == "not_decrease" && candidate.Num < baseline.Num {
		item.Passed = false
		item.Reason = "regressed"
		return item, fmt.Sprintf("metric_regressed:%s", name)
	}
	if rule == "not_increase" && candidate.Num > baseline.Num {
		item.Passed = false
		item.Reason = "increased"
		return item, fmt.Sprintf("metric_increased:%s", name)
	}
	return item, ""
}
