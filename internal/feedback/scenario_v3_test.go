package feedback

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func feedbackScenarioV3FixturePath() string {
	return filepath.Join("..", "..", "bench-supplement", "feedback-scenarios", "scenarios-v3.jsonl")
}

func loadFeedbackScenarioV3Fixture(t *testing.T) []Scenario {
	t.Helper()
	scenarios, err := LoadScenariosJSONL(feedbackScenarioV3FixturePath())
	if err != nil {
		t.Fatalf("LoadScenariosJSONL: %v", err)
	}
	return scenarios
}

func feedbackScenarioIndex(t *testing.T, scenarios []Scenario, id string) int {
	t.Helper()
	for i := range scenarios {
		if scenarios[i].ID == id {
			return i
		}
	}
	t.Fatalf("scenario %q not found", id)
	return -1
}

// replayScenarioSteps 把场景的步骤在一个纯内存 runtime 里重放一遍（与
// runScenario 用的是同一套 runtime 语义），供针对单个维度做变异断言。
func replayScenarioSteps(t *testing.T, scenario *Scenario) *scenarioRuntime {
	t.Helper()
	runtime, err := newScenarioRuntime(scenario.SeedEntries)
	if err != nil {
		t.Fatalf("newScenarioRuntime: %v", err)
	}
	for i := range scenario.Steps {
		step := &scenario.Steps[i]
		switch step.Action {
		case ScenarioActionEntryUpdate:
			result := runtime.updateEntry(*step.Entry)
			if result.ErrorCode != "" {
				t.Fatalf("step %s failed: %+v", step.ID, result)
			}
		default:
			result := runtime.appendEvent(*step.Event, step.Corrupt)
			if result.ErrorCode != "" {
				t.Fatalf("step %s failed: %+v", step.ID, result)
			}
		}
	}
	return runtime
}

// TestFeedbackScenarioV3FixtureCoverage 检查 v3 场景集的规模、边界声明与逐条通过。
func TestFeedbackScenarioV3FixtureCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	if len(scenarios) != 43 {
		t.Fatalf("scenario count: expected 43 got %d", len(scenarios))
	}
	report := RunScenarios(scenarios)
	if report.ScenarioCount != 43 || report.Passed != 43 || report.Failed != 0 {
		for _, scenario := range report.Scenarios {
			if !scenario.Pass {
				t.Errorf("%s failed: %s", scenario.ID, scenario.Reason)
			}
		}
		t.Fatalf("v3 report summary: %+v", report)
	}
	if !report.Synthetic || report.AppliedToRuntime {
		t.Fatalf("report boundary: synthetic=%t applied_to_runtime=%t", report.Synthetic, report.AppliedToRuntime)
	}
	for _, scenario := range scenarios {
		if scenario.SchemaVersion != ScenarioSchemaVersion || !scenario.Synthetic || scenario.AppliedToRuntime {
			t.Fatalf("%s: boundary declaration broken", scenario.ID)
		}
	}
	for _, result := range report.Scenarios {
		if result.AppliedToRuntime {
			t.Errorf("%s applied_to_runtime must be false", result.ID)
		}
		for scope, state := range result.States {
			if state.AppliedToRuntime {
				t.Errorf("%s scope %s applied_to_runtime must be false", result.ID, scope)
			}
			if hash := StateHash(state); hash != state.StateHash {
				t.Errorf("%s scope %s state hash: recomputed=%s recorded=%s", result.ID, scope, hash, state.StateHash)
			}
		}
	}
}

// TestFeedbackScenarioV3KeepsV2Scenarios 锁定 v3 是 v2 的超集：v2 的 36 条场景
// 必须逐字保留（语义不得被悄悄改写）。
func TestFeedbackScenarioV3KeepsV2Scenarios(t *testing.T) {
	v2 := loadFeedbackScenarioV2Fixture(t)
	v3 := loadFeedbackScenarioV3Fixture(t)
	if len(v3) < len(v2) {
		t.Fatalf("v3 must contain the v2 scenarios: %d < %d", len(v3), len(v2))
	}
	for i := range v2 {
		if v3[i].ID != v2[i].ID {
			t.Fatalf("scenario %d changed identity: %q vs %q", i, v3[i].ID, v2[i].ID)
		}
		if !reflect.DeepEqual(v3[i].Steps, v2[i].Steps) {
			t.Fatalf("%s: the v3 steps must stay identical to v2", v2[i].ID)
		}
		if !reflect.DeepEqual(v3[i].SeedEntries, v2[i].SeedEntries) {
			t.Fatalf("%s: the v3 seed entries must stay identical to v2", v2[i].ID)
		}
	}
}

