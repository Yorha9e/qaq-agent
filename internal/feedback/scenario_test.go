package feedback

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func feedbackScenarioFixturePath() string {
	return filepath.Join("..", "..", "bench-supplement", "feedback-scenarios", "scenarios.jsonl")
}

func loadFeedbackScenarioFixture(t *testing.T) []Scenario {
	t.Helper()
	scenarios, err := LoadScenariosJSONL(feedbackScenarioFixturePath())
	if err != nil {
		t.Fatalf("LoadScenariosJSONL: %v", err)
	}
	return scenarios
}

func TestFeedbackScenarioFixtureCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioFixture(t)
	if len(scenarios) != 16 {
		t.Fatalf("scenario count: expected 16 got %d", len(scenarios))
	}
	wantCategories := []string{
		"up", "confirm", "down", "correction+supersede", "correction+conflict", "gap",
		"scope 隔离", "entry 版本绑定", "幂等", "STALE_BINDING", "rollback hash", "replay 一致性",
		"negative_missing_fields", "negative_cross_scope", "negative_version_mismatch", "negative_idempotency_conflict",
	}
	gotCategories := make([]string, 0, len(scenarios))
	for _, scenario := range scenarios {
		gotCategories = append(gotCategories, scenario.Category)
		if scenario.SchemaVersion != ScenarioSchemaVersion {
			t.Fatalf("%s: schema_version=%s", scenario.ID, scenario.SchemaVersion)
		}
		if !scenario.Synthetic || scenario.AppliedToRuntime {
			t.Fatalf("%s: boundary declaration synthetic=%t applied_to_runtime=%t", scenario.ID, scenario.Synthetic, scenario.AppliedToRuntime)
		}
		if scenario.SeedEntries == nil || len(scenario.Steps) == 0 || scenario.ExpectFinal == nil {
			t.Fatalf("%s: mandatory scenario sections missing", scenario.ID)
		}
	}
	if !reflect.DeepEqual(gotCategories, wantCategories) {
		t.Fatalf("categories:\nexpected %v\ngot      %v", wantCategories, gotCategories)
	}
}

func TestFeedbackScenarioFixtureAllPass(t *testing.T) {
	scenarios := loadFeedbackScenarioFixture(t)
	report := RunScenarios(scenarios)
	if report.SchemaVersion != ScenarioReportSchemaVersion {
		t.Fatalf("report schema=%s", report.SchemaVersion)
	}
	if report.ScenarioCount != 16 || report.Passed != 16 || report.Failed != 0 {
		t.Fatalf("report summary: %+v", report)
	}
	if !report.Synthetic || report.AppliedToRuntime {
		t.Fatalf("report boundary: synthetic=%t applied_to_runtime=%t", report.Synthetic, report.AppliedToRuntime)
	}
	for _, scenario := range report.Scenarios {
		if !scenario.Pass {
			t.Errorf("%s failed: %s", scenario.ID, scenario.Reason)
			continue
		}
		if scenario.AppliedToRuntime {
			t.Errorf("%s applied_to_runtime must be false", scenario.ID)
		}
		for scope, state := range scenario.States {
			if state.AppliedToRuntime {
				t.Errorf("%s scope %s applied_to_runtime must be false", scenario.ID, scope)
			}
			if hash := StateHash(state); hash != state.StateHash {
				t.Errorf("%s scope %s state hash: recomputed=%s recorded=%s", scenario.ID, scope, hash, state.StateHash)
			}
		}
		if len(scenario.Replays) == 0 {
			t.Errorf("%s has no replay result", scenario.ID)
		}
		for _, replay := range scenario.Replays {
			if !replay.Consistent || !replay.Report.ChainVerified || replay.Report.FailClosed {
				t.Errorf("%s replay %s inconsistent: %+v", scenario.ID, replay.Name, replay)
			}
		}
	}
}

func TestFeedbackScenarioTwelveCategories(t *testing.T) {
	scenarios := loadFeedbackScenarioFixture(t)
	report := RunScenarios(scenarios)
	byCategory := map[string]ScenarioResult{}
	for _, result := range report.Scenarios {
		byCategory[result.Category] = result
	}
	want := map[string]string{
		"up": "up", "confirm": "confirm", "down": "down",
		"correction+supersede": "correction-supersede", "correction+conflict": "correction-conflict",
		"gap": "gap", "scope 隔离": "scope-isolation", "entry 版本绑定": "entry-version-binding",
		"幂等": "idempotency", "STALE_BINDING": "stale-binding", "rollback hash": "rollback-hash",
		"replay 一致性": "replay-consistency",
	}
	for category, id := range want {
		result, ok := byCategory[category]
		if !ok {
			t.Errorf("missing category %s", category)
			continue
		}
		if result.ID != id || !result.Pass {
			t.Errorf("category %s: expected id=%s pass, got id=%s pass=%t reason=%s", category, id, result.ID, result.Pass, result.Reason)
		}
	}
	if len(scenarios) != len(want)+4 {
		t.Fatalf("expected 12 positive and 4 negative scenarios, got %d", len(scenarios))
	}
}

