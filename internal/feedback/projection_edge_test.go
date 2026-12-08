package feedback

import (
	"strings"
	"testing"
)

// TestGateNegativeCountsAreInvalid 覆盖 P3：负数计数是非法计数（不是「退化」，
// 也不是「零分母」），必须以 metric_invalid 判负。
func TestGateNegativeCountsAreInvalid(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(metrics *Metrics)
		mutateBase bool
	}{
		{name: "negative numerator", mutate: func(metrics *Metrics) { metrics.GT.Num = -1 }},
		{name: "negative denominator", mutate: func(metrics *Metrics) { metrics.GT.Den = -1 }},
		{name: "negative baseline numerator", mutate: func(metrics *Metrics) { metrics.GT.Num = -3 }, mutateBase: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseline := fullMetrics()
			candidate := fullMetrics()
			if tc.mutateBase {
				tc.mutate(&baseline)
			} else {
				tc.mutate(&candidate)
			}
			result := EvaluateGate(GateInput{Baseline: baseline, Candidate: candidate})
			if result.Verdict != VerdictFail {
				t.Fatalf("a negative count must fail the gate: %+v", result)
			}
			if !containsReason(result.Reasons, "metric_invalid:GT") {
				t.Fatalf("a negative count must be reported as metric_invalid: %+v", result.Reasons)
			}
			for _, check := range result.Checks {
				if check.Name != "GT" {
					continue
				}
				if check.Passed || check.Reason != "invalid_count" {
					t.Fatalf("the GT check must report an invalid count: %+v", check)
				}
			}
		})
	}

	// 负的分母不得被当成「零分母规则」。
	baseline := fullMetrics()
	baseline.GT.Den = -1
	candidate := fullMetrics()
	candidate.GT.Den = -1
	result := EvaluateGate(GateInput{Baseline: baseline, Candidate: candidate})
	if containsReason(result.Reasons, "metric_zero_denominator_nonzero:GT") {
		t.Fatalf("a negative denominator must not be reported as a zero denominator: %+v", result.Reasons)
	}
}

// TestProjectRejectsDuplicateSeq 覆盖 P3：重复 seq 必须被拒绝（折叠顺序不明的
// 事件链不得被静默接受）。
func TestProjectRejectsDuplicateSeq(t *testing.T) {
	first := feedbackEvent(1, TypeUp)
	second := feedbackEvent(2, TypeConfirm)
	second.TraceID = "trace-2"
	records := chainRecords(t, []Event{first, second})
	duplicated := append(append([]Record(nil), records...), records[0])
	_, err := Project(duplicated, testBindings())
	if err == nil {
		t.Fatal("a duplicated seq must be rejected")
	}
	if !strings.Contains(err.Error(), "duplicate event seq") {
		t.Fatalf("the rejection must name the duplicated seq: %v", err)
	}
}

// TestReplayOrdersItemsBySeq 覆盖 P3：回放必须按 seq 排序输出（输入顺序不得影响
// 时间线）。
func TestReplayOrdersItemsBySeq(t *testing.T) {
	events := []Event{feedbackEvent(1, TypeUp)}
	second := feedbackEvent(2, TypeConfirm)
	second.TraceID = "trace-2"
	second.EntityID = "ent-other"
	second.TargetRefs = []TargetRef{{
		Ref: "docs/b.md#S~0", EntryID: "e_2", ContentHash: "hash_2", EntryVersion: 2,
		Scope: testScope, ProjectID: "proj-alpha", Doc: "docs/b.md",
	}}
	events = append(events, second)
	records := chainRecords(t, events)

	ordered, err := Replay(records, testBindings(), ReplayFilter{})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	shuffled := []Record{records[1], records[0]}
	report, err := Replay(shuffled, testBindings(), ReplayFilter{})
	if err != nil {
		t.Fatalf("replay with shuffled records: %v", err)
	}
	if !report.ChainVerified {
		t.Fatalf("the chain must still verify after the records are sorted: %+v", report)
	}
	if len(report.Items) != len(ordered.Items) {
		t.Fatalf("the timeline length must not depend on the input order: %d vs %d", len(report.Items), len(ordered.Items))
	}
	for i := range report.Items {
		if report.Items[i].Seq != ordered.Items[i].Seq || report.Items[i].Kind != ordered.Items[i].Kind {
			t.Fatalf("the timeline must be identical regardless of the input order: %+v vs %+v", report.Items[i], ordered.Items[i])
		}
	}
	for i := 1; i < len(report.Items); i++ {
		if report.Items[i].Seq < report.Items[i-1].Seq {
			t.Fatalf("the timeline must be ordered by seq: %+v", report.Items)
		}
	}
	// 同一 seq 的 feedback 必须排在 state_transition 之前。
	for i := 1; i < len(report.Items); i++ {
		if report.Items[i].Seq == report.Items[i-1].Seq &&
			report.Items[i-1].Kind == "state_transition" && report.Items[i].Kind == OpFeedback {
			t.Fatalf("the feedback item must precede its state transition: %+v", report.Items)
		}
	}
}