// TestFeedbackScenarioV3CategoryCoverage 锁定 v3 覆盖的类别（复审 R1/R3/R4 与
// P3 的每个缺口都必须有对应场景）。
func TestFeedbackScenarioV3CategoryCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	got := make([]string, 0, len(scenarios))
	for _, scenario := range scenarios {
		got = append(got, scenario.Category)
	}
	want := []string{
		"up", "confirm", "down", "correction+supersede", "correction+conflict", "gap",
		"scope 隔离", "entry 版本绑定", "幂等", "STALE_BINDING", "rollback hash", "replay 一致性",
		"negative_missing_fields", "negative_cross_scope", "negative_version_mismatch",
		"negative_idempotency_conflict",
		"target resolution", "target resolution",
		"gate 退化", "gate 退化", "gate 退化", "gate 退化", "gate 退化", "gate 退化",
		"gate 退化", "gate 退化",
		"audit fail-closed", "audit fail-closed", "audit fail-closed",
		"negative_rollback_target_missing", "negative_projection_error",
		"replay 过滤", "replay 过滤",
		"negative_state_version_mismatch",
		"scope 幂等",
		"scope 过滤",
		// v3 增补：跨租户闸门（复审 R1）与 P3 的解析冲突。
		"target resolution", "target resolution", "target resolution", "target resolution",
		"target resolution", "target resolution",
		"negative_target_resolution",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("categories:\nexpected %v\ngot      %v", want, got)
	}
}

// TestFeedbackScenarioV3ResolverGateCoverage 覆盖复审 R1：跨租户闸门必须真的
// 被场景触发（不是只存在于代码里）。
func TestFeedbackScenarioV3ResolverGateCoverage(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	report := RunScenarios(scenarios)
	observed := map[string]string{}
	for _, result := range report.Scenarios {
		for _, step := range result.Steps {
			if step.ErrorCode != "" {
				observed[result.ID] = step.ErrorCode
			}
		}
	}
	want := map[string]string{
		"resolver-scope-hint-mismatch":        ScenarioErrorCrossScope,
		"resolver-project-hint-mismatch":      ScenarioErrorCrossScope,
		"resolver-external-entry-id-no-hints": ScenarioErrorCrossScope,
		"resolver-ref-not-in-scope":           ScenarioErrorCrossScope,
		"resolver-entry-version-conflict":     ScenarioErrorVersionMismatch,
		"resolver-ref-conflict":               ScenarioErrorVersionMismatch,
		"resolver-entry-not-found":            ScenarioErrorTargetNotFound,
	}
	for id, code := range want {
		got, ok := observed[id]
		if !ok {
			t.Errorf("scenario %s does not exercise any error path", id)
			continue
		}
		if got != code {
			t.Errorf("scenario %s: expected error_code %s got %s", id, code, got)
		}
	}
}