func TestFeedbackScenarioNegativeCases(t *testing.T) {
	report := RunScenarios(loadFeedbackScenarioFixture(t))
	want := map[string][]string{
		"negative-missing-fields":       {"INVALID_EVENT", "INVALID_EVENT"},
		"negative-cross-scope":          {"CROSS_SCOPE"},
		"negative-version-mismatch":     {"VERSION_MISMATCH"},
		"negative-idempotency-conflict": {"IDEMPOTENCY_CONFLICT"},
	}
	for _, scenario := range report.Scenarios {
		codes, ok := want[scenario.ID]
		if !ok {
			continue
		}
		if !scenario.Pass {
			t.Errorf("%s should pass by observing the expected rejection: %s", scenario.ID, scenario.Reason)
		}
		var got []string
		for _, step := range scenario.Steps {
			if step.ErrorCode != "" {
				got = append(got, step.ErrorCode)
			}
		}
		if !reflect.DeepEqual(got, codes) {
			t.Errorf("%s error codes: expected %v got %v", scenario.ID, codes, got)
		}
	}
}

func TestFeedbackScenarioRollbackAndReplayHashConsistency(t *testing.T) {
	report := RunScenarios(loadFeedbackScenarioFixture(t))
	for _, scenario := range report.Scenarios {
		if scenario.ID == "rollback-hash" || scenario.ID == "replay-consistency" {
			if scenario.Rollback == nil || !scenario.Rollback.HashMatches {
				t.Errorf("%s rollback hash mismatch: %+v", scenario.ID, scenario.Rollback)
			}
		}
		for _, replay := range scenario.Replays {
			for scope, summary := range replay.Report.States {
				state, ok := scenario.States[scope]
				if !ok {
					t.Errorf("%s replay scope %s missing from scenario states", scenario.ID, scope)
					continue
				}
				if summary.StateHash != state.StateHash || summary.StateVersion != state.StateVersion || summary.DerivedFromSeq != state.DerivedFromSeq {
					t.Errorf("%s replay scope %s summary mismatch: replay=%+v state=%+v", scenario.ID, scope, summary, state)
				}
			}
		}
	}
}

func TestFeedbackScenarioLoaderRejectsMalformedRows(t *testing.T) {
	valid := loadFeedbackScenarioFixture(t)[0]
	validJSON, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(mutate func(map[string]any)) string {
		t.Helper()
		var raw map[string]any
		if err := json.Unmarshal(validJSON, &raw); err != nil {
			t.Fatal(err)
		}
		mutate(raw)
		data, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	tests := []struct {
		name string
		rows []string
	}{
		{name: "missing schema", rows: []string{encode(func(raw map[string]any) { delete(raw, "schema_version") })}},
		{name: "missing seed_entries", rows: []string{encode(func(raw map[string]any) { delete(raw, "seed_entries") })}},
		{name: "missing steps", rows: []string{encode(func(raw map[string]any) { delete(raw, "steps") })}},
		{name: "missing expect_final", rows: []string{encode(func(raw map[string]any) { delete(raw, "expect_final") })}},
		{name: "unknown field", rows: []string{encode(func(raw map[string]any) { raw["unknown"] = true })}},
		{name: "runtime mutation declaration", rows: []string{encode(func(raw map[string]any) { raw["applied_to_runtime"] = true })}},
		{name: "duplicate id", rows: []string{string(validJSON), string(validJSON)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "scenarios.jsonl")
			if err := os.WriteFile(path, []byte(strings.Join(tc.rows, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadScenariosJSONL(path); err == nil {
				t.Fatal("expected malformed scenario file to be rejected")
			}
		})
	}
}

func TestFeedbackScenarioRunnerDetectsExpectationMismatch(t *testing.T) {
	scenarios := loadFeedbackScenarioFixture(t)
	state := scenarios[0].ExpectFinal.States["project:proj-alpha"]
	ref := state.Refs["docs/up.md#S~0"]
	ref.Reputation = 6
	state.Refs["docs/up.md#S~0"] = ref
	scenarios[0].ExpectFinal.States["project:proj-alpha"] = state
	report := RunScenarios(scenarios)
	if report.Failed != 1 || report.Scenarios[0].Pass {
		t.Fatalf("expected one failed scenario, got %+v", report)
	}
	if !strings.Contains(report.Scenarios[0].Reason, "reputation") {
		t.Fatalf("failure reason does not identify reputation: %s", report.Scenarios[0].Reason)
	}
}

func TestFeedbackScenarioRunnerIsPureAndDeterministic(t *testing.T) {
	scenarios := loadFeedbackScenarioFixture(t)
	before, err := json.Marshal(scenarios)
	if err != nil {
		t.Fatal(err)
	}
	left := RunScenarios(scenarios)
	right := RunScenarios(scenarios)
	after, err := json.Marshal(scenarios)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("RunScenarios mutated its input")
	}
	if !reflect.DeepEqual(left, right) {
		t.Fatal("RunScenarios is not deterministic")
	}
	if left.GeneratedAt != "" {
		t.Fatalf("pure runner must not read a clock, generated_at=%q", left.GeneratedAt)
	}
	mdLeft := RenderBenchmarkMarkdown(left)
	mdRight := RenderBenchmarkMarkdown(right)
	if mdLeft != mdRight {
		t.Fatal("Markdown rendering is not deterministic")
	}
	if !strings.Contains(mdLeft, "applied_to_runtime: `false`") || !strings.Contains(mdLeft, "state_hash") {
		t.Fatalf("Markdown missing boundary/state hash evidence: %s", mdLeft)
	}
}