// TestFeedbackScenarioRollbackVerificationIsNotVacuous 覆盖复审 R3：回滚断言
// 不能恒真。
//
// 目标版本快照在回滚**发生前**捕获；回滚后必须同时满足 state_version、
// state_hash、refs、entities 四个维度。测试逐个维度做变异：把捕获到的快照改坏
// 之后，断言必须失败 —— 如果 runner 把 HashMatches（或其它维度）硬编码成
// true，本测试就会失败。
func TestFeedbackScenarioRollbackVerificationIsNotVacuous(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	index := feedbackScenarioIndex(t, scenarios, "rollback-hash")
	scenario := scenarios[index]
	expected := scenario.ExpectFinal.Rollback
	if expected == nil {
		t.Fatal("the rollback scenario must declare a rollback expectation")
	}
	if expected.StateVersion != expected.ToVersion {
		t.Fatalf("the rollback expectation must pin the restored state version: %+v", expected)
	}

	runtime := replayScenarioSteps(t, &scenario)
	result, reasons := verifyRollback(*expected, runtime)
	if len(reasons) != 0 {
		t.Fatalf("the rollback must verify: %v", reasons)
	}
	if !result.TargetSaved || !result.HashMatches || !result.StateVersionMatches || !result.RefsMatch || !result.EntitiesMatch {
		t.Fatalf("every rollback dimension must be verified: %+v", result)
	}

	key := rollbackTargetKey(expected.Scope, expected.ToVersion)
	saved, ok := runtime.rollbackTargets[key]
	if !ok {
		t.Fatalf("the rollback target snapshot must be captured before the rollback: %+v", runtime.rollbackTargets)
	}

	// 变异 1：只有 state_hash 被改坏（其它维度仍然一致）。
	tampered := saved
	tampered.StateHash = strings.Repeat("0", 64)
	runtime.rollbackTargets[key] = tampered
	mutated, reasons := verifyRollback(*expected, runtime)
	if len(reasons) == 0 {
		t.Fatal("a tampered target hash must fail the rollback assertion")
	}
	if !strings.Contains(strings.Join(reasons, "; "), "state hash mismatch") {
		t.Fatalf("the failure must name the state hash: %v", reasons)
	}
	if mutated.HashMatches {
		t.Fatal("the hash comparison must not be hard-coded to true")
	}

	// 变异 2：只有 state_version 被改坏。
	tampered = saved
	tampered.StateVersion = saved.StateVersion + 7
	runtime.rollbackTargets[key] = tampered
	mutated, reasons = verifyRollback(*expected, runtime)
	if len(reasons) == 0 {
		t.Fatal("a tampered target state version must fail the rollback assertion")
	}
	if !strings.Contains(strings.Join(reasons, "; "), "state version mismatch") {
		t.Fatalf("the failure must name the state version: %v", reasons)
	}
	if mutated.StateVersionMatches {
		t.Fatal("the state version comparison must not be hard-coded to true")
	}

	// 变异 3：只有 refs 快照被改坏。
	tampered = saved
	tampered.Refs = map[string]*RefState{}
	for key, value := range saved.Refs {
		copied := cloneRefState(value)
		copied.Reputation++
		tampered.Refs[key] = copied
	}
	runtime.rollbackTargets[key] = tampered
	mutated, reasons = verifyRollback(*expected, runtime)
	if len(reasons) == 0 {
		t.Fatal("a tampered refs snapshot must fail the rollback assertion")
	}
	if !strings.Contains(strings.Join(reasons, "; "), "refs snapshot") {
		t.Fatalf("the failure must name the refs snapshot: %v", reasons)
	}
	if mutated.RefsMatch {
		t.Fatal("the refs comparison must not be hard-coded to true")
	}

	// 变异 4：只有 entities 快照被改坏。
	tampered = saved
	tampered.Entities = map[string]*EntityState{}
	for key, value := range saved.Entities {
		copied := cloneEntityState(value)
		copied.FeedbackCount++
		tampered.Entities[key] = copied
	}
	runtime.rollbackTargets[key] = tampered
	mutated, reasons = verifyRollback(*expected, runtime)
	if len(reasons) == 0 {
		t.Fatal("a tampered entities snapshot must fail the rollback assertion")
	}
	if !strings.Contains(strings.Join(reasons, "; "), "entities snapshot") {
		t.Fatalf("the failure must name the entities snapshot: %v", reasons)
	}
	if mutated.EntitiesMatch {
		t.Fatal("the entities comparison must not be hard-coded to true")
	}

	// 没有捕获到快照时，断言必须失败（不能因为「没有可比对象」而通过）。
	runtime.rollbackTargets = map[string]rollbackTargetSnapshot{}
	_, reasons = verifyRollback(*expected, runtime)
	if len(reasons) == 0 {
		t.Fatal("a missing rollback target snapshot must fail the assertion")
	}
	if !strings.Contains(strings.Join(reasons, "; "), "not captured before the rollback") {
		t.Fatalf("the failure must name the missing snapshot: %v", reasons)
	}
}

// TestFeedbackScenarioRollbackExpectationPinsStateVersion 覆盖复审 R3：场景必须
// 声明回滚后的 state_version，声明与实际不一致时场景失败。
func TestFeedbackScenarioRollbackExpectationPinsStateVersion(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	index := feedbackScenarioIndex(t, scenarios, "rollback-hash")
	scenarios[index].ExpectFinal.Rollback.StateVersion = 99
	report := RunScenarios(scenarios)
	result := report.Scenarios[index]
	if result.Pass {
		t.Fatalf("a wrong expected state version must fail the scenario: %+v", result)
	}
	if !strings.Contains(result.Reason, "state version after rollback") {
		t.Fatalf("the failure must name the state version: %s", result.Reason)
	}
}

// TestFeedbackScenarioProjectionIssuesComparedExactly 覆盖复审 R4：
// expect_final.projection_issues 必须按 code/seq/scope 精确比较。
//
// 场景里声明了 issue，但投影出的 issue 的 code/seq/scope 任一不同都必须失败；
// 投影出了未声明的 issue 也必须失败。如果比较函数被删除（变成空操作），下面
// 的变异都不会让场景失败 —— 本测试因此会失败。
func TestFeedbackScenarioProjectionIssuesComparedExactly(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	index := feedbackScenarioIndex(t, scenarios, "audit-recorded-state-hash-mismatch")

	// 基线：原样通过。
	report := RunScenarios(scenarios)
	if result := report.Scenarios[index]; !result.Pass {
		t.Fatalf("the unmodified scenario must pass: %s", result.Reason)
	}

	mutations := []struct {
		name   string
		mutate func(issue *ExpectedProjectionIssue)
		want   string
	}{
		{
			name:   "wrong code",
			mutate: func(issue *ExpectedProjectionIssue) { issue.Code = "SOME_OTHER_CODE" },
			want:   "expected projection issue not observed",
		},
		{
			name:   "wrong seq",
			mutate: func(issue *ExpectedProjectionIssue) { issue.Seq = issue.Seq + 1 },
			want:   "expected projection issue not observed",
		},
		{
			name:   "wrong scope",
			mutate: func(issue *ExpectedProjectionIssue) { issue.Scope = "project:proj-other" },
			want:   "expected projection issue not observed",
		},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			local := loadFeedbackScenarioV3Fixture(t)
			idx := feedbackScenarioIndex(t, local, "audit-recorded-state-hash-mismatch")
			issues := local[idx].ExpectFinal.ProjectionIssues
			if len(issues) != 1 {
				t.Fatalf("the scenario must declare exactly one projection issue: %+v", issues)
			}
			mutation.mutate(&issues[0])
			result := RunScenarios(local).Scenarios[idx]
			if result.Pass {
				t.Fatalf("a mismatching projection issue must fail the scenario: %+v", result)
			}
			if !strings.Contains(result.Reason, mutation.want) {
				t.Fatalf("the failure must be %q, got %s", mutation.want, result.Reason)
			}
		})
	}

	// 未声明的投影问题必须让场景失败（不允许悄悄放过）。
	local := loadFeedbackScenarioV3Fixture(t)
	idx := feedbackScenarioIndex(t, local, "audit-recorded-state-hash-mismatch")
	local[idx].ExpectFinal.ProjectionIssues = nil
	result := RunScenarios(local).Scenarios[idx]
	if result.Pass {
		t.Fatalf("an undeclared projection issue must fail the scenario: %+v", result)
	}
	if !strings.Contains(result.Reason, "undeclared projection issue") {
		t.Fatalf("the failure must name the undeclared issue: %s", result.Reason)
	}
}

// TestFeedbackScenarioV3DeterministicAcrossRuns 保证 v3 场景集重复运行逐字一致。
func TestFeedbackScenarioV3DeterministicAcrossRuns(t *testing.T) {
	scenarios := loadFeedbackScenarioV3Fixture(t)
	left := RunScenarios(scenarios)
	right := RunScenarios(scenarios)
	if !reflect.DeepEqual(left, right) {
		t.Fatal("the v3 benchmark must be deterministic")
	}
}
